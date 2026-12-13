// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	upstreamswu "github.com/boa-z/vowifi-go/engine/swu"
	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/outerudp"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swuruntime"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

func TestNewUpstreamFactoryValidatesSOCKS5Proxy(t *testing.T) {
	config := UpstreamConfig{
		LineID: "line-1", DeviceID: "device-1",
		Profile:   identity.Profile{IMSI: "234100000000001"},
		BrokerURL: "http://127.0.0.1:39002/v1/agent/aka", BrokerToken: strings.Repeat("a", 32),
		ProxyURL: "socks5://127.0.0.1:1080",
	}
	if _, err := NewUpstreamFactory(config); err != nil {
		t.Fatal(err)
	}
	for _, proxy := range []string{
		"http://127.0.0.1:1080", "socks5://127.0.0.1", "socks5://user@127.0.0.1:1080",
		"socks5://127.0.0.1:0", "socks5://127.0.0.1:70000",
	} {
		config.ProxyURL = proxy
		if _, err := NewUpstreamFactory(config); err == nil {
			t.Fatalf("invalid proxy %q was accepted", proxy)
		}
	}
}

func TestSWuOpenFailurePreservesTypedAuthenticationFailure(t *testing.T) {
	proxyFailure := swuOpenFailure(errors.Join(errors.New("resolver context"), outerudp.ErrProxyDNSUnavailable))
	if proxyFailure.Code != "swu_proxy_dns_unavailable" || !errors.Is(proxyFailure, outerudp.ErrProxyDNSUnavailable) {
		t.Fatal(proxyFailure)
	}
	auth := errors.Join(errors.New("endpoint context"), ikev2.ErrNotifyAuthenticationFailed)
	result := swuOpenFailure(auth)
	if result.Code != "swu_authentication_failed" || !errors.Is(result, ikev2.ErrNotifyAuthenticationFailed) {
		t.Fatal("authentication failure lost its identity", result)
	}
	eap := errors.Join(ikev2.ErrInvalidAuthResponse, ikev2.ErrEAPFailure)
	if got := swuOpenFailure(eap); got.Code != "swu_authentication_failed" || !errors.Is(got, ikev2.ErrInvalidAuthResponse) || !errors.Is(got, ikev2.ErrEAPFailure) {
		t.Fatal("explicit EAP rejection lost its typed authentication classification", got)
	}
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, errors.New("AUTHENTICATION_FAILED text without typed evidence")} {
		if got := swuOpenFailure(cause); got.Code != "swu_open_failed" || !errors.Is(got, cause) {
			t.Fatal("untyped error was reclassified", got)
		}
	}
}

func TestNewUpstreamFactoryNormalizesPDNFamily(t *testing.T) {
	base := UpstreamConfig{
		LineID: "line-1", DeviceID: "device-1",
		Profile:   identity.Profile{IMSI: "234100000000001"},
		BrokerURL: "http://127.0.0.1:39002/v1/agent/aka", BrokerToken: strings.Repeat("a", 32),
	}
	for _, family := range []string{"", "auto", "v4", "v6", "dual", " V6 "} {
		base.PDNFamily = family
		factory, err := NewUpstreamFactory(base)
		if err != nil {
			t.Fatalf("family %q: %v", family, err)
		}
		want := strings.ToLower(strings.TrimSpace(family))
		if want == "" {
			want = "auto"
		}
		if factory.config.PDNFamily != want {
			t.Fatalf("family %q normalized to %q, want %q", family, factory.config.PDNFamily, want)
		}
	}
	base.PDNFamily = "automatic"
	if _, err := NewUpstreamFactory(base); err == nil {
		t.Fatal("unsupported PDN family was accepted")
	}
}

func TestResponderIdentityAndAutomaticPDNOrder(t *testing.T) {
	if got := swuruntime.ResponderIdentity("ims", "apn", "234", "15"); got != "ims" {
		t.Fatalf("bare IDr=%q", got)
	}
	if got := swuruntime.ResponderIdentity("ims", "fqdn", "234", "15"); got != "ims.apn.epc.mnc015.mcc234.pub.3gppnetwork.org" {
		t.Fatalf("FQDN IDr=%q", got)
	}
	for name, test := range map[string]struct {
		mode, mcc, mnc string
		want           []string
	}{
		"default":  {mode: "auto", mcc: "001", mnc: "01", want: []string{"v6", "dual", "v4"}},
		"vodafone": {mode: "auto", mcc: "234", mnc: "15", want: []string{"dual", "v6", "v4"}},
		"explicit": {mode: "v4", mcc: "234", mnc: "15", want: []string{"v4"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := swuruntime.PDNFamilyOrder(test.mode, test.mcc, test.mnc); !slices.Equal(got, test.want) {
				t.Fatalf("order=%v want=%v", got, test.want)
			}
		})
	}
	wantAttempts := []struct {
		family string
		offset uint64
	}{{"dual", 0}, {"v6", 0}, {"v4", 0}, {"dual", 1}, {"v6", 1}, {"v4", 1}}
	for attempt, want := range wantAttempts {
		family, offset := swuruntime.PDNAttempt("auto", "234", "15", uint64(attempt))
		if family != want.family || offset != want.offset {
			t.Fatalf("attempt=%d family=%s offset=%d", attempt, family, offset)
		}
	}
}

func TestFQDNIDRRequiresPLMN(t *testing.T) {
	config := UpstreamConfig{LineID: "line-1", DeviceID: "device-1",
		Profile: identity.Profile{IMSI: "234100000000001"}, IDRMode: "fqdn",
		BrokerURL: "http://127.0.0.1:39002/v1/agent/aka", BrokerToken: strings.Repeat("a", 32)}
	if _, err := NewUpstreamFactory(config); err == nil {
		t.Fatal("FQDN IDr without PLMN was accepted")
	}
	config.Profile.MCC, config.Profile.MNC = "234", "15"
	if _, err := NewUpstreamFactory(config); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticPDNSelectionPinsSuccessAndReopensAfterFailure(t *testing.T) {
	factory := &UpstreamFactory{config: UpstreamConfig{PDNFamily: "auto", Profile: identity.Profile{MCC: "234", MNC: "15"}}}
	family, offset, pinned := factory.beginNetworkAttempt()
	if family != "dual" || offset != 0 || pinned {
		t.Fatalf("first=%s/%d pinned=%t", family, offset, pinned)
	}
	factory.completeNetworkAttempt(family, pinned, true)
	family, _, pinned = factory.beginNetworkAttempt()
	if family != "dual" || !pinned {
		t.Fatalf("selected=%s pinned=%t", family, pinned)
	}
	factory.completeNetworkAttempt(family, pinned, false)
	family, _, pinned = factory.beginNetworkAttempt()
	if family == "" || pinned {
		t.Fatalf("reopened=%s pinned=%t", family, pinned)
	}
}

func TestNewUpstreamFactoryNormalizesIMSAPN(t *testing.T) {
	base := UpstreamConfig{
		LineID: "line-1", DeviceID: "device-1",
		Profile:   identity.Profile{IMSI: "234100000000001"},
		BrokerURL: "http://127.0.0.1:39002/v1/agent/aka", BrokerToken: strings.Repeat("a", 32),
	}
	factory, err := NewUpstreamFactory(base)
	if err != nil {
		t.Fatal(err)
	}
	if factory.config.IMSAPN != "ims" {
		t.Fatalf("default IMS APN=%q, want ims", factory.config.IMSAPN)
	}
	base.IMSAPN = " IMS-CUSTOM "
	factory, err = NewUpstreamFactory(base)
	if err != nil {
		t.Fatal(err)
	}
	if factory.config.IMSAPN != "ims-custom" {
		t.Fatalf("normalized IMS APN=%q, want ims-custom", factory.config.IMSAPN)
	}
}

func TestNewUpstreamFactoryDefaultsIMSToTCPWithUDPOverride(t *testing.T) {
	base := UpstreamConfig{
		LineID: "line-1", DeviceID: "device-1",
		Profile:   identity.Profile{IMSI: "234100000000001"},
		BrokerURL: "http://127.0.0.1:39002/v1/agent/aka", BrokerToken: strings.Repeat("a", 32),
	}
	factory, err := NewUpstreamFactory(base)
	if err != nil {
		t.Fatal(err)
	}
	if factory.config.SIPNetwork != "tcp" {
		t.Fatalf("default IMS network=%q, want tcp", factory.config.SIPNetwork)
	}
	base.SIPNetwork = "udp"
	factory, err = NewUpstreamFactory(base)
	if err != nil {
		t.Fatal(err)
	}
	if factory.config.SIPNetwork != "udp" {
		t.Fatalf("IMS network override=%q, want udp", factory.config.SIPNetwork)
	}
}

func TestContactUserIsStableUUID(t *testing.T) {
	got := swuruntime.ContactUser("line-1", "device-1", "trace-1")
	if got != swuruntime.ContactUser("line-1", "device-1", "trace-1") || len(got) != 36 || got[14] != '4' {
		t.Fatalf("contact user=%q", got)
	}
	if got == swuruntime.ContactUser("line-1", "device-2", "trace-1") {
		t.Fatal("different device produced the same contact user")
	}
}

func TestIMSRegisterDiagnosticPreservesCauseAndPacketEvidence(t *testing.T) {
	cause := errors.New("register timeout")
	err := imsRegisterDiagnostic(cause, []string{" 2001:db8::5 ", ""}, upstreamswu.PacketTunnelStats{
		OutboundInnerPackets: 3, OutboundESPPackets: 3, InboundESPPackets: 1, InvalidDrops: 1,
	})
	if !errors.Is(err, cause) {
		t.Fatalf("diagnostic lost cause: %v", err)
	}
	want := "P-CSCF candidates 2001:db8::5; SWu packets"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("diagnostic=%q, want %q", err, want)
	}
}

func TestSWUPDNConfigurationKeepsCPAndTrafficSelectorsInSameFamily(t *testing.T) {
	tests := []struct {
		family    string
		wantAttrs []uint16
		wantTS    []uint8
	}{
		{family: "v4", wantAttrs: []uint16{ikev2.ConfigInternalIPv4Address, ikev2.ConfigInternalIPv4DNS, ikev2.ConfigPCSCFIPv4Address}, wantTS: []uint8{ikev2.TSIPv4AddressRange}},
		{family: "v6", wantAttrs: []uint16{ikev2.ConfigInternalIPv6Address, ikev2.ConfigInternalIPv6DNS, ikev2.ConfigPCSCFIPv6Address}, wantTS: []uint8{ikev2.TSIPv6AddressRange}},
		{family: "dual", wantAttrs: []uint16{ikev2.ConfigInternalIPv4Address, ikev2.ConfigInternalIPv4DNS, ikev2.ConfigPCSCFIPv4Address, ikev2.ConfigInternalIPv6Address, ikev2.ConfigInternalIPv6DNS, ikev2.ConfigPCSCFIPv6Address}, wantTS: []uint8{ikev2.TSIPv4AddressRange, ikev2.TSIPv6AddressRange}},
	}
	for _, tt := range tests {
		configuration, selectors := swuruntime.SWUPDNConfiguration(tt.family)
		if len(configuration.Attributes) != len(tt.wantAttrs) || len(selectors.Selectors) != len(tt.wantTS) {
			t.Fatalf("family %s configuration=%+v selectors=%+v", tt.family, configuration, selectors)
		}
		for i, want := range tt.wantAttrs {
			if configuration.Attributes[i].Type != want {
				t.Fatalf("family %s attribute %d=%d, want %d", tt.family, i, configuration.Attributes[i].Type, want)
			}
		}
		for i, want := range tt.wantTS {
			if selectors.Selectors[i].Type != want {
				t.Fatalf("family %s selector %d=%d, want %d", tt.family, i, selectors.Selectors[i].Type, want)
			}
		}
	}
}

func TestSWUIKEProposalPrefersSHA256AndRetains3GPPCompatibility(t *testing.T) {
	offered := swuruntime.SWUIKEProposalForDH(ikev2.DHGroup2048BitMODP)
	if len(offered.Proposals) != 4 {
		t.Fatalf("proposals=%d, want 4", len(offered.Proposals))
	}
	want := []struct {
		bits, prf, integrity uint16
	}{
		{256, ikev2.PRF_HMAC_SHA2_256, ikev2.INTEG_HMAC_SHA2_256_128},
		{128, ikev2.PRF_HMAC_SHA2_256, ikev2.INTEG_HMAC_SHA2_256_128},
		{256, ikev2.PRF_HMAC_SHA1, ikev2.INTEG_HMAC_SHA1_96},
		{128, ikev2.PRF_HMAC_SHA1, ikev2.INTEG_HMAC_SHA1_96},
	}
	for i, proposal := range offered.Proposals {
		if proposal.Number != uint8(i+1) || proposal.ProtocolID != ikev2.ProtocolIKE || len(proposal.Transforms) != 4 {
			t.Fatalf("proposal %d=%+v", i, proposal)
		}
		if proposal.Transforms[0].ID != ikev2.ENCR_AES_CBC || ikeTransformKeyLength(proposal.Transforms[0]) != want[i].bits ||
			proposal.Transforms[1].ID != want[i].prf ||
			proposal.Transforms[2].ID != want[i].integrity ||
			proposal.Transforms[3].ID != ikev2.DHGroup2048BitMODP {
			t.Fatalf("proposal %d transforms=%+v", i, proposal.Transforms)
		}
		selected := ikev2.SecurityAssociation{Proposals: []ikev2.Proposal{proposal}}
		if err := ikev2.ValidateSelectedSA(offered, selected); err != nil {
			t.Fatalf("proposal %d cannot be selected: %v", i, err)
		}
	}
	if _, err := offered.MarshalBinary(); err != nil {
		t.Fatalf("marshal proposal: %v", err)
	}
}

func TestSWUIKEInitFallsBackOnceWithFreshGroup2Exchange(t *testing.T) {
	calls := 0
	initial := ikev2.InitConfig{
		SA: swuruntime.SWUIKEProposalForDH(ikev2.DHGroup2048BitMODP), InitiatorSPI: 41,
		NonceI: []byte("rejected-nonce"), X25519PrivateKey: []byte("rejected-key"),
	}
	want := ikev2.InitResult{InitiatorSPI: 82}
	got, err := swuruntime.RunSWUIKEInitWith(context.Background(), initial, func(_ context.Context, config ikev2.InitConfig) (ikev2.InitResult, error) {
		calls++
		if calls == 1 {
			return ikev2.InitResult{}, ikev2.NotifyErrorFor(ikev2.Notify{NotifyType: ikev2.NotifyNoProposalChosen})
		}
		if firstIKEProposalDH(config.SA) != ikev2.DHGroup1024BitMODP {
			t.Fatalf("fallback DH=%d, want group 2", firstIKEProposalDH(config.SA))
		}
		if config.InitiatorSPI != 0 || len(config.NonceI) != 0 || len(config.X25519PrivateKey) != 0 {
			t.Fatalf("fallback reused rejected exchange material: %+v", config)
		}
		return want, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || got.InitiatorSPI != want.InitiatorSPI {
		t.Fatalf("calls=%d result=%+v", calls, got)
	}
}

func TestSWUIKEInitDoesNotFallbackOnUnrelatedFailure(t *testing.T) {
	calls := 0
	wantErr := errors.New("transport timeout")
	_, err := swuruntime.RunSWUIKEInitWith(context.Background(), ikev2.InitConfig{}, func(context.Context, ikev2.InitConfig) (ikev2.InitResult, error) {
		calls++
		return ikev2.InitResult{}, wantErr
	})
	if !errors.Is(err, wantErr) || calls != 1 {
		t.Fatalf("error=%v calls=%d", err, calls)
	}
}

func TestLegacyIKEFallbackRequiresExactNegotiationSignal(t *testing.T) {
	invalidGroup2 := ikev2.NotifyErrorFor(ikev2.Notify{
		NotifyType: ikev2.NotifyInvalidKEPayload, NotificationData: []byte{0, byte(ikev2.DHGroup1024BitMODP)},
	})
	invalidGroup14 := ikev2.NotifyErrorFor(ikev2.Notify{
		NotifyType: ikev2.NotifyInvalidKEPayload, NotificationData: []byte{0, byte(ikev2.DHGroup2048BitMODP)},
	})
	if !swuruntime.ShouldFallbackLegacyIKE(invalidGroup2) {
		t.Fatal("explicit group 2 INVALID_KE_PAYLOAD did not permit one legacy fallback")
	}
	if swuruntime.ShouldFallbackLegacyIKE(invalidGroup14) || swuruntime.ShouldFallbackLegacyIKE(errors.New("no proposal text only")) {
		t.Fatal("legacy fallback accepted an unsupported or untyped error")
	}
}

type captureSDPCodecTransport struct {
	lastOffer string
}

func (c *captureSDPCodecTransport) RoundTripInvite(_ context.Context, req voiceclient.SIPRequestMessage, _ voiceclient.ProvisionalResponseHandler) (voiceclient.SIPResponse, error) {
	c.lastOffer = string(req.Body)
	return voiceclient.SIPResponse{}, errors.New("stop after capturing SDP offer")
}
func (c *captureSDPCodecTransport) RoundTripRequest(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	return voiceclient.SIPResponse{}, errors.New("unexpected")
}
func (c *captureSDPCodecTransport) WriteRequest(context.Context, voiceclient.SIPRequestMessage) error {
	return nil
}

func TestNewUpstreamFactoryAndRuntimeHonorConfiguredCodec(t *testing.T) {
	base := UpstreamConfig{
		LineID: "line-1", DeviceID: "device-1",
		Profile:   identity.Profile{IMSI: "234100000000001"},
		BrokerURL: "http://127.0.0.1:39002/v1/agent/aka", BrokerToken: strings.Repeat("a", 32),
	}
	for _, tc := range []struct {
		input string
		want  media.Codec
	}{
		{input: "", want: media.CodecAMR},
		{input: "AMR", want: media.CodecAMR},
		{input: "pcmu", want: media.CodecPCMU},
		{input: "PCMA", want: media.CodecPCMA},
	} {
		cfg := base
		cfg.Codec = tc.input
		factory, err := NewUpstreamFactory(cfg)
		if err != nil {
			t.Fatalf("NewUpstreamFactory(%q) failed: %v", tc.input, err)
		}
		if factory.codec != tc.want {
			t.Fatalf("NewUpstreamFactory(%q).codec = %q, want %q", tc.input, factory.codec, tc.want)
		}
	}
	bad := base
	bad.Codec = "OPUS"
	if _, err := NewUpstreamFactory(bad); err == nil {
		t.Fatal("expected unsupported codec to be rejected")
	}

	// Verify runtime.StartMediaCall uses the configured codec in the SDP offer (Bug 6).
	for _, tc := range []struct {
		codec    media.Codec
		wantLine string
	}{
		{codec: media.CodecPCMU, wantLine: "a=rtpmap:0 PCMU/8000"},
		{codec: media.CodecPCMA, wantLine: "a=rtpmap:8 PCMA/8000"},
	} {
		stack, err := usernet.Open(context.Background(), cleanupPacketSink{}, usernet.Config{
			Addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")},
		})
		if err != nil {
			t.Fatal(err)
		}
		peer := &captureSDPCodecTransport{}
		rt := &upstreamRuntime{
			stack:    stack,
			localIP:  "192.0.2.10",
			deviceID: "dev-codec",
			codec:    tc.codec,
		}
		rt.core.SetRegistration(runtimehost.IMSRegistrationResult{
			Registered:     true,
			VoiceTransport: peer,
			Profile:        voiceclient.IMSProfile{IMPU: "sip:self@ims.test", Domain: "ims.test"},
			Binding:        voiceclient.RegistrationBinding{ContactURI: "sip:self@192.0.2.10:5060", PublicIdentity: "sip:self@ims.test"},
		})
		_, _ = rt.StartMediaCall(context.Background(), vowifiipc.StartCallRequest{
			OperationID: "op-1", CallID: "call-1", Callee: "+447700900123", MediaBufferMS: 200,
		})
		_ = stack.Close(context.Background())
		if !strings.Contains(peer.lastOffer, tc.wantLine) {
			t.Fatalf("Bug 6 failed for %s: expected %q in SDP offer, got:\n%s", tc.codec, tc.wantLine, peer.lastOffer)
		}
	}
}

func firstIKEProposalDH(sa ikev2.SecurityAssociation) uint16 {
	if len(sa.Proposals) == 0 {
		return 0
	}
	for _, transform := range sa.Proposals[0].Transforms {
		if transform.Type == ikev2.TransformDHRGroup {
			return transform.ID
		}
	}
	return 0
}

func ikeTransformKeyLength(transform ikev2.Transform) uint16 {
	for _, attribute := range transform.Attributes {
		if attribute.Type == ikev2.AttributeKeyLength && len(attribute.Value) == 2 {
			return uint16(attribute.Value[0])<<8 | uint16(attribute.Value[1])
		}
	}
	return 0
}
