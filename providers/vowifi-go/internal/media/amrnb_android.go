// SPDX-License-Identifier: AGPL-3.0-only

//go:build android

package media

/*
#cgo LDFLAGS: -lmediandk
#include <media/NdkMediaCodec.h>
#include <media/NdkMediaFormat.h>
#include <stdint.h>
#include <string.h>

static AMediaCodec *mdd_create_amrnb_encoder(int32_t bitrate) {
	AMediaCodec *codec = AMediaCodec_createEncoderByType("audio/3gpp");
	if (!codec) {
		return NULL;
	}
	AMediaFormat *format = AMediaFormat_new();
	if (!format) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	AMediaFormat_setString(format, AMEDIAFORMAT_KEY_MIME, "audio/3gpp");
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_SAMPLE_RATE, 8000);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_CHANNEL_COUNT, 1);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_BIT_RATE, bitrate);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_MAX_INPUT_SIZE, 320);
	media_status_t status = AMediaCodec_configure(codec, format, NULL, NULL, AMEDIACODEC_CONFIGURE_FLAG_ENCODE);
	AMediaFormat_delete(format);
	if (status != AMEDIA_OK) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	if (AMediaCodec_start(codec) != AMEDIA_OK) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	return codec;
}

static AMediaCodec *mdd_create_amrnb_decoder(void) {
	AMediaCodec *codec = AMediaCodec_createDecoderByType("audio/3gpp");
	if (!codec) {
		return NULL;
	}
	AMediaFormat *format = AMediaFormat_new();
	if (!format) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	AMediaFormat_setString(format, AMEDIAFORMAT_KEY_MIME, "audio/3gpp");
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_SAMPLE_RATE, 8000);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_CHANNEL_COUNT, 1);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_MAX_INPUT_SIZE, 64);
	media_status_t status = AMediaCodec_configure(codec, format, NULL, NULL, 0);
	AMediaFormat_delete(format);
	if (status != AMEDIA_OK) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	if (AMediaCodec_start(codec) != AMEDIA_OK) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	return codec;
}

static void mdd_destroy_mediacodec(AMediaCodec *codec) {
	if (codec) {
		AMediaCodec_stop(codec);
		AMediaCodec_delete(codec);
	}
}

static int mdd_mediacodec_transcode(AMediaCodec *codec, const uint8_t *in, size_t in_len, uint64_t pts_us, uint8_t *out, size_t out_cap) {
	if (!codec || !in || !out) {
		return -1;
	}
	ssize_t in_idx = AMediaCodec_dequeueInputBuffer(codec, 50000);
	if (in_idx < 0) {
		return -2;
	}
	size_t in_buf_cap = 0;
	uint8_t *in_buf = AMediaCodec_getInputBuffer(codec, (size_t)in_idx, &in_buf_cap);
	if (!in_buf || in_buf_cap < in_len) {
		// Return the dequeued input buffer index to MediaCodec before failing.
		AMediaCodec_queueInputBuffer(codec, (size_t)in_idx, 0, 0, 0, 0);
		return -3;
	}
	memcpy(in_buf, in, in_len);
	if (AMediaCodec_queueInputBuffer(codec, (size_t)in_idx, 0, in_len, pts_us, 0) != AMEDIA_OK) {
		return -4;
	}
	AMediaCodecBufferInfo info;
	int format_changes = 0;
	for (int attempt = 0; attempt < 25; ) {
		ssize_t out_idx = AMediaCodec_dequeueOutputBuffer(codec, &info, 10000);
		if (out_idx >= 0) {
			size_t out_buf_cap = 0;
			uint8_t *out_buf = AMediaCodec_getOutputBuffer(codec, (size_t)out_idx, &out_buf_cap);
			if (info.size == 0 || (info.flags & AMEDIACODEC_BUFFER_FLAG_CODEC_CONFIG) != 0) {
				AMediaCodec_releaseOutputBuffer(codec, (size_t)out_idx, false);
				continue;
			}
			int copied = -5;
			if (out_buf && info.offset >= 0 && info.size > 0 &&
				(size_t)info.offset <= out_buf_cap &&
				(size_t)info.size <= out_buf_cap - (size_t)info.offset &&
				(size_t)info.size <= out_cap) {
				memcpy(out, out_buf + info.offset, (size_t)info.size);
				copied = (int)info.size;
			}
			AMediaCodec_releaseOutputBuffer(codec, (size_t)out_idx, false);
			return copied;
		}
		if (out_idx == AMEDIACODEC_INFO_OUTPUT_FORMAT_CHANGED || out_idx == AMEDIACODEC_INFO_OUTPUT_BUFFERS_CHANGED) {
			if (++format_changes > 8) {
				AMediaCodec_flush(codec);
				return -6;
			}
			continue;
		}
		if (out_idx == AMEDIACODEC_INFO_TRY_AGAIN_LATER) {
			attempt++;
			continue;
		}
		return -6;
	}
	// Discard any stalled frame in the pipeline so subsequent frames stay aligned.
	AMediaCodec_flush(codec);
	return -7;
}
*/
import "C"

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
)

var amrNBModeBitrates = [...]int32{
	4750,  // Mode 0: MR475
	5150,  // Mode 1: MR515
	5900,  // Mode 2: MR59
	6700,  // Mode 3: MR67
	7400,  // Mode 4: MR74
	7950,  // Mode 5: MR795
	10200, // Mode 6: MR102
	12200, // Mode 7: MR122
}

type amrNBCodec struct {
	encMu         sync.Mutex
	decMu         sync.Mutex
	encoder       *C.AMediaCodec
	decoder       *C.AMediaCodec
	requestedMode atomic.Int32
	config        AMRNBConfig
	mode          int
	frame         uint64
	closed        atomic.Bool
	closeOnce     sync.Once
}

func openAMRNBCodec(config AMRNBConfig) (*amrNBCodec, error) {
	normalized, mode, err := normalizeAMRNBConfig(config)
	if err != nil {
		return nil, err
	}
	enc := C.mdd_create_amrnb_encoder(C.int32_t(amrNBModeBitrates[mode]))
	dec := C.mdd_create_amrnb_decoder()
	if enc == nil || dec == nil {
		if enc != nil {
			C.mdd_destroy_mediacodec(enc)
		}
		if dec != nil {
			C.mdd_destroy_mediacodec(dec)
		}
		return nil, fmt.Errorf("initialize Android AMediaCodec AMR-NB (audio/3gpp)")
	}
	codec := &amrNBCodec{
		encoder: enc,
		decoder: dec,
		config:  normalized,
		mode:    mode,
	}
	codec.requestedMode.Store(int32(mode))
	return codec, nil
}

func (codec *amrNBCodec) ValidateRTP(payload []byte) error {
	return validateAMRNBRTP(codec.config, payload)
}

func (codec *amrNBCodec) EncodePCM(pcm []byte) ([]byte, error) {
	if codec == nil || codec.closed.Load() {
		return nil, ErrClosed
	}
	if len(pcm) != PCMFrameBytes {
		return nil, fmt.Errorf("%w: PCM frame must be %d bytes", ErrInvalidConfig, PCMFrameBytes)
	}
	codec.encMu.Lock()
	defer codec.encMu.Unlock()
	if codec.closed.Load() || codec.encoder == nil {
		return nil, ErrClosed
	}

	mode := nextAMRNBMode(codec.config, codec.mode, int(codec.requestedMode.Load()), codec.frame)
	if mode != codec.mode {
		nextEnc := C.mdd_create_amrnb_encoder(C.int32_t(amrNBModeBitrates[mode]))
		if nextEnc != nil {
			C.mdd_destroy_mediacodec(codec.encoder)
			codec.encoder = nextEnc
			codec.mode = mode
		}
	}

	var storage [64]byte
	ptsUs := C.uint64_t(codec.frame * 20000)
	length := int(C.mdd_mediacodec_transcode(
		codec.encoder,
		(*C.uint8_t)(&pcm[0]),
		C.size_t(len(pcm)),
		ptsUs,
		(*C.uint8_t)(&storage[0]),
		C.size_t(len(storage)),
	))
	if length <= 0 || length > len(storage) {
		return nil, fmt.Errorf("android AMediaCodec AMR-NB encode failed (%d)", length)
	}
	codec.frame++
	encoded := storage[:length]
	if len(encoded) > 6 && bytes.HasPrefix(encoded, []byte("#!AMR\n")) {
		encoded = encoded[6:]
	}
	return packAMRNBFrame(encoded)
}

func (codec *amrNBCodec) DecodeRTP(payload []byte) ([]byte, error) {
	if codec == nil || codec.closed.Load() {
		return nil, ErrClosed
	}
	if err := codec.ValidateRTP(payload); err != nil {
		return nil, err
	}
	storage, cmr, frameType, err := unpackAMRNBFrame(payload)
	if err != nil {
		return nil, err
	}
	if cmr >= 0 && cmr <= 7 && codec.config.ModeSet&(1<<cmr) != 0 {
		codec.requestedMode.Store(int32(cmr))
	}
	if frameType == 15 {
		return make([]byte, PCMFrameBytes), nil
	}
	codec.decMu.Lock()
	defer codec.decMu.Unlock()
	if codec.closed.Load() || codec.decoder == nil {
		return nil, ErrClosed
	}
	pcm := make([]byte, PCMFrameBytes)
	length := int(C.mdd_mediacodec_transcode(
		codec.decoder,
		(*C.uint8_t)(&storage[0]),
		C.size_t(len(storage)),
		0,
		(*C.uint8_t)(&pcm[0]),
		C.size_t(len(pcm)),
	))
	if length != PCMFrameBytes {
		return nil, fmt.Errorf("android AMediaCodec AMR-NB decode returned %d bytes", length)
	}
	return pcm, nil
}

func (codec *amrNBCodec) Close() {
	if codec == nil {
		return
	}
	codec.closeOnce.Do(func() {
		codec.closed.Store(true)
		codec.encMu.Lock()
		if codec.encoder != nil {
			C.mdd_destroy_mediacodec(codec.encoder)
			codec.encoder = nil
		}
		codec.encMu.Unlock()
		codec.decMu.Lock()
		if codec.decoder != nil {
			C.mdd_destroy_mediacodec(codec.decoder)
			codec.decoder = nil
		}
		codec.decMu.Unlock()
	})
}
