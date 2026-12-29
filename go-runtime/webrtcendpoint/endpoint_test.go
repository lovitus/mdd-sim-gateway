package webrtcendpoint

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/pion/transport/v5"
	"github.com/pion/webrtc/v4"
)

type memoryAudioEndpoint struct {
	format telephony.AudioFormat
	uplink chan []byte
	mu     sync.Mutex
	down   [][]byte
	closed atomic.Bool
}

func newMemoryAudioEndpoint(format telephony.AudioFormat) *memoryAudioEndpoint {
	return &memoryAudioEndpoint{
		format: format,
		uplink: make(chan []byte, 64),
	}
}

func (m *memoryAudioEndpoint) Format() telephony.AudioFormat { return m.format }

func (m *memoryAudioEndpoint) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case frame, ok := <-m.uplink:
		if !ok {
			return nil, context.Canceled
		}
		return frame, nil
	}
}

func (m *memoryAudioEndpoint) WriteDownlinkFrame(pcm []byte) error {
	m.mu.Lock()
	m.down = append(m.down, append([]byte(nil), pcm...))
	m.mu.Unlock()
	return nil
}

func (m *memoryAudioEndpoint) Close() error {
	if m.closed.CompareAndSwap(false, true) {
		close(m.uplink)
	}
	return nil
}

func (m *memoryAudioEndpoint) downlinkCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.down)
}

func (m *memoryAudioEndpoint) downlinkSnapshot() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, len(m.down))
	copy(out, m.down)
	return out
}

func synthTone(sampleRate int, freqHz float64, amp int16) []byte {
	samples := (sampleRate * 20) / 1000
	buf := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		v := int16(float64(amp) * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate)))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func frameHasEnergy(pcm []byte) bool {
	var sum float64
	for i := 0; i+1 < len(pcm); i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i:]))) / 32768.0
		sum += s * s
	}
	return sum > 0.2
}

func TestG711OnlyMediaEngineAndCodecRoundTrip(t *testing.T) {
	me, err := NewG711MediaEngine()
	if err != nil {
		t.Fatalf("NewG711MediaEngine() = %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(offer.SDP), "opus") {
		t.Fatalf("G.711-only MediaEngine leaked Opus into SDP:\n%s", offer.SDP)
	}
	if !strings.Contains(offer.SDP, "PCMU/8000") || !strings.Contains(offer.SDP, "PCMA/8000") {
		t.Fatalf("SDP missing PCMU/PCMA 8000:\n%s", offer.SDP)
	}

	// Verify 320B PCM <-> 160B G.711 round-trip for both PCMU & PCMA + M55 challenge tone!
	ch := "m55-challenge-abc123"
	tone := SynthesizeChallengeFrame(ch, 0)
	for _, pt := range []uint8{PayloadTypePCMU, PayloadTypePCMA} {
		enc, err := EncodePCM8kToG711(tone, pt)
		if err != nil || len(enc) != G711FrameBytes {
			t.Fatalf("Encode(%d) = (%d, %v)", pt, len(enc), err)
		}
		dec, err := DecodeG711ToPCM8k(enc, pt)
		if err != nil || len(dec) != PCM8kFrameBytes {
			t.Fatalf("Decode(%d) = (%d, %v)", pt, len(dec), err)
		}
		if !VerifyChallengeFrame(ch, dec) {
			t.Fatalf("VerifyChallengeFrame failed after G.711 PT=%d companding", pt)
		}
		if VerifyChallengeFrame("wrong-challenge-xyz", dec) {
			t.Fatalf("VerifyChallengeFrame falsely matched wrong challenge for PT=%d", pt)
		}
	}
	if VerifyChallengeFrame(ch, make([]byte, PCM8kFrameBytes)) {
		t.Fatal("VerifyChallengeFrame accepted digital silence")
	}
}

func TestRedactingLoggerScrubsIPsCandidatesAndSecrets(t *testing.T) {
	var captured []string
	lf := NewRedactingLoggerFactory(func(scope, level, msg string) {
		captured = append(captured, msg)
	})
	log := lf.NewLogger("ice")
	log.Infof("candidate:1 1 udp 2122260223 192.168.1.50 51234 typ host raddr 10.0.0.5 rport 51234")
	log.Warnf("a=ice-pwd:supersecretpassword123456 peer=2001:db8::1 password=turnsecret")

	for _, line := range captured {
		for _, forbidden := range []string{"192.168.1.50", "10.0.0.5", "supersecretpassword123456", "2001:db8::1", "turnsecret"} {
			if strings.Contains(line, forbidden) {
				t.Fatalf("RedactingLogger leaked %q in %q", forbidden, line)
			}
		}
	}
}

type fakeTransportNet struct {
	transport.Net
	ifaces []*transport.Interface
}

func (f *fakeTransportNet) Interfaces() ([]*transport.Interface, error) {
	return f.ifaces, nil
}

func TestRestrictedNetExcludesIsolated4GNICAndFailsClosed(t *testing.T) {
	wwan := transport.NewInterface(net.Interface{Index: 10, Name: "wwan0", Flags: net.FlagUp})
	wwan.AddAddress(&net.IPNet{IP: net.ParseIP("100.64.10.2"), Mask: net.CIDRMask(24, 32)})
	wifi := transport.NewInterface(net.Interface{Index: 11, Name: "wlan0", Flags: net.FlagUp})
	wifi.AddAddress(&net.IPNet{IP: net.ParseIP("192.168.50.10"), Mask: net.CIDRMask(24, 32)})

	var bindCount atomic.Int32
	base := &fakeTransportNet{ifaces: []*transport.Interface{wwan, wifi}}
	rnet, err := NewRestrictedNetWithBase(base, NetworkPolicy{
		InterfaceFilter: func(name string) bool { return name != "wwan0" },
		BindSocketControl: func(network, address string, c syscall.RawConn) error {
			bindCount.Add(1)
			return nil
		},
		RequireApprovedInterface: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Only wlan0 is visible; isolated 4G wwan0 MUST be excluded!
	got, err := rnet.Interfaces()
	if err != nil || len(got) != 1 || got[0].Name != "wlan0" {
		t.Fatalf("Interfaces() = %+v, err=%v; want only wlan0", got, err)
	}
	if _, err := rnet.InterfaceByName("wwan0"); err == nil {
		t.Fatal("InterfaceByName(wwan0) succeeded; isolated 4G NIC leaked!")
	}

	// Listening invokes BindSocketControl BEFORE bind.
	pc, err := rnet.ListenPacket("udp4", "127.0.0.1:0")
	if err == nil {
		_ = pc.Close()
		t.Fatal("ListenPacket on loopback succeeded when AllowLoopback=false")
	}

	// If approved wlan0 drops leaving ONLY isolated wwan0, fail closed immediately!
	base.ifaces = []*transport.Interface{wwan}
	if _, err := rnet.ListenPacket("udp4", ":0"); err == nil {
		t.Fatal("ListenPacket succeeded when only isolated 4G wwan0 remained; must fail closed!")
	}
	if _, err := rnet.Dial("udp4", "8.8.8.8:3478"); err == nil {
		t.Fatal("Dial succeeded when only isolated 4G wwan0 remained; must fail closed!")
	}
	_ = bindCount.Load()
}

func TestP2PDTLS_SRTP_G711_Preflight_Audio_And_ICERestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hostAudio := newMemoryAudioEndpoint(telephony.PCM8kMono20ms())
	callerAudio := newMemoryAudioEndpoint(telephony.PCM16kMono20ms()) // verify 16 kHz resampler hook too!

	var hostPeerMediaCount, callerPeerMediaCount atomic.Int64
	hostCands := make(chan CandidateEnvelope, 64)
	callerCands := make(chan CandidateEnvelope, 64)

	netPol := NetworkPolicy{AllowLoopback: true}
	challenge := "m55-e2e-challenge-789"

	host, err := New(Config{
		Role:               "host",
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetworkPolicy:      netPol,
		Audio:              hostAudio,
		PreflightChallenge: challenge,
		OnLocalCandidate:   func(c CandidateEnvelope) { hostCands <- c },
		OnPeerMedia:        func(time.Time) { hostPeerMediaCount.Add(1) },
	})
	if err != nil {
		t.Fatalf("New(host) = %v", err)
	}
	defer host.Close()

	caller, err := New(Config{
		Role:               "caller",
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetworkPolicy:      netPol,
		Audio:              callerAudio,
		PreflightChallenge: challenge,
		OnLocalCandidate:   func(c CandidateEnvelope) { callerCands <- c },
		OnPeerMedia:        func(time.Time) { callerPeerMediaCount.Add(1) },
	})
	if err != nil {
		t.Fatalf("New(caller) = %v", err)
	}
	defer caller.Close()

	// Fixed offerer = hosting Agent!
	offer, err := host.CreateOffer(ctx)
	if err != nil {
		t.Fatalf("host.CreateOffer() = %v", err)
	}
	origUfrag := ExtractICEUfrag(offer.SDP)
	origPwd := ExtractICEPwd(offer.SDP)
	if origUfrag == "" || origPwd == "" {
		t.Fatalf("missing initial ICE ufrag/pwd")
	}

	answer, err := caller.AcceptOfferAndCreateAnswer(ctx, offer)
	if err != nil {
		t.Fatalf("caller.AcceptOfferAndCreateAnswer() = %v", err)
	}
	if err := host.AcceptAnswer(answer); err != nil {
		t.Fatalf("host.AcceptAnswer() = %v", err)
	}

	// Exchange trickled candidates concurrently (verifying explicit UsernameFragment!).
	pumpCtx, stopPump := context.WithCancel(ctx)
	defer stopPump()
	var seenUfrag atomic.Bool
	go func() {
		for {
			select {
			case <-pumpCtx.Done():
				return
			case c := <-hostCands:
				if c.UsernameFragment != "" {
					seenUfrag.Store(true)
				}
				_ = caller.AddRemoteCandidate(c)
			case c := <-callerCands:
				_ = host.AddRemoteCandidate(c)
			}
		}
	}()

	// Run bidirectional M55 challenge-bound RTP audio preflight!
	var wg sync.WaitGroup
	var hostEv, callerEv PreflightEvidence
	var hostErr, callerErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		hostEv, hostErr = host.RunPreflight(ctx, challenge, 3)
	}()
	go func() {
		defer wg.Done()
		callerEv, callerErr = caller.RunPreflight(ctx, challenge, 3)
	}()
	wg.Wait()
	if hostErr != nil || callerErr != nil || !hostEv.Ready || !callerEv.Ready {
		t.Fatalf("M55 preflight failed: host=(%+v, %v) caller=(%+v, %v)", hostEv, hostErr, callerEv, callerErr)
	}
	if !seenUfrag.Load() {
		t.Fatal("trickled CandidateEnvelope omitted explicit UsernameFragment")
	}
	// Preflight tones MUST NOT leak into AudioEndpoint downlink before promotion!
	if hostAudio.downlinkCount() != 0 || callerAudio.downlinkCount() != 0 {
		t.Fatalf("preflight tones leaked into AudioEndpoint: host=%d caller=%d", hostAudio.downlinkCount(), callerAudio.downlinkCount())
	}

	// Promote both endpoints to live call and pump real bidirectional audio (8 kHz <-> 16 kHz resampled!).
	host.PromoteToLiveCall()
	caller.PromoteToLiveCall()
	if err := host.StartUplinkPump(ctx); err != nil {
		t.Fatal(err)
	}
	if err := caller.StartUplinkPump(ctx); err != nil {
		t.Fatal(err)
	}

	tone8k := synthTone(8000, 1000, 12000)
	tone16k := synthTone(16000, 1000, 12000)
	for i := 0; i < 12; i++ {
		hostAudio.uplink <- tone8k
		callerAudio.uplink <- tone16k
		time.Sleep(10 * time.Millisecond)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hostAudio.downlinkCount() >= 4 && callerAudio.downlinkCount() >= 4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if hostAudio.downlinkCount() < 4 || callerAudio.downlinkCount() < 4 {
		t.Fatalf("live DTLS-SRTP audio frames missing: host=%d caller=%d", hostAudio.downlinkCount(), callerAudio.downlinkCount())
	}
	// Verify caller (16 kHz) received 640-byte upsampled frames with non-silent energy!
	callerFrames := callerAudio.downlinkSnapshot()
	if len(callerFrames[len(callerFrames)-1]) != 640 || !frameHasEnergy(callerFrames[len(callerFrames)-1]) {
		t.Fatalf("caller 16k downlink frame invalid: len=%d energy=%t", len(callerFrames[len(callerFrames)-1]), frameHasEnergy(callerFrames[len(callerFrames)-1]))
	}
	// Verify OnPeerMedia fired on real remote RTP packets (including muted G.711 silence).
	beforeMute := hostPeerMediaCount.Load()
	callerAudio.uplink <- make([]byte, 640) // muted zero-filled frame
	time.Sleep(80 * time.Millisecond)
	if hostPeerMediaCount.Load() <= beforeMute {
		t.Fatal("muted G.711 silence RTP frame did not advance OnPeerMedia liveness")
	}

	// Verify bounded mid-call ICE restart generates fresh ufrag + pwd, preserves
	// live call connectivity, and continues delivering bidirectional DTLS-SRTP audio!
	restartOffer, err := host.RestartICE(ctx)
	if err != nil {
		t.Fatalf("host.RestartICE() = %v", err)
	}
	if ExtractICEUfrag(restartOffer.SDP) == origUfrag || ExtractICEPwd(restartOffer.SDP) == origPwd {
		t.Fatal("RestartICE did not generate fresh ice-ufrag and ice-pwd")
	}
	restartAnswer, err := caller.AcceptOfferAndCreateAnswer(ctx, restartOffer)
	if err != nil {
		t.Fatalf("caller restart answer = %v", err)
	}
	if err := host.AcceptAnswer(restartAnswer); err != nil {
		t.Fatalf("host restart accept answer = %v", err)
	}
	if err := host.WaitConnected(ctx); err != nil {
		t.Fatalf("post-ICE-restart host.WaitConnected = %v", err)
	}
	if err := caller.WaitConnected(ctx); err != nil {
		t.Fatalf("post-ICE-restart caller.WaitConnected = %v", err)
	}

	preRestartHostDown := hostAudio.downlinkCount()
	preRestartCallerDown := callerAudio.downlinkCount()
	for i := 0; i < 12; i++ {
		hostAudio.uplink <- tone8k
		callerAudio.uplink <- tone16k
		time.Sleep(10 * time.Millisecond)
	}
	postDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(postDeadline) {
		if hostAudio.downlinkCount() >= preRestartHostDown+3 && callerAudio.downlinkCount() >= preRestartCallerDown+3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if hostAudio.downlinkCount() < preRestartHostDown+3 || callerAudio.downlinkCount() < preRestartCallerDown+3 {
		t.Fatalf("post-ICE-restart live audio did not flow: host=%d->%d caller=%d->%d",
			preRestartHostDown, hostAudio.downlinkCount(), preRestartCallerDown, callerAudio.downlinkCount())
	}
}

func TestAddRemoteCandidateBuffersEarlyEnforcesBoundsAndDropsRetiredUfrag(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Relay-only endpoint must reject non-relay candidates even before SetRemoteDescription.
	relayEp, err := New(Config{
		Role:               "caller",
		MediaPrivacyPolicy: telephony.MediaPrivacyRelayOnly,
		NetworkPolicy:      NetworkPolicy{AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("New(relayEp) = %v", err)
	}
	defer relayEp.Close()
	if err := relayEp.AddRemoteCandidate(CandidateEnvelope{
		Candidate:        "candidate:1 1 udp 2122260223 127.0.0.1 50001 typ host ufrag early1 generation 0",
		SDPMid:           "0",
		UsernameFragment: "early1",
	}); err == nil {
		t.Fatal("relay_only accepted non-relay candidate before SetRemoteDescription")
	}

	// 2. Bounded buffer check: cap distinct future ufrag buckets and per-ufrag candidates.
	for b := 0; b < maxPendingUfragBuckets+3; b++ {
		ufrag := "future" + string(rune('a'+b))
		for i := 0; i < maxPendingCandidatesPerUfrag+10; i++ {
			if err := relayEp.AddRemoteCandidate(CandidateEnvelope{
				Candidate:        "candidate:1 1 udp 16777215 198.51.100.10 50001 typ relay raddr 0.0.0.0 rport 9 ufrag " + ufrag + " generation 0",
				SDPMid:           "0",
				UsernameFragment: ufrag,
			}); err != nil {
				t.Fatalf("AddRemoteCandidate(%s) = %v", ufrag, err)
			}
		}
	}
	relayEp.mu.Lock()
	numBuckets := len(relayEp.pendingCandidates)
	maxPerBucket := 0
	for _, list := range relayEp.pendingCandidates {
		if len(list) > maxPerBucket {
			maxPerBucket = len(list)
		}
	}
	relayEp.mu.Unlock()
	if numBuckets != maxPendingUfragBuckets {
		t.Fatalf("pending ufrag buckets = %d, want capped at %d", numBuckets, maxPendingUfragBuckets)
	}
	if maxPerBucket != maxPendingCandidatesPerUfrag {
		t.Fatalf("pending candidates per bucket = %d, want capped at %d", maxPerBucket, maxPendingCandidatesPerUfrag)
	}

	// 3. Deterministic out-of-order ICE restart counterexample:
	// Deliver EVERY trickled restart candidate to the peer BEFORE SetRemoteDescription!
	hostCands := make(chan CandidateEnvelope, 64)
	callerCands := make(chan CandidateEnvelope, 64)
	var logMu sync.Mutex
	var diagLogs []string
	recLog := func(side string) func(scope, level, msg string) {
		return func(scope, level, msg string) {
			if scope != "ice" && level != "WARN" && level != "ERROR" {
				return
			}
			logMu.Lock()
			diagLogs = append(diagLogs, side+"/"+scope+"/"+level+": "+msg)
			logMu.Unlock()
		}
	}
	host, err := New(Config{
		Role:               "host",
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetworkPolicy:      NetworkPolicy{AllowLoopback: true},
		LoggerSink:         recLog("host"),
		OnLocalCandidate:   func(c CandidateEnvelope) { hostCands <- c },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	caller, err := New(Config{
		Role:               "caller",
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetworkPolicy:      NetworkPolicy{AllowLoopback: true},
		LoggerSink:         recLog("caller"),
		OnLocalCandidate:   func(c CandidateEnvelope) { callerCands <- c },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()

	// Initial handshake: intentionally feed host's candidates to caller BEFORE SetRemoteDescription.
	offer, err := host.CreateOffer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	origHostUfrag := ExtractICEUfrag(offer.SDP)
	select {
	case c := <-hostCands:
		if c.UsernameFragment != origHostUfrag {
			t.Fatalf("initial host candidate ufrag=%q want %q", c.UsernameFragment, origHostUfrag)
		}
		if err := caller.AddRemoteCandidate(c); err != nil {
			t.Fatalf("early initial AddRemoteCandidate = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial host candidate")
	}
	answer, err := caller.AcceptOfferAndCreateAnswer(ctx, offer)
	if err != nil {
		t.Fatal(err)
	}
	origCallerUfrag := ExtractICEUfrag(answer.SDP)
	select {
	case c := <-callerCands:
		if c.UsernameFragment != origCallerUfrag {
			t.Fatalf("initial caller candidate ufrag=%q want %q", c.UsernameFragment, origCallerUfrag)
		}
		if err := host.AddRemoteCandidate(c); err != nil {
			t.Fatalf("early initial answer AddRemoteCandidate = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial caller candidate")
	}
	if err := host.AcceptAnswer(answer); err != nil {
		t.Fatal(err)
	}
	// Drain any remaining initial candidates while connecting.
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case c := <-hostCands:
				_ = caller.AddRemoteCandidate(c)
			case c := <-callerCands:
				_ = host.AddRemoteCandidate(c)
			case <-time.After(150 * time.Millisecond):
				return
			}
		}
	}()
	if err := host.WaitConnected(ctx); err != nil {
		t.Fatalf("initial host.WaitConnected = %v", err)
	}
	if err := caller.WaitConnected(ctx); err != nil {
		t.Fatalf("initial caller.WaitConnected = %v", err)
	}
	<-drainDone

	// ICE restart with STRICT out-of-order candidate delivery BEFORE SDP!
	restartOffer, err := host.RestartICE(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newHostUfrag := ExtractICEUfrag(restartOffer.SDP)
	if newHostUfrag == origHostUfrag {
		t.Fatal("RestartICE reused ufrag")
	}
	// Collect host's new candidates and deliver ALL of them to caller BEFORE AcceptOfferAndCreateAnswer!
	gotNewHostCand := false
	collectHostDeadline := time.After(2 * time.Second)
	for !gotNewHostCand {
		select {
		case c := <-hostCands:
			if c.UsernameFragment == newHostUfrag {
				gotNewHostCand = true
			}
			if err := caller.AddRemoteCandidate(c); err != nil {
				t.Fatalf("early restart offer candidate AddRemoteCandidate = %v", err)
			}
		case <-collectHostDeadline:
			t.Fatalf("timed out waiting for host restart candidate tagged with new ufrag %q", newHostUfrag)
		}
	}
	// Verify caller buffered the early restart candidate instead of dropping it.
	caller.mu.Lock()
	bufferedOnCaller := len(caller.pendingCandidates[newHostUfrag])
	caller.mu.Unlock()
	if bufferedOnCaller == 0 {
		t.Fatalf("caller did not buffer early restart candidate for ufrag %q", newHostUfrag)
	}

	restartAnswer, err := caller.AcceptOfferAndCreateAnswer(ctx, restartOffer)
	if err != nil {
		t.Fatal(err)
	}
	newCallerUfrag := ExtractICEUfrag(restartAnswer.SDP)
	if newCallerUfrag == origCallerUfrag {
		t.Fatal("caller restart answer reused ufrag")
	}

	// Collect caller's new candidates and deliver BEFORE host.AcceptAnswer!
	gotNewCallerCand := false
	collectCallerDeadline := time.After(2 * time.Second)
	for !gotNewCallerCand {
		select {
		case c := <-callerCands:
			if c.UsernameFragment == newCallerUfrag {
				gotNewCallerCand = true
			}
			if err := host.AddRemoteCandidate(c); err != nil {
				t.Fatalf("early restart answer candidate AddRemoteCandidate = %v", err)
			}
		case <-collectCallerDeadline:
			t.Fatalf("timed out waiting for caller restart candidate tagged with new ufrag %q", newCallerUfrag)
		}
	}
	host.mu.Lock()
	bufferedOnHost := len(host.pendingCandidates[newCallerUfrag])
	host.mu.Unlock()
	if bufferedOnHost == 0 {
		t.Fatalf("host did not buffer early restart answer candidate for ufrag %q", newCallerUfrag)
	}

	if err := host.AcceptAnswer(restartAnswer); err != nil {
		t.Fatal(err)
	}

	// Also forward any remaining trickled candidates from both sides.
	pumpCtx, stopPump := context.WithCancel(ctx)
	defer stopPump()
	go func() {
		for {
			select {
			case <-pumpCtx.Done():
				return
			case c := <-hostCands:
				_ = caller.AddRemoteCandidate(c)
			case c := <-callerCands:
				_ = host.AddRemoteCandidate(c)
			}
		}
	}()

	if err := host.WaitConnected(ctx); err != nil {
		hPair, hHas := host.SelectedCandidatePair()
		cPair, cHas := caller.SelectedCandidatePair()
		logMu.Lock()
		dump := strings.Join(diagLogs, "\n")
		logMu.Unlock()
		t.Fatalf("out-of-order ICE restart host.WaitConnected = %v (host pc=%v ice=%v pair=%+v/%v; caller pc=%v ice=%v pair=%+v/%v)\nLOGS:\n%s",
			err,
			host.pc.ConnectionState(), host.pc.ICEConnectionState(), hPair, hHas,
			caller.pc.ConnectionState(), caller.pc.ICEConnectionState(), cPair, cHas, dump)
	}
	if err := caller.WaitConnected(ctx); err != nil {
		hPair, hHas := host.SelectedCandidatePair()
		cPair, cHas := caller.SelectedCandidatePair()
		t.Fatalf("out-of-order ICE restart caller.WaitConnected = %v (host pc=%v ice=%v pair=%+v/%v; caller pc=%v ice=%v pair=%+v/%v)",
			err,
			host.pc.ConnectionState(), host.pc.ICEConnectionState(), hPair, hHas,
			caller.pc.ConnectionState(), caller.pc.ICEConnectionState(), cPair, cHas)
	}

	// Late candidate from the retired original ICE generation MUST be dropped, not buffered!
	if err := caller.AddRemoteCandidate(CandidateEnvelope{
		Candidate:        "candidate:9 1 udp 2122260223 127.0.0.1 55555 typ host ufrag " + origHostUfrag + " generation 0",
		SDPMid:           "0",
		UsernameFragment: origHostUfrag,
	}); err != nil {
		t.Fatalf("stale retired ufrag candidate returned error: %v", err)
	}
	caller.mu.Lock()
	staleBuffered := len(caller.pendingCandidates[origHostUfrag])
	caller.mu.Unlock()
	if staleBuffered != 0 {
		t.Fatalf("retired ufrag %q candidate was buffered instead of dropped", origHostUfrag)
	}
}

func TestRunPreflightStaggeredStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hostCands := make(chan CandidateEnvelope, 64)
	callerCands := make(chan CandidateEnvelope, 64)
	netPol := NetworkPolicy{AllowLoopback: true}
	challenge := "m55-staggered-preflight-chal"

	host, err := New(Config{
		Role:               "host",
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetworkPolicy:      netPol,
		PreflightChallenge: challenge,
		OnLocalCandidate:   func(c CandidateEnvelope) { hostCands <- c },
	})
	if err != nil {
		t.Fatalf("New(host) = %v", err)
	}
	defer host.Close()

	caller, err := New(Config{
		Role:               "caller",
		MediaPrivacyPolicy: telephony.MediaPrivacyDirectAllowed,
		NetworkPolicy:      netPol,
		PreflightChallenge: challenge,
		OnLocalCandidate:   func(c CandidateEnvelope) { callerCands <- c },
	})
	if err != nil {
		t.Fatalf("New(caller) = %v", err)
	}
	defer caller.Close()

	offer, err := host.CreateOffer(ctx)
	if err != nil {
		t.Fatalf("host.CreateOffer() = %v", err)
	}
	answer, err := caller.AcceptOfferAndCreateAnswer(ctx, offer)
	if err != nil {
		t.Fatalf("caller.AcceptOfferAndCreateAnswer() = %v", err)
	}
	if err := host.AcceptAnswer(answer); err != nil {
		t.Fatalf("host.AcceptAnswer() = %v", err)
	}

	pumpCtx, stopPump := context.WithCancel(ctx)
	defer stopPump()
	go func() {
		for {
			select {
			case <-pumpCtx.Done():
				return
			case c := <-hostCands:
				_ = caller.AddRemoteCandidate(c)
			case c := <-callerCands:
				_ = host.AddRemoteCandidate(c)
			}
		}
	}()

	if err := host.WaitConnected(ctx); err != nil {
		t.Fatalf("host.WaitConnected() = %v", err)
	}
	if err := caller.WaitConnected(ctx); err != nil {
		t.Fatalf("caller.WaitConnected() = %v", err)
	}

	// Start caller RunPreflight 40 ms BEFORE host RunPreflight to exercise the
	// 5 x 20 ms paced post-ready challenge tail.
	var wg sync.WaitGroup
	var callerEv, hostEv PreflightEvidence
	var callerErr, hostErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		callerEv, callerErr = caller.RunPreflight(ctx, challenge, 3)
	}()
	time.Sleep(40 * time.Millisecond)
	go func() {
		defer wg.Done()
		hostEv, hostErr = host.RunPreflight(ctx, challenge, 3)
	}()
	wg.Wait()

	if callerErr != nil || !callerEv.Ready {
		t.Fatalf("staggered caller RunPreflight failed: ev=%+v err=%v", callerEv, callerErr)
	}
	if hostErr != nil || !hostEv.Ready {
		t.Fatalf("staggered host RunPreflight failed: ev=%+v err=%v", hostEv, hostErr)
	}
}
