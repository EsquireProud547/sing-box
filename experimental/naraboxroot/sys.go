//go:build linux

package naraboxroot

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	runtimeDebug "runtime/debug"
	"runtime/metrics"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/sagernet/sing-box/log"

	"golang.org/x/sys/unix"
)

var (
	watchdogInterval           = 10 * time.Second
	watchdogDozeInterval       = 60 * time.Second
	hasProcessWithUID          = hasProcessWithUIDProc
	idleHeapTrimMinBytes       = uint64(6 * 1024 * 1024)
	idleHeapTrimHighWaterBytes = uint64(12 * 1024 * 1024)
	idleHeapTrimSteadyMaxConns = 8
	idleHeapTrimCooldown       = 60 * time.Second
	idleHeapTrimSteadyCooldown = 120 * time.Second
	postLoadTrimDelay          = 15 * time.Second
	stderrLogMaxBytes          = int64(2 * 1024 * 1024)
	stderrLogKeepTailBytes     = int64(64 * 1024)
	readReclaimableHeapBytes   = readReclaimableHeapBytesRuntime
	freeOSMemory               = runtimeDebug.FreeOSMemory
	purgeNativeMem             = purgeNativeMemory
)

var (
	watchdogPIDMu     sync.Mutex
	cachedWatchdogUID = -1
	cachedWatchdogPID string
	heapFreeSampleMu  sync.Mutex
	heapFreeSample    = [1]metrics.Sample{{Name: "/memory/classes/heap/free:bytes"}}
)

func readReclaimableHeapBytesRuntime() uint64 {
	heapFreeSampleMu.Lock()
	metrics.Read(heapFreeSample[:])
	val := heapFreeSample[0].Value
	heapFreeSampleMu.Unlock()
	if val.Kind() != metrics.KindUint64 {
		return 0
	}
	return val.Uint64()
}

// idleHeapTrimmer returns idle Go heap spans to the kernel after traffic bursts subside,
// complementing upstream oomkiller (whose available-memory policy only triggers when device-wide
// MemAvailable falls below 128-512 MB). Uses lock-free runtime/metrics and triggers FreeOSMemory
// either when active connections are idle/dropped sharply (>= 6 MiB free, 60s cooldown) or when
// steady background push sockets hold activeConnections > 0 while reclaimable free spans stay
// above the high-water mark (>= 12 MiB free, 120s cooldown).
type idleHeapTrimmer struct {
	peakConnections int
	lastTrim        time.Time
}

func (t *idleHeapTrimmer) maybeTrim(now time.Time, activeConnections int) bool {
	if activeConnections > t.peakConnections {
		t.peakConnections = activeConnections
	}
	if !t.lastTrim.IsZero() && now.Sub(t.lastTrim) < idleHeapTrimCooldown {
		return false
	}
	shrank := t.peakConnections > 0 && (t.peakConnections-activeConnections) >= max(16, t.peakConnections/4)
	steadyLowConn := activeConnections <= idleHeapTrimSteadyMaxConns &&
		(t.lastTrim.IsZero() || now.Sub(t.lastTrim) >= idleHeapTrimSteadyCooldown)
	if activeConnections > 0 && !shrank && !steadyLowConn {
		return false
	}
	freeBytes := readReclaimableHeapBytes()
	requiredBytes := idleHeapTrimMinBytes
	if activeConnections > 0 && !shrank {
		requiredBytes = idleHeapTrimHighWaterBytes
	}
	if freeBytes < requiredBytes {
		if activeConnections == 0 {
			t.peakConnections = 0
		}
		return false
	}
	freeOSMemory()
	purgeNativeMem(false)
	t.lastTrim = now
	t.peakConnections = activeConnections
	return true
}

// trimNow reclaims one-time startup/reload garbage (config JSON parse, rule-set compilation,
// initial urltest) and Bionic native LazyFree pages once after start/reload settles.
func (t *idleHeapTrimmer) trimNow(now time.Time) {
	freeOSMemory()
	purgeNativeMem(false)
	t.lastTrim = now
}

// rotateStderrLogIfNeeded caps a file-backed stderr (root-stderr.log) so long-running daemons
// with info/debug/trace logging cannot exhaust app internal storage. Expects O_APPEND (>>)
// redirection so ftruncate(0) + write(tail) leaves zero sparse holes.
func rotateStderrLogIfNeeded() {
	_ = truncateOversizedFileAppend(os.Stderr, stderrLogMaxBytes, stderrLogKeepTailBytes)
}

func readFileTailForTruncation(f *os.File, fileSize, keepTailBytes int64) []byte {
	if keepTailBytes <= 0 || fileSize <= 0 {
		return nil
	}
	readSize := min(keepTailBytes, fileSize)
	offset := fileSize - readSize
	buf := make([]byte, readSize)
	n, readErr := f.ReadAt(buf, offset)
	if n == 0 && readErr != nil {
		// Shell ">> log 2>&1" opens stderr with O_WRONLY|O_APPEND, so pread() returns EBADF.
		// Reopen the same underlying inode read-only via /proc/self/fd/<fd> (safe against path
		// replacement or unlink) to preserve the trailing log lines across truncation.
		fdPath := fmt.Sprintf("/proc/self/fd/%d", f.Fd())
		if rf, openErr := os.Open(fdPath); openErr == nil {
			if st, statErr := rf.Stat(); statErr == nil && st.Mode().IsRegular() {
				n, readErr = rf.ReadAt(buf, offset)
			}
			_ = rf.Close()
		}
		runtime.KeepAlive(f)
	}
	if n <= 0 || (readErr != nil && readErr != io.EOF) {
		return nil
	}
	tail := buf[:n]
	// Align to the next newline boundary so the retained tail starts on a clean log line.
	if idx := bytes.IndexByte(tail, '\n'); idx >= 0 && idx+1 < len(tail) {
		tail = tail[idx+1:]
	}
	return tail
}

func truncateOversizedFileAppend(f *os.File, maxBytes, keepTailBytes int64) bool {
	if f == nil || maxBytes <= 0 {
		return false
	}
	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
	runtime.KeepAlive(f)
	if err != nil || flags&unix.O_APPEND == 0 {
		return false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= maxBytes {
		return false
	}
	tail := readFileTailForTruncation(f, info.Size(), keepTailBytes)
	if err := f.Truncate(0); err != nil {
		return false
	}
	if len(tail) > 0 {
		const banner = "--- narabox-root log truncated ---\n"
		out := make([]byte, 0, len(banner)+len(tail))
		out = append(out, banner...)
		out = append(out, tail...)
		_, _ = f.Write(out)
	}
	return true
}

func runAppUIDWatchdog(ctx context.Context, uid int, stop func()) {
	runAppUIDWatchdogWithPause(ctx, uid, nil, nil, stop)
}

// runAppUIDWatchdogWithPause polls app UID liveness at watchdogInterval while active and backs off
// to watchdogDozeInterval while Android is in Doze idle mode (cutting standby CPU wakeups 6x).
func runAppUIDWatchdogWithPause(ctx context.Context, uid int, isPaused func() bool, wakeNotify <-chan struct{}, stop func()) {
	runAppUIDWatchdogWithHooks(ctx, uid, isPaused, wakeNotify, nil, stop)
}

func runAppUIDWatchdogWithHooks(
	ctx context.Context,
	uid int,
	isPaused func() bool,
	wakeNotify <-chan struct{},
	onTick func(),
	stop func(),
) {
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
				if onTick != nil {
					onTick()
				}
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

func chownDirNoFollow(path string, uid, gid int) {
	if uid < 0 && gid < 0 {
		return
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if err := lchown(path, uid, gid); err != nil {
		log.StdLogger().Warn("chown dir failed: ", err)
	}
}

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
