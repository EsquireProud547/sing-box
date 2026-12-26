//go:build linux

package naraboxroot

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/sagernet/netlink"
	"github.com/sagernet/sing-box/log"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/ranges"

	"golang.org/x/sys/unix"
)

type rootDnsHijack struct {
	rulesFile                string
	tableIndex               int
	rulePrio                 int
	dns4                     netip.Addr
	dns6                     netip.Addr
	iptablesPath             string
	ip6tablesPath            string
	v4Active                 bool
	v6NatActive              bool
	v6BlockActive            bool
	autoRedirectHijackActive bool
	v4Touched                bool
	v6NatTouched             bool
	v6BlockTouched           bool
	v4Dirty                  bool
	v6NatDirty               bool
	v6BlockDirty             bool
	addedRules               []*netlink.Rule
	addedRoutes              []*netlink.Route
	attempted                bool
	cleaned                  bool
	initialCleanDone         bool
}

func (r *rootDnsHijack) setup(parent context.Context, configBytes []byte, appUID int) error {
	if !r.cleaned {
		r.cleanup()
	}

	cfg, err := parseRootDnsConfig(configBytes)
	if err != nil {
		return E.Cause(err, "parse config")
	}
	if cfg == nil || (!cfg.dns4.IsValid() && !cfg.dns6.IsValid()) {
		return nil
	}
	r.cleaned = false
	if cfg.hijackTunCount > 1 {
		log.StdLogger().Warn("root dns hijack: multiple tun inbounds use dns_mode hijack (", cfg.hijackTunCount, "), only the first one is configured")
	}
	if cfg.unsupportedFilters {
		log.StdLogger().Warn("root dns hijack: include/exclude package, android user, mac or interface filters are not applied to dns hijack owner rules; only uid rules are exempted")
	}
	if cfg.reservedDefaultMark {
		log.StdLogger().Warn("root dns hijack: route.default_mark (", fmt.Sprintf("0x%x", cfg.mark), ") overlaps Android netd reserved bits (0xE31FFFFF) and may bypass DNS hijack")
	} else if !cfg.autoRedirect && cfg.mark == 0 {
		log.StdLogger().Warn("root dns hijack: route.default_mark is unset; relying on uid 0 exemption only")
	}
	ctx, cancel := context.WithTimeout(parent, iptablesSetupBudget)
	defer cancel()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return E.Cause(ctxErr, "setup dns hijack")
	}

	r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	if r.ip6tablesPath == "" {
		log.StdLogger().Warn("root dns hijack: ip6tables not found, ipv6 dns handling skipped")
	}

	// sing-box v1.15 sing-tun natively hijacks Android DNS over iptables/NFQUEUE when auto_redirect is enabled.
	if cfg.autoRedirect {
		if !cfg.dns6.IsValid() && r.ip6tablesPath != "" {
			if r.v6BlockDirty {
				log.StdLogger().Warn("root dns hijack ipv6 block skipped: previous cleanup did not complete")
			} else {
				// sing-tun sets enableIPv6 = len(Inet6Address) > 0 and enables TPROXY on Android whenever
				// enableIPv6 is true (even if dns_address is IPv4-only or the IPv6 prefix has no Next()).
				exemptions, _ := autoRedirectIPv6BlockMarksForOS(cfg, runtime.GOOS == "android", cfg.tunAddr6.IsValid())
				r.v6BlockTouched = true
				if err := r.setupIPv6Block(ctx, exemptions, appUID, cfg.excludedUIDRanges); err != nil {
					log.StdLogger().Warn("root dns hijack ipv6 block failed: ", err)
					if ctx.Err() != nil {
						r.cleanup()
						return E.Cause(ctx.Err(), "setup ipv6 dns block")
					}
					r.cleanupIPv6BlockOnSetupFailure()
				} else {
					r.v6BlockActive = true
				}
			}
		}
		r.autoRedirectHijackActive = true
		flushAndroidDnsCache()
		return nil
	}

	tunLink, err := findTunLink(cfg.ifaceName, cfg.tunAddr4, cfg.tunAddr6)
	if err != nil {
		return E.Cause(err, "find tun link")
	}

	r.tableIndex = cfg.tableIndex
	r.rulePrio = max(cfg.ruleIndex-1, 1)
	r.dns4 = cfg.dns4
	r.dns6 = cfg.dns6

	var fallbackBlockExemptions []markExemption
	if cfg.mark != 0 {
		fallbackBlockExemptions = []markExemption{{value: cfg.mark, mask: cfg.mark}}
	}
	if cfg.dns4.IsValid() {
		if r.v4Dirty {
			r.cleanup()
			return E.New("previous ipv4 dns hijack cleanup did not complete")
		}
		if r.iptablesPath == "" {
			r.cleanup()
			return E.New("iptables binary not found for ipv4 dns hijack")
		}
		r.v4Touched = true
		bypassExternalMark4 := cfg.mark != 0 && (!cfg.tunPrefix4.IsValid() || !cfg.tunPrefix4.Contains(cfg.dns4))
		if err := r.setupIPv4(ctx, tunLink, cfg.dns4, cfg.mark, bypassExternalMark4, cfg.autoRoute, cfg.ruleIndex, appUID, cfg.excludedUIDRanges); err != nil {
			r.cleanup()
			return E.Cause(err, "ipv4 dns hijack")
		}
		r.v4Active = true
	}

	if r.ip6tablesPath != "" {
		if cfg.dns6.IsValid() {
			r.v6NatTouched = true
			var v6NatErr error
			if r.v6NatDirty {
				v6NatErr = E.New("previous ipv6 nat dns hijack cleanup did not complete")
			} else {
				bypassExternalMark6 := cfg.mark != 0 && (!cfg.tunPrefix6.IsValid() || !cfg.tunPrefix6.Contains(cfg.dns6))
				v6NatErr = r.setupIPv6Nat(ctx, tunLink, cfg.dns6, cfg.mark, bypassExternalMark6, cfg.autoRoute, cfg.ruleIndex, appUID, cfg.excludedUIDRanges)
			}
			if v6NatErr != nil {
				log.StdLogger().Warn("root dns hijack ipv6 nat unavailable: ", v6NatErr)
				r.cleanupIPv6Nat()
				if ctx.Err() != nil {
					r.cleanup()
					return E.Cause(ctx.Err(), "setup ipv6 dns nat")
				}
				// Blocking ipv6 DNS only makes sense when an ipv4 DNS fallback exists.
				if cfg.dns4.IsValid() {
					if r.v6BlockDirty {
						log.StdLogger().Warn("root dns hijack ipv6 block skipped: previous cleanup did not complete")
					} else {
						log.StdLogger().Warn("blocking ipv6 dns to force ipv4 fallback")
						r.v6BlockTouched = true
						if blockErr := r.setupIPv6Block(ctx, fallbackBlockExemptions, appUID, cfg.excludedUIDRanges); blockErr != nil {
							log.StdLogger().Warn("root dns hijack ipv6 block failed: ", blockErr)
							if ctx.Err() != nil {
								r.cleanup()
								return E.Cause(ctx.Err(), "setup ipv6 dns block")
							}
							r.cleanupIPv6BlockOnSetupFailure()
						} else {
							r.v6BlockActive = true
						}
					}
				} else {
					log.StdLogger().Warn("root dns hijack: ipv6 nat unavailable and no ipv4 dns fallback, ipv6 dns hijack skipped")
				}
			} else {
				r.v6NatActive = true
			}
		} else if r.v6BlockDirty {
			log.StdLogger().Warn("root dns hijack ipv6 block skipped: previous cleanup did not complete")
		} else {
			r.v6BlockTouched = true
			if blockErr := r.setupIPv6Block(ctx, fallbackBlockExemptions, appUID, cfg.excludedUIDRanges); blockErr != nil {
				log.StdLogger().Warn("root dns hijack ipv6 block failed: ", blockErr)
				if ctx.Err() != nil {
					r.cleanup()
					return E.Cause(ctx.Err(), "setup ipv6 dns block")
				}
				r.cleanupIPv6BlockOnSetupFailure()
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

// sing-tun installs its auto_route nop anchor rule at ruleIndex + 10 (tun_linux.go nopPriority).
const singTunAutoRouteNopOffset = 10

func (r *rootDnsHijack) addExternalDnsMarkGuard(family int, dst netip.Prefix, mark uint32, autoRoute bool, ruleIndex int) error {
	if r.rulePrio < 2 || ruleIndex <= r.rulePrio {
		log.StdLogger().Warn("root dns hijack: custom dns_address ", dst.Addr(), " outside tun prefix with low iproute2_rule_index; cannot insert fwmark guard")
		return nil
	}
	gotoPrio := ruleIndex
	if autoRoute {
		// Jump directly to sing-tun's nop rule (ruleIndex + 10) so marked outbound packets
		// bypass both our rulePrio and sing-tun's TUN routing rules (ruleIndex..ruleIndex+9).
		gotoPrio = ruleIndex + singTunAutoRouteNopOffset
	} else {
		// Without auto_route, sing-tun installs no policy rule at ruleIndex; in Linux
		// fib_rules_lookup an unresolved FR_ACT_GOTO target falls through to the next rule
		// (rulePrio). Install an explicit FR_ACT_NOP anchor rule at ruleIndex so goto resolves.
		nop := netlink.NewRule()
		nop.Family = family
		nop.Priority = gotoPrio
		nop.Type = unix.FR_ACT_NOP
		if err := netlinkRuleAdd(nop); err != nil {
			return err
		}
		r.addedRules = append(r.addedRules, nop)
	}
	guard := netlink.NewRule()
	guard.Family = family
	guard.Priority = r.rulePrio - 1
	guard.Dst = dst
	guard.Mark = mark
	guard.MarkSet = true
	guard.Mask = int(int32(mark))
	guard.Goto = gotoPrio
	if err := netlinkRuleAdd(guard); err != nil {
		return err
	}
	r.addedRules = append(r.addedRules, guard)
	return nil
}

func (r *rootDnsHijack) setupIPv4(ctx context.Context, tunLink netlink.Link, dns4 netip.Addr, mark uint32, bypassExternalMark bool, autoRoute bool, ruleIndex int, appUID int, excludedRanges []ranges.Range[uint32]) error {
	route := &netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Dst:       &net.IPNet{IP: dns4.AsSlice(), Mask: net.CIDRMask(32, 32)},
		Table:     r.tableIndex,
	}
	dnsPrefix := netip.PrefixFrom(dns4, 32)
	rule := netlink.NewRule()
	rule.Family = unix.AF_INET
	rule.Priority = r.rulePrio
	rule.Dst = dnsPrefix
	rule.Table = r.tableIndex
	if err := r.addRouteAndRule(route, rule); err != nil {
		return E.Cause(err, "add ipv4 dns route/rule")
	}
	if bypassExternalMark {
		if err := r.addExternalDnsMarkGuard(unix.AF_INET, dnsPrefix, mark, autoRoute, ruleIndex); err != nil {
			return E.Cause(err, "add ipv4 dns fwmark guard rule")
		}
	}

	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-o", "lo", "-j", "RETURN"},
	}
	if mark != 0 {
		markExpr := fmt.Sprintf("0x%x/0x%x", mark, mark)
		steps = append(steps, []string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "127.0.0.0/8", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "169.254.0.0/16", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "224.0.0.0/4", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "255.255.255.255", "-j", "RETURN"},
	)
	steps = appendOwnerExcludeSteps(steps, "nat", naraboxDnsOutChain, appUID, excludedRanges)
	target := net.JoinHostPort(dns4.String(), "53")
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "!", "-o", "lo", "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "!", "-o", "lo", "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		// Scope OUTPUT jumps to port 53 so non-DNS connections never enter the chain or scan per-app owner rules.
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsOutChain},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsOutChain},
	)
	return applyChainSteps(ctx, r.iptablesPath, "nat", "OUTPUT", naraboxDnsOutChain, steps)
}

func (r *rootDnsHijack) setupIPv6Nat(ctx context.Context, tunLink netlink.Link, dns6 netip.Addr, mark uint32, bypassExternalMark bool, autoRoute bool, ruleIndex int, appUID int, excludedRanges []ranges.Range[uint32]) error {
	route := &netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Dst:       &net.IPNet{IP: dns6.AsSlice(), Mask: net.CIDRMask(128, 128)},
		Table:     r.tableIndex,
	}
	dnsPrefix := netip.PrefixFrom(dns6, 128)
	rule := netlink.NewRule()
	rule.Family = unix.AF_INET6
	rule.Priority = r.rulePrio
	rule.Dst = dnsPrefix
	rule.Table = r.tableIndex
	if err := r.addRouteAndRule(route, rule); err != nil {
		return E.Cause(err, "add ipv6 dns route/rule")
	}
	if bypassExternalMark {
		if err := r.addExternalDnsMarkGuard(unix.AF_INET6, dnsPrefix, mark, autoRoute, ruleIndex); err != nil {
			return E.Cause(err, "add ipv6 dns fwmark guard rule")
		}
	}

	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-o", "lo", "-j", "RETURN"},
	}
	if mark != 0 {
		markExpr := fmt.Sprintf("0x%x/0x%x", mark, mark)
		steps = append(steps, []string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "::1/128", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "fe80::/10", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "ff00::/8", "-j", "RETURN"},
	)
	steps = appendOwnerExcludeSteps(steps, "nat", naraboxDnsOutChain, appUID, excludedRanges)
	target := net.JoinHostPort(dns6.String(), "53")
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "!", "-o", "lo", "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "!", "-o", "lo", "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsOutChain},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsOutChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "nat", "OUTPUT", naraboxDnsOutChain, steps)
}

func (r *rootDnsHijack) setupIPv6Block(ctx context.Context, exemptions []markExemption, appUID int, excludedRanges []ranges.Range[uint32]) error {
	steps := [][]string{
		{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-o", "lo", "-j", "RETURN"},
	}
	for _, exemption := range exemptions {
		markExpr := fmt.Sprintf("0x%x/0x%x", exemption.value, exemption.mask)
		steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-d", "::1/128", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-d", "fe80::/10", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-d", "ff00::/8", "-j", "RETURN"},
	)
	steps = appendOwnerExcludeSteps(steps, "filter", naraboxDnsV6BlockChain, appUID, excludedRanges)
	steps = append(steps,
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "!", "-o", "lo", "-p", "udp", "--dport", "53", "-j", "REJECT"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "!", "-o", "lo", "-p", "tcp", "--dport", "53", "-j", "REJECT", "--reject-with", "tcp-reset"},
		// Scope filter OUTPUT jumps to port 53 so IPv6 data packets skip per-packet mark/owner checks.
		[]string{"-w", "2", "-t", "filter", "-I", "OUTPUT", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsV6BlockChain},
		[]string{"-w", "2", "-t", "filter", "-I", "OUTPUT", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsV6BlockChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "filter", "OUTPUT", naraboxDnsV6BlockChain, steps)
}

// resolveRestoreBinary finds the sibling iptables-restore / ip6tables-restore binary
// next to bin so tests with fake iptables binaries do not accidentally invoke host restore tools.
func resolveRestoreBinary(bin string) string {
	if bin == "" {
		return ""
	}
	candidate := filepath.Join(filepath.Dir(bin), filepath.Base(bin)+"-restore")
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return ""
}

// buildIptablesRestoreScript converts per-rule iptables CLI args into a single atomic
// iptables-restore --noflush payload.
func buildIptablesRestoreScript(table, chain string, steps [][]string) string {
	var sb strings.Builder
	sb.WriteByte('*')
	sb.WriteString(table)
	sb.WriteByte('\n')
	sb.WriteByte(':')
	sb.WriteString(chain)
	sb.WriteString(" - [0:0]\n-F ")
	sb.WriteString(chain)
	sb.WriteByte('\n')
	for _, args := range steps {
		// Strip leading "-w 2 -t <table>" prefix already provided by iptables-restore header.
		ruleArgs := args
		for len(ruleArgs) >= 2 && (ruleArgs[0] == "-w" || ruleArgs[0] == "-t") {
			ruleArgs = ruleArgs[2:]
		}
		sb.WriteString(strings.Join(ruleArgs, " "))
		sb.WriteByte('\n')
	}
	sb.WriteString("COMMIT\n")
	return sb.String()
}

// applyChainSteps atomically installs a chain via iptables-restore --noflush when available
// (avoiding O(N) subprocess forks for large per-app UID exclude lists), and falls back to
// sequential iptables invocations if restore is absent or rejected by the ROM.
func applyChainSteps(ctx context.Context, bin, table, hook, chain string, steps [][]string) error {
	if restoreBin := resolveRestoreBinary(bin); restoreBin != "" {
		payload := buildIptablesRestoreScript(table, chain, steps)
		if err := runIptablesRestoreContext(ctx, iptablesCommandTimeout, restoreBin, payload); err == nil {
			return nil
		} else if ctx.Err() != nil {
			// Callers invoke r.cleanup() immediately on context cancellation/timeout; skip a duplicate cleanup pass here.
			return err
		} else if isIptablesLockError(err) {
			// Skip redundant deleteChainFully here: callers invoke r.cleanup() immediately on
			// error, and re-probing a locked xtables table holds reloadMu + dnsMu needlessly.
			return err
		} else if !deleteChainFully(bin, table, hook, chain) {
			// Do not fall back to sequential -I OUTPUT 1 insertions on a dirty/locked chain.
			return E.Cause(err, "cleanup chain after iptables-restore failure")
		}
	}

	if err := runIptablesContext(ctx, iptablesCommandTimeout, bin, "-w", "2", "-t", table, "-N", chain); err != nil {
		if ctx.Err() != nil || isIptablesLockError(err) {
			return err
		}
	}
	if err := runIptablesContext(ctx, iptablesCommandTimeout, bin, "-w", "2", "-t", table, "-F", chain); err != nil {
		return err
	}
	for _, args := range steps {
		if err := runIptablesContext(ctx, iptablesCommandTimeout, bin, args...); err != nil {
			if ctx.Err() == nil {
				deleteChainFully(bin, table, hook, chain)
			}
			return err
		}
	}
	return nil
}

func runIptablesRestoreContext(parent context.Context, timeout time.Duration, restoreBin, payload string) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, restoreBin, "--noflush", "-w", "2")
	cmd.Stdin = strings.NewReader(payload)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return E.Cause(ctxErr, restoreBin, " command timed out or canceled: ", strings.TrimSpace(string(out)))
		}
		return E.Cause(err, restoreBin, " --noflush: ", strings.TrimSpace(string(out)))
	}
	return nil
}

// iptablesSetupBudget bounds the total time spent installing one DNS hijack configuration.
var iptablesSetupBudget = 8 * time.Second

// iptablesCleanupBudget bounds the total time spent tearing down chains (including hung
// iptables binaries or held xtables locks); overridable in tests.
var iptablesCleanupBudget = 5 * time.Second

func deleteChainFully(bin, table, hook, chain string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), iptablesCleanupBudget)
	defer cancel()
	return deleteChainFullyContext(ctx, bin, table, hook, chain)
}

func isIptablesLockError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "xtables lock") || strings.Contains(msg, "exit status 4")
}

func isIptablesMissingChainError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no chain/target/match by that name") ||
		strings.Contains(msg, "does not exist")
}

func deleteChainFullyContext(ctx context.Context, bin, table, hook, chain string) bool {
	if bin == "" {
		return true
	}
	// Fast-path: netfilter refcounts every jump target, so a nonexistent chain cannot have
	// live OUTPUT jumps. Probing -S skips 4 redundant -D/-F/-X subprocess forks per missing
	// chain on cold startup (15 -> 3 forks across the 3 narabox chains).
	if err := runIptablesContext(ctx, iptablesCommandTimeout, bin, "-w", "2", "-t", table, "-S", chain); err != nil {
		if ctx.Err() != nil || isIptablesLockError(err) {
			return false
		}
		if isIptablesMissingChainError(err) {
			return true
		}
	}
	cleanOK := true
	// Delete current port-53 scoped jumps and legacy unscoped jumps (upgrade/crash leftovers).
	jumpSpecs := [][]string{
		{"-w", "2", "-t", table, "-D", hook, "-p", "udp", "--dport", "53", "-j", chain},
		{"-w", "2", "-t", table, "-D", hook, "-p", "tcp", "--dport", "53", "-j", chain},
		{"-w", "2", "-t", table, "-D", hook, "-j", chain},
	}
	for _, spec := range jumpSpecs {
		exhausted := false
		for range maxChainDeletePasses {
			err := runIptablesContext(ctx, iptablesCommandTimeout, bin, spec...)
			if err != nil {
				if ctx.Err() != nil || isIptablesLockError(err) {
					return false
				}
				exhausted = true
				break
			}
		}
		if !exhausted {
			cleanOK = false
		}
	}
	if err := runIptablesContext(ctx, iptablesCommandTimeout, bin, "-w", "2", "-t", table, "-F", chain); err != nil {
		if ctx.Err() != nil || isIptablesLockError(err) {
			return false
		}
		if !isIptablesMissingChainError(err) {
			cleanOK = false
		}
	}
	if err := runIptablesContext(ctx, iptablesCommandTimeout, bin, "-w", "2", "-t", table, "-X", chain); err != nil {
		if ctx.Err() != nil || isIptablesLockError(err) {
			return false
		}
		if !isIptablesMissingChainError(err) {
			cleanOK = false
		}
	}
	return cleanOK && ctx.Err() == nil
}

func (r *rootDnsHijack) cleanupIPv6BlockOnSetupFailure() {
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	if deleteChainFully(r.ip6tablesPath, "filter", "OUTPUT", naraboxDnsV6BlockChain) {
		r.v6BlockTouched = false
		r.v6BlockDirty = false
	} else {
		r.v6BlockTouched = true
		r.v6BlockDirty = true
		r.initialCleanDone = false
		r.writeDirtyFile()
	}
	r.v6BlockActive = false
}

func (r *rootDnsHijack) cleanupIPv6Nat() {
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	if deleteChainFully(r.ip6tablesPath, "nat", "OUTPUT", naraboxDnsOutChain) {
		r.v6NatTouched = false
		r.v6NatDirty = false
	} else {
		r.v6NatTouched = true
		r.v6NatDirty = true
		r.initialCleanDone = false
	}

	// Only remove the exact IPv6 rules/routes we installed (never scan-delete by priority).
	v6NetlinkClean := true
	keptRules := make([]*netlink.Rule, 0, len(r.addedRules))
	for _, rule := range r.addedRules {
		if rule.Family == unix.AF_INET6 {
			if err := netlinkRuleDel(rule); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) {
				log.StdLogger().Warn("root dns hijack: delete ipv6 rule failed: ", err)
				keptRules = append(keptRules, rule)
				v6NetlinkClean = false
			}
		} else {
			keptRules = append(keptRules, rule)
		}
	}
	r.addedRules = keptRules

	keptRoutes := make([]*netlink.Route, 0, len(r.addedRoutes))
	for _, route := range r.addedRoutes {
		if route.Dst != nil && route.Dst.IP.To4() == nil {
			if err := netlinkRouteDel(route); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) {
				log.StdLogger().Warn("root dns hijack: delete ipv6 route failed: ", err)
				keptRoutes = append(keptRoutes, route)
				v6NetlinkClean = false
			}
		} else {
			keptRoutes = append(keptRoutes, route)
		}
	}
	r.addedRoutes = keptRoutes
	if !v6NetlinkClean {
		r.v6NatTouched = true
		r.v6NatDirty = true
		r.initialCleanDone = false
	}
	r.v6NatActive = false
}

func (r *rootDnsHijack) cleanup() {
	if r.iptablesPath == "" {
		r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	}
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	ctx, cancel := context.WithTimeout(context.Background(), iptablesCleanupBudget)
	defer cancel()
	// First cleanup (or recovery after a timed-out/locked cleanup) sweeps all 3 chains to clear any
	// crash leftovers from a prior daemon. Subsequent reloads/exits only tear down chains that
	// this instance activated or attempted to install, saving 6-9 iptables forks in dual-stack
	// auto_redirect mode while never leaking partially-installed chains.
	fullSweep := !r.initialCleanDone
	cleanOK := true
	if fullSweep || r.v4Active || r.v4Touched || r.v4Dirty {
		if deleteChainFullyContext(ctx, r.iptablesPath, "nat", "OUTPUT", naraboxDnsOutChain) {
			r.v4Dirty = false
		} else {
			r.v4Dirty = true
			cleanOK = false
		}
	}
	if fullSweep || r.v6NatActive || r.v6NatTouched || r.v6NatDirty {
		if deleteChainFullyContext(ctx, r.ip6tablesPath, "nat", "OUTPUT", naraboxDnsOutChain) {
			r.v6NatDirty = false
		} else {
			r.v6NatDirty = true
			cleanOK = false
		}
	}
	if fullSweep || r.v6BlockActive || r.v6BlockTouched || r.v6BlockDirty {
		if deleteChainFullyContext(ctx, r.ip6tablesPath, "filter", "OUTPUT", naraboxDnsV6BlockChain) {
			r.v6BlockDirty = false
		} else {
			r.v6BlockDirty = true
			cleanOK = false
		}
	}

	// On initial cleanup, also remove any stale kernel rules persisted by a previously crashed
	// daemon before removing root-tun-dns.rules so old policy rules never leak permanently.
	if fullSweep && !r.cleanupPersistedRulesFile() {
		cleanOK = false
	}
	// Delete only the exact netlink rules/routes added by this instance.
	var remainingRules []*netlink.Rule
	for _, rule := range r.addedRules {
		if err := netlinkRuleDel(rule); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) {
			log.StdLogger().Warn("root dns hijack: delete rule failed: ", err)
			remainingRules = append(remainingRules, rule)
			cleanOK = false
		}
	}
	r.addedRules = remainingRules
	var remainingRoutes []*netlink.Route
	for _, route := range r.addedRoutes {
		if err := netlinkRouteDel(route); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) {
			log.StdLogger().Warn("root dns hijack: delete route failed: ", err)
			remainingRoutes = append(remainingRoutes, route)
			cleanOK = false
		}
	}
	r.addedRoutes = remainingRoutes

	// Only mark state clean and remove persisted rules/dirty markers when teardown completed
	// within the cleanup budget without xtables lock failures. If teardown failed, retain
	// root-tun-dns.rules and persist a root-tun-dns.dirty marker so Android's RootDaemonController
	// knows not to skip residual shell cleanup after SIGTERM exit.
	cleanOK = cleanOK && ctx.Err() == nil
	if cleanOK {
		r.removeRulesFile()
		r.removeDirtyFile()
		r.v4Touched = false
		r.v6NatTouched = false
		r.v6BlockTouched = false
	} else {
		// Ensure any live unremoved rules added during a failed setup (before saveRulesFile
		// ran at the end of setup) are persisted for Android's residual cleanup script.
		if len(r.addedRules) > 0 {
			r.saveRulesFile()
		}
		r.writeDirtyFile()
	}
	r.tableIndex = 0
	r.rulePrio = 0
	r.dns4 = netip.Addr{}
	r.dns6 = netip.Addr{}
	r.v4Active = false
	r.v6NatActive = false
	r.v6BlockActive = false
	r.autoRedirectHijackActive = false
	r.cleaned = cleanOK
	r.initialCleanDone = cleanOK
}

func (r *rootDnsHijack) dirtyFilePath() string {
	if r.rulesFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(r.rulesFile), "root-tun-dns.dirty")
}

func (r *rootDnsHijack) hasPersistedState() bool {
	if r.rulesFile != "" {
		if _, err := os.Lstat(r.rulesFile); err == nil {
			return true
		}
		if _, err := os.Lstat(r.rulesFile + ".tmp"); err == nil {
			return true
		}
	}
	if dirtyPath := r.dirtyFilePath(); dirtyPath != "" {
		if _, err := os.Lstat(dirtyPath); err == nil {
			return true
		}
	}
	return false
}

func (r *rootDnsHijack) writeDirtyFile() {
	dirtyPath := r.dirtyFilePath()
	if dirtyPath == "" {
		return
	}
	if err := writeRegularFileNoFollow(dirtyPath, []byte("dirty\n"), 0o644); err != nil {
		log.StdLogger().Warn("root dns hijack: write dirty marker failed: ", err)
	}
}

func (r *rootDnsHijack) removeDirtyFile() {
	if dirtyPath := r.dirtyFilePath(); dirtyPath != "" {
		_ = os.Remove(dirtyPath)
	}
}

func (r *rootDnsHijack) saveRulesFile() {
	if r.rulesFile == "" {
		return
	}
	var sb strings.Builder
	for _, rule := range r.addedRules {
		if rule.Type == unix.FR_ACT_NOP && rule.Priority > 0 {
			family := "inet_nop"
			if rule.Family == unix.AF_INET6 {
				family = "inet6_nop"
			}
			fmt.Fprintf(&sb, "%s %d\n", family, rule.Priority)
			continue
		}
		if rule.Dst == (netip.Prefix{}) {
			continue
		}
		if rule.Goto > 0 {
			family := "inet_goto"
			if rule.Family == unix.AF_INET6 {
				family = "inet6_goto"
			}
			fmt.Fprintf(&sb, "%s %d %d 0x%x %s\n", family, rule.Priority, rule.Goto, rule.Mark, rule.Dst.String())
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
	if err := writeRegularFileNoFollow(tmp, []byte(sb.String()), 0o644); err != nil {
		log.StdLogger().Warn("root dns hijack: write rules file failed: ", err)
		return
	}
	if err := os.Rename(tmp, r.rulesFile); err != nil {
		log.StdLogger().Warn("root dns hijack: rename rules file failed: ", err)
		_ = os.Remove(tmp)
	}
}

func writeRegularFileNoFollow(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return E.New("target is not a regular file")
	}
	if err = f.Truncate(0); err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}

func (r *rootDnsHijack) cleanupPersistedRulesFile() bool {
	if r.rulesFile == "" {
		return true
	}
	f, err := os.OpenFile(r.rulesFile, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		if statErr != nil {
			log.StdLogger().Warn("root dns hijack: stat rules file failed: ", statErr)
		} else {
			log.StdLogger().Warn("root dns hijack: rules file is not a regular file")
		}
		return false
	}
	deleteRuleLoop := func(rule *netlink.Rule) bool {
		for range maxChainDeletePasses {
			delErr := netlinkRuleDel(rule)
			if delErr != nil {
				if errors.Is(delErr, unix.ENOENT) || errors.Is(delErr, unix.ESRCH) {
					return true
				}
				log.StdLogger().Warn("root dns hijack: delete persisted rule failed: ", delErr)
				return false
			}
		}
		log.StdLogger().Warn("root dns hijack: persisted rule deletion exceeded max passes: prio=", rule.Priority)
		return false
	}
	cleanOK := true
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		switch len(fields) {
		case 2:
			family := 0
			switch fields[0] {
			case "inet_nop":
				family = unix.AF_INET
			case "inet6_nop":
				family = unix.AF_INET6
			default:
				continue
			}
			prio, err1 := strconv.Atoi(fields[1])
			if err1 != nil || prio <= 0 {
				continue
			}
			rule := netlink.NewRule()
			rule.Family = family
			rule.Priority = prio
			rule.Type = unix.FR_ACT_NOP
			if !deleteRuleLoop(rule) {
				cleanOK = false
			}
		case 4:
			family := 0
			switch fields[0] {
			case "inet":
				family = unix.AF_INET
			case "inet6":
				family = unix.AF_INET6
			default:
				continue
			}
			prio, err1 := strconv.Atoi(fields[1])
			table, err2 := strconv.Atoi(fields[2])
			dst, err3 := netip.ParsePrefix(fields[3])
			if err1 != nil || err2 != nil || err3 != nil || prio <= 0 || table <= 0 {
				continue
			}
			rule := netlink.NewRule()
			rule.Family = family
			rule.Priority = prio
			rule.Table = table
			rule.Dst = dst
			if !deleteRuleLoop(rule) {
				cleanOK = false
			}
		case 5:
			family := 0
			switch fields[0] {
			case "inet_goto":
				family = unix.AF_INET
			case "inet6_goto":
				family = unix.AF_INET6
			default:
				continue
			}
			prio, err1 := strconv.Atoi(fields[1])
			gotoPrio, err2 := strconv.Atoi(fields[2])
			markVal, err3 := strconv.ParseUint(fields[3], 0, 32)
			dst, err4 := netip.ParsePrefix(fields[4])
			if err1 != nil || err2 != nil || err3 != nil || err4 != nil || prio <= 0 || gotoPrio <= 0 {
				continue
			}
			rule := netlink.NewRule()
			rule.Family = family
			rule.Priority = prio
			rule.Goto = gotoPrio
			rule.Mark = uint32(markVal)
			rule.MarkSet = true
			rule.Mask = int(int32(uint32(markVal)))
			rule.Dst = dst
			if !deleteRuleLoop(rule) {
				cleanOK = false
			}
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		log.StdLogger().Warn("root dns hijack: read rules file failed: ", scanErr)
		return false
	}
	return cleanOK
}

func (r *rootDnsHijack) removeRulesFile() {
	if r.rulesFile != "" {
		_ = os.Remove(r.rulesFile)
		_ = os.Remove(r.rulesFile + ".tmp")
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

// runIptablesContext bounds external iptables execution with a deadline so a hung
// binary (e.g. stuck xtables lock or wrapper script) cannot block reloadMu or cleanup forever.
func runIptablesContext(parent context.Context, timeout time.Duration, bin string, args ...string) error {
	if bin == "" {
		return E.New("iptables binary path is empty")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	// Bound post-kill pipe drain in case a wrapper script leaves child processes holding stdout/stderr.
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return E.Cause(ctxErr, bin, " command timed out or canceled: ", strings.TrimSpace(string(out)))
		}
		return E.Cause(err, bin, " ", strings.Join(args, " "), ": ", strings.TrimSpace(string(out)))
	}
	return nil
}

func flushAndroidDnsCache() {
	ndc := resolveBinary("/system/bin/ndc", "ndc")
	if ndc == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, ndc, "resolver", "flushdefaultif").Run()
}
