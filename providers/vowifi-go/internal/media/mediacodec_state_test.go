// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"
	"unsafe"
)

type fakeMediaCodecSlot struct {
	kind       string
	bitrate    int32
	mode       int
	active     bool
	calls      int
	lastBudget time.Duration
	lastPtsUs  uint64
}

type fakeMediaCodecHarness struct {
	mu             sync.Mutex
	slots          map[unsafe.Pointer]*fakeMediaCodecSlot
	createdBits    []int32
	destroyed      int
	failBitrate    map[int32]bool
	transcodes     int
	coldNeedBudget time.Duration
	prefixHeader   bool
}

func newFakeMediaCodecHarness() *fakeMediaCodecHarness {
	return &fakeMediaCodecHarness{
		slots:       make(map[unsafe.Pointer]*fakeMediaCodecSlot),
		failBitrate: make(map[int32]bool),
	}
}

func (h *fakeMediaCodecHarness) ops(t *testing.T) amrNBCodecOps {
	t.Helper()
	return amrNBCodecOps{
		createEncoder: func(bitrate int32) unsafe.Pointer {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.createdBits = append(h.createdBits, bitrate)
			if h.failBitrate[bitrate] {
				return nil
			}
			mode := amrNBDefaultMode
			for idx, b := range amrNBModeBitrates {
				if b == bitrate {
					mode = idx
					break
				}
			}
			slot := &fakeMediaCodecSlot{kind: "enc", bitrate: bitrate, mode: mode, active: true}
			ptr := unsafe.Pointer(slot)
			h.slots[ptr] = slot
			return ptr
		},
		createDecoder: func() unsafe.Pointer {
			h.mu.Lock()
			defer h.mu.Unlock()
			slot := &fakeMediaCodecSlot{kind: "dec", active: true}
			ptr := unsafe.Pointer(slot)
			h.slots[ptr] = slot
			return ptr
		},
		destroyCodec: func(codec unsafe.Pointer) {
			h.mu.Lock()
			defer h.mu.Unlock()
			slot := h.slots[codec]
			if slot == nil || !slot.active {
				t.Errorf("destroyCodec called on unknown or already-destroyed handle %p", codec)
				return
			}
			slot.active = false
			h.destroyed++
		},
		transcode: func(codec unsafe.Pointer, in []byte, ptsUs uint64, budget time.Duration, out []byte) int {
			h.mu.Lock()
			slot := h.slots[codec]
			if slot == nil || !slot.active {
				h.mu.Unlock()
				t.Errorf("transcode called on inactive/destroyed handle %p", codec)
				return -1
			}
			kind := slot.kind
			mode := slot.mode
			slot.calls++
			callNum := slot.calls
			slot.lastBudget = budget
			slot.lastPtsUs = ptsUs
			needCold := h.coldNeedBudget
			withHdr := h.prefixHeader && callNum == 1
			h.transcodes++
			h.mu.Unlock()

			// Simulate Android Codec2 cold-start taking ~35ms on the first frame of any unprimed handle.
			if callNum == 1 && needCold > 0 && budget < needCold {
				return -7
			}

			if kind == "enc" {
				bits := amrNBFrameBits[mode]
				n := 1 + (bits+7)/8
				hdrLen := 0
				if withHdr {
					hdrLen = len(amrNBMagicHeader)
				}
				if len(out) < hdrLen+n {
					return -5
				}
				if withHdr {
					copy(out[:hdrLen], amrNBMagicHeader)
				}
				frame := out[hdrLen : hdrLen+n]
				frame[0] = byte(mode<<3 | 1<<2)
				for i := 1; i < n; i++ {
					frame[i] = byte(mode + i)
				}
				if padding := (n-1)*8 - bits; padding > 0 {
					frame[n-1] &= 0xff << padding
				}
				return hdrLen + n
			}
			if len(out) < PCMFrameBytes {
				return -5
			}
			copy(out[:PCMFrameBytes], nonSilentPCM(3000))
			return PCMFrameBytes
		},
	}
}

func makeAMRNBPayloadWithCMR(t *testing.T, frameType, cmr int) []byte {
	t.Helper()
	bits, ok := amrNBFrameBitCount(frameType)
	if !ok {
		t.Fatalf("unsupported frame type %d", frameType)
	}
	storage := make([]byte, 1+(bits+7)/8)
	storage[0] = byte(frameType<<3 | 1<<2)
	payload, err := packAMRNBFrame(storage)
	if err != nil {
		t.Fatal(err)
	}
	payload[0] = (payload[0] & 0x0f) | byte((cmr&0x0f)<<4)
	return payload
}

func TestAndroidAMRNBColdStartBudgetAndLazyEncoderReuse(t *testing.T) {
	h := newFakeMediaCodecHarness()
	h.coldNeedBudget = 35 * time.Millisecond
	h.prefixHeader = true

	codec, err := openAMRNBCodecWithOps(AMRNBConfig{
		ModeSet:      1<<0 | 1<<2 | 1<<7,
		ChangePeriod: 1,
	}, h.ops(t))
	if err != nil {
		t.Fatal(err)
	}

	sequence := []int{0, 2, 7, 2, 0, 7, 2}
	for step, wantMode := range sequence {
		if _, err := codec.DecodeRTP(makeAMRNBPayloadWithCMR(t, 0, wantMode)); err != nil {
			t.Fatalf("step %d DecodeRTP: %v", step, err)
		}
		pkt, err := codec.EncodePCM(nonSilentPCM(5000))
		if err != nil {
			t.Fatalf("step %d EncodePCM: %v", step, err)
		}
		_, _, gotType, err := unpackAMRNBFrame(pkt)
		if err != nil {
			t.Fatalf("step %d unpack: %v", step, err)
		}
		if gotType != wantMode {
			t.Fatalf("step %d encoded mode=%d, want %d", step, gotType, wantMode)
		}
	}

	h.mu.Lock()
	createdCount := len(h.createdBits)
	destroyedDuringRun := h.destroyed
	for _, slot := range h.slots {
		if slot.calls >= 2 && slot.lastBudget != mediaCodecSteadyWaitBudget {
			h.mu.Unlock()
			t.Fatalf("primed %s slot used budget %v after %d calls, want steady %v",
				slot.kind, slot.lastBudget, slot.calls, mediaCodecSteadyWaitBudget)
		}
	}
	h.mu.Unlock()
	if createdCount != 3 {
		t.Fatalf("createEncoder calls=%d (%v), want 3 distinct modes", createdCount, h.createdBits)
	}
	if destroyedDuringRun != 0 {
		t.Fatalf("destroyCodec called %d times during EncodePCM hot path, want 0", destroyedDuringRun)
	}

	codec.Close()
	codec.Close()

	h.mu.Lock()
	destroyedAfterClose := h.destroyed
	h.mu.Unlock()
	if destroyedAfterClose != 4 {
		t.Fatalf("destroyed handles=%d, want 4 (3 encoders + 1 decoder)", destroyedAfterClose)
	}
}

func TestAndroidAMRNBRetainsColdBudgetUntilFirstFrameSucceeds(t *testing.T) {
	var seenBudgets []time.Duration
	encHandle := byte(1)
	decHandle := byte(2)
	call := 0
	codec, err := openAMRNBCodecWithOps(AMRNBConfig{}, amrNBCodecOps{
		createEncoder: func(int32) unsafe.Pointer { return unsafe.Pointer(&encHandle) },
		createDecoder: func() unsafe.Pointer { return unsafe.Pointer(&decHandle) },
		destroyCodec:  func(unsafe.Pointer) {},
		transcode: func(_ unsafe.Pointer, _ []byte, _ uint64, budget time.Duration, out []byte) int {
			call++
			seenBudgets = append(seenBudgets, budget)
			if call == 1 {
				return -7 // Initial cold-start timeout leaves encoder unprimed.
			}
			bits := amrNBFrameBits[amrNBDefaultMode]
			n := 1 + (bits+7)/8
			out[0] = byte(amrNBDefaultMode<<3 | 1<<2)
			for i := 1; i < n; i++ {
				out[i] = 0
			}
			return n
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer codec.Close()

	if _, err := codec.EncodePCM(nonSilentPCM(4000)); err == nil {
		t.Fatal("expected first cold-start timeout to return error")
	}
	if _, err := codec.EncodePCM(nonSilentPCM(4000)); err != nil {
		t.Fatalf("second attempt failed: %v", err)
	}
	if _, err := codec.EncodePCM(nonSilentPCM(4000)); err != nil {
		t.Fatalf("third attempt failed: %v", err)
	}
	want := []time.Duration{mediaCodecColdWaitBudget, mediaCodecColdWaitBudget, mediaCodecSteadyWaitBudget}
	if len(seenBudgets) != len(want) {
		t.Fatalf("seenBudgets=%v, want %v", seenBudgets, want)
	}
	for i := range want {
		if seenBudgets[i] != want[i] {
			t.Fatalf("attempt %d budget=%v, want %v", i, seenBudgets[i], want[i])
		}
	}
}

func TestAndroidAMRNBLazyEncoderFailureFallsBack(t *testing.T) {
	h := newFakeMediaCodecHarness()
	h.failBitrate[amrNBModeBitrates[2]] = true
	codec, err := openAMRNBCodecWithOps(AMRNBConfig{
		ModeSet:      1<<0 | 1<<2,
		ChangePeriod: 1,
	}, h.ops(t))
	if err != nil {
		t.Fatal(err)
	}
	defer codec.Close()

	if _, err := codec.DecodeRTP(makeAMRNBPayloadWithCMR(t, 0, 2)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		pkt, err := codec.EncodePCM(nonSilentPCM(4000))
		if err != nil {
			t.Fatalf("frame %d EncodePCM: %v", i, err)
		}
		_, _, gotType, err := unpackAMRNBFrame(pkt)
		if err != nil {
			t.Fatal(err)
		}
		if gotType != 0 {
			t.Fatalf("frame %d mode=%d, want fallback to 0", i, gotType)
		}
	}
}

func TestAndroidAMRNBDecodeRTPAndCloseGuards(t *testing.T) {
	h := newFakeMediaCodecHarness()
	codec, err := openAMRNBCodecWithOps(AMRNBConfig{
		ModeSet:      1<<0 | 1<<7,
		ChangePeriod: 1,
	}, h.ops(t))
	if err != nil {
		t.Fatal(err)
	}

	pcm, err := codec.DecodeRTP(makeAMRNBPayloadWithCMR(t, 15, amrNBCMRNone))
	if err != nil {
		t.Fatalf("DecodeRTP(NO_DATA): %v", err)
	}
	if len(pcm) != PCMFrameBytes || !bytes.Equal(pcm, make([]byte, PCMFrameBytes)) {
		t.Fatalf("DecodeRTP(NO_DATA) returned non-zero or wrong-length PCM (%d bytes)", len(pcm))
	}
	if _, err := codec.DecodeRTP(makeAMRNBPayloadWithCMR(t, 2, 7)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("DecodeRTP(mode outside ModeSet) err=%v, want ErrInvalidPayload", err)
	}

	codec.Close()
	if _, err := codec.EncodePCM(nonSilentPCM(1000)); !errors.Is(err, ErrClosed) {
		t.Fatalf("EncodePCM after Close err=%v, want ErrClosed", err)
	}
	if _, err := codec.DecodeRTP(makeAMRNBPayloadWithCMR(t, 15, amrNBCMRNone)); !errors.Is(err, ErrClosed) {
		t.Fatalf("DecodeRTP after Close err=%v, want ErrClosed", err)
	}
}

func TestAndroidAMRNBConcurrentEncodeDecodeClose(t *testing.T) {
	h := newFakeMediaCodecHarness()
	codec, err := openAMRNBCodecWithOps(AMRNBConfig{
		ModeSet:      0xff,
		ChangePeriod: 1,
	}, h.ops(t))
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		pcm := nonSilentPCM(6000)
		for i := 0; i < 64; i++ {
			if _, err := codec.EncodePCM(pcm); err != nil {
				if errors.Is(err, ErrClosed) {
					return
				}
				t.Errorf("EncodePCM unexpected err: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 64; i++ {
			if _, err := codec.DecodeRTP(makeAMRNBPayloadWithCMR(t, 0, i%8)); err != nil {
				if errors.Is(err, ErrClosed) {
					return
				}
				t.Errorf("DecodeRTP unexpected err: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(time.Millisecond)
		codec.Close()
	}()
	wg.Wait()
}

func TestAndroidAMRWBColdStartBudgetAndMagicHeaderStrip(t *testing.T) {
	encHandle := byte(1)
	decHandle := byte(2)
	var budgets []time.Duration
	codec, err := openAMRWBCodecWithOps(AMRWBConfig{}, amrWBCodecOps{
		createEncoder: func(int32) unsafe.Pointer { return unsafe.Pointer(&encHandle) },
		createDecoder: func() unsafe.Pointer { return unsafe.Pointer(&decHandle) },
		destroyCodec:  func(unsafe.Pointer) {},
		transcode: func(ptr unsafe.Pointer, _ []byte, _ uint64, budget time.Duration, out []byte) int {
			budgets = append(budgets, budget)
			if ptr == unsafe.Pointer(&encHandle) {
				// Mode 8 AMR-WB is 61 bytes + 9-byte #!AMR-WB\n magic header = 70 bytes (> 64 bytes!).
				bits := amrWBFrameBits[amrWBDefaultMode]
				frameLen := 1 + (bits+7)/8
				hdrLen := 0
				if len(budgets) == 1 {
					if budget < 35*time.Millisecond {
						return -7
					}
					hdrLen = len(amrWBMagicHeader)
					copy(out[:hdrLen], amrWBMagicHeader)
				}
				frame := out[hdrLen : hdrLen+frameLen]
				frame[0] = byte(amrWBDefaultMode<<3 | 1<<2)
				for i := 1; i < frameLen; i++ {
					frame[i] = 0
				}
				return hdrLen + frameLen
			}
			for i := 0; i < amrWBPcmBytes; i++ {
				out[i] = 0
			}
			return amrWBPcmBytes
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer codec.Close()

	pkt1, err := codec.EncodePCM(nonSilentPCM(5000))
	if err != nil {
		t.Fatalf("first AMR-WB frame with magic header failed: %v", err)
	}
	if _, err := codec.EncodePCM(nonSilentPCM(5000)); err != nil {
		t.Fatalf("second AMR-WB frame failed: %v", err)
	}
	if _, err := codec.DecodeRTP(pkt1); err != nil {
		t.Fatalf("DecodeRTP(AMR-WB Mode 8) failed: %v", err)
	}
	if _, err := codec.DecodeRTP(pkt1); err != nil {
		t.Fatalf("second DecodeRTP(AMR-WB Mode 8) failed: %v", err)
	}
	want := []time.Duration{
		mediaCodecColdWaitBudget,
		mediaCodecSteadyWaitBudget,
		mediaCodecColdWaitBudget,
		mediaCodecSteadyWaitBudget,
	}
	if len(budgets) != len(want) {
		t.Fatalf("budgets=%v, want %v", budgets, want)
	}
	for i := range want {
		if budgets[i] != want[i] {
			t.Fatalf("step %d budget=%v, want %v", i, budgets[i], want[i])
		}
	}
}
