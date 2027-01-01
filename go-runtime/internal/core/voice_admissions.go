package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/operations"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// VoiceRouteDescriptor is Core's non-secret per-line voice capability
// descriptor projected in BOTH /v1/browser/ws and /v1/mobile/ws across
// core_vowifi, core_cellular, and agent_hosted lines.
type VoiceRouteDescriptor struct {
	LineID             string                `json:"line_id"`
	CardID             string                `json:"card_id"`
	ExecutionKind      string                `json:"execution_kind"`
	ManagementMode     string                `json:"management_mode"`
	ProviderKind       string                `json:"provider_kind"`
	HostAgentID        string                `json:"host_agent_id,omitempty"`
	HostLabel          string                `json:"host_label,omitempty"`
	PresenceState      string                `json:"presence_state"`
	VoiceReady         bool                  `json:"voice_ready"`
	FullDuplexRequired bool                  `json:"full_duplex_required"`
	BlockingReason     string                `json:"blocking_reason,omitempty"`
	Quarantined        bool                  `json:"quarantined,omitempty"`
	ExecutionRevision  uint64                `json:"execution_revision,omitempty"`
	TransportTiers     []string              `json:"transport_tiers"`
	AdmissionURL       string                `json:"admission_url"`
	SignalingURL       string                `json:"signaling_url,omitempty"`
	MediaFormat        telephony.AudioFormat `json:"media_format"`
}

func readinessBlockingCode(r state.Readiness) string {
	for _, f := range r.Facts {
		if !f.Available && f.Code != "" {
			return f.Code
		}
	}
	if len(r.Blocked) > 0 {
		return string(r.Blocked[0])
	}
	return ""
}

func (s *Server) voiceRouteDescriptors(at time.Time, catalog linecatalog.Snapshot, lines []events.LineProjection, hostedLines []HostedLineProjection) []VoiceRouteDescriptor {
	opsByLine := make(map[string]map[string]state.Readiness, len(lines))
	for _, lp := range lines {
		opsByLine[lp.LineID] = lp.Operations
	}
	claims := s.liveCardClaims(at)
	relayFmt := telephony.PCM8kMono20ms()
	routes := make([]VoiceRouteDescriptor, 0, len(hostedLines)+len(catalog.Lines))

	// 1. Agent-hosted voice routes.
	webrtcChecker, hasWebRTCChecker := s.agents.(interface {
		SupportsWebRTCMedia(agentID, processGeneration string) bool
	})
	for _, hl := range hostedLines {
		quarantined := s.hostedCalls != nil && s.hostedCalls.LineQuarantined(hl.LineID)
		blocking := hl.BlockingReason
		voiceReady := hl.VoiceReady && hl.Enabled && !quarantined
		if quarantined {
			blocking = "hosted_line_quarantined"
		}
		tiers := []string{string(telephony.TransportCoreWSS)}
		signalingURL := ""
		if s.signaling != nil && hl.Fence != nil && (!hasWebRTCChecker || webrtcChecker.SupportsWebRTCMedia(hl.HostAgentID, hl.Fence.ProcessGeneration)) {
			tiers = []string{
				string(telephony.TransportWebRTCDirect),
				string(telephony.TransportWebRTCTURN),
				string(telephony.TransportCoreWSS),
			}
			signalingURL = "/v1/signaling/ws"
		}
		routes = append(routes, VoiceRouteDescriptor{
			LineID:             hl.LineID,
			CardID:             hl.CardID,
			ExecutionKind:      string(telephony.ExecutionAgentHosted),
			ManagementMode:     string(telephony.ManagementHostOnly),
			ProviderKind:       hl.ProviderKind,
			HostAgentID:        hl.HostAgentID,
			HostLabel:          hl.HostLabel,
			PresenceState:      hl.PresenceState,
			VoiceReady:         voiceReady,
			FullDuplexRequired: true,
			BlockingReason:     blocking,
			Quarantined:        quarantined,
			ExecutionRevision:  hl.ExecutionRevision,
			TransportTiers:     tiers,
			AdmissionURL:       "/v1/calls/admissions",
			SignalingURL:       signalingURL,
			MediaFormat:        relayFmt,
		})
	}

	// 2. Core-managed VoWiFi and Cellular routes.
	for _, line := range catalog.Lines {
		if line.Deleted || line.IsAgentHosted() {
			continue
		}
		ops := opsByLine[line.ID]
		summary := claims[line.CardID]

		// Core VoWiFi route.
		vowifiReady := false
		vowifiPresence := PresenceOffline
		vowifiBlocking := ""
		if !line.Enabled {
			vowifiPresence = "disabled"
			vowifiBlocking = "line_disabled"
		} else if summary.Conflict {
			vowifiPresence = "conflict"
			vowifiBlocking = "card_identity_ambiguous"
		} else if r, ok := ops[operations.VoWiFiCall]; ok {
			vowifiReady = r.Ready
			if r.Ready {
				vowifiPresence = "ready"
			} else {
				vowifiPresence = "degraded"
				vowifiBlocking = readinessBlockingCode(r)
			}
		} else if len(summary.SharedClaims) > 0 {
			vowifiPresence = PresenceActive
		}
		routes = append(routes, VoiceRouteDescriptor{
			LineID:             line.ID,
			CardID:             line.CardID,
			ExecutionKind:      string(telephony.ExecutionCoreManaged),
			ManagementMode:     string(telephony.ManagementCoreManaged),
			ProviderKind:       string(telephony.ProviderCoreVoWiFi),
			PresenceState:      vowifiPresence,
			VoiceReady:         vowifiReady,
			FullDuplexRequired: true,
			BlockingReason:     vowifiBlocking,
			TransportTiers:     []string{string(telephony.TransportCoreWSS)},
			AdmissionURL:       "/v1/calls/admissions",
			MediaFormat:        relayFmt,
		})

		// Core Cellular route (projected whenever a live modem claim exists or cellular readiness is present).
		modemAgentID := ""
		for _, c := range summary.SharedClaims {
			if c.Kind == "modem" {
				modemAgentID = c.AgentID
				break
			}
		}
		cellReadiness, hasCellOps := ops[operations.CellularCall]
		if modemAgentID != "" || hasCellOps {
			cellReady := line.Enabled && !summary.Conflict && (cellReadiness.Ready || modemAgentID != "")
			cellPresence := PresenceOffline
			cellBlocking := ""
			if !line.Enabled {
				cellPresence = "disabled"
				cellBlocking = "line_disabled"
				cellReady = false
			} else if summary.Conflict {
				cellPresence = "conflict"
				cellBlocking = "card_identity_ambiguous"
				cellReady = false
			} else if cellReadiness.Ready {
				cellPresence = "ready"
			} else if modemAgentID != "" {
				cellPresence = PresenceActive
				if hasCellOps && !cellReadiness.Ready {
					cellReady = false
					cellBlocking = readinessBlockingCode(cellReadiness)
				}
			} else if hasCellOps {
				cellPresence = "degraded"
				cellBlocking = readinessBlockingCode(cellReadiness)
				cellReady = false
			}
			hostLabel := modemAgentID
			if s.agentMetadata != nil && modemAgentID != "" {
				if label, _, _ := s.agentMetadata.AgentMetadataFor(modemAgentID); label != "" {
					hostLabel = label
				}
			}
			routes = append(routes, VoiceRouteDescriptor{
				LineID:             line.ID,
				CardID:             line.CardID,
				ExecutionKind:      string(telephony.ExecutionCoreManaged),
				ManagementMode:     string(telephony.ManagementCoreManaged),
				ProviderKind:       string(telephony.ProviderCoreCellular),
				HostAgentID:        modemAgentID,
				HostLabel:          hostLabel,
				PresenceState:      cellPresence,
				VoiceReady:         cellReady,
				FullDuplexRequired: true,
				BlockingReason:     cellBlocking,
				TransportTiers:     []string{string(telephony.TransportCoreWSS)},
				AdmissionURL:       "/v1/calls/admissions",
				MediaFormat:        relayFmt,
			})
		}
	}

	sort.Slice(routes, func(i, j int) bool {
		if routes[i].LineID != routes[j].LineID {
			return routes[i].LineID < routes[j].LineID
		}
		return routes[i].ProviderKind < routes[j].ProviderKind
	})
	return routes
}

// CallAdmissionsAuth authenticates callers of /v1/calls/admissions.
type CallAdmissionsAuth interface {
	VerifyBrowserSession(context.Context, *http.Request) (string, error)
	AuthorizeBrowserMutation(*http.Request) (string, error)
}

// CallAdmissionsCatalog resolves line metadata for routing admissions.
type CallAdmissionsCatalog interface {
	Get(string) (linecatalog.Line, error)
}

// CallAdmissionsConfig wires the additive lean 5-endpoint /v1/calls/admissions
// facade across agent_hosted, core_vowifi, and core_cellular without
// duplicating media or call owners.
type CallAdmissionsConfig struct {
	Auth          CallAdmissionsAuth
	Catalog       CallAdmissionsCatalog
	Hosted        *hostedmedia.Service
	MediaLeases   http.Handler
	VoWiFiControl http.Handler
	CellularMedia http.Handler
	Now           func() time.Time
}

type coreAdmissionRecord struct {
	AdmissionID          string
	OwnerLeaseID         string
	Principal            string
	LineID               string
	CardID               string
	ProviderKind         string // "core_vowifi" or "core_cellular"
	Direction            string
	CallID               string
	Callee               string
	IncomingEventID      string
	SIMSessionGeneration string
	NativeCallIndex      int
	CallOccurrence       uint64
	MediaSessionID       string
	WSPath               string
	State                string
	CreatedAt            time.Time
	ExpiresAt            time.Time
}

// CallAdmissionsHandler implements the additive 5-endpoint /v1/calls/admissions facade:
//  1. POST   /v1/calls/admissions
//  2. GET    /v1/calls/admissions/{admissionID}
//  3. POST   /v1/calls/admissions/{admissionID}/commit
//  4. POST   /v1/calls/admissions/{admissionID}/actions
//  5. DELETE /v1/calls/admissions/{admissionID}
type CallAdmissionsHandler struct {
	cfg            CallAdmissionsConfig
	mu             sync.Mutex
	coreAdmissions map[string]*coreAdmissionRecord
}

func NewCallAdmissionsHandler(cfg CallAdmissionsConfig) (*CallAdmissionsHandler, error) {
	if cfg.Auth == nil || cfg.Catalog == nil {
		return nil, errors.New("call admissions handler requires auth and catalog")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &CallAdmissionsHandler{
		cfg:            cfg,
		coreAdmissions: make(map[string]*coreAdmissionRecord),
	}, nil
}

func (h *CallAdmissionsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.RawQuery != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_call_admission_query"})
		return
	}
	path := r.URL.Path
	switch {
	case path == "/v1/calls/admissions" && r.Method == http.MethodPost:
		h.handlePrepare(w, r)
	case strings.HasPrefix(path, "/v1/calls/admissions/"):
		rest := strings.TrimPrefix(path, "/v1/calls/admissions/")
		parts := strings.Split(rest, "/")
		if len(parts) == 1 && parts[0] != "" {
			admissionID := parts[0]
			switch r.Method {
			case http.MethodGet:
				h.handleGet(w, r, admissionID)
			case http.MethodDelete:
				h.handleDelete(w, r, admissionID)
			default:
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
			}
			return
		}
		if len(parts) == 2 && parts[0] != "" && r.Method == http.MethodPost {
			admissionID, op := parts[0], parts[1]
			switch op {
			case "commit":
				h.handleCommit(w, r, admissionID)
				return
			case "actions":
				h.handleActions(w, r, admissionID)
				return
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "call_admission_route_not_found"})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
	}
}

func (h *CallAdmissionsHandler) authorizeMutationPrincipal(r *http.Request) (string, adminauth.PrincipalContext, error) {
	if pa, ok := h.cfg.Auth.(interface {
		AuthorizeBrowserMutationPrincipal(*http.Request) (adminauth.PrincipalContext, error)
	}); ok {
		pc, err := pa.AuthorizeBrowserMutationPrincipal(r)
		if err != nil {
			return "", adminauth.PrincipalContext{}, err
		}
		return pc.Subject, pc, nil
	}
	subject, err := h.cfg.Auth.AuthorizeBrowserMutation(r)
	if err != nil {
		return "", adminauth.PrincipalContext{}, err
	}
	pc := accesscontrol.PrincipalFromRequest(r)
	pc.Subject = subject
	return subject, pc, nil
}

func (h *CallAdmissionsHandler) handlePrepare(w http.ResponseWriter, r *http.Request) {
	principal, pc, err := h.authorizeMutationPrincipal(r)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "browser_authorization_failed"})
		return
	}
	r = r.WithContext(adminauth.WithPrincipal(r.Context(), pc))
	var input struct {
		LineID                    string                       `json:"line_id"`
		ExpectedCardID            string                       `json:"expected_card_id,omitempty"`
		ExpectedExecutionRevision uint64                       `json:"expected_execution_revision,omitempty"`
		ProviderKind              string                       `json:"provider_kind,omitempty"`
		Direction                 string                       `json:"direction"`
		Callee                    string                       `json:"callee,omitempty"`
		IncomingEventID           string                       `json:"incoming_event_id,omitempty"`
		CallID                    string                       `json:"call_id,omitempty"`
		OperationID               string                       `json:"operation_id,omitempty"`
		ClientInstance            string                       `json:"client_instance,omitempty"`
		SIMSessionGeneration      string                       `json:"sim_session_generation,omitempty"`
		NativeCallIndex           int                          `json:"native_call_index,omitempty"`
		CallOccurrence            uint64                       `json:"call_occurrence,omitempty"`
		MediaPrivacyPolicy        telephony.MediaPrivacyPolicy `json:"media_privacy_policy,omitempty"`
		PeerEncryptionRequired    bool                         `json:"peer_encryption_required,omitempty"`
		PreferredTransports       []telephony.TransportTier    `json:"preferred_transports,omitempty"`
	}
	if err := httpx.DecodeStrictJSON(w, r, 8192, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_call_admission_request"})
		return
	}
	input.LineID = strings.TrimSpace(input.LineID)
	input.Direction = strings.TrimSpace(input.Direction)
	input.ProviderKind = strings.TrimSpace(input.ProviderKind)
	if input.LineID == "" || (input.Direction != "out" && input.Direction != "in") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_call_admission_request"})
		return
	}
	line, err := h.cfg.Catalog.Get(input.LineID)
	if err != nil || line.Deleted {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "line_not_found"})
		return
	}

	// Route 1: Agent-hosted voice line -> hostedmedia.Service.
	if line.IsAgentHosted() {
		if h.cfg.Hosted == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "hosted_voice_unavailable"})
			return
		}
		res, prepErr := h.cfg.Hosted.Prepare(r.Context(), hostedmedia.PrepareRequest{
			Account:                   pc.AccountID,
			Principal:                 principal,
			PrincipalContext:          &pc,
			ClientInstance:            input.ClientInstance,
			LineID:                    input.LineID,
			ExpectedCardID:            input.ExpectedCardID,
			ExpectedExecutionRevision: input.ExpectedExecutionRevision,
			Direction:                 input.Direction,
			Callee:                    input.Callee,
			IncomingEventID:           input.IncomingEventID,
			CallID:                    input.CallID,
			OperationID:               input.OperationID,
			MediaPrivacyPolicy:        input.MediaPrivacyPolicy,
			PeerEncryptionRequired:    input.PeerEncryptionRequired,
			PreferredTransports:       input.PreferredTransports,
		})
		if prepErr != nil {
			writeHostedMediaError(w, prepErr)
			return
		}
		writeJSON(w, http.StatusCreated, res)
		return
	}

	// Core-managed line: dispatch to core_cellular or core_vowifi (never duplicating owners).
	providerKind := input.ProviderKind
	if providerKind == "" {
		providerKind = string(telephony.ProviderCoreVoWiFi)
	}
	cardID := strings.TrimSpace(line.CardID)
	if input.ExpectedCardID != "" && strings.TrimSpace(input.ExpectedCardID) != cardID {
		writeJSON(w, http.StatusConflict, map[string]string{"code": "paid_action_card_mismatch"})
		return
	}
	callID := strings.TrimSpace(input.CallID)
	if callID == "" {
		if input.Direction == "in" && input.IncomingEventID != "" {
			callID = strings.TrimSpace(input.IncomingEventID)
		} else {
			rnd, _ := randomAdmissionToken()
			callID = "call-" + rnd[:16]
		}
	}

	switch providerKind {
	case string(telephony.ProviderCoreVoWiFi):
		if h.cfg.MediaLeases == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "vowifi_media_unavailable"})
			return
		}
		status, body := invokeSubHandler(r, http.MethodPost, "/v1/media/leases", map[string]any{
			"line_id": input.LineID,
			"call_id": callID,
		}, h.cfg.MediaLeases)
		if status < 200 || status >= 300 {
			writeRawSubResponse(w, status, body)
			return
		}
		var leaseResp struct {
			SessionID string    `json:"session_id"`
			WSPath    string    `json:"ws_path"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if json.Unmarshal(body, &leaseResp) != nil || leaseResp.SessionID == "" {
			writeJSON(w, http.StatusBadGateway, map[string]string{"code": "invalid_vowifi_lease_response"})
			return
		}
		rec := h.storeCoreAdmission(coreAdmissionRecord{
			Principal:       principal,
			LineID:          input.LineID,
			CardID:          cardID,
			ProviderKind:    providerKind,
			Direction:       input.Direction,
			CallID:          callID,
			Callee:          strings.TrimSpace(input.Callee),
			IncomingEventID: strings.TrimSpace(input.IncomingEventID),
			MediaSessionID:  leaseResp.SessionID,
			WSPath:          leaseResp.WSPath,
			State:           "ready",
			CreatedAt:       h.cfg.Now().UTC(),
			ExpiresAt:       leaseResp.ExpiresAt,
		})
		writeJSON(w, http.StatusCreated, hostedmedia.PrepareResult{
			AdmissionID:     rec.AdmissionID,
			LineID:          rec.LineID,
			CardID:          rec.CardID,
			ExecutionKind:   string(telephony.ExecutionCoreManaged),
			ProviderKind:    rec.ProviderKind,
			Direction:       rec.Direction,
			CallID:          rec.CallID,
			IncomingEventID: rec.IncomingEventID,
			MediaSessionID:  rec.MediaSessionID,
			OwnerLeaseID:    rec.OwnerLeaseID,
			WSPath:          rec.WSPath,
			AudioFormat:     telephony.PCM8kMono20ms(),
			State:           "ready",
			ExpiresAt:       rec.ExpiresAt,
		})

	case string(telephony.ProviderCoreCellular):
		if h.cfg.CellularMedia == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "cellular_media_unavailable"})
			return
		}
		payload := map[string]any{
			"line_id":          input.LineID,
			"call_id":          callID,
			"expected_card_id": cardID,
		}
		if input.Direction == "in" {
			payload["operation_id"] = strings.TrimSpace(input.OperationID)
			payload["incoming_event_id"] = strings.TrimSpace(input.IncomingEventID)
			payload["sim_session_generation"] = strings.TrimSpace(input.SIMSessionGeneration)
			payload["native_call_index"] = input.NativeCallIndex
			payload["call_occurrence"] = input.CallOccurrence
		}
		status, body := invokeSubHandler(r, http.MethodPost, "/v1/cellular/media/leases", payload, h.cfg.CellularMedia)
		if status < 200 || status >= 300 {
			writeRawSubResponse(w, status, body)
			return
		}
		var leaseResp struct {
			SessionID string    `json:"session_id"`
			WSPath    string    `json:"ws_path"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if json.Unmarshal(body, &leaseResp) != nil || leaseResp.SessionID == "" {
			writeJSON(w, http.StatusBadGateway, map[string]string{"code": "invalid_cellular_lease_response"})
			return
		}
		rec := h.storeCoreAdmission(coreAdmissionRecord{
			Principal:            principal,
			LineID:               input.LineID,
			CardID:               cardID,
			ProviderKind:         providerKind,
			Direction:            input.Direction,
			CallID:               callID,
			Callee:               strings.TrimSpace(input.Callee),
			IncomingEventID:      strings.TrimSpace(input.IncomingEventID),
			SIMSessionGeneration: strings.TrimSpace(input.SIMSessionGeneration),
			NativeCallIndex:      input.NativeCallIndex,
			CallOccurrence:       input.CallOccurrence,
			MediaSessionID:       leaseResp.SessionID,
			WSPath:               leaseResp.WSPath,
			State:                "ready",
			CreatedAt:            h.cfg.Now().UTC(),
			ExpiresAt:            leaseResp.ExpiresAt,
		})
		writeJSON(w, http.StatusCreated, hostedmedia.PrepareResult{
			AdmissionID:     rec.AdmissionID,
			LineID:          rec.LineID,
			CardID:          rec.CardID,
			ExecutionKind:   string(telephony.ExecutionCoreManaged),
			ProviderKind:    rec.ProviderKind,
			Direction:       rec.Direction,
			CallID:          rec.CallID,
			IncomingEventID: rec.IncomingEventID,
			MediaSessionID:  rec.MediaSessionID,
			OwnerLeaseID:    rec.OwnerLeaseID,
			WSPath:          rec.WSPath,
			AudioFormat:     telephony.PCM8kMono20ms(),
			State:           "ready",
			ExpiresAt:       rec.ExpiresAt,
		})

	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "unsupported_provider_kind"})
	}
}

func (h *CallAdmissionsHandler) handleGet(w http.ResponseWriter, r *http.Request, admissionID string) {
	principal, err := h.cfg.Auth.VerifyBrowserSession(r.Context(), r)
	if err != nil || strings.TrimSpace(principal) == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "authentication_required"})
		return
	}
	if rec, ok := h.lookupCoreAdmission(principal, admissionID); ok {
		writeJSON(w, http.StatusOK, hostedmedia.AdmissionSnapshot{
			AdmissionID:     rec.AdmissionID,
			LineID:          rec.LineID,
			CardID:          rec.CardID,
			ExecutionKind:   string(telephony.ExecutionCoreManaged),
			ProviderKind:    rec.ProviderKind,
			Direction:       rec.Direction,
			CallID:          rec.CallID,
			IncomingEventID: rec.IncomingEventID,
			MediaSessionID:  rec.MediaSessionID,
			OwnerLeaseID:    rec.OwnerLeaseID,
			WSPath:          rec.WSPath,
			AudioFormat:     telephony.PCM8kMono20ms(),
			State:           rec.State,
			CreatedAt:       rec.CreatedAt,
			ExpiresAt:       rec.ExpiresAt,
		})
		return
	}
	if h.cfg.Hosted != nil {
		snap, getErr := h.cfg.Hosted.Get(principal, admissionID)
		if getErr == nil {
			writeJSON(w, http.StatusOK, snap)
			return
		}
		writeHostedMediaError(w, getErr)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"code": "call_admission_not_found"})
}

func (h *CallAdmissionsHandler) handleCommit(w http.ResponseWriter, r *http.Request, admissionID string) {
	principal, pc, err := h.authorizeMutationPrincipal(r)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "browser_authorization_failed"})
		return
	}
	r = r.WithContext(adminauth.WithPrincipal(r.Context(), pc))
	var input struct {
		Action          string `json:"action"` // "dial" or "answer"
		OperationID     string `json:"operation_id"`
		OwnerLeaseID    string `json:"owner_lease_id,omitempty"`
		Callee          string `json:"callee,omitempty"`
		IncomingEventID string `json:"incoming_event_id,omitempty"`
		MediaBufferMS   int    `json:"media_buffer_ms,omitempty"`
	}
	if err := httpx.DecodeStrictJSON(w, r, 4096, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_commit_request"})
		return
	}
	if rec, ok := h.lookupCoreAdmission(principal, admissionID); ok {
		if input.OwnerLeaseID != "" && input.OwnerLeaseID != rec.OwnerLeaseID {
			writeJSON(w, http.StatusForbidden, map[string]string{"code": "call_owner_lease_mismatch"})
			return
		}
		h.commitCoreAdmission(w, r, rec, input.Action, input.OperationID, input.Callee, input.MediaBufferMS)
		return
	}
	if h.cfg.Hosted == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "call_admission_not_found"})
		return
	}
	res, commitErr := h.cfg.Hosted.Commit(r.Context(), hostedmedia.CommitRequest{
		Principal:        principal,
		PrincipalContext: &pc,
		AdmissionID:      admissionID,
		Action:           input.Action,
		OperationID:      input.OperationID,
		OwnerLeaseID:     input.OwnerLeaseID,
		Callee:           input.Callee,
		IncomingEventID:  input.IncomingEventID,
	})
	if commitErr != nil {
		writeHostedMediaError(w, commitErr)
		return
	}
	status := http.StatusOK
	if res.State == "uncertain" {
		status = http.StatusAccepted
	}
	writeJSON(w, status, res)
}

func legacyBodyIndicatesUncertain(status int, body []byte) bool {
	if status == http.StatusAccepted {
		return true
	}
	var probe struct {
		State string `json:"state"`
		Code  string `json:"code"`
	}
	if json.Unmarshal(body, &probe) == nil {
		if strings.Contains(strings.ToLower(probe.State), "uncertain") ||
			strings.Contains(strings.ToLower(probe.Code), "uncertain") {
			return true
		}
	}
	return false
}

func (h *CallAdmissionsHandler) commitCoreAdmission(w http.ResponseWriter, r *http.Request, rec *coreAdmissionRecord, action, operationID, callee string, mediaBufferMS int) {
	// L1: Enforce action/direction parity matching hostedmedia.Commit.
	if (action == "dial" && rec.Direction != "out") || (action == "answer" && rec.Direction != "in") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "admission_direction_mismatch"})
		return
	}
	if callee == "" {
		callee = rec.Callee
	}
	if mediaBufferMS <= 0 {
		mediaBufferMS = 100
	}
	switch rec.ProviderKind {
	case string(telephony.ProviderCoreVoWiFi):
		if h.cfg.VoWiFiControl == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "vowifi_control_unavailable"})
			return
		}
		var targetPath string
		var payload map[string]any
		switch action {
		case "dial":
			targetPath = "/v1/lines/" + rec.LineID + "/vowifi/calls/start"
			payload = map[string]any{
				"operation_id":     operationID,
				"call_id":          rec.CallID,
				"media_session_id": rec.MediaSessionID,
				"callee":           callee,
				"media_buffer_ms":  mediaBufferMS,
				"expected_card_id": rec.CardID,
			}
		case "answer":
			targetPath = "/v1/lines/" + rec.LineID + "/vowifi/calls/incoming/answer"
			payload = map[string]any{
				"operation_id":     operationID,
				"call_id":          rec.CallID,
				"media_session_id": rec.MediaSessionID,
				"media_buffer_ms":  mediaBufferMS,
			}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_commit_action"})
			return
		}
		status, body := invokeSubHandler(r, http.MethodPost, targetPath, payload, h.cfg.VoWiFiControl)
		if status < 200 || status >= 300 {
			writeRawSubResponse(w, status, body)
			return
		}
		// L1: Preserve legacy 202 / uncertain responses instead of flattening to admitted.
		if legacyBodyIndicatesUncertain(status, body) {
			h.setCoreAdmissionState(rec.AdmissionID, "uncertain")
			writeJSON(w, http.StatusAccepted, hostedmedia.CommitResult{
				AdmissionID:    rec.AdmissionID,
				LineID:         rec.LineID,
				CallID:         rec.CallID,
				MediaSessionID: rec.MediaSessionID,
				OwnerLeaseID:   rec.OwnerLeaseID,
				State:          "uncertain",
				CallPhase:      "uncertain",
				Code:           string(telephony.DialOutcomeDispatchedUncertain),
			})
			return
		}
		h.setCoreAdmissionState(rec.AdmissionID, "active")
		writeJSON(w, http.StatusOK, hostedmedia.CommitResult{
			AdmissionID:    rec.AdmissionID,
			LineID:         rec.LineID,
			CallID:         rec.CallID,
			MediaSessionID: rec.MediaSessionID,
			OwnerLeaseID:   rec.OwnerLeaseID,
			State:          "active",
			CallPhase:      "active",
			Code:           "admitted",
		})

	case string(telephony.ProviderCoreCellular):
		if h.cfg.CellularMedia == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "cellular_media_unavailable"})
			return
		}
		var targetPath string
		var payload map[string]any
		switch action {
		case "dial":
			targetPath = "/v1/lines/" + rec.LineID + "/cellular/calls/start"
			payload = map[string]any{
				"operation_id":     operationID,
				"session_id":       rec.MediaSessionID,
				"callee":           callee,
				"expected_card_id": rec.CardID,
			}
		case "answer":
			targetPath = "/v1/lines/" + rec.LineID + "/cellular/calls/answer"
			payload = map[string]any{
				"operation_id":           operationID,
				"session_id":             rec.MediaSessionID,
				"incoming_event_id":      rec.IncomingEventID,
				"expected_card_id":       rec.CardID,
				"sim_session_generation": rec.SIMSessionGeneration,
				"native_call_index":      rec.NativeCallIndex,
				"call_occurrence":        rec.CallOccurrence,
			}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_commit_action"})
			return
		}
		status, body := invokeSubHandler(r, http.MethodPost, targetPath, payload, h.cfg.CellularMedia)
		if status < 200 || status >= 300 {
			writeRawSubResponse(w, status, body)
			return
		}
		if legacyBodyIndicatesUncertain(status, body) {
			h.setCoreAdmissionState(rec.AdmissionID, "uncertain")
			writeJSON(w, http.StatusAccepted, hostedmedia.CommitResult{
				AdmissionID:    rec.AdmissionID,
				LineID:         rec.LineID,
				CallID:         rec.CallID,
				MediaSessionID: rec.MediaSessionID,
				OwnerLeaseID:   rec.OwnerLeaseID,
				State:          "uncertain",
				CallPhase:      "uncertain",
				Code:           string(telephony.DialOutcomeDispatchedUncertain),
			})
			return
		}
		h.setCoreAdmissionState(rec.AdmissionID, "active")
		writeJSON(w, http.StatusOK, hostedmedia.CommitResult{
			AdmissionID:    rec.AdmissionID,
			LineID:         rec.LineID,
			CallID:         rec.CallID,
			MediaSessionID: rec.MediaSessionID,
			OwnerLeaseID:   rec.OwnerLeaseID,
			State:          "active",
			CallPhase:      "active",
			Code:           "admitted",
		})
	}
}

func (h *CallAdmissionsHandler) handleActions(w http.ResponseWriter, r *http.Request, admissionID string) {
	principal, pc, err := h.authorizeMutationPrincipal(r)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "browser_authorization_failed"})
		return
	}
	r = r.WithContext(adminauth.WithPrincipal(r.Context(), pc))
	var input struct {
		Action          string `json:"action"` // "hangup", "dtmf", "reject"
		OperationID     string `json:"operation_id"`
		OwnerLeaseID    string `json:"owner_lease_id"`
		DTMFSignal      string `json:"dtmf_signal,omitempty"`
		DTMFDurationMS  int    `json:"dtmf_duration_ms,omitempty"`
		ReasonCode      string `json:"reason_code,omitempty"`
		IncomingEventID string `json:"incoming_event_id,omitempty"`
	}
	if err := httpx.DecodeStrictJSON(w, r, 4096, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_call_action"})
		return
	}
	if rec, ok := h.lookupCoreAdmission(principal, admissionID); ok {
		if input.OwnerLeaseID == "" || input.OwnerLeaseID != rec.OwnerLeaseID {
			writeJSON(w, http.StatusForbidden, map[string]string{"code": "call_owner_lease_mismatch"})
			return
		}
		h.actionCoreAdmission(w, r, rec, input.Action, input.OperationID, input.DTMFSignal, input.DTMFDurationMS, input.ReasonCode)
		return
	}
	if h.cfg.Hosted == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "call_admission_not_found"})
		return
	}
	res, actErr := h.cfg.Hosted.ExecuteAction(r.Context(), hostedmedia.ActionRequest{
		Principal:       principal,
		AdmissionID:     admissionID,
		Action:          input.Action,
		OperationID:     input.OperationID,
		OwnerLeaseID:    input.OwnerLeaseID,
		DTMFSignal:      input.DTMFSignal,
		DTMFDurationMS:  input.DTMFDurationMS,
		ReasonCode:      input.ReasonCode,
		IncomingEventID: input.IncomingEventID,
	})
	if actErr != nil {
		writeHostedMediaError(w, actErr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *CallAdmissionsHandler) actionCoreAdmission(w http.ResponseWriter, r *http.Request, rec *coreAdmissionRecord, action, operationID, dtmfSignal string, dtmfDurationMS int, reasonCode string) {
	if reasonCode == "" {
		reasonCode = "user_hangup"
	}
	switch rec.ProviderKind {
	case string(telephony.ProviderCoreVoWiFi):
		if h.cfg.VoWiFiControl == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "vowifi_control_unavailable"})
			return
		}
		var targetPath string
		var payload map[string]any
		switch action {
		case "hangup":
			targetPath = "/v1/lines/" + rec.LineID + "/vowifi/calls/end"
			payload = map[string]any{"operation_id": operationID, "call_id": rec.CallID, "reason_code": reasonCode}
		case "dtmf":
			targetPath = "/v1/lines/" + rec.LineID + "/vowifi/calls/dtmf"
			payload = map[string]any{"operation_id": operationID, "call_id": rec.CallID, "signal": dtmfSignal, "duration_ms": dtmfDurationMS}
		case "reject":
			targetPath = "/v1/lines/" + rec.LineID + "/vowifi/calls/incoming/reject"
			payload = map[string]any{"operation_id": operationID, "call_id": rec.CallID, "reason_code": reasonCode}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_call_action"})
			return
		}
		status, body := invokeSubHandler(r, http.MethodPost, targetPath, payload, h.cfg.VoWiFiControl)
		if status < 200 || status >= 300 {
			writeRawSubResponse(w, status, body)
			return
		}
		state := "active"
		if action == "hangup" || action == "reject" {
			state = "ended"
			h.deleteCoreAdmission(rec.AdmissionID)
		}
		writeJSON(w, http.StatusOK, hostedmedia.ActionResult{
			AdmissionID: rec.AdmissionID,
			CallID:      rec.CallID,
			Action:      action,
			State:       state,
			Code:        "ok",
		})

	case string(telephony.ProviderCoreCellular):
		if h.cfg.CellularMedia == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "cellular_media_unavailable"})
			return
		}
		var targetPath string
		var payload map[string]any
		switch action {
		case "hangup":
			targetPath = "/v1/lines/" + rec.LineID + "/cellular/calls/hangup"
			payload = map[string]any{"operation_id": operationID, "session_id": rec.MediaSessionID}
		case "dtmf":
			targetPath = "/v1/lines/" + rec.LineID + "/cellular/calls/dtmf"
			payload = map[string]any{"operation_id": operationID, "session_id": rec.MediaSessionID, "signal": dtmfSignal}
		case "reject":
			targetPath = "/v1/lines/" + rec.LineID + "/cellular/calls/reject"
			payload = map[string]any{
				"operation_id":           operationID,
				"incoming_event_id":      rec.IncomingEventID,
				"expected_card_id":       rec.CardID,
				"sim_session_generation": rec.SIMSessionGeneration,
				"native_call_index":      rec.NativeCallIndex,
				"call_occurrence":        rec.CallOccurrence,
			}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_call_action"})
			return
		}
		status, body := invokeSubHandler(r, http.MethodPost, targetPath, payload, h.cfg.CellularMedia)
		if status < 200 || status >= 300 {
			writeRawSubResponse(w, status, body)
			return
		}
		state := "active"
		if action == "hangup" || action == "reject" {
			state = "ended"
			h.deleteCoreAdmission(rec.AdmissionID)
		}
		writeJSON(w, http.StatusOK, hostedmedia.ActionResult{
			AdmissionID: rec.AdmissionID,
			CallID:      rec.CallID,
			Action:      action,
			State:       state,
			Code:        "ok",
		})
	}
}

func (h *CallAdmissionsHandler) handleDelete(w http.ResponseWriter, r *http.Request, admissionID string) {
	principal, err := h.cfg.Auth.AuthorizeBrowserMutation(r)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "browser_authorization_failed"})
		return
	}
	if rec, ok := h.lookupCoreAdmission(principal, admissionID); ok {
		if rec.State == "active" {
			writeJSON(w, http.StatusConflict, map[string]string{"code": "call_must_be_hung_up"})
			return
		}
		switch rec.ProviderKind {
		case string(telephony.ProviderCoreVoWiFi):
			if h.cfg.MediaLeases != nil {
				_, _ = invokeSubHandler(r, http.MethodDelete, "/v1/media/leases", map[string]any{"session_id": rec.MediaSessionID}, h.cfg.MediaLeases)
			}
		case string(telephony.ProviderCoreCellular):
			if h.cfg.CellularMedia != nil {
				status, body := invokeSubHandler(r, http.MethodDelete, "/v1/cellular/media/leases", map[string]any{"session_id": rec.MediaSessionID}, h.cfg.CellularMedia)
				if status >= 400 && status != http.StatusNotFound {
					writeRawSubResponse(w, status, body)
					return
				}
			}
		}
		h.deleteCoreAdmission(rec.AdmissionID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if h.cfg.Hosted == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "call_admission_not_found"})
		return
	}
	if relErr := h.cfg.Hosted.Release(principal, admissionID); relErr != nil {
		writeHostedMediaError(w, relErr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *CallAdmissionsHandler) storeCoreAdmission(rec coreAdmissionRecord) *coreAdmissionRecord {
	admID, _ := randomAdmissionToken()
	ownerID, _ := randomAdmissionToken()
	rec.AdmissionID = "adm-" + admID[:24]
	rec.OwnerLeaseID = "own-" + ownerID[:24]
	now := h.cfg.Now().UTC()
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, existing := range h.coreAdmissions {
		if !existing.ExpiresAt.IsZero() && now.After(existing.ExpiresAt.Add(time.Minute)) && existing.State != "active" {
			delete(h.coreAdmissions, id)
		}
	}
	cp := rec
	h.coreAdmissions[rec.AdmissionID] = &cp
	return &cp
}

func (h *CallAdmissionsHandler) lookupCoreAdmission(principal, admissionID string) (*coreAdmissionRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, ok := h.coreAdmissions[strings.TrimSpace(admissionID)]
	if !ok || rec.Principal != strings.TrimSpace(principal) {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

func (h *CallAdmissionsHandler) setCoreAdmissionState(admissionID, next string) {
	h.mu.Lock()
	if rec, ok := h.coreAdmissions[admissionID]; ok {
		rec.State = next
	}
	h.mu.Unlock()
}

func (h *CallAdmissionsHandler) deleteCoreAdmission(admissionID string) {
	h.mu.Lock()
	delete(h.coreAdmissions, admissionID)
	h.mu.Unlock()
}

func writeHostedMediaError(w http.ResponseWriter, err error) {
	if accesscontrol.WritePolicyError(w, err) {
		return
	}
	var se *hostedmedia.ServiceError
	if errors.As(err, &se) && se.Status > 0 {
		body := map[string]any{"code": se.Code}
		if se.Detail != "" {
			body["detail"] = se.Detail
		}
		writeJSON(w, se.Status, body)
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "hosted_call_error"})
}

type bufferedResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{header: make(http.Header), code: http.StatusOK}
}

func (b *bufferedResponseWriter) Header() http.Header         { return b.header }
func (b *bufferedResponseWriter) WriteHeader(statusCode int)  { b.code = statusCode }
func (b *bufferedResponseWriter) Write(p []byte) (int, error) { return b.body.Write(p) }

func invokeSubHandler(orig *http.Request, method, targetPath string, payload any, handler http.Handler) (int, []byte) {
	raw, _ := json.Marshal(payload)
	subReq, err := http.NewRequestWithContext(orig.Context(), method, targetPath, bytes.NewReader(raw))
	if err != nil {
		return http.StatusInternalServerError, []byte(`{"code":"internal_dispatch_error"}`)
	}
	subReq.Header = orig.Header.Clone()
	subReq.Header.Set("Content-Type", "application/json")
	subReq.RemoteAddr = orig.RemoteAddr
	subReq.Host = orig.Host
	// Populate Go 1.22 PathValues when invoking legacy handlers directly.
	if strings.HasPrefix(targetPath, "/v1/lines/") {
		rest := strings.TrimPrefix(targetPath, "/v1/lines/")
		if idx := strings.IndexByte(rest, '/'); idx > 0 {
			lineID := rest[:idx]
			tail := rest[idx+1:]
			subReq.SetPathValue("lineID", lineID)
			if strings.HasPrefix(tail, "vowifi/") {
				subReq.SetPathValue("operation", strings.TrimPrefix(tail, "vowifi/"))
			} else if strings.HasPrefix(tail, "cellular/calls/") {
				subReq.SetPathValue("operation", strings.TrimPrefix(tail, "cellular/calls/"))
			}
		}
	}
	rec := newBufferedResponseWriter()
	handler.ServeHTTP(rec, subReq)
	return rec.code, rec.body.Bytes()
}

func writeRawSubResponse(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func randomAdmissionToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
