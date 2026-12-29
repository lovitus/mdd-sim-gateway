package core

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/numberpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systembackup"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type phase4Harness struct {
	t           *testing.T
	dir         string
	now         time.Time
	auth        *adminauth.Manager
	access      *accesscontrol.Store
	ledger      *usageledger.Store
	gate        *accesscontrol.PolicyGate
	catalog     *linecatalog.Store
	messages    *providermessages.Store
	calls       *callhistory.Store
	replay      *events.Replay
	eventStore  *events.BoltStore
	agents      *phase4MockAgents
	hostedMedia *hostedmedia.Service
	server      *Server
	httpServer  *httptest.Server
	lineA       linecatalog.Line
	lineB       linecatalog.Line
}

type phase4MockAgents struct {
	mu           sync.Mutex
	statuses     []agentlink.ConnectionStatus
	presence     map[string]agentlink.HostedLinePresence
	claims       map[string]agentlink.CardClaimSummary
	smsCalls     atomic.Int32
	hangupCalls  []string
	brokerWS     string
	agentToken   string
	modemActions atomic.Int32
}

func (m *phase4MockAgents) Statuses() []agentlink.ConnectionStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]agentlink.ConnectionStatus(nil), m.statuses...)
}
func (m *phase4MockAgents) Status(id string) (agentlink.ConnectionStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.statuses {
		if s.AgentID == id {
			return s, true
		}
	}
	return agentlink.ConnectionStatus{}, false
}
func (m *phase4MockAgents) LiveCardClaimsAt(time.Time) map[string]agentlink.CardClaimSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]agentlink.CardClaimSummary, len(m.claims))
	for k, v := range m.claims {
		out[k] = v
	}
	return out
}
func (m *phase4MockAgents) SupportsWebRTCMedia(string, string) bool { return true }
func (m *phase4MockAgents) ResolveHostedLine(lineID, cardID string) (agentlink.HostedLinePresence, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.presence[lineID]
	if !ok || (cardID != "" && p.CardID != cardID) {
		return agentlink.HostedLinePresence{}, agentlink.ErrAgentOffline
	}
	return p, nil
}
func (m *phase4MockAgents) ExecuteHostedTelephony(_ context.Context, agentID, procGen string, req agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error) {
	resp := agentlink.TelephonyResponse{
		SchemaVersion:  agentlink.SchemaVersion,
		RequestID:      "req-test",
		OperationID:    req.OperationID,
		Action:         req.Action,
		LineID:         req.LineID,
		CardID:         req.CardID,
		Fence:          req.Fence,
		CallID:         req.CallID,
		MediaSessionID: req.MediaSessionID,
		Accepted:       true,
	}
	switch req.Action {
	case agentlink.TelephonySendSMS:
		m.smsCalls.Add(1)
		parts := 1
		if len(req.Body) > 160 {
			parts = 2
		}
		resp.SMSResult = &telephony.SMSResult{
			MessageID:      telephony.MessageID("msg-" + req.OperationID),
			PartsSubmitted: parts,
			PartsTotal:     parts,
			DeliveryState:  "submitted",
		}
	case agentlink.TelephonyHangup:
		m.mu.Lock()
		m.hangupCalls = append(m.hangupCalls, req.LineID+":"+req.CallID)
		m.mu.Unlock()
	case agentlink.TelephonyPrepareMedia:
		m.mu.Lock()
		ws := m.brokerWS
		tok := m.agentToken
		m.mu.Unlock()
		if ws != "" {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				hdr := http.Header{}
				hdr.Set("Authorization", "Bearer "+tok)
				hdr.Set("X-MDD-Agent-ID", agentID)
				hdr.Set("X-MDD-Agent-Generation", procGen)
				hdr.Set("X-MDD-Media-Session", req.MediaSessionID)
				hdr.Set("X-MDD-Media-Token", req.MediaToken)
				conn, _, err := websocket.Dial(ctx, ws, &websocket.DialOptions{HTTPHeader: hdr})
				if err != nil {
					return
				}
				defer conn.CloseNow()
				for {
					typ, data, err := conn.Read(ctx)
					if err != nil {
						return
					}
					if typ == websocket.MessageBinary && len(data) == 320 {
						_ = conn.Write(ctx, websocket.MessageBinary, data)
					}
				}
			}()
		}
	case agentlink.TelephonyDial:
		resp.DialResult = &telephony.DialResult{
			Code:        telephony.DialOutcomeAdmitted,
			OperationID: telephony.OperationID(req.OperationID),
			CallID:      telephony.CallID(req.CallID),
		}
	}
	return resp, nil
}
func (m *phase4MockAgents) ResolveModemTargetForCardAction(string, agentlink.ModemAction) (agentlink.ModemTarget, error) {
	return agentlink.ModemTarget{}, agentlink.ErrModemOffline
}
func (m *phase4MockAgents) ExecuteModem(context.Context, string, string, agentlink.ModemRequest) (agentlink.ModemResponse, error) {
	m.modemActions.Add(1)
	return agentlink.ModemResponse{}, nil
}

type authSession struct {
	cookies []*http.Cookie
	csrf    string
}

func (h *phase4Harness) login(username, password string) authSession {
	h.t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", h.httpServer.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("login %s failed: %v", username, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("login %s status=%d body=%s", username, resp.StatusCode, string(raw))
	}
	var payload struct {
		CSRFToken string `json:"csrf"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return authSession{cookies: resp.Cookies(), csrf: payload.CSRFToken}
}

func (h *phase4Harness) doJSON(sess authSession, method, path string, body any) (*http.Response, []byte) {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, h.httpServer.URL+path, reader)
	req.Header.Set("Origin", h.httpServer.URL)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sess.csrf != "" && method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-MDD-CSRF-Token", sess.csrf)
	}
	for _, c := range sess.cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s err=%v", method, path, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, raw
}

func newPhase4Harness(t *testing.T) *phase4Harness {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	authPath := filepath.Join(dir, "auth.json")
	agentToken := strings.Repeat("a", 48)
	rawCred, err := adminauth.MarshalBootstrapCredential("admin", []byte("OwnerPass!2026"), agentToken, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, rawCred, 0o600); err != nil {
		t.Fatal(err)
	}
	authMgr, err := adminauth.NewManager(authPath, false, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	accessStore, err := accesscontrol.Open(filepath.Join(dir, "access-control.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accessStore.Close() })
	if _, err := accessStore.EnsureBootstrapOwner("admin"); err != nil {
		t.Fatal(err)
	}
	authMgr.SetPrincipalDirectory(accessStore)

	ledgerStore, err := usageledger.Open(filepath.Join(dir, "usage-ledger.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledgerStore.Close() })
	policyGate := accesscontrol.NewPolicyGate(accessStore, ledgerStore, func() time.Time { return now })

	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })

	messages, err := providermessages.OpenStore(filepath.Join(dir, "messages.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })

	calls, err := callhistory.Open(filepath.Join(dir, "calls.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = calls.Close() })

	eventStore, err := events.OpenBoltStore(filepath.Join(dir, "events.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eventStore.Close() })
	replay, err := events.NewReplay(time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Provision two lines:
	// - lineA: admin-only hosted line on host-agent-a
	// - lineB: shared hosted line on host-agent-b (eligible for member grant)
	lineA, _, err := catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       "8901260000000000101",
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "host-agent-a",
		DisplayName:  "Admin Private Line",
		MSISDN:       "+14155550001",
	})
	if err != nil {
		t.Fatal(err)
	}
	lineB, _, err := catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       "8901260000000000102",
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "host-agent-b",
		DisplayName:  "Family Shared Line",
		MSISDN:       "+14155550002",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, lid := range []string{lineA.ID, lineB.ID} {
		rec := events.Record{
			ReceivedAt: now, Epoch: 1,
			Event: events.Event{
				SchemaVersion: events.SchemaVersion, EventID: "evt-" + lid, LineID: lid,
				ProducerRole: events.RoleCore, ProducerID: "core-1", Layer: state.LayerIntent,
				Condition: state.ConditionReady, Available: true, Code: "line_enabled",
				Generation: "cfg-1", Sequence: 1, ObservedAt: now,
			},
		}
		if _, err := replay.Apply(rec); err != nil {
			t.Fatal(err)
		}
	}

	fenceA := agentlink.TelephonyExecutionFence{AgentID: "host-agent-a", ProcessGeneration: "gen-a", RuntimeID: "rt-a", RuntimeGeneration: "rgen-a", PublicationRevision: 1}
	fenceB := agentlink.TelephonyExecutionFence{AgentID: "host-agent-b", ProcessGeneration: "gen-b", RuntimeID: "rt-b", RuntimeGeneration: "rgen-b", PublicationRevision: 1}
	presA := agentlink.HostedLinePresence{
		LineID: lineA.ID, CardID: lineA.CardID, AgentID: "host-agent-a", ProcessGeneration: "gen-a", HostLabel: "Desk-A",
		ProviderKind: lineA.ProviderKind, PresenceState: string(hosted.PresenceReady),
		SMSReady: true, VoiceReady: true, MSISDN: lineA.SIM.MSISDN, Fence: fenceA,
	}
	presB := agentlink.HostedLinePresence{
		LineID: lineB.ID, CardID: lineB.CardID, AgentID: "host-agent-b", ProcessGeneration: "gen-b", HostLabel: "Desk-B",
		ProviderKind: lineB.ProviderKind, PresenceState: string(hosted.PresenceReady),
		SMSReady: true, VoiceReady: true, MSISDN: lineB.SIM.MSISDN, Fence: fenceB,
	}
	mockAgents := &phase4MockAgents{
		agentToken: agentToken,
		statuses: []agentlink.ConnectionStatus{
			{AgentID: "host-agent-a", ProcessGeneration: "gen-a", ConnectedAt: now, LastSeen: now, Label: "Desk-A"},
			{AgentID: "host-agent-b", ProcessGeneration: "gen-b", ConnectedAt: now, LastSeen: now, Label: "Desk-B"},
		},
		presence: map[string]agentlink.HostedLinePresence{lineA.ID: presA, lineB.ID: presB},
		claims: map[string]agentlink.CardClaimSummary{
			lineA.CardID: {CardID: lineA.CardID, HostedClaims: []agentlink.HostedLinePresence{presA}, ActiveHosted: &presA},
			lineB.CardID: {CardID: lineB.CardID, HostedClaims: []agentlink.HostedLinePresence{presB}, ActiveHosted: &presB},
		},
	}

	broker, err := agentmedia.NewBroker(authMgr, func() time.Time { return now }, 0)
	if err != nil {
		t.Fatal(err)
	}
	hostedMediaSvc, err := hostedmedia.New(hostedmedia.Config{
		Context: t.Context(), Auth: authMgr, Catalog: catalog, Agents: mockAgents,
		Broker: broker, Calls: calls, PolicyGate: policyGate,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hostedMediaSvc.Close() })

	providers, err := mediaauth.NewProviderDirectoryWithClock(func() time.Time { return now }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	control, err := providercontrol.NewHandler(providers, catalog, nil,
		providercontrol.WithCallRecorder(calls),
		providercontrol.WithPolicyGate(policyGate),
	)
	if err != nil {
		t.Fatal(err)
	}
	coord := NewHostedCoordinator(mockAgents, catalog, messages, func() time.Time { return now })
	coord.SetCallEventObserver(hostedMediaSvc)
	if err := control.BindHostedSMSDispatcher(coord); err != nil {
		t.Fatal(err)
	}

	cellSMSOps, err := cellularmessages.OpenOperationStore(filepath.Join(dir, "cell-sms-ops.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cellSMSOps.Close() })
	cellSMS, err := cellularmessages.New(catalog, mockAgents, messages, cellSMSOps)
	if err != nil {
		t.Fatal(err)
	}
	cellSMS.SetPolicyGate(policyGate)

	msgAPI, err := providermessages.NewPublicHandler(messages)
	if err != nil {
		t.Fatal(err)
	}
	msgAPI.SetAccessResolver(func(r *http.Request) (*providermessages.AccessFilter, bool) {
		pc, ok := adminauth.PrincipalFromContext(r.Context())
		if !ok || pc.IsOwner() {
			return nil, false
		}
		grants, _, active, gErr := accessStore.EffectiveGrants(pc.PrincipalID)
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

	callAPI, err := callhistory.NewHandler(calls)
	if err != nil {
		t.Fatal(err)
	}
	callAPI.SetAccessResolver(func(r *http.Request) (*callhistory.AccessFilter, bool) {
		pc, ok := adminauth.PrincipalFromContext(r.Context())
		if !ok || pc.IsOwner() {
			return nil, false
		}
		grants, _, active, gErr := accessStore.EffectiveGrants(pc.PrincipalID)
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

	accessAPI, err := accesscontrol.NewHandler(accessStore)
	if err != nil {
		t.Fatal(err)
	}
	usageAPI, err := usageledger.NewHandler(ledgerStore, func(principalID string) map[string]usageledger.QuotaLimits {
		out := map[string]usageledger.QuotaLimits{}
		grants, _, active, gErr := accessStore.EffectiveGrants(principalID)
		if gErr != nil || !active {
			return out
		}
		for lid, g := range grants {
			out[lid] = g.UsageQuota
		}
		return out
	}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	authAPI, err := adminauth.NewHandler(authMgr)
	if err != nil {
		t.Fatal(err)
	}
	backupAPI, err := systembackup.NewHandler([]systembackup.Source{
		{Name: "usage-ledger.db", Read: ledgerStore.Backup},
		{Name: "access-control.json", Read: accessStore.BackupRedacted},
	}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	callAdmissions, err := NewCallAdmissionsHandler(CallAdmissionsConfig{
		Auth: authMgr, Catalog: catalog, Hosted: hostedMediaSvc,
		VoWiFiControl: control, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	stubOK := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	srv := NewServer(replay, func() time.Time { return now },
		WithAdminAuth(authAPI),
		WithManagementAuth(authMgr.Middleware),
		WithOwnerManagementAuth(authMgr.OwnerMiddleware),
		WithAccessControl(accessStore, accessAPI),
		WithUsageLedger(ledgerStore, usageAPI),
		WithBrowserControl(authMgr),
		WithAgentFacts(mockAgents),
		WithAgentMedia(broker),
		WithLineCatalog(catalog, stubOK),
		WithLineDiagnostics(eventStore),
		WithIMEIPool(stubOK),
		WithEUICCProfiles(stubOK),
		WithEgressConfig(stubOK, stubOK),
		WithNotifications(stubOK),
		WithSystemBackup(backupAPI),
		WithVoWiFiControl(control),
		WithMessages(messages, msgAPI),
		WithCallHistory(callAPI),
		WithCellularMessages(cellSMS),
		WithHostedMedia(hostedMediaSvc),
		WithCallAdmissions(callAdmissions),
		WithSignaling(stubOK),
	)
	srv.browserEvery = 25 * time.Millisecond

	accessStore.OnRevocation(func(ev accesscontrol.RevocationEvent) {
		if ev.PrincipalDisabled {
			authMgr.RevokePrincipalSessions(ev.PrincipalID)
		}
		if ev.RevokeMedia {
			hostedMediaSvc.RevokePrincipal(ev.PrincipalID, ev.LineID, ev.HangupActiveCalls)
		}
		srv.NotifyStateChanged()
	})

	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	mockAgents.mu.Lock()
	mockAgents.brokerWS = "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/media/ws"
	mockAgents.mu.Unlock()

	return &phase4Harness{
		t: t, dir: dir, now: now, auth: authMgr, access: accessStore, ledger: ledgerStore,
		gate: policyGate, catalog: catalog, messages: messages, calls: calls,
		replay: replay, eventStore: eventStore, agents: mockAgents,
		hostedMedia: hostedMediaSvc, server: srv, httpServer: ts,
		lineA: lineA, lineB: lineB,
	}
}

func (h *phase4Harness) createMember(owner authSession, username, password string) string {
	h.t.Helper()
	resp, raw := h.doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
		"username":     username,
		"display_name": username,
		"role":         "member",
		"password":     password,
	})
	if resp.StatusCode != http.StatusCreated {
		h.t.Fatalf("createMember %s status=%d body=%s", username, resp.StatusCode, string(raw))
	}
	var out struct {
		Principal accesscontrol.Principal `json:"principal"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Principal.ID
}

func (h *phase4Harness) putGrant(owner authSession, principalID, lineID string, caps accesscontrol.LineCapabilities, policy numberpolicy.Policy, quota usageledger.QuotaLimits) uint64 {
	h.t.Helper()
	resp, raw := h.doJSON(owner, http.MethodPut, "/v1/access/grants/"+principalID+"/"+lineID, map[string]any{
		"capabilities":       caps,
		"destination_policy": policy,
		"usage_quota":        quota,
	})
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("putGrant status=%d body=%s", resp.StatusCode, string(raw))
	}
	var out struct {
		GrantRevision uint64 `json:"grant_revision"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.GrantRevision
}

func TestPhase4AuthBackwardCompatAndOwnerRouteMatrix(t *testing.T) {
	h := newPhase4Harness(t)
	owner := h.login("admin", "OwnerPass!2026")

	// Owner /api/auth/status exposes durable role/principal/account/grant_revision.
	resp, raw := h.doJSON(owner, http.MethodGet, "/api/auth/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("owner auth status=%d body=%s", resp.StatusCode, string(raw))
	}
	var ownerStatus map[string]any
	_ = json.Unmarshal(raw, &ownerStatus)
	if ownerStatus["role"] != "owner" || ownerStatus["principal_id"] != "owner" || ownerStatus["account_id"] != "default" {
		t.Fatalf("unexpected owner status: %v", ownerStatus)
	}

	// Create member + grant Line B.
	memberID := h.createMember(owner, "alice", "AlicePass!2026")
	h.putGrant(owner, memberID, h.lineB.ID, accesscontrol.LineCapabilities{
		ViewAvailability: true, DialOutbound: true, SendSMS: true,
	}, numberpolicy.Policy{AllowedCountries: []string{"US"}}, usageledger.QuotaLimits{})

	member := h.login("alice", "AlicePass!2026")
	resp, raw = h.doJSON(member, http.MethodGet, "/api/auth/status", nil)
	var memberStatus map[string]any
	_ = json.Unmarshal(raw, &memberStatus)
	if memberStatus["role"] != "member" || memberStatus["principal_id"] != memberID {
		t.Fatalf("unexpected member status: %v", memberStatus)
	}

	// Member password change revokes ONLY member session, keeping owner session valid!
	resp, raw = h.doJSON(member, http.MethodPost, "/api/auth/password", map[string]string{
		"current_password": "AlicePass!2026",
		"new_password":     "AliceNewPass!2026",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member password change failed: %d %s", resp.StatusCode, string(raw))
	}
	// Owner session MUST remain authenticated!
	resp, raw = h.doJSON(owner, http.MethodGet, "/api/auth/status", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"authenticated":true`) {
		t.Fatalf("owner session was unexpectedly invalidated by member password change: %s", string(raw))
	}
	member = h.login("alice", "AliceNewPass!2026")

	// Complete fail-closed owner-only route matrix check.
	ownerRoutes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/auth/agent-credentials", nil},
		{http.MethodGet, "/metrics", nil},
		{http.MethodGet, "/v1/openapi.json", nil},
		{http.MethodGet, "/v1/agents", nil},
		{http.MethodGet, "/v1/devices", nil},
		{http.MethodGet, "/v1/catalog/lines", nil},
		{http.MethodGet, "/v1/imei-pool", nil},
		{http.MethodGet, "/v1/euiccs", nil},
		{http.MethodGet, "/v1/egress/config", nil},
		{http.MethodPost, "/v1/system/backups", nil},
		{http.MethodGet, "/v1/notifications/config", nil},
		{http.MethodGet, "/v1/system/runtime", nil},
		{http.MethodGet, "/v1/diagnostics", nil},
		{http.MethodGet, "/v1/access/principals", nil},
		{http.MethodGet, "/v1/usage/ledger", nil},
		{http.MethodDelete, "/v1/messages", map[string]any{"ids": []string{"x"}}},
		{http.MethodDelete, "/v1/calls", map[string]any{"ids": []string{"x"}}},
		{http.MethodGet, "/v1/lines/" + h.lineB.ID + "/vowifi/status", nil},
		{http.MethodPost, "/v1/lines/" + h.lineB.ID + "/vowifi/register", map[string]any{}},
	}
	for _, tc := range ownerRoutes {
		r, b := h.doJSON(member, tc.method, tc.path, tc.body)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("member allowed on owner-only %s %s: status=%d body=%s", tc.method, tc.path, r.StatusCode, string(b))
		}
		var errObj map[string]any
		_ = json.Unmarshal(b, &errObj)
		if errObj["code"] != "owner_required" || errObj["layer"] != "authorization" {
			t.Fatalf("wrong error payload on %s %s: %s", tc.method, tc.path, string(b))
		}
	}
}

func TestPhase4CrossAccountIsolationCacheSplitAnd51SMSAntiStarvation(t *testing.T) {
	h := newPhase4Harness(t)
	owner := h.login("admin", "OwnerPass!2026")
	memberID := h.createMember(owner, "bob", "BobPass!2026")
	h.putGrant(owner, memberID, h.lineB.ID, accesscontrol.LineCapabilities{
		ViewAvailability:   true,
		ReadReceivedSMS:    true,
		ViewHistory:        accesscontrol.HistoryScopeOwnOnly,
		MediaPrivacyPolicy: telephony.MediaPrivacyRelayOnly,
	}, numberpolicy.Policy{AllowedCountries: []string{"US"}}, usageledger.QuotaLimits{})
	member := h.login("bob", "BobPass!2026")

	// Write 1 authorized SMS on Line B FIRST, then 55 newer unauthorized SMS on Line A!
	if _, _, err := h.messages.AcceptHostedEvent("host-agent-b", h.lineB.CardID, providermessages.Event{
		SchemaVersion: providermessages.SchemaVersion, LineID: h.lineB.ID, ProviderID: h.lineB.ProviderKind,
		ProcessGeneration: "gen-b", Kind: providermessages.KindReceived, ObservedAt: h.now,
		MessageID: "auth-msg-1", Sender: "+14155550111", Body: "Authorized Family Message",
		OriginEventID: "orig-b-1", OriginProducerID: "host-agent-b",
	}, h.now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 55; i++ {
		ts := h.now.Add(time.Duration(i+1) * time.Second)
		if _, _, err := h.messages.AcceptHostedEvent("host-agent-a", h.lineA.CardID, providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion, LineID: h.lineA.ID, ProviderID: h.lineA.ProviderKind,
			ProcessGeneration: "gen-a", Kind: providermessages.KindReceived, ObservedAt: ts,
			MessageID: "unauth-msg-" + string(rune('a'+i%26)) + time.Duration(i).String(),
			Sender:    "+14155559999", Body: "Admin Secret Message",
			OriginEventID: "orig-a-" + time.Duration(i).String(), OriginProducerID: "host-agent-a",
		}, ts); err != nil {
			t.Fatal(err)
		}
	}

	// 1. GET /v1/lines returns ONLY Line B, stripped of host_agent_id/fence, relay_only clamping webrtc_direct.
	resp, raw := h.doJSON(member, http.MethodGet, "/v1/lines", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/lines status=%d body=%s", resp.StatusCode, string(raw))
	}
	bodyStr := string(raw)
	if strings.Contains(bodyStr, h.lineA.ID) || strings.Contains(bodyStr, "host-agent-a") || strings.Contains(bodyStr, "host-agent-b") || strings.Contains(bodyStr, "webrtc_direct") {
		t.Fatalf("member /v1/lines leaked ungranted line, host agent ID, or webrtc_direct under relay_only: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, h.lineB.ID) || !strings.Contains(bodyStr, `"projection":"communication"`) {
		t.Fatalf("member /v1/lines missing granted line or communication projection: %s", bodyStr)
	}

	// 2. Direct lookup of ungranted Line A returns 403 grant_revoked.
	for _, p := range []string{"/v1/lines/" + h.lineA.ID, "/v1/lines/" + h.lineA.ID + "/availability"} {
		r, b := h.doJSON(member, http.MethodGet, p, nil)
		if r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"grant_revoked"`) {
			t.Fatalf("ungranted %s status=%d body=%s", p, r.StatusCode, string(b))
		}
	}

	// 3. Pre-LIMIT 51-unauthorized-SMS anti-starvation on GET /v1/messages?limit=50.
	resp, raw = h.doJSON(member, http.MethodGet, "/v1/messages?limit=50", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/messages status=%d body=%s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "Authorized Family Message") || strings.Contains(string(raw), "Admin Secret Message") {
		t.Fatalf("51-SMS anti-starvation or isolation failed on /v1/messages: %s", string(raw))
	}

	// 4. Prime owner /v1/mobile/ws first (populating 1s raw cache), then connect member /v1/mobile/ws & /v1/browser/ws!
	dialWS := func(sess authSession, path string) *websocket.Conn {
		hdr := http.Header{}
		hdr.Set("Origin", h.httpServer.URL)
		var cookieParts []string
		for _, c := range sess.cookies {
			cookieParts = append(cookieParts, c.Name+"="+c.Value)
		}
		hdr.Set("Cookie", strings.Join(cookieParts, "; "))
		wsURL := "ws" + strings.TrimPrefix(h.httpServer.URL, "http") + path
		conn, _, err := websocket.Dial(t.Context(), wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatalf("dial %s err=%v", path, err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}

	ownerMobConn := dialWS(owner, "/v1/mobile/ws")
	var ownerMob mobileEnvelope
	if err := wsjson.Read(t.Context(), ownerMobConn, &ownerMob); err != nil {
		t.Fatal(err)
	}
	if ownerMob.Type != "mobile.snapshot" || ownerMob.Data == nil || len(ownerMob.Data.Lines) != 2 {
		t.Fatalf("unexpected owner mobile snapshot: %+v", ownerMob)
	}

	memberMobConn := dialWS(member, "/v1/mobile/ws")
	var memberMob mobileEnvelope
	if err := wsjson.Read(t.Context(), memberMobConn, &memberMob); err != nil {
		t.Fatal(err)
	}
	mobRaw, _ := json.Marshal(memberMob)
	if memberMob.Type != "mobile.snapshot" || memberMob.Data == nil || memberMob.Data.Projection != "communication" || !memberMob.Data.Complete {
		t.Fatalf("unexpected member mobile envelope: %s", string(mobRaw))
	}
	if len(memberMob.Data.Lines) != 1 || memberMob.Data.Lines[0].ID != h.lineB.ID || memberMob.Data.Lines[0].HostAgentID != "" || memberMob.Data.Lines[0].AgentID != "" {
		t.Fatalf("member mobile snapshot leaked ungranted line or host agent ID: %s", string(mobRaw))
	}
	if !strings.Contains(string(mobRaw), "Authorized Family Message") || strings.Contains(string(mobRaw), "Admin Secret Message") || strings.Contains(string(mobRaw), "host-agent-") || strings.Contains(string(mobRaw), "webrtc_direct") {
		t.Fatalf("member mobile snapshot failed anti-starvation or isolation: %s", string(mobRaw))
	}

	memberBrowserConn := dialWS(member, "/v1/browser/ws")
	var memberSnap BrowserSnapshot
	if err := wsjson.Read(t.Context(), memberBrowserConn, &memberSnap); err != nil {
		t.Fatal(err)
	}
	snapRaw, _ := json.Marshal(memberSnap)
	if memberSnap.Type != "browser.snapshot" || memberSnap.Projection != "communication" || !memberSnap.Complete || len(memberSnap.Agents) != 0 || len(memberSnap.Devices) != 0 || len(memberSnap.Catalog.Lines) != 0 {
		t.Fatalf("member browser snapshot leaked admin inventory: %s", string(snapRaw))
	}
	if !strings.Contains(string(snapRaw), "Authorized Family Message") || strings.Contains(string(snapRaw), "Admin Secret Message") || strings.Contains(string(snapRaw), h.lineA.ID) || strings.Contains(string(snapRaw), "host-agent-") {
		t.Fatalf("member browser snapshot failed isolation/anti-starvation: %s", string(snapRaw))
	}
}

func TestPhase4SendSMSWithoutReadReceivedSMSProtectsOTP(t *testing.T) {
	h := newPhase4Harness(t)
	owner := h.login("admin", "OwnerPass!2026")
	memberID := h.createMember(owner, "carol", "CarolPass!2026")
	// send_sms=true, read_received_sms=false!
	h.putGrant(owner, memberID, h.lineB.ID, accesscontrol.LineCapabilities{
		ViewAvailability: true,
		SendSMS:          true,
		ReadReceivedSMS:  false,
		ViewHistory:      accesscontrol.HistoryScopeOwnOnly,
	}, numberpolicy.Policy{AllowedCountries: []string{"US"}}, usageledger.QuotaLimits{})
	member := h.login("carol", "CarolPass!2026")

	// Inbound OTP arrives on Line B.
	if _, _, err := h.messages.AcceptHostedEvent("host-agent-b", h.lineB.CardID, providermessages.Event{
		SchemaVersion: providermessages.SchemaVersion, LineID: h.lineB.ID, ProviderID: h.lineB.ProviderKind,
		ProcessGeneration: "gen-b", Kind: providermessages.KindReceived, ObservedAt: h.now,
		MessageID: "otp-msg-1", Sender: "+14155550199", Body: "Your secret OTP is 884291",
		OriginEventID: "orig-otp-1", OriginProducerID: "host-agent-b",
	}, h.now); err != nil {
		t.Fatal(err)
	}

	// Member sends outbound SMS -> allowed, stamps carol's real PrincipalID!
	resp, raw := h.doJSON(member, http.MethodPost, "/v1/lines/"+h.lineB.ID+"/vowifi/messages/send", map[string]any{
		"recipient":        "+14155550101",
		"body":             "Hi from Carol",
		"expected_card_id": h.lineB.CardID,
		"operation_id":     "op-carol-sms-1",
		"message_id":       "msg-carol-1",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member send_sms failed: %d %s", resp.StatusCode, string(raw))
	}

	// Member checks /v1/messages & /v1/messages/conversations?all=true -> ZERO OTP leak, sees own outbound!
	for _, p := range []string{"/v1/messages?limit=50", "/v1/messages/conversations?all=true"} {
		r, b := h.doJSON(member, http.MethodGet, p, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", p, r.StatusCode, string(b))
		}
		if strings.Contains(string(b), "884291") || strings.Contains(string(b), "otp-msg-1") {
			t.Fatalf("OTP leaked on %s: %s", p, string(b))
		}
		if !strings.Contains(string(b), "Hi from Carol") {
			t.Fatalf("own submitted SMS missing on %s: %s", p, string(b))
		}
	}

	// Verify cellular live SMS read is also blocked when read_received_sms=false (even for a core-managed line).
	coreLine, err := h.catalog.Put(linecatalog.Line{
		ID: "core-cell-1", Name: "Core Cell", CardID: "8901260000000000999", Enabled: true,
		SIM: linecatalog.SIMConfig{IMSI: "310260000000001", MCC: "310", MNC: "260"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.putGrant(owner, memberID, coreLine.ID, accesscontrol.LineCapabilities{
		ViewAvailability: true, SendSMS: true, ReadReceivedSMS: false,
	}, numberpolicy.Policy{AllowedCountries: []string{"US"}}, usageledger.QuotaLimits{})
	r, b := h.doJSON(member, http.MethodGet, "/v1/lines/"+coreLine.ID+"/cellular/messages", nil)
	if r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"grant_revoked"`) || h.agents.modemActions.Load() != 0 {
		t.Fatalf("cellular GET SMS without read_received_sms was not blocked fail-closed: status=%d body=%s modemCalls=%d", r.StatusCode, string(b), h.agents.modemActions.Load())
	}
}

func TestPhase4NumberPolicyQuotaIdempotencyDeleteImmunityBackupAndL1(t *testing.T) {
	h := newPhase4Harness(t)
	owner := h.login("admin", "OwnerPass!2026")
	memberID := h.createMember(owner, "dave", "DavePass!2026")
	maxParts := int64(2)
	maxCallMin := int64(10)
	h.putGrant(owner, memberID, h.lineB.ID, accesscontrol.LineCapabilities{
		ViewAvailability: true, DialOutbound: true, SendSMS: true, ReadReceivedSMS: true,
	}, numberpolicy.Policy{
		AllowedCountries: []string{"US"},
		AllowPremiumRate: false,
		AllowShortCodes:  false,
		AllowMMI:         false,
		AllowEmergency:   false,
	}, usageledger.QuotaLimits{
		Window:         usageledger.WindowMonthly,
		MaxSMSParts:    &maxParts,
		MaxCallMinutes: &maxCallMin,
	})
	member := h.login("dave", "DavePass!2026")

	// 1. NANP/MMI/short-code/premium/ambiguous rejections -> 403 destination_rejected, ZERO upstream dispatch!
	blockedDestinations := []string{
		"+14165550199", // Canada (NANP NPA 416 != US)
		"+18765550199", // Jamaica (NANP NPA 876 != US)
		"+19005550199", // NANP premium 900
		"*#06#",        // MMI
		"10086",        // short code
		"911",          // emergency
		"0123456",      // ambiguous non-E.164
	}
	for i, dest := range blockedDestinations {
		r, b := h.doJSON(member, http.MethodPost, "/v1/lines/"+h.lineB.ID+"/vowifi/messages/send", map[string]any{
			"recipient":        dest,
			"body":             "blocked test",
			"expected_card_id": h.lineB.CardID,
			"operation_id":     "op-blocked-" + time.Duration(i).String(),
			"message_id":       "msg-blocked-" + time.Duration(i).String(),
		})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("destination %q expected 403, got %d body=%s", dest, r.StatusCode, string(b))
		}
		var errObj map[string]any
		_ = json.Unmarshal(b, &errObj)
		if errObj["code"] != "destination_rejected" || errObj["dispatched"] != false || errObj["dispatch_state"] != "not_dispatched" || errObj["layer"] != "number_policy" {
			t.Fatalf("unexpected destination_rejected payload for %q: %s", dest, string(b))
		}
	}
	if h.agents.smsCalls.Load() != 0 {
		t.Fatalf("blocked destinations dispatched %d upstream SMS calls!", h.agents.smsCalls.Load())
	}

	// 2. Allowed US destination succeeds; replaying SAME operation_id is idempotent (1 ledger entry, 1 dispatch).
	for attempt := 0; attempt < 2; attempt++ {
		r, b := h.doJSON(member, http.MethodPost, "/v1/lines/"+h.lineB.ID+"/vowifi/messages/send", map[string]any{
			"recipient":        "+14155550101",
			"body":             "US SMS 1",
			"expected_card_id": h.lineB.CardID,
			"operation_id":     "op-us-1",
			"message_id":       "msg-us-1",
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d status=%d body=%s", attempt, r.StatusCode, string(b))
		}
	}
	if h.agents.smsCalls.Load() != 1 {
		t.Fatalf("duplicate operation_id dispatched %d times, want 1", h.agents.smsCalls.Load())
	}

	// 3. Second US SMS uses 1 more part (total 2/2); third exceeds quota -> 403 quota_exceeded with ZERO dispatch!
	r, b := h.doJSON(member, http.MethodPost, "/v1/lines/"+h.lineB.ID+"/vowifi/messages/send", map[string]any{
		"recipient":        "+14155550102",
		"body":             "US SMS 2",
		"expected_card_id": h.lineB.CardID,
		"operation_id":     "op-us-2",
		"message_id":       "msg-us-2",
	})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("2nd US SMS status=%d body=%s", r.StatusCode, string(b))
	}
	r, b = h.doJSON(member, http.MethodPost, "/v1/lines/"+h.lineB.ID+"/vowifi/messages/send", map[string]any{
		"recipient":        "+14155550103",
		"body":             "US SMS 3 over quota",
		"expected_card_id": h.lineB.CardID,
		"operation_id":     "op-us-3",
		"message_id":       "msg-us-3",
	})
	if r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"quota_exceeded"`) || !strings.Contains(string(b), `"dispatched":false`) {
		t.Fatalf("expected 403 quota_exceeded, got %d %s", r.StatusCode, string(b))
	}
	if h.agents.smsCalls.Load() != 2 {
		t.Fatalf("over-quota SMS dispatched upstream: smsCalls=%d", h.agents.smsCalls.Load())
	}

	// 4. Owner clears message & call history -> usage ledger remains 100% intact for BOTH /v1/usage/ledger and /v1/usage/me!
	r, b = h.doJSON(owner, http.MethodDelete, "/v1/messages", map[string]any{"all": true, "line_id": h.lineB.ID})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("owner delete messages status=%d body=%s", r.StatusCode, string(b))
	}
	r, b = h.doJSON(owner, http.MethodGet, "/v1/usage/ledger?principal_id="+memberID, nil)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(b), `"sms_parts_used":2`) {
		t.Fatalf("owner usage ledger lost counts after message delete: %d %s", r.StatusCode, string(b))
	}
	r, b = h.doJSON(member, http.MethodGet, "/v1/usage/me", nil)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(b), `"sms_parts_used":2`) {
		t.Fatalf("member /v1/usage/me lost counts: %d %s", r.StatusCode, string(b))
	}

	// 5. System backup zip contains usage-ledger.db and redacted access-control.json (ZERO password salts/hashes/plaintext).
	r, zipBytes := h.doJSON(owner, http.MethodPost, "/v1/system/backups", nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("backup status=%d body=%s", r.StatusCode, string(zipBytes))
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("invalid backup zip: %v", err)
	}
	var hasLedger, hasAccess bool
	for _, f := range zr.File {
		switch f.Name {
		case "usage-ledger.db":
			hasLedger = true
		case "access-control.json":
			hasAccess = true
			rc, _ := f.Open()
			content, _ := io.ReadAll(rc)
			rc.Close()
			text := string(content)
			if strings.Contains(text, "password_salt") || strings.Contains(text, "password_hash") || strings.Contains(text, "DavePass!2026") || strings.Contains(text, "OwnerPass!2026") {
				t.Fatalf("backup access-control.json leaked password material: %s", text)
			}
		}
	}
	if !hasLedger || !hasAccess {
		t.Fatalf("backup zip missing required files: usage-ledger.db=%t access-control.json=%t", hasLedger, hasAccess)
	}

	// 6. Opus Audit 1 L1 check: commitCoreAdmission rejects action/direction mismatch AND preserves 202 uncertain!
	coreVoWiFiLine, err := h.catalog.Put(linecatalog.Line{
		ID: "core-vowifi-l1", Name: "Core L1", CardID: "8901260000000000888", Enabled: true,
		SIM: linecatalog.SIMConfig{IMSI: "310260000000002", MCC: "310", MNC: "260"},
	})
	if err != nil {
		t.Fatal(err)
	}
	uncertainVoWiFi := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusAccepted, map[string]any{"code": "provider_uncertain", "call_id": "core-call-l1"})
	})
	okLease := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{
			"session_id": "sess-l1", "ws_path": "/api/browser-media/sess-l1/ws",
			"initial_ticket": "tkt-l1", "expires_at": h.now.Add(time.Minute),
		})
	})
	admHandler, err := NewCallAdmissionsHandler(CallAdmissionsConfig{
		Auth: admissionTestAuth{}, Catalog: h.catalog, MediaLeases: okLease,
		VoWiFiControl: uncertainVoWiFi, Now: func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	admTS := httptest.NewServer(admHandler)
	defer admTS.Close()

	prepBody, _ := json.Marshal(map[string]any{
		"line_id": coreVoWiFiLine.ID, "expected_card_id": coreVoWiFiLine.CardID,
		"direction": "out", "callee": "+14155550188",
	})
	prepResp, err := http.Post(admTS.URL+"/v1/calls/admissions", "application/json", bytes.NewReader(prepBody))
	if err != nil || prepResp.StatusCode != http.StatusCreated {
		t.Fatalf("L1 prepare failed: %v %v", prepResp, err)
	}
	var prepOut map[string]any
	_ = json.NewDecoder(prepResp.Body).Decode(&prepOut)
	prepResp.Body.Close()
	admID := prepOut["admission_id"].(string)

	// Mismatched action="answer" on direction="out" -> 400!
	badCommit, _ := json.Marshal(map[string]any{"action": "answer", "operation_id": "op-l1-bad"})
	badResp, _ := http.Post(admTS.URL+"/v1/calls/admissions/"+admID+"/commit", "application/json", bytes.NewReader(badCommit))
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("L1 mismatched action/direction expected 400, got %d", badResp.StatusCode)
	}
	badResp.Body.Close()

	// Matching action="dial" on 202 provider -> preserves HTTP 202 and state="uncertain"!
	okCommit, _ := json.Marshal(map[string]any{"action": "dial", "operation_id": "op-l1-ok", "callee": "+14155550188"})
	okResp, _ := http.Post(admTS.URL+"/v1/calls/admissions/"+admID+"/commit", "application/json", bytes.NewReader(okCommit))
	rawL1, _ := io.ReadAll(okResp.Body)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusAccepted || !strings.Contains(string(rawL1), `"state":"uncertain"`) {
		t.Fatalf("L1 expected 202 state=uncertain, got %d %s", okResp.StatusCode, string(rawL1))
	}
}

func TestPhase4ImmediateRevocationWSRevisionMediaAndOwnCallHangup(t *testing.T) {
	h := newPhase4Harness(t)
	owner := h.login("admin", "OwnerPass!2026")
	memberID := h.createMember(owner, "eve", "EvePass!2026")
	rev1 := h.putGrant(owner, memberID, h.lineB.ID, accesscontrol.LineCapabilities{
		ViewAvailability: true, DialOutbound: true, SendSMS: true,
	}, numberpolicy.Policy{AllowedCountries: []string{"US"}}, usageledger.QuotaLimits{})
	member := h.login("eve", "EvePass!2026")

	// Open BOTH /v1/browser/ws and /v1/mobile/ws for member Eve.
	dialWS := func(sess authSession, path string) *websocket.Conn {
		hdr := http.Header{}
		hdr.Set("Origin", h.httpServer.URL)
		var cookieParts []string
		for _, c := range sess.cookies {
			cookieParts = append(cookieParts, c.Name+"="+c.Value)
		}
		hdr.Set("Cookie", strings.Join(cookieParts, "; "))
		wsURL := "ws" + strings.TrimPrefix(h.httpServer.URL, "http") + path
		conn, _, err := websocket.Dial(t.Context(), wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatalf("dial %s err=%v", path, err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
	browserConn := dialWS(member, "/v1/browser/ws")
	mobileConn := dialWS(member, "/v1/mobile/ws")

	var firstBrowser BrowserSnapshot
	if err := wsjson.Read(t.Context(), browserConn, &firstBrowser); err != nil {
		t.Fatal(err)
	}
	if firstBrowser.GrantRevision != rev1 || len(firstBrowser.HostedLines) != 1 {
		t.Fatalf("unexpected initial member browser snapshot: rev=%d hosted=%d", firstBrowser.GrantRevision, len(firstBrowser.HostedLines))
	}
	var firstMobile mobileEnvelope
	if err := wsjson.Read(t.Context(), mobileConn, &firstMobile); err != nil {
		t.Fatal(err)
	}
	if firstMobile.Type != "mobile.snapshot" || firstMobile.Data == nil || firstMobile.Data.GrantRevision != rev1 || len(firstMobile.Data.Lines) != 1 {
		t.Fatalf("unexpected initial member mobile snapshot: %+v", firstMobile)
	}

	// Start active hosted calls for BOTH owner (on Line A) and member (on Line B).
	startHostedCall := func(sess authSession, line linecatalog.Line, opID string) string {
		r, b := h.doJSON(sess, http.MethodPost, "/v1/calls/admissions", map[string]any{
			"line_id": line.ID, "expected_card_id": line.CardID,
			"expected_execution_revision": 1, "direction": "out", "callee": "+14155550155",
			"preferred_transports": []string{"core_wss"},
		})
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("prepare %s failed: %d %s", line.ID, r.StatusCode, string(b))
		}
		var prep hostedmedia.PrepareResult
		_ = json.Unmarshal(b, &prep)

		// Attach browser WSS and pass full canary handshake so commit succeeds.
		wsURL := "ws" + strings.TrimPrefix(h.httpServer.URL, "http") + prep.WSPath
		hdr := http.Header{"Origin": {h.httpServer.URL}}
		var cp []string
		for _, c := range sess.cookies {
			cp = append(cp, c.Name+"="+c.Value)
		}
		hdr.Set("Cookie", strings.Join(cp, "; "))
		mc, _, err := websocket.Dial(t.Context(), wsURL, &websocket.DialOptions{
			HTTPHeader:      hdr,
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			t.Fatalf("dial media %s err=%v", prep.WSPath, err)
		}
		t.Cleanup(func() { mc.CloseNow() })
		_ = wsjson.Write(t.Context(), mc, map[string]any{
			"type": "browser.media.hello", "version": 1, "session_id": prep.MediaSessionID, "ticket": prep.InitialTicket,
		})
		var challenge string
		for i := 0; i < 2; i++ {
			_, rawMsg, rErr := mc.Read(t.Context())
			if rErr != nil {
				t.Fatalf("media handshake read %s: %v", line.ID, rErr)
			}
			var m map[string]any
			_ = json.Unmarshal(rawMsg, &m)
			if c, ok := m["challenge"].(string); ok && c != "" {
				challenge = c
			}
		}
		tone := make([]byte, hostedmedia.PCMFrameBytes)
		for i := 0; i < hostedmedia.PCMFrameBytes/2; i++ {
			v := int16(12000 * math.Sin(2*math.Pi*1000*float64(i)/8000.0))
			binary.LittleEndian.PutUint16(tone[i*2:], uint16(v))
		}
		for i := 0; i < 6; i++ {
			_ = mc.Write(t.Context(), websocket.MessageBinary, tone)
		}
		_ = wsjson.Write(t.Context(), mc, map[string]any{
			"type": "browser.media.evidence", "version": 1, "challenge": challenge,
			"capture_callbacks": 4, "playback_callbacks": 4, "played_frames": 4,
		})
		readyCtx, cancelReady := context.WithTimeout(t.Context(), 2*time.Second)
		for {
			mt, rawMsg, rErr := mc.Read(readyCtx)
			if rErr != nil {
				cancelReady()
				t.Fatalf("waiting browser.media.ready %s: %v", line.ID, rErr)
			}
			if mt == websocket.MessageText && strings.Contains(string(rawMsg), `"browser.media.ready"`) {
				break
			}
		}
		cancelReady()

		cr, cb := h.doJSON(sess, http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/commit", map[string]any{
			"action": "dial", "operation_id": opID, "owner_lease_id": prep.OwnerLeaseID, "callee": "+14155550155",
		})
		if cr.StatusCode != http.StatusOK {
			t.Fatalf("commit %s failed: %d %s", line.ID, cr.StatusCode, string(cb))
		}
		return prep.CallID
	}

	ownerCallID := startHostedCall(owner, h.lineA, "op-owner-call-1")
	memberCallID := startHostedCall(member, h.lineB, "op-member-call-1")

	// Owner revokes Eve's grant on Line B!
	delResp, delRaw := h.doJSON(owner, http.MethodDelete, "/v1/access/grants/"+memberID+"/"+h.lineB.ID, nil)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke grant failed: %d %s", delResp.StatusCode, string(delRaw))
	}

	// 1. Both WS streams immediately push revisioned snapshots (same frame types!) with Line B removed!
	readCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		var snap BrowserSnapshot
		if err := wsjson.Read(readCtx, browserConn, &snap); err != nil {
			t.Fatalf("waiting for revoked browser.snapshot: %v", err)
		}
		if snap.Type == "browser.snapshot" && snap.GrantRevision > rev1 {
			if len(snap.HostedLines) != 0 {
				t.Fatalf("revoked browser.snapshot still listed line: %+v", snap.HostedLines)
			}
			break
		}
	}
	for {
		var env mobileEnvelope
		if err := wsjson.Read(readCtx, mobileConn, &env); err != nil {
			t.Fatalf("waiting for revoked mobile.snapshot: %v", err)
		}
		if env.Type == "mobile.snapshot" && env.Data != nil && env.Data.GrantRevision > rev1 {
			if len(env.Data.Lines) != 0 {
				t.Fatalf("revoked mobile.snapshot still listed line: %+v", env.Data.Lines)
			}
			break
		}
	}

	// 2. ONLY member's active call on Line B was hung up; owner's active call on Line A stays untouched!
	h.agents.mu.Lock()
	hangups := append([]string(nil), h.agents.hangupCalls...)
	h.agents.mu.Unlock()
	memberHungUp := false
	ownerHungUp := false
	for _, entry := range hangups {
		if entry == h.lineB.ID+":"+memberCallID {
			memberHungUp = true
		}
		if entry == h.lineA.ID+":"+ownerCallID {
			ownerHungUp = true
		}
	}
	if !memberHungUp {
		t.Fatalf("expected revoked member call %s to receive physical hangup, hangups=%v", memberCallID, hangups)
	}
	if ownerHungUp {
		t.Fatalf("owner's active call %s was erroneously hung up on member revocation: %v", ownerCallID, hangups)
	}

	// 3. Subsequent SMS by revoked member fails immediately with 403 grant_revoked.
	r, b := h.doJSON(member, http.MethodPost, "/v1/lines/"+h.lineB.ID+"/vowifi/messages/send", map[string]any{
		"recipient": "+14155550101", "body": "after revoke",
		"expected_card_id": h.lineB.CardID, "operation_id": "op-after-revoke", "message_id": "msg-after-revoke",
	})
	if r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"grant_revoked"`) {
		t.Fatalf("expected 403 grant_revoked after revocation, got %d %s", r.StatusCode, string(b))
	}
}

func TestPhase5CoexistencePhoneLinkInternalSIMAndAndroidLocalVoWiFi(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 12, 30, 0, 0, time.UTC)

	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })
	messages, err := providermessages.OpenStore(filepath.Join(dir, "messages.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })
	replay, err := events.NewReplay(time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	const agentID = "android-pixel-1"
	internalSIM := agentlink.HostedLineFact{
		CardID:        "8901260000000005001",
		ProviderKind:  string(telephony.ProviderPhoneLinkInternalSIM),
		DisplayName:   "Pixel Internal SIM",
		MSISDN:        "+14155555001",
		PresenceState: string(hosted.PresenceReady),
		SMSReady:      true,
		VoiceReady:    false,
		BlockingReason: "capture_audio_output_unavailable",
	}
	usbVoWiFi := agentlink.HostedLineFact{
		CardID:        "8901260000000005002",
		ProviderKind:  string(telephony.ProviderAndroidLocalVoWiFi),
		DisplayName:   "Pixel USB VoWiFi SIM",
		MSISDN:        "+14155555002",
		PresenceState: string(hosted.PresenceReady),
		SMSReady:      true,
		VoiceReady:    true,
	}

	fence1 := agentlink.TelephonyExecutionFence{AgentID: agentID, ProcessGeneration: "gen-px-1", RuntimeID: "phonelink-sub-1", RuntimeGeneration: "subgen-1", PublicationRevision: 1}
	fence2 := agentlink.TelephonyExecutionFence{AgentID: agentID, ProcessGeneration: "gen-px-1", RuntimeID: "vowifi-usb-1", RuntimeGeneration: "vgen-1", PublicationRevision: 1}

	mockAgents := &phase4MockAgents{
		statuses: []agentlink.ConnectionStatus{
			{AgentID: agentID, ProcessGeneration: "gen-px-1", ConnectedAt: now, LastSeen: now, Label: "Pixel 9"},
		},
		presence: map[string]agentlink.HostedLinePresence{},
		claims:   map[string]agentlink.CardClaimSummary{},
	}
	coord := NewHostedCoordinator(mockAgents, catalog, messages, func() time.Time { return now })

	// Accept BOTH phonelink_internal_sim and android_local_vowifi from the SAME Android Agent!
	if ok, code := coord.AcceptHostedLine(agentID, "gen-px-1", internalSIM); !ok {
		t.Fatalf("AcceptHostedLine internalSIM rejected: %s", code)
	}
	if ok, code := coord.AcceptHostedLine(agentID, "gen-px-1", usbVoWiFi); !ok {
		t.Fatalf("AcceptHostedLine usbVoWiFi rejected: %s", code)
	}

	lInternal, found1, err := catalog.FindByCardID(internalSIM.CardID)
	if err != nil || !found1 || lInternal.ProviderKind != string(telephony.ProviderPhoneLinkInternalSIM) {
		t.Fatalf("internal SIM line missing or wrong kind: found=%t line=%+v err=%v", found1, lInternal, err)
	}
	lUSB, found2, err := catalog.FindByCardID(usbVoWiFi.CardID)
	if err != nil || !found2 || lUSB.ProviderKind != string(telephony.ProviderAndroidLocalVoWiFi) {
		t.Fatalf("USB VoWiFi line missing or wrong kind: found=%t line=%+v err=%v", found2, lUSB, err)
	}
	if lInternal.ID == lUSB.ID {
		t.Fatalf("coexisting lines collided on same line ID %s", lInternal.ID)
	}

	pInternal := agentlink.HostedLinePresence{
		LineID: lInternal.ID, CardID: lInternal.CardID, AgentID: agentID, HostLabel: "Pixel 9",
		ProviderKind: lInternal.ProviderKind, PresenceState: string(hosted.PresenceReady),
		SMSReady: true, VoiceReady: false, BlockingReason: "capture_audio_output_unavailable",
		MSISDN: internalSIM.MSISDN, Fence: fence1,
	}
	pUSB := agentlink.HostedLinePresence{
		LineID: lUSB.ID, CardID: lUSB.CardID, AgentID: agentID, HostLabel: "Pixel 9",
		ProviderKind: lUSB.ProviderKind, PresenceState: string(hosted.PresenceReady),
		SMSReady: true, VoiceReady: true, MSISDN: usbVoWiFi.MSISDN, Fence: fence2,
	}
	mockAgents.claims[lInternal.CardID] = agentlink.CardClaimSummary{
		CardID: lInternal.CardID, HostedClaims: []agentlink.HostedLinePresence{pInternal}, ActiveHosted: &pInternal,
	}
	mockAgents.claims[lUSB.CardID] = agentlink.CardClaimSummary{
		CardID: lUSB.CardID, HostedClaims: []agentlink.HostedLinePresence{pUSB}, ActiveHosted: &pUSB,
	}

	srv := NewServer(replay, func() time.Time { return now },
		WithLineCatalog(catalog, nil),
		WithAgentFacts(mockAgents),
	)
	snap, err := srv.buildBrowserSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.HostedLines) != 2 {
		t.Fatalf("expected 2 coexisting hosted lines, got %+v", snap.HostedLines)
	}
	mob := srv.mobileSnapshot(t.Context())
	if len(mob.Lines) != 2 {
		t.Fatalf("expected 2 coexisting mobile lines, got %+v", mob.Lines)
	}
	seenKind := map[string]HostedLineProjection{}
	for _, hl := range snap.HostedLines {
		seenKind[hl.ProviderKind] = hl
	}
	if got := seenKind[string(telephony.ProviderPhoneLinkInternalSIM)]; !got.SMSReady || got.VoiceReady || got.BlockingReason != "capture_audio_output_unavailable" {
		t.Fatalf("unexpected phonelink_internal_sim projection: %+v", got)
	}
	if got := seenKind[string(telephony.ProviderAndroidLocalVoWiFi)]; !got.SMSReady || !got.VoiceReady {
		t.Fatalf("unexpected android_local_vowifi projection: %+v", got)
	}
}
