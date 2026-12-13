package ikev2

import (
	"bytes"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestExchangeProtectedMessageSKFRetransmitDuplicateAndBadICVIgnored(t *testing.T) {
	init := fakeInitResult(t)
	init.FragmentationSupported = true

	t.Run("retransmit_after_partial_response_does_not_fail_as_duplicate_fragment", func(t *testing.T) {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()

		var attemptCount atomic.Int32
		srvErr := make(chan error, 1)
		go func() {
			buf := make([]byte, 4096)
			reasm := NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
			for {
				n, addr, rErr := pc.ReadFrom(buf)
				if rErr != nil {
					return
				}
				pkt := buf[:n]
				if len(pkt) >= 4 && bytes.Equal(pkt[:4], []byte{0, 0, 0, 0}) {
					pkt = pkt[4:]
				}
				res, complete, aErr := reasm.AddFragment(pkt, init.Keys, true)
				if aErr != nil {
					srvErr <- aErr
					return
				}
				if !complete {
					continue
				}
				nAttempt := attemptCount.Add(1)
				respFrags, fErr := ProtectMessageFragmented(
					informationalHeader(init, res.Message.Header.MessageID, false, true),
					init.Keys, false,
					[]Payload{NotifyWithZeroSPI(NotifyNATDetectionDestinationIP, bytes.Repeat([]byte{0x88}, 1500))},
					DefaultIKEFragmentMTU,
				)
				if fErr != nil || len(respFrags) < 2 {
					srvErr <- fErr
					return
				}
				// Reset responder's reassembler so attempt 2's retransmitted request fragments succeed on responder side.
				reasm = NewFragmentReassembler(MaxIKEFragments, DefaultReassemblyTTL)
				if nAttempt == 1 {
					// Simulate packet loss of fragment 2 on attempt 1.
					if _, wErr := pc.WriteTo(append([]byte{0, 0, 0, 0}, respFrags[0]...), addr); wErr != nil {
						srvErr <- wErr
						return
					}
					continue
				}
				for _, f := range respFrags {
					if _, wErr := pc.WriteTo(append([]byte{0, 0, 0, 0}, f...), addr); wErr != nil {
						srvErr <- wErr
						return
					}
				}
				srvErr <- nil
				return
			}
		}()

		res, err := RunInformationalExchange(context.Background(), InformationalConfig{
			Transport: RetransmitTransport{
				Transport: UDPTransport{
					RemoteAddr:      pc.LocalAddr().String(),
					Timeout:         80 * time.Millisecond,
					UseNonESPMarker: true,
				},
				AttemptTimeout: 80 * time.Millisecond,
			},
			Init:      init,
			Keys:      init.Keys,
			MessageID: 11,
			Payloads:  []Payload{NotifyWithZeroSPI(NotifyNATDetectionSourceIP, bytes.Repeat([]byte{0x44}, 1500))},
		})
		if err != nil {
			t.Fatalf("RunInformationalExchange SKF retransmit failed: %v", err)
		}
		if sErr := <-srvErr; sErr != nil {
			t.Fatalf("responder error: %v", sErr)
		}
		if attemptCount.Load() != 2 || res.NextMessageID != 12 {
			t.Fatalf("unexpected attempts=%d res=%+v", attemptCount.Load(), res)
		}
	})

	t.Run("duplicate_skf_fragment_within_single_attempt_is_ignored", func(t *testing.T) {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()

		srvErr := make(chan error, 1)
		go func() {
			buf := make([]byte, 4096)
			n, addr, rErr := pc.ReadFrom(buf)
			if rErr != nil {
				srvErr <- rErr
				return
			}
			msg, _, uErr := UnprotectMessage(buf[4:n], init.Keys, true)
			if uErr != nil {
				srvErr <- uErr
				return
			}
			respFrags, fErr := ProtectMessageFragmented(
				informationalHeader(init, msg.Header.MessageID, false, true),
				init.Keys, false,
				[]Payload{NotifyWithZeroSPI(NotifyNATDetectionDestinationIP, bytes.Repeat([]byte{0x66}, 1500))},
				DefaultIKEFragmentMTU,
			)
			if fErr != nil || len(respFrags) < 2 {
				srvErr <- fErr
				return
			}
			// Deliver fragment 1 twice before fragment 2.
			for _, f := range [][]byte{respFrags[0], respFrags[0]} {
				if _, wErr := pc.WriteTo(append([]byte{0, 0, 0, 0}, f...), addr); wErr != nil {
					srvErr <- wErr
					return
				}
			}
			for _, f := range respFrags[1:] {
				if _, wErr := pc.WriteTo(append([]byte{0, 0, 0, 0}, f...), addr); wErr != nil {
					srvErr <- wErr
					return
				}
			}
			srvErr <- nil
		}()

		res, err := RunInformationalExchange(context.Background(), InformationalConfig{
			Transport: UDPTransport{
				RemoteAddr:      pc.LocalAddr().String(),
				Timeout:         time.Second,
				UseNonESPMarker: true,
			},
			Init:      init,
			Keys:      init.Keys,
			MessageID: 12,
			Payloads:  []Payload{NotifyWithZeroSPI(NotifyNATDetectionSourceIP, []byte{1, 2, 3, 4})},
		})
		if sErr := <-srvErr; sErr != nil {
			t.Fatalf("responder error: %v", sErr)
		}
		if err != nil || res.NextMessageID != 13 {
			t.Fatalf("RunInformationalExchange failed on duplicate SKF fragment: res=%+v err=%v", res, err)
		}
	})

	t.Run("bad_icv_skf_fragment_before_legitimate_fragments_is_discarded", func(t *testing.T) {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()

		srvErr := make(chan error, 1)
		go func() {
			buf := make([]byte, 4096)
			n, addr, rErr := pc.ReadFrom(buf)
			if rErr != nil {
				srvErr <- rErr
				return
			}
			msg, _, uErr := UnprotectMessage(buf[4:n], init.Keys, true)
			if uErr != nil {
				srvErr <- uErr
				return
			}
			respFrags, fErr := ProtectMessageFragmented(
				informationalHeader(init, msg.Header.MessageID, false, true),
				init.Keys, false,
				[]Payload{NotifyWithZeroSPI(NotifyNATDetectionDestinationIP, bytes.Repeat([]byte{0x77}, 1500))},
				DefaultIKEFragmentMTU,
			)
			if fErr != nil || len(respFrags) < 2 {
				srvErr <- fErr
				return
			}
			forged := append([]byte(nil), respFrags[0]...)
			forged[len(forged)-1] ^= 0xff
			if _, wErr := pc.WriteTo(append([]byte{0, 0, 0, 0}, forged...), addr); wErr != nil {
				srvErr <- wErr
				return
			}
			time.Sleep(10 * time.Millisecond)
			for _, f := range respFrags {
				if _, wErr := pc.WriteTo(append([]byte{0, 0, 0, 0}, f...), addr); wErr != nil {
					srvErr <- wErr
					return
				}
			}
			srvErr <- nil
		}()

		res, err := RunInformationalExchange(context.Background(), InformationalConfig{
			Transport: RetransmitTransport{
				Transport: UDPTransport{
					RemoteAddr:      pc.LocalAddr().String(),
					Timeout:         500 * time.Millisecond,
					UseNonESPMarker: true,
				},
				AttemptTimeout: 500 * time.Millisecond,
			},
			Init:      init,
			Keys:      init.Keys,
			MessageID: 13,
			Payloads:  []Payload{NotifyWithZeroSPI(NotifyNATDetectionSourceIP, []byte{1, 2, 3, 4})},
		})
		if sErr := <-srvErr; sErr != nil {
			t.Fatalf("responder error: %v", sErr)
		}
		if err != nil || res.NextMessageID != 14 {
			t.Fatalf("RunInformationalExchange aborted on bad-ICV SKF fragment: res=%+v err=%v", res, err)
		}
	})
}
