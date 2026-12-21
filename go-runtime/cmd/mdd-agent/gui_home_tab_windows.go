//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

func (ws *windowsDesktopWorkspace) initHomeWidgets() {
	ws.homeHeroTitle = guiStatus("本机管理模式（未登录远程 Core）", widget.MediumImportance)
	ws.homeHeroDetail = guiLabel("正在初始化本机读卡器与服务状态…", false)
	ws.homeHeroActions = container.NewHBox()
	ws.homeReadersBox = container.NewVBox(guiLabel("等待读取本机读卡器状态…", false))
	ws.homeLinesBox = container.NewVBox(guiLabel("登录远程 Core 或启动本机 VoWiFi 后显示可用线路", false))
	ws.homeAlertsBox = container.NewVBox(guiLabel("当前无待恢复异常事项", false))
}

func (ws *windowsDesktopWorkspace) buildHomeTab() fyne.CanvasObject {
	return container.NewVScroll(container.NewVBox(
		guiLabel("工作模式与远程 Core 会话", true),
		ws.homeHeroTitle,
		ws.homeHeroDetail,
		ws.homeHeroActions,
		widget.NewSeparator(),
		guiLabel("本机读卡器与离线 VoWiFi 速览", true),
		ws.homeReadersBox,
		widget.NewSeparator(),
		guiLabel("可用通信线路速览（本机 + 远程 Core）", true),
		ws.homeLinesBox,
		widget.NewSeparator(),
		guiLabel("4G WFP 隔离态势与待恢复事项提醒", true),
		ws.homeAlertsBox,
	))
}

func (ws *windowsDesktopWorkspace) renderHomeTab(st desktopCommsState, ls *localStatusResponse, lsErr string) {
	if ws == nil || ws.homeHeroTitle == nil {
		return
	}
	localStates := ws.localVoWiFiStates()
	ws.mu.Lock()
	isStandalone := ws.standaloneOps != nil
	ws.mu.Unlock()

	uncertainLocalSMS, _ := ws.getLocalJournalsStore().UncertainSMSIntents()
	archivedNotifs, downloadReceipts, _ := ws.getESIMStore().ListAllSummary()

	type homeDigest struct {
		Auth           bool
		User           string
		BaseURL        string
		WSState        string
		Paused         bool
		Standalone     bool
		LastSnapUnix   int64
		Lines          []desktopLineOption
		PendingSMSCnt  int
		LocalUncSMSCnt int
		AgentsCount    int
		LocalStatus    *localStatusResponse
		LocalErr       string
		LocalVoWiFi    []localVoWiFiSessionState
		RetainedCnt    int
		DownloadCnt    int
	}
	sigRaw, _ := json.Marshal(homeDigest{
		Auth:           st.Authenticated,
		User:           st.Username,
		BaseURL:        st.BaseURL,
		WSState:        st.WSState,
		Paused:         st.StreamPaused,
		Standalone:     isStandalone,
		LastSnapUnix:   st.LastSnapshotAt.Unix(),
		Lines:          st.Lines,
		PendingSMSCnt:  len(st.PendingSMS),
		LocalUncSMSCnt: len(uncertainLocalSMS),
		AgentsCount:    len(st.Agents),
		LocalStatus:    ls,
		LocalErr:       lsErr,
		LocalVoWiFi:    localStates,
		RetainedCnt:    len(archivedNotifs),
		DownloadCnt:    len(downloadReceipts),
	})
	sig := string(sigRaw)
	ws.mu.Lock()
	unchanged := ws.lastHomeDigest == sig
	if !unchanged {
		ws.lastHomeDigest = sig
	}
	ws.mu.Unlock()
	if unchanged {
		return
	}

	// 1. Hero Mode & Core Session Card
	heroBtns := []fyne.CanvasObject{}
	if st.Authenticated {
		if st.StreamPaused {
			ws.homeHeroTitle.Importance = widget.WarningImportance
			ws.homeHeroTitle.SetText(fmt.Sprintf("在线统一模式（实时流已暂停） · 操作员：%s", st.Username))
		} else if st.WSState == "connected" {
			ws.homeHeroTitle.Importance = widget.SuccessImportance
			ws.homeHeroTitle.SetText(fmt.Sprintf("在线统一托管模式 · 操作员：%s", st.Username))
		} else {
			ws.homeHeroTitle.Importance = widget.WarningImportance
			ws.homeHeroTitle.SetText(fmt.Sprintf("在线统一模式（%s） · 操作员：%s", st.WSState, st.Username))
		}
		lastSync := "尚未收到快照"
		if !st.LastSnapshotAt.IsZero() {
			lastSync = st.LastSnapshotAt.Local().Format("15:04:05")
		}
		ws.homeHeroDetail.SetText(fmt.Sprintf("Core 网关：%s · 在线 Agent：%d · 线路数：%d · 最近同步：%s",
			guiPresent(st.BaseURL), countOnlineAgents(st.Agents), len(st.Lines), lastSync))

		pauseLabel := "暂停实时流"
		if st.StreamPaused {
			pauseLabel = "恢复实时流"
		}
		pauseBtn := widget.NewButton(pauseLabel, ws.toggleCoreStreamPaused)
		syncBtn := widget.NewButtonWithIcon("立即刷新", theme.ViewRefreshIcon(), func() {
			ws.refreshLocalStatusAsync()
			ws.launchBG(func(baseCtx context.Context) {
				ctx, cancel := context.WithTimeout(baseCtx, 12*time.Second)
				defer cancel()
				_ = ws.comms.RefreshNow(ctx)
			})
		})
		dirBtn := widget.NewButtonWithIcon("线路目录与托管", theme.ListIcon(), ws.showLinesDirectoryModal)
		dirBtn.Importance = widget.HighImportance
		switchBtn := widget.NewButton("切换账号 / Core", ws.showLoginModal)
		logoutBtn := widget.NewButtonWithIcon("退出登录", theme.LogoutIcon(), ws.handleAuthButton)
		heroBtns = append(heroBtns, dirBtn, syncBtn, pauseBtn, switchBtn, logoutBtn)
	} else {
		if isStandalone {
			ws.homeHeroTitle.Importance = widget.WarningImportance
			ws.homeHeroTitle.SetText("独立离线本机模式（未安装 Windows 后台服务）")
			ws.homeHeroDetail.SetText("可直接进行本机 eSIM 离线管理与本机 VoWiFi 通话/短信；如需同时管理远程 Core 托管资源，请点击下方登录。")
		} else {
			ws.homeHeroTitle.Importance = widget.MediumImportance
			ws.homeHeroTitle.SetText("本机服务管理模式（未登录远程 Core 操作员会话）")
			svcHint := "本机 Agent 服务运行中，读卡器可一键切换「共享给 Core / 本机独占」。"
			if st.BaseURL != "" {
				svcHint += " 目标 Core：" + st.BaseURL
			}
			ws.homeHeroDetail.SetText(svcHint)
		}
		loginBtn := widget.NewButtonWithIcon("登录远程 Core 网关", theme.LoginIcon(), ws.showLoginModal)
		loginBtn.Importance = widget.HighImportance
		refreshBtn := widget.NewButtonWithIcon("刷新本机状态", theme.ViewRefreshIcon(), ws.refreshLocalStatusAsync)
		heroBtns = append(heroBtns, loginBtn, refreshBtn)
	}
	ws.homeHeroTitle.Refresh()
	ws.homeHeroActions.Objects = heroBtns
	ws.homeHeroActions.Refresh()

	// 2. Local Readers & Local VoWiFi Quick Card
	lvByReader := make(map[string]localVoWiFiSessionState, len(localStates))
	for _, lv := range localStates {
		lvByReader[lv.ReaderName] = lv
	}
	hwAllowed := ls != nil && ls.PipeCapabilities.HardwareControl
	readerObjs := []fyne.CanvasObject{}
	if ls != nil && len(ls.Readers) > 0 {
		for _, r := range ls.Readers {
			reader := r
			modeBadge := "[共享给 Core]"
			if reader.SharingMode == readerModeLocal {
				modeBadge = "[本机独占 Local]"
			} else if reader.SharingMode == "quarantined" {
				modeBadge = "[模式隔离]"
			}
			cardLine := "未插卡"
			if reader.CardPresent {
				cardLine = fmt.Sprintf("ICCID: %s · 状态: %s", middleRedactedICCID(guiPresent(reader.CardID)), guiPresent(reader.SharingState))
			}
			lv, hasLV := lvByReader[reader.ReaderName]
			lvLine := ""
			if hasLV && lv.State != "stopped" {
				lvLine = fmt.Sprintf(" · 本机 VoWiFi: %s (%s)", lv.State, guiPresent(lv.ProxyLabel))
			}
			btns := []fyne.CanvasObject{}
			if hwAllowed && reader.SharingMode != "quarantined" {
				if reader.SharingMode == readerModeLocal {
					if ls.AgentState != "standalone_local" {
						btns = append(btns, widget.NewButton("切回共享给 Core", func() {
							ws.requestSwitchReaderMode(reader, readerModeShared)
						}))
					}
					if hasLV && lv.State == "retrying" {
						retryBtn := widget.NewButton("立即重试 VoWiFi", func() {
							if ws.localVoWiFi != nil {
								ws.localVoWiFi.RetryNow(reader.ReaderName)
							}
						})
						retryBtn.Importance = widget.HighImportance
						btns = append(btns, retryBtn)
					} else if (!hasLV || lv.State == "stopped") && reader.CardPresent {
						startBtn := widget.NewButton("启动本机 VoWiFi", func() {
							ws.startLocalVoWiFiForReader(reader)
						})
						startBtn.Importance = widget.HighImportance
						btns = append(btns, startBtn)
					} else if hasLV && lv.State != "stopped" {
						btns = append(btns, widget.NewButton("停止 VoWiFi", func() {
							ws.stopLocalVoWiFiForReader(reader.ReaderName)
						}))
					}
					btns = append(btns, widget.NewButton("管理本机 eSIM", func() {
						ws.openESIMTabForReader(reader.ReaderName)
					}))
				} else {
					toLocal := widget.NewButton("切为本机独占", func() {
						ws.requestSwitchReaderMode(reader, readerModeLocal)
					})
					toLocal.Importance = widget.HighImportance
					btns = append(btns, toLocal)
					if st.Authenticated {
						btns = append(btns, widget.NewButton("远程管理 eSIM", func() {
							ws.openRemoteESIMTabForReader(reader.ReaderName)
						}))
					}
				}
			} else if st.Authenticated && reader.SharingMode != readerModeLocal {
				btns = append(btns, widget.NewButton("远程管理 eSIM", func() {
					ws.openRemoteESIMTabForReader(reader.ReaderName)
				}))
			}
			card := container.NewVBox(
				guiLabel(fmt.Sprintf("%s %s", reader.ReaderName, modeBadge), true),
				guiLabel(cardLine+lvLine, false),
			)
			if len(btns) > 0 {
				card.Add(container.NewHBox(btns...))
			}
			card.Add(widget.NewSeparator())
			readerObjs = append(readerObjs, card)
		}
	} else if lsErr != "" {
		readerObjs = append(readerObjs, guiStatus("本机服务状态暂不可读："+lsErr, widget.WarningImportance))
	} else {
		readerObjs = append(readerObjs, guiLabel("本机暂未检测到 PC/SC 读卡器", false))
	}
	ws.homeReadersBox.Objects = readerObjs
	ws.homeReadersBox.Refresh()

	// 3. Ready & Configured Communication Lines Quick Chips
	lineObjs := []fyne.CanvasObject{}
	maxLines := min(len(st.Lines), 8)
	for i := 0; i < maxLines; i++ {
		opt := st.Lines[i]
		lbl := formatDesktopLineOptionLabel(opt)
		detailParts := []string{}
		if opt.EgressCountry != "" {
			detailParts = append(detailParts, "出口: "+strings.ToUpper(opt.EgressCountry))
		}
		if opt.BlockedSummary != "" && !opt.VoWiFiReady && !opt.CellularCall {
			detailParts = append(detailParts, "阻塞: "+opt.BlockedSummary)
		} else if opt.Source == "local" && opt.LocalDetail != "" {
			detailParts = append(detailParts, opt.LocalDetail)
		}
		dialJump := widget.NewButton("去拨号", func() {
			ws.selectLineAndOpenComms(opt, false)
		})
		smsJump := widget.NewButton("发短信", func() {
			ws.selectLineAndOpenComms(opt, true)
		})
		row := container.NewVBox(
			guiLabel(lbl, true),
		)
		if len(detailParts) > 0 {
			row.Add(guiLabel(strings.Join(detailParts, " · "), false))
		}
		row.Add(container.NewHBox(dialJump, smsJump))
		row.Add(widget.NewSeparator())
		lineObjs = append(lineObjs, row)
	}
	if len(st.Lines) > maxLines {
		moreBtn := widget.NewButton(fmt.Sprintf("查看全部 %d 条线路（打开线路目录）", len(st.Lines)), ws.showLinesDirectoryModal)
		lineObjs = append(lineObjs, container.NewHBox(moreBtn))
	}
	if len(lineObjs) == 0 {
		lineObjs = append(lineObjs, guiLabel("暂无通信线路：登录远程 Core 查看全网托管线路，或切换本机读卡器为“本机独占”启动本机 VoWiFi。", false))
	}
	ws.homeLinesBox.Objects = lineObjs
	ws.homeLinesBox.Refresh()

	// 4. 4G WFP Quarantine & Unresolved Recovery Alerts
	alertObjs := []fyne.CanvasObject{}
	if ls != nil {
		dgImp := widget.WarningImportance
		if ls.DataGuard.QuarantineActive && ls.DataGuard.WFPEnforced {
			dgImp = widget.SuccessImportance
		}
		verifyBtn := widget.NewButton("核验 4G WFP 隔离", func() {
			ws.reconcileDataGuard()
		})
		alertObjs = append(alertObjs,
			guiStatus("4G 网卡隔离："+dataGuardSummaryText(ls.DataGuard), dgImp),
			container.NewHBox(verifyBtn),
		)
	}
	uncertainCoreSMS := 0
	for _, p := range st.PendingSMS {
		if p.State == "uncertain" {
			uncertainCoreSMS++
		}
	}
	if uncertainCoreSMS > 0 || len(uncertainLocalSMS) > 0 {
		jumpSMS := widget.NewButton("前往通信页核对", ws.selectCommsTab)
		alertObjs = append(alertObjs,
			guiStatus(fmt.Sprintf("待核对短信：Core 结果未知 %d 条 · 本机结果未知 %d 条（重发前需确认避免重复扣费）", uncertainCoreSMS, len(uncertainLocalSMS)), widget.WarningImportance),
			container.NewHBox(jumpSMS),
		)
	}
	if ls != nil {
		for _, r := range ls.Readers {
			if r.CallLeaseState == "uncertain" {
				reader := r
				alertObjs = append(alertObjs,
					guiStatus(fmt.Sprintf("未确认本机通话锁：%s (%s) — 需确认通话已挂断后核销", reader.ReaderName, guiPresent(reader.CallLeaseOperationID)), widget.DangerImportance),
					container.NewHBox(widget.NewButton("前往设备页核销", func() {
						if ws.tabsRef != nil && ws.devicesTab != nil {
							ws.tabsRef.Select(ws.devicesTab)
						}
					})),
				)
			}
		}
	}
	if len(archivedNotifs) > 0 || len(downloadReceipts) > 0 {
		alertObjs = append(alertObjs, guiLabel(fmt.Sprintf("本机 DPAPI eSIM 审计归档：保留通知 %d 条 · 下载回执 %d 条（离线随时可在 eSIM 页查看）", len(archivedNotifs), len(downloadReceipts)), false))
	}
	if len(alertObjs) == 0 {
		alertObjs = append(alertObjs, guiLabel("系统状态正常，无待处理异常恢复项。", false))
	}
	ws.homeAlertsBox.Objects = alertObjs
	ws.homeAlertsBox.Refresh()
}

func (ws *windowsDesktopWorkspace) selectLineAndOpenComms(opt desktopLineOption, startNewSMS bool) {
	ws.mu.Lock()
	ws.selectedLineID = opt.LineID
	ws.selectedLineSource = opt.Source
	ws.selectedLineICCID = opt.CardID
	ws.selectedLineSessionGen = opt.SessionGeneration
	ws.selectedLineMissing = false
	ws.userSelectedLine = true
	if startNewSMS {
		ws.composeNewSMS = true
		ws.selectedConvoKey = ""
	}
	ws.mu.Unlock()
	ws.selectCommsTab()
	ws.renderNow()
}

func countOnlineAgents(agents []agentlink.ConnectionStatus) int {
	n := 0
	for _, a := range agents {
		if a.ProcessGeneration != "" && !a.LastSeen.IsZero() {
			n++
		}
	}
	return n
}
