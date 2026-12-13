// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"encoding/binary"
	"fmt"
)

const (
	amrWBDefaultMode  = 8 // 23.85 kbps when unrestricted
	amrWBCMRNone      = 15
	amrWBFrameSamples = FrameSamples * 2 // 320 samples @ 16 kHz = 20 ms
	amrWBPcmBytes     = amrWBFrameSamples * 2
)

// RFC 4867 section 3.6, AMR-WB speech bits for frame types 0 through 8.
var amrWBFrameBits = [...]int{132, 177, 253, 285, 317, 365, 397, 461, 477}

// AMRWBConfig configures RFC 4867 AMR-WB mode selection and framing.
// Its zero value allows all 9 modes (0-8) in single-frame bandwidth-efficient RTP.
type AMRWBConfig struct {
	ModeSet      uint16
	ChangePeriod int
	NeighborOnly bool
	OctetAlign   bool
}

func lowestAMRWBMode(modeSet uint16) int {
	for mode := 0; mode <= 8; mode++ {
		if modeSet&(1<<uint(mode)) != 0 {
			return mode
		}
	}
	return amrWBDefaultMode
}

func normalizeAMRWBConfig(config AMRWBConfig) (AMRWBConfig, int, error) {
	mode := amrWBDefaultMode
	if config.ModeSet == 0 {
		config.ModeSet = 0x01ff
	} else {
		config.ModeSet &= 0x01ff
		if config.ModeSet == 0 {
			return AMRWBConfig{}, 0, fmt.Errorf("%w: AMR-WB mode set cannot be empty", ErrInvalidConfig)
		}
		mode = lowestAMRWBMode(config.ModeSet)
	}
	if config.ChangePeriod == 0 {
		config.ChangePeriod = 1
	}
	if config.ChangePeriod != 1 && config.ChangePeriod != 2 {
		return AMRWBConfig{}, 0, fmt.Errorf("%w: unsupported AMR-WB mode change period", ErrInvalidConfig)
	}
	return config, mode, nil
}

func nextAMRWBMode(config AMRWBConfig, mode, requested int, frame uint64) int {
	modeSet := config.ModeSet & 0x01ff
	if modeSet == 0 {
		modeSet = 0x01ff
	}
	if mode < 0 || mode > 8 || modeSet&(1<<uint(mode)) == 0 {
		mode = lowestAMRWBMode(modeSet)
	}
	if requested < 0 || requested > 8 || modeSet&(1<<uint(requested)) == 0 {
		return mode
	}
	if config.ChangePeriod <= 0 || frame%uint64(config.ChangePeriod) != 0 || requested == mode {
		return mode
	}
	if !config.NeighborOnly {
		return requested
	}
	step := 1
	if requested < mode {
		step = -1
	}
	for next := mode + step; next >= 0 && next <= 8; next += step {
		if modeSet&(1<<uint(next)) != 0 {
			return next
		}
	}
	return mode
}

func validateAMRWBRTP(config AMRWBConfig, payload []byte) error {
	_, _, frameType, err := unpackAMRWBFrame(payload, config.OctetAlign)
	if err == nil && frameType >= 0 && frameType <= 8 {
		modeSet := config.ModeSet & 0x01ff
		if modeSet == 0 {
			modeSet = 0x01ff
		}
		if modeSet&(1<<uint(frameType)) == 0 {
			return fmt.Errorf("%w: AMR-WB frame outside negotiated mode set", ErrInvalidPayload)
		}
	}
	return err
}

// packAMRWBFrame converts an RFC 4867 AMR-WB storage frame (1-byte ToC + speech bits)
// into a single-frame bandwidth-efficient or octet-aligned RTP payload.
func packAMRWBFrame(storage []byte, octetAlign bool) ([]byte, error) {
	if len(storage) < 1 {
		return nil, fmt.Errorf("%w: AMR-WB storage frame is truncated", ErrInvalidPayload)
	}
	frameType := int((storage[0] >> 3) & 0x0f)
	quality := int((storage[0] >> 2) & 0x01)
	bits, supported := amrWBFrameBitCount(frameType)
	if storage[0]&0x80 != 0 || !supported {
		return nil, fmt.Errorf("%w: unsupported AMR-WB storage frame type %d", ErrInvalidPayload, frameType)
	}
	storageBytes := (bits + 7) / 8
	if len(storage) != storageBytes+1 {
		return nil, fmt.Errorf("%w: AMR-WB storage frame type %d has %d bytes, want %d", ErrInvalidPayload, frameType, len(storage), storageBytes+1)
	}
	if octetAlign {
		payload := make([]byte, 2+storageBytes)
		payload[0] = byte(amrWBCMRNone << 4)
		payload[1] = byte(frameType<<3 | quality<<2)
		copy(payload[2:], storage[1:])
		if padding := storageBytes*8 - bits; padding > 0 && storageBytes > 0 {
			payload[len(payload)-1] &= 0xff << padding
		}
		return payload, nil
	}
	payload := make([]byte, (10+bits+7)/8)
	writeBits(payload, 0, amrWBCMRNone, 4)
	writeBits(payload, 4, 0, 1) // F=0: single frame
	writeBits(payload, 5, frameType, 4)
	writeBits(payload, 9, quality, 1)
	for bit := 0; bit < bits; bit++ {
		writeBits(payload, 10+bit, readBit(storage[1:], bit), 1)
	}
	return payload, nil
}

func unpackAMRWBFrame(payload []byte, octetAlign bool) (storage []byte, cmr int, frameType int, err error) {
	if len(payload) < 2 {
		return nil, 0, 0, fmt.Errorf("%w: AMR-WB RTP payload is truncated", ErrInvalidPayload)
	}
	if octetAlign {
		if payload[0]&0x0f != 0 {
			return nil, 0, 0, fmt.Errorf("%w: octet-aligned AMR-WB CMR reserved bits non-zero", ErrInvalidPayload)
		}
		cmr = int(payload[0] >> 4)
		if payload[1]&0x80 != 0 {
			return nil, 0, 0, fmt.Errorf("%w: compound AMR-WB RTP payload is not supported", ErrInvalidPayload)
		}
		if payload[1]&0x03 != 0 {
			return nil, 0, 0, fmt.Errorf("%w: octet-aligned AMR-WB ToC padding non-zero", ErrInvalidPayload)
		}
		frameType = int((payload[1] >> 3) & 0x0f)
		quality := int((payload[1] >> 2) & 0x01)
		bits, supported := amrWBFrameBitCount(frameType)
		if !supported {
			return nil, 0, 0, fmt.Errorf("%w: unsupported AMR-WB RTP frame type %d", ErrInvalidPayload, frameType)
		}
		storageBytes := (bits + 7) / 8
		wantBytes := 2 + storageBytes
		if len(payload) != wantBytes {
			return nil, 0, 0, fmt.Errorf("%w: AMR-WB RTP frame type %d has %d bytes, want %d", ErrInvalidPayload, frameType, len(payload), wantBytes)
		}
		if padding := storageBytes*8 - bits; padding > 0 && storageBytes > 0 {
			mask := byte((1 << padding) - 1)
			if payload[len(payload)-1]&mask != 0 {
				return nil, 0, 0, fmt.Errorf("%w: AMR-WB octet-aligned padding is non-zero", ErrInvalidPayload)
			}
		}
		storage = make([]byte, 1+storageBytes)
		storage[0] = byte(frameType<<3 | quality<<2)
		copy(storage[1:], payload[2:])
		return storage, cmr, frameType, nil
	}

	cmr = readBits(payload, 0, 4)
	if readBits(payload, 4, 1) != 0 {
		return nil, 0, 0, fmt.Errorf("%w: compound AMR-WB RTP payload is not supported", ErrInvalidPayload)
	}
	frameType = readBits(payload, 5, 4)
	quality := readBits(payload, 9, 1)
	bits, supported := amrWBFrameBitCount(frameType)
	if !supported {
		return nil, 0, 0, fmt.Errorf("%w: unsupported AMR-WB RTP frame type %d", ErrInvalidPayload, frameType)
	}
	wantBytes := (10 + bits + 7) / 8
	if len(payload) != wantBytes {
		return nil, 0, 0, fmt.Errorf("%w: AMR-WB RTP frame type %d has %d bytes, want %d", ErrInvalidPayload, frameType, len(payload), wantBytes)
	}
	if padding := wantBytes*8 - (10 + bits); padding > 0 && readBits(payload, 10+bits, padding) != 0 {
		return nil, 0, 0, fmt.Errorf("%w: AMR-WB RTP padding is non-zero", ErrInvalidPayload)
	}
	storage = make([]byte, 1+(bits+7)/8)
	storage[0] = byte(frameType<<3 | quality<<2)
	for bit := 0; bit < bits; bit++ {
		writeBits(storage[1:], bit, readBit(payload, 10+bit), 1)
	}
	return storage, cmr, frameType, nil
}

func amrWBFrameBitCount(frameType int) (int, bool) {
	if frameType >= 0 && frameType < len(amrWBFrameBits) {
		return amrWBFrameBits[frameType], true
	}
	if frameType == 9 { // SID comfort noise frame (40 bits = 5 bytes)
		return 40, true
	}
	if frameType == 14 || frameType == 15 { // SPEECH_LOST or NO_DATA
		return 0, true
	}
	return 0, false
}

// resample8kTo16kPCM upsamples one 20ms 8 kHz PCM frame (320 bytes = 160 samples)
// into 320 int16 samples (16 kHz) using linear interpolation.
func resample8kTo16kPCM(pcm8 []byte, dst []int16) ([]int16, error) {
	if len(pcm8) != PCMFrameBytes {
		return nil, fmt.Errorf("%w: PCM frame must be %d bytes", ErrInvalidConfig, PCMFrameBytes)
	}
	if cap(dst) < amrWBFrameSamples {
		dst = make([]int16, amrWBFrameSamples)
	} else {
		dst = dst[:amrWBFrameSamples]
	}
	for i := 0; i < FrameSamples; i++ {
		s0 := int16(binary.LittleEndian.Uint16(pcm8[i*2:]))
		dst[i*2] = s0
		if i+1 < FrameSamples {
			s1 := int16(binary.LittleEndian.Uint16(pcm8[(i+1)*2:]))
			dst[i*2+1] = int16((int32(s0) + int32(s1)) / 2)
		} else {
			dst[i*2+1] = s0
		}
	}
	return dst, nil
}

// resample16kTo8kPCM downsamples one 20ms 16 kHz PCM frame (320 samples) into
// one 20ms 8 kHz PCM frame (320 bytes) using a symmetric [1,2,1]/4 low-pass filter.
func resample16kTo8kPCM(pcm16 []int16, dst []byte) ([]byte, error) {
	if len(pcm16) != amrWBFrameSamples {
		return nil, fmt.Errorf("%w: decoded AMR-WB frame must have %d samples", ErrInvalidPayload, amrWBFrameSamples)
	}
	if cap(dst) < PCMFrameBytes {
		dst = make([]byte, PCMFrameBytes)
	} else {
		dst = dst[:PCMFrameBytes]
	}
	for i := 0; i < FrameSamples; i++ {
		center := 2 * i
		left := center - 1
		if left < 0 {
			left = 0
		}
		right := center + 1
		if right >= amrWBFrameSamples {
			right = amrWBFrameSamples - 1
		}
		v := (int32(pcm16[left]) + 2*int32(pcm16[center]) + int32(pcm16[right]) + 2) >> 2
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		binary.LittleEndian.PutUint16(dst[i*2:], uint16(int16(v)))
	}
	return dst, nil
}
