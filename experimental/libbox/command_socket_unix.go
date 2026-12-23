//go:build !windows

package libbox

import (
	"context"
	"net"
)

func dialCommandSocket(ctx context.Context, _ string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, "unix", commandSocketPath())
}
