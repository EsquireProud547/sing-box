//go:build linux

package naraboxroot

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/netlink"
	"github.com/sagernet/sing-box/daemon"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/ranges"
	"github.com/sagernet/sing/service/filemanager"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRunIptablesContextRejectsEmptyBinary(t *testing.T) {
	err := runIptablesContext(context.Background(), time.Second, "", "-L")
	require.Error(t, err)
}

func TestRunIptablesContextTimeoutKillsHungCommand(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-iptables")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))

	start := time.Now()
	err := runIptablesContext(context.Background(), 150*time.Millisecond, script, "-t", "nat", "-L")
	elapsed := time.Since(start)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out or canceled")
	require.Less(t, elapsed, 5*time.Second, "hung external command must not block past its deadline")
}

func TestRunIptablesRejectsWrapperGrandchildPipeHang(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-iptables-spawn")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nsleep 30 &\nexec sleep 30\n"), 0o755))

	start := time.Now()
	err := runIptablesContext(context.Background(), 100*time.Millisecond, script)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.Less(t, elapsed, 5*time.Second, "grandchild holding pipes must not extend command hang")
}

func TestAcquireInstanceLockRejectsSecondInstance(t *testing.T) {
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
	require.True(t, deleteChainFully(script, "nat", "OUTPUT", "narabox-dns-out"))
	countData, err := os.ReadFile(filepath.Join(dir, "count"))
	require.NoError(t, err)
	// 3 successful deletes + 1 miss on udp/53, plus 1 miss on tcp/53 and 1 miss on legacy unscoped jump.
	require.Equal(t, "6", strings.TrimSpace(string(countData)))
	logData, err := os.ReadFile(filepath.Join(dir, "log"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(logData)), "\n")
	require.Len(t, lines, 9)
	require.Contains(t, lines[0], "-S narabox-dns-out")
	require.Contains(t, lines[1], "-D OUTPUT -p udp --dport 53 -j narabox-dns-out")
	require.Contains(t, lines[5], "-D OUTPUT -p tcp --dport 53 -j narabox-dns-out")
	require.Contains(t, lines[6], "-D OUTPUT -j narabox-dns-out")
	require.Contains(t, lines[7], "-F narabox-dns-out")
	require.Contains(t, lines[8], "-X narabox-dns-out")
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

func TestBindCommandSocketCreates0660AndUsesLchown(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "command.sock")
	var chownedPath string
	origLchown := lchown
	lchown = func(name string, uid, gid int) error {
		chownedPath = name
		return nil
	}
	t.Cleanup(func() { lchown = origLchown })

	listener, err := bindCommandSocket(sockPath, 10000, 10000)
	require.NoError(t, err)
	defer listener.Close()

	info, err := os.Lstat(sockPath)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSocket)
	require.Equal(t, os.FileMode(0o660), info.Mode().Perm())
	require.Equal(t, sockPath, chownedPath)
}

func TestRollbackConfigLockedSkipsRestartWhenStopping(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	writeFakeBinary(t, dir, "ndc")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	existingRule := netlink.NewRule()
	existingRule.Dst = netip.MustParsePrefix("172.19.0.2/32")
	handler := &naraboxRootHandler{
		appUID:         10000,
		ctx:            context.Background(),
		lastGoodConfig: []byte(`{"log":{"level":"info"}}`),
		dnsHijack: rootDnsHijack{
			rulesFile:  filepath.Join(dir, "root-tun-dns.rules"),
			attempted:  true,
			v4Active:   true,
			addedRules: []*netlink.Rule{existingRule},
		},
	}
	handler.stopping.Store(true)

	// startedService is intentionally nil: if rollbackConfigLocked tried to restart
	// lastGoodConfig while stopping, this call would panic.
	serviceErr, hijackErr := handler.rollbackConfigLocked("canceled during stop")
	require.ErrorIs(t, serviceErr, os.ErrClosed)
	require.NoError(t, hijackErr)
	require.False(t, handler.dnsHijack.v4Active)
	require.Empty(t, handler.dnsHijack.addedRules)
}

func TestServiceReloadEnforcesServerTimeout(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{}`), 0o600))

	oldReloadTimeout := reloadTimeout
	reloadTimeout = time.Nanosecond
	t.Cleanup(func() { reloadTimeout = oldReloadTimeout })

	h := &naraboxRootHandler{configPath: cfgPath, ctx: context.Background()}
	time.Sleep(time.Millisecond)
	err := h.ServiceReload(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "reload canceled before apply")

	// Confirm reportReloadFailure skips rollback and returns os.ErrClosed while stopping.
	h.stopping.Store(true)
	require.ErrorIs(t, h.reportReloadFailure(context.Canceled, "stop", "start"), os.ErrClosed)
}

func TestApplyChainStepsUsesIptablesRestoreAtomicallyAndFallsBack(t *testing.T) {
	dir := t.TempDir()
	iptPath := filepath.Join(dir, "iptables")
	restorePath := filepath.Join(dir, "iptables-restore")
	restoreLog := filepath.Join(dir, "restore.stdin")
	iptLog := filepath.Join(dir, "ipt.log")

	iptScript := "#!/bin/sh\necho \"$*\" >> " + iptLog + "\ncase \" $* \" in\n  *\" -D \"*) exit 1 ;;\nesac\nexit 0\n"
	require.NoError(t, os.WriteFile(iptPath, []byte(iptScript), 0o755))
	require.NoError(t, os.WriteFile(restorePath, []byte("#!/bin/sh\ncat > "+restoreLog+"\nexit 0\n"), 0o755))

	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "owner", "--uid-owner", "0", "-j", "RETURN"},
		{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-j", naraboxDnsOutChain},
	}
	require.NoError(t, applyChainSteps(context.Background(), iptPath, "nat", "OUTPUT", naraboxDnsOutChain, steps))

	payload, err := os.ReadFile(restoreLog)
	require.NoError(t, err)
	require.Contains(t, string(payload), "*nat\n:narabox-dns-out - [0:0]\n-F narabox-dns-out\n")
	require.Contains(t, string(payload), "-A narabox-dns-out -m owner --uid-owner 0 -j RETURN\n")
	require.Contains(t, string(payload), "-I OUTPUT 1 -j narabox-dns-out\nCOMMIT\n")
	_, statErr := os.Stat(iptLog)
	require.True(t, os.IsNotExist(statErr), "iptables-restore fast path must avoid per-rule iptables forks")

	// When iptables-restore fails, applyChainSteps must fall back cleanly to sequential iptables.
	require.NoError(t, os.WriteFile(restorePath, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	require.NoError(t, applyChainSteps(context.Background(), iptPath, "nat", "OUTPUT", naraboxDnsOutChain, steps))
	seqLog, err := os.ReadFile(iptLog)
	require.NoError(t, err)
	require.Contains(t, string(seqLog), "-t nat -A narabox-dns-out -m owner --uid-owner 0 -j RETURN")
}

func TestHasProcessWithUIDProcCachesCurrentProcessPID(t *testing.T) {
	uid := os.Getuid()
	require.True(t, hasProcessWithUIDProc(uid))
	watchdogPIDMu.Lock()
	cachedUID := cachedWatchdogUID
	cachedPID := cachedWatchdogPID
	watchdogPIDMu.Unlock()
	require.Equal(t, uid, cachedUID)
	require.NotEmpty(t, cachedPID)
	// Fast path check on cached PID must continue returning true.
	require.True(t, hasProcessWithUIDProc(uid))
}

func TestDevicePauseAndWakeSafeWithNilService(t *testing.T) {
	h := &naraboxRootHandler{}
	h.DevicePause()
	require.True(t, h.desiredPaused.Load())
	h.DeviceWake()
	require.False(t, h.desiredPaused.Load())
}

func TestStagedUnixSocketRenamePublishesAcceptingListener(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "command.sock")
	stagingPath := sockPath + ".tmp"

	listener, err := bindCommandSocket(stagingPath, -1, -1)
	require.NoError(t, err)
	defer listener.Close()

	// Final path must not exist before publish.
	_, statErr := os.Lstat(sockPath)
	require.True(t, os.IsNotExist(statErr))

	accepted := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			_ = conn.Close()
		}
		accepted <- acceptErr
	}()

	require.NoError(t, os.Rename(stagingPath, sockPath))

	conn, dialErr := net.DialTimeout("unix", sockPath, 2*time.Second)
	require.NoError(t, dialErr)
	_ = conn.Close()
	require.NoError(t, <-accepted)
}

func TestParseRootDnsConfigLegacyInetAddressesAndUnmap(t *testing.T) {
	cfg, err := parseRootDnsConfigForOS([]byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"inet4_address": ["172.19.0.1/30"],
			"inet6_address": ["fdfe:dcba:9876::1/126"],
			"dns_address": ["::ffff:172.19.0.2", "fdfe:dcba:9876::2"]
		}]
	}`), true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, "172.19.0.1", cfg.tunAddr4.String())
	require.Equal(t, "fdfe:dcba:9876::1", cfg.tunAddr6.String())
	require.Equal(t, "172.19.0.2", cfg.dns4.String())
	require.Equal(t, "fdfe:dcba:9876::2", cfg.dns6.String())
}

func TestRootDnsHijackSkipsRedundantCleanupAfterClean(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	restoreLog := filepath.Join(dir, "restore.log")
	iptPath := filepath.Join(dir, "iptables")
	ip6Path := filepath.Join(dir, "ip6tables")
	restorePath := filepath.Join(dir, "iptables-restore")
	ip6RestorePath := filepath.Join(dir, "ip6tables-restore")

	require.NoError(t, os.WriteFile(iptPath, []byte("#!/bin/sh\necho \"v4 $*\" >> "+iptLog+"\nfor a in \"$@\"; do if [ \"$a\" = \"-D\" ]; then exit 1; fi; done\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(ip6Path, []byte("#!/bin/sh\necho \"v6 $*\" >> "+iptLog+"\nfor a in \"$@\"; do if [ \"$a\" = \"-D\" ]; then exit 1; fi; done\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(restorePath, []byte("#!/bin/sh\necho v4 >> "+restoreLog+"\ncat >/dev/null\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(ip6RestorePath, []byte("#!/bin/sh\necho v6 >> "+restoreLog+"\ncat >/dev/null\nexit 0\n"), 0o755))
	writeFakeBinary(t, dir, "ndc")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{
		rulesFile:     filepath.Join(dir, "root-tun-dns.rules"),
		iptablesPath:  iptPath,
		ip6tablesPath: ip6Path,
	}
	// Simulate applyConfigLocked: cleanup() already ran, then setup() installs via iptables-restore.
	h.cleanup()
	require.True(t, h.cleaned)
	require.NoError(t, os.Remove(iptLog))

	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": "172.19.0.1/30"
		}]
	}`)
	require.NoError(t, h.setup(context.Background(), cfg, 10000))
	require.False(t, h.cleaned)
	// Because cleanup() already marked state clean and setup() used *-restore, iptables/ip6tables
	// must NOT be forked redundantly during setup().
	_, statErr := os.Stat(iptLog)
	require.True(t, os.IsNotExist(statErr), "setup() after cleanup() must skip redundant iptables teardown forks")
	restoreCalls, err := os.ReadFile(restoreLog)
	require.NoError(t, err)
	require.Contains(t, string(restoreCalls), "v4")
	require.Contains(t, string(restoreCalls), "v6")
}

func TestCleanupTimeoutLeavesCleanedFalse(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	hangScript := filepath.Join(dir, "iptables")
	require.NoError(t, os.WriteFile(hangScript, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))

	oldBudget := iptablesCleanupBudget
	iptablesCleanupBudget = 150 * time.Millisecond
	t.Cleanup(func() { iptablesCleanupBudget = oldBudget })

	h := rootDnsHijack{
		rulesFile:     filepath.Join(dir, "root-tun-dns.rules"),
		iptablesPath:  hangScript,
		ip6tablesPath: hangScript,
		v4Active:      true,
		cleaned:       true,
	}
	h.cleanup()
	require.False(t, h.cleaned, "cleanup() must not mark state clean when teardown timed out")
}

func TestParseRootDnsConfigFlagsAndroidReservedDefaultMark(t *testing.T) {
	reservedCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"address": ["172.19.0.1/30"]
		}],
		"route": { "default_mark": 255 }
	}`)
	cfgAndroid, err := parseRootDnsConfigForOS(reservedCfg, true)
	require.NoError(t, err)
	require.NotNil(t, cfgAndroid)
	require.True(t, cfgAndroid.reservedDefaultMark)

	cfgLinux, err := parseRootDnsConfigForOS(reservedCfg, false)
	require.NoError(t, err)
	require.NotNil(t, cfgLinux)
	require.False(t, cfgLinux.reservedDefaultMark)

	safeCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"address": ["172.19.0.1/30"]
		}]
	}`)
	cfgSafe, err := parseRootDnsConfigForOS(safeCfg, true)
	require.NoError(t, err)
	require.NotNil(t, cfgSafe)
	require.False(t, cfgSafe.reservedDefaultMark)
}

func TestRollbackPreservesDesiredPausedAndFlushOnDisableHijack(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	ndcLog := filepath.Join(dir, "ndc.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ndc"), []byte("#!/bin/sh\necho \"$*\" >> "+ndcLog+"\nexit 0\n"), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx := filemanager.WithDefault(context.Background(), dir, dir, -1, -1)
	ctx = include.Context(ctx)
	goodCfg := []byte(`{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}]}`)
	handler := &naraboxRootHandler{
		appUID:         10000,
		ctx:            ctx,
		lastGoodConfig: append([]byte(nil), goodCfg...),
		dnsHijack: rootDnsHijack{
			rulesFile: filepath.Join(dir, "root-tun-dns.rules"),
			attempted: true,
			v4Active:  true,
		},
	}
	started := daemon.NewStartedService(daemon.ServiceOptions{
		Context: ctx,
		Handler: handler,
	})
	t.Cleanup(func() {
		_ = started.CloseService()
		started.Close()
	})
	handler.startedService = started
	require.NoError(t, started.StartOrReloadService(ctx, string(goodCfg), nil))

	// 1) Reloading from active DNS hijack to a config without hijack must flush Android DNS cache.
	require.NoError(t, handler.applyConfigLocked(ctx, goodCfg))
	ndcData, err := os.ReadFile(ndcLog)
	require.NoError(t, err)
	require.Contains(t, string(ndcData), "resolver flushdefaultif")

	// 2) Rolling back while in Doze pause must keep the restored instance paused.
	handler.DevicePause()
	require.True(t, started.Instance().PauseManager().IsDevicePaused())
	serviceErr, hijackErr := handler.rollbackConfigLocked("test rollback")
	require.NoError(t, serviceErr)
	require.NoError(t, hijackErr)
	require.True(t, started.Instance().PauseManager().IsDevicePaused())
}

func TestCleanupSkipsInactiveChainsAfterInitialClean(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	iptPath := filepath.Join(dir, "iptables")
	ip6Path := filepath.Join(dir, "ip6tables")
	script := "#!/bin/sh\necho \"$*\" >> " + iptLog + "\nfor a in \"$@\"; do if [ \"$a\" = \"-D\" ]; then exit 1; fi; done\nexit 0\n"
	require.NoError(t, os.WriteFile(iptPath, []byte(script), 0o755))
	require.NoError(t, os.WriteFile(ip6Path, []byte(script), 0o755))

	h := rootDnsHijack{
		rulesFile:     filepath.Join(dir, "root-tun-dns.rules"),
		iptablesPath:  iptPath,
		ip6tablesPath: ip6Path,
	}
	// Initial cleanup performs a full 3-chain sweep to clear any crash leftovers.
	h.cleanup()
	require.True(t, h.initialCleanDone)
	_, err := os.Stat(iptLog)
	require.NoError(t, err)
	require.NoError(t, os.Remove(iptLog))

	// Subsequent cleanup when no chains were activated (e.g. dual-stack auto_redirect)
	// must skip all iptables/ip6tables subprocess forks.
	h.cleanup()
	_, statErr := os.Stat(iptLog)
	require.True(t, os.IsNotExist(statErr), "cleanup after initial clean with no active chains must fork 0 iptables commands")

	// When only v6BlockActive is set, only filter/OUTPUT narabox-dns-v6blk is torn down.
	h.v6BlockActive = true
	h.cleanup()
	data, err := os.ReadFile(iptLog)
	require.NoError(t, err)
	require.Contains(t, string(data), naraboxDnsV6BlockChain)
	require.NotContains(t, string(data), naraboxDnsOutChain)
}

func TestWatchdogBacksOffDuringDozeAndResumesOnWake(t *testing.T) {
	oldActive, oldDoze, oldHasProc := watchdogInterval, watchdogDozeInterval, hasProcessWithUID
	t.Cleanup(func() {
		watchdogInterval, watchdogDozeInterval, hasProcessWithUID = oldActive, oldDoze, oldHasProc
	})
	watchdogInterval = 15 * time.Millisecond
	watchdogDozeInterval = 5 * time.Second

	var paused atomic.Bool
	paused.Store(true)
	var checks atomic.Int32
	hasProcessWithUID = func(int) bool {
		checks.Add(1)
		return false
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wakeChan := make(chan struct{}, 1)
	stopped := make(chan struct{})
	go runAppUIDWatchdogWithPause(ctx, 10000, paused.Load, wakeChan, func() {
		close(stopped)
	})

	// While paused in Doze, the long interval prevents 15ms polling wakeups.
	time.Sleep(60 * time.Millisecond)
	require.Equal(t, int32(0), checks.Load(), "watchdog must stay asleep at Doze interval while paused")

	// Waking immediately resets back to the short active interval and triggers stop after 3 checks.
	paused.Store(false)
	wakeChan <- struct{}{}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("watchdog did not resume active polling after wake signal")
	}
	require.GreaterOrEqual(t, checks.Load(), int32(3))
}

func TestRunReloadWorkerCoalescesBurstSignals(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	queue := make(chan struct{}, 1)
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDone := make(chan struct{})
	var runs atomic.Int32

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		runReloadWorker(ctx, queue, func(context.Context) error {
			n := runs.Add(1)
			if n == 1 {
				close(firstEntered)
				<-releaseFirst
			} else if n == 2 {
				close(secondDone)
			}
			return nil
		})
	}()

	enqueue := func() {
		select {
		case queue <- struct{}{}:
		default:
		}
	}
	enqueue()
	<-firstEntered

	// Burst 5 more signals while the first reload is still running; they must coalesce into 1 queued run.
	for range 5 {
		enqueue()
	}
	close(releaseFirst)

	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("coalesced reload did not execute")
	}
	time.Sleep(30 * time.Millisecond)
	require.Equal(t, int32(2), runs.Load(), "burst SIGHUP signals must coalesce to 1 in-flight + 1 queued")

	cancel()
	select {
	case <-workerDone:
	case <-time.After(time.Second):
		t.Fatal("reload worker did not exit on context cancellation")
	}
}

func TestDevicePauseAndWakeDeduplicateRedundantCalls(t *testing.T) {
	dir := t.TempDir()
	ctx := filemanager.WithDefault(context.Background(), dir, dir, -1, -1)
	ctx = include.Context(ctx)
	goodCfg := `{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}]}`

	handler := &naraboxRootHandler{ctx: ctx}
	started := daemon.NewStartedService(daemon.ServiceOptions{
		Context: ctx,
		Handler: handler,
	})
	t.Cleanup(func() {
		_ = started.CloseService()
		started.Close()
	})
	handler.startedService = started
	require.NoError(t, started.StartOrReloadService(ctx, goodCfg, nil))

	handler.DevicePause()
	require.True(t, handler.desiredPaused.Load())
	require.True(t, started.Instance().PauseManager().IsDevicePaused())

	// Second pause is a no-op because desiredPaused.Swap(true) is already true.
	handler.DevicePause()
	require.True(t, handler.desiredPaused.Load())
	require.True(t, started.Instance().PauseManager().IsDevicePaused())

	handler.DeviceWake()
	require.False(t, handler.desiredPaused.Load())
	require.False(t, started.Instance().PauseManager().IsDevicePaused())

	// Second wake is also a safe no-op.
	handler.DeviceWake()
	require.False(t, handler.desiredPaused.Load())
	require.False(t, started.Instance().PauseManager().IsDevicePaused())
}

func TestServiceReloadCancelsWhenDaemonContextCanceled(t *testing.T) {
	dir := t.TempDir()
	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	defer daemonCancel()
	daemonCtx = filemanager.WithDefault(daemonCtx, dir, dir, -1, -1)
	daemonCtx = include.Context(daemonCtx)

	goodCfg := `{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}]}`
	// auto_redirect + IPv4-only TUN triggers setupIPv6Block via ip6tables in setupDnsHijack.
	reloadCfg := `{"log":{"level":"error"},"inbounds":[{"type":"tun","tag":"tun-in","address":["172.19.0.1/30"],"auto_route":true,"auto_redirect":true}],"outbounds":[{"type":"direct","tag":"direct"}]}`
	cfgPath := filepath.Join(dir, "runtime-root.json")
	require.NoError(t, os.WriteFile(cfgPath, []byte(reloadCfg), 0o600))

	fakeBinDir := t.TempDir()
	ip6Marker := filepath.Join(dir, "ip6tables.started")
	fakeIP6 := filepath.Join(fakeBinDir, "ip6tables")
	script := "#!/bin/sh\necho started > " + ip6Marker + "\nsleep 5\nexit 0\n"
	require.NoError(t, os.WriteFile(fakeIP6, []byte(script), 0o755))

	// Stub resolveBinary paths indirectly by putting a slow ip6tables in PATH and verifying
	// setupDnsHijack aborts promptly when daemonCtx cancels (even though gRPC ctx is uncanceled).
	origSetupBudget := iptablesSetupBudget
	origCleanupBudget := iptablesCleanupBudget
	iptablesSetupBudget = 4 * time.Second
	iptablesCleanupBudget = 200 * time.Millisecond
	t.Cleanup(func() {
		iptablesSetupBudget = origSetupBudget
		iptablesCleanupBudget = origCleanupBudget
	})

	handler := &naraboxRootHandler{
		configPath: cfgPath,
		ctx:        daemonCtx,
		cancel:     daemonCancel,
		dnsHijack: rootDnsHijack{
			ip6tablesPath:    fakeIP6,
			cleaned:          true,
			initialCleanDone: true,
		},
	}
	started := daemon.NewStartedService(daemon.ServiceOptions{
		Context: daemonCtx,
		Handler: handler,
	})
	t.Cleanup(func() {
		_ = started.CloseService()
		started.Close()
	})
	handler.startedService = started
	require.NoError(t, started.StartOrReloadService(daemonCtx, goodCfg, nil))
	handler.lastGoodConfig = []byte(goodCfg)

	// Run a gRPC-style reload with an independent Background context (not derived from daemonCtx).
	// Directly test that canceling daemonCtx cancels the linked reloadCtx inside ServiceReload.
	done := make(chan error, 1)
	go func() {
		// Rewrite config to a valid reloadable config, then simulate daemon stop while in-flight.
		handler.reloadMu.Lock()
		reloadCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		stopLink := context.AfterFunc(handler.ctx, cancel)
		defer stopLink()
		defer handler.reloadMu.Unlock()
		done <- handler.dnsHijack.setupIPv6Block(reloadCtx, nil, 10000, false, nil, false, "")
	}()

	// Wait briefly for fake ip6tables to launch, then cancel daemonCtx (simulating SIGTERM).
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ip6Marker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	startCancel := time.Now()
	handler.stopping.Store(true)
	daemonCancel()

	select {
	case err := <-done:
		require.Error(t, err)
		require.Less(t, time.Since(startCancel), 2*time.Second, "linked reload context must abort promptly on daemon cancel")
	case <-time.After(3 * time.Second):
		t.Fatal("reload did not abort when daemon context was canceled")
	}

	// Verify ServiceReload links h.ctx via context.AfterFunc: even with an uncanceled gRPC
	// context (Background) and stopping==false, a canceled daemonCtx aborts ServiceReload.
	require.NoError(t, os.WriteFile(cfgPath, []byte(goodCfg), 0o600))
	handler.stopping.Store(false)
	err := handler.ServiceReload(context.Background())
	require.ErrorIs(t, err, context.Canceled)

	// Also verify ServiceReload rejects immediately once stopping is set, even with uncanceled gRPC ctx.
	handler.stopping.Store(true)
	require.ErrorIs(t, handler.ServiceReload(context.Background()), os.ErrClosed)
}

func TestPauseWorkerAndAppliedPauseIdempotency(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = filemanager.WithDefault(ctx, dir, dir, -1, -1)
	ctx = include.Context(ctx)
	goodCfg := `{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}]}`

	handler := &naraboxRootHandler{ctx: ctx}
	started := daemon.NewStartedService(daemon.ServiceOptions{
		Context: ctx,
		Handler: handler,
	})
	t.Cleanup(func() {
		_ = started.CloseService()
		started.Close()
	})
	handler.startedService = started
	require.NoError(t, started.StartOrReloadService(ctx, goodCfg, nil))

	// Hold reloadMu as an in-flight reload would, set desiredPaused while reload applies it,
	// and verify appliedPaused tracks the instance state accurately across reload.
	handler.reloadMu.Lock()
	handler.desiredPaused.Store(true)
	handler.applyPauseLocked(true)
	require.True(t, handler.appliedPaused)
	require.True(t, started.Instance().PauseManager().IsDevicePaused())

	// Reload starts a fresh instance; applyConfigLocked resets appliedPaused and re-applies pause.
	require.NoError(t, handler.applyConfigLocked(ctx, []byte(goodCfg)))
	require.True(t, handler.appliedPaused)
	require.True(t, started.Instance().PauseManager().IsDevicePaused())
	handler.reloadMu.Unlock()

	// Verify runPauseWorker drains initial state and exits cleanly on cancel.
	notify := make(chan struct{}, 1)
	var calls atomic.Int32
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		runPauseWorker(ctx, notify, func() {
			calls.Add(1)
		})
	}()
	notify <- struct{}{}
	require.Eventually(t, func() bool { return calls.Load() >= 2 }, time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-workerDone:
	case <-time.After(time.Second):
		t.Fatal("pause worker did not exit on context cancellation")
	}
}

func TestCleanupSweepsTouchedChainAfterPartialSetupFailureAndLockError(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	iptPath := filepath.Join(dir, "iptables")
	ip6Path := filepath.Join(dir, "ip6tables")
	// Fake iptables: fail -A (partial setup failure), fail -D with exit 1 ("not found").
	script := "#!/bin/sh\necho \"$*\" >> " + iptLog + "\nfor a in \"$@\"; do\n  if [ \"$a\" = \"-A\" ]; then echo \"simulated add error\" >&2; exit 1; fi\n  if [ \"$a\" = \"-D\" ]; then exit 1; fi\ndone\nexit 0\n"
	require.NoError(t, os.WriteFile(iptPath, []byte(script), 0o755))
	require.NoError(t, os.WriteFile(ip6Path, []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		iptablesPath:     iptPath,
		ip6tablesPath:    ip6Path,
		cleaned:          true,
		initialCleanDone: true,
	}

	// Simulate partial IPv4 setup failure after initialCleanDone=true: v4Active stays false,
	// but v4Touched must force cleanup() to sweep nat/OUTPUT narabox-dns-out.
	cfg := []byte(`{"inbounds":[{"type":"tun","interface_name":"tun0","auto_route":true,"address":["172.19.0.1/30"]}]}`)
	err := h.setup(context.Background(), cfg, 10000)
	require.Error(t, err)
	require.False(t, h.v4Active)
	data, readErr := os.ReadFile(iptLog)
	require.NoError(t, readErr)
	// Expect at least two -X narabox-dns-out calls: once inside applyChainSteps failure rollback,
	// and once inside setup()'s r.cleanup() because v4Touched was recorded before setupIPv4.
	require.GreaterOrEqual(t, strings.Count(string(data), "-X "+naraboxDnsOutChain), 2)

	// Simulate xtables lock contention (exit 4) during cleanup: must NOT mark cleaned/initialCleanDone true.
	lockScript := "#!/bin/sh\necho \"Another app is currently holding the xtables lock.\" >&2\nexit 4\n"
	require.NoError(t, os.WriteFile(iptPath, []byte(lockScript), 0o755))
	h.v4Touched = true
	h.cleanup()
	require.False(t, h.cleaned, "xtables lock failure must keep cleaned=false")
	require.False(t, h.initialCleanDone, "xtables lock failure must keep initialCleanDone=false")
}

func TestDnsHijackScopesOutputJumpsToPort53AndMergesOwnerUIDRanges(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	// Adjacent/duplicate UIDs including 0 and appUID must merge into minimal contiguous --uid-owner rules.
	steps := appendOwnerExcludeSteps(nil, "nat", naraboxDnsOutChain, 10001, true, []ranges.Range[uint32]{
		ranges.NewSingle(uint32(0)),
		ranges.NewSingle(uint32(1)),
		ranges.NewSingle(uint32(10000)),
		ranges.NewSingle(uint32(10001)),
		ranges.NewSingle(uint32(10002)),
		ranges.New(uint32(10003), uint32(10005)),
	})
	require.Len(t, steps, 2)
	require.Contains(t, strings.Join(steps[0], " "), "--uid-owner 0-1 -j RETURN")
	require.Contains(t, strings.Join(steps[1], " "), "--uid-owner 10000-10005 -j RETURN")

	dir := t.TempDir()
	restoreLog := filepath.Join(dir, "restore.log")
	iptPath := filepath.Join(dir, "iptables")
	ip6Path := filepath.Join(dir, "ip6tables")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "iptables-restore"), []byte("#!/bin/sh\ncat >> "+restoreLog+"\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ip6tables-restore"), []byte("#!/bin/sh\ncat >> "+restoreLog+"\nexit 0\n"), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		iptablesPath:     iptPath,
		ip6tablesPath:    ip6Path,
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{"inbounds":[{"type":"tun","interface_name":"tun0","auto_route":true,"address":["172.19.0.1/30"]}]}`)
	require.NoError(t, h.setup(context.Background(), cfg, 10001))
	payloadBytes, err := os.ReadFile(restoreLog)
	require.NoError(t, err)
	payload := string(payloadBytes)
	require.Contains(t, payload, "-A narabox-dns-out -o lo -j RETURN")
	require.Contains(t, payload, "-I OUTPUT 1 -p udp --dport 53 -j narabox-dns-out")
	require.Contains(t, payload, "-I OUTPUT 1 -p tcp --dport 53 -j narabox-dns-out")
	require.Contains(t, payload, "-I OUTPUT 1 -p udp --dport 53 -j narabox-dns-v6blk")
	require.Contains(t, payload, "-I OUTPUT 1 -p tcp --dport 53 -j narabox-dns-v6blk")
	require.NotContains(t, payload, "-I OUTPUT 1 -j narabox-dns-out")
	require.NotContains(t, payload, "-I OUTPUT 1 -j narabox-dns-v6blk")
}

func TestIdleHeapTrimmerReclaimsAfterBurstAndHonorsCooldown(t *testing.T) {
	oldRead, oldFree, oldMin, oldCooldown := readReclaimableHeapBytes, freeOSMemory, idleHeapTrimMinBytes, idleHeapTrimCooldown
	t.Cleanup(func() {
		readReclaimableHeapBytes, freeOSMemory, idleHeapTrimMinBytes, idleHeapTrimCooldown = oldRead, oldFree, oldMin, oldCooldown
	})

	reclaimable := uint64(32 * 1024 * 1024)
	readReclaimableHeapBytes = func() uint64 { return reclaimable }
	idleHeapTrimMinBytes = 16 * 1024 * 1024
	idleHeapTrimCooldown = 60 * time.Second

	trimCalls := 0
	freeOSMemory = func() { trimCalls++ }

	var trimmer idleHeapTrimmer
	t0 := time.Unix(1000, 0)

	// Active high traffic (connections growing): must not trim.
	require.False(t, trimmer.maybeTrim(t0, 40))
	require.False(t, trimmer.maybeTrim(t0.Add(10*time.Second), 40))
	require.Equal(t, 0, trimCalls)

	// Small drop below threshold (40 -> 35): must not trim while still active.
	require.False(t, trimmer.maybeTrim(t0.Add(20*time.Second), 35))
	require.Equal(t, 0, trimCalls)

	// Sharp drop after burst (40 -> 10) with >= 16 MiB free spans: must trim once.
	require.True(t, trimmer.maybeTrim(t0.Add(30*time.Second), 10))
	require.Equal(t, 1, trimCalls)

	// Within cooldown even if idle: must not trim again.
	require.False(t, trimmer.maybeTrim(t0.Add(60*time.Second), 0))
	require.Equal(t, 1, trimCalls)

	// After cooldown with small reclaimable heap (< 16 MiB): must not trim.
	reclaimable = 4 * 1024 * 1024
	require.False(t, trimmer.maybeTrim(t0.Add(100*time.Second), 0))
	require.Equal(t, 1, trimCalls)

	// After cooldown with large reclaimable heap and idle connections: must trim again.
	reclaimable = 24 * 1024 * 1024
	require.True(t, trimmer.maybeTrim(t0.Add(110*time.Second), 0))
	require.Equal(t, 2, trimCalls)
}

func TestAutoRedirectDualStackDisableHijackFlushesDnsCache(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	ndcLog := filepath.Join(dir, "ndc.log")
	ndcScript := "#!/bin/sh\necho \"$*\" >> " + ndcLog + "\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ndc"), []byte(ndcScript), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = filemanager.WithDefault(ctx, dir, dir, -1, -1)
	ctx = include.Context(ctx)

	handler := &naraboxRootHandler{
		ctx:      ctx,
		cancel:   cancel,
		stopChan: make(chan struct{}),
		dnsHijack: rootDnsHijack{
			rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
			iptablesPath:     filepath.Join(dir, "iptables"),
			ip6tablesPath:    filepath.Join(dir, "ip6tables"),
			cleaned:          true,
			initialCleanDone: true,
		},
	}
	started := daemon.NewStartedService(daemon.ServiceOptions{
		Context:     ctx,
		Handler:     handler,
		LogMaxLines: 100,
	})
	defer started.Close()
	handler.startedService = started

	// Dual-stack auto_redirect with default dns_mode=hijack: sing-tun owns global DNS hijack,
	// narabox-root installs link-local fe80::/10 port-53 reject (v6BlockActive=true), and
	// autoRedirectHijackActive tracks active hijack so disabling hijack flushes Android DNS cache.
	dualStackAutoRedirect := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, handler.setupDnsHijack(ctx, dualStackAutoRedirect))
	require.False(t, handler.dnsHijack.v4Active)
	require.False(t, handler.dnsHijack.v6NatActive)
	require.True(t, handler.dnsHijack.v6BlockActive)
	require.True(t, handler.dnsHijack.autoRedirectHijackActive)
	require.True(t, handler.hasActiveDnsHijack())

	// Reloading to a config with DNS hijack disabled must flush Android's DNS cache.
	_ = os.Remove(ndcLog)
	noHijackCfg := []byte(`{"outbounds":[{"type":"direct","tag":"direct"}]}`)
	handler.reloadMu.Lock()
	err := handler.applyConfigLocked(ctx, noHijackCfg)
	handler.reloadMu.Unlock()
	require.NoError(t, err)
	require.False(t, handler.hasActiveDnsHijack())
	ndcBytes, readErr := os.ReadFile(ndcLog)
	require.NoError(t, readErr)
	require.Contains(t, string(ndcBytes), "resolver flushdefaultif")
}

func TestDnsHijackSetupAbortsWhenCleanupFailed(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	restoreLog := filepath.Join(dir, "restore.log")
	iptPath := filepath.Join(dir, "iptables")
	ip6Path := filepath.Join(dir, "ip6tables")
	lockScript := "#!/bin/sh\necho \"Another app is currently holding the xtables lock.\" >&2\nexit 4\n"
	require.NoError(t, os.WriteFile(iptPath, []byte(lockScript), 0o755))
	require.NoError(t, os.WriteFile(ip6Path, []byte(lockScript), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "iptables-restore"), []byte("#!/bin/sh\ncat >> "+restoreLog+"\nexit 0\n"), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{
		rulesFile:     filepath.Join(dir, "root-tun-dns.rules"),
		iptablesPath:  iptPath,
		ip6tablesPath: ip6Path,
		v4Touched:     true,
		cleaned:       false,
	}
	cfg := []byte(`{"inbounds":[{"type":"tun","interface_name":"tun0","auto_route":true,"address":["172.19.0.1/30"]}]}`)
	err := h.setup(context.Background(), cfg, 10000)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cleanup did not complete")
	_, statErr := os.Stat(restoreLog)
	require.True(t, os.IsNotExist(statErr), "setup() must not invoke iptables-restore when cleanup failed")
}

func TestCleanupRemovesPersistedRulesFileEntriesBeforeUnlink(t *testing.T) {
	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	rulesTmp := rulesFile + ".tmp"
	require.NoError(t, os.WriteFile(rulesFile, []byte(
		"inet 8999 2022 172.19.0.2/32\n"+
			"inet_goto 8998 9000 0x4000000 1.1.1.1/32\n"+
			"inet6 8999 2022 fdfe:dcba:9876::2/128\n"+
			"inet6_goto 8998 9000 0x4000000 2606:4700:4700::1111/128\n",
	), 0o644))
	require.NoError(t, os.WriteFile(rulesTmp, []byte("stale"), 0o644))

	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	origRuleDel := netlinkRuleDel
	t.Cleanup(func() { netlinkRuleDel = origRuleDel })
	seen := make(map[string]int)
	var deleted []*netlink.Rule
	netlinkRuleDel = func(rule *netlink.Rule) error {
		key := fmt.Sprintf("%d:%d:%d:%d:%x:%s", rule.Family, rule.Priority, rule.Table, rule.Goto, rule.Mark, rule.Dst.String())
		seen[key]++
		if seen[key] == 1 {
			copied := *rule
			deleted = append(deleted, &copied)
			return nil
		}
		return unix.ENOENT
	}

	h := rootDnsHijack{
		rulesFile:     rulesFile,
		iptablesPath:  filepath.Join(dir, "iptables"),
		ip6tablesPath: filepath.Join(dir, "ip6tables"),
	}
	h.cleanup()

	require.Len(t, deleted, 4)
	require.Equal(t, 8999, deleted[0].Priority)
	require.Equal(t, 2022, deleted[0].Table)
	require.Equal(t, "172.19.0.2/32", deleted[0].Dst.String())
	require.Equal(t, 8998, deleted[1].Priority)
	require.Equal(t, 9000, deleted[1].Goto)
	require.Equal(t, uint32(0x4000000), deleted[1].Mark)
	require.Equal(t, "1.1.1.1/32", deleted[1].Dst.String())
	require.Equal(t, unix.AF_INET6, deleted[2].Family)
	require.Equal(t, unix.AF_INET6, deleted[3].Family)
	require.Equal(t, 9000, deleted[3].Goto)

	_, err := os.Stat(rulesFile)
	require.True(t, os.IsNotExist(err))
	_, tmpErr := os.Stat(rulesTmp)
	require.True(t, os.IsNotExist(tmpErr))

	// Symlinked rules file must not be followed during persisted rule cleanup.
	outside := filepath.Join(dir, "outside.rules")
	require.NoError(t, os.WriteFile(outside, []byte("inet 8999 2022 172.19.0.2/32\n"), 0o644))
	require.NoError(t, os.Symlink(outside, rulesFile))
	deleted = nil
	seen = make(map[string]int)
	h.initialCleanDone = false
	h.cleanup()
	require.Empty(t, deleted, "symlinked rules file must not be parsed")
}

func TestExternalDnsAddressInstallsFwmarkGuardAndRespectsLowRuleIndex(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	iptLog := filepath.Join(dir, "iptables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	h := rootDnsHijack{
		rulesFile:     rulesFile,
		iptablesPath:  filepath.Join(dir, "iptables"),
		ip6tablesPath: filepath.Join(dir, "ip6tables"),
	}
	// When mangle is available, external dns_address is scoped via a dedicated fwmark bit in
	// mangle OUTPUT (so excluded apps and non-DNS traffic to 1.1.1.1 are never hijacked).
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"iproute2_rule_index": 50,
			"address": ["172.19.0.1/30"],
			"dns_address": ["1.1.1.1"]
		}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [{"port": 53, "action": "hijack-dns"}]
		}
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10000, true))
	require.Equal(t, 49, h.rulePrio)
	require.True(t, h.v4MangleActive)
	require.Len(t, h.addedRules, 1)
	require.Equal(t, 49, h.addedRules[0].Priority)
	require.Equal(t, "1.1.1.1/32", h.addedRules[0].Dst.String())
	require.True(t, h.addedRules[0].MarkSet)
	require.Equal(t, uint32(0x00200000), h.addedRules[0].Mark)

	saved, err := os.ReadFile(rulesFile)
	require.NoError(t, err)
	require.Contains(t, string(saved), "inet_mark 49 2022 0x200000 1.1.1.1/32")
	iptData, err := os.ReadFile(iptLog)
	require.NoError(t, err)
	require.Contains(t, string(iptData), "-t mangle -A narabox-dns-mark ! -o lo -p udp --dport 53 -j MARK --set-xmark 0x200000/0x200000")

	// When mangle is unavailable, fall back to the fwmark goto guard when default_mark != 0.
	noMangleIpt := filepath.Join(dir, "iptables")
	require.NoError(t, os.WriteFile(noMangleIpt, []byte(`#!/bin/sh
for a in "$@"; do
  if [ "$a" = "mangle" ]; then echo "table does not exist" >&2; exit 1; fi
  if [ "$a" = "-D" ]; then exit 1; fi
done
exit 0
`), 0o755))
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10000, true))
	require.False(t, h.v4MangleActive)
	require.Len(t, h.addedRules, 2)
	require.Equal(t, 49, h.addedRules[0].Priority)
	require.Equal(t, "1.1.1.1/32", h.addedRules[0].Dst.String())
	require.Equal(t, 48, h.addedRules[1].Priority)
	require.Equal(t, 60, h.addedRules[1].Goto)
	require.Equal(t, uint32(0x04000000), h.addedRules[1].Mark)
	require.Equal(t, "1.1.1.1/32", h.addedRules[1].Dst.String())

	savedFallback, err := os.ReadFile(rulesFile)
	require.NoError(t, err)
	require.Contains(t, string(savedFallback), "inet 49 2022 1.1.1.1/32")
	require.Contains(t, string(savedFallback), "inet_goto 48 60 0x4000000 1.1.1.1/32")

	// When auto_route is false with mangle unavailable, install FR_ACT_NOP anchor at ruleIndex.
	noAutoRouteCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": false,
			"dns_mode": "hijack",
			"iproute2_rule_index": 50,
			"address": ["172.19.0.1/30"],
			"dns_address": ["1.1.1.1"]
		}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [{"port": 53, "action": "hijack-dns"}]
		}
	}`)
	require.NoError(t, h.setupForOS(context.Background(), noAutoRouteCfg, 10000, true))
	require.Len(t, h.addedRules, 3)
	require.Equal(t, 49, h.addedRules[0].Priority)
	require.Equal(t, 50, h.addedRules[1].Priority)
	require.Equal(t, uint8(unix.FR_ACT_NOP), h.addedRules[1].Type)
	require.Equal(t, 48, h.addedRules[2].Priority)
	require.Equal(t, 50, h.addedRules[2].Goto)

	savedNoAutoRoute, err := os.ReadFile(rulesFile)
	require.NoError(t, err)
	require.Contains(t, string(savedNoAutoRoute), "inet_nop 50")
	require.Contains(t, string(savedNoAutoRoute), "inet_goto 48 50 0x4000000 1.1.1.1/32")

	// When mangle is unavailable AND default_mark == 0, refuse unguarded external IP hijack to prevent loop.
	noMarkExternalCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": ["172.19.0.1/30"],
			"dns_address": ["1.1.1.1"]
		}],
		"route": {
			"rules": [{"port": 53, "action": "hijack-dns"}]
		}
	}`)
	err = h.setupForOS(context.Background(), noMarkExternalCfg, 10000, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "avoid routing loop")
}

func TestCleanupPreservesRulesFileAndWritesDirtyMarkerOnLockFailure(t *testing.T) {
	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	dirtyFile := filepath.Join(dir, "root-tun-dns.dirty")
	require.NoError(t, os.WriteFile(rulesFile, []byte("inet 8999 2022 172.19.0.2/32\ninet_nop 9000\n"), 0o644))

	iptPath := filepath.Join(dir, "iptables")
	ip6Path := filepath.Join(dir, "ip6tables")
	lockScript := "#!/bin/sh\necho \"xtables lock\" >&2\nexit 4\n"
	require.NoError(t, os.WriteFile(iptPath, []byte(lockScript), 0o755))
	require.NoError(t, os.WriteFile(ip6Path, []byte(lockScript), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	origRuleDel := netlinkRuleDel
	t.Cleanup(func() { netlinkRuleDel = origRuleDel })
	var deletedNop bool
	netlinkRuleDel = func(rule *netlink.Rule) error {
		if rule.Type == unix.FR_ACT_NOP && rule.Priority == 9000 && !deletedNop {
			deletedNop = true
			return nil
		}
		return unix.ENOENT
	}

	h := rootDnsHijack{
		rulesFile:     rulesFile,
		iptablesPath:  iptPath,
		ip6tablesPath: ip6Path,
	}
	h.cleanup()
	require.True(t, deletedNop, "persisted inet_nop rule must be deleted during initial sweep")
	require.False(t, h.cleaned)
	require.FileExists(t, rulesFile, "rulesFile must be preserved when chain cleanup failed")
	require.FileExists(t, dirtyFile, "dirty marker must be written when chain cleanup failed")

	// Once iptables succeeds, a subsequent cleanup removes both rulesFile and dirtyFile.
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	h.cleanup()
	require.True(t, h.cleaned)
	_, err := os.Stat(rulesFile)
	require.True(t, os.IsNotExist(err))
	_, dirtyErr := os.Stat(dirtyFile)
	require.True(t, os.IsNotExist(dirtyErr))
}

func TestApplyChainStepsAbortsOnRestoreLockOrFailedCleanup(t *testing.T) {
	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	iptPath := filepath.Join(dir, "iptables")
	restorePath := filepath.Join(dir, "iptables-restore")

	// Case 1: iptables-restore hits xtables lock (exit 4) -> must abort immediately without
	// invoking iptables directly or sequential -I OUTPUT 1 insertions.
	require.NoError(t, os.WriteFile(restorePath, []byte("#!/bin/sh\necho \"xtables lock\" >&2\nexit 4\n"), 0o755))
	require.NoError(t, os.WriteFile(iptPath, []byte("#!/bin/sh\necho \"$*\" >> "+iptLog+"\nexit 1\n"), 0o755))
	steps := [][]string{
		{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsOutChain},
	}
	err := applyChainSteps(context.Background(), iptPath, "nat", "OUTPUT", naraboxDnsOutChain, steps)
	require.Error(t, err)
	logBytes, _ := os.ReadFile(iptLog)
	require.Empty(t, string(logBytes), "restore lock error must skip redundant deleteChainFully in applyChainSteps")

	// Case 2: iptables-restore fails with generic error, then deleteChainFully hits xtables lock ->
	// must short-circuit on the first lock error without running remaining -D/-F/-X calls.
	_ = os.Remove(iptLog)
	require.NoError(t, os.WriteFile(restorePath, []byte("#!/bin/sh\necho \"unsupported flag\" >&2\nexit 2\n"), 0o755))
	require.NoError(t, os.WriteFile(iptPath, []byte("#!/bin/sh\necho \"$*\" >> "+iptLog+"\necho \"xtables lock\" >&2\nexit 4\n"), 0o755))
	err = applyChainSteps(context.Background(), iptPath, "nat", "OUTPUT", naraboxDnsOutChain, steps)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cleanup chain after iptables-restore failure")
	logBytes, _ = os.ReadFile(iptLog)
	require.NotContains(t, string(logBytes), "-I OUTPUT 1")
	require.Equal(t, 1, strings.Count(strings.TrimSpace(string(logBytes)), "\n")+1, "deleteChainFullyContext must short-circuit after first lock error")
}

func TestCleanupPreservesRulesOnNetlinkErrorAndCleansPersistedStateWhenUnattempted(t *testing.T) {
	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	dirtyFile := filepath.Join(dir, "root-tun-dns.dirty")
	require.NoError(t, os.WriteFile(rulesFile, []byte("inet 8999 2022 172.19.0.2/32\n"), 0o644))

	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	origRuleDel := netlinkRuleDel
	t.Cleanup(func() { netlinkRuleDel = origRuleDel })
	failDel := true
	netlinkRuleDel = func(rule *netlink.Rule) error {
		if failDel {
			return unix.EPERM
		}
		return unix.ENOENT
	}

	h := &naraboxRootHandler{
		dnsHijack: rootDnsHijack{
			rulesFile:     rulesFile,
			iptablesPath:  filepath.Join(dir, "iptables"),
			ip6tablesPath: filepath.Join(dir, "ip6tables"),
		},
	}
	h.cleanupDnsHijackIfNeeded()
	require.False(t, h.dnsHijack.cleaned)
	require.FileExists(t, rulesFile)
	require.FileExists(t, dirtyFile)

	failDel = false
	h.cleanupDnsHijackIfNeeded()
	require.True(t, h.dnsHijack.cleaned)
	_, err := os.Stat(rulesFile)
	require.True(t, os.IsNotExist(err))
	_, dirtyErr := os.Stat(dirtyFile)
	require.True(t, os.IsNotExist(dirtyErr))
}

func TestDeleteChainFullySkipsDeletesWhenChainMissing(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "log")
	script := filepath.Join(dir, "iptables")
	require.NoError(t, os.WriteFile(script, []byte(
		"#!/bin/sh\necho \"$*\" >> "+logPath+"\necho \"iptables: No chain/target/match by that name.\" >&2\nexit 1\n",
	), 0o755))
	require.True(t, deleteChainFully(script, "nat", "OUTPUT", naraboxDnsOutChain))
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "-S "+naraboxDnsOutChain)
}

func TestCleanupIPv6NatRetainsFailedRulesAndPersistsMidSetupRules(t *testing.T) {
	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	dirtyFile := filepath.Join(dir, "root-tun-dns.dirty")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")

	origRuleDel := netlinkRuleDel
	origRouteDel := netlinkRouteDel
	t.Cleanup(func() {
		netlinkRuleDel = origRuleDel
		netlinkRouteDel = origRouteDel
	})

	netlinkRuleDel = func(rule *netlink.Rule) error { return unix.EPERM }
	netlinkRouteDel = func(route *netlink.Route) error { return unix.EPERM }

	v6Rule := netlink.NewRule()
	v6Rule.Family = unix.AF_INET6
	v6Rule.Priority = 8999
	v6Rule.Table = 2022
	v6Rule.Dst = netip.MustParsePrefix("fdfe:dcba:9876::2/128")
	v6Route := &netlink.Route{
		Dst:   &net.IPNet{IP: net.ParseIP("fdfe:dcba:9876::2"), Mask: net.CIDRMask(128, 128)},
		Table: 2022,
	}

	h := rootDnsHijack{
		rulesFile:     rulesFile,
		iptablesPath:  filepath.Join(dir, "iptables"),
		ip6tablesPath: filepath.Join(dir, "ip6tables"),
		addedRules:    []*netlink.Rule{v6Rule},
		addedRoutes:   []*netlink.Route{v6Route},
	}
	h.cleanupIPv6Nat()
	require.True(t, h.v6NatDirty)
	require.False(t, h.initialCleanDone)
	require.Len(t, h.addedRules, 1)
	require.Len(t, h.addedRoutes, 1)

	h.cleanup()
	require.False(t, h.cleaned)
	require.FileExists(t, dirtyFile)
	saved, err := os.ReadFile(rulesFile)
	require.NoError(t, err)
	require.Contains(t, string(saved), "inet6 8999 2022 fdfe:dcba:9876::2/128")
}

func TestApplyChainStepsAbortsOnFallbackNewChainLockError(t *testing.T) {
	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	iptPath := filepath.Join(dir, "iptables")
	// No iptables-restore sibling -> sequential fallback path; -N hits xtables lock.
	require.NoError(t, os.WriteFile(iptPath, []byte(
		"#!/bin/sh\necho \"$*\" >> "+iptLog+"\necho \"Another app is currently holding the xtables lock.\" >&2\nexit 4\n",
	), 0o755))
	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-o", "lo", "-j", "RETURN"},
	}
	err := applyChainSteps(context.Background(), iptPath, "nat", "OUTPUT", naraboxDnsOutChain, steps)
	require.Error(t, err)
	data, readErr := os.ReadFile(iptLog)
	require.NoError(t, readErr)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "-N "+naraboxDnsOutChain)
}

func TestDeleteChainFullyFailsOnTooManyLinks(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "iptables")
	body := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "-D" ]; then
    echo "iptables: Bad rule (does a matching rule exist in that chain?)." >&2
    exit 1
  fi
  if [ "$a" = "-X" ]; then
    echo "iptables: Too many links." >&2
    exit 1
  fi
done
exit 0
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))
	require.False(t, deleteChainFully(script, "nat", "OUTPUT", naraboxDnsOutChain))
}

func TestSetupIPv6BlockLockErrorMarksDirty(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	ip6Path := filepath.Join(dir, "ip6tables")
	require.NoError(t, os.WriteFile(ip6Path, []byte(
		"#!/bin/sh\necho \"Another app is currently holding the xtables lock.\" >&2\nexit 4\n",
	), 0o755))
	t.Setenv("PATH", dir)

	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	dirtyFile := filepath.Join(dir, "root-tun-dns.dirty")
	h := rootDnsHijack{
		rulesFile:        rulesFile,
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"address": ["172.19.0.1/30"],
			"auto_redirect": true
		}]
	}`)
	require.NoError(t, h.setup(context.Background(), cfg, 10000))
	require.False(t, h.v6BlockActive)
	require.True(t, h.v6BlockDirty)
	require.False(t, h.initialCleanDone)
	require.FileExists(t, dirtyFile)
}

func TestUnsetDefaultMarkOmitsZeroMarkRule(t *testing.T) {
	cfgBytes := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30"],
			"auto_route": true
		}]
	}`)
	cfg, err := parseRootDnsConfigForOS(cfgBytes, true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, uint32(0), cfg.mark)

	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	iptPath := filepath.Join(dir, "iptables")
	require.NoError(t, os.WriteFile(iptPath, []byte("#!/bin/sh\necho \"$*\" >> "+iptLog+"\nexit 0\n"), 0o755))

	origRouteReplace := netlinkRouteReplace
	origRuleAdd := netlinkRuleAdd
	t.Cleanup(func() {
		netlinkRouteReplace = origRouteReplace
		netlinkRuleAdd = origRuleAdd
	})
	netlinkRouteReplace = func(route *netlink.Route) error { return nil }
	netlinkRuleAdd = func(rule *netlink.Rule) error { return nil }

	h := rootDnsHijack{
		iptablesPath: iptPath,
		tableIndex:   2022,
		rulePrio:     8999,
	}
	dummyLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 5, Name: "tun0"}}
	err = h.setupIPv4(context.Background(), dummyLink, cfg.dns4, cfg.mark, cfg.mark, false, true, 9000, 10000, true, true, nil)
	require.NoError(t, err)
	logBytes, readErr := os.ReadFile(iptLog)
	require.NoError(t, readErr)
	require.NotContains(t, string(logBytes), "--mark 0x0/0x0")
	require.Contains(t, string(logBytes), "--uid-owner 0 -j RETURN")
}

func TestIncludeAndroidUserAndAndroidSecureVPNMaskAndUID0Policy(t *testing.T) {
	cfgBytes := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30"],
			"auto_route": true,
			"auto_redirect": true,
			"include_android_user": [0, 10]
		}]
	}`)
	cfg, err := parseRootDnsConfigForOS(cfgBytes, true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.False(t, cfg.unsupportedFilters, "include_android_user must be expanded arithmetically without flagging unsupportedFilters")
	require.Equal(t, []ranges.Range[uint32]{
		ranges.New(uint32(100000), uint32(999999)),
		ranges.New(uint32(1100000), androidUIDEnd),
	}, cfg.excludedUIDRanges)

	dir := t.TempDir()
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	require.NoError(t, h.setupForOS(context.Background(), cfgBytes, 10000, true))
	logBytes, readErr := os.ReadFile(ip6Log)
	require.NoError(t, readErr)
	logStr := string(logBytes)
	require.NotContains(t, logStr, "-m mark --mark 0x20000/0x20000 -j RETURN", "root TUN mode must not exempt 0x20000 because Android netd sets protectedFromVpn on its own DNS resolver sockets")
	require.Contains(t, logStr, "--uid-owner 100000-999999 -j RETURN")
	require.Contains(t, logStr, fmt.Sprintf("--uid-owner 1100000-%d -j RETURN", androidUIDEnd))
	require.NotContains(t, logStr, "--uid-owner 0 -j RETURN", "auto_redirect mode must honor excludedUIDRanges rather than unconditionally exempting UID 0")
}

func TestLegacyIptablesAndRestoreFallbackFromWaitSeconds(t *testing.T) {
	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	iptPath := filepath.Join(dir, "iptables")
	restoreLog := filepath.Join(dir, "restore.log")
	restorePath := filepath.Join(dir, "iptables-restore")

	// Simulate Android 6/7 iptables 1.4.20 rejecting "-w 2" with "Bad argument '2'" but accepting "-w".
	require.NoError(t, os.WriteFile(iptPath, []byte(`#!/bin/sh
echo "$*" >> `+iptLog+`
if [ "$1" = "-w" ] && [ "$2" = "2" ]; then
  echo "Bad argument '2'" >&2
  exit 2
fi
exit 0
`), 0o755))
	require.NoError(t, runIptablesContext(context.Background(), time.Second, iptPath, "-w", "2", "-t", "nat", "-S", naraboxDnsOutChain))
	iptData, err := os.ReadFile(iptLog)
	require.NoError(t, err)
	require.Contains(t, string(iptData), "-w -t nat -S "+naraboxDnsOutChain)

	// Simulate Android 8 iptables-restore 1.6.1 rejecting "--noflush -w 2" with "Can't open 2" but accepting "--noflush -w".
	require.NoError(t, os.WriteFile(restorePath, []byte(`#!/bin/sh
echo "$*" >> `+restoreLog+`
if [ "$2" = "-w" ] && [ "$3" = "2" ]; then
  echo "Can't open 2: No such file or directory" >&2
  exit 1
fi
cat >/dev/null
exit 0
`), 0o755))
	require.NoError(t, runIptablesRestoreContext(context.Background(), time.Second, restorePath, "*nat\nCOMMIT\n"))
	restoreData, err := os.ReadFile(restoreLog)
	require.NoError(t, err)
	require.Contains(t, string(restoreData), "--noflush -w")
}

func TestSaveRulesFilePreservesUncleanedPersistedRulesAndCleanupIPv6NatWritesDirty(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	dirtyFile := filepath.Join(dir, "root-tun-dns.dirty")
	staleLine := "inet_mark 8999 2022 0x200000 8.8.8.8/32"
	require.NoError(t, os.WriteFile(rulesFile, []byte(staleLine+"\n"), 0o644))

	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	// Simulate stale rule failing netlink deletion during initial cleanup.
	origRuleDel := netlinkRuleDel
	t.Cleanup(func() { netlinkRuleDel = origRuleDel })
	netlinkRuleDel = func(rule *netlink.Rule) error {
		if rule.Dst == netip.MustParsePrefix("8.8.8.8/32") && rule.Mark == 0x200000 {
			return unix.EPERM
		}
		return unix.ENOENT
	}

	h := rootDnsHijack{
		rulesFile:     rulesFile,
		iptablesPath:  filepath.Join(dir, "iptables"),
		ip6tablesPath: filepath.Join(dir, "ip6tables"),
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": ["172.19.0.1/30"]
		}],
		"route": {"default_mark": "0x04000000"}
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10000, true))
	saved, err := os.ReadFile(rulesFile)
	require.NoError(t, err)
	require.Contains(t, string(saved), staleLine, "saveRulesFile must preserve uncleaned persisted rules instead of clobbering them")
	require.Contains(t, string(saved), "inet 8999 2022 172.19.0.2/32")

	// Also verify cleanupIPv6Nat() writes dirtyFile immediately when ip6tables fails.
	_ = os.Remove(dirtyFile)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ip6tables"), []byte("#!/bin/sh\necho \"xtables lock\" >&2\nexit 4\n"), 0o755))
	h.cleanupIPv6Nat()
	require.True(t, h.v6NatDirty)
	require.FileExists(t, dirtyFile)
}

func TestChownDirNoFollowSkipsSymlinksAndAppliesToRealDir(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "root-tun")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	symlinkDir := filepath.Join(dir, "root-tun-link")
	require.NoError(t, os.Symlink(realDir, symlinkDir))
	regularFile := filepath.Join(dir, "regular")
	require.NoError(t, os.WriteFile(regularFile, []byte("x"), 0o644))

	origLchown := lchown
	t.Cleanup(func() { lchown = origLchown })
	var chowned []string
	lchown = func(name string, uid, gid int) error {
		chowned = append(chowned, fmt.Sprintf("%s:%d:%d", name, uid, gid))
		return nil
	}

	chownDirNoFollow(realDir, 10123, 10123)
	chownDirNoFollow(symlinkDir, 10123, 10123)
	chownDirNoFollow(regularFile, 10123, 10123)
	chownDirNoFollow(realDir, -1, -1)

	require.Equal(t, []string{fmt.Sprintf("%s:10123:10123", realDir)}, chowned)
}

func TestExternalDnsLegacyGuardRejectsLowRuleIndexAndRollsBack(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	iptPath := filepath.Join(dir, "iptables")
	// Reject mangle table so setupIPv4 falls back to legacy fwmark guard.
	require.NoError(t, os.WriteFile(iptPath, []byte(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "mangle" ]; then
    echo "iptables: Table does not exist (do you need to insmod?)." >&2
    exit 1
  fi
done
exit 0
`), 0o755))
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		iptablesPath:     iptPath,
		ip6tablesPath:    filepath.Join(dir, "ip6tables"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"iproute2_rule_index": 2,
			"address": ["172.19.0.1/30"],
			"dns_address": ["8.8.8.8"]
		}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [{"port": 53, "action": "hijack-dns"}]
		}
	}`)
	err := h.setupForOS(context.Background(), cfg, 10000, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "iproute2_rule_index >= 3")
	require.Empty(t, h.addedRules, "failed setup must roll back added netlink rules")
	require.Empty(t, h.addedRoutes, "failed setup must roll back added netlink routes")
}

func TestDeleteChainFullyUsesRestoreBatchAndFallsBackOnLegacyJump(t *testing.T) {
	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	restoreLog := filepath.Join(dir, "restore.log")
	iptPath := filepath.Join(dir, "iptables")
	restorePath := filepath.Join(dir, "iptables-restore")

	// 1) Fast-path: -S confirms chain exists, single iptables-restore --noflush deletes udp/tcp jumps + -F + -X.
	require.NoError(t, os.WriteFile(iptPath, []byte(`#!/bin/sh
echo "$*" >> `+iptLog+`
exit 0
`), 0o755))
	require.NoError(t, os.WriteFile(restorePath, []byte(`#!/bin/sh
echo "$*" >> `+restoreLog+`
cat >> `+restoreLog+`
exit 0
`), 0o755))

	ok := deleteChainFullyContext(context.Background(), iptPath, "nat", "OUTPUT", naraboxDnsOutChain)
	require.True(t, ok)
	iptLines := strings.Split(strings.TrimSpace(string(mustReadFile(t, iptLog))), "\n")
	require.Len(t, iptLines, 1, "active chain batch delete must only invoke iptables once for -S probe")
	require.Contains(t, iptLines[0], "-S "+naraboxDnsOutChain)
	restoreOut := string(mustReadFile(t, restoreLog))
	require.Contains(t, restoreOut, "-D OUTPUT -p udp --dport 53 -j "+naraboxDnsOutChain)
	require.Contains(t, restoreOut, "-D OUTPUT -p tcp --dport 53 -j "+naraboxDnsOutChain)
	require.Contains(t, restoreOut, "-F "+naraboxDnsOutChain)
	require.Contains(t, restoreOut, "-X "+naraboxDnsOutChain)

	// 2) Fallback: if iptables-restore rejects (e.g. legacy unscoped jump), fall back to sequential loop.
	_ = os.Remove(iptLog)
	require.NoError(t, os.WriteFile(restorePath, []byte("#!/bin/sh\ncat >/dev/null\necho 'Bad rule' >&2\nexit 1\n"), 0o755))
	require.NoError(t, os.WriteFile(iptPath, []byte(`#!/bin/sh
echo "$*" >> `+iptLog+`
case "$*" in
  *"-D "*) exit 1 ;;
esac
exit 0
`), 0o755))
	okFallback := deleteChainFullyContext(context.Background(), iptPath, "nat", "OUTPUT", naraboxDnsOutChain)
	require.True(t, okFallback)
	fallbackOut := string(mustReadFile(t, iptLog))
	require.Contains(t, fallbackOut, "-D OUTPUT -j "+naraboxDnsOutChain)
	require.Contains(t, fallbackOut, "-X "+naraboxDnsOutChain)
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}

func TestIdleHeapTrimmerSteadyHighWaterReclaimsWithLongerCooldown(t *testing.T) {
	origRead := readReclaimableHeapBytes
	origFree := freeOSMemory
	origMin := idleHeapTrimMinBytes
	origHigh := idleHeapTrimHighWaterBytes
	origCooldown := idleHeapTrimCooldown
	origSteady := idleHeapTrimSteadyCooldown
	t.Cleanup(func() {
		readReclaimableHeapBytes = origRead
		freeOSMemory = origFree
		idleHeapTrimMinBytes = origMin
		idleHeapTrimHighWaterBytes = origHigh
		idleHeapTrimCooldown = origCooldown
		idleHeapTrimSteadyCooldown = origSteady
	})

	idleHeapTrimMinBytes = 16 << 20
	idleHeapTrimHighWaterBytes = 32 << 20
	idleHeapTrimCooldown = 60 * time.Second
	idleHeapTrimSteadyCooldown = 180 * time.Second

	var freeBytes uint64
	trims := 0
	readReclaimableHeapBytes = func() uint64 { return freeBytes }
	freeOSMemory = func() { trims++ }

	var trimmer idleHeapTrimmer
	t0 := time.Unix(1_700_000_000, 0)

	// 20 MiB free with steady 3 connections (below 32 MiB high-water mark): should NOT trim.
	freeBytes = 20 << 20
	require.False(t, trimmer.maybeTrim(t0, 3))
	require.Equal(t, 0, trims)

	// 40 MiB free with steady 3 connections (above 32 MiB high-water mark): SHOULD trim.
	freeBytes = 40 << 20
	require.True(t, trimmer.maybeTrim(t0.Add(10*time.Second), 3))
	require.Equal(t, 1, trims)

	// 90s later (< 180s steady cooldown) with steady 3 connections: should NOT trim again yet.
	require.False(t, trimmer.maybeTrim(t0.Add(100*time.Second), 3))
	require.Equal(t, 1, trims)

	// 190s after trim (>= 180s steady cooldown) with steady 3 connections and 40 MiB free: SHOULD trim.
	require.True(t, trimmer.maybeTrim(t0.Add(200*time.Second), 3))
	require.Equal(t, 2, trims)
}

func TestAutoRedirectDualStackBlocksLinkLocalIPv6DNSOnly(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	writeFakeBinary(t, dir, "ndc")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns.rules")}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.True(t, h.autoRedirectHijackActive)
	require.True(t, h.v6BlockActive)

	logStr := string(mustReadFile(t, filepath.Join(dir, "ip6tables.log")))
	require.NotContains(t, logStr, "-d fe80::/10 -j RETURN")
	require.Contains(t, logStr, "narabox-dns-v6blk ! -o lo -d fe80::/10 -p udp --dport 53 -j REJECT")
	require.Contains(t, logStr, "narabox-dns-v6blk ! -o lo -d fe80::/10 -p tcp --dport 53 -j REJECT --reject-with tcp-reset")
	require.NotContains(t, logStr, "narabox-dns-v6blk ! -o lo -p udp --dport 53 -j REJECT")
	h.cleanup()
}

func TestExtractAndroidNetIDsFromRules(t *testing.T) {
	// Mirror github.com/sagernet/netlink RuleListFiltered (rule_linux.go): NewRule() sets
	// Mark = 0, Mask = -1, MarkSet = false, and RuleListFiltered NEVER sets MarkSet = true.
	mkListedRule := func(mark uint32, mask int) netlink.Rule {
		r := netlink.NewRule()
		r.Mark = mark
		r.Mask = mask
		return *r
	}
	rules := []netlink.Rule{
		*netlink.NewRule(),             // rule without FRA_FWMARK (Mark=0, Mask=-1) -> skip
		mkListedRule(0x10063, 0x1ffff), // netId 99 (local_network) -> skip
		mkListedRule(0x10064, 0x1ffff), // netId 100 (MarkSet=false, as returned by RuleList!) -> keep
		mkListedRule(0x00064, 0x0ffff), // duplicate 100 -> skip
		mkListedRule(0x10066, 0x1ffff), // netId 102 -> keep
		mkListedRule(0x0006b, -1),      // exact 32-bit FRA_FWMARK without FRA_FWMASK -> netId 107 keep
		mkListedRule(0x20000, 0x20000), // mask doesn't cover 0xffff -> skip
		mkListedRule(0x10068, 0x10000), // mask doesn't cover low 16 bits -> skip
		mkListedRule(0x00000, 0x0ffff), // netd fallback 0x0/0xffff -> netId 0 -> skip
	}
	require.Equal(t, []uint32{100, 102, 107}, extractAndroidNetIDsFromRules(rules))

	// Dual-stack + IPv6-only network: netId 108 only present in AF_INET6 rules must be included and deduplicated.
	rules6 := []netlink.Rule{
		mkListedRule(0x10064, 0x1ffff), // duplicate 100 from IPv4
		mkListedRule(0x1006c, 0x1ffff), // IPv6-only netId 108
	}
	require.Equal(t, []uint32{100, 102, 107, 108}, extractAndroidNetIDsFromRuleSets(rules, rules6))
}

func TestIPv6NatFailureCleansLinkLocalBlockBeforeFullBlock(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ndc")

	// Fake ip6tables that fails nat table operations (simulating kernels without ip6table_nat)
	// while succeeding on filter table operations and logging every invocation.
	ip6Log := filepath.Join(dir, "ip6tables.log")
	ip6Script := filepath.Join(dir, "ip6tables")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> \"" + ip6Log + "\"\n" +
		"case \" $* \" in\n" +
		"  *\" -t nat \"*) echo \"ip6tables: Table does not exist\" >&2; exit 1 ;;\n" +
		"  *\" -D OUTPUT \"*) exit 1 ;;\n" +
		"esac\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(ip6Script, []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	origLinkByName := netlinkLinkByName
	origRouteReplace := netlinkRouteReplace
	origRouteDel := netlinkRouteDel
	origRuleAdd := netlinkRuleAdd
	origRuleDel := netlinkRuleDel
	t.Cleanup(func() {
		netlinkLinkByName = origLinkByName
		netlinkRouteReplace = origRouteReplace
		netlinkRouteDel = origRouteDel
		netlinkRuleAdd = origRuleAdd
		netlinkRuleDel = origRuleDel
	})
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: 11}}, nil
	}
	netlinkRouteReplace = func(*netlink.Route) error { return nil }
	netlinkRouteDel = func(*netlink.Route) error { return nil }
	netlinkRuleAdd = func(*netlink.Rule) error { return nil }
	netlinkRuleDel = func(*netlink.Rule) error { return nil }

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"auto_route": true,
			"auto_redirect": false,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}],
		"route": {
			"default_mark": "0x04000000"
		}
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.True(t, h.v4Active)
	require.False(t, h.v6NatActive)
	require.True(t, h.v6BlockActive)

	logStr := string(mustReadFile(t, ip6Log))
	// Must tear down the initial link-local narabox-dns-v6blk chain before installing the full block.
	firstInsert := strings.Index(logStr, "-t filter -I OUTPUT 1 -p udp --dport 53 -j narabox-dns-v6blk")
	secondInsert := strings.LastIndex(logStr, "-t filter -I OUTPUT 1 -p udp --dport 53 -j narabox-dns-v6blk")
	require.Greater(t, firstInsert, -1)
	require.Greater(t, secondInsert, firstInsert)
	between := logStr[firstInsert:secondInsert]
	require.Contains(t, between, "-t filter -X narabox-dns-v6blk")
	// Final installation must be full block (not link-local-only).
	afterSecond := logStr[firstInsert:]
	require.Contains(t, afterSecond, "narabox-dns-v6blk ! -o lo -p udp --dport 53 -j REJECT")
	h.cleanup()
}

func TestAnalyzeRouteDnsHijackAndProofGate(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	origLinkByName := netlinkLinkByName
	origRouteReplace := netlinkRouteReplace
	origRouteDel := netlinkRouteDel
	origRuleAdd := netlinkRuleAdd
	origRuleDel := netlinkRuleDel
	t.Cleanup(func() {
		netlinkLinkByName = origLinkByName
		netlinkRouteReplace = origRouteReplace
		netlinkRouteDel = origRouteDel
		netlinkRuleAdd = origRuleAdd
		netlinkRuleDel = origRuleDel
	})
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: 12, Flags: net.FlagUp}}, nil
	}
	netlinkRouteReplace = func(*netlink.Route) error { return nil }
	netlinkRouteDel = func(*netlink.Route) error { return nil }
	netlinkRuleAdd = func(*netlink.Rule) error { return nil }
	netlinkRuleDel = func(*netlink.Rule) error { return nil }

	// Explicit dns_address + route.rules without any hijack-dns rule must be skipped (refuse blackhole).
	explicitNoHijack := []byte(`{
		"inbounds": [{
			"type": "tun",
			"tag": "tun-in",
			"interface_name": "narabox",
			"auto_route": true,
			"address": ["172.19.0.1/30"],
			"dns_address": ["172.19.0.2"]
		}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [
				{ "action": "sniff" },
				{ "inbound": ["other-in"], "protocol": "dns", "action": "hijack-dns" },
				{ "port": 53, "invert": true, "action": "hijack-dns" }
			]
		}
	}`)
	cfg, err := parseRootDnsConfigForOS(explicitNoHijack, true)
	require.NoError(t, err)
	require.True(t, cfg.hasExplicitDnsAddress)
	require.True(t, cfg.hasRouteRules)
	require.False(t, cfg.hasUdp53Hijack)
	require.False(t, cfg.hasTcp53Hijack)

	h := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns.rules"), cleaned: true, initialCleanDone: true}
	require.NoError(t, h.setupForOSWithOptions(context.Background(), explicitNoHijack, 10350, true, false))
	require.False(t, h.v4Active)
	require.False(t, h.autoRedirectHijackActive)

	// Logical OR hijack-dns rule satisfies both UDP and TCP 53 proof and installs normally.
	explicitWithLogicalHijack := []byte(`{
		"inbounds": [{
			"type": "tun",
			"tag": "tun-in",
			"interface_name": "narabox",
			"auto_route": true,
			"address": ["172.19.0.1/30"],
			"dns_address": ["172.19.0.2"]
		}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [
				{
					"type": "logical",
					"mode": "or",
					"rules": [{ "protocol": "dns" }, { "port": 53 }],
					"action": "hijack-dns"
				}
			]
		}
	}`)
	cfg2, err := parseRootDnsConfigForOS(explicitWithLogicalHijack, true)
	require.NoError(t, err)
	require.True(t, cfg2.hasUdp53Hijack)
	require.True(t, cfg2.hasTcp53Hijack)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), explicitWithLogicalHijack, 10350, true, false))
	require.True(t, h.v4Active)
	h.cleanup()

	// Empty dns_address keeps built-in sing-box 1.15 UDP DNS hijack active even when route.rules lacks hijack-dns.
	defaultDnsNoRule := []byte(`{
		"inbounds": [{
			"type": "tun",
			"tag": "tun-in",
			"interface_name": "narabox",
			"auto_route": true,
			"address": ["172.19.0.1/30"]
		}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [{ "action": "sniff" }]
		}
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), defaultDnsNoRule, 10350, true, false))
	require.True(t, h.v4Active)
	h.cleanup()
}

func TestRootIPv6DataBlockChainInstallAndMutualExclusion(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	ip6Log := filepath.Join(dir, "ip6tables.log")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}

	// IPv4-only TUN + blockIPv6Data=true must install narabox-v6-blk with ICMPv6 link-local NDP preserved.
	v4OnlyCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30"]
		}]
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), v4OnlyCfg, 10350, true, true))
	require.True(t, h.v6DataBlockActive)
	logStr := string(mustReadFile(t, ip6Log))
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -p icmpv6 --icmpv6-type 133 -j RETURN")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -p icmpv6 --icmpv6-type 135 -j RETURN")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -p icmpv6 --icmpv6-type 136 -j RETURN")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -p icmpv6 --icmpv6-type 143 -j RETURN")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -d fe80::/10 -p icmpv6 -j RETURN")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -p udp --dport 53 -j RETURN")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -p tcp --dport 53 -j RETURN")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk ! -o lo -p icmpv6 -j DROP")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk ! -o lo -p tcp -j REJECT --reject-with tcp-reset")
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk ! -o lo -j REJECT --reject-with icmp6-no-route")
	require.Contains(t, logStr, "-t filter -I OUTPUT 1 -j narabox-v6-blk")

	// buildIptablesDeleteChainScript for narabox-v6-blk uses unscoped -D OUTPUT -j narabox-v6-blk.
	delScript := buildIptablesDeleteChainScript("filter", "OUTPUT", naraboxV6DataBlockChain)
	require.Contains(t, delScript, "-D OUTPUT -j narabox-v6-blk")
	require.NotContains(t, delScript, "--dport 53")
	h.cleanup()
	require.False(t, h.v6DataBlockActive)

	// Dual-stack TUN must enforce mutual exclusion and ignore blockIPv6Data=true.
	dualStackCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), dualStackCfg, 10350, true, true))
	require.False(t, h.v6DataBlockActive)
	h.cleanup()
}

func TestVerifyTunInterfaceUpFailClosed(t *testing.T) {
	origLinkByName := netlinkLinkByName
	t.Cleanup(func() { netlinkLinkByName = origLinkByName })

	tunCfg := []byte(`{"inbounds":[{"type":"tun","interface_name":"narabox","address":["172.19.0.1/30"],"dns_mode":"disabled"}]}`)
	noTunCfg := []byte(`{"inbounds":[{"type":"mixed","listen":"127.0.0.1","listen_port":2080}]}`)

	// Non-TUN config passes without touching netlink.
	netlinkLinkByName = func(string) (netlink.Link, error) {
		return nil, os.ErrNotExist
	}
	require.NoError(t, verifyTunInterfaceUp(noTunCfg))

	// Missing TUN link fails closed.
	require.Error(t, verifyTunInterfaceUp(tunCfg))

	// DOWN TUN link fails closed.
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Flags: 0}}, nil
	}
	err := verifyTunInterfaceUp(tunCfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not UP")

	// UP TUN link succeeds.
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Flags: net.FlagUp}}, nil
	}
	require.NoError(t, verifyTunInterfaceUp(tunCfg))
}

func TestReadConfigFromNamedPipeFifoUnlinksImmediately(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "startup.fifo")
	require.NoError(t, unix.Mkfifo(fifoPath, 0o600))

	payload := []byte(`{"log":{"level":"info"}}`)
	writeDone := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			writeDone <- err
			return
		}
		_, err = f.Write(payload)
		closeErr := f.Close()
		if err != nil {
			writeDone <- err
			return
		}
		writeDone <- closeErr
	}()

	got, err := readConfigFromPath(fifoPath)
	require.NoError(t, err)
	require.NoError(t, <-writeDone)
	require.Equal(t, payload, got)
	_, statErr := os.Lstat(fifoPath)
	require.True(t, os.IsNotExist(statErr), "FIFO node must be unlinked immediately after draining")
}

func TestIdleHeapTrimmerCallsPurgeNativeMem(t *testing.T) {
	origRead := readReclaimableHeapBytes
	origFree := freeOSMemory
	origPurge := purgeNativeMem
	t.Cleanup(func() {
		readReclaimableHeapBytes = origRead
		freeOSMemory = origFree
		purgeNativeMem = origPurge
	})
	var freed, purged int
	var lastAggressive bool
	readReclaimableHeapBytes = func() uint64 { return 40 * 1024 * 1024 }
	freeOSMemory = func() { freed++ }
	purgeNativeMem = func(aggressive bool) {
		purged++
		lastAggressive = aggressive
	}
	var trimmer idleHeapTrimmer
	require.True(t, trimmer.maybeTrim(time.Now(), 0))
	require.Equal(t, 1, freed)
	require.Equal(t, 1, purged)
	require.False(t, lastAggressive)
}

func TestReadConfigFromFifoCancelsWithoutWriterAndRejectsEmptyOrOversize(t *testing.T) {
	dir := t.TempDir()

	// 1) Missing writer + ctx cancel must unblock promptly (no SIGTERM deadlock).
	fifoNoWriter := filepath.Join(dir, "nowriter.fifo")
	require.NoError(t, unix.Mkfifo(fifoNoWriter, 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, cancel)
	start := time.Now()
	_, err := readConfigFromPathContext(ctx, fifoNoWriter, 5*time.Second, false)
	require.Error(t, err)
	require.Less(t, time.Since(start), 2*time.Second, "FIFO open must unblock immediately on ctx cancellation")
	_, statErr := os.Lstat(fifoNoWriter)
	require.True(t, os.IsNotExist(statErr), "timed-out/canceled FIFO must be unlinked")

	// 2) 0-byte FIFO payload must return an explicit error.
	fifoEmpty := filepath.Join(dir, "empty.fifo")
	require.NoError(t, unix.Mkfifo(fifoEmpty, 0o600))
	go func() {
		if f, oErr := os.OpenFile(fifoEmpty, os.O_WRONLY, 0); oErr == nil {
			_ = f.Close()
		}
	}()
	_, err = readConfigFromPathContext(context.Background(), fifoEmpty, 2*time.Second, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "empty configuration")

	// 3) Regular file fallback unlinks when unlinkRegular=true.
	fb := filepath.Join(dir, "reload-fallback.json")
	require.NoError(t, os.WriteFile(fb, []byte(`{"log":{}}`), 0o600))
	got, err := readConfigFromPathContext(context.Background(), fb, 2*time.Second, true)
	require.NoError(t, err)
	require.Equal(t, `{"log":{}}`, string(got))
	_, statErr = os.Lstat(fb)
	require.True(t, os.IsNotExist(statErr), "ephemeral fallback file must be unlinked after read")
}

func TestAnalyzeRouteDnsHijackAdversarialEdgeCases(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	origLinkByName := netlinkLinkByName
	origRouteReplace := netlinkRouteReplace
	origRouteDel := netlinkRouteDel
	origRuleAdd := netlinkRuleAdd
	origRuleDel := netlinkRuleDel
	t.Cleanup(func() {
		netlinkLinkByName = origLinkByName
		netlinkRouteReplace = origRouteReplace
		netlinkRouteDel = origRouteDel
		netlinkRuleAdd = origRuleAdd
		netlinkRuleDel = origRuleDel
	})
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: 15, Flags: net.FlagUp}}, nil
	}
	netlinkRouteReplace = func(*netlink.Route) error { return nil }
	netlinkRouteDel = func(*netlink.Route) error { return nil }
	netlinkRuleAdd = func(*netlink.Rule) error { return nil }
	netlinkRuleDel = func(*netlink.Rule) error { return nil }

	// 1) Explicit dns_address + empty route.rules must be skipped (sing-box 1.15 leaves t.dnsHijackAddress empty).
	explicitEmptyRules := []byte(`{
		"inbounds": [{"type": "tun", "tag": "tun-in", "interface_name": "narabox", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {"default_mark": "0x04000000"}
	}`)
	h := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns.rules"), cleaned: true, initialCleanDone: true}
	require.NoError(t, h.setupForOSWithOptions(context.Background(), explicitEmptyRules, 10350, true, false))
	require.False(t, h.v4Active, "explicit dns_address with empty route.rules must not install blackhole DNAT")

	// 2) Preceding terminal rule shadowing port 53 + narrowing domain matcher + protocol:dns without sniff.
	shadowedAndNarrow := []byte(`{
		"inbounds": [{"type": "tun", "interface_name": "narabox", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [
				{"domain": ["only.example"], "action": "hijack-dns"},
				{"inbound": ["other-in"], "port": 53, "action": "hijack-dns"},
				{"protocol": "dns", "action": "hijack-dns"},
				{"port": 53, "action": "reject"},
				{"port": 53, "action": "hijack-dns"}
			]
		}
	}`)
	cfg, err := parseRootDnsConfigForOS(shadowedAndNarrow, true)
	require.NoError(t, err)
	require.False(t, cfg.hasUdp53Hijack)
	require.False(t, cfg.hasTcp53Hijack)

	// 3) Nested logical AND with open-ended port_range ":100" + preceding sniff proves coverage.
	nestedLogical := []byte(`{
		"inbounds": [{"type": "tun", "tag": "tun-in", "interface_name": "narabox", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [
				{"action": "sniff"},
				{
					"type": "logical",
					"mode": "and",
					"rules": [
						{"inbound": ["tun-in"]},
						{"type": "logical", "mode": "or", "rules": [{"port_range": [":100"]}, {"protocol": "dns"}]}
					],
					"action": "hijack-dns"
				}
			]
		}
	}`)
	cfg2, err := parseRootDnsConfigForOS(nestedLogical, true)
	require.NoError(t, err)
	require.True(t, cfg2.hasUdp53Hijack)
	require.True(t, cfg2.hasTcp53Hijack)
}

func TestVerifyTunInterfaceUpNetNsMultiTunAndParseError(t *testing.T) {
	origLinkByName := netlinkLinkByName
	t.Cleanup(func() { netlinkLinkByName = origLinkByName })

	// 1) netns TUN skips root netns netlink check.
	netnsCfg := []byte(`{"inbounds":[{"type":"tun","interface_name":"tun-ns","netns":"customns","address":["172.19.0.1/30"]}]}`)
	netlinkLinkByName = func(string) (netlink.Link, error) { return nil, os.ErrNotExist }
	require.NoError(t, verifyTunInterfaceUp(netnsCfg))

	// 2) Invalid JSON/UID range is NOT silently swallowed.
	badCfg := []byte(`{"inbounds":[{"type":"tun","include_uid_range":["not-a-range"],"address":["172.19.0.1/30"]}]}`)
	require.Error(t, verifyTunInterfaceUp(badCfg))

	// 3) Multi-TUN fails when the second TUN interface is DOWN.
	multiCfg := []byte(`{"inbounds":[{"type":"tun","interface_name":"tun0","address":["172.19.0.1/30"]},{"type":"tun","interface_name":"tun1","address":["172.19.0.5/30"]}]}`)
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		if name == "tun0" {
			return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Flags: net.FlagUp}}, nil
		}
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Flags: 0}}, nil
	}
	err := verifyTunInterfaceUp(multiCfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "tun1")
}

func TestRootIPv6DataBlockFailClosedAndMultiTunExclusion(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	failIp6 := filepath.Join(dir, "ip6tables")
	require.NoError(t, os.WriteFile(failIp6, []byte("#!/bin/sh\necho \"xtables lock\" >&2\nexit 4\n"), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// 1) Explicit blockIPv6Data must fail closed on ip6tables failure (never silently leak).
	v4OnlyCfg := []byte(`{"inbounds":[{"type":"tun","interface_name":"narabox","auto_redirect":true,"dns_mode":"disabled","address":["172.19.0.1/30"]}]}`)
	h := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns.rules"), cleaned: true, initialCleanDone: true}
	err := h.setupForOSWithOptions(context.Background(), v4OnlyCfg, 10350, true, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "setup ipv6 data block")
	require.False(t, h.cleaned)

	// 2) Multi-TUN where second TUN enables IPv6 must enforce mutual exclusion and skip narabox-v6-blk.
	writeFakeBinary(t, dir, "ip6tables")
	h2 := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns2.rules"), cleaned: true, initialCleanDone: true}
	multiTunWithV6 := []byte(`{"inbounds":[{"type":"tun","interface_name":"tun0","dns_mode":"disabled","address":["172.19.0.1/30"]},{"type":"tun","interface_name":"tun1","dns_mode":"disabled","address":["fdfe:dcba:9876::1/126"]}]}`)
	require.NoError(t, h2.setupForOSWithOptions(context.Background(), multiTunWithV6, 10350, true, true))
	require.False(t, h2.v6DataBlockActive)

	// 3) Secondary TUN in a non-root netns with IPv6 must NOT disable root-netns narabox-v6-blk,
	// and DHCPv6 link-local renewals (udp 546->547) must be preserved.
	ip6Log := filepath.Join(dir, "ip6tables.log")
	_ = os.Remove(ip6Log)
	h3 := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns3.rules"), cleaned: true, initialCleanDone: true}
	netnsV6AndRootV4 := []byte(`{"inbounds":[
		{"type":"tun","interface_name":"tun-ns","netns":"isolated","dns_mode":"disabled","address":["172.19.0.5/30","fdfe:dcba:9876::5/126"]},
		{"type":"tun","interface_name":"narabox","auto_redirect":true,"dns_mode":"disabled","address":["172.19.0.1/30"]}
	]}`)
	require.NoError(t, h3.setupForOSWithOptions(context.Background(), netnsV6AndRootV4, 10350, true, true))
	require.True(t, h3.v6DataBlockActive)
	logStr := string(mustReadFile(t, ip6Log))
	require.Contains(t, logStr, "-t filter -A narabox-v6-blk -d fe80::/10 -p udp --sport 546 --dport 547 -j RETURN")
	h3.cleanup()
}

func TestAnalyzeRouteDnsHijackSnifferInvertActionModifiersAndBypass(t *testing.T) {
	// 1) sniff restricted to non-DNS sniffers (["tls","http"]) or logical sniff must NOT unlock protocol:dns.
	nonDnsSnifferCfg := []byte(`{
		"inbounds": [{"type": "tun", "tag": "tun-in", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {
			"rules": [
				{"action": "sniff", "sniffer": ["tls", "http"]},
				{"type": "logical", "mode": "and", "rules": [{"ip_cidr": ["1.1.1.1/32"]}], "action": "sniff"},
				{"protocol": "dns", "action": "hijack-dns"}
			]
		}
	}`)
	cfg1, err := parseRootDnsConfigForOS(nonDnsSnifferCfg, true)
	require.NoError(t, err)
	require.False(t, cfg1.hasUdp53Hijack)
	require.False(t, cfg1.hasTcp53Hijack)

	// 2) sniff scoped to port 53 + sniffer: ["dns"] unlocks protocol:dns.
	dnsSnifferPort53Cfg := []byte(`{
		"inbounds": [{"type": "tun", "tag": "tun-in", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {
			"rules": [
				{"port": 53, "action": "sniff", "sniffer": ["DNS"]},
				{"protocol": "dns", "action": "hijack-dns"}
			]
		}
	}`)
	cfg2, err := parseRootDnsConfigForOS(dnsSnifferPort53Cfg, true)
	require.NoError(t, err)
	require.True(t, cfg2.hasUdp53Hijack)
	require.True(t, cfg2.hasTcp53Hijack)

	// 3) Inverted terminal rule `network: "tcp", invert: true, action: "reject"` shadows UDP/53 only,
	// while terminal rule with action modifier `udp_timeout` before hijack-dns shadows both UDP/TCP 53.
	invertedShadowCfg := []byte(`{
		"inbounds": [{"type": "tun", "tag": "tun-in", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {
			"rules": [
				{"network": "tcp", "invert": true, "action": "reject"},
				{"port": 53, "action": "hijack-dns"}
			]
		}
	}`)
	cfg3, err := parseRootDnsConfigForOS(invertedShadowCfg, true)
	require.NoError(t, err)
	require.False(t, cfg3.hasUdp53Hijack)
	require.True(t, cfg3.hasTcp53Hijack)

	modifierShadowCfg := []byte(`{
		"inbounds": [{"type": "tun", "tag": "tun-in", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {
			"rules": [
				{"port": 53, "outbound": "direct", "udp_timeout": "5s"},
				{"port": 53, "action": "hijack-dns"}
			]
		}
	}`)
	cfg4, err := parseRootDnsConfigForOS(modifierShadowCfg, true)
	require.NoError(t, err)
	require.False(t, cfg4.hasUdp53Hijack)
	require.False(t, cfg4.hasTcp53Hijack)

	// 4) Empty-outbound `action: "bypass"` shadows UDP PreMatch but does NOT shadow TCP matchRule().
	emptyOutboundBypassCfg := []byte(`{
		"inbounds": [{"type": "tun", "tag": "tun-in", "auto_route": true, "address": ["172.19.0.1/30"], "dns_address": ["172.19.0.2"]}],
		"route": {
			"rules": [
				{"port": 53, "action": "bypass"},
				{"port": 53, "action": "hijack-dns"}
			]
		}
	}`)
	cfg5, err := parseRootDnsConfigForOS(emptyOutboundBypassCfg, true)
	require.NoError(t, err)
	require.False(t, cfg5.hasUdp53Hijack)
	require.True(t, cfg5.hasTcp53Hijack)
}

func TestReadReloadConfigPreservesFallbackOnPreCancelAndRejectsConsumedStartupFifo(t *testing.T) {
	dir := t.TempDir()
	fb := filepath.Join(dir, "reload-fallback.json")
	require.NoError(t, os.WriteFile(fb, []byte(`{"log":{}}`), 0o600))

	// Pre-canceled context must NOT consume or delete the fallback file.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := readConfigFromPathContext(canceledCtx, fb, time.Second, true)
	require.ErrorIs(t, err, context.Canceled)
	_, statErr := os.Lstat(fb)
	require.NoError(t, statErr, "pre-canceled read must leave fallback file untouched")

	// After startup consumed startup.fifo, a reload with no staged reload.fifo or fallback file
	// must return errNoReloadConfigPayload cleanly instead of ENOENT on startup.fifo.
	h := &naraboxRootHandler{
		configPath:           filepath.Join(dir, "startup.fifo"),
		startupConfigWasFifo: true,
		reloadFifoPath:       filepath.Join(dir, "reload.fifo"),
		fallbackConfigPath:   filepath.Join(dir, "missing-fallback.json"),
	}
	_, err = h.readReloadConfig(context.Background())
	require.ErrorIs(t, err, errNoReloadConfigPayload)
}

func TestParseRootDnsConfigSkipsNonRootNetNsTun(t *testing.T) {
	cfgBytes := []byte(`{
		"inbounds": [
			{"type": "tun", "tag": "ns-tun", "netns": "isolated", "auto_route": true, "address": ["172.19.1.1/30"]},
			{"type": "tun", "tag": "root-tun", "auto_route": true, "address": ["172.19.0.1/30"]}
		],
		"route": {
			"rules": [
				{"inbound": "root-tun", "port": 53, "action": "hijack-dns"}
			]
		}
	}`)
	cfg, err := parseRootDnsConfigForOS(cfgBytes, true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, "root-tun", cfg.tag)
	require.Equal(t, 1, cfg.hijackTunCount)
	require.True(t, cfg.hasUdp53Hijack)
	require.True(t, cfg.hasTcp53Hijack)

	onlyNetNs := []byte(`{
		"inbounds": [
			{"type": "tun", "tag": "ns-tun", "netns": "isolated", "auto_route": true, "address": ["172.19.1.1/30"]}
		]
	}`)
	cfg2, err := parseRootDnsConfigForOS(onlyNetNs, true)
	require.NoError(t, err)
	require.Nil(t, cfg2)
}

func TestIPv6OnlyAutoRedirectInstallsPostroutingGuardWithoutFilterBlock(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.False(t, h.v6BlockActive)
	require.True(t, h.v6PostGuardActive)

	logStr := string(mustReadFile(t, filepath.Join(dir, "ip6tables.log")))
	require.NotContains(t, logStr, naraboxDnsV6BlockChain)
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -o narabox -j RETURN")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m mark --mark 0x400000/0xe00000 -p udp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m mark --mark 0x800000/0xe00000 -p tcp --dport 53 -j DROP")
	h.cleanup()
	require.False(t, h.v6PostGuardActive)
}

func TestTruncateOversizedFileAppendAndTrimNow(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "root-stderr.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer f.Close()

	_, err = f.WriteString("short line\n")
	require.NoError(t, err)
	require.False(t, truncateOversizedFileAppend(f, 1024, 128), "file under limit must not truncate")

	var sb strings.Builder
	for i := range 200 {
		fmt.Fprintf(&sb, "line-%03d: payload-data-for-log-cap\n", i)
	}
	_, err = f.WriteString(sb.String())
	require.NoError(t, err)
	require.True(t, truncateOversizedFileAppend(f, 512, 160))

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	content := string(data)
	require.True(t, strings.HasPrefix(content, "--- narabox-root log truncated ---\n"))
	require.Contains(t, content, "line-199: payload-data-for-log-cap\n")
	// Subsequent append after O_APPEND truncate must land cleanly with zero NUL sparse hole.
	_, err = f.WriteString("after-truncate\n")
	require.NoError(t, err)
	dataAfter, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.NotContains(t, string(dataAfter), "\x00")
	require.True(t, strings.HasSuffix(string(dataAfter), "after-truncate\n"))

	// Mirror real shell redirection (`>> root-stderr.log 2>&1`): fd is O_WRONLY|O_APPEND, where
	// direct pread() returns EBADF and truncation must reopen /proc/self/fd/<fd> read-only so
	// the banner and trailing log lines are preserved instead of wiping the file empty.
	woPath := filepath.Join(dir, "root-stderr-wronly.log")
	wf, err := os.OpenFile(woPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer wf.Close()
	_, err = wf.WriteString(sb.String())
	require.NoError(t, err)
	require.True(t, truncateOversizedFileAppend(wf, 512, 160))
	woData, err := os.ReadFile(woPath)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(woData), "--- narabox-root log truncated ---\n"))
	require.Contains(t, string(woData), "line-199: payload-data-for-log-cap\n")
	_, err = wf.WriteString("wronly-after\n")
	require.NoError(t, err)
	woDataAfter, err := os.ReadFile(woPath)
	require.NoError(t, err)
	require.NotContains(t, string(woDataAfter), "\x00")
	require.True(t, strings.HasSuffix(string(woDataAfter), "wronly-after\n"))

	// Verify trimNow calls both freeOSMemory and purgeNativeMem and records lastTrim.
	origFree, origPurge := freeOSMemory, purgeNativeMem
	t.Cleanup(func() {
		freeOSMemory, purgeNativeMem = origFree, origPurge
	})
	var freed, purged int
	freeOSMemory = func() { freed++ }
	purgeNativeMem = func(bool) { purged++ }
	var trimmer idleHeapTrimmer
	t0 := time.Unix(2000, 0)
	trimmer.trimNow(t0)
	require.Equal(t, 1, freed)
	require.Equal(t, 1, purged)
	require.Equal(t, t0, trimmer.lastTrim)
}

func TestFlushAndroidDnsCacheCachesUnsupportedNdc(t *testing.T) {
	origList := netlinkRuleList
	ndcFlushDefaultIfUnsupported.Store(false)
	ndcResolverUnsupported.Store(false)
	t.Cleanup(func() {
		netlinkRuleList = origList
		ndcFlushDefaultIfUnsupported.Store(false)
		ndcResolverUnsupported.Store(false)
	})

	mkRule := func(mark uint32) netlink.Rule {
		r := netlink.NewRule()
		r.Mark = mark
		r.Mask = 0x1ffff
		return *r
	}
	netlinkRuleList = func(family int) ([]netlink.Rule, error) {
		if family == unix.AF_INET {
			return []netlink.Rule{mkRule(0x10064), mkRule(0x10065), mkRule(0x10066)}, nil
		}
		return nil, nil
	}

	dir := t.TempDir()
	ndcLog := filepath.Join(dir, "ndc.log")
	ndcScript := "#!/bin/sh\necho \"$*\" >> " + ndcLog + "\necho '500 0 Command not recognized'\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ndc"), []byte(ndcScript), 0o755))
	t.Setenv("PATH", dir)

	flushAndroidDnsCache()
	require.True(t, ndcFlushDefaultIfUnsupported.Load())
	require.True(t, ndcResolverUnsupported.Load())

	lines := strings.Split(strings.TrimSpace(string(mustReadFile(t, ndcLog))), "\n")
	// Stops after flushdefaultif + first flushnet instead of iterating all netIDs.
	require.Len(t, lines, 2)
	require.Equal(t, "resolver flushdefaultif", lines[0])
	require.Equal(t, "resolver flushnet 100", lines[1])

	// Second invocation must skip ndc completely (0 extra forks).
	flushAndroidDnsCache()
	linesAfter := strings.Split(strings.TrimSpace(string(mustReadFile(t, ndcLog))), "\n")
	require.Len(t, linesAfter, 2)
}

func TestHasActiveDnsHijackExcludesIPv6DataBlockOnly(t *testing.T) {
	handler := &naraboxRootHandler{}
	handler.dnsHijack.v6DataBlockActive = true
	require.False(t, handler.hasActiveDnsHijack(), "non-DNS IPv6 data block alone must not suppress DNS cache flush when DNS hijack is disabled")

	handler.dnsHijack.v4Active = true
	require.True(t, handler.hasActiveDnsHijack())
}

func TestBaseDirFileHelpersRejectPlantedFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "planted.fifo")
	require.NoError(t, unix.Mkfifo(fifoPath, 0o600))

	done := make(chan struct{})
	go func() {
		defer close(done)
		err := writeRegularFileNoFollow(fifoPath, []byte("test"), 0o600)
		require.Error(t, err)

		_, err = readSmallRegularFileNoFollow(fifoPath, 64)
		require.Error(t, err)

		h := rootDnsHijack{rulesFile: fifoPath}
		require.False(t, h.cleanupPersistedRulesFile())
		require.True(t, h.persistedRulesUnreadable)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("baseDir file helpers blocked on planted FIFO")
	}
}

func TestInstallV6DataBlockDirtyCleansUpPreviouslyInstalledHijack(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
		v6DataBlockDirty: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"address": ["172.19.0.1/30"],
			"auto_redirect": true
		}]
	}`)
	err := h.setupForOSWithOptions(context.Background(), cfg, 10000, true, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "previous ipv6 data block cleanup did not complete")
	require.False(t, h.v6BlockActive, "v6BlockActive must be rolled back when installV6DataBlock fails on v6DataBlockDirty")
	require.False(t, h.autoRedirectHijackActive)
}

func TestNonAndroidNFTablesAutoRedirectSkipsPhantomTProxyPostGuard(t *testing.T) {
	dir := t.TempDir()
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)
	t.Setenv("DISABLE_NFTABLES", "")

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"],
			"auto_route": true,
			"auto_redirect": true
		}]
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), cfg, 10000, false, false))
	logStr := string(mustReadFile(t, ip6Log))
	require.NotContains(t, logStr, "--mark 0x1/0xffffffff", "non-Android nftables auto_redirect must not install phantom tproxyMark 0x1 DROP rule")
}

func TestV6DataBlockPrefersAutoRedirectTunOverEarlierNonAutoRedirectTun(t *testing.T) {
	dir := t.TempDir()
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [
			{
				"type": "tun",
				"tag": "tun-aux",
				"address": ["172.19.1.1/30"],
				"auto_route": false,
				"auto_redirect": false,
				"dns_mode": "disabled"
			},
			{
				"type": "tun",
				"tag": "tun-main",
				"address": ["172.19.0.1/30"],
				"auto_route": true,
				"auto_redirect": true
			}
		]
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), cfg, 10000, true, true))
	logStr := string(mustReadFile(t, ip6Log))
	require.Contains(t, logStr, "narabox-v6-blk -m mark --mark 0x200000/0x600000 -j RETURN", "must exempt auto_redirect output mark from the auto_redirect TUN")
	require.NotContains(t, logStr, "narabox-v6-blk -m owner --uid-owner 0 -j RETURN", "must not unconditionally exempt UID 0 when an auto_redirect TUN is present")
}

func TestReservedAndroidDefaultMarkNotExemptedInIptablesChains(t *testing.T) {
	dir := t.TempDir()
	ip4Log := filepath.Join(dir, "iptables.log")
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	origLinkByName := netlinkLinkByName
	origRouteReplace := netlinkRouteReplace
	origRuleAdd := netlinkRuleAdd
	origRuleDel := netlinkRuleDel
	origRouteDel := netlinkRouteDel
	t.Cleanup(func() {
		netlinkLinkByName = origLinkByName
		netlinkRouteReplace = origRouteReplace
		netlinkRuleAdd = origRuleAdd
		netlinkRuleDel = origRuleDel
		netlinkRouteDel = origRouteDel
	})
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 42, Name: "tun0", Flags: net.FlagUp}}, nil
	}
	netlinkRouteReplace = func(*netlink.Route) error { return nil }
	netlinkRuleAdd = func(*netlink.Rule) error { return nil }
	netlinkRuleDel = func(*netlink.Rule) error { return nil }
	netlinkRouteDel = func(*netlink.Route) error { return nil }

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	// 0x20000 overlaps Android netd protectedFromVpn; must rely on UID 0 exemption and never emit --mark 0x20000/0x20000.
	cfg := []byte(`{
		"route": { "default_mark": "0x20000" },
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30"],
			"auto_route": true,
			"auto_redirect": false
		}]
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), cfg, 10000, true, true))
	log4 := string(mustReadFile(t, ip4Log))
	log6 := string(mustReadFile(t, ip6Log))
	require.NotContains(t, log4, "--mark 0x20000/0x20000", "IPv4 narabox-dns-out must not exempt Android reserved mark 0x20000")
	require.NotContains(t, log6, "--mark 0x20000/0x20000", "IPv6 narabox-dns-v6blk / narabox-v6-blk must not exempt Android reserved mark 0x20000")
	require.Contains(t, log4, "--uid-owner 0 -j RETURN", "reserved default_mark must fall back to UID 0 exemption")
}

func TestEmptyBlockIPv6SidecarPreservesCLIFlag(t *testing.T) {
	dir := t.TempDir()
	sidecar := filepath.Join(dir, "root-tun.block-ipv6")
	require.NoError(t, os.WriteFile(sidecar, []byte("  \n"), 0o600))
	h := &naraboxRootHandler{
		blockIPv6Data:     true,
		blockIPv6FlagFile: sidecar,
	}
	require.True(t, h.effectiveBlockIPv6Data(), "empty/whitespace sidecar must not override --block-ipv6-data=true")

	require.NoError(t, os.WriteFile(sidecar, []byte("0\n"), 0o600))
	require.False(t, h.effectiveBlockIPv6Data(), "explicit 0 sidecar must override to false")
}

func TestDeviceWakeNotBlockedByDevicePauseReclamation(t *testing.T) {
	dir := t.TempDir()
	ctx := filemanager.WithDefault(context.Background(), dir, dir, -1, -1)
	ctx = include.Context(ctx)
	goodCfg := `{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}]}`

	origFree := freeOSMemory
	origPurge := purgeNativeMem
	unblock := make(chan struct{})
	startedReclaim := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
		freeOSMemory = origFree
		purgeNativeMem = origPurge
	})
	freeOSMemory = func() {
		select {
		case <-startedReclaim:
		default:
			close(startedReclaim)
		}
		<-unblock
	}
	purgeNativeMem = func(bool) {}

	handler := &naraboxRootHandler{ctx: ctx}
	started := daemon.NewStartedService(daemon.ServiceOptions{
		Context: ctx,
		Handler: handler,
	})
	t.Cleanup(func() {
		_ = started.CloseService()
		started.Close()
	})
	handler.startedService = started
	require.NoError(t, started.StartOrReloadService(ctx, goodCfg, nil))

	done := make(chan struct{})
	go func() {
		handler.DevicePause()
		handler.DeviceWake()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DevicePause/DeviceWake blocked behind memory reclamation")
	}
	require.False(t, started.Instance().PauseManager().IsDevicePaused())
	close(unblock)
	require.Eventually(t, func() bool { return !handler.pausePurgeInFlight.Load() }, 2*time.Second, 10*time.Millisecond)
}

func TestV6DataBlockBlocksPort53WhenDnsHijackDisabledAndInstallsForwardChain(t *testing.T) {
	dir := t.TempDir()
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"address": ["172.19.0.1/30"],
			"auto_route": true,
			"auto_redirect": true,
			"dns_mode": "disabled"
		}]
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), cfg, 10350, true, true))
	require.True(t, h.v6DataBlockActive)
	require.True(t, h.v6DataBlockFwdActive)
	logStr := string(mustReadFile(t, ip6Log))
	require.NotContains(t, logStr, "narabox-v6-blk -p udp --dport 53 -j RETURN", "must not allow IPv6 port 53 when narabox-dns-v6blk is inactive")
	require.NotContains(t, logStr, "narabox-v6-blk -p tcp --dport 53 -j RETURN", "must not allow IPv6 port 53 when narabox-dns-v6blk is inactive")
	require.Contains(t, logStr, "-t filter -I FORWARD 1 -j narabox-v6-blk-fwd", "must install filter FORWARD kill-switch chain for tethering")
	require.NotContains(t, logStr, "narabox-v6-blk-fwd -m owner", "FORWARD chain must never emit xt_owner rules")
	delFwd := buildIptablesDeleteChainScript("filter", "FORWARD", naraboxV6DataBlockFwdChain)
	require.Contains(t, delFwd, "-D FORWARD -j narabox-v6-blk-fwd")
	h.cleanup()
	require.False(t, h.v6DataBlockActive)
	require.False(t, h.v6DataBlockFwdActive)
}

func TestV6DataBlockFailsClosedWhenIp6tablesMissing(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	t.Setenv("PATH", dir)
	// Ensure /system/bin/ip6tables isn't accidentally picked on Linux host.
	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"address": ["172.19.0.1/30"],
			"dns_mode": "disabled"
		}]
	}`)
	if resolveBinary("/system/bin/ip6tables", "ip6tables") == "" {
		err := h.setupForOSWithOptions(context.Background(), cfg, 10350, true, true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "ip6tables binary not found")
	}
}

func TestRedirectStderrNoFollowRejectsSymlinkAndFifo(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real-target.txt")
	require.NoError(t, os.WriteFile(target, []byte("secret"), 0o600))

	sym := filepath.Join(dir, "symlink.log")
	require.NoError(t, os.Symlink(target, sym))
	require.Error(t, redirectStderrNoFollow(sym, -1, -1))

	symDir := filepath.Join(dir, "symdir")
	require.NoError(t, os.Symlink(dir, symDir))
	require.Error(t, redirectStderrNoFollow(filepath.Join(symDir, "out.log"), -1, -1))

	fifo := filepath.Join(dir, "planted.fifo")
	require.NoError(t, unix.Mkfifo(fifo, 0o600))
	require.Error(t, redirectStderrNoFollow(fifo, -1, -1))
}

func TestNonAutoRedirectIPv6NatInstallsPostroutingGuard(t *testing.T) {
	dir := t.TempDir()
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	origLinkByName := netlinkLinkByName
	origRouteReplace := netlinkRouteReplace
	origRuleAdd := netlinkRuleAdd
	origRuleDel := netlinkRuleDel
	origRouteDel := netlinkRouteDel
	t.Cleanup(func() {
		netlinkLinkByName = origLinkByName
		netlinkRouteReplace = origRouteReplace
		netlinkRuleAdd = origRuleAdd
		netlinkRuleDel = origRuleDel
		netlinkRouteDel = origRouteDel
	})
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 42, Name: "tun0", Flags: net.FlagUp}}, nil
	}
	netlinkRouteReplace = func(*netlink.Route) error { return nil }
	netlinkRuleAdd = func(*netlink.Rule) error { return nil }
	netlinkRuleDel = func(*netlink.Rule) error { return nil }
	netlinkRouteDel = func(*netlink.Route) error { return nil }

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"route": { "default_mark": "0x04000000" },
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"],
			"auto_route": true,
			"auto_redirect": false
		}]
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), cfg, 10350, true, false))
	require.True(t, h.v6PostGuardActive)
	logStr := string(mustReadFile(t, ip6Log))
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -d fdfe:dcba:9876::2/128 -p udp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -d fdfe:dcba:9876::2/128 -p tcp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -I POSTROUTING 1 -p udp --dport 53 -j narabox-dns-v6guard")
	h.cleanup()
	require.False(t, h.v6PostGuardActive)
}

func TestNonAutoRedirectExternalIPv6NatPostGuardMatchesDnsMark(t *testing.T) {
	dir := t.TempDir()
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	origLinkByName := netlinkLinkByName
	origRouteReplace := netlinkRouteReplace
	origRuleAdd := netlinkRuleAdd
	origRuleDel := netlinkRuleDel
	origRouteDel := netlinkRouteDel
	t.Cleanup(func() {
		netlinkLinkByName = origLinkByName
		netlinkRouteReplace = origRouteReplace
		netlinkRuleAdd = origRuleAdd
		netlinkRuleDel = origRuleDel
		netlinkRouteDel = origRouteDel
	})
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 42, Name: "tun0", Flags: net.FlagUp}}, nil
	}
	netlinkRouteReplace = func(*netlink.Route) error { return nil }
	netlinkRuleAdd = func(*netlink.Rule) error { return nil }
	netlinkRuleDel = func(*netlink.Rule) error { return nil }
	netlinkRouteDel = func(*netlink.Route) error { return nil }

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	// External IPv6 dns_address (outside tunPrefix6) with no default_mark:
	// narabox-dns-mark tags hijacked packets with dnsMark, and narabox-dns-v6guard MUST scope
	// DROP rules to --mark <dnsMark>/<dnsMark> so sing-box's own queries and excluded apps are not blackholed.
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"],
			"dns_address": ["172.19.0.2", "2001:4860:4860::8888"],
			"auto_route": true,
			"auto_redirect": false
		}],
		"route": {
			"rules": [
				{ "action": "sniff" },
				{ "protocol": "dns", "action": "hijack-dns" }
			]
		}
	}`)
	require.NoError(t, h.setupForOSWithOptions(context.Background(), cfg, 10350, true, false))
	require.True(t, h.v6MangleActive)
	require.True(t, h.v6PostGuardActive)
	require.NotZero(t, h.v6ExternalDnsMark)
	markExpr := fmt.Sprintf("0x%x/0x%x", h.v6ExternalDnsMark, h.v6ExternalDnsMark)
	logStr := string(mustReadFile(t, ip6Log))
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m mark --mark "+markExpr+" -d 2001:4860:4860::8888/128 -p udp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m mark --mark "+markExpr+" -d 2001:4860:4860::8888/128 -p tcp --dport 53 -j DROP")
	require.NotContains(t, logStr, "-t mangle -A narabox-dns-v6guard -d 2001:4860:4860::8888/128 -p udp --dport 53 -j DROP")
	h.cleanup()
	require.False(t, h.v6PostGuardActive)
}

func TestTruncateOversizedFileAppendSkipsNonAppendFD(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "non-append.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.Write([]byte(strings.Repeat("a", 2048)))
	require.NoError(t, err)
	// Without O_APPEND, truncating would leave the file offset at 2048 and create a sparse NUL hole.
	require.False(t, truncateOversizedFileAppend(f, 512, 128))
}

func TestDualStackAutoRedirectInstallsIPv4PostroutingGuard(t *testing.T) {
	dir := t.TempDir()
	ip4Log := filepath.Join(dir, "iptables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.True(t, h.v4PostGuardActive)
	require.True(t, h.v6PostGuardActive)
	logStr := string(mustReadFile(t, ip4Log))
	// sing-tun DNATs udp/53 to dns4 and relies on ip_route_me_harder(); oif-bound sockets keep
	// flowi4_oif constrained (fib4_rule_suppress), so the DNATed plaintext query would egress the
	// physical interface. narabox-dns-v4guard must run in mangle POSTROUTING (where -o reflects
	// the post-reroute device) and only drop conntrack-DNAT flows that missed lo and the TUN.
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v4guard -o lo -j RETURN")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v4guard -o narabox -j RETURN")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v4guard -m conntrack --ctstate DNAT -j DROP")
	require.Contains(t, logStr, "-t mangle -I POSTROUTING 1 -p udp --dport 53 -j narabox-dns-v4guard")
	require.Contains(t, logStr, "-t mangle -I POSTROUTING 1 -p tcp --dport 53 -j narabox-dns-v4guard")
	// Never destination-based: a dst match would blackhole sing-box's own and excluded apps'
	// direct queries when dns_address points at an external resolver.
	require.NotContains(t, logStr, "narabox-dns-v4guard -d ")

	delScript := buildIptablesDeleteChainScript("mangle", "POSTROUTING", naraboxDnsV4GuardChain)
	require.Contains(t, delScript, "-D POSTROUTING -p udp --dport 53 -j narabox-dns-v4guard")
	require.Contains(t, delScript, "-D POSTROUTING -p tcp --dport 53 -j narabox-dns-v4guard")

	h.cleanup()
	require.False(t, h.v4PostGuardActive)
	require.True(t, h.cleaned)
	logAfter := string(mustReadFile(t, ip4Log))
	require.Contains(t, logAfter, "-t mangle -S narabox-dns-v4guard")
	require.Contains(t, logAfter, "-t mangle -F narabox-dns-v4guard")
	require.Contains(t, logAfter, "-t mangle -X narabox-dns-v4guard")
}

func TestAutoRedirectSkipsIPv4PostGuardWhenTunUnresolved(t *testing.T) {
	dir := t.TempDir()
	ip4Log := filepath.Join(dir, "iptables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	origLinkList := netlinkLinkList
	origLinkByName := netlinkLinkByName
	t.Cleanup(func() {
		netlinkLinkList = origLinkList
		netlinkLinkByName = origLinkByName
	})
	// No interface_name configured and the address scan finds nothing: the TUN name is unknown.
	netlinkLinkList = func() ([]netlink.Link, error) { return nil, nil }
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return nil, unix.ENODEV
	}

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.False(t, h.v4PostGuardActive)
	require.False(t, h.v4PostGuardTouched)
	require.True(t, h.v6PostGuardActive)
	// Without "-o <tunIface> RETURN" the DROP rule would blackhole every rerouted DNS packet,
	// so no jump may be installed at all; with nothing touched, iptables is never forked.
	_, statErr := os.Stat(ip4Log)
	require.True(t, os.IsNotExist(statErr), "unresolved tun must not touch the ipv4 guard chain")
}

func TestAutoRedirectIPv4PostGuardFailureIsNonFatalAndRollsBackChain(t *testing.T) {
	dir := t.TempDir()
	ip4Log := filepath.Join(dir, "iptables.log")
	// Reject only the POSTROUTING jump insertion so the chain body installs but cannot be hooked.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "iptables"), []byte(`#!/bin/sh
hook=0
guard=0
insert=0
skip=0
for a in "$@"; do
  if [ "$skip" = "1" ]; then skip=0; continue; fi
  case "$a" in
    -w|-t) skip=1 ;;
    -I) insert=1 ;;
    POSTROUTING) hook=1 ;;
    narabox-dns-v4guard) guard=1 ;;
  esac
done
echo "$*" >> `+ip4Log+`
if [ "$hook" = "1" ] && [ "$guard" = "1" ] && [ "$insert" = "1" ]; then
  exit 1
fi
for a in "$@"; do
  if [ "$a" = "-D" ]; then exit 1; fi
done
exit 0
`), 0o755))
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	// A non-cancellation guard failure must not tear down the working auto_redirect DNS hijack.
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.False(t, h.v4PostGuardActive)
	require.False(t, h.v4PostGuardDirty)
	require.True(t, h.autoRedirectHijackActive)
	require.True(t, h.v6PostGuardActive)
	// applyChainSteps' sequential fallback tears the half-installed chain down itself.
	logStr := string(mustReadFile(t, ip4Log))
	require.Contains(t, logStr, "-t mangle -X narabox-dns-v4guard")
}

func TestNonAutoRedirectIPv4PostGuardScopesToConntrackDNAT(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)
	dir := t.TempDir()
	ip4Log := filepath.Join(dir, "iptables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	origLinkByName := netlinkLinkByName
	t.Cleanup(func() { netlinkLinkByName = origLinkByName })
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 42, Name: "tun0", Flags: net.FlagUp}}, nil
	}

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	// External IPv4 dns_address with default_mark: narabox-dns-mark tags hijacked flows, but the
	// guard must stay conntrack-scoped so sing-box's own and excluded apps' direct queries to
	// 223.5.5.5:53 (never DNATed) keep flowing even if the mark chain is absent.
	cfg := []byte(`{
		"route": {
			"default_mark": "0x04000000",
			"rules": [
				{ "action": "sniff" },
				{ "protocol": "dns", "action": "hijack-dns" }
			]
		},
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30"],
			"dns_address": ["223.5.5.5"],
			"auto_route": true
		}]
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.True(t, h.v4Active)
	require.True(t, h.v4MangleActive)
	require.True(t, h.v4PostGuardActive)
	logStr := string(mustReadFile(t, ip4Log))
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v4guard -o tun0 -j RETURN")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v4guard -m conntrack --ctstate DNAT -j DROP")
	require.NotContains(t, logStr, "narabox-dns-v4guard -d 223.5.5.5")
	require.NotContains(t, logStr, "narabox-dns-v4guard -m mark")
	h.cleanup()
	require.False(t, h.v4PostGuardActive)
	require.True(t, h.cleaned)
}

func TestNonAutoRedirectExternalIPv6LegacyFallbackPostGuardScopesToConntrackDNAT(t *testing.T) {
	dir := t.TempDir()
	ip6Log := filepath.Join(dir, "ip6tables.log")
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	origLinkByName := netlinkLinkByName
	origRouteReplace := netlinkRouteReplace
	origRuleAdd := netlinkRuleAdd
	origRuleDel := netlinkRuleDel
	origRouteDel := netlinkRouteDel
	t.Cleanup(func() {
		netlinkLinkByName = origLinkByName
		netlinkRouteReplace = origRouteReplace
		netlinkRuleAdd = origRuleAdd
		netlinkRuleDel = origRuleDel
		netlinkRouteDel = origRouteDel
	})
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 42, Name: "tun0", Flags: net.FlagUp}}, nil
	}
	netlinkRouteReplace = func(*netlink.Route) error { return nil }
	netlinkRuleAdd = func(*netlink.Rule) error { return nil }
	netlinkRuleDel = func(*netlink.Rule) error { return nil }
	netlinkRouteDel = func(*netlink.Route) error { return nil }

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	// default_mark occupies every Android-free fwmark bit, so allocateExternalDnsMarkForOS yields
	// 0 and setupIPv6Nat falls back to the legacy fwmark goto guard while mangle stays available.
	cfg := []byte(`{
		"route": {
			"default_mark": "0x1CE00000",
			"rules": [
				{ "action": "sniff" },
				{ "protocol": "dns", "action": "hijack-dns" }
			]
		},
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"],
			"dns_address": ["172.19.0.2", "2001:4860:4860::8888"],
			"auto_route": true
		}]
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.True(t, h.v6NatActive)
	require.False(t, h.v6MangleActive)
	require.Zero(t, h.v6ExternalDnsMark)
	require.True(t, h.v6PostGuardActive)
	logStr := string(mustReadFile(t, ip6Log))
	// Excluded apps' direct queries to the external resolver are not DNATed; only hijacked
	// (DNAT) flows that failed to reroute may be dropped.
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m conntrack --ctstate DNAT -d 2001:4860:4860::8888/128 -p udp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m conntrack --ctstate DNAT -d 2001:4860:4860::8888/128 -p tcp --dport 53 -j DROP")
	require.NotContains(t, logStr, "-t mangle -A narabox-dns-v6guard -d 2001:4860:4860::8888/128")
	h.cleanup()
	require.False(t, h.v6PostGuardActive)
}

func TestTcpMssClampInstallsOwnerScopedChainsAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
		tcpMSS:           defaultTcpMss,
	}
	require.NoError(t, h.setupForOS(context.Background(), []byte(`{}`), 10350, true))
	require.True(t, h.mssOutActive)
	require.True(t, h.mssInActive)
	logStr := string(mustReadFile(t, filepath.Join(dir, "iptables.log")))
	markExpr := "0x10000000/0x10000000"
	require.Contains(t, logStr, "-t mangle -A narabox-mss-out -m owner --uid-owner 0 -p tcp --tcp-flags SYN,RST SYN -j CONNMARK --set-xmark "+markExpr)
	require.Contains(t, logStr, "-t mangle -A narabox-mss-out -m owner --uid-owner 0 -p tcp --tcp-flags SYN,RST SYN -j TCPMSS --set-mss 1160")
	require.Contains(t, logStr, "-t mangle -I OUTPUT 1 -p tcp --tcp-flags SYN,RST SYN -j narabox-mss-out")
	require.Contains(t, logStr, "-t mangle -A narabox-mss-in -m connmark --mark "+markExpr+" -p tcp --tcp-flags SYN,RST SYN -j TCPMSS --set-mss 1160")
	require.Contains(t, logStr, "-t mangle -I PREROUTING 1 -p tcp --tcp-flags SYN,RST SYN -j narabox-mss-in")
	require.Contains(t, string(mustReadFile(t, filepath.Join(dir, "ip6tables.log"))), "narabox-mss-out")
	require.NotContains(t, logStr, "--clamp-mss-to-pmtu")

	h.cleanup()
	require.False(t, h.mssOutActive)
	require.False(t, h.mssInActive)
	after := string(mustReadFile(t, filepath.Join(dir, "iptables.log")))
	require.Contains(t, after, "-t mangle -S narabox-mss-out")
	require.Contains(t, after, "-t mangle -X narabox-mss-in")
	require.Contains(t, buildIptablesDeleteChainScript("mangle", "OUTPUT", naraboxMssOutChain), "-D OUTPUT -p tcp --tcp-flags SYN,RST SYN -j narabox-mss-out")
	require.Contains(t, buildIptablesDeleteChainScript("mangle", "PREROUTING", naraboxMssInChain), "-D PREROUTING -p tcp --tcp-flags SYN,RST SYN -j narabox-mss-in")
}

func TestDeleteChainFullyRemovesTcpMssHooks(t *testing.T) {
	dir := t.TempDir()
	iptLog := filepath.Join(dir, "ipt.log")
	state := filepath.Join(dir, "removed")
	iptPath := filepath.Join(dir, "iptables")
	// No sibling iptables-restore, so the fallback sequential path runs. The fake kernel accepts
	// only the exact SYN-scoped hook spec and reports it gone afterward.
	require.NoError(t, os.WriteFile(iptPath, []byte(`#!/bin/sh
echo "$*" >> `+iptLog+`
case "$*" in
  *"-D OUTPUT -p tcp --tcp-flags SYN,RST SYN -j narabox-mss-out"*)
    if [ -f `+state+` ]; then exit 1; fi
    : > `+state+`
    exit 0 ;;
  *"-D "*)
    exit 1 ;;
esac
exit 0
`), 0o755))
	ok := deleteChainFullyContext(context.Background(), iptPath, "mangle", "OUTPUT", naraboxMssOutChain)
	require.True(t, ok)
	out := string(mustReadFile(t, iptLog))
	require.Contains(t, out, "-D OUTPUT -p tcp --tcp-flags SYN,RST SYN -j narabox-mss-out")
	require.Contains(t, out, "-X narabox-mss-out")
}

func TestTcpMssClampDisabledByDefaultAndRejectsOutOfRange(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)
	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	require.NoError(t, h.setupForOS(context.Background(), []byte(`{}`), 10350, true))
	require.False(t, h.mssOutActive)
	_, statErr := os.Stat(filepath.Join(dir, "iptables.log"))
	require.True(t, os.IsNotExist(statErr), "clamp disabled must not touch iptables")
	_, err := normalizeTcpMss(536)
	require.NoError(t, err)
	_, err = normalizeTcpMss(1460)
	require.NoError(t, err)
	_, err = normalizeTcpMss(0)
	require.NoError(t, err)
	_, err = normalizeTcpMss(535)
	require.Error(t, err)
	_, err = normalizeTcpMss(1461)
	require.Error(t, err)
}
