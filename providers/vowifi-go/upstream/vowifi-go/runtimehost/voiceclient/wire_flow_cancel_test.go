package voiceclient

import (
	"bufio"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestWireSIPFlowCancelInviteTCPHandles487AndRacing200AndMissingFinal(t *testing.T) {
	runCase := func(t *testing.T, sendInviteFinalStatus int, sendInviteFinalReason string) (SIPResponse, SIPResponse, bool, error) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		ringingSent := make(chan struct{})
		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			defer conn.Close()
			r := bufio.NewReader(conn)
			rawInv, readErr := readSIPStreamMessage(r)
			if readErr != nil {
				return
			}
			invReq, parseErr := ParseSIPRequest(rawInv)
			if parseErr != nil {
				return
			}
			// Send 180 Ringing first.
			toHdr := ""
			if vals := invReq.Headers["To"]; len(vals) > 0 {
				toHdr = vals[0]
			}
			ringWire, _ := BuildSIPResponseWire(invReq, 180, "Ringing", map[string]string{
				"To": toHdr + ";tag=srv-tag",
			}, nil)
			_, _ = conn.Write(ringWire)
			close(ringingSent)

			// Await CANCEL on the same kept-open TCP flow.
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			rawCan, readErr := readSIPStreamMessage(r)
			if readErr != nil {
				return
			}
			canReq, parseErr := ParseSIPRequest(rawCan)
			if parseErr != nil || canReq.Method != "CANCEL" {
				return
			}
			canWire, _ := BuildSIPResponseWire(canReq, 200, "OK", nil, nil)
			_, _ = conn.Write(canWire)

			if sendInviteFinalStatus > 0 {
				finalHeaders := map[string]string{
					"To":      toHdr + ";tag=srv-tag",
					"Contact": "<sip:uas@127.0.0.1:5060>",
				}
				finalWire, _ := BuildSIPResponseWire(invReq, sendInviteFinalStatus, sendInviteFinalReason, finalHeaders, nil)
				_, _ = conn.Write(finalWire)
			}
		}()

		flow := &WireSIPFlow{
			Network:    "tcp",
			ServerAddr: ln.Addr().String(),
			Timeout:    2 * time.Second,
		}
		defer flow.Close()

		invite := SIPRequestMessage{
			Method: "INVITE",
			URI:    "sip:+18005551212@ims.example",
			Headers: map[string]string{
				"From":         "<sip:user@ims.example>;tag=cli-tag",
				"To":           "<sip:+18005551212@ims.example>",
				"Call-ID":      "wire-cancel-" + t.Name(),
				"CSeq":         "1 INVITE",
				"Contact":      "<sip:user@127.0.0.1:5060>",
				"Max-Forwards": "70",
			},
		}
		invCtx, invCancel := context.WithCancel(context.Background())
		invDone := make(chan error, 1)
		go func() {
			_, invErr := flow.RoundTripInvite(invCtx, invite, nil)
			invDone <- invErr
		}()
		<-ringingSent
		invCancel()
		<-invDone

		cancelReq := SIPRequestMessage{
			Method: "CANCEL",
			URI:    invite.URI,
			Headers: map[string]string{
				"From":         invite.Headers["From"],
				"To":           invite.Headers["To"],
				"Call-ID":      invite.Headers["Call-ID"],
				"CSeq":         "1 CANCEL",
				"Max-Forwards": "70",
			},
		}
		canCtx, canCancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer canCancel()
		cResp, iFinal, hasFinal, cErr := flow.CancelInvite(canCtx, invite, cancelReq)
		<-serverDone
		return cResp, iFinal, hasFinal, cErr
	}

	t.Run("cancel_200_and_invite_487", func(t *testing.T) {
		cResp, iFinal, hasFinal, err := runCase(t, 487, "Request Terminated")
		if err != nil || cResp.StatusCode != 200 || !hasFinal || iFinal.StatusCode != 487 {
			t.Fatalf("got cResp=%+v iFinal=%+v hasFinal=%v err=%v", cResp, iFinal, hasFinal, err)
		}
	})

	t.Run("cancel_200_racing_invite_200", func(t *testing.T) {
		cResp, iFinal, hasFinal, err := runCase(t, 200, "OK")
		if err != nil || cResp.StatusCode != 200 || !hasFinal || iFinal.StatusCode != 200 {
			t.Fatalf("got cResp=%+v iFinal=%+v hasFinal=%v err=%v", cResp, iFinal, hasFinal, err)
		}
	})

	t.Run("cancel_200_without_invite_final", func(t *testing.T) {
		cResp, _, hasFinal, err := runCase(t, 0, "")
		if err == nil || cResp.StatusCode != 200 || hasFinal {
			t.Fatalf("expected timeout with hasFinal=false when 487 omitted, got cResp=%+v hasFinal=%v err=%v", cResp, hasFinal, err)
		}
	})
}

type multiTargetTestResolver struct {
	targets []string
}

func (r multiTargetTestResolver) ResolveSIPServer(context.Context, string, string) (string, error) {
	return r.targets[0], nil
}

func (r multiTargetTestResolver) ResolveSIPServers(context.Context, string, string) ([]string, error) {
	return append([]string(nil), r.targets...), nil
}

func TestWireSIPFlowInviteNeverFailsOverToSecondTargetAfterWriteEOF(t *testing.T) {
	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln1.Close()
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()

	var target1Accepted, target2Accepted atomic.Int32
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		conn, acceptErr := ln1.Accept()
		if acceptErr != nil {
			return
		}
		target1Accepted.Add(1)
		r := bufio.NewReader(conn)
		_, _ = readSIPStreamMessage(r)
		// Immediately close connection with EOF after receiving INVITE bytes.
		_ = conn.Close()
	}()
	go func() {
		conn, acceptErr := ln2.Accept()
		if acceptErr != nil {
			return
		}
		target2Accepted.Add(1)
		_ = conn.Close()
	}()

	flow := &WireSIPFlow{
		Network: "tcp",
		Resolver: multiTargetTestResolver{
			targets: []string{ln1.Addr().String(), ln2.Addr().String()},
		},
		Timeout: 2 * time.Second,
	}
	defer flow.Close()

	invite := SIPRequestMessage{
		Method: "INVITE",
		URI:    "sip:+18005551212@ims.example",
		Headers: map[string]string{
			"From":         "<sip:user@ims.example>;tag=cli-eof",
			"To":           "<sip:+18005551212@ims.example>",
			"Call-ID":      "wire-invite-no-failover-eof",
			"CSeq":         "1 INVITE",
			"Contact":      "<sip:user@127.0.0.1:5060>",
			"Max-Forwards": "70",
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, invErr := flow.RoundTripInvite(ctx, invite, nil)
	<-done1
	if invErr == nil {
		t.Fatal("expected EOF error from target 1")
	}
	if target1Accepted.Load() != 1 {
		t.Fatalf("target1Accepted = %d, want 1", target1Accepted.Load())
	}
	if target2Accepted.Load() != 0 {
		t.Fatalf("B2 violated: paid INVITE failed over to target 2 (%d times) after write+EOF on target 1", target2Accepted.Load())
	}
}
