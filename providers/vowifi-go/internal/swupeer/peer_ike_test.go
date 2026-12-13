// SPDX-License-Identifier: AGPL-3.0-only

package swupeer

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/outerudp"
)

func testPeerFixture(t *testing.T, onAbort func(code, detail string) error) (*Responder, ikev2.InitResult) {
	t.Helper()
	profile, err := ikev2.KeyMaterialProfileFromSA(ikev2.DefaultIKEProposal())
	if err != nil {
		t.Fatal(err)
	}
	material := make([]byte, profile.RequiredLength())
	for i := range material {
		material[i] = byte(i)
	}
	keys, err := ikev2.SplitIKEKeys(profile, material)
	if err != nil {
		t.Fatal(err)
	}
	init := ikev2.InitResult{InitiatorSPI: 0x0102030405060708, ResponderSPI: 0x1112131415161718, Keys: keys}
	peer := New(Config{
		Init:    init,
		Profile: identity.Profile{IMEI: "123456789012345"},
		OnAbort: onAbort,
	})
	peer.SetChild([]byte{1, 2, 3, 4}, []byte{5, 6, 7, 8})
	return peer, init
}

func testPeerRequest(t *testing.T, init ikev2.InitResult, id uint32, payloads ...ikev2.Payload) []byte {
	t.Helper()
	_, raw, err := ikev2.BuildInformationalRequestFrom(init, init.Keys, id, false, payloads, nil)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func testDecodePeerReply(t *testing.T, init ikev2.InitResult, id uint32, reply outerudp.PeerReply) []ikev2.Payload {
	t.Helper()
	_, inner, err := ikev2.ParseInformationalResponseFrom(reply.Packet, init, init.Keys, id, true)
	if err != nil {
		t.Fatal(err)
	}
	return inner
}

func TestResponderBoundedCacheAndReplay(t *testing.T) {
	peer, init := testPeerFixture(t, nil)
	first := testPeerRequest(t, init, 0)
	reply, err := peer.Handle(first)
	if err != nil {
		t.Fatal(err)
	}
	if inner := testDecodePeerReply(t, init, 0, reply); len(inner) != 0 || reply.Abort != nil {
		t.Fatal("DPD reply was not empty and non-terminal")
	}
	dup, err := peer.Handle(first)
	if err != nil || !bytes.Equal(reply.Packet, dup.Packet) {
		t.Fatal("replayed request did not reuse cached response")
	}
	for id := uint32(1); id <= ResponseCacheMax; id++ {
		if _, err := peer.Handle(testPeerRequest(t, init, id)); err != nil {
			t.Fatal(err)
		}
	}
	if peer.CacheLen() != ResponseCacheMax {
		t.Fatalf("cache len=%d, want %d", peer.CacheLen(), ResponseCacheMax)
	}
	if _, err := peer.Handle(first); err == nil {
		t.Fatal("evicted stale message ID was accepted")
	}
}

func TestResponderPCSCFRebindAndAbortCallback(t *testing.T) {
	peer, init := testPeerFixture(t, func(code, detail string) error {
		return errors.New("custom:" + code + ":" + detail)
	})

	var observed []string
	peer.SetUpdatePCSCF(func(addrs []string) { observed = addrs })
	cp, err := ikev2.ConfigurationPayload(ikev2.Configuration{
		Type: ikev2.CFGRequest,
		Attributes: []ikev2.ConfigurationAttribute{
			{Type: ikev2.ConfigPCSCFIPv4Address, Value: []byte{10, 0, 0, 2}},
			{Type: ikev2.ConfigPCSCFIPv6Address, Value: []byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := peer.Handle(testPeerRequest(t, init, 0, cp))
	if err != nil || reply.Abort != nil || reply.AfterSend == nil || peer.NeedsRebind() {
		t.Fatalf("unexpected P-CSCF reply state: reply=%+v err=%v rebind=%t", reply, err, peer.NeedsRebind())
	}
	reply.AfterSend()
	if !peer.NeedsRebind() || len(observed) != 2 || observed[0] != "2001:db8::1" || observed[1] != "10.0.0.2" {
		t.Fatalf("expected IPv6-first P-CSCF update and rebind flag, got %v rebind=%t", observed, peer.NeedsRebind())
	}

	// Custom OnAbort is invoked for child/IKE delete.
	delChild, err := ikev2.ESPDeletePayload([]byte{5, 6, 7, 8})
	if err != nil {
		t.Fatal(err)
	}
	delReply, err := peer.Handle(testPeerRequest(t, init, 1, delChild))
	if err != nil || delReply.Abort == nil || delReply.Abort.Error() != "custom:peer_child_deleted:authenticated peer requested tunnel recovery" {
		t.Fatalf("unexpected delete abort: reply=%+v err=%v", delReply, err)
	}

	// Default AbortError works when OnAbort is nil.
	defaultPeer, defaultInit := testPeerFixture(t, nil)
	ikeDelReply, err := defaultPeer.Handle(testPeerRequest(t, defaultInit, 0, ikev2.IKEDeletePayload()))
	if err != nil {
		t.Fatal(err)
	}
	var abortErr *AbortError
	if !errors.As(ikeDelReply.Abort, &abortErr) || abortErr.Code != "peer_ike_deleted" {
		t.Fatalf("expected default AbortError peer_ike_deleted, got %v", ikeDelReply.Abort)
	}
}

func TestResponderDeviceIdentityAndCutover(t *testing.T) {
	peer, init := testPeerFixture(t, nil)
	calls := 0
	peer.SetOnAuthenticated(func(time.Time) { calls++ })

	reply, err := peer.Handle(testPeerRequest(t, init, 0, ikev2.NotifyWithZeroSPI(DeviceIdentityNotify, []byte{0, 1, 1})))
	if err != nil {
		t.Fatal(err)
	}
	notify, err := ikev2.ParseNotify(testDecodePeerReply(t, init, 0, reply)[0].Body)
	if err != nil || hex.EncodeToString(notify.NotificationData) != "00090121436587092143f5" || calls != 1 {
		t.Fatalf("unexpected device identity notify=%x calls=%d err=%v", notify.NotificationData, calls, err)
	}

	next := init
	next.InitiatorSPI++
	next.ResponderSPI++
	next.Keys, err = ikev2.SplitIKEKeys(init.Keys.Profile, bytes.Repeat([]byte{0x5a}, init.Keys.Profile.RequiredLength()))
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.InstallIKE(init, next); err != nil {
		t.Fatal(err)
	}
	oldDel := testPeerRequest(t, init, 1, ikev2.IKEDeletePayload())
	oldReply, err := peer.Handle(oldDel)
	if err != nil || oldReply.Abort != nil {
		t.Fatalf("retired SA teardown aborted new SA: reply=%+v err=%v", oldReply, err)
	}
	peer.RetireIKE(init)
	peer.ExpirePreviousForTest()
	if _, err := peer.Handle(oldDel); err == nil {
		t.Fatal("expired retired IKE SA accepted request")
	}
	peer.ClearPrevious()
}

func TestResponderReassemblesFragmentedSKFInformationalAndRejectsReplay(t *testing.T) {
	peer, init := testPeerFixture(t, nil)
	var pcscfs []string
	peer.SetUpdatePCSCF(func(addrs []string) { pcscfs = append([]string(nil), addrs...) })
	// Large CONFIGURATION payload + padding notify > 600B so SKF produces >= 2 fragments.
	cp, err := ikev2.ConfigurationPayload(ikev2.Configuration{
		Type: ikev2.CFGRequest,
		Attributes: []ikev2.ConfigurationAttribute{
			{Type: ikev2.ConfigPCSCFIPv4Address, Value: []byte{10, 20, 30, 40}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	padNotify := ikev2.NotifyWithZeroSPI(50000, bytes.Repeat([]byte{0xab}, 700))
	hdr := ikev2.Header{
		InitiatorSPI: init.InitiatorSPI,
		ResponderSPI: init.ResponderSPI,
		ExchangeType: ikev2.ExchangeINFORMATIONAL,
		MessageID:    1,
	}
	frags, err := ikev2.ProtectMessageFragmented(hdr, init.Keys, false, []ikev2.Payload{cp, padNotify}, 512)
	if err != nil || len(frags) < 2 {
		t.Fatalf("expected >=2 SKF fragments, got %d err=%v", len(frags), err)
	}
	// Out-of-order delivery: last fragment first, wait for completion on fragment 1.
	for i := len(frags) - 1; i >= 1; i-- {
		reply, err := peer.Handle(frags[i])
		if err != nil || reply.Packet != nil {
			t.Fatalf("intermediate fragment %d returned reply=%+v err=%v", i, reply, err)
		}
	}
	finalReply, err := peer.Handle(frags[0])
	if err != nil || len(finalReply.Packet) == 0 {
		t.Fatalf("final fragment failed: err=%v len=%d", err, len(finalReply.Packet))
	}
	if finalReply.AfterSend != nil {
		finalReply.AfterSend()
	}
	if len(pcscfs) != 1 || pcscfs[0] != "10.20.30.40" {
		t.Fatalf("unexpected updated P-CSCFs: %v", pcscfs)
	}

	// Conflicting fragmented MessageID 1 replay MUST be rejected.
	altFrags, err := ikev2.ProtectMessageFragmented(hdr, init.Keys, false, []ikev2.Payload{
		ikev2.NotifyWithZeroSPI(50000, bytes.Repeat([]byte{0xcd}, 700)),
	}, 512)
	if err != nil {
		t.Fatal(err)
	}
	var replayErr error
	for _, f := range altFrags {
		if _, err := peer.Handle(f); err != nil {
			replayErr = err
		}
	}
	if replayErr == nil {
		t.Fatal("conflicting SKF replay on same MessageID was accepted")
	}
}
