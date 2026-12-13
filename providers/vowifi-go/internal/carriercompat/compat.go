// SPDX-License-Identifier: AGPL-3.0-only

// Package carriercompat implements specificity-scored carrier profile
// resolution over the embedded carrier-bundle rule database and GeoDNS
// EDNS0 client-subnet defaults, while preserving PR #59 GB/FR SIP defaults.
package carriercompat

import (
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	SchemaVersion      = 1
	ProfileStandard    = "standard-3gpp"
	IKEProposalModern  = "modern"
	IKEProposalLegacy  = "legacy-sha1-modp1024"
	IMSProfileStandard = "standard"
)

// SIMIdentity identifies a subscriber card for specificity-scored carrier matching.
type SIMIdentity struct {
	HomeMCC string
	HomeMNC string
	IMSI    string
	ICCID   string
	SPN     string
	GID1    string
	GID2    string
	CardID  string
}

// CarrierProfile contains carrier interoperability defaults resolved from
// embedded carrier-bundle rules and 3GPP country rules.
type CarrierProfile struct {
	ID                        string
	Score                     int
	MatchSource               string
	RouteMCC                  string
	RouteMNC                  string
	EPDGHostname              string
	IKEProposal               string
	AdvertiseEAPOnly          bool
	IMSTransport              string
	IMSAPN                    string
	PDNFamily                 string
	SIPNetwork                string
	IMSIPSecEncryption        string
	AccessNetworkInfo         string
	AccessType                string
	PANIEnabled               *bool
	PANICountry               string
	UserAgent                 string
	DialURIScheme             string
	UserEqualsPhone           bool
	VoiceCodecs               []string
	ContactFormat             string
	ContactExtraTags          []string
	VisitedNetworkID          string
	AllowDeferredResponderAuth bool
}

type profileDocument struct {
	Version  int           `json:"version"`
	Profiles []profileRule `json:"profiles"`
}

type profileRule struct {
	ID       string         `json:"id"`
	Match    profileMatch   `json:"match"`
	MatchAny []profileMatch `json:"match_any,omitempty"`
	Route    profileRoute   `json:"route"`
	EPDG     profileEPDG    `json:"epdg"`
	IKE      profileIKE     `json:"ike"`
	IMS      profileIMS     `json:"ims"`
}

type profileMatch struct {
	HomePLMNs     []string `json:"home_plmns,omitempty"`
	IMSIPrefixes  []string `json:"imsi_prefixes,omitempty"`
	ICCIDPrefixes []string `json:"iccid_prefixes,omitempty"`
	SPNs          []string `json:"spns,omitempty"`
	GID1Prefixes  []string `json:"gid1_prefixes,omitempty"`
	GID2Prefixes  []string `json:"gid2_prefixes,omitempty"`
}

type profileRoute struct {
	MCC string `json:"mcc,omitempty"`
	MNC string `json:"mnc,omitempty"`
}

type profileEPDG struct {
	Hostname        string   `json:"hostname,omitempty"`
	DNSHosts        []string `json:"dns_hosts,omitempty"`
	DNSClientSubnet string   `json:"dns_client_subnet,omitempty"`
}

type profileIKE struct {
	Proposal                   string `json:"proposal,omitempty"`
	AdvertiseEAPOnly           *bool  `json:"advertise_eap_only,omitempty"`
	AllowDeferredResponderAuth *bool  `json:"allow_deferred_responder_auth,omitempty"`
}

type profileIMS struct {
	Transport          string                 `json:"transport,omitempty"`
	IPSecEncryption    string                 `json:"ipsec_encryption,omitempty"`
	IMSAPN             string                 `json:"ims_apn,omitempty"`
	PDNFamily          string                 `json:"pdn_family,omitempty"`
	SIPNetwork         string                 `json:"sip_network,omitempty"`
	PANIEnabled        *bool                  `json:"pani_enabled,omitempty"`
	PANICountry        string                 `json:"pani_country,omitempty"`
	UserAgent          string                 `json:"user_agent,omitempty"`
	DialURIScheme      string                 `json:"dial_uri_scheme,omitempty"`
	UserEqPhone        *bool                  `json:"user_eq_phone,omitempty"`
	VoiceCodecs        []string               `json:"voice_codecs,omitempty"`
	RegisterOptions    profileRegisterOptions `json:"register_options"`
}

type profileRegisterOptions struct {
	ContactFormat     string   `json:"contact_format,omitempty"`
	ContactExtraTags  []string `json:"contact_extra_tags,omitempty"`
	PVisitedNetworkID string   `json:"p_visited_network_id,omitempty"`
}

//go:embed carrier_profiles.json
var embeddedProfilesJSON []byte

var builtinRules = mustLoadProfiles(embeddedProfilesJSON)

func mustLoadProfiles(encoded []byte) []profileRule {
	rules, err := loadProfiles(encoded)
	if err != nil {
		panic("carriercompat: invalid embedded carrier profiles: " + err.Error())
	}
	return rules
}

func loadProfiles(encoded []byte) ([]profileRule, error) {
	var doc profileDocument
	if err := json.Unmarshal(encoded, &doc); err != nil {
		return nil, err
	}
	if doc.Version != SchemaVersion {
		return nil, fmt.Errorf("unsupported carrier profile version %d", doc.Version)
	}
	seen := make(map[string]struct{}, len(doc.Profiles))
	for i := range doc.Profiles {
		r := &doc.Profiles[i]
		r.ID = strings.TrimSpace(r.ID)
		if r.ID == "" {
			return nil, fmt.Errorf("carrier profile %d ID is empty", i)
		}
		if _, dup := seen[r.ID]; dup {
			return nil, errors.New("duplicate carrier profile " + r.ID)
		}
		seen[r.ID] = struct{}{}
	}
	return doc.Profiles, nil
}

// BuiltinProfileCount returns the number of embedded carrier-bundle rules.
func BuiltinProfileCount() int {
	return len(builtinRules)
}

func defaultProfile() CarrierProfile {
	return CarrierProfile{
		ID:                 ProfileStandard,
		Score:              0,
		MatchSource:        "standard",
		IKEProposal:        IKEProposalModern,
		AdvertiseEAPOnly:   true,
		IMSIPSecEncryption: "aes-cbc",
		DialURIScheme:      "tel",
	}
}

// ResolveCarrierProfile resolves the highest-specificity built-in carrier
// profile matching identity, layered with deterministic PR #59 GB/FR SIP
// defaults when applicable.
func ResolveCarrierProfile(identity SIMIdentity) CarrierProfile {
	normalized := normalizeIdentity(identity)
	resolved := resolveRules(builtinRules, normalized)
	applyCountrySIPDefaults(&resolved, normalized)
	return resolved
}

func resolveRules(rules []profileRule, identity SIMIdentity) CarrierProfile {
	resolved := defaultProfile()
	bestScore := -1
	bestUnmatched := int(1<<30 - 1)
	for _, rule := range rules {
		score, unmatched, source, matched := matchRule(rule, identity)
		if !matched || score < bestScore {
			continue
		}
		if score == bestScore && unmatched > bestUnmatched {
			continue
		}
		bestScore = score
		bestUnmatched = unmatched
		resolved = applyRule(defaultProfile(), rule, score, source, identity)
	}
	return resolved
}

func normalizeIdentity(id SIMIdentity) SIMIdentity {
	id.HomeMCC = strings.TrimSpace(id.HomeMCC)
	id.HomeMNC = strings.TrimSpace(id.HomeMNC)
	id.IMSI = strings.TrimSpace(id.IMSI)
	id.ICCID = strings.TrimSpace(id.ICCID)
	id.SPN = strings.TrimSpace(id.SPN)
	id.GID1 = strings.TrimSpace(id.GID1)
	id.GID2 = strings.TrimSpace(id.GID2)
	id.CardID = strings.TrimSpace(id.CardID)

	if id.HomeMCC == "" && exactDigits(id.IMSI, 5, 18) {
		id.HomeMCC = id.IMSI[:3]
	}
	if exactDigits(id.HomeMCC, 1, 3) && len(id.HomeMCC) < 3 {
		id.HomeMCC = leftPadDigits(id.HomeMCC, 3)
	}
	if id.HomeMNC == "" && exactDigits(id.IMSI, 5, 18) {
		switch {
		case id.HomeMCC == "234" && strings.HasPrefix(id.IMSI, "23410"):
			id.HomeMNC = "10"
		case id.HomeMCC == "208" && strings.HasPrefix(id.IMSI, "20815"):
			id.HomeMNC = "15"
		}
	}
	if id.HomeMCC == "" && id.HomeMNC == "" && id.ICCID != "" {
		if mcc, mnc, ok := HomePLMNFromICCID(id.ICCID); ok {
			id.HomeMCC = mcc
			id.HomeMNC = mnc
		}
	}
	return id
}

func matchRule(rule profileRule, identity SIMIdentity) (int, int, string, bool) {
	bestScore := -1
	bestUnmatched := int(1<<30 - 1)
	bestSource := ""
	matches := make([]profileMatch, 0, len(rule.MatchAny)+1)
	if !emptyMatch(rule.Match) {
		matches = append(matches, rule.Match)
	}
	matches = append(matches, rule.MatchAny...)
	for _, m := range matches {
		score, unmatched, source, ok := matchSelector(m, identity)
		if !ok {
			continue
		}
		if score > bestScore || (score == bestScore && unmatched < bestUnmatched) {
			bestScore = score
			bestUnmatched = unmatched
			bestSource = source
		}
	}
	return bestScore, bestUnmatched, bestSource, bestScore >= 0
}

func emptyMatch(m profileMatch) bool {
	return len(m.HomePLMNs)+len(m.IMSIPrefixes)+len(m.ICCIDPrefixes)+
		len(m.SPNs)+len(m.GID1Prefixes)+len(m.GID2Prefixes) == 0
}

// matchSelector scores a single selector conjunction:
// hplmn (+100) > gid1 (+90) > gid2 (+85) > imsi (+80) > iccid (+70) > spn (+20).
func matchSelector(m profileMatch, identity SIMIdentity) (int, int, string, bool) {
	score := 0
	unmatched := 0
	sources := make([]string, 0, 6)
	hasHomePLMNMatch := false
	if len(m.HomePLMNs) > 0 {
		wanted := canonicalPLMN(identity.HomeMCC, identity.HomeMNC)
		if wanted != "" && matchesAny(m.HomePLMNs, func(v string) bool {
			return canonicalPLMNValue(v) == wanted
		}) {
			score += 100
			sources = append(sources, "hplmn")
			hasHomePLMNMatch = true
		} else if identity.HomeMCC != "" && identity.HomeMNC != "" {
			return 0, 0, "", false
		} else if !exactDigits(identity.IMSI, 5, 18) {
			return 0, 0, "", false
		} else {
			// Match IMSI against 3-digit or 2-digit MNC PLMN when HomeMNC wasn't explicitly set.
			if matchesAny(m.HomePLMNs, func(v string) bool {
				p := canonicalPLMNValue(v)
				if len(p) != 6 || identity.IMSI[:3] != p[:3] {
					return false
				}
				shortMNC := strings.TrimPrefix(p[3:], "0")
				return strings.HasPrefix(identity.IMSI[3:], p[3:]) ||
					(len(shortMNC) == 2 && strings.HasPrefix(identity.IMSI[3:], shortMNC))
			}) {
				score += 100
				sources = append(sources, "hplmn")
				hasHomePLMNMatch = true
			} else {
				return 0, 0, "", false
			}
		}
	}

	hasSelectorMatch := false
	for _, sel := range []struct {
		name     string
		weight   int
		values   []string
		actual   string
		foldCase bool
	}{
		{name: "gid1", weight: 90, values: m.GID1Prefixes, actual: identity.GID1, foldCase: true},
		{name: "gid2", weight: 85, values: m.GID2Prefixes, actual: identity.GID2, foldCase: true},
		{name: "imsi", weight: 80, values: m.IMSIPrefixes, actual: identity.IMSI},
		{name: "iccid", weight: 70, values: m.ICCIDPrefixes, actual: identity.ICCID},
	} {
		if len(sel.values) == 0 {
			continue
		}
		actual := strings.TrimSpace(sel.actual)
		if actual != "" && matchesAny(sel.values, func(prefix string) bool {
			prefix = strings.TrimSpace(prefix)
			if sel.foldCase {
				return strings.HasPrefix(strings.ToLower(actual), strings.ToLower(prefix))
			}
			return strings.HasPrefix(actual, prefix)
		}) {
			score += sel.weight
			sources = append(sources, sel.name)
			hasSelectorMatch = true
		} else if actual != "" || !hasHomePLMNMatch || sel.name == "gid1" || sel.name == "gid2" {
			return 0, 0, "", false
		} else {
			unmatched++
		}
	}

	if len(m.SPNs) > 0 {
		spn := strings.TrimSpace(identity.SPN)
		if spn != "" && matchesAny(m.SPNs, func(v string) bool {
			return strings.EqualFold(strings.TrimSpace(v), spn)
		}) {
			score += 20
			sources = append(sources, "spn")
			hasSelectorMatch = true
		} else {
			return 0, 0, "", false
		}
	}

	if !hasHomePLMNMatch && !hasSelectorMatch {
		return 0, 0, "", false
	}
	return score, unmatched, strings.Join(sources, "+"), score > 0
}

func matchesAny(values []string, fn func(string) bool) bool {
	for _, v := range values {
		if fn(v) {
			return true
		}
	}
	return false
}

func applyRule(base CarrierProfile, rule profileRule, score int, source string, identity SIMIdentity) CarrierProfile {
	base.ID = rule.ID
	base.Score = score
	base.MatchSource = source
	base.RouteMCC = strings.TrimSpace(rule.Route.MCC)
	base.RouteMNC = strings.TrimSpace(rule.Route.MNC)
	base.EPDGHostname = strings.ToLower(strings.TrimSpace(rule.EPDG.Hostname))
	if v := strings.TrimSpace(rule.IKE.Proposal); v != "" {
		base.IKEProposal = v
	}
	if rule.IKE.AdvertiseEAPOnly != nil {
		base.AdvertiseEAPOnly = *rule.IKE.AdvertiseEAPOnly
	}
	if rule.IKE.AllowDeferredResponderAuth != nil {
		base.AllowDeferredResponderAuth = *rule.IKE.AllowDeferredResponderAuth
	}
	if v := strings.ToLower(strings.TrimSpace(rule.IMS.Transport)); v != "" {
		base.IMSTransport = v
	}
	if v := strings.ToLower(strings.TrimSpace(rule.IMS.SIPNetwork)); v != "" {
		base.SIPNetwork = v
	} else if base.IMSTransport != "" {
		base.SIPNetwork = base.IMSTransport
	}
	if v := strings.ToLower(strings.TrimSpace(rule.IMS.IMSAPN)); v != "" {
		base.IMSAPN = v
	}
	if v := strings.ToLower(strings.TrimSpace(rule.IMS.PDNFamily)); v != "" {
		base.PDNFamily = v
	}
	if v := strings.ToLower(strings.TrimSpace(rule.IMS.IPSecEncryption)); v != "" {
		base.IMSIPSecEncryption = v
	}
	if rule.IMS.PANIEnabled != nil {
		enabled := *rule.IMS.PANIEnabled
		base.PANIEnabled = &enabled
	}
	base.PANICountry = strings.ToUpper(strings.TrimSpace(rule.IMS.PANICountry))
	if v := strings.TrimSpace(rule.IMS.UserAgent); v != "" {
		base.UserAgent = v
	}
	if v := strings.ToLower(strings.TrimSpace(rule.IMS.DialURIScheme)); v != "" {
		base.DialURIScheme = v
	}
	if rule.IMS.UserEqPhone != nil {
		base.UserEqualsPhone = *rule.IMS.UserEqPhone
	}
	if len(rule.IMS.VoiceCodecs) > 0 {
		base.VoiceCodecs = normalizeVoiceCodecs(rule.IMS.VoiceCodecs)
	}
	if v := strings.ToLower(strings.TrimSpace(rule.IMS.RegisterOptions.ContactFormat)); v != "" {
		base.ContactFormat = v
	}
	if len(rule.IMS.RegisterOptions.ContactExtraTags) > 0 {
		base.ContactExtraTags = append([]string(nil), rule.IMS.RegisterOptions.ContactExtraTags...)
	}
	if v := strings.TrimSpace(rule.IMS.RegisterOptions.PVisitedNetworkID); v != "" {
		base.VisitedNetworkID = v
	}
	// Apply known PDN preferences matching swuruntime.PDNFamilyOrder when rule doesn't override.
	if base.PDNFamily == "" {
		plmn := canonicalPLMN(identity.HomeMCC, identity.HomeMNC)
		switch plmn {
		case "234015":
			base.PDNFamily = "dual"
		case "234030", "234033", "302220":
			base.PDNFamily = "v6"
		}
	}
	return base
}

func normalizeVoiceCodecs(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		v = strings.ToUpper(strings.TrimSpace(v))
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func isO2UKPLMN(mcc, mnc, imsi string) bool {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	imsi = strings.TrimSpace(imsi)
	if mcc == "" && exactDigits(imsi, 5, 18) {
		mcc = imsi[:3]
	}
	if exactDigits(mcc, 1, 3) && len(mcc) < 3 {
		mcc = leftPadDigits(mcc, 3)
	}
	if mnc == "" && exactDigits(imsi, 5, 18) && mcc == "234" && strings.HasPrefix(imsi, "23410") {
		mnc = "10"
	}
	shortMNC := ""
	if exactDigits(mnc, 1, 3) {
		shortMNC = strings.TrimLeft(mnc, "0")
	}
	return mcc == "234" && shortMNC == "10"
}

func applyCountrySIPDefaults(profile *CarrierProfile, identity SIMIdentity) {
	if isO2UKPLMN(identity.HomeMCC, identity.HomeMNC, identity.IMSI) {
		profile.UserEqualsPhone = true
	}
	if profile.PANIEnabled != nil && !*profile.PANIEnabled {
		return
	}
	pani, accessType := ApplyLegacyGBFRSIPDefaults(identity.HomeMCC, identity.HomeMNC, identity.IMSI, identity.CardID)
	if pani != "" {
		profile.AccessNetworkInfo = pani
		profile.AccessType = accessType
		if profile.ID == ProfileStandard {
			if strings.HasSuffix(pani, "country=FR") {
				profile.ID = "pr59-fr-208-15"
			} else {
				profile.ID = "pr59-gb"
			}
			profile.Score = 100
			profile.MatchSource = "country-sip-default"
		}
		return
	}
	if profile.PANIEnabled != nil && *profile.PANIEnabled {
		country := profile.PANICountry
		if country == "" || country == "AUTO" {
			country = CountryCodeForMCC(identity.HomeMCC)
		}
		if country != "" {
			seed := firstNonEmpty(identity.CardID, identity.IMSI, canonicalPLMN(identity.HomeMCC, identity.HomeMNC), country)
			profile.AccessNetworkInfo = FormatIEEE80211PANI(country, seed)
			if profile.AccessType == "" {
				profile.AccessType = "wlan1"
			}
		}
	}
}

// ApplyLegacyGBFRSIPDefaults preserves PR #59 byte-for-byte PANI and AccessType
// synthesis for MCC 234/235 (GB) and MCC 208 MNC 15 (FR).
func ApplyLegacyGBFRSIPDefaults(mcc, mnc, imsi, cardID string) (pani string, accessType string) {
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
	return FormatIEEE80211PANI(country, seed), accessType
}

// FormatIEEE80211PANI synthesizes the deterministic locally-administered IEEE-802.11
// P-Access-Network-Info header value matching PR #59.
func FormatIEEE80211PANI(country, seed string) string {
	sum := sha256.Sum256([]byte("mdd-pani:" + seed))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	return fmt.Sprintf("IEEE-802.11; i-wlan-node-id=\"%02x%02x%02x%02x%02x%02x\";country=%s",
		node[0], node[1], node[2], node[3], node[4], node[5], country)
}

// EPDGDNSClientSubnet returns a scoped EDNS0 client subnet for an ePDG
// hostname when home-country GeoDNS is needed.
func EPDGDNSClientSubnet(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	for _, rule := range builtinRules {
		for _, candidate := range rule.EPDG.DNSHosts {
			if host == strings.ToLower(strings.TrimSuffix(strings.TrimSpace(candidate), ".")) {
				if subnet := strings.TrimSpace(rule.EPDG.DNSClientSubnet); subnet != "" {
					return subnet
				}
			}
		}
	}
	if idx := strings.Index(host, ".mcc"); idx >= 0 && len(host) >= idx+7 {
		mcc := host[idx+4 : idx+7]
		if exactDigits(mcc, 3, 3) {
			if subnet := MCCDefaultClientSubnet(mcc); subnet != "" {
				return subnet
			}
		}
	}
	return ""
}

// MCCDefaultClientSubnet returns a representative home-country IPv4 prefix
// for RFC 7871 EDNS0 Client Subnet queries.
func MCCDefaultClientSubnet(mcc string) string {
	switch strings.TrimSpace(mcc) {
	case "262": // Germany
		return "139.7.0.0/16"
	case "204": // Netherlands
		return "109.39.0.0/16"
	case "234", "235": // UK
		return "212.183.0.0/16"
	case "515": // Philippines
		return "112.198.0.0/16"
	case "454": // Hong Kong
		return "203.0.0.0/16"
	case "466", "467": // Taiwan
		return "210.0.0.0/16"
	case "525": // Singapore
		return "202.166.0.0/16"
	case "440", "441": // Japan
		return "126.0.0.0/16"
	case "450": // South Korea
		return "211.0.0.0/16"
	case "310", "311", "312", "313", "314", "315", "316": // USA
		return "198.228.0.0/16"
	case "302": // Canada
		return "142.0.0.0/16"
	case "505": // Australia
		return "1.120.0.0/16"
	case "520": // Thailand
		return "171.96.0.0/16"
	case "510": // Indonesia
		return "182.0.0.0/16"
	case "502": // Malaysia
		return "115.132.0.0/16"
	case "208": // France
		return "194.51.0.0/16"
	case "214": // Spain
		return "212.166.0.0/16"
	case "222": // Italy
		return "83.224.0.0/16"
	case "228": // Switzerland
		return "178.192.0.0/16"
	case "232": // Austria
		return "194.138.0.0/16"
	case "206": // Belgium
		return "193.190.0.0/16"
	case "260": // Poland
		return "83.0.0.0/16"
	case "268": // Portugal
		return "194.65.0.0/16"
	case "272": // Ireland
		return "193.1.0.0/16"
	case "238": // Denmark
		return "193.162.0.0/16"
	case "240": // Sweden
		return "194.236.0.0/16"
	case "242": // Norway
		return "193.69.0.0/16"
	case "244": // Finland
		return "193.64.0.0/16"
	case "202": // Greece
		return "194.219.0.0/16"
	case "216": // Hungary
		return "195.199.0.0/16"
	case "230": // Czech Republic
		return "195.113.0.0/16"
	case "286": // Turkey
		return "195.175.0.0/16"
	case "425": // Israel
		return "192.114.0.0/16"
	case "404", "405": // India
		return "103.0.0.0/16"
	case "655": // South Africa
		return "196.0.0.0/16"
	case "724": // Brazil
		return "177.0.0.0/16"
	case "334": // Mexico
		return "187.188.0.0/16"
	case "452": // Vietnam
		return "118.69.0.0/16"
	case "455": // Macao
		return "202.175.0.0/16"
	case "530": // New Zealand
		return "202.27.0.0/16"
	case "460": // China
		return "223.5.5.0/24"
	}
	return ""
}

// CountryCodeForMCC returns the ISO 3166-1 alpha-2 country code for known MCCs.
func CountryCodeForMCC(mcc string) string {
	switch strings.TrimSpace(mcc) {
	case "515":
		return "PH"
	case "262":
		return "DE"
	case "204":
		return "NL"
	case "234", "235":
		return "GB"
	case "460":
		return "CN"
	case "454":
		return "HK"
	case "466", "467":
		return "TW"
	case "525":
		return "SG"
	case "440", "441":
		return "JP"
	case "450":
		return "KR"
	case "310", "311", "312", "313", "314", "315", "316":
		return "US"
	case "302":
		return "CA"
	case "505":
		return "AU"
	case "208":
		return "FR"
	case "214":
		return "ES"
	case "222":
		return "IT"
	case "228":
		return "CH"
	case "232":
		return "AT"
	case "206":
		return "BE"
	case "260":
		return "PL"
	case "520":
		return "TH"
	case "510":
		return "ID"
	case "502":
		return "MY"
	}
	return ""
}

// HomePLMNFromICCID infers the home MCC/MNC from well-known ICCID prefixes.
func HomePLMNFromICCID(iccid string) (mcc, mnc string, ok bool) {
	iccid = strings.TrimSpace(iccid)
	if len(iccid) < 6 || !strings.HasPrefix(iccid, "89") {
		return "", "", false
	}
	prefixes := []struct {
		prefix string
		mcc    string
		mnc    string
	}{
		{"896366", "515", "66"},
		{"896302", "515", "02"},
		{"896303", "515", "03"},
		{"894920", "262", "02"},
		{"894901", "262", "01"},
		{"894902", "262", "03"},
		{"894903", "262", "03"},
		{"894907", "262", "07"},
		{"894410", "234", "15"},
		{"894415", "234", "15"},
		{"894411", "234", "30"},
		{"894430", "234", "30"},
		{"894420", "234", "20"},
		{"894421", "234", "10"},
		{"8937204", "204", "04"},
		{"893104", "204", "04"},
		{"893108", "204", "08"},
		{"893116", "204", "16"},
		{"8985201", "454", "00"},
		{"8985203", "454", "03"},
		{"898523", "454", "03"},
		{"8985204", "454", "12"},
		{"8985206", "454", "06"},
		{"898600", "460", "00"},
		{"898602", "460", "00"},
		{"898604", "460", "00"},
		{"898607", "460", "00"},
		{"898601", "460", "01"},
		{"898606", "460", "01"},
		{"898609", "460", "01"},
		{"898603", "460", "03"},
		{"898605", "460", "03"},
		{"898611", "460", "03"},
		{"8988601", "466", "92"},
		{"8988602", "466", "97"},
		{"8988603", "466", "01"},
		{"896501", "525", "01"},
		{"896502", "525", "05"},
		{"896503", "525", "03"},
		{"896504", "525", "10"},
	}
	for _, entry := range prefixes {
		if strings.HasPrefix(iccid, entry.prefix) {
			return entry.mcc, entry.mnc, true
		}
	}
	return "", "", false
}

func canonicalPLMN(mcc, mnc string) string {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	if !exactDigits(mcc, 3, 3) || !exactDigits(mnc, 2, 3) {
		return ""
	}
	return mcc + leftPadDigits(mnc, 3)
}

func canonicalPLMNValue(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "/", ""))
	if len(value) != 5 && len(value) != 6 {
		return ""
	}
	return canonicalPLMN(value[:3], value[3:])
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
	for _, d := range value {
		if d < '0' || d > '9' {
			return false
		}
	}
	return true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
