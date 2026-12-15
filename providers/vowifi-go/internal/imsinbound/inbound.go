// SPDX-License-Identifier: AGPL-3.0-only

// Package imsinbound implements the shared inbound SIP MESSAGE / SMS report /
// incoming INVITE wire server and delivery tracker used by both internal/service
// and mobilevowifi.
package imsinbound

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/ims"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

type SMSSubmittedEvent struct {
	MessageID string
	PartNo    int
	CallID    string
	RPMR      int
	State     string
	Recipient string
	Body      string
	SentAt    time.Time
}

type DeliveryReportEvent struct {
	RequestCallID string
	RequestCSeq   int
	MessageID     string
	PartNo        int
	CallID        string
	InReplyTo     string
	RPMR          int
	State         string
	SIPCode       int
	RPCause       int
	ErrorText     string
	ObservedAt    time.Time
}

type IncomingSMSEvent struct {
	RequestCallID string
	RequestCSeq   int
	MessageID     string
	CanonicalID   bool
	Sender        string
	Recipient     string
	Body          string
	ObservedAt    time.Time
}

type IncomingCallEvent struct {
	CallID     string
	Caller     string
	Callee     string
	ReceivedAt time.Time
}

type CallEndedEvent struct {
	CallID     string
	Code       string
	Detail     string
	ObservedAt time.Time
}

type EventSink interface {
	PublishSMSSubmitted(SMSSubmittedEvent) error
	PublishSMSDelivered(DeliveryReportEvent) error
	PublishSMSReceived(IncomingSMSEvent) error
	PublishIncomingCall(IncomingCallEvent)
	PublishCallEnded(CallEndedEvent)
	OnFault(error)
}

type InboundSIPFlow interface {
	ServeIncoming(context.Context) error
}

type Handler struct {
	RegistrationSnapshot func() runtimehost.IMSRegistrationResult
	service              *messaging.Service
	tracker              *MessageTracker
	sink                 EventSink
	Server               *voicehost.IMSInboundWireServer
	calls                *ims.IncomingCallController
	outboundCalls        map[string]*OutboundCallBinding
	callAvailability     func() bool
	preferredCodec       media.Codec
	cancel               context.CancelFunc
	done                 chan struct{}
	mu                   sync.Mutex
	fault                error
	serveErr             error
	started              bool
}

var inboundInviteSequence atomic.Uint64

func NewHandler(service *messaging.Service, tracker *MessageTracker, sink EventSink) (*Handler, error) {
	if service == nil || tracker == nil || sink == nil {
		return nil, errors.New("invalid inbound messaging configuration")
	}
	inbound := &Handler{
		service: service,
		tracker: tracker,
		sink:    sink,
		done:    make(chan struct{}),
	}
	inbound.Server = &voicehost.IMSInboundWireServer{
		MessageHandler:        voicehost.IMSMessageHandlerFunc(inbound.HandleMessage),
		ByeHandler:            voicehost.IMSByeHandlerFunc(inbound.handleOutboundBye),
		OutboundDialogHandler: inbound,
		ProfileSnapshot:       inbound.registeredProfile,
	}
	return inbound, nil
}

// NewTestHandlerWithCalls constructs a narrow Handler for inbound call tests
// without a messaging service.
func NewTestHandlerWithCalls(calls *ims.IncomingCallController) *Handler {
	return &Handler{calls: calls, done: make(chan struct{})}
}

func (inbound *Handler) Tracker() *MessageTracker { return inbound.tracker }
func (inbound *Handler) Done() <-chan struct{}    { return inbound.done }

func (inbound *Handler) ConfigureVoice(stack *usernet.Stack, localIP, contactURI, localTag, userAgent string, profile voiceclient.IMSProfile, binding voiceclient.RegistrationBinding, carrier voiceclient.SIPRequestTransport) error {
	if inbound == nil || stack == nil || carrier == nil || strings.TrimSpace(binding.ContactURI) == "" {
		return errors.New("invalid inbound voice configuration")
	}
	controller, err := ims.NewIncomingCallController(stack, localIP, contactURI, localTag)
	if err != nil {
		return err
	}
	inbound.mu.Lock()
	defer inbound.mu.Unlock()
	if inbound.started || inbound.calls != nil {
		return errors.New("inbound voice is already configured")
	}
	notifier := &incomingCallNotifier{
		controller: controller,
		sink:       inbound.sink,
	}
	inbound.Server.Agent = &voicehost.IMSInboundAgent{
		ClientTransport:  notifier,
		Profile:          profile,
		Registration:     binding,
		ClientContactURI: contactURI,
		LocalContactURI:  binding.ContactURI,
		LocalTag:         localTag,
		UserAgent:        userAgent,
	}
	inbound.Server.CarrierTransport = carrier
	inbound.Server.Profile = profile
	inbound.Server.Registration = binding
	inbound.Server.ContactURI = binding.ContactURI
	inbound.Server.LocalTag = localTag
	inbound.Server.UserAgent = userAgent
	inbound.Server.ResponseHeaders = ResponseNetworkHeaders(profile)
	inbound.Server.ByeHandler = voicehost.IMSByeHandlerFunc(inbound.handleOutboundBye)
	inbound.Server.OutboundDialogHandler = inbound
	controller.SetCarrierTerminator(inbound.Server)
	if inbound.callAvailability != nil {
		controller.SetAvailability(inbound.callAvailability)
	}
	if inbound.preferredCodec != "" {
		controller.SetPreferredCodec(inbound.preferredCodec)
	}
	inbound.calls = controller
	return nil
}

func (inbound *Handler) SetPreferredCodec(codec media.Codec) {
	if inbound == nil {
		return
	}
	inbound.mu.Lock()
	inbound.preferredCodec = codec
	calls := inbound.calls
	inbound.mu.Unlock()
	if calls != nil {
		calls.SetPreferredCodec(codec)
	}
}

func (inbound *Handler) SetCallAvailability(available func() bool) {
	if inbound == nil {
		return
	}
	inbound.mu.Lock()
	inbound.callAvailability = available
	calls := inbound.calls
	inbound.mu.Unlock()
	if calls != nil {
		calls.SetAvailability(available)
	}
}

func (inbound *Handler) Start(flow InboundSIPFlow) error {
	if inbound == nil || flow == nil {
		return errors.New("inbound SIP flow is unavailable")
	}
	inbound.mu.Lock()
	defer inbound.mu.Unlock()
	if inbound.started {
		return errors.New("inbound SIP flow is already running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	inbound.cancel = cancel
	inbound.started = true
	go func() { inbound.Finish(flow.ServeIncoming(ctx)) }()
	return nil
}

func (inbound *Handler) PendingCall() (ims.IncomingCallInfo, bool) {
	if inbound == nil {
		return ims.IncomingCallInfo{}, false
	}
	inbound.mu.Lock()
	calls := inbound.calls
	inbound.mu.Unlock()
	if calls == nil {
		return ims.IncomingCallInfo{}, false
	}
	return calls.Pending()
}

func (inbound *Handler) AnswerCall(ctx context.Context, callID string, bufferMS int) (*ims.InboundMediaCall, error) {
	if inbound == nil {
		return nil, ims.ErrIncomingCallNotFound
	}
	inbound.mu.Lock()
	calls := inbound.calls
	inbound.mu.Unlock()
	if calls == nil {
		return nil, ims.ErrIncomingCallNotFound
	}
	return calls.Answer(ctx, callID, bufferMS)
}

func (inbound *Handler) RejectCall(callID string) error {
	if inbound == nil {
		return ims.ErrIncomingCallNotFound
	}
	inbound.mu.Lock()
	calls := inbound.calls
	inbound.mu.Unlock()
	if calls == nil {
		return ims.ErrIncomingCallNotFound
	}
	return calls.Reject(callID)
}

// OutboundCallBinding couples an outbound SIP Call-ID to imsinbound.Handler so
// incoming SIP BYE, UPDATE, and in-dialog re-INVITE requests from the carrier
// reach the established outbound dialog rather than returning 481 or 486.
type OutboundCallBinding struct {
	handler     *Handler
	callID      string
	agent       *voicehost.IMSOutboundAgent
	call        *ims.MediaCall
	byeObserved bool
	released    bool
}

func (inbound *Handler) TrackOutboundCall(callID string, agent *voicehost.IMSOutboundAgent) *OutboundCallBinding {
	callID = strings.TrimSpace(callID)
	if inbound == nil || callID == "" || agent == nil {
		return nil
	}
	binding := &OutboundCallBinding{
		handler: inbound,
		callID:  callID,
		agent:   agent,
	}
	inbound.mu.Lock()
	if inbound.outboundCalls == nil {
		inbound.outboundCalls = make(map[string]*OutboundCallBinding)
	}
	inbound.outboundCalls[callID] = binding
	inbound.mu.Unlock()
	return binding
}

func (b *OutboundCallBinding) Attach(call *ims.MediaCall) {
	if b == nil || b.handler == nil || call == nil {
		return
	}
	b.handler.mu.Lock()
	if b.released {
		b.handler.mu.Unlock()
		return
	}
	b.call = call
	byeAlreadyObserved := b.byeObserved
	b.handler.mu.Unlock()

	call.SetOnEnd(b.Release)
	if byeAlreadyObserved {
		call.ObserveRemoteBye()
	}
}

func (b *OutboundCallBinding) Release() {
	if b == nil || b.handler == nil {
		return
	}
	b.handler.mu.Lock()
	b.released = true
	if current, ok := b.handler.outboundCalls[b.callID]; ok && current == b {
		delete(b.handler.outboundCalls, b.callID)
	}
	b.handler.mu.Unlock()
}

func (inbound *Handler) lookupOutboundBinding(callID string) *OutboundCallBinding {
	if inbound == nil {
		return nil
	}
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil
	}
	inbound.mu.Lock()
	defer inbound.mu.Unlock()
	return inbound.outboundCalls[callID]
}

func (inbound *Handler) handleOutboundBye(_ context.Context, req voicehost.IMSByeRequest) (voicehost.IMSByeResult, error) {
	callID := strings.TrimSpace(req.CallID)
	if inbound == nil || callID == "" {
		return voicehost.IMSByeResult{}, nil
	}
	inbound.mu.Lock()
	binding := inbound.outboundCalls[callID]
	if binding == nil {
		inbound.mu.Unlock()
		return voicehost.IMSByeResult{}, nil
	}
	binding.byeObserved = true
	call := binding.call
	agent := binding.agent
	delete(inbound.outboundCalls, callID)
	inbound.mu.Unlock()

	if call != nil {
		call.ObserveRemoteBye()
	} else if agent != nil {
		agent.ObserveRemoteBye(callID)
	}
	return voicehost.IMSByeResult{
		Handled:    true,
		StatusCode: 200,
		Reason:     "OK",
	}, nil
}

func (inbound *Handler) HandleOutboundUpdate(ctx context.Context, req voicehost.InboundDialogRequest) (voicehost.InboundCallResult, bool, error) {
	binding := inbound.lookupOutboundBinding(req.CallID)
	if binding == nil || binding.agent == nil {
		return voicehost.InboundCallResult{}, false, nil
	}
	return binding.agent.HandleInboundUpdate(ctx, req)
}

func (inbound *Handler) HandleOutboundReinvite(ctx context.Context, req voicehost.InboundCallRequest) (voicehost.InboundCallResult, bool, error) {
	binding := inbound.lookupOutboundBinding(req.CallID)
	if binding == nil || binding.agent == nil {
		return voicehost.InboundCallResult{}, false, nil
	}
	return binding.agent.HandleInboundReinvite(ctx, req)
}

func (inbound *Handler) AckOutboundCall(_ context.Context, info voicehost.DialogInfo) bool {
	binding := inbound.lookupOutboundBinding(info.CallID)
	return binding != nil && binding.agent != nil && binding.agent.HasDialog(info.CallID)
}

func (inbound *Handler) HandleSIPIncoming(ctx context.Context, request voiceclient.SIPIncomingRequest) []voiceclient.SIPIncomingResponse {
	invite := beginInviteDiagnostic(request)
	responses, err := inbound.Server.HandleRequest(ctx, request)
	logInviteDiagnostic(invite, "handler_complete", 0, err)
	out := make([]voiceclient.SIPIncomingResponse, 0, len(responses))
	for _, response := range responses {
		if IsSMSReport(request, response) && response.StatusCode >= 200 && response.StatusCode < 300 {
			// Reports require a post-write callback. WireSIPFlow uses the
			// streaming interface; buffered callers must not silently lose them.
			response = WithoutSMSReport(response)
			response.StatusCode, response.Reason = 503, "SMS report requires streaming transport"
		}
		if !response.NoResponse {
			logInviteDiagnostic(invite, "response_prepared", response.StatusCode, nil)
		}
		out = append(out, voiceclient.SIPIncomingResponse{
			StatusCode: response.StatusCode, Reason: response.Reason, Headers: response.Headers,
			Body: append([]byte(nil), response.Body...), NoResponse: response.NoResponse,
		})
	}
	return out
}

func (inbound *Handler) HandleSIPIncomingStreaming(ctx context.Context, request voiceclient.SIPIncomingRequest, emit func(voiceclient.SIPIncomingResponse) error) error {
	if inbound == nil || emit == nil {
		return errors.New("inbound SIP streaming handler is unavailable")
	}
	invite := beginInviteDiagnostic(request)
	var report *voiceclient.SIPRequestMessage
	var reportTransport voiceclient.SIPRequestTransport
	err := inbound.Server.HandleRequestStreaming(ctx, request, func(response voicehost.IMSInboundWireResponse) error {
		var reportErr error
		if IsSMSReport(request, response) && response.StatusCode >= 200 && response.StatusCode < 300 {
			if inbound.RegistrationSnapshot == nil {
				reportErr = errors.New("SMS registration owner unavailable")
			} else {
				registration := inbound.RegistrationSnapshot()
				report, reportErr = BuildSMSReport(request, response, registration, inbound.Server.LocalTag, inbound.Server.UserAgent)
				reportTransport = registration.VoiceTransport
			}
			response = WithoutSMSReport(response)
			if reportErr != nil {
				response.StatusCode, response.Reason = 500, "SMS report unavailable"
				log.Printf("ims_inbound_sms_report phase=prepare status=500 failed=true")
				if inbound.sink != nil {
					inbound.sink.OnFault(reportErr)
				}
			}
		}
		emitErr := emit(voiceclient.SIPIncomingResponse{
			StatusCode: response.StatusCode, Reason: response.Reason, Headers: response.Headers,
			Body: append([]byte(nil), response.Body...), NoResponse: response.NoResponse,
		})
		if !response.NoResponse {
			logInviteDiagnostic(invite, "response_write", response.StatusCode, emitErr)
		}
		return errors.Join(emitErr, reportErr)
	})
	logInviteDiagnostic(invite, "handler_complete", 0, err)
	if err == nil && report != nil && reportTransport != nil {
		// TS 24.341 section 5.3.2.4: RP-ACK is a separate MESSAGE to
		// the asserted IP-SM-GW, sent only after the SIP response is written.
		reportCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		response, sendErr := voiceclient.RoundTripRequestWithDigestAuth(reportCtx, reportTransport, *report)
		err = sendErr
		if err == nil && (response.StatusCode < 200 || response.StatusCode >= 300) {
			err = fmt.Errorf("SMS report rejected: SIP %d", response.StatusCode)
		}
		log.Printf("ims_inbound_sms_report status=%d failed=%t", response.StatusCode, err != nil)
		if err != nil && inbound.sink != nil {
			inbound.sink.OnFault(err)
		}
	}
	return err
}

func (inbound *Handler) HandleMessage(ctx context.Context, request voicehost.IMSMessageRequest) (voicehost.IMSMessageResult, error) {
	result, err := inbound.service.HandleIMSMessage(ctx, messaging.IMSMessageRequest{
		FromURI: request.FromURI, ToURI: request.ToURI, CallID: request.CallID, CSeq: request.CSeq,
		ContentType: request.ContentType, Body: append([]byte(nil), request.Body...), Headers: request.Headers,
	})
	var publishErr error
	if err == nil && result.Incoming != nil && inbound.sink != nil {
		msgID := fmt.Sprintf("ims:%s:%d", request.CallID, request.CSeq)
		canonical := false
		if result.RPDU.Kind == messaging.SMSRPDUKindData && !result.Incoming.Timestamp.IsZero() {
			id, identityErr := IncomingSMSIdentity(result.Incoming)
			if identityErr != nil {
				return voicehost.IMSMessageResult{StatusCode: 500, Reason: "SMS identity unavailable"}, identityErr
			}
			// Carrier retries may change Call-ID, RP-MR and process generation.
			// Core's existing durable identity/notification store deduplicates this key.
			msgID, canonical = id, true
		}
		observed := time.Now().UTC()
		if !result.Incoming.Timestamp.IsZero() {
			observed = result.Incoming.Timestamp
		}
		publishErr = inbound.sink.PublishSMSReceived(IncomingSMSEvent{
			RequestCallID: request.CallID,
			RequestCSeq:   request.CSeq,
			MessageID:     msgID,
			CanonicalID:   canonical,
			Sender:        result.Incoming.Sender,
			Recipient:     result.Incoming.Recipient,
			Body:          result.Incoming.Content,
			ObservedAt:    observed,
		})
	}
	if err == nil && publishErr == nil && result.DeliveryReport != nil && inbound.sink != nil {
		match := inbound.tracker.Resolve(result.DeliveryReport)
		observed := time.Now().UTC()
		if !result.DeliveryReport.ReportAt.IsZero() {
			observed = result.DeliveryReport.ReportAt
		}
		publishErr = inbound.sink.PublishSMSDelivered(DeliveryReportEvent{
			RequestCallID: request.CallID,
			RequestCSeq:   request.CSeq,
			MessageID:     match.MessageID,
			PartNo:        match.PartNo,
			CallID:        result.DeliveryReport.CallID,
			InReplyTo:     result.DeliveryReport.InReplyTo,
			RPMR:          result.DeliveryReport.RPMR,
			State:         firstNonEmpty(result.DeliveryReport.State, match.State),
			SIPCode:       result.DeliveryReport.SIPCode,
			RPCause:       result.DeliveryReport.RPCause,
			ErrorText:     result.DeliveryReport.ErrorText,
			ObservedAt:    observed,
		})
	}
	// A bad peer payload is a transaction failure, not a dead receive loop.
	// Only an actual durable write can establish or clear the queue fault.
	if err == nil && (result.Incoming != nil || result.DeliveryReport != nil) {
		inbound.mu.Lock()
		inbound.fault = publishErr
		inbound.mu.Unlock()
		if publishErr != nil && inbound.sink != nil {
			inbound.sink.OnFault(publishErr)
		}
	}
	if publishErr != nil {
		log.Printf("ims_inbound_message status=500 content_failed=false persistence_failed=true")
		return voicehost.IMSMessageResult{StatusCode: 500, Reason: "message persistence unavailable"}, publishErr
	}
	log.Printf("ims_inbound_message status=%d content_failed=%t persistence_failed=false", result.StatusCode, err != nil)
	return voicehost.IMSMessageResult{
		StatusCode: result.StatusCode, Reason: result.Reason,
		ContentType: result.ReplyContentType, Body: append([]byte(nil), result.ReplyBody...),
	}, err
}

func (inbound *Handler) registeredProfile() voiceclient.IMSProfile {
	if inbound == nil {
		return voiceclient.IMSProfile{}
	}
	if inbound.RegistrationSnapshot != nil {
		if registration := inbound.RegistrationSnapshot(); registration.Registered {
			return registration.Profile
		}
	}
	if inbound.Server != nil {
		return inbound.Server.Profile
	}
	return voiceclient.IMSProfile{}
}

func (inbound *Handler) Finish(err error) {
	inbound.mu.Lock()
	inbound.serveErr = err
	inbound.mu.Unlock()
	close(inbound.done)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, voiceclient.ErrSIPFlowClosed) && inbound.sink != nil {
		inbound.sink.OnFault(err)
	}
}

func (inbound *Handler) Fault() error {
	if inbound == nil {
		return errors.New("inbound messaging is not running")
	}
	inbound.mu.Lock()
	defer inbound.mu.Unlock()
	if inbound.serveErr != nil && !errors.Is(inbound.serveErr, context.Canceled) && !errors.Is(inbound.serveErr, voiceclient.ErrSIPFlowClosed) {
		return errors.Join(inbound.serveErr, inbound.fault)
	}
	return inbound.fault
}

func (inbound *Handler) Close(ctx context.Context) error {
	if inbound == nil {
		return nil
	}
	inbound.mu.Lock()
	started := inbound.started
	cancel := inbound.cancel
	calls := inbound.calls
	inbound.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	var callErr error
	if calls != nil {
		callErr = calls.Close(ctx)
	}
	if !started {
		return callErr
	}
	cancel()
	select {
	case <-inbound.done:
		inbound.mu.Lock()
		serveErr := inbound.serveErr
		inbound.mu.Unlock()
		if errors.Is(serveErr, context.Canceled) || errors.Is(serveErr, voiceclient.ErrSIPFlowClosed) {
			return callErr
		}
		return errors.Join(callErr, serveErr)
	case <-ctx.Done():
		return errors.Join(callErr, ctx.Err())
	}
}

type incomingCallNotifier struct {
	controller *ims.IncomingCallController
	sink       EventSink
}

func (n *incomingCallNotifier) RoundTripInvite(ctx context.Context, request voiceclient.SIPRequestMessage, onProvisional voiceclient.ProvisionalResponseHandler) (voiceclient.SIPResponse, error) {
	notified := false
	wrappedProvisional := func(pCtx context.Context, req voiceclient.SIPRequestMessage, resp voiceclient.SIPResponse) error {
		if !notified && resp.StatusCode == 180 && n.sink != nil {
			notified = true
			if info, ok := n.controller.Pending(); ok {
				n.sink.PublishIncomingCall(IncomingCallEvent{
					CallID:     info.CallID,
					Caller:     info.Caller,
					Callee:     info.Callee,
					ReceivedAt: info.ReceivedAt,
				})
			}
		}
		if onProvisional != nil {
			return onProvisional(pCtx, req, resp)
		}
		return nil
	}
	return n.controller.RoundTripInvite(ctx, request, wrappedProvisional)
}

func (n *incomingCallNotifier) RoundTripRequest(ctx context.Context, request voiceclient.SIPRequestMessage) (voiceclient.SIPResponse, error) {
	method := strings.ToUpper(strings.TrimSpace(request.Method))
	var callID string
	for k, v := range request.Headers {
		if strings.EqualFold(k, "Call-ID") {
			callID = strings.TrimSpace(v)
			break
		}
	}
	resp, err := n.controller.RoundTripRequest(ctx, request)
	if err == nil && resp.StatusCode == 200 && (method == "CANCEL" || method == "BYE") && n.sink != nil {
		n.sink.PublishCallEnded(CallEndedEvent{
			CallID:     callID,
			Code:       strings.ToLower(method),
			Detail:     "remote_" + strings.ToLower(method),
			ObservedAt: time.Now().UTC(),
		})
	}
	return resp, err
}

func (n *incomingCallNotifier) WriteRequest(ctx context.Context, request voiceclient.SIPRequestMessage) error {
	return n.controller.WriteRequest(ctx, request)
}

func beginInviteDiagnostic(request voiceclient.SIPIncomingRequest) uint64 {
	if !strings.EqualFold(strings.TrimSpace(request.Method), "INVITE") {
		return 0
	}
	invite := inboundInviteSequence.Add(1)
	logInviteDiagnostic(invite, "received", 0, nil)
	return invite
}

// Correlate within this process using a local sequence, never a carrier Call-ID,
// URI, SDP, raw error or header. A prepared response is not proof of a wire write.
func logInviteDiagnostic(invite uint64, phase string, status int, err error) {
	if invite != 0 {
		log.Printf("ims_inbound_invite request=%d phase=%s status=%d failed=%t", invite, phase, status, err != nil)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

var (
	_ voiceclient.SIPIncomingRequestHandler          = (*Handler)(nil)
	_ voiceclient.SIPStreamingIncomingRequestHandler = (*Handler)(nil)
)
