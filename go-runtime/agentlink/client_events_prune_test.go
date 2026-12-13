package agentlink

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type reemitModemEventSource struct {
	mu     sync.Mutex
	events []ModemEvent
	wake   chan struct{}
	acked  chan string
}

func (s *reemitModemEventSource) PendingModemEvents(time.Time, int) ([]ModemEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ModemEvent, len(s.events))
	copy(out, s.events)
	return out, nil
}

func (s *reemitModemEventSource) AckModemEvent(eventID string) error {
	s.mu.Lock()
	kept := s.events[:0]
	for _, ev := range s.events {
		if ev.EventID != eventID {
			kept = append(kept, ev)
		}
	}
	s.events = kept
	s.mu.Unlock()
	select {
	case s.acked <- eventID:
	default:
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

func (s *reemitModemEventSource) RejectModemEvent(eventID, _ string) error {
	return s.AckModemEvent(eventID)
}

func (s *reemitModemEventSource) ModemEventWake() <-chan struct{} {
	return s.wake
}

func TestReportEventsPrunesAckedLastSentEntries(t *testing.T) {
	sink := &fakeModemEventSink{events: make(chan ModemEvent, 8)}
	server, err := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	if err != nil {
		t.Fatal(err)
	}
	if err := server.SetModemEventSink(sink); err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()

	ev := ModemEvent{
		SchemaVersion: ModemEventSchemaVersion, EventID: "prune-event-1",
		Kind: ModemEventKindSMS, AttachmentID: "attachment-1", EquipmentID: "862547055201716",
		CardID: "8985200000000000001", SIMSessionGeneration: "session-1", ObservedAt: time.Now(),
		SMS: &ModemEventSMS{
			Index: 1, StorageIndices: []int{1}, Fingerprint: strings.Repeat("a", 64),
			State: "received", Direction: "in", Peer: "+44123", Body: "hello",
		},
	}
	source := &reemitModemEventSource{
		events: []ModemEvent{ev},
		wake:   make(chan struct{}, 4),
		acked:  make(chan string, 4),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- (Client{
			URL:              strings.Replace(httpServer.URL, "http://", "ws://", 1) + "/v1/agent/connect",
			Token:            testToken,
			Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-1", ProcessGeneration: "process-1"},
			Authenticator:    &fakeAuthenticator{},
			Events:           source,
			OperationTimeout: time.Second,
		}).Run(ctx)
	}()

	select {
	case got := <-sink.events:
		if got.EventID != ev.EventID {
			t.Fatalf("unexpected event %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("initial event not received")
	}
	select {
	case acked := <-source.acked:
		if acked != ev.EventID {
			t.Fatalf("acked=%q", acked)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("initial event not acked")
	}

	// Give reportEvents one flush tick on empty outbox (<64) so lastSent prunes ev.EventID.
	time.Sleep(150 * time.Millisecond)

	// Re-enqueue the same EventID well within ModemEventRetryEvery (5s).
	// If lastSent pruned it when outbox became empty, it MUST be delivered promptly (<1.5s).
	source.mu.Lock()
	source.events = []ModemEvent{ev}
	source.mu.Unlock()
	select {
	case source.wake <- struct{}{}:
	default:
	}

	select {
	case got := <-sink.events:
		if got.EventID != ev.EventID {
			t.Fatalf("unexpected re-emitted event %+v", got)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("lastSent retained acked event after outbox became empty (delayed re-emit by 5s retry window)")
	}

	cancel()
	<-done
}
