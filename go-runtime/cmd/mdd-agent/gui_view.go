//go:build gui && (darwin || windows)

package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"net/url"
	"runtime"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/redactedlog"
)

type agentTheme struct{ fyne.Theme }

func (current agentTheme) Color(name fyne.ThemeColorName, variant fyne.ThemeVariant) color.Color {
	dark := variant == theme.VariantDark
	switch name {
	case theme.ColorNameForegroundOnPrimary, theme.ColorNameForegroundOnSuccess, theme.ColorNameForegroundOnWarning, theme.ColorNameForegroundOnError:
		if dark {
			return color.NRGBA{R: 18, G: 25, B: 28, A: 255}
		}
		return color.White
	case theme.ColorNamePrimary:
		if dark {
			return color.NRGBA{R: 79, G: 195, B: 183, A: 255}
		}
		return color.NRGBA{R: 0, G: 103, B: 94, A: 255}
	case theme.ColorNameSuccess:
		if dark {
			return color.NRGBA{R: 104, G: 211, B: 145, A: 255}
		}
		return color.NRGBA{R: 24, G: 111, B: 57, A: 255}
	case theme.ColorNameWarning:
		if dark {
			return color.NRGBA{R: 255, G: 200, B: 87, A: 255}
		}
		return color.NRGBA{R: 146, G: 84, B: 0, A: 255}
	case theme.ColorNameError:
		if dark {
			return color.NRGBA{R: 255, G: 139, B: 139, A: 255}
		}
		return color.NRGBA{R: 180, G: 35, B: 24, A: 255}
	}
	return current.Theme.Color(name, variant)
}

func guiLabel(text string, bold bool) *widget.Label {
	label := widget.NewLabel(text)
	label.Wrapping = fyne.TextWrapWord
	label.TextStyle.Bold = bold
	return label
}

func guiInlineLabel(text string, bold bool) *widget.Label {
	label := widget.NewLabel(text)
	label.Wrapping = fyne.TextWrapOff
	label.TextStyle.Bold = bold
	return label
}

func guiStatus(text string, importance widget.Importance) *widget.Label {
	label := guiLabel(text, true)
	label.Importance = importance
	return label
}

type desktopViewHooks interface {
	headerControls() []fyne.CanvasObject
	headerBanner() fyne.CanvasObject
	setTabs(tabs *container.AppTabs)
	startBackground()
	onSnapshot(value map[string]any)
	onDiagnosticExtras(result map[string]any)
	onClosed()
}

type desktopDiagnosticsProvider interface {
	fetchServiceDiagnostics(ctx context.Context) ([]string, string, error)
}

func (controller *guiController) initWidgets() {
	controller.versionSkewBanner = guiStatus("", widget.WarningImportance)
	controller.versionSkewBanner.Hide()
	controller.summary = guiLabel("正在读取本机运行状态", true)
	controller.connection = guiStatus("Core 连接：未确认", widget.WarningImportance)
	controller.service = guiStatus("Windows 服务：未确认", widget.WarningImportance)
	if runtime.GOOS != "windows" {
		controller.service.Hide()
	}
	controller.devices = container.NewVBox(guiLabel("正在读取设备", false))
	controller.rawModes = container.NewVBox()
	controller.rawModes.Hide()
	controller.actionStatus = guiLabel("", false)
	controller.savedStatus = guiLabel("磁盘配置；运行进程是否已加载此版本尚未确认", false)
	controller.savedInfo = guiLabel("", false)
	controller.runningInfo = guiLabel("", false)
	if controller.serviceClient == nil {
		controller.runningInfo.Hide()
	}
	controller.showSavedConfig(controller.settings)
	controller.details = widget.NewMultiLineEntry()
	controller.details.Wrapping = fyne.TextWrapWord
	// Keep the diagnostic view selectable without rendering disabled low-contrast text.
	controller.details.OnChanged = func(value string) {
		if value != controller.diagnosticText {
			controller.details.SetText(controller.diagnosticText)
		}
	}
}

func (controller *guiController) buildOverviewPanel() fyne.CanvasObject {
	return container.NewVScroll(container.NewVBox(
		guiLabel("本机运行状态", true), controller.service, controller.summary, controller.connection,
		widget.NewSeparator(), guiLabel("当前设备", true), controller.devices,
	))
}

func (controller *guiController) buildSettingsContent() fyne.CanvasObject {
	edit := controller.actionButton("修改连接配置", theme.SettingsIcon(), controller.editConnection)
	edit.Importance = widget.HighImportance
	return container.NewVBox(
		controller.runningInfo, guiLabel("下次启动配置", true), controller.savedStatus, controller.savedInfo,
		container.NewHBox(edit), widget.NewSeparator(), guiLabel("运行管理", true), controller.buttons(),
		controller.rawModes,
	)
}

func (controller *guiController) buildSettingsPanel() fyne.CanvasObject {
	return container.NewVScroll(controller.buildSettingsContent())
}

func (controller *guiController) buildDiagnosticsPanel() fyne.CanvasObject {
	copyDetails := widget.NewButtonWithIcon("复制脱敏诊断", theme.ContentCopyIcon(), func() {
		controller.window.Clipboard().SetContent(controller.diagnosticText)
	})
	exportZip := widget.NewButtonWithIcon("导出脱敏诊断包 (.zip)", theme.DocumentSaveIcon(), controller.exportDiagnosticsZip)
	return container.NewBorder(container.NewHBox(copyDetails, exportZip), nil, nil, nil, controller.details)
}

func (controller *guiController) localBuildVersion() string {
	if controller != nil && strings.TrimSpace(controller.buildVersion) != "" {
		return strings.TrimSpace(controller.buildVersion)
	}
	return buildidentity.Read().DisplayVersion()
}

func (controller *guiController) updateVersionSkewBanner(serviceVersion string) {
	if controller == nil || controller.versionSkewBanner == nil {
		return
	}
	serviceVersion = strings.TrimSpace(serviceVersion)
	localVersion := controller.localBuildVersion()
	if serviceVersion != "" && localVersion != "" && serviceVersion != localVersion {
		controller.versionSkewBanner.SetText(fmt.Sprintf("GUI 版本 (%s) 与本机服务版本 (%s) 不一致，请确认维护升级", localVersion, serviceVersion))
		controller.versionSkewBanner.Show()
		return
	}
	controller.versionSkewBanner.Hide()
}

func serviceBuildVersion(value map[string]any) string {
	if state, ok := value["managed_state"].(localManagementState); ok && strings.TrimSpace(state.BuildVersion) != "" {
		return strings.TrimSpace(state.BuildVersion)
	}
	if ver, ok := value["service_build_version"].(string); ok && strings.TrimSpace(ver) != "" {
		return strings.TrimSpace(ver)
	}
	return ""
}

func buildRedactedDiagnosticsZip(diagnosticJSON string, guiLogs, serviceLogs []string, localVersion, serviceVersion string) ([]byte, error) {
	if strings.TrimSpace(diagnosticJSON) == "" {
		diagnosticJSON = "{}"
	}
	cleanGUILogs := make([]string, 0, len(guiLogs))
	for _, line := range guiLogs {
		if redacted := redactedlog.RedactString(strings.TrimSpace(line)); redacted != "" {
			cleanGUILogs = append(cleanGUILogs, redacted)
		}
	}
	cleanServiceLogs := make([]string, 0, len(serviceLogs))
	for _, line := range serviceLogs {
		if redacted := redactedlog.RedactString(strings.TrimSpace(line)); redacted != "" {
			cleanServiceLogs = append(cleanServiceLogs, redacted)
		}
	}

	manifest := map[string]any{
		"format":               1,
		"created_at":           time.Now().UTC().Format(time.RFC3339),
		"platform":             runtime.GOOS,
		"architecture":         runtime.GOARCH,
		"gui_build_version":    strings.TrimSpace(localVersion),
		"redacted":             true,
		"contains_credentials": false,
		"gui_log_lines":        len(cleanGUILogs),
		"service_log_lines":    len(cleanServiceLogs),
	}
	if strings.TrimSpace(serviceVersion) != "" {
		manifest["service_build_version"] = strings.TrimSpace(serviceVersion)
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	manifestBytes = append(manifestBytes, '\n')

	var logsBuf strings.Builder
	logsBuf.WriteString("=== GUI Rolling Logs (Redacted) ===\n")
	if len(cleanGUILogs) == 0 {
		logsBuf.WriteString("(empty)\n")
	} else {
		for _, line := range cleanGUILogs {
			logsBuf.WriteString(line)
			logsBuf.WriteByte('\n')
		}
	}
	if len(cleanServiceLogs) > 0 {
		logsBuf.WriteString("\n=== Local Service Rolling Logs (Redacted) ===\n")
		for _, line := range cleanServiceLogs {
			logsBuf.WriteString(line)
			logsBuf.WriteByte('\n')
		}
	}

	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	entries := []struct {
		name string
		data []byte
	}{
		{"manifest.json", manifestBytes},
		{"diagnostic-redacted.json", []byte(strings.TrimSpace(diagnosticJSON) + "\n")},
		{"logs-redacted.txt", []byte(logsBuf.String())},
	}
	for _, item := range entries {
		w, createErr := zw.CreateHeader(&zip.FileHeader{
			Name:     item.name,
			Method:   zip.Deflate,
			Modified: time.Now().UTC(),
		})
		if createErr != nil {
			_ = zw.Close()
			return nil, createErr
		}
		if _, writeErr := w.Write(item.data); writeErr != nil {
			_ = zw.Close()
			return nil, writeErr
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (controller *guiController) exportDiagnosticsZip() {
	if controller == nil || controller.window == nil {
		return
	}
	controller.refreshDiagnosticsNow()
	diagText := controller.diagnosticText
	if strings.TrimSpace(diagText) == "" {
		diagText = guiDiagnostic(map[string]any{})
	}
	localVersion := controller.localBuildVersion()
	saveDialog := dialog.NewFileSave(func(writer fyne.URIWriteCloser, err error) {
		if err != nil {
			dialog.ShowError(err, controller.window)
			return
		}
		if writer == nil {
			return
		}
		go func() {
			defer writer.Close()
			var serviceLogs []string
			var serviceVersion string
			if provider, ok := controller.desktopHooks.(desktopDiagnosticsProvider); ok && provider != nil {
				baseCtx := controller.ctx
				if baseCtx == nil {
					baseCtx = context.Background()
				}
				ctx, cancel := context.WithTimeout(baseCtx, 3*time.Second)
				logs, ver, diagErr := provider.fetchServiceDiagnostics(ctx)
				cancel()
				if diagErr == nil {
					serviceLogs = logs
					serviceVersion = ver
				}
			}
			guiLogs := redactedlog.Default().Lines(redactedlog.DefaultCapacity)
			payload, zipErr := buildRedactedDiagnosticsZip(diagText, guiLogs, serviceLogs, localVersion, serviceVersion)
			if zipErr == nil {
				_, zipErr = writer.Write(payload)
			}
			doFyneUI(func() {
				if controller.ctx != nil && controller.ctx.Err() != nil {
					return
				}
				if zipErr != nil {
					dialog.ShowError(zipErr, controller.window)
					return
				}
				if controller.actionStatus != nil {
					controller.actionStatus.SetText("已导出脱敏诊断包 (.zip)")
				}
			})
		}()
	}, controller.window)
	saveDialog.SetFileName(fmt.Sprintf("mdd-diagnostics-redacted-%s.zip", time.Now().UTC().Format("20060102-150405")))
	saveDialog.Show()
}

func (controller *guiController) content() fyne.CanvasObject {
	controller.initWidgets()
	refresh := widget.NewButtonWithIcon("刷新", theme.ViewRefreshIcon(), controller.requestRefresh)
	web := widget.NewButtonWithIcon("打开网关", theme.ComputerIcon(), func() {
		endpoint, err := url.Parse(controller.settings.Agent.ServerURL)
		if err != nil || endpoint.Scheme != "wss" || endpoint.User != nil {
			return
		}
		endpoint.Scheme, endpoint.Path, endpoint.RawQuery, endpoint.Fragment = "https", "/", "", ""
		appInstance := controller.app
		if appInstance == nil {
			appInstance = fyne.CurrentApp()
		}
		if err = appInstance.OpenURL(endpoint); err != nil {
			controller.actionStatus.SetText(err.Error())
		}
	})
	tabItems, hooks := buildPlatformTabs(controller)
	controller.desktopHooks = hooks
	rightControls := []fyne.CanvasObject{}
	if hooks != nil {
		rightControls = append(rightControls, hooks.headerControls()...)
	}
	rightControls = append(rightControls, web, refresh)
	topBar := container.NewBorder(nil, nil, guiInlineLabel("MDD Agent", true), container.NewHBox(rightControls...), nil)
	headerItems := []fyne.CanvasObject{topBar, controller.versionSkewBanner}
	if hooks != nil {
		if banner := hooks.headerBanner(); banner != nil {
			headerItems = append(headerItems, banner)
		}
	}
	var header fyne.CanvasObject = topBar
	if len(headerItems) > 1 {
		header = container.NewVBox(headerItems...)
	}
	tabs := container.NewAppTabs(tabItems...)
	if hooks != nil {
		hooks.setTabs(tabs)
	}
	return container.NewPadded(container.NewBorder(header, controller.actionStatus, nil, nil, tabs))
}

func (controller *guiController) showSavedConfig(settings config) {
	controller.savedInfo.SetText(guiSavedConnection(settings, controller.settings).Text + "\n配置文件：" + controller.configPath)
}

type guiSavedConfig struct {
	Text    string
	Changed bool
}

func guiSavedConnection(settings, launch config) guiSavedConfig {
	trust := "系统证书验证"
	if settings.Agent.TLSMode == "pin" || settings.Agent.TLSFingerprint != "" {
		trust = "固定证书指纹（已保存）"
	}
	return guiSavedConfig{
		Text: fmt.Sprintf("Agent ID：%s\nCore 地址：%s\n证书信任：%s\n凭据：已保存", settings.Agent.ID, settings.Agent.ServerURL, trust),
		Changed: settings.Agent.ID != launch.Agent.ID || settings.Agent.ServerURL != launch.Agent.ServerURL ||
			settings.Agent.TLSMode != launch.Agent.TLSMode || settings.Agent.TLSFingerprint != launch.Agent.TLSFingerprint ||
			settings.Agent.ServerToken != launch.Agent.ServerToken,
	}
}

func (controller *guiController) renderSnapshot(value map[string]any) {
	if runtime.GOOS == "windows" {
		controller.service.Importance = widget.WarningImportance
		controller.service.SetText("Windows 服务：状态不可读取")
		if service, ok := value["service"].(map[string]any); ok {
			state, _ := service["state"].(string)
			controller.service.SetText("Windows 服务：" + guiState(state))
			controller.service.Importance = guiStateImportance(state)
			if installed, known := service["installed"].(bool); known && !installed {
				controller.service.SetText("Windows 服务：未安装")
				controller.service.Importance = widget.MediumImportance
			}
		}
		controller.service.Refresh()
	}
	if saved, ok := value["saved_config"].(guiSavedConfig); ok {
		controller.savedInfo.SetText(saved.Text + "\n配置文件：" + controller.configPath)
		controller.savedStatus.SetText("磁盘配置；运行进程是否已加载此版本尚未确认")
		if saved.Changed {
			controller.savedStatus.SetText("磁盘连接配置已变化；当前 GUI 仍使用启动时的连接，原宿主是否已重新加载尚未确认")
		}
	} else if _, failed := value["saved_config_error"]; failed {
		controller.savedInfo.SetText("已保存配置不可读取；请核对配置文件。")
		controller.savedStatus.SetText("未确认磁盘配置；没有更改运行进程")
	}
	if state, ok := value["managed_state"].(localManagementState); ok {
		controller.runningInfo.SetText("当前运行连接\n" + guiSavedConnection(state.Running.guiConfig(), state.Running.guiConfig()).Text)
		controller.savedStatus.SetText("已保存；当前服务尚未加载这些连接设置")
		if state.Loaded {
			controller.savedStatus.SetText("当前服务运行连接与已保存连接一致")
		}
	}
	if ver := serviceBuildVersion(value); ver != "" {
		controller.updateVersionSkewBanner(ver)
	} else if _, hasManaged := value["managed_state"]; hasManaged {
		controller.updateVersionSkewBanner("")
	}
	local, localImportance := "本地 Agent：状态不可读取", widget.WarningImportance
	connection, importance := "Core 连接：未确认", widget.WarningImportance
	if snapshot, ok := value["runtime"].(agentcontrol.Snapshot); ok {
		switch snapshot.State {
		case agentcontrol.StateRunning:
			local, localImportance = "本地 Agent：运行中", widget.SuccessImportance
		case agentcontrol.StateStopped:
			local, localImportance = "本地 Agent：已停止", widget.MediumImportance
		case agentcontrol.StateStarting:
			local = "本地 Agent：启动中"
		case agentcontrol.StateStopping:
			local = "本地 Agent：停止中"
		case agentcontrol.StateFailed:
			local, localImportance = "本地 Agent：运行失败", widget.DangerImportance
			if snapshot.Code != "" {
				local += "（" + snapshot.Code + "）"
			}
		}
		if snapshot.State != agentcontrol.StateRunning && snapshot.State != agentcontrol.StateStarting {
			connection, importance = "Core 连接：本地运行时未运行", widget.MediumImportance
		} else if link := snapshot.CoreConnection; link != nil {
			switch link.State {
			case "connected":
				connection, importance = "Core 连接：已连接", widget.SuccessImportance
			case "connecting":
				connection = "Core 连接：连接中"
			case "retrying":
				connection = "Core 连接：已断开，正在自动重连"
				if !link.RetryAt.IsZero() {
					connection += "；下次尝试 " + link.RetryAt.Local().Format("15:04:05")
				}
			case "disconnected", "stopped":
				connection, importance = "Core 连接：已断开", widget.DangerImportance
			}
		}
	}
	controller.summary.Importance = localImportance
	controller.summary.SetText(local)
	controller.connection.Importance = importance
	controller.connection.SetText(connection)
	controller.summary.Refresh()
	controller.connection.Refresh()
	rows := []fyne.CanvasObject{}
	if topology, ok := value["topology"].(agentlink.TopologySnapshot); ok {
		if topology.Host != nil {
			rows = append(rows, guiLabel(fmt.Sprintf("%s · %s %s · %s", topology.Host.Hostname, topology.Host.Platform,
				topology.Host.Architecture, topology.Host.BuildVersion), false))
		}
		rows = append(rows, guiLabel(fmt.Sprintf("读卡器：%d", len(topology.Readers)), true))
		for _, reader := range topology.Readers {
			state, level := "身份读取中", widget.WarningImportance
			switch {
			case !reader.CardPresent:
				state, level = "未插卡", widget.MediumImportance
			case reader.IdentityState == agentlink.CardIdentified && topology.ReaderCondition == agentlink.ReaderReady:
				state, level = "卡片已识别", widget.SuccessImportance
			case reader.IdentityState == agentlink.CardIdentityUnavailable:
				state, level = "卡片身份不可读取", widget.DangerImportance
			}
			rows = append(rows, container.NewVBox(guiLabel(reader.ReaderName, true), guiStatus(state, level),
				guiLabel("ICCID："+guiPresent(reader.CardID), false), widget.NewSeparator()))
		}
		if len(topology.Readers) == 0 {
			text, level := "未发现读卡器", widget.MediumImportance
			if topology.ReaderCondition != agentlink.ReaderReady {
				text, level = "读卡器状态："+guiState(string(topology.ReaderCondition)), widget.WarningImportance
			} else if topology.ReaderDiagnostic == agentlink.ReaderDiagnosticPCSCDriverMissing {
				text, level = "未发现读卡器（检测到 USB CCID 设备但 pcscd 未识别，可能缺少 CCID 驱动）", widget.WarningImportance
			}
			rows = append(rows, guiStatus(text, level))
		}
		modemHeading := fmt.Sprintf("Modem：%d", len(topology.Modems))
		if topology.ModemCondition == agentlink.ModemDisabled {
			modemHeading = "Modem：已停用"
		}
		rows = append(rows, guiLabel(modemHeading, true))
		if len(topology.Modems) == 0 && topology.ModemCondition != agentlink.ModemDisabled {
			rows = append(rows, guiStatus("Modem 状态："+guiState(string(topology.ModemCondition)), guiStateImportance(string(topology.ModemCondition))))
		}
		for _, modem := range topology.Modems {
			name := strings.TrimSpace(modem.Manufacturer + " " + modem.Model)
			if name == "" {
				name = "Modem"
			}
			rows = append(rows, container.NewVBox(guiLabel(name, true),
				guiLabel("设备："+modem.EquipmentID+"\nICCID："+guiPresent(modem.SIM.ICCID)+"\n号码："+guiPresent(strings.Join(modem.SIM.MSISDNs, " / ")), false),
				guiStatus("数据："+guiState(modem.Network.Data), guiStateImportance(modem.Network.Data)),
				guiStatus("隔离："+guiState(modem.Network.DataGuard), guiStateImportance(modem.Network.DataGuard)),
				guiStatus("AT："+guiState(modem.AT.State), guiStateImportance(modem.AT.State)), widget.NewSeparator()))
		}
		if len(topology.RawUSBSessions)+len(topology.RawUSBRecoveries) > 0 {
			rows = append(rows, guiLabel("USB 穿透", true))
			for _, session := range topology.RawUSBSessions {
				rows = append(rows, guiLabel("设备："+session.EquipmentID+" · ICCID："+session.CardID, false),
					guiStatus(string(session.Role)+" · "+guiState(session.State), guiStateImportance(session.State)))
			}
			for _, recovery := range topology.RawUSBRecoveries {
				rows = append(rows, guiLabel("设备："+recovery.EquipmentID+" · ICCID："+recovery.CardID, false),
					guiStatus("保留占用："+guiState(recovery.State), widget.WarningImportance))
			}
		}
	} else {
		rows = append(rows, guiStatus("设备状态不可读取；没有当前设备健康证据", widget.WarningImportance))
	}
	controller.devices.Objects = rows
	controller.devices.Refresh()
	controller.renderRawModes(value)
	controller.lastSnapshotValue = value
	if controller.desktopHooks != nil {
		controller.desktopHooks.onSnapshot(value)
	}
	controller.refreshDiagnosticsNow()
}

func (controller *guiController) refreshDiagnosticsNow() {
	if controller == nil || controller.details == nil {
		return
	}
	value := controller.lastSnapshotValue
	if value == nil {
		return
	}
	next := controller.buildDiagnosticText(value)
	if next == controller.diagnosticText {
		return
	}
	controller.diagnosticText = next
	controller.details.SetText(next)
}

func (controller *guiController) buildDiagnosticText(value map[string]any) string {
	result := guiDiagnosticMap(value)
	if controller.desktopHooks != nil {
		controller.desktopHooks.onDiagnosticExtras(result)
	}
	payload, _ := json.MarshalIndent(result, "", "  ")
	return string(payload)
}

func (controller *guiController) renderRawModes(value map[string]any) {
	rows := []fyne.CanvasObject{widget.NewSeparator(), guiLabel("已保存 Modem 模式", true)}
	if modes, ok := value["raw_modes"].(rawcapture.Snapshot); ok {
		seen := map[rawcapture.Pair]bool{}
		for _, selection := range modes.ModeSelections {
			seen[selection.Pair] = true
			rows = append(rows, guiLabel("设备："+selection.Pair.EquipmentID+" · ICCID："+selection.Pair.CardID, false),
				guiStatus("已保存："+guiState(selection.Mode), widget.MediumImportance))
		}
		for _, pair := range modes.Desired {
			if !seen[pair] {
				rows = append(rows, guiLabel("设备："+pair.EquipmentID+" · ICCID："+pair.CardID, false),
					guiStatus("已保存：USB 穿透", widget.MediumImportance))
			}
		}
		if len(modes.ModeSelections)+len(modes.Desired) == 0 {
			rows = append(rows, guiLabel("没有已保存的模式选择", false))
		}
		rows = append(rows, guiLabel("保留占用", true))
		if len(modes.Captures) == 0 {
			rows = append(rows, guiLabel("无", false))
		}
		for _, capture := range modes.Captures {
			rows = append(rows, guiLabel("设备："+capture.Pair.EquipmentID+" · ICCID："+capture.Pair.CardID, false),
				guiStatus(guiState(string(capture.Stage)), widget.WarningImportance))
		}
	} else if _, failed := value["raw_modes_error"]; failed {
		rows = append(rows, guiStatus("已保存模式不可读取；未更改原选择", widget.WarningImportance))
	} else {
		controller.rawModes.Objects = nil
		controller.rawModes.Hide()
		return
	}
	controller.rawModes.Objects = rows
	controller.rawModes.Show()
	controller.rawModes.Refresh()
}

func guiPresent(value string) string {
	if value == "" {
		return "未上报"
	}
	return value
}

func guiState(value string) string {
	switch value {
	case "raw":
		return "USB 穿透"
	case "adapted":
		return "本机适配"
	case "capture_pending":
		return "等待接管"
	case "capture_reserved":
		return "已保留设备占用"
	case "release_pending_guarded":
		return "等待清理；隔离保留"
	case "ready":
		return "就绪"
	case "running":
		return "运行中"
	case "stopped":
		return "已停止"
	case "connected":
		return "已连接"
	case "protected":
		return "受保护"
	case "disabled", "off":
		return "已关闭"
	case "disconnected":
		return "未连接"
	case "connecting", "starting":
		return "连接中"
	case "recovering":
		return "恢复中"
	case "failed":
		return "失败"
	case "unavailable":
		return "不可用"
	case "unmanaged":
		return "未受隔离保护"
	case "", "unknown":
		return "未确认"
	default:
		return value
	}
}

func guiStateImportance(value string) widget.Importance {
	switch value {
	case "ready", "connected", "protected", "running":
		return widget.SuccessImportance
	case "off", "disabled", "disconnected", "stopped":
		return widget.MediumImportance
	case "failed", "unavailable":
		return widget.DangerImportance
	default:
		return widget.WarningImportance
	}
}

// Export an allowlist, not raw topology or transport errors. Local device rows
// remain useful while copied diagnostics omit identities, addresses and secrets.
func guiDiagnostic(value map[string]any) string {
	payload, _ := json.MarshalIndent(guiDiagnosticMap(value), "", "  ")
	return string(payload)
}

func guiDiagnosticMap(value map[string]any) map[string]any {
	result := map[string]any{"platform": runtime.GOOS}
	if modes, ok := value["raw_modes"].(rawcapture.Snapshot); ok {
		result["saved_mode_count"], result["desired_raw_count"], result["retained_capture_count"] = len(modes.ModeSelections), len(modes.Desired), len(modes.Captures)
		stages := map[rawcapture.Stage]int{}
		for _, capture := range modes.Captures {
			stages[capture.Stage]++
		}
		result["capture_stages"] = stages
	}
	if snapshot, ok := value["runtime"].(agentcontrol.Snapshot); ok {
		result["runtime_state"], result["changed_at"] = snapshot.State, snapshot.ChangedAt
		result["runtime_code"] = snapshot.Code
		result["core_connection"] = snapshot.CoreConnection
	} else {
		result["runtime_state"] = "unavailable"
	}
	if topology, ok := value["topology"].(agentlink.TopologySnapshot); ok {
		result["reader_condition"], result["reader_count"] = topology.ReaderCondition, len(topology.Readers)
		if topology.ReaderDiagnostic != "" {
			result["reader_diagnostic"] = topology.ReaderDiagnostic
		}
		result["modem_condition"], result["modem_count"] = topology.ModemCondition, len(topology.Modems)
		result["raw_session_count"], result["raw_recovery_count"] = len(topology.RawUSBSessions), len(topology.RawUSBRecoveries)
		if topology.Host != nil {
			result["build_version"], result["architecture"] = topology.Host.BuildVersion, topology.Host.Architecture
		}
		modems := make([]map[string]string, 0, len(topology.Modems))
		for _, modem := range topology.Modems {
			modems = append(modems, map[string]string{"condition": modem.Condition, "at": modem.AT.State, "data": modem.Network.Data, "guard": modem.Network.DataGuard})
		}
		result["modems"] = modems
	} else {
		result["topology_state"] = "unavailable"
	}
	for _, key := range []string{"runtime_error", "service_error", "topology_error", "raw_modes_error"} {
		if _, ok := value[key]; ok {
			result[key] = "read_failed"
		}
	}
	return result
}
