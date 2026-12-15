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
	MDD_MEDIACODEC_TOTAL_BUDGET_US    = 10000, // <= 10ms steady-state wait budget per 20ms audio frame.
	MDD_MEDIACODEC_INPUT_WAIT_US      = 2000,  // <= 2ms waiting for an input buffer in steady state.
	MDD_MEDIACODEC_COLD_INPUT_WAIT_US = 15000, // <= 15ms waiting for an input buffer on cold-start.
	MDD_MEDIACODEC_OUTPUT_STEP_US     = 2000,  // <= 2ms per output dequeue attempt.
	MDD_MEDIACODEC_MAX_POLL_STEPS     = 128,   // Clock-failure guard without cutting deadline_us short.
	MDD_MEDIACODEC_MAX_STALE_DRAIN    = 8,
	MDD_MEDIACODEC_MAX_FORMAT_CHG     = 8,
	MDD_MEDIACODEC_MAX_CFG_FRAMES     = 4,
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

static void mdd_drain_pending_outputs(AMediaCodec *codec) {
	AMediaCodecBufferInfo stale_info;
	for (int drain = 0; drain < MDD_MEDIACODEC_MAX_STALE_DRAIN; drain++) {
		memset(&stale_info, 0, sizeof(stale_info));
		ssize_t stale_idx = AMediaCodec_dequeueOutputBuffer(codec, &stale_info, 0);
		if (stale_idx >= 0) {
			AMediaCodec_releaseOutputBuffer(codec, (size_t)stale_idx, false);
			continue;
		}
		if (stale_idx == AMEDIACODEC_INFO_OUTPUT_FORMAT_CHANGED) {
			AMediaFormat *fmt = AMediaCodec_getOutputFormat(codec);
			if (fmt) {
				AMediaFormat_delete(fmt);
			}
			continue;
		}
		if (stale_idx == AMEDIACODEC_INFO_OUTPUT_BUFFERS_CHANGED) {
			continue;
		}
		break;
	}
}

static int mdd_mediacodec_transcode(AMediaCodec *codec, const uint8_t *in, size_t in_len, uint64_t pts_us, int64_t budget_us, uint8_t *out, size_t out_cap) {
	if (!codec || !in || in_len == 0 || !out || out_cap == 0) {
		return -1;
	}
	if (budget_us <= 0) {
		budget_us = MDD_MEDIACODEC_TOTAL_BUDGET_US;
	}
	int64_t start_us = mdd_monotonic_us();
	int64_t deadline_us = start_us + budget_us;

	// Drain any late output buffer completed after a previous deadline expiry without resetting Codec2.
	mdd_drain_pending_outputs(codec);

	int64_t input_wait_us = budget_us > MDD_MEDIACODEC_TOTAL_BUDGET_US
		? MDD_MEDIACODEC_COLD_INPUT_WAIT_US
		: MDD_MEDIACODEC_INPUT_WAIT_US;
	if (input_wait_us > budget_us) {
		input_wait_us = budget_us;
	}

	ssize_t in_idx = AMediaCodec_dequeueInputBuffer(codec, input_wait_us);
	if (in_idx < 0) {
		// All input slots are wedged even after draining completed outputs; flush as last resort.
		AMediaCodec_flush(codec);
		int64_t retry_wait_us = deadline_us - mdd_monotonic_us();
		if (retry_wait_us <= 0) {
			return -2;
		}
		if (retry_wait_us > input_wait_us) {
			retry_wait_us = input_wait_us;
		}
		in_idx = AMediaCodec_dequeueInputBuffer(codec, retry_wait_us);
		if (in_idx < 0) {
			return -2;
		}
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
	int config_frames = 0;
	int stale_frames = 0;
	for (int step = 0; step < MDD_MEDIACODEC_MAX_POLL_STEPS; step++) {
		int64_t now_us = mdd_monotonic_us();
		int64_t remaining_us = deadline_us - now_us;
		if (remaining_us <= 0) {
			break;
		}
		int64_t step_us = remaining_us < MDD_MEDIACODEC_OUTPUT_STEP_US ? remaining_us : MDD_MEDIACODEC_OUTPUT_STEP_US;
		memset(&info, 0, sizeof(info));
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
			if (pts_us > 0 && info.presentationTimeUs > 0 && (uint64_t)info.presentationTimeUs < pts_us) {
				AMediaCodec_releaseOutputBuffer(codec, (size_t)out_idx, false);
				if (++stale_frames > MDD_MEDIACODEC_MAX_STALE_DRAIN) {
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
		if (out_idx == AMEDIACODEC_INFO_OUTPUT_FORMAT_CHANGED) {
			AMediaFormat *new_fmt = AMediaCodec_getOutputFormat(codec);
			if (new_fmt) {
				AMediaFormat_delete(new_fmt);
			}
			if (++format_changes > MDD_MEDIACODEC_MAX_FORMAT_CHG) {
				AMediaCodec_flush(codec);
				return -6;
			}
			continue;
		}
		if (out_idx == AMEDIACODEC_INFO_OUTPUT_BUFFERS_CHANGED) {
			if (++format_changes > MDD_MEDIACODEC_MAX_FORMAT_CHG) {
				AMediaCodec_flush(codec);
				return -6;
			}
			continue;
		}
		if (out_idx == AMEDIACODEC_INFO_TRY_AGAIN_LATER) {
			continue;
		}
		AMediaCodec_flush(codec);
		return -6;
	}
	// Do not flush on output deadline expiry: Codec2 stays warm and finishes in-flight work,
	// which is drained non-blockingly on the next frame.
	return -7;
}
*/
import "C"

import (
	"time"
	"unsafe"
)

const (
	amrNBSupported            = true
	mediaCodecTotalWaitBudget = time.Duration(C.MDD_MEDIACODEC_TOTAL_BUDGET_US) * time.Microsecond
)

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

func transcodeAMRNBBuffer(codec unsafe.Pointer, in []byte, ptsUs uint64, budget time.Duration, out []byte) int {
	if codec == nil || len(in) == 0 || len(out) == 0 {
		return -1
	}
	return int(C.mdd_mediacodec_transcode(
		(*C.AMediaCodec)(codec),
		(*C.uint8_t)(&in[0]),
		C.size_t(len(in)),
		C.uint64_t(ptsUs),
		C.int64_t(budget/time.Microsecond),
		(*C.uint8_t)(&out[0]),
		C.size_t(len(out)),
	))
}

func openAMRNBCodec(config AMRNBConfig) (frameCodec, error) {
	return openAMRNBCodecWithOps(config, defaultAMRNBCodecOps())
}
