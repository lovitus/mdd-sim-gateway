//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

type windowsDesktopWorkspace struct {
	ctrl     *guiController
	comms    *desktopCommsEngine
	localOps localOpsPipeClient

	mu                    sync.Mutex
	bgOnce                sync.Once
	started               atomic.Bool
	closed                atomic.Bool
	bgCtx                 context.Context
	bgCancel              context.CancelFunc
	bgWG                  sync.WaitGroup
	localStatus           *localStatusResponse
	localStatusErr        string
	lastAudioEnumAt       time.Time
	selectedLineID        string
	userSelectedLine      bool
	selectedCallMode      string
	selectedSMSMode       string
	selectedConvoKey      string
	composeNewSMS         bool
	lastRenderedDigest    string
	lastRecentCallsDigest string
	lastDevicesDigest     string
	prefsPath             string
	audioPrefsLoaded      bool
	refreshingAudio       atomic.Bool
	suppressSelectRender  atomic.Bool
	callTickerCancel      context.CancelFunc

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
	lineSelect         *widget.Select
	lineStatusBadge    *widget.Label
	callModeSelect     *widget.Select
	playbackSelect     *widget.Select
	captureSelect      *widget.Select
	probeAudioBtn      *widget.Button
	dialEntry          *widget.Entry
	callBtn            *widget.Button
	dialReadinessHint  *widget.Label
	activeCallBox      *fyne.Container
	activeCallLabel    *widget.Label
	muteBtn            *widget.Button
	hangupBtn          *widget.Button
	callStatusLabel    *widget.Label
	recentCallsBox     *fyne.Container
	convoListBox       *fyne.Container
	threadBox          *fyne.Container
	smsTransportSel    *widget.Select
	smsRecipientEntry  *widget.Entry
	smsBodyEntry       *widget.Entry
	smsSendBtn         *widget.Button
	smsUncertainBanner *widget.Label
	smsStatusLabel     *widget.Label

	// Devices & 4G tab widgets
	localReadersBox *fyne.Container
	dataGuardLabel  *widget.Label
	dataGuardBox    *fyne.Container
	usbipBox        *fyne.Container
	deviceStatusLbl *widget.Label

	// Local Proxy Pool & Local Mode IMEI binding widgets (gui && windows)
	proxyPoolStore        *dpapiProxyPoolStore
	lastProxyPoolDigest   string
	proxyFormInitialized  bool
	suppressProxySelect   atomic.Bool
	proxyCardSelect       *widget.Select
	proxyIMEIEntry        *widget.Entry
	proxyGenIMEIBtn       *widget.Button
	proxyEgressSelect     *widget.Select
	proxySaveBindingBtn   *widget.Button
	proxyAddBtn           *widget.Button
	proxySavedBindingsBox *fyne.Container
	proxyPoolListBox      *fyne.Container
	proxyStatusLabel      *widget.Label
	proxyCardIDByLabel    map[string]string
	proxyOptionIDByLabel  map[string]string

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
	ws.operatorChip.Wrapping = fyne.TextWrapOff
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
		nil, widget.NewSeparator(), nil,
		container.NewHBox(ws.incomingAnswer, ws.incomingReject),
		container.NewVBox(ws.incomingTitle, ws.incomingDetail),
	)
	ws.incomingBanner.Hide()

	ws.initCommsWidgets()
	ws.initDevicesWidgets()
	ws.initProxyPoolWidgets()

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
	result["local_proxy_pool"] = ws.diagnosticProxyPoolSummary()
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
	tickerCancel := ws.callTickerCancel
	ws.callTickerCancel = nil
	cancel := ws.bgCancel
	comms := ws.comms
	ws.mu.Unlock()
	if tickerCancel != nil {
		tickerCancel()
	}
	if cancel != nil {
		cancel()
	}
	if comms != nil {
		comms.Close()
	}
	ws.bgWG.Wait()
}

func (ws *windowsDesktopWorkspace) getPrefsPath() string {
	ws.mu.Lock()
	p := ws.prefsPath
	ws.mu.Unlock()
	if p != "" {
		return p
	}
	return defaultDesktopPrefsPath()
}

func (ws *windowsDesktopWorkspace) fetchServiceDiagnostics(ctx context.Context) ([]string, string, error) {
	ops := ws.getLocalOps()
	if ops == nil {
		return nil, "", nil
	}
	diag, err := ops.Diagnostics(ctx)
	if err != nil {
		return nil, "", err
	}
	return diag.Logs, diag.BuildVersion, nil
}

func (ws *windowsDesktopWorkspace) syncCallTicker(active *activeCallSession) {
	shouldRun := active != nil && active.Phase == "active" && !ws.closed.Load()
	ws.mu.Lock()
	running := ws.callTickerCancel != nil
	if !shouldRun {
		cancel := ws.callTickerCancel
		ws.callTickerCancel = nil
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
	ws.callTickerCancel = tCancel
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
					ws.updateActiveCallLabelFromEngine()
				})
			}
		}
	})
}

func (ws *windowsDesktopWorkspace) selectCommsTab() {
	if ws.tabsRef != nil && ws.commsTab != nil {
		ws.tabsRef.Select(ws.commsTab)
	}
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
		ws.ctrl.buildSettingsContent(),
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
	if ls != nil && ls.BuildVersion != "" && ws.ctrl != nil {
		ws.ctrl.updateVersionSkewBanner(ls.BuildVersion)
	}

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

	ws.renderCommsViews(st)
	ws.renderDevicesViews(st, ls, lsErr)
	ws.renderProxyPoolSection(ls)
	if ws.ctrl != nil {
		ws.ctrl.refreshDiagnosticsNow()
	}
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
