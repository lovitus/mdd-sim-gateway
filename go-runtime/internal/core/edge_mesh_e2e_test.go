package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/numberpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/signaling"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
	"github.com/pion/webrtc/v4"
)

// e2eCluster spins up a REAL in-process HTTPS/WSS Core stack:
// core.Server + agentlink.Server + agentmedia.Broker + hostedmedia.Service +
// signaling.Service + supervised turnrelay.Server + adminauth + accesscontrol +
// usageledger + providercontrol + providermessages + callhistory + linecatalog.
type e2eCluster struct {
	t           *testing.T
	dir         string
	agentToken  string
	mu          sync.Mutex
	now         time.Time
	auth        *adminauth.Manager
	access      *accesscontrol.Store
	ledger      *usageledger.Store
	gate        *accesscontrol.PolicyGate
	catalog     *linecatalog.Store
	messages    *providermessages.Store
	calls       *callhistory.Store
	replay      *events.Replay
	eventStore  *events.BoltStore
	agents      *agentlink.Server
	broker      *agentmedia.Broker
	turnMinter  *turnrelay.CredentialMinter
	turnServer  *turnrelay.Server
	sigSvc      *signaling.Service
	hostedMedia *hostedmedia.Service
	control     *providercontrol.Handler
	server      *Server
	tlsServer   *httptest.Server
	httpClient  *http.Client
	simPINCalls atomic.Int32
}

func (c *e2eCluster) nowUTC() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *e2eCluster) advance(d time.Duration) time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	t := c.now
	c.mu.Unlock()
	return t
}

func newE2ECluster(t *testing.T) *e2eCluster {
	t.Helper()
	dir := t.TempDir()
	c := &e2eCluster{
		t:          t,
		dir:        dir,
		agentToken: strings.Repeat("e", 48),
		now:        time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC),
	}

	authPath := filepath.Join(dir, "auth.json")
	rawCred, err := adminauth.MarshalBootstrapCredential("admin", []byte("OwnerE2E!2026"), c.agentToken, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, rawCred, 0o600); err != nil {
		t.Fatal(err)
	}
	c.auth, err = adminauth.NewManager(authPath, true, c.nowUTC)
	if err != nil {
		t.Fatal(err)
	}
	c.access, err = accesscontrol.Open(filepath.Join(dir, "access-control.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.access.Close() })
	if _, err := c.access.EnsureBootstrapOwner("admin"); err != nil {
		t.Fatal(err)
	}
	c.auth.SetPrincipalDirectory(c.access)

	c.ledger, err = usageledger.Open(filepath.Join(dir, "usage-ledger.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.ledger.Close() })
	c.gate = accesscontrol.NewPolicyGate(c.access, c.ledger, c.nowUTC)

	c.catalog, err = linecatalog.Open(filepath.Join(dir, "catalog.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.catalog.Close() })

	c.messages, err = providermessages.OpenStore(filepath.Join(dir, "messages.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.messages.Close() })

	c.calls, err = callhistory.Open(filepath.Join(dir, "calls.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.calls.Close() })

	c.eventStore, err = events.OpenBoltStore(filepath.Join(dir, "events.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.eventStore.Close() })
	c.replay, err = events.NewReplay(time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	c.agents, err = agentlink.NewServer(c.auth)
	if err != nil {
		t.Fatal(err)
	}
	c.broker, err = agentmedia.NewBroker(c.auth, time.Now, 64)
	if err != nil {
		t.Fatal(err)
	}

	c.turnMinter, err = turnrelay.NewCredentialMinter(strings.Repeat("t", 32), "mdd-e2e", nil, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	c.turnServer, err = turnrelay.Start(turnrelay.ServerConfig{
		Minter:        c.turnMinter,
		RelayAddress:  net.ParseIP("127.0.0.1"),
		ListenAddress: "127.0.0.1",
		UDPListenAddr: "127.0.0.1:0",
		Permission: turnrelay.PermissionConfig{
			DeniedIPs:            []net.IP{net.ParseIP("203.0.113.5")},
			AllowLoopbackForTest: true,
		},
	})
	if err != nil {
		t.Fatalf("start turnrelay: %v", err)
	}
	t.Cleanup(func() { _ = c.turnServer.Close() })
	// Recreate minter with the actual bound TURN UDP listener URL.
	c.turnMinter, err = turnrelay.NewCredentialMinter(
		strings.Repeat("t", 32), "mdd-e2e",
		[]string{"turn:" + c.turnServer.UDPAddr() + "?transport=udp"},
		time.Now,
	)
	if err != nil {
		t.Fatal(err)
	}
	// Restart turnServer bound to the final minter so auth matches seamlessly.
	_ = c.turnServer.Close()
	c.turnServer, err = turnrelay.Start(turnrelay.ServerConfig{
		Minter:        c.turnMinter,
		RelayAddress:  net.ParseIP("127.0.0.1"),
		ListenAddress: "127.0.0.1",
		UDPListenAddr: "127.0.0.1:0",
		Permission: turnrelay.PermissionConfig{
			DeniedIPs:            []net.IP{net.ParseIP("203.0.113.5")},
			AllowLoopbackForTest: true,
		},
	})
	if err != nil {
		t.Fatalf("restart turnrelay: %v", err)
	}
	t.Cleanup(func() { _ = c.turnServer.Close() })

	c.sigSvc, err = signaling.New(signaling.Config{
		Auth:   c.auth,
		Agents: c.agents,
		TURN:   c.turnServer,
		Now:    time.Now,
		OnHostPreflightReady: func(callID, mediaSessionID, _ string) {
			if c.hostedMedia != nil {
				c.hostedMedia.MarkWebRTCPreflightReady(callID, mediaSessionID)
			}
		},
		OnHostMediaLiveness: func(callID, mediaSessionID, transportTier string, at time.Time) {
			if c.hostedMedia != nil {
				c.hostedMedia.RecordWebRTCPeerLiveness(callID, mediaSessionID, transportTier, at)
			}
		},
		OnFallbackWSS: func(ctx context.Context, callID, mediaSessionID, principalID, reason string) (string, uint64, error) {
			return c.hostedMedia.FallbackToCoreWSSByCallID(ctx, callID, mediaSessionID, principalID, reason)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.agents.SetMediaSignalSink(c.sigSvc)

	c.hostedMedia, err = hostedmedia.New(hostedmedia.Config{
		Context:       t.Context(),
		Auth:          c.auth,
		Catalog:       c.catalog,
		Agents:        c.agents,
		Broker:        c.broker,
		Calls:         c.calls,
		Signaling:     c.sigSvc,
		TURN:          c.turnMinter,
		PolicyGate:    c.gate,
		Now:           time.Now,
		WatchdogEvery: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.hostedMedia.Close() })
	c.agents.SetOnAgentDisconnect(c.hostedMedia.OnAgentDisconnect)

	providers, err := mediaauth.NewProviderDirectoryWithClock(c.nowUTC, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	c.control, err = providercontrol.NewHandler(providers, c.catalog, nil,
		providercontrol.WithCallRecorder(c.calls),
		providercontrol.WithPolicyGate(c.gate),
	)
	if err != nil {
		t.Fatal(err)
	}
	coord := NewHostedCoordinator(c.agents, c.catalog, c.messages, c.nowUTC)
	coord.SetCallEventObserver(c.hostedMedia)
	c.agents.SetHostedLineAcceptor(coord)
	c.agents.SetTelephonyEventSink(coord)
	if err := c.control.BindHostedSMSDispatcher(coord); err != nil {
		t.Fatal(err)
	}

	msgAPI, err := providermessages.NewPublicHandler(c.messages)
	if err != nil {
		t.Fatal(err)
	}
	msgAPI.SetAccessResolver(func(r *http.Request) (*providermessages.AccessFilter, bool) {
		pc, ok := adminauth.PrincipalFromContext(r.Context())
		if !ok || pc.IsOwner() {
			return nil, false
		}
		grants, _, active, gErr := c.access.EffectiveGrants(pc.PrincipalID)
		if gErr != nil || !active {
			return &providermessages.AccessFilter{PrincipalID: pc.PrincipalID, Lines: map[string]providermessages.LineAccess{}}, true
		}
		lines := make(map[string]providermessages.LineAccess, len(grants))
		for lid, g := range grants {
			lines[lid] = providermessages.LineAccess{
				ReadReceivedSMS: g.Capabilities.ReadReceivedSMS,
				ViewHistory:     g.Capabilities.ViewHistory,
			}
		}
		return &providermessages.AccessFilter{PrincipalID: pc.PrincipalID, Lines: lines}, true
	})

	callAPI, err := callhistory.NewHandler(c.calls)
	if err != nil {
		t.Fatal(err)
	}
	callAPI.SetAccessResolver(func(r *http.Request) (*callhistory.AccessFilter, bool) {
		pc, ok := adminauth.PrincipalFromContext(r.Context())
		if !ok || pc.IsOwner() {
			return nil, false
		}
		grants, _, active, gErr := c.access.EffectiveGrants(pc.PrincipalID)
		if gErr != nil || !active {
			return &callhistory.AccessFilter{PrincipalID: pc.PrincipalID, Lines: map[string]callhistory.LineAccess{}}, true
		}
		lines := make(map[string]callhistory.LineAccess, len(grants))
		for lid, g := range grants {
			lines[lid] = callhistory.LineAccess{
				ViewHistory:         g.Capabilities.ViewHistory,
				ReceiveIncomingRing: g.Capabilities.Has(accesscontrol.CapReceiveIncomingRing),
			}
		}
		return &callhistory.AccessFilter{PrincipalID: pc.PrincipalID, Lines: lines}, true
	})

	accessAPI, err := accesscontrol.NewHandler(c.access)
	if err != nil {
		t.Fatal(err)
	}
	usageAPI, err := usageledger.NewHandler(c.ledger, func(principalID string) map[string]usageledger.QuotaLimits {
		out := map[string]usageledger.QuotaLimits{}
		grants, _, active, gErr := c.access.EffectiveGrants(principalID)
		if gErr != nil || !active {
			return out
		}
		for lid, g := range grants {
			out[lid] = g.UsageQuota
		}
		return out
	}, c.nowUTC)
	if err != nil {
		t.Fatal(err)
	}

	authAPI, err := adminauth.NewHandler(c.auth)
	if err != nil {
		t.Fatal(err)
	}
	callAdmissions, err := NewCallAdmissionsHandler(CallAdmissionsConfig{
		Auth: c.auth, Catalog: c.catalog, Hosted: c.hostedMedia,
		VoWiFiControl: c.control, Now: time.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	simPINStub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c.simPINCalls.Add(1)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	c.server = NewServer(c.replay, time.Now,
		WithAdminAuth(authAPI),
		WithManagementAuth(c.auth.Middleware),
		WithOwnerManagementAuth(c.auth.OwnerMiddleware),
		WithAccessControl(c.access, accessAPI),
		WithUsageLedger(c.ledger, usageAPI),
		WithBrowserControl(c.auth),
		WithAgentLink(c.agents),
		WithAgentFacts(c.agents),
		WithAgentMedia(c.broker),
		WithLineCatalog(c.catalog, nil),
		WithLineDiagnostics(c.eventStore),
		WithSIMPIN(simPINStub),
		WithProvision(simPINStub),
		WithExitRecovery(simPINStub),
		WithVoWiFiControl(c.control),
		WithMessages(c.messages, msgAPI),
		WithCallHistory(callAPI),
		WithHostedMedia(c.hostedMedia),
		WithCallAdmissions(callAdmissions),
		WithSignaling(c.sigSvc),
	)
	c.server.browserEvery = 20 * time.Millisecond

	c.access.OnRevocation(func(ev accesscontrol.RevocationEvent) {
		if ev.PrincipalDisabled {
			c.auth.RevokePrincipalSessions(ev.PrincipalID)
		}
		if ev.RevokeMedia {
			c.sigSvc.RevokePrincipalLine(ev.PrincipalID, ev.LineID)
			c.hostedMedia.RevokePrincipal(ev.PrincipalID, ev.LineID, ev.HangupActiveCalls)
		}
		c.server.NotifyStateChanged()
	})

	c.tlsServer = httptest.NewTLSServer(c.server)
	t.Cleanup(c.tlsServer.Close)
	c.httpClient = c.tlsServer.Client()
	return c
}

func (c *e2eCluster) wsURL(path string) string {
	return "wss" + strings.TrimPrefix(c.tlsServer.URL, "https") + path
}

func (c *e2eCluster) login(username, password string) authSession {
	c.t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req, _ := http.NewRequest(http.MethodPost, c.tlsServer.URL+"/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", c.tlsServer.URL)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.t.Fatalf("login %s err=%v", username, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		c.t.Fatalf("login %s status=%d body=%s", username, resp.StatusCode, string(raw))
	}
	var payload struct {
		CSRF string `json:"csrf"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return authSession{cookies: resp.Cookies(), csrf: payload.CSRF}
}

func (c *e2eCluster) doJSON(sess authSession, method, path string, body any) (*http.Response, []byte) {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, c.tlsServer.URL+path, reader)
	req.Header.Set("Origin", c.tlsServer.URL)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sess.csrf != "" && method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-MDD-CSRF-Token", sess.csrf)
	}
	for _, ck := range sess.cookies {
		req.AddCookie(ck)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s err=%v", method, path, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, raw
}

func (c *e2eCluster) dialSessionWS(sess authSession, path string) *websocket.Conn {
	c.t.Helper()
	hdr := http.Header{"Origin": {c.tlsServer.URL}}
	var parts []string
	for _, ck := range sess.cookies {
		parts = append(parts, ck.Name+"="+ck.Value)
	}
	hdr.Set("Cookie", strings.Join(parts, "; "))
	conn, _, err := websocket.Dial(c.t.Context(), c.wsURL(path), &websocket.DialOptions{
		HTTPClient:      c.httpClient,
		HTTPHeader:      hdr,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		c.t.Fatalf("dial %s err=%v", path, err)
	}
	c.t.Cleanup(func() { conn.CloseNow() })
	return conn
}

// simAgent runs a real agentlink.Client over wss:// against e2eCluster.
type simAgent struct {
	cluster          *e2eCluster
	agentID          string
	procGen          string
	cancel           context.CancelFunc
	done             chan struct{}
	connected        chan struct{}
	physicalMicOpens atomic.Int32
	smsExecCount     atomic.Int32
	dialExecCount    atomic.Int32

	mu           sync.Mutex
	pubRev       uint64
	lines        []agentlink.HostedLineFact
	wakeLines    chan struct{}
	ackLines     chan agentlink.HostedLineAck
	pendingEvs   []agentlink.TelephonyEvent
	wakeEvents   chan struct{}
	ackedEvents  chan string
	hangupLog  []string
	signalLog  []agentlink.MediaSignalMessage
	outSignals chan agentlink.MediaSignalMessage
	smsHook    func(agentlink.TelephonyRequest) *agentlink.TelephonyResponse
	answerHook func(agentlink.TelephonyRequest) *agentlink.TelephonyResponse
}

func (a *simAgent) AuthenticateAKA(_ context.Context, _ agentlink.AKARequest) agentlink.AKAResponse {
	return agentlink.AKAResponse{}
}

func (a *simAgent) HostedLineSnapshot(procGen string) (agentlink.HostedLineReport, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pubRev == 0 {
		return agentlink.HostedLineReport{}, false
	}
	return agentlink.HostedLineReport{
		SchemaVersion:       agentlink.SchemaVersion,
		ProcessGeneration:   procGen,
		PublicationRevision: a.pubRev,
		Lines:               append([]agentlink.HostedLineFact(nil), a.lines...),
	}, true
}

func (a *simAgent) HostedLineWake() <-chan struct{} { return a.wakeLines }

func (a *simAgent) HandleHostedLineAck(ack agentlink.HostedLineAck) {
	select {
	case a.ackLines <- ack:
	default:
	}
}

func (a *simAgent) PendingTelephonyEvents(_ time.Time, _ int) ([]agentlink.TelephonyEvent, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agentlink.TelephonyEvent(nil), a.pendingEvs...), nil
}

func (a *simAgent) AckTelephonyEvent(originEventID, coreMessageID string) error {
	a.mu.Lock()
	kept := a.pendingEvs[:0]
	for _, ev := range a.pendingEvs {
		if ev.OriginEventID != originEventID {
			kept = append(kept, ev)
		}
	}
	a.pendingEvs = kept
	a.mu.Unlock()
	select {
	case a.ackedEvents <- originEventID + ":" + coreMessageID:
	default:
	}
	return nil
}

func (a *simAgent) RejectTelephonyEvent(originEventID, code string) error {
	return a.AckTelephonyEvent(originEventID, "rejected:"+code)
}

func (a *simAgent) TelephonyEventWake() <-chan struct{} { return a.wakeEvents }

func (a *simAgent) HandleMediaSignal(_ context.Context, sig agentlink.MediaSignalMessage) {
	a.mu.Lock()
	a.signalLog = append(a.signalLog, sig)
	a.mu.Unlock()
	if sig.Kind == agentlink.MediaSignalPrepareWebRTC && sig.PreflightChallenge != "" {
		// Emit host-verified preflight_evidence echoing the exact preflight_challenge!
		reply := agentlink.MediaSignalMessage{
			SchemaVersion:      agentlink.SchemaVersion,
			SignalID:           "sig-pf-" + sig.SignalID,
			CallID:             sig.CallID,
			OperationID:        sig.OperationID,
			LineID:             sig.LineID,
			CardID:             sig.CardID,
			Fence:              sig.Fence,
			MediaSessionID:     sig.MediaSessionID,
			MediaEpoch:         sig.MediaEpoch,
			ICERestartEpoch:    sig.ICERestartEpoch,
			EndpointRole:       "host",
			Kind:               agentlink.MediaSignalPreflightEvidence,
			PreflightChallenge: sig.PreflightChallenge,
			PreflightReady:     true,
			TransportTier:      string(telephony.TransportWebRTCTURN),
			SelectedLocalType:  "relay",
			SelectedRemoteType: "relay",
			SentAt:             time.Now().UTC(),
		}
		select {
		case a.outSignals <- reply:
		default:
		}
	}
}

func (a *simAgent) OutboundMediaSignals() <-chan agentlink.MediaSignalMessage {
	return a.outSignals
}

func (a *simAgent) ExecuteTelephony(_ context.Context, req agentlink.TelephonyRequest) agentlink.TelephonyResponse {
	resp := agentlink.TelephonyResponse{
		SchemaVersion:  agentlink.SchemaVersion,
		RequestID:      "sim-req",
		OperationID:    req.OperationID,
		Action:         req.Action,
		LineID:         req.LineID,
		CardID:         req.CardID,
		Fence:          req.Fence,
		CallID:         req.CallID,
		MediaSessionID: req.MediaSessionID,
		Accepted:       true,
	}
	switch req.Action {
	case agentlink.TelephonySendSMS:
		a.smsExecCount.Add(1)
		a.mu.Lock()
		hook := a.smsHook
		a.mu.Unlock()
		if hook != nil {
			if custom := hook(req); custom != nil {
				return *custom
			}
		}
		resp.SMSResult = &telephony.SMSResult{
			OperationID:    telephony.OperationID(req.OperationID),
			MessageID:      telephony.MessageID(req.MessageID),
			PartsSubmitted: 1,
			PartsTotal:     1,
			DeliveryState:  "submitted",
		}
	case agentlink.TelephonyPrepareMedia:
		// Headless media bridge ONLY — physicalMicOpens stays 0!
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			hdr := http.Header{
				"Authorization":          {"Bearer " + a.cluster.agentToken},
				"X-MDD-Agent-ID":         {a.agentID},
				"X-MDD-Agent-Generation": {a.procGen},
				"X-MDD-Media-Session":    {req.MediaSessionID},
				"X-MDD-Media-Token":      {req.MediaToken},
			}
			conn, _, err := websocket.Dial(ctx, a.cluster.wsURL("/v1/agent/media/ws"), &websocket.DialOptions{
				HTTPClient:      a.cluster.httpClient,
				HTTPHeader:      hdr,
				CompressionMode: websocket.CompressionDisabled,
			})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			for {
				mt, frame, err := conn.Read(ctx)
				if err != nil {
					return
				}
				if mt == websocket.MessageBinary && len(frame) == hostedmedia.PCMFrameBytes {
					_ = conn.Write(ctx, websocket.MessageBinary, frame)
				}
			}
		}()
		resp.CallPhase = "preparing"
	case agentlink.TelephonyDial:
		a.dialExecCount.Add(1)
		exp := time.Now().UTC().Add(15 * time.Second)
		resp.CallPhase = "dialing"
		resp.LeaseExpiresAt = &exp
		resp.DialResult = &telephony.DialResult{
			OperationID:    telephony.OperationID(req.OperationID),
			CallID:         telephony.CallID(req.CallID),
			MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
			Code:           telephony.DialOutcomeAdmitted,
			Capabilities:   &telephony.VoiceCapabilities{DownlinkReady: true, UplinkReady: true},
		}
	case agentlink.TelephonyAnswer:
		a.mu.Lock()
		hook := a.answerHook
		a.mu.Unlock()
		if hook != nil {
			if custom := hook(req); custom != nil {
				return *custom
			}
		}
		exp := time.Now().UTC().Add(15 * time.Second)
		resp.CallPhase = "active"
		resp.LeaseExpiresAt = &exp
		resp.AnswerResult = &telephony.AnswerResult{
			OperationID:    telephony.OperationID(req.OperationID),
			CallID:         telephony.CallID(req.CallID),
			MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
			Code:           telephony.AnswerOutcomeAccepted,
			Capabilities:   &telephony.VoiceCapabilities{DownlinkReady: true, UplinkReady: true},
		}
	case agentlink.TelephonyRenewLease:
		exp := time.Now().UTC().Add(15 * time.Second)
		resp.LeaseExpiresAt = &exp
	case agentlink.TelephonyHangup:
		a.mu.Lock()
		a.hangupLog = append(a.hangupLog, req.LineID+":"+req.CallID)
		a.mu.Unlock()
		resp.CallPhase = "ended"
	case agentlink.TelephonyStopMedia:
		resp.CallPhase = "stopped"
	}
	return resp
}

func (c *e2eCluster) startAgent(agentID, procGen string, initialLines []agentlink.HostedLineFact) *simAgent {
	c.t.Helper()
	ctx, cancel := context.WithCancel(c.t.Context())
	ag := &simAgent{
		cluster:     c,
		agentID:     agentID,
		procGen:     procGen,
		cancel:      cancel,
		done:        make(chan struct{}),
		connected:   make(chan struct{}),
		pubRev:      1,
		lines:       append([]agentlink.HostedLineFact(nil), initialLines...),
		wakeLines:   make(chan struct{}, 8),
		ackLines:    make(chan agentlink.HostedLineAck, 16),
		wakeEvents:  make(chan struct{}, 8),
		ackedEvents: make(chan string, 16),
		outSignals:  make(chan agentlink.MediaSignalMessage, 16),
	}
	for i := range ag.lines {
		ag.lines[i].PublicationRevision = ag.pubRev
	}
	var connOnce sync.Once
	client := agentlink.Client{
		URL:   c.wsURL("/v1/agent/ws"),
		Token: c.agentToken,
		Hello: agentlink.Hello{
			SchemaVersion:     agentlink.SchemaVersion,
			AgentID:           agentID,
			ProcessGeneration: procGen,
		},
		HTTPClient:        c.httpClient,
		Authenticator:     ag,
		OperationTimeout:  10 * time.Second,
		HostedLines:       ag,
		HostedTelephony:   ag,
		HostedEvents:      ag,
		MediaSignals:      ag,
		HostedReportEvery: 5 * time.Second,
		Connected: func() {
			connOnce.Do(func() { close(ag.connected) })
		},
	}
	runErrCh := make(chan error, 1)
	go func() {
		defer close(ag.done)
		runErrCh <- client.Run(ctx)
	}()
	select {
	case <-ag.connected:
	case err := <-runErrCh:
		c.t.Fatalf("agent %s client.Run exited before connecting: %v", agentID, err)
	case <-time.After(5 * time.Second):
		c.t.Fatalf("agent %s failed to connect over wss://", agentID)
	}
	// Wait for initial hosted line ack if lines were published.
	select {
	case <-ag.ackLines:
	case <-time.After(5 * time.Second):
		c.t.Fatalf("agent %s did not receive initial HostedLineAck", agentID)
	}
	c.t.Cleanup(func() { ag.stop() })
	return ag
}

func (a *simAgent) updateLines(lines []agentlink.HostedLineFact) agentlink.HostedLineAck {
	a.cluster.t.Helper()
	a.mu.Lock()
	a.pubRev++
	rev := a.pubRev
	cloned := append([]agentlink.HostedLineFact(nil), lines...)
	for i := range cloned {
		cloned[i].PublicationRevision = rev
	}
	a.lines = cloned
	a.mu.Unlock()
	select {
	case a.wakeLines <- struct{}{}:
	default:
	}
	select {
	case ack := <-a.ackLines:
		return ack
	case <-time.After(5 * time.Second):
		a.cluster.t.Fatalf("agent %s timed out waiting for HostedLineAck rev=%d", a.agentID, rev)
		return agentlink.HostedLineAck{}
	}
}

func (a *simAgent) emitEvent(ev agentlink.TelephonyEvent) string {
	a.cluster.t.Helper()
	a.mu.Lock()
	a.pendingEvs = append(a.pendingEvs, ev)
	a.mu.Unlock()
	select {
	case a.wakeEvents <- struct{}{}:
	default:
	}
	select {
	case ack := <-a.ackedEvents:
		return ack
	case <-time.After(5 * time.Second):
		a.cluster.t.Fatalf("agent %s timed out waiting for TelephonyEvent ack %s", a.agentID, ev.OriginEventID)
		return ""
	}
}

func (a *simAgent) stop() {
	a.cancel()
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
	}
	if a.cluster != nil && a.cluster.agents != nil {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			st, connected := a.cluster.agents.Status(a.agentID)
			if !connected || st.ProcessGeneration != a.procGen {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func makeHostedFact(cardID, providerKind, runtimeID, runtimeGen, name, msisdn string, smsReady, voiceReady bool, blocking string) agentlink.HostedLineFact {
	lid, _ := hosted.CanonicalLineID(cardID)
	return agentlink.HostedLineFact{
		LineID:                    lid,
		CardID:                    cardID,
		ProviderKind:              providerKind,
		RuntimeID:                 runtimeID,
		RuntimeGeneration:         runtimeGen,
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		PublicationRevision:       1,
		DisplayName:               name,
		MSISDN:                    msisdn,
		HostLabel:                 runtimeID + "-host",
		PresenceState:             string(hosted.PresenceReady),
		SMSReady:                  smsReady,
		VoiceReady:                voiceReady,
		BlockingReason:            blocking,
		TTLSeconds:                30,
	}
}

func (c *e2eCluster) prepareAndPassWSSCanary(sess authSession, reqBody map[string]any) (hostedmedia.PrepareResult, *websocket.Conn) {
	c.t.Helper()
	r, b := c.doJSON(sess, http.MethodPost, "/v1/calls/admissions", reqBody)
	if r.StatusCode != http.StatusCreated {
		c.t.Fatalf("POST /v1/calls/admissions status=%d body=%s", r.StatusCode, string(b))
	}
	var prep hostedmedia.PrepareResult
	if err := json.Unmarshal(b, &prep); err != nil {
		c.t.Fatal(err)
	}
	ws := c.dialSessionWS(sess, prep.WSPath)
	_ = wsjson.Write(c.t.Context(), ws, map[string]any{
		"type": "browser.media.hello", "version": 1, "session_id": prep.MediaSessionID, "ticket": prep.InitialTicket,
	})
	var challenge string
	helloCtx, cancelHello := context.WithTimeout(c.t.Context(), 5*time.Second)
	defer cancelHello()
	for challenge == "" {
		mt, raw, err := ws.Read(helloCtx)
		if err != nil {
			c.t.Fatalf("canary hello read: %v", err)
		}
		if mt != websocket.MessageText {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if ch, ok := m["challenge"].(string); ok && ch != "" {
			challenge = ch
		}
	}
	tone := make([]byte, hostedmedia.PCMFrameBytes)
	for i := 0; i < hostedmedia.PCMFrameBytes/2; i++ {
		v := int16(12000 * math.Sin(2*math.Pi*1000*float64(i)/8000.0))
		binary.LittleEndian.PutUint16(tone[i*2:], uint16(v))
	}
	for i := 0; i < 6; i++ {
		_ = ws.Write(c.t.Context(), websocket.MessageBinary, tone)
	}
	_ = wsjson.Write(c.t.Context(), ws, map[string]any{
		"type": "browser.media.evidence", "version": 1, "challenge": challenge,
		"capture_callbacks": 4, "playback_callbacks": 4, "played_frames": 4,
	})
	readyCtx, cancel := context.WithTimeout(c.t.Context(), 5*time.Second)
	defer cancel()
	for {
		mt, raw, err := ws.Read(readyCtx)
		if err != nil {
			c.t.Fatalf("waiting browser.media.ready: %v", err)
		}
		if mt == websocket.MessageText && strings.Contains(string(raw), `"browser.media.ready"`) {
			break
		}
	}
	return prep, ws
}

type e2eAudioStub struct {
	fmt    telephony.AudioFormat
	uplink chan []byte
	down   atomic.Int64
	closed atomic.Bool
}

func newE2EAudioStub() *e2eAudioStub {
	return &e2eAudioStub{fmt: telephony.PCM8kMono20ms(), uplink: make(chan []byte, 64)}
}
func (a *e2eAudioStub) Format() telephony.AudioFormat { return a.fmt }
func (a *e2eAudioStub) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case f, ok := <-a.uplink:
		if !ok {
			return nil, context.Canceled
		}
		return f, nil
	}
}
func (a *e2eAudioStub) WriteDownlinkFrame([]byte) error {
	a.down.Add(1)
	return nil
}
func (a *e2eAudioStub) Close() error {
	if a.closed.CompareAndSwap(false, true) {
		close(a.uplink)
	}
	return nil
}

// TestEdgeMesh20Counterexamples verifies ALL 20 governing behavioral
// counterexamples from docs/decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md §6
// end-to-end across a real in-process HTTPS/WSS Core + AgentLink + HostedMedia +
// Signaling + TURN + WebRTC + AccessControl + NumberPolicy + UsageLedger stack.
func TestEdgeMesh20Counterexamples(t *testing.T) {
	t.Run("01_DuplicateLiveSIMAcrossTwoHostsConflict", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const dupCard = "8901260000000001001"
		dupLineID, _ := hosted.CanonicalLineID(dupCard)

		c.startAgent("win-host-1", "gen-w1", []agentlink.HostedLineFact{
			makeHostedFact(dupCard, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w1", "rgen-1", "Dup Win", "+14155550101", true, true, ""),
		})
		c.startAgent("android-host-1", "gen-a1", []agentlink.HostedLineFact{
			makeHostedFact(dupCard, string(telephony.ProviderAndroidLocalVoWiFi), "rt-a1", "rgen-1", "Dup Android", "+14155550101", true, true, ""),
		})

		snap, err := c.server.buildBrowserSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		var found *HostedLineProjection
		for i := range snap.HostedLines {
			if snap.HostedLines[i].LineID == dupLineID {
				found = &snap.HostedLines[i]
			}
		}
		if found == nil || found.PresenceState != string(hosted.PresenceConflict) || found.BlockingReason != "card_identity_ambiguous" || found.SMSReady || found.VoiceReady {
			t.Fatalf("expected fail-closed conflict on duplicate ICCID, got %+v", found)
		}
		r, b := c.doJSON(owner, http.MethodPost, "/v1/lines/"+dupLineID+"/vowifi/messages/send", map[string]any{
			"recipient": "+14155550199", "body": "should fail",
			"expected_card_id": dupCard, "operation_id": "op-dup-1", "message_id": "msg-dup-1",
		})
		if r.StatusCode != http.StatusConflict || !strings.Contains(string(b), "card_identity_ambiguous") {
			t.Fatalf("expected 409 card_identity_ambiguous, got %d %s", r.StatusCode, string(b))
		}
	})

	t.Run("02_HostOnlyHardwareMutationBlockedNoAPDU", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001002"
		lineID, _ := hosted.CanonicalLineID(cardID)
		c.startAgent("win-host-2", "gen-w2", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w2", "rgen-2", "HostOnly Line", "+14155550102", true, true, ""),
		})

		for _, tc := range []struct {
			path string
			body any
		}{
			{"/v1/sim-pin", map[string]any{"card_id": cardID, "action": "status"}},
			{"/v1/provision", map[string]any{"line_id": lineID, "card_id": cardID}},
			{"/v1/lines/" + lineID + "/recovery", map[string]any{}},
		} {
			r, b := c.doJSON(owner, http.MethodPost, tc.path, tc.body)
			if r.StatusCode != http.StatusForbidden {
				t.Fatalf("%s on host_only expected 403, got %d %s", tc.path, r.StatusCode, string(b))
			}
		}
		if c.simPINCalls.Load() != 0 {
			t.Fatalf("host_only guard leaked %d hardware mutation calls", c.simPINCalls.Load())
		}
	})

	t.Run("03_AgentReconnectNewProcessGenerationInvalidatesStaleGrants", func(t *testing.T) {
		c := newE2ECluster(t)
		const cardID = "8901260000000001003"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag1 := c.startAgent("win-host-3", "proc-gen-old", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w3", "rgen-1", "Reconn Line", "+14155550103", true, true, ""),
		})
		ag1.stop()

		c.startAgent("win-host-3", "proc-gen-new", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w3", "rgen-2", "Reconn Line", "+14155550103", true, true, ""),
		})

		// Stale ProcessGeneration MUST be rejected with generation_mismatch.
		_, err := c.agents.ExecuteHostedTelephony(t.Context(), "win-host-3", "proc-gen-old", agentlink.TelephonyRequest{
			SchemaVersion: agentlink.SchemaVersion,
			OperationID:   "op-stale-gen",
			Action:        agentlink.TelephonySendSMS,
			LineID:        lineID,
			CardID:        cardID,
			Fence: agentlink.TelephonyExecutionFence{
				AgentID: "win-host-3", ProcessGeneration: "proc-gen-old", RuntimeID: "rt-w3", RuntimeGeneration: "rgen-1",
				ReaderOwnershipGeneration: 1, SIMSessionGeneration: 1, CardID: cardID, PublicationRevision: 1,
			},
			MessageID: "msg-stale-gen",
			Recipient: "+14155550199",
			Body:      "stale",
		})
		if err == nil {
			t.Fatal("expected stale ProcessGeneration execution to fail")
		}
		// Fresh ProcessGeneration succeeds!
		resp, err := c.agents.ExecuteHostedTelephony(t.Context(), "win-host-3", "proc-gen-new", agentlink.TelephonyRequest{
			SchemaVersion: agentlink.SchemaVersion,
			OperationID:   "op-fresh-gen",
			Action:        agentlink.TelephonySendSMS,
			LineID:        lineID,
			CardID:        cardID,
			Fence: agentlink.TelephonyExecutionFence{
				AgentID: "win-host-3", ProcessGeneration: "proc-gen-new", RuntimeID: "rt-w3", RuntimeGeneration: "rgen-2",
				ReaderOwnershipGeneration: 1, SIMSessionGeneration: 1, CardID: cardID, PublicationRevision: 1,
			},
			MessageID: "msg-fresh-gen",
			Recipient: "+14155550199",
			Body:      "fresh",
		})
		if err != nil || !resp.Accepted {
			t.Fatalf("fresh ProcessGeneration failed: resp=%+v err=%v", resp, err)
		}
	})

	t.Run("04_DelayedReportFromPriorSIMInsertionPreservesHistoryWithoutRestoringAvailability", func(t *testing.T) {
		c := newE2ECluster(t)
		const cardID = "8901260000000001004"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-4", "gen-w4", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w4", "rgen-old-sim", "Delayed Line", "+14155550104", true, true, ""),
		})

		// Withdraw line -> availability becomes offline.
		ag.updateLines(nil)

		// Delayed SMS event arrives from the prior SIM insertion.
		ag.emitEvent(agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion,
			OriginEventID: "orig-delayed-sim-1",
			Kind:          agentlink.TelephonyEventSMSReceived,
			LineID:        lineID,
			CardID:        cardID,
			ProviderKind:  string(telephony.ProviderWindowsLocalVoWiFi),
			Fence: agentlink.TelephonyExecutionFence{
				AgentID: "win-host-4", ProcessGeneration: "gen-w4", RuntimeID: "rt-w4", RuntimeGeneration: "rgen-old-sim",
				ReaderOwnershipGeneration: 1, SIMSessionGeneration: 1, CardID: cardID, PublicationRevision: 1,
			},
			ObservedAt: c.nowUTC().Add(-2 * time.Minute),
			MessageID:  "delayed-msg-1",
			Sender:     "+14155550199",
			Body:       "Historical delayed SMS",
		})

		// History MUST be preserved, while availability MUST remain offline!
		msgs, err := c.messages.List(lineID, 10)
		if err != nil || len(msgs) != 1 || msgs[0].Body != "Historical delayed SMS" {
			t.Fatalf("delayed historical SMS lost: msgs=%+v err=%v", msgs, err)
		}
		snap, err := c.server.buildBrowserSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		for _, hl := range snap.HostedLines {
			if hl.LineID == lineID && (hl.PresenceState != string(hosted.PresenceOffline) || hl.SMSReady || hl.VoiceReady) {
				t.Fatalf("delayed event erroneously restored line availability: %+v", hl)
			}
		}
	})

	t.Run("05_LostSMSResponsePersistsUncertainZeroAutoResend", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001005"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-5", "gen-w5", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w5", "rgen-5", "Uncertain SMS", "+14155550105", true, true, ""),
		})
		ag.smsHook = func(req agentlink.TelephonyRequest) *agentlink.TelephonyResponse {
			return &agentlink.TelephonyResponse{
				SchemaVersion: agentlink.SchemaVersion, RequestID: "req-u", OperationID: req.OperationID,
				Action: req.Action, LineID: req.LineID, CardID: req.CardID, Fence: req.Fence,
				Accepted: true,
				SMSResult: &telephony.SMSResult{
					OperationID:        telephony.OperationID(req.OperationID),
					MessageID:          telephony.MessageID("msg-uncertain-1"),
					PartsTotal:         1,
					PossiblyDispatched: true,
					DeliveryState:      "uncertain",
					ErrorCode:          "sms_dispatch_uncertain",
				},
			}
		}

		body := map[string]any{
			"recipient": "+14155550155", "body": "Pay check",
			"expected_card_id": cardID, "operation_id": "op-uncertain-1", "message_id": "msg-uncertain-1",
		}
		r1, b1 := c.doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/messages/send", body)
		if r1.StatusCode != http.StatusAccepted || !strings.Contains(string(b1), `"possibly_dispatched":true`) {
			t.Fatalf("expected 202 possibly_dispatched=true, got %d %s", r1.StatusCode, string(b1))
		}
		// Replay exact OperationID -> returns persisted uncertain receipt with ZERO second send!
		r2, b2 := c.doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/messages/send", body)
		if r2.StatusCode != http.StatusAccepted || !strings.Contains(string(b2), `"possibly_dispatched":true`) {
			t.Fatalf("replay expected 202 uncertain, got %d %s", r2.StatusCode, string(b2))
		}
		if ag.smsExecCount.Load() != 1 {
			t.Fatalf("lost-response replay triggered %d paid sends, want 1", ag.smsExecCount.Load())
		}
	})

	t.Run("06_PartialMultipartSMSFailurePreservesPerPartReceiptsZeroAutoRetry", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001006"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-6", "gen-w6", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w6", "rgen-6", "Multipart SMS", "+14155550106", true, true, ""),
		})
		ag.smsHook = func(req agentlink.TelephonyRequest) *agentlink.TelephonyResponse {
			return &agentlink.TelephonyResponse{
				SchemaVersion: agentlink.SchemaVersion, RequestID: "req-mp", OperationID: req.OperationID,
				Action: req.Action, LineID: req.LineID, CardID: req.CardID, Fence: req.Fence,
				Accepted: true,
				SMSResult: &telephony.SMSResult{
					OperationID:    telephony.OperationID(req.OperationID),
					MessageID:      telephony.MessageID("msg-mp-1"),
					PartsSubmitted: 1,
					PartsTotal:     3,
					PartialFailure: true,
					DeliveryState:  "partial_failure",
					ErrorCode:      "sms_partial_failure",
					Parts: []telephony.SMSPartReceipt{
						{PartIndex: 0, Submitted: true, Reference: "ref-1", DeliveryState: "submitted"},
						{PartIndex: 1, Submitted: false, ErrorCode: "sip_503", DeliveryState: "failed"},
						{PartIndex: 2, Submitted: false, ErrorCode: "not_sent", DeliveryState: "failed"},
					},
				},
			}
		}

		body := map[string]any{
			"recipient": "+14155550166", "body": strings.Repeat("long-multipart-body-", 15),
			"expected_card_id": cardID, "operation_id": "op-mp-1", "message_id": "msg-mp-1",
		}
		r1, b1 := c.doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/messages/send", body)
		if !strings.Contains(string(b1), `"partial_failure":true`) || !strings.Contains(string(b1), `"parts_submitted":1`) || !strings.Contains(string(b1), `"parts_total":3`) {
			t.Fatalf("multipart partial failure receipts missing: status=%d body=%s", r1.StatusCode, string(b1))
		}
		_, _ = c.doJSON(owner, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/messages/send", body)
		if ag.smsExecCount.Load() != 1 {
			t.Fatalf("partial multipart replay triggered %d sends, want 1", ag.smsExecCount.Load())
		}
	})

	t.Run("07_SimultaneousMultiClientIncomingAnswerAtomicElection", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001007"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-7", "gen-w7", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w7", "rgen-7", "Race Ring", "+14155550107", true, true, ""),
		})

		// Emit live ringing incoming call.
		ag.emitEvent(agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion, OriginEventID: "inc-race-1",
			Kind: agentlink.TelephonyEventIncomingCall, LineID: lineID, CardID: cardID,
			ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
			Fence: agentlink.TelephonyExecutionFence{
				AgentID: "win-host-7", ProcessGeneration: "gen-w7", RuntimeID: "rt-w7", RuntimeGeneration: "rgen-7",
				ReaderOwnershipGeneration: 1, SIMSessionGeneration: 1, CardID: cardID, PublicationRevision: 1,
			},
			ObservedAt: time.Now().UTC(),
			CallID:     "call-inc-race-1", IncomingEventID: "inc-race-1", Caller: "+14155550777", Callee: "+14155550107", CallState: "ringing_in",
		})

		// Two browser clients prepare + pass canary concurrently.
		prep1, ws1 := c.prepareAndPassWSSCanary(owner, map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "in", "incoming_event_id": "inc-race-1", "call_id": "call-inc-race-1",
			"preferred_transports": []string{"core_wss"},
		})
		defer ws1.CloseNow()
		prep2, ws2 := c.prepareAndPassWSSCanary(owner, map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "in", "incoming_event_id": "inc-race-1", "call_id": "call-inc-race-1",
			"preferred_transports": []string{"core_wss"},
		})
		defer ws2.CloseNow()

		// Race commit simultaneously!
		var wg sync.WaitGroup
		type res struct {
			status int
			body   string
			prep   hostedmedia.PrepareResult
		}
		results := make([]res, 2)
		preps := []hostedmedia.PrepareResult{prep1, prep2}
		startBarrier := make(chan struct{})
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startBarrier
				r, b := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+preps[idx].AdmissionID+"/commit", map[string]any{
					"action": "answer", "operation_id": "op-ans-" + preps[idx].AdmissionID,
					"owner_lease_id": preps[idx].OwnerLeaseID, "incoming_event_id": "inc-race-1",
				})
				results[idx] = res{status: r.StatusCode, body: string(b), prep: preps[idx]}
			}(i)
		}
		close(startBarrier)
		wg.Wait()

		var winner, loser *res
		for i := range results {
			if results[i].status == http.StatusOK {
				winner = &results[i]
			} else if results[i].status == http.StatusConflict {
				loser = &results[i]
			}
		}
		if winner == nil || loser == nil {
			t.Fatalf("expected exactly 1 winner (200) & 1 loser (409), got %+v", results)
		}
		// Loser cleans up only its local admission (DELETE returns 200/204 or 404 if already auto-cleaned); winner's call MUST NOT be hung up!
		dr, _ := c.doJSON(owner, http.MethodDelete, "/v1/calls/admissions/"+loser.prep.AdmissionID, nil)
		if dr.StatusCode != http.StatusNoContent && dr.StatusCode != http.StatusOK && dr.StatusCode != http.StatusNotFound {
			t.Fatalf("loser cleanup status=%d", dr.StatusCode)
		}
		// Winner admission remains alive while loser admission is gone!
		if wr, _ := c.doJSON(owner, http.MethodGet, "/v1/calls/admissions/"+winner.prep.AdmissionID, nil); wr.StatusCode != http.StatusOK {
			t.Fatalf("winner admission disappeared after loser cleanup: status=%d", wr.StatusCode)
		}
		// Loser attempting hangup with wrong lease MUST be rejected without hanging up winner!
		hr, _ := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+winner.prep.AdmissionID+"/actions", map[string]any{
			"action": "hangup", "operation_id": "op-rogue-hangup", "owner_lease_id": loser.prep.OwnerLeaseID,
		})
		if hr.StatusCode != http.StatusForbidden {
			t.Fatalf("loser hangup with wrong lease expected 403, got %d", hr.StatusCode)
		}
		ag.mu.Lock()
		hangups := append([]string(nil), ag.hangupLog...)
		ag.mu.Unlock()
		if len(hangups) != 0 {
			t.Fatalf("loser erroneously hung up winner's call: %v", hangups)
		}
	})

	t.Run("08_LocalHostUserAnswersBeforeRemoteReservation", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001008"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-8", "gen-w8", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w8", "rgen-8", "LocalAns Line", "+14155550108", true, true, ""),
		})
		ag.answerHook = func(req agentlink.TelephonyRequest) *agentlink.TelephonyResponse {
			return &agentlink.TelephonyResponse{
				SchemaVersion: agentlink.SchemaVersion, RequestID: "req-ae", OperationID: req.OperationID,
				Action: req.Action, LineID: req.LineID, CardID: req.CardID, Fence: req.Fence,
				CallID: req.CallID, Accepted: false,
				AnswerResult: &telephony.AnswerResult{
					OperationID:    telephony.OperationID(req.OperationID),
					CallID:         telephony.CallID(req.CallID),
					MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
					Code:           telephony.AnswerOutcomeAnsweredElsewhere,
				},
				Failure: &agentlink.RemoteError{Kind: "conflict", Code: "answered_elsewhere"},
			}
		}

		ag.emitEvent(agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion, OriginEventID: "inc-local-1",
			Kind: agentlink.TelephonyEventIncomingCall, LineID: lineID, CardID: cardID,
			ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
			Fence: agentlink.TelephonyExecutionFence{
				AgentID: "win-host-8", ProcessGeneration: "gen-w8", RuntimeID: "rt-w8", RuntimeGeneration: "rgen-8",
				ReaderOwnershipGeneration: 1, SIMSessionGeneration: 1, CardID: cardID, PublicationRevision: 1,
			},
			ObservedAt: time.Now().UTC(),
			CallID:     "call-local-1", IncomingEventID: "inc-local-1", Caller: "+14155550888", Callee: "+14155550108", CallState: "ringing_in",
		})
		prep, ws := c.prepareAndPassWSSCanary(owner, map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "in", "incoming_event_id": "inc-local-1", "call_id": "call-local-1",
			"preferred_transports": []string{"core_wss"},
		})
		defer ws.CloseNow()

		r, b := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/commit", map[string]any{
			"action": "answer", "operation_id": "op-late-ans", "owner_lease_id": prep.OwnerLeaseID, "incoming_event_id": "inc-local-1",
		})
		if r.StatusCode != http.StatusConflict || !strings.Contains(string(b), "answered_elsewhere") {
			t.Fatalf("expected 409 answered_elsewhere, got %d %s", r.StatusCode, string(b))
		}
		snap, err := c.server.buildBrowserSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		for _, hc := range snap.HostedCalls {
			if hc.IncomingEventID == "inc-local-1" && (!hc.AnsweredElsewhere || hc.Actionable) {
				t.Fatalf("expected answered_elsewhere=true actionable=false in snapshot, got %+v", hc)
			}
		}
	})

	t.Run("09_WebRTCFailureAfterAdmissionBoundedICERestartAndZeroRedialFallbackWSS", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001009"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-9", "gen-w9", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w9", "rgen-9", "WebRTC Line", "+14155550109", true, true, ""),
		})

		// 1. Prepare WebRTC admission (peer_encryption_required=false so fallback_wss is permitted).
		r, b := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions", map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550199",
			"preferred_transports": []string{"webrtc_turn", "core_wss"},
		})
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("prepare WebRTC status=%d body=%s", r.StatusCode, string(b))
		}
		var prep hostedmedia.PrepareResult
		_ = json.Unmarshal(b, &prep)

		// Connect caller signaling WS & trigger host-verified preflight_evidence!
		sigWS := c.dialSessionWS(owner, prep.SignalingWSPath)
		_ = wsjson.Write(t.Context(), sigWS, map[string]any{
			"type": "signaling.auth", "version": 1, "grant": prep.SignalingGrant,
		})
		// Read signaling.ready + host preflight_evidence (forwarded via simAgent.HandleMediaSignal).
		readCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		for i := 0; i < 2; i++ {
			var msg map[string]any
			if err := wsjson.Read(readCtx, sigWS, &msg); err != nil {
				t.Fatalf("signaling read %d: %v", i, err)
			}
		}
		// Commit dial (zero Core-WSS needed — H1 host-verified WebRTC preflight!).
		cr, cb := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/commit", map[string]any{
			"action": "dial", "operation_id": "op-webrtc-dial-9", "owner_lease_id": prep.OwnerLeaseID, "callee": "+14155550199",
		})
		if cr.StatusCode != http.StatusOK {
			t.Fatalf("WebRTC commit failed: %d %s", cr.StatusCode, string(cb))
		}

		// Send bounded ICE restart over signaling WS -> preserves CallID & OperationID.
		_ = wsjson.Write(t.Context(), sigWS, map[string]any{
			"type": "signaling.ice_restart", "version": 1, "reason": "network_switch",
		})

		// Trigger zero-redial fallback_wss -> rotates media_session_id & bumps media_epoch WITHOUT second TelephonyDial!
		fr, fb := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/actions", map[string]any{
			"action": "fallback_wss", "operation_id": "op-fb-9", "owner_lease_id": prep.OwnerLeaseID,
		})
		if fr.StatusCode != http.StatusOK {
			t.Fatalf("fallback_wss failed: %d %s", fr.StatusCode, string(fb))
		}
		var fbRes hostedmedia.ActionResult
		_ = json.Unmarshal(fb, &fbRes)
		if fbRes.CallID != prep.CallID || fbRes.OperationID != "op-webrtc-dial-9" || fbRes.MediaEpoch < 2 || fbRes.TransportTier != telephony.TransportCoreWSS || fbRes.WSPath == "" || fbRes.InitialTicket == "" || fbRes.Code != "fallback_wss_ready" {
			t.Fatalf("unexpected fallback_wss result: %+v", fbRes)
		}
		if ag.dialExecCount.Load() != 1 {
			t.Fatalf("fallback_wss triggered %d carrier dials, want strictly 1 (zero redial!)", ag.dialExecCount.Load())
		}

		// Hangup clean before testing peer_encryption_required=true fail-closed fallback block.
		_, _ = c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/actions", map[string]any{
			"action": "hangup", "operation_id": "op-hu-9", "owner_lease_id": prep.OwnerLeaseID,
		})

		// 2. With peer_encryption_required=true, fallback_wss MUST fail closed with 403 peer_encryption_required!
		r2, b2 := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions", map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550199", "peer_encryption_required": true,
			"preferred_transports": []string{"webrtc_turn"},
		})
		if r2.StatusCode != http.StatusCreated {
			t.Fatalf("prepare encrypted WebRTC status=%d body=%s", r2.StatusCode, string(b2))
		}
		var prepEnc hostedmedia.PrepareResult
		_ = json.Unmarshal(b2, &prepEnc)
		fr2, fb2 := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+prepEnc.AdmissionID+"/actions", map[string]any{
			"action": "fallback_wss", "operation_id": "op-fb-blocked", "owner_lease_id": prepEnc.OwnerLeaseID,
		})
		if fr2.StatusCode != http.StatusForbidden || !strings.Contains(string(fb2), "peer_encryption_required") {
			t.Fatalf("expected 403 peer_encryption_required on downgrade, got %d %s", fr2.StatusCode, string(fb2))
		}
	})

	t.Run("10_CoreDisconnectDuringDirectP2PCallHostWatchdogAndCoreQuarantine", func(t *testing.T) {
		// Part A: Host-side callsafety.HostLeaseGuard terminates OwnerScopeRemoteCore at T+15s while exempting OwnerScopeLocalUser!
		guard := callsafety.NewHostLeaseGuard()
		t0 := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
		remoteLease := guard.IssueRemoteLease("call-p2p-10", "op-10", "ms-10", "win-host-10", "gen-10", "hosted-10", callsafety.PhaseActive, t0)
		remoteLease = guard.RecordPeerMedia(remoteLease, t0)
		if dec := guard.Evaluate(remoteLease, t0.Add(14*time.Second)); dec.Action != callsafety.ActionNone {
			t.Fatalf("premature hangup at T+14s: %+v", dec)
		}
		if dec := guard.Evaluate(remoteLease, t0.Add(15*time.Second)); dec.Action != callsafety.ActionPhysicalCarrierHangup {
			t.Fatalf("expected ActionPhysicalCarrierHangup at T+15s, got %+v", dec)
		}
		localLease := callsafety.HostCallLease{
			CallID: "call-local-offline", OwnerScope: callsafety.OwnerScopeLocalUser,
			Phase: callsafety.PhaseActive, CreatedAt: t0, ActivatedAt: t0,
		}
		if dec := guard.Evaluate(localLease, t0.Add(2*time.Minute)); dec.Action != callsafety.ActionNone {
			t.Fatalf("local offline user call MUST be exempt from Core disconnect kill: %+v", dec)
		}

		// Part B: Core-side Agent disconnect during active call quarantines line as ending_unknown (M1)!
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001010"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-10", "gen-w10", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w10", "rgen-10", "Quarantine Line", "+14155550110", true, true, ""),
		})
		prep, ws := c.prepareAndPassWSSCanary(owner, map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550110", "preferred_transports": []string{"core_wss"},
		})
		defer ws.CloseNow()
		cr, cb := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/commit", map[string]any{
			"action": "dial", "operation_id": "op-q-10", "owner_lease_id": prep.OwnerLeaseID, "callee": "+14155550110",
		})
		if cr.StatusCode != http.StatusOK {
			t.Fatalf("commit failed: %d %s", cr.StatusCode, string(cb))
		}
		// Drop Agent link abruptly mid-call!
		ag.stop()
		// Wait briefly for Core disconnect handler to quarantine the line AND persist callhistory status="ending_unknown".
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if c.hostedMedia.LineQuarantined(lineID) {
				if recs, _ := c.calls.List(lineID, 5); len(recs) > 0 && recs[0].Status == "ending_unknown" {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !c.hostedMedia.LineQuarantined(lineID) {
			t.Fatal("expected Core to quarantine active line as ending_unknown after abrupt Agent disconnect")
		}
		if err := c.hostedMedia.UpdateBusy(); err == nil {
			t.Fatal("expected UpdateBusy() to block while line is quarantined in ending_unknown")
		}
		recs, _ := c.calls.List(lineID, 5)
		if len(recs) == 0 || recs[0].Status != "ending_unknown" {
			t.Fatalf("expected callhistory status=ending_unknown, got %+v", recs)
		}
	})

	t.Run("11_EndingUnknownQuarantine3sProbesAnd45sHardCeilingAnchoredAtT0", func(t *testing.T) {
		rec := callsafety.NewQuarantineReconciler()
		t0 := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)

		// Path A: Early confirmed physical idle heals immediately to EndedReconciled + Ready.
		q1 := rec.EnterFromPeerLoss("call-11a", "hdl-11a", "line-11", "ag-11", "gen-11", t0, t0.Add(15*time.Second))
		q1, d1 := rec.Step(q1, t0.Add(15*time.Second))
		if d1.Action != callsafety.ActionProbeCarrierIdle {
			t.Fatalf("expected immediate ActionProbeCarrierIdle at T+15s, got %+v", d1)
		}
		q1, _ = rec.ObserveProbe(q1, callsafety.CarrierProbeStillActive, t0.Add(15*time.Second))
		// Next probe strictly 3s later at T+18s!
		if _, dWait := rec.Step(q1, t0.Add(17*time.Second)); dWait.Action != callsafety.ActionNone {
			t.Fatalf("expected wait at T+17s before 3s cadence, got %+v", dWait)
		}
		q1, d2 := rec.Step(q1, t0.Add(18*time.Second))
		if d2.Action != callsafety.ActionProbeCarrierIdle {
			t.Fatalf("expected 3s probe at T+18s, got %+v", d2)
		}
		q1, _ = rec.ObserveProbe(q1, callsafety.CarrierProbeIdle, t0.Add(18*time.Second))
		if q1.State != callsafety.EndedReconciled || q1.LineStatus != callsafety.Ready || q1.DiagnosticCode != callsafety.DiagnosticTerminationReconciledIdle {
			t.Fatalf("expected early idle self-heal, got %+v", q1)
		}

		// Path B: Wedged handle hits 45s hard ceiling anchored at T+0 (NOT T+15+45=T+60s!) -> ActionResetCallHandle (scoped only)!
		q2 := rec.EnterFromPeerLoss("call-11b", "hdl-11b", "line-11", "ag-11", "gen-11", t0, t0.Add(15*time.Second))
		if _, d44 := rec.Step(q2, t0.Add(44*time.Second)); d44.Action == callsafety.ActionResetCallHandle {
			t.Fatalf("premature handle reset at T+44s: %+v", d44)
		}
		q2, d45 := rec.Step(q2, t0.Add(45*time.Second))
		if d45.Action != callsafety.ActionResetCallHandle || !d45.ScopedHandleOnly || d45.DiagnosticCode != callsafety.DiagnosticTerminationReconciledByReset {
			t.Fatalf("expected scoped ActionResetCallHandle at T+45s anchored at T+0, got %+v", d45)
		}
		q2, _ = rec.ObserveProbe(q2, callsafety.CarrierProbeIdle, t0.Add(46*time.Second))
		if q2.State != callsafety.EndedReconciled || q2.LineStatus != callsafety.Ready || q2.DiagnosticCode != callsafety.DiagnosticTerminationReconciledByReset {
			t.Fatalf("expected post-reset Ready state, got %+v", q2)
		}
	})

	t.Run("12_BrowserRefreshAdmissionReadbackNoTicketLeakNoOwnershipTransfer", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001012"
		lineID, _ := hosted.CanonicalLineID(cardID)
		c.startAgent("win-host-12", "gen-w12", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w12", "rgen-12", "Refresh Line", "+14155550112", true, true, ""),
		})

		// Create member with dial grant on lineID (to test cross-principal 404 isolation).
		crP, rawP := c.doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
			"username": "other12", "display_name": "Other 12", "role": "member", "password": "Other12!Pass",
		})
		if crP.StatusCode != http.StatusCreated {
			t.Fatalf("create other12 failed: %d %s", crP.StatusCode, string(rawP))
		}
		var created struct{ Principal accesscontrol.Principal }
		_ = json.Unmarshal(rawP, &created)
		_, _ = c.doJSON(owner, http.MethodPut, "/v1/access/grants/"+created.Principal.ID+"/"+lineID, map[string]any{
			"capabilities": accesscontrol.LineCapabilities{ViewAvailability: true, DialOutbound: true},
		})
		other := c.login("other12", "Other12!Pass")

		prep, ws := c.prepareAndPassWSSCanary(owner, map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550112", "preferred_transports": []string{"core_wss"},
		})
		defer ws.CloseNow()

		// Owner refreshes page -> GET /v1/calls/admissions/{id} succeeds with ZERO initial_ticket!
		gr, gb := c.doJSON(owner, http.MethodGet, "/v1/calls/admissions/"+prep.AdmissionID, nil)
		if gr.StatusCode != http.StatusOK || strings.Contains(string(gb), prep.InitialTicket) || !strings.Contains(string(gb), prep.CallID) {
			t.Fatalf("owner refresh readback failed or leaked ticket: %d %s", gr.StatusCode, string(gb))
		}
		// Other principal CANNOT read or hijack owner's admission!
		or, _ := c.doJSON(other, http.MethodGet, "/v1/calls/admissions/"+prep.AdmissionID, nil)
		if or.StatusCode != http.StatusNotFound {
			t.Fatalf("other principal readback expected 404, got %d", or.StatusCode)
		}
	})

	t.Run("13_HeadlessHostedCallIsolationAndResidentMediaContinuity", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000001013"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag := c.startAgent("win-host-13", "gen-w13", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-w13", "rgen-13", "Resident Line", "+14155550113", true, true, ""),
		})

		// Open WebView2 UI snapshot socket (/v1/browser/ws), establish call, then CLOSE UI socket!
		uiWS := c.dialSessionWS(owner, "/v1/browser/ws")
		var initSnap BrowserSnapshot
		if err := wsjson.Read(t.Context(), uiWS, &initSnap); err != nil {
			t.Fatal(err)
		}
		prep, mediaWS := c.prepareAndPassWSSCanary(owner, map[string]any{
			"line_id": lineID, "expected_card_id": cardID, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550113", "preferred_transports": []string{"core_wss"},
		})
		defer mediaWS.CloseNow()
		cr, cb := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+prep.AdmissionID+"/commit", map[string]any{
			"action": "dial", "operation_id": "op-res-13", "owner_lease_id": prep.OwnerLeaseID, "callee": "+14155550113",
		})
		if cr.StatusCode != http.StatusOK {
			t.Fatalf("commit failed: %d %s", cr.StatusCode, string(cb))
		}

		// Close WebView2 UI socket -> resident media MUST keep pumping PCM uninterrupted with ZERO host physical mic opens!
		_ = uiWS.Close(websocket.StatusNormalClosure, "webview2 closed")
		pcm := make([]byte, hostedmedia.PCMFrameBytes)
		pcm[0], pcm[1] = 0x20, 0x10
		if err := mediaWS.Write(t.Context(), websocket.MessageBinary, pcm); err != nil {
			t.Fatalf("resident media write failed after UI close: %v", err)
		}
		readCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for {
			mt, echoed, err := mediaWS.Read(readCtx)
			if err != nil {
				t.Fatalf("resident media echo broke after UI close: err=%v", err)
			}
			if mt == websocket.MessageText {
				// Skip async browser.media.status / control text frames.
				continue
			}
			if mt == websocket.MessageBinary && len(echoed) == hostedmedia.PCMFrameBytes && bytes.Equal(echoed, pcm) {
				break
			}
		}
		if ag.physicalMicOpens.Load() != 0 {
			t.Fatalf("headless hosted host opened %d physical microphones!", ag.physicalMicOpens.Load())
		}
	})

	t.Run("14_PhoneLinkBinderDeathWithdrawsInternalSIMKeepsUSBVoWiFiReady", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const simCard = "8901260000000001401"
		const usbCard = "8901260000000001402"
		simLineID, _ := hosted.CanonicalLineID(simCard)
		usbLineID, _ := hosted.CanonicalLineID(usbCard)

		simFact := makeHostedFact(simCard, string(telephony.ProviderPhoneLinkInternalSIM), "phonelink-sub-1", "subgen-1", "Pixel Internal SIM", "+14155551401", true, false, "capture_audio_output_unavailable")
		usbFact := makeHostedFact(usbCard, string(telephony.ProviderAndroidLocalVoWiFi), "usb-vowifi-1", "vgen-1", "Pixel USB VoWiFi", "+14155551402", true, true, "")
		ag := c.startAgent("android-pixel-14", "gen-px-14", []agentlink.HostedLineFact{simFact, usbFact})

		// Simulate Companion Binder death: Android Agent immediately withdraws ONLY phonelink_internal_sim!
		ag.updateLines([]agentlink.HostedLineFact{usbFact})

		snap, err := c.server.buildBrowserSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]HostedLineProjection{}
		for _, hl := range snap.HostedLines {
			byID[hl.LineID] = hl
		}
		if byID[simLineID].PresenceState != string(hosted.PresenceOffline) || byID[simLineID].SMSReady {
			t.Fatalf("internal SIM was not withdrawn on Binder death: %+v", byID[simLineID])
		}
		if byID[usbLineID].PresenceState != string(hosted.PresenceReady) || !byID[usbLineID].SMSReady || !byID[usbLineID].VoiceReady {
			t.Fatalf("coexisting USB VoWiFi line degraded on Companion Binder death: %+v", byID[usbLineID])
		}
		// Coexisting USB VoWiFi line still sends SMS cleanly!
		r, b := c.doJSON(owner, http.MethodPost, "/v1/lines/"+usbLineID+"/vowifi/messages/send", map[string]any{
			"recipient": "+14155550199", "body": "USB VoWiFi healthy",
			"expected_card_id": usbCard, "operation_id": "op-usb-14", "message_id": "msg-usb-14",
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("USB VoWiFi SMS failed after Companion Binder death: %d %s", r.StatusCode, string(b))
		}
	})

	t.Run("15_PhoneLinkSingleSIMVoiceAmbiguityAndDownlinkOnlyRejectsRemoteVoice", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const simCard = "8901260000000001501"
		simLineID, _ := hosted.CanonicalLineID(simCard)
		c.startAgent("android-pixel-15", "gen-px-15", []agentlink.HostedLineFact{
			makeHostedFact(simCard, string(telephony.ProviderPhoneLinkInternalSIM), "phonelink-sub-15", "subgen-15", "Downlink-Only SIM", "+14155551501", true, false, "incall_music_unavailable"),
		})

		snap, err := c.server.buildBrowserSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		var route *VoiceRouteDescriptor
		for i := range snap.VoiceRoutes {
			if snap.VoiceRoutes[i].LineID == simLineID {
				route = &snap.VoiceRoutes[i]
			}
		}
		if route == nil || route.VoiceReady || route.BlockingReason != "incall_music_unavailable" {
			t.Fatalf("expected honest voice_ready=false (incall_music_unavailable), got %+v", route)
		}
		// Remote voice admission MUST be rejected fail-closed!
		r, b := c.doJSON(owner, http.MethodPost, "/v1/calls/admissions", map[string]any{
			"line_id": simLineID, "expected_card_id": simCard, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550199",
		})
		if r.StatusCode == http.StatusCreated {
			t.Fatalf("downlink-only/ambiguous PhoneLink SIM erroneously admitted remote voice: %s", string(b))
		}
		// While SMS on the same line remains operational!
		sr, sb := c.doJSON(owner, http.MethodPost, "/v1/lines/"+simLineID+"/vowifi/messages/send", map[string]any{
			"recipient": "+14155550199", "body": "SMS works despite voice unavailable",
			"expected_card_id": simCard, "operation_id": "op-sms-15", "message_id": "msg-sms-15",
		})
		if sr.StatusCode != http.StatusOK {
			t.Fatalf("SMS on voice-blocked PhoneLink line failed: %d %s", sr.StatusCode, string(sb))
		}
	})

	t.Run("16_PhoneLinkBCDTrailingFICCIDAndSMSOriginEventIDReuseDedupe", func(t *testing.T) {
		// Part A: Proven BCD trailing-F normalized; unproven F & raw hex strictly rejected!
		norm, err := telephony.NormalizeBCDICCID("8901260000000001601F", true)
		if err != nil || norm != "8901260000000001601" {
			t.Fatalf("proven BCD F failed: norm=%q err=%v", norm, err)
		}
		if _, err := telephony.NormalizeBCDICCID("8901260000000001601F", false); err == nil {
			t.Fatal("unproven trailing F MUST be rejected")
		}
		if _, err := telephony.NormalizeBCDICCID("890126000000000ABCD", true); err == nil {
			t.Fatal("non-decimal hex ICCID MUST be quarantined/rejected")
		}

		// Part B: Android content://sms _id reuse after deletion preserves 2 distinct durable messages AND dedupes exact origin_event_id across reconnects!
		c := newE2ECluster(t)
		const cardID = "8901260000000001601"
		lineID, _ := hosted.CanonicalLineID(cardID)
		ag1 := c.startAgent("android-pixel-16", "gen-px-16a", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderPhoneLinkInternalSIM), "phonelink-sub-16", "subgen-16", "Pixel SIM", "+14155551601", true, false, "capture_audio_output_unavailable"),
		})
		ev1 := agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion, OriginEventID: "phonelink-sub16-bucket1-hashA",
			Kind: agentlink.TelephonyEventSMSReceived, LineID: lineID, CardID: cardID,
			ProviderKind: string(telephony.ProviderPhoneLinkInternalSIM),
			Fence: agentlink.TelephonyExecutionFence{
				AgentID: "android-pixel-16", ProcessGeneration: "gen-px-16a", RuntimeID: "phonelink-sub-16", RuntimeGeneration: "subgen-16",
				ReaderOwnershipGeneration: 1, SIMSessionGeneration: 1, CardID: cardID, PublicationRevision: 1,
			},
			ObservedAt: c.nowUTC(),
			MessageID:  "sms-row-42", Sender: "+14155550111", Body: "First message at _id=42",
		}
		ag1.emitEvent(ev1)
		// Row _id=42 deleted & reused for a brand-new SMS -> distinct OriginEventID produces distinct record!
		ev2 := agentlink.TelephonyEvent{
			SchemaVersion: agentlink.SchemaVersion, OriginEventID: "phonelink-sub16-bucket2-hashB",
			Kind: agentlink.TelephonyEventSMSReceived, LineID: lineID, CardID: cardID,
			ProviderKind: string(telephony.ProviderPhoneLinkInternalSIM),
			Fence: agentlink.TelephonyExecutionFence{
				AgentID: "android-pixel-16", ProcessGeneration: "gen-px-16a", RuntimeID: "phonelink-sub-16", RuntimeGeneration: "subgen-16",
				ReaderOwnershipGeneration: 1, SIMSessionGeneration: 1, CardID: cardID, PublicationRevision: 1,
			},
			ObservedAt: c.nowUTC().Add(time.Minute),
			MessageID:  "sms-row-42", Sender: "+14155550111", Body: "New message reusing _id=42",
		}
		ag1.emitEvent(ev2)
		ag1.stop()

		// Reconnect with new ProcessGeneration and replay ev1 -> MUST dedupe cleanly into 2 total records (NOT 3)!
		ag2 := c.startAgent("android-pixel-16", "gen-px-16b", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderPhoneLinkInternalSIM), "phonelink-sub-16", "subgen-16", "Pixel SIM", "+14155551601", true, false, "capture_audio_output_unavailable"),
		})
		ev1Replay := ev1
		ev1Replay.Fence.ProcessGeneration = "gen-px-16b"
		ag2.emitEvent(ev1Replay)

		msgs, err := c.messages.List(lineID, 10)
		if err != nil || len(msgs) != 2 {
			t.Fatalf("expected exactly 2 distinct durable messages after _id reuse + replay dedupe, got %d: %+v", len(msgs), msgs)
		}
	})

	t.Run("17_FamilyLineGrantRevokedMidSessionImmediatePushAndOwnCallHangup", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardA = "8901260000000001701"
		const cardB = "8901260000000001702"
		lineA, _ := hosted.CanonicalLineID(cardA)
		lineB, _ := hosted.CanonicalLineID(cardB)
		ag := c.startAgent("win-host-17", "gen-w17", []agentlink.HostedLineFact{
			makeHostedFact(cardA, string(telephony.ProviderWindowsLocalVoWiFi), "rt-17a", "rgen-17a", "Owner Line", "+14155551701", true, true, ""),
			makeHostedFact(cardB, string(telephony.ProviderWindowsLocalVoWiFi), "rt-17b", "rgen-17b", "Family Line", "+14155551702", true, true, ""),
		})

		_, rawP := c.doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
			"username": "fam17", "display_name": "Family 17", "role": "member", "password": "Fam17!Pass",
		})
		var created struct{ Principal accesscontrol.Principal }
		_ = json.Unmarshal(rawP, &created)
		memberID := created.Principal.ID
		_, rawG := c.doJSON(owner, http.MethodPut, "/v1/access/grants/"+memberID+"/"+lineB, map[string]any{
			"capabilities": accesscontrol.LineCapabilities{
				ViewAvailability: true, DialOutbound: true, SendSMS: true,
			},
			"destination_policy": numberpolicy.Policy{AllowedCountries: []string{"US"}},
		})
		var gOut struct {
			GrantRevision uint64 `json:"grant_revision"`
		}
		_ = json.Unmarshal(rawG, &gOut)
		member := c.login("fam17", "Fam17!Pass")

		// Connect BOTH browser and mobile WS for member.
		bWS := c.dialSessionWS(member, "/v1/browser/ws")
		mWS := c.dialSessionWS(member, "/v1/mobile/ws")
		var initB BrowserSnapshot
		_ = wsjson.Read(t.Context(), bWS, &initB)
		var initM mobileEnvelope
		_ = wsjson.Read(t.Context(), mWS, &initM)

		// Start active calls for BOTH owner (lineA) and member (lineB).
		pOwner, wOwner := c.prepareAndPassWSSCanary(owner, map[string]any{
			"line_id": lineA, "expected_card_id": cardA, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550101", "preferred_transports": []string{"core_wss"},
		})
		defer wOwner.CloseNow()
		_, _ = c.doJSON(owner, http.MethodPost, "/v1/calls/admissions/"+pOwner.AdmissionID+"/commit", map[string]any{
			"action": "dial", "operation_id": "op-own-17", "owner_lease_id": pOwner.OwnerLeaseID, "callee": "+14155550101",
		})
		pMem, wMem := c.prepareAndPassWSSCanary(member, map[string]any{
			"line_id": lineB, "expected_card_id": cardB, "expected_execution_revision": 1,
			"direction": "out", "callee": "+14155550102", "preferred_transports": []string{"core_wss"},
		})
		defer wMem.CloseNow()
		_, _ = c.doJSON(member, http.MethodPost, "/v1/calls/admissions/"+pMem.AdmissionID+"/commit", map[string]any{
			"action": "dial", "operation_id": "op-mem-17", "owner_lease_id": pMem.OwnerLeaseID, "callee": "+14155550102",
		})

		// Revoke member grant mid-session!
		dr, db := c.doJSON(owner, http.MethodDelete, "/v1/access/grants/"+memberID+"/"+lineB, nil)
		if dr.StatusCode != http.StatusOK {
			t.Fatalf("delete grant failed: %d %s", dr.StatusCode, string(db))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		for {
			var snap BrowserSnapshot
			if err := wsjson.Read(ctx, bWS, &snap); err != nil {
				t.Fatalf("browser WS revoked push: %v", err)
			}
			if snap.Type == "browser.snapshot" && snap.GrantRevision > gOut.GrantRevision {
				if len(snap.HostedLines) != 0 {
					t.Fatalf("revoked browser snapshot kept lineB: %+v", snap.HostedLines)
				}
				break
			}
		}
		for {
			var env mobileEnvelope
			if err := wsjson.Read(ctx, mWS, &env); err != nil {
				t.Fatalf("mobile WS revoked push: %v", err)
			}
			if env.Type == "mobile.snapshot" && env.Data != nil && env.Data.GrantRevision > gOut.GrantRevision {
				if len(env.Data.Lines) != 0 {
					t.Fatalf("revoked mobile snapshot kept lineB: %+v", env.Data.Lines)
				}
				break
			}
		}

		// Verify ONLY member's call received physical hangup (owner's untouched!) + new member dispatch 403 grant_revoked.
		ag.mu.Lock()
		hangups := append([]string(nil), ag.hangupLog...)
		ag.mu.Unlock()
		var memHung, ownHung bool
		for _, h := range hangups {
			if h == lineB+":"+pMem.CallID {
				memHung = true
			}
			if h == lineA+":"+pOwner.CallID {
				ownHung = true
			}
		}
		if !memHung || ownHung {
			t.Fatalf("revocation hangup scope wrong: memHung=%t ownHung=%t log=%v", memHung, ownHung, hangups)
		}
		r, b := c.doJSON(member, http.MethodPost, "/v1/lines/"+lineB+"/vowifi/messages/send", map[string]any{
			"recipient": "+14155550102", "body": "denied",
			"expected_card_id": cardB, "operation_id": "op-rev-17", "message_id": "msg-rev-17",
		})
		if r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "grant_revoked") {
			t.Fatalf("post-revoke SMS expected 403 grant_revoked, got %d %s", r.StatusCode, string(b))
		}
	})

	t.Run("18_MultiUserSMSPagination51UnauthorizedAntiStarvationAndOTPIsolation", func(t *testing.T) {
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardA = "8901260000000001801"
		const cardB = "8901260000000001802"
		lineA, _ := hosted.CanonicalLineID(cardA)
		lineB, _ := hosted.CanonicalLineID(cardB)
		c.startAgent("win-host-18", "gen-w18", []agentlink.HostedLineFact{
			makeHostedFact(cardA, string(telephony.ProviderWindowsLocalVoWiFi), "rt-18a", "rgen-18a", "Admin Line", "+14155551801", true, true, ""),
			makeHostedFact(cardB, string(telephony.ProviderWindowsLocalVoWiFi), "rt-18b", "rgen-18b", "Shared Line", "+14155551802", true, true, ""),
		})

		// Member 1: read_received_sms=true on lineB.
		_, rawM1 := c.doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
			"username": "reader18", "role": "member", "password": "Reader18!Pass",
		})
		var m1 struct{ Principal accesscontrol.Principal }
		_ = json.Unmarshal(rawM1, &m1)
		_, _ = c.doJSON(owner, http.MethodPut, "/v1/access/grants/"+m1.Principal.ID+"/"+lineB, map[string]any{
			"capabilities": accesscontrol.LineCapabilities{ViewAvailability: true, ReadReceivedSMS: true},
		})
		// Member 2: send_sms=true, read_received_sms=false on lineB!
		_, rawM2 := c.doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
			"username": "sender18", "role": "member", "password": "Sender18!Pass",
		})
		var m2 struct{ Principal accesscontrol.Principal }
		_ = json.Unmarshal(rawM2, &m2)
		_, _ = c.doJSON(owner, http.MethodPut, "/v1/access/grants/"+m2.Principal.ID+"/"+lineB, map[string]any{
			"capabilities":       accesscontrol.LineCapabilities{ViewAvailability: true, SendSMS: true, ReadReceivedSMS: false},
			"destination_policy": numberpolicy.Policy{AllowedCountries: []string{"US"}},
		})

		// Write 1 authorized OTP SMS on lineB FIRST, then 55 newer unauthorized admin SMS on lineA!
		_, _, err := c.messages.AcceptHostedEvent("win-host-18", cardB, providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion, LineID: lineB, ProviderID: string(telephony.ProviderWindowsLocalVoWiFi),
			ProcessGeneration: "gen-w18", Kind: providermessages.KindReceived, ObservedAt: c.nowUTC(),
			MessageID: "otp-18", Sender: "+14155550111", Body: "OTP-991827",
			OriginEventID: "orig-18-b1", OriginProducerID: "win-host-18",
		}, c.nowUTC())
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 55; i++ {
			ts := c.nowUTC().Add(time.Duration(i+1) * time.Second)
			_, _, _ = c.messages.AcceptHostedEvent("win-host-18", cardA, providermessages.Event{
				SchemaVersion: providermessages.SchemaVersion, LineID: lineA, ProviderID: string(telephony.ProviderWindowsLocalVoWiFi),
				ProcessGeneration: "gen-w18", Kind: providermessages.KindReceived, ObservedAt: ts,
				MessageID: "adm-" + time.Duration(i).String(), Sender: "+14155559999", Body: "Admin Secret",
				OriginEventID: "orig-18-a-" + time.Duration(i).String(), OriginProducerID: "win-host-18",
			}, ts)
		}

		// Reader 18 MUST see OTP-991827 despite 55 newer admin messages, with ZERO admin secret or host agent ID!
		sess1 := c.login("reader18", "Reader18!Pass")
		r1, b1 := c.doJSON(sess1, http.MethodGet, "/v1/messages?limit=50", nil)
		if r1.StatusCode != http.StatusOK || !strings.Contains(string(b1), "OTP-991827") || strings.Contains(string(b1), "Admin Secret") || strings.Contains(string(b1), "win-host-18") {
			t.Fatalf("51-SMS anti-starvation / scrubbing failed: %d %s", r1.StatusCode, string(b1))
		}

		// Sender 18 (send_sms=true, read_received_sms=false) CAN send SMS, CANNOT read OTP-991827!
		sess2 := c.login("sender18", "Sender18!Pass")
		sr, sb := c.doJSON(sess2, http.MethodPost, "/v1/lines/"+lineB+"/vowifi/messages/send", map[string]any{
			"recipient": "+14155550101", "body": "Outbound from Sender18",
			"expected_card_id": cardB, "operation_id": "op-s18", "message_id": "msg-s18",
		})
		if sr.StatusCode != http.StatusOK {
			t.Fatalf("sender18 SMS failed: %d %s", sr.StatusCode, string(sb))
		}
		for _, p := range []string{"/v1/messages?limit=50", "/v1/messages/conversations?all=true"} {
			r2, b2 := c.doJSON(sess2, http.MethodGet, p, nil)
			if r2.StatusCode != http.StatusOK || strings.Contains(string(b2), "OTP-991827") || !strings.Contains(string(b2), "Outbound from Sender18") {
				t.Fatalf("send-only OTP isolation failed on %s: %d %s", p, r2.StatusCode, string(b2))
			}
		}
	})

	t.Run("19_RelayOnlyMediaPrivacyScrubbedRaddrAndTURNPermissionHandler", func(t *testing.T) {
		// Part A: Production TURN PermissionHandler blocks loopback, RFC1918, mapped IPv6, IANA, AND Core RelayAddress!
		prodPerm := turnrelay.PermissionConfig{
			DeniedIPs:            []net.IP{net.ParseIP("203.0.113.5")},
			AllowLoopbackForTest: false,
		}
		for _, blocked := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "10.0.0.1", "192.168.1.1", "169.254.169.254", "203.0.113.5"} {
			if turnrelay.PermissionAllowed(prodPerm, net.ParseIP(blocked)) {
				t.Fatalf("production TURN permission allowed blocked IP %s", blocked)
			}
		}

		// Part B: Real dual-peer webrtcendpoint relay_only call over live supervised turnrelay.Server!
		c := newE2ECluster(t)
		_, hostDesc, err := c.turnMinter.MintEndpointCredential("call-19", "default", "ms-19", "host", 2*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		_, callerDesc, err := c.turnMinter.MintEndpointCredential("call-19", "default", "ms-19", "caller", 2*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		turnURL := "turn:" + c.turnServer.UDPAddr() + "?transport=udp"
		hostICE := []webrtc.ICEServer{{URLs: []string{turnURL}, Username: hostDesc.Username, Credential: hostDesc.Credential, CredentialType: webrtc.ICECredentialTypePassword}}
		callerICE := []webrtc.ICEServer{{URLs: []string{turnURL}, Username: callerDesc.Username, Credential: callerDesc.Credential, CredentialType: webrtc.ICECredentialTypePassword}}

		hostAudio := newE2EAudioStub()
		callerAudio := newE2EAudioStub()
		defer hostAudio.Close()
		defer callerAudio.Close()

		hostCands := make(chan webrtcendpoint.CandidateEnvelope, 32)
		callerCands := make(chan webrtcendpoint.CandidateEnvelope, 32)
		netPol := webrtcendpoint.NetworkPolicy{AllowLoopback: true}
		challenge := "preflight-relay-19"

		hostEP, err := webrtcendpoint.New(webrtcendpoint.Config{
			Role: "host", MediaPrivacyPolicy: telephony.MediaPrivacyRelayOnly,
			ICEServers: hostICE, NetworkPolicy: netPol, Audio: hostAudio, PreflightChallenge: challenge,
			OnLocalCandidate: func(ce webrtcendpoint.CandidateEnvelope) { hostCands <- ce },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer hostEP.Close()
		callerEP, err := webrtcendpoint.New(webrtcendpoint.Config{
			Role: "caller", MediaPrivacyPolicy: telephony.MediaPrivacyRelayOnly,
			ICEServers: callerICE, NetworkPolicy: netPol, Audio: callerAudio, PreflightChallenge: challenge,
			OnLocalCandidate: func(ce webrtcendpoint.CandidateEnvelope) { callerCands <- ce },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer callerEP.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		offer, err := hostEP.CreateOffer(ctx)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := callerEP.AcceptOfferAndCreateAnswer(ctx, offer)
		if err != nil {
			t.Fatal(err)
		}
		if err := hostEP.AcceptAnswer(answer); err != nil {
			t.Fatal(err)
		}

		allowedRelay := map[string]struct{}{"127.0.0.1": {}}
		pumpCtx, stopPump := context.WithCancel(ctx)
		defer stopPump()
		go func() {
			for {
				select {
				case <-pumpCtx.Done():
					return
				case ce := <-hostCands:
					sanitized, keep, sErr := signaling.SanitizeCandidate(ce.Candidate, telephony.MediaPrivacyRelayOnly, allowedRelay)
					if sErr != nil || !keep || !strings.Contains(sanitized, " typ relay ") || !strings.Contains(sanitized, "raddr 0.0.0.0 rport 9") {
						t.Errorf("host relay_only candidate failed sanitization: raw=%q sanitized=%q keep=%t err=%v", ce.Candidate, sanitized, keep, sErr)
						continue
					}
					ce.Candidate = sanitized
					_ = callerEP.AddRemoteCandidate(ce)
				case ce := <-callerCands:
					sanitized, keep, sErr := signaling.SanitizeCandidate(ce.Candidate, telephony.MediaPrivacyRelayOnly, allowedRelay)
					if sErr != nil || !keep || !strings.Contains(sanitized, " typ relay ") || !strings.Contains(sanitized, "raddr 0.0.0.0 rport 9") {
						t.Errorf("caller relay_only candidate failed sanitization: raw=%q sanitized=%q keep=%t err=%v", ce.Candidate, sanitized, keep, sErr)
						continue
					}
					ce.Candidate = sanitized
					_ = hostEP.AddRemoteCandidate(ce)
				}
			}
		}()

		var wg sync.WaitGroup
		var hEv, cEv webrtcendpoint.PreflightEvidence
		var hErr, cErr error
		wg.Add(2)
		go func() { defer wg.Done(); hEv, hErr = hostEP.RunPreflight(ctx, challenge, 3) }()
		go func() { defer wg.Done(); cEv, cErr = callerEP.RunPreflight(ctx, challenge, 3) }()
		wg.Wait()
		if hErr != nil || cErr != nil || !hEv.Ready || !cEv.Ready {
			t.Fatalf("relay_only TURN preflight failed: host=(%+v,%v) caller=(%+v,%v)", hEv, hErr, cEv, cErr)
		}
		if hEv.SelectedLocalType != "relay" || hEv.SelectedRemoteType != "relay" {
			t.Fatalf("expected relay/relay selected pair, got %s/%s", hEv.SelectedLocalType, hEv.SelectedRemoteType)
		}
		if closed := c.turnServer.RevokeCall("call-19"); closed == 0 {
			t.Fatal("expected TURN RevokeCall to terminate active allocations")
		}
	})

	t.Run("20_Protected4GInterfaceFilterAndCanonicalNumberPolicyPlusUsageLedger", func(t *testing.T) {
		// Part A: Protected 4G NIC exclusion via webrtcendpoint.NetworkPolicy.InterfaceFilter!
		blocked4G := map[string]bool{"wwan0": true, "rmnet_data0": true, "pdp_ip0": true}
		netPol := webrtcendpoint.NetworkPolicy{
			AllowLoopback: true,
			InterfaceFilter: func(ifaceName string) bool {
				return !blocked4G[ifaceName]
			},
		}
		rnet, err := webrtcendpoint.NewRestrictedNet(netPol)
		if err != nil {
			t.Fatal(err)
		}
		if netPol.InterfaceFilter("wwan0") || netPol.InterfaceFilter("rmnet_data0") || netPol.InterfaceFilter("pdp_ip0") {
			t.Fatal("protected 4G interface was not excluded by InterfaceFilter")
		}
		if !netPol.InterfaceFilter("en0") || rnet == nil {
			t.Fatal("approved non-4G interface failed InterfaceFilter")
		}

		// Part B: Canonical numberpolicy (US vs CA/JM/900/MMI/short-code/emergency) + idempotent deletion-immune usageledger!
		c := newE2ECluster(t)
		owner := c.login("admin", "OwnerE2E!2026")
		const cardID = "8901260000000002001"
		lineID, _ := hosted.CanonicalLineID(cardID)
		c.startAgent("win-host-20", "gen-w20", []agentlink.HostedLineFact{
			makeHostedFact(cardID, string(telephony.ProviderWindowsLocalVoWiFi), "rt-20", "rgen-20", "Policy Line", "+14155552001", true, true, ""),
		})

		_, rawP := c.doJSON(owner, http.MethodPost, "/v1/access/principals", map[string]any{
			"username": "user20", "role": "member", "password": "User20!Pass",
		})
		var u20 struct{ Principal accesscontrol.Principal }
		_ = json.Unmarshal(rawP, &u20)
		maxParts := int64(5)
		_, _ = c.doJSON(owner, http.MethodPut, "/v1/access/grants/"+u20.Principal.ID+"/"+lineID, map[string]any{
			"capabilities": accesscontrol.LineCapabilities{ViewAvailability: true, SendSMS: true},
			"destination_policy": numberpolicy.Policy{
				AllowedCountries: []string{"US"},
			},
			"usage_quota": usageledger.QuotaLimits{Window: usageledger.WindowMonthly, MaxSMSParts: &maxParts},
		})
		member := c.login("user20", "User20!Pass")

		for i, bad := range []string{"+14165550101", "+18765550101", "+19005550101", "*#06#", "10086", "911"} {
			r, b := c.doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/messages/send", map[string]any{
				"recipient": bad, "body": "blocked",
				"expected_card_id": cardID, "operation_id": "op-bad20-" + time.Duration(i).String(), "message_id": "msg-bad20-" + time.Duration(i).String(),
			})
			if r.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"destination_rejected"`) || !strings.Contains(string(b), `"dispatched":false`) {
				t.Fatalf("expected 403 destination_rejected for %q, got %d %s", bad, r.StatusCode, string(b))
			}
		}
		// Allowed US destination settles idempotently and survives DELETE /v1/messages!
		for attempt := 0; attempt < 2; attempt++ {
			r, b := c.doJSON(member, http.MethodPost, "/v1/lines/"+lineID+"/vowifi/messages/send", map[string]any{
				"recipient": "+14155550120", "body": "Allowed US SMS",
				"expected_card_id": cardID, "operation_id": "op-us-20", "message_id": "msg-us-20",
			})
			if r.StatusCode != http.StatusOK {
				t.Fatalf("US SMS attempt %d failed: %d %s", attempt, r.StatusCode, string(b))
			}
		}
		_, _ = c.doJSON(owner, http.MethodDelete, "/v1/messages", map[string]any{"all": true, "line_id": lineID})
		lr, lb := c.doJSON(owner, http.MethodGet, "/v1/usage/ledger?principal_id="+u20.Principal.ID, nil)
		if lr.StatusCode != http.StatusOK || !strings.Contains(string(lb), `"sms_parts_used":1`) || !strings.Contains(string(lb), `"dest_country":"US"`) {
			t.Fatalf("usageledger did not preserve settled US CDR after message deletion: %d %s", lr.StatusCode, string(lb))
		}
	})
}
