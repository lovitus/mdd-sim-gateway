package agentlink

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	minimumTokenBytes = 32
	maximumMessage    = 64 << 10
	defaultPingEvery  = 10 * time.Second
	defaultPingWait   = 10 * time.Second
)

type TokenResolver interface {
	TokenForAgent(context.Context, string) (string, error)
}

type TokenResolverFunc func(context.Context, string) (string, error)

func (function TokenResolverFunc) TokenForAgent(ctx context.Context, agentID string) (string, error) {
	return function(ctx, agentID)
}

// ModemRouteAdmission constrains ordinary modem actions when another Core
// owner (for example a durable whole-Modem USB/IP binding) has selected one
// exact Agent. A constrained route must fail closed while that Agent/session
// is unavailable; callers may never fall back to another copy of the same
// equipment/card identity.
type ModemRouteAdmission interface {
	RequiredModemAgent(equipmentID, cardID string, statuses []ConnectionStatus) (agentID string, constrained bool, err error)
	RequiredCardAgent(cardID string, statuses []ConnectionStatus) (agentID string, constrained bool, err error)
}

var (
	ErrAgentOffline              = errors.New("Agent is offline")
	ErrGenerationMismatch        = errors.New("Agent process generation does not match")
	ErrReaderReadbackUnsupported = errors.New("Agent does not support reader readback")
	// Returned only before dispatch, on the exact authenticated connection.
	ErrReaderSIMIdentityUnsupported = errors.New("Agent does not support SIM-only reader readback")
	ErrCardOffline                  = errors.New("card is not present on an Agent")
	ErrCardAmbiguous                = errors.New("card identity is present on multiple Agents")
	ErrModemOffline                 = errors.New("modem or SIM is not present on an Agent")
	ErrModemAmbiguous               = errors.New("modem and SIM identity is present on multiple Agents")
)

type disconnectObservation struct {
	agentID string
	at      time.Time
}

type Server struct {
	maintenance            map[string]string
	updateMaintenance      string
	deviceDefaultsSource   func() (*DeviceDefaults, error)
	readerDetachAuthorizer ReaderDetachAuthorizer
	tokens                 TokenResolver
	mu                     sync.RWMutex
	agents                 map[string]*serverConnection
	admitting              map[string]int
	enrolling              map[string]bool
	credentialEpoch        uint64
	disconnectHistory      []disconnectObservation
	lastBurstAt            time.Time
	agentDisconnects       uint64
	agentBurstDrops        uint64
	modemFlaps             atomic.Uint64
	modemAdmission         ModemRouteAdmission
	events                 ModemEventSink
	hostedAcceptor         HostedLineAcceptor
	telephonyEvents        TelephonyEventSink
	mediaSignals           MediaSignalSink
	now                    func() time.Time
	hostedTTL              time.Duration
	nextID                 atomic.Uint64
	nextConnEpoch          atomic.Uint64
	pingEvery              time.Duration
	pingWait               time.Duration
	onChange               atomic.Pointer[func()]
	onAgentDisconnect      atomic.Pointer[func(agentID, processGeneration string, connectionEpoch uint64)]
	detachMu               sync.Mutex
	detachRecords          map[string]*pendingDetachRecord
	detachInFlight         map[string]chan struct{}
}

// SetOnAgentDisconnect registers a callback invoked whenever an authenticated
// Agent control WebSocket disconnects, carrying the exact authenticated
// connectionEpoch so stale disconnect callbacks cannot evict a newer reconnect.
func (server *Server) SetOnAgentDisconnect(fn func(agentID, processGeneration string, connectionEpoch uint64)) {
	if server == nil {
		return
	}
	if fn == nil {
		server.onAgentDisconnect.Store(nil)
		return
	}
	server.onAgentDisconnect.Store(&fn)
}

func (server *Server) notifyAgentDisconnect(agentID, processGeneration string, connectionEpoch uint64) {
	if server == nil {
		return
	}
	if fn := server.onAgentDisconnect.Load(); fn != nil && *fn != nil {
		(*fn)(agentID, processGeneration, connectionEpoch)
	}
}

func (server *Server) SetOnChange(fn func()) {
	if server == nil {
		return
	}
	if fn == nil {
		server.onChange.Store(nil)
		return
	}
	server.onChange.Store(&fn)
}

func (server *Server) notifyChanged() {
	if server == nil {
		return
	}
	if fn := server.onChange.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

type serverConnection struct {
	defaultsSent     bool
	revoked          bool
	connectionEpoch  uint64
	modemFlaps       *atomic.Uint64
	lastDefaults     *DeviceDefaults
	hello            Hello
	socket           *websocket.Conn
	closed           chan struct{}
	mu               sync.Mutex
	writeMu          sync.Mutex
	pending          map[string]chan envelope
	connectedAt      time.Time
	lastSeen         atomic.Int64
	healthMu         sync.RWMutex
	healthSeq        uint64
	capabilities     []string
	lastReport       time.Time
	wireTopoRev      string
	topologyRev      string
	topology         *TopologySnapshot
	detachedSessions map[string]bool
	hostedRev        uint64
	hostedLines      map[string]storedHostedLine
}

type ConnectionStatus struct {
	AgentID           string            `json:"agent_id"`
	Label             string            `json:"label,omitempty"`
	Region            string            `json:"region,omitempty"`
	Notes             string            `json:"notes,omitempty"`
	ProcessGeneration string            `json:"process_generation"`
	ConnectionEpoch   uint64            `json:"connection_epoch,omitempty"`
	ConnectedAt       time.Time         `json:"connected_at"`
	LastSeen          time.Time         `json:"last_seen"`
	LastReport        time.Time         `json:"last_report,omitempty"`
	TopologyRevision  string            `json:"topology_revision,omitempty"`
	Topology          *TopologySnapshot `json:"topology,omitempty"`
	Capabilities      []string          `json:"capabilities,omitempty"`
}

type ModemTarget struct {
	AgentID              string
	ProcessGeneration    string
	AttachmentID         string
	EquipmentID          string
	CardID               string
	SIMSessionGeneration string
	SMSC                 string
	SMSConfigured        bool
	SMSError             string
	TopologyObservedAt   time.Time
}

// CardRouteTarget is the current unique AKA-capable attachment for one ICCID.
// It grants no operation authority by itself: callers must resolve again at
// the paid or credential-bearing operation boundary.
type CardRouteTarget struct {
	AgentID           string
	ProcessGeneration string
	SessionGeneration string
	AttachmentID      string
	EquipmentID       string
	ReaderName        string
	CardID            string
	Kind              string
}

type EUICCProfileTarget struct {
	AgentID           string
	ProcessGeneration string
	SessionGeneration string
}

type EUICCDownloadTarget struct {
	AgentID           string
	ProcessGeneration string
	SessionGeneration string
}

type EUICCDiscoveryTarget struct {
	AgentID           string
	ProcessGeneration string
	SessionGeneration string
}

type EUICCNotificationTarget struct {
	AgentID           string
	ProcessGeneration string
	SessionGeneration string
}

func (server *Server) Statuses() []ConnectionStatus {
	server.mu.RLock()
	ids := make([]string, 0, len(server.agents))
	for id := range server.agents {
		ids = append(ids, id)
	}
	server.mu.RUnlock()
	sort.Strings(ids)
	statuses := make([]ConnectionStatus, 0, len(ids))
	for _, id := range ids {
		if status, found := server.Status(id); found {
			statuses = append(statuses, status)
		}
	}
	return statuses
}

func NewServer(tokens TokenResolver) (*Server, error) {
	if tokens == nil {
		return nil, errors.New("Agent token resolver is required")
	}
	return &Server{
		tokens: tokens, agents: make(map[string]*serverConnection),
		admitting: make(map[string]int), enrolling: make(map[string]bool),
		pingEvery: defaultPingEvery, pingWait: defaultPingWait,
	}, nil
}

// ReserveEnrollment serializes create-only publication with both established
// and pre-hello connections. No auth lookup is made while holding server.mu.
func (server *Server) ReserveEnrollment(id string) (func(), bool) {
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.agents[id] != nil || server.admitting[id] != 0 || server.enrolling[id] {
		return nil, false
	}
	server.enrolling[id] = true
	return func() {
		server.mu.Lock()
		delete(server.enrolling, id)
		server.mu.Unlock()
	}, true
}

// SetModemRouteAdmission installs the immutable Core-side modem route owner.
// It must be called before the first Agent connects.
func (server *Server) SetModemRouteAdmission(admission ModemRouteAdmission) error {
	if admission == nil {
		return errors.New("modem route admission is required")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.agents) != 0 || server.modemAdmission != nil {
		return errors.New("modem route admission cannot change after Agent service starts")
	}
	server.modemAdmission = admission
	return nil
}

// SetModemEventSink enables the additive Agent-originated event protocol. It
// must be installed before any Agent connects so the authenticated WebSocket
// upgrade header is a stable rolling-compatibility contract.
func (server *Server) SetModemEventSink(sink ModemEventSink) error {
	if sink == nil {
		return errors.New("modem event sink is required")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.agents) != 0 || server.events != nil {
		return errors.New("modem event sink cannot change after Agent service starts")
	}
	server.events = sink
	return nil
}

// ServeHTTP is mounted below the same HTTPS listener as browser/API routes.
// It accepts only an Agent-originated WebSocket and never opens a listener on
// the Agent host.
func (server *Server) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	agentID := strings.TrimSpace(request.Header.Get("X-MDD-Agent-ID"))
	if !validIdentifier(agentID) {
		http.Error(response, "invalid_agent", http.StatusBadRequest)
		return
	}
	// Capture before credential lookup; revocation and insertion share mu.
	server.mu.Lock()
	if server.enrolling[agentID] {
		server.mu.Unlock()
		http.Error(response, "agent_enrollment_pending", http.StatusServiceUnavailable)
		return
	}
	server.admitting[agentID]++
	credentialEpoch := server.credentialEpoch
	server.mu.Unlock()
	defer func() {
		server.mu.Lock()
		server.admitting[agentID]--
		if server.admitting[agentID] == 0 {
			delete(server.admitting, agentID)
		}
		server.mu.Unlock()
	}()
	token, err := server.tokens.TokenForAgent(request.Context(), agentID)
	if err != nil || len(token) < minimumTokenBytes || !bearerMatches(request.Header.Get("Authorization"), token) {
		http.Error(response, "unauthorized", http.StatusUnauthorized)
		return
	}
	modemEventsCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), modemEventsFeature)
	modemPolicyCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), modemPolicyFeature)
	modemSIMAPDUPrepareCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), modemSIMAPDUPrepareFeature)
	modemDataRenewCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), modemDataRenewFeature)
	modemSMSSessionCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), modemSMSSessionFeature)
	modemRecoveryCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), modemRecoveryFeature)
	simPINCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), simPINFeature)
	simPINConfigCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), simPINConfigFeature)
	readerReadbackCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), readerReadbackFeature)
	agentHostHealthCapable := featureEnabled(request.Header.Get(agentCapabilitiesHeader), agentHostHealthFeature)
	features := []string{}
	server.mu.RLock()
	defaultsAvailable := server.deviceDefaultsSource != nil
	detachAvailable := server.readerDetachAuthorizer != nil
	server.mu.RUnlock()
	if defaultsAvailable && featureEnabled(request.Header.Get(agentCapabilitiesHeader), deviceDefaultsFeature) {
		features = append(features, deviceDefaultsFeature)
	}
	if detachAvailable && featureEnabled(request.Header.Get(agentCapabilitiesHeader), ReaderDetachFeature) {
		features = append(features, ReaderDetachFeature)
	}
	if server.events != nil && modemEventsCapable {
		features = append(features, modemEventsFeature)
	}
	if modemPolicyCapable {
		features = append(features, modemPolicyFeature)
	}
	if modemPolicyCapable && modemSIMAPDUPrepareCapable {
		features = append(features, modemSIMAPDUPrepareFeature)
	}
	if modemDataRenewCapable {
		features = append(features, modemDataRenewFeature)
	}
	if modemDataRenewCapable && modemPolicyCapable && featureEnabled(request.Header.Get(agentCapabilitiesHeader), modemDataProbeFeature) {
		features = append(features, modemDataProbeFeature)
	}
	if modemSMSSessionCapable {
		features = append(features, modemSMSSessionFeature)
	}
	if modemRecoveryCapable {
		features = append(features, modemRecoveryFeature)
	}
	if simPINCapable {
		features = append(features, simPINFeature)
		if simPINConfigCapable {
			features = append(features, simPINConfigFeature)
		}
	}
	if readerReadbackCapable {
		features = append(features, readerReadbackFeature)
		if featureEnabled(request.Header.Get(agentCapabilitiesHeader), readerSIMIdentityFeature) {
			features = append(features, readerSIMIdentityFeature)
		}
	}
	if agentHostHealthCapable {
		features = append(features, agentHostHealthFeature)
	}
	if featureEnabled(request.Header.Get(agentCapabilitiesHeader), "reader-metadata-recovery-v1") {
		features = append(features, "reader-metadata-recovery-v1")
	}
	if featureEnabled(request.Header.Get(agentCapabilitiesHeader), AgentRestartFeature) {
		features = append(features, AgentRestartFeature)
	}
	if featureEnabled(request.Header.Get(agentCapabilitiesHeader), HostedTelephonyFeature) {
		features = append(features, HostedTelephonyFeature)
	}
	if featureEnabled(request.Header.Get(agentCapabilitiesHeader), WebRTCMediaFeature) {
		features = append(features, WebRTCMediaFeature)
	}
	wireFeatures := append(append([]string(nil), features...), readerDiagnosticFeature)
	response.Header().Set(agentFeaturesHeader, strings.Join(wireFeatures, ","))
	socket, err := websocket.Accept(response, request, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	socket.SetReadLimit(maximumMessage)
	defer socket.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	first, err := readEnvelope(ctx, socket)
	cancel()
	if err != nil || first.validate() != nil || first.Kind != kindHello || first.Hello.AgentID != agentID {
		_ = socket.Close(websocket.StatusPolicyViolation, "invalid hello")
		return
	}
	connection := &serverConnection{
		hello: *first.Hello, socket: socket, closed: make(chan struct{}),
		connectionEpoch: server.nextConnEpoch.Add(1),
		pending:         make(map[string]chan envelope), connectedAt: time.Now(),
		modemFlaps: &server.modemFlaps,
	}
	connection.capabilities = append([]string(nil), features...)
	connection.lastSeen.Store(connection.connectedAt.UnixNano())
	// H12: Read-only restore of Core-scoped detached session fences for the same
	// (AgentID, ProcessGeneration) before admission; NEVER mutate or retire
	// prior-generation detach records until server.add confirms admission!
	server.restoreDetachedSessionsForConnection(connection)
	// Publish and acknowledge under the connection lock. AuthenticateAKA must
	// acquire this lock before it can enqueue/write a request, so hello_ack is
	// always the first server frame observed by the Agent.
	connection.mu.Lock()
	admitted, superseded := server.add(connection, credentialEpoch)
	if !admitted {
		connection.mu.Unlock()
		_ = socket.Close(websocket.StatusPolicyViolation, "Agent admission changed")
		return
	}
	defer server.remove(connection)
	ackContext, cancelAck := context.WithTimeout(request.Context(), 10*time.Second)
	connection.writeMu.Lock()
	err = writeEnvelope(ackContext, socket, envelope{Kind: kindHelloAck})
	connection.writeMu.Unlock()
	cancelAck()
	connection.mu.Unlock()
	if superseded != nil {
		_ = superseded.socket.CloseNow()
		superseded.mu.Lock()
		select {
		case <-superseded.closed:
		default:
			close(superseded.closed)
		}
		superseded.mu.Unlock()
		server.notifyAgentDisconnect(superseded.hello.AgentID, superseded.hello.ProcessGeneration, superseded.connectionEpoch)
	}
	if err != nil {
		return
	}
	// H12: Only AFTER connection admission succeeds, attempt retryable cleanup of
	// any prior-generation detach records (keeping records on failure until
	// provider release confirms success).
	go server.reconcilePriorProcessDetachRecords(context.Background(), connection.hello.AgentID, connection.hello.ProcessGeneration)
	server.notifyChanged()
	connectionContext, stopConnection := context.WithCancel(request.Context())
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		connection.keepalive(connectionContext, server.pingEvery, server.pingWait)
	}()
	server.readLoop(connectionContext, connection)
	stopConnection()
	<-pingDone
}

func (server *Server) Status(agentID string) (ConnectionStatus, bool) {
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ConnectionStatus{}, false
	}
	connection.healthMu.RLock()
	lastReport := connection.lastReport
	topologyRevision := connection.topologyRev
	topology := cloneTopology(connection.topology)
	connection.healthMu.RUnlock()
	return ConnectionStatus{
		AgentID: connection.hello.AgentID, ProcessGeneration: connection.hello.ProcessGeneration,
		ConnectionEpoch: connection.connectionEpoch,
		ConnectedAt:     connection.connectedAt, LastSeen: time.Unix(0, connection.lastSeen.Load()),
		LastReport: lastReport, TopologyRevision: topologyRevision, Topology: topology,
		Capabilities: append([]string(nil), connection.capabilities...),
	}, true
}

// DisconnectAgent invalidates already-authenticated control sessions after a
// credential change. An empty Agent ID disconnects every current Agent.
func (server *Server) DisconnectAgent(agentID string) {
	agentID = strings.TrimSpace(agentID)
	server.mu.Lock()
	// Invalidate pending handshakes as well as already registered sockets.
	// Unrelated live Agents are not disconnected.
	server.credentialEpoch++
	connections := make([]*serverConnection, 0, len(server.agents))
	for currentID, connection := range server.agents {
		if agentID == "" || currentID == agentID {
			connection.revoked = true
			connections = append(connections, connection)
		}
	}
	server.mu.Unlock()
	for _, connection := range connections {
		connection.socket.CloseNow()
	}
	if len(connections) > 0 {
		server.notifyChanged()
	}
}

func (server *Server) AuthenticateAKA(ctx context.Context, agentID, processGeneration string, request AKARequest) (AKAResponse, error) {
	if err := request.Validate(); err != nil {
		return AKAResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return AKAResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return AKAResponse{}, ErrGenerationMismatch
	}
	if (request.DeviceKind == "" || request.DeviceKind == AKADeviceReader) && connection.isSessionDetached(request.SessionGeneration) {
		return AKAResponse{}, ErrCardOffline
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindAKARequest, AKARequest: &request})
	if err != nil {
		return AKAResponse{}, err
	}
	if message.AKAResult == nil {
		return AKAResponse{}, errors.New("Agent returned an empty AKA response")
	}
	if err := message.AKAResult.ValidateFor(request); err != nil {
		return AKAResponse{}, err
	}
	if message.AKAResult.Failure != nil {
		return *message.AKAResult, message.AKAResult.Failure
	}
	return *message.AKAResult, nil
}

func (server *Server) ExecuteEUICCProfile(ctx context.Context, agentID, processGeneration string,
	request EUICCProfileRequest) (EUICCProfileResponse, error) {
	if err := request.Validate(); err != nil {
		return EUICCProfileResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return EUICCProfileResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return EUICCProfileResponse{}, ErrGenerationMismatch
	}
	if connection.isSessionDetached(request.SessionGeneration) {
		return EUICCProfileResponse{}, ErrCardOffline
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindEUICCRequest, EUICCRequest: &request})
	if err != nil {
		return EUICCProfileResponse{}, err
	}
	if message.EUICCResult == nil {
		return EUICCProfileResponse{}, errors.New("Agent returned an empty eUICC profile response")
	}
	if err := message.EUICCResult.ValidateFor(request); err != nil {
		return EUICCProfileResponse{}, err
	}
	if message.EUICCResult.Failure != nil {
		return *message.EUICCResult, message.EUICCResult.Failure
	}
	return *message.EUICCResult, nil
}

// ExecuteEUICCProfileCommand resolves EID+ICCID to one current insertion and
// never falls back to a reader name, first attachment, or another Agent.
func (server *Server) ExecuteEUICCProfileCommand(ctx context.Context,
	command EUICCProfileCommand) (EUICCProfileResponse, error) {
	if err := command.Validate(); err != nil {
		return EUICCProfileResponse{}, err
	}
	selected, err := server.ResolveEUICCProfileTarget(command.EID, command.ICCID)
	if err != nil {
		return EUICCProfileResponse{}, err
	}
	return server.ExecuteEUICCProfile(ctx, selected.AgentID, selected.ProcessGeneration,
		command.requestFor(selected.SessionGeneration))
}

func (server *Server) ResolveEUICCProfileTarget(eid, iccid string) (EUICCProfileTarget, error) {
	if !validEID(eid) || (iccid != "" && !validCardID(iccid)) {
		return EUICCProfileTarget{}, errors.New("invalid eUICC profile target")
	}
	var matches []EUICCProfileTarget
	for _, status := range server.Statuses() {
		if status.Topology == nil || status.Topology.ReaderCondition != ReaderReady {
			continue
		}
		for _, reader := range status.Topology.Readers {
			if (iccid != "" && reader.IdentityState != CardIdentified) || !reader.CardPresent {
				continue
			}
			for _, slot := range ReaderEUICCs(reader) {
				if iccid == "" {
					if slot.EUICC.EID == eid && slot.EUICC.InventoryRefresh {
						matches = append(matches, EUICCProfileTarget{AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration, SessionGeneration: reader.SessionGeneration})
					}
					continue
				}
				if slot.EUICC.EID != eid || !slot.EUICC.ProfilesAvailable || !slot.EUICC.ProfileManagement {
					continue
				}
				for _, profile := range slot.EUICC.Profiles {
					if profile.ICCID == iccid {
						matches = append(matches, EUICCProfileTarget{
							AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
							SessionGeneration: reader.SessionGeneration,
						})
					}
				}
			}
		}
	}
	if len(matches) == 0 {
		return EUICCProfileTarget{}, ErrCardOffline
	}
	if len(matches) != 1 {
		return EUICCProfileTarget{}, ErrCardAmbiguous
	}
	return matches[0], nil
}

func (server *Server) ExecuteEUICCDownload(ctx context.Context, agentID, processGeneration string,
	request EUICCDownloadRequest) (EUICCDownloadResponse, error) {
	if err := request.Validate(); err != nil {
		return EUICCDownloadResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return EUICCDownloadResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return EUICCDownloadResponse{}, ErrGenerationMismatch
	}
	if connection.isSessionDetached(request.SessionGeneration) {
		return EUICCDownloadResponse{}, ErrCardOffline
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindDownloadRequest, DownloadRequest: &request})
	if err != nil {
		return EUICCDownloadResponse{}, err
	}
	if message.DownloadResult == nil {
		return EUICCDownloadResponse{}, errors.New("Agent returned an empty eUICC download response")
	}
	if err := message.DownloadResult.ValidateFor(request); err != nil {
		return EUICCDownloadResponse{}, err
	}
	if message.DownloadResult.Failure != nil {
		return *message.DownloadResult, message.DownloadResult.Failure
	}
	return *message.DownloadResult, nil
}

func (server *Server) ExecuteEUICCDownloadCommand(ctx context.Context,
	command EUICCDownloadCommand) (EUICCDownloadResponse, error) {
	if err := command.Validate(); err != nil {
		return EUICCDownloadResponse{}, err
	}
	selected, err := server.ResolveEUICCDownloadTarget(command.EID)
	if err != nil {
		return EUICCDownloadResponse{}, err
	}
	return server.ExecuteEUICCDownload(ctx, selected.AgentID, selected.ProcessGeneration,
		command.requestFor(selected.SessionGeneration))
}

// ResolveEUICCDownloadTarget permits blank eUICCs while still requiring one
// exact live EID and an Agent that explicitly advertises download support.
func (server *Server) ResolveEUICCDownloadTarget(eid string) (EUICCDownloadTarget, error) {
	if !validEID(eid) {
		return EUICCDownloadTarget{}, errors.New("invalid eUICC download target")
	}
	var matches []EUICCDownloadTarget
	for _, status := range server.Statuses() {
		if status.Topology == nil || status.Topology.ReaderCondition != ReaderReady {
			continue
		}
		for _, reader := range status.Topology.Readers {
			if reader.IdentityState != CardIdentified {
				continue
			}
			for _, slot := range ReaderEUICCs(reader) {
				if slot.EUICC.EID == eid && slot.EUICC.ProfileDownload {
					matches = append(matches, EUICCDownloadTarget{
						AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
						SessionGeneration: reader.SessionGeneration,
					})
				}
			}
		}
	}
	if len(matches) == 0 {
		return EUICCDownloadTarget{}, ErrCardOffline
	}
	if len(matches) != 1 {
		return EUICCDownloadTarget{}, ErrCardAmbiguous
	}
	return matches[0], nil
}

func (server *Server) ExecuteEUICCDiscovery(ctx context.Context, agentID, processGeneration string,
	request EUICCDiscoveryRequest) (EUICCDiscoveryResponse, error) {
	if err := request.Validate(); err != nil {
		return EUICCDiscoveryResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return EUICCDiscoveryResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return EUICCDiscoveryResponse{}, ErrGenerationMismatch
	}
	if connection.isSessionDetached(request.SessionGeneration) {
		return EUICCDiscoveryResponse{}, ErrCardOffline
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindDiscoveryRequest, DiscoveryRequest: &request})
	if err != nil {
		return EUICCDiscoveryResponse{}, err
	}
	if message.DiscoveryResult == nil {
		return EUICCDiscoveryResponse{}, errors.New("Agent returned an empty eUICC discovery response")
	}
	if err := message.DiscoveryResult.ValidateFor(request); err != nil {
		return EUICCDiscoveryResponse{}, err
	}
	if message.DiscoveryResult.Failure != nil {
		return *message.DiscoveryResult, message.DiscoveryResult.Failure
	}
	return *message.DiscoveryResult, nil
}

func (server *Server) ExecuteEUICCDiscoveryCommand(ctx context.Context,
	command EUICCDiscoveryCommand) (EUICCDiscoveryResponse, error) {
	if err := command.Validate(); err != nil {
		return EUICCDiscoveryResponse{}, err
	}
	selected, err := server.ResolveEUICCDiscoveryTarget(command.EID)
	if err != nil {
		return EUICCDiscoveryResponse{}, err
	}
	return server.ExecuteEUICCDiscovery(ctx, selected.AgentID, selected.ProcessGeneration,
		command.requestFor(selected.SessionGeneration))
}

func (server *Server) ResolveEUICCDiscoveryTarget(eid string) (EUICCDiscoveryTarget, error) {
	if !validEID(eid) {
		return EUICCDiscoveryTarget{}, errors.New("invalid eUICC discovery target")
	}
	var matches []EUICCDiscoveryTarget
	for _, status := range server.Statuses() {
		if status.Topology == nil || status.Topology.ReaderCondition != ReaderReady {
			continue
		}
		for _, reader := range status.Topology.Readers {
			if reader.IdentityState != CardIdentified {
				continue
			}
			for _, slot := range ReaderEUICCs(reader) {
				if slot.EUICC.EID == eid && slot.EUICC.ProfileDiscovery {
					matches = append(matches, EUICCDiscoveryTarget{
						AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
						SessionGeneration: reader.SessionGeneration,
					})
				}
			}
		}
	}
	if len(matches) == 0 {
		return EUICCDiscoveryTarget{}, ErrCardOffline
	}
	if len(matches) != 1 {
		return EUICCDiscoveryTarget{}, ErrCardAmbiguous
	}
	return matches[0], nil
}

func (server *Server) ExecuteEUICCNotification(ctx context.Context, agentID, processGeneration string,
	request EUICCNotificationRequest) (EUICCNotificationResponse, error) {
	if err := request.Validate(); err != nil {
		return EUICCNotificationResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return EUICCNotificationResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return EUICCNotificationResponse{}, ErrGenerationMismatch
	}
	if connection.isSessionDetached(request.SessionGeneration) {
		return EUICCNotificationResponse{}, ErrCardOffline
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindNotificationRequest, NotificationRequest: &request})
	if err != nil {
		return EUICCNotificationResponse{}, err
	}
	if message.NotificationResult == nil {
		return EUICCNotificationResponse{}, errors.New("Agent returned an empty eUICC notification response")
	}
	if err := message.NotificationResult.ValidateFor(request); err != nil {
		return EUICCNotificationResponse{}, err
	}
	if message.NotificationResult.Failure != nil {
		return *message.NotificationResult, message.NotificationResult.Failure
	}
	return *message.NotificationResult, nil
}

func (server *Server) ExecuteEUICCNotificationCommand(ctx context.Context,
	command EUICCNotificationCommand) (EUICCNotificationResponse, error) {
	if err := command.Validate(); err != nil {
		return EUICCNotificationResponse{}, err
	}
	selected, err := server.resolveEUICCNotificationTarget(command.EID, command.Action)
	if err != nil {
		return EUICCNotificationResponse{}, err
	}
	return server.ExecuteEUICCNotification(ctx, selected.AgentID, selected.ProcessGeneration,
		command.requestFor(selected.SessionGeneration))
}

func (server *Server) ResolveEUICCNotificationTarget(eid string) (EUICCNotificationTarget, error) {
	return server.resolveEUICCNotificationTarget(eid, "")
}

func (server *Server) resolveEUICCNotificationTarget(eid string, action EUICCNotificationAction) (EUICCNotificationTarget, error) {
	if !validEID(eid) {
		return EUICCNotificationTarget{}, errors.New("invalid eUICC notification target")
	}
	var matches []EUICCNotificationTarget
	for _, status := range server.Statuses() {
		if status.Topology == nil || status.Topology.ReaderCondition != ReaderReady {
			continue
		}
		for _, reader := range status.Topology.Readers {
			if reader.IdentityState != CardIdentified {
				continue
			}
			for _, slot := range ReaderEUICCs(reader) {
				capable := slot.EUICC.NotificationInventory
				if action == EUICCNotificationDeliver {
					capable = slot.EUICC.NotificationDelivery
				} else if action == EUICCNotificationRemove {
					capable = slot.EUICC.NotificationRemoval
				} else if action == EUICCNotificationArchive || action == EUICCNotificationReplay {
					capable = slot.EUICC.SoftDelete && slot.EUICC.NotificationInventory
				}
				if slot.EUICC.EID == eid && capable {
					matches = append(matches, EUICCNotificationTarget{
						AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
						SessionGeneration: reader.SessionGeneration,
					})
				}
			}
		}
	}
	if len(matches) == 0 {
		return EUICCNotificationTarget{}, ErrCardOffline
	}
	if len(matches) != 1 {
		return EUICCNotificationTarget{}, ErrCardAmbiguous
	}
	return matches[0], nil
}

func (server *Server) ExecuteModem(ctx context.Context, agentID, processGeneration string, request ModemRequest) (ModemResponse, error) {
	if err := request.Validate(); err != nil {
		return ModemResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ModemResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ModemResponse{}, ErrGenerationMismatch
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindModemRequest, ModemRequest: &request})
	if err != nil {
		return ModemResponse{}, err
	}
	if message.ModemResult == nil {
		return ModemResponse{}, errors.New("Agent returned an empty modem response")
	}
	if err := message.ModemResult.ValidateFor(request); err != nil {
		return ModemResponse{}, err
	}
	if message.ModemResult.Failure != nil {
		return *message.ModemResult, message.ModemResult.Failure
	}
	return *message.ModemResult, nil
}

// ExecuteProvision forwards one fully identity-fenced provisioning request.
// The Agent may return unknown when no hardware executor is installed.
func (server *Server) ExecuteProvision(ctx context.Context, agentID, processGeneration string, request ProvisionRequest) (ProvisionResponse, error) {
	return server.executeProvision(ctx, agentID, processGeneration, request, false)
}

func (server *Server) executeProvision(ctx context.Context, agentID, processGeneration string, request ProvisionRequest,
	allowSessionRebind bool) (ProvisionResponse, error) {
	if err := request.Validate(); err != nil {
		return ProvisionResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ProvisionResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ProvisionResponse{}, ErrGenerationMismatch
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindProvisionRequest, ProvisionRequest: &request})
	if err != nil {
		return ProvisionResponse{}, err
	}
	if message.ProvisionResult == nil {
		return ProvisionResponse{}, errors.New("Agent returned an empty provision response")
	}
	result := *message.ProvisionResult
	if result.OperationID != request.OperationID || result.EquipmentID != request.EquipmentID ||
		result.CardID != request.CardID || !allowSessionRebind && result.SIMSessionGeneration != request.SIMSessionGeneration {
		return ProvisionResponse{}, errors.New("Agent returned a mismatched provision response")
	}
	if err := result.Validate(); err != nil {
		return ProvisionResponse{}, err
	}
	if result.State == ProvisionUnknown {
		return result, nil
	}
	return result, nil
}

// ReconcileProvision uses the existing provision transport with an explicit
// read-only request bit. The Agent must never perform writes for this call.
func (server *Server) ReconcileProvision(ctx context.Context, agentID, processGeneration string, request ProvisionRequest) (ProvisionResponse, error) {
	request.ReadOnly = true
	return server.executeProvision(ctx, agentID, processGeneration, request, true)
}

// ReadReader forwards a read-only request to one exact PC/SC reader session.
func (server *Server) ReadReader(ctx context.Context, agentID, processGeneration string,
	request ReaderReadbackRequest) (ReaderReadbackResponse, error) {
	if err := request.Validate(); err != nil {
		return ReaderReadbackResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ReaderReadbackResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ReaderReadbackResponse{}, ErrGenerationMismatch
	}
	if connection.isSessionDetached(request.SIMSessionGeneration) {
		return ReaderReadbackResponse{}, ErrCardOffline
	}
	if request.Scope == ReaderReadbackSIMIdentity && !featureEnabled(strings.Join(connection.capabilities, ","), readerSIMIdentityFeature) {
		return ReaderReadbackResponse{}, ErrReaderSIMIdentityUnsupported
	}
	if !featureEnabled(strings.Join(connection.capabilities, ","), readerReadbackFeature) {
		return ReaderReadbackResponse{}, ErrReaderReadbackUnsupported
	}
	message, err := server.roundTrip(ctx, connection, envelope{
		Kind: kindReaderReadbackRequest, ReaderReadbackRequest: &request,
	})
	if err != nil {
		return ReaderReadbackResponse{}, err
	}
	if message.ReaderReadbackResult == nil {
		return ReaderReadbackResponse{}, errors.New("Agent returned an empty reader readback response")
	}
	result := *message.ReaderReadbackResult
	if err := result.ValidateFor(request); err != nil {
		return ReaderReadbackResponse{}, err
	}
	return result, nil
}

// ExecuteSIMPIN forwards a dedicated credential-bearing request only to the
// already resolved Agent process. Callers must resolve the exact insertion
// before invoking this method; the Agent performs the final session check.
func (server *Server) ExecuteSIMPIN(ctx context.Context, agentID, processGeneration string, request SIMPINRequest) (SIMPINResponse, error) {
	if err := request.Validate(); err != nil {
		return SIMPINResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return SIMPINResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return SIMPINResponse{}, ErrGenerationMismatch
	}
	if strings.TrimSpace(request.ReaderName) != "" && connection.isSessionDetached(request.SIMSessionGeneration) {
		return SIMPINResponse{}, ErrCardOffline
	}
	if (request.Action == SIMPINVerifyAndSave || request.Action == SIMPINRemoveSaved) &&
		!featureEnabled(strings.Join(connection.capabilities, ","), simPINConfigFeature) {
		failure := &RemoteError{Kind: "not_ready", Code: "sim_pin_configuration_unavailable"}
		return SIMPINResponse{OperationID: request.OperationID, CardID: request.CardID,
			ReaderName: request.ReaderName, AttachmentID: request.AttachmentID, EquipmentID: request.EquipmentID,
			SIMSessionGeneration: request.SIMSessionGeneration, Action: request.Action, State: "unavailable", Failure: failure}, failure
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindSIMPINRequest, SIMPINRequest: &request})
	if err != nil {
		return SIMPINResponse{}, err
	}
	if message.SIMPINResult == nil {
		return SIMPINResponse{}, errors.New("Agent returned an empty SIM PIN response")
	}
	result := *message.SIMPINResult
	if result.Validate() != nil || result.OperationID != request.OperationID || result.CardID != request.CardID ||
		result.ReaderName != request.ReaderName || result.AttachmentID != request.AttachmentID ||
		result.EquipmentID != request.EquipmentID || result.Action != request.Action ||
		result.SIMSessionGeneration != request.SIMSessionGeneration {
		return SIMPINResponse{}, errors.New("Agent returned a mismatched SIM PIN response")
	}
	if result.Failure != nil {
		return result, result.Failure
	}
	return result, nil
}

func (server *Server) ExecuteModemRecovery(ctx context.Context, agentID, processGeneration string,
	request ModemRecoveryRequest,
) (ModemRecoveryResponse, error) {
	if err := request.Validate(); err != nil {
		return ModemRecoveryResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ModemRecoveryResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ModemRecoveryResponse{}, ErrGenerationMismatch
	}
	if !featureEnabled(strings.Join(connection.capabilities, ","), modemRecoveryFeature) {
		return ModemRecoveryResponse{}, ErrModemOffline
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindModemRecoveryRequest, ModemRecoveryRequest: &request})
	if err != nil {
		return ModemRecoveryResponse{}, err
	}
	if message.ModemRecoveryResult == nil {
		return ModemRecoveryResponse{}, errors.New("Agent returned an empty modem recovery response")
	}
	result := *message.ModemRecoveryResult
	if err := result.ValidateFor(request); err != nil {
		return ModemRecoveryResponse{}, err
	}
	if result.Failure != nil {
		return result, result.Failure
	}
	return result, nil
}

func (server *Server) ExecuteModemRecoveryCommand(ctx context.Context,
	command ModemRecoveryCommand,
) (ModemRecoveryResponse, error) {
	if err := command.Validate(); err != nil {
		return ModemRecoveryResponse{}, err
	}
	target, err := server.ResolveModemRecoveryTarget(command.EquipmentID, command.CardID)
	if err != nil || target.SIMSessionGeneration == "" {
		return ModemRecoveryResponse{}, ErrModemOffline
	}
	request := ModemRecoveryRequest{ModemRecoveryCommand: command, ProcessGeneration: target.ProcessGeneration,
		AttachmentID: target.AttachmentID, SIMSessionGeneration: target.SIMSessionGeneration}
	if command.ExpectedTarget != nil && !command.ExpectedTarget.Matches(target) {
		return ModemRecoveryResponse{}, ErrGenerationMismatch
	}
	return server.ExecuteModemRecovery(ctx, target.AgentID, target.ProcessGeneration, request)
}

func (server *Server) ResolveModemRecoveryTarget(equipmentID, cardID string) (ModemTarget, error) {
	if !validEquipmentID(equipmentID) || !validCardID(cardID) {
		return ModemTarget{}, errors.New("invalid modem recovery target")
	}
	statuses := server.Statuses()
	switch countCardOccurrences(statuses, cardID) {
	case 0:
		return ModemTarget{}, ErrModemOffline
	case 1:
	default:
		return ModemTarget{}, ErrModemAmbiguous
	}
	requiredAgent, constrained, err := server.requiredModemAgent(equipmentID, cardID, statuses)
	if err != nil {
		return ModemTarget{}, err
	}
	matches := []ModemTarget{}
	now := time.Now().UTC()
	for _, status := range statuses {
		if constrained && status.AgentID != requiredAgent ||
			!featureEnabled(strings.Join(status.Capabilities, ","), modemRecoveryFeature) ||
			status.Topology == nil || status.Topology.ModemCondition != ModemReady || status.LastReport.IsZero() ||
			now.Before(status.LastReport) || now.Sub(status.LastReport) > 30*time.Second {
			continue
		}
		for _, modem := range status.Topology.Modems {
			if modem.AttachmentID != "" && modem.EquipmentID == equipmentID && modem.Condition == "ready" &&
				modem.SIM.State == "ready" && modem.SIM.ICCID == cardID && modem.SIM.SessionGeneration != "" &&
				modem.AT.State == "ready" {
				matches = append(matches, ModemTarget{AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
					AttachmentID: modem.AttachmentID, EquipmentID: equipmentID, CardID: cardID,
					SIMSessionGeneration: modem.SIM.SessionGeneration, TopologyObservedAt: status.LastReport})
			}
		}
	}
	if len(matches) == 0 {
		return ModemTarget{}, ErrModemOffline
	}
	if len(matches) != 1 {
		return ModemTarget{}, ErrModemAmbiguous
	}
	return matches[0], nil
}

// ExecuteModemCommand resolves stable equipment and SIM identities to one
// current Agent process/attachment, then sends the exact fenced request over
// that Agent's existing WSS connection.
func (server *Server) ExecuteModemCommand(ctx context.Context, command ModemCommand) (ModemResponse, error) {
	if err := command.Validate(); err != nil {
		return ModemResponse{}, err
	}
	selected, err := server.ResolveModemTargetForAction(command.EquipmentID, command.CardID, command.Action)
	if err != nil {
		return ModemResponse{}, err
	}
	return server.ExecuteModem(ctx, selected.AgentID, selected.ProcessGeneration,
		command.requestFor(selected))
}

func (server *Server) ExecuteModemPolicy(ctx context.Context, agentID, processGeneration string,
	request ModemPolicyRequest) (ModemPolicyResponse, error) {
	if err := request.Validate(); err != nil {
		return ModemPolicyResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ModemPolicyResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ModemPolicyResponse{}, ErrGenerationMismatch
	}
	if request.Action == ModemPolicyPrepareSIMAPDU &&
		!featureEnabled(strings.Join(connection.capabilities, ","), modemSIMAPDUPrepareFeature) {
		return ModemPolicyResponse{}, errors.New("Agent does not support on-demand SIM APDU preparation")
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindPolicyRequest, PolicyRequest: &request})
	if err != nil {
		return ModemPolicyResponse{}, err
	}
	if message.PolicyResult == nil {
		return ModemPolicyResponse{}, errors.New("Agent returned an empty modem policy response")
	}
	if err := message.PolicyResult.ValidateFor(request); err != nil {
		return ModemPolicyResponse{}, err
	}
	if message.PolicyResult.Failure != nil {
		return *message.PolicyResult, message.PolicyResult.Failure
	}
	return *message.PolicyResult, nil
}

func (server *Server) ExecuteModemPolicyCommand(ctx context.Context,
	command ModemPolicyCommand) (ModemPolicyResponse, error) {
	if err := command.Validate(); err != nil {
		return ModemPolicyResponse{}, err
	}
	target, session, err := server.ResolveModemPolicyTarget(command.EquipmentID, command.CardID)
	if err != nil {
		return ModemPolicyResponse{}, err
	}
	target.SIMSessionGeneration = session
	if command.ExpectedTarget != nil && !command.ExpectedTarget.Matches(target) {
		return ModemPolicyResponse{}, ErrGenerationMismatch
	}
	return server.ExecuteModemPolicy(ctx, target.AgentID, target.ProcessGeneration, command.requestFor(target, session))
}

func (server *Server) ResolveModemPolicyTarget(equipmentID, cardID string) (ModemTarget, string, error) {
	if !validEquipmentID(equipmentID) || !validCardID(cardID) {
		return ModemTarget{}, "", errors.New("invalid modem policy target")
	}
	statuses := server.Statuses()
	requiredAgent, constrained, err := server.requiredModemAgent(equipmentID, cardID, statuses)
	if err != nil {
		return ModemTarget{}, "", err
	}
	var matches []struct {
		target  ModemTarget
		session string
	}
	for _, status := range statuses {
		if constrained && status.AgentID != requiredAgent || status.Topology == nil || status.Topology.ModemCondition != ModemReady {
			continue
		}
		for _, modem := range status.Topology.Modems {
			if modem.EquipmentID == equipmentID && modem.SIM.ICCID == cardID && modem.SIM.State == "ready" &&
				validIdentifier(modem.SIM.SessionGeneration) {
				matches = append(matches, struct {
					target  ModemTarget
					session string
				}{
					target: ModemTarget{AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
						AttachmentID: modem.AttachmentID, EquipmentID: equipmentID, CardID: cardID},
					session: modem.SIM.SessionGeneration})
			}
		}
	}
	if len(matches) == 0 {
		return ModemTarget{}, "", ErrModemOffline
	}
	if len(matches) != 1 {
		return ModemTarget{}, "", ErrModemAmbiguous
	}
	return matches[0].target, matches[0].session, nil
}

func (server *Server) ResolveModemTarget(equipmentID, cardID string) (ModemTarget, error) {
	return server.ResolveModemTargetForAction(equipmentID, cardID, ModemCallStatus)
}

// ResolveModemTargetForCardAction selects the current physical modem from the
// SIM identity alone. This is the adapted-mode route: presentation IMEI is a
// Provider identity and must never pin a SIM to one old modem. The returned
// target still contains the actual equipment, Agent process and attachment
// fences used by the operation request.
func (server *Server) ResolveModemTargetForCardAction(cardID string, action ModemAction) (ModemTarget, error) {
	return server.resolveModemTarget("", cardID, action, false)
}

// ResolveModemTargetForAction selects one current attachment that advertises
// the specific typed capability. SMS must not depend on voice readiness, and
// call/media must not be inferred from SMS readiness.
func (server *Server) ResolveModemTargetForAction(equipmentID, cardID string, action ModemAction) (ModemTarget, error) {
	return server.resolveModemTarget(equipmentID, cardID, action, true)
}

func (server *Server) resolveModemTarget(equipmentID, cardID string, action ModemAction,
	exactEquipment bool) (ModemTarget, error) {
	if (exactEquipment && !validEquipmentID(equipmentID)) || !validCardID(cardID) {
		return ModemTarget{}, errors.New("invalid modem target identity")
	}
	if !validModemAction(action) {
		return ModemTarget{}, errors.New("invalid modem target action")
	}
	if err := server.checkHostedCardConflictOrHostOnly(cardID); err != nil {
		if errors.Is(err, ErrCardAmbiguous) {
			return ModemTarget{}, ErrModemAmbiguous
		}
		return ModemTarget{}, err
	}
	requiresSMS := action == ModemSMSList || action == ModemSMSSend
	statuses := server.Statuses()
	var requiredAgent string
	var constrained bool
	var err error
	if exactEquipment {
		requiredAgent, constrained, err = server.requiredModemAgent(equipmentID, cardID, statuses)
	} else {
		requiredAgent, constrained, err = server.requiredCardAgent(cardID, statuses)
		if errors.Is(err, ErrCardOffline) {
			err = ErrModemOffline
		}
	}
	if err != nil {
		return ModemTarget{}, err
	}
	if !exactEquipment {
		switch countCardOccurrences(statuses, cardID) {
		case 0:
			return ModemTarget{}, ErrModemOffline
		case 1:
		default:
			return ModemTarget{}, ErrModemAmbiguous
		}
	}
	var matches []ModemTarget
	for _, status := range statuses {
		if constrained && status.AgentID != requiredAgent {
			continue
		}
		if requiresSMS && !featureEnabled(strings.Join(status.Capabilities, ","), modemSMSSessionFeature) {
			continue
		}
		if status.Topology == nil || status.Topology.ModemCondition != ModemReady {
			continue
		}
		for _, modem := range status.Topology.Modems {
			adaptedReady := exactEquipment || modem.Condition == "ready" && modem.SIM.State == "ready" &&
				modem.SIM.SessionGeneration != ""
			if (!exactEquipment || modem.EquipmentID == equipmentID) && adaptedReady && modem.SIM.ICCID == cardID &&
				(!requiresSMS || modem.SIM.SessionGeneration != "") &&
				modem.AT.State == "ready" &&
				(requiresSMS && modem.AT.SMS || !requiresSMS && modem.AT.CallSignalling) {
				matches = append(matches, ModemTarget{
					AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
					AttachmentID: modem.AttachmentID, EquipmentID: modem.EquipmentID, CardID: cardID,
					SIMSessionGeneration: modem.SIM.SessionGeneration,
					SMSC:                 modem.SIM.SMSC, SMSConfigured: modem.SIM.Configured, SMSError: modem.SIM.SMSError,
					TopologyObservedAt: status.LastReport,
				})
			}
		}
	}
	if len(matches) == 0 {
		return ModemTarget{}, ErrModemOffline
	}
	if len(matches) != 1 {
		return ModemTarget{}, ErrModemAmbiguous
	}
	return matches[0], nil
}

func (server *Server) ExecuteModemMedia(ctx context.Context, agentID, processGeneration string, request ModemMediaRequest) (ModemMediaResponse, error) {
	if err := request.Validate(); err != nil {
		return ModemMediaResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ModemMediaResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ModemMediaResponse{}, ErrGenerationMismatch
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindMediaRequest, MediaRequest: &request})
	if err != nil {
		return ModemMediaResponse{}, err
	}
	if message.MediaResult == nil {
		return ModemMediaResponse{}, errors.New("Agent returned an empty modem media response")
	}
	if err := message.MediaResult.ValidateFor(request); err != nil {
		return ModemMediaResponse{}, err
	}
	if message.MediaResult.Failure != nil {
		return *message.MediaResult, message.MediaResult.Failure
	}
	return *message.MediaResult, nil
}

// ExecuteModemMediaCommand resolves the same exact current attachment as call
// signalling. It never falls back to another modem, SIM, or Agent generation.
func (server *Server) ExecuteModemMediaCommand(ctx context.Context, command ModemMediaCommand) (ModemMediaResponse, error) {
	if err := command.Validate(); err != nil {
		return ModemMediaResponse{}, err
	}
	selected, err := server.ResolveModemTarget(command.EquipmentID, command.CardID)
	if err != nil {
		return ModemMediaResponse{}, err
	}
	return server.ExecuteModemMedia(ctx, selected.AgentID, selected.ProcessGeneration,
		command.requestFor(selected.AttachmentID))
}

// ResolveModemDataTarget deliberately depends on data capability and the
// persistent guard, not AT voice/SMS readiness. Borrowing remains unavailable
// unless the exact current attachment is already fail-closed by the Agent.
func (server *Server) ResolveModemDataTarget(equipmentID, cardID string) (ModemTarget, error) {
	return server.resolveModemDataTarget(equipmentID, cardID, true, false)
}

// ResolveModemDataTargetForCard is the adapted-mode data route. It is
// deliberately independent of voice and SMS capabilities while retaining the
// same global card-identity and raw-binding admission fences.
func (server *Server) ResolveModemDataTargetForCard(cardID string) (ModemTarget, error) {
	return server.resolveModemDataTarget("", cardID, false, false)
}

func (server *Server) ResolveRenewableModemDataTargetForCard(cardID string) (ModemTarget, error) {
	return server.resolveModemDataTarget("", cardID, false, true)
}

func (server *Server) resolveModemDataTarget(equipmentID, cardID string, exactEquipment, renewable bool) (ModemTarget, error) {
	if (exactEquipment && !validEquipmentID(equipmentID)) || !validCardID(cardID) {
		return ModemTarget{}, errors.New("invalid modem data target identity")
	}
	if err := server.checkHostedCardConflictOrHostOnly(cardID); err != nil {
		if errors.Is(err, ErrCardAmbiguous) {
			return ModemTarget{}, ErrModemAmbiguous
		}
		return ModemTarget{}, err
	}
	statuses := server.Statuses()
	var requiredAgent string
	var constrained bool
	var err error
	if exactEquipment {
		requiredAgent, constrained, err = server.requiredModemAgent(equipmentID, cardID, statuses)
	} else {
		requiredAgent, constrained, err = server.requiredCardAgent(cardID, statuses)
		if errors.Is(err, ErrCardOffline) {
			err = ErrModemOffline
		}
	}
	if err != nil {
		return ModemTarget{}, err
	}
	if !exactEquipment {
		switch countCardOccurrences(statuses, cardID) {
		case 0:
			return ModemTarget{}, ErrModemOffline
		case 1:
		default:
			return ModemTarget{}, ErrModemAmbiguous
		}
	}
	var matches []ModemTarget
	for _, status := range statuses {
		if constrained && status.AgentID != requiredAgent {
			continue
		}
		if status.Topology == nil || status.Topology.ModemCondition != ModemReady {
			continue
		}
		if renewable && !featureEnabled(strings.Join(status.Capabilities, ","), modemDataRenewFeature) {
			continue
		}
		for _, modem := range status.Topology.Modems {
			persistentDataReady := modem.Policy != nil && modem.Policy.ConnectionActive &&
				modem.Policy.ConnectionAvailable && modem.Policy.Desired.ConnectionEnabled && modem.Network.Data == "connected"
			adaptedReady := exactEquipment || modem.Condition == "ready" && modem.SIM.SessionGeneration != "" &&
				(modem.AT.State == "ready" || persistentDataReady)
			if (!exactEquipment || modem.EquipmentID == equipmentID) && adaptedReady &&
				modem.SIM.State == "ready" && modem.SIM.ICCID == cardID && modem.Capabilities.CellularData &&
				modem.Network.DataGuard == "protected" {
				target := ModemTarget{
					AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
					AttachmentID: modem.AttachmentID, EquipmentID: modem.EquipmentID, CardID: cardID,
				}
				// The additive data fence is sent only to Agents that negotiated the
				// data-renew protocol. Legacy Agents retain the old manual-session wire
				// shape during a Core-first rolling deployment.
				if featureEnabled(strings.Join(status.Capabilities, ","), modemDataRenewFeature) {
					target.SIMSessionGeneration = modem.SIM.SessionGeneration
				}
				matches = append(matches, target)
			}
		}
	}
	if len(matches) == 0 {
		return ModemTarget{}, ErrModemOffline
	}
	if len(matches) != 1 {
		return ModemTarget{}, ErrModemAmbiguous
	}
	return matches[0], nil
}

// countCardOccurrences counts physical card endpoints, not capabilities. A
// second reader or modem carrying the same ICCID makes every adapted paid
// operation ambiguous even when that second endpoint cannot perform the
// requested action. For multi-SE readers each secure element is one endpoint;
// the reader-level CardID is ignored when explicit SE slots are present.
func countCardOccurrences(statuses []ConnectionStatus, cardID string) int {
	count := 0
	for _, status := range statuses {
		if status.Topology == nil {
			continue
		}
		for _, reader := range status.Topology.Readers {
			if !reader.CardPresent || reader.IdentityState != CardIdentified {
				continue
			}
			slots := ReaderEUICCs(reader)
			if len(slots) == 0 {
				if reader.CardID == cardID {
					count++
				}
				continue
			}
			for _, slot := range slots {
				matched := false
				for _, profile := range slot.EUICC.Profiles {
					if profile.State == EUICCProfileEnabled && profile.ICCID == cardID {
						matched = true
						break
					}
				}
				if matched {
					count++
				}
			}
		}
		for _, modem := range status.Topology.Modems {
			if modem.SIM.State == "ready" && modem.SIM.ICCID == cardID && modem.SIM.SessionGeneration != "" {
				count++
			}
		}
	}
	return count
}

func (server *Server) requiredModemAgent(equipmentID, cardID string,
	statuses []ConnectionStatus) (string, bool, error) {
	server.mu.RLock()
	admission := server.modemAdmission
	server.mu.RUnlock()
	if admission == nil {
		return "", false, nil
	}
	agentID, constrained, err := admission.RequiredModemAgent(equipmentID, cardID, statuses)
	if err != nil {
		return "", constrained, err
	}
	if constrained && !validIdentifier(agentID) {
		return "", true, ErrModemOffline
	}
	return agentID, constrained, nil
}

func (server *Server) requiredCardAgent(cardID string, statuses []ConnectionStatus) (string, bool, error) {
	server.mu.RLock()
	admission := server.modemAdmission
	server.mu.RUnlock()
	if admission == nil {
		return "", false, nil
	}
	agentID, constrained, err := admission.RequiredCardAgent(cardID, statuses)
	if err != nil {
		return "", constrained, err
	}
	if constrained && !validIdentifier(agentID) {
		return "", true, ErrCardOffline
	}
	return agentID, constrained, nil
}

func (server *Server) ExecuteModemData(ctx context.Context, agentID, processGeneration string, request ModemDataRequest) (ModemDataResponse, error) {
	if err := request.Validate(); err != nil {
		return ModemDataResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return ModemDataResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return ModemDataResponse{}, ErrGenerationMismatch
	}
	if strings.HasPrefix(request.Purpose, "probe:") && !featureEnabled(strings.Join(connection.capabilities, ","), modemDataProbeFeature) {
		return ModemDataResponse{}, errors.New("cellular_data_policy_probe_unsupported")
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindDataRequest, DataRequest: &request})
	if err != nil {
		return ModemDataResponse{}, err
	}
	if message.DataResult == nil {
		return ModemDataResponse{}, errors.New("Agent returned an empty modem data response")
	}
	if err := message.DataResult.ValidateFor(request); err != nil {
		return ModemDataResponse{}, err
	}
	if message.DataResult.Failure != nil {
		return *message.DataResult, message.DataResult.Failure
	}
	return *message.DataResult, nil
}

func (server *Server) ExecuteModemDataCommand(ctx context.Context, command ModemDataCommand) (ModemDataResponse, error) {
	if err := command.Validate(); err != nil {
		return ModemDataResponse{}, err
	}
	selected, err := server.ResolveModemDataTarget(command.EquipmentID, command.CardID)
	if err != nil {
		return ModemDataResponse{}, err
	}
	return server.ExecuteModemData(ctx, selected.AgentID, selected.ProcessGeneration,
		command.requestFor(selected))
}

// ExecuteRawUSB sends one already resolved whole-modem transport action to an
// exact Agent process. Raw mode is intentionally not auto-resolved by ICCID:
// Core's persistent raw binding must select both source and importer Agents.
func (server *Server) ExecuteRawUSB(ctx context.Context, agentID, processGeneration string, request RawUSBRequest) (RawUSBResponse, error) {
	if err := request.Validate(); err != nil {
		return RawUSBResponse{}, err
	}
	server.mu.RLock()
	connection := server.agents[agentID]
	server.mu.RUnlock()
	if connection == nil {
		return RawUSBResponse{}, ErrAgentOffline
	}
	if connection.hello.ProcessGeneration != processGeneration {
		return RawUSBResponse{}, ErrGenerationMismatch
	}
	message, err := server.roundTrip(ctx, connection, envelope{Kind: kindRawUSBRequest, RawUSBRequest: &request})
	if err != nil {
		return RawUSBResponse{}, err
	}
	if message.RawUSBResult == nil {
		return RawUSBResponse{}, errors.New("Agent returned an empty raw USB response")
	}
	if err := message.RawUSBResult.ValidateFor(request); err != nil {
		return RawUSBResponse{}, err
	}
	if message.RawUSBResult.Failure != nil {
		return *message.RawUSBResult, message.RawUSBResult.Failure
	}
	return *message.RawUSBResult, nil
}

func (server *Server) roundTrip(ctx context.Context, connection *serverConnection, message envelope) (envelope, error) {
	requestID := fmt.Sprintf("req-%d", server.nextID.Add(1))
	reply := make(chan envelope, 1)
	server.mu.RLock()
	lease := server.maintenance[connection.hello.AgentID]
	if server.updateMaintenance != "" {
		server.mu.RUnlock()
		return envelope{}, ErrAgentMaintenance
	}
	permittedProfile := permittedEUICC(ctx, connection, lease, message)
	profilePermitRequested := ctx.Value(euiccMaintenanceKey{}) != nil
	restart := message.Kind == kindAgentRestartRequest && message.AgentRestartRequest != nil &&
		message.AgentRestartRequest.OperationID == lease && lease != "" &&
		message.AgentRestartRequest.ProcessGeneration == connection.hello.ProcessGeneration
	if (profilePermitRequested && !permittedProfile) || (lease != "" && !restart && !permittedProfile) || (message.Kind == kindAgentRestartRequest && !restart) {
		server.mu.RUnlock()
		return envelope{}, ErrAgentMaintenance
	}
	connection.mu.Lock()
	select {
	case <-connection.closed:
		connection.mu.Unlock()
		server.mu.RUnlock()
		return envelope{}, ErrAgentOffline
	default:
	}
	connection.pending[requestID] = reply
	connection.mu.Unlock()
	server.mu.RUnlock()
	defer connection.deletePending(requestID)
	message.RequestID = requestID
	uncertain := func(err error) error {
		if message.Kind == kindModemRecoveryRequest {
			return fmt.Errorf("%w: %w", ErrModemRecoveryUnknown, err)
		}
		return err
	}
	connection.writeMu.Lock()
	err := writeEnvelope(ctx, connection.socket, message)
	connection.writeMu.Unlock()
	if err != nil {
		return envelope{}, uncertain(fmt.Errorf("send Agent request: %w", err))
	}
	select {
	case <-ctx.Done():
		return envelope{}, uncertain(ctx.Err())
	case <-connection.closed:
		// A process restart may close immediately after its acknowledgement.
		// Preserve an already-dispatched response instead of racing it with EOF.
		select {
		case response := <-reply:
			return response, nil
		default:
			return envelope{}, uncertain(ErrAgentOffline)
		}
	case response := <-reply:
		return response, nil
	}
}

// AuthenticateCardAKA resolves a stable ICCID to one current Agent attachment,
// then delegates to the exact process/session fenced operation. A topology
// change between resolution and execution is rejected by the existing Agent
// generation checks; it is never redirected to a different card.
func (server *Server) AuthenticateCardAKA(ctx context.Context, challenge AKAChallenge) (AKAResponse, error) {
	if err := challenge.Validate(); err != nil {
		return AKAResponse{}, err
	}
	selected, err := server.ResolveCardRoute(challenge.CardID)
	if err != nil {
		return AKAResponse{}, err
	}
	request := challenge.requestFor(selected.SessionGeneration)
	if selected.Kind == "modem" {
		request = challenge.requestForModem(selected.SessionGeneration, selected.AttachmentID, selected.EquipmentID)
	}
	return server.AuthenticateAKA(ctx, selected.AgentID, selected.ProcessGeneration, request)
}

// ResolveCardRoute applies the same live Agent, generation, attachment and raw
// admission rules as AuthenticateCardAKA without sending a challenge. It is
// used to fence paid VoWiFi actions to the card that the browser selected.
func (server *Server) ResolveCardRoute(cardID string) (CardRouteTarget, error) {
	if !validCardID(cardID) {
		return CardRouteTarget{}, errors.New("invalid card route identity")
	}
	if err := server.checkHostedCardConflictOrHostOnly(cardID); err != nil {
		return CardRouteTarget{}, err
	}
	statuses := server.Statuses()
	requiredAgent, constrained, err := server.requiredCardAgent(cardID, statuses)
	if err != nil {
		return CardRouteTarget{}, err
	}
	var matches []CardRouteTarget
	for _, status := range statuses {
		if constrained && status.AgentID != requiredAgent {
			continue
		}
		if status.Topology == nil {
			continue
		}
		if status.Topology.ReaderCondition == ReaderReady {
			for _, reader := range status.Topology.Readers {
				if reader.IdentityState == CardIdentified && reader.CardID == cardID {
					matches = append(matches, CardRouteTarget{
						AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
						SessionGeneration: reader.SessionGeneration, CardID: cardID, Kind: "reader",
						ReaderName: reader.ReaderName,
					})
				}
			}
		}
		if status.Topology.ModemCondition == ModemReady {
			for _, modem := range status.Topology.Modems {
				if modem.AT.State == "ready" && modem.AT.SIMAPDU &&
					modem.SIM.State == "ready" && modem.SIM.ICCID == cardID {
					matches = append(matches, CardRouteTarget{
						AgentID: status.AgentID, ProcessGeneration: status.ProcessGeneration,
						SessionGeneration: modem.SIM.SessionGeneration, AttachmentID: modem.AttachmentID,
						EquipmentID: modem.EquipmentID, CardID: cardID, Kind: "modem",
					})
				}
			}
		}
	}
	if len(matches) == 0 {
		return CardRouteTarget{}, ErrCardOffline
	}
	if len(matches) != 1 {
		return CardRouteTarget{}, ErrCardAmbiguous
	}
	return matches[0], nil
}

func (server *Server) add(connection *serverConnection, credentialEpoch uint64) (bool, *serverConnection) {
	server.mu.Lock()
	defer server.mu.Unlock()
	if credentialEpoch != server.credentialEpoch {
		return false, nil
	}
	var superseded *serverConnection
	if existing, exists := server.agents[connection.hello.AgentID]; exists {
		if existing.hello.ProcessGeneration != connection.hello.ProcessGeneration {
			return false, nil
		}
		superseded = existing
		if !existing.revoked {
			server.recordUnexpectedDisconnectLocked(existing.hello.AgentID, time.Now().UTC())
		}
	}
	server.agents[connection.hello.AgentID] = connection
	return true, superseded
}

func (server *Server) remove(connection *serverConnection) {
	now := time.Now().UTC()
	removed := false
	server.mu.Lock()
	if server.agents[connection.hello.AgentID] == connection {
		delete(server.agents, connection.hello.AgentID)
		removed = true
		if !connection.revoked {
			server.recordUnexpectedDisconnectLocked(connection.hello.AgentID, now)
		}
	}
	server.mu.Unlock()
	connection.mu.Lock()
	select {
	case <-connection.closed:
	default:
		close(connection.closed)
	}
	connection.mu.Unlock()
	if removed {
		server.notifyAgentDisconnect(connection.hello.AgentID, connection.hello.ProcessGeneration, connection.connectionEpoch)
		server.notifyChanged()
	}
}

func (server *Server) recordUnexpectedDisconnectLocked(agentID string, now time.Time) {
	const burstWindow = 15 * time.Second
	server.agentDisconnects++
	cutoff := now.Add(-burstWindow)
	kept := server.disconnectHistory[:0]
	distinct := map[string]struct{}{agentID: {}}
	for _, entry := range server.disconnectHistory {
		if !entry.at.Before(cutoff) {
			kept = append(kept, entry)
			distinct[entry.agentID] = struct{}{}
		}
	}
	kept = append(kept, disconnectObservation{agentID: agentID, at: now})
	if len(kept) > 128 {
		kept = append([]disconnectObservation(nil), kept[len(kept)-128:]...)
	}
	server.disconnectHistory = kept
	if len(distinct) >= 2 && (server.lastBurstAt.IsZero() || !now.Before(server.lastBurstAt.Add(burstWindow))) {
		server.agentBurstDrops++
		server.lastBurstAt = now
	}
}

// LinkAnomalyCounters returns monotonic transport/hardware churn counters observed
// by Core across authenticated Agent sessions.
func (server *Server) LinkAnomalyCounters() (agentDisconnects, agentBurstDrops, modemFlaps uint64) {
	if server == nil {
		return 0, 0, 0
	}
	server.mu.RLock()
	agentDisconnects = server.agentDisconnects
	agentBurstDrops = server.agentBurstDrops
	server.mu.RUnlock()
	return agentDisconnects, agentBurstDrops, server.modemFlaps.Load()
}

func (server *Server) readLoop(ctx context.Context, connection *serverConnection) {
	if err := server.syncDeviceDefaults(ctx, connection); err != nil {
		return
	}
	for {
		message, err := readEnvelope(ctx, connection.socket)
		if err != nil {
			return
		}
		if message.validate() != nil {
			_ = connection.socket.Close(websocket.StatusPolicyViolation, "invalid response")
			return
		}
		if message.Kind == kindHealth {
			changed, err := connection.applyHealthWithChange(*message.Health)
			if err != nil {
				_ = connection.socket.Close(websocket.StatusPolicyViolation, "invalid health")
				return
			}
			connection.lastSeen.Store(time.Now().UnixNano())
			if changed {
				server.notifyChanged()
			}
			if err := server.syncDeviceDefaults(ctx, connection); err != nil {
				return
			}
			continue
		}
		if message.Kind == kindReaderDetachRequest {
			req := *message.ReaderDetachRequest
			reqID := message.RequestID
			connection.lastSeen.Store(time.Now().UnixNano())
			go server.handleReaderDetachRequest(ctx, connection, reqID, req)
			continue
		}
		if message.Kind == kindModemEvent {
			if server.events == nil || !featureEnabled(strings.Join(connection.capabilities, ","), modemEventsFeature) {
				_ = connection.socket.Close(websocket.StatusPolicyViolation, "modem events unavailable")
				return
			}
			disposition := server.events.AcceptModemEvent(ctx, AgentEventContext{
				AgentID: connection.hello.AgentID, ProcessGeneration: connection.hello.ProcessGeneration,
			}, *message.ModemEvent)
			ack := ModemEventAck{EventID: message.ModemEvent.EventID, Accepted: disposition.Accepted,
				Retryable: disposition.Retryable, Code: disposition.Code}
			if ack.Validate() != nil {
				_ = connection.socket.Close(websocket.StatusInternalError, "invalid modem event disposition")
				return
			}
			ackContext, cancel := context.WithTimeout(ctx, 5*time.Second)
			connection.writeMu.Lock()
			err = writeEnvelope(ackContext, connection.socket, envelope{Kind: kindModemEventAck, ModemEventAck: &ack})
			connection.writeMu.Unlock()
			cancel()
			if err != nil {
				return
			}
			connection.lastSeen.Store(time.Now().UnixNano())
			continue
		}
		if message.Kind == kindHostedLineReport {
			if !featureEnabled(strings.Join(connection.capabilities, ","), HostedTelephonyFeature) {
				_ = connection.socket.Close(websocket.StatusPolicyViolation, "hosted telephony not negotiated")
				return
			}
			ack, changed := server.applyHostedLineReport(connection, *message.HostedLineReport)
			if ack.Validate() != nil {
				_ = connection.socket.Close(websocket.StatusInternalError, "invalid hosted line ack")
				return
			}
			ackContext, cancel := context.WithTimeout(ctx, 5*time.Second)
			connection.writeMu.Lock()
			err = writeEnvelope(ackContext, connection.socket, envelope{Kind: kindHostedLineAck, HostedLineAck: &ack})
			connection.writeMu.Unlock()
			cancel()
			if err != nil {
				return
			}
			connection.lastSeen.Store(time.Now().UnixNano())
			if changed {
				server.notifyChanged()
			}
			continue
		}
		if message.Kind == kindTelephonyEvent {
			server.mu.RLock()
			sink := server.telephonyEvents
			server.mu.RUnlock()
			if sink == nil || !featureEnabled(strings.Join(connection.capabilities, ","), HostedTelephonyFeature) {
				_ = connection.socket.Close(websocket.StatusPolicyViolation, "telephony events unavailable")
				return
			}
			event := *message.TelephonyEvent
			if event.Fence.AgentID != connection.hello.AgentID || event.Fence.ProcessGeneration != connection.hello.ProcessGeneration {
				_ = connection.socket.Close(websocket.StatusPolicyViolation, "telephony event agent mismatch")
				return
			}
			disposition := sink.AcceptTelephonyEvent(ctx, AgentEventContext{
				AgentID: connection.hello.AgentID, ProcessGeneration: connection.hello.ProcessGeneration,
				ConnectionEpoch: connection.connectionEpoch,
			}, event)
			ack := TelephonyEventAck{
				SchemaVersion: SchemaVersion,
				OriginEventID: event.OriginEventID,
				Accepted:      disposition.Accepted,
				Duplicate:     disposition.Duplicate,
				Retryable:     disposition.Retryable,
				Code:          disposition.Code,
				CoreMessageID: disposition.CoreMessageID,
			}
			if ack.Validate() != nil {
				_ = connection.socket.Close(websocket.StatusInternalError, "invalid telephony event disposition")
				return
			}
			ackContext, cancel := context.WithTimeout(ctx, 5*time.Second)
			connection.writeMu.Lock()
			err = writeEnvelope(ackContext, connection.socket, envelope{Kind: kindTelephonyEventAck, TelephonyEventAck: &ack})
			connection.writeMu.Unlock()
			cancel()
			if err != nil {
				return
			}
			connection.lastSeen.Store(time.Now().UnixNano())
			continue
		}
		if message.Kind == kindMediaSignal {
			server.mu.RLock()
			sink := server.mediaSignals
			server.mu.RUnlock()
			if !featureEnabled(strings.Join(connection.capabilities, ","), WebRTCMediaFeature) {
				_ = connection.socket.Close(websocket.StatusPolicyViolation, "webrtc media signaling not negotiated")
				return
			}
			sig := *message.MediaSignal
			if sig.Fence.AgentID != connection.hello.AgentID || sig.Fence.ProcessGeneration != connection.hello.ProcessGeneration {
				_ = connection.socket.Close(websocket.StatusPolicyViolation, "media signal agent mismatch")
				return
			}
			connection.lastSeen.Store(time.Now().UnixNano())
			if sink != nil {
				sink.AcceptAgentSignal(ctx, AgentEventContext{
					AgentID: connection.hello.AgentID, ProcessGeneration: connection.hello.ProcessGeneration,
					ConnectionEpoch: connection.connectionEpoch,
				}, sig)
			}
			continue
		}
		if message.Kind != kindAgentRestartResponse && message.Kind != kindReaderReadbackResponse && message.Kind != kindProvisionResponse && message.Kind != kindModemRecoveryResponse &&
			message.Kind != kindAKAResponse && message.Kind != kindModemResponse && message.Kind != kindSIMPINResponse && message.Kind != kindMediaResponse &&
			message.Kind != kindDataResponse && message.Kind != kindPolicyResponse && message.Kind != kindRawUSBResponse &&
			message.Kind != kindEUICCResponse && message.Kind != kindDownloadResponse && message.Kind != kindDiscoveryResponse &&
			message.Kind != kindNotificationResponse && message.Kind != kindTelephonyResponse {
			_ = connection.socket.Close(websocket.StatusPolicyViolation, "invalid response")
			return
		}
		connection.mu.Lock()
		reply := connection.pending[message.RequestID]
		connection.mu.Unlock()
		if reply == nil {
			// A bounded Core operation may time out before a non-cancelable native
			// card call returns. Its late response has no pending consumer and must
			// not tear down unrelated Agent health or operations.
			continue
		}
		select {
		case reply <- message:
			connection.lastSeen.Store(time.Now().UnixNano())
		default:
			// Duplicate delivery is inert: only the first exact response can win.
			continue
		}
	}
}

func (connection *serverConnection) applyHealth(report HealthReport) error {
	_, err := connection.applyHealthWithChange(report)
	return err
}

func (connection *serverConnection) applyHealthWithChange(report HealthReport) (bool, error) {
	connection.healthMu.Lock()
	defer connection.healthMu.Unlock()
	if report.Sequence <= connection.healthSeq {
		return false, errors.New("Agent health sequence did not increase")
	}
	changed := false
	if report.Topology == nil {
		if connection.healthSeq == 0 || report.TopologyRevision != connection.wireTopoRev {
			return false, errors.New("Agent health heartbeat has no matching topology")
		}
	} else {
		if report.Topology.Host != nil && !featureEnabled(strings.Join(connection.capabilities, ","), agentHostHealthFeature) {
			return false, errors.New("Agent published host health without negotiation")
		}
		if !featureEnabled(strings.Join(connection.capabilities, ","), deviceDefaultsFeature) {
			for _, modem := range report.Topology.Modems {
				if modem.Policy != nil && modem.Policy.Enrollment != nil {
					return false, errors.New("Agent published device enrollment without negotiation")
				}
			}
		}
		if !featureEnabled(strings.Join(connection.capabilities, ","), modemSIMAPDUPrepareFeature) {
			for _, modem := range report.Topology.Modems {
				if modem.AT.SIMAPDUOnDemand {
					return false, errors.New("Agent published on-demand SIM APDU without negotiation")
				}
			}
		}
		incoming := cloneTopology(report.Topology)
		connection.filterDetachedTopologyLocked(incoming)
		canonicalRevision, err := incoming.Revision()
		if err != nil {
			return false, err
		}
		if connection.modemFlaps != nil && connection.healthSeq > 0 && connection.topology != nil && len(connection.topology.Modems) > 0 {
			nextByEquip := make(map[string]string, len(incoming.Modems))
			for _, modem := range incoming.Modems {
				if modem.EquipmentID != "" {
					nextByEquip[modem.EquipmentID] = modem.AttachmentID
				}
			}
			for _, prev := range connection.topology.Modems {
				if prev.EquipmentID == "" {
					continue
				}
				if nextAttach, ok := nextByEquip[prev.EquipmentID]; !ok || (prev.AttachmentID != "" && nextAttach != prev.AttachmentID) {
					connection.modemFlaps.Add(1)
				}
			}
		}
		changed = connection.topologyRev != canonicalRevision || connection.topology == nil
		connection.topology = incoming
		// The authenticated Agent's wire revision is valid only for deciding
		// whether its later lightweight heartbeat refers to the same payload.
		// Core publishes its own canonical revision so additive struct fields do
		// not make a Core-first rolling upgrade reject an older Agent.
		connection.wireTopoRev = report.TopologyRevision
		connection.topologyRev = canonicalRevision
	}
	connection.healthSeq = report.Sequence
	connection.lastReport = time.Now()
	return changed, nil
}

func cloneTopology(source *TopologySnapshot) *TopologySnapshot {
	if source == nil {
		return nil
	}
	copy := NormalizeTopology(*source)
	return &copy
}

func (connection *serverConnection) keepalive(ctx context.Context, every, wait time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	missed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingContext, cancel := context.WithTimeout(ctx, wait)
			err := connection.socket.Ping(pingContext)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				missed++
				if missed >= 2 {
					connection.socket.CloseNow()
					return
				}
				continue
			}
			missed = 0
			connection.lastSeen.Store(time.Now().UnixNano())
		}
	}
}

func (connection *serverConnection) deletePending(requestID string) {
	connection.mu.Lock()
	delete(connection.pending, requestID)
	connection.mu.Unlock()
}

func bearerMatches(header, token string) bool {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	presented := sha256.Sum256([]byte(strings.TrimPrefix(header, prefix)))
	expected := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(presented[:], expected[:]) == 1
}
