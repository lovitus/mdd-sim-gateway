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
	ws.remoteFleetBox = container.NewVBox(guiLabel("登录远程 Core 后显示全网托管主机、共享读卡器与 Modem", false))
	ws.dataGuardLabel = guiStatus("4G 隔离状态待核验", widget.WarningImportance)
	ws.dataGuardBox = container.NewVBox(guiLabel("等待连接或状态读回", false))
	ws.usbipBox = container.NewVBox(guiLabel("暂无 USB/IP 设备", false))
	ws.deviceStatusLbl = guiLabel("", false)
}

func (ws *windowsDesktopWorkspace) buildDevicesTab() fyne.CanvasObject {
	rescanBtn := widget.NewButtonWithIcon("重新扫描读卡器", theme.ViewRefreshIcon(), ws.rescanLocalReaders)
	overridesBtn := widget.NewButtonWithIcon("本机 VoWiFi 运营商预设与参数", theme.SettingsIcon(), func() {
		ws.showLocalVoWiFiOverridesModal("")
	})
	verifyGuardBtn := widget.NewButtonWithIcon("核验 4G WFP 隔离", theme.ConfirmIcon(), ws.reconcileDataGuard)
	verifyGuardBtn.Importance = widget.HighImportance

	return container.NewScroll(container.NewVBox(
		guiLabel("本机读卡器与 SIM PIN", true),
		container.NewHBox(rescanBtn, overridesBtn),
		ws.localReadersBox,
		widget.NewSeparator(),
		ws.buildProxyPoolSection(),
		widget.NewSeparator(),
		guiLabel("远程 Core 托管主机与读卡器 / Modem 总览", true),
		ws.remoteFleetBox,
		widget.NewSeparator(),
		guiLabel("Modem 与 4G 网卡隔离 (Fail-Closed WFP)", true),
		ws.dataGuardLabel,
		container.NewHBox(verifyGuardBtn),
		ws.dataGuardBox,
		widget.NewSeparator(),
		guiLabel("USB/IP 整机穿透控制", true),
		ws.usbipBox,
		ws.deviceStatusLbl,
		widget.NewSeparator(),
		guiLabel("本机拓扑与运行状态", true),
		ws.ctrl.devices,
	))
}

func (ws *windowsDesktopWorkspace) renderDevicesViews(st desktopCommsState, ls *localStatusResponse, lsErr string) {
	type renderedDeviceDigest struct {
		ID           string
		Kind         string
		Mode         string
		ObservedOnly bool
		AgentID      string
		LineID       string
		ReaderCard   string
		ReaderPIN    string
		Modem        *agentlink.ModemFact
		RawMode      string
		RawEq        string
		RawCard      string
		RawImp       string
	}
	type renderedAgentDigest struct {
		AgentID           string
		ProcessGeneration string
		Online            bool
		Hostname          string
		Platform          string
		Architecture      string
		BuildVersion      string
		ReaderCount       int
		ModemCount        int
	}
	agentDigests := make([]renderedAgentDigest, 0, len(st.Agents))
	for _, ag := range st.Agents {
		item := renderedAgentDigest{
			AgentID:           ag.AgentID,
			ProcessGeneration: ag.ProcessGeneration,
			Online:            ag.ProcessGeneration != "" && !ag.LastSeen.IsZero(),
		}
		if ag.Topology != nil {
			item.ReaderCount = len(ag.Topology.Readers)
			item.ModemCount = len(ag.Topology.Modems)
			if ag.Topology.Host != nil {
				item.Hostname = ag.Topology.Host.Hostname
				item.Platform = ag.Topology.Host.Platform
				item.Architecture = ag.Topology.Host.Architecture
				item.BuildVersion = ag.Topology.Host.BuildVersion
			}
		}
		agentDigests = append(agentDigests, item)
	}
	devDigests := make([]renderedDeviceDigest, 0, len(st.Devices))
	for _, dev := range st.Devices {
		item := renderedDeviceDigest{
			ID:           dev.ID,
			Kind:         dev.Kind,
			Mode:         dev.Mode,
			ObservedOnly: dev.ObservedOnly,
			AgentID:      dev.AgentID,
			LineID:       exactCoreDeviceLineID(dev),
			Modem:        dev.Modem,
		}
		if dev.Reader != nil {
			item.ReaderCard = dev.Reader.CardID
			item.ReaderPIN = string(dev.Reader.IdentityState)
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
		Agents        []renderedAgentDigest     `json:"agents,omitempty"`
		Devices       []renderedDeviceDigest    `json:"devices,omitempty"`
		LocalVoWiFi   []localVoWiFiSessionState `json:"local_vowifi,omitempty"`
	}{
		Authenticated: st.Authenticated,
		LocalStatus:   ls,
		LocalErr:      lsErr,
		Agents:        agentDigests,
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
						if lv.State == "retrying" {
							retryNowBtn := widget.NewButton("立即重试", func() {
								if ws.localVoWiFi != nil {
									ws.localVoWiFi.RetryNow(reader.ReaderName)
								}
							})
							retryNowBtn.Importance = widget.HighImportance
							actions = append(actions, retryNowBtn)
						}
						reconnBtn := widget.NewButton("重启本机 VoWiFi", func() {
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

	ws.localReadersBox.Objects = readerObjs
	ws.localReadersBox.Refresh()

	// 1b. Remote Core Fleet: Agents, Remote Readers, Remote Modems & Proven-Offline devices.
	if ws.remoteFleetBox != nil {
		fleetObjs := []fyne.CanvasObject{}
		if !st.Authenticated {
			loginBtn := widget.NewButtonWithIcon("登录远程 Core 查看全网主机与设备", theme.LoginIcon(), ws.showLoginModal)
			fleetObjs = append(fleetObjs, guiLabel("未登录远程 Core 操作员会话（登录后可管理全部在线 Agent、共享读卡器与远端 Modem）", false), container.NewHBox(loginBtn))
		} else {
			if len(st.Agents) > 0 {
				fleetObjs = append(fleetObjs, guiLabel(fmt.Sprintf("远程 Agent 主机 (%d 台)", len(st.Agents)), true))
				for _, a := range st.Agents {
					ag := a
					connected := ag.ProcessGeneration != "" && !ag.LastSeen.IsZero()
					stateStr := "离线"
					imp := widget.WarningImportance
					if connected {
						stateStr = "在线"
						imp = widget.SuccessImportance
					}
					host := ag.AgentID
					plat := ""
					ver := ""
					readerCnt := 0
					modemCnt := 0
					if ag.Topology != nil {
						if ag.Topology.Host != nil {
							if ag.Topology.Host.Hostname != "" {
								host = fmt.Sprintf("%s (%s)", ag.AgentID, ag.Topology.Host.Hostname)
							}
							plat = strings.Trim(ag.Topology.Host.Platform+"/"+ag.Topology.Host.Architecture, "/")
							ver = ag.Topology.Host.BuildVersion
							if len(ver) == 40 && isHexString(ver) {
								ver = ver[:12]
							}
						}
						readerCnt = len(ag.Topology.Readers)
						modemCnt = len(ag.Topology.Modems)
					}
					summary := fmt.Sprintf("[%s] %s · 平台:%s · 版本:%s · 读卡器:%d · Modem:%d",
						stateStr, host, guiPresent(plat), guiPresent(ver), readerCnt, modemCnt)
					card := container.NewVBox(guiStatus(summary, imp))
					if connected && ag.ProcessGeneration != "" {
						agID := ag.AgentID
						procGen := ag.ProcessGeneration
						restartBtn := widget.NewButton("受控维护重启 Agent", func() {
							if ws.ctrl == nil || ws.ctrl.window == nil {
								return
							}
							dialog.ShowConfirm("确认受控维护重启 Agent",
								fmt.Sprintf("确认重启远程 Agent %s？重启会短暂中断该主机上的所有读卡器与 Modem 共享连接（存在活跃通话时 Core 会拒绝重启）。", agID),
								func(ok bool) {
									if !ok {
										return
									}
									ws.runDeviceAction(func(ctx context.Context) error {
										return ws.comms.RestartCoreAgent(ctx, agID, procGen)
									}, "正在通过 Core 受控重启 Agent "+agID+"…")
								}, ws.ctrl.window)
						})
						restartBtn.Importance = widget.WarningImportance
						card.Add(container.NewHBox(restartBtn))
					}
					card.Add(widget.NewSeparator())
					fleetObjs = append(fleetObjs, card)
				}
			}

			var remoteReaders, remoteModems, offlineDevs []coreDeviceProjection
			for _, dev := range st.Devices {
				if dev.ObservedOnly {
					offlineDevs = append(offlineDevs, dev)
					continue
				}
				if dev.Kind == "reader" && dev.Reader != nil {
					remoteReaders = append(remoteReaders, dev)
				} else if dev.Kind == "modem" && dev.Modem != nil {
					remoteModems = append(remoteModems, dev)
				}
			}

			if len(remoteReaders) > 0 {
				fleetObjs = append(fleetObjs, guiLabel(fmt.Sprintf("远程共享读卡器 (%d 个)", len(remoteReaders)), true))
				for _, dev := range remoteReaders {
					d := dev
					r := d.Reader
					cardID := strings.TrimSpace(r.CardID)
					hasEUICC := r.EUICC != nil || len(r.SecureElements) > 0
					idState := string(r.IdentityState)
					info := fmt.Sprintf("Agent: %s · 读卡器: %s · 卡状态: %t · ICCID: %s · 身份状态: %s",
						d.AgentID, r.ReaderName, r.CardPresent, middleRedactedICCID(guiPresent(cardID)), guiPresent(idState))
					actions := []fyne.CanvasObject{}
					if r.CardPresent && cardID != "" {
						actions = append(actions, widget.NewButton("重新读回卡片", func() {
							ws.runDeviceAction(func(ctx context.Context) error {
								return ws.comms.ReadbackCoreReader(ctx, d)
							}, "正在重新读回远程读卡器 "+r.ReaderName+"…")
						}))
						pinBtn := widget.NewButton("Core SIM PIN 解锁", func() {
							ws.showSIMPINModal(cardID, r.ReaderName, "")
						})
						if strings.Contains(strings.ToLower(idState), "pin") {
							pinBtn.Importance = widget.WarningImportance
						}
						actions = append(actions, pinBtn)
					}
					if hasEUICC {
						rName := r.ReaderName
						esimBtn := widget.NewButton("远程 eSIM 管理", func() {
							ws.openRemoteESIMTabForReader(rName)
						})
						esimBtn.Importance = widget.HighImportance
						actions = append(actions, esimBtn)
					}
					box := container.NewVBox(guiLabel(info, false))
					if len(actions) > 0 {
						box.Add(container.NewHBox(actions...))
					}
					box.Add(widget.NewSeparator())
					fleetObjs = append(fleetObjs, box)
				}
			}

			if len(remoteModems) > 0 {
				fleetObjs = append(fleetObjs, guiLabel(fmt.Sprintf("远程 Modem 设备 (%d 个)", len(remoteModems)), true))
				for _, dev := range remoteModems {
					d := dev
					lineID := exactCoreDeviceLineID(d)
					actions := []fyne.CanvasObject{
						widget.NewButton("刷新短信", func() {
							ws.runDeviceAction(func(ctx context.Context) error {
								return ws.comms.RefreshDeviceSMS(ctx, d.ID)
							}, "正在刷新 Modem 短信…")
						}),
					}
					if d.Modem.SIM.PINState == "pin_required" || d.Modem.SIM.PINState == "retry_counter" {
						eqID := d.Modem.EquipmentID
						cardID := d.Modem.SIM.ICCID
						pinBtn := widget.NewButton("解锁 SIM PIN", func() {
							ws.showSIMPINModal(cardID, "", eqID)
						})
						pinBtn.Importance = widget.WarningImportance
						actions = append(actions, pinBtn)
					}
					if lineID != "" {
						lID := lineID
						actions = append(actions,
							widget.NewButton("查看流量预算", func() {
								ws.showCoreDonorBudgetModal(lID)
							}),
							widget.NewButton("软重启 Modem", func() {
								if ws.ctrl == nil || ws.ctrl.window == nil {
									return
								}
								dialog.ShowConfirm("确认软重启远程 Modem",
									fmt.Sprintf("确认对线路 %s 的 Modem (%s) 执行软重启？会短暂中断该 Modem 的蜂窝注册与短信/语音通道。", lID, d.Modem.EquipmentID),
									func(ok bool) {
										if !ok {
											return
										}
										ws.runDeviceAction(func(ctx context.Context) error {
											return ws.comms.SoftRestartCoreModem(ctx, lID, d)
										}, "正在软重启远程 Modem…")
									}, ws.ctrl.window)
							}),
						)
					}
					fleetObjs = append(fleetObjs, container.NewVBox(
						guiLabel(fmt.Sprintf("[%s] Core Modem: %s (Equipment: %s)", d.AgentID, d.ID, d.Modem.EquipmentID), true),
						guiLabel(fmt.Sprintf("SIM: %s · PIN: %s · 注册: %s · 线路: %s",
							middleRedactedICCID(guiPresent(d.Modem.SIM.ICCID)), guiPresent(d.Modem.SIM.PINState), guiPresent(d.Modem.Network.Registration), guiPresent(lineID)), false),
						container.NewHBox(actions...),
						widget.NewSeparator(),
					))
				}
			}

			if len(offlineDevs) > 0 {
				fleetObjs = append(fleetObjs, guiLabel(fmt.Sprintf("已确认离线的历史设备 (%d 个)", len(offlineDevs)), true))
				for _, dev := range offlineDevs {
					d := dev
					hideBtn := widget.NewButton("隐藏已离线设备", func() {
						ws.runDeviceAction(func(ctx context.Context) error {
							return ws.comms.HideOfflineCoreDevice(ctx, d)
						}, "正在隐藏已离线历史设备…")
					})
					fleetObjs = append(fleetObjs, container.NewBorder(
						nil, widget.NewSeparator(), nil, hideBtn,
						guiLabel(fmt.Sprintf("[%s] %s (%s · 上次在线 %s)", d.AgentID, d.ID, d.Kind, d.LastObservedAt.Local().Format("01-02 15:04")), false),
					))
				}
			}

			if len(fleetObjs) == 0 {
				fleetObjs = append(fleetObjs, guiLabel("远程 Core 当前暂无在线 Agent 或设备", false))
			}
		}
		ws.remoteFleetBox.Objects = fleetObjs
		ws.remoteFleetBox.Refresh()
	}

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
			apnEntry.SetPlaceHolder("APN 配置名称")
			pickAPNBtn := widget.NewButton("选择列表", func() {
				ws.showCoreModemProfilesModal(d, func(profName string) {
					apnEntry.SetText(profName)
				})
			})
			apnBtn := widget.NewButton("应用 APN", func() {
				p := strings.TrimSpace(apnEntry.Text)
				ws.patchPolicyField(d.ID, agentlink.ModemPolicyPatch{SelectedProfile: &p})
			})
			guardObjs = append(guardObjs,
				container.NewGridWithColumns(2, cellChk, connChk, flightChk, roamChk),
				container.NewBorder(nil, nil, guiInlineLabel("APN 配置:", false), container.NewHBox(pickAPNBtn, apnBtn), apnEntry),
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
				coreRelBtn := widget.NewButton("释放 USB/IP 回本机适配模式", func() {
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

// --- Interactive UI Handlers (SIM PIN, Local Devices) ---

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
			if reader.CardPresent && ws.getVoWiFiOverridesStore().Snapshot().AutoRegisterOnLocal {
				ws.refreshLocalStatusNow(ctx)
				ws.mu.Lock()
				var updated *localReaderStatus
				if ws.localStatus != nil {
					for i := range ws.localStatus.Readers {
						if ws.localStatus.Readers[i].ReaderName == reader.ReaderName {
							cp := ws.localStatus.Readers[i]
							updated = &cp
							break
						}
					}
				}
				ws.mu.Unlock()
				if updated != nil && updated.SharingMode == readerModeLocal && updated.CardPresent {
					ws.startLocalVoWiFiForReader(*updated)
				}
			}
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

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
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
