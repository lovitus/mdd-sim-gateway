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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

func (ws *windowsDesktopWorkspace) initCommsWidgets() {
	ws.lineSelect = widget.NewSelect([]string{"未登录或暂无线路"}, func(label string) {
		ws.mu.Lock()
		opt, ok := ws.lineOptionByLabel[label]
		if ok {
			ws.selectedLineID = opt.LineID
			if !ws.suppressSelectRender.Load() {
				ws.userSelectedLine = true
			}
		}
		ws.mu.Unlock()
		if !ws.suppressSelectRender.Load() && ws.comms != nil {
			ws.renderCommsViews(ws.comms.Snapshot())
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
			ws.renderCommsViews(ws.comms.Snapshot())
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
	ws.hangupBtn = widget.NewButtonWithIcon("挂断", theme.MediaStopIcon(), ws.hangupCurrentCall)
	ws.hangupBtn.Importance = widget.DangerImportance
	ws.activeCallBox = container.NewVBox(
		ws.activeCallLabel,
		container.NewHBox(ws.muteBtn, ws.hangupBtn),
	)
	ws.activeCallBox.Hide()
	ws.callStatusLabel = guiLabel("", false)
	ws.recentCallsBox = container.NewVBox(guiLabel("登录后显示最近通话（最多 15 条）", false))

	ws.convoListBox = container.NewVBox(guiLabel("登录后显示实时短信会话", false))
	ws.threadBox = container.NewVBox(guiLabel("选择会话或直接发送新短信", false))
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
			ws.updateSMSUncertainBanner(ws.comms.Snapshot())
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
			st := ws.comms.Snapshot()
			if st.ActiveCall != nil && st.ActiveCall.Phase == "active" {
				ws.launchBG(func(baseCtx context.Context) {
					ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
					defer cancel()
					if err := ws.comms.SendDTMF(ctx, d); err != nil {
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

	dialerCard := container.NewVBox(
		guiLabel("语音拨号与音频", true),
		widget.NewForm(
			widget.NewFormItem("线路", ws.lineSelect),
			widget.NewFormItem("通路", ws.callModeSelect),
			widget.NewFormItem("扬声器", ws.playbackSelect),
			widget.NewFormItem("麦克风", ws.captureSelect),
		),
		ws.lineStatusBadge,
		container.NewHBox(refreshAudioBtn, ws.probeAudioBtn),
		ws.dialEntry,
		keypad,
		container.NewHBox(ws.callBtn),
		ws.dialReadinessHint,
		ws.activeCallBox,
		ws.callStatusLabel,
		widget.NewSeparator(),
		guiLabel("最近通话 (点击回填号码，不自动拨号)", true),
		ws.recentCallsBox,
	)

	newSMSBtn := widget.NewButton("+ 新短信", ws.resetSMSCompose)
	markReadBtn := widget.NewButton("全部标为已读", func() {
		ws.comms.MarkAllSMSRead()
	})
	smsCard := container.NewVBox(
		container.NewBorder(nil, nil, guiInlineLabel("短信收发", true), container.NewHBox(newSMSBtn, markReadBtn), nil),
		guiLabel("会话列表", true),
		ws.convoListBox,
		widget.NewSeparator(),
		guiLabel("消息记录", true),
		ws.threadBox,
		widget.NewSeparator(),
		widget.NewForm(
			widget.NewFormItem("传输", ws.smsTransportSel),
			widget.NewFormItem("号码", ws.smsRecipientEntry),
			widget.NewFormItem("内容", ws.smsBodyEntry),
		),
		ws.smsUncertainBanner,
		container.NewHBox(ws.smsSendBtn),
		ws.smsStatusLabel,
	)

	split := container.NewHSplit(container.NewVScroll(dialerCard), container.NewVScroll(smsCard))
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
	if !st.Authenticated {
		return false, "请先登录 Core 操作员会话后再拨号"
	}
	if !hasLine {
		return false, "当前无可用线路"
	}
	if !opt.Enabled {
		return false, fmt.Sprintf("线路 %s 已禁用", opt.Name)
	}
	if callMode == "cellular" {
		if !opt.CellularCall {
			return false, fmt.Sprintf("线路 %s 的 4G 语音未就绪", opt.Name)
		}
		return true, ""
	}
	if !opt.VoWiFiReady {
		return false, fmt.Sprintf("线路 %s 的 VoWiFi 未就绪", opt.Name)
	}
	return true, ""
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
	return fmt.Sprintf("[%s] %s · %s · 状态：%s · TX %d / RX %d 帧%s · %s",
		strings.ToUpper(call.Mode), call.Peer, elapsed, call.Phase,
		call.MediaStats.CaptureCallbacks, call.MediaStats.PlayedFrames,
		muteBadge, call.Message)
}

func (ws *windowsDesktopWorkspace) updateActiveCallLabelFromEngine() {
	if ws == nil || ws.comms == nil || ws.activeCallLabel == nil {
		return
	}
	st := ws.comms.Snapshot()
	if st.ActiveCall == nil {
		ws.syncCallTicker(nil)
		return
	}
	ws.activeCallLabel.SetText(formatActiveCallSummary(st.ActiveCall, time.Now()))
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

	// Lines selector update (preserve explicit user selection; otherwise prefer a ready line).
	lineLabels := make([]string, 0, len(st.Lines))
	newMap := make(map[string]desktopLineOption, len(st.Lines))
	selectedLabel := ""
	ws.mu.Lock()
	if !st.Authenticated {
		ws.userSelectedLine = false
		ws.selectedLineID = ""
	}
	curLineID := ws.selectedLineID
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
		if opt.LineID == curLineID {
			selectedLabel = label
		}
	}
	hasSelectedLine := len(st.Lines) > 0
	if len(lineLabels) == 0 {
		lineLabels = []string{"未登录或暂无线路"}
		selectedLabel = lineLabels[0]
		hasSelectedLine = false
	} else if selectedLabel == "" {
		selectedLabel = lineLabels[0]
		ws.mu.Lock()
		ws.selectedLineID = newMap[selectedLabel].LineID
		ws.mu.Unlock()
	} else if !userPicked {
		curOpt := newMap[selectedLabel]
		firstOpt := newMap[lineLabels[0]]
		curReady := curOpt.Enabled && (curOpt.VoWiFiReady || curOpt.CellularCall)
		firstReady := firstOpt.Enabled && (firstOpt.VoWiFiReady || firstOpt.CellularCall)
		if !curReady && firstReady {
			selectedLabel = lineLabels[0]
			ws.mu.Lock()
			ws.selectedLineID = firstOpt.LineID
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
	hasSelectedLine = hasSelectedLine && optOK
	callMode := ws.getSelectedCallMode()
	dialReady, dialHint := evaluateDialReadiness(st, selectedOpt, hasSelectedLine, callMode)
	if !st.Authenticated || !hasSelectedLine {
		ws.lineStatusBadge.Importance = widget.MediumImportance
		ws.lineStatusBadge.SetText("线路状态：未登录或暂无线路")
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
		ws.lineStatusBadge.SetText(fmt.Sprintf("线路状态：VoWiFi %s · 4G 语音 %s", vwText, cellText))
	}
	ws.lineStatusBadge.Refresh()

	// Active call panel.
	ws.syncCallTicker(st.ActiveCall)
	if st.ActiveCall != nil {
		ws.callBtn.Disable()
		ws.dialReadinessHint.Hide()
		ws.activeCallBox.Show()
		ws.activeCallLabel.SetText(formatActiveCallSummary(st.ActiveCall, time.Now()))
		if st.ActiveCall.Muted {
			ws.muteBtn.SetText("取消静音")
		} else {
			ws.muteBtn.SetText("静音")
		}
	} else {
		if dialReady {
			ws.callBtn.Enable()
			ws.dialReadinessHint.Hide()
		} else {
			ws.callBtn.Disable()
			ws.dialReadinessHint.SetText(dialHint)
			ws.dialReadinessHint.Show()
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

	if !st.Authenticated {
		ws.recentCallsBox.Objects = []fyne.CanvasObject{guiLabel("登录后显示最近通话（最多 15 条）", false)}
		ws.recentCallsBox.Refresh()
		return
	}
	if limit == 0 {
		ws.recentCallsBox.Objects = []fyne.CanvasObject{guiLabel("暂无最近通话记录", false)}
		ws.recentCallsBox.Refresh()
		return
	}
	objs := make([]fyne.CanvasObject, 0, limit)
	for i := 0; i < limit; i++ {
		rec := st.Calls[i]
		dir := "呼出"
		if rec.Direction == "in" {
			dir = "呼入"
		}
		peer := firstNonEmpty(rec.Peer, "未知号码")
		ts := rec.StartedAt
		if ts.IsZero() && rec.EndedAt != nil {
			ts = *rec.EndedAt
		}
		tsText := "--:--:--"
		if !ts.IsZero() {
			tsText = ts.Local().Format("15:04:05")
		}
		label := fmt.Sprintf("[%s %s] %s · %s · %s", dir, tsText, peer, strings.ToUpper(firstNonEmpty(rec.Transport, "vowifi")), firstNonEmpty(rec.Status, "unknown"))
		targetPeer := strings.TrimSpace(rec.Peer)
		btn := widget.NewButton(label, func() {
			if targetPeer == "" {
				return
			}
			ws.dialEntry.SetText(targetPeer)
			ws.callStatusLabel.SetText("已回填号码：" + targetPeer + "（请点击拨号确认）")
		})
		if targetPeer == "" {
			btn.Disable()
		}
		objs = append(objs, btn)
	}
	ws.recentCallsBox.Objects = objs
	ws.recentCallsBox.Refresh()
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

func (ws *windowsDesktopWorkspace) updateSMSUncertainBanner(st desktopCommsState) {
	if ws.smsUncertainBanner == nil {
		return
	}
	ws.mu.Lock()
	lineID := ws.selectedLineID
	ws.mu.Unlock()
	rawRecipient := strings.TrimSpace(ws.smsRecipientEntry.Text)
	normRecipient, normErr := normalizeDialTarget(rawRecipient)
	var match *smsJournalEntry
	for i := range st.PendingSMS {
		entry := &st.PendingSMS[i]
		if entry.State != "uncertain" {
			continue
		}
		if lineID != "" && entry.LineID != lineID {
			continue
		}
		if (normErr == nil && entry.Recipient == normRecipient) || (rawRecipient != "" && entry.Recipient == rawRecipient) {
			match = entry
			break
		}
	}
	if match == nil {
		ws.smsUncertainBanner.Hide()
		return
	}
	ws.smsUncertainBanner.SetText(fmt.Sprintf("警告：发往 %s 的短信状态为结果未知（可能已发送或计费）。重发相同内容将复用幂等 ID，请确认后再发送。", match.Recipient))
	ws.smsUncertainBanner.Show()
}

func (ws *windowsDesktopWorkspace) renderSMSViews(st desktopCommsState) {
	sigParts := []string{fmt.Sprintf("auth=%t;msgs=%d;conv=%d;pend=%d", st.Authenticated, len(st.Messages), len(st.Conversations), len(st.PendingSMS))}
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
	sig := strings.Join(sigParts, "|") + "#" + selectedKey + fmt.Sprintf("#new=%t", composing)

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

	if !st.Authenticated {
		ws.convoListBox.Objects = []fyne.CanvasObject{guiLabel("登录后显示实时短信会话", false)}
		ws.convoListBox.Refresh()
		ws.threadBox.Objects = []fyne.CanvasObject{guiLabel("未登录（Local-Only）", false)}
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

	convoObjs := make([]fyne.CanvasObject, 0, len(st.Conversations))
	var activeConvo *smsConversation
	for i := range st.Conversations {
		c := st.Conversations[i]
		if selectedKey == "" && !composing && i == 0 {
			selectedKey = c.Key
			ws.mu.Lock()
			ws.selectedConvoKey = selectedKey
			ws.mu.Unlock()
		}
		if c.Key == selectedKey {
			cp := c
			activeConvo = &cp
		}
		preview := c.Preview
		if len([]rune(preview)) > 42 {
			preview = string([]rune(preview)[:42]) + "…"
		}
		btn := widget.NewButton(fmt.Sprintf("%s [%s] — %s", c.Peer, c.Transport, preview), func() {
			ws.mu.Lock()
			ws.selectedConvoKey = c.Key
			ws.selectedLineID = c.LineID
			ws.composeNewSMS = false
			ws.mu.Unlock()
			ws.smsRecipientEntry.SetText(c.Peer)
			ws.comms.markAllSMSReadSilent()
			ws.renderNow()
		})
		if c.Key == selectedKey {
			btn.Importance = widget.HighImportance
		}
		convoObjs = append(convoObjs, btn)
	}
	if len(convoObjs) == 0 {
		convoObjs = []fyne.CanvasObject{guiLabel("暂无已落库短信会话", false)}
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
		threadObjs := make([]fyne.CanvasObject, 0, len(activeConvo.Messages)+len(st.PendingSMS))
		for _, m := range activeConvo.Messages {
			dir := "收"
			if m.Kind == providermessages.KindSubmitted {
				dir = "发"
			}
			ts := m.ObservedAt
			if ts.IsZero() {
				ts = m.ReceivedAt
			}
			meta := []string{dir + " " + ts.Local().Format("15:04:05")}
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
			switch strings.ToLower(strings.TrimSpace(m.State)) {
			case "uncertain", "unknown":
				threadObjs = append(threadObjs, guiStatus(text+" (结果未知，请谨慎重发)", widget.WarningImportance))
			case "failed":
				threadObjs = append(threadObjs, guiStatus(text, widget.DangerImportance))
			default:
				threadObjs = append(threadObjs, guiLabel(text, false))
			}
		}
		for _, p := range st.PendingSMS {
			if p.LineID != activeConvo.LineID || p.Recipient != activeConvo.Peer || p.Transport != activeConvo.Transport {
				continue
			}
			pill := formatSMSDeliveryPill(p.State)
			line := fmt.Sprintf("[发 · %s · %s] %s", p.Transport, pill, p.Body)
			if p.Error != "" {
				line += " — " + p.Error
			}
			if p.State == "uncertain" {
				threadObjs = append(threadObjs, guiStatus(line+" (结果未知 — 可安全重发同内容)", widget.WarningImportance))
			} else if p.State == "failed" {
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
	mode := ws.selectedCallMode
	ws.mu.Unlock()
	callee := ws.dialEntry.Text
	ws.callStatusLabel.SetText("正在建立通话…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		err := ws.comms.StartCall(ctx, lineID, mode, callee)
		if err != nil {
			ws.setCallStatus(err.Error())
		} else {
			ws.setCallStatus("通话已接通")
		}
	})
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
	target := *inc
	ws.callStatusLabel.SetText("正在接听来电…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
		defer cancel()
		if err := ws.comms.AnswerIncoming(ctx, target); err != nil {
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
	target := *inc
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
		defer cancel()
		if err := ws.comms.RejectIncoming(ctx, target); err != nil {
			ws.setCallStatus(err.Error())
		} else {
			ws.setCallStatus("已拒接来电")
		}
	})
}

func (ws *windowsDesktopWorkspace) toggleMute() {
	if ws.comms == nil {
		return
	}
	st := ws.comms.Snapshot()
	if st.ActiveCall == nil {
		return
	}
	ws.comms.setMutedSilent(!st.ActiveCall.Muted)
	ws.renderNow()
}

func (ws *windowsDesktopWorkspace) hangupCurrentCall() {
	if ws.comms == nil {
		return
	}
	ws.callStatusLabel.SetText("正在挂断…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
		defer cancel()
		if err := ws.comms.Hangup(ctx); err != nil {
			ws.setCallStatus(err.Error())
		} else {
			ws.setCallStatus("通话已挂断")
		}
	})
}

func (ws *windowsDesktopWorkspace) sendSMS() {
	if ws.comms == nil {
		return
	}
	ws.mu.Lock()
	lineID := ws.selectedLineID
	mode := ws.selectedSMSMode
	ws.mu.Unlock()
	recipient := ws.smsRecipientEntry.Text
	body := ws.smsBodyEntry.Text

	// Warn and require explicit operator confirmation if there is an uncertain
	// outbound SMS entry for the target recipient.
	normRecipient, normErr := normalizeDialTarget(recipient)
	st := ws.comms.Snapshot()
	var uncertainMatch *smsJournalEntry
	for i := range st.PendingSMS {
		p := &st.PendingSMS[i]
		if p.State != "uncertain" {
			continue
		}
		if lineID != "" && p.LineID != lineID {
			continue
		}
		if (normErr == nil && p.Recipient == normRecipient) || (strings.TrimSpace(recipient) != "" && p.Recipient == strings.TrimSpace(recipient)) {
			uncertainMatch = p
			break
		}
	}
	if uncertainMatch != nil && ws.ctrl != nil && ws.ctrl.window != nil {
		dialog.ShowConfirm(
			"确认重发结果未知的短信",
			fmt.Sprintf("上一条发往 %s 的短信状态为 uncertain（结果未知），可能已扣费或已送达。\n\n若内容完全一致，将复用原幂等 ID 安全重试；若内容已更改，将作为新短信发送。是否继续？", uncertainMatch.Recipient),
			func(confirmed bool) {
				if !confirmed {
					ws.smsStatusLabel.SetText("已取消重发")
					return
				}
				ws.dispatchSendSMS(lineID, mode, recipient, body)
			},
			ws.ctrl.window,
		)
		return
	}
	ws.dispatchSendSMS(lineID, mode, recipient, body)
}

func (ws *windowsDesktopWorkspace) dispatchSendSMS(lineID, mode, recipient, body string) {
	ws.smsStatusLabel.SetText("正在发送短信…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
		defer cancel()
		err := ws.comms.SendSMS(ctx, lineID, mode, recipient, body)
		doFyneUI(func() {
			if ws.closed.Load() || baseCtx.Err() != nil {
				return
			}
			if err != nil {
				ws.smsStatusLabel.SetText(err.Error())
				ws.renderNow()
				return
			}
			ws.mu.Lock()
			ws.composeNewSMS = false
			ws.mu.Unlock()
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
