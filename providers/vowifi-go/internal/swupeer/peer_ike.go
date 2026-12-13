// SPDX-License-Identifier: AGPL-3.0-only

// Package swupeer handles authenticated peer-initiated IKEv2 requests
// (INFORMATIONAL DPD, P-CSCF restoration, DEVICE_IDENTITY, SA teardown, and
// CREATE_CHILD_SA refusal) for both the VoWiFi daemon and mobilevowifi.
package swupeer

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/outerudp"
)

const (
	// PeerPCSCFChangedCode matches vowifiipc.PeerPCSCFChanged without
	// introducing a reverse dependency from mobilevowifi on go-runtime/vowifiipc.
	PeerPCSCFChangedCode = "peer_pcscf_changed"

	DeviceIdentityNotify uint16 = 41101
	ResponseCacheMax            = 16
)

// AbortError is returned by default when Config.OnAbort is nil.
type AbortError struct {
	Code   string
	Detail string
}

func (e *AbortError) Error() string {
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

type Config struct {
	Init            ikev2.InitResult
	Profile         identity.Profile
	UpdatePCSCF     func([]string)
	OnAuthenticated func(time.Time)
	OnAbort         func(code, detail string) error
}

type cacheEntry struct {
	fingerprint [32]byte
	reply       outerudp.PeerReply
}

type Responder struct {
	onAuthenticated   func(time.Time)
	onAbort           func(code, detail string) error
	previous          *Responder
	previousUntil     time.Time
	retired           bool
	mu                sync.Mutex
	init              ikev2.InitResult
	profile           identity.Profile
	child             ikev2.ChildSAResult
	previousRemoteSPI []byte
	updatePCSCF       func([]string)
	cache             map[uint32]cacheEntry
	order             []uint32
	last              uint32
	seen              bool
	recoveryPending   bool
	reassembler       *ikev2.FragmentReassembler
}

func New(cfg Config) *Responder {
	return &Responder{
		init:            cfg.Init,
		profile:         cfg.Profile,
		updatePCSCF:     cfg.UpdatePCSCF,
		onAuthenticated: cfg.OnAuthenticated,
		onAbort:         cfg.OnAbort,
		cache:           make(map[uint32]cacheEntry),
		reassembler:     ikev2.NewFragmentReassembler(ikev2.MaxIKEFragments, ikev2.DefaultReassemblyTTL),
	}
}

func (peer *Responder) SetOnAuthenticated(fn func(time.Time)) {
	peer.mu.Lock()
	peer.onAuthenticated = fn
	peer.mu.Unlock()
}

func (peer *Responder) SetUpdatePCSCF(fn func([]string)) {
	peer.mu.Lock()
	peer.updatePCSCF = fn
	peer.mu.Unlock()
}

func (peer *Responder) SetChild(local, remote []byte) {
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.child.RemoteSPI) > 0 && !bytes.Equal(peer.child.RemoteSPI, remote) {
		peer.previousRemoteSPI = append([]byte(nil), peer.child.RemoteSPI...)
	}
	peer.child.LocalSPI = append([]byte(nil), local...)
	peer.child.RemoteSPI = append([]byte(nil), remote...)
}

func (peer *Responder) Child() ikev2.ChildSAResult {
	peer.mu.Lock()
	defer peer.mu.Unlock()
	return ikev2.ChildSAResult{
		LocalSPI:  append([]byte(nil), peer.child.LocalSPI...),
		RemoteSPI: append([]byte(nil), peer.child.RemoteSPI...),
	}
}

func (peer *Responder) CacheLen() int {
	peer.mu.Lock()
	defer peer.mu.Unlock()
	return len(peer.cache)
}

func (peer *Responder) ClearPrevious() {
	peer.mu.Lock()
	peer.previous = nil
	peer.previousUntil = time.Time{}
	peer.mu.Unlock()
}

// ExpirePreviousForTest marks any retired previous IKE SA as expired immediately.
func (peer *Responder) ExpirePreviousForTest() {
	peer.mu.Lock()
	if peer.previous != nil {
		peer.previousUntil = time.Now().Add(-time.Second)
	}
	peer.mu.Unlock()
}

func (peer *Responder) Handle(raw []byte) (outerudp.PeerReply, error) {
	peer.mu.Lock()
	header, err := ikev2.ParseHeader(raw)
	if peer.previous != nil && !peer.previousUntil.IsZero() && !time.Now().Before(peer.previousUntil) {
		peer.previous = nil
	}
	if err == nil && peer.previous != nil && header.InitiatorSPI == peer.previous.init.InitiatorSPI && header.ResponderSPI == peer.previous.init.ResponderSPI {
		previous := peer.previous
		peer.mu.Unlock()
		return previous.Handle(raw)
	}
	fresh := false
	defer func() {
		recorder, retired := peer.onAuthenticated, peer.retired
		peer.mu.Unlock()
		if fresh && !retired && recorder != nil {
			recorder(time.Now())
		}
	}()
	if err != nil || header.Version>>4 != 2 || header.Length != uint32(len(raw)) ||
		header.InitiatorSPI != peer.init.InitiatorSPI || header.ResponderSPI != peer.init.ResponderSPI ||
		header.Flags&(ikev2.FlagInitiator|ikev2.FlagResponse) != 0 {
		return outerudp.PeerReply{}, errors.New("peer IKE identity mismatch")
	}
	var digest [32]byte
	var inner []ikev2.Payload
	if header.NextPayload == ikev2.PayloadSKF {
		if peer.reassembler == nil {
			peer.reassembler = ikev2.NewFragmentReassembler(ikev2.MaxIKEFragments, ikev2.DefaultReassemblyTTL)
		}
		reassembled, complete, fragErr := peer.reassembler.AddFragment(raw, peer.init.Keys, false)
		if fragErr != nil {
			if errors.Is(fragErr, ikev2.ErrDuplicateEncryptedFragment) || errors.Is(fragErr, ikev2.ErrEncryptedFragmentIntegrity) {
				return outerudp.PeerReply{}, nil
			}
			return outerudp.PeerReply{}, errors.New("peer IKE authentication failed")
		}
		if !complete {
			return outerudp.PeerReply{}, nil
		}
		digest = reassembled.Digest
		inner = reassembled.Inner
	} else {
		digest = sha256.Sum256(raw)
	}
	if prior, ok := peer.cache[header.MessageID]; ok {
		if prior.fingerprint != digest {
			return outerudp.PeerReply{}, errors.New("peer IKE message ID reused")
		}
		reply := clonePeerReply(prior.reply)
		if peer.retired {
			if inner == nil {
				_, inner, err = ikev2.UnprotectMessage(raw, peer.init.Keys, false)
				if err != nil {
					return outerudp.PeerReply{}, errors.New("retired IKE request is not teardown")
				}
			}
			if header.ExchangeType != ikev2.ExchangeINFORMATIONAL {
				return outerudp.PeerReply{}, errors.New("retired IKE request is not teardown")
			}
			for _, p := range inner {
				if p.Type != ikev2.PayloadDelete {
					return outerudp.PeerReply{}, errors.New("retired IKE configuration request")
				}
			}
			reply.AfterSend = nil
			reply.Abort = nil
		}
		return reply, nil
	}
	if peer.seen && header.MessageID <= peer.last {
		return outerudp.PeerReply{}, errors.New("stale peer IKE request")
	}
	if inner == nil {
		_, inner, err = ikev2.UnprotectMessage(raw, peer.init.Keys, false)
		if err != nil {
			return outerudp.PeerReply{}, errors.New("peer IKE authentication failed")
		}
	}
	var payloads []ikev2.Payload
	var abort error
	var addresses []string
	var rebind bool
	if peer.retired {
		if header.ExchangeType != ikev2.ExchangeINFORMATIONAL {
			return outerudp.PeerReply{}, errors.New("retired IKE SA only accepts teardown")
		}
		for _, payload := range inner {
			if payload.Type != ikev2.PayloadDelete {
				return outerudp.PeerReply{}, errors.New("retired IKE SA cannot change current configuration")
			}
		}
	}
	switch header.ExchangeType {
	case ikev2.ExchangeINFORMATIONAL:
		if !peer.retired {
			payloads, addresses, abort, rebind, err = peer.informational(inner)
		}
	case ikev2.ExchangeCREATE_CHILD_SA:
		payloads = []ikev2.Payload{ikev2.NotifyWithZeroSPI(peer.classifyCreateChild(inner), nil)}
	default:
		err = errors.New("unsupported peer IKE exchange")
	}
	if err != nil {
		return outerudp.PeerReply{}, err
	}
	header.Flags = ikev2.FlagInitiator | ikev2.FlagResponse
	_, packet, err := ikev2.ProtectMessage(header, peer.init.Keys, true, payloads, nil)
	if err != nil {
		return outerudp.PeerReply{}, err
	}
	reply := outerudp.PeerReply{Packet: packet, Abort: abort}
	if rebind {
		reply.Abort = nil
	}
	if len(addresses) > 0 {
		var once sync.Once
		reply.AfterSend = func() {
			once.Do(func() {
				peer.mu.Lock()
				defer peer.mu.Unlock()
				if peer.init.InitiatorSPI != header.InitiatorSPI || peer.init.ResponderSPI != header.ResponderSPI {
					return
				}
				if peer.updatePCSCF != nil {
					peer.updatePCSCF(append([]string(nil), addresses...))
				}
				if rebind {
					peer.recoveryPending = true
				}
			})
		}
	}
	peer.cache[header.MessageID] = cacheEntry{fingerprint: digest, reply: reply}
	peer.order = append(peer.order, header.MessageID)
	if len(peer.order) > ResponseCacheMax {
		delete(peer.cache, peer.order[0])
		peer.order = peer.order[1:]
	}
	peer.last, peer.seen = header.MessageID, true
	fresh = true
	return clonePeerReply(reply), nil
}

func (peer *Responder) InstallIKE(previous, next ikev2.InitResult) error {
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if peer.init.InitiatorSPI != previous.InitiatorSPI || peer.init.ResponderSPI != previous.ResponderSPI ||
		next.InitiatorSPI == 0 || next.ResponderSPI == 0 || next.InitiatorSPI == previous.InitiatorSPI || next.ResponderSPI == previous.ResponderSPI {
		return errors.New("IKE cutover identity mismatch")
	}
	if peer.previous != nil && (peer.previousUntil.IsZero() || time.Now().Before(peer.previousUntil)) {
		return errors.New("previous IKE retirement still pending")
	}
	peer.previous = &Responder{
		init:        peer.init,
		profile:     peer.profile,
		child:       peer.child,
		cache:       peer.cache,
		order:       peer.order,
		last:        peer.last,
		seen:        peer.seen,
		retired:     true,
		onAbort:     peer.onAbort,
		reassembler: peer.reassembler,
	}
	peer.previousUntil = time.Time{}
	peer.init = next
	peer.cache = make(map[uint32]cacheEntry)
	peer.order = nil
	peer.last = 0
	peer.seen = false
	peer.reassembler = ikev2.NewFragmentReassembler(ikev2.MaxIKEFragments, ikev2.DefaultReassemblyTTL)
	return nil
}

func (peer *Responder) RetireIKE(previous ikev2.InitResult) {
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if peer.previous != nil && peer.previous.init.InitiatorSPI == previous.InitiatorSPI && peer.previous.init.ResponderSPI == previous.ResponderSPI {
		peer.previousUntil = time.Now().Add(5 * time.Second)
	}
}

func (peer *Responder) NeedsRebind() bool {
	if peer == nil {
		return false
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	return peer.recoveryPending
}

func (peer *Responder) abortError(code, detail string) error {
	if peer.onAbort != nil {
		return peer.onAbort(code, detail)
	}
	return &AbortError{Code: code, Detail: detail}
}

func (peer *Responder) classifyCreateChild(inner []ikev2.Payload) uint16 {
	var protocol uint8
	var rekey *ikev2.Notify
	for _, payload := range inner {
		switch payload.Type {
		case ikev2.PayloadSA:
			sa, err := ikev2.ParseSecurityAssociation(payload.Body)
			if err != nil || len(sa.Proposals) == 0 {
				return ikev2.NotifyNoProposalChosen
			}
			for _, proposal := range sa.Proposals {
				if protocol != 0 && protocol != proposal.ProtocolID {
					return ikev2.NotifyNoProposalChosen
				}
				protocol = proposal.ProtocolID
			}
		case ikev2.PayloadNotify:
			notify, err := ikev2.ParseNotify(payload.Body)
			if err != nil {
				return ikev2.NotifyNoProposalChosen
			}
			if notify.NotifyType == ikev2.NotifyRekeySA {
				if rekey != nil {
					return ikev2.NotifyInvalidSPI
				}
				rekey = &notify
			}
		}
	}
	if protocol != ikev2.ProtocolESP {
		return ikev2.NotifyNoProposalChosen
	}
	if rekey == nil {
		return ikev2.NotifyNoAdditionalSAs
	}
	if rekey.ProtocolID != ikev2.ProtocolESP || len(rekey.SPI) != 4 ||
		(!bytes.Equal(rekey.SPI, peer.child.RemoteSPI) && !bytes.Equal(rekey.SPI, peer.previousRemoteSPI)) {
		return ikev2.NotifyInvalidSPI
	}
	return ikev2.NotifyNoProposalChosen
}

func (peer *Responder) informational(inner []ikev2.Payload) ([]ikev2.Payload, []string, error, bool, error) {
	for _, payload := range inner {
		if payload.Critical && payload.Type != ikev2.PayloadNotify && payload.Type != ikev2.PayloadDelete && payload.Type != ikev2.PayloadCP {
			return []ikev2.Payload{ikev2.NotifyWithZeroSPI(ikev2.NotifyUnsupportedCriticalPayload, []byte{payload.Type})}, nil, nil, false, nil
		}
	}
	content, err := ikev2.ParseInformationalContent(inner)
	if err != nil {
		return nil, nil, nil, false, err
	}
	plan, err := ikev2.PlanInformationalRecovery(content, peer.child)
	if err != nil {
		return nil, nil, nil, false, err
	}
	payloads := plan.Response.Payloads
	var abort error
	if plan.DeleteIKE {
		return nil, nil, peer.abortError("peer_ike_deleted", "authenticated peer requested tunnel recovery"), false, nil
	}
	if plan.DeleteCurrentChild {
		ack, err := ikev2.ESPDeletePayload(peer.child.LocalSPI)
		if err != nil {
			return nil, nil, nil, false, err
		}
		payloads = append(payloads, ack)
		abort = peer.abortError("peer_child_deleted", "authenticated peer requested tunnel recovery")
	} else if plan.RecreateIKE || plan.RecreateChild || plan.Reauthenticate || plan.Action == ikev2.InformationalRecoveryAbort {
		abort = peer.abortError("peer_tunnel_recovery_requested", "authenticated peer requested tunnel recovery")
	}
	var addresses []string
	for _, payload := range inner {
		if payload.Type != ikev2.PayloadCP {
			continue
		}
		configuration, err := ikev2.ParseConfiguration(payload.Body)
		if err != nil || configuration.Type != ikev2.CFGRequest {
			return nil, nil, nil, false, errors.New("invalid peer configuration request")
		}
		reply := ikev2.Configuration{Type: ikev2.CFGReply}
		for _, attribute := range configuration.Attributes {
			reply.Attributes = append(reply.Attributes, ikev2.ConfigurationAttribute{Type: attribute.Type})
			if len(attribute.Value) == 0 {
				continue
			}
			if attribute.Type != ikev2.ConfigPCSCFIPv4Address && attribute.Type != ikev2.ConfigPCSCFIPv6Address {
				continue
			}
			if attribute.Type == ikev2.ConfigPCSCFIPv4Address && len(attribute.Value) != 4 || attribute.Type == ikev2.ConfigPCSCFIPv6Address && len(attribute.Value) != 16 {
				return nil, nil, nil, false, errors.New("invalid peer P-CSCF address length")
			}
			address, ok := netip.AddrFromSlice(attribute.Value)
			if !ok || !address.IsGlobalUnicast() || address.IsLoopback() {
				return nil, nil, nil, false, errors.New("invalid peer P-CSCF address")
			}
			addresses = append(addresses, address.String())
		}
		cp, err := ikev2.ConfigurationPayload(reply)
		if err != nil {
			return nil, nil, nil, false, err
		}
		payloads = append(payloads, cp)
	}
	rebind := false
	if len(addresses) > 0 {
		sort.SliceStable(addresses, func(i, j int) bool {
			return netip.MustParseAddr(addresses[i]).Is6() && !netip.MustParseAddr(addresses[j]).Is6()
		})
		if abort == nil {
			rebind = true
		}
	}
	for _, notify := range content.Notifies {
		if notify.NotifyType != DeviceIdentityNotify || len(notify.NotificationData) > 3 {
			continue
		}
		kind := byte(2)
		if len(notify.NotificationData) > 0 && notify.NotificationData[len(notify.NotificationData)-1] == 1 {
			kind = 1
		}
		data, err := peer.deviceIdentity(kind)
		if err != nil {
			return nil, nil, nil, false, err
		}
		payloads = append(payloads, ikev2.NotifyWithZeroSPI(DeviceIdentityNotify, data))
	}
	return payloads, addresses, abort, rebind, nil
}

func (peer *Responder) deviceIdentity(kind byte) ([]byte, error) {
	digits := peer.profile.IMEI
	if !exactDigits(digits, 15, 15) {
		return nil, errors.New("configured equipment identity unavailable")
	}
	if kind == 2 {
		digits = peer.profile.IMEISV
		if digits == "" {
			digits = peer.profile.IMEI[:14] + "00"
		}
		if !exactDigits(digits, 16, 16) {
			return nil, errors.New("configured software identity unavailable")
		}
	} else {
		digits += "F"
	}
	data := make([]byte, 11)
	binary.BigEndian.PutUint16(data, 9)
	data[2] = kind
	for i := 0; i < 8; i++ {
		low := digits[i*2] - '0'
		high := digits[i*2+1] - '0'
		if digits[i*2+1] == 'F' {
			high = 15
		}
		data[3+i] = low | (high << 4)
	}
	return data, nil
}

func clonePeerReply(reply outerudp.PeerReply) outerudp.PeerReply {
	reply.Packet = append([]byte(nil), reply.Packet...)
	return reply
}

func exactDigits(value string, minimum, maximum int) bool {
	if len(value) < minimum || len(value) > maximum {
		return false
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}
