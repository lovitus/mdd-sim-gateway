package main

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	clientcall "github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/call"
	clientmsg "github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/messaging"
	clientvowifi "github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/vowifi"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	return b
}

func TestClientCoreVoWiFiReduceShadowTraceParity(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cfg := clientvowifi.Config{
		Profile: clientvowifi.ProfileAndroid,
		Rekey:   clientvowifi.RekeyPolicy{ChildRekeyMinutes: 0, IKERekeyMinutes: 0},
	}
	goState := clientvowifi.NewState(cfg.Rekey)

	var jsonState clientCoreVoWiFiStateJSON
	jsonState.Status = "stopped"

	steps := []struct {
		name string
		at   time.Time
		ev   clientvowifi.Event
	}{
		{
			name: "enable_starts_attempt_preserving_disabled_rekey",
			at:   base,
			ev:   clientvowifi.Event{Kind: clientvowifi.EventEnableRequested},
		},
		{
			name: "transient_fail_uses_android_3s_backoff",
			at:   base.Add(1 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventAttemptFailed, AttemptID: 1, Failure: clientvowifi.FailureTransient, ErrorCode: "epdg_timeout"},
		},
		{
			name: "timer_fired_starts_attempt_2",
			at:   base.Add(5 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventTimerFired},
		},
		{
			name: "carrier_holdoff_60s_recorded",
			at:   base.Add(6 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventAttemptFailed, AttemptID: 2, Failure: clientvowifi.FailureCarrierHoldoff, ErrorCode: "sip_503", RetryAfter: 60 * time.Second},
		},
		{
			name: "manual_retry_preserves_carrier_holdoff",
			at:   base.Add(10 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventManualRetry},
		},
		{
			name: "timer_after_holdoff_starts_attempt_3",
			at:   base.Add(67 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventTimerFired},
		},
		{
			name: "usb_disconnect_triggers_android_15s_cooldown",
			at:   base.Add(68 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventAttemptFailed, AttemptID: 3, Failure: clientvowifi.FailureUSBDisconnected, ErrorCode: "usb_detached"},
		},
		{
			name: "timer_after_usb_cooldown_starts_attempt_4",
			at:   base.Add(84 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventTimerFired},
		},
		{
			name: "attempt_4_succeeds",
			at:   base.Add(85 * time.Second),
			ev:   clientvowifi.Event{Kind: clientvowifi.EventAttemptSucceeded, AttemptID: 4},
		},
	}

	for _, step := range steps {
		var goDir clientvowifi.Directive
		goState, goDir = clientvowifi.Reduce(cfg, goState, step.ev, step.at)

		rawReq := mustJSON(t, clientCoreVoWiFiReduceRequest{
			Profile: "android",
			NowMs:   step.at.UnixMilli(),
			Rekey:   clientCoreVoWiFiRekeyJSON{ChildRekeyMinutes: 0, IKERekeyMinutes: 0},
			State:   jsonState,
			Event: clientCoreVoWiFiEventJSON{
				Kind:         string(step.ev.Kind),
				AttemptID:    step.ev.AttemptID,
				Failure:      string(step.ev.Failure),
				ErrorCode:    step.ev.ErrorCode,
				RetryAfterMs: step.ev.RetryAfter.Milliseconds(),
			},
		})
		res := ClientCoreVoWiFiReduce(rawReq)
		if ok, _ := res["ok"].(bool); !ok {
			t.Fatalf("%s: bridge returned error: %+v", step.name, res)
		}
		var parsed struct {
			OK        bool                          `json:"ok"`
			State     clientCoreVoWiFiStateJSON     `json:"state"`
			Directive clientCoreVoWiFiDirectiveJSON `json:"directive"`
		}
		if err := json.Unmarshal(mustJSON(t, res), &parsed); err != nil {
			t.Fatalf("%s: unmarshal bridge output: %v", step.name, err)
		}
		jsonState = parsed.State

		if parsed.Directive.Action != string(goDir.Action) || parsed.Directive.AttemptID != goDir.AttemptID ||
			parsed.Directive.WakeAtMs != timeToMs(goDir.WakeAt) || parsed.State.Status != string(goState.Status) {
			t.Fatalf("%s: shadow-trace divergence:\n  bridge dir=%+v state=%+v\n  go     dir=%+v state=%+v",
				step.name, parsed.Directive, parsed.State, goDir, goState)
		}
		if parsed.State.Rekey.ChildRekeyMinutes != 0 || parsed.State.Rekey.IKERekeyMinutes != 0 {
			t.Fatalf("%s: disabled rekey policy overwritten: %+v", step.name, parsed.State.Rekey)
		}
	}
}

func TestClientCoreCallReduceShadowTraceParityWatchdogAndQuarantine(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 10, 0, 0, time.UTC)
	guard := callsafety.NewHostLeaseGuard()
	reconciler := callsafety.NewQuarantineReconciler()
	goState := clientcall.NewLeaseState("hosted-8944110000000002420", "android-2b", "proc-2b", "rt-2b", "gen-2b")
	jsonState := clientCoreCallStateJSON{
		LineID:            "hosted-8944110000000002420",
		AgentID:           "android-2b",
		ProcessGeneration: "proc-2b",
		RuntimeID:         "rt-2b",
		RuntimeGeneration: "gen-2b",
	}

	runStep := func(name string, at time.Time, ev clientcall.Event) clientCoreCallDirectiveJSON {
		t.Helper()
		var goDir clientcall.Directive
		goState, goDir = clientcall.Reduce(guard, reconciler, goState, ev, at)

		rawReq := mustJSON(t, clientCoreCallReduceRequest{
			NowMs: at.UnixMilli(),
			State: jsonState,
			Event: clientCoreCallEventJSON{
				Kind:            string(ev.Kind),
				CallID:          ev.CallID,
				OperationID:     ev.OperationID,
				MediaSessionID:  ev.MediaSessionID,
				IncomingEventID: ev.IncomingEventID,
				OwnerScope:      string(ev.OwnerScope),
				RenewalSeq:      ev.RenewalSeq,
				ProbeStatus:     string(ev.ProbeStatus),
				ResetIdleProven: ev.ResetIdleProven,
			},
		})
		res := ClientCoreCallReduce(rawReq)
		var parsed struct {
			OK        bool                        `json:"ok"`
			LineReady bool                        `json:"line_ready"`
			State     clientCoreCallStateJSON     `json:"state"`
			Directive clientCoreCallDirectiveJSON `json:"directive"`
		}
		if err := json.Unmarshal(mustJSON(t, res), &parsed); err != nil || !parsed.OK {
			t.Fatalf("%s: bridge failed: %+v err=%v", name, res, err)
		}
		jsonState = parsed.State
		if parsed.Directive.Action != string(goDir.Action) ||
			parsed.Directive.AnswerCode != string(goDir.AnswerCode) ||
			parsed.Directive.LineStatus != string(goDir.LineStatus) ||
			parsed.LineReady != goState.LineReady() {
			t.Fatalf("%s: shadow-trace divergence:\n  bridge dir=%+v ready=%v\n  go     dir=%+v ready=%v",
				name, parsed.Directive, parsed.LineReady, goDir, goState.LineReady())
		}
		return parsed.Directive
	}

	// 1. Outbound remote_core dial -> 40s ring kept alive by renewals -> call_connected -> 15s expiry triggers physical hangup!
	dir := runStep("outbound_admit", base, clientcall.Event{
		Kind: clientcall.EventOutboundAdmit, CallID: "call-1", OperationID: "op-1", MediaSessionID: "ms-1",
		OwnerScope: callsafety.OwnerScopeRemoteCore,
	})
	if !dir.Admitted {
		t.Fatalf("expected outbound admitted, got %+v", dir)
	}
	for seq := uint64(2); seq <= 8; seq++ {
		at := base.Add(time.Duration(seq-1) * 5 * time.Second)
		runStep("renew_ring", at, clientcall.Event{Kind: clientcall.EventLeaseRenewed, CallID: "call-1", RenewalSeq: seq})
		tickDir := runStep("tick_ring", at, clientcall.Event{Kind: clientcall.EventTick})
		if tickDir.Action != string(callsafety.ActionNone) {
			t.Fatalf("40s ring with live renewals must NOT false-hangup: %+v", tickDir)
		}
	}
	// TransitionToActive at T+35s; stop renewals -> T+51s (>= 15s after T+35s) MUST trigger physical_carrier_hangup!
	runStep("call_connected", base.Add(35*time.Second), clientcall.Event{Kind: clientcall.EventCallConnected, CallID: "call-1"})
	hangDir := runStep("lease_expired_hangup", base.Add(51*time.Second), clientcall.Event{Kind: clientcall.EventTick})
	if hangDir.Action != string(callsafety.ActionPhysicalCarrierHangup) {
		t.Fatalf("expected physical_carrier_hangup on 15s lease expiry, got %+v", hangDir)
	}

	// 2. Teardown uncertain -> 3s probe / 45s hard ceiling scoped handle reset -> ended_reconciled Ready!
	qDir := runStep("teardown_uncertain", base.Add(52*time.Second), clientcall.Event{Kind: clientcall.EventTeardownUncertain, CallID: "call-1"})
	if qDir.Action != string(callsafety.ActionProbeCarrierIdle) {
		t.Fatalf("expected probe_carrier_idle on entering quarantine, got %+v", qDir)
	}
	runStep("probe_indeterminate", base.Add(55*time.Second), clientcall.Event{Kind: clientcall.EventCarrierProbeObserved, ProbeStatus: callsafety.CarrierProbeIndeterminate})
	resetDir := runStep("hard_ceiling_45s", base.Add(97*time.Second), clientcall.Event{Kind: clientcall.EventTick})
	if resetDir.Action != string(callsafety.ActionResetCallHandle) || !resetDir.ScopedHandleOnly {
		t.Fatalf("expected scoped reset_call_handle at 45s ceiling, got %+v", resetDir)
	}
	finalDir := runStep("reset_idle_proven", base.Add(98*time.Second), clientcall.Event{Kind: clientcall.EventHandleResetObserved, ResetIdleProven: true})
	if finalDir.LineStatus != string(callsafety.Ready) || finalDir.DiagnosticCode != callsafety.DiagnosticTerminationReconciledByReset {
		t.Fatalf("expected Ready + termination_reconciled_by_reset, got %+v", finalDir)
	}

	// 3. Incoming local-user-wins race -> remote answer returns answered_elsewhere AND remote hangup cannot kill local call!
	runStep("incoming_ring", base.Add(100*time.Second), clientcall.Event{Kind: clientcall.EventIncomingRinging, CallID: "inc-2", IncomingEventID: "iev-2"})
	localAns := runStep("local_answer", base.Add(101*time.Second), clientcall.Event{Kind: clientcall.EventAnswerRequested, CallID: "inc-2", IncomingEventID: "iev-2", OwnerScope: callsafety.OwnerScopeLocalUser})
	if !localAns.Admitted || localAns.AnswerCode != string(telephony.AnswerOutcomeAccepted) {
		t.Fatalf("expected local answer accepted, got %+v", localAns)
	}
	remoteAns := runStep("remote_answer_loses", base.Add(101*time.Second+50*time.Millisecond), clientcall.Event{Kind: clientcall.EventAnswerRequested, CallID: "inc-2", IncomingEventID: "iev-2", OwnerScope: callsafety.OwnerScopeRemoteCore})
	if remoteAns.Admitted || remoteAns.AnswerCode != string(telephony.AnswerOutcomeAnsweredElsewhere) {
		t.Fatalf("expected answered_elsewhere on local-user-wins race, got %+v", remoteAns)
	}
	remoteKill := runStep("remote_hangup_blocked_on_local_call", base.Add(102*time.Second), clientcall.Event{Kind: clientcall.EventHangupRequested, CallID: "inc-2", OwnerScope: callsafety.OwnerScopeRemoteCore})
	if remoteKill.Action != string(callsafety.ActionNone) {
		t.Fatalf("remote hangup must NEVER kill local_user call: %+v", remoteKill)
	}
}

func TestClientCoreMessagingOpParityAndConcurrentSafety(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 20, 0, 0, time.UTC)

	// 1. Prepare op-1 -> reconcile empty {} -> MUST remain dispatched_uncertain (NEVER proven_not_dispatched!).
	prep1 := ClientCoreMessagingOp(mustJSON(t, clientCoreMessagingRequest{
		Op: "prepare_dispatch", NowMs: base.UnixMilli(),
		OperationID: "op-sms-1", MessageID: "msg-sms-1",
		LineID: "hosted-8944110000000002420", CardID: "8944110000000002420",
		Recipient: "+10005550101", Body: "hello phase 2b",
	}))
	if ok, _ := prep1["ok"].(bool); !ok {
		t.Fatalf("prepare op-1 failed: %+v", prep1)
	}
	rec1 := prep1["intent"].(clientmsg.Intent)

	emptyRes := ClientCoreMessagingOp(mustJSON(t, clientCoreMessagingRequest{
		Op: "reconcile_raw_outcome", NowMs: base.Add(time.Second).UnixMilli(),
		Records: []clientmsg.Intent{rec1}, OperationID: "op-sms-1", RawOutcomeJSON: "{}",
	}))
	if ok, _ := emptyRes["ok"].(bool); !ok {
		t.Fatalf("reconcile empty failed: %+v", emptyRes)
	}
	rec1 = emptyRes["intent"].(clientmsg.Intent)
	if rec1.State != clientmsg.IntentDispatchedUncertain || !rec1.PossiblyDispatched {
		t.Fatalf("empty {} outcome MUST remain dispatched_uncertain, got %+v", rec1)
	}

	// 2. Second attempt op-2 without acknowledging op-1 MUST be blocked with outstanding_uncertain_ids=["op-sms-1"]!
	blocked := ClientCoreMessagingOp(mustJSON(t, clientCoreMessagingRequest{
		Op: "prepare_dispatch", NowMs: base.Add(2 * time.Second).UnixMilli(),
		Records: []clientmsg.Intent{rec1},
		OperationID: "op-sms-2", MessageID: "msg-sms-2",
		LineID: "hosted-8944110000000002420", CardID: "8944110000000002420",
		Recipient: "+10005550101", Body: "hello phase 2b",
	}))
	if ok, _ := blocked["ok"].(bool); ok || blocked["code"] != "uncertain_sms_duplicate_blocked" {
		t.Fatalf("expected uncertain_sms_duplicate_blocked, got %+v", blocked)
	}

	// 3. Explicit ack of op-1 allows op-2 -> full success with possibly_dispatched=true classifies as submitted!
	prep2 := ClientCoreMessagingOp(mustJSON(t, clientCoreMessagingRequest{
		Op: "prepare_dispatch", NowMs: base.Add(3 * time.Second).UnixMilli(),
		Records: []clientmsg.Intent{rec1}, ConfirmedUncertainIDs: []string{"op-sms-1"},
		OperationID: "op-sms-2", MessageID: "msg-sms-2",
		LineID: "hosted-8944110000000002420", CardID: "8944110000000002420",
		Recipient: "+10005550101", Body: "hello phase 2b",
	}))
	if ok, _ := prep2["ok"].(bool); !ok {
		t.Fatalf("expected acked prepare op-2 to succeed, got %+v", prep2)
	}
	rec2 := prep2["intent"].(clientmsg.Intent)
	okRes := ClientCoreMessagingOp(mustJSON(t, clientCoreMessagingRequest{
		Op: "reconcile_raw_outcome", NowMs: base.Add(4 * time.Second).UnixMilli(),
		Records: []clientmsg.Intent{rec1, rec2}, OperationID: "op-sms-2",
		RawOutcomeJSON: `{"operation_id":"op-sms-2","parts_submitted":2,"parts_total":2,"possibly_dispatched":true,"delivery_state":"submitted"}`,
	}))
	rec2 = okRes["intent"].(clientmsg.Intent)
	if rec2.State != clientmsg.IntentSubmitted || rec2.PossiblyDispatched {
		t.Fatalf("clean full success must classify as submitted, got %+v", rec2)
	}

	// 4. Concurrent stateless invocation race check.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := ClientCoreMessagingOp(mustJSON(t, clientCoreMessagingRequest{
				Op: "reconcile_raw_outcome", NowMs: base.Add(5 * time.Second).UnixMilli(),
				Records: []clientmsg.Intent{rec1}, OperationID: "op-sms-1", RawOutcomeJSON: "{corrupt-json",
			}))
			if ok, _ := r["ok"].(bool); !ok {
				t.Errorf("concurrent malformed json reconcile failed: %+v", r)
			}
			got := r["intent"].(clientmsg.Intent)
			if got.State != clientmsg.IntentDispatchedUncertain {
				t.Errorf("malformed json must stay dispatched_uncertain, got %+v", got)
			}
		}()
	}
	wg.Wait()
}
