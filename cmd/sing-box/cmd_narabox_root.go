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
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, E.Cause(err, "open instance lock file")
	}
	if err = unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		return nil, E.Cause(err, "another narabox-root instance is already running")
	}
	_ = lockFile.Truncate(0)
	_, _ = lockFile.WriteString(strconv.Itoa(os.Getpid()))
	return lockFile, nil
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
	if err := os.Chdir(absWorkingDir); err != nil {
		return E.Cause(err, "chdir working dir")
	}

	ctx := context.Background()
	ctx = filemanager.WithDefault(ctx, absWorkingDir, tempDir, naraboxUID, naraboxGID)
	// Match libbox/boxdd: let daemon's deprecated.ContextWithCollector report warnings
	// to the UI instead of fatally terminating the daemon via stderrManager.
	// Do NOT register adapter.PlatformInterface so protocol/tun uses native Linux/Android TUN + auto_route/auto_redirect.
	ctx = include.Context(ctx)
	ctx, cancel := context.WithCancel(ctx)

	handler := &naraboxRootHandler{
		configPath: configPath,
		ctx:        ctx,
		cancel:     cancel,
		stopChan:   make(chan struct{}),
		dnsHijack: rootDnsHijack{
			rulesFile: filepath.Join(absBaseDir, "root-tun-dns.rules"),
		},
	}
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
		if naraboxPIDFile != "" {
			_ = os.Remove(naraboxPIDFile)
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

	if naraboxPIDFile != "" {
		_ = os.WriteFile(naraboxPIDFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}

	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		failCleanup()
		return E.Cause(err, "read config")
	}
	if err := startedService.StartOrReloadService(ctx, string(configBytes), nil); err != nil {
		failCleanup()
		return E.Cause(err, "start root tun service")
	}
	handler.lastGoodConfig = append([]byte(nil), configBytes...)
	if err := handler.setupDnsHijack(configBytes); err != nil {
		failCleanup()
		return E.Cause(err, "setup root dns hijack")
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
	_ = os.Chmod(sockPath, 0o660)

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

	sigChan := make(chan os.Signal, 4)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigChan)

	for {
		select {
		case <-handler.stopChan:
			cleanup()
			return nil
		case sig := <-sigChan:
			switch sig {
			case syscall.SIGHUP:
				// Run reload off the signal loop so SIGTERM/SIGINT and ServiceStop stay responsive;
				// ServiceReload serializes concurrent reloads with reloadMu.
				go func() {
					if reloadErr := handler.ServiceReload(ctx); reloadErr != nil {
						log.StdLogger().Error(E.Cause(reloadErr, "reload root tun service"))
					}
				}()
			case syscall.SIGINT, syscall.SIGTERM:
				cleanup()
				return nil
			}
		}
	}
}
