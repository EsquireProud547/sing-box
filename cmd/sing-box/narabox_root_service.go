//go:build linux

package main

import (
	"context"
	"os"
	"sync"
	"sync/atomic"

	"github.com/sagernet/sing-box/daemon"
	"github.com/sagernet/sing-box/log"
	E "github.com/sagernet/sing/common/exceptions"
)

type naraboxRootHandler struct {
	configPath     string
	ctx            context.Context
	cancel         context.CancelFunc
	startedService *daemon.StartedService
	stopOnce       sync.Once
	stopChan       chan struct{}
	reloadMu       sync.Mutex
	stopping       atomic.Bool
	lastGoodConfig []byte
	dnsMu          sync.Mutex
	dnsHijack      rootDnsHijack
}

func (h *naraboxRootHandler) setupDnsHijack(configBytes []byte) error {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	h.dnsHijack.attempted = true
	return h.dnsHijack.setup(configBytes, naraboxUID)
}

func (h *naraboxRootHandler) cleanupDnsHijack() {
	h.dnsMu.Lock()
	defer h.dnsMu.Unlock()
	if !h.dnsHijack.attempted {
		return
	}
	h.dnsHijack.cleanup()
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
	_ = h.startedService.CloseService()
}

// applyConfigLocked applies newContent and rolls back to lastGoodConfig on failure.
// Caller must hold reloadMu.
func (h *naraboxRootHandler) applyConfigLocked(newContent []byte) error {
	h.cleanupDnsHijack()
	err := h.startedService.StartOrReloadService(h.ctx, string(newContent), nil)
	if err != nil {
		_ = h.rollbackConfigLocked("reload failed")
		flushAndroidDnsCache()
		return err
	}
	if hijackErr := h.setupDnsHijack(newContent); hijackErr != nil {
		log.StdLogger().Error(E.Cause(hijackErr, "setup dns hijack after reload"))
		if rbErr := h.rollbackConfigLocked("dns hijack failed"); rbErr == nil {
			flushAndroidDnsCache()
			return E.Cause(hijackErr, "setup dns hijack (rolled back)")
		}
		flushAndroidDnsCache()
		return E.Cause(hijackErr, "setup dns hijack (rollback also failed)")
	}
	h.lastGoodConfig = append(h.lastGoodConfig[:0], newContent...)
	return nil
}

func (h *naraboxRootHandler) rollbackConfigLocked(reason string) error {
	if len(h.lastGoodConfig) == 0 {
		h.closeServices()
		return E.New("no working configuration recorded for rollback")
	}
	log.StdLogger().Warn(reason, ", rolling back to last working configuration")
	if rbErr := h.startedService.StartOrReloadService(h.ctx, string(h.lastGoodConfig), nil); rbErr != nil {
		log.StdLogger().Error(E.Cause(rbErr, "rollback root tun service failed"))
		h.closeServices()
		return rbErr
	}
	if hijackErr := h.setupDnsHijack(h.lastGoodConfig); hijackErr != nil {
		log.StdLogger().Error(E.Cause(hijackErr, "restore dns hijack on rollback failed"))
		return hijackErr
	}
	return nil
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
	return h.applyConfigLocked(content)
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
