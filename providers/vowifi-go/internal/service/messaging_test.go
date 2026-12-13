// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

type closedInboundFlow struct{ err error }

func (flow closedInboundFlow) ServeIncoming(context.Context) error { return flow.err }

type captureSMSTransport struct{ requests []messaging.SMSSendRequest }

type captureMessageSink struct{ events []providermessages.Event }

func (sink *captureMessageSink) Publish(event providermessages.Event) error {
	sink.events = append(sink.events, event)
	return nil
}

type failingMessageSink struct{}

func (failingMessageSink) Publish(providermessages.Event) error { return context.DeadlineExceeded }

type recoverableMessageSink struct {
	captureMessageSink
	err error
}

func (sink *recoverableMessageSink) Publish(event providermessages.Event) error {
	if sink.err != nil {
		return sink.err
	}
	return sink.captureMessageSink.Publish(event)
}

func TestInboundRequestFailureDoesNotPoisonMessaging(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		mode := "buffered"
		if streaming {
			mode = "streaming"
		}
		t.Run(mode, func(t *testing.T) {
			for _, scenario := range []string{"invalid_rpdu", "unsupported_content", "durable_queue", "receive_loop", "response_write"} {
				t.Run(scenario, func(t *testing.T) {
					sink := &recoverableMessageSink{}
					tracker := newMessageTracker(sink, func(id string, kind providermessages.Kind) providermessages.Event {
						return providermessages.Event{SchemaVersion: providermessages.SchemaVersion, EventID: id, LineID: "line-1", ProviderID: "native", ProcessGeneration: "generation-1", Kind: kind, ObservedAt: time.Now()}
					})
					inbound, err := newInboundMessaging(messaging.NewService("device-1", "234100000000001", tracker, nil), tracker, sink)
					if err != nil {
						t.Fatal(err)
					}
					transport := &captureSMSTransport{}
					runtime := &upstreamRuntime{deviceID: "device-1", imsi: "234100000000001", inbound: inbound, tracker: tracker}
					runtime.core.SetRegistration(runtimehost.IMSRegistrationResult{Registered: true, SMSTransport: transport})
					sequence := 0
					writeErr := error(nil)
					receive := func(contentType string, body []byte) int {
						t.Helper()
						sequence++
						request := voiceclient.SIPIncomingRequest{Method: "MESSAGE", URI: "sip:recipient@example.test", Headers: map[string][]string{
							"Via": {fmt.Sprintf("SIP/2.0/TCP 192.0.2.1:5060;branch=z9hG4bK-message-%d", sequence)}, "Max-Forwards": {"70"},
							"From": {"<sip:sender@example.test>;tag=remote"}, "To": {"<sip:recipient@example.test>"},
							"Call-ID": {fmt.Sprintf("message-%d", sequence)}, "CSeq": {"1 MESSAGE"}, "Content-Type": {contentType},
						}, Body: body}
						status := 0
						if streaming {
							_ = inbound.HandleSIPIncomingStreaming(t.Context(), request, func(response voiceclient.SIPIncomingResponse) error {
								status = response.StatusCode
								return writeErr
							})
						} else {
							for _, response := range inbound.HandleSIPIncoming(t.Context(), request) {
								status = response.StatusCode
							}
						}
						return status
					}
					switch scenario {
					case "invalid_rpdu":
						if status := receive("application/vnd.3gpp.sms", []byte{0xff}); status != 400 {
							t.Fatalf("invalid RPDU status=%d", status)
						}
					case "unsupported_content":
						if status := receive("application/example-unsupported", []byte("unsupported")); status != 415 {
							t.Fatalf("unsupported content status=%d", status)
						}
					case "durable_queue":
						sink.err = context.DeadlineExceeded
						if status := receive("text/plain", []byte("retain me")); status != 500 || runtime.Layers().Messaging.Available {
							t.Fatalf("queue failure status=%d fault=%v", status, inbound.Fault())
						}
						receive("application/example-unsupported", nil)
						if !errors.Is(inbound.Fault(), context.DeadlineExceeded) {
							t.Fatalf("invalid peer content replaced persistence failure: %v", inbound.Fault())
						}
						sink.err = nil
						receive("text/plain", []byte("queue recovered"))
					case "receive_loop":
						failure := errors.New("receive loop stopped")
						inbound.Finish(failure)
						receive("text/plain", []byte("in-flight message"))
						if !errors.Is(inbound.Fault(), failure) || runtime.Layers().Messaging.Available {
							t.Fatalf("in-flight success erased terminal receive failure: %v", inbound.Fault())
						}
						return
					case "response_write":
						if !streaming {
							return
						}
						writeErr = errors.New("peer response socket closed")
						receive("text/plain", []byte("already retained"))
						if len(sink.events) != 1 {
							t.Fatal("message not retained before response write")
						}
					}
					if fault := inbound.Fault(); fault != nil || !runtime.Layers().Messaging.Available {
						t.Fatalf("request error poisoned messaging: %v", fault)
					}
					if err := runtime.SendMessage(t.Context(), vowifiipc.SendMessageRequest{OperationID: "send-once", MessageID: "outbound-once", Recipient: "+441234567890", Body: "one outbound message"}); err != nil || len(transport.requests) != 1 {
						t.Fatalf("outbound after rejected request: error=%v attempts=%d", err, len(transport.requests))
					}
				})
			}
		})
	}
}

func (transport *captureSMSTransport) SendSMSPart(_ context.Context, request messaging.SMSSendRequest) (messaging.SMSSendResult, error) {
	transport.requests = append(transport.requests, request)
	return messaging.SMSSendResult{State: "accepted", SIPCode: 202, CallID: "carrier-call", RPMR: 7}, nil
}

func TestUpstreamRuntimeUsesRegisteredSMSTransport(t *testing.T) {
	transport := &captureSMSTransport{}
	runtime := &upstreamRuntime{
		deviceID: "device-1", imsi: "234100000000001",
	}
	runtime.core.SetRegistration(runtimehost.IMSRegistrationResult{Registered: true, SMSTransport: transport})
	request := vowifiipc.SendMessageRequest{
		OperationID: "send-1", MessageID: "message-1", Recipient: "+441234567890", Body: "hello",
	}
	if err := runtime.SendMessage(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if len(transport.requests) != 1 {
		t.Fatalf("SMS transport requests=%d", len(transport.requests))
	}
	got := transport.requests[0]
	if got.DeviceID != runtime.deviceID || got.IMSI != runtime.imsi || got.Peer != request.Recipient || got.Part.Text != request.Body || got.MessageID != request.MessageID {
		t.Fatalf("SMS request=%+v", got)
	}
}

func TestInboundCloseIsIdempotentAfterReceiveLoopFailure(t *testing.T) {
	sink := &captureMessageSink{}
	tracker := newMessageTracker(sink, func(eventID string, kind providermessages.Kind) providermessages.Event {
		return providermessages.Event{SchemaVersion: providermessages.SchemaVersion, EventID: eventID, Kind: kind}
	})
	inbound, err := newInboundMessaging(messaging.NewService("device-1", "234100000000001", tracker, nil), tracker, sink)
	if err != nil {
		t.Fatal(err)
	}
	flowErr := errors.New("userspace network is closed")
	if err := inbound.Start(closedInboundFlow{err: flowErr}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inbound.Done():
	case <-time.After(time.Second):
		t.Fatal("receive loop did not finish")
	}
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		err := inbound.Close(ctx)
		cancel()
		if !errors.Is(err, flowErr) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("close attempt %d err=%v", attempt+1, err)
		}
	}
}

func TestUpstreamCloseClassifiesReleasedLocalRuntime(t *testing.T) {
	remoteErr := errors.New("SIP flow closed after stack failure")
	err := classifyUpstreamClose(nil, remoteErr, nil, true)
	var released locallyReleasedCloseError
	if !errors.As(err, &released) || !released.LocalRuntimeReleased() || !errors.Is(err, remoteErr) {
		t.Fatalf("released close err=%v", err)
	}

	stackErr := errors.New("packet session still open")
	err = classifyUpstreamClose(nil, remoteErr, stackErr, false)
	if errors.As(err, &released) || !errors.Is(err, stackErr) {
		t.Fatalf("unreleased close err=%v", err)
	}
	err = classifyUpstreamClose(nil, remoteErr, stackErr, true)
	if !errors.As(err, &released) || !released.LocalRuntimeReleased() || !errors.Is(err, stackErr) {
		t.Fatalf("released close with transport error=%v", err)
	}
}

func TestInboundMessageBridgeParsesAndQueuesBusinessEvent(t *testing.T) {
	sink := &captureMessageSink{}
	identity := func(eventID string, kind providermessages.Kind) providermessages.Event {
		return providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion, EventID: "generation-1:" + eventID,
			LineID: "line-1", ProviderID: "provider-1", ProcessGeneration: "generation-1",
			Kind: kind, ObservedAt: time.Now(),
		}
	}
	tracker := newMessageTracker(sink, identity)
	service := messaging.NewService("device-1", "234100000000001", tracker, nil)
	inbound, err := newInboundMessaging(service, tracker, sink)
	if err != nil {
		t.Fatal(err)
	}
	result, err := inbound.HandleMessage(context.Background(), voicehost.IMSMessageRequest{
		FromURI: "sip:+44123@example", ToURI: "sip:+44999@example", CallID: "incoming-call", CSeq: 7,
		ContentType: "text/plain", Body: []byte("hello"),
	})
	if err != nil || result.StatusCode != 200 {
		t.Fatalf("handle() result=%+v err=%v", result, err)
	}
	if len(sink.events) != 1 || sink.events[0].Kind != providermessages.KindReceived ||
		sink.events[0].Sender != "sip:+44123@example" || sink.events[0].Body != "hello" || sink.events[0].EventID != "generation-1:received:incoming-call:7" ||
		sink.events[0].LineID != "line-1" || sink.events[0].ProviderID != "provider-1" || sink.events[0].ProcessGeneration != "generation-1" {
		t.Fatalf("events=%+v", sink.events)
	}
	if err := sink.events[0].Validate(); err != nil {
		t.Fatalf("received event failed Validate(): %v (%+v)", err, sink.events[0])
	}

	// Verify delivery report events also inherit LineID/ProviderID/ProcessGeneration and <generation>: prefix.
	sink.events = nil
	reportRes, err := inbound.HandleMessage(context.Background(), voicehost.IMSMessageRequest{
		FromURI: "sip:ipsmgw@example", ToURI: "sip:+44999@example", CallID: "delivery-call", CSeq: 9,
		ContentType: messaging.IMS3GPPSMSContentType, Body: messaging.BuildSMSRPAck(7),
	})
	if err != nil || reportRes.StatusCode != 200 || len(sink.events) != 1 {
		t.Fatalf("delivery report handle() res=%+v err=%v events=%+v", reportRes, err, sink.events)
	}
	if sink.events[0].Kind != providermessages.KindDelivery || sink.events[0].EventID != "generation-1:delivery:delivery-call:9" ||
		sink.events[0].LineID != "line-1" || sink.events[0].ProviderID != "provider-1" || sink.events[0].ProcessGeneration != "generation-1" {
		t.Fatalf("delivery event lost identity fields: %+v", sink.events[0])
	}
	if err := sink.events[0].Validate(); err != nil {
		t.Fatalf("delivery event failed Validate(): %v (%+v)", err, sink.events[0])
	}
}

func TestInboundMessageBridgeReturnsServerFailureWhenDurableQueueFails(t *testing.T) {
	identity := func(eventID string, kind providermessages.Kind) providermessages.Event {
		return providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion, EventID: "generation-1:" + eventID,
			LineID: "line-1", ProviderID: "provider-1", ProcessGeneration: "generation-1",
			Kind: kind, ObservedAt: time.Now(),
		}
	}
	tracker := newMessageTracker(failingMessageSink{}, identity)
	service := messaging.NewService("device-1", "234100000000001", tracker, nil)
	inbound, err := newInboundMessaging(service, tracker, failingMessageSink{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := inbound.HandleMessage(context.Background(), voicehost.IMSMessageRequest{
		FromURI: "sip:+44123@example", ToURI: "sip:+44999@example", CallID: "incoming-call", CSeq: 7,
		ContentType: "text/plain", Body: []byte("hello"),
	})
	if err == nil || result.StatusCode != 500 {
		t.Fatalf("handle() result=%+v err=%v", result, err)
	}
}

func TestUpstreamRuntimeRejectsMissingCurrentMessagingTransport(t *testing.T) {
	runtime := &upstreamRuntime{}
	runtime.core.SetRegistration(runtimehost.IMSRegistrationResult{Registered: true})
	err := runtime.SendMessage(context.Background(), vowifiipc.SendMessageRequest{
		OperationID: "send-1", MessageID: "message-1", Recipient: "+441234567890", Body: "hello",
	})
	if operationCode(err) != "messaging_transport_unavailable" {
		t.Fatalf("SendMessage() err=%v", err)
	}
}

func TestOutboundMessageReportsDurableCorrelationFailureWithoutResending(t *testing.T) {
	identity := func(eventID string, kind providermessages.Kind) providermessages.Event {
		return providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion, EventID: "generation-1:" + eventID,
			LineID: "line-1", ProviderID: "provider-1", ProcessGeneration: "generation-1",
			Kind: kind, ObservedAt: time.Now(),
		}
	}
	tracker := newMessageTracker(failingMessageSink{}, identity)
	messagingService := messaging.NewService("device-1", "234100000000001", tracker, nil)
	transport := &captureSMSTransport{}
	runtime := &upstreamRuntime{
		deviceID: "device-1", imsi: "234100000000001", messaging: messagingService, tracker: tracker,
	}
	runtime.core.SetRegistration(runtimehost.IMSRegistrationResult{Registered: true, SMSTransport: transport})
	err := runtime.SendMessage(context.Background(), vowifiipc.SendMessageRequest{
		OperationID: "send-1", MessageID: "message-1", Recipient: "+441234567890", Body: "hello",
	})
	if operationCode(err) != "message_status_persist_failed" || len(transport.requests) != 1 {
		t.Fatalf("SendMessage() err=%v requests=%d", err, len(transport.requests))
	}
}
