package agentlink

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type blockingSignalHandler struct {
	block chan struct{}
	out   chan MediaSignalMessage
}

func (b *blockingSignalHandler) HandleMediaSignal(ctx context.Context, _ MediaSignalMessage) {
	select {
	case <-b.block:
	case <-ctx.Done():
	}
}

func (b *blockingSignalHandler) OutboundMediaSignals() <-chan MediaSignalMessage { return b.out }

func TestMediaSignalSizeBoundsAndNeverStarvesRenewLease(t *testing.T) {
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID
	fence := TelephonyExecutionFence{
		AgentID: "agent-sig-1", ProcessGeneration: "proc-1",
		RuntimeID: "rt-1", RuntimeGeneration: "rg-1",
		CardID: cardID, PublicationRevision: 1,
	}

	// SDP > 32 KiB MUST be rejected before send.
	bigSDP := MediaSignalMessage{
		SchemaVersion: SchemaVersion, SignalID: "s-1", CallID: "c-1", OperationID: "op-1",
		LineID: lineID, CardID: cardID, Fence: fence, MediaSessionID: "ms-1", MediaEpoch: 1,
		EndpointRole: "host", Kind: MediaSignalOffer, SDP: strings.Repeat("a", MaxMediaSignalSDPBytes+1),
	}
	if err := bigSDP.Validate(); err == nil {
		t.Fatal("oversized SDP > 32 KiB passed Validate()")
	}

	// Candidate > 1 KiB MUST be rejected before send.
	bigCand := MediaSignalMessage{
		SchemaVersion: SchemaVersion, SignalID: "s-2", CallID: "c-1", OperationID: "op-1",
		LineID: lineID, CardID: cardID, Fence: fence, MediaSessionID: "ms-1", MediaEpoch: 1,
		EndpointRole: "host", Kind: MediaSignalICECandidate, Candidate: strings.Repeat("c", MaxMediaSignalCandidateBytes+1),
	}
	if err := bigCand.Validate(); err == nil {
		t.Fatal("oversized candidate > 1 KiB passed Validate()")
	}

	// Verify signaling flood NEVER starves renew_lease on agentlink.Client!
	token := strings.Repeat("s", 32)
	srv, err := NewServer(TokenResolverFunc(func(_ context.Context, id string) (string, error) {
		if id == "agent-sig-1" {
			return token, nil
		}
		return "", errors.New("unknown")
	}))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	sigHandler := &blockingSignalHandler{block: make(chan struct{}), out: make(chan MediaSignalMessage)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	connected := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- (Client{
			URL:              "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/ws",
			Token:            token,
			Hello:            Hello{SchemaVersion: SchemaVersion, AgentID: "agent-sig-1", ProcessGeneration: "proc-1"},
			Authenticator:    denyAKAAuthenticator{},
			OperationTimeout: 5 * time.Second,
			MediaSignals:     sigHandler,
			HostedTelephony: stubHostedTelephonyExec{
				fn: func(_ context.Context, req TelephonyRequest) TelephonyResponse {
					exp := time.Now().UTC().Add(15 * time.Second)
					return TelephonyResponse{
						SchemaVersion: SchemaVersion, OperationID: req.OperationID, Action: req.Action,
						LineID: req.LineID, CardID: req.CardID, Fence: req.Fence, Accepted: true,
						CallID: req.CallID, RenewalSeq: req.RenewalSeq, LeaseExpiresAt: &exp,
					}
				},
			},
			Connected: func() { connected <- struct{}{} },
		}).Run(ctx)
	}()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("agent connect timeout")
	}

	if !srv.SupportsWebRTCMedia("agent-sig-1", "proc-1") {
		t.Fatal("SupportsWebRTCMedia() = false, want true")
	}

	// Flood 20 blocked media_signal messages to saturate signalSlots (cap 4).
	for i := 0; i < 20; i++ {
		_ = srv.SendMediaSignal(context.Background(), "agent-sig-1", "proc-1", MediaSignalMessage{
			SchemaVersion: SchemaVersion, SignalID: "flood-1", CallID: "c-1", OperationID: "op-1",
			LineID: lineID, CardID: cardID, Fence: fence, MediaSessionID: "ms-1", MediaEpoch: 1,
			EndpointRole: "caller", Kind: MediaSignalICECandidate, Candidate: "candidate:1 1 udp 1 198.51.100.1 5000 typ relay",
		})
	}

	// renew_lease MUST STILL succeed immediately!
	renewCtx, cancelRenew := context.WithTimeout(context.Background(), 2*time.Second)
	resp, err := srv.ExecuteHostedTelephony(renewCtx, "agent-sig-1", "proc-1", TelephonyRequest{
		SchemaVersion: SchemaVersion, OperationID: "op-renew-prio", Action: TelephonyRenewLease,
		LineID: lineID, CardID: cardID, Fence: fence, CallID: "c-1", RenewalSeq: 3, LeaseTTLSeconds: 15,
	})
	cancelRenew()
	if err != nil || !resp.Accepted || resp.RenewalSeq != 3 {
		t.Fatalf("renew_lease starved by media_signal flood: resp=%+v err=%v", resp, err)
	}

	close(sigHandler.block)
	cancel()
	<-done
}
