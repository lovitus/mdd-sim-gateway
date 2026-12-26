// Package numberpolicy implements pure-Go, zero-CGO canonical destination
// classification and authorization for outbound calls and SMS.
//
// It is deliberately independent of VoWiFi proxy egress_country and fails
// closed on ambiguous national dialing strings, MMI/USSD codes, emergency
// numbers, short codes, premium-rate prefixes, and denied ISO-2 countries.
package numberpolicy

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// NumberClass categorizes a dialed or SMS destination prior to carrier dispatch.
type NumberClass string

const (
	ClassE164Standard          NumberClass = "e164_standard"
	ClassNANPTollFree          NumberClass = "nanp_toll_free"
	ClassPremiumRate           NumberClass = "premium_rate"
	ClassSatelliteService      NumberClass = "satellite_international_service"
	ClassShortCode             NumberClass = "short_code"
	ClassMMI                   NumberClass = "mmi_ussd"
	ClassEmergency             NumberClass = "emergency"
	ClassAmbiguous             NumberClass = "ambiguous"
)

// Rejection reasons matching the Phase 4 Core contract.
const (
	ReasonCountryDenied        = "country_denied"
	ReasonPremiumRateDenied    = "premium_rate_denied"
	ReasonShortCodeDenied      = "short_code_denied"
	ReasonMMIDenied            = "mmi_denied"
	ReasonEmergencyDenied      = "emergency_denied"
	ReasonAmbiguousDestination = "ambiguous_destination"
)

// Policy defines per-grant outbound destination restrictions. Zero value is
// fail-closed for MMI, emergency, short codes, satellite, and premium-rate
// numbers while allowing standard E.164 countries unless AllowedCountries or
// DeniedCountries restricts them.
type Policy struct {
	AllowedCountries  []string `json:"allowed_countries,omitempty"`
	DeniedCountries   []string `json:"denied_countries,omitempty"`
	AllowPremiumRate  bool     `json:"allow_premium_rate"`
	AllowSatellite    bool     `json:"allow_satellite"`
	AllowShortCodes   bool     `json:"allow_short_codes"`
	AllowedShortCodes []string `json:"allowed_short_codes,omitempty"`
	AllowMMI          bool     `json:"allow_mmi"`
	AllowEmergency    bool     `json:"allow_emergency"`
}

// Validate normalizes and validates ISO-2 country codes and short-code entries.
func (p *Policy) Validate() error {
	if p == nil {
		return nil
	}
	normCountries := func(in []string) ([]string, error) {
		if len(in) == 0 {
			return nil, nil
		}
		seen := make(map[string]struct{}, len(in))
		out := make([]string, 0, len(in))
		for _, raw := range in {
			cc := strings.ToUpper(strings.TrimSpace(raw))
			if len(cc) != 2 || cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' {
				return nil, fmt.Errorf("invalid ISO-2 country code %q", raw)
			}
			if _, ok := seen[cc]; !ok {
				seen[cc] = struct{}{}
				out = append(out, cc)
			}
		}
		sort.Strings(out)
		return out, nil
	}
	var err error
	if p.AllowedCountries, err = normCountries(p.AllowedCountries); err != nil {
		return err
	}
	if p.DeniedCountries, err = normCountries(p.DeniedCountries); err != nil {
		return err
	}
	if len(p.AllowedShortCodes) > 0 {
		seen := make(map[string]struct{}, len(p.AllowedShortCodes))
		out := make([]string, 0, len(p.AllowedShortCodes))
		for _, raw := range p.AllowedShortCodes {
			sc := strings.TrimSpace(raw)
			if len(sc) < 2 || len(sc) > 6 || !allASCIIDigits(sc) {
				return fmt.Errorf("invalid short code %q", raw)
			}
			if _, ok := seen[sc]; !ok {
				seen[sc] = struct{}{}
				out = append(out, sc)
			}
		}
		sort.Strings(out)
		p.AllowedShortCodes = out
	}
	return nil
}

// Evaluation is the deterministic pre-dispatch classification and decision.
type Evaluation struct {
	Allowed        bool        `json:"allowed"`
	Reason         string      `json:"reason,omitempty"`
	Requested      string      `json:"requested"`
	NormalizedE164 string      `json:"normalized_e164,omitempty"`
	DestCountry    string      `json:"dest_country,omitempty"`
	NumberClass    NumberClass `json:"number_class"`
}

// RejectionError is returned on pre-dispatch destination refusal and encodes
// directly into the structured HTTP 403 payload.
type RejectionError struct {
	Evaluation
}

func (e *RejectionError) Error() string {
	return fmt.Sprintf("destination rejected (%s): class=%s country=%s", e.Reason, e.NumberClass, e.DestCountry)
}

// HTTPStatus returns 403 Forbidden for policy rejections.
func (e *RejectionError) HTTPStatus() int { return http.StatusForbidden }

// Body returns the exact structured JSON error contract required by Phase 4.
func (e *RejectionError) Body() map[string]any {
	body := map[string]any{
		"code":           "destination_rejected",
		"reason":         e.Reason,
		"layer":          "number_policy",
		"dispatch_state": "not_dispatched",
		"dispatched":     false,
		"retryable":      false,
		"number_class":   string(e.NumberClass),
	}
	if e.NormalizedE164 != "" {
		body["normalized_e164"] = e.NormalizedE164
	}
	if e.DestCountry != "" {
		body["dest_country"] = e.DestCountry
	}
	return body
}

// Evaluate classifies rawDest and enforces policy strictly in fail-closed order:
//  1. Reject SIP URIs / invalid characters -> ambiguous_destination
//  2. MMI/USSD/forwarding (*, #) -> default DENY
//  3. Emergency numbers -> default DENY
//  4. Short codes (2..6 digits without + or 00) -> default DENY
//  5. Canonical E.164 (+ or 00 -> +; 7..15 digits); ambiguous national strings -> DENY
//  6. Satellite / international shared service & premium-rate prefixes -> default DENY
//  7. Authoritative ITU-T E.164 + 3-digit NANP (+1) NPA territory classification
//  8. Country ISO-2 policy (deny overrides allow; never derived from egress_country)
func Evaluate(policy Policy, rawDest string) (Evaluation, error) {
	ev := Evaluation{Requested: rawDest}
	trimmed := strings.TrimSpace(rawDest)
	if trimmed == "" || len(trimmed) > 64 {
		return reject(ev, ClassAmbiguous, ReasonAmbiguousDestination)
	}

	// Reject SIP URI / header / control / alphabetic characters immediately.
	var compact strings.Builder
	compact.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		switch {
		case ch >= '0' && ch <= '9':
			compact.WriteByte(ch)
		case ch == '+' || ch == '*' || ch == '#':
			compact.WriteByte(ch)
		case ch == ' ' || ch == '-' || ch == '(' || ch == ')' || ch == '.':
			// Formatting separators only; never mask invalid chars.
			continue
		default:
			return reject(ev, ClassAmbiguous, ReasonAmbiguousDestination)
		}
	}
	clean := compact.String()
	if clean == "" {
		return reject(ev, ClassAmbiguous, ReasonAmbiguousDestination)
	}

	// 1. MMI / USSD / supplementary service codes (* or # anywhere).
	if strings.ContainsAny(clean, "*#") {
		ev.NumberClass = ClassMMI
		if !policy.AllowMMI {
			return reject(ev, ClassMMI, ReasonMMIDenied)
		}
		ev.Allowed = true
		return ev, nil
	}

	// Plus sign is valid ONLY at position 0.
	if plusIdx := strings.LastIndexByte(clean, '+'); plusIdx > 0 {
		return reject(ev, ClassAmbiguous, ReasonAmbiguousDestination)
	}

	// 2. Emergency numbers (explicit unprefixed check BEFORE short code / E.164).
	if !strings.HasPrefix(clean, "+") {
		if _, isEmergency := emergencyNumbers[clean]; isEmergency {
			ev.NumberClass = ClassEmergency
			if !policy.AllowEmergency {
				return reject(ev, ClassEmergency, ReasonEmergencyDenied)
			}
			ev.Allowed = true
			return ev, nil
		}
	}

	// 3. Short codes: 2..6 digits without leading '+' and without '00' international prefix.
	if !strings.HasPrefix(clean, "+") && !strings.HasPrefix(clean, "00") && len(clean) >= 2 && len(clean) <= 6 {
		ev.NumberClass = ClassShortCode
		if !policy.AllowShortCodes {
			return reject(ev, ClassShortCode, ReasonShortCodeDenied)
		}
		if len(policy.AllowedShortCodes) > 0 && !containsString(policy.AllowedShortCodes, clean) {
			return reject(ev, ClassShortCode, ReasonShortCodeDenied)
		}
		ev.Allowed = true
		return ev, nil
	}

	// 4. Canonical E.164 normalization: require explicit '+' or '00' prefix.
	var digits string
	switch {
	case strings.HasPrefix(clean, "+"):
		digits = clean[1:]
	case strings.HasPrefix(clean, "00"):
		digits = clean[2:]
	default:
		// Fail closed on ambiguous national dialing strings (never guess country!).
		return reject(ev, ClassAmbiguous, ReasonAmbiguousDestination)
	}
	if len(digits) < 7 || len(digits) > 15 || !allASCIIDigits(digits) || digits[0] == '0' {
		return reject(ev, ClassAmbiguous, ReasonAmbiguousDestination)
	}
	ev.NormalizedE164 = "+" + digits

	// 5. Global satellite / international premium-rate prefixes.
	if isInternationalPremiumPrefix(digits) {
		ev.NumberClass = ClassPremiumRate
		if !policy.AllowPremiumRate {
			return reject(ev, ClassPremiumRate, ReasonPremiumRateDenied)
		}
		ev.Allowed = true
		return ev, nil
	}
	if isSatellitePrefix(digits) {
		ev.NumberClass = ClassSatelliteService
		if !policy.AllowSatellite {
			return reject(ev, ClassSatelliteService, ReasonPremiumRateDenied)
		}
		ev.Allowed = true
		return ev, nil
	}

	// 6. Country / territory classification + national premium-rate detection.
	country, class, ok := classifyE164Digits(digits)
	if !ok {
		return reject(ev, ClassAmbiguous, ReasonAmbiguousDestination)
	}
	ev.DestCountry = country
	ev.NumberClass = class

	if class == ClassPremiumRate && !policy.AllowPremiumRate {
		return reject(ev, ClassPremiumRate, ReasonPremiumRateDenied)
	}

	// 7. Country ISO-2 allow/deny (deny ALWAYS overrides allow).
	if containsCountry(policy.DeniedCountries, country) {
		return reject(ev, class, ReasonCountryDenied)
	}
	if len(policy.AllowedCountries) > 0 && !containsCountry(policy.AllowedCountries, country) {
		return reject(ev, class, ReasonCountryDenied)
	}

	ev.Allowed = true
	return ev, nil
}

func reject(ev Evaluation, class NumberClass, reason string) (Evaluation, error) {
	ev.Allowed = false
	ev.NumberClass = class
	ev.Reason = reason
	return ev, &RejectionError{Evaluation: ev}
}

func allASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func containsString(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

func containsCountry(list []string, country string) bool {
	for _, v := range list {
		if strings.EqualFold(strings.TrimSpace(v), country) {
			return true
		}
	}
	return false
}

var emergencyNumbers = map[string]struct{}{
	"000": {}, "100": {}, "101": {}, "102": {}, "108": {}, "110": {},
	"111": {}, "112": {}, "114": {}, "118": {}, "119": {}, "120": {},
	"122": {}, "15": {}, "17": {}, "18": {}, "190": {}, "192": {},
	"193": {}, "911": {}, "995": {}, "997": {}, "998": {}, "999": {},
}

func isInternationalPremiumPrefix(digits string) bool {
	return strings.HasPrefix(digits, "979")
}

func isSatellitePrefix(digits string) bool {
	for _, p := range []string{"870", "878", "881", "882", "883", "888"} {
		if strings.HasPrefix(digits, p) {
			return true
		}
	}
	return false
}

func classifyE164Digits(digits string) (string, NumberClass, bool) {
	// NANP (+1): exact 11 digits (1 + NPA + NXX + XXXX), classified by 3-digit NPA.
	if digits[0] == '1' {
		return classifyNANP(digits)
	}
	// Shared +7 (Russia vs Kazakhstan).
	if digits[0] == '7' {
		if len(digits) != 11 {
			return "", ClassAmbiguous, false
		}
		if digits[1] == '6' || digits[1] == '7' {
			return "KZ", ClassE164Standard, true
		}
		return "RU", ClassE164Standard, true
	}

	// Longest-prefix match: 3-digit country codes first, then 2-digit.
	if len(digits) >= 3 {
		if cc, ok := cc3[digits[:3]]; ok {
			class := ClassE164Standard
			if isNationalPremium(cc, digits[3:]) {
				class = ClassPremiumRate
			}
			return cc, class, true
		}
	}
	if len(digits) >= 2 {
		if cc, ok := cc2[digits[:2]]; ok {
			nsn := digits[2:]
			// Refine shared Crown Dependencies under +44 and Australian territories under +61.
			if cc == "GB" {
				cc = refineUKTerritory(nsn)
			}
			class := ClassE164Standard
			if isNationalPremium(cc, nsn) {
				class = ClassPremiumRate
			}
			return cc, class, true
		}
	}
	return "", ClassAmbiguous, false
}

func classifyNANP(digits string) (string, NumberClass, bool) {
	if len(digits) != 11 {
		return "", ClassAmbiguous, false
	}
	npa := digits[1:4]
	nxx := digits[4:7]
	// NANP NPA and NXX first digit MUST be 2..9; N11 service codes cannot be NPAs.
	if npa[0] < '2' || npa[0] > '9' || nxx[0] < '2' || nxx[0] > '9' {
		return "", ClassAmbiguous, false
	}
	if npa[1] == '1' && npa[2] == '1' {
		return "", ClassAmbiguous, false
	}
	// Premium-rate NANP NPAs (+1-900, +1-976) and local 976 info lines.
	if npa == "900" || npa == "976" || nxx == "976" {
		return "US", ClassPremiumRate, true
	}
	// Non-geographic NANP toll-free NPAs.
	if _, ok := nanpTollFreeNPAs[npa]; ok {
		return "US", ClassNANPTollFree, true
	}
	// Canadian NPAs.
	if _, ok := nanpCanadaNPAs[npa]; ok {
		return "CA", ClassE164Standard, true
	}
	// Caribbean, Atlantic, and US/Pacific NANP territories.
	if cc, ok := nanpTerritoryNPAs[npa]; ok {
		return cc, ClassE164Standard, true
	}
	// Reserved non-geographic / easily-recognizable codes (e.g. 500, 521-529, 533, 544, 566, 577, 588).
	if npa[0] == '5' && (npa == "500" || npa == "521" || npa == "522" || npa == "533" || npa == "544" || npa == "566" || npa == "577" || npa == "588") {
		return "US", ClassPremiumRate, true
	}
	return "US", ClassE164Standard, true
}

func refineUKTerritory(nsn string) string {
	switch {
	case strings.HasPrefix(nsn, "1481"), strings.HasPrefix(nsn, "7781"), strings.HasPrefix(nsn, "7839"), strings.HasPrefix(nsn, "7911"):
		return "GG"
	case strings.HasPrefix(nsn, "1534"), strings.HasPrefix(nsn, "7509"), strings.HasPrefix(nsn, "7700"), strings.HasPrefix(nsn, "7797"), strings.HasPrefix(nsn, "7829"), strings.HasPrefix(nsn, "7937"):
		return "JE"
	case strings.HasPrefix(nsn, "1624"), strings.HasPrefix(nsn, "7624"), strings.HasPrefix(nsn, "7924"):
		return "IM"
	default:
		return "GB"
	}
}

func isNationalPremium(cc, nsn string) bool {
	switch cc {
	case "GB", "GG", "JE", "IM":
		// UK Ofcom premium-rate (09xx -> +44 9xx) and service-charge (0843/0844/0845/0871/0872/0873).
		if strings.HasPrefix(nsn, "9") ||
			strings.HasPrefix(nsn, "871") || strings.HasPrefix(nsn, "872") || strings.HasPrefix(nsn, "873") ||
			strings.HasPrefix(nsn, "843") || strings.HasPrefix(nsn, "844") || strings.HasPrefix(nsn, "845") {
			return true
		}
	case "DE":
		if strings.HasPrefix(nsn, "900") || strings.HasPrefix(nsn, "137") || strings.HasPrefix(nsn, "180") {
			return true
		}
	case "FR":
		if strings.HasPrefix(nsn, "89") {
			return true
		}
	case "NL":
		if strings.HasPrefix(nsn, "900") || strings.HasPrefix(nsn, "906") || strings.HasPrefix(nsn, "909") {
			return true
		}
	case "ES":
		if strings.HasPrefix(nsn, "803") || strings.HasPrefix(nsn, "806") || strings.HasPrefix(nsn, "807") || strings.HasPrefix(nsn, "905") {
			return true
		}
	case "IT":
		if strings.HasPrefix(nsn, "89") {
			return true
		}
	case "AU":
		if strings.HasPrefix(nsn, "190") {
			return true
		}
	case "JP":
		if strings.HasPrefix(nsn, "990") {
			return true
		}
	case "HK":
		if strings.HasPrefix(nsn, "900") {
			return true
		}
	case "CH":
		if strings.HasPrefix(nsn, "900") || strings.HasPrefix(nsn, "901") || strings.HasPrefix(nsn, "906") {
			return true
		}
	case "AT":
		if strings.HasPrefix(nsn, "900") || strings.HasPrefix(nsn, "901") || strings.HasPrefix(nsn, "930") || strings.HasPrefix(nsn, "931") {
			return true
		}
	case "BE":
		if strings.HasPrefix(nsn, "90") {
			return true
		}
	case "SE":
		if strings.HasPrefix(nsn, "900") || strings.HasPrefix(nsn, "939") || strings.HasPrefix(nsn, "944") {
			return true
		}
	case "IE":
		if strings.HasPrefix(nsn, "15") {
			return true
		}
	case "SG":
		if strings.HasPrefix(nsn, "1900") {
			return true
		}
	case "KR":
		if strings.HasPrefix(nsn, "60") {
			return true
		}
	}
	return false
}

var nanpTollFreeNPAs = map[string]struct{}{
	"800": {}, "833": {}, "844": {}, "855": {}, "866": {}, "877": {}, "888": {},
}

// Authoritative Canadian NANP NPA list (CNAC / NANPA).
var nanpCanadaNPAs = map[string]struct{}{
	"204": {}, "226": {}, "236": {}, "249": {}, "250": {}, "263": {}, "289": {},
	"306": {}, "343": {}, "354": {}, "365": {}, "367": {}, "368": {}, "382": {}, "387": {},
	"403": {}, "416": {}, "418": {}, "428": {}, "431": {}, "437": {}, "438": {}, "450": {}, "468": {}, "474": {},
	"506": {}, "514": {}, "519": {}, "548": {}, "579": {}, "581": {}, "584": {}, "587": {},
	"604": {}, "613": {}, "639": {}, "647": {}, "672": {}, "683": {},
	"705": {}, "709": {}, "742": {}, "753": {}, "778": {}, "780": {}, "782": {},
	"807": {}, "819": {}, "825": {}, "867": {}, "873": {}, "879": {},
	"902": {}, "905": {}, "942": {},
}

// Authoritative Caribbean, Atlantic, and US-territory NANP NPAs.
var nanpTerritoryNPAs = map[string]string{
	"242": "BS", // Bahamas
	"246": "BB", // Barbados
	"264": "AI", // Anguilla
	"268": "AG", // Antigua and Barbuda
	"284": "VG", // British Virgin Islands
	"340": "VI", // US Virgin Islands
	"345": "KY", // Cayman Islands
	"441": "BM", // Bermuda
	"473": "GD", // Grenada
	"649": "TC", // Turks and Caicos
	"658": "JM", // Jamaica
	"664": "MS", // Montserrat
	"670": "MP", // Northern Mariana Islands
	"671": "GU", // Guam
	"684": "AS", // American Samoa
	"721": "SX", // Sint Maarten
	"758": "LC", // Saint Lucia
	"767": "DM", // Dominica
	"784": "VC", // Saint Vincent and the Grenadines
	"787": "PR", // Puerto Rico
	"809": "DO", // Dominican Republic
	"829": "DO", // Dominican Republic
	"849": "DO", // Dominican Republic
	"868": "TT", // Trinidad and Tobago
	"869": "KN", // Saint Kitts and Nevis
	"876": "JM", // Jamaica
	"939": "PR", // Puerto Rico
}

// ITU-T E.164 2-digit country calling codes.
var cc2 = map[string]string{
	"20": "EG", "27": "ZA",
	"30": "GR", "31": "NL", "32": "BE", "33": "FR", "34": "ES", "36": "HU", "39": "IT",
	"40": "RO", "41": "CH", "43": "AT", "44": "GB", "45": "DK", "46": "SE", "47": "NO", "48": "PL", "49": "DE",
	"51": "PE", "52": "MX", "53": "CU", "54": "AR", "55": "BR", "56": "CL", "57": "CO", "58": "VE",
	"60": "MY", "61": "AU", "62": "ID", "63": "PH", "64": "NZ", "65": "SG", "66": "TH",
	"81": "JP", "82": "KR", "84": "VN", "86": "CN",
	"90": "TR", "91": "IN", "92": "PK", "93": "AF", "94": "LK", "95": "MM", "98": "IR",
}

// ITU-T E.164 3-digit country calling codes.
var cc3 = map[string]string{
	"211": "SS", "212": "MA", "213": "DZ", "216": "TN", "218": "LY",
	"220": "GM", "221": "SN", "222": "MR", "223": "ML", "224": "GN", "225": "CI", "226": "BF", "227": "NE", "228": "TG", "229": "BJ",
	"230": "MU", "231": "LR", "232": "SL", "233": "GH", "234": "NG", "235": "TD", "236": "CF", "237": "CM", "238": "CV", "239": "ST",
	"240": "GQ", "241": "GA", "242": "CG", "243": "CD", "244": "AO", "245": "GW", "246": "IO", "247": "AC", "248": "SC", "249": "SD",
	"250": "RW", "251": "ET", "252": "SO", "253": "DJ", "254": "KE", "255": "TZ", "256": "UG", "257": "BI", "258": "MZ",
	"260": "ZM", "261": "MG", "262": "RE", "263": "ZW", "264": "NA", "265": "MW", "266": "LS", "267": "BW", "268": "SZ", "269": "KM",
	"290": "SH", "291": "ER", "297": "AW", "298": "FO", "299": "GL",
	"350": "GI", "351": "PT", "352": "LU", "353": "IE", "354": "IS", "355": "AL", "356": "MT", "357": "CY", "358": "FI", "359": "BG",
	"370": "LT", "371": "LV", "372": "EE", "373": "MD", "374": "AM", "375": "BY", "376": "AD", "377": "MC", "378": "SM", "379": "VA",
	"380": "UA", "381": "RS", "382": "ME", "383": "XK", "385": "HR", "386": "SI", "387": "BA", "389": "MK",
	"420": "CZ", "421": "SK", "423": "LI",
	"500": "FK", "501": "BZ", "502": "GT", "503": "SV", "504": "HN", "505": "NI", "506": "CR", "507": "PA", "508": "PM", "509": "HT",
	"590": "GP", "591": "BO", "592": "GY", "593": "EC", "594": "GF", "595": "PY", "596": "MQ", "597": "SR", "598": "UY", "599": "CW",
	"670": "TL", "672": "NF", "673": "BN", "674": "NR", "675": "PG", "676": "TO", "677": "SB", "678": "VU", "679": "FJ",
	"680": "PW", "681": "WF", "682": "CK", "683": "NU", "685": "WS", "686": "KI", "687": "NC", "688": "TV", "689": "PF",
	"690": "TK", "691": "FM", "692": "MH",
	"850": "KP", "852": "HK", "853": "MO", "855": "KH", "856": "LA",
	"880": "BD", "886": "TW",
	"960": "MV", "961": "LB", "962": "JO", "963": "SY", "964": "IQ", "965": "KW", "966": "SA", "967": "YE", "968": "OM",
	"970": "PS", "971": "AE", "972": "IL", "973": "BH", "974": "QA", "975": "BT", "976": "MN", "977": "NP",
	"992": "TJ", "993": "TM", "994": "AZ", "995": "GE", "996": "KG", "998": "UZ",
}
