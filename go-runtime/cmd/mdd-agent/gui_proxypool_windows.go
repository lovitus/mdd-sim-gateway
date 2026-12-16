//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
)

const (
	desktopProxyDefaultCardLabel = "默认本地模式（未匹配 SIM）"
	desktopProxyDirectOption     = "直连（本机网络 / 系统 VPN）"
	desktopProxyTypeLabelNode    = "节点链接 / JSON (sing-box)"
	desktopProxyTypeLabelSOCKS5  = "SOCKS5"
)

func (ws *windowsDesktopWorkspace) getProxyPoolStore() *dpapiProxyPoolStore {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.proxyPoolStore == nil {
		ws.proxyPoolStore = defaultDPAPIProxyPoolStore()
	}
	return ws.proxyPoolStore
}

func (ws *windowsDesktopWorkspace) setProxyPoolStore(store *dpapiProxyPoolStore) {
	ws.mu.Lock()
	ws.proxyPoolStore = store
	ws.lastProxyPoolDigest = ""
	ws.mu.Unlock()
}

func (ws *windowsDesktopWorkspace) initProxyPoolWidgets() {
	ws.proxyCardIDByLabel = make(map[string]string)
	ws.proxyOptionIDByLabel = make(map[string]string)

	ws.proxyCardSelect = widget.NewSelect([]string{desktopProxyDefaultCardLabel}, func(selected string) {
		if ws.suppressProxySelect.Load() {
			return
		}
		ws.syncProxyBindingFormForSelectedCard(selected)
	})
	ws.proxyCardSelect.Selected = desktopProxyDefaultCardLabel

	ws.proxyIMEIEntry = widget.NewEntry()
	ws.proxyIMEIEntry.SetPlaceHolder("该 ICCID 注册使用的 15 位 IMEI（留空回退预置默认 IMEI）")

	ws.proxyGenIMEIBtn = widget.NewButton("生成 IMEI", func() {
		if imei, err := clientproxy.GenerateValidIMEI(); err == nil {
			ws.proxyIMEIEntry.SetText(imei)
		}
	})

	ws.proxyEgressSelect = widget.NewSelect([]string{desktopProxyDirectOption}, nil)
	ws.proxyEgressSelect.Selected = desktopProxyDirectOption

	ws.proxySaveBindingBtn = widget.NewButtonWithIcon("保存该 SIM (ICCID) 绑定", theme.DocumentSaveIcon(), ws.saveLocalProxyBinding)
	ws.proxySaveBindingBtn.Importance = widget.HighImportance

	ws.proxyAddBtn = widget.NewButtonWithIcon("+ 添加代理", theme.ContentAddIcon(), func() {
		ws.showProxyProfileModal(nil)
	})

	ws.proxySavedBindingsBox = container.NewVBox()
	ws.proxyPoolListBox = container.NewVBox(guiLabel("本地代理池暂无节点，当前默认直连（本机网络 / 系统 VPN）。", false))
	ws.proxyStatusLabel = guiLabel("", false)
	ws.proxyStatusLabel.Hide()
}

func (ws *windowsDesktopWorkspace) buildProxyPoolSection() fyne.CanvasObject {
	subtitle := guiLabel("仅作用于客户端本地模式（默认直连本机网络或系统 VPN）；共享到服务端的读卡器保持既有服务端出口策略不变。", false)
	subtitle.Wrapping = fyne.TextWrapWord

	imeiRow := container.NewBorder(nil, nil, nil, ws.proxyGenIMEIBtn, ws.proxyIMEIEntry)
	poolHeader := container.NewBorder(nil, nil, guiLabel("本地代理池（内置 sing-box 出站）", true), ws.proxyAddBtn)

	return container.NewVBox(
		guiLabel("本地代理池与 SIM (ICCID) 出口/IMEI 绑定", true),
		subtitle,
		container.NewBorder(nil, nil, guiLabel("目标 SIM (ICCID):", false), nil, ws.proxyCardSelect),
		container.NewBorder(nil, nil, guiLabel("绑定代理出口:", false), nil, ws.proxyEgressSelect),
		container.NewBorder(nil, nil, guiLabel("注册 IMEI:", false), nil, imeiRow),
		container.NewHBox(ws.proxySaveBindingBtn),
		ws.proxyStatusLabel,
		ws.proxySavedBindingsBox,
		poolHeader,
		ws.proxyPoolListBox,
	)
}

func middleRedactedICCID(iccid string) string {
	s := strings.TrimSpace(iccid)
	if len(s) <= 10 {
		return s
	}
	return s[:6] + "…" + s[len(s)-4:]
}

func (ws *windowsDesktopWorkspace) selectedProxyTargetCardID() string {
	if ws.proxyCardSelect == nil {
		return ""
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.proxyCardIDByLabel[ws.proxyCardSelect.Selected]
}

func (ws *windowsDesktopWorkspace) selectedProxyOptionID() string {
	if ws.proxyEgressSelect == nil {
		return clientproxy.ModeDirect
	}
	ws.mu.Lock()
	id, ok := ws.proxyOptionIDByLabel[ws.proxyEgressSelect.Selected]
	ws.mu.Unlock()
	if !ok || id == "" {
		return clientproxy.ModeDirect
	}
	return id
}

func (ws *windowsDesktopWorkspace) setProxyStatus(msg string, imp widget.Importance) {
	if ws.proxyStatusLabel == nil {
		return
	}
	msg = strings.TrimSpace(msg)
	if msg == "" {
		ws.proxyStatusLabel.SetText("")
		ws.proxyStatusLabel.Hide()
		return
	}
	ws.proxyStatusLabel.Importance = imp
	ws.proxyStatusLabel.SetText(msg)
	ws.proxyStatusLabel.Show()
	ws.proxyStatusLabel.Refresh()
}

func (ws *windowsDesktopWorkspace) invalidateProxyPoolRender() {
	ws.mu.Lock()
	ws.lastProxyPoolDigest = ""
	ws.lastDevicesDigest = ""
	ws.mu.Unlock()
	ws.renderNow()
}

func (ws *windowsDesktopWorkspace) syncProxyBindingFormForSelectedCard(selectedLabel string) {
	snap, err := ws.getProxyPoolStore().Snapshot()
	if err != nil {
		ws.setProxyStatus("读取本地代理池失败："+err.Error(), widget.DangerImportance)
		return
	}
	ws.mu.Lock()
	cardID := ws.proxyCardIDByLabel[selectedLabel]
	optionLabelByID := make(map[string]string, len(ws.proxyOptionIDByLabel))
	for lbl, id := range ws.proxyOptionIDByLabel {
		optionLabelByID[id] = lbl
	}
	ws.mu.Unlock()

	initialIMEI, initialProxyID := resolveFormBindingState(snap, cardID)
	ws.suppressProxySelect.Store(true)
	defer ws.suppressProxySelect.Store(false)

	ws.proxyIMEIEntry.SetText(initialIMEI)
	if lbl, ok := optionLabelByID[initialProxyID]; ok {
		ws.proxyEgressSelect.SetSelected(lbl)
	} else {
		ws.proxyEgressSelect.SetSelected(desktopProxyDirectOption)
	}
}

func resolveFormBindingState(snap clientproxy.PoolConfig, cardID string) (string, string) {
	snap.Normalize()
	cardID = strings.TrimSpace(cardID)
	if cardID != "" {
		if cb, hasCard := snap.CardBindings[cardID]; hasCard {
			proxyID := cb.ProxyID
			if proxyID == "" {
				proxyID = clientproxy.ModeDirect
			}
			imei := cb.IMEI
			if imei == "" {
				imei = snap.DefaultIMEI
			}
			return imei, proxyID
		}
	}
	proxyID := snap.DefaultProxyID
	if proxyID == "" {
		proxyID = clientproxy.ModeDirect
	}
	return snap.DefaultIMEI, proxyID
}

func (ws *windowsDesktopWorkspace) renderProxyPoolSection(ls *localStatusResponse) {
	if ws == nil || ws.proxyPoolListBox == nil {
		return
	}
	snap, loadErr := ws.getProxyPoolStore().Snapshot()
	errText := ""
	if loadErr != nil {
		errText = loadErr.Error()
	}

	type cardChoice struct {
		CardID string `json:"card_id"`
		Label  string `json:"label"`
	}
	cards := []cardChoice{{CardID: "", Label: desktopProxyDefaultCardLabel}}
	seenCards := map[string]bool{}
	attachedCards := []cardChoice{}
	if ls != nil {
		for _, r := range ls.Readers {
			cid := strings.TrimSpace(r.CardID)
			if !r.CardPresent || cid == "" || seenCards[cid] {
				continue
			}
			seenCards[cid] = true
			choice := cardChoice{
				CardID: cid,
				Label:  fmt.Sprintf("SIM %s (%s)", middleRedactedICCID(cid), r.ReaderName),
			}
			cards = append(cards, choice)
			attachedCards = append(attachedCards, choice)
		}
	}
	savedCardIDs := make([]string, 0, len(snap.CardBindings))
	for cid := range snap.CardBindings {
		if cid != "" && !seenCards[cid] {
			savedCardIDs = append(savedCardIDs, cid)
		}
	}
	sort.Strings(savedCardIDs)
	for _, cid := range savedCardIDs {
		seenCards[cid] = true
		cards = append(cards, cardChoice{
			CardID: cid,
			Label:  fmt.Sprintf("已保存 SIM %s", middleRedactedICCID(cid)),
		})
	}

	digestBytes, _ := json.Marshal(struct {
		Snap  clientproxy.PoolConfig `json:"snap"`
		Cards []cardChoice           `json:"cards"`
		Err   string                 `json:"err,omitempty"`
	}{
		Snap:  snap,
		Cards: cards,
		Err:   errText,
	})
	digest := string(digestBytes)

	ws.mu.Lock()
	unchanged := ws.lastProxyPoolDigest == digest
	if !unchanged {
		ws.lastProxyPoolDigest = digest
	}
	ws.mu.Unlock()
	if unchanged {
		return
	}

	if loadErr != nil {
		ws.setProxyStatus("本地代理池文件读取失败（拒绝覆盖损坏密文）："+errText, widget.DangerImportance)
	}

	// 1. Refresh target SIM card selector options while preserving active selection.
	prevCardID := ws.selectedProxyTargetCardID()
	cardLabels := make([]string, 0, len(cards))
	cardIDByLabel := make(map[string]string, len(cards))
	selectedCardLabel := desktopProxyDefaultCardLabel
	if prevCardID == "" && len(attachedCards) == 1 {
		// Automatically target the single inserted local PC/SC SIM card when present.
		selectedCardLabel = attachedCards[0].Label
	}
	for _, c := range cards {
		cardLabels = append(cardLabels, c.Label)
		cardIDByLabel[c.Label] = c.CardID
		if prevCardID != "" && c.CardID == prevCardID {
			selectedCardLabel = c.Label
		}
	}

	// 2. Refresh proxy egress dropdown options.
	optionLabels := make([]string, 0, 1+len(snap.Profiles))
	optionIDByLabel := make(map[string]string, 1+len(snap.Profiles))
	optionLabelByID := make(map[string]string, 1+len(snap.Profiles))
	optionLabels = append(optionLabels, desktopProxyDirectOption)
	optionIDByLabel[desktopProxyDirectOption] = clientproxy.ModeDirect
	optionLabelByID[clientproxy.ModeDirect] = desktopProxyDirectOption

	for _, p := range snap.Profiles {
		baseLbl := fmt.Sprintf("%s (%s)", p.Name, p.RedactedSummary())
		lbl := baseLbl
		if _, exists := optionIDByLabel[lbl]; exists {
			lbl = fmt.Sprintf("%s [%s]", baseLbl, p.ID)
		}
		optionLabels = append(optionLabels, lbl)
		optionIDByLabel[lbl] = p.ID
		optionLabelByID[p.ID] = lbl
	}

	ws.mu.Lock()
	ws.proxyCardIDByLabel = cardIDByLabel
	ws.proxyOptionIDByLabel = optionIDByLabel
	initialized := ws.proxyFormInitialized
	ws.proxyFormInitialized = true
	ws.mu.Unlock()

	targetCardID := cardIDByLabel[selectedCardLabel]
	initialIMEI, initialProxyID := resolveFormBindingState(snap, targetCardID)

	ws.suppressProxySelect.Store(true)
	ws.proxyCardSelect.Options = cardLabels
	ws.proxyCardSelect.SetSelected(selectedCardLabel)
	ws.proxyCardSelect.Refresh()

	ws.proxyEgressSelect.Options = optionLabels
	if lbl, ok := optionLabelByID[initialProxyID]; ok {
		ws.proxyEgressSelect.SetSelected(lbl)
	} else {
		ws.proxyEgressSelect.SetSelected(desktopProxyDirectOption)
	}
	ws.proxyEgressSelect.Refresh()

	if !initialized || targetCardID != prevCardID || strings.TrimSpace(ws.proxyIMEIEntry.Text) == "" {
		ws.proxyIMEIEntry.SetText(initialIMEI)
	}
	ws.suppressProxySelect.Store(false)

	// 3. Render saved SIM (ICCID) -> Egress & Registration IMEI bindings.
	bindingRows := []fyne.CanvasObject{}
	hasDefaultBinding := snap.DefaultProxyID != clientproxy.ModeDirect || snap.DefaultIMEI != clientproxy.PresetDefaultIMEI
	if len(snap.CardBindings) > 0 || hasDefaultBinding {
		bindingRows = append(bindingRows, guiLabel("已保存的 SIM (ICCID) 绑定：", true))
		describeTarget := func(pid string) string {
			if pid == "" || pid == clientproxy.ModeDirect {
				return desktopProxyDirectOption
			}
			if prof, ok := snap.FindProfile(pid); ok {
				return fmt.Sprintf("代理: %s (%s)", prof.Name, prof.RedactedSummary())
			}
			return fmt.Sprintf("缺失代理 (%s · 失败关闭)", pid)
		}
		cardKeys := make([]string, 0, len(snap.CardBindings))
		for k := range snap.CardBindings {
			cardKeys = append(cardKeys, k)
		}
		sort.Strings(cardKeys)
		for _, cid := range cardKeys {
			boundCardID := cid
			cb := snap.CardBindings[boundCardID]
			imeiDesc := snap.DefaultIMEI + " (默认预置)"
			if cb.IMEI != "" {
				imeiDesc = cb.IMEI
			}
			rmBtn := widget.NewButton("移除", func() {
				if err := ws.getProxyPoolStore().RemoveCardBinding(boundCardID); err != nil {
					ws.setProxyStatus("移除绑定失败："+err.Error(), widget.DangerImportance)
					return
				}
				ws.setProxyStatus("已移除 SIM "+middleRedactedICCID(boundCardID)+" 的本地绑定（已恢复默认）", widget.MediumImportance)
				ws.invalidateProxyPoolRender()
			})
			bindingRows = append(bindingRows, container.NewBorder(
				nil, nil, nil, rmBtn,
				guiLabel(fmt.Sprintf("ICCID %s → 出口: %s · 注册 IMEI: %s", middleRedactedICCID(boundCardID), describeTarget(cb.ProxyID), imeiDesc), false),
			))
		}
		if hasDefaultBinding {
			defImeiDesc := snap.DefaultIMEI
			rmDefBtn := widget.NewButton("移除", func() {
				if err := ws.getProxyPoolStore().RemoveCardBinding(""); err != nil {
					ws.setProxyStatus("重置默认绑定失败："+err.Error(), widget.DangerImportance)
					return
				}
				ws.setProxyStatus("已重置默认本地模式绑定（已恢复直连与预置默认 IMEI）", widget.MediumImportance)
				ws.invalidateProxyPoolRender()
			})
			bindingRows = append(bindingRows, container.NewBorder(
				nil, nil, nil, rmDefBtn,
				guiLabel(fmt.Sprintf("默认（未匹配 SIM） → 出口: %s · 注册 IMEI: %s", describeTarget(snap.DefaultProxyID), defImeiDesc), false),
			))
		}
	}
	ws.proxySavedBindingsBox.Objects = bindingRows
	ws.proxySavedBindingsBox.Refresh()

	// 4. Render Proxy Pool library list.
	poolRows := []fyne.CanvasObject{}
	if len(snap.Profiles) == 0 {
		poolRows = append(poolRows, guiLabel("本地代理池暂无节点，当前默认直连（本机网络 / 系统 VPN）。", false))
	} else {
		for _, item := range snap.Profiles {
			prof := item
			kindTag := "SING-BOX"
			if prof.Type == clientproxy.ProfileTypeSOCKS5 {
				kindTag = "SOCKS5"
			}
			boundTag := ""
			if snap.IsProfileBound(prof.ID) {
				boundTag = " · [已绑定]"
			}
			probeLbl := guiLabel("", false)
			probeLbl.Hide()

			var testBtn *widget.Button
			testBtn = widget.NewButton("测试 UDP", func() {
				ws.runProxyProbeAsync(prof, testBtn, probeLbl)
			})
			editBtn := widget.NewButton("编辑", func() {
				cp := prof
				ws.showProxyProfileModal(&cp)
			})
			delBtn := widget.NewButton("删除", func() {
				err := ws.getProxyPoolStore().DeleteProfile(prof.ID)
				if err != nil {
					if errors.Is(err, clientproxy.ErrProfileInUse) {
						ws.setProxyStatus("该代理当前已绑定到本地 SIM (ICCID) 或默认出口，请先切换为直连或移除绑定后再删除。", widget.WarningImportance)
					} else {
						ws.setProxyStatus("删除代理失败："+err.Error(), widget.DangerImportance)
					}
					return
				}
				ws.setProxyStatus("已从本地代理池删除："+prof.Name, widget.MediumImportance)
				ws.invalidateProxyPoolRender()
			})
			delBtn.Importance = widget.DangerImportance

			row := container.NewVBox(
				container.NewBorder(
					nil, nil, nil,
					container.NewHBox(testBtn, editBtn, delBtn),
					guiLabel(fmt.Sprintf("%s [%s]%s — %s", prof.Name, kindTag, boundTag, prof.RedactedSummary()), true),
				),
				probeLbl,
				widget.NewSeparator(),
			)
			poolRows = append(poolRows, row)
		}
	}
	ws.proxyPoolListBox.Objects = poolRows
	ws.proxyPoolListBox.Refresh()
}

func (ws *windowsDesktopWorkspace) saveLocalProxyBinding() {
	cardID := ws.selectedProxyTargetCardID()
	imei := strings.TrimSpace(ws.proxyIMEIEntry.Text)
	proxyID := ws.selectedProxyOptionID()

	if err := ws.getProxyPoolStore().SaveBinding(cardID, imei, proxyID); err != nil {
		if errors.Is(err, clientproxy.ErrInvalidIMEI) {
			ws.setProxyStatus("IMEI 格式无效：请输入 15 位且通过 Luhn 校验的数字，或点击“生成 IMEI”。", widget.DangerImportance)
		} else {
			ws.setProxyStatus("保存本地绑定失败："+err.Error(), widget.DangerImportance)
		}
		return
	}
	target := "默认本地模式"
	if cardID != "" {
		target = "SIM " + middleRedactedICCID(cardID)
	}
	ws.setProxyStatus(fmt.Sprintf("已保存 %s 的本地代理绑定（DPAPI 已加密持久化）", target), widget.SuccessImportance)
	ws.invalidateProxyPoolRender()
}

func (ws *windowsDesktopWorkspace) runProxyProbeAsync(prof clientproxy.Profile, btn *widget.Button, out *widget.Label) {
	if btn != nil {
		btn.Disable()
	}
	if out != nil {
		out.Importance = widget.MediumImportance
		out.SetText("正在测试 TCP 与 UDP 连通性…")
		out.Show()
		out.Refresh()
	}
	store := ws.getProxyPoolStore()
	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
		res := store.ProbeProfile(ctx, prof, true)
		cancel()

		doFyneUI(func() {
			if ws.closed.Load() {
				return
			}
			if btn != nil {
				btn.Enable()
			}
			if out == nil {
				return
			}
			if res.OK && res.UDPOK {
				extra := ""
				if res.ExitCountry != "" {
					extra += " · 出口: " + res.ExitCountry
				}
				if res.ExitIP != "" {
					extra += " (" + res.ExitIP + ")"
				}
				out.Importance = widget.SuccessImportance
				out.SetText(fmt.Sprintf("UDP 可用 · %d ms%s", res.LatencyMS, extra))
			} else {
				errMsg := res.Error
				if errMsg == "" {
					errMsg = "UDP 探测失败"
				}
				out.Importance = widget.DangerImportance
				out.SetText("测试失败：" + errMsg)
			}
			out.Show()
			out.Refresh()
		})
	})
}

func (ws *windowsDesktopWorkspace) showProxyProfileModal(existing *clientproxy.Profile) {
	if ws == nil || ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	nameEntry := widget.NewEntry()
	nameEntry.SetPlaceHolder("代理名称（可选，留空自动提取）")

	valueEntry := widget.NewMultiLineEntry()
	valueEntry.SetMinRowsVisible(3)
	valueEntry.SetPlaceHolder("支持 ss://、socks5://、trojan://、vless://、vmess:// 或 sing-box 出站 JSON（支持多行 1~4 跳链式代理）")

	pasteBtn := widget.NewButton("从剪贴板粘贴", func() {
		if cb := ws.ctrl.window.Clipboard(); cb != nil {
			if clip := strings.TrimSpace(cb.Content()); clip != "" {
				valueEntry.SetText(clip)
			}
		}
	})
	nodeBox := container.NewVBox(
		guiLabel("节点链接 / sing-box JSON:", false),
		valueEntry,
		container.NewHBox(pasteBtn),
	)

	srvEntry := widget.NewEntry()
	srvEntry.SetPlaceHolder("SOCKS5 服务器地址 / IP")
	portEntry := widget.NewEntry()
	portEntry.SetText("1080")
	portEntry.SetPlaceHolder("端口（1-65535）")
	userEntry := widget.NewEntry()
	userEntry.SetPlaceHolder("用户名（可选）")
	passEntry := widget.NewPasswordEntry()
	passEntry.SetPlaceHolder("密码（可选）")

	socksBox := container.NewVBox(
		container.NewBorder(nil, nil, guiLabel("服务器:", false), nil, srvEntry),
		container.NewBorder(nil, nil, guiLabel("端口:", false), nil, portEntry),
		container.NewBorder(nil, nil, guiLabel("用户名:", false), nil, userEntry),
		container.NewBorder(nil, nil, guiLabel("密码:", false), nil, passEntry),
	)

	typeSelect := widget.NewSelect([]string{desktopProxyTypeLabelNode, desktopProxyTypeLabelSOCKS5}, func(sel string) {
		if sel == desktopProxyTypeLabelSOCKS5 {
			nodeBox.Hide()
			socksBox.Show()
		} else {
			socksBox.Hide()
			nodeBox.Show()
		}
	})

	existingID := ""
	if existing != nil {
		existingID = existing.ID
		nameEntry.SetText(existing.Name)
		valueEntry.SetText(existing.Value)
		srvEntry.SetText(existing.Server)
		if existing.Port > 0 {
			portEntry.SetText(strconv.Itoa(existing.Port))
		}
		userEntry.SetText(existing.Username)
		passEntry.SetText(existing.Password)
		if existing.Type == clientproxy.ProfileTypeSOCKS5 {
			typeSelect.SetSelected(desktopProxyTypeLabelSOCKS5)
			nodeBox.Hide()
			socksBox.Show()
		} else {
			typeSelect.SetSelected(desktopProxyTypeLabelNode)
			socksBox.Hide()
			nodeBox.Show()
		}
	} else {
		typeSelect.SetSelected(desktopProxyTypeLabelNode)
		socksBox.Hide()
		nodeBox.Show()
	}

	buildDraft := func() clientproxy.Profile {
		pType := clientproxy.ProfileTypeNode
		if typeSelect.Selected == desktopProxyTypeLabelSOCKS5 {
			pType = clientproxy.ProfileTypeSOCKS5
		}
		portNum, _ := strconv.Atoi(strings.TrimSpace(portEntry.Text))
		return clientproxy.Profile{
			ID:       existingID,
			Name:     nameEntry.Text,
			Type:     pType,
			Server:   srvEntry.Text,
			Port:     portNum,
			Username: userEntry.Text,
			Password: passEntry.Text,
			Value:    valueEntry.Text,
		}
	}

	feedbackLbl := guiLabel("", false)
	feedbackLbl.Hide()

	var inlineTestBtn *widget.Button
	inlineTestBtn = widget.NewButton("测试 UDP", func() {
		draft := buildDraft()
		if err := draft.Validate(); err != nil {
			feedbackLbl.Importance = widget.DangerImportance
			feedbackLbl.SetText("配置校验失败：" + err.Error())
			feedbackLbl.Show()
			feedbackLbl.Refresh()
			return
		}
		ws.runProxyProbeAsync(draft, inlineTestBtn, feedbackLbl)
	})

	var dlg dialog.Dialog
	saveBtn := widget.NewButtonWithIcon("保存代理", theme.ConfirmIcon(), func() {
		saved, err := ws.getProxyPoolStore().UpsertProfile(buildDraft())
		if err != nil {
			feedbackLbl.Importance = widget.DangerImportance
			feedbackLbl.SetText("保存失败：" + err.Error())
			feedbackLbl.Show()
			feedbackLbl.Refresh()
			return
		}
		if dlg != nil {
			dlg.Hide()
		}
		ws.setProxyStatus("已保存本地代理节点："+saved.Name, widget.SuccessImportance)
		ws.invalidateProxyPoolRender()
	})
	saveBtn.Importance = widget.HighImportance

	cancelBtn := widget.NewButton("取消", func() {
		if dlg != nil {
			dlg.Hide()
		}
	})

	title := "添加本地代理"
	if existing != nil {
		title = "编辑本地代理"
	}
	body := container.NewVBox(
		container.NewBorder(nil, nil, guiLabel("代理类型:", false), nil, typeSelect),
		container.NewBorder(nil, nil, guiLabel("名称:", false), nil, nameEntry),
		nodeBox,
		socksBox,
		feedbackLbl,
		container.NewBorder(nil, nil, inlineTestBtn, container.NewHBox(cancelBtn, saveBtn)),
	)
	dlg = dialog.NewCustomWithoutButtons(title, body, ws.ctrl.window)
	dlg.Resize(fyne.NewSize(540, 390))
	dlg.Show()
}

func (ws *windowsDesktopWorkspace) diagnosticProxyPoolSummary() map[string]any {
	snap, err := ws.getProxyPoolStore().Snapshot()
	if err != nil {
		return map[string]any{
			"ok":    false,
			"error": err.Error(),
		}
	}
	defaultMode := snap.DefaultProxyID
	if defaultMode == "" {
		defaultMode = clientproxy.ModeDirect
	}
	return map[string]any{
		"ok":                 true,
		"profile_count":      len(snap.Profiles),
		"card_binding_count": len(snap.CardBindings),
		"default_is_direct":  defaultMode == clientproxy.ModeDirect,
	}
}
