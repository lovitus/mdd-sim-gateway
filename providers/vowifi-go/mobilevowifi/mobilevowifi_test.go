// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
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

func (m *mockCallStream) PCM() <-chan media.PCMFrame               { return m.pcm }
func (m *mockCallStream) Errors() <-chan error                    { return m.errs }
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
	res, err := inbound.handleMessage(context.Background(), voicehost.IMSMessageRequest{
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
		stack:       stack,
		localIP:     "10.0.0.2",
		pdnFamily:   "v4",
		epdgAddress: "epdg.example.org",
		registration: runtimehost.IMSRegistrationResult{
			Registered: true,
		},
		closeTimeout: time.Second,
	}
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
