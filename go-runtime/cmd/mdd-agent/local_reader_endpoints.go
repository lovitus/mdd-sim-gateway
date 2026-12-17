package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
)

type localBootstrapResponse struct {
	Version          int                   `json:"version"`
	BuildVersion     string                `json:"build_version,omitempty"`
	Session          string                `json:"session"`
	PipeCapabilities localPipeCapabilities `json:"pipe_capabilities"`
	AgentID          string                `json:"agent_id,omitempty"`
}

type localSIMIdentityRequest struct {
	ReaderName          string `json:"reader_name"`
	SessionGeneration   string `json:"session_generation,omitempty"`
	OwnershipGeneration uint64 `json:"ownership_generation,omitempty"`
}

type localSIMAKARequest struct {
	OperationID         string `json:"operation_id"`
	ReaderName          string `json:"reader_name"`
	SessionGeneration   string `json:"session_generation"`
	OwnershipGeneration uint64 `json:"ownership_generation"`
	CardID              string `json:"card_id"`
	Application         string `json:"application"` // "usim" | "isim"
	RANDB64             string `json:"rand_b64"`
	AUTNB64             string `json:"autn_b64"`
}

type localSIMAKAResponse struct {
	OK      bool   `json:"ok"`
	BodyB64 string `json:"body_b64,omitempty"`
	SW1     byte   `json:"sw1,omitempty"`
	SW2     byte   `json:"sw2,omitempty"`
	Code    string `json:"code,omitempty"`
	Kind    string `json:"kind,omitempty"`
}

type localSIMPINVerifyRequest struct {
	OperationID         string `json:"operation_id"`
	ReaderName          string `json:"reader_name"`
	SessionGeneration   string `json:"session_generation"`
	OwnershipGeneration uint64 `json:"ownership_generation"`
	CardID              string `json:"card_id"`
	Action              string `json:"action"` // "status" | "verify"
	PIN                 string `json:"pin,omitempty"`
}

type localCallLeaseRequest struct {
	Action              string `json:"action"` // "acquire" | "mark_uncertain" | "confirm_ended" | "release" | "reconcile_clear" | "get"
	ReaderName          string `json:"reader_name"`
	ICCID               string `json:"iccid,omitempty"`
	SessionGeneration   string `json:"session_generation,omitempty"`
	OwnershipGeneration string `json:"ownership_generation,omitempty"`
	OperationID         string `json:"operation_id,omitempty"`
}

type localESIMInventoryRequest struct {
	ReaderName          string `json:"reader_name"`
	SessionGeneration   string `json:"session_generation,omitempty"`
	OwnershipGeneration uint64 `json:"ownership_generation,omitempty"`
	EID                 string `json:"eid,omitempty"`
	Refresh             bool   `json:"refresh,omitempty"`
}

type localESIMInventoryResponse struct {
	OK                  bool                           `json:"ok"`
	ReaderName          string                         `json:"reader_name"`
	SessionGeneration   string                         `json:"session_generation"`
	OwnershipGeneration uint64                         `json:"ownership_generation,omitempty"`
	CardID              string                         `json:"card_id,omitempty"`
	EUICC               *agentlink.EUICCFact           `json:"euicc,omitempty"`
	SecureElements      []agentlink.EUICCSlotFact      `json:"secure_elements,omitempty"`
	Deletions           []localESIMDeletionRecord      `json:"deletions,omitempty"`
	ArchivedNotifs      []localESIMNotificationArchive `json:"archived_notifications,omitempty"`
	ReplayIntents       []localESIMReplayIntentRecord  `json:"replay_intents,omitempty"`
	Code                string                         `json:"code,omitempty"`
}

type localESIMProxySpec struct {
	Address  string `json:"address"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

func (p *localESIMProxySpec) toAgentSIMProxy() *agentsim.ProxySOCKS5 {
	if p == nil || strings.TrimSpace(p.Address) == "" {
		return nil
	}
	return &agentsim.ProxySOCKS5{
		Address:  strings.TrimSpace(p.Address),
		Username: p.Username,
		Password: p.Password,
	}
}

type localESIMProfileMutateRequest struct {
	OperationID         string                       `json:"operation_id"`
	ReaderName          string                       `json:"reader_name"`
	SessionGeneration   string                       `json:"session_generation"`
	OwnershipGeneration uint64                       `json:"ownership_generation"`
	EID                 string                       `json:"eid"`
	ICCID               string                       `json:"iccid"`
	Action              agentlink.EUICCProfileAction `json:"action"` // "enable" | "disable" | "nickname" | "refresh" (delete forbidden here)
	ExpectedState       agentlink.EUICCProfileState  `json:"expected_state,omitempty"`
	ExpectedNickname    string                       `json:"expected_nickname,omitempty"`
	Nickname            string                       `json:"nickname,omitempty"`
}

// localESIMDeleteRequest invokes the service-owned ESIM_FINAL idempotent delete
// workflow (pre-inventory, pre-list/archive, durable intent, physical ES10c
// delete, post-refresh readback, and signed payload + SHA-256 archive).
type localESIMDeleteRequest struct {
	OperationID                 string `json:"operation_id"`
	ReaderName                  string `json:"reader_name"`
	SessionGeneration           string `json:"session_generation"`
	OwnershipGeneration         uint64 `json:"ownership_generation"`
	EID                         string `json:"eid"`
	ICCID                       string `json:"iccid"`
	ConfirmICCID                string `json:"confirm_iccid"`
	ConfirmLast4                string `json:"confirm_last4"`
	ConfirmPermanentDelete      bool   `json:"confirm_permanent_delete"`
	ConfirmDeliveryMayBePending bool   `json:"confirm_delivery_may_be_pending"`
	RecoverOnly                 bool   `json:"recover_only,omitempty"`
}

type localESIMDeleteResponse struct {
	OK           bool                           `json:"ok"`
	Operation    localESIMDeletionRecord        `json:"operation"`
	Archives     []localESIMNotificationArchive `json:"archives,omitempty"`
	NeedsRecover bool                           `json:"needs_recover,omitempty"`
	Code         string                         `json:"code,omitempty"`
}

type localESIMDeletionsResponse struct {
	OK            bool                           `json:"ok"`
	Deletions     []localESIMDeletionRecord      `json:"deletions"`
	Archives      []localESIMNotificationArchive `json:"archives"`
	ReplayIntents []localESIMReplayIntentRecord  `json:"replay_intents,omitempty"`
}

type localESIMNotificationRequest struct {
	OperationID           string                            `json:"operation_id"`
	ReaderName            string                            `json:"reader_name"`
	SessionGeneration     string                            `json:"session_generation"`
	OwnershipGeneration   uint64                            `json:"ownership_generation"`
	EID                   string                            `json:"eid"`
	Action                agentlink.EUICCNotificationAction `json:"action,omitempty"` // "" (list) | "archive" | "replay" | "remove"
	Expected              *agentlink.EUICCNotificationEntry `json:"expected,omitempty"`
	PayloadB64            string                            `json:"payload_b64,omitempty"`
	ConfirmReplay         bool                              `json:"confirm_replay,omitempty"`
	ConfirmSequenceNumber int64                             `json:"confirm_sequence_number,omitempty"`
	ExpectedPayloadSHA256 string                            `json:"expected_payload_sha256,omitempty"`
	ForceRetryUncertain   bool                              `json:"force_retry_uncertain,omitempty"`
	Proxy                 *localESIMProxySpec               `json:"proxy,omitempty"`
}

type localESIMDownloadRequest struct {
	OperationID         string                        `json:"operation_id"`
	ReaderName          string                        `json:"reader_name"`
	SessionGeneration   string                        `json:"session_generation"`
	OwnershipGeneration uint64                        `json:"ownership_generation"`
	EID                 string                        `json:"eid"`
	Action              agentlink.EUICCDownloadAction `json:"action"` // "start" | "status" | "cancel"
	ActivationCode      string                        `json:"activation_code,omitempty"`
	ConfirmationCode    string                        `json:"confirmation_code,omitempty"`
	IMEI                string                        `json:"imei,omitempty"`
	Proxy               *localESIMProxySpec           `json:"proxy,omitempty"`
	ProxyProfile        json.RawMessage               `json:"proxy_profile,omitempty"`
}

func hasRawProxyProfile(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && string(trimmed) != "null"
}

func decodeStrictJSONBody(w http.ResponseWriter, body io.Reader, limit int64, dst any) bool {
	if body == nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || int64(len(raw)) > limit || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

func (handler *localManagementHandler) getCoordinator() *localReaderCoordinator {
	if handler.ops.coordinator != nil {
		return handler.ops.coordinator
	}
	return lookupLocalReaderCoordinator(handler.settings.configPath)
}

func (handler *localManagementHandler) requireLiveHardwareAuthority(caller localManagementCaller, hasCaller bool, w http.ResponseWriter) bool {
	if !hasCaller || (!caller.IsElevatedAdmin && !caller.HardwareControl) {
		managementPreDispatchError(w, http.StatusForbidden, "hardware_control_forbidden")
		return false
	}
	if handler.authorizeCaller(caller, hasCaller) != nil {
		managementPreDispatchError(w, http.StatusForbidden, "management_authorization_changed")
		return false
	}
	return true
}

func newServiceSubOpID(prefix string) string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

func (handler *localManagementHandler) serveExtendedLocalEndpoint(ctx context.Context, w http.ResponseWriter, r *http.Request, caller localManagementCaller, hasCaller bool) bool {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/local/bootstrap":
		if hasCaller && !caller.ConnectionAuthority && !caller.HardwareControl && !caller.IsElevatedAdmin {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return true
		}
		if handler.authorizeCaller(caller, hasCaller) != nil {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return true
		}
		caps := localPipeCapabilities{ConnectionAuthority: true}
		if hasCaller {
			caps = localPipeCapabilities{
				ConnectionAuthority: caller.ConnectionAuthority || caller.IsElevatedAdmin,
				HardwareControl:     caller.HardwareControl || caller.IsElevatedAdmin,
			}
		}
		resp := localBootstrapResponse{
			Version:          localManagementVersion,
			BuildVersion:     buildidentity.Read().DisplayVersion(),
			Session:          handler.session,
			PipeCapabilities: caps,
		}
		if caps.ConnectionAuthority {
			resp.AgentID = handler.settings.Agent.ID
		}
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/readers/mode":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req readerModeSwitchRequest
		if !decodeStrictJSONBody(w, r.Body, 8192, &req) {
			managementError(w, http.StatusBadRequest, "invalid_reader_mode_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		resp, statusCode, errCode := coord.SetReaderMode(ctx, req)
		if errCode != "" {
			managementError(w, statusCode, errCode)
			return true
		}
		if handler.ops.topology != nil {
			if topo, err := handler.ops.topology(ctx); err == nil {
				resp.Readers = handler.enrichReaders(buildLocalReaders(topo))
			}
		}
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/sim/identity":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localSIMIdentityRequest
		if !decodeStrictJSONBody(w, r.Body, 4096, &req) || strings.TrimSpace(req.ReaderName) == "" {
			managementError(w, http.StatusBadRequest, "invalid_sim_identity_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		authz, releaseOp, statusCode, errCode := coord.BeginShortSIMOp(caller, hasCaller, handler.session, localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			OwnershipGeneration: req.OwnershipGeneration,
		})
		if errCode != "" {
			managementError(w, statusCode, errCode)
			return true
		}
		defer releaseOp()
		ident, readErr := authz.Manager.ReadLocalSIMIdentity(ctx, authz.Session.ReaderName, authz.Session.SessionGeneration)
		if readErr != nil {
			if ident.PINRequired {
				_ = json.NewEncoder(w).Encode(ident)
				return true
			}
			code := ident.ErrorCode
			if code == "" {
				code = "sim_identity_read_failed"
			}
			managementError(w, http.StatusConflict, code)
			return true
		}
		_ = json.NewEncoder(w).Encode(ident)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/sim/aka":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localSIMAKARequest
		if !decodeStrictJSONBody(w, r.Body, 8192, &req) {
			managementError(w, http.StatusBadRequest, "invalid_sim_aka_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		authz, releaseOp, statusCode, errCode := coord.BeginShortSIMOp(caller, hasCaller, handler.session, localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			RequireSessionGen:   true,
			OwnershipGeneration: req.OwnershipGeneration,
			RequireOwnershipGen: true,
			CardID:              req.CardID,
			RequireCardID:       true,
		})
		if errCode != "" {
			managementError(w, statusCode, errCode)
			return true
		}
		defer releaseOp()
		randBytes, randErr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.RANDB64))
		autnBytes, autnErr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.AUTNB64))
		if randErr != nil || autnErr != nil || len(randBytes) != 16 || len(autnBytes) != 16 {
			managementError(w, http.StatusBadRequest, "invalid_aka_challenge_bytes")
			return true
		}
		app := agentlink.AKAApplicationUSIM
		if strings.EqualFold(strings.TrimSpace(req.Application), "isim") {
			app = agentlink.AKAApplicationISIM
		}
		akaResp := authz.Manager.AuthenticateAKA(ctx, agentlink.AKARequest{
			OperationID:       strings.TrimSpace(req.OperationID),
			SessionGeneration: authz.Session.SessionGeneration,
			CardID:            authz.Session.CardID,
			DeviceKind:        agentlink.AKADeviceReader,
			Application:       app,
			RAND:              randBytes,
			AUTN:              autnBytes,
		})
		out := localSIMAKAResponse{
			OK:  akaResp.Failure == nil,
			SW1: akaResp.SW1,
			SW2: akaResp.SW2,
		}
		if len(akaResp.Body) > 0 {
			out.BodyB64 = base64.StdEncoding.EncodeToString(akaResp.Body)
		}
		if akaResp.Failure != nil {
			out.Code = akaResp.Failure.Code
			out.Kind = akaResp.Failure.Kind
		}
		_ = json.NewEncoder(w).Encode(out)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/sim/pin":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localSIMPINVerifyRequest
		if !decodeStrictJSONBody(w, r.Body, 4096, &req) {
			managementError(w, http.StatusBadRequest, "invalid_sim_pin_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		authz, releaseOp, statusCode, errCode := coord.BeginShortSIMOp(caller, hasCaller, handler.session, localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			RequireSessionGen:   true,
			OwnershipGeneration: req.OwnershipGeneration,
			RequireOwnershipGen: true,
			CardID:              req.CardID,
			RequireCardID:       true,
		})
		if errCode != "" {
			managementError(w, statusCode, errCode)
			return true
		}
		defer releaseOp()
		action := agentlink.SIMPINStatus
		if strings.EqualFold(strings.TrimSpace(req.Action), "verify") {
			action = agentlink.SIMPINVerify
		}
		pinResp := authz.Manager.ExecuteSIMPIN(ctx, agentlink.SIMPINRequest{
			OperationID:          strings.TrimSpace(req.OperationID),
			ReaderName:           authz.Session.ReaderName,
			CardID:               authz.Session.CardID,
			SIMSessionGeneration: authz.Session.SessionGeneration,
			Action:               action,
			PIN:                  req.PIN,
		})
		_ = json.NewEncoder(w).Encode(pinResp)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/call-leases":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localCallLeaseRequest
		if !decodeStrictJSONBody(w, r.Body, 4096, &req) || strings.TrimSpace(req.ReaderName) == "" {
			managementError(w, http.StatusBadRequest, "invalid_call_lease_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		readerName := strings.TrimSpace(req.ReaderName)
		switch strings.ToLower(strings.TrimSpace(req.Action)) {
		case "get":
			lease, ok, err := coord.leases.Get(readerName)
			if err != nil {
				managementError(w, http.StatusServiceUnavailable, "local_call_lease_state_unavailable")
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": ok, "lease": lease})
		case "acquire":
			ownGen, _ := strconv.ParseUint(strings.TrimSpace(req.OwnershipGeneration), 10, 64)
			lease, statusCode, errCode := coord.AcquireLocalCallLease(caller, hasCaller, handler.session, localAuthzRequirements{
				ReaderName:          readerName,
				SessionGeneration:   req.SessionGeneration,
				RequireSessionGen:   true,
				OwnershipGeneration: ownGen,
				RequireOwnershipGen: true,
				CardID:              req.ICCID,
				RequireCardID:       true,
			}, req.OperationID, req.ICCID)
			if errCode != "" {
				managementError(w, statusCode, errCode)
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": true, "active": true, "lease": lease})
		case "mark_uncertain":
			lease, err := coord.leases.MarkUncertainOwned(readerName, strings.TrimSpace(req.OperationID), caller, handler.session)
			if err != nil {
				if errors.Is(err, errLocalCallLeaseOwnerMismatch) {
					managementError(w, http.StatusForbidden, "local_call_lease_owner_mismatch")
					return true
				}
				if errors.Is(err, errLocalCallLeaseNotFound) {
					managementError(w, http.StatusNotFound, "local_call_lease_not_found")
					return true
				}
				managementError(w, http.StatusServiceUnavailable, "local_call_lease_state_unavailable")
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": true, "lease": lease})
		case "confirm_ended":
			if err := coord.leases.ConfirmTerminatedOwned(readerName, strings.TrimSpace(req.OperationID), caller, handler.session); err != nil {
				if errors.Is(err, errLocalCallLeaseOwnerMismatch) {
					managementError(w, http.StatusForbidden, "local_call_lease_owner_mismatch")
					return true
				}
				if errors.Is(err, errLocalCallLeaseConflict) {
					managementError(w, http.StatusConflict, "local_call_lease_operation_mismatch")
					return true
				}
				managementError(w, http.StatusServiceUnavailable, "local_call_lease_state_unavailable")
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": false})
		case "release", "reconcile_clear":
			reconcile := strings.EqualFold(strings.TrimSpace(req.Action), "reconcile_clear")
			if err := coord.leases.ReleaseOwned(readerName, strings.TrimSpace(req.OperationID), reconcile, caller, handler.session); err != nil {
				if errors.Is(err, errLocalCallLeaseOwnerMismatch) {
					managementError(w, http.StatusForbidden, "local_call_lease_owner_mismatch")
					return true
				}
				if errors.Is(err, errLocalCallLeaseConflict) {
					managementError(w, http.StatusConflict, "local_call_lease_uncertain")
					return true
				}
				managementError(w, http.StatusServiceUnavailable, "local_call_lease_state_unavailable")
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": false})
		default:
			managementError(w, http.StatusBadRequest, "invalid_call_lease_action")
		}
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/esim/inventory":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localESIMInventoryRequest
		if !decodeStrictJSONBody(w, r.Body, 4096, &req) || strings.TrimSpace(req.ReaderName) == "" {
			managementError(w, http.StatusBadRequest, "invalid_esim_inventory_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		authz, releaseOp, statusCode, errCode := coord.BeginShortSIMOp(caller, hasCaller, handler.session, localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			OwnershipGeneration: req.OwnershipGeneration,
			EID:                 req.EID,
		})
		if errCode != "" {
			managementError(w, statusCode, errCode)
			return true
		}
		defer releaseOp()
		resp := localESIMInventoryResponse{
			OK:                  true,
			ReaderName:          authz.Session.ReaderName,
			SessionGeneration:   authz.Session.SessionGeneration,
			OwnershipGeneration: authz.Record.OwnershipGeneration,
			CardID:              authz.Session.CardID,
			EUICC:               authz.Session.EUICC,
			SecureElements:      authz.Session.SecureElements,
		}
		eid := strings.TrimSpace(req.EID)
		if eid == "" {
			if authz.Session.EUICC != nil {
				eid = authz.Session.EUICC.EID
			} else if len(authz.Session.SecureElements) > 0 {
				eid = authz.Session.SecureElements[0].EUICC.EID
			}
		}
		if resp.EUICC == nil && eid != "" {
			for i := range resp.SecureElements {
				if resp.SecureElements[i].EUICC.EID == eid {
					copied := resp.SecureElements[i].EUICC
					resp.EUICC = &copied
					break
				}
			}
		}
		if req.Refresh && eid != "" {
			refreshResp := authz.Manager.ExecuteEUICCProfile(ctx, agentlink.EUICCProfileRequest{
				OperationID:       newServiceSubOpID("local-refresh"),
				SessionGeneration: authz.Session.SessionGeneration,
				EID:               eid,
				Action:            agentlink.EUICCProfileRefresh,
			})
			if refreshResp.Failure != nil {
				resp.OK = false
				resp.Code = refreshResp.Failure.Code
			} else if refreshResp.Inventory != nil {
				resp.EUICC = refreshResp.Inventory
				for i := range resp.SecureElements {
					if resp.SecureElements[i].EUICC.EID == eid {
						resp.SecureElements[i].EUICC = *refreshResp.Inventory
						break
					}
				}
			}
		}
		if eid != "" && coord.esimDeletions != nil {
			if dels, archs, err := coord.esimDeletions.ListByEID(eid); err == nil {
				resp.Deletions = dels
				resp.ArchivedNotifs = archs
			}
			if intents, err := coord.esimDeletions.ListReplayIntentsByEID(eid); err == nil {
				resp.ReplayIntents = intents
			}
		}
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case r.Method == http.MethodGet && r.URL.Path == "/v1/local/esim/deletions":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil || coord.esimDeletions == nil {
			managementError(w, http.StatusServiceUnavailable, "esim_deletion_store_unavailable")
			return true
		}
		dels, archs, err := coord.esimDeletions.ListByEID("")
		if err != nil {
			managementError(w, http.StatusServiceUnavailable, "esim_deletion_store_corrupt")
			return true
		}
		intents, intentErr := coord.esimDeletions.ListReplayIntentsByEID("")
		if intentErr != nil {
			managementError(w, http.StatusServiceUnavailable, "esim_deletion_store_corrupt")
			return true
		}
		_ = json.NewEncoder(w).Encode(localESIMDeletionsResponse{
			OK:            true,
			Deletions:     dels,
			Archives:      archs,
			ReplayIntents: intents,
		})
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/esim/delete":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localESIMDeleteRequest
		if !decodeStrictJSONBody(w, r.Body, 8192, &req) {
			managementError(w, http.StatusBadRequest, "invalid_esim_delete_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil || coord.esimDeletions == nil {
			managementError(w, http.StatusServiceUnavailable, "esim_deletion_store_unavailable")
			return true
		}
		handler.handleLocalESIMDelete(ctx, w, coord, caller, hasCaller, req)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/esim/profile":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localESIMProfileMutateRequest
		if !decodeStrictJSONBody(w, r.Body, 8192, &req) {
			managementError(w, http.StatusBadRequest, "invalid_esim_profile_request")
			return true
		}
		// BLOCKER 2: Physical deletion MUST use the service-owned ESIM_FINAL
		// endpoint (/v1/local/esim/delete) so pre-inventory, confirmations,
		// durable intent, and signed notification archiving cannot be bypassed.
		if req.Action == agentlink.EUICCProfileDelete {
			managementError(w, http.StatusBadRequest, "profile_delete_requires_retention_workflow")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		opKey := "profile:" + firstNonEmptyString(strings.TrimSpace(req.OperationID), newServiceSubOpID("prof"))
		authz, releaseMaint, statusCode, errCode := coord.BeginLocalMaintenance(caller, hasCaller, handler.session, localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			RequireSessionGen:   true,
			OwnershipGeneration: req.OwnershipGeneration,
			RequireOwnershipGen: true,
			EID:                 req.EID,
			RequireEID:          true,
		}, opKey, req.Action != agentlink.EUICCProfileRefresh)
		if errCode != "" {
			managementError(w, statusCode, errCode)
			return true
		}
		defer releaseMaint()
		resp := authz.Manager.ExecuteEUICCProfile(ctx, agentlink.EUICCProfileRequest{
			OperationID:       strings.TrimSpace(req.OperationID),
			SessionGeneration: authz.Session.SessionGeneration,
			EID:               strings.TrimSpace(req.EID),
			ICCID:             strings.TrimSpace(req.ICCID),
			Action:            req.Action,
			ExpectedState:     req.ExpectedState,
			Nickname:          req.Nickname,
			ExpectedNickname:  req.ExpectedNickname,
		})
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/esim/notifications":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localESIMNotificationRequest
		if !decodeStrictJSONBody(w, r.Body, 131072, &req) {
			managementPreDispatchError(w, http.StatusBadRequest, "invalid_esim_notification_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementPreDispatchError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		authzReq := localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			RequireSessionGen:   true,
			OwnershipGeneration: req.OwnershipGeneration,
			RequireOwnershipGen: true,
			EID:                 req.EID,
			RequireEID:          true,
		}
		var authz localAuthorizedSession
		var releaseOp func()
		var statusCode int
		var errCode string
		if req.Action == "" || req.Action == agentlink.EUICCNotificationArchive {
			authz, releaseOp, statusCode, errCode = coord.BeginShortSIMOp(caller, hasCaller, handler.session, authzReq)
		} else {
			opKey := "notif:" + firstNonEmptyString(strings.TrimSpace(req.OperationID), newServiceSubOpID("notif"))
			authz, releaseOp, statusCode, errCode = coord.BeginLocalMaintenance(caller, hasCaller, handler.session, authzReq, opKey, false)
		}
		if errCode != "" {
			managementPreDispatchError(w, statusCode, errCode)
			return true
		}
		defer releaseOp()
		// Enforce ESIM_FINAL: deletion notifications are NEVER removed from card.
		if req.Action == agentlink.EUICCNotificationRemove && req.Expected != nil && strings.EqualFold(req.Expected.Event, "delete") {
			managementPreDispatchError(w, http.StatusConflict, "deletion_notification_must_be_retained")
			return true
		}

		var payload []byte
		var reservedReplayAttempt int
		if req.Action == agentlink.EUICCNotificationReplay {
			if strings.TrimSpace(req.OperationID) == "" || req.Expected == nil || !req.ConfirmReplay || req.ConfirmSequenceNumber != req.Expected.SequenceNumber {
				managementPreDispatchError(w, http.StatusBadRequest, "notification_replay_confirmation_required")
				return true
			}
			if coord.esimDeletions == nil {
				managementPreDispatchError(w, http.StatusServiceUnavailable, "esim_deletion_store_unavailable")
				return true
			}
			arch, found, archErr := coord.esimDeletions.GetArchive(strings.TrimSpace(req.EID), req.Expected.SequenceNumber)
			if archErr != nil {
				managementPreDispatchError(w, http.StatusServiceUnavailable, "esim_deletion_store_corrupt")
				return true
			}
			if !found {
				managementPreDispatchError(w, http.StatusNotFound, "archived_notification_not_found")
				return true
			}
			if !strings.EqualFold(strings.TrimSpace(req.Expected.Event), strings.TrimSpace(arch.Entry.Event)) ||
				strings.TrimSpace(req.Expected.Address) != strings.TrimSpace(arch.Entry.Address) ||
				strings.TrimSpace(req.Expected.ICCID) != strings.TrimSpace(arch.Entry.ICCID) {
				managementPreDispatchError(w, http.StatusConflict, "archived_notification_mismatch")
				return true
			}
			if strings.TrimSpace(req.ExpectedPayloadSHA256) == "" || !strings.EqualFold(strings.TrimSpace(req.ExpectedPayloadSHA256), arch.SHA256) {
				managementPreDispatchError(w, http.StatusConflict, "archived_notification_hash_mismatch")
				return true
			}
			decoded, decErr := base64.StdEncoding.DecodeString(arch.PayloadB64)
			if decErr != nil || len(decoded) == 0 {
				managementPreDispatchError(w, http.StatusInternalServerError, "archived_notification_corrupt")
				return true
			}
			// H9: Durably persist replay intent inside the hardware owner BEFORE
			// SM-DP+ network dispatch so crashes or duplicate operation IDs never
			// silently resend an already-acknowledged or uncertain replay.
			priorIntent, created, beginErr := coord.esimDeletions.BeginReplay(
				strings.TrimSpace(req.EID),
				req.Expected.SequenceNumber,
				strings.TrimSpace(req.OperationID),
				arch.SHA256,
				arch.Entry.Address,
				req.ForceRetryUncertain,
			)
			if beginErr != nil {
				if errors.Is(beginErr, errLocalESIMReplayUncertain) {
					managementPreDispatchError(w, http.StatusConflict, "replay_outcome_uncertain")
					return true
				}
				if errors.Is(beginErr, errLocalESIMReplayConflict) {
					managementPreDispatchError(w, http.StatusConflict, "replay_operation_identity_conflict")
					return true
				}
				managementPreDispatchError(w, http.StatusInternalServerError, "esim_replay_intent_persist_failed")
				return true
			}
			reservedReplayAttempt = priorIntent.Attempt
			if !created {
				if priorIntent.Acknowledged || priorIntent.State == "acknowledged" {
					_ = json.NewEncoder(w).Encode(agentlink.EUICCNotificationResponse{
						OperationID:       strings.TrimSpace(req.OperationID),
						SessionGeneration: authz.Session.SessionGeneration,
						EID:               strings.TrimSpace(req.EID),
						Acknowledged:      true,
					})
					return true
				}
				if priorIntent.State == "dispatched_uncertain" || priorIntent.State == "unknown" {
					managementPreDispatchError(w, http.StatusConflict, "replay_outcome_uncertain")
					return true
				}
				// H9: Never re-dispatch to network for an existing recorded operation
				// that did NOT reserve a new attempt (e.g. already recorded "failed");
				// return the recorded outcome so every network action has an exact receipt!
				code := strings.TrimSpace(priorIntent.Detail)
				if code == "" {
					code = "replay_already_failed"
				}
				managementPreDispatchError(w, http.StatusConflict, code)
				return true
			}
			payload = decoded
		} else if strings.TrimSpace(req.PayloadB64) != "" {
			decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.PayloadB64))
			if decErr != nil {
				managementPreDispatchError(w, http.StatusBadRequest, "invalid_notification_payload")
				return true
			}
			payload = decoded
		}

		resp := authz.Manager.ExecuteEUICCNotificationWithProxy(ctx, agentlink.EUICCNotificationRequest{
			OperationID:       strings.TrimSpace(req.OperationID),
			SessionGeneration: authz.Session.SessionGeneration,
			EID:               strings.TrimSpace(req.EID),
			Action:            req.Action,
			Expected:          req.Expected,
			Payload:           payload,
		}, req.Proxy.toAgentSIMProxy())

		if req.Action == agentlink.EUICCNotificationArchive && resp.Failure == nil && len(resp.Payload) > 0 && req.Expected != nil && coord.esimDeletions != nil {
			if _, saveErr := coord.esimDeletions.SaveArchive(strings.TrimSpace(req.EID), *req.Expected, resp.Payload, "", ""); saveErr != nil {
				managementError(w, http.StatusInternalServerError, "esim_archive_persist_failed")
				return true
			}
		}
		if req.Action == agentlink.EUICCNotificationReplay && req.Expected != nil && coord.esimDeletions != nil {
			outcome := "failed"
			detail := ""
			acked := resp.Failure == nil && resp.Acknowledged
			if acked {
				outcome = "acknowledged"
			} else if resp.Failure != nil {
				detail = resp.Failure.Code
				if strings.Contains(resp.Failure.Code, "unknown") {
					outcome = "unknown"
				}
			}
			if _, recErr := coord.esimDeletions.CompleteReplayAttempt(
				strings.TrimSpace(req.EID),
				req.Expected.SequenceNumber,
				strings.TrimSpace(req.OperationID),
				reservedReplayAttempt,
				outcome,
				detail,
				acked,
			); recErr != nil {
				managementError(w, http.StatusInternalServerError, "esim_replay_receipt_persist_failed")
				return true
			}
		}
		_ = json.NewEncoder(w).Encode(resp)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/esim/download":
		if !handler.requireLiveHardwareAuthority(caller, hasCaller, w) {
			return true
		}
		var req localESIMDownloadRequest
		if !decodeStrictJSONBody(w, r.Body, 16384, &req) {
			managementError(w, http.StatusBadRequest, "invalid_esim_download_request")
			return true
		}
		coord := handler.getCoordinator()
		if coord == nil {
			managementError(w, http.StatusServiceUnavailable, "reader_mode_unavailable")
			return true
		}
		if req.Action == agentlink.EUICCDownloadStatus || req.Action == agentlink.EUICCDownloadCancel {
			mgr, sessionGen, statusCode, errCode := coord.AuthorizeLocalDownloadStatus(
				caller, hasCaller, handler.session,
				req.ReaderName, req.OwnershipGeneration, req.EID, req.OperationID,
			)
			if errCode != "" {
				managementError(w, statusCode, errCode)
				return true
			}
			effGen := firstNonEmptyString(sessionGen, strings.TrimSpace(req.SessionGeneration))
			var resp agentlink.EUICCDownloadResponse
			if req.Action == agentlink.EUICCDownloadCancel {
				resp = mgr.CancelEUICCDownloadByOperation(strings.TrimSpace(req.OperationID), strings.TrimSpace(req.EID), effGen)
			} else {
				resp = mgr.QueryEUICCDownloadStatus(strings.TrimSpace(req.OperationID), strings.TrimSpace(req.EID), effGen)
			}
			_ = json.NewEncoder(w).Encode(resp)
			return true
		}
		dlOpID := strings.TrimSpace(req.OperationID)
		opKey := "dl:" + firstNonEmptyString(dlOpID, newServiceSubOpID("dl"))
		if req.Action == agentlink.EUICCDownloadStart {
			authz, releaseMaint, statusCode, errCode := coord.BeginLocalMaintenance(caller, hasCaller, handler.session, localAuthzRequirements{
				ReaderName:          req.ReaderName,
				SessionGeneration:   req.SessionGeneration,
				RequireSessionGen:   true,
				OwnershipGeneration: req.OwnershipGeneration,
				RequireOwnershipGen: true,
				EID:                 req.EID,
				RequireEID:          true,
			}, opKey, false)
			if errCode != "" {
				managementError(w, statusCode, errCode)
				return true
			}
			proxySpec := req.Proxy.toAgentSIMProxy()
			var closeOwnerBridge func()
			if hasRawProxyProfile(req.ProxyProfile) {
				var bridgeErr error
				proxySpec, closeOwnerBridge, bridgeErr = coord.startDownloadProxyBridge(context.Background(), req.ProxyProfile)
				if bridgeErr != nil {
					releaseMaint()
					managementError(w, http.StatusBadGateway, "esim_proxy_bridge_failed")
					return true
				}
			}
			resp := authz.Manager.ExecuteEUICCDownloadWithProxy(ctx, agentlink.EUICCDownloadRequest{
				OperationID:       dlOpID,
				SessionGeneration: authz.Session.SessionGeneration,
				EID:               strings.TrimSpace(req.EID),
				Action:            req.Action,
				ActivationCode:    req.ActivationCode,
				ConfirmationCode:  req.ConfirmationCode,
				IMEI:              req.IMEI,
			}, proxySpec)
			if resp.Failure == nil && resp.Job != nil &&
				resp.Job.State != agentlink.EUICCDownloadCompleted &&
				resp.Job.State != agentlink.EUICCDownloadFailed &&
				resp.Job.State != agentlink.EUICCDownloadCanceled {
				coord.RetainAsyncDownloadMaintenance(authz.Session.ReaderName, authz.Record.OwnershipGeneration, strings.TrimSpace(req.EID), dlOpID, authz.MaintToken)
				if closeOwnerBridge != nil {
					coord.AttachDownloadBridge(dlOpID, closeOwnerBridge)
					coord.WatchDownloadBridge(authz.Manager, dlOpID, strings.TrimSpace(req.EID))
				}
			} else {
				if closeOwnerBridge != nil {
					closeOwnerBridge()
				}
				releaseMaint()
			}
			_ = json.NewEncoder(w).Encode(resp)
			return true
		}
		authz, statusCode, errCode := coord.AuthorizeLocalCardOperation(caller, hasCaller, handler.session, localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			RequireSessionGen:   true,
			OwnershipGeneration: req.OwnershipGeneration,
			RequireOwnershipGen: true,
			EID:                 req.EID,
			RequireEID:          true,
		})
		if errCode != "" {
			managementError(w, statusCode, errCode)
			return true
		}
		resp := authz.Manager.ExecuteEUICCDownloadWithProxy(ctx, agentlink.EUICCDownloadRequest{
			OperationID:       dlOpID,
			SessionGeneration: authz.Session.SessionGeneration,
			EID:               strings.TrimSpace(req.EID),
			Action:            req.Action,
			ActivationCode:    req.ActivationCode,
			ConfirmationCode:  req.ConfirmationCode,
			IMEI:              req.IMEI,
		}, req.Proxy.toAgentSIMProxy())
		_ = json.NewEncoder(w).Encode(resp)
		return true
	}
	return false
}

// handleLocalESIMDelete owns the complete ESIM_FINAL physical deletion workflow
// inside the service boundary so a GUI crash or error can never bypass pre-list,
// confirmation, durable intent, or post-delete signed notification archiving.
func (handler *localManagementHandler) handleLocalESIMDelete(
	ctx context.Context,
	w http.ResponseWriter,
	coord *localReaderCoordinator,
	caller localManagementCaller,
	hasCaller bool,
	req localESIMDeleteRequest,
) {
	resp, statusCode, errCode := executeLocalESIMDelete(ctx, coord, caller, hasCaller, handler.session, req)
	if errCode != "" && !resp.NeedsRecover && resp.Operation.OperationID == "" {
		managementError(w, statusCode, errCode)
		return
	}
	if statusCode != 0 && statusCode != http.StatusOK {
		w.WriteHeader(statusCode)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func executeLocalESIMDelete(
	ctx context.Context,
	coord *localReaderCoordinator,
	caller localManagementCaller,
	hasCaller bool,
	serviceSession string,
	req localESIMDeleteRequest,
) (localESIMDeleteResponse, int, string) {
	iccid := strings.TrimSpace(req.ICCID)
	eid := strings.TrimSpace(req.EID)
	opID := strings.TrimSpace(req.OperationID)
	last4 := iccid
	if len(last4) > 4 {
		last4 = last4[len(last4)-4:]
	}
	if req.RecoverOnly {
		if opID == "" || eid == "" {
			return localESIMDeleteResponse{}, http.StatusBadRequest, "deletion_recovery_identity_required"
		}
	} else if opID == "" || eid == "" || iccid == "" ||
		strings.TrimSpace(req.ConfirmICCID) != iccid ||
		strings.TrimSpace(req.ConfirmLast4) != last4 ||
		!req.ConfirmPermanentDelete || !req.ConfirmDeliveryMayBePending {
		return localESIMDeleteResponse{}, http.StatusBadRequest, "permanent_deletion_confirmation_required"
	}

	authz, releaseMaint, statusCode, errCode := coord.BeginLocalMaintenance(caller, hasCaller, serviceSession, localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		RequireSessionGen:   true,
		OwnershipGeneration: req.OwnershipGeneration,
		RequireOwnershipGen: true,
		EID:                 eid,
		RequireEID:          true,
	}, "delete:"+opID, true)
	if errCode != "" {
		return localESIMDeleteResponse{}, statusCode, errCode
	}
	defer releaseMaint()

	// Idempotent replay / recovery check by (EID, OperationID) (H8).
	if prior, found, err := coord.esimDeletions.GetDeletion(eid, opID); err != nil {
		return localESIMDeleteResponse{}, http.StatusServiceUnavailable, "esim_deletion_store_corrupt"
	} else if found {
		if iccid != "" && prior.ICCID != iccid {
			return localESIMDeleteResponse{}, http.StatusConflict, "deletion_identity_changed"
		}
		if isLocalESIMDeletionUnresolved(prior) {
			return reconcilePendingLocalESIMDelete(ctx, coord, authz, prior)
		}
		_, archs, listErr := coord.esimDeletions.ListByEID(eid)
		if listErr != nil {
			return localESIMDeleteResponse{}, http.StatusServiceUnavailable, "esim_deletion_store_corrupt"
		}
		return localESIMDeleteResponse{
			OK:           prior.Delivery != "deletion_unconfirmed" && prior.Delivery != "pending_notification",
			Operation:    prior,
			Archives:     archs,
			NeedsRecover: false,
			Code:         prior.Code,
		}, http.StatusOK, ""
	} else if req.RecoverOnly {
		return localESIMDeleteResponse{}, http.StatusNotFound, "deletion_record_not_found"
	}

	// Step 1: Refresh live eUICC inventory and require exact present disabled profile.
	invResp := authz.Manager.ExecuteEUICCProfile(ctx, agentlink.EUICCProfileRequest{
		OperationID:       newServiceSubOpID("esim-del-inv"),
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               eid,
		Action:            agentlink.EUICCProfileRefresh,
	})
	if invResp.Failure != nil || invResp.Inventory == nil || invResp.Inventory.EID != eid || !invResp.Inventory.ProfilesAvailable || !invResp.Inventory.ProfileDeletion {
		return localESIMDeleteResponse{}, http.StatusConflict, "deletion_readback_unavailable"
	}
	var targetProfile agentlink.EUICCProfileFact
	matched := false
	beforeProfiles := make([]string, 0, len(invResp.Inventory.Profiles))
	for _, p := range invResp.Inventory.Profiles {
		if strings.TrimSpace(p.ICCID) != "" {
			beforeProfiles = append(beforeProfiles, strings.TrimSpace(p.ICCID))
		}
		if p.ICCID == iccid && p.State == agentlink.EUICCProfileDisabled {
			targetProfile = p
			matched = true
		}
	}
	if !matched {
		return localESIMDeleteResponse{}, http.StatusConflict, "delete_requires_present_disabled_profile"
	}

	// Step 2: Mandatory pre-delete notification inventory (fail closed on error!)
	// and archive any pre-existing delete notifications for this ICCID.
	beforeResp := authz.Manager.ExecuteEUICCNotification(ctx, agentlink.EUICCNotificationRequest{
		OperationID:       newServiceSubOpID("esim-pre-list"),
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               eid,
		Action:            "",
	})
	if beforeResp.Failure != nil {
		return localESIMDeleteResponse{}, http.StatusConflict, "notification_inventory_unavailable"
	}
	var beforeSeqs []int64
	for _, entry := range beforeResp.Entries {
		if entry.Event == "delete" && (entry.ICCID == iccid || entry.ICCID == "") {
			beforeSeqs = append(beforeSeqs, entry.SequenceNumber)
			if entry.ICCID == iccid {
				expected := entry
				archResp := authz.Manager.ExecuteEUICCNotification(ctx, agentlink.EUICCNotificationRequest{
					OperationID:       newServiceSubOpID("esim-pre-arch"),
					SessionGeneration: authz.Session.SessionGeneration,
					EID:               eid,
					Action:            agentlink.EUICCNotificationArchive,
					Expected:          &expected,
				})
				if archResp.Failure != nil || len(archResp.Payload) == 0 {
					return localESIMDeleteResponse{}, http.StatusConflict, "deletion_notification_archive_failed"
				}
				if _, saveErr := coord.esimDeletions.SaveArchive(eid, expected, archResp.Payload, targetProfile.Nickname, targetProfile.ServiceProviderName); saveErr != nil {
					return localESIMDeleteResponse{}, http.StatusInternalServerError, "deletion_notification_archive_persist_failed"
				}
			}
		}
	}

	// Step 3: Durably persist deletion intent BEFORE sending ES10c delete!
	rec, created, beginErr := coord.esimDeletions.BeginDeletion(localESIMDeletionRecord{
		OperationID:         opID,
		ReaderName:          authz.Session.ReaderName,
		SessionGeneration:   authz.Session.SessionGeneration,
		OwnershipGeneration: authz.Record.OwnershipGeneration,
		EID:                 eid,
		ICCID:               iccid,
		ProfileName:         targetProfile.ProfileName,
		ProfileNickname:     targetProfile.Nickname,
		ServiceProviderName: targetProfile.ServiceProviderName,
		BeforeSequences:     beforeSeqs,
		BeforeProfileICCIDs: beforeProfiles,
	})
	if beginErr != nil {
		if errors.Is(beginErr, errLocalESIMDeletionUnresolved) {
			return localESIMDeleteResponse{}, http.StatusConflict, "esim_deletion_unresolved"
		}
		return localESIMDeleteResponse{}, http.StatusConflict, "deletion_intent_persist_failed"
	}
	if !created {
		if isLocalESIMDeletionUnresolved(rec) {
			return reconcilePendingLocalESIMDelete(ctx, coord, authz, rec)
		}
		_, archs, listErr := coord.esimDeletions.ListByEID(eid)
		if listErr != nil {
			return localESIMDeleteResponse{}, http.StatusServiceUnavailable, "esim_deletion_store_corrupt"
		}
		return localESIMDeleteResponse{
			OK:           rec.Delivery != "deletion_unconfirmed" && rec.Delivery != "pending_notification",
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: false,
			Code:         rec.Code,
		}, http.StatusOK, ""
	}

	// Step 4: Execute physical ES10c delete.
	delResp := authz.Manager.ExecuteEUICCProfile(ctx, agentlink.EUICCProfileRequest{
		OperationID:       opID,
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               eid,
		ICCID:             iccid,
		Action:            agentlink.EUICCProfileDelete,
		ExpectedState:     agentlink.EUICCProfileDisabled,
	})
	delState, delCode := "unknown", "deletion_outcome_unknown"
	if delResp.Failure == nil && delResp.Outcome == agentlink.EUICCProfileRefreshPending && delResp.Changed {
		delState, delCode = "deleted", "card_delete_applied"
	} else if delResp.Failure != nil {
		delCode = delResp.Failure.Code
	} else if delResp.Code != "" {
		delCode = delResp.Code
	}
	rec, err := coord.esimDeletions.UpdateDeletion(eid, opID, delState, delCode, nil)
	if err != nil {
		return localESIMDeleteResponse{}, http.StatusInternalServerError, "deletion_record_unconfirmed"
	}
	if delState != "deleted" {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         delCode,
		}, http.StatusConflict, delCode
	}

	// Step 5: Wait briefly for post-delete card session reconnect (ES10c delete triggers refresh),
	// list post-delete notifications, and archive ONLY newly generated delete notifications
	// (recording exact signed payload + SHA-256). NEVER calls EUICCNotificationRemove!
	postGen := ""
	deadline := time.Now().Add(8 * time.Second)
waitLoop:
	for time.Now().Before(deadline) {
		if sess, ok := authz.Manager.FindSessionByReader(authz.Session.ReaderName); ok && sess.Exclusive && sess.SessionGeneration != "" {
			if slices.Contains(authz.Manager.EIDsForReader(authz.Session.ReaderName), eid) {
				postGen = sess.SessionGeneration
				if postGen != authz.Session.SessionGeneration {
					break
				}
			}
		}
		select {
		case <-ctx.Done():
			break waitLoop
		case <-time.After(100 * time.Millisecond):
		}
	}
	if ctx.Err() != nil {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_notification_interrupted",
		}, http.StatusAccepted, "post_delete_notification_interrupted"
	}
	if postGen == "" {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_session_unavailable",
		}, http.StatusAccepted, "post_delete_session_unavailable"
	}

	afterResp := authz.Manager.ExecuteEUICCNotification(ctx, agentlink.EUICCNotificationRequest{
		OperationID:       newServiceSubOpID("esim-post-list"),
		SessionGeneration: postGen,
		EID:               eid,
		Action:            "",
	})
	if afterResp.Failure != nil {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_notification_list_failed",
		}, http.StatusAccepted, "post_delete_notification_list_failed"
	}

	var exactSeqs, iccidLessSeqs, otherICCIDSeqs []int64
	for _, entry := range afterResp.Entries {
		if entry.Event != "delete" || slices.Contains(beforeSeqs, entry.SequenceNumber) {
			continue
		}
		expected := entry
		archResp := authz.Manager.ExecuteEUICCNotification(ctx, agentlink.EUICCNotificationRequest{
			OperationID:       newServiceSubOpID("esim-post-arch"),
			SessionGeneration: postGen,
			EID:               eid,
			Action:            agentlink.EUICCNotificationArchive,
			Expected:          &expected,
		})
		if archResp.Failure != nil || len(archResp.Payload) == 0 {
			_, archs, _ := coord.esimDeletions.ListByEID(eid)
			return localESIMDeleteResponse{
				OK:           false,
				Operation:    rec,
				Archives:     archs,
				NeedsRecover: true,
				Code:         "post_delete_notification_archive_failed",
			}, http.StatusAccepted, "post_delete_notification_archive_failed"
		}
		nick, spn := "", ""
		if entry.ICCID == iccid {
			nick, spn = targetProfile.Nickname, targetProfile.ServiceProviderName
		}
		if _, saveErr := coord.esimDeletions.SaveArchive(eid, expected, archResp.Payload, nick, spn); saveErr != nil {
			_, archs, _ := coord.esimDeletions.ListByEID(eid)
			return localESIMDeleteResponse{
				OK:           false,
				Operation:    rec,
				Archives:     archs,
				NeedsRecover: true,
				Code:         "post_delete_notification_persist_failed",
			}, http.StatusInternalServerError, "post_delete_notification_persist_failed"
		}
		if entry.ICCID == iccid {
			exactSeqs = append(exactSeqs, entry.SequenceNumber)
		} else if entry.ICCID == "" {
			iccidLessSeqs = append(iccidLessSeqs, entry.SequenceNumber)
		} else {
			otherICCIDSeqs = append(otherICCIDSeqs, entry.SequenceNumber)
		}
	}

	var capturedSeqs []int64
	if len(exactSeqs) > 0 {
		capturedSeqs = exactSeqs
	} else if len(iccidLessSeqs) == 1 && len(otherICCIDSeqs) == 0 {
		capturedSeqs = iccidLessSeqs
	} else if len(iccidLessSeqs) > 0 {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_notification_ambiguous",
		}, http.StatusAccepted, "post_delete_notification_ambiguous"
	}

	if len(capturedSeqs) == 0 {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_notification_missing",
		}, http.StatusAccepted, "post_delete_notification_missing"
	}

	rec, err = coord.esimDeletions.UpdateDeletion(eid, opID, "deleted", "card_delete_and_archived", capturedSeqs)
	if err != nil {
		return localESIMDeleteResponse{}, http.StatusInternalServerError, "deletion_record_update_failed"
	}
	_, archs, _ := coord.esimDeletions.ListByEID(eid)
	return localESIMDeleteResponse{
		OK:        true,
		Operation: rec,
		Archives:  archs,
	}, http.StatusOK, ""
}

// reconcilePendingLocalESIMDelete idempotently recovers an interrupted or
// unconfirmed deletion record without ever reissuing ES10c DELETE: it
// refreshes live eUICC inventory to observe whether the profile is still
// present, compares BeforeSequences against live notifications, archives any
// matching newly generated delete notifications, and updates the durable record (H8).
func reconcilePendingLocalESIMDelete(
	ctx context.Context,
	coord *localReaderCoordinator,
	authz localAuthorizedSession,
	prior localESIMDeletionRecord,
) (localESIMDeleteResponse, int, string) {
	eid := prior.EID
	iccid := prior.ICCID
	opID := prior.OperationID
	rec := prior

	invResp := authz.Manager.ExecuteEUICCProfile(ctx, agentlink.EUICCProfileRequest{
		OperationID:       newServiceSubOpID("esim-rec-inv"),
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               eid,
		Action:            agentlink.EUICCProfileRefresh,
	})
	if invResp.Failure != nil || invResp.Inventory == nil || invResp.Inventory.EID != eid || !invResp.Inventory.ProfilesAvailable {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "deletion_recovery_inventory_unavailable",
		}, http.StatusConflict, "deletion_recovery_inventory_unavailable"
	}

	presentICCIDs := make(map[string]struct{}, len(invResp.Inventory.Profiles))
	stillPresent := false
	for _, p := range invResp.Inventory.Profiles {
		pICCID := strings.TrimSpace(p.ICCID)
		if pICCID != "" {
			presentICCIDs[pICCID] = struct{}{}
		}
		if p.ICCID == iccid {
			stillPresent = true
		}
	}
	otherDisappearedProfiles := 0
	for _, prevICCID := range rec.BeforeProfileICCIDs {
		prevICCID = strings.TrimSpace(prevICCID)
		if prevICCID == "" || prevICCID == iccid {
			continue
		}
		if _, exists := presentICCIDs[prevICCID]; !exists {
			otherDisappearedProfiles++
		}
	}
	if rec.State == "pending" || rec.State == "unknown" {
		if stillPresent {
			updated, updErr := coord.esimDeletions.UpdateDeletion(eid, opID, "not_deleted_observed", "profile_still_present_on_recovery", nil)
			if updErr != nil {
				return localESIMDeleteResponse{}, http.StatusInternalServerError, "deletion_record_update_failed"
			}
			_, archs, _ := coord.esimDeletions.ListByEID(eid)
			return localESIMDeleteResponse{
				OK:           false,
				Operation:    updated,
				Archives:     archs,
				NeedsRecover: false,
				Code:         updated.Code,
			}, http.StatusConflict, updated.Code
		}
		updated, updErr := coord.esimDeletions.UpdateDeletion(eid, opID, "deleted_observed", "profile_absent_on_recovery", nil)
		if updErr != nil {
			return localESIMDeleteResponse{}, http.StatusInternalServerError, "deletion_record_update_failed"
		}
		rec = updated
	}

	afterResp := authz.Manager.ExecuteEUICCNotification(ctx, agentlink.EUICCNotificationRequest{
		OperationID:       newServiceSubOpID("esim-rec-list"),
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               eid,
		Action:            "",
	})
	if afterResp.Failure != nil {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_notification_list_failed",
		}, http.StatusAccepted, "post_delete_notification_list_failed"
	}

	// H8: Archive every newly generated delete notification so no card evidence
	// is ever dropped, then require UNAMBIGUOUS attribution to this deletion
	// operation before marking rec resolved.
	var exactSeqs, iccidLessSeqs, otherICCIDSeqs []int64
	claimedByOther := map[int64]bool{}
	if existingDels, _, listErr := coord.esimDeletions.ListByEID(eid); listErr == nil {
		for _, other := range existingDels {
			if other.OperationID == opID {
				continue
			}
			for _, seq := range other.Notifications {
				claimedByOther[seq] = true
			}
		}
	}
	for _, entry := range afterResp.Entries {
		if entry.Event != "delete" || slices.Contains(rec.BeforeSequences, entry.SequenceNumber) {
			continue
		}
		if existingArch, found, getErr := coord.esimDeletions.GetArchive(eid, entry.SequenceNumber); getErr != nil {
			return localESIMDeleteResponse{}, http.StatusServiceUnavailable, "esim_deletion_store_corrupt"
		} else if !found || existingArch.SHA256 == "" || existingArch.PayloadB64 == "" {
			expected := entry
			archResp := authz.Manager.ExecuteEUICCNotification(ctx, agentlink.EUICCNotificationRequest{
				OperationID:       newServiceSubOpID("esim-rec-arch"),
				SessionGeneration: authz.Session.SessionGeneration,
				EID:               eid,
				Action:            agentlink.EUICCNotificationArchive,
				Expected:          &expected,
			})
			if archResp.Failure != nil || len(archResp.Payload) == 0 {
				_, archs, _ := coord.esimDeletions.ListByEID(eid)
				return localESIMDeleteResponse{
					OK:           false,
					Operation:    rec,
					Archives:     archs,
					NeedsRecover: true,
					Code:         "post_delete_notification_archive_failed",
				}, http.StatusAccepted, "post_delete_notification_archive_failed"
			}
			nick, spn := "", ""
			if entry.ICCID == iccid {
				nick, spn = rec.ProfileNickname, rec.ServiceProviderName
			}
			if _, saveErr := coord.esimDeletions.SaveArchive(eid, expected, archResp.Payload, nick, spn); saveErr != nil {
				_, archs, _ := coord.esimDeletions.ListByEID(eid)
				return localESIMDeleteResponse{
					OK:           false,
					Operation:    rec,
					Archives:     archs,
					NeedsRecover: true,
					Code:         "post_delete_notification_persist_failed",
				}, http.StatusInternalServerError, "post_delete_notification_persist_failed"
			}
		}
		if claimedByOther[entry.SequenceNumber] {
			continue
		}
		if entry.ICCID == iccid {
			exactSeqs = append(exactSeqs, entry.SequenceNumber)
		} else if entry.ICCID == "" {
			iccidLessSeqs = append(iccidLessSeqs, entry.SequenceNumber)
		} else {
			otherICCIDSeqs = append(otherICCIDSeqs, entry.SequenceNumber)
		}
	}

	var capturedSeqs []int64
	if len(exactSeqs) > 0 {
		capturedSeqs = exactSeqs
	} else if len(iccidLessSeqs) == 1 && len(otherICCIDSeqs) == 0 && len(rec.BeforeProfileICCIDs) > 0 && otherDisappearedProfiles == 0 {
		capturedSeqs = iccidLessSeqs
	} else if len(iccidLessSeqs) > 0 {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_notification_ambiguous",
		}, http.StatusAccepted, "post_delete_notification_ambiguous"
	}

	if len(capturedSeqs) == 0 {
		_, archs, _ := coord.esimDeletions.ListByEID(eid)
		return localESIMDeleteResponse{
			OK:           false,
			Operation:    rec,
			Archives:     archs,
			NeedsRecover: true,
			Code:         "post_delete_notification_missing",
		}, http.StatusAccepted, "post_delete_notification_missing"
	}

	updated, err := coord.esimDeletions.UpdateDeletion(eid, opID, rec.State, "card_delete_recovered_and_archived", capturedSeqs)
	if err != nil {
		return localESIMDeleteResponse{}, http.StatusInternalServerError, "deletion_record_update_failed"
	}
	_, archs, listErr := coord.esimDeletions.ListByEID(eid)
	if listErr != nil {
		return localESIMDeleteResponse{}, http.StatusServiceUnavailable, "esim_deletion_store_corrupt"
	}
	return localESIMDeleteResponse{
		OK:           true,
		Operation:    updated,
		Archives:     archs,
		NeedsRecover: false,
		Code:         updated.Code,
	}, http.StatusOK, ""
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
