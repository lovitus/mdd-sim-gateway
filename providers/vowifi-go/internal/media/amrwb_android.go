// SPDX-License-Identifier: AGPL-3.0-only

//go:build cgo && android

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
	MDD_WB_MEDIACODEC_TOTAL_BUDGET_US = 10000, // <= 10ms total wait budget per 20ms audio frame.
	MDD_WB_MEDIACODEC_INPUT_WAIT_US   = 2000,
	MDD_WB_MEDIACODEC_OUTPUT_STEP_US  = 2000,
	MDD_WB_MEDIACODEC_MAX_TRY_AGAIN   = 4,
	MDD_WB_MEDIACODEC_MAX_FORMAT_CHG  = 8,
	MDD_WB_MEDIACODEC_MAX_CFG_FRAMES  = 4,
};

static int64_t mdd_wb_monotonic_us(void) {
	struct timespec ts;
	if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) {
		return 0;
	}
	return (int64_t)ts.tv_sec * 1000000LL + (int64_t)(ts.tv_nsec / 1000LL);
}

static AMediaCodec *mdd_wb_create_encoder(int32_t bitrate) {
	AMediaCodec *codec = AMediaCodec_createEncoderByType("audio/amr-wb");
	if (!codec) {
		return NULL;
	}
	AMediaFormat *format = AMediaFormat_new();
	if (!format) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	AMediaFormat_setString(format, AMEDIAFORMAT_KEY_MIME, "audio/amr-wb");
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_SAMPLE_RATE, 16000);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_CHANNEL_COUNT, 1);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_BIT_RATE, bitrate);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_MAX_INPUT_SIZE, 640);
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

static AMediaCodec *mdd_wb_create_decoder(void) {
	AMediaCodec *codec = AMediaCodec_createDecoderByType("audio/amr-wb");
	if (!codec) {
		return NULL;
	}
	AMediaFormat *format = AMediaFormat_new();
	if (!format) {
		AMediaCodec_delete(codec);
		return NULL;
	}
	AMediaFormat_setString(format, AMEDIAFORMAT_KEY_MIME, "audio/amr-wb");
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_SAMPLE_RATE, 16000);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_CHANNEL_COUNT, 1);
	AMediaFormat_setInt32(format, AMEDIAFORMAT_KEY_MAX_INPUT_SIZE, 128);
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

static void mdd_wb_destroy_mediacodec(AMediaCodec *codec) {
	if (codec) {
		AMediaCodec_stop(codec);
		AMediaCodec_delete(codec);
	}
}

static int mdd_wb_mediacodec_transcode(AMediaCodec *codec, const uint8_t *in, size_t in_len, uint64_t pts_us, uint8_t *out, size_t out_cap) {
	if (!codec || !in || in_len == 0 || !out || out_cap == 0) {
		return -1;
	}
	int64_t start_us = mdd_wb_monotonic_us();
	int64_t deadline_us = start_us + MDD_WB_MEDIACODEC_TOTAL_BUDGET_US;

	ssize_t in_idx = AMediaCodec_dequeueInputBuffer(codec, MDD_WB_MEDIACODEC_INPUT_WAIT_US);
	if (in_idx < 0) {
		return -1;
	}
	size_t buf_size = 0;
	uint8_t *in_buf = AMediaCodec_getInputBuffer(codec, (size_t)in_idx, &buf_size);
	if (!in_buf || buf_size < in_len) {
		AMediaCodec_queueInputBuffer(codec, (size_t)in_idx, 0, 0, pts_us, 0);
		return -1;
	}
	memcpy(in_buf, in, in_len);
	if (AMediaCodec_queueInputBuffer(codec, (size_t)in_idx, 0, in_len, pts_us, 0) != AMEDIA_OK) {
		return -1;
	}

	int try_again_count = 0;
	int fmt_chg_count = 0;
	int cfg_frame_count = 0;
	for (;;) {
		int64_t remaining_us = deadline_us - mdd_wb_monotonic_us();
		if (remaining_us <= 0) {
			return -1;
		}
		int64_t step_us = MDD_WB_MEDIACODEC_OUTPUT_STEP_US;
		if (remaining_us < step_us) {
			step_us = remaining_us;
		}
		AMediaCodecBufferInfo info;
		memset(&info, 0, sizeof(info));
		ssize_t out_idx = AMediaCodec_dequeueOutputBuffer(codec, &info, step_us);
		if (out_idx >= 0) {
			if ((info.flags & AMEDIACODEC_BUFFER_FLAG_CODEC_CONFIG) != 0) {
				AMediaCodec_releaseOutputBuffer(codec, (size_t)out_idx, false);
				if (++cfg_frame_count > MDD_WB_MEDIACODEC_MAX_CFG_FRAMES) {
					return -1;
				}
				continue;
			}
			size_t out_buf_size = 0;
			uint8_t *out_buf = AMediaCodec_getOutputBuffer(codec, (size_t)out_idx, &out_buf_size);
			int copied = -1;
			if (out_buf && info.size > 0 && (size_t)info.offset + (size_t)info.size <= out_buf_size && (size_t)info.size <= out_cap) {
				memcpy(out, out_buf + info.offset, (size_t)info.size);
				copied = (int)info.size;
			}
			AMediaCodec_releaseOutputBuffer(codec, (size_t)out_idx, false);
			return copied;
		}
		if (out_idx == AMEDIACODEC_INFO_OUTPUT_FORMAT_CHANGED) {
			AMediaFormat *new_fmt = AMediaCodec_getOutputFormat(codec);
			if (new_fmt) {
				AMediaFormat_delete(new_fmt);
			}
			if (++fmt_chg_count > MDD_WB_MEDIACODEC_MAX_FORMAT_CHG) {
				return -1;
			}
			continue;
		}
		if (out_idx == AMEDIACODEC_INFO_OUTPUT_BUFFERS_CHANGED) {
			if (++fmt_chg_count > MDD_WB_MEDIACODEC_MAX_FORMAT_CHG) {
				return -1;
			}
			continue;
		}
		if (out_idx == AMEDIACODEC_INFO_TRY_AGAIN_LATER) {
			if (++try_again_count >= MDD_WB_MEDIACODEC_MAX_TRY_AGAIN) {
				return -1;
			}
			continue;
		}
		return -1;
	}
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

const amrWBSupported = true

var amrWBModeBitrates = [...]int32{
	6600,
	8850,
	12650,
	14250,
	15850,
	18250,
	19850,
	23050,
	23850,
}

type amrWBCodecOps struct {
	createEncoder func(bitrate int32) unsafe.Pointer
	createDecoder func() unsafe.Pointer
	destroyCodec  func(codec unsafe.Pointer)
	transcode     func(codec unsafe.Pointer, in []byte, ptsUs uint64, out []byte) int
}

func defaultAMRWBCodecOps() amrWBCodecOps {
	return amrWBCodecOps{
		createEncoder: func(bitrate int32) unsafe.Pointer {
			return unsafe.Pointer(C.mdd_wb_create_encoder(C.int32_t(bitrate)))
		},
		createDecoder: func() unsafe.Pointer {
			return unsafe.Pointer(C.mdd_wb_create_decoder())
		},
		destroyCodec: func(codec unsafe.Pointer) {
			C.mdd_wb_destroy_mediacodec((*C.AMediaCodec)(codec))
		},
		transcode: func(codec unsafe.Pointer, in []byte, ptsUs uint64, out []byte) int {
			if codec == nil || len(in) == 0 || len(out) == 0 {
				return -1
			}
			return int(C.mdd_wb_mediacodec_transcode(
				(*C.AMediaCodec)(codec),
				(*C.uint8_t)(&in[0]),
				C.size_t(len(in)),
				C.uint64_t(ptsUs),
				(*C.uint8_t)(&out[0]),
				C.size_t(len(out)),
			))
		},
	}
}

type amrWBCodec struct {
	encMu         sync.Mutex
	decMu         sync.Mutex
	encoders      [9]unsafe.Pointer
	encoderFailed [9]bool
	decoder       unsafe.Pointer
	requestedMode atomic.Int32
	config        AMRWBConfig
	mode          int
	frame         uint64
	decFrame      uint64
	closed        atomic.Bool
	closeOnce     sync.Once
	ops           amrWBCodecOps
}

func openAMRWBCodec(config AMRWBConfig) (frameCodec, error) {
	return openAMRWBCodecWithOps(config, defaultAMRWBCodecOps())
}

func openAMRWBCodecWithOps(config AMRWBConfig, ops amrWBCodecOps) (*amrWBCodec, error) {
	normalized, mode, err := normalizeAMRWBConfig(config)
	if err != nil {
		return nil, err
	}
	if mode < 0 || mode >= len(amrWBModeBitrates) {
		return nil, fmt.Errorf("%w: invalid initial AMR-WB mode %d", ErrInvalidConfig, mode)
	}
	enc := ops.createEncoder(amrWBModeBitrates[mode])
	dec := ops.createDecoder()
	if enc == nil || dec == nil {
		if enc != nil {
			ops.destroyCodec(enc)
		}
		if dec != nil {
			ops.destroyCodec(dec)
		}
		return nil, fmt.Errorf("initialize Android AMediaCodec AMR-WB (audio/amr-wb)")
	}
	codec := &amrWBCodec{
		decoder: dec,
		config:  normalized,
		mode:    mode,
		ops:     ops,
	}
	codec.encoders[mode] = enc
	codec.requestedMode.Store(int32(mode))
	return codec, nil
}

func (codec *amrWBCodec) ValidateRTP(payload []byte) error {
	return validateAMRWBRTP(codec.config, payload)
}

func (codec *amrWBCodec) EncodePCM(pcm []byte) ([]byte, error) {
	if codec == nil || codec.closed.Load() {
		return nil, ErrClosed
	}
	var samples16 [amrWBFrameSamples]int16
	upsampled, err := resample8kTo16kPCM(pcm, samples16[:0])
	if err != nil {
		return nil, err
	}
	var pcm16Bytes [amrWBPcmBytes]byte
	for i, s := range upsampled {
		binary.LittleEndian.PutUint16(pcm16Bytes[i*2:], uint16(s))
	}

	codec.encMu.Lock()
	defer codec.encMu.Unlock()
	if codec.closed.Load() {
		return nil, ErrClosed
	}
	prevMode := codec.mode
	codec.frame++
	targetMode := nextAMRWBMode(codec.config, codec.mode, int(codec.requestedMode.Load()), codec.frame)
	if targetMode < 0 || targetMode >= len(codec.encoders) {
		targetMode = prevMode
	}
	if codec.encoders[targetMode] == nil && !codec.encoderFailed[targetMode] {
		if enc := codec.ops.createEncoder(amrWBModeBitrates[targetMode]); enc != nil {
			codec.encoders[targetMode] = enc
		} else {
			codec.encoderFailed[targetMode] = true
			targetMode = prevMode
		}
	}
	enc := codec.encoders[targetMode]
	if enc == nil {
		targetMode = prevMode
		enc = codec.encoders[prevMode]
	}
	if enc == nil {
		return nil, ErrClosed
	}
	codec.mode = targetMode
	var storage [64]byte
	n := codec.ops.transcode(enc, pcm16Bytes[:], codec.frame*20000, storage[:])
	if n <= 0 || n > len(storage) {
		return nil, fmt.Errorf("encode Android AMediaCodec AMR-WB failed (%d)", n)
	}
	return packAMRWBFrame(storage[:n], codec.config.OctetAlign)
}

func (codec *amrWBCodec) DecodeRTP(payload []byte) ([]byte, error) {
	if codec == nil || codec.closed.Load() {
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
	if frameType == 14 || frameType == 15 {
		return make([]byte, PCMFrameBytes), nil
	}
	codec.decMu.Lock()
	defer codec.decMu.Unlock()
	if codec.closed.Load() || codec.decoder == nil {
		return nil, ErrClosed
	}
	var pcm16Bytes [amrWBPcmBytes]byte
	codec.decFrame++
	n := codec.ops.transcode(codec.decoder, storage, codec.decFrame*20000, pcm16Bytes[:])
	if n != amrWBPcmBytes {
		return nil, fmt.Errorf("decode Android AMediaCodec AMR-WB returned %d bytes, want %d", n, amrWBPcmBytes)
	}
	var samples16 [amrWBFrameSamples]int16
	for i := 0; i < amrWBFrameSamples; i++ {
		samples16[i] = int16(binary.LittleEndian.Uint16(pcm16Bytes[i*2:]))
	}
	return resample16kTo8kPCM(samples16[:], nil)
}

func (codec *amrWBCodec) Close() {
	if codec == nil {
		return
	}
	codec.closeOnce.Do(func() {
		codec.closed.Store(true)
		codec.encMu.Lock()
		for i := range codec.encoders {
			if codec.encoders[i] != nil {
				codec.ops.destroyCodec(codec.encoders[i])
				codec.encoders[i] = nil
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
