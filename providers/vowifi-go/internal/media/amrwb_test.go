// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

func TestAMRWBCodecMetadata(t *testing.T) {
	if CodecAMRWB.PayloadType() != 97 {
		t.Fatalf("CodecAMRWB.PayloadType() = %d, want 97", CodecAMRWB.PayloadType())
	}
	if CodecAMRWB.ClockRate() != 16000 {
		t.Fatalf("CodecAMRWB.ClockRate() = %d, want 16000", CodecAMRWB.ClockRate())
	}
	if CodecAMRWB.RTPFrameSamples() != 320 {
		t.Fatalf("CodecAMRWB.RTPFrameSamples() = %d, want 320", CodecAMRWB.RTPFrameSamples())
	}
	if CodecAMR.ClockRate() != 8000 || CodecAMR.RTPFrameSamples() != 160 {
		t.Fatalf("unexpected 8kHz codec rates: %d / %d", CodecAMR.ClockRate(), CodecAMR.RTPFrameSamples())
	}
}

func TestAMRWBRFC4867RoundTripAllModesAndFraming(t *testing.T) {
	frameTypes := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 14, 15}
	for _, octetAlign := range []bool{false, true} {
		for _, ft := range frameTypes {
			bits, ok := amrWBFrameBitCount(ft)
			if !ok {
				t.Fatalf("unexpected missing bit count for ft=%d", ft)
			}
			storage := make([]byte, 1+(bits+7)/8)
			storage[0] = byte(ft<<3 | 1<<2)
			for i := 1; i < len(storage); i++ {
				storage[i] = byte(i*37 + ft + 1)
			}
			if padding := len(storage[1:])*8 - bits; padding > 0 && len(storage) > 1 {
				storage[len(storage)-1] &= 0xff << padding
			}
			payload, err := packAMRWBFrame(storage, octetAlign)
			if err != nil {
				t.Fatalf("octetAlign=%v ft=%d pack: %v", octetAlign, ft, err)
			}
			decoded, cmr, gotFT, err := unpackAMRWBFrame(payload, octetAlign)
			if err != nil {
				t.Fatalf("octetAlign=%v ft=%d unpack: %v", octetAlign, ft, err)
			}
			if cmr != amrWBCMRNone || gotFT != ft || !bytes.Equal(decoded, storage) {
				t.Fatalf("octetAlign=%v ft=%d roundtrip mismatch: cmr=%d gotFT=%d eq=%v", octetAlign, ft, cmr, gotFT, bytes.Equal(decoded, storage))
			}

			// Corrupt trailing padding when non-zero padding bits exist and verify rejection.
			if octetAlign {
				if padding := len(storage[1:])*8 - bits; padding > 0 && len(storage) > 1 {
					bad := append([]byte(nil), payload...)
					bad[len(bad)-1] |= 1
					if _, _, _, err := unpackAMRWBFrame(bad, true); !errors.Is(err, ErrInvalidPayload) {
						t.Fatalf("octetAlign=%v ft=%d non-zero trailing padding accepted", octetAlign, ft)
					}
				}
			} else {
				wantBytes := (10 + bits + 7) / 8
				if padding := wantBytes*8 - (10 + bits); padding > 0 {
					bad := append([]byte(nil), payload...)
					bad[len(bad)-1] |= 1
					if _, _, _, err := unpackAMRWBFrame(bad, false); !errors.Is(err, ErrInvalidPayload) {
						t.Fatalf("bw-eff ft=%d non-zero trailing padding accepted", ft)
					}
				}
			}
		}
	}
}

func TestNormalizeAMRWBConfigAndModeTransitions(t *testing.T) {
	cfg, mode, err := normalizeAMRWBConfig(AMRWBConfig{})
	if err != nil || cfg.ModeSet != 0x01ff || mode != amrWBDefaultMode || cfg.ChangePeriod != 1 {
		t.Fatalf("zero config = (%+v, %d, %v)", cfg, mode, err)
	}
	cfg, mode, err = normalizeAMRWBConfig(AMRWBConfig{ModeSet: 1<<2 | 1<<8, ChangePeriod: 2, NeighborOnly: true})
	if err != nil || mode != 2 {
		t.Fatalf("restricted config = (%+v, %d, %v)", cfg, mode, err)
	}
	if got := nextAMRWBMode(cfg, 2, 8, 1); got != 2 {
		t.Fatalf("frame 1 with change-period=2 jumped to %d", got)
	}
	if got := nextAMRWBMode(cfg, 2, 8, 2); got != 8 {
		t.Fatalf("frame 2 neighbor jump across set = %d, want 8", got)
	}
	if _, _, err := normalizeAMRWBConfig(AMRWBConfig{ChangePeriod: 3}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid ChangePeriod err=%v, want ErrInvalidConfig", err)
	}
}

func TestResample8kAnd16kPreservesToneAndContractSize(t *testing.T) {
	pcm8 := make([]byte, PCMFrameBytes)
	for i := 0; i < FrameSamples; i++ {
		sample := int16(12000 * math.Sin(2*math.Pi*440*float64(i)/8000))
		binary.LittleEndian.PutUint16(pcm8[i*2:], uint16(sample))
	}
	pcm16, err := resample8kTo16kPCM(pcm8, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm16) != amrWBFrameSamples {
		t.Fatalf("upsampled len=%d, want %d", len(pcm16), amrWBFrameSamples)
	}
	out8, err := resample16kTo8kPCM(pcm16, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out8) != PCMFrameBytes {
		t.Fatalf("downsampled byte len=%d, want %d", len(out8), PCMFrameBytes)
	}
	if !hasSignal(out8) {
		t.Fatal("resampled round-trip lost audio signal")
	}
	if _, err := resample8kTo16kPCM(make([]byte, PCMFrameBytes-2), nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("short 8k PCM err=%v, want ErrInvalidConfig", err)
	}
}
