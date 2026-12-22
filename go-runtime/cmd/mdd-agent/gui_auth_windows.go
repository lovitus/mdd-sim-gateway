//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
)

const (
	loginTLSPolicyAutoPin   = "自动探测并固定证书指纹 (推荐)"
	loginTLSPolicyManualPin = "手动指定 SHA-256 指纹"
	loginTLSPolicySystemCA  = "系统受信任 CA 证书"
)

func (ws *windowsDesktopWorkspace) handleAuthButton() {
	if ws.comms.Snapshot().Authenticated {
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
			defer cancel()
			if err := ws.comms.Logout(ctx); err != nil {
				doFyneUI(func() {
					if ws.closed.Load() {
						return
					}
					ws.setCallStatus("退出登录已完成，但清理本地 DPAPI 会话文件失败：" + err.Error())
					if ws.ctrl != nil && ws.ctrl.window != nil {
						dialog.ShowError(fmt.Errorf("退出登录已完成，但未能删除本地 DPAPI 会话文件（已写入吊销标记）：%w", err), ws.ctrl.window)
					}
				})
			}
		})
		return
	}
	ws.showLoginModal()
}

func (ws *windowsDesktopWorkspace) toggleCoreStreamPaused() {
	if ws == nil || ws.comms == nil {
		return
	}
	st := ws.comms.Snapshot()
	if !st.Authenticated {
		return
	}
	ws.comms.SetStreamPaused(!st.StreamPaused)
}

func (ws *windowsDesktopWorkspace) showLoginModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil || ws.comms == nil {
		return
	}
	defURL, defTLSMode, defPin, defUser, defRemember := ws.comms.OperatorConnectionDefaults(ws.ctrl.settings)

	urlEntry := widget.NewEntry()
	urlEntry.SetPlaceHolder("https://core.example.com:8443 或 wss://.../v1/agent/ws")
	urlEntry.SetText(defURL)

	pinEntry := widget.NewEntry()
	pinEntry.SetPlaceHolder("64 位十六进制 SHA-256 指纹（自动探测模式下首次连接将弹窗核对）")
	pinEntry.SetText(defPin)

	tlsPolicySel := widget.NewSelect([]string{
		loginTLSPolicyAutoPin,
		loginTLSPolicyManualPin,
		loginTLSPolicySystemCA,
	}, nil)
	switch strings.ToLower(strings.TrimSpace(defTLSMode)) {
	case "system":
		tlsPolicySel.SetSelected(loginTLSPolicySystemCA)
		pinEntry.Disable()
	default:
		if strings.TrimSpace(defPin) != "" {
			tlsPolicySel.SetSelected(loginTLSPolicyAutoPin)
		} else {
			tlsPolicySel.SetSelected(loginTLSPolicyAutoPin)
		}
	}
	tlsPolicySel.OnChanged = func(sel string) {
		if sel == loginTLSPolicySystemCA {
			pinEntry.Disable()
		} else {
			pinEntry.Enable()
		}
	}

	userEntry := widget.NewEntry()
	userEntry.SetText(defUser)
	passEntry := widget.NewPasswordEntry()
	passEntry.SetPlaceHolder("输入操作员密码")
	rememberChk := widget.NewCheck("记住登录会话与受信任证书指纹（Windows 当前用户 DPAPI 加密存储）", nil)
	rememberChk.SetChecked(defRemember)
	statusLbl := guiLabel("", false)

	var popup dialog.Dialog
	var inFlight, closed atomic.Bool
	var submitBtn, cancelBtn, pasteBtn, probeBtn, fromSvcBtn, forgetBtn *widget.Button

	autoDiscoverUsername := func(rawURL, tlsMode, tlsPin string) {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return
		}
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 6*time.Second)
			defer cancel()
			discovered, _, err := ws.comms.ProbeAccountUsername(ctx, rawURL, tlsMode, tlsPin)
			if err != nil || discovered == "" {
				return
			}
			doFyneUI(func() {
				if closed.Load() || ws.closed.Load() || baseCtx.Err() != nil {
					return
				}
				cur := strings.TrimSpace(userEntry.Text)
				if cur == "" || strings.EqualFold(cur, "admin") {
					userEntry.SetText(discovered)
				}
			})
		})
	}

	setBusy := func(busy bool) {
		if busy {
			urlEntry.Disable()
			tlsPolicySel.Disable()
			pinEntry.Disable()
			userEntry.Disable()
			passEntry.Disable()
			rememberChk.Disable()
			submitBtn.Disable()
			pasteBtn.Disable()
			probeBtn.Disable()
			if fromSvcBtn != nil {
				fromSvcBtn.Disable()
			}
			forgetBtn.Disable()
		} else {
			urlEntry.Enable()
			tlsPolicySel.Enable()
			if tlsPolicySel.Selected != loginTLSPolicySystemCA {
				pinEntry.Enable()
			}
			userEntry.Enable()
			passEntry.Enable()
			rememberChk.Enable()
			submitBtn.Enable()
			pasteBtn.Enable()
			probeBtn.Enable()
			if fromSvcBtn != nil {
				fromSvcBtn.Enable()
			}
			forgetBtn.Enable()
		}
	}

	executeLogin := func(baseURL, tlsMode, tlsPin, username, password string, remember, markOverride bool) {
		statusLbl.SetText("正在登录远程 Core 网关…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
			defer cancel()
			err := ws.comms.ConfigureOperatorEndpoint(baseURL, tlsMode, tlsPin, markOverride)
			if err == nil {
				err = ws.comms.Login(ctx, username, password, remember)
			}
			persistWarn := ""
			rememberSaved := false
			if err == nil {
				st := ws.comms.Snapshot()
				persistWarn = st.PersistWarning
				rememberSaved = st.RememberSession
			}
			doFyneUI(func() {
				if closed.Load() || ws.closed.Load() || baseCtx.Err() != nil {
					inFlight.Store(false)
					return
				}
				inFlight.Store(false)
				if err != nil {
					setBusy(false)
					statusLbl.SetText("登录失败：" + err.Error())
					return
				}
				shouldShowPersistModal := (remember && !rememberSaved) ||
					(remember && persistWarn != "" && !strings.Contains(persistWarn, "证书指纹仅本次会话生效"))
				if shouldShowPersistModal {
					setBusy(false)
					passEntry.SetText("")
					rememberChk.SetChecked(false)
					statusLbl.SetText(persistWarn)
					ws.showDPAPIPersistFailureModal(persistWarn, func() {
						if popup != nil {
							popup.Hide()
						}
					})
					return
				}
				passEntry.SetText("")
				if popup != nil {
					popup.Hide()
				}
			})
		})
	}

	doSubmit := func() {
		if closed.Load() || !inFlight.CompareAndSwap(false, true) {
			return
		}
		rawURL := strings.TrimSpace(urlEntry.Text)
		policy := tlsPolicySel.Selected
		manualPin := strings.TrimSpace(pinEntry.Text)
		u := strings.TrimSpace(userEntry.Text)
		p := passEntry.Text
		rem := rememberChk.Checked

		if rawURL == "" {
			inFlight.Store(false)
			statusLbl.SetText("请填写 Core 服务器地址（或点击上方“从剪贴板粘贴接入包 / 地址”）")
			return
		}
		if u == "" || p == "" {
			inFlight.Store(false)
			statusLbl.SetText("请填写操作员用户名和密码")
			return
		}
		baseURL, origin, secure, urlErr := pintls.ParseOriginURL(rawURL)
		if urlErr != nil {
			inFlight.Store(false)
			statusLbl.SetText("Core 地址格式无效：" + urlErr.Error())
			return
		}

		// Determine if this differs from running service endpoint so onSnapshot won't overwrite it.
		svcBase, _, _, _ := pintls.ParseOriginURL(ws.ctrl.settings.Agent.ServerURL)
		markOverride := svcBase == "" || !strings.EqualFold(svcBase, baseURL) || strings.TrimSpace(manualPin) != ""

		setBusy(true)

		if !secure {
			executeLogin(baseURL, "", "", u, p, rem, markOverride)
			return
		}
		if policy == loginTLSPolicySystemCA {
			executeLogin(baseURL, "system", "", u, p, rem, markOverride)
			return
		}
		if policy == loginTLSPolicyManualPin {
			normPin, pinErr := pintls.NormalizePin(manualPin)
			if pinErr != nil {
				inFlight.Store(false)
				setBusy(false)
				statusLbl.SetText("手动固定模式需要有效的 64 位 SHA-256 指纹：" + pinErr.Error())
				return
			}
			executeLogin(baseURL, "pin", normPin, u, p, rem, markOverride)
			return
		}

		// Auto-pin / TOFU policy:
		// 1. If operator explicitly typed a pin, use it directly.
		if manualPin != "" {
			normPin, pinErr := pintls.NormalizePin(manualPin)
			if pinErr != nil {
				inFlight.Store(false)
				setBusy(false)
				statusLbl.SetText("SHA-256 指纹格式无效：" + pinErr.Error())
				return
			}
			executeLogin(baseURL, "pin", normPin, u, p, rem, markOverride)
			return
		}

		// 2. If origin matches running service config with a valid pin, reuse read-only.
		svcPin := strings.TrimSpace(ws.ctrl.settings.Agent.TLSFingerprint)
		if svcBase != "" && strings.EqualFold(svcBase, baseURL) && svcPin != "" {
			if normSvcPin, err := pintls.NormalizePin(svcPin); err == nil {
				pinEntry.SetText(normSvcPin)
				executeLogin(baseURL, "pin", normSvcPin, u, p, rem, markOverride)
				return
			}
		}

		// 3. Probe server leaf certificate (sending ZERO HTTP bytes / credentials) and verify against saved trusted pin or ask operator to confirm.
		savedPin := ws.comms.TrustedPinForOrigin(origin)
		statusLbl.SetText("正在探测 Core TLS 证书指纹（未发送凭据）…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 12*time.Second)
			defer cancel()
			probe, probeErr := ProbeServerCertificate(ctx, baseURL)
			doFyneUI(func() {
				if closed.Load() || ws.closed.Load() || baseCtx.Err() != nil {
					inFlight.Store(false)
					return
				}
				if probeErr != nil {
					inFlight.Store(false)
					setBusy(false)
					statusLbl.SetText("TLS 证书探测失败：" + probeErr.Error())
					return
				}
				if savedPin != "" && strings.EqualFold(savedPin, probe.LeafSHA256) {
					pinEntry.SetText(probe.LeafSHA256)
					executeLogin(baseURL, "pin", probe.LeafSHA256, u, p, rem, markOverride)
					return
				}
				// First-time TOFU or certificate fingerprint change: require explicit operator confirmation!
				ws.showCertTrustConfirmModal(probe, savedPin, func(approved bool) {
					if !approved || closed.Load() || ws.closed.Load() {
						inFlight.Store(false)
						setBusy(false)
						statusLbl.SetText("已取消登录（未信任服务器证书指纹）")
						return
					}
					if saveErr := ws.comms.SetTrustedPinForOrigin(probe.Origin, probe.LeafSHA256); saveErr != nil {
						ws.showTrustPersistFailureModal(probe, saveErr,
							func() { // persisted after retry
								pinEntry.SetText(probe.LeafSHA256)
								executeLogin(baseURL, "pin", probe.LeafSHA256, u, p, rem, true)
							},
							func() { // explicit session-only fallback
								_ = ws.comms.SetSessionOnlyTrustedPinForOrigin(probe.Origin, probe.LeafSHA256)
								rememberChk.SetChecked(false)
								pinEntry.SetText(probe.LeafSHA256)
								executeLogin(baseURL, "pin", probe.LeafSHA256, u, p, false, true)
							},
							func() { // canceled
								inFlight.Store(false)
								setBusy(false)
								statusLbl.SetText("已取消登录（受信任证书指纹写入 DPAPI 失败）")
							},
						)
						return
					}
					pinEntry.SetText(probe.LeafSHA256)
					executeLogin(baseURL, "pin", probe.LeafSHA256, u, p, rem, true)
				})
			})
		})
	}

	passEntry.OnSubmitted = func(string) { doSubmit() }

	pasteBtn = widget.NewButtonWithIcon("粘贴接入包 / 地址", theme.ContentPasteIcon(), func() {
		if ws.ctrl == nil || ws.ctrl.window == nil || ws.ctrl.window.Clipboard() == nil {
			return
		}
		clip := ws.ctrl.window.Clipboard().Content()
		parsedURL, parsedMode, parsedPin, err := parseOperatorConnectionInput(clip)
		if err != nil {
			statusLbl.SetText("剪贴板解析失败：" + err.Error())
			return
		}
		urlEntry.SetText(parsedURL)
		if parsedPin != "" {
			pinEntry.SetText(parsedPin)
			tlsPolicySel.SetSelected(loginTLSPolicyAutoPin)
			pinEntry.Enable()
			autoDiscoverUsername(parsedURL, "pin", parsedPin)
		} else if parsedMode == "system" {
			pinEntry.SetText("")
			tlsPolicySel.SetSelected(loginTLSPolicySystemCA)
			pinEntry.Disable()
			autoDiscoverUsername(parsedURL, "system", "")
		}
		statusLbl.SetText("已从剪贴板填入 Core 地址与证书指纹（不修改本机 Agent 服务凭据）")
	})

	probeBtn = widget.NewButtonWithIcon("探测证书", theme.SearchIcon(), func() {
		rawURL := strings.TrimSpace(urlEntry.Text)
		if rawURL == "" {
			statusLbl.SetText("请先输入 Core 地址后再探测证书指纹")
			return
		}
		baseURL, origin, secure, err := pintls.ParseOriginURL(rawURL)
		if err != nil {
			statusLbl.SetText("Core 地址格式无效：" + err.Error())
			return
		}
		if !secure {
			statusLbl.SetText("当前为非 TLS 地址（HTTP），无需固定证书指纹")
			return
		}
		prevPin := firstNonEmpty(strings.TrimSpace(pinEntry.Text), ws.comms.TrustedPinForOrigin(origin))
		statusLbl.SetText("正在探测目标服务器 TLS 叶证书指纹（未发送任何凭据）…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 12*time.Second)
			defer cancel()
			probe, probeErr := ProbeServerCertificate(ctx, baseURL)
			doFyneUI(func() {
				if closed.Load() || ws.closed.Load() {
					return
				}
				if probeErr != nil {
					statusLbl.SetText("证书探测失败：" + probeErr.Error())
					return
				}
				ws.showCertTrustConfirmModal(probe, prevPin, func(approved bool) {
					if !approved || closed.Load() || ws.closed.Load() {
						statusLbl.SetText("已取消信任该证书指纹")
						return
					}
					if saveErr := ws.comms.SetTrustedPinForOrigin(probe.Origin, probe.LeafSHA256); saveErr != nil {
						ws.showTrustPersistFailureModal(probe, saveErr,
							func() {
								pinEntry.SetText(probe.LeafSHA256)
								tlsPolicySel.SetSelected(loginTLSPolicyAutoPin)
								pinEntry.Enable()
								statusLbl.SetText("已确认并持久化叶证书 SHA-256 指纹，请点击登录")
							},
							func() {
								_ = ws.comms.SetSessionOnlyTrustedPinForOrigin(probe.Origin, probe.LeafSHA256)
								pinEntry.SetText(probe.LeafSHA256)
								tlsPolicySel.SetSelected(loginTLSPolicyAutoPin)
								pinEntry.Enable()
								rememberChk.SetChecked(false)
								statusLbl.SetText("已临时信任叶证书 SHA-256 指纹（仅本次会话，未写入 DPAPI）")
							},
							func() {
								statusLbl.SetText("受信任证书指纹写入 DPAPI 失败，已取消信任：" + saveErr.Error())
							},
						)
						return
					}
					pinEntry.SetText(probe.LeafSHA256)
					tlsPolicySel.SetSelected(loginTLSPolicyAutoPin)
					pinEntry.Enable()
					statusLbl.SetText("已确认并固定叶证书 SHA-256 指纹，请点击登录")
					autoDiscoverUsername(baseURL, "pin", probe.LeafSHA256)
				})
			})
		})
	})

	toolbarBtns := []fyne.CanvasObject{pasteBtn, probeBtn}
	if strings.TrimSpace(ws.ctrl.settings.Agent.ServerURL) != "" {
		fromSvcBtn = widget.NewButton("填入本机服务 Core", func() {
			if svcBase, _, _, err := pintls.ParseOriginURL(ws.ctrl.settings.Agent.ServerURL); err == nil {
				urlEntry.SetText(svcBase)
				if strings.EqualFold(strings.TrimSpace(ws.ctrl.settings.Agent.TLSMode), "system") {
					tlsPolicySel.SetSelected(loginTLSPolicySystemCA)
					pinEntry.SetText("")
					pinEntry.Disable()
				} else {
					tlsPolicySel.SetSelected(loginTLSPolicyAutoPin)
					pinEntry.SetText(strings.TrimSpace(ws.ctrl.settings.Agent.TLSFingerprint))
					pinEntry.Enable()
				}
				statusLbl.SetText("已读取本机服务连接的 Core 地址（只读）")
			}
		})
		toolbarBtns = append(toolbarBtns, fromSvcBtn)
	}
	forgetBtn = widget.NewButton("清除已保存登录", func() {
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
			defer cancel()
			err := ws.comms.ForgetSavedLogin(ctx)
			doFyneUI(func() {
				if closed.Load() || ws.closed.Load() {
					return
				}
				pinEntry.SetText("")
				rememberChk.SetChecked(false)
				if err != nil {
					statusLbl.SetText("清除本地登录存储部分失败（已写入吊销标记）：" + err.Error())
					return
				}
				statusLbl.SetText("已清除本地保存的登录会话与受信任证书指纹")
			})
		})
	})
	toolbarBtns = append(toolbarBtns, forgetBtn)

	form := widget.NewForm(
		widget.NewFormItem("Core 地址", urlEntry),
		widget.NewFormItem("证书校验", tlsPolicySel),
		widget.NewFormItem("SHA-256 指纹", pinEntry),
		widget.NewFormItem("操作员用户名", userEntry),
		widget.NewFormItem("密码", passEntry),
	)

	cancelBtn = widget.NewButton("取消", func() {
		if popup != nil {
			popup.Hide()
		}
	})
	submitBtn = widget.NewButtonWithIcon("登录", theme.LoginIcon(), doSubmit)
	submitBtn.Importance = widget.HighImportance

	footer := container.NewHBox(layout.NewSpacer(), cancelBtn, submitBtn)
	content := container.NewVBox(
		guiLabel("登录远程 Core 操作员会话（管理远程线路、短信、通话、eSIM 与设备；不修改本机 Agent 服务凭据）", false),
		container.NewHBox(toolbarBtns...),
		widget.NewSeparator(),
		form,
		rememberChk,
		statusLbl,
		widget.NewSeparator(),
		footer,
	)

	popup = dialog.NewCustomWithoutButtons("登录远程 Core 网关", content, ws.ctrl.window)
	popup.SetOnClosed(func() {
		closed.Store(true)
	})
	popup.Resize(fyne.NewSize(590, 480))
	popup.Show()
	if strings.TrimSpace(defURL) != "" {
		if strings.EqualFold(strings.TrimSpace(defTLSMode), "system") {
			autoDiscoverUsername(defURL, "system", "")
		} else if strings.TrimSpace(defPin) != "" {
			autoDiscoverUsername(defURL, "pin", defPin)
		}
	}
}

func (ws *windowsDesktopWorkspace) showCertTrustConfirmModal(probe CertProbeResult, previousPin string, onDecision func(approved bool)) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		if onDecision != nil {
			onDecision(false)
		}
		return
	}
	title := "确认并固定 Core TLS 证书指纹"
	header := guiStatus("首次连接该 HTTPS Core 网关，请核对下方叶证书 SHA-256 指纹无误后再信任并发送登录凭据：", widget.WarningImportance)
	if previousPin != "" && !strings.EqualFold(previousPin, probe.LeafSHA256) {
		title = "警告：Core 证书指纹发生变化"
		header = guiStatus(
			fmt.Sprintf("安全警告：目标服务器 %s 的证书指纹与此前保存的指纹不一致！若非您刚主动轮换服务器证书，请立即取消。\n原指纹：%s",
				probe.Origin, formatGroupedFingerprint(previousPin)),
			widget.DangerImportance,
		)
	}
	caStatus := "自签名 / 未被系统根证书信任（将使用精确 SHA-256 固定校验）"
	if probe.SystemTrusted {
		caStatus = "已通过系统受信任 CA 校验（同时将固定叶证书 SHA-256）"
	}
	details := container.NewVBox(
		header,
		widget.NewSeparator(),
		guiLabel("目标源 (Origin)："+probe.Origin, true),
		guiLabel("证书 SHA-256 指纹：\n"+formatGroupedFingerprint(probe.LeafSHA256), true),
		guiLabel("主体 (Subject)："+guiPresent(probe.Subject), false),
		guiLabel("签发者 (Issuer)："+guiPresent(probe.Issuer), false),
		guiLabel(fmt.Sprintf("有效期：%s 至 %s", probe.NotBefore.Local().Format("2006-01-02"), probe.NotAfter.Local().Format("2006-01-02")), false),
		guiLabel("系统 CA 状态："+caStatus, false),
	)
	var decided atomic.Bool
	var d dialog.Dialog
	cancelBtn := widget.NewButton("取消", func() {
		if decided.CompareAndSwap(false, true) {
			if d != nil {
				d.Hide()
			}
			if onDecision != nil {
				onDecision(false)
			}
		}
	})
	approveBtn := widget.NewButtonWithIcon("信任此证书并继续登录", theme.ConfirmIcon(), func() {
		if decided.CompareAndSwap(false, true) {
			if d != nil {
				d.Hide()
			}
			if onDecision != nil {
				onDecision(true)
			}
		}
	})
	if previousPin != "" {
		approveBtn.Importance = widget.DangerImportance
	} else {
		approveBtn.Importance = widget.HighImportance
	}
	copyPinBtn := widget.NewButtonWithIcon("复制指纹", theme.ContentCopyIcon(), func() {
		if ws.ctrl != nil && ws.ctrl.window != nil && ws.ctrl.window.Clipboard() != nil {
			ws.ctrl.window.Clipboard().SetContent(probe.LeafSHA256)
		}
	})
	body := container.NewVBox(
		details,
		widget.NewSeparator(),
		container.NewHBox(copyPinBtn, layout.NewSpacer(), cancelBtn, approveBtn),
	)
	d = dialog.NewCustomWithoutButtons(title, body, ws.ctrl.window)
	d.SetOnClosed(func() {
		if decided.CompareAndSwap(false, true) && onDecision != nil {
			onDecision(false)
		}
	})
	d.Resize(fyne.NewSize(560, 420))
	d.Show()
}

func (ws *windowsDesktopWorkspace) showDPAPIPersistFailureModal(warnMsg string, onContinue func()) {
	if ws == nil || ws.ctrl == nil || ws.ctrl.window == nil {
		if onContinue != nil {
			onContinue()
		}
		return
	}
	errLbl := guiStatus(warnMsg, widget.DangerImportance)
	var d dialog.Dialog
	retryBtn := widget.NewButton("重试写入 DPAPI", func() {
		if retryErr := ws.comms.RetryPersistSession(); retryErr != nil {
			errLbl.SetText("重试写入 DPAPI 仍失败（仅本次会话有效）：" + retryErr.Error())
			return
		}
		if d != nil {
			d.Hide()
		}
		if onContinue != nil {
			onContinue()
		}
	})
	retryBtn.Importance = widget.HighImportance
	sessionOnlyBtn := widget.NewButton("仅以本次会话继续", func() {
		if d != nil {
			d.Hide()
		}
		if onContinue != nil {
			onContinue()
		}
	})
	body := container.NewVBox(
		guiLabel("远程 Core 登录已成功，但未能将“记住登录”状态安全写入当前用户的 Windows DPAPI 存储。应用重启后需要重新登录。", false),
		errLbl,
		widget.NewSeparator(),
		container.NewHBox(layout.NewSpacer(), sessionOnlyBtn, retryBtn),
	)
	d = dialog.NewCustomWithoutButtons("登录持久化失败（仅本次会话有效）", body, ws.ctrl.window)
	d.Resize(fyne.NewSize(540, 260))
	d.Show()
}

func (ws *windowsDesktopWorkspace) showTrustPersistFailureModal(probe CertProbeResult, saveErr error, onPersisted, onSessionOnly, onCancel func()) {
	if ws == nil || ws.ctrl == nil || ws.ctrl.window == nil {
		if onCancel != nil {
			onCancel()
		}
		return
	}
	errLbl := guiStatus("写入 DPAPI 失败："+saveErr.Error(), widget.DangerImportance)
	var decided atomic.Bool
	var d dialog.Dialog
	cancelBtn := widget.NewButton("取消", func() {
		if decided.CompareAndSwap(false, true) {
			if d != nil {
				d.Hide()
			}
			if onCancel != nil {
				onCancel()
			}
		}
	})
	sessionOnlyBtn := widget.NewButton("仅本次会话临时信任", func() {
		if decided.CompareAndSwap(false, true) {
			if d != nil {
				d.Hide()
			}
			if onSessionOnly != nil {
				onSessionOnly()
			}
		}
	})
	retryBtn := widget.NewButton("重试保存指纹", func() {
		if retryErr := ws.comms.SetTrustedPinForOrigin(probe.Origin, probe.LeafSHA256); retryErr != nil {
			errLbl.SetText("重试保存指纹仍失败：" + retryErr.Error())
			return
		}
		if decided.CompareAndSwap(false, true) {
			if d != nil {
				d.Hide()
			}
			if onPersisted != nil {
				onPersisted()
			}
		}
	})
	retryBtn.Importance = widget.HighImportance
	body := container.NewVBox(
		guiLabel("无法将已确认的服务器证书指纹持久化写入 Windows DPAPI。您可以重试保存，或明确选择仅在本次进程会话内临时信任（重启后将重新提示核对）。", false),
		guiLabel("目标源："+probe.Origin, true),
		errLbl,
		widget.NewSeparator(),
		container.NewHBox(layout.NewSpacer(), cancelBtn, sessionOnlyBtn, retryBtn),
	)
	d = dialog.NewCustomWithoutButtons("证书指纹持久化失败", body, ws.ctrl.window)
	d.SetOnClosed(func() {
		if decided.CompareAndSwap(false, true) && onCancel != nil {
			onCancel()
		}
	})
	d.Resize(fyne.NewSize(560, 290))
	d.Show()
}
