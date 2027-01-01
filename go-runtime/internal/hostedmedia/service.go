package hostedmedia

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/numberpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/signaling"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type Service struct {
	config Config
	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	sessions    map[string]*session // admissionID -> *session
	byMediaID   map[string]*session // mediaSessionID -> *session
	elections   map[IncomingElectionKey]*IncomingElectionWinner
	incoming    map[string]*trackedIncomingCall  // incomingEventID -> tracked
	quarantined map[string]*quarantinedLineState // lineID -> quarantine state
	claimEpoch  uint64

	sweeper  *callsafety.CoreStaleLeaseSweeper
	wait     sync.WaitGroup
	onChange atomic.Pointer[func()]
}

type trackedIncomingCall struct {
	IncomingEventID   string
	CallID            string
	LineID            string
	CardID            string
	ProviderKind      string
	AgentID           string
	ProcessGeneration string
	ConnectionEpoch   uint64
	RuntimeID         string
	RuntimeGeneration string
	PublicationRev    uint64
	Caller            string
	Callee            string
	State             string // "ringing_in", "active", "answered_elsewhere", "ended", "ended_reconciled", "missed", "rejected", "ending_unknown"
	DiagnosticCode    string
	FirstObservedAt   time.Time
	ObservedAt        time.Time
}

type quarantinedLineState struct {
	LineID            string
	CallID            string
	AgentID           string
	ProcessGeneration string
	EnteredAt         time.Time
	DiagnosticCode    string
}

type session struct {
	mu sync.Mutex

	admissionID        string
	mediaSessionID     string
	ownerLeaseID       string
	account            string
	principal          string // Ephemeral session subject
	durablePrincipalID string // Durable PrincipalID (owner / usr-...)
	durableRole        string
	grantID            string
	clientInstance     string
	lineID             string
	cardID             string
	providerKind       string
	direction          string // "out" or "in"
	callID             string
	callee             string
	incomingEventID    string
	electionKey        *IncomingElectionKey
	fence              agentlink.TelephonyExecutionFence
	agentConnEpoch     uint64
	answeredAt         *time.Time

	initialTicket          string
	canaryChallenge        string
	mediaPrivacyPolicy     telephony.MediaPrivacyPolicy
	peerEncryptionRequired bool
	transportTier          telephony.TransportTier
	allowedTransports      []telephony.TransportTier
	prepareOperationID     string
	webrtcPreflightReady   bool

	peer     *agentmedia.Peer
	downlink *downlinkQueue

	createdAt          time.Time
	browserAttachUntil time.Time
	expiresAt          time.Time
	browserAttachedAt  time.Time

	phase                string // "preparing", "ready", "starting", "active", "uncertain", "ending", "ending_unknown", "ended", "failed", "expired"
	callPhase            string
	terminal             bool
	lastFailure          string
	commitOperationID    string
	wonElection          bool
	leaseExpiresAt       *time.Time
	renewalSeq           uint64
	lastCallerProgressAt time.Time
	nextRenewAt          time.Time
	renewing             bool
	hangupStarted        bool

	connection      *browserConnection
	connectionEpoch uint64
	mediaEpoch      uint64
	challenge       string
	resumeTicket    string

	inputFrames  uint64
	inputSignal  uint64
	outputFrames uint64
	outputSignal uint64
	capture      uint64
	playback     uint64
	played       uint64
	canaryReady  bool
}

// New constructs and starts a hostedmedia.Service.
func New(config Config) (*Service, error) {
	if config.Context == nil || config.Auth == nil || config.Catalog == nil || config.Agents == nil || config.Broker == nil {
		return nil, errors.New("invalid hosted media configuration")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Capacity == 0 {
		config.Capacity = defaultCapacity
	}
	if config.Capacity < 1 || config.Capacity > 4096 {
		return nil, errors.New("hosted media capacity must be between 1 and 4096")
	}
	if config.PrepareBrowserAttachTTL <= 0 {
		config.PrepareBrowserAttachTTL = DefaultPrepareBrowserAttachTTL
	}
	if config.PrepareTotalTTL <= 0 {
		config.PrepareTotalTTL = DefaultPrepareTotalTTL
	}
	if config.LeaseTTL <= 0 {
		config.LeaseTTL = DefaultLeaseTTL
	}
	if config.RenewEvery <= 0 {
		config.RenewEvery = DefaultRenewEvery
	}
	if config.ProgressTimeout <= 0 {
		config.ProgressTimeout = DefaultProgressTimeout
	}
	if config.WatchdogEvery <= 0 {
		config.WatchdogEvery = DefaultWatchdogEvery
	}
	if config.DownlinkQueueDepth <= 0 {
		config.DownlinkQueueDepth = DefaultDownlinkQueueDepth
	}

	ctx, cancel := context.WithCancel(config.Context)
	service := &Service{
		config:      config,
		ctx:         ctx,
		cancel:      cancel,
		sessions:    make(map[string]*session),
		byMediaID:   make(map[string]*session),
		elections:   make(map[IncomingElectionKey]*IncomingElectionWinner),
		incoming:    make(map[string]*trackedIncomingCall),
		quarantined: make(map[string]*quarantinedLineState),
		sweeper:     callsafety.NewCoreStaleLeaseSweeper(),
	}
	service.wait.Add(1)
	go service.watchdog()
	return service, nil
}

// SetOnChange wires state-change notifications into Core's browser/mobile WS hub.
func (service *Service) SetOnChange(fn func()) {
	if service == nil {
		return
	}
	if fn == nil {
		service.onChange.Store(nil)
		return
	}
	service.onChange.Store(&fn)
}

func (service *Service) notifyChanged() {
	if service == nil {
		return
	}
	if fn := service.onChange.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

func (service *Service) nowUTC() time.Time {
	return service.config.Now().UTC()
}

// Close stops the watchdog and cleans up all open hosted media sessions.
func (service *Service) Close() error {
	service.cancel()
	service.wait.Wait()

	service.mu.Lock()
	all := make([]*session, 0, len(service.sessions))
	for _, s := range service.sessions {
		all = append(all, s)
	}
	service.sessions = make(map[string]*session)
	service.byMediaID = make(map[string]*session)
	service.mu.Unlock()

	for _, s := range all {
		service.stopSessionMedia(s, "service_shutdown")
	}
	return nil
}

// Prepare reserves an 8 kHz mono S16LE 20 ms agentmedia.Broker slot, instructs
// the exact hosting Agent via prepare_media (headless pre-admission canary
// endpoint), acquires the Agent media peer, and returns private per-claimant
// admission credentials (unique random initial_ticket, never incoming_event_id).
func (service *Service) Prepare(ctx context.Context, req PrepareRequest) (PrepareResult, error) {
	if service.config.Admit != nil {
		done, err := service.config.Admit()
		if err != nil {
			return PrepareResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: "system_update_in_progress", Detail: err.Error()}
		}
		defer done()
	}

	req.Principal = strings.TrimSpace(req.Principal)
	req.LineID = strings.TrimSpace(req.LineID)
	req.ExpectedCardID = strings.TrimSpace(req.ExpectedCardID)
	req.Direction = strings.TrimSpace(req.Direction)
	req.IncomingEventID = strings.TrimSpace(req.IncomingEventID)
	req.Callee = strings.TrimSpace(req.Callee)
	req.CallID = strings.TrimSpace(req.CallID)

	if req.Principal == "" || req.LineID == "" || (req.Direction != "out" && req.Direction != "in") {
		return PrepareResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "invalid_call_admission"}
	}
	if req.Direction == "in" && req.IncomingEventID == "" {
		return PrepareResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "incoming_event_id_required"}
	}

	line, err := service.config.Catalog.Get(req.LineID)
	if err != nil || !line.IsAgentHosted() {
		return PrepareResult{}, &ServiceError{Status: http.StatusNotFound, Code: "hosted_line_not_found"}
	}

	// Phase 4 durable PrincipalContext + LineGrant + MediaPrivacyPolicy + early numberpolicy gate.
	pc := resolveDurablePrincipal(req.PrincipalContext, req.Principal, req.Account)
	var activeGrant accesscontrol.LineGrant
	if service.config.PolicyGate != nil {
		capNeeded := accesscontrol.CapDialOutbound
		if req.Direction == "in" {
			capNeeded = accesscontrol.CapAnswerIncoming
		}
		var grantErr error
		activeGrant, grantErr = service.config.PolicyGate.AuthorizeLineCapability(pc, req.LineID, capNeeded)
		if grantErr != nil {
			return PrepareResult{}, grantErr
		}
		enforcedPrivacy, polErr := accesscontrol.EffectiveMediaPrivacyPolicy(activeGrant, req.MediaPrivacyPolicy)
		if polErr != nil {
			return PrepareResult{}, polErr
		}
		req.MediaPrivacyPolicy = enforcedPrivacy
		if req.Direction == "out" && req.Callee != "" && !pc.IsOwner() {
			if _, destErr := numberpolicy.Evaluate(activeGrant.DestinationPolicy, req.Callee); destErr != nil {
				return PrepareResult{}, destErr
			}
		}
	}
	cardID := strings.TrimSpace(line.CardID)
	if req.ExpectedCardID != "" && cardID != req.ExpectedCardID {
		return PrepareResult{}, &ServiceError{Status: http.StatusConflict, Code: "paid_action_card_mismatch"}
	}
	if err := telephony.ValidateDecimalICCID(cardID); err != nil {
		return PrepareResult{}, &ServiceError{Status: http.StatusConflict, Code: "invalid_hosted_card"}
	}

	// Reject new admissions while the line is quarantined in ending_unknown.
	service.mu.Lock()
	_, quarantined := service.quarantined[req.LineID]
	service.mu.Unlock()
	if quarantined {
		return PrepareResult{}, ErrLineQuarantined
	}

	presence, resolveErr := service.config.Agents.ResolveHostedLine(req.LineID, cardID)
	if errors.Is(resolveErr, agentlink.ErrCardAmbiguous) {
		return PrepareResult{}, &ServiceError{Status: http.StatusConflict, Code: "card_identity_ambiguous"}
	}
	if resolveErr != nil || !presence.VoiceReady || presence.PresenceState != string(hosted.PresenceReady) {
		return PrepareResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: "host_voice_offline"}
	}
	if req.ExpectedExecutionRevision > 0 && presence.Fence.PublicationRevision != req.ExpectedExecutionRevision {
		return PrepareResult{}, &ServiceError{Status: http.StatusConflict, Code: "generation_mismatch"}
	}

	now := service.nowUTC()
	// Register live connection epoch in CoreStaleLeaseSweeper and clean up any
	// stale leases from superseded generations.
	evicted, _ := service.sweeper.RegisterAgentConnection(presence.AgentID, presence.ProcessGeneration, presence.ConnectionEpoch, now)
	service.cleanupSweptLeases(evicted)

	// Fail-fast if the line already has a live active call lock in Core.
	if activeLease, busy := service.sweeper.ActiveLeaseForLine(req.LineID); busy && now.Before(activeLease.LeaseExpiresAt) {
		return PrepareResult{}, &ServiceError{Status: http.StatusConflict, Code: "hosted_line_busy"}
	}

	account := normalizeAccount(req.Account, cardID)
	var electionKey *IncomingElectionKey
	callID := req.CallID
	if req.Direction == "in" {
		key := IncomingElectionKey{
			Account:           account,
			LineID:            req.LineID,
			AgentID:           presence.AgentID,
			ProcessGeneration: presence.ProcessGeneration,
			RuntimeID:         presence.Fence.RuntimeID,
			RuntimeGeneration: presence.Fence.RuntimeGeneration,
			IncomingEventID:   req.IncomingEventID,
		}
		electionKey = &key
		service.mu.Lock()
		if existing, hasWinner := service.lookupElectionLocked(key); hasWinner {
			service.mu.Unlock()
			if existing.State == "answered_elsewhere" {
				return PrepareResult{}, ErrAnsweredElsewhere
			}
			return PrepareResult{}, ErrIncomingAlreadyClaimed
		}
		if tracked, ok := service.incoming[req.IncomingEventID]; ok {
			if tracked.State == "answered_elsewhere" {
				service.mu.Unlock()
				return PrepareResult{}, ErrAnsweredElsewhere
			}
			if tracked.State != "ringing_in" {
				service.mu.Unlock()
				return PrepareResult{}, &ServiceError{Status: http.StatusConflict, Code: "incoming_call_not_ringing"}
			}
			if callID == "" {
				callID = tracked.CallID
			}
		}
		service.mu.Unlock()
		if callID == "" {
			callID = req.IncomingEventID
		}
	} else if callID == "" {
		id, genErr := randomSecretID()
		if genErr != nil {
			return PrepareResult{}, genErr
		}
		callID = "hcall-" + id[:16]
	}

	admissionID, err := randomSecretID()
	if err != nil {
		return PrepareResult{}, err
	}
	mediaSessionID, err := randomSecretID()
	if err != nil {
		return PrepareResult{}, err
	}
	ownerLeaseID, err := randomSecretID()
	if err != nil {
		return PrepareResult{}, err
	}
	initialTicket, err := randomSecretID()
	if err != nil {
		return PrepareResult{}, err
	}
	canaryChallenge, err := randomSecretID()
	if err != nil {
		return PrepareResult{}, err
	}
	mediaToken, err := agentmedia.NewSessionToken()
	if err != nil {
		return PrepareResult{}, err
	}

	current := &session{
		admissionID:            admissionID,
		mediaSessionID:         mediaSessionID,
		ownerLeaseID:           ownerLeaseID,
		account:                account,
		principal:              req.Principal,
		durablePrincipalID:     pc.PrincipalID,
		durableRole:            pc.Role,
		grantID:                activeGrant.ID,
		clientInstance:         strings.TrimSpace(req.ClientInstance),
		lineID:                 req.LineID,
		cardID:                 cardID,
		providerKind:           presence.ProviderKind,
		direction:              req.Direction,
		callID:                 callID,
		callee:                 req.Callee,
		incomingEventID:        req.IncomingEventID,
		electionKey:            electionKey,
		fence:                  presence.Fence,
		agentConnEpoch:         presence.ConnectionEpoch,
		initialTicket:          initialTicket,
		canaryChallenge:        canaryChallenge,
		mediaPrivacyPolicy:     req.MediaPrivacyPolicy,
		peerEncryptionRequired: req.PeerEncryptionRequired,
		transportTier:          telephony.TransportCoreWSS,
		prepareOperationID:     strings.TrimSpace(req.OperationID),
		downlink:               newDownlinkQueue(service.config.DownlinkQueueDepth),
		createdAt:              now,
		browserAttachUntil:     now.Add(service.config.PrepareBrowserAttachTTL),
		expiresAt:              now.Add(service.config.PrepareTotalTTL),
		phase:                  "preparing",
		callPhase:              "preparing",
		mediaEpoch:             1,
	}
	if current.mediaPrivacyPolicy == "" {
		if pc.Role == adminauth.RoleMember {
			current.mediaPrivacyPolicy = telephony.MediaPrivacyRelayOnly
		} else {
			current.mediaPrivacyPolicy = telephony.MediaPrivacyDirectAllowed
		}
	}
	if err := current.mediaPrivacyPolicy.Validate(); err != nil {
		return PrepareResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "invalid_media_privacy_policy"}
	}
	if current.prepareOperationID == "" {
		current.prepareOperationID = "op-" + admissionID[:16]
	}

	agentSupportsWebRTC := false
	if checker, ok := service.config.Agents.(interface {
		SupportsWebRTCMedia(agentID, processGeneration string) bool
	}); ok {
		agentSupportsWebRTC = checker.SupportsWebRTCMedia(presence.AgentID, presence.ProcessGeneration)
	} else if service.config.Signaling != nil {
		agentSupportsWebRTC = true
	}
	if req.PeerEncryptionRequired && (service.config.Signaling == nil || !agentSupportsWebRTC) {
		return PrepareResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: "peer_encryption_unavailable"}
	}

	var sigGrant *signaling.Grant
	if service.config.Signaling != nil && agentSupportsWebRTC {
		var callerICE, hostICE []turnrelay.ICEServerDescriptor
		var callerOpaque, hostOpaque string
		if service.config.TURN != nil {
			if cg, cd, err := service.config.TURN.MintEndpointCredential(callID, account, mediaSessionID, "caller", turnrelay.DefaultCredentialTTL); err == nil {
				callerOpaque = cg.OpaqueEndpointID
				callerICE = append(callerICE, cd)
			}
			if hg, hd, err := service.config.TURN.MintEndpointCredential(callID, account, mediaSessionID, "host", turnrelay.DefaultCredentialTTL); err == nil {
				hostOpaque = hg.OpaqueEndpointID
				hostICE = append(hostICE, hd)
			}
		}
		g, gErr := service.config.Signaling.IssueGrant(signaling.GrantRequest{
			SessionSubject:         req.Principal,
			PrincipalID:            pc.PrincipalID,
			AccountID:              pc.AccountID,
			CallID:                 callID,
			OperationID:            current.prepareOperationID,
			LineID:                 req.LineID,
			CardID:                 cardID,
			EndpointRole:           "caller",
			Fence:                  presence.Fence,
			MediaSessionID:         mediaSessionID,
			MediaEpoch:             1,
			AllowedTransports:      req.PreferredTransports,
			MediaPrivacyPolicy:     current.mediaPrivacyPolicy,
			PeerEncryptionRequired: req.PeerEncryptionRequired,
			PreflightChallenge:     canaryChallenge,
			CallerICEServers:       callerICE,
			HostICEServers:         hostICE,
			CallerTURNOpaqueID:     callerOpaque,
			HostTURNOpaqueID:       hostOpaque,
		})
		if gErr != nil {
			return PrepareResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: "signaling_grant_failed", Detail: gErr.Error()}
		}
		sigGrant = &g
		current.allowedTransports = append([]telephony.TransportTier(nil), g.AllowedTransports...)
		if len(g.AllowedTransports) > 0 {
			current.transportTier = g.AllowedTransports[0]
		}
	} else {
		current.allowedTransports = []telephony.TransportTier{telephony.TransportCoreWSS}
		current.transportTier = telephony.TransportCoreWSS
	}

	service.mu.Lock()
	if len(service.sessions) >= service.config.Capacity {
		service.mu.Unlock()
		return PrepareResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: "hosted_media_capacity_exhausted"}
	}
	service.sessions[admissionID] = current
	service.byMediaID[mediaSessionID] = current
	service.mu.Unlock()

	failed := true
	defer func() {
		if failed {
			service.removeSession(current)
			service.config.Broker.Revoke(mediaSessionID)
			service.revokeCallWebRTC(callID)
			current.downlink.Close()
		}
	}()

	reserveTTL := service.config.PrepareTotalTTL + 10*time.Second
	if reserveTTL > 2*time.Minute {
		reserveTTL = 2 * time.Minute
	}
	if err := service.config.Broker.Reserve(agentmedia.Reservation{
		AgentID:           presence.AgentID,
		ProcessGeneration: presence.ProcessGeneration,
		SessionID:         mediaSessionID,
		MediaToken:        mediaToken,
		ExpiresAt:         now.Add(reserveTTL),
	}); err != nil {
		return PrepareResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: "agent_media_reserve_failed", Detail: err.Error()}
	}

	relayFmt := telephony.PCM8kMono20ms()
	prepOpID := "prep-" + mediaSessionID[:16]
	prepCtx, cancelPrep := context.WithTimeout(ctx, 20*time.Second)
	prepResp, prepErr := service.config.Agents.ExecuteHostedTelephony(prepCtx, presence.AgentID, presence.ProcessGeneration, agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     prepOpID,
		Action:          agentlink.TelephonyPrepareMedia,
		LineID:          req.LineID,
		CardID:          cardID,
		Fence:           presence.Fence,
		PrincipalID:     req.Principal,
		CallID:          callID,
		IncomingEventID: req.IncomingEventID,
		MediaSessionID:  mediaSessionID,
		MediaToken:      mediaToken,
		CanaryChallenge: canaryChallenge,
		AudioFormat:     &relayFmt,
	})
	cancelPrep()
	if prepErr != nil || !prepResp.Accepted {
		return PrepareResult{}, mapAgentTelephonyError(prepErr, prepResp.Failure, "hosted_media_prepare_failed")
	}

	acquireCtx, cancelAcquire := context.WithTimeout(ctx, 5*time.Second)
	peer, acquireErr := service.config.Broker.Acquire(acquireCtx, mediaSessionID)
	cancelAcquire()
	if acquireErr != nil {
		service.sendStopMediaBestEffort(current, "agent_media_attach_timeout")
		return PrepareResult{}, &ServiceError{Status: http.StatusBadGateway, Code: "hosted_media_attach_timeout", Detail: acquireErr.Error()}
	}

	current.mu.Lock()
	current.peer = peer
	current.phase = "ready"
	current.callPhase = "preparing"
	current.mu.Unlock()
	failed = false
	service.notifyChanged()

	res := PrepareResult{
		AdmissionID:            admissionID,
		LineID:                 req.LineID,
		CardID:                 cardID,
		ExecutionKind:          string(telephony.ExecutionAgentHosted),
		ProviderKind:           presence.ProviderKind,
		Direction:              req.Direction,
		CallID:                 callID,
		OperationID:            current.prepareOperationID,
		IncomingEventID:        req.IncomingEventID,
		MediaSessionID:         mediaSessionID,
		MediaEpoch:             1,
		OwnerLeaseID:           ownerLeaseID,
		WSPath:                 "/api/hosted-browser-media/" + mediaSessionID + "/ws",
		InitialTicket:          initialTicket,
		CanaryChallenge:        canaryChallenge,
		AudioFormat:            relayFmt,
		TransportTier:          current.transportTier,
		AllowedTransports:      append([]telephony.TransportTier(nil), current.allowedTransports...),
		MediaPrivacyPolicy:     current.mediaPrivacyPolicy,
		PeerEncryptionRequired: current.peerEncryptionRequired,
		State:                  "ready",
		BrowserAttachUntil:     current.browserAttachUntil,
		ExpiresAt:              current.expiresAt,
	}
	if sigGrant != nil {
		exp := sigGrant.ExpiresAt
		res.SignalingWSPath = sigGrant.WSPath
		res.SignalingGrant = sigGrant.Token
		res.SignalingExpiresAt = &exp
		res.ICEServers = append([]turnrelay.ICEServerDescriptor(nil), sigGrant.ICEServers...)
	}
	return res, nil
}

// Get returns the non-secret snapshot of one admission owned by principal.
func (service *Service) Get(principal, admissionID string) (AdmissionSnapshot, error) {
	current := service.lookupByAdmission(admissionID)
	if current == nil || current.principal != strings.TrimSpace(principal) {
		return AdmissionSnapshot{}, ErrAdmissionNotFound
	}
	return current.snapshot(), nil
}

func (current *session) snapshot() AdmissionSnapshot {
	current.mu.Lock()
	defer current.mu.Unlock()
	var leaseExp *time.Time
	if current.leaseExpiresAt != nil {
		t := *current.leaseExpiresAt
		leaseExp = &t
	}
	return AdmissionSnapshot{
		AdmissionID:        current.admissionID,
		LineID:             current.lineID,
		CardID:             current.cardID,
		ExecutionKind:      string(telephony.ExecutionAgentHosted),
		ProviderKind:       current.providerKind,
		Direction:          current.direction,
		CallID:             current.callID,
		IncomingEventID:    current.incomingEventID,
		MediaSessionID:     current.mediaSessionID,
		OwnerLeaseID:       current.ownerLeaseID,
		WSPath:             "/api/hosted-browser-media/" + current.mediaSessionID + "/ws",
		AudioFormat:        telephony.PCM8kMono20ms(),
		State:              current.phase,
		CallPhase:          current.callPhase,
		CanaryReady:        current.canaryReady,
		BrowserAttached:    current.connection != nil,
		MediaEpoch:         current.mediaEpoch,
		ConnectionEpoch:    current.connectionEpoch,
		DownlinkDropped:    current.downlink.Dropped(),
		CreatedAt:          current.createdAt,
		BrowserAttachUntil: current.browserAttachUntil,
		ExpiresAt:          current.expiresAt,
		LeaseExpiresAt:     leaseExp,
		LastFailure:        current.lastFailure,
	}
}

// Commit validates end-to-end canary readiness, flushes canary buffers, runs
// atomic incoming election (for answer), dispatches fenced dial/answer to the
// hosting Agent, and arms the 5 s renew_lease / 15 s watchdog.
func (service *Service) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	if service.config.Admit != nil {
		done, err := service.config.Admit()
		if err != nil {
			return CommitResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: "system_update_in_progress", Detail: err.Error()}
		}
		defer done()
	}

	req.Principal = strings.TrimSpace(req.Principal)
	req.AdmissionID = strings.TrimSpace(req.AdmissionID)
	req.Action = strings.TrimSpace(req.Action)
	req.OperationID = strings.TrimSpace(req.OperationID)
	req.OwnerLeaseID = strings.TrimSpace(req.OwnerLeaseID)
	req.Callee = strings.TrimSpace(req.Callee)
	req.IncomingEventID = strings.TrimSpace(req.IncomingEventID)

	if req.OperationID == "" || (req.Action != "dial" && req.Action != "answer") {
		return CommitResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "invalid_commit_request"}
	}

	current := service.lookupByAdmission(req.AdmissionID)
	if current == nil || current.principal != req.Principal {
		return CommitResult{}, ErrAdmissionNotFound
	}
	if req.OwnerLeaseID != "" && req.OwnerLeaseID != current.ownerLeaseID {
		return CommitResult{}, ErrOwnerLeaseMismatch
	}
	if (req.Action == "dial" && current.direction != "out") || (req.Action == "answer" && current.direction != "in") {
		return CommitResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "admission_direction_mismatch"}
	}

	now := service.nowUTC()
	current.mu.Lock()
	if current.phase == "active" && current.commitOperationID == req.OperationID {
		var exp *time.Time
		if current.leaseExpiresAt != nil {
			t := *current.leaseExpiresAt
			exp = &t
		}
		res := CommitResult{
			AdmissionID:    current.admissionID,
			LineID:         current.lineID,
			CallID:         current.callID,
			MediaSessionID: current.mediaSessionID,
			OwnerLeaseID:   current.ownerLeaseID,
			State:          "active",
			CallPhase:      current.callPhase,
			Code:           "admitted",
			LeaseExpiresAt: exp,
		}
		current.mu.Unlock()
		return res, nil
	}
	if current.phase != "ready" || (!current.canaryReady && !current.webrtcPreflightReady) || (!current.webrtcPreflightReady && current.connection == nil) {
		current.mu.Unlock()
		return CommitResult{}, ErrMediaNotReady
	}
	if !now.Before(current.expiresAt) {
		current.mu.Unlock()
		return CommitResult{}, &ServiceError{Status: http.StatusGone, Code: "hosted_media_expired"}
	}
	if req.Action == "dial" {
		if req.Callee != "" {
			current.callee = req.Callee
		}
		if current.callee == "" {
			current.mu.Unlock()
			return CommitResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "callee_required"}
		}
	}
	if req.Action == "answer" && req.IncomingEventID != "" && req.IncomingEventID != current.incomingEventID {
		current.mu.Unlock()
		return CommitResult{}, &ServiceError{Status: http.StatusConflict, Code: "incoming_event_mismatch"}
	}
	dialCallee := current.callee
	durablePID := current.durablePrincipalID
	durableRole := current.durableRole
	durableAccount := current.account
	current.mu.Unlock()

	// Phase 4: Re-verify live LineGrant + numberpolicy + append-only usageledger
	// reservation BEFORE touching incoming election or carrier dispatch!
	pc := resolveDurablePrincipal(req.PrincipalContext, req.Principal, durableAccount)
	if req.PrincipalContext == nil && durablePID != "" {
		pc.PrincipalID = durablePID
		pc.Role = durableRole
	}
	if service.config.PolicyGate != nil {
		if req.Action == "dial" {
			adm, admErr := service.config.PolicyGate.AdmitPaidDispatch(
				pc, usageledger.KindCall, current.lineID, current.cardID,
				req.OperationID, dialCallee, current.providerKind,
				current.fence.AgentID, current.fence.ProcessGeneration, current.callID, 1,
			)
			if admErr != nil {
				return CommitResult{}, admErr
			}
			current.mu.Lock()
			current.grantID = adm.Grant.ID
			current.mu.Unlock()
		} else {
			grant, grantErr := service.config.PolicyGate.AuthorizeLineCapability(pc, current.lineID, accesscontrol.CapAnswerIncoming)
			if grantErr != nil {
				return CommitResult{}, grantErr
			}
			current.mu.Lock()
			current.grantID = grant.ID
			current.mu.Unlock()
		}
	}

	current.mu.Lock()
	if current.phase != "ready" || current.terminal {
		current.mu.Unlock()
		return CommitResult{}, ErrMediaNotReady
	}

	// Atomically run incoming election BEFORE touching the carrier!
	if req.Action == "answer" && current.electionKey != nil {
		key := *current.electionKey
		candidate := IncomingElectionWinner{
			Principal:      current.principal,
			ClientInstance: current.clientInstance,
			OperationID:    req.OperationID,
			CallID:         current.callID,
			OwnerLeaseID:   current.ownerLeaseID,
			MediaSessionID: current.mediaSessionID,
			AdmissionID:    current.admissionID,
			State:          "claiming",
			ClaimedAt:      now,
		}
		current.mu.Unlock()

		service.mu.Lock()
		_, won, electErr := service.tryElectIncomingLocked(key, candidate)
		service.mu.Unlock()
		if !won {
			// Loser: clean up ONLY our own local media session, NEVER send hangup/reject!
			service.releaseLocalMediaOnly(current, "incoming_claim_lost")
			return CommitResult{}, electErr
		}

		current.mu.Lock()
		if current.phase != "ready" || current.terminal {
			current.mu.Unlock()
			service.mu.Lock()
			service.releaseElectionIfOwnerLocked(key, current.ownerLeaseID, req.OperationID)
			service.mu.Unlock()
			return CommitResult{}, ErrMediaNotReady
		}
		current.wonElection = true
	}

	// Flush all pre-admission canary buffers and advance mediaEpoch BEFORE
	// live carrier PCM admission so zero canary audio leaks onto the carrier.
	if current.peer != nil {
		current.peer.Drain()
	}
	current.downlink.Flush()
	current.mediaEpoch++
	mediaEpoch := current.mediaEpoch
	current.phase = "starting"
	current.commitOperationID = req.OperationID
	current.lastCallerProgressAt = now
	callee := current.callee
	conn := current.connection
	current.mu.Unlock()

	if conn != nil {
		_ = conn.writeJSON(ctx, map[string]any{
			"type":        "browser.media.started",
			"version":     1,
			"purpose":     "call",
			"media_epoch": mediaEpoch,
		})
	}

	leaseTTLSec := int(service.config.LeaseTTL / time.Second)
	if leaseTTLSec < 5 {
		leaseTTLSec = 5
	}

	// Record durable hosted call history start (using transport="vowifi" + agent_hosted provenance).
	if service.config.Calls != nil && req.Action == "dial" {
		if actorRec, ok := service.config.Calls.(interface {
			StartHostedWithActor(lineID, callID, direction, peer, providerKind, actorPrincipalID, grantID string, at time.Time) error
		}); ok {
			_ = actorRec.StartHostedWithActor(current.lineID, current.callID, "out", callee, current.providerKind, current.durablePrincipalID, current.grantID, now)
		} else {
			_ = service.config.Calls.StartHosted(current.lineID, current.callID, "out", callee, current.providerKind, now)
		}
	}

	wireReq := agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     req.OperationID,
		LineID:          current.lineID,
		CardID:          current.cardID,
		Fence:           current.fence,
		PrincipalID:     current.durablePrincipalID,
		GrantID:         current.grantID,
		CallID:          current.callID,
		MediaSessionID:  current.mediaSessionID,
		LeaseTTLSeconds: leaseTTLSec,
	}
	if req.Action == "dial" {
		wireReq.Action = agentlink.TelephonyDial
		wireReq.Callee = callee
	} else {
		wireReq.Action = agentlink.TelephonyAnswer
		wireReq.IncomingEventID = current.incomingEventID
	}

	dispatchCtx, cancelDispatch := context.WithTimeout(ctx, 40*time.Second)
	wireResp, execErr := service.config.Agents.ExecuteHostedTelephony(dispatchCtx, current.fence.AgentID, current.fence.ProcessGeneration, wireReq)
	cancelDispatch()

	doneAt := service.nowUTC()
	leaseExp := doneAt.Add(service.config.LeaseTTL)
	if wireResp.LeaseExpiresAt != nil && !wireResp.LeaseExpiresAt.IsZero() {
		leaseExp = wireResp.LeaseExpiresAt.UTC()
	}

	// Handle local-host-user-wins race on Answer.
	if req.Action == "answer" && ((wireResp.AnswerResult != nil && wireResp.AnswerResult.Code == telephony.AnswerOutcomeAnsweredElsewhere) ||
		(wireResp.Failure != nil && wireResp.Failure.Code == "answered_elsewhere") ||
		wireResp.CallPhase == "answered_elsewhere") {
		if current.electionKey != nil {
			service.mu.Lock()
			service.markElectionAnsweredElsewhereLocked(*current.electionKey, current.callID, doneAt)
			if tracked, ok := service.incoming[current.incomingEventID]; ok {
				tracked.State = "answered_elsewhere"
				tracked.ObservedAt = doneAt
			}
			service.mu.Unlock()
		}
		service.releaseLocalMediaOnly(current, "answered_elsewhere")
		service.notifyChanged()
		return CommitResult{
			AdmissionID:    current.admissionID,
			LineID:         current.lineID,
			CallID:         current.callID,
			MediaSessionID: current.mediaSessionID,
			OwnerLeaseID:   current.ownerLeaseID,
			State:          "ended",
			CallPhase:      "answered_elsewhere",
			Code:           string(telephony.AnswerOutcomeAnsweredElsewhere),
			AnswerResult:   wireResp.AnswerResult,
		}, ErrAnsweredElsewhere
	}

	// Transport / timeout uncertainty after dispatch: keep safety lease armed
	// and never auto-retry a paid dial/answer.
	if errors.Is(execErr, agentlink.ErrTelephonyUncertain) ||
		(req.Action == "dial" && wireResp.DialResult != nil && wireResp.DialResult.Code == telephony.DialOutcomeDispatchedUncertain) ||
		(req.Action == "answer" && wireResp.AnswerResult != nil && wireResp.AnswerResult.Code == telephony.AnswerOutcomeEndingUnknown) {
		current.mu.Lock()
		current.phase = "uncertain"
		current.callPhase = "uncertain"
		current.renewalSeq = 1
		current.leaseExpiresAt = &leaseExp
		current.lastCallerProgressAt = doneAt
		current.nextRenewAt = doneAt.Add(service.config.RenewEvery)
		current.mu.Unlock()

		_ = service.sweeper.Acquire(callsafety.CoreActiveLease{
			AgentID:           current.fence.AgentID,
			ProcessGeneration: current.fence.ProcessGeneration,
			ConnectionEpoch:   current.agentConnEpoch,
			RuntimeID:         current.fence.RuntimeID,
			RuntimeGeneration: current.fence.RuntimeGeneration,
			LineID:            current.lineID,
			CallID:            current.callID,
			OperationID:       req.OperationID,
			RenewalSeq:        1,
			LeaseExpiresAt:    leaseExp,
			AcquiredAt:        doneAt,
		}, doneAt)

		if (wireResp.DialResult != nil && wireResp.DialResult.EndingUnknown) ||
			(wireResp.AnswerResult != nil && (wireResp.AnswerResult.EndingUnknown || wireResp.AnswerResult.Code == telephony.AnswerOutcomeEndingUnknown)) {
			service.markLineQuarantined(current.lineID, current.callID, current.fence.AgentID, current.fence.ProcessGeneration, doneAt, "ending_unknown")
		}
		service.settleCallLedger(current, usageledger.StateUncertain, "dispatched_uncertain", nil, doneAt)
		service.notifyChanged()
		return CommitResult{
			AdmissionID:    current.admissionID,
			LineID:         current.lineID,
			CallID:         current.callID,
			MediaSessionID: current.mediaSessionID,
			OwnerLeaseID:   current.ownerLeaseID,
			State:          "uncertain",
			CallPhase:      "uncertain",
			Code:           string(telephony.DialOutcomeDispatchedUncertain),
			DialResult:     wireResp.DialResult,
			AnswerResult:   wireResp.AnswerResult,
			LeaseExpiresAt: &leaseExp,
		}, nil
	}

	// Definite pre-admission failure or host rejection.
	if execErr != nil || !wireResp.Accepted {
		if req.Action == "answer" && current.electionKey != nil {
			service.mu.Lock()
			service.releaseElectionIfOwnerLocked(*current.electionKey, current.ownerLeaseID, req.OperationID)
			service.mu.Unlock()
		}
		if req.Action == "dial" && service.config.Calls != nil {
			_ = service.config.Calls.FinishHosted(current.lineID, current.callID, "failed", doneAt)
		}
		service.settleCallLedger(current, usageledger.StateRejected, "commit_rejected", &doneAt, doneAt)
		service.releaseLocalMediaOnly(current, "commit_rejected")
		service.notifyChanged()
		return CommitResult{}, mapAgentTelephonyError(execErr, wireResp.Failure, "hosted_call_commit_failed")
	}

	// Success: call admitted on host!
	callPhase := wireResp.CallPhase
	if callPhase == "" {
		if req.Action == "dial" {
			callPhase = "dialing"
		} else {
			callPhase = "active"
		}
	}

	current.mu.Lock()
	current.phase = "active"
	current.callPhase = callPhase
	current.renewalSeq = 1
	current.leaseExpiresAt = &leaseExp
	current.lastCallerProgressAt = doneAt
	current.nextRenewAt = doneAt.Add(service.config.RenewEvery)
	if callPhase == "active" && current.answeredAt == nil {
		ts := doneAt
		current.answeredAt = &ts
	}
	activeTier := current.transportTier
	peerEncRequired := current.peerEncryptionRequired
	standbyMediaSessionID := current.mediaSessionID
	current.mu.Unlock()
	if activeTier != telephony.TransportCoreWSS && peerEncRequired && service.config.Broker != nil {
		service.config.Broker.Revoke(standbyMediaSessionID)
	}
	if callPhase == "active" {
		service.markCallLedgerActive(current, doneAt)
	}

	_ = service.sweeper.Acquire(callsafety.CoreActiveLease{
		AgentID:           current.fence.AgentID,
		ProcessGeneration: current.fence.ProcessGeneration,
		ConnectionEpoch:   current.agentConnEpoch,
		RuntimeID:         current.fence.RuntimeID,
		RuntimeGeneration: current.fence.RuntimeGeneration,
		LineID:            current.lineID,
		CallID:            current.callID,
		OperationID:       req.OperationID,
		RenewalSeq:        1,
		LeaseExpiresAt:    leaseExp,
		AcquiredAt:        doneAt,
	}, doneAt)

	if req.Action == "answer" && current.electionKey != nil {
		service.mu.Lock()
		service.updateElectionStateLocked(*current.electionKey, current.ownerLeaseID, req.OperationID, "active")
		if tracked, ok := service.incoming[current.incomingEventID]; ok {
			tracked.State = "active"
			tracked.ObservedAt = doneAt
		}
		service.mu.Unlock()
		if service.config.Calls != nil {
			_ = service.config.Calls.ActiveHosted(current.lineID, current.callID, current.providerKind, doneAt)
			if actorSetter, ok := service.config.Calls.(interface {
				SetActor(lineID, transport, callID, actorPrincipalID, grantID string, at time.Time) error
			}); ok {
				_ = actorSetter.SetActor(current.lineID, "vowifi", current.callID, current.durablePrincipalID, current.grantID, doneAt)
			}
		}
	}
	service.notifyChanged()

	code := "admitted"
	if req.Action == "answer" {
		code = string(telephony.AnswerOutcomeAccepted)
	}
	return CommitResult{
		AdmissionID:    current.admissionID,
		LineID:         current.lineID,
		CallID:         current.callID,
		MediaSessionID: current.mediaSessionID,
		OwnerLeaseID:   current.ownerLeaseID,
		State:          "active",
		CallPhase:      callPhase,
		Code:           code,
		DialResult:     wireResp.DialResult,
		AnswerResult:   wireResp.AnswerResult,
		LeaseExpiresAt: &leaseExp,
	}, nil
}

// ExecuteAction performs hangup, dtmf, or reject on an admitted hosted call,
// strictly enforcing owner_lease_id so losing claimants can NEVER hang up or
// inject tones into the winning call.
func (service *Service) ExecuteAction(ctx context.Context, req ActionRequest) (ActionResult, error) {
	req.Principal = strings.TrimSpace(req.Principal)
	req.AdmissionID = strings.TrimSpace(req.AdmissionID)
	req.Action = strings.TrimSpace(req.Action)
	req.OperationID = strings.TrimSpace(req.OperationID)
	req.OwnerLeaseID = strings.TrimSpace(req.OwnerLeaseID)

	if req.OperationID == "" || (req.Action != "hangup" && req.Action != "dtmf" && req.Action != "reject" && req.Action != "fallback_wss") {
		return ActionResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "invalid_call_action"}
	}

	current := service.lookupByAdmission(req.AdmissionID)
	if current == nil || current.principal != req.Principal {
		return ActionResult{}, ErrAdmissionNotFound
	}
	if req.OwnerLeaseID == "" || req.OwnerLeaseID != current.ownerLeaseID {
		return ActionResult{}, ErrOwnerLeaseMismatch
	}

	// For incoming calls, a non-winning claimant MUST NEVER be allowed to
	// issue hangup or reject against the carrier!
	if current.direction == "in" && current.electionKey != nil {
		service.mu.Lock()
		winner, hasWinner := service.lookupElectionLocked(*current.electionKey)
		service.mu.Unlock()
		if hasWinner && winner.OwnerLeaseID != current.ownerLeaseID {
			return ActionResult{}, ErrOwnerLeaseMismatch
		}
	}

	switch req.Action {
	case "dtmf":
		current.mu.Lock()
		active := current.phase == "active"
		current.mu.Unlock()
		if !active {
			return ActionResult{}, &ServiceError{Status: http.StatusConflict, Code: "hosted_call_not_active"}
		}
		opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		resp, err := service.config.Agents.ExecuteHostedTelephony(opCtx, current.fence.AgentID, current.fence.ProcessGeneration, agentlink.TelephonyRequest{
			SchemaVersion:  agentlink.SchemaVersion,
			OperationID:    req.OperationID,
			Action:         agentlink.TelephonyDTMF,
			LineID:         current.lineID,
			CardID:         current.cardID,
			Fence:          current.fence,
			PrincipalID:    current.principal,
			CallID:         current.callID,
			DTMFSignal:     req.DTMFSignal,
			DTMFDurationMS: req.DTMFDurationMS,
		})
		cancel()
		if err != nil || !resp.Accepted {
			return ActionResult{}, mapAgentTelephonyError(err, resp.Failure, "hosted_dtmf_failed")
		}
		return ActionResult{
			AdmissionID: current.admissionID,
			CallID:      current.callID,
			Action:      "dtmf",
			State:       "active",
			Code:        "dtmf_sent",
		}, nil

	case "reject":
		if current.direction != "in" {
			return ActionResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "reject_requires_incoming_call"}
		}
		if current.electionKey != nil {
			key := *current.electionKey
			now := service.nowUTC()
			service.mu.Lock()
			_, won, electErr := service.tryElectIncomingLocked(key, IncomingElectionWinner{
				Principal:      current.principal,
				ClientInstance: current.clientInstance,
				OperationID:    req.OperationID,
				CallID:         current.callID,
				OwnerLeaseID:   current.ownerLeaseID,
				MediaSessionID: current.mediaSessionID,
				AdmissionID:    current.admissionID,
				State:          "claiming",
				ClaimedAt:      now,
			})
			service.mu.Unlock()
			if !won {
				service.releaseLocalMediaOnly(current, "incoming_claim_lost")
				return ActionResult{}, electErr
			}
		}
		opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		resp, err := service.config.Agents.ExecuteHostedTelephony(opCtx, current.fence.AgentID, current.fence.ProcessGeneration, agentlink.TelephonyRequest{
			SchemaVersion:   agentlink.SchemaVersion,
			OperationID:     req.OperationID,
			Action:          agentlink.TelephonyReject,
			LineID:          current.lineID,
			CardID:          current.cardID,
			Fence:           current.fence,
			PrincipalID:     current.principal,
			CallID:          current.callID,
			IncomingEventID: current.incomingEventID,
			ReasonCode:      req.ReasonCode,
		})
		cancel()
		if err != nil || !resp.Accepted {
			if current.electionKey != nil {
				service.mu.Lock()
				service.releaseElectionIfOwnerLocked(*current.electionKey, current.ownerLeaseID, req.OperationID)
				service.mu.Unlock()
			}
			return ActionResult{}, mapAgentTelephonyError(err, resp.Failure, "hosted_reject_failed")
		}
		now := service.nowUTC()
		if current.electionKey != nil {
			service.mu.Lock()
			service.updateElectionStateLocked(*current.electionKey, current.ownerLeaseID, "", "rejected")
			if tracked, ok := service.incoming[current.incomingEventID]; ok {
				tracked.State = "rejected"
				tracked.ObservedAt = now
			}
			service.mu.Unlock()
		}
		if service.config.Calls != nil {
			_ = service.config.Calls.FinishHosted(current.lineID, current.callID, "rejected", now)
		}
		service.releaseLocalMediaOnly(current, "rejected")
		service.notifyChanged()
		return ActionResult{
			AdmissionID: current.admissionID,
			CallID:      current.callID,
			Action:      "reject",
			State:       "ended",
			CallPhase:   "rejected",
			Code:        "rejected",
		}, nil

	case "fallback_wss":
		return service.fallbackToCoreWSS(current, req.ReasonCode)

	case "hangup":
		current.mu.Lock()
		phase := current.phase
		current.mu.Unlock()
		if phase == "preparing" || phase == "ready" {
			// Not yet committed to carrier: release only local media.
			service.releaseLocalMediaOnly(current, "cancelled_before_commit")
			return ActionResult{
				AdmissionID: current.admissionID,
				CallID:      current.callID,
				Action:      "hangup",
				State:       "ended",
				CallPhase:   "stopped",
				Code:        "media_released",
			}, nil
		}
		callPhase, err := service.hangupSession(ctx, current, req.OperationID, req.ReasonCode)
		if err != nil {
			return ActionResult{}, err
		}
		return ActionResult{
			AdmissionID: current.admissionID,
			CallID:      current.callID,
			Action:      "hangup",
			State:       "ended",
			CallPhase:   callPhase,
			Code:        "hung_up",
		}, nil
	}
	return ActionResult{}, &ServiceError{Status: http.StatusBadRequest, Code: "invalid_call_action"}
}

// Release implements DELETE /v1/calls/admissions/{admissionID}. It releases ONLY
// the caller's own uncommitted/losing local media reservation and NEVER sends
// hangup/reject for an active call or another owner's call.
func (service *Service) Release(principal, admissionID string) error {
	current := service.lookupByAdmission(admissionID)
	if current == nil || current.principal != strings.TrimSpace(principal) {
		return ErrAdmissionNotFound
	}
	current.mu.Lock()
	active := current.phase == "active" || current.phase == "starting" || current.phase == "uncertain" || current.phase == "ending"
	current.mu.Unlock()
	if active {
		return &ServiceError{Status: http.StatusConflict, Code: "hosted_call_must_be_hung_up"}
	}
	service.releaseLocalMediaOnly(current, "client_released")
	service.notifyChanged()
	return nil
}

// OnAgentDisconnect evicts ONLY leases/sessions belonging to the exact
// disconnected (agentID, connectionEpoch), never clobbering a newer reconnect.
func (service *Service) OnAgentDisconnect(agentID, _ string, connectionEpoch uint64) {
	if service == nil || agentID == "" {
		return
	}
	now := service.nowUTC()
	evicted := service.sweeper.EvictAgentConnection(agentID, connectionEpoch, now)
	service.cleanupSweptLeases(evicted)

	// Also clean up any preparing/ready/active sessions pinned to this exact
	// disconnected (agentID, connectionEpoch).
	service.mu.Lock()
	var victims []*session
	for _, s := range service.sessions {
		if s.fence.AgentID == agentID && (connectionEpoch == 0 || s.agentConnEpoch == connectionEpoch) {
			victims = append(victims, s)
		}
	}
	for _, inc := range service.incoming {
		if inc.AgentID == agentID && (connectionEpoch == 0 || inc.ConnectionEpoch == connectionEpoch) &&
			(inc.State == "ringing_in" || inc.State == "active") {
			inc.State = "ended"
			inc.DiagnosticCode = "agent_disconnected"
			inc.ObservedAt = now
		}
	}
	service.mu.Unlock()

	for _, s := range victims {
		s.mu.Lock()
		wasCall := s.phase == "active" || s.phase == "starting" || s.phase == "uncertain"
		if wasCall {
			s.phase = "ending_unknown"
			s.callPhase = "ending_unknown"
		} else {
			s.phase = "ended"
			s.callPhase = "ended"
		}
		s.terminal = true
		s.lastFailure = "agent_disconnected"
		s.mu.Unlock()
		if wasCall {
			// M1: Quarantine the line anchored at disconnect timestamp (45s ceiling)
			// and record history status as ending_unknown so ActiveLine/UpdateBusy
			// stay fenced until host reconnect proves idle or ceiling elapses.
			service.markLineQuarantined(s.lineID, s.callID, s.fence.AgentID, s.fence.ProcessGeneration, now, "agent_disconnected")
			if service.config.Calls != nil {
				_ = service.config.Calls.FinishHosted(s.lineID, s.callID, "ending_unknown", now)
			}
			service.settleCallLedger(s, usageledger.StateUncertain, "agent_disconnected", nil, now)
		}
		service.removeSession(s)
		service.config.Broker.Revoke(s.mediaSessionID)
		service.revokeCallWebRTC(s.callID)
		s.downlink.Close()
		s.mu.Lock()
		conn := s.connection
		s.mu.Unlock()
		if conn != nil {
			conn.close(websocket.StatusGoingAway, "hosting agent disconnected")
		}
	}
	if len(victims) > 0 || len(evicted) > 0 {
		service.notifyChanged()
	}
}

// OnTelephonyEvent ingests host-originated incoming_call and call_state_changed
// events forwarded from Core's HostedCoordinator.
func (service *Service) OnTelephonyEvent(agent agentlink.AgentEventContext, event agentlink.TelephonyEvent) {
	if service == nil {
		return
	}
	now := service.nowUTC()
	evicted, _ := service.sweeper.RegisterAgentConnection(agent.AgentID, agent.ProcessGeneration, agent.ConnectionEpoch, now)
	service.cleanupSweptLeases(evicted)

	switch event.Kind {
	case agentlink.TelephonyEventIncomingCall:
		service.mu.Lock()
		prev := service.incoming[event.IncomingEventID]
		if prev == nil {
			service.incoming[event.IncomingEventID] = &trackedIncomingCall{
				IncomingEventID:   event.IncomingEventID,
				CallID:            event.CallID,
				LineID:            event.LineID,
				CardID:            event.CardID,
				ProviderKind:      event.ProviderKind,
				AgentID:           agent.AgentID,
				ProcessGeneration: agent.ProcessGeneration,
				ConnectionEpoch:   agent.ConnectionEpoch,
				RuntimeID:         event.Fence.RuntimeID,
				RuntimeGeneration: event.Fence.RuntimeGeneration,
				PublicationRev:    event.Fence.PublicationRevision,
				Caller:            event.Caller,
				Callee:            event.Callee,
				State:             "ringing_in",
				FirstObservedAt:   event.ObservedAt.UTC(),
				ObservedAt:        event.ObservedAt.UTC(),
			}
		} else {
			prev.ObservedAt = event.ObservedAt.UTC()
			if prev.Caller == "" && event.Caller != "" {
				prev.Caller = event.Caller
			}
			prev.PublicationRev = event.Fence.PublicationRevision
		}
		service.mu.Unlock()
		if service.config.Calls != nil {
			_ = service.config.Calls.StartHosted(event.LineID, event.CallID, "in", event.Caller, event.ProviderKind, event.ObservedAt)
		}
		service.notifyChanged()

	case agentlink.TelephonyEventCallStateChanged:
		service.handleCallStateChanged(agent, event, now)
	}
}

func (service *Service) handleCallStateChanged(agent agentlink.AgentEventContext, event agentlink.TelephonyEvent, now time.Time) {
	state := event.CallState
	service.mu.Lock()
	var matchedIncoming *trackedIncomingCall
	if event.IncomingEventID != "" {
		matchedIncoming = service.incoming[event.IncomingEventID]
	}
	if matchedIncoming == nil && event.CallID != "" {
		for _, inc := range service.incoming {
			if inc.CallID == event.CallID && inc.LineID == event.LineID {
				matchedIncoming = inc
				break
			}
		}
	}
	if matchedIncoming != nil {
		matchedIncoming.State = state
		matchedIncoming.ObservedAt = event.ObservedAt.UTC()
		if event.DiagnosticCode != "" {
			matchedIncoming.DiagnosticCode = event.DiagnosticCode
		}
	}

	var matchedSessions []*session
	for _, s := range service.sessions {
		if s.lineID != event.LineID {
			continue
		}
		if (event.CallID != "" && s.callID == event.CallID) ||
			(event.IncomingEventID != "" && s.incomingEventID == event.IncomingEventID) {
			matchedSessions = append(matchedSessions, s)
		}
	}

	if state == "answered_elsewhere" && event.IncomingEventID != "" {
		key := IncomingElectionKey{
			Account:           normalizeAccount("", event.CardID),
			LineID:            event.LineID,
			AgentID:           agent.AgentID,
			ProcessGeneration: agent.ProcessGeneration,
			RuntimeID:         event.Fence.RuntimeID,
			RuntimeGeneration: event.Fence.RuntimeGeneration,
			IncomingEventID:   event.IncomingEventID,
		}
		service.markElectionAnsweredElsewhereLocked(key, event.CallID, now)
	}

	if state == "ending_unknown" {
		service.quarantined[event.LineID] = &quarantinedLineState{
			LineID:            event.LineID,
			CallID:            event.CallID,
			AgentID:           agent.AgentID,
			ProcessGeneration: agent.ProcessGeneration,
			EnteredAt:         now,
			DiagnosticCode:    event.DiagnosticCode,
		}
	}
	if state == "ended_reconciled" || state == "ended" || state == "idle" || state == "missed" || state == "rejected" || state == "answered_elsewhere" {
		if q, ok := service.quarantined[event.LineID]; ok {
			if q.CallID == "" || event.CallID == "" || q.CallID == event.CallID {
				delete(service.quarantined, event.LineID)
			}
		}
	}
	service.mu.Unlock()

	switch state {
	case "active":
		for _, s := range matchedSessions {
			s.mu.Lock()
			if s.phase == "active" {
				s.callPhase = "active"
			}
			if s.answeredAt == nil {
				ts := event.ObservedAt.UTC()
				s.answeredAt = &ts
			}
			s.mu.Unlock()
			service.markCallLedgerActive(s, event.ObservedAt.UTC())
		}
		if service.config.Calls != nil && event.CallID != "" {
			_ = service.config.Calls.ActiveHosted(event.LineID, event.CallID, event.ProviderKind, event.ObservedAt)
		}

	case "answered_elsewhere":
		// Local host user won: close remote claimants' local media ONLY, NEVER hangup/reject!
		for _, s := range matchedSessions {
			service.releaseLocalMediaOnly(s, "answered_elsewhere")
		}
		if event.CallID != "" {
			service.sweeper.Release(agent.AgentID, agent.ProcessGeneration, event.CallID)
		}
		if service.config.Calls != nil && event.CallID != "" {
			_ = service.config.Calls.ActiveHosted(event.LineID, event.CallID, event.ProviderKind, event.ObservedAt)
		}

	case "ending_unknown":
		for _, s := range matchedSessions {
			s.mu.Lock()
			s.phase = "ending_unknown"
			s.callPhase = "ending_unknown"
			s.mu.Unlock()
			service.settleCallLedger(s, usageledger.StateUncertain, "ending_unknown", nil, now)
		}

	case "ended", "ended_reconciled", "idle", "missed", "rejected", "failed":
		if event.CallID != "" {
			service.sweeper.Release(agent.AgentID, agent.ProcessGeneration, event.CallID)
		}
		endedAt := event.ObservedAt.UTC()
		ledgerState := usageledger.StateCompleted
		if state == "rejected" || state == "missed" {
			ledgerState = usageledger.StateUnanswered
		} else if state == "failed" {
			ledgerState = usageledger.StateFailed
		}
		for _, s := range matchedSessions {
			service.settleCallLedger(s, ledgerState, "", &endedAt, now)
			service.releaseLocalMediaOnly(s, state)
		}
		if service.config.Calls != nil && event.CallID != "" {
			historyStatus := "ended"
			switch state {
			case "missed":
				historyStatus = "missed"
			case "rejected":
				historyStatus = "rejected"
			case "failed":
				historyStatus = "failed"
			}
			_ = service.config.Calls.FinishHosted(event.LineID, event.CallID, historyStatus, event.ObservedAt)
		}
	}
	service.notifyChanged()
}

// IncomingCalls returns sorted non-terminal hosted incoming calls for Core's
// /v1/browser/ws and /v1/mobile/ws projections.
func (service *Service) IncomingCalls() []IncomingCallView {
	if service == nil {
		return nil
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	result := make([]IncomingCallView, 0, len(service.incoming))
	for _, inc := range service.incoming {
		if inc.State == "ended" || inc.State == "ended_reconciled" || inc.State == "idle" || inc.State == "missed" || inc.State == "rejected" {
			continue
		}
		key := IncomingElectionKey{
			Account:           normalizeAccount("", inc.CardID),
			LineID:            inc.LineID,
			AgentID:           inc.AgentID,
			ProcessGeneration: inc.ProcessGeneration,
			RuntimeID:         inc.RuntimeID,
			RuntimeGeneration: inc.RuntimeGeneration,
			IncomingEventID:   inc.IncomingEventID,
		}
		winner, hasWinner := service.lookupElectionLocked(key)
		view := IncomingCallView{
			IncomingEventID:   inc.IncomingEventID,
			CallID:            inc.CallID,
			LineID:            inc.LineID,
			CardID:            inc.CardID,
			ProviderKind:      inc.ProviderKind,
			HostAgentID:       inc.AgentID,
			ProcessGeneration: inc.ProcessGeneration,
			RuntimeID:         inc.RuntimeID,
			RuntimeGeneration: inc.RuntimeGeneration,
			Caller:            inc.Caller,
			Callee:            inc.Callee,
			State:             inc.State,
			FirstObservedAt:   inc.FirstObservedAt,
			ObservedAt:        inc.ObservedAt,
			Actionable:        inc.State == "ringing_in" && !hasWinner,
			DiagnosticCode:    inc.DiagnosticCode,
			ExecutionRevision: inc.PublicationRev,
		}
		if inc.State == "answered_elsewhere" || (hasWinner && winner.State == "answered_elsewhere") {
			view.AnsweredElsewhere = true
			view.Actionable = false
			view.Blocked = "answered_elsewhere"
		} else if hasWinner {
			view.Claiming = winner.State == "claiming"
			view.Actionable = false
			view.Blocked = "incoming_call_already_claimed"
		}
		result = append(result, view)
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].FirstObservedAt.Equal(result[j].FirstObservedAt) {
			return result[i].FirstObservedAt.Before(result[j].FirstObservedAt)
		}
		return result[i].IncomingEventID < result[j].IncomingEventID
	})
	return result
}

// ActiveLine reports whether lineID currently has an open hosted voice
// admission, active call lease, or ending_unknown quarantine.
func (service *Service) ActiveLine(lineID string) (bool, error) {
	if service == nil {
		return false, nil
	}
	lineID = strings.TrimSpace(lineID)
	if lineID == "" {
		return false, nil
	}
	if lease, ok := service.sweeper.ActiveLeaseForLine(lineID); ok && service.nowUTC().Before(lease.LeaseExpiresAt) {
		return true, nil
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if _, q := service.quarantined[lineID]; q {
		return true, nil
	}
	for _, s := range service.sessions {
		if s.lineID == lineID {
			return true, nil
		}
	}
	return false, nil
}

// UpdateBusy blocks system updates / host maintenance while any hosted media
// preparation, active hosted call, or quarantined hosted line is live.
func (service *Service) UpdateBusy() error {
	if service == nil {
		return nil
	}
	if service.sweeper.ActiveCount() > 0 {
		return errors.New("hosted voice call lease is active")
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if len(service.sessions) > 0 {
		return errors.New("hosted voice media ownership is active")
	}
	if len(service.quarantined) > 0 {
		return errors.New("hosted voice line termination reconciliation is in progress")
	}
	return nil
}

// LineQuarantined reports whether lineID is currently quarantined in ending_unknown.
func (service *Service) LineQuarantined(lineID string) bool {
	if service == nil {
		return false
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	_, ok := service.quarantined[strings.TrimSpace(lineID)]
	return ok
}

func (service *Service) watchdog() {
	defer service.wait.Done()
	ticker := time.NewTicker(service.config.WatchdogEvery)
	defer ticker.Stop()
	for {
		select {
		case <-service.ctx.Done():
			return
		case <-ticker.C:
			service.watchdogStep()
		}
	}
}

func (service *Service) watchdogStep() {
	now := service.nowUTC()
	// 1. Evict expired/superseded Core leases via CoreStaleLeaseSweeper.
	if swept := service.sweeper.Sweep(now); len(swept) > 0 {
		service.cleanupSweptLeases(swept)
	}

	// M1: Release ending_unknown quarantines once the bounded 45s ceiling
	// (anchored at disconnect/peer-loss time) has elapsed.
	quarantineExpired := false
	service.mu.Lock()
	for lid, q := range service.quarantined {
		if now.Sub(q.EnteredAt) >= callsafety.DefaultQuarantineHardCeiling {
			delete(service.quarantined, lid)
			quarantineExpired = true
		}
	}
	snapshot := make([]*session, 0, len(service.sessions))
	for _, s := range service.sessions {
		snapshot = append(snapshot, s)
	}
	service.mu.Unlock()
	if quarantineExpired {
		service.notifyChanged()
	}

	for _, current := range snapshot {
		current.mu.Lock()
		phase := current.phase
		terminal := current.terminal
		browserAttached := current.connectionEpoch > 0
		tier := current.transportTier
		attachDeadline := current.browserAttachUntil
		totalDeadline := current.expiresAt
		lastProgress := current.lastCallerProgressAt
		nextRenew := current.nextRenewAt
		renewing := current.renewing
		hangupStarted := current.hangupStarted
		current.mu.Unlock()

		if terminal {
			continue
		}

		// Independent hosted preparation deadline enforcement (fixes broker.go:315-324
		// where agentmedia.Broker never expires an attached peer).
		// H1: Skip the 10s Core-WSS browser-attach deadline on WebRTC tiers
		// (webrtc_direct / webrtc_turn) since WebRTC callers never open WSS media!
		if phase == "ready" {
			isWebRTC := tier == telephony.TransportWebRTCDirect || tier == telephony.TransportWebRTCTURN
			if (!isWebRTC && !browserAttached && !now.Before(attachDeadline)) || !now.Before(totalDeadline) {
				reason := "prepare_total_deadline_expired"
				if !isWebRTC && !browserAttached && !now.Before(attachDeadline) {
					reason = "prepare_browser_attach_deadline_expired"
				}
				service.expirePreparedSession(current, reason)
				continue
			}
		}

		// Active / uncertain hosted calls: renew_lease ONLY on new caller progress.
		if phase == "active" || phase == "uncertain" {
			if !lastProgress.IsZero() && now.Sub(lastProgress) >= service.config.ProgressTimeout {
				// Caller stopped sending 320B PCM frames and stopped advancing
				// browser evidence counters: STOP renewing AND initiate hangup!
				if !hangupStarted {
					current.mu.Lock()
					if !current.hangupStarted && !current.terminal {
						current.hangupStarted = true
						current.mu.Unlock()
						service.wait.Add(1)
						go func(target *session) {
							defer service.wait.Done()
							opID := fmt.Sprintf("wd-hangup-%s-%d", target.admissionID[:8], service.nowUTC().UnixNano())
							_, _ = service.hangupSession(service.ctx, target, opID, "caller_progress_timeout")
						}(current)
					} else {
						current.mu.Unlock()
					}
				}
				continue
			}

			if !renewing && !nextRenew.IsZero() && !now.Before(nextRenew) {
				current.mu.Lock()
				if !current.renewing && !current.terminal && (current.phase == "active" || current.phase == "uncertain") {
					current.renewing = true
					current.renewalSeq++
					seq := current.renewalSeq
					current.mu.Unlock()
					service.wait.Add(1)
					go func(target *session, renewalSeq uint64) {
						defer service.wait.Done()
						service.renewSessionLease(target, renewalSeq)
					}(current, seq)
				} else {
					current.mu.Unlock()
				}
			}
		}
	}
}

func (service *Service) renewSessionLease(current *session, renewalSeq uint64) {
	defer func() {
		current.mu.Lock()
		current.renewing = false
		current.mu.Unlock()
	}()

	leaseTTLSec := int(service.config.LeaseTTL / time.Second)
	if leaseTTLSec < 5 {
		leaseTTLSec = 5
	}
	reqCtx, cancel := context.WithTimeout(service.ctx, 4*time.Second)
	resp, err := service.config.Agents.ExecuteHostedTelephony(reqCtx, current.fence.AgentID, current.fence.ProcessGeneration, agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     fmt.Sprintf("renew-%s-%d", current.admissionID[:8], renewalSeq),
		Action:          agentlink.TelephonyRenewLease,
		LineID:          current.lineID,
		CardID:          current.cardID,
		Fence:           current.fence,
		PrincipalID:     current.principal,
		CallID:          current.callID,
		RenewalSeq:      renewalSeq,
		LeaseTTLSeconds: leaseTTLSec,
	})
	cancel()

	now := service.nowUTC()
	if err == nil && resp.Accepted {
		if resp.CallPhase == "ended" || resp.CallPhase == "ended_reconciled" || resp.CallPhase == "idle" || resp.CallPhase == "answered_elsewhere" {
			service.sweeper.Release(current.fence.AgentID, current.fence.ProcessGeneration, current.callID)
			if service.config.Calls != nil && resp.CallPhase != "answered_elsewhere" {
				_ = service.config.Calls.FinishHosted(current.lineID, current.callID, "ended", now)
			}
			service.releaseLocalMediaOnly(current, resp.CallPhase)
			service.notifyChanged()
			return
		}
		newExp := now.Add(service.config.LeaseTTL)
		if resp.LeaseExpiresAt != nil && !resp.LeaseExpiresAt.IsZero() {
			newExp = resp.LeaseExpiresAt.UTC()
		}
		_ = service.sweeper.RenewWithSeq(current.fence.AgentID, current.fence.ProcessGeneration, current.callID, renewalSeq, newExp, now)
		current.mu.Lock()
		current.leaseExpiresAt = &newExp
		current.nextRenewAt = now.Add(service.config.RenewEvery)
		if resp.CallPhase != "" {
			current.callPhase = resp.CallPhase
		}
		current.mu.Unlock()
		return
	}

	// Retry renewal shortly until either caller timeout or lease expiry sweeps it.
	current.mu.Lock()
	current.nextRenewAt = now.Add(time.Second)
	if err != nil {
		current.lastFailure = err.Error()
	}
	current.mu.Unlock()
}

func (service *Service) hangupSession(ctx context.Context, current *session, operationID, reason string) (string, error) {
	current.mu.Lock()
	if current.terminal {
		phase := current.callPhase
		current.mu.Unlock()
		return phase, nil
	}
	current.phase = "ending"
	current.hangupStarted = true
	current.mu.Unlock()

	opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	resp, err := service.config.Agents.ExecuteHostedTelephony(opCtx, current.fence.AgentID, current.fence.ProcessGeneration, agentlink.TelephonyRequest{
		SchemaVersion: agentlink.SchemaVersion,
		OperationID:   operationID,
		Action:        agentlink.TelephonyHangup,
		LineID:        current.lineID,
		CardID:        current.cardID,
		Fence:         current.fence,
		PrincipalID:   current.principal,
		CallID:        current.callID,
		ReasonCode:    reason,
	})
	cancel()

	now := service.nowUTC()
	if err != nil || resp.CallPhase == "ending_unknown" {
		service.markLineQuarantined(current.lineID, current.callID, current.fence.AgentID, current.fence.ProcessGeneration, now, "ending_unknown")
		if service.config.Calls != nil {
			_ = service.config.Calls.FinishHosted(current.lineID, current.callID, "ending_unknown", now)
		}
		service.settleCallLedger(current, usageledger.StateUncertain, "ending_unknown", nil, now)
		service.stopSessionMedia(current, "hangup_ending_unknown")
		service.notifyChanged()
		if err != nil {
			return "ending_unknown", mapAgentTelephonyError(err, resp.Failure, "hosted_hangup_uncertain")
		}
		return "ending_unknown", nil
	}

	service.sweeper.Release(current.fence.AgentID, current.fence.ProcessGeneration, current.callID)
	service.clearLineQuarantine(current.lineID, current.callID)
	if current.electionKey != nil {
		service.mu.Lock()
		service.updateElectionStateLocked(*current.electionKey, current.ownerLeaseID, "", "ended")
		if tracked, ok := service.incoming[current.incomingEventID]; ok {
			tracked.State = "ended"
			tracked.ObservedAt = now
		}
		service.mu.Unlock()
	}
	if service.config.Calls != nil {
		_ = service.config.Calls.FinishHosted(current.lineID, current.callID, "ended", now)
	}
	service.settleCallLedger(current, usageledger.StateCompleted, "", &now, now)
	service.stopSessionMedia(current, "hung_up")
	service.notifyChanged()
	callPhase := resp.CallPhase
	if callPhase == "" {
		callPhase = "ended"
	}
	return callPhase, nil
}

func (service *Service) expirePreparedSession(current *session, reason string) {
	current.mu.Lock()
	if current.terminal || current.phase != "ready" {
		current.mu.Unlock()
		return
	}
	current.phase = "expired"
	current.callPhase = "stopped"
	current.terminal = true
	current.lastFailure = reason
	conn := current.connection
	current.mu.Unlock()

	service.removeSession(current)
	service.config.Broker.Revoke(current.mediaSessionID)
	service.revokeCallWebRTC(current.callID)
	current.downlink.Close()
	if conn != nil {
		if conn.cancel != nil {
			conn.cancel()
		}
		conn.close(websocket.StatusGoingAway, reason)
	}
	service.sendStopMediaBestEffort(current, reason)
	service.notifyChanged()
}

// releaseLocalMediaOnly tears down ONLY this claimant's private media session
// (revoking Broker + sending stop_media for its private mediaSessionID) and
// NEVER sends TelephonyHangup or TelephonyReject!
func (service *Service) releaseLocalMediaOnly(current *session, reason string) {
	current.mu.Lock()
	if current.terminal {
		current.mu.Unlock()
		return
	}
	current.phase = "ended"
	current.callPhase = reason
	current.terminal = true
	current.lastFailure = reason
	conn := current.connection
	won := current.wonElection
	isOutbound := current.direction == "out"
	current.mu.Unlock()

	service.removeSession(current)
	service.config.Broker.Revoke(current.mediaSessionID)
	if isOutbound || won {
		service.revokeCallWebRTC(current.callID)
	}
	current.downlink.Close()
	if conn != nil {
		if conn.cancel != nil {
			conn.cancel()
		}
		conn.close(websocket.StatusGoingAway, reason)
	}
	service.sendStopMediaBestEffort(current, reason)
}

func (service *Service) stopSessionMedia(current *session, reason string) {
	current.mu.Lock()
	current.terminal = true
	if current.phase != "ending_unknown" {
		current.phase = "ended"
	}
	conn := current.connection
	current.mu.Unlock()

	service.removeSession(current)
	service.config.Broker.Revoke(current.mediaSessionID)
	service.revokeCallWebRTC(current.callID)
	current.downlink.Close()
	if conn != nil {
		if conn.cancel != nil {
			conn.cancel()
		}
		conn.close(websocket.StatusGoingAway, reason)
	}
	service.sendStopMediaBestEffort(current, reason)
}

func (service *Service) sendStopMediaBestEffort(current *session, reason string) {
	opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = service.config.Agents.ExecuteHostedTelephony(opCtx, current.fence.AgentID, current.fence.ProcessGeneration, agentlink.TelephonyRequest{
		SchemaVersion:  agentlink.SchemaVersion,
		OperationID:    "stop-" + current.mediaSessionID[:16],
		Action:         agentlink.TelephonyStopMedia,
		LineID:         current.lineID,
		CardID:         current.cardID,
		Fence:          current.fence,
		PrincipalID:    current.principal,
		CallID:         current.callID,
		MediaSessionID: current.mediaSessionID,
		ReasonCode:     reason,
	})
}

func (service *Service) cleanupSweptLeases(swept []callsafety.SweptLease) {
	if len(swept) == 0 {
		return
	}
	sweptCalls := make(map[string]callsafety.SweptLease, len(swept))
	for _, s := range swept {
		sweptCalls[s.Lease.CallID] = s
	}
	service.mu.Lock()
	var victims []*session
	for _, sess := range service.sessions {
		if _, match := sweptCalls[sess.callID]; match {
			victims = append(victims, sess)
		}
	}
	service.mu.Unlock()

	for _, sess := range victims {
		now := service.nowUTC()
		// M1: Quarantine the line anchored at sweep time (45s ceiling) and record
		// ending_unknown until Agent reconnect confirms idle or ceiling elapses.
		service.markLineQuarantined(sess.lineID, sess.callID, sess.fence.AgentID, sess.fence.ProcessGeneration, now, "lease_swept")
		if service.config.Calls != nil {
			_ = service.config.Calls.FinishHosted(sess.lineID, sess.callID, "ending_unknown", now)
		}
		service.settleCallLedger(sess, usageledger.StateUncertain, "lease_swept", nil, now)
		service.stopSessionMedia(sess, "lease_swept")
	}
	service.notifyChanged()
}

func (service *Service) markLineQuarantined(lineID, callID, agentID, procGen string, now time.Time, diag string) {
	service.mu.Lock()
	service.quarantined[lineID] = &quarantinedLineState{
		LineID:            lineID,
		CallID:            callID,
		AgentID:           agentID,
		ProcessGeneration: procGen,
		EnteredAt:         now,
		DiagnosticCode:    diag,
	}
	service.mu.Unlock()
}

func (service *Service) clearLineQuarantine(lineID, callID string) {
	service.mu.Lock()
	if q, ok := service.quarantined[lineID]; ok && (q.CallID == "" || callID == "" || q.CallID == callID) {
		delete(service.quarantined, lineID)
	}
	service.mu.Unlock()
}

func (service *Service) lookupByAdmission(admissionID string) *session {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.sessions[strings.TrimSpace(admissionID)]
}

func (service *Service) lookupByMediaSession(mediaSessionID string) *session {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.byMediaID[strings.TrimSpace(mediaSessionID)]
}

func (service *Service) removeSession(current *session) {
	service.mu.Lock()
	if service.sessions[current.admissionID] == current {
		delete(service.sessions, current.admissionID)
	}
	if service.byMediaID[current.mediaSessionID] == current {
		delete(service.byMediaID, current.mediaSessionID)
	}
	service.mu.Unlock()
}

// MarkWebRTCPreflightReady records verified M55 challenge-bound WebRTC RTP
// preflight evidence so Commit can proceed without requiring a Core WSS canary.
func (service *Service) MarkWebRTCPreflightReady(callID, mediaSessionID string) bool {
	now := service.nowUTC()
	service.mu.Lock()
	defer service.mu.Unlock()
	for _, s := range service.sessions {
		if s.callID == callID && (mediaSessionID == "" || s.mediaSessionID == mediaSessionID) {
			s.mu.Lock()
			s.webrtcPreflightReady = true
			s.lastCallerProgressAt = now
			s.mu.Unlock()
			return true
		}
	}
	return false
}

// RecordWebRTCPeerLiveness advances lastCallerProgressAt on WebRTC tiers
// (webrtc_direct / webrtc_turn) from host-originated RTP liveness events so
// active P2P/TURN calls stay alive past 10 s without Core WSS PCM frames (H1).
func (service *Service) RecordWebRTCPeerLiveness(callID, mediaSessionID, transportTier string, at time.Time) bool {
	if service == nil || callID == "" {
		return false
	}
	if at.IsZero() {
		at = service.nowUTC()
	} else {
		at = at.UTC()
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	for _, s := range service.sessions {
		if s.callID == callID && (mediaSessionID == "" || s.mediaSessionID == mediaSessionID) {
			s.mu.Lock()
			if tier := telephony.TransportTier(strings.TrimSpace(transportTier)); tier == telephony.TransportWebRTCDirect || tier == telephony.TransportWebRTCTURN {
				s.transportTier = tier
			}
			if at.After(s.lastCallerProgressAt) {
				s.lastCallerProgressAt = at
			}
			s.mu.Unlock()
			return true
		}
	}
	return false
}

// RevokePrincipal synchronously closes media/signaling/TURN for sessions owned
// by principalID (optionally restricted to lineID) and hangs up active calls
// ONLY if owned by principalID (never another principal's or owner's call).
func (service *Service) RevokePrincipal(principalID, lineID string, hangupActive bool) int {
	principalID = strings.TrimSpace(principalID)
	lineID = strings.TrimSpace(lineID)
	if service == nil || principalID == "" {
		return 0
	}
	service.mu.Lock()
	var matched []*session
	for _, s := range service.sessions {
		if (s.durablePrincipalID == principalID || s.principal == principalID) && (lineID == "" || s.lineID == lineID) {
			matched = append(matched, s)
		}
	}
	service.mu.Unlock()

	for _, s := range matched {
		s.mu.Lock()
		active := s.phase == "active" || s.phase == "starting" || s.phase == "uncertain"
		s.mu.Unlock()
		if hangupActive && active {
			opID := fmt.Sprintf("rev-hangup-%s-%d", s.admissionID[:8], service.nowUTC().UnixNano())
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = service.hangupSession(ctx, s, opID, "grant_revoked")
			cancel()
		} else {
			service.stopSessionMedia(s, "grant_revoked")
		}
	}
	if len(matched) > 0 {
		service.notifyChanged()
	}
	return len(matched)
}

func resolveDurablePrincipal(pc *adminauth.PrincipalContext, subject, account string) adminauth.PrincipalContext {
	if pc != nil && pc.PrincipalID != "" && pc.Role != "" {
		out := *pc
		if out.Subject == "" {
			out.Subject = subject
		}
		if out.AccountID == "" {
			out.AccountID = adminauth.DefaultAccountID
		}
		return out
	}
	if account == "" {
		account = adminauth.DefaultAccountID
	}
	return adminauth.PrincipalContext{
		Subject:       subject,
		AccountID:     account,
		PrincipalID:   adminauth.BootstrapOwnerPrincipalID,
		Role:          adminauth.RoleOwner,
		GrantRevision: 1,
	}
}

func mediaPathForTier(tier telephony.TransportTier) string {
	switch tier {
	case telephony.TransportWebRTCDirect:
		return "p2p"
	case telephony.TransportWebRTCTURN:
		return "turn_relay"
	default:
		return "core_wss"
	}
}

func (service *Service) markCallLedgerActive(s *session, answeredAt time.Time) {
	if service == nil || service.config.PolicyGate == nil || service.config.PolicyGate.Ledger == nil || s == nil {
		return
	}
	s.mu.Lock()
	opID := s.commitOperationID
	callID := s.callID
	tier := s.transportTier
	s.mu.Unlock()
	if opID == "" {
		return
	}
	_ = service.config.PolicyGate.Ledger.MarkActive(opID, callID, mediaPathForTier(tier), answeredAt)
}

func (service *Service) settleCallLedger(s *session, terminalState, reason string, endedAt *time.Time, now time.Time) {
	if service == nil || service.config.PolicyGate == nil || service.config.PolicyGate.Ledger == nil || s == nil {
		return
	}
	s.mu.Lock()
	opID := s.commitOperationID
	callID := s.callID
	tier := s.transportTier
	var answeredAt *time.Time
	if s.answeredAt != nil {
		ts := *s.answeredAt
		answeredAt = &ts
	}
	s.mu.Unlock()
	if opID == "" {
		return
	}
	_ = service.config.PolicyGate.Ledger.SettleCall(opID, callID, mediaPathForTier(tier), terminalState, reason, answeredAt, endedAt, now)
}

// FallbackToCoreWSSByCallID switches a preflight-stage hosted call from WebRTC
// to Core WSS without changing CallID or OperationID (zero carrier redial!).
func (service *Service) FallbackToCoreWSSByCallID(_ context.Context, callID, _ string, principal, reason string) (string, uint64, error) {
	service.mu.Lock()
	var target *session
	for _, s := range service.sessions {
		if s.callID == callID && s.principal == strings.TrimSpace(principal) {
			target = s
			break
		}
	}
	service.mu.Unlock()
	if target == nil {
		return "", 0, ErrAdmissionNotFound
	}
	res, err := service.fallbackToCoreWSS(target, reason)
	if err != nil {
		return "", 0, err
	}
	return res.MediaSessionID, res.MediaEpoch, nil
}

func (service *Service) fallbackToCoreWSS(current *session, reason string) (ActionResult, error) {
	now := service.nowUTC()
	reason = strings.TrimSpace(reason)
	if len(reason) > 128 || strings.IndexFunc(reason, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		reason = "fallback_wss"
	}

	current.mu.Lock()
	if current.peerEncryptionRequired {
		current.mu.Unlock()
		return ActionResult{}, ErrPeerEncryptionRequired
	}
	if current.terminal {
		current.mu.Unlock()
		return ActionResult{}, &ServiceError{Status: http.StatusConflict, Code: "hosted_call_already_ended"}
	}
	wasWebRTC := current.transportTier == telephony.TransportWebRTCDirect || current.transportTier == telephony.TransportWebRTCTURN
	// Preserve CallID & OperationID unchanged (zero carrier redial!); update
	// transport tier to core_wss and advance mediaEpoch.
	current.transportTier = telephony.TransportCoreWSS
	current.webrtcPreflightReady = false
	current.mediaEpoch++
	if current.connection == nil {
		current.browserAttachUntil = now.Add(service.config.PrepareBrowserAttachTTL)
	}
	if minExp := now.Add(service.config.PrepareTotalTTL); minExp.After(current.expiresAt) {
		current.expiresAt = minExp
	}
	mediaEpoch := current.mediaEpoch
	mediaSessionID := current.mediaSessionID
	initialTicket := current.initialTicket
	callID := current.callID
	lineID := current.lineID
	cardID := current.cardID
	fence := current.fence
	opID := current.prepareOperationID
	if current.commitOperationID != "" {
		opID = current.commitOperationID
	}
	phase := current.phase
	current.mu.Unlock()

	if wasWebRTC {
		if service.config.TURN != nil {
			service.config.TURN.RevokeCall(callID)
		}
		if sender, ok := service.config.Agents.(interface {
			SendMediaSignal(context.Context, string, string, agentlink.MediaSignalMessage) error
		}); ok {
			sigID, err := randomSecretID()
			if err != nil || len(sigID) < 16 {
				sigID = fmt.Sprintf("fb-%s-%d", mediaSessionID, mediaEpoch)
			} else {
				sigID = "fb-" + sigID[:16]
			}
			sigCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = sender.SendMediaSignal(sigCtx, fence.AgentID, fence.ProcessGeneration, agentlink.MediaSignalMessage{
				SchemaVersion:  agentlink.SchemaVersion,
				SignalID:       sigID,
				CallID:         callID,
				OperationID:    opID,
				LineID:         lineID,
				CardID:         cardID,
				Fence:          fence,
				MediaSessionID: mediaSessionID,
				MediaEpoch:     mediaEpoch,
				EndpointRole:   "caller",
				Kind:           agentlink.MediaSignalFallbackWSS,
				TransportTier:  string(telephony.TransportCoreWSS),
				Reason:         reason,
				SentAt:         now,
			})
			cancel()
		}
	}
	return ActionResult{
		AdmissionID:    current.admissionID,
		CallID:         callID,
		OperationID:    opID,
		MediaSessionID: mediaSessionID,
		MediaEpoch:     mediaEpoch,
		WSPath:         "/api/hosted-browser-media/" + mediaSessionID + "/ws",
		InitialTicket:  initialTicket,
		TransportTier:  telephony.TransportCoreWSS,
		Action:         "fallback_wss",
		State:          phase,
		Code:           "fallback_wss_ready",
	}, nil
}

func (service *Service) revokeCallWebRTC(callID string) {
	if callID == "" {
		return
	}
	if service.config.Signaling != nil {
		service.config.Signaling.RevokeCall(callID)
	}
	if service.config.TURN != nil {
		service.config.TURN.RevokeCall(callID)
	}
}

func mapAgentTelephonyError(err error, remote *agentlink.RemoteError, fallbackCode string) *ServiceError {
	if remote != nil {
		status := http.StatusUnprocessableEntity
		switch remote.Kind {
		case "not_ready":
			status = http.StatusServiceUnavailable
		case "conflict":
			status = http.StatusConflict
		case "rejected":
			status = http.StatusForbidden
		case "transport":
			status = http.StatusBadGateway
		}
		if remote.Code == "answered_elsewhere" || remote.Code == "generation_mismatch" || remote.Code == "card_identity_ambiguous" {
			status = http.StatusConflict
		}
		return &ServiceError{Status: status, Code: remote.Code}
	}
	if errors.Is(err, agentlink.ErrAgentOffline) || errors.Is(err, agentlink.ErrHostedTelephonyUnsupported) {
		return &ServiceError{Status: http.StatusServiceUnavailable, Code: "host_voice_offline"}
	}
	if errors.Is(err, agentlink.ErrGenerationMismatch) {
		return &ServiceError{Status: http.StatusConflict, Code: "generation_mismatch"}
	}
	if errors.Is(err, agentlink.ErrCardAmbiguous) {
		return &ServiceError{Status: http.StatusConflict, Code: "card_identity_ambiguous"}
	}
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	return &ServiceError{Status: http.StatusBadGateway, Code: fallbackCode, Detail: detail}
}

func randomSecretID() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
