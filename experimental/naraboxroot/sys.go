//go:build linux

package naraboxroot

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sagernet/sing-box/log"
)

var (
	watchdogInterval  = 5 * time.Second
	hasProcessWithUID = hasProcessWithUIDProc
)

func runAppUIDWatchdog(ctx context.Context, uid int, stop func()) {
	ticker := time.NewTicker(watchdogInterval)
	defer ticker.Stop()
	missingChecks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if hasProcessWithUID(uid) {
				missingChecks = 0
				continue
			}
			missingChecks++
			if missingChecks >= 3 {
				log.StdLogger().Info("no processes remain for app uid ", uid, ", stopping root daemon")
				stop()
				return
			}
		}
	}
}

func hasProcessWithUIDProc(uid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		// If /proc cannot be read, do not kill the daemon spuriously.
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name[0] < '0' || name[0] > '9' {
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Stat("/proc/"+name, &st); err == nil && int(st.Uid) == uid {
			return true
		}
	}
	return false
}

// lchown is indirected for unit tests so symlink handling can be verified without root.
var lchown = os.Lchown

func chownRecursive(root string, uid, gid int) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		// Never follow symlinks here: chowning a symlink target outside workingDir
		// could hand ownership of arbitrary root-owned files to the app UID.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		_ = lchown(path, uid, gid)
		return nil
	})
}
