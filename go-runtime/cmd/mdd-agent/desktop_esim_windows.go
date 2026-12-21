//go:build gui && windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
)

type parsedLPACode struct {
	Raw                  string
	SMDPAddress          string
	MatchingID           string
	OID                  string
	ConfirmationRequired bool
}

// parseLPAActivationCode validates GSMA SGP.22 LPA:1$<smdp>$<matching_id>[$<oid>[$<cc>]]
// activation codes and rejects blank or non-FQDN / IP-literal SM-DP+ hosts.
func parseLPAActivationCode(raw string) (parsedLPACode, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedLPACode{}, errors.New("激活码不能为空")
	}
	if !strings.HasPrefix(trimmed, "LPA:1$") {
		return parsedLPACode{}, errors.New("激活码必须以 LPA:1$ 开头")
	}
	parts := strings.Split(trimmed[len("LPA:1$"):], "$")
	if len(parts) < 2 {
		return parsedLPACode{}, errors.New("激活码格式无效：缺少 SM-DP+ 地址或 Matching ID")
	}
	smdp := strings.TrimSpace(parts[0])
	matchingID := strings.TrimSpace(parts[1])
	if smdp == "" || matchingID == "" {
		return parsedLPACode{}, errors.New("SM-DP+ 地址和 Matching ID 均不能为空")
	}
	hostOnly := smdp
	if h, _, err := net.SplitHostPort(smdp); err == nil {
		hostOnly = h
	}
	if _, ipErr := netip.ParseAddr(strings.Trim(hostOnly, "[]")); ipErr == nil {
		return parsedLPACode{}, errors.New("SM-DP+ 地址必须是公网域名，不允许直接填写 IP 地址")
	}
	if !strings.Contains(hostOnly, ".") || strings.ContainsAny(hostOnly, " /\\@?") {
		return parsedLPACode{}, errors.New("SM-DP+ 域名格式无效")
	}
	out := parsedLPACode{
		Raw:         trimmed,
		SMDPAddress: smdp,
		MatchingID:  matchingID,
	}
	if len(parts) >= 3 {
		out.OID = strings.TrimSpace(parts[2])
	}
	if len(parts) >= 4 && strings.TrimSpace(parts[3]) == "1" {
		out.ConfirmationRequired = true
	}
	return out, nil
}

// startESIMProxyBridge starts a short-lived loopback SOCKS5 bridge via
// clientproxy when the operator selects a proxy pool profile for SM-DP+
// download or manual notification replay. The caller MUST keep the returned
// cleanup function alive until the SM-DP+ operation reaches a terminal state.
func startESIMProxyBridge(ctx context.Context, profile *clientproxy.Profile) (*localESIMProxySpec, func(), error) {
	if profile == nil {
		return nil, func() {}, nil
	}
	bridge, err := clientproxy.StartBridge(ctx, *profile, clientproxy.BridgeOptions{
		ConnectTimeout: 12 * time.Second,
	})
	if err != nil {
		return nil, func() {}, fmt.Errorf("启动代理桥接失败：%w", err)
	}
	parsed, err := url.Parse(bridge.ProxyURL())
	if err != nil || strings.TrimSpace(parsed.Host) == "" {
		_ = bridge.Close()
		return nil, func() {}, fmt.Errorf("解析本地代理桥接地址失败：%v", err)
	}
	spec := &localESIMProxySpec{Address: parsed.Host}
	if parsed.User != nil {
		spec.Username = parsed.User.Username()
		spec.Password, _ = parsed.User.Password()
	}
	return spec, func() { _ = bridge.Close() }, nil
}

type localESIMState struct {
	ReaderName          string
	SessionGeneration   string
	OwnershipGeneration uint64
	CardID              string
	EID                 string
	EUICC               *agentlink.EUICCFact
	SecureElements      []agentlink.EUICCSlotFact
	CardNotifications   []agentlink.EUICCNotificationEntry
	ArchivedNotifs      []localESIMArchivedNotification
	Deletions           []localESIMDeletionRecord
	ReplayIntents       []localESIMReplayIntentRecord
	DownloadReceipts    []localESIMDownloadReceipt
	LastError           string
	UpdatedAt           time.Time
}

func isESIMDownloadTerminal(state agentlink.EUICCDownloadState) bool {
	return state != agentlink.EUICCDownloadQueued &&
		state != agentlink.EUICCDownloadRunning &&
		state != agentlink.EUICCDownloadCancelling
}

func (ws *windowsDesktopWorkspace) registerDownloadBridge(opID string, closeFn func()) {
	if ws == nil || strings.TrimSpace(opID) == "" || closeFn == nil {
		return
	}
	ws.mu.Lock()
	if ws.closed.Load() {
		ws.mu.Unlock()
		closeFn()
		return
	}
	if ws.activeDownloadBridges == nil {
		ws.activeDownloadBridges = make(map[string]func())
	}
	prev := ws.activeDownloadBridges[opID]
	ws.activeDownloadBridges[opID] = closeFn
	ws.mu.Unlock()
	if prev != nil {
		prev()
	}
}

func (ws *windowsDesktopWorkspace) closeDownloadBridge(opID string) {
	if ws == nil || strings.TrimSpace(opID) == "" {
		return
	}
	ws.mu.Lock()
	var fn func()
	if ws.activeDownloadBridges != nil {
		fn = ws.activeDownloadBridges[opID]
		delete(ws.activeDownloadBridges, opID)
	}
	ws.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (ws *windowsDesktopWorkspace) reconcileBackgroundESIMDownload(opID, readerName, eid string, ownGen uint64, wantCancel bool) {
	if ws == nil || strings.TrimSpace(opID) == "" {
		return
	}
	ws.launchBG(func(baseCtx context.Context) {
		backoff := time.Second
		for {
			if baseCtx.Err() != nil || ws.closed.Load() {
				ws.closeDownloadBridge(opID)
				return
			}
			ops := ws.getLocalOps()
			if ops == nil {
				ws.closeDownloadBridge(opID)
				return
			}
			store := ws.getESIMStore()
			if wantCancel {
				cCtx, cCancel := context.WithTimeout(baseCtx, 8*time.Second)
				cResp, cErr := ops.ESIMDownload(cCtx, localESIMDownloadRequest{
					OperationID:         opID,
					ReaderName:          readerName,
					OwnershipGeneration: ownGen,
					EID:                 eid,
					Action:              agentlink.EUICCDownloadCancel,
				})
				cCancel()
				if cErr == nil && cResp.Failure == nil && cResp.Job != nil {
					if recErr := ws.updateDownloadReceiptFromJob(store, readerName, eid, opID, cResp.Job); recErr != nil {
						ws.setESIMStatus("保存 eSIM 下载取消回执失败：" + recErr.Error())
					}
					if isESIMDownloadTerminal(cResp.Job.State) {
						ws.closeDownloadBridge(opID)
						ws.scheduleRender()
						return
					}
					wantCancel = false
				}
			}
			pCtx, pCancel := context.WithTimeout(baseCtx, 8*time.Second)
			pResp, pErr := ops.ESIMDownload(pCtx, localESIMDownloadRequest{
				OperationID:         opID,
				ReaderName:          readerName,
				OwnershipGeneration: ownGen,
				EID:                 eid,
				Action:              agentlink.EUICCDownloadStatus,
			})
			pCancel()
			if pErr == nil && pResp.Failure == nil && pResp.Job != nil {
				if recErr := ws.updateDownloadReceiptFromJob(store, readerName, eid, opID, pResp.Job); recErr != nil {
					ws.setESIMStatus("保存 eSIM 下载完成回执失败：" + recErr.Error())
				}
				if isESIMDownloadTerminal(pResp.Job.State) {
					ws.closeDownloadBridge(opID)
					ws.scheduleRender()
					return
				}
				backoff = time.Second
			} else if pResp.Failure != nil && pResp.Failure.Code == "euicc_download_not_found" {
				ws.closeDownloadBridge(opID)
				return
			} else {
				backoff *= 2
				if backoff > 5*time.Second {
					backoff = 5 * time.Second
				}
			}
			select {
			case <-baseCtx.Done():
				ws.closeDownloadBridge(opID)
				return
			case <-time.After(backoff):
			}
		}
	})
}

func (ws *windowsDesktopWorkspace) updateDownloadReceiptFromJob(store *dpapiESIMStore, readerName, eid, opID string, job *agentlink.EUICCDownloadJob) error {
	if store == nil || job == nil {
		return nil
	}
	var rec localESIMDownloadReceipt
	if list, err := store.ListDownloadReceiptsByEID(eid); err == nil {
		for _, item := range list {
			if item.OperationID == opID {
				rec = item
				break
			}
		}
	}
	if rec.OperationID == "" {
		rec.OperationID = opID
		rec.ReaderName = readerName
		rec.EID = eid
		rec.StartedAt = time.Now().UTC()
	}
	rec.State = string(job.State)
	rec.Stage = string(job.Stage)
	rec.Code = job.Code
	if job.Metadata != nil {
		rec.ICCID = job.Metadata.ICCID
		rec.ProfileName = job.Metadata.ProfileName
		rec.ServiceProviderName = job.Metadata.ServiceProviderName
	}
	rec.UpdatedAt = time.Now().UTC()
	return store.UpsertDownloadReceipt(rec)
}

func (ws *windowsDesktopWorkspace) getESIMStore() *dpapiESIMStore {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.esimStore == nil {
		ws.esimStore = defaultDPAPIESIMStore()
	}
	return ws.esimStore
}

func archiveRecordToDPAPI(a localESIMNotificationArchive) localESIMArchivedNotification {
	return localESIMArchivedNotification{
		EID:               a.EID,
		SeqNumber:         a.Entry.SequenceNumber,
		Operation:         a.Entry.Event,
		Address:           a.Entry.Address,
		ICCID:             a.Entry.ICCID,
		PayloadB64:        a.PayloadB64,
		PayloadSHA256:     a.SHA256,
		ProfileNickname:   a.ProfileNickname,
		ProviderName:      a.ServiceProviderName,
		RetainPermanently: a.RetainPermanently || strings.EqualFold(a.Entry.Event, "delete"),
		RetainedOnCard:    a.RetainedOnCard,
		CapturedAt:        a.CreatedAt,
		ReplayReceipts:    append([]localESIMReplayReceipt(nil), a.ReplayReceipts...),
	}
}

func (ws *windowsDesktopWorkspace) loadLocalESIMState(ctx context.Context, readerName string, refresh bool) (localESIMState, error) {
	ws.mu.Lock()
	preferredEID := ""
	if ws.selectedESIMReader == strings.TrimSpace(readerName) {
		preferredEID = strings.TrimSpace(ws.selectedESIMEID)
	}
	ws.mu.Unlock()
	return ws.loadLocalESIMStateWithEID(ctx, readerName, preferredEID, refresh)
}

func (ws *windowsDesktopWorkspace) loadLocalESIMStateWithEID(ctx context.Context, readerName, preferredEID string, refresh bool) (localESIMState, error) {
	ops := ws.getLocalOps()
	if ops == nil {
		return localESIMState{}, errors.New("本机硬件通道不可用")
	}
	readerName = strings.TrimSpace(readerName)
	preferredEID = strings.TrimSpace(preferredEID)
	if readerName == "" {
		return localESIMState{}, errors.New("请先选择一个本机读卡器")
	}

	var hintOwnGen uint64
	ws.mu.Lock()
	if ws.localStatus != nil {
		for _, r := range ws.localStatus.Readers {
			if r.ReaderName == readerName {
				hintOwnGen = r.OwnershipGeneration
				break
			}
		}
	}
	ws.mu.Unlock()

	inv, err := ops.ESIMInventory(ctx, localESIMInventoryRequest{
		ReaderName:          readerName,
		OwnershipGeneration: hintOwnGen,
		EID:                 preferredEID,
		Refresh:             refresh,
	})
	if err != nil && preferredEID != "" {
		// If the previously selected EID is no longer present after card swap, retry without preferredEID.
		inv, err = ops.ESIMInventory(ctx, localESIMInventoryRequest{
			ReaderName:          readerName,
			OwnershipGeneration: hintOwnGen,
			Refresh:             refresh,
		})
		preferredEID = ""
	}
	if err != nil {
		return localESIMState{ReaderName: readerName, LastError: err.Error()}, err
	}
	var euicc *agentlink.EUICCFact
	if preferredEID != "" && len(inv.SecureElements) > 0 {
		for i := range inv.SecureElements {
			if strings.EqualFold(strings.TrimSpace(inv.SecureElements[i].EUICC.EID), preferredEID) {
				cp := inv.SecureElements[i].EUICC
				euicc = &cp
				break
			}
		}
	}
	if euicc == nil {
		euicc = inv.EUICC
	}
	if euicc == nil && len(inv.SecureElements) > 0 {
		cp := inv.SecureElements[0].EUICC
		euicc = &cp
	}
	eid := ""
	if euicc != nil {
		eid = strings.TrimSpace(euicc.EID)
	}
	ownGen := inv.OwnershipGeneration
	if ownGen == 0 {
		ownGen = hintOwnGen
	}
	state := localESIMState{
		ReaderName:          inv.ReaderName,
		SessionGeneration:   inv.SessionGeneration,
		OwnershipGeneration: ownGen,
		CardID:              inv.CardID,
		EID:                 eid,
		EUICC:               euicc,
		SecureElements:      append([]agentlink.EUICCSlotFact(nil), inv.SecureElements...),
		Deletions:           append([]localESIMDeletionRecord(nil), inv.Deletions...),
		ReplayIntents:       append([]localESIMReplayIntentRecord(nil), inv.ReplayIntents...),
		UpdatedAt:           time.Now(),
	}
	if eid != "" {
		store := ws.getESIMStore()
		var storeErrs []string
		for _, svcArch := range inv.ArchivedNotifs {
			if err := store.UpsertNotification(archiveRecordToDPAPI(svcArch)); err != nil {
				storeErrs = append(storeErrs, err.Error())
			}
		}
		notifResp, notifErr := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
			OperationID:         newDesktopOpID("esim-notif-list"),
			ReaderName:          readerName,
			SessionGeneration:   inv.SessionGeneration,
			OwnershipGeneration: ownGen,
			EID:                 eid,
			Action:              "",
		})
		if notifErr == nil && notifResp.Failure == nil {
			state.CardNotifications = notifResp.Entries
			for _, n := range notifResp.Entries {
				entry := localESIMArchivedNotification{
					EID:               eid,
					SeqNumber:         n.SequenceNumber,
					Operation:         n.Event,
					Address:           n.Address,
					ICCID:             n.ICCID,
					RetainPermanently: strings.EqualFold(n.Event, "delete"),
					RetainedOnCard:    true,
				}
				if strings.EqualFold(n.Event, "delete") {
					expected := n
					if archResp, archErr := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
						OperationID:         newDesktopOpID("esim-notif-arch"),
						ReaderName:          readerName,
						SessionGeneration:   inv.SessionGeneration,
						OwnershipGeneration: ownGen,
						EID:                 eid,
						Action:              agentlink.EUICCNotificationArchive,
						Expected:            &expected,
					}); archErr == nil && archResp.Failure == nil && len(archResp.Payload) > 0 {
						sum := sha256.Sum256(archResp.Payload)
						entry.PayloadB64 = base64.StdEncoding.EncodeToString(archResp.Payload)
						entry.PayloadSHA256 = hex.EncodeToString(sum[:])
					}
				}
				if err := store.UpsertNotification(entry); err != nil {
					storeErrs = append(storeErrs, err.Error())
				}
			}
		}
		if archived, listErr := store.ListByEID(eid); listErr == nil {
			state.ArchivedNotifs = archived
		} else {
			for _, svcArch := range inv.ArchivedNotifs {
				state.ArchivedNotifs = append(state.ArchivedNotifs, archiveRecordToDPAPI(svcArch))
			}
			storeErrs = append(storeErrs, "读取本地 DPAPI eSIM 归档失败："+listErr.Error())
		}
		// H9: Reconcile desktop DPAPI replay intents with service replay intents
		// by OperationID so service outcomes update DPAPI AND desktop-only
		// uncertain/unknown intents are exposed in the force-retry recovery UI!
		if deskIntents, dErr := store.ListReplayIntentsByEID(eid); dErr == nil {
			svcByOp := make(map[string]localESIMReplayIntentRecord, len(state.ReplayIntents))
			for _, si := range state.ReplayIntents {
				svcByOp[si.OperationID] = si
			}
			for _, di := range deskIntents {
				if si, hasSvc := svcByOp[di.OperationID]; hasSvc {
					if di.State != si.State || di.Detail != si.Detail {
						di.State = si.State
						di.Detail = si.Detail
						_ = store.UpsertReplayIntent(di)
					}
					continue
				}
				if di.State == "dispatched_uncertain" || di.State == "unknown" {
					detail := strings.TrimSpace(di.Detail)
					if detail == "" {
						detail = "desktop_only_uncertain_intent"
					}
					state.ReplayIntents = append(state.ReplayIntents, localESIMReplayIntentRecord{
						OperationID:    di.OperationID,
						EID:            eid,
						SequenceNumber: di.SequenceNumber,
						PayloadSHA256:  di.PayloadSHA256,
						Address:        di.Receiver,
						State:          di.State,
						Detail:         detail + " (仅桌面端记录，服务未确认受理)",
						CreatedAt:      di.CreatedAt,
						UpdatedAt:      di.UpdatedAt,
					})
				}
			}
		} else {
			storeErrs = append(storeErrs, "读取本地 DPAPI 通知重放记录失败："+dErr.Error())
		}
		if receipts, recErr := store.ListDownloadReceiptsByEID(eid); recErr == nil {
			// H7: Resume status lookup for any persisted non-terminal or
			// poll-interrupted download receipt after reconnect/session refresh.
			for i := range receipts {
				dr := receipts[i]
				if strings.TrimSpace(dr.OperationID) == "" {
					continue
				}
				needsLookup := !isESIMDownloadTerminal(agentlink.EUICCDownloadState(dr.State)) ||
					(dr.State == string(agentlink.EUICCDownloadUncertain) &&
						(dr.Code == "download_status_poll_failed" || dr.Code == "download_cancel_requested" || dr.Code == "download_start_rpc_error"))
				if !needsLookup {
					continue
				}
				pollResp, pollErr := ops.ESIMDownload(ctx, localESIMDownloadRequest{
					OperationID:         dr.OperationID,
					ReaderName:          readerName,
					SessionGeneration:   inv.SessionGeneration,
					OwnershipGeneration: ownGen,
					EID:                 eid,
					Action:              agentlink.EUICCDownloadStatus,
				})
				if pollErr == nil && pollResp.Failure == nil && pollResp.Job != nil {
					dr.State = string(pollResp.Job.State)
					dr.Stage = string(pollResp.Job.Stage)
					dr.Code = pollResp.Job.Code
					if pollResp.Job.Metadata != nil {
						dr.ICCID = pollResp.Job.Metadata.ICCID
						dr.ProfileName = pollResp.Job.Metadata.ProfileName
						dr.ServiceProviderName = pollResp.Job.Metadata.ServiceProviderName
					}
					dr.UpdatedAt = time.Now().UTC()
					if upErr := store.UpsertDownloadReceipt(dr); upErr != nil {
						storeErrs = append(storeErrs, "持久化 eSIM 下载终态回执失败："+upErr.Error())
					} else {
						receipts[i] = dr
					}
					if isESIMDownloadTerminal(pollResp.Job.State) {
						ws.closeDownloadBridge(dr.OperationID)
					}
				}
			}
			state.DownloadReceipts = receipts
		} else {
			storeErrs = append(storeErrs, "读取本地 DPAPI eSIM 下载回执失败："+recErr.Error())
		}
		if len(storeErrs) > 0 {
			state.LastError = storeErrs[0]
		}
	}
	return state, nil
}

// deleteLocalESIMProfile routes physical deletion strictly through the
// service-owned ESIM_FINAL endpoint (POST /v1/local/esim/delete) so pre-list,
// durable intent, ES10c delete, post-refresh readback, and signed payload +
// SHA-256 archiving are atomically enforced by the hardware owner.
func (ws *windowsDesktopWorkspace) deleteLocalESIMProfile(
	ctx context.Context,
	st localESIMState,
	prof agentlink.EUICCProfileFact,
	confirmLast4 string,
) (localESIMDeleteResponse, error) {
	ops := ws.getLocalOps()
	if ops == nil {
		return localESIMDeleteResponse{}, errors.New("本机硬件通道不可用")
	}
	store := ws.getESIMStore()
	if err := store.HealthError(); err != nil {
		return localESIMDeleteResponse{}, fmt.Errorf("本地 DPAPI eSIM 归档库不可读，已 fail-closed 拒绝执行物理删除：%w", err)
	}
	delResp, delErr := ops.DeleteESIMProfile(ctx, localESIMDeleteRequest{
		OperationID:                 newDesktopOpID("esim-del"),
		ReaderName:                  st.ReaderName,
		SessionGeneration:           st.SessionGeneration,
		OwnershipGeneration:         st.OwnershipGeneration,
		EID:                         st.EID,
		ICCID:                       prof.ICCID,
		ConfirmICCID:                prof.ICCID,
		ConfirmLast4:                strings.TrimSpace(confirmLast4),
		ConfirmPermanentDelete:      true,
		ConfirmDeliveryMayBePending: true,
	})
	var persistErrs []error
	for _, arch := range delResp.Archives {
		if err := store.UpsertNotification(archiveRecordToDPAPI(arch)); err != nil {
			persistErrs = append(persistErrs, err)
		}
	}
	if delErr != nil {
		if delResp.NeedsRecover {
			return delResp, fmt.Errorf("物理删除进入待恢复状态 (%s)，请刷新库存并核对删除通知：%w", firstNonEmpty(delResp.Code, "needs_recover"), errors.Join(append([]error{delErr}, persistErrs...)...))
		}
		return delResp, errors.Join(append([]error{delErr}, persistErrs...)...)
	}
	if !delResp.OK || delResp.NeedsRecover {
		return delResp, fmt.Errorf("物理删除未完成通知归档 (%s)，需要恢复核对", firstNonEmpty(delResp.Code, delResp.Operation.Code, "needs_recover"))
	}
	if len(persistErrs) > 0 {
		return delResp, fmt.Errorf("服务端已完成物理删除，但同步本地 DPAPI 归档失败（请核对恢复）：%w", errors.Join(persistErrs...))
	}
	return delResp, nil
}

// recoverPendingLocalESIMDeletion reconciles an interrupted deletion record
// using its original OperationID and current verified session/EID with
// RecoverOnly=true so the service never sends ES10c DELETE (H8).
func (ws *windowsDesktopWorkspace) recoverPendingLocalESIMDeletion(
	ctx context.Context,
	st localESIMState,
	del localESIMDeletionRecord,
) (localESIMDeleteResponse, error) {
	ops := ws.getLocalOps()
	if ops == nil {
		return localESIMDeleteResponse{}, errors.New("本机硬件通道不可用")
	}
	store := ws.getESIMStore()
	if err := store.HealthError(); err != nil {
		return localESIMDeleteResponse{}, fmt.Errorf("本地 DPAPI eSIM 归档库不可读，无法保存恢复结果：%w", err)
	}
	delResp, delErr := ops.DeleteESIMProfile(ctx, localESIMDeleteRequest{
		OperationID:         del.OperationID,
		ReaderName:          st.ReaderName,
		SessionGeneration:   st.SessionGeneration,
		OwnershipGeneration: st.OwnershipGeneration,
		EID:                 firstNonEmpty(del.EID, st.EID),
		ICCID:               del.ICCID,
		RecoverOnly:         true,
	})
	var persistErrs []error
	for _, arch := range delResp.Archives {
		if err := store.UpsertNotification(archiveRecordToDPAPI(arch)); err != nil {
			persistErrs = append(persistErrs, err)
		}
	}
	if delErr != nil {
		return delResp, errors.Join(append([]error{delErr}, persistErrs...)...)
	}
	if len(persistErrs) > 0 {
		return delResp, fmt.Errorf("服务端已完成删除状态核对，但同步本地 DPAPI 归档失败：%w", errors.Join(persistErrs...))
	}
	return delResp, nil
}

func (ws *windowsDesktopWorkspace) downloadLocalESIMProfile(
	ctx context.Context,
	st localESIMState,
	activationCode string,
	confirmationCode string,
	imei string,
	proxyProfile *clientproxy.Profile,
) (agentlink.EUICCDownloadResponse, error) {
	ops := ws.getLocalOps()
	if ops == nil {
		return agentlink.EUICCDownloadResponse{}, errors.New("本机硬件通道不可用")
	}
	parsedCode, err := parseLPAActivationCode(activationCode)
	if err != nil {
		return agentlink.EUICCDownloadResponse{}, err
	}
	store := ws.getESIMStore()
	if err := store.HealthError(); err != nil {
		return agentlink.EUICCDownloadResponse{}, fmt.Errorf("本地 DPAPI eSIM 存储不可读，已 fail-closed 拒绝启动下载：%w", err)
	}
	// H7: Delegate SM-DP+ proxy bridge lifetime to the hardware owner
	// (Windows service or standalone owner) via ProxyProfile so quitting the
	// desktop GUI never severs the proxy under an accepted SM-DP+ download!
	opID := newDesktopOpID("esim-dl")

	now := time.Now().UTC()
	receipt := localESIMDownloadReceipt{
		OperationID: opID,
		ReaderName:  st.ReaderName,
		EID:         st.EID,
		SMDPAddress: parsedCode.SMDPAddress,
		State:       string(agentlink.EUICCDownloadQueued),
		Stage:       string(agentlink.EUICCDownloadStageQueued),
		StartedAt:   now,
		UpdatedAt:   now,
	}
	if err := store.UpsertDownloadReceipt(receipt); err != nil {
		return agentlink.EUICCDownloadResponse{}, fmt.Errorf("持久化 eSIM 下载意图失败（已拒绝启动下载）：%w", err)
	}
	saveReceiptFromJob := func(job *agentlink.EUICCDownloadJob, fallbackState, fallbackCode string) error {
		if job != nil {
			receipt.State = string(job.State)
			receipt.Stage = string(job.Stage)
			receipt.Code = job.Code
			if job.Metadata != nil {
				receipt.ICCID = job.Metadata.ICCID
				receipt.ProfileName = job.Metadata.ProfileName
				receipt.ServiceProviderName = job.Metadata.ServiceProviderName
			}
		} else {
			receipt.State = fallbackState
			receipt.Code = fallbackCode
		}
		receipt.UpdatedAt = time.Now().UTC()
		return store.UpsertDownloadReceipt(receipt)
	}

	rawProxyProfile, marshalErr := marshalESIMProxyProfile(proxyProfile)
	if marshalErr != nil {
		return agentlink.EUICCDownloadResponse{}, marshalErr
	}
	dlResp, dlErr := ops.ESIMDownload(ctx, localESIMDownloadRequest{
		OperationID:         opID,
		ReaderName:          st.ReaderName,
		SessionGeneration:   st.SessionGeneration,
		OwnershipGeneration: st.OwnershipGeneration,
		EID:                 st.EID,
		Action:              agentlink.EUICCDownloadStart,
		ActivationCode:      strings.TrimSpace(activationCode),
		ConfirmationCode:    strings.TrimSpace(confirmationCode),
		IMEI:                strings.TrimSpace(imei),
		ProxyProfile:        rawProxyProfile,
	})
	if dlErr != nil {
		// H7: Start RPC failed ambiguously; keep proxy bridge open and reconcile in background!
		_ = saveReceiptFromJob(dlResp.Job, string(agentlink.EUICCDownloadUncertain), "download_start_rpc_error")
		ws.reconcileBackgroundESIMDownload(opID, st.ReaderName, st.EID, st.OwnershipGeneration, false)
		return dlResp, dlErr
	}
	if dlResp.Failure != nil {
		ws.closeDownloadBridge(opID)
		_ = saveReceiptFromJob(dlResp.Job, string(agentlink.EUICCDownloadFailed), firstNonEmpty(dlResp.Failure.Code, dlResp.Failure.Kind, "download_start_failed"))
		return dlResp, fmt.Errorf("eSIM 下载启动失败（%s）", firstNonEmpty(dlResp.Failure.Code, dlResp.Failure.Kind, "download_start_failed"))
	}
	const maxTransientPollFailures = 5
	consecutivePollErrs := 0
	defer func() {
		ws.mu.Lock()
		if ws.activeLocalESIMDownloadOp == opID {
			ws.activeLocalESIMDownloadOp = ""
			ws.activeLocalESIMDownloadStage = ""
		}
		ws.mu.Unlock()
	}()
	for dlResp.Job != nil && !isESIMDownloadTerminal(dlResp.Job.State) {
		ws.mu.Lock()
		ws.activeLocalESIMDownloadOp = opID
		ws.activeLocalESIMDownloadStage = string(dlResp.Job.Stage)
		ws.mu.Unlock()
		ws.setESIMStatus(fmt.Sprintf("正在下载 eSIM Profile（状态：%s · 阶段：%s）…", dlResp.Job.State, dlResp.Job.Stage))
		ws.scheduleRender()
		select {
		case <-ctx.Done():
			cancelCtx, cancelFn := context.WithTimeout(context.Background(), 5*time.Second)
			cancelResp, cancelErr := ops.ESIMDownload(cancelCtx, localESIMDownloadRequest{
				OperationID:         opID,
				ReaderName:          st.ReaderName,
				OwnershipGeneration: st.OwnershipGeneration,
				EID:                 st.EID,
				Action:              agentlink.EUICCDownloadCancel,
			})
			cancelFn()
			_ = saveReceiptFromJob(cancelResp.Job, string(agentlink.EUICCDownloadUncertain), "download_cancel_requested")
			if cancelErr == nil && cancelResp.Failure == nil && cancelResp.Job != nil && isESIMDownloadTerminal(cancelResp.Job.State) {
				ws.closeDownloadBridge(opID)
			} else {
				// H7: Keep proxy bridge alive until cancellation or terminal completion is acknowledged!
				ws.reconcileBackgroundESIMDownload(opID, st.ReaderName, st.EID, st.OwnershipGeneration, true)
			}
			return dlResp, ctx.Err()
		case <-time.After(time.Second):
		}
		pollResp, pollErr := ops.ESIMDownload(ctx, localESIMDownloadRequest{
			OperationID:         opID,
			ReaderName:          st.ReaderName,
			SessionGeneration:   st.SessionGeneration,
			OwnershipGeneration: st.OwnershipGeneration,
			EID:                 st.EID,
			Action:              agentlink.EUICCDownloadStatus,
		})
		if pollErr != nil || pollResp.Failure != nil {
			// H7: Retry transient polling errors; if status channel remains down,
			// hand off proxy bridge lifetime to background reconciliation instead
			// of tearing down the proxy under a live SM-DP+ download!
			consecutivePollErrs++
			if consecutivePollErrs < maxTransientPollFailures {
				continue
			}
			_ = saveReceiptFromJob(dlResp.Job, string(agentlink.EUICCDownloadUncertain), "download_status_poll_failed")
			ws.reconcileBackgroundESIMDownload(opID, st.ReaderName, st.EID, st.OwnershipGeneration, false)
			if pollErr != nil {
				return pollResp, pollErr
			}
			return pollResp, fmt.Errorf("eSIM 下载状态查询失败（%s）", firstNonEmpty(pollResp.Failure.Code, pollResp.Failure.Kind, "download_status_failed"))
		}
		consecutivePollErrs = 0
		dlResp = pollResp
	}
	ws.closeDownloadBridge(opID)
	receiptErr := saveReceiptFromJob(dlResp.Job, string(agentlink.EUICCDownloadCompleted), "")
	if dlResp.Job != nil && dlResp.Job.State != agentlink.EUICCDownloadCompleted {
		return dlResp, errors.Join(fmt.Errorf("eSIM 下载未成功（状态：%s · 代码：%s）", dlResp.Job.State, firstNonEmpty(dlResp.Job.Code, "unknown")), receiptErr)
	}
	if receiptErr != nil {
		return dlResp, fmt.Errorf("eSIM Profile 下载已完成，但保存本地下载回执失败：%w", receiptErr)
	}
	return dlResp, nil
}

func (ws *windowsDesktopWorkspace) replayLocalESIMNotification(
	ctx context.Context,
	st localESIMState,
	notif localESIMArchivedNotification,
	proxyProfile *clientproxy.Profile,
) (agentlink.EUICCNotificationResponse, error) {
	return ws.replayLocalESIMNotificationWithOptions(ctx, st, notif, proxyProfile, "", false)
}

func (ws *windowsDesktopWorkspace) replayLocalESIMNotificationWithOptions(
	ctx context.Context,
	st localESIMState,
	notif localESIMArchivedNotification,
	proxyProfile *clientproxy.Profile,
	existingOpID string,
	forceRetryUncertain bool,
) (agentlink.EUICCNotificationResponse, error) {
	ops := ws.getLocalOps()
	if ops == nil {
		return agentlink.EUICCNotificationResponse{}, errors.New("本机硬件通道不可用")
	}
	store := ws.getESIMStore()
	if err := store.HealthError(); err != nil {
		return agentlink.EUICCNotificationResponse{}, fmt.Errorf("本地 DPAPI eSIM 归档库不可读，已 fail-closed 拒绝重放通知：%w", err)
	}
	proxySpec, closeBridge, err := startESIMProxyBridge(ctx, proxyProfile)
	if err != nil {
		return agentlink.EUICCNotificationResponse{}, err
	}
	defer closeBridge()

	opID := strings.TrimSpace(existingOpID)
	if opID == "" {
		opID = newDesktopOpID("esim-replay")
	}
	expected := &agentlink.EUICCNotificationEntry{
		SequenceNumber: notif.SeqNumber,
		Event:          notif.Operation,
		Address:        notif.Address,
		ICCID:          notif.ICCID,
	}

	payloadB64 := strings.TrimSpace(notif.PayloadB64)
	payloadSHA := strings.TrimSpace(notif.PayloadSHA256)
	if payloadB64 == "" || payloadSHA == "" {
		archResp, archErr := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
			OperationID:         newDesktopOpID("esim-replay-arch"),
			ReaderName:          st.ReaderName,
			SessionGeneration:   st.SessionGeneration,
			OwnershipGeneration: st.OwnershipGeneration,
			EID:                 st.EID,
			Action:              agentlink.EUICCNotificationArchive,
			Expected:            expected,
		})
		if archErr != nil || archResp.Failure != nil || len(archResp.Payload) == 0 {
			return archResp, fmt.Errorf("无法读取或归档签名通知载荷，已拒绝无哈希验证的重放：%v", archErr)
		}
		sum := sha256.Sum256(archResp.Payload)
		computedSHA := hex.EncodeToString(sum[:])
		if payloadSHA != "" && !strings.EqualFold(payloadSHA, computedSHA) {
			return archResp, errors.New("通知签名载荷 SHA-256 与归档记录不一致，已拒绝重放")
		}
		payloadB64 = base64.StdEncoding.EncodeToString(archResp.Payload)
		payloadSHA = computedSHA
		notif.PayloadB64 = payloadB64
		notif.PayloadSHA256 = payloadSHA
		if saveErr := store.UpsertNotification(notif); saveErr != nil {
			return archResp, fmt.Errorf("持久化签名通知载荷失败（已拒绝重放）：%w", saveErr)
		}
	} else {
		rawBytes, decErr := base64.StdEncoding.DecodeString(payloadB64)
		if decErr != nil || len(rawBytes) == 0 {
			return agentlink.EUICCNotificationResponse{}, errors.New("本地归档的签名通知载荷损坏，已拒绝重放")
		}
		sum := sha256.Sum256(rawBytes)
		computedSHA := hex.EncodeToString(sum[:])
		if !strings.EqualFold(payloadSHA, computedSHA) {
			return agentlink.EUICCNotificationResponse{}, errors.New("本地归档的签名通知 SHA-256 校验失败，已拒绝重放")
		}
	}

	// H9: Refuse ordinary replay when an unresolved attempt already exists in
	// either the hardware owner state or local DPAPI journal; require explicit
	// operator-confirmed force retry instead of minting a fresh OperationID.
	if !forceRetryUncertain {
		for _, ri := range st.ReplayIntents {
			if ri.SequenceNumber != notif.SeqNumber {
				continue
			}
			if ri.State != "dispatched_uncertain" && ri.State != "unknown" {
				continue
			}
			if payloadSHA != "" && ri.PayloadSHA256 != "" && !strings.EqualFold(ri.PayloadSHA256, payloadSHA) {
				continue
			}
			if notif.Address != "" && ri.Address != "" && !strings.EqualFold(ri.Address, notif.Address) {
				continue
			}
			return agentlink.EUICCNotificationResponse{}, fmt.Errorf("通知 #%d 存在未确认重放 (%s)，请使用“强制重试未确认重放”", notif.SeqNumber, ri.OperationID)
		}
		if store.HasUnresolvedReplayIntent(st.EID, notif.SeqNumber, payloadSHA, notif.Address) {
			return agentlink.EUICCNotificationResponse{}, fmt.Errorf("通知 #%d 在本地归档存在未确认重放，请先刷新库存并显式确认强制重试", notif.SeqNumber)
		}
	}

	// H9: Persist durable replay intent BEFORE network dispatch so a crash
	// after SM-DP+ acknowledgement still leaves a recoverable audit trail.
	intent := localESIMReplayIntent{
		OperationID:    opID,
		EID:            st.EID,
		SequenceNumber: notif.SeqNumber,
		PayloadSHA256:  payloadSHA,
		Receiver:       notif.Address,
		State:          "dispatched_uncertain",
		CreatedAt:      time.Now().UTC(),
	}
	if err := store.UpsertReplayIntent(intent); err != nil {
		return agentlink.EUICCNotificationResponse{}, fmt.Errorf("持久化通知重放意图失败（已拒绝发送）：%w", err)
	}

	replayResp, replayErr := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
		OperationID:           opID,
		ReaderName:            st.ReaderName,
		SessionGeneration:     st.SessionGeneration,
		OwnershipGeneration:   st.OwnershipGeneration,
		EID:                   st.EID,
		Action:                agentlink.EUICCNotificationReplay,
		Expected:              expected,
		PayloadB64:            payloadB64,
		ConfirmReplay:         true,
		ConfirmSequenceNumber: notif.SeqNumber,
		ExpectedPayloadSHA256: payloadSHA,
		ForceRetryUncertain:   forceRetryUncertain,
		Proxy:                 proxySpec,
	})
	outcome := "acknowledged"
	detail := ""
	preDispatchRejected := false
	if replayErr != nil || replayResp.Failure != nil || !replayResp.Acknowledged {
		outcome = "failed"
		if replayErr != nil {
			detail = replayErr.Error()
		} else if replayResp.Failure != nil {
			detail = replayResp.Failure.Code
		} else {
			detail = "notification_replay_unacknowledged"
		}
		// H9: Distinguish authoritative pre-dispatch rejection from the hardware
		// owner (proving SM-DP+ was NEVER contacted for this opID) vs ambiguous
		// transport/network errors or post-dispatch receipt failures that MUST
		// remain unknown until explicitly retried!
		if rejCode, isPreReject := isAuthoritativePreDispatchReplayReject(replayErr); isPreReject {
			preDispatchRejected = true
			detail = rejCode
		}
		if preDispatchRejected {
			outcome = "rejected_pre_dispatch"
		} else if (replayResp.Failure != nil && strings.Contains(replayResp.Failure.Code, "unknown")) || replayErr != nil {
			outcome = "unknown"
		}
	}
	intent.State = outcome
	intent.Detail = detail
	intentSaveErr := store.UpsertReplayIntent(intent)
	// Record immutable audit receipt referencing exact sequence number AND payload SHA-256;
	// skip appending a synthetic receipt when the request was rejected pre-dispatch.
	var receiptSaveErr error
	if !preDispatchRejected {
		receiptSaveErr = store.AppendReplayReceipt(st.EID, notif.SeqNumber, localESIMReplayReceipt{
			OperationID:    opID,
			SequenceNumber: notif.SeqNumber,
			PayloadSHA256:  payloadSHA,
			ReplayedAt:     time.Now().UTC(),
			Outcome:        outcome,
			Detail:         detail,
		})
	}
	if replayErr == nil && replayResp.Failure != nil {
		replayErr = errors.New(firstNonEmpty(replayResp.Failure.Code, "notification_replay_failed"))
	}
	if replayErr == nil && !replayResp.Acknowledged {
		replayErr = errors.New("通知重放未获得接收方确认 (Acknowledged=false)")
	}
	if persistErr := errors.Join(intentSaveErr, receiptSaveErr); persistErr != nil {
		if replayErr != nil {
			return replayResp, errors.Join(replayErr, fmt.Errorf("保存重放回执失败：%w", persistErr))
		}
		return replayResp, fmt.Errorf("通知已重放但持久化本地审计回执失败：%w", persistErr)
	}
	return replayResp, replayErr
}

// isAuthoritativePreDispatchReplayReject returns true ONLY when replayErr
// carries the explicit PreDispatchRejected outcome emitted by the local
// hardware owner before SM-DP+ dispatch could execute (H9). Post-dispatch
// failures (such as esim_replay_receipt_persist_failed) and raw pipe/network
// errors leave PreDispatchRejected=false so they remain unknown and preserve
// duplicate confirmation.
func isAuthoritativePreDispatchReplayReject(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var apiErr *coreAPIError
	if errors.As(err, &apiErr) && apiErr != nil && apiErr.PreDispatchRejected {
		return firstNonEmpty(strings.TrimSpace(apiErr.Code), "pre_dispatch_rejected"), true
	}
	return "", false
}
