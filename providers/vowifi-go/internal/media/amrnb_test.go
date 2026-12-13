// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pion/rtp"
)

func TestAMRNBRestrictedModeRemainsLowestWithNoRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modes  uint8
		lowest int
	}{
		{"zero_two_seven", 1<<0 | 1<<2 | 1<<7, 0},
		{"two_seven", 1<<2 | 1<<7, 2},
		{"seven", 1 << 7, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codec, err := openAMRNBCodec(AMRNBConfig{ModeSet: tc.modes})
			if err != nil {
				t.Fatal(err)
			}
			defer codec.Close()
			peer, err := openAMRNBCodec(AMRNBConfig{ModeSet: tc.modes})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			for frame := 0; frame < 24; frame++ {
				incoming, err := peer.EncodePCM(nonSilentPCM(9000))
				if err != nil {
					t.Fatal(err)
				}
				incoming[0] = incoming[0]&15 | 15<<4
				if _, err := codec.DecodeRTP(incoming); err != nil {
					t.Fatal(err)
				}
				outgoing, err := codec.EncodePCM(nonSilentPCM(7000))
				if err != nil {
					t.Fatal(err)
				}
				// Inspect the actual bandwidth-efficient ToC, not codec state.
				mode := int(outgoing[0]&7)<<1 | int(outgoing[1]>>7)
				if mode != tc.lowest {
					t.Fatalf("CMR15 frame%d mode%d, want lowest%d", frame, mode, tc.lowest)
				}
			}
		})
	}
}

func TestAMRNBBandwidthEfficientSingleFrameRoundTrip(t *testing.T) {
	for frameType, bits := range amrNBFrameBits {
		storage := make([]byte, 1+(bits+7)/8)
		storage[0] = byte(frameType<<3 | 1<<2)
		for index := 1; index < len(storage); index++ {
			storage[index] = byte(index*29 + frameType)
		}
		if padding := len(storage[1:])*8 - bits; padding > 0 {
			storage[len(storage)-1] &= 0xff << padding
		}
		payload, err := packAMRNBFrame(storage)
		if err != nil {
			t.Fatalf("frame type %d: pack: %v", frameType, err)
		}
		wantPayloadBytes := (10 + bits + 7) / 8
		if len(payload) != wantPayloadBytes {
			t.Fatalf("frame type %d: payload bytes=%d, want %d", frameType, len(payload), wantPayloadBytes)
		}
		decoded, cmr, gotType, err := unpackAMRNBFrame(payload)
		if err != nil {
			t.Fatalf("frame type %d: unpack: %v", frameType, err)
		}
		if cmr != amrNBCMRNone || gotType != frameType || !bytes.Equal(decoded, storage) {
			t.Fatalf("frame type %d: round trip cmr=%d type=%d equal=%v", frameType, cmr, gotType, bytes.Equal(decoded, storage))
		}
	}
}

func TestAMRNBBandwidthEfficientKnownHeader(t *testing.T) {
	// RFC 4867 section 4.3.5.1 uses CMR=15, F=0, FT=4, Q=1.
	storage := make([]byte, 1+(amrNBFrameBits[4]+7)/8)
	storage[0] = 4<<3 | 1<<2
	payload, err := packAMRNBFrame(storage)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) != 20 || payload[0] != 0xf2 || payload[1] != 0x40 {
		t.Fatalf("RFC 4867 header=%x len=%d, want f240 len=20", payload[:2], len(payload))
	}
}

func TestAMRNBBandwidthEfficientNoDataFrame(t *testing.T) {
	payload, err := packAMRNBFrame([]byte{15<<3 | 1<<2})
	if err != nil {
		t.Fatal(err)
	}
	storage, cmr, frameType, err := unpackAMRNBFrame(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) != 2 || len(storage) != 1 || cmr != amrNBCMRNone || frameType != 15 {
		t.Fatalf("NO_DATA payload=%x storage=%x cmr=%d type=%d", payload, storage, cmr, frameType)
	}
}

func TestAMRNBBandwidthEfficientRejectsCompoundAndBadPadding(t *testing.T) {
	storage := make([]byte, 1+(amrNBFrameBits[0]+7)/8)
	storage[0] = 1 << 2
	payload, err := packAMRNBFrame(storage)
	if err != nil {
		t.Fatal(err)
	}
	compound := append([]byte(nil), payload...)
	compound[0] |= 1 << 3
	if _, _, _, err := unpackAMRNBFrame(compound); err == nil {
		t.Fatal("compound AMR payload was accepted")
	}
	badPadding := append([]byte(nil), payload...)
	badPadding[len(badPadding)-1] |= 1
	if _, _, _, err := unpackAMRNBFrame(badPadding); err == nil {
		t.Fatal("non-zero AMR padding was accepted")
	}
	if _, _, _, err := unpackAMRNBFrame(payload[:len(payload)-1]); err == nil {
		t.Fatal("truncated AMR payload was accepted")
	}
}

func TestAMRNBCodecCarriesBidirectionalNonSilentAudioOverUserspaceStack(t *testing.T) {
	clientStack, peerStack := openMediaStackPair(t)
	peerRTP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5100")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTP.Close()
	peerRTCP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5101")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTCP.Close()
	bridge, err := Open(context.Background(), clientStack, Config{
		LocalRTP: "10.0.0.1:4100", LocalRTCP: "10.0.0.1:4101",
		RemoteRTP: "10.0.0.2:5100", RemoteRTCP: "10.0.0.2:5101",
		Codec: CodecAMR, BufferMS: 2000, SSRC: 0x10203040,
		InitialSequence: 100, InitialTimestamp: 1000, RTCPInterval: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close(context.Background()) })
	peerCodec, err := openAMRNBCodec(AMRNBConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer peerCodec.Close()

	accepted, err := bridge.WritePCM(nonSilentPCM(12000), time.Now())
	if err != nil || !accepted {
		t.Fatalf("WritePCM() = %v, %v", accepted, err)
	}
	_ = peerRTP.SetReadDeadline(time.Now().Add(2 * time.Second))
	wire := make([]byte, 2048)
	size, source, err := peerRTP.ReadFrom(wire)
	if err != nil {
		t.Fatal(err)
	}
	var outbound rtp.Packet
	if err := outbound.Unmarshal(wire[:size]); err != nil {
		t.Fatal(err)
	}
	decoded, err := peerCodec.DecodeRTP(outbound.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if outbound.PayloadType != CodecAMR.PayloadType() || outbound.SequenceNumber != 100 ||
		outbound.Timestamp != 1000 || len(outbound.Payload) != 32 || !hasSignal(decoded) {
		t.Fatalf("outbound AMR RTP=%+v bytes=%d signal=%v", outbound.Header, len(outbound.Payload), hasSignal(decoded))
	}

	responsePayload, err := peerCodec.EncodePCM(nonSilentPCM(-9000))
	if err != nil {
		t.Fatal(err)
	}
	response := rtp.Packet{Header: rtp.Header{
		Version: 2, PayloadType: CodecAMR.PayloadType(), SequenceNumber: 900,
		Timestamp: 8000, SSRC: 0x55667788,
	}, Payload: responsePayload}
	responseWire, err := response.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peerRTP.WriteTo(responseWire, source); err != nil {
		t.Fatal(err)
	}
	select {
	case received := <-bridge.PCM():
		if len(received.Data) != PCMFrameBytes || !hasSignal(received.Data) {
			t.Fatalf("received PCM bytes=%d signal=%v", len(received.Data), hasSignal(received.Data))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AMR IMS-to-browser PCM")
	}
}

func TestNormalizeAMRNBConfig(t *testing.T) {
	for _, tc := range []struct {
		name           string
		in             AMRNBConfig
		wantModeSet    uint8
		wantPeriod     int
		wantInitMode   int
		wantInvalidErr bool
	}{
		{
			name:         "zero_value_defaults",
			in:           AMRNBConfig{},
			wantModeSet:  0xff,
			wantPeriod:   1,
			wantInitMode: amrNBDefaultMode,
		},
		{
			name:         "restricted_mode_set_starts_lowest",
			in:           AMRNBConfig{ModeSet: 1<<2 | 1<<7, ChangePeriod: 2, NeighborOnly: true},
			wantModeSet:  1<<2 | 1<<7,
			wantPeriod:   2,
			wantInitMode: 2,
		},
		{
			name:         "single_lowest_mode_zero",
			in:           AMRNBConfig{ModeSet: 1 << 0, ChangePeriod: 1},
			wantModeSet:  1 << 0,
			wantPeriod:   1,
			wantInitMode: 0,
		},
		{
			name:           "unsupported_change_period_three",
			in:             AMRNBConfig{ModeSet: 0xff, ChangePeriod: 3},
			wantInvalidErr: true,
		},
		{
			name:           "unsupported_negative_change_period",
			in:             AMRNBConfig{ModeSet: 0xff, ChangePeriod: -1},
			wantInvalidErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotCfg, gotMode, err := normalizeAMRNBConfig(tc.in)
			if tc.wantInvalidErr {
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("normalizeAMRNBConfig(%+v) err=%v, want ErrInvalidConfig", tc.in, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeAMRNBConfig(%+v) unexpected err=%v", tc.in, err)
			}
			if gotCfg.ModeSet != tc.wantModeSet || gotCfg.ChangePeriod != tc.wantPeriod || gotMode != tc.wantInitMode {
				t.Fatalf("normalizeAMRNBConfig(%+v) = (%+v, %d), want (ModeSet=%#x, ChangePeriod=%d, mode=%d)",
					tc.in, gotCfg, gotMode, tc.wantModeSet, tc.wantPeriod, tc.wantInitMode)
			}
		})
	}
}

func TestNextAMRNBModeBoundsAndGuards(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfg       AMRNBConfig
		mode      int
		requested int
		frame     uint64
		want      int
	}{
		{
			name:      "zero_modeset_neighbor_only_does_not_hang",
			cfg:       AMRNBConfig{ModeSet: 0, ChangePeriod: 1, NeighborOnly: true},
			mode:      0,
			requested: 7,
			frame:     0,
			want:      1,
		},
		{
			name:      "zero_modeset_direct_switch",
			cfg:       AMRNBConfig{ModeSet: 0, ChangePeriod: 1, NeighborOnly: false},
			mode:      7,
			requested: 3,
			frame:     0,
			want:      3,
		},
		{
			name:      "negative_mode_clamped_before_neighbor_step",
			cfg:       AMRNBConfig{ModeSet: 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: true},
			mode:      -2,
			requested: 7,
			frame:     0,
			want:      7,
		},
		{
			name:      "above_range_mode_clamped_to_lowest",
			cfg:       AMRNBConfig{ModeSet: 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: true},
			mode:      9,
			requested: 2,
			frame:     0,
			want:      2,
		},
		{
			name:      "negative_requested_ignored",
			cfg:       AMRNBConfig{ModeSet: 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: false},
			mode:      2,
			requested: -1,
			frame:     0,
			want:      2,
		},
		{
			name:      "above_range_requested_ignored",
			cfg:       AMRNBConfig{ModeSet: 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: false},
			mode:      2,
			requested: 8,
			frame:     0,
			want:      2,
		},
		{
			name:      "cmr_none_requested_ignored",
			cfg:       AMRNBConfig{ModeSet: 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: false},
			mode:      2,
			requested: amrNBCMRNone,
			frame:     0,
			want:      2,
		},
		{
			name:      "unset_requested_bit_ignored_direct",
			cfg:       AMRNBConfig{ModeSet: 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: false},
			mode:      2,
			requested: 3,
			frame:     0,
			want:      2,
		},
		{
			name:      "unset_requested_bit_ignored_neighbor",
			cfg:       AMRNBConfig{ModeSet: 1 << 7, ChangePeriod: 1, NeighborOnly: true},
			mode:      7,
			requested: 3,
			frame:     0,
			want:      7,
		},
		{
			name:      "neighbor_step_down_sparse_modeset",
			cfg:       AMRNBConfig{ModeSet: 1<<0 | 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: true},
			mode:      7,
			requested: 0,
			frame:     0,
			want:      2,
		},
		{
			name:      "neighbor_step_up_sparse_modeset",
			cfg:       AMRNBConfig{ModeSet: 1<<0 | 1<<2 | 1<<7, ChangePeriod: 1, NeighborOnly: true},
			mode:      0,
			requested: 7,
			frame:     0,
			want:      2,
		},
		{
			name:      "change_period_2_odd_frame_holds",
			cfg:       AMRNBConfig{ModeSet: 1<<0 | 1<<7, ChangePeriod: 2, NeighborOnly: false},
			mode:      0,
			requested: 7,
			frame:     1,
			want:      0,
		},
		{
			name:      "change_period_2_even_frame_switches",
			cfg:       AMRNBConfig{ModeSet: 1<<0 | 1<<7, ChangePeriod: 2, NeighborOnly: false},
			mode:      0,
			requested: 7,
			frame:     2,
			want:      7,
		},
		{
			name:      "change_period_zero_holds",
			cfg:       AMRNBConfig{ModeSet: 1<<0 | 1<<7, ChangePeriod: 0, NeighborOnly: false},
			mode:      0,
			requested: 7,
			frame:     0,
			want:      0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan int, 1)
			go func() {
				done <- nextAMRNBMode(tc.cfg, tc.mode, tc.requested, tc.frame)
			}()
			select {
			case got := <-done:
				if got != tc.want {
					t.Fatalf("nextAMRNBMode(%+v, %d, %d, %d) = %d, want %d",
						tc.cfg, tc.mode, tc.requested, tc.frame, got, tc.want)
				}
			case <-time.After(100 * time.Millisecond):
				t.Fatalf("nextAMRNBMode(%+v, %d, %d, %d) hung", tc.cfg, tc.mode, tc.requested, tc.frame)
			}
		})
	}
}
