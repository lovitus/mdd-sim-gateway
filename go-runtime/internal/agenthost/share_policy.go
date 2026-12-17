package agenthost

import (
	"context"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
)

// ReaderSharePolicy coordinates per-reader Core sharing vs local exclusive
// ownership, ownership-generation decoration, pre-publication shared_active
// persistence, and atomic composite USB-parent raw-mode exclusion.
type ReaderSharePolicy interface {
	AllowCoreShare(readerName string) bool
	DecorateSessionGeneration(readerName, physicalGeneration string) string
	WillPublishSharedReader(reader agentlink.ReaderFact) error
	AllowRawModeChange(pair rawcapture.Pair, raw bool) error
}

// SIMManager returns the active single-owner agentsim.Manager while the Worker
// is running (nil when stopped).
func (worker *Worker) SIMManager() *agentsim.Manager {
	if worker == nil {
		return nil
	}
	worker.mu.RLock()
	defer worker.mu.RUnlock()
	return worker.manager
}

// CoreConnected reports whether the outbound Agent WSS link is currently
// authenticated and connected to Core.
func (worker *Worker) CoreConnected() bool {
	if worker == nil {
		return false
	}
	return worker.CoreConnection().State == "connected"
}

// DetachSharedReader executes the server-owned reader-detach-v1 transaction
// over the authenticated Agent->Core WebSocket.
func (worker *Worker) DetachSharedReader(ctx context.Context, req agentlink.ReaderDetachRequest) (agentlink.ReaderDetachResponse, error) {
	if worker == nil || worker.sessionControl == nil {
		return agentlink.ReaderDetachResponse{}, agentlink.ErrReaderDetachNotConnected
	}
	return worker.sessionControl.RequestReaderDetach(ctx, req)
}

// TriggerHealthReport immediately wakes the Agent->Core topology health
// reporter so a reader mode handoff is published without waiting for the
// periodic heartbeat tick.
func (worker *Worker) TriggerHealthReport() {
	if worker == nil || worker.sessionControl == nil {
		return
	}
	worker.sessionControl.TriggerHealthReport()
}

// ProcessGeneration returns the live Agent WSS process generation if connected.
func (worker *Worker) ProcessGeneration() string {
	if worker == nil || worker.sessionControl == nil {
		return ""
	}
	return worker.sessionControl.ProcessGeneration()
}

func (worker *Worker) decorateReader(reader agentreader.Reader) agentreader.Reader {
	if worker == nil || worker.config.ReaderSharePolicy == nil || !reader.CardPresent || reader.SessionGeneration == "" {
		return reader
	}
	reader.SessionGeneration = worker.config.ReaderSharePolicy.DecorateSessionGeneration(reader.Name, reader.SessionGeneration)
	return reader
}

func (worker *Worker) observeDecoratedReaders(obs agentreader.Observation) {
	if worker.config.ReaderSharePolicy != nil && len(obs.Readers) > 0 {
		decorated := make([]agentreader.Reader, len(obs.Readers))
		for i, r := range obs.Readers {
			decorated[i] = worker.decorateReader(r)
		}
		obs.Readers = decorated
	}
	worker.topology.observe(obs)
}

type decoratedSessionRunner struct {
	worker *Worker
	inner  agentreader.SessionRunner
}

func (r decoratedSessionRunner) Run(ctx context.Context, reader agentreader.Reader) error {
	return r.inner.Run(ctx, r.worker.decorateReader(reader))
}

func (worker *Worker) coreTopology(source agentlink.TopologySnapshot) agentlink.TopologySnapshot {
	policy := worker.config.ReaderSharePolicy
	if policy == nil || len(source.Readers) == 0 {
		return source
	}
	filtered := make([]agentlink.ReaderFact, 0, len(source.Readers))
	for _, r := range source.Readers {
		if !policy.AllowCoreShare(r.ReaderName) {
			continue
		}
		if err := policy.WillPublishSharedReader(r); err != nil {
			// Fail closed: never publish a shared reader to Core before
			// shared_active ownership persistence succeeds.
			continue
		}
		filtered = append(filtered, r)
	}
	source.Readers = filtered
	return source
}

func (worker *Worker) coreShareAllowedForGeneration(manager *agentsim.Manager, generation string) bool {
	policy := worker.config.ReaderSharePolicy
	if policy == nil {
		return true
	}
	if manager == nil || generation == "" {
		return false
	}
	for _, s := range manager.Sessions() {
		if s.SessionGeneration == generation {
			return policy.AllowCoreShare(s.ReaderName)
		}
	}
	return false
}

// coreSharedSIMGate wraps *agentsim.Manager on the Core-facing agentlink.Client
// so Core can never invoke eSIM or readback commands on a reader in local mode.
type coreSharedSIMGate struct {
	worker  *Worker
	manager *agentsim.Manager
}

func (g coreSharedSIMGate) ExecuteEUICCProfile(ctx context.Context, req agentlink.EUICCProfileRequest) agentlink.EUICCProfileResponse {
	if !g.worker.coreShareAllowedForGeneration(g.manager, req.SessionGeneration) {
		return agentlink.EUICCProfileResponse{
			OperationID: req.OperationID, SessionGeneration: req.SessionGeneration,
			EID: req.EID, ICCID: req.ICCID, Action: req.Action,
			Failure: &agentlink.RemoteError{Kind: "conflict", Code: "card_session_replaced"},
		}
	}
	return g.manager.ExecuteEUICCProfile(ctx, req)
}

func (g coreSharedSIMGate) ExecuteEUICCDownload(ctx context.Context, req agentlink.EUICCDownloadRequest) agentlink.EUICCDownloadResponse {
	if !g.worker.coreShareAllowedForGeneration(g.manager, req.SessionGeneration) {
		return agentlink.EUICCDownloadResponse{
			OperationID: req.OperationID, SessionGeneration: req.SessionGeneration,
			EID: req.EID, Action: req.Action,
			Failure: &agentlink.RemoteError{Kind: "conflict", Code: "card_session_replaced"},
		}
	}
	return g.manager.ExecuteEUICCDownload(ctx, req)
}

func (g coreSharedSIMGate) ExecuteEUICCDiscovery(ctx context.Context, req agentlink.EUICCDiscoveryRequest) agentlink.EUICCDiscoveryResponse {
	if !g.worker.coreShareAllowedForGeneration(g.manager, req.SessionGeneration) {
		return agentlink.EUICCDiscoveryResponse{
			OperationID: req.OperationID, SessionGeneration: req.SessionGeneration, EID: req.EID,
			Failure: &agentlink.RemoteError{Kind: "conflict", Code: "card_session_replaced"},
		}
	}
	return g.manager.ExecuteEUICCDiscovery(ctx, req)
}

func (g coreSharedSIMGate) ExecuteEUICCNotification(ctx context.Context, req agentlink.EUICCNotificationRequest) agentlink.EUICCNotificationResponse {
	if !g.worker.coreShareAllowedForGeneration(g.manager, req.SessionGeneration) {
		return agentlink.EUICCNotificationResponse{
			OperationID: req.OperationID, SessionGeneration: req.SessionGeneration, EID: req.EID,
			Failure: &agentlink.RemoteError{Kind: "conflict", Code: "card_session_replaced"},
		}
	}
	return g.manager.ExecuteEUICCNotification(ctx, req)
}

func (g coreSharedSIMGate) ReadReader(ctx context.Context, req agentlink.ReaderReadbackRequest) agentlink.ReaderReadbackResponse {
	if !g.worker.coreShareAllowedForGeneration(g.manager, req.SIMSessionGeneration) {
		return agentlink.ReaderReadbackResponse{
			Scope: req.Scope, OperationID: req.OperationID, ProcessGeneration: req.ProcessGeneration,
			ReaderName: req.ReaderName, CardID: req.CardID, SIMSessionGeneration: req.SIMSessionGeneration,
			State: "failed", ErrorCode: "reader_readback_identity_stale",
		}
	}
	return g.manager.ReadReader(ctx, req)
}

func (g coreSharedSIMGate) SupportsReaderSIMIdentity() bool {
	return g.manager.SupportsReaderSIMIdentity()
}
