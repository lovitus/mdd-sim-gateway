//go:build gui && windows

package main

import (
	"bytes"
	"fmt"
	"os/user"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"golang.org/x/sys/windows"
)

func (ws *windowsDesktopWorkspace) initServiceAccessWidgets() {
	ws.svcAccessStatusLbl = guiLabel("正在检查普通桌面用户免提权授权状态…", false)
	ws.svcAccessActionBox = container.NewHBox()
}

func (ws *windowsDesktopWorkspace) buildServiceAccessSection() fyne.CanvasObject {
	return container.NewVBox(
		guiLabel("普通桌面账户免提权管理授权（Windows Service Named Pipe）", true),
		guiLabel("向指定普通 Windows 桌面用户授予本机服务管道访问权限后，该账户日常打开 MDD Agent GUI 无需 UAC 提权即可管理连接与本机读卡器/eSIM。", false),
		ws.svcAccessStatusLbl,
		ws.svcAccessActionBox,
	)
}

func (ws *windowsDesktopWorkspace) renderServiceAccessSection() {
	if ws == nil || ws.svcAccessStatusLbl == nil || ws.svcAccessActionBox == nil {
		return
	}
	elevated := windows.GetCurrentProcessToken().IsElevated()
	_, svcErr := installedManagementService()
	grant, grantErr := readManagementGrant()

	if svcErr != nil {
		ws.svcAccessStatusLbl.SetText("未检测到已安装的 MDDAgent Windows 服务（当前处于独立模式或未安装服务）。")
		ws.svcAccessActionBox.Objects = nil
		ws.svcAccessActionBox.Refresh()
		return
	}

	var statusParts []string
	if grantErr == nil {
		acctLabel := grant.OperatorSID
		if sid, err := windows.StringToSid(grant.OperatorSID); err == nil {
			if acct, dom, _, lErr := sid.LookupAccount(""); lErr == nil && acct != "" {
				if dom != "" {
					acctLabel = fmt.Sprintf(`%s\%s (%s)`, dom, acct, grant.OperatorSID)
				} else {
					acctLabel = fmt.Sprintf("%s (%s)", acct, grant.OperatorSID)
				}
			}
		}
		statusParts = append(statusParts,
			fmt.Sprintf("已授权账户：%s", acctLabel),
			fmt.Sprintf("连接配置权限：%t · 本机硬件/eSIM 控制权限：%t", grant.allowsConnectionAuthority(), grant.allowsHardwareControl()),
		)
	} else {
		statusParts = append(statusParts, "当前未配置普通桌面账户免提权授权（普通账户启动时仅可登录远程 Core，本机服务管道需管理员提权）。")
	}
	if !elevated {
		statusParts = append(statusParts, "当前进程未提权：如需修改授权，请以管理员身份运行一次 MDD Agent 后在此配置。")
	}
	ws.svcAccessStatusLbl.SetText(strings.Join(statusParts, "\n"))

	objs := []fyne.CanvasObject{}
	if elevated {
		grantBtn := widget.NewButtonWithIcon("配置普通账户免提权授权", theme.AccountIcon(), ws.showServiceAccessGrantModal)
		grantBtn.Importance = widget.HighImportance
		objs = append(objs, grantBtn)
		if grantErr == nil {
			revokeBtn := widget.NewButtonWithIcon("撤销授权", theme.DeleteIcon(), ws.confirmRevokeServiceAccess)
			revokeBtn.Importance = widget.DangerImportance
			objs = append(objs, revokeBtn)
		}
	}
	ws.svcAccessActionBox.Objects = objs
	ws.svcAccessActionBox.Refresh()
}

func resolveOrdinaryUserSID(input string) (string, string, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", "", fmt.Errorf("请输入 Windows 用户名或用户 SID")
	}
	if strings.HasPrefix(strings.ToUpper(trimmed), "S-1-") {
		sid, err := windows.StringToSid(trimmed)
		if err != nil {
			return "", "", fmt.Errorf("无效的 SID：%w", err)
		}
		acct, dom, kind, err := sid.LookupAccount("")
		if err != nil || kind != windows.SidTypeUser {
			return "", "", fmt.Errorf("SID 必须指向单个有效的 Windows 用户账户")
		}
		if trustedManagementSID(sid) {
			return "", "", fmt.Errorf("不能使用内置系统/管理员组 SID")
		}
		label := acct
		if dom != "" {
			label = dom + `\` + acct
		}
		return sid.String(), label, nil
	}
	sid, domain, kind, err := windows.LookupSID("", trimmed)
	if err != nil || kind != windows.SidTypeUser {
		return "", "", fmt.Errorf("无法解析 Windows 用户 %q：%v", trimmed, err)
	}
	if trustedManagementSID(sid) {
		return "", "", fmt.Errorf("不能授权内置系统/管理员组账户")
	}
	label := trimmed
	if domain != "" && !strings.Contains(trimmed, `\`) {
		label = domain + `\` + trimmed
	}
	return sid.String(), label, nil
}

func (ws *windowsDesktopWorkspace) showServiceAccessGrantModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	defaultAccount := ""
	if cur, err := user.Current(); err == nil && cur != nil {
		defaultAccount = cur.Username
	}
	acctEntry := widget.NewEntry()
	acctEntry.SetText(defaultAccount)
	acctEntry.SetPlaceHolder(`Windows 用户名 (如 fanli 或 HOST\fanli) 或 S-1-5-21-...`)

	connChk := widget.NewCheck("授予连接配置权限（修改 Core 地址与接入配置）", nil)
	connChk.SetChecked(true)
	hwChk := widget.NewCheck("授予本机硬件/VoWiFi/eSIM 控制权限（切换读卡器共享/独占、本机 eSIM、USB/IP 释放）", nil)
	hwChk.SetChecked(true)
	statusLbl := guiLabel("", false)

	var d dialog.Dialog
	cancelBtn := widget.NewButton("取消", func() {
		if d != nil {
			d.Hide()
		}
	})
	applyBtn := widget.NewButtonWithIcon("保存授权", theme.ConfirmIcon(), func() {
		if !connChk.Checked && !hwChk.Checked {
			statusLbl.SetText("请至少勾选一项权限")
			return
		}
		sidStr, acctLabel, err := resolveOrdinaryUserSID(acctEntry.Text)
		if err != nil {
			statusLbl.SetText(err.Error())
			return
		}
		args := []string{"-operator-sid", sidStr}
		if connChk.Checked {
			args = append(args, "-confirm-connection-authority")
		}
		if hwChk.Checked {
			args = append(args, "-confirm-hardware-control")
		}
		var out bytes.Buffer
		if err := runServiceAccess(args, &out); err != nil {
			statusLbl.SetText("写入授权失败：" + err.Error())
			return
		}
		ws.renderServiceAccessSection()
		if d != nil {
			d.Hide()
		}
		dialog.ShowInformation("免提权授权已保存", fmt.Sprintf("已为桌面用户 %s (%s) 授予所选本机服务管理权限。", acctLabel, sidStr), ws.ctrl.window)
	})
	applyBtn.Importance = widget.HighImportance

	content := container.NewVBox(
		guiLabel("为指定普通桌面账户授予本机服务 Named Pipe 管理权限（仅限单个用户 SID，不放宽全局 ACL）：", false),
		widget.NewForm(widget.NewFormItem("目标桌面账户", acctEntry)),
		connChk,
		hwChk,
		statusLbl,
		widget.NewSeparator(),
		container.NewHBox(layout.NewSpacer(), cancelBtn, applyBtn),
	)
	d = dialog.NewCustomWithoutButtons("配置普通桌面账户免提权授权", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(560, 340))
	d.Show()
}

func (ws *windowsDesktopWorkspace) confirmRevokeServiceAccess() {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	dialog.ShowConfirm("撤销普通桌面账户授权", "确认立即撤销普通桌面用户的本机服务 Named Pipe 访问授权吗？（不会停止后台服务，不影响已登录的远程 Core 会话）", func(confirmed bool) {
		if !confirmed {
			return
		}
		var out bytes.Buffer
		if err := runServiceAccess([]string{"-revoke"}, &out); err != nil {
			dialog.ShowError(err, ws.ctrl.window)
			return
		}
		ws.renderServiceAccessSection()
	}, ws.ctrl.window)
}
