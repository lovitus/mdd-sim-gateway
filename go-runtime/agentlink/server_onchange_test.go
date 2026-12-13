package agentlink

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestServerSetOnChangeFiresOutsideLockOnHelloHealthAndDisconnect(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	server, err := NewServer(TokenResolverFunc(func(_ context.Context, _ string) (string, error) {
		return token, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	var count atomic.Int64
	notifyCh := make(chan int, 16)
	server.SetOnChange(func() {
		// Calling Statuses inside callback verifies server.mu is not held.
		statuses := server.Statuses()
		count.Add(1)
		select {
		case notifyCh <- len(statuses):
		default:
		}
	})

	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	headers := http.Header{
		"X-MDD-Agent-ID": []string{"agent-onchange"},
		"Authorization":  []string{"Bearer " + token},
	}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	if err := writeEnvelope(ctx, conn, envelope{
		Kind: kindHello,
		Hello: &Hello{
			SchemaVersion:     SchemaVersion,
			AgentID:           "agent-onchange",
			ProcessGeneration: "proc-1",
		},
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := readEnvelope(ctx, conn)
	if err != nil || ack.Kind != kindHelloAck {
		t.Fatalf("ack=%+v err=%v", ack, err)
	}

	// 1) Hello triggers onChange with 1 connected agent.
	select {
	case n := <-notifyCh:
		if n != 1 {
			t.Fatalf("expected 1 status on hello, got %d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("hello did not trigger SetOnChange")
	}

	// 2) Topology health report triggers onChange.
	topo := TopologySnapshot{
		ReaderCondition: ReaderReady,
		Readers:         []ReaderFact{{ReaderName: "reader-1", IdentityState: CardAbsent}},
	}
	rev, err := topo.Revision()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeEnvelope(ctx, conn, envelope{
		Kind: kindHealth,
		Health: &HealthReport{
			SchemaVersion:    SchemaVersion,
			Sequence:         1,
			TopologyRevision: rev,
			Topology:         &topo,
		},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-notifyCh:
	case <-time.After(time.Second):
		t.Fatal("topology health report did not trigger SetOnChange")
	}

	// 3) Lightweight heartbeat (Topology == nil) must NOT trigger spurious onChange.
	beforeHeartbeat := count.Load()
	if err := writeEnvelope(ctx, conn, envelope{
		Kind: kindHealth,
		Health: &HealthReport{
			SchemaVersion:    SchemaVersion,
			Sequence:         2,
			TopologyRevision: rev,
		},
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := count.Load(); got != beforeHeartbeat {
		t.Fatalf("topology-less heartbeat triggered %d extra onChange calls", got-beforeHeartbeat)
	}

	// 4) DisconnectAgent triggers onChange and drops agent count to 0.
	server.DisconnectAgent("agent-onchange")
	deadline := time.Now().Add(time.Second)
	for {
		select {
		case n := <-notifyCh:
			if n == 0 {
				return
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("DisconnectAgent did not trigger SetOnChange with 0 statuses")
		}
	}
}
