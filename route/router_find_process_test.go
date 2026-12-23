package route

import (
	"context"
	"testing"

	"github.com/sagernet/sing-box/common/process"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/json"
	"github.com/stretchr/testify/require"
)

func TestRouterFindProcessExplicitTriState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logFactory := log.NewNOPFactory()

	rDefault := NewRouter(ctx, logFactory, option.RouteOptions{}, option.DNSOptions{})
	require.Equal(t, process.FindLevelNone, rDefault.staticFindProcessLevel)

	rTrue := NewRouter(ctx, logFactory, option.RouteOptions{
		FindProcess: common.Ptr(true),
	}, option.DNSOptions{})
	require.Equal(t, process.FindLevelPath, rTrue.staticFindProcessLevel)

	rFalse := NewRouter(ctx, logFactory, option.RouteOptions{
		FindProcess: common.Ptr(false),
	}, option.DNSOptions{})
	require.Equal(t, process.FindLevelNone, rFalse.staticFindProcessLevel)

	// Even when FindProcess is explicitly false, explicit process rules still enable process lookup.
	rFalseWithRule := NewRouter(ctx, logFactory, option.RouteOptions{
		FindProcess: common.Ptr(false),
		Rules: []option.Rule{
			{
				Type: C.RuleTypeDefault,
				DefaultOptions: option.DefaultRule{
					RawDefaultRule: option.RawDefaultRule{
						PackageName: []string{"com.example.app"},
					},
				},
			},
		},
	}, option.DNSOptions{})
	require.Equal(t, process.FindLevelOwner, rFalseWithRule.staticFindProcessLevel)

	rFalsePathRule := NewRouter(ctx, logFactory, option.RouteOptions{
		FindProcess: common.Ptr(false),
		Rules: []option.Rule{
			{
				Type: C.RuleTypeDefault,
				DefaultOptions: option.DefaultRule{
					RawDefaultRule: option.RawDefaultRule{
						ProcessPath: []string{"/system/bin/ping"},
					},
				},
			},
		},
	}, option.DNSOptions{})
	require.Equal(t, process.FindLevelPath, rFalsePathRule.staticFindProcessLevel)

	// JSON round-trip: *bool(false) must survive omitempty and remain explicit false.
	var parsed option.RouteOptions
	require.NoError(t, json.Unmarshal([]byte(`{"find_process":false}`), &parsed))
	require.NotNil(t, parsed.FindProcess)
	require.False(t, *parsed.FindProcess)
	encoded, err := json.Marshal(parsed)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"find_process":false`)

	var omitted option.RouteOptions
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	require.Nil(t, omitted.FindProcess)
}
