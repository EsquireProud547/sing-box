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
		if err := runNaraboxRoot(); err != nil {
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

type naraboxRootHandler struct {
	configPath     string
	ctx            context.Context
	startedService *daemon.StartedService
	stopOnce       sync.Once
	stopChan       chan struct{}
	reloadMu       sync.Mutex
	dnsMu          sync.Mutex
	dnsHijack      rootDnsHijack
}

func (h *naraboxRootHandler) setupDnsHijack(configBytes []byte) {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	h.dnsHijack.setup(configBytes, naraboxUID)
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

func (h *naraboxRootHandler) ServiceReload(ctx context.Context) error {
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()
	content, err := os.ReadFile(h.configPath)
	if err != nil {
		return E.Cause(err, "read config for reload")
	}
	h.cleanupDnsHijack()
	if err := h.startedService.StartOrReloadService(h.ctx, string(content), nil); err != nil {
		flushAndroidDnsCache()
		return err
	}
	h.setupDnsHijack(content)
	return nil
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

func runNaraboxRoot() error {
	configPath := naraboxConfigFile
	if configPath == "" && len(configPaths) > 0 {
		configPath = configPaths[0]
	}
	if configPath == "" {
		return E.New("--config-file is required")
	}
	if naraboxBaseDir == "" {
		return E.New("--base-dir is required")
	}
	if naraboxWorkingDir == "" {
		return E.New("--working-dir is required")
	}
	tempDir := naraboxTempDir
	if tempDir == "" {
		tempDir = os.TempDir()
	}

	if err := os.MkdirAll(naraboxBaseDir, 0o755); err != nil {
		return E.Cause(err, "create base dir")
	}
	if err := os.MkdirAll(naraboxWorkingDir, 0o755); err != nil {
		return E.Cause(err, "create working dir")
	}
	if err := os.Chdir(naraboxWorkingDir); err != nil {
		return E.Cause(err, "chdir working dir")
	}

	ctx := context.Background()
	ctx = filemanager.WithDefault(ctx, naraboxWorkingDir, tempDir, naraboxUID, naraboxGID)
	// Match libbox/boxdd: let daemon's deprecated.ContextWithCollector report warnings
	// to the UI instead of fatally terminating the daemon via stderrManager.
	// Do NOT register adapter.PlatformInterface so protocol/tun uses native Linux/Android TUN + auto_route/auto_redirect.
	ctx = include.Context(ctx)

	handler := &naraboxRootHandler{
		configPath: configPath,
		ctx:        ctx,
		stopChan:   make(chan struct{}),
		dnsHijack: rootDnsHijack{
			prioFile: filepath.Join(naraboxBaseDir, "root-tun-dns.prio"),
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

	if naraboxPIDFile != "" {
		_ = os.WriteFile(naraboxPIDFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}

	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		startedService.Close()
		if naraboxPIDFile != "" {
			_ = os.Remove(naraboxPIDFile)
		}
		return E.Cause(err, "read config")
	}
	if err := startedService.StartOrReloadService(ctx, string(configBytes), nil); err != nil {
		startedService.Close()
		if naraboxPIDFile != "" {
			_ = os.Remove(naraboxPIDFile)
		}
		return E.Cause(err, "start root tun service")
	}
	handler.setupDnsHijack(configBytes)

	sockPath := filepath.Join(naraboxBaseDir, "command.sock")
	_ = os.Remove(sockPath)
	oldUmask := unix.Umask(0o077)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{
		Name: sockPath,
		Net:  "unix",
	})
	unix.Umask(oldUmask)
	if err != nil {
		handler.cleanupDnsHijack()
		_ = startedService.CloseService()
		startedService.Close()
		flushAndroidDnsCache()
		if naraboxPIDFile != "" {
			_ = os.Remove(naraboxPIDFile)
		}
		return E.Cause(err, "listen command socket")
	}
	if naraboxUID >= 0 && naraboxGID >= 0 {
		if chownErr := os.Chown(sockPath, naraboxUID, naraboxGID); chownErr != nil {
			_ = listener.Close()
			_ = os.Remove(sockPath)
			handler.cleanupDnsHijack()
			_ = startedService.CloseService()
			startedService.Close()
			flushAndroidDnsCache()
			if naraboxPIDFile != "" {
				_ = os.Remove(naraboxPIDFile)
			}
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

	cleanup := func() {
		handler.cleanupDnsHijack()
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
		_ = startedService.CloseService()
		startedService.Close()
		flushAndroidDnsCache()
		_ = os.Remove(sockPath)
		if naraboxPIDFile != "" {
			_ = os.Remove(naraboxPIDFile)
		}
		if naraboxUID >= 0 && naraboxGID >= 0 {
			chownRecursive(naraboxWorkingDir, naraboxUID, naraboxGID)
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

func chownRecursive(root string, uid, gid int) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Chown(path, uid, gid)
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
}

func parseRootDnsConfig(configBytes []byte) (*rootDnsConfig, error) {
	var raw struct {
		Inbounds []struct {
			Type                   string                     `json:"type"`
			InterfaceName          string                     `json:"interface_name"`
			AutoRedirect           bool                       `json:"auto_redirect"`
			AutoRedirectInputMark  json.RawMessage            `json:"auto_redirect_input_mark"`
			AutoRedirectOutputMark json.RawMessage            `json:"auto_redirect_output_mark"`
			AutoRedirectResetMark  json.RawMessage            `json:"auto_redirect_reset_mark"`
			DNSMode                string                     `json:"dns_mode"`
			Address                badoption.Listable[string] `json:"address"`
			DNSAddress             badoption.Listable[string] `json:"dns_address"`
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
	for _, inb := range raw.Inbounds {
		if inb.Type != "tun" {
			continue
		}
		if inb.DNSMode == tun.DNSModeDisabled || inb.DNSMode == tun.DNSModeNative {
			return nil, nil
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
		var tunAddr4, tunAddr6 netip.Addr
		if len(inet4Prefixes) > 0 {
			tunAddr4 = inet4Prefixes[0].Addr()
			if !dns4.IsValid() && tun.HasNextAddress(inet4Prefixes[0], 1) {
				dns4 = inet4Prefixes[0].Addr().Next()
			}
		} else {
			// Match sing-tun Options.Inet4DNSAddress(): ignore IPv4 dns_address when TUN has no IPv4 prefix.
			dns4 = netip.Addr{}
		}
		if len(inet6Prefixes) > 0 {
			tunAddr6 = inet6Prefixes[0].Addr()
			if !dns6.IsValid() && tun.HasNextAddress(inet6Prefixes[0], 1) {
				dns6 = inet6Prefixes[0].Addr().Next()
			}
		} else {
			// Match sing-tun Options.Inet6DNSAddress(): ignore IPv6 dns_address when TUN has no IPv6 prefix.
			dns6 = netip.Addr{}
		}
		tableIndex := inb.IPRoute2TableIndex
		if tableIndex == 0 {
			tableIndex = tun.DefaultIPRoute2TableIndex
		}
		ruleIndex := inb.IPRoute2RuleIndex
		if ruleIndex == 0 {
			ruleIndex = tun.DefaultIPRoute2RuleIndex
		}
		return &rootDnsConfig{
			ifaceName:              inb.InterfaceName,
			autoRedirect:           inb.AutoRedirect,
			autoRedirectInputMark:  parseAutoRedirectMark(inb.AutoRedirectInputMark, tun.DefaultAutoRedirectInputMarkAndroid),
			autoRedirectOutputMark: parseAutoRedirectMark(inb.AutoRedirectOutputMark, tun.DefaultAutoRedirectOutputMarkAndroid),
			autoRedirectResetMark:  parseAutoRedirectMark(inb.AutoRedirectResetMark, tun.DefaultAutoRedirectResetMarkAndroid),
			tableIndex:             tableIndex,
			ruleIndex:              ruleIndex,
			mark:                   parseOptionalMark(raw.Route.DefaultMark, defaultRootTunMark),
			tunAddr4:               tunAddr4,
			tunAddr6:               tunAddr6,
			dns4:                   dns4,
			dns6:                   dns6,
		}, nil
	}
	return nil, nil
}

func parseAutoRedirectMark(raw json.RawMessage, fallback uint32) uint32 {
	return parseAutoRedirectMarkForOS(raw, fallback, runtime.GOOS == "android")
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
		return netlink.LinkByName(ifaceName)
	}
	links, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		addrs, addrErr := netlink.AddrList(link, netlink.FAMILY_ALL)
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
	prioFile      string
	tableIndex    int
	rulePrio      int
	dns4          netip.Addr
	dns6          netip.Addr
	tunLinkIndex  int
	iptablesPath  string
	ip6tablesPath string
	v4Active      bool
	v6NatActive   bool
	v6BlockActive bool
}

func (r *rootDnsHijack) setup(configBytes []byte, appUID int) {
	r.cleanup()

	cfg, err := parseRootDnsConfig(configBytes)
	if err != nil {
		log.StdLogger().Warn("root dns hijack: parse config failed: ", err)
		return
	}
	if cfg == nil || (!cfg.dns4.IsValid() && !cfg.dns6.IsValid()) {
		return
	}

	r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")

	// sing-box v1.15 sing-tun natively hijacks Android DNS over iptables/NFQUEUE when auto_redirect is enabled.
	if cfg.autoRedirect {
		if !cfg.dns6.IsValid() && r.ip6tablesPath != "" {
			markMask := cfg.autoRedirectInputMark | cfg.autoRedirectOutputMark | cfg.autoRedirectResetMark
			markExpr := fmt.Sprintf("0x%x/0x%x", cfg.autoRedirectOutputMark, markMask)
			if err := r.setupIPv6Block(markExpr, appUID); err != nil {
				log.StdLogger().Warn("root dns hijack ipv6 block failed: ", err)
			} else {
				r.v6BlockActive = true
			}
		}
		flushAndroidDnsCache()
		return
	}

	tunLink, err := findTunLink(cfg.ifaceName, cfg.tunAddr4, cfg.tunAddr6)
	if err != nil {
		log.StdLogger().Warn("root dns hijack: ", err)
		return
	}

	r.tableIndex = cfg.tableIndex
	r.rulePrio = max(cfg.ruleIndex-1, 100)
	if r.prioFile != "" {
		_ = os.WriteFile(r.prioFile, []byte(strconv.Itoa(r.rulePrio)), 0o644)
	}
	r.dns4 = cfg.dns4
	r.dns6 = cfg.dns6
	r.tunLinkIndex = tunLink.Attrs().Index

	markExpr := fmt.Sprintf("0x%x/0x%x", cfg.mark, cfg.mark)

	if cfg.dns4.IsValid() && r.iptablesPath != "" {
		if err := r.setupIPv4(tunLink, cfg.dns4, markExpr, appUID); err != nil {
			log.StdLogger().Warn("root dns hijack ipv4 failed: ", err)
		} else {
			r.v4Active = true
		}
	}

	if r.ip6tablesPath != "" {
		if cfg.dns6.IsValid() {
			if err := r.setupIPv6Nat(tunLink, cfg.dns6, markExpr, appUID); err != nil {
				log.StdLogger().Warn("root dns hijack ipv6 nat unavailable, blocking ipv6 dns to force ipv4 fallback: ", err)
				r.cleanupIPv6Nat()
				if blockErr := r.setupIPv6Block(markExpr, appUID); blockErr != nil {
					log.StdLogger().Warn("root dns hijack ipv6 block failed: ", blockErr)
				} else {
					r.v6BlockActive = true
				}
			} else {
				r.v6NatActive = true
			}
		} else {
			if blockErr := r.setupIPv6Block(markExpr, appUID); blockErr != nil {
				log.StdLogger().Warn("root dns hijack ipv6 block failed: ", blockErr)
			} else {
				r.v6BlockActive = true
			}
		}
	}

	flushAndroidDnsCache()
	log.StdLogger().Info(
		"root dns hijack configured: iface=", tunLink.Attrs().Name,
		" table=", r.tableIndex,
		" prio=", r.rulePrio,
		" mark=", markExpr,
		" v4=", r.v4Active, "(", r.dns4, ")",
		" v6nat=", r.v6NatActive, "(", r.dns6, ")",
		" v6block=", r.v6BlockActive,
	)
}

func (r *rootDnsHijack) setupIPv4(tunLink netlink.Link, dns4 netip.Addr, markExpr string, appUID int) error {
	route := &netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Dst:       &net.IPNet{IP: dns4.AsSlice(), Mask: net.CIDRMask(32, 32)},
		Table:     r.tableIndex,
	}
	if err := netlink.RouteReplace(route); err != nil {
		return E.Cause(err, "add ipv4 dns route")
	}
	rule := netlink.NewRule()
	rule.Family = unix.AF_INET
	rule.Priority = r.rulePrio
	rule.Dst = netip.PrefixFrom(dns4, 32)
	rule.Table = r.tableIndex
	if err := netlink.RuleAdd(rule); err != nil {
		return E.Cause(err, "add ipv4 dns rule")
	}

	_ = runIptables(r.iptablesPath, "-w", "2", "-t", "nat", "-N", naraboxDnsOutChain)
	_ = runIptables(r.iptablesPath, "-w", "2", "-t", "nat", "-F", naraboxDnsOutChain)
	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"},
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "127.0.0.0/8", "-j", "RETURN"},
	}
	if appUID >= 0 {
		steps = append(steps, []string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "owner", "--uid-owner", strconv.Itoa(appUID), "-j", "RETURN"})
	}
	target := net.JoinHostPort(dns4.String(), "53")
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-j", naraboxDnsOutChain},
	)
	for _, args := range steps {
		if err := runIptables(r.iptablesPath, args...); err != nil {
			return err
		}
	}
	return nil
}

func (r *rootDnsHijack) setupIPv6Nat(tunLink netlink.Link, dns6 netip.Addr, markExpr string, appUID int) error {
	route := &netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Dst:       &net.IPNet{IP: dns6.AsSlice(), Mask: net.CIDRMask(128, 128)},
		Table:     r.tableIndex,
	}
	if err := netlink.RouteReplace(route); err != nil {
		return E.Cause(err, "add ipv6 dns route")
	}
	rule := netlink.NewRule()
	rule.Family = unix.AF_INET6
	rule.Priority = r.rulePrio
	rule.Dst = netip.PrefixFrom(dns6, 128)
	rule.Table = r.tableIndex
	if err := netlink.RuleAdd(rule); err != nil {
		return E.Cause(err, "add ipv6 dns rule")
	}

	if err := runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-N", naraboxDnsOutChain); err != nil {
		// Chain may already exist or nat table unsupported; flush will verify nat table support.
		_ = err
	}
	if err := runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-F", naraboxDnsOutChain); err != nil {
		return err
	}
	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"},
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "::1/128", "-j", "RETURN"},
	}
	if appUID >= 0 {
		steps = append(steps, []string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "owner", "--uid-owner", strconv.Itoa(appUID), "-j", "RETURN"})
	}
	target := net.JoinHostPort(dns6.String(), "53")
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-j", naraboxDnsOutChain},
	)
	for _, args := range steps {
		if err := runIptables(r.ip6tablesPath, args...); err != nil {
			return err
		}
	}
	return nil
}

func (r *rootDnsHijack) setupIPv6Block(markExpr string, appUID int) error {
	_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "filter", "-N", naraboxDnsV6BlockChain)
	if err := runIptables(r.ip6tablesPath, "-w", "2", "-t", "filter", "-F", naraboxDnsV6BlockChain); err != nil {
		return err
	}
	steps := [][]string{
		{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"},
		{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-d", "::1/128", "-j", "RETURN"},
	}
	if appUID >= 0 {
		steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-m", "owner", "--uid-owner", strconv.Itoa(appUID), "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-p", "udp", "--dport", "53", "-j", "REJECT"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-p", "tcp", "--dport", "53", "-j", "REJECT", "--reject-with", "tcp-reset"},
		[]string{"-w", "2", "-t", "filter", "-I", "OUTPUT", "1", "-j", naraboxDnsV6BlockChain},
	)
	for _, args := range steps {
		if err := runIptables(r.ip6tablesPath, args...); err != nil {
			return err
		}
	}
	return nil
}

func (r *rootDnsHijack) cleanupIPv6Nat() {
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	if r.ip6tablesPath != "" {
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-D", "OUTPUT", "-j", naraboxDnsOutChain)
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-F", naraboxDnsOutChain)
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-X", naraboxDnsOutChain)
	}
	if r.dns6.IsValid() && r.tableIndex > 0 && r.tunLinkIndex > 0 {
		_ = netlink.RouteDel(&netlink.Route{
			LinkIndex: r.tunLinkIndex,
			Dst:       &net.IPNet{IP: r.dns6.AsSlice(), Mask: net.CIDRMask(128, 128)},
			Table:     r.tableIndex,
		})
	}
	targetPrio := r.rulePrio
	if targetPrio <= 0 {
		targetPrio = tun.DefaultIPRoute2RuleIndex - 1
	}
	if ruleList, err := netlink.RuleList(netlink.FAMILY_V6); err == nil {
		for _, rule := range ruleList {
			if rule.Priority == targetPrio && (r.tableIndex <= 0 || rule.Table == r.tableIndex) {
				del := rule
				_ = netlink.RuleDel(&del)
			}
		}
	}
}

func (r *rootDnsHijack) cleanup() {
	if r.iptablesPath == "" {
		r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	}
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	if r.iptablesPath != "" {
		_ = runIptables(r.iptablesPath, "-w", "2", "-t", "nat", "-D", "OUTPUT", "-j", naraboxDnsOutChain)
		_ = runIptables(r.iptablesPath, "-w", "2", "-t", "nat", "-F", naraboxDnsOutChain)
		_ = runIptables(r.iptablesPath, "-w", "2", "-t", "nat", "-X", naraboxDnsOutChain)
	}
	if r.ip6tablesPath != "" {
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-D", "OUTPUT", "-j", naraboxDnsOutChain)
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-F", naraboxDnsOutChain)
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "nat", "-X", naraboxDnsOutChain)
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "filter", "-D", "OUTPUT", "-j", naraboxDnsV6BlockChain)
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "filter", "-F", naraboxDnsV6BlockChain)
		_ = runIptables(r.ip6tablesPath, "-w", "2", "-t", "filter", "-X", naraboxDnsV6BlockChain)
	}
	targetPrio := r.rulePrio
	if targetPrio <= 0 {
		targetPrio = tun.DefaultIPRoute2RuleIndex - 1
	}
	if ruleList, err := netlink.RuleList(netlink.FAMILY_ALL); err == nil {
		for _, rule := range ruleList {
			if rule.Priority == targetPrio && (r.tableIndex <= 0 || rule.Table == r.tableIndex) {
				del := rule
				_ = netlink.RuleDel(&del)
			}
		}
	}
	if r.tableIndex > 0 && r.tunLinkIndex > 0 {
		if r.dns4.IsValid() {
			_ = netlink.RouteDel(&netlink.Route{
				LinkIndex: r.tunLinkIndex,
				Dst:       &net.IPNet{IP: r.dns4.AsSlice(), Mask: net.CIDRMask(32, 32)},
				Table:     r.tableIndex,
			})
		}
		if r.dns6.IsValid() {
			_ = netlink.RouteDel(&netlink.Route{
				LinkIndex: r.tunLinkIndex,
				Dst:       &net.IPNet{IP: r.dns6.AsSlice(), Mask: net.CIDRMask(128, 128)},
				Table:     r.tableIndex,
			})
		}
	}
	if r.prioFile != "" {
		_ = os.Remove(r.prioFile)
	}
	r.tableIndex = 0
	r.rulePrio = 0
	r.dns4 = netip.Addr{}
	r.dns6 = netip.Addr{}
	r.tunLinkIndex = 0
	r.v4Active = false
	r.v6NatActive = false
	r.v6BlockActive = false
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
