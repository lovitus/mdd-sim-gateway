//go:build gui && windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
)

type coreEUICCInventoryEntry struct {
	ObservedOnly      bool                `json:"observed_only,omitempty"`
	PresenceState     string              `json:"presence_state,omitempty"`
	PreviousAgentID   string              `json:"previous_agent_id,omitempty"`
	MigratedAt        *time.Time          `json:"migrated_at,omitempty"`
	ChipLabel         string              `json:"chip_label,omitempty"`
	USBPortPath       string              `json:"usb_port_path,omitempty"`
	AgentID           string              `json:"agent_id"`
	ProcessGeneration string              `json:"process_generation"`
	LastSeen          time.Time           `json:"last_seen"`
	ReaderName        string              `json:"reader_name"`
	SessionGeneration string              `json:"session_generation"`
	CardID            string              `json:"card_id,omitempty"`
	SlotID            string              `json:"slot_id,omitempty"`
	SlotLabel         string              `json:"slot_label,omitempty"`
	EUICC             agentlink.EUICCFact `json:"euicc"`
}

type coreEUICCDownloadStartReq struct {
	OperationID         string `json:"operation_id"`
	ActivationCode      string `json:"activation_code"`
	ConfirmationCode    string `json:"confirmation_code,omitempty"`
	IMEI                string `json:"imei"`
	RetainRecoveryCodes bool   `json:"retain_recovery_codes,omitempty"`
}

type coreEUICCDownloadJobResp struct {
	OperationID string                      `json:"operation_id,omitempty"`
	EID         string                      `json:"eid,omitempty"`
	Job         *agentlink.EUICCDownloadJob `json:"job,omitempty"`
	Outcome     string                      `json:"outcome,omitempty"`
	Code        string                      `json:"code,omitempty"`
}

type coreEUICCDeleteResult struct {
	Operation          events.EUICCDeletion `json:"operation"`
	Delivery           string               `json:"delivery"`
	CardProfilePresent bool                 `json:"card_profile_present,omitempty"`
	Resent             *bool                `json:"resent,omitempty"`
}

type coreEUICCDeletionEntry struct {
	Operation events.EUICCDeletion `json:"operation"`
	Delivery  string               `json:"delivery"`
}

type coreEUICCNotificationArchive struct {
	EID       string                           `json:"eid"`
	Entry     agentlink.EUICCNotificationEntry `json:"entry"`
	SHA256    string                           `json:"sha256"`
	CreatedAt time.Time                        `json:"created_at"`
	Attempts  []events.EUICCReplayAttempt      `json:"attempts,omitempty"`
}

func (e *desktopCommsEngine) ListCoreEUICCs(ctx context.Context) ([]coreEUICCInventoryEntry, error) {
	var out struct {
		EUICCs []coreEUICCInventoryEntry `json:"euiccs"`
	}
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/euiccs", nil, &out, nil); err != nil {
		return nil, err
	}
	return out.EUICCs, nil
}

func (e *desktopCommsEngine) RefreshCoreEUICC(ctx context.Context, eid string) (agentlink.EUICCFact, error) {
	eid = strings.TrimSpace(eid)
	if eid == "" {
		return agentlink.EUICCFact{}, errors.New("eUICC EID is required")
	}
	var out struct {
		Outcome   string               `json:"outcome"`
		Code      string               `json:"code"`
		Inventory *agentlink.EUICCFact `json:"inventory"`
	}
	body := map[string]any{"operation_id": newDesktopOpID("desktop-euicc-refresh")}
	if err := e.doCoreJSON(ctx, http.MethodPost, "/v1/euiccs/"+url.PathEscape(eid)+"/refresh", body, &out, nil); err != nil {
		return agentlink.EUICCFact{}, err
	}
	if out.Inventory == nil {
		return agentlink.EUICCFact{}, fmt.Errorf("eUICC refresh unconfirmed (%s)", firstNonEmpty(out.Code, out.Outcome, "empty_inventory"))
	}
	return *out.Inventory, nil
}

func (e *desktopCommsEngine) MutateCoreEUICCProfile(
	ctx context.Context,
	eid, iccid, action string,
	expectedState agentlink.EUICCProfileState,
	nickname, expectedNickname string,
) (agentlink.EUICCProfileResponse, error) {
	eid = strings.TrimSpace(eid)
	iccid = strings.TrimSpace(iccid)
	action = strings.ToLower(strings.TrimSpace(action))
	if eid == "" || iccid == "" {
		return agentlink.EUICCProfileResponse{}, errors.New("eUICC EID and ICCID are required")
	}
	body := map[string]any{
		"operation_id": newDesktopOpID("desktop-euicc-" + action),
	}
	switch action {
	case "enable", "disable":
		body["expected_state"] = expectedState
	case "nickname":
		body["nickname"] = nickname
		body["expected_nickname"] = expectedNickname
	default:
		return agentlink.EUICCProfileResponse{}, fmt.Errorf("unsupported eUICC profile action %q", action)
	}
	var resp agentlink.EUICCProfileResponse
	path := fmt.Sprintf("/v1/euiccs/%s/profiles/%s/%s", url.PathEscape(eid), url.PathEscape(iccid), url.PathEscape(action))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, &resp, nil); err != nil {
		return resp, err
	}
	if resp.Failure != nil {
		return resp, fmt.Errorf("%s", firstNonEmpty(resp.Failure.Code, resp.Failure.Kind, "euicc_profile_mutation_failed"))
	}
	return resp, nil
}

// DeleteCoreEUICCProfile executes ESIM_FINAL standard physical deletion on Core.
// Core requires confirm_iccid to match the exact full ICCID plus both irreversible
// confirmation flags.
func (e *desktopCommsEngine) DeleteCoreEUICCProfile(ctx context.Context, eid, iccid, opID string) (coreEUICCDeleteResult, error) {
	eid = strings.TrimSpace(eid)
	iccid = strings.TrimSpace(iccid)
	if eid == "" || iccid == "" {
		return coreEUICCDeleteResult{}, errors.New("eUICC EID and ICCID are required")
	}
	if strings.TrimSpace(opID) == "" {
		opID = newDesktopOpID("desktop-euicc-delete")
	}
	body := map[string]any{
		"operation_id":                    opID,
		"confirm_iccid":                   iccid,
		"confirm_permanent_delete":        true,
		"confirm_delivery_may_be_pending": true,
	}
	var out coreEUICCDeleteResult
	path := fmt.Sprintf("/v1/euiccs/%s/profiles/%s/delete", url.PathEscape(eid), url.PathEscape(iccid))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, &out, nil); err != nil {
		return out, err
	}
	return out, nil
}

func (e *desktopCommsEngine) ListCoreEUICCDeletions(ctx context.Context, eid string) ([]coreEUICCDeletionEntry, error) {
	var out struct {
		Deletions []coreEUICCDeletionEntry `json:"deletions"`
	}
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/euiccs/"+url.PathEscape(strings.TrimSpace(eid))+"/deletions", nil, &out, nil); err != nil {
		return nil, err
	}
	return out.Deletions, nil
}

func (e *desktopCommsEngine) RecoverCoreEUICCDeletion(ctx context.Context, eid, opID string) (coreEUICCDeleteResult, error) {
	var out coreEUICCDeleteResult
	path := fmt.Sprintf("/v1/euiccs/%s/deletions/%s/recover", url.PathEscape(strings.TrimSpace(eid)), url.PathEscape(strings.TrimSpace(opID)))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, map[string]any{}, &out, nil); err != nil {
		return out, err
	}
	return out, nil
}

func (e *desktopCommsEngine) StartCoreEUICCDownload(ctx context.Context, eid string, req coreEUICCDownloadStartReq) (coreEUICCDownloadJobResp, error) {
	if strings.TrimSpace(req.OperationID) == "" {
		req.OperationID = newDesktopOpID("desktop-euicc-dl")
	}
	var out coreEUICCDownloadJobResp
	path := fmt.Sprintf("/v1/euiccs/%s/downloads", url.PathEscape(strings.TrimSpace(eid)))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, req, &out, nil); err != nil {
		return out, err
	}
	if out.OperationID == "" {
		out.OperationID = req.OperationID
	}
	return out, nil
}

func (e *desktopCommsEngine) GetCoreEUICCDownloadStatus(ctx context.Context, eid, opID string) (coreEUICCDownloadJobResp, error) {
	var out coreEUICCDownloadJobResp
	path := fmt.Sprintf("/v1/euiccs/%s/downloads/%s", url.PathEscape(strings.TrimSpace(eid)), url.PathEscape(strings.TrimSpace(opID)))
	if err := e.doCoreJSON(ctx, http.MethodGet, path, nil, &out, nil); err != nil {
		return out, err
	}
	return out, nil
}

func (e *desktopCommsEngine) CancelCoreEUICCDownload(ctx context.Context, eid, opID string) (coreEUICCDownloadJobResp, error) {
	var out coreEUICCDownloadJobResp
	path := fmt.Sprintf("/v1/euiccs/%s/downloads/%s/cancel", url.PathEscape(strings.TrimSpace(eid)), url.PathEscape(strings.TrimSpace(opID)))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, map[string]any{}, &out, nil); err != nil {
		return out, err
	}
	return out, nil
}

func (e *desktopCommsEngine) ListCoreEUICCNotifications(ctx context.Context, eid string) ([]agentlink.EUICCNotificationEntry, error) {
	var out struct {
		Entries []agentlink.EUICCNotificationEntry `json:"entries"`
	}
	path := fmt.Sprintf("/v1/euiccs/%s/notifications", url.PathEscape(strings.TrimSpace(eid)))
	if err := e.doCoreJSON(ctx, http.MethodGet, path, nil, &out, nil); err != nil {
		return nil, err
	}
	return out.Entries, nil
}

func (e *desktopCommsEngine) DeliverCoreEUICCNotification(ctx context.Context, eid string, seq int64, event, iccid, address string) error {
	if strings.EqualFold(strings.TrimSpace(event), "delete") {
		return errors.New("ESIM_FINAL：删除通知必须通过归档列表的显式多重确认重放，不能走普通投递入口")
	}
	body := map[string]any{
		"confirmed": true,
		"event":     strings.TrimSpace(event),
		"iccid":     strings.TrimSpace(iccid),
		"address":   strings.TrimSpace(address),
	}
	path := fmt.Sprintf("/v1/euiccs/%s/notifications/%s/deliver", url.PathEscape(strings.TrimSpace(eid)), strconv.FormatInt(seq, 10))
	return e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil)
}

func (e *desktopCommsEngine) RemoveCoreEUICCNotification(ctx context.Context, eid string, seq int64, event, iccid, address string) error {
	if strings.EqualFold(strings.TrimSpace(event), "delete") {
		return errors.New("ESIM_FINAL：删除通知永久保留，禁止移除")
	}
	body := map[string]any{
		"confirmed":             true,
		"receiver_acknowledged": true,
		"event":                 strings.TrimSpace(event),
		"iccid":                 strings.TrimSpace(iccid),
		"address":               strings.TrimSpace(address),
	}
	path := fmt.Sprintf("/v1/euiccs/%s/notifications/%s/remove", url.PathEscape(strings.TrimSpace(eid)), strconv.FormatInt(seq, 10))
	return e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil)
}

func (e *desktopCommsEngine) ListCoreEUICCNotificationArchives(ctx context.Context, eid string) ([]coreEUICCNotificationArchive, error) {
	var out struct {
		Archives []coreEUICCNotificationArchive `json:"archives"`
	}
	path := fmt.Sprintf("/v1/euiccs/%s/notification-archives", url.PathEscape(strings.TrimSpace(eid)))
	if err := e.doCoreJSON(ctx, http.MethodGet, path, nil, &out, nil); err != nil {
		return nil, err
	}
	return out.Archives, nil
}

func isValidExactHexSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isValidFullICCIDDigits(value string) bool {
	if len(value) < 18 || len(value) > 22 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func (e *desktopCommsEngine) ReplayCoreEUICCNotificationArchive(ctx context.Context, archive *coreEUICCNotificationArchive, eid string, seq int64, opID, archiveSHA256, confirmICCID string) (string, error) {
	if archive == nil {
		return "", errors.New("ESIM_FINAL：重放前必须先加载并核对归档通知记录")
	}
	eid = strings.TrimSpace(eid)
	if eid == "" {
		return "", errors.New("ESIM_FINAL：eUICC EID 不能为空")
	}
	archEID := strings.TrimSpace(archive.EID)
	if archEID == "" {
		return "", errors.New("ESIM_FINAL：归档记录缺少权威 EID，已拒绝重放")
	}
	if !strings.EqualFold(archEID, eid) {
		return "", fmt.Errorf("ESIM_FINAL：归档记录所属 EID (%s) 与目标 EID (%s) 不一致，已拒绝重放", archEID, eid)
	}
	if seq <= 0 || archive.Entry.SequenceNumber != seq {
		return "", fmt.Errorf("ESIM_FINAL：通知序号无效或与归档记录不匹配 (got=%d, archive=%d)", seq, archive.Entry.SequenceNumber)
	}
	confirmICCID = strings.TrimSpace(confirmICCID)
	if !isValidFullICCIDDigits(confirmICCID) {
		return "", errors.New("ESIM_FINAL：confirm_iccid 必须为完整的 18-22 位数字 ICCID")
	}
	archICCID := strings.TrimSpace(archive.Entry.ICCID)
	if archICCID == "" || confirmICCID != archICCID {
		return "", errors.New("ESIM_FINAL：confirm_iccid 与已加载归档记录的 ICCID 不一致，已拒绝重放")
	}
	archiveSHA256 = strings.ToLower(strings.TrimSpace(archiveSHA256))
	if !isValidExactHexSHA256(archiveSHA256) {
		return "", errors.New("ESIM_FINAL：archive_sha256 必须为 64 位十六进制 SHA-256 摘要")
	}
	archDigest := strings.ToLower(strings.TrimSpace(archive.SHA256))
	if !isValidExactHexSHA256(archDigest) || archiveSHA256 != archDigest {
		return "", errors.New("ESIM_FINAL：archive_sha256 与已加载归档记录的摘要不一致，已拒绝重放")
	}
	if strings.TrimSpace(opID) == "" {
		opID = newDesktopOpID("desktop-euicc-replay")
	}
	body := map[string]any{
		"operation_id":                  opID,
		"archive_sha256":                archiveSHA256,
		"confirm_iccid":                 confirmICCID,
		"confirm_operator_deactivation": true,
		"confirm_retain_notification":   true,
	}
	var out struct {
		OperationID string `json:"operation_id"`
		State       string `json:"state"`
		Resent      *bool  `json:"resent,omitempty"`
	}
	path := fmt.Sprintf("/v1/euiccs/%s/notifications/%s/replay", url.PathEscape(eid), strconv.FormatInt(seq, 10))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, &out, nil); err != nil {
		return "", err
	}
	return firstNonEmpty(strings.ToLower(strings.TrimSpace(out.State)), "unknown"), nil
}
