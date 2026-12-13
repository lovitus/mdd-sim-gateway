// SPDX-License-Identifier: AGPL-3.0-only

//go:build cgo && !android

package media

import (
	"context"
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
