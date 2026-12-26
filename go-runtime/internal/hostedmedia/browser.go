package hostedmedia

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

// downlinkQueue is a bounded drop-oldest FIFO of 320-byte PCM frames
// (~5 frames / 100 ms default) sitting between agentmedia.Peer and the browser
// WebSocket so a slow or stalled browser drain can never stall Agent PCM reads
// or control teardown.
type downlinkQueue struct {
	mu        sync.Mutex
	maxFrames int
	frames    [][]byte
	notify    chan struct{}
	closed    bool
	dropped   uint64
}

func newDownlinkQueue(maxFrames int) *downlinkQueue {
	if maxFrames < 1 {
		maxFrames = DefaultDownlinkQueueDepth
	}
	return &downlinkQueue{
		maxFrames: maxFrames,
		frames:    make([][]byte, 0, maxFrames),
		notify:    make(chan struct{}, 1),
	}
}

// Enqueue appends a frame, dropping the oldest frame if the queue is full.
func (q *downlinkQueue) Enqueue(frame []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	copied := append([]byte(nil), frame...)
	if len(q.frames) >= q.maxFrames {
		// Drop oldest frame to keep voice latency bounded (~100 ms).
		copy(q.frames, q.frames[1:])
		q.frames[len(q.frames)-1] = copied
		q.dropped++
	} else {
		q.frames = append(q.frames, copied)
	}
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

// Dequeue waits for the next queued frame, context cancellation, or queue close.
func (q *downlinkQueue) Dequeue(ctx context.Context) ([]byte, error) {
	for {
		q.mu.Lock()
		if len(q.frames) > 0 {
			frame := q.frames[0]
			q.frames[0] = nil
			q.frames = q.frames[1:]
			q.mu.Unlock()
			return frame, nil
		}
		if q.closed {
			q.mu.Unlock()
			return nil, io.EOF
		}
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-q.notify:
		}
	}
}

// Flush drops all currently buffered frames without closing the queue. Used
// between pre-admission canary completion and live carrier PCM admission so
// zero canary frames can leak into the live call.
func (q *downlinkQueue) Flush() {
	q.mu.Lock()
	for i := range q.frames {
		q.frames[i] = nil
	}
	q.frames = q.frames[:0]
	q.mu.Unlock()
}

// Close closes the queue and wakes any blocked Dequeue caller.
func (q *downlinkQueue) Close() {
	q.mu.Lock()
	q.closed = true
	for i := range q.frames {
		q.frames[i] = nil
	}
	q.frames = nil
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// Dropped returns the cumulative count of drop-oldest overflow frames.
func (q *downlinkQueue) Dropped() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

type browserConnection struct {
	socket          *websocket.Conn
	writes          sync.Mutex
	mu              sync.Mutex
	ready           bool
	ownerLeaseID    string
	mediaSessionID  string
	mediaEpoch      uint64
	connectionEpoch uint64
	cancel          context.CancelFunc
}

type browserHello struct {
	Type            string `json:"type"`
	Version         int    `json:"version"`
	SessionID       string `json:"session_id"`
	Ticket          string `json:"ticket,omitempty"`
	ResumeTicket    string `json:"resume_ticket,omitempty"`
	ConnectionEpoch uint64 `json:"connection_epoch,omitempty"`
}

type browserEvidence struct {
	Type      string `json:"type"`
	Version   int    `json:"version"`
	Challenge string `json:"challenge"`
	Capture   uint64 `json:"capture_callbacks"`
	Playback  uint64 `json:"playback_callbacks"`
	Played    uint64 `json:"played_frames"`
}

// ServeHTTP handles GET /api/hosted-browser-media/{sessionID}/ws.
func (service *Service) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(request.URL.Path, "/api/hosted-browser-media/") {
		service.serveBrowser(response, request)
		return
	}
	http.NotFound(response, request)
}

func (service *Service) serveBrowser(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet || request.URL.RawQuery != "" || !httpx.SameOrigin(request) {
		http.Error(response, "same_origin_required", http.StatusForbidden)
		return
	}
	principal, err := service.config.Auth.VerifyBrowserSession(request.Context(), request)
	if err != nil || strings.TrimSpace(principal) == "" {
		http.Error(response, "login_required", http.StatusUnauthorized)
		return
	}
	mediaSessionID := strings.TrimSpace(request.PathValue("sessionID"))
	if mediaSessionID == "" {
		trimmed := strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/api/hosted-browser-media/"), "/ws")
		mediaSessionID = strings.Trim(trimmed, "/")
	}
	current := service.lookupByMediaSession(mediaSessionID)
	if current == nil || current.principal != strings.TrimSpace(principal) {
		http.Error(response, "hosted_media_not_found", http.StatusNotFound)
		return
	}
	current.mu.Lock()
	expired := current.phase == "expired" || current.phase == "ended" || current.phase == "failed" || current.terminal
	current.mu.Unlock()
	if expired {
		http.Error(response, "hosted_media_expired", http.StatusGone)
		return
	}
	socket, err := websocket.Accept(response, request, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	socket.SetReadLimit(browserMessageLimit)
	defer socket.CloseNow()

	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()

	helloCtx, cancelHello := context.WithTimeout(ctx, 10*time.Second)
	messageType, payload, err := socket.Read(helloCtx)
	cancelHello()
	if err != nil || messageType != websocket.MessageText {
		_ = socket.Close(websocket.StatusPolicyViolation, "browser media hello required")
		return
	}
	var hello browserHello
	if decodeStrict(payload, &hello) != nil || hello.Version != 1 || hello.SessionID != current.mediaSessionID {
		_ = socket.Close(websocket.StatusPolicyViolation, "invalid browser media hello")
		return
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	connection := &browserConnection{
		socket:         socket,
		ownerLeaseID:   current.ownerLeaseID,
		mediaSessionID: current.mediaSessionID,
		cancel:         cancelConn,
	}
	claimed, err := service.claimBrowser(current, connection, hello)
	if err != nil {
		_ = socket.Close(websocket.StatusPolicyViolation, "browser media session conflict")
		return
	}
	defer service.releaseBrowser(current, connection)

	if old := claimed.old; old != nil {
		if old.cancel != nil {
			old.cancel()
		}
		old.close(websocket.StatusGoingAway, "hosted media resumed elsewhere")
	}
	// Drain stale Agent frames before attaching/resuming so browser never hears
	// stale audio from before attachment.
	if current.peer != nil {
		current.peer.Drain()
	}
	current.downlink.Flush()

	messageName := "browser.media.claimed"
	if claimed.resumed {
		messageName = "browser.media.resumed"
	}
	if err := connection.writeJSON(ctx, map[string]any{
		"type":             messageName,
		"version":          1,
		"challenge":        claimed.challenge,
		"canary_challenge": current.canaryChallenge,
		"resume_ticket":    claimed.resumeTicket,
		"connection_epoch": claimed.connectionEpoch,
		"media_epoch":      claimed.mediaEpoch,
		"owner_lease_id":   current.ownerLeaseID,
	}); err != nil {
		return
	}
	if err := connection.writeJSON(ctx, map[string]any{
		"type":    "browser.media.started",
		"version": 1,
		"purpose": claimed.purpose,
	}); err != nil {
		return
	}

	// Run all three epoch-fenced media pumps; the FIRST failure cancels connCtx
	// immediately so both uplink (readBrowser) and downlink pumps shut down together.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer cancelConn()
		_ = service.pumpAgentToQueue(connCtx, current, connection)
	}()
	go func() {
		defer wg.Done()
		defer cancelConn()
		_ = service.pumpQueueToBrowser(connCtx, current, connection)
	}()
	go func() {
		defer wg.Done()
		defer cancelConn()
		_ = service.readBrowser(connCtx, current, connection)
	}()

	<-connCtx.Done()
	cancelConn()
	_ = socket.Close(websocket.StatusGoingAway, "hosted media pump stopped")
	wg.Wait()
}

type browserClaim struct {
	old             *browserConnection
	resumed         bool
	challenge       string
	resumeTicket    string
	connectionEpoch uint64
	mediaEpoch      uint64
	purpose         string
}

func (service *Service) claimBrowser(current *session, connection *browserConnection, hello browserHello) (browserClaim, error) {
	challenge, err := randomSecretID()
	if err != nil {
		return browserClaim{}, err
	}
	resumeTicket, err := randomSecretID()
	if err != nil {
		return browserClaim{}, err
	}
	now := service.nowUTC()
	current.mu.Lock()
	defer current.mu.Unlock()
	if current.terminal || current.phase == "expired" || current.phase == "ended" || current.phase == "failed" {
		return browserClaim{}, errors.New("hosted media session is no longer open")
	}
	resumed := hello.Type == "browser.media.resume"
	if !resumed {
		// Private per-claimant 32-byte random initial ticket (NEVER incoming_event_id or call_id).
		if hello.Type != "browser.media.hello" || current.connectionEpoch != 0 || !httpx.SecureEqual(hello.Ticket, current.initialTicket) {
			return browserClaim{}, errors.New("invalid initial hosted media ticket")
		}
	} else if !httpx.SecureEqual(hello.ResumeTicket, current.resumeTicket) || hello.ConnectionEpoch != current.connectionEpoch {
		return browserClaim{}, errors.New("invalid hosted media resume ticket or epoch")
	}

	old := current.connection
	current.connectionEpoch++
	connection.connectionEpoch = current.connectionEpoch
	connection.mediaEpoch = current.mediaEpoch
	current.connection = connection
	current.challenge = challenge
	current.resumeTicket = resumeTicket
	if current.browserAttachedAt.IsZero() {
		current.browserAttachedAt = now
	}
	// Reset evidence counters per fresh challenge so resumed connections cannot
	// inherit stale pre-reconnect counts.
	current.capture = 0
	current.playback = 0
	current.played = 0

	purpose := "canary"
	if current.phase == "active" || current.phase == "starting" || current.phase == "uncertain" || current.phase == "ending" {
		purpose = "call"
	}
	return browserClaim{
		old:             old,
		resumed:         resumed,
		challenge:       challenge,
		resumeTicket:    resumeTicket,
		connectionEpoch: current.connectionEpoch,
		mediaEpoch:      current.mediaEpoch,
		purpose:         purpose,
	}, nil
}

func (service *Service) releaseBrowser(current *session, connection *browserConnection) {
	current.mu.Lock()
	if current.connection == connection {
		current.connection = nil
	}
	current.mu.Unlock()
}

func (service *Service) connectionFenced(current *session, connection *browserConnection) bool {
	current.mu.Lock()
	defer current.mu.Unlock()
	return !current.terminal &&
		current.connection == connection &&
		current.ownerLeaseID == connection.ownerLeaseID &&
		current.mediaSessionID == connection.mediaSessionID &&
		current.connectionEpoch == connection.connectionEpoch
}

// readBrowser forwards 320-byte browser PCM frames strictly to the hosting
// Agent's peer (ZERO Core-local echo!) and parses browser.media.evidence.
// Active-call caller progress advances ONLY on fresh 320-byte PCM frames
// (including muted zero-filled 320B frames) OR strictly advancing evidence
// counters — NEVER on frozen counters, canary frames, host filler, or WS pings.
func (service *Service) readBrowser(ctx context.Context, current *session, connection *browserConnection) error {
	for {
		messageType, payload, err := connection.socket.Read(ctx)
		if err != nil {
			return err
		}
		if !service.connectionFenced(current, connection) {
			return errors.New("hosted browser connection superseded")
		}
		now := service.nowUTC()
		switch messageType {
		case websocket.MessageBinary:
			if len(payload) != PCMFrameBytes {
				return errors.New("browser sent invalid PCM frame length")
			}
			// Forward strictly to hosting Agent endpoint — NO Core-local canary echo!
			if err := current.peer.Write(ctx, payload); err != nil {
				return err
			}
			current.mu.Lock()
			if current.connection != connection || current.connectionEpoch != connection.connectionEpoch {
				current.mu.Unlock()
				return errors.New("hosted browser connection epoch changed")
			}
			current.inputFrames++
			if hasSignal(payload) {
				current.inputSignal++
			}
			// Muted zero-filled 320B PCM frames from an active caller ARE real
			// caller progress and keep the 5 s renew_lease heartbeat alive.
			// Pre-admission canary frames do NOT count as active-call progress.
			if current.phase == "active" || current.phase == "starting" || current.phase == "uncertain" {
				current.lastCallerProgressAt = now
			}
			current.mu.Unlock()

		case websocket.MessageText:
			var evidence browserEvidence
			if decodeStrict(payload, &evidence) != nil || evidence.Type != "browser.media.evidence" || evidence.Version != 1 {
				return errors.New("invalid browser media evidence")
			}
			current.mu.Lock()
			if current.connection != connection || current.connectionEpoch != connection.connectionEpoch {
				current.mu.Unlock()
				return errors.New("hosted browser connection epoch changed")
			}
			if evidence.Challenge != current.challenge ||
				evidence.Capture < current.capture ||
				evidence.Playback < current.playback ||
				evidence.Played < current.played {
				current.mu.Unlock()
				return errors.New("stale or regressed browser media evidence")
			}
			progressed := evidence.Capture > current.capture ||
				evidence.Playback > current.playback ||
				evidence.Played > current.played
			current.capture = evidence.Capture
			current.playback = evidence.Playback
			current.played = evidence.Played
			// Frozen identical evidence counters MUST NOT advance lastCallerProgressAt!
			if progressed && (current.phase == "active" || current.phase == "starting" || current.phase == "uncertain") {
				current.lastCallerProgressAt = now
			}
			current.mu.Unlock()

		default:
			return errors.New("invalid browser media message type")
		}
		if err := service.maybeReady(ctx, current, connection); err != nil {
			return err
		}
	}
}

// pumpAgentToQueue reads 320-byte PCM frames from the hosting Agent's
// agentmedia.Peer into the bounded drop-oldest downlink queue. Host frames
// NEVER advance lastCallerProgressAt (preventing host-only filler audio from
// keeping a disconnected caller's lease alive).
func (service *Service) pumpAgentToQueue(ctx context.Context, current *session, connection *browserConnection) error {
	for {
		frame, err := current.peer.Read(ctx)
		if err != nil {
			return err
		}
		if !service.connectionFenced(current, connection) {
			return errors.New("hosted agent downlink pump superseded")
		}
		if len(frame) != PCMFrameBytes {
			return errors.New("invalid Agent downlink PCM frame size")
		}
		if !current.downlink.Enqueue(frame) {
			return io.EOF
		}
	}
}

// pumpQueueToBrowser drains the bounded drop-oldest downlink queue to the
// browser WebSocket and counts real Agent-returned canary frames toward
// end-to-end duplex readiness.
func (service *Service) pumpQueueToBrowser(ctx context.Context, current *session, connection *browserConnection) error {
	for {
		frame, err := current.downlink.Dequeue(ctx)
		if err != nil {
			return err
		}
		if !service.connectionFenced(current, connection) {
			return errors.New("hosted browser downlink pump superseded")
		}
		if err := connection.writeBinary(ctx, frame); err != nil {
			return err
		}
		current.mu.Lock()
		if current.connection != connection || current.connectionEpoch != connection.connectionEpoch {
			current.mu.Unlock()
			return errors.New("hosted browser downlink epoch changed")
		}
		current.outputFrames++
		if hasSignal(frame) {
			current.outputSignal++
		}
		current.mu.Unlock()
		if err := service.maybeReady(ctx, current, connection); err != nil {
			return err
		}
	}
}

func (service *Service) maybeReady(ctx context.Context, current *session, connection *browserConnection) error {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	if connection.ready {
		return nil
	}
	current.mu.Lock()
	// End-to-end duplex canary passes ONLY when non-silent frames have crossed
	// browser -> Core -> Agent headless endpoint -> Core -> browser AND browser
	// audio callbacks/played frames have advanced against the current challenge.
	ready := current.canaryReady || (current.inputFrames >= 5 && current.inputSignal >= 2 &&
		current.outputFrames >= 2 && current.outputSignal >= 2 &&
		current.capture >= 2 && current.playback >= 2 && current.played >= 2)
	if ready {
		current.canaryReady = true
	}
	status := map[string]any{
		"type":    "browser.media.status",
		"version": 1,
		"ready":   ready,
		"evidence": map[string]uint64{
			"browser_to_agent_frames":      current.inputFrames,
			"agent_to_browser_frames":      current.outputFrames,
			"browser_signal_frames":        current.inputSignal,
			"browser_played_signal_frames": current.outputSignal,
			"capture_callbacks":            current.capture,
			"playback_callbacks":           current.playback,
			"played_frames":                current.played,
		},
	}
	current.mu.Unlock()
	if !ready {
		return nil
	}
	if err := connection.writeJSON(ctx, status); err != nil {
		return err
	}
	if err := connection.writeJSON(ctx, map[string]any{
		"type":           "browser.media.ready",
		"version":        1,
		"owner_lease_id": current.ownerLeaseID,
	}); err != nil {
		return err
	}
	connection.ready = true
	return nil
}

func (connection *browserConnection) writeJSON(ctx context.Context, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	connection.writes.Lock()
	defer connection.writes.Unlock()
	writeCtx, cancel := context.WithTimeout(ctx, browserWriteTimeout)
	defer cancel()
	return connection.socket.Write(writeCtx, websocket.MessageText, payload)
}

func (connection *browserConnection) writeBinary(ctx context.Context, payload []byte) error {
	connection.writes.Lock()
	defer connection.writes.Unlock()
	writeCtx, cancel := context.WithTimeout(ctx, browserWriteTimeout)
	defer cancel()
	return connection.socket.Write(writeCtx, websocket.MessageBinary, payload)
}

func (connection *browserConnection) close(code websocket.StatusCode, reason string) {
	connection.writes.Lock()
	defer connection.writes.Unlock()
	_ = connection.socket.Close(code, reason)
}

func decodeStrict(payload []byte, target any) error {
	if len(payload) == 0 || len(payload) > browserMessageLimit {
		return errors.New("invalid browser media message size")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("browser media message has trailing JSON")
	}
	return nil
}

// hasSignal rejects all-zero digital silence and low-level (<= 8 LSB) codec
// quantization noise while accepting synthetic canary tones and real mic floor.
func hasSignal(frame []byte) bool {
	const (
		minimumSamples   = 8
		minimumAmplitude = 8
	)
	count := 0
	for index := 0; index+1 < len(frame); index += 2 {
		value := int16(binary.LittleEndian.Uint16(frame[index:]))
		if value > minimumAmplitude || value < -minimumAmplitude {
			count++
			if count >= minimumSamples {
				return true
			}
		}
	}
	return false
}
