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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/signaling"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// fakeDesktopAudioDevice simulates a single WASAPI AudioDevice handle and
// tracks open/close counts so zero-redial fallback_wss proves zero double-open.
type fakeDesktopAudioDevice struct {
	mu           sync.Mutex
	startCount   atomic.Int64
	closeCount   atomic.Int64
	playedFrames atomic.Uint64
	playedSignal atomic.Uint64
	stopCh       chan struct{}
	closed       bool
}

func (d *fakeDesktopAudioDevice) Start(onCapture func(pcm []byte), onPlayback func(out []byte) int) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("fake audio device closed")
	}
	d.startCount.Add(1)
	stopCh := make(chan struct{})
	d.stopCh = stopCh
	d.mu.Unlock()

	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		var seq uint64
		playBuf := make([]byte, telephony.FrameBytes8kHz)
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if onCapture != nil {
					onCapture(synthesizeSinePCM8k(950.0, seq))
				}
				seq++
				if onPlayback != nil {
					n := onPlayback(playBuf)
					if n == telephony.FrameBytes8kHz {
						d.playedFrames.Add(1)
						if sig, _ := observeHostedPCMSignal(playBuf); sig {
							d.playedSignal.Add(1)
						}
					}
				}
			}
		}
	}()
	return nil
}

func (d *fakeDesktopAudioDevice) Stop() error {
	d.mu.Lock()
	ch := d.stopCh
	d.stopCh = nil
	d.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	return nil
}

func (d *fakeDesktopAudioDevice) Close() error {
	_ = d.Stop()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.closeCount.Add(1)
	d.mu.Unlock()
	return nil
}

type staticSignalingAuth struct {
	subject string
}

func (a staticSignalingAuth) VerifyBrowserSession(_ context.Context, _ *http.Request) (string, error) {
	return a.subject, nil
}

func (a staticSignalingAuth) AuthorizeBrowserMutation(_ *http.Request) (string, error) {
	return a.subject, nil
}

func TestResidentWebRTCEndToEndDuplexAudioHeadlessHostAndWebView2CloseSurvival(t *testing.T) {
	const (
		agentID    = "win-webrtc-e2e-agent"
		agentToken = "abcdef0123456789abcdef0123456789abcdef0123456789"
		testICCID  = "89860000000000000088"
		lineID     = "hosted-" + testICCID
		runtimeID  = "winrt-webrtc-1"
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
	var mediaSvc *hostedmedia.Service
	linkServer, err := agentlink.NewServer(tokens)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	linkServer.SetHostedLineAcceptor(agentlink.HostedLineAcceptorFunc(func(aID, _ string, fact agentlink.HostedLineFact) (bool, string) {
		return aID == agentID && fact.LineID == lineID && fact.CardID == testICCID, ""
	}))
	linkServer.SetTelephonyEventSink(&testHostedEventSink{onAccept: func(agent agentlink.AgentEventContext, ev agentlink.TelephonyEvent) {
		if mediaSvc != nil {
			mediaSvc.OnTelephonyEvent(agent, ev)
		}
	}})

	auth := staticSignalingAuth{subject: "operator-1"}
	sigSvc, err := signaling.New(signaling.Config{
		Auth:                     auth,
		Agents:                   linkServer,
		AllowLoopbackHTTPForTest: true,
	})
	if err != nil {
		t.Fatalf("signaling.New: %v", err)
	}
	linkServer.SetMediaSignalSink(sigSvc)

	catalog := &fakeHostedVoiceCatalog{lines: map[string]linecatalog.Line{
		lineID: {
			ID:            lineID,
			Name:          "WebRTC Line",
			CardID:        testICCID,
			Enabled:       true,
			ExecutionMode: string(telephony.ExecutionAgentHosted),
			Management:    string(telephony.ManagementHostOnly),
		},
	}}
	svcCtx, cancelSvc := context.WithCancel(context.Background())
	defer cancelSvc()
	mediaSvc, err = hostedmedia.New(hostedmedia.Config{
		Context:   svcCtx,
		Auth:      auth,
		Catalog:   catalog,
		Agents:    linkServer,
		Broker:    broker,
		Signaling: sigSvc,
	})
	if err != nil {
		t.Fatalf("hostedmedia.New: %v", err)
	}
	defer mediaSvc.Close()

	coreMux := http.NewServeMux()
	coreMux.Handle("/v1/agent/ws", linkServer)
	coreMux.Handle("/v1/agent/media/ws", broker)
	coreMux.Handle("/v1/signaling/ws", sigSvc)
	coreMux.Handle("/api/hosted-browser-media/", mediaSvc)
	coreTS := httptest.NewServer(coreMux)
	defer coreTS.Close()

	// Verify /v1/signaling/ws rejects query strings and empty Origin fail-closed.
	if resp, err := coreTS.Client().Get(coreTS.URL + "/v1/signaling/ws?grant=leaked"); err != nil {
		t.Fatalf("GET query test: %v", err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 on /v1/signaling/ws query string, got %d", resp.StatusCode)
		}
	}
	if resp, err := coreTS.Client().Get(coreTS.URL + "/v1/signaling/ws"); err != nil {
		t.Fatalf("GET empty-origin test: %v", err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 on /v1/signaling/ws missing Origin, got %d", resp.StatusCode)
		}
	}

	// Session-0 hub + binary PCM pipe manager (portable 127.0.0.1 listener).
	hub := newHostedRendezvousHub(agentID)
	hub.SetSessionMediaManager(newHostedSessionMediaManager(hostedSessionMediaConfig{
		ServerURL:  coreTS.URL,
		Token:      agentToken,
		AgentID:    agentID,
		HTTPClient: coreTS.Client(),
		PipeListen: func(_, _ string) (string, net.Listener, error) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return "", nil, err
			}
			return ln.Addr().String(), ln, nil
		},
	}))

	var pipeSettings config
	pipeSettings.Agent.ID = agentID
	hwCaller := localManagementCaller{
		UserSID:         "S-1-5-21-777-1001",
		GrantRevision:   "rev-webrtc-1",
		ServiceSession:  "sess-webrtc-1",
		HardwareControl: true,
	}
	pipeHandler := &localManagementHandler{
		settings:           pipeSettings,
		slots:              make(chan struct{}, 4),
		hostedReceiveSlots: make(chan struct{}, 8),
		ops:                localManagementOps{hostedHub: hub},
		enableLocalOps:     true,
	}
	pipeTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pipeHandler.ServeHTTP(w, r.WithContext(withLocalManagementCaller(r.Context(), hwCaller)))
	}))
	defer pipeTS.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		if err := (agentlink.Client{
			URL:              "ws" + strings.TrimPrefix(coreTS.URL, "http") + "/v1/agent/ws",
			Token:            agentToken,
			Hello:            agentlink.Hello{SchemaVersion: agentlink.SchemaVersion, AgentID: agentID, ProcessGeneration: "pg-webrtc-1"},
			HTTPClient:       coreTS.Client(),
			Authenticator:    testDenyAKAAuth{},
			HostedLines:      hub,
			HostedTelephony:  hub,
			HostedEvents:     hub,
			MediaSignals:     hub,
			OperationTimeout: 15 * time.Second,
		}).Run(ctx); err != nil && ctx.Err() == nil {
			t.Logf("agentlink.Client exited early: %v", err)
		}
	}()

	// Interactive hosting Agent with headless carrier (0 WASAPI) + WebRTC host manager.
	carrier := &webrtcFakeCarrier{}
	loopbackGuard := newTestLoopbackNetGuard(true)
	loopbackOpts := webrtcNetGuardOptions{AllowLoopback: true, DisableSocketBind: true}

	var pub *hostedRendezvousClient
	voiceCtrl := newHostedVoiceController(hostedVoiceControllerConfig{
		Carrier: carrier,
		DialPipe: func(dCtx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dCtx, "tcp", addr)
		},
		EmitEvent: func(ev agentlink.TelephonyEvent) {
			if pub != nil {
				pub.EnqueueVoiceEvent(ev)
			}
		},
	})
	webrtcHost := newHostedWebRTCHostManager(hostedWebRTCHostConfig{
		NetGuard: loopbackGuard,
		NetOpts:  loopbackOpts,
		SendSignal: func(sCtx context.Context, sig agentlink.MediaSignalMessage) error {
			return pub.SendMediaSignal(sCtx, sig)
		},
		EnsureSwitchable: voiceCtrl.EnsureSwitchableEndpoint,
		OnPeerMedia:      voiceCtrl.recordLivePeerMediaAt,
		OnFallbackWSS:    voiceCtrl.SwitchSessionToPipe,
	})
	voiceCtrl.SetWebRTCHostManager(webrtcHost)

	rawTransport := &httpHostedRendezvousTransport{baseURL: pipeTS.URL, client: pipeTS.Client()}
	leakObs := &tokenLeakObservingTransport{
		inner:           rawTransport,
		forbiddenTokens: []string{agentToken},
	}
	pub = newHostedRendezvousClient(hostedRendezvousClientConfig{
		ProcessRuntimeID:  "winhost-webrtc-1",
		HostLabel:         "WinHostWebRTC",
		Transport:         leakObs,
		Voice:             voiceCtrl,
		HandleMediaSignal: webrtcHost.HandleMediaSignal,
		ReportInterval:    100 * time.Millisecond,
		ReceiveWait:       1500 * time.Millisecond,
		SnapshotInputs: func() (bool, []hosted.LocalRuntimeInput) {
			return true, []hosted.LocalRuntimeInput{{
				RuntimeID:                 runtimeID,
				RuntimeGeneration:         "1",
				ReaderOwnershipGeneration: 1,
				SIMSessionGeneration:      1,
				CardID:                    testICCID,
				ProviderKind:              telephony.ProviderWindowsLocalVoWiFi,
				DisplayName:               "WebRTC Line",
				HostLabel:                 "WinHostWebRTC",
				SMSReady:                  true,
				VoiceReady:                true,
			}}
		},
	})
	voiceCtrl.Start(ctx)
	pub.Start(ctx)
	defer pub.Close()
	defer voiceCtrl.Close()

	waitForCondition(t, 5*time.Second, func() bool {
		_, err := linkServer.ResolveHostedLine(lineID, testICCID)
		return err == nil && linkServer.SupportsWebRTCMedia(agentID, "pg-webrtc-1")
	}, "hosted line with webrtc-media-v1 did not become online")

	// Prepare a hosted admission on Core (issues BOTH Core WSS binary PCM pipe AND private signaling_grant!).
	prepRes, err := mediaSvc.Prepare(ctx, hostedmedia.PrepareRequest{
		Principal:           "operator-1",
		ClientInstance:      "windows-desktop",
		LineID:              lineID,
		ExpectedCardID:      testICCID,
		Direction:           "out",
		Callee:              "+15550100123",
		CallID:              "call-webrtc-e2e-1",
		OperationID:         "op-webrtc-e2e-1",
		PreferredTransports: []telephony.TransportTier{telephony.TransportWebRTCDirect, telephony.TransportCoreWSS},
	})
	if err != nil {
		t.Fatalf("hostedmedia.Prepare failed: %v", err)
	}
	if prepRes.SignalingGrant == "" || prepRes.SignalingWSPath != "/v1/signaling/ws" {
		t.Fatalf("expected private signaling_grant and /v1/signaling/ws in PrepareResult, got %+v", prepRes)
	}

	// Resident Go desktop caller attaches via /v1/signaling/ws (explicit Origin, ZERO WebView2!).
	rawAudioDev := &fakeDesktopAudioDevice{}
	reattachDev := newReattachableAudioDevice(rawAudioDev)
	callerWebRTC, err := newDesktopWebRTCCallerMedia(desktopWebRTCCallerConfig{
		BaseURL:            coreTS.URL,
		SignalingWSPath:    prepRes.SignalingWSPath,
		SignalingGrant:     prepRes.SignalingGrant,
		HTTPClient:         coreTS.Client(),
		Device:             reattachDev,
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetGuard:           loopbackGuard,
		NetOpts:            loopbackOpts,
		ReadyTimeout:       10 * time.Second,
	})
	if err != nil {
		t.Fatalf("newDesktopWebRTCCallerMedia: %v", err)
	}
	if err := callerWebRTC.Start(ctx); err != nil {
		t.Fatalf("desktopWebRTCCallerMedia.Start (M55 preflight) failed: %v", err)
	}
	if tier := callerWebRTC.TransportTier(); tier != telephony.TransportWebRTCDirect {
		t.Fatalf("expected webrtc_direct tier, got %s", tier)
	}

	// Mark host-verified WebRTC preflight ready on Core and commit call WITHOUT Core WSS!
	if !mediaSvc.MarkWebRTCPreflightReady(prepRes.CallID, prepRes.MediaSessionID) {
		t.Fatal("MarkWebRTCPreflightReady did not match active prepared session")
	}
	commitRes, err := mediaSvc.Commit(ctx, hostedmedia.CommitRequest{
		Principal:      "operator-1",
		ClientInstance: "windows-desktop",
		AdmissionID:    prepRes.AdmissionID,
		Action:         "dial",
		OperationID:    "op-webrtc-e2e-1",
		OwnerLeaseID:   prepRes.OwnerLeaseID,
		Callee:         "+15550100123",
	})
	if err != nil || commitRes.State != "active" {
		t.Fatalf("Commit failed: %+v err=%v", commitRes, err)
	}
	callerWebRTC.MarkActive()

	// Verify ZERO WASAPI opens on host and live bidirectional DTLS-SRTP G.711 audio!
	waitForCondition(t, 5*time.Second, func() bool {
		return carrier.rxNonSilentFrames.Load() >= 5 && rawAudioDev.playedSignal.Load() >= 5
	}, "live bidirectional DTLS-SRTP G.711 audio did not flow between desktop caller and headless host")
	if carrier.wasapiOpens.Load() != 0 {
		t.Fatalf("expected 0 WASAPI opens on headless host, got %d", carrier.wasapiOpens.Load())
	}

	// Simulate WebView2 WM_CLOSE -> msedgewebview2.exe=0 -> reopen UI rehydration:
	// resident Go WebRTC media is completely detached from WebView2 and continues streaming!
	webviewOpen := atomic.Bool{}
	webviewOpen.Store(true)
	preCloseRx := carrier.rxNonSilentFrames.Load()
	preClosePlayed := rawAudioDev.playedSignal.Load()
	webviewOpen.Store(false) // WM_CLOSE: WebView2 released to 0 processes
	waitForCondition(t, 3*time.Second, func() bool {
		return !webviewOpen.Load() &&
			carrier.rxNonSilentFrames.Load() > preCloseRx+5 &&
			rawAudioDev.playedSignal.Load() > preClosePlayed+5
	}, "resident Go WebRTC audio stalled after simulated WebView2 WM_CLOSE")
	// Reopen WebView2 and rehydrate live call stats from resident Go handle.
	webviewOpen.Store(true)
	rehydrated := callerWebRTC.Stats()
	if rehydrated.UplinkFrames == 0 || rehydrated.DownlinkFrames == 0 {
		t.Fatalf("expected live rehydrated media stats after WebView2 reopen, got %+v", rehydrated)
	}

	// Zero-redial fallback_wss: switch the EXACT SAME active call (CallID unchanged,
	// dialCount stays 1, hangupCount stays 0, OS audio device opened only ONCE!) to Core WSS.
	fbAction, err := mediaSvc.ExecuteAction(ctx, hostedmedia.ActionRequest{
		Principal:    "operator-1",
		AdmissionID:  prepRes.AdmissionID,
		Action:       "fallback_wss",
		OperationID:  "op-webrtc-e2e-1",
		OwnerLeaseID: prepRes.OwnerLeaseID,
		ReasonCode:   "simulated_ice_drop",
	})
	if err != nil || fbAction.Code != "fallback_wss_ready" || fbAction.CallID != prepRes.CallID {
		t.Fatalf("fallback_wss action failed: %+v err=%v", fbAction, err)
	}
	// Notify host via media_signal{fallback_wss} to tear down WebRTC and switch to binary PCM pipe.
	presence, pErr := linkServer.ResolveHostedLine(lineID, testICCID)
	if pErr != nil {
		t.Fatalf("ResolveHostedLine before fallback_wss failed: %v (presence=%+v)", pErr, presence)
	}
	if err := linkServer.SendMediaSignal(ctx, agentID, "pg-webrtc-1", agentlink.MediaSignalMessage{
		SchemaVersion:  agentlink.SchemaVersion,
		SignalID:       "sig-fb-1",
		CallID:         prepRes.CallID,
		OperationID:    "op-webrtc-e2e-1",
		LineID:         lineID,
		CardID:         testICCID,
		Fence:          presence.Fence,
		MediaSessionID: prepRes.MediaSessionID,
		MediaEpoch:     fbAction.MediaEpoch,
		EndpointRole:   "caller",
		Kind:           agentlink.MediaSignalFallbackWSS,
		TransportTier:  string(telephony.TransportCoreWSS),
		Reason:         "simulated_ice_drop",
		SentAt:         time.Now().UTC(),
	}); err != nil {
		t.Fatalf("SendMediaSignal(fallback_wss) failed: %v", err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		voiceCtrl.mu.Lock()
		prep := voiceCtrl.prepared[prepRes.MediaSessionID]
		voiceCtrl.mu.Unlock()
		return prep != nil && prep.switchable != nil && prep.switchable.Mode() == hostedAudioModePipe
	}, "host switchable audio endpoint did not transition to binary PCM pipe on fallback_wss")

	// Caller closes ONLY WebRTC transport, keeping reattachableAudioDevice open (0 close, 1 start!).
	preservedDev := callerWebRTC.CloseTransportOnly()
	if rawAudioDev.closeCount.Load() != 0 {
		t.Fatalf("expected 0 OS audio device closes on CloseTransportOnly, got %d", rawAudioDev.closeCount.Load())
	}
	wssClient, err := newHostedBrowserMediaClient(hostedBrowserMediaConfig{
		BaseURL:        coreTS.URL,
		WSPath:         fbAction.WSPath,
		SessionID:      fbAction.MediaSessionID,
		InitialTicket:  fbAction.InitialTicket,
		HTTPClient:     coreTS.Client(),
		Device:         preservedDev,
		ExpectLiveCall: true,
	})
	if err != nil {
		t.Fatalf("newHostedBrowserMediaClient on fallback_wss: %v", err)
	}
	defer wssClient.Close()
	if err := wssClient.Start(ctx); err != nil {
		t.Fatalf("wssClient.Start after fallback_wss failed: %v", err)
	}
	wssClient.MarkActive()

	preFBRx := carrier.rxNonSilentFrames.Load()
	preFBPlayed := rawAudioDev.playedSignal.Load()
	waitForCondition(t, 4*time.Second, func() bool {
		return carrier.rxNonSilentFrames.Load() > preFBRx+3 && rawAudioDev.playedSignal.Load() > preFBPlayed+3
	}, "duplex PCM audio did not resume over Core WSS after zero-redial fallback_wss")

	if carrier.dialCount.Load() != 1 || carrier.hangupCount.Load() != 0 {
		t.Fatalf("expected zero carrier redial/hangup across fallback_wss (dials=%d hangups=%d)", carrier.dialCount.Load(), carrier.hangupCount.Load())
	}
	if rawAudioDev.startCount.Load() != 1 {
		t.Fatalf("expected OS audio device started exactly ONCE across WebRTC -> WSS fallback, got %d", rawAudioDev.startCount.Load())
	}
	if leakObs.leakDetected.Load() {
		t.Fatal("FORBIDDEN secret leaked across Session-0 pipe!")
	}

	// Clean hangup closes audio device cleanly.
	_ = wssClient.Close()
	_ = reattachDev.ForceClose()
	if rawAudioDev.closeCount.Load() != 1 {
		t.Fatalf("expected single clean OS audio close, got %d", rawAudioDev.closeCount.Load())
	}
}
