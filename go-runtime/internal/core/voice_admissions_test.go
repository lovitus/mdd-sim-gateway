package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/signaling"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type admissionTestAuth struct{}

func (admissionTestAuth) VerifyBrowserSession(_ context.Context, r *http.Request) (string, error) {
	sub := strings.TrimSpace(r.Header.Get("X-Test-Principal"))
	if sub == "" {
		return "owner", nil
	}
	return sub, nil
}

func (admissionTestAuth) AuthorizeBrowserMutation(r *http.Request) (string, error) {
	return (admissionTestAuth{}).VerifyBrowserSession(r.Context(), r)
}

type mockHostedVoiceAgent struct {
	mu       sync.Mutex
	presence agentlink.HostedLinePresence
	brokerWS string
	token    string
	actions  []agentlink.TelephonyAction
}

func (m *mockHostedVoiceAgent) ResolveHostedLine(lineID, cardID string) (agentlink.HostedLinePresence, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.presence.LineID != lineID || m.presence.CardID != cardID {
		return agentlink.HostedLinePresence{}, agentlink.ErrAgentOffline
	}
	return m.presence, nil
}

func (m *mockHostedVoiceAgent) ExecuteHostedTelephony(_ context.Context, agentID, procGen string, req agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error) {
	m.mu.Lock()
	m.actions = append(m.actions, req.Action)
	brokerWS := m.brokerWS
	token := m.token
	m.mu.Unlock()

	resp := agentlink.TelephonyResponse{
		SchemaVersion:  agentlink.SchemaVersion,
		RequestID:      "req-adm",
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
	case agentlink.TelephonyPrepareMedia:
		go func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hdr := make(http.Header)
			hdr.Set("Authorization", "Bearer "+token)
			hdr.Set("X-MDD-Agent-ID", agentID)
			hdr.Set("X-MDD-Agent-Generation", procGen)
			hdr.Set("X-MDD-Media-Session", req.MediaSessionID)
			hdr.Set("X-MDD-Media-Token", req.MediaToken)
			conn, _, err := websocket.Dial(ctx, brokerWS, &websocket.DialOptions{
				HTTPHeader:      hdr,
				CompressionMode: websocket.CompressionDisabled,
			})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			if mt, _, err := conn.Read(ctx); err != nil || mt != websocket.MessageText {
				return
			}
			for {
				mt, frame, err := conn.Read(ctx)
				if err != nil {
					return
				}
				if mt == websocket.MessageBinary && len(frame) == hostedmedia.PCMFrameBytes {
					_ = conn.Write(ctx, websocket.MessageBinary, frame)
				}
			}
		}()
		resp.CallPhase = "preparing"
	case agentlink.TelephonyDial:
		exp := time.Now().UTC().Add(15 * time.Second)
		resp.CallPhase = "dialing"
		resp.LeaseExpiresAt = &exp
		resp.DialResult = &telephony.DialResult{
			OperationID:    telephony.OperationID(req.OperationID),
			CallID:         telephony.CallID(req.CallID),
			MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
			Code:           telephony.DialOutcomeAdmitted,
			Capabilities:   &telephony.VoiceCapabilities{DownlinkReady: true, UplinkReady: true},
		}
	case agentlink.TelephonyDTMF:
		resp.CallPhase = "active"
	case agentlink.TelephonyHangup:
		resp.CallPhase = "ended"
	case agentlink.TelephonyStopMedia:
		resp.CallPhase = "stopped"
	}
	return resp, nil
}

func (m *mockHostedVoiceAgent) LiveCardClaimsAt(_ time.Time) map[string]agentlink.CardClaimSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.presence
	return map[string]agentlink.CardClaimSummary{
		p.CardID: {
			CardID:       p.CardID,
			HostedClaims: []agentlink.HostedLinePresence{p},
			HostedOnly:   true,
			ActiveHosted: &p,
		},
	}
}

func (m *mockHostedVoiceAgent) Statuses() []agentlink.ConnectionStatus { return nil }
func (m *mockHostedVoiceAgent) Status(string) (agentlink.ConnectionStatus, bool) {
	return agentlink.ConnectionStatus{}, false
}

func TestVoiceRoutesProjectionAndUnifiedCallAdmissionsFacade(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	replay, err := events.NewReplay(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.json"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })

	messages, err := providermessages.OpenStore(filepath.Join(dir, "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })

	calls, err := callhistory.Open(filepath.Join(dir, "calls.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = calls.Close() })

	hostedCard := "1234567890123456789"
	hostedLineID := "hosted-" + hostedCard
	if _, _, err := catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       hostedCard,
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
		DisplayName:  "Desk VoWiFi",
	}); err != nil {
		t.Fatal(err)
	}

	coreCard := "9876543210987654321"
	if _, err := catalog.Put(linecatalog.Line{
		SchemaVersion: linecatalog.SchemaVersion,
		ID:            "core-line-1",
		Name:          "Core SIM",
		CardID:        coreCard,
		Enabled:       true,
		SIM:           linecatalog.SIMConfig{IMSI: "234100000000001", MCC: "234", MNC: "10"},
	}); err != nil {
		t.Fatal(err)
	}

	token := strings.Repeat("k", 32)
	broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(_ context.Context, _ string) (string, error) {
		return token, nil
	}), nowFn, 32)
	if err != nil {
		t.Fatal(err)
	}

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "agent-win-1",
		ProcessGeneration:         "proc-1",
		RuntimeID:                 "rt-1",
		RuntimeGeneration:         "rg-1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      2,
		CardID:                    hostedCard,
		PublicationRevision:       3,
	}
	mockAgent := &mockHostedVoiceAgent{
		presence: agentlink.HostedLinePresence{
			AgentID:           "agent-win-1",
			ProcessGeneration: "proc-1",
			ConnectionEpoch:   1,
			LineID:            hostedLineID,
			CardID:            hostedCard,
			ProviderKind:      string(telephony.ProviderWindowsLocalVoWiFi),
			HostLabel:         "Win-Desk",
			PresenceState:     "ready",
			SMSReady:          true,
			VoiceReady:        true,
			Fence:             fence,
		},
		token: token,
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sigSvc, err := signaling.New(signaling.Config{
		Auth:                     admissionTestAuth{},
		AllowLoopbackHTTPForTest: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	hostedSvc, err := hostedmedia.New(hostedmedia.Config{
		Context:       ctx,
		Auth:          admissionTestAuth{},
		Catalog:       catalog,
		Agents:        mockAgent,
		Broker:        broker,
		Calls:         calls,
		Signaling:     sigSvc,
		Now:           nowFn,
		WatchdogEvery: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hostedSvc.Close() })

	// Wire HostedCoordinator call event forwarding -> hostedmedia.Service.
	coord := NewHostedCoordinator(mockAgent, catalog, messages, nowFn)
	coord.SetCallEventObserver(hostedSvc)

	// Stub legacy VoWiFi lease & control handlers to prove core_vowifi delegation works without duplicating owners.
	var vowifiCalls []string
	stubMediaLeases := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writeJSON(w, http.StatusCreated, map[string]any{
				"session_id": "vowifi-sess-1",
				"ws_path":    "/api/browser-media/vowifi-sess-1/ws",
				"expires_at": now.Add(time.Hour),
			})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	stubVoWiFiControl := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vowifiCalls = append(vowifiCalls, r.PathValue("operation"))
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})

	var cellularCalls []string
	stubCellularMedia := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/cellular/media/leases" {
			if r.Method == http.MethodPost {
				writeJSON(w, http.StatusCreated, map[string]any{
					"session_id": "cell-sess-1",
					"ws_path":    "/api/cellular-browser-media/cell-sess-1/ws",
					"expires_at": now.Add(2 * time.Minute),
				})
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		cellularCalls = append(cellularCalls, r.PathValue("operation"))
		writeJSON(w, http.StatusOK, map[string]any{"code": "ok"})
	})

	admissionsHandler, err := NewCallAdmissionsHandler(CallAdmissionsConfig{
		Auth:          admissionTestAuth{},
		Catalog:       catalog,
		Hosted:        hostedSvc,
		MediaLeases:   stubMediaLeases,
		VoWiFiControl: stubVoWiFiControl,
		CellularMedia: stubCellularMedia,
		Now:           nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := NewServer(replay, nowFn,
		WithBrowserControl(admissionTestAuth{}),
		WithLineCatalog(catalog, nil),
		WithAgentFacts(mockAgent),
		WithAgentMedia(broker),
		WithHostedMedia(hostedSvc),
		WithCallAdmissions(admissionsHandler),
		WithSignaling(sigSvc),
		WithMediaLeases(stubMediaLeases),
		WithVoWiFiControl(stubVoWiFiControl),
	)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	mockAgent.brokerWS = "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/media/ws"

	// 1. Incoming call event via HostedCoordinator -> reflected in BOTH BrowserSnapshot & mobileData!
	disp := coord.AcceptTelephonyEvent(context.Background(), agentlink.AgentEventContext{
		AgentID: "agent-win-1", ProcessGeneration: "proc-1", ConnectionEpoch: 1,
	}, agentlink.TelephonyEvent{
		SchemaVersion:   agentlink.SchemaVersion,
		OriginEventID:   "evt-core-in-1",
		Kind:            agentlink.TelephonyEventIncomingCall,
		LineID:          hostedLineID,
		CardID:          hostedCard,
		ProviderKind:    string(telephony.ProviderWindowsLocalVoWiFi),
		Fence:           fence,
		ObservedAt:      now,
		CallID:          "hcall-in-1",
		IncomingEventID: "inc-core-1",
		Caller:          "+10005550199",
		CallState:       "ringing_in",
	})
	if !disp.Accepted {
		t.Fatalf("HostedCoordinator.AcceptTelephonyEvent(incoming_call) = %+v", disp)
	}

	bsnap, err := srv.buildBrowserSnapshot()
	if err != nil {
		t.Fatalf("buildBrowserSnapshot() = %v", err)
	}
	msnap := srv.readMobileSnapshot(context.Background())

	if len(bsnap.HostedCalls) != 1 || bsnap.HostedCalls[0].IncomingEventID != "inc-core-1" {
		t.Fatalf("BrowserSnapshot.HostedCalls = %+v, want inc-core-1", bsnap.HostedCalls)
	}
	if len(msnap.HostedCalls) != 1 || msnap.HostedCalls[0].IncomingEventID != "inc-core-1" {
		t.Fatalf("mobileData.HostedCalls = %+v, want inc-core-1", msnap.HostedCalls)
	}
	if len(bsnap.VoiceRoutes) < 2 || len(msnap.VoiceRoutes) != len(bsnap.VoiceRoutes) {
		t.Fatalf("voice_routes mismatch: browser=%d mobile=%d", len(bsnap.VoiceRoutes), len(msnap.VoiceRoutes))
	}
	var sawHosted, sawCoreVoWiFi bool
	for _, vr := range bsnap.VoiceRoutes {
		if vr.AdmissionURL != "/v1/calls/admissions" || vr.MediaFormat != telephony.PCM8kMono20ms() || !vr.FullDuplexRequired {
			t.Fatalf("invalid voice_route descriptor: %+v", vr)
		}
		if vr.LineID == hostedLineID && vr.ExecutionKind == "agent_hosted" && vr.VoiceReady {
			if vr.SignalingURL != "/v1/signaling/ws" || len(vr.TransportTiers) != 3 {
				t.Fatalf("expected signaling_url + 3 transport tiers on hosted voice_route: %+v", vr)
			}
			sawHosted = true
		}
		if vr.LineID == "core-line-1" && vr.ProviderKind == "core_vowifi" && vr.ExecutionKind == "core_managed" {
			sawCoreVoWiFi = true
		}
	}
	if !sawHosted || !sawCoreVoWiFi {
		t.Fatalf("expected both agent_hosted and core_vowifi in voice_routes: %+v", bsnap.VoiceRoutes)
	}
	// Snapshots MUST remain strictly non-secret (zero signaling_grant, ticket, or credential fields).
	rawSnap, _ := json.Marshal(bsnap)
	for _, secretKey := range []string{"signaling_grant", "initial_ticket", "media_token", "credential"} {
		if strings.Contains(string(rawSnap), secretKey) {
			t.Fatalf("BrowserSnapshot leaked secret key %q", secretKey)
		}
	}

	// 2. Unified /v1/calls/admissions full outbound flow on agent_hosted line!
	postJSON := func(method, path, principal string, body any) (*http.Response, []byte) {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if principal != "" {
			req.Header.Set("X-Test-Principal", principal)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}

	prepHTTP, prepRaw := postJSON(http.MethodPost, "/v1/calls/admissions", "owner", map[string]any{
		"line_id":                     hostedLineID,
		"expected_card_id":            hostedCard,
		"expected_execution_revision": 3,
		"direction":                   "out",
		"callee":                      "+10005550101",
	})
	if prepHTTP.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/calls/admissions = %d %s", prepHTTP.StatusCode, prepRaw)
	}
	var prep hostedmedia.PrepareResult
	if err := json.Unmarshal(prepRaw, &prep); err != nil {
		t.Fatal(err)
	}

	// GET /v1/calls/admissions/{id} succeeds for owner and returns 404 for another principal!
	getHTTP, getRaw := postJSON(http.MethodGet, "/v1/calls/admissions/"+prep.AdmissionID, "owner", nil)
	if getHTTP.StatusCode != http.StatusOK || strings.Contains(string(getRaw), prep.InitialTicket) {
		t.Fatalf("GET admission = %d (leaked ticket=%t): %s", getHTTP.StatusCode, strings.Contains(string(getRaw), prep.InitialTicket), getRaw)
	}
	otherGet, _ := postJSON(http.MethodGet, "/v1/calls/admissions/"+prep.AdmissionID, "other-user", nil)
	if otherGet.StatusCode != http.StatusNotFound {
		t.Fatalf("GET admission by other principal = %d, want 404", otherGet.StatusCode)
	}

	// Connect browser WS, run end-to-end canary via Agent loopback!
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + prep.WSPath
	wsHdr := make(http.Header)
	wsHdr.Set("Origin", ts.URL)
	wsHdr.Set("X-Test-Principal", "owner")
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader:      wsHdr,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("dial hosted media ws: %v", err)
	}
	defer wsConn.CloseNow()

	hello, _ := json.Marshal(map[string]any{
		"type": "browser.media.hello", "version": 1, "session_id": prep.MediaSessionID, "ticket": prep.InitialTicket,
	})
	_ = wsConn.Write(context.Background(), websocket.MessageText, hello)
	var challenge string
	for i := 0; i < 2; i++ {
		_, raw, err := wsConn.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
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
		_ = wsConn.Write(context.Background(), websocket.MessageBinary, tone)
	}
	ev, _ := json.Marshal(map[string]any{
		"type": "browser.media.evidence", "version": 1, "challenge": challenge,
		"capture_callbacks": 4, "playback_callbacks": 4, "played_frames": 4,
	})
	_ = wsConn.Write(context.Background(), websocket.MessageText, ev)
	readyCtx, cancelReady := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelReady()
	for {
		mt, raw, err := wsConn.Read(readyCtx)
		if err != nil {
			t.Fatalf("waiting browser.media.ready: %v", err)
		}
		if mt == websocket.MessageText && strings.Contains(string(raw), `"browser.media.ready"`) {
			break
		}
	}

	// Commit dial via POST /v1/calls/admissions/{id}/commit!
	commitHTTP, commitRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/commit", "owner", map[string]any{
		"action": "dial", "operation_id": "op-adm-dial-1", "owner_lease_id": prep.OwnerLeaseID,
	})
	if commitHTTP.StatusCode != http.StatusOK {
		t.Fatalf("POST commit = %d %s", commitHTTP.StatusCode, commitRaw)
	}

	// Wrong owner_lease_id on POST .../actions MUST return 403 call_owner_lease_mismatch!
	badActHTTP, _ := postJSON(http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/actions", "owner", map[string]any{
		"action": "hangup", "operation_id": "op-bad-h", "owner_lease_id": "wrong-lease",
	})
	if badActHTTP.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong owner_lease_id hangup = %d, want 403", badActHTTP.StatusCode)
	}

	// Valid DTMF + Hangup succeed!
	dtmfHTTP, dtmfRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/actions", "owner", map[string]any{
		"action": "dtmf", "operation_id": "op-dtmf-1", "owner_lease_id": prep.OwnerLeaseID, "dtmf_signal": "9", "dtmf_duration_ms": 100,
	})
	if dtmfHTTP.StatusCode != http.StatusOK {
		t.Fatalf("POST dtmf = %d %s", dtmfHTTP.StatusCode, dtmfRaw)
	}
	hangupHTTP, hangupRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/actions", "owner", map[string]any{
		"action": "hangup", "operation_id": "op-hangup-1", "owner_lease_id": prep.OwnerLeaseID, "reason_code": "user_hangup",
	})
	if hangupHTTP.StatusCode != http.StatusOK {
		t.Fatalf("POST hangup = %d %s", hangupHTTP.StatusCode, hangupRaw)
	}

	// 3. Unified /v1/calls/admissions delegation for core_vowifi (proving zero duplicate owners)!
	corePrepHTTP, corePrepRaw := postJSON(http.MethodPost, "/v1/calls/admissions", "owner", map[string]any{
		"line_id": "core-line-1", "expected_card_id": coreCard, "provider_kind": "core_vowifi",
		"direction": "out", "callee": "+10005550202",
	})
	if corePrepHTTP.StatusCode != http.StatusCreated {
		t.Fatalf("POST core_vowifi admission = %d %s", corePrepHTTP.StatusCode, corePrepRaw)
	}
	var corePrep hostedmedia.PrepareResult
	_ = json.Unmarshal(corePrepRaw, &corePrep)
	if corePrep.WSPath != "/api/browser-media/vowifi-sess-1/ws" || corePrep.ExecutionKind != "core_managed" {
		t.Fatalf("unexpected core_vowifi prep: %+v", corePrep)
	}
	coreCommitHTTP, coreCommitRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+corePrep.AdmissionID+"/commit", "owner", map[string]any{
		"action": "dial", "operation_id": "op-core-dial", "owner_lease_id": corePrep.OwnerLeaseID,
	})
	if coreCommitHTTP.StatusCode != http.StatusOK {
		t.Fatalf("POST core_vowifi commit = %d %s", coreCommitHTTP.StatusCode, coreCommitRaw)
	}
	coreHangupHTTP, coreHangupRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+corePrep.AdmissionID+"/actions", "owner", map[string]any{
		"action": "hangup", "operation_id": "op-core-end", "owner_lease_id": corePrep.OwnerLeaseID,
	})
	if coreHangupHTTP.StatusCode != http.StatusOK {
		t.Fatalf("POST core_vowifi hangup = %d %s", coreHangupHTTP.StatusCode, coreHangupRaw)
	}
	if len(vowifiCalls) != 2 || vowifiCalls[0] != "calls/start" || vowifiCalls[1] != "calls/end" {
		t.Fatalf("vowifiCalls = %v, want [calls/start calls/end]", vowifiCalls)
	}

	// 3b. Unified /v1/calls/admissions delegation for core_cellular!
	cellPrepHTTP, cellPrepRaw := postJSON(http.MethodPost, "/v1/calls/admissions", "owner", map[string]any{
		"line_id": "core-line-1", "expected_card_id": coreCard, "provider_kind": "core_cellular",
		"direction": "out", "callee": "+10005550203",
	})
	if cellPrepHTTP.StatusCode != http.StatusCreated {
		t.Fatalf("POST core_cellular admission = %d %s", cellPrepHTTP.StatusCode, cellPrepRaw)
	}
	var cellPrep hostedmedia.PrepareResult
	_ = json.Unmarshal(cellPrepRaw, &cellPrep)
	if cellPrep.WSPath != "/api/cellular-browser-media/cell-sess-1/ws" || cellPrep.ProviderKind != "core_cellular" {
		t.Fatalf("unexpected core_cellular prep: %+v", cellPrep)
	}
	cellCommitHTTP, cellCommitRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+cellPrep.AdmissionID+"/commit", "owner", map[string]any{
		"action": "dial", "operation_id": "op-cell-dial", "owner_lease_id": cellPrep.OwnerLeaseID,
	})
	if cellCommitHTTP.StatusCode != http.StatusOK {
		t.Fatalf("POST core_cellular commit = %d %s", cellCommitHTTP.StatusCode, cellCommitRaw)
	}
	cellDtmfHTTP, cellDtmfRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+cellPrep.AdmissionID+"/actions", "owner", map[string]any{
		"action": "dtmf", "operation_id": "op-cell-dtmf", "owner_lease_id": cellPrep.OwnerLeaseID, "dtmf_signal": "1",
	})
	if cellDtmfHTTP.StatusCode != http.StatusOK || !strings.Contains(string(cellDtmfRaw), `"state":"active"`) {
		t.Fatalf("POST core_cellular dtmf = %d %s", cellDtmfHTTP.StatusCode, cellDtmfRaw)
	}
	cellHangupHTTP, cellHangupRaw := postJSON(http.MethodPost, "/v1/calls/admissions/"+cellPrep.AdmissionID+"/actions", "owner", map[string]any{
		"action": "hangup", "operation_id": "op-cell-hangup", "owner_lease_id": cellPrep.OwnerLeaseID,
	})
	if cellHangupHTTP.StatusCode != http.StatusOK {
		t.Fatalf("POST core_cellular hangup = %d %s", cellHangupHTTP.StatusCode, cellHangupRaw)
	}
	if len(cellularCalls) != 3 || cellularCalls[0] != "start" || cellularCalls[1] != "dtmf" || cellularCalls[2] != "hangup" {
		t.Fatalf("cellularCalls = %v, want [start dtmf hangup]", cellularCalls)
	}

	// 4. DELETE /v1/calls/admissions/{id} releases uncommitted hosted admission cleanly (204).
	uncommittedHTTP, uncommittedRaw := postJSON(http.MethodPost, "/v1/calls/admissions", "owner", map[string]any{
		"line_id": hostedLineID, "expected_card_id": hostedCard, "direction": "out", "callee": "+10005550303",
	})
	if uncommittedHTTP.StatusCode != http.StatusCreated {
		t.Fatalf("uncommitted prep = %d %s", uncommittedHTTP.StatusCode, uncommittedRaw)
	}
	var uncommitted hostedmedia.PrepareResult
	_ = json.Unmarshal(uncommittedRaw, &uncommitted)
	delHTTP, _ := postJSON(http.MethodDelete, "/v1/calls/admissions/"+uncommitted.AdmissionID, "owner", nil)
	if delHTTP.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE uncommitted admission = %d, want 204", delHTTP.StatusCode)
	}
}
