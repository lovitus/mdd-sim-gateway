package desktopmedia

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeAudioDevice struct {
	mu           sync.Mutex
	onCapture    func([]byte)
	onPlayback   func([]byte) int
	started      bool
	stopped      bool
	closed       bool
	stopPlayback chan struct{}
}

func newFakeAudioDevice() *fakeAudioDevice {
	return &fakeAudioDevice{stopPlayback: make(chan struct{})}
}

func (d *fakeAudioDevice) Start(onCapture func([]byte), onPlayback func([]byte) int) error {
	d.mu.Lock()
	d.onCapture = onCapture
	d.onPlayback = onPlayback
	d.started = true
	d.mu.Unlock()
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		buf := make([]byte, FrameBytes)
		for {
			select {
			case <-d.stopPlayback:
				return
			case <-ticker.C:
				onPlayback(buf)
			}
		}
	}()
	return nil
}

func (d *fakeAudioDevice) pushCapture(pcm []byte) {
	d.mu.Lock()
	cb := d.onCapture
	d.mu.Unlock()
	if cb != nil {
		cb(pcm)
	}
}

func (d *fakeAudioDevice) pullPlayback(nBytes int) ([]byte, int) {
	d.mu.Lock()
	cb := d.onPlayback
	d.mu.Unlock()
	if cb == nil {
		return nil, 0
	}
	out := make([]byte, nBytes)
	n := cb(out)
	return out, n
}

func (d *fakeAudioDevice) Stop() error {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.stopPlayback)
	}
	d.mu.Unlock()
	return nil
}

func (d *fakeAudioDevice) Close() error {
	_ = d.Stop()
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

func TestRechunkerExact320ByteFrames(t *testing.T) {
	r := NewRechunker()
	var frames [][]byte
	emit := func(f []byte) {
		frames = append(frames, f)
	}

	// 80 samples = 160 bytes (WASAPI 10 ms callback) twice -> 1 exact 320-byte frame.
	chunk80 := bytes.Repeat([]byte{0x11, 0x22}, 80)
	r.Push(chunk80, emit)
	if len(frames) != 0 || r.Buffered() != 160 {
		t.Fatalf("after first 80-sample chunk: frames=%d buffered=%d", len(frames), r.Buffered())
	}
	r.Push(chunk80, emit)
	if len(frames) != 1 || len(frames[0]) != FrameBytes || r.Buffered() != 0 {
		t.Fatalf("after second 80-sample chunk: frames=%d buffered=%d", len(frames), r.Buffered())
	}

	// 320 samples = 640 bytes (WASAPI 40 ms callback) -> 2 exact 320-byte frames.
	chunk320 := bytes.Repeat([]byte{0x33, 0x44}, 320)
	r.Push(chunk320, emit)
	if len(frames) != 3 || len(frames[1]) != FrameBytes || len(frames[2]) != FrameBytes || r.Buffered() != 0 {
		t.Fatalf("after 320-sample chunk: frames=%d buffered=%d", len(frames), r.Buffered())
	}

	// Arbitrary unaligned push (500 bytes = 1 frame + 180 leftover).
	r.Push(bytes.Repeat([]byte{0x55}, 500), emit)
	if len(frames) != 4 || len(frames[3]) != FrameBytes || r.Buffered() != 180 {
		t.Fatalf("after 500-byte push: frames=%d buffered=%d", len(frames), r.Buffered())
	}
	r.Reset()
	if r.Buffered() != 0 {
		t.Fatalf("buffered after reset = %d, want 0", r.Buffered())
	}
}

func TestRingBufferBounded2sOverflowAndUnderrunClear(t *testing.T) {
	rb := NewRingBuffer(0)
	if rb.Cap() != MaxRingBytes {
		t.Fatalf("default ring cap = %d, want %d", rb.Cap(), MaxRingBytes)
	}
	// Write 3 seconds of sequential frames; oldest 1 second must be dropped.
	totalFrames := 150
	for i := 0; i < totalFrames; i++ {
		frame := bytes.Repeat([]byte{byte(i + 1)}, FrameBytes)
		rb.Write(frame)
	}
	if rb.Len() != MaxRingBytes {
		t.Fatalf("ring len = %d, want capped %d", rb.Len(), MaxRingBytes)
	}
	if rb.DroppedBytes() != uint64(50*FrameBytes) {
		t.Fatalf("dropped = %d, want %d", rb.DroppedBytes(), 50*FrameBytes)
	}
	out := make([]byte, FrameBytes)
	if n := rb.Read(out); n != FrameBytes || out[0] != 51 {
		t.Fatalf("first surviving frame = byte %d n=%d, want 51", out[0], n)
	}
	// Drain all remaining 99 frames, then read on empty must zero-fill out.
	for i := 0; i < 99; i++ {
		_ = rb.Read(out)
	}
	if n := rb.Read(out); n != 0 {
		t.Fatalf("empty read returned %d, want 0", n)
	}
	for _, b := range out {
		if b != 0 {
			t.Fatal("underrun output buffer was not zeroed")
		}
	}
}

func TestNormalizePinAndTLSPinning(t *testing.T) {
	raw := strings.Repeat("AB", 32)
	colonPin := "AB:AB:" + strings.Repeat("AB", 30)
	got, err := NormalizePin(colonPin)
	if err != nil || got != strings.ToLower(raw) {
		t.Fatalf("NormalizePin failed: got=%q err=%v", got, err)
	}
	if _, err := NormalizePin("short"); err == nil {
		t.Fatal("accepted short pin")
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	sum := sha256.Sum256(srv.Certificate().Raw)
	goodPin := hex.EncodeToString(sum[:])

	goodClient, err := buildMediaHTTPClient(true, "pin", goodPin)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := goodClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("pinned client rejected matching server cert: %v", err)
	}
	resp.Body.Close()

	badClient, err := buildMediaHTTPClient(true, "pin", strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := badClient.Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatal("pinned client accepted mismatched server cert")
	}
}

func TestClientHandshakeRechunkingAndResumeBothPaths(t *testing.T) {
	for _, path := range []string{
		"/api/browser-media/sess-1/ws",
		"/api/cellular-browser-media/sess-1/ws",
	} {
		t.Run(path, func(t *testing.T) {
			var connCount atomic.Int32
			var badFrame atomic.Bool
			var sawCookie atomic.Bool
			var sawOrigin atomic.Bool
			var sawEvidence atomic.Bool
			var sawResume atomic.Bool
			var uplinkCount atomic.Int32
			var mutedFrameSeen atomic.Bool

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path {
					http.NotFound(w, r)
					return
				}
				if cookie, err := r.Cookie("mdd_session"); err == nil && cookie.Value == "op-cookie-123" {
					sawCookie.Store(true)
				}
				if origin := r.Header.Get("Origin"); origin == "https://"+r.Host {
					sawOrigin.Store(true)
				}
				sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
				if err != nil {
					return
				}
				defer sock.CloseNow()

				epoch := uint64(connCount.Add(1))
				ctx := r.Context()
				kind, payload, err := sock.Read(ctx)
				if err != nil || kind != websocket.MessageText {
					return
				}
				var hello map[string]any
				if err := json.Unmarshal(payload, &hello); err != nil {
					return
				}
				claimType := "browser.media.claimed"
				purpose := "canary"
				if epoch > 1 {
					if hello["type"] != "browser.media.resume" || hello["resume_ticket"] != "resume-1" {
						return
					}
					sawResume.Store(true)
					claimType = "browser.media.resumed"
					purpose = "call"
				} else if hello["type"] != "browser.media.hello" || hello["session_id"] != "sess-1" || hello["ticket"] != "ticket-1" {
					return
				}
				_ = writeTestJSON(ctx, sock, map[string]any{
					"type": claimType, "version": 1, "challenge": "chal-1",
					"resume_ticket": "resume-1", "connection_epoch": epoch,
				})
				_ = writeTestJSON(ctx, sock, map[string]any{
					"type": "browser.media.started", "version": 1, "purpose": purpose,
				})

				// Send 2 downlink frames of 320 bytes.
				downFrame := bytes.Repeat([]byte{0x2a, 0x01}, FrameSamples)
				_ = sock.Write(ctx, websocket.MessageBinary, downFrame)
				_ = sock.Write(ctx, websocket.MessageBinary, downFrame)

				readySent := false
				for {
					kind, data, err := sock.Read(ctx)
					if err != nil {
						return
					}
					if kind == websocket.MessageBinary {
						if len(data) != FrameBytes {
							badFrame.Store(true)
							return
						}
						uplinkCount.Add(1)
						allZero := true
						for _, b := range data {
							if b != 0 {
								allZero = false
								break
							}
						}
						if allZero {
							mutedFrameSeen.Store(true)
						}
						if epoch == 1 && uplinkCount.Load() == 4 {
							// Simulate transient drop after becoming active so client exercises resume.
							_ = sock.Close(websocket.StatusGoingAway, "transient")
							return
						}
						continue
					}
					var ev map[string]any
					if json.Unmarshal(data, &ev) == nil && ev["type"] == "browser.media.evidence" {
						sawEvidence.Store(true)
						if !readySent {
							readySent = true
							_ = writeTestJSON(ctx, sock, map[string]any{"type": "browser.media.status", "version": 1, "ready": true})
							_ = writeTestJSON(ctx, sock, map[string]any{"type": "browser.media.ready", "version": 1})
						}
					}
				}
			}))
			defer srv.Close()

			sum := sha256.Sum256(srv.Certificate().Raw)
			pin := hex.EncodeToString(sum[:])
			dev := newFakeAudioDevice()

			var mu sync.Mutex
			var events []EventKind
			reconnectedCh := make(chan struct{}, 4)
			client, err := NewClient(Config{
				BaseURL:          srv.URL,
				WSPath:           path,
				SessionID:        "sess-1",
				Ticket:           "ticket-1",
				SessionCookie:    "op-cookie-123",
				TLSMode:          "pin",
				TLSPin:           pin,
				Device:           dev,
				EvidenceInterval: 50 * time.Millisecond,
				ReadyTimeout:     3 * time.Second,
				OnEvent: func(ev Event) {
					mu.Lock()
					events = append(events, ev.Kind)
					mu.Unlock()
					if ev.Kind == EventReconnected {
						select {
						case reconnectedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := client.Start(ctx); err != nil {
				t.Fatalf("client.Start failed: %v", err)
			}
			client.MarkActive()

			// Feed 80-sample (160B) and 320-sample (640B) chunks -> must produce exact 320B WS frames.
			signal80 := bytes.Repeat([]byte{0x10, 0x05}, 80)
			signal320 := bytes.Repeat([]byte{0x20, 0x06}, 320)
			dev.pushCapture(signal80)
			dev.pushCapture(signal80)  // 1 frame
			dev.pushCapture(signal320) // +2 frames = 3 frames
			client.SetMuted(true)
			dev.pushCapture(signal80)
			dev.pushCapture(signal80) // 4th frame (zero silence) -> triggers server transient close + resume!

			// Wait deterministically for resume handshake and browser.media.started on resumed epoch.
			select {
			case <-reconnectedCh:
			case <-time.After(3 * time.Second):
				t.Fatal("client did not complete browser.media.resume after transient drop")
			}
			if !sawResume.Load() {
				t.Fatal("server did not observe browser.media.resume")
			}

			// Push one more frame on resumed connection and poll up to 2s for delivery.
			client.SetMuted(false)
			dev.pushCapture(signal320)
			uplinkDeadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(uplinkDeadline) && uplinkCount.Load() < 5 {
				time.Sleep(10 * time.Millisecond)
			}

			if badFrame.Load() {
				t.Fatal("server received non-320-byte WebSocket binary frame")
			}
			if !sawCookie.Load() || !sawOrigin.Load() || !sawEvidence.Load() || !mutedFrameSeen.Load() {
				t.Fatalf("missing contract flags: cookie=%t origin=%t evidence=%t muted=%t",
					sawCookie.Load(), sawOrigin.Load(), sawEvidence.Load(), mutedFrameSeen.Load())
			}
			if uplinkCount.Load() < 5 {
				t.Fatalf("expected >=5 uplink frames, got %d", uplinkCount.Load())
			}
			stats := client.Stats()
			if stats.CaptureCallbacks == 0 || stats.PlaybackCallbacks == 0 {
				t.Fatalf("unexpected stats: %+v", stats)
			}
		})
	}
}

func writeTestJSON(ctx context.Context, sock *websocket.Conn, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return sock.Write(ctx, websocket.MessageText, payload)
}

type failingStartAudioDevice struct {
	closed atomic.Bool
}

func (d *failingStartAudioDevice) Start(func([]byte), func([]byte) int) error {
	return errors.New("no audio hardware")
}

func (d *failingStartAudioDevice) Stop() error { return nil }

func (d *failingStartAudioDevice) Close() error {
	d.closed.Store(true)
	return nil
}

func TestClientStartDeviceFailureClosesDoneChannel(t *testing.T) {
	dev := &failingStartAudioDevice{}
	client, err := NewClient(Config{
		BaseURL:   "http://127.0.0.1:8080",
		WSPath:    "/api/browser-media/sess-fail/ws",
		SessionID: "sess-fail",
		Ticket:    "ticket-fail",
		Device:    dev,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(t.Context()); err == nil {
		t.Fatal("expected Start to fail when AudioDevice.Start fails")
	}
	select {
	case <-client.Done():
	case <-time.After(time.Second):
		t.Fatal("Done() remained open after early Start failure")
	}
	if !dev.closed.Load() {
		t.Fatal("expected device Close() on early Start failure")
	}
}

func TestClientSecondTransientDropAfterResumeWindowResumes(t *testing.T) {
	var connCount atomic.Int32
	var resumedEpochs []uint64
	var epochsMu sync.Mutex
	var activeSocksMu sync.Mutex
	activeSocks := map[uint64]*websocket.Conn{}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		epoch := uint64(connCount.Add(1))
		activeSocksMu.Lock()
		activeSocks[epoch] = sock
		activeSocksMu.Unlock()
		defer func() {
			activeSocksMu.Lock()
			delete(activeSocks, epoch)
			activeSocksMu.Unlock()
			sock.CloseNow()
		}()

		ctx := r.Context()
		_, payload, err := sock.Read(ctx)
		if err != nil {
			return
		}
		var hello map[string]any
		if err := json.Unmarshal(payload, &hello); err != nil {
			return
		}
		claimType := "browser.media.claimed"
		purpose := "canary"
		if epoch > 1 {
			if hello["type"] != "browser.media.resume" || hello["resume_ticket"] != "resume-ticket" {
				return
			}
			epochsMu.Lock()
			resumedEpochs = append(resumedEpochs, epoch)
			epochsMu.Unlock()
			claimType = "browser.media.resumed"
			purpose = "call"
		}
		_ = writeTestJSON(ctx, sock, map[string]any{
			"type": claimType, "version": 1, "challenge": "chal",
			"resume_ticket": "resume-ticket", "connection_epoch": epoch,
		})
		_ = writeTestJSON(ctx, sock, map[string]any{
			"type": "browser.media.started", "version": 1, "purpose": purpose,
		})
		readySent := false
		for {
			_, data, err := sock.Read(ctx)
			if err != nil {
				return
			}
			var ev map[string]any
			if json.Unmarshal(data, &ev) == nil && ev["type"] == "browser.media.evidence" && !readySent {
				readySent = true
				_ = writeTestJSON(ctx, sock, map[string]any{"type": "browser.media.ready", "version": 1})
			}
		}
	}))
	defer srv.Close()

	sum := sha256.Sum256(srv.Certificate().Raw)
	pin := hex.EncodeToString(sum[:])
	dev := newFakeAudioDevice()
	reconnectedCh := make(chan struct{}, 8)

	client, err := NewClient(Config{
		BaseURL:          srv.URL,
		WSPath:           "/api/browser-media/sess-multi/ws",
		SessionID:        "sess-multi",
		Ticket:           "ticket-multi",
		TLSMode:          "pin",
		TLSPin:           pin,
		Device:           dev,
		EvidenceInterval: 25 * time.Millisecond,
		ReadyTimeout:     3 * time.Second,
		ReconnectWindow:  250 * time.Millisecond,
		ReconnectDelay:   25 * time.Millisecond,
		OnEvent: func(ev Event) {
			if ev.Kind == EventReconnected {
				select {
				case reconnectedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	client.MarkActive()

	dropEpoch := func(ep uint64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			activeSocksMu.Lock()
			sock := activeSocks[ep]
			activeSocksMu.Unlock()
			if sock != nil {
				_ = sock.Close(websocket.StatusGoingAway, "transient drop")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("epoch %d socket not active", ep)
	}

	// First transient drop -> resumes onto epoch 2.
	dropEpoch(1)
	select {
	case <-reconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("first transient drop did not resume")
	}

	// Sleep LONGER than ReconnectWindow (250 ms) after resume succeeded.
	// Because reconnectDeadline was reset on resume, a second transient drop
	// must get a fresh 250 ms resume window instead of failing immediately.
	time.Sleep(350 * time.Millisecond)

	dropEpoch(2)
	select {
	case <-reconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("second transient drop after ReconnectWindow failed to resume (stale reconnectDeadline)")
	}

	epochsMu.Lock()
	gotEpochs := append([]uint64(nil), resumedEpochs...)
	epochsMu.Unlock()
	if len(gotEpochs) != 2 || gotEpochs[0] != 2 || gotEpochs[1] != 3 {
		t.Fatalf("expected resume epochs [2 3], got %v", gotEpochs)
	}
}

func TestClientUplinkZeroAllocAndNoSlotOverwriteUnderBackpressure(t *testing.T) {
	dev := newFakeAudioDevice()
	client, err := NewClient(Config{
		BaseURL:        "http://127.0.0.1:8080",
		WSPath:         "/api/browser-media/sess-slot/ws",
		SessionID:      "sess-slot",
		Ticket:         "ticket-slot",
		Device:         dev,
		BufferDuration: 320 * time.Millisecond, // 16-frame uplink queue
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if cap(client.uplinkPool) < cap(client.uplink)+2 {
		t.Fatalf("uplinkPool cap = %d, want >= %d", cap(client.uplinkPool), cap(client.uplink)+2)
	}

	client.started.Store(true)

	// 1. Fill c.uplink completely with uniquely tagged frames, then push 200 more frames
	//    under backpressure. None of the queued frames in c.uplink may be overwritten.
	uplinkCap := cap(client.uplink)
	if uplinkCap < 16 {
		t.Fatalf("unexpected uplink cap %d", uplinkCap)
	}
	for i := 0; i < uplinkCap; i++ {
		frame := bytes.Repeat([]byte{byte(i + 1)}, FrameBytes)
		client.handleCapture(frame)
	}
	if len(client.uplink) != uplinkCap {
		t.Fatalf("uplink len = %d, want full %d", len(client.uplink), uplinkCap)
	}

	overflowFrame := bytes.Repeat([]byte{0xee}, FrameBytes)
	for i := 0; i < 200; i++ {
		client.handleCapture(overflowFrame)
	}

	for i := 0; i < uplinkCap; i++ {
		got := <-client.uplink
		want := bytes.Repeat([]byte{byte(i + 1)}, FrameBytes)
		if !bytes.Equal(got, want) {
			t.Fatalf("queued frame %d corrupted under backpressure: got[0]=0x%02x want[0]=0x%02x", i, got[0], want[0])
		}
		client.releaseUplinkSlot(got)
	}

	// 2. Steady-state unmuted handleCapture (with consumer returning slots) must allocate 0.
	pcmChunk := bytes.Repeat([]byte{0x2a}, FrameBytes)
	allocsUnmuted := testing.AllocsPerRun(100, func() {
		client.handleCapture(pcmChunk)
		frame := <-client.uplink
		client.releaseUplinkSlot(frame)
	})
	if allocsUnmuted != 0 {
		t.Fatalf("unmuted handleCapture allocated %.2f times per run, want 0", allocsUnmuted)
	}

	// 3. Steady-state muted handleCapture must allocate 0 and emit immutable all-zero silenceFrame.
	client.SetMuted(true)
	allocsMuted := testing.AllocsPerRun(100, func() {
		client.handleCapture(pcmChunk)
		frame := <-client.uplink
		if len(frame) != FrameBytes {
			t.Fatalf("muted frame len = %d, want %d", len(frame), FrameBytes)
		}
		for idx, b := range frame {
			if b != 0 {
				t.Fatalf("muted frame byte %d = 0x%02x, want 0", idx, b)
			}
		}
		client.releaseUplinkSlot(frame)
	})
	if allocsMuted != 0 {
		t.Fatalf("muted handleCapture allocated %.2f times per run, want 0", allocsMuted)
	}
	for idx, b := range silenceFrame {
		if b != 0 {
			t.Fatalf("silenceFrame mutated at byte %d: 0x%02x", idx, b)
		}
	}
}

func TestClientReadyTimeoutReportsSilentMicrophoneDiagnostic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		defer sock.CloseNow()
		ctx := r.Context()
		kind, payload, err := sock.Read(ctx)
		if err != nil || kind != websocket.MessageText {
			return
		}
		var hello map[string]any
		if json.Unmarshal(payload, &hello) != nil {
			return
		}
		_ = writeTestJSON(ctx, sock, map[string]any{
			"type": "browser.media.claimed", "version": 1, "challenge": "chal-silent",
			"resume_ticket": "resume-silent", "connection_epoch": 1,
		})
		_ = writeTestJSON(ctx, sock, map[string]any{
			"type": "browser.media.started", "version": 1, "purpose": "canary",
		})
		for {
			kind, data, err := sock.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageBinary {
				_ = sock.Write(ctx, websocket.MessageBinary, data)
			}
		}
	}))
	defer srv.Close()

	dev := newFakeAudioDevice()
	client, err := NewClient(Config{
		BaseURL:          srv.URL,
		WSPath:           "/api/cellular-browser-media/sess-silent/ws",
		SessionID:        "sess-silent",
		Ticket:           "ticket-silent",
		Device:           dev,
		EvidenceInterval: 40 * time.Millisecond,
		ReadyTimeout:     180 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	stopCapture := make(chan struct{})
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		zeros := make([]byte, FrameBytes)
		for {
			select {
			case <-stopCapture:
				return
			case <-ticker.C:
				dev.pushCapture(zeros)
			}
		}
	}()
	defer close(stopCapture)

	err = client.Start(context.Background())
	if err == nil {
		t.Fatal("expected ready timeout when only silent zero frames are captured")
	}
	if !errors.Is(err, ErrReadyTimeout) {
		t.Fatalf("expected ErrReadyTimeout, got: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "no bidirectional audio evidence before ready timeout") {
		t.Fatalf("unexpected timeout error: %q", msg)
	}
	if !strings.Contains(msg, "uplink_signal=0") || !strings.Contains(msg, "input_peak=0") {
		t.Fatalf("ready timeout error lacks silent-microphone telemetry: %q", msg)
	}
}

type noCallbackAudioDevice struct{}

func (noCallbackAudioDevice) Start(func([]byte), func([]byte) int) error { return nil }
func (noCallbackAudioDevice) Stop() error                                { return nil }
func (noCallbackAudioDevice) Close() error                               { return nil }

func TestClientPreReadyHandshakeFailureDoesNotMatchErrReadyTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		BaseURL:      srv.URL,
		WSPath:       "/api/cellular-browser-media/sess-reject/ws",
		SessionID:    "sess-reject",
		Ticket:       "ticket-reject",
		Device:       noCallbackAudioDevice{},
		ReadyTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	err = client.Start(context.Background())
	if err == nil {
		t.Fatal("expected handshake failure error")
	}
	if errors.Is(err, ErrReadyTimeout) {
		t.Fatalf("pre-ready handshake rejection must not match ErrReadyTimeout: %v", err)
	}
	if !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("expected HTTP 403 handshake failure, got: %v", err)
	}
	stats := client.Stats()
	if stats.CaptureCallbacks != 0 || stats.PlaybackCallbacks != 0 {
		t.Fatalf("expected zero callbacks on noCallbackAudioDevice, got %+v", stats)
	}
}
