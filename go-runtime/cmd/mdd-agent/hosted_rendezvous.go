package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	hostedRegisterPath   = "/v1/local/hosted/register"
	hostedReportPath     = "/v1/local/hosted/report"
	hostedReceivePath    = "/v1/local/hosted/receive"
	hostedCompletePath   = "/v1/local/hosted/complete"
	hostedEventPath      = "/v1/local/hosted/event"
	hostedSignalSendPath = "/v1/local/hosted/signal"
	hostedDetachPath     = "/v1/local/hosted/detach"

	defaultHostedAttachmentTTL       = 25 * time.Second
	defaultHostedReceiveWait         = 10 * time.Second
	maxHostedReceiveWait             = 15 * time.Second
	minHostedReceiveWait             = 100 * time.Millisecond
	defaultHostedReceiveSlotCapacity = 8
	maxHostedPendingEvents           = 256
	maxHostedRetainedAcks            = 512
	maxHostedEventsPerRequest        = 64
	maxHostedSignalQueue             = 64
	maxHostedOutboundSignals         = 64
)

func isHostedReceivePath(path string) bool {
	return path == hostedReceivePath
}

func isHostedRendezvousPath(path string) bool {
	switch path {
	case hostedRegisterPath, hostedReportPath, hostedReceivePath, hostedCompletePath, hostedEventPath, hostedSignalSendPath, hostedDetachPath:
		return true
	default:
		return false
	}
}

// --- Strict Named-Pipe Rendezvous DTOs (zero Agent tokens or pipe secrets) ---

type localHostedRegisterRequest struct {
	RuntimeID         string `json:"runtime_id"`
	PublishLocalLines bool   `json:"publish_local_lines"`
	HostLabel         string `json:"host_label,omitempty"`
}

type localHostedRegisterResponse struct {
	OK                bool                     `json:"ok"`
	AttachmentID      string                   `json:"attachment_id"`
	AgentID           string                   `json:"agent_id"`
	ProcessGeneration string                   `json:"process_generation,omitempty"`
	ServiceSession    string                   `json:"service_session,omitempty"`
	PollTimeoutMS     int                      `json:"poll_timeout_ms"`
	LastAck           *agentlink.HostedLineAck `json:"last_ack,omitempty"`
}

type localHostedReportRequest struct {
	RuntimeID           string                     `json:"runtime_id"`
	AttachmentID        string                     `json:"attachment_id"`
	PublishLocalLines   bool                       `json:"publish_local_lines"`
	PublicationRevision uint64                     `json:"publication_revision"`
	Lines               []agentlink.HostedLineFact `json:"lines"`
}

type localHostedEventAckItem struct {
	OriginEventID string `json:"origin_event_id"`
	Accepted      bool   `json:"accepted"`
	Duplicate     bool   `json:"duplicate,omitempty"`
	Retryable     bool   `json:"retryable,omitempty"`
	Code          string `json:"code,omitempty"`
	CoreMessageID string `json:"core_message_id,omitempty"`
}

type localHostedReportResponse struct {
	OK                  bool                      `json:"ok"`
	AgentID             string                    `json:"agent_id"`
	ProcessGeneration   string                    `json:"process_generation,omitempty"`
	PublicationRevision uint64                    `json:"publication_revision"`
	CoreConnected       bool                      `json:"core_connected"`
	LastAck             *agentlink.HostedLineAck  `json:"last_ack,omitempty"`
	EventAcks           []localHostedEventAckItem `json:"event_acks,omitempty"`
}

type localHostedReceiveRequest struct {
	RuntimeID    string `json:"runtime_id"`
	AttachmentID string `json:"attachment_id"`
	WaitMS       int    `json:"wait_ms,omitempty"`
}

type localHostedReceiveResponse struct {
	OK                bool                          `json:"ok"`
	Pending           bool                          `json:"pending"`
	DispatchID        string                        `json:"dispatch_id,omitempty"`
	Request           *agentlink.TelephonyRequest   `json:"request,omitempty"`
	MediaPipe         *localHostedMediaPipeOffer    `json:"media_pipe,omitempty"`
	MediaSignal       *agentlink.MediaSignalMessage `json:"media_signal,omitempty"`
	AgentID           string                        `json:"agent_id,omitempty"`
	ProcessGeneration string                        `json:"process_generation,omitempty"`
	LastAck           *agentlink.HostedLineAck      `json:"last_ack,omitempty"`
	EventAcks         []localHostedEventAckItem     `json:"event_acks,omitempty"`
}

type localHostedSignalRequest struct {
	RuntimeID    string                       `json:"runtime_id"`
	AttachmentID string                       `json:"attachment_id"`
	Signal       agentlink.MediaSignalMessage `json:"signal"`
}

type localHostedSignalResponse struct {
	OK bool `json:"ok"`
}

type localHostedCompleteRequest struct {
	RuntimeID    string                      `json:"runtime_id"`
	AttachmentID string                      `json:"attachment_id"`
	DispatchID   string                      `json:"dispatch_id"`
	Response     agentlink.TelephonyResponse `json:"response"`
}

type localHostedCompleteResponse struct {
	OK bool `json:"ok"`
}

type localHostedEventRequest struct {
	RuntimeID    string                     `json:"runtime_id"`
	AttachmentID string                     `json:"attachment_id"`
	Events       []agentlink.TelephonyEvent `json:"events"`
}

type localHostedEventResponse struct {
	OK                bool                      `json:"ok"`
	AgentID           string                    `json:"agent_id"`
	ProcessGeneration string                    `json:"process_generation,omitempty"`
	AcceptedCount     int                       `json:"accepted_count"`
	EventAcks         []localHostedEventAckItem `json:"event_acks,omitempty"`
}

type localHostedDetachRequest struct {
	RuntimeID    string `json:"runtime_id"`
	AttachmentID string `json:"attachment_id"`
}

type localHostedDetachResponse struct {
	OK bool `json:"ok"`
}

// --- Process-wide Registry linking Session-0 worker and localManagementHandler ---

var hostedRendezvousRegistry = struct {
	mu    sync.Mutex
	items map[string]*hostedRendezvousHub
}{
	items: make(map[string]*hostedRendezvousHub),
}

func normalizeHostedHubKey(configPath string) string {
	trimmed := strings.TrimSpace(configPath)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(filepath.Clean(trimmed))
}

func registerHostedRendezvousHub(configPath string, hub *hostedRendezvousHub) {
	key := normalizeHostedHubKey(configPath)
	if key == "" || hub == nil {
		return
	}
	hostedRendezvousRegistry.mu.Lock()
	hostedRendezvousRegistry.items[key] = hub
	hostedRendezvousRegistry.mu.Unlock()
}

func lookupHostedRendezvousHub(configPath string) *hostedRendezvousHub {
	key := normalizeHostedHubKey(configPath)
	if key == "" {
		return nil
	}
	hostedRendezvousRegistry.mu.Lock()
	defer hostedRendezvousRegistry.mu.Unlock()
	return hostedRendezvousRegistry.items[key]
}

// --- Session-0 Hosted Rendezvous Hub ---

type hostedAttachmentBinding struct {
	CallerSID         string
	GrantRevision     string
	ServiceSession    string
	RuntimeID         string
	AttachmentID      string
	HostLabel         string
	PublishLocalLines bool
	LastSeenAt        time.Time
	Lines             []agentlink.HostedLineFact
	RuntimeIDs        map[string]struct{}

	highQueue   []*hostedPendingDispatch
	queue       []*hostedPendingDispatch
	signalQueue []agentlink.MediaSignalMessage
	inFlight    map[string]*hostedPendingDispatch
	notify      chan struct{}
	closed      chan struct{}
}

func (a *hostedAttachmentBinding) matches(caller localManagementCaller, runtimeID, attachmentID string) bool {
	if a == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(a.CallerSID), strings.TrimSpace(caller.UserSID)) {
		return false
	}
	if strings.TrimSpace(a.GrantRevision) != strings.TrimSpace(caller.GrantRevision) {
		return false
	}
	if strings.TrimSpace(a.ServiceSession) != strings.TrimSpace(caller.ServiceSession) {
		return false
	}
	if strings.TrimSpace(a.RuntimeID) != strings.TrimSpace(runtimeID) {
		return false
	}
	if strings.TrimSpace(a.AttachmentID) != strings.TrimSpace(attachmentID) {
		return false
	}
	return true
}

func (a *hostedAttachmentBinding) signalLocked() {
	if a.notify == nil {
		return
	}
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

type hostedPendingDispatch struct {
	dispatchID string
	request    agentlink.TelephonyRequest
	mediaPipe  *localHostedMediaPipeOffer
	delivered  bool
	respCh     chan agentlink.TelephonyResponse
}

func isHighPriorityHostedAction(action agentlink.TelephonyAction) bool {
	switch action {
	case agentlink.TelephonyRenewLease, agentlink.TelephonyHangup, agentlink.TelephonyStopMedia, agentlink.TelephonyObserveStatus:
		return true
	default:
		return false
	}
}

func isUncertainHostedAction(action agentlink.TelephonyAction) bool {
	return action == agentlink.TelephonySendSMS || action == agentlink.TelephonyDial || action == agentlink.TelephonyAnswer
}

// hostedRendezvousHub runs inside the Session-0 mdd-agent service and bridges
// the interactive desktop GUI over the management pipe into the worker's sole
// /v1/agent/ws connection via agentlink's HostedLineSource,
// HostedTelephonyExecutor, and HostedTelephonyEventSource interfaces.
type hostedRendezvousHub struct {
	mu sync.Mutex

	agentID           string
	processGeneration string
	attachmentTTL     time.Duration
	nowFn             func() time.Time
	mediaMgr          *hostedSessionMediaManager

	active          *hostedAttachmentBinding
	hadPublished    bool
	pendingWithdraw bool
	pubRevision     uint64
	lastAck         *agentlink.HostedLineAck

	lineWake        chan struct{}
	eventWake       chan struct{}
	outboundSignals chan agentlink.MediaSignalMessage

	pendingEvents map[string]agentlink.TelephonyEvent
	eventOrder    []string
	ackedEvents   map[string]localHostedEventAckItem
	ackOrder      []string
}

func newHostedRendezvousHub(agentID string) *hostedRendezvousHub {
	return &hostedRendezvousHub{
		agentID:         strings.TrimSpace(agentID),
		attachmentTTL:   defaultHostedAttachmentTTL,
		nowFn:           func() time.Time { return time.Now().UTC() },
		lineWake:        make(chan struct{}, 1),
		eventWake:       make(chan struct{}, 1),
		outboundSignals: make(chan agentlink.MediaSignalMessage, maxHostedOutboundSignals),
		pendingEvents:   make(map[string]agentlink.TelephonyEvent),
		ackedEvents:     make(map[string]localHostedEventAckItem),
	}
}

func (h *hostedRendezvousHub) SetSessionMediaManager(mgr *hostedSessionMediaManager) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.mediaMgr = mgr
	h.mu.Unlock()
}

func (h *hostedRendezvousHub) now() time.Time {
	if h != nil && h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

func newHostedRandomToken(prefix string) string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return prefix + "-" + hex.EncodeToString(raw[:])
}

func (h *hostedRendezvousHub) wakeLinesLocked() {
	select {
	case h.lineWake <- struct{}{}:
	default:
	}
}

func (h *hostedRendezvousHub) wakeEventsLocked() {
	select {
	case h.eventWake <- struct{}{}:
	default:
	}
}

func (h *hostedRendezvousHub) expireStaleLocked(now time.Time) {
	if h.active == nil {
		return
	}
	ttl := h.attachmentTTL
	if ttl <= 0 {
		ttl = defaultHostedAttachmentTTL
	}
	if !h.active.LastSeenAt.IsZero() && now.Sub(h.active.LastSeenAt) > ttl {
		h.teardownActiveLocked("host_offline", true)
	}
}

func (h *hostedRendezvousHub) teardownActiveLocked(reasonCode string, triggerWithdraw bool) {
	att := h.active
	if att == nil {
		return
	}
	h.active = nil
	if att.closed != nil {
		select {
		case <-att.closed:
		default:
			close(att.closed)
		}
	}
	for _, item := range att.highQueue {
		h.deliverDispatchFailureLocked(item, "not_ready", reasonCode, false)
	}
	att.highQueue = nil
	for _, item := range att.queue {
		h.deliverDispatchFailureLocked(item, "not_ready", reasonCode, false)
	}
	att.queue = nil
	att.signalQueue = nil
	for id, item := range att.inFlight {
		code := reasonCode
		kind := "not_ready"
		if item.delivered && isUncertainHostedAction(item.request.Action) {
			kind = "transport"
			code = "host_dispatch_uncertain"
		}
		h.deliverDispatchFailureLocked(item, kind, code, false)
		delete(att.inFlight, id)
	}
	if h.mediaMgr != nil {
		go h.mediaMgr.CloseAll()
	}
	if triggerWithdraw && h.hadPublished {
		h.pubRevision++
		h.pendingWithdraw = true
		h.wakeLinesLocked()
	}
}

func (h *hostedRendezvousHub) deliverDispatchFailureLocked(item *hostedPendingDispatch, kind, code string, retryable bool) {
	if item == nil || item.respCh == nil {
		return
	}
	resp := agentlink.TelephonyResponse{
		SchemaVersion: agentlink.SchemaVersion,
		OperationID:   item.request.OperationID,
		Action:        item.request.Action,
		LineID:        item.request.LineID,
		CardID:        item.request.CardID,
		Fence:         item.request.Fence,
		Accepted:      false,
		Failure: &agentlink.RemoteError{
			Kind:      kind,
			Code:      code,
			Retryable: retryable,
		},
	}
	select {
	case item.respCh <- resp:
	default:
	}
}

func (h *hostedRendezvousHub) DetachAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.teardownActiveLocked("host_offline", true)
	h.mu.Unlock()
}

// --- agentlink.HostedLineSource ---

func (h *hostedRendezvousHub) HostedLineSnapshot(processGeneration string) (agentlink.HostedLineReport, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.now()
	if pg := strings.TrimSpace(processGeneration); pg != "" {
		if h.processGeneration != pg {
			h.processGeneration = pg
			if h.active != nil {
				h.active.signalLocked()
			}
		}
	}
	h.expireStaleLocked(now)

	pg := h.processGeneration
	if pg == "" {
		return agentlink.HostedLineReport{}, false
	}

	if h.active != nil && h.active.PublishLocalLines && len(h.active.Lines) > 0 {
		if h.pubRevision == 0 {
			h.pubRevision = 1
		}
		lines := make([]agentlink.HostedLineFact, len(h.active.Lines))
		copy(lines, h.active.Lines)
		for i := range lines {
			if lines[i].PublicationRevision == 0 {
				lines[i].PublicationRevision = h.pubRevision
			}
		}
		h.hadPublished = true
		h.pendingWithdraw = false
		return agentlink.HostedLineReport{
			SchemaVersion:       agentlink.SchemaVersion,
			ProcessGeneration:   pg,
			PublicationRevision: h.pubRevision,
			Lines:               lines,
		}, true
	}

	if h.pendingWithdraw {
		if h.pubRevision == 0 {
			h.pubRevision = 1
		}
		h.pendingWithdraw = false
		h.hadPublished = false
		return agentlink.HostedLineReport{
			SchemaVersion:       agentlink.SchemaVersion,
			ProcessGeneration:   pg,
			PublicationRevision: h.pubRevision,
			Lines:               []agentlink.HostedLineFact{},
		}, true
	}

	return agentlink.HostedLineReport{}, false
}

func (h *hostedRendezvousHub) HostedLineWake() <-chan struct{} {
	return h.lineWake
}

func (h *hostedRendezvousHub) HandleHostedLineAck(ack agentlink.HostedLineAck) {
	h.mu.Lock()
	cp := ack
	if len(ack.Lines) > 0 {
		cp.Lines = append([]agentlink.HostedLineAckItem(nil), ack.Lines...)
	}
	h.lastAck = &cp
	if h.active != nil {
		h.active.signalLocked()
	}
	h.mu.Unlock()
}

// --- agentlink.HostedTelephonyExecutor ---

func (h *hostedRendezvousHub) ExecuteTelephony(ctx context.Context, req agentlink.TelephonyRequest) agentlink.TelephonyResponse {
	fail := func(kind, code string) agentlink.TelephonyResponse {
		return agentlink.TelephonyResponse{
			SchemaVersion: agentlink.SchemaVersion,
			OperationID:   req.OperationID,
			Action:        req.Action,
			LineID:        req.LineID,
			CardID:        req.CardID,
			Fence:         req.Fence,
			Accepted:      false,
			Failure: &agentlink.RemoteError{
				Kind:      kind,
				Code:      code,
				Retryable: false,
			},
		}
	}

	h.mu.Lock()
	now := h.now()
	h.expireStaleLocked(now)
	att := h.active
	mediaMgr := h.mediaMgr
	livePG := h.processGeneration
	if att == nil || !att.PublishLocalLines {
		h.mu.Unlock()
		return fail("not_ready", "host_offline")
	}
	if h.agentID != "" && req.Fence.AgentID != h.agentID {
		h.mu.Unlock()
		return fail("conflict", "generation_mismatch")
	}
	if h.processGeneration != "" && req.Fence.ProcessGeneration != h.processGeneration {
		h.mu.Unlock()
		return fail("conflict", "generation_mismatch")
	}
	if _, ownsRuntime := att.RuntimeIDs[req.Fence.RuntimeID]; !ownsRuntime {
		h.mu.Unlock()
		return fail("conflict", "generation_mismatch")
	}
	callerSID := att.CallerSID
	h.mu.Unlock()

	// Session-0 media orchestration strictly keeps Agent Bearer and Core
	// X-MDD-Media-Token inside Session-0; interactive host receives ONLY the
	// per-call secured binary PCM named-pipe offer.
	forwardReq := req
	var pipeOffer *localHostedMediaPipeOffer
	var prepPipe *preparedSessionPipe
	origMediaToken := req.MediaToken

	switch req.Action {
	case agentlink.TelephonyPrepareMedia:
		if mediaMgr == nil {
			return fail("not_ready", "hosted_media_manager_unavailable")
		}
		var offer localHostedMediaPipeOffer
		var err error
		prepPipe, offer, err = mediaMgr.StartPreparePipe(req, callerSID)
		if err != nil {
			return fail("not_ready", "hosted_pcm_pipe_listen_failed")
		}
		pipeOffer = &offer
		// NEVER forward Core's private media_token across the local named pipe!
		forwardReq.MediaToken = ""

	case agentlink.TelephonyDial, agentlink.TelephonyAnswer:
		if mediaMgr != nil && req.MediaSessionID != "" {
			if err := mediaMgr.FlushForLiveCall(req.MediaSessionID, req.CallID); err != nil {
				return fail("not_ready", "hosted_media_not_prepared")
			}
		}

	case agentlink.TelephonyStopMedia:
		if mediaMgr != nil {
			mediaMgr.StopSession(req.MediaSessionID, req.CallID)
		}
	}

	dispatch := &hostedPendingDispatch{
		dispatchID: newHostedRandomToken("disp"),
		request:    forwardReq,
		mediaPipe:  pipeOffer,
		respCh:     make(chan agentlink.TelephonyResponse, 1),
	}

	h.mu.Lock()
	if h.active != att || !att.PublishLocalLines {
		h.mu.Unlock()
		if prepPipe != nil {
			prepPipe.Abort()
		}
		return fail("not_ready", "host_offline")
	}
	if isHighPriorityHostedAction(req.Action) {
		att.highQueue = append(att.highQueue, dispatch)
	} else {
		att.queue = append(att.queue, dispatch)
	}
	if att.inFlight == nil {
		att.inFlight = make(map[string]*hostedPendingDispatch)
	}
	att.inFlight[dispatch.dispatchID] = dispatch
	att.signalLocked()
	h.mu.Unlock()

	select {
	case resp := <-dispatch.respCh:
		if resp.SchemaVersion == 0 {
			resp.SchemaVersion = agentlink.SchemaVersion
		}
		switch req.Action {
		case agentlink.TelephonyPrepareMedia:
			if !resp.Accepted {
				if prepPipe != nil {
					prepPipe.Abort()
				}
				return resp
			}
			pg := firstNonEmptyHosted(livePG, req.Fence.ProcessGeneration)
			if err := mediaMgr.CompletePrepare(ctx, prepPipe, pg, origMediaToken, req.CanaryChallenge); err != nil {
				mediaMgr.StopSession(req.MediaSessionID, req.CallID)
				return fail("transport", "hosted_agent_media_attach_failed")
			}
		case agentlink.TelephonyDial, agentlink.TelephonyAnswer:
			if !resp.Accepted && resp.CallPhase != "ending_unknown" && mediaMgr != nil {
				mediaMgr.StopSession(req.MediaSessionID, req.CallID)
			}
		case agentlink.TelephonyHangup, agentlink.TelephonyReject:
			if mediaMgr != nil {
				mediaMgr.StopSession(req.MediaSessionID, req.CallID)
			}
		}
		return resp
	case <-ctx.Done():
		if prepPipe != nil {
			prepPipe.Abort()
		}
		h.mu.Lock()
		wasDelivered := dispatch.delivered
		if h.active == att {
			delete(att.inFlight, dispatch.dispatchID)
			for i, q := range att.highQueue {
				if q == dispatch {
					att.highQueue = append(att.highQueue[:i], att.highQueue[i+1:]...)
					break
				}
			}
			for i, q := range att.queue {
				if q == dispatch {
					att.queue = append(att.queue[:i], att.queue[i+1:]...)
					break
				}
			}
		}
		h.mu.Unlock()
		if wasDelivered && isUncertainHostedAction(req.Action) {
			return fail("transport", "host_dispatch_uncertain")
		}
		return fail("not_ready", "host_offline")
	}
}

// --- agentlink.HostedTelephonyEventSource ---

func (h *hostedRendezvousHub) PendingTelephonyEvents(_ time.Time, limit int) ([]agentlink.TelephonyEvent, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if limit <= 0 {
		limit = 64
	}
	out := make([]agentlink.TelephonyEvent, 0, min(limit, len(h.eventOrder)))
	for _, id := range h.eventOrder {
		ev, ok := h.pendingEvents[id]
		if !ok {
			continue
		}
		if h.processGeneration != "" && ev.Fence.ProcessGeneration != h.processGeneration {
			ev.Fence.ProcessGeneration = h.processGeneration
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (h *hostedRendezvousHub) AckTelephonyEvent(originEventID, coreMessageID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removePendingEventLocked(originEventID)
	h.recordEventAckLocked(localHostedEventAckItem{
		OriginEventID: originEventID,
		Accepted:      true,
		CoreMessageID: coreMessageID,
	})
	if h.active != nil {
		h.active.signalLocked()
	}
	return nil
}

func (h *hostedRendezvousHub) RejectTelephonyEvent(originEventID, code string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removePendingEventLocked(originEventID)
	h.recordEventAckLocked(localHostedEventAckItem{
		OriginEventID: originEventID,
		Accepted:      false,
		Retryable:     false,
		Code:          code,
	})
	if h.active != nil {
		h.active.signalLocked()
	}
	return nil
}

func (h *hostedRendezvousHub) TelephonyEventWake() <-chan struct{} {
	return h.eventWake
}

// --- agentlink.MediaSignalHandler (webrtc-media-v1) ---

// HandleMediaSignal accepts a validated Core -> Agent WebRTC media_signal
// frame and queues it at LOW priority behind renew_lease/hangup/control
// dispatches for delivery over the authenticated local management pipe.
// Only call-scoped signaling/TURN metadata crosses the pipe (zero Agent
// Bearer tokens or static secrets).
func (h *hostedRendezvousHub) HandleMediaSignal(_ context.Context, sig agentlink.MediaSignalMessage) {
	if h == nil || sig.Validate() != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.now()
	h.expireStaleLocked(now)
	att := h.active
	if att == nil || !att.PublishLocalLines {
		return
	}
	if h.agentID != "" && sig.Fence.AgentID != h.agentID {
		return
	}
	if h.processGeneration != "" && sig.Fence.ProcessGeneration != h.processGeneration {
		return
	}
	if _, ownsRuntime := att.RuntimeIDs[sig.Fence.RuntimeID]; !ownsRuntime {
		return
	}
	if len(att.signalQueue) >= maxHostedSignalQueue {
		// Low-priority backpressure: evict oldest ice_candidate first so
		// control/SDP/terminate signals are preserved.
		evicted := false
		for i, existing := range att.signalQueue {
			if existing.Kind == agentlink.MediaSignalICECandidate {
				att.signalQueue = append(att.signalQueue[:i], att.signalQueue[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			att.signalQueue = att.signalQueue[1:]
		}
	}
	att.signalQueue = append(att.signalQueue, sig)
	att.signalLocked()
}

// OutboundMediaSignals returns the channel drained by agentlink.Client to
// forward interactive host-originated WebRTC signals to Core over /v1/agent/ws.
func (h *hostedRendezvousHub) OutboundMediaSignals() <-chan agentlink.MediaSignalMessage {
	if h == nil {
		return nil
	}
	return h.outboundSignals
}

func (h *hostedRendezvousHub) removePendingEventLocked(originEventID string) {
	if _, ok := h.pendingEvents[originEventID]; !ok {
		return
	}
	delete(h.pendingEvents, originEventID)
	for i, id := range h.eventOrder {
		if id == originEventID {
			h.eventOrder = append(h.eventOrder[:i], h.eventOrder[i+1:]...)
			break
		}
	}
}

func (h *hostedRendezvousHub) recordEventAckLocked(item localHostedEventAckItem) {
	if item.OriginEventID == "" {
		return
	}
	if _, exists := h.ackedEvents[item.OriginEventID]; !exists {
		h.ackOrder = append(h.ackOrder, item.OriginEventID)
	}
	h.ackedEvents[item.OriginEventID] = item
	for len(h.ackOrder) > maxHostedRetainedAcks {
		oldest := h.ackOrder[0]
		h.ackOrder = h.ackOrder[1:]
		delete(h.ackedEvents, oldest)
	}
}

func (h *hostedRendezvousHub) snapshotEventAcksLocked() []localHostedEventAckItem {
	if len(h.ackOrder) == 0 {
		return nil
	}
	out := make([]localHostedEventAckItem, 0, len(h.ackOrder))
	for _, id := range h.ackOrder {
		if ack, ok := h.ackedEvents[id]; ok {
			out = append(out, ack)
		}
	}
	return out
}

func (h *hostedRendezvousHub) copyLastAckLocked() *agentlink.HostedLineAck {
	if h.lastAck == nil {
		return nil
	}
	cp := *h.lastAck
	if len(h.lastAck.Lines) > 0 {
		cp.Lines = append([]agentlink.HostedLineAckItem(nil), h.lastAck.Lines...)
	}
	return &cp
}

// --- Named Pipe HTTP Endpoint Implementations ---

func (handler *localManagementHandler) getHostedHub() *hostedRendezvousHub {
	if handler.ops.hostedHub != nil {
		return handler.ops.hostedHub
	}
	return lookupHostedRendezvousHub(handler.settings.configPath)
}

func (handler *localManagementHandler) serveHostedRendezvousEndpoint(ctx context.Context, w http.ResponseWriter, r *http.Request, caller localManagementCaller, hasCaller bool) bool {
	if !isHostedRendezvousPath(r.URL.Path) {
		return false
	}
	if r.Method != http.MethodPost {
		managementPreDispatchError(w, http.StatusNotFound, "management_operation_unsupported")
		return true
	}
	// Strictly require HardwareControl or elevated Administrator.
	// ConnectionAuthority-only delegates are ALWAYS rejected pre-dispatch.
	if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
		return true
	}
	hub := handler.getHostedHub()
	if hub == nil {
		managementPreDispatchError(w, http.StatusServiceUnavailable, "hosted_rendezvous_unavailable")
		return true
	}

	switch r.URL.Path {
	case hostedRegisterPath:
		var req localHostedRegisterRequest
		if !decodeStrictJSONBody(w, r.Body, 8192, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_request")
			return true
		}
		req.RuntimeID = strings.TrimSpace(req.RuntimeID)
		if !telephony.IsValidIdentifier(req.RuntimeID) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_runtime_id")
			return true
		}
		if !req.PublishLocalLines {
			managementPreDispatchError(w, http.StatusForbidden, "hosted_publish_disabled")
			return true
		}
		hub.mu.Lock()
		now := hub.now()
		hub.expireStaleLocked(now)
		// Supersede any existing attachment cleanly (withdrawing stale lines if any).
		if hub.active != nil {
			hub.teardownActiveLocked("host_offline", false)
		}
		attID := newHostedRandomToken("att")
		binding := &hostedAttachmentBinding{
			CallerSID:         strings.TrimSpace(caller.UserSID),
			GrantRevision:     strings.TrimSpace(caller.GrantRevision),
			ServiceSession:    strings.TrimSpace(caller.ServiceSession),
			RuntimeID:         req.RuntimeID,
			AttachmentID:      attID,
			HostLabel:         strings.TrimSpace(req.HostLabel),
			PublishLocalLines: true,
			LastSeenAt:        now,
			RuntimeIDs:        make(map[string]struct{}),
			inFlight:          make(map[string]*hostedPendingDispatch),
			notify:            make(chan struct{}, 1),
			closed:            make(chan struct{}),
		}
		hub.active = binding
		resp := localHostedRegisterResponse{
			OK:                true,
			AttachmentID:      attID,
			AgentID:           firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID),
			ProcessGeneration: hub.processGeneration,
			ServiceSession:    binding.ServiceSession,
			PollTimeoutMS:     int(defaultHostedReceiveWait / time.Millisecond),
			LastAck:           hub.copyLastAckLocked(),
		}
		hub.mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case hostedReportPath:
		var req localHostedReportRequest
		if !decodeStrictJSONBody(w, r.Body, 256<<10, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_request")
			return true
		}
		if len(req.Lines) > 64 {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_report")
			return true
		}
		if req.PublishLocalLines {
			for _, line := range req.Lines {
				if err := line.Validate(); err != nil {
					managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_line_fact")
					return true
				}
			}
		}
		hub.mu.Lock()
		now := hub.now()
		hub.expireStaleLocked(now)
		if hub.active == nil || !hub.active.matches(caller, req.RuntimeID, req.AttachmentID) {
			hub.mu.Unlock()
			managementPreDispatchError(w, http.StatusConflict, "hosted_attachment_mismatch")
			return true
		}
		hub.active.LastSeenAt = now
		hub.active.PublishLocalLines = req.PublishLocalLines
		rtSet := make(map[string]struct{}, len(req.Lines))
		if req.PublishLocalLines && len(req.Lines) > 0 {
			copied := make([]agentlink.HostedLineFact, len(req.Lines))
			copy(copied, req.Lines)
			for i := range copied {
				rtSet[copied[i].RuntimeID] = struct{}{}
			}
			changed := !hostedLineFactsEqual(hub.active.Lines, copied)
			hub.active.Lines = copied
			hub.active.RuntimeIDs = rtSet
			if req.PublicationRevision > hub.pubRevision {
				hub.pubRevision = req.PublicationRevision
			} else if hub.pubRevision == 0 || changed {
				hub.pubRevision++
			}
			for i := range hub.active.Lines {
				if hub.active.Lines[i].PublicationRevision == 0 {
					hub.active.Lines[i].PublicationRevision = hub.pubRevision
				}
			}
			wasPublished := hub.hadPublished
			hub.hadPublished = true
			hub.pendingWithdraw = false
			if changed || !wasPublished {
				hub.wakeLinesLocked()
			}
		} else {
			hadLines := len(hub.active.Lines) > 0 || hub.hadPublished
			hub.active.Lines = nil
			hub.active.RuntimeIDs = rtSet
			if hadLines {
				hub.pubRevision++
				hub.pendingWithdraw = true
				hub.wakeLinesLocked()
			}
		}
		resp := localHostedReportResponse{
			OK:                  true,
			AgentID:             firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID),
			ProcessGeneration:   hub.processGeneration,
			PublicationRevision: hub.pubRevision,
			CoreConnected:       hub.processGeneration != "",
			LastAck:             hub.copyLastAckLocked(),
			EventAcks:           hub.snapshotEventAcksLocked(),
		}
		hub.mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case hostedReceivePath:
		var req localHostedReceiveRequest
		if !decodeStrictJSONBody(w, r.Body, 8192, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_request")
			return true
		}
		wait := time.Duration(req.WaitMS) * time.Millisecond
		if wait <= 0 {
			wait = defaultHostedReceiveWait
		}
		if wait < minHostedReceiveWait {
			wait = minHostedReceiveWait
		}
		if wait > maxHostedReceiveWait {
			wait = maxHostedReceiveWait
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()

		for {
			hub.mu.Lock()
			now := hub.now()
			hub.expireStaleLocked(now)
			att := hub.active
			if att == nil || !att.matches(caller, req.RuntimeID, req.AttachmentID) {
				hub.mu.Unlock()
				managementPreDispatchError(w, http.StatusConflict, "hosted_attachment_mismatch")
				return true
			}
			att.LastSeenAt = now
			var item *hostedPendingDispatch
			if len(att.highQueue) > 0 {
				item = att.highQueue[0]
				att.highQueue = att.highQueue[1:]
			} else if len(att.queue) > 0 {
				item = att.queue[0]
				att.queue = att.queue[1:]
			}
			if item != nil {
				item.delivered = true
				reqCopy := item.request
				var pipeCopy *localHostedMediaPipeOffer
				if item.mediaPipe != nil {
					cp := *item.mediaPipe
					pipeCopy = &cp
				}
				resp := localHostedReceiveResponse{
					OK:                true,
					Pending:           true,
					DispatchID:        item.dispatchID,
					Request:           &reqCopy,
					MediaPipe:         pipeCopy,
					AgentID:           firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID),
					ProcessGeneration: hub.processGeneration,
					LastAck:           hub.copyLastAckLocked(),
					EventAcks:         hub.snapshotEventAcksLocked(),
				}
				hub.mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
				return true
			}
			if len(att.signalQueue) > 0 {
				sigCopy := att.signalQueue[0]
				att.signalQueue = att.signalQueue[1:]
				resp := localHostedReceiveResponse{
					OK:                true,
					Pending:           true,
					MediaSignal:       &sigCopy,
					AgentID:           firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID),
					ProcessGeneration: hub.processGeneration,
					LastAck:           hub.copyLastAckLocked(),
					EventAcks:         hub.snapshotEventAcksLocked(),
				}
				hub.mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
				return true
			}
			notifyCh := att.notify
			closedCh := att.closed
			hub.mu.Unlock()

			select {
			case <-notifyCh:
				// Check immediately whether a dispatch or media_signal arrived.
				hub.mu.Lock()
				hasDispatch := hub.active == att && (len(att.highQueue) > 0 || len(att.queue) > 0 || len(att.signalQueue) > 0)
				hub.mu.Unlock()
				if hasDispatch {
					continue
				}
				// Re-check authorization before returning idle update.
				if handler.authorizeCaller(caller, hasCaller) != nil {
					managementPreDispatchError(w, http.StatusForbidden, "management_authorization_changed")
					return true
				}
				hub.mu.Lock()
				resp := localHostedReceiveResponse{
					OK:                true,
					Pending:           false,
					AgentID:           firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID),
					ProcessGeneration: hub.processGeneration,
					LastAck:           hub.copyLastAckLocked(),
					EventAcks:         hub.snapshotEventAcksLocked(),
				}
				hub.mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
				return true
			case <-closedCh:
				managementPreDispatchError(w, http.StatusConflict, "hosted_attachment_closed")
				return true
			case <-timer.C:
				hub.mu.Lock()
				if hub.active == att {
					att.LastSeenAt = hub.now()
				}
				resp := localHostedReceiveResponse{
					OK:                true,
					Pending:           false,
					AgentID:           firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID),
					ProcessGeneration: hub.processGeneration,
					LastAck:           hub.copyLastAckLocked(),
					EventAcks:         hub.snapshotEventAcksLocked(),
				}
				hub.mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
				return true
			case <-ctx.Done():
				return true
			}
		}

	case hostedCompletePath:
		var req localHostedCompleteRequest
		if !decodeStrictJSONBody(w, r.Body, 128<<10, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_request")
			return true
		}
		if strings.TrimSpace(req.DispatchID) == "" {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_dispatch_id")
			return true
		}
		hub.mu.Lock()
		now := hub.now()
		hub.expireStaleLocked(now)
		att := hub.active
		if att == nil || !att.matches(caller, req.RuntimeID, req.AttachmentID) {
			hub.mu.Unlock()
			managementPreDispatchError(w, http.StatusConflict, "hosted_attachment_mismatch")
			return true
		}
		att.LastSeenAt = now
		item, ok := att.inFlight[req.DispatchID]
		if !ok || item == nil {
			hub.mu.Unlock()
			managementPreDispatchError(w, http.StatusNotFound, "hosted_dispatch_not_found")
			return true
		}
		delete(att.inFlight, req.DispatchID)
		respCopy := req.Response
		if respCopy.SchemaVersion == 0 {
			respCopy.SchemaVersion = agentlink.SchemaVersion
		}
		select {
		case item.respCh <- respCopy:
		default:
		}
		hub.mu.Unlock()
		_ = json.NewEncoder(w).Encode(localHostedCompleteResponse{OK: true})
		return true

	case hostedEventPath:
		var req localHostedEventRequest
		if !decodeStrictJSONBody(w, r.Body, 256<<10, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_request")
			return true
		}
		if len(req.Events) > maxHostedEventsPerRequest {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_events")
			return true
		}
		hub.mu.Lock()
		now := hub.now()
		hub.expireStaleLocked(now)
		att := hub.active
		if att == nil || !att.matches(caller, req.RuntimeID, req.AttachmentID) {
			hub.mu.Unlock()
			managementPreDispatchError(w, http.StatusConflict, "hosted_attachment_mismatch")
			return true
		}
		att.LastSeenAt = now
		agentID := firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID)
		livePG := hub.processGeneration
		accepted := 0
		for _, ev := range req.Events {
			if ev.SchemaVersion == 0 {
				ev.SchemaVersion = agentlink.SchemaVersion
			}
			if ev.Fence.AgentID == "" {
				ev.Fence.AgentID = agentID
			}
			if ev.Fence.ProcessGeneration == "" && livePG != "" {
				ev.Fence.ProcessGeneration = livePG
			}
			if ev.Fence.PublicationRevision == 0 {
				if hub.pubRevision > 0 {
					ev.Fence.PublicationRevision = hub.pubRevision
				} else {
					ev.Fence.PublicationRevision = 1
				}
			}
			if err := ev.Validate(); err != nil {
				hub.mu.Unlock()
				managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_event")
				return true
			}
			// If already ACKed by Core, skip re-enqueue; caller receives the ack in EventAcks.
			if ack, alreadyAcked := hub.ackedEvents[ev.OriginEventID]; alreadyAcked && ack.Accepted {
				accepted++
				continue
			}
			if _, exists := hub.pendingEvents[ev.OriginEventID]; !exists {
				if len(hub.pendingEvents) >= maxHostedPendingEvents {
					hub.mu.Unlock()
					managementPreDispatchError(w, http.StatusTooManyRequests, "hosted_event_queue_full")
					return true
				}
				hub.eventOrder = append(hub.eventOrder, ev.OriginEventID)
			}
			hub.pendingEvents[ev.OriginEventID] = ev
			accepted++
		}
		if accepted > 0 {
			hub.wakeEventsLocked()
		}
		resp := localHostedEventResponse{
			OK:                true,
			AgentID:           agentID,
			ProcessGeneration: livePG,
			AcceptedCount:     accepted,
			EventAcks:         hub.snapshotEventAcksLocked(),
		}
		hub.mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case hostedSignalSendPath:
		var req localHostedSignalRequest
		if !decodeStrictJSONBody(w, r.Body, 128<<10, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_request")
			return true
		}
		hub.mu.Lock()
		now := hub.now()
		hub.expireStaleLocked(now)
		att := hub.active
		if att == nil || !att.matches(caller, req.RuntimeID, req.AttachmentID) {
			hub.mu.Unlock()
			managementPreDispatchError(w, http.StatusConflict, "hosted_attachment_mismatch")
			return true
		}
		att.LastSeenAt = now
		sig := req.Signal
		if sig.SchemaVersion == 0 {
			sig.SchemaVersion = agentlink.SchemaVersion
		}
		if sig.Fence.AgentID == "" {
			sig.Fence.AgentID = firstNonEmptyHosted(hub.agentID, handler.settings.Agent.ID)
		}
		if sig.Fence.ProcessGeneration == "" && hub.processGeneration != "" {
			sig.Fence.ProcessGeneration = hub.processGeneration
		}
		if sig.Fence.PublicationRevision == 0 {
			if hub.pubRevision > 0 {
				sig.Fence.PublicationRevision = hub.pubRevision
			} else {
				sig.Fence.PublicationRevision = 1
			}
		}
		outCh := hub.outboundSignals
		hub.mu.Unlock()

		if sig.EndpointRole != "host" || sig.Validate() != nil {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_signal")
			return true
		}
		select {
		case outCh <- sig:
		default:
			managementPreDispatchError(w, http.StatusTooManyRequests, "hosted_signal_queue_full")
			return true
		}
		_ = json.NewEncoder(w).Encode(localHostedSignalResponse{OK: true})
		return true

	case hostedDetachPath:
		var req localHostedDetachRequest
		if !decodeStrictJSONBody(w, r.Body, 8192, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_hosted_request")
			return true
		}
		hub.mu.Lock()
		if hub.active != nil && hub.active.matches(caller, req.RuntimeID, req.AttachmentID) {
			hub.teardownActiveLocked("host_offline", true)
		}
		hub.mu.Unlock()
		_ = json.NewEncoder(w).Encode(localHostedDetachResponse{OK: true})
		return true
	}

	return false
}

func hostedLineFactsEqual(a, b []agentlink.HostedLineFact) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		x.PublicationRevision = 0
		y.PublicationRevision = 0
		if x != y {
			return false
		}
	}
	return true
}

func firstNonEmptyHosted(values ...string) string {
	for _, v := range values {
		if clean := strings.TrimSpace(v); clean != "" {
			return clean
		}
	}
	return ""
}

// --- Interactive Hosted Rendezvous Client (Portable Go Engine) ---

// hostedRendezvousTransport abstracts the 6 Session-0 pipe endpoints so the
// same client runs both over Windows Named Pipe and over httptest in -race tests.
type hostedRendezvousTransport interface {
	HostedRegister(ctx context.Context, req localHostedRegisterRequest) (localHostedRegisterResponse, error)
	HostedReport(ctx context.Context, req localHostedReportRequest) (localHostedReportResponse, error)
	HostedReceive(ctx context.Context, req localHostedReceiveRequest) (localHostedReceiveResponse, error)
	HostedComplete(ctx context.Context, req localHostedCompleteRequest) (localHostedCompleteResponse, error)
	HostedEvent(ctx context.Context, req localHostedEventRequest) (localHostedEventResponse, error)
	HostedSignal(ctx context.Context, req localHostedSignalRequest) (localHostedSignalResponse, error)
	HostedDetach(ctx context.Context, req localHostedDetachRequest) (localHostedDetachResponse, error)
}

type hostedPublisherStatus struct {
	Attached            bool                     `json:"attached"`
	AgentID             string                   `json:"agent_id,omitempty"`
	ProcessGeneration   string                   `json:"process_generation,omitempty"`
	PublicationRevision uint64                   `json:"publication_revision,omitempty"`
	CoreConnected       bool                     `json:"core_connected"`
	LastAck             *agentlink.HostedLineAck `json:"last_ack,omitempty"`
	LastError           string                   `json:"last_error,omitempty"`
}

type hostedRendezvousClientConfig struct {
	ProcessRuntimeID  string
	HostLabel         string
	Transport         hostedRendezvousTransport
	Outbox            *hosted.InboundOutbox
	Operations        hosted.OperationStore
	Voice             *hostedVoiceController
	HandleMediaSignal func(ctx context.Context, sig agentlink.MediaSignalMessage)
	ReportInterval    time.Duration
	ReceiveWait       time.Duration
	SnapshotInputs    func() (publishEnabled bool, inputs []hosted.LocalRuntimeInput)
	ExecuteSMS        func(ctx context.Context, req agentlink.TelephonyRequest) (telephony.SMSResult, error)
	OnStatusChange    func()
}

type hostedRendezvousClient struct {
	cfg hostedRendezvousClientConfig

	mu                 sync.Mutex
	ctx                context.Context
	cancel             context.CancelFunc
	wg                 sync.WaitGroup
	started            bool
	closed             bool
	wakeCh             chan struct{}
	attachedCh         chan struct{}
	attachmentID       string
	agentID            string
	processGen         string
	controller         *hosted.PublicationController
	lastAck            *agentlink.HostedLineAck
	lastError          string
	coreConnected      bool
	pubRevision        uint64
	lastPublishedID    map[string]hosted.LocalRuntimeInput
	pendingVoiceEvents map[string]agentlink.TelephonyEvent
	voiceEventOrder    []string
}

func newHostedRendezvousClient(cfg hostedRendezvousClientConfig) *hostedRendezvousClient {
	if strings.TrimSpace(cfg.ProcessRuntimeID) == "" {
		cfg.ProcessRuntimeID = newHostedRandomToken("winhost")
	}
	if cfg.ReportInterval <= 0 {
		cfg.ReportInterval = agentlink.DefaultHostedLineRefreshEvery
	}
	if cfg.ReceiveWait <= 0 {
		cfg.ReceiveWait = defaultHostedReceiveWait
	}
	if cfg.Outbox == nil {
		cfg.Outbox = hosted.NewInboundOutbox(hosted.NewMemoryOutboxStore())
	}
	if cfg.Operations == nil {
		cfg.Operations = hosted.NewMemoryOperationStore()
	}
	return &hostedRendezvousClient{
		cfg:                cfg,
		wakeCh:             make(chan struct{}, 1),
		attachedCh:         make(chan struct{}, 1),
		lastPublishedID:    make(map[string]hosted.LocalRuntimeInput),
		pendingVoiceEvents: make(map[string]agentlink.TelephonyEvent),
	}
}

// EnqueueVoiceEvent queues a host-originated incoming_call or call_state_changed
// TelephonyEvent for prompt delivery to Session-0 -> Core (retried until ACKed).
func (c *hostedRendezvousClient) EnqueueVoiceEvent(ev agentlink.TelephonyEvent) {
	if c == nil || strings.TrimSpace(ev.OriginEventID) == "" {
		return
	}
	c.mu.Lock()
	if c.pendingVoiceEvents == nil {
		c.pendingVoiceEvents = make(map[string]agentlink.TelephonyEvent)
	}
	if _, exists := c.pendingVoiceEvents[ev.OriginEventID]; !exists {
		c.voiceEventOrder = append(c.voiceEventOrder, ev.OriginEventID)
	}
	c.pendingVoiceEvents[ev.OriginEventID] = ev
	for len(c.voiceEventOrder) > maxHostedPendingEvents {
		oldest := c.voiceEventOrder[0]
		c.voiceEventOrder = c.voiceEventOrder[1:]
		delete(c.pendingVoiceEvents, oldest)
	}
	c.mu.Unlock()
	c.NotifyChange()
}

// SendMediaSignal transmits one host-originated WebRTC media_signal frame over
// the authenticated local management pipe to Session-0 -> Core /v1/agent/ws.
func (c *hostedRendezvousClient) SendMediaSignal(ctx context.Context, sig agentlink.MediaSignalMessage) error {
	if c == nil || c.cfg.Transport == nil {
		return errors.New("hosted rendezvous transport unavailable")
	}
	c.mu.Lock()
	attID := c.attachmentID
	agentID := c.agentID
	livePG := c.processGen
	pubRev := c.pubRevision
	c.mu.Unlock()
	if attID == "" {
		return errors.New("hosted rendezvous not attached")
	}
	if sig.SchemaVersion == 0 {
		sig.SchemaVersion = agentlink.SchemaVersion
	}
	if sig.Fence.AgentID == "" {
		sig.Fence.AgentID = agentID
	}
	if sig.Fence.ProcessGeneration == "" && livePG != "" {
		sig.Fence.ProcessGeneration = livePG
	}
	if sig.Fence.PublicationRevision == 0 {
		if pubRev > 0 {
			sig.Fence.PublicationRevision = pubRev
		} else {
			sig.Fence.PublicationRevision = 1
		}
	}
	sendCtx := ctx
	if sendCtx == nil {
		sendCtx = context.Background()
	}
	sCtx, cancel := context.WithTimeout(sendCtx, 5*time.Second)
	defer cancel()
	_, err := c.cfg.Transport.HostedSignal(sCtx, localHostedSignalRequest{
		RuntimeID:    c.cfg.ProcessRuntimeID,
		AttachmentID: attID,
		Signal:       sig,
	})
	return err
}

func (c *hostedRendezvousClient) Start(parent context.Context) {
	if c == nil || c.cfg.Transport == nil {
		return
	}
	c.mu.Lock()
	if c.started || c.closed {
		c.mu.Unlock()
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	c.ctx, c.cancel = context.WithCancel(parent)
	c.started = true
	c.wg.Add(2)
	c.mu.Unlock()

	go c.runReportAndEventLoop()
	go c.runReceiveLoop()
}

func (c *hostedRendezvousClient) NotifyChange() {
	if c == nil {
		return
	}
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

func (c *hostedRendezvousClient) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	cancel := c.cancel
	attID := c.attachmentID
	c.attachmentID = ""
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if attID != "" && c.cfg.Transport != nil {
		detachCtx, detachCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.cfg.Transport.HostedDetach(detachCtx, localHostedDetachRequest{
			RuntimeID:    c.cfg.ProcessRuntimeID,
			AttachmentID: attID,
		})
		detachCancel()
	}
	c.wg.Wait()
}

func (c *hostedRendezvousClient) StatusSnapshot() hostedPublisherStatus {
	if c == nil {
		return hostedPublisherStatus{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := hostedPublisherStatus{
		Attached:            c.attachmentID != "",
		AgentID:             c.agentID,
		ProcessGeneration:   c.processGen,
		PublicationRevision: c.pubRevision,
		CoreConnected:       c.coreConnected,
		LastError:           c.lastError,
	}
	if c.lastAck != nil {
		cp := *c.lastAck
		if len(c.lastAck.Lines) > 0 {
			cp.Lines = append([]agentlink.HostedLineAckItem(nil), c.lastAck.Lines...)
		}
		st.LastAck = &cp
	}
	return st
}

func (c *hostedRendezvousClient) signalAttachedLocked() {
	select {
	case c.attachedCh <- struct{}{}:
	default:
	}
}

func (c *hostedRendezvousClient) ensureControllerLocked(agentID, processGen string) *hosted.PublicationController {
	if strings.TrimSpace(agentID) == "" {
		return nil
	}
	if strings.TrimSpace(processGen) == "" {
		processGen = "service-pending"
	}
	if c.controller != nil && c.agentID == agentID && c.processGen == processGen {
		return c.controller
	}
	ctrl, err := hosted.NewPublicationController(agentID, processGen)
	if err != nil {
		return nil
	}
	c.agentID = agentID
	c.processGen = processGen
	c.controller = ctrl
	c.lastPublishedID = make(map[string]hosted.LocalRuntimeInput)
	return ctrl
}

func (c *hostedRendezvousClient) runReportAndEventLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.cfg.ReportInterval)
	defer ticker.Stop()

	for {
		c.syncOnce(c.ctx)
		select {
		case <-c.ctx.Done():
			return
		case <-c.wakeCh:
		case <-ticker.C:
		}
	}
}

func (c *hostedRendezvousClient) syncOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	publishEnabled := false
	var inputs []hosted.LocalRuntimeInput
	if c.cfg.SnapshotInputs != nil {
		publishEnabled, inputs = c.cfg.SnapshotInputs()
	}

	c.mu.Lock()
	attID := c.attachmentID
	c.mu.Unlock()

	if !publishEnabled {
		if attID != "" {
			// Explicitly withdraw hosted lines and detach when user disables publish_local_lines.
			wCtx, wCancel := context.WithTimeout(ctx, 5*time.Second)
			_, _ = c.cfg.Transport.HostedReport(wCtx, localHostedReportRequest{
				RuntimeID:         c.cfg.ProcessRuntimeID,
				AttachmentID:      attID,
				PublishLocalLines: false,
				Lines:             []agentlink.HostedLineFact{},
			})
			_, _ = c.cfg.Transport.HostedDetach(wCtx, localHostedDetachRequest{
				RuntimeID:    c.cfg.ProcessRuntimeID,
				AttachmentID: attID,
			})
			wCancel()
			c.mu.Lock()
			if c.attachmentID == attID {
				c.attachmentID = ""
				c.lastAck = nil
				c.lastError = ""
				if c.controller != nil {
					c.controller.SetPublishEnabled(false, time.Now().UTC())
				}
			}
			c.mu.Unlock()
			c.notifyStatusChange()
		}
		return
	}

	// Ensure attached to Session-0 rendezvous.
	if attID == "" {
		regCtx, regCancel := context.WithTimeout(ctx, 5*time.Second)
		regResp, err := c.cfg.Transport.HostedRegister(regCtx, localHostedRegisterRequest{
			RuntimeID:         c.cfg.ProcessRuntimeID,
			PublishLocalLines: true,
			HostLabel:         c.cfg.HostLabel,
		})
		regCancel()
		if err != nil {
			c.setError(err.Error())
			return
		}
		c.mu.Lock()
		c.attachmentID = regResp.AttachmentID
		attID = regResp.AttachmentID
		c.ensureControllerLocked(regResp.AgentID, regResp.ProcessGeneration)
		if regResp.LastAck != nil {
			cp := *regResp.LastAck
			c.lastAck = &cp
		}
		c.lastError = ""
		c.signalAttachedLocked()
		c.mu.Unlock()
		c.notifyStatusChange()
	}

	now := time.Now().UTC()
	var facts []agentlink.HostedLineFact
	var pubRev uint64

	c.mu.Lock()
	ctrl := c.ensureControllerLocked(c.agentID, c.processGen)
	if ctrl != nil {
		ctrl.SetPublishEnabled(true, now)
		seen := make(map[string]hosted.LocalRuntimeInput, len(inputs))
		for _, in := range inputs {
			seen[in.RuntimeID] = in
			if prev, exists := c.lastPublishedID[in.RuntimeID]; !exists || prev != in {
				_, _ = ctrl.UpsertRuntime(in, now)
			}
		}
		for prevID := range c.lastPublishedID {
			if _, ok := seen[prevID]; !ok {
				ctrl.RemoveRuntime(prevID, now)
			}
		}
		c.lastPublishedID = seen
		published, rev := ctrl.Snapshot()
		pubRev = rev
		facts = make([]agentlink.HostedLineFact, 0, len(published))
		for _, line := range published {
			facts = append(facts, agentlink.HostedLineFact{
				LineID:                    line.LineID,
				CardID:                    line.CardID,
				ProviderKind:              string(line.ProviderKind),
				RuntimeID:                 line.Fence.RuntimeID,
				RuntimeGeneration:         line.Fence.RuntimeGeneration,
				ReaderOwnershipGeneration: line.Fence.ReaderOwnershipGeneration,
				SIMSessionGeneration:      line.Fence.SIMSessionGeneration,
				PublicationRevision:       line.Fence.PublicationRevision,
				DisplayName:               line.DisplayName,
				MSISDN:                    line.MSISDN,
				HostLabel:                 line.HostLabel,
				PresenceState:             string(line.PresenceState),
				SMSReady:                  line.SMSReady,
				VoiceReady:                line.VoiceReady,
				BlockingReason:            line.BlockingReason,
				TTLSeconds:                int(agentlink.DefaultHostedLineTTL / time.Second),
			})
		}
	}
	c.mu.Unlock()

	repCtx, repCancel := context.WithTimeout(ctx, 8*time.Second)
	repResp, err := c.cfg.Transport.HostedReport(repCtx, localHostedReportRequest{
		RuntimeID:           c.cfg.ProcessRuntimeID,
		AttachmentID:        attID,
		PublishLocalLines:   true,
		PublicationRevision: pubRev,
		Lines:               facts,
	})
	repCancel()
	if err != nil {
		c.handlePipeAttachmentError(attID, err)
		return
	}

	needResync := false
	c.mu.Lock()
	if repResp.ProcessGeneration != "" && repResp.ProcessGeneration != c.processGen {
		c.ensureControllerLocked(firstNonEmptyHosted(repResp.AgentID, c.agentID), repResp.ProcessGeneration)
		needResync = true
	}
	c.coreConnected = repResp.CoreConnected
	c.pubRevision = repResp.PublicationRevision
	if repResp.LastAck != nil {
		cp := *repResp.LastAck
		c.lastAck = &cp
	}
	c.lastError = ""
	c.mu.Unlock()
	c.applyEventAcks(repResp.EventAcks)
	c.notifyStatusChange()

	if needResync {
		// Recompute controller fences with the newly observed ProcessGeneration immediately.
		c.NotifyChange()
	}

	// Flush pending durable inbound SMS outbox records while attached and Core connected.
	c.flushPendingOutboxEvents(ctx, attID)
}

func (c *hostedRendezvousClient) flushPendingOutboxEvents(ctx context.Context, attID string) {
	if attID == "" {
		return
	}
	c.mu.Lock()
	agentID := c.agentID
	livePG := c.processGen
	pubRev := c.pubRevision
	voiceBatch := make([]agentlink.TelephonyEvent, 0, len(c.voiceEventOrder))
	for _, id := range c.voiceEventOrder {
		if ev, ok := c.pendingVoiceEvents[id]; ok {
			voiceBatch = append(voiceBatch, ev)
		}
	}
	c.mu.Unlock()
	if agentID == "" || livePG == "" {
		return
	}
	if pubRev == 0 {
		pubRev = 1
	}

	batch := make([]agentlink.TelephonyEvent, 0, maxHostedEventsPerRequest)
	for _, ev := range voiceBatch {
		if ev.SchemaVersion == 0 {
			ev.SchemaVersion = agentlink.SchemaVersion
		}
		if ev.Fence.AgentID == "" {
			ev.Fence.AgentID = agentID
		}
		ev.Fence.ProcessGeneration = livePG
		if ev.Fence.PublicationRevision == 0 {
			ev.Fence.PublicationRevision = pubRev
		}
		if ev.Validate() == nil {
			batch = append(batch, ev)
		}
		if len(batch) >= maxHostedEventsPerRequest {
			break
		}
	}
	if c.cfg.Outbox != nil && len(batch) < maxHostedEventsPerRequest {
		pending, err := c.cfg.Outbox.Pending()
		if err == nil && len(pending) > 0 {
			for _, rec := range pending {
				fence := rec.Fence
				if fence.AgentID == "" {
					fence.AgentID = agentID
				}
				fence.ProcessGeneration = livePG
				if fence.RuntimeID == "" {
					fence.RuntimeID = c.cfg.ProcessRuntimeID
				}
				if fence.RuntimeGeneration == "" {
					fence.RuntimeGeneration = "1"
				}
				if fence.CardID == "" {
					fence.CardID = rec.CardID
				}
				if fence.PublicationRevision == 0 {
					fence.PublicationRevision = pubRev
				}
				ev := agentlink.TelephonyEvent{
					SchemaVersion:    agentlink.SchemaVersion,
					OriginEventID:    rec.OriginEventID,
					OriginProducerID: rec.OriginProducerID,
					Kind:             agentlink.TelephonyEventSMSReceived,
					LineID:           rec.LineID,
					CardID:           rec.CardID,
					ProviderKind:     string(telephony.ProviderWindowsLocalVoWiFi),
					Fence:            toAgentLinkFence(fence),
					ObservedAt:       rec.ReceivedAt,
					Sender:           rec.Sender,
					Body:             rec.Body,
				}
				if err := ev.Validate(); err != nil {
					continue
				}
				batch = append(batch, ev)
				if len(batch) >= maxHostedEventsPerRequest {
					break
				}
			}
		}
	}
	if len(batch) == 0 {
		return
	}
	evCtx, evCancel := context.WithTimeout(ctx, 8*time.Second)
	evResp, err := c.cfg.Transport.HostedEvent(evCtx, localHostedEventRequest{
		RuntimeID:    c.cfg.ProcessRuntimeID,
		AttachmentID: attID,
		Events:       batch,
	})
	evCancel()
	if err != nil {
		c.handlePipeAttachmentError(attID, err)
		return
	}
	c.applyEventAcks(evResp.EventAcks)
}

func (c *hostedRendezvousClient) applyEventAcks(acks []localHostedEventAckItem) {
	if len(acks) == 0 {
		return
	}
	now := time.Now().UTC()
	changed := false
	c.mu.Lock()
	for _, ack := range acks {
		if ack.Accepted || ack.Duplicate || !ack.Retryable {
			if _, ok := c.pendingVoiceEvents[ack.OriginEventID]; ok {
				delete(c.pendingVoiceEvents, ack.OriginEventID)
				for i, id := range c.voiceEventOrder {
					if id == ack.OriginEventID {
						c.voiceEventOrder = append(c.voiceEventOrder[:i], c.voiceEventOrder[i+1:]...)
						break
					}
				}
				changed = true
			}
		}
	}
	c.mu.Unlock()
	if c.cfg.Outbox != nil {
		for _, ack := range acks {
			if ack.Accepted || ack.Duplicate {
				if err := c.cfg.Outbox.Ack(ack.OriginEventID, ack.CoreMessageID, now); err == nil {
					changed = true
				}
			}
		}
	}
	if changed {
		c.notifyStatusChange()
	}
}

func (c *hostedRendezvousClient) runReceiveLoop() {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		attID := c.attachmentID
		c.mu.Unlock()
		if attID == "" {
			select {
			case <-c.ctx.Done():
				return
			case <-c.attachedCh:
				continue
			}
		}
		recCtx, recCancel := context.WithTimeout(c.ctx, c.cfg.ReceiveWait+5*time.Second)
		recResp, err := c.cfg.Transport.HostedReceive(recCtx, localHostedReceiveRequest{
			RuntimeID:    c.cfg.ProcessRuntimeID,
			AttachmentID: attID,
			WaitMS:       int(c.cfg.ReceiveWait / time.Millisecond),
		})
		recCancel()
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			c.handlePipeAttachmentError(attID, err)
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		c.applyEventAcks(recResp.EventAcks)
		if recResp.ProcessGeneration != "" {
			c.mu.Lock()
			if recResp.ProcessGeneration != c.processGen {
				c.ensureControllerLocked(firstNonEmptyHosted(recResp.AgentID, c.agentID), recResp.ProcessGeneration)
				c.NotifyChange()
			}
			if recResp.LastAck != nil {
				cp := *recResp.LastAck
				c.lastAck = &cp
			}
			c.mu.Unlock()
		}
		if !recResp.Pending {
			continue
		}
		if recResp.MediaSignal != nil {
			sigCopy := *recResp.MediaSignal
			handler := c.cfg.HandleMediaSignal
			if handler != nil {
				c.wg.Add(1)
				go func(sig agentlink.MediaSignalMessage) {
					defer c.wg.Done()
					handler(c.ctx, sig)
				}(sigCopy)
			}
			continue
		}
		if recResp.Request == nil || recResp.DispatchID == "" {
			continue
		}
		// Dispatch asynchronously so slow dial/answer/send_sms never block
		// high-priority 5s renew_lease, hangup, dtmf, or stop_media dispatches!
		dispatchID := recResp.DispatchID
		reqCopy := *recResp.Request
		var pipeCopy *localHostedMediaPipeOffer
		if recResp.MediaPipe != nil {
			cp := *recResp.MediaPipe
			pipeCopy = &cp
		}
		c.wg.Add(1)
		go func(curAttID, dID string, req agentlink.TelephonyRequest, offer *localHostedMediaPipeOffer) {
			defer c.wg.Done()
			resp := c.handleTelephonyRequest(c.ctx, req, offer)
			compCtx, compCancel := context.WithTimeout(c.ctx, 10*time.Second)
			_, _ = c.cfg.Transport.HostedComplete(compCtx, localHostedCompleteRequest{
				RuntimeID:    c.cfg.ProcessRuntimeID,
				AttachmentID: curAttID,
				DispatchID:   dID,
				Response:     resp,
			})
			compCancel()
		}(attID, dispatchID, reqCopy, pipeCopy)
	}
}

func (c *hostedRendezvousClient) handleTelephonyRequest(ctx context.Context, req agentlink.TelephonyRequest, pipeOffer *localHostedMediaPipeOffer) agentlink.TelephonyResponse {
	baseResp := func() agentlink.TelephonyResponse {
		return agentlink.TelephonyResponse{
			SchemaVersion: agentlink.SchemaVersion,
			OperationID:   req.OperationID,
			Action:        req.Action,
			LineID:        req.LineID,
			CardID:        req.CardID,
			Fence:         req.Fence,
		}
	}
	failResp := func(kind, code string) agentlink.TelephonyResponse {
		r := baseResp()
		r.Accepted = false
		r.Failure = &agentlink.RemoteError{Kind: kind, Code: code, Retryable: false}
		return r
	}

	reqFence := fromAgentLinkFence(req.Fence)

	c.mu.Lock()
	ctrl := c.controller
	c.mu.Unlock()
	if ctrl == nil {
		return failResp("not_ready", "host_offline")
	}

	switch req.Action {
	case agentlink.TelephonyObserveStatus:
		lines, _ := ctrl.Snapshot()
		for _, line := range lines {
			if line.Fence.RuntimeID == req.Fence.RuntimeID && line.CardID == req.CardID {
				if !line.Fence.MatchesDispatch(reqFence) {
					return failResp("conflict", "generation_mismatch")
				}
				r := baseResp()
				r.Accepted = true
				r.PresenceState = string(line.PresenceState)
				r.SMSReady = line.SMSReady
				r.VoiceReady = line.VoiceReady
				r.BlockingReason = line.BlockingReason
				return r
			}
		}
		return failResp("conflict", "generation_mismatch")

	case agentlink.TelephonyPrepareMedia, agentlink.TelephonyStopMedia,
		agentlink.TelephonyDial, agentlink.TelephonyAnswer,
		agentlink.TelephonyReject, agentlink.TelephonyHangup,
		agentlink.TelephonyDTMF, agentlink.TelephonyRenewLease:
		// Validate execution fence before dispatching voice mutations.
		// For in-call actions (renew_lease, dtmf, hangup, stop_media, reject),
		// strictly match all 7 hardware/runtime/SIM/process identity fields even
		// if an unrelated second line bumped global PublicationRevision.
		checkFence := reqFence
		switch req.Action {
		case agentlink.TelephonyRenewLease, agentlink.TelephonyDTMF, agentlink.TelephonyHangup, agentlink.TelephonyStopMedia, agentlink.TelephonyReject:
			checkFence.PublicationRevision = 0
		}
		matched := false
		lines, _ := ctrl.Snapshot()
		for _, line := range lines {
			if line.Fence.RuntimeID == req.Fence.RuntimeID && line.CardID == req.CardID {
				if !line.Fence.MatchesDispatch(checkFence) {
					return failResp("conflict", "generation_mismatch")
				}
				matched = true
				break
			}
		}
		if !matched && req.Action != agentlink.TelephonyStopMedia && req.Action != agentlink.TelephonyHangup && req.Action != agentlink.TelephonyRenewLease {
			return failResp("conflict", "generation_mismatch")
		}
		if c.cfg.Voice == nil {
			return failResp("not_ready", "hosted_voice_unavailable")
		}
		return c.cfg.Voice.HandleVoiceRequest(ctx, req, pipeOffer)

	case agentlink.TelephonySendSMS:
		// Step 1: Check existing operation_id idempotency BEFORE carrier execution.
		opID := telephony.OperationID(req.OperationID)
		digest := hosted.ComputeSMSRequestDigest(req.LineID, req.CardID, req.Recipient, req.Body)
		if existing, found, getErr := c.cfg.Operations.Get(opID); getErr == nil && found {
			if existing.RequestDigest != "" && existing.RequestDigest != digest {
				return failResp("conflict", "operation_id_reused")
			}
			return c.responseFromOperationRecord(req, existing)
		}

		// Step 2: Strictly validate execution fence via clientcore/hosted.PublicationController.
		if _, err := ctrl.ValidateSMSDispatch(reqFence); err != nil {
			switch {
			case errors.Is(err, hosted.ErrCardConflict):
				return failResp("conflict", "card_identity_ambiguous")
			case errors.Is(err, hosted.ErrGenerationMismatch):
				return failResp("conflict", "generation_mismatch")
			default:
				return failResp("not_ready", "host_offline")
			}
		}

		// Step 3: Durably claim operation_id BEFORE carrier entry.
		now := time.Now().UTC()
		claimRec := hosted.OperationRecord{
			OperationID:   opID,
			Action:        string(req.Action),
			LineID:        req.LineID,
			CardID:        req.CardID,
			PrincipalID:   req.PrincipalID,
			GrantID:       req.GrantID,
			RequestDigest: digest,
			State:         hosted.OperationPendingDispatch,
			Fence:         reqFence,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		existing, claimed, claimErr := c.cfg.Operations.Claim(claimRec)
		if claimErr != nil {
			if errors.Is(claimErr, hosted.ErrOperationIDReused) {
				return failResp("conflict", "operation_id_reused")
			}
			return failResp("failed", "operation_store_unavailable")
		}
		if !claimed {
			return c.responseFromOperationRecord(req, existing)
		}

		if c.cfg.ExecuteSMS == nil {
			claimRec.State = hosted.OperationRejected
			claimRec.ErrorCode = "sms_executor_unavailable"
			claimRec.UpdatedAt = time.Now().UTC()
			_ = c.cfg.Operations.Update(claimRec)
			return failResp("not_ready", "sms_executor_unavailable")
		}

		smsRes, execErr := c.cfg.ExecuteSMS(ctx, req)
		smsRes.OperationID = opID
		if smsRes.MessageID == "" && req.MessageID != "" {
			smsRes.MessageID = telephony.MessageID(req.MessageID)
		}

		finishedAt := time.Now().UTC()
		claimRec.UpdatedAt = finishedAt
		if execErr == nil && !smsRes.PartialFailure && !smsRes.PossiblyDispatched && smsRes.DeliveryState != telephony.SMSDeliveryUnknown {
			claimRec.State = hosted.OperationCompleted
			resCopy := smsRes
			claimRec.SMSResult = &resCopy
			_ = c.cfg.Operations.Update(claimRec)
			r := baseResp()
			r.Accepted = true
			r.SMSResult = &resCopy
			return r
		}

		resCopy := smsRes
		claimRec.SMSResult = &resCopy
		if smsRes.ProhibitsAutomaticRetry() || execErr != nil && !isPreDispatchRejectionErr(execErr) {
			claimRec.State = hosted.OperationUncertain
			if resCopy.DeliveryState == "" {
				resCopy.DeliveryState = telephony.SMSDeliveryUnknown
			}
			resCopy.PossiblyDispatched = true
			claimRec.SMSResult = &resCopy
			claimRec.ErrorCode = firstNonEmptyHosted(resCopy.ErrorCode, "sms_send_uncertain")
			claimRec.Reason = firstNonEmptyHosted(resCopy.Reason, errorText(execErr))
			_ = c.cfg.Operations.Update(claimRec)
			r := baseResp()
			r.Accepted = false
			r.SMSResult = &resCopy
			r.Failure = &agentlink.RemoteError{Kind: "transport", Code: sanitizeHostedErrCode(claimRec.ErrorCode, "sms_send_uncertain"), Retryable: false}
			return r
		}

		claimRec.State = hosted.OperationRejected
		claimRec.ErrorCode = sanitizeHostedErrCode(resCopy.ErrorCode, "sms_send_failed")
		claimRec.Reason = firstNonEmptyHosted(resCopy.Reason, errorText(execErr))
		_ = c.cfg.Operations.Update(claimRec)
		r := baseResp()
		r.Accepted = false
		r.SMSResult = &resCopy
		r.Failure = &agentlink.RemoteError{Kind: "failed", Code: claimRec.ErrorCode, Retryable: false}
		return r
	}

	return failResp("rejected", "unsupported_action")
}

func (c *hostedRendezvousClient) responseFromOperationRecord(req agentlink.TelephonyRequest, rec hosted.OperationRecord) agentlink.TelephonyResponse {
	resp := agentlink.TelephonyResponse{
		SchemaVersion: agentlink.SchemaVersion,
		OperationID:   req.OperationID,
		Action:        req.Action,
		LineID:        req.LineID,
		CardID:        req.CardID,
		Fence:         req.Fence,
	}
	if rec.SMSResult != nil {
		cp := *rec.SMSResult
		cp.OperationID = telephony.OperationID(req.OperationID)
		if cp.MessageID == "" && req.MessageID != "" {
			cp.MessageID = telephony.MessageID(req.MessageID)
		}
		resp.SMSResult = &cp
	}
	switch rec.State {
	case hosted.OperationCompleted:
		resp.Accepted = true
	case hosted.OperationUncertain, hosted.OperationPendingDispatch:
		resp.Accepted = false
		resp.Failure = &agentlink.RemoteError{
			Kind:      "transport",
			Code:      sanitizeHostedErrCode(rec.ErrorCode, "sms_send_uncertain"),
			Retryable: false,
		}
	default:
		resp.Accepted = false
		resp.Failure = &agentlink.RemoteError{
			Kind:      "failed",
			Code:      sanitizeHostedErrCode(rec.ErrorCode, "sms_send_failed"),
			Retryable: false,
		}
	}
	return resp
}

func (c *hostedRendezvousClient) handlePipeAttachmentError(attID string, err error) {
	c.mu.Lock()
	if c.attachmentID == attID {
		c.attachmentID = ""
	}
	c.lastError = err.Error()
	c.mu.Unlock()
	c.notifyStatusChange()
}

func (c *hostedRendezvousClient) setError(msg string) {
	c.mu.Lock()
	c.lastError = strings.TrimSpace(msg)
	c.mu.Unlock()
	c.notifyStatusChange()
}

func (c *hostedRendezvousClient) notifyStatusChange() {
	if c.cfg.OnStatusChange != nil {
		c.cfg.OnStatusChange()
	}
}

func toAgentLinkFence(f hosted.ExecutionFence) agentlink.TelephonyExecutionFence {
	return agentlink.TelephonyExecutionFence{
		AgentID:                   f.AgentID,
		ProcessGeneration:         f.ProcessGeneration,
		RuntimeID:                 f.RuntimeID,
		RuntimeGeneration:         f.RuntimeGeneration,
		ReaderOwnershipGeneration: f.ReaderOwnershipGeneration,
		SIMSessionGeneration:      f.SIMSessionGeneration,
		CardID:                    f.CardID,
		PublicationRevision:       f.PublicationRevision,
	}
}

func fromAgentLinkFence(f agentlink.TelephonyExecutionFence) hosted.ExecutionFence {
	return hosted.ExecutionFence{
		AgentID:                   f.AgentID,
		ProcessGeneration:         f.ProcessGeneration,
		RuntimeID:                 f.RuntimeID,
		RuntimeGeneration:         f.RuntimeGeneration,
		ReaderOwnershipGeneration: f.ReaderOwnershipGeneration,
		SIMSessionGeneration:      f.SIMSessionGeneration,
		CardID:                    f.CardID,
		PublicationRevision:       f.PublicationRevision,
	}
}

func sanitizeHostedErrCode(raw, fallback string) string {
	clean := strings.TrimSpace(raw)
	if clean != "" && telephony.IsValidIdentifier(clean) {
		return clean
	}
	return fallback
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type preDispatchRejectionError struct {
	err error
}

func (e preDispatchRejectionError) Error() string { return e.err.Error() }
func (e preDispatchRejectionError) Unwrap() error { return e.err }

func isPreDispatchRejectionErr(err error) bool {
	var target preDispatchRejectionError
	return errors.As(err, &target)
}

// --- Portable HTTP Transport for Tests & Shared JSON Plumbing ---

type httpHostedRendezvousTransport struct {
	baseURL string
	client  *http.Client
}

func (t *httpHostedRendezvousTransport) doJSON(ctx context.Context, path string, reqBody, out any) error {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(t.baseURL, "/")+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := t.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &failure)
		if failure.Code != "" {
			return fmt.Errorf("hosted pipe HTTP %d: %s", resp.StatusCode, failure.Code)
		}
		return fmt.Errorf("hosted pipe HTTP %d", resp.StatusCode)
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (t *httpHostedRendezvousTransport) HostedRegister(ctx context.Context, req localHostedRegisterRequest) (localHostedRegisterResponse, error) {
	var out localHostedRegisterResponse
	err := t.doJSON(ctx, hostedRegisterPath, req, &out)
	return out, err
}

func (t *httpHostedRendezvousTransport) HostedReport(ctx context.Context, req localHostedReportRequest) (localHostedReportResponse, error) {
	var out localHostedReportResponse
	err := t.doJSON(ctx, hostedReportPath, req, &out)
	return out, err
}

func (t *httpHostedRendezvousTransport) HostedReceive(ctx context.Context, req localHostedReceiveRequest) (localHostedReceiveResponse, error) {
	var out localHostedReceiveResponse
	err := t.doJSON(ctx, hostedReceivePath, req, &out)
	return out, err
}

func (t *httpHostedRendezvousTransport) HostedComplete(ctx context.Context, req localHostedCompleteRequest) (localHostedCompleteResponse, error) {
	var out localHostedCompleteResponse
	err := t.doJSON(ctx, hostedCompletePath, req, &out)
	return out, err
}

func (t *httpHostedRendezvousTransport) HostedEvent(ctx context.Context, req localHostedEventRequest) (localHostedEventResponse, error) {
	var out localHostedEventResponse
	err := t.doJSON(ctx, hostedEventPath, req, &out)
	return out, err
}

func (t *httpHostedRendezvousTransport) HostedSignal(ctx context.Context, req localHostedSignalRequest) (localHostedSignalResponse, error) {
	var out localHostedSignalResponse
	err := t.doJSON(ctx, hostedSignalSendPath, req, &out)
	return out, err
}

func (t *httpHostedRendezvousTransport) HostedDetach(ctx context.Context, req localHostedDetachRequest) (localHostedDetachResponse, error) {
	var out localHostedDetachResponse
	err := t.doJSON(ctx, hostedDetachPath, req, &out)
	return out, err
}

// --- Adapter bridging hostedInboundOutboxStore to clientcore/hosted.OutboxStore ---

type hostedOutboxStoreAdapter struct {
	store *hostedInboundOutboxStore
}

func newHostedClientCoreOutbox(store *hostedInboundOutboxStore) *hosted.InboundOutbox {
	if store == nil {
		return hosted.NewInboundOutbox(hosted.NewMemoryOutboxStore())
	}
	return hosted.NewInboundOutbox(&hostedOutboxStoreAdapter{store: store})
}

func (a *hostedOutboxStoreAdapter) Put(record hosted.InboundSMSRecord) (bool, error) {
	if err := record.Validate(); err != nil {
		return false, err
	}
	return a.store.Enqueue(hostedInboundSMSOutboxEntry{
		OriginEventID:       record.OriginEventID,
		OriginProducerID:    record.OriginProducerID,
		CardID:              record.CardID,
		HostedLineID:        record.LineID,
		RuntimeID:           record.Fence.RuntimeID,
		RuntimeGeneration:   parseUint64OrZero(record.Fence.RuntimeGeneration),
		OwnershipGeneration: record.Fence.ReaderOwnershipGeneration,
		SessionGeneration:   strconv.FormatUint(record.Fence.SIMSessionGeneration, 10),
		Sender:              record.Sender,
		Body:                record.Body,
		ObservedAt:          record.ReceivedAt,
	})
}

func (a *hostedOutboxStoreAdapter) Pending() ([]hosted.InboundSMSRecord, error) {
	items, err := a.store.Pending()
	if err != nil {
		return nil, err
	}
	out := make([]hosted.InboundSMSRecord, 0, len(items))
	for _, item := range items {
		lineID := strings.TrimSpace(item.HostedLineID)
		if canonical, cErr := hosted.CanonicalLineID(item.CardID); cErr == nil {
			lineID = canonical
		}
		producerID := strings.TrimSpace(item.OriginProducerID)
		if !telephony.IsValidIdentifier(producerID) {
			producerID = "win-local-vowifi"
		}
		var ackedAt time.Time
		if item.AckedAt != nil {
			ackedAt = *item.AckedAt
		}
		rec := hosted.InboundSMSRecord{
			OriginEventID:    item.OriginEventID,
			OriginProducerID: producerID,
			LineID:           lineID,
			CardID:           item.CardID,
			Sender:           item.Sender,
			Body:             item.Body,
			ReceivedAt:       item.ObservedAt,
			Fence: hosted.ExecutionFence{
				RuntimeID:                 item.RuntimeID,
				RuntimeGeneration:         strconv.FormatUint(maxUint64(item.RuntimeGeneration, 1), 10),
				ReaderOwnershipGeneration: item.OwnershipGeneration,
				SIMSessionGeneration:      simSessionGenerationUint64(item.SessionGeneration),
				CardID:                    item.CardID,
			},
			CoreMessageID: item.CoreEventID,
			Acked:         item.Acked,
			AckedAt:       ackedAt,
		}
		if rec.Validate() == nil {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].ReceivedAt.Before(out[j].ReceivedAt)
		}
		return out[i].OriginEventID < out[j].OriginEventID
	})
	return out, nil
}

func (a *hostedOutboxStoreAdapter) MarkAcked(originEventID, coreMessageID string, _ time.Time) error {
	return a.store.MarkAcked(originEventID, coreMessageID)
}

func (a *hostedOutboxStoreAdapter) HasOriginEvent(originEventID string) (bool, error) {
	return a.store.HasOriginEvent(originEventID)
}

func parseUint64OrZero(raw string) uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func maxUint64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// simSessionGenerationUint64 derives a stable non-zero uint64 generation from
// either a numeric session generation string or a hex/UUID session token.
func simSessionGenerationUint64(raw string) uint64 {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return 0
	}
	if v, err := strconv.ParseUint(clean, 10, 64); err == nil {
		return v
	}
	// Deterministic FNV-1a 64-bit hash so string session tokens map stably to uint64.
	var h uint64 = 14695981039346656037
	for i := 0; i < len(clean); i++ {
		h ^= uint64(clean[i])
		h *= 1099511628211
	}
	if h == 0 {
		return 1
	}
	return h
}

// --- Durable OperationStore (DPAPI-pluggable) implementing clientcore/hosted.OperationStore ---

const maxHostedOperationRecords = 2000

type persistedHostedOperationStore struct {
	Version int                      `json:"version"`
	Records []hosted.OperationRecord `json:"records"`
}

type hostedOperationJournalStore struct {
	mu            sync.Mutex
	path          string
	protect       func([]byte) ([]byte, error)
	unprotect     func([]byte) ([]byte, error)
	loaded        bool
	unreadableErr error
	records       map[telephony.OperationID]hosted.OperationRecord
	order         []telephony.OperationID
}

func newHostedOperationJournalStore(path string, protect, unprotect func([]byte) ([]byte, error)) *hostedOperationJournalStore {
	return &hostedOperationJournalStore{
		path:      strings.TrimSpace(path),
		protect:   protect,
		unprotect: unprotect,
		records:   make(map[telephony.OperationID]hosted.OperationRecord),
	}
}

func (s *hostedOperationJournalStore) loadLocked() error {
	if s.loaded {
		return s.unreadableErr
	}
	s.loaded = true
	if s.path == "" {
		return nil
	}
	rawFile, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		s.unreadableErr = fmt.Errorf("read hosted operation store failed: %w", err)
		return s.unreadableErr
	}
	if len(bytes.TrimSpace(rawFile)) == 0 {
		return nil
	}
	plain := rawFile
	if s.unprotect != nil {
		cipher, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawFile)))
		if decErr != nil {
			s.unreadableErr = fmt.Errorf("decode hosted operation store envelope failed: %w", decErr)
			return s.unreadableErr
		}
		plain, decErr = s.unprotect(cipher)
		if decErr != nil {
			s.unreadableErr = fmt.Errorf("decrypt hosted operation store failed: %w", decErr)
			return s.unreadableErr
		}
		defer clear(plain)
	}
	var persisted persistedHostedOperationStore
	if err := json.Unmarshal(plain, &persisted); err != nil {
		s.unreadableErr = fmt.Errorf("parse hosted operation store JSON failed: %w", err)
		return s.unreadableErr
	}
	for _, rec := range persisted.Records {
		if rec.OperationID == "" {
			continue
		}
		if _, exists := s.records[rec.OperationID]; !exists {
			s.order = append(s.order, rec.OperationID)
		}
		s.records[rec.OperationID] = rec
	}
	return nil
}

func (s *hostedOperationJournalStore) saveLocked() error {
	if s.unreadableErr != nil {
		return fmt.Errorf("refusing to overwrite unreadable hosted operation store: %w", s.unreadableErr)
	}
	if s.path == "" {
		return nil
	}
	out := persistedHostedOperationStore{
		Version: 1,
		Records: make([]hosted.OperationRecord, 0, len(s.order)),
	}
	for _, id := range s.order {
		if rec, ok := s.records[id]; ok {
			out.Records = append(out.Records, rec)
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	toWrite := raw
	if s.protect != nil {
		cipher, encErr := s.protect(raw)
		clear(raw)
		if encErr != nil {
			return encErr
		}
		toWrite = []byte(base64.StdEncoding.EncodeToString(cipher))
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, toWrite, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (s *hostedOperationJournalStore) pruneLocked() {
	for len(s.order) > maxHostedOperationRecords {
		oldest := s.order[0]
		if rec, ok := s.records[oldest]; ok && (rec.State == hosted.OperationPendingDispatch || rec.State == hosted.OperationUncertain) {
			break
		}
		s.order = s.order[1:]
		delete(s.records, oldest)
	}
}

func (s *hostedOperationJournalStore) Get(opID telephony.OperationID) (hosted.OperationRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return hosted.OperationRecord{}, false, err
	}
	rec, ok := s.records[opID]
	return rec, ok, nil
}

func (s *hostedOperationJournalStore) Claim(rec hosted.OperationRecord) (hosted.OperationRecord, bool, error) {
	if err := rec.OperationID.Validate(); err != nil {
		return hosted.OperationRecord{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return hosted.OperationRecord{}, false, err
	}
	if existing, ok := s.records[rec.OperationID]; ok {
		if existing.RequestDigest != "" && rec.RequestDigest != "" && existing.RequestDigest != rec.RequestDigest {
			return existing, false, hosted.ErrOperationIDReused
		}
		return existing, false, nil
	}
	s.records[rec.OperationID] = rec
	s.order = append(s.order, rec.OperationID)
	s.pruneLocked()
	if err := s.saveLocked(); err != nil {
		delete(s.records, rec.OperationID)
		if len(s.order) > 0 && s.order[len(s.order)-1] == rec.OperationID {
			s.order = s.order[:len(s.order)-1]
		}
		return hosted.OperationRecord{}, false, err
	}
	return rec, true, nil
}

func (s *hostedOperationJournalStore) Update(rec hosted.OperationRecord) error {
	if err := rec.OperationID.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	if _, ok := s.records[rec.OperationID]; !ok {
		return errors.New("operation record not found")
	}
	s.records[rec.OperationID] = rec
	return s.saveLocked()
}
