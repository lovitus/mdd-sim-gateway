//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

func (ws *windowsDesktopWorkspace) initDevicesWidgets() {
	ws.localReadersBox = container.NewVBox(guiLabel("正在读取本机读卡器状态", false))
	ws.dataGuardLabel = guiStatus("4G 隔离状态待核验", widget.WarningImportance)
	ws.dataGuardBox = container.NewVBox(guiLabel("等待连接或状态读回", false))
	ws.usbipBox = container.NewVBox(guiLabel("暂无 USB/IP 设备", false))
	ws.deviceStatusLbl = guiLabel("", false)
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
		ws.buildProxyPoolSection(),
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
		Authenticated bool                      `json:"authenticated"`
		LocalStatus   *localStatusResponse      `json:"local_status,omitempty"`
		LocalErr      string                    `json:"local_err,omitempty"`
		Devices       []renderedDeviceDigest    `json:"devices,omitempty"`
		LocalVoWiFi   []localVoWiFiSessionState `json:"local_vowifi,omitempty"`
	}{
		Authenticated: st.Authenticated,
		LocalStatus:   ls,
		LocalErr:      lsErr,
		Devices:       devDigests,
		LocalVoWiFi:   ws.localVoWiFiStates(),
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

	// 1. Local Readers + Per-Reader Mode Switcher + Local VoWiFi + SIM PIN controls.
	localVoWiFiByReader := make(map[string]localVoWiFiSessionState)
	for _, lv := range ws.localVoWiFiStates() {
		localVoWiFiByReader[lv.ReaderName] = lv
	}
	hwControlAllowed := ls != nil && ls.PipeCapabilities.HardwareControl
	readerObjs := []fyne.CanvasObject{}
	if ls != nil {
		if len(ls.Readers) == 0 {
			readerObjs = append(readerObjs, guiLabel("本机 PC/SC 暂未检测到读卡器", false))
		}
		for _, r := range ls.Readers {
			reader := r
			modeText := "共享给 Core (Shared)"
			if reader.SharingMode == readerModeLocal {
				modeText = "本机独占 (Local)"
			} else if reader.SharingMode == "quarantined" {
				modeText = "模式文件损坏已隔离 (Quarantined)"
			}
			cardSummary := fmt.Sprintf("模式: %s · 未插卡", modeText)
			if reader.CardPresent {
				cardSummary = fmt.Sprintf("模式: %s · 已插卡 · ICCID: %s · 状态: %s",
					modeText, middleRedactedICCID(guiPresent(reader.CardID)), reader.SharingState)
			}
			row := container.NewVBox(
				guiLabel(reader.ReaderName, true),
				guiLabel(cardSummary, false),
			)
			actions := []fyne.CanvasObject{}
			if hwControlAllowed && reader.SharingMode != "quarantined" {
				if reader.SharingMode == readerModeLocal {
					if ls.AgentState != "standalone_local" {
						toSharedBtn := widget.NewButton("切回共享给 Core", func() {
							ws.requestSwitchReaderMode(reader, readerModeShared)
						})
						actions = append(actions, toSharedBtn)
					}
					lv, running := localVoWiFiByReader[reader.ReaderName]
					if running && lv.State != "stopped" {
						lvSummary := fmt.Sprintf("本机 VoWiFi: %s (%s) · 出口: %s · IMEI: %s",
							lv.State, firstNonEmpty(lv.Detail, lv.Code), guiPresent(lv.ProxyLabel), guiPresent(lv.IMEI))
						imp := widget.MediumImportance
						if lv.State == "registered" {
							imp = widget.SuccessImportance
						} else if lv.State == "permanent_failed" || lv.State == "pin_required" {
							imp = widget.DangerImportance
						} else {
							imp = widget.WarningImportance
						}
						row.Add(guiStatus(lvSummary, imp))
						if lv.State == "pin_required" {
							localPINBtn := widget.NewButton("本机 SIM PIN 解锁", func() {
								ws.showLocalSIMPINModal(reader)
							})
							localPINBtn.Importance = widget.WarningImportance
							actions = append(actions, localPINBtn)
						}
						reconnBtn := widget.NewButton("重连本机 VoWiFi", func() {
							ws.startLocalVoWiFiForReader(reader)
						})
						stopBtn := widget.NewButton("停止本机 VoWiFi", func() {
							ws.stopLocalVoWiFiForReader(reader.ReaderName)
						})
						actions = append(actions, reconnBtn, stopBtn)
					} else if reader.CardPresent {
						startLVBtn := widget.NewButtonWithIcon("启动本机 VoWiFi", theme.MediaPlayIcon(), func() {
							ws.startLocalVoWiFiForReader(reader)
						})
						startLVBtn.Importance = widget.HighImportance
						actions = append(actions, startLVBtn)
					}
					esimJumpBtn := widget.NewButton("管理本机 eSIM", func() {
						ws.openESIMTabForReader(reader.ReaderName)
					})
					actions = append(actions, esimJumpBtn)
					// H2/M2: Retain visible retryable terminal lease confirmation whenever
					// a call ended locally but service confirm_ended failed transiently.
					if running && lv.PendingLeaseConfirmCallID != "" && lv.PendingLeaseConfirmInstID != 0 {
						expectInst := lv.PendingLeaseConfirmInstID
						expectCall := lv.PendingLeaseConfirmCallID
						row.Add(guiStatus(fmt.Sprintf("通话已结束但核销本机通话锁待重试 (%s): %s",
							expectCall, guiPresent(lv.PendingLeaseConfirmErr)), widget.DangerImportance))
						retryConfirmBtn := widget.NewButton("重试确认释放通话锁", func() {
							rName := reader.ReaderName
							ws.launchBG(func(baseCtx context.Context) {
								ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
								defer cancel()
								if err := ws.localVoWiFi.RetryConfirmCallLease(ctx, rName, expectInst, expectCall); err != nil {
									ws.setCallStatus("重试核销本机通话锁失败：" + err.Error())
								} else {
									ws.setCallStatus("已确认释放本机通话锁")
								}
								ws.refreshLocalStatusNow(ctx)
								ws.scheduleRender()
							})
						})
						retryConfirmBtn.Importance = widget.WarningImportance
						actions = append(actions, retryConfirmBtn)
					}
					// H2: Explicit post-restart reconciliation button when a durable
					// uncertain call lease exists and no live call is attached.
					if reader.CallLeaseState == "uncertain" && (!running || lv.ActiveCall == nil) {
						row.Add(guiStatus(fmt.Sprintf("存在未确认通话锁 (%s) — 需核对通话已结束后手动核销", guiPresent(reader.CallLeaseOperationID)), widget.DangerImportance))
						reconcileBtn := widget.NewButton("清除未确认通话锁", func() {
							ws.showReconcileUncertainLeaseModal(reader)
						})
						reconcileBtn.Importance = widget.DangerImportance
						actions = append(actions, reconcileBtn)
					}
				} else {
					toLocalBtn := widget.NewButtonWithIcon("切换为本机独占 (Local)", theme.ComputerIcon(), func() {
						ws.requestSwitchReaderMode(reader, readerModeLocal)
					})
					toLocalBtn.Importance = widget.HighImportance
					actions = append(actions, toLocalBtn)
				}
			}
			if reader.CardPresent && reader.CardID != "" && st.Authenticated && reader.SharingMode != readerModeLocal {
				readerName := reader.ReaderName
				cardID := reader.CardID
				pinBtn := widget.NewButton("Core SIM PIN 解锁", func() {
					ws.showSIMPINModal(cardID, readerName, "")
				})
				actions = append(actions, pinBtn)
			}
			if len(actions) > 0 {
				row.Add(container.NewHBox(actions...))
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
				container.NewBorder(nil, nil, guiInlineLabel("APN 配置:", false), apnBtn, apnEntry),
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

// --- Interactive UI Handlers (Auth, SIM PIN, Local Devices) ---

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

func (ws *windowsDesktopWorkspace) requestSwitchReaderMode(reader localReaderStatus, targetMode string) {
	if targetMode == readerModeShared && ws.localVoWiFi != nil && ws.localVoWiFi.HasActiveOrUncertainCall(reader.ReaderName) {
		ws.deviceStatusLbl.SetText("当前读卡器存在本机活跃或未确认挂断的通话，请先挂断后再切回共享模式")
		return
	}
	msg := fmt.Sprintf("正在将 %s 切换为 %s 模式…", reader.ReaderName, targetMode)
	ws.runDeviceAction(func(ctx context.Context) error {
		ops := ws.getLocalOps()
		if ops == nil {
			return errors.New("本机管理通道不可用")
		}
		if targetMode == readerModeShared && ws.localVoWiFi != nil {
			if stopErr := ws.localVoWiFi.StopReaderChecked(reader.ReaderName); stopErr != nil {
				return stopErr
			}
		}
		req := readerModeSwitchRequest{
			ReaderName: reader.ReaderName,
			Mode:       targetMode,
		}
		// Shared -> Local detachment is strictly authorized server-side by Core
		// via the negotiated reader-detach-v1 transaction initiated by mdd-agent.
		if _, err := ops.SetReaderMode(ctx, req); err != nil {
			return err
		}
		if targetMode == readerModeLocal {
			ws.mu.Lock()
			ws.selectedESIMReader = reader.ReaderName
			ws.mu.Unlock()
			ws.refreshESIMInventoryAsync(reader.ReaderName, false)
		}
		return nil
	}, msg)
}

func (ws *windowsDesktopWorkspace) startLocalVoWiFiForReader(reader localReaderStatus) {
	if ws.localVoWiFi == nil {
		return
	}
	ws.localVoWiFi.StartReader(reader)
}

func (ws *windowsDesktopWorkspace) stopLocalVoWiFiForReader(readerName string) {
	if ws.localVoWiFi == nil {
		return
	}
	ws.launchBG(func(context.Context) {
		ws.localVoWiFi.StopReader(readerName)
	})
}

func (ws *windowsDesktopWorkspace) openESIMTabForReader(readerName string) {
	ws.mu.Lock()
	ws.selectedESIMReader = readerName
	ws.mu.Unlock()
	if ws.tabsRef != nil && ws.esimTab != nil {
		ws.tabsRef.Select(ws.esimTab)
	}
	ws.refreshESIMInventoryAsync(readerName, false)
}

func (ws *windowsDesktopWorkspace) showReconcileUncertainLeaseModal(reader localReaderStatus) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	msg := fmt.Sprintf("读卡器 %s 存在状态为 uncertain 的本机通话锁（操作 ID：%s）。\n\n仅在您已确认该通话在运营商侧已挂断结束时，才可清除该锁。确认清除吗？",
		reader.ReaderName, guiPresent(reader.CallLeaseOperationID))
	dialog.ShowConfirm("清除未确认通话锁", msg, func(confirmed bool) {
		if !confirmed {
			return
		}
		ws.runDeviceAction(func(ctx context.Context) error {
			ops := ws.getLocalOps()
			if ops == nil {
				return errors.New("本机硬件通道不可用")
			}
			_, _, err := ops.UpdateCallLease(ctx, localCallLeaseRequest{
				Action:      "reconcile_clear",
				ReaderName:  reader.ReaderName,
				OperationID: reader.CallLeaseOperationID,
			})
			return err
		}, "正在清除未确认通话锁…")
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) showLocalSIMPINModal(reader localReaderStatus) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	pinEntry := widget.NewPasswordEntry()
	pinEntry.SetPlaceHolder("输入 4-8 位 SIM PIN（绝不持久化，不自动执行 PUK）")
	dialog.ShowForm("本机 SIM PIN 解锁", "验证 PIN", "取消", []*widget.FormItem{
		widget.NewFormItem("读卡器", guiLabel(reader.ReaderName, false)),
		widget.NewFormItem("SIM PIN", pinEntry),
	}, func(confirmed bool) {
		if !confirmed {
			pinEntry.SetText("")
			return
		}
		pin := strings.TrimSpace(pinEntry.Text)
		pinEntry.SetText("")
		ws.runDeviceAction(func(ctx context.Context) error {
			return ws.submitLocalSIMPINVerify(ctx, reader, pin)
		}, "正在验证本机 SIM PIN…")
	}, ws.ctrl.window)
}

func (ws *windowsDesktopWorkspace) submitLocalSIMPINVerify(ctx context.Context, reader localReaderStatus, pin string) error {
	ops := ws.getLocalOps()
	if ops == nil {
		return errors.New("本机硬件通道不可用")
	}
	_, err := ops.VerifySIMPIN(ctx, localSIMPINVerifyRequest{
		OperationID:         newDesktopOpID("local-pin-verify"),
		ReaderName:          reader.ReaderName,
		SessionGeneration:   reader.SessionGeneration,
		OwnershipGeneration: reader.OwnershipGeneration,
		CardID:              reader.CardID,
		Action:              "verify",
		PIN:                 pin,
	})
	if err == nil {
		ws.startLocalVoWiFiForReader(reader)
	}
	return err
}
