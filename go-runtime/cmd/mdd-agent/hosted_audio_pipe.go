package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	// hostedPCMQueueFrames bounds low-latency hosted voice buffering to 5 frames
	// (5 * 20ms = 100ms), dropping the oldest frame when full so congested PCM
	// never blocks helperProcess.readLoop or control teardown.
	hostedPCMQueueFrames = 5

	// Dedicated per-call binary PCM named-pipe frame types (zero per-frame JSON).
	pcmPipeFrameHello  byte = 0x01
	pcmPipeFrameReady  byte = 0x02
	pcmPipeFramePCM    byte = 0x03
	pcmPipeFrameCanary byte = 0x04
	pcmPipeFrameFlush  byte = 0x05
	pcmPipeFrameClose  byte = 0x06

	pcmPipeMaxPayloadBytes   = 4096
	pcmPipeSecretBytes       = 32
	pcmPipeHandshakeTimeout  = 5 * time.Second
	pcmPipeWriteFrameTimeout = 2 * time.Second
)

type hostedCallAudioMode string

const (
	callAudioModeLocalUser  hostedCallAudioMode = "local_user"
	callAudioModeRemoteCore hostedCallAudioMode = "remote_core"
)

var (
	errHostedAudioEndpointRequired = errors.New("remote_core hosted call requires a headless telephony.AudioEndpoint (WASAPI fallback forbidden)")
	errHostedAudioFormatInvalid    = errors.New("hosted voice audio endpoint must use canonical 8 kHz mono S16LE 20ms PCM (320 bytes)")
	errPCMPipeClosed               = errors.New("hosted binary PCM pipe closed")
	errPCMPipeAuthFailed           = errors.New("hosted binary PCM pipe handshake authentication failed")
	errPCMPipeFrameInvalid         = errors.New("hosted binary PCM pipe frame invalid")
)

// shouldSendCarrierHangupOnDesktopClose prevents an unconfirmed or losing
// incoming call claimant from posting /vowifi/calls/end (or cellular hangup)
// with a shared CallID and disconnecting another winner's live call.
func shouldSendCarrierHangupOnDesktopClose(direction, phase string, admissionOK bool) bool {
	dir := strings.ToLower(strings.TrimSpace(direction))
	ph := strings.ToLower(strings.TrimSpace(phase))
	if dir == "in" && !admissionOK {
		return false
	}
	if dir == "out" && ph == "preparing" && !admissionOK {
		return false
	}
	return true
}

// helperSMSOutcomeInput mirrors the raw helper send_sms reply fields without
// requiring Windows build tags so malformed-JSON fail-closed logic is tested
// directly under -race on all platforms.
type helperSMSOutcomeInput struct {
	MessageID          string `json:"message_id"`
	PartsSubmitted     int    `json:"parts_submitted"`
	PartsTotal         int    `json:"parts_total"`
	State              string `json:"state"`
	DeliveryState      string `json:"delivery_state,omitempty"`
	PartialFailure     bool   `json:"partial_failure,omitempty"`
	PossiblyDispatched bool   `json:"possibly_dispatched,omitempty"`
}

// evaluatePostDispatchHelperSMSOutcome classifies a post-dispatch helper
// send_sms response fail-closed: any JSON unmarshal error, partial submission,
// carrier response loss, or RPC interruption stays dispatched_uncertain
// (delivery_unknown / PossiblyDispatched=true), NEVER proven "failed".
func evaluatePostDispatchHelperSMSOutcome(
	rawResult []byte,
	rpcOK bool,
	rpcErrorText string,
	rpcErr error,
	opID string,
	msgID string,
) (msgState, intentState, errDetail string, outcome telephony.SMSResult, unmarshalErr error) {
	var parsed helperSMSOutcomeInput
	if len(rawResult) > 0 {
		unmarshalErr = json.Unmarshal(rawResult, &parsed)
	}
	msgState = "submitted"
	intentState = "submitted"
	errDetail = ""
	if unmarshalErr != nil {
		parsed.PossiblyDispatched = true
		parsed.DeliveryState = telephony.SMSDeliveryUnknown
		msgState = "uncertain"
		intentState = "dispatched_uncertain"
		errDetail = fmt.Sprintf("短信发送返回解析失败（状态不确定，请勿盲目重发）：%v", unmarshalErr)
	} else if rpcErr != nil || !rpcOK {
		if parsed.PartialFailure || parsed.PartsSubmitted > 0 {
			msgState = "uncertain"
			intentState = "dispatched_uncertain"
			errDetail = fmt.Sprintf("分片部分提交 (%d/%d)，请勿盲目重发：%s", parsed.PartsSubmitted, parsed.PartsTotal, firstNonEmptyHosted(rpcErrorText, "send_failed"))
		} else if parsed.PossiblyDispatched {
			msgState = "uncertain"
			intentState = "dispatched_uncertain"
			errDetail = fmt.Sprintf("运营商响应在发出短信后丢失（状态不确定，请勿盲目重发）：%s", firstNonEmptyHosted(rpcErrorText, "carrier_response_lost"))
		} else if rpcErr != nil {
			msgState = "uncertain"
			intentState = "dispatched_uncertain"
			errDetail = fmt.Sprintf("短信发送 RPC 中断（状态不确定，请勿盲目重发）：%v", rpcErr)
		} else {
			msgState = "failed"
			intentState = "failed"
			errDetail = firstNonEmptyHosted(rpcErrorText, "sms_send_failed")
		}
	}

	partsTotal := parsed.PartsTotal
	partsSubmitted := parsed.PartsSubmitted
	deliveryState := strings.TrimSpace(parsed.DeliveryState)
	if rpcErr == nil && rpcOK && unmarshalErr == nil {
		if partsTotal == 0 {
			partsTotal = 1
		}
		if partsSubmitted == 0 {
			partsSubmitted = partsTotal
		}
		if deliveryState == "" {
			deliveryState = telephony.SMSDeliverySubmitted
		}
	} else if deliveryState == "" {
		if msgState == "uncertain" {
			deliveryState = telephony.SMSDeliveryUnknown
		} else {
			deliveryState = telephony.SMSDeliveryFailed
		}
	}

	outcome = telephony.SMSResult{
		OperationID:        telephony.OperationID(firstNonEmptyHosted(opID, msgID)),
		MessageID:          telephony.MessageID(firstNonEmptyHosted(parsed.MessageID, msgID)),
		PartsSubmitted:     partsSubmitted,
		PartsTotal:         partsTotal,
		PartialFailure:     parsed.PartialFailure,
		PossiblyDispatched: parsed.PossiblyDispatched || msgState == "uncertain",
		DeliveryState:      deliveryState,
		Reason:             errDetail,
	}
	if unmarshalErr != nil {
		outcome.ErrorCode = "malformed_sms_outcome"
	} else if rpcErr != nil {
		outcome.ErrorCode = "sms_send_uncertain"
	} else if !rpcOK {
		outcome.ErrorCode = sanitizeHostedErrCode(rpcErrorText, "sms_send_failed")
	}
	return msgState, intentState, errDetail, outcome, unmarshalErr
}

// --- Bounded 5-Frame (100ms) Drop-Oldest Epoch-Fenced PCM Queue ---

type boundedPCMQueue struct {
	mu      sync.Mutex
	cap     int
	epoch   uint64
	frames  [][]byte
	closed  bool
	dropped atomic.Uint64
	stale   atomic.Uint64
	notify  chan struct{}
	done    chan struct{}
}

func newBoundedPCMQueue(capacity int, initialEpoch uint64) *boundedPCMQueue {
	if capacity <= 0 {
		capacity = hostedPCMQueueFrames
	}
	return &boundedPCMQueue{
		cap:    capacity,
		epoch:  initialEpoch,
		frames: make([][]byte, 0, capacity),
		notify: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
}

// Enqueue validates exact 320B 8 kHz PCM length and call epoch, then enqueues
// strictly non-blockingly. If full, it drops the oldest frame to cap latency
// at ~100ms (5 * 20ms) and NEVER blocks the caller (e.g. helperProcess.readLoop).
func (q *boundedPCMQueue) Enqueue(epoch uint64, pcm []byte) (accepted bool, droppedOldest bool) {
	if q == nil || len(pcm) != telephony.FrameBytes8kHz {
		return false, false
	}
	cp := make([]byte, telephony.FrameBytes8kHz)
	copy(cp, pcm)

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false, false
	}
	if q.epoch != 0 && epoch != q.epoch {
		q.mu.Unlock()
		q.stale.Add(1)
		return false, false
	}
	if len(q.frames) >= q.cap {
		// Drop oldest frame(s) so queue length stays <= cap.
		dropN := len(q.frames) - q.cap + 1
		q.frames = append(q.frames[:0], q.frames[dropN:]...)
		q.dropped.Add(uint64(dropN))
		droppedOldest = true
	}
	q.frames = append(q.frames, cp)
	q.mu.Unlock()

	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true, droppedOldest
}

// Dequeue blocks until a frame is available, ctx expires, or the queue closes.
func (q *boundedPCMQueue) Dequeue(ctx context.Context) ([]byte, uint64, error) {
	for {
		q.mu.Lock()
		if len(q.frames) > 0 {
			frame := q.frames[0]
			q.frames = q.frames[1:]
			ep := q.epoch
			q.mu.Unlock()
			return frame, ep, nil
		}
		if q.closed {
			q.mu.Unlock()
			return nil, 0, errPCMPipeClosed
		}
		doneCh := q.done
		q.mu.Unlock()

		select {
		case <-q.notify:
		case <-doneCh:
			return nil, 0, errPCMPipeClosed
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
}

// ResetEpoch flushes all buffered frames and advances the epoch fence so zero
// stale frames from a prior call or canary phase can leak across helper reuse.
func (q *boundedPCMQueue) ResetEpoch(newEpoch uint64) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.frames = q.frames[:0]
	if newEpoch > 0 {
		q.epoch = newEpoch
	}
	q.mu.Unlock()
}

func (q *boundedPCMQueue) Epoch() uint64 {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.epoch
}

func (q *boundedPCMQueue) DroppedCount() uint64 {
	if q == nil {
		return 0
	}
	return q.dropped.Load()
}

func (q *boundedPCMQueue) StaleRejectedCount() uint64 {
	if q == nil {
		return 0
	}
	return q.stale.Load()
}

func (q *boundedPCMQueue) Close() {
	if q == nil {
		return
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	q.frames = nil
	close(q.done)
	q.mu.Unlock()
}

// --- Headless Audio Pump (Zero WASAPI, Strict 8kHz/320B, Epoch-Fenced) ---

// headlessAudioPump binds a headless telephony.AudioEndpoint to a carrier
// VoWiFi helper leg without ever touching WASAPI/malgo. Downlink frames from
// helperProcess.readLoop are pushed non-blockingly into a 5-frame drop-oldest
// queue; uplink frames are pumped from endpoint.ReadUplinkFrame into sendPCM.
type headlessAudioPump struct {
	endpoint   telephony.AudioEndpoint
	downlink   *boundedPCMQueue
	sendUplink func(frame []byte) error
	onTx       func()
	onRx       func()

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newHeadlessAudioPump(
	parentCtx context.Context,
	endpoint telephony.AudioEndpoint,
	callEpoch uint64,
	sendUplink func(frame []byte) error,
	onTx func(),
	onRx func(),
) (*headlessAudioPump, error) {
	if endpoint == nil {
		return nil, errHostedAudioEndpointRequired
	}
	if endpoint.Format() != telephony.PCM8kMono20ms() {
		return nil, fmt.Errorf("%w: got %+v", errHostedAudioFormatInvalid, endpoint.Format())
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	p := &headlessAudioPump{
		endpoint:   endpoint,
		downlink:   newBoundedPCMQueue(hostedPCMQueueFrames, callEpoch),
		sendUplink: sendUplink,
		onTx:       onTx,
		onRx:       onRx,
		ctx:        ctx,
		cancel:     cancel,
	}
	p.wg.Add(2)
	go p.runDownlinkLoop()
	go p.runUplinkLoop()
	return p, nil
}

// DeliverDownlink is strictly non-blocking so helperProcess.readLoop never
// stalls on downstream PCM congestion.
func (p *headlessAudioPump) DeliverDownlink(epoch uint64, pcm []byte) bool {
	if p == nil {
		return false
	}
	accepted, _ := p.downlink.Enqueue(epoch, pcm)
	return accepted
}

func (p *headlessAudioPump) ResetEpoch(newEpoch uint64) {
	if p == nil {
		return
	}
	p.downlink.ResetEpoch(newEpoch)
}

func (p *headlessAudioPump) Epoch() uint64 {
	if p == nil {
		return 0
	}
	return p.downlink.Epoch()
}

func (p *headlessAudioPump) DroppedDownlink() uint64 {
	if p == nil {
		return 0
	}
	return p.downlink.DroppedCount()
}

func (p *headlessAudioPump) StaleDownlink() uint64 {
	if p == nil {
		return 0
	}
	return p.downlink.StaleRejectedCount()
}

func (p *headlessAudioPump) runDownlinkLoop() {
	defer p.wg.Done()
	for {
		frame, _, err := p.downlink.Dequeue(p.ctx)
		if err != nil {
			return
		}
		if p.onRx != nil {
			p.onRx()
		}
		if writeErr := p.endpoint.WriteDownlinkFrame(frame); writeErr != nil {
			p.cancel()
			return
		}
	}
}

func (p *headlessAudioPump) runUplinkLoop() {
	defer p.wg.Done()
	for {
		frame, err := p.endpoint.ReadUplinkFrame(p.ctx)
		if err != nil {
			p.cancel()
			return
		}
		if len(frame) != telephony.FrameBytes8kHz {
			continue
		}
		if p.sendUplink != nil {
			if err := p.sendUplink(frame); err == nil && p.onTx != nil {
				p.onTx()
			}
		}
	}
}

func (p *headlessAudioPump) Close() error {
	if p == nil {
		return nil
	}
	var closeErr error
	p.closeOnce.Do(func() {
		p.cancel()
		p.downlink.Close()
		closeErr = p.endpoint.Close()
		p.wg.Wait()
	})
	return closeErr
}

// --- Dedicated Per-Call Binary PCM Named-Pipe Relay Protocol ---

func generatePCMPipeSecret() ([]byte, string, error) {
	raw := make([]byte, pcmPipeSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	return raw, hex.EncodeToString(raw), nil
}

func writeBinaryPipeFrame(conn net.Conn, frameType byte, payload []byte) error {
	if len(payload) > pcmPipeMaxPayloadBytes {
		return errPCMPipeFrameInvalid
	}
	var hdr [5]byte
	hdr[0] = frameType
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	_ = conn.SetWriteDeadline(time.Now().Add(pcmPipeWriteFrameTimeout))
	if _, err := conn.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func readBinaryPipeFrame(conn net.Conn) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > pcmPipeMaxPayloadBytes {
		return 0, nil, errPCMPipeFrameInvalid
	}
	var payload []byte
	if length > 0 {
		payload = make([]byte, length)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return 0, nil, err
		}
	}
	return hdr[0], payload, nil
}

// hostedPCMPipeServer owns the Session-0 side of one per-call binary PCM pipe.
// It never exposes Agent Bearer tokens or X-MDD-Media-Token across the pipe;
// it only authenticates the per-call 32-byte pipeSecret, executes isolated
// pre-admission canary probes, flushes queues on epoch transition, and bridges
// exact 320-byte 8 kHz mono S16LE PCM frames.
type hostedPCMPipeServer struct {
	secret []byte
	epoch  atomic.Uint64

	conn       net.Conn
	writeMu    sync.Mutex
	uplink     *boundedPCMQueue // Session-0 -> interactive (caller voice -> carrier)
	downlink   *boundedPCMQueue // interactive -> Session-0 (carrier voice -> caller)
	canaryCh   chan []byte
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	closeOnce  sync.Once
	closedFlag atomic.Bool
}

// acceptHostedPCMPipeServer accepts ONE interactive connection on listener,
// closes listener immediately (single-use per-call pipe), verifies the 32-byte
// per-call handshake secret, replies pcmPipeFrameReady, and starts duplex pumps.
func acceptHostedPCMPipeServer(ctx context.Context, listener net.Listener, expectedSecret []byte, initialEpoch uint64) (*hostedPCMPipeServer, error) {
	if listener == nil {
		return nil, errors.New("pcm pipe listener is nil")
	}
	if len(expectedSecret) != pcmPipeSecretBytes {
		return nil, errPCMPipeAuthFailed
	}
	if initialEpoch == 0 {
		initialEpoch = 1
	}

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	acceptCh := make(chan acceptResult, 1)
	go func() {
		c, err := listener.Accept()
		acceptCh <- acceptResult{conn: c, err: err}
	}()

	var conn net.Conn
	select {
	case res := <-acceptCh:
		_ = listener.Close()
		if res.err != nil {
			return nil, res.err
		}
		conn = res.conn
	case <-ctx.Done():
		_ = listener.Close()
		return nil, ctx.Err()
	}

	_ = conn.SetReadDeadline(time.Now().Add(pcmPipeHandshakeTimeout))
	fType, payload, err := readBinaryPipeFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if fType != pcmPipeFrameHello || len(payload) != pcmPipeSecretBytes+8 {
		_ = conn.Close()
		return nil, errPCMPipeAuthFailed
	}
	if subtle.ConstantTimeCompare(payload[:pcmPipeSecretBytes], expectedSecret) != 1 {
		_ = conn.Close()
		return nil, errPCMPipeAuthFailed
	}
	if err := writeBinaryPipeFrame(conn, pcmPipeFrameReady, payload[pcmPipeSecretBytes:]); err != nil {
		_ = conn.Close()
		return nil, err
	}

	pCtx, cancel := context.WithCancel(context.Background())
	srv := &hostedPCMPipeServer{
		secret:   append([]byte(nil), expectedSecret...),
		conn:     conn,
		uplink:   newBoundedPCMQueue(hostedPCMQueueFrames, initialEpoch),
		downlink: newBoundedPCMQueue(hostedPCMQueueFrames, initialEpoch),
		canaryCh: make(chan []byte, 4),
		ctx:      pCtx,
		cancel:   cancel,
	}
	srv.epoch.Store(initialEpoch)
	srv.wg.Add(2)
	go srv.readLoop()
	go srv.writeLoop()
	return srv, nil
}

func (s *hostedPCMPipeServer) readLoop() {
	defer s.wg.Done()
	defer s.closeInternal()
	for {
		fType, payload, err := readBinaryPipeFrame(s.conn)
		if err != nil {
			return
		}
		switch fType {
		case pcmPipeFramePCM:
			if len(payload) == telephony.FrameBytes8kHz {
				s.downlink.Enqueue(s.epoch.Load(), payload)
			}
		case pcmPipeFrameCanary:
			cp := append([]byte(nil), payload...)
			select {
			case s.canaryCh <- cp:
			default:
			}
		case pcmPipeFrameClose:
			return
		}
	}
}

func (s *hostedPCMPipeServer) writeLoop() {
	defer s.wg.Done()
	defer s.closeInternal()
	for {
		frame, _, err := s.uplink.Dequeue(s.ctx)
		if err != nil {
			return
		}
		s.writeMu.Lock()
		wErr := writeBinaryPipeFrame(s.conn, pcmPipeFramePCM, frame)
		s.writeMu.Unlock()
		if wErr != nil {
			return
		}
	}
}

// RunCanary sends a pre-admission challenge across the per-call binary pipe and
// verifies an exact byte-for-byte echo from the interactive headless endpoint
// (proving pipe & endpoint liveness isolated from carrier and physical audio).
func (s *hostedPCMPipeServer) RunCanary(ctx context.Context, challenge []byte) error {
	if s == nil || s.closedFlag.Load() {
		return errPCMPipeClosed
	}
	if len(challenge) == 0 || len(challenge) > 256 {
		return errPCMPipeFrameInvalid
	}
	// Drain any stale canary echoes before issuing fresh probe.
	for {
		select {
		case <-s.canaryCh:
		default:
			goto drained
		}
	}
drained:
	s.writeMu.Lock()
	err := writeBinaryPipeFrame(s.conn, pcmPipeFrameCanary, challenge)
	s.writeMu.Unlock()
	if err != nil {
		return err
	}
	select {
	case echoed := <-s.canaryCh:
		if subtle.ConstantTimeCompare(echoed, challenge) != 1 {
			return errors.New("hosted pcm pipe canary challenge mismatch")
		}
		return nil
	case <-s.ctx.Done():
		return errPCMPipeClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SendFlush performs a bilateral queue flush and advances the call epoch fence
// before transitioning from pre-admission canary to live carrier PCM.
func (s *hostedPCMPipeServer) SendFlush(newEpoch uint64) error {
	if s == nil || s.closedFlag.Load() {
		return errPCMPipeClosed
	}
	if newEpoch == 0 {
		newEpoch = s.epoch.Add(1)
	} else {
		s.epoch.Store(newEpoch)
	}
	s.uplink.ResetEpoch(newEpoch)
	s.downlink.ResetEpoch(newEpoch)
	var payload [8]byte
	binary.BigEndian.PutUint64(payload[:], newEpoch)
	s.writeMu.Lock()
	err := writeBinaryPipeFrame(s.conn, pcmPipeFrameFlush, payload[:])
	s.writeMu.Unlock()
	return err
}

// WriteUplinkFrame enqueues one 320-byte caller PCM frame non-blockingly
// (drop-oldest 5-frame cap) for transmission to the interactive host.
func (s *hostedPCMPipeServer) WriteUplinkFrame(pcm []byte) error {
	if s == nil || s.closedFlag.Load() {
		return errPCMPipeClosed
	}
	if len(pcm) != telephony.FrameBytes8kHz {
		return telephony.ErrInvalidPCMFrame
	}
	if ok, _ := s.uplink.Enqueue(s.epoch.Load(), pcm); !ok {
		return errPCMPipeClosed
	}
	return nil
}

// ReadDownlinkFrame reads one 320-byte carrier PCM frame from the interactive host.
func (s *hostedPCMPipeServer) ReadDownlinkFrame(ctx context.Context) ([]byte, error) {
	if s == nil {
		return nil, errPCMPipeClosed
	}
	frame, _, err := s.downlink.Dequeue(ctx)
	return frame, err
}

// Done returns a channel closed when the pipe server shuts down.
func (s *hostedPCMPipeServer) Done() <-chan struct{} {
	if s == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.ctx.Done()
}

func (s *hostedPCMPipeServer) closeInternal() {
	s.closedFlag.Store(true)
	s.cancel()
	s.uplink.Close()
	s.downlink.Close()
	_ = s.conn.Close()
}

func (s *hostedPCMPipeServer) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.writeMu.Lock()
		_ = writeBinaryPipeFrame(s.conn, pcmPipeFrameClose, nil)
		s.writeMu.Unlock()
		s.closeInternal()
		s.wg.Wait()
	})
	return nil
}

// --- Interactive MDD Agent.exe Headless Binary PCM Pipe Endpoint ---

// hostedPCMPipeEndpoint implements telephony.AudioEndpoint on the interactive
// side of a per-call binary PCM pipe. It opens ZERO WASAPI devices, echoes
// pre-admission canary probes cleanly isolated from the carrier helper, and
// uses bounded 5-frame drop-oldest queues for both uplink and downlink PCM.
type hostedPCMPipeEndpoint struct {
	conn          net.Conn
	writeMu       sync.Mutex
	epoch         atomic.Uint64
	canaryEcho    atomic.Bool
	uplink        *boundedPCMQueue // frames arriving from Session-0 -> helper uplink
	downlink      *boundedPCMQueue // frames written by helper downlink -> Session-0
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	closeOnce     sync.Once
	closedFlag    atomic.Bool
	onFlush       func(newEpoch uint64)
	callbackMu    sync.RWMutex
	onLiveUplink  func()
}

func connectHostedPCMPipeEndpoint(
	ctx context.Context,
	dialFn func(context.Context) (net.Conn, error),
	pipeSecret []byte,
	initialEpoch uint64,
	onFlush func(newEpoch uint64),
) (*hostedPCMPipeEndpoint, error) {
	if dialFn == nil {
		return nil, errors.New("pcm pipe dial function is nil")
	}
	if len(pipeSecret) != pcmPipeSecretBytes {
		return nil, errPCMPipeAuthFailed
	}
	if initialEpoch == 0 {
		initialEpoch = 1
	}
	conn, err := dialFn(ctx)
	if err != nil {
		return nil, err
	}
	var hello [pcmPipeSecretBytes + 8]byte
	copy(hello[:pcmPipeSecretBytes], pipeSecret)
	binary.BigEndian.PutUint64(hello[pcmPipeSecretBytes:], initialEpoch)
	if err := writeBinaryPipeFrame(conn, pcmPipeFrameHello, hello[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(pcmPipeHandshakeTimeout))
	fType, _, err := readBinaryPipeFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if fType != pcmPipeFrameReady {
		_ = conn.Close()
		return nil, errPCMPipeAuthFailed
	}

	pCtx, cancel := context.WithCancel(context.Background())
	ep := &hostedPCMPipeEndpoint{
		conn:     conn,
		uplink:   newBoundedPCMQueue(hostedPCMQueueFrames, initialEpoch),
		downlink: newBoundedPCMQueue(hostedPCMQueueFrames, initialEpoch),
		ctx:      pCtx,
		cancel:   cancel,
		onFlush:  onFlush,
	}
	ep.epoch.Store(initialEpoch)
	ep.wg.Add(2)
	go ep.readLoop()
	go ep.writeLoop()
	return ep, nil
}

func (e *hostedPCMPipeEndpoint) Format() telephony.AudioFormat {
	return telephony.PCM8kMono20ms()
}

func (e *hostedPCMPipeEndpoint) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	if e == nil {
		return nil, errPCMPipeClosed
	}
	frame, _, err := e.uplink.Dequeue(ctx)
	return frame, err
}

func (e *hostedPCMPipeEndpoint) WriteDownlinkFrame(pcm []byte) error {
	if e == nil || e.closedFlag.Load() {
		return errPCMPipeClosed
	}
	if len(pcm) != telephony.FrameBytes8kHz {
		return telephony.ErrInvalidPCMFrame
	}
	if ok, _ := e.downlink.Enqueue(e.epoch.Load(), pcm); !ok {
		return errPCMPipeClosed
	}
	return nil
}

// SetCanaryEcho toggles isolated pre-admission PCM canary echo mode. While
// enabled, exact 320B PCM frames arriving from Session-0 are echoed straight
// back across the binary pipe without entering the carrier uplink queue or
// triggering live peer-media liveness callbacks.
func (e *hostedPCMPipeEndpoint) SetCanaryEcho(enabled bool) {
	if e == nil {
		return
	}
	e.canaryEcho.Store(enabled)
}

// EndCanaryAndFlush atomically exits pre-admission canary mode and flushes
// both uplink and downlink queues at nextEpoch so zero canary frames can leak
// into live carrier voice audio.
func (e *hostedPCMPipeEndpoint) EndCanaryAndFlush(nextEpoch uint64) uint64 {
	if e == nil {
		return nextEpoch
	}
	e.canaryEcho.Store(false)
	if nextEpoch == 0 {
		nextEpoch = e.epoch.Add(1)
	} else {
		e.epoch.Store(nextEpoch)
	}
	e.uplink.ResetEpoch(nextEpoch)
	e.downlink.ResetEpoch(nextEpoch)
	return nextEpoch
}

// SetOnLiveUplink registers a non-blocking callback invoked ONLY when a live
// (non-canary) 320B uplink PCM frame arrives from the remote caller.
func (e *hostedPCMPipeEndpoint) SetOnLiveUplink(fn func()) {
	if e == nil {
		return
	}
	e.callbackMu.Lock()
	e.onLiveUplink = fn
	e.callbackMu.Unlock()
}

// Done returns a channel closed when the pipe endpoint shuts down.
func (e *hostedPCMPipeEndpoint) Done() <-chan struct{} {
	if e == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return e.ctx.Done()
}

func (e *hostedPCMPipeEndpoint) readLoop() {
	defer e.wg.Done()
	defer e.closeInternal()
	for {
		fType, payload, err := readBinaryPipeFrame(e.conn)
		if err != nil {
			return
		}
		switch fType {
		case pcmPipeFramePCM:
			if len(payload) == telephony.FrameBytes8kHz {
				if e.canaryEcho.Load() {
					// Pre-admission browser -> Core -> Session-0 -> interactive
					// headless endpoint -> Session-0 -> Core -> browser canary
					// echo: completely isolated from carrier helper and WASAPI.
					e.downlink.Enqueue(e.epoch.Load(), payload)
					continue
				}
				e.uplink.Enqueue(e.epoch.Load(), payload)
				e.callbackMu.RLock()
				cb := e.onLiveUplink
				e.callbackMu.RUnlock()
				if cb != nil {
					cb()
				}
			}
		case pcmPipeFrameCanary:
			// Pre-admission end-to-end canary echo handled purely inside the
			// headless pipe endpoint — completely isolated from carrier helper
			// and host physical audio.
			e.writeMu.Lock()
			wErr := writeBinaryPipeFrame(e.conn, pcmPipeFrameCanary, payload)
			e.writeMu.Unlock()
			if wErr != nil {
				return
			}
		case pcmPipeFrameFlush:
			e.canaryEcho.Store(false)
			var nextEpoch uint64
			if len(payload) == 8 {
				nextEpoch = binary.BigEndian.Uint64(payload)
			}
			if nextEpoch == 0 {
				nextEpoch = e.epoch.Add(1)
			} else {
				e.epoch.Store(nextEpoch)
			}
			e.uplink.ResetEpoch(nextEpoch)
			e.downlink.ResetEpoch(nextEpoch)
			if e.onFlush != nil {
				e.onFlush(nextEpoch)
			}
		case pcmPipeFrameClose:
			return
		}
	}
}

func (e *hostedPCMPipeEndpoint) writeLoop() {
	defer e.wg.Done()
	defer e.closeInternal()
	for {
		frame, _, err := e.downlink.Dequeue(e.ctx)
		if err != nil {
			return
		}
		e.writeMu.Lock()
		wErr := writeBinaryPipeFrame(e.conn, pcmPipeFramePCM, frame)
		e.writeMu.Unlock()
		if wErr != nil {
			return
		}
	}
}

func (e *hostedPCMPipeEndpoint) closeInternal() {
	e.closedFlag.Store(true)
	e.cancel()
	e.uplink.Close()
	e.downlink.Close()
	_ = e.conn.Close()
}

func (e *hostedPCMPipeEndpoint) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.writeMu.Lock()
		_ = writeBinaryPipeFrame(e.conn, pcmPipeFrameClose, nil)
		e.writeMu.Unlock()
		e.closeInternal()
		e.wg.Wait()
	})
	return nil
}
