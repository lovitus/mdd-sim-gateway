// Package desktopmedia implements Core's pure-Go browser WebSocket media client
// for /api/browser-media/{sessionID}/ws and /api/cellular-browser-media/{sessionID}/ws.
// It contains zero malgo or CGO dependencies so CGO_ENABLED=0 Windows builds remain clean.
package desktopmedia

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	defaultEvidenceInterval = 250 * time.Millisecond
	defaultReadyTimeout     = 20 * time.Second
	defaultDialTimeout      = 10 * time.Second
	defaultWriteTimeout     = 5 * time.Second
	defaultReconnectWindow  = 9 * time.Second
	defaultReconnectDelay   = 250 * time.Millisecond
	maxControlMessageBytes  = 64 << 10
)

// EventKind identifies lifecycle notifications emitted by Client.
type EventKind string

const (
	EventClaimed      EventKind = "claimed"
	EventResumed      EventKind = "resumed"
	EventStarted      EventKind = "media-started"
	EventReady        EventKind = "ready"
	EventReconnecting EventKind = "reconnecting"
	EventReconnected  EventKind = "reconnected"
	EventActive       EventKind = "active"
	EventEnded        EventKind = "ended"
	EventFailed       EventKind = "failed"
)

// Event describes a media session state transition.
type Event struct {
	Kind    EventKind
	Purpose string
	Detail  string
}

// Config configures a desktop media WebSocket client.
type Config struct {
	// BaseURL is Core's HTTP/HTTPS (or WS/WSS) base URL, e.g. "https://127.0.0.1:8443".
	BaseURL string
	// WSPath is the exact lease WebSocket path returned by Core, either
	// "/api/browser-media/{sessionID}/ws" or "/api/cellular-browser-media/{sessionID}/ws".
	WSPath string
	// SessionID is the media lease session_id.
	SessionID string
	// Ticket is the lease call ticket (call_id / incoming_event_id) used for browser.media.hello.
	Ticket string
	// SessionCookie is the authenticated operator mdd_session cookie value.
	SessionCookie string
	// TLSMode is "pin" (default when empty for HTTPS/WSS) or "system".
	TLSMode string
	// TLSPin is the SHA-256 leaf certificate fingerprint (hex, optional colons).
	TLSPin string
	// HTTPClient optionally overrides the HTTP transport used for websocket.Dial.
	HTTPClient *http.Client
	// Device is the local full-duplex PCM AudioDevice.
	Device AudioDevice
	// EvidenceInterval defaults to 250 ms.
	EvidenceInterval time.Duration
	// ReadyTimeout defaults to 20 s.
	ReadyTimeout time.Duration
	// BufferDuration defaults to 2 s (bounded downlink jitter ring buffer).
	BufferDuration time.Duration
	// ReconnectWindow bounds how long active-call resume retries may run per outage (default 9 s).
	ReconnectWindow time.Duration
	// ReconnectDelay controls the pause between resume attempts (default 250 ms).
	ReconnectDelay time.Duration
	// OnEvent receives lifecycle updates. Must be non-blocking.
	OnEvent func(Event)
}

type helloPayload struct {
	Type            string `json:"type"`
	Version         int    `json:"version"`
	SessionID       string `json:"session_id"`
	Ticket          string `json:"ticket,omitempty"`
	ResumeTicket    string `json:"resume_ticket,omitempty"`
	ConnectionEpoch uint64 `json:"connection_epoch,omitempty"`
}

type evidencePayload struct {
	Type      string `json:"type"`
	Version   int    `json:"version"`
	Challenge string `json:"challenge"`
	Capture   uint64 `json:"capture_callbacks"`
	Playback  uint64 `json:"playback_callbacks"`
	Played    uint64 `json:"played_frames"`
}

type serverMessage struct {
	Type            string          `json:"type"`
	Version         int             `json:"version"`
	Challenge       string          `json:"challenge"`
	ResumeTicket    string          `json:"resume_ticket"`
	ConnectionEpoch uint64          `json:"connection_epoch"`
	Purpose         string          `json:"purpose"`
	Ready           bool            `json:"ready"`
	Evidence        json.RawMessage `json:"evidence"`
}

// NormalizePin validates and canonicalizes a SHA-256 TLS certificate fingerprint
// into lowercase 64-character hexadecimal.
func NormalizePin(value string) (string, error) {
	clean := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), ":", ""))
	if len(clean) != sha256.Size*2 {
		return "", errors.New("a SHA-256 TLS pin is required for a pinned WSS endpoint")
	}
	if _, err := hex.DecodeString(clean); err != nil {
		return "", errors.New("the TLS pin is not valid hexadecimal")
	}
	return clean, nil
}

func normalizePin(value string) (string, error) {
	return NormalizePin(value)
}

// Client manages one authenticated browser-media or cellular-browser-media WebSocket session.
type Client struct {
	cfg        Config
	wsURL      string
	origin     string
	httpClient *http.Client

	rechunker *Rechunker
	downlink  *RingBuffer
	uplink    chan []byte

	captureCallbacks  atomic.Uint64
	playbackCallbacks atomic.Uint64
	playedBytes       atomic.Uint64

	muted              atomic.Bool
	started            atomic.Bool
	active             atomic.Bool
	sessionEstablished atomic.Bool

	mu              sync.Mutex
	challenge       string
	resumeTicket    string
	connectionEpoch uint64
	socket          *websocket.Conn
	closed          bool
	ready           bool
	readyCh         chan struct{}
	doneCh          chan struct{}
	doneOnce        sync.Once
	err             error
	cancel          context.CancelFunc
	deviceStarted   bool
}

// NewClient validates cfg and builds a Client ready to Start.
func NewClient(cfg Config) (*Client, error) {
	if cfg.Device == nil {
		return nil, errors.New("desktop media requires an AudioDevice")
	}
	if strings.TrimSpace(cfg.SessionID) == "" || strings.TrimSpace(cfg.Ticket) == "" {
		return nil, errors.New("desktop media requires session_id and ticket")
	}
	wsURL, origin, secure, err := resolveMediaEndpoint(cfg.BaseURL, cfg.WSPath)
	if err != nil {
		return nil, err
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient, err = buildMediaHTTPClient(secure, cfg.TLSMode, cfg.TLSPin)
		if err != nil {
			return nil, err
		}
	}
	if cfg.EvidenceInterval <= 0 {
		cfg.EvidenceInterval = defaultEvidenceInterval
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = defaultReadyTimeout
	}
	if cfg.BufferDuration <= 0 {
		cfg.BufferDuration = DefaultRingDuration
	}
	if cfg.ReconnectWindow <= 0 {
		cfg.ReconnectWindow = defaultReconnectWindow
	}
	if cfg.ReconnectDelay <= 0 {
		cfg.ReconnectDelay = defaultReconnectDelay
	}
	ringBytes := int(cfg.BufferDuration/(20*time.Millisecond)) * FrameBytes
	if ringBytes <= 0 {
		ringBytes = MaxRingBytes
	}
	return &Client{
		cfg:        cfg,
		wsURL:      wsURL,
		origin:     origin,
		httpClient: httpClient,
		rechunker:  NewRechunker(),
		downlink:   NewRingBuffer(ringBytes),
		uplink:     make(chan []byte, max(16, ringBytes/FrameBytes)),
		readyCh:    make(chan struct{}),
		doneCh:     make(chan struct{}),
	}, nil
}

func resolveMediaEndpoint(rawBase, wsPath string) (wsURL, origin string, secure bool, err error) {
	parsedBase, err := url.Parse(strings.TrimSpace(rawBase))
	if err != nil || parsedBase.Host == "" {
		return "", "", false, errors.New("desktop media requires a valid BaseURL")
	}
	var wsScheme, originScheme string
	switch strings.ToLower(parsedBase.Scheme) {
	case "https", "wss":
		wsScheme, originScheme, secure = "wss", "https", true
	case "http", "ws":
		wsScheme, originScheme, secure = "ws", "http", false
	default:
		return "", "", false, errors.New("BaseURL scheme must be http, https, ws, or wss")
	}
	cleanPath := strings.TrimSpace(wsPath)
	if !strings.HasPrefix(cleanPath, "/api/browser-media/") &&
		!strings.HasPrefix(cleanPath, "/api/cellular-browser-media/") {
		return "", "", false, errors.New("unsupported desktop media WebSocket path")
	}
	if !strings.HasSuffix(cleanPath, "/ws") || strings.ContainsAny(cleanPath, "?#") {
		return "", "", false, errors.New("invalid desktop media WebSocket path")
	}
	origin = originScheme + "://" + parsedBase.Host
	wsURL = wsScheme + "://" + parsedBase.Host + cleanPath
	return wsURL, origin, secure, nil
}

func buildMediaHTTPClient(secure bool, mode, pin string) (*http.Client, error) {
	if !secure {
		return &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("media WebSocket redirect refused")
			},
		}, nil
	}
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
	switch strings.TrimSpace(mode) {
	case "system":
		if strings.TrimSpace(pin) != "" {
			return nil, errors.New("system TLS mode cannot also specify a certificate pin")
		}
	case "", "pin":
		normalized, err := normalizePin(pin)
		if err != nil {
			return nil, err
		}
		expectedBytes, err := hex.DecodeString(normalized)
		if err != nil {
			return nil, err
		}
		tlsConfig.InsecureSkipVerify = true // #nosec G402 -- verified via exact SHA-256 pin below.
		tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("media WSS server supplied no certificate")
			}
			actual := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(actual[:], expectedBytes) != 1 {
				return errors.New("media WSS certificate fingerprint mismatch")
			}
			return nil
		}
	default:
		return nil, errors.New("TLS mode must be system or pin")
	}
	transport := &http.Transport{
		TLSClientConfig:     tlsConfig,
		DialContext:         (&net.Dialer{Timeout: defaultDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: defaultDialTimeout,
		ForceAttemptHTTP2:   false,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("media WebSocket redirect refused")
		},
	}, nil
}

// Start opens the local AudioDevice, establishes the authenticated WebSocket
// media session, and waits for Core's browser.media.ready signal (or error).
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("desktop media client is closed")
	}
	if c.cancel != nil {
		c.mu.Unlock()
		return errors.New("desktop media client already started")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.mu.Unlock()

	if err := c.startDevice(); err != nil {
		c.fail(err)
		_ = c.Close()
		c.closeDone()
		return err
	}

	go c.run(runCtx)

	readyTimer := time.NewTimer(c.cfg.ReadyTimeout)
	defer readyTimer.Stop()
	select {
	case <-c.readyCh:
		return nil
	case <-c.doneCh:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = errors.New("desktop media closed before becoming ready")
		}
		return err
	case <-readyTimer.C:
		err := errors.New("no bidirectional audio evidence before ready timeout")
		c.fail(err)
		_ = c.Close()
		return err
	case <-ctx.Done():
		_ = c.Close()
		return ctx.Err()
	}
}

func (c *Client) startDevice() error {
	err := c.cfg.Device.Start(c.handleCapture, c.handlePlayback)
	if err != nil {
		return fmt.Errorf("start audio device: %w", err)
	}
	c.mu.Lock()
	c.deviceStarted = true
	c.mu.Unlock()
	return nil
}

func (c *Client) handleCapture(pcm []byte) {
	c.captureCallbacks.Add(1)
	if len(pcm) == 0 {
		return
	}
	c.rechunker.Push(pcm, func(frame []byte) {
		if len(frame) != FrameBytes {
			return
		}
		if !c.started.Load() {
			return
		}
		if c.muted.Load() {
			frame = make([]byte, FrameBytes)
		}
		select {
		case c.uplink <- frame:
		default:
			// Never block a real-time audio capture callback on network backpressure.
		}
	})
}

func (c *Client) handlePlayback(out []byte) int {
	c.playbackCallbacks.Add(1)
	n := c.downlink.Read(out)
	if n > 0 {
		c.playedBytes.Add(uint64(n))
	}
	return n
}

// MarkActive transitions the media session from pre-call canary readiness to
// active call mode, enabling bounded browser.media.resume recovery on transient drops.
func (c *Client) MarkActive() {
	c.active.Store(true)
	c.emit(Event{Kind: EventActive})
}

// SetMuted replaces captured uplink audio with 320-byte silence frames when muted.
func (c *Client) SetMuted(muted bool) {
	c.muted.Store(muted)
}

// Stats returns the current capture, playback, and played-frame counters.
func (c *Client) Stats() AudioStats {
	return AudioStats{
		CaptureCallbacks:  c.captureCallbacks.Load(),
		PlaybackCallbacks: c.playbackCallbacks.Load(),
		PlayedFrames:      c.playedBytes.Load() / FrameBytes,
	}
}

// Done returns a channel closed when the media session terminates.
func (c *Client) Done() <-chan struct{} {
	return c.doneCh
}

// Err returns the terminal session error, if any.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close tears down the WebSocket connection and local AudioDevice.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	cancel := c.cancel
	socket := c.socket
	deviceStarted := c.deviceStarted
	c.deviceStarted = false
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if socket != nil {
		_ = socket.Close(websocket.StatusNormalClosure, "desktop call closed")
	}
	var deviceErr error
	if deviceStarted {
		deviceErr = errors.Join(c.cfg.Device.Stop(), c.cfg.Device.Close())
	} else {
		deviceErr = c.cfg.Device.Close()
	}
	return deviceErr
}

func (c *Client) closeDone() {
	c.doneOnce.Do(func() {
		close(c.doneCh)
	})
}

func (c *Client) run(ctx context.Context) {
	defer c.closeDone()
	defer func() {
		c.mu.Lock()
		deviceStarted := c.deviceStarted
		c.deviceStarted = false
		c.mu.Unlock()
		if deviceStarted {
			_ = c.cfg.Device.Stop()
			_ = c.cfg.Device.Close()
		}
	}()

	resume := false
	var reconnectDeadline time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		c.sessionEstablished.Store(false)
		err := c.runOnce(ctx, resume)
		c.started.Store(false)
		if c.sessionEstablished.Load() {
			reconnectDeadline = time.Time{}
		}
		if ctx.Err() != nil {
			return
		}
		var closeErr websocket.CloseError
		if errors.As(err, &closeErr) && closeErr.Code == websocket.StatusNormalClosure && c.active.Load() {
			c.emit(Event{Kind: EventEnded, Detail: closeErr.Reason})
			return
		}
		c.mu.Lock()
		canResume := c.active.Load() && c.resumeTicket != ""
		c.mu.Unlock()
		if canResume {
			if reconnectDeadline.IsZero() {
				reconnectDeadline = time.Now().Add(c.cfg.ReconnectWindow)
			}
			if time.Now().Before(reconnectDeadline) {
				resume = true
				c.emit(Event{Kind: EventReconnecting, Detail: fmt.Sprintf("reconnecting: %v", err)})
				timer := time.NewTimer(c.cfg.ReconnectDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				continue
			}
		}
		c.fail(err)
		return
	}
}

func (c *Client) runOnce(ctx context.Context, resume bool) error {
	headers := http.Header{
		"Origin": []string{c.origin},
	}
	if cookie := strings.TrimSpace(c.cfg.SessionCookie); cookie != "" {
		headers.Set("Cookie", "mdd_session="+cookie)
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, defaultDialTimeout)
	socket, response, err := websocket.Dial(dialCtx, c.wsURL, &websocket.DialOptions{
		HTTPClient:      c.httpClient,
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		if response != nil {
			return fmt.Errorf("media WSS rejected handshake: HTTP %d", response.StatusCode)
		}
		return err
	}
	socket.SetReadLimit(maxControlMessageBytes)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = socket.CloseNow()
		return errors.New("desktop media closed")
	}
	c.socket = socket
	resumeTicket := c.resumeTicket
	epoch := c.connectionEpoch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.socket == socket {
			c.socket = nil
		}
		c.mu.Unlock()
		_ = socket.CloseNow()
	}()

	hello := helloPayload{
		Type:      "browser.media.hello",
		Version:   1,
		SessionID: c.cfg.SessionID,
		Ticket:    c.cfg.Ticket,
	}
	if resume {
		hello = helloPayload{
			Type:            "browser.media.resume",
			Version:         1,
			SessionID:       c.cfg.SessionID,
			ResumeTicket:    resumeTicket,
			ConnectionEpoch: epoch,
		}
	}

	var writeMu sync.Mutex
	writeText := func(v any) error {
		payload, marshalErr := json.Marshal(v)
		if marshalErr != nil {
			return marshalErr
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, cancel := context.WithTimeout(ctx, defaultWriteTimeout)
		defer cancel()
		return socket.Write(wctx, websocket.MessageText, payload)
	}
	writeBinary := func(frame []byte) error {
		if len(frame) != FrameBytes {
			return fmt.Errorf("refusing non-%d-byte PCM frame (%d bytes)", FrameBytes, len(frame))
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, cancel := context.WithTimeout(ctx, defaultWriteTimeout)
		defer cancel()
		return socket.Write(wctx, websocket.MessageBinary, frame)
	}

	if err := writeText(hello); err != nil {
		return err
	}

	sendEvidence := func() error {
		c.mu.Lock()
		challenge := c.challenge
		c.mu.Unlock()
		if challenge == "" {
			return nil
		}
		stats := c.Stats()
		return writeText(evidencePayload{
			Type:      "browser.media.evidence",
			Version:   1,
			Challenge: challenge,
			Capture:   stats.CaptureCallbacks,
			Playback:  stats.PlaybackCallbacks,
			Played:    stats.PlayedFrames,
		})
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	errCh := make(chan error, 2)
	go func() {
		ticker := time.NewTicker(c.cfg.EvidenceInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case frame := <-c.uplink:
				if !c.started.Load() {
					continue
				}
				if err := writeBinary(frame); err != nil {
					errCh <- err
					return
				}
			case <-ticker.C:
				if err := sendEvidence(); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	go func() {
		for {
			kind, payload, readErr := socket.Read(connCtx)
			if readErr != nil {
				errCh <- readErr
				return
			}
			switch kind {
			case websocket.MessageBinary:
				if len(payload) == 0 {
					continue
				}
				if len(payload) != FrameBytes {
					errCh <- fmt.Errorf("server sent invalid %d-byte PCM frame", len(payload))
					return
				}
				c.downlink.Write(payload)
			case websocket.MessageText:
				var msg serverMessage
				if err := decodeStrictJSON(payload, &msg); err != nil {
					errCh <- fmt.Errorf("invalid media control message: %w", err)
					return
				}
				switch msg.Type {
				case "browser.media.claimed", "browser.media.resumed":
					if msg.Challenge == "" || msg.ResumeTicket == "" || msg.ConnectionEpoch == 0 {
						errCh <- errors.New("media claim identity is incomplete")
						return
					}
					c.mu.Lock()
					c.challenge = msg.Challenge
					c.resumeTicket = msg.ResumeTicket
					c.connectionEpoch = msg.ConnectionEpoch
					c.mu.Unlock()
					if err := sendEvidence(); err != nil {
						errCh <- err
						return
					}
					if msg.Type == "browser.media.resumed" {
						c.emit(Event{Kind: EventResumed})
					} else {
						c.emit(Event{Kind: EventClaimed})
					}
				case "browser.media.started":
					if msg.Purpose != "canary" && msg.Purpose != "call" {
						errCh <- fmt.Errorf("unexpected media session purpose %q", msg.Purpose)
						return
					}
					if resume && msg.Purpose != "call" {
						errCh <- fmt.Errorf("resumed media session returned purpose %q", msg.Purpose)
						return
					}
					c.started.Store(true)
					c.sessionEstablished.Store(true)
					if resume {
						c.emit(Event{Kind: EventReconnected, Purpose: msg.Purpose})
					} else {
						c.emit(Event{Kind: EventStarted, Purpose: msg.Purpose})
					}
				case "browser.media.ready":
					c.markReady()
				case "browser.media.status":
					if msg.Ready {
						c.markReady()
					}
				}
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		cancelConn()
		return err
	}
}

func (c *Client) markReady() {
	c.mu.Lock()
	already := c.ready
	c.ready = true
	c.mu.Unlock()
	if !already {
		close(c.readyCh)
		c.emit(Event{Kind: EventReady})
	}
}

func (c *Client) fail(err error) {
	if err == nil {
		return
	}
	c.mu.Lock()
	already := c.err != nil
	if !already {
		c.err = err
	}
	c.mu.Unlock()
	if !already {
		c.emit(Event{Kind: EventFailed, Detail: err.Error()})
	}
}

func (c *Client) emit(event Event) {
	if c.cfg.OnEvent != nil {
		c.cfg.OnEvent(event)
	}
}

func decodeStrictJSON(payload []byte, target any) error {
	if len(payload) == 0 || len(payload) > maxControlMessageBytes {
		return errors.New("invalid control message length")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	if err := dec.Decode(target); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON in media control message")
	}
	return nil
}
