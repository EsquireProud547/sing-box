package libbox

import (
	"path/filepath"
	"sync/atomic"
)

var sCommandSocketPathOverride atomic.Pointer[string]

// SetCommandSocketPath overrides the local command socket path used by unix command clients.
// An empty path restores the default "<base path>/command.sock".
func SetCommandSocketPath(path string) {
	if path == "" {
		sCommandSocketPathOverride.Store(nil)
		return
	}
	sCommandSocketPathOverride.Store(&path)
}

func commandSocketPath() string {
	if path := sCommandSocketPathOverride.Load(); path != nil {
		return *path
	}
	return filepath.Join(sBasePath, "command.sock")
}
