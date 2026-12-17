//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientnotify"
)

func (ws *windowsDesktopWorkspace) initNotifyWidgets() {
	ws.notifyEnabledChk = widget.NewCheck("启用本机出站通知转发（Telegram / SMTP 邮件）", nil)
	ws.notifyIncomingSMSChk = widget.NewCheck("新短信提醒", nil)
	ws.notifyMissedCallChk = widget.NewCheck("未接来电提醒", nil)
	ws.notifyFaultAlertChk = widget.NewCheck("本机 VoWiFi / 读卡器故障告警（60s 冷却）", nil)
	ws.notifyForwardRemoteChk = widget.NewCheck("转发远程 Core 事件（仅本次登录会话生效，切换账号或退出登录自动重置）", func(checked bool) {
		if ws.suppressNotifyFwdCheck.Load() {
			return
		}
		var scope coreNotifyScope
		if ws.comms != nil {
			scope = ws.comms.CoreScope()
		}
		applied := ws.getNotifyEngine().SetForwardRemoteEvents(scope, checked)
		if applied != checked {
			ws.suppressNotifyFwdCheck.Store(true)
			ws.notifyForwardRemoteChk.SetChecked(applied)
			ws.suppressNotifyFwdCheck.Store(false)
			if checked && !scope.Valid() {
				ws.notifyStatusLbl.SetText("请先登录 Core 操作员会话后再启用本次会话的远程事件转发")
			}
		}
	})

	ws.notifyTGEnabledChk = widget.NewCheck("启用 Telegram Bot 通道", nil)
	ws.notifyTGBotTokenEntry = widget.NewPasswordEntry()
	ws.notifyTGBotTokenEntry.SetPlaceHolder("123456:ABC-DEF...（DPAPI 加密保存，不入日志）")
	ws.notifyTGChatIDEntry = widget.NewEntry()
	ws.notifyTGChatIDEntry.SetPlaceHolder("Telegram Chat ID")
	ws.notifyTGProxySel = widget.NewSelect([]string{desktopProxyDirectOption}, nil)
	ws.notifyTGProxySel.SetSelected(desktopProxyDirectOption)

	ws.notifyEmailEnabledChk = widget.NewCheck("启用 SMTP 邮件通道", nil)
	ws.notifyEmailHostEntry = widget.NewEntry()
	ws.notifyEmailHostEntry.SetPlaceHolder("smtp.example.com")
	ws.notifyEmailPortEntry = widget.NewEntry()
	ws.notifyEmailPortEntry.SetText("587")
	ws.notifyEmailSecuritySel = widget.NewSelect([]string{clientnotify.SecurityAuto, clientnotify.SecurityTLS, clientnotify.SecuritySTARTTLS}, nil)
	ws.notifyEmailSecuritySel.SetSelected(clientnotify.SecurityAuto)
	ws.notifyEmailUserEntry = widget.NewEntry()
	ws.notifyEmailPassEntry = widget.NewPasswordEntry()
	ws.notifyEmailFromEntry = widget.NewEntry()
	ws.notifyEmailToEntry = widget.NewEntry()
	ws.notifyEmailToEntry.SetPlaceHolder("alert@example.com（多个用逗号分隔）")
	ws.notifyEmailProxySel = widget.NewSelect([]string{desktopProxyDirectOption}, nil)
	ws.notifyEmailProxySel.SetSelected(desktopProxyDirectOption)

	ws.notifyStatusLbl = guiLabel("", false)
	ws.notifyReceiptsBox = container.NewVBox(guiLabel("暂无最近通知投递回执", false))
	ws.notifyProxyIDByLabel = map[string]string{desktopProxyDirectOption: ""}
}

func (ws *windowsDesktopWorkspace) buildNotifySection() fyne.CanvasObject {
	saveBtn := widget.NewButtonWithIcon("保存通知配置", theme.DocumentSaveIcon(), ws.saveNotifyConfigFromUI)
	saveBtn.Importance = widget.HighImportance
	testTGBtn := widget.NewButton("测试 Telegram", func() { ws.testNotifyChannel(clientnotify.ChannelTelegram) })
	testEmailBtn := widget.NewButton("测试邮件", func() { ws.testNotifyChannel(clientnotify.ChannelEmail) })

	tgForm := widget.NewForm(
		widget.NewFormItem("Bot Token", ws.notifyTGBotTokenEntry),
		widget.NewFormItem("Chat ID", ws.notifyTGChatIDEntry),
		widget.NewFormItem("代理出口", ws.notifyTGProxySel),
	)
	emailForm := widget.NewForm(
		widget.NewFormItem("SMTP 主机", ws.notifyEmailHostEntry),
		widget.NewFormItem("端口", ws.notifyEmailPortEntry),
		widget.NewFormItem("加密方式", ws.notifyEmailSecuritySel),
		widget.NewFormItem("用户名", ws.notifyEmailUserEntry),
		widget.NewFormItem("密码 / 应用密钥", ws.notifyEmailPassEntry),
		widget.NewFormItem("发件人 (From)", ws.notifyEmailFromEntry),
		widget.NewFormItem("收件人 (To)", ws.notifyEmailToEntry),
		widget.NewFormItem("代理出口", ws.notifyEmailProxySel),
	)

	return container.NewVBox(
		guiLabel("本机通知转发 (Telegram Bot / SMTP 邮件)", true),
		ws.notifyEnabledChk,
		container.NewHBox(ws.notifyIncomingSMSChk, ws.notifyMissedCallChk, ws.notifyFaultAlertChk),
		ws.notifyForwardRemoteChk,
		widget.NewSeparator(),
		ws.notifyTGEnabledChk,
		tgForm,
		widget.NewSeparator(),
		ws.notifyEmailEnabledChk,
		emailForm,
		container.NewHBox(saveBtn, testTGBtn, testEmailBtn),
		ws.notifyStatusLbl,
		guiLabel("最近 20 条脱敏投递回执", true),
		ws.notifyReceiptsBox,
	)
}

func (ws *windowsDesktopWorkspace) collectNotifyConfigFromUI() desktopNotifyConfig {
	port, err := strconv.Atoi(strings.TrimSpace(ws.notifyEmailPortEntry.Text))
	if err != nil || port <= 0 || port > 65535 {
		port = 587
	}
	ws.mu.Lock()
	tgProxyID := ws.notifyProxyIDByLabel[ws.notifyTGProxySel.Selected]
	emailProxyID := ws.notifyProxyIDByLabel[ws.notifyEmailProxySel.Selected]
	ws.mu.Unlock()
	return desktopNotifyConfig{
		SchemaVersion:   1,
		Enabled:         ws.notifyEnabledChk.Checked,
		TelegramEnabled: ws.notifyTGEnabledChk.Checked,
		Telegram: clientnotify.TelegramConfig{
			BotToken: strings.TrimSpace(ws.notifyTGBotTokenEntry.Text),
			ChatID:   strings.TrimSpace(ws.notifyTGChatIDEntry.Text),
		},
		TelegramProxyID: tgProxyID,
		EmailEnabled:    ws.notifyEmailEnabledChk.Checked,
		Email: clientnotify.EmailConfig{
			Host:     strings.TrimSpace(ws.notifyEmailHostEntry.Text),
			Port:     port,
			Security: strings.TrimSpace(ws.notifyEmailSecuritySel.Selected),
			Username: strings.TrimSpace(ws.notifyEmailUserEntry.Text),
			Password: ws.notifyEmailPassEntry.Text,
			From:     strings.TrimSpace(ws.notifyEmailFromEntry.Text),
			To:       strings.TrimSpace(ws.notifyEmailToEntry.Text),
		},
		EmailProxyID:      emailProxyID,
		NotifyIncomingSMS: ws.notifyIncomingSMSChk.Checked,
		NotifyMissedCall:  ws.notifyMissedCallChk.Checked,
		NotifyFaultAlert:  ws.notifyFaultAlertChk.Checked,
	}
}

func (ws *windowsDesktopWorkspace) saveNotifyConfigFromUI() {
	cfg := ws.collectNotifyConfigFromUI()
	if err := ws.getNotifyEngine().SaveConfig(cfg); err != nil {
		ws.notifyStatusLbl.SetText("保存失败：" + err.Error())
		return
	}
	ws.notifyStatusLbl.SetText("通知配置已通过 DPAPI 加密保存")
}

func (ws *windowsDesktopWorkspace) testNotifyChannel(channel string) {
	cfg := ws.collectNotifyConfigFromUI()
	ws.notifyStatusLbl.SetText("正在发送测试通知 (" + channel + ")…")
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 25*time.Second)
		defer cancel()
		res := ws.getNotifyEngine().TestChannel(ctx, cfg, channel)
		doFyneUI(func() {
			if ws.closed.Load() {
				return
			}
			if res.OK {
				ws.notifyStatusLbl.SetText(fmt.Sprintf("%s 测试发送成功 (%dms)", channel, res.LatencyMS))
			} else {
				ws.notifyStatusLbl.SetText(fmt.Sprintf("%s 测试失败：%s (%s)", channel, res.Code, res.Error))
			}
			ws.renderNotifySection()
		})
	})
}

func (ws *windowsDesktopWorkspace) renderNotifySection() {
	if ws == nil || ws.notifyEnabledChk == nil {
		return
	}
	// Refresh available proxy pool egress options.
	opts := []string{desktopProxyDirectOption}
	idByLabel := map[string]string{desktopProxyDirectOption: ""}
	labelByID := map[string]string{"": desktopProxyDirectOption}
	if snap, err := ws.getProxyPoolStore().Snapshot(); err == nil {
		for _, p := range snap.Profiles {
			lbl := fmt.Sprintf("%s (%s)", firstNonEmpty(p.Name, p.ID), p.Type)
			opts = append(opts, lbl)
			idByLabel[lbl] = p.ID
			labelByID[p.ID] = lbl
		}
	}
	ws.mu.Lock()
	ws.notifyProxyIDByLabel = idByLabel
	initDone := ws.notifyFormInitialized
	ws.mu.Unlock()

	if !equalStringSlices(ws.notifyTGProxySel.Options, opts) {
		ws.notifyTGProxySel.Options = opts
		ws.notifyTGProxySel.Refresh()
	}
	if !equalStringSlices(ws.notifyEmailProxySel.Options, opts) {
		ws.notifyEmailProxySel.Options = opts
		ws.notifyEmailProxySel.Refresh()
	}

	if !initDone {
		cfg, _, err := ws.getNotifyEngine().Config()
		ws.mu.Lock()
		ws.notifyFormInitialized = true
		ws.mu.Unlock()
		if err != nil {
			ws.notifyStatusLbl.SetText("读取本地通知配置失败（已拒绝覆盖）：" + err.Error())
		} else {
			ws.notifyEnabledChk.SetChecked(cfg.Enabled)
			ws.notifyIncomingSMSChk.SetChecked(cfg.NotifyIncomingSMS)
			ws.notifyMissedCallChk.SetChecked(cfg.NotifyMissedCall)
			ws.notifyFaultAlertChk.SetChecked(cfg.NotifyFaultAlert)
			ws.notifyTGEnabledChk.SetChecked(cfg.TelegramEnabled)
			ws.notifyTGBotTokenEntry.SetText(cfg.Telegram.BotToken)
			ws.notifyTGChatIDEntry.SetText(cfg.Telegram.ChatID)
			if lbl, ok := labelByID[cfg.TelegramProxyID]; ok {
				ws.notifyTGProxySel.SetSelected(lbl)
			}
			ws.notifyEmailEnabledChk.SetChecked(cfg.EmailEnabled)
			ws.notifyEmailHostEntry.SetText(cfg.Email.Host)
			if cfg.Email.Port > 0 {
				ws.notifyEmailPortEntry.SetText(strconv.Itoa(cfg.Email.Port))
			}
			if cfg.Email.Security != "" {
				ws.notifyEmailSecuritySel.SetSelected(cfg.Email.Security)
			}
			ws.notifyEmailUserEntry.SetText(cfg.Email.Username)
			ws.notifyEmailPassEntry.SetText(cfg.Email.Password)
			ws.notifyEmailFromEntry.SetText(cfg.Email.From)
			ws.notifyEmailToEntry.SetText(cfg.Email.To)
			if lbl, ok := labelByID[cfg.EmailProxyID]; ok {
				ws.notifyEmailProxySel.SetSelected(lbl)
			}
		}
	}

	// Keep remote-event forwarding checkbox strictly synced with active Core auth scope.
	var scope coreNotifyScope
	if ws.comms != nil {
		scope = ws.comms.CoreScope()
	}
	ws.getNotifyEngine().SyncCoreScope(scope)
	fwdAllowed := ws.getNotifyEngine().ForwardRemoteEnabledFor(scope)
	ws.suppressNotifyFwdCheck.Store(true)
	if ws.notifyForwardRemoteChk.Checked != fwdAllowed {
		ws.notifyForwardRemoteChk.SetChecked(fwdAllowed)
	}
	if scope.Valid() {
		ws.notifyForwardRemoteChk.Enable()
	} else {
		ws.notifyForwardRemoteChk.Disable()
	}
	ws.suppressNotifyFwdCheck.Store(false)

	// M4: Surface queue overflow drops and DPAPI receipt persistence failures visibly.
	dropped, persistErr := ws.getNotifyEngine().HealthStatus()
	var healthMsgs []string
	if dropped > 0 {
		healthMsgs = append(healthMsgs, fmt.Sprintf("通知投递队列已满，累计丢弃 %d 条待发事件", dropped))
	}
	if persistErr != nil {
		healthMsgs = append(healthMsgs, "通知配置/回执 DPAPI 落盘异常："+persistErr.Error())
	}
	if len(healthMsgs) > 0 {
		ws.notifyStatusLbl.SetText("警告：" + strings.Join(healthMsgs, "；"))
	}

	// Render 20-entry scrubbed receipt log.
	receipts := ws.getNotifyEngine().Receipts()
	objs := make([]fyne.CanvasObject, 0, max(1, len(receipts)+len(healthMsgs)))
	for _, msg := range healthMsgs {
		objs = append(objs, guiStatus("警告："+msg, widget.DangerImportance))
	}
	for _, r := range receipts {
		statusText := "成功"
		imp := widget.SuccessImportance
		if !r.OK {
			statusText = "失败"
			imp = widget.DangerImportance
		}
		objs = append(objs, guiStatus(fmt.Sprintf("%s · [%s] %s · %s · %s (%dms)",
			r.At.Local().Format("15:04:05"), r.Channel, r.EventKind, statusText, r.Summary, r.LatencyMS), imp))
	}
	if len(objs) == 0 {
		objs = append(objs, guiLabel("暂无最近通知投递回执", false))
	}
	ws.notifyReceiptsBox.Objects = objs
	ws.notifyReceiptsBox.Refresh()
}
