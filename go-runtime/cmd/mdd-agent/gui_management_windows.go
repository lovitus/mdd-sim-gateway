//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

type guiBootstrapClient interface {
	bootstrap(context.Context) (localBootstrapResponse, error)
}

func (client *windowsManagementClient) bootstrap(ctx context.Context) (localBootstrapResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	statusCode, rawResp, err := doWindowsManagementPipeHTTP(ctx, client.installation, "GET", "/v1/local/bootstrap", nil, 1<<18)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return localBootstrapResponse{}, errors.New("本账户没有本机管理访问权限")
		}
		return localBootstrapResponse{}, err
	}
	if statusCode != 200 {
		return localBootstrapResponse{}, fmt.Errorf("local bootstrap failed (HTTP %d)", statusCode)
	}
	var out localBootstrapResponse
	if err := json.Unmarshal(rawResp, &out); err != nil {
		return localBootstrapResponse{}, err
	}
	return out, nil
}

type installedServiceGUIHooks struct {
	installedService func() (managementInstallation, error)
	newClient        func(managementInstallation) guiServiceClient
	isElevatedAdmin  func() bool
	checkTarget      func(string, bool) error
	loadConfig       func(string) (config, error)
	relaunchElevated func() error
}

func defaultInstalledServiceGUIHooks() installedServiceGUIHooks {
	return installedServiceGUIHooks{
		installedService: installedManagementService,
		newClient: func(installed managementInstallation) guiServiceClient {
			return &windowsManagementClient{installation: installed}
		},
		isElevatedAdmin:  isElevatedWindowsAdmin,
		checkTarget:      checkGUIServiceTarget,
		loadConfig:       loadConfig,
		relaunchElevated: relaunchGUIAsAdministrator,
	}
}

func isElevatedWindowsAdmin() bool {
	token := windows.GetCurrentProcessToken()
	if !token.IsElevated() {
		return false
	}
	user, err := token.GetTokenUser()
	if err != nil || user.User.Sid == nil {
		return false
	}
	if user.User.Sid.String() == "S-1-5-18" {
		return true
	}
	adminSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return false
	}
	for _, group := range groups.AllGroups() {
		if windows.EqualSid(group.Sid, adminSID) &&
			(group.Attributes&windows.SE_GROUP_ENABLED) != 0 &&
			(group.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY) == 0 {
			return true
		}
	}
	return false
}

func relaunchGUIAsAdministrator() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	verbPtr, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	exePtr, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		return err
	}
	var argsPtr *uint16
	if len(os.Args) > 1 {
		argsPtr, err = windows.UTF16PtrFromString(windows.ComposeCommandLine(os.Args[1:]))
		if err != nil {
			return err
		}
	}
	dirPtr, err := windows.UTF16PtrFromString(filepath.Dir(executable))
	if err != nil {
		return err
	}
	restoreLock := releaseActiveWindowsGUILock()
	if err := windows.ShellExecute(0, verbPtr, exePtr, argsPtr, dirPtr, windows.SW_SHOWNORMAL); err != nil {
		restoreLock()
		return err
	}
	return nil
}

func showInstalledServiceGUI(ctx context.Context, window fyne.Window, requested string, start func(config, string, guiServiceClient)) bool {
	return showInstalledServiceGUIWithHooks(ctx, window, requested, start, defaultInstalledServiceGUIHooks())
}

func showInstalledServiceGUIWithHooks(ctx context.Context, window fyne.Window, requested string, start func(config, string, guiServiceClient), hooks installedServiceGUIHooks) bool {
	path, pathErr := explicitOrEnvironmentPath(requested)
	if pathErr != nil {
		window.SetContent(container.NewPadded(guiStatus("指定配置路径无效；-config / MDD_AGENT_CONFIG 必须是绝对文件路径。未打开其他身份。", widget.WarningImportance)))
		return true
	}
	installed, err := hooks.installedService()
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return false
	}
	status := guiStatus("正在连接本机 Agent 服务", widget.WarningImportance)
	var refresh *widget.Button
	var elevate *widget.Button
	refresh = widget.NewButtonWithIcon("重新读取服务", theme.ViewRefreshIcon(), func() {
		showInstalledServiceGUIWithHooks(ctx, window, requested, start, hooks)
	})
	elevate = widget.NewButtonWithIcon("以管理员身份打开", theme.LoginIcon(), func() {
		elevate.Disable()
		if launchErr := hooks.relaunchElevated(); launchErr != nil {
			status.SetText("以管理员身份打开失败或已取消：" + launchErr.Error())
			elevate.Enable()
			return
		}
		if app := fyne.CurrentApp(); app != nil {
			app.Quit()
		} else {
			window.Close()
		}
	})
	elevate.Importance = widget.HighImportance
	elevate.Hide()
	window.SetContent(container.NewPadded(container.NewVBox(
		guiLabel("MDD Agent", true),
		status,
		container.NewHBox(refresh, elevate),
	)))
	if err != nil {
		status.SetText("无法确认原服务安装目标；请由管理员检查。没有读取秘密配置或创建新 Agent。")
		return true
	}
	if path != "" && !sameWindowsPath(path, installed.path) {
		status.SetText("指定配置与现有服务不一致；不会接管其他身份。请打开原安装的 Agent。")
		return true
	}
	if installed.state != svc.Running {
		status.SetText("原 Windows 服务尚未运行（SCM 状态 " + fmt.Sprint(installed.state) + "）；请由管理员按原维护流程启动。未新建身份或启动硬件。")
		return true
	}
	client := hooks.newClient(installed)
	refresh.Disable()
	go func() {
		state, reqErr := client.request(ctx, nil)
		if reqErr == nil {
			doFyneUI(func() {
				if ctx.Err() != nil {
					return
				}
				start(state.Running.guiConfig(), installed.path, client)
			})
			return
		}
		// H2: HardwareControl-only delegated operators (or Administrators connecting
		// when /v1/connection is not granted) bootstrap via /v1/local/bootstrap over
		// the Named Pipe without ever reading config.json or bypassing the pipe.
		if bc, ok := client.(guiBootstrapClient); ok && bc != nil {
			if boot, bootErr := bc.bootstrap(ctx); bootErr == nil && boot.PipeCapabilities.HardwareControl {
				var bootCfg config
				bootCfg.Agent.ID = boot.AgentID
				bootCfg.OperationTimeoutSeconds = 45
				doFyneUI(func() {
					if ctx.Err() != nil {
						return
					}
					start(bootCfg, installed.path, client)
				})
				return
			}
		}
		elevated := hooks.isElevatedAdmin()
		doFyneUI(func() {
			if ctx.Err() != nil {
				return
			}
			status.SetText("原服务正在运行；本机管理连接未成功。\n" + reqErr.Error())
			refresh.Enable()
			if !elevated {
				elevate.Show()
			}
		})
	}()
	return true
}
