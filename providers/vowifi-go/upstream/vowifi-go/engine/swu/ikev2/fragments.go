package ikev2

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const (
	encryptedFragmentBodyHeaderLength = 4
	DefaultIKEFragmentMTU             = 1152
	MaxIKEFragments                   = 16
	DefaultReassemblyTTL              = 5 * time.Second
)

var (
	ErrInvalidEncryptedFragment    = errors.New("invalid ikev2 encrypted fragment payload")
	ErrIncompleteEncryptedFragment = errors.New("incomplete ikev2 encrypted fragment sequence")
	ErrEncryptedFragmentIntegrity  = errors.New("encrypted fragment integrity check failed")
	ErrDuplicateEncryptedFragment  = errors.New("duplicate encrypted fragment")
)

type EncryptedFragment struct {
	FragmentNumber uint16
	TotalFragments uint16
	EncryptedData  []byte
}

func (f EncryptedFragment) MarshalBinary() ([]byte, error) {
	if f.FragmentNumber == 0 {
		return nil, fmt.Errorf("%w: fragment number is zero", ErrInvalidEncryptedFragment)
	}
	if f.TotalFragments == 0 {
		return nil, fmt.Errorf("%w: total fragments is zero", ErrInvalidEncryptedFragment)
	}
	if f.FragmentNumber > f.TotalFragments {
		return nil, fmt.Errorf("%w: fragment %d > total %d", ErrInvalidEncryptedFragment, f.FragmentNumber, f.TotalFragments)
	}
	if len(f.EncryptedData) == 0 {
		return nil, fmt.Errorf("%w: encrypted data is empty", ErrInvalidEncryptedFragment)
	}
	if encryptedFragmentBodyHeaderLength+len(f.EncryptedData)+4 > 0xffff {
		return nil, fmt.Errorf("%w: %w: payload length %d", ErrInvalidEncryptedFragment, ErrInvalidLength, encryptedFragmentBodyHeaderLength+len(f.EncryptedData)+4)
	}
	out := make([]byte, encryptedFragmentBodyHeaderLength, encryptedFragmentBodyHeaderLength+len(f.EncryptedData))
	binary.BigEndian.PutUint16(out[0:2], f.FragmentNumber)
	binary.BigEndian.PutUint16(out[2:4], f.TotalFragments)
	out = append(out, f.EncryptedData...)
	return out, nil
}

func ParseEncryptedFragment(data []byte) (EncryptedFragment, error) {
	if len(data) <= encryptedFragmentBodyHeaderLength {
		return EncryptedFragment{}, fmt.Errorf("%w: body length %d", ErrInvalidEncryptedFragment, len(data))
	}
	fragmentNumber := binary.BigEndian.Uint16(data[0:2])
	totalFragments := binary.BigEndian.Uint16(data[2:4])
	if fragmentNumber == 0 {
		return EncryptedFragment{}, fmt.Errorf("%w: fragment number is zero", ErrInvalidEncryptedFragment)
	}
	if totalFragments == 0 {
		return EncryptedFragment{}, fmt.Errorf("%w: total fragments is zero", ErrInvalidEncryptedFragment)
	}
	if fragmentNumber > totalFragments {
		return EncryptedFragment{}, fmt.Errorf("%w: fragment %d > total %d", ErrInvalidEncryptedFragment, fragmentNumber, totalFragments)
	}
	return EncryptedFragment{
		FragmentNumber: fragmentNumber,
		TotalFragments: totalFragments,
		EncryptedData:  append([]byte(nil), data[encryptedFragmentBodyHeaderLength:]...),
	}, nil
}

func EncryptedFragmentPayload(nextPayload uint8, fragment EncryptedFragment) (Payload, error) {
	body, err := fragment.MarshalBinary()
	if err != nil {
		return Payload{}, err
	}
	return Payload{Type: PayloadSKF, NextPayload: nextPayload, Body: body}, nil
}

// ProtectMessageFragmented protects inner payloads as a single SK message when
// it fits within mtu, or splits it into RFC 7383 PayloadSKF fragments (capped
// at MaxIKEFragments).
func ProtectMessageFragmented(header Header, keys IKEKeys, fromInitiator bool, inner []Payload, mtu int) ([][]byte, error) {
	if mtu <= 0 {
		mtu = DefaultIKEFragmentMTU
	}
	_, singleRaw, err := ProtectMessage(header, keys, fromInitiator, inner, nil)
	if err != nil {
		return nil, err
	}
	if len(singleRaw) <= mtu {
		return [][]byte{singleRaw}, nil
	}
	firstInner, innerBytes, err := MarshalPayloads(inner)
	if err != nil {
		return nil, err
	}
	blockSize := keys.Profile.EncryptionBlockSize
	icvLen := keys.Profile.IntegrityChecksumLength
	// Header(28) + SKF generic header(4) + frag header(4) + IV(blockSize) + ICV
	fixedOverhead := HeaderLength + 4 + encryptedFragmentBodyHeaderLength + blockSize + icvLen
	if mtu <= fixedOverhead+blockSize {
		return nil, fmt.Errorf("%w: fragment MTU %d too small", ErrInvalidEncryptedFragment, mtu)
	}
	maxCipherPlain := mtu - fixedOverhead
	var maxChunk int
	if keys.Profile.EncryptionID == ENCR_AES_CBC {
		aligned := (maxCipherPlain / blockSize) * blockSize
		if aligned < blockSize {
			aligned = blockSize
		}
		maxChunk = aligned - 1 // Reserve >=1 byte for PKCS/IKE padding length octet.
	} else {
		maxChunk = maxCipherPlain - 1
	}
	if maxChunk <= 0 {
		return nil, fmt.Errorf("%w: fragment MTU %d too small for chunking", ErrInvalidEncryptedFragment, mtu)
	}
	total := (len(innerBytes) + maxChunk - 1) / maxChunk
	if total == 0 {
		total = 1
	}
	if total > MaxIKEFragments {
		return nil, fmt.Errorf("%w: %d fragments exceeds maximum %d", ErrInvalidEncryptedFragment, total, MaxIKEFragments)
	}
	packets := make([][]byte, 0, total)
	for i := 0; i < total; i++ {
		start := i * maxChunk
		end := start + maxChunk
		if end > len(innerBytes) {
			end = len(innerBytes)
		}
		next := PayloadNoNext
		if i == 0 {
			next = firstInner
		}
		fragRaw, err := protectSKFFragment(header, keys, fromInitiator, next, uint16(i+1), uint16(total), innerBytes[start:end], nil)
		if err != nil {
			return nil, err
		}
		packets = append(packets, fragRaw)
	}
	return packets, nil
}

func protectSKFFragment(header Header, keys IKEKeys, fromInitiator bool, nextPayload uint8, fragNum, totalFrags uint16, chunk, iv []byte) ([]byte, error) {
	blockSize := keys.Profile.EncryptionBlockSize
	var err error
	if len(iv) == 0 {
		iv, err = randomBytes(rand.Reader, blockSize)
		if err != nil {
			return nil, err
		}
	}
	if len(iv) != blockSize {
		return nil, fmt.Errorf("%w: IV length %d != %d", ErrInvalidSKPayload, len(iv), blockSize)
	}
	switch keys.Profile.EncryptionID {
	case ENCR_AES_CBC:
		plain := padIKEPlaintext(chunk, blockSize)
		encrKey, integKey := keysForDirection(keys, fromInitiator)
		ciphertext, err := encryptAESCBC(encrKey, iv, plain)
		if err != nil {
			return nil, err
		}
		icvLen := keys.Profile.IntegrityChecksumLength
		encData := make([]byte, 0, len(iv)+len(ciphertext)+icvLen)
		encData = append(encData, iv...)
		encData = append(encData, ciphertext...)
		encData = append(encData, make([]byte, icvLen)...)
		payload, err := EncryptedFragmentPayload(nextPayload, EncryptedFragment{
			FragmentNumber: fragNum,
			TotalFragments: totalFrags,
			EncryptedData:  encData,
		})
		if err != nil {
			return nil, err
		}
		msg := Message{Header: header, Payloads: []Payload{payload}}
		rawWithZeros, err := msg.MarshalBinary()
		if err != nil {
			return nil, err
		}
		checksum, err := IntegrityChecksum(keys.Profile, integKey, rawWithZeros[:len(rawWithZeros)-icvLen])
		if err != nil {
			return nil, err
		}
		raw := append([]byte(nil), rawWithZeros...)
		copy(raw[len(raw)-icvLen:], checksum)
		return raw, nil

	case ENCR_AES_GCM_16:
		encrKey, _ := keysForDirection(keys, fromInitiator)
		aead, salt, err := aesGCMIKEAEAD(encrKey, keys.Profile.IntegrityChecksumLength)
		if err != nil {
			return nil, err
		}
		plain := padIKEPlaintext(chunk, 1)
		encData := make([]byte, 0, len(iv)+len(plain)+aead.Overhead())
		encData = append(encData, iv...)
		encData = append(encData, make([]byte, len(plain)+aead.Overhead())...)
		payload, err := EncryptedFragmentPayload(nextPayload, EncryptedFragment{
			FragmentNumber: fragNum,
			TotalFragments: totalFrags,
			EncryptedData:  encData,
		})
		if err != nil {
			return nil, err
		}
		msg := Message{Header: header, Payloads: []Payload{payload}}
		rawWithZeros, err := msg.MarshalBinary()
		if err != nil {
			return nil, err
		}
		aad, err := ikeSKFAssociatedData(rawWithZeros)
		if err != nil {
			return nil, err
		}
		sealed := aead.Seal(nil, aesGCMIKENonce(salt, iv), plain, aad)
		raw := append([]byte(nil), rawWithZeros...)
		copy(raw[HeaderLength+4+encryptedFragmentBodyHeaderLength+len(iv):], sealed)
		return raw, nil

	default:
		return nil, fmt.Errorf("%w: ENCR %d", ErrUnsupportedTransform, keys.Profile.EncryptionID)
	}
}

func ikeSKFAssociatedData(raw []byte) ([]byte, error) {
	if len(raw) < HeaderLength+4+encryptedFragmentBodyHeaderLength {
		return nil, fmt.Errorf("%w: SKF associated data too short", ErrInvalidSKPayload)
	}
	return raw[:HeaderLength+4+encryptedFragmentBodyHeaderLength], nil
}

func unprotectSingleSKFFragment(raw []byte, msg Message, keys IKEKeys, fromInitiator bool) (uint8, EncryptedFragment, []byte, error) {
	skfPayload := msg.Payloads[0]
	frag, err := ParseEncryptedFragment(skfPayload.Body)
	if err != nil {
		return 0, EncryptedFragment{}, nil, err
	}
	switch keys.Profile.EncryptionID {
	case ENCR_AES_CBC:
		blockSize := keys.Profile.EncryptionBlockSize
		icvLen := keys.Profile.IntegrityChecksumLength
		if len(frag.EncryptedData) < blockSize+icvLen || len(raw) < icvLen {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w: fragment body too short", ErrInvalidSKPayload, ErrEncryptedFragmentIntegrity)
		}
		bodyNoICV := frag.EncryptedData[:len(frag.EncryptedData)-icvLen]
		gotICV := frag.EncryptedData[len(frag.EncryptedData)-icvLen:]
		encrKey, integKey := keysForDirection(keys, fromInitiator)
		expected, err := IntegrityChecksum(keys.Profile, integKey, raw[:len(raw)-icvLen])
		if err != nil {
			return 0, EncryptedFragment{}, nil, err
		}
		if len(gotICV) != len(expected) || !constantTimeEqual(gotICV, expected) {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w", ErrInvalidSKPayload, ErrEncryptedFragmentIntegrity)
		}
		iv := bodyNoICV[:blockSize]
		ciphertext := bodyNoICV[blockSize:]
		plain, err := decryptAESCBC(encrKey, iv, ciphertext)
		if err != nil {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w", ErrEncryptedFragmentIntegrity, err)
		}
		chunk, err := unpadIKEPlaintext(plain)
		if err != nil {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w", ErrEncryptedFragmentIntegrity, err)
		}
		return skfPayload.NextPayload, frag, chunk, nil

	case ENCR_AES_GCM_16:
		ivLen := keys.Profile.EncryptionBlockSize
		tagLen := keys.Profile.IntegrityChecksumLength
		if len(frag.EncryptedData) < ivLen+tagLen+1 {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w: fragment body too short", ErrInvalidSKPayload, ErrEncryptedFragmentIntegrity)
		}
		iv := frag.EncryptedData[:ivLen]
		ciphertext := frag.EncryptedData[ivLen:]
		encrKey, _ := keysForDirection(keys, fromInitiator)
		aead, salt, err := aesGCMIKEAEAD(encrKey, tagLen)
		if err != nil {
			return 0, EncryptedFragment{}, nil, err
		}
		aad, err := ikeSKFAssociatedData(raw)
		if err != nil {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w", ErrEncryptedFragmentIntegrity, err)
		}
		plain, err := aead.Open(nil, aesGCMIKENonce(salt, iv), ciphertext, aad)
		if err != nil {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w", ErrInvalidSKPayload, ErrEncryptedFragmentIntegrity)
		}
		chunk, err := unpadIKEPlaintext(plain)
		if err != nil {
			return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: %w", ErrEncryptedFragmentIntegrity, err)
		}
		return skfPayload.NextPayload, frag, chunk, nil

	default:
		return 0, EncryptedFragment{}, nil, fmt.Errorf("%w: ENCR %d", ErrUnsupportedTransform, keys.Profile.EncryptionID)
	}
}

func constantTimeEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

type fragmentAssemblyKey struct {
	initSPI  uint64
	respSPI  uint64
	exchange uint8
	msgID    uint32
	isResp   bool
}

type fragmentAssemblyEntry struct {
	createdAt        time.Time
	total            uint16
	count            uint16
	firstNextPayload uint8
	chunks           [][]byte
}

// ReassembledMessage holds a completely reassembled, authenticated SK payload
// and its SHA-256 anti-replay digest.
type ReassembledMessage struct {
	Message Message
	Inner   []Payload
	Digest  [32]byte
}

// FragmentReassembler enforces bounded RFC 7383 reassembly (max fragments per
// message ID, bounded TTL, per-fragment integrity verification, duplicate/bounds
// checks, and anti-replay digest tracking across reassembled payloads).
type FragmentReassembler struct {
	maxFragments int
	ttl          time.Duration
	now          func() time.Time
	entries      map[fragmentAssemblyKey]*fragmentAssemblyEntry
	completed    map[fragmentAssemblyKey][32]byte
	completedSeq []fragmentAssemblyKey
}

func NewFragmentReassembler(maxFragments int, ttl time.Duration) *FragmentReassembler {
	if maxFragments <= 0 || maxFragments > MaxIKEFragments {
		maxFragments = MaxIKEFragments
	}
	if ttl <= 0 {
		ttl = DefaultReassemblyTTL
	}
	return &FragmentReassembler{
		maxFragments: maxFragments,
		ttl:          ttl,
		now:          time.Now,
		entries:      make(map[fragmentAssemblyKey]*fragmentAssemblyEntry),
		completed:    make(map[fragmentAssemblyKey][32]byte),
	}
}

func (r *FragmentReassembler) SetClock(now func() time.Time) {
	if r != nil && now != nil {
		r.now = now
	}
}

func (r *FragmentReassembler) AddFragment(raw []byte, keys IKEKeys, fromInitiator bool) (ReassembledMessage, bool, error) {
	if err := validateKeySet(keys); err != nil {
		return ReassembledMessage{}, false, err
	}
	msg, err := ParseMessage(raw)
	if err != nil {
		return ReassembledMessage{}, false, err
	}
	if len(msg.Payloads) != 1 || msg.Payloads[0].Type != PayloadSKF {
		return ReassembledMessage{}, false, fmt.Errorf("%w: expected single SKF payload", ErrInvalidEncryptedFragment)
	}
	nextPayload, frag, chunk, err := unprotectSingleSKFFragment(raw, msg, keys, fromInitiator)
	if err != nil {
		return ReassembledMessage{}, false, err
	}
	if int(frag.TotalFragments) > r.maxFragments {
		return ReassembledMessage{}, false, fmt.Errorf("%w: total fragments %d exceeds limit %d", ErrInvalidEncryptedFragment, frag.TotalFragments, r.maxFragments)
	}
	now := r.now()
	r.expireLocked(now)

	key := fragmentAssemblyKey{
		initSPI:  msg.Header.InitiatorSPI,
		respSPI:  msg.Header.ResponderSPI,
		exchange: msg.Header.ExchangeType,
		msgID:    msg.Header.MessageID,
		isResp:   msg.Header.Flags&FlagResponse != 0,
	}
	entry, exists := r.entries[key]
	if !exists {
		if len(r.entries) >= 32 {
			return ReassembledMessage{}, false, fmt.Errorf("%w: too many active fragment assemblies", ErrInvalidEncryptedFragment)
		}
		entry = &fragmentAssemblyEntry{
			createdAt: now,
			total:     frag.TotalFragments,
			chunks:    make([][]byte, frag.TotalFragments),
		}
		r.entries[key] = entry
	}
	if entry.total != frag.TotalFragments {
		delete(r.entries, key)
		return ReassembledMessage{}, false, fmt.Errorf("%w: mismatched total fragments %d != %d", ErrInvalidEncryptedFragment, frag.TotalFragments, entry.total)
	}
	idx := int(frag.FragmentNumber - 1)
	if entry.chunks[idx] != nil {
		return ReassembledMessage{}, false, fmt.Errorf("%w: %w %d", ErrInvalidEncryptedFragment, ErrDuplicateEncryptedFragment, frag.FragmentNumber)
	}
	entry.chunks[idx] = chunk
	entry.count++
	if frag.FragmentNumber == 1 {
		entry.firstNextPayload = nextPayload
	}
	if entry.count < entry.total {
		return ReassembledMessage{}, false, nil
	}

	delete(r.entries, key)
	var totalLen int
	for _, c := range entry.chunks {
		totalLen += len(c)
	}
	combined := make([]byte, 0, totalLen)
	for _, c := range entry.chunks {
		combined = append(combined, c...)
	}
	digestInput := make([]byte, 0, 5+len(combined))
	var idBuf [4]byte
	binary.BigEndian.PutUint32(idBuf[:], msg.Header.MessageID)
	digestInput = append(digestInput, idBuf[:]...)
	digestInput = append(digestInput, entry.firstNextPayload)
	digestInput = append(digestInput, combined...)
	digest := sha256.Sum256(digestInput)

	if prevDigest, seen := r.completed[key]; seen {
		if prevDigest != digest {
			return ReassembledMessage{}, false, fmt.Errorf("%w: reassembled anti-replay digest mismatch", ErrInvalidEncryptedFragment)
		}
	} else {
		r.completed[key] = digest
		r.completedSeq = append(r.completedSeq, key)
		if len(r.completedSeq) > 64 {
			delete(r.completed, r.completedSeq[0])
			r.completedSeq = r.completedSeq[1:]
		}
	}

	inner, err := ParsePayloads(entry.firstNextPayload, combined)
	if err != nil {
		return ReassembledMessage{}, false, err
	}
	msg.Payloads = []Payload{{
		Type:        PayloadSK,
		NextPayload: entry.firstNextPayload,
		Body:        combined,
	}}
	return ReassembledMessage{
		Message: msg,
		Inner:   inner,
		Digest:  digest,
	}, true, nil
}

func (r *FragmentReassembler) expireLocked(now time.Time) {
	for k, entry := range r.entries {
		if now.Sub(entry.createdAt) > r.ttl {
			delete(r.entries, k)
		}
	}
}

// UnprotectMessageFragments reassembles and authenticates either a single SK
// message or a complete sequence of SKF fragments.
func UnprotectMessageFragments(packets [][]byte, keys IKEKeys, fromInitiator bool) (Message, []Payload, error) {
	if len(packets) == 0 {
		return Message{}, nil, fmt.Errorf("%w: empty packet slice", ErrInvalidEncryptedFragment)
	}
	if len(packets) == 1 {
		msg, err := ParseMessage(packets[0])
		if err == nil && len(msg.Payloads) == 1 && msg.Payloads[0].Type == PayloadSK {
			return UnprotectMessage(packets[0], keys, fromInitiator)
		}
	}
	r := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
	for _, pkt := range packets {
		res, done, err := r.AddFragment(pkt, keys, fromInitiator)
		if err != nil {
			return Message{}, nil, err
		}
		if done {
			return res.Message, res.Inner, nil
		}
	}
	return Message{}, nil, ErrIncompleteEncryptedFragment
}

func matchesExchangeResponseHeader(request Header, response Header) bool {
	if response.Version>>4 != 2 || response.Flags&FlagResponse == 0 ||
		(response.Flags^request.Flags)&FlagInitiator == 0 ||
		response.InitiatorSPI != request.InitiatorSPI ||
		response.ExchangeType != request.ExchangeType ||
		response.MessageID != request.MessageID {
		return false
	}
	initial := request.ExchangeType == ExchangeIKE_SA_INIT && request.MessageID == 0 && request.ResponderSPI == 0
	return initial || response.ResponderSPI == request.ResponderSPI
}

// exchangeProtectedMessage encrypts inner payloads (fragmenting with RFC 7383
// PayloadSKF when fragmentationSupported is true and the protected SK packet
// exceeds DefaultIKEFragmentMTU), transmits over transport, and reassembles any
// multi-fragment PayloadSKF response using a bounded FragmentReassembler.
func exchangeProtectedMessage(
	ctx context.Context,
	transport InitTransport,
	keys IKEKeys,
	header Header,
	fromInitiator bool,
	inner []Payload,
	iv []byte,
	fragmentationSupported bool,
) ([]byte, []byte, Message, []Payload, error) {
	if transport == nil {
		return nil, nil, Message{}, nil, errors.New("IKE transport is nil")
	}
	_, singleRaw, err := ProtectMessage(header, keys, fromInitiator, inner, iv)
	if err != nil {
		return nil, nil, Message{}, nil, err
	}
	requests := [][]byte{singleRaw}
	reqBytes := singleRaw
	if fragmentationSupported && len(singleRaw) > DefaultIKEFragmentMTU {
		frags, fragErr := ProtectMessageFragmented(header, keys, fromInitiator, inner, DefaultIKEFragmentMTU)
		if fragErr != nil {
			return nil, nil, Message{}, nil, fragErr
		}
		requests = frags
		reqBytes = frags[0]
	}

	var respMsg Message
	var respInner []Payload
	var respBytes []byte
	newAcceptor := func() func(pkt []byte) (bool, error) {
		reassembler := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
		return func(pkt []byte) (bool, error) {
			hdr, parseErr := ParseHeader(pkt)
			if parseErr != nil {
				return false, nil
			}
			if !matchesExchangeResponseHeader(header, hdr) {
				return false, nil
			}
			parsed, parseErr := ParseMessage(pkt)
			if parseErr != nil {
				return false, nil
			}
			if len(parsed.Payloads) == 1 && parsed.Payloads[0].Type == PayloadSKF {
				reassembled, done, fragErr := reassembler.AddFragment(pkt, keys, !fromInitiator)
				if fragErr != nil {
					// RFC 7383 §2.6 / §2.6.1: silently ignore duplicate or bad-ICV SKF fragments
					// and continue waiting for legitimate fragments.
					if errors.Is(fragErr, ErrDuplicateEncryptedFragment) || errors.Is(fragErr, ErrEncryptedFragmentIntegrity) {
						return false, nil
					}
					return false, fragErr
				}
				if !done {
					return false, nil
				}
				respMsg = reassembled.Message
				respInner = reassembled.Inner
				respBytes = append([]byte(nil), pkt...)
				return true, nil
			}
			unprotected, payloads, unpErr := UnprotectMessage(pkt, keys, !fromInitiator)
			if unpErr != nil {
				return false, unpErr
			}
			respMsg = unprotected
			respInner = payloads
			respBytes = append([]byte(nil), pkt...)
			return true, nil
		}
	}

	if perAttempt, ok := transport.(perAttemptPacketExchangeTransport); ok {
		if err := perAttempt.exchangeIKEPacketsPerAttempt(ctx, requests, newAcceptor); err != nil {
			return nil, nil, Message{}, nil, err
		}
		return reqBytes, respBytes, respMsg, respInner, nil
	}

	if packetTransport, ok := transport.(PacketExchangeTransport); ok {
		if err := packetTransport.ExchangeIKEPackets(ctx, requests, newAcceptor()); err != nil {
			return nil, nil, Message{}, nil, err
		}
		return reqBytes, respBytes, respMsg, respInner, nil
	}

	if len(requests) != 1 {
		return nil, nil, Message{}, nil, fmt.Errorf("%w: transport does not support multi-fragment IKE requests (%d fragments)", ErrInvalidEncryptedFragment, len(requests))
	}
	respBytes, err = transport.ExchangeIKE(ctx, reqBytes)
	if err != nil {
		return nil, nil, Message{}, nil, err
	}
	respMsg, respInner, err = UnprotectMessage(respBytes, keys, !fromInitiator)
	if err != nil {
		return nil, nil, Message{}, nil, err
	}
	return reqBytes, respBytes, respMsg, respInner, nil
}
