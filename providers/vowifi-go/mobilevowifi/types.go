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
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/carriercompat"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swuruntime"
)

const (
	DefaultSampleRate    = 8000
	DefaultFrameSamples  = 160
	DefaultPCMFrameBytes = DefaultFrameSamples * 2
	DefaultMediaBufferMS = 200
	// DefaultTunnelMTU matches Core's proxiedProviderMTU (1280, RFC 8200 IPv6
	// minimum link MTU) so inner SIP/TCP segments never exceed outer path MTU
	// when encapsulated in IPsec ESP + NAT-T UDP + embedded proxy/VPN tunnels.
	DefaultTunnelMTU = 1280
)

var (
	ErrInvalidConfig              = errors.New("invalid mobile VoWiFi config")
	ErrNotRegistered              = errors.New("mobile VoWiFi is not registered")
	ErrAlreadyRunning             = errors.New("mobile VoWiFi is already running")
	ErrCallBusy                   = errors.New("mobile VoWiFi call already active")
	ErrCallNotFound               = errors.New("mobile VoWiFi call not found")
	ErrIncomingNotFound           = errors.New("mobile VoWiFi incoming call not found")
	ErrCallEndingUnknown          = errors.New("mobile VoWiFi previous call termination is unconfirmed")
	ErrCallTerminationUnconfirmed = errors.New("mobile VoWiFi call termination could not be confirmed")
)

type DialOutcomeState string

const (
	DialOutcomeAccepted            DialOutcomeState = "accepted"
	DialOutcomeRejected            DialOutcomeState = "rejected"
	DialOutcomeDispatchedUncertain DialOutcomeState = "dispatched_uncertain"
	DialOutcomeLocalPrecheckFailed DialOutcomeState = "local_precheck_failed"
)

type DialResult struct {
	CallID        string           `json:"call_id"`
	Outcome       DialOutcomeState `json:"outcome"`
	SIPCode       int              `json:"sip_code,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	RetryAfterMS  int64            `json:"retry_after_ms,omitempty"`
	EndingUnknown bool             `json:"ending_unknown,omitempty"`
}

type SMSSendOutcome struct {
	MessageID          string `json:"message_id"`
	PartsSubmitted     int    `json:"parts_submitted"`
	PartsTotal         int    `json:"parts_total"`
	State              string `json:"state"`
	DeliveryState      string `json:"delivery_state,omitempty"`
	PartialFailure     bool   `json:"partial_failure,omitempty"`
	PossiblyDispatched bool   `json:"possibly_dispatched,omitempty"`
}

// RegistrationError surfaces structured carrier holdoff and permanence signals
// so supervisors honor Retry-After and halt loops on permanent rejections.
type RegistrationError struct {
	Layer        string
	Code         string
	StatusCode   int
	RetryAfterMS int64
	Permanent    bool
	Err          error
}

func (e *RegistrationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *RegistrationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// AnswerOutcome captures the typed result of answering an incoming call so
// callers can distinguish confirmed pre-answer rejections or confirmed post-
// attach cleanup from ambiguous carrier-side outcomes (B6).
type AnswerOutcome struct {
	CallID  string `json:"call_id,omitempty"`
	Outcome string `json:"outcome"` // "accepted" | "pre_answer_failed" | "ended_after_attach_failure" | "ending_unknown"
}

// SupportedCodecs returns the list of audio codecs compiled into this binary.
func SupportedCodecs() []string {
	candidates := []media.Codec{media.CodecAMRWB, media.CodecAMR, media.CodecPCMA, media.CodecPCMU}
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if media.CodecSupported(c) {
			out = append(out, string(c))
		}
	}
	return out
}

// SelfTestCodecs verifies that AMR-WB, AMR-NB, PCMA, and PCMU are all compiled
// and pass real 20 ms PCM encode -> RTP -> PCM decode round-trips.
func SelfTestCodecs() error {
	required := []media.Codec{media.CodecAMRWB, media.CodecAMR, media.CodecPCMA, media.CodecPCMU}
	for _, c := range required {
		if err := media.SelfTestCodec(c); err != nil {
			return err
		}
	}
	return nil
}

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
	EventCallEndingUnknown EventKind = "call_ending_unknown"
	EventSMSReceived       EventKind = "sms_received"
	EventSMSDelivery       EventKind = "sms_delivery"
	EventError             EventKind = "error"
)

type Event struct {
	Kind           EventKind `json:"kind"`
	State          string    `json:"state,omitempty"`
	Code           string    `json:"code,omitempty"`
	Detail         string    `json:"detail,omitempty"`
	CallID         string    `json:"call_id,omitempty"`
	Caller         string    `json:"caller,omitempty"`
	Callee         string    `json:"callee,omitempty"`
	MessageID      string    `json:"message_id,omitempty"`
	Sender         string    `json:"sender,omitempty"`
	Recipient      string    `json:"recipient,omitempty"`
	Body           string    `json:"body,omitempty"`
	SIPCode        int       `json:"sip_code,omitempty"`
	RPCause        int       `json:"rp_cause,omitempty"`
	RetryAfterMS   int64     `json:"retry_after_ms,omitempty"`
	Permanent      bool      `json:"permanent,omitempty"`
	LocalIP        string    `json:"local_ip,omitempty"`
	PDNFamily      string    `json:"pdn_family,omitempty"`
	AssociatedURIs []string  `json:"associated_uris,omitempty"`
	ObservedAt     time.Time `json:"observed_at"`
}

type Config struct {
	LineID            string
	DeviceID          string
	TraceID           string
	CardID            string
	IMSI              string
	MCC               string
	MNC               string
	EFSPN             string
	EFGID1            string
	EFGID2            string
	HPLMN             string
	ICCID             string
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
	Codec             string // "AMR" (default), "AMR-WB", "PCMU", "PCMA"
	ProxyURL          string
	ProxyProfile      *clientproxy.Profile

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
	EndingCallID          string         `json:"ending_call_id,omitempty"`
	EndingUnknown         bool           `json:"ending_unknown,omitempty"`
	UncertainCallID       string         `json:"uncertain_call_id,omitempty"`
	PendingIncomingCallID string         `json:"pending_incoming_call_id,omitempty"`
	PendingCaller         string         `json:"pending_caller,omitempty"`
	RetryAfterMS          int64          `json:"retry_after_ms,omitempty"`
	PermanentFailure      bool           `json:"permanent_failure,omitempty"`
	LocalIP               string         `json:"local_ip,omitempty"`
	PDNFamily             string         `json:"pdn_family,omitempty"`
	EPDGAddress           string         `json:"epdg_address,omitempty"`
	AssociatedURIs        []string       `json:"associated_uris,omitempty"`
	Rekey                 *RekeyStatus   `json:"rekey,omitempty"`
	Health                *RuntimeHealth `json:"health,omitempty"`
}

// RequiresRecovery reports whether the current mobile VoWiFi status indicates a
// failed or degraded tunnel/IMS session that requires supervisor re-registration,
// mirroring vowifiipc.Snapshot.RequiresIdleRecovery.
func (s Status) RequiresRecovery() (bool, string) {
	switch strings.ToLower(strings.TrimSpace(s.State)) {
	case "failed":
		if strings.TrimSpace(s.Code) != "" {
			return true, strings.TrimSpace(s.Code)
		}
		return true, "runtime_failed"
	case "running":
		if !s.TunnelReady {
			if strings.TrimSpace(s.Code) != "" {
				return true, strings.TrimSpace(s.Code)
			}
			return true, "tunnel_unready"
		}
		if s.Health != nil && s.Health.DPDDead {
			return true, "dpd_dead"
		}
		if strings.TrimSpace(s.Code) == "peer_pcscf_changed" {
			return true, "peer_pcscf_changed"
		}
		if !s.IMSRegistered && (s.Health == nil || !s.Health.IMSRecovering) {
			if strings.TrimSpace(s.Code) != "" && strings.TrimSpace(s.Code) != "ready" {
				return true, strings.TrimSpace(s.Code)
			}
			return true, "ims_unregistered"
		}
		return false, ""
	default:
		return false, ""
	}
}

// CarrierCompatResult captures specificity-scored carrier profile defaults for
// the subscriber identity.
type CarrierCompatResult struct {
	ProfileName       string
	Score             int
	AccessNetworkInfo string
	AccessType        string
	UserEqualsPhone   bool
	IMSAPN            string
	PDNFamily         string
	SIPNetwork        string
	Codec             string
	UserAgent         string
	VisitedNetworkID  string
}

// ResolveCarrierCompat evaluates the embedded carrier compatibility database
// against SIM EF attributes (HPLMN, GID1, GID2, IMSI, ICCID, SPN) and PR #59
// GB/FR SIP defaults without mutating cfg.
func ResolveCarrierCompat(cfg Config) CarrierCompatResult {
	mcc := strings.TrimSpace(cfg.MCC)
	mnc := strings.TrimSpace(cfg.MNC)
	if (mcc == "" || mnc == "") && strings.TrimSpace(cfg.HPLMN) != "" {
		normalized := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(cfg.HPLMN), "-", ""), "/", "")
		if (len(normalized) == 5 || len(normalized) == 6) && swuruntime.ExactDigits(normalized, 5, 6) {
			if mcc == "" {
				mcc = normalized[:3]
			}
			if mnc == "" {
				mnc = normalized[3:]
			}
		}
	}
	profile := swuruntime.ResolveCarrierProfile(carriercompat.SIMIdentity{
		HomeMCC: mcc,
		HomeMNC: mnc,
		IMSI:    strings.TrimSpace(cfg.IMSI),
		ICCID:   strings.TrimSpace(cfg.ICCID),
		SPN:     strings.TrimSpace(cfg.EFSPN),
		GID1:    strings.TrimSpace(cfg.EFGID1),
		GID2:    strings.TrimSpace(cfg.EFGID2),
		CardID:  strings.TrimSpace(cfg.CardID),
	})
	codec := ""
	for _, c := range profile.VoiceCodecs {
		if parsed, err := swuruntime.ParseCodec(c); err == nil {
			codec = parsed
			break
		}
	}
	return CarrierCompatResult{
		ProfileName:       profile.ID,
		Score:             profile.Score,
		AccessNetworkInfo: profile.AccessNetworkInfo,
		AccessType:        profile.AccessType,
		UserEqualsPhone:   profile.UserEqualsPhone,
		IMSAPN:            profile.IMSAPN,
		PDNFamily:         profile.PDNFamily,
		SIPNetwork:        profile.SIPNetwork,
		Codec:             codec,
		UserAgent:         profile.UserAgent,
		VisitedNetworkID:  profile.VisitedNetworkID,
	}
}

// ApplyCarrierCompat populates unset Config fields from ResolveCarrierCompat
// while preserving every explicit user override.
func ApplyCarrierCompat(cfg Config) Config {
	compat := ResolveCarrierCompat(cfg)
	if strings.TrimSpace(cfg.AccessNetworkInfo) == "" && compat.AccessNetworkInfo != "" {
		cfg.AccessNetworkInfo = compat.AccessNetworkInfo
	}
	if strings.TrimSpace(cfg.AccessType) == "" && compat.AccessType != "" {
		cfg.AccessType = compat.AccessType
	}
	if strings.TrimSpace(cfg.IMSAPN) == "" && compat.IMSAPN != "" {
		cfg.IMSAPN = compat.IMSAPN
	}
	if strings.TrimSpace(cfg.PDNFamily) == "" && compat.PDNFamily != "" {
		cfg.PDNFamily = compat.PDNFamily
	}
	if strings.TrimSpace(cfg.SIPNetwork) == "" && compat.SIPNetwork != "" {
		cfg.SIPNetwork = compat.SIPNetwork
	}
	if strings.TrimSpace(cfg.Codec) == "" && compat.Codec != "" {
		cfg.Codec = compat.Codec
	}
	if strings.TrimSpace(cfg.UserAgent) == "" && compat.UserAgent != "" {
		cfg.UserAgent = compat.UserAgent
	}
	if strings.TrimSpace(cfg.VisitedNetworkID) == "" && compat.VisitedNetworkID != "" {
		cfg.VisitedNetworkID = compat.VisitedNetworkID
	}
	if !cfg.UserEqualsPhone && compat.UserEqualsPhone {
		cfg.UserEqualsPhone = true
	}
	return cfg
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
