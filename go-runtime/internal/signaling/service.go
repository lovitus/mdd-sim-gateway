package signaling

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	DefaultGrantTTL          = 30 * time.Second
	DefaultAuthFrameTimeout  = 5 * time.Second
	MaxCandidatesPerEpoch    = 64
	MaxSignalingMessageBytes = 65536
	signalingWriteTimeout    = 5 * time.Second
)

// BrowserAuth verifies authenticated browser/mobile sessions for /v1/signaling/ws.
type BrowserAuth interface {
	VerifyBrowserSession(context.Context, *http.Request) (string, error)
}

// AgentSignalSender dispatches Core -> hosting Agent media_signal frames.
type AgentSignalSender interface {
	SendMediaSignal(ctx context.Context, agentID, processGeneration string, signal agentlink.MediaSignalMessage) error
}

// TURNController optionally supplies verified relay IPs and allocation-level
// revocation on call end or grant revocation.
type TURNController interface {
	RevokeCall(callID string) int
	RelayIPsForEndpoint(opaqueEndpointID string) map[string]struct{}
}

// Config configures Core's dedicated /v1/signaling/ws Service.
type Config struct {
	Auth                     BrowserAuth
	Agents                   AgentSignalSender
	TURN                     TURNController
	Now                      func() time.Time
	GrantTTL                 time.Duration
	AuthFrameTimeout         time.Duration
	AllowLoopbackHTTPForTest bool // Strictly false in production; requires HTTPS Origin otherwise.
	OnFallbackWSS            func(ctx context.Context, callID, mediaSessionID, principalID, reason string) (newMediaSessionID string, newMediaEpoch uint64, err error)
	// OnHostPreflightReady is invoked ONLY on host-originated preflight_evidence
	// bound to the session's server-minted preflight_challenge (never caller-side).
	OnHostPreflightReady func(callID, mediaSessionID, challenge string)
	// OnHostMediaLiveness is invoked on host-originated WebRTC transport_state /
	// preflight liveness reports so hostedmedia advances caller progress on WebRTC tiers.
	OnHostMediaLiveness func(callID, mediaSessionID, transportTier string, at time.Time)
}

// GrantRequest defines the exact admission binding for a single-use 30 s
// signaling grant issued in the private Phase 2 /v1/calls/admissions response.
type GrantRequest struct {
	SessionSubject         string
	PrincipalID            string
	AccountID              string
	CallID                 string
	OperationID            string
	LineID                 string
	CardID                 string
	EndpointRole           string // "caller" (default)
	Fence                  agentlink.TelephonyExecutionFence
	MediaSessionID         string
	MediaEpoch             uint64
	ICERestartEpoch        uint64
	AllowedTransports      []telephony.TransportTier
	MediaPrivacyPolicy     telephony.MediaPrivacyPolicy
	PeerEncryptionRequired bool
	PreflightChallenge     string
	CallerICEServers       []turnrelay.ICEServerDescriptor
	HostICEServers         []turnrelay.ICEServerDescriptor
	CallerTURNOpaqueID     string
	HostTURNOpaqueID       string
}

// Grant represents a single-use signaling capability returned privately to the
// caller at admission time (NEVER broadcast on /v1/browser/ws or /v1/mobile/ws).
type Grant struct {
	Token                  string                          `json:"signaling_grant"`
	WSPath                 string                          `json:"signaling_ws_path"`
	ExpiresAt              time.Time                       `json:"signaling_expires_at"`
	MediaSessionID         string                          `json:"media_session_id"`
	MediaEpoch             uint64                          `json:"media_epoch"`
	ICERestartEpoch        uint64                          `json:"ice_restart_epoch"`
	AllowedTransports      []telephony.TransportTier       `json:"allowed_transports"`
	MediaPrivacyPolicy     telephony.MediaPrivacyPolicy    `json:"media_privacy_policy"`
	PeerEncryptionRequired bool                            `json:"peer_encryption_required"`
	PreflightChallenge     string                          `json:"preflight_challenge"`
	ICEServers             []turnrelay.ICEServerDescriptor `json:"ice_servers,omitempty"`
}

type storedGrant struct {
	GrantRequest
	token     string
	expiresAt time.Time
	consumed  bool
	revoked   bool
}

type activeSignalingSession struct {
	mu                     sync.Mutex
	sessionSubject         string
	principalID            string
	accountID              string
	callID                 string
	operationID            string
	lineID                 string
	cardID                 string
	fence                  agentlink.TelephonyExecutionFence
	mediaSessionID         string
	mediaEpoch             uint64
	iceRestartEpoch        uint64
	allowedTransports      []telephony.TransportTier
	mediaPrivacyPolicy     telephony.MediaPrivacyPolicy
	peerEncryptionRequired bool
	preflightChallenge     string
	callerICEServers       []turnrelay.ICEServerDescriptor
	hostICEServers         []turnrelay.ICEServerDescriptor
	callerTURNOpaqueID     string
	hostTURNOpaqueID       string

	callerConn      *signalConn
	hostUfrag       string
	hostPwd         string
	callerUfrag     string
	callerPwd       string
	candCounts      map[string]int // "<role>:<ice_restart_epoch>" -> count
	revoked         bool
	fallbackApplied bool
}

type signalConn struct {
	socket *websocket.Conn
	writes sync.Mutex
}

func (c *signalConn) writeJSON(ctx context.Context, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(raw) > MaxSignalingMessageBytes {
		return agentlink.ErrMediaSignalTooLarge
	}
	c.writes.Lock()
	defer c.writes.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, signalingWriteTimeout)
	defer cancel()
	return c.socket.Write(wCtx, websocket.MessageText, raw)
}

func (c *signalConn) close(code websocket.StatusCode, reason string) {
	c.writes.Lock()
	defer c.writes.Unlock()
	_ = c.socket.Close(code, reason)
}

// Service implements GET /v1/signaling/ws and agentlink.MediaSignalSink.
type Service struct {
	cfg Config

	mu       sync.Mutex
	grants   map[string]*storedGrant            // token -> *storedGrant
	sessions map[string]*activeSignalingSession // callID -> *activeSignalingSession
	seq      uint64
}

func New(cfg Config) (*Service, error) {
	if cfg.Auth == nil {
		return nil, errors.New("signaling service requires BrowserAuth")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.GrantTTL <= 0 {
		cfg.GrantTTL = DefaultGrantTTL
	}
	if cfg.AuthFrameTimeout <= 0 {
		cfg.AuthFrameTimeout = DefaultAuthFrameTimeout
	}
	return &Service{
		cfg:      cfg,
		grants:   make(map[string]*storedGrant),
		sessions: make(map[string]*activeSignalingSession),
	}, nil
}

// IssueGrant mints a single-use 30 s signaling grant bound to exact call,
// operation, fence, media_session_id, media_epoch, privacy, and encryption policy.
func (s *Service) IssueGrant(req GrantRequest) (Grant, error) {
	if strings.TrimSpace(req.SessionSubject) == "" || strings.TrimSpace(req.CallID) == "" ||
		strings.TrimSpace(req.OperationID) == "" || strings.TrimSpace(req.LineID) == "" ||
		strings.TrimSpace(req.MediaSessionID) == "" || req.MediaEpoch == 0 {
		return Grant{}, errors.New("invalid signaling grant request")
	}
	if err := req.Fence.Validate(); err != nil {
		return Grant{}, err
	}
	if req.EndpointRole == "" {
		req.EndpointRole = "caller"
	}
	if req.PrincipalID == "" {
		req.PrincipalID = req.SessionSubject
	}
	if req.AccountID == "" {
		req.AccountID = "default"
	}
	if req.MediaPrivacyPolicy == "" {
		req.MediaPrivacyPolicy = telephony.MediaPrivacyDirectAllowed
	}
	if err := req.MediaPrivacyPolicy.Validate(); err != nil {
		return Grant{}, err
	}
	if len(req.AllowedTransports) == 0 {
		if req.MediaPrivacyPolicy == telephony.MediaPrivacyRelayOnly {
			req.AllowedTransports = []telephony.TransportTier{telephony.TransportWebRTCTURN}
		} else {
			req.AllowedTransports = []telephony.TransportTier{telephony.TransportWebRTCDirect, telephony.TransportWebRTCTURN}
		}
		if !req.PeerEncryptionRequired {
			req.AllowedTransports = append(req.AllowedTransports, telephony.TransportCoreWSS)
		}
	}
	// Strip webrtc_direct if relay_only; strip core_wss if peer_encryption_required!
	filtered := make([]telephony.TransportTier, 0, len(req.AllowedTransports))
	for _, t := range req.AllowedTransports {
		if !req.MediaPrivacyPolicy.AllowsTier(t) {
			continue
		}
		if req.PeerEncryptionRequired && t == telephony.TransportCoreWSS {
			continue
		}
		filtered = append(filtered, t)
	}
	if len(filtered) == 0 {
		return Grant{}, errors.New("no transport tier permitted by media privacy and encryption policies")
	}
	req.AllowedTransports = filtered

	if req.PreflightChallenge == "" {
		ch, err := randomGrantToken()
		if err != nil {
			return Grant{}, err
		}
		req.PreflightChallenge = "m55-" + ch[:24]
	}

	token, err := randomGrantToken()
	if err != nil {
		return Grant{}, err
	}
	now := s.cfg.Now().UTC()
	exp := now.Add(s.cfg.GrantTTL)

	s.mu.Lock()
	s.purgeExpiredGrantsLocked(now)
	s.grants[token] = &storedGrant{
		GrantRequest: req,
		token:        token,
		expiresAt:    exp,
	}
	s.mu.Unlock()

	return Grant{
		Token:                  token,
		WSPath:                 "/v1/signaling/ws",
		ExpiresAt:              exp,
		MediaSessionID:         req.MediaSessionID,
		MediaEpoch:             req.MediaEpoch,
		ICERestartEpoch:        req.ICERestartEpoch,
		AllowedTransports:      append([]telephony.TransportTier(nil), req.AllowedTransports...),
		MediaPrivacyPolicy:     req.MediaPrivacyPolicy,
		PeerEncryptionRequired: req.PeerEncryptionRequired,
		PreflightChallenge:     req.PreflightChallenge,
		ICEServers:             append([]turnrelay.ICEServerDescriptor(nil), req.CallerICEServers...),
	}, nil
}

// ServeHTTP serves GET /v1/signaling/ws.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path != "/v1/signaling/ws" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method_not_allowed", http.StatusMethodNotAllowed)
		return
	}
	// NEVER accept signaling grants or tokens in URL query strings!
	if r.URL.RawQuery != "" {
		http.Error(w, "query_parameters_forbidden", http.StatusBadRequest)
		return
	}
	// Explicit non-empty HTTPS Origin check (unlike httpx.SameOrigin which permits empty Origin).
	if !s.validSignalingOrigin(r) {
		http.Error(w, "https_origin_required", http.StatusForbidden)
		return
	}
	subject, err := s.cfg.Auth.VerifyBrowserSession(r.Context(), r)
	if err != nil || strings.TrimSpace(subject) == "" {
		http.Error(w, "login_required", http.StatusUnauthorized)
		return
	}

	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	socket.SetReadLimit(MaxSignalingMessageBytes)
	defer socket.CloseNow()

	ctx := r.Context()
	// Consume single-use signaling grant on FIRST text frame within 5 s.
	authCtx, cancelAuth := context.WithTimeout(ctx, s.cfg.AuthFrameTimeout)
	mt, payload, err := socket.Read(authCtx)
	cancelAuth()
	if err != nil || mt != websocket.MessageText {
		_ = socket.Close(websocket.StatusPolicyViolation, "signaling auth frame required")
		return
	}
	var authMsg struct {
		Type    string `json:"type"`
		Version int    `json:"version"`
		Grant   string `json:"grant"`
	}
	if decodeStrictJSON(payload, &authMsg) != nil || authMsg.Type != "signaling.auth" || authMsg.Version != 1 || strings.TrimSpace(authMsg.Grant) == "" {
		_ = socket.Close(websocket.StatusPolicyViolation, "invalid signaling auth frame")
		return
	}

	conn := &signalConn{socket: socket}
	sess, err := s.consumeGrantAndAttach(strings.TrimSpace(subject), strings.TrimSpace(authMsg.Grant), conn)
	if err != nil {
		_ = socket.Close(websocket.StatusPolicyViolation, err.Error())
		return
	}
	defer s.detachCaller(sess, conn)

	if err := conn.writeJSON(ctx, map[string]any{
		"type":                     "signaling.ready",
		"version":                  1,
		"call_id":                  sess.callID,
		"operation_id":             sess.operationID,
		"line_id":                  sess.lineID,
		"media_session_id":         sess.mediaSessionID,
		"media_epoch":              sess.mediaEpoch,
		"ice_restart_epoch":        sess.iceRestartEpoch,
		"endpoint_role":            "caller",
		"fixed_offerer":            "host",
		"allowed_transports":       sess.allowedTransports,
		"media_privacy_policy":     sess.mediaPrivacyPolicy,
		"peer_encryption_required": sess.peerEncryptionRequired,
		"preflight_challenge":      sess.preflightChallenge,
		"ice_servers":              sess.callerICEServers,
	}); err != nil {
		return
	}

	// Trigger fixed offerer (hosting Agent) via prepare_webrtc over agentlink.
	if s.cfg.Agents != nil {
		hostICE := make([]agentlink.MediaSignalICEServer, 0, len(sess.hostICEServers))
		for _, srv := range sess.hostICEServers {
			hostICE = append(hostICE, agentlink.MediaSignalICEServer{
				URLs:       srv.URLs,
				Username:   srv.Username,
				Credential: srv.Credential,
				ExpiresAt:  srv.ExpiresAt,
			})
		}
		_ = s.cfg.Agents.SendMediaSignal(ctx, sess.fence.AgentID, sess.fence.ProcessGeneration, agentlink.MediaSignalMessage{
			SchemaVersion:          agentlink.SchemaVersion,
			SignalID:               s.nextSignalID(),
			CallID:                 sess.callID,
			OperationID:            sess.operationID,
			LineID:                 sess.lineID,
			CardID:                 sess.cardID,
			Fence:                  sess.fence,
			MediaSessionID:         sess.mediaSessionID,
			MediaEpoch:             sess.mediaEpoch,
			ICERestartEpoch:        sess.iceRestartEpoch,
			EndpointRole:           "host",
			Kind:                   agentlink.MediaSignalPrepareWebRTC,
			MediaPrivacyPolicy:     string(sess.mediaPrivacyPolicy),
			PeerEncryptionRequired: sess.peerEncryptionRequired,
			ICEServers:             hostICE,
			PreflightChallenge:     sess.preflightChallenge,
			SentAt:                 s.cfg.Now().UTC(),
		})
	}

	s.readCallerLoop(ctx, sess, conn)
}

func (s *Service) readCallerLoop(ctx context.Context, sess *activeSignalingSession, conn *signalConn) {
	for {
		mt, payload, err := conn.socket.Read(ctx)
		if err != nil {
			return
		}
		if mt != websocket.MessageText {
			_ = conn.socket.Close(websocket.StatusPolicyViolation, "signaling requires JSON text")
			return
		}
		var msg struct {
			Type               string `json:"type"`
			Version            int    `json:"version"`
			Kind               string `json:"kind"`
			SDP                string `json:"sdp,omitempty"`
			Candidate          string `json:"candidate,omitempty"`
			SDPMid             string `json:"sdp_mid,omitempty"`
			SDPMLineIndex      uint16 `json:"sdp_mline_index,omitempty"`
			UsernameFragment   string `json:"username_fragment,omitempty"`
			TransportTier      string `json:"transport_tier,omitempty"`
			PreflightReady     bool   `json:"preflight_ready,omitempty"`
			SelectedLocalType  string `json:"selected_local_type,omitempty"`
			SelectedRemoteType string `json:"selected_remote_type,omitempty"`
			Reason             string `json:"reason,omitempty"`
		}
		if decodeStrictJSON(payload, &msg) != nil || msg.Type != "signaling.message" || msg.Version != 1 {
			_ = conn.writeJSON(ctx, map[string]any{"type": "signaling.error", "version": 1, "code": "invalid_signaling_message"})
			return
		}

		kind := agentlink.MediaSignalKind(msg.Kind)
		switch kind {
		case agentlink.MediaSignalOffer:
			// Fixed offerer = hosting Agent: reject caller glare!
			_ = conn.writeJSON(ctx, map[string]any{"type": "signaling.error", "version": 1, "code": "glare_host_is_fixed_offerer"})
			continue

		case agentlink.MediaSignalAnswer:
			allowedIPs := s.relayIPsFor(sess.callerTURNOpaqueID)
			sanitized, err := SanitizeSDP(msg.SDP, sess.mediaPrivacyPolicy, allowedIPs)
			if err != nil {
				_ = conn.writeJSON(ctx, map[string]any{"type": "signaling.error", "version": 1, "code": "invalid_answer_sdp"})
				continue
			}
			sess.mu.Lock()
			if sess.revoked {
				sess.mu.Unlock()
				return
			}
			sess.callerUfrag = sanitized.ICEUfrag
			sess.callerPwd = sanitized.ICEPwd
			mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
			sess.mu.Unlock()

			if s.cfg.Agents != nil {
				_ = s.cfg.Agents.SendMediaSignal(ctx, sess.fence.AgentID, sess.fence.ProcessGeneration, agentlink.MediaSignalMessage{
					SchemaVersion:      agentlink.SchemaVersion,
					SignalID:           s.nextSignalID(),
					CallID:             sess.callID,
					OperationID:        sess.operationID,
					LineID:             sess.lineID,
					CardID:             sess.cardID,
					Fence:              sess.fence,
					MediaSessionID:     mediaSessionID,
					MediaEpoch:         mediaEpoch,
					ICERestartEpoch:    iceEpoch,
					EndpointRole:       "caller",
					Kind:               agentlink.MediaSignalAnswer,
					SDP:                sanitized.SDP,
					MediaPrivacyPolicy: string(sess.mediaPrivacyPolicy),
					SentAt:             s.cfg.Now().UTC(),
				})
			}

		case agentlink.MediaSignalICECandidate:
			allowedIPs := s.relayIPsFor(sess.callerTURNOpaqueID)
			sanitizedCand, keep, err := SanitizeCandidate(msg.Candidate, sess.mediaPrivacyPolicy, allowedIPs)
			if err != nil {
				_ = conn.writeJSON(ctx, map[string]any{"type": "signaling.error", "version": 1, "code": "invalid_ice_candidate"})
				continue
			}
			if !keep {
				// Quietly drop non-relay candidates under relay_only policy.
				continue
			}
			sess.mu.Lock()
			if sess.revoked {
				sess.mu.Unlock()
				return
			}
			key := fmt.Sprintf("caller:%d", sess.iceRestartEpoch)
			if sess.candCounts[key] >= MaxCandidatesPerEpoch {
				sess.mu.Unlock()
				_ = conn.writeJSON(ctx, map[string]any{"type": "signaling.error", "version": 1, "code": "candidate_rate_limit_exceeded"})
				continue
			}
			sess.candCounts[key]++
			ufrag := msg.UsernameFragment
			if ufrag == "" {
				ufrag = sess.callerUfrag
			}
			mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
			sess.mu.Unlock()

			if s.cfg.Agents != nil {
				_ = s.cfg.Agents.SendMediaSignal(ctx, sess.fence.AgentID, sess.fence.ProcessGeneration, agentlink.MediaSignalMessage{
					SchemaVersion:      agentlink.SchemaVersion,
					SignalID:           s.nextSignalID(),
					CallID:             sess.callID,
					OperationID:        sess.operationID,
					LineID:             sess.lineID,
					CardID:             sess.cardID,
					Fence:              sess.fence,
					MediaSessionID:     mediaSessionID,
					MediaEpoch:         mediaEpoch,
					ICERestartEpoch:    iceEpoch,
					EndpointRole:       "caller",
					Kind:               agentlink.MediaSignalICECandidate,
					Candidate:          sanitizedCand,
					SDPMid:             msg.SDPMid,
					SDPMLineIndex:      msg.SDPMLineIndex,
					UsernameFragment:   ufrag,
					MediaPrivacyPolicy: string(sess.mediaPrivacyPolicy),
					SentAt:             s.cfg.Now().UTC(),
				})
			}

		case agentlink.MediaSignalICERestart:
			sess.mu.Lock()
			if sess.revoked {
				sess.mu.Unlock()
				return
			}
			sess.iceRestartEpoch++
			mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
			sess.mu.Unlock()

			if s.cfg.Agents != nil {
				_ = s.cfg.Agents.SendMediaSignal(ctx, sess.fence.AgentID, sess.fence.ProcessGeneration, agentlink.MediaSignalMessage{
					SchemaVersion:      agentlink.SchemaVersion,
					SignalID:           s.nextSignalID(),
					CallID:             sess.callID,
					OperationID:        sess.operationID,
					LineID:             sess.lineID,
					CardID:             sess.cardID,
					Fence:              sess.fence,
					MediaSessionID:     mediaSessionID,
					MediaEpoch:         mediaEpoch,
					ICERestartEpoch:    iceEpoch,
					EndpointRole:       "caller",
					Kind:               agentlink.MediaSignalICERestart,
					Reason:             msg.Reason,
					MediaPrivacyPolicy: string(sess.mediaPrivacyPolicy),
					SentAt:             s.cfg.Now().UTC(),
				})
			}

		case agentlink.MediaSignalFallbackWSS:
			sess.mu.Lock()
			if sess.peerEncryptionRequired {
				sess.mu.Unlock()
				_ = conn.writeJSON(ctx, map[string]any{
					"type": "signaling.error", "version": 1, "code": "peer_encryption_required",
				})
				continue
			}
			oldSessionID := sess.mediaSessionID
			principalID := sess.principalID
			sess.mu.Unlock()

			newSessionID := oldSessionID
			var newEpoch uint64
			if s.cfg.OnFallbackWSS != nil {
				var fbErr error
				newSessionID, newEpoch, fbErr = s.cfg.OnFallbackWSS(ctx, sess.callID, oldSessionID, principalID, msg.Reason)
				if fbErr != nil {
					_ = conn.writeJSON(ctx, map[string]any{
						"type": "signaling.error", "version": 1, "code": "fallback_wss_failed",
					})
					continue
				}
			}
			sess.mu.Lock()
			sess.fallbackApplied = true
			if newSessionID != "" {
				sess.mediaSessionID = newSessionID
			}
			if newEpoch > 0 {
				sess.mediaEpoch = newEpoch
			} else {
				sess.mediaEpoch++
			}
			curMediaSession, curMediaEpoch, curICEEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
			sess.mu.Unlock()

			if s.cfg.TURN != nil {
				s.cfg.TURN.RevokeCall(sess.callID)
			}
			if s.cfg.Agents != nil {
				_ = s.cfg.Agents.SendMediaSignal(ctx, sess.fence.AgentID, sess.fence.ProcessGeneration, agentlink.MediaSignalMessage{
					SchemaVersion:   agentlink.SchemaVersion,
					SignalID:        s.nextSignalID(),
					CallID:          sess.callID,
					OperationID:     sess.operationID,
					LineID:          sess.lineID,
					CardID:          sess.cardID,
					Fence:           sess.fence,
					MediaSessionID:  curMediaSession,
					MediaEpoch:      curMediaEpoch,
					ICERestartEpoch: curICEEpoch,
					EndpointRole:    "caller",
					Kind:            agentlink.MediaSignalFallbackWSS,
					TransportTier:   string(telephony.TransportCoreWSS),
					Reason:          msg.Reason,
					SentAt:          s.cfg.Now().UTC(),
				})
			}
			_ = conn.writeJSON(ctx, map[string]any{
				"type":             "signaling.fallback",
				"version":          1,
				"call_id":          sess.callID,
				"operation_id":     sess.operationID,
				"media_session_id": curMediaSession,
				"media_epoch":      curMediaEpoch,
				"transport_tier":   string(telephony.TransportCoreWSS),
			})

		case agentlink.MediaSignalTransportState, agentlink.MediaSignalPreflightEvidence:
			sess.mu.Lock()
			mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
			sess.mu.Unlock()
			if s.cfg.Agents != nil {
				_ = s.cfg.Agents.SendMediaSignal(ctx, sess.fence.AgentID, sess.fence.ProcessGeneration, agentlink.MediaSignalMessage{
					SchemaVersion:      agentlink.SchemaVersion,
					SignalID:           s.nextSignalID(),
					CallID:             sess.callID,
					OperationID:        sess.operationID,
					LineID:             sess.lineID,
					CardID:             sess.cardID,
					Fence:              sess.fence,
					MediaSessionID:     mediaSessionID,
					MediaEpoch:         mediaEpoch,
					ICERestartEpoch:    iceEpoch,
					EndpointRole:       "caller",
					Kind:               kind,
					TransportTier:      msg.TransportTier,
					PreflightReady:     msg.PreflightReady,
					SelectedLocalType:  msg.SelectedLocalType,
					SelectedRemoteType: msg.SelectedRemoteType,
					Reason:             msg.Reason,
					SentAt:             s.cfg.Now().UTC(),
				})
			}

		default:
			_ = conn.writeJSON(ctx, map[string]any{"type": "signaling.error", "version": 1, "code": "unsupported_signaling_kind"})
		}
	}
}

// AcceptAgentSignal implements agentlink.MediaSignalSink, forwarding sanitized
// host-originated offers, candidates, and state updates to the active caller WS.
func (s *Service) AcceptAgentSignal(ctx context.Context, agent agentlink.AgentEventContext, sig agentlink.MediaSignalMessage) {
	s.mu.Lock()
	sess := s.sessions[sig.CallID]
	s.mu.Unlock()
	if sess == nil {
		return
	}
	if sess.fence.AgentID != agent.AgentID || sess.fence.ProcessGeneration != agent.ProcessGeneration ||
		sess.fence != sig.Fence || sess.operationID != sig.OperationID {
		return
	}

	switch sig.Kind {
	case agentlink.MediaSignalOffer:
		allowedIPs := s.relayIPsFor(sess.hostTURNOpaqueID)
		sanitized, err := SanitizeSDP(sig.SDP, sess.mediaPrivacyPolicy, allowedIPs)
		if err != nil {
			return
		}
		sess.mu.Lock()
		if sess.revoked || sess.callerConn == nil {
			sess.mu.Unlock()
			return
		}
		// On ICE restart (iceRestartEpoch > 0), enforce FRESH ice-ufrag AND ice-pwd!
		if sess.iceRestartEpoch > 0 && sess.hostUfrag != "" &&
			(sanitized.ICEUfrag == sess.hostUfrag || sanitized.ICEPwd == sess.hostPwd) {
			sess.mu.Unlock()
			return
		}
		sess.hostUfrag = sanitized.ICEUfrag
		sess.hostPwd = sanitized.ICEPwd
		conn := sess.callerConn
		mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
		sess.mu.Unlock()

		_ = conn.writeJSON(ctx, map[string]any{
			"type":                 "signaling.message",
			"version":              1,
			"kind":                 string(agentlink.MediaSignalOffer),
			"endpoint_role":        "host",
			"call_id":              sess.callID,
			"operation_id":         sess.operationID,
			"media_session_id":     mediaSessionID,
			"media_epoch":          mediaEpoch,
			"ice_restart_epoch":    iceEpoch,
			"sdp":                  sanitized.SDP,
			"media_privacy_policy": string(sess.mediaPrivacyPolicy),
		})

	case agentlink.MediaSignalICECandidate:
		allowedIPs := s.relayIPsFor(sess.hostTURNOpaqueID)
		sanitizedCand, keep, err := SanitizeCandidate(sig.Candidate, sess.mediaPrivacyPolicy, allowedIPs)
		if err != nil || !keep {
			return
		}
		sess.mu.Lock()
		if sess.revoked || sess.callerConn == nil {
			sess.mu.Unlock()
			return
		}
		key := fmt.Sprintf("host:%d", sess.iceRestartEpoch)
		if sess.candCounts[key] >= MaxCandidatesPerEpoch {
			sess.mu.Unlock()
			return
		}
		sess.candCounts[key]++
		ufrag := sig.UsernameFragment
		if ufrag == "" {
			ufrag = sess.hostUfrag
		}
		conn := sess.callerConn
		mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
		sess.mu.Unlock()

		_ = conn.writeJSON(ctx, map[string]any{
			"type":              "signaling.message",
			"version":           1,
			"kind":              string(agentlink.MediaSignalICECandidate),
			"endpoint_role":     "host",
			"call_id":           sess.callID,
			"operation_id":      sess.operationID,
			"media_session_id":  mediaSessionID,
			"media_epoch":       mediaEpoch,
			"ice_restart_epoch": iceEpoch,
			"candidate":         sanitizedCand,
			"sdp_mid":           sig.SDPMid,
			"sdp_mline_index":   sig.SDPMLineIndex,
			"username_fragment": ufrag,
		})

	case agentlink.MediaSignalTransportState, agentlink.MediaSignalPreflightEvidence, agentlink.MediaSignalTerminate:
		sess.mu.Lock()
		conn := sess.callerConn
		mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
		expectedChallenge := sess.preflightChallenge
		revoked := sess.revoked
		sess.mu.Unlock()

		// H1: Accept ONLY host-originated, challenge-bound preflight_evidence and
		// host-originated RTP transport_state liveness (never caller-asserted!).
		if !revoked && sig.EndpointRole == "host" && sig.MediaSessionID == mediaSessionID {
			if sig.Kind == agentlink.MediaSignalPreflightEvidence && sig.PreflightReady &&
				expectedChallenge != "" && sig.PreflightChallenge == expectedChallenge {
				if s.cfg.OnHostPreflightReady != nil {
					s.cfg.OnHostPreflightReady(sess.callID, mediaSessionID, expectedChallenge)
				}
				if s.cfg.OnHostMediaLiveness != nil {
					s.cfg.OnHostMediaLiveness(sess.callID, mediaSessionID, sig.TransportTier, s.cfg.Now().UTC())
				}
			} else if sig.Kind == agentlink.MediaSignalTransportState {
				tier := telephony.TransportTier(sig.TransportTier)
				if (tier == telephony.TransportWebRTCDirect || tier == telephony.TransportWebRTCTURN) &&
					!isWebRTCMediaLostReason(sig.Reason) && s.cfg.OnHostMediaLiveness != nil {
					s.cfg.OnHostMediaLiveness(sess.callID, mediaSessionID, sig.TransportTier, s.cfg.Now().UTC())
				}
			}
		}

		if conn == nil {
			return
		}
		_ = conn.writeJSON(ctx, map[string]any{
			"type":                 "signaling.message",
			"version":              1,
			"kind":                 string(sig.Kind),
			"endpoint_role":        "host",
			"call_id":              sess.callID,
			"operation_id":         sess.operationID,
			"media_session_id":     mediaSessionID,
			"media_epoch":          mediaEpoch,
			"ice_restart_epoch":    iceEpoch,
			"transport_tier":       sig.TransportTier,
			"preflight_ready":      sig.PreflightReady,
			"preflight_challenge":  sig.PreflightChallenge,
			"selected_local_type":  sig.SelectedLocalType,
			"selected_remote_type": sig.SelectedRemoteType,
			"reason":               sig.Reason,
		})
	}
}

func isWebRTCMediaLostReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "peer_media_lost", "peer_loss", "failed", "disconnected", "closed", "ice_failed", "terminated":
		return true
	default:
		return false
	}
}

// RevokeCall revokes all unconsumed grants, closes active /v1/signaling/ws
// sockets, notifies the hosting Agent, and revokes TURN allocations for callID.
func (s *Service) RevokeCall(callID string) {
	if s == nil || callID == "" {
		return
	}
	s.mu.Lock()
	for _, g := range s.grants {
		if g.CallID == callID {
			g.revoked = true
		}
	}
	sess := s.sessions[callID]
	delete(s.sessions, callID)
	s.mu.Unlock()

	if s.cfg.TURN != nil {
		s.cfg.TURN.RevokeCall(callID)
	}
	if sess != nil {
		sess.mu.Lock()
		sess.revoked = true
		conn := sess.callerConn
		sess.callerConn = nil
		mediaSessionID, mediaEpoch, iceEpoch := sess.mediaSessionID, sess.mediaEpoch, sess.iceRestartEpoch
		sess.mu.Unlock()
		if conn != nil {
			conn.close(websocket.StatusGoingAway, "signaling session revoked")
		}
		if s.cfg.Agents != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = s.cfg.Agents.SendMediaSignal(ctx, sess.fence.AgentID, sess.fence.ProcessGeneration, agentlink.MediaSignalMessage{
				SchemaVersion:   agentlink.SchemaVersion,
				SignalID:        s.nextSignalID(),
				CallID:          sess.callID,
				OperationID:     sess.operationID,
				LineID:          sess.lineID,
				CardID:          sess.cardID,
				Fence:           sess.fence,
				MediaSessionID:  mediaSessionID,
				MediaEpoch:      mediaEpoch,
				ICERestartEpoch: iceEpoch,
				EndpointRole:    "host",
				Kind:            agentlink.MediaSignalTerminate,
				Reason:          "call_revoked",
				SentAt:          s.cfg.Now().UTC(),
			})
			cancel()
		}
	}
}

// RevokePrincipal revokes all signaling grants and active calls for principalID.
func (s *Service) RevokePrincipal(principalID string) {
	s.RevokePrincipalLine(principalID, "")
}

// RevokePrincipalLine revokes signaling grants and active calls for principalID,
// optionally narrowed to one specific lineID when non-empty.
func (s *Service) RevokePrincipalLine(principalID, lineID string) {
	if s == nil || principalID == "" {
		return
	}
	lineID = strings.TrimSpace(lineID)
	s.mu.Lock()
	var calls []string
	for _, g := range s.grants {
		if (g.PrincipalID == principalID || g.SessionSubject == principalID) && (lineID == "" || g.LineID == lineID) {
			g.revoked = true
		}
	}
	for callID, sess := range s.sessions {
		if (sess.principalID == principalID || sess.sessionSubject == principalID) && (lineID == "" || sess.lineID == lineID) {
			calls = append(calls, callID)
		}
	}
	s.mu.Unlock()
	for _, callID := range calls {
		s.RevokeCall(callID)
	}
}

func (s *Service) consumeGrantAndAttach(subject, token string, conn *signalConn) (*activeSignalingSession, error) {
	now := s.cfg.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredGrantsLocked(now)

	g, ok := s.grants[token]
	if !ok || g.consumed || g.revoked || !now.Before(g.expiresAt) || g.SessionSubject != subject {
		return nil, errors.New("signaling grant invalid, expired, or already used")
	}
	g.consumed = true

	sess := &activeSignalingSession{
		sessionSubject:         g.SessionSubject,
		principalID:            g.PrincipalID,
		accountID:              g.AccountID,
		callID:                 g.CallID,
		operationID:            g.OperationID,
		lineID:                 g.LineID,
		cardID:                 g.CardID,
		fence:                  g.Fence,
		mediaSessionID:         g.MediaSessionID,
		mediaEpoch:             g.MediaEpoch,
		iceRestartEpoch:        g.ICERestartEpoch,
		allowedTransports:      append([]telephony.TransportTier(nil), g.AllowedTransports...),
		mediaPrivacyPolicy:     g.MediaPrivacyPolicy,
		peerEncryptionRequired: g.PeerEncryptionRequired,
		preflightChallenge:     g.PreflightChallenge,
		callerICEServers:       append([]turnrelay.ICEServerDescriptor(nil), g.CallerICEServers...),
		hostICEServers:         append([]turnrelay.ICEServerDescriptor(nil), g.HostICEServers...),
		callerTURNOpaqueID:     g.CallerTURNOpaqueID,
		hostTURNOpaqueID:       g.HostTURNOpaqueID,
		callerConn:             conn,
		candCounts:             make(map[string]int),
	}
	if prev := s.sessions[g.CallID]; prev != nil {
		prev.mu.Lock()
		oldConn := prev.callerConn
		prev.callerConn = nil
		prev.mu.Unlock()
		if oldConn != nil {
			oldConn.close(websocket.StatusGoingAway, "signaling superseded")
		}
	}
	s.sessions[g.CallID] = sess
	return sess, nil
}

func (s *Service) detachCaller(sess *activeSignalingSession, conn *signalConn) {
	sess.mu.Lock()
	if sess.callerConn == conn {
		sess.callerConn = nil
	}
	sess.mu.Unlock()
}

func (s *Service) relayIPsFor(opaqueID string) map[string]struct{} {
	if s.cfg.TURN == nil || opaqueID == "" {
		return nil
	}
	ips := s.cfg.TURN.RelayIPsForEndpoint(opaqueID)
	if len(ips) == 0 {
		return nil
	}
	return ips
}

func (s *Service) validSignalingOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	// Unlike httpx.SameOrigin, /v1/signaling/ws ALWAYS requires a non-empty Origin!
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	if !strings.EqualFold(parsed.Host, r.Host) {
		return false
	}
	if strings.EqualFold(parsed.Scheme, "https") {
		return true
	}
	if s.cfg.AllowLoopbackHTTPForTest && strings.EqualFold(parsed.Scheme, "http") {
		host := parsed.Hostname()
		ip := net.ParseIP(host)
		return host == "localhost" || (ip != nil && ip.IsLoopback())
	}
	return false
}

func (s *Service) purgeExpiredGrantsLocked(now time.Time) {
	for tok, g := range s.grants {
		if g.consumed || g.revoked || now.After(g.expiresAt.Add(time.Minute)) {
			delete(s.grants, tok)
		}
	}
}

func (s *Service) nextSignalID() string {
	s.mu.Lock()
	s.seq++
	n := s.seq
	s.mu.Unlock()
	return fmt.Sprintf("sig-%d", n)
}

func randomGrantToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func decodeStrictJSON(payload []byte, target any) error {
	if len(payload) == 0 || len(payload) > MaxSignalingMessageBytes {
		return errors.New("invalid signaling payload size")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON in signaling frame")
	}
	return nil
}
