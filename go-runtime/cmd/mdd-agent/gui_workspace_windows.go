//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

type windowsDesktopWorkspace struct {
	ctrl              *guiController
	comms             *desktopCommsEngine
	localOps          localOpsPipeClient
	standaloneOps     *standaloneInProcessLocalOpsClient
	localVoWiFi       *localVoWiFiManager
	pendingCoreMissed *corePendingMissedTracker

	mu                      sync.Mutex
	bgOnce                  sync.Once
	started                 atomic.Bool
	closed                  atomic.Bool
	bgCtx                   context.Context
	bgCancel                context.CancelFunc
	bgWG                    sync.WaitGroup
	localStatus             *localStatusResponse
	localStatusErr          string
	lastAudioEnumAt         time.Time
	selectedLineID          string
	selectedLineSource      string
	selectedLineICCID       string
	selectedLineSessionGen  string
	selectedLineMissing     bool
	userSelectedLine        bool
	selectedCallMode        string
	selectedSMSMode         string
	selectedConvoKey        string
	composeNewSMS           bool
	smsComposeOpID          string
	smsComposeDraftSig      string
	smsSending              bool
	lastRenderedDigest      string
	lastRecentCallsDigest   string
	lastDevicesDigest       string
	lastHomeDigest          string
	lastLocalVoWiFiDigest   string
	lastCommsTabBadge       string
	prefsPath               string
	audioPrefsLoaded        bool
	autoRegCheckedOnce      bool
	refreshingAudio         atomic.Bool
	suppressSelectRender    atomic.Bool
	suppressESIMSelect      atomic.Bool
	callTickerCancel        context.CancelFunc
	localVoWiFiTickerCancel context.CancelFunc
	confirmUncertainSMSFn   func(title, body string, onConfirm func(bool))
	confirmPaidActionFn     func(title, body string, onConfirm func(bool))

	// Header widgets
	operatorChip   *widget.Label
	missedCallsBtn *widget.Button
	unreadSMSBtn   *widget.Button
	loginBtn       *widget.Button
	authBanner     *widget.Label
	incomingBanner *fyne.Container
	incomingTitle  *widget.Label
	incomingDetail *widget.Label
	incomingAllBtn *widget.Button
	incomingAnswer *widget.Button
	incomingReject *widget.Button
	activeIncoming *incomingCallItem
	tabsRef        *container.AppTabs
	homeTab        *container.TabItem
	commsTab       *container.TabItem
	esimTab        *container.TabItem
	devicesTab     *container.TabItem
	connectionTab  *container.TabItem
	diagnosticsTab *container.TabItem

	// Home Overview tab widgets
	homeHeroTitle   *widget.Label
	homeHeroDetail  *widget.Label
	homeHeroActions *fyne.Container
	homeReadersBox  *fyne.Container
	homeLinesBox    *fyne.Container
	homeAlertsBox   *fyne.Container

	// Comms tab widgets
	localVoWiFiBarBox  *fyne.Container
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
	reconcileCallBtn   *widget.Button
	hangupBtn          *widget.Button
	secondaryCallsBox  *fyne.Container
	primaryActiveCall  *activeCallSession
	callStatusLabel    *widget.Label
	recentCallsBox     *fyne.Container
	smsSearchEntry     *widget.Entry
	convoListBox       *fyne.Container
	threadBox          *fyne.Container
	smsReplyLineLbl    *widget.Label
	smsTransportSel    *widget.Select
	smsRecipientEntry  *widget.Entry
	smsBodyEntry       *widget.Entry
	smsSendBtn         *widget.Button
	smsUncertainBanner *widget.Label
	smsStatusLabel     *widget.Label

	// Devices & 4G tab widgets
	localReadersBox *fyne.Container
	remoteFleetBox  *fyne.Container
	dataGuardLabel  *widget.Label
	dataGuardBox    *fyne.Container
	usbipBox        *fyne.Container
	deviceStatusLbl *widget.Label

	// Local VoWiFi carrier presets & overrides store
	vowifiOverrides *dpapiVoWiFiOverridesStore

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

	// Local & Remote eSIM tab state & widgets
	esimSourceMode               string // "local" | "remote"
	esimSourceRadio              *widget.RadioGroup
	esimStore                    *dpapiESIMStore
	esimState                    *localESIMState
	remoteESIM                   *remoteESIMState
	remoteESIMLoading            bool
	remoteESIMReqSeq             uint64
	remoteESIMDetailSeq          map[string]uint64
	selectedRemoteESIMEID        string
	preferredRemoteESIMReader    string
	esimRemoteByLabel            map[string]string
	activeLocalESIMDownloadOp    string
	activeLocalESIMDownloadStage string
	esimReqSeq                   uint64
	esimLoading                  bool
	activeDownloadBridges        map[string]func()
	selectedESIMReader           string
	selectedESIMEID              string
	esimReaderByLabel            map[string]string
	esimElementByLabel           map[string]string
	esimReaderSelect             *widget.Select
	esimElementSelect            *widget.Select
	esimElementRow               *fyne.Container
	esimSummaryLabel             *widget.Label
	esimModeActionBox            *fyne.Container
	esimProfilesBox              *fyne.Container
	esimNotifsBox                *fyne.Container
	esimStatusLabel              *widget.Label
	esimRefreshBtn               *widget.Button
	esimDownloadBtn              *widget.Button

	// Local journals, unread attention & outbound notification widgets
	localJournals          *dpapiLocalJournalsStore
	attentionStore         *dpapiAttentionStore
	notifyEngine           *desktopNotifyEngine
	notifyFormInitialized  bool
	suppressNotifyFwdCheck atomic.Bool
	notifyProxyIDByLabel   map[string]string
	notifyEnabledChk       *widget.Check
	notifyIncomingSMSChk   *widget.Check
	notifyMissedCallChk    *widget.Check
	notifyFaultAlertChk    *widget.Check
	notifyForwardRemoteChk *widget.Check
	notifyTGEnabledChk     *widget.Check
	notifyTGBotTokenEntry  *widget.Entry
	notifyTGChatIDEntry    *widget.Entry
	notifyTGProxySel       *widget.Select
	notifyEmailEnabledChk  *widget.Check
	notifyEmailHostEntry   *widget.Entry
	notifyEmailPortEntry   *widget.Entry
	notifyEmailSecuritySel *widget.Select
	notifyEmailUserEntry   *widget.Entry
	notifyEmailPassEntry   *widget.Entry
	notifyEmailFromEntry   *widget.Entry
	notifyEmailToEntry     *widget.Entry
	notifyEmailProxySel    *widget.Select
	notifyStatusLbl        *widget.Label
	notifyReceiptsBox      *fyne.Container

	// Connection & Service tab operator auth & service access cards
	authCardStatus     *widget.Label
	authCardBtn        *widget.Button
	authCardPauseBtn   *widget.Button
	authCardSwitchBtn  *widget.Button
	svcAccessStatusLbl *widget.Label
	svcAccessActionBox *fyne.Container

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
	var standalone *standaloneInProcessLocalOpsClient
	if winClient, ok := ctrl.serviceClient.(*windowsManagementClient); ok && winClient != nil {
		pipeClient = &windowsLocalOpsPipeClient{installation: winClient.installation}
	} else if pendingStandalone := takePendingStandaloneLocalOps(); pendingStandalone != nil {
		standalone = pendingStandalone
		pipeClient = pendingStandalone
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
		standaloneOps:     standalone,
		selectedCallMode:  "vowifi",
		selectedSMSMode:   "auto",
		lineOptionByLabel: make(map[string]desktopLineOption),
		playbackIDByLabel: make(map[string]string),
		captureIDByLabel:  make(map[string]string),
		pendingCoreMissed: newCorePendingMissedTracker(2500 * time.Millisecond),
	}
	ws.localVoWiFi = newLocalVoWiFiManager(ws)
	ws.initWidgets()
	ws.comms = newDesktopCommsEngine(bgCtx, ctrl.settings, appInstance, nil, nil, nil)
	ws.comms.SetCoreAttentionHooks(ws.handleCoreNewSMS, ws.handleCoreIncomingSnapshot)
	ws.comms.SetOnCoreCallsRefreshed(ws.handleCoreCallsRefreshed)
	ws.comms.SetOnCoreAuthChange(func(scope coreNotifyScope) {
		ws.mu.Lock()
		ws.remoteESIM = nil
		ws.remoteESIMLoading = false
		ws.selectedRemoteESIMEID = ""
		ws.remoteESIMReqSeq++
		ws.remoteESIMDetailSeq = make(map[string]uint64)
		ws.mu.Unlock()
		ws.pendingCoreMissed.ApplyAuthScope(scope)
		syncAttentionOnCoreAuthChange(ws.getAttentionStore(), scope)
		ws.getNotifyEngine().SyncCoreScope(scope)
	})

	ws.homeTab = container.NewTabItemWithIcon("概览", theme.HomeIcon(), ws.buildHomeTab())
	ws.commsTab = container.NewTabItemWithIcon("通信", theme.MailSendIcon(), ws.buildCommsTab())
	ws.esimTab = container.NewTabItemWithIcon("eSIM", theme.ContentAddIcon(), ws.buildESIMTab())
	ws.devicesTab = container.NewTabItemWithIcon("设备与4G", theme.StorageIcon(), ws.buildDevicesTab())
	ws.connectionTab = container.NewTabItemWithIcon("连接与服务", theme.SettingsIcon(), ws.buildConnectionTab())
	ws.diagnosticsTab = container.NewTabItemWithIcon("诊断", theme.InfoIcon(), ctrl.buildDiagnosticsPanel())

	items := []*container.TabItem{ws.homeTab, ws.commsTab, ws.esimTab, ws.devicesTab, ws.connectionTab, ws.diagnosticsTab}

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

func (ws *windowsDesktopWorkspace) getComms() *desktopCommsEngine {
	if ws == nil {
		return nil
	}
	return ws.comms
}

func (ws *windowsDesktopWorkspace) onLocalIncomingCall(inc incomingCallItem) {
	if ws != nil && ws.comms != nil {
		ws.comms.notifyIncomingCall(inc)
	}
}

func (ws *windowsDesktopWorkspace) initWidgets() {
	ws.operatorChip = guiStatus("未登录（Local-Only）", widget.MediumImportance)
	ws.operatorChip.Wrapping = fyne.TextWrapOff
	ws.missedCallsBtn = widget.NewButton("未接来电: 0", func() {
		var st desktopCommsState
		if ws.comms != nil {
			st = ws.comms.Snapshot()
		}
		if _, err := ws.getAttentionStore().ClearAllMissedForOwner(st.Authenticated, st.CoreOwnerKey); err != nil {
			ws.setCallStatus("未接来电存储异常，拒绝清除计数：" + err.Error())
			ws.renderNow()
			return
		}
		ws.selectCommsTab()
		ws.renderNow()
	})
	ws.unreadSMSBtn = widget.NewButton("未读短信: 0", func() {
		var st desktopCommsState
		if ws.comms != nil {
			st = ws.comms.Snapshot()
		}
		if _, err := ws.getAttentionStore().ClearAllSMSForOwner(st.Authenticated, st.CoreOwnerKey); err != nil {
			ws.smsStatusLabel.SetText("未读短信存储异常，拒绝清除计数：" + err.Error())
			ws.renderNow()
			return
		}
		if st.Authenticated && ws.comms != nil {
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
	ws.incomingAllBtn = widget.NewButton("全部来电", ws.showAllIncomingCallsModal)
	ws.incomingAllBtn.Hide()
	ws.incomingAnswer = widget.NewButtonWithIcon("接听", theme.ConfirmIcon(), ws.answerBannerCall)
	ws.incomingAnswer.Importance = widget.SuccessImportance
	ws.incomingReject = widget.NewButtonWithIcon("拒接", theme.CancelIcon(), ws.rejectBannerCall)
	ws.incomingReject.Importance = widget.DangerImportance
	ws.incomingBanner = container.NewBorder(
		nil, widget.NewSeparator(), nil,
		container.NewHBox(ws.incomingAllBtn, ws.incomingAnswer, ws.incomingReject),
		container.NewVBox(ws.incomingTitle, ws.incomingDetail),
	)
	ws.incomingBanner.Hide()

	ws.initHomeWidgets()
	ws.initCommsWidgets()
	ws.initESIMWidgets()
	ws.initDevicesWidgets()
	ws.initProxyPoolWidgets()
	ws.initNotifyWidgets()
	ws.initServiceAccessWidgets()

	// Auth card on connection tab
	ws.authCardStatus = guiLabel("未登录 Core 操作员会话（仅本机管理模式 / Local-Only Mode）", false)
	ws.authCardBtn = widget.NewButtonWithIcon("登录 Core", theme.LoginIcon(), ws.handleAuthButton)
	ws.authCardPauseBtn = widget.NewButton("暂停实时流", ws.toggleCoreStreamPaused)
	ws.authCardPauseBtn.Hide()
	ws.authCardSwitchBtn = widget.NewButton("切换账号 / Core", ws.showLoginModal)
	ws.authCardSwitchBtn.Hide()
}

func (ws *windowsDesktopWorkspace) headerControls() []fyne.CanvasObject {
	return []fyne.CanvasObject{ws.operatorChip, ws.missedCallsBtn, ws.unreadSMSBtn, ws.loginBtn}
}

func (ws *windowsDesktopWorkspace) headerBanner() fyne.CanvasObject {
	return container.NewVBox(ws.authBanner, ws.incomingBanner)
}

func (ws *windowsDesktopWorkspace) setTabs(tabs *container.AppTabs) {
	ws.tabsRef = tabs
	att := ws.getAttentionStore()
	var st desktopCommsState
	if ws.comms != nil {
		st = ws.comms.Snapshot()
	}
	unreadSMS, unreadMissed, _, _ := att.ProjectAndPrune(buildCoreAttentionHydration(st))
	attErr := att.HealthError()
	if st.Authenticated && st.UnreadSMSCount > unreadSMS {
		unreadSMS = st.UnreadSMSCount
	}
	ws.syncCommsTabBadge(unreadSMS, unreadMissed, attErr != nil)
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
	lvTickerCancel := ws.localVoWiFiTickerCancel
	ws.localVoWiFiTickerCancel = nil
	cancel := ws.bgCancel
	comms := ws.comms
	lv := ws.localVoWiFi
	standalone := ws.standaloneOps
	notify := ws.notifyEngine
	bridges := make([]func(), 0, len(ws.activeDownloadBridges))
	for k, fn := range ws.activeDownloadBridges {
		if fn != nil {
			bridges = append(bridges, fn)
		}
		delete(ws.activeDownloadBridges, k)
	}
	ws.mu.Unlock()
	for _, fn := range bridges {
		fn()
	}
	if tickerCancel != nil {
		tickerCancel()
	}
	if lvTickerCancel != nil {
		lvTickerCancel()
	}
	if notify != nil {
		notify.Close()
	}
	if ws.pendingCoreMissed != nil {
		ws.pendingCoreMissed.Close()
	}
	if lv != nil {
		lv.Close()
	}
	if cancel != nil {
		cancel()
	}
	if comms != nil {
		comms.Close()
	}
	if standalone != nil {
		standalone.Close()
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
	return container.NewScroll(container.NewVBox(
		guiLabel("Core 操作员会话", true),
		ws.authCardStatus,
		container.NewHBox(ws.authCardBtn, ws.authCardPauseBtn, ws.authCardSwitchBtn),
		widget.NewSeparator(),
		ws.buildServiceAccessSection(),
		widget.NewSeparator(),
		ws.buildNotifySection(),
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
	st := ws.mergedCommsState(ws.comms.Snapshot())

	ws.mu.Lock()
	ls := ws.localStatus
	lsErr := ws.localStatusErr
	isStandalone := ws.standaloneOps != nil
	ws.mu.Unlock()
	if ls != nil && ls.BuildVersion != "" && ws.ctrl != nil {
		ws.ctrl.updateVersionSkewBanner(ls.BuildVersion)
	}

	if st.Authenticated {
		sessionNote := ""
		if st.PersistWarning != "" {
			sessionNote = " · 仅本次会话"
		}
		if st.StreamPaused {
			ws.operatorChip.Importance = widget.WarningImportance
			ws.operatorChip.SetText(fmt.Sprintf("已登录: %s (暂停%s)", st.Username, sessionNote))
		} else if st.PersistWarning != "" {
			ws.operatorChip.Importance = widget.WarningImportance
			ws.operatorChip.SetText(fmt.Sprintf("已登录: %s (仅本次)", st.Username))
		} else if st.WSState == "connected" {
			ws.operatorChip.Importance = widget.SuccessImportance
			ws.operatorChip.SetText(fmt.Sprintf("已登录: %s", st.Username))
		} else {
			ws.operatorChip.Importance = widget.SuccessImportance
			ws.operatorChip.SetText(fmt.Sprintf("已登录: %s (%s)", st.Username, st.WSState))
		}
		ws.loginBtn.SetText("退出登录")
		ws.loginBtn.SetIcon(theme.LogoutIcon())
		authDetail := fmt.Sprintf("已登录操作员：%s · 网关：%s · 实时流：%s", st.Username, guiPresent(st.BaseURL), st.WSState)
		if st.PersistWarning != "" {
			authDetail += "\n⚠ " + st.PersistWarning
		}
		ws.authCardStatus.SetText(authDetail)
		ws.authCardBtn.SetText("退出登录")
		if ws.authCardPauseBtn != nil {
			if st.StreamPaused {
				ws.authCardPauseBtn.SetText("恢复实时流")
			} else {
				ws.authCardPauseBtn.SetText("暂停实时流")
			}
			ws.authCardPauseBtn.Show()
		}
		if ws.authCardSwitchBtn != nil {
			ws.authCardSwitchBtn.Show()
		}
	} else if isStandalone {
		ws.operatorChip.Importance = widget.WarningImportance
		ws.operatorChip.SetText("独立离线本机模式")
		ws.loginBtn.SetText("登录 Core")
		ws.loginBtn.SetIcon(theme.LoginIcon())
		ws.authCardStatus.SetText("独立本机模式（未安装后台服务）：离线管理本机 eSIM 与本机 VoWiFi；也可随时登录远程 Core。")
		ws.authCardBtn.SetText("登录 Core")
		if ws.authCardPauseBtn != nil {
			ws.authCardPauseBtn.Hide()
		}
		if ws.authCardSwitchBtn != nil {
			ws.authCardSwitchBtn.Hide()
		}
	} else {
		ws.operatorChip.Importance = widget.MediumImportance
		ws.operatorChip.SetText("仅本机模式")
		ws.loginBtn.SetText("登录 Core")
		ws.loginBtn.SetIcon(theme.LoginIcon())
		ws.authCardStatus.SetText("未登录 Core 操作员会话（仅本机管理模式 / Local-Only Mode）")
		ws.authCardBtn.SetText("登录 Core")
		if ws.authCardPauseBtn != nil {
			ws.authCardPauseBtn.Hide()
		}
		if ws.authCardSwitchBtn != nil {
			ws.authCardSwitchBtn.Hide()
		}
	}
	ws.operatorChip.Refresh()

	att := ws.getAttentionStore()
	attErr := att.HealthError()
	unreadSMS, unreadMissed, _, _ := att.ProjectAndPrune(buildCoreAttentionHydration(st))
	if attErr != nil {
		ws.missedCallsBtn.SetText("未接来电: ! (存储异常)")
		ws.missedCallsBtn.Importance = widget.DangerImportance
		ws.unreadSMSBtn.SetText("未读短信: ! (存储异常)")
		ws.unreadSMSBtn.Importance = widget.DangerImportance
	} else {
		if st.Authenticated && st.UnreadSMSCount > unreadSMS {
			unreadSMS = st.UnreadSMSCount
		}
		ws.missedCallsBtn.SetText(fmt.Sprintf("未接来电: %d", unreadMissed))
		if unreadMissed > 0 {
			ws.missedCallsBtn.Importance = widget.DangerImportance
		} else {
			ws.missedCallsBtn.Importance = widget.MediumImportance
		}
		ws.unreadSMSBtn.SetText(fmt.Sprintf("未读短信: %d", unreadSMS))
		if unreadSMS > 0 {
			ws.unreadSMSBtn.Importance = widget.HighImportance
		} else {
			ws.unreadSMSBtn.Importance = widget.MediumImportance
		}
	}
	ws.missedCallsBtn.Refresh()
	ws.unreadSMSBtn.Refresh()
	ws.syncCommsTabBadge(unreadSMS, unreadMissed, attErr != nil)

	if st.SessionExpired && st.StatusBanner != "" {
		ws.authBanner.SetText(st.StatusBanner)
		ws.authBanner.Show()
	} else {
		ws.authBanner.Hide()
	}

	// Sticky incoming call banner across all tabs (only suppress an incoming
	// call if its own source+line already has an active call).
	var bannerIncoming *incomingCallItem
	for i := range st.IncomingCalls {
		cand := st.IncomingCalls[i]
		if cand.Source == "local" {
			busy := false
			for _, lc := range st.LocalActiveCalls {
				if lc.LineID == cand.LineID {
					busy = true
					break
				}
			}
			if !busy {
				cp := cand
				bannerIncoming = &cp
				break
			}
		} else if st.CoreActiveCall == nil {
			cp := cand
			bannerIncoming = &cp
			break
		}
	}
	if bannerIncoming != nil {
		inc := *bannerIncoming
		ws.mu.Lock()
		ws.activeIncoming = &inc
		ws.mu.Unlock()
		modeText := "VoWiFi"
		if inc.Source == "local" {
			modeText = "本机 VoWiFi"
		} else if inc.Mode == "cellular" {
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
		if ws.incomingAllBtn != nil {
			if len(st.IncomingCalls) > 1 {
				ws.incomingAllBtn.SetText(fmt.Sprintf("全部来电 (%d)", len(st.IncomingCalls)))
				ws.incomingAllBtn.Show()
			} else {
				ws.incomingAllBtn.Hide()
			}
		}
		ws.incomingBanner.Show()
	} else {
		ws.mu.Lock()
		ws.activeIncoming = nil
		ws.mu.Unlock()
		if ws.incomingAllBtn != nil {
			ws.incomingAllBtn.Hide()
		}
		ws.incomingBanner.Hide()
	}

	ws.renderHomeTab(st, ls, lsErr)
	ws.renderCommsViews(st)
	ws.renderLocalVoWiFiQuickBar(ls)
	ws.renderESIMTab(ls)
	ws.renderDevicesViews(st, ls, lsErr)
	ws.renderProxyPoolSection(ls)
	ws.renderNotifySection()
	ws.renderServiceAccessSection()
	if ws.ctrl != nil {
		ws.ctrl.refreshDiagnosticsNow()
	}
}

func (ws *windowsDesktopWorkspace) syncCommsTabBadge(unreadSMS, unreadMissed int, unhealthy bool) {
	if ws == nil || ws.commsTab == nil {
		return
	}
	total := unreadSMS + unreadMissed
	nextTitle := "通信"
	if unhealthy {
		nextTitle = "通信 (!)"
	} else if total > 0 {
		nextTitle = fmt.Sprintf("通信 (%d)", total)
	}
	ws.mu.Lock()
	changed := ws.lastCommsTabBadge != nextTitle
	if changed {
		ws.lastCommsTabBadge = nextTitle
	}
	ws.mu.Unlock()
	if ws.commsTab.Text != nextTitle {
		ws.commsTab.Text = nextTitle
		if ws.tabsRef != nil {
			ws.tabsRef.Refresh()
		}
	} else if changed && ws.tabsRef != nil {
		ws.tabsRef.Refresh()
	}
}

func (ws *windowsDesktopWorkspace) getLocalJournalsStore() *dpapiLocalJournalsStore {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.localJournals == nil {
		ws.localJournals = defaultDPAPILocalJournalsStore()
	}
	return ws.localJournals
}

func (ws *windowsDesktopWorkspace) getAttentionStore() *dpapiAttentionStore {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.attentionStore == nil {
		att := defaultDPAPIAttentionStore()
		att.SetTimestampResolver(ws.resolveUnreadEntryTimestamp)
		ws.attentionStore = att
	}
	return ws.attentionStore
}

// resolveUnreadEntryTimestamp reconstructs persisted event timestamps for legacy
// v1 unread attention migration from local DPAPI journals and Core comms snapshots (M5).
func (ws *windowsDesktopWorkspace) resolveUnreadEntryTimestamp(entryKey string) (time.Time, bool) {
	if ws == nil {
		return time.Time{}, false
	}
	if strings.HasPrefix(entryKey, "sms:") {
		eventID := strings.TrimPrefix(entryKey, "sms:")
		if msgs, _, err := ws.getLocalJournalsStore().Snapshot(); err == nil {
			for _, m := range msgs {
				if m.EventID == eventID {
					if !m.ObservedAt.IsZero() {
						return m.ObservedAt, true
					}
					if !m.ReceivedAt.IsZero() {
						return m.ReceivedAt, true
					}
				}
			}
		}
		if ws.comms != nil {
			snap := ws.comms.Snapshot()
			for _, m := range snap.Messages {
				if m.EventID == eventID {
					if !m.ObservedAt.IsZero() {
						return m.ObservedAt, true
					}
					if !m.ReceivedAt.IsZero() {
						return m.ReceivedAt, true
					}
				}
			}
		}
		return time.Time{}, false
	}
	if strings.HasPrefix(entryKey, "missed:") {
		rawID := strings.TrimPrefix(entryKey, "missed:")
		trimmed := strings.TrimPrefix(rawID, "missed:")
		callID := trimmed
		if idx := strings.IndexByte(trimmed, ':'); idx >= 0 && idx+1 < len(trimmed) {
			callID = trimmed[idx+1:]
		}
		matchCall := func(calls []callhistory.Record) (time.Time, bool) {
			for _, c := range calls {
				if c.ID == rawID || c.ID == callID || c.CallID == callID || c.ID == "local-call:"+callID {
					if !c.StartedAt.IsZero() {
						return c.StartedAt, true
					}
				}
			}
			return time.Time{}, false
		}
		if _, calls, err := ws.getLocalJournalsStore().Snapshot(); err == nil {
			if ts, ok := matchCall(calls); ok {
				return ts, true
			}
		}
		if ws.comms != nil {
			if ts, ok := matchCall(ws.comms.Snapshot().Calls); ok {
				return ts, true
			}
		}
	}
	return time.Time{}, false
}

func (ws *windowsDesktopWorkspace) getNotifyEngine() *desktopNotifyEngine {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.notifyEngine == nil {
		ws.notifyEngine = defaultDesktopNotifyEngine(func(proxyID string) (*clientproxy.Profile, error) {
			snap, err := ws.getProxyPoolStore().Snapshot()
			if err != nil {
				return nil, fmt.Errorf("本地代理池配置不可读：%w", err)
			}
			for i := range snap.Profiles {
				if snap.Profiles[i].ID == proxyID {
					cp := snap.Profiles[i]
					return &cp, nil
				}
			}
			return nil, fmt.Errorf("未在代理池中找到已绑定代理 %q", proxyID)
		})
		ws.notifyEngine.SetOnReceipt(ws.scheduleRender)
	}
	return ws.notifyEngine
}

func (ws *windowsDesktopWorkspace) localVoWiFiStates() []localVoWiFiSessionState {
	if ws == nil || ws.localVoWiFi == nil {
		return nil
	}
	return ws.localVoWiFi.SnapshotStates()
}

func (ws *windowsDesktopWorkspace) dispatchDesktopNotification(ev desktopNotifyEvent) {
	if ws == nil || ws.closed.Load() {
		return
	}
	_ = ws.getNotifyEngine().Enqueue(ev)
}

func (ws *windowsDesktopWorkspace) dispatchLocalFaultAlert(readerName, code, detail string) {
	ws.dispatchDesktopNotification(desktopNotifyEvent{
		DedupKey: "local:fault:" + readerName + ":" + code,
		Source:   "local",
		Kind:     "fault_alert",
		Title:    "[本机 VoWiFi 告警] " + readerName,
		Body:     fmt.Sprintf("状态码：%s\n详情：%s", code, detail),
	})
}

func (ws *windowsDesktopWorkspace) handleCoreNewSMS(scope coreNotifyScope, msg providermessages.Record) {
	if ws.comms != nil && !ws.comms.MatchesNotifyScope(scope) {
		return
	}
	threadKey := conversationThreadKey("core", msg.LineID, msg.CardID, msg.Transport, firstNonEmpty(msg.Sender, "unknown"))
	added, attErr := ws.getAttentionStore().RecordIncomingSMSForSession("core", scope, msg.EventID, threadKey)
	if attErr != nil {
		ws.scheduleRender()
		return
	}
	if added {
		ws.dispatchDesktopNotification(desktopNotifyEvent{
			DedupKey:  "core:sms:" + msg.EventID,
			Source:    "core",
			CoreScope: scope,
			Kind:      "incoming_sms",
			Title:     "[Core] 新短信 · " + firstNonEmpty(msg.Sender, msg.LineID),
			Body:      msg.Body,
		})
	}
}

func (ws *windowsDesktopWorkspace) onCoreMissedCommitted(scope coreNotifyScope, m incomingCallItem) {
	ws.dispatchDesktopNotification(desktopNotifyEvent{
		DedupKey:  "core:missed:" + firstNonEmpty(m.CallID, m.EventKey),
		Source:    "core",
		CoreScope: scope,
		Kind:      "missed_call",
		Title:     "[Core] 未接来电",
		Body:      fmt.Sprintf("线路：%s\n来电号码：%s", m.LineName, m.Caller),
	})
}

func (ws *windowsDesktopWorkspace) handleCoreIncomingSnapshot(scope coreNotifyScope, current []incomingCallItem) {
	if ws == nil || ws.comms == nil {
		return
	}
	ws.pendingCoreMissed.ObserveIncoming(scope, current, ws.comms, ws.getAttentionStore(), ws.onCoreMissedCommitted, ws.scheduleRender)
}

func (ws *windowsDesktopWorkspace) handleCoreCallsRefreshed(scope coreNotifyScope, callsRefreshedOK bool, callsReqStartedAt time.Time) {
	if ws == nil || ws.comms == nil {
		return
	}
	ws.pendingCoreMissed.ReconcileAfterCallsRefresh(scope, callsRefreshedOK, callsReqStartedAt, ws.comms, ws.getAttentionStore(), ws.onCoreMissedCommitted, ws.scheduleRender)
}

func (ws *windowsDesktopWorkspace) mergedCommsState(coreSt desktopCommsState) desktopCommsState {
	merged := coreSt
	if merged.CoreActiveCall == nil && coreSt.ActiveCall != nil {
		cp := *coreSt.ActiveCall
		if cp.Source == "" {
			cp.Source = "core"
		}
		merged.CoreActiveCall = &cp
	}
	localStates := ws.localVoWiFiStates()

	// Seed baseline unread SMS for local journal on first observation so historical
	// messages restored from DPAPI never produce phantom badges.
	localMsgs, localCalls, _ := ws.getLocalJournalsStore().Snapshot()
	att := ws.getAttentionStore()
	if !att.IsSourceSeeded("sms", "local") {
		ids := make([]string, 0, len(localMsgs))
		for _, m := range localMsgs {
			ids = append(ids, m.EventID)
		}
		_ = att.SeedSourceSMS("local", ids)
	}

	// Prepend local VoWiFi lines (Source="local") cleanly alongside Core lines
	// while keeping CoreActiveCall and LocalActiveCalls strictly distinct.
	var localLines []desktopLineOption
	var localActiveCalls []activeCallSession
	for _, lv := range localStates {
		if lv.State == "stopped" {
			continue
		}
		localLines = append(localLines, desktopLineOption{
			Source:            "local",
			ReaderName:        lv.ReaderName,
			LineID:            lv.LineID,
			Name:              "[本机 VoWiFi] " + lv.ReaderName,
			CardID:            lv.ICCID,
			SessionGeneration: lv.SessionGeneration,
			MSISDN:            lv.MSISDN,
			Enabled:           true,
			VoWiFiReady:       lv.State == "registered",
			VoWiFiSMS:         lv.State == "registered",
			LocalState:        lv.State,
			LocalDetail:       lv.Detail,
		})
		if lv.IncomingCall != nil {
			merged.IncomingCalls = append([]incomingCallItem{*lv.IncomingCall}, merged.IncomingCalls...)
		}
		if lv.ActiveCall != nil {
			ac := *lv.ActiveCall
			ac.Source = "local"
			localActiveCalls = append(localActiveCalls, ac)
		}
	}
	sort.Slice(localActiveCalls, func(i, j int) bool {
		return localActiveCalls[i].LineID < localActiveCalls[j].LineID
	})
	merged.LocalActiveCalls = localActiveCalls

	// Project ActiveCall strictly for the currently selected (Source, LineID)
	// so simultaneous Core and Local calls never overwrite each other.
	ws.mu.Lock()
	selSource := ws.selectedLineSource
	selLineID := ws.selectedLineID
	ws.mu.Unlock()
	merged.ActiveCall = selectActiveCallForLine(merged.CoreActiveCall, merged.LocalActiveCalls, selSource, selLineID)

	if len(localLines) > 0 {
		merged.Lines = append(localLines, merged.Lines...)
	}

	if len(localMsgs) > 0 {
		allMsgs := make([]providermessages.Record, 0, len(merged.Messages)+len(localMsgs))
		allMsgs = append(allMsgs, merged.Messages...)
		allMsgs = append(allMsgs, localMsgs...)
		merged.Messages = sortMessagesDesc(allMsgs)
		// Preserve summary-only server conversations while merging local threads.
		localConvs := buildConversations(localMsgs)
		merged.Conversations = append(append([]smsConversation(nil), localConvs...), merged.Conversations...)
		sort.Slice(merged.Conversations, func(i, j int) bool {
			if !merged.Conversations[i].LastAt.Equal(merged.Conversations[j].LastAt) {
				return merged.Conversations[i].LastAt.After(merged.Conversations[j].LastAt)
			}
			return merged.Conversations[i].Key < merged.Conversations[j].Key
		})
	}
	if len(localCalls) > 0 {
		allCalls := make([]callhistory.Record, 0, len(merged.Calls)+len(localCalls))
		allCalls = append(allCalls, merged.Calls...)
		allCalls = append(allCalls, localCalls...)
		sort.Slice(allCalls, func(i, j int) bool {
			if !allCalls[i].StartedAt.Equal(allCalls[j].StartedAt) {
				return allCalls[i].StartedAt.After(allCalls[j].StartedAt)
			}
			return allCalls[i].ID > allCalls[j].ID
		})
		merged.Calls = allCalls
	}

	// Attach per-thread unread counts to conversations.
	_, _, perThread, _ := att.ProjectAndPrune(buildCoreAttentionHydration(coreSt))
	for i := range merged.Conversations {
		merged.Conversations[i].Unread = perThread[merged.Conversations[i].Key]
	}
	return merged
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
	needAutoRegCheck := false
	if err != nil {
		ws.localStatusErr = err.Error()
	} else {
		ws.localStatusErr = ""
		ws.localStatus = &st
		if !ws.autoRegCheckedOnce {
			ws.autoRegCheckedOnce = true
			needAutoRegCheck = true
		}
	}
	ws.mu.Unlock()

	if needAutoRegCheck && ws.localVoWiFi != nil {
		if ws.getVoWiFiOverridesStore().Snapshot().AutoRegisterOnLocal {
			running := make(map[string]bool)
			for _, lv := range ws.localVoWiFi.SnapshotStates() {
				if lv.State != "stopped" {
					running[lv.ReaderName] = true
				}
			}
			for _, r := range st.Readers {
				if r.SharingMode == readerModeLocal && r.CardPresent && !running[r.ReaderName] {
					ws.startLocalVoWiFiForReader(r)
				}
			}
		}
	}
}

func (ws *windowsDesktopWorkspace) showAllIncomingCallsModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil || ws.comms == nil {
		return
	}
	st := ws.mergedCommsState(ws.comms.Snapshot())
	var d dialog.Dialog
	objs := []fyne.CanvasObject{}
	for _, item := range st.IncomingCalls {
		inc := item
		modeText := "VoWiFi"
		if inc.Source == "local" {
			modeText = "本机 VoWiFi"
		} else if inc.Mode == "cellular" {
			modeText = "4G 蜂窝"
		}
		ansBtn := widget.NewButtonWithIcon("接听", theme.ConfirmIcon(), func() {
			if d != nil {
				d.Hide()
			}
			ws.answerSpecificIncoming(inc)
		})
		ansBtn.Importance = widget.SuccessImportance
		if !inc.Actionable {
			ansBtn.Disable()
		}
		rejBtn := widget.NewButtonWithIcon("拒接", theme.CancelIcon(), func() {
			if d != nil {
				d.Hide()
			}
			ws.rejectSpecificIncoming(inc)
		})
		rejBtn.Importance = widget.DangerImportance
		detail := fmt.Sprintf("线路：%s · 模式：%s", inc.LineName, modeText)
		if !inc.Actionable && inc.Blocked != "" {
			detail += " · 不可接听 (" + inc.Blocked + ")"
		}
		objs = append(objs, container.NewVBox(
			guiLabel(fmt.Sprintf("%s (%s)", inc.Caller, modeText), true),
			guiLabel(detail, false),
			container.NewHBox(ansBtn, rejBtn),
			widget.NewSeparator(),
		))
	}
	if len(objs) == 0 {
		objs = append(objs, guiLabel("当前无响铃中的来电", false))
	}
	closeBtn := widget.NewButton("关闭", func() {
		if d != nil {
			d.Hide()
		}
	})
	content := container.NewBorder(
		nil,
		container.NewHBox(layout.NewSpacer(), closeBtn),
		nil, nil,
		container.NewVScroll(container.NewVBox(objs...)),
	)
	d = dialog.NewCustomWithoutButtons(fmt.Sprintf("全部响铃来电 (%d)", len(st.IncomingCalls)), content, ws.ctrl.window)
	d.Resize(fyne.NewSize(520, 360))
	d.Show()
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
