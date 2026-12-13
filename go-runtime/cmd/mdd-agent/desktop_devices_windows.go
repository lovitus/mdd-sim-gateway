//go:build gui && windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"golang.org/x/sys/windows"
)

// localOpsPipeClient abstracts Plane A local operations over the Windows Named
// Pipe (\\.\pipe\MDD.Agent.Management.v1) or standalone loopback control API.
type localOpsPipeClient interface {
	LocalStatus(ctx context.Context) (localStatusResponse, error)
	Diagnostics(ctx context.Context) (localDiagnosticsResponse, error)
	RescanReaders(ctx context.Context) ([]localReaderStatus, error)
	ReconcileDataGuard(ctx context.Context) (localDataGuardStatus, error)
	ReleaseRawMode(ctx context.Context, equipmentID, iccid string) error
}

type windowsLocalOpsPipeClient struct {
	installation managementInstallation
}

func (c *windowsLocalOpsPipeClient) doPipeRequest(ctx context.Context, method, path string, reqBody any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	statusCode, rawResp, err := doWindowsManagementPipeHTTP(ctx, c.installation, method, path, reqBody, 1<<20)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return errors.New("本账户没有本机管理访问权限")
		}
		return err
	}
	if statusCode != http.StatusOK {
		var failure struct {
			Code      string                `json:"code"`
			DataGuard *localDataGuardStatus `json:"data_guard"`
		}
		_ = json.Unmarshal(rawResp, &failure)
		if failure.Code == "hardware_control_forbidden" {
			return errors.New("本地释放被拒绝（需要管理员权限或 -confirm-hardware-control 授权）")
		}
		if failure.Code != "" {
			return &coreAPIError{Status: statusCode, Code: failure.Code}
		}
		return fmt.Errorf("local management error HTTP %d", statusCode)
	}
	if out != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}

func (c *windowsLocalOpsPipeClient) LocalStatus(ctx context.Context) (localStatusResponse, error) {
	var out localStatusResponse
	err := c.doPipeRequest(ctx, http.MethodGet, "/v1/local/status", nil, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) Diagnostics(ctx context.Context) (localDiagnosticsResponse, error) {
	var out localDiagnosticsResponse
	err := c.doPipeRequest(ctx, http.MethodGet, "/v1/local/diagnostics", nil, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) RescanReaders(ctx context.Context) ([]localReaderStatus, error) {
	var out struct {
		OK      bool                `json:"ok"`
		Readers []localReaderStatus `json:"readers"`
	}
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/readers/rescan", nil, &out)
	return out.Readers, err
}

func (c *windowsLocalOpsPipeClient) ReconcileDataGuard(ctx context.Context) (localDataGuardStatus, error) {
	var out localDataGuardStatus
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/data-guard/reconcile", nil, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) ReleaseRawMode(ctx context.Context, equipmentID, iccid string) error {
	path := "/v1/local/raw-modes/" + url.PathEscape(strings.TrimSpace(equipmentID)) + "/release"
	var body any
	if strings.TrimSpace(iccid) != "" {
		body = map[string]string{"iccid": strings.TrimSpace(iccid)}
	}
	return c.doPipeRequest(ctx, http.MethodPost, path, body, nil)
}

type standaloneLocalOpsClient struct {
	settings config
}

func (c *standaloneLocalOpsClient) LocalStatus(ctx context.Context) (localStatusResponse, error) {
	handler := &localManagementHandler{
		settings:       c.settings,
		authorize:      func() error { return nil },
		slots:          make(chan struct{}, 2),
		enableLocalOps: true,
	}
	return handler.buildLocalStatus(ctx, localPipeCapabilities{
		ConnectionAuthority: true,
		HardwareControl:     windows.GetCurrentProcessToken().IsElevated(),
	}), nil
}

func (c *standaloneLocalOpsClient) Diagnostics(context.Context) (localDiagnosticsResponse, error) {
	handler := &localManagementHandler{settings: c.settings}
	return handler.buildLocalDiagnostics(), nil
}

func (c *standaloneLocalOpsClient) RescanReaders(ctx context.Context) ([]localReaderStatus, error) {
	if err := callLoopbackControl(ctx, c.settings, http.MethodPost, "/v1/readers/rescan", nil, nil, false); err != nil {
		return nil, err
	}
	var topo agentlink.TopologySnapshot
	if err := callLoopbackControl(ctx, c.settings, http.MethodGet, "/v1/topology", nil, &topo, false); err != nil {
		return nil, err
	}
	return buildLocalReaders(topo), nil
}

func (c *standaloneLocalOpsClient) ReconcileDataGuard(ctx context.Context) (localDataGuardStatus, error) {
	var out localDataGuardStatus
	err := callLoopbackControl(ctx, c.settings, http.MethodPost, "/v1/data-guard/reconcile", nil, &out, false)
	return out, err
}

func (c *standaloneLocalOpsClient) ReleaseRawMode(ctx context.Context, equipmentID, iccid string) error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("本地释放需要管理员权限或 Core 操作员登录")
	}
	payload, _ := json.Marshal(map[string]string{"iccid": strings.TrimSpace(iccid), "mode": "adapted"})
	var snap rawcapture.Snapshot
	return callLoopbackControl(ctx, c.settings, http.MethodPut, "/v1/raw-modes/"+url.PathEscape(strings.TrimSpace(equipmentID)), payload, &snap, false)
}

// --- Plane B Core Device Policy, Profiles, SIM PIN & Raw-Modem Controls ---

type coreDevicePolicyView struct {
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

type coreRawModemView struct {
	SchemaVersion    int                          `json:"schema_version"`
	Revision         uint64                       `json:"revision"`
	PresentationIMEI string                       `json:"presentation_imei,omitempty"`
	EquipmentID      string                       `json:"equipment_id,omitempty"`
	CardID           string                       `json:"card_id"`
	Binding          *linecatalog.RawModemBinding `json:"binding,omitempty"`
	Importers        []string                     `json:"importers"`
}

func (e *desktopCommsEngine) GetDevicePolicy(ctx context.Context, deviceID string) (coreDevicePolicyView, string, error) {
	var view coreDevicePolicyView
	headers, err := e.doCoreJSONWithHeaders(ctx, http.MethodGet, "/v1/devices/"+url.PathEscape(deviceID)+"/policy", nil, &view, nil)
	if err != nil {
		return coreDevicePolicyView{}, "", err
	}
	etag := strings.TrimSpace(headers.Get("ETag"))
	if etag == "" {
		etag = `"` + strconv.FormatUint(view.Policy.Revision, 10) + `"`
	}
	return view, etag, nil
}

func (e *desktopCommsEngine) PatchDevicePolicy(ctx context.Context, deviceID string, patch agentlink.ModemPolicyPatch) (coreDevicePolicyView, error) {
	view, etag, err := e.GetDevicePolicy(ctx, deviceID)
	if err != nil {
		return coreDevicePolicyView{}, err
	}
	target := agentlink.ModemControlIdentity{
		AgentID:              view.AgentID,
		ProcessGeneration:    view.ProcessGeneration,
		EquipmentID:          view.EquipmentID,
		AttachmentID:         view.AttachmentID,
		CardID:               view.CardID,
		SIMSessionGeneration: view.SIMSessionGeneration,
	}
	body := map[string]any{
		"operation_id":    newDesktopOpID("desktop-policy"),
		"expected_target": target,
	}
	if patch.CellularEnabled != nil {
		body["cellular_enabled"] = *patch.CellularEnabled
	}
	if patch.ConnectionEnabled != nil {
		body["connection_enabled"] = *patch.ConnectionEnabled
	}
	if patch.FlightMode != nil {
		body["flight_mode"] = *patch.FlightMode
	}
	if patch.RoamingEnabled != nil {
		body["roaming_enabled"] = *patch.RoamingEnabled
	}
	if patch.SelectedProfile != nil {
		body["selected_profile"] = *patch.SelectedProfile
	}

	var updated coreDevicePolicyView
	if err := e.doCoreJSON(ctx, http.MethodPatch, "/v1/devices/"+url.PathEscape(deviceID)+"/policy", body, &updated, map[string]string{
		"If-Match": etag,
	}); err != nil {
		return coreDevicePolicyView{}, err
	}
	e.triggerDeltaRefresh()
	return updated, nil
}

func (e *desktopCommsEngine) GetLineRawModem(ctx context.Context, lineID string) (coreRawModemView, error) {
	var out coreRawModemView
	err := e.doCoreJSON(ctx, http.MethodGet, "/v1/lines/"+url.PathEscape(lineID)+"/raw-modem", nil, &out, nil)
	return out, err
}

func (e *desktopCommsEngine) ReleaseLineRawModem(ctx context.Context, lineID, equipmentID, cardID string) error {
	view, err := e.GetLineRawModem(ctx, lineID)
	if err != nil {
		return err
	}
	eqID := strings.TrimSpace(equipmentID)
	cID := strings.TrimSpace(cardID)
	if view.Binding != nil {
		if eqID == "" {
			eqID = view.Binding.EquipmentID
		}
		if cID == "" {
			cID = view.Binding.CardID
		}
	}
	if eqID == "" {
		eqID = view.EquipmentID
	}
	if cID == "" {
		cID = view.CardID
	}
	body := map[string]any{
		"expected_revision":     view.Revision,
		"expected_equipment_id": eqID,
		"expected_card_id":      cID,
		"enabled":               false,
	}
	var updated coreRawModemView
	if err := e.doCoreJSON(ctx, http.MethodPut, "/v1/lines/"+url.PathEscape(lineID)+"/raw-modem", body, &updated, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) UnlockSIMPIN(ctx context.Context, cardID, readerName, equipmentID, pin string, savePIN bool) (agentlink.SIMPINResponse, error) {
	cardID = strings.TrimSpace(cardID)
	readerName = strings.TrimSpace(readerName)
	equipmentID = strings.TrimSpace(equipmentID)
	if cardID == "" || (readerName == "" && equipmentID == "") {
		return agentlink.SIMPINResponse{}, errors.New("SIM PIN target identity is incomplete")
	}
	if len(pin) < 4 || len(pin) > 8 {
		return agentlink.SIMPINResponse{}, errors.New("SIM PIN must be 4-8 digits")
	}

	statusOpID := newDesktopOpID("desktop-pin-status")
	statusCmd := agentlink.SIMPINCommand{
		OperationID: statusOpID,
		CardID:      cardID,
		ReaderName:  readerName,
		EquipmentID: equipmentID,
		Action:      agentlink.SIMPINStatus,
	}
	var statusResp agentlink.SIMPINResponse
	if err := e.doCoreJSON(ctx, http.MethodPost, "/v1/sim-pin", statusCmd, &statusResp, nil); err != nil {
		return agentlink.SIMPINResponse{}, err
	}
	if statusResp.State == "blocked" {
		return statusResp, errors.New("SIM PIN 已锁定（需 PUK 手动解锁）")
	}
	if statusResp.AttemptsRemaining != nil && *statusResp.AttemptsRemaining <= 2 {
		return statusResp, fmt.Errorf("剩余尝试次数仅 %d 次（<=2），已保护拒绝提交", *statusResp.AttemptsRemaining)
	}

	action := agentlink.SIMPINVerify
	expectedRev := ""
	if savePIN {
		action = agentlink.SIMPINVerifyAndSave
		if statusResp.Configuration != nil {
			expectedRev = statusResp.Configuration.Revision
		}
	}
	verifyCmd := agentlink.SIMPINCommand{
		OperationID:            newDesktopOpID("desktop-pin-verify"),
		CardID:                 cardID,
		ReaderName:             readerName,
		EquipmentID:            equipmentID,
		Action:                 action,
		PIN:                    pin,
		PreflightOperationID:   statusOpID,
		ExpectedConfigRevision: expectedRev,
	}
	var verifyResp agentlink.SIMPINResponse
	err := e.doCoreJSON(ctx, http.MethodPost, "/v1/sim-pin", verifyCmd, &verifyResp, nil)
	verifyCmd.PIN = ""
	if err == nil {
		e.triggerDeltaRefresh()
	}
	return verifyResp, err
}

func exactCoreDeviceLineID(dev coreDeviceProjection) string {
	lineID := ""
	for _, ep := range dev.Endpoints {
		if ep.Association == "exact" && ep.OperationCandidate && ep.Line != nil && ep.Line.ID != "" {
			if lineID != "" && lineID != ep.Line.ID {
				return ""
			}
			lineID = ep.Line.ID
		}
	}
	return lineID
}

func dataGuardSummaryText(dg localDataGuardStatus) string {
	switch {
	case dg.QuarantineActive && dg.WFPEnforced:
		if dg.BorrowActive {
			return "WFP 隔离已强制生效（存在受控数据租借）"
		}
		return "WFP 隔离已强制生效（Fail-Closed）"
	case dg.LastError != "":
		return "4G 隔离异常：" + dg.LastError
	default:
		return "4G 隔离状态待核验"
	}
}
