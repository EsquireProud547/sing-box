//go:build linux

package naraboxroot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	runtimeDebug "runtime/debug"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/daemon"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/service/oomkiller"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/filemanager"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

const (
	naraboxDnsOutChain         = "narabox-dns-out"
	naraboxDnsMarkChain        = "narabox-dns-mark"
	naraboxDnsV6BlockChain     = "narabox-dns-v6blk"
	naraboxDnsV6GuardChain     = "narabox-dns-v6guard"
	naraboxDnsV4GuardChain     = "narabox-dns-v4guard"
	naraboxV6DataBlockChain    = "narabox-v6-blk"
	naraboxV6DataBlockFwdChain = "narabox-v6-blk-fwd"
	naraboxMssOutChain         = "narabox-mss-out"
	naraboxMssInChain          = "narabox-mss-in"
	naraboxMssConnmark         = uint32(0x10000000)
	defaultTcpMss              = uint(1160)
	minTcpMss                  = uint(536)
	maxTcpMss                  = uint(1460)
	androidReservedMarkMask    = uint32(0xE31FFFFF)
	maxChainDeletePasses       = 32
	iptablesCommandTimeout     = 15 * time.Second
	desiredNoFileLimit         = uint64(65536)
	maxConfigFileBytes         = int64(32 * 1024 * 1024)
	fifoReadTimeout            = 10 * time.Second
	defaultAndroidGCPercent    = 50
	defaultAndroidMaxProcs     = 4
)

// Options configures a narabox-root daemon instance.
type Options struct {
	ConfigFile         string
	ReloadFifo         string
	FallbackConfigFile string
	BaseDir            string
	WorkingDir         string
	TempDir            string
	UID                int
	GID                int
	LogMaxLines        int
	PIDFile            string
	StderrLog          string
	OOMKillerEnabled   bool
	OOMKillerDisabled  bool
	OOMMemoryLimit     uint64
	BlockIPv6Data      bool
	TCPMSS             uint
}

// RunArgs parses CLI-style arguments (as invoked by the Android launcher or CLI) and runs the daemon.
func RunArgs(args []string) error {
	if len(args) > 0 && args[0] == "version" {
		_, _ = fmt.Fprintln(os.Stdout, "sing-box version", C.Version)
		return nil
	}
	if len(args) > 0 && args[0] == "narabox-root" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("narabox-root", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		opts       Options
		altConfig  string
		altConfig2 string
	)
	fs.StringVar(&opts.ConfigFile, "config-file", "", "path to compiled sing-box JSON configuration")
	fs.StringVar(&altConfig, "config", "", "fallback config path")
	fs.StringVar(&altConfig2, "c", "", "fallback config path")
	fs.StringVar(&opts.ReloadFifo, "reload-fifo", "", "optional FIFO path for zero-disk reload config delivery")
	fs.StringVar(&opts.FallbackConfigFile, "fallback-config-file", "", "optional ephemeral fallback file when reload FIFO is unavailable")
	fs.StringVar(&opts.BaseDir, "base-dir", "", "base directory for command.sock")
	fs.StringVar(&opts.WorkingDir, "working-dir", "", "working directory for cache and rule-sets")
	fs.StringVar(&opts.TempDir, "temp-dir", "", "temporary directory")
	fs.IntVar(&opts.UID, "uid", -1, "target Android app UID for socket and cache ownership")
	fs.IntVar(&opts.GID, "gid", -1, "target Android app GID for socket and cache ownership")
	fs.IntVar(&opts.LogMaxLines, "log-max-lines", 3000, "maximum retained log lines")
	fs.StringVar(&opts.PIDFile, "pid-file", "", "optional PID file path")
	fs.StringVar(&opts.StderrLog, "stderr-log", "", "optional stderr/stdout log file path opened safely with O_NOFOLLOW")
	fs.BoolVar(&opts.OOMKillerEnabled, "oom-killer-enabled", false, "enable sing-box OOM killer and memory pressure hooks")
	fs.BoolVar(&opts.OOMKillerDisabled, "oom-killer-disabled", false, "keep OOM monitor/pressure active without killing")
	fs.Uint64Var(&opts.OOMMemoryLimit, "oom-memory-limit", 0, "optional OOM memory limit in bytes")
	fs.BoolVar(&opts.BlockIPv6Data, "block-ipv6-data", false, "block non-DNS IPv6 outbound traffic when IPv6 TUN is disabled")
	fs.UintVar(&opts.TCPMSS, "tcp-mss", defaultTcpMss, "clamp TCP MSS of the daemon's own connections against path-MTU blackholes (0 disables)")
	if err := fs.Parse(args); err != nil {
		return E.Cause(err, "parse narabox-root flags")
	}
	if opts.ConfigFile == "" {
		if altConfig != "" {
			opts.ConfigFile = altConfig
		} else if altConfig2 != "" {
			opts.ConfigFile = altConfig2
		}
	}
	return Run(opts)
}

// redirectStderrNoFollow safely opens logPath with O_NOFOLLOW|O_NONBLOCK (rejecting symlinks,
// FIFOs, and symlinked parent directories) and duplicates it onto stdout/stderr so the launching
// root shell never needs a symlink-following `>>` redirect in an app-writable directory.
func redirectStderrNoFollow(logPath string, uid, gid int) error {
	parentInfo, err := os.Lstat(filepath.Dir(logPath))
	if err != nil {
		return E.Cause(err, "lstat stderr log parent dir")
	}
	if !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
		return E.New("stderr log parent is not a real directory")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return E.Cause(err, "open stderr log")
	}
	fd := int(f.Fd())
	stdoutFd := int(os.Stdout.Fd())
	stderrFd := int(os.Stderr.Fd())
	closeOpened := true
	defer func() {
		if closeOpened {
			_ = f.Close()
		}
	}()
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		if statErr != nil {
			return E.Cause(statErr, "stat stderr log")
		}
		return E.New("stderr log is not a regular file")
	}
	if uid >= 0 || gid >= 0 {
		_ = f.Chown(uid, gid)
	}
	if fd != stdoutFd {
		if err = unix.Dup2(fd, stdoutFd); err != nil {
			return E.Cause(err, "dup2 stdout")
		}
	}
	if fd != stderrFd {
		if err = unix.Dup2(fd, stderrFd); err != nil {
			return E.Cause(err, "dup2 stderr")
		}
	}
	if fd == stdoutFd || fd == stderrFd {
		// f itself is stdout or stderr (parent started with fd 1/2 closed); keep it open.
		closeOpened = false
	}
	return nil
}

// acquireInstanceLock takes an exclusive advisory lock in baseDir so a second narabox-root
// instance cannot unlink the live socket, overwrite the PID file, or fight over shared
// narabox-* iptables chains. The kernel releases the lock automatically on process exit.
func acquireInstanceLock(baseDir string) (*os.File, error) {
	lockPath := filepath.Join(baseDir, "root-tun.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, E.Cause(err, "open instance lock file")
	}
	info, statErr := lockFile.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		_ = lockFile.Close()
		if statErr != nil {
			return nil, E.Cause(statErr, "stat instance lock file")
		}
		return nil, E.New("instance lock file is not a regular file")
	}
	if err = unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		return nil, E.Cause(err, "another narabox-root instance is already running")
	}
	_ = lockFile.Truncate(0)
	_, _ = lockFile.WriteString(strconv.Itoa(os.Getpid()))
	return lockFile, nil
}

// writePIDFile writes pid without following symlinks (baseDir may be app-controlled).
func writePIDFile(path string, pid int) error {
	return writeRegularFileNoFollow(path, []byte(strconv.Itoa(pid)), 0o644)
}

// raiseFileDescriptorLimit raises RLIMIT_NOFILE up to target (best-effort; root raises hard limit too)
// so high-concurrency proxy workloads never exhaust FDs and stall command.sock or DNS sockets.
func raiseFileDescriptorLimit(target uint64) {
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rl); err != nil {
		log.StdLogger().Warn("get RLIMIT_NOFILE failed: ", err)
		return
	}
	if rl.Cur >= target {
		return
	}
	next := rl
	next.Cur = target
	if next.Max < target {
		next.Max = target
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &next); err != nil {
		if rl.Max > rl.Cur {
			next.Cur = min(target, rl.Max)
			next.Max = rl.Max
			if err2 := unix.Setrlimit(unix.RLIMIT_NOFILE, &next); err2 == nil {
				return
			}
		}
		log.StdLogger().Warn("raise RLIMIT_NOFILE from ", rl.Cur, " to ", target, " failed: ", err)
	}
}

func normalizeTcpMss(value uint) (uint, error) {
	if value == 0 {
		return 0, nil
	}
	if value < minTcpMss || value > maxTcpMss {
		return 0, E.New("tcp mss ", value, " out of range [", minTcpMss, ", ", maxTcpMss, "] or 0 to disable")
	}
	return value, nil
}

func isNamedPipe(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeNamedPipe != 0
}

func isRegularFileNoFollow(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

// readConfigFromPath reads configuration bytes from a regular file or named pipe (FIFO) with
// a default timeout (retained for callers/tests without an explicit context).
func readConfigFromPath(path string) ([]byte, error) {
	return readConfigFromPathContext(context.Background(), path, fifoReadTimeout, false)
}

// readConfigFromPathContext reads configuration bytes from a regular file or named pipe (FIFO)
// safely: verifies file type after open via f.Stat() (eliminating Lstat->Open TOCTOU), rejects
// payloads > maxConfigFileBytes explicitly instead of silently truncating, unlinks FIFOs (and
// optional ephemeral fallback files) immediately, and cancels/unblocks FIFO open/read on ctx
// cancellation or timeout so SIGTERM can never deadlock waiting for a missing writer.
func readConfigFromPathContext(parent context.Context, path string, timeout time.Duration, unlinkRegular bool) ([]byte, error) {
	if ctxErr := parent.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, E.New("refusing to read config symlink")
	}
	isFifo := info.Mode()&os.ModeNamedPipe != 0
	if !isFifo && !info.Mode().IsRegular() {
		return nil, E.New("config path is neither a regular file nor a FIFO")
	}

	if !isFifo {
		f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		st, statErr := f.Stat()
		if statErr != nil || !st.Mode().IsRegular() {
			_ = f.Close()
			if statErr != nil {
				return nil, statErr
			}
			return nil, E.New("config path changed to non-regular file")
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxConfigFileBytes+1))
		_ = f.Close()
		if unlinkRegular {
			_ = os.Remove(path)
		}
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(data)) > maxConfigFileBytes {
			return nil, E.New("configuration exceeds maximum size (32 MiB)")
		}
		return data, nil
	}

	if timeout <= 0 {
		timeout = fifoReadTimeout
	}
	readCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	type openResult struct {
		f   *os.File
		err error
	}
	openCh := make(chan openResult, 1)
	go func() {
		f, openErr := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
		openCh <- openResult{f: f, err: openErr}
	}()

	var f *os.File
	select {
	case res := <-openCh:
		if res.err != nil {
			return nil, res.err
		}
		f = res.f
	case <-readCtx.Done():
		// Unblock the goroutine stuck in open(O_RDONLY) by pairing it with a non-blocking
		// O_WRONLY open. Retry briefly before unlinking so we do not race with a reader goroutine
		// that has not entered openat() yet, and always drain openCh so no FD can leak.
		opened := false
		deadline := time.Now().Add(500 * time.Millisecond)
		for {
			if curInfo, statErr := os.Lstat(path); statErr == nil && curInfo.Mode()&os.ModeNamedPipe != 0 && os.SameFile(info, curInfo) {
				if dummyW, wErr := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0); wErr == nil {
					_ = dummyW.Close()
				}
			}
			select {
			case res := <-openCh:
				if res.f != nil {
					_ = res.f.Close()
				}
				opened = true
			case <-time.After(20 * time.Millisecond):
			}
			if opened || !time.Now().Before(deadline) {
				break
			}
		}
		if afterInfo, afterErr := os.Lstat(path); afterErr == nil && afterInfo.Mode()&os.ModeNamedPipe != 0 && os.SameFile(info, afterInfo) {
			_ = os.Remove(path)
		}
		if !opened {
			go func() {
				if res := <-openCh; res.f != nil {
					_ = res.f.Close()
				}
			}()
		}
		return nil, E.Cause(readCtx.Err(), "waiting for config FIFO writer")
	}

	st, statErr := f.Stat()
	if statErr != nil || st.Mode()&os.ModeNamedPipe == 0 {
		_ = f.Close()
		if statErr != nil {
			return nil, statErr
		}
		return nil, E.New("config FIFO path changed to non-FIFO")
	}
	// Unlink the FIFO node right after opening so the path vanishes from disk immediately,
	// verifying inode identity so a concurrently replaced FIFO is never unlinked.
	if curInfo, curErr := os.Lstat(path); curErr == nil && curInfo.Mode()&os.ModeNamedPipe != 0 && os.SameFile(st, curInfo) {
		_ = os.Remove(path)
	}

	stopClose := context.AfterFunc(readCtx, func() {
		_ = f.Close()
	})
	data, readErr := io.ReadAll(io.LimitReader(f, maxConfigFileBytes+1))
	stopClose()
	_ = f.Close()
	if readCtx.Err() != nil {
		return nil, E.Cause(readCtx.Err(), "reading config FIFO")
	}
	if readErr != nil {
		return nil, readErr
	}
	if int64(len(data)) > maxConfigFileBytes {
		return nil, E.New("configuration exceeds maximum size (32 MiB)")
	}
	if len(data) == 0 {
		return nil, E.New("empty configuration from FIFO")
	}
	return data, nil
}

func readSmallRegularFileNoFollow(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, E.New("not a regular file")
	}
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

// bindCommandSocket creates sockPath with mode 0660 atomically via umask and adjusts
// ownership with Lchown so a symlink race in app-writable baseDir cannot chown/chmod
// an arbitrary file outside baseDir.
func bindCommandSocket(sockPath string, uid, gid int) (*net.UnixListener, error) {
	_ = os.Remove(sockPath)
	oldUmask := unix.Umask(0o117)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{
		Name: sockPath,
		Net:  "unix",
	})
	unix.Umask(oldUmask)
	if err != nil {
		return nil, E.Cause(err, "listen command socket")
	}
	info, statErr := os.Lstat(sockPath)
	if statErr != nil || info.Mode()&os.ModeSocket == 0 {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		if statErr != nil {
			return nil, E.Cause(statErr, "stat command socket")
		}
		return nil, E.New("command socket path is not a unix socket")
	}
	if uid >= 0 || gid >= 0 {
		if chownErr := lchown(sockPath, uid, gid); chownErr != nil {
			_ = listener.Close()
			_ = os.Remove(sockPath)
			return nil, E.Cause(chownErr, "chown command socket")
		}
	}
	return listener, nil
}

// Run starts and runs the narabox-root daemon until stopped by signal, gRPC ServiceStop, or watchdog.
func Run(opts Options) error {
	if opts.ConfigFile == "" {
		return E.New("--config-file is required")
	}
	tcpMSS, err := normalizeTcpMss(opts.TCPMSS)
	if err != nil {
		return E.Cause(err, "--tcp-mss")
	}
	// Resolve all user-provided paths to absolute paths before chdir into working dir.
	configPath, err := filepath.Abs(opts.ConfigFile)
	if err != nil {
		return E.Cause(err, "resolve config path")
	}
	if opts.BaseDir == "" {
		return E.New("--base-dir is required")
	}
	if opts.WorkingDir == "" {
		return E.New("--working-dir is required")
	}
	absBaseDir, err := filepath.Abs(opts.BaseDir)
	if err != nil {
		return E.Cause(err, "resolve base dir")
	}
	absWorkingDir, err := filepath.Abs(opts.WorkingDir)
	if err != nil {
		return E.Cause(err, "resolve working dir")
	}
	tempDir := opts.TempDir
	if tempDir == "" {
		tempDir = os.TempDir()
	}
	absTempDir, err := filepath.Abs(tempDir)
	if err != nil {
		return E.Cause(err, "resolve temp dir")
	}
	tempDir = absTempDir
	pidFilePath := opts.PIDFile
	if pidFilePath != "" {
		absPIDFile, pidAbsErr := filepath.Abs(pidFilePath)
		if pidAbsErr != nil {
			return E.Cause(pidAbsErr, "resolve pid file path")
		}
		pidFilePath = absPIDFile
	}
	reloadFifoPath := opts.ReloadFifo
	if reloadFifoPath != "" {
		absReloadFifo, fifoAbsErr := filepath.Abs(reloadFifoPath)
		if fifoAbsErr != nil {
			return E.Cause(fifoAbsErr, "resolve reload fifo path")
		}
		reloadFifoPath = absReloadFifo
	}
	fallbackConfigPath := opts.FallbackConfigFile
	if fallbackConfigPath != "" {
		absFallback, fbAbsErr := filepath.Abs(fallbackConfigPath)
		if fbAbsErr != nil {
			return E.Cause(fbAbsErr, "resolve fallback config path")
		}
		fallbackConfigPath = absFallback
	}
	if opts.StderrLog != "" {
		absStderrLog, logAbsErr := filepath.Abs(opts.StderrLog)
		if logAbsErr != nil {
			return E.Cause(logAbsErr, "resolve stderr log path")
		}
		if err := redirectStderrNoFollow(absStderrLog, opts.UID, opts.GID); err != nil {
			return err
		}
	}
	raiseFileDescriptorLimit(desiredNoFileLimit)
	if runtime.GOOS == "android" {
		// Tune Go GC target and scheduler width on mobile SoCs when not overridden via env:
		// GOGC=50 trims steady/peak anonymous heap ~25-35%, and capping GOMAXPROCS at 4 avoids
		// spawning 8 per-core multi_queue TUN engines/epolls/slab pools on octa-core phones.
		if os.Getenv("GOGC") == "" {
			prevGOGC := runtimeDebug.SetGCPercent(defaultAndroidGCPercent)
			defer runtimeDebug.SetGCPercent(prevGOGC)
		}
		if os.Getenv("GOMAXPROCS") == "" && runtime.GOMAXPROCS(0) > defaultAndroidMaxProcs {
			prevProcs := runtime.GOMAXPROCS(defaultAndroidMaxProcs)
			defer runtime.GOMAXPROCS(prevProcs)
		}
	}
	logMaxLines := opts.LogMaxLines
	if logMaxLines <= 0 {
		logMaxLines = 3000
	}

	// Register signals before any side effects so SIGTERM/SIGINT during startup cancels the
	// startup context and still runs failCleanup instead of the default immediate exit.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigChan := make(chan os.Signal, 8)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1, syscall.SIGUSR2)
	sigDone := make(chan struct{})
	defer func() {
		close(sigDone)
		signal.Stop(sigChan)
	}()
	termChan := make(chan struct{}, 1)
	hupChan := make(chan struct{}, 1)
	pauseNotify := make(chan struct{}, 1)
	var (
		handlerPtr   atomic.Pointer[naraboxRootHandler]
		startupDone  atomic.Bool
		termSignaled atomic.Bool
		pendingPause atomic.Int32 // 0 = unchanged, 1 = paused, 2 = awake
	)
	notifyPause := func(paused bool) {
		if paused {
			pendingPause.Store(1)
		} else {
			pendingPause.Store(2)
		}
		select {
		case pauseNotify <- struct{}{}:
		default:
		}
	}
	go func() {
		for {
			select {
			case sig := <-sigChan:
				switch sig {
				case syscall.SIGINT, syscall.SIGTERM:
					termSignaled.Store(true)
					select {
					case termChan <- struct{}{}:
					default:
					}
					cancel()
					if h := handlerPtr.Load(); h != nil {
						h.stopping.Store(true)
						h.cancel()
					}
				case syscall.SIGHUP:
					if !startupDone.Load() {
						log.StdLogger().Warn("SIGHUP during startup ignored")
						continue
					}
					select {
					case hupChan <- struct{}{}:
					default:
					}
				case syscall.SIGUSR1:
					notifyPause(true)
				case syscall.SIGUSR2:
					notifyPause(false)
				}
			case <-sigDone:
				return
			}
		}
	}()

	if err := os.MkdirAll(absBaseDir, 0o755); err != nil {
		return E.Cause(err, "create base dir")
	}
	// Ensure the app UID owns baseDir even when narabox-root creates it first (e.g. via
	// boot script), so the non-root app can later delete stale socket/dirty markers inside it.
	chownDirNoFollow(absBaseDir, opts.UID, opts.GID)
	if err := os.MkdirAll(absWorkingDir, 0o755); err != nil {
		return E.Cause(err, "create working dir")
	}
	lockFile, err := acquireInstanceLock(absBaseDir)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if termSignaled.Load() {
			return nil
		}
		return E.Cause(ctxErr, "startup interrupted")
	}
	if err := os.Chdir(absWorkingDir); err != nil {
		return E.Cause(err, "chdir working dir")
	}

	// Bind command.sock on a staging path before starting sing-box goroutines so
	// bindCommandSocket's process-wide unix.Umask(0o117) cannot strip execute bits from
	// concurrently created cache/rule-set dirs. Publish it atomically to command.sock only
	// after StartOrReloadService, DNS hijack setup, and grpcServer.Serve are ready so
	// clients probing command.sock never observe an unready daemon.
	sockPath := filepath.Join(absBaseDir, "command.sock")
	stagingSockPath := sockPath + ".tmp"
	_ = os.Remove(sockPath)
	listener, err := bindCommandSocket(stagingSockPath, opts.UID, opts.GID)
	if err != nil {
		return err
	}
	var listenerClosed atomic.Bool
	closeListener := func() {
		if listenerClosed.CompareAndSwap(false, true) {
			common.Close(listener)
			_ = os.Remove(stagingSockPath)
			_ = os.Remove(sockPath)
		}
	}

	ctx = filemanager.WithDefault(ctx, absWorkingDir, tempDir, opts.UID, opts.GID)
	// Match libbox/boxdd: let daemon's deprecated.ContextWithCollector report warnings
	// to the UI instead of fatally terminating the daemon via stderrManager.
	// Do NOT register adapter.PlatformInterface so protocol/tun uses native Linux/Android TUN + auto_route/auto_redirect.
	ctx = include.Context(ctx)

	handler := &naraboxRootHandler{
		configPath:         configPath,
		reloadFifoPath:     reloadFifoPath,
		fallbackConfigPath: fallbackConfigPath,
		blockIPv6Data:      opts.BlockIPv6Data,
		blockIPv6FlagFile:  filepath.Join(absBaseDir, "root-tun.block-ipv6"),
		appUID:             opts.UID,
		ctx:                ctx,
		cancel:             cancel,
		stopChan:           make(chan struct{}),
		dnsHijack: rootDnsHijack{
			rulesFile: filepath.Join(absBaseDir, "root-tun-dns.rules"),
			tcpMSS:    tcpMSS,
		},
	}
	// Always keep sing-box's adaptive memory monitor active: when the user did not enable an
	// explicit OOM limit, run in monitor-only available-memory mode (killerDisabled=true,
	// limit=0) so sing-tun's native Go stack gets MemoryPressure slab shrinking and automatic
	// idle FreeOSMemory() without ever killing user connections.
	effectiveOOMEnabled := true
	effectiveOOMDisabled := true
	effectiveOOMLimit := uint64(0)
	if opts.OOMKillerEnabled {
		effectiveOOMDisabled = opts.OOMKillerDisabled
		effectiveOOMLimit = opts.OOMMemoryLimit
		if effectiveOOMLimit > 0 {
			runtimeLimit := oomkiller.RuntimeMemoryLimit(effectiveOOMLimit)
			if runtimeLimit > math.MaxInt64 {
				runtimeLimit = math.MaxInt64
			}
			prevLimit := runtimeDebug.SetMemoryLimit(int64(runtimeLimit))
			defer runtimeDebug.SetMemoryLimit(prevLimit)
		}
	}

	handlerPtr.Store(handler)
	startedService := daemon.NewStartedService(daemon.ServiceOptions{
		Context:           ctx,
		Handler:           handler,
		LogMaxLines:       logMaxLines,
		OOMKillerEnabled:  effectiveOOMEnabled,
		OOMKillerDisabled: effectiveOOMDisabled,
		OOMMemoryLimit:    effectiveOOMLimit,
	})
	handler.startedService = startedService
	managedService := daemon.NewManagedService(daemon.ManagedServiceOptions{
		Handler: handler,
	})

	cleanupPIDFile := func() {
		if pidFilePath != "" {
			_ = os.Remove(pidFilePath)
		}
	}
	failCleanup := func() {
		handler.stopping.Store(true)
		handler.cancel()
		handler.cleanupDnsHijackIfNeeded()
		handler.closeServices()
		startedService.Close()
		closeListener()
		flushAndroidDnsCache()
		cleanupPIDFile()
		if opts.UID >= 0 || opts.GID >= 0 {
			chownRecursive(absWorkingDir, opts.UID, opts.GID)
		}
	}

	if pidFilePath != "" {
		if pidErr := writePIDFile(pidFilePath, os.Getpid()); pidErr != nil {
			log.StdLogger().Warn("write pid file failed: ", pidErr)
		}
	}

	startupInterrupted := func() (bool, error) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			failCleanup()
			if termSignaled.Load() {
				return true, nil
			}
			return true, E.Cause(ctxErr, "startup interrupted")
		}
		return false, nil
	}

	startupIsFifo := isNamedPipe(configPath)
	configBytes, err := readConfigFromPathContext(ctx, configPath, fifoReadTimeout, false)
	if err != nil {
		failCleanup()
		if termSignaled.Load() {
			return nil
		}
		return E.Cause(err, "read config")
	}
	handler.startupConfigWasFifo = startupIsFifo
	if stopped, stopErr := startupInterrupted(); stopped {
		return stopErr
	}
	if err := startedService.StartOrReloadService(ctx, string(configBytes), nil); err != nil {
		failCleanup()
		if termSignaled.Load() {
			return nil
		}
		return E.Cause(err, "start root tun service")
	}
	if err := verifyTunInterfaceUp(configBytes); err != nil {
		failCleanup()
		if termSignaled.Load() {
			return nil
		}
		return E.Cause(err, "root tun readiness check")
	}
	if stopped, stopErr := startupInterrupted(); stopped {
		return stopErr
	}
	initialBlockIPv6 := handler.effectiveBlockIPv6Data()
	if err := handler.setupDnsHijackWithBlock(ctx, configBytes, initialBlockIPv6); err != nil {
		failCleanup()
		if termSignaled.Load() {
			return nil
		}
		return E.Cause(err, "setup root dns hijack")
	}
	handler.lastGoodConfig = append([]byte(nil), configBytes...)
	handler.lastGoodBlockIPv6Data = initialBlockIPv6
	handler.schedulePostLoadTrim(time.Now())
	if stopped, stopErr := startupInterrupted(); stopped {
		return stopErr
	}

	grpcServer := grpc.NewServer(
		grpc.ChainUnaryInterceptor(daemon.UnaryLocaleInterceptor),
		grpc.ChainStreamInterceptor(daemon.StreamLocaleInterceptor),
	)
	daemon.RegisterStartedServiceServer(grpcServer, startedService)
	daemon.RegisterManagedServiceServer(grpcServer, managedService)
	healthServer := health.NewServer()
	healthServer.SetServingStatus(daemon.StartedService_ServiceDesc.ServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
	healthServer.SetServingStatus(daemon.ManagedService_ServiceDesc.ServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(grpcServer, healthServer)

	go func() {
		_ = grpcServer.Serve(listener)
	}()

	watchdogWakeChan := make(chan struct{}, 1)

	// Single reload worker coalesces burst SIGHUP signals (1 in-flight + at most 1 queued)
	// without spawning unbounded goroutines or blocking SIGTERM/ServiceStop.
	reloadWorkChan := make(chan struct{}, 1)
	go runReloadWorker(ctx, reloadWorkChan, func(reloadCtx context.Context) error {
		if reloadErr := handler.ServiceReload(reloadCtx); reloadErr != nil {
			if errors.Is(reloadErr, errNoReloadConfigPayload) {
				log.StdLogger().Warn("SIGHUP reload skipped: ", reloadErr)
				return nil
			}
			log.StdLogger().Error(E.Cause(reloadErr, "reload root tun service"))
			return reloadErr
		}
		return nil
	})

	applyPendingPause := func() {
		switch pendingPause.Swap(0) {
		case 1:
			handler.DevicePause()
		case 2:
			handler.DeviceWake()
			select {
			case watchdogWakeChan <- struct{}{}:
			default:
			}
		}
	}

	if ctx.Err() != nil {
		grpcServer.Stop()
		if stopped, stopErr := startupInterrupted(); stopped {
			return stopErr
		}
	}
	// Mark startup complete right before publishing command.sock so a client polling
	// command.sock cannot send SIGHUP into the "during startup" window, while keeping
	// runPauseWorker unstarted until after publish+recheck so failCleanup() cannot race it.
	startupDone.Store(true)
	if err := os.Rename(stagingSockPath, sockPath); err != nil {
		grpcServer.Stop()
		failCleanup()
		return E.Cause(err, "publish command socket")
	}
	if ctx.Err() != nil {
		grpcServer.Stop()
		if stopped, stopErr := startupInterrupted(); stopped {
			return stopErr
		}
	}
	// Handle Doze pause/wake transitions on a dedicated worker so waiting on reloadMu
	// during an in-flight reload never blocks the main event loop from handling stop signals.
	// Any SIGUSR1/SIGUSR2 received before this point is buffered in pendingPause and drained
	// immediately when runPauseWorker starts.
	go runPauseWorker(ctx, pauseNotify, applyPendingPause)

	// Watchdog: if the owning Android app has no remaining processes (force-stop, uninstall,
	// SIGKILL of app process), stop cleanly so TUN/iptables rules do not outlive the app forever.
	// Piggyback post-burst/post-load idle heap trimming and stderr log capping onto the same tick
	// (zero extra goroutines/timers).
	if runtime.GOOS == "android" && opts.UID >= 0 {
		var heapTrimmer idleHeapTrimmer
		go runAppUIDWatchdogWithHooks(ctx, opts.UID, handler.desiredPaused.Load, watchdogWakeChan, func() {
			if handler.stopping.Load() || handler.desiredPaused.Load() {
				return
			}
			now := time.Now()
			rotateStderrLogIfNeeded()
			if dueNs := handler.postLoadTrimAtNs.Load(); dueNs > 0 && now.UnixNano() >= dueNs {
				if handler.postLoadTrimAtNs.CompareAndSwap(dueNs, 0) {
					heapTrimmer.trimNow(now)
					return
				}
			}
			activeConns := 0
			if inst := startedService.Instance(); inst != nil {
				if cm := service.FromContext[adapter.ConnectionManager](inst.Context()); cm != nil {
					activeConns = cm.Count()
				} else if tm := inst.TrafficManager(); tm != nil {
					activeConns = tm.ConnectionsLen()
				}
			}
			heapTrimmer.maybeTrim(now, activeConns)
		}, func() {
			_ = handler.ServiceStop()
		})
	}

	cleanup := func() {
		handler.stopping.Store(true)
		// Cancel before waiting for reloadMu so an in-flight reload aborts promptly.
		handler.cancel()
		handler.reloadMu.Lock()
		handler.cleanupDnsHijack()
		handler.closeServices()
		startedService.Close()
		handler.reloadMu.Unlock()

		stopped := make(chan struct{})
		go func() {
			grpcServer.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			grpcServer.Stop()
		}
		closeListener()
		flushAndroidDnsCache()
		cleanupPIDFile()
		if opts.UID >= 0 || opts.GID >= 0 {
			chownRecursive(absWorkingDir, opts.UID, opts.GID)
		}
	}

	for {
		select {
		case <-handler.stopChan:
			cleanup()
			return nil
		case <-termChan:
			cleanup()
			return nil
		case <-ctx.Done():
			cleanup()
			return nil
		case <-hupChan:
			select {
			case reloadWorkChan <- struct{}{}:
			default:
			}
		}
	}
}

func runPauseWorker(ctx context.Context, notify <-chan struct{}, applyFn func()) {
	// Drain any Doze signal that arrived before startup finished.
	if ctx.Err() != nil {
		return
	}
	applyFn()
	for {
		select {
		case <-ctx.Done():
			return
		case <-notify:
			if ctx.Err() != nil {
				return
			}
			applyFn()
		}
	}
}

func runReloadWorker(ctx context.Context, queue <-chan struct{}, reloadFn func(context.Context) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-queue:
			if ctx.Err() != nil {
				return
			}
			_ = reloadFn(ctx)
		}
	}
}
