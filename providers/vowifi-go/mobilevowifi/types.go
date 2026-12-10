// SPDX-License-Identifier: AGPL-3.0-only

// Package mobilevowifi provides a narrow, Android-friendly public Go facade
// over vowifi-go's internal SWu, userspace netstack, IMS registration, RTP/AMR-NB
// media, and SIP SMS engines without exposing internal packages outside the module.
package mobilevowifi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

const (
	DefaultSampleRate    = 8000
	DefaultFrameSamples  = 160
	DefaultPCMFrameBytes = DefaultFrameSamples * 2
	DefaultMediaBufferMS = 200
)

var (
	ErrInvalidConfig    = errors.New("invalid mobile VoWiFi config")
	ErrNotRegistered    = errors.New("mobile VoWiFi is not registered")
	ErrAlreadyRunning   = errors.New("mobile VoWiFi is already running")
	ErrCallBusy         = errors.New("mobile VoWiFi call already active")
	ErrCallNotFound     = errors.New("mobile VoWiFi call not found")
	ErrIncomingNotFound = errors.New("mobile VoWiFi incoming call not found")
)

// AKAResult holds 3GPP USIM/ISIM AKA authentication vectors.
type AKAResult struct {
	RES  []byte
	CK   []byte
	IK   []byte
	AUTS []byte
}

// SIMAKAAuthenticator performs local USIM/ISIM AKA challenges over APDU.
type SIMAKAAuthenticator interface {
	AuthenticateAKA(app string, rand16, autn16 []byte) (AKAResult, error)
}

// ResolveContextFunc resolves hostnames on the Android host network.
type ResolveContextFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

// AudioHandler receives negotiated call audio format and decoded downlink PCM frames.
type AudioHandler interface {
	OnAudioFormat(sampleRate int, channels int)
	OnDownlinkPCM(pcm []byte)
}

type EventKind string

const (
	EventRegistrationState EventKind = "registration_state"
	EventIncomingCall      EventKind = "incoming_call"
	EventCallActive        EventKind = "call_active"
	EventCallEnded         EventKind = "call_ended"
	EventSMSReceived       EventKind = "sms_received"
	EventSMSDelivery       EventKind = "sms_delivery"
	EventError             EventKind = "error"
)

type Event struct {
	Kind       EventKind `json:"kind"`
	State      string    `json:"state,omitempty"`
	Code       string    `json:"code,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	CallID     string    `json:"call_id,omitempty"`
	Caller     string    `json:"caller,omitempty"`
	Callee     string    `json:"callee,omitempty"`
	MessageID  string    `json:"message_id,omitempty"`
	Sender     string    `json:"sender,omitempty"`
	Recipient  string    `json:"recipient,omitempty"`
	Body       string    `json:"body,omitempty"`
	SIPCode    int       `json:"sip_code,omitempty"`
	RPCause    int       `json:"rp_cause,omitempty"`
	LocalIP    string    `json:"local_ip,omitempty"`
	PDNFamily  string    `json:"pdn_family,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

type Config struct {
	LineID            string
	DeviceID          string
	TraceID           string
	CardID            string
	IMSI              string
	MCC               string
	MNC               string
	IMEI              string
	SMSC              string
	EPDGAddress       string
	PCSCF             []string
	IMSAPN            string
	IDRMode           string
	PDNFamily         string
	IMPI              string
	IMPU              string
	IMSDomain         string
	AKAAppPreference  string
	UserAgent         string
	AccessNetworkInfo string
	VisitedNetworkID  string
	AccessType        string
	UserEqualsPhone   bool
	SIPNetwork        string
	SIPServer         string
	SIPExpires        int
	RekeyMinutes      int
	IKERekeyMinutes   int
	MTU               int
	IKETimeout        time.Duration
	SIPTimeout        time.Duration
	CloseTimeout      time.Duration
	MediaBufferMS     int
	Codec             string // "AMR" (default), "PCMU", "PCMA"

	SIMAuth        SIMAKAAuthenticator
	ResolveContext ResolveContextFunc
	OnEvent        func(Event)
	Audio          AudioHandler
}

type Status struct {
	State                 string `json:"state"`
	Code                  string `json:"code,omitempty"`
	FailedLayer           string `json:"failed_layer,omitempty"`
	FailureDetail         string `json:"failure_detail,omitempty"`
	TunnelReady           bool   `json:"tunnel_ready"`
	IMSRegistered         bool   `json:"ims_registered"`
	VoiceAvailable        bool   `json:"voice_available"`
	MessagingAvailable    bool   `json:"messaging_available"`
	ActiveCallID          string `json:"active_call_id,omitempty"`
	PendingIncomingCallID string `json:"pending_incoming_call_id,omitempty"`
	PendingCaller         string `json:"pending_caller,omitempty"`
	LocalIP               string `json:"local_ip,omitempty"`
	PDNFamily             string `json:"pdn_family,omitempty"`
	EPDGAddress           string `json:"epdg_address,omitempty"`
}

// DeriveEPDGFQDN returns the standard 3GPP ePDG FQDN for the given MCC/MNC.
func DeriveEPDGFQDN(mcc, mnc string) (string, error) {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	if !exactDigits(mcc, 3, 3) || !exactDigits(mnc, 2, 3) {
		return "", fmt.Errorf("%w: invalid MCC/MNC %q/%q", ErrInvalidConfig, mcc, mnc)
	}
	return fmt.Sprintf("epdg.epc.mnc%s.mcc%s.pub.3gppnetwork.org", leftPadDigits(mnc, 3), mcc), nil
}

// ApplyCarrierSIPDefaults synthesizes deterministic locally-administered
// P-Access-Network-Info and AccessType defaults for MCC 234/235 (GB) and
// MCC 208 MNC 15 (FR), matching PR #59 without mutating explicit overrides.
func ApplyCarrierSIPDefaults(mcc, mnc, imsi, cardID string) (pani string, accessType string) {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	imsi = strings.TrimSpace(imsi)
	cardID = strings.TrimSpace(cardID)
	if mcc == "" && exactDigits(imsi, 5, 18) {
		mcc = imsi[:3]
	}
	if exactDigits(mcc, 1, 3) && len(mcc) < 3 {
		mcc = leftPadDigits(mcc, 3)
	}
	if mnc == "" && exactDigits(imsi, 5, 18) {
		switch {
		case mcc == "234" && strings.HasPrefix(imsi, "23410"):
			mnc = "10"
		case mcc == "208" && strings.HasPrefix(imsi, "20815"):
			mnc = "15"
		}
	}
	shortMNC := ""
	if exactDigits(mnc, 1, 3) {
		shortMNC = strings.TrimLeft(mnc, "0")
		if shortMNC == "" {
			shortMNC = "0"
		}
	}
	var country string
	switch {
	case mcc == "234" || mcc == "235":
		country = "GB"
		accessType = "wlan1"
	case mcc == "208" && shortMNC == "15":
		country = "FR"
		accessType = "wlan1"
	default:
		return "", ""
	}
	plmnSeed := mcc
	if shortMNC != "" {
		plmnSeed = mcc + "-" + shortMNC
	}
	seed := firstNonEmpty(cardID, imsi, plmnSeed)
	sum := sha256.Sum256([]byte("mdd-pani:" + seed))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	return fmt.Sprintf("IEEE-802.11; i-wlan-node-id=\"%02x%02x%02x%02x%02x%02x\";country=%s",
		node[0], node[1], node[2], node[3], node[4], node[5], country), accessType
}

func leftPadDigits(value string, width int) string {
	value = strings.TrimSpace(value)
	for len(value) < width {
		value = "0" + value
	}
	return value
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

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
