// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/agentaka"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

func expectedServiceCarrierPANI(seed, country string) string {
	sum := sha256.Sum256([]byte("mdd-pani:" + seed))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	return fmt.Sprintf("IEEE-802.11; i-wlan-node-id=%q;country=%s", hex.EncodeToString(node[:]), country)
}

func TestUKVoWiFiRegressionUpstreamFactoryCarrierSIPDefaults(t *testing.T) {
	base := UpstreamConfig{
		LineID: "line-uk-1", DeviceID: "device-uk-1",
		BrokerURL: "http://127.0.0.1:39002/v1/agent/aka", BrokerToken: strings.Repeat("b", 32),
	}

	cases := []struct {
		name              string
		profile           identity.Profile
		cardID            string
		explicitPANI      string
		explicitAccess    string
		wantPANI          string
		wantAccess        string
		wantPreserveBlank bool
	}{
		{
			name:       "uk_o2_card_seed",
			profile:    identity.Profile{IMSI: "234100000000001", MCC: "234", MNC: "10"},
			cardID:     "8944100000000000001",
			wantPANI:   expectedServiceCarrierPANI("8944100000000000001", "GB"),
			wantAccess: "wlan1",
		},
		{
			name:              "uk_ee_imsi_fallback_without_mutating_profile_plmn",
			profile:           identity.Profile{IMSI: "234330000000002"},
			wantPANI:          expectedServiceCarrierPANI("234330000000002", "GB"),
			wantAccess:        "wlan1",
			wantPreserveBlank: true,
		},
		{
			name:       "uk_235_plmn",
			profile:    identity.Profile{IMSI: "235020000000003", MCC: "235", MNC: "02"},
			cardID:     "8944500000000000003",
			wantPANI:   expectedServiceCarrierPANI("8944500000000000003", "GB"),
			wantAccess: "wlan1",
		},
		{
			name:       "fr_free_208_15",
			profile:    identity.Profile{IMSI: "208150000000004", MCC: "208", MNC: "15"},
			cardID:     "8933150000000000004",
			wantPANI:   expectedServiceCarrierPANI("8933150000000000004", "FR"),
			wantAccess: "wlan1",
		},
		{
			name:           "explicit_override_preserved",
			profile:        identity.Profile{IMSI: "234100000000005", MCC: "234", MNC: "10"},
			cardID:         "8944100000000000005",
			explicitPANI:   `IEEE-802.11; i-wlan-node-id="02abcdef0123";country=GB`,
			explicitAccess: "wlan-explicit",
			wantPANI:       `IEEE-802.11; i-wlan-node-id="02abcdef0123";country=GB`,
			wantAccess:     "wlan-explicit",
		},
		{
			name:       "uncharacterised_001_01_unchanged",
			profile:    identity.Profile{IMSI: "001010000000006", MCC: "001", MNC: "01"},
			cardID:     "8901010000000000006",
			wantPANI:   "",
			wantAccess: "",
		},
	}

	for _, tc := range cases {
		cfg := base
		cfg.Profile = tc.profile
		cfg.Agent = agentaka.Config{CardID: tc.cardID}
		cfg.AccessNetworkInfo = tc.explicitPANI
		cfg.AccessType = tc.explicitAccess
		factory, err := NewUpstreamFactory(cfg)
		if err != nil {
			t.Fatalf("%s: NewUpstreamFactory() error = %v", tc.name, err)
		}
		if factory.config.AccessNetworkInfo != tc.wantPANI || factory.config.AccessType != tc.wantAccess {
			t.Fatalf("UpstreamFactory omitted carrier SIP presentation defaults (%s): got pani=%q access=%q, want pani=%q access=%q",
				tc.name, factory.config.AccessNetworkInfo, factory.config.AccessType, tc.wantPANI, tc.wantAccess)
		}
		if tc.wantPreserveBlank && (factory.config.Profile.MCC != "" || factory.config.Profile.MNC != "") {
			t.Fatalf("%s: NewUpstreamFactory mutated blank Profile PLMN: %+v", tc.name, factory.config.Profile)
		}
	}
}

func TestUKVoWiFiRegressionInboundSIPMessageAlphanumericBinaryAndRPError(t *testing.T) {
	clientPackets, serverPackets := messagingPacketPair()
	clientStack, err := usernet.Open(context.Background(), clientPackets, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	serverStack, err := usernet.Open(context.Background(), serverPackets, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = clientStack.Close(ctx)
		_ = serverStack.Close(ctx)
	})

	sink := &captureMessageSink{}
	eventIdentity := func(eventID string, kind providermessages.Kind) providermessages.Event {
		return providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion, EventID: "gen-uk:" + eventID,
			LineID: "line-uk-1", ProviderID: "native", ProcessGeneration: "gen-uk",
			Kind: kind, ObservedAt: time.Now().UTC(),
		}
	}
	tracker := newMessageTracker(sink, eventIdentity)
	msgService := messaging.NewService("device-uk-1", "234100000000001", tracker, nil)
	inbound, err := newInboundMessaging(msgService, tracker, sink)
	if err != nil {
		t.Fatal(err)
	}

	ukPANI := expectedServiceCarrierPANI("8944100000000000001", "GB")
	flow := &voiceclient.WireSIPFlow{
		Network: "udp4", ServerAddr: "10.0.0.2:5060", LocalAddr: "10.0.0.1:5060",
		Timeout: 2 * time.Second, DialContext: clientStack.DialContext, DialContextLocal: clientStack.DialContextLocal,
		IncomingHandler: inbound,
	}
	inbound.server.Profile = voiceclient.IMSProfile{
		IMPU: "sip:234100000000001@uk.ims.example", Domain: "uk.ims.example",
		AccessNetworkInfo: ukPANI,
	}
	inbound.server.Registration = voiceclient.RegistrationBinding{
		PublicIdentity: "sip:234100000000001@uk.ims.example", ContactURI: "sip:ue@10.0.0.1:5060",
	}
	inbound.server.CarrierTransport = flow
	inbound.registrationSnapshot = func() (runtimehost.IMSRegistrationResult, uint64) {
		return runtimehost.IMSRegistrationResult{
			Registered: true, Profile: inbound.server.Profile,
			Binding: inbound.server.Registration, VoiceTransport: flow,
		}, 0
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = inbound.Close(ctx)
		_ = flow.Close()
	})

	server, err := serverStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5060")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	var flowSource net.Addr
	establishErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 65535)
		_ = server.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, source, readErr := server.ReadFrom(buf)
		if readErr != nil {
			establishErr <- readErr
			return
		}
		req, parseErr := voiceclient.ParseSIPRequest(buf[:n])
		if parseErr != nil {
			establishErr <- parseErr
			return
		}
		resp, buildErr := voiceclient.BuildSIPResponseWire(req, 200, "OK", nil, nil)
		if buildErr == nil {
			_, buildErr = server.WriteTo(resp, source)
		}
		flowSource = source
		establishErr <- buildErr
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := flow.RoundTripRequest(ctx, voiceclient.SIPRequestMessage{
		Method: "OPTIONS", URI: "sip:uk.ims.example",
		Headers: map[string]string{
			"From": "<sip:234100000000001@uk.ims.example>;tag=local", "To": "<sip:uk.ims.example>",
			"Call-ID": "establish-uk-sms-flow", "CSeq": "1 OPTIONS", "Max-Forwards": "70",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-establishErr; err != nil {
		t.Fatal(err)
	}
	if err := inbound.Start(flow); err != nil {
		t.Fatal(err)
	}

	deliveries := []struct {
		callID     string
		mr         byte
		tpduHex    string
		wantSender string
		wantBody   string
	}{
		{
			callID:     "mt-sms-giffgaff",
			mr:         0x21,
			tpduHex:    "000ED0E7B4D97C0E9BCD00006270502143650005E8329BFD06",
			wantSender: "giffgaff",
			wantBody:   "hello",
		},
		{
			callID:     "mt-sms-o2-uk",
			mr:         0x22,
			tpduHex:    "0009D04F59ABBA0400006270502143750005E8329BFD06",
			wantSender: "O2-UK",
			wantBody:   "hello",
		},
		{
			callID:     "mt-sms-8bit-ota",
			mr:         0x23,
			tpduHex:    "0005810180F67FF66270502143850004DEADBEEF",
			wantSender: "10086",
			wantBody:   "0xdeadbeef",
		},
	}

	buf := make([]byte, 65535)
	for i, item := range deliveries {
		tpdu, decodeErr := hex.DecodeString(item.tpduHex)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		rpData := append([]byte{0x01, item.mr, 0x00, 0x00, byte(len(tpdu))}, tpdu...)
		wire := fmt.Sprintf("MESSAGE sip:ue@10.0.0.1:5060 SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK-%s\r\nFrom: <sip:ipsmgw@uk.ims.example>;tag=gw-%d\r\nTo: <sip:234100000000001@uk.ims.example>\r\nP-Asserted-Identity: <sip:ipsmgw@uk.ims.example>\r\nCall-ID: %s\r\nCSeq: 1 MESSAGE\r\nMax-Forwards: 70\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
			item.callID, i+1, item.callID, messaging.IMS3GPPSMSContentType, len(rpData), string(rpData))
		if _, err := server.WriteTo([]byte(wire), flowSource); err != nil {
			t.Fatal(err)
		}

		var got200, gotRPAck bool
		for step := 0; step < 2; step++ {
			_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, peerAddr, readErr := server.ReadFrom(buf)
			if readErr != nil {
				t.Fatalf("inbound SIP MESSAGE alphanumeric/binary/RP-ERROR wire contract failed (%s): read error=%v", item.callID, readErr)
			}
			if bytes.HasPrefix(buf[:n], []byte("SIP/2.0 ")) {
				resp, parseErr := voiceclient.ParseSIPResponse(buf[:n])
				if parseErr != nil || resp.StatusCode != 200 || len(resp.Body) != 0 ||
					len(resp.Headers["P-Access-Network-Info"]) != 1 || resp.Headers["P-Access-Network-Info"][0] != ukPANI {
					t.Fatalf("inbound SIP MESSAGE alphanumeric/binary/RP-ERROR wire contract failed (%s): SIP response=%+v err=%v", item.callID, resp, parseErr)
				}
				got200 = true
				continue
			}
			reportReq, parseErr := voiceclient.ParseSIPRequest(buf[:n])
			if parseErr != nil || reportReq.Method != "MESSAGE" || reportReq.URI != "sip:ipsmgw@uk.ims.example" ||
				!bytes.Equal(reportReq.Body, messaging.BuildSMSRPAck(item.mr)) ||
				len(reportReq.Headers["P-Access-Network-Info"]) != 1 || reportReq.Headers["P-Access-Network-Info"][0] != ukPANI {
				t.Fatalf("inbound SIP MESSAGE alphanumeric/binary/RP-ERROR wire contract failed (%s): RP-ACK request=%+v err=%v", item.callID, reportReq, parseErr)
			}
			ackWire, buildErr := voiceclient.BuildSIPResponseWire(reportReq, 202, "Accepted", nil, nil)
			if buildErr != nil {
				t.Fatal(buildErr)
			}
			if _, err := server.WriteTo(ackWire, peerAddr); err != nil {
				t.Fatal(err)
			}
			gotRPAck = true
		}
		if !got200 || !gotRPAck {
			t.Fatalf("inbound SIP MESSAGE alphanumeric/binary/RP-ERROR wire contract failed (%s): got200=%t gotRPAck=%t", item.callID, got200, gotRPAck)
		}
	}

	if len(sink.events) != 3 ||
		sink.events[0].Sender != "giffgaff" || sink.events[0].Body != "hello" ||
		sink.events[1].Sender != "O2-UK" || sink.events[1].Body != "hello" ||
		sink.events[2].Sender != "10086" || sink.events[2].Body != "0xdeadbeef" {
		t.Fatalf("inbound SIP MESSAGE alphanumeric/binary/RP-ERROR wire contract failed: events=%+v", sink.events)
	}

	// Malformed RP-DATA (valid RP-DATA header with truncated SMS-DELIVER TPDU)
	// must preserve RP-ERROR on the 400 response rather than stripping it empty.
	malformedRPData := []byte{0x01, 0x45, 0x00, 0x00, 0x02, 0x00, 0xff}
	malformedWire := fmt.Sprintf("MESSAGE sip:ue@10.0.0.1:5060 SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK-bad-rpdata\r\nFrom: <sip:ipsmgw@uk.ims.example>;tag=gw-bad\r\nTo: <sip:234100000000001@uk.ims.example>\r\nP-Asserted-Identity: <sip:ipsmgw@uk.ims.example>\r\nCall-ID: mt-sms-bad-rpdata\r\nCSeq: 1 MESSAGE\r\nMax-Forwards: 70\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
		messaging.IMS3GPPSMSContentType, len(malformedRPData), string(malformedRPData))
	if _, err := server.WriteTo([]byte(malformedWire), flowSource); err != nil {
		t.Fatal(err)
	}
	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := server.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read malformed RP-DATA response: %v", err)
	}
	badResp, err := voiceclient.ParseSIPResponse(buf[:n])
	wantRPError := messaging.BuildSMSRPError(0x45, messaging.SMSRPCauseTemporaryFailure)
	if err != nil || badResp.StatusCode != 400 ||
		len(badResp.Headers["Content-Type"]) != 1 || badResp.Headers["Content-Type"][0] != messaging.IMS3GPPSMSContentType ||
		!bytes.Equal(badResp.Body, wantRPError) {
		t.Fatalf("inbound SIP MESSAGE alphanumeric/binary/RP-ERROR wire contract failed: 400 response stripped RP-ERROR: resp=%+v err=%v", badResp, err)
	}
}

func TestUKVoWiFiRegressionInboundInviteOverWireSIPFlowUASAndByeHeaders(t *testing.T) {
	clientPackets, serverPackets := messagingPacketPair()
	clientStack, err := usernet.Open(context.Background(), clientPackets, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	serverStack, err := usernet.Open(context.Background(), serverPackets, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = clientStack.Close(ctx)
		_ = serverStack.Close(ctx)
	})

	peerRTP, err := serverStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5000")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTP.Close()
	peerRTCP, err := serverStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5001")
	if err != nil {
		t.Fatal(err)
	}
	defer peerRTCP.Close()

	sink := &captureMessageSink{}
	tracker := newMessageTracker(sink, func(eventID string, kind providermessages.Kind) providermessages.Event {
		return providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion, EventID: "gen-uk-voice:" + eventID,
			LineID: "line-uk-voice", ProviderID: "native", ProcessGeneration: "gen-uk-voice",
			Kind: kind, ObservedAt: time.Now().UTC(),
		}
	})
	msgService := messaging.NewService("device-uk-voice", "234100000000001", tracker, nil)
	inbound, err := newInboundMessaging(msgService, tracker, sink)
	if err != nil {
		t.Fatal(err)
	}

	initialPANI := expectedServiceCarrierPANI("8944100000000000001", "GB")
	initialProfile := voiceclient.IMSProfile{
		IMPU: "sip:234100000000001@uk.ims.example", Domain: "uk.ims.example",
		AccessNetworkInfo: initialPANI,
	}
	initialBinding := voiceclient.RegistrationBinding{
		PublicIdentity: "sip:234100000000001@uk.ims.example",
		ContactURI:     "sip:ue@10.0.0.1:5060",
		ServiceRoutes:  []string{"<sip:orig-scscf.uk.ims.example;lr>"},
	}

	flow := &voiceclient.WireSIPFlow{
		Network: "udp4", ServerAddr: "10.0.0.2:5060", LocalAddr: "10.0.0.1:5060",
		Timeout: 2 * time.Second, DialContext: clientStack.DialContext, DialContextLocal: clientStack.DialContextLocal,
		IncomingHandler: inbound,
	}

	var regMu sync.Mutex
	activeProfile := initialProfile
	inbound.registrationSnapshot = func() (runtimehost.IMSRegistrationResult, uint64) {
		regMu.Lock()
		defer regMu.Unlock()
		return runtimehost.IMSRegistrationResult{
			Registered: true, Profile: activeProfile, Binding: initialBinding, VoiceTransport: flow,
		}, 0
	}
	if err := inbound.ConfigureVoice(clientStack, "10.0.0.1", initialBinding.ContactURI, "local-mt-tag", "vowifi-go", initialProfile, initialBinding, flow); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = inbound.Close(ctx)
		_ = flow.Close()
	})

	server, err := serverStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5060")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	var flowSource net.Addr
	establishErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 65535)
		_ = server.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, source, readErr := server.ReadFrom(buf)
		if readErr != nil {
			establishErr <- readErr
			return
		}
		req, parseErr := voiceclient.ParseSIPRequest(buf[:n])
		if parseErr != nil {
			establishErr <- parseErr
			return
		}
		resp, buildErr := voiceclient.BuildSIPResponseWire(req, 200, "OK", nil, nil)
		if buildErr == nil {
			_, buildErr = server.WriteTo(resp, source)
		}
		flowSource = source
		establishErr <- buildErr
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := flow.RoundTripRequest(ctx, voiceclient.SIPRequestMessage{
		Method: "OPTIONS", URI: "sip:uk.ims.example",
		Headers: map[string]string{
			"From": "<sip:234100000000001@uk.ims.example>;tag=init", "To": "<sip:uk.ims.example>",
			"Call-ID": "establish-uk-voice-flow", "CSeq": "1 OPTIONS", "Max-Forwards": "70",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-establishErr; err != nil {
		t.Fatal(err)
	}
	if err := inbound.Start(flow); err != nil {
		t.Fatal(err)
	}

	wantRoutes := []string{"<sip:pcscf1.uk.ims.example;lr>", "<sip:scscf1.uk.ims.example;lr>"}
	sdpOffer := "v=0\r\no=carrier 1 1 IN IP4 10.0.0.2\r\ns=call\r\nc=IN IP4 10.0.0.2\r\nt=0 0\r\nm=audio 5000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\na=rtcp:5001\r\na=sendrecv\r\na=ptime:20\r\n"
	inviteWire := fmt.Sprintf(
		"INVITE sip:ue@10.0.0.1:5060 SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK-mt-invite-1\r\nRecord-Route: %s\r\nRecord-Route: %s\r\nFrom: <sip:+447700900123@uk.ims.example>;tag=carrier-tag\r\nTo: <sip:234100000000001@uk.ims.example>\r\nCall-ID: uk-service-mt-1\r\nCSeq: 1 INVITE\r\nContact: <sip:tas@10.0.0.2:5060>\r\nMax-Forwards: 70\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
		wantRoutes[0], wantRoutes[1], len(sdpOffer), sdpOffer,
	)
	if _, err := server.WriteTo([]byte(inviteWire), flowSource); err != nil {
		t.Fatal(err)
	}

	readSIPResponse := func() voiceclient.SIPResponse {
		t.Helper()
		buf := make([]byte, 65535)
		_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, readErr := server.ReadFrom(buf)
		if readErr != nil {
			t.Fatalf("inbound INVITE over WireSIPFlow violated UAS To-tag/Record-Route/PANI contract: read error=%v", readErr)
		}
		resp, parseErr := voiceclient.ParseSIPResponse(buf[:n])
		if parseErr != nil {
			t.Fatalf("inbound INVITE over WireSIPFlow violated UAS To-tag/Record-Route/PANI contract: parse error=%v raw=%q", parseErr, buf[:n])
		}
		return resp
	}

	trying := readSIPResponse()
	ringing := readSIPResponse()
	if trying.StatusCode != 100 || len(trying.Headers["To"]) != 1 || strings.Contains(trying.Headers["To"][0], ";tag=") {
		t.Fatalf("inbound INVITE over WireSIPFlow violated UAS To-tag/Record-Route/PANI contract on 100 Trying: %+v", trying)
	}
	if ringing.StatusCode != 180 || len(ringing.Headers["To"]) != 1 ||
		ringing.Headers["To"][0] != "<sip:234100000000001@uk.ims.example>;tag=local-mt-tag" ||
		!slices.Equal(ringing.Headers["Record-Route"], wantRoutes) ||
		len(ringing.Headers["P-Access-Network-Info"]) != 1 || ringing.Headers["P-Access-Network-Info"][0] != initialPANI {
		t.Fatalf("inbound INVITE over WireSIPFlow violated UAS To-tag/Record-Route/PANI contract on 180 Ringing: %+v", ringing)
	}

	call, err := inbound.AnswerCall(ctx, "uk-service-mt-1", 200)
	if err != nil {
		t.Fatalf("AnswerCall() error = %v", err)
	}
	okResp := readSIPResponse()
	if okResp.StatusCode != 200 || len(okResp.Headers["To"]) != 1 ||
		okResp.Headers["To"][0] != "<sip:234100000000001@uk.ims.example>;tag=local-mt-tag" ||
		!slices.Equal(okResp.Headers["Record-Route"], wantRoutes) ||
		len(okResp.Headers["P-Access-Network-Info"]) != 1 || okResp.Headers["P-Access-Network-Info"][0] != initialPANI {
		t.Fatalf("inbound INVITE over WireSIPFlow violated UAS To-tag/Record-Route/PANI contract on 200 OK: %+v", okResp)
	}

	ackWire := "ACK sip:ue@10.0.0.1:5060 SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK-mt-ack-1\r\nFrom: <sip:+447700900123@uk.ims.example>;tag=carrier-tag\r\nTo: <sip:234100000000001@uk.ims.example>;tag=local-mt-tag\r\nCall-ID: uk-service-mt-1\r\nCSeq: 1 ACK\r\nMax-Forwards: 70\r\nContent-Length: 0\r\n\r\n"
	if _, err := server.WriteTo([]byte(ackWire), flowSource); err != nil {
		t.Fatal(err)
	}

	byeObserved := make(chan voiceclient.SIPIncomingRequest, 1)
	go func() {
		defer close(byeObserved)
		buf := make([]byte, 65535)
		_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, peerAddr, readErr := server.ReadFrom(buf)
		if readErr != nil {
			return
		}
		req, parseErr := voiceclient.ParseSIPRequest(buf[:n])
		if parseErr != nil {
			return
		}
		byeOK, buildErr := voiceclient.BuildSIPResponseWire(req, 200, "OK", nil, nil)
		if buildErr == nil {
			_, _ = server.WriteTo(byeOK, peerAddr)
		}
		byeObserved <- req
	}()

	endRes, err := call.End(ctx)
	if err != nil || !endRes.Accepted || endRes.StatusCode != 200 {
		t.Fatalf("call.End() result=%+v err=%v", endRes, err)
	}
	byeReq := <-byeObserved
	if byeReq.Method != "BYE" ||
		len(byeReq.Headers["From"]) != 1 || byeReq.Headers["From"][0] != "<sip:234100000000001@uk.ims.example>;tag=local-mt-tag" ||
		len(byeReq.Headers["Route"]) != 1 || byeReq.Headers["Route"][0] != strings.Join(wantRoutes, ", ") ||
		len(byeReq.Headers["P-Access-Network-Info"]) != 1 || byeReq.Headers["P-Access-Network-Info"][0] != initialPANI {
		t.Fatalf("inbound INVITE over WireSIPFlow violated UAS To-tag/Record-Route/PANI contract on local BYE: %+v", byeReq)
	}

	// Same-process registration recovery refreshes UAS response PANI without
	// rewriting existing inbound.server.Registration routes.
	recoveredPANI := expectedServiceCarrierPANI("8944100000000000099", "GB")
	regMu.Lock()
	activeProfile.AccessNetworkInfo = recoveredPANI
	regMu.Unlock()

	optionsWire := "OPTIONS sip:ue@10.0.0.1:5060 SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK-mt-opt-1\r\nFrom: <sip:pcscf@uk.ims.example>;tag=opt-tag\r\nTo: <sip:234100000000001@uk.ims.example>\r\nCall-ID: uk-service-opt-1\r\nCSeq: 1 OPTIONS\r\nMax-Forwards: 70\r\nContent-Length: 0\r\n\r\n"
	if _, err := server.WriteTo([]byte(optionsWire), flowSource); err != nil {
		t.Fatal(err)
	}
	optResp := readSIPResponse()
	if optResp.StatusCode != 200 ||
		len(optResp.Headers["P-Access-Network-Info"]) != 1 || optResp.Headers["P-Access-Network-Info"][0] != recoveredPANI ||
		inbound.server.Registration.ServiceRoutes[0] != "<sip:orig-scscf.uk.ims.example;lr>" {
		t.Fatalf("post-recovery UAS response lost refreshed PANI or mutated call binding: resp=%+v reg=%+v", optResp, inbound.server.Registration)
	}
}
