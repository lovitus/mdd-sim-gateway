package agentlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type stubHostedLineSource struct {
	mu     sync.Mutex
	report HostedLineReport
	has    bool
	wake   chan struct{}
	ackCh  chan HostedLineAck
}

func newStubHostedLineSource(report HostedLineReport) *stubHostedLineSource {
	return &stubHostedLineSource{
		report: report,
		has:    true,
		wake:   make(chan struct{}, 4),
		ackCh:  make(chan HostedLineAck, 8),
	}
}

func (s *stubHostedLineSource) HostedLineSnapshot(procGen string) (HostedLineReport, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.has {
		return HostedLineReport{}, false
	}
	r := s.report
	r.ProcessGeneration = procGen
	return r, true
}

func (s *stubHostedLineSource) HostedLineWake() <-chan struct{} { return s.wake }

func (s *stubHostedLineSource) HandleHostedLineAck(ack HostedLineAck) {
	select {
	case s.ackCh <- ack:
	default:
	}
}

type stubHostedTelephonyExec struct {
	fn func(context.Context, TelephonyRequest) TelephonyResponse
}

func (s stubHostedTelephonyExec) ExecuteTelephony(ctx context.Context, req TelephonyRequest) TelephonyResponse {
	return s.fn(ctx, req)
}

type stubHostedEventSource struct {
	mu      sync.Mutex
	pending []TelephonyEvent
	acked   map[string]string
	wake    chan struct{}
	ackCh   chan string
}

func newStubHostedEventSource(ev TelephonyEvent) *stubHostedEventSource {
	return &stubHostedEventSource{
		pending: []TelephonyEvent{ev},
		acked:   make(map[string]string),
		wake:    make(chan struct{}, 4),
		ackCh:   make(chan string, 4),
	}
}

func (s *stubHostedEventSource) PendingTelephonyEvents(_ time.Time, _ int) ([]TelephonyEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TelephonyEvent, len(s.pending))
	copy(out, s.pending)
	return out, nil
}

func (s *stubHostedEventSource) AckTelephonyEvent(originEventID, coreMessageID string) error {
	s.mu.Lock()
	s.acked[originEventID] = coreMessageID
	filtered := s.pending[:0]
	for _, ev := range s.pending {
		if ev.OriginEventID != originEventID {
			filtered = append(filtered, ev)
		}
	}
	s.pending = filtered
	s.mu.Unlock()
	select {
	case s.ackCh <- originEventID + ":" + coreMessageID:
	default:
	}
	return nil
}

func (s *stubHostedEventSource) RejectTelephonyEvent(originEventID, code string) error {
	return s.AckTelephonyEvent(originEventID, "rejected:"+code)
}

func (s *stubHostedEventSource) TelephonyEventWake() <-chan struct{} { return s.wake }

type stubTelephonyEventSink struct {
	fn func(context.Context, AgentEventContext, TelephonyEvent) TelephonyEventDisposition
}

func (s stubTelephonyEventSink) AcceptTelephonyEvent(ctx context.Context, agent AgentEventContext, event TelephonyEvent) TelephonyEventDisposition {
	return s.fn(ctx, agent, event)
}

func TestTelephonyResponseValidateForStrictFencing(t *testing.T) {
	cardID := "1234567890123456789"
	fence := TelephonyExecutionFence{
		AgentID:                   "agent-win-1",
		ProcessGeneration:         "proc-1",
		RuntimeID:                 "rt-uuid-1",
		RuntimeGeneration:         "rtgen-1",
		ReaderOwnershipGeneration: 2,
		SIMSessionGeneration:      4,
		CardID:                    cardID,
		PublicationRevision:       7,
	}
	req := TelephonyRequest{
		SchemaVersion: SchemaVersion,
		OperationID:   "op-sms-1",
		Action:        TelephonySendSMS,
		LineID:        "hosted-" + cardID,
		CardID:        cardID,
		Fence:         fence,
		PrincipalID:   "owner",
		MessageID:     "msg-1",
		Recipient:     "+10005550101",
		Body:          "hello hosted",
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("req.Validate() = %v", err)
	}
	good := TelephonyResponse{
		SchemaVersion: SchemaVersion,
		RequestID:     "req-1",
		OperationID:   req.OperationID,
		Action:        req.Action,
		LineID:        req.LineID,
		CardID:        req.CardID,
		Fence:         req.Fence,
		Accepted:      true,
		SMSResult: &telephony.SMSResult{
			OperationID:    telephony.OperationID(req.OperationID),
			MessageID:      telephony.MessageID(req.MessageID),
			PartsSubmitted: 1,
			PartsTotal:     1,
			DeliveryState:  telephony.SMSDeliverySubmitted,
		},
	}
	if err := good.ValidateFor("req-1", req); err != nil {
		t.Fatalf("good.ValidateFor() = %v", err)
	}

	// Any mismatch in request_id, operation_id, line_id, card_id, or execution fence MUST fail.
	badReqID := good
	badReqID.RequestID = "req-other"
	if err := badReqID.ValidateFor("req-1", req); err == nil {
		t.Fatal("mismatched request_id passed ValidateFor")
	}

	badOp := good
	badOp.OperationID = "op-other"
	if err := badOp.ValidateFor("req-1", req); err == nil {
		t.Fatal("mismatched operation_id passed ValidateFor")
	}

	badFence := good
	badFence.Fence.SIMSessionGeneration = 99
	if err := badFence.ValidateFor("req-1", req); err == nil {
		t.Fatal("mismatched SIMSessionGeneration passed ValidateFor")
	}

	badRev := good
	badRev.Fence.PublicationRevision = 8
	if err := badRev.ValidateFor("req-1", req); err == nil {
		t.Fatal("mismatched PublicationRevision passed ValidateFor")
	}
}

type denyAKAAuthenticator struct{}

func (denyAKAAuthenticator) AuthenticateAKA(_ context.Context, req AKARequest) AKAResponse {
	return AKAResponse{
		OperationID:       req.OperationID,
		SessionGeneration: req.SessionGeneration,
		Failure:           &RemoteError{Kind: "rejected", Code: "host_only"},
	}
}

func TestHostedTelephonyHeaderNegotiationAndEndToEndFlow(t *testing.T) {
	token := strings.Repeat("a", 32)
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID

	var clockUnix atomic.Int64
	baseTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clockUnix.Store(baseTime.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, clockUnix.Load()).UTC() }

	srv, err := NewServer(TokenResolverFunc(func(_ context.Context, agentID string) (string, error) {
		if agentID == "agent-win-1" || agentID == "agent-legacy" {
			return token, nil
		}
		return "", errors.New("unknown")
	}))
	if err != nil {
		t.Fatalf("NewServer() = %v", err)
	}
	if DefaultHostedLineTTL != 45*time.Second {
		t.Fatalf("DefaultHostedLineTTL = %v, want 45s", DefaultHostedLineTTL)
	}
	srv.SetClockForTesting(nowFn, 15*time.Second)

	var sinkCount atomic.Int32
	srv.SetTelephonyEventSink(stubTelephonyEventSink{
		fn: func(_ context.Context, agent AgentEventContext, ev TelephonyEvent) TelephonyEventDisposition {
			sinkCount.Add(1)
			return TelephonyEventDisposition{
				Accepted:      true,
				CoreMessageID: "core-" + ev.OriginEventID,
			}
		},
	})

	ts := httptest.NewServer(srv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/ws"

	// 1. Legacy Agent without hosted-telephony-v1 connects cleanly with unchanged Hello JSON.
	legacyCtx, cancelLegacy := context.WithCancel(context.Background())
	defer cancelLegacy()
	legacyReady := make(chan struct{}, 1)
	legacyDone := make(chan error, 1)
	go func() {
		legacyDone <- (Client{
			URL:              wsURL,
			Token:            token,
			Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-legacy", ProcessGeneration: "proc-legacy-1"},
			Authenticator:    denyAKAAuthenticator{},
			OperationTimeout: 5 * time.Second,
			Connected:        func() { legacyReady <- struct{}{} },
		}).Run(legacyCtx)
	}()
	select {
	case <-legacyReady:
	case <-time.After(5 * time.Second):
		t.Fatal("legacy agent failed to connect")
	}

	// 2. Hosted Agent negotiates hosted-telephony-v1 via HTTP header, reports hosted line, handles SendSMS, and flushes TelephonyEvent.
	fence := TelephonyExecutionFence{
		AgentID:                   "agent-win-1",
		ProcessGeneration:         "proc-win-1",
		RuntimeID:                 "rt-win-uuid-1",
		RuntimeGeneration:         "rtgen-1",
		ReaderOwnershipGeneration: 3,
		SIMSessionGeneration:      5,
		CardID:                    cardID,
		PublicationRevision:       1,
	}
	lineSrc := newStubHostedLineSource(HostedLineReport{
		SchemaVersion:       SchemaVersion,
		PublicationRevision: 1,
		Lines: []HostedLineFact{{
			LineID:                    lineID,
			CardID:                    cardID,
			ProviderKind:              string(telephony.ProviderWindowsLocalVoWiFi),
			RuntimeID:                 fence.RuntimeID,
			RuntimeGeneration:         fence.RuntimeGeneration,
			ReaderOwnershipGeneration: fence.ReaderOwnershipGeneration,
			SIMSessionGeneration:      fence.SIMSessionGeneration,
			PublicationRevision:       1,
			DisplayName:               "Desk SIM",
			MSISDN:                    "+10005550101",
			HostLabel:                 "Win-Desk",
			PresenceState:             "ready",
			SMSReady:                  true,
		}},
	})
	eventSrc := newStubHostedEventSource(TelephonyEvent{
		SchemaVersion: SchemaVersion,
		OriginEventID: "evt-inbound-1",
		Kind:          TelephonyEventSMSReceived,
		LineID:        lineID,
		CardID:        cardID,
		ProviderKind:  string(telephony.ProviderWindowsLocalVoWiFi),
		Fence:         fence,
		ObservedAt:    baseTime,
		Sender:        "+10005550199",
		Body:          "OTP 123456",
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- (Client{
			URL:               wsURL,
			Token:             token,
			Hello:             Hello{SchemaVersion: SchemaVersion, AgentID: "agent-win-1", ProcessGeneration: "proc-win-1"},
			Authenticator:     denyAKAAuthenticator{},
			OperationTimeout:  5 * time.Second,
			HostedLines:       lineSrc,
			HostedEvents:      eventSrc,
			HostedReportEvery: time.Hour,
			HostedTelephony: stubHostedTelephonyExec{
				fn: func(_ context.Context, req TelephonyRequest) TelephonyResponse {
					return TelephonyResponse{
						SchemaVersion: SchemaVersion,
						OperationID:   req.OperationID,
						Action:        req.Action,
						LineID:        req.LineID,
						CardID:        req.CardID,
						Fence:         req.Fence,
						Accepted:      true,
						SMSResult: &telephony.SMSResult{
							OperationID:    telephony.OperationID(req.OperationID),
							MessageID:      telephony.MessageID(req.MessageID),
							PartsSubmitted: 1,
							PartsTotal:     1,
							DeliveryState:  telephony.SMSDeliverySubmitted,
						},
					}
				},
			},
		}).Run(ctx)
	}()

	// Wait for hosted_line_ack and telephony_event_ack.
	select {
	case ack := <-lineSrc.ackCh:
		if !ack.Accepted || ack.TTLSeconds != 15 || len(ack.Lines) != 1 || ack.Lines[0].PresenceState != "ready" {
			t.Fatalf("unexpected hosted_line_ack: %+v", ack)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hosted_line_ack")
	}

	select {
	case acked := <-eventSrc.ackCh:
		if acked != "evt-inbound-1:core-evt-inbound-1" {
			t.Fatalf("unexpected telephony_event_ack = %q", acked)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for telephony_event_ack")
	}

	// Verify sole host_only card fails closed on ResolveCardRoute (ErrHostOnly) AND BrokerAPI returns 403 host_only!
	if _, err := srv.ResolveCardRoute(cardID); !errors.Is(err, ErrHostOnly) {
		t.Fatalf("ResolveCardRoute(host_only) err = %v, want ErrHostOnly", err)
	}
	brokerAPI, err := NewBrokerAPI(srv, token, 5*time.Second)
	if err != nil {
		t.Fatalf("NewBrokerAPI() = %v", err)
	}
	akaPayload, _ := json.Marshal(BrokerRequest{
		AKA: AKAChallenge{
			OperationID: "op-aka-1",
			CardID:      cardID,
			Application: AKAApplicationUSIM,
			RAND:        bytes.Repeat([]byte{1}, 16),
			AUTN:        bytes.Repeat([]byte{2}, 16),
		},
	})
	akaReq := httptest.NewRequest(http.MethodPost, "/v1/agent/aka", bytes.NewReader(akaPayload))
	akaReq.RemoteAddr = "127.0.0.1:12345"
	akaReq.Header.Set("Authorization", "Bearer "+token)
	akaRec := httptest.NewRecorder()
	brokerAPI.ServeHTTP(akaRec, akaReq)
	if akaRec.Code != http.StatusForbidden || !strings.Contains(akaRec.Body.String(), `"host_only"`) {
		t.Fatalf("BrokerAPI on host_only card = %d %s, want 403 host_only", akaRec.Code, akaRec.Body.String())
	}

	// Execute fenced SendSMS over hosted-telephony-v1.
	resolved, err := srv.ResolveHostedLine(lineID, cardID)
	if err != nil || !resolved.SMSReady || resolved.Fence != fence {
		t.Fatalf("ResolveHostedLine() = (%+v, %v)", resolved, err)
	}
	resp, err := srv.ExecuteHostedTelephony(context.Background(), resolved.AgentID, resolved.ProcessGeneration, TelephonyRequest{
		SchemaVersion: SchemaVersion,
		OperationID:   "op-send-1",
		Action:        TelephonySendSMS,
		LineID:        lineID,
		CardID:        cardID,
		Fence:         resolved.Fence,
		PrincipalID:   "owner",
		MessageID:     "msg-out-1",
		Recipient:     "+10005550199",
		Body:          "reply",
	})
	if err != nil || !resp.Accepted || resp.SMSResult == nil || resp.SMSResult.PartsSubmitted != 1 {
		t.Fatalf("ExecuteHostedTelephony(send_sms) = (%+v, %v)", resp, err)
	}

	// Server-measured 15 s TTL expiry withdraws live hosted claim without trusting Agent clock!
	clockUnix.Store(baseTime.Add(16 * time.Second).UnixNano())
	if _, err := srv.ResolveHostedLine(lineID, cardID); !errors.Is(err, ErrAgentOffline) {
		t.Fatalf("ResolveHostedLine after 16s TTL expiry = %v, want ErrAgentOffline", err)
	}

	cancel()
	cancelLegacy()
	<-done
	<-legacyDone
}

func TestUnifiedCrossTransportICCIDConflictQuarantine(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID

	makeServerWithHosted := func() *Server {
		srv, err := NewServer(TokenResolverFunc(func(_ context.Context, _ string) (string, error) { return "", nil }))
		if err != nil {
			t.Fatalf("NewServer() = %v", err)
		}
		srv.SetClockForTesting(func() time.Time { return base }, 15*time.Second)
		srv.agents["agent-hosted-1"] = &serverConnection{
			hello: Hello{SchemaVersion: SchemaVersion, AgentID: "agent-hosted-1", ProcessGeneration: "proc-1"},
			hostedLines: map[string]storedHostedLine{
				"rt-1": {
					fact: HostedLineFact{
						LineID: lineID, CardID: cardID, ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
						RuntimeID: "rt-1", RuntimeGeneration: "rg-1", PublicationRevision: 1,
						PresenceState: "ready", SMSReady: true,
					},
					reportedAt: base,
					expiresAt:  base.Add(15 * time.Second),
				},
			},
		}
		return srv
	}

	t.Run("hosted_vs_hosted_two_agents", func(t *testing.T) {
		srv := makeServerWithHosted()
		srv.agents["agent-hosted-2"] = &serverConnection{
			hello: Hello{SchemaVersion: SchemaVersion, AgentID: "agent-hosted-2", ProcessGeneration: "proc-2"},
			hostedLines: map[string]storedHostedLine{
				"rt-2": {
					fact: HostedLineFact{
						LineID: lineID, CardID: cardID, ProviderKind: string(telephony.ProviderAndroidLocalVoWiFi),
						RuntimeID: "rt-2", RuntimeGeneration: "rg-2", PublicationRevision: 1,
						PresenceState: "ready", SMSReady: true,
					},
					reportedAt: base,
					expiresAt:  base.Add(15 * time.Second),
				},
			},
		}
		if _, err := srv.ResolveHostedLine(lineID, cardID); !errors.Is(err, ErrCardAmbiguous) {
			t.Fatalf("hosted<->hosted ResolveHostedLine err = %v, want ErrCardAmbiguous", err)
		}
		if _, err := srv.ResolveCardRoute(cardID); !errors.Is(err, ErrCardAmbiguous) {
			t.Fatalf("hosted<->hosted ResolveCardRoute err = %v, want ErrCardAmbiguous", err)
		}
	})

	t.Run("hosted_vs_shared_reader", func(t *testing.T) {
		srv := makeServerWithHosted()
		srv.agents["agent-shared"] = &serverConnection{
			hello: Hello{SchemaVersion: SchemaVersion, AgentID: "agent-shared", ProcessGeneration: "proc-s"},
			topology: &TopologySnapshot{
				ReaderCondition: ReaderReady,
				Readers: []ReaderFact{{
					ReaderName: "USB CCID 0", CardPresent: true, IdentityState: CardIdentified,
					CardID: cardID, SessionGeneration: "sess-1",
				}},
			},
		}
		if _, err := srv.ResolveHostedLine(lineID, cardID); !errors.Is(err, ErrCardAmbiguous) {
			t.Fatalf("hosted<->reader ResolveHostedLine err = %v, want ErrCardAmbiguous", err)
		}
		if _, err := srv.ResolveCardRoute(cardID); !errors.Is(err, ErrCardAmbiguous) {
			t.Fatalf("hosted<->reader ResolveCardRoute err = %v, want ErrCardAmbiguous", err)
		}
	})

	t.Run("hosted_vs_non_sms_modem_exact_equipment", func(t *testing.T) {
		srv := makeServerWithHosted()
		srv.agents["agent-modem"] = &serverConnection{
			hello:        Hello{SchemaVersion: SchemaVersion, AgentID: "agent-modem", ProcessGeneration: "proc-m"},
			capabilities: []string{modemSMSSessionFeature},
			topology: &TopologySnapshot{
				ModemCondition: ModemReady,
				Modems: []ModemFact{{
					AttachmentID: "att-1", EquipmentID: "000000000000001", Condition: "ready",
					AT:  ModemATControlFact{State: "ready", SMS: false, SIMAPDU: false, CallSignalling: true},
					SIM: ModemSIMFact{State: "ready", ICCID: cardID, SessionGeneration: "msess-1"},
				}},
			},
		}
		if _, err := srv.ResolveHostedLine(lineID, cardID); !errors.Is(err, ErrCardAmbiguous) {
			t.Fatalf("hosted<->modem ResolveHostedLine err = %v, want ErrCardAmbiguous", err)
		}
		if _, err := srv.ResolveModemTargetForAction("000000000000001", cardID, ModemCallDial); !errors.Is(err, ErrModemAmbiguous) {
			t.Fatalf("hosted<->modem exact-equipment ResolveModemTargetForAction err = %v, want ErrModemAmbiguous", err)
		}
		if _, err := srv.ResolveModemDataTarget("000000000000001", cardID); !errors.Is(err, ErrModemAmbiguous) {
			t.Fatalf("hosted<->modem ResolveModemDataTarget err = %v, want ErrModemAmbiguous", err)
		}
	})

	t.Run("hosted_vs_raw_usb_capture", func(t *testing.T) {
		srv := makeServerWithHosted()
		srv.agents["agent-raw"] = &serverConnection{
			hello: Hello{SchemaVersion: SchemaVersion, AgentID: "agent-raw", ProcessGeneration: "proc-r"},
			topology: &TopologySnapshot{
				RawUSBRecoveries: []RawUSBRecoveryFact{{
					State: "capture_reserved", EquipmentID: "000000000000002", CardID: cardID,
				}},
			},
		}
		if _, err := srv.ResolveHostedLine(lineID, cardID); !errors.Is(err, ErrCardAmbiguous) {
			t.Fatalf("hosted<->rawUSB ResolveHostedLine err = %v, want ErrCardAmbiguous", err)
		}
	})
}

func TestPhase2HostedVoiceValidationAndRenewLeasePriority(t *testing.T) {
	token := strings.Repeat("b", 32)
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID
	baseTime := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)

	fence := TelephonyExecutionFence{
		AgentID:                   "agent-voice-1",
		ProcessGeneration:         "proc-v1",
		RuntimeID:                 "rt-v1",
		RuntimeGeneration:         "rg-v1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      2,
		CardID:                    cardID,
		PublicationRevision:       1,
	}

	// 16 kHz audio_format MUST be rejected on Core WSS prepare_media.
	f16 := telephony.PCM16kMono20ms()
	badPrep := TelephonyRequest{
		SchemaVersion:   SchemaVersion,
		OperationID:     "op-prep-16k",
		Action:          TelephonyPrepareMedia,
		LineID:          lineID,
		CardID:          cardID,
		Fence:           fence,
		MediaSessionID:  "ms-1",
		MediaToken:      strings.Repeat("t", 32),
		CanaryChallenge: "ch-1",
		AudioFormat:     &f16,
	}
	if err := badPrep.Validate(); err == nil {
		t.Fatal("prepare_media accepted 16 kHz audio_format; want strict 8 kHz PCM8kMono20ms rejection")
	}

	// Valid 8 kHz prepare_media passes.
	f8 := telephony.PCM8kMono20ms()
	goodPrep := badPrep
	goodPrep.AudioFormat = &f8
	if err := goodPrep.Validate(); err != nil {
		t.Fatalf("goodPrep.Validate() = %v", err)
	}

	// Valid incoming_call & call_state_changed events pass validation.
	inEv := TelephonyEvent{
		SchemaVersion:   SchemaVersion,
		OriginEventID:   "evt-in-call-1",
		Kind:            TelephonyEventIncomingCall,
		LineID:          lineID,
		CardID:          cardID,
		ProviderKind:    string(telephony.ProviderWindowsLocalVoWiFi),
		Fence:           fence,
		ObservedAt:      baseTime,
		CallID:          "call-in-1",
		IncomingEventID: "inc-1",
		Caller:          "+10005550199",
		CallState:       "ringing_in",
	}
	if err := inEv.Validate(); err != nil {
		t.Fatalf("inEv.Validate() = %v", err)
	}
	stateEv := TelephonyEvent{
		SchemaVersion:  SchemaVersion,
		OriginEventID:  "evt-state-1",
		Kind:           TelephonyEventCallStateChanged,
		LineID:         lineID,
		CardID:         cardID,
		ProviderKind:   string(telephony.ProviderWindowsLocalVoWiFi),
		Fence:          fence,
		ObservedAt:     baseTime.Add(time.Second),
		CallID:         "call-in-1",
		CallState:      "ended_reconciled",
		DiagnosticCode: "termination_reconciled_idle",
		Reconciled:     true,
	}
	if err := stateEv.Validate(); err != nil {
		t.Fatalf("stateEv.Validate() = %v", err)
	}

	// End-to-end test: saturate all 16 general slots with slow send_sms requests,
	// and verify TelephonyRenewLease STILL completes immediately on its dedicated
	// priority pool, plus verify ConnectionEpoch and SetOnAgentDisconnect.
	srv, err := NewServer(TokenResolverFunc(func(_ context.Context, agentID string) (string, error) {
		if agentID == "agent-voice-1" {
			return token, nil
		}
		return "", errors.New("unknown")
	}))
	if err != nil {
		t.Fatalf("NewServer() = %v", err)
	}
	disconnectCh := make(chan struct {
		agentID string
		procGen string
		epoch   uint64
	}, 2)
	srv.SetOnAgentDisconnect(func(agentID, procGen string, epoch uint64) {
		disconnectCh <- struct {
			agentID string
			procGen string
			epoch   uint64
		}{agentID, procGen, epoch}
	})

	ts := httptest.NewServer(srv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/ws"

	releaseSlow := make(chan struct{})
	var slowInFlight atomic.Int32
	allSlowEntered := make(chan struct{})

	lineSrc := newStubHostedLineSource(HostedLineReport{
		SchemaVersion:       SchemaVersion,
		PublicationRevision: 1,
		Lines: []HostedLineFact{{
			LineID:                    lineID,
			CardID:                    cardID,
			ProviderKind:              string(telephony.ProviderWindowsLocalVoWiFi),
			RuntimeID:                 fence.RuntimeID,
			RuntimeGeneration:         fence.RuntimeGeneration,
			ReaderOwnershipGeneration: fence.ReaderOwnershipGeneration,
			SIMSessionGeneration:      fence.SIMSessionGeneration,
			PublicationRevision:       1,
			PresenceState:             "ready",
			SMSReady:                  true,
			VoiceReady:                true,
		}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- (Client{
			URL:               wsURL,
			Token:             token,
			Hello:             Hello{SchemaVersion: SchemaVersion, AgentID: "agent-voice-1", ProcessGeneration: "proc-v1"},
			Authenticator:     denyAKAAuthenticator{},
			OperationTimeout:  5 * time.Second,
			HostedLines:       lineSrc,
			HostedReportEvery: time.Hour,
			HostedTelephony: stubHostedTelephonyExec{
				fn: func(execCtx context.Context, req TelephonyRequest) TelephonyResponse {
					if req.Action == TelephonySendSMS {
						if slowInFlight.Add(1) == maximumConcurrentRequests {
							close(allSlowEntered)
						}
						select {
						case <-releaseSlow:
						case <-execCtx.Done():
						}
						return TelephonyResponse{
							SchemaVersion: SchemaVersion,
							OperationID:   req.OperationID,
							Action:        req.Action,
							LineID:        req.LineID,
							CardID:        req.CardID,
							Fence:         req.Fence,
							Accepted:      true,
						}
					}
					if req.Action == TelephonyRenewLease {
						exp := baseTime.Add(15 * time.Second)
						return TelephonyResponse{
							SchemaVersion:  SchemaVersion,
							OperationID:    req.OperationID,
							Action:         req.Action,
							LineID:         req.LineID,
							CardID:         req.CardID,
							Fence:          req.Fence,
							Accepted:       true,
							CallID:         req.CallID,
							RenewalSeq:     req.RenewalSeq,
							LeaseExpiresAt: &exp,
						}
					}
					return TelephonyResponse{
						SchemaVersion: SchemaVersion,
						OperationID:   req.OperationID,
						Action:        req.Action,
						LineID:        req.LineID,
						CardID:        req.CardID,
						Fence:         req.Fence,
						Failure:       &RemoteError{Kind: "rejected", Code: "unexpected_action"},
					}
				},
			},
		}).Run(ctx)
	}()

	select {
	case <-lineSrc.ackCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hosted line ack")
	}

	resolved, err := srv.ResolveHostedLine(lineID, cardID)
	if err != nil || resolved.ConnectionEpoch == 0 || !resolved.VoiceReady {
		t.Fatalf("ResolveHostedLine = (%+v, %v), want ConnectionEpoch>0 and VoiceReady=true", resolved, err)
	}

	// Fill all 16 general slots with slow send_sms calls.
	var wg sync.WaitGroup
	for i := 0; i < maximumConcurrentRequests; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = srv.ExecuteHostedTelephony(context.Background(), "agent-voice-1", "proc-v1", TelephonyRequest{
				SchemaVersion: SchemaVersion,
				OperationID:   "op-slow-" + string(rune('a'+idx)),
				Action:        TelephonySendSMS,
				LineID:        lineID,
				CardID:        cardID,
				Fence:         fence,
				MessageID:     "msg-slow-" + string(rune('a'+idx)),
				Recipient:     "+10005550101",
				Body:          "slow",
			})
		}(i)
	}
	select {
	case <-allSlowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("slow operations did not saturate all 16 general slots")
	}

	// While all 16 general slots are blocked, renew_lease MUST succeed immediately!
	renewCtx, cancelRenew := context.WithTimeout(context.Background(), 2*time.Second)
	renewResp, err := srv.ExecuteHostedTelephony(renewCtx, "agent-voice-1", "proc-v1", TelephonyRequest{
		SchemaVersion:   SchemaVersion,
		OperationID:     "op-renew-1",
		Action:          TelephonyRenewLease,
		LineID:          lineID,
		CardID:          cardID,
		Fence:           fence,
		CallID:          "call-active-1",
		RenewalSeq:      2,
		LeaseTTLSeconds: 15,
	})
	cancelRenew()
	if err != nil || !renewResp.Accepted || renewResp.RenewalSeq != 2 {
		t.Fatalf("renew_lease starved under saturated general slots: resp=%+v err=%v", renewResp, err)
	}

	close(releaseSlow)
	wg.Wait()
	cancel()
	<-done

	select {
	case dc := <-disconnectCh:
		if dc.agentID != "agent-voice-1" || dc.procGen != "proc-v1" || dc.epoch != resolved.ConnectionEpoch {
			t.Fatalf("disconnect callback = %+v, want epoch=%d", dc, resolved.ConnectionEpoch)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SetOnAgentDisconnect callback")
	}
}
