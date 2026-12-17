// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"errors"
	"fmt"

	"github.com/zaf/g711"
)

var ErrInvalidPayload = errors.New("invalid RTP audio payload")

// frameCodec owns the stateful conversion between the browser's 20 ms PCM
// frames and one negotiated RTP payload. A Bridge has exactly one encoder and
// decoder pair and closes it only after both RTP goroutines have stopped.
type frameCodec interface {
	ValidateRTP([]byte) error
	EncodePCM([]byte) ([]byte, error)
	DecodeRTP([]byte) ([]byte, error)
	Close()
}

func openFrameCodec(codec Codec, amr AMRNBConfig, amrwb AMRWBConfig) (frameCodec, error) {
	switch codec {
	case CodecPCMU, CodecPCMA:
		return g711FrameCodec{codec: codec}, nil
	case CodecAMR:
		return openAMRNBCodec(amr)
	case CodecAMRWB:
		return openAMRWBCodec(amrwb)
	default:
		return nil, fmt.Errorf("%w: unsupported codec %q", ErrInvalidConfig, codec)
	}
}

// CodecSupported reports whether the native/Go codec backend for codec is compiled
// and available on the current target platform.
func CodecSupported(codec Codec) bool {
	switch codec {
	case CodecPCMU, CodecPCMA:
		return true
	case CodecAMR:
		return amrNBSupported
	case CodecAMRWB:
		return amrWBSupported
	default:
		return false
	}
}

// SelfTestCodec verifies that codec is compiled and can initialize, encode a
// non-zero 20 ms 8 kHz S16LE PCM frame into an RTP payload, decode it back to
// 320 bytes of PCM, and close cleanly.
func SelfTestCodec(codec Codec) error {
	if !CodecSupported(codec) {
		return fmt.Errorf("%w: codec %s is not compiled on this platform", ErrInvalidConfig, codec)
	}
	fc, err := openFrameCodec(codec, AMRNBConfig{}, AMRWBConfig{})
	if err != nil {
		return fmt.Errorf("open %s codec: %w", codec, err)
	}
	defer fc.Close()
	pcm := make([]byte, PCMFrameBytes)
	for i := 0; i < FrameSamples; i++ {
		sample := int16(4000)
		if (i/4)%2 == 1 {
			sample = -4000
		}
		pcm[i*2] = byte(sample)
		pcm[i*2+1] = byte(uint16(sample) >> 8)
	}
	encoded, err := fc.EncodePCM(pcm)
	if err != nil || len(encoded) == 0 {
		return fmt.Errorf("encode %s frame: len=%d err=%v", codec, len(encoded), err)
	}
	decoded, err := fc.DecodeRTP(encoded)
	if err != nil || len(decoded) != PCMFrameBytes {
		return fmt.Errorf("decode %s frame: len=%d err=%v", codec, len(decoded), err)
	}
	return nil
}

type g711FrameCodec struct {
	codec Codec
}

func (codec g711FrameCodec) ValidateRTP(payload []byte) error {
	if len(payload) != FrameSamples {
		return fmt.Errorf("%w: G.711 frame must be %d bytes", ErrInvalidPayload, FrameSamples)
	}
	return nil
}

func (codec g711FrameCodec) EncodePCM(pcm []byte) ([]byte, error) {
	if len(pcm) != PCMFrameBytes {
		return nil, fmt.Errorf("%w: PCM frame must be %d bytes", ErrInvalidConfig, PCMFrameBytes)
	}
	if codec.codec == CodecPCMA {
		return g711.EncodeAlaw(pcm), nil
	}
	return g711.EncodeUlaw(pcm), nil
}

func (codec g711FrameCodec) DecodeRTP(payload []byte) ([]byte, error) {
	if err := codec.ValidateRTP(payload); err != nil {
		return nil, err
	}
	if codec.codec == CodecPCMA {
		return g711.DecodeAlaw(payload), nil
	}
	return g711.DecodeUlaw(payload), nil
}

func (g711FrameCodec) Close() {}
