package agentlink

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeRecoveryExecutor struct{ requests []ModemRecoveryRequest }

func (executor *fakeRecoveryExecutor) ExecuteModemRecovery(_ context.Context,
	request ModemRecoveryRequest,
) ModemRecoveryResponse {
	executor.requests = append(executor.requests, request)
	return ModemRecoveryResponse{OperationID: request.OperationID, EquipmentID: request.EquipmentID,
		CardID: request.CardID, AttachmentID: request.AttachmentID, SIMSessionGeneration: request.SIMSessionGeneration,
		Action: request.Action, State: "accepted"}
}

func TestModemRecoveryUsesNegotiatedWSSAndExactSession(t *testing.T) {
	server, _ := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	executor := &fakeRecoveryExecutor{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- (Client{URL: strings.Replace(httpServer.URL, "http://", "ws://", 1) + "/agent",
			Token: testToken, Hello: Hello{SchemaVersion: 1, AgentID: "agent-1", ProcessGeneration: "process-1"},
			Authenticator: &fakeAuthenticator{}, Recovery: executor, OperationTimeout: time.Second}).Run(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if status, found := server.Status("agent-1"); found && featureEnabled(strings.Join(status.Capabilities, ","), modemRecoveryFeature) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recovery Agent did not connect")
		}
		time.Sleep(time.Millisecond)
	}
	request := ModemRecoveryRequest{ModemRecoveryCommand: ModemRecoveryCommand{OperationID: "restart-1",
		EquipmentID: "862547055201716", CardID: "8985200000000000001", Action: ModemSoftRestart},
		ProcessGeneration: "process-1", AttachmentID: "attachment-1", SIMSessionGeneration: "session-1"}
	result, err := server.ExecuteModemRecovery(context.Background(), "agent-1", "process-1", request)
	if err != nil || result.State != "accepted" || len(executor.requests) != 1 || executor.requests[0] != request {
		t.Fatalf("result=%+v requests=%+v err=%v", result, executor.requests, err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery Agent did not stop")
	}
}

func TestModemRecoveryTargetRequiresFreshUniqueCard(t *testing.T) {
	server := modemCardTestServer(t)
	fact := modemCardFact("attachment-1", "862547055201716", "8985200000000000001", false, true, false)
	connection := modemCardConnection("agent-1", "process-1", fact)
	connection.capabilities = append(connection.capabilities, modemRecoveryFeature)
	server.agents["agent-1"] = connection
	target, err := server.ResolveModemRecoveryTarget(fact.EquipmentID, fact.SIM.ICCID)
	if err != nil || target.SIMSessionGeneration != fact.SIM.SessionGeneration {
		t.Fatalf("target=%+v err=%v", target, err)
	}
	connection.lastReport = time.Now().Add(-31 * time.Second)
	if _, err := server.ResolveModemRecoveryTarget(fact.EquipmentID, fact.SIM.ICCID); !errors.Is(err, ErrModemOffline) {
		t.Fatalf("stale target error=%v", err)
	}
	connection.lastReport = time.Now()
	server.agents["reader"] = &serverConnection{hello: Hello{AgentID: "reader", ProcessGeneration: "reader-process"},
		lastReport: time.Now(), topology: &TopologySnapshot{ReaderCondition: ReaderReady, Readers: []ReaderFact{{
			ReaderName: "reader", CardPresent: true, IdentityState: CardIdentified,
			CardID: fact.SIM.ICCID, SessionGeneration: "reader-session"}}}}
	if _, err := server.ResolveModemRecoveryTarget(fact.EquipmentID, fact.SIM.ICCID); !errors.Is(err, ErrModemAmbiguous) {
		t.Fatalf("duplicate target error=%v", err)
	}
}

func TestConfirmedModemCommandsDoNotRetargetAfterResolution(t *testing.T) {
	for _, field := range []string{"agent", "process", "attachment", "session"} {
		t.Run(field, func(t *testing.T) {
			server := modemCardTestServer(t)
			fact := modemCardFact("attachment-1", "862547055201716", "8985200000000000001", false, true, false)
			connection := modemCardConnection("agent-1", "process-1", fact)
			connection.capabilities = append(connection.capabilities, modemRecoveryFeature)
			server.agents["agent-1"] = connection
			// The real dispatch gate is closed, so an unguarded re-resolution is
			// distinguishable without sending a hardware command or using a socket.
			server.maintenance = map[string]string{"agent-1": "fixture-maintenance"}
			identity := ModemControlIdentity{AgentID: "agent-1", ProcessGeneration: "process-1",
				EquipmentID: fact.EquipmentID, AttachmentID: fact.AttachmentID, CardID: fact.SIM.ICCID,
				SIMSessionGeneration: fact.SIM.SessionGeneration}
			switch field {
			case "agent":
				identity.AgentID = "old-agent"
			case "process":
				identity.ProcessGeneration = "old-process"
			case "attachment":
				identity.AttachmentID = "old-attachment"
			case "session":
				identity.SIMSessionGeneration = "old-session"
			}
			_, err := server.ExecuteModemPolicyCommand(context.Background(), ModemPolicyCommand{
				OperationID: "frozen-policy", EquipmentID: fact.EquipmentID, CardID: fact.SIM.ICCID,
				Action: ModemPolicySet, Patch: ModemPolicyPatch{ConnectionEnabled: new(bool)}, ExpectedTarget: &identity})
			if !errors.Is(err, ErrGenerationMismatch) {
				t.Fatalf("policy retargeted: %v", err)
			}
			_, err = server.ExecuteModemRecoveryCommand(context.Background(), ModemRecoveryCommand{
				OperationID: "frozen-recovery", EquipmentID: fact.EquipmentID, CardID: fact.SIM.ICCID,
				Action: ModemSoftRestart, ExpectedTarget: &identity})
			if !errors.Is(err, ErrGenerationMismatch) {
				t.Fatalf("recovery retargeted: %v", err)
			}
		})
	}
}

type muteWritesConn struct {
	net.Conn
	mute *atomic.Bool
}

func (c *muteWritesConn) Write(p []byte) (int, error) {
	if c.mute.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func TestServerKeepaliveToleratesSingleTransientMissAndClosesSustainedDeadPeer(t *testing.T) {
	server, err := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	if err != nil {
		t.Fatal(err)
	}
	server.pingEvery = 40 * time.Millisecond
	server.pingWait = 25 * time.Millisecond
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()

	var muteClientWrites atomic.Bool
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return &muteWritesConn{Conn: raw, mute: &muteClientWrites}, nil
			},
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	wsURL := strings.Replace(httpServer.URL, "http://", "ws://", 1) + "/v1/agent/ws"
	socket, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + testToken}, "X-MDD-Agent-ID": {"agent-jitter"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	if err := writeEnvelope(ctx, socket, envelope{Kind: kindHello, Hello: &Hello{
		SchemaVersion: SchemaVersion, AgentID: "agent-jitter", ProcessGeneration: "proc-1",
	}}); err != nil {
		t.Fatal(err)
	}
	if ack, err := readEnvelope(ctx, socket); err != nil || ack.Kind != kindHelloAck {
		t.Fatalf("hello ack=%+v err=%v", ack, err)
	}
	// Pump incoming frames continuously so coder/websocket replies Pong whenever writes are unmuted.
	go func() {
		for {
			if _, _, err := socket.Read(ctx); err != nil {
				return
			}
		}
	}()

	initialStatus, ok := server.Status("agent-jitter")
	if !ok {
		t.Fatal("agent-jitter did not register")
	}
	// Drop outgoing Pong frames for ~70ms (1 missed ping, < 2 consecutive misses), then unmute.
	muteClientWrites.Store(true)
	time.Sleep(70 * time.Millisecond)
	muteClientWrites.Store(false)
	if _, ok := server.Status("agent-jitter"); !ok {
		t.Fatal("server tore down Agent WSS session after a single transient ping timeout")
	}

	// Wait for at least 1 fresh Pong to advance LastSeen (confirming missed counter reset to 0).
	recovered := false
	recoverDeadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(recoverDeadline) {
		st, stillOK := server.Status("agent-jitter")
		if !stillOK {
			t.Fatal("Agent WSS session closed despite Pong recovery")
		}
		if st.LastSeen.After(initialStatus.LastSeen) {
			recovered = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !recovered {
		t.Fatal("server did not observe recovered Pong after transient loss")
	}

	// Now mute outgoing Pong frames permanently; 2 consecutive missed pings must close the dead peer.
	muteClientWrites.Store(true)
	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, ok := server.Status("agent-jitter"); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server did not close sustained dead peer after consecutive missed pings")
}

func TestClientDetectsSilentHalfOpenBlackholeAndBoundsHungDial(t *testing.T) {
	t.Run("silent half-open server detected via client ping", func(t *testing.T) {
		unblockServer := make(chan struct{})
		blackhole := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			if _, err := readEnvelope(r.Context(), sock); err != nil {
				return
			}
			if err := writeEnvelope(r.Context(), sock, envelope{Kind: kindHelloAck}); err != nil {
				return
			}
			// Simulate NAT drop / Wi-Fi blackhole: stop reading frames (so no Pong is ever returned) without closing TCP.
			<-unblockServer
		}))
		defer blackhole.Close()
		defer close(unblockServer)

		ctx, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
		defer cancel()
		err := (Client{
			URL:              strings.Replace(blackhole.URL, "http://", "ws://", 1) + "/v1/agent/ws",
			Token:            testToken,
			Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-1", ProcessGeneration: "proc-1"},
			Authenticator:    &fakeAuthenticator{},
			OperationTimeout: time.Second,
			PingEvery:        25 * time.Millisecond,
			PingWait:         20 * time.Millisecond,
		}).Run(ctx)
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("client hung on silent half-open WSS session until outer context deadline: err=%v", err)
		}
	})

	t.Run("hung websocket dial handshake bounded by DialTimeout", func(t *testing.T) {
		unblockDial := make(chan struct{})
		hungUpgrade := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-unblockDial
		}))
		defer hungUpgrade.Close()
		defer close(unblockDial)

		ctx, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
		defer cancel()
		err := (Client{
			URL:              strings.Replace(hungUpgrade.URL, "http://", "ws://", 1) + "/v1/agent/ws",
			Token:            testToken,
			Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-1", ProcessGeneration: "proc-1"},
			Authenticator:    &fakeAuthenticator{},
			OperationTimeout: time.Second,
			DialTimeout:      50 * time.Millisecond,
		}).Run(ctx)
		if err == nil || ctx.Err() != nil {
			t.Fatalf("client hung on stalled WebSocket dial instead of enforcing DialTimeout: err=%v ctxErr=%v", err, ctx.Err())
		}
	})
}
