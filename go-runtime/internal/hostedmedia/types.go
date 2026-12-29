// Package hostedmedia owns Core's Agent-hosted voice media relay, atomic
// incoming-call claim election, end-to-end pre-admission duplex canary, and
// caller-progress-driven 5 s lease renewal watchdog.
//
// It intentionally reuses agentmedia.Broker (/v1/agent/media/ws, exact 320-byte
// 8 kHz mono S16LE 20 ms PCM frames) while keeping cellularmedia and legacy
// VoWiFi routes untouched.
package hostedmedia

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/signaling"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	// PCMFrameBytes is the mandatory Core WSS voice relay frame size
	// (8000 Hz * 2 bytes * 20 ms = 320 bytes).
	PCMFrameBytes = 320

	defaultCapacity                = 64
	DefaultPrepareBrowserAttachTTL = 10 * time.Second
	DefaultPrepareTotalTTL         = 20 * time.Second
	DefaultLeaseTTL                = callsafety.DefaultLeaseTTL      // 15 s
	DefaultRenewEvery              = callsafety.DefaultRenewInterval // 5 s
	DefaultProgressTimeout         = 10 * time.Second
	DefaultDownlinkQueueDepth      = 5 // ~100 ms of 20 ms PCM frames
	DefaultWatchdogEvery           = 250 * time.Millisecond
	browserMessageLimit            = 4096
	browserWriteTimeout            = 5 * time.Second
)

// BrowserAuth validates browser sessions and CSRF-protected mutations.
type BrowserAuth interface {
	VerifyBrowserSession(context.Context, *http.Request) (string, error)
	AuthorizeBrowserMutation(*http.Request) (string, error)
}

// Catalog resolves durable line metadata by canonical line ID.
type Catalog interface {
	Get(string) (linecatalog.Line, error)
}

// AgentRuntime is the narrow agentlink.Server contract needed by hostedmedia.
type AgentRuntime interface {
	ResolveHostedLine(lineID, cardID string) (agentlink.HostedLinePresence, error)
	ExecuteHostedTelephony(ctx context.Context, agentID, processGeneration string, request agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error)
}

// CallRecorder persists user-visible hosted call history records using
// transport="vowifi" with agent_hosted provenance.
type CallRecorder interface {
	StartHosted(lineID, callID, direction, peer, providerKind string, at time.Time) error
	ActiveHosted(lineID, callID, providerKind string, at time.Time) error
	FinishHosted(lineID, callID, status string, at time.Time) error
}

// SignalingIssuer issues and revokes single-use per-call WebRTC signaling grants.
type SignalingIssuer interface {
	IssueGrant(req signaling.GrantRequest) (signaling.Grant, error)
	RevokeCall(callID string)
}

// TURNCredentialMinter mints and revokes short-lived per-endpoint TURN REST credentials.
type TURNCredentialMinter interface {
	MintEndpointCredential(callID, accountID, mediaSessionID, endpointRole string, ttl time.Duration) (turnrelay.CredentialGrant, turnrelay.ICEServerDescriptor, error)
	RevokeCall(callID string) []string
}

// Config configures hostedmedia.Service.
type Config struct {
	Context                 context.Context
	Auth                    BrowserAuth
	Catalog                 Catalog
	Agents                  AgentRuntime
	Broker                  *agentmedia.Broker
	Calls                   CallRecorder
	Signaling               SignalingIssuer
	TURN                    TURNCredentialMinter
	PolicyGate              *accesscontrol.PolicyGate
	Now                     func() time.Time
	Capacity                int
	Admit                   func() (func(), error)
	PrepareBrowserAttachTTL time.Duration
	PrepareTotalTTL         time.Duration
	LeaseTTL                time.Duration
	RenewEvery              time.Duration
	ProgressTimeout         time.Duration
	WatchdogEvery           time.Duration
	DownlinkQueueDepth      int
}

// ServiceError maps domain failures cleanly to HTTP status codes and machine codes.
type ServiceError struct {
	Status int
	Code   string
	Detail string
}

func (e *ServiceError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

var (
	ErrAnsweredElsewhere      = &ServiceError{Status: http.StatusConflict, Code: "answered_elsewhere"}
	ErrIncomingAlreadyClaimed = &ServiceError{Status: http.StatusConflict, Code: "incoming_call_already_claimed"}
	ErrMediaNotReady          = &ServiceError{Status: http.StatusPreconditionFailed, Code: "hosted_media_not_ready"}
	ErrAdmissionNotFound      = &ServiceError{Status: http.StatusNotFound, Code: "call_admission_not_found"}
	ErrOwnerLeaseMismatch     = &ServiceError{Status: http.StatusForbidden, Code: "call_owner_lease_mismatch"}
	ErrLineQuarantined        = &ServiceError{Status: http.StatusConflict, Code: "hosted_line_quarantined"}
	ErrPeerEncryptionRequired = &ServiceError{Status: http.StatusForbidden, Code: "peer_encryption_required"}
)

// IncomingCallView is Core's non-secret projection of a ringing or in-flight
// Agent-hosted incoming call served in /v1/browser/ws and /v1/mobile/ws.
type IncomingCallView struct {
	IncomingEventID   string    `json:"incoming_event_id"`
	CallID            string    `json:"call_id"`
	LineID            string    `json:"line_id"`
	CardID            string    `json:"card_id"`
	ProviderKind      string    `json:"provider_kind"`
	HostAgentID       string    `json:"host_agent_id,omitempty"`
	ProcessGeneration string    `json:"process_generation,omitempty"`
	RuntimeID         string    `json:"runtime_id,omitempty"`
	RuntimeGeneration string    `json:"runtime_generation,omitempty"`
	Caller            string    `json:"caller,omitempty"`
	Callee            string    `json:"callee,omitempty"`
	State             string    `json:"state"`
	FirstObservedAt   time.Time `json:"first_observed_at"`
	ObservedAt        time.Time `json:"observed_at"`
	Actionable        bool      `json:"actionable"`
	Blocked           string    `json:"blocked,omitempty"`
	Claiming          bool      `json:"claiming,omitempty"`
	AnsweredElsewhere bool      `json:"answered_elsewhere,omitempty"`
	DiagnosticCode    string    `json:"diagnostic_code,omitempty"`
	ExecutionRevision uint64    `json:"execution_revision,omitempty"`
}

// PrepareRequest initializes a private browser/mobile voice admission for one
// Agent-hosted line (outbound or incoming).
type PrepareRequest struct {
	Account                   string
	Principal                 string // Ephemeral per-login Subject for WS/session ownership
	PrincipalContext          *adminauth.PrincipalContext
	ClientInstance            string
	LineID                    string
	ExpectedCardID            string
	ExpectedExecutionRevision uint64
	Direction                 string // "out" or "in"
	Callee                    string
	IncomingEventID           string
	CallID                    string
	OperationID               string
	MediaPrivacyPolicy        telephony.MediaPrivacyPolicy
	PeerEncryptionRequired    bool
	PreferredTransports       []telephony.TransportTier
}

// PrepareResult returns the private per-claimant admission and media websocket
// capability. InitialTicket is a 32-byte random secret unique to this claimant
// (never derived from incoming_event_id or call_id).
type PrepareResult struct {
	AdmissionID            string                          `json:"admission_id"`
	LineID                 string                          `json:"line_id"`
	CardID                 string                          `json:"card_id"`
	ExecutionKind          string                          `json:"execution_kind"`
	ProviderKind           string                          `json:"provider_kind"`
	Direction              string                          `json:"direction"`
	CallID                 string                          `json:"call_id"`
	OperationID            string                          `json:"operation_id,omitempty"`
	IncomingEventID        string                          `json:"incoming_event_id,omitempty"`
	MediaSessionID         string                          `json:"media_session_id"`
	MediaEpoch             uint64                          `json:"media_epoch,omitempty"`
	OwnerLeaseID           string                          `json:"owner_lease_id"`
	WSPath                 string                          `json:"ws_path"`
	InitialTicket          string                          `json:"initial_ticket"`
	CanaryChallenge        string                          `json:"canary_challenge"`
	AudioFormat            telephony.AudioFormat           `json:"audio_format"`
	TransportTier          telephony.TransportTier         `json:"transport_tier,omitempty"`
	AllowedTransports      []telephony.TransportTier       `json:"allowed_transports,omitempty"`
	MediaPrivacyPolicy     telephony.MediaPrivacyPolicy    `json:"media_privacy_policy,omitempty"`
	PeerEncryptionRequired bool                            `json:"peer_encryption_required,omitempty"`
	SignalingWSPath        string                          `json:"signaling_ws_path,omitempty"`
	SignalingGrant         string                          `json:"signaling_grant,omitempty"`
	SignalingExpiresAt     *time.Time                      `json:"signaling_expires_at,omitempty"`
	ICEServers             []turnrelay.ICEServerDescriptor `json:"ice_servers,omitempty"`
	State                  string                          `json:"state"`
	BrowserAttachUntil     time.Time                       `json:"browser_attach_until"`
	ExpiresAt              time.Time                       `json:"expires_at"`
}

// CommitRequest commits a canary-verified admission into live carrier dial or
// incoming answer.
type CommitRequest struct {
	Principal        string
	PrincipalContext *adminauth.PrincipalContext
	ClientInstance   string
	AdmissionID      string
	Action           string // "dial" or "answer"
	OperationID      string
	OwnerLeaseID     string
	Callee           string
	IncomingEventID  string
}

// CommitResult returns the typed outcome of committing a hosted call admission.
type CommitResult struct {
	AdmissionID    string                  `json:"admission_id"`
	LineID         string                  `json:"line_id"`
	CallID         string                  `json:"call_id"`
	MediaSessionID string                  `json:"media_session_id"`
	OwnerLeaseID   string                  `json:"owner_lease_id"`
	State          string                  `json:"state"`
	CallPhase      string                  `json:"call_phase,omitempty"`
	Code           string                  `json:"code"`
	Reason         string                  `json:"reason,omitempty"`
	DialResult     *telephony.DialResult   `json:"dial_result,omitempty"`
	AnswerResult   *telephony.AnswerResult `json:"answer_result,omitempty"`
	LeaseExpiresAt *time.Time              `json:"lease_expires_at,omitempty"`
}

// ActionRequest executes an in-call or incoming control action scoped to exact
// owner_lease_id (preventing losing claimants from hanging up a winning call).
type ActionRequest struct {
	Principal        string
	PrincipalContext *adminauth.PrincipalContext
	AdmissionID      string
	Action           string // "hangup", "dtmf", "reject", "fallback_wss"
	OperationID      string
	OwnerLeaseID     string
	DTMFSignal       string
	DTMFDurationMS   int
	ReasonCode       string
	IncomingEventID  string
}

// ActionResult reports the outcome of a hosted call action.
type ActionResult struct {
	AdmissionID    string                  `json:"admission_id"`
	CallID         string                  `json:"call_id,omitempty"`
	OperationID    string                  `json:"operation_id,omitempty"`
	MediaSessionID string                  `json:"media_session_id,omitempty"`
	MediaEpoch     uint64                  `json:"media_epoch,omitempty"`
	WSPath         string                  `json:"ws_path,omitempty"`
	InitialTicket  string                  `json:"initial_ticket,omitempty"`
	TransportTier  telephony.TransportTier `json:"transport_tier,omitempty"`
	Action         string                  `json:"action"`
	State          string                  `json:"state"`
	CallPhase      string                  `json:"call_phase,omitempty"`
	Code           string                  `json:"code"`
}

// AdmissionSnapshot is returned by GET /v1/calls/admissions/{admissionID}.
type AdmissionSnapshot struct {
	AdmissionID        string                `json:"admission_id"`
	LineID             string                `json:"line_id"`
	CardID             string                `json:"card_id"`
	ExecutionKind      string                `json:"execution_kind"`
	ProviderKind       string                `json:"provider_kind"`
	Direction          string                `json:"direction"`
	CallID             string                `json:"call_id"`
	IncomingEventID    string                `json:"incoming_event_id,omitempty"`
	MediaSessionID     string                `json:"media_session_id"`
	OwnerLeaseID       string                `json:"owner_lease_id"`
	WSPath             string                `json:"ws_path"`
	AudioFormat        telephony.AudioFormat `json:"audio_format"`
	State              string                `json:"state"`
	CallPhase          string                `json:"call_phase,omitempty"`
	CanaryReady        bool                  `json:"canary_ready"`
	BrowserAttached    bool                  `json:"browser_attached"`
	MediaEpoch         uint64                `json:"media_epoch"`
	ConnectionEpoch    uint64                `json:"connection_epoch"`
	DownlinkDropped    uint64                `json:"downlink_dropped,omitempty"`
	CreatedAt          time.Time             `json:"created_at"`
	BrowserAttachUntil time.Time             `json:"browser_attach_until"`
	ExpiresAt          time.Time             `json:"expires_at"`
	LeaseExpiresAt     *time.Time            `json:"lease_expires_at,omitempty"`
	LastFailure        string                `json:"last_failure,omitempty"`
}

func asServiceError(err error) (*ServiceError, bool) {
	var se *ServiceError
	if errors.As(err, &se) {
		return se, true
	}
	return nil, false
}
