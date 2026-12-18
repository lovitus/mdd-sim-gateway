// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swupeer"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

type fakeSIMAuth struct{}

func (fakeSIMAuth) AuthenticateAKA(string, []byte, []byte) (AKAResult, error) {
	return AKAResult{}, nil
}

type mockCallStream struct {
	mu      sync.Mutex
	written [][]byte
	pcm     chan media.PCMFrame
	errs    chan error
	ended   bool
}

func (m *mockCallStream) WritePCM(frame []byte, _ time.Time) (bool, error) {
	m.mu.Lock()
	m.written = append(m.written, append([]byte(nil), frame...))
	m.mu.Unlock()
	return true, nil
}

func (m *mockCallStream) PCM() <-chan media.PCMFrame                            { return m.pcm }
func (m *mockCallStream) Errors() <-chan error                                  { return m.errs }
func (m *mockCallStream) SendDTMF(context.Context, string, int) (string, error) { return "rtp", nil }
func (m *mockCallStream) End(context.Context) (voicehost.DialogInfoResult, error) {
	m.mu.Lock()
	m.ended = true
	m.mu.Unlock()
	return voicehost.DialogInfoResult{Accepted: true, StatusCode: 200}, nil
}

func TestDeriveEPDGFQDNAndCarrierDefaults(t *testing.T) {
	fqdn, err := DeriveEPDGFQDN("234", "10")
	if err != nil {
		t.Fatalf("DeriveEPDGFQDN error: %v", err)
	}
	if fqdn != "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org" {
		t.Fatalf("got %q", fqdn)
	}

	if _, err := DeriveEPDGFQDN("23", "10"); err == nil {
		t.Fatal("expected error for invalid MCC")
	}

	sum := sha256.Sum256([]byte("mdd-pani:8944100000000000001"))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	wantGB := fmt.Sprintf("IEEE-802.11; i-wlan-node-id=%q;country=GB", hex.EncodeToString(node[:]))

	pani, access := ApplyCarrierSIPDefaults("234", "10", "234100000000001", "8944100000000000001")
	if pani != wantGB || access != "wlan1" {
		t.Fatalf("GB defaults mismatch: pani=%q access=%q", pani, access)
	}

	frPani, frAccess := ApplyCarrierSIPDefaults("208", "15", "208150000000004", "8933150000000000004")
	if frAccess != "wlan1" || frPani == "" || frPani[len(frPani)-10:] != "country=FR" {
		t.Fatalf("FR defaults mismatch: pani=%q access=%q", frPani, frAccess)
	}

	otherPani, otherAccess := ApplyCarrierSIPDefaults("001", "01", "001010000000006", "8901010000000000006")
	if otherPani != "" || otherAccess != "" {
		t.Fatalf("uncharacterised PLMN should return empty defaults, got %q %q", otherPani, otherAccess)
	}
}

func TestPushUplinkPCMRechunks8kHzAnd16kHz(t *testing.T) {
	client, err := NewClient(Config{
		IMSI:    "234100000000001",
		MCC:     "234",
		MNC:     "10",
		SIMAuth: fakeSIMAuth{},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := &mockCallStream{pcm: make(chan media.PCMFrame), errs: make(chan error)}
	if err := client.attachActiveCall("call-1", stream, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Hangup(context.Background(), "call-1") }()

	// Push two 160-byte chunks at 8000 Hz -> emits one exact 320-byte frame.
	chunk := make([]byte, 160)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	if err := client.PushUplinkPCM(8000, chunk); err != nil {
		t.Fatal(err)
	}
	stream.mu.Lock()
	if len(stream.written) != 0 {
		t.Fatalf("expected 0 frames after 160 bytes, got %d", len(stream.written))
	}
	stream.mu.Unlock()
	if err := client.PushUplinkPCM(8000, chunk); err != nil {
		t.Fatal(err)
	}
	stream.mu.Lock()
	if len(stream.written) != 1 || len(stream.written[0]) != DefaultPCMFrameBytes {
		t.Fatalf("expected 1 frame of %d bytes, got %d", DefaultPCMFrameBytes, len(stream.written))
	}
	stream.mu.Unlock()

	// Push 640 bytes at 16000 Hz -> downsamples 2:1 into one 320-byte 8kHz frame.
	wide := make([]byte, 640)
	if err := client.PushUplinkPCM(16000, wide); err != nil {
		t.Fatal(err)
	}
	stream.mu.Lock()
	if len(stream.written) != 2 || len(stream.written[1]) != DefaultPCMFrameBytes {
		t.Fatalf("expected 2nd frame of %d bytes after 16kHz push, got %d", DefaultPCMFrameBytes, len(stream.written))
	}
	stream.mu.Unlock()
}

type sinkCallStream struct {
	pcm      chan media.PCMFrame
	errs     chan error
	lastByte byte
	frames   int
}

func (s *sinkCallStream) WritePCM(frame []byte, _ time.Time) (bool, error) {
	if len(frame) > 0 {
		s.lastByte = frame[0]
	}
	s.frames++
	return true, nil
}

func (s *sinkCallStream) PCM() <-chan media.PCMFrame                            { return s.pcm }
func (s *sinkCallStream) Errors() <-chan error                                  { return s.errs }
func (s *sinkCallStream) SendDTMF(context.Context, string, int) (string, error) { return "rtp", nil }
func (s *sinkCallStream) End(context.Context) (voicehost.DialogInfoResult, error) {
	return voicehost.DialogInfoResult{Accepted: true, StatusCode: 200}, nil
}

func TestPushUplinkPCMZeroAllocsAndNonRetention(t *testing.T) {
	client, err := NewClient(Config{
		IMSI:    "234100000000001",
		MCC:     "234",
		MNC:     "10",
		SIMAuth: fakeSIMAuth{},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := &mockCallStream{pcm: make(chan media.PCMFrame), errs: make(chan error)}
	if err := client.attachActiveCall("call-nonretain", stream, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Hangup(context.Background(), "call-nonretain") }()

	// Caller mutates input slice right after PushUplinkPCM returns; emitted frame must keep original data.
	buf := make([]byte, DefaultPCMFrameBytes)
	for i := range buf {
		buf[i] = 0x5A
	}
	if err := client.PushUplinkPCM(8000, buf); err != nil {
		t.Fatal(err)
	}
	for i := range buf {
		buf[i] = 0x00
	}
	stream.mu.Lock()
	if len(stream.written) != 1 || stream.written[0][0] != 0x5A || stream.written[0][DefaultPCMFrameBytes-1] != 0x5A {
		t.Fatalf("emitted frame mutated or missing: len=%d", len(stream.written))
	}
	stream.mu.Unlock()

	// Odd chunking across multiple cycles must not decay uplinkFIFO backing-array capacity.
	odd := make([]byte, 160)
	for cycle := 0; cycle < 32; cycle++ {
		if err := client.PushUplinkPCM(8000, odd); err != nil {
			t.Fatal(err)
		}
		if err := client.PushUplinkPCM(8000, odd); err != nil {
			t.Fatal(err)
		}
	}
	client.pcmMu.Lock()
	fifoCap := cap(client.uplinkFIFO)
	client.pcmMu.Unlock()
	if fifoCap < DefaultPCMFrameBytes {
		t.Fatalf("uplinkFIFO capacity decayed to %d", fifoCap)
	}

	// Steady-state zero-alloc verification on both 8kHz and 16kHz paths.
	sinkClient, err := NewClient(Config{
		IMSI:    "234100000000001",
		MCC:     "234",
		MNC:     "10",
		SIMAuth: fakeSIMAuth{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink := &sinkCallStream{pcm: make(chan media.PCMFrame), errs: make(chan error)}
	if err := sinkClient.attachActiveCall("call-allocs", sink, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sinkClient.Hangup(context.Background(), "call-allocs") }()

	pcm8k := make([]byte, DefaultPCMFrameBytes)
	pcm16k := make([]byte, DefaultPCMFrameBytes*2)
	// Warmup one frame of each rate.
	if err := sinkClient.PushUplinkPCM(8000, pcm8k); err != nil {
		t.Fatal(err)
	}
	if err := sinkClient.PushUplinkPCM(16000, pcm16k); err != nil {
		t.Fatal(err)
	}

	allocs8k := testing.AllocsPerRun(100, func() {
		if err := sinkClient.PushUplinkPCM(8000, pcm8k); err != nil {
			t.Fatal(err)
		}
	})
	if allocs8k != 0 {
		t.Fatalf("8kHz PushUplinkPCM allocated %.2f allocs/op, want 0", allocs8k)
	}
	allocs16k := testing.AllocsPerRun(100, func() {
		if err := sinkClient.PushUplinkPCM(16000, pcm16k); err != nil {
			t.Fatal(err)
		}
	})
	if allocs16k != 0 {
		t.Fatalf("16kHz PushUplinkPCM allocated %.2f allocs/op, want 0", allocs16k)
	}
}

func BenchmarkPushUplinkPCM(b *testing.B) {
	for _, tc := range []struct {
		name string
		rate int
		size int
	}{
		{name: "8kHz", rate: 8000, size: DefaultPCMFrameBytes},
		{name: "16kHz", rate: 16000, size: DefaultPCMFrameBytes * 2},
	} {
		b.Run(tc.name, func(b *testing.B) {
			client, err := NewClient(Config{
				IMSI:    "234100000000001",
				MCC:     "234",
				MNC:     "10",
				SIMAuth: fakeSIMAuth{},
			})
			if err != nil {
				b.Fatal(err)
			}
			sink := &sinkCallStream{pcm: make(chan media.PCMFrame), errs: make(chan error)}
			if err := client.attachActiveCall("bench-call", sink, nil); err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = client.Hangup(context.Background(), "bench-call") })

			frame := make([]byte, tc.size)
			if err := client.PushUplinkPCM(tc.rate, frame); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := client.PushUplinkPCM(tc.rate, frame); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestMobileInboundHandlerEmitsSMSReceived(t *testing.T) {
	var events []Event
	tracker := newMobileMessageTracker(func(ev Event) { events = append(events, ev) })
	msgService := messaging.NewService("dev-1", "234100000000001", tracker, nil)
	inbound, err := newMobileInboundHandler(msgService, tracker, func(ev Event) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	tpdu, err := hex.DecodeString("000ED0E7B4D97C0E9BCD00006270502143650005E8329BFD06")
	if err != nil {
		t.Fatal(err)
	}
	rpData := append([]byte{0x01, 0x21, 0x00, 0x00, byte(len(tpdu))}, tpdu...)
	res, err := inbound.HandleMessage(context.Background(), voicehost.IMSMessageRequest{
		FromURI:     "sip:ipsmgw@uk.ims.example",
		ToURI:       "sip:234100000000001@uk.ims.example",
		CallID:      "mt-sms-1",
		CSeq:        1,
		ContentType: messaging.IMS3GPPSMSContentType,
		Body:        rpData,
	})
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("handleMessage failed: res=%+v err=%v", res, err)
	}
	if len(events) != 1 || events[0].Kind != EventSMSReceived || events[0].Sender != "giffgaff" || events[0].Body != "hello" {
		t.Fatalf("unexpected events: %+v", events)
	}
	_ = voiceclient.RegistrationBinding{}
}

type blockingPacketSession struct {
	closed chan struct{}
	once   sync.Once
}

func newBlockingPacketSession() *blockingPacketSession {
	return &blockingPacketSession{closed: make(chan struct{})}
}

func (b *blockingPacketSession) Send(context.Context, []byte) error { return nil }
func (b *blockingPacketSession) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-b.closed:
		return nil, errors.New("packet session closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (b *blockingPacketSession) Close(context.Context) error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func TestClientStatusConsumesTunnelFaultAndDialRejects(t *testing.T) {
	sess := newBlockingPacketSession()
	stack, err := usernet.Open(context.Background(), sess, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []Event
	client, err := NewClient(Config{
		IMSI:    "234100000000001",
		MCC:     "234",
		MNC:     "10",
		SIMAuth: fakeSIMAuth{},
		OnEvent: func(ev Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt := &mobileRuntime{
		stack:        stack,
		localIP:      "10.0.0.2",
		pdnFamily:    "v4",
		epdgAddress:  "epdg.example.org",
		closeTimeout: time.Second,
	}
	rt.core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered: true,
	})
	client.mu.Lock()
	client.runtime = rt
	client.state = "running"
	client.code = "ready"
	client.mu.Unlock()

	done := make(chan struct{})
	go func() {
		client.observeStack(rt)
		close(done)
	}()

	// Closing the packet session causes pumpFromSWu to fail and emit on stack.Errors().
	_ = sess.Close(context.Background())
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("observeStack did not observe stack fault")
	}

	st := client.Status()
	if st.State != "failed" || st.Code != "tunnel_fault" || st.FailedLayer != "tunnel" || st.TunnelReady || st.IMSRegistered {
		t.Fatalf("Status() did not reflect tunnel fault: %+v", st)
	}
	if _, err := client.Dial(context.Background(), "c1", "+447700900123"); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("Dial() on faulted stack returned %v, want ErrNotRegistered", err)
	}
	if err := client.Unregister(context.Background()); err != nil {
		t.Fatalf("Unregister() after fault returned %v", err)
	}
}

func TestRegisterUnregisterRaceCancelsStartup(t *testing.T) {
	client, err := NewClient(Config{
		IMSI:        "234100000000001",
		MCC:         "234",
		MNC:         "10",
		EPDGAddress: "127.0.0.1",
		IKETimeout:  5 * time.Second,
		SIMAuth:     fakeSIMAuth{},
	})
	if err != nil {
		t.Fatal(err)
	}

	regErrCh := make(chan error, 1)
	go func() {
		// Cancellation from Unregister must abort Register cleanly.
		regErrCh <- client.Register(context.Background())
	}()

	// Wait until Register enters "starting".
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if client.Status().State == "starting" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := client.Unregister(context.Background()); err != nil {
		t.Fatalf("Unregister() failed: %v", err)
	}
	select {
	case err := <-regErrCh:
		if err == nil {
			t.Fatal("expected Register to abort with error when Unregister cancelled it")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Register did not exit promptly after Unregister")
	}
	st := client.Status()
	if st.State != "stopped" || st.TunnelReady {
		t.Fatalf("expected stopped status after concurrent Unregister, got %+v", st)
	}
}

func TestRegisterRejectsPartialIMSIdentityAndInvalidAKAPreference(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			name: "partial_impi_only",
			cfg: Config{
				IMSI: "234100000000001", MCC: "234", MNC: "10", SIMAuth: fakeSIMAuth{},
				IMPI: "234100000000001@ims.mnc010.mcc234.3gppnetwork.org",
			},
		},
		{
			name: "partial_impu_and_domain_without_impi",
			cfg: Config{
				IMSI: "234100000000001", MCC: "234", MNC: "10", SIMAuth: fakeSIMAuth{},
				IMPU: "sip:234100000000001@ims.mnc010.mcc234.3gppnetwork.org", IMSDomain: "ims.mnc010.mcc234.3gppnetwork.org",
			},
		},
		{
			name: "invalid_aka_preference",
			cfg: Config{
				IMSI: "234100000000001", MCC: "234", MNC: "10", SIMAuth: fakeSIMAuth{},
				AKAAppPreference: "invalid_pref",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewClient(tc.cfg)
			if err != nil {
				t.Fatalf("NewClient failed unexpectedly: %v", err)
			}
			if err := client.Register(context.Background()); err == nil {
				t.Fatalf("Register(%s) succeeded, expected identity validation error", tc.name)
			}
			st := client.Status()
			if st.State != "failed" || st.Code != "identity_invalid" || st.FailedLayer != "sim" {
				t.Fatalf("unexpected failure status for %s: %+v", tc.name, st)
			}
		})
	}
}

func TestClientStatusClearsIMSRegisteredAndDialRejectsOnPeerPCSCFRebind(t *testing.T) {
	// Build a real swupeer.Responder that receives a P-CSCF change CP request.
	ikeProf := newTestIKEInit(t)
	peer := swupeer.New(swupeer.Config{Init: ikeProf})
	peer.SetChild([]byte{1, 2, 3, 4}, []byte{5, 6, 7, 8})
	cp, err := buildTestPCSCFChangeRequest(t, ikeProf, []byte{10, 0, 0, 9})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := peer.Handle(cp)
	if err != nil || reply.AfterSend == nil {
		t.Fatalf("Handle(CP) failed: reply=%+v err=%v", reply, err)
	}
	reply.AfterSend()
	if !peer.NeedsRebind() {
		t.Fatal("expected peer.NeedsRebind() == true after CP AfterSend")
	}

	sess := newBlockingPacketSession()
	stack, err := usernet.Open(context.Background(), sess, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stack.Close(context.Background()) }()

	client, err := NewClient(Config{
		IMSI: "234100000000001", MCC: "234", MNC: "10", SIMAuth: fakeSIMAuth{},
	})
	if err != nil {
		t.Fatal(err)
	}
	tracker := newMobileMessageTracker(nil)
	msgSvc := messaging.NewService("dev-1", "234100000000001", tracker, nil)
	inbound, err := newMobileInboundHandler(msgSvc, tracker, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt := &mobileRuntime{
		peer:         peer,
		stack:        stack,
		localIP:      "10.0.0.2",
		pdnFamily:    "v4",
		epdgAddress:  "epdg.example.org",
		inbound:      inbound,
		closeTimeout: time.Second,
	}
	rt.core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered: true,
	})
	client.mu.Lock()
	client.runtime = rt
	client.state = "running"
	client.code = "ready"
	client.mu.Unlock()

	st := client.Status()
	if !st.TunnelReady || st.IMSRegistered || st.VoiceAvailable || st.MessagingAvailable || st.Code != swupeer.PeerPCSCFChangedCode {
		t.Fatalf("Bug 4 failed: expected IMSRegistered=false on NeedsRebind, got %+v", st)
	}
	if rh := client.RuntimeHealth(); rh == nil || rh.IMSRegistered {
		t.Fatalf("expected RuntimeHealth.IMSRegistered=false on rebind, got %+v", rh)
	}
	if _, err := client.Dial(context.Background(), "c-rebind", "+447700900123"); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("expected ErrNotRegistered on Dial during rebind, got %v", err)
	}
}

func TestClientDialUsesSharedRecoveryAndSurfacesHealthAndFaults(t *testing.T) {
	sess := newBlockingPacketSession()
	stack, err := usernet.Open(context.Background(), sess, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stack.Close(context.Background()) }()

	var mu sync.Mutex
	var events []Event
	client, err := NewClient(Config{
		IMSI: "234100000000001", MCC: "234", MNC: "10", Codec: "PCMU", SIMAuth: fakeSIMAuth{},
		OnEvent: func(ev Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify Bug 5: Fault(), RekeyStatus(), RuntimeHealth(), and inbound OnFault -> EventError.
	tracker := newMobileMessageTracker(client.emitEvent)
	msgSvc := messaging.NewService("dev-1", "234100000000001", tracker, nil)
	inbound, err := newMobileInboundHandler(msgSvc, tracker, client.emitEvent)
	if err != nil {
		t.Fatal(err)
	}
	rt := &mobileRuntime{
		stack:        stack,
		localIP:      "10.0.0.2",
		pdnFamily:    "v4",
		epdgAddress:  "epdg.example.org",
		inbound:      inbound,
		closeTimeout: time.Second,
	}
	recoverCalled := 0
	recoveryErr := errors.New("recovered failed intentionally")
	rt.core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered: true,
		StatusCode: 200,
		Recover: func(context.Context) (runtimehost.IMSRegistrationResult, error) {
			recoverCalled++
			return runtimehost.IMSRegistrationResult{}, recoveryErr
		},
	})
	client.mu.Lock()
	client.runtime = rt
	client.state = "running"
	client.code = "ready"
	client.mu.Unlock()

	if rh := client.RuntimeHealth(); rh == nil || !rh.IMSRegistered || rh.IMSStatusCode != 200 {
		t.Fatalf("unexpected RuntimeHealth: %+v", rh)
	}
	if client.RekeyStatus() != nil {
		t.Fatalf("expected nil RekeyStatus without packetSession, got %+v", client.RekeyStatus())
	}

	// Trigger inbound Finish with a receive-loop error -> OnFault emits EventError and Fault() surfaces it.
	loopErr := errors.New("sip flow broken")
	inbound.Finish(loopErr)
	if !errors.Is(client.Fault(), loopErr) {
		t.Fatalf("expected client.Fault() to include %v, got %v", loopErr, client.Fault())
	}
	st := client.Status()
	if st.MessagingAvailable || st.Code != "inbound_messaging_failed" || st.Health == nil {
		t.Fatalf("expected inbound fault reflected in Status(), got %+v", st)
	}
	mu.Lock()
	sawFaultEvent := false
	for _, ev := range events {
		if ev.Kind == EventError && ev.Code == "inbound_messaging_failed" {
			sawFaultEvent = true
		}
	}
	mu.Unlock()
	if !sawFaultEvent {
		t.Fatalf("expected EventError for inbound fault, got %+v", events)
	}

	// Paid-call single-attempt safety: an outbound INVITE transport error after
	// dispatch must NOT automatically trigger registration recovery + hidden
	// redial. It must surface an uncertain call outcome and hold ownership until
	// explicitly resolved.
	rt.core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered:     true,
		Profile:        voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"},
		Binding:        voiceclient.RegistrationBinding{PublicIdentity: "sip:user@ims.example", ContactURI: "sip:user@10.0.0.2:5060"},
		VoiceTransport: failingDialTransport{},
		Recover: func(context.Context) (runtimehost.IMSRegistrationResult, error) {
			recoverCalled++
			return runtimehost.IMSRegistrationResult{}, recoveryErr
		},
	})
	dialRes, dialErr := client.DialWithOutcome(context.Background(), "c-rec", "+447700900123")
	if dialErr == nil || recoverCalled != 0 || dialRes.Outcome != DialOutcomeDispatchedUncertain || !dialRes.EndingUnknown {
		t.Fatalf("expected single-attempt dispatched_uncertain with zero hidden retries, got res=%+v err=%v recoverCalled=%d", dialRes, dialErr, recoverCalled)
	}
	if st := client.Status(); !st.EndingUnknown || st.UncertainCallID != "c-rec" {
		t.Fatalf("expected uncertain call lock retained on Status, got %+v", st)
	}
	client.ClearUncertainCall("c-rec")
}

type failingDialTransport struct{}

func (failingDialTransport) RoundTripInvite(context.Context, voiceclient.SIPRequestMessage, voiceclient.ProvisionalResponseHandler) (voiceclient.SIPResponse, error) {
	return voiceclient.SIPResponse{}, errors.New("stale transport")
}
func (failingDialTransport) RoundTripRequest(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	return voiceclient.SIPResponse{}, errors.New("stale transport")
}
func (failingDialTransport) WriteRequest(context.Context, voiceclient.SIPRequestMessage) error {
	return errors.New("stale transport")
}

func newTestIKEInit(t *testing.T) ikev2.InitResult {
	t.Helper()
	profile, err := ikev2.KeyMaterialProfileFromSA(ikev2.DefaultIKEProposal())
	if err != nil {
		t.Fatal(err)
	}
	material := make([]byte, profile.RequiredLength())
	for i := range material {
		material[i] = byte(i + 1)
	}
	keys, err := ikev2.SplitIKEKeys(profile, material)
	if err != nil {
		t.Fatal(err)
	}
	return ikev2.InitResult{InitiatorSPI: 0x0102030405060708, ResponderSPI: 0x1112131415161718, Keys: keys}
}

func buildTestPCSCFChangeRequest(t *testing.T, init ikev2.InitResult, ipv4 []byte) ([]byte, error) {
	t.Helper()
	cp, err := ikev2.ConfigurationPayload(ikev2.Configuration{
		Type:       ikev2.CFGRequest,
		Attributes: []ikev2.ConfigurationAttribute{{Type: ikev2.ConfigPCSCFIPv4Address, Value: ipv4}},
	})
	if err != nil {
		return nil, err
	}
	_, raw, err := ikev2.BuildInformationalRequestFrom(init, init.Keys, 0, false, []ikev2.Payload{cp}, nil)
	return raw, err
}

func TestCarrierCompatEFSpecificityAndOverrides(t *testing.T) {
	base := ResolveCarrierCompat(Config{
		IMSI: "310410000000001",
		MCC:  "310",
		MNC:  "410",
	})
	mvno := ResolveCarrierCompat(Config{
		IMSI:   "310410000000001",
		HPLMN:  "310-410",
		EFGID1: "2A",
	})
	if mvno.Score <= base.Score {
		t.Fatalf("expected EFGID1 compat score (%d, %s) > base score (%d, %s)", mvno.Score, mvno.ProfileName, base.Score, base.ProfileName)
	}

	applied := ApplyCarrierCompat(Config{
		IMSI:              "234150000000001",
		MCC:               "234",
		MNC:               "15",
		CardID:            "card-gb-override",
		AccessNetworkInfo: "IEEE-802.11; custom-pani",
		AccessType:        "custom-access",
		Codec:             "AMR-WB",
		UserAgent:         "CustomUA/1.0",
		SIMAuth:           fakeSIMAuth{},
	})
	if applied.AccessNetworkInfo != "IEEE-802.11; custom-pani" {
		t.Fatalf("explicit AccessNetworkInfo overwritten: %q", applied.AccessNetworkInfo)
	}
	if applied.AccessType != "custom-access" {
		t.Fatalf("explicit AccessType overwritten: %q", applied.AccessType)
	}
	if applied.Codec != "AMR-WB" {
		t.Fatalf("explicit Codec overwritten: %q", applied.Codec)
	}
	if applied.UserAgent != "CustomUA/1.0" {
		t.Fatalf("explicit UserAgent overwritten: %q", applied.UserAgent)
	}
}

func TestStatusSurfacesAssociatedURIs(t *testing.T) {
	client, err := NewClient(Config{
		IMSI:    "234100000000001",
		MCC:     "234",
		MNC:     "10",
		Codec:   "AMR-WB",
		SIMAuth: fakeSIMAuth{},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt := &mobileRuntime{
		localIP:     "10.0.0.2",
		pdnFamily:   "v4",
		epdgAddress: "epdg.example.org",
	}
	rt.core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered: true,
		Profile:    voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"},
		Binding: voiceclient.RegistrationBinding{
			PublicIdentity: "sip:user@ims.example",
			ContactURI:     "sip:user@10.0.0.2:5060",
			AssociatedURIs: []string{"sip:+447700900123@ims.example", "tel:+447700900123"},
		},
		VoiceTransport: failingDialTransport{},
	})
	client.mu.Lock()
	client.state = "running"
	client.code = "ready"
	client.runtime = rt
	client.mu.Unlock()

	status := client.Status()
	if len(status.AssociatedURIs) != 2 || status.AssociatedURIs[0] != "sip:+447700900123@ims.example" || status.AssociatedURIs[1] != "tel:+447700900123" {
		t.Fatalf("unexpected status.AssociatedURIs: %#v", status.AssociatedURIs)
	}
}

func TestActiveCallMediaStreamErrorSendsSIPByeAndEmitsFailedCode(t *testing.T) {
	var mu sync.Mutex
	var events []Event
	eventCh := make(chan Event, 4)

	client, err := NewClient(Config{
		IMSI:    "234330000000001",
		MCC:     "234",
		MNC:     "33",
		SIMAuth: fakeSIMAuth{},
		OnEvent: func(ev Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			select {
			case eventCh <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Local fatal media stream error must send SIP BYE via stream.End() and emit Code="failed".
	mediaErrStream := &mockCallStream{
		pcm:  make(chan media.PCMFrame),
		errs: make(chan error, 1),
	}
	if err := client.attachActiveCall("call-media-fault", mediaErrStream, nil); err != nil {
		t.Fatal(err)
	}
	mediaErrStream.errs <- errors.New("encode RTP audio: android AMediaCodec AMR-NB encode failed (-7)")

	select {
	case ev := <-eventCh:
		if ev.Kind != EventCallEnded || ev.CallID != "call-media-fault" || ev.Code != "failed" {
			t.Fatalf("expected EventCallEnded with Code=\"failed\", got %+v", ev)
		}
		if ev.Detail == "" {
			t.Fatalf("expected failure detail on EventCallEnded, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventCallEnded on media stream fault")
	}

	mediaErrStream.mu.Lock()
	endedOnFault := mediaErrStream.ended
	mediaErrStream.mu.Unlock()
	if !endedOnFault {
		t.Fatal("expected fatal media error to invoke stream.End() so carrier SIP dialog receives BYE")
	}

	// 2. Remote SIP BYE (remoteEnded channel closed) must NOT re-send BYE and must emit Code="ended".
	remoteByeStream := &mockCallStream{
		pcm:  make(chan media.PCMFrame),
		errs: make(chan error, 1),
	}
	remoteEnded := make(chan struct{})
	if err := client.attachActiveCall("call-remote-bye", remoteByeStream, remoteEnded); err != nil {
		t.Fatal(err)
	}
	close(remoteEnded)

	select {
	case ev := <-eventCh:
		if ev.Kind != EventCallEnded || ev.CallID != "call-remote-bye" || ev.Code != "ended" || ev.Detail != "remote_ended" {
			t.Fatalf("expected remote hangup EventCallEnded with Code=\"ended\", got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventCallEnded on remote hangup")
	}

	remoteByeStream.mu.Lock()
	endedOnRemoteBye := remoteByeStream.ended
	remoteByeStream.mu.Unlock()
	if endedOnRemoteBye {
		t.Fatal("remote hangup should not invoke outbound stream.End() again")
	}
}

type outboundLifecycleSIPTransport struct {
	mu             sync.Mutex
	holdInvite     bool
	ringingCh      chan struct{}
	cancelCh       chan struct{}
	inviteMethods  []string
	requestMethods []string
	writtenMethods []string
}

func (tr *outboundLifecycleSIPTransport) RoundTripInvite(ctx context.Context, msg voiceclient.SIPRequestMessage, onProvisional voiceclient.ProvisionalResponseHandler) (voiceclient.SIPResponse, error) {
	tr.mu.Lock()
	tr.inviteMethods = append(tr.inviteMethods, msg.Method)
	hold := tr.holdInvite
	tr.mu.Unlock()

	if onProvisional != nil {
		_ = onProvisional(ctx, msg, voiceclient.SIPResponse{
			StatusCode: 180,
			Reason:     "Ringing",
			Headers: map[string][]string{
				"To": {msg.Headers["To"] + ";tag=carrier-tag"},
			},
		})
	}
	if tr.ringingCh != nil {
		select {
		case tr.ringingCh <- struct{}{}:
		default:
		}
	}
	if hold {
		select {
		case <-tr.cancelCh:
			return voiceclient.SIPResponse{
				StatusCode: 487,
				Reason:     "Request Terminated",
				Headers:    map[string][]string{"To": {msg.Headers["To"] + ";tag=carrier-tag"}},
			}, nil
		case <-ctx.Done():
			return voiceclient.SIPResponse{}, ctx.Err()
		}
	}
	sdp := "v=0\r\n" +
		"o=- 1 1 IN IP4 10.0.0.1\r\n" +
		"s=-\r\n" +
		"c=IN IP4 10.0.0.1\r\n" +
		"t=0 0\r\n" +
		"m=audio 49170 RTP/AVP 0 101\r\n" +
		"a=rtpmap:0 PCMU/8000\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\n" +
		"a=fmtp:101 0-15\r\n" +
		"a=ptime:20\r\n" +
		"a=sendrecv\r\n"
	return voiceclient.SIPResponse{
		StatusCode: 200,
		Reason:     "OK",
		Headers: map[string][]string{
			"To":              {msg.Headers["To"] + ";tag=carrier-tag"},
			"Contact":         {"<sip:carrier@10.0.0.1:5060>"},
			"Content-Type":    {"application/sdp"},
			"Session-Expires": {"1800;refresher=uas"},
		},
		Body: []byte(sdp),
	}, nil
}

func (tr *outboundLifecycleSIPTransport) RoundTripRequest(_ context.Context, msg voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	tr.mu.Lock()
	tr.requestMethods = append(tr.requestMethods, msg.Method)
	tr.mu.Unlock()
	if msg.Method == "CANCEL" && tr.cancelCh != nil {
		select {
		case <-tr.cancelCh:
		default:
			close(tr.cancelCh)
		}
	}
	return voiceclient.SIPResponse{StatusCode: 200, Reason: "OK"}, nil
}

func (tr *outboundLifecycleSIPTransport) CancelInvite(_ context.Context, _ voiceclient.SIPRequestMessage, cancelMsg voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, voiceclient.SIPResponse, bool, error) {
	tr.mu.Lock()
	tr.requestMethods = append(tr.requestMethods, cancelMsg.Method)
	tr.mu.Unlock()
	if tr.cancelCh != nil {
		select {
		case <-tr.cancelCh:
		default:
			close(tr.cancelCh)
		}
	}
	return voiceclient.SIPResponse{StatusCode: 200, Reason: "OK"},
		voiceclient.SIPResponse{
			StatusCode: 487,
			Reason:     "Request Terminated",
			Headers:    map[string][]string{"To": {cancelMsg.Headers["To"] + ";tag=carrier-tag"}},
		}, true, nil
}

func (tr *outboundLifecycleSIPTransport) WriteRequest(_ context.Context, msg voiceclient.SIPRequestMessage) error {
	tr.mu.Lock()
	tr.writtenMethods = append(tr.writtenMethods, msg.Method)
	tr.mu.Unlock()
	return nil
}

func setupRunningMobileClientForOutboundTest(t *testing.T, tr *outboundLifecycleSIPTransport, eventCh chan Event) *Client {
	t.Helper()
	sess := newBlockingPacketSession()
	stack, err := usernet.Open(context.Background(), sess, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stack.Close(context.Background()) })

	client, err := NewClient(Config{
		IMSI:          "234330000000001",
		MCC:           "234",
		MNC:           "33",
		Codec:         "PCMU",
		MediaBufferMS: 200,
		SIMAuth:       fakeSIMAuth{},
		OnEvent: func(ev Event) {
			if eventCh != nil {
				select {
				case eventCh <- ev:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	profile := voiceclient.IMSProfile{
		IMPI:   "234330000000001@ims.mnc033.mcc234.3gppnetwork.org",
		IMPU:   "sip:234330000000001@ims.mnc033.mcc234.3gppnetwork.org",
		Domain: "ims.mnc033.mcc234.3gppnetwork.org",
	}
	binding := voiceclient.RegistrationBinding{
		PublicIdentity: "sip:+447700900123@ims.mnc033.mcc234.3gppnetwork.org",
		ContactURI:     "sip:ue@10.0.0.2:5060",
		AssociatedURIs: []string{"sip:+447700900123@ims.mnc033.mcc234.3gppnetwork.org", "tel:+447700900123"},
	}
	tracker := newMobileMessageTracker(client.emitEvent)
	msgSvc := messaging.NewService("android-local", "234330000000001", tracker, nil)
	inbound, err := newMobileInboundHandler(msgSvc, tracker, client.emitEvent)
	if err != nil {
		t.Fatal(err)
	}
	if err := inbound.ConfigureVoice(stack, "10.0.0.2", binding.ContactURI, "mob-in", "MDD-Agent", profile, binding, tr); err != nil {
		t.Fatal(err)
	}

	rt := &mobileRuntime{
		stack:        stack,
		localIP:      "10.0.0.2",
		deviceID:     "android-local",
		imsi:         "234330000000001",
		pdnFamily:    "v4",
		epdgAddress:  "epdg.epc.mnc033.mcc234.pub.3gppnetwork.org",
		messaging:    msgSvc,
		inbound:      inbound,
		closeTimeout: time.Second,
	}
	rt.core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered:     true,
		StatusCode:     200,
		Profile:        profile,
		Binding:        binding,
		VoiceTransport: tr,
	})
	inbound.SetCallAvailability(func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return client.activeCall == nil
	})
	client.mu.Lock()
	client.runtime = rt
	client.state = "running"
	client.code = "ready"
	client.mu.Unlock()
	return client
}

func TestClientOutboundCallHandlesRemoteSessionUpdateAndRemoteBye(t *testing.T) {
	eventCh := make(chan Event, 16)
	tr := &outboundLifecycleSIPTransport{}
	client := setupRunningMobileClientForOutboundTest(t, tr, eventCh)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	callID, err := client.Dial(ctx, "out-remote-bye-1", "+448000480408")
	if err != nil || callID != "out-remote-bye-1" {
		t.Fatalf("Dial() = %q, %v", callID, err)
	}
	if got := client.Status().ActiveCallID; got != "out-remote-bye-1" {
		t.Fatalf("Status().ActiveCallID = %q, want out-remote-bye-1", got)
	}

	// 1. Carrier sends RFC 4028 session-timer refresh SIP UPDATE on the outbound dialog.
	updateResponses := client.runtime.inbound.HandleSIPIncoming(ctx, voiceclient.SIPIncomingRequest{
		Method: "UPDATE",
		URI:    "sip:ue@10.0.0.2:5060",
		Headers: map[string][]string{
			"Via":             {"SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bKupd1"},
			"From":            {"<sip:+448000480408@ims.mnc033.mcc234.3gppnetwork.org>;tag=carrier-tag"},
			"To":              {"<sip:+447700900123@ims.mnc033.mcc234.3gppnetwork.org>;tag=vowifi-go"},
			"Call-ID":         {"out-remote-bye-1"},
			"CSeq":            {"2 UPDATE"},
			"Max-Forwards":    {"70"},
			"Session-Expires": {"1800;refresher=uas"},
			"Supported":       {"timer"},
		},
	})
	if len(updateResponses) != 1 || updateResponses[0].StatusCode != 200 {
		t.Fatalf("outbound dialog SIP UPDATE responses = %+v, want single 200 OK", updateResponses)
	}
	if !strings.Contains(updateResponses[0].Headers["Session-Expires"], "1800") {
		t.Fatalf("expected Session-Expires echoed on outbound UPDATE 200 OK, got %+v", updateResponses[0].Headers)
	}

	// 2. Remote party hangs up: carrier sends incoming SIP BYE for the outbound Call-ID.
	byeResponses := client.runtime.inbound.HandleSIPIncoming(ctx, voiceclient.SIPIncomingRequest{
		Method: "BYE",
		URI:    "sip:ue@10.0.0.2:5060",
		Headers: map[string][]string{
			"Via":          {"SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bKbye1"},
			"From":         {"<sip:+448000480408@ims.mnc033.mcc234.3gppnetwork.org>;tag=carrier-tag"},
			"To":           {"<sip:+447700900123@ims.mnc033.mcc234.3gppnetwork.org>;tag=vowifi-go"},
			"Call-ID":      {"out-remote-bye-1"},
			"CSeq":         {"3 BYE"},
			"Max-Forwards": {"70"},
		},
	})
	if len(byeResponses) != 1 || byeResponses[0].StatusCode != 200 {
		t.Fatalf("outbound dialog remote SIP BYE responses = %+v, want 200 OK (got 481 before fix)", byeResponses)
	}

	sawEnded := false
	deadline := time.After(2 * time.Second)
	for !sawEnded {
		select {
		case ev := <-eventCh:
			if ev.Kind == EventCallEnded && ev.CallID == "out-remote-bye-1" && ev.Code == "ended" {
				sawEnded = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventCallEnded after remote SIP BYE on outbound call")
		}
	}
	if got := client.Status().ActiveCallID; got != "" {
		t.Fatalf("ActiveCallID still %q after remote BYE", got)
	}
	tr.mu.Lock()
	reqMethods := append([]string(nil), tr.requestMethods...)
	tr.mu.Unlock()
	for _, m := range reqMethods {
		if m == "BYE" {
			t.Fatalf("remote BYE must not trigger redundant outbound BYE: requestMethods=%v", reqMethods)
		}
	}
}

func TestClientHangupDuringRingingDialSendsSIPCancel(t *testing.T) {
	eventCh := make(chan Event, 16)
	tr := &outboundLifecycleSIPTransport{
		holdInvite: true,
		ringingCh:  make(chan struct{}, 1),
		cancelCh:   make(chan struct{}),
	}
	client := setupRunningMobileClientForOutboundTest(t, tr, eventCh)

	dialErrCh := make(chan error, 1)
	go func() {
		_, err := client.Dial(context.Background(), "out-cancel-1", "+448000480408")
		dialErrCh <- err
	}()

	select {
	case <-tr.ringingCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for outbound INVITE to reach 180 Ringing")
	}

	hangupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Hangup(hangupCtx, "out-cancel-1"); err != nil {
		t.Fatalf("Hangup() during ringing outbound call failed: %v", err)
	}

	select {
	case <-dialErrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Dial() did not return after local Hangup cancellation")
	}

	tr.mu.Lock()
	reqMethods := append([]string(nil), tr.requestMethods...)
	tr.mu.Unlock()
	sawCancel := false
	for _, m := range reqMethods {
		if m == "CANCEL" {
			sawCancel = true
		}
	}
	if !sawCancel {
		t.Fatalf("expected SIP CANCEL to be sent on Hangup during ringing, got requestMethods=%v", reqMethods)
	}
	if got := client.Status().ActiveCallID; got != "" {
		t.Fatalf("ActiveCallID=%q after canceled dial, want empty", got)
	}
	sawHangupEvent := false
	deadline := time.After(time.Second)
	for !sawHangupEvent {
		select {
		case ev := <-eventCh:
			if ev.Kind == EventCallEnded && ev.CallID == "out-cancel-1" && ev.Code == "hangup" {
				sawHangupEvent = true
			}
		case <-deadline:
			t.Fatal("expected EventCallEnded(Code=hangup) after canceling ringing call")
		}
	}
}
