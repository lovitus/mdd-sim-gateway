package desktopmedia

import (
	"sync"
	"time"
)

const (
	// SampleRate is the fixed 8 kHz PCM rate required by Core's browser media relays.
	SampleRate = 8000
	// Channels is mono (1 channel).
	Channels = 1
	// BytesPerSample is 16-bit signed little-endian PCM (2 bytes).
	BytesPerSample = 2
	// FrameSamples is 20 ms at 8 kHz (160 samples).
	FrameSamples = 160
	// FrameBytes is the exact byte length of every WebSocket binary PCM frame (320 bytes).
	FrameBytes = FrameSamples * Channels * BytesPerSample
	// DefaultRingDuration bounds downlink audio latency to 2 seconds.
	DefaultRingDuration = 2 * time.Second
	// MaxRingBytes is 2 seconds of 8 kHz mono S16LE audio (32,000 bytes = 100 frames).
	MaxRingBytes = SampleRate * Channels * BytesPerSample * 2
)

// AudioStats mirrors the evidence counters sent in browser.media.evidence plus
// read-only uplink/downlink signal observations used for timeout diagnostics.
type AudioStats struct {
	CaptureCallbacks     uint64 `json:"capture_callbacks"`
	PlaybackCallbacks    uint64 `json:"playback_callbacks"`
	PlayedFrames         uint64 `json:"played_frames"`
	UplinkFrames         uint64 `json:"uplink_frames,omitempty"`
	UplinkSignalFrames   uint64 `json:"uplink_signal_frames,omitempty"`
	DownlinkFrames       uint64 `json:"downlink_frames,omitempty"`
	DownlinkSignalFrames uint64 `json:"downlink_signal_frames,omitempty"`
	InputPeak            uint32 `json:"input_peak,omitempty"`
	OutputPeak           uint32 `json:"output_peak,omitempty"`
}

// AudioDevice abstracts a full-duplex 8 kHz mono S16LE audio endpoint.
// Implementations (such as WASAPI via malgo in M2 or fake devices in tests)
// may deliver arbitrary capture buffer sizes (e.g., 80-sample / 160-byte or
// 320-sample / 640-byte callbacks); desktopmedia re-chunks capture through a
// 320-byte FIFO before sending WebSocket frames.
type AudioDevice interface {
	Start(onCapture func(pcm []byte), onPlayback func(out []byte) int) error
	Stop() error
	Close() error
}

// Rechunker is a deterministic FIFO that accumulates arbitrary-sized capture
// buffers and emits exact 320-byte (160-sample @ 8 kHz S16LE mono) frames.
// Non-320-byte frames are never emitted.
//
// The frame slice passed to emit is backed by an internal scratch buffer valid
// only for the duration of the emit call; callers that retain frames
// asynchronously must copy them.
type Rechunker struct {
	emitMu   sync.Mutex
	mu       sync.Mutex
	buf      []byte
	head     int
	count    int
	frameBuf [FrameBytes]byte
}

// NewRechunker constructs a capture FIFO pre-sized for low-churn frame extraction.
func NewRechunker() *Rechunker {
	return &Rechunker{buf: make([]byte, FrameBytes*8)}
}

// Push appends pcm bytes and emits zero or more exact 320-byte frames via emit.
func (r *Rechunker) Push(pcm []byte, emit func(frame []byte)) {
	if len(pcm) == 0 || emit == nil {
		return
	}
	r.emitMu.Lock()
	defer r.emitMu.Unlock()

	r.mu.Lock()
	if len(r.buf) == 0 {
		r.buf = make([]byte, FrameBytes*8)
	}
	if len(pcm) > len(r.buf)-r.count {
		needed := r.count + len(pcm)
		newCap := len(r.buf) * 2
		for newCap < needed {
			newCap *= 2
		}
		newBuf := make([]byte, newCap)
		if r.count > 0 {
			first := min(r.count, len(r.buf)-r.head)
			copy(newBuf, r.buf[r.head:r.head+first])
			if first < r.count {
				copy(newBuf[first:], r.buf[:r.count-first])
			}
		}
		r.buf = newBuf
		r.head = 0
	}
	capacity := len(r.buf)
	tail := (r.head + r.count) % capacity
	first := min(len(pcm), capacity-tail)
	copy(r.buf[tail:], pcm[:first])
	if first < len(pcm) {
		copy(r.buf, pcm[first:])
	}
	r.count += len(pcm)
	r.mu.Unlock()

	for {
		r.mu.Lock()
		if r.count < FrameBytes {
			r.mu.Unlock()
			return
		}
		capBuf := len(r.buf)
		first := min(FrameBytes, capBuf-r.head)
		copy(r.frameBuf[:first], r.buf[r.head:r.head+first])
		if first < FrameBytes {
			copy(r.frameBuf[first:], r.buf[:FrameBytes-first])
		}
		r.head = (r.head + FrameBytes) % capBuf
		r.count -= FrameBytes
		r.mu.Unlock()

		emit(r.frameBuf[:])
	}
}

// Buffered returns the number of leftover bytes waiting for a full 320-byte frame.
func (r *Rechunker) Buffered() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// Reset discards any buffered partial frame.
func (r *Rechunker) Reset() {
	r.mu.Lock()
	r.head = 0
	r.count = 0
	r.mu.Unlock()
}

// RingBuffer is a thread-safe bounded circular jitter buffer for downlink PCM.
// When incoming data exceeds capacity, oldest bytes are dropped so playback
// latency never grows unbounded.
type RingBuffer struct {
	mu      sync.Mutex
	buf     []byte
	head    int
	count   int
	dropped uint64
}

// NewRingBuffer constructs a bounded downlink ring buffer. If capacityBytes <= 0,
// MaxRingBytes (2 seconds @ 8 kHz S16LE mono) is used.
func NewRingBuffer(capacityBytes int) *RingBuffer {
	if capacityBytes <= 0 {
		capacityBytes = MaxRingBytes
	}
	if capacityBytes < FrameBytes {
		capacityBytes = FrameBytes
	}
	return &RingBuffer{buf: make([]byte, capacityBytes)}
}

// Write appends pcm into the circular ring buffer, overwriting the oldest bytes
// when capacity would be exceeded.
func (rb *RingBuffer) Write(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	rb.mu.Lock()
	defer rb.mu.Unlock()
	capacity := len(rb.buf)
	if len(pcm) >= capacity {
		rb.dropped += uint64(rb.count + len(pcm) - capacity)
		copy(rb.buf, pcm[len(pcm)-capacity:])
		rb.head = 0
		rb.count = capacity
		return
	}
	if overflow := rb.count + len(pcm) - capacity; overflow > 0 {
		rb.head = (rb.head + overflow) % capacity
		rb.count -= overflow
		rb.dropped += uint64(overflow)
	}
	tail := (rb.head + rb.count) % capacity
	first := min(len(pcm), capacity-tail)
	copy(rb.buf[tail:], pcm[:first])
	if first < len(pcm) {
		copy(rb.buf, pcm[first:])
	}
	rb.count += len(pcm)
}

// Read fills dst with available buffered bytes, zero-padding any underrun tail,
// and returns the number of buffered audio bytes copied.
func (rb *RingBuffer) Read(dst []byte) int {
	clear(dst)
	if len(dst) == 0 {
		return 0
	}
	rb.mu.Lock()
	defer rb.mu.Unlock()
	if rb.count == 0 {
		return 0
	}
	capacity := len(rb.buf)
	n := min(len(dst), rb.count)
	first := min(n, capacity-rb.head)
	copy(dst[:first], rb.buf[rb.head:rb.head+first])
	if first < n {
		copy(dst[first:n], rb.buf[:n-first])
	}
	rb.head = (rb.head + n) % capacity
	rb.count -= n
	return n
}

// Len returns the number of buffered bytes currently available for playback.
func (rb *RingBuffer) Len() int {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.count
}

// Cap returns the maximum capacity of the ring buffer in bytes.
func (rb *RingBuffer) Cap() int {
	return len(rb.buf)
}

// DroppedBytes returns the cumulative number of oldest bytes discarded on overflow.
func (rb *RingBuffer) DroppedBytes() uint64 {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.dropped
}

// Reset clears the ring buffer.
func (rb *RingBuffer) Reset() {
	rb.mu.Lock()
	rb.head = 0
	rb.count = 0
	rb.mu.Unlock()
}
