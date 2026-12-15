// SPDX-License-Identifier: AGPL-3.0-only

package ims

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/pion/rtp"
)

func TestMediaCallBindsInviteAnswerAndByeToUserspaceMedia(t *testing.T) {
	clientStack, serverStack := openStackPair(t)
	mediaConn, err := serverStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5000")
	if err != nil {
		t.Fatal(err)
	}
	defer mediaConn.Close()

	agent, registration, requests, serverDone := registeredVoiceFixture(t, clientStack, serverStack, []int{200})
	startCtx, cancelStart := context.WithTimeout(context.Background(), 5*time.Second)
	call, started, err := StartMediaCall(startCtx, agent, clientStack, MediaCallConfig{
		LocalRTP: "10.0.0.1:0", LocalRTCP: "10.0.0.1:0",
		Codec: media.CodecPCMU, BufferMS: 500,
	}, voicehost.OutboundCallRequest{
		DeviceID: "device-media", CallID: "call-media", Callee: "+100",
	})
	if err != nil || call == nil || !started.Accepted || started.StatusCode != 200 {
		t.Fatalf("StartMediaCall() = %v, %+v, %v", call, started, err)
	}
	cancelStart()

	pcm := make([]byte, media.PCMFrameBytes)
	for index := 0; index < media.FrameSamples; index++ {
		binary.LittleEndian.PutUint16(pcm[index*2:], uint16(int16(index*97-7000)))
	}
	accepted, err := call.WritePCM(pcm, time.Now())
	if err != nil || !accepted {
		t.Fatalf("WritePCM() = %v, %v", accepted, err)
	}
	if err := mediaConn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	wire := make([]byte, 2048)
	size, clientRTP, err := mediaConn.ReadFrom(wire)
	if err != nil {
		t.Fatal(err)
	}
	var outbound rtp.Packet
	if err := outbound.Unmarshal(wire[:size]); err != nil {
		t.Fatal(err)
	}
	if outbound.PayloadType != 0 || len(outbound.Payload) != media.FrameSamples {
		t.Fatalf("outbound RTP = PT %d, payload %d", outbound.PayloadType, len(outbound.Payload))
	}

	inbound := rtp.Packet{Header: rtp.Header{
		Version: 2, PayloadType: 0, SequenceNumber: 17, Timestamp: 160, SSRC: 91,
	}, Payload: append([]byte(nil), outbound.Payload...)}
	inboundWire, err := inbound.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mediaConn.WriteTo(inboundWire, clientRTP); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-call.PCM():
		if len(got.Data) != media.PCMFrameBytes || allZero(got.Data) {
			t.Fatalf("browser PCM was not non-silent: %d bytes", len(got.Data))
		}
	case <-time.After(time.Second):
		t.Fatal("browser PCM was not delivered")
	}

	endCtx, cancelEnd := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelEnd()
	ended, err := call.End(endCtx)
	if err != nil || !ended.Accepted || ended.StatusCode != 200 {
		t.Fatalf("End() = %+v, %v", ended, err)
	}
	if _, err := call.WritePCM(pcm, time.Now()); !errors.Is(err, media.ErrClosed) {
		t.Fatalf("WritePCM() after BYE error = %v, want ErrClosed", err)
	}
	drainPackets(mediaConn)
	if err := mediaConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mediaConn.ReadFrom(wire); err == nil || !timeoutError(err) {
		t.Fatalf("RTP continued after BYE: %v", err)
	}

	finishVoiceFixture(t, registration, requests, serverDone,
		[]string{"REGISTER", "INVITE", "ACK", "BYE", "REGISTER"})
}

func TestMediaCallEndsAcceptedDialogWhenAnswerCannotBeUsed(t *testing.T) {
	clientStack, serverStack := openStackPair(t)
	agent, registration, requests, serverDone := registeredVoiceFixture(t, clientStack, serverStack, []int{200},
		"a=ptime:30\r\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, result, err := StartMediaCall(ctx, agent, clientStack, MediaCallConfig{
		LocalRTP: "10.0.0.1:0", LocalRTCP: "10.0.0.1:0",
		Codec: media.CodecPCMU, BufferMS: 500,
	}, voicehost.OutboundCallRequest{DeviceID: "device-media", CallID: "bad-media", Callee: "+100"})
	if call == nil || !result.Accepted || !errors.Is(err, ErrMediaNegotiation) || !strings.Contains(err.Error(), "ptime") {
		t.Fatalf("StartMediaCall() = %v, %+v, %v", call, result, err)
	}
	if ended, err := call.End(ctx); err != nil || !ended.Accepted {
		t.Fatalf("confirmed cleanup must remain idempotent: %+v, %v", ended, err)
	}
	finishVoiceFixture(t, registration, requests, serverDone,
		[]string{"REGISTER", "INVITE", "ACK", "BYE", "REGISTER"})
}

func TestMediaCallClosesMediaWhenByeIsRejected(t *testing.T) {
	clientStack, serverStack := openStackPair(t)
	agent, registration, requests, serverDone := registeredVoiceFixture(t, clientStack, serverStack, []int{503, 200})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, result, err := StartMediaCall(ctx, agent, clientStack, MediaCallConfig{
		LocalRTP: "10.0.0.1:0", LocalRTCP: "10.0.0.1:0",
		Codec: media.CodecPCMU, BufferMS: 500,
	}, voicehost.OutboundCallRequest{DeviceID: "device-media", CallID: "bye-rejected", Callee: "+100"})
	if err != nil || call == nil || !result.Accepted {
		t.Fatalf("StartMediaCall() = %v, %+v, %v", call, result, err)
	}
	ended, err := call.End(ctx)
	if err == nil || ended.StatusCode != 503 {
		t.Fatalf("End() = %+v, %v", ended, err)
	}
	if _, err := call.WritePCM(make([]byte, media.PCMFrameBytes), time.Now()); !errors.Is(err, media.ErrClosed) {
		t.Fatalf("media remained writable after rejected BYE: %v", err)
	}
	ended, err = call.End(ctx)
	if err != nil || !ended.Accepted || ended.StatusCode != 200 {
		t.Fatalf("second End() = %+v, %v", ended, err)
	}
	finishVoiceFixture(t, registration, requests, serverDone,
		[]string{"REGISTER", "INVITE", "ACK", "BYE", "BYE", "REGISTER"})
}

func TestMediaCallTreatsBYE481AsIdempotentTermination(t *testing.T) {
	clientStack, serverStack := openStackPair(t)
	agent, registration, requests, serverDone := registeredVoiceFixture(t, clientStack, serverStack, []int{481})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, result, err := StartMediaCall(ctx, agent, clientStack, MediaCallConfig{
		LocalRTP: "10.0.0.1:0", LocalRTCP: "10.0.0.1:0",
		Codec: media.CodecPCMU, BufferMS: 500,
	}, voicehost.OutboundCallRequest{DeviceID: "device-media", CallID: "bye-481", Callee: "+100"})
	if err != nil || call == nil || !result.Accepted {
		t.Fatalf("StartMediaCall() = %v, %+v, %v", call, result, err)
	}
	ended, err := call.End(ctx)
	if err != nil || !ended.Accepted || ended.StatusCode != 481 {
		t.Fatalf("End() = %+v, %v", ended, err)
	}
	replayed, err := call.End(ctx)
	if err != nil || !replayed.Accepted || replayed.StatusCode != 481 {
		t.Fatalf("End() replay = %+v, %v", replayed, err)
	}
	finishVoiceFixture(t, registration, requests, serverDone,
		[]string{"REGISTER", "INVITE", "ACK", "BYE", "REGISTER"})
}

func TestAMRMediaContractUsesDynamicBandwidthEfficientPayload(t *testing.T) {
	codec := sdpCodec(media.CodecAMR)
	if codec.Payload != 96 || codec.EncodingName != voicehost.SDPCodecAMR || codec.ClockRate != 8000 || codec.FMTP != "" {
		t.Fatalf("AMR SDP codec=%+v", codec)
	}
	answer := voicehost.OutboundCallResult{RawSDP: []byte(
		"v=0\r\nc=IN IP4 203.0.113.10\r\nm=audio 49170 RTP/AVP 96\r\n" +
			"a=rtpmap:96 AMR/8000\r\na=rtcp:49171 IN IP4 203.0.113.10\r\n",
	)}
	if _, _, err := acceptedMediaEndpoints(answer, media.CodecAMR); err != nil {
		t.Fatalf("bandwidth-efficient AMR answer rejected: %v", err)
	}
	answer.RawSDP = append(answer.RawSDP, []byte("a=fmtp:96 octet-align=1\r\n")...)
	if _, _, err := acceptedMediaEndpoints(answer, media.CodecAMR); !errors.Is(err, ErrMediaNegotiation) {
		t.Fatalf("octet-aligned AMR answer error=%v, want ErrMediaNegotiation", err)
	}
}

func TestAMRWBMediaContractUses16kHzDynamicPayload(t *testing.T) {
	codec := sdpCodec(media.CodecAMRWB)
	if codec.Payload != 97 || codec.EncodingName != voicehost.SDPCodecAMRWB || codec.ClockRate != 16000 || codec.FMTP != "" {
		t.Fatalf("AMR-WB SDP codec=%+v", codec)
	}
	answer := voicehost.OutboundCallResult{RawSDP: []byte(
		"v=0\r\nc=IN IP4 203.0.113.10\r\nm=audio 49170 RTP/AVP 97\r\n" +
			"a=rtpmap:97 AMR-WB/16000\r\na=rtcp:49171 IN IP4 203.0.113.10\r\n",
	)}
	if _, _, err := acceptedMediaEndpoints(answer, media.CodecAMRWB); err != nil {
		t.Fatalf("bandwidth-efficient AMR-WB answer rejected: %v", err)
	}
	answer.RawSDP = append(answer.RawSDP, []byte("a=fmtp:97 octet-align=1\r\n")...)
	if _, _, err := acceptedMediaEndpoints(answer, media.CodecAMRWB); !errors.Is(err, ErrMediaNegotiation) {
		t.Fatalf("octet-aligned AMR-WB answer error=%v, want ErrMediaNegotiation", err)
	}
}

func TestMediaCallAdaptsRemappedDynamicAMRModeSetDynamicDTMFAndCodecFallback(t *testing.T) {
	runWithAnswerSDP := func(t *testing.T, answerSDP string) (*MediaCall, net.PacketConn, func()) {
		t.Helper()
		clientStack, serverStack := openStackPair(t)
		mediaConn, err := serverStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5000")
		if err != nil {
			t.Fatal(err)
		}
		sipConn, err := serverStack.ListenPacket(context.Background(), "udp4", "10.0.0.2:5060")
		if err != nil {
			_ = mediaConn.Close()
			t.Fatal(err)
		}
		_ = sipConn.SetDeadline(time.Now().Add(10 * time.Second))
		serverStop := make(chan struct{})
		go func() {
			buf := make([]byte, 65535)
			for {
				select {
				case <-serverStop:
					return
				default:
				}
				n, src, readErr := sipConn.ReadFrom(buf)
				if readErr != nil {
					return
				}
				req, parseErr := voiceclient.ParseSIPRequest(buf[:n])
				if parseErr != nil || req.Method == "ACK" {
					continue
				}
				headers, body := fakePCSCFResponse(req)
				if req.Method == "INVITE" {
					body = []byte(answerSDP)
				}
				wire, buildErr := voiceclient.BuildSIPResponseWire(req, 200, "OK", headers, body)
				if buildErr == nil {
					_, _ = sipConn.WriteTo(wire, src)
				}
			}
		}()

		registrar, err := NewRegistrar(clientStack, runtimehost.WireIMSRegistrar{
			Network: "udp4", ServerAddr: "10.0.0.2:5060", ContactHost: "10.0.0.1",
			Expires: 600, DisableRefresh: true, DisableKeepalive: true, Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		reg, err := registrar.RegisterIMS(context.Background(), runtimehost.IMSRegistrationConfig{
			DeviceID: "device-adapt", TraceID: "trace-adapt",
			Profile: identity.Profile{IMSI: "234330123456789", MCC: "234", MNC: "33"},
			Prepared: &identity.PreparedSession{IMSIdentity: identity.IMSIdentityResolution{
				IMPI: "user@ims.test", IMPU: "sip:user@ims.test", Domain: "ims.test",
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		agent, err := NewOutboundAgent(reg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		call, started, err := StartMediaCall(ctx, agent, clientStack, MediaCallConfig{
			LocalRTP: "10.0.0.1:0", LocalRTCP: "10.0.0.1:0",
			Codec: media.CodecAMR, BufferMS: 500,
		}, voicehost.OutboundCallRequest{
			DeviceID: "device-adapt", CallID: "call-adapt-" + t.Name(), Callee: "+448000480408",
		})
		if err != nil || call == nil || !started.Accepted {
			_ = mediaConn.Close()
			_ = sipConn.Close()
			close(serverStop)
			t.Fatalf("StartMediaCall() failed on valid carrier SDP answer: call=%v started=%+v err=%v", call, started, err)
		}
		cleanup := func() {
			endCtx, endCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = call.End(endCtx)
			endCancel()
			_ = reg.Close(context.Background())
			close(serverStop)
			_ = sipConn.Close()
			_ = mediaConn.Close()
		}
		return call, mediaConn, cleanup
	}

	t.Run("remapped_dynamic_amr_pt_modeset_and_dtmf_pt", func(t *testing.T) {
		answerSDP := "v=0\r\n" +
			"o=- 9 9 IN IP4 10.0.0.2\r\n" +
			"s=-\r\n" +
			"c=IN IP4 10.0.0.2\r\n" +
			"t=0 0\r\n" +
			"m=audio 5000 RTP/AVP 102 100\r\n" +
			"a=rtpmap:102 AMR/8000/1\r\n" +
			"a=fmtp:102 octet-align=0;mode-set=2,4\r\n" +
			"a=rtpmap:100 telephone-event/8000\r\n" +
			"a=fmtp:100 0-15\r\n" +
			"a=ptime:20\r\n" +
			"a=sendrecv\r\n"
		call, mediaConn, cleanup := runWithAnswerSDP(t, answerSDP)
		defer cleanup()

		pcm := make([]byte, media.PCMFrameBytes)
		for i := 0; i < media.FrameSamples; i++ {
			binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(i*83-6000)))
		}
		if accepted, err := call.WritePCM(pcm, time.Now()); err != nil || !accepted {
			t.Fatalf("WritePCM() = %v, %v", accepted, err)
		}
		_ = mediaConn.SetReadDeadline(time.Now().Add(time.Second))
		wire := make([]byte, 2048)
		n, _, err := mediaConn.ReadFrom(wire)
		if err != nil {
			t.Fatalf("ReadFrom(AMR RTP) error = %v", err)
		}
		var pkt rtp.Packet
		if err := pkt.Unmarshal(wire[:n]); err != nil {
			t.Fatal(err)
		}
		if pkt.PayloadType != 102 {
			t.Fatalf("AMR RTP PayloadType = %d, want remapped 102", pkt.PayloadType)
		}
		if len(pkt.Payload) < 2 {
			t.Fatalf("AMR RTP payload too short: %d", len(pkt.Payload))
		}
		// RFC 4867 §4.3.2 bandwidth-efficient header: CMR(4 bits) | F(1 bit) | FT(4 bits).
		// normalizeAMRNBConfig starts at lowestAMRNBMode(modeSet) until peer CMR arrives.
		ft := ((pkt.Payload[0] & 0x07) << 1) | ((pkt.Payload[1] >> 7) & 0x01)
		if ft != 2 {
			t.Fatalf("AMR Frame Type = %d (len=%d), want Mode 2 (5.90 kbps) from mode-set=2,4", ft, len(pkt.Payload))
		}

		drainPackets(mediaConn)
		dtmfCtx, dtmfCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer dtmfCancel()
		route, err := call.SendDTMF(dtmfCtx, "5", 80)
		if err != nil || route != voicehost.DialogDTMFRouteRTP {
			t.Fatalf("SendDTMF() = %q, %v; want RTP route", route, err)
		}
		_ = mediaConn.SetReadDeadline(time.Now().Add(time.Second))
		sawDTMF100 := false
		for i := 0; i < 6; i++ {
			dn, _, derr := mediaConn.ReadFrom(wire)
			if derr != nil {
				break
			}
			var dp rtp.Packet
			if dp.Unmarshal(wire[:dn]) == nil && dp.PayloadType == 100 {
				sawDTMF100 = true
				break
			}
		}
		if !sawDTMF100 {
			t.Fatal("expected RTP DTMF packets on negotiated dynamic payload type 100")
		}
	})

	t.Run("fallback_to_pcma_when_carrier_declines_amr", func(t *testing.T) {
		answerSDP := "v=0\r\n" +
			"o=- 10 10 IN IP4 10.0.0.2\r\n" +
			"s=-\r\n" +
			"c=IN IP4 10.0.0.2\r\n" +
			"t=0 0\r\n" +
			"m=audio 5000 RTP/AVP 8 101\r\n" +
			"a=rtpmap:8 PCMA/8000\r\n" +
			"a=rtpmap:101 telephone-event/8000\r\n" +
			"a=fmtp:101 0-15\r\n" +
			"a=ptime:20\r\n" +
			"a=sendrecv\r\n"
		call, mediaConn, cleanup := runWithAnswerSDP(t, answerSDP)
		defer cleanup()

		pcm := make([]byte, media.PCMFrameBytes)
		for i := 0; i < media.FrameSamples; i++ {
			binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(i*71-5000)))
		}
		if accepted, err := call.WritePCM(pcm, time.Now()); err != nil || !accepted {
			t.Fatalf("WritePCM() = %v, %v", accepted, err)
		}
		_ = mediaConn.SetReadDeadline(time.Now().Add(time.Second))
		wire := make([]byte, 2048)
		n, _, err := mediaConn.ReadFrom(wire)
		if err != nil {
			t.Fatalf("ReadFrom(PCMA fallback RTP) error = %v", err)
		}
		var pkt rtp.Packet
		if err := pkt.Unmarshal(wire[:n]); err != nil {
			t.Fatal(err)
		}
		if pkt.PayloadType != 8 || len(pkt.Payload) != media.FrameSamples {
			t.Fatalf("fallback RTP = PT %d len %d, want PT 8 len %d", pkt.PayloadType, len(pkt.Payload), media.FrameSamples)
		}
	})
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}

func drainPackets(connection net.PacketConn) {
	buffer := make([]byte, 2048)
	for {
		_ = connection.SetReadDeadline(time.Now().Add(time.Millisecond))
		if _, _, err := connection.ReadFrom(buffer); err != nil {
			return
		}
	}
}

func timeoutError(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}
