// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/imsinbound"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swuruntime"
)

type mobileInboundSink struct {
	onEvent func(Event)
}

func (s mobileInboundSink) emit(ev Event) {
	if s.onEvent != nil {
		s.onEvent(ev)
	}
}

func (s mobileInboundSink) PublishSMSSubmitted(ev imsinbound.SMSSubmittedEvent) error {
	s.emit(Event{
		Kind:       EventSMSDelivery,
		MessageID:  ev.MessageID,
		State:      ev.State,
		CallID:     ev.CallID,
		ObservedAt: ev.SentAt,
	})
	return nil
}

func (s mobileInboundSink) PublishSMSDelivered(ev imsinbound.DeliveryReportEvent) error {
	s.emit(Event{
		Kind:       EventSMSDelivery,
		MessageID:  ev.MessageID,
		CallID:     ev.CallID,
		State:      ev.State,
		SIPCode:    ev.SIPCode,
		RPCause:    ev.RPCause,
		Detail:     ev.ErrorText,
		ObservedAt: ev.ObservedAt,
	})
	return nil
}

func (s mobileInboundSink) PublishSMSReceived(ev imsinbound.IncomingSMSEvent) error {
	s.emit(Event{
		Kind:       EventSMSReceived,
		MessageID:  ev.MessageID,
		Sender:     ev.Sender,
		Recipient:  ev.Recipient,
		Body:       ev.Body,
		ObservedAt: ev.ObservedAt,
	})
	return nil
}

func (s mobileInboundSink) PublishIncomingCall(ev imsinbound.IncomingCallEvent) {
	s.emit(Event{
		Kind:       EventIncomingCall,
		CallID:     ev.CallID,
		Caller:     ev.Caller,
		Callee:     ev.Callee,
		ObservedAt: ev.ReceivedAt,
	})
}

func (s mobileInboundSink) PublishCallEnded(ev imsinbound.CallEndedEvent) {
	s.emit(Event{
		Kind:       EventCallEnded,
		CallID:     ev.CallID,
		Code:       ev.Code,
		Detail:     ev.Detail,
		ObservedAt: ev.ObservedAt,
	})
}

func (s mobileInboundSink) OnFault(err error) {
	if err != nil {
		s.emit(Event{
			Kind:   EventError,
			Code:   "inbound_messaging_failed",
			Detail: err.Error(),
		})
	}
}

func newMobileMessageTracker(onEvent func(Event)) *imsinbound.MessageTracker {
	return imsinbound.NewMessageTracker(mobileInboundSink{onEvent: onEvent})
}

func newMobileInboundHandler(service *messaging.Service, tracker *imsinbound.MessageTracker, onEvent func(Event)) (*imsinbound.Handler, error) {
	return imsinbound.NewHandler(service, tracker, mobileInboundSink{onEvent: onEvent})
}

func firstNonEmpty(values ...string) string {
	return swuruntime.FirstNonEmpty(values...)
}
