package core

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/numberpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

type fakeVoWiFiProvider struct {
	mu          sync.Mutex
	lineID      string
	providerID  string
	generation  string
	active      *vowifiipc.ActiveCall
	incoming    *vowifiipc.PendingIncomingCall
	endCalls    atomic.Int32
	dtmfCalls   atomic.Int32
	rejectCalls atomic.Int32
	startCalls  atomic.Int32
}

func (f *fakeVoWiFiProvider) snapshot() vowifiipc.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	ready := vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true}
	return vowifiipc.Snapshot{
		SchemaVersion:       vowifiipc.SchemaVersion,
		LineID:              f.lineID,
		ProviderID:          f.providerID,
		ProcessGeneration:   f.generation,
		Sequence:            1,
		ObservedAt:          time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC),
		Runtime:             vowifiipc.RuntimeStatus{Condition: vowifiipc.RuntimeRunning},
		Tunnel:              ready,
		IMS:                 ready,
		Voice:               ready,
		Messaging:           ready,
		ActiveCall:          f.active,
		PendingIncomingCall: f.incoming,
	}
}

func (f *fakeVoWiFiProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	snap := f.snapshot()
	switch r.URL.Path {
	case "/v1/status":
		writeJSON(w, http.StatusOK, snap)
	case "/v1/calls/start":
		f.startCalls.Add(1)
		var req vowifiipc.StartCallRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.active = &vowifiipc.ActiveCall{CallID: req.CallID, Condition: vowifiipc.CallActive}
		f.mu.Unlock()
		snap = f.snapshot()
		writeJSON(w, http.StatusOK, vowifiipc.CallResult{
			OperationResult: vowifiipc.OperationResult{OperationID: req.OperationID, Accepted: true, Status: snap},
			CallID:          req.CallID,
		})
	case "/v1/calls/end":
		f.endCalls.Add(1)
		var req vowifiipc.EndCallRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		if f.active != nil && f.active.CallID == req.CallID {
			f.active = nil
		}
		f.mu.Unlock()
		snap = f.snapshot()
		writeJSON(w, http.StatusOK, vowifiipc.CallResult{
			OperationResult: vowifiipc.OperationResult{OperationID: req.OperationID, Accepted: true, Status: snap},
			CallID:          req.CallID,
		})
	case "/v1/calls/dtmf":
		f.dtmfCalls.Add(1)
		var req vowifiipc.SendDTMFRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusOK, vowifiipc.CallResult{
			OperationResult: vowifiipc.OperationResult{OperationID: req.OperationID, Accepted: true, Status: snap},
			CallID:          req.CallID,
		})
	case "/v1/calls/incoming/answer":
		var req vowifiipc.AnswerIncomingCallRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		if f.incoming == nil || f.incoming.CallID != req.CallID || f.active != nil {
			f.mu.Unlock()
			writeJSON(w, http.StatusConflict, vowifiipc.OperationError{Kind: vowifiipc.ErrorConflict, Code: "call_already_answered"})
			return
		}
		f.incoming = nil
		f.active = &vowifiipc.ActiveCall{CallID: req.CallID, Condition: vowifiipc.CallActive}
		f.mu.Unlock()
		snap = f.snapshot()
		writeJSON(w, http.StatusOK, vowifiipc.CallResult{
			OperationResult: vowifiipc.OperationResult{OperationID: req.OperationID, Accepted: true, Status: snap},
			CallID:          req.CallID,
		})
	case "/v1/calls/incoming/reject":
		f.rejectCalls.Add(1)
		var req vowifiipc.RejectIncomingCallRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusOK, vowifiipc.CallResult{
			OperationResult: vowifiipc.OperationResult{OperationID: req.OperationID, Accepted: true, Status: snap},
			CallID:          req.CallID,
		})
	default:
		http.NotFound(w, r)
	}
}

func TestAudit2A_H2_L2_L3_CoreVoWiFiCallOwnershipRingOnlyRejectAndFactScrubbing(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	authPath := filepath.Join(dir, "auth.json")
	rawCred, err := adminauth.MarshalBootstrapCredential("admin", []byte("OwnerA2!2026"), strings.Repeat("k", 48), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, rawCred, 0o600); err != nil {
		t.Fatal(err)
	}
	authMgr, err := adminauth.NewManager(authPath, false, nowFn)
	if err != nil {
		t.Fatal(err)
	}
	accessStore, err := accesscontrol.Open(filepath.Join(dir, "access.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accessStore.Close() })
	_, _ = accessStore.EnsureBootstrapOwner("admin")
	authMgr.SetPrincipalDirectory(accessStore)

	ledgerStore, err := usageledger.Open(filepath.Join(dir, "usage.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledgerStore.Close() })
	gate := accesscontrol.NewPolicyGate(accessStore, ledgerStore, nowFn)

	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })
	const lineID = "line-shared-1"
	const cardID = "8901260000000007701"
	if _, err := catalog.Put(linecatalog.Line{
		ID: lineID, Name: "Shared VoWiFi", CardID: cardID, Enabled: true,
		SIM: linecatalog.SIMConfig{IMSI: "310260000000701", MCC: "310", MNC: "260"},
	}); err != nil {
		t.Fatal(err)
	}

	calls, err := callhistory.Open(filepath.Join(dir, "calls.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = calls.Close() })
	callAPI, err := callhistory.NewHandler(calls)
	if err != nil {
		t.Fatal(err)
	}

	fakeProv := &fakeVoWiFiProvider{
		lineID:     lineID,
		providerID: "prov-1",
		generation: "gen-prov-1",
		incoming: &vowifiipc.PendingIncomingCall{
			CallID: "inc-call-ring-1", Caller: "+14155550999", Callee: "+14155550701", ReceivedAt: now,
		},
	}
	provTS := httptest.NewServer(fakeProv)
	t.Cleanup(provTS.Close)

	providers, err := mediaauth.NewProviderDirectoryWithClock(nowFn, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	provToken := strings.Repeat("p", 40)
	if err := providers.Replace(mediaauth.Provider{
		LineID: lineID, ProviderID: "prov-1", Generation: "gen-prov-1", CardID: cardID,
		BaseURL: "ws" + strings.TrimPrefix(provTS.URL, "http"), Token: provToken,
	}); err != nil {
		t.Fatal(err)
	}

	router, err := mediaauth.NewRouter(authMgr, providers, nowFn, 32)
	if err != nil {
		t.Fatal(err)
	}
	leases, err := mediaauth.NewLeaseHandler(router, providers, authMgr, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	leases.SetPolicyGate(gate)
	leases.SetCallActorLookup(func(lid, cid string) (string, string, bool) {
		return calls.ActorForCall(lid, "vowifi", cid)
	})

	control, err := providercontrol.NewHandler(providers, catalog, provTS.Client(),
		providercontrol.WithCallRecorder(calls),
		providercontrol.WithPolicyGate(gate),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Seed replay event with internal ProducerID / Generation / Source / Detail for L2 verification!
	replay, err := events.NewReplay(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replay.Apply(events.Record{
		ReceivedAt: now, Epoch: 1,
		Event: events.Event{
			SchemaVersion: events.SchemaVersion, EventID: "evt-l2-1", LineID: lineID,
			ProducerRole: events.RoleCore, ProducerID: "secret-provider-node-9",
			Layer: state.LayerVoWiFiIntent, Condition: state.ConditionReady, Available: true,
			Code: "vowifi_enabled", Detail: "internal-socket-10.9.8.7",
			Generation: "secret-gen-99", Sequence: 1, ObservedAt: now,
		},
	}); err != nil {
		t.Fatal(err)
	}

	accessAPI, _ := accesscontrol.NewHandler(accessStore)
	authAPI, _ := adminauth.NewHandler(authMgr)
	srv := NewServer(replay, nowFn,
		WithAdminAuth(authAPI),
		WithManagementAuth(authMgr.Middleware),
		WithOwnerManagementAuth(authMgr.OwnerMiddleware),
		WithAccessControl(accessStore, accessAPI),
		WithBrowserControl(authMgr),
		WithLineCatalog(catalog, nil),
		WithCallHistory(callAPI),
		WithMediaLeases(leases),
		WithVoWiFiControl(control),
	)
	srv.browserEvery = 20 * time.Millisecond
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	login := func(user, pass string) authSession {
		b, _ := json.Marshal(map[string]string{"username": user, "password": pass})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("login %s failed: %v %v", user, resp, err)
		}
		var p struct {
			CSRF string `json:"csrf"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&p)
		resp.Body.Close()
		return authSession{cookies: resp.Cookies(), csrf: p.CSRF}
	}
	doJSON := func(sess authSession, method, path string, body any) (*http.Response, []byte) {
		var rdr io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		req.Header.Set("Origin", ts.URL)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if sess.csrf != "" && method != http.MethodGet {
			req.Header.Set("X-MDD-CSRF-Token", sess.csrf)
		}
		for _, ck := range sess.cookies {
			req.AddCookie(ck)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	owner := login("admin", "OwnerA2!2026")
	// Create member with dial_outbound + receive_incoming_ring, WITHOUT answer_incoming!
	_, rawM := doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
		"username": "memberA2", "role": "member", "password": "MemberA2!Pass",
	})
	var created struct{ Principal accesscontrol.Principal }
	_ = json.Unmarshal(rawM, &created)
	_, _ = doJSON(owner, http.MethodPut, "/v1/access/grants/"+created.Principal.ID+"/"+lineID, map[string]any{
		"capabilities": accesscontrol.LineCapabilities{
			ViewAvailability:    true,
			DialOutbound:        true,
			ReceiveIncomingRing: true,
			AnswerIncoming:      false,
		},
		"destination_policy": numberpolicy.Policy{AllowedCountries: []string{"US"}},
	})
	member := login("memberA2", "MemberA2!Pass")

	// Phase A (L3 + ring-only Incoming.CallID scrubbing): pending incoming call on shared line!
	// Ring-only member (receive_incoming_ring=true, answer_incoming=false) CANNOT reject -> 403 grant_revoked!
	rRej, bRej := doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/incoming/reject", map[string]any{
		"operation_id": "op-mem-reject", "call_id": "inc-call-ring-1", "reason_code": "user_reject",
	})
	if rRej.StatusCode != http.StatusForbidden || !strings.Contains(string(bRej), `"grant_revoked"`) || fakeProv.rejectCalls.Load() != 0 {
		t.Fatalf("L3 ring-only member rejected incoming call! status=%d body=%s rejectCalls=%d", rRej.StatusCode, string(bRej), fakeProv.rejectCalls.Load())
	}

	dialWS := func(sess authSession, path string) *websocket.Conn {
		hdr := http.Header{"Origin": {ts.URL}}
		var cp []string
		for _, ck := range sess.cookies {
			cp = append(cp, ck.Name+"="+ck.Value)
		}
		hdr.Set("Cookie", strings.Join(cp, "; "))
		conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http")+path, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}

	// Ring-only member /v1/mobile/ws scrubs actionable Incoming.CallID ("inc-call-ring-1")!
	mRingConn := dialWS(member, "/v1/mobile/ws")
	var mRingMob mobileEnvelope
	if err := wsjson.Read(t.Context(), mRingConn, &mRingMob); err != nil {
		t.Fatal(err)
	}
	ringRaw, _ := json.Marshal(mRingMob)
	if strings.Contains(string(ringRaw), "inc-call-ring-1") {
		t.Fatalf("H2 ring-only member mobile snapshot leaked Incoming.CallID: %s", string(ringRaw))
	}
	_ = mRingConn.Close(websocket.StatusNormalClosure, "done")

	// Phase B (H2 + L2): clear pending incoming call, owner starts active call ("owner-call-1")!
	fakeProv.mu.Lock()
	fakeProv.incoming = nil
	fakeProv.mu.Unlock()
	srv.invalidateMobileCache()

	rStart, bStart := doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/start", map[string]any{
		"operation_id": "op-own-start", "call_id": "owner-call-1", "callee": "+14155550101", "media_buffer_ms": 200, "expected_card_id": cardID,
	})
	if rStart.StatusCode != http.StatusOK {
		t.Fatalf("owner calls/start failed: %d %s", rStart.StatusCode, string(bStart))
	}
	srv.invalidateMobileCache()

	// H2-1: Member CANNOT end owner's active call -> 403 call_owner_mismatch!
	rEnd, bEnd := doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-mem-hijack-end", "call_id": "owner-call-1", "reason_code": "user_hangup",
	})
	if rEnd.StatusCode != http.StatusForbidden || !strings.Contains(string(bEnd), `"call_owner_mismatch"`) || fakeProv.endCalls.Load() != 0 {
		t.Fatalf("H2 member ended owner call! status=%d body=%s endCalls=%d", rEnd.StatusCode, string(bEnd), fakeProv.endCalls.Load())
	}

	// H2-2: Member CANNOT inject DTMF into owner's active call -> 403 call_owner_mismatch!
	rDTMF, bDTMF := doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/dtmf", map[string]any{
		"operation_id": "op-mem-hijack-dtmf", "call_id": "owner-call-1", "signal": "5",
	})
	if rDTMF.StatusCode != http.StatusForbidden || !strings.Contains(string(bDTMF), `"call_owner_mismatch"`) || fakeProv.dtmfCalls.Load() != 0 {
		t.Fatalf("H2 member sent DTMF into owner call! status=%d body=%s dtmfCalls=%d", rDTMF.StatusCode, string(bDTMF), fakeProv.dtmfCalls.Load())
	}

	// H2-3: Member CANNOT issue media lease for owner's active call -> 403 call_owner_mismatch!
	rLease, bLease := doJSON(member, http.MethodPost, "/v1/media/leases", map[string]any{
		"line_id": lineID, "call_id": "owner-call-1",
	})
	if rLease.StatusCode != http.StatusForbidden || !strings.Contains(string(bLease), `"call_owner_mismatch"`) {
		t.Fatalf("H2 member leased media for owner call! status=%d body=%s", rLease.StatusCode, string(bLease))
	}

	// H2-4 & L2: Member /v1/mobile/ws strips owner's Active.CallID and scrubs FactView provenance!
	mMobConn := dialWS(member, "/v1/mobile/ws")
	var mMob mobileEnvelope
	if err := wsjson.Read(t.Context(), mMobConn, &mMob); err != nil {
		t.Fatal(err)
	}
	mobRaw, _ := json.Marshal(mMob)
	if strings.Contains(string(mobRaw), "owner-call-1") || strings.Contains(string(mobRaw), "inc-call-ring-1") {
		t.Fatalf("H2 member mobile snapshot leaked owner Active.CallID or ring-only Incoming.CallID: %s", string(mobRaw))
	}
	for _, secret := range []string{"secret-provider-node-9", "secret-gen-99", "internal-socket-10.9.8.7", "mdd-core"} {
		if strings.Contains(string(mobRaw), secret) {
			t.Fatalf("L2 member mobile snapshot leaked FactView field %q: %s", secret, string(mobRaw))
		}
	}

	// L2: Member GET /v1/lines, GET /v1/lines/{id}, and /v1/browser/ws ALL scrub FactView provenance!
	for _, path := range []string{"/v1/lines", "/v1/lines/" + lineID} {
		r, b := doJSON(member, http.MethodGet, path, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", path, r.StatusCode, string(b))
		}
		for _, secret := range []string{"secret-provider-node-9", "secret-gen-99", "internal-socket-10.9.8.7", "mdd-core"} {
			if strings.Contains(string(b), secret) {
				t.Fatalf("L2 member %s leaked FactView field %q: %s", path, secret, string(b))
			}
		}
	}
	mBrowserConn := dialWS(member, "/v1/browser/ws")
	var mSnap BrowserSnapshot
	if err := wsjson.Read(t.Context(), mBrowserConn, &mSnap); err != nil {
		t.Fatal(err)
	}
	bSnapRaw, _ := json.Marshal(mSnap)
	for _, secret := range []string{"secret-provider-node-9", "secret-gen-99", "internal-socket-10.9.8.7", "mdd-core"} {
		if strings.Contains(string(bSnapRaw), secret) {
			t.Fatalf("L2 member browser snapshot leaked FactView field %q: %s", secret, string(bSnapRaw))
		}
	}

	// Positive H2 check: Member CAN control their OWN call ("member-call-1")!
	// Owner first ends owner-call-1.
	if r, b := doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-own-end", "call_id": "owner-call-1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("owner end own call failed: %d %s", r.StatusCode, string(b))
	}
	if r, b := doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/start", map[string]any{
		"operation_id": "op-mem-own-start", "call_id": "member-call-1", "callee": "+14155550102", "media_buffer_ms": 200, "expected_card_id": cardID,
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("member start own call failed: %d %s", r.StatusCode, string(b))
	}
	if r, b := doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/dtmf", map[string]any{
		"operation_id": "op-mem-own-dtmf", "call_id": "member-call-1", "signal": "5",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("member DTMF on own call failed: %d %s", r.StatusCode, string(b))
	}
	if r, b := doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-mem-own-end", "call_id": "member-call-1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("member end own call failed: %d %s", r.StatusCode, string(b))
	}
}

func TestAudit2A_M3_RemoteEndedCoreVoWiFiCallSettlesBillableSecondsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC)

	accessStore, err := accesscontrol.Open(filepath.Join(dir, "access.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer accessStore.Close()
	_, _ = accessStore.EnsureBootstrapOwner("admin")

	ledgerPath := filepath.Join(dir, "usage.db")
	ledger1, err := usageledger.Open(ledgerPath, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	callsPath := filepath.Join(dir, "calls.db")
	calls1, err := callhistory.Open(callsPath, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	const lineID = "line-m3"
	const cardID = "8901260000000008801"
	p, err := accessStore.CreatePrincipal(accesscontrol.CreatePrincipalRequest{
		Username: "bobm3", Role: accesscontrol.RoleMember, Password: "BobM3!Password",
	})
	if err != nil {
		t.Fatal(err)
	}
	maxMin := int64(2)
	_, _, err = accessStore.UpsertLineGrant(accesscontrol.UpsertLineGrantRequest{
		PrincipalID: p.ID, LineID: lineID,
		Capabilities:      accesscontrol.LineCapabilities{ViewAvailability: true, DialOutbound: true},
		DestinationPolicy: numberpolicy.Policy{AllowedCountries: []string{"US"}},
		UsageQuota:        usageledger.QuotaLimits{Window: usageledger.WindowMonthly, MaxCallMinutes: &maxMin},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: Member starts & connects a Core VoWiFi call at t0.
	pc := adminauth.PrincipalContext{
		AccountID: p.AccountID, PrincipalID: p.ID, Username: p.Username, Role: p.Role, GrantRevision: 2,
	}
	gate1 := accesscontrol.NewPolicyGate(accessStore, ledger1, func() time.Time { return t0 })
	if _, err := gate1.AdmitPaidDispatch(pc, usageledger.KindCall, lineID, cardID, "op-m3-1", "+14155550101", "core_vowifi", "", "", "call-m3-1", 1); err != nil {
		t.Fatalf("initial AdmitPaidDispatch failed: %v", err)
	}
	if err := calls1.Start(lineID, "vowifi", "call-m3-1", "out", "+14155550101", t0); err != nil {
		t.Fatal(err)
	}
	if err := calls1.Active(lineID, "vowifi", "call-m3-1", t0); err != nil {
		t.Fatal(err)
	}
	if err := ledger1.MarkActive("op-m3-1", "call-m3-1", "core_wss", t0); err != nil {
		t.Fatal(err)
	}

	// Step 2: Simulate FULL CORE RESTART (close & reopen both BoltDBs; zero in-memory callOps map!).
	_ = calls1.Close()
	_ = ledger1.Close()

	ledger2, err := usageledger.Open(ledgerPath, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger2.Close()
	calls2, err := callhistory.Open(callsPath, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer calls2.Close()
	calls2.SetOnCallFinished(func(rec callhistory.Record) {
		if rec.EndedAt == nil {
			return
		}
		_, _ = ledger2.SettleCallByCarrierID(rec.LineID, rec.CallID, usageledger.StateCompleted, "", rec.AnsweredAt, rec.EndedAt, *rec.EndedAt)
	})

	// Step 3: Remote party hangs up 125 seconds later (3 billable minutes) WITHOUT any client calls/end!
	// Authoritative provider snapshot reports idle via ObserveVoWiFiSnapshot!
	endedAt := t0.Add(125 * time.Second)
	ready := vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true}
	idleSnap := vowifiipc.Snapshot{
		SchemaVersion:     vowifiipc.SchemaVersion,
		LineID:            lineID,
		ProviderID:        "prov-1",
		ProcessGeneration: "gen-1",
		Sequence:          2,
		ObservedAt:        endedAt,
		Runtime:           vowifiipc.RuntimeStatus{Condition: vowifiipc.RuntimeRunning},
		Tunnel:            ready,
		IMS:               ready,
		Voice:             ready,
		Messaging:         ready,
	}
	if err := calls2.ObserveVoWiFiSnapshot(idleSnap, cardID, endedAt); err != nil {
		t.Fatalf("ObserveVoWiFiSnapshot failed: %v", err)
	}

	// Verify entry settled durably with exact 125 billable seconds (= 3 minutes) and zero reserved leak!
	entry, found, err := ledger2.Get("op-m3-1")
	if err != nil || !found {
		t.Fatalf("ledger Get op-m3-1: found=%t err=%v", found, err)
	}
	if entry.ReservationState != usageledger.ReservationSettled || entry.ReservedUnits != 0 || entry.BillableSeconds != 125 {
		t.Fatalf("M3 remote-ended call not settled accurately: %+v", entry)
	}
	sum, err := ledger2.Summarize(p.ID, lineID, usageledger.WindowMonthly, endedAt)
	if err != nil {
		t.Fatal(err)
	}
	if sum.CallSecondsUsed != 125 || sum.CallMinutesUsed != 3 || sum.CallMinutesReserved != 0 {
		t.Fatalf("M3 unexpected summary after remote hangup: %+v", sum)
	}

	// Step 4: Member's next outbound dial MUST fail with quota_exceeded (used=3 >= limit=2)!
	gate2 := accesscontrol.NewPolicyGate(accessStore, ledger2, func() time.Time { return endedAt.Add(time.Second) })
	_, err = gate2.AdmitPaidDispatch(pc, usageledger.KindCall, lineID, cardID, "op-m3-2", "+14155550102", "core_vowifi", "", "", "call-m3-2", 1)
	if err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("M3 expected quota_exceeded after remote-ended 3-min call, got err=%v", err)
	}
}

func TestAudit2A_H2R1_LosingIncomingAnswerAndDuplicateStartCannotClobberWinner(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 17, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	authPath := filepath.Join(dir, "auth.json")
	rawCred, err := adminauth.MarshalBootstrapCredential("admin", []byte("OwnerR1!2026"), strings.Repeat("r", 48), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, rawCred, 0o600); err != nil {
		t.Fatal(err)
	}
	authMgr, err := adminauth.NewManager(authPath, false, nowFn)
	if err != nil {
		t.Fatal(err)
	}
	accessStore, err := accesscontrol.Open(filepath.Join(dir, "access.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accessStore.Close() })
	_, _ = accessStore.EnsureBootstrapOwner("admin")
	authMgr.SetPrincipalDirectory(accessStore)

	ledgerStore, err := usageledger.Open(filepath.Join(dir, "usage.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledgerStore.Close() })
	gate := accesscontrol.NewPolicyGate(accessStore, ledgerStore, nowFn)

	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })
	const lineID = "line-h2r1"
	const cardID = "8901260000000009901"
	if _, err := catalog.Put(linecatalog.Line{
		ID: lineID, Name: "Shared H2R1", CardID: cardID, Enabled: true,
		SIM: linecatalog.SIMConfig{IMSI: "310260000000901", MCC: "310", MNC: "260"},
	}); err != nil {
		t.Fatal(err)
	}

	calls, err := callhistory.Open(filepath.Join(dir, "calls.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = calls.Close() })
	calls.SetOnCallFinished(func(rec callhistory.Record) {
		if rec.EndedAt == nil {
			return
		}
		termState := usageledger.StateCompleted
		if rec.Status == "failed" || rec.Status == "rejected" || rec.Status == "missed" {
			termState = usageledger.StateUnanswered
		}
		_, _ = ledgerStore.SettleCallByCarrierID(rec.LineID, rec.CallID, termState, "", rec.AnsweredAt, rec.EndedAt, *rec.EndedAt)
	})
	callAPI, err := callhistory.NewHandler(calls)
	if err != nil {
		t.Fatal(err)
	}

	fakeProv := &fakeVoWiFiProvider{
		lineID:     lineID,
		providerID: "prov-r1",
		generation: "gen-r1",
		incoming: &vowifiipc.PendingIncomingCall{
			CallID: "inc-h2r1", Caller: "+14155550991", Callee: "+14155550901", ReceivedAt: now,
		},
	}
	provTS := httptest.NewServer(fakeProv)
	t.Cleanup(provTS.Close)

	providers, err := mediaauth.NewProviderDirectoryWithClock(nowFn, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := providers.Replace(mediaauth.Provider{
		LineID: lineID, ProviderID: "prov-r1", Generation: "gen-r1", CardID: cardID,
		BaseURL: "ws" + strings.TrimPrefix(provTS.URL, "http"), Token: strings.Repeat("z", 40),
	}); err != nil {
		t.Fatal(err)
	}

	control, err := providercontrol.NewHandler(providers, catalog, provTS.Client(),
		providercontrol.WithCallRecorder(calls),
		providercontrol.WithPolicyGate(gate),
	)
	if err != nil {
		t.Fatal(err)
	}

	replay, err := events.NewReplay(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	accessAPI, _ := accesscontrol.NewHandler(accessStore)
	authAPI, _ := adminauth.NewHandler(authMgr)
	srv := NewServer(replay, nowFn,
		WithAdminAuth(authAPI),
		WithManagementAuth(authMgr.Middleware),
		WithOwnerManagementAuth(authMgr.OwnerMiddleware),
		WithAccessControl(accessStore, accessAPI),
		WithLineCatalog(catalog, nil),
		WithCallHistory(callAPI),
		WithVoWiFiControl(control),
	)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	login := func(user, pass string) authSession {
		b, _ := json.Marshal(map[string]string{"username": user, "password": pass})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("login %s failed: %v %v", user, resp, err)
		}
		var p struct {
			CSRF string `json:"csrf"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&p)
		resp.Body.Close()
		return authSession{cookies: resp.Cookies(), csrf: p.CSRF}
	}
	doJSON := func(sess authSession, method, path string, body any) (*http.Response, []byte) {
		var rdr io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		req.Header.Set("Origin", ts.URL)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if sess.csrf != "" && method != http.MethodGet {
			req.Header.Set("X-MDD-CSRF-Token", sess.csrf)
		}
		for _, ck := range sess.cookies {
			req.AddCookie(ck)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	owner := login("admin", "OwnerR1!2026")
	createGrantedMember := func(user, pass string) (string, authSession) {
		_, raw := doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
			"username": user, "role": "member", "password": pass,
		})
		var created struct{ Principal accesscontrol.Principal }
		_ = json.Unmarshal(raw, &created)
		_, _ = doJSON(owner, http.MethodPut, "/v1/access/grants/"+created.Principal.ID+"/"+lineID, map[string]any{
			"capabilities": accesscontrol.LineCapabilities{
				ViewAvailability:    true,
				DialOutbound:        true,
				ReceiveIncomingRing: true,
				AnswerIncoming:      true,
			},
			"destination_policy": numberpolicy.Policy{AllowedCountries: []string{"US"}},
		})
		return created.Principal.ID, login(user, pass)
	}
	memberAID, memberA := createGrantedMember("memberA_r1", "MemberA!R1Pass")
	memberBID, memberB := createGrantedMember("memberB_r1", "MemberB!R1Pass")

	// Seed ringing record as providerfacts/ObserveVoWiFiSnapshot does.
	if err := calls.Start(lineID, "vowifi", "inc-h2r1", "in", "+14155550991", now); err != nil {
		t.Fatal(err)
	}

	// Case 1: Member A wins incoming answer for "inc-h2r1".
	if r, b := doJSON(memberA, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/incoming/answer", map[string]any{
		"operation_id": "op-ans-a", "call_id": "inc-h2r1", "media_buffer_ms": 200,
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("Member A answer failed: %d %s", r.StatusCode, string(b))
	}

	// Member B (losing racer with answer_incoming + dial_outbound) attempts BOTH calls/incoming/answer AND calls/start with "inc-h2r1"!
	if r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/incoming/answer", map[string]any{
		"operation_id": "op-ans-b", "call_id": "inc-h2r1", "media_buffer_ms": 200,
	}); r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"call_owner_mismatch"`) {
		t.Fatalf("H2-R1 Member B late answer expected 403 call_owner_mismatch, got %d %s", r.StatusCode, string(b))
	}
	if r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/start", map[string]any{
		"operation_id": "op-dup-start-b", "call_id": "inc-h2r1", "callee": "+14155550101", "media_buffer_ms": 200, "expected_card_id": cardID,
	}); r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"call_owner_mismatch"`) {
		t.Fatalf("H2-R1 Member B duplicate calls/start expected 403 call_owner_mismatch, got %d %s", r.StatusCode, string(b))
	}
	if r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/incoming/reject", map[string]any{
		"operation_id": "op-rej-b", "call_id": "inc-h2r1", "reason_code": "user_reject",
	}); r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"call_owner_mismatch"`) {
		t.Fatalf("H2-R1 Member B post-answer reject expected 403 call_owner_mismatch, got %d %s", r.StatusCode, string(b))
	}
	if fakeProv.rejectCalls.Load() != 0 {
		t.Fatalf("H2-R1 post-answer reject reached provider: rejectCalls=%d", fakeProv.rejectCalls.Load())
	}

	// Verify Member A's call record was NOT clobbered to "failed" or reassigned to Member B!
	actor, status, found := calls.ActorForCall(lineID, "vowifi", "inc-h2r1")
	if !found || actor != memberAID || status != "answered" {
		t.Fatalf("H2-R1 callhistory corrupted: found=%t actor=%q (want %q) status=%q (want answered)", found, actor, memberAID, status)
	}
	// Member B STILL gets 403 on calls/end & calls/dtmf; Member A succeeds 200 on DTMF + calls/end!
	if r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-end-b", "call_id": "inc-h2r1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"call_owner_mismatch"`) {
		t.Fatalf("H2-R1 Member B ended Member A's call! status=%d body=%s", r.StatusCode, string(b))
	}
	if r, b := doJSON(memberA, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/dtmf", map[string]any{
		"operation_id": "op-dtmf-a", "call_id": "inc-h2r1", "signal": "9",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("H2-R1 Member A locked out of own DTMF! status=%d body=%s", r.StatusCode, string(b))
	}
	if r, b := doJSON(memberA, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-end-a", "call_id": "inc-h2r1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("H2-R1 Member A locked out of own calls/end! status=%d body=%s", r.StatusCode, string(b))
	}

	// Case 2: Owner starts active outbound "owner-call-r1"; Member B posts duplicate calls/start & calls/incoming/answer!
	if r, b := doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/start", map[string]any{
		"operation_id": "op-own-r1", "call_id": "owner-call-r1", "callee": "+14155550199", "media_buffer_ms": 200, "expected_card_id": cardID,
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("Owner calls/start failed: %d %s", r.StatusCode, string(b))
	}
	if r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/start", map[string]any{
		"operation_id": "op-b-clobber", "call_id": "owner-call-r1", "callee": "+14155550199", "media_buffer_ms": 200, "expected_card_id": cardID,
	}); r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"call_owner_mismatch"`) {
		t.Fatalf("H2-R1 Member B duplicate start against owner call expected 403, got %d %s", r.StatusCode, string(b))
	}
	if r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/incoming/answer", map[string]any{
		"operation_id": "op-b-clobber-ans", "call_id": "owner-call-r1", "media_buffer_ms": 200,
	}); r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"call_owner_mismatch"`) {
		t.Fatalf("H2-R1 Member B answer against owner call expected 403, got %d %s", r.StatusCode, string(b))
	}
	// Owner's ledger entry MUST remain active (not prematurely settled to unanswered!), and NO ledger entry created for op-b-clobber!
	if _, dupExists, _ := ledgerStore.Get("op-b-clobber"); dupExists {
		t.Fatal("H2-R1 rejected duplicate calls/start erroneously wrote a usageledger entry")
	}
	ownEntry, ownFound, _ := ledgerStore.Get("op-own-r1")
	if !ownFound || ownEntry.TerminalState != usageledger.StateActive || ownEntry.ReservationState != usageledger.ReservationReserved {
		t.Fatalf("H2-R1 owner's active ledger entry was prematurely corrupted: found=%t entry=%+v", ownFound, ownEntry)
	}
	if r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-b-end-own", "call_id": "owner-call-r1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("H2-R1 Member B ended owner call! status=%d body=%s", r.StatusCode, string(b))
	}
	if r, b := doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-own-end-r1", "call_id": "owner-call-r1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("H2-R1 Owner locked out of own calls/end! status=%d body=%s", r.StatusCode, string(b))
	}

	// Case 3: Simultaneous concurrent calls/incoming/answer race between Member A and Member B.
	fakeProv.mu.Lock()
	fakeProv.active = nil
	fakeProv.incoming = &vowifiipc.PendingIncomingCall{
		CallID: "inc-race-r1", Caller: "+14155550992", Callee: "+14155550901", ReceivedAt: now,
	}
	fakeProv.mu.Unlock()
	if err := calls.Start(lineID, "vowifi", "inc-race-r1", "in", "+14155550992", now); err != nil {
		t.Fatal(err)
	}
	startGate := make(chan struct{})
	type raceResult struct {
		status int
		body   string
	}
	var resA, resB raceResult
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startGate
		r, b := doJSON(memberA, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/incoming/answer", map[string]any{
			"operation_id": "op-race-ans-a", "call_id": "inc-race-r1", "media_buffer_ms": 200,
		})
		resA = raceResult{status: r.StatusCode, body: string(b)}
	}()
	go func() {
		defer wg.Done()
		<-startGate
		r, b := doJSON(memberB, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/incoming/answer", map[string]any{
			"operation_id": "op-race-ans-b", "call_id": "inc-race-r1", "media_buffer_ms": 200,
		})
		resB = raceResult{status: r.StatusCode, body: string(b)}
	}()
	close(startGate)
	wg.Wait()

	var winnerID string
	var winnerSess, loserSess authSession
	switch {
	case resA.status == http.StatusOK && (resB.status == http.StatusForbidden || resB.status == http.StatusConflict):
		winnerID, winnerSess, loserSess = memberAID, memberA, memberB
	case resB.status == http.StatusOK && (resA.status == http.StatusForbidden || resA.status == http.StatusConflict):
		winnerID, winnerSess, loserSess = memberBID, memberB, memberA
	default:
		t.Fatalf("H2-R1 simultaneous answer race expected exactly one 200 and one 403/409, got A=%d(%s) B=%d(%s)",
			resA.status, resA.body, resB.status, resB.body)
	}
	raceActor, raceStatus, raceFound := calls.ActorForCall(lineID, "vowifi", "inc-race-r1")
	if !raceFound || raceActor != winnerID || raceStatus != "answered" {
		t.Fatalf("H2-R1 simultaneous race corrupted callhistory: found=%t actor=%q (want %q) status=%q (want answered)",
			raceFound, raceActor, winnerID, raceStatus)
	}
	if r, b := doJSON(loserSess, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-race-loser-end", "call_id": "inc-race-r1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"call_owner_mismatch"`) {
		t.Fatalf("H2-R1 race loser ended winner's call! status=%d body=%s", r.StatusCode, string(b))
	}
	if r, b := doJSON(winnerSess, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/dtmf", map[string]any{
		"operation_id": "op-race-winner-dtmf", "call_id": "inc-race-r1", "signal": "5",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("H2-R1 race winner locked out of own DTMF! status=%d body=%s", r.StatusCode, string(b))
	}
	if r, b := doJSON(winnerSess, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/calls/end", map[string]any{
		"operation_id": "op-race-winner-end", "call_id": "inc-race-r1", "reason_code": "user_hangup",
	}); r.StatusCode != http.StatusOK {
		t.Fatalf("H2-R1 race winner locked out of own calls/end! status=%d body=%s", r.StatusCode, string(b))
	}
}
