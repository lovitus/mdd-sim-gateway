//go:build !darwin

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// --- Desktop Caller Test Doubles (!darwin: desktopmedia caller E2E tests) ---

type fakeHostedVoiceCatalog struct {
	mu    sync.Mutex
	lines map[string]linecatalog.Line
}

func (c *fakeHostedVoiceCatalog) Get(id string) (linecatalog.Line, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	line, ok := c.lines[id]
	if !ok {
		return linecatalog.Line{}, errors.New("not found")
	}
	return line, nil
}

type fakeHostedBrowserAuth struct {
	principal string
}

func (a fakeHostedBrowserAuth) VerifyBrowserSession(_ context.Context, _ *http.Request) (string, error) {
	return a.principal, nil
}

func (a fakeHostedBrowserAuth) AuthorizeBrowserMutation(_ *http.Request) (string, error) {
	return a.principal, nil
}

type fakeHostedVoiceAudioDevice struct {
	mu           sync.Mutex
	closed       bool
	stopCh       chan struct{}
	wg           sync.WaitGroup
	playedFrames atomic.Uint64
	playedSignal atomic.Uint64
}

func newFakeHostedVoiceAudioDevice() *fakeHostedVoiceAudioDevice {
	return &fakeHostedVoiceAudioDevice{stopCh: make(chan struct{})}
}

func (d *fakeHostedVoiceAudioDevice) Start(onCapture func([]byte), onPlayback func([]byte) int) error {
	tone := generateTestSineFrame(600, 12000)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		playBuf := make([]byte, telephony.FrameBytes8kHz)
		for {
			select {
			case <-d.stopCh:
				return
			case <-ticker.C:
				onCapture(tone)
				n := onPlayback(playBuf)
				if n == telephony.FrameBytes8kHz {
					d.playedFrames.Add(1)
					if sig, _ := observeHostedPCMSignal(playBuf); sig {
						d.playedSignal.Add(1)
					}
				}
			}
		}
	}()
	return nil
}

func (d *fakeHostedVoiceAudioDevice) Stop() error {
	return d.Close()
}

func (d *fakeHostedVoiceAudioDevice) Close() error {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.stopCh)
	}
	d.mu.Unlock()
	d.wg.Wait()
	return nil
}

type testHostedEventSink struct {
	onAccept func(agent agentlink.AgentEventContext, ev agentlink.TelephonyEvent)
}

func (s *testHostedEventSink) AcceptTelephonyEvent(_ context.Context, agent agentlink.AgentEventContext, ev agentlink.TelephonyEvent) agentlink.TelephonyEventDisposition {
	if s.onAccept != nil {
		s.onAccept(agent, ev)
	}
	return agentlink.TelephonyEventDisposition{Accepted: true, CoreMessageID: "core-ev-" + ev.OriginEventID}
}

func TestHostedVoiceEndToEndCanaryDuplexPCMAndMuteLiveness(t *testing.T) {
	const (
		agentID    = "win-voice-e2e-agent"
		agentToken = "0123456789abcdef0123456789abcdef0123456789abcdef"
		testICCID  = "89860000000000000055"
		lineID     = "hosted-" + testICCID
		runtimeID  = "winrt-voice-e2e-1"
	)

	tokens := agentlink.TokenResolverFunc(func(_ context.Context, id string) (string, error) {
		if id == agentID {
			return agentToken, nil
		}
		return "", errors.New("unknown agent")
	})

	broker, err := agentmedia.NewBroker(tokens, nil, 16)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}

	var hostedSvc *hostedmedia.Service
	sink := &testHostedEventSink{onAccept: func(agent agentlink.AgentEventContext, ev agentlink.TelephonyEvent) {
		if hostedSvc != nil {
			hostedSvc.OnTelephonyEvent(agent, ev)
		}
	}}

	alServer, err := agentlink.NewServer(tokens)
	if err != nil {
		t.Fatalf("agentlink.NewServer: %v", err)
	}
	alServer.SetHostedLineAcceptor(agentlink.HostedLineAcceptorFunc(func(aID, _ string, fact agentlink.HostedLineFact) (bool, string) {
		if aID == agentID && fact.LineID == lineID && fact.CardID == testICCID {
			return true, ""
		}
		return false, "rejected"
	}))
	alServer.SetTelephonyEventSink(sink)

	catalog := &fakeHostedVoiceCatalog{
		lines: map[string]linecatalog.Line{
			lineID: {
				ID:            lineID,
				Name:          "Win Hosted Voice",
				Enabled:       true,
				CardID:        testICCID,
				ExecutionMode: string(telephony.ExecutionAgentHosted),
				Management:    string(telephony.ManagementHostOnly),
			},
		},
	}

	svcCtx, cancelSvc := context.WithCancel(context.Background())
	defer cancelSvc()
	hostedSvc, err = hostedmedia.New(hostedmedia.Config{
		Context:         svcCtx,
		Auth:            fakeHostedBrowserAuth{principal: "operator-1"},
		Catalog:         catalog,
		Agents:          alServer,
		Broker:          broker,
		LeaseTTL:        6 * time.Second,
		RenewEvery:      300 * time.Millisecond,
		ProgressTimeout: 4 * time.Second,
		WatchdogEvery:   100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("hostedmedia.New: %v", err)
	}
	defer hostedSvc.Close()

	mux := http.NewServeMux()
	mux.Handle("/v1/agent/ws", alServer)
	mux.Handle("/v1/agent/media/ws", broker)
	mux.Handle("/api/hosted-browser-media/", hostedSvc)
	coreHTTP := httptest.NewServer(mux)
	defer coreHTTP.Close()

	// Session-0 hostedRendezvousHub + hostedSessionMediaManager (using 127.0.0.1 TCP pipe for portable -race test).
	hub := newHostedRendezvousHub(agentID)
	mediaMgr := newHostedSessionMediaManager(hostedSessionMediaConfig{
		ServerURL:  strings.Replace(coreHTTP.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:      agentToken,
		AgentID:    agentID,
		HTTPClient: coreHTTP.Client(),
		PipeListen: func(_, _ string) (string, net.Listener, error) {
			ln, lErr := net.Listen("tcp", "127.0.0.1:0")
			if lErr != nil {
				return "", nil, lErr
			}
			return ln.Addr().String(), ln, nil
		},
	})
	hub.SetSessionMediaManager(mediaMgr)
	defer mediaMgr.CloseAll()

	// Local management HTTP pipe simulator.
	pipeCaller := localManagementCaller{
		UserSID:         "S-1-5-21-1000",
		GrantRevision:   "rev-1",
		ServiceSession:  "sess-1",
		HardwareControl: true,
	}
	mgmtHandler := &localManagementHandler{
		settings:           makeHostedTestConfig(agentID, agentToken, ""),
		session:            pipeCaller.ServiceSession,
		slots:              make(chan struct{}, 2),
		hostedReceiveSlots: make(chan struct{}, defaultHostedReceiveSlotCapacity),
		enableLocalOps:     true,
		ops: localManagementOps{
			hostedHub: hub,
		},
	}
	pipeHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !mgmtHandler.serveHostedRendezvousEndpoint(r.Context(), w, r, pipeCaller, true) {
			http.NotFound(w, r)
		}
	}))
	defer pipeHTTP.Close()

	// Connect Session-0 agentlink.Client to Core.
	alCtx, cancelAL := context.WithCancel(context.Background())
	defer cancelAL()
	alClient := agentlink.Client{
		URL:   strings.Replace(coreHTTP.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token: agentToken,
		Hello: agentlink.Hello{
			SchemaVersion:     agentlink.SchemaVersion,
			AgentID:           agentID,
			ProcessGeneration: "proc-voice-e2e-1",
		},
		Authenticator:     testDenyAKAAuth{},
		OperationTimeout:  5 * time.Second,
		HTTPClient:        coreHTTP.Client(),
		HostedLines:       hub,
		HostedTelephony:   hub,
		HostedEvents:      hub,
		HostedReportEvery: 150 * time.Millisecond,
	}
	alDone := make(chan error, 1)
	go func() { alDone <- alClient.Run(alCtx) }()
	defer func() {
		cancelAL()
		<-alDone
	}()

	// Interactive side: hostedVoiceController + hostedRendezvousClient.
	carrier := &fakeHostedVoiceCarrier{}
	defer carrier.stopCarrierAudioPump()

	var pubClient *hostedRendezvousClient
	voiceCtrl := newHostedVoiceController(hostedVoiceControllerConfig{
		Carrier: carrier,
		DialPipe: func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		},
		EmitEvent: func(ev agentlink.TelephonyEvent) {
			if pubClient != nil {
				pubClient.EnqueueVoiceEvent(ev)
			}
		},
		TickInterval: 100 * time.Millisecond,
	})
	voiceCtrl.Start(svcCtx)
	defer voiceCtrl.Close()

	obsTransport := &tokenLeakObservingTransport{
		inner:           &httpHostedRendezvousTransport{baseURL: pipeHTTP.URL, client: pipeHTTP.Client()},
		forbiddenTokens: []string{agentToken},
	}
	pubClient = newHostedRendezvousClient(hostedRendezvousClientConfig{
		ProcessRuntimeID: "win-desktop-proc-1",
		HostLabel:        "WinDesktop-E2E",
		Transport:        obsTransport,
		Voice:            voiceCtrl,
		ReportInterval:   150 * time.Millisecond,
		ReceiveWait:      1 * time.Second,
		SnapshotInputs: func() (bool, []hosted.LocalRuntimeInput) {
			return true, []hosted.LocalRuntimeInput{{
				RuntimeID:                 runtimeID,
				RuntimeGeneration:         "1",
				ReaderOwnershipGeneration: 1,
				SIMSessionGeneration:      2,
				CardID:                    testICCID,
				ProviderKind:              telephony.ProviderWindowsLocalVoWiFi,
				DisplayName:               "Win Hosted Voice",
				MSISDN:                    "+8613800000055",
				HostLabel:                 "WinDesktop-E2E",
				SMSReady:                  true,
				VoiceReady:                true,
			}}
		},
	})
	pubClient.Start(svcCtx)
	defer pubClient.Close()

	// Wait until Core sees the hosted line as VoiceReady.
	deadline := time.Now().Add(8 * time.Second)
	for {
		presence, rErr := alServer.ResolveHostedLine(lineID, testICCID)
		if rErr == nil && presence.VoiceReady && presence.PresenceState == string(hosted.PresenceReady) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for hosted voice line readiness (last err=%v)", rErr)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Step 1: Prepare hosted outbound admission.
	prep, err := hostedSvc.Prepare(svcCtx, hostedmedia.PrepareRequest{
		Principal:      "operator-1",
		ClientInstance: "win-caller",
		LineID:         lineID,
		ExpectedCardID: testICCID,
		Direction:      "out",
		Callee:         "+447700900333",
	})
	if err != nil {
		t.Fatalf("hostedSvc.Prepare: %v", err)
	}
	if !obsTransport.observedPipeSeen.Load() {
		t.Fatal("expected Session-0 to hand off a dedicated per-call PCM pipe offer")
	}
	if obsTransport.leakDetected.Load() {
		t.Fatal("SECURITY VIOLATION: Agent Bearer or media_token crossed Session-0 management pipe")
	}
	if carrier.wasapiOpens.Load() != 0 {
		t.Fatalf("expected 0 WASAPI opens on hosted host, got %d", carrier.wasapiOpens.Load())
	}

	// Step 2: Connect caller media client to /api/hosted-browser-media/{id}/ws
	// and verify TRUE end-to-end duplex canary (browser -> Core -> Session-0 ->
	// PCM pipe -> interactive hostedPCMPipeEndpoint -> PCM pipe -> Session-0 -> Core -> browser)
	// BEFORE dial is ever committed!
	callerDev := newFakeHostedVoiceAudioDevice()
	callerMedia, err := newHostedBrowserMediaClient(hostedBrowserMediaConfig{
		BaseURL:          coreHTTP.URL,
		WSPath:           prep.WSPath,
		SessionID:        prep.MediaSessionID,
		InitialTicket:    prep.InitialTicket,
		SessionCookie:    "test-session",
		HTTPClient:       coreHTTP.Client(),
		Device:           callerDev,
		EvidenceInterval: 80 * time.Millisecond,
		ReadyTimeout:     8 * time.Second,
	})
	if err != nil {
		t.Fatalf("newHostedBrowserMediaClient: %v", err)
	}
	defer callerMedia.Close()

	if err := callerMedia.Start(svcCtx); err != nil {
		t.Fatalf("end-to-end pre-admission canary failed: %v (stats=%+v)", err, callerMedia.Stats())
	}
	if len(carrier.dialCalls) != 0 {
		t.Fatalf("carrier dial must NOT fire before commit; got %v", carrier.dialCalls)
	}
	if carrier.uplinkFrames.Load() != 0 {
		t.Fatalf("canary frames leaked into carrier uplink before commit: %d", carrier.uplinkFrames.Load())
	}

	// Step 3: Commit dial -> bilateral flush + live duplex synthetic non-silent PCM!
	commitRes, err := hostedSvc.Commit(svcCtx, hostedmedia.CommitRequest{
		Principal:    "operator-1",
		AdmissionID:  prep.AdmissionID,
		Action:       "dial",
		OperationID:  "op-dial-e2e-1",
		OwnerLeaseID: prep.OwnerLeaseID,
		Callee:       "+447700900333",
	})
	if err != nil {
		t.Fatalf("hostedSvc.Commit(dial): %v", err)
	}
	if commitRes.State != "active" {
		t.Fatalf("commit state = %q, want active", commitRes.State)
	}
	callerMedia.MarkActive()

	// Wait for live duplex non-silent PCM frames on BOTH caller and carrier sides!
	pcmDeadline := time.Now().Add(5 * time.Second)
	for {
		if carrier.uplinkSignals.Load() >= 3 && callerDev.playedSignal.Load() >= 3 {
			break
		}
		if time.Now().After(pcmDeadline) {
			t.Fatalf("live duplex PCM not observed: carrierUplinkSig=%d callerPlayedSig=%d",
				carrier.uplinkSignals.Load(), callerDev.playedSignal.Load())
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Step 4: Mute caller -> verify 320B zero-filled silence frames keep flowing
	// and Core 300ms renew_lease keeps call alive across >2 renewal intervals!
	callerMedia.SetMuted(true)
	silentBefore := carrier.uplinkSilents.Load()
	time.Sleep(800 * time.Millisecond)
	if carrier.uplinkSilents.Load() <= silentBefore {
		t.Fatalf("expected muted zero-filled 320B PCM frames to keep flowing as liveness")
	}
	snap, err := hostedSvc.Get("operator-1", prep.AdmissionID)
	if err != nil || snap.State != "active" {
		t.Fatalf("expected active call kept alive while muted, got snap=%+v err=%v", snap, err)
	}

	// Step 5: Send DTMF & Hangup cleanly.
	if _, err := hostedSvc.ExecuteAction(svcCtx, hostedmedia.ActionRequest{
		Principal:      "operator-1",
		AdmissionID:    prep.AdmissionID,
		Action:         "dtmf",
		OperationID:    "op-dtmf-e2e-1",
		OwnerLeaseID:   prep.OwnerLeaseID,
		DTMFSignal:     "5",
		DTMFDurationMS: 120,
	}); err != nil {
		t.Fatalf("DTMF action failed: %v", err)
	}
	carrier.mu.Lock()
	gotDTMF := append([]string(nil), carrier.dtmfSignals...)
	carrier.mu.Unlock()
	if len(gotDTMF) != 1 || gotDTMF[0] != "5" {
		t.Fatalf("unexpected carrier DTMF: %v", gotDTMF)
	}

	if _, err := hostedSvc.ExecuteAction(svcCtx, hostedmedia.ActionRequest{
		Principal:    "operator-1",
		AdmissionID:  prep.AdmissionID,
		Action:       "hangup",
		OperationID:  "op-hangup-e2e-1",
		OwnerLeaseID: prep.OwnerLeaseID,
		ReasonCode:   "user_hangup",
	}); err != nil {
		t.Fatalf("Hangup action failed: %v", err)
	}
	carrier.mu.Lock()
	gotHangups := append([]string(nil), carrier.hangupCalls...)
	carrier.mu.Unlock()
	if len(gotHangups) == 0 {
		t.Fatal("expected physical carrier hangup call")
	}
}
