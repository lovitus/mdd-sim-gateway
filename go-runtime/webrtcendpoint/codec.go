package webrtcendpoint

import (
	"errors"
	"fmt"

	"github.com/pion/webrtc/v4"
	"github.com/zaf/g711"
)

const (
	// PayloadTypePCMU is RFC 3551 static payload type 0 (G.711 u-law, 8 kHz).
	PayloadTypePCMU uint8 = 0
	// PayloadTypePCMA is RFC 3551 static payload type 8 (G.711 A-law, 8 kHz).
	PayloadTypePCMA uint8 = 8

	// PCM8kFrameBytes is one 20 ms 8 kHz mono S16LE PCM frame (160 samples * 2 B).
	PCM8kFrameBytes = 320
	// G711FrameBytes is one 20 ms 8 kHz G.711 RTP payload (160 samples * 1 B).
	G711FrameBytes = 160
)

// NewG711MediaEngine builds an explicit G.711-only Pion MediaEngine registering
// ONLY PCMU (PT 0) and PCMA (PT 8) at 8 kHz mono. It intentionally NEVER calls
// RegisterDefaultCodecs() so Opus/video codecs without pure-Go encoders are
// never advertised or negotiated in Milestone 3A.
func NewG711MediaEngine() (*webrtc.MediaEngine, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypePCMU,
			ClockRate: 8000,
			Channels:  1,
		},
		PayloadType: webrtc.PayloadType(PayloadTypePCMU),
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, fmt.Errorf("register PCMU: %w", err)
	}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypePCMA,
			ClockRate: 8000,
			Channels:  1,
		},
		PayloadType: webrtc.PayloadType(PayloadTypePCMA),
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, fmt.Errorf("register PCMA: %w", err)
	}
	return me, nil
}

// EncodePCM8kToG711 encodes one exact 320-byte 8 kHz mono S16LE PCM frame into
// one 160-byte G.711 PCMU (PT 0) or PCMA (PT 8) RTP payload.
func EncodePCM8kToG711(pcm320 []byte, payloadType uint8) ([]byte, error) {
	if len(pcm320) != PCM8kFrameBytes {
		return nil, fmt.Errorf("expected %d-byte 8 kHz PCM frame, got %d", PCM8kFrameBytes, len(pcm320))
	}
	switch payloadType {
	case PayloadTypePCMU:
		out := g711.EncodeUlaw(pcm320)
		if len(out) != G711FrameBytes {
			return nil, errors.New("unexpected PCMU encoded frame length")
		}
		return out, nil
	case PayloadTypePCMA:
		out := g711.EncodeAlaw(pcm320)
		if len(out) != G711FrameBytes {
			return nil, errors.New("unexpected PCMA encoded frame length")
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported G.711 payload type %d", payloadType)
	}
}

// DecodeG711ToPCM8k decodes one 160-byte G.711 PCMU (PT 0) or PCMA (PT 8) RTP
// payload into one 320-byte 8 kHz mono S16LE PCM frame.
func DecodeG711ToPCM8k(payload []byte, payloadType uint8) ([]byte, error) {
	if len(payload) != G711FrameBytes {
		return nil, fmt.Errorf("expected %d-byte G.711 payload, got %d", G711FrameBytes, len(payload))
	}
	switch payloadType {
	case PayloadTypePCMU:
		out := g711.DecodeUlaw(payload)
		if len(out) != PCM8kFrameBytes {
			return nil, errors.New("unexpected PCMU decoded frame length")
		}
		return out, nil
	case PayloadTypePCMA:
		out := g711.DecodeAlaw(payload)
		if len(out) != PCM8kFrameBytes {
			return nil, errors.New("unexpected PCMA decoded frame length")
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported G.711 payload type %d", payloadType)
	}
}
