// SPDX-License-Identifier: AGPL-3.0-only

package swuruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/imsinbound"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/provider"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

func TestPrepareIdentityEnforcesFullIMSIdentityAndAKAPreference(t *testing.T) {
	base := IdentityConfig{
		DeviceID: "dev-1",
		Profile:  identity.Profile{IMSI: "234100000000001", MCC: "234", MNC: "10"},
	}

	// Bug 1: partial IMPI/IMPU/IMSDomain must be rejected.
	for _, partial := range []IdentityConfig{
		{DeviceID: base.DeviceID, Profile: base.Profile, IMPI: "user@ims.example"},
		{DeviceID: base.DeviceID, Profile: base.Profile, IMPU: "sip:user@ims.example"},
		{DeviceID: base.DeviceID, Profile: base.Profile, IMSDomain: "ims.example"},
		{DeviceID: base.DeviceID, Profile: base.Profile, IMPI: "u@d", IMPU: "sip:u@d"},
	} {
		if _, err := PrepareIdentity(partial); err == nil {
			t.Fatalf("expected partial IMS identity error for %+v", partial)
		}
	}

	// Bug 1: unsupported AKAAppPreference must be rejected.
	badPref := base
	badPref.AKAAppPreference = "unknown_app"
	if _, err := PrepareIdentity(badPref); err == nil {
		t.Fatal("expected unsupported AKAAppPreference to fail")
	}

	// Valid complete identity + valid preference succeeds.
	valid := base
	valid.IMPI = "234100000000001@ims.mnc010.mcc234.3gppnetwork.org"
	valid.IMPU = "sip:234100000000001@ims.mnc010.mcc234.3gppnetwork.org"
	valid.IMSDomain = "ims.mnc010.mcc234.3gppnetwork.org"
	valid.AKAAppPreference = identity.AKAAppPreferenceISIM
	valid.ObservedPCSCF = []string{" 10.0.0.1 ", ""}
	prepared, err := PrepareIdentity(valid)
	if err != nil {
		t.Fatalf("valid PrepareIdentity failed: %v", err)
	}
	if !prepared.IMSIdentity.Applied || prepared.IMSIdentity.AKAAppPreference != identity.AKAAppPreferenceISIM ||
		len(prepared.PCSCFFQDNs) != 1 || prepared.PCSCFFQDNs[0] != "10.0.0.1" {
		t.Fatalf("unexpected prepared identity: %+v", prepared)
	}
}

func TestRunSWUIKEInitWithPreservesPrimaryErrorOnFallbackFailure(t *testing.T) {
	primaryErr := ikev2.NotifyErrorFor(ikev2.Notify{NotifyType: ikev2.NotifyNoProposalChosen})
	fallbackErr := errors.New("modp1024 timeout")
	calls := 0
	_, err := RunSWUIKEInitWith(context.Background(), ikev2.InitConfig{SA: SWUIKEProposalForDH(ikev2.DHGroup2048BitMODP)}, func(_ context.Context, cfg ikev2.InitConfig) (ikev2.InitResult, error) {
		calls++
		if calls == 1 {
			return ikev2.InitResult{}, primaryErr
		}
		return ikev2.InitResult{}, fallbackErr
	})
	if calls != 2 || !errors.Is(err, primaryErr) || !errors.Is(err, fallbackErr) {
		t.Fatalf("Bug 2 failed: calls=%d err=%v (must join primary and fallback errors)", calls, err)
	}
}

func TestStartCallWithRecoveryRetriesOnceOnStaleRegistration(t *testing.T) {
	core := &Core{}
	core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered: true,
		Reason:     "stale",
		Recover: func(context.Context) (runtimehost.IMSRegistrationResult, error) {
			return runtimehost.IMSRegistrationResult{Registered: true, Reason: "fresh"}, nil
		},
	})
	attempts := 0
	call, res, err := StartCallWithRecovery(core, context.Background(), func(reg runtimehost.IMSRegistrationResult) (string, bool, voicehost.OutboundCallResult, error) {
		attempts++
		if attempts == 1 {
			return "", false, voicehost.OutboundCallResult{RegistrationRecoveryNeeded: true}, errors.New("stale flow")
		}
		if reg.Reason != "fresh" {
			return "", false, voicehost.OutboundCallResult{}, fmt.Errorf("got reason %q", reg.Reason)
		}
		return "call-ok", true, voicehost.OutboundCallResult{Accepted: true}, nil
	})
	if err != nil || !res.Accepted || call != "call-ok" || attempts != 2 {
		t.Fatalf("unexpected StartCallWithRecovery: call=%q res=%+v err=%v attempts=%d", call, res, err, attempts)
	}
}

func TestApplyCarrierSIPDefaultsAndParseCodec(t *testing.T) {
	sum := sha256.Sum256([]byte("mdd-pani:8944100000000000001"))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	wantGB := fmt.Sprintf("IEEE-802.11; i-wlan-node-id=%q;country=GB", hex.EncodeToString(node[:]))

	pani, access := ApplyCarrierSIPDefaults("234", "10", "234100000000001", "8944100000000000001")
	if pani != wantGB || access != "wlan1" {
		t.Fatalf("GB mismatch: pani=%q access=%q", pani, access)
	}
	frPani, frAccess := ApplyCarrierSIPDefaults("208", "15", "208150000000004", "8933150000000000004")
	if frAccess != "wlan1" || !strings.HasSuffix(frPani, ";country=FR") {
		t.Fatalf("FR mismatch: pani=%q access=%q", frPani, frAccess)
	}

	for in, want := range map[string]string{"": "AMR", "amr-nb": "AMR", "pcmu": "PCMU", " PCMA ": "PCMA"} {
		got, err := ParseCodec(in)
		if err != nil || got != want {
			t.Fatalf("ParseCodec(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	if _, err := ParseCodec("OPUS"); err == nil {
		t.Fatal("expected invalid codec error")
	}

	health := ComputeRuntimeHealth(nil, runtimehost.IMSRegistrationResult{Registered: true, StatusCode: 200, ExpiresAt: time.Now().Add(time.Hour)}, true)
	if health.IMSRegistered {
		t.Fatal("ComputeRuntimeHealth should clear IMSRegistered when rebindPending=true")
	}
}

type testMemPacketPipe struct {
	tx     chan []byte
	rx     chan []byte
	closed chan struct{}
	once   sync.Once
}

func newTestPacketPipePair() (*testMemPacketPipe, *testMemPacketPipe) {
	aToB := make(chan []byte, 64)
	bToA := make(chan []byte, 64)
	return &testMemPacketPipe{tx: aToB, rx: bToA, closed: make(chan struct{})},
		&testMemPacketPipe{tx: bToA, rx: aToB, closed: make(chan struct{})}
}

func (p *testMemPacketPipe) Send(ctx context.Context, pkt []byte) error {
	cp := append([]byte(nil), pkt...)
	select {
	case p.tx <- cp:
		return nil
	case <-p.closed:
		return errors.New("pipe closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *testMemPacketPipe) Receive(ctx context.Context) ([]byte, error) {
	select {
	case pkt := <-p.rx:
		return pkt, nil
	case <-p.closed:
		return nil, errors.New("pipe closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *testMemPacketPipe) Close(context.Context) error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

func TestEstablishIMSOverTunnelEmitsTunnelUpAndIMSRegisteringWhileSIPPaused(t *testing.T) {
	uePipe, pcscfPipe := newTestPacketPipePair()
	defer func() { _ = uePipe.Close(context.Background()) }()
	defer func() { _ = pcscfPipe.Close(context.Background()) }()

	pcscfStack, err := usernet.Open(context.Background(), pcscfPipe, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("2001:db8::1")},
		MTU:       1280,
	})
	if err != nil {
		t.Fatalf("open pcscfStack: %v", err)
	}
	defer func() { _ = pcscfStack.Close(context.Background()) }()

	ln, err := pcscfStack.Listen(context.Background(), "tcp6", "[2001:db8::1]:5060")
	if err != nil {
		t.Fatalf("pcscf listen: %v", err)
	}
	defer ln.Close()

	sipResult := make(chan error, 1)
	releaseSIP := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseSIP) }) })

	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			sipResult <- fmt.Errorf("accept SIP connection: %w", aErr)
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
		n, rErr := conn.Read(buf)
		if rErr != nil {
			sipResult <- fmt.Errorf("read SIP REGISTER: %w", rErr)
			return
		}
		if !bytes.Contains(buf[:n], []byte("REGISTER ")) {
			sipResult <- fmt.Errorf("expected SIP REGISTER request, got %q", string(buf[:min(n, 80)]))
			return
		}
		sipResult <- nil
		<-releaseSIP
	}()

	prepared, err := PrepareIdentity(IdentityConfig{
		DeviceID: "dev-stage",
		Profile:  identity.Profile{IMSI: "234300000000001", MCC: "234", MNC: "30", IMEI: "358240056438096"},
		PCSCF:    []string{"2001:db8::1"},
	})
	if err != nil {
		t.Fatalf("PrepareIdentity: %v", err)
	}

	type stageHit struct {
		stage, ip, fam string
	}
	stageCh := make(chan stageHit, 8)
	regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer regCancel()

	doneCh := make(chan *SessionError, 1)
	go func() {
		_, sErr := establishIMSOverTunnel(
			regCtx,
			SessionConfig{
				LineID:          "line-1",
				DeviceID:        "dev-stage",
				TraceID:         "trace-stage",
				Prepared:        prepared,
				Profile:         prepared.Profile,
				EffectiveFamily: "v6",
				SIPNetwork:      "tcp",
				SIPServer:       "[2001:db8::1]:5060",
				SIPTimeout:      8 * time.Second,
				SIPExpires:      600,
				CloseTimeout:    time.Second,
				MTU:             1280,
				CreateMessaging: func(imsi string) (*messaging.Service, *imsinbound.MessageTracker, *imsinbound.Handler, error) {
					return messaging.NewService("dev-stage", imsi, nil, nil), nil, nil, nil
				},
				OnStage: func(stage, localIP, pdnFamily string) {
					stageCh <- stageHit{stage: stage, ip: localIP, fam: pdnFamily}
				},
			},
			uePipe,
			nil,
			provider.Info{
				EPDGAddress:  "2001:db8::99",
				LocalInnerIP: "2001:db8::2",
				DNSServers:   []string{"2001:db8::53"},
				PCSCFServers: []string{"2001:db8::1"},
			},
			netip.MustParseAddr("2001:db8::2"),
			[]netip.Addr{netip.MustParseAddr("2001:db8::53")},
			prepared,
			nil,
			nil,
			"ims",
		)
		doneCh <- sErr
	}()

	readStage := func(want string) stageHit {
		t.Helper()
		select {
		case hit := <-stageCh:
			if hit.stage != want {
				t.Fatalf("got stage %q, want %q", hit.stage, want)
			}
			return hit
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for stage %q while SIP REGISTER paused", want)
			return stageHit{}
		}
	}

	s1 := readStage("tunnel_up")
	if s1.ip != "2001:db8::2" || s1.fam != "v6" {
		t.Fatalf("unexpected tunnel_up metadata: %+v", s1)
	}
	s2 := readStage("ims_registering")
	if s2.ip != "2001:db8::2" || s2.fam != "v6" {
		t.Fatalf("unexpected ims_registering metadata: %+v", s2)
	}
	select {
	case err := <-sipResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("real IMS registrar never sent REGISTER over userspace stack")
	}
	// Prove registration is still pending when both intermediate stages and REGISTER arrived.
	select {
	case sErr := <-doneCh:
		t.Fatalf("establishIMSOverTunnel finished before paused SIP listener released: %v", sErr)
	default:
	}

	regCancel()
	releaseOnce.Do(func() { close(releaseSIP) })
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("establishIMSOverTunnel did not exit after cancellation")
	}
}
