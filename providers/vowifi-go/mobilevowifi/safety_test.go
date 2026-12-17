// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
)

type failThenAcceptCallStream struct {
	mu          sync.Mutex
	endCalls    int
	failFirst   int
	endErr      error
	pcm         chan media.PCMFrame
	errs        chan error
	remoteEnded chan struct{}
}

func (s *failThenAcceptCallStream) WritePCM([]byte, time.Time) (bool, error) { return true, nil }
func (s *failThenAcceptCallStream) PCM() <-chan media.PCMFrame               { return s.pcm }
func (s *failThenAcceptCallStream) Errors() <-chan error                     { return s.errs }
func (s *failThenAcceptCallStream) SendDTMF(context.Context, string, int) (string, error) {
	return "rtp", nil
}
func (s *failThenAcceptCallStream) End(context.Context) (voicehost.DialogInfoResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endCalls++
	if s.endCalls <= s.failFirst {
		if s.endErr != nil {
			return voicehost.DialogInfoResult{Accepted: false, StatusCode: 503, Reason: "Service Unavailable"}, s.endErr
		}
		return voicehost.DialogInfoResult{Accepted: false, StatusCode: 503, Reason: "Service Unavailable"}, nil
	}
	return voicehost.DialogInfoResult{Accepted: true, StatusCode: 200, Reason: "OK"}, nil
}

type unconfirmedCancelTransport struct {
	ringingCh chan struct{}
}

func (t *unconfirmedCancelTransport) RoundTripInvite(ctx context.Context, msg voiceclient.SIPRequestMessage, onProvisional voiceclient.ProvisionalResponseHandler) (voiceclient.SIPResponse, error) {
	if onProvisional != nil {
		_ = onProvisional(ctx, msg, voiceclient.SIPResponse{
			StatusCode: 180,
			Reason:     "Ringing",
			Headers:    map[string][]string{"To": {msg.Headers["To"] + ";tag=carrier"}},
		})
	}
	if t.ringingCh != nil {
		select {
		case t.ringingCh <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	return voiceclient.SIPResponse{}, ctx.Err()
}

func (t *unconfirmedCancelTransport) RoundTripRequest(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	// Returns CANCEL 200 OK without implementing SIPCancelInviteTransport (no 487).
	return voiceclient.SIPResponse{StatusCode: 200, Reason: "OK"}, nil
}

func (t *unconfirmedCancelTransport) WriteRequest(context.Context, voiceclient.SIPRequestMessage) error {
	return nil
}

type partialMultipartSMSTransport struct {
	mu     sync.Mutex
	calls  int
	failAt int
}

func (t *partialMultipartSMSTransport) SendSMSPart(_ context.Context, req messaging.SMSSendRequest) (messaging.SMSSendResult, error) {
	t.mu.Lock()
	t.calls++
	n := t.calls
	failAt := t.failAt
	t.mu.Unlock()
	if failAt > 0 && n >= failAt {
		return messaging.SMSSendResult{State: "failed", SIPCode: 503, ErrorText: "carrier 503 on segment"}, errors.New("carrier 503 on segment")
	}
	return messaging.SMSSendResult{CallID: "sms-part-" + req.MessageID, RPMR: n, State: "sent", SIPCode: 202}, nil
}

func TestEndingUnknownRetainsCallOwnershipAndAllowsRetryOrRemoteBye(t *testing.T) {
	eventCh := make(chan Event, 16)
	client := setupRunningMobileClientForOutboundTest(t, &outboundLifecycleSIPTransport{}, eventCh)

	stream := &failThenAcceptCallStream{
		failFirst:   1,
		pcm:         make(chan media.PCMFrame),
		errs:        make(chan error, 1),
		remoteEnded: make(chan struct{}),
	}
	if err := client.attachActiveCall("call-ending-1", stream, stream.remoteEnded); err != nil {
		t.Fatal(err)
	}

	// First Hangup gets rejected BYE (503) -> must emit EventCallEndingUnknown (NOT EventCallEnded),
	// enter ending_unknown, and block new Dial.
	err := client.Hangup(context.Background(), "call-ending-1")
	if !errors.Is(err, ErrCallTerminationUnconfirmed) {
		t.Fatalf("first Hangup err = %v, want ErrCallTerminationUnconfirmed", err)
	}
	select {
	case ev := <-eventCh:
		if ev.Kind != EventCallEndingUnknown || ev.CallID != "call-ending-1" {
			t.Fatalf("unconfirmed Hangup emitted %+v, want EventCallEndingUnknown", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventCallEndingUnknown on unconfirmed Hangup")
	}
	st := client.Status()
	if !st.EndingUnknown || st.EndingCallID != "call-ending-1" {
		t.Fatalf("expected EndingUnknown with EndingCallID=call-ending-1, got %+v", st)
	}
	dialRes, dialErr := client.DialWithOutcome(context.Background(), "call-new", "+448000480408")
	if !errors.Is(dialErr, ErrCallEndingUnknown) || dialRes.Outcome != DialOutcomeLocalPrecheckFailed {
		t.Fatalf("Dial while ending_unknown = (%+v, %v), want local_precheck_failed / ErrCallEndingUnknown", dialRes, dialErr)
	}

	// Retry Hangup succeeds -> clears ending_unknown lock and emits confirmed EventCallEnded.
	if err := client.Hangup(context.Background(), "call-ending-1"); err != nil {
		t.Fatalf("retry Hangup failed: %v", err)
	}
	select {
	case ev := <-eventCh:
		if ev.Kind != EventCallEnded || ev.CallID != "call-ending-1" {
			t.Fatalf("confirmed retry Hangup emitted %+v, want EventCallEnded", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventCallEnded after confirmed BYE retry")
	}
	if st := client.Status(); st.EndingUnknown || st.EndingCallID != "" {
		t.Fatalf("expected ending_unknown cleared after confirmed BYE retry, got %+v", st)
	}

	// Second case (H3): repeated failed BYE attempts MUST keep the same endingCall
	// pointer so the remoteEnded watcher still fires EventCallEnded when carrier BYEs.
	stream2 := &failThenAcceptCallStream{
		failFirst:   5,
		pcm:         make(chan media.PCMFrame),
		errs:        make(chan error, 1),
		remoteEnded: make(chan struct{}),
	}
	if err := client.attachActiveCall("call-ending-2", stream2, stream2.remoteEnded); err != nil {
		t.Fatal(err)
	}
	if err := client.Hangup(context.Background(), "call-ending-2"); !errors.Is(err, ErrCallTerminationUnconfirmed) {
		t.Fatalf("expected first unconfirmed hangup, got %v", err)
	}
	if err := client.Hangup(context.Background(), "call-ending-2"); !errors.Is(err, ErrCallTerminationUnconfirmed) {
		t.Fatalf("expected second unconfirmed hangup, got %v", err)
	}
	select {
	case ev := <-eventCh:
		if ev.Kind != EventCallEndingUnknown || ev.CallID != "call-ending-2" {
			t.Fatalf("second unconfirmed Hangup emitted %+v, want EventCallEndingUnknown", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventCallEndingUnknown on second unconfirmed Hangup")
	}
	close(stream2.remoteEnded)
	select {
	case ev := <-eventCh:
		if ev.Kind != EventCallEnded || ev.CallID != "call-ending-2" {
			t.Fatalf("remote BYE after 2x failed Hangup emitted %+v, want EventCallEnded", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("H3 violated: remoteEnded watcher was orphaned after 2x failed Hangup")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !client.Status().EndingUnknown {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if client.Status().EndingUnknown {
		t.Fatalf("expected remoteEnded watcher to clear ending_unknown, status=%+v", client.Status())
	}

	// Verify typed AnswerWithOutcome returns pre_answer_failed when no incoming call exists (B6).
	ansRes, ansErr := client.AnswerWithOutcome(context.Background(), "missing-incoming")
	if ansErr == nil || ansRes.Outcome != "pre_answer_failed" {
		t.Fatalf("AnswerWithOutcome(missing) = (%+v, %v), want pre_answer_failed", ansRes, ansErr)
	}
}

func TestCancelWithoutInviteFinalMarksDispatchedUncertainWithoutNilDeref(t *testing.T) {
	eventCh := make(chan Event, 16)
	client := setupRunningMobileClientForOutboundTest(t, &outboundLifecycleSIPTransport{}, eventCh)
	tr := &unconfirmedCancelTransport{ringingCh: make(chan struct{}, 1)}
	reg, _ := client.runtime.core.RegistrationSnapshot()
	reg.VoiceTransport = tr
	client.runtime.core.SetRegistration(reg)

	dialDone := make(chan DialResult, 1)
	go func() {
		res, _ := client.DialWithOutcome(context.Background(), "call-unc-cancel", "+448000480408")
		dialDone <- res
	}()
	select {
	case <-tr.ringingCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ringing")
	}

	hangupErr := client.Hangup(context.Background(), "call-unc-cancel")
	if !errors.Is(hangupErr, ErrCallTerminationUnconfirmed) {
		t.Fatalf("Hangup err = %v, want ErrCallTerminationUnconfirmed", hangupErr)
	}
	res := <-dialDone
	if res.Outcome != DialOutcomeDispatchedUncertain || !res.EndingUnknown {
		t.Fatalf("DialWithOutcome = %+v, want dispatched_uncertain + ending_unknown", res)
	}
	if st := client.Status(); !st.EndingUnknown || st.UncertainCallID != "call-unc-cancel" {
		t.Fatalf("Status = %+v, want uncertain call lock retained", st)
	}
	gotUnknown := false
	for {
		select {
		case ev := <-eventCh:
			if ev.Kind == EventCallEnded {
				t.Fatalf("unconfirmed cancel must never emit EventCallEnded, got %+v", ev)
			}
			if ev.Kind == EventCallEndingUnknown && ev.CallID == "call-unc-cancel" {
				gotUnknown = true
			}
		default:
			if !gotUnknown {
				t.Fatal("expected EventCallEndingUnknown for unconfirmed cancel")
			}
			return
		}
	}
}

func TestSendSMSWithResultReportsMultipartAndPartialFailure(t *testing.T) {
	client := setupRunningMobileClientForOutboundTest(t, &outboundLifecycleSIPTransport{}, nil)
	smsTr := &partialMultipartSMSTransport{failAt: 2}
	reg, _ := client.runtime.core.RegistrationSnapshot()
	reg.SMSTransport = smsTr
	client.runtime.core.SetRegistration(reg)

	// >160 GSM-7 chars forces 2 segments; segment 1 succeeds, segment 2 fails.
	longBody := strings.Repeat("A", 180)
	out, err := client.SendSMSWithResult(context.Background(), "msg-part-1", "+447700900123", longBody)
	if err == nil {
		t.Fatalf("expected partial failure error, got nil (out=%+v)", out)
	}
	if out.PartsTotal < 2 || out.PartsSubmitted != 1 || !out.PartialFailure {
		t.Fatalf("expected multipart partial failure (submitted=1, total>=2, partial=true), got %+v", out)
	}
}
