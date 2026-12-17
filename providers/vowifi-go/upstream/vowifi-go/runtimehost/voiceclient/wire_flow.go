package voiceclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrSIPFlowClosed = errors.New("SIP flow is closed")
var ErrSIPFinalResponseTimeout = errors.New("SIP final response timeout")
var ErrSIPReliableProvisionalFailed = errors.New("SIP reliable provisional acknowledgement failed")

type sipFinalResponseTimeoutError struct {
	Method string
	Err    error
}

func (e sipFinalResponseTimeoutError) Error() string {
	method := strings.ToUpper(strings.TrimSpace(e.Method))
	if method == "" {
		method = "SIP"
	}
	if e.Err == nil {
		return method + " final response timeout"
	}
	return method + " final response timeout: " + e.Err.Error()
}

func (e sipFinalResponseTimeoutError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrSIPFinalResponseTimeout}
	}
	return []error{ErrSIPFinalResponseTimeout, e.Err}
}

type WireSIPFlow struct {
	Network               string
	ServerAddr            string
	LocalAddr             string
	Resolver              SIPServerResolver
	Timeout               time.Duration
	RetransmitInterval    time.Duration
	MaxRetransmitInterval time.Duration
	MaxRetransmits        int
	FinalResponseDrain    time.Duration
	TLSConfig             *tls.Config
	DialContext           DialContextFunc
	DialContextLocal      DialContextLocalFunc
	ListenContext         func(context.Context, string, string) (net.Listener, error)
	ListenPacketContext   func(context.Context, string, string) (net.PacketConn, error)
	AllowTCPUDPFallback   bool
	SecurityInstaller     SecurityPlanRequestInstaller
	IncomingHandler       SIPIncomingRequestHandler

	mu                      sync.Mutex
	writeMu                 sync.Mutex
	conn                    net.Conn
	connContext             context.Context
	connCancel              context.CancelFunc
	reader                  *bufio.Reader
	network                 string
	lastAttemptedNetwork    string
	fallbackNetwork         string
	target                  string
	targets                 []string
	targetIndex             int
	security                *wireSIPSecurityBase
	closed                  bool
	incomingListener        net.Listener
	incomingUDP             net.PacketConn
	incomingConns           map[net.Conn]struct{}
	incomingAddress         string
	incomingRemotePort      string
	lastSentInvite          SIPRequestMessage
	inviteConnPendingCancel bool
}

type wireSIPSecurityBase struct {
	localAddr   string
	serverAddr  string
	target      string
	targets     []string
	targetIndex int
}

var _ SIPRegisterTransport = (*WireSIPFlow)(nil)
var _ SIPRequestTransport = (*WireSIPFlow)(nil)
var _ SIPInviteTransport = (*WireSIPFlow)(nil)
var _ SIPCancelInviteTransport = (*WireSIPFlow)(nil)
var _ SecurityAssociationTransport = (*WireSIPFlow)(nil)
var _ SecurityAssociationOwner = (*WireSIPFlow)(nil)
var _ SecurityContactPreparer = (*WireSIPFlow)(nil)

type SIPIncomingResponse struct {
	StatusCode int
	Reason     string
	Headers    map[string]string
	Body       []byte
	NoResponse bool
}

type SIPIncomingRequestHandler interface {
	HandleSIPIncoming(context.Context, SIPIncomingRequest) []SIPIncomingResponse
}

// SIPStreamingIncomingRequestHandler allows a long-lived inbound transaction
// to emit provisional responses while the registered flow continues reading
// CANCEL, ACK, BYE, and other requests from the same connection.
type SIPStreamingIncomingRequestHandler interface {
	HandleSIPIncomingStreaming(context.Context, SIPIncomingRequest, func(SIPIncomingResponse) error) error
}

type SIPIncomingRequestHandlerFunc func(context.Context, SIPIncomingRequest) []SIPIncomingResponse

func (handler SIPIncomingRequestHandlerFunc) HandleSIPIncoming(ctx context.Context, request SIPIncomingRequest) []SIPIncomingResponse {
	return handler(ctx, request)
}

func (f *WireSIPFlow) OwnsSecurityAssociation() bool {
	return f != nil && f.SecurityInstaller != nil
}

func (f *WireSIPFlow) PrepareSecurityContact(_ context.Context, request IMSSecurityAssociationInstallRequest, contactURI string) (string, error) {
	if f == nil {
		return "", errors.New("nil SIP flow")
	}
	return replaceSIPURIEndpointPort(contactURI, request.ClientAgreement.PortServer)
}

// ServeIncoming services requests delivered on the same long-lived protected
// socket as REGISTER, voice, and messaging transactions. Security-Agree still
// advertises the UE protected server port in Contact; the established flow does
// not require a second listener for requests arriving on this connection.
func (f *WireSIPFlow) ServeIncoming(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if f == nil {
		return errors.New("nil SIP flow")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			return ErrSIPFlowClosed
		}
		if f.conn == nil || f.IncomingHandler == nil {
			f.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
			continue
		}
		err := f.serveIncomingOnceLocked(ctx, 50*time.Millisecond)
		if err != nil && !isSIPTimeout(err) {
			f.closeConnLocked()
		}
		f.mu.Unlock()
		if err != nil && !isSIPTimeout(err) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// The registration maintenance owner may reconnect this same flow.
			// A socket read failure must not permanently kill inbound messaging or
			// start a second process-level recovery loop here.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

func (f *WireSIPFlow) RoundTripRegister(ctx context.Context, msg RegisterMessage) (RegisterResponse, error) {
	return f.roundTrip(ctx, SIPRequestMessage{
		Method:  "REGISTER",
		URI:     msg.URI,
		Headers: cloneStringMap(msg.Headers),
		Body:    append([]byte(nil), msg.Body...),
	}, nil, nil, sipRegisterTargetFailoverStatus)
}

func (f *WireSIPFlow) RoundTripRequest(ctx context.Context, msg SIPRequestMessage) (SIPResponse, error) {
	return f.roundTrip(ctx, msg, nil, nil, sipDialogTargetFailoverStatus)
}

func (f *WireSIPFlow) RoundTripInvite(ctx context.Context, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler) (SIPResponse, error) {
	return f.roundTrip(ctx, msg, onProvisional, nil, sipDialogTargetFailoverStatus)
}

func (f *WireSIPFlow) RoundTripInviteWithProvisionalRequest(ctx context.Context, msg SIPRequestMessage, onProvisional ProvisionalRequestHandler) (SIPResponse, error) {
	return f.roundTrip(ctx, msg, nil, onProvisional, sipDialogTargetFailoverStatus)
}

func (f *WireSIPFlow) WriteRequest(ctx context.Context, msg SIPRequestMessage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if f == nil {
		return errors.New("nil SIP flow")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inviteConnPendingCancel {
		f.inviteConnPendingCancel = false
		_ = f.closeConnLocked()
	}
	attempts := 0
	isInvite := strings.EqualFold(strings.TrimSpace(msg.Method), "INVITE")
	inviteDispatched := false
	shouldRetry := func(err error) bool {
		if isInvite && inviteDispatched {
			return false
		}
		if ctx.Err() != nil || errors.Is(err, ErrSIPFinalResponseTimeout) || errors.Is(err, ErrSIPReliableProvisionalFailed) || !isSIPRetryableTransportError(err) {
			return false
		}
		attempts++
		if attempts < f.targetCountLocked() {
			return f.advanceTargetLocked()
		}
		if f.trySwitchToUDPTimeoutFallbackLocked(err) {
			attempts = 0
			return true
		}
		return false
	}
	for {
		conn, network, timeout, err := f.ensureConnLocked(ctx, msg)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !shouldRetry(err) {
				return err
			}
			continue
		}
		if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
			f.closeConnLocked()
			if !shouldRetry(err) {
				return err
			}
			continue
		}
		attempt := cloneSIPRequestMessage(msg)
		ensureSIPRequestVia(&attempt, transportName(network), conn.LocalAddr())
		if strings.EqualFold(strings.TrimSpace(attempt.Method), "INVITE") {
			f.lastSentInvite = cloneSIPRequestMessage(attempt)
		}
		wire, err := buildSIPRequestWire(attempt, transportName(network), conn.LocalAddr())
		if err != nil {
			return err
		}
		if isInvite {
			inviteDispatched = true
		}
		if err := f.writeConn(conn, timeout, wire); err != nil {
			f.closeConnLocked()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !shouldRetry(err) {
				return err
			}
			continue
		}
		return nil
	}
}

func (f *WireSIPFlow) SendCRLFKeepalive(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if f == nil {
		return errors.New("nil SIP flow")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inviteConnPendingCancel = false
	if f.closed {
		return ErrSIPFlowClosed
	}
	conn := f.conn
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if conn == nil {
		target := strings.TrimSpace(f.ServerAddr)
		if target == "" && len(f.targets) > 0 && f.targetIndex >= 0 && f.targetIndex < len(f.targets) {
			target = f.targets[f.targetIndex]
		}
		if target == "" {
			return errors.New("SIP flow has no connected remote for keepalive")
		}
		var err error
		conn, _, timeout, err = f.ensureConnLocked(ctx, SIPRequestMessage{URI: "sip:" + target})
		if err != nil {
			return err
		}
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		f.closeConnLocked()
		return err
	}
	if err := f.writeConn(conn, timeout, []byte("\r\n\r\n")); err != nil {
		f.closeConnLocked()
		return err
	}
	return nil
}

func (f *WireSIPFlow) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return f.closeConnLocked()
}

func (f *WireSIPFlow) Reset() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inviteConnPendingCancel = false
	if f.closed {
		return ErrSIPFlowClosed
	}
	err := f.closeConnLocked()
	f.targets = nil
	f.targetIndex = 0
	f.fallbackNetwork = ""
	return err
}

func (f *WireSIPFlow) ResetToNextTarget() (bool, error) {
	if f == nil {
		return false, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inviteConnPendingCancel = false
	if f.closed {
		return false, ErrSIPFlowClosed
	}
	err := f.closeConnLocked()
	f.fallbackNetwork = ""
	if resetErr := f.resetSecurityAssociationLocked(); resetErr != nil {
		return false, errors.Join(err, resetErr)
	}
	if strings.TrimSpace(f.ServerAddr) != "" {
		return false, err
	}
	if len(f.targets) <= 1 {
		f.targets = nil
		f.targetIndex = 0
		return false, err
	}
	old := f.targetIndex
	switched := f.advanceTargetLocked() && f.targetIndex != old
	return switched, err
}

func (f *WireSIPFlow) UseSecurityAssociation(ctx context.Context, req IMSSecurityAssociationInstallRequest) error {
	if f == nil {
		return errors.New("nil SIP flow")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inviteConnPendingCancel = false
	if f.closed {
		return ErrSIPFlowClosed
	}
	if f.conn != nil {
		if host, _, ok := splitIMSSecurityEndpointAddr(f.conn.LocalAddr().String()); ok && strings.TrimSpace(host) != "" {
			req.LocalEndpoint.Address = host
		}
		if host, _, ok := splitIMSSecurityEndpointAddr(f.conn.RemoteAddr().String()); ok && strings.TrimSpace(host) != "" {
			req.RemoteEndpoint.Address = host
		}
	} else if host, _, ok := splitIMSSecurityEndpointAddr(f.target); ok && strings.TrimSpace(host) != "" {
		req.RemoteEndpoint.Address = host
	}
	if f.SecurityInstaller != nil {
		if err := f.SecurityInstaller.InstallSecurityPlanRequest(ctx, req); err != nil {
			return err
		}
	}
	if f.security == nil {
		f.security = &wireSIPSecurityBase{
			localAddr: f.LocalAddr, serverAddr: f.ServerAddr, target: f.target,
			targets: append([]string(nil), f.targets...), targetIndex: f.targetIndex,
		}
	}
	localAddr, err := sipSecurityAssociationAddr(f.LocalAddr, req.LocalEndpoint, true)
	if err != nil {
		return err
	}
	currentTarget := firstNonEmpty(f.target, f.ServerAddr)
	remoteEndpoint := req.RemoteEndpoint
	if host, _, ok := splitIMSSecurityEndpointAddr(currentTarget); ok && strings.TrimSpace(host) != "" {
		remoteEndpoint.Address = host
	}
	remoteAddr, err := sipSecurityAssociationAddr(currentTarget, remoteEndpoint, false)
	if err != nil {
		return err
	}
	if localAddr != "" {
		f.LocalAddr = localAddr
	}
	if remoteAddr != "" {
		f.ServerAddr = remoteAddr
		f.targets = []string{remoteAddr}
		f.targetIndex = 0
	}
	if req.ClientAgreement.PortServer > 0 {
		f.incomingAddress = net.JoinHostPort(req.LocalEndpoint.Address, strconv.Itoa(req.ClientAgreement.PortServer))
	}
	if req.Agreement.PortClient > 0 {
		f.incomingRemotePort = strconv.Itoa(req.Agreement.PortClient)
	}
	return f.closeConnLocked()
}

func (f *WireSIPFlow) resetSecurityAssociationLocked() error {
	if f.security == nil {
		return nil
	}
	resetter, ok := f.SecurityInstaller.(SecurityAssociationResetter)
	if !ok {
		return errors.New("SIP security installer cannot reset an association")
	}
	if err := resetter.ResetSecurityAssociation(); err != nil {
		return err
	}
	base := f.security
	f.incomingAddress, f.incomingRemotePort = "", ""
	f.LocalAddr, f.ServerAddr, f.target = base.localAddr, base.serverAddr, base.target
	f.targets, f.targetIndex = append([]string(nil), base.targets...), base.targetIndex
	f.security = nil
	return nil
}

func sipSecurityAssociationAddr(current string, endpoint IMSSecurityAssociationEndpoint, allowWildcardHost bool) (string, error) {
	host := strings.TrimSpace(endpoint.Address)
	port := endpoint.Port
	if strings.TrimSpace(current) != "" {
		currentHost, currentPort, ok := splitIMSSecurityEndpointAddr(current)
		if ok {
			if host == "" {
				host = strings.TrimSpace(currentHost)
			}
			if port <= 0 {
				port = parseSecurityPort(currentPort)
			}
		}
	}
	if port <= 0 {
		return "", nil
	}
	if port > 65535 {
		return "", errors.New("security association endpoint port out of range")
	}
	if host == "" && !allowWildcardHost {
		return "", nil
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func (f *WireSIPFlow) roundTrip(ctx context.Context, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler, onProvisionalRequest ProvisionalRequestHandler, retryStatus func(int) bool) (SIPResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if f == nil {
		return SIPResponse{}, errors.New("nil SIP flow")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inviteConnPendingCancel {
		f.inviteConnPendingCancel = false
		_ = f.closeConnLocked()
	}
	attempts := 0
	redirects := 0
	noPostWriteRetry := strings.EqualFold(strings.TrimSpace(msg.Method), "INVITE") || noPostWriteFailover(ctx)
	writeDispatched := false
	shouldRetry := func(err error) bool {
		if noPostWriteRetry && writeDispatched {
			return false
		}
		if ctx.Err() != nil || errors.Is(err, ErrSIPFinalResponseTimeout) || errors.Is(err, ErrSIPReliableProvisionalFailed) || !isSIPRetryableTransportError(err) {
			return false
		}
		attempts++
		if attempts < f.targetCountLocked() {
			return f.advanceTargetLocked()
		}
		if f.trySwitchToUDPTimeoutFallbackLocked(err) {
			attempts = 0
			return true
		}
		return false
	}
	shouldRetryResponse := func(resp SIPResponse) bool {
		if noPostWriteRetry && writeDispatched {
			return false
		}
		if ctx.Err() != nil || retryStatus == nil || !retryStatus(resp.StatusCode) {
			return false
		}
		attempts++
		if attempts >= f.targetCountLocked() {
			return false
		}
		f.closeConnLocked()
		return f.advanceTargetLocked()
	}
	shouldRedirectResponse := func(resp SIPResponse) bool {
		if ctx.Err() != nil || redirects >= maxSIPRedirectTargets || !sipRedirectStatus(resp.StatusCode) ||
			strings.EqualFold(strings.TrimSpace(msg.Method), "INVITE") {
			return false
		}
		if !f.redirectToResponseTargetsLocked(resp) {
			return false
		}
		redirects++
		f.closeConnLocked()
		return true
	}
	for {
		conn, network, timeout, err := f.ensureConnLocked(ctx, msg)
		if err != nil {
			if ctx.Err() != nil {
				return SIPResponse{}, WrapSIPConfirmedNotDispatched(ctx.Err())
			}
			if !shouldRetry(err) {
				return SIPResponse{}, WrapSIPConfirmedNotDispatched(err)
			}
			continue
		}
		if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
			f.closeConnLocked()
			if !shouldRetry(err) {
				return SIPResponse{}, WrapSIPConfirmedNotDispatched(err)
			}
			continue
		}
		attempt := cloneSIPRequestMessage(msg)
		ensureSIPRequestVia(&attempt, transportName(network), conn.LocalAddr())
		if strings.EqualFold(strings.TrimSpace(attempt.Method), "INVITE") {
			f.lastSentInvite = cloneSIPRequestMessage(attempt)
		}
		wire, err := buildSIPRequestWire(attempt, transportName(network), conn.LocalAddr())
		if err != nil {
			return SIPResponse{}, WrapSIPConfirmedNotDispatched(err)
		}
		if noPostWriteRetry {
			writeDispatched = true
		}
		if err := f.writeConn(conn, timeout, wire); err != nil {
			f.closeConnLocked()
			if ctx.Err() != nil {
				return SIPResponse{}, WrapSIPPossiblyDispatched(ctx.Err())
			}
			if !shouldRetry(err) {
				return SIPResponse{}, WrapSIPPossiblyDispatched(err)
			}
			continue
		}
		readInterruptDone := make(chan struct{})
		stopReadInterrupt := context.AfterFunc(ctx, func() {
			defer close(readInterruptDone)
			_ = conn.SetReadDeadline(time.Now())
		})
		stopAndJoinReadInterrupt := func() {
			if !stopReadInterrupt() {
				<-readInterruptDone
			}
		}
		if isSIPStreamNetwork(network) {
			resp, partial, err := f.readFinalSIPFlowResponseLocked(ctx, conn, f.reader, timeout, attempt, onProvisional, onProvisionalRequest)
			stopAndJoinReadInterrupt()
			if err != nil {
				keepForCancel := strings.EqualFold(strings.TrimSpace(msg.Method), "INVITE") &&
					!partial && (ctx.Err() != nil || errors.Is(err, ErrSIPFinalResponseTimeout))
				if keepForCancel {
					_ = conn.SetDeadline(time.Time{})
					f.inviteConnPendingCancel = true
				} else {
					f.closeConnLocked()
				}
				if ctx.Err() != nil {
					return SIPResponse{}, WrapSIPPossiblyDispatched(ctx.Err())
				}
				if !shouldRetry(err) {
					return SIPResponse{}, WrapSIPPossiblyDispatched(err)
				}
				continue
			}
			if shouldRedirectResponse(resp) {
				continue
			}
			if shouldRetryResponse(resp) {
				continue
			}
			return resp, nil
		}
		resp, err := f.readUDPResponseLocked(ctx, conn, timeout, wire, attempt, onProvisional, onProvisionalRequest)
		stopAndJoinReadInterrupt()
		if err != nil {
			keepForCancel := strings.EqualFold(strings.TrimSpace(msg.Method), "INVITE") &&
				(ctx.Err() != nil || errors.Is(err, ErrSIPFinalResponseTimeout))
			if keepForCancel {
				_ = conn.SetDeadline(time.Time{})
				f.inviteConnPendingCancel = true
			} else {
				f.closeConnLocked()
			}
			if ctx.Err() != nil {
				return SIPResponse{}, WrapSIPPossiblyDispatched(ctx.Err())
			}
			if !shouldRetry(err) {
				return SIPResponse{}, WrapSIPPossiblyDispatched(err)
			}
			continue
		}
		if shouldRedirectResponse(resp) {
			continue
		}
		if shouldRetryResponse(resp) {
			continue
		}
		return resp, nil
	}
}

func (f *WireSIPFlow) readUDPResponseLocked(ctx context.Context, conn net.Conn, timeout time.Duration, wire []byte, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler, onProvisionalRequest ProvisionalRequestHandler) (SIPResponse, error) {
	buf := make([]byte, 65535)
	timerConfig := sipFlowTransactionTimerConfig(msg.Method, timeout, f.RetransmitInterval, f.MaxRetransmitInterval)
	interval := timerConfig.T1
	deadline := time.Now().Add(timeout)
	retransmits := 0
	state := InitialSIPClientTransactionState(msg.Method)
	retransmitExhausted := false
	for {
		readInterval := interval
		if retransmitExhausted || !sipClientTransactionRetransmitTimerActive(msg.Method, state) {
			readInterval = time.Until(deadline)
		}
		if err := conn.SetReadDeadline(nextSIPReadDeadline(deadline, readInterval)); err != nil {
			return SIPResponse{}, err
		}
		n, err := conn.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return SIPResponse{}, ctx.Err()
			}
			if !isSIPTimeout(err) || !time.Now().Before(deadline) {
				if state == SIPClientTransactionStateProceeding && isSIPTimeout(err) {
					return SIPResponse{}, sipFinalResponseTimeoutError{Method: msg.Method, Err: err}
				}
				return SIPResponse{}, err
			}
			step := AdvanceSIPClientTransaction(SIPClientTransactionInput{
				Method:                   msg.Method,
				State:                    state,
				Event:                    SIPClientTransactionEventRetransmitTimer,
				LastRetransmitInterval:   interval,
				TimerConfig:              timerConfig,
				MaxRetransmits:           f.MaxRetransmits,
				CompletedRetransmissions: retransmits,
			})
			state = step.NextState
			if !retransmitExhausted && step.RetransmitRequest {
				if writeErr := f.writeConn(conn, timeout, wire); writeErr != nil {
					return SIPResponse{}, writeErr
				}
				retransmits++
				interval = step.NextRetransmitInterval
				continue
			}
			if !sipClientTransactionRetransmitTimerActive(msg.Method, state) || !shouldSIPRetransmit(retransmits, f.MaxRetransmits) {
				retransmitExhausted = true
				continue
			}
			return SIPResponse{}, err
		}
		if !isSIPResponseWire(buf[:n]) {
			if _, err := f.handleIncomingWireLocked(ctx, conn, buf[:n]); err != nil {
				return SIPResponse{}, err
			}
			continue
		}
		resp, err := ParseSIPResponse(buf[:n])
		if err != nil {
			return SIPResponse{}, err
		}
		if !sipResponseMatchesRequest(resp, msg) {
			continue
		}
		step := AdvanceSIPClientTransaction(SIPClientTransactionInput{
			Method:      msg.Method,
			State:       state,
			Event:       SIPClientTransactionEventResponse,
			Response:    resp,
			TimerConfig: timerConfig,
		})
		state = step.NextState
		if step.Final && step.DeliverResponse {
			f.drainSIPUDPFinalResponsesLocked(ctx, conn, msg, sipFinalResponseDrainDuration(msg.Method, f.FinalResponseDrain))
			return resp, nil
		}
		if step.Provisional && step.DeliverResponse && onProvisional != nil && shouldReportSIPProvisionalResponse(msg.Method) {
			if err := onProvisional(ctx, msg, resp); err != nil {
				return SIPResponse{}, err
			}
		}
		if step.Provisional && step.DeliverResponse && onProvisionalRequest != nil && shouldReportSIPProvisionalResponse(msg.Method) {
			related, ok, err := onProvisionalRequest(ctx, msg, resp)
			if err != nil {
				return SIPResponse{}, err
			}
			if ok {
				final, found, err := f.roundTripRelatedUDPRequestLocked(ctx, conn, timeout, msg, related)
				if err != nil {
					return SIPResponse{}, err
				}
				if found {
					return final, nil
				}
			}
		}
	}
}

func (f *WireSIPFlow) readFinalSIPFlowResponseLocked(ctx context.Context, conn net.Conn, reader *bufio.Reader, timeout time.Duration, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler, onProvisionalRequest ProvisionalRequestHandler) (SIPResponse, bool, error) {
	gotResponse := false
	for {
		raw, partial, err := readSIPStreamMessageBoundary(reader)
		if err != nil {
			if gotResponse && isSIPTimeout(err) {
				return SIPResponse{}, partial, sipFinalResponseTimeoutError{Method: msg.Method, Err: err}
			}
			return SIPResponse{}, partial, err
		}
		if !isSIPResponseWire(raw) {
			if _, err := f.handleIncomingWireLocked(ctx, conn, raw); err != nil {
				return SIPResponse{}, true, err
			}
			continue
		}
		resp, err := ParseSIPResponse(raw)
		if err != nil {
			return SIPResponse{}, true, err
		}
		if !sipResponseMatchesRequest(resp, msg) {
			continue
		}
		if !isSIPProvisionalResponse(resp.StatusCode) {
			return resp, false, nil
		}
		if onProvisional != nil && shouldReportSIPProvisionalResponse(msg.Method) {
			if err := onProvisional(ctx, msg, resp); err != nil {
				return SIPResponse{}, false, err
			}
		}
		if onProvisionalRequest != nil && shouldReportSIPProvisionalResponse(msg.Method) {
			related, ok, err := onProvisionalRequest(ctx, msg, resp)
			if err != nil {
				return SIPResponse{}, false, err
			}
			if ok {
				final, found, err := f.roundTripRelatedStreamRequestLocked(ctx, conn, reader, timeout, msg, related)
				if err != nil {
					return SIPResponse{}, true, err
				}
				if found {
					return final, false, nil
				}
			}
		}
		gotResponse = true
	}
}

// CancelInvite transmits CANCEL on the signaling flow using the exact Via
// header of the original INVITE and awaits both the CANCEL final response and
// the original INVITE transaction's final response (such as 487 Request
// Terminated or a racing 200 OK) until ctx expires.
func (f *WireSIPFlow) CancelInvite(ctx context.Context, invite, cancelMsg SIPRequestMessage) (SIPResponse, SIPResponse, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if f == nil {
		return SIPResponse{}, SIPResponse{}, false, errors.New("nil SIP flow")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inviteConnPendingCancel = false
	if f.closed {
		return SIPResponse{}, SIPResponse{}, false, ErrSIPFlowClosed
	}

	inviteRef := cloneSIPRequestMessage(invite)
	if strings.TrimSpace(inviteRef.Headers["Via"]) == "" &&
		strings.EqualFold(strings.TrimSpace(f.lastSentInvite.Method), "INVITE") &&
		strings.TrimSpace(f.lastSentInvite.Headers["Call-ID"]) == strings.TrimSpace(inviteRef.Headers["Call-ID"]) &&
		strings.TrimSpace(f.lastSentInvite.Headers["CSeq"]) == strings.TrimSpace(inviteRef.Headers["CSeq"]) {
		inviteRef = cloneSIPRequestMessage(f.lastSentInvite)
	}

	conn, network, timeout, err := f.ensureConnLocked(ctx, cancelMsg)
	if err != nil {
		return SIPResponse{}, SIPResponse{}, false, err
	}
	cancelAttempt := cloneSIPRequestMessage(cancelMsg)
	if via := strings.TrimSpace(inviteRef.Headers["Via"]); via != "" {
		if cancelAttempt.Headers == nil {
			cancelAttempt.Headers = make(map[string]string)
		}
		cancelAttempt.Headers["Via"] = via
	}
	ensureSIPRequestVia(&cancelAttempt, transportName(network), conn.LocalAddr())
	if strings.TrimSpace(inviteRef.Headers["Via"]) == "" {
		if inviteRef.Headers == nil {
			inviteRef.Headers = make(map[string]string)
		}
		inviteRef.Headers["Via"] = cancelAttempt.Headers["Via"]
	}

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		f.closeConnLocked()
		return SIPResponse{}, SIPResponse{}, false, err
	}
	wire, err := buildSIPRequestWire(cancelAttempt, transportName(network), conn.LocalAddr())
	if err != nil {
		return SIPResponse{}, SIPResponse{}, false, err
	}
	if err := f.writeConn(conn, time.Until(deadline), wire); err != nil {
		f.closeConnLocked()
		return SIPResponse{}, SIPResponse{}, false, err
	}

	readInterruptDone := make(chan struct{})
	stopReadInterrupt := context.AfterFunc(ctx, func() {
		defer close(readInterruptDone)
		_ = conn.SetReadDeadline(time.Now())
	})
	defer func() {
		if !stopReadInterrupt() {
			<-readInterruptDone
		}
		_ = conn.SetDeadline(time.Time{})
	}()

	var cancelResp, inviteFinal SIPResponse
	var hasCancelResp, hasInviteFinal bool

	if isSIPStreamNetwork(network) {
		for !(hasCancelResp && hasInviteFinal) {
			if !time.Now().Before(deadline) {
				if hasInviteFinal {
					return cancelResp, inviteFinal, true, nil
				}
				return cancelResp, SIPResponse{}, false, context.DeadlineExceeded
			}
			_ = conn.SetReadDeadline(deadline)
			raw, partial, readErr := readSIPStreamMessageBoundary(f.reader)
			if readErr != nil {
				if partial || (!isSIPTimeout(readErr) && ctx.Err() == nil) {
					f.closeConnLocked()
				}
				if hasInviteFinal {
					return cancelResp, inviteFinal, true, nil
				}
				if ctx.Err() != nil {
					return cancelResp, SIPResponse{}, false, ctx.Err()
				}
				return cancelResp, SIPResponse{}, false, readErr
			}
			if !isSIPResponseWire(raw) {
				if _, handleErr := f.handleIncomingWireLocked(ctx, conn, raw); handleErr != nil {
					f.closeConnLocked()
					return cancelResp, inviteFinal, hasInviteFinal, handleErr
				}
				continue
			}
			resp, parseErr := ParseSIPResponse(raw)
			if parseErr != nil {
				f.closeConnLocked()
				return cancelResp, inviteFinal, hasInviteFinal, parseErr
			}
			if sipResponseMatchesRequest(resp, cancelAttempt) && !isSIPProvisionalResponse(resp.StatusCode) {
				cancelResp = resp
				hasCancelResp = true
				continue
			}
			if sipResponseMatchesRequest(resp, inviteRef) && !isSIPProvisionalResponse(resp.StatusCode) {
				inviteFinal = resp
				hasInviteFinal = true
				continue
			}
		}
		return cancelResp, inviteFinal, hasInviteFinal, nil
	}

	buf := make([]byte, 65535)
	interval := sipRetransmitInterval(cancelAttempt.Method, timeout, f.RetransmitInterval)
	maxInterval := sipMaxRetransmitInterval(cancelAttempt.Method, timeout, f.MaxRetransmitInterval)
	retransmits := 0
	for !(hasCancelResp && hasInviteFinal) {
		if !time.Now().Before(deadline) {
			if hasInviteFinal {
				return cancelResp, inviteFinal, true, nil
			}
			return cancelResp, SIPResponse{}, false, context.DeadlineExceeded
		}
		readInterval := time.Until(deadline)
		if !hasCancelResp && shouldSIPRetransmit(retransmits, f.MaxRetransmits) && interval < readInterval {
			readInterval = interval
		}
		if err := conn.SetReadDeadline(nextSIPReadDeadline(deadline, readInterval)); err != nil {
			f.closeConnLocked()
			return cancelResp, inviteFinal, hasInviteFinal, err
		}
		n, readErr := conn.Read(buf)
		if readErr != nil {
			if hasInviteFinal {
				return cancelResp, inviteFinal, true, nil
			}
			if ctx.Err() != nil {
				return cancelResp, SIPResponse{}, false, ctx.Err()
			}
			if isSIPTimeout(readErr) && time.Now().Before(deadline) {
				if !hasCancelResp && shouldSIPRetransmit(retransmits, f.MaxRetransmits) {
					if writeErr := f.writeConn(conn, time.Until(deadline), wire); writeErr != nil {
						f.closeConnLocked()
						return cancelResp, SIPResponse{}, false, writeErr
					}
					retransmits++
					interval = nextSIPRetransmitInterval(interval, maxInterval)
				}
				continue
			}
			f.closeConnLocked()
			return cancelResp, SIPResponse{}, false, readErr
		}
		raw := buf[:n]
		if !isSIPResponseWire(raw) {
			if _, handleErr := f.handleIncomingWireLocked(ctx, conn, raw); handleErr != nil {
				return cancelResp, inviteFinal, hasInviteFinal, handleErr
			}
			continue
		}
		resp, parseErr := ParseSIPResponse(raw)
		if parseErr != nil {
			return cancelResp, inviteFinal, hasInviteFinal, parseErr
		}
		if sipResponseMatchesRequest(resp, cancelAttempt) && !isSIPProvisionalResponse(resp.StatusCode) {
			cancelResp = resp
			hasCancelResp = true
			continue
		}
		if sipResponseMatchesRequest(resp, inviteRef) && !isSIPProvisionalResponse(resp.StatusCode) {
			inviteFinal = resp
			hasInviteFinal = true
			continue
		}
	}
	return cancelResp, inviteFinal, hasInviteFinal, nil
}

func (f *WireSIPFlow) roundTripRelatedStreamRequestLocked(ctx context.Context, conn net.Conn, reader *bufio.Reader, timeout time.Duration, parent, related SIPRequestMessage) (SIPResponse, bool, error) {
	related = cloneSIPRequestMessage(related)
	ensureSIPRequestVia(&related, transportName(f.network), conn.LocalAddr())
	wire, err := buildSIPRequestWire(related, transportName(f.network), conn.LocalAddr())
	if err != nil {
		return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
	}
	if err := f.writeConn(conn, timeout, wire); err != nil {
		return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
	}
	var parentFinal *SIPResponse
	for {
		raw, err := readSIPStreamMessage(reader)
		if err != nil {
			if parentFinal != nil {
				return *parentFinal, true, nil
			}
			return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
		}
		if !isSIPResponseWire(raw) {
			if _, err := f.handleIncomingWireLocked(ctx, conn, raw); err != nil {
				return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
			}
			continue
		}
		response, err := ParseSIPResponse(raw)
		if err != nil {
			return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
		}
		if sipResponseMatchesRequest(response, related) {
			if isSIPProvisionalResponse(response.StatusCode) {
				continue
			}
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, errors.New("provisional acknowledgement rejected"))
			}
			if parentFinal != nil {
				return *parentFinal, true, nil
			}
			return SIPResponse{}, false, nil
		}
		if sipResponseMatchesRequest(response, parent) && !isSIPProvisionalResponse(response.StatusCode) {
			copy := response
			parentFinal = &copy
		}
	}
}

func (f *WireSIPFlow) roundTripRelatedUDPRequestLocked(ctx context.Context, conn net.Conn, timeout time.Duration, parent, related SIPRequestMessage) (SIPResponse, bool, error) {
	related = cloneSIPRequestMessage(related)
	ensureSIPRequestVia(&related, transportName(f.network), conn.LocalAddr())
	wire, err := buildSIPRequestWire(related, transportName(f.network), conn.LocalAddr())
	if err != nil {
		return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
	}
	if err := f.writeConn(conn, timeout, wire); err != nil {
		return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
	}
	deadline := time.Now().Add(timeout)
	interval := sipRetransmitInterval(related.Method, timeout, f.RetransmitInterval)
	maxInterval := sipMaxRetransmitInterval(related.Method, timeout, f.MaxRetransmitInterval)
	retransmits := 0
	buffer := make([]byte, 65535)
	var parentFinal *SIPResponse
	for {
		if err := conn.SetReadDeadline(nextSIPReadDeadline(deadline, interval)); err != nil {
			return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
		}
		count, err := conn.Read(buffer)
		if err != nil {
			if parentFinal != nil {
				return *parentFinal, true, nil
			}
			if ctx.Err() != nil {
				return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, ctx.Err())
			}
			if !isSIPTimeout(err) || !time.Now().Before(deadline) || !shouldSIPRetransmit(retransmits, f.MaxRetransmits) {
				return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
			}
			if err := f.writeConn(conn, timeout, wire); err != nil {
				return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
			}
			retransmits++
			interval = nextSIPRetransmitInterval(interval, maxInterval)
			continue
		}
		raw := buffer[:count]
		if !isSIPResponseWire(raw) {
			if _, err := f.handleIncomingWireLocked(ctx, conn, raw); err != nil {
				return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
			}
			continue
		}
		response, err := ParseSIPResponse(raw)
		if err != nil {
			return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, err)
		}
		if sipResponseMatchesRequest(response, related) {
			if isSIPProvisionalResponse(response.StatusCode) {
				continue
			}
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				return SIPResponse{}, false, errors.Join(ErrSIPReliableProvisionalFailed, errors.New("provisional acknowledgement rejected"))
			}
			if parentFinal != nil {
				return *parentFinal, true, nil
			}
			return SIPResponse{}, false, nil
		}
		if sipResponseMatchesRequest(response, parent) && !isSIPProvisionalResponse(response.StatusCode) {
			copy := response
			parentFinal = &copy
		}
	}
}

func (f *WireSIPFlow) serveIncomingOnceLocked(ctx context.Context, wait time.Duration) error {
	if f.conn == nil || f.IncomingHandler == nil {
		return nil
	}
	if wait <= 0 {
		wait = 50 * time.Millisecond
	}
	if err := f.conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
		return err
	}
	var raw []byte
	if isSIPStreamNetwork(f.network) {
		if f.reader == nil {
			f.reader = bufio.NewReader(f.conn)
		}
		message, err := readSIPStreamMessage(f.reader)
		if err != nil {
			return err
		}
		raw = message
	} else {
		buffer := make([]byte, 65535)
		count, err := f.conn.Read(buffer)
		if err != nil {
			return err
		}
		raw = buffer[:count]
	}
	if isSIPResponseWire(raw) {
		return nil
	}
	_, err := f.handleIncomingWireLocked(ctx, f.conn, raw)
	return err
}

func (f *WireSIPFlow) handleIncomingWireLocked(ctx context.Context, conn net.Conn, raw []byte) (bool, error) {
	if f == nil || f.IncomingHandler == nil || conn == nil || isSIPResponseWire(raw) {
		return false, nil
	}
	request, err := ParseSIPRequest(raw)
	if err != nil {
		// A malformed datagram cannot be correlated safely enough to construct a
		// response. Ignore it without poisoning the registered flow.
		return true, nil
	}
	if handler, ok := f.IncomingHandler.(SIPStreamingIncomingRequestHandler); ok {
		requestContext := f.connContext
		if conn != f.conn {
			requestContext = ctx
		}
		if requestContext == nil {
			requestContext = context.Background()
		}
		go func() {
			var responseWriteErr error
			_ = handler.HandleSIPIncomingStreaming(requestContext, request, func(response SIPIncomingResponse) error {
				if response.NoResponse {
					return nil
				}
				wire, buildErr := BuildSIPResponseWire(request, response.StatusCode, response.Reason, response.Headers, response.Body)
				if buildErr != nil {
					return buildErr
				}
				timeout := f.Timeout
				if timeout <= 0 {
					timeout = 5 * time.Second
				}
				responseWriteErr = f.writeConn(conn, timeout, wire)
				return responseWriteErr
			})
			if responseWriteErr != nil {
				f.mu.Lock()
				if f.conn == conn {
					_ = f.closeConnLocked()
				} else {
					_ = conn.Close()
				}
				f.mu.Unlock()
			}
		}()
		return true, nil
	}
	responses := f.IncomingHandler.HandleSIPIncoming(ctx, request)
	for _, response := range responses {
		if response.NoResponse {
			continue
		}
		wire, err := BuildSIPResponseWire(request, response.StatusCode, response.Reason, response.Headers, response.Body)
		if err != nil {
			return true, err
		}
		timeout := f.Timeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		if err := f.writeConn(conn, timeout, wire); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (f *WireSIPFlow) drainSIPUDPFinalResponsesLocked(ctx context.Context, conn net.Conn, msg SIPRequestMessage, duration time.Duration) {
	if duration <= 0 || conn == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(duration)
	buffer := make([]byte, 65535)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			return
		}
		count, err := conn.Read(buffer)
		if err != nil {
			return
		}
		raw := buffer[:count]
		if !isSIPResponseWire(raw) {
			_, _ = f.handleIncomingWireLocked(ctx, conn, raw)
			continue
		}
		response, err := ParseSIPResponse(raw)
		if err != nil || !sipResponseMatchesRequest(response, msg) || isSIPProvisionalResponse(response.StatusCode) {
			continue
		}
	}
}

func sipFlowTransactionTimerConfig(method string, timeout, retransmitInterval, maxRetransmitInterval time.Duration) SIPTransactionTimerConfig {
	return SIPTransactionTimerConfig{
		T1: sipRetransmitInterval(method, timeout, retransmitInterval),
		T2: sipMaxRetransmitInterval(method, timeout, maxRetransmitInterval),
	}
}

func (f *WireSIPFlow) ensureConnLocked(ctx context.Context, msg SIPRequestMessage) (net.Conn, string, time.Duration, error) {
	if f.closed {
		return nil, "", 0, ErrSIPFlowClosed
	}
	network := sipNetworkForRequest(f.activeNetwork(), msg.URI)
	if strings.TrimSpace(f.activeNetwork()) == "" && f.conn != nil && strings.TrimSpace(f.network) != "" {
		network = f.network
	}
	f.lastAttemptedNetwork = network
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if f.conn != nil && f.network == network && (strings.TrimSpace(f.ServerAddr) == "" || f.target == strings.TrimSpace(f.ServerAddr)) {
		return f.conn, network, timeout, nil
	}
	targets, err := f.ensureTargetsLocked(ctx, network, msg.URI)
	if err != nil {
		return nil, "", 0, err
	}
	if len(targets) == 0 {
		return nil, "", 0, errSIPDNSResolverEmpty()
	}
	target := targets[f.targetIndex]
	if f.conn != nil && f.network == network && f.target == target {
		return f.conn, network, timeout, nil
	}
	_ = f.closeConnLocked()
	conn, err := dialSIPConn(ctx, network, target, f.LocalAddr, timeout, f.TLSConfig, sipTLSServerNameForURI(msg.URI), f.DialContext, f.DialContextLocal)
	if err != nil {
		return nil, "", 0, err
	}
	f.conn = conn
	f.connContext, f.connCancel = context.WithCancel(context.Background())
	f.network = network
	f.target = target
	if err := f.listenIncomingLocked(); err != nil {
		_ = f.closeConnLocked()
		return nil, "", 0, err
	}
	if isSIPStreamNetwork(network) {
		f.reader = bufio.NewReader(conn)
	} else {
		f.reader = nil
	}
	return conn, network, timeout, nil
}

func (f *WireSIPFlow) ensureTargetsLocked(ctx context.Context, network, uri string) ([]string, error) {
	if target := strings.TrimSpace(f.ServerAddr); target != "" {
		if len(f.targets) == 0 || f.targets[0] != target {
			f.targets = []string{target}
			f.targetIndex = 0
		}
		if f.targetIndex < 0 || f.targetIndex >= len(f.targets) {
			f.targetIndex = 0
		}
		return f.targets, nil
	}
	if len(f.targets) == 0 {
		targets, err := resolveSIPServerAddrs(ctx, f.Resolver, network, uri)
		if err != nil {
			return nil, err
		}
		f.targets = appendSIPTargets(nil, targets...)
		f.targetIndex = 0
	}
	if f.targetIndex < 0 || f.targetIndex >= len(f.targets) {
		f.targetIndex = 0
	}
	return f.targets, nil
}

func (f *WireSIPFlow) redirectToResponseTargetsLocked(resp SIPResponse) bool {
	targets, nextIndex, ok := sipTargetsWithRedirects(f.targets, f.targetIndex, sipRedirectTargets(resp))
	if !ok {
		return false
	}
	f.targets = targets
	f.targetIndex = nextIndex
	return true
}

func (f *WireSIPFlow) advanceTargetLocked() bool {
	if len(f.targets) <= 1 {
		return false
	}
	f.targetIndex = (f.targetIndex + 1) % len(f.targets)
	return true
}

func (f *WireSIPFlow) targetCountLocked() int {
	if len(f.targets) == 0 {
		return 1
	}
	return len(f.targets)
}

func (f *WireSIPFlow) activeNetwork() string {
	if f.fallbackNetwork != "" {
		return f.fallbackNetwork
	}
	return f.Network
}

func (f *WireSIPFlow) trySwitchToUDPTimeoutFallbackLocked(err error) bool {
	if !f.AllowTCPUDPFallback || f.fallbackNetwork != "" || !isSIPTimeout(err) {
		return false
	}
	current := f.network
	if current == "" {
		current = f.lastAttemptedNetwork
	}
	if current == "" {
		current = strings.ToLower(strings.TrimSpace(f.Network))
	}
	if strings.TrimSpace(current) == "" {
		current = "tcp"
	}
	var udpNet string
	switch strings.ToLower(strings.TrimSpace(current)) {
	case "tcp":
		udpNet = "udp"
	case "tcp4":
		udpNet = "udp4"
	case "tcp6":
		udpNet = "udp6"
	default:
		return false
	}
	_ = f.closeConnLocked()
	f.fallbackNetwork = udpNet
	f.targetIndex = 0
	return true
}

func (f *WireSIPFlow) closeConnLocked() error {
	if f.incomingListener != nil {
		_ = f.incomingListener.Close()
		f.incomingListener = nil
	}
	if f.incomingUDP != nil {
		_ = f.incomingUDP.Close()
		f.incomingUDP = nil
	}
	for conn := range f.incomingConns {
		_ = conn.Close()
		delete(f.incomingConns, conn)
	}
	if f.connCancel != nil {
		f.connCancel()
		f.connCancel = nil
		f.connContext = nil
	}
	if f.conn == nil {
		f.reader = nil
		f.network = ""
		f.target = ""
		return nil
	}
	err := f.conn.Close()
	f.conn = nil
	f.reader = nil
	f.network = ""
	f.target = ""
	return err
}

func (f *WireSIPFlow) writeConn(conn net.Conn, timeout time.Duration, wire []byte) error {
	if conn == nil {
		return ErrSIPFlowClosed
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	if err := conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	_, err := conn.Write(wire)
	return err
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneSIPRequestMessage(msg SIPRequestMessage) SIPRequestMessage {
	msg.Headers = cloneStringMap(msg.Headers)
	msg.Body = append([]byte(nil), msg.Body...)
	return msg
}
