// SPDX-License-Identifier: AGPL-3.0-only

//go:build cgo && !android

package media

/*
#cgo !windows pkg-config: opencore-amrnb
#cgo windows LDFLAGS: -lopencore-amrnb -lstdc++ -lm
#include <opencore-amrnb/interf_dec.h>
#include <opencore-amrnb/interf_enc.h>

static int mdd_amrnb_encode(void *state, int mode, const short *pcm, unsigned char *out) {
	return Encoder_Interface_Encode(state, (enum Mode)mode, pcm, out, 0);
}

static void mdd_amrnb_decode(void *state, const unsigned char *in, short *pcm) {
	Decoder_Interface_Decode(state, in, pcm, 0);
}
*/
import "C"

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

const amrNBSupported = true

type amrNBCodec struct {
	encoder       unsafe.Pointer
	decoder       unsafe.Pointer
	requestedMode atomic.Int32
	config        AMRNBConfig
	mode          int // Only the encoder goroutine advances the mode and frame phase.
	frame         uint64
	close         sync.Once
}

func openAMRNBCodec(config AMRNBConfig) (*amrNBCodec, error) {
	normalized, mode, err := normalizeAMRNBConfig(config)
	if err != nil {
		return nil, err
	}
	codec := &amrNBCodec{
		encoder: C.Encoder_Interface_init(0), // Continuous media; do not create DTX gaps.
		decoder: C.Decoder_Interface_init(),
		config:  normalized,
		mode:    mode,
	}
	if codec.encoder == nil || codec.decoder == nil {
		codec.Close()
		return nil, fmt.Errorf("initialize opencore-amrnb codec")
	}
	codec.requestedMode.Store(int32(mode))
	return codec, nil
}

func (codec *amrNBCodec) ValidateRTP(payload []byte) error {
	return validateAMRNBRTP(codec.config, payload)
}

func (codec *amrNBCodec) EncodePCM(pcm []byte) ([]byte, error) {
	if codec == nil || codec.encoder == nil {
		return nil, ErrClosed
	}
	if len(pcm) != PCMFrameBytes {
		return nil, fmt.Errorf("%w: PCM frame must be %d bytes", ErrInvalidConfig, PCMFrameBytes)
	}
	var samples [FrameSamples]C.short
	for index := range samples {
		samples[index] = C.short(int16(binary.LittleEndian.Uint16(pcm[index*2:])))
	}
	var storage [64]C.uchar
	mode := nextAMRNBMode(codec.config, codec.mode, int(codec.requestedMode.Load()), codec.frame)
	length := int(C.mdd_amrnb_encode(
		codec.encoder,
		C.int(mode),
		&samples[0],
		&storage[0],
	))
	if length <= 0 || length > len(storage) {
		return nil, fmt.Errorf("opencore-amrnb encode returned %d bytes", length)
	}
	codec.mode = mode
	codec.frame++
	encoded := C.GoBytes(unsafe.Pointer(&storage[0]), C.int(length))
	return packAMRNBFrame(encoded)
}

func (codec *amrNBCodec) DecodeRTP(payload []byte) ([]byte, error) {
	if codec == nil || codec.decoder == nil {
		return nil, ErrClosed
	}
	if err := codec.ValidateRTP(payload); err != nil {
		return nil, err
	}
	storage, cmr, _, err := unpackAMRNBFrame(payload)
	if err != nil {
		return nil, err
	}
	if cmr >= 0 && cmr <= 7 && codec.config.ModeSet&(1<<cmr) != 0 {
		codec.requestedMode.Store(int32(cmr))
	}
	var input [64]C.uchar
	for index, value := range storage {
		input[index] = C.uchar(value)
	}
	var samples [FrameSamples]C.short
	C.mdd_amrnb_decode(codec.decoder, &input[0], &samples[0])
	pcm := make([]byte, PCMFrameBytes)
	for index, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[index*2:], uint16(int16(sample)))
	}
	return pcm, nil
}

func (codec *amrNBCodec) Close() {
	if codec == nil {
		return
	}
	codec.close.Do(func() {
		if codec.encoder != nil {
			C.Encoder_Interface_exit(codec.encoder)
			codec.encoder = nil
		}
		if codec.decoder != nil {
			C.Decoder_Interface_exit(codec.decoder)
			codec.decoder = nil
		}
	})
}
