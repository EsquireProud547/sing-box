//go:build linux && !(android && cgo)

package naraboxroot

// PurgeNativeMemory is a no-op outside Android cgo builds.
func PurgeNativeMemory(aggressive bool) {}

func purgeNativeMemory(aggressive bool) {}
