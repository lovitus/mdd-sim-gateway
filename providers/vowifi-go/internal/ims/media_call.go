// SPDX-License-Identifier: AGPL-3.0-only

package ims

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

var (
	ErrMediaNegotiation = errors.New("IMS media negotiation failed")
	// ErrPreInvite marks failures that occurred before any SIP INVITE was
	// transmitted to the carrier, allowing callers to distinguish local
	// precheck failures from uncertain post-dispatch SIP failures.
	ErrPreInvite = errors.New("pre-invite local setup failed")
)

const mediaCleanupTimeout = 5 * time.Second

const amrNBBandwidthEfficientFMTP = "octet-align=0;crc=0;robust-sorting=0;interleaving=0"

// MediaCallConfig selects the existing browser PCM contract and the local SWu
// endpoints to advertise in SDP. Local endpoints must belong to the userspace
// stack; :0 reserves a free port before INVITE is sent.
type MediaCallConfig struct {
	LocalRTP  string
	LocalRTCP string
	Codec     media.Codec
	BufferMS  int
	// Lifetime is independent of the bounded INVITE context. Cancelling it
	// stops media; when nil, End is the sole owner of media shutdown.
	Lifetime context.Context
}

// MediaCall couples one upstream SIP dialog to one userspace RTP/RTCP bridge.
// It deliberately does not own registration recovery or browser heartbeat
// policy. End always closes media, even when the peer does not accept BYE.
type MediaCall struct {
	agent       *voicehost.IMSOutboundAgent
	bridge      *media.Bridge
	dialog      voicehost.DialogInfo
	dtmfPayload uint8
	dtmfEvents  uint16

	remoteEnded   chan struct{}
	remoteEndOnce sync.Once

	endMu          sync.Mutex
	ended          bool
	endResult      voicehost.DialogInfoResult
	onEnd          func()
	endCleanupOnce sync.Once
}

// StartMediaCall reserves userspace media ports, sends the SDP offer through
// the already-registered IMS agent, then atomically applies the SDP answer.
func StartMediaCall(
	ctx context.Context,
	agent *voicehost.IMSOutboundAgent,
	stack *usernet.Stack,
	config MediaCallConfig,
	request voicehost.OutboundCallRequest,
) (*MediaCall, voicehost.OutboundCallResult, error) {
	if agent == nil {
		return nil, voicehost.OutboundCallResult{}, fmt.Errorf("%w: %w", ErrPreInvite, ErrVoiceNotReady)
	}
	if stack == nil {
		return nil, voicehost.OutboundCallResult{}, fmt.Errorf("%w: %w: userspace stack is nil", ErrPreInvite, ErrMediaNegotiation)
	}
	if strings.TrimSpace(request.CallID) == "" {
		return nil, voicehost.OutboundCallResult{}, fmt.Errorf("%w: %w: Call-ID is empty", ErrPreInvite, ErrMediaNegotiation)
	}
	if config.LocalRTP == "" || config.LocalRTCP == "" {
		return nil, voicehost.OutboundCallResult{}, fmt.Errorf("%w: %w: local RTP and RTCP endpoints are required", ErrPreInvite, ErrMediaNegotiation)
	}
	offeredCodecs := offeredAudioCodecs(config.Codec)
	if len(offeredCodecs) == 0 {
		return nil, voicehost.OutboundCallResult{}, fmt.Errorf("%w: %w: no compiled audio codec available for %q", ErrPreInvite, ErrMediaNegotiation, config.Codec)
	}
	lifetime := config.Lifetime
	if lifetime == nil {
		lifetime = context.Background()
	}
	bridge, err := media.Open(lifetime, stack, media.Config{
		LocalRTP: config.LocalRTP, LocalRTCP: config.LocalRTCP,
		Codec: offeredCodecs[0], BufferMS: config.BufferMS,
	})
	if err != nil {
		return nil, voicehost.OutboundCallResult{}, fmt.Errorf("%w: %w", ErrPreInvite, err)
	}
	closeBridge := true
	defer func() {
		if closeBridge {
			closeMedia(bridge)
		}
	}()

	localSDP, err := mediaOfferWithCodecs(bridge, offeredCodecs)
	if err != nil {
		return nil, voicehost.OutboundCallResult{}, fmt.Errorf("%w: %w", ErrPreInvite, err)
	}
	localSDP.Payloads = append(localSDP.Payloads, voicehost.DefaultRTPDTMFPayloadType)
	sdpCodecs := make([]voicehost.SDPCodec, 0, len(offeredCodecs)+1)
	for _, c := range offeredCodecs {
		sdpCodecs = append(sdpCodecs, sdpCodec(c))
	}
	sdpCodecs = append(sdpCodecs, voicehost.NewSDPTelephoneEventCodec(voicehost.DefaultRTPDTMFPayloadType, media.SampleRate))
	request.RawSDP = voicehost.BuildSDPAnswerWithOptions(localSDP, voicehost.SDPAnswerOptions{
		Codecs:     sdpCodecs,
		PTimeMS:    20,
		MaxPTimeMS: 20,
	})
	request.RemoteSDP = localSDP
	result, startErr := agent.StartOutboundCall(ctx, request)
	if !result.Accepted && !result.DialogEstablished {
		return nil, result, startErr
	}
	call := &MediaCall{
		agent:       agent,
		bridge:      bridge,
		dialog:      voicehost.DialogInfo{DeviceID: request.DeviceID, CallID: request.CallID},
		dtmfPayload: voicehost.DefaultRTPDTMFPayloadType,
		dtmfEvents:  acceptedDTMFEvents(result.RawSDP),
		remoteEnded: make(chan struct{}),
	}
	if startErr == nil && !result.Accepted {
		startErr = fmt.Errorf("%w: established dialog has no usable media", ErrMediaNegotiation)
	}
	if startErr == nil {
		var negotiated negotiatedOutboundAudio
		negotiated, startErr = negotiateOutboundMedia(result, offeredCodecs)
		if startErr == nil {
			call.dtmfPayload = negotiated.dtmfPayload
			call.dtmfEvents = negotiated.dtmfEvents
			startErr = bridge.ConfigureNegotiatedMedia(negotiated.codec, negotiated.payloadType, negotiated.amrNB, negotiated.amrWB)
		}
		if startErr == nil {
			startErr = bridge.SetRemote(negotiated.remoteRTP, negotiated.remoteRTCP)
		}
	}
	if startErr != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), mediaCleanupTimeout)
		_, byeErr := call.End(cleanupCtx)
		cancel()
		if byeErr != nil {
			startErr = errors.Join(startErr, fmt.Errorf("end accepted call after media failure: %w", byeErr))
		}
		// Local media closes even when BYE fails. The original handle remains
		// retryable, or idempotently ended if the first cleanup was confirmed.
		return call, result, startErr
	}
	closeBridge = false
	return call, result, nil
}

// End serializes BYE attempts and then stops RTP/RTCP regardless of the BYE
// outcome. A successful result is idempotent; a failure remains retryable by
// the caller because closing local media is not evidence of remote hangup.
func (call *MediaCall) End(ctx context.Context) (voicehost.DialogInfoResult, error) {
	if call == nil {
		return voicehost.DialogInfoResult{}, nil
	}
	call.endMu.Lock()
	if call.ended {
		res := call.endResult
		call.endMu.Unlock()
		return res, nil
	}
	result, err := call.agent.EndVoiceCallWithResult(ctx, call.dialog)
	if closeErr := closeMedia(call.bridge); closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	runCleanup := false
	if err == nil && result.Accepted {
		call.ended = true
		call.endResult = result
		runCleanup = true
	}
	call.endMu.Unlock()
	if runCleanup {
		call.runOnEnd()
	}
	return result, err
}

func (call *MediaCall) RemoteEnded() <-chan struct{} {
	if call == nil || call.remoteEnded == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return call.remoteEnded
}

func (call *MediaCall) SetOnEnd(fn func()) {
	if call == nil {
		return
	}
	call.endMu.Lock()
	ended := call.ended
	call.onEnd = fn
	call.endMu.Unlock()
	if ended {
		call.runOnEnd()
	}
}

func (call *MediaCall) runOnEnd() {
	if call == nil {
		return
	}
	call.endCleanupOnce.Do(func() {
		if call.onEnd != nil {
			call.onEnd()
		}
	})
}

// ObserveRemoteBye stops local RTP/RTCP and retires the outbound SIP dialog
// when the remote party ends the call with an incoming SIP BYE.
func (call *MediaCall) ObserveRemoteBye() bool {
	if call == nil {
		return false
	}
	call.endMu.Lock()
	alreadyEnded := call.ended
	if !call.ended {
		if call.agent != nil {
			call.agent.ObserveRemoteBye(call.dialog.CallID)
		}
		call.ended = true
		call.endResult = voicehost.DialogInfoResult{Accepted: true, StatusCode: 200, Reason: "OK"}
		if call.remoteEnded != nil {
			call.remoteEndOnce.Do(func() { close(call.remoteEnded) })
		}
		_ = closeMedia(call.bridge)
	}
	call.endMu.Unlock()
	if call.remoteEnded != nil {
		call.remoteEndOnce.Do(func() { close(call.remoteEnded) })
	}
	call.runOnEnd()
	return !alreadyEnded
}

func (call *MediaCall) SendDTMF(ctx context.Context, signal string, durationMS int) (string, error) {
	if call == nil || call.agent == nil {
		return "", errors.New("IMS call is unavailable")
	}
	event, err := voicehost.RTPDTMFEventCode(signal)
	if err != nil {
		return "", err
	}
	if call.dtmfEvents&(uint16(1)<<event) != 0 {
		// A failed/partial RTP send is unknown, never a reason to send the same
		// digit again through INFO. Only an unnegotiated event takes the fallback.
		dtmfPT := call.dtmfPayload
		if dtmfPT == 0 {
			dtmfPT = voicehost.DefaultRTPDTMFPayloadType
		}
		if err := call.bridge.SendDTMF(ctx, signal, durationMS, dtmfPT, call.bridge.MediaRevision()); err != nil {
			return "", err
		}
		return voicehost.DialogDTMFRouteRTP, nil
	}
	request := voicehost.DialogRTPDTMFRequest{
		DeviceID: call.dialog.DeviceID, CallID: call.dialog.CallID,
		Direction: voicehost.RTPDTMFClientToIMS, Signal: signal, DurationMS: durationMS,
	}
	rtp, err := call.agent.SendDialogRTPDTMF(ctx, request)
	if err == nil {
		if !rtp.Accepted {
			return "", fmt.Errorf("IMS rejected RTP DTMF with %d %s", rtp.StatusCode, rtp.Reason)
		}
		return voicehost.DialogDTMFRouteRTP, nil
	}
	if !errors.Is(err, voicehost.ErrRTPRelayConfig) {
		return "", err
	}
	info, infoErr := call.agent.SendDialogDTMF(ctx, voicehost.DialogDTMFRequest{
		DeviceID: call.dialog.DeviceID, CallID: call.dialog.CallID,
		Signal: signal, DurationMS: durationMS,
	})
	if infoErr != nil {
		return "", infoErr
	}
	if !info.Accepted {
		return "", fmt.Errorf("IMS rejected DTMF with SIP %d %s", info.StatusCode, info.Reason)
	}
	return voicehost.DialogDTMFRouteInfo, nil
}

func (call *MediaCall) WritePCM(frame []byte, capturedAt time.Time) (bool, error) {
	if call == nil {
		return false, media.ErrClosed
	}
	return call.bridge.WritePCM(frame, capturedAt)
}

func (call *MediaCall) PCM() <-chan media.PCMFrame {
	if call == nil {
		return (*media.Bridge)(nil).PCM()
	}
	return call.bridge.PCM()
}

func (call *MediaCall) Errors() <-chan error {
	if call == nil {
		return (*media.Bridge)(nil).Errors()
	}
	return call.bridge.Errors()
}

func (call *MediaCall) Stats() media.Stats {
	if call == nil {
		return media.Stats{}
	}
	return call.bridge.Stats()
}

func offeredAudioCodecs(preferred media.Codec) []media.Codec {
	var candidates []media.Codec
	switch preferred {
	case media.CodecAMRWB:
		candidates = []media.Codec{media.CodecAMRWB, media.CodecAMR, media.CodecPCMA, media.CodecPCMU}
	case media.CodecAMR:
		candidates = []media.Codec{media.CodecAMR, media.CodecPCMA, media.CodecPCMU}
	case media.CodecPCMA:
		candidates = []media.Codec{media.CodecPCMA}
	default:
		candidates = []media.Codec{media.CodecPCMU}
	}
	supported := make([]media.Codec, 0, len(candidates))
	for _, c := range candidates {
		if media.CodecSupported(c) {
			supported = append(supported, c)
		}
	}
	return supported
}

func mediaOffer(bridge *media.Bridge, codec media.Codec) (voicehost.SDPInfo, error) {
	return mediaOfferWithCodecs(bridge, []media.Codec{codec})
}

func mediaOfferWithCodecs(bridge *media.Bridge, codecs []media.Codec) (voicehost.SDPInfo, error) {
	rtpAddress, rtcpAddress, err := bridge.LocalEndpoints()
	if err != nil {
		return voicehost.SDPInfo{}, err
	}
	rtp, err := literalAddrPort(rtpAddress)
	if err != nil {
		return voicehost.SDPInfo{}, fmt.Errorf("%w: local RTP: %v", ErrMediaNegotiation, err)
	}
	rtcp, err := literalAddrPort(rtcpAddress)
	if err != nil {
		return voicehost.SDPInfo{}, fmt.Errorf("%w: local RTCP: %v", ErrMediaNegotiation, err)
	}
	if rtp.Addr() != rtcp.Addr() {
		return voicehost.SDPInfo{}, fmt.Errorf("%w: RTP and RTCP must use the same local IP", ErrMediaNegotiation)
	}
	payloads := make([]int, 0, len(codecs))
	for _, c := range codecs {
		payloads = append(payloads, int(c.PayloadType()))
	}
	return voicehost.SDPInfo{
		ConnectionIP: rtp.Addr().String(), MediaPort: int(rtp.Port()),
		RTCPIP: rtcp.Addr().String(), RTCPPort: int(rtcp.Port()),
		Payloads: payloads, Direction: "sendrecv",
		PTimeMS: 20, MaxPTimeMS: 20,
	}, nil
}

// The offer uses one 8 kHz event payload. Never infer negotiation from a bare
// rtpmap line or send event codes outside the peer's accepted fmtp set.
func acceptedDTMFEvents(rawSDP []byte) uint16 {
	description, err := voicehost.ParseSDPMediaDescription(rawSDP)
	if err != nil {
		return 0
	}
	offered := false
	for _, payload := range description.Info.Payloads {
		offered = offered || payload == voicehost.DefaultRTPDTMFPayloadType
	}
	if !offered {
		return 0
	}
	for _, codec := range description.Codecs {
		if codec.Payload != voicehost.DefaultRTPDTMFPayloadType || codec.ClockRate != media.SampleRate || codec.Channels > 1 ||
			!strings.EqualFold(codec.EncodingName, voicehost.SDPCodecTelephoneEvent) {
			continue
		}
		return dtmfCodecEvents(codec)
	}
	return 0
}

func dtmfCodecEvents(codec voicehost.SDPCodec) uint16 {
	if strings.TrimSpace(codec.FMTP) == "" {
		return 0xffff
	}
	var events uint16
	for _, part := range strings.Split(codec.FMTP, ",") {
		bounds := strings.Split(strings.TrimSpace(part), "-")
		if len(bounds) > 2 {
			return 0
		}
		first, err := strconv.Atoi(strings.TrimSpace(bounds[0]))
		if err != nil || first < 0 || first > 255 {
			return 0
		}
		last := first
		if len(bounds) == 2 {
			last, err = strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err != nil || last < first || last > 255 {
				return 0
			}
		}
		for event := first; event <= min(last, 15); event++ {
			events |= uint16(1) << event
		}
	}
	return events
}

type negotiatedOutboundAudio struct {
	remoteRTP   string
	remoteRTCP  string
	codec       media.Codec
	payloadType uint8
	amrNB       media.AMRNBConfig
	amrWB       media.AMRWBConfig
	dtmfPayload uint8
	dtmfEvents  uint16
}

func negotiateOutboundMedia(result voicehost.OutboundCallResult, offered []media.Codec) (negotiatedOutboundAudio, error) {
	description, err := voicehost.ParseSDPMediaDescription(result.RawSDP)
	if err != nil {
		return negotiatedOutboundAudio{}, fmt.Errorf("%w: invalid SDP answer: %v", ErrMediaNegotiation, err)
	}
	remoteRTP, remoteRTCP, err := validateAnswerMediaTransport(description)
	if err != nil {
		return negotiatedOutboundAudio{}, err
	}
	var candidates []voicehost.SDPCodec
	if len(description.Info.Payloads) > 0 {
		for _, pt := range description.Info.Payloads {
			if matched, ok := findAnswerCodecByPayload(description.Codecs, pt); ok {
				candidates = append(candidates, matched)
			}
		}
	} else {
		candidates = description.Codecs
	}
	var firstFormatErr error
	for _, candidate := range candidates {
		for _, codec := range offered {
			want := sdpCodec(codec)
			if !strings.EqualFold(candidate.EncodingName, want.EncodingName) {
				continue
			}
			if candidate.ClockRate != 0 && candidate.ClockRate != want.ClockRate {
				continue
			}
			if candidate.Channels > 1 {
				continue
			}
			switch codec {
			case media.CodecPCMU, media.CodecPCMA:
				if candidate.Payload != want.Payload {
					continue
				}
				dtmfPT, dtmfEvents := negotiatedOutboundDTMF(description, candidate.Payload)
				return negotiatedOutboundAudio{
					remoteRTP:   remoteRTP,
					remoteRTCP:  remoteRTCP,
					codec:       codec,
					payloadType: uint8(candidate.Payload),
					dtmfPayload: dtmfPT,
					dtmfEvents:  dtmfEvents,
				}, nil
			case media.CodecAMR:
				if candidate.Payload < 96 || candidate.Payload > 127 {
					continue
				}
				if !voicehost.ClassifySDPAMRFMTPCompatibility(candidate.FMTP, amrNBBandwidthEfficientFMTP).Compatible {
					if firstFormatErr == nil {
						firstFormatErr = fmt.Errorf("%w: incompatible AMR fmtp %q", ErrMediaNegotiation, candidate.FMTP)
					}
					continue
				}
				_, amrCfg, fmtErr := inboundAMRFormat(candidate.FMTP)
				if fmtErr != nil {
					if firstFormatErr == nil {
						firstFormatErr = fmtErr
					}
					continue
				}
				dtmfPT, dtmfEvents := negotiatedOutboundDTMF(description, candidate.Payload)
				return negotiatedOutboundAudio{
					remoteRTP:   remoteRTP,
					remoteRTCP:  remoteRTCP,
					codec:       codec,
					payloadType: uint8(candidate.Payload),
					amrNB:       amrCfg,
					dtmfPayload: dtmfPT,
					dtmfEvents:  dtmfEvents,
				}, nil
			case media.CodecAMRWB:
				if candidate.Payload < 96 || candidate.Payload > 127 {
					continue
				}
				if !voicehost.ClassifySDPAMRFMTPCompatibility(candidate.FMTP, amrNBBandwidthEfficientFMTP).Compatible {
					if firstFormatErr == nil {
						firstFormatErr = fmt.Errorf("%w: incompatible AMR-WB fmtp %q", ErrMediaNegotiation, candidate.FMTP)
					}
					continue
				}
				_, amrWBCfg, fmtErr := inboundAMRWBFormat(candidate.FMTP)
				if fmtErr != nil {
					if firstFormatErr == nil {
						firstFormatErr = fmtErr
					}
					continue
				}
				dtmfPT, dtmfEvents := negotiatedOutboundDTMF(description, candidate.Payload)
				return negotiatedOutboundAudio{
					remoteRTP:   remoteRTP,
					remoteRTCP:  remoteRTCP,
					codec:       codec,
					payloadType: uint8(candidate.Payload),
					amrWB:       amrWBCfg,
					dtmfPayload: dtmfPT,
					dtmfEvents:  dtmfEvents,
				}, nil
			}
		}
	}
	if firstFormatErr != nil {
		return negotiatedOutboundAudio{}, firstFormatErr
	}
	if len(offered) > 0 {
		want := sdpCodec(offered[0])
		return negotiatedOutboundAudio{}, fmt.Errorf("%w: answer did not accept %s payload %d", ErrMediaNegotiation, want.EncodingName, want.Payload)
	}
	return negotiatedOutboundAudio{}, fmt.Errorf("%w: answer did not accept any offered audio codec", ErrMediaNegotiation)
}

func findAnswerCodecByPayload(codecs []voicehost.SDPCodec, payload int) (voicehost.SDPCodec, bool) {
	for _, c := range codecs {
		if c.Payload == payload {
			return c, true
		}
	}
	switch payload {
	case 0:
		return voicehost.NewSDPPCMUCodec(), true
	case 8:
		return voicehost.NewSDPPCMACodec(), true
	default:
		return voicehost.SDPCodec{}, false
	}
}

func negotiatedOutboundDTMF(description voicehost.SDPMediaDescription, audioPayload int) (uint8, uint16) {
	for _, codec := range description.Codecs {
		if codec.Payload == audioPayload || codec.Payload < 96 || codec.Payload > 127 ||
			codec.ClockRate != media.SampleRate || codec.Channels > 1 ||
			!strings.EqualFold(codec.EncodingName, voicehost.SDPCodecTelephoneEvent) {
			continue
		}
		if len(description.Info.Payloads) > 0 && !slices.Contains(description.Info.Payloads, codec.Payload) {
			continue
		}
		events := dtmfCodecEvents(codec)
		if events == 0 {
			continue
		}
		return uint8(codec.Payload), events
	}
	return voicehost.DefaultRTPDTMFPayloadType, 0
}

func validateAnswerMediaTransport(description voicehost.SDPMediaDescription) (string, string, error) {
	if description.RTCPMux {
		return "", "", fmt.Errorf("%w: RTCP mux is not supported", ErrMediaNegotiation)
	}
	info := description.Info
	if info.MediaPort <= 0 || strings.TrimSpace(info.ConnectionIP) == "" {
		return "", "", fmt.Errorf("%w: remote audio stream was rejected", ErrMediaNegotiation)
	}
	if direction := strings.ToLower(strings.TrimSpace(info.Direction)); direction != "" && direction != "sendrecv" {
		return "", "", fmt.Errorf("%w: remote audio direction %q is not bidirectional", ErrMediaNegotiation, direction)
	}
	if info.PTimeMS > 0 && info.PTimeMS != 20 {
		return "", "", fmt.Errorf("%w: unsupported answer ptime %d ms", ErrMediaNegotiation, info.PTimeMS)
	}
	if info.MaxPTimeMS > 0 && info.MaxPTimeMS < 20 {
		return "", "", fmt.Errorf("%w: answer maxptime %d ms is below 20 ms", ErrMediaNegotiation, info.MaxPTimeMS)
	}
	remoteIP, err := netip.ParseAddr(strings.TrimSpace(info.ConnectionIP))
	if err != nil || remoteIP.IsUnspecified() || remoteIP.IsMulticast() {
		return "", "", fmt.Errorf("%w: remote RTP address must be a literal unicast IP", ErrMediaNegotiation)
	}
	rtcpIP := remoteIP
	if strings.TrimSpace(info.RTCPIP) != "" {
		rtcpIP, err = netip.ParseAddr(strings.TrimSpace(info.RTCPIP))
		if err != nil || rtcpIP.IsUnspecified() || rtcpIP.IsMulticast() {
			return "", "", fmt.Errorf("%w: remote RTCP address must be a literal unicast IP", ErrMediaNegotiation)
		}
	}
	rtcpPort := info.RTCPPort
	if rtcpPort <= 0 {
		rtcpPort = info.MediaPort + 1
	}
	if info.MediaPort > 65535 || rtcpPort <= 0 || rtcpPort > 65535 {
		return "", "", fmt.Errorf("%w: remote media port is out of range", ErrMediaNegotiation)
	}
	return netip.AddrPortFrom(remoteIP, uint16(info.MediaPort)).String(),
		netip.AddrPortFrom(rtcpIP, uint16(rtcpPort)).String(), nil
}

func acceptedMediaEndpoints(result voicehost.OutboundCallResult, codec media.Codec) (string, string, error) {
	description, err := voicehost.ParseSDPMediaDescription(result.RawSDP)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid SDP answer: %v", ErrMediaNegotiation, err)
	}
	return mediaDescriptionEndpoints(description, codec, int(codec.PayloadType()))
}

func mediaDescriptionEndpoints(description voicehost.SDPMediaDescription, codec media.Codec, payload int) (string, string, error) {
	return mediaDescriptionEndpointsWithFMTP(description, codec, payload, amrNBBandwidthEfficientFMTP)
}

func mediaDescriptionEndpointsWithFMTP(description voicehost.SDPMediaDescription, codec media.Codec, payload int, targetFMTP string) (string, string, error) {
	if description.RTCPMux {
		return "", "", fmt.Errorf("%w: RTCP mux is not supported", ErrMediaNegotiation)
	}
	info := description.Info
	if info.MediaPort <= 0 || strings.TrimSpace(info.ConnectionIP) == "" {
		return "", "", fmt.Errorf("%w: remote audio stream was rejected", ErrMediaNegotiation)
	}
	if direction := strings.ToLower(strings.TrimSpace(info.Direction)); direction != "" && direction != "sendrecv" {
		return "", "", fmt.Errorf("%w: remote audio direction %q is not bidirectional", ErrMediaNegotiation, direction)
	}
	want := sdpCodec(codec)
	want.Payload = payload
	found := false
	for _, candidate := range description.Codecs {
		if candidate.Payload == want.Payload && strings.EqualFold(candidate.EncodingName, want.EncodingName) &&
			(candidate.ClockRate == 0 || candidate.ClockRate == want.ClockRate) {
			if codec == media.CodecAMR || codec == media.CodecAMRWB {
				compatibility := voicehost.ClassifySDPAMRFMTPCompatibility(candidate.FMTP, targetFMTP)
				if !compatibility.Compatible {
					continue
				}
			}
			found = true
			break
		}
	}
	if !found {
		return "", "", fmt.Errorf("%w: answer did not accept %s payload %d", ErrMediaNegotiation, want.EncodingName, want.Payload)
	}
	if info.PTimeMS > 0 && info.PTimeMS != 20 {
		return "", "", fmt.Errorf("%w: unsupported answer ptime %d ms", ErrMediaNegotiation, info.PTimeMS)
	}
	if info.MaxPTimeMS > 0 && info.MaxPTimeMS < 20 {
		return "", "", fmt.Errorf("%w: answer maxptime %d ms is below 20 ms", ErrMediaNegotiation, info.MaxPTimeMS)
	}
	remoteIP, err := netip.ParseAddr(strings.TrimSpace(info.ConnectionIP))
	if err != nil || remoteIP.IsUnspecified() || remoteIP.IsMulticast() {
		return "", "", fmt.Errorf("%w: remote RTP address must be a literal unicast IP", ErrMediaNegotiation)
	}
	rtcpIP := remoteIP
	if strings.TrimSpace(info.RTCPIP) != "" {
		rtcpIP, err = netip.ParseAddr(strings.TrimSpace(info.RTCPIP))
		if err != nil || rtcpIP.IsUnspecified() || rtcpIP.IsMulticast() {
			return "", "", fmt.Errorf("%w: remote RTCP address must be a literal unicast IP", ErrMediaNegotiation)
		}
	}
	rtcpPort := info.RTCPPort
	if rtcpPort <= 0 {
		rtcpPort = info.MediaPort + 1
	}
	if info.MediaPort > 65535 || rtcpPort <= 0 || rtcpPort > 65535 {
		return "", "", fmt.Errorf("%w: remote media port is out of range", ErrMediaNegotiation)
	}
	return netip.AddrPortFrom(remoteIP, uint16(info.MediaPort)).String(),
		netip.AddrPortFrom(rtcpIP, uint16(rtcpPort)).String(), nil
}

func sdpCodec(codec media.Codec) voicehost.SDPCodec {
	switch codec {
	case media.CodecPCMA:
		return voicehost.NewSDPPCMACodec()
	case media.CodecAMR:
		// RFC 4867 defaults to bandwidth-efficient mode when octet-align is
		// absent. This matches the proven legacy Asterisk wire contract.
		return voicehost.NewSDPAMRCodec(int(media.CodecAMR.PayloadType()), "")
	case media.CodecAMRWB:
		return voicehost.NewSDPAMRWBCodec(int(media.CodecAMRWB.PayloadType()), "")
	default:
		return voicehost.NewSDPPCMUCodec()
	}
}

func literalAddrPort(address net.Addr) (netip.AddrPort, error) {
	if address == nil {
		return netip.AddrPort{}, errors.New("address is empty")
	}
	endpoint, err := netip.ParseAddrPort(address.String())
	if err != nil || !endpoint.Addr().IsValid() || endpoint.Addr().IsUnspecified() || endpoint.Port() == 0 {
		return netip.AddrPort{}, errors.New("address must be a literal IP and non-zero port")
	}
	return endpoint, nil
}

func closeMedia(bridge *media.Bridge) error {
	ctx, cancel := context.WithTimeout(context.Background(), mediaCleanupTimeout)
	defer cancel()
	if err := bridge.Close(ctx); err != nil {
		return fmt.Errorf("close IMS media: %w", err)
	}
	return nil
}
