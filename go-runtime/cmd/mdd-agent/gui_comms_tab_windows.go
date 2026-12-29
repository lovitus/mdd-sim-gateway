//go:build gui && windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

func (ws *windowsDesktopWorkspace) initCommsWidgets() {
	ws.localVoWiFiBarBox = container.NewVBox()
	ws.localVoWiFiBarBox.Hide()
	ws.lineSelect = widget.NewSelect([]string{"未登录或暂无线路"}, func(label string) {
		ws.mu.Lock()
		opt, ok := ws.lineOptionByLabel[label]
		if ok {
			ws.selectedLineID = opt.LineID
			ws.selectedLineSource = opt.Source
			ws.selectedLineICCID = opt.CardID
			ws.selectedLineSessionGen = opt.SessionGeneration
			ws.selectedLineMissing = false
			if !ws.suppressSelectRender.Load() {
				ws.userSelectedLine = true
			}
		}
		ws.mu.Unlock()
		if !ws.suppressSelectRender.Load() && ws.comms != nil {
			ws.renderCommsViews(ws.mergedCommsState(ws.comms.Snapshot()))
		}
	})
	ws.lineStatusBadge = guiStatus("线路状态：未登录或暂无线路", widget.MediumImportance)
	ws.callModeSelect = widget.NewSelect([]string{"VoWiFi", "Cellular (4G)"}, nil)
	ws.callModeSelect.SetSelected("VoWiFi")
	ws.callModeSelect.OnChanged = func(val string) {
		ws.mu.Lock()
		if val == "Cellular (4G)" {
			ws.selectedCallMode = "cellular"
		} else {
			ws.selectedCallMode = "vowifi"
		}
		ws.mu.Unlock()
		if !ws.suppressSelectRender.Load() && ws.comms != nil {
			ws.renderCommsViews(ws.mergedCommsState(ws.comms.Snapshot()))
		}
	}

	ws.playbackSelect = widget.NewSelect([]string{"默认扬声器"}, nil)
	ws.playbackSelect.SetSelected("默认扬声器")
	ws.playbackSelect.OnChanged = func(string) {
		if !ws.refreshingAudio.Load() {
			ws.syncAndSaveAudioEndpoints()
		}
	}
	ws.captureSelect = widget.NewSelect([]string{"默认麦克风"}, nil)
	ws.captureSelect.SetSelected("默认麦克风")
	ws.captureSelect.OnChanged = func(string) {
		if !ws.refreshingAudio.Load() {
			ws.syncAndSaveAudioEndpoints()
		}
	}

	ws.dialEntry = widget.NewEntry()
	ws.dialEntry.SetPlaceHolder("输入 E.164 号码 (如 +447...) 或短号")
	ws.callBtn = widget.NewButtonWithIcon("拨号", theme.MediaPlayIcon(), ws.startOutboundCall)
	ws.callBtn.Importance = widget.HighImportance
	ws.dialReadinessHint = guiStatus("", widget.WarningImportance)
	ws.dialReadinessHint.Hide()

	ws.activeCallLabel = guiLabel("当前无通话", false)
	ws.muteBtn = widget.NewButtonWithIcon("静音", theme.VolumeMuteIcon(), ws.toggleMute)
	ws.reconcileCallBtn = widget.NewButtonWithIcon("核对状态", theme.ViewRefreshIcon(), ws.reconcileCurrentCall)
	ws.hangupBtn = widget.NewButtonWithIcon("挂断", theme.MediaStopIcon(), ws.hangupCurrentCall)
	ws.hangupBtn.Importance = widget.DangerImportance
	ws.secondaryCallsBox = container.NewVBox()
	ws.activeCallBox = container.NewVBox(
		ws.activeCallLabel,
		container.NewHBox(ws.muteBtn, ws.reconcileCallBtn, ws.hangupBtn),
		ws.secondaryCallsBox,
	)
	ws.activeCallBox.Hide()
	ws.callStatusLabel = guiLabel("", false)
	ws.recentCallsBox = container.NewVBox(guiLabel("登录后或本机 VoWiFi 通话后显示最近通话", false))

	ws.smsSearchEntry = widget.NewEntry()
	ws.smsSearchEntry.SetPlaceHolder("搜索号码、内容、线路名或 ICCID…")
	ws.smsSearchEntry.OnChanged = func(string) {
		if !ws.suppressSelectRender.Load() && ws.comms != nil {
			ws.mu.Lock()
			ws.lastRenderedDigest = ""
			ws.mu.Unlock()
			ws.renderSMSViews(ws.mergedCommsState(ws.comms.Snapshot()))
		}
	}
	ws.convoListBox = container.NewVBox(guiLabel("登录后显示实时短信会话", false))
	ws.threadBox = container.NewVBox(guiLabel("选择会话或直接发送新短信", false))
	ws.smsReplyLineLbl = guiLabel("当前发送线路：未选择", false)
	ws.smsTransportSel = widget.NewSelect([]string{"自动 (Auto)", "VoWiFi", "Cellular"}, nil)
	ws.smsTransportSel.SetSelected("自动 (Auto)")
	ws.smsTransportSel.OnChanged = func(val string) {
		ws.mu.Lock()
		switch val {
		case "VoWiFi":
			ws.selectedSMSMode = "vowifi"
		case "Cellular":
			ws.selectedSMSMode = "cellular"
		default:
			ws.selectedSMSMode = "auto"
		}
		ws.mu.Unlock()
	}
	ws.smsRecipientEntry = widget.NewEntry()
	ws.smsRecipientEntry.SetPlaceHolder("收件人号码 (+E.164 或短号)")
	ws.smsRecipientEntry.OnChanged = func(string) {
		if !ws.suppressSelectRender.Load() && ws.comms != nil {
			ws.updateSMSUncertainBanner(ws.mergedCommsState(ws.comms.Snapshot()))
		}
	}
	ws.smsBodyEntry = widget.NewMultiLineEntry()
	ws.smsBodyEntry.SetPlaceHolder("输入短信内容")
	ws.smsBodyEntry.SetMinRowsVisible(3)
	ws.smsSendBtn = widget.NewButtonWithIcon("发送短信", theme.MailSendIcon(), ws.sendSMS)
	ws.smsSendBtn.Importance = widget.HighImportance
	ws.smsUncertainBanner = guiStatus("", widget.WarningImportance)
	ws.smsUncertainBanner.Hide()
	ws.smsStatusLabel = guiLabel("", false)
}

func (ws *windowsDesktopWorkspace) buildCommsTab() fyne.CanvasObject {
	keypadButtons := []fyne.CanvasObject{}
	for _, digit := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "*", "0", "#"} {
		d := digit
		keypadButtons = append(keypadButtons, widget.NewButton(d, func() {
			st := ws.mergedCommsState(ws.comms.Snapshot())
			primary := ws.resolveDisplayedPrimaryCall(st)
			if primary != nil && primary.Phase == "active" {
				active := *primary
				ws.launchBG(func(baseCtx context.Context) {
					ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
					defer cancel()
					var err error
					if active.Source == "local" && ws.localVoWiFi != nil {
						err = ws.localVoWiFi.SendDTMF(ctx, active.LineID, active.CallID, d)
					} else {
						err = ws.comms.SendCallDTMF(ctx, active.LineID, active.CallID, d)
					}
					if err != nil {
						ws.setCallStatus(err.Error())
					}
				})
				return
			}
			ws.dialEntry.SetText(ws.dialEntry.Text + d)
		}))
	}
	keypad := container.NewGridWithColumns(3, keypadButtons...)

	refreshAudioBtn := widget.NewButtonWithIcon("刷新音频设备", theme.ViewRefreshIcon(), func() {
		ws.launchBG(func(context.Context) {
			ws.refreshAudioEndpoints()
		})
	})
	ws.probeAudioBtn = widget.NewButtonWithIcon("测试音频", theme.VolumeUpIcon(), ws.probeAudioEndpoints)
	linesDirBtn := widget.NewButtonWithIcon("线路目录与托管", theme.ListIcon(), ws.showLinesDirectoryModal)

	dialPlusBtn := widget.NewButton("+", func() {
		ws.dialEntry.SetText(ws.dialEntry.Text + "+")
	})
	dialBackBtn := widget.NewButtonWithIcon("退格", theme.NavigateBackIcon(), func() {
		r := []rune(ws.dialEntry.Text)
		if len(r) > 0 {
			ws.dialEntry.SetText(string(r[:len(r)-1]))
		}
	})
	dialClearBtn := widget.NewButton("清空", func() {
		ws.dialEntry.SetText("")
	})
	dialToSMSBtn := widget.NewButton("发短信", func() {
		num := strings.TrimSpace(ws.dialEntry.Text)
		ws.resetSMSCompose()
		if num != "" {
			ws.smsRecipientEntry.SetText(num)
			ws.smsStatusLabel.SetText("已从拨号盘填入号码：" + num)
		}
	})
	allCallsBtn := widget.NewButton("全部记录", ws.showFullCallHistoryModal)

	dialerCard := container.NewVBox(
		ws.localVoWiFiBarBox,
		container.NewBorder(nil, nil, guiInlineLabel("语音拨号与音频", true), linesDirBtn, nil),
		widget.NewForm(
			widget.NewFormItem("线路", ws.lineSelect),
			widget.NewFormItem("通路", ws.callModeSelect),
			widget.NewFormItem("扬声器", ws.playbackSelect),
			widget.NewFormItem("麦克风", ws.captureSelect),
		),
		ws.lineStatusBadge,
		container.NewHBox(refreshAudioBtn, ws.probeAudioBtn),
		ws.dialEntry,
		container.NewGridWithColumns(4, dialPlusBtn, dialBackBtn, dialClearBtn, dialToSMSBtn),
		keypad,
		container.NewHBox(ws.callBtn),
		ws.dialReadinessHint,
		ws.activeCallBox,
		ws.callStatusLabel,
		widget.NewSeparator(),
		container.NewBorder(nil, nil, guiInlineLabel("最近通话 (点击回填号码)", true), allCallsBtn, nil),
		ws.recentCallsBox,
	)

	newSMSBtn := widget.NewButtonWithIcon("新短信", theme.ContentAddIcon(), ws.resetSMSCompose)
	markReadBtn := widget.NewButton("全部标为已读", func() {
		var st desktopCommsState
		if ws.comms != nil {
			st = ws.comms.Snapshot()
		}
		if _, err := ws.getAttentionStore().ClearAllSMSForOwner(st.Authenticated, st.CoreOwnerKey); err != nil {
			ws.smsStatusLabel.SetText("未读短信存储异常，无法标记已读：" + err.Error())
			ws.renderNow()
			return
		}
		if st.Authenticated && ws.comms != nil {
			ws.comms.MarkAllSMSRead()
		}
		ws.renderNow()
	})
	smsCard := container.NewVBox(
		container.NewBorder(nil, nil, guiInlineLabel("短信收发", true), container.NewHBox(newSMSBtn, markReadBtn), nil),
		ws.smsSearchEntry,
		guiLabel("会话列表", true),
		ws.convoListBox,
		widget.NewSeparator(),
		guiLabel("消息记录", true),
		ws.threadBox,
		widget.NewSeparator(),
		ws.smsReplyLineLbl,
		widget.NewForm(
			widget.NewFormItem("传输", ws.smsTransportSel),
			widget.NewFormItem("号码", ws.smsRecipientEntry),
			widget.NewFormItem("内容", ws.smsBodyEntry),
		),
		ws.smsUncertainBanner,
		container.NewHBox(ws.smsSendBtn),
		ws.smsStatusLabel,
	)

	split := container.NewHSplit(container.NewScroll(dialerCard), container.NewScroll(smsCard))
	split.Offset = 0.42
	return split
}

func (ws *windowsDesktopWorkspace) getSelectedCallMode() string {
	ws.mu.Lock()
	mode := ws.selectedCallMode
	ws.mu.Unlock()
	if mode == "" {
		return "vowifi"
	}
	return mode
}

func evaluateDialReadiness(st desktopCommsState, opt desktopLineOption, hasLine bool, callMode string) (bool, string) {
	if !hasLine {
		if !st.Authenticated {
			return false, "请登录 Core 或在「设备与4G」启动本机 VoWiFi 线路后再拨号"
		}
		return false, "当前无可用线路"
	}
	if opt.Source == "local" {
		if !opt.VoWiFiReady {
			return false, fmt.Sprintf("本机线路 %s 尚未注册就绪 (%s)", opt.Name, firstNonEmpty(opt.LocalDetail, opt.LocalState))
		}
		return true, ""
	}
	if !st.Authenticated {
		return false, "请先登录 Core 操作员会话后再拨号"
	}
	if !opt.Enabled {
		return false, fmt.Sprintf("线路 %s 已禁用", opt.Name)
	}
	if callMode == "cellular" {
		if !opt.CellularCall {
			reason := fmt.Sprintf("线路 %s 的 4G 语音未就绪", opt.Name)
			if opt.BlockedSummary != "" {
				reason += "（" + opt.BlockedSummary + "）"
			}
			return false, reason
		}
		return true, ""
	}
	if !opt.VoWiFiReady {
		reason := fmt.Sprintf("线路 %s 的 VoWiFi 未就绪", opt.Name)
		if opt.BlockedSummary != "" {
			reason += "（" + opt.BlockedSummary + "）"
		}
		return false, reason
	}
	return true, ""
}

func selectActiveCallForLine(coreCall *activeCallSession, localCalls []activeCallSession, selSource, selLineID string) *activeCallSession {
	switch selSource {
	case "local":
		for i := range localCalls {
			if localCalls[i].LineID == selLineID {
				cp := localCalls[i]
				return &cp
			}
		}
		return nil
	case "core":
		if coreCall != nil {
			cp := *coreCall
			return &cp
		}
		return nil
	default:
		if coreCall != nil {
			cp := *coreCall
			return &cp
		}
		if len(localCalls) > 0 {
			cp := localCalls[0]
			return &cp
		}
		return nil
	}
}

func (ws *windowsDesktopWorkspace) resolveDisplayedPrimaryCall(st desktopCommsState) *activeCallSession {
	if st.ActiveCall != nil {
		cp := *st.ActiveCall
		return &cp
	}
	if st.CoreActiveCall != nil {
		cp := *st.CoreActiveCall
		return &cp
	}
	if len(st.LocalActiveCalls) > 0 {
		cp := st.LocalActiveCalls[0]
		return &cp
	}
	return nil
}

func formatActiveCallSummary(call *activeCallSession, now time.Time) string {
	if call == nil {
		return "当前无通话"
	}
	elapsed := "00:00"
	if call.Phase == "active" && !call.StartedAt.IsZero() {
		secs := int(now.Sub(call.StartedAt).Seconds())
		if secs < 0 {
			secs = 0
		}
		elapsed = fmt.Sprintf("%02d:%02d", secs/60, secs%60)
	}
	muteBadge := ""
	if call.Muted {
		muteBadge = " · 已静音"
	}
	srcLabel := "Core"
	if call.Source == "local" {
		srcLabel = "本机"
	}
	return fmt.Sprintf("[%s · %s · %s] %s · %s · 状态：%s · TX %d / RX %d 帧%s · %s",
		srcLabel, call.LineID, strings.ToUpper(call.Mode), call.Peer, elapsed, call.Phase,
		call.MediaStats.CaptureCallbacks, call.MediaStats.PlayedFrames,
		muteBadge, call.Message)
}

func (ws *windowsDesktopWorkspace) updateActiveCallLabelFromEngine() {
	if ws == nil || ws.comms == nil || ws.activeCallLabel == nil {
		return
	}
	st := ws.mergedCommsState(ws.comms.Snapshot())
	primary := ws.resolveDisplayedPrimaryCall(st)
	if primary == nil {
		ws.syncCallTicker(nil)
		return
	}
	ws.activeCallLabel.SetText(formatActiveCallSummary(primary, time.Now()))
}

func formatDesktopLineOptionLabel(opt desktopLineOption) string {
	parts := []string{firstNonEmpty(opt.Name, opt.LineID)}
	if msisdn := strings.TrimSpace(opt.MSISDN); msisdn != "" && !strings.Contains(parts[0], msisdn) {
		parts = append(parts, msisdn)
	}
	if cardID := strings.TrimSpace(opt.CardID); cardID != "" {
		parts = append(parts, middleRedactedICCID(cardID))
	}
	status := "[未就绪]"
	switch {
	case !opt.Enabled:
		status = "[已禁用]"
	case opt.VoWiFiReady && opt.CellularCall:
		status = "[VoWiFi+4G 就绪]"
	case opt.VoWiFiReady:
		status = "[VoWiFi 就绪]"
	case opt.CellularCall:
		status = "[4G 就绪]"
	case opt.VoWiFiSMS || opt.CellularSMS:
		status = "[短信就绪]"
	}
	return strings.Join(parts, " · ") + " " + status
}

func (ws *windowsDesktopWorkspace) renderCommsViews(st desktopCommsState) {
	ws.suppressSelectRender.Store(true)
	defer ws.suppressSelectRender.Store(false)

	// Lines selector update (preserve explicit user selection; require explicit
	// reselection without silent cross-source fallback if chosen line disappears, H12).
	lineLabels := make([]string, 0, len(st.Lines))
	newMap := make(map[string]desktopLineOption, len(st.Lines))
	selectedLabel := ""
	ws.mu.Lock()
	curLineID := ws.selectedLineID
	curSource := ws.selectedLineSource
	curICCID := ws.selectedLineICCID
	curSessGen := ws.selectedLineSessionGen
	curMissing := ws.selectedLineMissing
	userPicked := ws.userSelectedLine
	ws.mu.Unlock()
	for _, opt := range st.Lines {
		baseLabel := formatDesktopLineOptionLabel(opt)
		label := baseLabel
		if _, exists := newMap[label]; exists {
			label = fmt.Sprintf("%s (%s)", baseLabel, opt.LineID)
		}
		lineLabels = append(lineLabels, label)
		newMap[label] = opt
		// H5 + H12: Once an explicit selection has been marked missing/unbound
		// (SIM swap, reader offline, or clicking a legacy empty-CardID local
		// thread), never silently re-bind it during background rendering;
		// require explicit operator reselection.
		if !(userPicked && curMissing) &&
			opt.LineID == curLineID &&
			(curSource == "" || opt.Source == curSource) &&
			(curICCID == "" || opt.CardID == curICCID) &&
			(curSessGen == "" || opt.SessionGeneration == curSessGen) {
			selectedLabel = label
		}
	}
	hasSelectedLine := len(st.Lines) > 0
	lineDisappeared := false
	if len(lineLabels) == 0 {
		if userPicked && curLineID != "" {
			// H5: Preserve missing-selection guard across transient empty-line snapshots
			// so a later different line/SIM can never silently become selected.
			lineDisappeared = true
			lineLabels = []string{"所选线路已离线 — 请重新选择线路"}
			selectedLabel = lineLabels[0]
			hasSelectedLine = false
			ws.mu.Lock()
			ws.selectedLineMissing = true
			ws.mu.Unlock()
		} else {
			lineLabels = []string{"未登录或暂无线路"}
			selectedLabel = lineLabels[0]
			hasSelectedLine = false
			ws.mu.Lock()
			ws.selectedLineID = ""
			ws.selectedLineSource = ""
			ws.selectedLineICCID = ""
			ws.selectedLineSessionGen = ""
			ws.selectedLineMissing = false
			ws.mu.Unlock()
		}
	} else if selectedLabel == "" {
		if userPicked && curLineID != "" {
			// H12 + H5: User explicitly picked a line/SIM that disappeared or swapped identity;
			// NEVER silently fall back to another line or swapped SIM.
			lineDisappeared = true
			hasSelectedLine = false
			missingLabel := "所选线路或 SIM 身份已变更 — 请重新选择线路"
			lineLabels = append([]string{missingLabel}, lineLabels...)
			selectedLabel = missingLabel
			ws.mu.Lock()
			ws.selectedLineMissing = true
			ws.mu.Unlock()
		} else {
			selectedLabel = lineLabels[0]
			firstOpt := newMap[selectedLabel]
			ws.mu.Lock()
			ws.selectedLineID = firstOpt.LineID
			ws.selectedLineSource = firstOpt.Source
			ws.selectedLineICCID = firstOpt.CardID
			ws.selectedLineSessionGen = firstOpt.SessionGeneration
			ws.selectedLineMissing = false
			ws.mu.Unlock()
		}
	} else if !userPicked {
		curOpt := newMap[selectedLabel]
		firstOpt := newMap[lineLabels[0]]
		curReady := curOpt.Enabled && (curOpt.VoWiFiReady || curOpt.CellularCall)
		firstReady := firstOpt.Enabled && (firstOpt.VoWiFiReady || firstOpt.CellularCall)
		if !curReady && firstReady {
			selectedLabel = lineLabels[0]
			ws.mu.Lock()
			ws.selectedLineID = firstOpt.LineID
			ws.selectedLineSource = firstOpt.Source
			ws.selectedLineICCID = firstOpt.CardID
			ws.selectedLineSessionGen = firstOpt.SessionGeneration
			ws.selectedLineMissing = false
			ws.mu.Unlock()
		}
	}
	ws.mu.Lock()
	ws.lineOptionByLabel = newMap
	ws.mu.Unlock()
	if !equalStringSlices(ws.lineSelect.Options, lineLabels) {
		ws.lineSelect.Options = lineLabels
		ws.lineSelect.Refresh()
	}
	if ws.lineSelect.Selected != selectedLabel {
		ws.lineSelect.SetSelected(selectedLabel)
	}

	selectedOpt, optOK := newMap[selectedLabel]
	hasSelectedLine = hasSelectedLine && optOK && !lineDisappeared
	callMode := ws.getSelectedCallMode()
	dialReady, dialHint := evaluateDialReadiness(st, selectedOpt, hasSelectedLine, callMode)
	if lineDisappeared {
		dialReady = false
		dialHint = "先前选择的线路已离线或切换模式，请手动重新选择线路"
	}
	if !hasSelectedLine {
		ws.lineStatusBadge.Importance = widget.MediumImportance
		if lineDisappeared {
			ws.lineStatusBadge.Importance = widget.WarningImportance
			ws.lineStatusBadge.SetText("线路状态：所选线路已离线，请重新选择")
		} else {
			ws.lineStatusBadge.SetText("线路状态：未登录或暂无线路")
		}
	} else if selectedOpt.Source == "local" {
		if selectedOpt.VoWiFiReady {
			ws.lineStatusBadge.Importance = widget.SuccessImportance
			ws.lineStatusBadge.SetText("线路状态：[本机 VoWiFi] 已注册就绪（离线可用）")
		} else {
			ws.lineStatusBadge.Importance = widget.WarningImportance
			ws.lineStatusBadge.SetText(fmt.Sprintf("线路状态：[本机 VoWiFi] %s", firstNonEmpty(selectedOpt.LocalDetail, selectedOpt.LocalState)))
		}
	} else {
		vwText := "未就绪"
		if selectedOpt.VoWiFiReady {
			vwText = "就绪"
		}
		cellText := "未就绪"
		if selectedOpt.CellularCall {
			cellText = "就绪"
		}
		if dialReady {
			ws.lineStatusBadge.Importance = widget.SuccessImportance
		} else {
			ws.lineStatusBadge.Importance = widget.WarningImportance
		}
		statusLine := fmt.Sprintf("线路状态：VoWiFi %s · 4G 语音 %s", vwText, cellText)
		if selectedOpt.EgressCountry != "" {
			statusLine += " · 出口:" + strings.ToUpper(selectedOpt.EgressCountry)
		}
		if !dialReady && selectedOpt.BlockedSummary != "" {
			statusLine += " · 阻塞:" + selectedOpt.BlockedSummary
		}
		ws.lineStatusBadge.SetText(statusLine)
	}
	ws.lineStatusBadge.Refresh()
	if ws.smsReplyLineLbl != nil {
		if !hasSelectedLine || lineDisappeared {
			ws.smsReplyLineLbl.SetText("当前发送线路：未绑定可用线路（请在上方选择线路）")
		} else {
			ws.smsReplyLineLbl.SetText("当前发送线路：" + formatDesktopLineOptionLabel(selectedOpt))
		}
	}

	// Active call panel: keep Core and Local active calls strictly separated,
	// bind primary controls to the selected source's active call, and render
	// explicit per-call cards for any simultaneous other-source calls.
	primary := ws.resolveDisplayedPrimaryCall(st)
	ws.mu.Lock()
	if primary != nil {
		cp := *primary
		ws.primaryActiveCall = &cp
	} else {
		ws.primaryActiveCall = nil
	}
	ws.mu.Unlock()

	ws.syncCallTicker(primary)
	if st.ActiveCall != nil {
		ws.callBtn.Disable()
		ws.dialReadinessHint.Hide()
	} else if dialReady {
		ws.callBtn.Enable()
		ws.dialReadinessHint.Hide()
	} else {
		ws.callBtn.Disable()
		ws.dialReadinessHint.SetText(dialHint)
		ws.dialReadinessHint.Show()
	}
	if ws.smsSendBtn != nil {
		ws.mu.Lock()
		smsSending := ws.smsSending
		ws.mu.Unlock()
		if !hasSelectedLine || lineDisappeared || smsSending {
			ws.smsSendBtn.Disable()
		} else {
			ws.smsSendBtn.Enable()
		}
	}

	if primary != nil {
		ws.activeCallBox.Show()
		ws.activeCallLabel.SetText(formatActiveCallSummary(primary, time.Now()))
		if primary.Muted {
			ws.muteBtn.SetText("取消静音")
		} else {
			ws.muteBtn.SetText("静音")
		}
		// Render any simultaneous calls from other sources/lines with explicit source/line/callID bindings.
		var others []activeCallSession
		if st.CoreActiveCall != nil && (primary.Source != "core" || primary.LineID != st.CoreActiveCall.LineID || primary.CallID != st.CoreActiveCall.CallID) {
			others = append(others, *st.CoreActiveCall)
		}
		for _, lc := range st.LocalActiveCalls {
			if primary.Source == "local" && primary.LineID == lc.LineID && primary.CallID == lc.CallID {
				continue
			}
			others = append(others, lc)
		}
		if ws.secondaryCallsBox != nil {
			var secObjs []fyne.CanvasObject
			for _, oc := range others {
				target := oc
				muteText := "静音"
				if target.Muted {
					muteText = "取消静音"
				}
				mBtn := widget.NewButton(muteText, func() { ws.toggleMuteTarget(target) })
				hBtn := widget.NewButton("挂断", func() { ws.hangupTargetCall(target) })
				hBtn.Importance = widget.DangerImportance
				secObjs = append(secObjs, widget.NewSeparator(), guiLabel(formatActiveCallSummary(&target, time.Now()), false), container.NewHBox(mBtn, hBtn))
			}
			ws.secondaryCallsBox.Objects = secObjs
			ws.secondaryCallsBox.Refresh()
		}
	} else {
		if ws.secondaryCallsBox != nil && len(ws.secondaryCallsBox.Objects) > 0 {
			ws.secondaryCallsBox.Objects = nil
			ws.secondaryCallsBox.Refresh()
		}
		ws.activeCallBox.Hide()
	}

	ws.renderRecentCalls(st)
	ws.renderSMSViews(st)
}

func (ws *windowsDesktopWorkspace) renderRecentCalls(st desktopCommsState) {
	if ws.recentCallsBox == nil {
		return
	}
	limit := min(15, len(st.Calls))
	sigParts := []string{fmt.Sprintf("auth=%t;n=%d", st.Authenticated, limit)}
	for i := 0; i < limit; i++ {
		c := st.Calls[i]
		sigParts = append(sigParts, fmt.Sprintf("%s:%s:%s:%s", c.ID, c.CallID, c.Status, c.Peer))
	}
	sig := strings.Join(sigParts, "|")
	ws.mu.Lock()
	unchanged := ws.lastRecentCallsDigest == sig
	if !unchanged {
		ws.lastRecentCallsDigest = sig
	}
	ws.mu.Unlock()
	if unchanged {
		return
	}

	if !st.Authenticated && limit == 0 {
		ws.recentCallsBox.Objects = []fyne.CanvasObject{guiLabel("登录后或本机 VoWiFi 通话后显示最近通话（最多 15 条）", false)}
		ws.recentCallsBox.Refresh()
		return
	}
	if limit == 0 {
		ws.recentCallsBox.Objects = []fyne.CanvasObject{guiLabel("暂无最近通话记录", false)}
		ws.recentCallsBox.Refresh()
		return
	}
	objs := make([]fyne.CanvasObject, 0, limit)
	lineNameByID := make(map[string]string, len(st.Lines))
	for _, l := range st.Lines {
		lineNameByID[l.LineID] = l.Name
	}
	for i := 0; i < limit; i++ {
		rec := st.Calls[i]
		dir := "呼出"
		if rec.Direction == "in" {
			dir = "呼入"
		}
		isMissed := strings.EqualFold(rec.Status, "missed") || strings.EqualFold(rec.Status, "no_answer")
		if isMissed {
			dir = "未接"
		}
		peer := firstNonEmpty(compactPeerForDisplay(rec.Peer), "未知号码")
		ts := rec.StartedAt
		if ts.IsZero() && rec.EndedAt != nil {
			ts = *rec.EndedAt
		}
		tsText := "-- --:--"
		if !ts.IsZero() {
			tsText = ts.Local().Format("01-02 15:04")
		}
		durText := formatCallDuration(rec)
		lineName := truncateRunes(firstNonEmpty(lineNameByID[rec.LineID], rec.LineID), 16)
		label := truncateRunes(fmt.Sprintf("[%s %s] %s · %s · %s (%s)", dir, tsText, peer, lineName, firstNonEmpty(rec.Status, "unknown"), durText), 46)
		targetPeer := strings.TrimSpace(rec.Peer)
		btn := widget.NewButton(label, func() {
			if targetPeer == "" {
				return
			}
			ws.dialEntry.SetText(targetPeer)
			ws.callStatusLabel.SetText("已回填号码：" + targetPeer + "（请点击拨号确认）")
		})
		btn.Alignment = widget.ButtonAlignLeading
		if isMissed {
			btn.Importance = widget.DangerImportance
		}
		if targetPeer == "" {
			btn.Disable()
		}
		objs = append(objs, btn)
	}
	ws.recentCallsBox.Objects = objs
	ws.recentCallsBox.Refresh()
}

func compactPeerForDisplay(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 4 && strings.EqualFold(s[:4], "sip:") {
		s = s[4:]
		if idx := strings.IndexAny(s, "@;"); idx > 0 {
			s = s[:idx]
		}
	}
	return truncateRunes(strings.TrimSpace(s), 20)
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(s))
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func formatCallDuration(rec callhistory.Record) string {
	if rec.StartedAt.IsZero() || rec.EndedAt == nil || rec.EndedAt.Before(rec.StartedAt) {
		return "0s"
	}
	secs := int(rec.EndedAt.Sub(rec.StartedAt).Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
}

func (ws *windowsDesktopWorkspace) renderLocalVoWiFiQuickBar(ls *localStatusResponse) {
	if ws == nil || ws.localVoWiFiBarBox == nil {
		return
	}
	if ls == nil || len(ls.Readers) == 0 {
		ws.syncLocalVoWiFiTicker(false)
		ws.localVoWiFiBarBox.Hide()
		return
	}
	localStates := ws.localVoWiFiStates()
	lvByReader := make(map[string]localVoWiFiSessionState, len(localStates))
	anyRetrying := false
	now := time.Now()
	for _, lv := range localStates {
		lvByReader[lv.ReaderName] = lv
		if lv.State == "retrying" && !lv.NextRetryAt.IsZero() {
			anyRetrying = true
		}
	}
	ws.syncLocalVoWiFiTicker(anyRetrying)

	// Include 1s bucket in digest ONLY when retrying so countdown updates cleanly without idle churn.
	tickBucket := int64(0)
	if anyRetrying {
		tickBucket = now.Unix()
	}
	sigRaw, _ := json.Marshal(struct {
		Readers []localReaderStatus
		States  []localVoWiFiSessionState
		HW      bool
		Tick    int64
	}{ls.Readers, localStates, ls.PipeCapabilities.HardwareControl, tickBucket})
	sig := string(sigRaw)
	ws.mu.Lock()
	unchanged := ws.lastLocalVoWiFiDigest == sig
	if !unchanged {
		ws.lastLocalVoWiFiDigest = sig
	}
	ws.mu.Unlock()
	if unchanged {
		return
	}

	objs := []fyne.CanvasObject{guiLabel("本机 VoWiFi 快捷控制", true)}
	for _, r := range ls.Readers {
		reader := r
		lv, running := lvByReader[reader.ReaderName]
		statusText := fmt.Sprintf("%s · 模式: %s", reader.ReaderName, reader.SharingMode)
		imp := widget.MediumImportance
		btns := []fyne.CanvasObject{}
		if reader.SharingMode == readerModeLocal {
			if running && lv.State != "stopped" {
				if lv.State == "registered" {
					imp = widget.SuccessImportance
					statusText = fmt.Sprintf("%s [已注册] · 出口: %s · IMEI: %s", reader.ReaderName, guiPresent(lv.ProxyLabel), guiPresent(lv.IMEI))
				} else if lv.State == "retrying" {
					imp = widget.WarningImportance
					remSec := int(time.Until(lv.NextRetryAt).Seconds())
					if remSec < 0 {
						remSec = 0
					}
					statusText = fmt.Sprintf("%s [第 %d 次重连等待，剩余 %ds] · 出口: %s · %s",
						reader.ReaderName, max(1, lv.Attempt), remSec, guiPresent(lv.ProxyLabel), firstNonEmpty(lv.Detail, lv.Code))
					retryBtn := widget.NewButton("立即重试", func() {
						if ws.localVoWiFi != nil {
							ws.localVoWiFi.RetryNow(reader.ReaderName)
						}
					})
					retryBtn.Importance = widget.HighImportance
					btns = append(btns, retryBtn)
				} else if lv.State == "permanent_failed" || lv.State == "pin_required" {
					imp = widget.DangerImportance
					statusText = fmt.Sprintf("%s [%s] · %s", reader.ReaderName, lv.State, firstNonEmpty(lv.Detail, lv.Code))
				} else {
					imp = widget.WarningImportance
					statusText = fmt.Sprintf("%s [%s] · 出口: %s", reader.ReaderName, lv.State, guiPresent(lv.ProxyLabel))
				}
				btns = append(btns, widget.NewButton("停止", func() {
					ws.stopLocalVoWiFiForReader(reader.ReaderName)
				}))
			} else if reader.CardPresent {
				statusText = fmt.Sprintf("%s [本机独占 · 未启动 VoWiFi] · ICCID: %s", reader.ReaderName, middleRedactedICCID(guiPresent(reader.CardID)))
				startBtn := widget.NewButton("启动本机 VoWiFi", func() {
					ws.startLocalVoWiFiForReader(reader)
				})
				startBtn.Importance = widget.HighImportance
				btns = append(btns, startBtn)
			}
		} else if ls.PipeCapabilities.HardwareControl && reader.SharingMode != "quarantined" {
			statusText = fmt.Sprintf("%s [共享给 Core] · 切为本机独占后可离线注册 VoWiFi", reader.ReaderName)
			toLocalBtn := widget.NewButton("切为本机独占", func() {
				ws.requestSwitchReaderMode(reader, readerModeLocal)
			})
			btns = append(btns, toLocalBtn)
		}
		cardID := reader.CardID
		btns = append(btns, widget.NewButton("运营商参数", func() {
			ws.showLocalVoWiFiOverridesModal(cardID)
		}))
		objs = append(objs, guiStatus(statusText, imp), container.NewHBox(btns...))
	}
	objs = append(objs, widget.NewSeparator())
	ws.localVoWiFiBarBox.Objects = objs
	ws.localVoWiFiBarBox.Show()
	ws.localVoWiFiBarBox.Refresh()
}

func (ws *windowsDesktopWorkspace) syncLocalVoWiFiTicker(shouldRun bool) {
	if ws.closed.Load() {
		shouldRun = false
	}
	ws.mu.Lock()
	running := ws.localVoWiFiTickerCancel != nil
	if !shouldRun {
		cancel := ws.localVoWiFiTickerCancel
		ws.localVoWiFiTickerCancel = nil
		ws.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	if running {
		ws.mu.Unlock()
		return
	}
	tCtx, tCancel := context.WithCancel(ws.baseCtx())
	ws.localVoWiFiTickerCancel = tCancel
	ws.mu.Unlock()

	ws.launchBG(func(context.Context) {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-tCtx.Done():
				return
			case <-ticker.C:
				doFyneUI(func() {
					if ws.closed.Load() || tCtx.Err() != nil {
						return
					}
					ws.mu.Lock()
					curLS := ws.localStatus
					ws.mu.Unlock()
					ws.renderLocalVoWiFiQuickBar(curLS)
				})
			}
		}
	})
}

func formatSMSDeliveryPill(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "delivered":
		return "已投递 ✓"
	case "submitted", "sent":
		return "已提交"
	case "pending":
		return "发送中…"
	case "uncertain", "unknown":
		return "结果未知"
	case "failed":
		return "发送失败"
	default:
		return strings.TrimSpace(state)
	}
}

func (ws *windowsDesktopWorkspace) resetSMSCompose() {
	ws.mu.Lock()
	ws.selectedConvoKey = ""
	ws.composeNewSMS = true
	ws.mu.Unlock()
	ws.smsRecipientEntry.SetText("")
	ws.smsBodyEntry.SetText("")
	ws.smsStatusLabel.SetText("新短信编辑模式")
	if ws.smsUncertainBanner != nil {
		ws.smsUncertainBanner.Hide()
	}
	if ws.comms != nil {
		ws.renderNow()
	}
}

// findUncertainSMSMatch scopes duplicate-confirmation lookup strictly to the
// actual dispatch source ("local" -> local DPAPI journal ONLY; "core" -> Core
// st.PendingSMS ONLY) using stable SIM identity (ICCID across readers, falling
// back to LineID only when ICCID is absent), normalized recipient, and body
// matching so an older uncertain Core SMS can never mask or authorize resending
// a different local uncertain SMS (B3).
func (ws *windowsDesktopWorkspace) findUncertainSMSMatch(st desktopCommsState, source, lineID, iccid, rawRecipient, rawBody string) (matchedRecipient, priorOpID string, found bool) {
	rawRecipient = strings.TrimSpace(rawRecipient)
	normRecipient, normErr := normalizeDialTarget(rawRecipient)
	iccid = strings.TrimSpace(iccid)
	lineID = strings.TrimSpace(lineID)
	bodyTrim := strings.TrimSpace(rawBody)
	bodyHash := ""
	if bodyTrim != "" {
		sum := sha256.Sum256([]byte(bodyTrim))
		bodyHash = hex.EncodeToString(sum[:])
	}
	isLocal := strings.EqualFold(strings.TrimSpace(source), "local") || isLocalVoWiFiLineID(lineID)
	if isLocal {
		if rawRecipient != "" {
			if it, err := ws.getLocalJournalsStore().FindUncertainSMSIntent(lineID, iccid, rawRecipient, bodyHash); err == nil && it != nil {
				return it.Recipient, it.OperationID, true
			}
		}
		return "", "", false
	}
	for i := range st.PendingSMS {
		entry := &st.PendingSMS[i]
		if entry.State != "uncertain" {
			continue
		}
		if iccid != "" && strings.TrimSpace(entry.CardID) != "" {
			if strings.TrimSpace(entry.CardID) != iccid {
				continue
			}
		} else if lineID != "" && entry.LineID != lineID {
			continue
		}
		if bodyTrim != "" && strings.TrimSpace(entry.Body) != "" && strings.TrimSpace(entry.Body) != bodyTrim {
			continue
		}
		if (normErr == nil && entry.Recipient == normRecipient) || (rawRecipient != "" && entry.Recipient == rawRecipient) {
			return entry.Recipient, entry.OperationID, true
		}
	}
	return "", "", false
}

func (ws *windowsDesktopWorkspace) updateSMSUncertainBanner(st desktopCommsState) {
	if ws.smsUncertainBanner == nil {
		return
	}
	ws.mu.Lock()
	source := ws.selectedLineSource
	lineID := ws.selectedLineID
	iccid := ws.selectedLineICCID
	ws.mu.Unlock()
	body := ""
	if ws.smsBodyEntry != nil {
		body = ws.smsBodyEntry.Text
	}
	matchedRecipient, priorOpID, ok := ws.findUncertainSMSMatch(st, source, lineID, iccid, ws.smsRecipientEntry.Text, body)
	if !ok {
		ws.smsUncertainBanner.Hide()
		return
	}
	opHint := ""
	if priorOpID != "" {
		opHint = fmt.Sprintf("（原操作 ID: %s）", priorOpID)
	}
	ws.smsUncertainBanner.SetText(fmt.Sprintf("警告：发往 %s 的短信状态为结果未知%s（可能已发送或计费）。重发前请再次确认以免重复扣费。", matchedRecipient, opHint))
	ws.smsUncertainBanner.Show()
}

func (ws *windowsDesktopWorkspace) renderSMSViews(st desktopCommsState) {
	searchText := ""
	if ws.smsSearchEntry != nil {
		searchText = strings.ToLower(strings.TrimSpace(ws.smsSearchEntry.Text))
	}
	sigParts := []string{fmt.Sprintf("auth=%t;msgs=%d;conv=%d;pend=%d;q=%s", st.Authenticated, len(st.Messages), len(st.Conversations), len(st.PendingSMS), searchText)}
	for _, m := range st.Messages {
		sigParts = append(sigParts, m.EventID+":"+m.State+":"+m.Error)
	}
	for _, p := range st.PendingSMS {
		sigParts = append(sigParts, p.OperationID+":"+p.State+":"+p.Error)
	}
	ws.mu.Lock()
	selectedKey := ws.selectedConvoKey
	composing := ws.composeNewSMS
	ws.mu.Unlock()
	nextBefore := st.ConvoNextBefore[selectedKey]
	sig := strings.Join(sigParts, "|") + "#" + selectedKey + fmt.Sprintf("#new=%t#nb=%s", composing, nextBefore)

	ws.mu.Lock()
	unchanged := ws.lastRenderedDigest == sig
	if !unchanged {
		ws.lastRenderedDigest = sig
	}
	ws.mu.Unlock()
	ws.updateSMSUncertainBanner(st)
	if unchanged {
		return
	}

	if !st.Authenticated && len(st.Conversations) == 0 && len(st.PendingSMS) == 0 {
		ws.convoListBox.Objects = []fyne.CanvasObject{guiLabel("登录后或本机 VoWiFi 收到短信后显示会话", false)}
		ws.convoListBox.Refresh()
		ws.threadBox.Objects = []fyne.CanvasObject{guiLabel("未登录（Local-Only）— 可使用本机 VoWiFi 收发短信", false)}
		ws.threadBox.Refresh()
		return
	}

	if len(st.Conversations) == 0 && len(st.PendingSMS) == 0 {
		ws.convoListBox.Objects = []fyne.CanvasObject{guiLabel("暂无短信会话", false)}
		ws.convoListBox.Refresh()
		ws.threadBox.Objects = []fyne.CanvasObject{guiLabel("可在下方输入号码并发送新短信", false)}
		ws.threadBox.Refresh()
		return
	}

	lineNameByID := make(map[string]string, len(st.Lines))
	for _, l := range st.Lines {
		lineNameByID[l.LineID] = l.Name
	}
	convoObjs := make([]fyne.CanvasObject, 0, len(st.Conversations))
	var activeConvo *smsConversation
	for i := range st.Conversations {
		c := st.Conversations[i]
		lineName := firstNonEmpty(lineNameByID[c.LineID], c.LineID)
		if searchText != "" {
			matched := strings.Contains(strings.ToLower(c.Peer), searchText) ||
				strings.Contains(strings.ToLower(c.Preview), searchText) ||
				strings.Contains(strings.ToLower(lineName), searchText) ||
				strings.Contains(strings.ToLower(c.CardID), searchText)
			if !matched {
				for _, m := range c.Messages {
					if strings.Contains(strings.ToLower(m.Body), searchText) {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}
		if selectedKey == "" && !composing && len(convoObjs) == 0 {
			selectedKey = c.Key
			ws.mu.Lock()
			ws.selectedConvoKey = selectedKey
			ws.mu.Unlock()
		}
		if c.Key == selectedKey {
			cp := c
			activeConvo = &cp
		}
		preview := truncateRunes(c.Preview, 20)
		unreadTag := ""
		if c.Unread > 0 {
			unreadTag = fmt.Sprintf(" [未读 %d]", c.Unread)
		}
		convoCopy := c
		peerDisplay := truncateRunes(compactPeerForDisplay(c.Peer), 20)
		lineDisplay := truncateRunes(lineName, 14)
		btn := widget.NewButton(fmt.Sprintf("%s (%s · %s)%s — %s", peerDisplay, lineDisplay, c.Transport, unreadTag, preview), func() {
			ws.selectSMSConversation(convoCopy)
		})
		btn.Alignment = widget.ButtonAlignLeading
		if c.Key == selectedKey {
			btn.Importance = widget.HighImportance
		}
		convoObjs = append(convoObjs, btn)
	}
	if len(convoObjs) == 0 {
		if searchText != "" {
			convoObjs = []fyne.CanvasObject{guiLabel("没有匹配搜索条件的短信会话", false)}
		} else {
			convoObjs = []fyne.CanvasObject{guiLabel("暂无已落库短信会话", false)}
		}
	}
	ws.convoListBox.Objects = convoObjs
	ws.convoListBox.Refresh()

	if composing {
		threadObjs := []fyne.CanvasObject{guiLabel("新短信编辑模式：请在下方输入收件人与内容", false)}
		for _, p := range st.PendingSMS {
			if p.State == "uncertain" {
				threadObjs = append(threadObjs, guiStatus(fmt.Sprintf("[待确认 · %s · 结果未知 — 可安全重发同内容] %s -> %s (%s)", p.Transport, p.Recipient, p.Body, p.Error), widget.WarningImportance))
			}
		}
		ws.threadBox.Objects = threadObjs
	} else if activeConvo == nil {
		threadObjs := []fyne.CanvasObject{guiLabel("请选择左侧会话或点击 + 新短信", false)}
		for _, p := range st.PendingSMS {
			pill := formatSMSDeliveryPill(p.State)
			line := fmt.Sprintf("[发 · %s · %s] %s: %s", firstNonEmpty(p.Transport, "vowifi"), pill, p.Recipient, p.Body)
			if p.Error != "" {
				line += " (" + p.Error + ")"
			}
			imp := widget.MediumImportance
			if p.State == "uncertain" {
				imp = widget.WarningImportance
			} else if p.State == "failed" {
				imp = widget.DangerImportance
			}
			threadObjs = append(threadObjs, guiStatus(line, imp))
		}
		ws.threadBox.Objects = threadObjs
	} else {
		threadObjs := make([]fyne.CanvasObject, 0, len(activeConvo.Messages)+len(st.PendingSMS)+4)
		convoRef := *activeConvo
		convoHeaderBtns := []fyne.CanvasObject{}
		nbCursor := st.ConvoNextBefore[convoRef.Key]
		if nbCursor == "" && convoRef.Source == "core" {
			nbCursor = st.ConvoNextBefore[conversationThreadKey("core", convoRef.LineID, "", convoRef.Transport, convoRef.Peer)]
		}
		if convoRef.Source == "core" && (nbCursor != "" || convoRef.SummaryOnly || convoRef.TotalCount > len(convoRef.Messages)) {
			cursorCopy := nbCursor
			loadMoreBtn := widget.NewButtonWithIcon("加载更早消息", theme.HistoryIcon(), func() {
				ws.smsStatusLabel.SetText("正在加载更早短信记录…")
				ws.launchBG(func(baseCtx context.Context) {
					ctx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
					defer cancel()
					page, err := ws.comms.LoadCoreConversationPage(ctx, convoRef.LineID, convoRef.Transport, convoRef.Peer, cursorCopy)
					doFyneUI(func() {
						if err != nil {
							ws.smsStatusLabel.SetText("加载历史短信失败：" + err.Error())
						} else {
							ws.smsStatusLabel.SetText(fmt.Sprintf("已加载 %d 条历史消息", len(page.Messages)))
						}
					})
				})
			})
			convoHeaderBtns = append(convoHeaderBtns, loadMoreBtn)
		}
		clearThreadBtn := widget.NewButtonWithIcon("清空此会话历史", theme.DeleteIcon(), func() {
			ws.confirmDeleteSMSThread(convoRef)
		})
		clearThreadBtn.Importance = widget.DangerImportance
		convoHeaderBtns = append(convoHeaderBtns, clearThreadBtn)
		threadObjs = append(threadObjs, container.NewHBox(convoHeaderBtns...), widget.NewSeparator())

		for _, m := range activeConvo.Messages {
			msgCopy := m
			dir := "收"
			if m.Kind == providermessages.KindSubmitted {
				dir = "发"
			}
			ts := m.ObservedAt
			if ts.IsZero() {
				ts = m.ReceivedAt
			}
			meta := []string{dir + " " + ts.Local().Format("01-02 15:04:05")}
			if m.Transport != "" {
				meta = append(meta, m.Transport)
			}
			if m.Kind == providermessages.KindSubmitted {
				if pill := formatSMSDeliveryPill(m.State); pill != "" {
					meta = append(meta, pill)
				}
			}
			text := fmt.Sprintf("[%s] %s", strings.Join(meta, " · "), m.Body)
			if m.Error != "" {
				text += " — " + m.Error
			}
			var msgObj fyne.CanvasObject
			switch strings.ToLower(strings.TrimSpace(m.State)) {
			case "uncertain", "unknown":
				msgObj = guiStatus(text+" (结果未知，请谨慎重发)", widget.WarningImportance)
			case "failed":
				msgObj = guiStatus(text, widget.DangerImportance)
			default:
				msgObj = guiLabel(text, false)
			}
			bodyCopy := m.Body
			copyRow := []fyne.CanvasObject{}
			if otp := extractVerificationCode(bodyCopy); otp != "" {
				codeCopy := otp
				otpBtn := widget.NewButton("复制验证码: "+codeCopy, func() {
					if ws.ctrl != nil && ws.ctrl.window != nil && ws.ctrl.window.Clipboard() != nil {
						ws.ctrl.window.Clipboard().SetContent(codeCopy)
						ws.smsStatusLabel.SetText("已复制验证码：" + codeCopy)
					}
				})
				otpBtn.Importance = widget.HighImportance
				copyRow = append(copyRow, otpBtn)
			}
			fullBtn := widget.NewButton("复制全文", func() {
				if ws.ctrl != nil && ws.ctrl.window != nil && ws.ctrl.window.Clipboard() != nil {
					ws.ctrl.window.Clipboard().SetContent(bodyCopy)
					ws.smsStatusLabel.SetText("已复制短信全文")
				}
			})
			delMsgBtn := widget.NewButton("删除", func() {
				ws.confirmDeleteSingleSMS(convoRef, msgCopy)
			})
			copyRow = append(copyRow, fullBtn, delMsgBtn)
			threadObjs = append(threadObjs, container.NewVBox(msgObj, container.NewHBox(copyRow...)))
		}
		for _, p := range st.PendingSMS {
			pend := p
			if pend.LineID != activeConvo.LineID || pend.Recipient != activeConvo.Peer || pend.Transport != activeConvo.Transport {
				continue
			}
			pill := formatSMSDeliveryPill(pend.State)
			line := fmt.Sprintf("[发 · %s · %s] %s", pend.Transport, pill, pend.Body)
			if pend.Error != "" {
				line += " — " + pend.Error
			}
			if pend.State == "uncertain" {
				opID := pend.OperationID
				checkBtn := widget.NewButton("核对发送状态", func() {
					ws.smsStatusLabel.SetText("正在向 Core 核对短信操作 " + opID + "…")
					ws.launchBG(func(baseCtx context.Context) {
						ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
						defer cancel()
						res, err := ws.comms.ReconcileCoreOperation(ctx, opID)
						doFyneUI(func() {
							if err != nil {
								ws.smsStatusLabel.SetText("核对失败：" + err.Error())
							} else {
								ws.smsStatusLabel.SetText(fmt.Sprintf("核对结果：%v", res["state"]))
							}
						})
					})
				})
				threadObjs = append(threadObjs, container.NewVBox(
					guiStatus(line+" (结果未知 — 可先核对状态再决定是否重发)", widget.WarningImportance),
					container.NewHBox(checkBtn),
				))
			} else if pend.State == "failed" {
				threadObjs = append(threadObjs, guiStatus(line, widget.DangerImportance))
			} else {
				threadObjs = append(threadObjs, guiLabel(line, false))
			}
		}
		ws.threadBox.Objects = threadObjs
	}
	ws.threadBox.Refresh()
}

func (ws *windowsDesktopWorkspace) startOutboundCall() {
	if ws.comms == nil {
		return
	}
	ws.mu.Lock()
	lineID := ws.selectedLineID
	expectedICCID := ws.selectedLineICCID
	expectedSessGen := ws.selectedLineSessionGen
	mode := ws.selectedCallMode
	missing := ws.selectedLineMissing
	paidHook := ws.confirmPaidActionFn
	ws.mu.Unlock()
	if missing || strings.TrimSpace(lineID) == "" {
		ws.callStatusLabel.SetText("请先选择一条可用线路再拨号")
		return
	}
	rawCallee := ws.dialEntry.Text
	callee, normErr := normalizeDialTarget(rawCallee)
	if normErr != nil {
		ws.callStatusLabel.SetText(normErr.Error())
		return
	}
	dispatch := func() {
		ws.callStatusLabel.SetText("正在建立通话…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
			defer cancel()
			var err error
			if isLocalVoWiFiLineID(lineID) && ws.localVoWiFi != nil {
				err = ws.localVoWiFi.DialWithExpected(ctx, lineID, expectedICCID, expectedSessGen, callee)
			} else {
				err = ws.comms.StartCall(ctx, lineID, mode, callee)
			}
			if err != nil {
				ws.setCallStatus(err.Error())
			} else {
				ws.setCallStatus("通话已接通")
			}
		})
	}
	if paidHook != nil || (ws.ctrl != nil && ws.ctrl.window != nil) {
		modeLabel := strings.ToUpper(firstNonEmpty(mode, "vowifi"))
		if isLocalVoWiFiLineID(lineID) {
			modeLabel = "本机 VoWiFi"
		}
		title := "确认发起计费语音呼叫"
		prompt := fmt.Sprintf("即将通过线路 %s (%s) 呼叫 %s。\n\n运营商可能对此通话计费，确认拨出吗？", lineID, modeLabel, callee)
		onConfirm := func(ok bool) {
			if !ok {
				ws.callStatusLabel.SetText("已取消拨号")
				return
			}
			dispatch()
		}
		if paidHook != nil {
			paidHook(title, prompt, onConfirm)
		} else {
			dialog.ShowConfirm(title, prompt, onConfirm, ws.ctrl.window)
		}
		return
	}
	dispatch()
}

func (ws *windowsDesktopWorkspace) answerBannerCall() {
	if ws.comms == nil {
		return
	}
	ws.mu.Lock()
	inc := ws.activeIncoming
	ws.mu.Unlock()
	if inc == nil {
		return
	}
	ws.answerSpecificIncoming(*inc)
}

func (ws *windowsDesktopWorkspace) answerSpecificIncoming(target incomingCallItem) {
	if ws.comms == nil {
		return
	}
	ws.callStatusLabel.SetText("正在接听来电…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		var err error
		if target.Source == "local" && ws.localVoWiFi != nil {
			err = ws.localVoWiFi.Answer(ctx, target)
		} else {
			err = ws.comms.AnswerIncoming(ctx, target)
		}
		if err != nil {
			ws.setCallStatus(err.Error())
		} else {
			ws.setCallStatus("来电已接听")
		}
	})
}

func (ws *windowsDesktopWorkspace) rejectBannerCall() {
	if ws.comms == nil {
		return
	}
	ws.mu.Lock()
	inc := ws.activeIncoming
	ws.mu.Unlock()
	if inc == nil {
		return
	}
	ws.rejectSpecificIncoming(*inc)
}

func (ws *windowsDesktopWorkspace) rejectSpecificIncoming(target incomingCallItem) {
	if ws.comms == nil {
		return
	}
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
		defer cancel()
		var err error
		if target.Source == "local" && ws.localVoWiFi != nil {
			err = ws.localVoWiFi.Reject(ctx, target)
		} else {
			err = ws.comms.RejectIncoming(ctx, target)
		}
		if err != nil {
			ws.setCallStatus(err.Error())
		} else {
			ws.setCallStatus("已拒接来电")
		}
	})
}

func (ws *windowsDesktopWorkspace) reconcileCurrentCall() {
	if ws.comms == nil {
		return
	}
	ws.mu.Lock()
	primary := ws.primaryActiveCall
	ws.mu.Unlock()
	if primary == nil {
		return
	}
	target := *primary
	ws.callStatusLabel.SetText("正在核对通话状态…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
		defer cancel()
		var msg string
		var err error
		if target.Source == "local" && ws.localVoWiFi != nil {
			msg, err = ws.localVoWiFi.ReconcileActiveCall(ctx, target.LineID)
		} else {
			msg, err = ws.comms.ReconcileCurrentCall(ctx)
		}
		if err != nil {
			ws.setCallStatus("核对通话状态失败：" + err.Error())
		} else {
			ws.setCallStatus(msg)
		}
	})
}

func (ws *windowsDesktopWorkspace) toggleMute() {
	if ws.comms == nil {
		return
	}
	ws.mu.Lock()
	primary := ws.primaryActiveCall
	ws.mu.Unlock()
	if primary == nil {
		st := ws.mergedCommsState(ws.comms.Snapshot())
		primary = ws.resolveDisplayedPrimaryCall(st)
	}
	if primary == nil {
		return
	}
	ws.toggleMuteTarget(*primary)
}

func (ws *windowsDesktopWorkspace) toggleMuteTarget(target activeCallSession) {
	if ws.comms == nil {
		return
	}
	var err error
	if target.Source == "local" && ws.localVoWiFi != nil {
		err = ws.localVoWiFi.SetMuted(target.LineID, target.CallID, !target.Muted)
	} else {
		err = ws.comms.SetCallMuted(target.LineID, target.CallID, !target.Muted)
	}
	if err != nil {
		ws.setCallStatus(err.Error())
	}
	ws.renderNow()
}

func (ws *windowsDesktopWorkspace) hangupCurrentCall() {
	if ws.comms == nil {
		return
	}
	ws.mu.Lock()
	primary := ws.primaryActiveCall
	ws.mu.Unlock()
	if primary == nil {
		st := ws.mergedCommsState(ws.comms.Snapshot())
		primary = ws.resolveDisplayedPrimaryCall(st)
	}
	if primary == nil {
		return
	}
	ws.hangupTargetCall(*primary)
}

func (ws *windowsDesktopWorkspace) hangupTargetCall(target activeCallSession) {
	if ws.comms == nil {
		return
	}
	ws.callStatusLabel.SetText("正在挂断…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
		defer cancel()
		var err error
		if target.Source == "local" && ws.localVoWiFi != nil {
			err = ws.localVoWiFi.Hangup(ctx, target.LineID, target.CallID)
		} else {
			err = ws.comms.HangupCall(ctx, target.LineID, target.CallID)
		}
		if err != nil {
			ws.setCallStatus(err.Error())
		} else {
			ws.setCallStatus("通话已挂断")
		}
	})
}

// selectSMSConversation selects a conversation thread while preserving exact
// SIM identity (H5): if the historical thread belongs to a SIM card that has
// been swapped out or is no longer registered, selectedLineMissing is set true
// so replies are blocked until the operator explicitly chooses the replacement SIM.
func (ws *windowsDesktopWorkspace) selectSMSConversation(c smsConversation) {
	ws.mu.Lock()
	ws.selectedConvoKey = c.Key
	ws.selectedLineID = c.LineID
	ws.selectedLineSource = c.Source
	ws.selectedLineICCID = c.CardID
	ws.selectedLineSessionGen = ""
	isLocalConvo := c.Source == "local" || isLocalVoWiFiLineID(c.LineID)
	matchedExact := false
	// H5: Legacy local records with empty CardID have unverified SIM identity
	// and MUST remain unbound until the operator explicitly selects a line!
	if !isLocalConvo || strings.TrimSpace(c.CardID) != "" {
		for _, opt := range ws.lineOptionByLabel {
			if opt.LineID != c.LineID {
				continue
			}
			if c.Source != "" && opt.Source != "" && opt.Source != c.Source {
				continue
			}
			if c.CardID != "" && opt.CardID != c.CardID {
				continue
			}
			ws.selectedLineSource = opt.Source
			ws.selectedLineICCID = opt.CardID
			ws.selectedLineSessionGen = opt.SessionGeneration
			matchedExact = true
			break
		}
	}
	ws.selectedLineMissing = !matchedExact
	ws.userSelectedLine = true
	ws.composeNewSMS = false
	ws.smsComposeOpID = ""
	ws.smsComposeDraftSig = ""
	ws.mu.Unlock()

	ws.smsRecipientEntry.SetText(c.Peer)
	if !matchedExact {
		ws.smsStatusLabel.SetText("该历史会话所属 SIM 卡已变更或离线，请在上方重新选择可用线路后再回复")
	}
	if _, err := ws.getAttentionStore().ClearThreadSMS(c.Key); err != nil {
		ws.smsStatusLabel.SetText("未读短信存储异常，无法清除该会话未读数：" + err.Error())
		ws.renderNow()
		return
	}
	ws.comms.markAllSMSReadSilent()
	ws.renderNow()
	if c.Source == "core" && c.SummaryOnly && ws.comms != nil && ws.comms.Snapshot().Authenticated {
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			_, _ = ws.comms.LoadCoreConversationPage(ctx, c.LineID, c.Transport, c.Peer, "")
		})
	}
}

func (ws *windowsDesktopWorkspace) sendSMS() {
	if ws.comms == nil {
		return
	}
	recipient := ws.smsRecipientEntry.Text
	body := ws.smsBodyEntry.Text
	ws.mu.Lock()
	if ws.smsSending {
		ws.mu.Unlock()
		ws.smsStatusLabel.SetText("短信正在提交中，请勿重复点击")
		return
	}
	source := ws.selectedLineSource
	lineID := ws.selectedLineID
	expectedICCID := ws.selectedLineICCID
	expectedSessGen := ws.selectedLineSessionGen
	mode := ws.selectedSMSMode
	missing := ws.selectedLineMissing
	draftSig := lineID + "|" + expectedICCID + "|" + strings.TrimSpace(recipient) + "|" + strings.TrimSpace(body)
	if ws.smsComposeDraftSig != draftSig || ws.smsComposeOpID == "" {
		ws.smsComposeDraftSig = draftSig
		ws.smsComposeOpID = newDesktopOpID("sms-compose")
	}
	composeOpID := ws.smsComposeOpID
	ws.mu.Unlock()
	if missing || strings.TrimSpace(lineID) == "" {
		ws.smsStatusLabel.SetText("所选线路已变更或离线，请重新选择可用线路后再发送短信")
		return
	}

	// B3: Warn and require explicit operator confirmation scoped strictly to
	// the actual dispatch source and bound to the exact prior operation ID so
	// an older Core uncertain SMS can never authorize resending a different
	// local uncertain SMS (B3).
	st := ws.comms.Snapshot()
	uncertainRecipient, priorOpID, hasUncertain := ws.findUncertainSMSMatch(st, source, lineID, expectedICCID, recipient, body)
	ws.mu.Lock()
	confirmHook := ws.confirmUncertainSMSFn
	ws.mu.Unlock()
	if hasUncertain && (confirmHook != nil || (ws.ctrl != nil && ws.ctrl.window != nil)) {
		title := "确认重发结果未知的短信"
		prompt := fmt.Sprintf("上一条发往 %s 的短信（操作 ID: %s）状态为 uncertain（结果未知），可能已扣费或已送达。\n\n继续发送可能产生重复计费。是否确认重发？",
			uncertainRecipient, guiPresent(priorOpID))
		confirmedOp := strings.TrimSpace(priorOpID)
		onConfirm := func(confirmed bool) {
			if !confirmed {
				ws.smsStatusLabel.SetText("已取消重发")
				return
			}
			ws.dispatchSendSMS(lineID, expectedICCID, expectedSessGen, mode, recipient, body, composeOpID, confirmedOp)
		}
		if confirmHook != nil {
			confirmHook(title, prompt, onConfirm)
		} else {
			dialog.ShowConfirm(title, prompt, onConfirm, ws.ctrl.window)
		}
		return
	}
	ws.mu.Lock()
	paidHook := ws.confirmPaidActionFn
	ws.mu.Unlock()
	if paidHook != nil || (ws.ctrl != nil && ws.ctrl.window != nil) {
		normRecip, normErr := normalizeDialTarget(recipient)
		if normErr != nil {
			ws.smsStatusLabel.SetText(normErr.Error())
			return
		}
		if strings.TrimSpace(body) == "" {
			ws.smsStatusLabel.SetText("短信内容不能为空")
			return
		}
		title := "确认发送计费短信"
		prompt := fmt.Sprintf("即将通过线路 %s (%s) 向 %s 发送短信。\n\n运营商可能对此短信计费，确认发送吗？", lineID, firstNonEmpty(mode, "auto"), normRecip)
		onConfirm := func(ok bool) {
			if !ok {
				ws.smsStatusLabel.SetText("已取消发送")
				return
			}
			ws.dispatchSendSMS(lineID, expectedICCID, expectedSessGen, mode, recipient, body, composeOpID, "")
		}
		if paidHook != nil {
			paidHook(title, prompt, onConfirm)
		} else {
			dialog.ShowConfirm(title, prompt, onConfirm, ws.ctrl.window)
		}
		return
	}
	ws.dispatchSendSMS(lineID, expectedICCID, expectedSessGen, mode, recipient, body, composeOpID, "")
}

func (ws *windowsDesktopWorkspace) confirmDeleteSingleSMS(convo smsConversation, msg providermessages.Record) {
	if ws.ctrl == nil || ws.ctrl.window == nil || msg.EventID == "" {
		return
	}
	confirmScope := ws.comms.CoreScope()
	dialog.ShowConfirm("删除此条短信记录", "确认删除该条历史短信记录？（仅删除网关/本机历史记录，不影响运营商记录）", func(ok bool) {
		if !ok {
			return
		}
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			var err error
			if convo.Source == "local" || isLocalVoWiFiLineID(convo.LineID) {
				_, err = ws.getLocalJournalsStore().DeleteMessages([]string{msg.EventID}, convo.LineID, convo.Transport, convo.Peer, false)
			} else {
				_, err = ws.comms.DeleteCoreMessagesForScope(ctx, confirmScope, convo.LineID, convo.Transport, "", []string{msg.EventID}, false)
				if err == nil {
					_, _ = ws.getAttentionStore().PruneCoreSMSByDeleteForOwner(confirmScope.OwnerKey, []string{msg.EventID}, convo.LineID, convo.Transport, "", false)
				}
			}
			doFyneUI(func() {
				if err != nil {
					ws.smsStatusLabel.SetText("删除短信失败：" + err.Error())
				} else {
					ws.smsStatusLabel.SetText("已删除该条短信记录")
					ws.renderNow()
				}
			})
		})
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) confirmDeleteSMSThread(convo smsConversation) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	confirmScope := ws.comms.CoreScope()
	dialog.ShowConfirm("清空会话短信历史", fmt.Sprintf("确认清空与 %s (%s) 的全部历史短信记录吗？此操作不可撤销。", convo.Peer, convo.LineID), func(ok bool) {
		if !ok {
			return
		}
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
			defer cancel()
			var err error
			if convo.Source == "local" || isLocalVoWiFiLineID(convo.LineID) {
				_, err = ws.getLocalJournalsStore().DeleteMessages(nil, convo.LineID, convo.Transport, convo.Peer, true)
			} else {
				_, err = ws.comms.DeleteCoreMessagesForScope(ctx, confirmScope, convo.LineID, convo.Transport, convo.Peer, nil, false)
				if err == nil {
					_, _ = ws.getAttentionStore().PruneCoreSMSByDeleteForOwner(confirmScope.OwnerKey, nil, convo.LineID, convo.Transport, convo.Peer, false)
				}
			}
			doFyneUI(func() {
				if err != nil {
					ws.smsStatusLabel.SetText("清空会话失败：" + err.Error())
				} else {
					ws.mu.Lock()
					if ws.selectedConvoKey == convo.Key {
						ws.selectedConvoKey = ""
					}
					ws.mu.Unlock()
					ws.smsStatusLabel.SetText("已清空该会话历史")
					ws.renderNow()
				}
			})
		})
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showFullCallHistoryModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil || ws.comms == nil {
		return
	}
	searchEntry := widget.NewEntry()
	searchEntry.SetPlaceHolder("按号码、线路或状态搜索通话记录…")
	statusLbl := guiLabel("", false)
	listBox := container.NewVBox()
	var d dialog.Dialog

	var renderList func()
	renderList = func() {
		st := ws.mergedCommsState(ws.comms.Snapshot())
		q := strings.ToLower(strings.TrimSpace(searchEntry.Text))
		lineNameByID := make(map[string]string, len(st.Lines))
		for _, l := range st.Lines {
			lineNameByID[l.LineID] = l.Name
		}
		objs := []fyne.CanvasObject{}
		for _, c := range st.Calls {
			rec := c
			lineName := firstNonEmpty(lineNameByID[rec.LineID], rec.LineID)
			if q != "" {
				hay := strings.ToLower(rec.Peer + " " + lineName + " " + rec.LineID + " " + rec.Status + " " + rec.Transport)
				if !strings.Contains(hay, q) {
					continue
				}
			}
			ts := rec.StartedAt
			if ts.IsZero() && rec.EndedAt != nil {
				ts = *rec.EndedAt
			}
			tsText := "-"
			if !ts.IsZero() {
				tsText = ts.Local().Format("2006-01-02 15:04:05")
			}
			dir := "呼出"
			if rec.Direction == "in" {
				dir = "呼入"
			}
			isMissed := strings.EqualFold(rec.Status, "missed") || strings.EqualFold(rec.Status, "no_answer")
			header := fmt.Sprintf("[%s · %s] %s · %s · %s · 时长 %s", dir, tsText, firstNonEmpty(rec.Peer, "未知号码"), lineName, firstNonEmpty(rec.Status, "unknown"), formatCallDuration(rec))
			var headObj fyne.CanvasObject
			if isMissed {
				headObj = guiStatus(header, widget.DangerImportance)
			} else {
				headObj = guiLabel(header, true)
			}
			peer := strings.TrimSpace(rec.Peer)
			btns := []fyne.CanvasObject{}
			if peer != "" {
				btns = append(btns,
					widget.NewButton("回填拨号", func() {
						ws.dialEntry.SetText(peer)
						ws.callStatusLabel.SetText("已回填号码：" + peer)
						if d != nil {
							d.Hide()
						}
					}),
					widget.NewButton("发短信", func() {
						ws.resetSMSCompose()
						ws.smsRecipientEntry.SetText(peer)
						if d != nil {
							d.Hide()
						}
					}),
					widget.NewButton("复制号码", func() {
						if ws.ctrl != nil && ws.ctrl.window != nil && ws.ctrl.window.Clipboard() != nil {
							ws.ctrl.window.Clipboard().SetContent(peer)
							statusLbl.SetText("已复制号码：" + peer)
						}
					}),
				)
			}
			delBtn := widget.NewButton("删除记录", func() {
				confirmScope := ws.comms.CoreScope()
				dialog.ShowConfirm("删除通话记录", "确认删除该条通话记录？", func(ok bool) {
					if !ok {
						return
					}
					ws.launchBG(func(baseCtx context.Context) {
						ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
						defer cancel()
						var err error
						if isLocalVoWiFiLineID(rec.LineID) || strings.HasPrefix(rec.ID, "local-call:") {
							_, err = ws.getLocalJournalsStore().DeleteCalls([]string{rec.ID, rec.CallID}, "", false)
						} else {
							_, err = ws.comms.DeleteCoreCallHistoryForScope(ctx, confirmScope, []string{rec.ID}, "", "", false)
							if err == nil {
								_, _ = ws.getAttentionStore().PruneCoreMissedByDeleteForOwner(confirmScope.OwnerKey, []string{rec.ID, rec.CallID}, false)
							}
						}
						doFyneUI(func() {
							if err != nil {
								statusLbl.SetText("删除失败：" + err.Error())
							} else {
								statusLbl.SetText("已删除该通话记录")
								renderList()
								ws.renderNow()
							}
						})
					})
				}, ws.ctrl.window)
			})
			btns = append(btns, delBtn)
			objs = append(objs, container.NewVBox(headObj, container.NewHBox(btns...), widget.NewSeparator()))
		}
		if len(objs) == 0 {
			objs = append(objs, guiLabel("没有匹配的通话记录", false))
		}
		listBox.Objects = objs
		listBox.Refresh()
	}

	searchEntry.OnChanged = func(string) { renderList() }
	refreshBtn := widget.NewButtonWithIcon("刷新记录", theme.ViewRefreshIcon(), func() {
		if ws.comms.Snapshot().Authenticated {
			statusLbl.SetText("正在从 Core 拉取最多 200 条通话记录…")
			ws.launchBG(func(baseCtx context.Context) {
				ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
				defer cancel()
				_, err := ws.comms.FetchCoreCalls(ctx, 200)
				doFyneUI(func() {
					if err != nil {
						statusLbl.SetText("拉取失败：" + err.Error())
					} else {
						statusLbl.SetText("通话记录已刷新")
						renderList()
					}
				})
			})
		} else {
			renderList()
		}
	})
	closeBtn := widget.NewButton("关闭", func() {
		if d != nil {
			d.Hide()
		}
	})
	renderList()
	if ws.comms.Snapshot().Authenticated {
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			if _, err := ws.comms.FetchCoreCalls(ctx, 200); err == nil {
				doFyneUI(renderList)
			}
		})
	}

	scroll := container.NewVScroll(listBox)
	scroll.SetMinSize(fyne.NewSize(680, 420))
	content := container.NewBorder(
		container.NewVBox(container.NewBorder(nil, nil, nil, refreshBtn, searchEntry), statusLbl, widget.NewSeparator()),
		container.NewVBox(widget.NewSeparator(), container.NewHBox(layout.NewSpacer(), closeBtn)),
		nil, nil,
		scroll,
	)
	d = dialog.NewCustomWithoutButtons("全部通话记录（本机 + 远程 Core）", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(720, 560))
	d.Show()
}

func (ws *windowsDesktopWorkspace) dispatchSendSMS(lineID, expectedICCID, expectedSessGen, mode, recipient, body, composeOpID, confirmedPriorOpID string) {
	ws.mu.Lock()
	if ws.smsSending {
		ws.mu.Unlock()
		return
	}
	ws.smsSending = true
	ws.mu.Unlock()
	if ws.smsSendBtn != nil {
		ws.smsSendBtn.Disable()
	}
	ws.smsStatusLabel.SetText("正在发送短信…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
		defer cancel()
		var err error
		if isLocalVoWiFiLineID(lineID) && ws.localVoWiFi != nil {
			err = ws.localVoWiFi.SendSMSWithConfirmedPrior(ctx, lineID, expectedICCID, expectedSessGen, recipient, body, composeOpID, confirmedPriorOpID)
		} else {
			err = ws.comms.SendSMS(ctx, lineID, mode, recipient, body)
		}
		doFyneUI(func() {
			ws.mu.Lock()
			ws.smsSending = false
			if err == nil {
				ws.composeNewSMS = false
				ws.smsComposeOpID = ""
				ws.smsComposeDraftSig = ""
			}
			canEnableSMS := !ws.selectedLineMissing && strings.TrimSpace(ws.selectedLineID) != ""
			ws.mu.Unlock()
			if ws.closed.Load() || baseCtx.Err() != nil {
				return
			}
			if ws.smsSendBtn != nil {
				if canEnableSMS {
					ws.smsSendBtn.Enable()
				} else {
					ws.smsSendBtn.Disable()
				}
			}
			if err != nil {
				ws.smsStatusLabel.SetText(err.Error())
				ws.renderNow()
				return
			}
			ws.smsBodyEntry.SetText("")
			ws.smsStatusLabel.SetText("短信已提交")
			ws.renderNow()
		})
	})
}

func (ws *windowsDesktopWorkspace) probeAudioEndpoints() {
	if ws == nil || ws.comms == nil {
		return
	}
	factory := ws.comms.getAudioFactory()
	if factory == nil {
		return
	}
	ws.mu.Lock()
	playID := ws.playbackIDByLabel[ws.playbackSelect.Selected]
	capID := ws.captureIDByLabel[ws.captureSelect.Selected]
	ws.mu.Unlock()

	if ws.probeAudioBtn != nil {
		ws.probeAudioBtn.Disable()
	}
	ws.callStatusLabel.SetText("正在进行 500ms 音频自检…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
		defer cancel()
		res, err := ProbeAudioEndpoints(ctx, factory, playID, capID, 500*time.Millisecond)
		doFyneUI(func() {
			if ws.closed.Load() || baseCtx.Err() != nil {
				return
			}
			if ws.probeAudioBtn != nil {
				ws.probeAudioBtn.Enable()
			}
			if err != nil {
				ws.callStatusLabel.SetText(err.Error())
				return
			}
			ws.callStatusLabel.SetText(res.Message)
		})
	})
}

func (ws *windowsDesktopWorkspace) refreshAudioEndpoints() {
	if ws == nil || ws.comms == nil {
		return
	}
	ws.mu.Lock()
	if time.Since(ws.lastAudioEnumAt) < 2*time.Second {
		ws.mu.Unlock()
		return
	}
	ws.lastAudioEnumAt = time.Now()
	needLoadPrefs := !ws.audioPrefsLoaded
	ws.mu.Unlock()

	factory := ws.comms.getAudioFactory()
	if factory == nil {
		return
	}
	play, capDevs, err := factory.ListEndpoints()
	if err != nil {
		return
	}
	playOpts := []string{"默认扬声器"}
	playMap := map[string]string{"默认扬声器": ""}
	playLabelByID := map[string]string{"": "默认扬声器"}
	for _, p := range play {
		lbl := p.Name
		if p.IsDefault {
			lbl += " (默认)"
		}
		playOpts = append(playOpts, lbl)
		playMap[lbl] = p.ID
		if p.ID != "" {
			playLabelByID[p.ID] = lbl
		}
	}
	capOpts := []string{"默认麦克风"}
	capMap := map[string]string{"默认麦克风": ""}
	capLabelByID := map[string]string{"": "默认麦克风"}
	for _, c := range capDevs {
		lbl := c.Name
		if c.IsDefault {
			lbl += " (默认)"
		}
		capOpts = append(capOpts, lbl)
		capMap[lbl] = c.ID
		if c.ID != "" {
			capLabelByID[c.ID] = lbl
		}
	}

	var savedPrefs desktopAudioPrefs
	if needLoadPrefs {
		savedPrefs, _ = loadDesktopAudioPrefs(ws.getPrefsPath())
	}

	ws.mu.Lock()
	ws.playbackIDByLabel = playMap
	ws.captureIDByLabel = capMap
	if needLoadPrefs {
		ws.audioPrefsLoaded = true
	}
	ws.mu.Unlock()

	desiredPlayLabel := ""
	desiredCapLabel := ""
	if needLoadPrefs {
		if lbl, ok := playLabelByID[savedPrefs.PlaybackID]; ok && savedPrefs.PlaybackID != "" {
			desiredPlayLabel = lbl
		} else {
			desiredPlayLabel = "默认扬声器"
		}
		if lbl, ok := capLabelByID[savedPrefs.CaptureID]; ok && savedPrefs.CaptureID != "" {
			desiredCapLabel = lbl
		} else {
			desiredCapLabel = "默认麦克风"
		}
	}

	doFyneUI(func() {
		if ws.closed.Load() || ws.baseCtx().Err() != nil {
			return
		}
		ws.refreshingAudio.Store(true)
		defer ws.refreshingAudio.Store(false)
		if !equalStringSlices(ws.playbackSelect.Options, playOpts) {
			ws.playbackSelect.Options = playOpts
			ws.playbackSelect.Refresh()
		}
		if !equalStringSlices(ws.captureSelect.Options, capOpts) {
			ws.captureSelect.Options = capOpts
			ws.captureSelect.Refresh()
		}
		if desiredPlayLabel != "" && ws.playbackSelect.Selected != desiredPlayLabel {
			ws.playbackSelect.SetSelected(desiredPlayLabel)
		}
		if desiredCapLabel != "" && ws.captureSelect.Selected != desiredCapLabel {
			ws.captureSelect.SetSelected(desiredCapLabel)
		}
		ws.syncSelectedAudioEndpoints()
	})
}

func (ws *windowsDesktopWorkspace) syncSelectedAudioEndpoints() {
	ws.syncAudioEndpoints(false)
}

func (ws *windowsDesktopWorkspace) syncAndSaveAudioEndpoints() {
	ws.syncAudioEndpoints(true)
}

func (ws *windowsDesktopWorkspace) syncAudioEndpoints(save bool) {
	if ws == nil || ws.comms == nil || ws.playbackSelect == nil || ws.captureSelect == nil {
		return
	}
	ws.mu.Lock()
	playID := ws.playbackIDByLabel[ws.playbackSelect.Selected]
	capID := ws.captureIDByLabel[ws.captureSelect.Selected]
	ws.mu.Unlock()
	ws.comms.SetAudioEndpoints(playID, capID)
	if save {
		if prefsPath := ws.getPrefsPath(); prefsPath != "" {
			_ = saveDesktopAudioPrefs(prefsPath, desktopAudioPrefs{
				PlaybackID: playID,
				CaptureID:  capID,
			})
		}
	}
}

func (ws *windowsDesktopWorkspace) setCallStatus(msg string) {
	doFyneUI(func() {
		if ws.closed.Load() || ws.baseCtx().Err() != nil {
			return
		}
		ws.callStatusLabel.SetText(msg)
	})
}
