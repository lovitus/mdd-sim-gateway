// SPDX-License-Identifier: AGPL-3.0-only

package imsinbound

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/netip"
	"sync"
	"testing"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

type captureSink struct {
	submitted []SMSSubmittedEvent
	delivered []DeliveryReportEvent
	received  []IncomingSMSEvent
	incoming  []IncomingCallEvent
	ended     []CallEndedEvent
	faults    []error
	failNext  error
}

func (s *captureSink) PublishSMSSubmitted(ev SMSSubmittedEvent) error {
	if s.failNext != nil {
		return s.failNext
	}
	s.submitted = append(s.submitted, ev)
	return nil
}

func (s *captureSink) PublishSMSDelivered(ev DeliveryReportEvent) error {
	if s.failNext != nil {
		return s.failNext
	}
	s.delivered = append(s.delivered, ev)
	return nil
}

func (s *captureSink) PublishSMSReceived(ev IncomingSMSEvent) error {
	if s.failNext != nil {
		return s.failNext
	}
	s.received = append(s.received, ev)
	return nil
}

func (s *captureSink) PublishIncomingCall(ev IncomingCallEvent) { s.incoming = append(s.incoming, ev) }
func (s *captureSink) PublishCallEnded(ev CallEndedEvent)       { s.ended = append(s.ended, ev) }
func (s *captureSink) OnFault(err error)                          { s.faults = append(s.faults, err) }

type testReportTransport struct {
	fn func(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error)
}

func (t testReportTransport) RoundTripRequest(ctx context.Context, req voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	return t.fn(ctx, req)
}

func (t testReportTransport) WriteRequest(context.Context, voiceclient.SIPRequestMessage) error {
	return errors.New("unexpected one-way write")
}

func TestHandlerSMSReceivedAndFaultReporting(t *testing.T) {
	sink := &captureSink{}
	tracker := NewMessageTracker(sink)
	svc := messaging.NewService("dev-1", "234100000000001", tracker, nil)
	h, err := NewHandler(svc, tracker, sink)
	if err != nil {
		t.Fatal(err)
	}
	tpdu, err := hex.DecodeString("000ED0E7B4D97C0E9BCD00006270502143650005E8329BFD06")
	if err != nil {
		t.Fatal(err)
	}
	rpData := append([]byte{0x01, 0x21, 0x00, 0x00, byte(len(tpdu))}, tpdu...)
	res, err := h.HandleMessage(context.Background(), voicehost.IMSMessageRequest{
		FromURI: "sip:ipsmgw@uk.ims.example", ToURI: "sip:234100000000001@uk.ims.example",
		CallID: "mt-1", CSeq: 1, ContentType: messaging.IMS3GPPSMSContentType, Body: rpData,
	})
	if err != nil || res.StatusCode != 200 || len(sink.received) != 1 || !sink.received[0].CanonicalID || len(sink.faults) != 0 {
		t.Fatalf("unexpected success outcome: res=%+v err=%v sink=%+v", res, err, sink)
	}

	sink.failNext = errors.New("persist failed")
	res, err = h.HandleMessage(context.Background(), voicehost.IMSMessageRequest{
		FromURI: "sip:ipsmgw@uk.ims.example", ToURI: "sip:234100000000001@uk.ims.example",
		CallID: "mt-2", CSeq: 2, ContentType: "text/plain", Body: []byte("hello"),
	})
	if err == nil || res.StatusCode != 500 || h.Fault() == nil || len(sink.faults) != 1 {
		t.Fatalf("expected fault on persistence failure: res=%+v err=%v fault=%v sinkFaults=%v", res, err, h.Fault(), sink.faults)
	}

	// Recovery clears queue fault.
	sink.failNext = nil
	res, err = h.HandleMessage(context.Background(), voicehost.IMSMessageRequest{
		FromURI: "sip:ipsmgw@uk.ims.example", ToURI: "sip:234100000000001@uk.ims.example",
		CallID: "mt-3", CSeq: 3, ContentType: "text/plain", Body: []byte("recovered"),
	})
	if err != nil || res.StatusCode != 200 || h.Fault() != nil {
		t.Fatalf("expected fault cleared on recovery: res=%+v err=%v fault=%v", res, err, h.Fault())
	}
}

func TestHandlerStreamingSMSReportFailureCallsOnFaultWithoutPoisoningQueue(t *testing.T) {
	sink := &captureSink{}
	tracker := NewMessageTracker(sink)
	svc := messaging.NewService("dev-1", "234100000000001", tracker, nil)
	h, err := NewHandler(svc, tracker, sink)
	if err != nil {
		t.Fatal(err)
	}
	h.Server.Profile = voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"}
	h.Server.Registration = voiceclient.RegistrationBinding{PublicIdentity: "sip:user@ims.example", ContactURI: "sip:user@10.0.0.1:5060"}
	h.RegistrationSnapshot = func() runtimehost.IMSRegistrationResult {
		return runtimehost.IMSRegistrationResult{
			Registered: true, Profile: h.Server.Profile, Binding: h.Server.Registration,
			VoiceTransport: testReportTransport{fn: func(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
				return voiceclient.SIPResponse{StatusCode: 503, Reason: "Unavailable"}, nil
			}},
		}
	}
	tpdu, _ := hex.DecodeString("0005810180F600006270502143650005E8329BFD06")
	req := voiceclient.SIPIncomingRequest{
		Method: "MESSAGE", URI: "sip:user@ims.example",
		Headers: map[string][]string{
			"Via": {"SIP/2.0/TCP 10.0.0.2:5060;branch=z9hG4bK-1"}, "From": {"<sip:origin@ims.example>;tag=r"},
			"To": {"<sip:user@ims.example>"}, "Call-ID": {"cid-1"}, "CSeq": {"1 MESSAGE"}, "Max-Forwards": {"70"},
			"P-Asserted-Identity": {"<sip:ipsmgw@ims.example>"}, "Content-Type": {messaging.IMS3GPPSMSContentType},
		},
		Body: append([]byte{1, 42, 0, 0, byte(len(tpdu))}, tpdu...),
	}
	// Buffered caller gets 503 and strips RP body.
	buffered := h.HandleSIPIncoming(context.Background(), req)
	if len(buffered) != 1 || buffered[0].StatusCode != 503 || len(buffered[0].Body) != 0 {
		t.Fatalf("unexpected buffered response: %+v", buffered)
	}

	var emitted voiceclient.SIPIncomingResponse
	err = h.HandleSIPIncomingStreaming(context.Background(), req, func(resp voiceclient.SIPIncomingResponse) error {
		emitted = resp
		return nil
	})
	if err == nil || emitted.StatusCode != 200 || len(emitted.Body) != 0 || len(sink.faults) != 1 || h.Fault() != nil {
		t.Fatalf("unexpected streaming failure state: err=%v emitted=%+v faults=%v queueFault=%v", err, emitted, sink.faults, h.Fault())
	}
	if !bytes.Equal(WithoutSMSReport(voicehost.IMSInboundWireResponse{Headers: map[string]string{"Content-Type": "text/plain", "X-Keep": "1"}, Body: []byte("abc")}).Body, nil) {
		t.Fatal("WithoutSMSReport did not clear body")
	}
}

type testPacketSession struct {
	closed chan struct{}
	once   sync.Once
}

func (s *testPacketSession) Send(context.Context, []byte) error { return nil }
func (s *testPacketSession) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-s.closed:
		return nil, errors.New("closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (s *testPacketSession) Close(context.Context) error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func TestHandlerSetCallAvailabilityBeforeConfigureVoiceIsPreserved(t *testing.T) {
	sink := &captureSink{}
	tracker := NewMessageTracker(sink)
	svc := messaging.NewService("dev-1", "234100000000001", tracker, nil)
	h, err := NewHandler(svc, tracker, sink)
	if err != nil {
		t.Fatal(err)
	}
	stack, err := usernet.Open(context.Background(), &testPacketSession{closed: make(chan struct{})}, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stack.Close(context.Background()) })

	// Matches swuruntime.StartSession calling SetupInbound (where mobilevowifi
	// registers its call availability guard) before ConfigureVoice.
	h.SetCallAvailability(func() bool { return false })

	profile := voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"}
	binding := voiceclient.RegistrationBinding{PublicIdentity: "sip:user@ims.example", ContactURI: "sip:user@10.0.0.1:5060"}
	if err := h.ConfigureVoice(stack, "10.0.0.1", binding.ContactURI, "local-tag", "mdd-test", profile, binding, testReportTransport{
		fn: func(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
			return voiceclient.SIPResponse{StatusCode: 200, Reason: "OK"}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	inviter, ok := h.Server.Agent.ClientTransport.(voiceclient.SIPInviteTransport)
	if !ok {
		t.Fatal("ClientTransport does not implement SIPInviteTransport")
	}
	resp, err := inviter.RoundTripInvite(context.Background(), voiceclient.SIPRequestMessage{
		Method:  "INVITE",
		URI:     binding.ContactURI,
		Headers: map[string]string{"Call-ID": "cid-avail-before-voice"},
	}, nil)
	if err != nil {
		t.Fatalf("RoundTripInvite error: %v", err)
	}
	if resp.StatusCode != 486 {
		t.Fatalf("SetCallAvailability before ConfigureVoice was dropped: status=%d (%s), want 486 Busy Here", resp.StatusCode, resp.Reason)
	}
}
