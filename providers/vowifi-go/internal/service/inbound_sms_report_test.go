// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/imsinbound"
)

type smsReportPeer func(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error)

func (peer smsReportPeer) RoundTripRequest(ctx context.Context, request voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	return peer(ctx, request)
}

func (peer smsReportPeer) WriteRequest(context.Context, voiceclient.SIPRequestMessage) error {
	return errors.New("report requires a SIP response")
}

func incomingSMSFixture(t *testing.T, id string, mr byte) voiceclient.SIPIncomingRequest {
	t.Helper()
	// Upstream's SMS-DELIVER fixture includes a real SCTS and GSM-7 "hello".
	tpdu, err := hex.DecodeString("0005810180F600006270502143650005E8329BFD06")
	if err != nil {
		t.Fatal(err)
	}
	return voiceclient.SIPIncomingRequest{Method: "MESSAGE", URI: "sip:user@ims.example", Headers: map[string][]string{
		"Via":  {"SIP/2.0/UDP 192.0.2.1:5060;branch=z9hG4bK-" + id},
		"From": {"<sip:origin@ims.example>;tag=remote"}, "To": {"<sip:user@ims.example>"},
		"Call-ID": {id}, "CSeq": {"1 MESSAGE"}, "Max-Forwards": {"70"},
		"P-Asserted-Identity": {"\"SMS gateway\" <sip:ipsmgw@ims.example>"},
		"Content-Type":        {messaging.IMS3GPPSMSContentType},
	}, Body: append([]byte{1, mr, 0, 0, byte(len(tpdu))}, tpdu...)}
}

func newSMSReportReceiver(t *testing.T, sink MessageSink, generation string) *imsinbound.Handler {
	t.Helper()
	tracker := newMessageTracker(sink, func(id string, kind providermessages.Kind) providermessages.Event {
		return providermessages.Event{SchemaVersion: providermessages.SchemaVersion, EventID: generation + ":" + id,
			LineID: "line-1", ProviderID: "provider-1", ProcessGeneration: generation, Kind: kind, ObservedAt: time.Now()}
	})
	inbound, err := newInboundMessaging(messaging.NewService("device-1", "234100000000001", tracker, nil), tracker, sink)
	if err != nil {
		t.Fatal(err)
	}
	inbound.Server.Profile = voiceclient.IMSProfile{IMPU: "sip:user@ims.example", Domain: "ims.example"}
	inbound.Server.Registration = voiceclient.RegistrationBinding{PublicIdentity: "sip:user@ims.example", ContactURI: "sip:user@192.0.2.2:5060"}
	inbound.Server.ContactURI = inbound.Server.Registration.ContactURI
	inbound.RegistrationSnapshot = func() runtimehost.IMSRegistrationResult {
		return runtimehost.IMSRegistrationResult{Registered: true, Profile: inbound.Server.Profile,
			Binding: inbound.Server.Registration, VoiceTransport: inbound.Server.CarrierTransport}
	}
	return inbound
}

func TestInboundSMSReportUsesRecoveredRegistration(t *testing.T) {
	for _, recovery := range []string{"runtime_recovery", "maintenance_snapshot"} {
		t.Run(recovery, func(t *testing.T) {
			peer, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			flow := &voiceclient.WireSIPFlow{Network: "udp", ServerAddr: peer.LocalAddr().String(), Timeout: time.Second, MaxRetransmits: 1}
			defer flow.Close()
			sink := &recoverableMessageSink{}
			inbound := newSMSReportReceiver(t, sink, "generation-1")
			inbound.Server.Registration.ServiceRoutes = []string{"<sip:pcscf1.ims.example;lr>"}
			inbound.Server.Registration.SecurityVerify = []string{"ipsec-3gpp;spi-c=111;spi-s=112;port-c=5062;port-s=5063"}
			inbound.Server.CarrierTransport = smsReportPeer(func(context.Context, voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
				return voiceclient.SIPResponse{}, errors.New("SMS report used retired B1 transport")
			})
			initial := inbound.RegistrationSnapshot()
			current := initial
			current.Binding.ServiceRoutes = []string{"<sip:pcscf2.ims.example;lr>"}
			current.Binding.SecurityVerify = []string{"ipsec-3gpp;spi-c=221;spi-s=222;port-c=6062;port-s=6063"}
			current.Binding.ContactURI = "sip:user@192.0.2.22:6062"
			current.Profile.AccessNetworkInfo = "IEEE-802.11;i-wlan-node-id=020000000022"
			current.VoiceTransport = flow
			runtime := &upstreamRuntime{}
			if recovery == "runtime_recovery" {
				initialWithRecover := initial
				initialWithRecover.Recover = func(context.Context) (runtimehost.IMSRegistrationResult, error) { return current, nil }
				runtime.core.SetRegistration(initialWithRecover)
				if err := runtime.RecoverRegistration(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				initialWithSnap := initial
				initialWithSnap.Snapshot = func() runtimehost.IMSRegistrationResult { return current }
				runtime.core.SetRegistration(initialWithSnap)
			}
			inbound.RegistrationSnapshot = func() runtimehost.IMSRegistrationResult {
				reg, _ := runtime.registrationSnapshot()
				return reg
			}
			var responseWritten atomic.Bool
			observed := make(chan error, 1)
			go func() {
				_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
				buffer := make([]byte, 65535)
				n, addr, err := peer.ReadFrom(buffer)
				if err != nil {
					observed <- err
					return
				}
				report, err := voiceclient.ParseSIPRequest(buffer[:n])
				if err != nil {
					observed <- err
					return
				}
				if !responseWritten.Load() || report.Method != "MESSAGE" || report.URI != "sip:ipsmgw@ims.example" ||
					!bytes.Equal(report.Body, messaging.BuildSMSRPAck(42)) ||
					fmt.Sprint(report.Headers["In-Reply-To"]) != "[after-recovery]" ||
					fmt.Sprint(report.Headers["Route"]) != "[<sip:pcscf2.ims.example;lr>]" ||
					fmt.Sprint(report.Headers["Security-Verify"]) != fmt.Sprint(current.Binding.SecurityVerify) ||
					fmt.Sprint(report.Headers["P-Access-Network-Info"]) != "["+current.Profile.AccessNetworkInfo+"]" {
					observed <- fmt.Errorf("RP report did not use one current registration: %+v", report)
					return
				}
				ack, err := voiceclient.BuildSIPResponseWire(report, 202, "Accepted", nil, nil)
				if err == nil {
					_, err = peer.WriteTo(ack, addr)
				}
				observed <- err
			}()
			err = inbound.HandleSIPIncomingStreaming(t.Context(), incomingSMSFixture(t, "after-recovery", 42), func(response voiceclient.SIPIncomingResponse) error {
				if response.StatusCode != 200 || len(response.Body) != 0 || len(sink.events) != 1 {
					return errors.New("SIP response preceded persistence or contained an RP body")
				}
				// A later owner update must not change the transport chosen for B2.
				runtime.core.SetRegistration(initial)
				responseWritten.Store(true)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := <-observed; err != nil {
				t.Fatal(err)
			}
			if len(sink.events) != 1 || sink.events[0].Kind != providermessages.KindReceived || inbound.Tracker().PartsLen() != 0 {
				t.Fatal("RP report changed received identity or submitted a user SMS")
			}
			if inbound.Server.Registration.ServiceRoutes[0] != initial.Binding.ServiceRoutes[0] || inbound.Server.Registration.SecurityVerify[0] != initial.Binding.SecurityVerify[0] {
				t.Fatal("SMS report rewrote an existing call binding")
			}
		})
	}
}

func TestInboundSMSReportIsSeparateFromSIPResponse(t *testing.T) {
	for _, scenario := range []string{"success", "registered_network_context", "gateway_list", "gateway_repeated_headers", "queue_failure", "response_write_failure", "report_rejected", "missing_asserted_gateway", "ambiguous_gateway"} {
		t.Run(scenario, func(t *testing.T) {
			sink := &recoverableMessageSink{}
			if scenario == "queue_failure" {
				sink.err = errors.New("durable queue unavailable")
			}
			inbound := newSMSReportReceiver(t, sink, "generation-1")
			access, visited := "IEEE-802.11", ""
			if scenario == "registered_network_context" {
				access, visited = "IEEE-802.11;i-wlan-node-id=020000000001;country=GB", "visited.example"
				inbound.Server.Profile.AccessNetworkInfo = access
				inbound.Server.Profile.VisitedNetworkID = visited
			}
			request := incomingSMSFixture(t, "inbound-one", 42)
			if scenario == "missing_asserted_gateway" {
				delete(request.Headers, "P-Asserted-Identity")
			}
			if scenario == "gateway_list" {
				request.Headers["P-Asserted-Identity"] = []string{"<tel:+441234567890>, \"SMS, gateway\" <sip:ipsmgw@ims.example>"}
			}
			if scenario == "gateway_repeated_headers" {
				request.Headers["P-Asserted-Identity"] = []string{"<tel:+441234567890>", "<sip:ipsmgw@ims.example>"}
			}
			if scenario == "ambiguous_gateway" {
				request.Headers["P-Asserted-Identity"] = []string{"<sip:ipsmgw@ims.example>, <sip:another@ims.example>"}
			}
			success := scenario == "success" || scenario == "registered_network_context" || scenario == "gateway_list" || scenario == "gateway_repeated_headers"
			responseWritten, sends, status := false, 0, 0
			inbound.Server.CarrierTransport = smsReportPeer(func(ctx context.Context, report voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
				sends++
				if !responseWritten || len(sink.events) != 1 {
					t.Fatal("report sent before durable ingress and SIP response")
				}
				if _, bounded := ctx.Deadline(); !bounded {
					t.Error("report request has no deadline")
				}
				wantVisited := ""
				if visited != "" {
					wantVisited = `"` + visited + `"`
				}
				if report.Headers["P-Access-Network-Info"] != access || report.Headers["P-Visited-Network-ID"] != wantVisited {
					t.Errorf("report lost registered network context: access=%q visited=%q", report.Headers["P-Access-Network-Info"], report.Headers["P-Visited-Network-ID"])
				}
				if report.Method != "MESSAGE" || report.URI != "sip:ipsmgw@ims.example" ||
					report.Headers["In-Reply-To"] != "inbound-one" || report.Headers["Content-Type"] != messaging.IMS3GPPSMSContentType ||
					report.Headers["Call-ID"] == "inbound-one" || !bytes.Equal(report.Body, messaging.BuildSMSRPAck(42)) {
					t.Errorf("invalid separate report: %+v", report)
				}
				if scenario == "report_rejected" {
					return voiceclient.SIPResponse{StatusCode: 503, Reason: "Unavailable"}, nil
				}
				return voiceclient.SIPResponse{StatusCode: 202, Reason: "Accepted"}, nil
			})
			err := inbound.HandleSIPIncomingStreaming(t.Context(), request, func(response voiceclient.SIPIncomingResponse) error {
				status = response.StatusCode
				if len(response.Body) != 0 {
					t.Error("RP report incorrectly embedded in SIP response")
				}
				if scenario == "response_write_failure" {
					return errors.New("SIP response write failed")
				}
				responseWritten = true
				return nil
			})
			wantSends := 0
			if success || scenario == "report_rejected" {
				wantSends = 1
			}
			if sends != wantSends {
				t.Errorf("report requests=%d want=%d", sends, wantSends)
			}
			if success && (err != nil || status != 200) {
				t.Errorf("successful report: status=%d error=%v", status, err)
			}
			if !success && err == nil {
				t.Error("request failure was lost")
			}
			if scenario == "queue_failure" && (status != 500 || len(sink.events) != 0) {
				t.Error("unpersisted SMS was acknowledged")
			}
		})
	}
}

func TestInboundSMSBufferedTransportCannotPretendReportWasSent(t *testing.T) {
	inbound := newSMSReportReceiver(t, &recoverableMessageSink{}, "generation-1")
	responses := inbound.HandleSIPIncoming(t.Context(), incomingSMSFixture(t, "buffered", 42))
	if len(responses) != 1 || responses[0].StatusCode != 503 || len(responses[0].Body) != 0 {
		t.Fatalf("buffered transport silently accepted an unsent report: %+v", responses)
	}
}

type notificationStoreSink struct{ store *providermessages.Store }

func (sink notificationStoreSink) Publish(event providermessages.Event) error {
	_, _, err := sink.store.AcceptWithNotification(event, "8944100000000000001", time.Now())
	return err
}

func TestInboundSMSRedeliveryKeepsOneDurableNotification(t *testing.T) {
	store, err := providermessages.OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sink := notificationStoreSink{store}
	for attempt := 0; attempt < 3; attempt++ {
		inbound := newSMSReportReceiver(t, sink, fmt.Sprintf("generation-%d", attempt))
		request := incomingSMSFixture(t, fmt.Sprintf("carrier-redelivery-%d", attempt), byte(40+attempt))
		if attempt == 2 {
			// Same sender/body but a different service-centre timestamp is another SMS.
			request.Body[5+13] = 0x75
		}
		if _, err := inbound.Server.HandleRequest(t.Context(), request); err != nil {
			t.Fatal(err)
		}
		notifications, err := store.PendingNotificationSources(10)
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if attempt == 2 {
			want = 2
		}
		if len(notifications) != want {
			t.Fatalf("attempt %d: notifications=%d want=%d", attempt, len(notifications), want)
		}
	}
}
