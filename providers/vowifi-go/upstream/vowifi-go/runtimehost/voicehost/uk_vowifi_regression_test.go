package voicehost

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
)

type ukStreamingWireAdapter struct {
	server *IMSInboundWireServer
}

func (a ukStreamingWireAdapter) HandleSIPIncoming(ctx context.Context, req voiceclient.SIPIncomingRequest) []voiceclient.SIPIncomingResponse {
	responses, _ := a.server.HandleRequest(ctx, req)
	out := make([]voiceclient.SIPIncomingResponse, 0, len(responses))
	for _, resp := range responses {
		out = append(out, voiceclient.SIPIncomingResponse{
			StatusCode: resp.StatusCode, Reason: resp.Reason, Headers: resp.Headers,
			Body: append([]byte(nil), resp.Body...), NoResponse: resp.NoResponse,
		})
	}
	return out
}

func (a ukStreamingWireAdapter) HandleSIPIncomingStreaming(ctx context.Context, req voiceclient.SIPIncomingRequest, emit func(voiceclient.SIPIncomingResponse) error) error {
	return a.server.HandleRequestStreaming(ctx, req, func(resp IMSInboundWireResponse) error {
		return emit(voiceclient.SIPIncomingResponse{
			StatusCode: resp.StatusCode, Reason: resp.Reason, Headers: resp.Headers,
			Body: append([]byte(nil), resp.Body...), NoResponse: resp.NoResponse,
		})
	})
}

func TestUKVoWiFiRegressionWireSIPFlowUASInviteAndLocalBye(t *testing.T) {
	carrierConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket() error = %v", err)
	}
	defer carrierConn.Close()

	wantPANI := `IEEE-802.11; i-wlan-node-id="020000000001";country=GB`
	wantRoutes := []string{"<sip:pcscf1.uk.ims.example;lr>", "<sip:scscf1.uk.ims.example;lr>"}

	clientLeg := newProvisionalBlockingInboundTransport([]voiceclient.SIPResponse{{
		StatusCode: 180,
		Reason:     "Ringing",
		Headers: map[string][]string{
			"To":      {"<sip:user@uk.ims.example>;tag=browser-leg-tag"},
			"Contact": {"<sip:browser@127.0.0.1:5070>"},
		},
	}})

	server := &IMSInboundWireServer{
		Profile: voiceclient.IMSProfile{
			IMPU:              "sip:user@uk.ims.example",
			Domain:            "uk.ims.example",
			AccessNetworkInfo: wantPANI,
			VisitedNetworkID:  "uk.visited.example",
		},
		Registration: voiceclient.RegistrationBinding{
			PublicIdentity: "sip:user@uk.ims.example",
			ContactURI:     "sip:ue@127.0.0.1:5060",
		},
		ContactURI: "sip:ue@127.0.0.1:5060",
		LocalTag:   "ue-dialog-tag",
		UserAgent:  "vowifi-go",
	}
	server.Agent = &IMSInboundAgent{
		ClientTransport:  clientLeg,
		Profile:          server.Profile,
		Registration:     server.Registration,
		ClientContactURI: "sip:browser@127.0.0.1:5070",
		LocalContactURI:  server.ContactURI,
		LocalTag:         server.LocalTag,
		UserAgent:        server.UserAgent,
	}

	flow := &voiceclient.WireSIPFlow{
		Network:         "udp",
		ServerAddr:      carrierConn.LocalAddr().String(),
		Timeout:         2 * time.Second,
		IncomingHandler: ukStreamingWireAdapter{server: server},
	}
	defer flow.Close()
	server.CarrierTransport = flow

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	establishedCh := make(chan net.Addr, 1)
	go func() {
		buf := make([]byte, 65535)
		_ = carrierConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, source, readErr := carrierConn.ReadFrom(buf)
		if readErr != nil {
			return
		}
		req, parseErr := voiceclient.ParseSIPRequest(buf[:n])
		if parseErr != nil {
			return
		}
		okWire, buildErr := voiceclient.BuildSIPResponseWire(req, 200, "OK", nil, nil)
		if buildErr == nil {
			_, _ = carrierConn.WriteTo(okWire, source)
		}
		establishedCh <- source
	}()

	if _, err := flow.RoundTripRequest(ctx, voiceclient.SIPRequestMessage{
		Method: "OPTIONS",
		URI:    "sip:uk.ims.example",
		Headers: map[string]string{
			"From": "<sip:user@uk.ims.example>;tag=init", "To": "<sip:uk.ims.example>",
			"Call-ID": "establish-uk-flow", "CSeq": "1 OPTIONS", "Max-Forwards": "70",
		},
	}); err != nil {
		t.Fatalf("establish flow OPTIONS error = %v", err)
	}
	flowAddr := <-establishedCh

	serveDone := make(chan error, 1)
	go func() { serveDone <- flow.ServeIncoming(ctx) }()
	defer func() {
		cancel()
		<-serveDone
	}()

	inviteWire := wireIMSRequest(
		"uk-mt-call-1", "INVITE", 7, []byte(sampleSDP("203.0.113.10", 49170)),
		"Record-Route: "+wantRoutes[0]+"\r\nRecord-Route: "+wantRoutes[1]+"\r\n",
	)
	if _, err := carrierConn.WriteTo(inviteWire, flowAddr); err != nil {
		t.Fatalf("write INVITE error = %v", err)
	}

	readCarrierResponse := func() voiceclient.SIPResponse {
		t.Helper()
		buf := make([]byte, 65535)
		_ = carrierConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, readErr := carrierConn.ReadFrom(buf)
		if readErr != nil {
			t.Fatalf("carrier ReadFrom() error = %v", readErr)
		}
		resp, parseErr := voiceclient.ParseSIPResponse(buf[:n])
		if parseErr != nil {
			t.Fatalf("ParseSIPResponse() error = %v raw=%q", parseErr, buf[:n])
		}
		return resp
	}

	trying := readCarrierResponse()
	ringing := readCarrierResponse()
	_ = clientLeg.readRequest(t)

	if trying.StatusCode != 100 || strings.Contains(firstVoiceHeader(trying.Headers, "To"), ";tag=") ||
		len(trying.Headers["Record-Route"]) != 0 {
		t.Fatalf("IMSInboundWireServer over WireSIPFlow lost UAS dialog headers or PANI on 100 Trying: %+v", trying)
	}
	if ringing.StatusCode != 180 || len(ringing.Headers["To"]) != 1 ||
		ringing.Headers["To"][0] != "<sip:user@ims.example>;tag=ue-dialog-tag" ||
		!slices.Equal(ringing.Headers["Record-Route"], wantRoutes) ||
		firstVoiceHeader(ringing.Headers, "P-Access-Network-Info") != wantPANI ||
		firstVoiceHeader(ringing.Headers, "P-Visited-Network-ID") != `"uk.visited.example"` {
		t.Fatalf("IMSInboundWireServer over WireSIPFlow lost UAS dialog headers or PANI on 180 Ringing: %+v", ringing)
	}

	clientLeg.respond(voiceclient.SIPResponse{
		StatusCode: 200,
		Reason:     "OK",
		Headers: map[string][]string{
			"To":      {"<sip:user@uk.ims.example>;tag=browser-leg-tag"},
			"Contact": {"<sip:browser@127.0.0.1:5070>"},
		},
		Body: []byte(sampleSDP("127.0.0.1", 4002)),
	})

	okResp := readCarrierResponse()
	if okResp.StatusCode != 200 || len(okResp.Headers["To"]) != 1 ||
		okResp.Headers["To"][0] != "<sip:user@ims.example>;tag=ue-dialog-tag" ||
		!slices.Equal(okResp.Headers["Record-Route"], wantRoutes) ||
		firstVoiceHeader(okResp.Headers, "P-Access-Network-Info") != wantPANI ||
		firstVoiceHeader(okResp.Headers, "P-Visited-Network-ID") != `"uk.visited.example"` {
		t.Fatalf("IMSInboundWireServer over WireSIPFlow lost UAS dialog headers or PANI on 200 OK: %+v", okResp)
	}

	// Verify non-dialog responses (e.g. OPTIONS 200) do not copy Record-Route.
	nonDialogReq := voiceclient.SIPIncomingRequest{
		Method: "OPTIONS",
		URI:    "sip:user@ims.example",
		Headers: map[string][]string{
			"Via":          {"SIP/2.0/UDP 192.0.2.1:5060;branch=z9hG4bK-opt"},
			"Record-Route": wantRoutes,
			"To":           {"<sip:user@ims.example>"},
			"From":         {"<sip:peer@ims.example>;tag=peer"},
			"Call-ID":      {"opt-no-rr"},
			"CSeq":         {"1 OPTIONS"},
		},
	}
	nonDialogWire, err := voiceclient.BuildSIPResponseWire(nonDialogReq, 200, "OK", nil, nil)
	if err != nil {
		t.Fatalf("BuildSIPResponseWire(OPTIONS) error = %v", err)
	}
	nonDialogResp, err := voiceclient.ParseSIPResponse(nonDialogWire)
	if err != nil || len(nonDialogResp.Headers["Record-Route"]) != 0 {
		t.Fatalf("non-dialog OPTIONS 200 unexpectedly copied Record-Route: %+v err=%v", nonDialogResp, err)
	}

	byeObserved := make(chan voiceclient.SIPIncomingRequest, 1)
	go func() {
		defer close(byeObserved)
		buf := make([]byte, 65535)
		_ = carrierConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, source, readErr := carrierConn.ReadFrom(buf)
		if readErr != nil {
			return
		}
		req, parseErr := voiceclient.ParseSIPRequest(buf[:n])
		if parseErr != nil {
			return
		}
		byeOK, buildErr := voiceclient.BuildSIPResponseWire(req, 200, "OK", nil, nil)
		if buildErr == nil {
			_, _ = carrierConn.WriteTo(byeOK, source)
		}
		byeObserved <- req
	}()

	endResult, err := server.EndCarrierCallWithResult(context.Background(), "uk-mt-call-1")
	if err != nil || !endResult.Accepted || endResult.StatusCode != 200 {
		t.Fatalf("EndCarrierCallWithResult() result=%+v err=%v", endResult, err)
	}
	byeReq := <-byeObserved
	if byeReq.Method != "BYE" ||
		firstVoiceHeader(byeReq.Headers, "From") != "<sip:user@ims.example>;tag=ue-dialog-tag" ||
		firstVoiceHeader(byeReq.Headers, "Route") != strings.Join(wantRoutes, ", ") ||
		firstVoiceHeader(byeReq.Headers, "P-Access-Network-Info") != wantPANI ||
		firstVoiceHeader(byeReq.Headers, "P-Visited-Network-ID") != `"uk.visited.example"` {
		t.Fatalf("IMSInboundWireServer over WireSIPFlow lost UAS dialog headers or PANI on local BYE: %+v", byeReq)
	}
}
