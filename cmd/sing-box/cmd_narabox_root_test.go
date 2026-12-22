//go:build linux

package main

import (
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
}
