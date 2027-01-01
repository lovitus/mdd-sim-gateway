package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/redactedlog"
)

const localManagementVersion = 1

// This is a whitelist, not a redacted copy of config. Secrets never travel back.
type managedConnection struct {
	AgentID              string `json:"agent_id"`
	Server               string `json:"server"`
	TLSMode              string `json:"tls_mode"`
	Fingerprint          string `json:"fingerprint"`
	CredentialConfigured bool   `json:"credential_configured"`
}

func publicConnection(settings config) managedConnection {
	mode := settings.Agent.TLSMode
	if settings.Agent.TLSFingerprint != "" {
		mode = "pin"
	} else if mode == "" {
		mode = "system"
	}
	return managedConnection{settings.Agent.ID, settings.Agent.ServerURL, mode, settings.Agent.TLSFingerprint, settings.Agent.ServerToken != ""}
}

func (view managedConnection) guiConfig() config {
	var settings config
	settings.Agent.ID, settings.Agent.ServerURL = view.AgentID, view.Server
	settings.Agent.TLSMode, settings.Agent.TLSFingerprint = view.TLSMode, view.Fingerprint
	settings.OperationTimeoutSeconds = 45
	return settings
}

type localManagementState struct {
	Version             int                         `json:"version"`
	BuildVersion        string                      `json:"build_version,omitempty"`
	Session             string                      `json:"session"`
	Revision            string                      `json:"revision"`
	Running             managedConnection           `json:"running"`
	Saved               managedConnection           `json:"saved"`
	Loaded              bool                        `json:"loaded"`
	Runtime             *agentcontrol.Snapshot      `json:"runtime,omitempty"`
	Topology            *agentlink.TopologySnapshot `json:"topology,omitempty"`
	RuntimeUnavailable  bool                        `json:"runtime_unavailable,omitempty"`
	TopologyUnavailable bool                        `json:"topology_unavailable,omitempty"`
	RawModes            *managedRawModes            `json:"raw_modes,omitempty"`
	RawModesUnavailable bool                        `json:"raw_modes_unavailable,omitempty"`
}

// Persisted choices and retained captures are not current hardware sessions.
// Export only the fields used by the read-only view, not platform capture handles.
type managedRawModes struct {
	Desired        []rawcapture.Pair          `json:"desired"`
	ModeSelections []rawcapture.ModeSelection `json:"mode_selections"`
	Captures       []managedCapture           `json:"captures"`
}

type managedCapture struct {
	Pair  rawcapture.Pair  `json:"pair"`
	Stage rawcapture.Stage `json:"stage"`
}

type localManagementEdit struct {
	Version  int              `json:"version"`
	Session  string           `json:"session"`
	Revision string           `json:"revision"`
	Change   connectionChange `json:"change"`
}

type localPipeCapabilities struct {
	ConnectionAuthority bool `json:"connection_authority"`
	HardwareControl     bool `json:"hardware_control"`
}

type localManagementCaller struct {
	UserSID             string
	GrantRevision       string
	ServiceSession      string
	IsElevatedAdmin     bool
	ConnectionAuthority bool
	HardwareControl     bool
}

type localCallerContextKey struct{}

func withLocalManagementCaller(ctx context.Context, caller localManagementCaller) context.Context {
	return context.WithValue(ctx, localCallerContextKey{}, caller)
}

func localManagementCallerFromContext(ctx context.Context) (localManagementCaller, bool) {
	caller, ok := ctx.Value(localCallerContextKey{}).(localManagementCaller)
	return caller, ok
}

type localDataGuardStatus struct {
	WFPEnforced      bool   `json:"wfp_enforced"`
	QuarantineActive bool   `json:"quarantine_active"`
	InterfaceLUID    string `json:"interface_luid,omitempty"`
	BorrowActive     bool   `json:"borrow_active"`
	LastError        string `json:"last_error,omitempty"`
}

type localReaderStatus struct {
	ReaderName           string `json:"reader_name"`
	USBPortPath          string `json:"usb_port_path,omitempty"`
	USBVendorProduct     string `json:"usb_vendor_product,omitempty"`
	USBSerial            string `json:"usb_serial,omitempty"`
	USBSerialVerified    bool   `json:"usb_serial_verified,omitempty"`
	ATRPresent           bool   `json:"atr_present"`
	CardPresent          bool   `json:"card_present"`
	CardID               string `json:"card_id,omitempty"`
	EID                  string `json:"eid,omitempty"`
	SharingState         string `json:"sharing_state"`
	SharingMode          string `json:"sharing_mode,omitempty"`
	OwnershipGeneration  uint64 `json:"ownership_generation,omitempty"`
	SessionGeneration    string `json:"session_generation,omitempty"`
	RemoteOwnershipState string `json:"remote_ownership_state,omitempty"`
	CallLeaseState       string `json:"call_lease_state,omitempty"`
	CallLeaseOperationID string `json:"call_lease_operation_id,omitempty"`
}

type localModemStatus struct {
	EquipmentID     string               `json:"equipment_id"`
	AttachmentID    string               `json:"attachment_id"`
	Mode            string               `json:"mode"`
	RawSourceActive bool                 `json:"raw_source_active"`
	DataGuard       localDataGuardStatus `json:"data_guard"`
	Condition       string               `json:"condition,omitempty"`
	Detail          string               `json:"detail,omitempty"`
	CardID          string               `json:"card_id,omitempty"`
	SIMState        string               `json:"sim_state,omitempty"`
	PINState        string               `json:"pin_state,omitempty"`
	Registration    string               `json:"registration,omitempty"`
	OperatorID      string               `json:"operator_id,omitempty"`
	OperatorName    string               `json:"operator_name,omitempty"`
	SignalPercent   *uint32              `json:"signal_percent,omitempty"`
	SoftwareRadio   string               `json:"software_radio,omitempty"`
	HardwareRadio   string               `json:"hardware_radio,omitempty"`
	DataState       string               `json:"data_state,omitempty"`
	APN             string               `json:"apn,omitempty"`
	VoiceReady      bool                 `json:"voice_ready,omitempty"`
	SMSReady        bool                 `json:"sms_ready,omitempty"`
	SMSCapable      bool                 `json:"sms_capable,omitempty"`
}

type localStatusResponse struct {
	Version           int                   `json:"version"`
	BuildVersion      string                `json:"build_version,omitempty"`
	AgentState        string                `json:"agent_state"`
	ConnectionState   string                `json:"connection_state"`
	ProcessGeneration uint64                `json:"process_generation"`
	Readers           []localReaderStatus   `json:"readers"`
	Modems            []localModemStatus    `json:"modems"`
	DataGuard         localDataGuardStatus  `json:"data_guard"`
	PipeCapabilities  localPipeCapabilities `json:"pipe_capabilities"`
}

type localDiagnosticsResponse struct {
	Version      int      `json:"version"`
	BuildVersion string   `json:"build_version"`
	Platform     string   `json:"platform"`
	Logs         []string `json:"logs,omitempty"`
}

type localManagementOps struct {
	status          func(context.Context) (agentcontrol.Snapshot, error)
	topology        func(context.Context) (agentlink.TopologySnapshot, error)
	rawModes        func(context.Context) (rawcapture.Snapshot, error)
	setRawMode      func(context.Context, rawcapture.Pair, bool) (rawcapture.Snapshot, error)
	rescanReaders   func(context.Context) error
	dataGuardStatus func(context.Context) (localDataGuardStatus, error)
	reconcileGuard  func(context.Context) (localDataGuardStatus, error)
	resolveLUID     func(string) string
	coordinator     *localReaderCoordinator
	hostedHub       *hostedRendezvousHub
}

type localManagementHandler struct {
	settings           config
	session            string
	authorize          func() error
	authorizeWith      func(localManagementCaller, bool) error
	slots              chan struct{}
	hostedReceiveSlots chan struct{}
	ops                localManagementOps
	enableLocalOps     bool
}

func (handler *localManagementHandler) authorizeCaller(caller localManagementCaller, hasCaller bool) error {
	if handler.authorizeWith != nil {
		return handler.authorizeWith(caller, hasCaller)
	}
	if handler.authorize != nil {
		return handler.authorize()
	}
	return nil
}

func (handler *localManagementHandler) enrichReaders(readers []localReaderStatus) []localReaderStatus {
	if coord := handler.getCoordinator(); coord != nil {
		return coord.EnrichLocalReaders(readers)
	}
	return readers
}

func (handler *localManagementHandler) acquireSlot(path string) (func(), bool) {
	pool := handler.slots
	if isHostedReceivePath(path) {
		// Hosted long-poll receive uses its own dedicated slot pool so it never
		// starves SIM/AKA/call-lease/status management RPCs on handler.slots.
		if handler.hostedReceiveSlots != nil {
			pool = handler.hostedReceiveSlots
		} else {
			return func() {}, true
		}
	}
	if pool == nil {
		return func() {}, true
	}
	select {
	case pool <- struct{}{}:
		return func() { <-pool }, true
	default:
		return nil, false
	}
}

func (handler *localManagementHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	releaseSlot, acquired := handler.acquireSlot(r.URL.Path)
	if !acquired {
		// Rejected before routing: no endpoint (and no hardware or network
		// action) ran, so callers must never record an unknown outcome (H9).
		managementPreDispatchError(w, http.StatusTooManyRequests, "management_busy")
		return
	}
	defer releaseSlot()
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	if r.URL.RawQuery != "" {
		managementError(w, http.StatusNotFound, "management_operation_unsupported")
		return
	}
	if r.URL.Path != "/v1/connection" {
		if !localManagementEndpointsEnabled && !handler.enableLocalOps {
			managementError(w, http.StatusNotFound, "management_operation_unsupported")
			return
		}
		handler.serveLocalEndpoint(ctx, w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		managementError(w, http.StatusNotFound, "management_operation_unsupported")
		return
	}
	caller, hasCaller := localManagementCallerFromContext(r.Context())
	if hasCaller && !caller.ConnectionAuthority && !caller.IsElevatedAdmin {
		managementError(w, http.StatusForbidden, "management_authorization_changed")
		return
	}
	if handler.authorizeCaller(caller, hasCaller) != nil {
		managementError(w, http.StatusForbidden, "management_authorization_changed")
		return
	}
	edit, err := readConnectionEdit(handler.settings.configPath)
	if err != nil {
		managementError(w, http.StatusConflict, "management_configuration_unavailable")
		return
	}
	if r.Method == http.MethodPut {
		var request localManagementEdit
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF ||
			request.Version != localManagementVersion || request.Session != handler.session || request.Revision != edit.digest {
			managementError(w, http.StatusConflict, "management_edit_stale_or_invalid")
			return
		}
		credentialRejected := false
		err = edit.saveGuarded(ctx, request.Change, func(next config) error {
			if err := handler.authorizeCaller(caller, hasCaller); err != nil {
				return &connectionEditFailure{"management_authorization_changed", err}
			}
			if err := checkRetainedConnectionCredential(edit.settings, next, request.Change.Token); err != nil {
				credentialRejected = true
				return err
			}
			return ctx.Err()
		})
		request.Change.Token = ""
		if err != nil {
			code := "management_verification_or_save_failed"
			var failure *connectionEditFailure
			if errors.As(err, &failure) {
				code = failure.code
			}
			if credentialRejected {
				code = "management_new_target_token_required"
			}
			managementError(w, http.StatusConflict, code)
			return
		}
		edit, err = readConnectionEdit(handler.settings.configPath)
		if err != nil {
			managementError(w, http.StatusConflict, "management_saved_readback_unknown")
			return
		}
	}
	state := localManagementState{
		Version: localManagementVersion, BuildVersion: buildidentity.Read().DisplayVersion(),
		Session: handler.session, Revision: edit.digest,
		Running: publicConnection(handler.settings), Saved: publicConnection(edit.settings),
		Loaded: publicConnection(handler.settings) == publicConnection(edit.settings) && handler.settings.Agent.ServerToken == edit.settings.Agent.ServerToken,
	}
	var output bytes.Buffer
	if runClientContext(ctx, "status", handler.settings, &output) == nil {
		var snapshot agentcontrol.Snapshot
		if json.Unmarshal(output.Bytes(), &snapshot) == nil {
			snapshot.Detail, snapshot.RuntimeConfig = "", nil
			state.Runtime = &snapshot
		}
	}
	state.RuntimeUnavailable = state.Runtime == nil
	output.Reset()
	if runClientContext(ctx, "topology", handler.settings, &output) == nil {
		var topology agentlink.TopologySnapshot
		if json.Unmarshal(output.Bytes(), &topology) == nil && topology.Validate() == nil {
			// Preserve typed states, not free-form transport/driver diagnostics.
			topology.ReaderDetail, topology.ModemDetail = "", ""
			for i := range topology.Readers {
				topology.Readers[i].IdentityDetail = ""
			}
			for i := range topology.Modems {
				topology.Modems[i].Detail = ""
				topology.Modems[i].AT.Detail = ""
				topology.Modems[i].Network.DataGuardDetail = ""
			}
			state.Topology = &topology
		}
	}
	state.TopologyUnavailable = state.Topology == nil
	output.Reset()
	if runRawModeClientContext(ctx, "raw-modes", nil, handler.settings, &output) == nil {
		var modes rawcapture.Snapshot
		if json.Unmarshal(output.Bytes(), &modes) == nil {
			state.RawModes = &managedRawModes{Desired: modes.Desired, ModeSelections: modes.ModeSelections}
			for _, capture := range modes.Captures {
				state.RawModes.Captures = append(state.RawModes.Captures, managedCapture{Pair: capture.Pair, Stage: capture.Stage})
			}
		}
	}
	state.RawModesUnavailable = state.RawModes == nil
	if handler.authorizeCaller(caller, hasCaller) != nil {
		managementError(w, http.StatusForbidden, "management_authorization_changed")
		return
	}
	_ = json.NewEncoder(w).Encode(state)
}

func (handler *localManagementHandler) serveLocalEndpoint(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	caller, hasCaller := localManagementCallerFromContext(r.Context())
	if handler.authorizeCaller(caller, hasCaller) != nil {
		managementPreDispatchError(w, http.StatusForbidden, "management_authorization_changed")
		return
	}
	if handler.serveHostedRendezvousEndpoint(ctx, w, r, caller, hasCaller) {
		return
	}
	if handler.serveExtendedLocalEndpoint(ctx, w, r, caller, hasCaller) {
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/local/status":
		if hasCaller && !caller.ConnectionAuthority && !caller.HardwareControl && !caller.IsElevatedAdmin {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		caps := localPipeCapabilities{ConnectionAuthority: true}
		if hasCaller {
			caps = localPipeCapabilities{
				ConnectionAuthority: caller.ConnectionAuthority || caller.IsElevatedAdmin,
				HardwareControl:     caller.HardwareControl || caller.IsElevatedAdmin,
			}
		}
		status := handler.buildLocalStatus(ctx, caps)
		if !caps.ConnectionAuthority {
			status.ConnectionState = ""
		}
		if handler.authorizeCaller(caller, hasCaller) != nil {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		_ = json.NewEncoder(w).Encode(status)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/local/diagnostics":
		if hasCaller && !caller.ConnectionAuthority && !caller.IsElevatedAdmin {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		diag := handler.buildLocalDiagnostics()
		if handler.authorizeCaller(caller, hasCaller) != nil {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		_ = json.NewEncoder(w).Encode(diag)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/data-guard/reconcile":
		if hasCaller && !caller.ConnectionAuthority && !caller.HardwareControl && !caller.IsElevatedAdmin {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		guard, err := handler.callReconcileGuard(ctx)
		if handler.authorizeCaller(caller, hasCaller) != nil {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "data_guard_reconcile_failed", "data_guard": guard,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(guard)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/local/readers/rescan":
		if hasCaller && !caller.ConnectionAuthority && !caller.HardwareControl && !caller.IsElevatedAdmin {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		if err := handler.callRescanReaders(ctx); err != nil {
			statusCode := http.StatusInternalServerError
			code := "reader_rescan_failed"
			if errors.Is(err, agentcontrol.ErrRescanUnavailable) {
				statusCode = http.StatusServiceUnavailable
				code = "reader_rescan_unavailable"
			}
			managementError(w, statusCode, code)
			return
		}
		readers := []localReaderStatus{}
		if topology, err := handler.callTopology(ctx); err == nil && topology.Validate() == nil {
			readers = handler.enrichReaders(buildLocalReaders(topology))
		}
		if handler.authorizeCaller(caller, hasCaller) != nil {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "readers": readers})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/local/raw-modes/") && strings.HasSuffix(r.URL.Path, "/release"):
		equipmentID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/local/raw-modes/"), "/release")
		equipmentID = strings.TrimSpace(equipmentID)
		if equipmentID == "" || strings.Contains(equipmentID, "/") {
			managementError(w, http.StatusBadRequest, "invalid_raw_mode")
			return
		}
		// Strictly forbid -confirm-connection-authority-only callers. Allowed ONLY
		// for elevated Administrators or operators granted -confirm-hardware-control.
		if !hasCaller || (!caller.IsElevatedAdmin && !caller.HardwareControl) {
			managementError(w, http.StatusForbidden, "hardware_control_forbidden")
			return
		}
		var input struct {
			ICCID string `json:"iccid"`
		}
		if r.Body != nil {
			bodyBytes, readErr := io.ReadAll(io.LimitReader(r.Body, 4096+1))
			if readErr != nil || len(bodyBytes) > 4096 {
				managementError(w, http.StatusBadRequest, "invalid_raw_mode")
				return
			}
			if len(bytes.TrimSpace(bodyBytes)) > 0 {
				dec := json.NewDecoder(bytes.NewReader(bodyBytes))
				dec.DisallowUnknownFields()
				if dec.Decode(&input) != nil || dec.Decode(&struct{}{}) != io.EOF {
					managementError(w, http.StatusBadRequest, "invalid_raw_mode")
					return
				}
			}
		}
		modes, err := handler.callRawModes(ctx)
		if err != nil {
			managementError(w, http.StatusServiceUnavailable, "raw_mode_unavailable")
			return
		}
		pair, resolveErr := resolveRawReleasePair(equipmentID, strings.TrimSpace(input.ICCID), modes)
		if resolveErr != nil {
			statusCode := http.StatusNotFound
			code := "raw_mode_not_found"
			if errors.Is(resolveErr, errRawReleaseAmbiguous) {
				statusCode = http.StatusConflict
				code = "raw_mode_ambiguous"
			}
			managementError(w, statusCode, code)
			return
		}
		updated, err := handler.callSetRawMode(ctx, pair, false)
		if err != nil {
			managementError(w, http.StatusConflict, "raw_mode_conflict")
			return
		}
		if handler.authorizeCaller(caller, hasCaller) != nil {
			managementError(w, http.StatusForbidden, "management_authorization_changed")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"released":     true,
			"equipment_id": pair.EquipmentID,
			"card_id":      pair.CardID,
			"raw_modes":    redactRawModes(updated),
		})
	default:
		managementError(w, http.StatusNotFound, "management_operation_unsupported")
	}
}

var errRawReleaseAmbiguous = errors.New("multiple ICCIDs match equipment ID")

func resolveRawReleasePair(equipmentID, iccid string, modes rawcapture.Snapshot) (rawcapture.Pair, error) {
	if iccid != "" {
		return rawcapture.Pair{EquipmentID: equipmentID, CardID: iccid}, nil
	}
	matches := map[string]struct{}{}
	for _, p := range modes.Desired {
		if p.EquipmentID == equipmentID && p.CardID != "" {
			matches[p.CardID] = struct{}{}
		}
	}
	for _, c := range modes.Captures {
		if c.Pair.EquipmentID == equipmentID && c.Pair.CardID != "" {
			matches[c.Pair.CardID] = struct{}{}
		}
	}
	for _, s := range modes.ModeSelections {
		if s.Pair.EquipmentID == equipmentID && s.Pair.CardID != "" {
			matches[s.Pair.CardID] = struct{}{}
		}
	}
	if len(matches) == 0 {
		return rawcapture.Pair{}, errors.New("raw mode not found")
	}
	if len(matches) > 1 {
		return rawcapture.Pair{}, errRawReleaseAmbiguous
	}
	for cardID := range matches {
		return rawcapture.Pair{EquipmentID: equipmentID, CardID: cardID}, nil
	}
	return rawcapture.Pair{}, errors.New("raw mode not found")
}

func redactRawModes(modes rawcapture.Snapshot) managedRawModes {
	out := managedRawModes{
		Desired:        append([]rawcapture.Pair(nil), modes.Desired...),
		ModeSelections: append([]rawcapture.ModeSelection(nil), modes.ModeSelections...),
		Captures:       make([]managedCapture, 0, len(modes.Captures)),
	}
	for _, capture := range modes.Captures {
		out.Captures = append(out.Captures, managedCapture{Pair: capture.Pair, Stage: capture.Stage})
	}
	return out
}

func (handler *localManagementHandler) buildLocalStatus(ctx context.Context, caps localPipeCapabilities) localStatusResponse {
	resp := localStatusResponse{
		Version:          localManagementVersion,
		BuildVersion:     buildidentity.Read().DisplayVersion(),
		AgentState:       "unavailable",
		ConnectionState:  "unknown",
		Readers:          []localReaderStatus{},
		Modems:           []localModemStatus{},
		PipeCapabilities: caps,
	}
	if snap, err := handler.callStatus(ctx); err == nil {
		resp.AgentState = string(snap.State)
		resp.ProcessGeneration = snap.Generation
		if snap.CoreConnection != nil && snap.CoreConnection.State != "" {
			resp.ConnectionState = snap.CoreConnection.State
		}
	}
	hostGuard, guardErr := handler.callDataGuardStatus(ctx)
	if guardErr != nil && hostGuard.LastError == "" {
		hostGuard.LastError = "data_guard_unavailable"
	}
	resp.DataGuard = hostGuard

	topology, topoErr := handler.callTopology(ctx)
	if topoErr == nil && topology.Validate() == nil {
		resp.Readers = handler.enrichReaders(buildLocalReaders(topology))
	}
	modes, modesErr := handler.callRawModes(ctx)
	rawActiveByEq := map[string]bool{}
	rawDesiredByEq := map[string]bool{}
	rawAttachmentByEq := map[string]string{}
	if modesErr == nil {
		for _, p := range modes.Desired {
			rawDesiredByEq[p.EquipmentID] = true
		}
		for _, c := range modes.Captures {
			rawActiveByEq[c.Pair.EquipmentID] = true
			if c.AttachmentID != "" {
				rawAttachmentByEq[c.Pair.EquipmentID] = c.AttachmentID
			}
		}
	}
	if topoErr == nil && topology.Validate() == nil {
		for _, r := range topology.RawUSBRecoveries {
			rawActiveByEq[r.EquipmentID] = true
			if r.AttachmentID != "" {
				rawAttachmentByEq[r.EquipmentID] = r.AttachmentID
			}
		}
		for _, s := range topology.RawUSBSessions {
			rawActiveByEq[s.EquipmentID] = true
			if s.AttachmentID != "" {
				rawAttachmentByEq[s.EquipmentID] = s.AttachmentID
			}
		}
		seenEq := map[string]bool{}
		for _, m := range topology.Modems {
			seenEq[m.EquipmentID] = true
			mode := "adapted"
			if rawDesiredByEq[m.EquipmentID] || rawActiveByEq[m.EquipmentID] {
				mode = "raw"
			}
			luid := ""
			if handler.ops.resolveLUID != nil {
				luid = handler.ops.resolveLUID(m.AttachmentID)
			}
			if luid == "" {
				luid = hostGuard.InterfaceLUID
			}
			borrowActive := hostGuard.BorrowActive || m.Network.Data == "borrowing" || m.Network.Data == "active"
			if m.Policy != nil && m.Policy.DataLease != nil && m.Policy.DataLease.State == "active" {
				borrowActive = true
			}
			guardHealthy := guardErr == nil && hostGuard.LastError == ""
			modemGuard := localDataGuardStatus{
				WFPEnforced:      hostGuard.WFPEnforced || (guardHealthy && m.Network.DataGuard == "protected"),
				QuarantineActive: hostGuard.QuarantineActive || (guardHealthy && m.Network.DataGuard == "protected"),
				InterfaceLUID:    luid,
				BorrowActive:     borrowActive,
				LastError:        hostGuard.LastError,
			}
			if m.Network.DataGuard != "" && m.Network.DataGuard != "protected" {
				modemGuard.WFPEnforced = false
				modemGuard.QuarantineActive = false
				if modemGuard.LastError == "" {
					if m.Network.DataGuardDetail != "" {
						modemGuard.LastError = m.Network.DataGuardDetail
					} else {
						modemGuard.LastError = m.Network.DataGuard
					}
				}
			}
			var sigPct *uint32
			if m.Network.SignalPercent != nil {
				v := *m.Network.SignalPercent
				sigPct = &v
			}
			adaptedReady := m.Condition == "ready" && m.SIM.State == "ready" && m.AT.State == "ready"
			resp.Modems = append(resp.Modems, localModemStatus{
				EquipmentID:     m.EquipmentID,
				AttachmentID:    m.AttachmentID,
				Mode:            mode,
				RawSourceActive: rawActiveByEq[m.EquipmentID],
				DataGuard:       modemGuard,
				Condition:       string(m.Condition),
				Detail:          m.Detail,
				CardID:          m.SIM.ICCID,
				SIMState:        m.SIM.State,
				PINState:        m.SIM.PINState,
				Registration:    m.Network.Registration,
				OperatorID:      m.Network.OperatorID,
				OperatorName:    m.Network.OperatorName,
				SignalPercent:   sigPct,
				SoftwareRadio:   m.Network.SoftwareRadio,
				HardwareRadio:   m.Network.HardwareRadio,
				DataState:       m.Network.Data,
				APN:             m.Network.APN,
				VoiceReady:      adaptedReady && m.AT.CallSignalling,
				SMSReady:        adaptedReady && m.SIM.SessionGeneration != "" && m.AT.SMS,
				SMSCapable:      m.AT.SMS || m.Capabilities.SMSReceive || m.Capabilities.SMSSend,
			})
		}
		for eqID := range rawActiveByEq {
			if seenEq[eqID] {
				continue
			}
			seenEq[eqID] = true
			resp.Modems = append(resp.Modems, localModemStatus{
				EquipmentID:     eqID,
				AttachmentID:    rawAttachmentByEq[eqID],
				Mode:            "raw",
				RawSourceActive: true,
				DataGuard:       hostGuard,
			})
		}
		for eqID := range rawDesiredByEq {
			if seenEq[eqID] {
				continue
			}
			seenEq[eqID] = true
			resp.Modems = append(resp.Modems, localModemStatus{
				EquipmentID:     eqID,
				AttachmentID:    rawAttachmentByEq[eqID],
				Mode:            "raw",
				RawSourceActive: rawActiveByEq[eqID],
				DataGuard:       hostGuard,
			})
		}
	}
	sort.Slice(resp.Modems, func(i, j int) bool { return resp.Modems[i].EquipmentID < resp.Modems[j].EquipmentID })
	return resp
}

func (handler *localManagementHandler) buildLocalDiagnostics() localDiagnosticsResponse {
	rawLines := redactedlog.Default().Lines(redactedlog.DefaultCapacity)
	logs := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		logs = append(logs, redactedlog.RedactString(line))
	}
	return localDiagnosticsResponse{
		Version:      localManagementVersion,
		BuildVersion: buildidentity.Read().DisplayVersion(),
		Platform:     runtime.GOOS,
		Logs:         logs,
	}
}

func buildLocalReaders(topology agentlink.TopologySnapshot) []localReaderStatus {
	serialCounts := make(map[string]int, len(topology.Readers))
	for _, r := range topology.Readers {
		if agentlink.IsPlausibleHardwareUSBSerial(r.USBSerial) {
			key := strings.ToLower(r.USBVendorProduct) + "\x00" + r.USBSerial
			serialCounts[key]++
		}
	}
	readers := make([]localReaderStatus, 0, len(topology.Readers))
	for _, r := range topology.Readers {
		verified := false
		if agentlink.IsPlausibleHardwareUSBSerial(r.USBSerial) {
			key := strings.ToLower(r.USBVendorProduct) + "\x00" + r.USBSerial
			verified = serialCounts[key] == 1
		}
		readers = append(readers, localReaderStatus{
			ReaderName:        r.ReaderName,
			USBPortPath:       r.USBPortPath,
			USBVendorProduct:  r.USBVendorProduct,
			USBSerial:         r.USBSerial,
			USBSerialVerified: verified,
			ATRPresent:        r.ATRSHA256 != "",
			CardPresent:       r.CardPresent,
			CardID:            r.CardID,
			SharingState:      string(r.IdentityState),
		})
	}
	return readers
}

func (handler *localManagementHandler) callStatus(ctx context.Context) (agentcontrol.Snapshot, error) {
	if handler.ops.status != nil {
		return handler.ops.status(ctx)
	}
	var snapshot agentcontrol.Snapshot
	err := callLoopbackControl(ctx, handler.settings, http.MethodGet, "/v1/status", nil, &snapshot, true)
	return snapshot, err
}

func (handler *localManagementHandler) callTopology(ctx context.Context) (agentlink.TopologySnapshot, error) {
	if handler.ops.topology != nil {
		return handler.ops.topology(ctx)
	}
	var topology agentlink.TopologySnapshot
	err := callLoopbackControl(ctx, handler.settings, http.MethodGet, "/v1/topology", nil, &topology, false)
	return topology, err
}

func (handler *localManagementHandler) callRawModes(ctx context.Context) (rawcapture.Snapshot, error) {
	if handler.ops.rawModes != nil {
		return handler.ops.rawModes(ctx)
	}
	var snapshot rawcapture.Snapshot
	err := callLoopbackControl(ctx, handler.settings, http.MethodGet, "/v1/raw-modes", nil, &snapshot, false)
	return snapshot, err
}

func (handler *localManagementHandler) callSetRawMode(ctx context.Context, pair rawcapture.Pair, raw bool) (rawcapture.Snapshot, error) {
	if handler.ops.setRawMode != nil {
		return handler.ops.setRawMode(ctx, pair, raw)
	}
	mode := "adapted"
	if raw {
		mode = "raw"
	}
	payload, err := json.Marshal(map[string]string{"iccid": pair.CardID, "mode": mode})
	if err != nil {
		return rawcapture.Snapshot{}, err
	}
	var snapshot rawcapture.Snapshot
	err = callLoopbackControl(ctx, handler.settings, http.MethodPut, "/v1/raw-modes/"+url.PathEscape(pair.EquipmentID), payload, &snapshot, false)
	return snapshot, err
}

func (handler *localManagementHandler) callRescanReaders(ctx context.Context) error {
	if handler.ops.rescanReaders != nil {
		return handler.ops.rescanReaders(ctx)
	}
	var out struct {
		OK bool `json:"ok"`
	}
	err := callLoopbackControl(ctx, handler.settings, http.MethodPost, "/v1/readers/rescan", nil, &out, false)
	if err != nil {
		var apiErr *agentcontrol.APIError
		if errors.As(err, &apiErr) && apiErr.Code == "reader_rescan_unavailable" {
			return agentcontrol.ErrRescanUnavailable
		}
		return err
	}
	return nil
}

func (handler *localManagementHandler) callDataGuardStatus(ctx context.Context) (localDataGuardStatus, error) {
	if handler.ops.dataGuardStatus != nil {
		return handler.ops.dataGuardStatus(ctx)
	}
	var status localDataGuardStatus
	err := callLoopbackControl(ctx, handler.settings, http.MethodGet, "/v1/data-guard", nil, &status, false)
	return status, err
}

func (handler *localManagementHandler) callReconcileGuard(ctx context.Context) (localDataGuardStatus, error) {
	if handler.ops.reconcileGuard != nil {
		return handler.ops.reconcileGuard(ctx)
	}
	var status localDataGuardStatus
	err := callLoopbackControl(ctx, handler.settings, http.MethodPost, "/v1/data-guard/reconcile", nil, &status, false)
	return status, err
}

func callLoopbackControl(ctx context.Context, settings config, method, path string, body []byte, target any, coreConnectionHeader bool) error {
	host, port, err := net.SplitHostPort(settings.Control.Listen)
	if err != nil || port == "" {
		return errors.New("invalid Agent control listen address")
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil || !ip.IsLoopback() {
		return errors.New("Agent control client requires literal loopback")
	}
	if len(settings.Control.Token) < 32 {
		return errors.New("invalid Agent control token")
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+settings.Control.Listen+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+settings.Control.Token)
	if coreConnectionHeader {
		req.Header.Set("X-MDD-Agent-Core-Connection", "1")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	timeout := time.Duration(settings.OperationTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		if target != nil {
			return json.Unmarshal(respBody, target)
		}
		return nil
	}
	var failure struct {
		Code      string                `json:"code"`
		DataGuard *localDataGuardStatus `json:"data_guard"`
	}
	_ = json.Unmarshal(respBody, &failure)
	if failure.DataGuard != nil {
		if dg, ok := target.(*localDataGuardStatus); ok {
			*dg = *failure.DataGuard
		}
	}
	if failure.Code == "" {
		failure.Code = "control_request_failed"
	}
	return &agentcontrol.APIError{Status: resp.StatusCode, Code: failure.Code}
}

func managementError(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
}

func managementPreDispatchError(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":                  code,
		"pre_dispatch_rejected": true,
	})
}

func managementMessage(code string) error {
	message := map[string]string{
		"management_new_target_token_required":   "更换 Core 地址或证书信任时必须填写新目标的 Agent token；不会发送原凭据。",
		"management_edit_stale_or_invalid":       "服务或配置已变化，请重新打开编辑器；未重发保存。",
		"management_configuration_unavailable":   "原服务配置暂不可读取或尚有未完成配置，请由管理员检查；不会新建身份。",
		"management_authorization_changed":       "本机管理授权已撤销或变化；请联系管理员。",
		"management_busy":                        "已有管理请求，请稍后手动重试。",
		"management_saved_readback_unknown":      "配置已保存但读回未确认；请刷新，不要重复保存。",
		"management_verification_or_save_failed": "验证或保存未确认：请检查目标、证书和凭据，刷新读取当前配置；没有自动重试。",
		"management_config_locked":               "另一个配置操作正在使用原文件；本次没有写入。",
		"management_input_invalid":               "连接参数无效；请核对地址、证书模式和凭据格式。",
		"management_target_verification_failed":  "目标连通或证书验证失败；未发送凭据、未保存配置。",
		"management_credential_check_failed":     "目标已通过证书验证，但凭据检查未成功；未保存配置。",
		"management_publish_unconfirmed":         "配置文件发布未确认；请刷新读回，不要重复保存。",
	}[code]
	if message == "" {
		message = "本机管理响应未确认；请刷新读取当前状态，不要重复保存。"
	}
	return errors.New(strings.TrimSpace(message))
}
