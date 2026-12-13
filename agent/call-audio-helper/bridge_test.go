package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNormalizePin(t *testing.T) {
	plain := strings.Repeat("ab", 32)
	colon := strings.TrimSuffix(strings.Repeat("AB:", 32), ":")
	for _, input := range []string{plain, colon} {
		value, err := normalizePin(input)
		if err != nil || value != plain {
			t.Fatalf("normalizePin(%q) = %q, %v", input, value, err)
		}
	}
	if _, err := normalizePin("insecure"); err == nil {
		t.Fatal("invalid pin was accepted")
	}
}

func TestPCMBufferBoundsLatencyAndPadsSilence(t *testing.T) {
	buffer := newPCMBuffer()
	input := bytes.Repeat([]byte{0x5a}, 8000*2*3)
	buffer.append(input)
	if buffer.len() != 8000*2*2 {
		t.Fatalf("buffer retained %d bytes", buffer.len())
	}
	retained := buffer.len()
	output := bytes.Repeat([]byte{0xff}, retained+16)
	buffer.read(output)
	if !bytes.Equal(output[:retained], bytes.Repeat([]byte{0x5a}, retained)) {
		t.Fatal("buffer did not preserve the newest audio")
	}
	if !bytes.Equal(output[retained:], make([]byte, 16)) {
		t.Fatal("short read was not padded with silence")
	}
	if buffer.len() != 0 {
		t.Fatalf("buffer len after full drain = %d, want 0", buffer.len())
	}
}

func TestPCMBufferWrapAroundAndOverflow(t *testing.T) {
	buffer := newPCMBuffer()
	if buffer.capacity != pcmBufferCapacity {
		t.Fatalf("capacity = %d, want %d", buffer.capacity, pcmBufferCapacity)
	}

	// Fill 3/4 of capacity, then read 1/2 so head sits in the middle of the ring.
	chunkA := make([]byte, 24000)
	for i := range chunkA {
		chunkA[i] = byte((i + 1) & 0xff)
	}
	buffer.append(chunkA)

	out1 := make([]byte, 16000)
	if n := buffer.read(out1); n != 16000 {
		t.Fatalf("read1 = %d, want 16000", n)
	}
	if !bytes.Equal(out1, chunkA[:16000]) {
		t.Fatal("first read did not match prefix")
	}
	// Remaining in buffer: chunkA[16000:] (8000 bytes), head = 16000, tail = 24000.

	// Append 16000 bytes -> wraps tail around end (24000 -> 32000 -> 8000), total = 24000.
	chunkB := make([]byte, 16000)
	for i := range chunkB {
		chunkB[i] = byte((i*3 + 7) & 0xff)
	}
	buffer.append(chunkB)
	if buffer.len() != 24000 {
		t.Fatalf("len after wrap append = %d, want 24000", buffer.len())
	}

	// Append another 16000 bytes -> overflows by 8000 bytes, dropping all remaining chunkA[16000:].
	chunkC := make([]byte, 16000)
	for i := range chunkC {
		chunkC[i] = byte((i*5 + 11) & 0xff)
	}
	buffer.append(chunkC)
	if buffer.len() != pcmBufferCapacity {
		t.Fatalf("len after overflow append = %d, want %d", buffer.len(), pcmBufferCapacity)
	}

	out2 := make([]byte, pcmBufferCapacity)
	if n := buffer.read(out2); n != pcmBufferCapacity {
		t.Fatalf("read2 = %d, want %d", n, pcmBufferCapacity)
	}
	want2 := append(append([]byte(nil), chunkB...), chunkC...)
	if !bytes.Equal(out2, want2) {
		t.Fatal("wrap-around + overflow read did not preserve newest contiguous FIFO bytes")
	}
	if buffer.len() != 0 {
		t.Fatalf("len after drain = %d, want 0", buffer.len())
	}
}

func TestModemUACPeriodRemainsFortyMilliseconds(t *testing.T) {
	if helperVersion != 4 {
		t.Fatalf("helper version=%d, want 4 for the 40 ms stream contract", helperVersion)
	}
	if modemUACPeriodFrames != 320 {
		t.Fatalf("modem UAC period=%d frames, want 320", modemUACPeriodFrames)
	}
}

func TestTelemetrySnapshotSchemaAndMonotonicValues(t *testing.T) {
	var captureCallbacks, playbackCallbacks, captureBytes, playbackBytes atomic.Uint64
	captureCallbacks.Store(2)
	playbackCallbacks.Store(3)
	captureBytes.Store(640)
	playbackBytes.Store(960)
	first := telemetrySnapshot(
		&captureCallbacks, &playbackCallbacks, &captureBytes, &playbackBytes)
	captureCallbacks.Add(1)
	playbackCallbacks.Add(1)
	captureBytes.Add(320)
	playbackBytes.Add(320)
	second := telemetrySnapshot(
		&captureCallbacks, &playbackCallbacks, &captureBytes, &playbackBytes)
	if first.Type != "audio.telemetry" || second.Type != "audio.telemetry" {
		t.Fatalf("unexpected telemetry type: %#v %#v", first, second)
	}
	if second.CaptureCallbacks <= first.CaptureCallbacks ||
		second.PlaybackCallbacks <= first.PlaybackCallbacks ||
		second.CaptureBytes <= first.CaptureBytes ||
		second.PlaybackBytes <= first.PlaybackBytes {
		t.Fatalf("telemetry did not grow monotonically: %#v -> %#v", first, second)
	}
	payload, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"type", "capture_callbacks", "playback_callbacks",
		"capture_bytes", "playback_bytes"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("missing telemetry field %q in %s", key, payload)
		}
	}
}

func TestPCMBufferZeroAllocAppendRead(t *testing.T) {
	buffer := newPCMBuffer()
	chunk := bytes.Repeat([]byte{0x3c}, 640)
	out := make([]byte, 640)
	// Seed 24KB so append+read continuously crosses the ring wrap-around boundary.
	for i := 0; i < 38; i++ {
		buffer.append(chunk)
	}
	allocs := testing.AllocsPerRun(200, func() {
		buffer.append(chunk)
		if n := buffer.read(out); n != len(chunk) {
			t.Fatalf("read = %d, want %d", n, len(chunk))
		}
	})
	if allocs != 0 {
		t.Fatalf("pcmBuffer append+read allocated %.2f times per run, want 0", allocs)
	}
}

func BenchmarkPCMBufferAppendRead(b *testing.B) {
	buffer := newPCMBuffer()
	chunk := bytes.Repeat([]byte{0x2b}, 640)
	out := make([]byte, 640)
	// Seed half full so every append/read exercises non-empty state and wrap-around.
	for i := 0; i < 25; i++ {
		buffer.append(chunk)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buffer.append(chunk)
		_ = buffer.read(out)
	}
}
