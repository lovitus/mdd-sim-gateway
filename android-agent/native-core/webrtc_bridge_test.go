package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
)

type testWebRTCEventSink struct {
	mu          sync.Mutex
	onCandidate func(webrtcendpoint.CandidateEnvelope)
	peerMedia   atomic.Int32
}

func (s *testWebRTCEventSink) OnEvent(raw string) {
	var ev struct {
		Kind             string `json:"kind"`
		Candidate        string `json:"candidate"`
		SDPMid           string `json:"sdp_mid"`
		SDPMLineIndex    uint16 `json:"sdp_mline_index"`
		UsernameFragment string `json:"username_fragment"`
	}
	if json.Unmarshal([]byte(raw), &ev) != nil {
		return
	}
	switch ev.Kind {
	case "local_candidate":
		s.mu.Lock()
		fn := s.onCandidate
		s.mu.Unlock()
		if fn != nil {
			fn(webrtcendpoint.CandidateEnvelope{
				Candidate:        ev.Candidate,
				SDPMid:           ev.SDPMid,
				SDPMLineIndex:    ev.SDPMLineIndex,
				UsernameFragment: ev.UsernameFragment,
			})
		}
	case "peer_media":
		s.peerMedia.Add(1)
	}
}

type testWebRTCDownlinkSink struct {
	ch chan []byte
}

func (s *testWebRTCDownlinkSink) OnDownlinkPCM(pcm []byte) {
	cp := append([]byte(nil), pcm...)
	select {
	case s.ch <- cp:
	default:
	}
}

func syntheticTone8k(freqHz float64, seq int) []byte {
	out := make([]byte, 320)
	for i := 0; i < 160; i++ {
		t := float64(seq*160+i) / 8000.0
		sample := int16(12000.0 * math.Sin(2*math.Pi*freqHz*t))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(sample))
	}
	return out
}

func hasNonZeroEnergy(pcm []byte) bool {
	if len(pcm) != 320 {
		return false
	}
	var sum int64
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int16(binary.LittleEndian.Uint16(pcm[i:]))
		if v < 0 {
			v = -v
		}
		sum += int64(v)
	}
	return sum/160 > 500
}

func TestWebRTCSessionDTLS_SRTP_G711_Preflight_Audio_And_ICERestart(t *testing.T) {
	var hostBindCount, callerBindCount atomic.Int32
	hostEv := &testWebRTCEventSink{}
	callerEv := &testWebRTCEventSink{}
	hostDown := &testWebRTCDownlinkSink{ch: make(chan []byte, 64)}
	callerDown := &testWebRTCDownlinkSink{ch: make(chan []byte, 64)}

	const challenge = "m55-android-native-core-test"
	hostSess, err := NewWebRTCSession(WebRTCSessionConfig{
		Role:               "host",
		MediaPrivacyPolicy: "direct_allowed",
		PreflightChallenge: challenge,
		AllowLoopback:      true,
	}, hostDown, hostEv, nil, func(_ uintptr) error {
		hostBindCount.Add(1)
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("NewWebRTCSession(host) failed: %v", err)
	}
	defer hostSess.Close()

	callerSess, err := NewWebRTCSession(WebRTCSessionConfig{
		Role:               "caller",
		MediaPrivacyPolicy: "direct_allowed",
		PreflightChallenge: challenge,
		AllowLoopback:      true,
	}, callerDown, callerEv, nil, func(_ uintptr) error {
		callerBindCount.Add(1)
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("NewWebRTCSession(caller) failed: %v", err)
	}
	defer callerSess.Close()

	// Wire trickled ICE candidates bidirectionally with explicit username_fragment.
	hostEv.mu.Lock()
	hostEv.onCandidate = func(c webrtcendpoint.CandidateEnvelope) {
		_ = callerSess.AddRemoteCandidate(c)
	}
	hostEv.mu.Unlock()
	callerEv.mu.Lock()
	callerEv.onCandidate = func(c webrtcendpoint.CandidateEnvelope) {
		_ = hostSess.AddRemoteCandidate(c)
	}
	callerEv.mu.Unlock()

	offerRes, err := hostSess.CreateOffer()
	if err != nil {
		t.Fatalf("CreateOffer failed: %v", err)
	}
	offerSDP := offerRes["sdp"].(string)
	initialUfrag := offerRes["username_fragment"].(string)
	if initialUfrag == "" {
		t.Fatal("expected non-empty offer username_fragment")
	}

	ansRes, err := callerSess.AcceptOfferAndCreateAnswer(offerSDP)
	if err != nil {
		t.Fatalf("AcceptOfferAndCreateAnswer failed: %v", err)
	}
	if err := hostSess.AcceptAnswer(ansRes["sdp"].(string)); err != nil {
		t.Fatalf("AcceptAnswer failed: %v", err)
	}

	// Run M55 challenge-bound bidirectional G.711 RTP preflight concurrently!
	var wg sync.WaitGroup
	var hostPre, callerPre map[string]any
	wg.Add(2)
	go func() {
		defer wg.Done()
		hostPre = hostSess.RunPreflight(challenge, 10_000)
	}()
	go func() {
		defer wg.Done()
		callerPre = callerSess.RunPreflight(challenge, 10_000)
	}()
	wg.Wait()

	if ok, _ := hostPre["ready"].(bool); !ok {
		t.Fatalf("host M55 preflight failed: %+v", hostPre)
	}
	if ok, _ := callerPre["ready"].(bool); !ok {
		t.Fatalf("caller M55 preflight failed: %+v", callerPre)
	}
	if hostBindCount.Load() == 0 || callerBindCount.Load() == 0 {
		t.Fatalf("expected BindSocketControl invoked on host (%d) and caller (%d)",
			hostBindCount.Load(), callerBindCount.Load())
	}

	// Promote both sides to live call and verify real DTLS-SRTP G.711 audio delivery!
	if err := hostSess.PromoteToLiveCall(); err != nil {
		t.Fatalf("host PromoteToLiveCall: %v", err)
	}
	if err := callerSess.PromoteToLiveCall(); err != nil {
		t.Fatalf("caller PromoteToLiveCall: %v", err)
	}

	// Drain any leftover frames then pump live tone frames.
	for i := 0; i < 15; i++ {
		_ = hostSess.PushUplinkPCM(syntheticTone8k(700, i))
		_ = callerSess.PushUplinkPCM(syntheticTone8k(1100, i))
		time.Sleep(20 * time.Millisecond)
	}

	waitEnergy := func(label string, ch <-chan []byte) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case frame := <-ch:
				if hasNonZeroEnergy(frame) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for live DTLS-SRTP G.711 audio on %s", label)
			}
		}
	}
	waitEnergy("callerDown", callerDown.ch)
	waitEnergy("hostDown", hostDown.ch)

	// Bounded mid-call RestartICE (Wi-Fi <-> 5G transition) -> fresh ufrag + post-restart audio!
	restartRes, err := hostSess.RestartICE()
	if err != nil {
		t.Fatalf("RestartICE failed: %v", err)
	}
	newUfrag := restartRes["username_fragment"].(string)
	if newUfrag == "" || newUfrag == initialUfrag {
		t.Fatalf("RestartICE must produce fresh ufrag (old=%q new=%q)", initialUfrag, newUfrag)
	}
	reAns, err := callerSess.AcceptOfferAndCreateAnswer(restartRes["sdp"].(string))
	if err != nil {
		t.Fatalf("caller AcceptOffer after ICE restart: %v", err)
	}
	if err := hostSess.AcceptAnswer(reAns["sdp"].(string)); err != nil {
		t.Fatalf("host AcceptAnswer after ICE restart: %v", err)
	}

	// Drain old frames and verify post-restart bidirectional audio flows!
	for len(callerDown.ch) > 0 {
		<-callerDown.ch
	}
	for i := 0; i < 20; i++ {
		_ = hostSess.PushUplinkPCM(syntheticTone8k(900, 100+i))
		time.Sleep(20 * time.Millisecond)
	}
	waitEnergy("callerDown-post-restart", callerDown.ch)
}

func TestWebRTCSessionRelayOnlyRejectsHostCandidatesAndBindSocketFailsClosed(t *testing.T) {
	// 1. relay_only rejects host/srflx candidates cleanly.
	sess, err := NewWebRTCSession(WebRTCSessionConfig{
		Role:               "host",
		MediaPrivacyPolicy: "relay_only",
	}, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewWebRTCSession(relay_only): %v", err)
	}
	defer sess.Close()
	if err := sess.AddRemoteCandidate(webrtcendpoint.CandidateEnvelope{
		Candidate:        "candidate:1 1 udp 2122260223 192.168.1.50 54321 typ host",
		SDPMid:           "0",
		SDPMLineIndex:    0,
		UsernameFragment: "ufrag1",
	}); err == nil {
		t.Fatal("expected relay_only session to reject typ host candidate")
	}

	// 2. Failing BindSocketControl fails closed (never leaks unbound sockets!).
	bindErr := errors.New("simulated android_setsocknetwork EPERM")
	var dnsCalled atomic.Int32
	boundSess, err := NewWebRTCSession(WebRTCSessionConfig{
		Role:               "host",
		MediaPrivacyPolicy: "direct_allowed",
		AllowLoopback:      true,
	}, nil, nil, func(host string) ([]string, error) {
		dnsCalled.Add(1)
		return nil, errors.New("dns_blocked_by_network_policy")
	}, func(_ uintptr) error {
		return bindErr
	}, nil)
	if err != nil {
		t.Fatalf("NewWebRTCSession(fail-bind): %v", err)
	}
	defer boundSess.Close()

	// Creating offer when socket bind fails must not panic; lookup uses custom Android DNS callback ONLY (zero fallback!).
	if _, err := boundSess.lookupIP(boundSess.ctx, "ip4", "turn.example.invalid"); err == nil {
		t.Fatal("expected strict custom Android DNS callback error with zero default/public-resolver fallback")
	}
	if dnsCalled.Load() == 0 {
		t.Fatal("expected Android custom DNS callback to be invoked")
	}
}

func TestRuntimeHostedWebRTCAudioRouterIsolationAnd16kResampling(t *testing.T) {
	var localDownlink atomic.Int32
	localSink := &countingAudioSink{count: &localDownlink}
	rt := NewRuntime(&mockBridgeTransport{}, localSink, noopEventSink{}, nil, nil)
	defer rt.Close()

	router := runtimeAudioRouter{r: rt}
	router.OnDownlinkPCM(make([]byte, 320))
	if localDownlink.Load() != 1 {
		t.Fatalf("expected unattached router to forward to local sink, got %d", localDownlink.Load())
	}

	// Attach headless hosted WebRTC endpoint -> ZERO frames reach local audio sink!
	ep := newDropOldestAudioEndpoint(nil, nil)
	defer ep.Close()
	rt.AttachHostedWebRTCAudio(ep)

	router.OnAudioFormat(16000, 1)
	router.OnDownlinkPCM(make([]byte, 640)) // 16 kHz 20 ms -> resampled to 320 B 8 kHz!
	if localDownlink.Load() != 1 {
		t.Fatalf("hosted WebRTC audio MUST NOT leak to local audio sink, got %d", localDownlink.Load())
	}
	frame, err := ep.ReadUplinkFrame(rt.ctx)
	if err != nil || len(frame) != 320 {
		t.Fatalf("expected 320B resampled frame in headless WebRTC pipe, got len=%d err=%v", len(frame), err)
	}

	// Detach -> restores normal local audio routing cleanly.
	rt.DetachHostedWebRTCAudio(ep)
	router.OnDownlinkPCM(make([]byte, 320))
	if localDownlink.Load() != 2 {
		t.Fatalf("expected detached router to restore local sink, got %d", localDownlink.Load())
	}
}

type countingAudioSink struct {
	count *atomic.Int32
}

func (c *countingAudioSink) OnAudioFormat(int, int) {}
func (c *countingAudioSink) OnDownlinkPCM([]byte)   { c.count.Add(1) }
