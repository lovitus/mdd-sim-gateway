package main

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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type testDenyAKAAuth struct{}

func (testDenyAKAAuth) AuthenticateAKA(_ context.Context, req agentlink.AKARequest) agentlink.AKAResponse {
	return agentlink.AKAResponse{
		OperationID:       req.OperationID,
		SessionGeneration: req.SessionGeneration,
		Failure:           &agentlink.RemoteError{Kind: "rejected", Code: "host_only"},
	}
}

func makeHostedTestConfig(agentID, serverToken, controlToken string) config {
	var cfg config
	cfg.Agent.ID = agentID
	cfg.Agent.ServerToken = serverToken
	cfg.Control.Token = controlToken
	return cfg
}

type testTelephonyEventSink struct {
	mu     sync.Mutex
	events []agentlink.TelephonyEvent
}

func (s *testTelephonyEventSink) AcceptTelephonyEvent(_ context.Context, _ agentlink.AgentEventContext, event agentlink.TelephonyEvent) agentlink.TelephonyEventDisposition {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return agentlink.TelephonyEventDisposition{
		Accepted:      true,
		CoreMessageID: "core-msg-" + event.OriginEventID,
	}
}

func (s *testTelephonyEventSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

func (s *testTelephonyEventSink) snapshot() []agentlink.TelephonyEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agentlink.TelephonyEvent, len(s.events))
	copy(out, s.events)
	return out
}

func waitUntilHosted(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestHostedRendezvousEndToEndWithAgentLink(t *testing.T) {
	const (
		agentID    = "win-agent-e2e"
		agentToken = "0123456789abcdef0123456789abcdef0123456789abcdef"
		cardID     = "8944100000000000077"
		lineID     = "hosted-8944100000000000077"
		runtimeID  = "winrt-e2e-1"
		processGen = "proc-gen-e2e-1"
	)

	// 1. Real agentlink.Server acting as MDD Core with hosted-telephony-v1 acceptor + event sink.
	server, err := agentlink.NewServer(agentlink.TokenResolverFunc(func(_ context.Context, id string) (string, error) {
		if id == agentID {
			return agentToken, nil
		}
		return "", errors.New("unknown agent")
	}))
	if err != nil {
		t.Fatalf("agentlink.NewServer failed: %v", err)
	}
	server.SetHostedLineAcceptor(agentlink.HostedLineAcceptorFunc(func(aID, pGen string, fact agentlink.HostedLineFact) (bool, string) {
		if aID == agentID && fact.LineID == lineID && fact.CardID == cardID {
			return true, ""
		}
		return false, "rejected"
	}))
	sink := &testTelephonyEventSink{}
	server.SetTelephonyEventSink(sink)

	coreMux := http.NewServeMux()
	coreMux.Handle("/v1/agent/ws", server)
	coreHTTP := httptest.NewServer(coreMux)
	defer coreHTTP.Close()

	// 2. Session-0 hostedRendezvousHub wired directly into the sole agentlink.Client.
	hub := newHostedRendezvousHub(agentID)
	defer hub.DetachAll()

	wsURL := "ws" + strings.TrimPrefix(coreHTTP.URL, "http") + "/v1/agent/ws"
	clientCtx, clientCancel := context.WithCancel(context.Background())
	defer clientCancel()

	agentClient := agentlink.Client{
		URL:   wsURL,
		Token: agentToken,
		Hello: agentlink.Hello{
			SchemaVersion:     agentlink.SchemaVersion,
			AgentID:           agentID,
			ProcessGeneration: processGen,
		},
		Authenticator:     testDenyAKAAuth{},
		OperationTimeout:  5 * time.Second,
		HostedLines:       hub,
		HostedTelephony:   hub,
		HostedEvents:      hub,
		HostedReportEvery: 150 * time.Millisecond,
	}
	clientDone := make(chan error, 1)
	go func() {
		clientDone <- agentClient.Run(clientCtx)
	}()
	defer func() {
		clientCancel()
		<-clientDone
	}()

	waitUntilHosted(t, 5*time.Second, "agentlink client connected with hosted-telephony-v1", func() bool {
		st, ok := server.Status(agentID)
		if !ok || st.ProcessGeneration != processGen {
			return false
		}
		for _, capName := range st.Capabilities {
			if capName == agentlink.HostedTelephonyFeature {
				return true
			}
		}
		return false
	})

	// 3. Session-0 localManagementHandler exposing /v1/local/hosted/* with dedicated receive slots.
	caller := localManagementCaller{
		UserSID:             "S-1-5-21-1000-1001",
		GrantRevision:       "rev-aabbccdd",
		ServiceSession:      "sess-11223344",
		ConnectionAuthority: false,
		HardwareControl:     true,
	}
	mgmtHandler := &localManagementHandler{
		settings:           makeHostedTestConfig(agentID, agentToken, ""),
		session:            caller.ServiceSession,
		slots:              make(chan struct{}, 2),
		hostedReceiveSlots: make(chan struct{}, 4),
		enableLocalOps:     true,
		ops: localManagementOps{
			hostedHub: hub,
		},
	}
	pipeHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mgmtHandler.ServeHTTP(w, r.WithContext(withLocalManagementCaller(r.Context(), caller)))
	}))
	defer pipeHTTP.Close()

	// 4. Interactive desktop hostedRendezvousClient backed by durable outbox + operation store.
	tmpDir := t.TempDir()
	rawOutbox := newHostedInboundOutboxStore(
		filepath.Join(tmpDir, "outbox.dpapi"),
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	)
	clientCoreOutbox := newHostedClientCoreOutbox(rawOutbox)
	opStore := newHostedOperationJournalStore(
		filepath.Join(tmpDir, "ops.dpapi"),
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	)

	var (
		publishMu      sync.Mutex
		publishEnabled = true
		smsExecCalls   atomic.Int32
	)
	pubClient := newHostedRendezvousClient(hostedRendezvousClientConfig{
		ProcessRuntimeID: "winhost-e2e-proc",
		HostLabel:        "Office Win11",
		Transport:        &httpHostedRendezvousTransport{baseURL: pipeHTTP.URL, client: pipeHTTP.Client()},
		Outbox:           clientCoreOutbox,
		Operations:       opStore,
		ReportInterval:   100 * time.Millisecond,
		ReceiveWait:      500 * time.Millisecond,
		SnapshotInputs: func() (bool, []hosted.LocalRuntimeInput) {
			publishMu.Lock()
			enabled := publishEnabled
			publishMu.Unlock()
			if !enabled {
				return false, nil
			}
			return true, []hosted.LocalRuntimeInput{{
				RuntimeID:                 runtimeID,
				RuntimeGeneration:         "1",
				ReaderOwnershipGeneration: 7,
				SIMSessionGeneration:      42,
				CardID:                    cardID,
				ProviderKind:              telephony.ProviderWindowsLocalVoWiFi,
				DisplayName:               "London SIM",
				MSISDN:                    "+447700900777",
				HostLabel:                 "Office Win11",
				SMSReady:                  true,
				VoiceReady:                false,
			}}
		},
		ExecuteSMS: func(_ context.Context, req agentlink.TelephonyRequest) (telephony.SMSResult, error) {
			smsExecCalls.Add(1)
			return telephony.SMSResult{
				OperationID:    telephony.OperationID(req.OperationID),
				MessageID:      telephony.MessageID(req.MessageID),
				PartsSubmitted: 1,
				PartsTotal:     1,
				DeliveryState:  telephony.SMSDeliverySubmitted,
			}, nil
		},
	})
	pubClient.Start(clientCtx)
	defer pubClient.Close()

	// Verify Core observes hosted line publication and client receives hosted_line_ack.
	var livePresence agentlink.HostedLinePresence
	waitUntilHosted(t, 5*time.Second, "Core observes hosted line", func() bool {
		p, rErr := server.ResolveHostedLine(lineID, cardID)
		if rErr != nil || !p.SMSReady || p.Conflict {
			return false
		}
		livePresence = p
		return true
	})
	if livePresence.LineID != lineID || livePresence.HostLabel != "Office Win11" || livePresence.Fence.RuntimeID != runtimeID {
		t.Fatalf("unexpected live hosted line presence: %+v", livePresence)
	}
	waitUntilHosted(t, 5*time.Second, "interactive client receives hosted_line_ack", func() bool {
		st := pubClient.StatusSnapshot()
		return st.Attached && st.LastAck != nil && st.LastAck.Accepted
	})

	// 5. ObserveStatus round-trip through Session-0 pipe -> interactive client -> Core.
	obsResp, err := server.ExecuteHostedTelephony(context.Background(), agentID, processGen, agentlink.TelephonyRequest{
		SchemaVersion: agentlink.SchemaVersion,
		OperationID:   "op-obs-1",
		Action:        agentlink.TelephonyObserveStatus,
		LineID:        lineID,
		CardID:        cardID,
		Fence:         livePresence.Fence,
	})
	if err != nil {
		t.Fatalf("ExecuteHostedTelephony(observe_status) failed: %v", err)
	}
	if !obsResp.Accepted || !obsResp.SMSReady || obsResp.PresenceState != string(hosted.PresenceReady) {
		t.Fatalf("unexpected observe_status response: %+v", obsResp)
	}

	// 6. SendSMS round-trip + operation_id idempotency + operation_id reuse rejection + stale fence rejection.
	sendReq := agentlink.TelephonyRequest{
		SchemaVersion: agentlink.SchemaVersion,
		OperationID:   "op-sms-1",
		Action:        agentlink.TelephonySendSMS,
		LineID:        lineID,
		CardID:        cardID,
		Fence:         livePresence.Fence,
		MessageID:     "msg-sms-1",
		Recipient:     "+447700900123",
		Body:          "Hello over Session-0 rendezvous",
	}
	sendResp, err := server.ExecuteHostedTelephony(context.Background(), agentID, processGen, sendReq)
	if err != nil {
		t.Fatalf("ExecuteHostedTelephony(send_sms) failed: %v", err)
	}
	if !sendResp.Accepted || sendResp.SMSResult == nil || sendResp.SMSResult.PartsSubmitted != 1 {
		t.Fatalf("unexpected send_sms response: %+v", sendResp)
	}
	if got := smsExecCalls.Load(); got != 1 {
		t.Fatalf("expected 1 SMS execution, got %d", got)
	}

	// Identical OperationID retry MUST return cached outcome with ZERO second carrier send.
	dupResp, err := server.ExecuteHostedTelephony(context.Background(), agentID, processGen, sendReq)
	if err != nil {
		t.Fatalf("idempotent send_sms replay failed: %v", err)
	}
	if !dupResp.Accepted || smsExecCalls.Load() != 1 {
		t.Fatalf("expected idempotent cached reply without re-execution: resp=%+v calls=%d", dupResp, smsExecCalls.Load())
	}

	// Reused OperationID with different body MUST be rejected with operation_id_reused.
	reusedReq := sendReq
	reusedReq.Body = "Different body with same operation_id"
	reusedResp, err := server.ExecuteHostedTelephony(context.Background(), agentID, processGen, reusedReq)
	if err == nil || reusedResp.Accepted || reusedResp.Failure == nil || reusedResp.Failure.Code != "operation_id_reused" {
		t.Fatalf("expected operation_id_reused rejection, got resp=%+v err=%v", reusedResp, err)
	}
	if smsExecCalls.Load() != 1 {
		t.Fatalf("operation_id_reused must not invoke SMS executor, got calls=%d", smsExecCalls.Load())
	}

	// Stale runtime_generation fence MUST be rejected with generation_mismatch.
	staleReq := sendReq
	staleReq.OperationID = "op-sms-stale"
	staleReq.MessageID = "msg-sms-stale"
	staleReq.Fence.RuntimeGeneration = "999"
	staleResp, err := server.ExecuteHostedTelephony(context.Background(), agentID, processGen, staleReq)
	if err == nil || staleResp.Accepted || staleResp.Failure == nil || staleResp.Failure.Code != "generation_mismatch" {
		t.Fatalf("expected generation_mismatch rejection, got resp=%+v err=%v", staleResp, err)
	}
	if smsExecCalls.Load() != 1 {
		t.Fatalf("stale fence must not invoke SMS executor, got calls=%d", smsExecCalls.Load())
	}

	// 7. Durable inbound SMS outbox -> pipe event -> /v1/agent/ws telephony_event -> telephony_event_ack -> echo suppression.
	obsTime := time.Now().UTC().Truncate(time.Second)
	originID := hosted.DeriveOriginEventID(runtimeID, cardID, "carrier-ref-1", "+447700900555", obsTime, "OTP 482910")
	inserted, err := clientCoreOutbox.Enqueue(hosted.InboundSMSRecord{
		OriginEventID:    originID,
		OriginProducerID: runtimeID,
		LineID:           lineID,
		CardID:           cardID,
		Sender:           "+447700900555",
		Body:             "OTP 482910",
		ReceivedAt:       obsTime,
		Fence: hosted.ExecutionFence{
			AgentID:                   agentID,
			ProcessGeneration:         processGen,
			RuntimeID:                 runtimeID,
			RuntimeGeneration:         "1",
			ReaderOwnershipGeneration: 7,
			SIMSessionGeneration:      42,
			CardID:                    cardID,
			PublicationRevision:       livePresence.Fence.PublicationRevision,
		},
	})
	if err != nil || !inserted {
		t.Fatalf("Enqueue inbound SMS failed: inserted=%v err=%v", inserted, err)
	}
	pubClient.NotifyChange()

	waitUntilHosted(t, 5*time.Second, "Core receives telephony_event", func() bool {
		return sink.count() >= 1
	})
	receivedEvents := sink.snapshot()
	if receivedEvents[0].OriginEventID != originID || receivedEvents[0].Body != "OTP 482910" || receivedEvents[0].LineID != lineID {
		t.Fatalf("unexpected telephony_event delivered to Core: %+v", receivedEvents[0])
	}
	waitUntilHosted(t, 5*time.Second, "interactive outbox marks inbound SMS acked", func() bool {
		pending, pErr := clientCoreOutbox.Pending()
		return pErr == nil && len(pending) == 0
	})
	isEcho, err := clientCoreOutbox.IsLocalEcho(originID)
	if err != nil || !isEcho {
		t.Fatalf("expected IsLocalEcho(%q)=true after ACK tombstone retention, got %v err=%v", originID, isEcho, err)
	}

	// 8. Toggle publish_local_lines=false -> withdraws hosted lines (Lines:[]) & detaches.
	publishMu.Lock()
	publishEnabled = false
	publishMu.Unlock()
	pubClient.NotifyChange()

	waitUntilHosted(t, 5*time.Second, "Core removes hosted line on withdrawal", func() bool {
		_, rErr := server.ResolveHostedLine(lineID, cardID)
		return rErr != nil
	})
}

func TestHostedRendezvousSecurityAndAuthorization(t *testing.T) {
	const (
		secretToken = "super-secret-agent-token-must-never-leak-to-pipe"
		ctrlToken   = "super-secret-control-token-must-never-leak-to-pipe"
	)
	hub := newHostedRendezvousHub("win-sec-agent")
	handler := &localManagementHandler{
		settings:           makeHostedTestConfig("win-sec-agent", secretToken, ctrlToken),
		session:            "sess-sec-1",
		slots:              make(chan struct{}, 2),
		hostedReceiveSlots: make(chan struct{}, 2),
		enableLocalOps:     true,
		ops: localManagementOps{
			hostedHub: hub,
		},
	}

	postAs := func(caller localManagementCaller, hasCaller bool, path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "http://mdd-local"+path, bytes.NewReader(raw))
		if hasCaller {
			req = req.WithContext(withLocalManagementCaller(req.Context(), caller))
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		respStr := rec.Body.String()
		if strings.Contains(respStr, secretToken) || strings.Contains(respStr, ctrlToken) {
			t.Fatalf("secret leaked in response for %s: %s", path, respStr)
		}
		return rec
	}

	// 1. ConnectionAuthority-only delegate MUST be denied 403 hardware_control_forbidden on ALL 6 endpoints.
	connOnly := localManagementCaller{
		UserSID:             "S-1-5-21-9999",
		GrantRevision:       "rev-conn-only",
		ServiceSession:      "sess-sec-1",
		ConnectionAuthority: true,
		HardwareControl:     false,
	}
	for _, path := range []string{hostedRegisterPath, hostedReportPath, hostedReceivePath, hostedCompletePath, hostedEventPath, hostedDetachPath} {
		rec := postAs(connOnly, true, path, map[string]any{})
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "hardware_control_forbidden") {
			t.Fatalf("expected 403 hardware_control_forbidden for ConnectionAuthority-only on %s, got %d %s", path, rec.Code, rec.Body.String())
		}
	}

	hwCaller := localManagementCaller{
		UserSID:             "S-1-5-21-2000",
		GrantRevision:       "rev-hw-1",
		ServiceSession:      "sess-sec-1",
		ConnectionAuthority: false,
		HardwareControl:     true,
	}

	// 2. Register with publish_local_lines=false MUST fail closed with 403 hosted_publish_disabled.
	rec := postAs(hwCaller, true, hostedRegisterPath, localHostedRegisterRequest{
		RuntimeID:         "winhost-1",
		PublishLocalLines: false,
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "hosted_publish_disabled") {
		t.Fatalf("expected 403 hosted_publish_disabled, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Valid register succeeds and binds exact (CallerSID, GrantRevision, ServiceSession, RuntimeID, AttachmentID).
	rec = postAs(hwCaller, true, hostedRegisterPath, localHostedRegisterRequest{
		RuntimeID:         "winhost-1",
		PublishLocalLines: true,
		HostLabel:         "Desk",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 register, got %d %s", rec.Code, rec.Body.String())
	}
	var regResp localHostedRegisterResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil || regResp.AttachmentID == "" {
		t.Fatalf("invalid register response: %v %s", err, rec.Body.String())
	}

	// 4. Mismatched SID / GrantRevision / ServiceSession / RuntimeID / AttachmentID MUST all fail with 409 hosted_attachment_mismatch.
	wrongSID := hwCaller
	wrongSID.UserSID = "S-1-5-21-9999"
	wrongRev := hwCaller
	wrongRev.GrantRevision = "rev-hw-2"
	wrongSess := hwCaller
	wrongSess.ServiceSession = "sess-sec-2"

	mismatches := []struct {
		name   string
		caller localManagementCaller
		req    localHostedReportRequest
	}{
		{"wrong_sid", wrongSID, localHostedReportRequest{RuntimeID: "winhost-1", AttachmentID: regResp.AttachmentID, PublishLocalLines: true}},
		{"wrong_grant_rev", wrongRev, localHostedReportRequest{RuntimeID: "winhost-1", AttachmentID: regResp.AttachmentID, PublishLocalLines: true}},
		{"wrong_service_session", wrongSess, localHostedReportRequest{RuntimeID: "winhost-1", AttachmentID: regResp.AttachmentID, PublishLocalLines: true}},
		{"wrong_runtime_id", hwCaller, localHostedReportRequest{RuntimeID: "winhost-other", AttachmentID: regResp.AttachmentID, PublishLocalLines: true}},
		{"wrong_attachment_id", hwCaller, localHostedReportRequest{RuntimeID: "winhost-1", AttachmentID: "att-forged", PublishLocalLines: true}},
	}
	for _, tc := range mismatches {
		resp := postAs(tc.caller, true, hostedReportPath, tc.req)
		if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "hosted_attachment_mismatch") {
			t.Fatalf("%s: expected 409 hosted_attachment_mismatch, got %d %s", tc.name, resp.Code, resp.Body.String())
		}
	}
}

func TestHostedRendezvousDedicatedReceiveSlotIsolation(t *testing.T) {
	hub := newHostedRendezvousHub("win-slot-agent")
	defer hub.DetachAll()

	caller := localManagementCaller{
		UserSID:         "S-1-5-21-5000",
		GrantRevision:   "rev-slot",
		ServiceSession:  "sess-slot",
		HardwareControl: true,
	}
	handler := &localManagementHandler{
		settings:           makeHostedTestConfig("win-slot-agent", "", ""),
		session:            caller.ServiceSession,
		slots:              make(chan struct{}, 2),
		hostedReceiveSlots: make(chan struct{}, 4),
		enableLocalOps:     true,
		ops: localManagementOps{
			hostedHub: hub,
			status: func(context.Context) (agentcontrol.Snapshot, error) {
				return agentcontrol.Snapshot{State: agentcontrol.StateRunning}, nil
			},
			topology: func(context.Context) (agentlink.TopologySnapshot, error) {
				return agentlink.TopologySnapshot{ReaderCondition: agentlink.ReaderReady}, nil
			},
			dataGuardStatus: func(context.Context) (localDataGuardStatus, error) {
				return localDataGuardStatus{WFPEnforced: true, QuarantineActive: true}, nil
			},
			rescanReaders: func(context.Context) error { return nil },
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(withLocalManagementCaller(r.Context(), caller)))
	}))
	defer ts.Close()

	transport := &httpHostedRendezvousTransport{baseURL: ts.URL, client: ts.Client()}
	reg, err := transport.HostedRegister(context.Background(), localHostedRegisterRequest{
		RuntimeID:         "winhost-slots",
		PublishLocalLines: true,
	})
	if err != nil {
		t.Fatalf("HostedRegister failed: %v", err)
	}

	// Fill ALL 4 dedicated hostedReceiveSlots with blocking long-polls.
	pollCtx, pollCancel := context.WithCancel(context.Background())
	defer pollCancel()
	var pollWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			_, _ = transport.HostedReceive(pollCtx, localHostedReceiveRequest{
				RuntimeID:    "winhost-slots",
				AttachmentID: reg.AttachmentID,
				WaitMS:       5000,
			})
		}()
	}

	// Wait until all 4 hostedReceiveSlots are genuinely occupied.
	waitUntilHosted(t, 3*time.Second, "all 4 hosted receive slots occupied", func() bool {
		return len(handler.hostedReceiveSlots) == 4
	})

	// 5th concurrent hosted/receive MUST get 429 management_busy (dedicated pool full).
	overflowResp, err := transport.HostedReceive(context.Background(), localHostedReceiveRequest{
		RuntimeID:    "winhost-slots",
		AttachmentID: reg.AttachmentID,
		WaitMS:       200,
	})
	if err == nil || !strings.Contains(err.Error(), "management_busy") {
		t.Fatalf("expected 429 management_busy on 5th receive, got resp=%+v err=%v", overflowResp, err)
	}

	// WHILE all 4 hosted/receive long-polls are blocked, normal management RPCs
	// (/v1/local/status & /v1/local/readers/rescan) MUST succeed immediately with ZERO starvation!
	for i := 0; i < 6; i++ {
		resp, reqErr := ts.Client().Get(ts.URL + "/v1/local/status")
		if reqErr != nil {
			t.Fatalf("status request #%d failed while receive slots full: %v", i, reqErr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status request #%d got HTTP %d while receive slots full (starved!)", i, resp.StatusCode)
		}
		rescanResp, rescanErr := ts.Client().Post(ts.URL+"/v1/local/readers/rescan", "application/json", nil)
		if rescanErr != nil {
			t.Fatalf("rescan request #%d failed while receive slots full: %v", i, rescanErr)
		}
		_ = rescanResp.Body.Close()
		if rescanResp.StatusCode != http.StatusOK {
			t.Fatalf("rescan request #%d got HTTP %d while receive slots full (starved!)", i, rescanResp.StatusCode)
		}
	}

	pollCancel()
	hub.DetachAll()
	pollWG.Wait()
}

func TestHostedRendezvousCrashedAttachmentTTLExpiryAndDurableOpStore(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	hub := newHostedRendezvousHub("win-ttl-agent")
	hub.attachmentTTL = 2 * time.Second
	hub.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	caller := localManagementCaller{
		UserSID:         "S-1-5-21-7777",
		GrantRevision:   "rev-ttl",
		ServiceSession:  "sess-ttl",
		HardwareControl: true,
	}
	handler := &localManagementHandler{
		settings:           makeHostedTestConfig("win-ttl-agent", "", ""),
		session:            caller.ServiceSession,
		slots:              make(chan struct{}, 2),
		hostedReceiveSlots: make(chan struct{}, 2),
		enableLocalOps:     true,
		ops:                localManagementOps{hostedHub: hub},
	}

	doCall := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "http://mdd-local"+path, bytes.NewReader(raw))
		req = req.WithContext(withLocalManagementCaller(req.Context(), caller))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s failed: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec
	}

	var reg localHostedRegisterResponse
	_ = json.Unmarshal(doCall(hostedRegisterPath, localHostedRegisterRequest{
		RuntimeID:         "winhost-ttl",
		PublishLocalLines: true,
	}).Body.Bytes(), &reg)

	doCall(hostedReportPath, localHostedReportRequest{
		RuntimeID:           "winhost-ttl",
		AttachmentID:        reg.AttachmentID,
		PublishLocalLines:   true,
		PublicationRevision: 1,
		Lines: []agentlink.HostedLineFact{{
			LineID:                    "hosted-8944100000000000099",
			CardID:                    "8944100000000000099",
			ProviderKind:              string(telephony.ProviderWindowsLocalVoWiFi),
			RuntimeID:                 "winrt-ttl-1",
			RuntimeGeneration:         "1",
			ReaderOwnershipGeneration: 1,
			SIMSessionGeneration:      1,
			PublicationRevision:       1,
			PresenceState:             string(hosted.PresenceReady),
			SMSReady:                  true,
		}},
	})

	rep, ok := hub.HostedLineSnapshot("proc-ttl-1")
	if !ok || len(rep.Lines) != 1 {
		t.Fatalf("expected 1 active published line before TTL expiry, got ok=%v lines=%d", ok, len(rep.Lines))
	}

	// Simulate interactive GUI crash (no heartbeat/detach) past attachmentTTL.
	nowMu.Lock()
	now = now.Add(5 * time.Second)
	nowMu.Unlock()

	withdrawRep, ok := hub.HostedLineSnapshot("proc-ttl-1")
	if !ok || len(withdrawRep.Lines) != 0 {
		t.Fatalf("expected automatic withdrawal Lines:[] after TTL expiry, got ok=%v lines=%d", ok, len(withdrawRep.Lines))
	}
	// Subsequent snapshot without new publication returns ok=false (no spam).
	if _, okAgain := hub.HostedLineSnapshot("proc-ttl-1"); okAgain {
		t.Fatalf("expected idle HostedLineSnapshot to return ok=false after withdrawal sent")
	}

	// Verify durable hostedOperationJournalStore persists across reloads and detects operation_id reuse.
	opPath := filepath.Join(t.TempDir(), "hosted-ops.dpapi")
	passThrough := func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil }
	s1 := newHostedOperationJournalStore(opPath, passThrough, passThrough)
	rec := hosted.OperationRecord{
		OperationID:   "op-persist-1",
		Action:        string(agentlink.TelephonySendSMS),
		LineID:        "hosted-8944100000000000099",
		CardID:        "8944100000000000099",
		RequestDigest: hosted.ComputeSMSRequestDigest("hosted-8944100000000000099", "8944100000000000099", "+447700900123", "hi"),
		State:         hosted.OperationCompleted,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if _, claimed, err := s1.Claim(rec); err != nil || !claimed {
		t.Fatalf("Claim failed: claimed=%v err=%v", claimed, err)
	}
	s2 := newHostedOperationJournalStore(opPath, passThrough, passThrough)
	loaded, found, err := s2.Get("op-persist-1")
	if err != nil || !found || loaded.State != hosted.OperationCompleted {
		t.Fatalf("expected persisted operation record after reload, got found=%v rec=%+v err=%v", found, loaded, err)
	}
	diffRec := rec
	diffRec.RequestDigest = "different-digest"
	if _, _, err := s2.Claim(diffRec); err != hosted.ErrOperationIDReused {
		t.Fatalf("expected ErrOperationIDReused after reload, got %v", err)
	}
}
