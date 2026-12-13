// SPDX-License-Identifier: AGPL-3.0-only

// Package swuruntime provides the shared SWu tunnel bootstrap, identity/carrier
// profile preparation, IKE initialization with legacy fallback, and IMS
// registration/call-recovery state owner shared by internal/service and mobilevowifi.
package swuruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	upstreamswu "github.com/boa-z/vowifi-go/engine/swu"
	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/simauth"
)

type IdentityConfig struct {
	DeviceID         string
	Profile          identity.Profile
	EPDGAddress      string
	PCSCF            []string
	ObservedPCSCF    []string
	IMPI             string
	IMPU             string
	IMSDomain        string
	AKAAppPreference string
}

// DeriveEPDGFQDN returns the standard 3GPP ePDG FQDN for the given MCC/MNC.
func DeriveEPDGFQDN(mcc, mnc string) (string, error) {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	if !ExactDigits(mcc, 3, 3) || !ExactDigits(mnc, 2, 3) {
		return "", fmt.Errorf("invalid MCC/MNC %q/%q", mcc, mnc)
	}
	return fmt.Sprintf("epdg.epc.mnc%s.mcc%s.pub.3gppnetwork.org", LeftPadDigits(mnc, 3), mcc), nil
}

// ApplyCarrierSIPDefaults synthesizes deterministic locally-administered
// P-Access-Network-Info and AccessType defaults for MCC 234/235 (GB) and
// MCC 208 MNC 15 (FR), matching PR #59 without mutating explicit overrides.
func ApplyCarrierSIPDefaults(mcc, mnc, imsi, cardID string) (pani string, accessType string) {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	imsi = strings.TrimSpace(imsi)
	cardID = strings.TrimSpace(cardID)
	if mcc == "" && ExactDigits(imsi, 5, 18) {
		mcc = imsi[:3]
	}
	if ExactDigits(mcc, 1, 3) && len(mcc) < 3 {
		mcc = LeftPadDigits(mcc, 3)
	}
	if mnc == "" && ExactDigits(imsi, 5, 18) {
		switch {
		case mcc == "234" && strings.HasPrefix(imsi, "23410"):
			mnc = "10"
		case mcc == "208" && strings.HasPrefix(imsi, "20815"):
			mnc = "15"
		}
	}
	shortMNC := ""
	if ExactDigits(mnc, 1, 3) {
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
	seed := FirstNonEmpty(cardID, imsi, plmnSeed)
	sum := sha256.Sum256([]byte("mdd-pani:" + seed))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	return fmt.Sprintf("IEEE-802.11; i-wlan-node-id=\"%02x%02x%02x%02x%02x%02x\";country=%s",
		node[0], node[1], node[2], node[3], node[4], node[5], country), accessType
}

// PrepareIdentity validates and prepares SIM/IMS identity and ePDG/P-CSCF
// targets, enforcing full IMPI/IMPU/IMSDomain coherence and AKAAppPreference.
func PrepareIdentity(cfg IdentityConfig) (identity.PreparedSession, error) {
	prepared, err := identity.PrepareStart(identity.PrepareStartInput{
		DeviceID:            cfg.DeviceID,
		Profile:             cfg.Profile,
		RuntimeEPDGOverride: cfg.EPDGAddress,
	})
	if err != nil {
		return identity.PreparedSession{}, err
	}
	if len(cfg.PCSCF) > 0 {
		prepared.PCSCFFQDNs = CleanStrings(cfg.PCSCF)
		if len(prepared.PCSCFFQDNs) == 0 {
			return identity.PreparedSession{}, errors.New("explicit P-CSCF list is empty")
		}
	} else if len(cfg.ObservedPCSCF) > 0 {
		if cleaned := CleanStrings(cfg.ObservedPCSCF); len(cleaned) > 0 {
			prepared.PCSCFFQDNs = cleaned
		}
	}
	if cfg.IMPI != "" || cfg.IMPU != "" || cfg.IMSDomain != "" {
		if strings.TrimSpace(cfg.IMPI) == "" || strings.TrimSpace(cfg.IMPU) == "" || strings.TrimSpace(cfg.IMSDomain) == "" {
			return identity.PreparedSession{}, errors.New("explicit IMS identity must include IMPI, IMPU, and domain")
		}
		prepared.IMSIdentity = identity.IMSIdentityResolution{
			RequestedSource:  identity.IMSIdentitySourceProfile,
			ActualSource:     identity.IMSIdentitySourceProfile,
			AKAAppPreference: strings.TrimSpace(cfg.AKAAppPreference),
			Applied:          true,
			IMPI:             strings.TrimSpace(cfg.IMPI),
			IMPU:             strings.TrimSpace(cfg.IMPU),
			Domain:           strings.TrimSpace(cfg.IMSDomain),
		}
		if prepared.IMSIdentity.AKAAppPreference == "" {
			prepared.IMSIdentity.AKAAppPreference = identity.AKAAppPreferenceUSIM
		}
	}
	if preference := strings.TrimSpace(cfg.AKAAppPreference); preference != "" {
		switch preference {
		case identity.AKAAppPreferenceUSIM, identity.AKAAppPreferenceAuto,
			identity.AKAAppPreferenceISIM, identity.AKAAppPreferenceISIMStrict:
			prepared.IMSIdentity.AKAAppPreference = preference
		default:
			return identity.PreparedSession{}, fmt.Errorf("unsupported AKA application preference %q", preference)
		}
	}
	if strings.TrimSpace(prepared.EPDGAddr) == "" {
		return identity.PreparedSession{}, errors.New("ePDG address is empty")
	}
	return prepared, nil
}

func PDNFamilyOrder(mode, mcc, mnc string) []string {
	if mode != "auto" {
		return []string{mode}
	}
	preferred := map[string]string{
		"302-220": "v6",
		"234-15":  "dual",
		"234-30":  "v6",
		"234-33":  "v6",
	}
	keys := []string{
		mcc + "-" + mnc,
		LeftPadDigits(mcc, 3) + "-" + LeftPadDigits(mnc, 3),
		mcc + "-" + strings.TrimLeft(mnc, "0"),
	}
	order := make([]string, 0, 3)
	for _, key := range keys {
		if value := preferred[key]; value != "" {
			order = append(order, value)
			break
		}
	}
	for _, value := range []string{"v6", "dual", "v4"} {
		found := false
		for _, existing := range order {
			found = found || existing == value
		}
		if !found {
			order = append(order, value)
		}
	}
	return order
}

func PDNAttempt(mode, mcc, mnc string, attempt uint64) (string, uint64) {
	order := PDNFamilyOrder(mode, mcc, mnc)
	return order[attempt%uint64(len(order))], attempt / uint64(len(order))
}

func ResponderIdentity(apn, mode, mcc, mnc string) string {
	apn = strings.ToLower(strings.TrimSpace(apn))
	if mode != "fqdn" {
		return apn
	}
	return fmt.Sprintf("%s.apn.epc.mnc%s.mcc%s.pub.3gppnetwork.org", apn, LeftPadDigits(mnc, 3), LeftPadDigits(mcc, 3))
}

func SWUPDNConfiguration(family string) (ikev2.Configuration, ikev2.TrafficSelectors) {
	switch family {
	case "v4":
		return ikev2.SWuIPv4ConfigurationRequest(), ikev2.IPv4AnyTrafficSelectors()
	case "dual":
		return ikev2.SWuDualStackConfigurationRequest(), ikev2.DualStackAnyTrafficSelectors()
	default:
		return ikev2.SWuIPv6ConfigurationRequest(), ikev2.IPv6AnyTrafficSelectors()
	}
}

// SWUIKEProposalForDH mirrors the already deployed strongSwan compatibility
// set without carrier-specific identifiers. Modern group 14 is always tried
// first; group 2 is passed only by RunSWUIKEInit's bounded fallback.
func SWUIKEProposalForDH(group uint16) ikev2.SecurityAssociation {
	proposal := func(number uint8, bits, prf, integrity uint16) ikev2.Proposal {
		return ikev2.Proposal{
			Number:     number,
			ProtocolID: ikev2.ProtocolIKE,
			Transforms: []ikev2.Transform{
				{Type: ikev2.TransformENCR, ID: ikev2.ENCR_AES_CBC, Attributes: []ikev2.TransformAttribute{ikev2.KeyLengthAttribute(bits)}},
				{Type: ikev2.TransformPRF, ID: prf},
				{Type: ikev2.TransformINTEG, ID: integrity},
				{Type: ikev2.TransformDHRGroup, ID: group},
			},
		}
	}
	return ikev2.SecurityAssociation{Proposals: []ikev2.Proposal{
		proposal(1, 256, ikev2.PRF_HMAC_SHA2_256, ikev2.INTEG_HMAC_SHA2_256_128),
		proposal(2, 128, ikev2.PRF_HMAC_SHA2_256, ikev2.INTEG_HMAC_SHA2_256_128),
		proposal(3, 256, ikev2.PRF_HMAC_SHA1, ikev2.INTEG_HMAC_SHA1_96),
		proposal(4, 128, ikev2.PRF_HMAC_SHA1, ikev2.INTEG_HMAC_SHA1_96),
	}}
}

func RunSWUIKEInit(ctx context.Context, config ikev2.InitConfig) (ikev2.InitResult, error) {
	return RunSWUIKEInitWith(ctx, config, ikev2.RunIKE_SA_INIT)
}

func RunSWUIKEInitWith(ctx context.Context, config ikev2.InitConfig, run upstreamswu.IKEInitRunner) (ikev2.InitResult, error) {
	result, err := run(ctx, config)
	if err == nil || !ShouldFallbackLegacyIKE(err) {
		return result, err
	}
	legacy := config
	legacy.SA = SWUIKEProposalForDH(ikev2.DHGroup1024BitMODP)
	// A retry is a new IKE_SA_INIT exchange, not a replay with the rejected
	// SPI, nonce or key-exchange material.
	legacy.InitiatorSPI = 0
	legacy.NonceI = nil
	legacy.X25519PrivateKey = nil
	result, fallbackErr := run(ctx, legacy)
	if fallbackErr != nil {
		return ikev2.InitResult{}, errors.Join(err, fmt.Errorf("legacy MODP-1024 IKE fallback failed: %w", fallbackErr))
	}
	return result, nil
}

func ShouldFallbackLegacyIKE(err error) bool {
	if errors.Is(err, ikev2.ErrNotifyNoProposalChosen) {
		return true
	}
	group, ok, parseErr := ikev2.InvalidKEPayloadAlternativeGroupFromError(err)
	return parseErr == nil && ok && group == ikev2.DHGroup1024BitMODP
}

func ContactUser(lineID, deviceID, traceID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(lineID) + "\x00" + strings.TrimSpace(deviceID) + "\x00" + strings.TrimSpace(traceID)))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func ParseDNS(values []string) ([]netip.Addr, error) {
	out := make([]netip.Addr, 0, len(values))
	for _, value := range values {
		address, err := netip.ParseAddr(strings.TrimSpace(value))
		if err != nil || address.IsUnspecified() {
			return nil, fmt.Errorf("invalid inner DNS address %q", value)
		}
		out = append(out, address)
	}
	return out, nil
}

func CleanStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func CloseBounded(timeout time.Duration, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return fn(ctx)
}

func ParseCodec(value string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "", "AMR", "AMR-NB":
		return "AMR", nil
	case "PCMU":
		return "PCMU", nil
	case "PCMA":
		return "PCMA", nil
	default:
		return "", fmt.Errorf("unsupported codec %q", value)
	}
}

func LeftPadDigits(value string, width int) string {
	value = strings.TrimSpace(value)
	for len(value) < width {
		value = "0" + value
	}
	return value
}

func ExactDigits(value string, minimum, maximum int) bool {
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

func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

type KnownSIM struct {
	provider *simauth.AKAHostProvider
	imsi     string
}

func NewKnownSIM(provider *simauth.AKAHostProvider, imsi string) *KnownSIM {
	return &KnownSIM{provider: provider, imsi: imsi}
}

func (sim *KnownSIM) GetIMSI() (string, error) { return sim.imsi, nil }
func (sim *KnownSIM) CalculateAKA(rand16, autn16 []byte) (simauth.AKAResult, error) {
	return sim.provider.CalculateAKA(rand16, autn16)
}
func (sim *KnownSIM) CalculateAKAWithPreference(rand16, autn16 []byte, preference string) (simauth.AKAResult, error) {
	return sim.provider.CalculateAKAWithPreference(rand16, autn16, preference)
}
func (*KnownSIM) Close() error { return nil }
