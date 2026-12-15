// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	// mediaCodecSteadyWaitBudget bounds per-frame wait once an AMediaCodec
	// handle has completed its initial BufferPool/format handshake.
	mediaCodecSteadyWaitBudget = 10 * time.Millisecond
	// mediaCodecColdWaitBudget accommodates Android Codec2 (media.swcodec)
	// Binder + ION BufferPool cold-start and initial OUTPUT_FORMAT_CHANGED
	// before the handle produces its first output frame.
	mediaCodecColdWaitBudget = 80 * time.Millisecond
)

var (
	amrNBMagicHeader = []byte("#!AMR\n")
	amrWBMagicHeader = []byte("#!AMR-WB\n")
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

type amrNBCodecOps struct {
	createEncoder func(bitrate int32) unsafe.Pointer
	createDecoder func() unsafe.Pointer
	destroyCodec  func(codec unsafe.Pointer)
	transcode     func(codec unsafe.Pointer, in []byte, ptsUs uint64, budget time.Duration, out []byte) int
}

type mediaCodecAMRNB struct {
	encMu         sync.Mutex
	decMu         sync.Mutex
	encoders      [8]unsafe.Pointer
	encoderPrimed [8]bool
	encoderFailed [8]bool
	decoder       unsafe.Pointer
	decoderPrimed bool
	requestedMode atomic.Int32
	config        AMRNBConfig
	mode          int
	frame         uint64
	decFrame      uint64
	closed        atomic.Bool
	closeOnce     sync.Once
	ops           amrNBCodecOps
}

func openAMRNBCodecWithOps(config AMRNBConfig, ops amrNBCodecOps) (*mediaCodecAMRNB, error) {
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
	codec := &mediaCodecAMRNB{
		decoder: dec,
		config:  normalized,
		mode:    mode,
		ops:     ops,
	}
	codec.encoders[mode] = enc
	codec.requestedMode.Store(int32(mode))
	return codec, nil
}

func (codec *mediaCodecAMRNB) ValidateRTP(payload []byte) error {
	if codec == nil {
		return ErrClosed
	}
	return validateAMRNBRTP(codec.config, payload)
}

func (codec *mediaCodecAMRNB) EncodePCM(pcm []byte) ([]byte, error) {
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
			codec.encoderPrimed[mode] = false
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

	activeMode := codec.mode
	budget := mediaCodecSteadyWaitBudget
	if !codec.encoderPrimed[activeMode] {
		budget = mediaCodecColdWaitBudget
	}

	var storage [64]byte
	ptsUs := (codec.frame + 1) * 20000
	length := codec.ops.transcode(enc, pcm, ptsUs, budget, storage[:])
	if length <= 0 || length > len(storage) {
		return nil, fmt.Errorf("android AMediaCodec AMR-NB encode failed (%d)", length)
	}
	codec.encoderPrimed[activeMode] = true
	codec.frame++
	encoded := storage[:length]
	if len(encoded) > len(amrNBMagicHeader) && bytes.HasPrefix(encoded, amrNBMagicHeader) {
		encoded = encoded[len(amrNBMagicHeader):]
	}
	return packAMRNBFrame(encoded)
}

func (codec *mediaCodecAMRNB) DecodeRTP(payload []byte) ([]byte, error) {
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
	budget := mediaCodecSteadyWaitBudget
	if !codec.decoderPrimed {
		budget = mediaCodecColdWaitBudget
	}
	pcm := make([]byte, PCMFrameBytes)
	codec.decFrame++
	length := codec.ops.transcode(codec.decoder, storage, codec.decFrame*20000, budget, pcm)
	if length != PCMFrameBytes {
		return nil, fmt.Errorf("android AMediaCodec AMR-NB decode returned %d bytes", length)
	}
	codec.decoderPrimed = true
	return pcm, nil
}

func (codec *mediaCodecAMRNB) Close() {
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
				codec.encoderPrimed[idx] = false
			}
		}
		codec.encMu.Unlock()
		codec.decMu.Lock()
		if codec.decoder != nil {
			codec.ops.destroyCodec(codec.decoder)
			codec.decoder = nil
			codec.decoderPrimed = false
		}
		codec.decMu.Unlock()
	})
}

type amrWBCodecOps struct {
	createEncoder func(bitrate int32) unsafe.Pointer
	createDecoder func() unsafe.Pointer
	destroyCodec  func(codec unsafe.Pointer)
	transcode     func(codec unsafe.Pointer, in []byte, ptsUs uint64, budget time.Duration, out []byte) int
}

type mediaCodecAMRWB struct {
	encMu         sync.Mutex
	decMu         sync.Mutex
	encoders      [9]unsafe.Pointer
	encoderPrimed [9]bool
	encoderFailed [9]bool
	decoder       unsafe.Pointer
	decoderPrimed bool
	requestedMode atomic.Int32
	config        AMRWBConfig
	mode          int
	frame         uint64
	decFrame      uint64
	closed        atomic.Bool
	closeOnce     sync.Once
	ops           amrWBCodecOps
}

func openAMRWBCodecWithOps(config AMRWBConfig, ops amrWBCodecOps) (*mediaCodecAMRWB, error) {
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
	codec := &mediaCodecAMRWB{
		decoder: dec,
		config:  normalized,
		mode:    mode,
		ops:     ops,
	}
	codec.encoders[mode] = enc
	codec.requestedMode.Store(int32(mode))
	return codec, nil
}

func (codec *mediaCodecAMRWB) ValidateRTP(payload []byte) error {
	if codec == nil {
		return ErrClosed
	}
	return validateAMRWBRTP(codec.config, payload)
}

func (codec *mediaCodecAMRWB) EncodePCM(pcm []byte) ([]byte, error) {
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
	targetMode := nextAMRWBMode(codec.config, codec.mode, int(codec.requestedMode.Load()), codec.frame)
	if targetMode < 0 || targetMode >= len(codec.encoders) {
		targetMode = prevMode
	}
	if codec.encoders[targetMode] == nil && !codec.encoderFailed[targetMode] {
		if enc := codec.ops.createEncoder(amrWBModeBitrates[targetMode]); enc != nil {
			codec.encoders[targetMode] = enc
			codec.encoderPrimed[targetMode] = false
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

	budget := mediaCodecSteadyWaitBudget
	if !codec.encoderPrimed[targetMode] {
		budget = mediaCodecColdWaitBudget
	}
	var storage [96]byte
	ptsUs := (codec.frame + 1) * 20000
	n := codec.ops.transcode(enc, pcm16Bytes[:], ptsUs, budget, storage[:])
	if n <= 0 || n > len(storage) {
		return nil, fmt.Errorf("encode Android AMediaCodec AMR-WB failed (%d)", n)
	}
	codec.encoderPrimed[targetMode] = true
	codec.frame++
	encoded := storage[:n]
	if len(encoded) > len(amrWBMagicHeader) && bytes.HasPrefix(encoded, amrWBMagicHeader) {
		encoded = encoded[len(amrWBMagicHeader):]
	}
	return packAMRWBFrame(encoded, codec.config.OctetAlign)
}

func (codec *mediaCodecAMRWB) DecodeRTP(payload []byte) ([]byte, error) {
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
	budget := mediaCodecSteadyWaitBudget
	if !codec.decoderPrimed {
		budget = mediaCodecColdWaitBudget
	}
	var pcm16Bytes [amrWBPcmBytes]byte
	codec.decFrame++
	n := codec.ops.transcode(codec.decoder, storage, codec.decFrame*20000, budget, pcm16Bytes[:])
	if n != amrWBPcmBytes {
		return nil, fmt.Errorf("decode Android AMediaCodec AMR-WB returned %d bytes, want %d", n, amrWBPcmBytes)
	}
	codec.decoderPrimed = true
	var samples16 [amrWBFrameSamples]int16
	for i := 0; i < amrWBFrameSamples; i++ {
		samples16[i] = int16(binary.LittleEndian.Uint16(pcm16Bytes[i*2:]))
	}
	return resample16kTo8kPCM(samples16[:], nil)
}

func (codec *mediaCodecAMRWB) Close() {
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
				codec.encoderPrimed[i] = false
			}
		}
		codec.encMu.Unlock()

		codec.decMu.Lock()
		if codec.decoder != nil {
			codec.ops.destroyCodec(codec.decoder)
			codec.decoder = nil
			codec.decoderPrimed = false
		}
		codec.decMu.Unlock()
	})
}
