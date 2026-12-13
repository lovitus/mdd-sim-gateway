// SPDX-License-Identifier: AGPL-3.0-only

//go:build cgo && linux && !android

package media

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"testing"
	"time"

	"github.com/pion/rtp"
)

func tonePCM8k(freqHz float64, amp int16, frameIdx int) []byte {
	pcm := make([]byte, PCMFrameBytes)
	for i := 0; i < FrameSamples; i++ {
		sampleIndex := frameIdx*FrameSamples + i
		v := int16(math.Round(float64(amp) * math.Sin(2*math.Pi*freqHz*float64(sampleIndex)/8000.0)))
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}
	return pcm
}

func peakAbsPCM(pcm []byte) int {
	peak := 0
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(pcm[i:])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	return peak
}

func TestAMRWBCodecRoundTripsSpeechBandTone(t *testing.T) {
	enc, err := openAMRWBCodec(AMRWBConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	dec, err := openAMRWBCodec(AMRWBConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()

	maxPeak := 0
	for frame := 0; frame < 3; frame++ {
		payload, err := enc.EncodePCM(tonePCM8k(1000, 12000, frame))
		if err != nil {
			t.Fatalf("EncodePCM(frame=%d): %v", frame, err)
		}
		if err := dec.ValidateRTP(payload); err != nil {
			t.Fatalf("ValidateRTP(frame=%d): %v", frame, err)
		}
		pcmOut, err := dec.DecodeRTP(payload)
		if err != nil {
			t.Fatalf("DecodeRTP(frame=%d): %v", frame, err)
		}
		if len(pcmOut) != PCMFrameBytes {
			t.Fatalf("decoded length=%d, want %d", len(pcmOut), PCMFrameBytes)
		}
		if p := peakAbsPCM(pcmOut); p > maxPeak {
			maxPeak = p
		}
	}
	if maxPeak <= 3000 {
		t.Fatalf("AMR-WB 1 kHz tone round-trip peak=%d, want >3000", maxPeak)
	}
}

func TestAMRWBCodecCarriesBidirectionalNonSilentAudioOverUserspaceStack(t *testing.T) {
	clientStack, peerStack := openMediaStackPair(t)
	peerRTP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5200")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTP.Close()
	peerRTCP, err := peerStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5201")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTCP.Close()
	bridge, err := Open(context.Background(), clientStack, Config{
		LocalRTP: "10.0.0.1:4200", LocalRTCP: "10.0.0.1:4201",
		RemoteRTP: "10.0.0.2:5200", RemoteRTCP: "10.0.0.2:5201",
		Codec: CodecAMRWB, BufferMS: 2000, SSRC: 0x11223344,
		InitialSequence: 200, InitialTimestamp: 3200, RTCPInterval: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close(context.Background()) })
	peerCodec, err := openAMRWBCodec(AMRWBConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer peerCodec.Close()

	// Feed 3 frames (60 ms) of a 1000 Hz speech-band tone so vo-amrwbenc's 5 ms
	// lookahead and ACELP synthesis filter prime cleanly.
	const frames = 3
	now := time.Now()
	for i := 0; i < frames; i++ {
		accepted, err := bridge.WritePCM(tonePCM8k(1000, 12000, i), now.Add(time.Duration(i)*20*time.Millisecond))
		if err != nil || !accepted {
			t.Fatalf("WritePCM(frame=%d) = %v, %v", i, accepted, err)
		}
	}

	var peerSourceAddr net.Addr
	var outboundPeak int
	wire := make([]byte, 2048)
	for i := 0; i < frames; i++ {
		_ = peerRTP.SetReadDeadline(time.Now().Add(2 * time.Second))
		size, addr, err := peerRTP.ReadFrom(wire)
		if err != nil {
			t.Fatal(err)
		}
		peerSourceAddr = addr
		var outbound rtp.Packet
		if err := outbound.Unmarshal(wire[:size]); err != nil {
			t.Fatal(err)
		}
		if outbound.PayloadType != CodecAMRWB.PayloadType() ||
			outbound.SequenceNumber != uint16(200+i) ||
			outbound.Timestamp != uint32(3200+i*amrWBFrameSamples) {
			t.Fatalf("unexpected outbound AMR-WB RTP header[%d]=%+v", i, outbound.Header)
		}
		decoded, err := peerCodec.DecodeRTP(outbound.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if p := peakAbsPCM(decoded); p > outboundPeak {
			outboundPeak = p
		}
	}
	if peerSourceAddr == nil || outboundPeak <= 1000 {
		t.Fatalf("outbound AMR-WB audio below signal threshold: peak=%d", outboundPeak)
	}

	for i := 0; i < frames; i++ {
		responsePayload, err := peerCodec.EncodePCM(tonePCM8k(1000, 9000, i))
		if err != nil {
			t.Fatal(err)
		}
		response := rtp.Packet{Header: rtp.Header{
			Version: 2, PayloadType: CodecAMRWB.PayloadType(),
			SequenceNumber: uint16(901 + i),
			Timestamp:      uint32(6400 + i*amrWBFrameSamples), SSRC: 0x55667788,
		}, Payload: responsePayload}
		responseWire, err := response.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := peerRTP.WriteTo(responseWire, peerSourceAddr); err != nil {
			t.Fatal(err)
		}
	}

	var inboundPeak int
	for i := 0; i < frames; i++ {
		select {
		case received := <-bridge.PCM():
			if len(received.Data) != PCMFrameBytes {
				t.Fatalf("received PCM bytes=%d, want %d", len(received.Data), PCMFrameBytes)
			}
			if p := peakAbsPCM(received.Data); p > inboundPeak {
				inboundPeak = p
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for AMR-WB IMS-to-browser PCM frame %d", i)
		}
	}
	if inboundPeak <= 1000 {
		t.Fatalf("inbound AMR-WB audio below signal threshold: peak=%d", inboundPeak)
	}
}
