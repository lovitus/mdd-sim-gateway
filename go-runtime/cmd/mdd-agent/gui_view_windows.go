//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

type windowsDesktopWorkspace struct {
	ctrl     *guiController
	comms    *desktopCommsEngine
	localOps localOpsPipeClient

	mu                 sync.Mutex
	bgOnce             sync.Once
	started            atomic.Bool
	closed             atomic.Bool
	bgCtx              context.Context
	bgCancel           context.CancelFunc
	bgWG               sync.WaitGroup
	localStatus        *localStatusResponse
	localStatusErr     string
	lastAudioEnumAt    time.Time
	playbackEndpoints  []AudioEndpoint
	captureEndpoints   []AudioEndpoint
	selectedLineID     string
	selectedCallMode   string
	selectedSMSMode    string
	selectedConvoKey   string
	lastRenderedDigest string
	lastDevicesDigest  string

	// Header widgets
	operatorChip   *widget.Label
	unreadSMSBtn   *widget.Button
	loginBtn       *widget.Button
	authBanner     *widget.Label
	incomingBanner *fyne.Container
	incomingTitle  *widget.Label
	incomingDetail *widget.Label
	incomingAnswer *widget.Button
	incomingReject *widget.Button
	activeIncoming *incomingCallItem
	tabsRef        *container.AppTabs
	commsTab       *container.TabItem
	devicesTab     *container.TabItem
	connectionTab  *container.TabItem
	diagnosticsTab *container.TabItem

	// Comms tab widgets
	lineSelect        *widget.Select
	callModeSelect    *widget.Select
	playbackSelect    *widget.Select
	captureSelect     *widget.Select
	dialEntry         *widget.Entry
	callBtn           *widget.Button
	activeCallBox     *fyne.Container
	activeCallLabel   *widget.Label
	muteBtn           *widget.Button
	hangupBtn         *widget.Button
	callStatusLabel   *widget.Label
	convoListBox      *fyne.Container
	threadBox         *fyne.Container
	smsTransportSel   *widget.Select
	smsRecipientEntry *widget.Entry
	smsBodyEntry      *widget.Entry
	smsSendBtn        *widget.Button
	smsStatusLabel    *widget.Label

	// Devices & 4G tab widgets
	localReadersBox *fyne.Container
	dataGuardLabel  *widget.Label
	dataGuardBox    *fyne.Container
	usbipBox        *fyne.Container
	deviceStatusLbl *widget.Label

	// Connection & Service tab operator auth card
	authCardStatus *widget.Label
	authCardBtn    *widget.Button

	lineOptionByLabel map[string]desktopLineOption
	playbackIDByLabel map[string]string
	captureIDByLabel  map[string]string
}

func buildPlatformTabs(ctrl *guiController) ([]*container.TabItem, desktopViewHooks) {
	appInstance := ctrl.app
	if appInstance == nil {
		appInstance = fyne.CurrentApp()
	}
	var pipeClient localOpsPipeClient
	if winClient, ok := ctrl.serviceClient.(*windowsManagementClient); ok && winClient != nil {
		pipeClient = &windowsLocalOpsPipeClient{installation: winClient.installation}
	} else {
		pipeClient = &standaloneLocalOpsClient{settings: ctrl.settings}
	}

	baseCtx := ctrl.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	bgCtx, bgCancel := context.WithCancel(baseCtx)
	ws := &windowsDesktopWorkspace{
		ctrl:              ctrl,
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
		localOps:          pipeClient,
		selectedCallMode:  "vowifi",
		selectedSMSMode:   "auto",
		lineOptionByLabel: make(map[string]desktopLineOption),
		playbackIDByLabel: make(map[string]string),
		captureIDByLabel:  make(map[string]string),
	}
	ws.initWidgets()
	ws.comms = newDesktopCommsEngine(bgCtx, ctrl.settings, appInstance, nil, nil, nil)

	ws.commsTab = container.NewTabItemWithIcon("通信", theme.MailSendIcon(), ws.buildCommsTab())
	ws.devicesTab = container.NewTabItemWithIcon("设备与4G", theme.StorageIcon(), ws.buildDevicesTab())
	ws.connectionTab = container.NewTabItemWithIcon("连接与服务", theme.SettingsIcon(), ws.buildConnectionTab())
	ws.diagnosticsTab = container.NewTabItemWithIcon("诊断", theme.InfoIcon(), ctrl.buildDiagnosticsPanel())

	items := []*container.TabItem{ws.commsTab, ws.devicesTab, ws.connectionTab, ws.diagnosticsTab}

	ws.comms.SetOnChange(ws.scheduleRender)
	ws.renderNow()

	return items, ws
}

func (ws *windowsDesktopWorkspace) launchBG(fn func(context.Context)) {
	if ws == nil {
		return
	}
	ws.mu.Lock()
	if ws.closed.Load() {
		ws.mu.Unlock()
		return
	}
	ctx := ws.bgCtx
	if ctx == nil {
		ctx = context.Background()
	}
	ws.bgWG.Add(1)
	ws.mu.Unlock()
	go func() {
		defer ws.bgWG.Done()
		fn(ctx)
	}()
}

func (ws *windowsDesktopWorkspace) startBackground() {
	if ws == nil || ws.comms == nil || ws.ctrl == nil || ws.ctrl.app == nil || ws.ctrl.ctx == nil || ws.closed.Load() {
		return
	}
	ws.bgOnce.Do(func() {
		ws.started.Store(true)
		ws.launchBG(func(baseCtx context.Context) {
			ws.refreshAudioEndpoints()
			if baseCtx.Err() == nil && ws.comms.getDPAPI() != nil {
				ctx, cancel := context.WithTimeout(baseCtx, 8*time.Second)
				_ = ws.comms.RestoreSavedSession(ctx)
				cancel()
			}
			ws.refreshLocalStatusAsync()
		})
	})
}

func (ws *windowsDesktopWorkspace) baseCtx() context.Context {
	if ws != nil && ws.bgCtx != nil {
		return ws.bgCtx
	}
	if ws != nil && ws.ctrl != nil && ws.ctrl.ctx != nil {
		return ws.ctrl.ctx
	}
	return context.Background()
}

func (ws *windowsDesktopWorkspace) getLocalOps() localOpsPipeClient {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.localOps
}

func (ws *windowsDesktopWorkspace) setLocalOps(ops localOpsPipeClient) {
	ws.mu.Lock()
	ws.localOps = ops
	ws.mu.Unlock()
}

func (ws *windowsDesktopWorkspace) initWidgets() {
	ws.operatorChip = guiStatus("未登录（Local-Only）", widget.MediumImportance)
	ws.unreadSMSBtn = widget.NewButton("未读短信: 0", func() {
		if ws.comms != nil {
			ws.comms.markAllSMSReadSilent()
		}
		ws.selectCommsTab()
		ws.renderNow()
	})
	ws.loginBtn = widget.NewButtonWithIcon("登录 Core", theme.LoginIcon(), ws.handleAuthButton)
	ws.loginBtn.Importance = widget.HighImportance

	ws.authBanner = guiStatus("Session expired — sign in again", widget.DangerImportance)
	ws.authBanner.Hide()

	ws.incomingTitle = guiStatus("来电", widget.WarningImportance)
	ws.incomingDetail = guiLabel("", false)
	ws.incomingAnswer = widget.NewButtonWithIcon("接听", theme.ConfirmIcon(), ws.answerBannerCall)
	ws.incomingAnswer.Importance = widget.SuccessImportance
	ws.incomingReject = widget.NewButtonWithIcon("拒接", theme.CancelIcon(), ws.rejectBannerCall)
	ws.incomingReject.Importance = widget.DangerImportance
	ws.incomingBanner = container.NewBorder(
		nil, nil,
		container.NewVBox(ws.incomingTitle, ws.incomingDetail),
		container.NewHBox(ws.incomingAnswer, ws.incomingReject),
		widget.NewSeparator(),
	)
	ws.incomingBanner.Hide()

	// Comms widgets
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

	// Devices & 4G widgets
	ws.localReadersBox = container.NewVBox(guiLabel("正在读取本机读卡器状态", false))
	ws.dataGuardLabel = guiStatus("4G 隔离状态待核验", widget.WarningImportance)
	ws.dataGuardBox = container.NewVBox(guiLabel("等待连接或状态读回", false))
	ws.usbipBox = container.NewVBox(guiLabel("暂无 USB/IP 设备", false))
	ws.deviceStatusLbl = guiLabel("", false)

	// Auth card on connection tab
	ws.authCardStatus = guiLabel("未登录 Core 操作员会话（仅本机管理模式 / Local-Only Mode）", false)
	ws.authCardBtn = widget.NewButtonWithIcon("登录 Core", theme.LoginIcon(), ws.handleAuthButton)
}

func (ws *windowsDesktopWorkspace) headerControls() []fyne.CanvasObject {
	return []fyne.CanvasObject{ws.operatorChip, ws.unreadSMSBtn, ws.loginBtn}
}

func (ws *windowsDesktopWorkspace) headerBanner() fyne.CanvasObject {
	return container.NewVBox(ws.authBanner, ws.incomingBanner)
}

func (ws *windowsDesktopWorkspace) setTabs(tabs *container.AppTabs) {
	ws.tabsRef = tabs
}

func (ws *windowsDesktopWorkspace) onSnapshot(value map[string]any) {
	if ws == nil || ws.comms == nil || ws.ctrl == nil {
		return
	}
	ws.comms.UpdateConnectionConfig(ws.ctrl.settings)
	ws.refreshLocalStatusAsync()
	ws.renderNow()
}

func (ws *windowsDesktopWorkspace) onDiagnosticExtras(result map[string]any) {
	if ws == nil || ws.comms == nil {
		return
	}
	result["desktop_comms"] = ws.comms.DiagnosticExtras()
	ws.mu.Lock()
	ls := ws.localStatus
	ws.mu.Unlock()
	if ls != nil {
		result["local_data_guard"] = ls.DataGuard
		result["local_reader_count"] = len(ls.Readers)
		result["local_modem_count"] = len(ls.Modems)
		result["pipe_capabilities"] = ls.PipeCapabilities
	}
}

func (ws *windowsDesktopWorkspace) onClosed() {
	if ws == nil {
		return
	}
	ws.mu.Lock()
	ws.closed.Store(true)
	ws.started.Store(false)
	cancel := ws.bgCancel
	comms := ws.comms
	ws.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if comms != nil {
		comms.Close()
	}
	ws.bgWG.Wait()
}

func (ws *windowsDesktopWorkspace) selectCommsTab() {
	if ws.tabsRef != nil && ws.commsTab != nil {
		ws.tabsRef.Select(ws.commsTab)
	}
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

func (ws *windowsDesktopWorkspace) buildDevicesTab() fyne.CanvasObject {
	rescanBtn := widget.NewButtonWithIcon("Rescan Readers", theme.ViewRefreshIcon(), ws.rescanLocalReaders)
	verifyGuardBtn := widget.NewButtonWithIcon("Verify 4G Quarantine", theme.ConfirmIcon(), ws.reconcileDataGuard)
	verifyGuardBtn.Importance = widget.HighImportance

	return container.NewVScroll(container.NewVBox(
		guiLabel("Local Readers & SIM PIN", true),
		container.NewHBox(rescanBtn),
		ws.localReadersBox,
		widget.NewSeparator(),
		guiLabel("Modem & 4G Isolation (Fail-Closed WFP)", true),
		ws.dataGuardLabel,
		container.NewHBox(verifyGuardBtn),
		ws.dataGuardBox,
		widget.NewSeparator(),
		guiLabel("USB/IP Raw Mode Controls", true),
		ws.usbipBox,
		ws.deviceStatusLbl,
		widget.NewSeparator(),
		guiLabel("本机拓扑与运行状态", true),
		ws.ctrl.devices,
	))
}

func (ws *windowsDesktopWorkspace) buildConnectionTab() fyne.CanvasObject {
	return container.NewVScroll(container.NewVBox(
		guiLabel("Core 操作员会话", true),
		ws.authCardStatus,
		container.NewHBox(ws.authCardBtn),
		widget.NewSeparator(),
		guiLabel("本机服务与连接状态", true),
		ws.ctrl.service,
		ws.ctrl.summary,
		ws.ctrl.connection,
		widget.NewSeparator(),
		ws.ctrl.buildSettingsPanel(),
	))
}

func (ws *windowsDesktopWorkspace) scheduleRender() {
	if ws == nil || ws.comms == nil || ws.ctrl == nil || ws.closed.Load() {
		return
	}
	doFyneUI(func() {
		if ws.closed.Load() || ws.baseCtx().Err() != nil {
			return
		}
		ws.renderNow()
	})
}

func (ws *windowsDesktopWorkspace) renderNow() {
	if ws == nil || ws.comms == nil || ws.operatorChip == nil || ws.closed.Load() {
		return
	}
	st := ws.comms.Snapshot()

	ws.mu.Lock()
	ls := ws.localStatus
	lsErr := ws.localStatusErr
	ws.mu.Unlock()

	if st.Authenticated {
		ws.operatorChip.Importance = widget.SuccessImportance
		ws.operatorChip.SetText(fmt.Sprintf("Operator: %s (%s)", st.Username, st.WSState))
		ws.loginBtn.SetText("退出登录")
		ws.loginBtn.SetIcon(theme.LogoutIcon())
		ws.authCardStatus.SetText(fmt.Sprintf("已登录操作员：%s · 流状态：%s", st.Username, st.WSState))
		ws.authCardBtn.SetText("退出登录")
	} else {
		ws.operatorChip.Importance = widget.MediumImportance
		ws.operatorChip.SetText("Local-Only")
		ws.loginBtn.SetText("登录 Core")
		ws.loginBtn.SetIcon(theme.LoginIcon())
		ws.authCardStatus.SetText("未登录 Core 操作员会话（仅本机管理模式 / Local-Only Mode）")
		ws.authCardBtn.SetText("登录 Core")
	}
	ws.operatorChip.Refresh()

	ws.unreadSMSBtn.SetText(fmt.Sprintf("未读短信: %d", st.UnreadSMSCount))
	if st.UnreadSMSCount > 0 {
		ws.unreadSMSBtn.Importance = widget.HighImportance
	} else {
		ws.unreadSMSBtn.Importance = widget.MediumImportance
	}
	ws.unreadSMSBtn.Refresh()

	if st.SessionExpired && st.StatusBanner != "" {
		ws.authBanner.SetText(st.StatusBanner)
		ws.authBanner.Show()
	} else {
		ws.authBanner.Hide()
	}

	// Sticky incoming call banner across all tabs.
	if len(st.IncomingCalls) > 0 && st.ActiveCall == nil {
		inc := st.IncomingCalls[0]
		ws.mu.Lock()
		ws.activeIncoming = &inc
		ws.mu.Unlock()
		modeText := "VoWiFi"
		if inc.Mode == "cellular" {
			modeText = "Cellular"
		}
		ws.incomingTitle.SetText(fmt.Sprintf("来电 (%s) · %s", modeText, inc.Caller))
		detail := fmt.Sprintf("线路：%s", inc.LineName)
		if !inc.Actionable && inc.Blocked != "" {
			detail += " · 不可接听 (" + inc.Blocked + ")"
		}
		ws.incomingDetail.SetText(detail)
		if inc.Actionable {
			ws.incomingAnswer.Enable()
		} else {
			ws.incomingAnswer.Disable()
		}
		ws.incomingBanner.Show()
	} else {
		ws.mu.Lock()
		ws.activeIncoming = nil
		ws.mu.Unlock()
		ws.incomingBanner.Hide()
	}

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

	// Conversations & Thread rendering (rebuild only when content signature changes).
	ws.renderSMSViews(st)

	// Devices, Readers, 4G Quarantine & USB/IP views.
	ws.renderDevicesViews(st, ls, lsErr)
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

func (ws *windowsDesktopWorkspace) renderDevicesViews(st desktopCommsState, ls *localStatusResponse, lsErr string) {
	type renderedDeviceDigest struct {
		ID      string
		Kind    string
		Mode    string
		LineID  string
		Modem   *agentlink.ModemFact
		RawMode string
		RawEq   string
		RawCard string
		RawImp  string
	}
	devDigests := make([]renderedDeviceDigest, 0, len(st.Devices))
	for _, dev := range st.Devices {
		if dev.ObservedOnly {
			continue
		}
		item := renderedDeviceDigest{
			ID:     dev.ID,
			Kind:   dev.Kind,
			Mode:   dev.Mode,
			LineID: exactCoreDeviceLineID(dev),
			Modem:  dev.Modem,
		}
		if dev.Raw != nil {
			item.RawImp = dev.Raw.ImporterAgentID
			if dev.Raw.Binding != nil {
				item.RawEq = dev.Raw.Binding.EquipmentID
				item.RawCard = dev.Raw.Binding.CardID
			} else if dev.Raw.Capture != nil {
				item.RawEq = dev.Raw.Capture.EquipmentID
				item.RawCard = dev.Raw.Capture.CardID
			}
		}
		devDigests = append(devDigests, item)
	}
	sigBytes, _ := json.Marshal(struct {
		Authenticated bool                   `json:"authenticated"`
		LocalStatus   *localStatusResponse   `json:"local_status,omitempty"`
		LocalErr      string                 `json:"local_err,omitempty"`
		Devices       []renderedDeviceDigest `json:"devices,omitempty"`
	}{
		Authenticated: st.Authenticated,
		LocalStatus:   ls,
		LocalErr:      lsErr,
		Devices:       devDigests,
	})
	sig := string(sigBytes)
	ws.mu.Lock()
	unchanged := ws.lastDevicesDigest == sig
	if !unchanged {
		ws.lastDevicesDigest = sig
	}
	ws.mu.Unlock()
	if unchanged {
		return
	}

	// 1. Local Readers + Core Reader/SIM PIN controls.
	readerObjs := []fyne.CanvasObject{}
	if ls != nil {
		if len(ls.Readers) == 0 {
			readerObjs = append(readerObjs, guiLabel("本机 PC/SC 暂未检测到读卡器", false))
		}
		for _, r := range ls.Readers {
			cardSummary := "未插卡"
			if r.CardPresent {
				cardSummary = fmt.Sprintf("已插卡 · ICCID: %s · 状态: %s", guiPresent(r.CardID), r.SharingState)
			}
			row := container.NewVBox(
				guiLabel(r.ReaderName, true),
				guiLabel(cardSummary, false),
			)
			if r.CardPresent && r.CardID != "" && st.Authenticated {
				readerName := r.ReaderName
				cardID := r.CardID
				pinBtn := widget.NewButton("SIM PIN 解锁", func() {
					ws.showSIMPINModal(cardID, readerName, "")
				})
				row.Add(container.NewHBox(pinBtn))
			}
			row.Add(widget.NewSeparator())
			readerObjs = append(readerObjs, row)
		}
	} else if lsErr != "" {
		readerObjs = append(readerObjs, guiStatus("本机管线读回不可用："+lsErr, widget.WarningImportance))
	} else {
		readerObjs = append(readerObjs, guiLabel("等待读取本机 PC/SC 读卡器", false))
	}

	// Core devices readers & modems SMS refresh / SIM PIN
	if st.Authenticated {
		for _, dev := range st.Devices {
			if dev.ObservedOnly {
				continue
			}
			if dev.Kind == "modem" && dev.Modem != nil {
				d := dev
				actions := []fyne.CanvasObject{}
				refreshSMSBtn := widget.NewButton("Refresh SMS", func() {
					ws.runDeviceAction(func(ctx context.Context) error {
						return ws.comms.RefreshDeviceSMS(ctx, d.ID)
					}, "正在刷新 Modem 短信…")
				})
				actions = append(actions, refreshSMSBtn)
				if d.Modem.SIM.PINState == "pin_required" || d.Modem.SIM.PINState == "retry_counter" {
					eqID := d.Modem.EquipmentID
					cardID := d.Modem.SIM.ICCID
					pinBtn := widget.NewButton("SIM PIN Unlock", func() {
						ws.showSIMPINModal(cardID, "", eqID)
					})
					pinBtn.Importance = widget.WarningImportance
					actions = append(actions, pinBtn)
				}
				readerObjs = append(readerObjs, container.NewVBox(
					guiLabel(fmt.Sprintf("Core Modem: %s (Equipment: %s)", d.ID, d.Modem.EquipmentID), true),
					guiLabel(fmt.Sprintf("SIM: %s · PIN: %s · 注册: %s",
						guiPresent(d.Modem.SIM.ICCID), guiPresent(d.Modem.SIM.PINState), guiPresent(d.Modem.Network.Registration)), false),
					container.NewHBox(actions...),
					widget.NewSeparator(),
				))
			}
		}
	}
	ws.localReadersBox.Objects = readerObjs
	ws.localReadersBox.Refresh()

	// 2. Modem & 4G Isolation card.
	guardObjs := []fyne.CanvasObject{}
	if ls != nil {
		ws.dataGuardLabel.SetText(dataGuardSummaryText(ls.DataGuard))
		if ls.DataGuard.QuarantineActive && ls.DataGuard.WFPEnforced {
			ws.dataGuardLabel.Importance = widget.SuccessImportance
		} else {
			ws.dataGuardLabel.Importance = widget.WarningImportance
		}
		ws.dataGuardLabel.Refresh()
		guardObjs = append(guardObjs, guiLabel(fmt.Sprintf("WFP Enforced: %t · Quarantine Active: %t · Borrow Active: %t · LUID: %s",
			ls.DataGuard.WFPEnforced, ls.DataGuard.QuarantineActive, ls.DataGuard.BorrowActive, guiPresent(ls.DataGuard.InterfaceLUID)), false))
		for _, m := range ls.Modems {
			guardObjs = append(guardObjs, guiLabel(fmt.Sprintf("Modem %s · 模式: %s · WFP: %t · 隔离: %t · 租借: %t · LUID: %s",
				m.EquipmentID, m.Mode, m.DataGuard.WFPEnforced, m.DataGuard.QuarantineActive, m.DataGuard.BorrowActive, guiPresent(m.DataGuard.InterfaceLUID)), false))
		}
	}
	if st.Authenticated {
		for _, dev := range st.Devices {
			if dev.ObservedOnly || dev.Kind != "modem" || dev.Mode != "adapted" || dev.Modem == nil || dev.Modem.Policy == nil {
				continue
			}
			d := dev
			pol := d.Modem.Policy.Desired
			sigTxt := "-"
			if d.Modem.Network.SignalPercent != nil {
				sigTxt = fmt.Sprintf("%d%%", *d.Modem.Network.SignalPercent)
			}
			guardObjs = append(guardObjs, guiLabel(fmt.Sprintf("运营商: %s · 注册: %s · 信号: %s · 数据: %s",
				guiPresent(d.Modem.Network.OperatorName), guiPresent(d.Modem.Network.Registration), sigTxt, guiPresent(d.Modem.Network.Data)), false))

			cellChk := widget.NewCheck("允许 4G 数据租借 (cellular_enabled)", nil)
			cellChk.Checked = pol.CellularEnabled
			cellChk.OnChanged = func(v bool) {
				ws.patchPolicyField(d.ID, agentlink.ModemPolicyPatch{CellularEnabled: &v})
			}
			connChk := widget.NewCheck("启用蜂窝连接 (connection_enabled)", nil)
			connChk.Checked = pol.ConnectionEnabled
			connChk.OnChanged = func(v bool) {
				ws.patchPolicyField(d.ID, agentlink.ModemPolicyPatch{ConnectionEnabled: &v})
			}
			flightChk := widget.NewCheck("飞行模式 (flight_mode)", nil)
			flightChk.Checked = pol.FlightMode
			flightChk.OnChanged = func(v bool) {
				ws.patchPolicyField(d.ID, agentlink.ModemPolicyPatch{FlightMode: &v})
			}
			roamChk := widget.NewCheck("漫游 (roaming_enabled)", nil)
			roamChk.Checked = pol.RoamingEnabled
			roamChk.OnChanged = func(v bool) {
				ws.patchPolicyField(d.ID, agentlink.ModemPolicyPatch{RoamingEnabled: &v})
			}
			apnEntry := widget.NewEntry()
			apnEntry.SetText(pol.SelectedProfile)
			apnEntry.SetPlaceHolder("APN Profile Name")
			apnBtn := widget.NewButton("应用 APN", func() {
				p := strings.TrimSpace(apnEntry.Text)
				ws.patchPolicyField(d.ID, agentlink.ModemPolicyPatch{SelectedProfile: &p})
			})
			guardObjs = append(guardObjs,
				container.NewGridWithColumns(2, cellChk, connChk, flightChk, roamChk),
				container.NewBorder(nil, nil, guiLabel("APN 配置:", false), apnBtn, apnEntry),
				widget.NewSeparator(),
			)
		}
	}
	if len(guardObjs) == 0 {
		guardObjs = append(guardObjs, guiLabel("无可用 Modem 策略控制（未登录或无 adapted Modem）", false))
	}
	ws.dataGuardBox.Objects = guardObjs
	ws.dataGuardBox.Refresh()

	// 3. USB/IP Raw Mode card.
	usbipObjs := []fyne.CanvasObject{}
	hwControlAllowed := ls != nil && ls.PipeCapabilities.HardwareControl
	if ls != nil {
		for _, m := range ls.Modems {
			if m.Mode != "raw" && !m.RawSourceActive {
				continue
			}
			eqID := m.EquipmentID
			row := container.NewVBox(guiLabel(fmt.Sprintf("本机 Raw Modem: %s (mode=%s, active=%t)", eqID, m.Mode, m.RawSourceActive), false))
			if hwControlAllowed {
				relBtn := widget.NewButton("本地硬件释放 (Pipe Release)", func() {
					ws.runDeviceAction(func(ctx context.Context) error {
						ops := ws.getLocalOps()
						if ops == nil {
							return nil
						}
						return ops.ReleaseRawMode(ctx, eqID, "")
					}, "正在通过本机权限释放 USB/IP…")
				})
				relBtn.Importance = widget.DangerImportance
				row.Add(container.NewHBox(relBtn))
			} else {
				row.Add(guiLabel("本地管线释放需管理员权限或 -confirm-hardware-control；请使用下方 Core 释放", false))
			}
			usbipObjs = append(usbipObjs, row)
		}
	}
	if st.Authenticated {
		for _, dev := range st.Devices {
			if dev.Mode != "raw" {
				continue
			}
			d := dev
			lineID := exactCoreDeviceLineID(d)
			eqID := ""
			cardID := ""
			importer := ""
			if d.Raw != nil {
				importer = d.Raw.ImporterAgentID
				if d.Raw.Binding != nil {
					if lineID == "" {
						lineID = d.Raw.Binding.LineID
					}
					eqID = d.Raw.Binding.EquipmentID
					cardID = d.Raw.Binding.CardID
				} else if d.Raw.Capture != nil {
					eqID = d.Raw.Capture.EquipmentID
					cardID = d.Raw.Capture.CardID
				}
			}
			if eqID == "" && d.Modem != nil {
				eqID = d.Modem.EquipmentID
				cardID = d.Modem.SIM.ICCID
			}
			info := fmt.Sprintf("Core Raw Device: %s · 绑定线路: %s · Importer: %s", d.ID, guiPresent(lineID), guiPresent(importer))
			box := container.NewVBox(guiLabel(info, false))
			if lineID != "" {
				coreRelBtn := widget.NewButton("Release USB/IP to Adapted", func() {
					ws.runDeviceAction(func(ctx context.Context) error {
						return ws.comms.ReleaseLineRawModem(ctx, lineID, eqID, cardID)
					}, "正在通过 Core 释放 USB/IP 穿透…")
				})
				coreRelBtn.Importance = widget.WarningImportance
				box.Add(container.NewHBox(coreRelBtn))
			}
			usbipObjs = append(usbipObjs, box)
		}
	}
	if len(usbipObjs) == 0 {
		usbipObjs = append(usbipObjs, guiLabel("当前所有 Modem 均处于本机适配 (adapted) 状态", false))
	}
	ws.usbipBox.Objects = usbipObjs
	ws.usbipBox.Refresh()
}

// --- Interactive UI Handlers ---

func (ws *windowsDesktopWorkspace) handleAuthButton() {
	if ws.comms.Snapshot().Authenticated {
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
			defer cancel()
			_ = ws.comms.Logout(ctx)
		})
		return
	}
	ws.showLoginModal()
}

func (ws *windowsDesktopWorkspace) showLoginModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	userEntry := widget.NewEntry()
	userEntry.SetText("admin")
	passEntry := widget.NewPasswordEntry()
	rememberChk := widget.NewCheck("记住登录会话（Windows 当前用户 DPAPI 加密）", nil)
	statusLbl := guiLabel("", false)

	form := widget.NewForm(
		widget.NewFormItem("操作员用户名", userEntry),
		widget.NewFormItem("密码", passEntry),
		widget.NewFormItem("", rememberChk),
	)
	var popup dialog.Dialog
	var inFlight, closed atomic.Bool
	var submitBtn *widget.Button
	submitBtn = widget.NewButtonWithIcon("登录", theme.LoginIcon(), func() {
		if closed.Load() || !inFlight.CompareAndSwap(false, true) {
			return
		}
		u := userEntry.Text
		p := passEntry.Text
		rem := rememberChk.Checked
		passEntry.SetText("")
		userEntry.Disable()
		passEntry.Disable()
		rememberChk.Disable()
		submitBtn.Disable()
		statusLbl.SetText("正在登录 Core…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			err := ws.comms.Login(ctx, u, p, rem)
			doFyneUI(func() {
				if closed.Load() || ws.closed.Load() || baseCtx.Err() != nil {
					inFlight.Store(false)
					return
				}
				inFlight.Store(false)
				if err != nil {
					userEntry.Enable()
					passEntry.Enable()
					rememberChk.Enable()
					submitBtn.Enable()
					statusLbl.SetText(err.Error())
					return
				}
				if popup != nil {
					popup.Hide()
				}
			})
		})
	})
	submitBtn.Importance = widget.HighImportance
	content := container.NewVBox(
		guiLabel("登录 Core 网关（仅操作员会话，不修改 Agent 凭据）", false),
		form,
		statusLbl,
		container.NewHBox(submitBtn),
	)
	popup = dialog.NewCustom("Core 操作员登录", "取消", content, ws.ctrl.window)
	popup.SetOnClosed(func() {
		closed.Store(true)
	})
	popup.Resize(fyne.NewSize(460, 280))
	popup.Show()
}

func (ws *windowsDesktopWorkspace) showSIMPINModal(cardID, readerName, equipmentID string) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	pinEntry := widget.NewPasswordEntry()
	pinEntry.SetPlaceHolder("4-8 位数字 PIN1")
	saveChk := widget.NewCheck("验证后保存到 Agent 配置", nil)
	statusLbl := guiLabel("提交前将先读取剩余尝试次数（<=2 次将拒绝自动提交）", false)

	var popup dialog.Dialog
	var inFlight, closed atomic.Bool
	var submitBtn *widget.Button
	submitBtn = widget.NewButton("解锁 SIM PIN", func() {
		if closed.Load() || !inFlight.CompareAndSwap(false, true) {
			return
		}
		pin := pinEntry.Text
		save := saveChk.Checked
		pinEntry.SetText("")
		pinEntry.Disable()
		saveChk.Disable()
		submitBtn.Disable()
		statusLbl.SetText("正在校验并解锁 SIM PIN…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
			defer cancel()
			resp, err := ws.comms.UnlockSIMPIN(ctx, cardID, readerName, equipmentID, pin, save)
			doFyneUI(func() {
				if closed.Load() || ws.closed.Load() || baseCtx.Err() != nil {
					inFlight.Store(false)
					return
				}
				inFlight.Store(false)
				if err != nil {
					pinEntry.Enable()
					saveChk.Enable()
					submitBtn.Enable()
					statusLbl.SetText(err.Error())
					return
				}
				ws.deviceStatusLbl.SetText(fmt.Sprintf("SIM PIN 状态：%s", resp.State))
				if popup != nil {
					popup.Hide()
				}
			})
		})
	})
	submitBtn.Importance = widget.HighImportance
	content := container.NewVBox(
		guiLabel(fmt.Sprintf("ICCID：%s", cardID), false),
		widget.NewForm(
			widget.NewFormItem("PIN1", pinEntry),
			widget.NewFormItem("", saveChk),
		),
		statusLbl,
		container.NewHBox(submitBtn),
	)
	popup = dialog.NewCustom("SIM PIN 解锁", "关闭", content, ws.ctrl.window)
	popup.SetOnClosed(func() {
		closed.Store(true)
	})
	popup.Resize(fyne.NewSize(440, 260))
	popup.Show()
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

func (ws *windowsDesktopWorkspace) rescanLocalReaders() {
	ws.runDeviceAction(func(ctx context.Context) error {
		ops := ws.getLocalOps()
		if ops == nil {
			return nil
		}
		readers, err := ops.RescanReaders(ctx)
		if err != nil {
			return err
		}
		ws.mu.Lock()
		if ws.localStatus == nil {
			ws.localStatus = &localStatusResponse{}
		}
		ws.localStatus.Readers = readers
		ws.mu.Unlock()
		return nil
	}, "正在重新扫描本机读卡器…")
}

func (ws *windowsDesktopWorkspace) reconcileDataGuard() {
	ws.runDeviceAction(func(ctx context.Context) error {
		ops := ws.getLocalOps()
		if ops == nil {
			return nil
		}
		guard, err := ops.ReconcileDataGuard(ctx)
		ws.mu.Lock()
		if ws.localStatus == nil {
			ws.localStatus = &localStatusResponse{}
		}
		ws.localStatus.DataGuard = guard
		ws.mu.Unlock()
		return err
	}, "正在核验并强制应用 4G WFP 隔离…")
}

func (ws *windowsDesktopWorkspace) patchPolicyField(deviceID string, patch agentlink.ModemPolicyPatch) {
	ws.runDeviceAction(func(ctx context.Context) error {
		_, err := ws.comms.PatchDevicePolicy(ctx, deviceID, patch)
		return err
	}, "正在更新 Modem 策略…")
}

func (ws *windowsDesktopWorkspace) runDeviceAction(op func(context.Context) error, progressMsg string) {
	ws.deviceStatusLbl.SetText(progressMsg)
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
		defer cancel()
		err := op(ctx)
		ws.refreshLocalStatusNow(ctx)
		doFyneUI(func() {
			if ws.closed.Load() || baseCtx.Err() != nil {
				return
			}
			if err != nil {
				ws.deviceStatusLbl.SetText(err.Error())
			} else {
				ws.deviceStatusLbl.SetText("操作完成")
			}
			ws.renderNow()
		})
	})
}

func (ws *windowsDesktopWorkspace) refreshLocalStatusAsync() {
	if ws == nil || ws.ctrl == nil || ws.ctrl.app == nil || !ws.started.Load() || ws.closed.Load() || ws.baseCtx().Err() != nil {
		return
	}
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 8*time.Second)
		defer cancel()
		ws.refreshLocalStatusNow(ctx)
		ws.scheduleRender()
	})
}

func (ws *windowsDesktopWorkspace) refreshLocalStatusNow(ctx context.Context) {
	ops := ws.getLocalOps()
	if ops == nil {
		return
	}
	st, err := ops.LocalStatus(ctx)
	ws.mu.Lock()
	if err != nil {
		ws.localStatusErr = err.Error()
	} else {
		ws.localStatusErr = ""
		ws.localStatus = &st
	}
	ws.mu.Unlock()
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
	ws.playbackEndpoints = play
	ws.captureEndpoints = capDevs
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

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
