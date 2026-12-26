package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	clientcall "github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/call"
	clientmsg "github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/messaging"
	clientvowifi "github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/vowifi"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func msToTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func timeToMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixMilli()
}

// ---------- 1. clientcore/vowifi stateless JSON bridge ----------

type clientCoreVoWiFiRekeyJSON struct {
	ChildRekeyMinutes int `json:"child_rekey_minutes"`
	IKERekeyMinutes   int `json:"ike_rekey_minutes"`
}

type clientCoreVoWiFiStateJSON struct {
	DesiredEnabled      bool                      `json:"desired_enabled"`
	Status              string                    `json:"status"`
	ActiveAttemptID     uint64                    `json:"active_attempt_id"`
	NextAttemptID       uint64                    `json:"next_attempt_id"`
	ConsecutiveFails    int                       `json:"consecutive_fails"`
	PINLocked           bool                      `json:"pin_locked"`
	CarrierHoldoffEndMs int64                     `json:"carrier_holdoff_end_ms,omitempty"`
	BackoffUntilMs      int64                     `json:"backoff_until_ms,omitempty"`
	USBCooldownUntilMs  int64                     `json:"usb_cooldown_until_ms,omitempty"`
	PermanentCode       string                    `json:"permanent_code,omitempty"`
	LastErrorCode       string                    `json:"last_error_code,omitempty"`
	Rekey               clientCoreVoWiFiRekeyJSON `json:"rekey"`
}

type clientCoreVoWiFiEventJSON struct {
	Kind         string `json:"kind"`
	AttemptID    uint64 `json:"attempt_id,omitempty"`
	Failure      string `json:"failure,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	RetryAfterMs int64  `json:"retry_after_ms,omitempty"`
}

type clientCoreVoWiFiReduceRequest struct {
	Profile               string                    `json:"profile,omitempty"`
	NowMs                 int64                     `json:"now_ms"`
	BaseBackoffMs         int64                     `json:"base_backoff_ms,omitempty"`
	MaxBackoffMs          int64                     `json:"max_backoff_ms,omitempty"`
	USBRecoveryCooldownMs int64                     `json:"usb_recovery_cooldown_ms,omitempty"`
	Rekey                 clientCoreVoWiFiRekeyJSON `json:"rekey"`
	State                 clientCoreVoWiFiStateJSON `json:"state"`
	Event                 clientCoreVoWiFiEventJSON `json:"event"`
}

type clientCoreVoWiFiDirectiveJSON struct {
	Action    string                    `json:"action"`
	AttemptID uint64                    `json:"attempt_id,omitempty"`
	WakeAtMs  int64                     `json:"wake_at_ms,omitempty"`
	Rekey     clientCoreVoWiFiRekeyJSON `json:"rekey"`
	Reason    string                    `json:"reason,omitempty"`
}

// ClientCoreVoWiFiReduce runs one pure deterministic clientcore/vowifi.Reduce step
// defaulting to ProfileAndroid (3s base backoff, 15s USB recovery cooldown,
// carrier Retry-After preservation on manual retry, and disabled rekey 0 preserved).
func ClientCoreVoWiFiReduce(raw []byte) map[string]any {
	var req clientCoreVoWiFiReduceRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	profile := clientvowifi.ProfileAndroid
	if strings.EqualFold(strings.TrimSpace(req.Profile), string(clientvowifi.ProfileWindows)) {
		profile = clientvowifi.ProfileWindows
	}
	cfg := clientvowifi.Config{
		Profile: profile,
		Rekey: clientvowifi.RekeyPolicy{
			ChildRekeyMinutes: req.Rekey.ChildRekeyMinutes,
			IKERekeyMinutes:   req.Rekey.IKERekeyMinutes,
		},
	}
	if req.BaseBackoffMs > 0 {
		cfg.BaseBackoff = time.Duration(req.BaseBackoffMs) * time.Millisecond
	}
	if req.MaxBackoffMs > 0 {
		cfg.MaxBackoff = time.Duration(req.MaxBackoffMs) * time.Millisecond
	}
	if req.USBRecoveryCooldownMs > 0 {
		cfg.USBRecoveryCooldown = time.Duration(req.USBRecoveryCooldownMs) * time.Millisecond
	}

	status := clientvowifi.SupervisorStatus(strings.TrimSpace(req.State.Status))
	if status == "" {
		status = clientvowifi.StatusStopped
	}
	inState := clientvowifi.State{
		DesiredEnabled:    req.State.DesiredEnabled,
		Status:            status,
		ActiveAttemptID:   req.State.ActiveAttemptID,
		NextAttemptID:     req.State.NextAttemptID,
		ConsecutiveFails:  req.State.ConsecutiveFails,
		PINLocked:         req.State.PINLocked,
		CarrierHoldoffEnd: msToTime(req.State.CarrierHoldoffEndMs),
		BackoffUntil:      msToTime(req.State.BackoffUntilMs),
		USBCooldownUntil:  msToTime(req.State.USBCooldownUntilMs),
		PermanentCode:     req.State.PermanentCode,
		LastErrorCode:     req.State.LastErrorCode,
		Rekey: clientvowifi.RekeyPolicy{
			ChildRekeyMinutes: req.State.Rekey.ChildRekeyMinutes,
			IKERekeyMinutes:   req.State.Rekey.IKERekeyMinutes,
		},
	}
	ev := clientvowifi.Event{
		Kind:       clientvowifi.EventKind(strings.TrimSpace(req.Event.Kind)),
		AttemptID:  req.Event.AttemptID,
		Failure:    clientvowifi.FailureClass(strings.TrimSpace(req.Event.Failure)),
		ErrorCode:  req.Event.ErrorCode,
		RetryAfter: time.Duration(req.Event.RetryAfterMs) * time.Millisecond,
	}
	now := msToTime(req.NowMs)
	if now.IsZero() {
		now = time.Now().UTC()
	}

	nextState, dir := clientvowifi.Reduce(cfg, inState, ev, now)
	return map[string]any{
		"ok": true,
		"state": clientCoreVoWiFiStateJSON{
			DesiredEnabled:      nextState.DesiredEnabled,
			Status:              string(nextState.Status),
			ActiveAttemptID:     nextState.ActiveAttemptID,
			NextAttemptID:       nextState.NextAttemptID,
			ConsecutiveFails:    nextState.ConsecutiveFails,
			PINLocked:           nextState.PINLocked,
			CarrierHoldoffEndMs: timeToMs(nextState.CarrierHoldoffEnd),
			BackoffUntilMs:      timeToMs(nextState.BackoffUntil),
			USBCooldownUntilMs:  timeToMs(nextState.USBCooldownUntil),
			PermanentCode:       nextState.PermanentCode,
			LastErrorCode:       nextState.LastErrorCode,
			Rekey: clientCoreVoWiFiRekeyJSON{
				ChildRekeyMinutes: nextState.Rekey.ChildRekeyMinutes,
				IKERekeyMinutes:   nextState.Rekey.IKERekeyMinutes,
			},
		},
		"directive": clientCoreVoWiFiDirectiveJSON{
			Action:    string(dir.Action),
			AttemptID: dir.AttemptID,
			WakeAtMs:  timeToMs(dir.WakeAt),
			Rekey: clientCoreVoWiFiRekeyJSON{
				ChildRekeyMinutes: dir.Rekey.ChildRekeyMinutes,
				IKERekeyMinutes:   dir.Rekey.IKERekeyMinutes,
			},
			Reason: dir.Reason,
		},
	}
}

// ---------- 2. clientcore/call + callsafety stateless JSON bridge ----------

type clientCoreHostLeaseJSON struct {
	CallID                  string `json:"call_id"`
	OperationID             string `json:"operation_id,omitempty"`
	MediaSessionID          string `json:"media_session_id,omitempty"`
	AgentID                 string `json:"agent_id,omitempty"`
	ProcessGeneration       string `json:"process_generation,omitempty"`
	RuntimeID               string `json:"runtime_id,omitempty"`
	RuntimeGeneration       string `json:"runtime_generation,omitempty"`
	LineID                  string `json:"line_id,omitempty"`
	OwnerScope              string `json:"owner_scope"`
	Phase                   string `json:"phase"`
	RenewalSeq              uint64 `json:"renewal_seq,omitempty"`
	CreatedAtMs             int64  `json:"created_at_ms,omitempty"`
	ActivatedAtMs           int64  `json:"activated_at_ms,omitempty"`
	LastRenewedAtMs         int64  `json:"last_renewed_at_ms,omitempty"`
	ControlLeaseExpiresAtMs int64  `json:"control_lease_expires_at_ms,omitempty"`
	LastPeerMediaAtMs       int64  `json:"last_peer_media_at_ms,omitempty"`
	MediaActive             bool   `json:"media_active,omitempty"`
}

type clientCoreQuarantineJSON struct {
	CallID            string `json:"call_id"`
	CallHandleID      string `json:"call_handle_id,omitempty"`
	LineID            string `json:"line_id,omitempty"`
	AgentID           string `json:"agent_id,omitempty"`
	ProcessGeneration string `json:"process_generation,omitempty"`
	State             string `json:"state"`
	LineStatus        string `json:"line_status"`
	EnteredAtMs       int64  `json:"entered_at_ms,omitempty"`
	LastProbeAtMs     int64  `json:"last_probe_at_ms,omitempty"`
	NextProbeAtMs     int64  `json:"next_probe_at_ms,omitempty"`
	ProbeCount        int    `json:"probe_count,omitempty"`
	TeardownRetries   int    `json:"teardown_retries,omitempty"`
	ResetHandleIssued bool   `json:"reset_handle_issued,omitempty"`
	ResetIssuedAtMs   int64  `json:"reset_issued_at_ms,omitempty"`
	ResolvedAtMs      int64  `json:"resolved_at_ms,omitempty"`
	DiagnosticCode    string `json:"diagnostic_code,omitempty"`
	Reconciled        bool   `json:"reconciled,omitempty"`
}

type clientCoreCallStateJSON struct {
	LineID            string                    `json:"line_id"`
	AgentID           string                    `json:"agent_id"`
	ProcessGeneration string                    `json:"process_generation"`
	RuntimeID         string                    `json:"runtime_id"`
	RuntimeGeneration string                    `json:"runtime_generation"`
	ActiveLease       *clientCoreHostLeaseJSON  `json:"active_lease,omitempty"`
	Quarantine        *clientCoreQuarantineJSON `json:"quarantine,omitempty"`
	IncomingEventID   string                    `json:"incoming_event_id,omitempty"`
	IncomingCallID    string                    `json:"incoming_call_id,omitempty"`
	TerminalCalls     []string                  `json:"terminal_calls,omitempty"`
	HandleGen         uint64                    `json:"handle_gen,omitempty"`
	ProbeSeq          uint64                    `json:"probe_seq,omitempty"`
}

type clientCoreCallEventJSON struct {
	Kind            string `json:"kind"`
	CallID          string `json:"call_id,omitempty"`
	OperationID     string `json:"operation_id,omitempty"`
	MediaSessionID  string `json:"media_session_id,omitempty"`
	IncomingEventID string `json:"incoming_event_id,omitempty"`
	OwnerScope      string `json:"owner_scope,omitempty"`
	RenewalSeq      uint64 `json:"renewal_seq,omitempty"`
	ProbeStatus     string `json:"probe_status,omitempty"`
	ResetIdleProven bool   `json:"reset_idle_proven,omitempty"`
}

type clientCoreCallReduceRequest struct {
	NowMs               int64                   `json:"now_ms"`
	LeaseTTLMs          int64                   `json:"lease_ttl_ms,omitempty"`
	RenewIntervalMs     int64                   `json:"renew_interval_ms,omitempty"`
	MediaSilenceGraceMs int64                   `json:"media_silence_grace_ms,omitempty"`
	ProbeIntervalMs     int64                   `json:"probe_interval_ms,omitempty"`
	MaxTeardownRetries  int                     `json:"max_teardown_retries,omitempty"`
	HardCeilingMs       int64                   `json:"hard_ceiling_ms,omitempty"`
	State               clientCoreCallStateJSON `json:"state"`
	Event               clientCoreCallEventJSON `json:"event"`
}

type clientCoreCallDirectiveJSON struct {
	Action           string `json:"action"`
	CallID           string `json:"call_id,omitempty"`
	CallHandleID     string `json:"call_handle_id,omitempty"`
	Admitted         bool   `json:"admitted,omitempty"`
	AnswerCode       string `json:"answer_code,omitempty"`
	LineStatus       string `json:"line_status,omitempty"`
	DiagnosticCode   string `json:"diagnostic_code,omitempty"`
	ScopedHandleOnly bool   `json:"scoped_handle_only,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

func leaseFromJSON(in *clientCoreHostLeaseJSON) *callsafety.HostCallLease {
	if in == nil {
		return nil
	}
	l := callsafety.HostCallLease{
		CallID:                in.CallID,
		OperationID:           in.OperationID,
		MediaSessionID:        in.MediaSessionID,
		AgentID:               in.AgentID,
		ProcessGeneration:     in.ProcessGeneration,
		RuntimeID:             in.RuntimeID,
		RuntimeGeneration:     in.RuntimeGeneration,
		LineID:                in.LineID,
		OwnerScope:            callsafety.OwnerScope(in.OwnerScope),
		Phase:                 callsafety.Phase(in.Phase),
		RenewalSeq:            in.RenewalSeq,
		CreatedAt:             msToTime(in.CreatedAtMs),
		ActivatedAt:           msToTime(in.ActivatedAtMs),
		LastRenewedAt:         msToTime(in.LastRenewedAtMs),
		ControlLeaseExpiresAt: msToTime(in.ControlLeaseExpiresAtMs),
		LastPeerMediaAt:       msToTime(in.LastPeerMediaAtMs),
		MediaActive:           in.MediaActive,
	}
	return &l
}

func leaseToJSON(in *callsafety.HostCallLease) *clientCoreHostLeaseJSON {
	if in == nil {
		return nil
	}
	return &clientCoreHostLeaseJSON{
		CallID:                  in.CallID,
		OperationID:             in.OperationID,
		MediaSessionID:          in.MediaSessionID,
		AgentID:                 in.AgentID,
		ProcessGeneration:       in.ProcessGeneration,
		RuntimeID:               in.RuntimeID,
		RuntimeGeneration:       in.RuntimeGeneration,
		LineID:                  in.LineID,
		OwnerScope:              string(in.OwnerScope),
		Phase:                   string(in.Phase),
		RenewalSeq:              in.RenewalSeq,
		CreatedAtMs:             timeToMs(in.CreatedAt),
		ActivatedAtMs:           timeToMs(in.ActivatedAt),
		LastRenewedAtMs:         timeToMs(in.LastRenewedAt),
		ControlLeaseExpiresAtMs: timeToMs(in.ControlLeaseExpiresAt),
		LastPeerMediaAtMs:       timeToMs(in.LastPeerMediaAt),
		MediaActive:             in.MediaActive,
	}
}

func quarantineFromJSON(in *clientCoreQuarantineJSON) *callsafety.QuarantineRecord {
	if in == nil {
		return nil
	}
	q := callsafety.QuarantineRecord{
		CallID:            in.CallID,
		CallHandleID:      in.CallHandleID,
		LineID:            in.LineID,
		AgentID:           in.AgentID,
		ProcessGeneration: in.ProcessGeneration,
		State:             callsafety.QuarantineState(in.State),
		LineStatus:        callsafety.LineAvailability(in.LineStatus),
		EnteredAt:         msToTime(in.EnteredAtMs),
		LastProbeAt:       msToTime(in.LastProbeAtMs),
		NextProbeAt:       msToTime(in.NextProbeAtMs),
		ProbeCount:        in.ProbeCount,
		TeardownRetries:   in.TeardownRetries,
		ResetHandleIssued: in.ResetHandleIssued,
		ResetIssuedAt:     msToTime(in.ResetIssuedAtMs),
		ResolvedAt:        msToTime(in.ResolvedAtMs),
		DiagnosticCode:    in.DiagnosticCode,
		Reconciled:        in.Reconciled,
	}
	return &q
}

func quarantineToJSON(in *callsafety.QuarantineRecord) *clientCoreQuarantineJSON {
	if in == nil {
		return nil
	}
	return &clientCoreQuarantineJSON{
		CallID:            in.CallID,
		CallHandleID:      in.CallHandleID,
		LineID:            in.LineID,
		AgentID:           in.AgentID,
		ProcessGeneration: in.ProcessGeneration,
		State:             string(in.State),
		LineStatus:        string(in.LineStatus),
		EnteredAtMs:       timeToMs(in.EnteredAt),
		LastProbeAtMs:     timeToMs(in.LastProbeAt),
		NextProbeAtMs:     timeToMs(in.NextProbeAt),
		ProbeCount:        in.ProbeCount,
		TeardownRetries:   in.TeardownRetries,
		ResetHandleIssued: in.ResetHandleIssued,
		ResetIssuedAtMs:   timeToMs(in.ResetIssuedAt),
		ResolvedAtMs:      timeToMs(in.ResolvedAt),
		DiagnosticCode:    in.DiagnosticCode,
		Reconciled:        in.Reconciled,
	}
}

// ClientCoreCallReduce runs one deterministic clientcore/call.Reduce step
// delegating 15s HostLeaseGuard, local-vs-remote arbitration, and bounded 3s/45s
// QuarantineReconciler semantics directly to shared pure-Go clientcore/call.
func ClientCoreCallReduce(raw []byte) map[string]any {
	var req clientCoreCallReduceRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	guard := callsafety.NewHostLeaseGuard()
	if req.LeaseTTLMs > 0 {
		guard.LeaseTTL = time.Duration(req.LeaseTTLMs) * time.Millisecond
	}
	if req.RenewIntervalMs > 0 {
		guard.RenewInterval = time.Duration(req.RenewIntervalMs) * time.Millisecond
	}
	if req.MediaSilenceGraceMs > 0 {
		guard.MediaSilenceGrace = time.Duration(req.MediaSilenceGraceMs) * time.Millisecond
	}
	reconciler := callsafety.NewQuarantineReconciler()
	if req.ProbeIntervalMs > 0 {
		reconciler.ProbeInterval = time.Duration(req.ProbeIntervalMs) * time.Millisecond
	}
	if req.MaxTeardownRetries > 0 {
		reconciler.MaxTeardownRetries = req.MaxTeardownRetries
	}
	if req.HardCeilingMs > 0 {
		reconciler.HardCeiling = time.Duration(req.HardCeilingMs) * time.Millisecond
	}

	termMap := make(map[string]bool, len(req.State.TerminalCalls))
	for _, cid := range req.State.TerminalCalls {
		if cid != "" {
			termMap[cid] = true
		}
	}
	inState := clientcall.LeaseState{
		LineID:            req.State.LineID,
		AgentID:           req.State.AgentID,
		ProcessGeneration: req.State.ProcessGeneration,
		RuntimeID:         req.State.RuntimeID,
		RuntimeGeneration: req.State.RuntimeGeneration,
		ActiveLease:       leaseFromJSON(req.State.ActiveLease),
		Quarantine:        quarantineFromJSON(req.State.Quarantine),
		IncomingEventID:   req.State.IncomingEventID,
		IncomingCallID:    req.State.IncomingCallID,
		TerminalCalls:     termMap,
		HandleGen:         req.State.HandleGen,
		ProbeSeq:          req.State.ProbeSeq,
	}
	ev := clientcall.Event{
		Kind:            clientcall.EventKind(strings.TrimSpace(req.Event.Kind)),
		CallID:          req.Event.CallID,
		OperationID:     req.Event.OperationID,
		MediaSessionID:  req.Event.MediaSessionID,
		IncomingEventID: req.Event.IncomingEventID,
		OwnerScope:      callsafety.OwnerScope(strings.TrimSpace(req.Event.OwnerScope)),
		RenewalSeq:      req.Event.RenewalSeq,
		ProbeStatus:     callsafety.CarrierProbeStatus(strings.TrimSpace(req.Event.ProbeStatus)),
		ResetIdleProven: req.Event.ResetIdleProven,
	}
	now := msToTime(req.NowMs)
	if now.IsZero() {
		now = time.Now().UTC()
	}

	nextState, dir := clientcall.Reduce(guard, reconciler, inState, ev, now)
	termList := make([]string, 0, len(nextState.TerminalCalls))
	for cid := range nextState.TerminalCalls {
		termList = append(termList, cid)
	}
	return map[string]any{
		"ok":         true,
		"line_ready": nextState.LineReady(),
		"state": clientCoreCallStateJSON{
			LineID:            nextState.LineID,
			AgentID:           nextState.AgentID,
			ProcessGeneration: nextState.ProcessGeneration,
			RuntimeID:         nextState.RuntimeID,
			RuntimeGeneration: nextState.RuntimeGeneration,
			ActiveLease:       leaseToJSON(nextState.ActiveLease),
			Quarantine:        quarantineToJSON(nextState.Quarantine),
			IncomingEventID:   nextState.IncomingEventID,
			IncomingCallID:    nextState.IncomingCallID,
			TerminalCalls:     termList,
			HandleGen:         nextState.HandleGen,
			ProbeSeq:          nextState.ProbeSeq,
		},
		"directive": clientCoreCallDirectiveJSON{
			Action:           string(dir.Action),
			CallID:           dir.CallID,
			CallHandleID:     dir.CallHandleID,
			Admitted:         dir.Admitted,
			AnswerCode:       string(dir.AnswerCode),
			LineStatus:       string(dir.LineStatus),
			DiagnosticCode:   dir.DiagnosticCode,
			ScopedHandleOnly: dir.ScopedHandleOnly,
			Reason:           dir.Reason,
		},
	}
}

// ---------- 3. clientcore/messaging stateless JSON bridge ----------

type clientCoreMessagingRequest struct {
	Op                      string                   `json:"op"` // "prepare_dispatch" | "reconcile_raw_outcome"
	NowMs                   int64                    `json:"now_ms"`
	Records                 []clientmsg.Intent       `json:"records,omitempty"`
	OperationID             string                   `json:"operation_id,omitempty"`
	MessageID               string                   `json:"message_id,omitempty"`
	LineID                  string                   `json:"line_id,omitempty"`
	CardID                  string                   `json:"card_id,omitempty"`
	Recipient               string                   `json:"recipient,omitempty"`
	Body                    string                   `json:"body,omitempty"`
	ConfirmedUncertainIDs   []string                 `json:"confirmed_uncertain_ids,omitempty"`
	RawOutcomeJSON          string                   `json:"raw_outcome_json,omitempty"`
	TransportError          string                   `json:"transport_error,omitempty"`
	ProvenPreDispatchReject bool                     `json:"proven_pre_dispatch_reject,omitempty"`
}

// ClientCoreMessagingOp executes stateless pre-dispatch SMS intent admission
// (including Android's all-outstanding-uncertain-IDs guard) and fail-closed
// post-dispatch outcome reconciliation using shared clientcore/messaging.
func ClientCoreMessagingOp(raw []byte) map[string]any {
	var req clientCoreMessagingRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	store := clientmsg.NewMemoryStore()
	for _, rec := range req.Records {
		if rec.ContentDigest == "" && rec.LineID != "" && rec.CardID != "" && rec.Recipient != "" {
			rec.ContentDigest = clientmsg.ComputeContentDigest(rec.LineID, rec.CardID, rec.Recipient, rec.Body)
		}
		_ = store.Put(rec)
	}
	reconciler := clientmsg.NewReconciler(store)
	now := msToTime(req.NowMs)
	if now.IsZero() {
		now = time.Now().UTC()
	}

	switch strings.TrimSpace(req.Op) {
	case "prepare_dispatch":
		confirmed := make([]telephony.OperationID, 0, len(req.ConfirmedUncertainIDs))
		for _, id := range req.ConfirmedUncertainIDs {
			if clean := strings.TrimSpace(id); clean != "" {
				confirmed = append(confirmed, telephony.OperationID(clean))
			}
		}
		intent, outstanding, created, err := reconciler.PrepareDispatch(clientmsg.PrepareRequest{
			OperationID:           telephony.OperationID(strings.TrimSpace(req.OperationID)),
			MessageID:             telephony.MessageID(strings.TrimSpace(req.MessageID)),
			LineID:                req.LineID,
			CardID:                req.CardID,
			Recipient:             req.Recipient,
			Body:                  req.Body,
			ConfirmedUncertainIDs: confirmed,
		}, now)
		if err != nil {
			code := "prepare_dispatch_failed"
			switch {
			case errors.Is(err, clientmsg.ErrUncertainDuplicateBlocked):
				code = "uncertain_sms_duplicate_blocked"
			case errors.Is(err, clientmsg.ErrOperationIDReused):
				code = "operation_id_reused"
			case errors.Is(err, clientmsg.ErrInvalidIntent):
				code = "invalid_sms_intent"
			}
			outIDs := make([]string, 0, len(outstanding))
			for _, id := range outstanding {
				outIDs = append(outIDs, string(id))
			}
			return map[string]any{
				"ok":                        false,
				"code":                      code,
				"error":                     err.Error(),
				"outstanding_uncertain_ids": outIDs,
			}
		}
		return map[string]any{
			"ok":      true,
			"created": created,
			"intent":  intent,
		}

	case "reconcile_raw_outcome":
		var transportErr error
		if strings.TrimSpace(req.TransportError) != "" {
			transportErr = errors.New(strings.TrimSpace(req.TransportError))
		}
		intent, err := reconciler.ReconcileRawOutcomeJSON(
			telephony.OperationID(strings.TrimSpace(req.OperationID)),
			[]byte(req.RawOutcomeJSON),
			transportErr,
			req.ProvenPreDispatchReject,
			now,
		)
		if err != nil {
			code := "reconcile_outcome_failed"
			if errors.Is(err, clientmsg.ErrIntentNotFound) {
				code = "sms_intent_not_found"
			}
			return map[string]any{"ok": false, "code": code, "error": err.Error()}
		}
		return map[string]any{
			"ok":     true,
			"intent": intent,
		}

	default:
		return map[string]any{"ok": false, "code": "unsupported_messaging_op", "error": "unsupported op"}
	}
}
