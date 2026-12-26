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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"golang.org/x/sys/windows"
)

// localOpsPipeClient abstracts Plane A local operations over the Windows Named
// Pipe (\\.\pipe\MDD.Agent.Management.v1) or genuine standalone in-process owner.
type localOpsPipeClient interface {
	LocalStatus(ctx context.Context) (localStatusResponse, error)
	Diagnostics(ctx context.Context) (localDiagnosticsResponse, error)
	RescanReaders(ctx context.Context) ([]localReaderStatus, error)
	ReconcileDataGuard(ctx context.Context) (localDataGuardStatus, error)
	ReleaseRawMode(ctx context.Context, equipmentID, iccid string) error
	SetReaderMode(ctx context.Context, req readerModeSwitchRequest) (readerModeSwitchResponse, error)
	ReadSIMIdentity(ctx context.Context, req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error)
	RunSIMAKA(ctx context.Context, req localSIMAKARequest) (localSIMAKAResponse, error)
	VerifySIMPIN(ctx context.Context, req localSIMPINVerifyRequest) (agentlink.SIMPINResponse, error)
	UpdateCallLease(ctx context.Context, req localCallLeaseRequest) (localCallLease, bool, error)
	ESIMInventory(ctx context.Context, req localESIMInventoryRequest) (localESIMInventoryResponse, error)
	ESIMProfileMutate(ctx context.Context, req localESIMProfileMutateRequest) (agentlink.EUICCProfileResponse, error)
	DeleteESIMProfile(ctx context.Context, req localESIMDeleteRequest) (localESIMDeleteResponse, error)
	ListESIMDeletions(ctx context.Context) (localESIMDeletionsResponse, error)
	ESIMNotifications(ctx context.Context, req localESIMNotificationRequest) (agentlink.EUICCNotificationResponse, error)
	ESIMDownload(ctx context.Context, req localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error)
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
			return &coreAPIError{
				Status:              http.StatusForbidden,
				Code:                "local_pipe_access_denied",
				Detail:              "本账户没有本机管理访问权限",
				PreDispatchRejected: true,
			}
		}
		return err
	}
	if statusCode != http.StatusOK {
		if out != nil && len(bytes.TrimSpace(rawResp)) > 0 {
			_ = json.Unmarshal(rawResp, out)
		}
		var failure struct {
			Code                string                `json:"code"`
			PreDispatchRejected bool                  `json:"pre_dispatch_rejected"`
			DataGuard           *localDataGuardStatus `json:"data_guard"`
		}
		_ = json.Unmarshal(rawResp, &failure)
		if failure.Code == "hardware_control_forbidden" {
			return &coreAPIError{
				Status:              statusCode,
				Code:                failure.Code,
				Detail:              "本地释放被拒绝（需要管理员权限或 -confirm-hardware-control 授权）",
				PreDispatchRejected: true,
			}
		}
		if failure.Code != "" {
			return &coreAPIError{
				Status:              statusCode,
				Code:                failure.Code,
				PreDispatchRejected: failure.PreDispatchRejected,
			}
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

func (c *windowsLocalOpsPipeClient) SetReaderMode(ctx context.Context, req readerModeSwitchRequest) (readerModeSwitchResponse, error) {
	var out readerModeSwitchResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/readers/mode", req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) ReadSIMIdentity(ctx context.Context, req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
	var out agentsim.LocalSIMIdentity
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/sim/identity", req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) RunSIMAKA(ctx context.Context, req localSIMAKARequest) (localSIMAKAResponse, error) {
	var out localSIMAKAResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/sim/aka", req, &out)
	if err == nil && !out.OK {
		return out, &coreAPIError{Status: http.StatusConflict, Code: firstNonEmpty(out.Code, "sim_aka_failed")}
	}
	return out, err
}

func (c *windowsLocalOpsPipeClient) VerifySIMPIN(ctx context.Context, req localSIMPINVerifyRequest) (agentlink.SIMPINResponse, error) {
	var out agentlink.SIMPINResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/sim/pin", req, &out)
	if err == nil && out.Failure != nil {
		return out, &coreAPIError{Status: http.StatusConflict, Code: firstNonEmpty(out.Failure.Code, "sim_pin_failed")}
	}
	return out, err
}

func (c *windowsLocalOpsPipeClient) UpdateCallLease(ctx context.Context, req localCallLeaseRequest) (localCallLease, bool, error) {
	var out struct {
		OK     bool           `json:"ok"`
		Exists bool           `json:"exists"`
		Active bool           `json:"active"`
		Lease  localCallLease `json:"lease"`
	}
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/call-leases", req, &out)
	if err != nil {
		return out.Lease, false, err
	}
	return out.Lease, out.Exists || out.Active || out.Lease.OperationID != "", nil
}

func (c *windowsLocalOpsPipeClient) ESIMInventory(ctx context.Context, req localESIMInventoryRequest) (localESIMInventoryResponse, error) {
	var out localESIMInventoryResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/esim/inventory", req, &out)
	if err == nil && !out.OK {
		return out, &coreAPIError{Status: http.StatusConflict, Code: firstNonEmpty(out.Code, "esim_inventory_failed")}
	}
	return out, err
}

func (c *windowsLocalOpsPipeClient) ESIMProfileMutate(ctx context.Context, req localESIMProfileMutateRequest) (agentlink.EUICCProfileResponse, error) {
	var out agentlink.EUICCProfileResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/esim/profile", req, &out)
	if err == nil && out.Failure != nil {
		return out, &coreAPIError{Status: http.StatusConflict, Code: firstNonEmpty(out.Failure.Code, "esim_profile_mutate_failed")}
	}
	return out, err
}

func (c *windowsLocalOpsPipeClient) DeleteESIMProfile(ctx context.Context, req localESIMDeleteRequest) (localESIMDeleteResponse, error) {
	var out localESIMDeleteResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/esim/delete", req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) ListESIMDeletions(ctx context.Context) (localESIMDeletionsResponse, error) {
	var out localESIMDeletionsResponse
	err := c.doPipeRequest(ctx, http.MethodGet, "/v1/local/esim/deletions", nil, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) ESIMNotifications(ctx context.Context, req localESIMNotificationRequest) (agentlink.EUICCNotificationResponse, error) {
	var out agentlink.EUICCNotificationResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/esim/notifications", req, &out)
	if err == nil && out.Failure != nil {
		return out, &coreAPIError{Status: http.StatusConflict, Code: firstNonEmpty(out.Failure.Code, "esim_notification_failed")}
	}
	return out, err
}

func (c *windowsLocalOpsPipeClient) ESIMDownload(ctx context.Context, req localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error) {
	var out agentlink.EUICCDownloadResponse
	err := c.doPipeRequest(ctx, http.MethodPost, "/v1/local/esim/download", req, &out)
	if err == nil && out.Failure != nil {
		return out, &coreAPIError{Status: http.StatusConflict, Code: firstNonEmpty(out.Failure.Code, "esim_download_failed")}
	}
	return out, err
}

func (c *windowsLocalOpsPipeClient) HostedRegister(ctx context.Context, req localHostedRegisterRequest) (localHostedRegisterResponse, error) {
	var out localHostedRegisterResponse
	err := c.doPipeRequest(ctx, http.MethodPost, hostedRegisterPath, req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) HostedReport(ctx context.Context, req localHostedReportRequest) (localHostedReportResponse, error) {
	var out localHostedReportResponse
	err := c.doPipeRequest(ctx, http.MethodPost, hostedReportPath, req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) HostedReceive(ctx context.Context, req localHostedReceiveRequest) (localHostedReceiveResponse, error) {
	var out localHostedReceiveResponse
	err := c.doPipeRequest(ctx, http.MethodPost, hostedReceivePath, req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) HostedComplete(ctx context.Context, req localHostedCompleteRequest) (localHostedCompleteResponse, error) {
	var out localHostedCompleteResponse
	err := c.doPipeRequest(ctx, http.MethodPost, hostedCompletePath, req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) HostedEvent(ctx context.Context, req localHostedEventRequest) (localHostedEventResponse, error) {
	var out localHostedEventResponse
	err := c.doPipeRequest(ctx, http.MethodPost, hostedEventPath, req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) HostedSignal(ctx context.Context, req localHostedSignalRequest) (localHostedSignalResponse, error) {
	var out localHostedSignalResponse
	err := c.doPipeRequest(ctx, http.MethodPost, hostedSignalSendPath, req, &out)
	return out, err
}

func (c *windowsLocalOpsPipeClient) HostedDetach(ctx context.Context, req localHostedDetachRequest) (localHostedDetachResponse, error) {
	var out localHostedDetachResponse
	err := c.doPipeRequest(ctx, http.MethodPost, hostedDetachPath, req, &out)
	return out, err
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

var errNamedPipeRequiredForLocalSIM = errors.New("本机 SIM/eSIM 硬件控制必须通过 Windows 服务 Named Pipe 或独立本机模式执行")

func (c *standaloneLocalOpsClient) SetReaderMode(context.Context, readerModeSwitchRequest) (readerModeSwitchResponse, error) {
	return readerModeSwitchResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) ReadSIMIdentity(context.Context, localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
	return agentsim.LocalSIMIdentity{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) RunSIMAKA(context.Context, localSIMAKARequest) (localSIMAKAResponse, error) {
	return localSIMAKAResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) VerifySIMPIN(context.Context, localSIMPINVerifyRequest) (agentlink.SIMPINResponse, error) {
	return agentlink.SIMPINResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) UpdateCallLease(context.Context, localCallLeaseRequest) (localCallLease, bool, error) {
	return localCallLease{}, false, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) ESIMInventory(context.Context, localESIMInventoryRequest) (localESIMInventoryResponse, error) {
	return localESIMInventoryResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) ESIMProfileMutate(context.Context, localESIMProfileMutateRequest) (agentlink.EUICCProfileResponse, error) {
	return agentlink.EUICCProfileResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) DeleteESIMProfile(context.Context, localESIMDeleteRequest) (localESIMDeleteResponse, error) {
	return localESIMDeleteResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) ListESIMDeletions(context.Context) (localESIMDeletionsResponse, error) {
	return localESIMDeletionsResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) ESIMNotifications(context.Context, localESIMNotificationRequest) (agentlink.EUICCNotificationResponse, error) {
	return agentlink.EUICCNotificationResponse{}, errNamedPipeRequiredForLocalSIM
}
func (c *standaloneLocalOpsClient) ESIMDownload(context.Context, localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error) {
	return agentlink.EUICCDownloadResponse{}, errNamedPipeRequiredForLocalSIM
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
