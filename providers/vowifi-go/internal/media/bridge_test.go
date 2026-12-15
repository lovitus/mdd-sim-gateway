// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/zaf/g711"
)

func TestBridgeCarriesBidirectionalNonSilentAudioOverUserspaceStack(t *testing.T) {
	clientStack, peerStack := openMediaStackPair(t)
	peerRTP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5000")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTP.Close()
	peerRTCP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5001")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTCP.Close()
	bridge, err := Open(context.Background(), clientStack, Config{
		LocalRTP: "10.0.0.1:4000", LocalRTCP: "10.0.0.1:4001",
		RemoteRTP: "10.0.0.2:5000", RemoteRTCP: "10.0.0.2:5001",
		Codec: CodecPCMU, BufferMS: 2000, SSRC: 0x10203040,
		InitialSequence: 100, InitialTimestamp: 1000, RTCPInterval: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close(context.Background()) })

	browserPCM := nonSilentPCM(12000)
	accepted, err := bridge.WritePCM(browserPCM, time.Now())
	if err != nil || !accepted {
		t.Fatalf("WritePCM() = %v, %v", accepted, err)
	}
	_ = peerRTP.SetReadDeadline(time.Now().Add(2 * time.Second))
	wire := make([]byte, 2048)
	size, source, err := peerRTP.ReadFrom(wire)
	if err != nil {
		t.Fatal(err)
	}
	var outbound rtp.Packet
	if err := outbound.Unmarshal(wire[:size]); err != nil {
		t.Fatal(err)
	}
	if outbound.PayloadType != 0 || outbound.SequenceNumber != 100 || outbound.Timestamp != 1000 ||
		outbound.SSRC != 0x10203040 || !hasSignal(g711.DecodeUlaw(outbound.Payload)) {
		t.Fatalf("outbound RTP = %+v, signal=%v", outbound.Header, hasSignal(g711.DecodeUlaw(outbound.Payload)))
	}

	response := rtp.Packet{Header: rtp.Header{
		Version: 2, PayloadType: 0, SequenceNumber: 900, Timestamp: 8000, SSRC: 0x55667788,
	}, Payload: g711.EncodeUlaw(nonSilentPCM(-9000))}
	responseWire, err := response.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peerRTP.WriteTo(responseWire, source); err != nil {
		t.Fatal(err)
	}
	select {
	case received := <-bridge.PCM():
		if len(received.Data) != PCMFrameBytes || !hasSignal(received.Data) {
			t.Fatalf("received PCM bytes=%d signal=%v", len(received.Data), hasSignal(received.Data))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for IMS-to-browser PCM")
	}

	_ = peerRTCP.SetReadDeadline(time.Now().Add(2 * time.Second))
	var sender *rtcp.SenderReport
	for sender == nil || len(sender.Reports) == 0 {
		size, _, err = peerRTCP.ReadFrom(wire)
		if err != nil {
			t.Fatal(err)
		}
		reports, parseErr := rtcp.Unmarshal(wire[:size])
		if parseErr != nil || len(reports) != 1 {
			t.Fatalf("RTCP reports=%d error=%v", len(reports), parseErr)
		}
		sender, _ = reports[0].(*rtcp.SenderReport)
	}
	if sender.Reports[0].SSRC != 0x55667788 || sender.PacketCount == 0 || sender.OctetCount == 0 {
		t.Fatalf("RTCP sender report = %#v", sender)
	}

	closeContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := bridge.Close(closeContext); err != nil {
		t.Fatal(err)
	}
	if accepted, err := bridge.WritePCM(browserPCM, time.Now()); accepted || !errors.Is(err, ErrClosed) {
		t.Fatalf("WritePCM(after close) = %v, %v", accepted, err)
	}
	drainPackets(peerRTP)
	_ = peerRTP.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, _, err := peerRTP.ReadFrom(wire); err == nil || !isTimeout(err) {
		t.Fatalf("RTP after close error = %v, want timeout", err)
	}
	stats := bridge.Stats()
	if stats.BrowserFramesAccepted != 1 || stats.RTPPacketsSent == 0 ||
		stats.RTPPacketsReceived != 1 || stats.PCMFramesDelivered != 1 || stats.RTCPPacketsSent == 0 {
		t.Fatalf("bridge stats = %+v", stats)
	}
}

func TestBridgeReservesOfferPortsBeforeRemoteSDPIsKnown(t *testing.T) {
	clientStack, peerStack := openMediaStackPair(t)
	peerRTP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5200")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTP.Close()
	peerRTCP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5201")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTCP.Close()
	bridge, err := Open(context.Background(), clientStack, Config{
		LocalRTP: "10.0.0.1:4200", LocalRTCP: "10.0.0.1:4201",
		Codec: CodecPCMU, BufferMS: 2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close(context.Background())
	rtpAddress, rtcpAddress, err := bridge.LocalEndpoints()
	if err != nil || rtpAddress.String() != "10.0.0.1:4200" || rtcpAddress.String() != "10.0.0.1:4201" {
		t.Fatalf("LocalEndpoints() = %v, %v, %v", rtpAddress, rtcpAddress, err)
	}
	if accepted, err := bridge.WritePCM(nonSilentPCM(7000), time.Now()); err != nil || !accepted {
		t.Fatalf("WritePCM(before answer) = %v, %v", accepted, err)
	}
	_ = peerRTP.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := peerRTP.ReadFrom(make([]byte, 2048)); err == nil || !isTimeout(err) {
		t.Fatalf("RTP escaped before remote SDP: %v", err)
	}
	if err := bridge.SetRemote("10.0.0.2:5200", "10.0.0.2:5201"); err != nil {
		t.Fatal(err)
	}
	_ = peerRTP.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := peerRTP.ReadFrom(make([]byte, 2048)); err != nil {
		t.Fatalf("reserved RTP socket did not use SDP answer: %v", err)
	}
}

func TestBridgeDropsStaleAndOverflowWithoutClosingMedia(t *testing.T) {
	clientStack, peerStack := openMediaStackPair(t)
	peerRTP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5100")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTP.Close()
	peerRTCP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5101")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTCP.Close()
	runContext, stop := context.WithCancel(context.Background())
	bridge, err := Open(runContext, clientStack, Config{
		LocalRTP: "10.0.0.1:4100", LocalRTCP: "10.0.0.1:4101",
		RemoteRTP: "10.0.0.2:5100", RemoteRTCP: "10.0.0.2:5101",
		Codec: CodecPCMA, BufferMS: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close(context.Background())
	accepted, err := bridge.WritePCM(nonSilentPCM(5000), time.Now().Add(-time.Second))
	if err != nil || accepted {
		t.Fatalf("stale WritePCM() = %v, %v", accepted, err)
	}
	if bridge.Stats().BrowserFramesStale != 1 {
		t.Fatalf("stats = %+v", bridge.Stats())
	}
	pcm := nonSilentPCM(5000)
	for index := 0; index < 20; index++ {
		if _, err := bridge.WritePCM(pcm, time.Now()); err != nil {
			t.Fatalf("WritePCM(%d) error = %v", index, err)
		}
	}
	if bridge.Stats().BrowserFramesDropped == 0 {
		t.Fatalf("bounded queue did not drop overflow: %+v", bridge.Stats())
	}
	select {
	case err := <-bridge.Errors():
		if err != nil {
			t.Fatalf("media queue pressure closed bridge: %v", err)
		}
	default:
	}
	stop()
	select {
	case _, open := <-bridge.PCM():
		if open {
			t.Fatal("PCM output remained open after parent cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("parent cancellation did not close media bridge")
	}
	if accepted, err := bridge.WritePCM(pcm, time.Now()); accepted || !errors.Is(err, ErrClosed) {
		t.Fatalf("WritePCM(after cancel) = %v, %v", accepted, err)
	}
}

func TestRemoteSequenceWrapProducesExtendedRTCPSequence(t *testing.T) {
	bridge := &Bridge{}
	if !bridge.acceptSequence(0xFFFF, 77) || !bridge.acceptSequence(0, 77) {
		t.Fatal("valid RTP wrap was rejected")
	}
	if got := bridge.remoteCycles | uint32(bridge.remoteSequence); got != 0x10000 {
		t.Fatalf("extended sequence = %#x, want 0x10000", got)
	}
}

type zeroAllocCodec struct {
	payload []byte
}

func (c zeroAllocCodec) ValidateRTP([]byte) error         { return nil }
func (c zeroAllocCodec) EncodePCM([]byte) ([]byte, error) { return c.payload, nil }
func (c zeroAllocCodec) DecodeRTP([]byte) ([]byte, error) { return make([]byte, PCMFrameBytes), nil }
func (c zeroAllocCodec) Close()                           {}

type sinkPacketConn struct {
	lastLen int
	last    []byte
	capture bool
}

func (s *sinkPacketConn) ReadFrom([]byte) (int, net.Addr, error) { return 0, nil, io.EOF }
func (s *sinkPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	s.lastLen = len(p)
	if s.capture {
		s.last = append(s.last[:0], p...)
	}
	return len(p), nil
}
func (s *sinkPacketConn) Close() error { return nil }
func (s *sinkPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 4000}
}
func (s *sinkPacketConn) SetDeadline(time.Time) error      { return nil }
func (s *sinkPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (s *sinkPacketConn) SetWriteDeadline(time.Time) error { return nil }

func newTestWriteBridge(payload []byte, initialTXBufCap int, capture bool) (*Bridge, *sinkPacketConn) {
	conn := &sinkPacketConn{capture: capture}
	ready := make(chan struct{})
	close(ready)
	var txBuf []byte
	if initialTXBufCap > 0 {
		txBuf = make([]byte, initialTXBufCap)
	}
	bridge := &Bridge{
		rtpConn:        conn,
		rtpPeer:        &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 5000},
		payloadType:    0,
		frames:         zeroAllocCodec{payload: payload},
		ssrc:           0x12345678,
		ctx:            context.Background(),
		peerReady:      ready,
		sendEnabled:    true,
		receiveEnabled: true,
		txBuf:          txBuf,
	}
	return bridge, conn
}

func TestBridgeWriteRTPZeroAllocAndGrowsTXBuf(t *testing.T) {
	payload := make([]byte, 160)
	bridge, conn := newTestWriteBridge(payload, 1500, false)
	frame := PCMFrame{Data: make([]byte, PCMFrameBytes), CapturedAt: time.Now()}

	if !bridge.writeRTP(frame, false) {
		t.Fatal("warmup writeRTP failed")
	}
	allocs := testing.AllocsPerRun(100, func() {
		if !bridge.writeRTP(frame, false) {
			t.Fatal("writeRTP failed")
		}
	})
	if allocs != 0 {
		t.Fatalf("writeRTP allocated %.2f allocs/op, want 0", allocs)
	}
	if conn.lastLen != 12+len(payload) {
		t.Fatalf("written RTP len = %d, want %d", conn.lastLen, 12+len(payload))
	}

	// Verify txBuf grows cleanly when a packet exceeds initial txBuf length.
	largePayload := make([]byte, 2000)
	for i := range largePayload {
		largePayload[i] = byte(i)
	}
	growBridge, growConn := newTestWriteBridge(largePayload, 64, true)
	if !growBridge.writeRTP(frame, false) {
		t.Fatal("grow writeRTP failed")
	}
	if growConn.lastLen != 12+len(largePayload) {
		t.Fatalf("large RTP len = %d, want %d", growConn.lastLen, 12+len(largePayload))
	}
	var pkt rtp.Packet
	if err := pkt.Unmarshal(growConn.last); err != nil {
		t.Fatalf("unmarshal large RTP failed: %v", err)
	}
	if len(pkt.Payload) != len(largePayload) || pkt.Payload[1999] != largePayload[1999] {
		t.Fatalf("large RTP payload mismatch")
	}
}

func BenchmarkBridgeWriteRTP(b *testing.B) {
	payload := make([]byte, 160)
	bridge, _ := newTestWriteBridge(payload, 1500, false)
	frame := PCMFrame{Data: make([]byte, PCMFrameBytes), CapturedAt: time.Now()}
	if !bridge.writeRTP(frame, false) {
		b.Fatal("warmup writeRTP failed")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !bridge.writeRTP(frame, false) {
			b.Fatal("writeRTP failed")
		}
	}
}

func nonSilentPCM(value int16) []byte {
	pcm := make([]byte, PCMFrameBytes)
	for index := 0; index < FrameSamples; index++ {
		sample := value
		if index%2 == 1 {
			sample = -value
		}
		binary.LittleEndian.PutUint16(pcm[index*2:], uint16(sample))
	}
	return pcm
}

func hasSignal(pcm []byte) bool {
	for index := 0; index+1 < len(pcm); index += 2 {
		value := int16(binary.LittleEndian.Uint16(pcm[index:]))
		if value > 1000 || value < -1000 {
			return true
		}
	}
	return false
}

func drainPackets(connection net.PacketConn) {
	buffer := make([]byte, 2048)
	for {
		_ = connection.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
		if _, _, err := connection.ReadFrom(buffer); err != nil {
			return
		}
	}
}

func isTimeout(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

type linkedMediaSession struct {
	peer   *linkedMediaSession
	input  chan []byte
	done   chan struct{}
	closed sync.Once
}

func linkedMediaSessions() (*linkedMediaSession, *linkedMediaSession) {
	left := &linkedMediaSession{input: make(chan []byte, 256), done: make(chan struct{})}
	right := &linkedMediaSession{input: make(chan []byte, 256), done: make(chan struct{})}
	left.peer, right.peer = right, left
	return left, right
}

func (session *linkedMediaSession) Send(ctx context.Context, packet []byte) error {
	owned := append([]byte(nil), packet...)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-session.done:
		return io.EOF
	case <-session.peer.done:
		return io.EOF
	case session.peer.input <- owned:
		return nil
	}
}

func (session *linkedMediaSession) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-session.done:
		return nil, io.EOF
	case packet := <-session.input:
		return append([]byte(nil), packet...), nil
	}
}

func (session *linkedMediaSession) Close(context.Context) error {
	session.closed.Do(func() { close(session.done) })
	return nil
}

func openMediaStackPair(t *testing.T) (*usernet.Stack, *usernet.Stack) {
	t.Helper()
	leftPackets, rightPackets := linkedMediaSessions()
	left, err := usernet.Open(context.Background(), leftPackets, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	right, err := usernet.Open(context.Background(), rightPackets, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	})
	if err != nil {
		_ = left.Close(context.Background())
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeContext, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = left.Close(closeContext)
		_ = right.Close(closeContext)
	})
	return left, right
}

func TestBridgeSymmetricRTPNATPortLearningAndThirdPartyRejection(t *testing.T) {
	clientStack, peerStack := openMediaStackPair(t)
	natRTP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:6500")
	if err != nil {
		t.Fatal(err)
	}
	defer natRTP.Close()

	// Negotiate peer RTP on port 5000, while NAT actually transmits from 10.0.0.2:6500.
	bridge, err := Open(context.Background(), clientStack, Config{
		LocalRTP: "10.0.0.1:4300", LocalRTCP: "10.0.0.1:4301",
		RemoteRTP: "10.0.0.2:5000", RemoteRTCP: "10.0.0.2:5001",
		Codec: CodecPCMU, BufferMS: 1000, SSRC: 0x10203040,
		InitialSequence: 10, InitialTimestamp: 1600, RTCPInterval: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close(context.Background()) })

	// 1. Third-party IP packet MUST be rejected even with valid RTP header.
	pkt := rtp.Packet{
		Header: rtp.Header{
			Version: 2, PayloadType: CodecPCMU.PayloadType(), SequenceNumber: 1,
			Timestamp: 160, SSRC: 0x99887766,
		},
		Payload: g711.EncodeUlaw(nonSilentPCM(7000)),
	}
	wire, err := pkt.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	bridge.receivePacket(wire, &net.UDPAddr{IP: net.IPv4(10, 0, 0, 99), Port: 6500})
	if stats := bridge.Stats(); stats.RTPPacketsRejected != 1 {
		t.Fatalf("expected 1 rejected third-party packet, got %d", stats.RTPPacketsRejected)
	}

	// 2. Same peer IP from NAT-mapped port 6500 MUST be accepted and learned as rtpPeer.
	localAddr, err := net.ResolveUDPAddr("udp4", "10.0.0.1:4300")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := natRTP.WriteTo(wire, localAddr); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-bridge.PCM():
		if len(frame.Data) != PCMFrameBytes || !hasSignal(frame.Data) {
			t.Fatalf("unexpected NAT frame len=%d", len(frame.Data))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for symmetric NAT RTP frame")
	}

	// Verify outbound audio now targets NAT-learned port 6500.
	if accepted, err := bridge.WritePCM(nonSilentPCM(9000), time.Now()); err != nil || !accepted {
		t.Fatalf("WritePCM = %v, %v", accepted, err)
	}
	_ = natRTP.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := natRTP.ReadFrom(buf)
	if err != nil {
		t.Fatalf("expected outbound RTP routed to learned NAT port 6500: %v", err)
	}
	var out rtp.Packet
	if err := out.Unmarshal(buf[:n]); err != nil || out.SSRC != 0x10203040 {
		t.Fatalf("unexpected NAT outbound RTP: err=%v ssrc=%x", err, out.SSRC)
	}
}

type flakyEncodeCodec struct {
	payload []byte
	errFn   func(call int) error
	calls   int
}

func (c *flakyEncodeCodec) ValidateRTP([]byte) error { return nil }
func (c *flakyEncodeCodec) EncodePCM([]byte) ([]byte, error) {
	c.calls++
	if err := c.errFn(c.calls); err != nil {
		return nil, err
	}
	return c.payload, nil
}
func (c *flakyEncodeCodec) DecodeRTP([]byte) ([]byte, error) { return make([]byte, PCMFrameBytes), nil }
func (c *flakyEncodeCodec) Close()                           {}

func TestBridgeToleratesTransientEncodeFailuresAndFailsOnPersistentEncoderFault(t *testing.T) {
	rtpConn := &sinkPacketConn{capture: true}
	rtcpConn := &sinkPacketConn{}
	ready := make(chan struct{})
	close(ready)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	transientErr := errors.New("android AMediaCodec AMR-NB encode failed (-7)")
	payload := []byte{0xf4, 0x11, 0x22, 0x33}
	codec := &flakyEncodeCodec{
		payload: payload,
		errFn: func(call int) error {
			// Simulate 3 initial cold-start MediaCodec timeouts, then 1 success,
			// 2 mid-call transient timeouts, 1 success, then persistent failure.
			switch {
			case call <= 3:
				return transientErr
			case call == 4:
				return nil
			case call == 5 || call == 6:
				return transientErr
			case call == 7:
				return nil
			default:
				return transientErr
			}
		},
	}

	bridge := &Bridge{
		rtpConn:         rtpConn,
		rtcpConn:        rtcpConn,
		rtpPeer:         &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 5000},
		codec:           CodecAMR,
		payloadType:     CodecAMR.PayloadType(),
		frames:          codec,
		ssrc:            0x12345678,
		sequence:        100,
		timestamp:       1000,
		ctx:             ctx,
		cancel:          cancel,
		errors:          make(chan error, 1),
		peerReady:       ready,
		previousSilence: true,
		sendEnabled:     true,
		receiveEnabled:  true,
		txBuf:           make([]byte, 1500),
	}
	frame := PCMFrame{Data: make([]byte, PCMFrameBytes), CapturedAt: time.Now()}

	// 1. First 3 cold-start encode timeouts must NOT abort the call or write corrupt RTP.
	for step := 1; step <= 3; step++ {
		if !bridge.writeRTP(frame, false) {
			t.Fatalf("cold-start transient encode timeout at step %d aborted bridge", step)
		}
		if rtpConn.lastLen != 0 {
			t.Fatalf("unexpected RTP packet emitted on failed encode at step %d", step)
		}
		select {
		case err := <-bridge.Errors():
			t.Fatalf("unexpected fatal bridge error at step %d: %v", step, err)
		default:
		}
	}

	// 2. Call #4 succeeds: emits first RTP packet with Marker=true, seq=100, timestamp advanced across the 3 skipped 20ms frames.
	if !bridge.writeRTP(frame, false) {
		t.Fatal("first recovered encode after cold-start failed")
	}
	var firstPkt rtp.Packet
	if err := firstPkt.Unmarshal(rtpConn.last); err != nil {
		t.Fatalf("unmarshal first recovered RTP failed: %v", err)
	}
	if !firstPkt.Marker || firstPkt.SequenceNumber != 100 || firstPkt.Timestamp < 1000+3*FrameSamples {
		t.Fatalf("first recovered RTP header = %+v, want Marker=true seq=100 ts>=%d", firstPkt.Header, 1000+3*FrameSamples)
	}

	// 3. Two mid-call transient encode hiccups followed by recovery also keep the call alive and re-assert Marker=true after the gap.
	if !bridge.writeRTP(frame, false) || !bridge.writeRTP(frame, false) {
		t.Fatal("mid-call transient encode timeout aborted bridge")
	}
	if !bridge.writeRTP(frame, false) {
		t.Fatal("mid-call recovered encode failed")
	}
	var secondPkt rtp.Packet
	if err := secondPkt.Unmarshal(rtpConn.last); err != nil {
		t.Fatalf("unmarshal second recovered RTP failed: %v", err)
	}
	if !secondPkt.Marker || secondPkt.SequenceNumber != 101 || secondPkt.Timestamp < firstPkt.Timestamp+3*FrameSamples {
		t.Fatalf("second recovered RTP header = %+v, want Marker=true seq=101 ts>=%d", secondPkt.Header, firstPkt.Timestamp+3*FrameSamples)
	}

	// 4. Persistent consecutive encoder failure eventually fails the bridge cleanly.
	abortedAt := 0
	for attempt := 1; attempt <= 40; attempt++ {
		if !bridge.writeRTP(frame, false) {
			abortedAt = attempt
			break
		}
	}
	if abortedAt < 10 {
		t.Fatalf("persistent encoder failure aborted too early (abortedAt=%d)", abortedAt)
	}
	select {
	case err := <-bridge.Errors():
		if err == nil {
			t.Fatal("expected non-nil fatal bridge error after persistent encoder failure")
		}
	default:
		t.Fatal("expected fatal bridge error on bridge.Errors() after persistent encoder failure")
	}
}
