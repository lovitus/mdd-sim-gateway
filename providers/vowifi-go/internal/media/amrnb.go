// SPDX-License-Identifier: AGPL-3.0-only

package media

import "fmt"

const (
	amrNBDefaultMode = 7 // MR122, matching the previously deployed Asterisk path.
	amrNBCMRNone     = 15
)

// RFC 4867 section 3.6, AMR speech bits for frame types 0 through 8.
var amrNBFrameBits = [...]int{95, 103, 118, 134, 148, 159, 204, 244, 39}

// AMRNBConfig constrains the existing encoder, not the RTP packing format.
// Its zero value preserves unrestricted, single-frame bandwidth-efficient AMR.
type AMRNBConfig struct {
	ModeSet      uint8
	ChangePeriod int
	NeighborOnly bool
}

func lowestAMRNBMode(modeSet uint8) int {
	for mode := 0; mode < 8; mode++ {
		if modeSet&(1<<uint(mode)) != 0 {
			return mode
		}
	}
	return amrNBDefaultMode
}

func normalizeAMRNBConfig(config AMRNBConfig) (AMRNBConfig, int, error) {
	mode := amrNBDefaultMode
	if config.ModeSet == 0 {
		config.ModeSet = 0xff
	} else {
		// Deliberate low-bandwidth policy: start at the lowest negotiated mode.
		// CMR=15 means no request, not an instruction to increase the bitrate.
		// Keep this mode unless the peer requests a valid mode from the set.
		mode = lowestAMRNBMode(config.ModeSet)
	}
	if config.ChangePeriod == 0 {
		config.ChangePeriod = 1
	}
	if config.ChangePeriod != 1 && config.ChangePeriod != 2 {
		return AMRNBConfig{}, 0, fmt.Errorf("%w: unsupported AMR mode change period", ErrInvalidConfig)
	}
	return config, mode, nil
}

func nextAMRNBMode(config AMRNBConfig, mode, requested int, frame uint64) int {
	if config.ModeSet == 0 {
		config.ModeSet = 0xff
	}
	if mode < 0 || mode > 7 || config.ModeSet&(1<<uint(mode)) == 0 {
		mode = lowestAMRNBMode(config.ModeSet)
	}
	if requested < 0 || requested > 7 || config.ModeSet&(1<<uint(requested)) == 0 {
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
	for next := mode + step; next >= 0 && next <= 7; next += step {
		if config.ModeSet&(1<<uint(next)) != 0 {
			return next
		}
	}
	return mode
}

func validateAMRNBRTP(config AMRNBConfig, payload []byte) error {
	_, _, frameType, err := unpackAMRNBFrame(payload)
	if err == nil && frameType >= 0 && frameType < 8 {
		modeSet := config.ModeSet
		if modeSet == 0 {
			modeSet = 0xff
		}
		if modeSet&(1<<uint(frameType)) == 0 {
			return fmt.Errorf("%w: AMR frame outside negotiated mode set", ErrInvalidPayload)
		}
	}
	return err
}

// packAMRNBFrame converts RFC 4867 storage frames into the single-channel,
// single-frame bandwidth-efficient RTP form used by the old production
// Asterisk codec. No codec algorithm is reimplemented here.
func packAMRNBFrame(storage []byte) ([]byte, error) {
	if len(storage) < 1 {
		return nil, fmt.Errorf("%w: AMR storage frame is truncated", ErrInvalidPayload)
	}
	frameType := int((storage[0] >> 3) & 0x0f)
	quality := int((storage[0] >> 2) & 0x01)
	bits, supported := amrNBFrameBitCount(frameType)
	if storage[0]&0x80 != 0 || !supported {
		return nil, fmt.Errorf("%w: unsupported AMR storage frame type %d", ErrInvalidPayload, frameType)
	}
	storageBytes := (bits + 7) / 8
	if len(storage) != storageBytes+1 {
		return nil, fmt.Errorf("%w: AMR storage frame type %d has %d bytes, want %d", ErrInvalidPayload, frameType, len(storage), storageBytes+1)
	}
	payload := make([]byte, (10+bits+7)/8)
	writeBits(payload, 0, amrNBCMRNone, 4)
	writeBits(payload, 4, 0, 1) // F=0: exactly one frame per RTP packet.
	writeBits(payload, 5, frameType, 4)
	writeBits(payload, 9, quality, 1)
	for bit := 0; bit < bits; bit++ {
		writeBits(payload, 10+bit, readBit(storage[1:], bit), 1)
	}
	return payload, nil
}

func unpackAMRNBFrame(payload []byte) (storage []byte, cmr int, frameType int, err error) {
	if len(payload) < 2 {
		return nil, 0, 0, fmt.Errorf("%w: AMR RTP payload is truncated", ErrInvalidPayload)
	}
	cmr = readBits(payload, 0, 4)
	if readBits(payload, 4, 1) != 0 {
		return nil, 0, 0, fmt.Errorf("%w: compound AMR RTP payload is not supported", ErrInvalidPayload)
	}
	frameType = readBits(payload, 5, 4)
	quality := readBits(payload, 9, 1)
	bits, supported := amrNBFrameBitCount(frameType)
	if !supported {
		return nil, 0, 0, fmt.Errorf("%w: unsupported AMR RTP frame type %d", ErrInvalidPayload, frameType)
	}
	wantBytes := (10 + bits + 7) / 8
	if len(payload) != wantBytes {
		return nil, 0, 0, fmt.Errorf("%w: AMR RTP frame type %d has %d bytes, want %d", ErrInvalidPayload, frameType, len(payload), wantBytes)
	}
	if padding := wantBytes*8 - (10 + bits); padding > 0 && readBits(payload, 10+bits, padding) != 0 {
		return nil, 0, 0, fmt.Errorf("%w: AMR RTP padding is non-zero", ErrInvalidPayload)
	}
	storage = make([]byte, 1+(bits+7)/8)
	storage[0] = byte(frameType<<3 | quality<<2)
	for bit := 0; bit < bits; bit++ {
		writeBits(storage[1:], bit, readBit(payload, 10+bit), 1)
	}
	return storage, cmr, frameType, nil
}

func amrNBFrameBitCount(frameType int) (int, bool) {
	if frameType >= 0 && frameType < len(amrNBFrameBits) {
		return amrNBFrameBits[frameType], true
	}
	if frameType == 15 { // RFC 4867 NO_DATA during remote DTX.
		return 0, true
	}
	return 0, false
}

func readBit(buffer []byte, offset int) int {
	return int((buffer[offset/8] >> (7 - offset%8)) & 1)
}

func readBits(buffer []byte, offset, count int) int {
	value := 0
	for index := 0; index < count; index++ {
		value = value<<1 | readBit(buffer, offset+index)
	}
	return value
}

func writeBits(buffer []byte, offset, value, count int) {
	for index := 0; index < count; index++ {
		bit := (value >> (count - index - 1)) & 1
		position := offset + index
		mask := byte(1 << (7 - position%8))
		if bit == 1 {
			buffer[position/8] |= mask
		} else {
			buffer[position/8] &^= mask
		}
	}
}
