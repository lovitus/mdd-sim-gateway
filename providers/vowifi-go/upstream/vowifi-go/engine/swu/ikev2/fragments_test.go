package ikev2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestEncryptedFragmentPayloadMarshalParseRoundTrip(t *testing.T) {
	fragment := EncryptedFragment{
		FragmentNumber: 2,
		TotalFragments: 3,
		EncryptedData:  []byte{0xa1, 0xa2, 0xa3, 0xa4, 0xa5},
	}
	payload, err := EncryptedFragmentPayload(PayloadIDi, fragment)
	if err != nil {
		t.Fatalf("EncryptedFragmentPayload() error = %v", err)
	}
	msg := Message{
		Header: Header{
			InitiatorSPI: 0x0102030405060708,
			ResponderSPI: 0x1112131415161718,
			ExchangeType: ExchangeIKE_AUTH,
			Flags:        FlagInitiator,
			MessageID:    9,
		},
		Payloads: []Payload{payload},
	}
	raw, err := msg.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary() error = %v", err)
	}
	if raw[16] != PayloadSKF || raw[28] != PayloadIDi {
		t.Fatalf("outer next=%d fragment next=%d", raw[16], raw[28])
	}
	parsed, err := ParseMessage(raw)
	if err != nil {
		t.Fatalf("ParseMessage() error = %v", err)
	}
	if len(parsed.Payloads) != 1 || parsed.Payloads[0].Type != PayloadSKF || parsed.Payloads[0].NextPayload != PayloadIDi {
		t.Fatalf("parsed payloads=%+v", parsed.Payloads)
	}
	parsedFragment, err := ParseEncryptedFragment(parsed.Payloads[0].Body)
	if err != nil {
		t.Fatalf("ParseEncryptedFragment() error = %v", err)
	}
	if parsedFragment.FragmentNumber != fragment.FragmentNumber ||
		parsedFragment.TotalFragments != fragment.TotalFragments ||
		!bytes.Equal(parsedFragment.EncryptedData, fragment.EncryptedData) {
		t.Fatalf("fragment=%+v data=%x", parsedFragment, parsedFragment.EncryptedData)
	}
}

func TestParseEncryptedFragmentRejectsInvalidBoundaries(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{"short", []byte{0, 1, 0}},
		{"empty encrypted data", []byte{0, 1, 0, 1}},
		{"zero fragment number", []byte{0, 0, 0, 1, 0xaa}},
		{"zero total fragments", []byte{0, 1, 0, 0, 0xaa}},
		{"fragment after total", []byte{0, 3, 0, 2, 0xaa}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseEncryptedFragment(tt.body)
			if !errors.Is(err, ErrInvalidEncryptedFragment) {
				t.Fatalf("ParseEncryptedFragment() err=%v, want ErrInvalidEncryptedFragment", err)
			}
		})
	}
}

func TestEncryptedFragmentMarshalRejectsInvalidBoundaries(t *testing.T) {
	tests := []struct {
		name     string
		fragment EncryptedFragment
		wantErr  error
	}{
		{"zero fragment number", EncryptedFragment{TotalFragments: 1, EncryptedData: []byte{0xaa}}, ErrInvalidEncryptedFragment},
		{"zero total fragments", EncryptedFragment{FragmentNumber: 1, EncryptedData: []byte{0xaa}}, ErrInvalidEncryptedFragment},
		{"fragment after total", EncryptedFragment{FragmentNumber: 2, TotalFragments: 1, EncryptedData: []byte{0xaa}}, ErrInvalidEncryptedFragment},
		{"empty encrypted data", EncryptedFragment{FragmentNumber: 1, TotalFragments: 1}, ErrInvalidEncryptedFragment},
		{"too large", EncryptedFragment{FragmentNumber: 1, TotalFragments: 1, EncryptedData: []byte(strings.Repeat("x", 0xffff))}, ErrInvalidLength},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.fragment.MarshalBinary()
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("MarshalBinary() err=%v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestMarshalPayloadsRejectsPayloadAfterEncryptedFragment(t *testing.T) {
	fragment, err := EncryptedFragmentPayload(PayloadIDi, EncryptedFragment{
		FragmentNumber: 1,
		TotalFragments: 2,
		EncryptedData:  []byte{0xaa},
	})
	if err != nil {
		t.Fatalf("EncryptedFragmentPayload() error = %v", err)
	}
	_, _, err = MarshalPayloads([]Payload{fragment, NoncePayload([]byte{0x01})})
	if !errors.Is(err, ErrInvalidLength) {
		t.Fatalf("MarshalPayloads(SKF then nonce) err=%v, want ErrInvalidLength", err)
	}
	fragment.NextPayload = PayloadNoNext
	_, _, err = MarshalPayloads([]Payload{fragment, NoncePayload([]byte{0x01})})
	if !errors.Is(err, ErrInvalidLength) {
		t.Fatalf("MarshalPayloads(SKF no inner next then nonce) err=%v, want ErrInvalidLength", err)
	}
}

func testIKEKeysForCipher(t *testing.T, encID uint16) IKEKeys {
	t.Helper()
	sa := SecurityAssociation{
		Proposals: []Proposal{{
			Number:     1,
			ProtocolID: ProtocolIKE,
			Transforms: []Transform{
				{Type: TransformENCR, ID: encID, Attributes: []TransformAttribute{KeyLengthAttribute(128)}},
				{Type: TransformPRF, ID: PRF_HMAC_SHA2_256},
				{Type: TransformINTEG, ID: INTEG_HMAC_SHA2_256_128},
				{Type: TransformDHRGroup, ID: DHGroup2048BitMODP},
			},
		}},
	}
	if encID == ENCR_AES_GCM_16 {
		sa.Proposals[0].Transforms = []Transform{
			{Type: TransformENCR, ID: ENCR_AES_GCM_16, Attributes: []TransformAttribute{KeyLengthAttribute(128)}},
			{Type: TransformPRF, ID: PRF_HMAC_SHA2_256},
			{Type: TransformDHRGroup, ID: DHGroup2048BitMODP},
		}
	}
	profile, err := KeyMaterialProfileFromSA(sa)
	if err != nil {
		t.Fatal(err)
	}
	material := make([]byte, profile.RequiredLength())
	for i := range material {
		material[i] = byte(i*13 + 7)
	}
	keys, err := SplitIKEKeys(profile, material)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestProtectAndUnprotectMessageFragmentedAESCBCAndGCM(t *testing.T) {
	largeBody := bytes.Repeat([]byte{0x42}, 2200)
	inner := []Payload{
		{Type: PayloadNotify, Body: largeBody},
		NoncePayload(bytes.Repeat([]byte{0xaa}, 32)),
	}
	header := Header{
		InitiatorSPI: 0x1122334455667788,
		ResponderSPI: 0x8877665544332211,
		ExchangeType: ExchangeIKE_AUTH,
		Flags:        FlagInitiator,
		MessageID:    3,
	}
	for _, encID := range []uint16{ENCR_AES_CBC, ENCR_AES_GCM_16} {
		keys := testIKEKeysForCipher(t, encID)
		frags, err := ProtectMessageFragmented(header, keys, true, inner, 1024)
		if err != nil {
			t.Fatalf("enc=%d ProtectMessageFragmented error=%v", encID, err)
		}
		if len(frags) < 3 {
			t.Fatalf("enc=%d expected >=3 fragments, got %d", encID, len(frags))
		}
		for i, pkt := range frags {
			if len(pkt) > 1024 {
				t.Fatalf("enc=%d fragment %d len=%d > 1024", encID, i+1, len(pkt))
			}
		}
		// Reverse delivery order to test out-of-order reassembly.
		reversed := [][]byte{frags[2], frags[0], frags[1]}
		if len(frags) > 3 {
			reversed = append(reversed, frags[3:]...)
		}
		msg, gotInner, err := UnprotectMessageFragments(reversed, keys, true)
		if err != nil {
			t.Fatalf("enc=%d UnprotectMessageFragments error=%v", encID, err)
		}
		if msg.Header.MessageID != 3 || len(gotInner) != 2 || !bytes.Equal(gotInner[0].Body, largeBody) {
			t.Fatalf("enc=%d reassembled payload mismatch: inner len=%d", encID, len(gotInner))
		}
	}
}

func TestFragmentReassemblerBoundsDuplicateTTLAndReplay(t *testing.T) {
	keys := testIKEKeysForCipher(t, ENCR_AES_CBC)
	header := Header{
		InitiatorSPI: 0x0102030405060708,
		ResponderSPI: 0x1112131415161718,
		ExchangeType: ExchangeINFORMATIONAL,
		Flags:        FlagInitiator,
		MessageID:    7,
	}
	inner := []Payload{{Type: PayloadNotify, Body: bytes.Repeat([]byte{0x5a}, 1600)}}

	// 1. Cap at 16 fragments max.
	tooSmallMTU, err := ProtectMessageFragmented(header, keys, true, inner, 256)
	if err != nil {
		t.Fatal(err)
	}
	if len(tooSmallMTU) <= 2 {
		t.Fatalf("expected >=3 fragments for 256B MTU, got %d", len(tooSmallMTU))
	}
	oversized := bytes.Repeat([]byte{0x77}, 4000)
	if _, err := ProtectMessageFragmented(header, keys, true, []Payload{{Type: PayloadNotify, Body: oversized}}, 256); !errors.Is(err, ErrInvalidEncryptedFragment) {
		t.Fatalf("expected fragment limit error, got %v", err)
	}

	// 2. Reject tampered fragment BEFORE buffering.
	frags, err := ProtectMessageFragmented(header, keys, true, inner, 900)
	if err != nil || len(frags) < 2 {
		t.Fatalf("frags len=%d err=%v", len(frags), err)
	}
	r := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
	tampered := append([]byte(nil), frags[0]...)
	tampered[len(tampered)-1] ^= 0xff
	if _, _, err := r.AddFragment(tampered, keys, true); !errors.Is(err, ErrInvalidSKPayload) {
		t.Fatalf("tampered fragment accepted: err=%v", err)
	}

	// 3. Reject duplicate fragment index.
	if _, complete, err := r.AddFragment(frags[0], keys, true); err != nil || complete {
		t.Fatalf("first valid fragment failed: complete=%t err=%v", complete, err)
	}
	if _, _, err := r.AddFragment(frags[0], keys, true); !errors.Is(err, ErrInvalidEncryptedFragment) {
		t.Fatalf("duplicate fragment accepted: err=%v", err)
	}

	// 4. Expire incomplete assembly after 5s TTL.
	now := time.Unix(1700000000, 0)
	rTTL := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
	rTTL.SetClock(func() time.Time { return now })
	if _, _, err := rTTL.AddFragment(frags[0], keys, true); err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * time.Second)
	// Adding fragment 2 after TTL expired starts a clean incomplete entry rather than completing stale fragment 1.
	if _, complete, err := rTTL.AddFragment(frags[1], keys, true); err != nil || complete {
		t.Fatalf("expired assembly should not complete with fragment 1: complete=%t err=%v", complete, err)
	}

	// 5. Anti-replay digest mismatch across same MessageID rejects conflicting payload.
	rReplay := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
	for _, f := range frags {
		if _, _, err := rReplay.AddFragment(f, keys, true); err != nil {
			t.Fatal(err)
		}
	}
	diffInner := []Payload{{Type: PayloadNotify, Body: bytes.Repeat([]byte{0x99}, 1600)}}
	diffFrags, err := ProtectMessageFragmented(header, keys, true, diffInner, 900)
	if err != nil {
		t.Fatal(err)
	}
	var replayErr error
	for _, f := range diffFrags {
		_, _, err := rReplay.AddFragment(f, keys, true)
		if err != nil {
			replayErr = err
		}
	}
	if !errors.Is(replayErr, ErrInvalidEncryptedFragment) {
		t.Fatalf("conflicting digest replay was accepted: err=%v", replayErr)
	}
	_ = binary.BigEndian
	_ = sha256.Size
}

type packetExchangeFunc func(ctx context.Context, requests [][]byte, accept func(packet []byte) (done bool, err error)) error

func (f packetExchangeFunc) ExchangeIKE(ctx context.Context, request []byte) ([]byte, error) {
	var out []byte
	err := f(ctx, [][]byte{request}, func(pkt []byte) (bool, error) {
		out = append([]byte(nil), pkt...)
		return true, nil
	})
	return out, err
}

func (f packetExchangeFunc) ExchangeIKEPackets(ctx context.Context, requests [][]byte, accept func(packet []byte) (done bool, err error)) error {
	return f(ctx, requests, accept)
}

func TestInitiatorIKEAuthAndInformationalSKFFragmentationAndReassembly(t *testing.T) {
	init := fakeInitResult(t)
	init.FragmentationSupported = true
	init.RequestBytes = []byte("exact-ike-sa-init-request")
	init.ResponseBytes = []byte("exact-ike-sa-init-response")
	identity := "0234100000000001@nai.epc.mnc010.mcc234.3gppnetwork.org"
	initiatorID := Identity{Type: IDRFC822Addr, Data: []byte(identity)}
	responderID := Identity{Type: IDFQDN, Data: []byte("ims")}
	remoteSPI := []byte{0x11, 0x22, 0x33, 0x44}
	aka := simAKAResult()

	var outboundAuthFragCounts []int
	responderReassembler := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
	exchanges := 0

	transport := packetExchangeFunc(func(ctx context.Context, requests [][]byte, accept func(packet []byte) (done bool, err error)) error {
		outboundAuthFragCounts = append(outboundAuthFragCounts, len(requests))
		var msg Message
		var inner []Payload
		var err error
		if len(requests) > 1 {
			msg, inner, err = UnprotectMessageFragments(requests, init.Keys, true)
		} else {
			var res ReassembledMessage
			parsed, parseErr := ParseMessage(requests[0])
			if parseErr == nil && len(parsed.Payloads) == 1 && parsed.Payloads[0].Type == PayloadSKF {
				var done bool
				res, done, err = responderReassembler.AddFragment(requests[0], init.Keys, true)
				if err == nil && !done {
					return ErrIncompleteEncryptedFragment
				}
				msg, inner = res.Message, res.Inner
			} else {
				msg, inner, err = UnprotectMessage(requests[0], init.Keys, true)
			}
		}
		if err != nil {
			return err
		}

		// Force responder replies > 1280B using a large Notify payload so responder MUST split into SKF fragments.
		padNotify := NotifyWithZeroSPI(NotifyNATDetectionSourceIP, bytes.Repeat([]byte{0x5a}, 1500))
		var respPayloads []Payload
		switch exchanges {
		case 0:
			// Oversized Configuration/Notify forces responder SKF > 1280B on initial IKE_AUTH response.
			idrPayload, _ := IdentityPayload(PayloadIDr, responderID)
			challenge := signedAKAChallenge(t, identity, aka)
			rawChallenge, _ := challenge.MarshalBinary()
			respPayloads = []Payload{idrPayload, padNotify, EAPPayload(rawChallenge)}
		case 1:
			pkt := parseTestEAP(t, inner[0].Body)
			if pkt.Code != 2 || pkt.Subtype != 1 {
				t.Fatalf("expected AKA Challenge response, got %+v", pkt)
			}
			childPayloads, _ := authSuccessChildPayloads(t, pkt.Identifier, remoteSPI)
			respPayloads = append([]Payload{padNotify}, childPayloads...)
		default:
			return errors.New("unexpected auth exchange")
		}
		exchanges++
		respFrags, err := ProtectMessageFragmented(authHeader(init, msg.Header.MessageID, false), init.Keys, false, respPayloads, DefaultIKEFragmentMTU)
		if err != nil || len(respFrags) < 2 {
			t.Fatalf("expected >=2 responder SKF fragments, got len=%d err=%v", len(respFrags), err)
		}
		// Deliver responder fragments out of order (last first) with a mismatched stale packet in between.
		_, staleRaw, staleErr := ProtectMessage(authHeader(init, msg.Header.MessageID+99, false), init.Keys, false, []Payload{NotifyWithZeroSPI(NotifyNATDetectionSourceIP, []byte{1, 2, 3, 4})}, nil)
		if staleErr != nil {
			t.Fatalf("stale ProtectMessage failed: %v", staleErr)
		}
		if done, err := accept(staleRaw); err != nil || done {
			t.Fatalf("stale packet failed: done=%t err=%v", done, err)
		}
		for i := len(respFrags) - 1; i >= 0; i-- {
			done, err := accept(respFrags[i])
			if err != nil {
				return err
			}
			if done != (i == 0) {
				t.Fatalf("unexpected done=%t at reverse fragment idx=%d", done, i)
			}
		}
		return nil
	})

	// Pass a large VendorID/TSi/Configuration so initiator's initial IKE_AUTH request exceeds 1280B and fragments outbound!
	largeConfig := Configuration{
		Type: 1,
		Attributes: []ConfigurationAttribute{
			{Type: 1, Value: bytes.Repeat([]byte{0x0a}, 1600)},
		},
	}
	res, err := RunIKE_AUTH_Full(context.Background(), FullAuthConfig{
		Transport:     RetransmitTransport{Transport: transport},
		Init:          init,
		SIM:           akaProviderStub{result: aka},
		InitiatorID:   initiatorID,
		EAPIdentity:   identity,
		ChildSPI:      []byte{1, 2, 3, 4},
		Configuration: largeConfig,
	})
	if err != nil {
		t.Fatalf("RunIKE_AUTH_Full with SKF failed: %v", err)
	}
	if res.ChildSA == nil || len(outboundAuthFragCounts) != 2 || outboundAuthFragCounts[0] < 2 {
		t.Fatalf("expected >=2 outbound fragments on initial IKE_AUTH and valid ChildSA, got counts=%v childSA=%+v", outboundAuthFragCounts, res.ChildSA)
	}

	// Verify RunInformationalExchange also fragments outbound >1280B and reassembles multi-fragment inbound over real UDPTransport!
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	serverErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		srvReassembler := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
		for {
			n, addr, readErr := pc.ReadFrom(buf)
			if readErr != nil {
				return
			}
			pkt := append([]byte(nil), buf[:n]...)
			if len(pkt) >= 4 && bytes.Equal(pkt[:4], []byte{0, 0, 0, 0}) {
				pkt = pkt[4:]
			}
			reasm, complete, addErr := srvReassembler.AddFragment(pkt, init.Keys, true)
			if addErr != nil {
				serverErr <- addErr
				return
			}
			if !complete {
				continue
			}
			respFrags, fragErr := ProtectMessageFragmented(
				informationalHeader(init, reasm.Message.Header.MessageID, false, true),
				init.Keys, false,
				[]Payload{NotifyWithZeroSPI(NotifyNATDetectionDestinationIP, bytes.Repeat([]byte{0x7c}, 1500))},
				DefaultIKEFragmentMTU,
			)
			if fragErr != nil {
				serverErr <- fragErr
				return
			}
			if len(respFrags) < 2 {
				serverErr <- errors.New("expected >=2 informational response fragments")
				return
			}
			for i := len(respFrags) - 1; i >= 0; i-- {
				if _, wErr := pc.WriteTo(append([]byte{0, 0, 0, 0}, respFrags[i]...), addr); wErr != nil {
					serverErr <- wErr
					return
				}
			}
			serverErr <- nil
			return
		}
	}()

	infoRes, err := RunInformationalExchange(context.Background(), InformationalConfig{
		Transport: UDPTransport{
			RemoteAddr:      pc.LocalAddr().String(),
			Timeout:         2 * time.Second,
			UseNonESPMarker: true,
		},
		Init:      init,
		Keys:      init.Keys,
		MessageID: 9,
		Payloads:  []Payload{NotifyWithZeroSPI(NotifyNATDetectionSourceIP, bytes.Repeat([]byte{0x3b}, 1500))},
	})
	if err != nil {
		t.Fatalf("RunInformationalExchange SKF over UDP failed: %v", err)
	}
	if srvErr := <-serverErr; srvErr != nil {
		t.Fatalf("UDP SKF responder error: %v", srvErr)
	}
	if len(infoRes.Response.Notifies) != 1 || infoRes.NextMessageID != 10 {
		t.Fatalf("unexpected informational reassembled result: %+v", infoRes)
	}
}
