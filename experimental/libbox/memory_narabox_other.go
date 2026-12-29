//go:build !android || !cgo

package libbox

import (
	runtimeDebug "runtime/debug"
)

// PurgeMemory returns free Go heap spans back to the OS.
func PurgeMemory(aggressive bool) {
	runtimeDebug.FreeOSMemory()
}
