package agentlink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	// WebRTCMediaFeature is negotiated strictly via HTTP upgrade headers
	// (X-MDD-Agent-Capabilities / X-MDD-Agent-Features), leaving Hello v1 and
	// hello_ack 100% unchanged for rolling compatibility.
	WebRTCMediaFeature = "webrtc-media-v1"

	MaxMediaSignalSDPBytes       = 32 << 10 // 32 KiB raw SDP ceiling
	MaxMediaSignalSDPLines       = 256      // 256 SDP line ceiling
	MaxMediaSignalCandidateBytes = 1024     // 1 KiB trickled candidate ceiling
	MaxMediaSignalWireBytes      = maximumMessage
)

var (
	// ErrWebRTCMediaUnsupported signals the connected Agent did not negotiate webrtc-media-v1.
	ErrWebRTCMediaUnsupported = errors.New("Agent does not support webrtc-media-v1")
	// ErrMediaSignalTooLarge signals a serialized media_signal exceeds the 64 KiB WS frame cap.
	ErrMediaSignalTooLarge = errors.New("media_signal exceeds 64 KiB wire limit")
)

// MediaSignalKind identifies one call-scoped WebRTC signaling message carried
// over /v1/agent/ws (webrtc-media-v1).
type MediaSignalKind string

const (
	MediaSignalPrepareWebRTC     MediaSignalKind = "prepare_webrtc"
	MediaSignalOffer             MediaSignalKind = "offer"
	MediaSignalAnswer            MediaSignalKind = "answer"
	MediaSignalICECandidate      MediaSignalKind = "ice_candidate"
	MediaSignalICERestart        MediaSignalKind = "ice_restart"
	MediaSignalTransportState    MediaSignalKind = "transport_state"
	MediaSignalPreflightEvidence MediaSignalKind = "preflight_evidence"
	MediaSignalFallbackWSS       MediaSignalKind = "fallback_wss"
	MediaSignalTerminate         MediaSignalKind = "terminate"
)

func validMediaSignalKind(kind MediaSignalKind) bool {
	switch kind {
	case MediaSignalPrepareWebRTC, MediaSignalOffer, MediaSignalAnswer,
		MediaSignalICECandidate, MediaSignalICERestart, MediaSignalTransportState,
		MediaSignalPreflightEvidence, MediaSignalFallbackWSS, MediaSignalTerminate:
		return true
	default:
		return false
	}
}

// MediaSignalICEServer carries short-lived TURN/STUN server configuration
// scoped strictly to one active call endpoint inside prepare_webrtc / ice_restart.
type MediaSignalICEServer struct {
	URLs       []string  `json:"urls"`
	Username   string    `json:"username,omitempty"`
	Credential string    `json:"credential,omitempty"`
	ExpiresAt  time.Time `json:"expires_at,omitempty"`
}

func (s MediaSignalICEServer) Validate() error {
	if len(s.URLs) == 0 || len(s.URLs) > 8 {
		return errors.New("invalid ice_server urls count")
	}
	for _, u := range s.URLs {
		if len(u) < 5 || len(u) > 256 || !validSecretText(u, 256) {
			return errors.New("invalid ice_server url")
		}
	}
	if len(s.Username) > 256 || len(s.Credential) > 256 {
		return errors.New("invalid ice_server credentials")
	}
	return nil
}

// MediaSignalMessage carries one fenced WebRTC signaling frame between Core
// (/v1/signaling/ws) and a hosting Agent (/v1/agent/ws).
type MediaSignalMessage struct {
	SchemaVersion          int                     `json:"schema_version"`
	SignalID               string                  `json:"signal_id"`
	CallID                 string                  `json:"call_id"`
	OperationID            string                  `json:"operation_id"`
	LineID                 string                  `json:"line_id"`
	CardID                 string                  `json:"card_id"`
	Fence                  TelephonyExecutionFence `json:"fence"`
	MediaSessionID         string                  `json:"media_session_id"`
	MediaEpoch             uint64                  `json:"media_epoch"`
	ICERestartEpoch        uint64                  `json:"ice_restart_epoch"`
	EndpointRole           string                  `json:"endpoint_role"` // "host" or "caller"
	Kind                   MediaSignalKind         `json:"kind"`
	SDP                    string                  `json:"sdp,omitempty"`
	Candidate              string                  `json:"candidate,omitempty"`
	SDPMid                 string                  `json:"sdp_mid,omitempty"`
	SDPMLineIndex          uint16                  `json:"sdp_mline_index,omitempty"`
	UsernameFragment       string                  `json:"username_fragment,omitempty"`
	TransportTier          string                  `json:"transport_tier,omitempty"`
	MediaPrivacyPolicy     string                  `json:"media_privacy_policy,omitempty"`
	PeerEncryptionRequired bool                    `json:"peer_encryption_required,omitempty"`
	ICEServers             []MediaSignalICEServer  `json:"ice_servers,omitempty"`
	PreflightChallenge     string                  `json:"preflight_challenge,omitempty"`
	PreflightReady         bool                    `json:"preflight_ready,omitempty"`
	SelectedLocalType      string                  `json:"selected_local_type,omitempty"`
	SelectedRemoteType     string                  `json:"selected_remote_type,omitempty"`
	Reason                 string                  `json:"reason,omitempty"`
	SentAt                 time.Time               `json:"sent_at,omitempty"`
}

func (m MediaSignalMessage) Validate() error {
	if m.SchemaVersion != SchemaVersion || !validIdentifier(m.SignalID) ||
		!validIdentifier(m.CallID) || !validIdentifier(m.OperationID) ||
		!validIdentifier(m.MediaSessionID) || m.MediaEpoch == 0 ||
		!validMediaSignalKind(m.Kind) {
		return errors.New("invalid media_signal header")
	}
	if m.EndpointRole != "host" && m.EndpointRole != "caller" {
		return errors.New("invalid media_signal endpoint_role")
	}
	if err := m.Fence.Validate(); err != nil {
		return err
	}
	if m.CardID != m.Fence.CardID {
		return errors.New("media_signal card_id mismatches execution fence")
	}
	wantLineID, err := hosted.CanonicalLineID(m.CardID)
	if err != nil || m.LineID != wantLineID {
		return errors.New("media_signal line_id must be canonical hosted-<ICCID>")
	}
	if len(m.SDP) > MaxMediaSignalSDPBytes {
		return errors.New("media_signal SDP exceeds 32 KiB limit")
	}
	if m.SDP != "" {
		lines := strings.Split(strings.ReplaceAll(m.SDP, "\r\n", "\n"), "\n")
		if len(lines) > MaxMediaSignalSDPLines {
			return errors.New("media_signal SDP exceeds 256 line limit")
		}
	}
	if len(m.Candidate) > MaxMediaSignalCandidateBytes || strings.ContainsAny(m.Candidate, "\r\n") {
		return errors.New("media_signal candidate exceeds 1 KiB or contains newlines")
	}
	if m.SDPMid != "" && len(m.SDPMid) > 64 {
		return errors.New("media_signal sdp_mid is invalid")
	}
	if m.UsernameFragment != "" && !validIdentifier(m.UsernameFragment) {
		return errors.New("media_signal username_fragment is invalid")
	}
	if m.TransportTier != "" {
		if err := telephony.TransportTier(m.TransportTier).Validate(); err != nil {
			return err
		}
	}
	if m.MediaPrivacyPolicy != "" {
		if err := telephony.MediaPrivacyPolicy(m.MediaPrivacyPolicy).Validate(); err != nil {
			return err
		}
	}
	if len(m.ICEServers) > 8 {
		return errors.New("media_signal ice_servers exceeds cap")
	}
	for _, s := range m.ICEServers {
		if err := s.Validate(); err != nil {
			return err
		}
	}
	if !validDisplayText(m.Reason, 128) || !validDisplayText(m.SelectedLocalType, 32) || !validDisplayText(m.SelectedRemoteType, 32) {
		return errors.New("media_signal metadata invalid")
	}
	if m.PreflightChallenge != "" && !validIdentifier(m.PreflightChallenge) {
		return errors.New("media_signal preflight_challenge invalid")
	}
	switch m.Kind {
	case MediaSignalOffer, MediaSignalAnswer:
		if strings.TrimSpace(m.SDP) == "" {
			return errors.New("media_signal offer/answer requires SDP")
		}
	case MediaSignalICECandidate:
		if strings.TrimSpace(m.Candidate) == "" {
			return errors.New("media_signal ice_candidate requires candidate")
		}
	case MediaSignalPrepareWebRTC:
		if m.PreflightChallenge == "" {
			return errors.New("media_signal prepare_webrtc requires preflight_challenge")
		}
	}
	return nil
}

// MediaSignalSink receives Agent-originated WebRTC media_signal frames in Core.
type MediaSignalSink interface {
	AcceptAgentSignal(ctx context.Context, agent AgentEventContext, signal MediaSignalMessage)
}

// MediaSignalHandler handles bidirectional WebRTC media_signal frames on an Agent.
type MediaSignalHandler interface {
	HandleMediaSignal(ctx context.Context, signal MediaSignalMessage)
	OutboundMediaSignals() <-chan MediaSignalMessage
}

// SetMediaSignalSink registers Core's signaling service to receive
// Agent-originated media_signal frames.
func (server *Server) SetMediaSignalSink(sink MediaSignalSink) {
	if server == nil {
		return
	}
	server.mu.Lock()
	server.mediaSignals = sink
	server.mu.Unlock()
}

// SendMediaSignal dispatches one strictly validated, size-checked (<= 64 KiB
// pre-marshaled) media_signal frame to an exact connected Agent process that
// negotiated webrtc-media-v1.
func (server *Server) SendMediaSignal(ctx context.Context, agentID, processGeneration string, signal MediaSignalMessage) error {
	if err := signal.Validate(); err != nil {
		return err
	}
	if signal.Fence.AgentID != agentID || signal.Fence.ProcessGeneration != processGeneration {
		return ErrGenerationMismatch
	}
	msg := envelope{Kind: kindMediaSignal, MediaSignal: &signal}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(raw) > MaxMediaSignalWireBytes {
		return fmt.Errorf("%w (%d bytes)", ErrMediaSignalTooLarge, len(raw))
	}

	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ErrGenerationMismatch
	}
	if !featureEnabled(strings.Join(connection.capabilities, ","), WebRTCMediaFeature) {
		return ErrWebRTCMediaUnsupported
	}

	writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	connection.writeMu.Lock()
	err = writeEnvelope(writeCtx, connection.socket, msg)
	connection.writeMu.Unlock()
	return err
}

// SupportsWebRTCMedia reports whether the currently connected Agent negotiated webrtc-media-v1.
func (server *Server) SupportsWebRTCMedia(agentID, processGeneration string) bool {
	if server == nil {
		return false
	}
	server.mu.RLock()
	conn := server.agents[agentID]
	server.mu.RUnlock()
	if conn == nil || conn.hello.ProcessGeneration != processGeneration {
		return false
	}
	return featureEnabled(strings.Join(conn.capabilities, ","), WebRTCMediaFeature)
}
