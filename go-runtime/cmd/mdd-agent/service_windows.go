//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kardianos/service"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawusb"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/redactedlog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/windowsdataguard"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func supervisedRestartAvailable(hostMode string) bool {
	if hostMode != "service" {
		return false
	}
	serviceMode, err := svc.IsWindowsService()
	return err == nil && serviceMode
}

const (
	windowsServiceName       = "MDDAgent"
	windowsRawDriverService  = "VBoxUSBMon"
	windowsRecoveryResetSecs = 24 * 60 * 60
	machineWideSimOwnerMutex = `Global\MDDAgentLocalSimOwner`
)

// acquireMachineWideSimOwnerMutex acquires the machine-wide kernel mutex that
// enforces single-owner PC/SC SIM ownership across Windows sessions and between
// the MDDAgent Windows Service and Local-Only standalone GUI mode (H13).
// It never falls back to a session-local Local\ mutex and fails closed on
// ERROR_ALREADY_EXISTS or ERROR_ACCESS_DENIED.
func acquireMachineWideSimOwnerMutex() (windows.Handle, error) {
	ptr, err := windows.UTF16PtrFromString(machineWideSimOwnerMutex)
	if err != nil {
		return 0, fmt.Errorf("encode machine-wide SIM owner mutex name: %w", err)
	}
	h, err := windows.CreateMutex(nil, false, ptr)
	if err != nil {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return 0, errors.New("另一个 MDD Agent 服务或独立本机模式实例正在占用本机读卡器")
		}
		return 0, fmt.Errorf("无法获取全局本机读卡器互斥锁 (%s)：%w", machineWideSimOwnerMutex, err)
	}
	return h, nil
}

type windowsServiceProgram struct {
	settings      config
	host          *managedHost
	management    io.Closer
	simOwnerMutex windows.Handle
}

func (program *windowsServiceProgram) Start(current service.Service) error {
	if program.settings.Agent.RawUSBSource {
		if err := requireWindowsRawSourceServiceDependency(); err != nil {
			return err
		}
	}
	simMutex, err := acquireMachineWideSimOwnerMutex()
	if err != nil {
		return fmt.Errorf("acquire machine-wide SIM owner lock: %w", err)
	}
	program.simOwnerMutex = simMutex
	releaseMutex := func() {
		if program.simOwnerMutex != 0 {
			_ = windows.CloseHandle(program.simOwnerMutex)
			program.simOwnerMutex = 0
		}
	}
	worker, err := buildWorker(program.settings, "service")
	if err != nil {
		releaseMutex()
		return err
	}
	logger, loggerErr := current.Logger(nil)
	if loggerErr != nil {
		log.SetOutput(io.MultiWriter(os.Stderr, redactedlog.Default()))
		log.Printf("mdd-agent service logger: %v", loggerErr)
	} else if logger != nil {
		// A Windows service has no inherited console. Route the existing bounded
		// Agent diagnostics into both the service logger and the bounded in-memory
		// redacted log ring so operators can export diagnostics safely.
		log.SetOutput(io.MultiWriter(windowsServiceLogWriter{logger: logger}, redactedlog.Default()))
	} else {
		log.SetOutput(io.MultiWriter(os.Stderr, redactedlog.Default()))
	}
	ready := make(chan struct{})
	host, err := newManagedHost(func(ctx context.Context) error {
		return runHostWithReady(ctx, program.settings, worker, func(context.Context, *agentcontrol.Controller) { close(ready) })
	}, func(runErr error) {
		if !program.host.readyAccepted() {
			return
		}
		handleWindowsServiceUnexpectedExit(runErr, logger, os.Exit)
	})
	if err != nil {
		releaseMutex()
		return err
	}
	program.host = host
	if err := program.host.start(); err != nil {
		releaseMutex()
		return err
	}
	if err := program.host.waitReady(ready, 5*time.Second); err != nil {
		stopErr := program.host.stop(serviceStopTimeout(program.settings))
		releaseMutex()
		return errors.Join(err, stopErr)
	}
	program.management, err = startLocalManagement(context.Background(), program.settings)
	if err != nil {
		// Management failure must not release hardware ownership or isolation.
		log.Printf("mdd-agent local management unavailable: %v", err)
	}
	return nil
}

func handleWindowsServiceUnexpectedExit(runErr error, logger service.Logger, exit func(int)) {
	if runErr == nil {
		runErr = errors.New("MDD Agent host exited unexpectedly")
	}
	if logger != nil {
		_ = logger.Errorf("MDD Agent host stopped unexpectedly: %v", runErr)
	} else {
		log.Printf("mdd-agent host stopped unexpectedly: %v", runErr)
	}
	exit(1)
}

type windowsServiceLogWriter struct{ logger service.Logger }

func (writer windowsServiceLogWriter) Write(payload []byte) (int, error) {
	message := strings.TrimSpace(strings.ToValidUTF8(string(payload), "?"))
	if message == "" || writer.logger == nil {
		return len(payload), nil
	}
	_ = writer.logger.Info(message)
	return len(payload), nil
}

func (program *windowsServiceProgram) Stop(service.Service) error {
	if program.management != nil {
		_ = program.management.Close()
	}
	var stopErr error
	if program.host != nil {
		stopErr = program.host.stop(serviceStopTimeout(program.settings))
	}
	if program.simOwnerMutex != 0 {
		_ = windows.CloseHandle(program.simOwnerMutex)
		program.simOwnerMutex = 0
	}
	return stopErr
}

type windowsServiceSnapshot struct {
	Name      string `json:"name"`
	Platform  string `json:"platform"`
	Installed bool   `json:"installed"`
	State     string `json:"state"`
}

func runOSService(command, configPath string, settings config, output io.Writer) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	return runOSServiceWithExecutable(command, configPath, executable, settings, output)
}

func runOSServiceWithExecutable(command, configPath, executable string, settings config, output io.Writer) error {
	if !filepath.IsAbs(executable) {
		return errors.New("Windows service executable path must be absolute")
	}
	program := &windowsServiceProgram{settings: settings}
	var dependencies []string
	if settings.Agent.RawUSBSource {
		// The signed VBoxUSB driver owns the persistent PnP binding. The usbipd
		// user-mode TCP server is deliberately disabled and is not a runtime
		// dependency; MDD opens the forced device directly through VBoxUSBMon.
		dependencies = []string{windowsRawDriverService}
	}
	if command == "service-install" && settings.Agent.RawUSBSource {
		if err := rawusb.BeginWindowsPersistentSource(filepath.Dir(executable)); err != nil {
			return err
		}
		if err := prepareWindowsPersistentRawSource(filepath.Dir(executable)); err != nil {
			return err
		}
	}
	current, err := service.New(program, windowsServiceConfig(executable, configPath, dependencies))
	if err != nil {
		return err
	}
	switch command {
	case "service":
		return current.Run()
	case "service-install", "service-uninstall", "service-start", "service-stop", "service-restart":
		if command == "service-uninstall" {
			status, statusErr := current.Status()
			if statusErr != nil && !errors.Is(statusErr, service.ErrNotInstalled) {
				return statusErr
			}
			if status == service.StatusRunning {
				return errors.New("stop the MDD Agent service before uninstalling it")
			}
		}
		operation := command[len("service-"):]
		if err := service.Control(current, operation); err != nil {
			return err
		}
		if command == "service-install" {
			if err := configureWindowsServiceRecovery(); err != nil {
				uninstallErr := service.Control(current, "uninstall")
				return errors.Join(err, uninstallErr)
			}
		}
		return writeWindowsServiceStatus(current, output)
	case "service-status":
		return writeWindowsServiceStatus(current, output)
	default:
		return fmt.Errorf("unsupported service command %q", command)
	}
}

func prepareWindowsPersistentRawSource(packageDirectory string) error {
	guard, err := windowsdataguard.New()
	if err != nil {
		return fmt.Errorf("install persistent Windows data guard: %w", err)
	}
	if err := guard.Close(); err != nil {
		return fmt.Errorf("persist Windows data guard: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := rawusb.PrepareWindowsPersistentSource(ctx, packageDirectory); err != nil {
		return fmt.Errorf("secure usbipd driver installation: %w", err)
	}
	return nil
}

func windowsServiceConfig(executable, configPath string, dependencies []string) *service.Config {
	return &service.Config{
		Name:         windowsServiceName,
		DisplayName:  "MDD Agent",
		Description:  "MDD modem and smart card Agent",
		Executable:   executable,
		Arguments:    []string{"service", "-config", configPath},
		Dependencies: dependencies,
		Option: service.KeyValue{
			service.StartType:              service.ServiceStartAutomatic,
			service.OnFailure:              service.OnFailureRestart,
			service.OnFailureDelayDuration: "5s",
			service.OnFailureResetPeriod:   windowsRecoveryResetSecs,
		},
	}
}

func configureWindowsServiceRecovery() error {
	manager, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("open Windows service manager: %w", err)
	}
	defer manager.Disconnect()
	current, err := manager.OpenService(windowsServiceName)
	if err != nil {
		return fmt.Errorf("open installed MDD Agent service: %w", err)
	}
	defer current.Close()
	actions := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 15 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}
	if err := current.SetRecoveryActions(actions, windowsRecoveryResetSecs); err != nil {
		return fmt.Errorf("configure MDD Agent recovery actions: %w", err)
	}
	if err := current.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("configure MDD Agent non-crash recovery: %w", err)
	}
	return nil
}

func writeWindowsServiceStatus(current service.Service, output io.Writer) error {
	// The library's Status also requests start/stop rights. A read-only caller
	// must not need control rights just to display the installed service state.
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return err
	}
	defer windows.CloseServiceHandle(manager)
	name, err := windows.UTF16PtrFromString(windowsServiceName)
	if err != nil {
		return err
	}
	handle, err := windows.OpenService(manager, name, windows.SERVICE_QUERY_STATUS)
	snapshot := windowsServiceSnapshot{Name: windowsServiceName, Platform: current.Platform(), Installed: true, State: "unknown"}
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		snapshot.Installed = false
		snapshot.State = "not_installed"
		return json.NewEncoder(output).Encode(snapshot)
	}
	if err != nil {
		return err
	}
	installed := &mgr.Service{Name: windowsServiceName, Handle: handle}
	defer installed.Close()
	status, err := installed.Query()
	if err != nil {
		return err
	}
	switch status.State {
	case svc.StartPending, svc.Running:
		snapshot.State = "running"
	case svc.PausePending, svc.Paused, svc.ContinuePending, svc.StopPending, svc.Stopped:
		snapshot.State = "stopped"
	default:
		return fmt.Errorf("unknown status %v", status)
	}
	return json.NewEncoder(output).Encode(snapshot)
}
