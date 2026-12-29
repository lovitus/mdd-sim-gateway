package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/operations"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

// mobileStatus is already implemented by providercontrol.Handler. Reads retain
// its live Provider generation and catalog-card fences; no new mutation owner.
type mobileStatus interface {
	Status(context.Context, string) (vowifiipc.Snapshot, error)
}
type mobileLine struct {
	ID                string                         `json:"id"`
	Name              string                         `json:"name"`
	CardID            string                         `json:"card_id"`
	Enabled           bool                           `json:"enabled"`
	ExecutionMode     string                         `json:"execution_mode,omitempty"`
	Management        string                         `json:"management,omitempty"`
	ProviderKind      string                         `json:"provider_kind,omitempty"`
	HostAgentID       string                         `json:"host_agent_id,omitempty"`
	HostLabel         string                         `json:"host_label,omitempty"`
	PresenceState     string                         `json:"presence_state,omitempty"`
	SMSReady          bool                           `json:"sms_ready,omitempty"`
	VoiceReady        bool                           `json:"voice_ready,omitempty"`
	BlockingReason    string                         `json:"blocking_reason,omitempty"`
	ExecutionRevision uint64                         `json:"execution_revision,omitempty"`
	MSISDN            string                         `json:"msisdn,omitempty"`
	AgentID           string                         `json:"agent_id,omitempty"`
	PreviousAgentID   string                         `json:"previous_agent_id,omitempty"`
	Operations        map[string]state.Readiness     `json:"operations"`
	Incoming          *vowifiipc.PendingIncomingCall `json:"incoming,omitempty"`
	Active            *vowifiipc.ActiveCall          `json:"active,omitempty"`
	IMS                string                          `json:"ims"`
	Failure            string                          `json:"failure,omitempty"`
	GrantID            string                          `json:"grant_id,omitempty"`
	Capabilities       *accesscontrol.LineCapabilities `json:"capabilities,omitempty"`
	MediaPrivacyPolicy string                          `json:"media_privacy_policy,omitempty"`
}
type mobileData struct {
	Projection    string                           `json:"projection,omitempty"`
	PrincipalID   string                           `json:"principal_id,omitempty"`
	Role          string                           `json:"role,omitempty"`
	GrantRevision uint64                           `json:"grant_revision,omitempty"`
	Complete      bool                             `json:"complete"`
	Lines         []mobileLine                     `json:"lines"`
	CellularCalls []cellularmedia.IncomingCallView `json:"cellular_calls"`
	HostedCalls   []hostedmedia.IncomingCallView   `json:"hosted_calls,omitempty"`
	VoiceRoutes   []VoiceRouteDescriptor           `json:"voice_routes,omitempty"`
	Messages      []providermessages.Record        `json:"messages"`
	Incomplete    bool                             `json:"incomplete"`
}
type mobileEnvelope struct {
	Type          string      `json:"type"`
	SchemaVersion int         `json:"schema_version"`
	Sequence      uint64      `json:"sequence"`
	At            time.Time   `json:"at"`
	Data          *mobileData `json:"data,omitempty"`
}

func (s *Server) mobileSnapshot(ctx context.Context) mobileData {
	return s.projectMobileSnapshot(ctx, adminauth.PrincipalContext{
		AccountID:     adminauth.DefaultAccountID,
		PrincipalID:   adminauth.BootstrapOwnerPrincipalID,
		Role:          adminauth.RoleOwner,
		GrantRevision: 1,
	})
}

// rawMobileSnapshot caches ONLY internal line readiness and call/route state
// across clients for 1 second. It NEVER caches global messages or returns the
// raw slice directly to non-owner principals.
func (s *Server) rawMobileSnapshot(ctx context.Context) mobileData {
	s.mobileMu.Lock()
	defer s.mobileMu.Unlock()
	if !s.mobileAt.IsZero() && time.Since(s.mobileAt) < time.Second {
		return s.mobileCached
	}
	if ctx.Err() != nil {
		return mobileData{
			Lines:         []mobileLine{},
			CellularCalls: []cellularmedia.IncomingCallView{},
			Messages:      []providermessages.Record{},
			Incomplete:    true,
		}
	}
	data := s.readRawMobileSnapshot(ctx)
	if ctx.Err() == nil {
		s.mobileCached, s.mobileAt = data, time.Now()
	}
	return data
}

func (s *Server) projectMobileSnapshot(ctx context.Context, pc adminauth.PrincipalContext) mobileData {
	raw := s.rawMobileSnapshot(ctx)
	if pc.IsOwner() {
		out := mobileData{
			Projection:    "admin",
			PrincipalID:   pc.PrincipalID,
			Role:          pc.Role,
			GrantRevision: pc.GrantRevision,
			Lines:         slices.Clone(raw.Lines),
			CellularCalls: slices.Clone(raw.CellularCalls),
			HostedCalls:   slices.Clone(raw.HostedCalls),
			VoiceRoutes:   slices.Clone(raw.VoiceRoutes),
			Messages:      []providermessages.Record{},
			Incomplete:    raw.Incomplete,
		}
		if s.messages != nil {
			messages, err := s.messages.List("", 50)
			if err != nil {
				out.Incomplete = true
			} else if messages != nil {
				out.Messages = messages
			}
		}
		out.Complete = !out.Incomplete
		return out
	}

	grants := map[string]accesscontrol.LineGrant{}
	grantRev := pc.GrantRevision
	if s.accessControl != nil {
		var active bool
		var err error
		grants, grantRev, active, err = s.accessControl.EffectiveGrants(pc.PrincipalID)
		if err != nil {
			return mobileData{
				Projection:    "communication",
				PrincipalID:   pc.PrincipalID,
				Role:          pc.Role,
				GrantRevision: grantRev,
				Lines:         []mobileLine{},
				CellularCalls: []cellularmedia.IncomingCallView{},
				Messages:      []providermessages.Record{},
				Incomplete:    true,
			}
		}
		if !active {
			grants = map[string]accesscontrol.LineGrant{}
		}
	}

	var callActorLookup interface {
		ActorForCall(lineID, transport, callID string) (string, string, bool)
	}
	if lookup, ok := s.callHistory.(interface {
		ActorForCall(lineID, transport, callID string) (string, string, bool)
	}); ok {
		callActorLookup = lookup
	}

	filteredLines := make([]mobileLine, 0, len(grants))
	for _, ml := range raw.Lines {
		g, ok := grants[ml.ID]
		if !ok || !g.Capabilities.Has(accesscontrol.CapViewAvailability) {
			continue
		}
		caps := g.Capabilities
		ml.HostAgentID = ""
		ml.AgentID = ""
		ml.PreviousAgentID = ""
		ml.Operations = scrubOperationsForMember(ml.Operations)
		if ml.Active != nil {
			// Strip Active call metadata (including CallID) unless durable
			// call history proves this exact member owns the active call.
			ownActive := false
			if callActorLookup != nil && pc.PrincipalID != "" && ml.Active.CallID != "" {
				if actor, _, found := callActorLookup.ActorForCall(ml.ID, "vowifi", ml.Active.CallID); found && actor == pc.PrincipalID {
					ownActive = true
				}
			}
			if !ownActive {
				ml.Active = nil
			}
		}
		if !g.Capabilities.Has(accesscontrol.CapReceiveIncomingRing) {
			ml.Incoming = nil
		} else if ml.Incoming != nil && !g.Capabilities.Has(accesscontrol.CapAnswerIncoming) {
			// Ring-only member can see caller alert, never an actionable CallID.
			incCopy := *ml.Incoming
			incCopy.CallID = ""
			ml.Incoming = &incCopy
		}
		ml.GrantID = g.ID
		ml.Capabilities = &caps
		ml.MediaPrivacyPolicy = string(g.Capabilities.MediaPrivacyPolicy)
		filteredLines = append(filteredLines, ml)
	}

	out := mobileData{
		Projection:    "communication",
		PrincipalID:   pc.PrincipalID,
		Role:          pc.Role,
		GrantRevision: grantRev,
		Lines:         filteredLines,
		CellularCalls: filterCellularCallsForMember(raw.CellularCalls, grants),
		HostedCalls:   filterHostedCallsForMember(raw.HostedCalls, grants),
		VoiceRoutes:   filterVoiceRoutesForMember(raw.VoiceRoutes, grants),
		Messages:      []providermessages.Record{},
		Incomplete:    raw.Incomplete,
	}
	if s.messages != nil {
		messages, err := s.messages.ListFiltered("", "", 50, memberMessageFilter(pc, grants))
		if err != nil {
			out.Incomplete = true
		} else if messages != nil {
			out.Messages = messages
		}
	}
	out.Complete = !out.Incomplete
	return out
}

func (s *Server) readMobileSnapshot(ctx context.Context) mobileData {
	data := s.readRawMobileSnapshot(ctx)
	if s.messages != nil {
		messages, err := s.messages.List("", 50)
		if err != nil {
			data.Incomplete = true
		} else if messages != nil {
			data.Messages = messages
		}
	}
	data.Projection = "admin"
	data.Role = adminauth.RoleOwner
	data.Complete = !data.Incomplete
	return data
}

func (s *Server) readRawMobileSnapshot(ctx context.Context) mobileData {
	result := mobileData{Lines: []mobileLine{}, CellularCalls: []cellularmedia.IncomingCallView{}, Messages: []providermessages.Record{}}
	ops := map[string]map[string]state.Readiness{}
	for _, line := range s.replay.Projections(s.now().UTC()) {
		ops[line.LineID] = line.Operations
	}
	if s.cellularCalls != nil {
		calls, err := s.cellularCalls.IncomingCalls()
		if err != nil {
			result.Incomplete = true
		} else if calls != nil {
			result.CellularCalls = calls
		}
	}
	if s.hostedCalls != nil {
		result.HostedCalls = s.hostedCalls.IncomingCalls()
	}
	if s.catalog == nil {
		return result
	}
	catalog, err := s.catalog.Snapshot()
	if err != nil {
		result.Incomplete = true
		return result
	}
	now := s.now().UTC()
	lines := s.replay.Projections(now)
	claims := s.liveCardClaims(now)
	filteredCatalog := filterCoexistingCatalogSnapshot(catalog, claims)
	hostedLines := s.hostedLineProjections(now, filteredCatalog)
	result.VoiceRoutes = s.voiceRouteDescriptors(now, filteredCatalog, lines, hostedLines)
	hasLiveTopology := s.agents != nil
	hostLabelFor := func(agentID, reported string) string {
		if reported != "" {
			return reported
		}
		if s.agentMetadata != nil && agentID != "" {
			if label, _, _ := s.agentMetadata.AgentMetadataFor(agentID); label != "" {
				return label
			}
		}
		return agentID
	}
	for _, line := range filteredCatalog.Lines {
		if line.Deleted {
			continue
		}
		if len(result.Lines) >= 128 {
			result.Incomplete = true
			break
		}
		if line.IsAgentHosted() {
			ml := mobileLine{
				ID:            line.ID,
				Name:          line.Name,
				CardID:        line.CardID,
				Enabled:       line.Enabled,
				ExecutionMode: string(telephony.ExecutionAgentHosted),
				Management:    string(telephony.ManagementHostOnly),
				ProviderKind:  line.ProviderKind,
				HostAgentID:   line.HostAgentID,
				HostLabel:     hostLabelFor(line.HostAgentID, ""),
				PresenceState: string(hosted.PresenceOffline),
				MSISDN:        line.SIM.MSISDN,
				AgentID:       line.HostAgentID,
				IMS:           "offline",
			}
			if summary, ok := claims[line.CardID]; ok && len(summary.HostedClaims) > 0 {
				if summary.Conflict {
					first := summary.HostedClaims[0]
					ml.HostAgentID = first.AgentID
					ml.AgentID = first.AgentID
					ml.HostLabel = hostLabelFor(first.AgentID, first.HostLabel)
					ml.PresenceState = string(hosted.PresenceConflict)
					ml.SMSReady = false
					ml.VoiceReady = false
					ml.BlockingReason = "card_identity_ambiguous"
					ml.ExecutionRevision = first.Fence.PublicationRevision
					ml.IMS = "conflict"
				} else if summary.ActiveHosted != nil {
					active := *summary.ActiveHosted
					ml.HostAgentID = active.AgentID
					ml.AgentID = active.AgentID
					ml.HostLabel = hostLabelFor(active.AgentID, active.HostLabel)
					ml.PresenceState = active.PresenceState
					ml.SMSReady = active.SMSReady
					ml.VoiceReady = active.VoiceReady
					ml.BlockingReason = active.BlockingReason
					ml.ExecutionRevision = active.Fence.PublicationRevision
					if ml.MSISDN == "" {
						ml.MSISDN = active.MSISDN
					}
					if active.PresenceState == string(hosted.PresenceReady) {
						ml.IMS = "ready"
					} else {
						ml.IMS = active.PresenceState
					}
				}
			}
			result.Lines = append(result.Lines, ml)
			continue
		}
		var (
			presenceState   string
			agentID         string
			previousAgentID string
			blockingReason  string
		)
		summary, hasClaims := claims[line.CardID]
		isLive := hasClaims && len(summary.SharedClaims) > 0
		liveAgent := ""
		if isLive {
			liveAgent = summary.SharedClaims[0].AgentID
		}
		if s.devicePresentation != nil && line.CardID != "" {
			if !isLive && s.devicePresentation.IsCardSuppressedOffline(line.CardID) {
				continue
			}
			if rec, ok := s.devicePresentation.CardLifecycle(line.CardID); ok {
				agentID = rec.AgentID
				previousAgentID = rec.PreviousAgentID
				if isLive {
					presenceState = presenceStateForLive(rec.PreviousAgentID, rec.MigrationAcked)
				} else if hasLiveTopology {
					presenceState = PresenceOffline
				}
			}
		}
		if hasLiveTopology && presenceState == "" && line.CardID != "" {
			if isLive {
				presenceState = PresenceActive
				agentID = liveAgent
			} else {
				presenceState = PresenceOffline
			}
		} else if isLive && liveAgent != "" {
			agentID = liveAgent
		}
		if hasClaims && summary.Conflict {
			presenceState = string(hosted.PresenceConflict)
			blockingReason = "card_identity_ambiguous"
		}
		ims := "unknown"
		if !line.Enabled {
			ims = "disabled"
		} else if presenceState == PresenceOffline {
			ims = "offline"
		} else if presenceState == string(hosted.PresenceConflict) {
			ims = "conflict"
		}
		result.Lines = append(result.Lines, mobileLine{
			ID: line.ID, Name: line.Name, CardID: line.CardID, Enabled: line.Enabled,
			MSISDN: line.SIM.MSISDN, PresenceState: presenceState, BlockingReason: blockingReason,
			AgentID: agentID, PreviousAgentID: previousAgentID,
			Operations: ops[line.ID], IMS: ims,
		})
	}
	source, ok := s.control.(mobileStatus)
	if !ok {
		return result
	}
	// Bounded concurrency and one shared deadline: an unhealthy Provider must
	// not stall authentication checks, all other lines or mobile heartbeats.
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var workers sync.WaitGroup
	slots := make(chan struct{}, 8)
	for index := range result.Lines {
		if result.Lines[index].ExecutionMode == string(telephony.ExecutionAgentHosted) {
			// Skip Core providercontrol.Status() polling for agent_hosted lines.
			continue
		}
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			line := &result.Lines[index]
			if !line.Enabled {
				line.IMS = "disabled"
				return
			}
			if line.PresenceState == PresenceOffline {
				line.IMS = "offline"
				return
			}
			if ims, skip := vowifiStatusSkipIMS(line.Operations); skip {
				line.IMS = ims
				return
			}
			select {
			case slots <- struct{}{}:
			case <-deadline.Done():
				line.Failure = "observation_timeout"
				return
			}
			defer func() { <-slots }()
			status, err := source.Status(deadline, line.ID)
			if err != nil {
				line.Failure = "provider_status_unavailable"
				return
			}
			line.IMS = string(status.IMS.Condition)
			line.Incoming, line.Active = status.PendingIncomingCall, status.ActiveCall
		}(index)
	}
	workers.Wait()
	for _, line := range result.Lines {
		if line.Failure != "" {
			result.Incomplete = true
		}
	}
	return result
}

func vowifiStatusSkipIMS(ops map[string]state.Readiness) (string, bool) {
	if len(ops) == 0 {
		return "", false
	}
	var (
		vowifiEnabled       bool
		vowifiDisabled      bool
		intentUninitialized bool
		providerUnavailable bool
	)
	for _, name := range []string{operations.VoWiFiCall, operations.VoWiFiSMS} {
		readiness, ok := ops[name]
		if !ok {
			continue
		}
		for _, fact := range readiness.Facts {
			if !fact.Fresh {
				continue
			}
			switch fact.Layer {
			case state.LayerVoWiFiIntent:
				if fact.Available || fact.Code == "vowifi_enabled" {
					vowifiEnabled = true
				} else if fact.Code == "vowifi_disabled" {
					vowifiDisabled = true
				} else if fact.Code == "runtime_intent_uninitialized" {
					intentUninitialized = true
				}
			case state.LayerAdmission:
				if !fact.Available {
					switch fact.Code {
					case "vowifi_disabled":
						vowifiDisabled = true
					case "runtime_intent_uninitialized":
						intentUninitialized = true
					case "provider_unavailable":
						providerUnavailable = true
					}
				}
			case state.LayerEngineProcess:
				if !fact.Available && fact.Code == "provider_unavailable" {
					providerUnavailable = true
				}
			}
		}
	}
	if vowifiEnabled {
		return "", false
	}
	if vowifiDisabled {
		return "disabled", true
	}
	if intentUninitialized || providerUnavailable {
		return "stopped", true
	}
	return "", false
}

func mobileDigest(data mobileData) ([32]byte, error) {
	// Health confirmations refresh receipt clocks without changing readiness.
	// Compare a copy: freshness and identity remain significant, while snapshots
	// still carry the original timestamps and shared cached facts stay untouched.
	data.Lines = slices.Clone(data.Lines)
	for i := range data.Lines {
		line := &data.Lines[i]
		line.Operations = maps.Clone(line.Operations)
		for name, readiness := range line.Operations {
			readiness.Facts = slices.Clone(readiness.Facts)
			for j := range readiness.Facts {
				readiness.Facts[j].ReceivedAt = time.Time{}
				readiness.Facts[j].ExpiresAt = time.Time{}
			}
			line.Operations[name] = readiness
		}
	}
	raw, err := json.Marshal(data)
	return sha256.Sum256(raw), err
}

// Mobile events avoid sending the large desktop snapshot every three seconds.
// Server-side reads use existing facts. Unchanged clients get a 30s heartbeat;
// changed call/SMS observations are delivered on the existing 3s cadence.
func (s *Server) mobileState(response http.ResponseWriter, request *http.Request) {
	subject, initialPC, err := s.resolveBrowserPrincipal(request.Context(), request)
	if err != nil || strings.TrimSpace(subject) == "" {
		writeJSON(response, http.StatusUnauthorized, map[string]string{"code": "authentication_required"})
		return
	}
	socket, err := websocket.Accept(response, request, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer socket.CloseNow()
	s.mobileWSClients.Add(1)
	defer s.mobileWSClients.Add(-1)
	ctx := socket.CloseRead(request.Context())
	wakeCh, unsubscribe := s.subscribeWSS()
	defer unsubscribe()
	ticker := time.NewTicker(s.browserEvery)
	defer ticker.Stop()
	var previous [32]byte
	var sent time.Time
	sequence := uint64(0)
	for {
		current, currentPC, err := s.resolveBrowserPrincipal(ctx, request)
		if err != nil || current != subject || currentPC.PrincipalID != initialPC.PrincipalID {
			_ = socket.Close(browserAuthClose, "session expired")
			return
		}
		data := s.projectMobileSnapshot(ctx, currentPC)
		digest, err := mobileDigest(data)
		if err != nil {
			return
		}
		changed := sequence == 0 || digest != previous
		if changed || time.Since(sent) >= 30*time.Second {
			sequence++
			message := mobileEnvelope{Type: "mobile.heartbeat", SchemaVersion: 1, Sequence: sequence, At: s.now().UTC()}
			if changed {
				message.Type = "mobile.snapshot"
				message.Data = &data
			}
			writeCtx, cancel := context.WithTimeout(ctx, browserWriteTimeout)
			err := wsjson.Write(writeCtx, socket, message)
			cancel()
			if err != nil {
				return
			}
			previous, sent = digest, time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wakeCh:
		}
	}
}
