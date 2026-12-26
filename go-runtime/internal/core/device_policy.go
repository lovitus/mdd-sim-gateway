package core

import (
	"errors"
	"net/http"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

const maximumDevicePolicyBody = 16 << 10

type devicePolicyView struct {
	SchemaVersion        int                          `json:"schema_version"`
	DeviceID             string                       `json:"device_id"`
	AgentID              string                       `json:"agent_id"`
	ProcessGeneration    string                       `json:"process_generation"`
	AttachmentID         string                       `json:"attachment_id"`
	EquipmentID          string                       `json:"equipment_id"`
	CardID               string                       `json:"card_id"`
	SIMSessionGeneration string                       `json:"sim_session_generation"`
	Policy               agentlink.ModemPolicyFact    `json:"policy"`
	Actual               agentlink.ModemNetworkFact   `json:"actual"`
	LineID               string                       `json:"line_id,omitempty"`
	MDDAPNProfiles       []agentlink.ModemProfileView `json:"mdd_apn_profiles,omitempty"`
	MDDActiveAPN         string                       `json:"mdd_active_apn,omitempty"`
}

func (s *Server) devicePolicy(response http.ResponseWriter, request *http.Request) {
	device, view, err := s.devicePolicyTarget(strings.TrimSpace(request.PathValue("deviceID")))
	if err != nil {
		writeDevicePolicyError(response, err)
		return
	}
	if device.Modem != nil {
		if status, code := s.hostOnlyStatusForCard(device.Modem.SIM.ICCID); status != 0 {
			writeJSON(response, status, map[string]string{"code": code})
			return
		}
	}
	if request.Method == http.MethodGet {
		response.Header().Set("ETag", httpx.FormatETag(view.Policy.Revision))
		writeJSON(response, http.StatusOK, view)
		return
	}
	if request.Method != http.MethodPatch || request.URL.RawQuery != "" {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	expected, err := httpx.ParseETagRevision(request.Header.Get("If-Match"))
	if err != nil {
		writeJSON(response, http.StatusPreconditionRequired, map[string]string{"code": "device_policy_revision_required"})
		return
	}
	var input struct {
		OperationID       string                          `json:"operation_id"`
		CellularEnabled   *bool                           `json:"cellular_enabled,omitempty"`
		ConnectionEnabled *bool                           `json:"connection_enabled,omitempty"`
		FlightMode        *bool                           `json:"flight_mode,omitempty"`
		RoamingEnabled    *bool                           `json:"roaming_enabled,omitempty"`
		SelectedProfile   *string                         `json:"selected_profile,omitempty"`
		ExpectedTarget    *agentlink.ModemControlIdentity `json:"expected_target"`
	}
	if httpx.DecodeStrictJSON(response, request, maximumDevicePolicyBody, &input) != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_device_policy"})
		return
	}
	if input.ExpectedTarget == nil || !input.ExpectedTarget.Matches(view.target()) {
		writeDevicePolicyError(response, agentlink.ErrGenerationMismatch)
		return
	}
	if s.modemPolicies == nil {
		writeDevicePolicyError(response, agentlink.ErrModemOffline)
		return
	}
	result, err := s.modemPolicies.ExecuteModemPolicyCommand(request.Context(), agentlink.ModemPolicyCommand{
		OperationID: input.OperationID, EquipmentID: device.Modem.EquipmentID, CardID: device.Modem.SIM.ICCID,
		Action: agentlink.ModemPolicySet, ExpectedRevision: expected,
		ExpectedTarget: input.ExpectedTarget,
		Patch: agentlink.ModemPolicyPatch{CellularEnabled: input.CellularEnabled,
			ConnectionEnabled: input.ConnectionEnabled, FlightMode: input.FlightMode, RoamingEnabled: input.RoamingEnabled,
			SelectedProfile: input.SelectedProfile},
	})
	if err != nil {
		writeDevicePolicyError(response, err)
		return
	}
	view.Policy = *result.Policy
	s.rememberPolicy(device, *result.Policy)
	response.Header().Set("ETag", httpx.FormatETag(view.Policy.Revision))
	writeJSON(response, http.StatusOK, view)
}

func (s *Server) deviceProfiles(response http.ResponseWriter, request *http.Request) {
	device, view, err := s.devicePolicyTarget(strings.TrimSpace(request.PathValue("deviceID")))
	if err != nil {
		writeDevicePolicyError(response, err)
		return
	}
	if device.Modem != nil {
		if status, code := s.hostOnlyStatusForCard(device.Modem.SIM.ICCID); status != 0 {
			writeJSON(response, status, map[string]string{"code": code})
			return
		}
	}
	if request.Method == http.MethodGet {
		if s.modemPolicies == nil {
			writeDevicePolicyError(response, agentlink.ErrModemOffline)
			return
		}
		result, err := s.modemPolicies.ExecuteModemPolicyCommand(request.Context(), agentlink.ModemPolicyCommand{
			OperationID: "profiles-read", EquipmentID: device.Modem.EquipmentID, CardID: device.Modem.SIM.ICCID,
			Action: agentlink.ModemPolicyProfiles})
		if err != nil {
			writeDevicePolicyError(response, err)
			return
		}
		view.Policy = *result.Policy
		s.rememberPolicy(device, *result.Policy)
		response.Header().Set("ETag", httpx.FormatETag(view.Policy.Revision))
		writeJSON(response, http.StatusOK, map[string]any{"schema_version": 1, "device": view, "profiles": result.Profiles, "mdd_profiles": view.MDDAPNProfiles, "mdd_active_profile": view.MDDActiveAPN})
		return
	}
	if request.Method != http.MethodPut || request.URL.RawQuery != "" {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	if view.Policy.ProfileMode == "system_managed" {
		writeJSON(response, http.StatusUnprocessableEntity, map[string]string{
			"code": "modem_profile_system_managed",
		})
		return
	}
	expected, err := httpx.ParseETagRevision(request.Header.Get("If-Match"))
	if err != nil {
		writeJSON(response, http.StatusPreconditionRequired, map[string]string{"code": "device_policy_revision_required"})
		return
	}
	var input struct {
		OperationID    string                          `json:"operation_id"`
		Name           string                          `json:"name"`
		APN            string                          `json:"apn"`
		Auth           string                          `json:"auth"`
		Username       string                          `json:"username,omitempty"`
		Password       string                          `json:"password,omitempty"`
		PasswordSet    bool                            `json:"password_set"`
		ExpectedTarget *agentlink.ModemControlIdentity `json:"expected_target"`
	}
	if httpx.DecodeStrictJSON(response, request, maximumDevicePolicyBody, &input) != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_modem_profile"})
		return
	}
	if input.ExpectedTarget == nil || !input.ExpectedTarget.Matches(view.target()) {
		writeDevicePolicyError(response, agentlink.ErrGenerationMismatch)
		return
	}
	if s.modemPolicies == nil {
		writeDevicePolicyError(response, agentlink.ErrModemOffline)
		return
	}
	result, err := s.modemPolicies.ExecuteModemPolicyCommand(request.Context(), agentlink.ModemPolicyCommand{
		OperationID: input.OperationID, EquipmentID: device.Modem.EquipmentID, CardID: device.Modem.SIM.ICCID,
		Action: agentlink.ModemPolicyProfileSave, ExpectedRevision: expected,
		ExpectedTarget: input.ExpectedTarget,
		Profile: agentlink.ModemProfileInput{Name: input.Name, APN: input.APN, Auth: input.Auth,
			Username: input.Username, Password: input.Password, PasswordSet: input.PasswordSet},
	})
	if err != nil {
		writeDevicePolicyError(response, err)
		return
	}
	view.Policy = *result.Policy
	s.rememberPolicy(device, *result.Policy)
	response.Header().Set("ETag", httpx.FormatETag(view.Policy.Revision))
	writeJSON(response, http.StatusOK, map[string]any{"schema_version": 1, "device": view, "profiles": result.Profiles, "mdd_profiles": view.MDDAPNProfiles, "mdd_active_profile": view.MDDActiveAPN})
}

func (s *Server) devicePolicyTarget(deviceID string) (DeviceProjection, devicePolicyView, error) {
	if s.agents == nil || deviceID == "" {
		return DeviceProjection{}, devicePolicyView{}, agentlink.ErrModemOffline
	}
	snapshot, err := s.currentDevices()
	if err != nil {
		return DeviceProjection{}, devicePolicyView{}, err
	}
	for _, device := range snapshot.Devices {
		if device.ID != deviceID {
			continue
		}
		if device.ObservedOnly || device.Kind != "modem" || device.Mode != "adapted" || device.Modem == nil || device.Modem.Policy == nil ||
			device.Modem.SIM.State != "ready" || device.Modem.SIM.SessionGeneration == "" {
			return DeviceProjection{}, devicePolicyView{}, agentlink.ErrModemOffline
		}
		lineID := ""
		for _, endpoint := range device.Endpoints {
			if endpoint.OperationCandidate && endpoint.Line != nil && endpoint.Association == "exact" {
				if lineID != "" && lineID != endpoint.Line.ID {
					return DeviceProjection{}, devicePolicyView{}, agentlink.ErrModemAmbiguous
				}
				lineID = endpoint.Line.ID
			}
		}
		view := devicePolicyView{SchemaVersion: 1, DeviceID: device.ID, AgentID: device.AgentID,
			ProcessGeneration: device.ProcessGeneration, AttachmentID: device.Modem.AttachmentID,
			EquipmentID: device.Modem.EquipmentID, CardID: device.Modem.SIM.ICCID,
			SIMSessionGeneration: device.Modem.SIM.SessionGeneration, Policy: *device.Modem.Policy,
			Actual: device.Modem.Network, LineID: lineID}
		if lineID != "" && s.catalog != nil {
			if line, lineErr := s.catalog.Get(lineID); lineErr == nil {
				view.MDDActiveAPN = line.Network.ActiveAPN
				view.MDDAPNProfiles = make([]agentlink.ModemProfileView, 0, len(line.Network.APNProfiles))
				for _, profile := range line.Network.APNProfiles {
					view.MDDAPNProfiles = append(view.MDDAPNProfiles, agentlink.ModemProfileView{Name: profile.Name, APN: profile.APN, Auth: profile.Auth, Username: profile.Username, PasswordConfigured: profile.PasswordSet, System: false, Source: "mdd"})
				}
			}
		}
		return device, view, nil
	}
	return DeviceProjection{}, devicePolicyView{}, agentlink.ErrModemOffline
}

func (view devicePolicyView) target() agentlink.ModemTarget {
	return agentlink.ModemTarget{AgentID: view.AgentID, ProcessGeneration: view.ProcessGeneration,
		EquipmentID: view.EquipmentID, AttachmentID: view.AttachmentID, CardID: view.CardID,
		SIMSessionGeneration: view.SIMSessionGeneration}
}

func writeDevicePolicyError(response http.ResponseWriter, err error) {
	var remote *agentlink.RemoteError
	if errors.As(err, &remote) {
		status := http.StatusConflict
		if remote.Kind == "not_ready" {
			status = http.StatusPreconditionFailed
		}
		if remote.Kind == "transport" {
			status = http.StatusGatewayTimeout
		}
		writeJSON(response, status, map[string]string{"code": remote.Code})
		return
	}
	switch {
	case errors.Is(err, agentlink.ErrGenerationMismatch):
		writeJSON(response, http.StatusConflict, map[string]string{"code": "device_confirmation_changed"})
	case errors.Is(err, agentlink.ErrModemOffline):
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "device_offline"})
	case errors.Is(err, agentlink.ErrModemAmbiguous):
		writeJSON(response, http.StatusConflict, map[string]string{"code": "device_ambiguous"})
	default:
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "device_policy_unavailable"})
	}
}
