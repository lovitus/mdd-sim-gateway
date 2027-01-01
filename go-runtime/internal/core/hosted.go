package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// HostedLineProjection is Core's authoritative projection of one Agent-hosted
// line served in /v1/browser/ws, GET /v1/lines, and mirrored onto /v1/mobile/ws.
type HostedLineProjection struct {
	ID                string                             `json:"id"`
	LineID            string                             `json:"line_id"`
	Name              string                             `json:"name,omitempty"`
	CardID            string                             `json:"card_id"`
	Enabled           bool                               `json:"enabled"`
	ExecutionMode     string                             `json:"execution_mode"`
	Management        string                             `json:"management"`
	ProviderKind      string                             `json:"provider_kind"`
	HostAgentID        string                             `json:"host_agent_id,omitempty"`
	HostLabel          string                             `json:"host_label,omitempty"`
	PresenceState      string                             `json:"presence_state"`
	SMSReady           bool                               `json:"sms_ready"`
	VoiceReady         bool                               `json:"voice_ready"`
	BlockingReason     string                             `json:"blocking_reason,omitempty"`
	ExecutionRevision  uint64                             `json:"execution_revision,omitempty"`
	MSISDN             string                             `json:"msisdn,omitempty"`
	Fence              *agentlink.TelephonyExecutionFence `json:"fence,omitempty"`
	GrantID            string                             `json:"grant_id,omitempty"`
	Capabilities       *accesscontrol.LineCapabilities    `json:"capabilities,omitempty"`
	MediaPrivacyPolicy string                             `json:"media_privacy_policy,omitempty"`
}

// HostedAgentRuntime is the narrow agentlink.Server contract needed by
// HostedCoordinator.
type HostedAgentRuntime interface {
	ResolveHostedLine(lineID, cardID string) (agentlink.HostedLinePresence, error)
	ExecuteHostedTelephony(ctx context.Context, agentID, processGeneration string, request agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error)
	LiveCardClaimsAt(now time.Time) map[string]agentlink.CardClaimSummary
}

// HostedCallEventObserver receives host-originated incoming_call and
// call_state_changed events forwarded by HostedCoordinator.
type HostedCallEventObserver interface {
	OnTelephonyEvent(agent agentlink.AgentEventContext, event agentlink.TelephonyEvent)
}

// HostedCoordinator bridges agentlink hosted-telephony-v1, linecatalog durable
// hosted lines, providermessages durable outbox/operation stores, and
// providercontrol hosted SMS dispatch.
type HostedCoordinator struct {
	agents        HostedAgentRuntime
	catalog       *linecatalog.Store
	messages      *providermessages.Store
	callObservers HostedCallEventObserver
	now           func() time.Time
}

// SetCallEventObserver attaches hostedmedia.Service so incoming_call and
// call_state_changed telephony_event messages update Core's live voice state.
func (c *HostedCoordinator) SetCallEventObserver(observer HostedCallEventObserver) {
	if c == nil {
		return
	}
	c.callObservers = observer
}

// NewHostedCoordinator creates a HostedCoordinator with deterministic clock support.
func NewHostedCoordinator(agents HostedAgentRuntime, catalog *linecatalog.Store, messages *providermessages.Store, now func() time.Time) *HostedCoordinator {
	if now == nil {
		now = time.Now
	}
	return &HostedCoordinator{
		agents:   agents,
		catalog:  catalog,
		messages: messages,
		now:      now,
	}
}

// AcceptHostedLine implements agentlink.HostedLineAcceptor. It atomically
// upserts durable hosted-line metadata into linecatalog without consuming
// pending IMEIs, without bumping catalog Revision on heartbeats, rejecting any
// live shared-claim ambiguity, and rejecting takeover while a core_managed line
// is soft-deleted or undergoing permanent deletion.
func (c *HostedCoordinator) AcceptHostedLine(agentID, _ string, fact agentlink.HostedLineFact) (bool, string) {
	if c == nil || c.catalog == nil {
		return false, "catalog_unavailable"
	}
	if c.agents != nil {
		if summary, ok := c.agents.LiveCardClaimsAt(c.now().UTC())[fact.CardID]; ok && len(summary.SharedClaims) > 0 {
			return false, "card_identity_ambiguous"
		}
	}
	_, _, err := c.catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       fact.CardID,
		ProviderKind: fact.ProviderKind,
		HostAgentID:  agentID,
		DisplayName:  fact.DisplayName,
		MSISDN:       fact.MSISDN,
	})
	if err != nil {
		if errors.Is(err, linecatalog.ErrManagedOwnershipConflict) {
			return false, "managed_ownership_conflict"
		}
		if errors.Is(err, linecatalog.ErrCardInUse) {
			return false, "card_identity_in_use"
		}
		return false, "hosted_line_rejected"
	}
	return true, ""
}

// AcceptTelephonyEvent implements agentlink.TelephonyEventSink. It durably
// records inbound SMS and delivery events in providermessages (transport="vowifi")
// deduplicated atomically via origin_event_dedupe_v1 keyed on
// (authenticated_agent_id, origin_event_id).
func (c *HostedCoordinator) AcceptTelephonyEvent(_ context.Context, agent agentlink.AgentEventContext, event agentlink.TelephonyEvent) agentlink.TelephonyEventDisposition {
	if c == nil || c.messages == nil || c.catalog == nil {
		return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: true, Code: "message_store_unavailable"}
	}
	if err := event.Validate(); err != nil {
		return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: false, Code: "invalid_telephony_event"}
	}
	if c.agents != nil {
		if summary, ok := c.agents.LiveCardClaimsAt(c.now().UTC())[event.CardID]; ok && (summary.Conflict || len(summary.SharedClaims) > 0) {
			return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: false, Code: "card_identity_ambiguous"}
		}
	}
	// Ensure durable hosted line exists so history joins cleanly while enforcing
	// soft-delete / active-deletion ErrManagedOwnershipConflict barriers.
	_, _, upsertErr := c.catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       event.CardID,
		ProviderKind: event.ProviderKind,
		HostAgentID:  agent.AgentID,
	})
	if upsertErr != nil {
		if errors.Is(upsertErr, linecatalog.ErrManagedOwnershipConflict) {
			return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: false, Code: "managed_ownership_conflict"}
		}
		return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: true, Code: "catalog_unavailable"}
	}

	now := c.now().UTC()
	var pmEvent providermessages.Event
	switch event.Kind {
	case agentlink.TelephonyEventSMSReceived:
		pmEvent = providermessages.Event{
			SchemaVersion:     providermessages.SchemaVersion,
			LineID:            event.LineID,
			ProviderID:        event.ProviderKind,
			ProcessGeneration: agent.ProcessGeneration,
			Kind:              providermessages.KindReceived,
			ObservedAt:        event.ObservedAt,
			MessageID:         event.MessageID,
			Sender:            event.Sender,
			Body:              event.Body,
			OriginEventID:     event.OriginEventID,
			OriginProducerID:  agent.AgentID,
			OperationID:       event.OperationID,
		}
	case agentlink.TelephonyEventSMSDelivery:
		pmEvent = providermessages.Event{
			SchemaVersion:     providermessages.SchemaVersion,
			LineID:            event.LineID,
			ProviderID:        event.ProviderKind,
			ProcessGeneration: agent.ProcessGeneration,
			Kind:              providermessages.KindDelivery,
			ObservedAt:        event.ObservedAt,
			MessageID:         event.MessageID,
			Part:              event.Part,
			CallID:            event.Reference,
			State:             event.DeliveryState,
			DeliveryState:     event.DeliveryState,
			Error:             event.ErrorCode,
			OriginEventID:     event.OriginEventID,
			OriginProducerID:  agent.AgentID,
			OperationID:       event.OperationID,
		}
	case agentlink.TelephonyEventIncomingCall, agentlink.TelephonyEventCallStateChanged:
		if c.callObservers == nil {
			return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: true, Code: "hosted_call_observer_unavailable"}
		}
		c.callObservers.OnTelephonyEvent(agent, event)
		return agentlink.TelephonyEventDisposition{
			Accepted: true,
		}
	default:
		return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: false, Code: "unsupported_telephony_event"}
	}

	rec, stored, err := c.messages.AcceptHostedEvent(agent.AgentID, event.CardID, pmEvent, now)
	if err != nil {
		if errors.Is(err, providermessages.ErrConflict) {
			return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: false, Code: "origin_event_conflict"}
		}
		return agentlink.TelephonyEventDisposition{Accepted: false, Retryable: true, Code: "message_persist_failed"}
	}
	return agentlink.TelephonyEventDisposition{
		Accepted:      true,
		Duplicate:     !stored,
		CoreMessageID: rec.EventID,
	}
}

// DispatchHostedSMS implements providercontrol.HostedSMSDispatcher.
// Order of checks (Phase 1 Design Gate A.5):
//  1. Lookup existing OperationID receipt BEFORE checking host availability
//     (so offline receipt lookup never degenerates into 503 host_offline).
//  2. Resolve live hosted claim (409 card_identity_ambiguous / 503 host_offline /
//     409 generation_mismatch fail-fast with zero queued paid retries).
//  3. Persist Core operation claim BEFORE Agent dispatch.
//  4. Execute fenced TelephonySendSMS and persist exact uncertain/partial/
//     confirmed receipts without fabricating fake KindSubmitted rows.
func (c *HostedCoordinator) DispatchHostedSMS(ctx context.Context, req providercontrol.HostedSMSRequest) providercontrol.HostedSMSResponse {
	if c == nil || c.agents == nil || c.messages == nil {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusServiceUnavailable,
			Body:       map[string]any{"code": "host_offline"},
		}
	}

	digest := hosted.ComputeSMSRequestDigest(req.LineID, req.CardID, req.Recipient, req.Body)

	// Step 1: Check existing OperationID receipt BEFORE checking host availability!
	existing, found, lookupErr := c.messages.LookupHostedSMSOperation(req.OperationID, digest)
	if errors.Is(lookupErr, providermessages.ErrOperationIDReused) {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusConflict,
			Body:       map[string]any{"code": "operation_id_reused"},
		}
	}
	if lookupErr != nil {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusInternalServerError,
			Body:       map[string]any{"code": "hosted_sms_operation_unavailable"},
		}
	}
	if found {
		return hostedSMSResponseFromOperation(existing)
	}

	// Step 2: Resolve live hosted claim (fail-fast offline / conflict / stale revision).
	presence, resolveErr := c.agents.ResolveHostedLine(req.LineID, req.CardID)
	if errors.Is(resolveErr, agentlink.ErrCardAmbiguous) {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusConflict,
			Body:       map[string]any{"code": "card_identity_ambiguous"},
		}
	}
	if resolveErr != nil || !presence.SMSReady || presence.PresenceState != string(hosted.PresenceReady) {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusServiceUnavailable,
			Body:       map[string]any{"code": "host_offline"},
		}
	}
	if req.ExpectedExecutionRevision > 0 && presence.Fence.PublicationRevision != req.ExpectedExecutionRevision {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusConflict,
			Body:       map[string]any{"code": "generation_mismatch"},
		}
	}

	// Step 3: Persist Core operation claim BEFORE Agent dispatch.
	now := c.now().UTC()
	op := providermessages.HostedSMSOperation{
		SchemaVersion:     providermessages.HostedSMSOperationSchemaVersion,
		OperationID:       req.OperationID,
		MessageID:         req.MessageID,
		LineID:            req.LineID,
		CardID:            req.CardID,
		PrincipalID:       req.PrincipalID,
		GrantID:           req.GrantID,
		Recipient:         req.Recipient,
		Body:              req.Body,
		RequestDigest:     digest,
		State:             providermessages.HostedSMSStatePendingDispatch,
		DeliveryState:     telephony.SMSDeliveryPending,
		AgentID:           presence.AgentID,
		ProcessGeneration: presence.ProcessGeneration,
		RuntimeID:         presence.Fence.RuntimeID,
		RuntimeGeneration: presence.Fence.RuntimeGeneration,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	claimedOp, claimed, claimErr := c.messages.ClaimHostedSMSOperation(op)
	if errors.Is(claimErr, providermessages.ErrOperationIDReused) {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusConflict,
			Body:       map[string]any{"code": "operation_id_reused"},
		}
	}
	if claimErr != nil {
		return providercontrol.HostedSMSResponse{
			StatusCode: http.StatusInternalServerError,
			Body:       map[string]any{"code": "hosted_sms_operation_unavailable"},
		}
	}
	if !claimed {
		return hostedSMSResponseFromOperation(claimedOp)
	}

	// Step 4: Dispatch fenced SendSMS to exact Agent process/runtime/SIM generation.
	wireReq := agentlink.TelephonyRequest{
		SchemaVersion: agentlink.SchemaVersion,
		OperationID:   req.OperationID,
		Action:        agentlink.TelephonySendSMS,
		LineID:        req.LineID,
		CardID:        req.CardID,
		Fence:         presence.Fence,
		PrincipalID:   req.PrincipalID,
		GrantID:       req.GrantID,
		MessageID:     req.MessageID,
		Recipient:     req.Recipient,
		Body:          req.Body,
	}
	wireResp, execErr := c.agents.ExecuteHostedTelephony(ctx, presence.AgentID, presence.ProcessGeneration, wireReq)
	doneAt := c.now().UTC()
	op.UpdatedAt = doneAt

	// Transport/timeout uncertainty after dispatch: persist delivery_unknown
	// with PossiblyDispatched=true and ZERO fabricated KindSubmitted rows.
	if execErr != nil && wireResp.Failure == nil && wireResp.SMSResult == nil {
		if errors.Is(execErr, agentlink.ErrGenerationMismatch) {
			op.State = providermessages.HostedSMSStateRejected
			op.DeliveryState = telephony.SMSDeliveryFailed
			op.ErrorCode = "generation_mismatch"
			_ = c.messages.FinalizeHostedSMSOperation(op, nil, doneAt)
			return providercontrol.HostedSMSResponse{
				StatusCode: http.StatusConflict,
				Body:       map[string]any{"code": "generation_mismatch", "operation_id": op.OperationID},
			}
		}
		if errors.Is(execErr, agentlink.ErrHostedTelephonyUnsupported) {
			op.State = providermessages.HostedSMSStateRejected
			op.DeliveryState = telephony.SMSDeliveryFailed
			op.ErrorCode = "host_offline"
			_ = c.messages.FinalizeHostedSMSOperation(op, nil, doneAt)
			return providercontrol.HostedSMSResponse{
				StatusCode: http.StatusServiceUnavailable,
				Body:       map[string]any{"code": "host_offline", "operation_id": op.OperationID},
			}
		}
		op.State = providermessages.HostedSMSStateDeliveryUnknown
		op.PossiblyDispatched = true
		op.DeliveryState = telephony.SMSDeliveryUnknown
		op.ErrorCode = "delivery_unknown"
		op.Reason = execErr.Error()
		_ = c.messages.FinalizeHostedSMSOperation(op, nil, doneAt)
		return hostedSMSResponseFromOperation(op)
	}

	// Copy typed SMSResult if present.
	if sms := wireResp.SMSResult; sms != nil {
		op.PartsSubmitted = sms.PartsSubmitted
		op.PartsTotal = sms.PartsTotal
		op.PartialFailure = sms.PartialFailure
		op.PossiblyDispatched = sms.PossiblyDispatched
		op.DeliveryState = sms.DeliveryState
		op.Parts = append([]telephony.SMSPartReceipt(nil), sms.Parts...)
		if sms.Reason != "" {
			op.Reason = sms.Reason
		}
		if sms.ErrorCode != "" {
			op.ErrorCode = sms.ErrorCode
		}
	}
	if wireResp.Failure != nil {
		op.ErrorCode = wireResp.Failure.Code
	}

	// Evaluate typed outcome.
	switch {
	case wireResp.Accepted && wireResp.SMSResult != nil && !wireResp.SMSResult.PartialFailure &&
		wireResp.SMSResult.DeliveryState != telephony.SMSDeliveryUnknown && wireResp.SMSResult.PartsSubmitted > 0:
		op.State = providermessages.HostedSMSStateSubmitted
		if op.DeliveryState == "" {
			op.DeliveryState = telephony.SMSDeliverySubmitted
		}
		submitted := confirmedSubmittedEvents(op, presence.ProviderKind, doneAt)
		_ = c.messages.FinalizeHostedSMSOperation(op, submitted, doneAt)
		return hostedSMSResponseFromOperation(op)

	case op.PartialFailure || (op.PartsSubmitted > 0 && op.PartsTotal > 0 && op.PartsSubmitted < op.PartsTotal):
		op.State = providermessages.HostedSMSStatePartialFailure
		op.PartialFailure = true
		op.PossiblyDispatched = true
		if op.DeliveryState == "" {
			op.DeliveryState = telephony.SMSDeliveryUnknown
		}
		// Never fabricate dummy KindSubmitted rows on partial failure.
		_ = c.messages.FinalizeHostedSMSOperation(op, nil, doneAt)
		return hostedSMSResponseFromOperation(op)

	case op.PossiblyDispatched || op.DeliveryState == telephony.SMSDeliveryUnknown:
		op.State = providermessages.HostedSMSStateDeliveryUnknown
		op.PossiblyDispatched = true
		op.DeliveryState = telephony.SMSDeliveryUnknown
		_ = c.messages.FinalizeHostedSMSOperation(op, nil, doneAt)
		return hostedSMSResponseFromOperation(op)

	default:
		// Proven pre-dispatch rejection with zero carrier submission.
		op.State = providermessages.HostedSMSStateRejected
		op.DeliveryState = telephony.SMSDeliveryFailed
		if op.ErrorCode == "" {
			op.ErrorCode = "hosted_sms_rejected"
		}
		_ = c.messages.FinalizeHostedSMSOperation(op, nil, doneAt)
		return hostedSMSResponseFromOperation(op)
	}
}

func confirmedSubmittedEvents(op providermessages.HostedSMSOperation, providerKind string, at time.Time) []providermessages.Event {
	if providerKind == "" {
		providerKind = string(telephony.ProviderWindowsLocalVoWiFi)
	}
	if len(op.Parts) > 0 {
		events := make([]providermessages.Event, 0, len(op.Parts))
		for _, part := range op.Parts {
			if !part.Submitted {
				continue
			}
			ref := strings.TrimSpace(part.Reference)
			if ref == "" {
				ref = op.OperationID
			}
			events = append(events, providermessages.Event{
				SchemaVersion:      providermessages.SchemaVersion,
				EventID:            providermessages.HostedEventID(op.AgentID, op.OperationID+"-part-"+strconv.Itoa(part.PartIndex)),
				LineID:             op.LineID,
				ProviderID:         providerKind,
				ProcessGeneration:  op.ProcessGeneration,
				Kind:               providermessages.KindSubmitted,
				ObservedAt:         at,
				MessageID:          op.MessageID,
				Part:               part.PartIndex + 1,
				Recipient:          op.Recipient,
				Body:               op.Body,
				CallID:             ref,
				PrincipalID:        op.PrincipalID,
				GrantID:            op.GrantID,
				OperationID:        op.OperationID,
				PartsSubmitted:     op.PartsSubmitted,
				PartsTotal:         op.PartsTotal,
				PossiblyDispatched: op.PossiblyDispatched,
				DeliveryState:      op.DeliveryState,
			})
		}
		if len(events) > 0 {
			return events
		}
	}
	return []providermessages.Event{{
		SchemaVersion:      providermessages.SchemaVersion,
		EventID:            providermessages.HostedEventID(op.AgentID, op.OperationID),
		LineID:             op.LineID,
		ProviderID:         providerKind,
		ProcessGeneration:  op.ProcessGeneration,
		Kind:               providermessages.KindSubmitted,
		ObservedAt:         at,
		MessageID:          op.MessageID,
		Part:               1,
		Recipient:          op.Recipient,
		Body:               op.Body,
		CallID:             op.OperationID,
		PrincipalID:        op.PrincipalID,
		GrantID:            op.GrantID,
		OperationID:        op.OperationID,
		PartsSubmitted:     op.PartsSubmitted,
		PartsTotal:         op.PartsTotal,
		PossiblyDispatched: op.PossiblyDispatched,
		DeliveryState:      op.DeliveryState,
	}}
}

func hostedSMSResponseFromOperation(op providermessages.HostedSMSOperation) providercontrol.HostedSMSResponse {
	body := map[string]any{
		"operation_id":        op.OperationID,
		"message_id":          op.MessageID,
		"line_id":             op.LineID,
		"state":               op.State,
		"accepted":            op.State == providermessages.HostedSMSStateSubmitted,
		"parts_submitted":     op.PartsSubmitted,
		"parts_total":         op.PartsTotal,
		"partial_failure":     op.PartialFailure,
		"possibly_dispatched": op.PossiblyDispatched,
		"delivery_state":      op.DeliveryState,
	}
	if len(op.Parts) > 0 {
		body["parts"] = op.Parts
	}
	if op.ErrorCode != "" {
		body["code"] = op.ErrorCode
	}
	if op.Reason != "" {
		body["reason"] = op.Reason
	}
	switch op.State {
	case providermessages.HostedSMSStateSubmitted:
		return providercontrol.HostedSMSResponse{StatusCode: http.StatusOK, Body: body}
	case providermessages.HostedSMSStatePendingDispatch, providermessages.HostedSMSStateDeliveryUnknown, providermessages.HostedSMSStatePartialFailure:
		return providercontrol.HostedSMSResponse{StatusCode: http.StatusAccepted, Body: body}
	default:
		status := http.StatusUnprocessableEntity
		switch op.ErrorCode {
		case "host_offline":
			status = http.StatusServiceUnavailable
		case "generation_mismatch", "card_identity_ambiguous", "operation_id_reused":
			status = http.StatusConflict
		case "host_only":
			status = http.StatusForbidden
		}
		return providercontrol.HostedSMSResponse{StatusCode: status, Body: body}
	}
}

// liveCardClaims fetches the unified cross-transport live ICCID claim registry
// from agentlink.Server when available, falling back cleanly to Statuses() for
// lightweight test stubs.
func (s *Server) liveCardClaims(now time.Time) map[string]agentlink.CardClaimSummary {
	if s.agents == nil {
		return map[string]agentlink.CardClaimSummary{}
	}
	if source, ok := s.agents.(interface {
		LiveCardClaimsAt(time.Time) map[string]agentlink.CardClaimSummary
	}); ok {
		return source.LiveCardClaimsAt(now)
	}
	// Fallback for mock AgentFacts in legacy tests.
	result := make(map[string]agentlink.CardClaimSummary)
	add := func(cardID string, claim agentlink.LiveCardClaim) {
		if cardID == "" {
			return
		}
		sum := result[cardID]
		sum.CardID = cardID
		sum.Claims = append(sum.Claims, claim)
		sum.SharedClaims = append(sum.SharedClaims, claim)
		if len(sum.Claims) > 1 {
			sum.Conflict = true
		}
		result[cardID] = sum
	}
	for _, st := range s.agents.Statuses() {
		if !isTopologyFresh(st, now) {
			continue
		}
		for _, r := range st.Topology.Readers {
			if !r.CardPresent {
				continue
			}
			slots := agentlink.ReaderEUICCs(r)
			if len(slots) == 0 {
				if r.CardID != "" {
					add(r.CardID, agentlink.LiveCardClaim{Kind: agentlink.ClaimReader, AgentID: st.AgentID, ProcessGeneration: st.ProcessGeneration, ReaderName: r.ReaderName, CardID: r.CardID})
				}
				continue
			}
			for _, slot := range slots {
				for _, p := range slot.EUICC.Profiles {
					if p.State == agentlink.EUICCProfileEnabled && p.ICCID != "" {
						add(p.ICCID, agentlink.LiveCardClaim{Kind: agentlink.ClaimEUICCProfile, AgentID: st.AgentID, ProcessGeneration: st.ProcessGeneration, ReaderName: r.ReaderName, CardID: p.ICCID})
					}
				}
			}
		}
		for _, m := range st.Topology.Modems {
			if m.SIM.ICCID != "" && m.SIM.State != "absent" {
				add(m.SIM.ICCID, agentlink.LiveCardClaim{Kind: agentlink.ClaimModem, AgentID: st.AgentID, ProcessGeneration: st.ProcessGeneration, EquipmentID: m.EquipmentID, CardID: m.SIM.ICCID})
			}
		}
		for _, c := range st.Topology.RawUSBRecoveries {
			if c.State == "capture_reserved" && c.CardID != "" {
				add(c.CardID, agentlink.LiveCardClaim{Kind: agentlink.ClaimRawUSB, AgentID: st.AgentID, ProcessGeneration: st.ProcessGeneration, EquipmentID: c.EquipmentID, CardID: c.CardID})
			}
		}
	}
	return result
}

// filterCoexistingCatalogSnapshot suppresses the dormant shadow line in UI
// projections when a cardID has both a non-deleted core_managed line and an
// agent_hosted line in catalog.Lines, without modifying catalog.db or
// Catalog.Revision. Under conflict both lines remain visible so the operator
// explicitly sees card_identity_ambiguous.
func filterCoexistingCatalogSnapshot(catalog linecatalog.Snapshot, claims map[string]agentlink.CardClaimSummary) linecatalog.Snapshot {
	if len(catalog.Lines) == 0 {
		return catalog
	}
	hasManaged := make(map[string]bool)
	hasHosted := make(map[string]bool)
	for _, line := range catalog.Lines {
		if line.Deleted || line.CardID == "" {
			continue
		}
		if line.IsAgentHosted() {
			hasHosted[line.CardID] = true
		} else {
			hasManaged[line.CardID] = true
		}
	}
	filtered := make([]linecatalog.Line, 0, len(catalog.Lines))
	for _, line := range catalog.Lines {
		if !line.Deleted && line.CardID != "" && hasManaged[line.CardID] && hasHosted[line.CardID] {
			summary := claims[line.CardID]
			if !summary.Conflict {
				hostedActive := len(summary.HostedClaims) > 0 && len(summary.SharedClaims) == 0
				if hostedActive && !line.IsAgentHosted() {
					continue
				}
				if len(summary.HostedClaims) == 0 && line.IsAgentHosted() {
					continue
				}
			}
		}
		filtered = append(filtered, line)
	}
	out := catalog
	out.Lines = filtered
	return out
}

func (s *Server) hostedLineProjections(at time.Time, catalog linecatalog.Snapshot) []HostedLineProjection {
	claims := s.liveCardClaims(at)
	catalog = filterCoexistingCatalogSnapshot(catalog, claims)
	projections := make([]HostedLineProjection, 0)
	seen := make(map[string]struct{})

	hostLabelFor := func(agentID, reported string) string {
		if reported != "" {
			return reported
		}
		if s.agentMetadata != nil && agentID != "" {
			if label, _, _ := s.agentMetadata.AgentMetadataFor(agentID); label != "" {
				return label
			}
		}
		return agentID
	}

	for _, line := range catalog.Lines {
		if line.Deleted || !line.IsAgentHosted() {
			continue
		}
		seen[line.ID] = struct{}{}
		proj := HostedLineProjection{
			ID:            line.ID,
			LineID:        line.ID,
			Name:          line.Name,
			CardID:        line.CardID,
			Enabled:       line.Enabled,
			ExecutionMode: string(telephony.ExecutionAgentHosted),
			Management:    string(telephony.ManagementHostOnly),
			ProviderKind:  line.ProviderKind,
			HostAgentID:   line.HostAgentID,
			HostLabel:     hostLabelFor(line.HostAgentID, ""),
			PresenceState: string(hosted.PresenceOffline),
			SMSReady:      false,
			VoiceReady:    false,
			MSISDN:        line.SIM.MSISDN,
		}
		if summary, ok := claims[line.CardID]; ok && len(summary.HostedClaims) > 0 {
			if summary.Conflict {
				first := summary.HostedClaims[0]
				proj.HostAgentID = first.AgentID
				proj.HostLabel = hostLabelFor(first.AgentID, first.HostLabel)
				proj.PresenceState = string(hosted.PresenceConflict)
				proj.SMSReady = false
				proj.VoiceReady = false
				proj.BlockingReason = "card_identity_ambiguous"
				proj.ExecutionRevision = first.Fence.PublicationRevision
			} else if summary.ActiveHosted != nil {
				active := *summary.ActiveHosted
				proj.HostAgentID = active.AgentID
				proj.HostLabel = hostLabelFor(active.AgentID, active.HostLabel)
				proj.PresenceState = active.PresenceState
				proj.SMSReady = active.SMSReady
				proj.VoiceReady = active.VoiceReady
				proj.BlockingReason = active.BlockingReason
				proj.ExecutionRevision = active.Fence.PublicationRevision
				if proj.MSISDN == "" {
					proj.MSISDN = active.MSISDN
				}
				fenceCopy := active.Fence
				proj.Fence = &fenceCopy
			}
		}
		projections = append(projections, proj)
	}

	// Also surface live hosted claims that have not yet been mirrored in catalog (e.g. direct tests).
	for _, summary := range claims {
		if len(summary.HostedClaims) == 0 {
			continue
		}
		first := summary.HostedClaims[0]
		if _, already := seen[first.LineID]; already {
			continue
		}
		seen[first.LineID] = struct{}{}
		proj := HostedLineProjection{
			ID:                first.LineID,
			LineID:            first.LineID,
			Name:              first.DisplayName,
			CardID:            first.CardID,
			Enabled:           true,
			ExecutionMode:     string(telephony.ExecutionAgentHosted),
			Management:        string(telephony.ManagementHostOnly),
			ProviderKind:      first.ProviderKind,
			HostAgentID:       first.AgentID,
			HostLabel:         hostLabelFor(first.AgentID, first.HostLabel),
			PresenceState:     first.PresenceState,
			SMSReady:          first.SMSReady,
			VoiceReady:        first.VoiceReady,
			BlockingReason:    first.BlockingReason,
			ExecutionRevision: first.Fence.PublicationRevision,
			MSISDN:            first.MSISDN,
		}
		if summary.Conflict {
			proj.PresenceState = string(hosted.PresenceConflict)
			proj.SMSReady = false
			proj.VoiceReady = false
			proj.BlockingReason = "card_identity_ambiguous"
		} else if summary.ActiveHosted != nil {
			fenceCopy := summary.ActiveHosted.Fence
			proj.Fence = &fenceCopy
		}
		projections = append(projections, proj)
	}

	sort.Slice(projections, func(i, j int) bool { return projections[i].LineID < projections[j].LineID })
	return projections
}

// hostOnlyStatusForCard checks whether cardID is owned by a host_only line in
// catalog OR claimed live as a hosted line (returning 409 on conflict, 403 on host_only).
func (s *Server) hostOnlyStatusForCard(cardID string) (int, string) {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return 0, ""
	}
	if s.catalog != nil {
		if line, found, err := s.catalog.FindByCardID(cardID); err == nil && found && line.IsHostOnly() {
			return http.StatusForbidden, "host_only"
		}
	}
	if summary, ok := s.liveCardClaims(s.now().UTC())[cardID]; ok && len(summary.HostedClaims) > 0 {
		if summary.Conflict {
			return http.StatusConflict, "card_identity_ambiguous"
		}
		return http.StatusForbidden, "host_only"
	}
	return 0, ""
}

func (s *Server) hostOnlyStatusForLine(lineID string) (int, string) {
	lineID = strings.TrimSpace(lineID)
	if lineID == "" {
		return 0, ""
	}
	if s.catalog != nil {
		if line, err := s.catalog.Get(lineID); err == nil && line.IsHostOnly() {
			return http.StatusForbidden, "host_only"
		}
	}
	if strings.HasPrefix(lineID, hosted.LineIDPrefix) {
		cardID := strings.TrimPrefix(lineID, hosted.LineIDPrefix)
		return s.hostOnlyStatusForCard(cardID)
	}
	return 0, ""
}

// IsHostOnlyCard reports whether cardID belongs to a host_only line (catalog or live hosted claim).
func (s *Server) IsHostOnlyCard(cardID string) bool {
	status, _ := s.hostOnlyStatusForCard(cardID)
	return status == http.StatusForbidden || status == http.StatusConflict
}

// guardHostOnlyLine wraps public HTTP handlers keyed by {lineID} so any
// hardware, cellular, raw-modem, recovery, or deletion request against a
// host_only line fails closed with 403 host_only.
func (s *Server) guardHostOnlyLine(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, code := s.hostOnlyStatusForLine(r.PathValue("lineID")); status != 0 {
			writeJSON(w, status, map[string]string{"code": code})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// guardHostOnlyCardOrLine inspects {lineID}, {cardID}, and (for non-GET JSON
// bodies) top-level card_id/line_id fields BEFORE downstream handlers (including
// SIM PIN prior-receipt shortcuts) while replaying the body cleanly.
func (s *Server) guardHostOnlyCardOrLine(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, code := s.hostOnlyStatusForLine(r.PathValue("lineID")); status != 0 {
			writeJSON(w, status, map[string]string{"code": code})
			return
		}
		if status, code := s.hostOnlyStatusForCard(r.PathValue("cardID")); status != 0 {
			writeJSON(w, status, map[string]string{"code": code})
			return
		}
		if r.Body != nil && r.Body != http.NoBody && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
			raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var probe struct {
					LineID         string `json:"line_id"`
					CardID         string `json:"card_id"`
					ExpectedCardID string `json:"expected_card_id"`
				}
				if json.Unmarshal(raw, &probe) == nil {
					if status, code := s.hostOnlyStatusForLine(probe.LineID); status != 0 {
						writeJSON(w, status, map[string]string{"code": code})
						return
					}
					if status, code := s.hostOnlyStatusForCard(probe.CardID); status != 0 {
						writeJSON(w, status, map[string]string{"code": code})
						return
					}
					if status, code := s.hostOnlyStatusForCard(probe.ExpectedCardID); status != 0 {
						writeJSON(w, status, map[string]string{"code": code})
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// GuardLocalHostOnly protects Core's localMux IPC endpoints (/v1/agent/aka,
// /v1/media/providers, /v1/provider/facts) against mutating or authenticating
// any host_only Agent-hosted line or card.
func GuardLocalHostOnly(catalog *linecatalog.Store, agents *agentlink.Server, next http.Handler) http.Handler {
	checkCard := func(cardID string) bool {
		cardID = strings.TrimSpace(cardID)
		if cardID == "" {
			return false
		}
		if catalog != nil {
			if line, found, err := catalog.FindByCardID(cardID); err == nil && found && line.IsHostOnly() {
				return true
			}
		}
		if agents != nil {
			if summary, ok := agents.LiveCardClaims()[cardID]; ok && len(summary.HostedClaims) > 0 {
				return true
			}
		}
		return false
	}
	checkLine := func(lineID string) bool {
		lineID = strings.TrimSpace(lineID)
		if lineID == "" {
			return false
		}
		if catalog != nil {
			if line, err := catalog.Get(lineID); err == nil {
				return line.IsHostOnly() || checkCard(line.CardID)
			}
		}
		return false
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
			raw, err := io.ReadAll(io.LimitReader(r.Body, 128<<10))
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var probe struct {
					LineID string `json:"line_id"`
					CardID string `json:"card_id"`
					AKA    *struct {
						CardID string `json:"card_id"`
					} `json:"aka"`
				}
				if json.Unmarshal(raw, &probe) == nil {
					blocked := checkLine(probe.LineID) || checkCard(probe.CardID) || (probe.AKA != nil && checkCard(probe.AKA.CardID))
					if blocked {
						if r.URL.Path == "/v1/agent/aka" {
							writeJSON(w, http.StatusForbidden, map[string]any{
								"failure": agentlink.RemoteError{Kind: "rejected", Code: "host_only"},
							})
							return
						}
						writeJSON(w, http.StatusForbidden, map[string]string{"code": "host_only"})
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
