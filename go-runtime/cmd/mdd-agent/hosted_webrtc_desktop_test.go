package main

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
	"github.com/pion/webrtc/v4"
)

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestWebRTCNetGuardExcludesIsolated4GInterfacesAndFailsClosed(t *testing.T) {
	var (
		mu       sync.Mutex
		snapshot = []webrtcNetInterfaceInfo{
			// Windows WWAN interfaces (IF_TYPE_WWANPP=243 / IF_TYPE_WWANPP2=244)
			{
				Name:          "Cellular",
				Index:         11,
				Description:   "Qualcomm Snapdragon X55 5G Mobile Broadband",
				WindowsIfType: windowsIfTypeWWANPP,
				IsUp:          true,
				Addrs:         []net.IP{net.ParseIP("10.188.0.12")},
			},
			{
				Name:          "WWAN-Backup",
				Index:         12,
				Description:   "Generic Cellular Adapter",
				WindowsIfType: windowsIfTypeWWANPP2,
				IsUp:          true,
				Addrs:         []net.IP{net.ParseIP("10.188.0.13")},
			},
			// Linux linuxdataguard InterfaceGroup 0x4d4444 + cellular driver + vhci_hcd
			{
				Name:             "wwan0",
				Index:            21,
				LinuxNetdevGroup: linuxMDDInterfaceGroup,
				Driver:           "cdc_mbim",
				IsUp:             true,
				Addrs:            []net.IP{net.ParseIP("10.189.0.14")},
			},
			{
				Name:   "eth_modem0",
				Index:  22,
				Driver: "qmi_wwan",
				IsUp:   true,
				Addrs:  []net.IP{net.ParseIP("10.189.0.15")},
			},
			{
				Name:             "usb0",
				Index:            23,
				ExplicitIsolated: true,
				IsUp:             true,
				Addrs:            []net.IP{net.ParseIP("10.189.0.16")},
			},
			// macOS darwinmodem / cellular interfaces
			{
				Name:  "pdp_ip0",
				Index: 31,
				IsUp:  true,
				Addrs: []net.IP{net.ParseIP("10.190.0.17")},
			},
			{
				Name:  "ppp0",
				Index: 32,
				IsUp:  true,
				Addrs: []net.IP{net.ParseIP("10.190.0.18")},
			},
			// Approved non-4G Wi-Fi interface
			{
				Name:  "en0",
				Index: 4,
				IsUp:  true,
				Addrs: []net.IP{net.ParseIP("192.0.2.10"), net.ParseIP("2001:db8::10")},
			},
		}
		boundTo []string
		bindErr error
	)

	guard := newWebRTCNetGuardWithHooks(
		func() ([]webrtcNetInterfaceInfo, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]webrtcNetInterfaceInfo, len(snapshot))
			copy(out, snapshot)
			return out, nil
		},
		func(pref webrtcNetInterfaceInfo, _, _ string, _ syscall.RawConn) error {
			mu.Lock()
			defer mu.Unlock()
			boundTo = append(boundTo, pref.Name)
			return bindErr
		},
	)

	policy := guard.Policy(webrtcNetGuardOptions{})
	if !policy.RequireApprovedInterface {
		t.Fatal("expected RequireApprovedInterface=true when AllowLoopback=false")
	}

	// Every isolated 4G interface across Windows, Linux, and macOS MUST be denied.
	for _, isolatedName := range []string{"Cellular", "WWAN-Backup", "wwan0", "eth_modem0", "usb0", "pdp_ip0", "ppp0"} {
		if policy.InterfaceFilter(isolatedName) {
			t.Fatalf("expected isolated 4G interface %q to be rejected by InterfaceFilter", isolatedName)
		}
	}
	if !policy.InterfaceFilter("en0") {
		t.Fatal("expected approved non-4G interface en0 to pass InterfaceFilter")
	}

	// Every IP owned by an isolated 4G interface MUST be denied.
	for _, isolatedIP := range []string{"10.188.0.12", "10.188.0.13", "10.189.0.14", "10.189.0.15", "10.189.0.16", "10.190.0.17", "10.190.0.18"} {
		if policy.LocalIPFilter(net.ParseIP(isolatedIP)) {
			t.Fatalf("expected isolated 4G IP %s to be rejected by LocalIPFilter", isolatedIP)
		}
	}
	if !policy.LocalIPFilter(net.ParseIP("192.0.2.10")) {
		t.Fatal("expected approved non-4G IPv4 192.0.2.10 to pass LocalIPFilter")
	}
	if !policy.LocalIPFilter(net.ParseIP("2001:db8::10")) {
		t.Fatal("expected approved non-4G IPv6 2001:db8::10 to pass LocalIPFilter")
	}

	// Socket binding MUST bind to the approved non-4G interface en0.
	if err := policy.BindSocketControl("udp4", "198.51.100.20:3478", nil); err != nil {
		t.Fatalf("BindSocketControl failed unexpectedly: %v", err)
	}
	mu.Lock()
	if len(boundTo) != 1 || boundTo[0] != "en0" {
		mu.Unlock()
		t.Fatalf("expected socket bind to en0, got %v", boundTo)
	}
	// If OS bind fails while an isolated 4G interface exists, MUST fail closed (even on EPERM).
	bindErr = syscall.EPERM
	mu.Unlock()
	if err := policy.BindSocketControl("udp4", "198.51.100.20:3478", nil); !errors.Is(err, webrtcendpoint.ErrNetworkIsolated) {
		t.Fatalf("expected ErrNetworkIsolated on bind EPERM with active isolated 4G NIC, got %v", err)
	}

	// Drop Wi-Fi leaving ONLY isolated 4G interfaces up -> fail closed everywhere!
	mu.Lock()
	bindErr = nil
	snapshot = snapshot[:len(snapshot)-1]
	mu.Unlock()

	if policy.InterfaceFilter("en0") {
		t.Fatal("expected dropped en0 to be rejected")
	}
	if policy.LocalIPFilter(net.ParseIP("192.0.2.10")) {
		t.Fatal("expected LocalIPFilter to fail closed when zero approved non-4G interfaces remain")
	}
	if err := policy.BindSocketControl("udp4", "198.51.100.20:3478", nil); !errors.Is(err, webrtcendpoint.ErrNetworkIsolated) {
		t.Fatalf("expected ErrNetworkIsolated when only 4G WWAN interfaces remain, got %v", err)
	}
}

type recordingSignalSink struct {
	mu      sync.Mutex
	signals []agentlink.MediaSignalMessage
	notify  chan agentlink.MediaSignalMessage
}

func newRecordingSignalSink() *recordingSignalSink {
	return &recordingSignalSink{notify: make(chan agentlink.MediaSignalMessage, 32)}
}

func (s *recordingSignalSink) AcceptAgentSignal(_ context.Context, _ agentlink.AgentEventContext, sig agentlink.MediaSignalMessage) {
	s.mu.Lock()
	s.signals = append(s.signals, sig)
	s.mu.Unlock()
	select {
	case s.notify <- sig:
	default:
	}
}

func TestSession0MediaSignalRelayZeroTokenLeakAndRenewLeasePriority(t *testing.T) {
	const (
		agentID    = "win-sig-relay-agent"
		agentToken = "fedcba9876543210fedcba9876543210fedcba9876543210"
		testICCID  = "89860000000000000071"
		lineID     = "hosted-" + testICCID
		runtimeID  = "winrt-sig-1"
	)

	tokens := agentlink.TokenResolverFunc(func(_ context.Context, id string) (string, error) {
		if id == agentID {
			return agentToken, nil
		}
		return "", errors.New("unknown agent")
	})

	linkServer, err := agentlink.NewServer(tokens)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	linkServer.SetHostedLineAcceptor(agentlink.HostedLineAcceptorFunc(func(aID, _ string, fact agentlink.HostedLineFact) (bool, string) {
		return aID == agentID && fact.LineID == lineID && fact.CardID == testICCID, ""
	}))
	sink := newRecordingSignalSink()
	linkServer.SetMediaSignalSink(sink)

	coreMux := http.NewServeMux()
	coreMux.Handle("/v1/agent/ws", linkServer)
	coreTS := httptest.NewServer(coreMux)
	defer coreTS.Close()

	hub := newHostedRendezvousHub(agentID)
	var pipeSettings config
	pipeSettings.Agent.ID = agentID

	hwCaller := localManagementCaller{
		UserSID:         "S-1-5-21-999-1001",
		GrantRevision:   "rev-sig-1",
		ServiceSession:  "sess-sig-1",
		HardwareControl: true,
	}
	connOnlyCaller := localManagementCaller{
		UserSID:             "S-1-5-21-999-1002",
		GrantRevision:       "rev-sig-2",
		ServiceSession:      "sess-sig-1",
		ConnectionAuthority: true,
		HardwareControl:     false,
	}
	pipeHandler := &localManagementHandler{
		settings:           pipeSettings,
		slots:              make(chan struct{}, 4),
		hostedReceiveSlots: make(chan struct{}, 8),
		ops:                localManagementOps{hostedHub: hub},
		enableLocalOps:     true,
	}
	var activeCaller atomic.Value
	activeCaller.Store(hwCaller)
	pipeTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := activeCaller.Load().(localManagementCaller)
		pipeHandler.ServeHTTP(w, r.WithContext(withLocalManagementCaller(r.Context(), c)))
	}))
	defer pipeTS.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clientDone := make(chan error, 1)
	go func() {
		clientDone <- (agentlink.Client{
			URL:              "ws" + strings.TrimPrefix(coreTS.URL, "http") + "/v1/agent/ws",
			Token:            agentToken,
			Hello:            agentlink.Hello{SchemaVersion: agentlink.SchemaVersion, AgentID: agentID, ProcessGeneration: "pg-sig-1"},
			HTTPClient:       coreTS.Client(),
			Authenticator:    testDenyAKAAuth{},
			HostedLines:      hub,
			HostedTelephony:  hub,
			HostedEvents:     hub,
			MediaSignals:     hub,
			OperationTimeout: 15 * time.Second,
		}).Run(ctx)
	}()

	waitForCondition(t, 5*time.Second, func() bool {
		return linkServer.SupportsWebRTCMedia(agentID, "pg-sig-1")
	}, "Session-0 did not advertise webrtc-media-v1")

	rawTransport := &httpHostedRendezvousTransport{baseURL: pipeTS.URL, client: pipeTS.Client()}
	leakObs := &tokenLeakObservingTransport{
		inner:           rawTransport,
		forbiddenTokens: []string{agentToken},
	}

	// Register and publish one hosted line manually to test strict queue priority.
	reg, err := leakObs.HostedRegister(ctx, localHostedRegisterRequest{
		RuntimeID:         "winhost-sig",
		PublishLocalLines: true,
		HostLabel:         "TestHost",
	})
	if err != nil || !reg.OK {
		t.Fatalf("HostedRegister failed: %+v err=%v", reg, err)
	}
	if _, err := leakObs.HostedReport(ctx, localHostedReportRequest{
		RuntimeID:           "winhost-sig",
		AttachmentID:        reg.AttachmentID,
		PublishLocalLines:   true,
		PublicationRevision: 1,
		Lines: []agentlink.HostedLineFact{{
			LineID:                    lineID,
			CardID:                    testICCID,
			ProviderKind:              string(telephony.ProviderWindowsLocalVoWiFi),
			RuntimeID:                 runtimeID,
			RuntimeGeneration:         "1",
			ReaderOwnershipGeneration: 1,
			SIMSessionGeneration:      1,
			PublicationRevision:       1,
			DisplayName:               "SigLine",
			HostLabel:                 "TestHost",
			PresenceState:             string(hosted.PresenceReady),
			SMSReady:                  true,
			VoiceReady:                true,
			TTLSeconds:                60,
		}},
	}); err != nil {
		t.Fatalf("HostedReport failed: %v", err)
	}

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   agentID,
		ProcessGeneration:         "pg-sig-1",
		RuntimeID:                 runtimeID,
		RuntimeGeneration:         "1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    testICCID,
		PublicationRevision:       1,
	}

	makeSignal := func() agentlink.MediaSignalMessage {
		return agentlink.MediaSignalMessage{
			SchemaVersion:    agentlink.SchemaVersion,
			SignalID:         newHostedRandomToken("csig"),
			CallID:           "call-prio-1",
			OperationID:      "op-prio-1",
			LineID:           lineID,
			CardID:           testICCID,
			Fence:            fence,
			MediaSessionID:   "ms-prio-1",
			MediaEpoch:       1,
			EndpointRole:     "caller",
			Kind:             agentlink.MediaSignalICECandidate,
			Candidate:        "candidate:1 1 UDP 2122252543 192.0.2.50 50000 typ host",
			SDPMid:           "0",
			UsernameFragment: "ufrag1",
			SentAt:           time.Now().UTC(),
		}
	}

	// Verify live Core WS -> agentlink.Client -> Session-0 hub media_signal relay
	// with a paced frame (staying strictly within agentlink's 4-slot signalSlots cap).
	if err := linkServer.SendMediaSignal(ctx, agentID, "pg-sig-1", makeSignal()); err != nil {
		t.Fatalf("SendMediaSignal[0] failed: %v", err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return hub.active != nil && len(hub.active.signalQueue) == 1
	}, "initial WS media_signal frame did not enqueue on hub")

	// Deterministically fill the remaining 19 low-priority media_signal backlog
	// directly on the Session-0 hub BEFORE enqueuing high-priority renew_lease
	// (avoids hitting agentlink's intentional 4-slot burst backpressure on 2-vCPU CI).
	for i := 1; i < 20; i++ {
		hub.HandleMediaSignal(ctx, makeSignal())
	}
	waitForCondition(t, 3*time.Second, func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return hub.active != nil && len(hub.active.signalQueue) == 20
	}, "20 media_signal frames did not enqueue on hub")

	// Now issue high-priority renew_lease asynchronously — MUST jump ahead of all 20 signals!
	renewDone := make(chan agentlink.TelephonyResponse, 1)
	go func() {
		renewDone <- hub.ExecuteTelephony(ctx, agentlink.TelephonyRequest{
			SchemaVersion:  agentlink.SchemaVersion,
			OperationID:    "op-renew-prio",
			Action:         agentlink.TelephonyRenewLease,
			LineID:         lineID,
			CardID:         testICCID,
			Fence:          fence,
			CallID:         "call-prio-1",
			MediaSessionID: "ms-prio-1",
			RenewalSeq:     2,
		})
	}()
	waitForCondition(t, 2*time.Second, func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return hub.active != nil && len(hub.active.highQueue) == 1
	}, "renew_lease did not enqueue on highQueue")

	firstRecv, err := leakObs.HostedReceive(ctx, localHostedReceiveRequest{
		RuntimeID:    "winhost-sig",
		AttachmentID: reg.AttachmentID,
		WaitMS:       1000,
	})
	if err != nil || !firstRecv.Pending || firstRecv.Request == nil || firstRecv.Request.Action != agentlink.TelephonyRenewLease {
		t.Fatalf("expected high-priority renew_lease ahead of 20 queued media_signals, got %+v err=%v", firstRecv, err)
	}
	if _, err := leakObs.HostedComplete(ctx, localHostedCompleteRequest{
		RuntimeID:    "winhost-sig",
		AttachmentID: reg.AttachmentID,
		DispatchID:   firstRecv.DispatchID,
		Response: agentlink.TelephonyResponse{
			SchemaVersion: agentlink.SchemaVersion,
			OperationID:   "op-renew-prio",
			Action:        agentlink.TelephonyRenewLease,
			LineID:        lineID,
			CardID:        testICCID,
			Fence:         fence,
			Accepted:      true,
			CallPhase:     "active",
			RenewalSeq:    2,
		},
	}); err != nil {
		t.Fatalf("HostedComplete renew_lease failed: %v", err)
	}
	if resp := <-renewDone; !resp.Accepted {
		t.Fatalf("expected accepted renew_lease, got %+v", resp)
	}

	// Next receive drains the queued media_signal frame cleanly!
	sigRecv, err := leakObs.HostedReceive(ctx, localHostedReceiveRequest{
		RuntimeID:    "winhost-sig",
		AttachmentID: reg.AttachmentID,
		WaitMS:       1000,
	})
	if err != nil || !sigRecv.Pending || sigRecv.MediaSignal == nil || sigRecv.MediaSignal.Kind != agentlink.MediaSignalICECandidate {
		t.Fatalf("expected queued media_signal after renew_lease, got %+v err=%v", sigRecv, err)
	}

	// Outbound interactive -> Session-0 -> Core media_signal path.
	if _, err := leakObs.HostedSignal(ctx, localHostedSignalRequest{
		RuntimeID:    "winhost-sig",
		AttachmentID: reg.AttachmentID,
		Signal: agentlink.MediaSignalMessage{
			SchemaVersion:      agentlink.SchemaVersion,
			SignalID:           "hsig-1",
			CallID:             "call-prio-1",
			OperationID:        "op-prio-1",
			LineID:             lineID,
			CardID:             testICCID,
			Fence:              fence,
			MediaSessionID:     "ms-prio-1",
			MediaEpoch:         1,
			EndpointRole:       "host",
			Kind:               agentlink.MediaSignalPreflightEvidence,
			PreflightChallenge: "m55-challenge-1",
			PreflightReady:     true,
			TransportTier:      string(telephony.TransportWebRTCDirect),
			SentAt:             time.Now().UTC(),
		},
	}); err != nil {
		t.Fatalf("HostedSignal failed: %v", err)
	}
	select {
	case got := <-sink.notify:
		if got.Kind != agentlink.MediaSignalPreflightEvidence || !got.PreflightReady {
			t.Fatalf("unexpected Core sink signal: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for outbound media_signal at Core sink")
	}

	// ConnectionAuthority-only caller MUST be rejected with 403 on /v1/local/hosted/signal.
	activeCaller.Store(connOnlyCaller)
	if _, err := leakObs.HostedSignal(ctx, localHostedSignalRequest{
		RuntimeID:    "winhost-sig",
		AttachmentID: reg.AttachmentID,
	}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 for ConnectionAuthority-only caller on /v1/local/hosted/signal, got %v", err)
	}
	activeCaller.Store(hwCaller)

	if leakObs.leakDetected.Load() {
		t.Fatal("FORBIDDEN Agent Bearer token leaked across Session-0 local pipe!")
	}
	cancel()
	<-clientDone
}

// webrtcFakeCarrier verifies 0 WASAPI opens on headless hosted WebRTC calls
// and pumps live carrier tone frames while counting received caller frames.
type webrtcFakeCarrier struct {
	mu                sync.Mutex
	wasapiOpens       atomic.Int64
	dialCount         atomic.Int64
	hangupCount       atomic.Int64
	hangupReturnsUnk  atomic.Bool
	probeIdle         atomic.Bool
	resetCount        atomic.Int64
	activeCallID      string
	activeEp          telephony.AudioEndpoint
	rxFrames          atomic.Uint64
	rxNonSilentFrames atomic.Uint64
	txFrames          atomic.Uint64
	stopCh            chan struct{}
}

func (f *webrtcFakeCarrier) DialHosted(_ context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.DialResult, error) {
	if ep == nil {
		return telephony.DialResult{Code: telephony.DialOutcomeRejected, Reason: "headless_audio_required"}, errHostedAudioEndpointRequired
	}
	f.dialCount.Add(1)
	stopCh := make(chan struct{})
	f.mu.Lock()
	f.activeCallID = req.CallID
	f.activeEp = ep
	f.stopCh = stopCh
	f.mu.Unlock()

	// Pump carrier downlink 650 Hz sine frames into ep.WriteDownlinkFrame and
	// read caller uplink frames from ep.ReadUplinkFrame (ZERO WASAPI opens!).
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-stopCh
			cancel()
		}()
		for {
			frame, err := ep.ReadUplinkFrame(ctx)
			if err != nil {
				return
			}
			f.rxFrames.Add(1)
			if sig, _ := observeHostedPCMSignal(frame); sig {
				f.rxNonSilentFrames.Add(1)
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		var seq uint64
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				frame := synthesizeSinePCM8k(650.0, seq)
				seq++
				if ep.WriteDownlinkFrame(frame) == nil {
					f.txFrames.Add(1)
				}
			}
		}
	}()

	return telephony.DialResult{
		OperationID:    telephony.OperationID(req.OperationID),
		CallID:         telephony.CallID(req.CallID),
		MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
		Code:           telephony.DialOutcomeAdmitted,
	}, nil
}

func (f *webrtcFakeCarrier) AnswerHosted(ctx context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.AnswerResult, error) {
	res, err := f.DialHosted(ctx, req, ep)
	if err != nil {
		return telephony.AnswerResult{Code: telephony.AnswerOutcomePreAnswerFailed, Reason: res.Reason}, err
	}
	return telephony.AnswerResult{
		OperationID:    res.OperationID,
		CallID:         res.CallID,
		MediaSessionID: res.MediaSessionID,
		Code:           telephony.AnswerOutcomeAccepted,
	}, nil
}

func (f *webrtcFakeCarrier) RejectHosted(_ context.Context, _ agentlink.TelephonyRequest) error {
	return nil
}

func (f *webrtcFakeCarrier) HangupHosted(_ context.Context, _, _, _ string) (bool, error) {
	f.hangupCount.Add(1)
	f.stopMedia()
	return f.hangupReturnsUnk.Load(), nil
}

func (f *webrtcFakeCarrier) DTMFHosted(_ context.Context, _, _, _ string, _ int) error {
	return nil
}

func (f *webrtcFakeCarrier) ProbeCarrierIdle(_ context.Context, _ string) (callsafety.CarrierProbeStatus, error) {
	if f.probeIdle.Load() {
		return callsafety.CarrierProbeIdle, nil
	}
	return callsafety.CarrierProbeStillActive, nil
}

func (f *webrtcFakeCarrier) ResetScopedCallHandle(_ context.Context, _, _ string) (bool, error) {
	f.resetCount.Add(1)
	f.stopMedia()
	f.probeIdle.Store(true)
	return true, nil
}

func (f *webrtcFakeCarrier) stopMedia() {
	f.mu.Lock()
	ch := f.stopCh
	f.stopCh = nil
	f.activeEp = nil
	f.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func synthesizeSinePCM8k(freqHz float64, frameSeq uint64) []byte {
	buf := make([]byte, telephony.FrameBytes8kHz)
	base := frameSeq * 160
	for i := 0; i < 160; i++ {
		t := float64(base+uint64(i)) / 8000.0
		v := int16(10000.0 * math.Sin(2*math.Pi*freqHz*t))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func newTestLoopbackNetGuard(includeSimulatedWWAN bool) *webrtcNetGuard {
	return newWebRTCNetGuardWithHooks(
		func() ([]webrtcNetInterfaceInfo, error) {
			var out []webrtcNetInterfaceInfo
			seen := make(map[string]struct{})
			if ifaces, err := net.Interfaces(); err == nil {
				for _, iface := range ifaces {
					if iface.Flags&net.FlagLoopback == 0 {
						continue
					}
					var ips []net.IP
					if addrs, aErr := iface.Addrs(); aErr == nil {
						for _, a := range addrs {
							switch v := a.(type) {
							case *net.IPNet:
								if v.IP != nil {
									ips = append(ips, v.IP)
								}
							case *net.IPAddr:
								if v.IP != nil {
									ips = append(ips, v.IP)
								}
							}
						}
					}
					if len(ips) == 0 {
						ips = []net.IP{net.ParseIP("127.0.0.1")}
					}
					out = append(out, webrtcNetInterfaceInfo{
						Name:       iface.Name,
						Index:      iface.Index,
						IsUp:       true,
						IsLoopback: true,
						Addrs:      ips,
					})
					seen[strings.ToLower(iface.Name)] = struct{}{}
				}
			}
			for _, fallback := range []string{"lo0", "lo", "Loopback Pseudo-Interface 1"} {
				if _, ok := seen[strings.ToLower(fallback)]; ok {
					continue
				}
				out = append(out, webrtcNetInterfaceInfo{
					Name:       fallback,
					Index:      1,
					IsUp:       true,
					IsLoopback: true,
					Addrs:      []net.IP{net.ParseIP("127.0.0.1")},
				})
			}
			if includeSimulatedWWAN {
				out = append(out, webrtcNetInterfaceInfo{
					Name:             "wwan0",
					Index:            99,
					LinuxNetdevGroup: linuxMDDInterfaceGroup,
					IsUp:             true,
					Addrs:            []net.IP{net.ParseIP("10.199.0.9")},
				})
			}
			return out, nil
		},
		nil,
	)
}

func TestHostedWebRTCPeerEncryptionRequiredBlocksFallbackWSS(t *testing.T) {
	const (
		testICCID = "89860000000000000089"
		lineID    = "hosted-" + testICCID
	)
	var (
		mu             sync.Mutex
		emittedSignals []agentlink.MediaSignalMessage
		fallbackCalled atomic.Bool
	)
	loopbackGuard := newTestLoopbackNetGuard(false)
	mgr := newHostedWebRTCHostManager(hostedWebRTCHostConfig{
		NetGuard: loopbackGuard,
		NetOpts:  webrtcNetGuardOptions{AllowLoopback: true, DisableSocketBind: true},
		SendSignal: func(_ context.Context, sig agentlink.MediaSignalMessage) error {
			mu.Lock()
			emittedSignals = append(emittedSignals, sig)
			mu.Unlock()
			return nil
		},
		OnFallbackWSS: func(_, _ string) error {
			fallbackCalled.Store(true)
			return nil
		},
	})
	defer mgr.Close()

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "agent-e2ee",
		ProcessGeneration:         "pg-e2ee",
		RuntimeID:                 "rt-e2ee",
		RuntimeGeneration:         "1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    testICCID,
		PublicationRevision:       1,
	}
	ctx := context.Background()
	mgr.HandleMediaSignal(ctx, agentlink.MediaSignalMessage{
		SchemaVersion:          agentlink.SchemaVersion,
		SignalID:               "sig-e2ee-prep",
		CallID:                 "call-e2ee-1",
		OperationID:            "op-e2ee-1",
		LineID:                 lineID,
		CardID:                 testICCID,
		Fence:                  fence,
		MediaSessionID:         "ms-e2ee-1",
		MediaEpoch:             1,
		EndpointRole:           "host",
		Kind:                   agentlink.MediaSignalPrepareWebRTC,
		MediaPrivacyPolicy:     string(telephony.MediaPrivacyDirectAllowed),
		PeerEncryptionRequired: true,
		PreflightChallenge:     "m55-e2ee-1",
		SentAt:                 time.Now().UTC(),
	})

	// Attempting fallback_wss MUST be refused with terminate{reason:"peer_encryption_required"}.
	mgr.HandleMediaSignal(ctx, agentlink.MediaSignalMessage{
		SchemaVersion:  agentlink.SchemaVersion,
		SignalID:       "sig-e2ee-fb",
		CallID:         "call-e2ee-1",
		OperationID:    "op-e2ee-1",
		LineID:         lineID,
		CardID:         testICCID,
		Fence:          fence,
		MediaSessionID: "ms-e2ee-1",
		MediaEpoch:     2,
		EndpointRole:   "caller",
		Kind:           agentlink.MediaSignalFallbackWSS,
		TransportTier:  string(telephony.TransportCoreWSS),
		SentAt:         time.Now().UTC(),
	})

	if fallbackCalled.Load() {
		t.Fatal("OnFallbackWSS MUST NOT run when peer_encryption_required=true")
	}
	mu.Lock()
	foundTerminate := false
	for _, s := range emittedSignals {
		if s.Kind == agentlink.MediaSignalTerminate && s.Reason == "peer_encryption_required" {
			foundTerminate = true
			break
		}
	}
	mu.Unlock()
	if !foundTerminate {
		t.Fatal("expected MediaSignalTerminate{reason:peer_encryption_required} when fallback_wss attempted on E2EE call")
	}
}

func TestHostedWebRTCPeerLoss15sHangupAndUnified45sQuarantineBudget(t *testing.T) {
	const (
		testICCID = "89860000000000000090"
		lineID    = "hosted-" + testICCID
	)
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	carrier := &webrtcFakeCarrier{}
	carrier.hangupReturnsUnk.Store(true) // wedged carrier returns ending_unknown on hangup!

	var (
		evMu   sync.Mutex
		events []agentlink.TelephonyEvent
	)
	voiceCtrl := newHostedVoiceController(hostedVoiceControllerConfig{
		Carrier: carrier,
		EmitEvent: func(ev agentlink.TelephonyEvent) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
		Guard:      callsafety.NewHostLeaseGuard(),
		Reconciler: callsafety.NewQuarantineReconciler(),
		Now:        getNow,
	})
	defer voiceCtrl.Close()

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "agent-peerloss",
		ProcessGeneration:         "pg-peerloss",
		RuntimeID:                 "rt-peerloss",
		RuntimeGeneration:         "1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    testICCID,
		PublicationRevision:       1,
	}
	// Prepare switchable WebRTC endpoint directly (zero pipe, zero WASAPI).
	voiceCtrl.EnsureSwitchableEndpoint("ms-pl-1", lineID, testICCID, "call-pl-1", fence)

	resp := voiceCtrl.HandleVoiceRequest(context.Background(), agentlink.TelephonyRequest{
		SchemaVersion:   agentlink.SchemaVersion,
		OperationID:     "op-pl-1",
		Action:          agentlink.TelephonyDial,
		LineID:          lineID,
		CardID:          testICCID,
		Fence:           fence,
		CallID:          "call-pl-1",
		Callee:          "+15550109999",
		MediaSessionID:  "ms-pl-1",
		LeaseTTLSeconds: 15,
	}, nil)
	if !resp.Accepted {
		t.Fatalf("expected Dial accepted, got %+v", resp)
	}

	// Simulate live G.711 RTP arriving until T+0 = now, then total P2P peer loss!
	peerLostAt := getNow()
	voiceCtrl.recordLivePeerMediaAt(lineID, "call-pl-1", peerLostAt)

	// At T+14s: still within 15s grace window -> ZERO hangups!
	advance(14 * time.Second)
	voiceCtrl.StepWatchdog(context.Background())
	if carrier.hangupCount.Load() != 0 {
		t.Fatalf("unexpected premature hangup at T+14s (hangups=%d)", carrier.hangupCount.Load())
	}

	// At T+15s: HostLeaseGuard triggers physical carrier hangup -> carrier returns ending_unknown!
	advance(1 * time.Second)
	voiceCtrl.StepWatchdog(context.Background())
	if carrier.hangupCount.Load() != 1 {
		t.Fatalf("expected physical carrier hangup at T+15s, got %d", carrier.hangupCount.Load())
	}
	if !voiceCtrl.IsLineQuarantined(lineID) {
		t.Fatal("expected line quarantined after ending_unknown hangup at T+15s")
	}

	// Verify QuarantineRecord.PeerLostAt is anchored at T+0 (EnterFromPeerLoss)!
	voiceCtrl.mu.Lock()
	qRec := voiceCtrl.lines[lineID].state.Quarantine
	voiceCtrl.mu.Unlock()
	if qRec == nil || !qRec.PeerLostAt.Equal(peerLostAt) {
		t.Fatalf("expected QuarantineRecord anchored at peerLostAt=%v, got %+v", peerLostAt, qRec)
	}

	// Advance to T+44s (29s after hangup): still probing, NOT yet reset.
	advance(29 * time.Second)
	voiceCtrl.StepWatchdog(context.Background())
	if carrier.resetCount.Load() != 0 {
		t.Fatalf("unexpected early handle reset at T+44s (resets=%d)", carrier.resetCount.Load())
	}
	if !voiceCtrl.IsLineQuarantined(lineID) {
		t.Fatal("expected line still quarantined at T+44s while carrier still active")
	}

	// Advance to T+45s (EXACTLY 45s from T+0 peer loss, NOT 15s+45s=60s!):
	// Unified 45s hard ceiling triggers scoped ResetScopedCallHandle -> verifies idle -> Ready!
	advance(1 * time.Second)
	voiceCtrl.StepWatchdog(context.Background())
	if carrier.resetCount.Load() != 1 {
		t.Fatalf("expected scoped ResetScopedCallHandle at unified T+45s ceiling, got %d", carrier.resetCount.Load())
	}
	if voiceCtrl.IsLineQuarantined(lineID) {
		t.Fatal("expected line unlocked to Ready after scoped handle reset verified idle at T+45s")
	}

	evMu.Lock()
	reconciledFound := false
	for _, ev := range events {
		if ev.CallState == "ended_reconciled" && ev.Reconciled && ev.DiagnosticCode == callsafety.DiagnosticTerminationReconciledByReset {
			reconciledFound = true
			break
		}
	}
	evMu.Unlock()
	if !reconciledFound {
		t.Fatal("expected ended_reconciled TelephonyEvent with termination_reconciled_by_reset")
	}
}

func TestHostedWebRTCBoundedICERestartGeneratesFreshUfragPwd(t *testing.T) {
	const (
		testICCID = "89860000000000000091"
		lineID    = "hosted-" + testICCID
	)
	var (
		mu     sync.Mutex
		offers []agentlink.MediaSignalMessage
	)
	loopbackGuard := newTestLoopbackNetGuard(false)
	mgr := newHostedWebRTCHostManager(hostedWebRTCHostConfig{
		NetGuard: loopbackGuard,
		NetOpts:  webrtcNetGuardOptions{AllowLoopback: true, DisableSocketBind: true},
		SendSignal: func(_ context.Context, sig agentlink.MediaSignalMessage) error {
			if sig.Kind == agentlink.MediaSignalOffer {
				mu.Lock()
				offers = append(offers, sig)
				mu.Unlock()
			}
			return nil
		},
		ICERestartTimeout: 9 * time.Second,
	})
	defer mgr.Close()

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "agent-icerestart",
		ProcessGeneration:         "pg-icerestart",
		RuntimeID:                 "rt-icerestart",
		RuntimeGeneration:         "1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    testICCID,
		PublicationRevision:       1,
	}
	ctx := context.Background()
	mgr.HandleMediaSignal(ctx, agentlink.MediaSignalMessage{
		SchemaVersion:      agentlink.SchemaVersion,
		SignalID:           "sig-ice-prep",
		CallID:             "call-ice-1",
		OperationID:        "op-ice-1",
		LineID:             lineID,
		CardID:             testICCID,
		Fence:              fence,
		MediaSessionID:     "ms-ice-1",
		MediaEpoch:         1,
		EndpointRole:       "host",
		Kind:               agentlink.MediaSignalPrepareWebRTC,
		MediaPrivacyPolicy: string(telephony.MediaPrivacyDirectAllowed),
		PreflightChallenge: "m55-ice-1",
		SentAt:             time.Now().UTC(),
	})

	mu.Lock()
	if len(offers) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 initial SDP offer, got %d", len(offers))
	}
	initialOfferSDP := offers[0].SDP
	mu.Unlock()

	// Complete initial Offer -> Answer handshake so PeerConnection reaches SignalingStateStable.
	peerEp, err := webrtcendpoint.New(webrtcendpoint.Config{
		Role:               "caller",
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetworkPolicy:      loopbackGuard.Policy(webrtcNetGuardOptions{AllowLoopback: true, DisableSocketBind: true}),
	})
	if err != nil {
		t.Fatalf("peer webrtcendpoint.New: %v", err)
	}
	defer peerEp.Close()
	initialAns, err := peerEp.AcceptOfferAndCreateAnswer(ctx, webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  initialOfferSDP,
	})
	if err != nil {
		t.Fatalf("peer AcceptOfferAndCreateAnswer: %v", err)
	}
	mgr.HandleMediaSignal(ctx, agentlink.MediaSignalMessage{
		SchemaVersion:  agentlink.SchemaVersion,
		SignalID:       "sig-ice-ans-1",
		CallID:         "call-ice-1",
		OperationID:    "op-ice-1",
		LineID:         lineID,
		CardID:         testICCID,
		Fence:          fence,
		MediaSessionID: "ms-ice-1",
		MediaEpoch:     1,
		EndpointRole:   "caller",
		Kind:           agentlink.MediaSignalAnswer,
		SDP:            initialAns.SDP,
		SentAt:         time.Now().UTC(),
	})

	mgr.HandleMediaSignal(ctx, agentlink.MediaSignalMessage{
		SchemaVersion:   agentlink.SchemaVersion,
		SignalID:        "sig-ice-restart",
		CallID:          "call-ice-1",
		OperationID:     "op-ice-1",
		LineID:          lineID,
		CardID:          testICCID,
		Fence:           fence,
		MediaSessionID:  "ms-ice-1",
		MediaEpoch:      1,
		ICERestartEpoch: 1,
		EndpointRole:    "caller",
		Kind:            agentlink.MediaSignalICERestart,
		Reason:          "wifi_to_5g_handover",
		SentAt:          time.Now().UTC(),
	})

	mu.Lock()
	if len(offers) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 SDP offers (initial + ICE restart), got %d", len(offers))
	}
	restartedOfferSDP := offers[1].SDP
	restartedEpoch := offers[1].ICERestartEpoch
	mu.Unlock()

	ufrag1 := webrtcendpoint.ExtractICEUfrag(initialOfferSDP)
	pwd1 := webrtcendpoint.ExtractICEPwd(initialOfferSDP)
	ufrag2 := webrtcendpoint.ExtractICEUfrag(restartedOfferSDP)
	pwd2 := webrtcendpoint.ExtractICEPwd(restartedOfferSDP)
	if ufrag1 == "" || ufrag2 == "" || ufrag1 == ufrag2 {
		t.Fatalf("expected fresh ice-ufrag on ICE restart (%q -> %q)", ufrag1, ufrag2)
	}
	if pwd1 == "" || pwd2 == "" || pwd1 == pwd2 {
		t.Fatalf("expected fresh ice-pwd on ICE restart")
	}
	if restartedEpoch != 1 {
		t.Fatalf("expected ice_restart_epoch=1 on restarted offer, got %d", restartedEpoch)
	}
	if _, err := peerEp.AcceptOfferAndCreateAnswer(ctx, webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  restartedOfferSDP,
	}); err != nil {
		t.Fatalf("peer failed to accept restarted ICE offer: %v", err)
	}
}
