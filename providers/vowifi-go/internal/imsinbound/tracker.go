// SPDX-License-Identifier: AGPL-3.0-only

package imsinbound

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost/messaging"
)

// MessageTracker implements messaging.DeliveryStore and correlates outbound
// SMS parts with carrier delivery reports.
type MessageTracker struct {
	mu       sync.Mutex
	parts    map[string]messaging.DeliveryPartMatch
	status   map[string]messaging.DeliveryStatus
	failures map[string]error
	sink     EventSink
}

func NewMessageTracker(sink EventSink) *MessageTracker {
	return &MessageTracker{
		parts:    make(map[string]messaging.DeliveryPartMatch),
		status:   make(map[string]messaging.DeliveryStatus),
		failures: make(map[string]error),
		sink:     sink,
	}
}

func (tracker *MessageTracker) PartsLen() int {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	return len(tracker.parts)
}

func (tracker *MessageTracker) Sink() EventSink {
	if tracker == nil {
		return nil
	}
	return tracker.sink
}

func (tracker *MessageTracker) CreateSMSDelivery(messageID, imsi, deviceID, peer, content string, partsTotal int, at time.Time) error {
	tracker.mu.Lock()
	tracker.status[messageID] = messaging.DeliveryStatus{
		MessageID:  messageID,
		IMSI:       imsi,
		DeviceID:   deviceID,
		Peer:       peer,
		Content:    content,
		PartsTotal: partsTotal,
		State:      "pending",
		CreatedAt:  at,
		UpdatedAt:  at,
	}
	tracker.mu.Unlock()
	return nil
}

func (tracker *MessageTracker) UpsertSMSDeliveryPart(messageID string, partNo int, callID string, rpMR int, state string, sentAt time.Time) error {
	match := messaging.DeliveryPartMatch{MessageID: messageID, PartNo: partNo, State: state}
	tracker.mu.Lock()
	if strings.TrimSpace(callID) != "" {
		tracker.parts["call:"+strings.TrimSpace(callID)] = match
	}
	if rpMR > 0 {
		tracker.parts[fmt.Sprintf("mr:%d", rpMR)] = match
	}
	status := tracker.status[messageID]
	tracker.mu.Unlock()
	if tracker.sink == nil {
		return nil
	}
	err := tracker.sink.PublishSMSSubmitted(SMSSubmittedEvent{
		MessageID: messageID,
		PartNo:    partNo,
		CallID:    strings.TrimSpace(callID),
		RPMR:      rpMR,
		State:     strings.TrimSpace(state),
		Recipient: status.Peer,
		Body:      status.Content,
		SentAt:    sentAt,
	})
	if err != nil {
		tracker.mu.Lock()
		if tracker.failures[messageID] == nil {
			tracker.failures[messageID] = err
		}
		tracker.mu.Unlock()
	}
	return err
}

func (tracker *MessageTracker) TakeFailure(messageID string) error {
	tracker.mu.Lock()
	err := tracker.failures[messageID]
	delete(tracker.failures, messageID)
	tracker.mu.Unlock()
	return err
}

func (tracker *MessageTracker) MarkSMSDeliveryPartReport(inReplyTo, callID, _ string, rpMR int, state string, _ int, _ int, _ string, _ time.Time) (messaging.DeliveryPartMatch, error) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	for _, key := range []string{"call:" + strings.TrimSpace(inReplyTo), "call:" + strings.TrimSpace(callID), fmt.Sprintf("mr:%d", rpMR)} {
		if match, found := tracker.parts[key]; found && key != "call:" && key != "mr:0" {
			match.State = state
			return match, nil
		}
	}
	// Core retains the durable correlation map. A provider restart must not
	// reject an otherwise valid carrier report merely because this cache is cold.
	return messaging.DeliveryPartMatch{State: state}, nil
}

func (tracker *MessageTracker) RecomputeSMSDelivery(string, time.Time) error { return nil }

func (tracker *MessageTracker) UpdateSMSDeliveryState(messageID, state, lastError string, acks int, at time.Time) error {
	tracker.mu.Lock()
	status := tracker.status[messageID]
	status.State, status.LastError, status.Acks, status.UpdatedAt = state, lastError, acks, at
	tracker.status[messageID] = status
	tracker.mu.Unlock()
	return nil
}

func (tracker *MessageTracker) GetSMSDeliveryStatus(messageID string) (*messaging.DeliveryStatus, error) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	status, found := tracker.status[messageID]
	if !found {
		return nil, messaging.ErrDeliveryNotFound
	}
	copyStatus := status
	return &copyStatus, nil
}

func (tracker *MessageTracker) Resolve(report *messaging.SMSDeliveryReport) messaging.DeliveryPartMatch {
	if report == nil {
		return messaging.DeliveryPartMatch{}
	}
	match, _ := tracker.MarkSMSDeliveryPartReport(report.InReplyTo, report.CallID, "", report.RPMR, report.State, report.SIPCode, report.RPCause, report.ErrorText, report.ReportAt)
	return match
}

var _ messaging.DeliveryStore = (*MessageTracker)(nil)
