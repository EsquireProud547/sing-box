//go:build linux

package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/netlink"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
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

func TestAcquireInstanceLockRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, "root-tun.lock")))
	lock, err := acquireInstanceLock(dir)
	require.Error(t, err)
	require.Nil(t, lock)
	data, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, "keep", string(data))
}

func TestWritePIDFileRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0o600))
	link := filepath.Join(dir, "pid")
	require.NoError(t, os.Symlink(target, link))
	require.Error(t, writePIDFile(link, 123))
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))

	pidPath := filepath.Join(dir, "pid2")
	require.NoError(t, writePIDFile(pidPath, 123))
	data, err = os.ReadFile(pidPath)
	require.NoError(t, err)
	require.Equal(t, "123", string(data))
}

func TestSaveRulesFileRejectsSymlinkTmp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0o600))
	rulesPath := filepath.Join(dir, "root-tun-dns.rules")
	require.NoError(t, os.Symlink(target, rulesPath+".tmp"))

	rule := netlink.NewRule()
	rule.Family = unix.AF_INET
	rule.Priority = 8999
	rule.Table = 2022
	rule.Dst = netip.MustParsePrefix("172.19.0.2/32")
	h := rootDnsHijack{
		rulesFile:  rulesPath,
		addedRules: []*netlink.Rule{rule},
	}
	h.saveRulesFile()

	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
	_, statErr := os.Stat(rulesPath)
	require.True(t, os.IsNotExist(statErr))
}

func TestDeleteChainFullyStopsAfterJumpRemoval(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-iptables-repeat")
	body := `#!/bin/sh
dir="<DIR>"
echo "$*" >> "$dir/log"
is_delete=0
for a in "$@"; do
  if [ "$a" = "-D" ]; then is_delete=1; fi
done
if [ "$is_delete" = "1" ]; then
  n=$(cat "$dir/count" 2>/dev/null || echo 0)
  n=$((n + 1))
  echo "$n" > "$dir/count"
  if [ "$n" -le 3 ]; then exit 0; fi
  exit 1
fi
exit 0
`
	require.NoError(t, os.WriteFile(script, []byte(strings.ReplaceAll(body, "<DIR>", dir)), 0o755))
	deleteChainFully(script, "nat", "OUTPUT", "narabox-dns-out")
	countData, err := os.ReadFile(filepath.Join(dir, "count"))
	require.NoError(t, err)
	require.Equal(t, "4", strings.TrimSpace(string(countData)))
	logData, err := os.ReadFile(filepath.Join(dir, "log"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(logData)), "\n")
	require.Len(t, lines, 6)
	require.Contains(t, lines[3], "-D OUTPUT -j narabox-dns-out")
	require.Contains(t, lines[4], "-F narabox-dns-out")
	require.Contains(t, lines[5], "-X narabox-dns-out")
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
