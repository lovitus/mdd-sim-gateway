//go:build !darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	hostedBrowserMediaReadLimit  = 64 << 10
	hostedBrowserEvidenceEvery   = 250 * time.Millisecond
	hostedBrowserReadyTimeout    = 20 * time.Second
	hostedBrowserReconnectWindow = 9 * time.Second
	hostedBrowserReconnectDelay  = 250 * time.Millisecond
)

// --- Portable Hosted Browser-Media WS Client (/api/hosted-browser-media/{id}/ws) ---

// desktopCallMediaHandle unifies legacy *desktopmedia.Client and hosted
// *hostedBrowserMediaClient on activeCallSession without touching Core packages.
type desktopCallMediaHandle interface {
	Start(ctx context.Context) error
	MarkActive()
	SetMuted(muted bool)
	Stats() desktopmedia.AudioStats
	Close() error
}

type hostedBrowserMediaConfig struct {
	BaseURL          string
	WSPath           string
	SessionID        string
	InitialTicket    string
	SessionCookie    string
	TLSMode          string
	TLSPin           string
	HTTPClient       *http.Client
	Device           desktopmedia.AudioDevice
	ExpectLiveCall   bool
	EvidenceInterval time.Duration
	ReadyTimeout     time.Duration
	BufferDuration   time.Duration
	ReconnectWindow  time.Duration
	ReconnectDelay   time.Duration
	OnEvent          func(desktopmedia.Event)
}

var hostedSilenceFrame = make([]byte, telephony.FrameBytes8kHz)

// hostedBrowserMediaClient implements Core's /api/hosted-browser-media/{sessionID}/ws
// protocol for Windows /desktop callers and portable -race E2E tests. It sends
// the private 32B initial_ticket, accepts canary -> call media_epoch transitions,
// keeps muted zero-filled 320B PCM frames flowing as liveness, and enforces
// bounded resume recovery on active drops.
type hostedBrowserMediaClient struct {
	cfg        hostedBrowserMediaConfig
	wsURL      string
	origin     string
	httpClient *http.Client

	rechunker *desktopmedia.Rechunker
	downlink  *desktopmedia.RingBuffer
	uplink    chan []byte

	captureCallbacks     atomic.Uint64
	playbackCallbacks    atomic.Uint64
	playedBytes          atomic.Uint64
	uplinkFrames         atomic.Uint64
	uplinkSignalFrames   atomic.Uint64
	downlinkFrames       atomic.Uint64
	downlinkSignalFrames atomic.Uint64
	inputPeak            atomic.Uint32
	outputPeak           atomic.Uint32

	muted   atomic.Bool
	started atomic.Bool
	active  atomic.Bool

	mu              sync.Mutex
	challenge       string
	resumeTicket    string
	connectionEpoch uint64
	mediaEpoch      uint64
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

func resolveHostedBrowserMediaEndpoint(rawBase, wsPath string) (wsURL, origin string, secure bool, err error) {
	parsed, err := url.Parse(strings.TrimSpace(rawBase))
	if err != nil || parsed.Host == "" {
		return "", "", false, errors.New("hosted browser media requires a valid BaseURL")
	}
	var wsScheme, originScheme string
	switch strings.ToLower(parsed.Scheme) {
	case "https", "wss":
		wsScheme, originScheme, secure = "wss", "https", true
	case "http", "ws":
		wsScheme, originScheme, secure = "ws", "http", false
	default:
		return "", "", false, errors.New("invalid BaseURL scheme")
	}
	clean := strings.TrimSpace(wsPath)
	if !strings.HasPrefix(clean, "/api/hosted-browser-media/") || !strings.HasSuffix(clean, "/ws") || strings.ContainsAny(clean, "?#") {
		return "", "", false, errors.New("invalid hosted browser media WebSocket path")
	}
	return wsScheme + "://" + parsed.Host + clean, originScheme + "://" + parsed.Host, secure, nil
}

func newHostedBrowserMediaClient(cfg hostedBrowserMediaConfig) (*hostedBrowserMediaClient, error) {
	if cfg.Device == nil {
		return nil, errors.New("hosted browser media requires an AudioDevice")
	}
	if strings.TrimSpace(cfg.SessionID) == "" || strings.TrimSpace(cfg.InitialTicket) == "" {
		return nil, errors.New("hosted browser media requires session_id and private initial_ticket")
	}
	wsURL, origin, secure, err := resolveHostedBrowserMediaEndpoint(cfg.BaseURL, cfg.WSPath)
	if err != nil {
		return nil, err
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		raw := "http://localhost"
		if secure {
			raw = "https://localhost"
		}
		httpClient, _, _, _, err = pintls.NewOriginHTTPClient(raw, cfg.TLSMode, cfg.TLSPin, 10*time.Second)
		if err != nil {
			return nil, err
		}
	}
	if cfg.EvidenceInterval <= 0 {
		cfg.EvidenceInterval = hostedBrowserEvidenceEvery
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = hostedBrowserReadyTimeout
	}
	if cfg.BufferDuration <= 0 {
		cfg.BufferDuration = 200 * time.Millisecond
	}
	if cfg.ReconnectWindow <= 0 {
		cfg.ReconnectWindow = hostedBrowserReconnectWindow
	}
	if cfg.ReconnectDelay <= 0 {
		cfg.ReconnectDelay = hostedBrowserReconnectDelay
	}
	ringBytes := int(cfg.BufferDuration/(20*time.Millisecond)) * telephony.FrameBytes8kHz
	if ringBytes < 5*telephony.FrameBytes8kHz {
		ringBytes = 5 * telephony.FrameBytes8kHz
	}
	return &hostedBrowserMediaClient{
		cfg:        cfg,
		wsURL:      wsURL,
		origin:     origin,
		httpClient: httpClient,
		rechunker:  desktopmedia.NewRechunker(),
		downlink:   desktopmedia.NewRingBuffer(ringBytes),
		uplink:     make(chan []byte, 32),
		readyCh:    make(chan struct{}),
		doneCh:     make(chan struct{}),
	}, nil
}

func (c *hostedBrowserMediaClient) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("hosted browser media client is closed")
	}
	if c.cancel != nil {
		c.mu.Unlock()
		return errors.New("hosted browser media client already started")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.mu.Unlock()

	if err := c.cfg.Device.Start(c.handleCapture, c.handlePlayback); err != nil {
		c.fail(err)
		_ = c.Close()
		c.closeDone()
		return fmt.Errorf("start audio device: %w", err)
	}
	c.mu.Lock()
	c.deviceStarted = true
	c.mu.Unlock()

	go c.run(runCtx)

	timer := time.NewTimer(c.cfg.ReadyTimeout)
	defer timer.Stop()
	select {
	case <-c.readyCh:
		return nil
	case <-c.doneCh:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = errors.New("hosted browser media closed before ready")
		}
		return err
	case <-timer.C:
		err := desktopmedia.ErrReadyTimeout
		c.fail(err)
		_ = c.Close()
		return err
	case <-ctx.Done():
		_ = c.Close()
		return ctx.Err()
	}
}

func (c *hostedBrowserMediaClient) handleCapture(pcm []byte) {
	c.captureCallbacks.Add(1)
	if len(pcm) == 0 {
		return
	}
	c.rechunker.Push(pcm, func(frame []byte) {
		if len(frame) != telephony.FrameBytes8kHz || !c.started.Load() {
			return
		}
		var out []byte
		if c.muted.Load() {
			out = hostedSilenceFrame
		} else {
			out = append([]byte(nil), frame...)
		}
		select {
		case c.uplink <- out:
		default:
		}
	})
}

func (c *hostedBrowserMediaClient) handlePlayback(out []byte) int {
	c.playbackCallbacks.Add(1)
	n := c.downlink.Read(out)
	if n > 0 {
		c.playedBytes.Add(uint64(n))
	}
	return n
}

func (c *hostedBrowserMediaClient) MarkActive() {
	c.active.Store(true)
	c.emit(desktopmedia.Event{Kind: desktopmedia.EventActive})
}

func (c *hostedBrowserMediaClient) SetMuted(muted bool) {
	c.muted.Store(muted)
}

func (c *hostedBrowserMediaClient) Stats() desktopmedia.AudioStats {
	return desktopmedia.AudioStats{
		CaptureCallbacks:     c.captureCallbacks.Load(),
		PlaybackCallbacks:    c.playbackCallbacks.Load(),
		PlayedFrames:         c.playedBytes.Load() / telephony.FrameBytes8kHz,
		UplinkFrames:         c.uplinkFrames.Load(),
		UplinkSignalFrames:   c.uplinkSignalFrames.Load(),
		DownlinkFrames:       c.downlinkFrames.Load(),
		DownlinkSignalFrames: c.downlinkSignalFrames.Load(),
		InputPeak:            c.inputPeak.Load(),
		OutputPeak:           c.outputPeak.Load(),
	}
}

func (c *hostedBrowserMediaClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	cancel := c.cancel
	sock := c.socket
	c.socket = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if sock != nil {
		_ = sock.Close(websocket.StatusNormalClosure, "hosted desktop call closed")
	}
	err := c.cfg.Device.Close()
	c.closeDone()
	return err
}

func (c *hostedBrowserMediaClient) closeDone() {
	c.doneOnce.Do(func() { close(c.doneCh) })
}

func (c *hostedBrowserMediaClient) emit(ev desktopmedia.Event) {
	if c.cfg.OnEvent != nil {
		c.cfg.OnEvent(ev)
	}
}

func (c *hostedBrowserMediaClient) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.emit(desktopmedia.Event{Kind: desktopmedia.EventFailed, Detail: err.Error()})
}

func (c *hostedBrowserMediaClient) run(ctx context.Context) {
	defer c.closeDone()
	resume := false
	var reconnectDeadline time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.runOnce(ctx, resume)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		canResume := c.active.Load() && c.resumeTicket != ""
		c.mu.Unlock()
		if !canResume {
			if err != nil {
				c.fail(err)
			}
			return
		}
		if reconnectDeadline.IsZero() {
			reconnectDeadline = time.Now().Add(c.cfg.ReconnectWindow)
		}
		if time.Now().After(reconnectDeadline) {
			c.fail(fmt.Errorf("hosted browser media reconnect expired: %w", err))
			return
		}
		resume = true
		c.emit(desktopmedia.Event{Kind: desktopmedia.EventReconnecting, Detail: errorText(err)})
		timer := time.NewTimer(c.cfg.ReconnectDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *hostedBrowserMediaClient) runOnce(ctx context.Context, resume bool) error {
	headers := make(http.Header)
	headers.Set("Origin", c.origin)
	if c.cfg.SessionCookie != "" {
		headers.Set("Cookie", "mdd_session="+c.cfg.SessionCookie)
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
	sock, resp, err := websocket.Dial(dialCtx, c.wsURL, &websocket.DialOptions{
		HTTPClient:      c.httpClient,
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		if resp != nil {
			return fmt.Errorf("hosted media WS HTTP %d: %w", resp.StatusCode, err)
		}
		return err
	}
	sock.SetReadLimit(hostedBrowserMediaReadLimit)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		sock.CloseNow()
		return context.Canceled
	}
	c.socket = sock
	resumeTicket := c.resumeTicket
	connEpoch := c.connectionEpoch
	c.mu.Unlock()
	defer func() {
		c.started.Store(false)
		c.mu.Lock()
		if c.socket == sock {
			c.socket = nil
		}
		c.mu.Unlock()
		sock.CloseNow()
	}()

	var hello any
	if resume {
		hello = map[string]any{
			"type":             "browser.media.resume",
			"version":          1,
			"session_id":       c.cfg.SessionID,
			"resume_ticket":    resumeTicket,
			"connection_epoch": connEpoch,
		}
	} else {
		hello = map[string]any{
			"type":       "browser.media.hello",
			"version":    1,
			"session_id": c.cfg.SessionID,
			"ticket":     c.cfg.InitialTicket,
		}
	}
	helloBytes, _ := json.Marshal(hello)
	if err := sock.Write(ctx, websocket.MessageText, helloBytes); err != nil {
		return err
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	var writeMu sync.Mutex
	writeText := func(v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wCtx, cancel := context.WithTimeout(connCtx, 5*time.Second)
		defer cancel()
		return sock.Write(wCtx, websocket.MessageText, raw)
	}
	writeBinary := func(frame []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wCtx, cancel := context.WithTimeout(connCtx, 5*time.Second)
		defer cancel()
		return sock.Write(wCtx, websocket.MessageBinary, frame)
	}

	sendEvidence := func() {
		c.mu.Lock()
		ch := c.challenge
		c.mu.Unlock()
		if ch == "" {
			return
		}
		stats := c.Stats()
		_ = writeText(map[string]any{
			"type":               "browser.media.evidence",
			"version":            1,
			"challenge":          ch,
			"capture_callbacks":  stats.CaptureCallbacks,
			"playback_callbacks": stats.PlaybackCallbacks,
			"played_frames":      stats.PlayedFrames,
		})
	}

	errCh := make(chan error, 3)
	// Writer goroutine: sends uplink 320B PCM frames (including muted silence frames).
	go func() {
		for {
			select {
			case <-connCtx.Done():
				errCh <- connCtx.Err()
				return
			case frame := <-c.uplink:
				if len(frame) != telephony.FrameBytes8kHz {
					continue
				}
				if err := writeBinary(frame); err != nil {
					errCh <- err
					return
				}
				c.uplinkFrames.Add(1)
				if sig, peak := observeHostedPCMSignal(frame); sig {
					c.uplinkSignalFrames.Add(1)
					c.inputPeak.Store(peak)
				}
			}
		}
	}()
	// Evidence ticker goroutine.
	go func() {
		ticker := time.NewTicker(c.cfg.EvidenceInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				errCh <- connCtx.Err()
				return
			case <-ticker.C:
				sendEvidence()
			}
		}
	}()
	// Reader goroutine.
	go func() {
		for {
			msgType, payload, err := sock.Read(connCtx)
			if err != nil {
				errCh <- err
				return
			}
			if msgType == websocket.MessageBinary {
				if len(payload) != telephony.FrameBytes8kHz {
					errCh <- errors.New("invalid binary PCM frame length from hosted media WS")
					return
				}
				c.downlinkFrames.Add(1)
				if sig, peak := observeHostedPCMSignal(payload); sig {
					c.downlinkSignalFrames.Add(1)
					c.outputPeak.Store(peak)
				}
				c.downlink.Write(payload)
				continue
			}
			var msg struct {
				Type            string `json:"type"`
				Version         int    `json:"version"`
				Challenge       string `json:"challenge"`
				ResumeTicket    string `json:"resume_ticket"`
				ConnectionEpoch uint64 `json:"connection_epoch"`
				MediaEpoch      uint64 `json:"media_epoch"`
				Purpose         string `json:"purpose"`
				Ready           bool   `json:"ready"`
			}
			if err := json.Unmarshal(payload, &msg); err != nil {
				errCh <- errors.New("invalid JSON control message from hosted media WS")
				return
			}
			switch msg.Type {
			case "browser.media.claimed", "browser.media.resumed":
				if msg.Challenge == "" || msg.ResumeTicket == "" || msg.ConnectionEpoch == 0 {
					errCh <- errors.New("incomplete hosted media claim identity")
					return
				}
				c.mu.Lock()
				c.challenge = msg.Challenge
				c.resumeTicket = msg.ResumeTicket
				c.connectionEpoch = msg.ConnectionEpoch
				if msg.MediaEpoch > 0 {
					c.mediaEpoch = msg.MediaEpoch
				}
				c.mu.Unlock()
				sendEvidence()
				if msg.Type == "browser.media.resumed" {
					c.emit(desktopmedia.Event{Kind: desktopmedia.EventResumed})
				} else {
					c.emit(desktopmedia.Event{Kind: desktopmedia.EventClaimed})
				}

			case "browser.media.started":
				// Accept initial "canary", live transition "call" once ready/active,
				// and resumed "call" cleanly (flushing downlink ring on epoch bump).
				c.mu.Lock()
				isReady := c.ready
				prevEpoch := c.mediaEpoch
				if msg.MediaEpoch > 0 {
					c.mediaEpoch = msg.MediaEpoch
				}
				c.mu.Unlock()
				if msg.Purpose == "call" && (resume || isReady || c.active.Load() || c.cfg.ExpectLiveCall) {
					if msg.MediaEpoch > prevEpoch {
						c.downlink.Reset()
					}
					c.started.Store(true)
					if c.cfg.ExpectLiveCall && !isReady {
						c.active.Store(true)
						c.markReady()
					}
					if resume {
						c.emit(desktopmedia.Event{Kind: desktopmedia.EventReconnected, Purpose: "call"})
					} else {
						c.emit(desktopmedia.Event{Kind: desktopmedia.EventStarted, Purpose: "call"})
					}
				} else if msg.Purpose == "canary" && !resume && !c.active.Load() {
					c.started.Store(true)
					c.emit(desktopmedia.Event{Kind: desktopmedia.EventStarted, Purpose: "canary"})
				} else {
					errCh <- fmt.Errorf("unexpected hosted media purpose %q", msg.Purpose)
					return
				}

			case "browser.media.ready":
				c.markReady()

			case "browser.media.status":
				if msg.Ready {
					c.markReady()
				}
			}
		}
	}()

	err = <-errCh
	cancelConn()
	sock.CloseNow()
	<-errCh
	<-errCh
	return err
}

func (c *hostedBrowserMediaClient) markReady() {
	c.mu.Lock()
	already := c.ready
	c.ready = true
	c.mu.Unlock()
	if !already {
		close(c.readyCh)
		c.emit(desktopmedia.Event{Kind: desktopmedia.EventReady})
	}
}
