// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"errors"
	"fmt"

	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/imsinbound"
)

type MessageSink interface {
	Publish(providermessages.Event) error
}

type serviceInboundSink struct {
	sink     MessageSink
	identity func(string, providermessages.Kind) providermessages.Event
}

func (s serviceInboundSink) PublishSMSSubmitted(ev imsinbound.SMSSubmittedEvent) error {
	if s.sink == nil {
		return nil
	}
	event := s.identity(fmt.Sprintf("submitted:%s:%d", ev.MessageID, ev.PartNo), providermessages.KindSubmitted)
	event.MessageID, event.Part, event.Recipient, event.Body = ev.MessageID, ev.PartNo, ev.Recipient, ev.Body
	event.CallID, event.RPMR, event.State, event.ObservedAt = ev.CallID, ev.RPMR, ev.State, ev.SentAt
	return s.sink.Publish(event)
}

func (s serviceInboundSink) PublishSMSDelivered(ev imsinbound.DeliveryReportEvent) error {
	if s.sink == nil {
		return nil
	}
	event := s.identity(fmt.Sprintf("delivery:%s:%d", ev.RequestCallID, ev.RequestCSeq), providermessages.KindDelivery)
	event.MessageID, event.Part = ev.MessageID, ev.PartNo
	event.CallID, event.InReplyTo, event.RPMR = ev.CallID, ev.InReplyTo, ev.RPMR
	event.State, event.SIPCode, event.RPCause, event.Error = ev.State, ev.SIPCode, ev.RPCause, ev.ErrorText
	event.ObservedAt = ev.ObservedAt
	return s.sink.Publish(event)
}

func (s serviceInboundSink) PublishSMSReceived(ev imsinbound.IncomingSMSEvent) error {
	if s.sink == nil {
		return nil
	}
	event := s.identity(fmt.Sprintf("received:%s:%d", ev.RequestCallID, ev.RequestCSeq), providermessages.KindReceived)
	event.MessageID = ev.MessageID
	if ev.CanonicalID {
		event.EventID = ev.MessageID
	}
	event.Sender, event.Recipient, event.Body = ev.Sender, ev.Recipient, ev.Body
	event.ObservedAt = ev.ObservedAt
	return s.sink.Publish(event)
}

func (serviceInboundSink) PublishIncomingCall(imsinbound.IncomingCallEvent) {}
func (serviceInboundSink) PublishCallEnded(imsinbound.CallEndedEvent)       {}
func (serviceInboundSink) OnFault(error)                                    {}

func newMessageTracker(sink MessageSink, identity func(string, providermessages.Kind) providermessages.Event) *imsinbound.MessageTracker {
	return imsinbound.NewMessageTracker(serviceInboundSink{sink: sink, identity: identity})
}

func newInboundMessaging(service *messaging.Service, tracker *imsinbound.MessageTracker, sink MessageSink) (*imsinbound.Handler, error) {
	if service == nil || tracker == nil || sink == nil {
		return nil, errors.New("invalid inbound messaging configuration")
	}
	bound, ok := tracker.Sink().(serviceInboundSink)
	if !ok || bound.identity == nil {
		return nil, errors.New("invalid inbound message tracker identity")
	}
	return imsinbound.NewHandler(service, tracker, serviceInboundSink{
		sink:     sink,
		identity: bound.identity,
	})
}
