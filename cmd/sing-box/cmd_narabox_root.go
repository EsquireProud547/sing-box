//go:build linux

package main

import (
	"context"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sagernet/sing-box/daemon"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/service/filemanager"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

const (
	naraboxDnsOutChain      = "narabox-dns-out"
	naraboxDnsV6BlockChain  = "narabox-dns-v6blk"
	defaultRootTunMark      = uint32(0x04000000)
	androidReservedMarkMask = uint32(0xE31FFFFF)
	maxChainDeletePasses    = 32
	iptablesCommandTimeout  = 15 * time.Second
)

var (
	naraboxConfigFile  string
	naraboxBaseDir     string
	naraboxWorkingDir  string
	naraboxTempDir     string
	naraboxUID         int
	naraboxGID         int
	naraboxLogMaxLines int
	naraboxPIDFile     string
)

var commandNaraboxRoot = &cobra.Command{
	Use:    "narabox-root",
	Short:  "Run sing-box as NaraBox root TUN daemon",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		if err := runNaraboxRoot(cmd); err != nil {
			log.Fatal(err)
		}
	},
}

func init() {
	commandNaraboxRoot.Flags().StringVar(&naraboxConfigFile, "config-file", "", "path to compiled sing-box JSON configuration")
	commandNaraboxRoot.Flags().StringVar(&naraboxBaseDir, "base-dir", "", "base directory for command.sock")
	commandNaraboxRoot.Flags().StringVar(&naraboxWorkingDir, "working-dir", "", "working directory for cache and rule-sets")
	commandNaraboxRoot.Flags().StringVar(&naraboxTempDir, "temp-dir", "", "temporary directory")
	commandNaraboxRoot.Flags().IntVar(&naraboxUID, "uid", -1, "target Android app UID for socket and cache ownership")
	commandNaraboxRoot.Flags().IntVar(&naraboxGID, "gid", -1, "target Android app GID for socket and cache ownership")
	commandNaraboxRoot.Flags().IntVar(&naraboxLogMaxLines, "log-max-lines", 3000, "maximum retained log lines")
	commandNaraboxRoot.Flags().StringVar(&naraboxPIDFile, "pid-file", "", "optional PID file path")
	mainCommand.AddCommand(commandNaraboxRoot)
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
	pidFile, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	defer pidFile.Close()
	info, err := pidFile.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return E.New("pid file is not a regular file")
	}
	if err = pidFile.Truncate(0); err != nil {
		return err
	}
	_, err = pidFile.WriteString(strconv.Itoa(pid))
	return err
}

func runNaraboxRoot(cmd *cobra.Command) error {
	configPath := naraboxConfigFile
	explicitFlag := naraboxConfigFile != "" || cmd.Flags().Changed("config-file")
	if !explicitFlag && cmd.Flags().Changed("config") && len(configPaths) > 0 {
		configPath = configPaths[0]
		explicitFlag = true
	}
	if !explicitFlag || configPath == "" {
		return E.New("--config-file is required")
	}
	// Resolve absolute path before chdir into working dir.
	absConfigPath, err := filepath.Abs(configPath)
	if err != nil {
		return E.Cause(err, "resolve config path")
	}
	configPath = absConfigPath
	if naraboxBaseDir == "" {
		return E.New("--base-dir is required")
	}
	if naraboxWorkingDir == "" {
		return E.New("--working-dir is required")
	}
	absBaseDir, err := filepath.Abs(naraboxBaseDir)
	if err != nil {
		return E.Cause(err, "resolve base dir")
	}
	absWorkingDir, err := filepath.Abs(naraboxWorkingDir)
	if err != nil {
		return E.Cause(err, "resolve working dir")
	}
	tempDir := naraboxTempDir
	if tempDir == "" {
		tempDir = os.TempDir()
	}
	absTempDir, err := filepath.Abs(tempDir)
	if err != nil {
		return E.Cause(err, "resolve temp dir")
	}
	tempDir = absTempDir
	pidFilePath := naraboxPIDFile
	if pidFilePath != "" {
		absPIDFile, pidAbsErr := filepath.Abs(pidFilePath)
		if pidAbsErr != nil {
			return E.Cause(pidAbsErr, "resolve pid file path")
		}
		pidFilePath = absPIDFile
	}

	// Register signals before any side effects so SIGTERM/SIGINT during startup cancels the
	// startup context and still runs failCleanup instead of the default immediate exit.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigChan := make(chan os.Signal, 4)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	sigDone := make(chan struct{})
	defer func() {
		close(sigDone)
		signal.Stop(sigChan)
	}()
	termChan := make(chan struct{}, 1)
	hupChan := make(chan struct{}, 1)
	var handlerPtr atomic.Pointer[naraboxRootHandler]
	var startupDone atomic.Bool
	go func() {
		for {
			select {
			case sig := <-sigChan:
				switch sig {
				case syscall.SIGINT, syscall.SIGTERM:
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
				}
			case <-sigDone:
				return
			}
		}
	}()

	if err := os.MkdirAll(absBaseDir, 0o755); err != nil {
		return E.Cause(err, "create base dir")
	}
	if err := os.MkdirAll(absWorkingDir, 0o755); err != nil {
		return E.Cause(err, "create working dir")
	}
	lockFile, err := acquireInstanceLock(absBaseDir)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return E.Cause(ctxErr, "startup interrupted")
	}
	if err := os.Chdir(absWorkingDir); err != nil {
		return E.Cause(err, "chdir working dir")
	}

	ctx = filemanager.WithDefault(ctx, absWorkingDir, tempDir, naraboxUID, naraboxGID)
	// Match libbox/boxdd: let daemon's deprecated.ContextWithCollector report warnings
	// to the UI instead of fatally terminating the daemon via stderrManager.
	// Do NOT register adapter.PlatformInterface so protocol/tun uses native Linux/Android TUN + auto_route/auto_redirect.
	ctx = include.Context(ctx)

	handler := &naraboxRootHandler{
		configPath: configPath,
		ctx:        ctx,
		cancel:     cancel,
		stopChan:   make(chan struct{}),
		dnsHijack: rootDnsHijack{
			rulesFile: filepath.Join(absBaseDir, "root-tun-dns.rules"),
		},
	}
	handlerPtr.Store(handler)
	startedService := daemon.NewStartedService(daemon.ServiceOptions{
		Context:     ctx,
		Handler:     handler,
		LogMaxLines: naraboxLogMaxLines,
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
		handler.cleanupDnsHijack()
		handler.closeServices()
		startedService.Close()
		flushAndroidDnsCache()
		cleanupPIDFile()
		if naraboxUID >= 0 || naraboxGID >= 0 {
			chownRecursive(absWorkingDir, naraboxUID, naraboxGID)
		}
	}

	if pidFilePath != "" {
		if pidErr := writePIDFile(pidFilePath, os.Getpid()); pidErr != nil {
			log.StdLogger().Warn("write pid file failed: ", pidErr)
		}
	}

	startupInterrupted := func() error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return nil
	}

	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		failCleanup()
		return E.Cause(err, "read config")
	}
	if ctxErr := startupInterrupted(); ctxErr != nil {
		failCleanup()
		return E.Cause(ctxErr, "startup interrupted")
	}
	if err := startedService.StartOrReloadService(ctx, string(configBytes), nil); err != nil {
		failCleanup()
		return E.Cause(err, "start root tun service")
	}
	handler.lastGoodConfig = append([]byte(nil), configBytes...)
	if ctxErr := startupInterrupted(); ctxErr != nil {
		failCleanup()
		return E.Cause(ctxErr, "startup interrupted")
	}
	if err := handler.setupDnsHijack(ctx, configBytes); err != nil {
		failCleanup()
		return E.Cause(err, "setup root dns hijack")
	}
	if ctxErr := startupInterrupted(); ctxErr != nil {
		failCleanup()
		return E.Cause(ctxErr, "startup interrupted")
	}

	sockPath := filepath.Join(absBaseDir, "command.sock")
	_ = os.Remove(sockPath)
	oldUmask := unix.Umask(0o077)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{
		Name: sockPath,
		Net:  "unix",
	})
	unix.Umask(oldUmask)
	if err != nil {
		failCleanup()
		return E.Cause(err, "listen command socket")
	}
	if naraboxUID >= 0 || naraboxGID >= 0 {
		if chownErr := os.Chown(sockPath, naraboxUID, naraboxGID); chownErr != nil {
			_ = listener.Close()
			_ = os.Remove(sockPath)
			failCleanup()
			return E.Cause(chownErr, "chown command socket")
		}
	}
	if err := os.Chmod(sockPath, 0o660); err != nil {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		failCleanup()
		return E.Cause(err, "chmod command socket")
	}
	if ctxErr := startupInterrupted(); ctxErr != nil {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		failCleanup()
		return E.Cause(ctxErr, "startup interrupted")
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

	// Watchdog: if the owning Android app has no remaining processes (force-stop, uninstall,
	// SIGKILL of app process), stop cleanly so TUN/iptables rules do not outlive the app forever.
	if runtime.GOOS == "android" && naraboxUID >= 0 {
		go runAppUIDWatchdog(ctx, naraboxUID, func() {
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
		common.Close(listener)
		flushAndroidDnsCache()
		_ = os.Remove(sockPath)
		cleanupPIDFile()
		if naraboxUID >= 0 || naraboxGID >= 0 {
			chownRecursive(absWorkingDir, naraboxUID, naraboxGID)
		}
	}

	startupDone.Store(true)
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
			// Run reload off the signal loop so SIGTERM/SIGINT and ServiceStop stay responsive;
			// ServiceReload serializes concurrent reloads with reloadMu.
			go func() {
				if reloadErr := handler.ServiceReload(ctx); reloadErr != nil {
					log.StdLogger().Error(E.Cause(reloadErr, "reload root tun service"))
				}
			}()
		}
	}
}
