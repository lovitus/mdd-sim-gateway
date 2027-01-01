package agentlink

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type detachTestSnapshotSource struct {
	snap atomic.Value
}

func (s *detachTestSnapshotSource) Snapshot() TopologySnapshot {
	v, _ := s.snap.Load().(TopologySnapshot)
	return v
}

func TestReaderDetachTransactionFencesAdmissionAndPrunesTopology(t *testing.T) {
	server, err := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	if err != nil {
		t.Fatal(err)
	}

	var allowDetach atomic.Bool
	var authCalls atomic.Int32
	var releaseCalled atomic.Int32
	server.SetReaderDetachAuthorizer(func(ctx context.Context, status ConnectionStatus, req ReaderDetachRequest) (string, func(context.Context) error, error) {
		authCalls.Add(1)
		if !allowDetach.Load() {
			return "", nil, &RemoteError{Kind: "conflict", Code: "core_reader_busy"}
		}
		return "detach-token-ok", func(context.Context) error {
			releaseCalled.Add(1)
			return nil
		}, nil
	})

	host := httptest.NewServer(server)
	defer host.Close()

	src := &detachTestSnapshotSource{}
	src.snap.Store(TopologySnapshot{
		ReaderCondition: ReaderReady,
		Readers: []ReaderFact{{
			ReaderName:        "Alcorlink 0",
			CardPresent:       true,
			CardID:            "8944000000000000001",
			SessionGeneration: "phys-1-o1",
			IdentityState:     CardIdentified,
		}},
	})

	ctrl := NewClientSessionController()
	client := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-1", ProcessGeneration: "proc-detach-1"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrl,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	var stopClient1 sync.Once
	closeClient1 := func() {
		stopClient1.Do(func() {
			cancel()
			<-done
		})
	}
	defer closeClient1()

	// Wait for agent to connect and advertise reader-detach-v1.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ctrl.SupportsReaderDetach() {
			st := server.Statuses()
			if len(st) == 1 && st[0].Topology != nil && len(st[0].Topology.Readers) == 1 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ctrl.SupportsReaderDetach() {
		t.Fatal("client did not negotiate reader-detach-v1 with server")
	}

	// 1. Busy authorizer rejects detach and lifts admission fence so reader remains in topology.
	deniedResp, err := ctrl.RequestReaderDetach(ctx, ReaderDetachRequest{
		OperationID:       "detach-op-denied",
		ReaderName:        "Alcorlink 0",
		CardID:            "8944000000000000001",
		SessionGeneration: "phys-1-o1",
	})
	var remoteErr *RemoteError
	if !errors.As(err, &remoteErr) || remoteErr.Code != "core_reader_busy" || deniedResp.Accepted {
		t.Fatalf("denied detach = (%+v, err=%v), want Accepted=false RemoteError(core_reader_busy)", deniedResp, err)
	}
	st := server.Statuses()
	if len(st) != 1 || st[0].Topology == nil || len(st[0].Topology.Readers) != 1 {
		t.Fatalf("denied detach must not prune topology: %+v", st)
	}

	// 2. Approved detach prunes reader from Core topology immediately, returns release token,
	// and blocks subsequent Core AKA/PIN/eSIM dispatches against the detached session generation.
	allowDetach.Store(true)
	okResp, err := ctrl.RequestReaderDetach(ctx, ReaderDetachRequest{
		OperationID:       "detach-op-ok",
		ReaderName:        "Alcorlink 0",
		CardID:            "8944000000000000001",
		SessionGeneration: "phys-1-o1",
	})
	if err != nil {
		t.Fatalf("RequestReaderDetach(approved) transport error: %v", err)
	}
	if !okResp.Accepted || okResp.ReleaseToken != "detach-token-ok" {
		t.Fatalf("approved detach response = %+v, want accepted=true token=detach-token-ok", okResp)
	}
	if releaseCalled.Load() != 1 {
		t.Fatalf("releaseAfter callback calls = %d, want 1", releaseCalled.Load())
	}

	st = server.Statuses()
	if len(st) != 1 || st[0].Topology == nil || len(st[0].Topology.Readers) != 0 {
		t.Fatalf("approved detach did not prune reader from Core topology: %+v", st)
	}

	// Even if a stale health snapshot still mentions phys-1-o1, Core filters it out
	// and rejects AKA against phys-1-o1 with ErrCardOffline.
	ctrl.TriggerHealthReport()
	time.Sleep(100 * time.Millisecond)
	st = server.Statuses()
	if len(st) != 1 || st[0].Topology == nil || len(st[0].Topology.Readers) != 0 {
		t.Fatalf("detached session re-appeared in Core topology after health report: %+v", st)
	}
	_, akaErr := server.AuthenticateAKA(ctx, "agent-detach-1", "proc-detach-1", AKARequest{
		OperationID:       "aka-after-detach",
		DeviceKind:        AKADeviceReader,
		SessionGeneration: "phys-1-o1",
		CardID:            "8944000000000000001",
		Application:       AKAApplicationUSIM,
		RAND:              make([]byte, 16),
		AUTN:              make([]byte, 16),
	})
	if !errors.Is(akaErr, ErrCardOffline) {
		t.Fatalf("AuthenticateAKA against detached session = %v, want ErrCardOffline", akaErr)
	}
}

func TestReaderDetachReleaseFailureRejectsAcceptanceAndRetainsFence(t *testing.T) {
	server, err := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	if err != nil {
		t.Fatal(err)
	}
	var authCalls atomic.Int32
	var releaseCalls atomic.Int32
	server.SetReaderDetachAuthorizer(func(ctx context.Context, status ConnectionStatus, req ReaderDetachRequest) (string, func(context.Context) error, error) {
		authCalls.Add(1)
		return "detach-token-after-retry", func(context.Context) error {
			if releaseCalls.Add(1) == 1 {
				return errors.New("provider release RPC failed")
			}
			return nil
		}, nil
	})
	host := httptest.NewServer(server)
	defer host.Close()

	src := &detachTestSnapshotSource{}
	src.snap.Store(TopologySnapshot{
		ReaderCondition: ReaderReady,
		Readers: []ReaderFact{{
			ReaderName:        "Alcorlink 0",
			CardPresent:       true,
			CardID:            "8944000000000000001",
			SessionGeneration: "phys-relfail-o1",
			IdentityState:     CardIdentified,
		}},
	})
	ctrl := NewClientSessionController()
	client := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-2", ProcessGeneration: "proc-detach-2"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrl,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	var stopClient1 sync.Once
	closeClient1 := func() {
		stopClient1.Do(func() {
			cancel()
			<-done
		})
	}
	defer closeClient1()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ctrl.SupportsReaderDetach() {
			st := server.Statuses()
			if len(st) == 1 && st[0].Topology != nil && len(st[0].Topology.Readers) == 1 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	resp, err := ctrl.RequestReaderDetach(ctx, ReaderDetachRequest{
		OperationID:       "detach-op-relfail",
		ReaderName:        "Alcorlink 0",
		CardID:            "8944000000000000001",
		SessionGeneration: "phys-relfail-o1",
	})
	var remoteErr *RemoteError
	if !errors.As(err, &remoteErr) || remoteErr.Code != "core_detach_release_failed" || resp.Accepted {
		t.Fatalf("release failure detach = (%+v, err=%v), want Accepted=false core_detach_release_failed", resp, err)
	}
	// Fence MUST remain raised fail-closed so subsequent AKA cannot run on the partially detached session.
	_, akaErr := server.AuthenticateAKA(ctx, "agent-detach-2", "proc-detach-2", AKARequest{
		OperationID:       "aka-after-relfail",
		DeviceKind:        AKADeviceReader,
		SessionGeneration: "phys-relfail-o1",
		CardID:            "8944000000000000001",
		Application:       AKAApplicationUSIM,
		RAND:              make([]byte, 16),
		AUTN:              make([]byte, 16),
	})
	if !errors.Is(akaErr, ErrCardOffline) {
		t.Fatalf("AuthenticateAKA after release failure = %v, want ErrCardOffline", akaErr)
	}
	// H12: Drop the original WebSocket connection completely and reconnect a
	// replacement WebSocket with the SAME (AgentID, ProcessGeneration), then
	// retry detach with the preserved OperationID. Core MUST recover the stored
	// releaseAfter closure across connections and return Accepted=true with the
	// original release token!
	closeClient1()
	waitAgentDisconnected(t, server, "agent-detach-2")

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	ctrl2 := NewClientSessionController()
	client2 := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-2", ProcessGeneration: "proc-detach-2"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrl2,
	}
	done2 := make(chan error, 1)
	go func() { done2 <- client2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()

	deadline2 := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline2) {
		if ctrl2.SupportsReaderDetach() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ctrl2.SupportsReaderDetach() {
		t.Fatal("replacement WebSocket did not negotiate reader-detach-v1")
	}
	// A conflicting OperationID on the replacement socket MUST be rejected without losing cleanup.
	if badResp, badErr := ctrl2.RequestReaderDetach(ctx2, ReaderDetachRequest{
		OperationID:       "detach-op-wrong-id",
		ReaderName:        "Alcorlink 0",
		CardID:            "8944000000000000001",
		SessionGeneration: "phys-relfail-o1",
	}); badErr == nil || badResp.Accepted {
		t.Fatalf("mismatched OperationID retry = (%+v, %v), want conflict rejection", badResp, badErr)
	}
	// Retrying with the exact preserved OperationID over the replacement WebSocket MUST succeed!
	retryResp, retryErr := ctrl2.RequestReaderDetach(ctx2, ReaderDetachRequest{
		OperationID:       "detach-op-relfail",
		ReaderName:        "Alcorlink 0",
		CardID:            "8944000000000000001",
		SessionGeneration: "phys-relfail-o1",
	})
	if retryErr != nil || !retryResp.Accepted || retryResp.ReleaseToken != "detach-token-after-retry" {
		t.Fatalf("H12 replacement-WS retry detach = (%+v, err=%v), want Accepted=true token=detach-token-after-retry", retryResp, retryErr)
	}
	if authCalls.Load() != 1 || releaseCalls.Load() != 2 {
		t.Fatalf("H12 call counts = (auth=%d release=%d), want (1, 2)", authCalls.Load(), releaseCalls.Load())
	}
}

func TestReaderDetachPriorGenerationCleanupWaitsForAdmissionAndRetriesOnFailure(t *testing.T) {
	// H12:
	// (1) A rejected replacement connection with a different ProcessGeneration
	//     (rejected by server.add!) MUST NOT delete or invoke earlier-generation
	//     detach cleanup records!
	// (2) An admitted replacement connection whose prior-generation provider
	//     release fails MUST keep the record retryable until cleanup succeeds!
	server, err := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	if err != nil {
		t.Fatal(err)
	}
	var releaseCalls atomic.Int32
	var releaseShouldFail atomic.Bool
	releaseShouldFail.Store(true)
	releaseAttempted := make(chan int32, 4)

	server.SetReaderDetachAuthorizer(func(_ context.Context, _ ConnectionStatus, _ ReaderDetachRequest) (string, func(context.Context) error, error) {
		return "tok-h12-prior", func(context.Context) error {
			n := releaseCalls.Add(1)
			releaseAttempted <- n
			if releaseShouldFail.Load() {
				return errors.New("provider_release_transient_error")
			}
			return nil
		}, nil
	})
	host := httptest.NewServer(server)
	defer host.Close()

	src := &detachTestSnapshotSource{}
	src.snap.Store(TopologySnapshot{
		ReaderCondition: ReaderReady,
		Readers: []ReaderFact{{
			ReaderName:        "Alcorlink H12",
			CardPresent:       true,
			CardID:            "8944000000000000012",
			SessionGeneration: "phys-h12-o1",
			IdentityState:     CardIdentified,
		}},
	})

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctrl1 := NewClientSessionController()
	client1 := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-h12", ProcessGeneration: "proc-old-1"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrl1,
	}
	done1 := make(chan error, 1)
	go func() { done1 <- client1.Run(ctx1) }()
	var stopClient1 sync.Once
	closeClient1 := func() {
		stopClient1.Do(func() {
			cancel1()
			<-done1
		})
	}
	defer closeClient1()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ctrl1.SupportsReaderDetach() {
			st := server.Statuses()
			if len(st) == 1 && st[0].Topology != nil && len(st[0].Topology.Readers) == 1 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Trigger initial detach whose ReleaseAfter fails -> leaves unreleased record in server.detachRecords.
	_, err = ctrl1.RequestReaderDetach(ctx1, ReaderDetachRequest{
		OperationID:       "detach-op-h12",
		ReaderName:        "Alcorlink H12",
		CardID:            "8944000000000000012",
		SessionGeneration: "phys-h12-o1",
	})
	if err == nil {
		t.Fatal("expected initial detach release failure")
	}
	<-releaseAttempted

	// Case 1: While client1 is still registered, a competing replacement connection
	// with a DIFFERENT ProcessGeneration is rejected by server.add! Earlier-generation
	// detach record MUST remain intact and releaseCalls MUST NOT advance!
	ctxRej, cancelRej := context.WithTimeout(context.Background(), 500*time.Millisecond)
	ctrlRej := NewClientSessionController()
	clientRej := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-h12", ProcessGeneration: "proc-rejected-2"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrlRej,
	}
	_ = clientRej.Run(ctxRej)
	cancelRej()

	server.detachMu.Lock()
	recCountAfterReject := len(server.detachRecords)
	server.detachMu.Unlock()
	if recCountAfterReject != 1 || releaseCalls.Load() != 1 {
		t.Fatalf("H12 regression: rejected connection modified detach records (count=%d releaseCalls=%d), want (1, 1)",
			recCountAfterReject, releaseCalls.Load())
	}

	// Disconnect client1 so replacement process can be admitted cleanly.
	closeClient1()
	waitAgentDisconnected(t, server, "agent-detach-h12")

	// Case 2: Admit a replacement connection with a new ProcessGeneration
	// while provider release STILL fails -> record MUST stay retryable in server.detachRecords!
	ctx2, cancel2 := context.WithCancel(context.Background())
	ctrl2 := NewClientSessionController()
	client2 := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-h12", ProcessGeneration: "proc-new-2"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrl2,
	}
	done2 := make(chan error, 1)
	go func() { done2 <- client2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()
	select {
	case n := <-releaseAttempted:
		if n != 2 {
			t.Fatalf("expected 2nd release attempt, got %d", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("H12 regression: admitted replacement process did not attempt prior-gen cleanup")
	}
	waitRetryable := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitRetryable) {
		server.detachMu.Lock()
		stillPresent := len(server.detachRecords) == 1
		releasing := false
		for _, r := range server.detachRecords {
			releasing = r.releasing
		}
		server.detachMu.Unlock()
		if stillPresent && !releasing {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	server.detachMu.Lock()
	recCountAfterFail := len(server.detachRecords)
	server.detachMu.Unlock()
	if recCountAfterFail != 1 {
		t.Fatalf("H12 regression: failed prior-gen cleanup erased detach record (count=%d, want 1)", recCountAfterFail)
	}

	// Case 3: Retry via live protocol over the SAME admitted ctrl2 WebSocket while
	// provider release STILL fails -> MUST return core_detach_release_failed (Accepted=false)
	// and keep the persisted record retryable!
	waitCtrl2 := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitCtrl2) && !ctrl2.SupportsReaderDetach() {
		time.Sleep(15 * time.Millisecond)
	}
	if !ctrl2.SupportsReaderDetach() {
		t.Fatal("H12 setup: ctrl2 did not complete client handshake")
	}
	liveFailResp, liveFailErr := ctrl2.RequestReaderDetach(context.Background(), ReaderDetachRequest{
		OperationID:          "detach-op-h12",
		ReaderName:           "Alcorlink H12",
		CardID:               "8944000000000000012",
		SessionGeneration:    "phys-h12-o1",
		ReconcilePriorDetach: true,
	})
	var liveFailRemote *RemoteError
	if !errors.As(liveFailErr, &liveFailRemote) || liveFailRemote.Code != "core_detach_release_failed" || liveFailResp.Accepted {
		t.Fatalf("H12 live failed retry = (%+v, %v), want core_detach_release_failed (Accepted=false)", liveFailResp, liveFailErr)
	}
	select {
	case n := <-releaseAttempted:
		if n != 3 {
			t.Fatalf("expected 3rd release attempt over live ctrl2, got %d", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("H12 live failed retry did not invoke provider releaseAfter")
	}

	// Case 4: Provider recovers -> retry over the SAME ctrl2 WebSocket without
	// calling internal reconcile helpers directly -> MUST execute releaseAfter,
	// return Accepted=true + original ReleaseToken, and mark record released!
	releaseShouldFail.Store(false)
	liveOKResp, liveOKErr := ctrl2.RequestReaderDetach(context.Background(), ReaderDetachRequest{
		OperationID:          "detach-op-h12",
		ReaderName:           "Alcorlink H12",
		CardID:               "8944000000000000012",
		SessionGeneration:    "phys-h12-o1",
		ReconcilePriorDetach: true,
	})
	if liveOKErr != nil || !liveOKResp.Accepted || liveOKResp.ReleaseToken != "tok-h12-prior" {
		t.Fatalf("H12 live recovered retry = (%+v, %v), want Accepted=true ReleaseToken=tok-h12-prior", liveOKResp, liveOKErr)
	}
	select {
	case n := <-releaseAttempted:
		if n != 4 {
			t.Fatalf("expected 4th release attempt over live ctrl2, got %d", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("H12 live recovered retry did not invoke provider releaseAfter")
	}
	server.detachMu.Lock()
	released := false
	for _, r := range server.detachRecords {
		if r != nil && r.agentID == "agent-detach-h12" && r.operationID == "detach-op-h12" {
			released = r.released
		}
	}
	server.detachMu.Unlock()
	if !released || releaseCalls.Load() != 4 {
		t.Fatalf("H12 regression: confirmed live retry did not mark record released (released=%t releaseCalls=%d), want (true, 4)",
			released, releaseCalls.Load())
	}
	// Idempotent replay of the SAME OperationID over ctrl2 returns the confirmed token
	// without invoking releaseAfter a 5th time!
	liveReplayResp, liveReplayErr := ctrl2.RequestReaderDetach(context.Background(), ReaderDetachRequest{
		OperationID:          "detach-op-h12",
		ReaderName:           "Alcorlink H12",
		CardID:               "8944000000000000012",
		SessionGeneration:    "phys-h12-o1",
		ReconcilePriorDetach: true,
	})
	if liveReplayErr != nil || !liveReplayResp.Accepted || liveReplayResp.ReleaseToken != "tok-h12-prior" || releaseCalls.Load() != 4 {
		t.Fatalf("H12 idempotent replay = (%+v, %v, releaseCalls=%d), want Accepted=true tok-h12-prior calls=4",
			liveReplayResp, liveReplayErr, releaseCalls.Load())
	}
}

func TestReaderDetachRetryDuringAuthorizationJoinsSingleRecord(t *testing.T) {
	server, err := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	if err != nil {
		t.Fatal(err)
	}
	var authCalls, releaseCalls atomic.Int32
	authEntered := make(chan struct{}, 4)
	authRelease := make(chan struct{})
	server.SetReaderDetachAuthorizer(func(_ context.Context, _ ConnectionStatus, _ ReaderDetachRequest) (string, func(context.Context) error, error) {
		n := authCalls.Add(1)
		authEntered <- struct{}{}
		<-authRelease
		return "tok-join-" + string(rune('0'+n)), func(context.Context) error {
			releaseCalls.Add(1)
			return nil
		}, nil
	})
	host := httptest.NewServer(server)
	defer host.Close()

	src := &detachTestSnapshotSource{}
	src.snap.Store(TopologySnapshot{
		ReaderCondition: ReaderReady,
		Readers: []ReaderFact{{
			ReaderName: "Alcorlink Join", CardPresent: true, CardID: "8944000000000000031",
			SessionGeneration: "phys-join-o1", IdentityState: CardIdentified,
		}},
	})
	ctrl := NewClientSessionController()
	client := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-join", ProcessGeneration: "proc-join-1"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrl,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !ctrl.SupportsReaderDetach() {
		time.Sleep(20 * time.Millisecond)
	}
	if !ctrl.SupportsReaderDetach() {
		t.Fatal("client did not negotiate reader-detach-v1")
	}
	req := ReaderDetachRequest{
		OperationID: "detach-op-join", ReaderName: "Alcorlink Join",
		CardID: "8944000000000000031", SessionGeneration: "phys-join-o1",
	}

	// First Agent request times out on the client while Core is still authorizing.
	firstCtx, firstCancel := context.WithTimeout(ctx, 300*time.Millisecond)
	go func() { _, _ = ctrl.RequestReaderDetach(firstCtx, req) }()
	select {
	case <-authEntered:
	case <-time.After(3 * time.Second):
		firstCancel()
		t.Fatal("first authorization did not start")
	}
	<-firstCtx.Done()
	firstCancel()

	// Retry of the SAME operation while the first authorization is still paused.
	type outcome struct {
		resp ReaderDetachResponse
		err  error
	}
	retryDone := make(chan outcome, 1)
	go func() {
		resp, err := ctrl.RequestReaderDetach(ctx, req)
		retryDone <- outcome{resp, err}
	}()
	select {
	case <-authEntered:
		close(authRelease)
		t.Fatal("H12 regression: retry started a second authorization while the first was in flight")
	case <-time.After(300 * time.Millisecond):
	}
	close(authRelease)
	var got outcome
	select {
	case got = <-retryDone:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not complete after the first authorization finished")
	}
	if got.err != nil || !got.resp.Accepted || got.resp.ReleaseToken != "tok-join-1" {
		t.Fatalf("retry = (%+v, %v), want Accepted with the single first token tok-join-1", got.resp, got.err)
	}
	if authCalls.Load() != 1 || releaseCalls.Load() != 1 {
		t.Fatalf("authCalls=%d releaseCalls=%d, want exactly one authorization and one release", authCalls.Load(), releaseCalls.Load())
	}
	server.detachMu.Lock()
	records := 0
	for _, rec := range server.detachRecords {
		if rec != nil && rec.agentID == "agent-detach-join" {
			records++
		}
	}
	server.detachMu.Unlock()
	if records != 1 {
		t.Fatalf("detach records for agent = %d, want exactly 1", records)
	}
}

func TestReaderDetachPostCommitReleaseFailureAlwaysReportsRetryableCode(t *testing.T) {
	server, err := NewServer(TokenResolverFunc(func(context.Context, string) (string, error) { return testToken, nil }))
	if err != nil {
		t.Fatal(err)
	}
	var releaseFails atomic.Bool
	releaseFails.Store(true)
	var authCalls atomic.Int32
	server.SetReaderDetachAuthorizer(func(context.Context, ConnectionStatus, ReaderDetachRequest) (string, func(context.Context) error, error) {
		authCalls.Add(1)
		return "tok-postcommit", func(context.Context) error {
			if releaseFails.Load() {
				// e.g. Core's catalog read failed after the detach was recorded.
				return &RemoteError{Kind: "failed", Code: "core_catalog_unavailable"}
			}
			return nil
		}, nil
	})
	host := httptest.NewServer(server)
	defer host.Close()
	src := &detachTestSnapshotSource{}
	src.snap.Store(TopologySnapshot{
		ReaderCondition: ReaderReady,
		Readers: []ReaderFact{{
			ReaderName: "Alcorlink PostCommit", CardPresent: true, CardID: "8944000000000000041",
			SessionGeneration: "phys-pc-o1", IdentityState: CardIdentified,
		}},
	})
	ctrl := NewClientSessionController()
	client := Client{
		URL:              strings.Replace(host.URL, "http://", "ws://", 1) + "/v1/agent/ws",
		Token:            testToken,
		Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-detach-pc", ProcessGeneration: "proc-pc-1"},
		Authenticator:    &fakeAuthenticator{},
		OperationTimeout: time.Minute,
		Health:           src.Snapshot,
		HealthEvery:      200 * time.Millisecond,
		SessionControl:   ctrl,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !ctrl.SupportsReaderDetach() {
		time.Sleep(20 * time.Millisecond)
	}
	req := ReaderDetachRequest{
		OperationID: "detach-op-pc", ReaderName: "Alcorlink PostCommit",
		CardID: "8944000000000000041", SessionGeneration: "phys-pc-o1",
	}
	resp, err := ctrl.RequestReaderDetach(ctx, req)
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.Code != "core_detach_release_failed" || resp.Accepted {
		t.Fatalf("post-commit release failure = (%+v, %v), want retryable core_detach_release_failed", resp, err)
	}
	// The Agent keeps its fence and retries the ORIGINAL operation ID.
	releaseFails.Store(false)
	resp, err = ctrl.RequestReaderDetach(ctx, req)
	if err != nil || !resp.Accepted || resp.ReleaseToken != "tok-postcommit" || authCalls.Load() != 1 {
		t.Fatalf("retry of original op = (%+v, %v, auth=%d), want Accepted tok-postcommit with one authorization", resp, err, authCalls.Load())
	}
}

func waitAgentDisconnected(t *testing.T, server *Server, agentID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, connected := server.Status(agentID); !connected && len(server.Statuses()) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent %s did not finish server disconnect cleanup within 5s", agentID)
}
