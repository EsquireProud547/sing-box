//go:build linux

package naraboxroot

import (
	"context"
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
	naraboxDnsOutChain      = "narabox-dns-out"
	naraboxDnsMarkChain     = "narabox-dns-mark"
	naraboxDnsV6BlockChain  = "narabox-dns-v6blk"
	androidReservedMarkMask = uint32(0xE31FFFFF)
	androidSecureVPNMask    = uint32(0x20000)
	maxChainDeletePasses    = 32
	iptablesCommandTimeout  = 15 * time.Second
)

// Options configures a narabox-root daemon instance.
type Options struct {
	ConfigFile        string
	BaseDir           string
	WorkingDir        string
	TempDir           string
	UID               int
	GID               int
	LogMaxLines       int
	PIDFile           string
	OOMKillerEnabled  bool
	OOMKillerDisabled bool
	OOMMemoryLimit    uint64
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
	fs.StringVar(&opts.BaseDir, "base-dir", "", "base directory for command.sock")
	fs.StringVar(&opts.WorkingDir, "working-dir", "", "working directory for cache and rule-sets")
	fs.StringVar(&opts.TempDir, "temp-dir", "", "temporary directory")
	fs.IntVar(&opts.UID, "uid", -1, "target Android app UID for socket and cache ownership")
	fs.IntVar(&opts.GID, "gid", -1, "target Android app GID for socket and cache ownership")
	fs.IntVar(&opts.LogMaxLines, "log-max-lines", 3000, "maximum retained log lines")
	fs.StringVar(&opts.PIDFile, "pid-file", "", "optional PID file path")
	fs.BoolVar(&opts.OOMKillerEnabled, "oom-killer-enabled", false, "enable sing-box OOM killer and memory pressure hooks")
	fs.BoolVar(&opts.OOMKillerDisabled, "oom-killer-disabled", false, "keep OOM monitor/pressure active without killing")
	fs.Uint64Var(&opts.OOMMemoryLimit, "oom-memory-limit", 0, "optional OOM memory limit in bytes")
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
		configPath: configPath,
		appUID:     opts.UID,
		ctx:        ctx,
		cancel:     cancel,
		stopChan:   make(chan struct{}),
		dnsHijack: rootDnsHijack{
			rulesFile: filepath.Join(absBaseDir, "root-tun-dns.rules"),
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
			runtimeDebug.SetMemoryLimit(int64(runtimeLimit))
			defer runtimeDebug.SetMemoryLimit(math.MaxInt64)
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

	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		failCleanup()
		return E.Cause(err, "read config")
	}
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
	handler.lastGoodConfig = append([]byte(nil), configBytes...)
	if stopped, stopErr := startupInterrupted(); stopped {
		return stopErr
	}
	if err := handler.setupDnsHijack(ctx, configBytes); err != nil {
		failCleanup()
		if termSignaled.Load() {
			return nil
		}
		return E.Cause(err, "setup root dns hijack")
	}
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

	if ctx.Err() != nil {
		grpcServer.Stop()
		if stopped, stopErr := startupInterrupted(); stopped {
			return stopErr
		}
	}
	if err := os.Rename(stagingSockPath, sockPath); err != nil {
		grpcServer.Stop()
		failCleanup()
		return E.Cause(err, "publish command socket")
	}

	// Watchdog: if the owning Android app has no remaining processes (force-stop, uninstall,
	// SIGKILL of app process), stop cleanly so TUN/iptables rules do not outlive the app forever.
	// Piggyback post-burst idle heap trimming onto the same tick (zero extra goroutines/timers).
	watchdogWakeChan := make(chan struct{}, 1)
	if runtime.GOOS == "android" && opts.UID >= 0 {
		var heapTrimmer idleHeapTrimmer
		go runAppUIDWatchdogWithHooks(ctx, opts.UID, handler.desiredPaused.Load, watchdogWakeChan, func() {
			if handler.stopping.Load() || handler.desiredPaused.Load() {
				return
			}
			activeConns := 0
			if inst := startedService.Instance(); inst != nil {
				if cm := service.FromContext[adapter.ConnectionManager](inst.Context()); cm != nil {
					activeConns = cm.Count()
				} else if tm := inst.TrafficManager(); tm != nil {
					activeConns = tm.ConnectionsLen()
				}
			}
			heapTrimmer.maybeTrim(time.Now(), activeConns)
		}, func() {
			_ = handler.ServiceStop()
		})
	}

	// Single reload worker coalesces burst SIGHUP signals (1 in-flight + at most 1 queued)
	// without spawning unbounded goroutines or blocking SIGTERM/ServiceStop.
	reloadWorkChan := make(chan struct{}, 1)
	go runReloadWorker(ctx, reloadWorkChan, func(reloadCtx context.Context) error {
		if reloadErr := handler.ServiceReload(reloadCtx); reloadErr != nil {
			log.StdLogger().Error(E.Cause(reloadErr, "reload root tun service"))
			return reloadErr
		}
		return nil
	})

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

	startupDone.Store(true)
	// Handle Doze pause/wake transitions on a dedicated worker so waiting on reloadMu
	// during an in-flight reload never blocks the main event loop from handling stop signals.
	go runPauseWorker(ctx, pauseNotify, applyPendingPause)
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
