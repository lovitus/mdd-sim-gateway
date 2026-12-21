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
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
)

const (
	esimSourceLocalLabel  = "本机独占 eSIM (离线 LPAd)"
	esimSourceRemoteLabel = "远程 Core 托管 eSIM (全网读卡器)"
)

type remoteEUICCDetailState struct {
	EID               string
	Notifications     []agentlink.EUICCNotificationEntry
	NotificationsOK   bool
	NotificationsErr  string
	Archives          []coreEUICCNotificationArchive
	ArchivesOK        bool
	ArchivesErr       string
	Deletions         []coreEUICCDeletionEntry
	DeletionsOK       bool
	DeletionsErr      string
	InventoryStaleErr string
	UpdatedAt         time.Time
}

type remoteESIMState struct {
	AuthSessionGen uint64
	Entries        []coreEUICCInventoryEntry
	DetailsByEID   map[string]*remoteEUICCDetailState
	ActiveJob      *agentlink.EUICCDownloadJob
	ActiveJobOpID  string
	ActiveJobEID   string
	LastError      string
	UpdatedAt      time.Time
}

func remoteEIDKey(eid string) string {
	return strings.ToUpper(strings.TrimSpace(eid))
}

func (ws *windowsDesktopWorkspace) initESIMWidgets() {
	ws.esimSourceMode = "local"
	ws.esimReaderByLabel = make(map[string]string)
	ws.esimElementByLabel = make(map[string]string)
	ws.esimRemoteByLabel = make(map[string]string)

	ws.esimSourceRadio = widget.NewRadioGroup([]string{esimSourceLocalLabel, esimSourceRemoteLabel}, func(val string) {
		if ws.suppressESIMSelect.Load() {
			return
		}
		mode := "local"
		if val == esimSourceRemoteLabel {
			mode = "remote"
		}
		ws.mu.Lock()
		changed := ws.esimSourceMode != mode
		ws.esimSourceMode = mode
		ws.mu.Unlock()
		if changed {
			if mode == "remote" {
				ws.refreshRemoteESIMAsync(false)
			}
			ws.renderNow()
		}
	})
	ws.esimSourceRadio.Horizontal = true
	ws.esimSourceRadio.SetSelected(esimSourceLocalLabel)

	ws.esimReaderSelect = widget.NewSelect([]string{"暂无本机读卡器"}, func(selected string) {
		if ws.suppressESIMSelect.Load() {
			return
		}
		ws.mu.Lock()
		mode := ws.esimSourceMode
		if mode == "remote" {
			eid := ws.esimRemoteByLabel[selected]
			ws.selectedRemoteESIMEID = eid
			ws.mu.Unlock()
			ws.renderNow()
			if eid != "" {
				ws.refreshRemoteESIMDetailsAsync(eid)
			}
			return
		}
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
	ws.esimElementRow = container.NewBorder(nil, nil, guiInlineLabel("eUICC 安全单元  ", false), nil, ws.esimElementSelect)
	ws.setESIMElementRowVisible(false)

	ws.esimSummaryLabel = guiStatus("请选择处于「本机独占 Local」模式的读卡器，或切换至「远程 Core 托管 eSIM」", widget.MediumImportance)
	ws.esimModeActionBox = container.NewHBox()
	ws.esimProfilesBox = container.NewVBox(guiLabel("暂无已读取的 eSIM Profile", false))
	ws.esimNotifsBox = container.NewVBox(guiLabel("暂无保留的 eSIM 通知记录", false))
	ws.esimStatusLabel = guiLabel("", false)

	ws.esimRefreshBtn = widget.NewButtonWithIcon("刷新 eSIM 库存", theme.ViewRefreshIcon(), func() {
		ws.mu.Lock()
		mode := ws.esimSourceMode
		reader := ws.selectedESIMReader
		ws.mu.Unlock()
		if mode == "remote" {
			ws.refreshRemoteESIMAsync(true)
			return
		}
		if reader != "" {
			ws.refreshESIMInventoryAsync(reader, true)
		}
	})
	ws.esimDownloadBtn = widget.NewButtonWithIcon("下载 eSIM Profile", theme.DownloadIcon(), func() {
		ws.mu.Lock()
		mode := ws.esimSourceMode
		ws.mu.Unlock()
		if mode == "remote" {
			ws.showRemoteESIMDownloadModal()
			return
		}
		ws.showESIMDownloadModal()
	})
	ws.esimDownloadBtn.Importance = widget.HighImportance
}

func (ws *windowsDesktopWorkspace) setESIMElementRowVisible(visible bool) {
	if ws.esimElementSelect != nil {
		if visible {
			ws.esimElementSelect.Show()
		} else {
			ws.esimElementSelect.Hide()
		}
	}
	if ws.esimElementRow != nil {
		if visible {
			ws.esimElementRow.Show()
		} else {
			ws.esimElementRow.Hide()
		}
	}
}

func (ws *windowsDesktopWorkspace) buildESIMTab() fyne.CanvasObject {
	return container.NewScroll(container.NewVBox(
		guiLabel("eSIM 管理工作台 (LPAd / ES10 · 本机独占与远程 Core 统一管理)", true),
		ws.esimSourceRadio,
		widget.NewForm(
			widget.NewFormItem("目标读卡器 / eUICC", ws.esimReaderSelect),
		),
		ws.esimElementRow,
		ws.esimSummaryLabel,
		container.NewHBox(ws.esimRefreshBtn, ws.esimDownloadBtn),
		ws.esimModeActionBox,
		ws.esimStatusLabel,
		widget.NewSeparator(),
		guiLabel("已安装 eSIM Profiles", true),
		ws.esimProfilesBox,
		widget.NewSeparator(),
		guiLabel("通知管理与手动重放审计 (ESIM_FINAL：删除通知永久保留)", true),
		ws.esimNotifsBox,
	))
}

func (ws *windowsDesktopWorkspace) openRemoteESIMTabForReader(readerName string) {
	ws.mu.Lock()
	ws.esimSourceMode = "remote"
	ws.preferredRemoteESIMReader = strings.TrimSpace(readerName)
	ws.mu.Unlock()
	if ws.tabsRef != nil && ws.esimTab != nil {
		ws.tabsRef.Select(ws.esimTab)
	}
	ws.refreshRemoteESIMAsync(false)
	ws.renderNow()
}

func (ws *windowsDesktopWorkspace) renderESIMTab(ls *localStatusResponse) {
	if ws == nil || ws.esimReaderSelect == nil {
		return
	}
	ws.suppressESIMSelect.Store(true)
	defer ws.suppressESIMSelect.Store(false)

	ws.mu.Lock()
	mode := ws.esimSourceMode
	ws.mu.Unlock()

	wantRadio := esimSourceLocalLabel
	if mode == "remote" {
		wantRadio = esimSourceRemoteLabel
	}
	if ws.esimSourceRadio != nil && ws.esimSourceRadio.Selected != wantRadio {
		ws.esimSourceRadio.SetSelected(wantRadio)
	}

	if mode == "remote" {
		ws.renderRemoteESIMTab()
		return
	}
	ws.renderLocalESIMTab(ls)
}

func (ws *windowsDesktopWorkspace) appendOfflineLocalAuditSection(notifObjs []fyne.CanvasObject) []fyne.CanvasObject {
	notifs, receipts, err := ws.getESIMStore().ListAllSummary()
	if err != nil {
		return append(notifObjs, guiStatus("本机 DPAPI eSIM 归档库读取异常："+err.Error(), widget.DangerImportance))
	}
	if len(notifs) == 0 && len(receipts) == 0 {
		if len(notifObjs) == 0 {
			notifObjs = append(notifObjs, guiLabel("本地 DPAPI 归档暂无保留通知或下载回执", false))
		}
		return notifObjs
	}
	if len(notifs) > 0 {
		notifObjs = append(notifObjs, guiLabel(fmt.Sprintf("本机离线已归档通知 (%d 条，跨模式常驻可见)", len(notifs)), true))
		for _, n := range notifs {
			retainTag := ""
			if n.RetainPermanently {
				retainTag = " [永久保留]"
			}
			shaShort := n.PayloadSHA256
			if len(shaShort) > 12 {
				shaShort = shaShort[:12]
			}
			notifObjs = append(notifObjs, guiLabel(
				fmt.Sprintf("  • EID %s · #%d · %s · ICCID %s · SHA256:%s · 重放:%d次%s",
					middleRedactedICCID(n.EID), n.SeqNumber, strings.ToUpper(n.Operation),
					middleRedactedICCID(guiPresent(n.ICCID)), guiPresent(shaShort), len(n.ReplayReceipts), retainTag),
				false,
			))
		}
	}
	if len(receipts) > 0 {
		notifObjs = append(notifObjs, widget.NewSeparator(), guiLabel(fmt.Sprintf("最近本机 eSIM 下载回执 (%d 条)", len(receipts)), true))
		limit := min(len(receipts), 8)
		for i := 0; i < limit; i++ {
			dr := receipts[i]
			notifObjs = append(notifObjs, guiLabel(fmt.Sprintf("  • %s · %s · 状态:%s (%s) · ICCID:%s · %s",
				dr.UpdatedAt.Local().Format("01-02 15:04:05"), dr.OperationID, dr.State, firstNonEmpty(dr.Code, dr.Stage, "-"),
				middleRedactedICCID(guiPresent(dr.ICCID)), firstNonEmpty(dr.ProfileName, dr.SMDPAddress, "-")), false))
		}
	}
	return notifObjs
}

func (ws *windowsDesktopWorkspace) renderLocalESIMTab(ls *localStatusResponse) {
	opts := []string{}
	byLabel := make(map[string]string)
	readerByName := make(map[string]localReaderStatus)
	ws.mu.Lock()
	curReader := ws.selectedESIMReader
	curEID := ws.selectedESIMEID
	esimSt := ws.esimState
	esimLoading := ws.esimLoading
	ws.mu.Unlock()
	coreAuth := ws.comms != nil && ws.comms.Snapshot().Authenticated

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
		ws.setESIMElementRowVisible(false)
		ws.esimSummaryLabel.Importance = widget.MediumImportance
		ws.esimSummaryLabel.SetText("未检测到本机 PC/SC 读卡器；您仍可切换上方至「远程 Core 托管 eSIM」管理远端读卡器，或在下方查阅本机离线审计归档。")
		ws.esimRefreshBtn.Disable()
		ws.esimDownloadBtn.Disable()
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("插入支持 eUICC 的读卡器后可在此离线管理 eSIM", false)}
		ws.esimNotifsBox.Objects = ws.appendOfflineLocalAuditSection(nil)
		ws.esimModeActionBox.Refresh()
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	if rInfo.SharingMode != readerModeLocal {
		ws.setESIMElementRowVisible(false)
		ws.esimSummaryLabel.Importance = widget.WarningImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("读卡器 %s 当前为「共享给 Core」模式：可直接切换至「远程 Core 托管 eSIM」在线管理，或先切换为「本机独占 Local」离线管理。", rInfo.ReaderName))
		ws.esimRefreshBtn.Disable()
		ws.esimDownloadBtn.Disable()
		actionBtns := []fyne.CanvasObject{}
		if coreAuth {
			remoteManageBtn := widget.NewButtonWithIcon("在远程 Core eSIM 中直接管理", theme.ComputerIcon(), func() {
				ws.openRemoteESIMTabForReader(rInfo.ReaderName)
			})
			remoteManageBtn.Importance = widget.HighImportance
			actionBtns = append(actionBtns, remoteManageBtn)
		}
		if ls != nil && ls.PipeCapabilities.HardwareControl && rInfo.SharingMode != "quarantined" {
			switchBtn := widget.NewButtonWithIcon("切换为本机独占 (Local) 离线管理", theme.MediaPlayIcon(), func() {
				ws.requestSwitchReaderMode(rInfo, readerModeLocal)
			})
			if !coreAuth {
				switchBtn.Importance = widget.HighImportance
			}
			actionBtns = append(actionBtns, switchBtn)
		}
		ws.esimModeActionBox.Objects = actionBtns
		ws.esimModeActionBox.Refresh()
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("当前读卡器归属 Core 托管（避免双主 APDU 冲突）；请使用上方按钮进入远程管理或切至本机独占。", false)}
		ws.esimNotifsBox.Objects = ws.appendOfflineLocalAuditSection(nil)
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
	modeActions := []fyne.CanvasObject{}
	if ls == nil || ls.AgentState != "standalone_local" {
		modeActions = append(modeActions, widget.NewButton("恢复共享给 Core", func() {
			ws.requestSwitchReaderMode(rInfo, readerModeShared)
		}))
	}

	if esimSt == nil || esimSt.ReaderName != curReader {
		ws.esimModeActionBox.Objects = modeActions
		ws.esimModeActionBox.Refresh()
		ws.esimSummaryLabel.Importance = widget.MediumImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("读卡器 %s 已就绪（本机独占 Local）；点击「刷新 eSIM 库存」读取 eUICC 信息。", curReader))
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("尚未加载库存", false)}
		ws.esimNotifsBox.Objects = ws.appendOfflineLocalAuditSection(nil)
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	if esimSt.EUICC == nil || esimSt.EID == "" {
		ws.esimModeActionBox.Objects = modeActions
		ws.esimModeActionBox.Refresh()
		ws.setESIMElementRowVisible(false)
		ws.esimSummaryLabel.Importance = widget.WarningImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("读卡器 %s 当前卡片未识别为 eUICC（CardID: %s）", curReader, guiPresent(esimSt.CardID)))
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("该卡不是可管理的 eUICC（可能为普通实体 SIM 卡）", false)}
		ws.esimNotifsBox.Objects = ws.appendOfflineLocalAuditSection(nil)
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	eidCopy := esimSt.EID
	copyEIDBtn := widget.NewButtonWithIcon("复制完整 EID", theme.ContentCopyIcon(), func() {
		ws.copyToClipboard(eidCopy, "已复制 EID")
	})
	modeActions = append(modeActions, copyEIDBtn)
	ws.mu.Lock()
	activeLocalDLOp := ws.activeLocalESIMDownloadOp
	activeLocalDLStage := ws.activeLocalESIMDownloadStage
	ws.mu.Unlock()
	if activeLocalDLOp != "" {
		opCopy := activeLocalDLOp
		stCopy := *esimSt
		cancelDLBtn := widget.NewButtonWithIcon("取消下载 ("+firstNonEmpty(activeLocalDLStage, "进行中")+")", theme.CancelIcon(), func() {
			ws.reconcileBackgroundESIMDownload(opCopy, stCopy.ReaderName, stCopy.EID, stCopy.OwnershipGeneration, true)
			ws.setESIMStatus("已提交取消本地 eSIM 下载请求…")
		})
		cancelDLBtn.Importance = widget.DangerImportance
		modeActions = append(modeActions, cancelDLBtn)
	}
	ws.esimModeActionBox.Objects = modeActions
	ws.esimModeActionBox.Refresh()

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
			ws.setESIMElementRowVisible(true)
		} else {
			ws.setESIMElementRowVisible(false)
		}
	}

	freeMem := "-"
	defaultSMDP := "-"
	if esimSt.EUICC.Info != nil {
		if esimSt.EUICC.Info.MemoryAvailable {
			freeMem = fmt.Sprintf("%d KB", esimSt.EUICC.Info.FreeNVMBytes/1024)
		}
		if esimSt.EUICC.Info.AddressesAvailable && strings.TrimSpace(esimSt.EUICC.Info.DefaultSMDPAddress) != "" {
			defaultSMDP = esimSt.EUICC.Info.DefaultSMDPAddress
		}
	}
	ws.esimSummaryLabel.Importance = widget.SuccessImportance
	ws.esimSummaryLabel.SetText(fmt.Sprintf("eUICC EID: %s · 默认 SM-DP+: %s · 剩余内存: %s · Profiles: %d · 归档通知: %d",
		middleRedactedICCID(esimSt.EID), defaultSMDP, freeMem, len(esimSt.EUICC.Profiles), len(esimSt.ArchivedNotifs)))

	// Render Unresolved Pending Deletions + Installed Profiles.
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
		sub := fmt.Sprintf("运营商: %s · 名称: %s · ICCID: %s", guiPresent(prof.ServiceProviderName), guiPresent(prof.ProfileName), middleRedactedICCID(prof.ICCID))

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
		copyICCIDBtn := widget.NewButton("复制 ICCID", func() {
			ws.copyToClipboard(prof.ICCID, "已复制完整 ICCID")
		})
		delBtn := widget.NewButton("物理删除", func() {
			ws.showESIMPhysicalDeleteModal(stCopy, prof)
		})
		delBtn.Importance = widget.DangerImportance
		if esimLoading {
			nickBtn.Disable()
			delBtn.Disable()
		}
		actions = append(actions, nickBtn, copyICCIDBtn, delBtn)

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

	// Render Card Non-Delete Notifications + Retained Notifications & Replay Receipts.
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
		btnRow := []fyne.CanvasObject{replayBtn}
		// Allow removing ONLY non-delete card notifications (ESIM_FINAL strictly forbids removing delete notifications).
		if notif.RetainedOnCard && !notif.RetainPermanently && !strings.EqualFold(notif.Operation, "delete") {
			remBtn := widget.NewButton("移除已确认卡内非删除通知", func() {
				ws.confirmRemoveLocalNonDeleteNotification(stCopy, notif)
			})
			if esimLoading {
				remBtn.Disable()
			}
			btnRow = append(btnRow, remBtn)
		}
		box.Add(container.NewHBox(btnRow...))
		box.Add(widget.NewSeparator())
		notifObjs = append(notifObjs, box)
	}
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
	if len(esimSt.DownloadReceipts) > 0 {
		notifObjs = append(notifObjs, widget.NewSeparator(), guiLabel("最近 eSIM 下载回执 (DPAPI 持久化)", true))
		limit := min(len(esimSt.DownloadReceipts), 8)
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

func (ws *windowsDesktopWorkspace) confirmRemoveLocalNonDeleteNotification(st localESIMState, notif localESIMArchivedNotification) {
	if ws.ctrl == nil || ws.ctrl.window == nil || notif.RetainPermanently || strings.EqualFold(notif.Operation, "delete") {
		return
	}
	dialog.ShowConfirm("移除卡内非删除通知",
		fmt.Sprintf("确认已由接收方确认并从 eUICC 芯片移除非删除通知 #%d (%s · %s)？", notif.SeqNumber, notif.Operation, notif.Address),
		func(ok bool) {
			if !ok {
				return
			}
			ws.setESIMStatus(fmt.Sprintf("正在移除卡内通知 #%d…", notif.SeqNumber))
			ws.launchBG(func(baseCtx context.Context) {
				ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
				defer cancel()
				ops := ws.getLocalOps()
				if ops == nil {
					ws.setESIMStatus("本机硬件通道不可用")
					return
				}
				resp, err := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
					OperationID:         newDesktopOpID("esim-notif-remove"),
					ReaderName:          st.ReaderName,
					SessionGeneration:   st.SessionGeneration,
					OwnershipGeneration: st.OwnershipGeneration,
					EID:                 st.EID,
					Action:              agentlink.EUICCNotificationRemove,
					Expected: &agentlink.EUICCNotificationEntry{
						SequenceNumber: notif.SeqNumber,
						Event:          notif.Operation,
						Address:        notif.Address,
						ICCID:          notif.ICCID,
					},
				})
				if err != nil {
					ws.setESIMStatus("移除通知失败：" + err.Error())
					return
				}
				if resp.Failure != nil {
					ws.setESIMStatus("移除通知失败：" + firstNonEmpty(resp.Failure.Code, resp.Failure.Kind))
					return
				}
				ws.setESIMStatus("已移除卡内非删除通知，正在刷新库存…")
				ws.refreshESIMInventoryAsync(st.ReaderName, true)
			})
		}, ws.ctrl.window)
}

// --- Remote Core Hosted eSIM (/v1/euiccs) ---

func (ws *windowsDesktopWorkspace) renderRemoteESIMTab() {
	ws.setESIMElementRowVisible(false)
	ws.esimModeActionBox.Objects = nil

	if ws.comms == nil || !ws.comms.Snapshot().Authenticated {
		ws.esimReaderSelect.Options = []string{"请先登录远程 Core"}
		ws.esimReaderSelect.SetSelected("请先登录远程 Core")
		ws.esimSummaryLabel.Importance = widget.WarningImportance
		ws.esimSummaryLabel.SetText("未登录远程 Core 操作员会话：登录后可统一管理所有在线 Agent（Windows / Linux / macOS / Android）上的共享 eUICC。")
		ws.esimRefreshBtn.Disable()
		ws.esimDownloadBtn.Disable()
		loginBtn := widget.NewButtonWithIcon("登录远程 Core", theme.LoginIcon(), ws.showLoginModal)
		loginBtn.Importance = widget.HighImportance
		ws.esimModeActionBox.Objects = []fyne.CanvasObject{loginBtn}
		ws.esimModeActionBox.Refresh()
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("登录后显示远程 Core eUICC Profile 列表", false)}
		ws.esimNotifsBox.Objects = []fyne.CanvasObject{guiLabel("登录后显示远程 Core eSIM 通知与删除归档", false)}
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	ws.mu.Lock()
	rem := ws.remoteESIM
	curEID := ws.selectedRemoteESIMEID
	prefReader := ws.preferredRemoteESIMReader
	loading := ws.remoteESIMLoading
	ws.mu.Unlock()

	ws.esimRefreshBtn.Enable()
	if rem == nil {
		ws.esimReaderSelect.Options = []string{"点击刷新加载远程 Core eUICC"}
		ws.esimReaderSelect.SetSelected("点击刷新加载远程 Core eUICC")
		ws.esimSummaryLabel.Importance = widget.MediumImportance
		ws.esimSummaryLabel.SetText("正在加载远程 Core 托管的 eUICC 库存…")
		ws.esimDownloadBtn.Disable()
		ws.esimModeActionBox.Refresh()
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("尚未加载远程 eUICC 列表，请点击「刷新 eSIM 库存」", false)}
		ws.esimNotifsBox.Objects = []fyne.CanvasObject{guiLabel("等待加载远程通知与删除归档", false)}
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}

	opts := make([]string, 0, len(rem.Entries))
	byLabel := make(map[string]string, len(rem.Entries))
	entryByEID := make(map[string]coreEUICCInventoryEntry, len(rem.Entries))
	selLabel := ""
	for _, entry := range rem.Entries {
		eid := entry.EUICC.EID
		if eid == "" {
			continue
		}
		entryByEID[eid] = entry
		slotPart := ""
		if s := firstNonEmpty(entry.SlotLabel, entry.SlotID); s != "" {
			slotPart = " · " + s
		}
		lbl := fmt.Sprintf("[%s] %s%s · EID %s", entry.AgentID, entry.ReaderName, slotPart, middleRedactedICCID(eid))
		opts = append(opts, lbl)
		byLabel[lbl] = eid
		if prefReader != "" && strings.EqualFold(entry.ReaderName, prefReader) {
			selLabel = lbl
			curEID = eid
		} else if curEID != "" && strings.EqualFold(eid, curEID) {
			selLabel = lbl
		}
	}
	if len(opts) == 0 {
		ws.esimReaderSelect.Options = []string{"远程 Core 当前无在线 eUICC"}
		ws.esimReaderSelect.SetSelected("远程 Core 当前无在线 eUICC")
		ws.esimSummaryLabel.Importance = widget.MediumImportance
		ws.esimSummaryLabel.SetText("远程 Core 暂未发现在线 eUICC 读卡器（请确保读卡器处于共享模式且已插入 eUICC 卡片）。")
		ws.esimDownloadBtn.Disable()
		ws.esimModeActionBox.Refresh()
		ws.esimProfilesBox.Objects = []fyne.CanvasObject{guiLabel("无远程 eUICC Profile", false)}
		ws.esimNotifsBox.Objects = []fyne.CanvasObject{guiLabel("无远程 eUICC 通知", false)}
		ws.esimProfilesBox.Refresh()
		ws.esimNotifsBox.Refresh()
		return
	}
	if selLabel == "" {
		selLabel = opts[0]
		curEID = byLabel[selLabel]
	}
	ws.mu.Lock()
	ws.esimRemoteByLabel = byLabel
	ws.selectedRemoteESIMEID = curEID
	ws.preferredRemoteESIMReader = ""
	ws.mu.Unlock()

	if !equalStringSlices(ws.esimReaderSelect.Options, opts) {
		ws.esimReaderSelect.Options = opts
		ws.esimReaderSelect.Refresh()
	}
	if ws.esimReaderSelect.Selected != selLabel {
		ws.esimReaderSelect.SetSelected(selLabel)
	}

	entry, ok := entryByEID[curEID]
	if !ok {
		return
	}
	var detail *remoteEUICCDetailState
	if rem.DetailsByEID != nil {
		detail = rem.DetailsByEID[remoteEIDKey(curEID)]
	}
	staleLocked := detail != nil && detail.InventoryStaleErr != ""
	if loading || !entry.EUICC.ProfileDownload || staleLocked {
		ws.esimDownloadBtn.Disable()
	} else {
		ws.esimDownloadBtn.Enable()
	}

	freeMem := "-"
	defaultSMDP := "-"
	if entry.EUICC.Info != nil {
		if entry.EUICC.Info.MemoryAvailable {
			freeMem = fmt.Sprintf("%d KB", entry.EUICC.Info.FreeNVMBytes/1024)
		}
		if entry.EUICC.Info.AddressesAvailable && strings.TrimSpace(entry.EUICC.Info.DefaultSMDPAddress) != "" {
			defaultSMDP = entry.EUICC.Info.DefaultSMDPAddress
		}
	}
	if staleLocked {
		ws.esimSummaryLabel.Importance = widget.DangerImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("远程 Agent: %s · 读卡器: %s · EID: %s · [库存可能已过期：物理刷新失败，修改与下载已锁定]",
			entry.AgentID, entry.ReaderName, middleRedactedICCID(curEID)))
	} else {
		ws.esimSummaryLabel.Importance = widget.SuccessImportance
		ws.esimSummaryLabel.SetText(fmt.Sprintf("远程 Agent: %s · 读卡器: %s · EID: %s · 默认 SM-DP+: %s · 剩余内存: %s · Profiles: %d",
			entry.AgentID, entry.ReaderName, middleRedactedICCID(curEID), defaultSMDP, freeMem, len(entry.EUICC.Profiles)))
	}

	actionBtns := []fyne.CanvasObject{
		widget.NewButtonWithIcon("复制完整 EID", theme.ContentCopyIcon(), func() {
			ws.copyToClipboard(curEID, "已复制远程 eUICC EID")
		}),
		widget.NewButtonWithIcon("重新读取卡内通知与归档", theme.ViewRefreshIcon(), func() {
			ws.refreshRemoteESIMDetailsAsync(curEID)
		}),
	}
	if rem.ActiveJob != nil && strings.EqualFold(rem.ActiveJobEID, curEID) && !isESIMDownloadTerminal(rem.ActiveJob.State) {
		opID := rem.ActiveJobOpID
		cancelBtn := widget.NewButtonWithIcon(fmt.Sprintf("取消远程下载 (%s)", firstNonEmpty(string(rem.ActiveJob.Stage), string(rem.ActiveJob.State))), theme.CancelIcon(), func() {
			ws.launchBG(func(baseCtx context.Context) {
				ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
				defer cancel()
				_, err := ws.comms.CancelCoreEUICCDownload(ctx, curEID, opID)
				if err != nil {
					ws.setESIMStatus("取消远程下载失败：" + err.Error())
				} else {
					ws.setESIMStatus("已请求取消远程下载")
				}
			})
		})
		cancelBtn.Importance = widget.DangerImportance
		actionBtns = append(actionBtns, cancelBtn)
	}
	ws.esimModeActionBox.Objects = actionBtns
	ws.esimModeActionBox.Refresh()

	// Profiles & pending deletions
	profObjs := []fyne.CanvasObject{}
	if staleLocked {
		profObjs = append(profObjs,
			guiStatus("物理读卡刷新失败（当前列表可能已过期）："+detail.InventoryStaleErr+" — 已锁定所有下载、启用/停用、改昵称与物理删除操作，请先点击「刷新 eSIM 库存」完成核对。", widget.DangerImportance),
			widget.NewSeparator(),
		)
	}
	if detail != nil && detail.DeletionsErr != "" {
		profObjs = append(profObjs,
			guiStatus("物理删除记录拉取失败："+detail.DeletionsErr+"（保留上次缓存；删除恢复核对操作已锁定，请刷新后重试）", widget.DangerImportance),
			widget.NewSeparator(),
		)
	}
	if detail != nil {
		deletionsLocked := !detail.DeletionsOK || detail.DeletionsErr != ""
		for _, del := range detail.Deletions {
			d := del
			if d.Operation.EID != "" && !strings.EqualFold(d.Operation.EID, curEID) {
				continue
			}
			if d.Operation.State == "pending" || d.Operation.State == "unknown" || d.Delivery == "pending_notification" {
				recBtn := widget.NewButton("恢复并核对远程删除状态", func() {
					ws.setESIMStatus("正在向 Core 请求恢复并核对物理删除记录 " + d.Operation.OperationID + "…")
					ws.launchBG(func(baseCtx context.Context) {
						ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
						defer cancel()
						_, err := ws.comms.RecoverCoreEUICCDeletion(ctx, curEID, d.Operation.OperationID)
						if err != nil {
							ws.setESIMStatus("恢复远程删除状态失败：" + err.Error())
						} else {
							ws.setESIMStatus("远程删除记录核对完成")
						}
						ws.refreshRemoteESIMAsync(true)
					})
				})
				recBtn.Importance = widget.WarningImportance
				if deletionsLocked {
					recBtn.Disable()
				}
				profObjs = append(profObjs, container.NewVBox(
					guiStatus(fmt.Sprintf("远程待恢复物理删除 (%s) · ICCID: %s · 状态:%s · 通知状态:%s",
						d.Operation.OperationID, middleRedactedICCID(d.Operation.ICCID), d.Operation.State, d.Delivery), widget.DangerImportance),
					container.NewHBox(recBtn),
					widget.NewSeparator(),
				))
			}
		}
	}
	for _, p := range entry.EUICC.Profiles {
		prof := p
		stateText := "已停用"
		if prof.State == agentlink.EUICCProfileEnabled {
			stateText = "已启用"
		}
		title := fmt.Sprintf("%s · %s [%s]", firstNonEmpty(prof.Nickname, prof.ServiceProviderName, prof.ProfileName, "eSIM Profile"), middleRedactedICCID(prof.ICCID), stateText)
		sub := fmt.Sprintf("运营商: %s · 名称: %s · ICCID: %s", guiPresent(prof.ServiceProviderName), guiPresent(prof.ProfileName), middleRedactedICCID(prof.ICCID))
		actions := []fyne.CanvasObject{}
		if prof.State == agentlink.EUICCProfileEnabled {
			disBtn := widget.NewButton("停用", func() {
				ws.runRemoteESIMMutation(curEID, prof, "disable", "")
			})
			if staleLocked {
				disBtn.Disable()
			}
			actions = append(actions, disBtn)
		} else {
			enBtn := widget.NewButton("启用", func() {
				ws.runRemoteESIMMutation(curEID, prof, "enable", "")
			})
			enBtn.Importance = widget.HighImportance
			if staleLocked {
				enBtn.Disable()
			}
			actions = append(actions, enBtn)
		}
		nickBtn := widget.NewButton("改昵称", func() {
			ws.showRemoteESIMNicknameModal(curEID, prof)
		})
		if staleLocked {
			nickBtn.Disable()
		}
		copyBtn := widget.NewButton("复制 ICCID", func() {
			ws.copyToClipboard(prof.ICCID, "已复制远程 Profile ICCID")
		})
		delBtn := widget.NewButton("物理删除", func() {
			ws.showRemoteESIMPhysicalDeleteModal(curEID, prof)
		})
		delBtn.Importance = widget.DangerImportance
		if staleLocked {
			delBtn.Disable()
		}
		actions = append(actions, nickBtn, copyBtn, delBtn)
		profObjs = append(profObjs, container.NewVBox(
			guiLabel(title, true),
			guiLabel(sub, false),
			container.NewHBox(actions...),
			widget.NewSeparator(),
		))
	}
	if len(profObjs) == 0 {
		profObjs = append(profObjs, guiLabel("该远程 eUICC 暂无已安装 Profile", false))
	}
	ws.esimProfilesBox.Objects = profObjs
	ws.esimProfilesBox.Refresh()

	// Remote card notifications (non-delete) + Core archived deletion notifications (ESIM_FINAL)
	notifObjs := []fyne.CanvasObject{}
	if detail == nil {
		notifObjs = append(notifObjs, guiLabel("正在加载该远程 eUICC 的通知与删除归档，或点击「重新读取卡内通知与归档」…", false))
	} else {
		if detail.NotificationsErr != "" {
			notifObjs = append(notifObjs,
				guiStatus("卡内通知拉取失败："+detail.NotificationsErr+"（保留上次缓存；投递与移除操作已锁定，请先刷新）", widget.DangerImportance),
				widget.NewSeparator(),
			)
		}
		notifActionsLocked := !detail.NotificationsOK || detail.NotificationsErr != "" || staleLocked
		if len(detail.Notifications) > 0 {
			notifObjs = append(notifObjs, guiLabel(fmt.Sprintf("卡内待处理通知 (%d 条)", len(detail.Notifications)), true))
			for _, n := range detail.Notifications {
				notif := n
				isDel := strings.EqualFold(notif.Event, "delete")
				row := container.NewVBox(
					guiLabel(fmt.Sprintf("#%d · %s · %s · ICCID: %s", notif.SequenceNumber, strings.ToUpper(notif.Event), notif.Address, middleRedactedICCID(guiPresent(notif.ICCID))), true),
				)
				if isDel {
					row.Add(guiStatus("删除通知按 ESIM_FINAL 永久保留，不可直接移除；如需上报运营商请通过下方归档列表执行多重确认重放。", widget.WarningImportance))
				} else {
					delivBtn := widget.NewButton("投递通知到 SM-DP+", func() {
						dialog.ShowConfirm("确认投递非删除通知", fmt.Sprintf("确认将通知 #%d (%s) 发送到 %s？", notif.SequenceNumber, notif.Event, notif.Address), func(ok bool) {
							if !ok {
								return
							}
							ws.setESIMStatus(fmt.Sprintf("正在投递通知 #%d…", notif.SequenceNumber))
							ws.launchBG(func(baseCtx context.Context) {
								ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
								defer cancel()
								if err := ws.comms.DeliverCoreEUICCNotification(ctx, curEID, notif.SequenceNumber, notif.Event, notif.ICCID, notif.Address); err != nil {
									ws.setESIMStatus("投递通知失败：" + err.Error())
								} else {
									ws.setESIMStatus("通知投递成功")
								}
								ws.refreshRemoteESIMDetailsAsync(curEID)
							})
						}, ws.ctrl.window)
					})
					remBtn := widget.NewButton("移除已确认通知", func() {
						ackChk := widget.NewCheck("我已确认 SM-DP+ 接收方已成功收到并确认此非删除通知", nil)
						dialog.ShowCustomConfirm("移除远程卡内非删除通知", "确认移除", "取消", container.NewVBox(
							guiLabel(fmt.Sprintf("目标通知 #%d · %s · %s", notif.SequenceNumber, notif.Event, notif.Address), true),
							ackChk,
						), func(ok bool) {
							if !ok {
								return
							}
							if !ackChk.Checked {
								dialog.ShowError(fmt.Errorf("请先勾选接收方已确认复选框"), ws.ctrl.window)
								return
							}
							ws.launchBG(func(baseCtx context.Context) {
								ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
								defer cancel()
								if err := ws.comms.RemoveCoreEUICCNotification(ctx, curEID, notif.SequenceNumber, notif.Event, notif.ICCID, notif.Address); err != nil {
									ws.setESIMStatus("移除通知失败：" + err.Error())
								} else {
									ws.setESIMStatus("已移除卡内非删除通知")
								}
								ws.refreshRemoteESIMDetailsAsync(curEID)
							})
						}, ws.ctrl.window)
					})
					if notifActionsLocked {
						delivBtn.Disable()
						remBtn.Disable()
					}
					row.Add(container.NewHBox(delivBtn, remBtn))
				}
				row.Add(widget.NewSeparator())
				notifObjs = append(notifObjs, row)
			}
		}

		if detail.ArchivesErr != "" {
			notifObjs = append(notifObjs,
				guiStatus("Core 删除归档拉取失败："+detail.ArchivesErr+"（保留上次缓存；归档重放已锁定，请刷新成功后再操作）", widget.DangerImportance),
				widget.NewSeparator(),
			)
		}
		replayLocked := !detail.ArchivesOK || detail.ArchivesErr != "" || staleLocked
		matchingArchives := make([]coreEUICCNotificationArchive, 0, len(detail.Archives))
		for _, a := range detail.Archives {
			archEID := strings.TrimSpace(a.EID)
			if archEID == "" || !strings.EqualFold(archEID, curEID) {
				continue
			}
			matchingArchives = append(matchingArchives, a)
		}
		if len(matchingArchives) > 0 {
			notifObjs = append(notifObjs, guiLabel(fmt.Sprintf("Core 永久归档删除通知 (%d 条 · ESIM_FINAL)", len(matchingArchives)), true))
			for _, a := range matchingArchives {
				arch := a
				shaShort := arch.SHA256
				if len(shaShort) > 12 {
					shaShort = shaShort[:12]
				}
				box := container.NewVBox(
					guiLabel(fmt.Sprintf("#%d · %s · %s [永久保留]", arch.Entry.SequenceNumber, strings.ToUpper(arch.Entry.Event), arch.Entry.Address), true),
					guiLabel(fmt.Sprintf("ICCID: %s · SHA256: %s · 历史重放次数: %d", middleRedactedICCID(arch.Entry.ICCID), shaShort, len(arch.Attempts)), false),
				)
				for _, att := range arch.Attempts {
					box.Add(guiLabel(fmt.Sprintf("  ↳ %s · op:%s · 状态:%s", att.At.Local().Format("01-02 15:04:05"), att.ID, att.State), false))
				}
				replayBtn := widget.NewButton("手动重放归档通知（多重确认）", func() {
					ws.showRemoteESIMReplayModal(arch.EID, arch)
				})
				replayBtn.Importance = widget.WarningImportance
				if replayLocked {
					replayBtn.Disable()
				}
				box.Add(container.NewHBox(replayBtn))
				box.Add(widget.NewSeparator())
				notifObjs = append(notifObjs, box)
			}
		}
		if len(notifObjs) == 0 && detail.NotificationsOK && detail.ArchivesOK {
			notifObjs = append(notifObjs, guiLabel("该远程 eUICC 暂无卡内通知或删除归档", false))
		}
	}
	ws.esimNotifsBox.Objects = notifObjs
	ws.esimNotifsBox.Refresh()
}

func (ws *windowsDesktopWorkspace) mergeRemoteDetailLocked(
	rem *remoteESIMState,
	eid string,
	notifs []agentlink.EUICCNotificationEntry, notifsErr error,
	archives []coreEUICCNotificationArchive, archivesErr error,
	deletions []coreEUICCDeletionEntry, deletionsErr error,
	setStale bool, staleErr string,
) {
	key := remoteEIDKey(eid)
	if key == "" {
		return
	}
	if rem.DetailsByEID == nil {
		rem.DetailsByEID = make(map[string]*remoteEUICCDetailState)
	}
	var cur remoteEUICCDetailState
	if existing := rem.DetailsByEID[key]; existing != nil {
		cur = *existing
	}
	cur.EID = strings.TrimSpace(eid)
	cur.UpdatedAt = time.Now()
	if notifsErr != nil {
		cur.NotificationsOK = false
		cur.NotificationsErr = notifsErr.Error()
	} else {
		cur.Notifications = append([]agentlink.EUICCNotificationEntry(nil), notifs...)
		cur.NotificationsOK = true
		cur.NotificationsErr = ""
	}
	if archivesErr != nil {
		cur.ArchivesOK = false
		cur.ArchivesErr = archivesErr.Error()
	} else {
		cur.Archives = append([]coreEUICCNotificationArchive(nil), archives...)
		cur.ArchivesOK = true
		cur.ArchivesErr = ""
	}
	if deletionsErr != nil {
		cur.DeletionsOK = false
		cur.DeletionsErr = deletionsErr.Error()
	} else {
		cur.Deletions = append([]coreEUICCDeletionEntry(nil), deletions...)
		cur.DeletionsOK = true
		cur.DeletionsErr = ""
	}
	if setStale {
		cur.InventoryStaleErr = staleErr
	}
	rem.DetailsByEID[key] = &cur
}

func (ws *windowsDesktopWorkspace) refreshRemoteESIMAsync(forceCardRefresh bool) {
	if ws == nil || ws.comms == nil {
		return
	}
	snap := ws.comms.Snapshot()
	if !snap.Authenticated || snap.AuthSessionGen == 0 {
		return
	}
	authGen := snap.AuthSessionGen

	ws.mu.Lock()
	ws.remoteESIMLoading = true
	ws.remoteESIMReqSeq++
	reqSeq := ws.remoteESIMReqSeq
	selEID := ws.selectedRemoteESIMEID
	ws.mu.Unlock()
	ws.setESIMStatus("正在加载远程 Core eUICC 列表…")
	ws.scheduleRender()
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		entries, err := ws.comms.ListCoreEUICCs(ctx)
		if err != nil {
			ws.mu.Lock()
			if ws.remoteESIMReqSeq == reqSeq {
				ws.remoteESIMLoading = false
			}
			ws.mu.Unlock()
			ws.setESIMStatus("获取远程 eUICC 列表失败：" + err.Error())
			ws.scheduleRender()
			return
		}
		targetEID := selEID
		foundTarget := false
		for _, e := range entries {
			if targetEID != "" && strings.EqualFold(e.EUICC.EID, targetEID) {
				foundTarget = true
				targetEID = e.EUICC.EID
				break
			}
		}
		if (!foundTarget || targetEID == "") && len(entries) > 0 {
			targetEID = entries[0].EUICC.EID
		}

		var refreshCardErr error
		if forceCardRefresh && targetEID != "" {
			if refreshed, rErr := ws.comms.RefreshCoreEUICC(ctx, targetEID); rErr == nil {
				for i := range entries {
					if strings.EqualFold(entries[i].EUICC.EID, targetEID) {
						entries[i].EUICC = refreshed
						break
					}
				}
			} else {
				refreshCardErr = rErr
			}
		}
		var notifs []agentlink.EUICCNotificationEntry
		var archives []coreEUICCNotificationArchive
		var deletions []coreEUICCDeletionEntry
		var notifsErr, archivesErr, deletionsErr error
		if targetEID != "" {
			notifs, notifsErr = ws.comms.ListCoreEUICCNotifications(ctx, targetEID)
			archives, archivesErr = ws.comms.ListCoreEUICCNotificationArchives(ctx, targetEID)
			deletions, deletionsErr = ws.comms.ListCoreEUICCDeletions(ctx, targetEID)
		}

		curSnap := ws.comms.Snapshot()
		ws.mu.Lock()
		if !curSnap.Authenticated || curSnap.AuthSessionGen != authGen || ws.remoteESIMReqSeq != reqSeq {
			ws.mu.Unlock()
			return
		}
		prev := ws.remoteESIM
		details := make(map[string]*remoteEUICCDetailState)
		if prev != nil && prev.AuthSessionGen == authGen && prev.DetailsByEID != nil {
			for k, v := range prev.DetailsByEID {
				cp := *v
				details[k] = &cp
			}
		}
		next := &remoteESIMState{
			AuthSessionGen: authGen,
			Entries:        entries,
			DetailsByEID:   details,
			UpdatedAt:      time.Now(),
		}
		if prev != nil && prev.AuthSessionGen == authGen {
			next.ActiveJob = prev.ActiveJob
			next.ActiveJobOpID = prev.ActiveJobOpID
			next.ActiveJobEID = prev.ActiveJobEID
		}
		if targetEID != "" {
			staleErrStr := ""
			if refreshCardErr != nil {
				staleErrStr = refreshCardErr.Error()
			}
			ws.mergeRemoteDetailLocked(next, targetEID, notifs, notifsErr, archives, archivesErr, deletions, deletionsErr, forceCardRefresh, staleErrStr)
		}
		ws.remoteESIM = next
		needDetailEID := ""
		if ws.selectedRemoteESIMEID == "" {
			ws.selectedRemoteESIMEID = targetEID
		} else if !strings.EqualFold(ws.selectedRemoteESIMEID, targetEID) {
			if _, hasDetail := next.DetailsByEID[remoteEIDKey(ws.selectedRemoteESIMEID)]; !hasDetail {
				needDetailEID = ws.selectedRemoteESIMEID
			}
		}
		ws.remoteESIMLoading = false
		ws.mu.Unlock()

		var statusErrs []string
		if refreshCardErr != nil {
			statusErrs = append(statusErrs, "物理刷新失败："+refreshCardErr.Error())
		}
		if notifsErr != nil {
			statusErrs = append(statusErrs, "通知读取失败："+notifsErr.Error())
		}
		if archivesErr != nil {
			statusErrs = append(statusErrs, "归档读取失败："+archivesErr.Error())
		}
		if deletionsErr != nil {
			statusErrs = append(statusErrs, "删除记录读取失败："+deletionsErr.Error())
		}
		if len(statusErrs) > 0 {
			ws.setESIMStatus("远程 eUICC 刷新存在错误：" + strings.Join(statusErrs, "；"))
		} else {
			ws.setESIMStatus(fmt.Sprintf("已加载远程 Core eUICC（%d 个）", len(entries)))
		}
		ws.scheduleRender()
		if needDetailEID != "" {
			ws.refreshRemoteESIMDetailsAsync(needDetailEID)
		}
	})
}

func (ws *windowsDesktopWorkspace) refreshRemoteESIMDetailsAsync(eid string) {
	eid = strings.TrimSpace(eid)
	if eid == "" || ws == nil || ws.comms == nil {
		return
	}
	snap := ws.comms.Snapshot()
	if !snap.Authenticated || snap.AuthSessionGen == 0 {
		return
	}
	authGen := snap.AuthSessionGen
	eidKey := remoteEIDKey(eid)

	ws.mu.Lock()
	if ws.remoteESIMDetailSeq == nil {
		ws.remoteESIMDetailSeq = make(map[string]uint64)
	}
	ws.remoteESIMDetailSeq[eidKey]++
	detailSeq := ws.remoteESIMDetailSeq[eidKey]
	ws.mu.Unlock()

	ws.setESIMStatus("正在读取远程 eUICC 通知与删除归档…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		notifs, notifsErr := ws.comms.ListCoreEUICCNotifications(ctx, eid)
		archives, archivesErr := ws.comms.ListCoreEUICCNotificationArchives(ctx, eid)
		deletions, deletionsErr := ws.comms.ListCoreEUICCDeletions(ctx, eid)

		curSnap := ws.comms.Snapshot()
		ws.mu.Lock()
		if !curSnap.Authenticated || curSnap.AuthSessionGen != authGen ||
			ws.remoteESIM == nil || ws.remoteESIM.AuthSessionGen != authGen ||
			ws.remoteESIMDetailSeq[eidKey] != detailSeq {
			ws.mu.Unlock()
			return
		}
		ws.mergeRemoteDetailLocked(ws.remoteESIM, eid, notifs, notifsErr, archives, archivesErr, deletions, deletionsErr, false, "")
		isStillSelected := strings.EqualFold(ws.selectedRemoteESIMEID, eid)
		ws.mu.Unlock()

		if isStillSelected {
			var statusErrs []string
			if notifsErr != nil {
				statusErrs = append(statusErrs, "通知读取失败："+notifsErr.Error())
			}
			if archivesErr != nil {
				statusErrs = append(statusErrs, "归档读取失败："+archivesErr.Error())
			}
			if deletionsErr != nil {
				statusErrs = append(statusErrs, "删除记录读取失败："+deletionsErr.Error())
			}
			if len(statusErrs) > 0 {
				ws.setESIMStatus("远程 eUICC 详情拉取部分失败：" + strings.Join(statusErrs, "；"))
			} else {
				ws.setESIMStatus("远程 eUICC 通知与归档已更新")
			}
			ws.scheduleRender()
		}
	})
}

func (ws *windowsDesktopWorkspace) runRemoteESIMMutation(eid string, prof agentlink.EUICCProfileFact, action, nickname string) {
	ws.setESIMStatus(fmt.Sprintf("正在通过 Core 执行远程 eSIM %s…", action))
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 90*time.Second)
		defer cancel()
		resp, err := ws.comms.MutateCoreEUICCProfile(ctx, eid, prof.ICCID, action, prof.State, nickname, prof.Nickname)
		if err != nil {
			ws.setESIMStatus(fmt.Sprintf("远程 eSIM %s 失败：%v", action, err))
			return
		}
		if resp.Outcome == agentlink.EUICCProfileUncertain {
			ws.setESIMStatus(fmt.Sprintf("远程 eSIM %s 结果未确认 (%s)，正在刷新库存核对…", action, firstNonEmpty(resp.Code, "uncertain")))
		} else {
			ws.setESIMStatus(fmt.Sprintf("远程 eSIM %s 已提交 (%s)，正在刷新库存…", action, firstNonEmpty(string(resp.Outcome), "ok")))
		}
		ws.refreshRemoteESIMAsync(true)
	})
}

func (ws *windowsDesktopWorkspace) showRemoteESIMNicknameModal(eid string, prof agentlink.EUICCProfileFact) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	nickEntry := widget.NewEntry()
	nickEntry.SetText(prof.Nickname)
	dialog.ShowForm("修改远程 eSIM 昵称", "保存", "取消", []*widget.FormItem{
		widget.NewFormItem("Profile ICCID", guiLabel(middleRedactedICCID(prof.ICCID), false)),
		widget.NewFormItem("新昵称", nickEntry),
	}, func(confirmed bool) {
		if !confirmed {
			return
		}
		ws.runRemoteESIMMutation(eid, prof, "nickname", strings.TrimSpace(nickEntry.Text))
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showRemoteESIMPhysicalDeleteModal(eid string, prof agentlink.EUICCProfileFact) {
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
	permChk := widget.NewCheck("我已知悉该操作将通过 Core 从远程 eUICC 芯片永久物理删除此 Profile，不可撤销", nil)
	retainChk := widget.NewCheck("我已知悉删除通知将在卡内与 Core 永久归档，不会自动向运营商上报", nil)
	warn := guiStatus("高危不可逆操作：物理删除会永久移除该 Profile 并由 Core 归档签名删除通知与 SHA-256。", widget.DangerImportance)

	dialog.ShowCustomConfirm("远程物理删除 eSIM Profile（多重确认）", "确认物理删除", "取消", container.NewVBox(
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
			dialog.ShowError(fmt.Errorf("请勾选全部两项不可逆确认选项"), ws.ctrl.window)
			return
		}
		if strings.TrimSpace(confirmEntry.Text) != last4 {
			dialog.ShowError(fmt.Errorf("ICCID 末 4 位不匹配（请输入 %s）", last4), ws.ctrl.window)
			return
		}
		ws.setESIMStatus("正在向 Core 提交 ESIM_FINAL 物理删除请求…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 90*time.Second)
			defer cancel()
			res, err := ws.comms.DeleteCoreEUICCProfile(ctx, eid, iccid, newDesktopOpID("desktop-euicc-del"))
			if err != nil {
				ws.setESIMStatus("远程物理删除失败：" + err.Error())
				return
			}
			if res.Operation.State == "deleted" || res.Operation.State == "deleted_observed" {
				ws.setESIMStatus("远程物理删除已确认，删除通知已永久归档（投递状态：" + firstNonEmpty(res.Delivery, "pending_delivery") + "）")
			} else {
				ws.setESIMStatus(fmt.Sprintf("远程物理删除结果未确认 (%s · %s)，请使用“恢复并核对远程删除状态”核实",
					firstNonEmpty(res.Operation.State, "unknown"), firstNonEmpty(res.Operation.Code, "-")))
			}
			ws.refreshRemoteESIMAsync(true)
		})
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showRemoteESIMReplayModal(eid string, arch coreEUICCNotificationArchive) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	eid = strings.TrimSpace(eid)
	archEID := strings.TrimSpace(arch.EID)
	if archEID == "" || !strings.EqualFold(archEID, eid) {
		dialog.ShowError(fmt.Errorf("ESIM_FINAL：归档缺少有效 EID 或与目标 eUICC (%s) 不一致，已拒绝打开重放弹窗", eid), ws.ctrl.window)
		return
	}
	ws.mu.Lock()
	curSelected := ws.selectedRemoteESIMEID
	ws.mu.Unlock()
	if curSelected != "" && !strings.EqualFold(curSelected, eid) {
		dialog.ShowError(fmt.Errorf("目标 eUICC 已切换，请重新选择后再执行归档重放"), ws.ctrl.window)
		return
	}
	iccid := strings.TrimSpace(arch.Entry.ICCID)
	last4 := iccid
	if len(iccid) > 4 {
		last4 = iccid[len(iccid)-4:]
	}
	confirmEntry := widget.NewEntry()
	confirmEntry.SetPlaceHolder("输入 ICCID 末 4 位确认重放")
	opChk := widget.NewCheck("我已知悉向运营商 SM-DP+ 重放删除通知可能导致该号码/Profile 在运营商侧彻底注销或释放", nil)
	retChk := widget.NewCheck("我确认重放后仍永久保留此删除通知归档与回执（ESIM_FINAL）", nil)

	dialog.ShowCustomConfirm("手动重放 Core 归档删除通知（多重确认）", "确认发送重放", "取消", container.NewVBox(
		guiStatus("高危不可逆操作：仅当您明确需要向运营商上报已删除通知以释放/转移套餐时才可执行！", widget.DangerImportance),
		guiLabel(fmt.Sprintf("通知 #%d · %s · 接收方: %s · ICCID: %s", arch.Entry.SequenceNumber, arch.Entry.Event, arch.Entry.Address, middleRedactedICCID(iccid)), true),
		guiLabel("归档 SHA-256: "+arch.SHA256, false),
		widget.NewForm(widget.NewFormItem("ICCID 末 4 位", confirmEntry)),
		opChk,
		retChk,
	), func(ok bool) {
		if !ok {
			return
		}
		if !opChk.Checked || !retChk.Checked {
			dialog.ShowError(fmt.Errorf("请勾选全部两项确认选项"), ws.ctrl.window)
			return
		}
		if last4 != "" && strings.TrimSpace(confirmEntry.Text) != last4 {
			dialog.ShowError(fmt.Errorf("ICCID 末 4 位不匹配（请输入 %s）", last4), ws.ctrl.window)
			return
		}
		ws.setESIMStatus(fmt.Sprintf("正在通过 Core 手动重放通知 #%d…", arch.Entry.SequenceNumber))
		archCopy := arch
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 90*time.Second)
			defer cancel()
			state, err := ws.comms.ReplayCoreEUICCNotificationArchive(ctx, &archCopy, eid, archCopy.Entry.SequenceNumber, newDesktopOpID("desktop-euicc-replay"), archCopy.SHA256, iccid)
			if err != nil {
				ws.setESIMStatus("远程重放通知失败：" + err.Error())
				return
			}
			switch state {
			case "acknowledged":
				ws.setESIMStatus("远程归档通知重放已获接收方确认 (acknowledged)，归档继续永久保留")
			case "failed":
				ws.setESIMStatus("远程归档通知重放被接收方拒绝 (failed)，归档继续永久保留")
			default:
				ws.setESIMStatus(fmt.Sprintf("远程归档通知重放结果未确认 (%s)，请先核对运营商侧状态再决定是否重试", state))
			}
			ws.refreshRemoteESIMDetailsAsync(eid)
		})
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showRemoteESIMDownloadModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	ws.mu.Lock()
	eid := ws.selectedRemoteESIMEID
	ws.mu.Unlock()
	if eid == "" {
		dialog.ShowError(fmt.Errorf("请先选择目标远程 eUICC"), ws.ctrl.window)
		return
	}
	codeEntry := widget.NewEntry()
	codeEntry.SetPlaceHolder("LPA:1$smdp.example.com$MATCHING-ID")
	previewLbl := guiLabel("等待输入激活码（自动解析 SM-DP+ 与 Matching ID）", false)
	updatePreview := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			previewLbl.SetText("等待输入激活码（自动解析 SM-DP+ 与 Matching ID）")
			return
		}
		parsed, err := parseLPAActivationCode(raw)
		if err != nil {
			previewLbl.SetText("格式提示：" + err.Error())
			return
		}
		ccNote := "否"
		if parsed.ConfirmationRequired {
			ccNote = "需要确认码"
		}
		previewLbl.SetText(fmt.Sprintf("解析成功 · SM-DP+: %s · Matching ID: %s · 确认码: %s", parsed.SMDPAddress, parsed.MatchingID, ccNote))
	}
	codeEntry.OnChanged = updatePreview
	pasteBtn := widget.NewButtonWithIcon("从剪贴板粘贴激活码", theme.ContentPasteIcon(), func() {
		if ws.ctrl != nil && ws.ctrl.window != nil && ws.ctrl.window.Clipboard() != nil {
			codeEntry.SetText(strings.TrimSpace(ws.ctrl.window.Clipboard().Content()))
		}
	})
	ccEntry := widget.NewEntry()
	ccEntry.SetPlaceHolder("可选（若运营商要求）")
	imeiEntry := widget.NewEntry()
	imeiEntry.SetPlaceHolder("15 位 IMEI（Core 下载可选或必填取决于运营商）")
	genIMEIBtn := widget.NewButton("生成 IMEI", func() {
		if imei, err := clientproxy.GenerateValidIMEI(); err == nil {
			imeiEntry.SetText(imei)
		}
	})
	retainRecChk := widget.NewCheck("保留运营商恢复码 (retain_recovery_codes)", nil)

	var d dialog.Dialog
	cancelBtn := widget.NewButton("取消", func() {
		if d != nil {
			d.Hide()
		}
	})
	startBtn := widget.NewButtonWithIcon("开始远程下载", theme.DownloadIcon(), func() {
		code := strings.TrimSpace(codeEntry.Text)
		if _, err := parseLPAActivationCode(code); err != nil {
			dialog.ShowError(err, ws.ctrl.window)
			return
		}
		imei := strings.TrimSpace(imeiEntry.Text)
		if imei != "" && len(imei) != 15 {
			dialog.ShowError(fmt.Errorf("IMEI 必须为 15 位数字"), ws.ctrl.window)
			return
		}
		if d != nil {
			d.Hide()
		}
		opID := newDesktopOpID("desktop-euicc-dl")
		dlAuthGen := ws.comms.Snapshot().AuthSessionGen
		ws.setESIMStatus("正在向 Core 提交远程 eSIM 下载任务…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
			resp, err := ws.comms.StartCoreEUICCDownload(ctx, eid, coreEUICCDownloadStartReq{
				OperationID:         opID,
				ActivationCode:      code,
				ConfirmationCode:    strings.TrimSpace(ccEntry.Text),
				IMEI:                imei,
				RetainRecoveryCodes: retainRecChk.Checked,
			})
			cancel()
			if err != nil {
				ws.setESIMStatus("远程 eSIM 下载提交失败：" + err.Error())
				return
			}
			ws.mu.Lock()
			if ws.remoteESIM != nil && ws.remoteESIM.AuthSessionGen == dlAuthGen {
				ws.remoteESIM.ActiveJob = resp.Job
				ws.remoteESIM.ActiveJobOpID = firstNonEmpty(resp.OperationID, opID)
				ws.remoteESIM.ActiveJobEID = eid
			}
			ws.mu.Unlock()
			ws.scheduleRender()
			// Poll download status every 2s until terminal state.
			for {
				if baseCtx.Err() != nil || ws.closed.Load() {
					return
				}
				if curSnap := ws.comms.Snapshot(); !curSnap.Authenticated || curSnap.AuthSessionGen != dlAuthGen {
					return
				}
				select {
				case <-baseCtx.Done():
					return
				case <-time.After(2 * time.Second):
				}
				if curSnap := ws.comms.Snapshot(); !curSnap.Authenticated || curSnap.AuthSessionGen != dlAuthGen {
					return
				}
				pCtx, pCancel := context.WithTimeout(baseCtx, 15*time.Second)
				pResp, pErr := ws.comms.GetCoreEUICCDownloadStatus(pCtx, eid, firstNonEmpty(resp.OperationID, opID))
				pCancel()
				if pErr != nil {
					ws.setESIMStatus("查询远程下载状态异常：" + pErr.Error())
					return
				}
				ws.mu.Lock()
				if ws.remoteESIM != nil && ws.remoteESIM.AuthSessionGen == dlAuthGen {
					ws.remoteESIM.ActiveJob = pResp.Job
				}
				ws.mu.Unlock()
				if pResp.Job != nil {
					ws.setESIMStatus(fmt.Sprintf("远程 eSIM 下载：%s / %s (%s)", pResp.Job.State, pResp.Job.Stage, guiPresent(pResp.Job.Code)))
					if isESIMDownloadTerminal(pResp.Job.State) {
						ws.refreshRemoteESIMAsync(true)
						return
					}
				}
				ws.scheduleRender()
			}
		})
	})
	startBtn.Importance = widget.HighImportance

	content := container.NewVBox(
		guiLabel("通过 Core 向远程 eUICC 下载 eSIM Profile (EID: "+middleRedactedICCID(eid)+")", true),
		container.NewHBox(pasteBtn),
		widget.NewForm(
			widget.NewFormItem("激活码", codeEntry),
			widget.NewFormItem("确认码", ccEntry),
			widget.NewFormItem("IMEI", container.NewBorder(nil, nil, nil, genIMEIBtn, imeiEntry)),
		),
		previewLbl,
		retainRecChk,
		widget.NewSeparator(),
		container.NewHBox(layout.NewSpacer(), cancelBtn, startBtn),
	)
	d = dialog.NewCustomWithoutButtons("远程下载 eSIM Profile (Core)", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(580, 380))
	d.Show()
}

// --- Local eSIM Helpers (preserved & enhanced) ---

func (ws *windowsDesktopWorkspace) copyToClipboard(text, notice string) {
	if ws.ctrl != nil && ws.ctrl.window != nil && ws.ctrl.window.Clipboard() != nil {
		ws.ctrl.window.Clipboard().SetContent(text)
		ws.setESIMStatus(notice)
	}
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
	previewLbl := guiLabel("等待输入激活码（自动解析 SM-DP+ 与 Matching ID）", false)
	codeEntry.OnChanged = func(raw string) {
		if strings.TrimSpace(raw) == "" {
			previewLbl.SetText("等待输入激活码（自动解析 SM-DP+ 与 Matching ID）")
			return
		}
		parsed, err := parseLPAActivationCode(raw)
		if err != nil {
			previewLbl.SetText("格式提示：" + err.Error())
			return
		}
		ccNote := "否"
		if parsed.ConfirmationRequired {
			ccNote = "需要确认码"
		}
		previewLbl.SetText(fmt.Sprintf("解析成功 · SM-DP+: %s · Matching ID: %s · 确认码: %s", parsed.SMDPAddress, parsed.MatchingID, ccNote))
	}
	pasteBtn := widget.NewButtonWithIcon("从剪贴板粘贴激活码", theme.ContentPasteIcon(), func() {
		if ws.ctrl != nil && ws.ctrl.window != nil && ws.ctrl.window.Clipboard() != nil {
			codeEntry.SetText(strings.TrimSpace(ws.ctrl.window.Clipboard().Content()))
		}
	})
	ccEntry := widget.NewEntry()
	ccEntry.SetPlaceHolder("可选（若运营商要求）")
	imeiEntry := widget.NewEntry()
	imeiEntry.SetPlaceHolder("可选 15 位 IMEI")
	genIMEIBtn := widget.NewButton("生成 IMEI", func() {
		if imei, err := clientproxy.GenerateValidIMEI(); err == nil {
			imeiEntry.SetText(imei)
		}
	})
	proxySel := widget.NewSelect(proxyOpts, nil)
	proxySel.SetSelected(defaultProxyLabel)

	var d dialog.Dialog
	cancelBtn := widget.NewButton("取消", func() {
		if d != nil {
			d.Hide()
		}
	})
	startBtn := widget.NewButtonWithIcon("开始下载", theme.DownloadIcon(), func() {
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
		if d != nil {
			d.Hide()
		}
		ws.setESIMStatus("正在连接 SM-DP+ 下载 eSIM Profile…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 3*time.Minute)
			defer cancel()
			err := ws.withPausedLocalVoWiFi(ctx, stCopy.ReaderName, func(opCtx context.Context) error {
				_, dlErr := ws.downloadLocalESIMProfile(opCtx, stCopy, code, strings.TrimSpace(ccEntry.Text), strings.TrimSpace(imeiEntry.Text), prof)
				return dlErr
			})
			ws.mu.Lock()
			ws.activeLocalESIMDownloadOp = ""
			ws.activeLocalESIMDownloadStage = ""
			ws.mu.Unlock()
			if err != nil {
				ws.setESIMStatus("eSIM 下载失败：" + err.Error())
				ws.scheduleRender()
				return
			}
			ws.setESIMStatus("eSIM Profile 下载完成，正在刷新库存…")
			ws.refreshESIMInventoryAsync(stCopy.ReaderName, true)
		})
	})
	startBtn.Importance = widget.HighImportance

	content := container.NewVBox(
		container.NewHBox(pasteBtn),
		widget.NewForm(
			widget.NewFormItem("激活码 (LPA:1$...)", codeEntry),
			widget.NewFormItem("确认码 (可选)", ccEntry),
			widget.NewFormItem("IMEI (可选)", container.NewBorder(nil, nil, nil, genIMEIBtn, imeiEntry)),
			widget.NewFormItem("SM-DP+ 出口", proxySel),
		),
		previewLbl,
		widget.NewSeparator(),
		container.NewHBox(layout.NewSpacer(), cancelBtn, startBtn),
	)
	d = dialog.NewCustomWithoutButtons("本机下载 eSIM Profile (SM-DP+)", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(580, 390))
	d.Show()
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

	seqEntry := widget.NewEntry()
	seqEntry.SetPlaceHolder(fmt.Sprintf("请输入序号 %d 以确认重放", notif.SeqNumber))
	confirmChk := widget.NewCheck("我已知悉该操作将向运营商 SM-DP+ 重放已签名通知（可能导致运营商侧不可逆注销），且本地与卡内归档将继续保留", nil)

	dialog.ShowCustomConfirm("手动重放 eSIM 保留通知（多重确认）", "确认发送重放", "取消", container.NewVBox(
		guiStatus("高危不可逆操作：删除通知默认不会自动发送；仅当您需要向运营商上报已删除通知以释放/重新激活 eSIM 时才可执行。", widget.DangerImportance),
		guiLabel(fmt.Sprintf("目标通知 #%d · %s · 接收方: %s · ICCID: %s", notif.SeqNumber, strings.ToUpper(notif.Operation), notif.Address, middleRedactedICCID(notif.ICCID)), true),
		widget.NewForm(
			widget.NewFormItem("确认序号", seqEntry),
			widget.NewFormItem("SM-DP+ 出口", proxySel),
		),
		confirmChk,
	), func(confirmed bool) {
		if !confirmed {
			return
		}
		if !confirmChk.Checked {
			dialog.ShowError(fmt.Errorf("请先勾选不可逆重放风险确认"), ws.ctrl.window)
			return
		}
		if strings.TrimSpace(seqEntry.Text) != fmt.Sprintf("%d", notif.SeqNumber) {
			dialog.ShowError(fmt.Errorf("序号不匹配，请输入 %d", notif.SeqNumber), ws.ctrl.window)
			return
		}
		prof, ok := proxyMap[proxySel.Selected]
		if !ok {
			dialog.ShowError(fmt.Errorf("所选 SM-DP+ 出口无效"), ws.ctrl.window)
			return
		}
		ws.setESIMStatus(fmt.Sprintf("正在手动重放通知 #%d…", notif.SeqNumber))
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
			defer cancel()
			if _, err := ws.replayLocalESIMNotification(ctx, st, notif, prof); err != nil {
				ws.setESIMStatus("手动重放通知失败：" + err.Error())
			} else {
				ws.setESIMStatus("通知重放已获得 SM-DP+ 确认；签名归档与回执继续永久保留")
			}
			ws.refreshESIMInventoryAsync(st.ReaderName, true)
		})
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

	confirmChk := widget.NewCheck("我已核实此前重放结果未知，明确要求使用原 OperationID 强制重试发送", nil)
	dialog.ShowCustomConfirm("强制重试未确认 eSIM 通知重放", "强制重试", "取消", container.NewVBox(
		guiStatus(fmt.Sprintf("警告：原重放操作 %s (#%d) 状态为 %s，可能已被 SM-DP+ 接收。", intent.OperationID, intent.SequenceNumber, intent.State), widget.DangerImportance),
		widget.NewForm(widget.NewFormItem("SM-DP+ 出口", proxySel)),
		confirmChk,
	), func(confirmed bool) {
		if !confirmed {
			return
		}
		if !confirmChk.Checked {
			dialog.ShowError(fmt.Errorf("请勾选强制重试确认框"), ws.ctrl.window)
			return
		}
		prof, ok := proxyMap[proxySel.Selected]
		if !ok {
			dialog.ShowError(fmt.Errorf("所选 SM-DP+ 出口无效"), ws.ctrl.window)
			return
		}
		ws.setESIMStatus(fmt.Sprintf("正在强制重试未确认通知重放 %s…", intent.OperationID))
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
			defer cancel()
			if _, err := ws.replayLocalESIMNotificationWithOptions(ctx, st, notif, prof, intent.OperationID, true); err != nil {
				ws.setESIMStatus("强制重试重放失败：" + err.Error())
			} else {
				ws.setESIMStatus("强制重试重放已获确认；归档继续永久保留")
			}
			ws.refreshESIMInventoryAsync(st.ReaderName, true)
		})
	}, ws.ctrl.window)
}
