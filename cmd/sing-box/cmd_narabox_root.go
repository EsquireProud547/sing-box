//go:build linux

package main

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sagernet/netlink"
	"github.com/sagernet/sing-box/daemon"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/common/ranges"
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

// Indirections for unit tests so they never touch host netlink state.
var (
	netlinkRouteReplace = netlink.RouteReplace
	netlinkRouteDel     = netlink.RouteDel
	netlinkRuleAdd      = netlink.RuleAdd
	netlinkRuleDel      = netlink.RuleDel
	netlinkLinkByName   = netlink.LinkByName
	netlinkLinkList     = netlink.LinkList
	netlinkAddrList     = netlink.AddrList
)

type naraboxRootHandler struct {
	configPath     string
	ctx            context.Context
	cancel         context.CancelFunc
	startedService *daemon.StartedService
	stopOnce       sync.Once
	stopChan       chan struct{}
	reloadMu       sync.Mutex
	stopping       atomic.Bool
	lastGoodConfig []byte
	dnsMu          sync.Mutex
	dnsHijack      rootDnsHijack
}

func (h *naraboxRootHandler) setupDnsHijack(configBytes []byte) error {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	return h.dnsHijack.setup(configBytes, naraboxUID)
}

func (h *naraboxRootHandler) cleanupDnsHijack() {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	h.dnsHijack.cleanup()
}

func (h *naraboxRootHandler) WriteDebugMessage(message string) {
	log.StdLogger().Debug(message)
}

func (h *naraboxRootHandler) ConnectSSHAgent() (int32, error) {
	return -1, E.New("ssh agent unavailable in root daemon")
}

func (h *naraboxRootHandler) ServiceStop() error {
	h.stopOnce.Do(func() {
		close(h.stopChan)
	})
	return nil
}

func (h *naraboxRootHandler) closeServices() {
	// CloseService is internally serialized and idempotent; do not guard with sync.Once
	// because a failed reload rollback can close the service while the daemon keeps running.
	_ = h.startedService.CloseService()
}

// applyConfigLocked applies newContent and rolls back to lastGoodConfig on failure.
// Caller must hold reloadMu.
func (h *naraboxRootHandler) applyConfigLocked(newContent []byte) error {
	h.cleanupDnsHijack()
	err := h.startedService.StartOrReloadService(h.ctx, string(newContent), nil)
	if err != nil {
		_ = h.rollbackConfigLocked("reload failed")
		flushAndroidDnsCache()
		return E.Cause(err, "reload root tun service")
	}
	if hijackErr := h.setupDnsHijack(newContent); hijackErr != nil {
		log.StdLogger().Error(E.Cause(hijackErr, "setup dns hijack after reload"))
		if rbErr := h.rollbackConfigLocked("dns hijack failed"); rbErr == nil {
			flushAndroidDnsCache()
			return E.Cause(hijackErr, "setup dns hijack (rolled back)")
		}
		flushAndroidDnsCache()
		return E.Cause(hijackErr, "setup dns hijack (rollback also failed)")
	}
	h.lastGoodConfig = append(h.lastGoodConfig[:0], newContent...)
	return nil
}

func (h *naraboxRootHandler) rollbackConfigLocked(reason string) error {
	if len(h.lastGoodConfig) == 0 {
		h.closeServices()
		return nil
	}
	log.StdLogger().Warn(reason, ", rolling back to last working configuration")
	if rbErr := h.startedService.StartOrReloadService(h.ctx, string(h.lastGoodConfig), nil); rbErr != nil {
		log.StdLogger().Error(E.Cause(rbErr, "rollback root tun service failed"))
		h.closeServices()
		return rbErr
	}
	if hijackErr := h.setupDnsHijack(h.lastGoodConfig); hijackErr != nil {
		log.StdLogger().Error(E.Cause(hijackErr, "restore dns hijack on rollback failed"))
		return hijackErr
	}
	return nil
}

func (h *naraboxRootHandler) ServiceReload(ctx context.Context) error {
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()
	if h.stopping.Load() {
		return os.ErrClosed
	}
	content, err := os.ReadFile(h.configPath)
	if err != nil {
		return E.Cause(err, "read config for reload")
	}
	return h.applyConfigLocked(content)
}

func (h *naraboxRootHandler) SystemProxyStatus() (*daemon.SystemProxyStatus, error) {
	return &daemon.SystemProxyStatus{
		Available: false,
		Enabled:   false,
	}, nil
}

func (h *naraboxRootHandler) SetSystemProxyEnabled(enabled bool) error {
	return nil
}

func (h *naraboxRootHandler) TriggerNativeCrash() error {
	return E.New("native crash trigger unavailable")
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
	if naraboxUID >= 0 && naraboxGID >= 0 {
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
		handler.reloadMu.Lock()
		handler.cancel()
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
		if naraboxUID >= 0 && naraboxGID >= 0 {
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
				if reloadErr := handler.ServiceReload(ctx); reloadErr != nil {
					log.StdLogger().Error(E.Cause(reloadErr, "reload root tun service"))
				}
			case syscall.SIGINT, syscall.SIGTERM:
				cleanup()
				return nil
			}
		}
	}
}

func runAppUIDWatchdog(ctx context.Context, uid int, stop func()) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	missingChecks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if hasProcessWithUID(uid) {
				missingChecks = 0
				continue
			}
			missingChecks++
			if missingChecks >= 3 {
				log.StdLogger().Info("no processes remain for app uid ", uid, ", stopping root daemon")
				stop()
				return
			}
		}
	}
}

func hasProcessWithUID(uid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		// If /proc cannot be read, do not kill the daemon spuriously.
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name[0] < '0' || name[0] > '9' {
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Stat("/proc/"+name, &st); err == nil && int(st.Uid) == uid {
			return true
		}
	}
	return false
}

func chownRecursive(root string, uid, gid int) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		// Never follow symlinks here: chowning a symlink target outside workingDir
		// could hand ownership of arbitrary root-owned files to the app UID.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		_ = os.Lchown(path, uid, gid)
		return nil
	})
}

type rootDnsConfig struct {
	ifaceName              string
	autoRedirect           bool
	autoRedirectInputMark  uint32
	autoRedirectOutputMark uint32
	autoRedirectResetMark  uint32
	tableIndex             int
	ruleIndex              int
	mark                   uint32
	tunAddr4               netip.Addr
	tunAddr6               netip.Addr
	dns4                   netip.Addr
	dns6                   netip.Addr
	excludedUIDRanges      []ranges.Range[uint32]
}

func parseRootDnsConfig(configBytes []byte) (*rootDnsConfig, error) {
	return parseRootDnsConfigForOS(configBytes, runtime.GOOS == "android")
}

func parseRootDnsConfigForOS(configBytes []byte, isAndroid bool) (*rootDnsConfig, error) {
	var raw struct {
		Inbounds []struct {
			Type                   string                     `json:"type"`
			InterfaceName          string                     `json:"interface_name"`
			AutoRoute              bool                       `json:"auto_route"`
			AutoRedirect           bool                       `json:"auto_redirect"`
			AutoRedirectInputMark  json.RawMessage            `json:"auto_redirect_input_mark"`
			AutoRedirectOutputMark json.RawMessage            `json:"auto_redirect_output_mark"`
			AutoRedirectResetMark  json.RawMessage            `json:"auto_redirect_reset_mark"`
			DNSMode                string                     `json:"dns_mode"`
			Address                badoption.Listable[string] `json:"address"`
			DNSAddress             badoption.Listable[string] `json:"dns_address"`
			IncludeUID             badoption.Listable[uint32] `json:"include_uid"`
			IncludeUIDRange        badoption.Listable[string] `json:"include_uid_range"`
			ExcludeUID             badoption.Listable[uint32] `json:"exclude_uid"`
			ExcludeUIDRange        badoption.Listable[string] `json:"exclude_uid_range"`
			IPRoute2TableIndex     int                        `json:"iproute2_table_index"`
			IPRoute2RuleIndex      int                        `json:"iproute2_rule_index"`
		} `json:"inbounds"`
		Route struct {
			DefaultMark json.RawMessage `json:"default_mark"`
		} `json:"route"`
	}
	if err := json.Unmarshal(configBytes, &raw); err != nil {
		return nil, err
	}
	defaultInputMark, defaultOutputMark, defaultResetMark := defaultAutoRedirectMarksForOS(isAndroid)
	for _, inb := range raw.Inbounds {
		if inb.Type != "tun" {
			continue
		}
		autoRoute := inb.AutoRoute || inb.AutoRedirect
		tunOpts := tun.Options{DNSMode: inb.DNSMode, AutoRoute: autoRoute}
		dnsMode := tunOpts.DNSModeOrDefault()
		if dnsMode != tun.DNSModeHijack {
			continue
		}
		var inet4Prefixes, inet6Prefixes []netip.Prefix
		for _, s := range inb.Address {
			prefix, err := netip.ParsePrefix(s)
			if err != nil {
				continue
			}
			if prefix.Addr().Is4() {
				inet4Prefixes = append(inet4Prefixes, prefix)
			} else if prefix.Addr().Is6() {
				inet6Prefixes = append(inet6Prefixes, prefix)
			}
		}
		var dns4, dns6 netip.Addr
		// Match sing-tun Inet4/6DNSAddress(): when dns_address is non-empty, filter it
		// strictly without Next() fallback; and a family requires a TUN prefix of that family.
		for _, s := range inb.DNSAddress {
			addr, err := netip.ParseAddr(s)
			if err != nil {
				continue
			}
			if addr.Is4() && !dns4.IsValid() {
				dns4 = addr
			} else if addr.Is6() && !dns6.IsValid() {
				dns6 = addr
			}
		}
		if len(inet4Prefixes) == 0 {
			dns4 = netip.Addr{}
		}
		if len(inet6Prefixes) == 0 {
			dns6 = netip.Addr{}
		}
		if len(inb.DNSAddress) == 0 {
			if len(inet4Prefixes) > 0 && tun.HasNextAddress(inet4Prefixes[0], 1) {
				dns4 = inet4Prefixes[0].Addr().Next()
			}
			if len(inet6Prefixes) > 0 && tun.HasNextAddress(inet6Prefixes[0], 1) {
				dns6 = inet6Prefixes[0].Addr().Next()
			}
		}
		tableIndex := inb.IPRoute2TableIndex
		if tableIndex == 0 {
			tableIndex = tun.DefaultIPRoute2TableIndex
		}
		ruleIndex := inb.IPRoute2RuleIndex
		if ruleIndex == 0 {
			ruleIndex = tun.DefaultIPRoute2RuleIndex
		}
		includeUID, err := parseUIDListAndRanges(inb.IncludeUID, inb.IncludeUIDRange)
		if err != nil {
			return nil, E.Cause(err, "parse include_uid")
		}
		excludeUID, err := parseUIDListAndRanges(inb.ExcludeUID, inb.ExcludeUIDRange)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_uid")
		}
		uidTunOpts := tun.Options{
			IncludeUID: includeUID,
			ExcludeUID: excludeUID,
		}
		excludedRanges := uidTunOpts.ExcludedRanges()

		return &rootDnsConfig{
			ifaceName:              inb.InterfaceName,
			autoRedirect:           inb.AutoRedirect,
			autoRedirectInputMark:  parseAutoRedirectMarkForOS(inb.AutoRedirectInputMark, defaultInputMark, isAndroid),
			autoRedirectOutputMark: parseAutoRedirectMarkForOS(inb.AutoRedirectOutputMark, defaultOutputMark, isAndroid),
			autoRedirectResetMark:  parseAutoRedirectMarkForOS(inb.AutoRedirectResetMark, defaultResetMark, isAndroid),
			tableIndex:             tableIndex,
			ruleIndex:              ruleIndex,
			mark:                   parseOptionalMark(raw.Route.DefaultMark, defaultRootTunMark),
			tunAddr4:               firstPrefixAddr(inet4Prefixes),
			tunAddr6:               firstPrefixAddr(inet6Prefixes),
			dns4:                   dns4,
			dns6:                   dns6,
			excludedUIDRanges:      excludedRanges,
		}, nil
	}
	return nil, nil
}

func firstPrefixAddr(prefixes []netip.Prefix) netip.Addr {
	if len(prefixes) == 0 {
		return netip.Addr{}
	}
	return prefixes[0].Addr()
}

func defaultAutoRedirectMarksForOS(isAndroid bool) (uint32, uint32, uint32) {
	if isAndroid {
		return tun.DefaultAutoRedirectInputMarkAndroid, tun.DefaultAutoRedirectOutputMarkAndroid, tun.DefaultAutoRedirectResetMarkAndroid
	}
	return tun.DefaultAutoRedirectInputMark, tun.DefaultAutoRedirectOutputMark, tun.DefaultAutoRedirectResetMark
}

func parseUIDListAndRanges(single badoption.Listable[uint32], rangeList badoption.Listable[string]) ([]ranges.Range[uint32], error) {
	out := make([]ranges.Range[uint32], 0, len(single)+len(rangeList))
	for _, uid := range single {
		out = append(out, ranges.NewSingle(uid))
	}
	for _, uidRange := range rangeList {
		subIndex := strings.Index(uidRange, ":")
		if subIndex <= 0 || subIndex == len(uidRange)-1 {
			return nil, E.New("invalid uid range (want start:end): ", uidRange)
		}
		start, err := strconv.ParseUint(uidRange[:subIndex], 0, 32)
		if err != nil {
			return nil, E.Cause(err, "parse uid range start")
		}
		end, err := strconv.ParseUint(uidRange[subIndex+1:], 0, 32)
		if err != nil {
			return nil, E.Cause(err, "parse uid range end")
		}
		if start > end {
			return nil, E.New("uid range start exceeds end: ", uidRange)
		}
		out = append(out, ranges.New(uint32(start), uint32(end)))
	}
	return out, nil
}

func parseAutoRedirectMarkForOS(raw json.RawMessage, fallback uint32, isAndroid bool) uint32 {
	value := parseOptionalMark(raw, fallback)
	// Match sing-tun effectiveMark(): on Android, marks overlapping netd/connmark reserved bits fall back.
	if value == 0 || (isAndroid && value&androidReservedMarkMask != 0) {
		return fallback
	}
	return value
}

func parseOptionalMark(raw json.RawMessage, fallback uint32) uint32 {
	if len(raw) == 0 || string(raw) == "null" {
		return fallback
	}
	var num uint32
	if err := json.Unmarshal(raw, &num); err == nil && num != 0 {
		return num
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if v, parseErr := strconv.ParseUint(strings.TrimSpace(s), 0, 32); parseErr == nil && v != 0 {
			return uint32(v)
		}
	}
	return fallback
}

func findTunLink(ifaceName string, tunAddr4, tunAddr6 netip.Addr) (netlink.Link, error) {
	if ifaceName != "" {
		return netlinkLinkByName(ifaceName)
	}
	links, err := netlinkLinkList()
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		addrs, addrErr := netlinkAddrList(link, netlink.FAMILY_ALL)
		if addrErr != nil {
			continue
		}
		for _, a := range addrs {
			if a.IPNet == nil {
				continue
			}
			ip, ok := netip.AddrFromSlice(a.IPNet.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			if (tunAddr4.IsValid() && ip == tunAddr4) || (tunAddr6.IsValid() && ip == tunAddr6) {
				return link, nil
			}
		}
	}
	return nil, E.New("tun interface not found")
}

type rootDnsHijack struct {
	rulesFile     string
	tableIndex    int
	rulePrio      int
	dns4          netip.Addr
	dns6          netip.Addr
	iptablesPath  string
	ip6tablesPath string
	v4Active      bool
	v6NatActive   bool
	v6BlockActive bool
	addedRules    []*netlink.Rule
	addedRoutes   []*netlink.Route
}

func (r *rootDnsHijack) setup(configBytes []byte, appUID int) error {
	r.cleanup()

	cfg, err := parseRootDnsConfig(configBytes)
	if err != nil {
		return E.Cause(err, "parse config")
	}
	if cfg == nil || (!cfg.dns4.IsValid() && !cfg.dns6.IsValid()) {
		return nil
	}

	r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")

	// sing-box v1.15 sing-tun natively hijacks Android DNS over iptables/NFQUEUE when auto_redirect is enabled.
	if cfg.autoRedirect {
		if !cfg.dns6.IsValid() && r.ip6tablesPath != "" {
			markMask, tproxyMark := autoRedirectIPv6BlockMarkMaskForOS(cfg, runtime.GOOS == "android")
			marks := []uint32{cfg.autoRedirectInputMark, cfg.autoRedirectOutputMark}
			if tproxyMark != 0 {
				marks = append(marks, tproxyMark)
			}
			if err := r.setupIPv6Block(markMask, marks, appUID, cfg.excludedUIDRanges); err != nil {
				log.StdLogger().Warn("root dns hijack ipv6 block failed: ", err)
			} else {
				r.v6BlockActive = true
			}
		}
		flushAndroidDnsCache()
		return nil
	}

	tunLink, err := findTunLink(cfg.ifaceName, cfg.tunAddr4, cfg.tunAddr6)
	if err != nil {
		return E.Cause(err, "find tun link")
	}

	r.tableIndex = cfg.tableIndex
	r.rulePrio = max(cfg.ruleIndex-1, 100)
	r.dns4 = cfg.dns4
	r.dns6 = cfg.dns6

	marks := []uint32{cfg.mark}
	if cfg.dns4.IsValid() {
		if r.iptablesPath == "" {
			r.cleanup()
			return E.New("iptables binary not found for ipv4 dns hijack")
		}
		if err := r.setupIPv4(tunLink, cfg.dns4, cfg.mark, appUID, cfg.excludedUIDRanges); err != nil {
			r.cleanup()
			return E.Cause(err, "ipv4 dns hijack")
		}
		r.v4Active = true
	}

	if r.ip6tablesPath != "" {
		if cfg.dns6.IsValid() {
			if err := r.setupIPv6Nat(tunLink, cfg.dns6, cfg.mark, appUID, cfg.excludedUIDRanges); err != nil {
				log.StdLogger().Warn("root dns hijack ipv6 nat unavailable, blocking ipv6 dns to force ipv4 fallback: ", err)
				r.cleanupIPv6Nat()
				if blockErr := r.setupIPv6Block(cfg.mark, marks, appUID, cfg.excludedUIDRanges); blockErr != nil {
					log.StdLogger().Warn("root dns hijack ipv6 block failed: ", blockErr)
				} else {
					r.v6BlockActive = true
				}
			} else {
				r.v6NatActive = true
			}
		} else {
			if blockErr := r.setupIPv6Block(cfg.mark, marks, appUID, cfg.excludedUIDRanges); blockErr != nil {
				log.StdLogger().Warn("root dns hijack ipv6 block failed: ", blockErr)
			} else {
				r.v6BlockActive = true
			}
		}
	}

	r.saveRulesFile()
	flushAndroidDnsCache()
	log.StdLogger().Info(
		"root dns hijack configured: iface=", tunLink.Attrs().Name,
		" table=", r.tableIndex,
		" prio=", r.rulePrio,
		" v4=", r.v4Active, "(", r.dns4, ")",
		" v6nat=", r.v6NatActive, "(", r.dns6, ")",
		" v6block=", r.v6BlockActive,
	)
	return nil
}

// autoRedirectIPv6BlockMarkMask computes the sing-tun packet mark mask and tproxy mark
// so our filter OUTPUT chain can exempt TUN-handled/bypassed packets and only catch
// unmarked packets that escaped NFQUEUE (e.g. --queue-bypass).
func autoRedirectIPv6BlockMarkMaskForOS(cfg *rootDnsConfig, isAndroid bool) (uint32, uint32) {
	inMark := cfg.autoRedirectInputMark
	outMark := cfg.autoRedirectOutputMark
	resetMark := cfg.autoRedirectResetMark
	markMask := inMark | outMark | resetMark
	var tproxyMark uint32
	if isAndroid {
		androidMarkMask := markMask
		freeBits := ^uint32(androidReservedMarkMask)
		for bit := uint32(1); bit != 0; bit <<= 1 {
			if freeBits&bit != 0 && androidMarkMask&bit == 0 {
				tproxyMark = bit
				break
			}
		}
		markMask |= tproxyMark
	}
	return markMask, tproxyMark
}

func uidRangeString(r ranges.Range[uint32]) string {
	if r.Start == r.End {
		return strconv.FormatUint(uint64(r.Start), 10)
	}
	return fmt.Sprintf("%d-%d", r.Start, r.End)
}

func appendOwnerExcludeSteps(steps [][]string, table string, chain string, appUID int, excludedRanges []ranges.Range[uint32]) [][]string {
	steps = append(steps, []string{"-w", "2", "-t", table, "-A", chain, "-m", "owner", "--uid-owner", "0", "-j", "RETURN"})
	if appUID > 0 {
		steps = append(steps, []string{"-w", "2", "-t", table, "-A", chain, "-m", "owner", "--uid-owner", strconv.Itoa(appUID), "-j", "RETURN"})
	}
	seen := map[string]bool{}
	for _, r := range excludedRanges {
		s := uidRangeString(r)
		if s == "0" || (appUID > 0 && s == strconv.Itoa(appUID)) {
			continue
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		steps = append(steps, []string{"-w", "2", "-t", table, "-A", chain, "-m", "owner", "--uid-owner", s, "-j", "RETURN"})
	}
	return steps
}

func (r *rootDnsHijack) addRouteAndRule(route *netlink.Route, rule *netlink.Rule) error {
	if err := netlinkRouteReplace(route); err != nil {
		return err
	}
	r.addedRoutes = append(r.addedRoutes, route)
	if err := netlinkRuleAdd(rule); err != nil {
		return err
	}
	r.addedRules = append(r.addedRules, rule)
	return nil
}

func (r *rootDnsHijack) setupIPv4(tunLink netlink.Link, dns4 netip.Addr, mark uint32, appUID int, excludedRanges []ranges.Range[uint32]) error {
	route := &netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Dst:       &net.IPNet{IP: dns4.AsSlice(), Mask: net.CIDRMask(32, 32)},
		Table:     r.tableIndex,
	}
	rule := netlink.NewRule()
	rule.Family = unix.AF_INET
	rule.Priority = r.rulePrio
	rule.Dst = netip.PrefixFrom(dns4, 32)
	rule.Table = r.tableIndex
	if err := r.addRouteAndRule(route, rule); err != nil {
		return E.Cause(err, "add ipv4 dns route/rule")
	}

	_ = runIptables(r.iptablesPath, "-w", "2", "-t", "nat", "-N", naraboxDnsOutChain)
	if err := runIptables(r.iptablesPath, "-w", "2", "-t", "nat", "-F", naraboxDnsOutChain); err != nil {
		return err
	}
	markExpr := fmt.Sprintf("0x%x/0x%x", mark, mark)
	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"},
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "127.0.0.0/8", "-j", "RETURN"},
	}
	steps = appendOwnerExcludeSteps(steps, "nat", naraboxDnsOutChain, appUID, excludedRanges)
	target := net.JoinHostPort(dns4.String(), "53")
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-j", naraboxDnsOutChain},
	)
	for _, args := range steps {
		if err := runIptables(r.iptablesPath, args...); err != nil {
			deleteChainFully(r.iptablesPath, "nat", "OUTPUT", naraboxDnsOutChain)
			return err
		}
	}
	return nil
}

func (r *rootDnsHijack) setupIPv6Nat(tunLink netlink.Link, dns6 netip.Addr, mark uint32, appUID int, excludedRanges []ranges.Range[uint32]) error {
	route := &netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Dst:       &net.IPNet{IP: dns6.AsSlice(), Mask: net.CIDRMask(128, 128)},
		Table:     r.tableIndex,
	}
	rule := netlink.NewRule()
	rule.Family = unix.AF_INET6
	rule.Priority = r.rulePrio
	rule.Dst = netip.PrefixFrom(dns6, 128)
	rule.Table = r.tableIndex
	if err := r.addRouteAndRule(route, rule); err != nil {
		return E.Cause(err, "add ipv6 dns route/rule")
	}

	_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-N", naraboxDnsOutChain)
	if err := runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-F", naraboxDnsOutChain); err != nil {
		return err
	}
	markExpr := fmt.Sprintf("0x%x/0x%x", mark, mark)
	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"},
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "::1/128", "-j", "RETURN"},
	}
	steps = appendOwnerExcludeSteps(steps, "nat", naraboxDnsOutChain, appUID, excludedRanges)
	target := net.JoinHostPort(dns6.String(), "53")
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-j", naraboxDnsOutChain},
	)
	for _, args := range steps {
		if err := runIptables(r.ip6tablesPath, args...); err != nil {
			deleteChainFully(r.ip6tablesPath, "nat", "OUTPUT", naraboxDnsOutChain)
			return err
		}
	}
	return nil
}

func (r *rootDnsHijack) setupIPv6Block(markMask uint32, exemptMarks []uint32, appUID int, excludedRanges []ranges.Range[uint32]) error {
	_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "filter", "-N", naraboxDnsV6BlockChain)
	if err := runIptables(r.ip6tablesPath, "-w", "2", "-t", "filter", "-F", naraboxDnsV6BlockChain); err != nil {
		return err
	}
	steps := [][]string{}
	for _, m := range exemptMarks {
		markExpr := fmt.Sprintf("0x%x/0x%x", m, markMask)
		steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-d", "::1/128", "-j", "RETURN"})
	steps = appendOwnerExcludeSteps(steps, "filter", naraboxDnsV6BlockChain, appUID, excludedRanges)
	steps = append(steps,
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-p", "udp", "--dport", "53", "-j", "REJECT"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-p", "tcp", "--dport", "53", "-j", "REJECT", "--reject-with", "tcp-reset"},
		[]string{"-w", "2", "-t", "filter", "-I", "OUTPUT", "1", "-j", naraboxDnsV6BlockChain},
	)
	for _, args := range steps {
		if err := runIptables(r.ip6tablesPath, args...); err != nil {
			deleteChainFully(r.ip6tablesPath, "filter", "OUTPUT", naraboxDnsV6BlockChain)
			return err
		}
	}
	return nil
}

func deleteChainFully(bin, table, hook, chain string) {
	if bin == "" {
		return
	}
	for i := 0; i < maxChainDeletePasses; i++ {
		if err := runIptables(bin, "-w", "2", "-t", table, "-D", hook, "-j", chain); err != nil {
			break
		}
	}
	_ = runIptables(bin, "-w", "2", "-t", table, "-F", chain)
	_ = runIptables(bin, "-w", "2", "-t", table, "-X", chain)
}

func (r *rootDnsHijack) cleanupIPv6Nat() {
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	deleteChainFully(r.ip6tablesPath, "nat", "OUTPUT", naraboxDnsOutChain)

	// Only remove the exact IPv6 rules/routes we installed (never scan-delete by priority).
	keptRules := make([]*netlink.Rule, 0, len(r.addedRules))
	for _, rule := range r.addedRules {
		if rule.Family == unix.AF_INET6 {
			_ = netlinkRuleDel(rule)
		} else {
			keptRules = append(keptRules, rule)
		}
	}
	r.addedRules = keptRules

	keptRoutes := make([]*netlink.Route, 0, len(r.addedRoutes))
	for _, route := range r.addedRoutes {
		if route.Dst != nil && route.Dst.IP.To4() == nil {
			_ = netlinkRouteDel(route)
		} else {
			keptRoutes = append(keptRoutes, route)
		}
	}
	r.addedRoutes = keptRoutes
	r.v6NatActive = false
}

func (r *rootDnsHijack) cleanup() {
	if r.iptablesPath == "" {
		r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	}
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	deleteChainFully(r.iptablesPath, "nat", "OUTPUT", naraboxDnsOutChain)
	deleteChainFully(r.ip6tablesPath, "nat", "OUTPUT", naraboxDnsOutChain)
	deleteChainFully(r.ip6tablesPath, "filter", "OUTPUT", naraboxDnsV6BlockChain)

	// Delete only the exact netlink rules/routes added by this instance.
	for _, rule := range r.addedRules {
		_ = netlinkRuleDel(rule)
	}
	r.addedRules = nil
	for _, route := range r.addedRoutes {
		_ = netlinkRouteDel(route)
	}
	r.addedRoutes = nil

	r.removeRulesFile()
	r.tableIndex = 0
	r.rulePrio = 0
	r.dns4 = netip.Addr{}
	r.dns6 = netip.Addr{}
	r.v4Active = false
	r.v6NatActive = false
	r.v6BlockActive = false
}

func (r *rootDnsHijack) saveRulesFile() {
	if r.rulesFile == "" {
		return
	}
	var sb strings.Builder
	for _, rule := range r.addedRules {
		if rule.Dst == (netip.Prefix{}) {
			continue
		}
		family := "inet"
		if rule.Family == unix.AF_INET6 {
			family = "inet6"
		}
		fmt.Fprintf(&sb, "%s %d %d %s\n", family, rule.Priority, rule.Table, rule.Dst.String())
	}
	if sb.Len() == 0 {
		return
	}
	tmp := r.rulesFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(sb.String()), 0o644); err == nil {
		_ = os.Rename(tmp, r.rulesFile)
	}
}

func (r *rootDnsHijack) removeRulesFile() {
	if r.rulesFile != "" {
		_ = os.Remove(r.rulesFile)
	}
}

func resolveBinary(preferred, fallbackName string) string {
	if info, err := os.Stat(preferred); err == nil && !info.IsDir() {
		return preferred
	}
	if p, err := exec.LookPath(fallbackName); err == nil {
		return p
	}
	return ""
}

func runIptables(bin string, args ...string) error {
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		return E.Cause(err, bin, " ", strings.Join(args, " "), ": ", strings.TrimSpace(string(out)))
	}
	return nil
}

func flushAndroidDnsCache() {
	ndc := resolveBinary("/system/bin/ndc", "ndc")
	if ndc == "" {
		return
	}
	_ = exec.Command(ndc, "resolver", "flushdefaultif").Run()
}
