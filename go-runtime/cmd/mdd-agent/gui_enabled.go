//go:build gui && (darwin || windows)

package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/redactedlog"
)

//go:embed assets/mdd-agent.svg
var guiIcon []byte

type guiController struct {
	app               fyne.App
	settings          config
	configPath        string
	window            fyne.Window
	summary           *widget.Label
	connection        *widget.Label
	service           *widget.Label
	details           *widget.Entry
	ctx               context.Context
	refresh           chan struct{}
	lastRender        string
	devices           *fyne.Container
	rawModes          *fyne.Container
	savedInfo         *widget.Label
	savedStatus       *widget.Label
	actionStatus      *widget.Label
	diagnosticText    string
	actionButtons     []*widget.Button
	actionBusy        bool
	observed          *agentcontrol.Snapshot
	owner             *guiRuntimeOwner
	serviceClient     guiServiceClient
	runningInfo       *widget.Label
	desktopHooks      desktopViewHooks
	buildVersion      string
	versionSkewBanner *widget.Label
	lastSnapshotValue map[string]any
}

type guiServiceClient interface {
	request(context.Context, *localManagementEdit) (localManagementState, error)
}

var fyneTestUIMu sync.Mutex

func doFyneUI(fn func()) {
	fyne.Do(func() {
		fyneTestUIMu.Lock()
		defer fyneTestUIMu.Unlock()
		fn()
	})
}

type guiHostResult struct {
	host *managedHost
	err  error
}

func defaultLaunchCommand() string { return "gui" }

var installGUILogOnce sync.Once

func installGUILogCapture() {
	installGUILogOnce.Do(func() {
		prev := log.Writer()
		if prev == nil {
			prev = os.Stderr
		}
		log.SetOutput(io.MultiWriter(prev, redactedlog.Default()))
	})
}

func runGUI(settings config, configPath string) error {
	return runGUIWithOptions(settings, configPath, guiLaunchOptions{})
}

func runGUIWithOptions(settings config, configPath string, opts guiLaunchOptions) error {
	installGUILogCapture()
	lockScope, _ := explicitOrEnvironmentPath(configPath)
	if lockScope == "" {
		if resolved, err := resolveConfigPath("", nil); err == nil && resolved != "" {
			lockScope = resolved
		}
	}
	instanceLock, lockErr := acquireGUIInstanceLock(lockScope)
	if lockErr != nil {
		if errors.Is(lockErr, errGUIAlreadyRunning) {
			if !notifyExistingGUIInstance(opts) {
				showGUIAlreadyRunningNotice("MDD Agent GUI 已在运行中，请检查系统托盘或已打开窗口。")
			}
			return nil
		}
		log.Printf("mdd-agent gui instance lock skipped: %v", lockErr)
	}
	if instanceLock != nil {
		defer instanceLock.Close()
	}
	return runPlatformGUI(settings, configPath, opts)
}

func runFyneGUI(settings config, configPath string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	application := app.NewWithID("com.mdd.agent")
	application.Settings().SetTheme(agentTheme{Theme: theme.DefaultTheme()})
	icon := fyne.NewStaticResource("mdd-agent.svg", guiIcon)
	application.SetIcon(icon)
	window := application.NewWindow("MDD Agent")
	window.SetIcon(icon)
	if runtime.GOOS == "windows" {
		window.Resize(fyne.NewSize(1120, 760))
	} else {
		window.Resize(fyne.NewSize(820, 640))
	}
	hostResult := make(chan guiHostResult, 1)
	started := false
	start := func(ready config, path string, serviceClient guiServiceClient) {
		if started || ctx.Err() != nil {
			return
		}
		started = true
		settings, configPath = ready, path
		controller := &guiController{
			app: application, settings: settings, configPath: configPath, window: window,
			ctx: ctx, refresh: make(chan struct{}, 1),
			serviceClient: serviceClient,
		}
		window.SetContent(controller.content())
		if controller.desktopHooks != nil {
			controller.desktopHooks.startBackground()
		}
		window.SetCloseIntercept(window.Hide)
		var quitOnce sync.Once
		quit := func() {
			quitOnce.Do(func() {
				if controller.desktopHooks != nil {
					controller.desktopHooks.onClosed()
				}
				cancel()
				application.Quit()
			})
		}
		if desk, ok := application.(desktop.App); ok {
			quitLabel := "退出 GUI（Agent 服务继续运行）"
			if runtime.GOOS == "darwin" {
				quitLabel = "退出 MDD Agent"
			}
			desk.SetSystemTrayIcon(icon)
			desk.SetSystemTrayWindow(window)
			desk.SetSystemTrayMenu(fyne.NewMenu("MDD Agent",
				fyne.NewMenuItem("打开 MDD Agent", window.Show),
				fyne.NewMenuItem("刷新", controller.requestRefresh),
				fyne.NewMenuItemSeparator(),
				fyne.NewMenuItem(quitLabel, quit),
			))
		}
		if runtime.GOOS == "darwin" {
			go func() {
				host, owner, err := startGUIHost(settings)
				if ctx.Err() != nil && host != nil {
					_ = host.stop(serviceStopTimeout(settings))
					host = nil
				}
				hostResult <- guiHostResult{host: host, err: err}
				doFyneUI(func() {
					if ctx.Err() == nil {
						controller.owner = owner
					}
				})
				if err != nil && ctx.Err() == nil {
					doFyneUI(func() {
						if ctx.Err() == nil {
							dialog.ShowError(err, window)
						}
					})
				}
				controller.requestRefresh()
			}()
		}
		go controller.refreshLoop()
		controller.requestRefresh()
	}
	window.SetCloseIntercept(func() { cancel(); application.Quit() })
	application.Lifecycle().SetOnStarted(func() {
		fyne.Do(func() {
			if showInstalledServiceGUI(ctx, window, configPath, start) {
				return
			}
			showGUISetup(ctx, window, configPath, func(ready config, path string) { start(ready, path, nil) })
		})
	})
	window.ShowAndRun()
	cancel()
	if runtime.GOOS == "darwin" && started {
		select {
		case result := <-hostResult:
			if result.host != nil {
				return result.host.stop(serviceStopTimeout(settings))
			}
			return result.err
		case <-time.After(serviceStopTimeout(settings) + 6*time.Second):
			return errors.New("Agent startup did not finish before GUI shutdown")
		}
	}
	return nil
}

func startGUIHost(settings config) (*managedHost, *guiRuntimeOwner, error) {
	worker, err := buildWorker(settings, "gui")
	if err != nil {
		return nil, nil, err
	}
	ready := make(chan struct{})
	var owner *guiRuntimeOwner
	host, err := newManagedHost(func(ctx context.Context) error {
		return runHostWithReady(ctx, settings, worker, func(lifetime context.Context, current *agentcontrol.Controller) {
			owner = &guiRuntimeOwner{lifetime: lifetime, runtime: current}
			close(ready)
		})
	}, nil)
	if err != nil {
		return nil, nil, err
	}
	if err := host.start(); err != nil {
		return nil, nil, err
	}
	if err := host.waitReady(ready, 5*time.Second); err != nil {
		return nil, nil, fmt.Errorf("another Agent host is already running or local control could not start: %w",
			errors.Join(err, host.stop(time.Second)))
	}
	return host, owner, nil
}

func (controller *guiController) buttons() fyne.CanvasObject {
	if controller.serviceClient != nil {
		return guiLabel("服务由系统独立运行。在线生效请打开当前网关，在 Agent 主机页执行受控重启；离线或迁移至其他 Core 需管理员确认维护和占用。", false)
	}
	if runtime.GOOS == "windows" {
		stop := controller.actionButton("停止服务", theme.MediaStopIcon(), func() { controller.serviceAction("stop") })
		remove := controller.actionButton("卸载服务", theme.DeleteIcon(), func() { controller.serviceAction("uninstall") })
		remove.Importance = widget.DangerImportance
		return container.NewVBox(
			guiLabel("Windows 服务独立运行；退出此窗口不会停止服务。", false),
			container.NewGridWithColumns(2,
				controller.actionButton("安装服务", theme.DownloadIcon(), func() { controller.serviceAction("install") }),
				controller.actionButton("启动服务", theme.MediaPlayIcon(), func() { controller.serviceAction("start") }), stop, remove,
			),
			controller.actionButton("Modem 模式", theme.SettingsIcon(), controller.showRawModeDialog),
		)
	}
	return container.NewVBox(
		guiLabel("关闭窗口仅隐藏；退出 MDD Agent 会停止本进程。硬件启停不重新加载配置。", false),
		container.NewGridWithColumns(2,
			controller.actionButton("启动硬件", theme.MediaPlayIcon(), func() { controller.runtimeAction("start") }),
			controller.actionButton("停止硬件", theme.MediaStopIcon(), func() { controller.runtimeAction("stop") }),
		),
	)
}

func (controller *guiController) requestRefresh() {
	select {
	case controller.refresh <- struct{}{}:
	default:
	}
}

func (controller *guiController) refreshLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-controller.ctx.Done():
			return
		case <-ticker.C:
			controller.loadSnapshot()
		case <-controller.refresh:
			controller.loadSnapshot()
		}
	}
}

func (controller *guiController) loadSnapshot() {
	if controller.serviceClient != nil {
		state, err := controller.serviceClient.request(controller.ctx, nil)
		if controller.ctx.Err() != nil {
			return
		}
		value := map[string]any{}
		if err != nil {
			value["saved_config_error"] = true
			value["raw_modes_error"] = true
		} else {
			value["managed_state"] = state
			value["service"] = map[string]any{"state": "running", "installed": true}
			value["saved_config"] = guiSavedConfig{Text: guiSavedConnection(state.Saved.guiConfig(), state.Running.guiConfig()).Text, Changed: !state.Loaded}
			if state.Runtime != nil {
				value["runtime"] = *state.Runtime
			}
			if state.Topology != nil {
				value["topology"] = *state.Topology
			}
			if state.RawModes != nil {
				modes := rawcapture.Snapshot{Desired: state.RawModes.Desired, ModeSelections: state.RawModes.ModeSelections}
				for _, capture := range state.RawModes.Captures {
					modes.Captures = append(modes.Captures, rawcapture.Record{Pair: capture.Pair, Stage: capture.Stage})
				}
				value["raw_modes"] = modes
			} else {
				value["raw_modes_error"] = true
			}
		}
		payload, _ := json.MarshalIndent(value, "", "  ")
		summary := guiSummary(value)
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		rendered := summary + "\x00" + errText + "\x00" + string(payload)
		if rendered == controller.lastRender {
			return
		}
		controller.lastRender = rendered
		doFyneUI(func() {
			if controller.ctx.Err() != nil {
				return
			}
			if err != nil {
				controller.runningInfo.SetText("当前运行连接：未确认；本机管理读回失败。")
				controller.actionStatus.SetText(err.Error())
			} else {
				controller.settings = state.Running.guiConfig()
			}
			controller.renderSnapshot(value)
		})
		return
	}
	value := map[string]any{}
	if saved, err := readConnectionEdit(controller.configPath); err != nil {
		value["saved_config_error"] = true
	} else {
		value["saved_config"] = guiSavedConnection(saved.settings, controller.settings)
	}
	if runtime.GOOS == "windows" {
		var output bytes.Buffer
		if err := controller.runWindowsService("service-status", &output); err != nil {
			value["service_error"] = err.Error()
		} else {
			var status any
			if err := json.Unmarshal(output.Bytes(), &status); err != nil {
				value["service_error"] = err.Error()
			} else {
				value["service"] = status
			}
		}
	}
	var output bytes.Buffer
	if err := runClientContext(controller.ctx, "status", controller.settings, &output); err != nil {
		value["runtime_error"] = err.Error()
	} else {
		var snapshot agentcontrol.Snapshot
		if err := json.Unmarshal(output.Bytes(), &snapshot); err != nil {
			value["runtime_error"] = err.Error()
		} else {
			value["runtime"] = snapshot
		}
	}
	if runtime.GOOS == "windows" {
		output.Reset()
		if err := runRawModeClientContext(controller.ctx, "raw-modes", nil, controller.settings, &output); err != nil {
			value["raw_modes_error"] = err.Error()
		} else {
			var modes rawcapture.Snapshot
			if err := json.Unmarshal(output.Bytes(), &modes); err != nil {
				value["raw_modes_error"] = err.Error()
			} else {
				value["raw_modes"] = modes
			}
		}
	}
	output.Reset()
	if err := runClientContext(controller.ctx, "topology", controller.settings, &output); err != nil {
		value["topology_error"] = err.Error()
	} else {
		var topology agentlink.TopologySnapshot
		if err := json.Unmarshal(output.Bytes(), &topology); err != nil {
			value["topology_error"] = err.Error()
		} else {
			value["topology"] = topology
		}
	}
	payload, _ := json.MarshalIndent(value, "", "  ")
	summary := guiSummary(value)
	if controller.ctx.Err() != nil {
		return
	}
	if rendered := summary + "\x00" + string(payload); rendered == controller.lastRender {
		return
	} else {
		controller.lastRender = rendered
	}
	doFyneUI(func() {
		if controller.ctx.Err() != nil {
			return
		}
		controller.observed = nil
		if snapshot, ok := value["runtime"].(agentcontrol.Snapshot); ok {
			controller.observed = &snapshot
		}
		controller.renderSnapshot(value)
	})
}

func (controller *guiController) showRawModeDialog() {
	if !controller.reserveAction() {
		return
	}
	equipment := widget.NewEntry()
	equipment.SetPlaceHolder("IMEI / equipment ID")
	iccid := widget.NewEntry()
	iccid.SetPlaceHolder("ICCID")
	mode := widget.NewSelect([]string{"raw", "adapted"}, nil)
	mode.SetSelected("raw")
	dialog.ShowForm("持久 Modem 模式", "应用", "取消", []*widget.FormItem{
		widget.NewFormItem("Equipment ID", equipment),
		widget.NewFormItem("ICCID", iccid),
		widget.NewFormItem("模式", mode),
	}, func(confirmed bool) {
		if !confirmed {
			controller.releaseAction()
			return
		}
		equipmentID, cardID, selectedMode := equipment.Text, iccid.Text, mode.Selected
		controller.background(func(context.Context) error {
			return checkGUIServiceTarget(controller.configPath, false)
		}, func(ctx context.Context) error {
			return runRawModeClientContext(ctx, "raw-mode", []string{equipmentID, cardID, selectedMode},
				controller.settings, &bytes.Buffer{})
		})
	}, controller.window)
}

func guiSummary(value map[string]any) string {
	serviceState := ""
	if serviceValue, ok := value["service"].(map[string]any); ok {
		serviceState, _ = serviceValue["state"].(string)
	}
	runtimeState := "unavailable"
	if snapshot, ok := value["runtime"].(agentcontrol.Snapshot); ok {
		runtimeState = string(snapshot.State)
	}
	readerState := "unavailable"
	modemState := "unavailable"
	if topology, ok := value["topology"].(agentlink.TopologySnapshot); ok {
		readerState = string(topology.ReaderCondition)
		modemState = string(topology.ModemCondition)
	}
	if serviceState != "" {
		return fmt.Sprintf("服务：%s    运行时：%s    PC/SC：%s    Modem：%s", serviceState, runtimeState, readerState, modemState)
	}
	return fmt.Sprintf("运行时：%s    PC/SC：%s    Modem：%s", runtimeState, readerState, modemState)
}

func (controller *guiController) serviceAction(action string) {
	label := map[string]string{"install": "安装服务", "start": "启动服务", "stop": "停止服务", "uninstall": "卸载服务"}[action]
	if label == "" {
		return
	}
	controller.confirmAction("确认服务操作", label+"\n配置："+controller.configPath+"\n停止服务会中断此 Agent 的业务。卸载仅移除已停止的服务，不删除配置或隔离保护。", func(context.Context) error {
		return checkGUIServiceTarget(controller.configPath, action == "install")
	}, func(ctx context.Context) error {
		var output bytes.Buffer
		return controller.runWindowsServiceContext(ctx, "service-"+action, &output)
	})
}

func (controller *guiController) runWindowsService(command string, output *bytes.Buffer) error {
	return controller.runWindowsServiceContext(controller.ctx, command, output)
}

func (controller *guiController) runWindowsServiceContext(ctx context.Context, command string, output *bytes.Buffer) error {
	current, err := os.Executable()
	if err != nil {
		return err
	}
	serviceExecutable := filepath.Join(filepath.Dir(current), "mdd-agent.exe")
	info, err := os.Stat(serviceExecutable)
	if err != nil {
		return fmt.Errorf("locate the packaged service/CLI executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("packaged service/CLI executable is not a regular file")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return runOSServiceWithExecutable(command, controller.configPath, serviceExecutable, controller.settings, output)
}

func (controller *guiController) runtimeAction(action string) {
	label := map[string]string{"start": "启动硬件", "stop": "停止硬件"}[action]
	if label == "" {
		return
	}
	if controller.observed == nil {
		dialog.ShowError(errors.New("请先读取本地运行状态"), controller.window)
		return
	}
	owner := controller.owner
	if owner == nil || owner.lifetime.Err() != nil {
		dialog.ShowError(errors.New("此窗口未持有运行中的宿主；不会接管其他 Agent 进程"), controller.window)
		return
	}
	observed := *controller.observed
	controller.confirmAction("确认硬件操作", label+"\n此操作只影响当前宿主；停止会中断其读卡器和 Modem 业务，不会重新加载磁盘配置。", nil, func(ctx context.Context) error {
		return owner.apply(ctx, observed, action)
	})
}

func runGUIAction(ctx context.Context, preflight, operation func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if preflight != nil {
		if err := preflight(ctx); err != nil {
			return err
		}
	}
	// SCM reads cannot be interrupted. Cancellation still prevents dispatch
	// after such a read; it does not claim rollback of an already sent action.
	if err := ctx.Err(); err != nil {
		return err
	}
	return operation(ctx)
}

func (controller *guiController) background(preflight, operation func(context.Context) error) {
	go func() {
		if controller.ctx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(controller.ctx, time.Duration(controller.settings.OperationTimeoutSeconds)*time.Second)
		defer cancel()
		err := runGUIAction(ctx, preflight, operation)
		doFyneUI(func() {
			if controller.ctx.Err() != nil {
				return
			}
			controller.releaseAction()
			if err != nil {
				controller.actionStatus.SetText("操作未确认完成；未自动重试")
				dialog.ShowError(err, controller.window)
			} else {
				controller.actionStatus.SetText("操作已返回；正在读取当前状态")
			}
		})
		controller.requestRefresh()
	}()
}

func (controller *guiController) actionButton(label string, icon fyne.Resource, action func()) *widget.Button {
	button := widget.NewButtonWithIcon(label, icon, action)
	controller.actionButtons = append(controller.actionButtons, button)
	return button
}

func (controller *guiController) reserveAction() bool {
	if controller.actionBusy || controller.ctx.Err() != nil {
		return false
	}
	controller.actionBusy = true
	for _, button := range controller.actionButtons {
		button.Disable()
	}
	return true
}

func (controller *guiController) releaseAction() {
	controller.actionBusy = false
	for _, button := range controller.actionButtons {
		button.Enable()
	}
}

func (controller *guiController) confirmAction(title, message string, preflight, operation func(context.Context) error) {
	if !controller.reserveAction() {
		return
	}
	dialog.ShowConfirm(title, message, func(confirmed bool) {
		if !confirmed || controller.ctx.Err() != nil {
			controller.releaseAction()
			return
		}
		controller.actionStatus.SetText("操作进行中")
		controller.background(preflight, operation)
	}, controller.window)
}
