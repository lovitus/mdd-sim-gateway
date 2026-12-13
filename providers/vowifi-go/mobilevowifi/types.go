// SPDX-License-Identifier: AGPL-3.0-only

// Package mobilevowifi provides a narrow, Android-friendly public Go facade
// over vowifi-go's internal SWu, userspace netstack, IMS registration, RTP/AMR-NB
// media, and SIP SMS engines without exposing internal packages outside the module.
package mobilevowifi

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swuruntime"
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

type RekeyStatus struct {
	Enabled       bool       `json:"enabled"`
	PeriodMinutes int        `json:"period_minutes"`
	Code          string     `json:"code"`
	RetryAt       *time.Time `json:"retry_at,omitempty"`
}

type RuntimeHealth struct {
	LastInboundAt      *time.Time `json:"last_inbound_at,omitempty"`
	LastDPDSuccessAt   *time.Time `json:"last_dpd_success_at,omitempty"`
	DPDEnabled         bool       `json:"dpd_enabled"`
	DPDDead            bool       `json:"dpd_dead"`
	MissedDPDProbes    int        `json:"missed_dpd_probes"`
	IMSRegistered      bool       `json:"ims_registered"`
	IMSExpiresAt       *time.Time `json:"ims_expires_at,omitempty"`
	IMSStatusCode      int        `json:"ims_status_code"`
	IMSFailureCode     string     `json:"ims_failure_code,omitempty"`
	IMSFailures        int        `json:"ims_failures"`
	IMSRecovering      bool       `json:"ims_recovering"`
	IMSNextAttemptAt   *time.Time `json:"ims_next_attempt_at,omitempty"`
	IMSRetryAfterUntil *time.Time `json:"ims_retry_after_until,omitempty"`
}

type Status struct {
	State                 string         `json:"state"`
	Code                  string         `json:"code,omitempty"`
	FailedLayer           string         `json:"failed_layer,omitempty"`
	FailureDetail         string         `json:"failure_detail,omitempty"`
	TunnelReady           bool           `json:"tunnel_ready"`
	IMSRegistered         bool           `json:"ims_registered"`
	VoiceAvailable        bool           `json:"voice_available"`
	MessagingAvailable    bool           `json:"messaging_available"`
	ActiveCallID          string         `json:"active_call_id,omitempty"`
	PendingIncomingCallID string         `json:"pending_incoming_call_id,omitempty"`
	PendingCaller         string         `json:"pending_caller,omitempty"`
	LocalIP               string         `json:"local_ip,omitempty"`
	PDNFamily             string         `json:"pdn_family,omitempty"`
	EPDGAddress           string         `json:"epdg_address,omitempty"`
	Rekey                 *RekeyStatus   `json:"rekey,omitempty"`
	Health                *RuntimeHealth `json:"health,omitempty"`
}

// DeriveEPDGFQDN returns the standard 3GPP ePDG FQDN for the given MCC/MNC.
func DeriveEPDGFQDN(mcc, mnc string) (string, error) {
	fqdn, err := swuruntime.DeriveEPDGFQDN(mcc, mnc)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	return fqdn, nil
}

// ApplyCarrierSIPDefaults synthesizes deterministic locally-administered
// P-Access-Network-Info and AccessType defaults for MCC 234/235 (GB) and
// MCC 208 MNC 15 (FR), matching PR #59 without mutating explicit overrides.
func ApplyCarrierSIPDefaults(mcc, mnc, imsi, cardID string) (pani string, accessType string) {
	return swuruntime.ApplyCarrierSIPDefaults(mcc, mnc, imsi, cardID)
}
