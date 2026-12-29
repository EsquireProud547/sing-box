//go:build android && cgo

package libbox

import (
	runtimeDebug "runtime/debug"

	"github.com/sagernet/sing-box/experimental/naraboxroot"
)

// PurgeMemory returns free Go heap spans and Bionic native allocator pages back to the OS.
func PurgeMemory(aggressive bool) {
	runtimeDebug.FreeOSMemory()
	naraboxroot.PurgeNativeMemory(aggressive)
}
