//go:build linux

package naraboxroot

import (
	"fmt"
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

type rootDnsConfig struct {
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
		} `json:"inbounds"`
		Route struct {
			DefaultMark json.RawMessage `json:"default_mark"`
		} `json:"route"`
	}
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
		var inet4Prefixes, inet6Prefixes []netip.Prefix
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
		result = &rootDnsConfig{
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
			reservedDefaultMark: isAndroid && !inb.AutoRedirect && defaultMark&androidReservedMarkMask != 0,
		}
	}
	if result != nil {
		result.hijackTunCount = hijackTunCount
	}
	return result, nil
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
