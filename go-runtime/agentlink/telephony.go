package agentlink

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// TelephonyAction discriminates hosted-telephony-v1 commands dispatched by Core
// to a hosting Agent. Phase 1 activates send_sms and observe_status; Phase 2
// adds voice media preparation, call signaling, DTMF, and lease renewal.
type TelephonyAction string

const (
	TelephonySendSMS       TelephonyAction = "send_sms"
	TelephonyObserveStatus TelephonyAction = "observe_status"
	TelephonyPrepareMedia  TelephonyAction = "prepare_media"
	TelephonyStopMedia     TelephonyAction = "stop_media"
	TelephonyDial          TelephonyAction = "dial"
	TelephonyAnswer        TelephonyAction = "answer"
	TelephonyReject        TelephonyAction = "reject"
	TelephonyHangup        TelephonyAction = "hangup"
	TelephonyDTMF          TelephonyAction = "dtmf"
	TelephonyRenewLease    TelephonyAction = "renew_lease"
)

func validTelephonyAction(action TelephonyAction) bool {
	switch action {
	case TelephonySendSMS, TelephonyObserveStatus, TelephonyPrepareMedia, TelephonyStopMedia,
		TelephonyDial, TelephonyAnswer, TelephonyReject, TelephonyHangup, TelephonyDTMF, TelephonyRenewLease:
		return true
	default:
		return false
	}
}

func isUncertainTelephonyAction(action TelephonyAction) bool {
	return action == TelephonySendSMS || action == TelephonyDial || action == TelephonyAnswer
}

func validHostedCallPhase(phase string) bool {
	switch phase {
	case "idle", "preparing", "dialing", "ringing", "ringing_in", "ringing_out",
		"active", "held", "ending", "ending_unknown", "ended", "ended_reconciled",
		"answered_elsewhere", "missed", "rejected", "failed", "stopped":
		return true
	default:
		return false
	}
}

// TelephonyExecutionFence binds every hosted telephony request, response, and
// event to exact host, process, runtime, reader-ownership, SIM-session, card,
// and publication identities.
type TelephonyExecutionFence struct {
	AgentID                   string `json:"agent_id"`
	ProcessGeneration         string `json:"process_generation"`
	RuntimeID                 string `json:"runtime_id"`
	RuntimeGeneration         string `json:"runtime_generation"`
	ReaderOwnershipGeneration uint64 `json:"reader_ownership_generation"`
	SIMSessionGeneration      uint64 `json:"sim_session_generation"`
	CardID                    string `json:"card_id"`
	PublicationRevision       uint64 `json:"publication_revision"`
}

func (f TelephonyExecutionFence) Validate() error {
	if !validIdentifier(f.AgentID) || !validIdentifier(f.ProcessGeneration) ||
		!validIdentifier(f.RuntimeID) || !validIdentifier(f.RuntimeGeneration) {
		return errors.New("invalid telephony execution fence identity")
	}
	if err := telephony.ValidateDecimalICCID(f.CardID); err != nil {
		return fmt.Errorf("invalid telephony execution fence card_id: %w", err)
	}
	if f.PublicationRevision == 0 {
		return errors.New("telephony execution fence publication_revision must be > 0")
	}
	return nil
}

// TelephonyRequest is dispatched by Core to a hosting Agent over
// hosted-telephony-v1.
type TelephonyRequest struct {
	SchemaVersion   int                     `json:"schema_version"`
	OperationID     string                  `json:"operation_id"`
	Action          TelephonyAction         `json:"action"`
	LineID          string                  `json:"line_id"`
	CardID          string                  `json:"card_id"`
	Fence           TelephonyExecutionFence `json:"fence"`
	PrincipalID     string                  `json:"principal_id,omitempty"`
	GrantID         string                  `json:"grant_id,omitempty"`
	MessageID       string                  `json:"message_id,omitempty"`
	Recipient       string                  `json:"recipient,omitempty"`
	Body            string                  `json:"body,omitempty"`
	CallID          string                  `json:"call_id,omitempty"`
	MediaSessionID  string                  `json:"media_session_id,omitempty"`
	MediaToken      string                  `json:"media_token,omitempty"`
	Callee          string                  `json:"callee,omitempty"`
	IncomingEventID string                  `json:"incoming_event_id,omitempty"`
	DTMFSignal      string                  `json:"dtmf_signal,omitempty"`
	DTMFDurationMS  int                     `json:"dtmf_duration_ms,omitempty"`
	ReasonCode      string                  `json:"reason_code,omitempty"`
	LeaseTTLSeconds int                     `json:"lease_ttl_seconds,omitempty"`
	RenewalSeq      uint64                  `json:"renewal_seq,omitempty"`
	CanaryChallenge string                  `json:"canary_challenge,omitempty"`
	AudioFormat     *telephony.AudioFormat  `json:"audio_format,omitempty"`
}

func (req TelephonyRequest) Validate() error {
	if req.SchemaVersion != SchemaVersion || !validIdentifier(req.OperationID) || !validTelephonyAction(req.Action) {
		return errors.New("invalid telephony_request header")
	}
	if err := req.Fence.Validate(); err != nil {
		return err
	}
	if req.CardID != req.Fence.CardID {
		return errors.New("telephony_request card_id mismatches execution fence")
	}
	wantLineID, err := hosted.CanonicalLineID(req.CardID)
	if err != nil || req.LineID != wantLineID {
		return errors.New("telephony_request line_id must be canonical hosted-<ICCID>")
	}
	if req.PrincipalID != "" && !validIdentifier(req.PrincipalID) {
		return errors.New("telephony_request principal_id is invalid")
	}
	if req.GrantID != "" && !validIdentifier(req.GrantID) {
		return errors.New("telephony_request grant_id is invalid")
	}
	if !validDisplayText(req.ReasonCode, 128) {
		return errors.New("telephony_request reason_code is invalid")
	}
	if req.AudioFormat != nil {
		if err := telephony.ValidateHostedRelayFormat(*req.AudioFormat); err != nil {
			return fmt.Errorf("telephony_request audio_format is invalid: %w", err)
		}
	}
	switch req.Action {
	case TelephonySendSMS:
		if !validIdentifier(req.MessageID) || !validTelephone(req.Recipient) || req.Body == "" || len(req.Body) > 8192 {
			return errors.New("telephony_request send_sms payload is invalid")
		}
		if req.MediaToken != "" || req.DTMFSignal != "" || req.CanaryChallenge != "" {
			return errors.New("telephony_request send_sms must not carry voice fields")
		}
	case TelephonyObserveStatus:
		if req.MessageID != "" || req.Recipient != "" || req.Body != "" || req.MediaToken != "" || req.DTMFSignal != "" {
			return errors.New("telephony_request observe_status must not carry mutation payload")
		}
	case TelephonyPrepareMedia:
		if !validIdentifier(req.MediaSessionID) || len(req.MediaToken) < minimumTokenBytes || len(req.MediaToken) > 512 ||
			!validIdentifier(req.CanaryChallenge) {
			return errors.New("telephony_request prepare_media requires media_session_id, media_token, and canary_challenge")
		}
		if req.CallID != "" && !validIdentifier(req.CallID) {
			return errors.New("telephony_request prepare_media call_id is invalid")
		}
		if req.IncomingEventID != "" && !validIdentifier(req.IncomingEventID) {
			return errors.New("telephony_request prepare_media incoming_event_id is invalid")
		}
	case TelephonyStopMedia:
		if !validIdentifier(req.MediaSessionID) || req.MediaToken != "" {
			return errors.New("telephony_request stop_media requires media_session_id without media_token")
		}
		if req.CallID != "" && !validIdentifier(req.CallID) {
			return errors.New("telephony_request stop_media call_id is invalid")
		}
	case TelephonyDial:
		if !validIdentifier(req.CallID) || !validIdentifier(req.MediaSessionID) || !validTelephone(req.Callee) ||
			req.LeaseTTLSeconds < 5 || req.LeaseTTLSeconds > 120 || req.MediaToken != "" {
			return errors.New("telephony_request dial payload is invalid")
		}
	case TelephonyAnswer:
		if !validIdentifier(req.CallID) || !validIdentifier(req.MediaSessionID) || !validIdentifier(req.IncomingEventID) ||
			req.LeaseTTLSeconds < 5 || req.LeaseTTLSeconds > 120 || req.MediaToken != "" {
			return errors.New("telephony_request answer payload is invalid")
		}
	case TelephonyReject:
		if req.CallID == "" && req.IncomingEventID == "" {
			return errors.New("telephony_request reject requires call_id or incoming_event_id")
		}
		if req.CallID != "" && !validIdentifier(req.CallID) {
			return errors.New("telephony_request reject call_id is invalid")
		}
		if req.IncomingEventID != "" && !validIdentifier(req.IncomingEventID) {
			return errors.New("telephony_request reject incoming_event_id is invalid")
		}
		if req.MediaToken != "" {
			return errors.New("telephony_request reject must not carry media_token")
		}
	case TelephonyHangup:
		if !validIdentifier(req.CallID) || req.MediaToken != "" {
			return errors.New("telephony_request hangup requires call_id")
		}
	case TelephonyDTMF:
		if !validIdentifier(req.CallID) || !validDTMFSignal(req.DTMFSignal) ||
			req.DTMFDurationMS < 0 || req.DTMFDurationMS > 5000 || req.MediaToken != "" {
			return errors.New("telephony_request dtmf payload is invalid")
		}
	case TelephonyRenewLease:
		if !validIdentifier(req.CallID) || req.RenewalSeq == 0 ||
			req.LeaseTTLSeconds < 5 || req.LeaseTTLSeconds > 120 || req.MediaToken != "" {
			return errors.New("telephony_request renew_lease payload is invalid")
		}
	}
	return nil
}

// TelephonyResponse is returned by a hosting Agent for one TelephonyRequest.
type TelephonyResponse struct {
	SchemaVersion  int                     `json:"schema_version"`
	RequestID      string                  `json:"request_id"`
	OperationID    string                  `json:"operation_id"`
	Action         TelephonyAction         `json:"action"`
	LineID         string                  `json:"line_id"`
	CardID         string                  `json:"card_id"`
	Fence          TelephonyExecutionFence `json:"fence"`
	Accepted       bool                    `json:"accepted"`
	CallID         string                  `json:"call_id,omitempty"`
	MediaSessionID string                  `json:"media_session_id,omitempty"`
	SMSResult      *telephony.SMSResult    `json:"sms_result,omitempty"`
	DialResult     *telephony.DialResult   `json:"dial_result,omitempty"`
	AnswerResult   *telephony.AnswerResult `json:"answer_result,omitempty"`
	CallPhase      string                  `json:"call_phase,omitempty"`
	PresenceState  string                  `json:"presence_state,omitempty"`
	SMSReady       bool                    `json:"sms_ready,omitempty"`
	VoiceReady     bool                    `json:"voice_ready,omitempty"`
	BlockingReason string                  `json:"blocking_reason,omitempty"`
	RenewalSeq     uint64                  `json:"renewal_seq,omitempty"`
	LeaseExpiresAt *time.Time              `json:"lease_expires_at,omitempty"`
	Failure        *RemoteError            `json:"failure,omitempty"`
}

func (resp TelephonyResponse) Validate() error {
	if resp.SchemaVersion != SchemaVersion || !validIdentifier(resp.RequestID) ||
		!validIdentifier(resp.OperationID) || !validTelephonyAction(resp.Action) {
		return errors.New("invalid telephony_response header")
	}
	if err := resp.Fence.Validate(); err != nil {
		return err
	}
	if resp.CardID != resp.Fence.CardID {
		return errors.New("telephony_response card_id mismatches execution fence")
	}
	wantLineID, err := hosted.CanonicalLineID(resp.CardID)
	if err != nil || resp.LineID != wantLineID {
		return errors.New("telephony_response line_id must be canonical hosted-<ICCID>")
	}
	if resp.CallID != "" && !validIdentifier(resp.CallID) {
		return errors.New("telephony_response call_id is invalid")
	}
	if resp.MediaSessionID != "" && !validIdentifier(resp.MediaSessionID) {
		return errors.New("telephony_response media_session_id is invalid")
	}
	if resp.Failure != nil {
		if err := resp.Failure.Validate(); err != nil {
			return err
		}
		if resp.Accepted {
			return errors.New("telephony_response cannot be both accepted and failed")
		}
	}
	if resp.SMSResult != nil {
		if err := resp.SMSResult.Validate(); err != nil {
			return err
		}
	}
	if resp.DialResult != nil {
		if err := resp.DialResult.Validate(); err != nil {
			return err
		}
	}
	if resp.AnswerResult != nil {
		if err := resp.AnswerResult.Validate(); err != nil {
			return err
		}
	}
	if resp.CallPhase != "" && !validHostedCallPhase(resp.CallPhase) {
		return errors.New("telephony_response call_phase is invalid")
	}
	if resp.PresenceState != "" {
		switch resp.PresenceState {
		case string(hosted.PresenceReady), string(hosted.PresenceDegraded),
			string(hosted.PresenceOffline), string(hosted.PresenceConflict):
		default:
			return errors.New("telephony_response presence_state is invalid")
		}
	}
	if !validDisplayText(resp.BlockingReason, 128) {
		return errors.New("telephony_response blocking_reason is invalid")
	}
	return nil
}

// ValidateFor verifies that a TelephonyResponse matches the exact envelope
// request_id, operation_id, action, line_id, card_id, and full execution fence
// of the originating TelephonyRequest (never trusting request_id correlation alone).
func (resp TelephonyResponse) ValidateFor(requestID string, req TelephonyRequest) error {
	if err := resp.Validate(); err != nil {
		return err
	}
	if !validIdentifier(requestID) || resp.RequestID != requestID {
		return errors.New("telephony_response request_id mismatch")
	}
	if resp.OperationID != req.OperationID || resp.Action != req.Action ||
		resp.LineID != req.LineID || resp.CardID != req.CardID || resp.Fence != req.Fence {
		return errors.New("telephony_response identity or execution fence mismatch")
	}
	if req.CallID != "" && resp.CallID != "" && resp.CallID != req.CallID {
		return errors.New("telephony_response call_id mismatch")
	}
	if req.MediaSessionID != "" && resp.MediaSessionID != "" && resp.MediaSessionID != req.MediaSessionID {
		return errors.New("telephony_response media_session_id mismatch")
	}
	if req.Action == TelephonySendSMS && resp.SMSResult != nil {
		if string(resp.SMSResult.OperationID) != req.OperationID {
			return errors.New("telephony_response sms_result operation_id mismatch")
		}
		if resp.SMSResult.MessageID != "" && string(resp.SMSResult.MessageID) != req.MessageID {
			return errors.New("telephony_response sms_result message_id mismatch")
		}
	}
	if req.Action == TelephonyDial && resp.DialResult != nil {
		if string(resp.DialResult.OperationID) != req.OperationID {
			return errors.New("telephony_response dial_result operation_id mismatch")
		}
		if resp.DialResult.CallID != "" && string(resp.DialResult.CallID) != req.CallID {
			return errors.New("telephony_response dial_result call_id mismatch")
		}
		if resp.DialResult.MediaSessionID != "" && string(resp.DialResult.MediaSessionID) != req.MediaSessionID {
			return errors.New("telephony_response dial_result media_session_id mismatch")
		}
	}
	if req.Action == TelephonyAnswer && resp.AnswerResult != nil {
		if string(resp.AnswerResult.OperationID) != req.OperationID {
			return errors.New("telephony_response answer_result operation_id mismatch")
		}
		if resp.AnswerResult.CallID != "" && string(resp.AnswerResult.CallID) != req.CallID {
			return errors.New("telephony_response answer_result call_id mismatch")
		}
		if resp.AnswerResult.MediaSessionID != "" && string(resp.AnswerResult.MediaSessionID) != req.MediaSessionID {
			return errors.New("telephony_response answer_result media_session_id mismatch")
		}
	}
	if req.Action == TelephonyRenewLease && resp.Accepted && resp.RenewalSeq != 0 && resp.RenewalSeq != req.RenewalSeq {
		return errors.New("telephony_response renewal_seq mismatch")
	}
	return nil
}

// TelephonyEventKind identifies a durable host-originated telephony event.
type TelephonyEventKind string

const (
	TelephonyEventSMSReceived      TelephonyEventKind = "sms_received"
	TelephonyEventSMSDelivery      TelephonyEventKind = "sms_delivery"
	TelephonyEventIncomingCall     TelephonyEventKind = "incoming_call"
	TelephonyEventCallStateChanged TelephonyEventKind = "call_state_changed"
)

// TelephonyEvent is pushed by a hosting Agent from its durable local outbox
// and retried until Core returns a matching TelephonyEventAck.
type TelephonyEvent struct {
	SchemaVersion    int                     `json:"schema_version"`
	OriginEventID    string                  `json:"origin_event_id"`
	OriginProducerID string                  `json:"origin_producer_id,omitempty"`
	Kind             TelephonyEventKind      `json:"kind"`
	LineID           string                  `json:"line_id"`
	CardID           string                  `json:"card_id"`
	ProviderKind     string                  `json:"provider_kind"`
	Fence            TelephonyExecutionFence `json:"fence"`
	ObservedAt       time.Time               `json:"observed_at"`
	Sender           string                  `json:"sender,omitempty"`
	Recipient        string                  `json:"recipient,omitempty"`
	Body             string                  `json:"body,omitempty"`
	MessageID        string                  `json:"message_id,omitempty"`
	OperationID      string                  `json:"operation_id,omitempty"`
	Part             int                     `json:"part,omitempty"`
	DeliveryState    string                  `json:"delivery_state,omitempty"`
	Reference        string                  `json:"reference,omitempty"`
	ErrorCode        string                  `json:"error_code,omitempty"`
	CallID           string                  `json:"call_id,omitempty"`
	IncomingEventID  string                  `json:"incoming_event_id,omitempty"`
	Caller           string                  `json:"caller,omitempty"`
	Callee           string                  `json:"callee,omitempty"`
	CallState        string                  `json:"call_state,omitempty"`
	DiagnosticCode   string                  `json:"diagnostic_code,omitempty"`
	Reconciled       bool                    `json:"reconciled,omitempty"`
}

func (event TelephonyEvent) Validate() error {
	if event.SchemaVersion != SchemaVersion || !validIdentifier(event.OriginEventID) || event.ObservedAt.IsZero() {
		return errors.New("invalid telephony_event header")
	}
	if event.OriginProducerID != "" && !validIdentifier(event.OriginProducerID) {
		return errors.New("invalid telephony_event origin_producer_id")
	}
	if err := event.Fence.Validate(); err != nil {
		return err
	}
	if event.CardID != event.Fence.CardID {
		return errors.New("telephony_event card_id mismatches execution fence")
	}
	wantLineID, err := hosted.CanonicalLineID(event.CardID)
	if err != nil || event.LineID != wantLineID {
		return errors.New("telephony_event line_id must be canonical hosted-<ICCID>")
	}
	pk := telephony.ProviderKind(event.ProviderKind)
	if err := pk.Validate(); err != nil || pk.ExecutionKind() != telephony.ExecutionAgentHosted {
		return errors.New("telephony_event provider_kind is invalid")
	}
	if len(event.Body) > 16<<10 || event.Part < 0 || !validDisplayText(event.Reference, 128) ||
		!validDisplayText(event.ErrorCode, 128) || !validDisplayText(event.DiagnosticCode, 128) {
		return errors.New("telephony_event payload limits exceeded")
	}
	if event.MessageID != "" && !validIdentifier(event.MessageID) {
		return errors.New("telephony_event message_id is invalid")
	}
	if event.OperationID != "" && !validIdentifier(event.OperationID) {
		return errors.New("telephony_event operation_id is invalid")
	}
	if event.CallID != "" && !validIdentifier(event.CallID) {
		return errors.New("telephony_event call_id is invalid")
	}
	if event.IncomingEventID != "" && !validIdentifier(event.IncomingEventID) {
		return errors.New("telephony_event incoming_event_id is invalid")
	}
	if len(event.Caller) > 512 || len(event.Callee) > 512 {
		return errors.New("telephony_event party field exceeds length limit")
	}
	switch event.Kind {
	case TelephonyEventSMSReceived:
		if strings.TrimSpace(event.Sender) == "" || len(event.Sender) > 512 {
			return errors.New("telephony_event sms_received requires sender")
		}
		if event.Body == "" && event.MessageID == "" {
			return errors.New("telephony_event sms_received requires body or message_id")
		}
	case TelephonyEventSMSDelivery:
		if strings.TrimSpace(event.DeliveryState) == "" || (event.MessageID == "" && event.OperationID == "" && event.Reference == "") {
			return errors.New("telephony_event sms_delivery requires delivery_state and correlation id")
		}
	case TelephonyEventIncomingCall:
		if !validIdentifier(event.IncomingEventID) || !validIdentifier(event.CallID) {
			return errors.New("telephony_event incoming_call requires incoming_event_id and call_id")
		}
		if event.CallState != "" && event.CallState != "ringing_in" {
			return errors.New("telephony_event incoming_call call_state must be ringing_in")
		}
	case TelephonyEventCallStateChanged:
		if event.CallID == "" && event.IncomingEventID == "" {
			return errors.New("telephony_event call_state_changed requires call_id or incoming_event_id")
		}
		if !validHostedCallPhase(event.CallState) {
			return errors.New("telephony_event call_state_changed requires valid call_state")
		}
	default:
		return errors.New("invalid telephony_event kind")
	}
	return nil
}

// TelephonyEventAck acknowledges durable ingestion (or duplicate dedupe) of
// one host-originated TelephonyEvent.
type TelephonyEventAck struct {
	SchemaVersion int    `json:"schema_version"`
	OriginEventID string `json:"origin_event_id"`
	Accepted      bool   `json:"accepted"`
	Duplicate     bool   `json:"duplicate,omitempty"`
	Retryable     bool   `json:"retryable,omitempty"`
	Code          string `json:"code,omitempty"`
	CoreMessageID string `json:"core_message_id,omitempty"`
}

func (ack TelephonyEventAck) Validate() error {
	if ack.SchemaVersion != SchemaVersion || !validIdentifier(ack.OriginEventID) {
		return errors.New("invalid telephony_event_ack")
	}
	if ack.Accepted && ack.Retryable {
		return errors.New("telephony_event_ack cannot be both accepted and retryable")
	}
	if ack.Code != "" && !validIdentifier(ack.Code) {
		return errors.New("invalid telephony_event_ack code")
	}
	if ack.CoreMessageID != "" && !validIdentifier(ack.CoreMessageID) {
		return errors.New("invalid telephony_event_ack core_message_id")
	}
	return nil
}

// TelephonyEventDisposition is returned by Core's TelephonyEventSink.
type TelephonyEventDisposition struct {
	Accepted      bool
	Duplicate     bool
	Retryable     bool
	Code          string
	CoreMessageID string
}

// TelephonyEventSink persists durable host-originated telephony events in Core.
type TelephonyEventSink interface {
	AcceptTelephonyEvent(ctx context.Context, agent AgentEventContext, event TelephonyEvent) TelephonyEventDisposition
}

// HostedTelephonyExecutor handles incoming TelephonyRequests on a hosting Agent.
type HostedTelephonyExecutor interface {
	ExecuteTelephony(ctx context.Context, req TelephonyRequest) TelephonyResponse
}

// HostedTelephonyEventSource exposes durable unacknowledged host telephony
// events for Client.Run to push to Core until TelephonyEventAck arrives.
type HostedTelephonyEventSource interface {
	PendingTelephonyEvents(now time.Time, limit int) ([]TelephonyEvent, error)
	AckTelephonyEvent(originEventID, coreMessageID string) error
	RejectTelephonyEvent(originEventID, code string) error
	TelephonyEventWake() <-chan struct{}
}

// ExecuteHostedTelephony dispatches one strictly fenced TelephonyRequest to
// an exact connected Agent process that negotiated hosted-telephony-v1.
func (server *Server) ExecuteHostedTelephony(ctx context.Context, agentID, processGeneration string, request TelephonyRequest) (TelephonyResponse, error) {
	if err := request.Validate(); err != nil {
		return TelephonyResponse{}, err
	}
	if request.Fence.AgentID != agentID || request.Fence.ProcessGeneration != processGeneration {
		return TelephonyResponse{}, ErrGenerationMismatch
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return TelephonyResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return TelephonyResponse{}, ErrGenerationMismatch
	}
	if !featureEnabled(strings.Join(connection.capabilities, ","), HostedTelephonyFeature) {
		return TelephonyResponse{}, ErrHostedTelephonyUnsupported
	}

	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindTelephonyRequest, TelephonyRequest: &request})
	if err != nil {
		if isUncertainTelephonyAction(request.Action) &&
			(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, ErrAgentOffline)) {
			return TelephonyResponse{}, fmt.Errorf("%w: %w", ErrTelephonyUncertain, err)
		}
		return TelephonyResponse{}, err
	}
	if message.TelephonyResult == nil {
		if isUncertainTelephonyAction(request.Action) {
			return TelephonyResponse{}, fmt.Errorf("%w: empty telephony response", ErrTelephonyUncertain)
		}
		return TelephonyResponse{}, errors.New("Agent returned an empty telephony response")
	}
	if err := message.TelephonyResult.ValidateFor(message.RequestID, request); err != nil {
		if isUncertainTelephonyAction(request.Action) {
			return TelephonyResponse{}, fmt.Errorf("%w: %w", ErrTelephonyUncertain, err)
		}
		return TelephonyResponse{}, err
	}
	if message.TelephonyResult.Failure != nil {
		return *message.TelephonyResult, message.TelephonyResult.Failure
	}
	return *message.TelephonyResult, nil
}
