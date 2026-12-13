// SPDX-License-Identifier: AGPL-3.0-only

package ims

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

var (
	ErrIncomingCallNotFound = errors.New("incoming call not found")
	ErrIncomingCallBusy     = errors.New("incoming call already owned")
	ErrIncomingCallEnded    = errors.New("incoming call ended by carrier")
)

type IncomingCallInfo struct {
	CallID     string
	Caller     string
	Callee     string
	ReceivedAt time.Time
}

type IncomingCarrierTerminator interface {
	EndCarrierCallWithResult(context.Context, string) (voicehost.DialogInfoResult, error)
}

type pendingIncomingCall struct {
	info           IncomingCallInfo
	codec          media.Codec
	negotiated     voicehost.SDPCodec
	dtmf           voicehost.SDPCodec
	dtmfEvents     uint16
	offer          string
	remoteRTP      string
	remoteRTCP     string
	sessionExpires string
	supportedTimer bool
	decision       chan voiceclient.SIPResponse
	answering      bool
}

// IncomingCallController translates the upstream inbound B2BUA's local-client
// side into typed browser decisions and the existing userspace PCM bridge. It
// owns no listener, registration recovery, process lifecycle, or browser state.
type IncomingCallController struct {
	mu             sync.Mutex
	stack          *usernet.Stack
	localIP        string
	contactURI     string
	localTag       string
	now            func() time.Time
	terminator     IncomingCarrierTerminator
	available      func() bool
	preferredCodec media.Codec
	pending        *pendingIncomingCall
	active         *InboundMediaCall
	closed         bool
}

func NewIncomingCallController(stack *usernet.Stack, localIP, contactURI, localTag string) (*IncomingCallController, error) {
	localIP = strings.TrimSpace(localIP)
	contactURI = strings.Trim(strings.TrimSpace(contactURI), "<>")
	localTag = strings.TrimSpace(localTag)
	if stack == nil || net.ParseIP(localIP) == nil || contactURI == "" || localTag == "" {
		return nil, errors.New("invalid incoming call controller configuration")
	}
	return &IncomingCallController{
		stack: stack, localIP: localIP, contactURI: contactURI, localTag: localTag, now: time.Now,
		available: func() bool { return true },
	}, nil
}

func (controller *IncomingCallController) SetCarrierTerminator(terminator IncomingCarrierTerminator) {
	if controller == nil {
		return
	}
	controller.mu.Lock()
	controller.terminator = terminator
	controller.mu.Unlock()
}

func (controller *IncomingCallController) SetAvailability(available func() bool) {
	if controller == nil {
		return
	}
	if available == nil {
		available = func() bool { return true }
	}
	controller.mu.Lock()
	controller.available = available
	controller.mu.Unlock()
}

func (controller *IncomingCallController) SetPreferredCodec(codec media.Codec) {
	if controller == nil {
		return
	}
	controller.mu.Lock()
	controller.preferredCodec = codec
	controller.mu.Unlock()
}

func (controller *IncomingCallController) Pending() (IncomingCallInfo, bool) {
	if controller == nil {
		return IncomingCallInfo{}, false
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if controller.pending == nil || controller.closed {
		return IncomingCallInfo{}, false
	}
	return controller.pending.info, true
}

func (controller *IncomingCallController) RoundTripInvite(ctx context.Context, request voiceclient.SIPRequestMessage, onProvisional voiceclient.ProvisionalResponseHandler) (voiceclient.SIPResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callID := requestHeader(request.Headers, "Call-ID")
	if callID == "" {
		return sipResponse(400, "Call-ID empty"), nil
	}
	controller.mu.Lock()
	if controller.closed {
		controller.mu.Unlock()
		return sipResponse(480, "Temporarily Unavailable"), nil
	}
	if controller.active != nil && controller.active.callID == callID {
		call := controller.active
		controller.mu.Unlock()
		return call.answerReinvite(request)
	}
	if controller.pending != nil && controller.pending.info.CallID == callID {
		controller.mu.Unlock()
		return sipResponse(491, "Request Pending"), nil
	}
	available := controller.available
	preferredCodec := controller.preferredCodec
	if controller.pending != nil || controller.active != nil {
		controller.mu.Unlock()
		return sipResponse(486, "Busy Here"), nil
	}
	controller.mu.Unlock()
	if available == nil || !available() {
		return sipResponse(486, "Busy Here"), nil
	}
	codec, negotiated, remoteRTP, remoteRTCP, err := inboundOfferEndpointsWithPreference(request.Body, preferredCodec)
	if err != nil {
		return sipResponse(488, "Not Acceptable Here"), nil
	}
	dtmf, events, err := inboundDTMF(request.Body, negotiated.Payload, nil)
	if err != nil {
		return sipResponse(488, "Not Acceptable Here"), nil
	}
	sessionExpires, supportedTimer := negotiateSessionTimerHeaders(request.Headers)
	pending := &pendingIncomingCall{
		info: IncomingCallInfo{
			CallID: callID, Caller: requestHeaderURI(request.Headers, "From"),
			Callee: requestHeaderURI(request.Headers, "To"), ReceivedAt: controller.now().UTC(),
		},
		codec: codec, negotiated: negotiated, remoteRTP: remoteRTP, remoteRTCP: remoteRTCP,
		dtmf: dtmf, dtmfEvents: events, offer: string(request.Body),
		sessionExpires: sessionExpires, supportedTimer: supportedTimer,
		decision: make(chan voiceclient.SIPResponse, 1),
	}
	controller.mu.Lock()
	if controller.closed {
		controller.mu.Unlock()
		return sipResponse(480, "Temporarily Unavailable"), nil
	}
	if controller.pending != nil || controller.active != nil {
		controller.mu.Unlock()
		return sipResponse(486, "Busy Here"), nil
	}
	controller.pending = pending
	controller.mu.Unlock()

	ringing := sipResponse(180, "Ringing")
	ringing.Headers = map[string][]string{
		"To":      {withHeaderTag(requestHeader(request.Headers, "To"), controller.localTag)},
		"Contact": {"<" + controller.contactURI + ">"},
	}
	if onProvisional != nil {
		if err := onProvisional(ctx, request, ringing); err != nil {
			controller.removePending(pending)
			return voiceclient.SIPResponse{}, err
		}
	}
	select {
	case response := <-pending.decision:
		return response, nil
	case <-ctx.Done():
		controller.removePending(pending)
		return voiceclient.SIPResponse{}, ctx.Err()
	}
}

func (controller *IncomingCallController) RoundTripRequest(ctx context.Context, request voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	method := strings.ToUpper(strings.TrimSpace(request.Method))
	callID := requestHeader(request.Headers, "Call-ID")
	switch method {
	case "CANCEL":
		if controller.resolvePending(callID, sipResponse(487, "Request Terminated")) {
			return sipResponse(200, "OK"), nil
		}
		return sipResponse(481, "Call/Transaction Does Not Exist"), nil
	case "BYE":
		if controller.remoteEnd(callID) {
			return sipResponse(200, "OK"), nil
		}
		return sipResponse(481, "Call/Transaction Does Not Exist"), nil
	case "UPDATE":
		controller.mu.Lock()
		call := controller.active
		controller.mu.Unlock()
		if call == nil || call.callID != callID {
			return sipResponse(481, "Call/Transaction Does Not Exist"), nil
		}
		if len(request.Body) == 0 {
			return call.answerEmptyUpdate(request), nil
		}
		return call.answerReinvite(request)
	case "PRACK", "INFO", "MESSAGE", "OPTIONS":
		return sipResponse(200, "OK"), nil
	default:
		return sipResponse(501, "Not Implemented"), nil
	}
}

func (controller *IncomingCallController) WriteRequest(_ context.Context, request voiceclient.SIPRequestMessage) error {
	if strings.EqualFold(strings.TrimSpace(request.Method), "ACK") {
		return nil
	}
	return fmt.Errorf("unsupported one-way browser SIP request %q", strings.TrimSpace(request.Method))
}

func (controller *IncomingCallController) Answer(ctx context.Context, callID string, bufferMS int) (*InboundMediaCall, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callID = strings.TrimSpace(callID)
	if bufferMS < 100 || bufferMS > 2000 {
		return nil, errors.New("incoming media buffer must be between 100 and 2000 ms")
	}
	controller.mu.Lock()
	pending := controller.pending
	if controller.closed || pending == nil || pending.info.CallID != callID {
		controller.mu.Unlock()
		return nil, ErrIncomingCallNotFound
	}
	if pending.answering {
		controller.mu.Unlock()
		return nil, ErrIncomingCallBusy
	}
	if controller.active != nil || controller.terminator == nil {
		controller.mu.Unlock()
		return nil, ErrIncomingCallBusy
	}
	pending.answering = true
	stack, localIP, terminator := controller.stack, controller.localIP, controller.terminator
	controller.mu.Unlock()

	payload := uint8(pending.negotiated.Payload)
	var amr media.AMRNBConfig
	var amrwb media.AMRWBConfig
	if pending.codec == media.CodecAMR {
		var err error
		_, amr, err = inboundAMRFormat(pending.negotiated.FMTP)
		if err != nil {
			controller.releaseAnswer(pending)
			return nil, err
		}
	} else if pending.codec == media.CodecAMRWB {
		var err error
		_, amrwb, err = inboundAMRWBFormat(pending.negotiated.FMTP)
		if err != nil {
			controller.releaseAnswer(pending)
			return nil, err
		}
	}
	bridge, err := media.Open(context.Background(), stack, media.Config{
		LocalRTP: net.JoinHostPort(localIP, "0"), LocalRTCP: net.JoinHostPort(localIP, "0"),
		RemoteRTP: pending.remoteRTP, RemoteRTCP: pending.remoteRTCP,
		Codec: pending.codec, PayloadType: &payload, AMRNB: amr, AMRWB: amrwb, BufferMS: bufferMS,
	})
	if err != nil {
		controller.releaseAnswer(pending)
		return nil, err
	}
	localSDP, err := mediaOffer(bridge, pending.codec)
	if err != nil {
		_ = closeMedia(bridge)
		controller.releaseAnswer(pending)
		return nil, err
	}
	call := newInboundMediaCall(callID, pending.codec, bridge, terminator, controller.clearActive)
	call.negotiated = pending.negotiated
	call.dtmf, call.dtmfEvents = pending.dtmf, pending.dtmfEvents
	call.remoteRTP, call.remoteRTCP, call.direction = pending.remoteRTP, pending.remoteRTCP, "sendrecv"
	call.sessionExpires, call.supportedTimer = pending.sessionExpires, pending.supportedTimer
	call.sessionID, call.sessionVersion = uint64(controller.now().UnixNano()), 1
	response := sipResponse(200, "OK")
	response.Headers = map[string][]string{
		"To":      {withHeaderTag("<"+pending.info.Callee+">", controller.localTag)},
		"Contact": {"<" + controller.contactURI + ">"},
	}
	applySessionTimerResponseHeaders(response.Headers, call.sessionExpires, call.supportedTimer)
	response.Body = call.mediaAnswer(localSDP, call.dtmfEvents, call.sessionVersion)
	call.lastOffer, call.lastAnswer = pending.offer, append([]byte(nil), response.Body...)

	controller.mu.Lock()
	if controller.closed || controller.pending != pending || controller.active != nil {
		controller.mu.Unlock()
		_ = closeMedia(bridge)
		return nil, ErrIncomingCallNotFound
	}
	controller.pending = nil
	controller.active = call
	controller.mu.Unlock()
	// The decision channel is buffered and has exactly one producer. Once the
	// call has become active, always complete the carrier INVITE; a browser HTTP
	// cancellation at this boundary must not strand the IMS transaction.
	pending.decision <- response
	return call, nil
}

func (controller *IncomingCallController) Reject(callID string) error {
	if !controller.resolvePending(strings.TrimSpace(callID), sipResponse(486, "Busy Here")) {
		return ErrIncomingCallNotFound
	}
	return nil
}

func (controller *IncomingCallController) Close(ctx context.Context) error {
	if controller == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	controller.mu.Lock()
	if controller.closed {
		controller.mu.Unlock()
		return nil
	}
	controller.closed = true
	pending, active := controller.pending, controller.active
	controller.pending, controller.active = nil, nil
	controller.mu.Unlock()
	if pending != nil {
		pending.decision <- sipResponse(480, "Temporarily Unavailable")
	}
	if active != nil {
		_, err := active.End(ctx)
		return err
	}
	return nil
}

func (controller *IncomingCallController) resolvePending(callID string, response voiceclient.SIPResponse) bool {
	controller.mu.Lock()
	pending := controller.pending
	if pending == nil || pending.info.CallID != callID {
		controller.mu.Unlock()
		return false
	}
	controller.pending = nil
	controller.mu.Unlock()
	pending.decision <- response
	return true
}

func (controller *IncomingCallController) removePending(pending *pendingIncomingCall) {
	controller.mu.Lock()
	if controller.pending == pending {
		controller.pending = nil
	}
	controller.mu.Unlock()
}

func (controller *IncomingCallController) releaseAnswer(pending *pendingIncomingCall) {
	controller.mu.Lock()
	if controller.pending == pending {
		pending.answering = false
	}
	controller.mu.Unlock()
}

func (controller *IncomingCallController) remoteEnd(callID string) bool {
	controller.mu.Lock()
	call := controller.active
	if call == nil || call.callID != callID {
		controller.mu.Unlock()
		return false
	}
	controller.active = nil
	controller.mu.Unlock()
	call.endFromCarrier()
	return true
}

func (controller *IncomingCallController) clearActive(call *InboundMediaCall) {
	controller.mu.Lock()
	if controller.active == call {
		controller.active = nil
	}
	controller.mu.Unlock()
}

type InboundMediaCall struct {
	callID                    string
	codec                     media.Codec
	negotiated                voicehost.SDPCodec
	dtmf                      voicehost.SDPCodec
	dtmfEvents                uint16
	remoteRTP, remoteRTCP     string
	direction                 string
	sessionID, sessionVersion uint64
	lastOffer                 string
	lastAnswer                []byte
	sessionExpires            string
	supportedTimer            bool
	bridge                    *media.Bridge
	terminator                IncomingCarrierTerminator
	onEnded                   func(*InboundMediaCall)
	errors                    chan error
	remoteDone                chan struct{}

	mu          sync.Mutex
	remoteEnded bool
	ended       bool
	endResult   voicehost.DialogInfoResult
	closeOnce   sync.Once
	closeErr    error
}

func newInboundMediaCall(callID string, codec media.Codec, bridge *media.Bridge, terminator IncomingCarrierTerminator, onEnded func(*InboundMediaCall)) *InboundMediaCall {
	call := &InboundMediaCall{
		callID: callID, codec: codec, bridge: bridge, terminator: terminator, onEnded: onEnded,
		errors: make(chan error, 2), remoteDone: make(chan struct{}),
	}
	go func() {
		if err, ok := <-bridge.Errors(); ok && err != nil {
			call.publishError(err)
		}
	}()
	return call
}

func (call *InboundMediaCall) End(ctx context.Context) (voicehost.DialogInfoResult, error) {
	if call == nil {
		return voicehost.DialogInfoResult{}, nil
	}
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.remoteEnded || call.ended {
		return call.endResult, nil
	}
	result, err := call.terminator.EndCarrierCallWithResult(ctx, call.callID)
	if closeErr := call.closeMedia(); closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	if err == nil && result.Accepted {
		call.ended, call.endResult = true, result
		if call.onEnded != nil {
			call.onEnded(call)
		}
	}
	return result, err
}

func (call *InboundMediaCall) SendDTMF(ctx context.Context, signal string, durationMS int) (string, error) {
	if call == nil {
		return "", errors.New("incoming IMS call is unavailable")
	}
	event, err := voicehost.RTPDTMFEventCode(signal)
	if err != nil {
		return "", err
	}
	call.mu.Lock()
	if call.ended || call.remoteEnded {
		call.mu.Unlock()
		return "", ErrIncomingCallEnded
	}
	if call.dtmfEvents&(uint16(1)<<event) == 0 {
		call.mu.Unlock()
		return "", errors.New("incoming IMS telephone-event was not negotiated")
	}
	payload, revision := uint8(call.dtmf.Payload), call.bridge.MediaRevision()
	call.mu.Unlock()
	// No INFO/relay fallback after a partial or failed RTP event.
	if err := call.bridge.SendDTMF(ctx, signal, durationMS, payload, revision); err != nil {
		return "", err
	}
	return voicehost.DialogDTMFRouteRTP, nil
}

func (call *InboundMediaCall) WritePCM(frame []byte, capturedAt time.Time) (bool, error) {
	if call == nil {
		return false, media.ErrClosed
	}
	return call.bridge.WritePCM(frame, capturedAt)
}

func (call *InboundMediaCall) PCM() <-chan media.PCMFrame {
	if call == nil {
		return (*media.Bridge)(nil).PCM()
	}
	return call.bridge.PCM()
}

func (call *InboundMediaCall) Errors() <-chan error {
	if call == nil {
		return nil
	}
	return call.errors
}

func (call *InboundMediaCall) RemoteEnded() <-chan struct{} {
	if call == nil {
		return nil
	}
	return call.remoteDone
}

func (call *InboundMediaCall) answerEmptyUpdate(request voiceclient.SIPRequestMessage) voiceclient.SIPResponse {
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.ended || call.remoteEnded {
		return sipResponse(481, "Call Does Not Exist")
	}
	se, supported := negotiateSessionTimerHeaders(request.Headers)
	if se != "" {
		call.sessionExpires = se
	}
	if supported {
		call.supportedTimer = true
	}
	response := sipResponse(200, "OK")
	if call.supportedTimer || call.sessionExpires != "" {
		response.Headers = make(map[string][]string, 2)
		applySessionTimerResponseHeaders(response.Headers, call.sessionExpires, call.supportedTimer)
	}
	return response
}

func (call *InboundMediaCall) answerReinvite(request voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.ended || call.remoteEnded {
		return sipResponse(481, "Call Does Not Exist"), nil
	}
	if se, supported := negotiateSessionTimerHeaders(request.Headers); se != "" || supported {
		if se != "" {
			call.sessionExpires = se
		}
		if supported {
			call.supportedTimer = true
		}
	}
	if len(request.Body) == 0 {
		response := sipResponse(200, "OK")
		if call.supportedTimer || call.sessionExpires != "" {
			response.Headers = make(map[string][]string, 2)
			applySessionTimerResponseHeaders(response.Headers, call.sessionExpires, call.supportedTimer)
		}
		return response, nil
	}
	if string(request.Body) == call.lastOffer {
		response := sipResponse(200, "OK")
		response.Body = append([]byte(nil), call.lastAnswer...)
		return response, nil
	}
	negotiated, remoteRTP, remoteRTCP, direction, err := inboundOfferEndpointsForCodec(request.Body, call.codec, &call.negotiated)
	// Keep the established RTP mapping and format for this media lifetime.
	if err != nil || negotiated.Payload != call.negotiated.Payload || negotiated.FMTP != call.negotiated.FMTP {
		return sipResponse(488, "Not Acceptable Here"), nil
	}
	_, events, err := inboundDTMF(request.Body, negotiated.Payload, &call.dtmf)
	if err != nil {
		return sipResponse(488, "Not Acceptable Here"), nil
	}
	if remoteRTP == call.remoteRTP && remoteRTCP == call.remoteRTCP &&
		direction == call.direction && events == call.dtmfEvents {
		// A session refresh is not a media transition, even with a new offer
		// version. Preserve admitted audio/DTMF and the unchanged answer origin.
		call.lastOffer = string(request.Body)
		response := sipResponse(200, "OK")
		response.Body = append([]byte(nil), call.lastAnswer...)
		return response, nil
	}
	localSDP, err := mediaOffer(call.bridge, call.codec)
	if err != nil {
		return sipResponse(503, "Media Update Failed"), nil
	}
	localSDP.Direction = direction
	version := call.sessionVersion
	answer := call.mediaAnswer(localSDP, events, version)
	if !bytes.Equal(answer, call.lastAnswer) {
		version++
		answer = call.mediaAnswer(localSDP, events, version)
	}
	// Validate the entire offer before changing either endpoint or direction.
	if err := call.bridge.SetRemoteDirection(remoteRTP, remoteRTCP,
		direction == "sendrecv" || direction == "sendonly",
		direction == "sendrecv" || direction == "recvonly"); err != nil {
		return sipResponse(503, "Media Update Failed"), nil
	}
	call.sessionVersion = version
	call.remoteRTP, call.remoteRTCP, call.direction = remoteRTP, remoteRTCP, direction
	call.dtmfEvents = events
	response := sipResponse(200, "OK")
	response.Body = answer
	call.lastOffer, call.lastAnswer = string(request.Body), append([]byte(nil), response.Body...)
	return response, nil
}

func (call *InboundMediaCall) mediaAnswer(info voicehost.SDPInfo, events uint16, version uint64) []byte {
	codecs := []voicehost.SDPCodec{call.negotiated}
	if events != 0 {
		codecs = append(codecs, call.dtmf)
	}
	return voicehost.BuildSDPAnswerWithOptions(info, voicehost.SDPAnswerOptions{
		SessionID: call.sessionID, SessionVersion: version,
		Codecs: codecs, PTimeMS: 20, MaxPTimeMS: 20,
	})
}

func (call *InboundMediaCall) endFromCarrier() {
	call.mu.Lock()
	if call.remoteEnded || call.ended {
		call.mu.Unlock()
		return
	}
	call.remoteEnded, call.ended = true, true
	call.endResult = voicehost.DialogInfoResult{Accepted: true, StatusCode: 200, Reason: "remote ended"}
	close(call.remoteDone)
	call.mu.Unlock()
	_ = call.closeMedia()
	call.publishError(ErrIncomingCallEnded)
}

func (call *InboundMediaCall) closeMedia() error {
	call.closeOnce.Do(func() { call.closeErr = closeMedia(call.bridge) })
	return call.closeErr
}

func (call *InboundMediaCall) publishError(err error) {
	select {
	case call.errors <- err:
	default:
	}
}

func inboundOfferEndpoints(body []byte) (media.Codec, voicehost.SDPCodec, string, string, error) {
	return inboundOfferEndpointsWithPreference(body, "")
}

func inboundOfferEndpointsWithPreference(body []byte, preferred media.Codec) (media.Codec, voicehost.SDPCodec, string, string, error) {
	candidates := make([]media.Codec, 0, 5)
	if preferred != "" {
		candidates = append(candidates, preferred)
	}
	for _, c := range []media.Codec{media.CodecAMR, media.CodecAMRWB, media.CodecPCMU, media.CodecPCMA} {
		if c != preferred {
			candidates = append(candidates, c)
		}
	}
	for _, codec := range candidates {
		if !media.CodecSupported(codec) {
			continue
		}
		if selected, rtp, rtcp, _, err := inboundOfferEndpointsForCodec(body, codec, nil); err == nil {
			return codec, selected, rtp, rtcp, nil
		}
	}
	return "", voicehost.SDPCodec{}, "", "", fmt.Errorf("%w: offer has no supported AMR, AMR-WB, PCMU, or PCMA media", ErrMediaNegotiation)
}

func inboundOfferEndpointsForCodec(body []byte, codec media.Codec, established *voicehost.SDPCodec) (voicehost.SDPCodec, string, string, string, error) {
	description, err := voicehost.ParseSDPMediaDescription(body)
	if err != nil {
		return voicehost.SDPCodec{}, "", "", "", fmt.Errorf("%w: invalid SDP offer: %v", ErrMediaNegotiation, err)
	}
	info, security, err := voicehost.ParseSDPWithSecurity(body)
	if err != nil || security.RTCPMuxOnly || !strings.EqualFold(security.RTPProfile, "RTP/AVP") || security.HasSecurityAttributes() {
		return voicehost.SDPCodec{}, "", "", "", fmt.Errorf("%w: unsupported offer transport", ErrMediaNegotiation)
	}
	// Decline optional mux using the original a=rtcp (or RTP+1), not the
	// mux endpoint substituted by ParseSDPMediaDescription.
	description.Info, description.RTCPMux = info, false
	direction, err := voicehost.SelectSDPAnswerDirection(info.Direction, "sendrecv")
	if err != nil {
		return voicehost.SDPCodec{}, "", "", "", err
	}
	if established != nil {
		// Direction is enforced by the existing Bridge, not endpoint validation.
		description.Info.Direction = "sendrecv"
	}
	baseWant := sdpCodec(codec)
	for _, offered := range description.Codecs {
		want := baseWant
		targetFMTP := amrNBBandwidthEfficientFMTP
		if codec == media.CodecAMRWB && voicehost.ParseSDPFmtpParameters(offered.FMTP)["octet-align"] == "1" {
			want.FMTP = "octet-align=1"
			targetFMTP = "octet-align=1"
		}
		selected := voicehost.SelectSDPAnswerCodecs([]voicehost.SDPCodec{offered}, []voicehost.SDPCodec{want})
		if len(selected) == 0 {
			continue
		}
		chosen := selected[0]
		if chosen.ClockRate != codec.ClockRate() || chosen.Channels > 1 ||
			(chosen.Payload != int(codec.PayloadType()) && (chosen.Payload < 96 || chosen.Payload > 127)) {
			continue
		}
		if codec == media.CodecAMR {
			chosen.FMTP, _, err = inboundAMRFormat(chosen.FMTP)
			if err != nil {
				continue
			}
		} else if codec == media.CodecAMRWB {
			chosen.FMTP, _, err = inboundAMRWBFormat(chosen.FMTP)
			if err != nil {
				continue
			}
		}
		if established != nil && (chosen.Payload != established.Payload || chosen.FMTP != established.FMTP) {
			continue
		}
		rtp, rtcp, err := mediaDescriptionEndpointsWithFMTP(description, codec, chosen.Payload, targetFMTP)
		if err == nil {
			return chosen, rtp, rtcp, direction, nil
		}
	}
	return voicehost.SDPCodec{}, "", "", "", fmt.Errorf("%w: no compatible %s offer", ErrMediaNegotiation, codec)
}

func sipResponse(status int, reason string) voiceclient.SIPResponse {
	return voiceclient.SIPResponse{StatusCode: status, Reason: reason}
}

func negotiateSessionTimerHeaders(headers map[string]string) (string, bool) {
	supportedHeader := strings.ToLower(requestHeader(headers, "Supported"))
	requireHeader := strings.ToLower(requestHeader(headers, "Require"))
	supportedTimer := hasOptionTag(supportedHeader, "timer") || hasOptionTag(requireHeader, "timer")
	seRaw := requestHeader(headers, "Session-Expires")
	if seRaw == "" {
		return "", supportedTimer
	}
	supportedTimer = true
	parts := strings.Split(seRaw, ";")
	seconds, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || seconds <= 0 {
		return "", supportedTimer
	}
	minSE := 0
	if minRaw := requestHeader(headers, "Min-SE"); minRaw != "" {
		minParts := strings.Split(minRaw, ";")
		if parsedMin, minErr := strconv.Atoi(strings.TrimSpace(minParts[0])); minErr == nil && parsedMin > 0 {
			minSE = parsedMin
		}
	}
	if seconds < minSE {
		seconds = minSE
	}
	if seconds < 90 {
		seconds = 90
	}
	refresher := ""
	for _, param := range parts[1:] {
		k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "refresher") {
			val := strings.ToLower(strings.TrimSpace(v))
			if val == "uac" || val == "uas" {
				refresher = val
				break
			}
		}
	}
	if refresher == "" {
		refresher = "uas"
	}
	return fmt.Sprintf("%d;refresher=%s", seconds, refresher), true
}

func applySessionTimerResponseHeaders(headers map[string][]string, sessionExpires string, supportedTimer bool) {
	if headers == nil {
		return
	}
	if supportedTimer || sessionExpires != "" {
		headers["Supported"] = []string{"timer"}
	}
	if sessionExpires != "" {
		headers["Session-Expires"] = []string{sessionExpires}
	}
}

func hasOptionTag(header, tag string) bool {
	for _, item := range strings.Split(header, ",") {
		if strings.TrimSpace(item) == tag {
			return true
		}
	}
	return false
}

func requestHeader(headers map[string]string, name string) string {
	for key, value := range headers {
		if strings.EqualFold(strings.TrimSpace(key), name) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func requestHeaderURI(headers map[string]string, name string) string {
	value := requestHeader(headers, name)
	if start := strings.Index(value, "<"); start >= 0 {
		if end := strings.Index(value[start+1:], ">"); end >= 0 {
			return strings.TrimSpace(value[start+1 : start+1+end])
		}
	}
	if index := strings.Index(value, ";"); index >= 0 {
		value = value[:index]
	}
	return strings.TrimSpace(value)
}

func withHeaderTag(value, tag string) string {
	value, tag = strings.TrimSpace(value), strings.TrimSpace(tag)
	if value == "" {
		return ""
	}
	if strings.Contains(strings.ToLower(value), ";tag=") || tag == "" {
		return value
	}
	return value + ";tag=" + tag
}

var _ voiceclient.SIPRequestTransport = (*IncomingCallController)(nil)
var _ voiceclient.SIPInviteTransport = (*IncomingCallController)(nil)
