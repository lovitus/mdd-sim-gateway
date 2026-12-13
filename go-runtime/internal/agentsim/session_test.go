package agentsim

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
)

type fakeCard struct {
	mu         sync.Mutex
	handler    func([]byte) ([]byte, error)
	commands   [][]byte
	begins     int
	ends       int
	closes     int
	unpowers   int
	beginErrAt int
	endErrAt   int
}

func (card *fakeCard) BeginTransaction() error {
	card.mu.Lock()
	defer card.mu.Unlock()
	card.begins++
	if card.beginErrAt == card.begins {
		return errors.New("begin transaction failed")
	}
	return nil
}

func (card *fakeCard) EndTransaction() error {
	card.mu.Lock()
	defer card.mu.Unlock()
	card.ends++
	if card.endErrAt == card.ends {
		return errors.New("end transaction failed")
	}
	return nil
}

func (card *fakeCard) Transmit(command []byte) ([]byte, error) {
	card.mu.Lock()
	defer card.mu.Unlock()
	copy := append([]byte(nil), command...)
	card.commands = append(card.commands, copy)
	return card.handler(copy)
}

func (card *fakeCard) Close() error {
	card.mu.Lock()
	defer card.mu.Unlock()
	card.closes++
	return nil
}

func (card *fakeCard) UnpowerOnClose() { card.mu.Lock(); defer card.mu.Unlock(); card.unpowers++ }

type fakeConnector struct {
	cards map[string]*fakeCard
}

const (
	pinAlreadyVerified = iota
	pinRejected
	pinAcceptedPerTransaction
)

func (connector fakeConnector) Connect(readerName string) (Card, error) {
	card := connector.cards[readerName]
	if card == nil {
		return nil, errors.New("reader unavailable")
	}
	return card, nil
}

func TestManagerAuthenticatesExactLiveCardSession(t *testing.T) {
	const cardID = "8944000000000000001"
	card := scriptedCard(cardID, pinAlreadyVerified)
	manager, err := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader-a": card}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(ctx, agentreader.Reader{
			Name: "reader-a", CardPresent: true, SessionGeneration: "session-a",
		})
	}()
	waitForSession(t, manager, "session-a")
	request := agentlink.AKARequest{
		OperationID: "aka-1", SessionGeneration: "session-a", CardID: cardID,
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	}
	response := manager.AuthenticateAKA(context.Background(), request)
	if response.Failure != nil || response.SW1 != 0x90 || response.SW2 != 0 ||
		!bytes.Equal(response.Body, []byte{0xDB, 0x04, 1, 2, 3, 4}) {
		t.Fatalf("AuthenticateAKA() = %+v", response)
	}
	wrong := request
	wrong.OperationID = "aka-2"
	wrong.CardID = "1"
	if response := manager.AuthenticateAKA(context.Background(), wrong); response.Failure == nil || response.Failure.Code != "card_identity_mismatch" {
		t.Fatalf("identity mismatch = %+v", response)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SIM session did not stop")
	}
	if response := manager.AuthenticateAKA(context.Background(), request); response.Failure == nil || response.Failure.Code != "card_session_replaced" {
		t.Fatalf("removed session response = %+v", response)
	}
	card.mu.Lock()
	defer card.mu.Unlock()
	if card.begins != 2 || card.ends != 2 || card.closes != 1 {
		t.Fatalf("card lifecycle begins=%d ends=%d closes=%d", card.begins, card.ends, card.closes)
	}
}

func TestProfileRefreshExpectationDoesNotFollowPhysicalCardReplacement(t *testing.T) {
	card := scriptedCard("8944000000000000001", pinAlreadyVerified)
	manager, err := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader": card}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	manager.refreshExpected = map[string]string{"reader": "old-insertion"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(ctx, agentreader.Reader{Name: "reader", CardPresent: true, SessionGeneration: "new-insertion"})
	}()
	waitForSession(t, manager, "new-insertion")
	manager.mu.RLock()
	remaining := len(manager.refreshExpected)
	manager.mu.RUnlock()
	if remaining != 0 {
		t.Fatal("old eUICC expectation survived physical replacement")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("replacement session did not close")
	}
}

func TestManagerVerifiesPINOnlyForExactReaderSession(t *testing.T) {
	const cardID = "8944000000000000001"
	card := scriptedCard(cardID, pinAcceptedPerTransaction)
	manager, err := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader-a": card}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(ctx, agentreader.Reader{Name: "reader-a", CardPresent: true, SessionGeneration: "session-pin"})
	}()
	waitForSession(t, manager, "session-pin")
	statusRequest := agentlink.SIMPINRequest{OperationID: "pin-status-1", ProcessGeneration: "process-1",
		CardID: cardID, ReaderName: "reader-a", SIMSessionGeneration: "session-pin", Action: agentlink.SIMPINStatus}
	status := manager.ExecuteSIMPIN(context.Background(), statusRequest)
	if status.Failure != nil || status.State != "retry_counter" || status.AttemptsRemaining == nil || *status.AttemptsRemaining != 3 {
		t.Fatalf("status=%+v", status)
	}
	request := agentlink.SIMPINRequest{OperationID: "pin-operation-1", ProcessGeneration: "process-1", CardID: cardID, ReaderName: "reader-a", SIMSessionGeneration: "session-pin", Action: agentlink.SIMPINVerify, PIN: "1234"}
	response := manager.ExecuteSIMPIN(context.Background(), request)
	if response.Failure != nil || response.State != "verified" {
		t.Fatalf("response=%+v", response)
	}
	statusRequest.OperationID = "pin-status-2"
	status = manager.ExecuteSIMPIN(context.Background(), statusRequest)
	if status.Failure != nil || status.State != "retry_counter" || status.AttemptsRemaining == nil || *status.AttemptsRemaining != 3 {
		t.Fatalf("post-verify status=%+v", status)
	}
	wrong := request
	wrong.CardID = "8944000000000000002"
	if response := manager.ExecuteSIMPIN(context.Background(), wrong); response.Failure == nil || response.Failure.Code != "sim_pin_session_replaced" {
		t.Fatalf("wrong identity=%+v", response)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SIM session did not stop")
	}
}

func TestReaderPINSeparatesPrewriteFailureUnknownOutcomeAndRejection(t *testing.T) {
	for name, test := range map[string]struct {
		handler   func([]byte) ([]byte, error)
		wantState string
		wantCode  string
		retryable bool
	}{
		"prewrite": {
			handler:   func([]byte) ([]byte, error) { return nil, errors.New("status transport failed") },
			wantState: "unavailable", wantCode: "sim_pin_prewrite_status_unavailable", retryable: true,
		},
		"unknown": {
			handler: func(command []byte) ([]byte, error) {
				if len(command) == 5 && command[1] == 0x20 {
					return []byte{0x63, 0xC3}, nil
				}
				return nil, errors.New("VERIFY response lost")
			},
			wantState: "unknown", wantCode: "sim_pin_outcome_unknown", retryable: false,
		},
		"rejected": {
			handler: func(command []byte) ([]byte, error) {
				if len(command) == 5 && command[1] == 0x20 {
					return []byte{0x63, 0xC3}, nil
				}
				return []byte{0x63, 0xC2}, nil
			},
			wantState: "failed", wantCode: "sim_pin_verification_failed", retryable: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			card := &fakeCard{handler: test.handler}
			manager, _ := NewManager(fakeConnector{}, nil)
			current := &session{readerName: "reader", generation: "session", cardID: "8944000000000000001",
				card: card, ctx: context.Background()}
			current.active.Store(true)
			manager.sessions[current.generation] = current
			response := manager.ExecuteSIMPIN(context.Background(), agentlink.SIMPINRequest{
				OperationID: "pin-outcome", ProcessGeneration: "process", ReaderName: "reader",
				SIMSessionGeneration: "session", CardID: current.cardID, Action: agentlink.SIMPINVerify, PIN: "1234",
			})
			if response.State != test.wantState || response.Failure == nil || response.Failure.Code != test.wantCode ||
				response.Failure.Retryable != test.retryable || response.Validate() != nil {
				t.Fatalf("response=%+v", response)
			}
		})
	}
}

func TestReaderPINStatusReleaseFailureRemainsCredentialFreeAndRetryable(t *testing.T) {
	card := &fakeCard{handler: func([]byte) ([]byte, error) { return []byte{0x63, 0xC3}, nil }, endErrAt: 1}
	manager, _ := NewManager(fakeConnector{}, nil)
	current := &session{readerName: "reader", generation: "session", cardID: "8944000000000000001",
		card: card, ctx: context.Background()}
	current.active.Store(true)
	manager.sessions[current.generation] = current
	response := manager.ExecuteSIMPIN(context.Background(), agentlink.SIMPINRequest{
		OperationID: "pin-status-release", ProcessGeneration: "process", ReaderName: "reader",
		SIMSessionGeneration: "session", CardID: current.cardID, Action: agentlink.SIMPINStatus,
	})
	if response.State != "unavailable" || response.AttemptsRemaining != nil || response.Failure == nil ||
		response.Failure.Code != "sim_pin_transaction_release_failed" || !response.Failure.Retryable || response.Validate() != nil {
		t.Fatalf("response=%+v", response)
	}
}

func TestReaderSIMIdentitySkipsSecureElementProbeWithoutWeakeningContinuity(t *testing.T) {
	for _, scenario := range []string{"scoped", "full", "pin", "partial", "cancel", "removed", "replaced", "iccid", "end"} {
		t.Run(scenario, func(t *testing.T) {
			manager, current, _ := metadataRecoveryFixture(t)
			length := 2
			if scenario == "partial" {
				length = 0
			}
			card := readerIdentityCard(t, "234100000000001", length, "+447785016005", scenario == "pin", nil)
			current.card = card
			oldSIM := current.simIdentity
			cached := &agentlink.EUICCFact{EID: testEID}
			current.secureElements = []secureElement{{fact: cached}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			probes := 0
			original := card.handler
			card.handler = func(command []byte) ([]byte, error) {
				if len(command) > 1 && command[1] == 0x70 {
					probes++
					return nil, errors.New("secure-element probe unavailable")
				}
				value, err := original(command)
				if scenario == "iccid" && len(command) == 5 && command[1] == 0xB0 && command[4] == 10 {
					return append(encodeICCID("8944000000000000002"), 0x90, 0), nil
				}
				if len(command) == 5 && command[1] == 0xB2 && command[4] == 0x1C {
					switch scenario {
					case "cancel":
						cancel()
					case "removed":
						current.active.Store(false)
					case "replaced":
						manager.sessions[current.generation] = &session{}
					}
				}
				return value, err
			}
			if scenario == "end" {
				card.endErrAt = 1
			}
			request := agentlink.ReaderReadbackRequest{OperationID: "scoped-readback", ProcessGeneration: "process",
				ReaderName: current.readerName, CardID: current.cardID, SIMSessionGeneration: current.generation, Scope: agentlink.ReaderReadbackSIMIdentity}
			if scenario == "full" {
				request.Scope = ""
			}
			result := manager.ReadReader(ctx, request)
			success := scenario == "scoped" || scenario == "pin" || scenario == "partial"
			if success {
				if result.State != "applied" || result.Reader == nil || result.Reader.SIM == nil {
					t.Fatalf("SIM_SCOPE_INDEPENDENT: fresh SIM identity blocked by secure-element probe: %+v", result)
				}
				want := "ready"
				if scenario == "pin" {
					want = "pin_required"
				}
				if scenario == "partial" {
					want = "partial"
				}
				if result.Reader.SIM.IdentityState != want || current.simIdentity == oldSIM || result.ValidateFor(request) != nil {
					t.Fatalf("fresh scoped result=%+v SIM=%+v", result, result.Reader.SIM)
				}
			} else {
				want := map[string]string{"full": "reader_readback_secure_element_failed", "cancel": "reader_readback_interrupted",
					"removed": "reader_readback_identity_stale", "replaced": "reader_readback_identity_stale",
					"iccid": "reader_readback_identity_changed", "end": "reader_readback_transaction_release_failed"}[scenario]
				if result.State != "unknown" || result.ErrorCode != want || current.simIdentity != oldSIM {
					t.Fatalf("failed observation committed or lost cause: %+v", result)
				}
			}
			if current.secureElements[0].fact != cached || (result.Reader != nil && (result.Reader.EUICC != nil || len(result.Reader.SecureElements) != 0)) {
				t.Fatal("SIM read erased retained eUICC metadata or asserted it as fresh")
			}
			if scenario == "full" && probes == 0 || scenario != "full" && probes != 0 {
				t.Fatalf("scope=%q secure probes=%d", request.Scope, probes)
			}
		})
	}
}

func TestReaderReadbackFailureCodes(t *testing.T) {
	const cardID = "8944000000000000001"
	request := agentlink.ReaderReadbackRequest{
		OperationID: "reader-readback-test", ProcessGeneration: "process-1",
		ReaderName: "reader-a", CardID: cardID, SIMSessionGeneration: "session-a",
	}
	stale, err := NewManager(fakeConnector{cards: map[string]*fakeCard{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response := stale.ReadReader(context.Background(), request); response.ErrorCode != "reader_readback_identity_stale" {
		t.Fatalf("stale response=%+v", response)
	}
	if code := readerReadbackErrorCode(context.Canceled); code != "reader_readback_interrupted" {
		t.Fatalf("canceled code=%q", code)
	}

	for name, testCase := range map[string]struct {
		mutate   func(*fakeCard)
		wantCode string
	}{
		"begin transaction": {
			mutate:   func(card *fakeCard) { card.beginErrAt = card.begins + 1 },
			wantCode: "reader_readback_transaction_failed",
		},
		"ICCID read": {
			mutate: func(card *fakeCard) {
				original := card.handler
				card.handler = func(command []byte) ([]byte, error) {
					if len(command) == 5 && command[1] == 0xB0 {
						return nil, errors.New("reader transport failed")
					}
					return original(command)
				}
			},
			wantCode: "reader_readback_iccid_failed",
		},
		"ICCID changed": {
			mutate: func(card *fakeCard) {
				original := card.handler
				card.handler = func(command []byte) ([]byte, error) {
					if len(command) == 5 && command[1] == 0xB0 {
						return append(encodeICCID("8944000000000000002"), 0x90, 0x00), nil
					}
					return original(command)
				}
			},
			wantCode: "reader_readback_identity_changed",
		},
		"secure element": {
			mutate: func(card *fakeCard) {
				original := card.handler
				card.handler = func(command []byte) ([]byte, error) {
					if bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0x00, 0x00}) {
						return nil, errors.New("secure element transport failed")
					}
					return original(command)
				}
			},
			wantCode: "reader_readback_secure_element_failed",
		},
		"end transaction": {
			mutate: func(card *fakeCard) {
				original := card.handler
				card.handler = func(command []byte) ([]byte, error) {
					if len(command) > 8 && command[1] == 0xA4 && command[2] == 0x04 {
						return []byte{0x6A, 0x82}, nil
					}
					return original(command)
				}
				card.endErrAt = card.ends + 1
			},
			wantCode: "reader_readback_transaction_release_failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			card := scriptedCard(cardID, pinAlreadyVerified)
			manager, err := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader-a": card}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- manager.Run(ctx, agentreader.Reader{Name: "reader-a", CardPresent: true, SessionGeneration: "session-a"})
			}()
			waitForSession(t, manager, "session-a")
			card.mu.Lock()
			testCase.mutate(card)
			card.mu.Unlock()
			response := manager.ReadReader(context.Background(), request)
			if response.State != "unknown" || response.ErrorCode != testCase.wantCode {
				t.Fatalf("response=%+v, want code %q", response, testCase.wantCode)
			}
			cancel()
			<-done
		})
	}
}

func TestReaderReadbackRejectsSessionRemovedAfterLastAPDU(t *testing.T) {
	const cardID = "8944000000000000001"
	card := scriptedCard(cardID, pinAlreadyVerified)
	manager, err := NewManager(fakeConnector{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	current := &session{readerName: "reader-a", generation: "session-a", cardID: cardID,
		card: card, ctx: ctx}
	current.active.Store(true)
	manager.sessions[current.generation] = current
	card.mu.Lock()
	original := card.handler
	card.handler = func(command []byte) ([]byte, error) {
		response, transmitErr := original(command)
		if len(command) > 8 && command[1] == 0xA4 && command[2] == 0x04 {
			current.active.Store(false)
			cancel()
		}
		return response, transmitErr
	}
	card.mu.Unlock()
	response := manager.ReadReader(context.Background(), agentlink.ReaderReadbackRequest{
		OperationID: "reader-readback-removed", ProcessGeneration: "process-1",
		ReaderName: "reader-a", CardID: cardID, SIMSessionGeneration: "session-a",
	})
	if response.State != "unknown" || response.ErrorCode != "reader_readback_identity_stale" {
		t.Fatalf("response=%+v", response)
	}
}

func TestAgentWSSRoutesToExactPCSCSession(t *testing.T) {
	const (
		cardID = "8944000000000000001"
		token  = "abcdef0123456789abcdef0123456789"
	)
	card := scriptedCard(cardID, pinAlreadyVerified)
	manager, _ := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader-wss": card}}, nil)
	sessionContext, stopSession := context.WithCancel(context.Background())
	sessionDone := make(chan error, 1)
	go func() {
		sessionDone <- manager.Run(sessionContext, agentreader.Reader{
			Name: "reader-wss", CardPresent: true, SessionGeneration: "card-wss-1",
		})
	}()
	waitForSession(t, manager, "card-wss-1")
	defer func() { stopSession(); <-sessionDone }()

	server, err := agentlink.NewServer(agentlink.TokenResolverFunc(
		func(context.Context, string) (string, error) { return token, nil },
	))
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	linkContext, stopLink := context.WithCancel(context.Background())
	linkDone := make(chan error, 1)
	go func() {
		linkDone <- (agentlink.Client{
			URL:   strings.Replace(httpServer.URL, "http://", "ws://", 1) + "/v1/agent/connect",
			Token: token,
			Hello: agentlink.Hello{
				SchemaVersion: agentlink.SchemaVersion, AgentID: "agent-wss", ProcessGeneration: "process-wss-1",
			},
			Authenticator: manager, OperationTimeout: time.Second,
		}).Run(linkContext)
	}()
	defer func() { stopLink(); <-linkDone }()

	request := agentlink.AKARequest{
		OperationID: "wss-aka-1", SessionGeneration: "card-wss-1", CardID: cardID,
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		response, requestErr := server.AuthenticateAKA(
			context.Background(), "agent-wss", "process-wss-1", request,
		)
		if errors.Is(requestErr, agentlink.ErrAgentOffline) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
			continue
		}
		if requestErr != nil || response.SW1 != 0x90 || !bytes.Equal(response.Body, []byte{0xDB, 0x04, 1, 2, 3, 4}) {
			t.Fatalf("WSS AKA response=%+v error=%v", response, requestErr)
		}
		break
	}
}

func TestManagerKeepsBlankCardVisibleWithoutOfferingAKA(t *testing.T) {
	card := &fakeCard{handler: func(command []byte) ([]byte, error) {
		if bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0xE2, 0x00}) {
			return []byte{0x6A, 0x82}, nil
		}
		return []byte{0x90, 0x00}, nil
	}}
	manager, _ := NewManager(fakeConnector{cards: map[string]*fakeCard{"blank": card}}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(ctx, agentreader.Reader{Name: "blank", CardPresent: true, SessionGeneration: "blank-session"})
	}()
	waitForSession(t, manager, "blank-session")
	views := manager.Sessions()
	if len(views) != 1 || views[0].CardID != "" {
		t.Fatalf("blank card view = %+v", views)
	}
	response := manager.AuthenticateAKA(context.Background(), agentlink.AKARequest{
		OperationID: "blank-op", SessionGeneration: "blank-session", CardID: "1",
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	})
	if response.Failure == nil || response.Failure.Code != "card_identity_unavailable" {
		t.Fatalf("blank card AKA response = %+v", response)
	}
	cancel()
	<-done
}

func TestManagerDoesNotRepeatRejectedPINInOneProcess(t *testing.T) {
	const cardID = "8944000000000000001"
	card := scriptedCard(cardID, pinRejected)
	manager, _ := NewManager(
		fakeConnector{cards: map[string]*fakeCard{"pin-reader": card}},
		PINResolverFunc(func(context.Context, string) (string, error) { return "1234", nil }),
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(ctx, agentreader.Reader{Name: "pin-reader", CardPresent: true, SessionGeneration: "pin-session"})
	}()
	waitForSession(t, manager, "pin-session")
	request := agentlink.AKARequest{
		OperationID: "pin-1", SessionGeneration: "pin-session", CardID: cardID,
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	}
	first := manager.AuthenticateAKA(context.Background(), request)
	request.OperationID = "pin-2"
	second := manager.AuthenticateAKA(context.Background(), request)
	if first.Failure == nil || second.Failure == nil || first.Failure.Code != "pin_verification_failed" || second.Failure.Code != "pin_verification_failed" {
		t.Fatalf("PIN failures first=%+v second=%+v", first, second)
	}
	card.mu.Lock()
	verifyCount := 0
	for _, command := range card.commands {
		if len(command) == 13 && command[1] == 0x20 {
			verifyCount++
		}
	}
	card.mu.Unlock()
	if verifyCount != 1 {
		t.Fatalf("VERIFY PIN count = %d, want 1", verifyCount)
	}
	cancel()
	<-done
}

func TestManagerRepeatsAcceptedPINAfterTransactionRelock(t *testing.T) {
	const cardID = "8944000000000000001"
	card := scriptedCard(cardID, pinAcceptedPerTransaction)
	manager, _ := NewManager(
		fakeConnector{cards: map[string]*fakeCard{"pin-reader": card}},
		PINResolverFunc(func(context.Context, string) (string, error) { return "1234", nil }),
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(ctx, agentreader.Reader{Name: "pin-reader", CardPresent: true, SessionGeneration: "pin-session"})
	}()
	waitForSession(t, manager, "pin-session")
	request := agentlink.AKARequest{
		OperationID: "pin-success-1", SessionGeneration: "pin-session", CardID: cardID,
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	}
	first := manager.AuthenticateAKA(context.Background(), request)
	request.OperationID = "pin-success-2"
	second := manager.AuthenticateAKA(context.Background(), request)
	if first.Failure != nil || second.Failure != nil {
		t.Fatalf("PIN results first=%+v second=%+v", first, second)
	}
	card.mu.Lock()
	verifyCount := 0
	for _, command := range card.commands {
		if len(command) == 13 && command[1] == 0x20 {
			verifyCount++
		}
	}
	card.mu.Unlock()
	if verifyCount != 2 {
		t.Fatalf("VERIFY PIN count = %d, want one per relocked transaction", verifyCount)
	}
	cancel()
	<-done
}

func TestVerifyPINPreservesFinalTwoAttempts(t *testing.T) {
	for _, remaining := range []byte{1, 2} {
		var commands [][]byte
		card := &fakeCard{handler: func(command []byte) ([]byte, error) {
			commands = append(commands, append([]byte(nil), command...))
			return []byte{0x63, 0xC0 | remaining}, nil
		}}
		attempted, err := verifyPIN(context.Background(), card, "1234", true)
		if attempted || err == nil || !strings.Contains(err.Error(), "retry counter is too low") {
			t.Fatalf("remaining=%d attempted=%t err=%v", remaining, attempted, err)
		}
		if len(commands) != 1 || len(commands[0]) != 5 {
			t.Fatalf("remaining=%d commands=%X, PIN must not be submitted", remaining, commands)
		}
	}
}

func TestIdentityTransportFailureRetriesThroughSessionWorker(t *testing.T) {
	card := &fakeCard{handler: func(command []byte) ([]byte, error) {
		if len(command) > 1 && command[1] == 0xB0 {
			return nil, errors.New("reader removed")
		}
		return []byte{0x90, 0x00}, nil
	}}
	manager, _ := NewManager(fakeConnector{cards: map[string]*fakeCard{"broken": card}}, nil)
	err := manager.Run(context.Background(), agentreader.Reader{
		Name: "broken", CardPresent: true, SessionGeneration: "broken-session",
	})
	if err == nil || len(manager.Sessions()) != 0 {
		t.Fatalf("Run() error=%v sessions=%+v", err, manager.Sessions())
	}
}

func TestIdentityUnexpectedStatusRetriesInsteadOfBecomingBlank(t *testing.T) {
	card := &fakeCard{handler: func([]byte) ([]byte, error) { return []byte{0x6F, 0x00}, nil }}
	manager, _ := NewManager(fakeConnector{cards: map[string]*fakeCard{"status": card}}, nil)
	err := manager.Run(context.Background(), agentreader.Reader{
		Name: "status", CardPresent: true, SessionGeneration: "status-session",
	})
	if err == nil || len(manager.Sessions()) != 0 {
		t.Fatalf("Run() error=%v sessions=%+v", err, manager.Sessions())
	}
}

func TestApplicationTransportAndTransactionReleaseRemainFailures(t *testing.T) {
	const cardID = "8944000000000000001"
	for name, testCase := range map[string]struct {
		mutate   func(*fakeCard)
		wantCode string
	}{
		"select transport": {
			mutate: func(card *fakeCard) {
				original := card.handler
				card.handler = func(command []byte) ([]byte, error) {
					if bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0x00, 0x00}) {
						return nil, errors.New("reader transport failed")
					}
					return original(command)
				}
			},
			wantCode: "sim_select_transport_failed",
		},
		"release transaction": {
			mutate:   func(card *fakeCard) { card.endErrAt = 2 },
			wantCode: "pcsc_transaction_release_failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			card := scriptedCard(cardID, pinAlreadyVerified)
			testCase.mutate(card)
			manager, _ := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader": card}}, nil)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- manager.Run(ctx, agentreader.Reader{Name: "reader", CardPresent: true, SessionGeneration: "session"})
			}()
			waitForSession(t, manager, "session")
			response := manager.AuthenticateAKA(context.Background(), agentlink.AKARequest{
				OperationID: "op", SessionGeneration: "session", CardID: cardID,
				Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
			})
			if response.Failure == nil || response.Failure.Code != testCase.wantCode || response.Body != nil {
				t.Fatalf("AuthenticateAKA() = %+v, want code %s", response, testCase.wantCode)
			}
			cancel()
			<-done
		})
	}
}

func TestAuthenticateCorrectsMissingLeWithoutCorruptingChallenge(t *testing.T) {
	var commands [][]byte
	card := &fakeCard{handler: func(command []byte) ([]byte, error) {
		commands = append(commands, append([]byte(nil), command...))
		if len(commands) == 1 {
			return []byte{0x6C, 0x00}, nil
		}
		return []byte{0xDB, 0x00, 0x90, 0x00}, nil
	}}
	response, err := authenticate(context.Background(), card, make([]byte, 16), make([]byte, 16))
	if err != nil || !response.success() || len(commands) != 2 {
		t.Fatalf("authenticate response=%+v commands=%d err=%v", response, len(commands), err)
	}
	if len(commands[1]) != len(commands[0])+1 || !bytes.Equal(commands[1][:len(commands[0])], commands[0]) {
		t.Fatalf("corrected AUTH command first=%X second=%X", commands[0], commands[1])
	}
}

func scriptedCard(cardID string, pinBehavior int) *fakeCard {
	aid, _ := hex.DecodeString(usimAIDPrefix + "FFFFFFFF")
	iccid := encodeICCID(cardID)
	return &fakeCard{handler: func(command []byte) ([]byte, error) {
		switch {
		case bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x3F, 0x00, 0x00}):
			return []byte{0x90, 0x00}, nil
		case bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0xE2, 0x00}):
			return []byte{0x90, 0x00}, nil
		case len(command) == 5 && command[1] == 0xB0:
			return append(iccid, 0x90, 0x00), nil
		case bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0x00, 0x00}):
			return []byte{0x90, 0x00}, nil
		case len(command) == 5 && command[1] == 0xB2 && command[2] == 1 && command[4] == 0:
			return []byte{0x6C, byte(len(aid) + 4)}, nil
		case len(command) == 5 && command[1] == 0xB2 && command[2] == 1:
			record := append([]byte{0x61, byte(len(aid) + 2), 0x4F, byte(len(aid))}, aid...)
			return append(record, 0x90, 0x00), nil
		case len(command) == 5 && command[1] == 0xB2 && command[2] == 2:
			return []byte{0x6A, 0x83}, nil
		case len(command) >= 5 && command[1] == 0xA4 && command[2] == 0x04:
			return []byte{0x90, 0x00}, nil
		case len(command) == 5 && command[1] == 0x20:
			if pinBehavior != pinAlreadyVerified {
				return []byte{0x63, 0xC3}, nil
			}
			return []byte{0x90, 0x00}, nil
		case len(command) == 13 && command[1] == 0x20:
			if pinBehavior == pinRejected {
				return []byte{0x63, 0xC2}, nil
			}
			return []byte{0x90, 0x00}, nil
		case len(command) >= 5 && command[1] == 0x88:
			return []byte{0x61, 0x06}, nil
		case bytes.Equal(command, []byte{0x00, 0xC0, 0x00, 0x00, 0x06}):
			return []byte{0xDB, 0x04, 1, 2, 3, 4, 0x90, 0x00}, nil
		default:
			return nil, fmt.Errorf("unexpected APDU %X", command)
		}
	}}
}

func encodeICCID(cardID string) []byte {
	if len(cardID)%2 != 0 {
		cardID += "F"
	}
	encoded := make([]byte, len(cardID)/2)
	for index := range encoded {
		low := fromHex(cardID[index*2])
		high := fromHex(cardID[index*2+1])
		encoded[index] = low | high<<4
	}
	return encoded
}

func fromHex(value byte) byte {
	if value >= '0' && value <= '9' {
		return value - '0'
	}
	return 0x0F
}

func waitForSession(t *testing.T, manager *Manager, generation string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, view := range manager.Sessions() {
			if view.SessionGeneration == generation {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("session %s did not appear", generation)
}

func multiRecordEFDIRCard(cardID string, dummyRecords int) *fakeCard {
	aid, _ := hex.DecodeString(usimAIDPrefix + "FFFFFFFF")
	iccid := encodeICCID(cardID)
	return &fakeCard{handler: func(command []byte) ([]byte, error) {
		switch {
		case bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x3F, 0x00, 0x00}):
			return []byte{0x90, 0x00}, nil
		case bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0xE2, 0x00}):
			return []byte{0x90, 0x00}, nil
		case len(command) == 5 && command[1] == 0xB0:
			return append(iccid, 0x90, 0x00), nil
		case bytes.Equal(command, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0x00, 0x00}):
			return []byte{0x90, 0x00}, nil
		case len(command) == 5 && command[1] == 0xB2:
			rec := int(command[2])
			if rec <= dummyRecords {
				other, _ := hex.DecodeString("A0000000090001FFFFFFFF89")
				record := append([]byte{0x61, byte(len(other) + 2), 0x4F, byte(len(other))}, other...)
				return append(record, 0x90, 0x00), nil
			}
			if rec == dummyRecords+1 {
				record := append([]byte{0x61, byte(len(aid) + 2), 0x4F, byte(len(aid))}, aid...)
				return append(record, 0x90, 0x00), nil
			}
			return []byte{0x6A, 0x83}, nil
		case len(command) >= 5 && command[1] == 0xA4 && command[2] == 0x04:
			return []byte{0x90, 0x00}, nil
		case len(command) == 5 && command[1] == 0x20:
			return []byte{0x90, 0x00}, nil
		case len(command) >= 5 && command[1] == 0x88:
			return []byte{0xDB, 0x04, 1, 2, 3, 4, 0x90, 0x00}, nil
		default:
			return nil, fmt.Errorf("unexpected APDU %X", command)
		}
	}}
}

func countEFDIRSelects(commands [][]byte) int {
	count := 0
	for _, cmd := range commands {
		if bytes.Equal(cmd, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0x00, 0x00}) {
			count++
		}
	}
	return count
}

func TestAuthenticateAKACachesEFDIRWithinSessionGeneration(t *testing.T) {
	const cardID = "8944000000000000001"
	card := multiRecordEFDIRCard(cardID, 5)
	manager, err := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader-a": card}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(ctx, agentreader.Reader{
			Name: "reader-a", CardPresent: true, SessionGeneration: "session-cache-1", ATR: []byte{0x3B, 0x9F, 0x01},
		})
	}()
	waitForSession(t, manager, "session-cache-1")

	req := agentlink.AKARequest{
		OperationID: "aka-1", SessionGeneration: "session-cache-1", CardID: cardID,
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	}
	resp1 := manager.AuthenticateAKA(context.Background(), req)
	if resp1.Failure != nil || resp1.SW1 != 0x90 {
		t.Fatalf("first AuthenticateAKA failed: %+v", resp1)
	}

	card.mu.Lock()
	card.commands = nil
	card.mu.Unlock()

	req.OperationID = "aka-2"
	resp2 := manager.AuthenticateAKA(context.Background(), req)
	if resp2.Failure != nil || resp2.SW1 != 0x90 || !bytes.Equal(resp2.Body, []byte{0xDB, 0x04, 1, 2, 3, 4}) {
		t.Fatalf("second AuthenticateAKA failed: %+v", resp2)
	}

	card.mu.Lock()
	cmds := append([][]byte(nil), card.commands...)
	card.mu.Unlock()
	if len(cmds) != 2 || countEFDIRSelects(cmds) != 0 {
		t.Fatalf("expected 2 APDUs (SELECT AID + AUTHENTICATE) on cached AKA, got %d commands (efdir=%d)", len(cmds), countEFDIRSelects(cmds))
	}

	cancel()
	<-done
}

func TestAuthenticateAKAInvalidatesEFDIRCacheOnGenerationChange(t *testing.T) {
	const cardID = "8944000000000000001"
	card := multiRecordEFDIRCard(cardID, 3)
	manager, err := NewManager(fakeConnector{cards: map[string]*fakeCard{"reader-a": card}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- manager.Run(ctx1, agentreader.Reader{
			Name: "reader-a", CardPresent: true, SessionGeneration: "session-gen-1", ATR: []byte{0x3B, 0x9F, 0x01},
		})
	}()
	waitForSession(t, manager, "session-gen-1")
	resp := manager.AuthenticateAKA(context.Background(), agentlink.AKARequest{
		OperationID: "aka-gen1", SessionGeneration: "session-gen-1", CardID: cardID,
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	})
	if resp.Failure != nil {
		t.Fatalf("gen1 AKA failed: %+v", resp)
	}
	cancel1()
	<-done1

	card.mu.Lock()
	card.commands = nil
	card.mu.Unlock()

	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() {
		done2 <- manager.Run(ctx2, agentreader.Reader{
			Name: "reader-a", CardPresent: true, SessionGeneration: "session-gen-2", ATR: []byte{0x3B, 0x9F, 0x02},
		})
	}()
	waitForSession(t, manager, "session-gen-2")
	resp2 := manager.AuthenticateAKA(context.Background(), agentlink.AKARequest{
		OperationID: "aka-gen2", SessionGeneration: "session-gen-2", CardID: cardID,
		Application: agentlink.AKAApplicationUSIM, RAND: make([]byte, 16), AUTN: make([]byte, 16),
	})
	if resp2.Failure != nil {
		t.Fatalf("gen2 AKA failed: %+v", resp2)
	}
	card.mu.Lock()
	cmds := append([][]byte(nil), card.commands...)
	card.mu.Unlock()
	if countEFDIRSelects(cmds) == 0 {
		t.Fatal("expected EF.DIR re-read after SessionGeneration / ATR change")
	}
	cancel2()
	<-done2
}

func TestDirAIDCacheInvalidatesOnATRorICCIDChangeAndRefresh(t *testing.T) {
	var cache dirAIDCache
	atr1 := []byte{0x3B, 0x9F, 0x01}
	atr2 := []byte{0x3B, 0x9F, 0x02}
	cache.set("gen-1", atr1, "8944000000000000001", []string{usimAIDPrefix + "FFFFFFFF"})

	if got, ok := cache.get("gen-1", atr1, "8944000000000000001"); !ok || len(got) != 1 {
		t.Fatalf("expected cache hit, got=%v ok=%t", got, ok)
	}
	if _, ok := cache.get("gen-2", atr1, "8944000000000000001"); ok {
		t.Fatal("cache hit on mismatched generation")
	}
	if _, ok := cache.get("gen-1", atr2, "8944000000000000001"); ok {
		t.Fatal("cache hit on mismatched ATR")
	}
	if _, ok := cache.get("gen-1", atr1, "8944000000000000002"); ok {
		t.Fatal("cache hit on mismatched ICCID")
	}
	cache.invalidate()
	if _, ok := cache.get("gen-1", atr1, "8944000000000000001"); ok {
		t.Fatal("cache hit after explicit invalidation")
	}

	// Verify session.requestRefresh invalidates its EF.DIR cache.
	current := &session{
		generation: "gen-1", atr: atr1, cardID: "8944000000000000001", refresh: make(chan struct{}),
	}
	current.dirCache.set("gen-1", atr1, "8944000000000000001", []string{usimAIDPrefix + "FFFFFFFF"})
	current.requestRefresh()
	if _, ok := current.dirCache.get("gen-1", atr1, "8944000000000000001"); ok {
		t.Fatal("session.requestRefresh did not invalidate EF.DIR cache")
	}
}
