//go:build android

package libbox

// Pull in naraboxroot so libbox.so exports the C entry point narabox_run_root
// used by the lightweight Android native launcher (libboxcore.so), eliminating
// a duplicate ~63 MB Go binary in the APK while adding zero FFI API surface.
import _ "github.com/sagernet/sing-box/experimental/naraboxroot"
