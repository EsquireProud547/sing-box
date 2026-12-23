//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	"github.com/stretchr/testify/require"
)

func TestRunIptablesContextRejectsEmptyBinary(t *testing.T) {
	t.Parallel()
	err := runIptablesContext(context.Background(), time.Second, "", "-L")
	require.Error(t, err)
}

func TestRunIptablesContextTimeoutKillsHungCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-iptables")
	// exec replaces the shell so CommandContext kills the sleeping process directly.
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))

	start := time.Now()
	err := runIptablesContext(context.Background(), 150*time.Millisecond, script, "-t", "nat", "-L")
	elapsed := time.Since(start)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out or canceled")
	require.Less(t, elapsed, 5*time.Second, "hung external command must not block past its deadline")
}

func TestRunIptablesRejectsWrapperGrandchildPipeHang(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-iptables-spawn")
	// Non-exec child inherits stdout/stderr pipes; WaitDelay must bound pipe draining.
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nsleep 30 &\nexec sleep 30\n"), 0o755))

	start := time.Now()
	err := runIptablesContext(context.Background(), 100*time.Millisecond, script)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.Less(t, elapsed, 5*time.Second, "grandchild holding pipes must not extend command hang")
}

func TestAcquireInstanceLockRejectsSecondInstance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, err := acquireInstanceLock(dir)
	require.NoError(t, err)
	second, err := acquireInstanceLock(dir)
	require.Error(t, err)
	require.Nil(t, second)
	require.NoError(t, first.Close())
	third, err := acquireInstanceLock(dir)
	require.NoError(t, err)
	require.NoError(t, third.Close())
}

func TestDeleteChainFullyBoundedByCleanupBudget(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-iptables-hang")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))
	oldBudget := iptablesCleanupBudget
	iptablesCleanupBudget = 200 * time.Millisecond
	t.Cleanup(func() { iptablesCleanupBudget = oldBudget })

	start := time.Now()
	deleteChainFully(script, "nat", "OUTPUT", "narabox-dns-out")
	require.Less(t, time.Since(start), 3*time.Second, "hung iptables must be bounded by the shared cleanup budget")
}

func TestRouteOptionsFindProcessMatchesUpstreamBoolType(t *testing.T) {
	t.Parallel()
	// Upstream option.RouteOptions.FindProcess is bool (not *bool); narabox-root relies on
	// platformInterface == nil rather than mutating upstream structs.
	var explicitFalse option.RouteOptions
	require.NoError(t, json.Unmarshal([]byte(`{"find_process":false}`), &explicitFalse))
	var fp bool = explicitFalse.FindProcess
	require.False(t, fp)

	var explicitTrue option.RouteOptions
	require.NoError(t, json.Unmarshal([]byte(`{"find_process":true}`), &explicitTrue))
	require.True(t, explicitTrue.FindProcess)

	var omitted option.RouteOptions
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	require.False(t, omitted.FindProcess)
}
