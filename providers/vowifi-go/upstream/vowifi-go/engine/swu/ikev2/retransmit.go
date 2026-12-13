package ikev2

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

var ErrExchangeUncertain = errors.New("IKE exchange remained unanswered after retransmission")

// RetransmitTransport preserves MDD's three bounded attempts without creating
// another nonce, IV or Message ID. A protocol rejection is a response, not a retry.
type RetransmitTransport struct {
	Transport      InitTransport
	AttemptTimeout time.Duration
}

func (transport RetransmitTransport) ExchangeIKE(ctx context.Context, request []byte) ([]byte, error) {
	if transport.Transport == nil {
		return nil, errors.New("missing IKE transport")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := transport.AttemptTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	wire := append([]byte(nil), request...)
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bounded, cancel := context.WithTimeout(ctx, timeout)
		response, err := transport.Transport.ExchangeIKE(bounded, append([]byte(nil), wire...))
		cancel()
		if err == nil {
			return response, nil
		}
		if ctx.Err() != nil {
			return nil, errors.Join(ErrExchangeUncertain, ctx.Err())
		}
		var network net.Error
		if !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &network) && network.Timeout()) {
			return nil, errors.Join(ErrExchangeUncertain, err)
		}
		last = err
	}
	return nil, errors.Join(ErrExchangeUncertain, last)
}

type perAttemptPacketExchangeTransport interface {
	exchangeIKEPacketsPerAttempt(ctx context.Context, requests [][]byte, newAcceptor func() func(packet []byte) (done bool, err error)) error
}

func (transport RetransmitTransport) ExchangeIKEPackets(ctx context.Context, requests [][]byte, accept func(packet []byte) (done bool, err error)) error {
	if accept == nil {
		return errors.New("missing IKE response acceptor")
	}
	return transport.exchangeIKEPacketsPerAttempt(ctx, requests, func() func(packet []byte) (done bool, err error) {
		return accept
	})
}

func (transport RetransmitTransport) exchangeIKEPacketsPerAttempt(ctx context.Context, requests [][]byte, newAcceptor func() func(packet []byte) (done bool, err error)) error {
	if transport.Transport == nil {
		return errors.New("missing IKE transport")
	}
	if len(requests) == 0 {
		return fmt.Errorf("%w: empty IKE request packet slice", ErrInvalidEncryptedFragment)
	}
	if newAcceptor == nil {
		return errors.New("missing IKE response acceptor factory")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	packetTransport, ok := transport.Transport.(PacketExchangeTransport)
	if !ok {
		if len(requests) != 1 {
			return fmt.Errorf("%w: transport does not support multi-fragment IKE requests (%d fragments)", ErrInvalidEncryptedFragment, len(requests))
		}
		response, err := transport.ExchangeIKE(ctx, requests[0])
		if err != nil {
			return err
		}
		done, err := newAcceptor()(response)
		if err != nil {
			return err
		}
		if !done {
			return ErrIncompleteEncryptedFragment
		}
		return nil
	}
	timeout := transport.AttemptTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	wires := make([][]byte, len(requests))
	for i, req := range requests {
		wires[i] = append([]byte(nil), req...)
	}
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		attemptWires := make([][]byte, len(wires))
		for i, w := range wires {
			attemptWires[i] = append([]byte(nil), w...)
		}
		bounded, cancel := context.WithTimeout(ctx, timeout)
		err := packetTransport.ExchangeIKEPackets(bounded, attemptWires, newAcceptor())
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Join(ErrExchangeUncertain, ctx.Err())
		}
		var network net.Error
		if !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &network) && network.Timeout()) {
			return errors.Join(ErrExchangeUncertain, err)
		}
		last = err
	}
	return errors.Join(ErrExchangeUncertain, last)
}
