//go:build linux

package naraboxroot

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/sagernet/sing-box/log"
)

var (
	watchdogInterval     = 10 * time.Second
	watchdogDozeInterval = 60 * time.Second
	hasProcessWithUID    = hasProcessWithUIDProc
)

var (
	watchdogPIDMu     sync.Mutex
	cachedWatchdogUID = -1
	cachedWatchdogPID string
)

func runAppUIDWatchdog(ctx context.Context, uid int, stop func()) {
	runAppUIDWatchdogWithPause(ctx, uid, nil, nil, stop)
}

// runAppUIDWatchdogWithPause polls app UID liveness at watchdogInterval while active and backs off
// to watchdogDozeInterval while Android is in Doze idle mode (cutting standby CPU wakeups 6x).
func runAppUIDWatchdogWithPause(ctx context.Context, uid int, isPaused func() bool, wakeNotify <-chan struct{}, stop func()) {
	nextInterval := func() time.Duration {
		if isPaused != nil && isPaused() {
			return watchdogDozeInterval
		}
		return watchdogInterval
	}
	timer := time.NewTimer(nextInterval())
	defer timer.Stop()
	missingChecks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-wakeNotify:
			// Device woke from Doze: shorten any long Doze sleep back to active interval.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(nextInterval())
		case <-timer.C:
			if hasProcessWithUID(uid) {
				missingChecks = 0
			} else {
				missingChecks++
				if missingChecks >= 3 {
					log.StdLogger().Info("no processes remain for app uid ", uid, ", stopping root daemon")
					stop()
					return
				}
			}
			timer.Reset(nextInterval())
		}
	}
}

func hasProcessWithUIDProc(uid int) bool {
	watchdogPIDMu.Lock()
	cachedPID := ""
	if cachedWatchdogUID == uid {
		cachedPID = cachedWatchdogPID
	}
	watchdogPIDMu.Unlock()

	// Fast path: 1 syscall check on the last known PID for this UID instead of scanning all of /proc.
	if cachedPID != "" {
		var st syscall.Stat_t
		if err := syscall.Stat("/proc/"+cachedPID, &st); err == nil && int(st.Uid) == uid {
			return true
		}
	}

	// Slow path (only on first run or after cached PID exited): unsorted Readdirnames avoids
	// os.ReadDir's full directory sort and DirEntry allocations.
	procDir, err := os.Open("/proc")
	if err != nil {
		// If /proc cannot be read, do not kill the daemon spuriously.
		return true
	}
	names, err := procDir.Readdirnames(-1)
	_ = procDir.Close()
	if err != nil {
		return true
	}
	for _, name := range names {
		if name == "" || name[0] < '0' || name[0] > '9' {
			continue
		}
		if _, parseErr := strconv.Atoi(name); parseErr != nil {
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Stat("/proc/"+name, &st); err == nil && int(st.Uid) == uid {
			watchdogPIDMu.Lock()
			cachedWatchdogUID = uid
			cachedWatchdogPID = name
			watchdogPIDMu.Unlock()
			return true
		}
	}
	watchdogPIDMu.Lock()
	if cachedWatchdogUID == uid {
		cachedWatchdogPID = ""
	}
	watchdogPIDMu.Unlock()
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
