package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/mod/semver"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentdata"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentusbip"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/allowance"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellulardata"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularevents"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/core"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressconfig"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressdesired"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressprobe"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressprofiletest"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressstatus"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/euiccprofiles"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linebootstrap"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linedeletion"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/notifications"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/recovery"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/runtimereconcile"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/scopedtoken"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/signaling"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systembackup"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systempreferences"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systemstatus"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systemupdate"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/updatenetwork"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/webui"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/provideradmin"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providerapply"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providerfacts"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

const (
	maximumConfigBytes = 64 << 10
	mediaLeaseTTL      = 12 * time.Hour
	shutdownTimeout    = 10 * time.Second
)

// releaseVersion is set from VERSION by the release build. It is a product
// version for display and update comparison, never a substitute for the actual
// module/VCS identity or the strict installed-release manifest and image hash.
// Ordinary development builds retain their existing build-info fallback.
var releaseVersion string

type config struct {
	HostModem *provideradmin.HostModemBinding `json:"host_modem,omitempty"`
	Public    struct {
		Listen  string `json:"listen"`
		TLSCert string `json:"tls_cert"`
		TLSKey  string `json:"tls_key"`
	} `json:"public"`
	Local struct {
		Listen string `json:"listen"`
		Token  string `json:"token"`
	} `json:"local"`
	AuthPath          string `json:"auth_path"`
	EventsPath        string `json:"events_path"`
	MessagesPath      string `json:"messages_path,omitempty"`
	CallsPath         string `json:"calls_path,omitempty"`
	CatalogPath       string `json:"catalog_path,omitempty"`
	EgressPath        string `json:"egress_path,omitempty"`
	AllowancePath     string `json:"allowance_path,omitempty"`
	NotificationsPath string `json:"notifications_path,omitempty"`
	PreferencesPath   string `json:"preferences_path,omitempty"`
	AccessControlPath string `json:"access_control_path,omitempty"`
	UsageLedgerPath   string `json:"usage_ledger_path,omitempty"`
	SingBoxPath       string `json:"sing_box_path,omitempty"`
	XrayPath          string `json:"xray_path,omitempty"`
	EgressTestPath    string `json:"egress_test_path,omitempty"`
	ProviderApply     struct {
		Enabled           bool   `json:"enabled,omitempty"`
		SocketPath        string `json:"socket_path,omitempty"`
		CandidateRoot     string `json:"candidate_root,omitempty"`
		StatePath         string `json:"state_path,omitempty"`
		EgressStatusPath  string `json:"egress_status_path,omitempty"`
		EgressDesiredPath string `json:"egress_desired_path,omitempty"`
		CurrentLink       string `json:"current_link,omitempty"`
		ReceiptPath       string `json:"receipt_path,omitempty"`
		ProviderBinary    string `json:"provider_binary,omitempty"`
		ProviderUser      string `json:"provider_user,omitempty"`
		SystemctlPath     string `json:"systemctl_path,omitempty"`
	} `json:"provider_apply,omitempty"`
	TURN *struct {
		SharedSecret        string   `json:"shared_secret,omitempty"`
		Realm               string   `json:"realm,omitempty"`
		URLs                []string `json:"urls,omitempty"`
		RelayAddress        string   `json:"relay_address,omitempty"`
		ListenAddress       string   `json:"listen_address,omitempty"`
		UDPListen           string   `json:"udp_listen,omitempty"`
		TCPListen           string   `json:"tcp_listen,omitempty"`
		TLSListen           string   `json:"tls_listen,omitempty"`
		DeniedIPs           []string `json:"denied_ips,omitempty"`
		AllowedPeerPrefixes []string `json:"allowed_peer_prefixes,omitempty"`
	} `json:"turn,omitempty"`
	TTLSeconds int `json:"ttl_seconds"`
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "import-device-defaults" {
		if err := runDeviceDefaultsImport(os.Args[2:], os.Stdout); err != nil {
			fatalf("import legacy device defaults: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "bootstrap-host" {
		if err := runBootstrapHost(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fatalf("bootstrap host: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "run-egress" {
		if err := runEgress(os.Args[2:]); err != nil {
			fatalf("run country exits: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "import-legacy" {
		if err := runLegacyImport(os.Args[2:], os.Stdout); err != nil {
			fatalf("import legacy configuration: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "import-egress" {
		if err := runEgressImport(os.Args[2:], os.Stdout); err != nil {
			fatalf("import legacy country exits: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "import-notifications" {
		if err := runNotificationsImport(os.Args[2:], os.Stdout); err != nil {
			fatalf("import legacy notifications: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "render-provider-configs" {
		if err := runProviderRender(os.Args[2:], os.Stdout); err != nil {
			fatalf("render provider configurations: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "plan-provider-apply" {
		if err := runProviderPlan(os.Args[2:], os.Stdout); err != nil {
			fatalf("plan provider apply: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "apply-provider-configs" {
		if err := runProviderApply(os.Args[2:], os.Stdout); err != nil {
			fatalf("apply provider configurations: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "provider-apply-helper" {
		if err := runProviderApplyHelper(os.Args[2:]); err != nil {
			fatalf("run provider apply helper: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "install-release" {
		if err := runReleaseInstall(os.Args[2:], os.Stdout); err != nil {
			fatalf("install release: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "preflight-release" {
		if err := runReleasePreflight(os.Args[2:], os.Stdout); err != nil {
			fatalf("preflight release: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "recover-release-install" {
		if err := runReleaseRecovery(os.Args[2:], os.Stdout); err != nil {
			fatalf("recover release installation: %v", err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "uninstall-release" {
		if err := runReleaseUninstall(os.Args[2:], os.Stdout); err != nil {
			fatalf("uninstall release: %v", err)
		}
		return
	}
	flags := flag.NewFlagSet("mdd-core", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to the 0600 mdd-core JSON configuration")
	if err := flags.Parse(os.Args[1:]); err != nil {
		fatalf("parse flags: %v", err)
	}
	if strings.TrimSpace(*configPath) == "" {
		fatalf("-config is required")
	}
	settings, err := loadConfig(*configPath)
	if err != nil {
		fatalf("load config: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, settings); err != nil {
		fatalf("run: %v", err)
	}
}

func loadConfig(path string) (config, error) {
	var settings config
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		return settings, errors.New("configuration path must be absolute")
	}
	info, err := os.Stat(path)
	if err != nil {
		return settings, err
	}
	if !info.Mode().IsRegular() {
		return settings, errors.New("configuration must be a regular file")
	}
	if info.Size() < 1 || info.Size() > maximumConfigBytes {
		return settings, errors.New("configuration size is invalid")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return settings, fmt.Errorf("configuration permissions must be 0600, got %04o", info.Mode().Perm())
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return settings, err
	}
	if len(payload) == 0 || len(payload) > maximumConfigBytes {
		return settings, errors.New("configuration size is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return settings, fmt.Errorf("decode configuration: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return settings, errors.New("configuration has trailing JSON")
	}
	if err := settings.validate(); err != nil {
		return settings, err
	}
	if filepath.Clean(settings.NotificationsPath) == filepath.Clean(path) {
		return settings, errors.New("notification path must not be the Core configuration file")
	}
	if filepath.Clean(settings.PreferencesPath) == filepath.Clean(path) {
		return settings, errors.New("preference path must not be the Core configuration file")
	}
	if filepath.Clean(settings.AccessControlPath) == filepath.Clean(path) {
		return settings, errors.New("access control path must not be the Core configuration file")
	}
	if filepath.Clean(settings.UsageLedgerPath) == filepath.Clean(path) {
		return settings, errors.New("usage ledger path must not be the Core configuration file")
	}
	return settings, nil
}

func (settings *config) validate() error {
	settings.Public.Listen = strings.TrimSpace(settings.Public.Listen)
	settings.Local.Listen = strings.TrimSpace(settings.Local.Listen)
	settings.Local.Token = strings.TrimSpace(settings.Local.Token)
	for _, path := range []*string{&settings.Public.TLSCert, &settings.Public.TLSKey, &settings.AuthPath, &settings.EventsPath} {
		*path = strings.TrimSpace(*path)
		if !filepath.IsAbs(*path) {
			return errors.New("TLS, authentication and event paths must be absolute")
		}
	}
	settings.MessagesPath = strings.TrimSpace(settings.MessagesPath)
	if settings.MessagesPath == "" {
		settings.MessagesPath = settings.EventsPath + ".messages"
	}
	if !filepath.IsAbs(settings.MessagesPath) {
		return errors.New("message path must be absolute")
	}
	settings.CallsPath = strings.TrimSpace(settings.CallsPath)
	if settings.CallsPath == "" {
		settings.CallsPath = settings.EventsPath + ".calls"
	}
	if !filepath.IsAbs(settings.CallsPath) {
		return errors.New("call history path must be absolute")
	}
	settings.CatalogPath = strings.TrimSpace(settings.CatalogPath)
	if settings.CatalogPath == "" {
		settings.CatalogPath = settings.EventsPath + ".lines"
	}
	if !filepath.IsAbs(settings.CatalogPath) {
		return errors.New("catalog path must be absolute")
	}
	settings.EgressPath = strings.TrimSpace(settings.EgressPath)
	if settings.EgressPath == "" {
		settings.EgressPath = settings.EventsPath + ".egress"
	}
	if !filepath.IsAbs(settings.EgressPath) {
		return errors.New("country exit configuration path must be absolute")
	}
	settings.AllowancePath = strings.TrimSpace(settings.AllowancePath)
	if settings.AllowancePath == "" {
		settings.AllowancePath = filepath.Join(filepath.Dir(settings.EventsPath), "allowance.db")
	}
	if !filepath.IsAbs(settings.AllowancePath) {
		return errors.New("allowance path must be absolute")
	}
	settings.NotificationsPath = strings.TrimSpace(settings.NotificationsPath)
	if settings.NotificationsPath == "" {
		settings.NotificationsPath = filepath.Join(filepath.Dir(settings.EventsPath), "notifications.db")
	}
	if !filepath.IsAbs(settings.NotificationsPath) {
		return errors.New("notification path must be absolute")
	}
	settings.PreferencesPath = strings.TrimSpace(settings.PreferencesPath)
	if settings.PreferencesPath == "" {
		settings.PreferencesPath = filepath.Join(filepath.Dir(settings.EventsPath), "preferences.db")
	}
	if !filepath.IsAbs(settings.PreferencesPath) {
		return errors.New("preference path must be absolute")
	}
	settings.AccessControlPath = strings.TrimSpace(settings.AccessControlPath)
	if settings.AccessControlPath == "" {
		settings.AccessControlPath = filepath.Join(filepath.Dir(settings.EventsPath), "access-control.db")
	}
	if !filepath.IsAbs(settings.AccessControlPath) {
		return errors.New("access control path must be absolute")
	}
	settings.UsageLedgerPath = strings.TrimSpace(settings.UsageLedgerPath)
	if settings.UsageLedgerPath == "" {
		settings.UsageLedgerPath = filepath.Join(filepath.Dir(settings.EventsPath), "usage-ledger.db")
	}
	if !filepath.IsAbs(settings.UsageLedgerPath) {
		return errors.New("usage ledger path must be absolute")
	}
	settings.SingBoxPath = filepath.Clean(strings.TrimSpace(settings.SingBoxPath))
	if settings.SingBoxPath == "." {
		settings.SingBoxPath = "/usr/local/bin/sing-box"
	}
	settings.XrayPath = filepath.Clean(strings.TrimSpace(settings.XrayPath))
	if settings.XrayPath == "." {
		settings.XrayPath = "/usr/libexec/mdd/xray"
	}
	if !filepath.IsAbs(settings.XrayPath) || settings.XrayPath == string(filepath.Separator) {
		return errors.New("Xray executable path must be absolute and scoped")
	}
	settings.EgressTestPath = filepath.Clean(strings.TrimSpace(settings.EgressTestPath))
	if settings.EgressTestPath == "." {
		settings.EgressTestPath = filepath.Join(filepath.Dir(settings.EgressPath), "egress-profile-tests")
	}
	if !filepath.IsAbs(settings.SingBoxPath) || !filepath.IsAbs(settings.EgressTestPath) ||
		settings.EgressTestPath == string(filepath.Separator) {
		return errors.New("egress profile test paths must be absolute and scoped")
	}
	allowancePath := filepath.Clean(settings.AllowancePath)
	notificationPath := filepath.Clean(settings.NotificationsPath)
	preferencePath := filepath.Clean(settings.PreferencesPath)
	accessControlPath := filepath.Clean(settings.AccessControlPath)
	usageLedgerPath := filepath.Clean(settings.UsageLedgerPath)
	for _, other := range []string{settings.EventsPath, settings.MessagesPath, settings.CallsPath,
		settings.CatalogPath, settings.EgressPath, settings.MessagesPath + ".cellular-operations",
		settings.AuthPath, settings.Public.TLSCert, settings.Public.TLSKey} {
		if allowancePath == filepath.Clean(other) {
			return errors.New("allowance path must not share another state database")
		}
		if notificationPath == filepath.Clean(other) || notificationPath == allowancePath {
			return errors.New("notification path must not share another state or credential file")
		}
		if preferencePath == filepath.Clean(other) || preferencePath == allowancePath || preferencePath == notificationPath {
			return errors.New("preference path must not share another state or credential file")
		}
		if accessControlPath == filepath.Clean(other) || accessControlPath == allowancePath || accessControlPath == notificationPath || accessControlPath == preferencePath {
			return errors.New("access control path must not share another state or credential file")
		}
		if usageLedgerPath == filepath.Clean(other) || usageLedgerPath == allowancePath || usageLedgerPath == notificationPath || usageLedgerPath == preferencePath || usageLedgerPath == accessControlPath {
			return errors.New("usage ledger path must not share another state or credential file")
		}
	}
	if settings.ProviderApply.Enabled {
		settings.ProviderApply.ProviderUser = strings.TrimSpace(settings.ProviderApply.ProviderUser)
		if settings.ProviderApply.ProviderUser == "" {
			settings.ProviderApply.ProviderUser = "mdd"
		}
		settings.ProviderApply.SystemctlPath = strings.TrimSpace(settings.ProviderApply.SystemctlPath)
		if settings.ProviderApply.SystemctlPath == "" {
			settings.ProviderApply.SystemctlPath = "/bin/systemctl"
		}
		paths := []*string{
			&settings.ProviderApply.SocketPath, &settings.ProviderApply.CandidateRoot,
			&settings.ProviderApply.StatePath, &settings.ProviderApply.EgressStatusPath,
			&settings.ProviderApply.EgressDesiredPath,
			&settings.ProviderApply.CurrentLink, &settings.ProviderApply.ReceiptPath,
			&settings.ProviderApply.ProviderBinary, &settings.ProviderApply.SystemctlPath,
		}
		for _, path := range paths {
			*path = filepath.Clean(strings.TrimSpace(*path))
			if !filepath.IsAbs(*path) || *path == string(filepath.Separator) {
				return errors.New("provider apply paths must be absolute and scoped")
			}
		}
	}
	if _, _, err := net.SplitHostPort(settings.Public.Listen); err != nil {
		return errors.New("public listen address must contain a valid port")
	}
	if !core.ValidateListenAddress(settings.Local.Listen) {
		return errors.New("local IPC listen address must use literal loopback or localhost")
	}
	if len(settings.Local.Token) < 32 {
		return errors.New("local IPC token must contain at least 32 bytes")
	}
	if settings.TTLSeconds == 0 {
		settings.TTLSeconds = 30
	}
	if settings.TTLSeconds < 1 || settings.TTLSeconds > 3600 {
		return errors.New("ttl_seconds must be between 1 and 3600")
	}
	if settings.TURN != nil {
		if _, err := parseTURNAllowedPrefixes(settings.TURN.AllowedPeerPrefixes); err != nil {
			return err
		}
	}
	return nil
}

func run(ctx context.Context, settings config) error {
	updateStore, err := systemupdate.Open(filepath.Join(filepath.Dir(settings.EventsPath), "update-state"))
	if err != nil {
		return err
	}
	updateAdmission, err := systemupdate.OpenAdmission(updateStore)
	if err != nil {
		return err
	}
	certificate, err := tls.LoadX509KeyPair(settings.Public.TLSCert, settings.Public.TLSKey)
	if err != nil {
		return fmt.Errorf("load TLS identity: %w", err)
	}
	authOptions := []adminauth.ManagerOption{}
	if settings.ProviderApply.Enabled {
		persister, err := adminauth.NewRemoteCredentialPersister(settings.ProviderApply.SocketPath, settings.Local.Token)
		if err != nil {
			return fmt.Errorf("configure administrator credential persistence: %w", err)
		}
		authOptions = append(authOptions, adminauth.WithCredentialPersister(persister))
	}
	auth, err := adminauth.NewManager(settings.AuthPath, true, nil, authOptions...)
	if err != nil {
		return fmt.Errorf("load administrator authentication: %w", err)
	}
	if len(auth.AgentToken()) < 32 {
		return errors.New("administrator authentication file has no valid Agent token")
	}
	accessControl, err := accesscontrol.Open(settings.AccessControlPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open access control store: %w", err)
	}
	defer accessControl.Close()
	if _, err := accessControl.EnsureBootstrapOwner(auth.Username()); err != nil {
		return fmt.Errorf("bootstrap owner principal: %w", err)
	}
	auth.SetPrincipalDirectory(accessControl)
	usageLedger, err := usageledger.Open(settings.UsageLedgerPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open usage ledger store: %w", err)
	}
	defer usageLedger.Close()
	policyGate := accesscontrol.NewPolicyGate(accessControl, usageLedger, time.Now)
	accessAPI, err := accesscontrol.NewHandler(accessControl)
	if err != nil {
		return err
	}
	usageAPI, err := usageledger.NewHandler(usageLedger, func(principalID string) map[string]usageledger.QuotaLimits {
		out := map[string]usageledger.QuotaLimits{}
		grants, _, active, gErr := accessControl.EffectiveGrants(principalID)
		if gErr != nil || !active {
			return out
		}
		for lid, g := range grants {
			out[lid] = g.UsageQuota
		}
		return out
	}, time.Now)
	if err != nil {
		return err
	}
	replay, err := events.NewReplay(time.Duration(settings.TTLSeconds) * time.Second)
	if err != nil {
		return fmt.Errorf("create state replay: %w", err)
	}
	store, err := events.OpenBoltStore(settings.EventsPath, 5*time.Second)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.ReplayInto(replay); err != nil {
		return fmt.Errorf("replay event store: %w", err)
	}
	eventLinePurger, err := events.NewLinePurger(store, replay)
	if err != nil {
		return err
	}
	messages, err := providermessages.OpenStore(settings.MessagesPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open message store: %w", err)
	}
	defer messages.Close()
	calls, err := callhistory.Open(settings.CallsPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open call history store: %w", err)
	}
	defer calls.Close()
	callAPI, err := callhistory.NewHandler(calls)
	if err != nil {
		return err
	}
	callAPI.SetAccessResolver(func(r *http.Request) (*callhistory.AccessFilter, bool) {
		pc, ok := adminauth.PrincipalFromContext(r.Context())
		if !ok || pc.IsOwner() {
			return nil, false
		}
		grants, _, active, gErr := accessControl.EffectiveGrants(pc.PrincipalID)
		if gErr != nil || !active {
			return &callhistory.AccessFilter{PrincipalID: pc.PrincipalID, Lines: map[string]callhistory.LineAccess{}}, true
		}
		lines := make(map[string]callhistory.LineAccess, len(grants))
		for lid, g := range grants {
			lines[lid] = callhistory.LineAccess{
				ViewHistory:         g.Capabilities.ViewHistory,
				ReceiveIncomingRing: g.Capabilities.Has(accesscontrol.CapReceiveIncomingRing),
			}
		}
		return &callhistory.AccessFilter{PrincipalID: pc.PrincipalID, Lines: lines}, true
	})
	cellularSMSOperations, err := cellularmessages.OpenOperationStore(settings.MessagesPath+".cellular-operations", 5*time.Second)
	if err != nil {
		return fmt.Errorf("open cellular SMS operation store: %w", err)
	}
	defer cellularSMSOperations.Close()
	catalog, err := linecatalog.Open(settings.CatalogPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open line catalog: %w", err)
	}
	defer catalog.Close()
	readerDetachJournal, err := core.OpenReaderDetachJournal(filepath.Join(filepath.Dir(settings.CatalogPath), "reader-detach-journal.json"))
	if err != nil {
		return fmt.Errorf("open reader detach journal: %w", err)
	}
	statusSampler, err := systemstatus.New(systemstatus.Config{
		Context: ctx, DataPath: filepath.Dir(settings.CatalogPath),
	})
	if err != nil {
		return fmt.Errorf("create system status sampler: %w", err)
	}
	statusAPI, err := systemstatus.NewHandler(statusSampler, time.Now)
	if err != nil {
		return err
	}
	statusSampler.Start()
	defer statusSampler.Close()
	preferenceStore, err := systempreferences.Open(settings.PreferencesPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open system preference store: %w", err)
	}
	defer preferenceStore.Close()
	preferenceAPI, err := systempreferences.NewHandler(preferenceStore)
	if err != nil {
		return err
	}
	egressStore, err := egressconfig.Open(settings.EgressPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open country exit store: %w", err)
	}
	defer egressStore.Close()
	allowanceStore, err := allowance.Open(settings.AllowancePath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open allowance store: %w", err)
	}
	defer allowanceStore.Close()
	notificationStore, err := notifications.Open(settings.NotificationsPath, 5*time.Second)
	if err != nil {
		return fmt.Errorf("open notification store: %w", err)
	}
	defer notificationStore.Close()
	notificationStore.SetEventAuthorizer(func(ownerPrincipalID, eventType, lineID string) bool {
		p, err := accessControl.GetPrincipal(ownerPrincipalID)
		if err != nil || p.Disabled {
			return false
		}
		if p.Role == adminauth.RoleOwner {
			return true
		}
		pc := adminauth.PrincipalContext{
			AccountID:     p.AccountID,
			PrincipalID:   p.ID,
			Username:      p.Username,
			Role:          p.Role,
			GrantRevision: p.GrantRevision,
		}
		switch eventType {
		case notifications.EventIncomingSMS:
			_, authErr := accessControl.AuthorizeLineCapability(pc, lineID, accesscontrol.CapReadReceivedSMS)
			return authErr == nil
		case notifications.EventIncomingCall:
			_, authErr := accessControl.AuthorizeLineCapability(pc, lineID, accesscontrol.CapReceiveIncomingRing)
			return authErr == nil
		default:
			// System/host/reminder/unrecoverable events are strictly owner-only.
			return false
		}
	})
	egressRouteSource := func() (egressconfig.Snapshot, egressstatus.Snapshot, string, error) {
		exits, err := egressStore.Snapshot()
		if err != nil {
			return egressconfig.Snapshot{}, egressstatus.Snapshot{}, "", err
		}
		expected := ""
		if desired, readErr := egressdesired.Read(settings.ProviderApply.EgressDesiredPath); readErr == nil && desired.EgressConfigRevision == exits.Revision {
			expected = desired.Generation
		}
		actual, _ := egressstatus.Load(settings.ProviderApply.EgressStatusPath)
		return exits, actual, expected, nil
	}
	notificationEngine, err := notifications.NewEngine(notifications.EngineConfig{
		Context: ctx, Store: notificationStore,
		Sender: notifications.HTTPSender{
			EgressStatusPath:  settings.ProviderApply.EgressStatusPath,
			EgressRouteSource: egressRouteSource,
		},
	})
	if err != nil {
		return err
	}
	notificationCoordinator, err := notifications.NewCoordinator(notifications.CoordinatorConfig{
		Recovery: store,
		Context:  ctx, Store: notificationStore, Engine: notificationEngine,
		SMS: messages, Calls: calls, SystemStatus: statusSampler, Catalog: catalog,
		Allowance: allowanceStore, Logf: log.Printf,
	})
	if err != nil {
		return err
	}
	if err := notificationEngine.BindVerifier(notificationCoordinator); err != nil {
		return err
	}
	notificationAPI, err := notifications.NewHandler(notificationStore, time.Now,
		func() { notificationEngine.ConfigChanged(); notificationCoordinator.Wake() }, notificationEngine.Wake)
	if err != nil {
		return err
	}
	defer notificationCoordinator.Close()
	imeiPoolAPI := linecatalog.NewIMEIPoolHandler(catalog)
	catalogSnapshot, err := linecatalog.NewSnapshotHandler(catalog, settings.Local.Token)
	if err != nil {
		return err
	}
	egressConfigAPI := egressconfig.NewHandler(egressStore)
	egressSnapshot, err := egressconfig.NewSnapshotHandler(egressStore, settings.Local.Token)
	if err != nil {
		return err
	}

	var agentTokens agentlink.TokenResolver = auth
	agents, err := agentlink.NewServer(agentTokens)
	if err != nil {
		return err
	}
	statusSampler.SetLinkAnomalySource(func(time.Time) systemstatus.LinkAnomalyCounters {
		disconnects, bursts, modemFlaps := agents.LinkAnomalyCounters()
		return systemstatus.LinkAnomalyCounters{
			AgentDisconnects: disconnects,
			AgentBurstDrops:  bursts,
			ModemFlaps:       modemFlaps,
		}
	})
	defaultAuthority := fmt.Sprintf("%x", sha256.Sum256([]byte("mdd-device-defaults-v1:"+settings.Local.Token)))
	if err := agents.SetDeviceDefaultsSource(func() (*agentlink.DeviceDefaults, error) {
		snapshot, err := preferenceStore.Snapshot()
		if err != nil {
			return nil, err
		}
		value := snapshot.Preferences.NewDeviceDefaults
		if value == nil {
			return nil, nil
		}
		template, signErr := (agentlink.DeviceDefaults{Authority: defaultAuthority, Revision: snapshot.Revision,
			ConnectionEnabled: value.ConnectionEnabled, VoWiFiEnabled: value.VoWiFiEnabled,
			FlightMode: value.FlightMode, RoamingEnabled: value.RoamingEnabled}).Authorize([]byte(settings.Local.Token))
		if signErr != nil {
			return nil, signErr
		}
		return &template, nil
	}); err != nil {
		return err
	}
	rawAdmission, err := rawmodem.NewAdmission(catalog, time.Now)
	if err != nil {
		return err
	}
	if err := agents.SetModemRouteAdmission(rawAdmission); err != nil {
		return err
	}
	cellularEvents, err := cellularevents.New(catalog, agents, messages, calls)
	if err != nil {
		return err
	}
	if err := agents.SetModemEventSink(cellularEvents); err != nil {
		return err
	}
	lineBootstrap, err := linebootstrap.New(catalog, agents, time.Now)
	if err != nil {
		return err
	}
	lineBootstrapAPI, err := linebootstrap.NewHandler(lineBootstrap)
	if err != nil {
		return err
	}
	agentMedia, err := agentmedia.NewBroker(agentTokens, nil, 0)
	if err != nil {
		return err
	}
	agentData, err := agentdata.NewBroker(agentTokens, nil)
	if err != nil {
		return err
	}
	agentUSBIP, err := agentusbip.NewBroker(agentTokens, nil, 0)
	if err != nil {
		return err
	}
	rawModems, err := rawmodem.New(rawmodem.Config{
		Admit:   updateAdmission.Enter,
		Context: ctx, Catalog: catalog, Agents: agents, Broker: agentUSBIP, Logf: log.Printf,
	})
	if err != nil {
		return err
	}
	defer rawModems.Close()
	rawModemAPI, err := rawmodem.NewHandler(catalog, agents, rawModems.Wake, time.Now)
	if err != nil {
		return err
	}
	cellularData, err := cellulardata.New(cellulardata.Config{Context: ctx, Catalog: catalog, Agents: agents, Broker: agentData, Budgets: egressStore, Admit: updateAdmission.Enter})
	if err != nil {
		return err
	}
	defer cellularData.Close()
	egressProfileTestAPI, err := egressprofiletest.NewHandlerWithXray(egressStore, settings.SingBoxPath, settings.XrayPath, settings.EgressTestPath, cellularData.ProbeCard)
	if err != nil {
		return err
	}
	egressDataToken, err := scopedtoken.Ensure(filepath.Join(filepath.Dir(settings.EventsPath), "egress-ipc-token"))
	if err != nil {
		return fmt.Errorf("initialize cellular egress IPC token: %w", err)
	}
	cellularDataIPC, err := cellulardata.NewInternalHandler(cellularData, egressDataToken)
	if err != nil {
		return err
	}
	cellularMedia, err := cellularmedia.New(cellularmedia.Config{
		Admit:   updateAdmission.Enter,
		Context: ctx, Auth: auth, Catalog: catalog, Agents: agents, Broker: agentMedia, Calls: calls, Incoming: calls,
		PolicyGate: policyGate,
	})
	if err != nil {
		return err
	}
	defer cellularMedia.Close()
	var turnMinter *turnrelay.CredentialMinter
	var turnServer *turnrelay.Server
	if settings.TURN != nil && len(settings.TURN.SharedSecret) >= 32 {
		turnMinter, err = turnrelay.NewCredentialMinter(settings.TURN.SharedSecret, settings.TURN.Realm, settings.TURN.URLs, time.Now)
		if err != nil {
			return fmt.Errorf("configure TURN credential minter: %w", err)
		}
		if settings.TURN.UDPListen != "" || settings.TURN.TCPListen != "" || settings.TURN.TLSListen != "" {
			relayIP := net.ParseIP(strings.TrimSpace(settings.TURN.RelayAddress))
			deniedIPs, deniedPrefixes, denyErr := parseTURNDeniedTargets(settings.Public.Listen, settings.TURN.DeniedIPs)
			if denyErr != nil {
				return denyErr
			}
			allowedPrefixes, allowErr := parseTURNAllowedPrefixes(settings.TURN.AllowedPeerPrefixes)
			if allowErr != nil {
				return allowErr
			}
			var turnTLS *tls.Config
			if settings.TURN.TLSListen != "" {
				turnTLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
			}
			turnServer, err = turnrelay.Start(turnrelay.ServerConfig{
				Minter:        turnMinter,
				RelayAddress:  relayIP,
				ListenAddress: settings.TURN.ListenAddress,
				UDPListenAddr: settings.TURN.UDPListen,
				TCPListenAddr: settings.TURN.TCPListen,
				TLSListenAddr: settings.TURN.TLSListen,
				TLSConfig:     turnTLS,
				Permission: turnrelay.PermissionConfig{
					DeniedIPs:            deniedIPs,
					DeniedPrefixes:       deniedPrefixes,
					AllowedPeerPrefixes:  allowedPrefixes,
					AllowLoopbackForTest: false,
				},
			})
			if err != nil {
				return fmt.Errorf("start embedded TURN relay: %w", err)
			}
			defer turnServer.Close()
		}
	}
	var turnCtrl signaling.TURNController
	if turnServer != nil {
		turnCtrl = turnServer
	}
	var hostedMedia *hostedmedia.Service
	signalingSvc, err := signaling.New(signaling.Config{
		Auth:   auth,
		Agents: agents,
		TURN:   turnCtrl,
		Now:    time.Now,
		OnHostPreflightReady: func(callID, mediaSessionID, _ string) {
			if hostedMedia != nil {
				hostedMedia.MarkWebRTCPreflightReady(callID, mediaSessionID)
			}
		},
		OnHostMediaLiveness: func(callID, mediaSessionID, transportTier string, at time.Time) {
			if hostedMedia != nil {
				hostedMedia.RecordWebRTCPeerLiveness(callID, mediaSessionID, transportTier, at)
			}
		},
		OnFallbackWSS: func(fbCtx context.Context, callID, mediaSessionID, principalID, reason string) (string, uint64, error) {
			if hostedMedia == nil {
				return "", 0, errors.New("hosted media unavailable")
			}
			return hostedMedia.FallbackToCoreWSSByCallID(fbCtx, callID, mediaSessionID, principalID, reason)
		},
	})
	if err != nil {
		return err
	}
	agents.SetMediaSignalSink(signalingSvc)

	var hostedTURN hostedmedia.TURNCredentialMinter
	if turnMinter != nil {
		hostedTURN = turnMinter
	}
	hostedMedia, err = hostedmedia.New(hostedmedia.Config{
		Admit:   updateAdmission.Enter,
		Context: ctx, Auth: auth, Catalog: catalog, Agents: agents, Broker: agentMedia, Calls: calls,
		Signaling: signalingSvc, TURN: hostedTURN, PolicyGate: policyGate,
	})
	if err != nil {
		return err
	}
	defer hostedMedia.Close()
	agents.SetOnAgentDisconnect(hostedMedia.OnAgentDisconnect)
	broker, err := agentlink.NewBrokerAPI(agents, settings.Local.Token, 30*time.Second)
	if err != nil {
		return err
	}
	providers, err := mediaauth.NewProviderDirectoryWithClock(time.Now, 30*time.Second)
	if err != nil {
		return err
	}
	registration, err := mediaauth.NewRegistrationHandler(providers, settings.Local.Token)
	if err != nil {
		return err
	}
	facts, err := providerfacts.NewHandler(providers, store, replay, settings.Local.Token, calls)
	if err != nil {
		return err
	}
	messageIngress, err := providermessages.NewHandler(providers, messages, settings.Local.Token)
	if err != nil {
		return err
	}
	messageAPI, err := providermessages.NewPublicHandler(messages)
	if err != nil {
		return err
	}
	messageAPI.SetAccessResolver(func(r *http.Request) (*providermessages.AccessFilter, bool) {
		pc, ok := adminauth.PrincipalFromContext(r.Context())
		if !ok || pc.IsOwner() {
			return nil, false
		}
		grants, _, active, gErr := accessControl.EffectiveGrants(pc.PrincipalID)
		if gErr != nil || !active {
			return &providermessages.AccessFilter{PrincipalID: pc.PrincipalID, Lines: map[string]providermessages.LineAccess{}}, true
		}
		lines := make(map[string]providermessages.LineAccess, len(grants))
		for lid, g := range grants {
			lines[lid] = providermessages.LineAccess{
				ReadReceivedSMS: g.Capabilities.ReadReceivedSMS,
				ViewHistory:     g.Capabilities.ViewHistory,
			}
		}
		return &providermessages.AccessFilter{PrincipalID: pc.PrincipalID, Lines: lines}, true
	})
	cellularSMS, err := cellularmessages.New(catalog, agents, messages, cellularSMSOperations)
	if err != nil {
		return err
	}
	cellularSMS.SetPolicyGate(policyGate)
	control, err := providercontrol.NewHandler(providers, catalog, nil,
		providercontrol.WithAdmission(updateAdmission.Enter),
		providercontrol.WithCallRecorder(calls), providercontrol.WithCardRouteResolver(agents),
		providercontrol.WithPolicyGate(policyGate),
		providercontrol.WithOutboundCallTimeout(func() (time.Duration, error) {
			snapshot, err := preferenceStore.Snapshot()
			return time.Duration(snapshot.Preferences.RingTimeoutSeconds) * time.Second, err
		}))
	if err != nil {
		return err
	}
	hostedCoordinator := core.NewHostedCoordinator(agents, catalog, messages, time.Now)
	hostedCoordinator.SetCallEventObserver(hostedMedia)
	agents.SetHostedLineAcceptor(hostedCoordinator)
	agents.SetTelephonyEventSink(hostedCoordinator)
	if err := control.BindHostedSMSDispatcher(hostedCoordinator); err != nil {
		return err
	}
	egressConfigAPI.SetHostOnlyCardChecker(func(cardID string) bool {
		if line, found, err := catalog.FindByCardID(cardID); err == nil && found && line.IsHostOnly() {
			return true
		}
		if summary, ok := agents.LiveCardClaims()[cardID]; ok && len(summary.HostedClaims) > 0 {
			return true
		}
		return false
	})
	allowanceService, err := allowance.New(allowanceStore, catalog, messages,
		allowance.RouteVerifierFunc(func(ctx context.Context, transport, lineID, cardID string) error {
			switch transport {
			case "vowifi":
				return control.VerifyMessageRoute(ctx, lineID, cardID)
			case "cellular":
				return cellularSMS.VerifyMessageRoute(lineID, cardID)
			default:
				return errors.New("unknown allowance message transport")
			}
		}))
	if err != nil {
		return err
	}
	allowanceAPI, err := allowance.NewHandler(allowanceService)
	if err != nil {
		return err
	}
	if err := control.BindAllowanceDispatchAuthorizer(allowanceService); err != nil {
		return err
	}
	if err := cellularSMS.BindAllowanceDispatchAuthorizer(allowanceService); err != nil {
		return err
	}
	var exitRecovery *runtimereconcile.ExitRecoveryConfig
	var egressClient *egressconfig.ApplyClient
	if settings.ProviderApply.Enabled {
		egressClient, err = egressconfig.NewApplyClient(settings.ProviderApply.SocketPath, settings.Local.Token)
		if err != nil {
			return err
		}
		exitRecovery = &runtimereconcile.ExitRecoveryConfig{Store: store, Config: egressStore, Apply: egressClient,
			DesiredPath: settings.ProviderApply.EgressDesiredPath, StatusPath: settings.ProviderApply.EgressStatusPath}
	}
	runtimeReconciler, err := runtimereconcile.New(runtimereconcile.Config{
		Admit: updateAdmission.Enter,
		ReconcileDefaultDrafts: func(ctx context.Context) error {
			done, err := updateAdmission.Enter()
			if err != nil {
				return err
			}
			defer done()
			return lineBootstrap.ReconcileDefaultDrafts(ctx, defaultAuthority, []byte(settings.Local.Token))
		},
		ContinuousRetry: func() (recovery.ContinuousRetry, error) {
			snapshot, err := preferenceStore.Snapshot()
			if err != nil {
				return recovery.ContinuousRetry{}, err
			}
			if snapshot.Preferences.Retry == nil {
				return recovery.DefaultContinuousRetry(), nil
			}
			return *snapshot.Preferences.Retry, nil
		},
		ExitRecovery: exitRecovery,
		Context:      ctx, Catalog: catalog, Agents: agents, Runtime: control,
		Store: store, Replay: replay, Logf: log.Printf,
	})
	if err != nil {
		return err
	}
	if err := control.BindRuntimeIntentRequester(runtimeReconciler); err != nil {
		return err
	}
	defer runtimeReconciler.Close()
	devicePresentation, err := core.OpenDevicePresentation(filepath.Join(filepath.Dir(settings.EventsPath), "device-presentation.db"))
	if err != nil {
		return err
	}
	defer devicePresentation.Close()
	euiccProfiles, err := euiccprofiles.New(agents,
		euiccprofiles.WithDownloadSafety(catalog, control),
		euiccprofiles.WithDeletionStore(store),
		euiccprofiles.WithLifecycleSource(devicePresentation),
	)
	if err != nil {
		return err
	}
	router, err := mediaauth.NewRouter(auth, providers, nil, 0)
	if err != nil {
		return err
	}
	router.SetAdmission(updateAdmission.Enter)
	baseActiveChecks := []func(string) (bool, error){
		store.ActiveExitRecovery,
		rawModemAPI.ActiveLine,
		calls.ActiveLine,
		router.ActiveLine,
		hostedMedia.ActiveLine,
		allowanceStore.ActiveLine,
		cellularData.ActiveLine,
	}
	lifecycleGuard := linecatalog.LifecycleGuardFunc(anyActiveLine(
		store.ActiveExitRecovery,
		func(lineID string) (bool, error) {
			_, current := providers.CurrentGeneration(lineID)
			return current, nil
		},
		rawModemAPI.ActiveLine,
		calls.ActiveLine,
		router.ActiveLine,
		hostedMedia.ActiveLine,
		allowanceStore.ActiveLine,
		notificationStore.ActiveLine,
		cellularData.ActiveLine,
	))
	catalogAPI := linecatalog.NewHandler(catalog, lifecycleGuard)
	lineDeletionAPI, err := linedeletion.NewHandler(linedeletion.Config{
		Catalog: catalog, Guard: lifecycleGuard, Notifications: notificationStore,
		Events: eventLinePurger, Allowance: allowanceStore, Messages: messages,
		SMSOperations: cellularSMSOperations, Calls: calls, MediaAuth: providers,
	})
	if err != nil {
		return err
	}
	operationAPI := linecatalog.NewOperationHandler(catalog)
	media, err := mediaproxy.NewHandler(router, nil, 5*time.Second, 0)
	if err != nil {
		return err
	}
	leases, err := mediaauth.NewLeaseHandler(router, providers, auth, mediaLeaseTTL)
	if err != nil {
		return err
	}
	leases.SetPolicyGate(policyGate)
	leases.SetCallActorLookup(func(lineID, callID string) (string, string, bool) {
		return calls.ActorForCall(lineID, "vowifi", callID)
	})
	callAdmissions, err := core.NewCallAdmissionsHandler(core.CallAdmissionsConfig{
		Auth:          auth,
		Catalog:       catalog,
		Hosted:        hostedMedia,
		MediaLeases:   leases,
		VoWiFiControl: control,
		CellularMedia: cellularMedia,
		Now:           time.Now,
	})
	if err != nil {
		return err
	}
	applyPreflight, err := providerapply.NewHandler(catalog, providers, settings.Local.Token, nil)
	if err != nil {
		return err
	}
	authHandler, err := adminauth.NewHandler(auth, adminauth.WithAgentCredentialInvalidator(func(agentID string) {
		agents.DisconnectAgent(agentID)
		agentMedia.DisconnectAgent(agentID)
		agentData.DisconnectAgent(agentID)
		agentUSBIP.DisconnectAgent(agentID)
	}), adminauth.WithAgentEnrollmentAdmission(agents.ReserveEnrollment))
	if err != nil {
		return err
	}
	ui, err := webui.New()
	if err != nil {
		return fmt.Errorf("load embedded WebUI: %w", err)
	}
	runtimeInfo := core.RuntimeInfoForBuild()
	if releaseVersion != "" {
		if semver.Canonical("v"+releaseVersion) != "v"+releaseVersion {
			return errors.New("invalid compiled release version")
		}
		runtimeInfo.BuildVersion = releaseVersion
	}
	runtimeInfo.StateTTL = settings.TTLSeconds
	runtimeInfo.Public.Listen = settings.Public.Listen
	if len(certificate.Certificate) == 0 {
		return errors.New("TLS identity contains no certificate")
	}
	if err := runtimeInfo.Public.DescribeCertificate(certificate.Certificate[0]); err != nil {
		return fmt.Errorf("describe TLS certificate: %w", err)
	}
	var providerApplyAPI http.Handler
	var defaultApplyClient *provideradmin.Client
	var webSettingsAPI http.Handler
	var hostModemAPI http.Handler
	var egressProbeAPI http.Handler
	var egressApplyAPI http.Handler
	var systemMaintenanceAPI http.Handler
	if settings.ProviderApply.Enabled {
		client, err := provideradmin.NewClient(settings.ProviderApply.SocketPath, settings.Local.Token)
		if err != nil {
			return err
		}
		providerApplyAPI, err = provideradmin.NewHandler(client)
		defaultApplyClient = client
		hostModemAPI = provideradmin.HostModemHandler(client)
		if err != nil {
			return err
		}
		webSettingsAPI, err = provideradmin.NewWebHandler(client, &provideradmin.WebSettings{Listen: settings.Public.Listen, TLSCert: settings.Public.TLSCert, TLSKey: settings.Public.TLSKey})
		if err != nil {
			return err
		}
		egressProbeAPI, err = egressprobe.NewHandler(settings.ProviderApply.EgressStatusPath, 8*time.Second)
		if err != nil {
			return err
		}
		egressApplyAPI, err = egressconfig.NewApplyHandler(egressClient)
		if err != nil {
			return err
		}
		baseURL, err := providerCoreAddress(settings.Local.Listen)
		if err != nil {
			return err
		}
		systemMaintenanceAPI, err = core.NewSystemMaintenanceHandler(coreMaintenanceClient{baseURL: baseURL, token: settings.Local.Token, client: &http.Client{Transport: &http.Transport{Proxy: nil}}})
		if err != nil {
			return err
		}
	}
	simPINAPI, err := core.NewSIMPINHandler(agents, catalog)
	if err != nil {
		return err
	}
	modemRecoveryAPI, err := core.NewModemRecoveryHandler(agents, catalog)
	if err != nil {
		fatalf("initialize modem recovery API: %v", err)
	}
	provisionAPI, err := core.NewProvisionHandler(agents, catalog)
	if err != nil {
		return err
	}
	reprovisionAPI, err := core.NewReprovisionHandler(agents, catalog)
	if err != nil {
		return err
	}
	provisionReconcileAPI, err := core.NewProvisionReconcileHandler(agents, catalog)
	if err != nil {
		return err
	}
	provisionReadbackAPI, err := core.NewProvisionReadbackHandler(agents, catalog)
	if err != nil {
		return err
	}
	lineBootstrap.SetDefaultProvisioner(func(ctx context.Context, candidate linebootstrap.Candidate, line linecatalog.Line, claimID string) error {
		if err := provisionAPI.AdvanceDefaultDraft(ctx, provisionReadbackAPI, candidate, line, claimID); err != nil {
			return err
		}
		if defaultApplyClient == nil {
			return nil
		}
		return provisionAPI.ApplyDefaultProvider(ctx, line.ID, claimID, defaultApplyClient)
	})
	readerReadbackAPI, err := core.NewReaderReadbackHandler(agents, catalog)
	if err != nil {
		return err
	}
	readerProvisionAPI, err := core.NewReaderProvisionHandler(agents, catalog)
	if err != nil {
		return err
	}
	backupAPI, err := systembackup.NewHandler([]systembackup.Source{
		{Name: "events.db", Read: store.Backup}, {Name: "messages.db", Read: messages.Backup},
		{Name: "calls.db", Read: calls.Backup},
		{Name: "usage-ledger.db", Read: usageLedger.Backup, Recovery: "append_only_v1; authoritative billing/quota ledger preserved across history deletions"},
		{Name: "access-control.json", Read: accessControl.BackupRedacted, Recovery: "redacted_v1; accounts, principals (password salts and hashes excluded), and line grants"},
		{Name: "catalog.json", Read: catalog.Backup, Recovery: "export_v2; lines including archived, defaults, IMEI pool/pending, runtime intent, raw bindings, lifecycle receipts; derived indexes must be rebuilt; APN passwords omitted; operation digest key excluded, receipts are reconciliation evidence only"},
		{Name: "cellular-sms-operations.db", Read: cellularSMSOperations.Backup, Recovery: "transactional operation records and deletion barriers; preserve unresolved receipts and tombstones; never an automatic send queue"},
		{Name: "egress.db", Read: egressStore.Backup}, {Name: "allowance.db", Read: allowanceStore.Backup},
		{Name: "notifications.db", Read: notificationStore.Backup}, {Name: "preferences.db", Read: preferenceStore.Backup},
		{Name: "device-presentation.db", Read: devicePresentation.Backup},
	}, time.Now)
	if err != nil {
		return err
	}
	repository := strings.TrimSpace(os.Getenv("MDD_UPDATE_REPOSITORY"))
	if repository == "" {
		repository = "lovitus/mdd-sim-gateway"
	}
	updateChecker, err := systemupdate.NewChecker(repository, runtimeInfo.BuildVersion, nil, func() (string, []updatenetwork.Route, error) {
		preferences, err := preferenceStore.Snapshot()
		if err != nil {
			return "", nil, err
		}
		selection := *preferences.Preferences.Updates
		var exits egressconfig.Snapshot
		var actual egressstatus.Snapshot
		expected := ""
		if selection.Mode != "direct" {
			exits, err = egressStore.Snapshot()
			if err != nil && selection.Mode == "library" {
				return "", nil, err
			}
			if desired, readErr := egressdesired.Read(settings.ProviderApply.EgressDesiredPath); readErr == nil && desired.EgressConfigRevision == exits.Revision {
				expected = desired.Generation
			}
			actual, _ = egressstatus.Load(settings.ProviderApply.EgressStatusPath)
		}
		routes, err := updatenetwork.Candidates(selection, exits, actual, expected)
		for index := range routes {
			routes[index].PolicyRevision = preferences.Revision
		}
		key := fmt.Sprintf("%d:%d:%s:%s", preferences.Revision, exits.Revision, expected, actual.DesiredGeneration)
		return key, routes, err
	})
	if err != nil {
		return err
	}
	updateAPI, err := systemupdate.NewHandler(updateChecker, updateStore)
	if err != nil {
		return err
	}
	instanceBytes := make([]byte, 16)
	if _, err := rand.Read(instanceBytes); err != nil {
		return err
	}
	coreDigest, err := currentCoreDigest()
	if err != nil {
		return err
	}
	updateMaintenance, err := systemupdate.NewMaintenanceOwner(updateStore, updateAdmission, core.UpdateMaintenanceRuntime{
		Catalog: catalog, Providers: providers, Agents: agents, EUICC: euiccProfiles,
		CheckMedia: func() error {
			if err := cellularMedia.UpdateBusy(); err != nil {
				return err
			}
			return hostedMedia.UpdateBusy()
		},
		Checks: baseActiveChecks,
	}, fmt.Sprintf("core-%x", instanceBytes), coreDigest)
	if err != nil {
		return err
	}
	registration.SetAdmission(updateMaintenance.Registration)
	publicHandler := core.NewServer(replay, nil,
		core.WithAdminAudit(preferenceStore, store),
		core.WithDevicePresentation(devicePresentation),
		core.WithWebUI(ui),
		core.WithAdminAuth(authHandler),
		core.WithManagementAuth(auth.Middleware),
		core.WithOwnerManagementAuth(auth.OwnerMiddleware),
		core.WithAccessControl(accessControl, accessAPI),
		core.WithUsageLedger(usageLedger, usageAPI),
		core.WithBrowserControl(auth),
		core.WithAgentLink(agents),
		core.WithSIMPIN(simPINAPI),
		core.WithModemRecovery(modemRecoveryAPI),
		core.WithProvision(provisionAPI),
		core.WithReprovision(reprovisionAPI),
		core.WithProvisionReconcile(provisionReconcileAPI),
		core.WithProvisionReadback(provisionReadbackAPI),
		core.WithReaderReadback(readerReadbackAPI),
		core.WithReaderProvision(readerProvisionAPI),
		core.WithSystemBackup(backupAPI),
		core.WithSystemMaintenance(systemMaintenanceAPI),
		core.WithSystemUpdate(updateAPI),
		core.WithAgentMedia(agentMedia),
		core.WithAgentData(agentData),
		core.WithAgentUSBIP(agentUSBIP),
		core.WithCellularData(cellularData),
		core.WithRawModem(rawModemAPI),
		core.WithCellularMedia(cellularMedia),
		core.WithHostedMedia(hostedMedia),
		core.WithCallAdmissions(callAdmissions),
		core.WithSignaling(signalingSvc),
		core.WithAgentFacts(agents),
		core.WithAgentMetadata(auth),
		core.WithAgentRestartBusyCheck(anyActiveLine(baseActiveChecks...)),
		core.WithResourceLifecycleGuard(core.ResourceLifecycleGuard{
			LineBusy:  anyActiveLine(baseActiveChecks...),
			EUICCBusy: func(string) error { return euiccProfiles.UpdateBusy() },
			ModemBusy: func(string) error {
				if err := cellularMedia.UpdateBusy(); err != nil {
					return err
				}
				if err := hostedMedia.UpdateBusy(); err != nil {
					return err
				}
				return agents.HostMaintenanceBusy()
			},
			AgentBusy: func(string) error {
				if err := agents.HostMaintenanceBusy(); err != nil {
					return err
				}
				if err := euiccProfiles.UpdateBusy(); err != nil {
					return err
				}
				if err := hostedMedia.UpdateBusy(); err != nil {
					return err
				}
				return cellularMedia.UpdateBusy()
			},
		}),
		core.WithModemPolicies(agents),
		core.WithProviderFacts(providers),
		core.WithRuntimeInfo(runtimeInfo),
		core.WithSystemStatus(statusAPI),
		core.WithSystemPreferences(preferenceAPI),
		core.WithNotifications(notificationAPI),
		core.WithMediaLeases(leases),
		core.WithBrowserMedia(media),
		core.WithVoWiFiControl(control),
		core.WithMessages(messages, messageAPI),
		core.WithCallHistory(callAPI),
		core.WithCellularMessages(cellularSMS),
		core.WithAllowance(allowanceAPI),
		core.WithEUICCProfiles(euiccProfiles),
		core.WithLineCatalog(catalog, catalogAPI),
		core.WithReaderDetachJournal(readerDetachJournal),
		core.WithLineDiagnostics(store),
		core.WithLineDeletion(lineDeletionAPI),
		core.WithExitRecovery(runtimeReconciler.RecoveryHandler()),
		core.WithOperationStatus(operationAPI),
		core.WithIMEIPool(imeiPoolAPI),
		core.WithLineBootstrap(lineBootstrapAPI),
		core.WithProviderApply(providerApplyAPI),
		core.WithWebSettings(webSettingsAPI),
		core.WithHostModemSettings(hostModemAPI),
		core.WithEgressProbe(egressProbeAPI),
		core.WithEgressProfileTest(egressProfileTestAPI),
		core.WithEgressConfig(egressConfigAPI, egressApplyAPI),
		core.WithEgressBundleSource(func() (core.EgressBundleStatus, error) {
			snapshot, err := egressStore.Snapshot()
			if err != nil {
				return core.EgressBundleStatus{}, err
			}
			bundle := core.EgressBundleStatus{
				Available:      true,
				ConfigEnabled:  snapshot.Config.Enabled,
				ConfigRevision: snapshot.Revision,
				Profiles:       make([]core.EgressBundleProfile, 0, len(snapshot.Config.Profiles)),
				Exits:          []core.EgressBundleExit{},
			}
			profileIDs := make([]string, 0, len(snapshot.Config.Profiles))
			for id := range snapshot.Config.Profiles {
				profileIDs = append(profileIDs, id)
			}
			sort.Strings(profileIDs)
			for _, id := range profileIDs {
				profile := snapshot.Config.Profiles[id]
				bundle.Profiles = append(bundle.Profiles, core.EgressBundleProfile{
					ID:   id,
					Name: profile.Name,
					Type: profile.Type,
				})
			}
			if desired, readErr := egressdesired.Read(settings.ProviderApply.EgressDesiredPath); readErr == nil && desired.EgressConfigRevision == snapshot.Revision {
				bundle.DesiredGeneration = desired.Generation
			}
			actual, loadErr := egressstatus.Load(settings.ProviderApply.EgressStatusPath)
			if loadErr == nil {
				if bundle.DesiredGeneration == "" {
					bundle.DesiredGeneration = actual.DesiredGeneration
				}
				bundle.Error = actual.Error
				countries := make([]string, 0, len(actual.Exits))
				for country := range actual.Exits {
					countries = append(countries, country)
				}
				sort.Strings(countries)
				for _, country := range countries {
					exit := actual.Exits[country]
					bundle.Exits = append(bundle.Exits, core.EgressBundleExit{
						Country:        country,
						Ready:          exit.Ready,
						Mode:           exit.Mode,
						Node:           exit.Node,
						CandidateCount: exit.CandidateCount,
						Error:          exit.Error,
					})
				}
			}
			return bundle, nil
		}),
		core.WithNotificationsSummarySource(notificationStore.Summary),
		core.WithSystemStatusSource(statusSampler.Snapshot),
	)
	calls.SetOnChange(publicHandler.NotifyStateChanged)
	calls.SetOnCallFinished(func(rec callhistory.Record) {
		if rec.EndedAt == nil {
			return
		}
		termState := usageledger.StateCompleted
		switch rec.Status {
		case "failed", "rejected", "missed":
			termState = usageledger.StateUnanswered
		case "ending_unknown":
			termState = usageledger.StateUncertain
		}
		_, _ = usageLedger.SettleCallByCarrierID(rec.LineID, rec.CallID, termState, "", rec.AnsweredAt, rec.EndedAt, *rec.EndedAt)
	})
	accessControl.OnRevocation(func(ev accesscontrol.RevocationEvent) {
		if ev.PrincipalDisabled {
			auth.RevokePrincipalSessions(ev.PrincipalID)
		}
		if ev.RevokeMedia {
			signalingSvc.RevokePrincipalLine(ev.PrincipalID, ev.LineID)
			router.RevokePrincipal(ev.PrincipalID, ev.LineID)
			hostedMedia.RevokePrincipal(ev.PrincipalID, ev.LineID, ev.HangupActiveCalls)
			cellularMedia.RevokePrincipal(ev.PrincipalID, ev.LineID, ev.HangupActiveCalls)
		}
		publicHandler.NotifyStateChanged()
	})
	localMux := http.NewServeMux()
	updateMaintenanceIPC, err := provideradmin.Authenticate(updateMaintenance, settings.Local.Token)
	if err != nil {
		return err
	}
	localMux.Handle(systemupdate.MaintenancePath, updateMaintenanceIPC)
	if settings.HostModem != nil {
		hostIdle, err := provideradmin.Authenticate(core.HostModemIdleHandler(settings.HostModem.AgentID, catalog, agents.Statuses,
			calls.ActiveLine, router.ActiveLine, hostedMedia.ActiveLine, cellularData.ActiveLine, rawModemAPI.ActiveLine), settings.Local.Token)
		if err != nil {
			return err
		}
		localMux.Handle(core.HostModemIdlePath, hostIdle)
		hostMaintenance, err := provideradmin.Authenticate(core.HostModemMaintenanceHandler(settings.HostModem.AgentID, agents), settings.Local.Token)
		if err != nil {
			return err
		}
		localMux.Handle(core.HostModemMaintenancePath, hostMaintenance)
	}
	updatePolicySnapshot, err := systempreferences.NewUpdatePolicyHandler(preferenceStore, settings.Local.Token)
	if err != nil {
		return err
	}
	localMux.Handle(updatenetwork.PolicyPath, updatePolicySnapshot)
	localMux.Handle(linecatalog.SnapshotIPCPath, catalogSnapshot)
	localMux.Handle(egressconfig.SnapshotIPCPath, egressSnapshot)
	localMux.Handle(cellulardata.InternalPath, cellularDataIPC)
	localMux.Handle("/v1/agent/aka", core.GuardLocalHostOnly(catalog, agents, broker))
	localMux.Handle(providerapply.Path, applyPreflight)
	localMux.Handle(providerapply.DrainPath, applyPreflight)
	localMux.Handle(providerapply.ResumePath, applyPreflight)
	localMux.Handle("/v1/media/providers", core.GuardLocalHostOnly(catalog, agents, registration))
	localMux.Handle("/v1/provider/facts", core.GuardLocalHostOnly(catalog, agents, facts))
	localMux.Handle("/v1/provider/messages", messageIngress)

	publicListener, err := net.Listen("tcp", settings.Public.Listen)
	if err != nil {
		return fmt.Errorf("listen public HTTPS: %w", err)
	}
	defer publicListener.Close()
	localListener, err := net.Listen("tcp", settings.Local.Listen)
	if err != nil {
		return errors.Join(fmt.Errorf("listen local IPC: %w", err), publicListener.Close())
	}
	defer localListener.Close()

	publicServer := &http.Server{
		Handler:           updateAdmission.HTTP(publicHandler),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	localServer := &http.Server{Handler: localMux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	errorsFromServers := make(chan error, 2)
	runtimeReconciler.Start()
	rawModems.Start()
	notificationCoordinator.Start()
	go serve(errorsFromServers, func() error { return publicServer.ServeTLS(publicListener, "", "") })
	go serve(errorsFromServers, func() error { return localServer.Serve(localListener) })

	var serveFailure error
	select {
	case <-ctx.Done():
	case serveFailure = <-errorsFromServers:
	}
	publicHandler.SetShuttingDown(true)
	shutdownContext, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	publicErr := publicServer.Shutdown(shutdownContext)
	localErr := localServer.Shutdown(shutdownContext)
	cancel()
	if serveFailure != nil {
		return errors.Join(serveFailure, publicErr, localErr)
	}
	return errors.Join(publicErr, localErr)
}

func runLegacyImport(arguments []string, output io.Writer) error {
	flags := flag.NewFlagSet("import-legacy", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "path to the 0600 mdd-core JSON configuration")
	sourcePath := flags.String("source", "", "path to the legacy config.yaml")
	egressDesiredPath := flags.String("egress-desired", "", "path to the legacy orchestrator desired.json")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if strings.TrimSpace(*configPath) == "" || strings.TrimSpace(*sourcePath) == "" ||
		strings.TrimSpace(*egressDesiredPath) == "" || flags.NArg() != 0 {
		return errors.New("-config, -source, and -egress-desired are required")
	}
	settings, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	lines, receipt, err := linecatalog.ReadLegacy(*sourcePath)
	if err != nil {
		return err
	}
	lines, receipt.EgressSourceSHA256, err = linecatalog.ApplyLegacyDesiredEgress(lines, *egressDesiredPath)
	if err != nil {
		return err
	}
	catalog, err := linecatalog.Open(settings.CatalogPath, 5*time.Second)
	if err != nil {
		return err
	}
	defer catalog.Close()
	if err := catalog.ImportEmpty(lines, receipt); err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(map[string]any{
		"status": "imported", "lines": receipt.LineCount, "source_sha256": receipt.SourceSHA256,
	})
}

func runEgressImport(arguments []string, output io.Writer) error {
	flags := flag.NewFlagSet("import-egress", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "path to the 0600 mdd-core JSON configuration")
	sourcePath := flags.String("source", "", "path to the legacy orchestrator desired.json")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if strings.TrimSpace(*configPath) == "" || strings.TrimSpace(*sourcePath) == "" || flags.NArg() != 0 {
		return errors.New("-config and -source are required")
	}
	settings, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	desired, receipt, err := egressconfig.ReadLegacy(*sourcePath)
	if err != nil {
		return err
	}
	store, err := egressconfig.Open(settings.EgressPath, 5*time.Second)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.ImportEmpty(desired, receipt); err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(map[string]any{
		"status": "imported", "profiles": len(desired.Profiles), "exits": len(desired.Exits),
		"source_sha256": receipt.SourceSHA256,
	})
}

func runNotificationsImport(arguments []string, output io.Writer) error {
	flags := flag.NewFlagSet("import-notifications", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "path to the 0600 mdd-core JSON configuration")
	sourcePath := flags.String("source", "", "path to the private legacy config.yaml")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if strings.TrimSpace(*configPath) == "" || strings.TrimSpace(*sourcePath) == "" || flags.NArg() != 0 {
		return errors.New("-config and -source are required")
	}
	settings, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	legacy, err := notifications.ReadLegacy(*sourcePath, time.Now().UTC())
	if err != nil {
		return err
	}
	store, err := notifications.Open(settings.NotificationsPath, 5*time.Second)
	if err != nil {
		return err
	}
	defer store.Close()
	config, imported, err := store.ImportLegacy(legacy)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(map[string]any{
		"status": "imported", "created": imported, "revision": config.Revision,
		"source_sha256": legacy.Proof.SourceSHA256, "warnings": legacy.Proof.Warnings,
		"channels": map[string]bool{
			"webhook": config.Webhook.Enabled, "telegram": config.Telegram.Enabled, "pushplus": config.PushPlus.Enabled,
		},
	})
}

func parseTURNDeniedTargets(publicListen string, rawDenied []string) ([]net.IP, []netip.Prefix, error) {
	var deniedIPs []net.IP
	var deniedPrefixes []netip.Prefix
	if pubHost, _, splitErr := net.SplitHostPort(strings.TrimSpace(publicListen)); splitErr == nil {
		if ip := net.ParseIP(strings.Trim(pubHost, "[]")); ip != nil && !ip.IsUnspecified() {
			deniedIPs = append(deniedIPs, ip)
		}
	}
	for _, raw := range rawDenied {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if ip := net.ParseIP(trimmed); ip != nil {
			deniedIPs = append(deniedIPs, ip)
		} else if prefix, pErr := netip.ParsePrefix(trimmed); pErr == nil {
			deniedPrefixes = append(deniedPrefixes, prefix)
		} else {
			return nil, nil, fmt.Errorf("invalid turn.denied_ips entry %q: must be IP or CIDR", raw)
		}
	}
	return deniedIPs, deniedPrefixes, nil
}

var forbiddenTURNAllowedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("::ffff:0:0/96"),
}

func parseTURNAllowedPrefixes(raw []string) ([]netip.Prefix, error) {
	var allowed []netip.Prefix
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(trimmed)
		if err != nil || !prefix.IsValid() {
			return nil, fmt.Errorf("invalid turn.allowed_peer_prefixes entry %q: must be valid CIDR", entry)
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("invalid turn.allowed_peer_prefixes entry %q: wildcard prefix is not allowed", entry)
		}
		masked := prefix.Masked()
		for _, forbidden := range forbiddenTURNAllowedPrefixes {
			if masked.Overlaps(forbidden) {
				return nil, fmt.Errorf("invalid turn.allowed_peer_prefixes entry %q: overlaps restricted prefix %s", entry, forbidden)
			}
		}
		allowed = append(allowed, masked)
	}
	return allowed, nil
}

func anyActiveLine(checks ...func(string) (bool, error)) func(string) (bool, error) {
	return func(lineID string) (bool, error) {
		for _, check := range checks {
			if check == nil {
				continue
			}
			if active, err := check(lineID); err != nil || active {
				return active, err
			}
		}
		return false, nil
	}
}

func serve(result chan<- error, function func() error) {
	err := function()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	result <- err
}

func fatalf(format string, arguments ...any) {
	log.Printf("mdd-core: "+format, arguments...)
	os.Exit(2)
}
