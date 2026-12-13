// SPDX-License-Identifier: AGPL-3.0-only

package outerudp

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

type exchangeResult struct {
	packet []byte
	err    error
}

func beginTestExchange(transport *Transport, ctx context.Context, id uint32) <-chan exchangeResult {
	done := make(chan exchangeResult, 1)
	go func() {
		packet, err := transport.ExchangeIKE(ctx, testIKERequest(id))
		done <- exchangeResult{packet, err}
	}()
	return done
}

func awaitTestExchange(t *testing.T, done <-chan exchangeResult) exchangeResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("exchange did not return within test bound")
		return exchangeResult{}
	}
}

func boundTestTransport(t *testing.T, timeout time.Duration) (*Transport, *datagramConn) {
	t.Helper()
	conn := newDatagramConn()
	transport, err := New(Config{DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) { return conn, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transport.Close(context.Background()) })
	if err := transport.Bind("192.0.2.10:4500", timeout); err != nil {
		t.Fatal(err)
	}
	return transport, conn
}

func finishTestInit(t *testing.T, transport *Transport, conn *datagramConn) {
	t.Helper()
	done := beginTestExchange(transport, t.Context(), 0)
	receiveDatagram(t, conn.outbound)
	conn.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if result := awaitTestExchange(t, done); result.err != nil {
		t.Fatal(result.err)
	}
}

func TestPersistentExchangeIgnoresLateAndUnrelatedIKE(t *testing.T) {
	transport, conn := boundTestTransport(t, time.Second)
	finishTestInit(t, transport, conn)
	first := beginTestExchange(transport, t.Context(), 1)
	receiveDatagram(t, conn.outbound)
	conn.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(1)...)
	if result := awaitTestExchange(t, first); result.err != nil {
		t.Fatal(result.err)
	}
	second := beginTestExchange(transport, t.Context(), 2)
	receiveDatagram(t, conn.outbound)
	// The duplicate arrives AFTER the next request was written: pre-send
	// queue draining cannot protect this interleaving on a persistent socket.
	conn.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(1)...)
	mutations := []func(*ikev2.Header){
		func(h *ikev2.Header) { h.InitiatorSPI++ },
		func(h *ikev2.Header) { h.ResponderSPI++ },
		func(h *ikev2.Header) { h.ExchangeType = ikev2.ExchangeINFORMATIONAL },
		func(h *ikev2.Header) { h.Flags &^= ikev2.FlagResponse },
		func(h *ikev2.Header) { h.Flags |= ikev2.FlagInitiator },
	}
	for _, mutate := range mutations {
		header := testIKEHeader(2, true)
		mutate(&header)
		packet, err := header.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		conn.inbound <- append([]byte{0, 0, 0, 0}, packet...)
	}
	conn.inbound <- []byte{0, 0, 0, 0, 1, 2, 3}
	want := testIKEResponse(2)
	conn.inbound <- append([]byte{0, 0, 0, 0}, want...)
	result := awaitTestExchange(t, second)
	if result.err != nil || !bytes.Equal(result.packet, want) {
		t.Fatalf("wrong reply consumed exchange: %x err=%v", result.packet, result.err)
	}
	if stats := transport.IKEStats(); stats.RequestsSent != 3 || stats.ResponseDatagrams != 9 {
		t.Fatalf("transport evidence=%+v", stats)
	}
	stats := transport.IKEStats()
	snapshot := vowifiipc.Snapshot{
		SchemaVersion: vowifiipc.SchemaVersion, LineID: "line-1", ProviderID: "provider-1", ProcessGeneration: "generation-1", Sequence: 1, ObservedAt: time.Now(),
		Runtime: vowifiipc.RuntimeStatus{Condition: vowifiipc.RuntimeFailed, IKE: &vowifiipc.IKEExchangeEvidence{
			RequestsSent: stats.RequestsSent, ResponseDatagrams: stats.ResponseDatagrams, ResponseTimeouts: stats.ResponseTimeouts}},
		Tunnel: vowifiipc.LayerStatus{Condition: vowifiipc.LayerUnknown}, IMS: vowifiipc.LayerStatus{Condition: vowifiipc.LayerUnknown},
		Voice: vowifiipc.LayerStatus{Condition: vowifiipc.LayerUnknown}, Messaging: vowifiipc.LayerStatus{Condition: vowifiipc.LayerUnknown},
	}
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("real wire counters violate the public contract: %v", err)
	}
}

func TestInitialSelectionWaitsForMatchingIKEAndAllowsZeroResponderSPI(t *testing.T) {
	transport, conn := boundTestTransport(t, time.Second)
	done := beginTestExchange(transport, t.Context(), 0)
	receiveDatagram(t, conn.outbound)
	conn.inbound <- []byte{0xff}
	conn.inbound <- []byte{1, 2, 3, 4, 5, 6, 7, 8} // ESP must not select an ePDG.
	conn.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(1)...)
	header := testIKEHeader(0, true)
	header.ResponderSPI = 0
	want, err := (ikev2.Message{Header: header, Payloads: []ikev2.Payload{
		ikev2.NotifyWithZeroSPI(ikev2.NotifyInvalidKEPayload, []byte{0, 14}),
	}}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	conn.inbound <- want // Existing unmarked-IKE compatibility stays available.
	result := awaitTestExchange(t, done)
	if result.err != nil || !bytes.Equal(result.packet, want) {
		t.Fatalf("INIT reply=%x err=%v", result.packet, result.err)
	}
	if transport.SelectedRemote() != "192.0.2.10:4500" {
		t.Fatal("matching responder not pinned")
	}
}

func TestExchangeHonorsConfiguredTimeoutAfterConnectionEstablished(t *testing.T) {
	transport, conn := boundTestTransport(t, time.Second)
	finishTestInit(t, transport, conn)
	if err := transport.Bind("192.0.2.10:4500", 30*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	done := beginTestExchange(transport, context.Background(), 1)
	receiveDatagram(t, conn.outbound)
	conn.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if result := awaitTestExchange(t, done); !errors.Is(result.err, context.DeadlineExceeded) {
		t.Fatalf("unrelated response bypassed timeout: %v", result.err)
	}
	if stats := transport.IKEStats(); stats.ResponseTimeouts != 1 {
		t.Fatalf("timeout evidence=%+v", stats)
	}
}

func TestInitialExchangeCancellationClosesOnlyPendingSocket(t *testing.T) {
	transport, conn := boundTestTransport(t, time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := beginTestExchange(transport, ctx, 0)
	receiveDatagram(t, conn.outbound)
	cancel()
	if result := awaitTestExchange(t, done); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("cancel result=%v", result.err)
	}
	if transport.SelectedRemote() != "" || conn.closeCount.Load() != 1 {
		t.Fatal("cancelled pending socket was retained")
	}
}

func TestExchangeRejectsMalformedRequestBeforeDial(t *testing.T) {
	transport, conn := boundTestTransport(t, time.Second)
	for _, packet := range [][]byte{nil, []byte("not IKE"), testIKEResponse(0), append(testIKERequest(0), 0)} {
		if _, err := transport.ExchangeIKE(t.Context(), packet); err == nil {
			t.Fatal("invalid request was accepted")
		}
	}
	if len(conn.outbound) != 0 || transport.LocalNetworkAddr() != nil {
		t.Fatal("malformed request reached network")
	}
}

func TestExchangeIKEPacketsSendsAndReassemblesSKFFragments(t *testing.T) {
	transport, conn := boundTestTransport(t, 2*time.Second)
	finishTestInit(t, transport, conn)

	encKey := bytes.Repeat([]byte{0x11}, 16)
	integKey := bytes.Repeat([]byte{0x22}, 20)
	keys := ikev2.IKEKeys{
		Profile: ikev2.KeyMaterialProfile{
			EncryptionID:            ikev2.ENCR_AES_CBC,
			EncryptionKeyLength:     16,
			EncryptionBlockSize:     16,
			IntegrityID:             ikev2.INTEG_HMAC_SHA1_96,
			IntegrityKeyLength:      20,
			IntegrityChecksumLength: 12,
			PRF:                     5,
		},
		SKAi: integKey,
		SKAr: integKey,
		SKEi: encKey,
		SKEr: encKey,
	}
	init := ikev2.InitResult{
		InitiatorSPI:           0x0102030405060708,
		ResponderSPI:           0x1112131415161718,
		Keys:                   keys,
		FragmentationSupported: true,
	}

	reqDone := make(chan struct{})
	var infoRes ikev2.InformationalResult
	var infoErr error
	go func() {
		defer close(reqDone)
		infoRes, infoErr = ikev2.RunInformationalExchange(t.Context(), ikev2.InformationalConfig{
			Transport: ikev2.RetransmitTransport{Transport: transport, AttemptTimeout: time.Second},
			Init:      init,
			Keys:      keys,
			MessageID: 5,
			Payloads:  []ikev2.Payload{ikev2.NotifyWithZeroSPI(ikev2.NotifyNATDetectionSourceIP, bytes.Repeat([]byte{0x44}, 1500))},
		})
	}()

	// Collect all outbound SKF fragments sent over outerudp.Transport and verify 4-byte non-ESP marker + reassembly.
	reassembler := ikev2.NewFragmentReassembler(ikev2.MaxIKEFragments, ikev2.DefaultReassemblyTTL)
	fragCount := 0
	for {
		dgram := receiveDatagram(t, conn.outbound)
		if !hasNonESPMarker(dgram) {
			t.Fatalf("missing 4-byte non-ESP marker on outbound IKE SKF fragment")
		}
		fragCount++
		reassembled, complete, err := reassembler.AddFragment(dgram[4:], keys, true)
		if err != nil {
			t.Fatalf("outbound fragment AddFragment failed: %v", err)
		}
		if complete {
			if len(reassembled.Inner) != 1 || fragCount < 2 {
				t.Fatalf("expected >=2 outbound fragments, got %d", fragCount)
			}
			break
		}
	}

	// Send stale MsgID packet + out-of-order responder SKF fragments back over outerudp.
	staleHdr := ikev2.Header{
		InitiatorSPI: init.InitiatorSPI,
		ResponderSPI: init.ResponderSPI,
		ExchangeType: ikev2.ExchangeINFORMATIONAL,
		Flags:        ikev2.FlagResponse,
		MessageID:    4,
	}
	_, staleRaw, _ := ikev2.ProtectMessage(staleHdr, keys, false, nil, nil)
	conn.inbound <- append([]byte{0, 0, 0, 0}, staleRaw...)

	respHdr := ikev2.Header{
		InitiatorSPI: init.InitiatorSPI,
		ResponderSPI: init.ResponderSPI,
		ExchangeType: ikev2.ExchangeINFORMATIONAL,
		Flags:        ikev2.FlagResponse,
		MessageID:    5,
	}
	respFrags, err := ikev2.ProtectMessageFragmented(respHdr, keys, false, []ikev2.Payload{
		ikev2.NotifyWithZeroSPI(ikev2.NotifyNATDetectionDestinationIP, bytes.Repeat([]byte{0x66}, 1500)),
	}, ikev2.DefaultIKEFragmentMTU)
	if err != nil || len(respFrags) < 2 {
		t.Fatalf("ProtectMessageFragmented resp len=%d err=%v", len(respFrags), err)
	}
	for i := len(respFrags) - 1; i >= 0; i-- {
		conn.inbound <- append([]byte{0, 0, 0, 0}, respFrags[i]...)
	}

	<-reqDone
	if infoErr != nil {
		t.Fatalf("RunInformationalExchange over outerudp SKF failed: %v", infoErr)
	}
	if len(infoRes.Response.Notifies) != 1 || infoRes.NextMessageID != 6 {
		t.Fatalf("unexpected infoRes: %+v", infoRes)
	}
}
