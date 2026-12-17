package voicehost

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
)

func TestIMSOutboundAgentCancel200WithoutInviteFinalIsUnconfirmed(t *testing.T) {
	transport := &cancelOnContextIMSVoiceTransport{
		inviteStarted:   make(chan struct{}),
		omitInviteFinal: true,
	}
	agent := &IMSOutboundAgent{
		Transport: transport,
		Profile:   voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"},
		Registration: voiceclient.RegistrationBinding{
			ContactURI: "sip:user@192.0.2.10:5060", PublicIdentity: "sip:user@ims.example",
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := agent.StartOutboundCall(ctx, OutboundCallRequest{
			CallID: "call-cancel-no-487", Callee: "+18005551212",
			RawSDP: []byte(sampleAMRSDP("192.0.2.50", 4002)),
		})
		done <- err
	}()
	<-transport.inviteStarted
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, ErrIMSVoiceCancellationUnconfirmed) || errors.Is(err, ErrIMSVoiceCancellationConfirmed) {
			t.Fatalf("CANCEL 200 OK without INVITE 487 must be Unconfirmed, got err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StartOutboundCall")
	}
}

func TestIMSOutboundAgentCancelRacing200OKSendsAckAndBye(t *testing.T) {
	t.Run("confirmed_bye_clears_dialog", func(t *testing.T) {
		transport := &cancelOnContextIMSVoiceTransport{
			inviteStarted: make(chan struct{}),
			inviteFinal: &voiceclient.SIPResponse{
				StatusCode: 200,
				Reason:     "OK",
				Headers: map[string][]string{
					"To":      {"<sip:+18005551212@ims.example>;tag=uas-race"},
					"Contact": {"<sip:uas@192.0.2.99:5060>"},
				},
			},
			byeResponse: &voiceclient.SIPResponse{StatusCode: 200, Reason: "OK"},
		}
		agent := &IMSOutboundAgent{
			Transport: transport,
			Profile:   voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"},
			Registration: voiceclient.RegistrationBinding{
				ContactURI: "sip:user@192.0.2.10:5060", PublicIdentity: "sip:user@ims.example",
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		type outPair struct {
			res OutboundCallResult
			err error
		}
		done := make(chan outPair, 1)
		go func() {
			res, err := agent.StartOutboundCall(ctx, OutboundCallRequest{
				CallID: "call-race-200-ok", Callee: "+18005551212",
				RawSDP: []byte(sampleAMRSDP("192.0.2.50", 4002)),
			})
			done <- outPair{res: res, err: err}
		}()
		<-transport.inviteStarted
		cancel()

		out := <-done
		if !errors.Is(out.err, ErrIMSVoiceCancellationConfirmed) || out.res.DialogEstablished {
			t.Fatalf("racing 200 OK + confirmed BYE = (%+v, %v), want Confirmed & cleared", out.res, out.err)
		}
		reqs := transport.requestSnapshot()
		sawBYE := false
		for _, r := range reqs {
			if r.Method == "BYE" {
				sawBYE = true
			}
		}
		transport.mu.Lock()
		sawACK := len(transport.writes) > 0 && transport.writes[0].Method == "ACK"
		transport.mu.Unlock()
		if !sawACK || !sawBYE {
			t.Fatalf("expected ACK and BYE on racing 200 OK; ack=%v bye=%v", sawACK, sawBYE)
		}
		if _, ok := agent.dialog("call-race-200-ok"); ok {
			t.Fatal("dialog should be deleted after confirmed BYE")
		}
	})

	t.Run("failed_bye_retains_established_dialog_for_retry", func(t *testing.T) {
		transport := &cancelOnContextIMSVoiceTransport{
			inviteStarted: make(chan struct{}),
			inviteFinal: &voiceclient.SIPResponse{
				StatusCode: 200,
				Reason:     "OK",
				Headers: map[string][]string{
					"To":      {"<sip:+18005551212@ims.example>;tag=uas-race-2"},
					"Contact": {"<sip:uas@192.0.2.99:5060>"},
				},
			},
			byeResponse: &voiceclient.SIPResponse{StatusCode: 503, Reason: "Service Unavailable"},
		}
		agent := &IMSOutboundAgent{
			Transport: transport,
			Profile:   voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"},
			Registration: voiceclient.RegistrationBinding{
				ContactURI: "sip:user@192.0.2.10:5060", PublicIdentity: "sip:user@ims.example",
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		type outPair struct {
			res OutboundCallResult
			err error
		}
		done := make(chan outPair, 1)
		go func() {
			res, err := agent.StartOutboundCall(ctx, OutboundCallRequest{
				CallID: "call-race-200-fail-bye", Callee: "+18005551212",
				RawSDP: []byte(sampleAMRSDP("192.0.2.50", 4002)),
			})
			done <- outPair{res: res, err: err}
		}()
		<-transport.inviteStarted
		cancel()

		out := <-done
		if !errors.Is(out.err, ErrIMSVoiceCancellationUnconfirmed) || !out.res.DialogEstablished {
			t.Fatalf("racing 200 OK + failed BYE = (%+v, %v), want Unconfirmed + DialogEstablished=true", out.res, out.err)
		}
		if _, ok := agent.dialog("call-race-200-fail-bye"); !ok {
			t.Fatal("established dialog MUST be retained so caller can retry EndVoiceCallWithResult")
		}
		// Now carrier recovers and retry BYE gets 200 OK.
		transport.mu.Lock()
		transport.byeResponse = &voiceclient.SIPResponse{StatusCode: 200, Reason: "OK"}
		transport.mu.Unlock()
		res, err := agent.EndVoiceCallWithResult(context.Background(), DialogInfo{CallID: "call-race-200-fail-bye"})
		if err != nil || !res.Accepted {
			t.Fatalf("retry EndVoiceCallWithResult = (%+v, %v), want Accepted", res, err)
		}
	})
}
