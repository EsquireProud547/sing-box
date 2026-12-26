//go:build linux

package naraboxroot

import (
	"context"
	"os"
	runtimeDebug "runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/daemon"
	"github.com/sagernet/sing-box/log"
	E "github.com/sagernet/sing/common/exceptions"
)

// reloadTimeout bounds a single ServiceReload (including core restart and DNS hijack setup)
// so a blocking client without a gRPC deadline cannot hang indefinitely.
var reloadTimeout = 40 * time.Second

type naraboxRootHandler struct {
	configPath     string
	appUID         int
	ctx            context.Context
	cancel         context.CancelFunc
	startedService *daemon.StartedService
	stopOnce       sync.Once
	stopChan       chan struct{}
	reloadMu       sync.Mutex
	stopping       atomic.Bool
	desiredPaused  atomic.Bool
	appliedPaused  bool
	lastGoodConfig []byte
	dnsMu          sync.Mutex
	dnsHijack      rootDnsHijack
}

func (h *naraboxRootHandler) setupDnsHijack(ctx context.Context, configBytes []byte) error {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	h.dnsHijack.attempted = true
	return h.dnsHijack.setup(ctx, configBytes, h.appUID)
}

func (h *naraboxRootHandler) cleanupDnsHijack() {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	if !h.dnsHijack.attempted {
		return
	}
	h.dnsHijack.cleanup()
}

func (h *naraboxRootHandler) cleanupDnsHijackIfNeeded() {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	if !h.dnsHijack.attempted && !h.dnsHijack.hasPersistedState() {
		return
	}
	h.dnsHijack.cleanup()
}

func (h *naraboxRootHandler) hasActiveDnsHijack() bool {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	return h.dnsHijack.v4Active || h.dnsHijack.v6NatActive || h.dnsHijack.v6BlockActive || h.dnsHijack.autoRedirectHijackActive
}

func (h *naraboxRootHandler) WriteDebugMessage(message string) {
	log.StdLogger().Debug(message)
}

func (h *naraboxRootHandler) ConnectSSHAgent() (int32, error) {
	return -1, E.New("ssh agent unavailable in root daemon")
}

func (h *naraboxRootHandler) ServiceStop() error {
	h.stopOnce.Do(func() {
		h.stopping.Store(true)
		h.cancel()
		close(h.stopChan)
	})
	return nil
}

func (h *naraboxRootHandler) closeServices() {
	// CloseService is internally serialized and idempotent; do not guard with sync.Once
	// because a failed reload rollback can close the service while the daemon keeps running.
	if h.startedService == nil {
		return
	}
	_ = h.startedService.CloseService()
}

// applyConfigLocked applies newContent and rolls back to lastGoodConfig on failure or
// cancellation (e.g. gRPC timeout). Caller must hold reloadMu.
func (h *naraboxRootHandler) applyConfigLocked(ctx context.Context, newContent []byte) error {
	if h.stopping.Load() {
		return os.ErrClosed
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return E.Cause(ctxErr, "reload canceled before apply")
	}
	hadHijack := h.hasActiveDnsHijack()
	h.cleanupDnsHijack()
	if h.stopping.Load() {
		return os.ErrClosed
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// The old service is still running; restore its DNS hijack if the daemon is not stopping.
		if !h.stopping.Load() && len(h.lastGoodConfig) > 0 {
			if restoreErr := h.setupDnsHijack(h.ctx, h.lastGoodConfig); restoreErr != nil {
				log.StdLogger().Error(E.Cause(restoreErr, "restore dns hijack after pre-apply cancellation failed"))
				return E.Cause(ctxErr, "reload canceled before apply, dns hijack restore failed: ", restoreErr)
			}
		}
		return E.Cause(ctxErr, "reload canceled before apply")
	}
	err := h.startedService.StartOrReloadService(ctx, string(newContent), nil)
	if err != nil {
		return h.reportReloadFailure(err, "reload failed", "start new configuration")
	}
	// New instance starts unpaused; reset appliedPaused so Doze state is re-applied accurately.
	h.appliedPaused = false
	if h.stopping.Load() {
		return os.ErrClosed
	}
	if hijackErr := h.setupDnsHijack(ctx, newContent); hijackErr != nil {
		log.StdLogger().Error(E.Cause(hijackErr, "setup dns hijack after reload"))
		return h.reportReloadFailure(hijackErr, "dns hijack failed", "setup dns hijack")
	}
	if h.stopping.Load() {
		h.cleanupDnsHijack()
		return os.ErrClosed
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// The caller gave up (e.g. client timeout): restore the previous working configuration
		// so the running config does not diverge from what the caller believes is active.
		return h.reportReloadFailure(ctxErr, "reload canceled", "reload canceled")
	}
	if hadHijack && !h.hasActiveDnsHijack() {
		// setup() returns early without flushing when the new config disables DNS hijack;
		// flush Android's resolver cache so stale hijacked entries are cleared.
		flushAndroidDnsCache()
	}
	h.lastGoodConfig = append(h.lastGoodConfig[:0], newContent...)
	if h.desiredPaused.Load() {
		h.applyPauseLocked(true)
	}
	return nil
}

// reportReloadFailure rolls back after a failed/canceled reload and returns an error that
// distinguishes service rollback failure from a service rollback that lost DNS hijack.
func (h *naraboxRootHandler) reportReloadFailure(cause error, reason, stage string) error {
	if h.stopping.Load() {
		h.cleanupDnsHijack()
		return os.ErrClosed
	}
	// Roll back with the daemon lifetime context: the request ctx may already be canceled.
	serviceErr, hijackErr := h.rollbackConfigLocked(reason)
	flushAndroidDnsCache()
	switch {
	case serviceErr != nil:
		return E.Cause(cause, stage, ", rollback failed: ", serviceErr)
	case hijackErr != nil:
		return E.Cause(cause, stage, ", service rolled back but dns hijack restore failed: ", hijackErr)
	default:
		return E.Cause(cause, stage, " (rolled back)")
	}
}

// rollbackConfigLocked restores lastGoodConfig. It separates a failed service rollback from
// a service rollback whose DNS hijack restore failed; the caller decides how to report both.
func (h *naraboxRootHandler) rollbackConfigLocked(reason string) (serviceErr error, hijackErr error) {
	// Always clear any DNS hijack rules from the failed/canceled apply before rolling back or closing.
	h.cleanupDnsHijack()
	if h.stopping.Load() {
		return os.ErrClosed, nil
	}
	if len(h.lastGoodConfig) == 0 {
		h.closeServices()
		return E.New("no working configuration recorded for rollback"), nil
	}
	log.StdLogger().Warn(reason, ", rolling back to last working configuration")
	if rbErr := h.startedService.StartOrReloadService(h.ctx, string(h.lastGoodConfig), nil); rbErr != nil {
		log.StdLogger().Error(E.Cause(rbErr, "rollback root tun service failed"))
		h.closeServices()
		return rbErr, nil
	}
	h.appliedPaused = false
	if h.desiredPaused.Load() {
		h.applyPauseLocked(true)
	}
	if hijackErr := h.setupDnsHijack(h.ctx, h.lastGoodConfig); hijackErr != nil {
		log.StdLogger().Error(E.Cause(hijackErr, "restore dns hijack on rollback failed"))
		return nil, hijackErr
	}
	return nil, nil
}

func (h *naraboxRootHandler) ServiceReload(ctx context.Context) error {
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()
	if h.stopping.Load() {
		return os.ErrClosed
	}
	content, err := os.ReadFile(h.configPath)
	if err != nil {
		return E.Cause(err, "read config for reload")
	}
	var (
		reloadCtx context.Context
		cancel    context.CancelFunc
	)
	if reloadTimeout > 0 {
		reloadCtx, cancel = context.WithTimeout(ctx, reloadTimeout)
	} else {
		reloadCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	// Link daemon lifetime cancellation (SIGTERM / ServiceStop) into reloadCtx so gRPC
	// reloads whose request ctx is independent of h.ctx abort promptly and release reloadMu.
	if h.ctx != nil {
		stopLink := context.AfterFunc(h.ctx, cancel)
		defer stopLink()
	}
	return h.applyConfigLocked(reloadCtx, content)
}

func (h *naraboxRootHandler) SystemProxyStatus() (*daemon.SystemProxyStatus, error) {
	return &daemon.SystemProxyStatus{
		Available: false,
		Enabled:   false,
	}, nil
}

func (h *naraboxRootHandler) SetSystemProxyEnabled(enabled bool) error {
	return nil
}

func (h *naraboxRootHandler) TriggerNativeCrash() error {
	return E.New("native crash trigger unavailable")
}

// DevicePause mirrors libbox CommandServer.Pause() when Android enters Doze idle mode:
// closes idle connections and pauses background timers to cut standby battery drain.
// Redundant pause signals while already paused are deduplicated to avoid extra STW GC cycles.
func (h *naraboxRootHandler) DevicePause() {
	if h.desiredPaused.Swap(true) {
		return
	}
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()
	if h.desiredPaused.Load() {
		h.applyPauseLocked(true)
	}
}

// DeviceWake mirrors libbox CommandServer.Wake() when Android exits Doze idle mode.
func (h *naraboxRootHandler) DeviceWake() {
	if !h.desiredPaused.Swap(false) {
		return
	}
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()
	if !h.desiredPaused.Load() {
		h.applyPauseLocked(false)
	}
}

func (h *naraboxRootHandler) applyPauseLocked(paused bool) {
	if h.startedService == nil || h.stopping.Load() {
		return
	}
	if h.appliedPaused == paused {
		return
	}
	instance := h.startedService.Instance()
	if instance == nil {
		return
	}
	if paused {
		if b := instance.Box(); b != nil {
			b.CloseIdleConnections()
		}
		if pm := instance.PauseManager(); pm != nil {
			pm.DevicePause()
		}
		// Return idle heap spans to Android's kernel immediately on Doze entry to cut
		// standby RSS and reduce lmkd kill pressure.
		runtimeDebug.FreeOSMemory()
	} else {
		if pm := instance.PauseManager(); pm != nil {
			pm.DeviceWake()
		}
	}
	h.appliedPaused = paused
}
