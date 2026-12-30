//go:build linux

package naraboxroot

import (
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/sagernet/netlink"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/common/ranges"
)

const (
	androidUserRange        = 100000
	androidUIDEnd    uint32 = 0xFFFFFFFF - 1
)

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

type rootTunInfo struct {
	tag                    string
	ifaceName              string
	netNs                  string
	autoRedirect           bool
	dnsHijack              bool
	autoRedirectInputMark  uint32
	autoRedirectOutputMark uint32
	autoRedirectResetMark  uint32
	mark                   uint32
	tunAddr4               netip.Addr
	tunAddr6               netip.Addr
	excludedUIDRanges      []ranges.Range[uint32]
	unsupportedFilters     bool
	reservedDefaultMark    bool
}

type rootDnsConfig struct {
	tag                    string
	ifaceName              string
	autoRoute              bool
	autoRedirect           bool
	autoRedirectInputMark  uint32
	autoRedirectOutputMark uint32
	autoRedirectResetMark  uint32
	tableIndex             int
	ruleIndex              int
	mark                   uint32
	tunAddr4               netip.Addr
	tunAddr6               netip.Addr
	tunPrefix4             netip.Prefix
	tunPrefix6             netip.Prefix
	dns4                   netip.Addr
	dns6                   netip.Addr
	excludedUIDRanges      []ranges.Range[uint32]
	hijackTunCount         int
	unsupportedFilters     bool
	reservedDefaultMark    bool
	hasExplicitDnsAddress  bool
	hasRouteRules          bool
	hasUdp53Hijack         bool
	hasTcp53Hijack         bool
}

type rawTunConfig struct {
	Inbounds []rawTunInbound `json:"inbounds"`
	Route    struct {
		DefaultMark json.RawMessage   `json:"default_mark"`
		Rules       []json.RawMessage `json:"rules"`
	} `json:"route"`
}

type rawTunInbound struct {
	Type                   string                     `json:"type"`
	Tag                    string                     `json:"tag"`
	InterfaceName          string                     `json:"interface_name"`
	NetNs                  string                     `json:"netns"`
	AutoRoute              bool                       `json:"auto_route"`
	AutoRedirect           bool                       `json:"auto_redirect"`
	AutoRedirectInputMark  json.RawMessage            `json:"auto_redirect_input_mark"`
	AutoRedirectOutputMark json.RawMessage            `json:"auto_redirect_output_mark"`
	AutoRedirectResetMark  json.RawMessage            `json:"auto_redirect_reset_mark"`
	DNSMode                string                     `json:"dns_mode"`
	Address                badoption.Listable[string] `json:"address"`
	Inet4Address           badoption.Listable[string] `json:"inet4_address"`
	Inet6Address           badoption.Listable[string] `json:"inet6_address"`
	DNSAddress             badoption.Listable[string] `json:"dns_address"`
	IncludeUID             badoption.Listable[uint32] `json:"include_uid"`
	IncludeUIDRange        badoption.Listable[string] `json:"include_uid_range"`
	ExcludeUID             badoption.Listable[uint32] `json:"exclude_uid"`
	ExcludeUIDRange        badoption.Listable[string] `json:"exclude_uid_range"`
	IncludeAndroidUser     badoption.Listable[int]    `json:"include_android_user"`
	IncludePackage         badoption.Listable[string] `json:"include_package"`
	ExcludePackage         badoption.Listable[string] `json:"exclude_package"`
	IncludeMACAddress      badoption.Listable[string] `json:"include_mac_address"`
	ExcludeMACAddress      badoption.Listable[string] `json:"exclude_mac_address"`
	IncludeInterface       badoption.Listable[string] `json:"include_interface"`
	ExcludeInterface       badoption.Listable[string] `json:"exclude_interface"`
	IPRoute2TableIndex     int                        `json:"iproute2_table_index"`
	IPRoute2RuleIndex      int                        `json:"iproute2_rule_index"`
}

func parseTunAddresses(inb rawTunInbound) (inet4Prefixes, inet6Prefixes []netip.Prefix) {
	allAddresses := make([]string, 0, len(inb.Address)+len(inb.Inet4Address)+len(inb.Inet6Address))
	allAddresses = append(allAddresses, inb.Address...)
	allAddresses = append(allAddresses, inb.Inet4Address...)
	allAddresses = append(allAddresses, inb.Inet6Address...)
	for _, s := range allAddresses {
		prefix, err := netip.ParsePrefix(s)
		if err != nil {
			continue
		}
		addr := prefix.Addr()
		if addr.Is4In6() {
			prefix = netip.PrefixFrom(addr.Unmap(), max(prefix.Bits()-96, 0))
			addr = prefix.Addr()
		}
		if addr.Is4() {
			inet4Prefixes = append(inet4Prefixes, prefix)
		} else if addr.Is6() {
			inet6Prefixes = append(inet6Prefixes, prefix)
		}
	}
	return inet4Prefixes, inet6Prefixes
}

// parseTunInboundsForOS extracts basic TUN metadata for every tun inbound regardless of
// dns_mode, used for fail-closed TUN IFF_UP verification and optional non-DNS IPv6 blocking.
func parseTunInboundsForOS(configBytes []byte, isAndroid bool) ([]*rootTunInfo, error) {
	var raw rawTunConfig
	if err := json.Unmarshal(configBytes, &raw); err != nil {
		return nil, err
	}
	defaultInputMark, defaultOutputMark, defaultResetMark := defaultAutoRedirectMarksForOS(isAndroid)
	defaultMark := parseOptionalMark(raw.Route.DefaultMark, 0)
	var out []*rootTunInfo
	for _, inb := range raw.Inbounds {
		if inb.Type != "tun" {
			continue
		}
		inet4Prefixes, inet6Prefixes := parseTunAddresses(inb)
		includeUID, err := parseUIDListAndRanges(inb.IncludeUID, inb.IncludeUIDRange)
		if err != nil {
			return nil, E.Cause(err, "parse include_uid")
		}
		excludeUID, err := parseUIDListAndRanges(inb.ExcludeUID, inb.ExcludeUIDRange)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_uid")
		}
		if len(inb.IncludeAndroidUser) > 0 {
			excludeUID = append(excludeUID, expandIncludeAndroidUserExcludes(inb.IncludeAndroidUser)...)
		}
		uidTunOpts := tun.Options{
			IncludeUID: includeUID,
			ExcludeUID: excludeUID,
		}
		dnsMode := inb.DNSMode
		if dnsMode == "" {
			if inb.AutoRoute || inb.AutoRedirect {
				dnsMode = "hijack"
			} else {
				dnsMode = "disabled"
			}
		}
		out = append(out, &rootTunInfo{
			tag:                    inb.Tag,
			ifaceName:              inb.InterfaceName,
			netNs:                  strings.TrimSpace(inb.NetNs),
			autoRedirect:           inb.AutoRedirect,
			dnsHijack:              dnsMode == "hijack",
			autoRedirectInputMark:  parseAutoRedirectMarkForOS(inb.AutoRedirectInputMark, defaultInputMark, isAndroid),
			autoRedirectOutputMark: parseAutoRedirectMarkForOS(inb.AutoRedirectOutputMark, defaultOutputMark, isAndroid),
			autoRedirectResetMark:  parseAutoRedirectMarkForOS(inb.AutoRedirectResetMark, defaultResetMark, isAndroid),
			mark:                   defaultMark,
			tunAddr4:               firstPrefixAddr(inet4Prefixes),
			tunAddr6:               firstPrefixAddr(inet6Prefixes),
			excludedUIDRanges:      uidTunOpts.ExcludedRanges(),
			unsupportedFilters: len(inb.IncludePackage) > 0 || len(inb.ExcludePackage) > 0 ||
				len(inb.IncludeMACAddress) > 0 || len(inb.ExcludeMACAddress) > 0 ||
				len(inb.IncludeInterface) > 0 || len(inb.ExcludeInterface) > 0,
			reservedDefaultMark: isAndroid && !inb.AutoRedirect && defaultMark&androidReservedMarkMask != 0,
		})
	}
	return out, nil
}

// verifyTunInterfaceUp confirms that every root-namespace TUN inbound defined in the config
// exists in netlink and is UP (IFF_UP) before command.sock is published or reload completes.
func verifyTunInterfaceUp(configBytes []byte) error {
	inbounds, err := parseTunInboundsForOS(configBytes, runtime.GOOS == "android")
	if err != nil {
		return E.Cause(err, "parse tun config for readiness check")
	}
	for _, tunInfo := range inbounds {
		// TUN interfaces created inside another network namespace are not visible in root netns.
		if tunInfo.netNs != "" {
			continue
		}
		link, err := findTunLink(tunInfo.ifaceName, tunInfo.tunAddr4, tunInfo.tunAddr6)
		if err != nil {
			return E.Cause(err, "verify tun interface up")
		}
		if link == nil || link.Attrs() == nil || link.Attrs().Flags&net.FlagUp == 0 {
			ifaceLabel := tunInfo.ifaceName
			if link != nil && link.Attrs() != nil && link.Attrs().Name != "" {
				ifaceLabel = link.Attrs().Name
			}
			return E.New("tun interface ", ifaceLabel, " is not UP")
		}
	}
	return nil
}

func parseRootDnsConfig(configBytes []byte) (*rootDnsConfig, error) {
	return parseRootDnsConfigForOS(configBytes, runtime.GOOS == "android")
}

func parseRootDnsConfigForOS(configBytes []byte, isAndroid bool) (*rootDnsConfig, error) {
	var raw rawTunConfig
	if err := json.Unmarshal(configBytes, &raw); err != nil {
		return nil, err
	}
	defaultInputMark, defaultOutputMark, defaultResetMark := defaultAutoRedirectMarksForOS(isAndroid)
	var result *rootDnsConfig
	hijackTunCount := 0
	for _, inb := range raw.Inbounds {
		if inb.Type != "tun" {
			continue
		}
		if strings.TrimSpace(inb.NetNs) != "" {
			continue
		}
		autoRoute := inb.AutoRoute || inb.AutoRedirect
		tunOpts := tun.Options{DNSMode: inb.DNSMode, AutoRoute: autoRoute}
		dnsMode := tunOpts.DNSModeOrDefault()
		if dnsMode != tun.DNSModeHijack {
			continue
		}
		hijackTunCount++
		if result != nil {
			continue
		}
		inet4Prefixes, inet6Prefixes := parseTunAddresses(inb)
		var dns4, dns6 netip.Addr
		// Match sing-tun Inet4/6DNSAddress(): when dns_address is non-empty, filter it
		// strictly without Next() fallback; and a family requires a TUN prefix of that family.
		for _, s := range inb.DNSAddress {
			addr, err := netip.ParseAddr(s)
			if err != nil {
				continue
			}
			addr = addr.Unmap()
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
		if len(inb.IncludeAndroidUser) > 0 {
			excludeUID = append(excludeUID, expandIncludeAndroidUserExcludes(inb.IncludeAndroidUser)...)
		}
		uidTunOpts := tun.Options{
			IncludeUID: includeUID,
			ExcludeUID: excludeUID,
		}
		excludedRanges := uidTunOpts.ExcludedRanges()

		defaultMark := parseOptionalMark(raw.Route.DefaultMark, 0)
		explicitDns := len(inb.DNSAddress) > 0
		hasRules, hasUdp53, hasTcp53 := analyzeRouteDnsHijack(raw.Route.Rules, inb.Tag, explicitDns)
		result = &rootDnsConfig{
			tag:                    inb.Tag,
			ifaceName:              inb.InterfaceName,
			autoRoute:              inb.AutoRoute,
			autoRedirect:           inb.AutoRedirect,
			autoRedirectInputMark:  parseAutoRedirectMarkForOS(inb.AutoRedirectInputMark, defaultInputMark, isAndroid),
			autoRedirectOutputMark: parseAutoRedirectMarkForOS(inb.AutoRedirectOutputMark, defaultOutputMark, isAndroid),
			autoRedirectResetMark:  parseAutoRedirectMarkForOS(inb.AutoRedirectResetMark, defaultResetMark, isAndroid),
			tableIndex:             tableIndex,
			ruleIndex:              ruleIndex,
			mark:                   defaultMark,
			tunAddr4:               firstPrefixAddr(inet4Prefixes),
			tunAddr6:               firstPrefixAddr(inet6Prefixes),
			tunPrefix4:             firstPrefix(inet4Prefixes),
			tunPrefix6:             firstPrefix(inet6Prefixes),
			dns4:                   dns4,
			dns6:                   dns6,
			excludedUIDRanges:      excludedRanges,
			unsupportedFilters: len(inb.IncludePackage) > 0 || len(inb.ExcludePackage) > 0 ||
				len(inb.IncludeMACAddress) > 0 || len(inb.ExcludeMACAddress) > 0 ||
				len(inb.IncludeInterface) > 0 || len(inb.ExcludeInterface) > 0,
			reservedDefaultMark:   isAndroid && !inb.AutoRedirect && defaultMark&androidReservedMarkMask != 0,
			hasExplicitDnsAddress: len(inb.DNSAddress) > 0,
			hasRouteRules:         hasRules,
			hasUdp53Hijack:        hasUdp53,
			hasTcp53Hijack:        hasTcp53,
		}
	}
	if result != nil {
		result.hijackTunCount = hijackTunCount
	}
	return result, nil
}

type rawRouteRule struct {
	Type      string                     `json:"type"`
	Mode      string                     `json:"mode"`
	Action    string                     `json:"action"`
	Outbound  json.RawMessage            `json:"outbound"`
	Invert    bool                       `json:"invert"`
	Inbound   badoption.Listable[string] `json:"inbound"`
	Network   badoption.Listable[string] `json:"network"`
	Protocol  badoption.Listable[string] `json:"protocol"`
	Sniffer   badoption.Listable[string] `json:"sniffer"`
	Port      badoption.Listable[uint16] `json:"port"`
	PortRange badoption.Listable[string] `json:"port_range"`
	Rules     []json.RawMessage          `json:"rules"`
}

// Keys that do NOT narrow a route rule's match to a subset of hosts/apps/CIDRs
// (includes action modifier keys from option/rule_action.go RawRouteOptionsActionOptions).
var nonNarrowingRouteRuleKeys = map[string]struct{}{
	"type":                         {},
	"mode":                         {},
	"action":                       {},
	"invert":                       {},
	"inbound":                      {},
	"network":                      {},
	"protocol":                     {},
	"port":                         {},
	"port_range":                   {},
	"rules":                        {},
	"outbound":                     {},
	"method":                       {},
	"no_drop":                      {},
	"sniffer":                      {},
	"timeout":                      {},
	"override_address":             {},
	"override_port":                {},
	"network_strategy":             {},
	"fallback_delay":               {},
	"udp_disable_domain_unmapping": {},
	"udp_connect":                  {},
	"udp_timeout":                  {},
	"tls_fragment":                 {},
	"tls_fragment_fallback_delay":  {},
	"tls_record_fragment":          {},
	"tls_spoof":                    {},
	"tls_spoof_method":             {},
}

func hasNarrowingRouteRuleKeys(rawMap map[string]json.RawMessage) bool {
	for k := range rawMap {
		if _, ok := nonNarrowingRouteRuleKeys[k]; !ok {
			return true
		}
	}
	return false
}

func hasNonEmptyOutboundRef(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var tag string
	if err := json.Unmarshal(raw, &tag); err == nil {
		return strings.TrimSpace(tag) != ""
	}
	var obj struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return strings.TrimSpace(obj.Tag) != ""
	}
	return false
}

// analyzeRouteDnsHijack inspects sing-box route.rules sequentially to determine whether
// reachable hijack-dns rules cover UDP/53 and TCP/53 for tunTag (respecting preceding sniff,
// preceding terminal short-circuit rules including inverted rules and empty-outbound bypass,
// narrowing matchers, and nested logical rules).
func analyzeRouteDnsHijack(rules []json.RawMessage, tunTag string, explicitDnsAddress bool) (hasRules bool, hasUdp53 bool, hasTcp53 bool) {
	if len(rules) == 0 {
		return false, false, false
	}
	seenUdpSniff := false
	seenTcpSniff := false
	udpShadowed := false
	tcpShadowed := false
	for _, rawRule := range rules {
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(rawRule, &rawMap); err != nil {
			continue
		}
		var rule rawRouteRule
		if err := json.Unmarshal(rawRule, &rule); err != nil {
			continue
		}
		// protocol: "dns" only matches without sniff when sing-box 1.15 pre-stamps
		// metadata.Protocol on default t.dnsHijackAddress (empty dns_address).
		allowUdpProtoDNS := !explicitDnsAddress || seenUdpSniff
		allowTcpProtoDNS := !explicitDnsAddress || seenTcpSniff
		switch rule.Action {
		case "sniff":
			if !rule.Invert &&
				rule.Type != "logical" &&
				!hasNarrowingRouteRuleKeys(rawMap) &&
				inboundMatchesTun(rule.Inbound, tunTag) &&
				len(rule.Protocol) == 0 &&
				snifferAllowsDNS(rule.Sniffer) &&
				rulePortAllows53(rule.Port, rule.PortRange) {
				uNet, tNet := networkAllows(rule.Network)
				if uNet {
					seenUdpSniff = true
				}
				if tNet {
					seenTcpSniff = true
				}
			}
		case "hijack-dns":
			if rule.Invert {
				continue
			}
			u, t, _ := ruleCoversDns53(rawMap, rule, tunTag, allowUdpProtoDNS, allowTcpProtoDNS)
			if u && !udpShadowed {
				hasUdp53 = true
			}
			if t && !tcpShadowed {
				hasTcp53 = true
			}
		case "", "route", "reject", "bypass":
			// An earlier unconditional or port-53/dns terminal rule short-circuits DNS before hijack-dns.
			// In sing-box 1.15 route/route.go, action: "bypass" with empty outbound only bypasses
			// UDP PreMatch and executes `continue match` for TCP/post-sniff matchRule().
			var u, t bool
			if rule.Invert {
				u, t = invertedRuleCoversDns53(rawMap, rule, tunTag, allowUdpProtoDNS, allowTcpProtoDNS)
			} else {
				u, t, _ = ruleCoversDns53(rawMap, rule, tunTag, allowUdpProtoDNS, allowTcpProtoDNS)
			}
			if u {
				udpShadowed = true
			}
			if t && (rule.Action != "bypass" || hasNonEmptyOutboundRef(rule.Outbound)) {
				tcpShadowed = true
			}
		}
		if hasUdp53 && hasTcp53 {
			return true, true, true
		}
	}
	return true, hasUdp53, hasTcp53
}

func snifferAllowsDNS(sniffers []string) bool {
	if len(sniffers) == 0 {
		return true
	}
	for _, s := range sniffers {
		if strings.EqualFold(strings.TrimSpace(s), "dns") {
			return true
		}
	}
	return false
}

func rulePortAllows53(ports []uint16, portRanges []string) bool {
	if len(ports) == 0 && len(portRanges) == 0 {
		return true
	}
	if slices.Contains(ports, uint16(53)) {
		return true
	}
	for _, pr := range portRanges {
		if portRangeContains53(pr) {
			return true
		}
	}
	return false
}

// invertedRuleCoversDns53 checks whether an inverted non-logical rule without narrowing keys
// universally matches UDP/53 and/or TCP/53 from tunTag (by De Morgan's law: the un-inverted
// conjunction matches zero UDP/53 or TCP/53 packets from tunTag).
func invertedRuleCoversDns53(rawMap map[string]json.RawMessage, rule rawRouteRule, tunTag string, allowUdpProtoDNS bool, allowTcpProtoDNS bool) (udp53 bool, tcp53 bool) {
	if rule.Type == "logical" || hasNarrowingRouteRuleKeys(rawMap) {
		return false, false
	}
	if !inboundMatchesTun(rule.Inbound, tunTag) {
		return true, true
	}
	if !rulePortAllows53(rule.Port, rule.PortRange) {
		return true, true
	}
	uNet, tNet := networkAllows(rule.Network)
	uProto := len(rule.Protocol) == 0 || (allowUdpProtoDNS && protocolContainsDNS(rule.Protocol))
	tProto := len(rule.Protocol) == 0 || (allowTcpProtoDNS && protocolContainsDNS(rule.Protocol))
	return !(uNet && uProto), !(tNet && tProto)
}

func protocolContainsDNS(protocols []string) bool {
	for _, p := range protocols {
		if strings.EqualFold(strings.TrimSpace(p), "dns") {
			return true
		}
	}
	return false
}

func inboundMatchesTun(inbounds []string, tunTag string) bool {
	if len(inbounds) == 0 {
		return true
	}
	if tunTag == "" {
		return false
	}
	return slices.Contains(inbounds, tunTag)
}

// ruleCoversDns53 evaluates whether a rule (or logical sub-rule) matches ALL UDP/53 and/or TCP/53
// traffic from tunTag without narrowing matchers. Returns (udp53, tcp53, hasExplicitDnsMatcher).
func ruleCoversDns53(rawMap map[string]json.RawMessage, rule rawRouteRule, tunTag string, allowUdpProtoDNS bool, allowTcpProtoDNS bool) (udp53 bool, tcp53 bool, hasExplicitDns bool) {
	if rule.Invert || hasNarrowingRouteRuleKeys(rawMap) {
		return false, false, false
	}
	if rule.Type == "logical" {
		if len(rule.Rules) == 0 {
			return false, false, false
		}
		if rule.Mode == "and" {
			udpOk, tcpOk := true, true
			anyDnsMatcher := false
			for _, subRaw := range rule.Rules {
				var subMap map[string]json.RawMessage
				var sub rawRouteRule
				if err := json.Unmarshal(subRaw, &subMap); err != nil {
					return false, false, false
				}
				if err := json.Unmarshal(subRaw, &sub); err != nil {
					return false, false, false
				}
				su, st, sExplicit := ruleCoversDns53(subMap, sub, tunTag, allowUdpProtoDNS, allowTcpProtoDNS)
				if !su && !st {
					return false, false, false
				}
				udpOk = udpOk && su
				tcpOk = tcpOk && st
				if sExplicit {
					anyDnsMatcher = true
				}
			}
			return udpOk, tcpOk, anyDnsMatcher
		}
		// Default / "or": union of matching sub-rules.
		anyExplicit := false
		for _, subRaw := range rule.Rules {
			var subMap map[string]json.RawMessage
			var sub rawRouteRule
			if err := json.Unmarshal(subRaw, &subMap); err != nil {
				continue
			}
			if err := json.Unmarshal(subRaw, &sub); err != nil {
				continue
			}
			su, st, sExplicit := ruleCoversDns53(subMap, sub, tunTag, allowUdpProtoDNS, allowTcpProtoDNS)
			if su {
				udp53 = true
			}
			if st {
				tcp53 = true
			}
			if (su || st) && sExplicit {
				anyExplicit = true
			}
		}
		return udp53, tcp53, anyExplicit
	}
	if !inboundMatchesTun(rule.Inbound, tunTag) {
		return false, false, false
	}
	uDns, tDns, explicit := ruleSpecifiesDns53PerTransport(rule, allowUdpProtoDNS, allowTcpProtoDNS)
	if !uDns && !tDns {
		return false, false, false
	}
	uNet, tNet := networkAllows(rule.Network)
	return uDns && uNet, tDns && tNet, explicit
}

func networkAllows(networks []string) (udp bool, tcp bool) {
	if len(networks) == 0 {
		return true, true
	}
	for _, n := range networks {
		switch strings.ToLower(strings.TrimSpace(n)) {
		case "udp":
			udp = true
		case "tcp":
			tcp = true
		}
	}
	return udp, tcp
}

func ruleSpecifiesDns53PerTransport(rule rawRouteRule, allowUdpProtoDNS bool, allowTcpProtoDNS bool) (udpMatches bool, tcpMatches bool, explicit bool) {
	hasProto := len(rule.Protocol) > 0
	hasPort := len(rule.Port) > 0 || len(rule.PortRange) > 0
	if !hasProto && !hasPort {
		// No protocol/port restriction: matches all traffic (including port 53).
		return true, true, false
	}
	if hasPort && !rulePortAllows53(rule.Port, rule.PortRange) {
		return false, false, false
	}
	if !hasProto {
		return true, true, true
	}
	if !protocolContainsDNS(rule.Protocol) {
		return false, false, false
	}
	return allowUdpProtoDNS, allowTcpProtoDNS, true
}

func portRangeContains53(raw string) bool {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 2)
	if len(parts) != 2 {
		return false
	}
	startStr := strings.TrimSpace(parts[0])
	endStr := strings.TrimSpace(parts[1])
	start := 0
	end := 65535
	if startStr != "" {
		v, err := strconv.Atoi(startStr)
		if err != nil {
			return false
		}
		start = v
	}
	if endStr != "" {
		v, err := strconv.Atoi(endStr)
		if err != nil {
			return false
		}
		end = v
	}
	return start <= 53 && 53 <= end
}

func firstPrefix(prefixes []netip.Prefix) netip.Prefix {
	if len(prefixes) == 0 {
		return netip.Prefix{}
	}
	return prefixes[0]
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

// markExemption is one iptables "-m mark --mark value/mask -j RETURN" exemption.
type markExemption struct {
	value uint32
	mask  uint32
}

// autoRedirectOutputMarkMask mirrors sing-tun's autoRedirectOutputMarkMask.
func autoRedirectOutputMarkMask(inputMark, outputMark, resetMark uint32) uint32 {
	mask := outputMark
	for _, other := range []uint32{inputMark, resetMark} {
		if other&mask == outputMark {
			diff := other ^ outputMark
			mask |= diff & -diff
		}
	}
	return mask
}

func autoRedirectTunFlowMark(inputMark, outputMark uint32) uint32 {
	ctMarkMask := inputMark | outputMark
	switch ctMarkMask {
	case inputMark:
		return ctMarkMask &^ outputMark
	case outputMark:
		return ctMarkMask &^ inputMark
	}
	return ctMarkMask
}

// autoRedirectIPv6BlockMarksForOS mirrors sing-tun's configureMarks + packetMarkMask so the
// filter OUTPUT chain exempts only sing-box's own non-hijack outbound marks (output/reset).
// Do NOT exempt inputMark or tproxyMark here: mangle OUTPUT runs before filter OUTPUT, so
// packets that sing-tun marked for TUN/TPROXY hijack (such as Android netd's oif-bound
// fe80::1%wlan0:53 queries) arrive in filter OUTPUT already carrying inputMark/tproxyMark
// even when kernel rerouting failed to move them onto the TUN or loopback interface.
// Packets that succeeded in rerouting are exempted by "-o <tunIface>" and "-o lo" instead.
func autoRedirectIPv6BlockMarksForOS(cfg *rootDnsConfig, isAndroid bool, enableTProxy bool) ([]markExemption, markExemption, markExemption) {
	inputMark := cfg.autoRedirectInputMark
	outputMark := cfg.autoRedirectOutputMark
	resetMark := cfg.autoRedirectResetMark
	ctMarkMask := inputMark | outputMark
	tunFlowMark := autoRedirectTunFlowMark(inputMark, outputMark)
	var tproxyMark uint32
	if isAndroid {
		androidMarkMask := inputMark | outputMark | resetMark
		if enableTProxy {
			freeBits := ^uint32(androidReservedMarkMask)
			for bit := uint32(1); bit != 0; bit <<= 1 {
				if freeBits&bit != 0 && androidMarkMask&bit == 0 {
					tproxyMark = bit
					break
				}
			}
			if tproxyMark == 0 {
				for candidate := freeBits; candidate != 0; candidate = (candidate - 1) & freeBits {
					if candidate != inputMark && candidate != outputMark && candidate != resetMark && candidate != tunFlowMark {
						tproxyMark = candidate
						break
					}
				}
			}
			androidMarkMask |= tproxyMark
		}
		exemptions := []markExemption{
			{value: outputMark, mask: androidMarkMask},
			{value: resetMark, mask: androidMarkMask},
		}
		inputExemption := markExemption{value: inputMark, mask: androidMarkMask}
		var tproxyExemption markExemption
		if tproxyMark != 0 {
			tproxyExemption = markExemption{value: tproxyMark, mask: androidMarkMask}
		}
		return exemptions, inputExemption, tproxyExemption
	}
	outputMarkMask := autoRedirectOutputMarkMask(inputMark, outputMark, resetMark)
	if enableTProxy {
		valid := func(candidate uint32) bool {
			return candidate != 0 &&
				candidate != inputMark &&
				candidate != outputMark &&
				candidate != resetMark &&
				candidate != tunFlowMark &&
				candidate&outputMarkMask != outputMark
		}
		for bit := uint32(1); bit != 0 && tproxyMark == 0; bit <<= 1 {
			if ctMarkMask&bit == 0 {
				continue
			}
			if valid(bit) {
				tproxyMark = bit
			} else if valid(ctMarkMask &^ bit) {
				tproxyMark = ctMarkMask &^ bit
			}
		}
		if tproxyMark == 0 {
			for bit := uint32(1); bit != 0; bit <<= 1 {
				if ctMarkMask&bit == 0 && valid(bit) {
					tproxyMark = bit
					ctMarkMask |= bit
					break
				}
			}
		}
	}
	packetMarkMask := func(mark uint32) uint32 {
		if mark == outputMark {
			return outputMarkMask
		}
		return ^uint32(0)
	}
	exemptions := []markExemption{
		{value: outputMark, mask: packetMarkMask(outputMark)},
		{value: resetMark, mask: packetMarkMask(resetMark)},
	}
	inputExemption := markExemption{value: inputMark, mask: packetMarkMask(inputMark)}
	var tproxyExemption markExemption
	if tproxyMark != 0 {
		tproxyExemption = markExemption{value: tproxyMark, mask: packetMarkMask(tproxyMark)}
	}
	return exemptions, inputExemption, tproxyExemption
}

func expandIncludeAndroidUserExcludes(users []int) []ranges.Range[uint32] {
	validUsers := make([]int, 0, len(users))
	maxUser := int(uint64(androidUIDEnd) / androidUserRange)
	for _, androidUser := range common.Uniq(users) {
		if androidUser < 0 || androidUser > maxUser {
			continue
		}
		validUsers = append(validUsers, androidUser)
	}
	if len(validUsers) == 0 {
		return nil
	}
	slices.Sort(validUsers)
	userIncludeRanges := make([]ranges.Range[uint32], 0, len(validUsers))
	for _, androidUser := range validUsers {
		start := uint64(androidUser) * androidUserRange
		end := start + androidUserRange - 1
		if end > uint64(androidUIDEnd) {
			end = uint64(androidUIDEnd)
		}
		userIncludeRanges = append(userIncludeRanges, ranges.New(uint32(start), uint32(end)))
	}
	return ranges.Revert(0, androidUIDEnd, userIncludeRanges)
}

// allocateExternalDnsMarkForOS picks a single non-overlapping fwmark bit for scoping
// external dns_address policy rules so excluded apps and non-DNS traffic are never hijacked.
func allocateExternalDnsMarkForOS(defaultMark uint32, isAndroid bool) uint32 {
	freeBits := ^androidReservedMarkMask
	for bit := uint32(1); bit != 0; bit <<= 1 {
		if freeBits&bit != 0 && defaultMark&bit == 0 {
			return bit
		}
	}
	if !isAndroid {
		for bit := uint32(1); bit != 0; bit <<= 1 {
			if defaultMark&bit == 0 {
				return bit
			}
		}
	}
	return 0
}

func uidRangeString(r ranges.Range[uint32]) string {
	if r.Start == r.End {
		return strconv.FormatUint(uint64(r.Start), 10)
	}
	return fmt.Sprintf("%d-%d", r.Start, r.End)
}

func appendOwnerExcludeSteps(steps [][]string, table string, chain string, appUID int, exemptUID0 bool, excludedRanges []ranges.Range[uint32]) [][]string {
	mergedInput := make([]ranges.Range[uint32], 0, len(excludedRanges)+2)
	if exemptUID0 {
		mergedInput = append(mergedInput, ranges.NewSingle(uint32(0)))
	}
	if appUID > 0 {
		mergedInput = append(mergedInput, ranges.NewSingle(uint32(appUID)))
	}
	mergedInput = append(mergedInput, excludedRanges...)
	for _, r := range ranges.Merge(mergedInput) {
		steps = append(steps, []string{"-w", "2", "-t", table, "-A", chain, "-m", "owner", "--uid-owner", uidRangeString(r), "-j", "RETURN"})
	}
	return steps
}
