//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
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
		}
		ws.mu.Unlock()
	})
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
	}

	ws.playbackSelect = widget.NewSelect([]string{"默认扬声器"}, nil)
	ws.playbackSelect.SetSelected("默认扬声器")
	ws.playbackSelect.OnChanged = func(string) {
		ws.syncSelectedAudioEndpoints()
	}
	ws.captureSelect = widget.NewSelect([]string{"默认麦克风"}, nil)
	ws.captureSelect.SetSelected("默认麦克风")
	ws.captureSelect.OnChanged = func(string) {
		ws.syncSelectedAudioEndpoints()
	}

	ws.dialEntry = widget.NewEntry()
	ws.dialEntry.SetPlaceHolder("输入 E.164 号码 (如 +447...) 或短号")
	ws.callBtn = widget.NewButtonWithIcon("拨号", theme.MediaPlayIcon(), ws.startOutboundCall)
	ws.callBtn.Importance = widget.HighImportance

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
	ws.smsBodyEntry = widget.NewMultiLineEntry()
	ws.smsBodyEntry.SetPlaceHolder("输入短信内容")
	ws.smsBodyEntry.SetMinRowsVisible(3)
	ws.smsSendBtn = widget.NewButtonWithIcon("发送短信", theme.MailSendIcon(), ws.sendSMS)
	ws.smsSendBtn.Importance = widget.HighImportance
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

	dialerCard := container.NewVBox(
		guiLabel("语音拨号与音频", true),
		widget.NewForm(
			widget.NewFormItem("线路", ws.lineSelect),
			widget.NewFormItem("通路", ws.callModeSelect),
			widget.NewFormItem("扬声器", ws.playbackSelect),
			widget.NewFormItem("麦克风", ws.captureSelect),
		),
		container.NewHBox(refreshAudioBtn),
		ws.dialEntry,
		keypad,
		container.NewHBox(ws.callBtn),
		ws.activeCallBox,
		ws.callStatusLabel,
	)

	markReadBtn := widget.NewButton("全部标为已读", func() {
		ws.comms.MarkAllSMSRead()
	})
	smsCard := container.NewVBox(
		container.NewBorder(nil, nil, guiLabel("短信收发", true), markReadBtn, nil),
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
		container.NewHBox(ws.smsSendBtn),
		ws.smsStatusLabel,
	)

	split := container.NewHSplit(container.NewVScroll(dialerCard), container.NewVScroll(smsCard))
	split.Offset = 0.42
	return split
}

func (ws *windowsDesktopWorkspace) renderCommsViews(st desktopCommsState) {
	// Lines selector update (preserve selection without thrashing).
	lineLabels := make([]string, 0, len(st.Lines))
	newMap := make(map[string]desktopLineOption, len(st.Lines))
	selectedLabel := ""
	ws.mu.Lock()
	curLineID := ws.selectedLineID
	ws.mu.Unlock()
	for _, opt := range st.Lines {
		label := fmt.Sprintf("%s (%s)", opt.Name, opt.LineID)
		lineLabels = append(lineLabels, label)
		newMap[label] = opt
		if opt.LineID == curLineID {
			selectedLabel = label
		}
	}
	if len(lineLabels) == 0 {
		lineLabels = []string{"未登录或暂无线路"}
		selectedLabel = lineLabels[0]
	} else if selectedLabel == "" {
		selectedLabel = lineLabels[0]
		ws.mu.Lock()
		ws.selectedLineID = newMap[selectedLabel].LineID
		ws.mu.Unlock()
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

	// Active call panel.
	if st.ActiveCall != nil {
		ws.callBtn.Disable()
		ws.activeCallBox.Show()
		ws.activeCallLabel.SetText(fmt.Sprintf("[%s] %s · 状态：%s · %s",
			strings.ToUpper(st.ActiveCall.Mode), st.ActiveCall.Peer, st.ActiveCall.Phase, st.ActiveCall.Message))
		if st.ActiveCall.Muted {
			ws.muteBtn.SetText("取消静音")
		} else {
			ws.muteBtn.SetText("静音")
		}
	} else {
		if st.Authenticated {
			ws.callBtn.Enable()
		} else {
			ws.callBtn.Disable()
		}
		ws.activeCallBox.Hide()
	}

	ws.renderSMSViews(st)
}

func (ws *windowsDesktopWorkspace) renderSMSViews(st desktopCommsState) {
	sigParts := []string{fmt.Sprintf("auth=%t;msgs=%d;conv=%d", st.Authenticated, len(st.Messages), len(st.Conversations))}
	for _, m := range st.Messages {
		sigParts = append(sigParts, m.EventID+":"+m.State)
	}
	ws.mu.Lock()
	selectedKey := ws.selectedConvoKey
	ws.mu.Unlock()
	sig := strings.Join(sigParts, "|") + "#" + selectedKey

	ws.mu.Lock()
	unchanged := ws.lastRenderedDigest == sig
	if !unchanged {
		ws.lastRenderedDigest = sig
	}
	ws.mu.Unlock()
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

	if len(st.Conversations) == 0 {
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
		if selectedKey == "" && i == 0 {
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
	ws.convoListBox.Objects = convoObjs
	ws.convoListBox.Refresh()

	if activeConvo == nil {
		ws.threadBox.Objects = []fyne.CanvasObject{guiLabel("请选择左侧会话", false)}
	} else {
		threadObjs := make([]fyne.CanvasObject, 0, len(activeConvo.Messages))
		for _, m := range activeConvo.Messages {
			dir := "收"
			if m.Kind == providermessages.KindSubmitted {
				dir = "发"
			}
			ts := m.ObservedAt
			if ts.IsZero() {
				ts = m.ReceivedAt
			}
			threadObjs = append(threadObjs, guiLabel(fmt.Sprintf("[%s %s] %s", dir, ts.Local().Format("15:04:05"), m.Body), false))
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
				return
			}
			ws.smsBodyEntry.SetText("")
			ws.smsStatusLabel.SetText("短信已提交")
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
	for _, p := range play {
		lbl := p.Name
		if p.IsDefault {
			lbl += " (默认)"
		}
		playOpts = append(playOpts, lbl)
		playMap[lbl] = p.ID
	}
	capOpts := []string{"默认麦克风"}
	capMap := map[string]string{"默认麦克风": ""}
	for _, c := range capDevs {
		lbl := c.Name
		if c.IsDefault {
			lbl += " (默认)"
		}
		capOpts = append(capOpts, lbl)
		capMap[lbl] = c.ID
	}

	ws.mu.Lock()
	ws.playbackIDByLabel = playMap
	ws.captureIDByLabel = capMap
	ws.mu.Unlock()

	doFyneUI(func() {
		if ws.closed.Load() || ws.baseCtx().Err() != nil {
			return
		}
		if !equalStringSlices(ws.playbackSelect.Options, playOpts) {
			ws.playbackSelect.Options = playOpts
			ws.playbackSelect.Refresh()
		}
		if !equalStringSlices(ws.captureSelect.Options, capOpts) {
			ws.captureSelect.Options = capOpts
			ws.captureSelect.Refresh()
		}
	})
}

func (ws *windowsDesktopWorkspace) syncSelectedAudioEndpoints() {
	if ws == nil || ws.comms == nil || ws.playbackSelect == nil || ws.captureSelect == nil {
		return
	}
	ws.mu.Lock()
	playID := ws.playbackIDByLabel[ws.playbackSelect.Selected]
	capID := ws.captureIDByLabel[ws.captureSelect.Selected]
	ws.mu.Unlock()
	ws.comms.SetAudioEndpoints(playID, capID)
}

func (ws *windowsDesktopWorkspace) setCallStatus(msg string) {
	doFyneUI(func() {
		if ws.closed.Load() || ws.baseCtx().Err() != nil {
			return
		}
		ws.callStatusLabel.SetText(msg)
	})
}
