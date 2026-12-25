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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/operations"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

// mobileStatus is already implemented by providercontrol.Handler. Reads retain
// its live Provider generation and catalog-card fences; no new mutation owner.
type mobileStatus interface {
	Status(context.Context, string) (vowifiipc.Snapshot, error)
}
type mobileLine struct {
	ID              string                         `json:"id"`
	Name            string                         `json:"name"`
	CardID          string                         `json:"card_id"`
	Enabled         bool                           `json:"enabled"`
	PresenceState   string                         `json:"presence_state,omitempty"`
	AgentID         string                         `json:"agent_id,omitempty"`
	PreviousAgentID string                         `json:"previous_agent_id,omitempty"`
	Operations      map[string]state.Readiness     `json:"operations"`
	Incoming        *vowifiipc.PendingIncomingCall `json:"incoming,omitempty"`
	Active          *vowifiipc.ActiveCall          `json:"active,omitempty"`
	IMS             string                         `json:"ims"`
	Failure         string                         `json:"failure,omitempty"`
}
type mobileData struct {
	Lines         []mobileLine                     `json:"lines"`
	CellularCalls []cellularmedia.IncomingCallView `json:"cellular_calls"`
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
	data := s.readMobileSnapshot(ctx)
	if ctx.Err() == nil {
		s.mobileCached, s.mobileAt = data, time.Now()
	}
	return data
}
func (s *Server) readMobileSnapshot(ctx context.Context) mobileData {
	result := mobileData{Lines: []mobileLine{}, CellularCalls: []cellularmedia.IncomingCallView{}, Messages: []providermessages.Record{}}
	ops := map[string]map[string]state.Readiness{}
	for _, line := range s.replay.Projections(s.now().UTC()) {
		ops[line.LineID] = line.Operations
	}
	if s.messages != nil {
		messages, err := s.messages.List("", 50)
		if err != nil {
			result.Incomplete = true
		} else if messages != nil {
			result.Messages = messages
		}
	}
	if s.cellularCalls != nil {
		calls, err := s.cellularCalls.IncomingCalls()
		if err != nil {
			result.Incomplete = true
		} else if calls != nil {
			result.CellularCalls = calls
		}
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
	liveCards := map[string]string{}
	hasLiveTopology := s.agents != nil
	if s.agents != nil {
		for _, st := range s.agents.Statuses() {
			if !isTopologyFresh(st, now) {
				continue
			}
			for _, r := range st.Topology.Readers {
				if r.CardPresent && r.CardID != "" {
					liveCards[r.CardID] = st.AgentID
				}
				for _, slot := range agentlink.ReaderEUICCs(r) {
					for _, p := range slot.EUICC.Profiles {
						if p.State == agentlink.EUICCProfileEnabled && p.ICCID != "" {
							liveCards[p.ICCID] = st.AgentID
						}
					}
				}
			}
			for _, m := range st.Topology.Modems {
				if m.SIM.ICCID != "" && m.SIM.State != "absent" {
					liveCards[m.SIM.ICCID] = st.AgentID
				}
			}
			for _, c := range st.Topology.RawUSBRecoveries {
				if c.State == "capture_reserved" && c.CardID != "" {
					liveCards[c.CardID] = st.AgentID
				}
			}
		}
	}
	for _, line := range catalog.Lines {
		if line.Deleted {
			continue
		}
		var (
			presenceState   string
			agentID         string
			previousAgentID string
		)
		if s.devicePresentation != nil && line.CardID != "" {
			_, isLive := liveCards[line.CardID]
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
			if liveAgent, isLive := liveCards[line.CardID]; isLive {
				presenceState = PresenceActive
				agentID = liveAgent
			} else {
				presenceState = PresenceOffline
			}
		} else if liveAgent, isLive := liveCards[line.CardID]; isLive && liveAgent != "" {
			agentID = liveAgent
		}
		if len(result.Lines) >= 128 {
			result.Incomplete = true
			break
		}
		ims := "unknown"
		if !line.Enabled {
			ims = "disabled"
		} else if presenceState == PresenceOffline {
			ims = "offline"
		}
		result.Lines = append(result.Lines, mobileLine{
			ID: line.ID, Name: line.Name, CardID: line.CardID, Enabled: line.Enabled,
			PresenceState: presenceState, AgentID: agentID, PreviousAgentID: previousAgentID,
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
	subject, err := s.browser.VerifyBrowserSession(request.Context(), request)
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
		current, err := s.browser.VerifyBrowserSession(ctx, request)
		if err != nil || current != subject {
			_ = socket.Close(browserAuthClose, "session expired")
			return
		}
		data := s.mobileSnapshot(ctx)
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
