package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type fakeHeadlessEndpoint struct {
	format      telephony.AudioFormat
	uplinkCh    chan []byte
	downlinkMu  sync.Mutex
	downlinkGot [][]byte
	downlinkSig chan struct{}
	closed      atomic.Bool
	done        chan struct{}
}

func newFakeHeadlessEndpoint(format telephony.AudioFormat) *fakeHeadlessEndpoint {
	return &fakeHeadlessEndpoint{
		format:      format,
		uplinkCh:    make(chan []byte, 16),
		downlinkSig: make(chan struct{}, 16),
		done:        make(chan struct{}),
	}
}

func (f *fakeHeadlessEndpoint) Format() telephony.AudioFormat { return f.format }

func (f *fakeHeadlessEndpoint) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	select {
	case frame := <-f.uplinkCh:
		return frame, nil
	case <-f.done:
		return nil, errPCMPipeClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeHeadlessEndpoint) WriteDownlinkFrame(pcm []byte) error {
	if f.closed.Load() {
		return errPCMPipeClosed
	}
	cp := append([]byte(nil), pcm...)
	f.downlinkMu.Lock()
	f.downlinkGot = append(f.downlinkGot, cp)
	f.downlinkMu.Unlock()
	select {
	case f.downlinkSig <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeHeadlessEndpoint) Close() error {
	if f.closed.CompareAndSwap(false, true) {
		close(f.done)
	}
	return nil
}

func (f *fakeHeadlessEndpoint) receivedDownlink() [][]byte {
	f.downlinkMu.Lock()
	defer f.downlinkMu.Unlock()
	out := make([][]byte, len(f.downlinkGot))
	copy(out, f.downlinkGot)
	return out
}

func syntheticPCMFrame(tag uint16) []byte {
	frame := make([]byte, telephony.FrameBytes8kHz)
	for i := 0; i < telephony.FrameSamples8kHz; i++ {
		binary.LittleEndian.PutUint16(frame[i*2:i*2+2], tag+uint16(i))
	}
	return frame
}

func TestHeadlessAudioPumpFormatEnforcementEpochFenceAndZeroWASAPI(t *testing.T) {
	// 1. Nil endpoint MUST fail closed (never fall back to WASAPI).
	if _, err := newHeadlessAudioPump(context.Background(), nil, 1, nil, nil, nil); !errors.Is(err, errHostedAudioEndpointRequired) {
		t.Fatalf("expected errHostedAudioEndpointRequired for nil endpoint, got %v", err)
	}

	// 2. Non-8kHz (e.g. 16 kHz) format MUST be rejected fail-closed.
	ep16k := newFakeHeadlessEndpoint(telephony.PCM16kMono20ms())
	if _, err := newHeadlessAudioPump(context.Background(), ep16k, 1, nil, nil, nil); !errors.Is(err, errHostedAudioFormatInvalid) {
		t.Fatalf("expected errHostedAudioFormatInvalid for 16kHz endpoint, got %v", err)
	}

	// 3. Valid 8 kHz headless endpoint delivers synthetic downlink & uplink (including muted zero frames) with zero WASAPI.
	ep := newFakeHeadlessEndpoint(telephony.PCM8kMono20ms())
	var (
		upMu      sync.Mutex
		upSent    [][]byte
		txCount   atomic.Uint64
		rxCount   atomic.Uint64
		upReadyCh = make(chan struct{}, 8)
	)
	pump, err := newHeadlessAudioPump(context.Background(), ep, 10, func(frame []byte) error {
		upMu.Lock()
		upSent = append(upSent, append([]byte(nil), frame...))
		upMu.Unlock()
		select {
		case upReadyCh <- struct{}{}:
		default:
		}
		return nil
	}, func() { txCount.Add(1) }, func() { rxCount.Add(1) })
	if err != nil {
		t.Fatalf("newHeadlessAudioPump failed: %v", err)
	}
	defer pump.Close()

	// Stale epoch downlink frame MUST be rejected before touching endpoint.
	if pump.DeliverDownlink(9, syntheticPCMFrame(0x1111)) {
		t.Fatal("stale epoch downlink frame must be rejected")
	}
	if pump.StaleDownlink() != 1 {
		t.Fatalf("expected StaleDownlink=1, got %d", pump.StaleDownlink())
	}

	// Current epoch downlink frame MUST reach headless endpoint even though WASAPI is absent.
	wantDown := syntheticPCMFrame(0x2222)
	if !pump.DeliverDownlink(10, wantDown) {
		t.Fatal("current epoch downlink frame should be accepted")
	}
	select {
	case <-ep.downlinkSig:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for downlink frame on headless endpoint")
	}
	gotDown := ep.receivedDownlink()
	if len(gotDown) != 1 || !bytes.Equal(gotDown[0], wantDown) {
		t.Fatalf("unexpected downlink payload: count=%d", len(gotDown))
	}
	if rxCount.Load() != 1 {
		t.Fatalf("expected rxCount=1, got %d", rxCount.Load())
	}

	// Uplink synthetic voice frame + muted zero-filled 320B liveness frame MUST both pass through.
	wantUp := syntheticPCMFrame(0x3333)
	zeroMuted := make([]byte, telephony.FrameBytes8kHz)
	ep.uplinkCh <- wantUp
	ep.uplinkCh <- zeroMuted

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if txCount.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	upMu.Lock()
	defer upMu.Unlock()
	if len(upSent) != 2 || !bytes.Equal(upSent[0], wantUp) || !bytes.Equal(upSent[1], zeroMuted) {
		t.Fatalf("unexpected uplink frames: len=%d", len(upSent))
	}

	// Bilateral ResetEpoch rejects old epoch 10 frames cleanly.
	pump.ResetEpoch(11)
	if pump.DeliverDownlink(10, syntheticPCMFrame(0x4444)) {
		t.Fatal("old epoch frame must be rejected after ResetEpoch(11)")
	}
}

func TestBoundedPCMQueueDropOldestBackpressureNeverBlocks(t *testing.T) {
	q := newBoundedPCMQueue(hostedPCMQueueFrames, 1)
	defer q.Close()

	// Enqueue 100 rapid 320B frames without any consumer reading -> must NEVER block
	// and must retain ONLY the latest 5 frames (100ms low-latency drop-oldest window).
	start := time.Now()
	for i := 0; i < 100; i++ {
		ok, _ := q.Enqueue(1, syntheticPCMFrame(uint16(i)))
		if !ok {
			t.Fatalf("enqueue %d unexpectedly failed", i)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("non-blocking PCM enqueue took too long (%v)", elapsed)
	}
	if dropped := q.DroppedCount(); dropped != 95 {
		t.Fatalf("expected 95 oldest frames dropped, got %d", dropped)
	}

	// Verify the 5 retained frames are strictly frames 95..99 in FIFO order.
	for want := 95; want < 100; want++ {
		frame, ep, err := q.Dequeue(context.Background())
		if err != nil {
			t.Fatalf("dequeue frame %d failed: %v", want, err)
		}
		if ep != 1 || !bytes.Equal(frame, syntheticPCMFrame(uint16(want))) {
			t.Fatalf("expected retained frame %d, got mismatch (epoch=%d)", want, ep)
		}
	}

	// Invalid frame length (e.g. 640B 16kHz frame) MUST be rejected.
	if ok, _ := q.Enqueue(1, make([]byte, telephony.FrameBytes16kHz)); ok {
		t.Fatal("640-byte 16kHz frame must be rejected by 8kHz boundedPCMQueue")
	}
}

func TestHostedPCMPipeRelayAuthCanaryFlushDuplexAndClose(t *testing.T) {
	secret, _, err := generatePCMPipeSecret()
	if err != nil {
		t.Fatalf("generatePCMPipeSecret: %v", err)
	}

	// 1. Wrong pipe secret MUST be rejected fail-closed.
	badLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	wrongSecret := append([]byte(nil), secret...)
	wrongSecret[0] ^= 0xFF
	srvErrCh := make(chan error, 1)
	go func() {
		_, aErr := acceptHostedPCMPipeServer(context.Background(), badLn, secret, 1)
		srvErrCh <- aErr
	}()
	_, cliErr := connectHostedPCMPipeEndpoint(context.Background(), func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", badLn.Addr().String())
	}, wrongSecret, 1, nil)
	if cliErr == nil {
		t.Fatal("expected client handshake failure on wrong pipe secret")
	}
	if aErr := <-srvErrCh; !errors.Is(aErr, errPCMPipeAuthFailed) {
		t.Fatalf("expected errPCMPipeAuthFailed on server, got %v", aErr)
	}

	// 2. Full authenticated per-call binary PCM pipe relay: Canary -> Flush -> Duplex 320B PCM -> Clean Close.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var flushEpoch atomic.Uint64
	flushedCh := make(chan uint64, 1)

	srvReady := make(chan *hostedPCMPipeServer, 1)
	srvAcceptErr := make(chan error, 1)
	go func() {
		srv, aErr := acceptHostedPCMPipeServer(context.Background(), ln, secret, 1)
		if aErr != nil {
			srvAcceptErr <- aErr
			return
		}
		srvReady <- srv
	}()

	ep, err := connectHostedPCMPipeEndpoint(context.Background(), func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	}, secret, 1, func(next uint64) {
		flushEpoch.Store(next)
		select {
		case flushedCh <- next:
		default:
		}
	})
	if err != nil {
		t.Fatalf("connectHostedPCMPipeEndpoint failed: %v", err)
	}
	defer ep.Close()

	var srv *hostedPCMPipeServer
	select {
	case srv = <-srvReady:
	case aErr := <-srvAcceptErr:
		t.Fatalf("acceptHostedPCMPipeServer failed: %v", aErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out accepting hosted PCM pipe")
	}
	defer srv.Close()

	// Pre-admission canary probe echoes cleanly isolated from carrier helper & WASAPI.
	challenge := []byte("canary-epoch-1-nonce-abcdef0123456789")
	canaryCtx, canaryCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer canaryCancel()
	if err := srv.RunCanary(canaryCtx, challenge); err != nil {
		t.Fatalf("RunCanary failed: %v", err)
	}

	// Bilateral flush advances call epoch to 2 before live carrier PCM admission.
	if err := srv.SendFlush(2); err != nil {
		t.Fatalf("SendFlush failed: %v", err)
	}
	select {
	case gotEpoch := <-flushedCh:
		if gotEpoch != 2 {
			t.Fatalf("expected flush epoch 2, got %d", gotEpoch)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for interactive endpoint flush")
	}

	// Full-duplex 320B PCM exchange: Session-0 -> interactive uplink AND interactive downlink -> Session-0.
	callerToCarrier := syntheticPCMFrame(0x5500)
	carrierToCaller := syntheticPCMFrame(0x6600)
	if err := srv.WriteUplinkFrame(callerToCarrier); err != nil {
		t.Fatalf("WriteUplinkFrame failed: %v", err)
	}
	if err := ep.WriteDownlinkFrame(carrierToCaller); err != nil {
		t.Fatalf("WriteDownlinkFrame failed: %v", err)
	}

	ioCtx, ioCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ioCancel()
	gotUplink, err := ep.ReadUplinkFrame(ioCtx)
	if err != nil || !bytes.Equal(gotUplink, callerToCarrier) {
		t.Fatalf("uplink PCM mismatch: err=%v len=%d", err, len(gotUplink))
	}
	gotDownlink, err := srv.ReadDownlinkFrame(ioCtx)
	if err != nil || !bytes.Equal(gotDownlink, carrierToCaller) {
		t.Fatalf("downlink PCM mismatch: err=%v len=%d", err, len(gotDownlink))
	}

	// Invalid frame size rejected cleanly.
	if err := ep.WriteDownlinkFrame(make([]byte, 640)); !errors.Is(err, telephony.ErrInvalidPCMFrame) {
		t.Fatalf("expected ErrInvalidPCMFrame on 640B write, got %v", err)
	}

	// Clean close terminates both ends cleanly.
	_ = srv.Close()
	_ = ep.Close()
}

func TestDesktopCallsLoserHangupGuardAndMalformedSMSOutcome(t *testing.T) {
	// Unconfirmed / losing incoming call claimants MUST NEVER send carrier hangup
	// on shared CallID across preparing, signalling, or start_unknown phases.
	for _, phase := range []string{"preparing", "signalling", "start_unknown", "ending"} {
		if shouldSendCarrierHangupOnDesktopClose("in", phase, false) {
			t.Fatalf("unconfirmed incoming call (phase=%q, admissionOK=false) must NOT send carrier hangup", phase)
		}
	}
	// Confirmed incoming owner MUST send carrier hangup.
	if !shouldSendCarrierHangupOnDesktopClose("in", "active", true) {
		t.Fatal("confirmed incoming call (admissionOK=true) must send carrier hangup")
	}
	// Outbound call before signalling (preparing) releases local media only.
	if shouldSendCarrierHangupOnDesktopClose("out", "preparing", false) {
		t.Fatal("outbound preparing call before signalling must not send carrier hangup")
	}
	// Outbound call after signalling or active MUST send carrier hangup.
	for _, phase := range []string{"signalling", "start_unknown", "active"} {
		if !shouldSendCarrierHangupOnDesktopClose("out", phase, phase == "active") {
			t.Fatalf("outbound call (phase=%q) must send carrier hangup", phase)
		}
	}

	// Malformed post-dispatch helper SMS JSON MUST stay dispatched_uncertain (NEVER "failed").
	msgState, intentState, _, outcome, unmarshalErr := evaluatePostDispatchHelperSMSOutcome(
		[]byte("{corrupt-json"),
		false,
		"helper_error",
		nil,
		"op-malformed-1",
		"msg-malformed-1",
	)
	if unmarshalErr == nil {
		t.Fatal("expected unmarshalErr for corrupt JSON")
	}
	if msgState != "uncertain" || intentState != "dispatched_uncertain" {
		t.Fatalf("malformed SMS reply must stay dispatched_uncertain, got msgState=%q intentState=%q", msgState, intentState)
	}
	if !outcome.PossiblyDispatched || outcome.DeliveryState != telephony.SMSDeliveryUnknown || !outcome.ProhibitsAutomaticRetry() {
		t.Fatalf("malformed SMS reply must prohibit automatic retry: %+v", outcome)
	}
}
