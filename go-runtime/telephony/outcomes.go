package telephony

import (
	"context"
	"errors"
	"fmt"
)

var (
	// ErrInvalidOutcome indicates an invalid telephony enum or outcome payload.
	ErrInvalidOutcome = errors.New("invalid telephony outcome or policy")
	// ErrHalfDuplexUnsupported indicates voice admission requires full-duplex audio.
	ErrHalfDuplexUnsupported = errors.New("voice endpoint does not support full-duplex audio")
)

// ExecutionKind discriminates where carrier signaling and hardware execution
// run for a line in MDD's unified catalog.
type ExecutionKind string

const (
	ExecutionCoreManaged ExecutionKind = "core_managed"
	ExecutionAgentHosted ExecutionKind = "agent_hosted"
)

// Valid reports whether ExecutionKind is a recognized value.
func (k ExecutionKind) Valid() bool {
	return k == ExecutionCoreManaged || k == ExecutionAgentHosted
}

// Validate returns an error if ExecutionKind is unrecognized.
func (k ExecutionKind) Validate() error {
	if !k.Valid() {
		return fmt.Errorf("%w: unknown execution_kind %q", ErrInvalidOutcome, k)
	}
	return nil
}

// ManagementMode declares whether remote Core/WebUI clients may manage
// underlying hardware/eSIM/proxy settings or whether management is locked to
// the hosting Agent.
type ManagementMode string

const (
	ManagementCoreManaged ManagementMode = "core_managed"
	ManagementHostOnly    ManagementMode = "host_only"
)

// Valid reports whether ManagementMode is a recognized value.
func (m ManagementMode) Valid() bool {
	return m == ManagementCoreManaged || m == ManagementHostOnly
}

// Validate returns an error if ManagementMode is unrecognized.
func (m ManagementMode) Validate() error {
	if !m.Valid() {
		return fmt.Errorf("%w: unknown management_mode %q", ErrInvalidOutcome, m)
	}
	return nil
}

// ProviderKind identifies the concrete carrier execution backend behind a line.
type ProviderKind string

const (
	ProviderCoreVoWiFi           ProviderKind = "core_vowifi"
	ProviderCoreCellular         ProviderKind = "core_cellular"
	ProviderWindowsLocalVoWiFi   ProviderKind = "windows_local_vowifi"
	ProviderAndroidLocalVoWiFi   ProviderKind = "android_local_vowifi"
	ProviderPhoneLinkInternalSIM ProviderKind = "phonelink_internal_sim"
)

// Valid reports whether ProviderKind is a recognized value.
func (p ProviderKind) Valid() bool {
	switch p {
	case ProviderCoreVoWiFi, ProviderCoreCellular, ProviderWindowsLocalVoWiFi,
		ProviderAndroidLocalVoWiFi, ProviderPhoneLinkInternalSIM:
		return true
	default:
		return false
	}
}

// Validate returns an error if ProviderKind is unrecognized.
func (p ProviderKind) Validate() error {
	if !p.Valid() {
		return fmt.Errorf("%w: unknown provider_kind %q", ErrInvalidOutcome, p)
	}
	return nil
}

// ExecutionKind returns the execution ownership model implied by ProviderKind.
func (p ProviderKind) ExecutionKind() ExecutionKind {
	switch p {
	case ProviderCoreVoWiFi, ProviderCoreCellular:
		return ExecutionCoreManaged
	case ProviderWindowsLocalVoWiFi, ProviderAndroidLocalVoWiFi, ProviderPhoneLinkInternalSIM:
		return ExecutionAgentHosted
	default:
		return ""
	}
}

// TransportTier represents one tier in MDD's pluggable voice media fallback
// ladder (WebRTC Direct -> WebRTC TURN -> Core WSS PCM).
type TransportTier string

const (
	TransportWebRTCDirect TransportTier = "webrtc_direct"
	TransportWebRTCTURN   TransportTier = "webrtc_turn"
	TransportCoreWSS      TransportTier = "core_wss"
)

// Valid reports whether TransportTier is a recognized value.
func (t TransportTier) Valid() bool {
	switch t {
	case TransportWebRTCDirect, TransportWebRTCTURN, TransportCoreWSS:
		return true
	default:
		return false
	}
}

// Validate returns an error if TransportTier is unrecognized.
func (t TransportTier) Validate() error {
	if !t.Valid() {
		return fmt.Errorf("%w: unknown transport_tier %q", ErrInvalidOutcome, t)
	}
	return nil
}

// MediaPrivacyPolicy governs whether endpoints may expose direct host/srflx
// ICE candidates or must stay strictly relayed (RFC 8828 / family IP privacy).
type MediaPrivacyPolicy string

const (
	MediaPrivacyDirectAllowed MediaPrivacyPolicy = "direct_allowed"
	MediaPrivacyRelayOnly     MediaPrivacyPolicy = "relay_only"
)

// Valid reports whether MediaPrivacyPolicy is a recognized value.
func (p MediaPrivacyPolicy) Valid() bool {
	return p == MediaPrivacyDirectAllowed || p == MediaPrivacyRelayOnly
}

// Validate returns an error if MediaPrivacyPolicy is unrecognized.
func (p MediaPrivacyPolicy) Validate() error {
	if !p.Valid() {
		return fmt.Errorf("%w: unknown media_privacy_policy %q", ErrInvalidOutcome, p)
	}
	return nil
}

// AllowsTier reports whether the privacy policy permits the given TransportTier.
func (p MediaPrivacyPolicy) AllowsTier(tier TransportTier) bool {
	if !p.Valid() || !tier.Valid() {
		return false
	}
	if p == MediaPrivacyRelayOnly && tier == TransportWebRTCDirect {
		return false
	}
	return true
}

// VoiceCapabilities reports independent downlink and uplink media readiness so
// half-duplex degradation is never silently misrepresented as full-duplex voice.
type VoiceCapabilities struct {
	DownlinkReady bool `json:"downlink_ready"`
	UplinkReady   bool `json:"uplink_ready"`
}

// FullDuplexReady reports whether both downlink and uplink paths are ready.
func (c VoiceCapabilities) FullDuplexReady() bool {
	return c.DownlinkReady && c.UplinkReady
}

// HalfDuplexOnly reports whether only one voice direction is ready.
func (c VoiceCapabilities) HalfDuplexOnly() bool {
	return c.DownlinkReady != c.UplinkReady
}

// DialOutcomeCode is the machine-readable result of a dial or remote dispatch
// admission attempt.
type DialOutcomeCode string

const (
	DialOutcomeAdmitted            DialOutcomeCode = "admitted"
	DialOutcomeDispatchedUncertain DialOutcomeCode = "dispatched_uncertain"
	DialOutcomeRejected            DialOutcomeCode = "rejected"
	DialOutcomeHostOffline         DialOutcomeCode = "host_offline"
	DialOutcomeGenerationMismatch  DialOutcomeCode = "generation_mismatch"
	DialOutcomeConflict            DialOutcomeCode = "conflict"
)

// Valid reports whether DialOutcomeCode is a recognized value.
func (c DialOutcomeCode) Valid() bool {
	switch c {
	case DialOutcomeAdmitted, DialOutcomeDispatchedUncertain, DialOutcomeRejected,
		DialOutcomeHostOffline, DialOutcomeGenerationMismatch, DialOutcomeConflict:
		return true
	default:
		return false
	}
}

// Validate returns an error if DialOutcomeCode is unrecognized.
func (c DialOutcomeCode) Validate() error {
	if !c.Valid() {
		return fmt.Errorf("%w: unknown dial_outcome_code %q", ErrInvalidOutcome, c)
	}
	return nil
}

// ProhibitsAutomaticRetry reports whether the carrier may already have
// received or admitted the paid call, forbidding automatic retry.
func (c DialOutcomeCode) ProhibitsAutomaticRetry() bool {
	return c == DialOutcomeAdmitted || c == DialOutcomeDispatchedUncertain
}

// DialResult captures the typed outcome of a voice dial attempt across Core
// and hosted Agents.
type DialResult struct {
	OperationID    OperationID        `json:"operation_id"`
	CallID         CallID             `json:"call_id,omitempty"`
	MediaSessionID MediaSessionID     `json:"media_session_id,omitempty"`
	Code           DialOutcomeCode    `json:"code"`
	SIPCode        int                `json:"sip_code,omitempty"`
	Reason         string             `json:"reason,omitempty"`
	RetryAfterMS   int64              `json:"retry_after_ms,omitempty"`
	EndingUnknown  bool               `json:"ending_unknown,omitempty"`
	Capabilities   *VoiceCapabilities `json:"capabilities,omitempty"`
}

// Validate checks structural invariants on DialResult.
func (r DialResult) Validate() error {
	if err := r.OperationID.Validate(); err != nil {
		return err
	}
	if err := r.Code.Validate(); err != nil {
		return err
	}
	if r.Code == DialOutcomeAdmitted && r.CallID == "" {
		return fmt.Errorf("%w: admitted dial result requires call_id", ErrInvalidOutcome)
	}
	if r.CallID != "" {
		if err := r.CallID.Validate(); err != nil {
			return err
		}
	}
	if r.MediaSessionID != "" {
		if err := r.MediaSessionID.Validate(); err != nil {
			return err
		}
	}
	if r.SIPCode < 0 || r.SIPCode > 699 {
		return fmt.Errorf("%w: sip_code %d out of range", ErrInvalidOutcome, r.SIPCode)
	}
	if r.RetryAfterMS < 0 {
		return fmt.Errorf("%w: retry_after_ms %d must be non-negative", ErrInvalidOutcome, r.RetryAfterMS)
	}
	return nil
}

// ProhibitsAutomaticRetry reports whether automatic re-dialing is forbidden.
func (r DialResult) ProhibitsAutomaticRetry() bool {
	return r.Code.ProhibitsAutomaticRetry() || r.EndingUnknown
}

// AnswerOutcomeCode is the typed result of answering an incoming call across
// Core, Windows, and Android executors.
type AnswerOutcomeCode string

const (
	AnswerOutcomeAccepted               AnswerOutcomeCode = "accepted"
	AnswerOutcomePreAnswerFailed        AnswerOutcomeCode = "pre_answer_failed"
	AnswerOutcomeEndedAfterAttachFailed AnswerOutcomeCode = "ended_after_attach_failure"
	AnswerOutcomeEndingUnknown          AnswerOutcomeCode = "ending_unknown"
	AnswerOutcomeAnsweredElsewhere      AnswerOutcomeCode = "answered_elsewhere"
)

// Valid reports whether AnswerOutcomeCode is a recognized value.
func (c AnswerOutcomeCode) Valid() bool {
	switch c {
	case AnswerOutcomeAccepted, AnswerOutcomePreAnswerFailed, AnswerOutcomeEndedAfterAttachFailed,
		AnswerOutcomeEndingUnknown, AnswerOutcomeAnsweredElsewhere:
		return true
	default:
		return false
	}
}

// Validate returns an error if AnswerOutcomeCode is unrecognized.
func (c AnswerOutcomeCode) Validate() error {
	if !c.Valid() {
		return fmt.Errorf("%w: unknown answer_outcome_code %q", ErrInvalidOutcome, c)
	}
	return nil
}

// AnswerResult captures the typed outcome of answering an exact incoming call.
type AnswerResult struct {
	OperationID    OperationID        `json:"operation_id"`
	CallID         CallID             `json:"call_id,omitempty"`
	MediaSessionID MediaSessionID     `json:"media_session_id,omitempty"`
	Code           AnswerOutcomeCode  `json:"code"`
	Reason         string             `json:"reason,omitempty"`
	EndingUnknown  bool               `json:"ending_unknown,omitempty"`
	Capabilities   *VoiceCapabilities `json:"capabilities,omitempty"`
}

// Validate checks structural invariants on AnswerResult, enforcing full-duplex
// readiness whenever an accepted answer reports explicit VoiceCapabilities.
func (r AnswerResult) Validate() error {
	if err := r.OperationID.Validate(); err != nil {
		return err
	}
	if err := r.Code.Validate(); err != nil {
		return err
	}
	if r.Code == AnswerOutcomeAccepted && r.CallID == "" {
		return fmt.Errorf("%w: accepted answer result requires call_id", ErrInvalidOutcome)
	}
	if r.CallID != "" {
		if err := r.CallID.Validate(); err != nil {
			return err
		}
	}
	if r.MediaSessionID != "" {
		if err := r.MediaSessionID.Validate(); err != nil {
			return err
		}
	}
	if r.Code == AnswerOutcomeAccepted && r.Capabilities != nil && !r.Capabilities.FullDuplexReady() {
		return fmt.Errorf("%w: %w", ErrInvalidOutcome, ErrHalfDuplexUnsupported)
	}
	return nil
}

// ValidateHostedRelayFormat enforces Phase 2's strict 8 kHz mono S16LE 20 ms
// (320-byte) Core WSS relay wire contract (rejecting 16 kHz frames).
func ValidateHostedRelayFormat(format AudioFormat) error {
	if err := format.Validate(); err != nil {
		return err
	}
	if format != PCM8kMono20ms() {
		return fmt.Errorf("%w: hosted Core WSS relay requires 8000 Hz mono pcm_s16le 20ms (320 bytes), got %d Hz", ErrInvalidAudioFormat, format.SampleRateHz)
	}
	return nil
}

// RequireFullDuplexVoice checks that both downlink and uplink paths are ready.
func RequireFullDuplexVoice(caps VoiceCapabilities) error {
	if !caps.FullDuplexReady() {
		return fmt.Errorf("%w: downlink_ready=%t uplink_ready=%t", ErrHalfDuplexUnsupported, caps.DownlinkReady, caps.UplinkReady)
	}
	return nil
}

// VoiceDialRequest carries a typed outbound voice call request.
type VoiceDialRequest struct {
	OperationID    OperationID
	CallID         CallID
	MediaSessionID MediaSessionID
	Callee         string
	AudioFormat    AudioFormat
	Endpoint       AudioEndpoint
}

// VoiceAnswerRequest carries a typed incoming voice answer request.
type VoiceAnswerRequest struct {
	OperationID    OperationID
	CallID         CallID
	MediaSessionID MediaSessionID
	AudioFormat    AudioFormat
	Endpoint       AudioEndpoint
}

// VoiceRejectRequest carries a typed incoming voice rejection request.
type VoiceRejectRequest struct {
	OperationID OperationID
	CallID      CallID
	ReasonCode  string
}

// VoiceHangupRequest carries a typed call hangup request.
type VoiceHangupRequest struct {
	OperationID OperationID
	CallID      CallID
	ReasonCode  string
}

// VoiceDTMFRequest carries a typed DTMF tone request.
type VoiceDTMFRequest struct {
	OperationID OperationID
	CallID      CallID
	Signal      string
	DurationMS  int
}

// VoiceExecutor defines the platform-neutral carrier voice execution seam
// decoupled from concrete audio transports (local WASAPI/Android audio, Core
// WSS PCM relay, or Phase 3 WebRTC).
type VoiceExecutor interface {
	Capabilities() VoiceCapabilities
	Dial(ctx context.Context, req VoiceDialRequest) (DialResult, error)
	Answer(ctx context.Context, req VoiceAnswerRequest) (AnswerResult, error)
	Reject(ctx context.Context, req VoiceRejectRequest) error
	Hangup(ctx context.Context, req VoiceHangupRequest) error
	SendDTMF(ctx context.Context, req VoiceDTMFRequest) error
}

// SMSDeliveryState constants standardize persisted SMS dispatch states.
const (
	SMSDeliveryPending   = "pending"
	SMSDeliverySubmitted = "submitted"
	SMSDeliveryDelivered = "delivered"
	SMSDeliveryFailed    = "failed"
	SMSDeliveryUnknown   = "delivery_unknown"
)

// SMSPartReceipt records the per-segment submission and delivery outcome of a
// single or multipart SMS so partial failures never trigger automatic whole-
// message paid retries.
type SMSPartReceipt struct {
	PartIndex          int    `json:"part_index"`
	Submitted          bool   `json:"submitted"`
	Reference          string `json:"reference,omitempty"`
	DeliveryState      string `json:"delivery_state,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
	PossiblyDispatched bool   `json:"possibly_dispatched,omitempty"`
}

// SMSResult captures the typed outcome of an outbound SMS dispatch, preserving
// partial multipart progress and uncertain carrier submission states.
type SMSResult struct {
	OperationID        OperationID      `json:"operation_id"`
	MessageID          MessageID        `json:"message_id,omitempty"`
	PartsSubmitted     int              `json:"parts_submitted"`
	PartsTotal         int              `json:"parts_total"`
	PartialFailure     bool             `json:"partial_failure,omitempty"`
	PossiblyDispatched bool             `json:"possibly_dispatched,omitempty"`
	DeliveryState      string           `json:"delivery_state,omitempty"`
	ErrorCode          string           `json:"error_code,omitempty"`
	Reason             string           `json:"reason,omitempty"`
	Parts              []SMSPartReceipt `json:"parts,omitempty"`
}

// Validate checks structural invariants on SMSResult.
func (r SMSResult) Validate() error {
	if err := r.OperationID.Validate(); err != nil {
		return err
	}
	if r.MessageID != "" {
		if err := r.MessageID.Validate(); err != nil {
			return err
		}
	}
	if r.PartsSubmitted < 0 || r.PartsTotal < 0 {
		return fmt.Errorf("%w: sms part counts must be non-negative", ErrInvalidOutcome)
	}
	if r.PartsTotal > 0 && r.PartsSubmitted > r.PartsTotal {
		return fmt.Errorf("%w: parts_submitted %d exceeds parts_total %d", ErrInvalidOutcome, r.PartsSubmitted, r.PartsTotal)
	}
	seen := make(map[int]struct{}, len(r.Parts))
	for _, part := range r.Parts {
		if part.PartIndex < 0 {
			return fmt.Errorf("%w: negative sms part_index %d", ErrInvalidOutcome, part.PartIndex)
		}
		if r.PartsTotal > 0 && part.PartIndex >= r.PartsTotal {
			return fmt.Errorf("%w: sms part_index %d out of range for parts_total %d", ErrInvalidOutcome, part.PartIndex, r.PartsTotal)
		}
		if _, exists := seen[part.PartIndex]; exists {
			return fmt.Errorf("%w: duplicate sms part_index %d", ErrInvalidOutcome, part.PartIndex)
		}
		seen[part.PartIndex] = struct{}{}
	}
	return nil
}

// ProhibitsAutomaticRetry reports whether any part was submitted or may have
// been dispatched to the carrier, forbidding automatic paid retries.
func (r SMSResult) ProhibitsAutomaticRetry() bool {
	if r.PossiblyDispatched || r.PartialFailure || r.PartsSubmitted > 0 || r.DeliveryState == SMSDeliveryUnknown {
		return true
	}
	for _, part := range r.Parts {
		if part.Submitted || part.PossiblyDispatched || part.DeliveryState == SMSDeliveryUnknown {
			return true
		}
	}
	return false
}
