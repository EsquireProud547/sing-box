//go:build linux

package naraboxroot

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/netlink"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/common/ranges"

	"github.com/stretchr/testify/require"
)

func TestParseRootDnsConfigListableAndModes(t *testing.T) {

	singleStringCfg := []byte(`{
		"inbounds": [
			{
				"type": "tun",
				"interface_name": "tun0",
				"address": "172.19.0.1/30",
				"dns_address": "172.19.0.2",
				"auto_redirect": true,
				"auto_redirect_input_mark": "0x1000",
				"auto_redirect_output_mark": "0x2000",
				"auto_redirect_reset_mark": "0x4000",
				"iproute2_rule_index": 9100
			}
		]
	}`)
	cfg, err := parseRootDnsConfig(singleStringCfg)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, "tun0", cfg.ifaceName)
	require.Equal(t, "172.19.0.1", cfg.tunAddr4.String())
	require.Equal(t, "172.19.0.2", cfg.dns4.String())
	require.False(t, cfg.dns6.IsValid())
	require.True(t, cfg.autoRedirect)
	require.Equal(t, uint32(0x1000), cfg.autoRedirectInputMark)
	require.Equal(t, uint32(0x2000), cfg.autoRedirectOutputMark)
	require.Equal(t, uint32(0x4000), cfg.autoRedirectResetMark)
	require.Equal(t, 9100, cfg.ruleIndex)

	nativeCfg := []byte(`{
		"inbounds": [
			{
				"type": "tun",
				"address": ["172.19.0.1/30"],
				"dns_mode": "` + tun.DNSModeNative + `"
			}
		]
	}`)
	cfgNative, err := parseRootDnsConfig(nativeCfg)
	require.NoError(t, err)
	require.Nil(t, cfgNative)

	disabledCfg := []byte(`{
		"inbounds": [
			{
				"type": "tun",
				"address": ["172.19.0.1/30"],
				"dns_mode": "` + tun.DNSModeDisabled + `"
			}
		]
	}`)
	cfgDisabled, err := parseRootDnsConfig(disabledCfg)
	require.NoError(t, err)
	require.Nil(t, cfgDisabled)

	v4OnlyWithV6DnsCfg := []byte(`{
		"inbounds": [
			{
				"type": "tun",
				"address": ["172.19.0.1/30"],
				"dns_address": ["172.19.0.2", "fdfe:dcba:9876::2"],
				"auto_redirect": true
			}
		]
	}`)
	cfgV4Only, err := parseRootDnsConfig(v4OnlyWithV6DnsCfg)
	require.NoError(t, err)
	require.NotNil(t, cfgV4Only)
	require.Equal(t, "172.19.0.2", cfgV4Only.dns4.String())
	require.False(t, cfgV4Only.dns6.IsValid())

	// Verify Android reserved fwmark masking matches sing-tun effectiveMark().
	require.Equal(t, uint32(tun.DefaultAutoRedirectOutputMarkAndroid), parseAutoRedirectMarkForOS([]byte(`"0x2024"`), tun.DefaultAutoRedirectOutputMarkAndroid, true))
	require.Equal(t, uint32(0x04000000), parseAutoRedirectMarkForOS([]byte(`"0x04000000"`), tun.DefaultAutoRedirectOutputMarkAndroid, true))
	require.Equal(t, uint32(0x2024), parseAutoRedirectMarkForOS([]byte(`"0x2024"`), tun.DefaultAutoRedirectOutputMarkAndroid, false))
}

func TestParseRootDnsConfigStrictDNSAddressAndAutoRoute(t *testing.T) {

	// 1) dns_address only IPv4, TUN dual-stack: must NOT synthesize dns6 via Next().
	cfg, err := parseRootDnsConfigForOS([]byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"],
			"dns_address": ["172.19.0.2"]
		}]
	}`), true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, "172.19.0.2", cfg.dns4.String())
	require.False(t, cfg.dns6.IsValid(), "missing family in explicit dns_address must not fall back to Next()")

	// 2) dns_address only IPv6, TUN dual-stack: must NOT synthesize dns4.
	cfg, err = parseRootDnsConfigForOS([]byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"],
			"dns_address": ["fdfe:dcba:9876::2"]
		}]
	}`), true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.False(t, cfg.dns4.IsValid())
	require.Equal(t, "fdfe:dcba:9876::2", cfg.dns6.String())

	// 3) Empty dns_address: Next() fallback applies.
	cfg, err = parseRootDnsConfigForOS([]byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`), true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, "172.19.0.2", cfg.dns4.String())
	require.Equal(t, "fdfe:dcba:9876::2", cfg.dns6.String())

	// 4) auto_route=false with omitted dns_mode defaults to disabled; next TUN inbound still considered.
	cfg, err = parseRootDnsConfigForOS([]byte(`{
		"inbounds": [
			{"type": "tun", "interface_name": "tun-off", "auto_route": false, "address": "172.20.0.1/30"},
			{"type": "tun", "interface_name": "tun-on", "auto_route": true, "address": "172.21.0.1/30"}
		]
	}`), true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, "tun-on", cfg.ifaceName)

	cfgOnlyDisabled, err := parseRootDnsConfigForOS([]byte(`{
		"inbounds": [{"type": "tun", "auto_route": false, "address": "172.20.0.1/30"}]
	}`), true)
	require.NoError(t, err)
	require.Nil(t, cfgOnlyDisabled)

	// 5) Non-Android defaults use Linux auto_redirect marks rather than Android marks.
	inCfg := []byte(`{"inbounds":[{"type":"tun","auto_route":true,"address":"172.19.0.1/30"}]}`)
	linuxCfg, err := parseRootDnsConfigForOS(inCfg, false)
	require.NoError(t, err)
	require.Equal(t, uint32(tun.DefaultAutoRedirectInputMark), linuxCfg.autoRedirectInputMark)
	require.Equal(t, uint32(tun.DefaultAutoRedirectOutputMark), linuxCfg.autoRedirectOutputMark)
	require.Equal(t, uint32(tun.DefaultAutoRedirectResetMark), linuxCfg.autoRedirectResetMark)

	// 6) UID include/exclude effective excluded ranges use colon ranges.
	uidCfg, err := parseRootDnsConfigForOS([]byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_route": true,
			"address": "172.19.0.1/30",
			"include_uid": [1000, 3000],
			"include_uid_range": ["5000:5005"],
			"exclude_uid": [1000]
		}]
	}`), true)
	require.NoError(t, err)
	for _, ex := range uidCfg.excludedUIDRanges {
		require.False(t, rangeContains(ex, 3000), "included uid 3000 must not be in excluded ranges")
		require.False(t, rangeContains(ex, 5002), "included uid range 5000:5005 must not be in excluded ranges")
	}
	require.True(t, rangesContainAny(uidCfg.excludedUIDRanges, 1000), "excluded uid 1000 must be in excluded ranges")
}

func TestParseUIDListAndRangesInvalidAndHex(t *testing.T) {

	parsed, err := parseUIDListAndRanges(badoption.Listable[uint32]{1000}, badoption.Listable[string]{"0x10:0x20", "100:100"})
	require.NoError(t, err)
	require.Equal(t, []ranges.Range[uint32]{
		ranges.NewSingle[uint32](1000),
		ranges.New[uint32](0x10, 0x20),
		ranges.New[uint32](100, 100),
	}, parsed)

	for _, bad := range []string{"200:100", ":100", "100:", "100", "abc:200", "100:xyz"} {
		_, err = parseUIDListAndRanges(nil, badoption.Listable[string]{bad})
		require.Error(t, err, "expected invalid uid range %q to fail", bad)
	}
}

func TestParseOptionalMarkEdgeCases(t *testing.T) {
	const fallback = uint32(0x04000000)
	require.Equal(t, fallback, parseOptionalMark(nil, fallback))
	require.Equal(t, fallback, parseOptionalMark([]byte(`null`), fallback))
	require.Equal(t, fallback, parseOptionalMark([]byte(`0`), fallback))
	require.Equal(t, fallback, parseOptionalMark([]byte(`"0"`), fallback))
	require.Equal(t, fallback, parseOptionalMark([]byte(`"not-a-num"`), fallback))
	require.Equal(t, uint32(0x1234), parseOptionalMark([]byte(`4660`), fallback))
	require.Equal(t, uint32(0x1234), parseOptionalMark([]byte(`" 0x1234 "`), fallback))
}

func rangeContains(r ranges.Range[uint32], v uint32) bool {
	return v >= r.Start && v <= r.End
}

func rangesContainAny(rs []ranges.Range[uint32], v uint32) bool {
	for _, r := range rs {
		if rangeContains(r, v) {
			return true
		}
	}
	return false
}

type fakeLink struct {
	netlink.Link
	attrs netlink.LinkAttrs
}

func (f *fakeLink) Attrs() *netlink.LinkAttrs { return &f.attrs }
func (f *fakeLink) Type() string              { return "tun" }

type fakeNetlinkRecorder struct {
	mu           sync.Mutex
	addedRules   []*netlink.Rule
	addedRoutes  []*netlink.Route
	deletedRules []*netlink.Rule
	deletedRoute []*netlink.Route
}

func (r *fakeNetlinkRecorder) install(t *testing.T) {
	t.Helper()
	ruleAdd, ruleDel := netlinkRuleAdd, netlinkRuleDel
	routeReplace, routeDel := netlinkRouteReplace, netlinkRouteDel
	linkByName := netlinkLinkByName
	t.Cleanup(func() {
		netlinkRuleAdd, netlinkRuleDel = ruleAdd, ruleDel
		netlinkRouteReplace, netlinkRouteDel = routeReplace, routeDel
		netlinkLinkByName = linkByName
	})
	netlinkRuleAdd = func(rule *netlink.Rule) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.addedRules = append(r.addedRules, rule)
		return nil
	}
	netlinkRuleDel = func(rule *netlink.Rule) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.deletedRules = append(r.deletedRules, rule)
		return nil
	}
	netlinkRouteReplace = func(route *netlink.Route) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.addedRoutes = append(r.addedRoutes, route)
		return nil
	}
	netlinkRouteDel = func(route *netlink.Route) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.deletedRoute = append(r.deletedRoute, route)
		return nil
	}
	netlinkLinkByName = func(name string) (netlink.Link, error) {
		return &fakeLink{attrs: netlink.LinkAttrs{Index: 77, Name: name}}, nil
	}
}

func TestFindTunLinkFallbackByIPAddress(t *testing.T) {
	oldList, oldAddrList := netlinkLinkList, netlinkAddrList
	t.Cleanup(func() {
		netlinkLinkList, netlinkAddrList = oldList, oldAddrList
	})
	eth0 := &fakeLink{attrs: netlink.LinkAttrs{Index: 2, Name: "eth0"}}
	tunAuto := &fakeLink{attrs: netlink.LinkAttrs{Index: 99, Name: "tun42"}}
	netlinkLinkList = func() ([]netlink.Link, error) {
		return []netlink.Link{eth0, tunAuto}, nil
	}
	netlinkAddrList = func(link netlink.Link, family int) ([]netlink.Addr, error) {
		if link.Attrs().Index == 99 {
			return []netlink.Addr{
				{IPNet: &net.IPNet{IP: net.ParseIP("172.19.0.1"), Mask: net.CIDRMask(30, 32)}},
			}, nil
		}
		return []netlink.Addr{
			{IPNet: &net.IPNet{IP: net.ParseIP("192.168.1.2"), Mask: net.CIDRMask(24, 32)}},
		}, nil
	}

	link, err := findTunLink("", netip.MustParseAddr("172.19.0.1"), netip.Addr{})
	require.NoError(t, err)
	require.Equal(t, "tun42", link.Attrs().Name)

	_, err = findTunLink("", netip.MustParseAddr("10.0.0.1"), netip.Addr{})
	require.Error(t, err)
}

func writeFakeBinary(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	content := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "-D" ]; then
    exit 1
  fi
done
echo "$*" >> "` + filepath.Join(dir, name+".log") + `"
exit 0
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
	return path
}

func TestRootDnsHijackSetupAndCleanupExactTracking(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	writeFakeBinary(t, dir, "ndc")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	h := rootDnsHijack{rulesFile: rulesFile}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": "172.19.0.1/30",
			"dns_address": "172.19.0.2",
			"exclude_uid": [10123, 10124],
			"exclude_uid_range": ["20000:20010"]
		}],
		"route": {
			"default_mark": "0x04000000",
			"rules": [{"port": 53, "action": "hijack-dns"}]
		}
	}`)
	require.NoError(t, h.setup(context.Background(), cfg, 10000))
	require.True(t, h.v4Active)
	require.Len(t, h.addedRules, 1)
	require.Len(t, h.addedRoutes, 1)

	data, err := os.ReadFile(rulesFile)
	require.NoError(t, err)
	require.Contains(t, string(data), fmt.Sprintf("inet %d 2022 172.19.0.2/32", h.rulePrio))

	iptLog, err := os.ReadFile(filepath.Join(dir, "iptables.log"))
	require.NoError(t, err)
	logStr := string(iptLog)
	require.Contains(t, logStr, "--uid-owner 10000 -j RETURN")
	require.Contains(t, logStr, "--uid-owner 10123-10124 -j RETURN")
	require.Contains(t, logStr, "--uid-owner 20000-20010 -j RETURN")
	// With safe route.default_mark set and UID 0 not in exclude_uid, UID 0 follows tunRootProcessPolicy
	// instead of being unconditionally exempted (sing-box itself is exempted by default_mark).
	require.NotContains(t, logStr, "--uid-owner 0 -j RETURN")
	require.Contains(t, logStr, "nat -A narabox-dns-out -d 169.254.0.0/16 -j RETURN")
	require.Contains(t, logStr, "nat -A narabox-dns-out -d 224.0.0.0/4 -j RETURN")
	require.Contains(t, logStr, "nat -A narabox-dns-out ! -o lo -p udp --dport 53 -j DNAT --to-destination 172.19.0.2:53")
	require.Contains(t, logStr, "nat -A narabox-dns-out ! -o lo -p tcp --dport 53 -j DNAT --to-destination 172.19.0.2:53")

	h.cleanup()
	require.Zero(t, h.tableIndex)
	require.Zero(t, h.rulePrio)
	require.False(t, h.dns4.IsValid())
	require.False(t, h.v4Active)
	require.Empty(t, h.addedRules)
	require.Empty(t, h.addedRoutes)
	require.Len(t, rec.deletedRules, 1)
	require.Len(t, rec.deletedRoute, 1)
	require.Equal(t, netip.MustParsePrefix("172.19.0.2/32"), rec.deletedRules[0].Dst)
	require.Equal(t, 77, rec.deletedRoute[0].LinkIndex)
	_, statErr := os.Stat(rulesFile)
	require.True(t, os.IsNotExist(statErr))

	// Second cleanup on zero state must not touch netlink again.
	h.cleanup()
	require.Len(t, rec.deletedRules, 1)
	require.Len(t, rec.deletedRoute, 1)
}

func TestRootDnsHijackIPv6NatFallbackToBlockAndSkipOnIPv6Only(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ndc")
	// Fake ip6tables fails nat table (-t nat) but allows filter table (-t filter).
	ip6Script := filepath.Join(dir, "ip6tables")
	require.NoError(t, os.WriteFile(ip6Script, []byte(`#!/bin/sh
for a in "$@"; do
  if [ "$a" = "nat" ]; then exit 1; fi
  if [ "$a" = "-D" ]; then exit 1; fi
done
exit 0
`), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Dual-stack TUN: IPv6 NAT fails -> falls back to IPv6 block because dns4 exists.
	h := rootDnsHijack{rulesFile: filepath.Join(dir, "dual.rules")}
	dualCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, h.setup(context.Background(), dualCfg, 10000))
	require.True(t, h.v4Active)
	require.False(t, h.v6NatActive)
	require.True(t, h.v6BlockActive)
	h.cleanup()

	// IPv6-only TUN: IPv6 NAT fails -> must NOT block IPv6 DNS because there is no IPv4 fallback.
	hV6Only := rootDnsHijack{rulesFile: filepath.Join(dir, "v6only.rules")}
	v6OnlyCfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": ["fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, hV6Only.setup(context.Background(), v6OnlyCfg, 10000))
	require.False(t, hV6Only.v4Active)
	require.False(t, hV6Only.v6NatActive)
	require.False(t, hV6Only.v6BlockActive)
	hV6Only.cleanup()
}

func TestRootDnsHijackAutoRedirectIPv6BlockExemptsInputMark(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	writeFakeBinary(t, dir, "ndc")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns.rules")}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_redirect": true,
			"address": "172.19.0.1/30",
			"auto_redirect_input_mark": "0x400000",
			"auto_redirect_output_mark": "0x200000",
			"auto_redirect_reset_mark": "0x600000"
		}]
	}`)
	require.NoError(t, h.setup(context.Background(), cfg, 10000))
	ip6Log, err := os.ReadFile(filepath.Join(dir, "ip6tables.log"))
	require.NoError(t, err)
	require.True(t, h.v6BlockActive)
	require.Contains(t, string(ip6Log), "narabox-dns-v6blk -m mark --mark 0x200000/")
	require.Contains(t, string(ip6Log), "narabox-dns-v6blk -m mark --mark 0x600000/")
	require.NotContains(t, string(ip6Log), "narabox-dns-v6blk -m mark --mark 0x400000/", "inputMark must not be exempted in filter OUTPUT")
	require.Contains(t, string(ip6Log), "narabox-dns-v6blk ! -o lo -p udp --dport 53 -j REJECT")
	require.Contains(t, string(ip6Log), "narabox-dns-v6blk ! -o lo -p tcp --dport 53 -j REJECT --reject-with tcp-reset")
	h.cleanup()

	cfgDefault := &rootDnsConfig{
		autoRedirectInputMark:  0x400000,
		autoRedirectOutputMark: 0x200000,
		autoRedirectResetMark:  0x600000,
	}
	exemptions, inputEx, tproxyEx := autoRedirectIPv6BlockMarksForOS(cfgDefault, true, true)
	require.Equal(t, markExemption{value: 0x800000, mask: 0xe00000}, tproxyEx)
	require.Equal(t, markExemption{value: 0x400000, mask: 0xe00000}, inputEx)
	require.Equal(t, []markExemption{
		{value: 0x200000, mask: 0xe00000},
		{value: 0x600000, mask: 0xe00000},
	}, exemptions)
	exemptionsNoTproxy, inputExNoTproxy, tproxyNo := autoRedirectIPv6BlockMarksForOS(cfgDefault, true, false)
	require.Zero(t, tproxyNo.value)
	require.Zero(t, tproxyNo.mask)
	require.Equal(t, markExemption{value: 0x400000, mask: 0x600000}, inputExNoTproxy)
	require.Equal(t, []markExemption{
		{value: 0x200000, mask: 0x600000},
		{value: 0x600000, mask: 0x600000},
	}, exemptionsNoTproxy)
}

func TestAutoRedirectIPv6BlockMarksNonAndroidMatchesPacketMarkMask(t *testing.T) {
	cfg := &rootDnsConfig{
		autoRedirectInputMark:  tun.DefaultAutoRedirectInputMark,
		autoRedirectOutputMark: tun.DefaultAutoRedirectOutputMark,
		autoRedirectResetMark:  tun.DefaultAutoRedirectResetMark,
	}
	exemptions, inputEx, tproxyEx := autoRedirectIPv6BlockMarksForOS(cfg, false, true)
	require.NotEqual(t, uint32(0), tproxyEx.value)
	expectedOutputMask := autoRedirectOutputMarkMask(cfg.autoRedirectInputMark, cfg.autoRedirectOutputMark, cfg.autoRedirectResetMark)
	require.Equal(t, markExemption{value: cfg.autoRedirectInputMark, mask: ^uint32(0)}, inputEx)
	require.NotContains(t, exemptions, inputEx)
	require.Contains(t, exemptions, markExemption{value: cfg.autoRedirectOutputMark, mask: expectedOutputMask})
	require.Contains(t, exemptions, markExemption{value: cfg.autoRedirectResetMark, mask: ^uint32(0)})
	require.NotContains(t, exemptions, tproxyEx)
	require.Equal(t, cfg.autoRedirectOutputMark, cfg.autoRedirectOutputMark&expectedOutputMask)
}

func TestAutoRedirectOutputMarkMaskSharedBits(t *testing.T) {
	mask := autoRedirectOutputMarkMask(0x2023, 0x2024, 0x2025)
	require.Equal(t, uint32(0x2025), mask)
	require.Equal(t, uint32(0x2024), uint32(0x2024)&mask)
	require.NotEqual(t, uint32(0x2024), uint32(0x2023)&mask)
}

func TestParseRootDnsConfigWarningsAndCounts(t *testing.T) {
	cfg, err := parseRootDnsConfigForOS([]byte(`{
		"inbounds": [
			{
				"type": "tun",
				"auto_route": true,
				"address": "172.19.0.1/30",
				"include_package": ["com.example.app"]
			},
			{
				"type": "tun",
				"auto_route": true,
				"address": "172.20.0.1/30"
			}
		]
	}`), true)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, 2, cfg.hijackTunCount)
	require.True(t, cfg.unsupportedFilters)
	require.Equal(t, "172.19.0.2", cfg.dns4.String())
}

func TestChownRecursiveSkipsSymlinkTargets(t *testing.T) {
	dir := t.TempDir()
	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "outside.txt")
	require.NoError(t, os.WriteFile(target, []byte("secret"), 0o644))
	link := filepath.Join(dir, "link-to-outside")
	require.NoError(t, os.Symlink(target, link))
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	subFile := filepath.Join(sub, "cache.db")
	require.NoError(t, os.WriteFile(subFile, []byte("x"), 0o644))

	oldLchown := lchown
	var changed []string
	lchown = func(path string, uid, gid int) error {
		changed = append(changed, path)
		require.Equal(t, 12345, uid)
		require.Equal(t, 12345, gid)
		return nil
	}
	t.Cleanup(func() { lchown = oldLchown })
	chownRecursive(dir, 12345, 12345)
	require.ElementsMatch(t, []string{dir, sub, subFile}, changed)
	require.NotContains(t, changed, link)
	require.NotContains(t, changed, target)
}

func TestRunAppUIDWatchdogStopsAfterThreeConsecutiveMissesAndResetsOnSeen(t *testing.T) {
	oldInterval, oldHasProc := watchdogInterval, hasProcessWithUID
	t.Cleanup(func() {
		watchdogInterval, hasProcessWithUID = oldInterval, oldHasProc
	})
	watchdogInterval = 5 * time.Millisecond

	// Miss twice, then seen once (resets counter), then miss three times -> must trigger stop.
	sequence := []bool{false, false, true, false, false, false}
	var idx atomic.Int32
	hasProcessWithUID = func(uid int) bool {
		require.Equal(t, 10123, uid)
		i := int(idx.Add(1)) - 1
		if i < len(sequence) {
			return sequence[i]
		}
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go runAppUIDWatchdog(ctx, 10123, func() { close(stopped) })

	select {
	case <-stopped:
		require.GreaterOrEqual(t, int(idx.Load()), 6, "watchdog must reset counter on seen and require 3 consecutive misses")
	case <-ctx.Done():
		require.Fail(t, "watchdog did not stop after 3 consecutive misses")
	}
}

func TestNaraboxRootHandlerServiceStopAndReloadAfterStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	handler := &naraboxRootHandler{
		ctx:      ctx,
		cancel:   cancel,
		stopChan: make(chan struct{}),
	}
	require.NoError(t, handler.ServiceStop())
	require.NoError(t, handler.ServiceStop())
	require.True(t, handler.stopping.Load())
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	select {
	case <-handler.stopChan:
	default:
		require.Fail(t, "stopChan should be closed")
	}
	err := handler.ServiceReload(context.Background())
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestRollbackWithoutLastGoodConfigReturnsError(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rule := netlink.NewRule()
	rule.Dst = netip.MustParsePrefix("172.19.0.2/32")
	handler := &naraboxRootHandler{
		ctx: context.Background(),
		dnsHijack: rootDnsHijack{
			attempted:  true,
			v4Active:   true,
			addedRules: []*netlink.Rule{rule},
		},
	}
	serviceErr, hijackErr := handler.rollbackConfigLocked("test")
	require.Error(t, serviceErr)
	require.NoError(t, hijackErr)
	require.False(t, handler.dnsHijack.v4Active)
	require.Empty(t, handler.dnsHijack.addedRules)
	require.Len(t, rec.deletedRules, 1)
}

func TestApplyConfigLockedPreCanceledPreservesActiveHijack(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	rule := netlink.NewRule()
	rule.Dst = netip.MustParsePrefix("172.19.0.2/32")
	handler := &naraboxRootHandler{
		ctx: context.Background(),
		dnsHijack: rootDnsHijack{
			attempted:  true,
			v4Active:   true,
			addedRules: []*netlink.Rule{rule},
		},
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := handler.applyConfigLocked(canceledCtx, []byte(`{}`))
	require.Error(t, err)
	require.True(t, handler.dnsHijack.v4Active, "pre-canceled reload must not tear down active dns hijack")
	require.Len(t, handler.dnsHijack.addedRules, 1)
	require.Empty(t, rec.deletedRules)
}

func TestApplyConfigLockedCanceledDuringCleanupRestoresLastGoodHijack(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	writeFakeBinary(t, dir, "ndc")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	reqCtx, reqCancel := context.WithCancel(context.Background())
	// Cancel the request ctx as soon as cleanupDnsHijack deletes the existing netlink rule.
	origDel := netlinkRuleDel
	netlinkRuleDel = func(rule *netlink.Rule) error {
		reqCancel()
		return origDel(rule)
	}
	t.Cleanup(func() { netlinkRuleDel = origDel })

	lastGood := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": "172.19.0.1/30"
		}]
	}`)
	existingRule := netlink.NewRule()
	existingRule.Dst = netip.MustParsePrefix("172.19.0.2/32")
	handler := &naraboxRootHandler{
		appUID:         10000,
		ctx:            context.Background(),
		lastGoodConfig: lastGood,
		dnsHijack: rootDnsHijack{
			rulesFile:  filepath.Join(dir, "root-tun-dns.rules"),
			attempted:  true,
			v4Active:   true,
			addedRules: []*netlink.Rule{existingRule},
		},
	}

	err := handler.applyConfigLocked(reqCtx, []byte(`{}`))
	require.Error(t, err)
	require.True(t, handler.dnsHijack.v4Active, "dns hijack must be restored for running lastGoodConfig when canceled during cleanup")
	require.Len(t, handler.dnsHijack.addedRules, 1)
}

func TestRootDnsHijackIPv6BlockLocalBypassAndDualStackTProxyMark(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	writeFakeBinary(t, dir, "ndc")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := rootDnsHijack{rulesFile: filepath.Join(dir, "root-tun-dns.rules")}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"],
			"dns_address": ["172.19.0.2"]
		}],
		"route": {"rules": [{"port": 53, "action": "hijack-dns"}]}
	}`)
	require.NoError(t, h.setup(context.Background(), cfg, 10000))
	require.True(t, h.v6BlockActive)

	ip6Log, err := os.ReadFile(filepath.Join(dir, "ip6tables.log"))
	require.NoError(t, err)
	logStr := string(ip6Log)
	require.NotContains(t, logStr, "narabox-dns-v6blk -d fe80::/10 -j RETURN")
	require.Contains(t, logStr, "narabox-dns-v6blk -d ::1/128 -j RETURN")
	require.Contains(t, logStr, "narabox-dns-v6blk -d ff00::/8 -j RETURN")
	parsedCfg, err := parseRootDnsConfig(cfg)
	require.NoError(t, err)
	require.True(t, parsedCfg.tunAddr6.IsValid())
	_, inputEx, tproxyEx := autoRedirectIPv6BlockMarksForOS(parsedCfg, false, parsedCfg.tunAddr6.IsValid())
	require.NotZero(t, tproxyEx.value)
	require.NotContains(t, logStr, fmt.Sprintf("narabox-dns-v6blk -m mark --mark 0x%x/", tproxyEx.value))
	require.NotContains(t, logStr, fmt.Sprintf("narabox-dns-v6blk -m mark --mark 0x%x/", inputEx.value))
	h.cleanup()
}

func TestDualStackAutoRedirectRejectsLinkLocalAndGuardsFailedRerouteInPostrouting(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ip6tables")
	t.Setenv("PATH", dir)

	h := rootDnsHijack{
		rulesFile:        filepath.Join(dir, "root-tun-dns.rules"),
		cleaned:          true,
		initialCleanDone: true,
	}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "narabox",
			"auto_route": true,
			"auto_redirect": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	require.NoError(t, h.setupForOS(context.Background(), cfg, 10350, true))
	require.True(t, h.v6BlockActive)
	require.True(t, h.v6PostGuardActive)

	ip6Log, err := os.ReadFile(filepath.Join(dir, "ip6tables.log"))
	require.NoError(t, err)
	logStr := string(ip6Log)
	// filter OUTPUT narabox-dns-v6blk handles fast-fail link-local fe80::/10 rejection only;
	// it must NOT reject inputMark/tproxyMark in filter OUTPUT (where -o still reflects pre-reroute wlan0).
	require.Contains(t, logStr, "narabox-dns-v6blk -o lo -j RETURN")
	require.Contains(t, logStr, "narabox-dns-v6blk -o narabox -j RETURN")
	require.Contains(t, logStr, "narabox-dns-v6blk -m mark --mark 0x200000/0xe00000 -j RETURN")
	require.Contains(t, logStr, "narabox-dns-v6blk -m mark --mark 0x600000/0xe00000 -j RETURN")
	require.NotContains(t, logStr, "narabox-dns-v6blk -m mark --mark 0x400000/0xe00000 -j RETURN")
	require.NotContains(t, logStr, "narabox-dns-v6blk -m mark --mark 0x800000/0xe00000 -j RETURN")
	require.NotContains(t, logStr, "narabox-dns-v6blk -m mark --mark 0x20000/0x20000 -j RETURN")
	require.Contains(t, logStr, "narabox-dns-v6blk ! -o lo -d fe80::/10 -p udp --dport 53 -j REJECT")
	require.Contains(t, logStr, "narabox-dns-v6blk ! -o lo -d fe80::/10 -p tcp --dport 53 -j REJECT --reject-with tcp-reset")
	require.NotContains(t, logStr, "narabox-dns-v6blk ! -o lo -m mark --mark 0x400000/")
	require.NotContains(t, logStr, "narabox-dns-v6blk ! -o lo -m mark --mark 0x800000/")

	// mangle POSTROUTING narabox-dns-v6guard enforces failed-reroute leak drop after ip6_route_me_harder().
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -o lo -j RETURN")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -o narabox -j RETURN")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -d ff00::/8 -j RETURN")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m mark --mark 0x400000/0xe00000 -p udp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m mark --mark 0x400000/0xe00000 -p tcp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -A narabox-dns-v6guard -m mark --mark 0x800000/0xe00000 -p tcp --dport 53 -j DROP")
	require.Contains(t, logStr, "-t mangle -I POSTROUTING 1 -p udp --dport 53 -j narabox-dns-v6guard")
	require.Contains(t, logStr, "-t mangle -I POSTROUTING 1 -p tcp --dport 53 -j narabox-dns-v6guard")

	delScript := buildIptablesDeleteChainScript("mangle", "POSTROUTING", naraboxDnsV6GuardChain)
	require.Contains(t, delScript, "-D POSTROUTING -p udp --dport 53 -j narabox-dns-v6guard")
	require.Contains(t, delScript, "-D POSTROUTING -p tcp --dport 53 -j narabox-dns-v6guard")

	h.cleanup()
	require.False(t, h.v6PostGuardActive)
	ip6LogAfter, err := os.ReadFile(filepath.Join(dir, "ip6tables.log"))
	require.NoError(t, err)
	require.Contains(t, string(ip6LogAfter), "-t mangle -S narabox-dns-v6guard")
	require.Contains(t, string(ip6LogAfter), "-t mangle -F narabox-dns-v6guard")
	require.Contains(t, string(ip6LogAfter), "-t mangle -X narabox-dns-v6guard")
}

func TestRootDnsHijackIPv6TimeoutCleansUpIPv4(t *testing.T) {
	rec := &fakeNetlinkRecorder{}
	rec.install(t)

	dir := t.TempDir()
	writeFakeBinary(t, dir, "iptables")
	writeFakeBinary(t, dir, "ndc")
	ip6Script := filepath.Join(dir, "ip6tables")
	require.NoError(t, os.WriteFile(ip6Script, []byte("#!/bin/sh\nfor a in \"$@\"; do if [ \"$a\" = \"-D\" ]; then exit 1; fi; if [ \"$a\" = \"-F\" ] || [ \"$a\" = \"-X\" ]; then exit 0; fi; done\nexec sleep 30\n"), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldSetupBudget := iptablesSetupBudget
	iptablesSetupBudget = 200 * time.Millisecond
	t.Cleanup(func() { iptablesSetupBudget = oldSetupBudget })

	rulesFile := filepath.Join(dir, "root-tun-dns.rules")
	h := rootDnsHijack{rulesFile: rulesFile}
	cfg := []byte(`{
		"inbounds": [{
			"type": "tun",
			"interface_name": "tun0",
			"auto_route": true,
			"address": ["172.19.0.1/30", "fdfe:dcba:9876::1/126"]
		}]
	}`)
	err := h.setup(context.Background(), cfg, 10000)
	require.Error(t, err)
	require.False(t, h.v4Active, "ipv4 dns hijack must be rolled back when ipv6 setup times out")
	require.Empty(t, h.addedRules)
	require.Empty(t, h.addedRoutes)
	require.GreaterOrEqual(t, len(rec.deletedRules), 1)
	require.GreaterOrEqual(t, len(rec.deletedRoute), 1)
}

func TestRunArgsValidationAndVersion(t *testing.T) {
	require.NoError(t, RunArgs([]string{"version"}))
	require.Error(t, RunArgs([]string{"narabox-root"}))
	require.Error(t, RunArgs([]string{"narabox-root", "--unknown-flag"}))
	require.Error(t, RunArgs([]string{"narabox-root", "--config-file", "/tmp/x.json"}))
}
