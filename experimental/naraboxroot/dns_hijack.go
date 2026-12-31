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
	"sync/atomic"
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
	v4MangleActive           bool
	v4PostGuardActive        bool
	v6NatActive              bool
	v6MangleActive           bool
	v6BlockActive            bool
	v6PostGuardActive        bool
	v6DataBlockActive        bool
	v6DataBlockFwdActive     bool
	autoRedirectHijackActive bool
	v4Touched                bool
	v4MangleTouched          bool
	v4PostGuardTouched       bool
	v6NatTouched             bool
	v6MangleTouched          bool
	v6BlockTouched           bool
	v6PostGuardTouched       bool
	v6DataBlockTouched       bool
	v6DataBlockFwdTouched    bool
	v4Dirty                  bool
	v4MangleDirty            bool
	v4PostGuardDirty         bool
	v6NatDirty               bool
	v6MangleDirty            bool
	v6BlockDirty             bool
	v6PostGuardDirty         bool
	v6DataBlockDirty         bool
	v6DataBlockFwdDirty      bool
	v6ExternalDnsMark        uint32
	tcpMSS                   uint
	mssOutActive             bool
	mssInActive              bool
	mssOutTouched            bool
	mssInTouched             bool
	mssOutDirty              bool
	mssInDirty               bool
	addedRules               []*netlink.Rule
	addedRoutes              []*netlink.Route
	uncleanedPersistedRules  []string
	persistedRulesUnreadable bool
	attempted                bool
	cleaned                  bool
	initialCleanDone         bool
}

func (r *rootDnsHijack) setup(parent context.Context, configBytes []byte, appUID int) error {
	return r.setupForOSWithOptions(parent, configBytes, appUID, runtime.GOOS == "android", false)
}

func (r *rootDnsHijack) setupWithOptions(parent context.Context, configBytes []byte, appUID int, blockIPv6Data bool) error {
	return r.setupForOSWithOptions(parent, configBytes, appUID, runtime.GOOS == "android", blockIPv6Data)
}

func (r *rootDnsHijack) setupForOS(parent context.Context, configBytes []byte, appUID int, isAndroid bool) error {
	return r.setupForOSWithOptions(parent, configBytes, appUID, isAndroid, false)
}

func (r *rootDnsHijack) setupForOSWithOptions(parent context.Context, configBytes []byte, appUID int, isAndroid bool, blockIPv6Data bool) error {
	if !r.cleaned {
		r.cleanup()
	}

	cfg, err := parseRootDnsConfigForOS(configBytes, isAndroid)
	if err != nil {
		return E.Cause(err, "parse config")
	}
	var tunInbounds []*rootTunInfo
	if blockIPv6Data {
		tunInbounds, err = parseTunInboundsForOS(configBytes, isAndroid)
		if err != nil {
			return E.Cause(err, "parse tun config")
		}
	}

	wantDnsHijack := cfg != nil && (cfg.dns4.IsValid() || cfg.dns6.IsValid())
	if wantDnsHijack && cfg.hasExplicitDnsAddress && !cfg.hasUdp53Hijack {
		// When tun.dns_address is explicitly configured, sing-box 1.15 leaves built-in
		// t.dnsHijackAddress empty (protocol/tun/inbound.go:340) regardless of whether
		// route.rules is empty or non-empty, relying entirely on route.rules hijack-dns.
		// Installing DNAT without reachable UDP/53 hijack-dns coverage would blackhole DNS.
		log.StdLogger().Warn("root dns hijack skipped: explicit dns_address configured without reachable UDP/53 hijack-dns route rule")
		wantDnsHijack = false
	} else if wantDnsHijack && cfg.hasRouteRules && !cfg.hasTcp53Hijack {
		log.StdLogger().Warn("root dns hijack: route.rules lacks reachable TCP/53 hijack-dns coverage; TCP DNS queries may fail")
	}

	var rootNetNsTuns []*rootTunInfo
	for _, info := range tunInbounds {
		if info.netNs == "" {
			rootNetNsTuns = append(rootNetNsTuns, info)
		}
	}
	var primaryTunInfo *rootTunInfo
	wantV6DataBlock := false
	if blockIPv6Data && len(rootNetNsTuns) > 0 {
		anyIPv6 := false
		for _, info := range rootNetNsTuns {
			if info.tunAddr6.IsValid() {
				anyIPv6 = true
				break
			}
		}
		if anyIPv6 {
			log.StdLogger().Warn("root ipv6 data block ignored: at least one tun inbound has IPv6 enabled")
		} else {
			primaryTunInfo = selectPrimaryV6BlockTun(rootNetNsTuns)
			wantV6DataBlock = true
		}
	}

	if !wantDnsHijack && !wantV6DataBlock {
		if r.tcpMSS > 0 {
			r.cleaned = false
			ctx, cancel := context.WithTimeout(parent, iptablesSetupBudget)
			defer cancel()
			r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
			r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
			if mssErr := r.setupTcpMssClamp(ctx); mssErr != nil {
				r.cleanup()
				return E.Cause(mssErr, "setup tcp mss clamp")
			}
		}
		return nil
	}
	r.cleaned = false
	ctx, cancel := context.WithTimeout(parent, iptablesSetupBudget)
	defer cancel()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return E.Cause(ctxErr, "setup dns hijack")
	}

	r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	if r.ip6tablesPath == "" {
		log.StdLogger().Warn("root dns hijack: ip6tables not found, ipv6 handling skipped")
	}
	if mssErr := r.setupTcpMssClamp(ctx); mssErr != nil {
		r.cleanup()
		return E.Cause(mssErr, "setup tcp mss clamp")
	}

	installV6DataBlock := func() error {
		if !wantV6DataBlock {
			return nil
		}
		if r.ip6tablesPath == "" {
			r.cleanup()
			return E.New("ip6tables binary not found for ipv6 data block")
		}
		if r.v6DataBlockDirty || r.v6DataBlockFwdDirty {
			r.cleanup()
			return E.New("previous ipv6 data block cleanup did not complete")
		}
		if !wantDnsHijack && primaryTunInfo.unsupportedFilters {
			log.StdLogger().Warn("root ipv6 data block: include/exclude package, mac or interface filters are not applied to owner rules; only uid and android user rules are exempted")
		}
		var dataExemptions []markExemption
		if primaryTunInfo.autoRedirect {
			dataExemptions, _, _ = autoRedirectIPv6BlockMarksForOS(&rootDnsConfig{
				autoRedirectInputMark:  primaryTunInfo.autoRedirectInputMark,
				autoRedirectOutputMark: primaryTunInfo.autoRedirectOutputMark,
				autoRedirectResetMark:  primaryTunInfo.autoRedirectResetMark,
			}, isAndroid, false)
		} else if primaryTunInfo.mark != 0 && !primaryTunInfo.reservedDefaultMark {
			dataExemptions = append(dataExemptions, markExemption{value: primaryTunInfo.mark, mask: primaryTunInfo.mark})
		}
		dataExemptUID0 := !primaryTunInfo.autoRedirect && (primaryTunInfo.mark == 0 || primaryTunInfo.reservedDefaultMark)
		// Only let port 53 pass through narabox-v6-blk when narabox-dns-v6blk or IPv6 NAT DNS
		// hijack is actually active; otherwise block IPv6 port 53 here as well so DNS cannot leak.
		allowPort53 := r.v6BlockActive || r.v6NatActive
		r.v6DataBlockTouched = true
		if blockErr := r.setupIPv6DataBlock(ctx, dataExemptions, appUID, dataExemptUID0, primaryTunInfo.excludedUIDRanges, allowPort53); blockErr != nil {
			log.StdLogger().Warn("root ipv6 data block failed: ", blockErr)
			r.cleanup()
			return E.Cause(blockErr, "setup ipv6 data block")
		}
		r.v6DataBlockActive = true
		// Also block forwarded IPv6 traffic (hotspot/USB tethering) via filter FORWARD without
		// xt_owner rules (invalid in FORWARD).
		r.v6DataBlockFwdTouched = true
		if fwdErr := r.setupIPv6DataBlockForward(ctx, dataExemptions); fwdErr != nil {
			log.StdLogger().Warn("root ipv6 forward data block failed: ", fwdErr)
			r.cleanup()
			return E.Cause(fwdErr, "setup ipv6 forward data block")
		}
		r.v6DataBlockFwdActive = true
		return nil
	}

	if !wantDnsHijack {
		return installV6DataBlock()
	}

	if cfg.hijackTunCount > 1 {
		log.StdLogger().Warn("root dns hijack: multiple tun inbounds use dns_mode hijack (", cfg.hijackTunCount, "), only the first one is configured")
	}
	if cfg.unsupportedFilters {
		log.StdLogger().Warn("root dns hijack: include/exclude package, mac or interface filters are not applied to dns hijack owner rules; only uid and android user rules are exempted")
	}
	if cfg.reservedDefaultMark {
		log.StdLogger().Warn("root dns hijack: route.default_mark (", fmt.Sprintf("0x%x", cfg.mark), ") overlaps Android netd reserved bits (0xE31FFFFF) and may bypass DNS hijack")
	} else if !cfg.autoRedirect && cfg.mark == 0 {
		log.StdLogger().Warn("root dns hijack: route.default_mark is unset; relying on uid 0 exemption only")
	}

	// Only fall back to unconditional UID 0 exemption when sing-box itself has no valid fwmark
	// protecting its own outbound traffic; otherwise honor excludedUIDRanges (matching tunRootProcessPolicy).
	exemptUID0 := !cfg.autoRedirect && (cfg.mark == 0 || cfg.reservedDefaultMark)

	// sing-box v1.15 sing-tun natively hijacks Android DNS over iptables/NFQUEUE when auto_redirect is enabled.
	if cfg.autoRedirect {
		// Resolve the live TUN interface name once for both postrouting guards. A guard must never
		// be installed with an empty interface name: without the "-o <tunIface> RETURN" exemption its
		// DROP rule would blackhole every successfully rerouted DNS packet.
		tunIface := ""
		if cfg.dns4.IsValid() || cfg.dns6.IsValid() {
			tunIface = cfg.ifaceName
			if tunLink, linkErr := findTunLink(cfg.ifaceName, cfg.tunAddr4, cfg.tunAddr6); linkErr == nil && tunLink != nil && tunLink.Attrs() != nil && tunLink.Attrs().Name != "" {
				tunIface = tunLink.Attrs().Name
			}
		}
		if r.ip6tablesPath != "" {
			disableNFTables, parseErr := strconv.ParseBool(os.Getenv("DISABLE_NFTABLES"))
			enableTProxy := cfg.tunAddr6.IsValid() && (isAndroid || (parseErr == nil && disableNFTables))
			exemptions, inputMarkExemption, tproxyMarkExemption := autoRedirectIPv6BlockMarksForOS(cfg, isAndroid, enableTProxy)
			if r.v6BlockDirty {
				log.StdLogger().Warn("root dns hijack ipv6 block skipped: previous cleanup did not complete")
			} else if !cfg.dns6.IsValid() || cfg.dns4.IsValid() {
				// sing-tun sets enableIPv6 = len(Inet6Address) > 0 and enables TPROXY on Android whenever
				// enableIPv6 is true (even if dns_address is IPv4-only or the IPv6 prefix has no Next()).
				// When dns6 is invalid, reject all IPv6 port 53 in filter OUTPUT to force IPv4 DNS hijack.
				// When both dns6 and dns4 are valid, reject only link-local fe80::/10 port 53 in filter
				// OUTPUT so netd fails fast (<1ms) off un-reroutable router RDNSS fe80::1 onto hijacked
				// IPv4 / global IPv6 DNS. Do NOT match inputMark/tproxyMark in filter OUTPUT: Linux
				// ip6_route_me_harder() updates skb_dst(skb) in mangle OUTPUT without updating
				// nf_hook_state.out for subsequent OUTPUT hooks, so filter OUTPUT still sees pre-reroute
				// wlan0/rmnet and would reject all global IPv6 DNS; the failed-reroute guard belongs in
				// mangle POSTROUTING (narabox-dns-v6guard) where -o reflects the rerouted device.
				// Do NOT exempt Android's protectedFromVpn bit (0x20000): netd sets 0x20000 on its own
				// system DNS resolver sockets (e.g. fwmark 0x0F0068).
				linkLocalOnly := cfg.dns6.IsValid()
				blockTunIface := ""
				if linkLocalOnly {
					blockTunIface = tunIface
				}
				r.v6BlockTouched = true
				if err := r.setupIPv6Block(ctx, exemptions, appUID, false, cfg.excludedUIDRanges, linkLocalOnly, blockTunIface); err != nil {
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
			if cfg.dns6.IsValid() {
				if r.v6PostGuardDirty {
					log.StdLogger().Warn("root dns hijack ipv6 postrouting guard skipped: previous cleanup did not complete")
				} else {
					var failedInputMark markExemption
					if tunIface != "" {
						failedInputMark = inputMarkExemption
					}
					if failedInputMark.mask != 0 || tproxyMarkExemption.mask != 0 {
						r.v6PostGuardTouched = true
						if err := r.setupIPv6PostGuard(ctx, tunIface, failedInputMark, tproxyMarkExemption); err != nil {
							log.StdLogger().Warn("root dns hijack ipv6 postrouting guard failed: ", err)
							if ctx.Err() != nil {
								r.cleanup()
								return E.Cause(ctx.Err(), "setup ipv6 dns postrouting guard")
							}
							r.cleanupIPv6PostGuardOnSetupFailure()
						} else {
							r.v6PostGuardActive = true
						}
					}
				}
			}
		}
		if cfg.dns4.IsValid() && r.iptablesPath != "" {
			// Mirror the IPv6 guard: sing-tun DNATs UDP/53 to dns4 and relies on ip_route_me_harder()
			// after nat OUTPUT. A socket bound to a physical device (SO_BINDTODEVICE) keeps
			// flowi4_oif constrained, so table 2022 is suppressed and the plaintext query would
			// egress wlan0/rmnet with the DNATed destination.
			if r.v4PostGuardDirty {
				log.StdLogger().Warn("root dns hijack ipv4 postrouting guard skipped: previous cleanup did not complete")
			} else if tunIface == "" {
				log.StdLogger().Warn("root dns hijack ipv4 postrouting guard skipped: tun interface not resolved")
			} else {
				r.v4PostGuardTouched = true
				if err := r.setupIPv4PostGuard(ctx, tunIface); err != nil {
					log.StdLogger().Warn("root dns hijack ipv4 postrouting guard failed: ", err)
					if ctx.Err() != nil {
						r.cleanup()
						return E.Cause(ctx.Err(), "setup ipv4 dns postrouting guard")
					}
					r.cleanupIPv4PostGuardOnSetupFailure()
				} else {
					r.v4PostGuardActive = true
				}
			}
		}
		if err := installV6DataBlock(); err != nil {
			return err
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

	// Do NOT exempt Android's protectedFromVpn bit (0x20000) in root TUN mode: netd sets
	// 0x20000 on every system DNS resolver socket (e.g. fwmark 0x0F0068). sing-box's own
	// outbound sockets are exempted via route.default_mark and appUID.
	var fallbackBlockExemptions []markExemption
	exemptMark := cfg.mark
	if cfg.reservedDefaultMark {
		exemptMark = 0
	}
	if exemptMark != 0 {
		fallbackBlockExemptions = append(fallbackBlockExemptions, markExemption{value: exemptMark, mask: exemptMark})
	}
	if cfg.dns4.IsValid() {
		if r.v4Dirty || r.v4MangleDirty {
			r.cleanup()
			return E.New("previous ipv4 dns hijack cleanup did not complete")
		}
		if r.iptablesPath == "" {
			r.cleanup()
			return E.New("iptables binary not found for ipv4 dns hijack")
		}
		r.v4Touched = true
		externalDns4 := !cfg.tunPrefix4.IsValid() || !cfg.tunPrefix4.Contains(cfg.dns4)
		if err := r.setupIPv4(ctx, tunLink, cfg.dns4, cfg.mark, exemptMark, externalDns4, cfg.autoRoute, cfg.ruleIndex, appUID, exemptUID0, isAndroid, cfg.excludedUIDRanges); err != nil {
			r.cleanup()
			return E.Cause(err, "ipv4 dns hijack")
		}
		r.v4Active = true
		// Guard narabox-dns-out DNAT against oif-bound sockets that fail ip_route_me_harder onto TUN
		// (same leak class as the IPv6 nat guard). ctstate DNAT scoping keeps sing-box's own upstream
		// queries and excluded apps untouched even for an external dns4 without any dnsMark.
		if r.v4PostGuardDirty {
			log.StdLogger().Warn("root dns hijack ipv4 postrouting guard skipped: previous cleanup did not complete")
		} else if tunLink.Attrs().Name != "" {
			r.v4PostGuardTouched = true
			if guardErr := r.setupIPv4PostGuard(ctx, tunLink.Attrs().Name); guardErr != nil {
				log.StdLogger().Warn("root dns hijack ipv4 nat postrouting guard failed: ", guardErr)
				if ctx.Err() != nil {
					r.cleanup()
					return E.Cause(ctx.Err(), "setup ipv4 nat postrouting guard")
				}
				r.cleanupIPv4PostGuardOnSetupFailure()
			} else {
				r.v4PostGuardActive = true
			}
		}
	}

	if r.ip6tablesPath != "" {
		if cfg.dns6.IsValid() {
			// When IPv4 DNS fallback exists, reject link-local fe80::/10 port 53 in filter OUTPUT
			// before IPv6 NAT touches it: Linux refuses to reroute oif-bound fe80::1%wlan0 sockets
			// onto TUN even after DNAT, which would otherwise blackhole queries until netd times out.
			skipLinkLocalInV6Nat := false
			if cfg.dns4.IsValid() && !r.v6BlockDirty {
				r.v6BlockTouched = true
				if blockErr := r.setupIPv6Block(ctx, fallbackBlockExemptions, appUID, exemptUID0, cfg.excludedUIDRanges, true, tunLink.Attrs().Name); blockErr != nil {
					log.StdLogger().Warn("root dns hijack ipv6 link-local block failed: ", blockErr)
					if ctx.Err() != nil {
						r.cleanup()
						return E.Cause(ctx.Err(), "setup ipv6 link-local dns block")
					}
					r.cleanupIPv6BlockOnSetupFailure()
				} else {
					r.v6BlockActive = true
					skipLinkLocalInV6Nat = true
				}
			}
			r.v6NatTouched = true
			var v6NatErr error
			externalDns6 := !cfg.tunPrefix6.IsValid() || !cfg.tunPrefix6.Contains(cfg.dns6)
			if r.v6NatDirty || r.v6MangleDirty {
				v6NatErr = E.New("previous ipv6 nat dns hijack cleanup did not complete")
			} else {
				r.v6ExternalDnsMark = 0
				v6NatErr = r.setupIPv6Nat(ctx, tunLink, cfg.dns6, cfg.mark, exemptMark, externalDns6, cfg.autoRoute, cfg.ruleIndex, appUID, exemptUID0, isAndroid, cfg.excludedUIDRanges, skipLinkLocalInV6Nat)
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
					// Tear down any link-local-only narabox-dns-v6blk installed above before
					// installing the full-block chain so OUTPUT never accumulates duplicate jumps.
					if r.v6BlockActive || r.v6BlockTouched {
						r.cleanupIPv6BlockOnSetupFailure()
					}
					if r.v6BlockDirty {
						log.StdLogger().Warn("root dns hijack ipv6 block skipped: previous cleanup did not complete")
					} else {
						log.StdLogger().Warn("blocking ipv6 dns to force ipv4 fallback")
						r.v6BlockTouched = true
						if blockErr := r.setupIPv6Block(ctx, fallbackBlockExemptions, appUID, exemptUID0, cfg.excludedUIDRanges, false, ""); blockErr != nil {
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
				// Guard against oif-bound sockets (e.g. SO_BINDTODEVICE) whose global IPv6 port 53
				// packets get DNATed to dns6 but fail ip6_route_me_harder onto TUN and would egress
				// physical interfaces in plaintext.
				if !r.v6PostGuardDirty && tunLink.Attrs().Name != "" {
					r.v6PostGuardTouched = true
					if guardErr := r.setupIPv6NatPostGuard(ctx, tunLink.Attrs().Name, cfg.dns6, r.v6ExternalDnsMark, externalDns6, fallbackBlockExemptions); guardErr != nil {
						log.StdLogger().Warn("root dns hijack ipv6 nat postrouting guard failed: ", guardErr)
						if ctx.Err() != nil {
							r.cleanup()
							return E.Cause(ctx.Err(), "setup ipv6 nat postrouting guard")
						}
						r.cleanupIPv6PostGuardOnSetupFailure()
					} else {
						r.v6PostGuardActive = true
					}
				}
			}
		} else if r.v6BlockDirty {
			log.StdLogger().Warn("root dns hijack ipv6 block skipped: previous cleanup did not complete")
		} else {
			r.v6BlockTouched = true
			if blockErr := r.setupIPv6Block(ctx, fallbackBlockExemptions, appUID, exemptUID0, cfg.excludedUIDRanges, false, ""); blockErr != nil {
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

	if err := installV6DataBlock(); err != nil {
		return err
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
		" v4guard=", r.v4PostGuardActive,
		" v6guard=", r.v6PostGuardActive,
		" v6dataBlock=", r.v6DataBlockActive,
		" mss=", r.tcpMSS,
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
		return E.New("custom dns_address ", dst.Addr(), " outside tun prefix requires iproute2_rule_index >= 3 when mangle is unavailable")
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

func (r *rootDnsHijack) setupExternalDnsMangle(ctx context.Context, bin string, ipv6 bool, mark uint32, dnsMark uint32, appUID int, exemptUID0 bool, excludedRanges []ranges.Range[uint32], skipLinkLocal bool) error {
	steps := [][]string{
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-o", "lo", "-j", "RETURN"},
	}
	if mark != 0 {
		markExpr := fmt.Sprintf("0x%x/0x%x", mark, mark)
		steps = append(steps, []string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	if ipv6 {
		steps = append(steps,
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-d", "::1/128", "-j", "RETURN"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-d", "ff00::/8", "-j", "RETURN"},
		)
		if skipLinkLocal {
			steps = append(steps, []string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-d", "fe80::/10", "-j", "RETURN"})
		}
	} else {
		steps = append(steps,
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-d", "127.0.0.0/8", "-j", "RETURN"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-d", "169.254.0.0/16", "-j", "RETURN"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-d", "224.0.0.0/4", "-j", "RETURN"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "-d", "255.255.255.255", "-j", "RETURN"},
		)
	}
	steps = appendOwnerExcludeSteps(steps, "mangle", naraboxDnsMarkChain, appUID, exemptUID0, excludedRanges)
	setMarkExpr := fmt.Sprintf("0x%x/0x%x", dnsMark, dnsMark)
	steps = append(steps,
		[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "!", "-o", "lo", "-p", "udp", "--dport", "53", "-j", "MARK", "--set-xmark", setMarkExpr},
		[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsMarkChain, "!", "-o", "lo", "-p", "tcp", "--dport", "53", "-j", "MARK", "--set-xmark", setMarkExpr},
		[]string{"-w", "2", "-t", "mangle", "-I", "OUTPUT", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsMarkChain},
		[]string{"-w", "2", "-t", "mangle", "-I", "OUTPUT", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsMarkChain},
	)
	return applyChainSteps(ctx, bin, "mangle", "OUTPUT", naraboxDnsMarkChain, steps)
}

func (r *rootDnsHijack) setupIPv4(ctx context.Context, tunLink netlink.Link, dns4 netip.Addr, mark uint32, exemptMark uint32, externalDns bool, autoRoute bool, ruleIndex int, appUID int, exemptUID0 bool, isAndroid bool, excludedRanges []ranges.Range[uint32]) error {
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

	needLegacyMarkGuard := false
	if externalDns {
		dnsMark := allocateExternalDnsMarkForOS(mark, isAndroid)
		if dnsMark != 0 {
			r.v4MangleTouched = true
			if err := r.setupExternalDnsMangle(ctx, r.iptablesPath, false, exemptMark, dnsMark, appUID, exemptUID0, excludedRanges, false); err != nil {
				if ctx.Err() != nil || isIptablesLockError(err) {
					return E.Cause(err, "setup ipv4 external dns mangle")
				}
				if !deleteChainFully(r.iptablesPath, "mangle", "OUTPUT", naraboxDnsMarkChain) {
					r.v4MangleDirty = true
					r.writeDirtyFile()
					return E.Cause(err, "cleanup ipv4 external dns mangle before fallback")
				}
				if exemptMark == 0 {
					return E.Cause(err, "external ipv4 dns_address requires non-reserved route.default_mark or iptable_mangle to avoid routing loop")
				}
				log.StdLogger().Warn("root dns hijack: ipv4 mangle unavailable for external dns_address, falling back to fwmark guard: ", err)
				needLegacyMarkGuard = true
			} else {
				r.v4MangleActive = true
				rule.Mark = dnsMark
				rule.MarkSet = true
				rule.Mask = int(int32(dnsMark))
			}
		} else {
			if exemptMark == 0 {
				return E.New("external ipv4 dns_address requires non-reserved route.default_mark to avoid routing loop")
			}
			needLegacyMarkGuard = true
		}
	}
	if err := r.addRouteAndRule(route, rule); err != nil {
		return E.Cause(err, "add ipv4 dns route/rule")
	}
	if needLegacyMarkGuard {
		if err := r.addExternalDnsMarkGuard(unix.AF_INET, dnsPrefix, exemptMark, autoRoute, ruleIndex); err != nil {
			return E.Cause(err, "add ipv4 dns fwmark guard rule")
		}
	}

	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-o", "lo", "-j", "RETURN"},
	}
	if exemptMark != 0 {
		markExpr := fmt.Sprintf("0x%x/0x%x", exemptMark, exemptMark)
		steps = append(steps, []string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "127.0.0.0/8", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "169.254.0.0/16", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "224.0.0.0/4", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "255.255.255.255", "-j", "RETURN"},
	)
	steps = appendOwnerExcludeSteps(steps, "nat", naraboxDnsOutChain, appUID, exemptUID0, excludedRanges)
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

func (r *rootDnsHijack) setupIPv6Nat(ctx context.Context, tunLink netlink.Link, dns6 netip.Addr, mark uint32, exemptMark uint32, externalDns bool, autoRoute bool, ruleIndex int, appUID int, exemptUID0 bool, isAndroid bool, excludedRanges []ranges.Range[uint32], skipLinkLocal bool) error {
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

	needLegacyMarkGuard := false
	if externalDns {
		dnsMark := allocateExternalDnsMarkForOS(mark, isAndroid)
		if dnsMark != 0 {
			r.v6MangleTouched = true
			if err := r.setupExternalDnsMangle(ctx, r.ip6tablesPath, true, exemptMark, dnsMark, appUID, exemptUID0, excludedRanges, skipLinkLocal); err != nil {
				if ctx.Err() != nil || isIptablesLockError(err) {
					return E.Cause(err, "setup ipv6 external dns mangle")
				}
				if !deleteChainFully(r.ip6tablesPath, "mangle", "OUTPUT", naraboxDnsMarkChain) {
					r.v6MangleDirty = true
					r.writeDirtyFile()
					return E.Cause(err, "cleanup ipv6 external dns mangle before fallback")
				}
				if exemptMark == 0 {
					return E.Cause(err, "external ipv6 dns_address requires non-reserved route.default_mark or ip6table_mangle to avoid routing loop")
				}
				log.StdLogger().Warn("root dns hijack: ipv6 mangle unavailable for external dns_address, falling back to fwmark guard: ", err)
				needLegacyMarkGuard = true
			} else {
				r.v6MangleActive = true
				r.v6ExternalDnsMark = dnsMark
				rule.Mark = dnsMark
				rule.MarkSet = true
				rule.Mask = int(int32(dnsMark))
			}
		} else {
			if exemptMark == 0 {
				return E.New("external ipv6 dns_address requires non-reserved route.default_mark to avoid routing loop")
			}
			needLegacyMarkGuard = true
		}
	}
	if err := r.addRouteAndRule(route, rule); err != nil {
		return E.Cause(err, "add ipv6 dns route/rule")
	}
	if needLegacyMarkGuard {
		if err := r.addExternalDnsMarkGuard(unix.AF_INET6, dnsPrefix, exemptMark, autoRoute, ruleIndex); err != nil {
			return E.Cause(err, "add ipv6 dns fwmark guard rule")
		}
	}

	steps := [][]string{
		{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-o", "lo", "-j", "RETURN"},
	}
	if exemptMark != 0 {
		markExpr := fmt.Sprintf("0x%x/0x%x", exemptMark, exemptMark)
		steps = append(steps, []string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "::1/128", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "ff00::/8", "-j", "RETURN"},
	)
	if skipLinkLocal {
		// Leave fe80::/10 untouched in nat so filter OUTPUT narabox-dns-v6blk REJECTs it immediately.
		steps = append(steps, []string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "-d", "fe80::/10", "-j", "RETURN"})
	}
	steps = appendOwnerExcludeSteps(steps, "nat", naraboxDnsOutChain, appUID, exemptUID0, excludedRanges)
	target := net.JoinHostPort(dns6.String(), "53")
	steps = append(steps,
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "!", "-o", "lo", "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-A", naraboxDnsOutChain, "!", "-o", "lo", "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", target},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsOutChain},
		[]string{"-w", "2", "-t", "nat", "-I", "OUTPUT", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsOutChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "nat", "OUTPUT", naraboxDnsOutChain, steps)
}

func (r *rootDnsHijack) setupIPv6Block(ctx context.Context, exemptions []markExemption, appUID int, exemptUID0 bool, excludedRanges []ranges.Range[uint32], linkLocalOnly bool, tunIface string) error {
	steps := [][]string{
		{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-o", "lo", "-j", "RETURN"},
	}
	if linkLocalOnly && tunIface != "" {
		// Packets already bound to the TUN interface are handled by sing-box.
		steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-o", tunIface, "-j", "RETURN"})
	}
	for _, exemption := range exemptions {
		markExpr := fmt.Sprintf("0x%x/0x%x", exemption.value, exemption.mask)
		steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-d", "::1/128", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "-d", "ff00::/8", "-j", "RETURN"},
	)
	steps = appendOwnerExcludeSteps(steps, "filter", naraboxDnsV6BlockChain, appUID, exemptUID0, excludedRanges)
	if linkLocalOnly {
		steps = append(steps,
			[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "!", "-o", "lo", "-d", "fe80::/10", "-p", "udp", "--dport", "53", "-j", "REJECT"},
			[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "!", "-o", "lo", "-d", "fe80::/10", "-p", "tcp", "--dport", "53", "-j", "REJECT", "--reject-with", "tcp-reset"},
		)
	} else {
		steps = append(steps,
			[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "!", "-o", "lo", "-p", "udp", "--dport", "53", "-j", "REJECT"},
			[]string{"-w", "2", "-t", "filter", "-A", naraboxDnsV6BlockChain, "!", "-o", "lo", "-p", "tcp", "--dport", "53", "-j", "REJECT", "--reject-with", "tcp-reset"},
		)
	}
	steps = append(steps,
		// Scope filter OUTPUT jumps to port 53 so IPv6 data packets skip per-packet mark/owner checks.
		[]string{"-w", "2", "-t", "filter", "-I", "OUTPUT", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsV6BlockChain},
		[]string{"-w", "2", "-t", "filter", "-I", "OUTPUT", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsV6BlockChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "filter", "OUTPUT", naraboxDnsV6BlockChain, steps)
}

// setupIPv6PostGuard installs a mangle POSTROUTING guard chain (position 1, before vendor QoS
// mark-reset rules) that drops auto_redirect IPv6 port-53 packets carrying sing-tun's inputMark
// or tproxyMark if kernel rerouting failed to move them onto tunIface or lo (e.g. oif-bound
// sockets). Running in POSTROUTING is essential because Linux ip6_route_me_harder() updates
// skb_dst(skb) in mangle OUTPUT without updating nf_hook_state.out during filter OUTPUT.
func (r *rootDnsHijack) setupIPv6PostGuard(ctx context.Context, tunIface string, failedInputMark markExemption, failedTProxyMark markExemption) error {
	steps := [][]string{
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-o", "lo", "-j", "RETURN"},
	}
	if tunIface != "" {
		steps = append(steps, []string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-o", tunIface, "-j", "RETURN"})
	}
	steps = append(steps, []string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-d", "ff00::/8", "-j", "RETURN"})
	if tunIface != "" && failedInputMark.mask != 0 {
		markExpr := fmt.Sprintf("0x%x/0x%x", failedInputMark.value, failedInputMark.mask)
		steps = append(steps,
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "mark", "--mark", markExpr, "-p", "udp", "--dport", "53", "-j", "DROP"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "mark", "--mark", markExpr, "-p", "tcp", "--dport", "53", "-j", "DROP"},
		)
	}
	if failedTProxyMark.mask != 0 {
		markExpr := fmt.Sprintf("0x%x/0x%x", failedTProxyMark.value, failedTProxyMark.mask)
		steps = append(steps,
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "mark", "--mark", markExpr, "-p", "tcp", "--dport", "53", "-j", "DROP"},
		)
	}
	steps = append(steps,
		// Scope mangle POSTROUTING jumps to port 53 so IPv6 data packets incur zero overhead.
		[]string{"-w", "2", "-t", "mangle", "-I", "POSTROUTING", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsV6GuardChain},
		[]string{"-w", "2", "-t", "mangle", "-I", "POSTROUTING", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsV6GuardChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "mangle", "POSTROUTING", naraboxDnsV6GuardChain, steps)
}

// setupIPv6NatPostGuard installs a mangle POSTROUTING guard for non-auto_redirect IPv6 NAT DNS
// hijack so oif-bound sockets that fail ip6_route_me_harder cannot leak DNATed port-53 packets
// to dns6 over physical interfaces. When dnsMark != 0 (external dns6 tagged via narabox-dns-mark),
// only packets carrying dnsMark are dropped so sing-box's own queries and excluded apps are never
// blackholed. When dns6 is external but no dnsMark exists (mangle unavailable, legacy fwmark
// guard fallback), the conntrack DNAT state scopes the drop instead: sing-box's own and excluded
// apps' direct queries to that external resolver are never DNATed and must keep flowing.
func (r *rootDnsHijack) setupIPv6NatPostGuard(ctx context.Context, tunIface string, dns6 netip.Addr, dnsMark uint32, externalDns bool, exemptions []markExemption) error {
	steps := [][]string{
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-o", "lo", "-j", "RETURN"},
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-o", tunIface, "-j", "RETURN"},
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-d", "ff00::/8", "-j", "RETURN"},
	}
	for _, exemption := range exemptions {
		markExpr := fmt.Sprintf("0x%x/0x%x", exemption.value, exemption.mask)
		steps = append(steps, []string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	dns6Cidr := dns6.String() + "/128"
	switch {
	case dnsMark != 0:
		markExpr := fmt.Sprintf("0x%x/0x%x", dnsMark, dnsMark)
		steps = append(steps,
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "mark", "--mark", markExpr, "-d", dns6Cidr, "-p", "udp", "--dport", "53", "-j", "DROP"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "mark", "--mark", markExpr, "-d", dns6Cidr, "-p", "tcp", "--dport", "53", "-j", "DROP"},
		)
	case externalDns:
		steps = append(steps,
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "conntrack", "--ctstate", "DNAT", "-d", dns6Cidr, "-p", "udp", "--dport", "53", "-j", "DROP"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-m", "conntrack", "--ctstate", "DNAT", "-d", dns6Cidr, "-p", "tcp", "--dport", "53", "-j", "DROP"},
		)
	default:
		// dns6 lives inside the TUN prefix: nothing legitimately targets it from a physical interface.
		steps = append(steps,
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-d", dns6Cidr, "-p", "udp", "--dport", "53", "-j", "DROP"},
			[]string{"-w", "2", "-t", "mangle", "-A", naraboxDnsV6GuardChain, "-d", dns6Cidr, "-p", "tcp", "--dport", "53", "-j", "DROP"},
		)
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "mangle", "-I", "POSTROUTING", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsV6GuardChain},
		[]string{"-w", "2", "-t", "mangle", "-I", "POSTROUTING", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsV6GuardChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "mangle", "POSTROUTING", naraboxDnsV6GuardChain, steps)
}

// setupIPv4PostGuard installs a mangle POSTROUTING guard (position 1) for IPv4 DNS hijack. Both
// sing-tun's auto_redirect DNAT (udp/53 -> dns4) and narabox-dns-out rely on ip_route_me_harder()
// after nat OUTPUT to move the packet onto the TUN. A socket bound to a physical device
// (SO_BINDTODEVICE) keeps flowi4_oif constrained, so the TUN rule's route is suppressed
// (fib4_rule_suppress) and the plaintext query would egress wlan0/rmnet with the DNATed
// destination. Matching the conntrack DNAT state instead of the destination keeps sing-box's own
// upstream queries and excluded apps' direct queries (never DNATed) flowing, even when dns_address
// points at an external resolver and no dnsMark is available. tunIface must be non-empty: the
// "-o <tunIface> RETURN" exemption is what lets successfully rerouted DNS reach the TUN.
func (r *rootDnsHijack) setupIPv4PostGuard(ctx context.Context, tunIface string) error {
	steps := [][]string{
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsV4GuardChain, "-o", "lo", "-j", "RETURN"},
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsV4GuardChain, "-o", tunIface, "-j", "RETURN"},
		{"-w", "2", "-t", "mangle", "-A", naraboxDnsV4GuardChain, "-m", "conntrack", "--ctstate", "DNAT", "-j", "DROP"},
		// Scope mangle POSTROUTING jumps to port 53 so IPv4 data packets incur zero overhead.
		{"-w", "2", "-t", "mangle", "-I", "POSTROUTING", "1", "-p", "udp", "--dport", "53", "-j", naraboxDnsV4GuardChain},
		{"-w", "2", "-t", "mangle", "-I", "POSTROUTING", "1", "-p", "tcp", "--dport", "53", "-j", naraboxDnsV4GuardChain},
	}
	return applyChainSteps(ctx, r.iptablesPath, "mangle", "POSTROUTING", naraboxDnsV4GuardChain, steps)
}

// setupTcpMssClamp installs the optional MSS clamp for the daemon's own TCP connections.
// Some networks silently drop TCP segments above a path MTU much smaller than the access link's
// (e.g. an airport ingress that discards 1492-byte packets while answering the SYN MSS of 1452).
// Go's crypto/tls sends a ~1.6 KB ML-KEM ClientHello, so every proxied handshake would stall on
// the first full-size data segment and fail with EOF unless Linux PMTU discovery recovers (many
// Android kernels ship tcp_mtu_probing=0). The clamp only marks connections opened by processes
// with UID 0 (the root daemon itself) via a private connmark bit and clamps SYN MSS on first
// packets out of OUTPUT (owner match, before the pod's own netfilter hooks) and at PREROUTING
// (which also covers locally generated SYNs and forwarded traffic of the same conntrack flow).
// It never changes the MSS of other applications' connections.
func (r *rootDnsHijack) setupTcpMssClamp(ctx context.Context) error {
	if r.tcpMSS == 0 {
		return nil
	}
	if r.mssOutDirty || r.mssInDirty {
		log.StdLogger().Warn("root tcp mss clamp skipped: previous cleanup did not complete")
		return nil
	}
	if r.iptablesPath == "" {
		log.StdLogger().Warn("root tcp mss clamp skipped: iptables not found")
		return nil
	}
	// Re-install cleanly before setting up so a reload never leaves duplicate jumps behind.
	if err := r.cleanupTcpMssClamp(ctx); err != nil {
		return err
	}
	if err := r.installTcpMssFamily(ctx, r.iptablesPath, "ipv4"); err != nil {
		if ctx.Err() != nil {
			return err
		}
		log.StdLogger().Warn("root tcp mss clamp ipv4 failed: ", err)
		r.cleanupTcpMssClampOnFailure(ctx, r.iptablesPath, "ipv4")
	} else {
		r.mssOutActive = true
		r.mssInActive = true
	}
	if r.ip6tablesPath != "" {
		if err := r.installTcpMssFamily(ctx, r.ip6tablesPath, "ipv6"); err != nil {
			if ctx.Err() != nil {
				return err
			}
			log.StdLogger().Warn("root tcp mss clamp ipv6 failed: ", err)
			r.cleanupTcpMssClampOnFailure(ctx, r.ip6tablesPath, "ipv6")
		}
	}
	return nil
}

func (r *rootDnsHijack) installTcpMssFamily(ctx context.Context, bin, family string) error {
	mss := strconv.FormatUint(uint64(r.tcpMSS), 10)
	markExpr := fmt.Sprintf("0x%x/0x%x", naraboxMssConnmark, naraboxMssConnmark)
	outSteps := [][]string{
		{"-w", "2", "-t", "mangle", "-A", naraboxMssOutChain, "-m", "owner", "--uid-owner", "0", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "CONNMARK", "--set-xmark", markExpr},
		{"-w", "2", "-t", "mangle", "-A", naraboxMssOutChain, "-m", "owner", "--uid-owner", "0", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--set-mss", mss},
		{"-w", "2", "-t", "mangle", "-I", "OUTPUT", "1", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", naraboxMssOutChain},
	}
	inSteps := [][]string{
		{"-w", "2", "-t", "mangle", "-A", naraboxMssInChain, "-m", "connmark", "--mark", markExpr, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--set-mss", mss},
		{"-w", "2", "-t", "mangle", "-I", "PREROUTING", "1", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", naraboxMssInChain},
	}
	r.mssOutTouched = true
	if err := applyChainSteps(ctx, bin, "mangle", "OUTPUT", naraboxMssOutChain, outSteps); err != nil {
		return E.Cause(err, family, " mss out chain")
	}
	r.mssInTouched = true
	if err := applyChainSteps(ctx, bin, "mangle", "PREROUTING", naraboxMssInChain, inSteps); err != nil {
		if ctx.Err() != nil || isIptablesLockError(err) {
			return E.Cause(err, family, " mss in chain")
		}
		if deleteChainFully(bin, "mangle", "OUTPUT", naraboxMssOutChain) {
			r.mssOutTouched = false
			r.mssOutActive = false
		}
		return E.Cause(err, family, " mss in chain")
	}
	return nil
}

func (r *rootDnsHijack) cleanupTcpMssClamp(ctx context.Context) error {
	if r.iptablesPath != "" {
		if !deleteChainFullyContext(ctx, r.iptablesPath, "mangle", "OUTPUT", naraboxMssOutChain) ||
			!deleteChainFullyContext(ctx, r.iptablesPath, "mangle", "PREROUTING", naraboxMssInChain) {
			return E.New("cleanup ipv4 tcp mss clamp")
		}
	}
	if r.ip6tablesPath != "" {
		if !deleteChainFullyContext(ctx, r.ip6tablesPath, "mangle", "OUTPUT", naraboxMssOutChain) ||
			!deleteChainFullyContext(ctx, r.ip6tablesPath, "mangle", "PREROUTING", naraboxMssInChain) {
			return E.New("cleanup ipv6 tcp mss clamp")
		}
	}
	return nil
}

func (r *rootDnsHijack) cleanupTcpMssClampOnFailure(ctx context.Context, bin, family string) {
	ok := deleteChainFullyContext(ctx, bin, "mangle", "OUTPUT", naraboxMssOutChain) &&
		deleteChainFullyContext(ctx, bin, "mangle", "PREROUTING", naraboxMssInChain)
	if ok {
		r.mssOutTouched = false
		r.mssInTouched = false
		r.mssOutDirty = false
		r.mssInDirty = false
	} else {
		r.mssOutTouched = true
		r.mssInTouched = true
		r.mssOutDirty = true
		r.mssInDirty = true
		r.initialCleanDone = false
		r.writeDirtyFile()
	}
	if family == "ipv4" {
		r.mssOutActive = false
		r.mssInActive = false
	}
}

// setupIPv6DataBlock installs an optional filter OUTPUT chain rejecting IPv6 outbound traffic
// when IPv6 TUN is disabled (preventing cached AAAA / literal IPv6 / QUIC-over-IPv6 leaks while
// preserving loopback, multicast, link-local DHCPv6, ICMPv6 NDP/MLD types, sing-box marks,
// and excluded app UIDs). Port 53 is only returned when narabox-dns-v6blk or IPv6 NAT hijack
// is active so IPv6 DNS cannot silently leak when allowPort53 is false.
func (r *rootDnsHijack) setupIPv6DataBlock(ctx context.Context, exemptions []markExemption, appUID int, exemptUID0 bool, excludedRanges []ranges.Range[uint32], allowPort53 bool) error {
	steps := [][]string{
		{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-o", "lo", "-j", "RETURN"},
	}
	for _, exemption := range exemptions {
		markExpr := fmt.Sprintf("0x%x/0x%x", exemption.value, exemption.mask)
		steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-d", "::1/128", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-d", "ff00::/8", "-j", "RETURN"},
		// Keep ICMPv6 NDP (RS/RA/NS/NA/Redirect: 133-137) and MLD (130-132, 143) alive for both
		// link-local and on-link global unicast addresses (e.g. unicast NA replies to router NS);
		// otherwise rejecting NA triggers continuous router retries and local ICMPv6 error loops.
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "130", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "131", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "132", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "133", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "134", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "135", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "136", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "137", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "icmpv6", "--icmpv6-type", "143", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-d", "fe80::/10", "-p", "icmpv6", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-d", "fe80::/10", "-p", "udp", "--sport", "546", "--dport", "547", "-j", "RETURN"},
	)
	steps = appendOwnerExcludeSteps(steps, "filter", naraboxV6DataBlockChain, appUID, exemptUID0, excludedRanges)
	if allowPort53 {
		// Let port 53 pass through to narabox-dns-v6blk / IPv6 NAT hijack only when active.
		steps = append(steps,
			[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "udp", "--dport", "53", "-j", "RETURN"},
			[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "-p", "tcp", "--dport", "53", "-j", "RETURN"},
		)
	}
	steps = append(steps,
		// Drop remaining non-NDP ICMPv6 silently (RFC 4443: never REJECT ICMPv6 with another ICMPv6 error).
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "!", "-o", "lo", "-p", "icmpv6", "-j", "DROP"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "!", "-o", "lo", "-p", "tcp", "-j", "REJECT", "--reject-with", "tcp-reset"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockChain, "!", "-o", "lo", "-j", "REJECT", "--reject-with", "icmp6-no-route"},
		[]string{"-w", "2", "-t", "filter", "-I", "OUTPUT", "1", "-j", naraboxV6DataBlockChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "filter", "OUTPUT", naraboxV6DataBlockChain, steps)
}

// setupIPv6DataBlockForward installs a companion filter FORWARD chain (without xt_owner, which
// is unsupported in FORWARD) so hotspot/USB-tethered clients cannot leak IPv6 when IPv6 TUN is off.
func (r *rootDnsHijack) setupIPv6DataBlockForward(ctx context.Context, exemptions []markExemption) error {
	steps := [][]string{
		{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-o", "lo", "-j", "RETURN"},
	}
	for _, exemption := range exemptions {
		markExpr := fmt.Sprintf("0x%x/0x%x", exemption.value, exemption.mask)
		steps = append(steps, []string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-m", "mark", "--mark", markExpr, "-j", "RETURN"})
	}
	steps = append(steps,
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-d", "::1/128", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-d", "ff00::/8", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "130", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "131", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "132", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "133", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "134", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "135", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "136", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "137", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-p", "icmpv6", "--icmpv6-type", "143", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-d", "fe80::/10", "-p", "icmpv6", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "-d", "fe80::/10", "-p", "udp", "--sport", "546", "--dport", "547", "-j", "RETURN"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "!", "-o", "lo", "-p", "icmpv6", "-j", "DROP"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "!", "-o", "lo", "-p", "tcp", "-j", "REJECT", "--reject-with", "tcp-reset"},
		[]string{"-w", "2", "-t", "filter", "-A", naraboxV6DataBlockFwdChain, "!", "-o", "lo", "-j", "REJECT", "--reject-with", "icmp6-no-route"},
		[]string{"-w", "2", "-t", "filter", "-I", "FORWARD", "1", "-j", naraboxV6DataBlockFwdChain},
	)
	return applyChainSteps(ctx, r.ip6tablesPath, "filter", "FORWARD", naraboxV6DataBlockFwdChain, steps)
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

func execIptablesRestoreContext(parent context.Context, timeout time.Duration, restoreBin, payload string, extraArgs ...string) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, restoreBin, extraArgs...)
	cmd.Stdin = strings.NewReader(payload)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return E.Cause(ctxErr, restoreBin, " command timed out or canceled: ", strings.TrimSpace(string(out)))
		}
		return E.Cause(err, restoreBin, " ", strings.Join(extraArgs, " "), ": ", strings.TrimSpace(string(out)))
	}
	return nil
}

func runIptablesRestoreContext(parent context.Context, timeout time.Duration, restoreBin, payload string) error {
	err := execIptablesRestoreContext(parent, timeout, restoreBin, payload, "--noflush", "-w", "2")
	if err == nil || parent.Err() != nil || !isIptablesWaitArgUnsupportedError(err) {
		return err
	}
	// Android 6-8 shipped iptables-restore 1.4.20-1.6.1 which reject "-w 2" ("Can't open 2" / "unknown option").
	err = execIptablesRestoreContext(parent, timeout, restoreBin, payload, "--noflush", "-w")
	if err == nil || parent.Err() != nil || !isIptablesWaitArgUnsupportedError(err) {
		return err
	}
	return execIptablesRestoreContext(parent, timeout, restoreBin, payload, "--noflush")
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

func isIptablesWaitArgUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "bad argument") ||
		strings.Contains(msg, "unknown option") ||
		strings.Contains(msg, "unrecognized option") ||
		strings.Contains(msg, "invalid option") ||
		strings.Contains(msg, "can't open 2")
}

func isIptablesMissingChainError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no chain/target/match by that name") ||
		strings.Contains(msg, "does not exist")
}

func buildIptablesDeleteChainScript(table, hook, chain string) string {
	var sb strings.Builder
	sb.WriteByte('*')
	sb.WriteString(table)
	sb.WriteByte('\n')
	switch chain {
	case naraboxV6DataBlockChain, naraboxV6DataBlockFwdChain:
		sb.WriteString("-D ")
		sb.WriteString(hook)
		sb.WriteString(" -j ")
		sb.WriteString(chain)
		sb.WriteByte('\n')
	case naraboxMssOutChain, naraboxMssInChain:
		sb.WriteString("-D ")
		sb.WriteString(hook)
		sb.WriteString(" -p tcp --tcp-flags SYN,RST SYN -j ")
		sb.WriteString(chain)
		sb.WriteByte('\n')
	default:
		sb.WriteString("-D ")
		sb.WriteString(hook)
		sb.WriteString(" -p udp --dport 53 -j ")
		sb.WriteString(chain)
		sb.WriteByte('\n')
		sb.WriteString("-D ")
		sb.WriteString(hook)
		sb.WriteString(" -p tcp --dport 53 -j ")
		sb.WriteString(chain)
		sb.WriteByte('\n')
	}
	sb.WriteString("-F ")
	sb.WriteString(chain)
	sb.WriteByte('\n')
	sb.WriteString("-X ")
	sb.WriteString(chain)
	sb.WriteString("\nCOMMIT\n")
	return sb.String()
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
	// Fast-path for active chains installed by narabox-root: tear down the standard udp/53 +
	// tcp/53 jumps, flush, and delete in one atomic iptables-restore --noflush transaction
	// (2 forks instead of 8 per active chain on reload/shutdown). If duplicate/legacy jumps or
	// ROM quirks cause restore to fail, iptables-restore rolls back atomically and we fall
	// through to the bounded sequential deletion loop below.
	if restoreBin := resolveRestoreBinary(bin); restoreBin != "" {
		payload := buildIptablesDeleteChainScript(table, hook, chain)
		if err := runIptablesRestoreContext(ctx, iptablesCommandTimeout, restoreBin, payload); err == nil {
			return ctx.Err() == nil
		} else if ctx.Err() != nil || isIptablesLockError(err) {
			return false
		}
	}
	cleanOK := true
	// Delete current port-53 scoped jumps and legacy unscoped jumps (upgrade/crash leftovers).
	jumpSpecs := [][]string{
		{"-w", "2", "-t", table, "-D", hook, "-p", "udp", "--dport", "53", "-j", chain},
		{"-w", "2", "-t", table, "-D", hook, "-p", "tcp", "--dport", "53", "-j", chain},
		{"-w", "2", "-t", table, "-D", hook, "-j", chain},
	}
	if chain == naraboxMssOutChain || chain == naraboxMssInChain {
		// MSS clamp hooks are scoped to SYN packets with --tcp-flags; the unscoped specs above
		// cannot match them, so include the exact hook spec or the chain stays referenced and
		// -X fails (leaking narabox-mss-* hooks and writing the dirty marker on every stop/crash).
		jumpSpecs = append(jumpSpecs, []string{"-w", "2", "-t", table, "-D", hook, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", chain})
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

func (r *rootDnsHijack) cleanupIPv6PostGuardOnSetupFailure() {
	if r.ip6tablesPath == "" {
		r.ip6tablesPath = resolveBinary("/system/bin/ip6tables", "ip6tables")
	}
	if deleteChainFully(r.ip6tablesPath, "mangle", "POSTROUTING", naraboxDnsV6GuardChain) {
		r.v6PostGuardTouched = false
		r.v6PostGuardDirty = false
	} else {
		r.v6PostGuardTouched = true
		r.v6PostGuardDirty = true
		r.initialCleanDone = false
		r.writeDirtyFile()
	}
	r.v6PostGuardActive = false
}

func (r *rootDnsHijack) cleanupIPv4PostGuardOnSetupFailure() {
	if r.iptablesPath == "" {
		r.iptablesPath = resolveBinary("/system/bin/iptables", "iptables")
	}
	if deleteChainFully(r.iptablesPath, "mangle", "POSTROUTING", naraboxDnsV4GuardChain) {
		r.v4PostGuardTouched = false
		r.v4PostGuardDirty = false
	} else {
		r.v4PostGuardTouched = true
		r.v4PostGuardDirty = true
		r.initialCleanDone = false
		r.writeDirtyFile()
	}
	r.v4PostGuardActive = false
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
	if r.v6MangleActive || r.v6MangleTouched || r.v6MangleDirty {
		if deleteChainFully(r.ip6tablesPath, "mangle", "OUTPUT", naraboxDnsMarkChain) {
			r.v6MangleTouched = false
			r.v6MangleDirty = false
		} else {
			r.v6MangleTouched = true
			r.v6MangleDirty = true
			r.initialCleanDone = false
		}
		r.v6MangleActive = false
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
		if len(r.addedRules) > 0 {
			r.saveRulesFile()
		}
	}
	if r.v6NatDirty || r.v6MangleDirty {
		r.writeDirtyFile()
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
	// First cleanup (or recovery after a timed-out/locked cleanup) sweeps all chains to clear any
	// crash leftovers from a prior daemon. Subsequent reloads/exits only tear down chains that
	// this instance activated or attempted to install, saving iptables forks in dual-stack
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
	if fullSweep || r.v4MangleActive || r.v4MangleTouched || r.v4MangleDirty {
		if deleteChainFullyContext(ctx, r.iptablesPath, "mangle", "OUTPUT", naraboxDnsMarkChain) {
			r.v4MangleDirty = false
		} else {
			r.v4MangleDirty = true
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
	if fullSweep || r.v6MangleActive || r.v6MangleTouched || r.v6MangleDirty {
		if deleteChainFullyContext(ctx, r.ip6tablesPath, "mangle", "OUTPUT", naraboxDnsMarkChain) {
			r.v6MangleDirty = false
		} else {
			r.v6MangleDirty = true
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
	if fullSweep || r.v6PostGuardActive || r.v6PostGuardTouched || r.v6PostGuardDirty {
		if deleteChainFullyContext(ctx, r.ip6tablesPath, "mangle", "POSTROUTING", naraboxDnsV6GuardChain) {
			r.v6PostGuardDirty = false
		} else {
			r.v6PostGuardDirty = true
			cleanOK = false
		}
	}
	if fullSweep || r.v4PostGuardActive || r.v4PostGuardTouched || r.v4PostGuardDirty {
		if deleteChainFullyContext(ctx, r.iptablesPath, "mangle", "POSTROUTING", naraboxDnsV4GuardChain) {
			r.v4PostGuardDirty = false
		} else {
			r.v4PostGuardDirty = true
			cleanOK = false
		}
	}
	if fullSweep || r.v6DataBlockActive || r.v6DataBlockTouched || r.v6DataBlockDirty {
		if deleteChainFullyContext(ctx, r.ip6tablesPath, "filter", "OUTPUT", naraboxV6DataBlockChain) {
			r.v6DataBlockDirty = false
		} else {
			r.v6DataBlockDirty = true
			cleanOK = false
		}
	}
	if fullSweep || r.v6DataBlockFwdActive || r.v6DataBlockFwdTouched || r.v6DataBlockFwdDirty {
		if deleteChainFullyContext(ctx, r.ip6tablesPath, "filter", "FORWARD", naraboxV6DataBlockFwdChain) {
			r.v6DataBlockFwdDirty = false
		} else {
			r.v6DataBlockFwdDirty = true
			cleanOK = false
		}
	}
	mssSweep := r.tcpMSS > 0 && fullSweep
	if mssSweep || r.mssOutActive || r.mssOutTouched || r.mssOutDirty {
		if deleteChainFullyContext(ctx, r.iptablesPath, "mangle", "OUTPUT", naraboxMssOutChain) {
			r.mssOutDirty = false
		} else {
			r.mssOutDirty = true
			cleanOK = false
		}
	}
	if mssSweep || r.mssInActive || r.mssInTouched || r.mssInDirty {
		if deleteChainFullyContext(ctx, r.iptablesPath, "mangle", "PREROUTING", naraboxMssInChain) {
			r.mssInDirty = false
		} else {
			r.mssInDirty = true
			cleanOK = false
		}
	}
	if mssSweep || r.mssOutActive || r.mssOutTouched || r.mssOutDirty || r.mssInActive || r.mssInTouched || r.mssInDirty {
		if r.ip6tablesPath != "" {
			if !deleteChainFullyContext(ctx, r.ip6tablesPath, "mangle", "OUTPUT", naraboxMssOutChain) ||
				!deleteChainFullyContext(ctx, r.ip6tablesPath, "mangle", "PREROUTING", naraboxMssInChain) {
				r.mssOutDirty = true
				r.mssInDirty = true
				cleanOK = false
			}
		}
	}

	// On initial cleanup (or retry of previously failed persisted rules), remove any stale kernel
	// rules persisted by a previously crashed daemon before removing root-tun-dns.rules so old
	// policy rules never leak permanently.
	if (fullSweep || len(r.uncleanedPersistedRules) > 0 || r.persistedRulesUnreadable) && !r.cleanupPersistedRulesFile() {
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
		r.v4MangleTouched = false
		r.v4PostGuardTouched = false
		r.v6NatTouched = false
		r.v6MangleTouched = false
		r.v6BlockTouched = false
		r.v6PostGuardTouched = false
		r.v6DataBlockTouched = false
		r.v6DataBlockFwdTouched = false
		r.mssOutTouched = false
		r.mssInTouched = false
		r.uncleanedPersistedRules = nil
		r.persistedRulesUnreadable = false
	} else {
		// Ensure any live unremoved rules added during a failed setup (before saveRulesFile
		// ran at the end of setup) are persisted for Android's residual cleanup script.
		if len(r.addedRules) > 0 || len(r.uncleanedPersistedRules) > 0 {
			r.saveRulesFile()
		}
		r.writeDirtyFile()
	}
	r.tableIndex = 0
	r.rulePrio = 0
	r.dns4 = netip.Addr{}
	r.dns6 = netip.Addr{}
	r.v4Active = false
	r.v4MangleActive = false
	r.v4PostGuardActive = false
	r.v6NatActive = false
	r.v6MangleActive = false
	r.v6BlockActive = false
	r.v6PostGuardActive = false
	r.v6DataBlockActive = false
	r.v6DataBlockFwdActive = false
	r.mssOutActive = false
	r.mssInActive = false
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
	if r.rulesFile == "" || r.persistedRulesUnreadable {
		return
	}
	seen := make(map[string]struct{}, len(r.uncleanedPersistedRules)+len(r.addedRules))
	var sb strings.Builder
	writeLine := func(line string) {
		line = strings.TrimSpace(line)
		if line == "" {
			return
		}
		if _, dup := seen[line]; dup {
			return
		}
		seen[line] = struct{}{}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	for _, line := range r.uncleanedPersistedRules {
		writeLine(line)
	}
	for _, rule := range r.addedRules {
		if rule.Type == unix.FR_ACT_NOP && rule.Priority > 0 {
			family := "inet_nop"
			if rule.Family == unix.AF_INET6 {
				family = "inet6_nop"
			}
			writeLine(fmt.Sprintf("%s %d", family, rule.Priority))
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
			writeLine(fmt.Sprintf("%s %d %d 0x%x %s", family, rule.Priority, rule.Goto, rule.Mark, rule.Dst.String()))
			continue
		}
		if rule.MarkSet && rule.Mark != 0 {
			family := "inet_mark"
			if rule.Family == unix.AF_INET6 {
				family = "inet6_mark"
			}
			writeLine(fmt.Sprintf("%s %d %d 0x%x %s", family, rule.Priority, rule.Table, rule.Mark, rule.Dst.String()))
			continue
		}
		family := "inet"
		if rule.Family == unix.AF_INET6 {
			family = "inet6"
		}
		writeLine(fmt.Sprintf("%s %d %d %s", family, rule.Priority, rule.Table, rule.Dst.String()))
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
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW|unix.O_NONBLOCK, perm)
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
	f, err := os.OpenFile(r.rulesFile, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			r.uncleanedPersistedRules = nil
			r.persistedRulesUnreadable = false
			return true
		}
		r.persistedRulesUnreadable = true
		return false
	}
	defer f.Close()
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		if statErr != nil {
			log.StdLogger().Warn("root dns hijack: stat rules file failed: ", statErr)
		} else {
			log.StdLogger().Warn("root dns hijack: rules file is not a regular file")
		}
		r.persistedRulesUnreadable = true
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
	var remainingLines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		rawLine := strings.TrimSpace(scanner.Text())
		fields := strings.Fields(rawLine)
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
				remainingLines = append(remainingLines, rawLine)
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
				remainingLines = append(remainingLines, rawLine)
			}
		case 5:
			switch fields[0] {
			case "inet_goto", "inet6_goto":
				family := unix.AF_INET
				if fields[0] == "inet6_goto" {
					family = unix.AF_INET6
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
					remainingLines = append(remainingLines, rawLine)
				}
			case "inet_mark", "inet6_mark":
				family := unix.AF_INET
				if fields[0] == "inet6_mark" {
					family = unix.AF_INET6
				}
				prio, err1 := strconv.Atoi(fields[1])
				table, err2 := strconv.Atoi(fields[2])
				markVal, err3 := strconv.ParseUint(fields[3], 0, 32)
				dst, err4 := netip.ParsePrefix(fields[4])
				if err1 != nil || err2 != nil || err3 != nil || err4 != nil || prio <= 0 || table <= 0 || markVal == 0 {
					continue
				}
				rule := netlink.NewRule()
				rule.Family = family
				rule.Priority = prio
				rule.Table = table
				rule.Mark = uint32(markVal)
				rule.MarkSet = true
				rule.Mask = int(int32(uint32(markVal)))
				rule.Dst = dst
				if !deleteRuleLoop(rule) {
					cleanOK = false
					remainingLines = append(remainingLines, rawLine)
				}
			}
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		log.StdLogger().Warn("root dns hijack: read rules file failed: ", scanErr)
		r.persistedRulesUnreadable = true
		return false
	}
	r.persistedRulesUnreadable = false
	r.uncleanedPersistedRules = remainingLines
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

func execIptablesContext(parent context.Context, timeout time.Duration, bin string, args ...string) error {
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

// runIptablesContext bounds external iptables execution with a deadline so a hung
// binary (e.g. stuck xtables lock or wrapper script) cannot block reloadMu or cleanup forever.
// Automatically falls back from "-w 2" to "-w" / no wait flag for Android 6-7 iptables 1.4.20.
func runIptablesContext(parent context.Context, timeout time.Duration, bin string, args ...string) error {
	err := execIptablesContext(parent, timeout, bin, args...)
	if err == nil || parent.Err() != nil || len(args) < 2 || args[0] != "-w" || args[1] != "2" || !isIptablesWaitArgUnsupportedError(err) {
		return err
	}
	retryWait := make([]string, 0, len(args)-1)
	retryWait = append(retryWait, "-w")
	retryWait = append(retryWait, args[2:]...)
	err = execIptablesContext(parent, timeout, bin, retryWait...)
	if err == nil || parent.Err() != nil || !isIptablesWaitArgUnsupportedError(err) {
		return err
	}
	return execIptablesContext(parent, timeout, bin, args[2:]...)
}

// extractAndroidNetIDsFromRules discovers active Android network IDs (>= 100) from netd's
// ip rules (e.g. fwmark 0x10064/0x1ffff or 0x0064/0xffff) without spawning dumpsys.
func extractAndroidNetIDsFromRules(rules []netlink.Rule) []uint32 {
	return extractAndroidNetIDsFromRuleSets(rules)
}

func extractAndroidNetIDsFromRuleSets(ruleSets ...[]netlink.Rule) []uint32 {
	seen := make(map[uint32]struct{}, 16)
	out := make([]uint32, 0, 16)
	for _, rules := range ruleSets {
		for _, rule := range rules {
			// Note: github.com/sagernet/netlink's RuleListFiltered populates rule.Mark
			// (FRA_FWMARK) and rule.Mask (FRA_FWMASK, defaulting to -1 in NewRule()) without
			// setting rule.MarkSet = true (MarkSet is only an input flag for RuleAdd/RuleDel).
			// Rules without FRA_FWMARK have Mark == 0 (skipped by netID < 100 below); rules with
			// an explicit mask that does not cover the low 16 netId bits are rejected here.
			if rule.Mark == 0 || (rule.Mask != -1 && uint32(rule.Mask)&0xffff != 0xffff) {
				continue
			}
			netID := rule.Mark & 0xffff
			// Android assigns physical/VPN networks netIDs starting at 100 (99 is local_network).
			if netID < 100 || netID >= 0xffff {
				continue
			}
			if _, exists := seen[netID]; exists {
				continue
			}
			seen[netID] = struct{}{}
			out = append(out, netID)
			if len(out) >= 16 {
				return out
			}
		}
	}
	return out
}

var (
	netlinkRuleList              = netlink.RuleList
	ndcFlushDefaultIfUnsupported atomic.Bool
	ndcResolverUnsupported       atomic.Bool
)

func isNdcCommandNotRecognized(out []byte) bool {
	trimmed := strings.TrimSpace(string(out))
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, "command not recognized") || strings.HasPrefix(lower, "500 ")
}

func runNdcCommand(ctx context.Context, ndc string, args ...string) []byte {
	cmd := exec.CommandContext(ctx, ndc, args...)
	cmd.WaitDelay = time.Second
	out, _ := cmd.CombinedOutput()
	return out
}

func selectPrimaryV6BlockTun(tuns []*rootTunInfo) *rootTunInfo {
	for _, info := range tuns {
		if info.autoRedirect {
			return info
		}
	}
	for _, info := range tuns {
		if info.dnsHijack {
			return info
		}
	}
	return tuns[0]
}

func flushAndroidDnsCache() {
	if ndcResolverUnsupported.Load() {
		return
	}
	ndc := resolveBinary("/system/bin/ndc", "ndc")
	if ndc == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Android 6-9 supports flushdefaultif; Android 10-12 may still support flushnet <netId>;
	// Android 13+ removed ndc resolver commands entirely (returns "500 0 Command not recognized"
	// with exit status 0). Detect and cache unsupported commands to avoid redundant forks.
	defaultIfUnsupported := ndcFlushDefaultIfUnsupported.Load()
	if !defaultIfUnsupported {
		out := runNdcCommand(ctx, ndc, "resolver", "flushdefaultif")
		if isNdcCommandNotRecognized(out) {
			defaultIfUnsupported = true
			ndcFlushDefaultIfUnsupported.Store(true)
		}
	}
	rules4, _ := netlinkRuleList(unix.AF_INET)
	rules6, _ := netlinkRuleList(unix.AF_INET6)
	netIDs := extractAndroidNetIDsFromRuleSets(rules4, rules6)
	for _, netID := range netIDs {
		if ctx.Err() != nil {
			break
		}
		out := runNdcCommand(ctx, ndc, "resolver", "flushnet", strconv.FormatUint(uint64(netID), 10))
		if defaultIfUnsupported && isNdcCommandNotRecognized(out) {
			ndcResolverUnsupported.Store(true)
			break
		}
	}
}
