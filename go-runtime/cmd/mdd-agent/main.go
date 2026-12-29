package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcall"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentconnection"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentdata"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentevents"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agenthealth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agenthost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentpin"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentrawusb"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsms"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/boltstore"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pcscmonitor"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/recovery"
)

const maximumAgentConfigBytes = 64 << 10

type config struct {
	configPath string
	Version    int `json:"version"`
	Agent      struct {
		ID                        string `json:"id"`
		InitialDefaultsEnrollment bool   `json:"initial_defaults_enrollment,omitempty"`
		ServerURL                 string `json:"server_url"`
		ServerToken               string `json:"server_token"`
		TLSFingerprint            string `json:"tls_sha256"`
		TLSMode                   string `json:"tls_mode,omitempty"`
		// advertise_host is retained for compatibility with legacy Shadow
		// configuration files; Go Agent routing uses the authenticated server
		// connection and never trusts this display-only value.
		AdvertiseHost  string            `json:"advertise_host,omitempty"`
		PINs           map[string]string `json:"pins"`
		PINRevisions   map[string]string `json:"pin_revisions,omitempty"`
		ModemEnabled   bool              `json:"modem_enabled"`
		ModemSIMAPDU   bool              `json:"modem_sim_apdu_enabled"`
		ModemBackend   string            `json:"modem_backend,omitempty"`
		ModemProfiles  json.RawMessage   `json:"modem_profiles,omitempty"`
		RawUSBSource   bool              `json:"raw_usb_source_enabled,omitempty"`
		RawUSBImporter bool              `json:"raw_usb_importer_enabled,omitempty"`
	} `json:"agent"`
	Control struct {
		Listen string `json:"listen"`
		Token  string `json:"token"`
	} `json:"control"`
	ScanIntervalMS          int `json:"scan_interval_ms"`
	RetryBaseMS             int `json:"retry_base_ms"`
	RetryCapMS              int `json:"retry_cap_ms"`
	OperationTimeoutSeconds int `json:"operation_timeout_seconds"`
}

type modemProberOptions struct {
	Backend        string
	Profiles       json.RawMessage
	Enabled        bool
	SIMAPDU        bool
	ManagedRuntime bool
	AgentID        string
	RawRecovery    *agentrawusb.RecoveryStore
	RecoveryOnly   bool
}

type guiLaunchOptions struct {
	UI        string
	Minimized bool
}

func main() {
	arguments := os.Args[1:]
	if len(arguments) == 0 {
		if command := defaultLaunchCommand(); command != "" {
			arguments = []string{command}
		} else if interactiveTerminal(os.Stdin) {
			arguments = []string{"run"}
		}
	} else if strings.HasPrefix(arguments[0], "-") {
		if command := defaultLaunchCommand(); command == "gui" {
			arguments = append([]string{"gui"}, arguments...)
		}
	}
	if len(arguments) == 0 {
		fatalf("usage: mdd-agent <config|doctor|modem-probe|run|gui|status|topology|raw-modes|raw-mode|start|stop|service|service-install|service-uninstall|service-start|service-stop|service-status|service-access>")
	}
	command := arguments[0]
	if command == "capabilities" {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"version":              1,
			"reader_modes":         true,
			"local_esim":           true,
			"local_vowifi":         true,
			"euicc_downloads":      true,
			"local_esim_deletions": true,
			"state_preflight":      true,
		})
		return
	}
	if command == "state-has-unresolved-local" {
		if err := runStateHasUnresolvedLocal(arguments[1:], os.Stdout); err != nil {
			fatalf("state-has-unresolved-local: %v", err)
		}
		return
	}
	if command == "service-access" {
		if err := runServiceAccess(arguments[1:], os.Stdout); err != nil {
			fatalf("service-access: %v", err)
		}
		return
	}
	if command == "repair-default-enrollment" {
		if err := runEnrollmentRepair(arguments[1:], os.Stdout); err != nil {
			fatalf("repair-default-enrollment: %v", err)
		}
		return
	}
	if command == "cellular-guard" {
		if err := runCellularGuardCommand(arguments[1:]); err != nil {
			fatalf("cellular-guard: %v", err)
		}
		return
	}
	if command == "config" {
		if err := runConfigCommand(arguments[1:], os.Stdin, os.Stdout); err != nil {
			fatalf("config: %v", err)
		}
		return
	}
	if command == "modem-probe" {
		probeFlags := flag.NewFlagSet(command, flag.ContinueOnError)
		simAPDU := probeFlags.Bool("sim-apdu-capability", false, "run only the non-mutating CCHO/CGLA/CCHC test forms")
		simPINStatus := probeFlags.Bool("sim-pin-status", false, "read CPIN/QCCID/QPINC without entering a credential")
		if err := probeFlags.Parse(arguments[1:]); err != nil {
			fatalf("modem-probe: %v", err)
		}
		if probeFlags.NArg() != 0 {
			fatalf("modem-probe: unexpected positional arguments")
		}
		if err := runModemProbe(os.Stdout, *simAPDU, *simPINStatus); err != nil {
			fatalf("modem-probe: %v", err)
		}
		return
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	var statusSummary *bool
	var guiUI *string
	var guiMinimized *bool
	if command == "status" {
		statusSummary = flags.Bool("summary", false, "print human-readable status summary")
	}
	if command == "gui" {
		guiUI = flags.String("ui", "", "desktop UI shell (webview2 or fyne)")
		guiMinimized = flags.Bool("minimized", false, "start resident in system tray without creating the UI window until opened")
	}
	requested, flagArguments, err := explicitConfigPath(arguments[1:])
	if err != nil {
		fatalf("parse config path: %v", err)
	}
	if err := flags.Parse(flagArguments); err != nil {
		fatalf("parse command: %v", err)
	}
	if command == "doctor" {
		if flags.NArg() != 0 {
			fatalf("doctor accepts only an optional -config path")
		}
		doctorPath, pathErr := resolveConfigPath(requested, nil)
		if doctorPath == "" && pathErr != nil {
			fatalf("resolve config path: %v", pathErr)
		}
		if err := runDoctor(doctorPath, os.Stdout); err != nil {
			fatalf("doctor: %v", err)
		}
		return
	}
	if command == "gui" {
		opts := guiLaunchOptions{}
		if guiUI != nil {
			opts.UI = strings.ToLower(strings.TrimSpace(*guiUI))
		}
		if guiMinimized != nil {
			opts.Minimized = *guiMinimized
		}
		if err := runGUIWithOptions(config{}, requested, opts); err != nil {
			fatalf("gui: %v", err)
		}
		return
	}
	var choose func([]configCandidate) (string, error)
	interactiveRun := command == "run" && os.Getenv("INVOCATION_ID") == "" && interactiveTerminal(os.Stdin)
	if interactiveRun {
		ui, _ := newSetupTerminal(os.Stdin, os.Stdout)
		choose = ui.choose
	}
	configPath, err := resolveConfigPath(requested, choose)
	if err != nil {
		fatalf("resolve config path: %v", err)
	}
	settings, err := loadConfig(configPath)
	if errors.Is(err, os.ErrNotExist) && interactiveRun {
		settings, configPath, err = runSetupCLI(requested, os.Stdin, os.Stdout)
		if err == nil {
			fmt.Fprintln(os.Stdout, "Starting Agent using the saved configuration.")
		}
	}
	if err != nil {
		fatalf("load config: %v", err)
	}
	if command == "run" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		hostMode := runCommandHostMode(runtime.GOOS, os.Getenv("INVOCATION_ID"))
		worker, err := buildWorker(settings, hostMode)
		if err == nil {
			err = runHost(ctx, settings, worker)
		}
		if err != nil {
			fatalf("run: %v", err)
		}
		return
	}
	if command == "raw-modes" || command == "raw-mode" {
		if err := runRawModeClient(command, flags.Args(), settings, os.Stdout); err != nil {
			fatalf("%s: %v", command, err)
		}
		return
	}
	if command == "service" || strings.HasPrefix(command, "service-") {
		if command == "service-restart" {
			deadline := time.AfterFunc(90*time.Second, func() { os.Exit(1) })
			defer deadline.Stop()
		}
		if err := runOSService(command, configPath, settings, os.Stdout); err != nil {
			fatalf("%s: %v", command, err)
		}
		return
	}
	if command != "status" && command != "topology" && command != "start" && command != "stop" {
		fatalf("unknown command %q", command)
	}
	if command == "status" && statusSummary != nil && *statusSummary {
		if err := runStatusSummary(settings, os.Stdout); err != nil {
			fatalf("status: %v", err)
		}
		return
	}
	if err := runClient(command, settings, os.Stdout); err != nil {
		fatalf("%s: %v", command, err)
	}
}

func runCommandHostMode(goos, systemdInvocation string) string {
	if goos == "linux" && strings.TrimSpace(systemdInvocation) != "" {
		return "service"
	}
	return "cli"
}

func runRawModeClient(command string, arguments []string, settings config, output io.Writer) error {
	return runRawModeClientContext(context.Background(), command, arguments, settings, output)
}

func runRawModeClientContext(parent context.Context, command string, arguments []string, settings config, output io.Writer) error {
	client, err := agentcontrol.NewClient("http://"+settings.Control.Listen, settings.Control.Token,
		&http.Client{Timeout: time.Duration(settings.OperationTimeoutSeconds) * time.Second})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.OperationTimeoutSeconds)*time.Second)
	defer cancel()
	var snapshot rawcapture.Snapshot
	if command == "raw-modes" {
		if len(arguments) != 0 {
			return errors.New("raw-modes accepts no positional arguments")
		}
		snapshot, err = client.RawModes(ctx)
	} else {
		if len(arguments) != 3 || (arguments[2] != "raw" && arguments[2] != "adapted") {
			return errors.New("usage: mdd-agent raw-mode <equipment-id> <iccid> <raw|adapted>")
		}
		snapshot, err = client.SetRawMode(ctx,
			rawcapture.Pair{EquipmentID: arguments[0], CardID: arguments[1]}, arguments[2] == "raw")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(snapshot)
}

func loadConfig(path string) (config, error) {
	var settings config
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		return settings, errors.New("configuration path must be absolute")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return settings, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > maximumAgentConfigBytes {
		return settings, errors.New("configuration must be a non-empty regular file no larger than 64 KiB")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return settings, fmt.Errorf("configuration permissions must be 0600, got %04o", info.Mode().Perm())
	}
	if err := validateConfigOwner(info); err != nil {
		return settings, err
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return settings, err
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return settings, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return settings, errors.New("configuration has trailing JSON")
	}
	if err := settings.validate(); err != nil {
		return settings, err
	}
	settings.configPath = path
	return settings, nil
}

func (settings *config) validate() error {
	if settings.Version != 1 {
		return errors.New("unsupported Agent configuration version")
	}
	settings.Agent.ID = strings.TrimSpace(settings.Agent.ID)
	settings.Agent.ServerURL = strings.TrimSpace(settings.Agent.ServerURL)
	settings.Agent.ServerToken = strings.TrimSpace(settings.Agent.ServerToken)
	settings.Agent.TLSFingerprint = strings.TrimSpace(settings.Agent.TLSFingerprint)
	settings.Control.Listen = strings.TrimSpace(settings.Control.Listen)
	settings.Control.Token = strings.TrimSpace(settings.Control.Token)
	if err := (agentlink.Hello{SchemaVersion: 1, AgentID: settings.Agent.ID, ProcessGeneration: "validation"}).Validate(); err != nil {
		return err
	}
	if len(settings.Agent.ServerToken) < 32 || len(settings.Control.Token) < 32 {
		return errors.New("Agent server and control tokens must each contain at least 32 bytes")
	}
	if settings.Agent.ModemEnabled && runtime.GOOS != "windows" && runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return errors.New("modem_enabled is currently available only on Windows, macOS, and Linux")
	}
	if settings.Agent.ModemSIMAPDU && !settings.Agent.ModemEnabled {
		return errors.New("modem_sim_apdu_enabled requires modem_enabled")
	}
	if settings.Agent.ModemBackend != "" && settings.Agent.ModemBackend != "auto" && settings.Agent.ModemBackend != "serial" {
		return errors.New("invalid modem backend")
	}
	if settings.Agent.ModemBackend == "serial" && (runtime.GOOS != "linux" || len(settings.Agent.ModemProfiles) > 0 && !json.Valid(settings.Agent.ModemProfiles)) {
		return errors.New("serial modem backend requires Linux and valid optional modem profiles")
	}
	if (settings.Agent.RawUSBSource || settings.Agent.RawUSBImporter) && !settings.Agent.ModemEnabled {
		return errors.New("raw USB modem mode requires modem_enabled")
	}
	if settings.Agent.RawUSBSource && runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		return errors.New("raw USB modem source mode is available only on Windows and Linux")
	}
	if settings.Agent.RawUSBImporter && runtime.GOOS != "linux" {
		return errors.New("raw USB modem importer mode is available only on Linux")
	}
	if settings.ScanIntervalMS == 0 {
		settings.ScanIntervalMS = 1000
	}
	if settings.RetryBaseMS == 0 {
		settings.RetryBaseMS = 1000
	}
	if settings.RetryCapMS == 0 {
		settings.RetryCapMS = 30000
	}
	if settings.OperationTimeoutSeconds == 0 {
		settings.OperationTimeoutSeconds = 30
	}
	if settings.ScanIntervalMS < 100 || settings.ScanIntervalMS > 60000 || settings.RetryBaseMS < 100 ||
		settings.RetryCapMS < settings.RetryBaseMS || settings.RetryCapMS > 300000 ||
		settings.OperationTimeoutSeconds < 1 || settings.OperationTimeoutSeconds > 60 {
		return errors.New("Agent interval or timeout configuration is out of range")
	}
	for cardID, pin := range settings.Agent.PINs {
		if !digits(cardID, 1, 64) || pin != "" && !digits(pin, 4, 8) {
			return errors.New("PIN map must use numeric card IDs and 4-8 digit PINs")
		}
	}
	for cardID, revision := range settings.Agent.PINRevisions {
		decoded, err := hex.DecodeString(revision)
		if _, exists := settings.Agent.PINs[cardID]; !exists || !digits(cardID, 1, 64) || err != nil || len(decoded) != 16 {
			return errors.New("PIN revisions must match configured ICCIDs and contain 16 random bytes")
		}
	}
	if _, err := pintls.NewPolicyHTTPClient(settings.Agent.ServerURL, settings.Agent.TLSMode, settings.Agent.TLSFingerprint, 10*time.Second); err != nil {
		return err
	}
	if _, err := agentcontrol.NewClient("http://"+settings.Control.Listen, settings.Control.Token, nil); err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(settings.Control.Listen)
	parsedPort, portErr := strconv.ParseUint(port, 10, 16)
	if portErr != nil || parsedPort == 0 {
		return errors.New("Agent control address requires a fixed nonzero port")
	}
	return nil
}

func buildWorker(settings config, hostMode string) (*agenthost.Worker, error) {
	httpClient, err := pintls.NewPolicyHTTPClient(settings.Agent.ServerURL, settings.Agent.TLSMode, settings.Agent.TLSFingerprint, 10*time.Second)
	if err != nil {
		return nil, err
	}
	hostHealth, err := agenthealth.New(agenthealth.Config{
		StoragePath: filepath.Dir(settings.configPath), HostMode: hostMode,
		ModemEnabled: settings.Agent.ModemEnabled, TokenConfigured: len(settings.Agent.ServerToken) >= 32,
		Identity: buildidentity.Read(),
	})
	if err != nil {
		return nil, err
	}
	var rawRecovery *agentrawusb.RecoveryStore
	recoveryOnly := false
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		rawRecovery, err = agentrawusb.OpenRecoveryStore(
			filepath.Join(filepath.Dir(settings.configPath), "state", "raw-modem-handoffs.db"), time.Second)
		if err != nil {
			return nil, err
		}
		records, recordsErr := rawRecovery.Records()
		if recordsErr != nil {
			_ = rawRecovery.Close()
			return nil, recordsErr
		}
		for _, record := range records {
			if record.SourceAgentID != settings.Agent.ID {
				_ = rawRecovery.Close()
				return nil, errors.New("configured Agent ID differs from an unresolved raw modem handoff")
			}
		}
		recoveryOnly = !settings.Agent.ModemEnabled && len(records) != 0
	}
	modems, err := newModemProber(modemProberOptions{
		Backend: settings.Agent.ModemBackend, Profiles: settings.Agent.ModemProfiles,
		Enabled: settings.Agent.ModemEnabled || recoveryOnly, SIMAPDU: settings.Agent.ModemSIMAPDU,
		ManagedRuntime: true, AgentID: settings.Agent.ID, RawRecovery: rawRecovery, RecoveryOnly: recoveryOnly,
	})
	if err != nil {
		if rawRecovery != nil {
			_ = rawRecovery.Close()
		}
		return nil, err
	}
	if modems == nil && rawRecovery != nil {
		_ = rawRecovery.Close()
	}
	var operations agentmodem.ManagedOperator
	var media agentmodem.MediaOperator
	var data agentdata.Backend
	var connection *agentconnection.Manager
	var modemSIMs agentmodem.SIMAuthenticator
	var modemPINRuntime agentmodem.SIMPINRuntime
	var modemRecovery agentmodem.Restarter
	var auxiliary agentmodem.AuxiliaryCoordinator
	var provisionHardware agenthost.ProvisionHardware
	var rawUSBSource agentrawusb.SourceBackend
	var rawUSBImportGuard agentrawusb.ImportGuard
	var rawCapture *rawcapture.Controller
	var pinRecovery agentmodem.PINRecoverer
	var pinManager *agentpin.Manager
	var modemEvents *agentevents.Store
	var modemEventOperator agentmodem.Operator
	var modemEventCoordinator agentmodem.BackgroundScanCoordinator
	var modemPolicies *agentpolicy.Manager
	rescanMonitors := newRescanMonitorFactory(pcscmonitor.Factory{})
	var readerCoord *localReaderCoordinator
	if settings.configPath != "" {
		stateDir := filepath.Join(filepath.Dir(settings.configPath), "state")
		readerCoord = newLocalReaderCoordinator(stateDir, settings.Agent.ServerURL != "" && settings.Agent.ServerToken != "", settings.Agent.ID, rescanMonitors)
		if settings.Agent.RawUSBSource || settings.Agent.ModemEnabled {
			readerCoord.EnableLineageRequirement()
		}
	}
	if modems != nil {
		modemPINRuntime, _ = modems.(agentmodem.SIMPINRuntime)
		if provider, ok := modems.(interface {
			ProvisionHardware() agenthost.ProvisionHardware
		}); ok {
			provisionHardware = provider.ProvisionHardware()
		}
	}
	ownershipTransferred := false
	defer func() {
		if ownershipTransferred {
			return
		}
		if closer, ok := modems.(io.Closer); ok {
			_ = closer.Close()
		}
		if modemEvents != nil {
			_ = modemEvents.Close()
		}
		if modemPolicies != nil {
			_ = modemPolicies.Close()
		}
	}()
	if modems != nil && settings.Agent.ModemEnabled {
		operator, ok := modems.(agentmodem.Operator)
		if !ok {
			return nil, errors.New("enabled modem does not support operations")
		}
		modemRecovery, _ = modems.(agentmodem.Restarter)
		if settings.configPath == "" {
			return nil, errors.New("enabled modem requires a loaded configuration path")
		}
		var openErr error
		modemEvents, openErr = agentevents.Open(
			filepath.Join(filepath.Dir(settings.configPath), "state", "modem-events.db"), time.Second)
		if openErr != nil {
			return nil, openErr
		}
		store, openErr := agentcall.Open(filepath.Join(filepath.Dir(settings.configPath), "state", "paid-calls.db"), time.Second)
		if openErr != nil {
			return nil, openErr
		}
		callManager, managerErr := agentcall.NewManager(store, operator)
		if managerErr != nil {
			_ = store.Close()
			return nil, managerErr
		}
		if managerErr = callManager.BindIncomingCallVerifier(modemEvents); managerErr != nil {
			_ = callManager.Close()
			return nil, managerErr
		}
		policyRuntime, ok := modems.(agentpolicy.Runtime)
		if !ok {
			_ = callManager.Close()
			return nil, errors.New("enabled modem does not support persistent policy operations")
		}
		policyStore, openErr := agentpolicy.Open(
			filepath.Join(filepath.Dir(settings.configPath), "state", "modem-policies.db"), time.Second)
		if openErr != nil {
			_ = callManager.Close()
			return nil, openErr
		}
		modemPolicies, managerErr = agentpolicy.New(agentpolicy.Config{Store: policyStore, Runtime: policyRuntime,
			InitialInventoryDefaults: settings.Agent.InitialDefaultsEnrollment,
			ProtectedEquipment: func() ([]string, error) {
				if rawCapture == nil {
					return nil, nil
				}
				snapshot, err := rawCapture.Snapshot()
				if err != nil {
					return nil, err
				}
				var equipment []string
				for _, pair := range snapshot.Desired {
					equipment = append(equipment, pair.EquipmentID)
				}
				for _, capture := range snapshot.Captures {
					equipment = append(equipment, capture.Pair.EquipmentID)
				}
				for _, selection := range snapshot.ModeSelections {
					equipment = append(equipment, selection.Pair.EquipmentID)
				}
				return equipment, nil
			},
			Coordinator: callManager, Recovery: recovery.Policy{Base: time.Duration(settings.RetryBaseMS) * time.Millisecond,
				Cap: time.Duration(settings.RetryCapMS) * time.Millisecond}})
		if managerErr != nil {
			_ = policyStore.Close()
			_ = callManager.Close()
			return nil, managerErr
		}
		smsStore, openErr := agentsms.Open(filepath.Join(filepath.Dir(settings.configPath), "state", "sms-operations.db"), time.Second)
		if openErr != nil {
			_ = callManager.Close()
			return nil, openErr
		}
		smsManager, managerErr := agentsms.NewManager(smsStore, callManager)
		if managerErr != nil {
			_ = smsStore.Close()
			_ = callManager.Close()
			return nil, managerErr
		}
		operations = smsManager
		auxiliary = callManager
		modemEventOperator = operator
		modemEventCoordinator = callManager
		media, _ = modems.(agentmodem.MediaOperator)
		data, _ = modems.(agentdata.Backend)
		if data != nil {
			connection, managerErr = agentconnection.New(data)
			if managerErr != nil {
				_ = operations.(interface{ Close() error }).Close()
				return nil, managerErr
			}
			data = connection
			if managerErr = modemPolicies.BindConnection(connection); managerErr != nil {
				_ = operations.(interface{ Close() error }).Close()
				return nil, managerErr
			}
		}
		if pinRuntime, ok := modems.(agentmodem.SIMPINRuntime); ok {
			pinStore, openErr := agentpin.Open(filepath.Join(filepath.Dir(settings.configPath), "state", "sim-pin-attempts.db"), time.Second)
			if openErr != nil {
				_ = operations.(interface{ Close() error }).Close()
				return nil, openErr
			}
			pinManager, managerErr = agentpin.NewManager(pinStore, pinRuntime, callManager,
				settings.Agent.PINs, settings.Agent.PINRevisions)
			if managerErr != nil {
				_ = pinStore.Close()
				_ = operations.(interface{ Close() error }).Close()
				return nil, managerErr
			}
			pinRecovery = pinManager
		} else if len(settings.Agent.PINs) != 0 {
			_ = operations.(interface{ Close() error }).Close()
			return nil, errors.New("enabled modem does not support typed SIM PIN recovery")
		}
		if settings.Agent.ModemSIMAPDU {
			var ok bool
			modemSIMs, ok = modems.(agentmodem.SIMAuthenticator)
			if !ok {
				if closer, closeOK := pinRecovery.(interface{ Close() error }); closeOK {
					_ = closer.Close()
				}
				_ = operations.(interface{ Close() error }).Close()
				return nil, errors.New("enabled modem SIM APDU does not support typed AKA")
			}
		}
		if settings.Agent.RawUSBSource {
			captureBackend, ok := modems.(rawcapture.Backend)
			if !ok {
				if closer, closeOK := pinRecovery.(interface{ Close() error }); closeOK {
					_ = closer.Close()
				}
				_ = operations.(interface{ Close() error }).Close()
				return nil, errors.New("enabled modem does not support exact raw USB source ownership")
			}
			captureStore, openErr := rawcapture.Open(
				filepath.Join(filepath.Dir(settings.configPath), "state", "raw-captures.db"), time.Second)
			if openErr != nil {
				return nil, openErr
			}
			var parentGuard rawcapture.ParentGuard
			if readerCoord != nil {
				parentGuard = readerCoord.usbParents
			}
			rawCapture, openErr = rawcapture.New(rawcapture.Config{Store: captureStore, Backend: captureBackend, ParentGuard: parentGuard})
			if openErr != nil {
				_ = captureStore.Close()
				return nil, openErr
			}
			rawUSBSource = rawCapture
		}
		if settings.Agent.RawUSBImporter {
			var ok bool
			rawUSBImportGuard, ok = modems.(agentrawusb.ImportGuard)
			if !ok {
				if closer, closeOK := pinRecovery.(interface{ Close() error }); closeOK {
					_ = closer.Close()
				}
				_ = operations.(interface{ Close() error }).Close()
				return nil, errors.New("enabled modem does not support guarded raw USB import")
			}
		}
	}
	if settings.configPath == "" {
		if closer, ok := pinRecovery.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		if closer, ok := operations.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		return nil, errors.New("Agent eUICC downloads require a loaded configuration path")
	}
	downloadStore, err := agentsim.OpenDownloadStore(
		filepath.Join(filepath.Dir(settings.configPath), "state", "euicc-downloads.db"), time.Second)
	if err != nil {
		if closer, ok := pinRecovery.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		if closer, ok := operations.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		return nil, err
	}
	pinCredentials, err := newAgentPINCredentials(settings.configPath, pinManager)
	if err != nil {
		_ = downloadStore.Close()
		if closer, ok := pinRecovery.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		if closer, ok := operations.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		return nil, err
	}
	if readerCoord == nil {
		stateDir := filepath.Join(filepath.Dir(settings.configPath), "state")
		readerCoord = newLocalReaderCoordinator(stateDir, settings.Agent.ServerURL != "" && settings.Agent.ServerToken != "", settings.Agent.ID, rescanMonitors)
		if settings.Agent.RawUSBSource || settings.Agent.ModemEnabled {
			readerCoord.EnableLineageRequirement()
		}
	}
	hostedHub := newHostedRendezvousHub(settings.Agent.ID)
	hostedHub.SetSessionMediaManager(newHostedSessionMediaManager(hostedSessionMediaConfig{
		ServerURL:  settings.Agent.ServerURL,
		Token:      settings.Agent.ServerToken,
		AgentID:    settings.Agent.ID,
		HTTPClient: httpClient,
	}))
	worker, err := agenthost.New(agenthost.Config{
		ServerURL: settings.Agent.ServerURL, ServerToken: settings.Agent.ServerToken,
		AgentID: settings.Agent.ID, HTTPClient: httpClient,
		Monitors: rescanMonitors, Connector: agentsim.PCSCConnector{}, Modems: modems, Operations: operations, Media: media, Data: data,
		ModemSIMs: modemSIMs, ModemPINRuntime: modemPINRuntime, ModemRecovery: modemRecovery, ModemAuxiliary: auxiliary,
		ProvisionHardware: provisionHardware,
		ModemEvents:       modemEvents, ModemPolicies: modemPolicies, ModemEventOperator: modemEventOperator,
		ModemEventCoordinator: modemEventCoordinator,
		RawUSBSource:          rawUSBSource, RawUSBImportGuard: rawUSBImportGuard,
		RawCapture: rawCapture,
		ModemPINs:  pinRecovery, EUICCDownloads: downloadStore,
		PINs:              settings.Agent.PINs,
		PINCredentials:    pinCredentials,
		HostHealth:        hostHealth.Snapshot,
		RestartHost:       hostRestartCallback(settings, hostMode),
		ReaderSharePolicy: readerCoord,
		HostedLines:       hostedHub,
		HostedTelephony:   hostedHub,
		HostedEvents:      hostedHub,
		MediaSignals:      hostedHub,
		ScanEvery:         time.Duration(settings.ScanIntervalMS) * time.Millisecond,
		Recovery:          recovery.Policy{Base: time.Duration(settings.RetryBaseMS) * time.Millisecond, Cap: time.Duration(settings.RetryCapMS) * time.Millisecond},
	})
	if err != nil && operations != nil {
		if closer, ok := pinRecovery.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		_ = operations.(interface{ Close() error }).Close()
	}
	if err != nil {
		_ = downloadStore.Close()
	}
	ownershipTransferred = err == nil
	if err == nil {
		readerCoord.BindWorker(worker)
		registerLocalReaderCoordinator(settings.configPath, readerCoord)
		registerHostedRendezvousHub(settings.configPath, hostedHub)
		registerWorkerRescanner(worker, rescanMonitors)
	}
	return worker, err
}

func runModemProbe(output io.Writer, simAPDU, simPINStatus bool) error {
	// The diagnostic remains read-only. Persistent data quarantine is installed
	// only by the managed Agent runtime, never by modem-probe.
	prober, err := newModemProber(modemProberOptions{Enabled: true, SIMAPDU: simAPDU})
	if err != nil {
		return err
	}
	if closer, ok := prober.(io.Closer); ok {
		defer closer.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var facts []agentmodem.Fact
	if simPINStatus {
		if diagnostic, ok := prober.(interface {
			ProbeSIMPINStatus(context.Context) ([]agentmodem.Fact, error)
		}); ok {
			facts, err = diagnostic.ProbeSIMPINStatus(ctx)
		} else {
			err = errors.New("SIM PIN status diagnostic is unavailable on this platform")
		}
	} else {
		facts, err = prober.Probe(ctx)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(map[string]any{
		"condition": "ready", "modems": facts,
	})
}

func runHost(ctx context.Context, settings config, worker agentcontrol.Worker) error {
	return runHostWithReady(ctx, settings, worker, nil)
}

func runHostWithReady(ctx context.Context, settings config, worker agentcontrol.Worker, ready func(context.Context, *agentcontrol.Controller)) error {
	defer unregisterWorkerRescanner(worker)
	ownerContext, ownerStopped := context.WithCancel(ctx)
	defer ownerStopped()
	if closer, ok := worker.(io.Closer); ok {
		defer closer.Close()
	}
	identity, err := agentcontrol.ModemRuntimeConfig(settings.Agent.ModemBackend, settings.Agent.ModemProfiles, settings.Agent.ModemEnabled, settings.Agent.ModemSIMAPDU)
	if err != nil {
		return err
	}
	controller, err := agentcontrol.New(worker, nil, identity)
	if err != nil {
		return err
	}
	if rescanner := lookupWorkerRescanner(worker); rescanner != nil {
		controller.SetReaderRescanner(rescanner)
	}
	setControllerDataGuard(controller)
	defer closeControllerDataGuard(controller)
	timeout := time.Duration(settings.OperationTimeoutSeconds) * time.Second
	topology, _ := worker.(agentcontrol.TopologyProvider)
	api, err := agentcontrol.NewAPI(controller, settings.Control.Token, timeout, topology)
	if err != nil {
		return err
	}
	listener, err := agentcontrol.ListenLoopback(settings.Control.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{Handler: api, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	if ready != nil {
		ready(ownerContext, controller)
	}
	startContext, cancelStart := context.WithTimeout(ctx, timeout)
	_, startErr := controller.Start(startContext)
	cancelStart()
	if startErr != nil && ctx.Err() == nil {
		log.Printf("mdd-agent runtime start: %v", startErr)
	}
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-serveDone:
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
	}
	ownerStopped()
	stopContext, cancelStop := context.WithTimeout(context.Background(), timeout)
	_, stopErr := controller.Stop(stopContext)
	cancelStop()
	shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	shutdownErr := server.Shutdown(shutdownContext)
	cancelShutdown()
	return errors.Join(serveErr, stopErr, shutdownErr)
}

func runClient(command string, settings config, output io.Writer) error {
	return runClientContext(context.Background(), command, settings, output)
}

func runClientContext(parent context.Context, command string, settings config, output io.Writer) error {
	client, err := agentcontrol.NewClient("http://"+settings.Control.Listen, settings.Control.Token, &http.Client{Timeout: time.Duration(settings.OperationTimeoutSeconds) * time.Second})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.OperationTimeoutSeconds)*time.Second)
	defer cancel()
	var result any
	switch command {
	case "status":
		result, err = client.Status(ctx)
	case "topology":
		result, err = client.Topology(ctx)
	case "start":
		result, err = client.Start(ctx)
	case "stop":
		result, err = client.Stop(ctx)
	}
	if encodeErr := json.NewEncoder(output).Encode(result); err == nil {
		err = encodeErr
	}
	return err
}

func digits(value string, minimum, maximum int) bool {
	if len(value) < minimum || len(value) > maximum {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func fatalf(format string, arguments ...any) {
	log.Printf("mdd-agent: "+format, arguments...)
	os.Exit(2)
}

var workerRescannerRegistry = struct {
	mu    sync.Mutex
	items map[agentcontrol.Worker]agentcontrol.ReaderRescanner
}{items: map[agentcontrol.Worker]agentcontrol.ReaderRescanner{}}

func registerWorkerRescanner(worker agentcontrol.Worker, rescanner agentcontrol.ReaderRescanner) {
	if worker == nil || rescanner == nil {
		return
	}
	workerRescannerRegistry.mu.Lock()
	workerRescannerRegistry.items[worker] = rescanner
	workerRescannerRegistry.mu.Unlock()
}

func lookupWorkerRescanner(worker agentcontrol.Worker) agentcontrol.ReaderRescanner {
	if worker == nil {
		return nil
	}
	workerRescannerRegistry.mu.Lock()
	defer workerRescannerRegistry.mu.Unlock()
	return workerRescannerRegistry.items[worker]
}

func unregisterWorkerRescanner(worker agentcontrol.Worker) {
	if worker == nil {
		return
	}
	workerRescannerRegistry.mu.Lock()
	delete(workerRescannerRegistry.items, worker)
	workerRescannerRegistry.mu.Unlock()
}

type rescanMonitorFactory struct {
	inner   agentreader.MonitorFactory
	mu      sync.Mutex
	current *rescanMonitor
}

func runStateHasUnresolvedLocal(arguments []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("state-has-unresolved-local", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "Agent state directory to inspect read-only")
	allowLockedDB := fs.Bool("allow-locked-euicc-db", false, "Allow locked euicc-downloads.db during pre-stop inspection (post-stop check must omit this flag)")
	if err := fs.Parse(arguments); err != nil {
		return err
	}
	dir := strings.TrimSpace(*stateDir)
	if dir == "" {
		return errors.New("-state-dir is required")
	}
	reasons := inspectUnresolvedLocalStateDirOptions(dir, *allowLockedDB)
	return json.NewEncoder(stdout).Encode(map[string]any{
		"unresolved": len(reasons) > 0,
		"reasons":    reasons,
	})
}

func inspectUnresolvedLocalStateDir(dir string) []string {
	return inspectUnresolvedLocalStateDirOptions(dir, false)
}

func inspectUnresolvedLocalStateDirOptions(dir string, allowLockedEUICCDB bool) []string {
	var reasons []string

	modesPath := filepath.Join(dir, "reader-modes.json")
	if modeReasons, err := inspectReaderModesReadOnly(modesPath); err != nil {
		reasons = append(reasons, "reader-modes.json is unreadable")
	} else {
		reasons = append(reasons, modeReasons...)
	}

	leasesPath := filepath.Join(dir, "local-call-leases.json")
	if leaseReasons, err := inspectLocalCallLeasesReadOnly(leasesPath); err != nil {
		reasons = append(reasons, "local-call-leases.json is unreadable")
	} else {
		reasons = append(reasons, leaseReasons...)
	}

	deletionsPath := filepath.Join(dir, "local-esim-deletions.json")
	if _, statErr := os.Stat(deletionsPath); statErr == nil {
		store := openLocalESIMDeleteStore(deletionsPath)
		dels, _, err := store.ListByEID("")
		if err != nil {
			reasons = append(reasons, "local-esim-deletions.json is unreadable")
		} else {
			for _, d := range dels {
				if isLocalESIMDeletionUnresolved(d) {
					reasons = append(reasons, fmt.Sprintf("local eSIM deletion %q (%s) is unresolved (%s)", d.OperationID, d.EID, d.State))
				}
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		reasons = append(reasons, "local-esim-deletions.json stat failed")
	}

	downloadsPath := filepath.Join(dir, "euicc-downloads.db")
	if _, statErr := os.Stat(downloadsPath); statErr == nil {
		dlStore, openErr := agentsim.OpenDownloadStoreReadOnly(downloadsPath, time.Second)
		if openErr != nil {
			if !(allowLockedEUICCDB && boltstore.IsLockTimeout(openErr)) {
				reasons = append(reasons, "euicc-downloads.db is unreadable")
			}
		} else {
			unresolved, checkErr := dlStore.HasUnresolved("")
			_ = dlStore.Close()
			if checkErr != nil {
				reasons = append(reasons, "euicc-downloads.db unresolved check failed")
			} else if unresolved {
				reasons = append(reasons, "euicc-downloads.db has unresolved eUICC download")
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		reasons = append(reasons, "euicc-downloads.db stat failed")
	}

	return reasons
}

func newRescanMonitorFactory(inner agentreader.MonitorFactory) *rescanMonitorFactory {
	return &rescanMonitorFactory{inner: inner}
}

func (f *rescanMonitorFactory) Open(ctx context.Context) (agentreader.Monitor, error) {
	monitor, err := f.inner.Open(ctx)
	if err != nil {
		return nil, err
	}
	wrapped := &rescanMonitor{
		inner:      monitor,
		scanSignal: make(chan struct{}),
	}
	f.mu.Lock()
	f.current = wrapped
	f.mu.Unlock()
	return wrapped, nil
}

func (f *rescanMonitorFactory) RescanReaders(ctx context.Context) error {
	f.mu.Lock()
	current := f.current
	f.mu.Unlock()
	if current == nil {
		return agentcontrol.ErrRescanUnavailable
	}
	return current.Rescan(ctx)
}

type rescanMonitor struct {
	inner           agentreader.Monitor
	mu              sync.Mutex
	closed          bool
	waitCancel      context.CancelFunc
	rescanRequested bool
	scanSeq         uint64
	scanSignal      chan struct{}
}

func (m *rescanMonitor) Diagnostic() string {
	if diag, ok := m.inner.(agentreader.DiagnosticMonitor); ok {
		return diag.Diagnostic()
	}
	return ""
}

func (m *rescanMonitor) Scan(ctx context.Context) ([]agentreader.Reader, error) {
	readers, err := m.inner.Scan(ctx)
	m.mu.Lock()
	if !m.closed {
		m.scanSeq++
		close(m.scanSignal)
		m.scanSignal = make(chan struct{})
	}
	m.mu.Unlock()
	return readers, err
}

func (m *rescanMonitor) Wait(ctx context.Context, current []agentreader.Reader, maximum time.Duration) error {
	waitCtx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		return errors.New("PC/SC monitor closed")
	}
	if m.rescanRequested {
		m.rescanRequested = false
		m.mu.Unlock()
		cancel()
		return nil
	}
	m.waitCancel = cancel
	m.mu.Unlock()

	err := m.inner.Wait(waitCtx, current, maximum)

	m.mu.Lock()
	m.waitCancel = nil
	rescan := m.rescanRequested
	m.rescanRequested = false
	m.mu.Unlock()
	cancel()

	if err != nil && ctx.Err() == nil && rescan {
		return nil
	}
	return err
}

func (m *rescanMonitor) Rescan(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return agentcontrol.ErrRescanUnavailable
	}
	startSeq := m.scanSeq
	sig := m.scanSignal
	m.rescanRequested = true
	cancel := m.waitCancel
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for {
		m.mu.Lock()
		done := m.scanSeq > startSeq
		closed := m.closed
		sig = m.scanSignal
		m.mu.Unlock()
		if done {
			return nil
		}
		if closed {
			return agentcontrol.ErrRescanUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sig:
		}
	}
}

func (m *rescanMonitor) Close() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.scanSignal)
	}
	cancel := m.waitCancel
	m.waitCancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return m.inner.Close()
}
