package agentsim

import (
	"context"
	"errors"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

// HasActiveLiveWork reports whether any in-process PC/SC session, closing card
// handle, or live eUICC download worker goroutine is still executing (H13).
// Unlike CheckRestartSafe, it does NOT report true for already-persisted
// uncertain download records or refreshExpected markers once live work exits.
func (manager *Manager) HasActiveLiveWork() bool {
	if manager == nil {
		return false
	}
	if manager.activeDownloadWorkers.Load() > 0 {
		return true
	}
	manager.mu.RLock()
	active := len(manager.sessions) > 0 || len(manager.closing) > 0
	manager.mu.RUnlock()
	return active
}

// IsDownloadWorkerActive reports whether the specific download worker goroutine
// for operationID is still running (H7). Unlike HasActiveLiveWork, it is scoped
// strictly to operationID and does not wait on unrelated idle card sessions.
func (manager *Manager) IsDownloadWorkerActive(operationID string) bool {
	if manager == nil || operationID == "" {
		return false
	}
	manager.downloadMu.Lock()
	active := manager.activeDownloadOps[operationID] > 0
	manager.downloadMu.Unlock()
	return active
}

// WaitLiveWork blocks until all live in-process card sessions, close handles,
// and download worker goroutines have exited or ctx is canceled (H13).
func (manager *Manager) WaitLiveWork(ctx context.Context) error {
	if manager == nil {
		return nil
	}
	for manager.HasActiveLiveWork() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

// HasUnresolvedDownload reports whether any active or persisted uncertain eUICC
// download exists in memory or in the durable download store (for the exact EID
// when non-empty, or across all EIDs when empty).
func (manager *Manager) HasUnresolvedDownload(eid string) (bool, error) {
	manager.downloadMu.Lock()
	for _, job := range manager.downloads {
		if eid != "" && job.eid != eid {
			continue
		}
		state := job.snapshot().State
		if state != agentlink.EUICCDownloadCompleted && state != agentlink.EUICCDownloadFailed && state != agentlink.EUICCDownloadCanceled {
			manager.downloadMu.Unlock()
			return true, nil
		}
	}
	store := manager.downloadStore
	manager.downloadMu.Unlock()
	if store != nil {
		return store.HasUnresolved(eid)
	}
	return false, nil
}

// This is a read-only preflight, not permission to cancel a card operation.
func (manager *Manager) CheckRestartSafe() error {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if len(manager.refreshExpected) != 0 {
		return errors.New("card refresh is pending")
	}
	unresolved, err := manager.HasUnresolvedDownload("")
	if err != nil {
		return errors.New("eUICC download state unavailable")
	}
	if unresolved {
		return errors.New("eUICC download is active or uncertain")
	}
	for _, session := range manager.sessions {
		if !session.operation.TryLock() {
			return errors.New("card operation is active")
		}
		session.operation.Unlock()
	}
	return nil
}
