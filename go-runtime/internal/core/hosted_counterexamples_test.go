package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressconfig"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

type fakeHostedRuntime struct {
	mu       sync.Mutex
	statuses []agentlink.ConnectionStatus
	presence map[string]agentlink.HostedLinePresence
	claims   map[string]agentlink.CardClaimSummary
	execFn   func(context.Context, string, string, agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error)
	execCnt  atomic.Int32
}

func (f *fakeHostedRuntime) Statuses() []agentlink.ConnectionStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]agentlink.ConnectionStatus, len(f.statuses))
	copy(out, f.statuses)
	return out
}
func (f *fakeHostedRuntime) Status(id string) (agentlink.ConnectionStatus, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, st := range f.statuses {
		if st.AgentID == id {
			return st, true
		}
	}
	return agentlink.ConnectionStatus{}, false
}
func (f *fakeHostedRuntime) LiveCardClaimsAt(time.Time) map[string]agentlink.CardClaimSummary {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]agentlink.CardClaimSummary, len(f.claims))
	for k, v := range f.claims {
		out[k] = v
	}
	return out
}
func (f *fakeHostedRuntime) ResolveHostedLine(lineID, cardID string) (agentlink.HostedLinePresence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if summary, ok := f.claims[cardID]; ok && summary.Conflict {
		return summary.HostedClaims[0], agentlink.ErrCardAmbiguous
	}
	p, ok := f.presence[lineID]
	if !ok {
		return agentlink.HostedLinePresence{}, agentlink.ErrAgentOffline
	}
	return p, nil
}
func (f *fakeHostedRuntime) ExecuteHostedTelephony(ctx context.Context, agentID, procGen string, req agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error) {
	f.execCnt.Add(1)
	if f.execFn != nil {
		return f.execFn(ctx, agentID, procGen, req)
	}
	return agentlink.TelephonyResponse{}, errors.New("unexpected dispatch")
}

type failingMobileStatusControl struct {
	http.Handler
	statusCalls atomic.Int32
}

func (f *failingMobileStatusControl) Status(context.Context, string) (vowifiipc.Snapshot, error) {
	f.statusCalls.Add(1)
	return vowifiipc.Snapshot{}, errors.New("provider status should never be polled for agent_hosted lines")
}

func TestPhase1CounterexamplesEndToEnd(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("linecatalog.Open() = %v", err)
	}
	defer catalog.Close()

	messages, err := providermessages.OpenStore(filepath.Join(dir, "messages.db"), time.Second)
	if err != nil {
		t.Fatalf("providermessages.OpenStore() = %v", err)
	}
	defer messages.Close()

	egressStore, err := egressconfig.Open(filepath.Join(dir, "egress.db"), time.Second)
	if err != nil {
		t.Fatalf("egressconfig.Open() = %v", err)
	}
	defer egressStore.Close()

	replay, err := events.NewReplay(60 * time.Second)
	if err != nil {
		t.Fatalf("events.NewReplay() = %v", err)
	}
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "agent-win-1",
		ProcessGeneration:         "proc-1",
		RuntimeID:                 "rt-uuid-1",
		RuntimeGeneration:         "rtgen-1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      2,
		CardID:                    cardID,
		PublicationRevision:       5,
	}
	activePresence := agentlink.HostedLinePresence{
		AgentID:           "agent-win-1",
		ProcessGeneration: "proc-1",
		LineID:            lineID,
		CardID:            cardID,
		ProviderKind:      string(telephony.ProviderWindowsLocalVoWiFi),
		HostLabel:         "Win-Desk",
		DisplayName:       "Work Hosted",
		MSISDN:            "+10005550101",
		PresenceState:     "ready",
		SMSReady:          true,
		Fence:             fence,
		ReportedAt:        base,
		ExpiresAt:         base.Add(15 * time.Second),
	}

	rt := &fakeHostedRuntime{
		presence: map[string]agentlink.HostedLinePresence{lineID: activePresence},
		claims: map[string]agentlink.CardClaimSummary{
			cardID: {
				CardID:       cardID,
				HostedOnly:   true,
				HostedClaims: []agentlink.HostedLinePresence{activePresence},
				ActiveHosted: &activePresence,
			},
		},
	}

	coord := NewHostedCoordinator(rt, catalog, messages, func() time.Time { return base })
	if ok, code := coord.AcceptHostedLine("agent-win-1", "proc-1", agentlink.HostedLineFact{
		LineID:                    lineID,
		CardID:                    cardID,
		ProviderKind:              string(telephony.ProviderWindowsLocalVoWiFi),
		RuntimeID:                 fence.RuntimeID,
		RuntimeGeneration:         fence.RuntimeGeneration,
		ReaderOwnershipGeneration: fence.ReaderOwnershipGeneration,
		SIMSessionGeneration:      fence.SIMSessionGeneration,
		PublicationRevision:       fence.PublicationRevision,
		DisplayName:               "Work Hosted",
		MSISDN:                    "+10005550101",
		HostLabel:                 "Win-Desk",
		PresenceState:             "ready",
		SMSReady:                  true,
	}); !ok {
		t.Fatalf("AcceptHostedLine failed: code=%s", code)
	}

	providers := mediaauth.NewProviderDirectory()
	pcHandler, err := providercontrol.NewHandler(providers, catalog, nil, providercontrol.WithHostedSMSDispatcher(coord))
	if err != nil {
		t.Fatalf("providercontrol.NewHandler() = %v", err)
	}
	statusSpy := &failingMobileStatusControl{Handler: pcHandler}

	var downstreamCalled atomic.Int32
	stubDownstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downstreamCalled.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	egressHandler := egressconfig.NewHandler(egressStore)
	srv := NewServer(
		replay,
		func() time.Time { return base },
		WithLineCatalog(catalog, linecatalog.NewHandler(catalog)),
		WithAgentFacts(rt),
		WithMessages(messages, nil),
		WithVoWiFiControl(statusSpy),
		WithIMEIPool(linecatalog.NewIMEIPoolHandler(catalog)),
		WithSIMPIN(stubDownstream),
		WithReaderReadback(stubDownstream),
		WithReaderProvision(stubDownstream),
		WithCellularMessages(stubDownstream),
		WithRawModem(stubDownstream),
		WithModemRecovery(stubDownstream),
		WithEgressConfig(egressHandler, nil),
	)

	// --- Counterexample 1: Strict Remote Hardware Denial (403 host_only across public HTTP + localMux) ---
	t.Run("CE1_strict_remote_hardware_denial", func(t *testing.T) {
		egressSnap, _ := egressStore.Snapshot()
		egressBody, _ := json.Marshal(egressconfig.Config{
			SchemaVersion: egressconfig.SchemaVersion,
			Profiles: map[string]egressconfig.Profile{
				"p1": {Name: "Hosted", Type: "cellular_sim", SIMICCID: cardID},
			},
		})
		cases := []struct {
			name    string
			method  string
			path    string
			body    []byte
			ifMatch string
		}{
			{"sim_pin", http.MethodPost, "/v1/sim-pin", []byte(`{"operation_id":"op-1","card_id":"` + cardID + `","action":"status"}`), ""},
			{"reader_readback", http.MethodPost, "/v1/readers/readback", []byte(`{"card_id":"` + cardID + `"}`), ""},
			{"reader_provision", http.MethodPost, "/v1/readers/provision", []byte(`{"line_id":"` + lineID + `","card_id":"` + cardID + `"}`), ""},
			{"imei_pool_card", http.MethodPut, "/v1/imei-pool/entry-1/cards/" + cardID, []byte(`{"expected_catalog_revision":1,"expected_card_id":"` + cardID + `"}`), `"1"`},
			{"cellular_messages_get", http.MethodGet, "/v1/lines/" + lineID + "/cellular/messages", nil, ""},
			{"raw_modem_put", http.MethodPut, "/v1/lines/" + lineID + "/raw-modem", []byte(`{}`), ""},
			{"modem_recovery", http.MethodPost, "/v1/lines/" + lineID + "/cellular/soft-restart", []byte(`{}`), ""},
			{"egress_cellular_sim", http.MethodPut, "/v1/egress/config", egressBody, `"` + string(rune('0'+egressSnap.Revision)) + `"`},
		}
		for _, tc := range cases {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
			if tc.body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			if tc.ifMatch != "" {
				req.Header.Set("If-Match", tc.ifMatch)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"host_only"`) {
				t.Fatalf("%s (%s %s) = %d %s, want 403 host_only", tc.name, tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
		if downstreamCalled.Load() != 0 {
			t.Fatalf("downstream hardware handler called %d times for host_only card, want 0", downstreamCalled.Load())
		}

		// localMux guards: /v1/agent/aka, /v1/media/providers, /v1/provider/facts MUST return 403 host_only.
		localGuarded := GuardLocalHostOnly(catalog, nil, stubDownstream)
		for _, ltc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/v1/agent/aka", `{"aka":{"card_id":"` + cardID + `"}}`},
			{http.MethodPut, "/v1/media/providers", `{"line_id":"` + lineID + `","card_id":"` + cardID + `"}`},
			{http.MethodPut, "/v1/provider/facts", `{"line_id":"` + lineID + `"}`},
		} {
			req := httptest.NewRequest(ltc.method, ltc.path, strings.NewReader(ltc.body))
			rec := httptest.NewRecorder()
			localGuarded.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"host_only"`) {
				t.Fatalf("localMux %s %s = %d %s, want 403 host_only", ltc.method, ltc.path, rec.Code, rec.Body.String())
			}
		}
	})

	// --- Projection in BOTH /v1/browser/ws AND /v1/mobile/ws (skipping providercontrol.Status!) ---
	t.Run("browser_and_mobile_projections_skip_core_provider_status", func(t *testing.T) {
		bSnap, err := srv.buildBrowserSnapshot()
		if err != nil {
			t.Fatalf("buildBrowserSnapshot() = %v", err)
		}
		if len(bSnap.HostedLines) != 1 || bSnap.HostedLines[0].LineID != lineID ||
			bSnap.HostedLines[0].Management != "host_only" || bSnap.HostedLines[0].HostLabel != "Win-Desk" ||
			bSnap.HostedLines[0].PresenceState != "ready" || !bSnap.HostedLines[0].SMSReady ||
			bSnap.HostedLines[0].ExecutionRevision != 5 || bSnap.HostedLines[0].MSISDN != "+10005550101" {
			t.Fatalf("unexpected BrowserSnapshot.HostedLines: %+v", bSnap.HostedLines)
		}

		mSnap := srv.readMobileSnapshot(context.Background())
		if mSnap.Incomplete {
			t.Fatalf("readMobileSnapshot set Incomplete=true for agent_hosted line: %+v", mSnap)
		}
		if statusSpy.statusCalls.Load() != 0 {
			t.Fatalf("readMobileSnapshot polled providercontrol.Status %d times for agent_hosted line, want 0", statusSpy.statusCalls.Load())
		}
		if len(mSnap.Lines) != 1 || mSnap.Lines[0].ExecutionMode != "agent_hosted" ||
			mSnap.Lines[0].Management != "host_only" || !mSnap.Lines[0].SMSReady ||
			mSnap.Lines[0].HostLabel != "Win-Desk" || mSnap.Lines[0].ExecutionRevision != 5 {
			t.Fatalf("unexpected mobileLine projection: %+v", mSnap.Lines)
		}
	})

	// --- Counterexample 3: Stale ExecutionRevision rejected with 409 generation_mismatch ---
	t.Run("CE3_stale_generation_rejected", func(t *testing.T) {
		resp := coord.DispatchHostedSMS(context.Background(), providercontrol.HostedSMSRequest{
			LineID:                    lineID,
			CardID:                    cardID,
			OperationID:               "op-stale-1",
			MessageID:                 "msg-stale-1",
			Recipient:                 "+10005550199",
			Body:                      "stale test",
			ExpectedExecutionRevision: 4, // live is 5
		})
		if resp.StatusCode != http.StatusConflict || rt.execCnt.Load() != 0 {
			t.Fatalf("stale revision dispatch = %+v (exec=%d), want 409 with 0 dispatches", resp, rt.execCnt.Load())
		}
	})

	// --- Counterexample 4: Lost SMS response -> delivery_unknown persisted; offline retry returns stored receipt (NOT host_offline!); partial multipart preserves per-part receipts ---
	t.Run("CE4_lost_response_offline_receipt_and_partial_multipart", func(t *testing.T) {
		rt.execFn = func(context.Context, string, string, agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error) {
			return agentlink.TelephonyResponse{}, agentlink.ErrTelephonyUncertain
		}
		lostReq := providercontrol.HostedSMSRequest{
			LineID:      lineID,
			CardID:      cardID,
			OperationID: "op-lost-1",
			MessageID:   "msg-lost-1",
			Recipient:   "+10005550199",
			Body:        "uncertain body",
		}
		resp := coord.DispatchHostedSMS(context.Background(), lostReq)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("lost reply dispatch = %+v, want 202 Accepted", resp)
		}
		// Zero fabricated KindSubmitted rows!
		if list, err := messages.List(lineID, 50); err != nil || len(list) != 0 {
			t.Fatalf("messages.List after uncertain SMS = (%d, %v), want 0 fabricated KindSubmitted rows", len(list), err)
		}

		// Now take host OFFLINE and retry exact same OperationID:
		// MUST return stored 202 delivery_unknown receipt, NOT 503 host_offline, and zero second dispatch!
		prevCalls := rt.execCnt.Load()
		rt.mu.Lock()
		delete(rt.presence, lineID)
		delete(rt.claims, cardID)
		rt.mu.Unlock()

		replayResp := coord.DispatchHostedSMS(context.Background(), lostReq)
		if replayResp.StatusCode != http.StatusAccepted || rt.execCnt.Load() != prevCalls {
			t.Fatalf("offline replay of uncertain op = %+v (calls=%d->%d), want stored 202 without redispatch", replayResp, prevCalls, rt.execCnt.Load())
		}

		// Reusing same OperationID with a different body MUST return 409 operation_id_reused!
		reusedReq := lostReq
		reusedReq.Body = "tampered different body"
		reusedResp := coord.DispatchHostedSMS(context.Background(), reusedReq)
		if reusedResp.StatusCode != http.StatusConflict {
			t.Fatalf("reused op_id with different body = %+v, want 409 operation_id_reused", reusedResp)
		}

		// --- Counterexample 5: Host offline fail-fast for new outbound SMS (503 host_offline) ---
		offlineResp := coord.DispatchHostedSMS(context.Background(), providercontrol.HostedSMSRequest{
			LineID:      lineID,
			CardID:      cardID,
			OperationID: "op-offline-new",
			MessageID:   "msg-offline-new",
			Recipient:   "+10005550199",
			Body:        "new while offline",
		})
		if offlineResp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("new outbound SMS while offline = %+v, want 503 host_offline", offlineResp)
		}

		// Restore host online and verify partial multipart SMS failure preserves per-part receipts.
		rt.mu.Lock()
		rt.presence[lineID] = activePresence
		rt.claims[cardID] = agentlink.CardClaimSummary{
			CardID:       cardID,
			HostedOnly:   true,
			HostedClaims: []agentlink.HostedLinePresence{activePresence},
			ActiveHosted: &activePresence,
		}
		rt.mu.Unlock()
		rt.execFn = func(_ context.Context, _, _ string, req agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error) {
			return agentlink.TelephonyResponse{
				SchemaVersion: agentlink.SchemaVersion,
				RequestID:     "req-part",
				OperationID:   req.OperationID,
				Action:        req.Action,
				LineID:        req.LineID,
				CardID:        req.CardID,
				Fence:         req.Fence,
				Accepted:      false,
				SMSResult: &telephony.SMSResult{
					OperationID:        telephony.OperationID(req.OperationID),
					MessageID:          telephony.MessageID(req.MessageID),
					PartsSubmitted:     1,
					PartsTotal:         3,
					PartialFailure:     true,
					PossiblyDispatched: true,
					DeliveryState:      telephony.SMSDeliveryUnknown,
					Parts: []telephony.SMSPartReceipt{
						{PartIndex: 0, Submitted: true, Reference: "mr-1", DeliveryState: telephony.SMSDeliverySubmitted},
						{PartIndex: 1, Submitted: false, PossiblyDispatched: true, DeliveryState: telephony.SMSDeliveryUnknown},
					},
				},
			}, nil
		}
		partResp := coord.DispatchHostedSMS(context.Background(), providercontrol.HostedSMSRequest{
			LineID:      lineID,
			CardID:      cardID,
			OperationID: "op-partial-1",
			MessageID:   "msg-partial-1",
			Recipient:   "+10005550199",
			Body:        "long multipart sms",
		})
		if partResp.StatusCode != http.StatusAccepted {
			t.Fatalf("partial multipart dispatch = %+v, want 202", partResp)
		}
	})

	// --- Counterexample 2: Duplicate ICCID conflict quarantined in snapshots and blocks dispatch ---
	t.Run("CE2_duplicate_iccid_conflict", func(t *testing.T) {
		second := activePresence
		second.AgentID = "agent-android-2"
		rt.mu.Lock()
		prevClaim := rt.claims[cardID]
		rt.claims[cardID] = agentlink.CardClaimSummary{
			CardID:       cardID,
			Conflict:     true,
			HostedClaims: []agentlink.HostedLinePresence{activePresence, second},
		}
		rt.mu.Unlock()
		t.Cleanup(func() {
			rt.mu.Lock()
			rt.claims[cardID] = prevClaim
			rt.mu.Unlock()
		})

		conflictResp := coord.DispatchHostedSMS(context.Background(), providercontrol.HostedSMSRequest{
			LineID:      lineID,
			CardID:      cardID,
			OperationID: "op-conflict-1",
			MessageID:   "msg-conflict-1",
			Recipient:   "+10005550199",
			Body:        "conflict test",
		})
		if conflictResp.StatusCode != http.StatusConflict {
			t.Fatalf("dispatch under duplicate ICCID conflict = %+v, want 409 card_identity_ambiguous", conflictResp)
		}
		bSnap, err := srv.buildBrowserSnapshot()
		if err != nil || len(bSnap.HostedLines) != 1 || bSnap.HostedLines[0].PresenceState != "conflict" || bSnap.HostedLines[0].SMSReady {
			t.Fatalf("BrowserSnapshot under conflict = (%+v, %v)", bSnap.HostedLines, err)
		}
	})

	// --- Counterexample 6: Inbound SMS durable echo dedupe across ProcessGeneration restarts ---
	t.Run("CE6_inbound_sms_echo_dedupe", func(t *testing.T) {
		ev := agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion,
			OriginEventID: "evt-echo-1",
			Kind:          agentlink.TelephonyEventSMSReceived,
			LineID:        lineID,
			CardID:        cardID,
			ProviderKind:  string(telephony.ProviderWindowsLocalVoWiFi),
			Fence:         fence,
			ObservedAt:    base,
			Sender:        "+10005550177",
			Body:          "OTP 654321",
		}
		d1 := coord.AcceptTelephonyEvent(context.Background(), agentlink.AgentEventContext{
			AgentID: "agent-win-1", ProcessGeneration: "proc-1",
		}, ev)
		if !d1.Accepted || d1.Duplicate || d1.CoreMessageID == "" {
			t.Fatalf("first AcceptTelephonyEvent = %+v", d1)
		}

		// Replay after host restart (new ProcessGeneration): MUST dedupe cleanly into exact same CoreMessageID!
		ev.Fence.ProcessGeneration = "proc-2"
		d2 := coord.AcceptTelephonyEvent(context.Background(), agentlink.AgentEventContext{
			AgentID: "agent-win-1", ProcessGeneration: "proc-2",
		}, ev)
		if !d2.Accepted || !d2.Duplicate || d2.CoreMessageID != d1.CoreMessageID {
			t.Fatalf("replayed AcceptTelephonyEvent = %+v, want Accepted=true Duplicate=true CoreMessageID=%s", d2, d1.CoreMessageID)
		}

		records, err := messages.List(lineID, 50)
		if err != nil || len(records) != 1 || records[0].OriginEventID != "evt-echo-1" {
			t.Fatalf("messages.List() = (%+v, %v), want exactly 1 record with origin_event_id", records, err)
		}
		notifs, err := messages.PendingNotificationSources(10)
		if err != nil || len(notifs) != 1 {
			t.Fatalf("PendingNotificationSources = (%d, %v), want exactly 1 notification", len(notifs), err)
		}
	})
}

type stubCoreHostedLineSource struct {
	mu     sync.Mutex
	report agentlink.HostedLineReport
	wake   chan struct{}
	ackCh  chan agentlink.HostedLineAck
}

func (s *stubCoreHostedLineSource) HostedLineSnapshot(procGen string) (agentlink.HostedLineReport, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.report
	r.ProcessGeneration = procGen
	return r, true
}

func (s *stubCoreHostedLineSource) HostedLineWake() <-chan struct{} { return s.wake }

func (s *stubCoreHostedLineSource) HandleHostedLineAck(ack agentlink.HostedLineAck) {
	select {
	case s.ackCh <- ack:
	default:
	}
}

type noopCoreAuthenticator struct{}

func (noopCoreAuthenticator) AuthenticateAKA(_ context.Context, req agentlink.AKARequest) agentlink.AKAResponse {
	return agentlink.AKAResponse{
		OperationID:       req.OperationID,
		SessionGeneration: req.SessionGeneration,
		Failure:           &agentlink.RemoteError{Kind: "rejected", Code: "host_only"},
	}
}

func TestCoreManagedHostedCoexistenceCounterexamples(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 26, 13, 30, 0, 0, time.UTC)

	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("linecatalog.Open() = %v", err)
	}
	defer catalog.Close()

	messages, err := providermessages.OpenStore(filepath.Join(dir, "messages.db"), time.Second)
	if err != nil {
		t.Fatalf("providermessages.OpenStore() = %v", err)
	}
	defer messages.Close()

	replay, err := events.NewReplay(60 * time.Second)
	if err != nil {
		t.Fatalf("events.NewReplay() = %v", err)
	}

	cardID := "8944100000000000555"
	hostedID := "hosted-" + cardID
	managed := linecatalog.Line{
		SchemaVersion: linecatalog.SchemaVersion,
		ID:            "line-35c9827958fda1ddcf42ddcf",
		Name:          "CTExcel UK (EE)",
		Enabled:       true,
		CardID:        cardID,
		SIM: linecatalog.SIMConfig{
			IMSI:   "234300000000555",
			MCC:    "234",
			MNC:    "30",
			IMEI:   "351234567890555",
			MSISDN: "+447700900555",
		},
		Network: linecatalog.NetworkConfig{
			EgressCountry: "gb",
			EPDGAddress:   "epdg.epc.mnc030.mcc234.pub.3gppnetwork.org",
		},
		IMS: linecatalog.IMSConfig{
			IMPI:   "234300000000555@ims.mnc030.mcc234.3gppnetwork.org",
			IMPU:   "sip:234300000000555@ims.mnc030.mcc234.3gppnetwork.org",
			Domain: "ims.mnc030.mcc234.3gppnetwork.org",
		},
	}
	if _, err := catalog.Put(managed); err != nil {
		t.Fatalf("catalog.Put(managed) = %v", err)
	}

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "agent-android-102",
		ProcessGeneration:         "proc-102",
		RuntimeID:                 "rt-102",
		RuntimeGeneration:         "rg-102",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    cardID,
		PublicationRevision:       3,
	}
	activeHosted := agentlink.HostedLinePresence{
		AgentID:           "agent-android-102",
		ProcessGeneration: "proc-102",
		LineID:            hostedID,
		CardID:            cardID,
		ProviderKind:      string(telephony.ProviderAndroidLocalVoWiFi),
		HostLabel:         "Android-102",
		DisplayName:       "Local VoWiFi",
		PresenceState:     "ready",
		SMSReady:          true,
		VoiceReady:        true,
		Fence:             fence,
		ReportedAt:        base,
		ExpiresAt:         base.Add(15 * time.Second),
	}

	rt := &fakeHostedRuntime{
		presence: map[string]agentlink.HostedLinePresence{hostedID: activeHosted},
		claims: map[string]agentlink.CardClaimSummary{
			cardID: {
				CardID:       cardID,
				HostedOnly:   true,
				HostedClaims: []agentlink.HostedLinePresence{activeHosted},
				ActiveHosted: &activeHosted,
			},
		},
	}
	coord := NewHostedCoordinator(rt, catalog, messages, func() time.Time { return base })
	srv := NewServer(
		replay,
		func() time.Time { return base },
		WithLineCatalog(catalog, linecatalog.NewHandler(catalog)),
		WithAgentFacts(rt),
		WithMessages(messages, nil),
	)

	// (a) Active core_managed + live hosted-<cardID>: inherits name/MSISDN, preserves ManagedSnapshot,
	// accepts telephony events, and suppresses dormant shadow in both directions without touching catalog.db.
	t.Run("coexistence_and_bidirectional_shadow_suppression", func(t *testing.T) {
		ok, code := coord.AcceptHostedLine("agent-android-102", "proc-102", agentlink.HostedLineFact{
			LineID:                    hostedID,
			CardID:                    cardID,
			ProviderKind:              string(telephony.ProviderAndroidLocalVoWiFi),
			RuntimeID:                 fence.RuntimeID,
			RuntimeGeneration:         fence.RuntimeGeneration,
			ReaderOwnershipGeneration: fence.ReaderOwnershipGeneration,
			SIMSessionGeneration:      fence.SIMSessionGeneration,
			PublicationRevision:       fence.PublicationRevision,
			DisplayName:               "Local VoWiFi",
			HostLabel:                 "Android-102",
			PresenceState:             "ready",
			SMSReady:                  true,
			VoiceReady:                true,
		})
		if !ok || code != "" {
			t.Fatalf("AcceptHostedLine(coexisting) = (%v, %q), want (true, \"\")", ok, code)
		}

		storedHosted, err := catalog.Get(hostedID)
		if err != nil {
			t.Fatalf("catalog.Get(%s) = %v", hostedID, err)
		}
		if storedHosted.Name != "CTExcel UK (EE)" || storedHosted.SIM.MSISDN != "+447700900555" {
			t.Fatalf("inherited fields wrong: name=%q msisdn=%q", storedHosted.Name, storedHosted.SIM.MSISDN)
		}

		managedSnap, err := catalog.ManagedSnapshot()
		if err != nil || len(managedSnap.Lines) != 1 || managedSnap.Lines[0].ID != managed.ID ||
			managedSnap.Lines[0].SIM.IMEI != managed.SIM.IMEI ||
			managedSnap.Lines[0].Network.EgressCountry != managed.Network.EgressCountry ||
			managedSnap.Lines[0].IMS.Domain != managed.IMS.Domain {
			t.Fatalf("ManagedSnapshot() did not preserve core_managed line intact: %+v err=%v", managedSnap, err)
		}

		// Inbound SMS event on coexisting hosted line MUST be accepted when no SharedClaims/Conflict exist.
		evDisp := coord.AcceptTelephonyEvent(context.Background(), agentlink.AgentEventContext{
			AgentID: "agent-android-102", ProcessGeneration: "proc-102",
		}, agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion,
			OriginEventID: "evt-coexist-1",
			Kind:          agentlink.TelephonyEventSMSReceived,
			LineID:        hostedID,
			CardID:        cardID,
			ProviderKind:  string(telephony.ProviderAndroidLocalVoWiFi),
			Fence:         fence,
			ObservedAt:    base,
			Sender:        "+447700900999",
			Body:          "coexist otp",
		})
		if !evDisp.Accepted || evDisp.Duplicate {
			t.Fatalf("AcceptTelephonyEvent(coexisting) = %+v, want Accepted=true", evDisp)
		}

		rawBefore, err := catalog.Snapshot()
		if err != nil || len(rawBefore.Lines) != 2 {
			t.Fatalf("raw catalog.Snapshot() = (%+v, %v), want 2 durable lines", rawBefore, err)
		}

		// Direction 1: Hosted live (zero SharedClaims, no Conflict) -> omit dormant offline core_managed shadow.
		bSnap, err := srv.buildBrowserSnapshot()
		if err != nil {
			t.Fatalf("buildBrowserSnapshot(hosted_live) = %v", err)
		}
		if bSnap.Catalog.Revision != rawBefore.Revision {
			t.Fatalf("BrowserSnapshot altered Catalog.Revision: got %d want %d", bSnap.Catalog.Revision, rawBefore.Revision)
		}
		if len(bSnap.Catalog.Lines) != 1 || bSnap.Catalog.Lines[0].ID != hostedID {
			t.Fatalf("BrowserSnapshot.Catalog.Lines(hosted_live) = %+v, want only %s", bSnap.Catalog.Lines, hostedID)
		}
		if len(bSnap.HostedLines) != 1 || bSnap.HostedLines[0].LineID != hostedID || bSnap.HostedLines[0].Name != "CTExcel UK (EE)" {
			t.Fatalf("BrowserSnapshot.HostedLines(hosted_live) = %+v", bSnap.HostedLines)
		}
		if len(bSnap.VoiceRoutes) != 1 || bSnap.VoiceRoutes[0].LineID != hostedID {
			t.Fatalf("BrowserSnapshot.VoiceRoutes(hosted_live) = %+v, want only hosted route", bSnap.VoiceRoutes)
		}

		mSnap := srv.readMobileSnapshot(context.Background())
		if len(mSnap.Lines) != 1 || mSnap.Lines[0].ID != hostedID || mSnap.Lines[0].ExecutionMode != string(telephony.ExecutionAgentHosted) || !mSnap.Lines[0].SMSReady {
			t.Fatalf("readMobileSnapshot(hosted_live).Lines = %+v, want only live hosted line", mSnap.Lines)
		}

		// Owner REST parity: GET /v1/catalog/lines (default filtered vs ?include_deleted=true unfiltered),
		// GET /v1/catalog/lines/{managed.ID} direct lookup, and owner GET /v1/lines (hosted_lines + voice_routes).
		catRec := httptest.NewRecorder()
		srv.ServeHTTP(catRec, httptest.NewRequest(http.MethodGet, "/v1/catalog/lines", nil))
		if catRec.Code != http.StatusOK || catRec.Header().Get("Cache-Control") != "no-store" ||
			catRec.Header().Get("X-Content-Type-Options") != "nosniff" || catRec.Header().Get("ETag") == "" {
			t.Fatalf("GET /v1/catalog/lines = %d headers=%v body=%s", catRec.Code, catRec.Header(), catRec.Body.String())
		}
		var restCat linecatalog.Snapshot
		if err := json.Unmarshal(catRec.Body.Bytes(), &restCat); err != nil {
			t.Fatalf("decode GET /v1/catalog/lines: %v", err)
		}
		if restCat.Revision != rawBefore.Revision || len(restCat.Lines) != 1 || restCat.Lines[0].ID != hostedID {
			t.Fatalf("GET /v1/catalog/lines(hosted_live) = %+v, want rev=%d and only %s", restCat, rawBefore.Revision, hostedID)
		}

		catIncRec := httptest.NewRecorder()
		srv.ServeHTTP(catIncRec, httptest.NewRequest(http.MethodGet, "/v1/catalog/lines?include_deleted=true", nil))
		if catIncRec.Code != http.StatusOK {
			t.Fatalf("GET /v1/catalog/lines?include_deleted=true = %d %s", catIncRec.Code, catIncRec.Body.String())
		}
		var restCatInc linecatalog.Snapshot
		if err := json.Unmarshal(catIncRec.Body.Bytes(), &restCatInc); err != nil {
			t.Fatalf("decode GET /v1/catalog/lines?include_deleted=true: %v", err)
		}
		if len(restCatInc.Lines) != 2 {
			t.Fatalf("GET /v1/catalog/lines?include_deleted=true len = %d, want 2 unfiltered lines", len(restCatInc.Lines))
		}

		byIDRec := httptest.NewRecorder()
		srv.ServeHTTP(byIDRec, httptest.NewRequest(http.MethodGet, "/v1/catalog/lines/"+managed.ID, nil))
		if byIDRec.Code != http.StatusOK || !strings.Contains(byIDRec.Body.String(), managed.ID) {
			t.Fatalf("GET /v1/catalog/lines/%s = %d %s, want direct managed lookup", managed.ID, byIDRec.Code, byIDRec.Body.String())
		}

		linesRec := httptest.NewRecorder()
		srv.ServeHTTP(linesRec, httptest.NewRequest(http.MethodGet, "/v1/lines", nil))
		if linesRec.Code != http.StatusOK {
			t.Fatalf("GET /v1/lines = %d %s", linesRec.Code, linesRec.Body.String())
		}
		var restLines struct {
			HostedLines []HostedLineProjection `json:"hosted_lines"`
			VoiceRoutes []VoiceRouteDescriptor `json:"voice_routes"`
		}
		if err := json.Unmarshal(linesRec.Body.Bytes(), &restLines); err != nil {
			t.Fatalf("decode GET /v1/lines: %v", err)
		}
		if len(restLines.HostedLines) != 1 || restLines.HostedLines[0].LineID != hostedID {
			t.Fatalf("GET /v1/lines hosted_lines(hosted_live) = %+v", restLines.HostedLines)
		}
		if len(restLines.VoiceRoutes) != 1 || restLines.VoiceRoutes[0].LineID != hostedID {
			t.Fatalf("GET /v1/lines voice_routes(hosted_live) = %+v, want only hosted route", restLines.VoiceRoutes)
		}

		// Direction 2: Hosted offline, SIM back on Core-managed shared reader -> omit offline hosted shadow.
		sharedClaim := agentlink.LiveCardClaim{
			Kind:              agentlink.ClaimReader,
			AgentID:           "agent-shared-1",
			ProcessGeneration: "proc-shared-1",
			ReaderName:        "USB CCID 0",
			CardID:            cardID,
		}
		rt.mu.Lock()
		rt.claims[cardID] = agentlink.CardClaimSummary{
			CardID:       cardID,
			SharedClaims: []agentlink.LiveCardClaim{sharedClaim},
			Claims:       []agentlink.LiveCardClaim{sharedClaim},
		}
		rt.statuses = []agentlink.ConnectionStatus{{
			AgentID:           "agent-shared-1",
			ProcessGeneration: "proc-shared-1",
			ConnectedAt:       base,
			LastReport:        base,
			Topology: &agentlink.TopologySnapshot{
				ReaderCondition: agentlink.ReaderReady,
				Readers: []agentlink.ReaderFact{{
					ReaderName:        "USB CCID 0",
					CardPresent:       true,
					IdentityState:     agentlink.CardIdentified,
					CardID:            cardID,
					SessionGeneration: "sess-1",
				}},
			},
		}}
		rt.mu.Unlock()

		bSnapCore, err := srv.buildBrowserSnapshot()
		if err != nil {
			t.Fatalf("buildBrowserSnapshot(core_live) = %v", err)
		}
		if len(bSnapCore.Catalog.Lines) != 1 || bSnapCore.Catalog.Lines[0].ID != managed.ID {
			t.Fatalf("BrowserSnapshot.Catalog.Lines(core_live) = %+v, want only %s", bSnapCore.Catalog.Lines, managed.ID)
		}
		if len(bSnapCore.HostedLines) != 0 {
			t.Fatalf("BrowserSnapshot.HostedLines(core_live) = %+v, want empty", bSnapCore.HostedLines)
		}
		if len(bSnapCore.Devices) != 1 || len(bSnapCore.Devices[0].Endpoints) != 1 ||
			bSnapCore.Devices[0].Endpoints[0].Association != "exact" || bSnapCore.Devices[0].Endpoints[0].Line == nil ||
			bSnapCore.Devices[0].Endpoints[0].Line.ID != managed.ID {
			t.Fatalf("BrowserSnapshot.Devices(core_live) did not resolve exact core_managed line: %+v", bSnapCore.Devices)
		}
		mSnapCore := srv.readMobileSnapshot(context.Background())
		if len(mSnapCore.Lines) != 1 || mSnapCore.Lines[0].ID != managed.ID || mSnapCore.Lines[0].ExecutionMode != "" {
			t.Fatalf("readMobileSnapshot(core_live).Lines = %+v, want only core_managed line", mSnapCore.Lines)
		}

		// Owner REST parity when SIM returns to Core-managed: GET /v1/catalog/lines, GET /v1/lines, GET /v1/devices.
		catCoreRec := httptest.NewRecorder()
		srv.ServeHTTP(catCoreRec, httptest.NewRequest(http.MethodGet, "/v1/catalog/lines", nil))
		var restCatCore linecatalog.Snapshot
		if catCoreRec.Code != http.StatusOK || json.Unmarshal(catCoreRec.Body.Bytes(), &restCatCore) != nil ||
			len(restCatCore.Lines) != 1 || restCatCore.Lines[0].ID != managed.ID {
			t.Fatalf("GET /v1/catalog/lines(core_live) = %d %+v, want only %s", catCoreRec.Code, restCatCore.Lines, managed.ID)
		}
		linesCoreRec := httptest.NewRecorder()
		srv.ServeHTTP(linesCoreRec, httptest.NewRequest(http.MethodGet, "/v1/lines", nil))
		var restLinesCore struct {
			HostedLines []HostedLineProjection `json:"hosted_lines"`
			VoiceRoutes []VoiceRouteDescriptor `json:"voice_routes"`
		}
		if linesCoreRec.Code != http.StatusOK || json.Unmarshal(linesCoreRec.Body.Bytes(), &restLinesCore) != nil ||
			len(restLinesCore.HostedLines) != 0 || len(restLinesCore.VoiceRoutes) != 1 || restLinesCore.VoiceRoutes[0].LineID != managed.ID {
			t.Fatalf("GET /v1/lines(core_live) = %d %+v, want 0 hosted_lines and only %s voice route", linesCoreRec.Code, restLinesCore, managed.ID)
		}
		devCoreRec := httptest.NewRecorder()
		srv.ServeHTTP(devCoreRec, httptest.NewRequest(http.MethodGet, "/v1/devices", nil))
		var restDevCore DeviceSnapshot
		if devCoreRec.Code != http.StatusOK || json.Unmarshal(devCoreRec.Body.Bytes(), &restDevCore) != nil ||
			len(restDevCore.Devices) != 1 || len(restDevCore.Devices[0].Endpoints) != 1 ||
			restDevCore.Devices[0].Endpoints[0].Association != "exact" || restDevCore.Devices[0].Endpoints[0].Line == nil ||
			restDevCore.Devices[0].Endpoints[0].Line.ID != managed.ID {
			t.Fatalf("GET /v1/devices(core_live) = %d %+v, want exact association with %s", devCoreRec.Code, restDevCore, managed.ID)
		}

		// Direction 2b: Both offline (HostedClaims == 0 && SharedClaims == 0) -> still omit offline hosted shadow.
		rt.mu.Lock()
		delete(rt.claims, cardID)
		rt.statuses = nil
		rt.mu.Unlock()

		bSnapOffline, err := srv.buildBrowserSnapshot()
		if err != nil {
			t.Fatalf("buildBrowserSnapshot(both_offline) = %v", err)
		}
		if len(bSnapOffline.Catalog.Lines) != 1 || bSnapOffline.Catalog.Lines[0].ID != managed.ID || len(bSnapOffline.HostedLines) != 0 {
			t.Fatalf("BrowserSnapshot(both_offline) leaked hosted shadow: catalog=%+v hosted=%+v", bSnapOffline.Catalog.Lines, bSnapOffline.HostedLines)
		}
		mSnapOffline := srv.readMobileSnapshot(context.Background())
		if len(mSnapOffline.Lines) != 1 || mSnapOffline.Lines[0].ID != managed.ID {
			t.Fatalf("readMobileSnapshot(both_offline).Lines = %+v, want only core_managed line", mSnapOffline.Lines)
		}

		// Conflict: BOTH SharedClaims and HostedClaims -> surface BOTH lines explicitly with conflict.
		rt.mu.Lock()
		rt.claims[cardID] = agentlink.CardClaimSummary{
			CardID:       cardID,
			Conflict:     true,
			HostedOnly:   false,
			HostedClaims: []agentlink.HostedLinePresence{activeHosted},
			SharedClaims: []agentlink.LiveCardClaim{sharedClaim},
			Claims:       []agentlink.LiveCardClaim{sharedClaim, {Kind: agentlink.ClaimHosted, AgentID: activeHosted.AgentID, CardID: cardID, LineID: hostedID}},
		}
		rt.mu.Unlock()

		bSnapConflict, err := srv.buildBrowserSnapshot()
		if err != nil {
			t.Fatalf("buildBrowserSnapshot(conflict) = %v", err)
		}
		if len(bSnapConflict.Catalog.Lines) != 2 {
			t.Fatalf("BrowserSnapshot.Catalog.Lines(conflict) len = %d, want 2 so operator sees conflict", len(bSnapConflict.Catalog.Lines))
		}
		if len(bSnapConflict.HostedLines) != 1 || bSnapConflict.HostedLines[0].PresenceState != "conflict" ||
			bSnapConflict.HostedLines[0].BlockingReason != "card_identity_ambiguous" {
			t.Fatalf("BrowserSnapshot.HostedLines(conflict) = %+v", bSnapConflict.HostedLines)
		}
		mSnapConflict := srv.readMobileSnapshot(context.Background())
		if len(mSnapConflict.Lines) != 2 {
			t.Fatalf("readMobileSnapshot(conflict).Lines len = %d, want 2", len(mSnapConflict.Lines))
		}
		for _, ml := range mSnapConflict.Lines {
			if ml.PresenceState != "conflict" || ml.BlockingReason != "card_identity_ambiguous" {
				t.Fatalf("mobile conflict line missing conflict state: %+v", ml)
			}
		}

		// Durable catalog.db was NEVER mutated by projection filtering.
		rawAfter, err := catalog.Snapshot()
		if err != nil || len(rawAfter.Lines) != 2 || rawAfter.Revision != rawBefore.Revision {
			t.Fatalf("catalog.db mutated by UI projection: before=(%d, rev %d) after=(%d, rev %d) err=%v",
				len(rawBefore.Lines), rawBefore.Revision, len(rawAfter.Lines), rawAfter.Revision, err)
		}
	})

	// (b) Soft-deleted core_managed line STILL returns managed_ownership_conflict on AcceptHostedLine & AcceptTelephonyEvent.
	t.Run("soft_deleted_managed_still_rejected", func(t *testing.T) {
		softCard := "8944100000000000666"
		softHostedID := "hosted-" + softCard
		softManaged := linecatalog.Line{
			SchemaVersion: linecatalog.SchemaVersion,
			ID:            "line-soft-deleted",
			Name:          "Recycled SIM",
			Enabled:       false,
			CardID:        softCard,
			SIM:           linecatalog.SIMConfig{IMSI: "234300000000666", MCC: "234", MNC: "30"},
		}
		if _, err := catalog.Put(softManaged); err != nil {
			t.Fatalf("catalog.Put(softManaged) = %v", err)
		}
		snap, _ := catalog.Snapshot()
		if _, _, err := catalog.SetDeletedExpected(softManaged.ID, true, snap.Revision); err != nil {
			t.Fatalf("SetDeletedExpected(true) = %v", err)
		}

		if ok, code := coord.AcceptHostedLine("agent-android-102", "proc-102", agentlink.HostedLineFact{
			LineID:                    softHostedID,
			CardID:                    softCard,
			ProviderKind:              string(telephony.ProviderAndroidLocalVoWiFi),
			RuntimeID:                 "rt-soft",
			RuntimeGeneration:         "rg-soft",
			ReaderOwnershipGeneration: 1,
			SIMSessionGeneration:      1,
			PublicationRevision:       1,
			PresenceState:             "ready",
			SMSReady:                  true,
		}); ok || code != "managed_ownership_conflict" {
			t.Fatalf("AcceptHostedLine(soft-deleted) = (%v, %q), want (false, managed_ownership_conflict)", ok, code)
		}

		softFence := fence
		softFence.CardID = softCard
		softFence.RuntimeID = "rt-soft"
		disp := coord.AcceptTelephonyEvent(context.Background(), agentlink.AgentEventContext{
			AgentID: "agent-android-102", ProcessGeneration: "proc-102",
		}, agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion,
			OriginEventID: "evt-soft-1",
			Kind:          agentlink.TelephonyEventSMSReceived,
			LineID:        softHostedID,
			CardID:        softCard,
			ProviderKind:  string(telephony.ProviderAndroidLocalVoWiFi),
			Fence:         softFence,
			ObservedAt:    base,
			Sender:        "+447700900999",
			Body:          "blocked",
		})
		if disp.Accepted || disp.Code != "managed_ownership_conflict" {
			t.Fatalf("AcceptTelephonyEvent(soft-deleted) = %+v, want managed_ownership_conflict", disp)
		}
	})

	// (c) Simultaneous live SharedClaims + HostedClaims rejected with card_identity_ambiguous,
	// GuardLocalHostOnly blocks /v1/agent/aka under dual-claim conflict, and real agentlink.Server
	// applyHostedLineReport -> AcceptHostedLine -> LiveCardClaimsAt completes without deadlock.
	t.Run("dual_claim_conflict_and_guard_local_host_only_live_agentlink", func(t *testing.T) {
		// Direct coordinator check when SharedClaims exist.
		if ok, code := coord.AcceptHostedLine("agent-android-102", "proc-102", agentlink.HostedLineFact{
			LineID:                    hostedID,
			CardID:                    cardID,
			ProviderKind:              string(telephony.ProviderAndroidLocalVoWiFi),
			RuntimeID:                 fence.RuntimeID,
			RuntimeGeneration:         fence.RuntimeGeneration,
			ReaderOwnershipGeneration: fence.ReaderOwnershipGeneration,
			SIMSessionGeneration:      fence.SIMSessionGeneration,
			PublicationRevision:       fence.PublicationRevision + 1,
			PresenceState:             "ready",
			SMSReady:                  true,
		}); ok || code != "card_identity_ambiguous" {
			t.Fatalf("AcceptHostedLine with live SharedClaims = (%v, %q), want (false, card_identity_ambiguous)", ok, code)
		}
		disp := coord.AcceptTelephonyEvent(context.Background(), agentlink.AgentEventContext{
			AgentID: "agent-android-102", ProcessGeneration: "proc-102",
		}, agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion,
			OriginEventID: "evt-conflict-1",
			Kind:          agentlink.TelephonyEventSMSReceived,
			LineID:        hostedID,
			CardID:        cardID,
			ProviderKind:  string(telephony.ProviderAndroidLocalVoWiFi),
			Fence:         fence,
			ObservedAt:    base,
			Sender:        "+447700900999",
			Body:          "blocked on conflict",
		})
		if disp.Accepted || disp.Code != "card_identity_ambiguous" {
			t.Fatalf("AcceptTelephonyEvent with dual-claim conflict = %+v, want card_identity_ambiguous", disp)
		}

		// Real *agentlink.Server + HostedCoordinator integration: proves zero lock-ordering deadlock
		// and tests GuardLocalHostOnly(catalog, realAgentSrv, ...) under real dual-claim conflict.
		liveCard := "8944100000000000777"
		liveHostedID := "hosted-" + liveCard
		if _, err := catalog.Put(linecatalog.Line{
			SchemaVersion: linecatalog.SchemaVersion,
			ID:            "line-live-managed",
			Name:          "Live Coexist SIM",
			Enabled:       true,
			CardID:        liveCard,
			SIM:           linecatalog.SIMConfig{IMSI: "234300000000777", MCC: "234", MNC: "30", MSISDN: "+447700900777"},
		}); err != nil {
			t.Fatalf("catalog.Put(liveManaged) = %v", err)
		}

		token := strings.Repeat("c", 32)
		agentSrv, err := agentlink.NewServer(agentlink.TokenResolverFunc(func(_ context.Context, agentID string) (string, error) {
			if agentID == "agent-hosted-live" || agentID == "agent-shared-live" {
				return token, nil
			}
			return "", errors.New("unknown")
		}))
		if err != nil {
			t.Fatalf("agentlink.NewServer() = %v", err)
		}
		realCoord := NewHostedCoordinator(agentSrv, catalog, messages, time.Now)
		agentSrv.SetHostedLineAcceptor(realCoord)
		agentSrv.SetTelephonyEventSink(realCoord)

		ts := httptest.NewServer(agentSrv)
		defer ts.Close()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/ws"

		lineSrc := &stubCoreHostedLineSource{
			report: agentlink.HostedLineReport{
				SchemaVersion:       agentlink.SchemaVersion,
				PublicationRevision: 1,
				Lines: []agentlink.HostedLineFact{{
					LineID:                    liveHostedID,
					CardID:                    liveCard,
					ProviderKind:              string(telephony.ProviderAndroidLocalVoWiFi),
					RuntimeID:                 "rt-live-1",
					RuntimeGeneration:         "rg-live-1",
					ReaderOwnershipGeneration: 1,
					SIMSessionGeneration:      1,
					PublicationRevision:       1,
					DisplayName:               "Local VoWiFi",
					HostLabel:                 "Android-Live",
					PresenceState:             "ready",
					SMSReady:                  true,
				}},
			},
			wake:  make(chan struct{}, 4),
			ackCh: make(chan agentlink.HostedLineAck, 8),
		}

		hostedCtx, cancelHosted := context.WithCancel(context.Background())
		hostedDone := make(chan error, 1)
		go func() {
			hostedDone <- (agentlink.Client{
				URL:               wsURL,
				Token:             token,
				Hello:             agentlink.Hello{SchemaVersion: agentlink.SchemaVersion, AgentID: "agent-hosted-live", ProcessGeneration: "proc-hl-1"},
				Authenticator:     noopCoreAuthenticator{},
				OperationTimeout:  5 * time.Second,
				HostedLines:       lineSrc,
				HostedReportEvery: time.Hour,
			}).Run(hostedCtx)
		}()
		defer func() {
			cancelHosted()
			<-hostedDone
		}()

		select {
		case ack := <-lineSrc.ackCh:
			if !ack.Accepted || len(ack.Lines) != 1 || !ack.Lines[0].Accepted || ack.Lines[0].PresenceState != "ready" {
				t.Fatalf("initial coexisting hosted_line_ack = %+v, want accepted ready", ack)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for hosted_line_ack (possible deadlock in applyHostedLineReport)")
		}

		// Connect a second agent claiming the SAME ICCID on a shared reader -> creates real dual-claim conflict.
		sharedReported := make(chan struct{}, 4)
		sharedCtx, cancelShared := context.WithCancel(context.Background())
		sharedDone := make(chan error, 1)
		go func() {
			sharedDone <- (agentlink.Client{
				URL:              wsURL,
				Token:            token,
				Hello:            agentlink.Hello{SchemaVersion: agentlink.SchemaVersion, AgentID: "agent-shared-live", ProcessGeneration: "proc-sl-1"},
				Authenticator:    noopCoreAuthenticator{},
				OperationTimeout: 5 * time.Second,
				HealthEvery:      50 * time.Millisecond,
				Health: func() agentlink.TopologySnapshot {
					return agentlink.TopologySnapshot{
						ReaderCondition: agentlink.ReaderReady,
						Readers: []agentlink.ReaderFact{{
							ReaderName:        "USB CCID 0",
							CardPresent:       true,
							IdentityState:     agentlink.CardIdentified,
							CardID:            liveCard,
							SessionGeneration: "sess-dual-1",
						}},
					}
				},
				HealthReported: func() {
					select {
					case sharedReported <- struct{}{}:
					default:
					}
				},
			}).Run(sharedCtx)
		}()
		defer func() {
			cancelShared()
			<-sharedDone
		}()

		deadline := time.Now().Add(5 * time.Second)
		for {
			sum := agentSrv.LiveCardClaims()[liveCard]
			if sum.Conflict && len(sum.HostedClaims) == 1 && len(sum.SharedClaims) == 1 && !sum.HostedOnly {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for dual-claim conflict; got summary=%+v", sum)
			}
			select {
			case <-sharedReported:
			case <-time.After(25 * time.Millisecond):
			}
		}

		// GuardLocalHostOnly MUST fail closed on /v1/agent/aka even though cardsBucket[liveCard] points
		// to core_managed AND summary.HostedOnly is false under dual-claim conflict!
		var akaDownstream atomic.Int32
		guarded := GuardLocalHostOnly(catalog, agentSrv, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			akaDownstream.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		akaReq := httptest.NewRequest(http.MethodPost, "/v1/agent/aka", strings.NewReader(`{"aka":{"card_id":"`+liveCard+`"}}`))
		akaRec := httptest.NewRecorder()
		guarded.ServeHTTP(akaRec, akaReq)
		if akaRec.Code != http.StatusForbidden || !strings.Contains(akaRec.Body.String(), `"host_only"`) || akaDownstream.Load() != 0 {
			t.Fatalf("GuardLocalHostOnly(/v1/agent/aka) under dual-claim conflict = %d %s (downstream=%d), want 403 host_only",
				akaRec.Code, akaRec.Body.String(), akaDownstream.Load())
		}
		// GuardLocalHostOnly MUST also block line_id-only /v1/provider/facts and /v1/media/providers
		// for a coexisting core_managed line while HostedClaims > 0 on its card.
		for _, path := range []string{"/v1/provider/facts", "/v1/media/providers"} {
			req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{"line_id":"line-live-managed"}`))
			rec := httptest.NewRecorder()
			guarded.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"host_only"`) || akaDownstream.Load() != 0 {
				t.Fatalf("GuardLocalHostOnly(%s, line_id=line-live-managed) = %d %s (downstream=%d), want 403 host_only",
					path, rec.Code, rec.Body.String(), akaDownstream.Load())
			}
		}

		// Subsequent hosted_line_report while SharedClaims exist MUST be rejected with card_identity_ambiguous (no deadlock).
		lineSrc.mu.Lock()
		lineSrc.report.PublicationRevision = 2
		lineSrc.report.Lines[0].PublicationRevision = 2
		lineSrc.mu.Unlock()
		lineSrc.wake <- struct{}{}

		select {
		case ack := <-lineSrc.ackCh:
			if len(ack.Lines) != 1 || ack.Lines[0].Accepted || ack.Lines[0].Code != "card_identity_ambiguous" {
				t.Fatalf("hosted_line_ack during live SharedClaims = %+v, want rejected card_identity_ambiguous", ack)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for rejected hosted_line_ack during SharedClaims")
		}
	})
}
