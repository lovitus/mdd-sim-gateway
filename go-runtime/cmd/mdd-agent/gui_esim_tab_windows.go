//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
)

func (ws *windowsDesktopWorkspace) initESIMWidgets() {
	ws.esimReaderSelect = widget.NewSelect([]string{"暂无本机读卡器"}, func(selected string) {
		if ws.suppressESIMSelect.Load() {
			return
		}
		ws.mu.Lock()
		readerName := ws.esimReaderByLabel[selected]
		if ws.selectedESIMReader != readerName {
			ws.selectedESIMEID = ""
		}
		ws.selectedESIMReader = readerName
		ws.mu.Unlock()
		if readerName != "" {
			ws.refreshESIMInventoryAsync(readerName, false)
		}
	})
	ws.esimReaderByLabel = make(map[string]string)
	ws.esimElementByLabel = make(map[string]string)
	ws.esimElementSelect = widget.NewSelect([]string{"默认安全单元"}, func(selected string) {
		if ws.suppressESIMSelect.Load() {
			return
		}
		ws.mu.Lock()
		eid := ws.esimElementByLabel[selected]
		readerName := ws.selectedESIMReader
		ws.selectedESIMEID = eid
		ws.mu.Unlock()
		if readerName != "" && eid != "" {
			ws.refreshESIMInventoryAsync(readerName, false)
		}
	})
	ws.esimElementSelect.Hide()
	ws.esimSummaryLabel = guiStatus("请选择处于「本机独占 Local」模式的读卡器以管理 eSIM", widget.MediumImportance)
	ws.esimModeActionBox = container.NewHBox()
	ws.esimProfilesBox = container.NewVBox(guiLabel("暂无已读取的本机 eSIM Profile", false))
	ws.esimNotifsBox = container.NewVBox(guiLabel("暂无保留的 eSIM 通知记录", false))
	ws.esimStatusLabel = guiLabel("", false)
	ws.esimRefreshBtn = widget.NewButtonWithIcon("刷新 eSIM 库存", theme.ViewRefreshIcon(), func() {
		ws.mu.Lock()
		reader := ws.selectedESIMReader
		ws.mu.Unlock()
		if reader != "" {
			ws.refreshESIMInventoryAsync(reader, true)
		}
	})
	ws.esimDownloadBtn = widget.NewButtonWithIcon("+ 下载 eSIM Profile", theme.DownloadIcon(), ws.showESIMDownloadModal)
	ws.esimDownloadBtn.Importance = widget.HighImportance
}

func (ws *windowsDesktopWorkspace) buildESIMTab() fyne.CanvasObject {
	return container.NewVScroll(container.NewVBox(
		guiLabel("本机 eSIM 离线管理 (LPAd / ES10)", true),
		widget.NewForm(
			widget.NewFormItem("本机读卡器", ws.esimReaderSelect),
			widget.NewFormItem("eUICC 安全单元", ws.esimElementSelect),
		),
		ws.esimSummaryLabel,
		container.NewHBox(ws.esimRefreshBtn, ws.esimDownloadBtn),
		ws.esimModeActionBox,
		ws.esimStatusLabel,
		widget.NewSeparator(),
		guiLabel("已安装 eSIM Profiles", true),
		ws.esimProfilesBox,
		widget.NewSeparator(),
		guiLabel("保留通知与手动重放审计 (ESIM_FINAL：删除通知永久保留)", true),
		ws.esimNotifsBox,
	))
}

func (ws *windowsDesktopWorkspace) renderESIMTab(ls *localStatusResponse) {
	if ws == nil || ws.esimReaderSelect == nil {
		return
	}
	ws.suppressESIMSelect.Store(true)
	defer ws.suppressESIMSelect.Store(false)

	opts := []string{}
	byLabel := make(map[string]string)
	readerByName := make(map[string]localReaderStatus)
	ws.mu.Lock()
	curReader := ws.selectedESIMReader
	curEID := ws.selectedESIMEID
	esimSt := ws.esimState
	esimLoading := ws.esimLoading
	ws.mu.Unlock()

	selectedLabel := ""
	if ls != nil {
		for _, r := range ls.Readers {
			readerByName[r.ReaderName] = r
			modeTag := "[共享给 Core]"
			if r.SharingMode == readerModeLocal {
				modeTag = "[本机独占 Local]"
			} else if r.SharingMode == "quarantined" {
				modeTag = "[模式隔离]"
			}
			lbl := fmt.Sprintf("%s %s", r.ReaderName, modeTag)
			opts = append(opts, lbl)
			byLabel[lbl] = r.ReaderName
			if r.ReaderName == curReader {
				selectedLabel = lbl
			}
		}
	}
	if len(opts) == 0 {
		opts = []string{"暂无本机读卡器"}
		selectedLabel = opts[0]
		curReader = ""
	} else if selectedLabel == "" {
		// Prefer a reader already in local mode if available.
		selectedLabel = opts[0]
		for _, lbl := range opts {
			rn := byLabel[lbl]
			if readerByName[rn].SharingMode == readerModeLocal {
				selectedLabel = lbl
				break
			}
		}
		curReader = byLabel[selectedLabel]
		ws.mu.Lock()
		ws.selectedESIMReader = curReader
		ws.mu.Unlock()
	}

	ws.mu.Lock()
	ws.esimReaderByLabel = byLabel
	ws.mu.Unlock()

	if !equalStringSlices(ws.esimReaderSelect.Options, opts) {
		ws.esimReaderSelect.Options = opts
		ws.esimReaderSelect.Refresh()
	}
	if ws.esimReaderSelect.Selected != selectedLabel {
		ws.esimReaderSelect.SetSelected(selectedLabel)
	}

	rInfo, hasReader := readerByName[curReader]
	ws.esimModeActionBox.Objects = nil
	if !hasReader {
		ws.esimSummaryLabel.Importance = widget.MediumImportance
		ws.esimSummaryLabel.SetText("未检测到本机 PC/SC 读卡器")
		ws.esimRefreshBtn.Disable()
		ws.esimDownloadBtn.Disable()
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("插入支持 eUICC 的读卡器后可在此离线管理 eSIM", false)}
		ws.esimNotifsBox.Objects = []fyne.CanvasObject{guiLabel("暂无通知记录", false)}
		ws.esimModeActionBox.Refresh()
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	if rInfo.SharingMode != readerModeLocal {
		ws.esimSummaryLabel.Importance = widget.WarningImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("读卡器 %s 当前为「共享给 Core」模式；本地 eSIM 操作要求先切换为「本机独占 Local」以避免双主冲突。", rInfo.ReaderName))
		ws.esimRefreshBtn.Disable()
		ws.esimDownloadBtn.Disable()
		switchBtn := widget.NewButtonWithIcon("切换为本机独占 (Local)", theme.MediaPlayIcon(), func() {
			ws.requestSwitchReaderMode(rInfo, readerModeLocal)
		})
		switchBtn.Importance = widget.HighImportance
		ws.esimModeActionBox.Objects = []fyne.CanvasObject{switchBtn}
		ws.esimModeActionBox.Refresh()
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("切换为本机独占模式后即可离线管理 eSIM Profile 与通知", false)}
		ws.esimNotifsBox.Objects = []fyne.CanvasObject{guiLabel("等待切换至本机独占模式", false)}
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	ws.esimRefreshBtn.Enable()
	if esimLoading {
		ws.esimDownloadBtn.Disable()
	} else {
		ws.esimDownloadBtn.Enable()
	}
	backSharedBtn := widget.NewButton("恢复共享给 Core", func() {
		ws.requestSwitchReaderMode(rInfo, readerModeShared)
	})
	ws.esimModeActionBox.Objects = []fyne.CanvasObject{backSharedBtn}
	ws.esimModeActionBox.Refresh()

	if esimSt == nil || esimSt.ReaderName != curReader {
		ws.esimSummaryLabel.Importance = widget.MediumImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("读卡器 %s 已就绪（本机独占 Local）；点击「刷新 eSIM 库存」读取 eUICC 信息。", curReader))
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("尚未加载库存", false)}
		ws.esimNotifsBox.Objects = []fyne.CanvasObject{guiLabel("尚未加载通知", false)}
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	if esimSt.EUICC == nil || esimSt.EID == "" {
		if ws.esimElementSelect != nil {
			ws.esimElementSelect.Hide()
		}
		ws.esimSummaryLabel.Importance = widget.WarningImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("读卡器 %s 当前卡片未识别为 eUICC（CardID: %s）", curReader, guiPresent(esimSt.CardID)))
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("该卡不是可管理的 eUICC（可能为普通实体 SIM 卡）", false)}
		ws.esimNotifsBox.Objects = []fyne.CanvasObject{guiLabel("无 eUICC 通知", false)}
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	// M3: Expose explicit EID/slot selection when multiple ISD-R secure elements exist.
	if ws.esimElementSelect != nil {
		if len(esimSt.SecureElements) > 1 {
			seOpts := make([]string, 0, len(esimSt.SecureElements))
			seMap := make(map[string]string, len(esimSt.SecureElements))
			selSELabel := ""
			for i, slot := range esimSt.SecureElements {
				slotLabel := firstNonEmpty(slot.Label, slot.SlotID, fmt.Sprintf("SE%d", i+1))
				lbl := fmt.Sprintf("%s · EID %s", slotLabel, middleRedactedICCID(slot.EUICC.EID))
				seOpts = append(seOpts, lbl)
				seMap[lbl] = slot.EUICC.EID
				if strings.EqualFold(slot.EUICC.EID, esimSt.EID) {
					selSELabel = lbl
				}
			}
			if selSELabel == "" && len(seOpts) > 0 {
				selSELabel = seOpts[0]
			}
			ws.mu.Lock()
			ws.esimElementByLabel = seMap
			if !esimLoading && ws.selectedESIMEID == "" {
				ws.selectedESIMEID = esimSt.EID
			}
			if curEID != "" {
				for lbl, eid := range seMap {
					if strings.EqualFold(eid, curEID) {
						selSELabel = lbl
						break
					}
				}
			}
			ws.mu.Unlock()
			if !equalStringSlices(ws.esimElementSelect.Options, seOpts) {
				ws.esimElementSelect.Options = seOpts
				ws.esimElementSelect.Refresh()
			}
			if ws.esimElementSelect.Selected != selSELabel {
				ws.esimElementSelect.SetSelected(selSELabel)
			}
			ws.esimElementSelect.Show()
		} else {
			ws.esimElementSelect.Hide()
		}
	}

	freeMem := "-"
	if esimSt.EUICC.Info != nil && esimSt.EUICC.Info.MemoryAvailable {
		freeMem = fmt.Sprintf("%d KB", esimSt.EUICC.Info.FreeNVMBytes/1024)
	}
	ws.esimSummaryLabel.Importance = widget.SuccessImportance
	ws.esimSummaryLabel.SetText(fmt.Sprintf("eUICC EID: %s · 剩余内存: %s · Profiles: %d · 通知: %d",
		middleRedactedICCID(esimSt.EID), freeMem, len(esimSt.EUICC.Profiles), len(esimSt.ArchivedNotifs)))

	// Render Unresolved Pending Deletions (H8) + Installed Profiles.
	profObjs := []fyne.CanvasObject{}
	for _, d := range esimSt.Deletions {
		unresolved := d.State == "pending" || d.State == "unknown" || (d.State != "not_deleted_observed" && len(d.Notifications) == 0)
		if !unresolved {
			continue
		}
		delCopy := d
		stCopy := *esimSt
		recBtn := widget.NewButton("恢复并核对删除状态", func() {
			ws.setESIMStatus(fmt.Sprintf("正在核对中断删除操作 %s 的卡内状态与删除通知…", delCopy.OperationID))
			ws.launchBG(func(baseCtx context.Context) {
				ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
				defer cancel()
				err := ws.withPausedLocalVoWiFi(ctx, stCopy.ReaderName, func(opCtx context.Context) error {
					_, recErr := ws.recoverPendingLocalESIMDeletion(opCtx, stCopy, delCopy)
					return recErr
				})
				if err != nil {
					ws.setESIMStatus("恢复删除状态失败：" + err.Error())
				} else {
					ws.setESIMStatus("已完成中断删除状态核对与通知归档，正在刷新库存…")
				}
				ws.refreshESIMInventoryAsync(stCopy.ReaderName, true)
			})
		})
		recBtn.Importance = widget.WarningImportance
		if esimLoading {
			recBtn.Disable()
		}
		profObjs = append(profObjs, container.NewVBox(
			guiStatus(fmt.Sprintf("待恢复物理删除 (%s) · ICCID: %s · 状态: %s (%s)",
				delCopy.OperationID, middleRedactedICCID(delCopy.ICCID), delCopy.State, guiPresent(delCopy.Code)), widget.DangerImportance),
			container.NewHBox(recBtn),
			widget.NewSeparator(),
		))
	}
	for _, p := range esimSt.EUICC.Profiles {
		prof := p
		stCopy := *esimSt
		stateText := "已停用"
		if prof.State == agentlink.EUICCProfileEnabled {
			stateText = "已启用"
		}
		title := fmt.Sprintf("%s · %s [%s]", firstNonEmpty(prof.Nickname, prof.ServiceProviderName, prof.ProfileName, "eSIM Profile"), middleRedactedICCID(prof.ICCID), stateText)
		sub := fmt.Sprintf("运营商: %s · ICCID: %s", guiPresent(prof.ServiceProviderName), middleRedactedICCID(prof.ICCID))

		var actions []fyne.CanvasObject
		if prof.State == agentlink.EUICCProfileEnabled {
			disBtn := widget.NewButton("停用", func() {
				ws.runESIMMutation(stCopy, prof, agentlink.EUICCProfileDisable, "")
			})
			if esimLoading {
				disBtn.Disable()
			}
			actions = append(actions, disBtn)
		} else {
			enBtn := widget.NewButton("启用", func() {
				ws.runESIMMutation(stCopy, prof, agentlink.EUICCProfileEnable, "")
			})
			enBtn.Importance = widget.HighImportance
			if esimLoading {
				enBtn.Disable()
			}
			actions = append(actions, enBtn)
		}
		nickBtn := widget.NewButton("改昵称", func() {
			ws.showESIMNicknameModal(stCopy, prof)
		})
		delBtn := widget.NewButton("物理删除", func() {
			ws.showESIMPhysicalDeleteModal(stCopy, prof)
		})
		delBtn.Importance = widget.DangerImportance
		if esimLoading {
			nickBtn.Disable()
			delBtn.Disable()
		}
		actions = append(actions, nickBtn, delBtn)

		profObjs = append(profObjs, container.NewVBox(
			guiLabel(title, true),
			guiLabel(sub, false),
			container.NewHBox(actions...),
			widget.NewSeparator(),
		))
	}
	if len(profObjs) == 0 {
		profObjs = append(profObjs, guiLabel("当前 eUICC 上没有已安装的 Profile", false))
	}
	ws.esimProfilesBox.Objects = profObjs
	ws.esimProfilesBox.Refresh()

	// Render Retained Notifications & Replay Receipts.
	notifObjs := []fyne.CanvasObject{}
	for _, n := range esimSt.ArchivedNotifs {
		notif := n
		stCopy := *esimSt
		retainTag := ""
		if notif.RetainPermanently {
			retainTag = " [永久保留]"
		}
		shaShort := "-"
		if len(notif.PayloadSHA256) >= 12 {
			shaShort = notif.PayloadSHA256[:12]
		} else if notif.PayloadSHA256 != "" {
			shaShort = notif.PayloadSHA256
		}
		header := fmt.Sprintf("#%d · %s · %s%s", notif.SeqNumber, strings.ToUpper(notif.Operation), notif.Address, retainTag)
		meta := fmt.Sprintf("ICCID: %s · SHA256: %s · 卡内保留: %t · 重放次数: %d", middleRedactedICCID(notif.ICCID), shaShort, notif.RetainedOnCard, len(notif.ReplayReceipts))
		box := container.NewVBox(
			guiLabel(header, true),
			guiLabel(meta, false),
		)
		for _, rec := range notif.ReplayReceipts {
			recSHA := rec.PayloadSHA256
			if len(recSHA) > 12 {
				recSHA = recSHA[:12]
			}
			box.Add(guiLabel(fmt.Sprintf("  ↳ 重放回执 %s · #%d · %s · %s · sha:%s (%s)",
				rec.ReplayedAt.Local().Format("01-02 15:04:05"), rec.SequenceNumber, rec.OperationID, rec.Outcome, guiPresent(recSHA), guiPresent(rec.Detail)), false))
		}
		unresolvedReplayForSeq := false
		for _, ri := range esimSt.ReplayIntents {
			if ri.SequenceNumber == notif.SeqNumber && (ri.State == "dispatched_uncertain" || ri.State == "unknown") {
				unresolvedReplayForSeq = true
				break
			}
		}
		replayLabel := "手动重放通知"
		if unresolvedReplayForSeq {
			replayLabel = "存在未确认重放（请使用下方强制重试）"
		}
		replayBtn := widget.NewButton(replayLabel, func() {
			ws.showESIMReplayConfirmModal(stCopy, notif)
		})
		replayBtn.Importance = widget.WarningImportance
		if esimLoading || unresolvedReplayForSeq {
			replayBtn.Disable()
		}
		box.Add(container.NewHBox(replayBtn))
		box.Add(widget.NewSeparator())
		notifObjs = append(notifObjs, box)
	}
	// H9: Expose unresolved service-persisted replay intents with explicit
	// operator-confirmed force-retry rather than silently re-dispatching.
	for _, ri := range esimSt.ReplayIntents {
		if ri.State != "dispatched_uncertain" && ri.State != "unknown" {
			continue
		}
		intentCopy := ri
		stCopy := *esimSt
		var matchedNotif *localESIMArchivedNotification
		for i := range esimSt.ArchivedNotifs {
			if esimSt.ArchivedNotifs[i].SeqNumber == intentCopy.SequenceNumber {
				cp := esimSt.ArchivedNotifs[i]
				matchedNotif = &cp
				break
			}
		}
		forceBtn := widget.NewButton("强制重试未确认重放", func() {
			if matchedNotif == nil {
				ws.setESIMStatus(fmt.Sprintf("未在本地归档中找到 #%d 通知，请先刷新库存", intentCopy.SequenceNumber))
				return
			}
			ws.showESIMForceReplayConfirmModal(stCopy, *matchedNotif, intentCopy)
		})
		forceBtn.Importance = widget.DangerImportance
		if esimLoading || matchedNotif == nil {
			forceBtn.Disable()
		}
		notifObjs = append(notifObjs, container.NewVBox(
			guiStatus(fmt.Sprintf("未确认通知重放 (%s) · #%d · 状态:%s (%s) — 可能已被 SM-DP+ 接收",
				intentCopy.OperationID, intentCopy.SequenceNumber, intentCopy.State, guiPresent(intentCopy.Detail)), widget.DangerImportance),
			container.NewHBox(forceBtn),
			widget.NewSeparator(),
		))
	}
	if len(notifObjs) == 0 {
		notifObjs = append(notifObjs, guiLabel("暂无卡内或本地归档的 eSIM 通知", false))
	}
	// H7: Display persisted eSIM download receipts alongside retained notifications.
	if len(esimSt.DownloadReceipts) > 0 {
		notifObjs = append(notifObjs, widget.NewSeparator(), guiLabel("最近 eSIM 下载回执 (DPAPI 持久化)", true))
		limit := len(esimSt.DownloadReceipts)
		if limit > 8 {
			limit = 8
		}
		for i := 0; i < limit; i++ {
			dr := esimSt.DownloadReceipts[i]
			notifObjs = append(notifObjs, guiLabel(fmt.Sprintf("  • %s · %s · 状态:%s (%s) · ICCID:%s · %s",
				dr.UpdatedAt.Local().Format("01-02 15:04:05"), dr.OperationID, dr.State, firstNonEmpty(dr.Code, dr.Stage, "-"),
				middleRedactedICCID(guiPresent(dr.ICCID)), firstNonEmpty(dr.ProfileName, dr.SMDPAddress, "-")), false))
		}
	}
	ws.esimNotifsBox.Objects = notifObjs
	ws.esimNotifsBox.Refresh()
}

func (ws *windowsDesktopWorkspace) setESIMStatus(msg string) {
	doFyneUI(func() {
		if ws.closed.Load() || ws.esimStatusLabel == nil {
			return
		}
		ws.esimStatusLabel.SetText(msg)
	})
}

func (ws *windowsDesktopWorkspace) refreshESIMInventoryAsync(readerName string, refresh bool) {
	reqReader := strings.TrimSpace(readerName)
	if reqReader == "" {
		return
	}
	ws.mu.Lock()
	// M3: Ignore background refreshes triggered for an unselected reader before
	// mutating the active sequence or esimLoading state!
	if ws.selectedESIMReader != "" && ws.selectedESIMReader != reqReader {
		ws.mu.Unlock()
		return
	}
	ws.esimReqSeq++
	reqSeq := ws.esimReqSeq
	reqEID := ""
	if ws.selectedESIMReader == reqReader {
		reqEID = strings.TrimSpace(ws.selectedESIMEID)
	}
	ws.esimLoading = true
	ws.mu.Unlock()
	ws.setESIMStatus("正在读取本机 eUICC 库存与通知…")
	ws.scheduleRender()
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		st, err := ws.loadLocalESIMStateWithEID(ctx, reqReader, reqEID, refresh)
		ws.mu.Lock()
		// M3: Discard out-of-order responses from older reader/SE refreshes.
		if reqSeq != ws.esimReqSeq {
			ws.mu.Unlock()
			return
		}
		if ws.selectedESIMReader != reqReader ||
			(reqEID != "" && ws.selectedESIMEID != "" && !strings.EqualFold(ws.selectedESIMEID, reqEID)) {
			ws.esimLoading = false
			ws.mu.Unlock()
			ws.scheduleRender()
			return
		}
		ws.esimState = &st
		ws.esimLoading = false
		ws.mu.Unlock()
		if err != nil {
			ws.setESIMStatus("读取 eSIM 库存失败：" + err.Error())
		} else if st.LastError != "" {
			ws.setESIMStatus(st.LastError)
		} else {
			ws.setESIMStatus("eSIM 库存已更新")
		}
		ws.scheduleRender()
	})
}

func (ws *windowsDesktopWorkspace) withPausedLocalVoWiFi(ctx context.Context, readerName string, fn func(context.Context) error) error {
	var wasRunning bool
	var resumeReader localReaderStatus
	if ws.localVoWiFi != nil {
		var err error
		wasRunning, resumeReader, err = ws.localVoWiFi.PauseReaderForMaintenance(readerName)
		if err != nil {
			return err
		}
	}
	opErr := fn(ctx)
	if wasRunning && ws.localVoWiFi != nil && !ws.closed.Load() {
		// Refresh local reader snapshot before resuming so VoWiFi picks up any
		// post-mutation SessionGeneration / ICCID cleanly.
		refreshCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ws.refreshLocalStatusNow(refreshCtx)
		cancel()
		ws.mu.Lock()
		if ws.localStatus != nil {
			for _, r := range ws.localStatus.Readers {
				if r.ReaderName == readerName && r.SharingMode == readerModeLocal {
					resumeReader = r
					break
				}
			}
		}
		ws.mu.Unlock()
		if resumeReader.CardPresent {
			ws.localVoWiFi.StartReader(resumeReader)
		}
	}
	return opErr
}

func (ws *windowsDesktopWorkspace) runESIMMutation(st localESIMState, prof agentlink.EUICCProfileFact, action agentlink.EUICCProfileAction, nickname string) {
	ws.setESIMStatus(fmt.Sprintf("正在执行 eSIM %s…", action))
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		ops := ws.getLocalOps()
		if ops == nil {
			ws.setESIMStatus("本机硬件通道不可用")
			return
		}
		runOp := func(opCtx context.Context) error {
			req := localESIMProfileMutateRequest{
				OperationID:         newDesktopOpID("esim-mut"),
				ReaderName:          st.ReaderName,
				SessionGeneration:   st.SessionGeneration,
				OwnershipGeneration: st.OwnershipGeneration,
				EID:                 st.EID,
				ICCID:               prof.ICCID,
				Action:              action,
			}
			switch action {
			case agentlink.EUICCProfileNickname:
				req.ExpectedNickname = prof.Nickname
				req.Nickname = nickname
			case agentlink.EUICCProfileEnable, agentlink.EUICCProfileDisable:
				req.ExpectedState = prof.State
			}
			resp, err := ops.ESIMProfileMutate(opCtx, req)
			if err != nil {
				return err
			}
			if resp.Failure != nil {
				return fmt.Errorf("%s", firstNonEmpty(resp.Failure.Code, resp.Failure.Kind, "profile_mutation_failed"))
			}
			if resp.Outcome == agentlink.EUICCProfileUncertain {
				ws.setESIMStatus(fmt.Sprintf("eSIM %s 结果未确认（%s），请刷新库存核对状态", action, firstNonEmpty(resp.Code, "uncertain")))
				return nil
			}
			ws.setESIMStatus(fmt.Sprintf("eSIM %s 成功，正在刷新库存…", action))
			return nil
		}
		var err error
		if action == agentlink.EUICCProfileEnable || action == agentlink.EUICCProfileDisable {
			err = ws.withPausedLocalVoWiFi(ctx, st.ReaderName, runOp)
		} else {
			err = runOp(ctx)
		}
		if err != nil {
			ws.setESIMStatus(fmt.Sprintf("eSIM %s 失败：%v", action, err))
			return
		}
		ws.refreshESIMInventoryAsync(st.ReaderName, true)
	})
}

func (ws *windowsDesktopWorkspace) showESIMNicknameModal(st localESIMState, prof agentlink.EUICCProfileFact) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	nickEntry := widget.NewEntry()
	nickEntry.SetText(prof.Nickname)
	dialog.ShowForm("修改 eSIM 昵称", "保存", "取消", []*widget.FormItem{
		widget.NewFormItem("Profile ICCID", guiLabel(middleRedactedICCID(prof.ICCID), false)),
		widget.NewFormItem("新昵称", nickEntry),
	}, func(confirmed bool) {
		if !confirmed {
			return
		}
		ws.runESIMMutation(st, prof, agentlink.EUICCProfileNickname, strings.TrimSpace(nickEntry.Text))
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showESIMPhysicalDeleteModal(st localESIMState, prof agentlink.EUICCProfileFact) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	if prof.State == agentlink.EUICCProfileEnabled {
		dialog.ShowError(fmt.Errorf("请先停用该 Profile 再执行物理删除（ESIM_FINAL 安全门禁）"), ws.ctrl.window)
		return
	}
	iccid := strings.TrimSpace(prof.ICCID)
	last4 := iccid
	if len(iccid) > 4 {
		last4 = iccid[len(iccid)-4:]
	}
	confirmEntry := widget.NewEntry()
	confirmEntry.SetPlaceHolder("输入 ICCID 末 4 位以确认物理删除")
	permChk := widget.NewCheck("我已知悉该操作将从 eUICC 芯片永久物理删除此 Profile，不可撤销", nil)
	retainChk := widget.NewCheck("我已知悉删除通知将在卡内与本地归档永久保留，且不会自动向运营商上报", nil)
	warn := guiStatus("高危不可逆操作：物理删除会从 eUICC 芯片永久移除该 Profile；服务端将先强制枚举并落盘意图，随后归档精确的新增删除签名载荷与 SHA-256。", widget.DangerImportance)

	dialog.ShowCustomConfirm("物理删除 eSIM Profile（多重确认）", "确认物理删除", "取消", container.NewVBox(
		warn,
		guiLabel(fmt.Sprintf("目标 Profile: %s (%s)", firstNonEmpty(prof.Nickname, prof.ServiceProviderName, prof.ProfileName), middleRedactedICCID(iccid)), true),
		widget.NewForm(widget.NewFormItem("ICCID 末 4 位", confirmEntry)),
		permChk,
		retainChk,
	), func(confirmed bool) {
		if !confirmed {
			return
		}
		if !permChk.Checked || !retainChk.Checked {
			dialog.ShowError(fmt.Errorf("请勾选全部两项不可逆物理删除确认选项"), ws.ctrl.window)
			return
		}
		if strings.TrimSpace(confirmEntry.Text) != last4 {
			dialog.ShowError(fmt.Errorf("ICCID 末 4 位校验不匹配（请输入 %s）", last4), ws.ctrl.window)
			return
		}
		ws.setESIMStatus("正在通过服务端执行 ESIM_FINAL 物理删除并归档签名通知…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
			defer cancel()
			if err := ws.withPausedLocalVoWiFi(ctx, st.ReaderName, func(opCtx context.Context) error {
				_, delErr := ws.deleteLocalESIMProfile(opCtx, st, prof, last4)
				return delErr
			}); err != nil {
				ws.setESIMStatus("物理删除失败：" + err.Error())
				return
			}
			ws.setESIMStatus("物理删除已完成；签名删除通知与 SHA-256 已永久保留。正在刷新库存…")
			ws.refreshESIMInventoryAsync(st.ReaderName, true)
		})
	}, ws.ctrl.window)
}

// proxyOptionsForESIMCard resolves the card's proxy pool binding fail-closed:
// if the proxy pool store is unreadable OR the card requires a bound proxy
// that is missing from the pool, an error is returned instead of silently
// offering direct SM-DP+ egress.
func (ws *windowsDesktopWorkspace) proxyOptionsForESIMCard(cardKey string) ([]string, map[string]*clientproxy.Profile, string, error) {
	snap, err := ws.getProxyPoolStore().Snapshot()
	if err != nil {
		return nil, nil, "", fmt.Errorf("本地代理池配置不可读，已 fail-closed 禁止降级直连 SM-DP+：%w", err)
	}
	cardKey = strings.TrimSpace(cardKey)
	boundProxyID := ""
	if cardKey != "" {
		if b, ok := snap.CardBindings[cardKey]; ok {
			boundProxyID = strings.TrimSpace(b.ProxyID)
		}
	}

	byID := make(map[string]clientproxy.Profile, len(snap.Profiles))
	for _, p := range snap.Profiles {
		byID[p.ID] = p
	}
	if boundProxyID != "" {
		if _, ok := byID[boundProxyID]; !ok {
			return nil, nil, "", fmt.Errorf("卡片 %s 已绑定代理 %q，但该代理在代理池中缺失，已 fail-closed 拒绝直连 SM-DP+", middleRedactedICCID(cardKey), boundProxyID)
		}
	}

	opts := make([]string, 0, len(snap.Profiles)+1)
	byLabel := make(map[string]*clientproxy.Profile, len(snap.Profiles)+1)
	defaultLabel := ""

	// Only offer direct option when this card does NOT require a bound proxy.
	if boundProxyID == "" {
		opts = append(opts, desktopProxyDirectOption)
		byLabel[desktopProxyDirectOption] = nil
		defaultLabel = desktopProxyDirectOption
	}
	for i := range snap.Profiles {
		p := snap.Profiles[i]
		cp := p
		lbl := fmt.Sprintf("%s (%s)", firstNonEmpty(p.Name, p.ID), p.Type)
		if p.ID == boundProxyID {
			lbl += " [卡片已绑定]"
			defaultLabel = lbl
		}
		opts = append(opts, lbl)
		byLabel[lbl] = &cp
	}
	if defaultLabel == "" && len(opts) > 0 {
		defaultLabel = opts[0]
	}
	return opts, byLabel, defaultLabel, nil
}

func (ws *windowsDesktopWorkspace) showESIMDownloadModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	ws.mu.Lock()
	esimSt := ws.esimState
	ws.mu.Unlock()
	if esimSt == nil || esimSt.EID == "" {
		dialog.ShowError(fmt.Errorf("请先刷新并选中处于本机独占模式的 eUICC 读卡器"), ws.ctrl.window)
		return
	}
	stCopy := *esimSt
	cardKey := firstNonEmpty(stCopy.CardID, stCopy.EID)
	proxyOpts, proxyMap, defaultProxyLabel, proxyErr := ws.proxyOptionsForESIMCard(cardKey)
	if proxyErr != nil {
		ws.setESIMStatus(proxyErr.Error())
		dialog.ShowError(proxyErr, ws.ctrl.window)
		return
	}

	codeEntry := widget.NewEntry()
	codeEntry.SetPlaceHolder("LPA:1$smdp.example.com$MATCHING-ID")
	ccEntry := widget.NewEntry()
	ccEntry.SetPlaceHolder("可选（若运营商要求）")
	imeiEntry := widget.NewEntry()
	imeiEntry.SetPlaceHolder("可选 15 位 IMEI")
	proxySel := widget.NewSelect(proxyOpts, nil)
	proxySel.SetSelected(defaultProxyLabel)

	dialog.ShowForm("下载 eSIM Profile (SM-DP+)", "开始下载", "取消", []*widget.FormItem{
		widget.NewFormItem("激活码 (LPA:1$...)", codeEntry),
		widget.NewFormItem("确认码 (可选)", ccEntry),
		widget.NewFormItem("IMEI (可选)", imeiEntry),
		widget.NewFormItem("SM-DP+ 出口", proxySel),
	}, func(confirmed bool) {
		if !confirmed {
			return
		}
		code := strings.TrimSpace(codeEntry.Text)
		if _, err := parseLPAActivationCode(code); err != nil {
			dialog.ShowError(err, ws.ctrl.window)
			return
		}
		prof, ok := proxyMap[proxySel.Selected]
		if !ok {
			dialog.ShowError(fmt.Errorf("所选 SM-DP+ 出口无效"), ws.ctrl.window)
			return
		}
		ws.setESIMStatus("正在连接 SM-DP+ 下载 eSIM Profile…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 120*time.Second)
			defer cancel()
			if err := ws.withPausedLocalVoWiFi(ctx, stCopy.ReaderName, func(opCtx context.Context) error {
				_, dlErr := ws.downloadLocalESIMProfile(opCtx, stCopy, code, ccEntry.Text, imeiEntry.Text, prof)
				return dlErr
			}); err != nil {
				ws.setESIMStatus("eSIM 下载失败：" + err.Error())
				return
			}
			ws.setESIMStatus("eSIM Profile 下载完成，正在刷新库存…")
			ws.refreshESIMInventoryAsync(stCopy.ReaderName, true)
		})
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showESIMReplayConfirmModal(st localESIMState, notif localESIMArchivedNotification) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	cardKey := firstNonEmpty(notif.ICCID, st.CardID, st.EID)
	proxyOpts, proxyMap, defaultProxyLabel, proxyErr := ws.proxyOptionsForESIMCard(cardKey)
	if proxyErr != nil {
		ws.setESIMStatus(proxyErr.Error())
		dialog.ShowError(proxyErr, ws.ctrl.window)
		return
	}
	proxySel := widget.NewSelect(proxyOpts, nil)
	proxySel.SetSelected(defaultProxyLabel)

	step1Body := container.NewVBox(
		guiStatus("第 1/2 步确认：手动重放通知会主动向运营商 SM-DP+ 上报该事件，可能触发运营商回收/解绑状态。", widget.WarningImportance),
		guiLabel(fmt.Sprintf("Seq: #%d · 操作: %s · SM-DP+: %s", notif.SeqNumber, notif.Operation, notif.Address), true),
		widget.NewForm(widget.NewFormItem("SM-DP+ 出口", proxySel)),
	)
	dialog.ShowCustomConfirm("手动重放 eSIM 通知 (1/2)", "继续最终确认", "取消", step1Body, func(ok1 bool) {
		if !ok1 {
			return
		}
		selectedProxy, ok := proxyMap[proxySel.Selected]
		if !ok {
			dialog.ShowError(fmt.Errorf("所选 SM-DP+ 出口无效"), ws.ctrl.window)
			return
		}
		step2Msg := fmt.Sprintf("第 2/2 步最终确认：\n确定通过「%s」向 %s 重放 #%d (%s) 通知吗？\n\n注意：删除通知在重放后仍会永久保留在卡内与本地回执中，不会自动删除。",
			proxySel.Selected, notif.Address, notif.SeqNumber, notif.Operation)
		dialog.ShowConfirm("最终确认手动重放 (2/2)", step2Msg, func(ok2 bool) {
			if !ok2 {
				return
			}
			ws.setESIMStatus(fmt.Sprintf("正在手动重放通知 #%d…", notif.SeqNumber))
			ws.launchBG(func(baseCtx context.Context) {
				ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
				defer cancel()
				if _, err := ws.replayLocalESIMNotification(ctx, st, notif, selectedProxy); err != nil {
					ws.setESIMStatus(fmt.Sprintf("重放通知 #%d 失败：%v", notif.SeqNumber, err))
				} else {
					ws.setESIMStatus(fmt.Sprintf("通知 #%d 重放成功（回执已记录，删除通知继续保留）", notif.SeqNumber))
				}
				ws.refreshESIMInventoryAsync(st.ReaderName, false)
			})
		}, ws.ctrl.window)
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showESIMForceReplayConfirmModal(st localESIMState, notif localESIMArchivedNotification, intent localESIMReplayIntentRecord) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	cardKey := firstNonEmpty(notif.ICCID, st.CardID, st.EID)
	proxyOpts, proxyMap, defaultProxyLabel, proxyErr := ws.proxyOptionsForESIMCard(cardKey)
	if proxyErr != nil {
		ws.setESIMStatus(proxyErr.Error())
		dialog.ShowError(proxyErr, ws.ctrl.window)
		return
	}
	proxySel := widget.NewSelect(proxyOpts, nil)
	proxySel.SetSelected(defaultProxyLabel)

	body := container.NewVBox(
		guiStatus("高危确认：服务端记录显示该次重放操作曾发出网络请求且结果未确认（dispatched_uncertain）。强制重试可能向 SM-DP+ 重复上报。", widget.DangerImportance),
		guiLabel(fmt.Sprintf("原操作 ID: %s · #%d · SM-DP+: %s", intent.OperationID, notif.SeqNumber, notif.Address), true),
		widget.NewForm(widget.NewFormItem("SM-DP+ 出口", proxySel)),
	)
	dialog.ShowCustomConfirm("强制重试未确认通知重放", "确认强制重试", "取消", body, func(ok bool) {
		if !ok {
			return
		}
		selectedProxy, valid := proxyMap[proxySel.Selected]
		if !valid {
			dialog.ShowError(fmt.Errorf("所选 SM-DP+ 出口无效"), ws.ctrl.window)
			return
		}
		ws.setESIMStatus(fmt.Sprintf("正在强制重试未确认通知重放 %s (#%d)…", intent.OperationID, notif.SeqNumber))
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
			defer cancel()
			if _, err := ws.replayLocalESIMNotificationWithOptions(ctx, st, notif, selectedProxy, intent.OperationID, true); err != nil {
				ws.setESIMStatus(fmt.Sprintf("强制重试重放 #%d 失败：%v", notif.SeqNumber, err))
			} else {
				ws.setESIMStatus(fmt.Sprintf("通知 #%d 强制重试重放已确认", notif.SeqNumber))
			}
			ws.refreshESIMInventoryAsync(st.ReaderName, false)
		})
	}, ws.ctrl.window)
}
