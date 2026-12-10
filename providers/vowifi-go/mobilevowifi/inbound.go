// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/emiago/sipgo/sip"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/ims"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

type mobileMessageTracker struct {
	mu      sync.Mutex
	parts   map[string]messaging.DeliveryPartMatch
	status  map[string]messaging.DeliveryStatus
	onEvent func(Event)
}

func newMobileMessageTracker(onEvent func(Event)) *mobileMessageTracker {
	return &mobileMessageTracker{
		parts:   make(map[string]messaging.DeliveryPartMatch),
		status:  make(map[string]messaging.DeliveryStatus),
		onEvent: onEvent,
	}
}

func (tracker *mobileMessageTracker) CreateSMSDelivery(messageID, imsi, deviceID, peer, content string, partsTotal int, at time.Time) error {
	tracker.mu.Lock()
	tracker.status[messageID] = messaging.DeliveryStatus{
		MessageID: messageID, IMSI: imsi, DeviceID: deviceID, Peer: peer,
		Content: content, PartsTotal: partsTotal, State: "pending", CreatedAt: at, UpdatedAt: at,
	}
	tracker.mu.Unlock()
	return nil
}

func (tracker *mobileMessageTracker) UpsertSMSDeliveryPart(messageID string, partNo int, callID string, rpMR int, state string, sentAt time.Time) error {
	match := messaging.DeliveryPartMatch{MessageID: messageID, PartNo: partNo, State: state}
	tracker.mu.Lock()
	if strings.TrimSpace(callID) != "" {
		tracker.parts["call:"+strings.TrimSpace(callID)] = match
	}
	if rpMR > 0 {
		tracker.parts[fmt.Sprintf("mr:%d", rpMR)] = match
	}
	tracker.mu.Unlock()
	if tracker.onEvent != nil {
		tracker.onEvent(Event{
			Kind:       EventSMSDelivery,
			MessageID:  messageID,
			State:      strings.TrimSpace(state),
			CallID:     strings.TrimSpace(callID),
			ObservedAt: sentAt,
		})
	}
	return nil
}

func (tracker *mobileMessageTracker) MarkSMSDeliveryPartReport(inReplyTo, callID, _ string, rpMR int, state string, _ int, _ int, _ string, _ time.Time) (messaging.DeliveryPartMatch, error) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	for _, key := range []string{"call:" + strings.TrimSpace(inReplyTo), "call:" + strings.TrimSpace(callID), fmt.Sprintf("mr:%d", rpMR)} {
		if match, found := tracker.parts[key]; found && key != "call:" && key != "mr:0" {
			match.State = state
			return match, nil
		}
	}
	return messaging.DeliveryPartMatch{State: state}, nil
}

func (tracker *mobileMessageTracker) RecomputeSMSDelivery(string, time.Time) error { return nil }

func (tracker *mobileMessageTracker) UpdateSMSDeliveryState(messageID, state, lastError string, acks int, at time.Time) error {
	tracker.mu.Lock()
	status := tracker.status[messageID]
	status.State, status.LastError, status.Acks, status.UpdatedAt = state, lastError, acks, at
	tracker.status[messageID] = status
	tracker.mu.Unlock()
	return nil
}

func (tracker *mobileMessageTracker) GetSMSDeliveryStatus(messageID string) (*messaging.DeliveryStatus, error) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	status, found := tracker.status[messageID]
	if !found {
		return nil, messaging.ErrDeliveryNotFound
	}
	copyStatus := status
	return &copyStatus, nil
}

func (tracker *mobileMessageTracker) resolve(report *messaging.SMSDeliveryReport) messaging.DeliveryPartMatch {
	if report == nil {
		return messaging.DeliveryPartMatch{}
	}
	match, _ := tracker.MarkSMSDeliveryPartReport(report.InReplyTo, report.CallID, "", report.RPMR, report.State, report.SIPCode, report.RPCause, report.ErrorText, report.ReportAt)
	return match
}

type inboundSIPFlow interface {
	ServeIncoming(context.Context) error
}

type mobileInboundHandler struct {
	registrationSnapshot func() runtimehost.IMSRegistrationResult
	service              *messaging.Service
	tracker              *mobileMessageTracker
	server               *voicehost.IMSInboundWireServer
	calls                *ims.IncomingCallController
	onEvent              func(Event)

	mu       sync.Mutex
	cancel   context.CancelFunc
	done     chan struct{}
	serveErr error
	started  bool
}

func newMobileInboundHandler(service *messaging.Service, tracker *mobileMessageTracker, onEvent func(Event)) (*mobileInboundHandler, error) {
	if service == nil || tracker == nil {
		return nil, errors.New("invalid mobile inbound messaging config")
	}
	inbound := &mobileInboundHandler{
		service: service,
		tracker: tracker,
		onEvent: onEvent,
		done:    make(chan struct{}),
	}
	inbound.server = &voicehost.IMSInboundWireServer{
		MessageHandler:  voicehost.IMSMessageHandlerFunc(inbound.handleMessage),
		ProfileSnapshot: inbound.registeredProfile,
	}
	return inbound, nil
}

func (inbound *mobileInboundHandler) ConfigureVoice(stack *usernet.Stack, localIP, contactURI, localTag, userAgent string, profile voiceclient.IMSProfile, binding voiceclient.RegistrationBinding, carrier voiceclient.SIPRequestTransport) error {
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
		return errors.New("inbound voice already configured")
	}
	notifier := &incomingCallNotifier{
		controller: controller,
		onEvent:    inbound.onEvent,
	}
	inbound.server.Agent = &voicehost.IMSInboundAgent{
		ClientTransport:  notifier,
		Profile:          profile,
		Registration:     binding,
		ClientContactURI: contactURI,
		LocalContactURI:  binding.ContactURI,
		LocalTag:         localTag,
		UserAgent:        userAgent,
	}
	inbound.server.CarrierTransport = carrier
	inbound.server.Profile = profile
	inbound.server.Registration = binding
	inbound.server.ContactURI = binding.ContactURI
	inbound.server.LocalTag = localTag
	inbound.server.UserAgent = userAgent
	inbound.server.ResponseHeaders = responseNetworkHeaders(profile)
	controller.SetCarrierTerminator(inbound.server)
	inbound.calls = controller
	return nil
}

func (inbound *mobileInboundHandler) SetCallAvailability(available func() bool) {
	if inbound == nil {
		return
	}
	inbound.mu.Lock()
	calls := inbound.calls
	inbound.mu.Unlock()
	if calls != nil {
		calls.SetAvailability(available)
	}
}

func (inbound *mobileInboundHandler) Start(flow inboundSIPFlow) error {
	if inbound == nil || flow == nil {
		return errors.New("inbound SIP flow is unavailable")
	}
	inbound.mu.Lock()
	defer inbound.mu.Unlock()
	if inbound.started {
		return errors.New("inbound SIP flow already running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	inbound.cancel = cancel
	inbound.started = true
	go func() {
		err := flow.ServeIncoming(ctx)
		inbound.mu.Lock()
		inbound.serveErr = err
		inbound.mu.Unlock()
		close(inbound.done)
	}()
	return nil
}

func (inbound *mobileInboundHandler) PendingCall() (ims.IncomingCallInfo, bool) {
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

func (inbound *mobileInboundHandler) AnswerCall(ctx context.Context, callID string, bufferMS int) (*ims.InboundMediaCall, error) {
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

func (inbound *mobileInboundHandler) RejectCall(callID string) error {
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

func (inbound *mobileInboundHandler) HandleSIPIncoming(ctx context.Context, request voiceclient.SIPIncomingRequest) []voiceclient.SIPIncomingResponse {
	responses, _ := inbound.server.HandleRequest(ctx, request)
	out := make([]voiceclient.SIPIncomingResponse, 0, len(responses))
	for _, response := range responses {
		if isSMSReport(request, response) && response.StatusCode >= 200 && response.StatusCode < 300 {
			response = withoutSMSReport(response)
			response.StatusCode, response.Reason = 503, "SMS report requires streaming transport"
		}
		out = append(out, voiceclient.SIPIncomingResponse{
			StatusCode: response.StatusCode, Reason: response.Reason, Headers: response.Headers,
			Body: append([]byte(nil), response.Body...), NoResponse: response.NoResponse,
		})
	}
	return out
}

func (inbound *mobileInboundHandler) HandleSIPIncomingStreaming(ctx context.Context, request voiceclient.SIPIncomingRequest, emit func(voiceclient.SIPIncomingResponse) error) error {
	if inbound == nil || emit == nil {
		return errors.New("inbound SIP streaming handler unavailable")
	}
	var report *voiceclient.SIPRequestMessage
	var reportTransport voiceclient.SIPRequestTransport
	err := inbound.server.HandleRequestStreaming(ctx, request, func(response voicehost.IMSInboundWireResponse) error {
		var reportErr error
		if isSMSReport(request, response) && response.StatusCode >= 200 && response.StatusCode < 300 {
			if inbound.registrationSnapshot == nil {
				reportErr = errors.New("SMS registration owner unavailable")
			} else {
				registration := inbound.registrationSnapshot()
				report, reportErr = inbound.buildSMSReport(request, response, registration)
				reportTransport = registration.VoiceTransport
			}
			response = withoutSMSReport(response)
			if reportErr != nil {
				response.StatusCode, response.Reason = 500, "SMS report unavailable"
			}
		}
		emitErr := emit(voiceclient.SIPIncomingResponse{
			StatusCode: response.StatusCode, Reason: response.Reason, Headers: response.Headers,
			Body: append([]byte(nil), response.Body...), NoResponse: response.NoResponse,
		})
		return errors.Join(emitErr, reportErr)
	})
	if err == nil && report != nil && reportTransport != nil {
		reportCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		response, sendErr := voiceclient.RoundTripRequestWithDigestAuth(reportCtx, reportTransport, *report)
		err = sendErr
		if err == nil && (response.StatusCode < 200 || response.StatusCode >= 300) {
			err = fmt.Errorf("SMS report rejected: SIP %d", response.StatusCode)
		}
	}
	return err
}

func (inbound *mobileInboundHandler) handleMessage(ctx context.Context, request voicehost.IMSMessageRequest) (voicehost.IMSMessageResult, error) {
	result, err := inbound.service.HandleIMSMessage(ctx, messaging.IMSMessageRequest{
		FromURI: request.FromURI, ToURI: request.ToURI, CallID: request.CallID, CSeq: request.CSeq,
		ContentType: request.ContentType, Body: append([]byte(nil), request.Body...), Headers: request.Headers,
	})
	if err == nil && result.Incoming != nil && inbound.onEvent != nil {
		msgID := fmt.Sprintf("ims:%s:%d", request.CallID, request.CSeq)
		if result.RPDU.Kind == messaging.SMSRPDUKindData && !result.Incoming.Timestamp.IsZero() {
			if computed, idErr := incomingSMSIdentity(result.Incoming); idErr == nil {
				msgID = computed
			}
		}
		observed := time.Now().UTC()
		if !result.Incoming.Timestamp.IsZero() {
			observed = result.Incoming.Timestamp
		}
		inbound.onEvent(Event{
			Kind:       EventSMSReceived,
			MessageID:  msgID,
			Sender:     result.Incoming.Sender,
			Recipient:  result.Incoming.Recipient,
			Body:       result.Incoming.Content,
			ObservedAt: observed,
		})
	}
	if err == nil && result.DeliveryReport != nil && inbound.onEvent != nil {
		match := inbound.tracker.resolve(result.DeliveryReport)
		observed := time.Now().UTC()
		if !result.DeliveryReport.ReportAt.IsZero() {
			observed = result.DeliveryReport.ReportAt
		}
		inbound.onEvent(Event{
			Kind:       EventSMSDelivery,
			MessageID:  match.MessageID,
			CallID:     result.DeliveryReport.CallID,
			State:      firstNonEmpty(result.DeliveryReport.State, match.State),
			SIPCode:    result.DeliveryReport.SIPCode,
			RPCause:    result.DeliveryReport.RPCause,
			Detail:     result.DeliveryReport.ErrorText,
			ObservedAt: observed,
		})
	}
	return voicehost.IMSMessageResult{
		StatusCode: result.StatusCode, Reason: result.Reason,
		ContentType: result.ReplyContentType, Body: append([]byte(nil), result.ReplyBody...),
	}, err
}

func (inbound *mobileInboundHandler) registeredProfile() voiceclient.IMSProfile {
	if inbound == nil {
		return voiceclient.IMSProfile{}
	}
	if inbound.registrationSnapshot != nil {
		if registration := inbound.registrationSnapshot(); registration.Registered {
			return registration.Profile
		}
	}
	if inbound.server != nil {
		return inbound.server.Profile
	}
	return voiceclient.IMSProfile{}
}

func (inbound *mobileInboundHandler) buildSMSReport(request voiceclient.SIPIncomingRequest, response voicehost.IMSInboundWireResponse, registration runtimehost.IMSRegistrationResult) (*voiceclient.SIPRequestMessage, error) {
	if !registration.Registered || registration.VoiceTransport == nil {
		return nil, errors.New("SMS report registration or transport unavailable")
	}
	parser := sip.HeadersParser{"p-asserted-identity": sip.DefaultHeadersParser()["contact"]}
	var gateway, callID string
	for name, values := range request.Headers {
		if strings.EqualFold(name, "Call-ID") && len(values) == 1 {
			callID = strings.TrimSpace(values[0])
		}
		if !strings.EqualFold(name, "P-Asserted-Identity") {
			continue
		}
		for _, value := range values {
			if strings.ContainsAny(value, "\r\n") {
				return nil, errors.New("invalid SMS gateway identity")
			}
			headers, err := parser.ParseHeader(nil, []byte("P-Asserted-Identity: "+value))
			if err != nil {
				return nil, errors.New("invalid SMS gateway identity")
			}
			for _, header := range headers {
				address, ok := header.(*sip.ContactHeader)
				if !ok || (!strings.EqualFold(address.Address.Scheme, "sip") && !strings.EqualFold(address.Address.Scheme, "sips")) {
					continue
				}
				uri := address.Address.String()
				if address.Address.Host == "" || (gateway != "" && gateway != uri) {
					return nil, errors.New("ambiguous SMS gateway identity")
				}
				gateway = uri
			}
		}
	}
	if gateway == "" || callID == "" || strings.ContainsAny(callID, "\r\n") {
		return nil, errors.New("SMS report missing asserted gateway or transaction identity")
	}
	report, err := voiceclient.BuildMessageRequest(voiceclient.DialogRequestConfig{
		Profile: registration.Profile, Registration: registration.Binding,
		ContactURI: registration.Binding.ContactURI, LocalTag: inbound.server.LocalTag,
		RemoteURI: gateway, CallID: "sms-report-" + rand.Text(), CSeq: 1,
		UserAgent:         inbound.server.UserAgent,
		AccessNetworkInfo: registration.Profile.AccessNetworkInfo,
		VisitedNetworkID:  registration.Profile.VisitedNetworkID,
	}, response.Headers["Content-Type"], response.Body)
	if err != nil {
		return nil, err
	}
	report.Headers["In-Reply-To"] = callID
	return &report, nil
}

func (inbound *mobileInboundHandler) Close(ctx context.Context) error {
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
	onEvent    func(Event)
}

func (n *incomingCallNotifier) RoundTripInvite(ctx context.Context, request voiceclient.SIPRequestMessage, onProvisional voiceclient.ProvisionalResponseHandler) (voiceclient.SIPResponse, error) {
	notified := false
	wrappedProvisional := func(pCtx context.Context, req voiceclient.SIPRequestMessage, resp voiceclient.SIPResponse) error {
		if !notified && resp.StatusCode == 180 && n.onEvent != nil {
			notified = true
			if info, ok := n.controller.Pending(); ok {
				n.onEvent(Event{
					Kind:       EventIncomingCall,
					CallID:     info.CallID,
					Caller:     info.Caller,
					Callee:     info.Callee,
					ObservedAt: info.ReceivedAt,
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
	if err == nil && resp.StatusCode == 200 && (method == "CANCEL" || method == "BYE") && n.onEvent != nil {
		n.onEvent(Event{
			Kind:       EventCallEnded,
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

func responseNetworkHeaders(profile voiceclient.IMSProfile) map[string]string {
	headers := make(map[string]string, 2)
	if access := strings.TrimSpace(profile.AccessNetworkInfo); access != "" {
		headers["P-Access-Network-Info"] = access
	}
	if visited := voiceclient.FormatVisitedNetworkIDHeader(profile.VisitedNetworkID); visited != "" {
		headers["P-Visited-Network-ID"] = visited
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

func isSMSReport(request voiceclient.SIPIncomingRequest, response voicehost.IMSInboundWireResponse) bool {
	if !strings.EqualFold(request.Method, "MESSAGE") || len(response.Body) == 0 {
		return false
	}
	for name, value := range response.Headers {
		if strings.EqualFold(name, "Content-Type") {
			kind, _, _ := strings.Cut(value, ";")
			return strings.EqualFold(strings.TrimSpace(kind), messaging.IMS3GPPSMSContentType) || strings.EqualFold(strings.TrimSpace(kind), "message/cpim")
		}
	}
	return false
}

func withoutSMSReport(response voicehost.IMSInboundWireResponse) voicehost.IMSInboundWireResponse {
	response.Body = nil
	response.Headers = maps.Clone(response.Headers)
	for name := range response.Headers {
		if strings.EqualFold(name, "Content-Type") || strings.EqualFold(name, "Content-Length") {
			delete(response.Headers, name)
		}
	}
	return response
}

func incomingSMSIdentity(incoming *messaging.IncomingSMS) (string, error) {
	identity, err := json.Marshal(struct {
		Sender, Recipient, Content, Timestamp string
		ProtocolID, DataCodingScheme          byte
		UserDataHeader                        bool
		Header                                []byte
	}{
		incoming.Sender, incoming.Recipient, incoming.Content, incoming.Timestamp.UTC().Format(time.RFC3339Nano),
		incoming.ProtocolID, incoming.DataCodingScheme, incoming.UserDataHeader, incoming.UserDataHeaderInfo.Raw,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ims-sms-v1:%x", sha256.Sum256(identity)), nil
}

var (
	_ messaging.DeliveryStore                  = (*mobileMessageTracker)(nil)
	_ voiceclient.SIPIncomingRequestHandler    = (*mobileInboundHandler)(nil)
	_ voiceclient.SIPStreamingIncomingRequestHandler = (*mobileInboundHandler)(nil)
)
