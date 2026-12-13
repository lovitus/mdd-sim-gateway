package desktopmedia

import (
	"bytes"
	"sync"
	"testing"
)

func TestRechunkerZeroAllocSteadyState(t *testing.T) {
	r := NewRechunker()
	chunk160 := bytes.Repeat([]byte{0x11, 0x22}, 80)
	chunk640 := bytes.Repeat([]byte{0x33, 0x44}, 320)
	chunk500 := bytes.Repeat([]byte{0x55}, 500)

	var sink byte
	emit := func(frame []byte) {
		if len(frame) != FrameBytes {
			t.Fatalf("emitted frame len = %d, want %d", len(frame), FrameBytes)
		}
		sink ^= frame[0]
	}

	// Warm up any lazy state (none expected) and verify zero allocations across aligned and unaligned pushes.
	r.Push(chunk640, emit)
	allocs := testing.AllocsPerRun(100, func() {
		r.Push(chunk160, emit)
		r.Push(chunk160, emit)
		r.Push(chunk640, emit)
		r.Push(chunk500, emit)
	})
	_ = sink
	if allocs != 0 {
		t.Fatalf("Rechunker.Push allocated %.2f times per run, want 0", allocs)
	}
}

func TestRechunkerRingWrapAndContentIntegrity(t *testing.T) {
	r := NewRechunker()

	// Build a deterministic stream > initial ring buffer capacity and push in irregular chunks.
	totalBytes := FrameBytes*35 + 117
	input := make([]byte, totalBytes)
	for i := range input {
		input[i] = byte((i*31 + 7) & 0xff)
	}

	var reconstructed []byte
	emit := func(frame []byte) {
		if len(frame) != FrameBytes {
			t.Fatalf("emitted frame len = %d, want %d", len(frame), FrameBytes)
		}
		reconstructed = append(reconstructed, frame...)
	}

	// Push irregular chunk sizes: 100, 160, 500, 640, 3200 (larger than initial cap), 77...
	sizes := []int{100, 160, 500, 640, 3200, 77, 320, 999}
	offset := 0
	for i := 0; offset < len(input); i++ {
		n := sizes[i%len(sizes)]
		if offset+n > len(input) {
			n = len(input) - offset
		}
		r.Push(input[offset:offset+n], emit)
		offset += n
	}

	expectedFrames := totalBytes / FrameBytes
	expectedEmitted := expectedFrames * FrameBytes
	if len(reconstructed) != expectedEmitted {
		t.Fatalf("reconstructed %d bytes, want %d", len(reconstructed), expectedEmitted)
	}
	if !bytes.Equal(reconstructed, input[:expectedEmitted]) {
		t.Fatal("reconstructed PCM bytes diverged from FIFO input across wrap-around/growth")
	}
	if got := r.Buffered(); got != totalBytes-expectedEmitted {
		t.Fatalf("Buffered() = %d, want %d", got, totalBytes-expectedEmitted)
	}

	// Verify Reset clears leftover bytes without corrupting subsequent pushes.
	r.Reset()
	if r.Buffered() != 0 {
		t.Fatalf("Buffered() after Reset = %d, want 0", r.Buffered())
	}
	reconstructed = reconstructed[:0]
	frame := bytes.Repeat([]byte{0xa5}, FrameBytes)
	r.Push(frame, emit)
	if !bytes.Equal(reconstructed, frame) {
		t.Fatal("post-Reset Push did not emit exact frame")
	}
}

func TestRechunkerConcurrentPushAndBuffered(t *testing.T) {
	r := NewRechunker()
	chunk := bytes.Repeat([]byte{0x42}, FrameBytes)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				r.Push(chunk[:160], func(f []byte) {
					if len(f) != FrameBytes {
						t.Errorf("unexpected frame len %d", len(f))
					}
					_ = r.Buffered()
				})
			}
		}()
	}
	wg.Wait()
}

func BenchmarkRechunkerPush(b *testing.B) {
	r := NewRechunker()
	chunk := bytes.Repeat([]byte{0x1a, 0x2b}, 320) // 640 bytes = 2 exact 320-byte frames
	var sink byte
	emit := func(frame []byte) {
		sink ^= frame[0]
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Push(chunk, emit)
	}
	_ = sink
}
