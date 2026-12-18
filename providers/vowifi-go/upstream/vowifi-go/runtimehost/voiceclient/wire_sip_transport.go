package voiceclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

type sipConfirmedNotDispatchedError struct{ err error }

func (e sipConfirmedNotDispatchedError) Error() string { return e.err.Error() }
func (e sipConfirmedNotDispatchedError) Unwrap() error { return e.err }

// WrapSIPConfirmedNotDispatched marks an error that definitely occurred before
// any SIP request bytes were written to the carrier transport.
func WrapSIPConfirmedNotDispatched(err error) error {
	if err == nil || IsSIPConfirmedNotDispatched(err) || IsSIPPossiblyDispatched(err) {
		return err
	}
	return sipConfirmedNotDispatchedError{err: err}
}

// IsSIPConfirmedNotDispatched reports whether err is known to have failed prior
// to attempting any SIP wire write.
func IsSIPConfirmedNotDispatched(err error) bool {
	var target sipConfirmedNotDispatchedError
	return errors.As(err, &target)
}

type sipPossiblyDispatchedError struct{ err error }

func (e sipPossiblyDispatchedError) Error() string { return e.err.Error() }
func (e sipPossiblyDispatchedError) Unwrap() error { return e.err }

// WrapSIPPossiblyDispatched marks a transport/read error that occurred at or
// after attempting to write SIP request bytes to the carrier transport (B3).
func WrapSIPPossiblyDispatched(err error) error {
	if err == nil || IsSIPPossiblyDispatched(err) {
		return err
	}
	return sipPossiblyDispatchedError{err: err}
}

// IsSIPPossiblyDispatched reports whether SIP request bytes may already have
// been transmitted to the carrier before err occurred.
func IsSIPPossiblyDispatched(err error) bool {
	var target sipPossiblyDispatchedError
	return errors.As(err, &target)
}

type noPostWriteFailoverKey struct{}

// WithNoPostWriteFailover prevents cross-target or transport failover retries
// once request bytes have been written to the wire (used by paid SMS MESSAGE).
func WithNoPostWriteFailover(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, noPostWriteFailoverKey{}, true)
}

func noPostWriteFailover(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(noPostWriteFailoverKey{}).(bool)
	return v
}

type SIPResponse = RegisterResponse

type SIPRequestTransport interface {
	RoundTripRequest(context.Context, SIPRequestMessage) (SIPResponse, error)
	WriteRequest(context.Context, SIPRequestMessage) error
}

type ProvisionalResponseHandler func(context.Context, SIPRequestMessage, SIPResponse) error

// ProvisionalRequestHandler optionally creates the in-dialog request required
// to acknowledge a provisional INVITE response.  The transport owns sending
// and correlating that request so its response cannot be consumed by the
// still-pending INVITE transaction.
type ProvisionalRequestHandler func(context.Context, SIPRequestMessage, SIPResponse) (SIPRequestMessage, bool, error)

type SIPInviteTransport interface {
	RoundTripInvite(context.Context, SIPRequestMessage, ProvisionalResponseHandler) (SIPResponse, error)
}

type SIPProvisionalRequestInviteTransport interface {
	RoundTripInviteWithProvisionalRequest(context.Context, SIPRequestMessage, ProvisionalRequestHandler) (SIPResponse, error)
}

// SIPCancelInviteTransport sends CANCEL for an in-flight INVITE on the same
// signaling flow and awaits both the CANCEL final response and the original
// INVITE transaction's final response (e.g. 487 Request Terminated or a racing
// 200 OK) per RFC 3261 section 9.1 / 15.
type SIPCancelInviteTransport interface {
	CancelInvite(ctx context.Context, invite, cancel SIPRequestMessage) (cancelResp SIPResponse, inviteFinal SIPResponse, hasInviteFinal bool, err error)
}

type WireSIPTransport struct {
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
}

func (t WireSIPTransport) RoundTripRequest(ctx context.Context, msg SIPRequestMessage) (SIPResponse, error) {
	return t.roundTripRequest(ctx, msg, nil)
}

func (t WireSIPTransport) RoundTripInvite(ctx context.Context, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler) (SIPResponse, error) {
	return t.roundTripRequest(ctx, msg, onProvisional)
}

func (t WireSIPTransport) roundTripRequest(ctx context.Context, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler) (SIPResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	network := sipNetworkForRequest(t.Network, msg.URI)
	targets, err := sipTargetsForRequest(ctx, t.Resolver, network, t.ServerAddr, msg.URI)
	if err != nil {
		return SIPResponse{}, WrapSIPConfirmedNotDispatched(err)
	}
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	var lastErr error
	redirects := 0
	isInvite := strings.EqualFold(strings.TrimSpace(msg.Method), "INVITE")
	noPostWriteRetry := isInvite || noPostWriteFailover(ctx)
	for idx := 0; idx < len(targets); idx++ {
		target := targets[idx]
		resp, dispatched, err := t.roundTripTarget(ctx, network, target, timeout, msg, onProvisional)
		if err == nil {
			if !isInvite &&
				redirects < maxSIPRedirectTargets && sipRedirectStatus(resp.StatusCode) {
				if nextTargets, nextIndex, ok := sipTargetsWithRedirects(targets, idx, sipRedirectTargets(resp)); ok {
					targets = nextTargets
					idx = nextIndex - 1
					redirects++
					continue
				}
			}
			if !(noPostWriteRetry && dispatched) && sipDialogTargetFailoverStatus(resp.StatusCode) && idx+1 < len(targets) && ctx.Err() == nil {
				continue
			}
			return resp, nil
		}
		if dispatched {
			err = WrapSIPPossiblyDispatched(err)
		} else {
			err = WrapSIPConfirmedNotDispatched(err)
		}
		if ctx.Err() != nil {
			if dispatched {
				return SIPResponse{}, WrapSIPPossiblyDispatched(ctx.Err())
			}
			return SIPResponse{}, WrapSIPConfirmedNotDispatched(ctx.Err())
		}
		lastErr = err
		if (noPostWriteRetry && dispatched) || !isSIPRetryableTransportError(err) {
			break
		}
	}
	if lastErr != nil {
		return SIPResponse{}, lastErr
	}
	return SIPResponse{}, WrapSIPConfirmedNotDispatched(errSIPDNSResolverEmpty())
}

func (t WireSIPTransport) roundTripTarget(ctx context.Context, network, target string, timeout time.Duration, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler) (SIPResponse, bool, error) {
	conn, err := t.dialTarget(ctx, network, target, timeout, msg.URI)
	if err != nil {
		return SIPResponse{}, false, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return SIPResponse{}, false, err
	}
	attempt := msg
	ensureSIPRequestVia(&attempt, transportName(network), conn.LocalAddr())
	wire, err := buildSIPRequestWire(attempt, transportName(network), conn.LocalAddr())
	if err != nil {
		return SIPResponse{}, false, err
	}
	if _, err := conn.Write(wire); err != nil {
		return SIPResponse{}, true, err
	}
	if isSIPStreamNetwork(network) {
		reader := bufio.NewReader(conn)
		resp, err := readFinalSIPResponse(ctx, reader, attempt, onProvisional)
		return resp, true, err
	}
	buf := make([]byte, 65535)
	interval := sipRetransmitInterval(attempt.Method, timeout, t.RetransmitInterval)
	maxInterval := sipMaxRetransmitInterval(attempt.Method, timeout, t.MaxRetransmitInterval)
	deadline := time.Now().Add(timeout)
	retransmits := 0
	gotResponse := false
	retransmitExhausted := false
	for {
		readInterval := interval
		if gotResponse || retransmitExhausted {
			readInterval = time.Until(deadline)
		}
		if err := conn.SetReadDeadline(nextSIPReadDeadline(deadline, readInterval)); err != nil {
			return SIPResponse{}, true, err
		}
		n, err := conn.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return SIPResponse{}, true, ctx.Err()
			}
			if !isSIPTimeout(err) || !time.Now().Before(deadline) {
				return SIPResponse{}, true, err
			}
			if !gotResponse && !retransmitExhausted && shouldSIPRetransmit(retransmits, t.MaxRetransmits) {
				if _, writeErr := conn.Write(wire); writeErr != nil {
					return SIPResponse{}, true, writeErr
				}
				retransmits++
				interval = nextSIPRetransmitInterval(interval, maxInterval)
				continue
			}
			if !gotResponse {
				retransmitExhausted = true
				continue
			}
			return SIPResponse{}, true, err
		}
		if !isSIPResponseWire(buf[:n]) {
			continue
		}
		resp, err := ParseSIPResponse(buf[:n])
		if err != nil {
			return SIPResponse{}, true, err
		}
		if !sipResponseMatchesRequest(resp, attempt) {
			continue
		}
		if !isSIPProvisionalResponse(resp.StatusCode) {
			drainSIPUDPFinalResponses(ctx, conn, attempt, sipFinalResponseDrainDuration(attempt.Method, t.FinalResponseDrain))
			return resp, true, nil
		}
		if onProvisional != nil && shouldReportSIPProvisionalResponse(attempt.Method) {
			if err := onProvisional(ctx, attempt, resp); err != nil {
				return SIPResponse{}, true, err
			}
		}
		gotResponse = true
	}
}

func (t WireSIPTransport) WriteRequest(ctx context.Context, msg SIPRequestMessage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	network := sipNetworkForRequest(t.Network, msg.URI)
	targets, err := sipTargetsForRequest(ctx, t.Resolver, network, t.ServerAddr, msg.URI)
	if err != nil {
		return err
	}
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	var lastErr error
	for _, target := range targets {
		err := t.writeTarget(ctx, network, target, timeout, msg)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = err
		if !isSIPRetryableTransportError(err) {
			break
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errSIPDNSResolverEmpty()
}

func (t WireSIPTransport) writeTarget(ctx context.Context, network, target string, timeout time.Duration, msg SIPRequestMessage) error {
	conn, err := t.dialTarget(ctx, network, target, timeout, msg.URI)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	attempt := msg
	ensureSIPRequestVia(&attempt, transportName(network), conn.LocalAddr())
	wire, err := buildSIPRequestWire(attempt, transportName(network), conn.LocalAddr())
	if err != nil {
		return err
	}
	_, err = conn.Write(wire)
	return err
}

func (t WireSIPTransport) dialTarget(ctx context.Context, network, target string, timeout time.Duration, uri string) (net.Conn, error) {
	conn, err := dialSIPConn(ctx, network, target, t.LocalAddr, timeout, t.TLSConfig, sipTLSServerNameForURI(uri), t.DialContext, nil)
	if err != nil {
		if isSIPUDPNetwork(network) || isSIPStreamNetwork(network) {
			return nil, err
		}
		return nil, fmt.Errorf("unsupported SIP network %q", network)
	}
	return conn, nil
}

func readFinalSIPResponse(ctx context.Context, reader *bufio.Reader, msg SIPRequestMessage, onProvisional ProvisionalResponseHandler) (SIPResponse, error) {
	for {
		raw, err := readSIPStreamMessage(reader)
		if err != nil {
			return SIPResponse{}, err
		}
		resp, err := ParseSIPResponse(raw)
		if err != nil {
			return SIPResponse{}, err
		}
		if !sipResponseMatchesRequest(resp, msg) {
			continue
		}
		if !isSIPProvisionalResponse(resp.StatusCode) {
			return resp, nil
		}
		if onProvisional != nil && shouldReportSIPProvisionalResponse(msg.Method) {
			if err := onProvisional(ctx, msg, resp); err != nil {
				return SIPResponse{}, err
			}
		}
	}
}

func isSIPProvisionalResponse(code int) bool {
	return code >= 100 && code < 200
}

func shouldReportSIPProvisionalResponse(method string) bool {
	return strings.EqualFold(strings.TrimSpace(method), "INVITE")
}

func transportName(network string) string {
	if isSIPTLSNetwork(network) {
		return "TLS"
	}
	if isSIPTCPNetwork(network) {
		return "TCP"
	}
	return "UDP"
}
