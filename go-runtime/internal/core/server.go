// Package core exposes typed state projections without granting the HTTP
// presentation layer any state-machine or recovery authority.
package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/notifications"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systemstatus"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	browserSchemaVersion         = 1
	defaultBrowserEvery          = 3 * time.Second
	defaultBrowserHeartbeatEvery = 30 * time.Second
	browserWriteTimeout          = 5 * time.Second
	browserAuthClose             = websocket.StatusCode(4401)
)

var (
	browserHeartbeatEvery      = defaultBrowserHeartbeatEvery
	emptyDeviceProjectionsHash = sha256.Sum256([]byte("[]"))
)

// AuthDeps groups operator session verification, role/access control, and admin audit dependencies.
type AuthDeps struct {
	audit         *adminAudit
	auth          func(http.Handler) http.Handler
	ownerAuth     func(http.Handler) http.Handler
	browser       BrowserSessionVerifier
	accessControl *accesscontrol.Store
	accessAPI     http.Handler
	usageLedger   *usageledger.Store
	usageAPI      http.Handler
}

// LineDeps groups line catalog, event replay, allowance, and provider lifecycle dependencies.
type LineDeps struct {
	replay        *events.Replay
	eventStore    *events.BoltStore
	catalog       *linecatalog.Store
	catalogAPI    http.Handler
	lineDeletion  http.Handler
	imeiPool      http.Handler
	lineBootstrap http.Handler
	operationAPI  http.Handler
	providerApply http.Handler
	providers     ProviderFacts
	allowance     http.Handler
}

// DeviceDeps groups Agent inventory, policy, SIM PIN, provisioning, and eUICC dependencies.
type DeviceDeps struct {
	agents             AgentFacts
	agentMetadata      AgentMetadataSource
	modemPolicies      ModemPolicyRuntime
	devicePresentation *DevicePresentation
	simPIN             http.Handler
	provision          http.Handler
	reprovision        http.Handler
	provisionReadback  http.Handler
	provisionReconcile http.Handler
	readerReadback     http.Handler
	readerProvision    http.Handler
	modemRecovery      http.Handler
	rawModem           http.Handler
	euiccProfiles      http.Handler
	agentRestart       http.Handler
	agentRestartBusy   func(string) (bool, error)
	cardLifecycleBusy  func(string) (bool, error)
	lifecycleGuard     *ResourceLifecycleGuard
	// readerDetachJournal durably records reader-detach drain intent (H12).
	readerDetachJournal *ReaderDetachJournal
}

// MediaDeps groups call, SMS, cellular data, and media control dependencies.
type MediaDeps struct {
	control        http.Handler
	messages       *providermessages.Store
	messageAPI     http.Handler
	cellularSMS    http.Handler
	callHistory    http.Handler
	cellularData   http.Handler
	cellularCalls  CellularCallFacts
	hostedCalls    HostedCallFacts
	callAdmissions http.Handler
	signaling      http.Handler
}

// SystemDeps groups host status, preferences, backup, update, and notification dependencies.
type SystemDeps struct {
	runtimeInfo          *RuntimeInfo
	systemStatus         http.Handler
	systemStatusSource   func(time.Time) systemstatus.Snapshot
	preferences          http.Handler
	webSettings          http.Handler
	hostModemSettings    http.Handler
	systemBackup         http.Handler
	systemMaintenance    http.Handler
	systemUpdate         http.Handler
	notifications        http.Handler
	notificationsSummary func() (notifications.StoreSummary, error)
	readinessChecks      []ReadinessCheck
}

// EgressDeps groups country-exit config, apply, probe, and recovery dependencies.
type EgressDeps struct {
	exitRecovery       http.Handler
	egressProbe        http.Handler
	egressProfileTest  http.Handler
	egressConfig       http.Handler
	egressApply        http.Handler
	egressBundleSource func() (EgressBundleStatus, error)
}

type Server struct {
	AuthDeps
	LineDeps
	DeviceDeps
	MediaDeps
	SystemDeps
	EgressDeps

	startedAt                 time.Time
	shuttingDown              atomic.Bool
	browserWSClients          atomic.Int64
	mobileWSClients           atomic.Int64
	mobileMu                  sync.Mutex
	mobileAt                  time.Time
	mobileCached              mobileData
	now                       func() time.Time
	mux                       *http.ServeMux
	browserEvery              time.Duration
	browserHeartbeatEvery     time.Duration
	deviceProjectionMu        sync.Mutex
	lifecycleMutateMu         sync.Mutex
	lifecycleBeforeCommitHook func()
	lifecycleAfterVerifyHook  func()
	policyCacheMu             sync.RWMutex
	policyCache               map[string]policyCacheEntry
	policyVersion             atomic.Uint64
	agentCredEpoch            atomic.Uint64
	deviceProjCacheMu         sync.Mutex
	deviceProjValid           bool
	deviceProjRev             uint64
	deviceProjHash            [sha256.Size]byte
	deviceProjDevices         []DeviceProjection
	deviceProjRemoved         []string
	wake                      *wssWakeHub
}

type AgentFacts interface {
	Statuses() []agentlink.ConnectionStatus
	Status(string) (agentlink.ConnectionStatus, bool)
}

type ModemPolicyRuntime interface {
	ExecuteModemPolicyCommand(context.Context, agentlink.ModemPolicyCommand) (agentlink.ModemPolicyResponse, error)
}

// ModemPolicyView exposes the Core-owned durable policy projection. Device
// inventory may arrive from an Agent on a later heartbeat, so Core overlays
// this view to prevent a successful mutation from being replaced by stale
// Agent policy bytes in an immediate read.
type policyCacheEntry struct {
	Policy               agentlink.ModemPolicyFact
	ProcessGeneration    string
	SIMSessionGeneration string
}

type BrowserSessionVerifier interface {
	VerifyBrowserSession(context.Context, *http.Request) (string, error)
}

type ProviderFacts interface {
	CurrentGeneration(string) (string, bool)
}

type CellularCallFacts interface {
	IncomingCalls() ([]cellularmedia.IncomingCallView, error)
}

type HostedCallFacts interface {
	IncomingCalls() []hostedmedia.IncomingCallView
	LineQuarantined(lineID string) bool
}

type BrowserSnapshot struct {
	Type                  string                           `json:"type"`
	SchemaVersion         int                              `json:"schema_version"`
	Sequence              uint64                           `json:"sequence"`
	At                    time.Time                        `json:"at"`
	Projection            string                           `json:"projection,omitempty"`
	PrincipalID           string                           `json:"principal_id,omitempty"`
	Role                  string                           `json:"role,omitempty"`
	GrantRevision         uint64                           `json:"grant_revision,omitempty"`
	Complete              bool                             `json:"complete"`
	Lines                 []events.LineProjection          `json:"lines"`
	HostedLines           []HostedLineProjection           `json:"hosted_lines,omitempty"`
	Agents                []agentlink.ConnectionStatus     `json:"agents"`
	Messages              []providermessages.Record        `json:"messages,omitempty"`
	Catalog               linecatalog.Snapshot             `json:"catalog"`
	Devices               []DeviceProjection               `json:"devices,omitempty"`
	ConfirmedRemovedCards []string                         `json:"confirmed_removed_cards,omitempty"`
	CellularCalls         []cellularmedia.IncomingCallView `json:"cellular_calls,omitempty"`
	CellularCallError     string                           `json:"cellular_call_error,omitempty"`
	HostedCalls           []hostedmedia.IncomingCallView   `json:"hosted_calls,omitempty"`
	VoiceRoutes           []VoiceRouteDescriptor           `json:"voice_routes,omitempty"`
}

type browserEnvelope struct {
	Type          string    `json:"type"`
	SchemaVersion int       `json:"schema_version"`
	Sequence      uint64    `json:"sequence"`
	At            time.Time `json:"at"`
}

type Option func(*Server)

// WithWebUI mounts a presentation-only handler on Core's public listener.
// The UI receives no state-machine authority and must use the same typed,
// authenticated API and WebSocket contracts as any other browser client.
func WithWebUI(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			for _, pattern := range []string{
				"GET /{$}", "GET /index.html", "GET /logo.svg", "GET /assets/", "GET /licenses/",
				"GET /overview", "GET /devices", "GET /imeis", "GET /calls", "GET /messages",
				"GET /esim", "GET /egress", "GET /notifications", "GET /settings", "GET /diagnostics",
			} {
				server.mux.Handle(pattern, handler)
			}
		}
	}
}

// WithBrowserMedia mounts the transparent media relay on the same public
// listener as Core's HTTP API. Authentication remains owned by the handler.
func WithBrowserMedia(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.mux.Handle("GET /api/browser-media/{sessionID}/ws", handler)
		}
	}
}

// WithAdminAuth mounts the existing administrator API contract on Core's
// public listener. The handler owns credentials, cookies, sessions and CSRF.
func WithAdminAuth(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.mux.Handle("/api/auth/", handler)
		}
	}
}

func WithAgentLink(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.mux.Handle("GET /v1/agent/ws", handler)
		}
	}
}

// WithSIMPIN mounts the dedicated SIM PIN mutation endpoint. Credentials are
// forwarded only through the typed Agent link and never persisted by Core.
func WithSIMPIN(handler http.Handler) Option { return func(server *Server) { server.simPIN = handler } }

func WithProvision(handler http.Handler) Option {
	return func(server *Server) { server.provision = handler }
}

func WithReprovision(handler http.Handler) Option {
	return func(server *Server) { server.reprovision = handler }
}

func WithProvisionReconcile(handler http.Handler) Option {
	return func(server *Server) { server.provisionReconcile = handler }
}

func WithProvisionReadback(handler http.Handler) Option {
	return func(server *Server) { server.provisionReadback = handler }
}

func WithReaderReadback(handler http.Handler) Option {
	return func(server *Server) { server.readerReadback = handler }
}

func WithReaderProvision(handler http.Handler) Option {
	return func(server *Server) { server.readerProvision = handler }
}

func WithModemRecovery(handler http.Handler) Option {
	return func(server *Server) { server.modemRecovery = handler }
}

func WithSystemBackup(handler http.Handler) Option {
	return func(server *Server) { server.systemBackup = handler }
}

func WithSystemMaintenance(handler http.Handler) Option {
	return func(server *Server) { server.systemMaintenance = handler }
}

func WithAgentRestart(handler http.Handler) Option {
	return func(server *Server) { server.agentRestart = handler }
}

func WithAgentRestartBusyCheck(check func(string) (bool, error)) Option {
	return func(server *Server) { server.agentRestartBusy = check }
}

func WithCardLifecycleBusyCheck(check func(string) (bool, error)) Option {
	return func(server *Server) { server.cardLifecycleBusy = check }
}

// ResourceLifecycleGuard verifies that a resource has no active calls, SMS,
// media leases, eUICC mutations, or host maintenance leases before destructive
// confirm_remove transitions are allowed.
type ResourceLifecycleGuard struct {
	LineBusy  func(lineID string) (bool, error)
	EUICCBusy func(eid string) error
	ModemBusy func(equipmentID string) error
	AgentBusy func(agentID string) error
}

func WithResourceLifecycleGuard(guard ResourceLifecycleGuard) Option {
	return func(server *Server) {
		g := guard
		server.lifecycleGuard = &g
		if g.LineBusy != nil {
			server.cardLifecycleBusy = g.LineBusy
		}
	}
}

func WithSystemUpdate(handler http.Handler) Option {
	return func(server *Server) { server.systemUpdate = handler }
}

// WithAgentMedia mounts the Agent-originated PCM connection beside the Agent
// control route on the same public HTTPS/WSS listener.
func WithAgentMedia(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.mux.Handle("GET /v1/agent/media/ws", handler)
		}
	}
}

func WithAgentData(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.mux.Handle("GET /v1/agent/data/ws", handler)
		}
	}
}

// WithAgentUSBIP mounts the one-time raw USB/IP byte-stream broker on the
// same public TLS listener. No device is exposed merely by mounting it: an
// exact, short-lived Core reservation is still required for every stream.
func WithAgentUSBIP(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.mux.Handle("GET /v1/agent/usbip/ws", handler)
		}
	}
}

// WithCellularMedia mounts browser cellular-media preparation, duplex WSS,
// and exact call control on the same public listener. The handler owns its
// cookie/CSRF capabilities and 10-second call lease boundary.
func WithCellularMedia(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			if facts, ok := handler.(CellularCallFacts); ok {
				server.cellularCalls = facts
			}
			server.mux.Handle("/v1/cellular/media/leases", handler)
			server.mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", handler)
			server.mux.Handle("GET /v1/lines/{lineID}/cellular/calls/{operation}", handler)
			server.mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", handler)
		}
	}
}

// WithHostedMedia mounts the Agent-hosted browser voice media relay WebSocket
// (/api/hosted-browser-media/{sessionID}/ws) and wires live hosted incoming
// call state into /v1/browser/ws and /v1/mobile/ws.
func WithHostedMedia(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			if facts, ok := handler.(HostedCallFacts); ok {
				server.hostedCalls = facts
			}
			server.mux.Handle("GET /api/hosted-browser-media/{sessionID}/ws", handler)
		}
	}
}

// WithCallAdmissions mounts the additive lean 5-endpoint /v1/calls/admissions
// facade across core_vowifi, core_cellular, and agent_hosted without modifying
// any legacy voice/media endpoints.
func WithCallAdmissions(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.callAdmissions = handler
			server.mux.Handle("POST /v1/calls/admissions", handler)
			server.mux.Handle("GET /v1/calls/admissions/{admissionID}", handler)
			server.mux.Handle("POST /v1/calls/admissions/{admissionID}/commit", handler)
			server.mux.Handle("POST /v1/calls/admissions/{admissionID}/actions", handler)
			server.mux.Handle("DELETE /v1/calls/admissions/{admissionID}", handler)
		}
	}
}

// WithSignaling mounts Core's dedicated call-scoped GET /v1/signaling/ws
// endpoint while keeping /ws, /v1/browser/ws, and /v1/mobile/ws strictly
// read-only snapshots with zero signaling secrets or TURN credentials.
func WithSignaling(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.signaling = handler
			server.mux.Handle("GET /v1/signaling/ws", handler)
		}
	}
}

func WithAgentFacts(facts AgentFacts) Option {
	return func(server *Server) { server.agents = facts }
}

func WithModemPolicies(runtime ModemPolicyRuntime) Option {
	return func(server *Server) { server.modemPolicies = runtime }
}

func WithProviderFacts(facts ProviderFacts) Option {
	return func(server *Server) { server.providers = facts }
}

// WithEgressProbe mounts explicit, read-only country-exit status and active
// end-to-end UDP diagnostics. The handler cannot apply routes or recover a
// provider and therefore remains separate from Provider apply authority.
func WithEgressProbe(handler http.Handler) Option {
	return func(server *Server) { server.egressProbe = handler }
}

func WithEgressProfileTest(handler http.Handler) Option {
	return func(server *Server) { server.egressProfileTest = handler }
}

// WithEgressConfig mounts the durable desired country-exit library separately
// from the explicit privileged apply boundary. Saving never changes live routes.
func WithEgressConfig(configHandler, applyHandler http.Handler) Option {
	return func(server *Server) {
		server.egressConfig = configHandler
		server.egressApply = applyHandler
	}
}

func WithRuntimeInfo(info RuntimeInfo) Option {
	return func(server *Server) {
		copy := info
		if info.Public.Certificate != nil {
			certificate := *info.Public.Certificate
			certificate.DNSNames = append([]string{}, certificate.DNSNames...)
			if certificate.SelfSigned != nil {
				value := *certificate.SelfSigned
				certificate.SelfSigned = &value
			}
			copy.Public.Certificate = &certificate
		}
		server.runtimeInfo = &copy
	}
}

// WithSystemStatus mounts the cached, read-only host/release/systemd status
// projection. The handler has no service-management or recovery authority.
func WithSystemStatus(handler http.Handler) Option {
	return func(server *Server) { server.systemStatus = handler }
}

// WithSystemPreferences mounts small durable product-wide settings. The
// handler owns CAS persistence but has no hardware or lifecycle authority.
func WithSystemPreferences(handler http.Handler) Option {
	return func(server *Server) { server.preferences = handler }
}

func WithWebSettings(handler http.Handler) Option {
	return func(server *Server) { server.webSettings = handler }
}

func WithHostModemSettings(handler http.Handler) Option {
	return func(server *Server) { server.hostModemSettings = handler }
}

type AgentMetadataSource interface {
	AgentMetadataFor(agentID string) (label, region, notes string)
}

func WithAgentMetadata(source AgentMetadataSource) Option {
	return func(server *Server) { server.agentMetadata = source }
}

func WithDevicePresentation(store *DevicePresentation) Option {
	return func(server *Server) { server.devicePresentation = store }
}

// WithNotifications mounts durable outbound notification config, tests and
// delivery receipts. The handler has no authority over calls, SMS, hardware,
// Provider lifecycle or recovery state.
func WithNotifications(handler http.Handler) Option {
	return func(server *Server) { server.notifications = handler }
}

// WithBrowserControl exposes one authenticated, same-origin state stream on
// Core's existing public listener. Browser mutations remain on the existing
// CSRF-protected HTTP contract until their idempotency semantics are migrated.
func WithBrowserControl(verifier BrowserSessionVerifier) Option {
	return func(server *Server) { server.browser = verifier }
}

// WithVoWiFiControl mounts authenticated, CSRF-protected HTTP mutations on
// the same public listener as Agent, browser-state and media WebSockets.
func WithVoWiFiControl(handler http.Handler) Option {
	return func(server *Server) { server.control = handler }
}

// WithMessages mounts the authenticated message history on Core's existing
// public listener and includes a bounded recent window in the existing browser
// state stream. It does not create a second browser socket.
func WithMessages(store *providermessages.Store, handler http.Handler) Option {
	return func(server *Server) {
		server.messages = store
		server.messageAPI = handler
	}
}

// WithCellularMessages mounts typed Agent-backed SMS list/send operations on
// the existing public listener. Core's management middleware supplies the
// same cookie/CSRF contract used by VoWiFi message submission.
func WithCellularMessages(handler http.Handler) Option {
	return func(server *Server) { server.cellularSMS = handler }
}

// WithAllowance mounts durable, administrator-authored allowance snapshots
// and explicit query intents. The handler never sends an SMS itself.
func WithAllowance(handler http.Handler) Option {
	return func(server *Server) { server.allowance = handler }
}

func WithCallHistory(handler http.Handler) Option {
	return func(server *Server) { server.callHistory = handler }
}

// WithCellularData mounts explicit, quota-limited borrowing sessions. The
// handler owns its ephemeral SOCKS listener and Agent flow capabilities.
func WithCellularData(handler http.Handler) Option {
	return func(server *Server) { server.cellularData = handler }
}

// WithRawModem mounts the explicit adapted/raw whole-modem binding. The
// handler re-resolves a live exact Agent+equipment+ICCID candidate before it
// writes intent; the presentation layer cannot submit transport identities.
func WithRawModem(handler http.Handler) Option {
	return func(server *Server) { server.rawModem = handler }
}

// WithEUICCProfiles mounts current multi-reader inventory and reversible
// profile state changes. The management middleware supplies auth and CSRF;
// the handler never owns a PC/SC reader or caches a hardware state machine.
func WithEUICCProfiles(handler http.Handler) Option {
	return func(server *Server) { server.euiccProfiles = handler }
}

// WithLineCatalog mounts the read-only desired-line catalog. Runtime mutations
// remain separate; catalog entries never carry observed health or generations.
func WithLineCatalog(store *linecatalog.Store, handler http.Handler) Option {
	return func(server *Server) {
		server.catalog = store
		server.catalogAPI = handler
	}
}

func WithLineDeletion(handler http.Handler) Option {
	return func(server *Server) { server.lineDeletion = handler }
}

func WithLineDiagnostics(store *events.BoltStore) Option {
	return func(server *Server) { server.eventStore = store }
}

// WithIMEIPool mounts presentation-identity CRUD and atomic line bindings.
// The handler mutates only catalog desired state; Provider apply remains an
// explicit, separate administrator action.
func WithIMEIPool(handler http.Handler) Option {
	return func(server *Server) { server.imeiPool = handler }
}

// WithLineBootstrap mounts the live-card candidate projection and explicit
// disabled-draft creation endpoint. The handler has no runtime or Provider
// authority and is protected by the normal management auth/CSRF middleware.
func WithLineBootstrap(handler http.Handler) Option {
	return func(server *Server) { server.lineBootstrap = handler }
}

// WithOperationStatus mounts the redacted, read-only operation receipt view.
func WithOperationStatus(handler http.Handler) Option {
	return func(server *Server) { server.operationAPI = handler }
}

// WithProviderApply mounts the explicit administrator-triggered provider
// configuration transaction. The handler is a typed proxy to the local
// privileged helper; Core itself remains unprivileged.
func WithProviderApply(handler http.Handler) Option {
	return func(server *Server) { server.providerApply = handler }
}

// WithMediaLeases mounts the authenticated browser HTTP endpoint that creates
// and revokes opaque capabilities consumed by the media WebSocket route.
func WithMediaLeases(handler http.Handler) Option {
	return func(server *Server) {
		if handler != nil {
			server.mux.Handle("/v1/media/leases", handler)
		}
	}
}

// WithManagementAuth protects Core's scoped communication & management API
// while leaving health, Agent and media endpoints to their own narrower
// authentication. Owner-only routes additionally enforce owner role via
// protectOwner (fail-closed).
func WithManagementAuth(middleware func(http.Handler) http.Handler) Option {
	return func(server *Server) { server.auth = middleware }
}

// WithOwnerManagementAuth installs an explicit owner-only middleware for all
// admin/hardware/topology/provisioning/eSIM/egress/backup/access/ledger routes.
func WithOwnerManagementAuth(middleware func(http.Handler) http.Handler) Option {
	return func(server *Server) { server.ownerAuth = middleware }
}

// WithAccessControl wires durable multi-user Accounts, Principals, LineGrants,
// and owner-only /v1/access/* CRUD endpoints.
func WithAccessControl(store *accesscontrol.Store, handler http.Handler) Option {
	return func(server *Server) {
		server.accessControl = store
		server.accessAPI = handler
	}
}

// WithUsageLedger wires the append-only usage ledger and /v1/usage/{ledger,me}
// read endpoints.
func WithUsageLedger(store *usageledger.Store, handler http.Handler) Option {
	return func(server *Server) {
		server.usageLedger = store
		server.usageAPI = handler
	}
}

func NewServer(replay *events.Replay, now func() time.Time, options ...Option) *Server {
	if now == nil {
		now = time.Now
	}
	server := &Server{LineDeps: LineDeps{replay: replay}, startedAt: now().UTC(), now: now, mux: http.NewServeMux(), browserEvery: defaultBrowserEvery,
		policyCache: make(map[string]policyCacheEntry)}
	server.wake = newWSSWakeHub(server)
	for _, option := range options {
		if option != nil {
			option(server)
		}
	}
	if server.readerDetachJournal == nil {
		server.readerDetachJournal = NewMemoryReaderDetachJournal()
	}
	server.mux.HandleFunc("GET /healthz", server.health)
	server.mux.HandleFunc("GET /readyz", server.readyz)
	server.mux.Handle("GET /metrics", server.protectOwner(http.HandlerFunc(server.metrics)))
	server.mux.Handle("GET /v1/openapi.json", server.protectOwner(http.HandlerFunc(server.openAPI)))
	server.mux.Handle("GET /v1/lines", server.protectScoped(http.HandlerFunc(server.lines)))
	if server.audit != nil {
		server.mux.Handle("GET /v1/system/audit", server.protectOwner(http.HandlerFunc(server.auditHistory)))
	}
	server.mux.Handle("GET /v1/lines/{lineID}", server.protectScoped(http.HandlerFunc(server.line)))
	server.mux.Handle("GET /v1/lines/{lineID}/availability", server.protectScoped(http.HandlerFunc(server.lineAvailability)))
	if server.exitRecovery != nil {
		server.mux.Handle("GET /v1/lines/{lineID}/recovery", server.protectOwner(server.guardHostOnlyLine(server.exitRecovery)))
		server.mux.Handle("POST /v1/lines/{lineID}/recovery", server.protectOwner(server.guardHostOnlyLine(server.exitRecovery)))
	}
	server.mux.Handle("GET /v1/agents", server.protectOwner(http.HandlerFunc(server.agentList)))
	server.mux.Handle("GET /v1/agents/{agentID}", server.protectOwner(http.HandlerFunc(server.agent)))
	server.mux.Handle("GET /v1/devices", server.protectOwner(http.HandlerFunc(server.devices)))
	server.mux.Handle("GET /v1/resources/lifecycle", server.protectOwner(http.HandlerFunc(server.resourceLifecycle)))
	server.mux.Handle("GET /v1/resources/{kind}/{resourceID}/lifecycle", server.protectOwner(http.HandlerFunc(server.resourceLifecycleItem)))
	server.mux.Handle("POST /v1/resources/{kind}/{resourceID}/lifecycle", server.protectOwner(http.HandlerFunc(server.mutateResourceLifecycle)))
	if server.catalog != nil {
		server.mux.Handle("PUT /v1/catalog/defaults", server.protectOwner(linecatalog.NewDefaultsHandler(server.catalog)))
	}
	server.mux.Handle("POST /v1/devices/{deviceID}/hide", server.protectOwner(http.HandlerFunc(server.hideDevice)))
	server.mux.Handle("GET /v1/devices/{deviceID}/policy", server.protectOwner(http.HandlerFunc(server.devicePolicy)))
	server.mux.Handle("PATCH /v1/devices/{deviceID}/policy", server.protectOwner(http.HandlerFunc(server.devicePolicy)))
	server.mux.Handle("GET /v1/devices/{deviceID}/profiles", server.protectOwner(http.HandlerFunc(server.deviceProfiles)))
	server.mux.Handle("PUT /v1/devices/{deviceID}/profiles", server.protectOwner(http.HandlerFunc(server.deviceProfiles)))
	server.mux.Handle("GET /v1/system/runtime", server.protectOwner(http.HandlerFunc(server.runtime)))
	if server.systemStatus != nil {
		server.mux.Handle("GET /v1/system/status", server.protectOwner(server.systemStatus))
	}
	server.mux.Handle("GET /v1/diagnostics/support-bundle", server.protectOwner(http.HandlerFunc(server.supportBundle)))
	if server.preferences != nil {
		server.mux.Handle("GET /v1/system/preferences", server.protectOwner(server.preferences))
		server.mux.Handle("PATCH /v1/system/preferences", server.protectOwner(server.preferences))
	}
	if server.webSettings != nil {
		server.mux.Handle("GET /v1/system/web", server.protectOwner(server.webSettings))
		server.mux.Handle("PUT /v1/system/web", server.protectOwner(server.webSettings))
	}
	if server.hostModemSettings != nil {
		server.mux.Handle("GET /v1/system/host-modem", server.protectOwner(server.hostModemSettings))
		server.mux.Handle("PUT /v1/system/host-modem", server.protectOwner(server.hostModemSettings))
	}
	if server.notifications != nil {
		server.mux.Handle("GET /v1/system/alerts", server.protectOwner(server.notifications))
		server.mux.Handle("POST /v1/system/alerts/acknowledge", server.protectOwner(server.notifications))
		server.mux.Handle("GET /v1/notifications/config", server.protectOwner(server.notifications))
		server.mux.Handle("PUT /v1/notifications/config", server.protectOwner(server.notifications))
		server.mux.Handle("GET /v1/notifications/deliveries", server.protectOwner(server.notifications))
		server.mux.Handle("DELETE /v1/notifications/deliveries", server.protectOwner(server.notifications))
		server.mux.Handle("POST /v1/notifications/tests/{channel}", server.protectOwner(server.notifications))
	}
	server.mux.Handle("GET /v1/diagnostics", server.protectOwner(http.HandlerFunc(server.diagnostics)))
	server.mux.Handle("GET /v1/devices/{deviceID}/diagnostics", server.protectOwner(http.HandlerFunc(server.deviceDiagnostics)))
	server.mux.Handle("GET /v1/diagnostics/lines/{lineID}/logs", server.protectOwner(http.HandlerFunc(server.lineDiagnostics)))
	server.mux.Handle("GET /v1/diagnostics/lines/{lineID}/logs/export", server.protectOwner(http.HandlerFunc(server.lineDiagnostics)))
	server.mux.Handle("POST /v1/devices/{deviceID}/sms/refresh", server.protectOwner(http.HandlerFunc(server.deviceSMSRefresh)))
	if server.control != nil {
		// providercontrol internally splits owner-only status/runtime/register
		// operations from member-scoped calls/* and messages/send operations.
		server.mux.Handle("GET /v1/lines/{lineID}/vowifi/{operation...}", server.protectScoped(server.control))
		server.mux.Handle("POST /v1/lines/{lineID}/vowifi/{operation...}", server.protectScoped(server.control))
	}
	if server.messageAPI != nil {
		server.mux.Handle("GET /v1/messages", server.protectScoped(server.messageAPI))
		server.mux.Handle("GET /v1/messages/conversations", server.protectScoped(server.messageAPI))
		server.mux.Handle("DELETE /v1/messages", server.protectOwner(server.messageAPI))
	}
	if server.callHistory != nil {
		server.mux.Handle("GET /v1/calls", server.protectScoped(server.callHistory))
		server.mux.Handle("DELETE /v1/calls", server.protectOwner(server.callHistory))
	}
	if server.cellularSMS != nil {
		// cellularmessages internally enforces read_received_sms on GET and
		// send_sms + numberpolicy + usageledger on POST.
		server.mux.Handle("GET /v1/lines/{lineID}/cellular/messages", server.protectScoped(server.guardHostOnlyLine(server.cellularSMS)))
		server.mux.Handle("POST /v1/lines/{lineID}/cellular/messages", server.protectScoped(server.guardHostOnlyLine(server.cellularSMS)))
	}
	if server.accessAPI != nil {
		server.mux.Handle("GET /v1/access/principals", server.protectOwner(server.accessAPI))
		server.mux.Handle("POST /v1/access/principals", server.protectOwner(server.accessAPI))
		server.mux.Handle("GET /v1/access/principals/{principalID}", server.protectOwner(server.accessAPI))
		server.mux.Handle("PATCH /v1/access/principals/{principalID}", server.protectOwner(server.accessAPI))
		server.mux.Handle("DELETE /v1/access/principals/{principalID}", server.protectOwner(server.accessAPI))
		server.mux.Handle("GET /v1/access/grants", server.protectOwner(server.accessAPI))
		server.mux.Handle("PUT /v1/access/grants/{principalID}/{lineID}", server.protectOwner(server.accessAPI))
		server.mux.Handle("DELETE /v1/access/grants/{principalID}/{lineID}", server.protectOwner(server.accessAPI))
	}
	if server.usageAPI != nil {
		server.mux.Handle("GET /v1/usage/ledger", server.protectOwner(server.usageAPI))
		server.mux.Handle("GET /v1/usage/me", server.protectScoped(server.usageAPI))
	}
	if server.allowance != nil {
		server.mux.Handle("GET /v1/lines/{lineID}/allowance", server.protectOwner(server.allowance))
		server.mux.Handle("PUT /v1/lines/{lineID}/allowance", server.protectOwner(server.allowance))
		server.mux.Handle("GET /v1/lines/{lineID}/allowance/query-rule", server.protectOwner(server.allowance))
		server.mux.Handle("PUT /v1/lines/{lineID}/allowance/query-rule", server.protectOwner(server.allowance))
		server.mux.Handle("DELETE /v1/lines/{lineID}/allowance/query-rule", server.protectOwner(server.allowance))
		server.mux.Handle("GET /v1/lines/{lineID}/allowance/query", server.protectOwner(server.allowance))
		server.mux.Handle("POST /v1/lines/{lineID}/allowance/query", server.protectOwner(server.allowance))
		server.mux.Handle("DELETE /v1/lines/{lineID}/allowance/query/{queryID}", server.protectOwner(server.allowance))
	}
	if server.cellularData != nil {
		server.mux.Handle("GET /v1/lines/{lineID}/cellular/data/budget", server.protectOwner(server.guardHostOnlyLine(server.cellularData)))
		server.mux.Handle("PUT /v1/lines/{lineID}/cellular/data/budget", server.protectOwner(server.guardHostOnlyLine(server.cellularData)))
		server.mux.Handle("GET /v1/lines/{lineID}/cellular/data/sessions", server.protectOwner(server.guardHostOnlyLine(server.cellularData)))
		server.mux.Handle("POST /v1/lines/{lineID}/cellular/data/sessions", server.protectOwner(server.guardHostOnlyLine(server.cellularData)))
		server.mux.Handle("DELETE /v1/lines/{lineID}/cellular/data/sessions/{sessionID}", server.protectOwner(server.guardHostOnlyLine(server.cellularData)))
	}
	if server.rawModem != nil {
		server.mux.Handle("GET /v1/lines/{lineID}/raw-modem", server.protectOwner(server.guardHostOnlyLine(server.rawModem)))
		server.mux.Handle("PUT /v1/lines/{lineID}/raw-modem", server.protectOwner(server.guardHostOnlyLine(server.rawModem)))
	}
	if server.euiccProfiles != nil {
		if guarded, ok := server.euiccProfiles.(interface {
			SetMutationGuard(func(context.Context, agentlink.ConnectionStatus, []string, string) (func(context.Context) error, error))
		}); ok {
			guarded.SetMutationGuard(server.prepareAgentMaintenance)
		}
		server.mux.Handle("GET /v1/euiccs", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/profiles/{iccid}/recovery-codes", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("GET /v1/euiccs/{eid}/deletions", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/deletions/{operation_id}/recover", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("GET /v1/euiccs/{eid}/notification-archives", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/notifications/{sequence}/replay", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("GET /v1/euiccs/{eid}/profiles/{iccid}/soft-delete", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/refresh", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/profiles/{iccid}/{action}", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/downloads", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("GET /v1/euiccs/{eid}/downloads/{operation_id}", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/downloads/{operation_id}/cancel", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/discovery", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("GET /v1/euiccs/{eid}/notifications", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/notifications/{sequence}/deliver", server.protectOwner(server.euiccProfiles))
		server.mux.Handle("POST /v1/euiccs/{eid}/notifications/{sequence}/remove", server.protectOwner(server.euiccProfiles))
	}
	if server.catalogAPI != nil {
		server.mux.Handle("GET /v1/catalog/lines", server.protectOwner(http.HandlerFunc(server.catalogLines)))
		server.mux.Handle("GET /v1/catalog/lines/{lineID}", server.protectOwner(server.catalogAPI))
		server.mux.Handle("PUT /v1/catalog/lines/{lineID}", server.protectOwner(server.catalogAPI))
		server.mux.Handle("POST /v1/catalog/lines/{lineID}/{operation}", server.protectOwner(server.catalogAPI))
	}
	if server.lineDeletion != nil {
		server.mux.Handle("POST /v1/catalog/lines/{lineID}/permanent-delete", server.protectOwner(server.guardHostOnlyLine(server.lineDeletion)))
	}
	if server.imeiPool != nil {
		server.mux.Handle("GET /v1/imei-pool", server.protectOwner(server.imeiPool))
		server.mux.Handle("PUT /v1/imei-pool/{entryID}", server.protectOwner(server.imeiPool))
		server.mux.Handle("DELETE /v1/imei-pool/{entryID}", server.protectOwner(server.imeiPool))
		server.mux.Handle("PUT /v1/imei-pool/{entryID}/bindings/{lineID}", server.protectOwner(server.guardHostOnlyCardOrLine(server.imeiPool)))
		server.mux.Handle("DELETE /v1/imei-pool/{entryID}/bindings/{lineID}", server.protectOwner(server.guardHostOnlyCardOrLine(server.imeiPool)))
		server.mux.Handle("PUT /v1/imei-pool/{entryID}/cards/{cardID}", server.protectOwner(server.guardHostOnlyCardOrLine(server.imeiPool)))
		server.mux.Handle("DELETE /v1/imei-pool/{entryID}/cards/{cardID}", server.protectOwner(server.guardHostOnlyCardOrLine(server.imeiPool)))
	}
	if server.lineBootstrap != nil {
		server.mux.Handle("GET /v1/line-candidates", server.protectOwner(server.lineBootstrap))
		server.mux.Handle("POST /v1/line-candidates/{candidateID}/claim", server.protectOwner(server.guardHostOnlyCardOrLine(server.lineBootstrap)))
	}
	if server.operationAPI != nil {
		server.mux.Handle("GET /v1/operations/{operationID}", server.protectOwner(server.operationAPI))
	}
	if server.simPIN != nil {
		server.mux.Handle("POST /v1/sim-pin", server.protectOwner(server.guardHostOnlyCardOrLine(server.simPIN)))
	}
	if server.modemRecovery != nil {
		server.mux.Handle("POST /v1/lines/{lineID}/cellular/soft-restart", server.protectOwner(server.guardHostOnlyLine(server.modemRecovery)))
	}
	if server.provision != nil {
		server.mux.Handle("POST /v1/provision", server.protectOwner(server.guardHostOnlyCardOrLine(server.provision)))
	}
	if server.reprovision != nil {
		server.mux.Handle("POST /v1/reprovision", server.protectOwner(server.guardHostOnlyCardOrLine(server.reprovision)))
	}
	if server.provisionReconcile != nil {
		server.mux.Handle("POST /v1/provision/reconcile", server.protectOwner(server.guardHostOnlyCardOrLine(server.provisionReconcile)))
	}
	if server.provisionReadback != nil {
		server.mux.Handle("POST /v1/provision/readback", server.protectOwner(server.guardHostOnlyCardOrLine(server.provisionReadback)))
	}
	if server.readerReadback != nil {
		server.mux.Handle("POST /v1/readers/readback", server.protectOwner(server.guardHostOnlyCardOrLine(server.readerReadback)))
	}
	if server.readerProvision != nil {
		server.mux.Handle("POST /v1/readers/provision", server.protectOwner(server.guardHostOnlyCardOrLine(server.readerProvision)))
	}
	if server.systemBackup != nil {
		server.mux.Handle("POST /v1/system/backups", server.protectOwner(server.systemBackup))
	}
	if server.agentRestart != nil {
		server.mux.Handle("POST /v1/agents/{agentID}/restart", server.protectOwner(server.agentRestart))
	}
	if server.agentRestart == nil && server.agentRestartBusy != nil {
		if runtime, ok := server.agents.(AgentRestartRuntime); ok {
			handler, err := NewAgentRestartHandler(runtime, agentRestartGuardFunc(server.prepareAgentRestart))
			if err == nil {
				server.mux.Handle("POST /v1/agents/{agentID}/restart", server.protectOwner(handler))
			}
		}
	}
	if server.agentRestartBusy != nil {
		if detachTarget, ok := server.agents.(interface {
			SetReaderDetachAuthorizer(agentlink.ReaderDetachAuthorizer)
		}); ok {
			detachTarget.SetReaderDetachAuthorizer(server.authorizeReaderDetach)
		}
	}
	if server.systemMaintenance != nil {
		server.mux.Handle("GET /v1/system/maintenance", server.protectOwner(server.systemMaintenance))
		server.mux.Handle("POST /v1/system/maintenance", server.protectOwner(server.systemMaintenance))
	}
	if server.systemUpdate != nil {
		server.mux.Handle("GET /v1/system/update/check", server.protectOwner(server.systemUpdate))
		server.mux.Handle("GET /v1/system/update/progress", server.protectOwner(server.systemUpdate))
		server.mux.Handle("POST /v1/system/update/apply", server.protectOwner(server.systemUpdate))
	}
	if server.providerApply != nil {
		server.mux.Handle("GET /v1/system/provider-config", server.protectOwner(server.providerApply))
		server.mux.Handle("POST /v1/system/provider-config", server.protectOwner(server.providerApply))
	}
	if server.egressProbe != nil {
		server.mux.Handle("GET /v1/egress/exits", server.protectOwner(server.egressProbe))
		server.mux.Handle("POST /v1/egress/exits/{country}/test", server.protectOwner(server.egressProbe))
	}
	if server.egressProfileTest != nil {
		server.mux.Handle("POST /v1/egress/profiles/{profileID}/test", server.protectOwner(server.egressProfileTest))
	}
	if server.egressConfig != nil {
		if guarded, ok := server.egressConfig.(interface {
			SetHostOnlyCardChecker(func(string) bool)
		}); ok {
			guarded.SetHostOnlyCardChecker(server.IsHostOnlyCard)
		}
		server.mux.Handle("GET /v1/egress/config", server.protectOwner(server.egressConfig))
		server.mux.Handle("PUT /v1/egress/config", server.protectOwner(server.egressConfig))
	}
	if server.egressApply != nil {
		server.mux.Handle("GET /v1/egress/config/apply", server.protectOwner(server.egressApply))
		server.mux.Handle("POST /v1/egress/config/apply", server.protectOwner(server.egressApply))
	}
	if server.browser != nil {
		server.mux.HandleFunc("GET /ws", server.browserState)
		server.mux.HandleFunc("GET /v1/browser/ws", server.browserState)
		server.mux.HandleFunc("GET /v1/mobile/ws", server.mobileState)
	}
	server.wireStateChangeNotifiers()
	return server
}

func (s *Server) wireStateChangeNotifiers() {
	type stateChangeNotifier interface {
		SetOnChange(func())
	}
	wire := func(candidate any) {
		if candidate == nil {
			return
		}
		if v := reflect.ValueOf(candidate); v.Kind() == reflect.Ptr && v.IsNil() {
			return
		}
		if notifier, ok := candidate.(stateChangeNotifier); ok {
			notifier.SetOnChange(s.NotifyStateChanged)
		}
	}
	wire(s.replay)
	wire(s.catalog)
	wire(s.agents)
	wire(s.cellularCalls)
	wire(s.hostedCalls)
	wire(s.messages)
}

func (s *Server) resolveBrowserPrincipal(ctx context.Context, request *http.Request) (string, adminauth.PrincipalContext, error) {
	if pVerifier, ok := s.browser.(interface {
		VerifyBrowserPrincipal(context.Context, *http.Request) (adminauth.PrincipalContext, error)
	}); ok {
		pc, err := pVerifier.VerifyBrowserPrincipal(ctx, request)
		if err != nil {
			return "", adminauth.PrincipalContext{}, err
		}
		return pc.Subject, pc, nil
	}
	subject, err := s.browser.VerifyBrowserSession(ctx, request)
	if err != nil || strings.TrimSpace(subject) == "" {
		return "", adminauth.PrincipalContext{}, err
	}
	return subject, adminauth.PrincipalContext{
		Subject:       subject,
		AccountID:     adminauth.DefaultAccountID,
		PrincipalID:   adminauth.BootstrapOwnerPrincipalID,
		Role:          adminauth.RoleOwner,
		GrantRevision: 1,
	}, nil
}

func memberMessageFilter(pc adminauth.PrincipalContext, grants map[string]accesscontrol.LineGrant) *providermessages.AccessFilter {
	lines := make(map[string]providermessages.LineAccess, len(grants))
	for lid, g := range grants {
		lines[lid] = providermessages.LineAccess{
			ReadReceivedSMS: g.Capabilities.ReadReceivedSMS,
			ViewHistory:     g.Capabilities.ViewHistory,
		}
	}
	return &providermessages.AccessFilter{
		PrincipalID: pc.PrincipalID,
		Lines:       lines,
	}
}

func filterVoiceRoutesForMember(routes []VoiceRouteDescriptor, grants map[string]accesscontrol.LineGrant) []VoiceRouteDescriptor {
	out := make([]VoiceRouteDescriptor, 0, len(routes))
	for _, r := range routes {
		g, ok := grants[r.LineID]
		if !ok || !g.Capabilities.Has(accesscontrol.CapViewAvailability) {
			continue
		}
		r.HostAgentID = ""
		if g.Capabilities.MediaPrivacyPolicy == telephony.MediaPrivacyRelayOnly {
			filteredTiers := make([]string, 0, len(r.TransportTiers))
			for _, t := range r.TransportTiers {
				if t == string(telephony.TransportWebRTCDirect) {
					continue
				}
				filteredTiers = append(filteredTiers, t)
			}
			r.TransportTiers = filteredTiers
		}
		out = append(out, r)
	}
	return out
}

func filterCellularCallsForMember(calls []cellularmedia.IncomingCallView, grants map[string]accesscontrol.LineGrant) []cellularmedia.IncomingCallView {
	out := make([]cellularmedia.IncomingCallView, 0, len(calls))
	for _, c := range calls {
		g, ok := grants[c.LineID]
		if !ok || !g.Capabilities.Has(accesscontrol.CapReceiveIncomingRing) {
			continue
		}
		c.AgentID = ""
		c.ProcessGeneration = ""
		c.AttachmentID = ""
		c.EquipmentID = ""
		if !g.Capabilities.Has(accesscontrol.CapAnswerIncoming) {
			c.Actionable = false
		}
		out = append(out, c)
	}
	return out
}

func filterHostedCallsForMember(calls []hostedmedia.IncomingCallView, grants map[string]accesscontrol.LineGrant) []hostedmedia.IncomingCallView {
	out := make([]hostedmedia.IncomingCallView, 0, len(calls))
	for _, c := range calls {
		g, ok := grants[c.LineID]
		if !ok || !g.Capabilities.Has(accesscontrol.CapReceiveIncomingRing) {
			continue
		}
		c.HostAgentID = ""
		c.ProcessGeneration = ""
		c.RuntimeID = ""
		c.RuntimeGeneration = ""
		if !g.Capabilities.Has(accesscontrol.CapAnswerIncoming) {
			c.Actionable = false
		}
		out = append(out, c)
	}
	return out
}

func (s *Server) browserState(response http.ResponseWriter, request *http.Request) {
	subject, initialPC, err := s.resolveBrowserPrincipal(request.Context(), request)
	if err != nil || strings.TrimSpace(subject) == "" {
		writeJSON(response, http.StatusUnauthorized, map[string]string{"code": "authentication_required"})
		return
	}
	socket, err := websocket.Accept(response, request, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer socket.CloseNow()
	s.browserWSClients.Add(1)
	defer s.browserWSClients.Add(-1)
	readContext := socket.CloseRead(request.Context())
	wakeCh, unsubscribe := s.subscribeWSS()
	defer unsubscribe()
	every := s.browserEvery
	if every <= 0 {
		every = defaultBrowserEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	var (
		sequence           uint64
		hasLastDigest      bool
		lastDigest         [sha256.Size]byte
		lastSentAt         time.Time
		lastAgentCredEpoch uint64
	)
	for {
		current, currentPC, verifyErr := s.resolveBrowserPrincipal(readContext, request)
		if verifyErr != nil || current != subject || currentPC.PrincipalID != initialPC.PrincipalID {
			_ = socket.Close(browserAuthClose, "browser session expired")
			return
		}
		credEpoch := s.agentCredEpoch.Load()
		snapshot, snapErr := s.buildBrowserSnapshotForPrincipal(currentPC)
		if snapErr != nil {
			return
		}
		digest, digestErr := browserDigest(snapshot)
		if digestErr != nil {
			return
		}
		heartbeatEvery := s.browserHeartbeatEvery
		if heartbeatEvery <= 0 {
			heartbeatEvery = browserHeartbeatEvery
		}
		changed := !hasLastDigest || digest != lastDigest || (currentPC.IsOwner() && credEpoch != lastAgentCredEpoch)
		if changed || time.Since(lastSentAt) >= heartbeatEvery {
			sequence++
			ctx, cancel := context.WithTimeout(readContext, browserWriteTimeout)
			var writeErr error
			if changed {
				snapshot.Sequence = sequence
				writeErr = wsjson.Write(ctx, socket, snapshot)
			} else {
				writeErr = wsjson.Write(ctx, socket, browserEnvelope{
					Type:          "browser.heartbeat",
					SchemaVersion: browserSchemaVersion,
					Sequence:      sequence,
					At:            snapshot.At,
				})
			}
			cancel()
			if writeErr != nil {
				return
			}
			hasLastDigest = true
			lastDigest = digest
			lastSentAt = time.Now()
			lastAgentCredEpoch = credEpoch
		}
		select {
		case <-request.Context().Done():
			return
		case <-readContext.Done():
			return
		case <-ticker.C:
		case <-wakeCh:
		}
	}
}

func browserDigest(snapshot BrowserSnapshot) ([sha256.Size]byte, error) {
	snapshot.At = time.Time{}
	snapshot.Sequence = 0
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

func (s *Server) buildBrowserSnapshot() (BrowserSnapshot, error) {
	return s.buildBrowserSnapshotForPrincipal(adminauth.PrincipalContext{
		AccountID:     adminauth.DefaultAccountID,
		PrincipalID:   adminauth.BootstrapOwnerPrincipalID,
		Role:          adminauth.RoleOwner,
		GrantRevision: 1,
	})
}

func (s *Server) buildBrowserSnapshotForPrincipal(pc adminauth.PrincipalContext) (BrowserSnapshot, error) {
	at := s.now().UTC()
	if !pc.IsOwner() {
		return s.buildMemberBrowserSnapshot(at, pc)
	}
	agents := []agentlink.ConnectionStatus{}
	if s.agents != nil {
		agents = s.enrichedAgentStatuses()
	}
	messages := []providermessages.Record{}
	if s.messages != nil {
		var err error
		messages, err = s.messages.List("", 50)
		if err != nil {
			return BrowserSnapshot{}, err
		}
	}
	lines := s.replay.Projections(at)
	catalog := linecatalog.Snapshot{SchemaVersion: linecatalog.SchemaVersion, Lines: []linecatalog.Line{}}
	var devices []DeviceProjection
	var confirmedRemovedCards []string
	cellularCalls := []cellularmedia.IncomingCallView{}
	cellularCallError := ""
	if s.cellularCalls != nil {
		var err error
		cellularCalls, err = s.cellularCalls.IncomingCalls()
		if err != nil {
			cellularCalls = []cellularmedia.IncomingCallView{}
			cellularCallError = "cellular_call_state_unavailable"
		}
	}
	if s.catalog != nil {
		var err error
		catalog, err = s.catalog.Snapshot()
		if err != nil {
			return BrowserSnapshot{}, err
		}
	}
	claims := s.liveCardClaims(at)
	filteredCatalog := filterCoexistingCatalogSnapshot(catalog, claims)
	if s.catalog != nil {
		// Devices is an additive, fail-closed presentation. A raw-binding read
		// failure must not take the existing lines/agents/messages state stream
		// offline; omitting devices also prevents the browser from selecting any
		// cellular endpoint until the dedicated projection is readable again.
		if rawBindings, rawErr := s.catalog.RawModemBindings(); rawErr == nil {
			if devSnap, devErr := s.currentDevicesFromSnapshot(at, agents, filteredCatalog, lines, rawBindings); devErr == nil {
				devices = devSnap.Devices
				confirmedRemovedCards = devSnap.ConfirmedRemovedCards
			}
		}
	} else {
		if devSnap, devErr := s.currentDevicesFromSnapshot(at, agents, filteredCatalog, lines, linecatalog.RawModemSnapshot{
			SchemaVersion: linecatalog.RawModemBindingSchemaVersion, Bindings: []linecatalog.RawModemBinding{},
		}); devErr == nil {
			devices = devSnap.Devices
			confirmedRemovedCards = devSnap.ConfirmedRemovedCards
		}
	}
	hostedLines := s.hostedLineProjections(at, filteredCatalog)
	var hostedCalls []hostedmedia.IncomingCallView
	if s.hostedCalls != nil {
		hostedCalls = s.hostedCalls.IncomingCalls()
	}
	voiceRoutes := s.voiceRouteDescriptors(at, filteredCatalog, lines, hostedLines)
	return BrowserSnapshot{
		Type: "browser.snapshot", SchemaVersion: browserSchemaVersion,
		At: at, Projection: "admin", PrincipalID: pc.PrincipalID, Role: pc.Role, GrantRevision: pc.GrantRevision, Complete: true,
		Lines: lines, HostedLines: hostedLines, Agents: agents, Messages: messages, Catalog: filteredCatalog, Devices: devices,
		ConfirmedRemovedCards: confirmedRemovedCards,
		CellularCalls:         cellularCalls, CellularCallError: cellularCallError,
		HostedCalls: hostedCalls, VoiceRoutes: voiceRoutes,
	}, nil
}

func scrubFactViewsForMember(facts []state.FactView) []state.FactView {
	if len(facts) == 0 {
		return facts
	}
	out := make([]state.FactView, len(facts))
	for i, f := range facts {
		f.ProducerID = ""
		f.Generation = ""
		f.Source = ""
		f.Detail = ""
		out[i] = f
	}
	return out
}

func scrubOperationsForMember(ops map[string]state.Readiness) map[string]state.Readiness {
	if len(ops) == 0 {
		return ops
	}
	out := make(map[string]state.Readiness, len(ops))
	for name, r := range ops {
		r.Facts = scrubFactViewsForMember(r.Facts)
		out[name] = r
	}
	return out
}

func scrubLineProjectionForMember(lp events.LineProjection) events.LineProjection {
	lp.Facts = scrubFactViewsForMember(lp.Facts)
	lp.Operations = scrubOperationsForMember(lp.Operations)
	return lp
}

func (s *Server) buildMemberBrowserSnapshot(at time.Time, pc adminauth.PrincipalContext) (BrowserSnapshot, error) {
	grants := map[string]accesscontrol.LineGrant{}
	grantRev := pc.GrantRevision
	if s.accessControl != nil {
		var active bool
		var err error
		grants, grantRev, active, err = s.accessControl.EffectiveGrants(pc.PrincipalID)
		if err != nil {
			return BrowserSnapshot{}, err
		}
		if !active {
			grants = map[string]accesscontrol.LineGrant{}
		}
	}

	allLines := s.replay.Projections(at)
	memberLines := make([]events.LineProjection, 0, len(grants))
	for _, lp := range allLines {
		if g, ok := grants[lp.LineID]; ok && g.Capabilities.Has(accesscontrol.CapViewAvailability) {
			memberLines = append(memberLines, scrubLineProjectionForMember(lp))
		}
	}

	catalog := linecatalog.Snapshot{SchemaVersion: linecatalog.SchemaVersion, Lines: []linecatalog.Line{}}
	if s.catalog != nil {
		var err error
		catalog, err = s.catalog.Snapshot()
		if err != nil {
			return BrowserSnapshot{}, err
		}
	}

	filteredCatalog := filterCoexistingCatalogSnapshot(catalog, s.liveCardClaims(at))
	allHosted := s.hostedLineProjections(at, filteredCatalog)
	memberHosted := make([]HostedLineProjection, 0, len(allHosted))
	for _, hl := range allHosted {
		g, ok := grants[hl.LineID]
		if !ok || !g.Capabilities.Has(accesscontrol.CapViewAvailability) {
			continue
		}
		caps := g.Capabilities
		hl.HostAgentID = ""
		hl.Fence = nil
		hl.GrantID = g.ID
		hl.Capabilities = &caps
		hl.MediaPrivacyPolicy = string(g.Capabilities.MediaPrivacyPolicy)
		memberHosted = append(memberHosted, hl)
	}

	allVoiceRoutes := s.voiceRouteDescriptors(at, filteredCatalog, allLines, allHosted)
	memberVoiceRoutes := filterVoiceRoutesForMember(allVoiceRoutes, grants)

	messages := []providermessages.Record{}
	if s.messages != nil {
		var err error
		messages, err = s.messages.ListFiltered("", "", 50, memberMessageFilter(pc, grants))
		if err != nil {
			return BrowserSnapshot{}, err
		}
	}

	var cellularCalls []cellularmedia.IncomingCallView
	cellularCallError := ""
	if s.cellularCalls != nil {
		rawCalls, err := s.cellularCalls.IncomingCalls()
		if err != nil {
			cellularCallError = "cellular_call_state_unavailable"
		} else {
			cellularCalls = filterCellularCallsForMember(rawCalls, grants)
		}
	}

	var hostedCalls []hostedmedia.IncomingCallView
	if s.hostedCalls != nil {
		hostedCalls = filterHostedCallsForMember(s.hostedCalls.IncomingCalls(), grants)
	}

	return BrowserSnapshot{
		Type:              "browser.snapshot",
		SchemaVersion:     browserSchemaVersion,
		At:                at,
		Projection:        "communication",
		PrincipalID:       pc.PrincipalID,
		Role:              pc.Role,
		GrantRevision:     grantRev,
		Complete:          true,
		Lines:             memberLines,
		HostedLines:       memberHosted,
		Agents:            []agentlink.ConnectionStatus{},
		Messages:          messages,
		Catalog:           linecatalog.Snapshot{SchemaVersion: linecatalog.SchemaVersion, Lines: []linecatalog.Line{}},
		CellularCalls:     cellularCalls,
		CellularCallError: cellularCallError,
		HostedCalls:       hostedCalls,
		VoiceRoutes:       memberVoiceRoutes,
	}, nil
}

func (s *Server) agentList(response http.ResponseWriter, _ *http.Request) {
	at := s.now().UTC()
	allAgents := []agentlink.ConnectionStatus{}
	if s.agents != nil {
		allAgents = s.enrichedAgentStatuses()
	}
	if s.devicePresentation != nil {
		s.devicePresentation.ObserveAgents(at, allAgents)
	}
	liveAgents := make([]agentlink.ConnectionStatus, 0, len(allAgents))
	liveIDs := make(map[string]struct{}, len(allAgents))
	for _, a := range allAgents {
		if a.AgentID != "" && isAgentConnectionFresh(a, at) {
			liveAgents = append(liveAgents, a)
			liveIDs[a.AgentID] = struct{}{}
		}
	}
	historical := s.devicePresentation.HistoricalAgents(liveIDs, s.agentMetadata)
	writeJSON(response, http.StatusOK, map[string]any{
		"at":                at,
		"agents":            liveAgents,
		"historical_agents": historical,
	})
}

func (s *Server) agent(response http.ResponseWriter, request *http.Request) {
	if s.agents != nil {
		targetID := strings.TrimSpace(request.PathValue("agentID"))
		at := s.now().UTC()
		enriched := s.enrichedAgentStatuses()
		for _, status := range enriched {
			if status.AgentID == targetID {
				writeJSON(response, http.StatusOK, status)
				return
			}
		}
		if status, found := s.agents.Status(targetID); found {
			combined := make([]agentlink.ConnectionStatus, 0, len(enriched)+1)
			combined = append(combined, enriched...)
			combined = append(combined, s.enrichAgentStatus(status))
			verified := applyFleetUSBSerialVerification(at, combined)
			for _, st := range verified {
				if st.AgentID == targetID {
					writeJSON(response, http.StatusOK, st)
					return
				}
			}
		}
	}
	writeJSON(response, http.StatusNotFound, map[string]string{"code": "agent_offline"})
}

func (s *Server) enrichedAgentStatuses() []agentlink.ConnectionStatus {
	statuses := s.agents.Statuses()
	if len(statuses) == 0 {
		return statuses
	}
	result := make([]agentlink.ConnectionStatus, len(statuses))
	for idx, status := range statuses {
		result[idx] = s.enrichAgentStatus(status)
	}
	return applyFleetUSBSerialVerification(s.now().UTC(), result)
}

func (s *Server) enrichAgentStatus(status agentlink.ConnectionStatus) agentlink.ConnectionStatus {
	if s.agentMetadata != nil {
		status.Label, status.Region, status.Notes = s.agentMetadata.AgentMetadataFor(status.AgentID)
	}
	return status
}

func (s *Server) protect(handler http.Handler) http.Handler {
	return s.protectOwner(handler)
}

func (s *Server) protectScoped(handler http.Handler) http.Handler {
	if s.auth == nil {
		return handler
	}
	return s.auth(handler)
}

func (s *Server) protectOwner(handler http.Handler) http.Handler {
	if s.ownerAuth != nil {
		return s.ownerAuth(handler)
	}
	if s.auth == nil {
		return handler
	}
	return s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pc, ok := adminauth.PrincipalFromContext(r.Context()); ok && !pc.IsOwner() {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"code":  "owner_required",
				"layer": "authorization",
			})
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

func (s *Server) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if request.Method == http.MethodPost || request.Method == http.MethodPut ||
		request.Method == http.MethodPatch || request.Method == http.MethodDelete {
		recorded := &auditResponse{ResponseWriter: response}
		s.mux.ServeHTTP(recorded, request)
		status := recorded.status
		if status == 0 {
			status = http.StatusOK
		}
		if s.audit != nil {
			s.audit.record(request, status, s.now())
		}
		if status >= 200 && status < 300 {
			if strings.HasPrefix(request.URL.Path, "/v1/") {
				if strings.HasSuffix(request.URL.Path, "/hide") || strings.HasSuffix(request.URL.Path, "/lifecycle") {
					s.invalidateBrowserDevices()
					s.invalidateMobileCache()
				}
				if strings.HasSuffix(request.URL.Path, "/policy") ||
					strings.HasSuffix(request.URL.Path, "/profiles") ||
					strings.HasSuffix(request.URL.Path, "/raw-modem") {
					s.policyVersion.Add(1)
					s.invalidateBrowserDevices()
				}
				s.notifyWSSSubscribers()
			} else if request.URL.Path == "/api/auth/agent-credentials" ||
				strings.HasPrefix(request.URL.Path, "/api/auth/agent-credentials/") {
				s.invalidateBrowserDevices()
				s.agentCredEpoch.Add(1)
				s.notifyWSSSubscribers()
			}
		}
		return
	}
	s.mux.ServeHTTP(response, request)
}

func (s *Server) health(response http.ResponseWriter, _ *http.Request) {
	lines := s.replay.Projections(s.now().UTC())
	writeJSON(response, http.StatusOK, map[string]any{
		"status": "ok", "mode": "read_only_replay", "lines": len(lines),
		"last_received_at": s.replay.LastReceivedAt(),
	})
}

func (s *Server) lines(response http.ResponseWriter, request *http.Request) {
	at := s.now().UTC()
	pc := accesscontrol.PrincipalFromRequest(request)
	if !pc.IsOwner() {
		if s.accessControl == nil {
			accesscontrol.WritePolicyError(response, &accesscontrol.GrantRevokedError{
				Code: "grant_revoked", Layer: "authorization", Capability: accesscontrol.CapViewAvailability,
			})
			return
		}
		grants, rev, active, err := s.accessControl.EffectiveGrants(pc.PrincipalID)
		if err != nil {
			writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "access_control_unavailable"})
			return
		}
		if !active {
			accesscontrol.WritePolicyError(response, &accesscontrol.GrantRevokedError{
				Code: "grant_revoked", Layer: "authorization", Capability: accesscontrol.CapViewAvailability,
			})
			return
		}
		allLines := s.replay.Projections(at)
		filteredLines := make([]events.LineProjection, 0, len(grants))
		for _, lp := range allLines {
			if g, ok := grants[lp.LineID]; ok && g.Capabilities.Has(accesscontrol.CapViewAvailability) {
				filteredLines = append(filteredLines, scrubLineProjectionForMember(lp))
			}
		}
		payload := map[string]any{
			"at":             at,
			"projection":     "communication",
			"principal_id":   pc.PrincipalID,
			"role":           pc.Role,
			"grant_revision": rev,
			"complete":       true,
			"lines":          filteredLines,
		}
		if s.catalog != nil {
			if catalog, err := s.catalog.Snapshot(); err == nil {
				filteredCatalog := filterCoexistingCatalogSnapshot(catalog, s.liveCardClaims(at))
				allHosted := s.hostedLineProjections(at, filteredCatalog)
				filteredHosted := make([]HostedLineProjection, 0, len(allHosted))
				for _, hl := range allHosted {
					g, ok := grants[hl.LineID]
					if !ok || !g.Capabilities.Has(accesscontrol.CapViewAvailability) {
						continue
					}
					caps := g.Capabilities
					hl.HostAgentID = ""
					hl.Fence = nil
					hl.GrantID = g.ID
					hl.Capabilities = &caps
					hl.MediaPrivacyPolicy = string(g.Capabilities.MediaPrivacyPolicy)
					filteredHosted = append(filteredHosted, hl)
				}
				if len(filteredHosted) > 0 {
					payload["hosted_lines"] = filteredHosted
				}
				payload["voice_routes"] = filterVoiceRoutesForMember(s.voiceRouteDescriptors(at, filteredCatalog, allLines, allHosted), grants)
			}
		}
		writeJSON(response, http.StatusOK, payload)
		return
	}
	allLines := s.replay.Projections(at)
	payload := map[string]any{
		"at": at, "lines": allLines,
	}
	if s.catalog != nil {
		if catalog, err := s.catalog.Snapshot(); err == nil {
			filteredCatalog := filterCoexistingCatalogSnapshot(catalog, s.liveCardClaims(at))
			hostedLines := s.hostedLineProjections(at, filteredCatalog)
			if len(hostedLines) > 0 {
				payload["hosted_lines"] = hostedLines
			}
			payload["voice_routes"] = s.voiceRouteDescriptors(at, filteredCatalog, allLines, hostedLines)
		}
	}
	writeJSON(response, http.StatusOK, payload)
}

func (s *Server) catalogLines(response http.ResponseWriter, request *http.Request) {
	if s.catalog == nil || request.URL.Query().Get("include_deleted") == "true" {
		s.catalogAPI.ServeHTTP(response, request)
		return
	}
	snapshot, err := s.catalog.Snapshot()
	if err != nil {
		response.Header().Set("Cache-Control", "no-store")
		response.Header().Set("X-Content-Type-Options", "nosniff")
		writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "catalog_read_failed"})
		return
	}
	snapshot = filterCoexistingCatalogSnapshot(snapshot, s.liveCardClaims(s.now().UTC()))
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.Header().Set("ETag", httpx.FormatETag(snapshot.Revision))
	writeJSON(response, http.StatusOK, snapshot)
}

func (s *Server) line(response http.ResponseWriter, request *http.Request) {
	lineID := strings.TrimSpace(request.PathValue("lineID"))
	pc := accesscontrol.PrincipalFromRequest(request)
	if !pc.IsOwner() {
		if s.accessControl == nil {
			accesscontrol.WritePolicyError(response, &accesscontrol.GrantRevokedError{
				Code: "grant_revoked", Layer: "authorization", LineID: lineID, Capability: accesscontrol.CapViewAvailability,
			})
			return
		}
		if _, err := s.accessControl.AuthorizeLineCapability(pc, lineID, accesscontrol.CapViewAvailability); err != nil {
			accesscontrol.WritePolicyError(response, err)
			return
		}
	}
	at := s.now().UTC()
	for _, projection := range s.replay.Projections(at) {
		if projection.LineID == lineID {
			if !pc.IsOwner() {
				projection = scrubLineProjectionForMember(projection)
			}
			writeJSON(response, http.StatusOK, projection)
			return
		}
	}
	writeJSON(response, http.StatusNotFound, map[string]string{"code": "line_not_found"})
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	httpx.WriteJSON(response, status, value)
}

func (s *Server) cachedBrowserDevices(raw []DeviceProjection, catalogRev uint64, lines []events.LineProjection, statuses []agentlink.ConnectionStatus) ([]DeviceProjection, []string, [sha256.Size]byte, bool, error) {
	hash, err := hashDeviceProjections(raw, catalogRev, lines, statuses)
	if err != nil {
		return nil, nil, [sha256.Size]byte{}, false, err
	}
	var rev uint64
	if s.devicePresentation != nil {
		rev = s.devicePresentation.Revision()
	}
	projected, removed, ok := s.cachedBrowserDevicesWithHash(rev, hash)
	return projected, removed, hash, ok, nil
}

func (s *Server) cachedBrowserDevicesWithHash(rev uint64, hash [sha256.Size]byte) ([]DeviceProjection, []string, bool) {
	s.deviceProjCacheMu.Lock()
	defer s.deviceProjCacheMu.Unlock()
	if !s.deviceProjValid || s.deviceProjRev != rev || hash != s.deviceProjHash {
		return nil, nil, false
	}
	return cloneDeviceProjections(s.deviceProjDevices), append([]string(nil), s.deviceProjRemoved...), true
}

func (s *Server) rememberBrowserDevicesWithHash(rev uint64, hash [sha256.Size]byte, projected []DeviceProjection, removed []string) {
	s.deviceProjCacheMu.Lock()
	if s.devicePresentation == nil || s.devicePresentation.Revision() == rev {
		s.deviceProjRev = rev
		s.deviceProjHash = hash
		s.deviceProjDevices = cloneDeviceProjections(projected)
		s.deviceProjRemoved = append([]string(nil), removed...)
		s.deviceProjValid = true
	}
	s.deviceProjCacheMu.Unlock()
}

func (s *Server) invalidateBrowserDevices() {
	s.deviceProjCacheMu.Lock()
	s.deviceProjValid = false
	s.deviceProjDevices = nil
	s.deviceProjRemoved = nil
	s.deviceProjCacheMu.Unlock()
}

func (s *Server) invalidateMobileCache() {
	s.mobileMu.Lock()
	s.mobileAt = time.Time{}
	s.mobileMu.Unlock()
}

func hashDeviceProjections(devices []DeviceProjection, catalogRev uint64, lines []events.LineProjection, statuses []agentlink.ConnectionStatus) ([sha256.Size]byte, error) {
	type agentSig struct {
		ID  string `json:"id"`
		Gen string `json:"g"`
	}
	agentSigs := make([]agentSig, len(statuses))
	for i, st := range statuses {
		agentSigs[i] = agentSig{ID: st.AgentID, Gen: st.ProcessGeneration}
	}
	type lineOpSig struct {
		ID  string                     `json:"id"`
		Ops map[string]state.Readiness `json:"o,omitempty"`
	}
	lineSigs := make([]lineOpSig, len(lines))
	for i, l := range lines {
		lineSigs[i] = lineOpSig{ID: l.LineID, Ops: l.Operations}
	}
	encoded, err := json.Marshal(struct {
		CatalogRev uint64             `json:"c"`
		Agents     []agentSig         `json:"a"`
		Lines      []lineOpSig        `json:"l"`
		Devices    []DeviceProjection `json:"d"`
	}{CatalogRev: catalogRev, Agents: agentSigs, Lines: lineSigs, Devices: devices})
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

func ValidateListenAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
