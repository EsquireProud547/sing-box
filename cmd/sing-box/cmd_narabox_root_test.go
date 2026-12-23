//go:build linux

package main

import (
	"net/netip"
	"testing"

	"github.com/sagernet/sing-tun"
	"github.com/stretchr/testify/require"
)

func TestParseRootDnsConfigListableAndModes(t *testing.T) {
	t.Parallel()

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

func TestRootDnsHijackCleanupResetsState(t *testing.T) {
	t.Parallel()

	h := rootDnsHijack{
		tableIndex:    2022,
		rulePrio:      9099,
		dns4:          netip.MustParseAddr("172.19.0.2"),
		dns6:          netip.MustParseAddr("fdfe:dcba:9876::2"),
		tunLinkIndex:  42,
		iptablesPath:  "/nonexistent/iptables",
		ip6tablesPath: "/nonexistent/ip6tables",
		v4Active:      true,
		v6NatActive:   true,
		v6BlockActive: true,
	}
	h.cleanup()
	require.Zero(t, h.tableIndex)
	require.Zero(t, h.rulePrio)
	require.False(t, h.dns4.IsValid())
	require.False(t, h.dns6.IsValid())
	require.Zero(t, h.tunLinkIndex)
	require.False(t, h.v4Active)
	require.False(t, h.v6NatActive)
	require.False(t, h.v6BlockActive)
}
