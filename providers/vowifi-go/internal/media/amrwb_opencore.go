// SPDX-License-Identifier: AGPL-3.0-only

//go:build cgo && (linux || windows) && !android

package media

/*
#cgo linux pkg-config: opencore-amrwb vo-amrwbenc
#cgo linux LDFLAGS: -lopencore-amrwb -lvo-amrwbenc -lstdc++ -lm
#cgo windows LDFLAGS: -lopencore-amrwb -lvo-amrwbenc -lstdc++ -lm
#include <opencore-amrwb/dec_if.h>
#include <vo-amrwbenc/enc_if.h>

static int mdd_amrwb_encode(void *state, int mode, const short *pcm, unsigned char *out) {
	return E_IF_encode(state, mode, pcm, out, 0);
}

static void mdd_amrwb_decode(void *state, const unsigned char *in, short *pcm) {
	D_IF_decode(state, in, pcm, 0);
}
*/
import "C"

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

const amrWBSupported = true

type amrWBCodec struct {
	encoder       unsafe.Pointer
	decoder       unsafe.Pointer
	requestedMode atomic.Int32
	config        AMRWBConfig
	mode          int
	frame         uint64
	close         sync.Once
}

func openAMRWBCodec(config AMRWBConfig) (frameCodec, error) {
	normalized, mode, err := normalizeAMRWBConfig(config)
	if err != nil {
		return nil, err
	}
	codec := &amrWBCodec{
		encoder: C.E_IF_init(),
		decoder: C.D_IF_init(),
		config:  normalized,
		mode:    mode,
	}
	if codec.encoder == nil || codec.decoder == nil {
		codec.Close()
		return nil, fmt.Errorf("initialize opencore-amrwb / vo-amrwbenc codec")
	}
	codec.requestedMode.Store(int32(mode))
	return codec, nil
}

func (codec *amrWBCodec) ValidateRTP(payload []byte) error {
	return validateAMRWBRTP(codec.config, payload)
}

func (codec *amrWBCodec) EncodePCM(pcm []byte) ([]byte, error) {
	if codec == nil || codec.encoder == nil {
		return nil, ErrClosed
	}
	var samples [amrWBFrameSamples]int16
	upsampled, err := resample8kTo16kPCM(pcm, samples[:0])
	if err != nil {
		return nil, err
	}
	codec.frame++
	codec.mode = nextAMRWBMode(codec.config, codec.mode, int(codec.requestedMode.Load()), codec.frame)
	var storage [64]byte
	encodedLen := int(C.mdd_amrwb_encode(
		codec.encoder,
		C.int(codec.mode),
		(*C.short)(unsafe.Pointer(&upsampled[0])),
		(*C.uchar)(unsafe.Pointer(&storage[0])),
	))
	if encodedLen <= 0 || encodedLen > len(storage) {
		return nil, fmt.Errorf("encode AMR-WB audio frame failed (%d)", encodedLen)
	}
	return packAMRWBFrame(storage[:encodedLen], codec.config.OctetAlign)
}

func (codec *amrWBCodec) DecodeRTP(payload []byte) ([]byte, error) {
	if codec == nil || codec.decoder == nil {
		return nil, ErrClosed
	}
	storage, cmr, frameType, err := unpackAMRWBFrame(payload, codec.config.OctetAlign)
	if err != nil {
		return nil, err
	}
	if frameType >= 0 && frameType <= 8 && codec.config.ModeSet&(1<<uint(frameType)) == 0 {
		return nil, fmt.Errorf("%w: AMR-WB frame outside negotiated mode set", ErrInvalidPayload)
	}
	if cmr >= 0 && cmr <= 8 && codec.config.ModeSet&(1<<uint(cmr)) != 0 {
		codec.requestedMode.Store(int32(cmr))
	}
	var synth [amrWBFrameSamples]int16
	if frameType == 14 || frameType == 15 {
		return make([]byte, PCMFrameBytes), nil
	}
	C.mdd_amrwb_decode(
		codec.decoder,
		(*C.uchar)(unsafe.Pointer(&storage[0])),
		(*C.short)(unsafe.Pointer(&synth[0])),
	)
	return resample16kTo8kPCM(synth[:], nil)
}

func (codec *amrWBCodec) Close() {
	if codec == nil {
		return
	}
	codec.close.Do(func() {
		if codec.encoder != nil {
			C.E_IF_exit(codec.encoder)
			codec.encoder = nil
		}
		if codec.decoder != nil {
			C.D_IF_exit(codec.decoder)
			codec.decoder = nil
		}
	})
}
