package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/call"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/messaging"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/vowifi"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// --- Test Doubles for Portable Hosted Voice Host & Reducer Tests (-race) ---

func generateTestSineFrame(freqHz float64, amp int16) []byte {
	frame := make([]byte, telephony.FrameBytes8kHz)
	for i := 0; i < telephony.FrameSamples8kHz; i++ {
		sample := int16(float64(amp) * math.Sin(2*math.Pi*freqHz*float64(i)/float64(telephony.SampleRate8kHz)))
		binary.LittleEndian.PutUint16(frame[i*2:i*2+2], uint16(sample))
	}
	return frame
}

type fakeHostedVoiceCarrier struct {
	mu sync.Mutex

	wasapiOpens   atomic.Int64
	dialCalls     []string
	answerCalls   []string
	hangupCalls   []string
	dtmfSignals   []string
	probeCalls    atomic.Int64
	resetCalls    atomic.Int64
	uplinkFrames  atomic.Uint64
	uplinkSignals atomic.Uint64
	uplinkSilents atomic.Uint64

	hangupReturnsUnknown bool
	probeStatus          callsafety.CarrierProbeStatus
	resetReturnsIdle     bool

	activePump *headlessAudioPump
	stopToneCh chan struct{}
	wg         sync.WaitGroup
}

func (c *fakeHostedVoiceCarrier) startCarrierAudioPump(ep telephony.AudioEndpoint) error {
	c.stopCarrierAudioPump()
	tone := generateTestSineFrame(900, 14000)
	pump, err := newHeadlessAudioPump(context.Background(), ep, 1, func(frame []byte) error {
		c.uplinkFrames.Add(1)
		if sig, _ := observeHostedPCMSignal(frame); sig {
			c.uplinkSignals.Add(1)
		} else {
			c.uplinkSilents.Add(1)
		}
		return nil
	}, nil, nil)
	if err != nil {
		return err
	}
	stopCh := make(chan struct{})
	c.mu.Lock()
	c.activePump = pump
	c.stopToneCh = stopCh
	c.mu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				pump.DeliverDownlink(1, tone)
			}
		}
	}()
	return nil
}

func (c *fakeHostedVoiceCarrier) stopCarrierAudioPump() {
	c.mu.Lock()
	pump := c.activePump
	stopCh := c.stopToneCh
	c.activePump = nil
	c.stopToneCh = nil
	c.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	if pump != nil {
		_ = pump.Close()
	}
	c.wg.Wait()
}

func (c *fakeHostedVoiceCarrier) DialHosted(_ context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.DialResult, error) {
	if ep == nil {
		return telephony.DialResult{Code: telephony.DialOutcomeRejected}, errHostedAudioEndpointRequired
	}
	if err := c.startCarrierAudioPump(ep); err != nil {
		return telephony.DialResult{Code: telephony.DialOutcomeRejected}, err
	}
	c.mu.Lock()
	c.dialCalls = append(c.dialCalls, req.CallID)
	c.mu.Unlock()
	return telephony.DialResult{
		OperationID:    telephony.OperationID(req.OperationID),
		CallID:         telephony.CallID(req.CallID),
		MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
		Code:           telephony.DialOutcomeAdmitted,
	}, nil
}

func (c *fakeHostedVoiceCarrier) AnswerHosted(_ context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.AnswerResult, error) {
	if ep == nil {
		return telephony.AnswerResult{Code: telephony.AnswerOutcomePreAnswerFailed}, errHostedAudioEndpointRequired
	}
	if err := c.startCarrierAudioPump(ep); err != nil {
		return telephony.AnswerResult{Code: telephony.AnswerOutcomePreAnswerFailed}, err
	}
	c.mu.Lock()
	c.answerCalls = append(c.answerCalls, req.CallID)
	c.mu.Unlock()
	return telephony.AnswerResult{
		OperationID:    telephony.OperationID(req.OperationID),
		CallID:         telephony.CallID(req.CallID),
		MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
		Code:           telephony.AnswerOutcomeAccepted,
	}, nil
}

func (c *fakeHostedVoiceCarrier) RejectHosted(_ context.Context, _ agentlink.TelephonyRequest) error {
	return nil
}

func (c *fakeHostedVoiceCarrier) HangupHosted(_ context.Context, _, callID, _ string) (bool, error) {
	c.stopCarrierAudioPump()
	c.mu.Lock()
	c.hangupCalls = append(c.hangupCalls, callID)
	unk := c.hangupReturnsUnknown
	c.mu.Unlock()
	return unk, nil
}

func (c *fakeHostedVoiceCarrier) DTMFHosted(_ context.Context, _, _, signal string, _ int) error {
	c.mu.Lock()
	c.dtmfSignals = append(c.dtmfSignals, signal)
	c.mu.Unlock()
	return nil
}

func (c *fakeHostedVoiceCarrier) ProbeCarrierIdle(_ context.Context, _ string) (callsafety.CarrierProbeStatus, error) {
	c.probeCalls.Add(1)
	c.mu.Lock()
	st := c.probeStatus
	c.mu.Unlock()
	if st == "" {
		return callsafety.CarrierProbeIdle, nil
	}
	return st, nil
}

func (c *fakeHostedVoiceCarrier) ResetScopedCallHandle(_ context.Context, _, _ string) (bool, error) {
	c.resetCalls.Add(1)
	c.stopCarrierAudioPump()
	c.mu.Lock()
	ok := c.resetReturnsIdle
	c.mu.Unlock()
	return ok, nil
}

// tokenLeakObservingTransport wraps httpHostedRendezvousTransport to assert
// that ZERO Agent Bearer tokens or Core media_token values ever cross the local
// Session-0 <-> interactive management pipe.
type tokenLeakObservingTransport struct {
	inner            hostedRendezvousTransport
	forbiddenTokens  []string
	observedPipeSeen atomic.Bool
	leakDetected     atomic.Bool
}

func (t *tokenLeakObservingTransport) HostedRegister(ctx context.Context, req localHostedRegisterRequest) (localHostedRegisterResponse, error) {
	return t.inner.HostedRegister(ctx, req)
}
func (t *tokenLeakObservingTransport) HostedReport(ctx context.Context, req localHostedReportRequest) (localHostedReportResponse, error) {
	return t.inner.HostedReport(ctx, req)
}
func (t *tokenLeakObservingTransport) HostedReceive(ctx context.Context, req localHostedReceiveRequest) (localHostedReceiveResponse, error) {
	resp, err := t.inner.HostedReceive(ctx, req)
	if err == nil && resp.Pending {
		if resp.MediaPipe != nil {
			t.observedPipeSeen.Store(true)
		}
		if resp.Request != nil && resp.Request.MediaToken != "" {
			t.leakDetected.Store(true)
		}
		for _, tok := range t.forbiddenTokens {
			if tok != "" && resp.MediaPipe != nil &&
				(strings.Contains(resp.MediaPipe.PipeName, tok) || strings.Contains(resp.MediaPipe.PipeSecretHex, tok)) {
				t.leakDetected.Store(true)
			}
		}
	}
	return resp, err
}
func (t *tokenLeakObservingTransport) HostedComplete(ctx context.Context, req localHostedCompleteRequest) (localHostedCompleteResponse, error) {
	return t.inner.HostedComplete(ctx, req)
}
func (t *tokenLeakObservingTransport) HostedEvent(ctx context.Context, req localHostedEventRequest) (localHostedEventResponse, error) {
	return t.inner.HostedEvent(ctx, req)
}
func (t *tokenLeakObservingTransport) HostedSignal(ctx context.Context, req localHostedSignalRequest) (localHostedSignalResponse, error) {
	raw, _ := json.Marshal(req)
	for _, tok := range t.forbiddenTokens {
		if tok != "" && strings.Contains(string(raw), tok) {
			t.leakDetected.Store(true)
		}
	}
	return t.inner.HostedSignal(ctx, req)
}
func (t *tokenLeakObservingTransport) HostedDetach(ctx context.Context, req localHostedDetachRequest) (localHostedDetachResponse, error) {
	return t.inner.HostedDetach(ctx, req)
}

func TestHostedVoiceRenewLeasePriorityOverSlowDispatch(t *testing.T) {
	const (
		agentID   = "win-prio-agent"
		testICCID = "89860000000000000066"
		lineID    = "hosted-" + testICCID
		runtimeID = "winrt-prio-1"
	)
	hub := newHostedRendezvousHub(agentID)
	hub.HostedLineSnapshot("proc-prio-1")

	pipeCaller := localManagementCaller{
		UserSID:         "S-1-5-21-2000",
		GrantRevision:   "rev-1",
		ServiceSession:  "sess-prio",
		HardwareControl: true,
	}
	mgmtHandler := &localManagementHandler{
		settings:           makeHostedTestConfig(agentID, "0123456789abcdef0123456789abcdef0123456789abcdef", ""),
		session:            pipeCaller.ServiceSession,
		slots:              make(chan struct{}, 2),
		hostedReceiveSlots: make(chan struct{}, defaultHostedReceiveSlotCapacity),
		enableLocalOps:     true,
		ops:                localManagementOps{hostedHub: hub},
	}
	pipeHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !mgmtHandler.serveHostedRendezvousEndpoint(r.Context(), w, r, pipeCaller, true) {
			http.NotFound(w, r)
		}
	}))
	defer pipeHTTP.Close()

	slowEntered := make(chan struct{})
	releaseSlow := make(chan struct{})
	carrier := &fakeHostedVoiceCarrier{}
	voiceCtrl := newHostedVoiceController(hostedVoiceControllerConfig{Carrier: carrier})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := newHostedRendezvousClient(hostedRendezvousClientConfig{
		ProcessRuntimeID: "win-prio-proc",
		HostLabel:        "PrioHost",
		Transport:        &httpHostedRendezvousTransport{baseURL: pipeHTTP.URL, client: pipeHTTP.Client()},
		Voice:            voiceCtrl,
		ReportInterval:   100 * time.Millisecond,
		ReceiveWait:      1 * time.Second,
		SnapshotInputs: func() (bool, []hosted.LocalRuntimeInput) {
			return true, []hosted.LocalRuntimeInput{{
				RuntimeID:                 runtimeID,
				RuntimeGeneration:         "1",
				ReaderOwnershipGeneration: 1,
				SIMSessionGeneration:      1,
				CardID:                    testICCID,
				ProviderKind:              telephony.ProviderWindowsLocalVoWiFi,
				SMSReady:                  true,
				VoiceReady:                true,
			}}
		},
		ExecuteSMS: func(ctx context.Context, req agentlink.TelephonyRequest) (telephony.SMSResult, error) {
			close(slowEntered)
			select {
			case <-releaseSlow:
			case <-ctx.Done():
			}
			return telephony.SMSResult{
				OperationID:   telephony.OperationID(req.OperationID),
				MessageID:     telephony.MessageID(req.MessageID),
				DeliveryState: telephony.SMSDeliverySubmitted,
			}, nil
		},
	})
	client.Start(ctx)
	defer client.Close()

	// Wait for registration & publication.
	deadline := time.Now().Add(4 * time.Second)
	for {
		if st := client.StatusSnapshot(); st.Attached && st.PublicationRevision > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for priority test attachment")
		}
		time.Sleep(25 * time.Millisecond)
	}

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   agentID,
		ProcessGeneration:         "proc-prio-1",
		RuntimeID:                 runtimeID,
		RuntimeGeneration:         "1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    testICCID,
		PublicationRevision:       client.StatusSnapshot().PublicationRevision,
	}

	// Start a slow send_sms that blocks until releaseSlow is closed.
	slowDone := make(chan agentlink.TelephonyResponse, 1)
	go func() {
		slowDone <- hub.ExecuteTelephony(ctx, agentlink.TelephonyRequest{
			SchemaVersion: agentlink.SchemaVersion,
			OperationID:   "op-slow-sms-1",
			Action:        agentlink.TelephonySendSMS,
			LineID:        lineID,
			CardID:        testICCID,
			Fence:         fence,
			MessageID:     "msg-slow-1",
			Recipient:     "+447700900444",
			Body:          "slow payload",
		})
	}()
	select {
	case <-slowEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("slow send_sms never started")
	}

	// While send_sms is completely blocked, renew_lease MUST complete rapidly!
	start := time.Now()
	renewResp := hub.ExecuteTelephony(ctx, agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     "op-renew-fast-1",
		Action:          agentlink.TelephonyRenewLease,
		LineID:          lineID,
		CardID:          testICCID,
		Fence:           fence,
		CallID:          "call-nonexistent",
		RenewalSeq:      2,
		LeaseTTLSeconds: 15,
	})
	elapsed := time.Since(start)
	if !renewResp.Accepted {
		t.Fatalf("renew_lease failed while slow op in flight: %+v", renewResp)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("renew_lease was stalled by slow dispatch: %v", elapsed)
	}
	close(releaseSlow)
	<-slowDone
}

func TestHostedVoiceInteractiveLeaseExpiryHangupAndQuarantineReconciler(t *testing.T) {
	const (
		testICCID = "89860000000000000077"
		lineID    = "hosted-" + testICCID
		callID    = "hcall-expiry-1"
	)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	carrier := &fakeHostedVoiceCarrier{
		hangupReturnsUnknown: true, // forces ending_unknown quarantine on physical hangup!
		probeStatus:          callsafety.CarrierProbeStillActive,
		resetReturnsIdle:     true,
	}
	var eventsMu sync.Mutex
	var events []agentlink.TelephonyEvent

	// Create a paired TCP pipe so PrepareMedia succeeds, then KILL the pipe mid-call!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	secret, secretHex, err := generatePCMPipeSecret()
	if err != nil {
		t.Fatalf("generatePCMPipeSecret: %v", err)
	}
	srvCh := make(chan *hostedPCMPipeServer, 1)
	go func() {
		srv, _ := acceptHostedPCMPipeServer(context.Background(), ln, secret, 1)
		srvCh <- srv
	}()

	vc := newHostedVoiceController(hostedVoiceControllerConfig{
		Carrier: carrier,
		DialPipe: func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		},
		EmitEvent: func(ev agentlink.TelephonyEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		},
		Guard:      callsafety.NewHostLeaseGuard(),       // 15s lease TTL
		Reconciler: callsafety.NewQuarantineReconciler(), // 3s probe / 45s hard ceiling
		Now:        getNow,
	})
	defer vc.Close()

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "win-wd-agent",
		ProcessGeneration:         "proc-wd-1",
		RuntimeID:                 "winrt-wd-1",
		RuntimeGeneration:         "1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    testICCID,
		PublicationRevision:       1,
	}

	prepResp := vc.HandleVoiceRequest(context.Background(), agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     "op-prep-wd",
		Action:          agentlink.TelephonyPrepareMedia,
		LineID:          lineID,
		CardID:          testICCID,
		Fence:           fence,
		MediaSessionID:  "msess-wd-1",
		CanaryChallenge: "canary-wd-1",
	}, &localHostedMediaPipeOffer{
		MediaSessionID:  "msess-wd-1",
		PipeName:        ln.Addr().String(),
		PipeSecretHex:   secretHex,
		CanaryChallenge: "canary-wd-1",
		AudioFormat:     telephony.PCM8kMono20ms(),
	})
	if !prepResp.Accepted {
		t.Fatalf("prepare failed: %+v", prepResp)
	}
	pipeSrv := <-srvCh

	dialResp := vc.HandleVoiceRequest(context.Background(), agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     "op-dial-wd",
		Action:          agentlink.TelephonyDial,
		LineID:          lineID,
		CardID:          testICCID,
		Fence:           fence,
		CallID:          callID,
		MediaSessionID:  "msess-wd-1",
		Callee:          "+447700900555",
		LeaseTTLSeconds: 15,
	}, nil)
	if !dialResp.Accepted {
		t.Fatalf("dial failed: %+v", dialResp)
	}

	// Simulate Session-0 + binary PCM pipe dying abruptly mid-call!
	_ = pipeSrv.Close()

	// At T+14s, lease is not yet expired.
	advance(14 * time.Second)
	vc.StepWatchdog(context.Background())
	carrier.mu.Lock()
	hCount := len(carrier.hangupCalls)
	carrier.mu.Unlock()
	if hCount != 0 {
		t.Fatalf("hangup fired too early at T+14s: %d", hCount)
	}

	// At T+15s, interactive HostLeaseGuard MUST fire physical carrier hangup
	// even though Session-0 & PCM pipe are dead!
	advance(1 * time.Second)
	vc.StepWatchdog(context.Background())
	carrier.mu.Lock()
	hCount = len(carrier.hangupCalls)
	carrier.mu.Unlock()
	if hCount != 1 {
		t.Fatalf("expected 1 physical carrier hangup at T+15s, got %d", hCount)
	}
	if !vc.IsLineQuarantined(lineID) {
		t.Fatal("expected line to enter ending_unknown quarantine after unconfirmed hangup")
	}

	// Step through 3s probe intervals: carrier remains still_active -> up to 3 teardown retries,
	// then at hard ceiling (45s after entering quarantine) scoped call-handle reset runs and
	// resolves quarantine cleanly to ended_reconciled + Ready!
	for step := 0; step < 16; step++ {
		vc.StepWatchdog(context.Background())
		if !vc.IsLineQuarantined(lineID) {
			break
		}
		advance(3 * time.Second)
	}
	if vc.IsLineQuarantined(lineID) {
		t.Fatal("expected quarantine to self-heal within 45s hard ceiling")
	}
	if carrier.probeCalls.Load() == 0 {
		t.Fatal("expected active carrier-idle probes during quarantine")
	}
	if carrier.resetCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 scoped handle reset at 45s hard ceiling, got %d", carrier.resetCalls.Load())
	}

	eventsMu.Lock()
	var sawEndingUnknown, sawReconciled bool
	for _, ev := range events {
		if ev.Kind == agentlink.TelephonyEventCallStateChanged && ev.CallState == "ending_unknown" {
			sawEndingUnknown = true
		}
		if ev.Kind == agentlink.TelephonyEventCallStateChanged && ev.CallState == "ended_reconciled" && ev.Reconciled && ev.DiagnosticCode == callsafety.DiagnosticTerminationReconciledByReset {
			sawReconciled = true
		}
	}
	eventsMu.Unlock()
	if !sawEndingUnknown || !sawReconciled {
		t.Fatalf("expected ending_unknown and ended_reconciled events; got endingUnknown=%v reconciled=%v", sawEndingUnknown, sawReconciled)
	}
}

func TestHostedVoiceAtomicLocalVsRemoteElectionAnsweredElsewhere(t *testing.T) {
	const (
		testICCID = "89860000000000000088"
		lineID    = "hosted-" + testICCID
		callID    = "sip-incoming-88"
	)
	carrier := &fakeHostedVoiceCarrier{}
	var eventsMu sync.Mutex
	var events []agentlink.TelephonyEvent

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	secret, secretHex, _ := generatePCMPipeSecret()
	go func() {
		srv, _ := acceptHostedPCMPipeServer(context.Background(), ln, secret, 1)
		if srv != nil {
			defer srv.Close()
			<-srv.Done()
		}
	}()

	vc := newHostedVoiceController(hostedVoiceControllerConfig{
		Carrier: carrier,
		DialPipe: func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		},
		EmitEvent: func(ev agentlink.TelephonyEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		},
	})
	defer vc.Close()

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "win-elect-agent",
		ProcessGeneration:         "proc-elect-1",
		RuntimeID:                 "winrt-elect-1",
		RuntimeGeneration:         "1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    testICCID,
		PublicationRevision:       1,
	}

	// 1. Incoming SIP call arrives on host.
	vc.ObserveIncomingRinging(lineID, testICCID, fence, callID, "inc-ev-88", "+447700900888")

	// 2. Remote caller prepares media while ringing.
	prepResp := vc.HandleVoiceRequest(context.Background(), agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     "op-prep-88",
		Action:          agentlink.TelephonyPrepareMedia,
		LineID:          lineID,
		CardID:          testICCID,
		Fence:           fence,
		CallID:          callID,
		IncomingEventID: "inc-ev-88",
		MediaSessionID:  "msess-88",
		CanaryChallenge: "can-88",
	}, &localHostedMediaPipeOffer{
		MediaSessionID:  "msess-88",
		PipeName:        ln.Addr().String(),
		PipeSecretHex:   secretHex,
		CanaryChallenge: "can-88",
		AudioFormat:     telephony.PCM8kMono20ms(),
	})
	if !prepResp.Accepted {
		t.Fatalf("prepare_media failed: %+v", prepResp)
	}

	// 3. Local physical user answers 50ms BEFORE remote answer arrives!
	won, code := vc.TryClaimLocalIncoming(lineID, testICCID, fence, callID, "inc-ev-88")
	if !won || code != telephony.AnswerOutcomeAccepted {
		t.Fatalf("local physical user claim failed: won=%v code=%q", won, code)
	}

	// 4. Racing remote Answer arrives -> MUST return answered_elsewhere and NEVER
	// call carrier.AnswerHosted or carrier.HangupHosted!
	ansResp := vc.HandleVoiceRequest(context.Background(), agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     "op-ans-remote-88",
		Action:          agentlink.TelephonyAnswer,
		LineID:          lineID,
		CardID:          testICCID,
		Fence:           fence,
		CallID:          callID,
		IncomingEventID: "inc-ev-88",
		MediaSessionID:  "msess-88",
		LeaseTTLSeconds: 15,
	}, nil)
	if ansResp.Accepted {
		t.Fatalf("remote answer must NOT succeed after local user won: %+v", ansResp)
	}
	if ansResp.CallPhase != "answered_elsewhere" || ansResp.AnswerResult == nil || ansResp.AnswerResult.Code != telephony.AnswerOutcomeAnsweredElsewhere {
		t.Fatalf("expected answered_elsewhere typed result, got %+v", ansResp)
	}
	if ansResp.Failure == nil || ansResp.Failure.Code != "answered_elsewhere" {
		t.Fatalf("expected answered_elsewhere RemoteError, got %+v", ansResp.Failure)
	}
	carrier.mu.Lock()
	ansCount := len(carrier.answerCalls)
	hCount := len(carrier.hangupCalls)
	carrier.mu.Unlock()
	if ansCount != 0 || hCount != 0 {
		t.Fatalf("loser remote answer touched carrier: answers=%d hangups=%d", ansCount, hCount)
	}

	// 5. Verify incoming_call + answered_elsewhere events were emitted for Core.
	eventsMu.Lock()
	var sawIncoming, sawAnsweredElsewhere bool
	for _, ev := range events {
		if ev.Kind == agentlink.TelephonyEventIncomingCall && ev.CallID == callID {
			sawIncoming = true
		}
		if ev.Kind == agentlink.TelephonyEventCallStateChanged && ev.CallState == "answered_elsewhere" {
			sawAnsweredElsewhere = true
		}
	}
	eventsMu.Unlock()
	if !sawIncoming || !sawAnsweredElsewhere {
		t.Fatalf("expected incoming_call + answered_elsewhere events; got incoming=%v answeredElsewhere=%v", sawIncoming, sawAnsweredElsewhere)
	}
}

func TestWindowsClientCoreReducersShadowTraceParity(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	// 1. clientcore/vowifi Windows profile: preserves disabled rekey (0/0), applies
	// deterministic Windows jitter, preserves carrier Retry-After holdoff across
	// manual retry, and enforces PIN lock guard.
	sup := newWindowsVoWiFiSupervisor(vowifi.RekeyPolicy{ChildRekeyMinutes: 0, IKERekeyMinutes: 0}, func(uint64) float64 { return 0.5 })
	d := sup.Step(vowifi.Event{Kind: vowifi.EventEnableRequested}, now)
	if d.Action != vowifi.ActionStartAttempt || d.Rekey.ChildRekeyMinutes != 0 || d.Rekey.IKERekeyMinutes != 0 {
		t.Fatalf("unexpected enable directive: %+v", d)
	}
	attempt1 := d.AttemptID
	d = sup.Step(vowifi.Event{
		Kind:       vowifi.EventAttemptFailed,
		AttemptID:  attempt1,
		Failure:    vowifi.FailureCarrierHoldoff,
		ErrorCode:  "sip_503",
		RetryAfter: 45 * time.Second,
	}, now)
	if d.Action != vowifi.ActionScheduleWake || !d.WakeAt.Equal(now.Add(45*time.Second)) {
		t.Fatalf("expected 45s carrier holdoff, got %+v", d)
	}
	// Manual retry during carrier holdoff MUST preserve holdoff!
	d = sup.Step(vowifi.Event{Kind: vowifi.EventManualRetry}, now.Add(10*time.Second))
	if d.Action != vowifi.ActionScheduleWake || !d.WakeAt.Equal(now.Add(45*time.Second)) {
		t.Fatalf("manual retry violated carrier Retry-After holdoff: %+v", d)
	}
	// After holdoff expires, start attempt 2 -> PIN required -> blocks until PIN unlocked.
	d = sup.Step(vowifi.Event{Kind: vowifi.EventTimerFired}, now.Add(46*time.Second))
	if d.Action != vowifi.ActionStartAttempt {
		t.Fatalf("expected start attempt after holdoff, got %+v", d)
	}
	d = sup.Step(vowifi.Event{Kind: vowifi.EventAttemptFailed, AttemptID: d.AttemptID, Failure: vowifi.FailurePINRequired, ErrorCode: "sim_pin_required"}, now.Add(47*time.Second))
	if d.Action != vowifi.ActionRequirePINUnlock || !sup.State().PINLocked {
		t.Fatalf("expected PIN lock halt, got %+v", d)
	}
	d = sup.Step(vowifi.Event{Kind: vowifi.EventManualRetry}, now.Add(48*time.Second))
	if d.Action != vowifi.ActionRequirePINUnlock {
		t.Fatalf("manual retry must not bypass PIN lock: %+v", d)
	}
	d = sup.Step(vowifi.Event{Kind: vowifi.EventPINUnlocked}, now.Add(49*time.Second))
	if d.Action != vowifi.ActionStartAttempt {
		t.Fatalf("expected restart after PIN unlock, got %+v", d)
	}

	// 2. clientcore/call: 40s-ringing call transitioning to active must NOT immediately
	// trigger peer-media silence hangup; local_user call is immune to Core disconnect.
	guard := callsafety.NewHostLeaseGuard()
	reconciler := callsafety.NewQuarantineReconciler()
	st := call.NewLeaseState("hosted-89860000000000000099", "a1", "pg1", "rt1", "1")
	st, dir := call.Reduce(guard, reconciler, st, call.Event{
		Kind: call.EventOutboundAdmit, CallID: "c-40s", OperationID: "op-40s", MediaSessionID: "m-40s", OwnerScope: callsafety.OwnerScopeRemoteCore,
	}, now)
	if !dir.Admitted {
		t.Fatalf("expected outbound admit: %+v", dir)
	}
	// Renew every 5s during 40s ring.
	for i := uint64(2); i <= 9; i++ {
		tRing := now.Add(time.Duration(i-1) * 5 * time.Second)
		st, _ = call.Reduce(guard, reconciler, st, call.Event{Kind: call.EventLeaseRenewed, CallID: "c-40s", RenewalSeq: i}, tRing)
	}
	tConnect := now.Add(40 * time.Second)
	st, _ = call.Reduce(guard, reconciler, st, call.Event{Kind: call.EventCallConnected, CallID: "c-40s"}, tConnect)
	// 1 second after answer, ActivatedAt is fresh so watchdog MUST NOT hang up!
	st, dir = call.Reduce(guard, reconciler, st, call.Event{Kind: call.EventTick}, tConnect.Add(1*time.Second))
	if dir.Action != callsafety.ActionNone {
		t.Fatalf("40s-ring false hangup regression: %+v", dir)
	}

	// 3. clientcore/messaging: malformed post-dispatch JSON stays dispatched_uncertain
	// and blocks unconfirmed resend for ALL outstanding uncertain operation IDs!
	rec := newWindowsMessagingReconciler(messaging.NewMemoryStore())
	_, _, created, err := rec.PrepareDispatch(messaging.PrepareRequest{
		OperationID: "sms-op-1",
		MessageID:   "sms-msg-1",
		LineID:      "hosted-89860000000000000099",
		CardID:      "89860000000000000099",
		Recipient:   "+447700900999",
		Body:        "verify code 1234",
	}, now)
	if err != nil || !created {
		t.Fatalf("PrepareDispatch 1 failed: created=%v err=%v", created, err)
	}
	intent, err := rec.ReconcileRawOutcomeJSON("sms-op-1", []byte("{corrupt"), nil, false, now.Add(time.Second))
	if err != nil {
		t.Fatalf("ReconcileRawOutcomeJSON failed: %v", err)
	}
	if intent.State != messaging.IntentDispatchedUncertain || !intent.PossiblyDispatched {
		t.Fatalf("malformed JSON must stay dispatched_uncertain, got %+v", intent)
	}
	// Duplicate resend without explicit confirmation MUST be blocked!
	_, outstanding, _, dupErr := rec.PrepareDispatch(messaging.PrepareRequest{
		OperationID: "sms-op-2",
		MessageID:   "sms-msg-2",
		LineID:      "hosted-89860000000000000099",
		CardID:      "89860000000000000099",
		Recipient:   "+447700900999",
		Body:        "verify code 1234",
	}, now.Add(2*time.Second))
	if !errors.Is(dupErr, messaging.ErrUncertainDuplicateBlocked) || len(outstanding) != 1 || outstanding[0] != "sms-op-1" {
		t.Fatalf("expected uncertain duplicate block listing sms-op-1; got err=%v outstanding=%v", dupErr, outstanding)
	}
}
