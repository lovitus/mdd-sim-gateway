package signaling

import (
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

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type stubAuth struct{}

func (stubAuth) VerifyBrowserSession(_ context.Context, r *http.Request) (string, error) {
	sub := strings.TrimSpace(r.Header.Get("X-Test-Subject"))
	if sub == "" {
		return "alice", nil
	}
	return sub, nil
}

type stubTURN struct {
	mu       sync.Mutex
	relayIPs map[string]map[string]struct{}
	revoked  []string
}

func (t *stubTURN) RevokeCall(callID string) int {
	t.mu.Lock()
	t.revoked = append(t.revoked, callID)
	t.mu.Unlock()
	return 1
}

func (t *stubTURN) RelayIPsForEndpoint(opaqueID string) map[string]struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.relayIPs[opaqueID]
}

type stubAgentSignalHandler struct {
	in  chan agentlink.MediaSignalMessage
	out chan agentlink.MediaSignalMessage
}

func (h *stubAgentSignalHandler) HandleMediaSignal(_ context.Context, sig agentlink.MediaSignalMessage) {
	select {
	case h.in <- sig:
	default:
	}
}

func (h *stubAgentSignalHandler) OutboundMediaSignals() <-chan agentlink.MediaSignalMessage {
	return h.out
}

type stubAKA struct{}

func (stubAKA) AuthenticateAKA(_ context.Context, req agentlink.AKARequest) agentlink.AKAResponse {
	return agentlink.AKAResponse{
		OperationID: req.OperationID, SessionGeneration: req.SessionGeneration,
		Failure: &agentlink.RemoteError{Kind: "rejected", Code: "unused"},
	}
}

func TestRelayOnlySDPAndCandidateSanitizer(t *testing.T) {
	rawSDP := strings.Join([]string{
		"v=0",
		"o=- 123456 2 IN IP4 192.168.1.42",
		"s=-",
		"t=0 0",
		"m=audio 54321 UDP/TLS/RTP/SAVPF 0 8",
		"c=IN IP4 192.168.1.42",
		"a=ice-ufrag:ufrag1",
		"a=ice-pwd:supersecreticepassword1234",
		"a=remote-candidates:1 192.168.1.99 50000",
		"a=candidate:1 1 udp 2122260223 192.168.1.42 54321 typ host",
		"a=candidate:2 1 udp 1686052607 203.0.113.55 61000 typ srflx raddr 192.168.1.42 rport 54321",
		"a=candidate:3 1 udp 41885439 198.51.100.20 49152 typ relay raddr 203.0.113.55 rport 61000 generation 0",
		"a=candidate:4 1 udp 41885438 198.51.100.99 49153 typ relay raddr 203.0.113.55 rport 61001",
		"a=candidate:5 1 udp 2122260222 abc123.local 54321 typ host",
	}, "\r\n") + "\r\n"

	allowed := map[string]struct{}{"198.51.100.20": {}}
	res, err := SanitizeSDP(rawSDP, telephony.MediaPrivacyRelayOnly, allowed)
	if err != nil {
		t.Fatalf("SanitizeSDP() = %v", err)
	}
	if res.ICEUfrag != "ufrag1" || res.ICEPwd != "supersecreticepassword1234" {
		t.Fatalf("extracted ufrag/pwd = (%q,%q)", res.ICEUfrag, res.ICEPwd)
	}
	if res.CandidatesKept != 1 || res.CandidatesDropped != 4 {
		t.Fatalf("kept=%d dropped=%d, want 1 kept / 4 dropped", res.CandidatesKept, res.CandidatesDropped)
	}
	for _, leaked := range []string{"192.168.1.42", "203.0.113.55", "61000", "54321", "198.51.100.99", "abc123.local", "typ host", "typ srflx", "a=remote-candidates:"} {
		if strings.Contains(res.SDP, leaked) {
			t.Fatalf("sanitized relay_only SDP leaked %q:\n%s", leaked, res.SDP)
		}
	}
	if !strings.Contains(res.SDP, "o=- 123456 2 IN IP4 0.0.0.0") ||
		!strings.Contains(res.SDP, "c=IN IP4 0.0.0.0") ||
		!strings.Contains(res.SDP, "m=audio 9 UDP/TLS/RTP/SAVPF 0 8") ||
		!strings.Contains(res.SDP, "a=candidate:3 1 udp 41885439 198.51.100.20 49152 typ relay raddr 0.0.0.0 rport 9 generation 0") ||
		!strings.Contains(res.SDP, "a=rtcp-mux") {
		t.Fatalf("sanitized relay_only SDP missing expected RFC 8839 scrubbing:\n%s", res.SDP)
	}

	// IPv6 relay candidate scrubs raddr to :: rport 9.
	cand6, keep, err := SanitizeCandidate("candidate:9 1 udp 41885439 2001:db8::20 49152 typ relay raddr 2001:db8::99 rport 55555", telephony.MediaPrivacyRelayOnly, nil)
	if err != nil || !keep || !strings.Contains(cand6, "raddr :: rport 9") || strings.Contains(cand6, "2001:db8::99") {
		t.Fatalf("IPv6 SanitizeCandidate = (%q, %t, %v)", cand6, keep, err)
	}
}

func TestSignalingWSEndToEndWithAgentLinkRelayOnlyAndPeerEncryptionPolicy(t *testing.T) {
	token := strings.Repeat("m", 32)
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID
	fence := agentlink.TelephonyExecutionFence{
		AgentID: "agent-host-1", ProcessGeneration: "proc-1",
		RuntimeID: "rt-1", RuntimeGeneration: "rg-1",
		ReaderOwnershipGeneration: 1, SIMSessionGeneration: 2,
		CardID: cardID, PublicationRevision: 1,
	}

	agentSrv, err := agentlink.NewServer(agentlink.TokenResolverFunc(func(_ context.Context, id string) (string, error) {
		if id == "agent-host-1" {
			return token, nil
		}
		return "", errors.New("unknown")
	}))
	if err != nil {
		t.Fatal(err)
	}

	turnCtrl := &stubTURN{
		relayIPs: map[string]map[string]struct{}{
			"host-turn-op":   {"198.51.100.20": {}},
			"caller-turn-op": {"198.51.100.21": {}},
		},
	}

	var fallbackCount atomic.Int32
	sigSvc, err := New(Config{
		Auth:                     stubAuth{},
		Agents:                   agentSrv,
		TURN:                     turnCtrl,
		AllowLoopbackHTTPForTest: true,
		OnFallbackWSS: func(_ context.Context, callID, mediaSessionID, principalID, reason string) (string, uint64, error) {
			fallbackCount.Add(1)
			return "wss-" + mediaSessionID, 2, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	agentSrv.SetMediaSignalSink(sigSvc)

	mux := http.NewServeMux()
	mux.Handle("GET /v1/agent/ws", agentSrv)
	mux.Handle("GET /v1/signaling/ws", sigSvc)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Connect hosting Agent negotiating webrtc-media-v1 over HTTP upgrade header!
	agentHandler := &stubAgentSignalHandler{
		in:  make(chan agentlink.MediaSignalMessage, 128),
		out: make(chan agentlink.MediaSignalMessage, 128),
	}
	agentCtx, stopAgent := context.WithCancel(context.Background())
	defer stopAgent()
	agentReady := make(chan struct{}, 1)
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- (agentlink.Client{
			URL:              "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/ws",
			Token:            token,
			Hello:            agentlink.Hello{SchemaVersion: agentlink.SchemaVersion, AgentID: "agent-host-1", ProcessGeneration: "proc-1"},
			Authenticator:    stubAKA{},
			OperationTimeout: 5 * time.Second,
			MediaSignals:     agentHandler,
			Connected:        func() { agentReady <- struct{}{} },
		}).Run(agentCtx)
	}()
	select {
	case <-agentReady:
	case <-time.After(5 * time.Second):
		t.Fatal("agent failed to connect")
	}

	// 1. Empty Origin MUST be rejected (403); query params MUST be rejected (400)!
	respNoOrigin, err := http.Get(ts.URL + "/v1/signaling/ws")
	if err != nil || respNoOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("empty Origin status = %v err=%v, want 403", respNoOrigin, err)
	}
	_ = respNoOrigin.Body.Close()

	respQuery, err := http.Get(ts.URL + "/v1/signaling/ws?grant=leaked")
	if err != nil || respQuery.StatusCode != http.StatusBadRequest {
		t.Fatalf("query param status = %v err=%v, want 400", respQuery, err)
	}
	_ = respQuery.Body.Close()

	// 2. Issue single-use 30 s grant with relay_only + peer_encryption_required=true!
	grantEnc, err := sigSvc.IssueGrant(GrantRequest{
		SessionSubject:         "alice",
		PrincipalID:            "alice",
		AccountID:              "acct-1",
		CallID:                 "call-enc-1",
		OperationID:            "op-enc-1",
		LineID:                 lineID,
		CardID:                 cardID,
		Fence:                  fence,
		MediaSessionID:         "ms-enc-1",
		MediaEpoch:             1,
		MediaPrivacyPolicy:     telephony.MediaPrivacyRelayOnly,
		PeerEncryptionRequired: true,
		CallerTURNOpaqueID:     "caller-turn-op",
		HostTURNOpaqueID:       "host-turn-op",
		CallerICEServers:       []turnrelay.ICEServerDescriptor{{URLs: []string{"turn:198.51.100.20:3478"}}},
		HostICEServers:         []turnrelay.ICEServerDescriptor{{URLs: []string{"turn:198.51.100.20:3478"}}},
	})
	if err != nil {
		t.Fatalf("IssueGrant() = %v", err)
	}
	for _, tier := range grantEnc.AllowedTransports {
		if tier == telephony.TransportWebRTCDirect || tier == telephony.TransportCoreWSS {
			t.Fatalf("relay_only + peer_encryption_required leaked disallowed tier %q", tier)
		}
	}

	dialSig := func(sub string) *websocket.Conn {
		hdr := make(http.Header)
		hdr.Set("Origin", ts.URL)
		hdr.Set("X-Test-Subject", sub)
		c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(ts.URL, "http")+"/v1/signaling/ws", &websocket.DialOptions{
			HTTPHeader:      hdr,
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			t.Fatalf("dial /v1/signaling/ws: %v", err)
		}
		return c
	}

	// Authenticate caller on /v1/signaling/ws via first frame.
	conn := dialSig("alice")
	defer conn.CloseNow()
	authFrame, _ := json.Marshal(map[string]any{"type": "signaling.auth", "version": 1, "grant": grantEnc.Token})
	if err := conn.Write(context.Background(), websocket.MessageText, authFrame); err != nil {
		t.Fatal(err)
	}
	_, readyRaw, err := conn.Read(context.Background())
	if err != nil || !strings.Contains(string(readyRaw), `"signaling.ready"`) {
		t.Fatalf("signaling.ready = (%s, %v)", readyRaw, err)
	}

	// Replaying the SAME single-use grant MUST fail immediately!
	replayConn := dialSig("alice")
	_ = replayConn.Write(context.Background(), websocket.MessageText, authFrame)
	if _, _, err := replayConn.Read(context.Background()); err == nil {
		t.Fatal("single-use signaling grant accepted replay!")
	}
	replayConn.CloseNow()

	// Hosting Agent receives prepare_webrtc automatically!
	select {
	case prep := <-agentHandler.in:
		if prep.Kind != agentlink.MediaSignalPrepareWebRTC || prep.CallID != "call-enc-1" {
			t.Fatalf("unexpected host signal: %+v", prep)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host did not receive prepare_webrtc")
	}

	// Host sends SDP offer containing leaked host IP & residential raddr -> caller receives sanitized relay_only offer!
	agentHandler.out <- agentlink.MediaSignalMessage{
		SchemaVersion:  agentlink.SchemaVersion,
		SignalID:       "hsig-1",
		CallID:         "call-enc-1",
		OperationID:    "op-enc-1",
		LineID:         lineID,
		CardID:         cardID,
		Fence:          fence,
		MediaSessionID: "ms-enc-1",
		MediaEpoch:     1,
		EndpointRole:   "host",
		Kind:           agentlink.MediaSignalOffer,
		SDP: "v=0\r\no=- 1 2 IN IP4 10.0.0.5\r\ns=-\r\nt=0 0\r\nm=audio 50000 UDP/TLS/RTP/SAVPF 0\r\nc=IN IP4 10.0.0.5\r\n" +
			"a=ice-ufrag:hostu1\r\na=ice-pwd:hostpasswordsecret123456\r\n" +
			"a=candidate:1 1 udp 2122260223 10.0.0.5 50000 typ host\r\n" +
			"a=candidate:2 1 udp 41885439 198.51.100.20 40000 typ relay raddr 10.0.0.5 rport 50000\r\n",
	}
	_, offerRaw, err := conn.Read(context.Background())
	if err != nil {
		t.Fatalf("caller read offer: %v", err)
	}
	if strings.Contains(string(offerRaw), "10.0.0.5") || strings.Contains(string(offerRaw), "typ host") ||
		!strings.Contains(string(offerRaw), "raddr 0.0.0.0 rport 9") {
		t.Fatalf("relay_only offer not properly sanitized: %s", offerRaw)
	}

	// Caller glare offer rejected!
	glare, _ := json.Marshal(map[string]any{"type": "signaling.message", "version": 1, "kind": "offer", "sdp": "v=0\r\n"})
	_ = conn.Write(context.Background(), websocket.MessageText, glare)
	_, glareResp, _ := conn.Read(context.Background())
	if !strings.Contains(string(glareResp), `"glare_host_is_fixed_offerer"`) {
		t.Fatalf("glare resp = %s", glareResp)
	}

	// Caller fallback_wss MUST be blocked when peer_encryption_required == true!
	fbReq, _ := json.Marshal(map[string]any{"type": "signaling.message", "version": 1, "kind": "fallback_wss", "reason": "ice_failed"})
	_ = conn.Write(context.Background(), websocket.MessageText, fbReq)
	_, fbResp, _ := conn.Read(context.Background())
	if !strings.Contains(string(fbResp), `"peer_encryption_required"`) {
		t.Fatalf("expected peer_encryption_required rejection, got: %s", fbResp)
	}

	// Caller sends answer + 65 valid relay candidates -> 64 forwarded with explicit ufrag, 65th rate-limited!
	ansMsg, _ := json.Marshal(map[string]any{
		"type": "signaling.message", "version": 1, "kind": "answer",
		"sdp": "v=0\r\no=- 2 2 IN IP4 192.168.0.9\r\ns=-\r\nt=0 0\r\nm=audio 51000 UDP/TLS/RTP/SAVPF 0\r\nc=IN IP4 192.168.0.9\r\na=ice-ufrag:callu1\r\na=ice-pwd:callerpasswordsecret1234\r\n",
	})
	_ = conn.Write(context.Background(), websocket.MessageText, ansMsg)
	select {
	case ans := <-agentHandler.in:
		if ans.Kind != agentlink.MediaSignalAnswer || strings.Contains(ans.SDP, "192.168.0.9") {
			t.Fatalf("unexpected host answer: %+v", ans)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host did not receive answer")
	}

	for i := 0; i < MaxCandidatesPerEpoch+1; i++ {
		cMsg, _ := json.Marshal(map[string]any{
			"type": "signaling.message", "version": 1, "kind": "ice_candidate",
			"candidate": "candidate:7 1 udp 41885439 198.51.100.21 41000 typ relay raddr 192.168.0.9 rport 51000",
			"sdp_mid":   "0",
		})
		_ = conn.Write(context.Background(), websocket.MessageText, cMsg)
	}
	_, rateResp, _ := conn.Read(context.Background())
	if !strings.Contains(string(rateResp), `"candidate_rate_limit_exceeded"`) {
		t.Fatalf("expected candidate_rate_limit_exceeded on 65th candidate, got: %s", rateResp)
	}

	// 3. Test zero-redial fallback_wss when peer_encryption_required == false!
	grantFB, err := sigSvc.IssueGrant(GrantRequest{
		SessionSubject:         "alice",
		PrincipalID:            "alice",
		CallID:                 "call-fb-1",
		OperationID:            "op-fb-1",
		LineID:                 lineID,
		CardID:                 cardID,
		Fence:                  fence,
		MediaSessionID:         "ms-fb-1",
		MediaEpoch:             1,
		MediaPrivacyPolicy:     telephony.MediaPrivacyDirectAllowed,
		PeerEncryptionRequired: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	connFB := dialSig("alice")
	defer connFB.CloseNow()
	authFB, _ := json.Marshal(map[string]any{"type": "signaling.auth", "version": 1, "grant": grantFB.Token})
	_ = connFB.Write(context.Background(), websocket.MessageText, authFB)
	_, _, _ = connFB.Read(context.Background()) // signaling.ready

	_ = connFB.Write(context.Background(), websocket.MessageText, fbReq)
	_, fbOK, err := connFB.Read(context.Background())
	if err != nil || !strings.Contains(string(fbOK), `"signaling.fallback"`) ||
		!strings.Contains(string(fbOK), `"call-fb-1"`) || !strings.Contains(string(fbOK), `"op-fb-1"`) ||
		!strings.Contains(string(fbOK), `"wss-ms-fb-1"`) {
		t.Fatalf("fallback_wss response = (%s, %v)", fbOK, err)
	}
	if fallbackCount.Load() != 1 {
		t.Fatalf("OnFallbackWSS count = %d, want 1", fallbackCount.Load())
	}

	stopAgent()
	<-agentDone
}
