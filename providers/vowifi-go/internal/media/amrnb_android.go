// SPDX-License-Identifier: AGPL-3.0-only

//go:build android

package media

/*
#cgo LDFLAGS: -lmediandk
#include <media/NdkMediaCodec.h>
#include <media/NdkMediaFormat.h>
#include <stdint.h>
#include <string.h>
#include <sys/types.h>
#include <time.h>

enum {
	MDD_MEDIACODEC_TOTAL_BUDGET_US = 10000, // <= 10ms total wait budget per 20ms audio frame.
	MDD_MEDIACODEC_INPUT_WAIT_US   = 2000,  // <= 2ms waiting for an input buffer.
	MDD_MEDIACODEC_OUTPUT_STEP_US  = 2000,  // <= 2ms per output dequeue attempt.
	MDD_MEDIACODEC_MAX_TRY_AGAIN   = 4,
	MDD_MEDIACODEC_MAX_FORMAT_CHG  = 8,
	MDD_MEDIACODEC_MAX_CFG_FRAMES  = 4,
};

static int64_t mdd_monotonic_us(void) {
	struct timespec ts;
	if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) {
		return 0;
	}
	return (int64_t)ts.tv_sec * 1000000LL + (int64_t)(ts.tv_nsec / 1000LL);
}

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
	if (!codec || !in || in_len == 0 || !out || out_cap == 0) {
		return -1;
	}
	int64_t start_us = mdd_monotonic_us();
	int64_t deadline_us = start_us + MDD_MEDIACODEC_TOTAL_BUDGET_US;

	ssize_t in_idx = AMediaCodec_dequeueInputBuffer(codec, MDD_MEDIACODEC_INPUT_WAIT_US);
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
	int try_again = 0;
	int config_frames = 0;
	for (;;) {
		int64_t now_us = mdd_monotonic_us();
		int64_t remaining_us = deadline_us - now_us;
		if (remaining_us <= 0) {
			break;
		}
		int64_t step_us = remaining_us < MDD_MEDIACODEC_OUTPUT_STEP_US ? remaining_us : MDD_MEDIACODEC_OUTPUT_STEP_US;
		ssize_t out_idx = AMediaCodec_dequeueOutputBuffer(codec, &info, step_us);
		if (out_idx >= 0) {
			if (info.size == 0 || (info.flags & AMEDIACODEC_BUFFER_FLAG_CODEC_CONFIG) != 0) {
				AMediaCodec_releaseOutputBuffer(codec, (size_t)out_idx, false);
				if (++config_frames > MDD_MEDIACODEC_MAX_CFG_FRAMES) {
					AMediaCodec_flush(codec);
					return -6;
				}
				continue;
			}
			size_t out_buf_cap = 0;
			uint8_t *out_buf = AMediaCodec_getOutputBuffer(codec, (size_t)out_idx, &out_buf_cap);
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
			if (++format_changes > MDD_MEDIACODEC_MAX_FORMAT_CHG) {
				AMediaCodec_flush(codec);
				return -6;
			}
			continue;
		}
		if (out_idx == AMEDIACODEC_INFO_TRY_AGAIN_LATER) {
			if (++try_again >= MDD_MEDIACODEC_MAX_TRY_AGAIN) {
				break;
			}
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
	"time"
	"unsafe"
)

const (
	amrNBSupported          = true
	mediaCodecTotalWaitBudget = time.Duration(C.MDD_MEDIACODEC_TOTAL_BUDGET_US) * time.Microsecond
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

type amrNBCodecOps struct {
	createEncoder func(bitrate int32) unsafe.Pointer
	createDecoder func() unsafe.Pointer
	destroyCodec  func(codec unsafe.Pointer)
	transcode     func(codec unsafe.Pointer, in []byte, ptsUs uint64, out []byte) int
}

func defaultAMRNBCodecOps() amrNBCodecOps {
	return amrNBCodecOps{
		createEncoder: func(bitrate int32) unsafe.Pointer {
			return unsafe.Pointer(C.mdd_create_amrnb_encoder(C.int32_t(bitrate)))
		},
		createDecoder: func() unsafe.Pointer {
			return unsafe.Pointer(C.mdd_create_amrnb_decoder())
		},
		destroyCodec: func(codec unsafe.Pointer) {
			C.mdd_destroy_mediacodec((*C.AMediaCodec)(codec))
		},
		transcode: transcodeAMRNBBuffer,
	}
}

func transcodeAMRNBBuffer(codec unsafe.Pointer, in []byte, ptsUs uint64, out []byte) int {
	if codec == nil || len(in) == 0 || len(out) == 0 {
		return -1
	}
	return int(C.mdd_mediacodec_transcode(
		(*C.AMediaCodec)(codec),
		(*C.uint8_t)(&in[0]),
		C.size_t(len(in)),
		C.uint64_t(ptsUs),
		(*C.uint8_t)(&out[0]),
		C.size_t(len(out)),
	))
}

type amrNBCodec struct {
	encMu         sync.Mutex
	decMu         sync.Mutex
	encoders      [8]unsafe.Pointer
	encoderFailed [8]bool
	decoder       unsafe.Pointer
	requestedMode atomic.Int32
	config        AMRNBConfig
	mode          int
	frame         uint64
	closed        atomic.Bool
	closeOnce     sync.Once
	ops           amrNBCodecOps
}

func openAMRNBCodec(config AMRNBConfig) (*amrNBCodec, error) {
	return openAMRNBCodecWithOps(config, defaultAMRNBCodecOps())
}

func openAMRNBCodecWithOps(config AMRNBConfig, ops amrNBCodecOps) (*amrNBCodec, error) {
	normalized, mode, err := normalizeAMRNBConfig(config)
	if err != nil {
		return nil, err
	}
	if mode < 0 || mode >= len(amrNBModeBitrates) {
		return nil, fmt.Errorf("%w: invalid initial AMR mode %d", ErrInvalidConfig, mode)
	}
	enc := ops.createEncoder(amrNBModeBitrates[mode])
	dec := ops.createDecoder()
	if enc == nil || dec == nil {
		if enc != nil {
			ops.destroyCodec(enc)
		}
		if dec != nil {
			ops.destroyCodec(dec)
		}
		return nil, fmt.Errorf("initialize Android AMediaCodec AMR-NB (audio/3gpp)")
	}
	codec := &amrNBCodec{
		decoder: dec,
		config:  normalized,
		mode:    mode,
		ops:     ops,
	}
	codec.encoders[mode] = enc
	codec.requestedMode.Store(int32(mode))
	return codec, nil
}

func (codec *amrNBCodec) ValidateRTP(payload []byte) error {
	if codec == nil {
		return ErrClosed
	}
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
	if codec.closed.Load() {
		return nil, ErrClosed
	}

	mode := nextAMRNBMode(codec.config, codec.mode, int(codec.requestedMode.Load()), codec.frame)
	enc := codec.encoders[mode]
	if enc == nil && !codec.encoderFailed[mode] {
		if nextEnc := codec.ops.createEncoder(amrNBModeBitrates[mode]); nextEnc != nil {
			codec.encoders[mode] = nextEnc
			enc = nextEnc
		} else {
			codec.encoderFailed[mode] = true
		}
	}
	if enc != nil {
		codec.mode = mode
	} else {
		enc = codec.encoders[codec.mode]
		if enc == nil {
			for idx := range codec.encoders {
				if codec.encoders[idx] != nil {
					enc = codec.encoders[idx]
					codec.mode = idx
					break
				}
			}
		}
	}
	if enc == nil {
		return nil, ErrClosed
	}

	var storage [64]byte
	ptsUs := codec.frame * 20000
	length := codec.ops.transcode(enc, pcm, ptsUs, storage[:])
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
	if cmr >= 0 && cmr <= 7 && codec.config.ModeSet&(1<<uint(cmr)) != 0 {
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
	length := codec.ops.transcode(codec.decoder, storage, 0, pcm)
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
		for idx, enc := range codec.encoders {
			if enc != nil {
				codec.ops.destroyCodec(enc)
				codec.encoders[idx] = nil
			}
		}
		codec.encMu.Unlock()
		codec.decMu.Lock()
		if codec.decoder != nil {
			codec.ops.destroyCodec(codec.decoder)
			codec.decoder = nil
		}
		codec.decMu.Unlock()
	})
}
