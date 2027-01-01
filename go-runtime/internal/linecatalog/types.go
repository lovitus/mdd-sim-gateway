// Package linecatalog owns the durable desired configuration for MDD lines.
// Runtime observations, Agent attachment generations and recovery state do not
// belong in this store.
package linecatalog

import (
	"errors"
	"sort"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/recovery"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const SchemaVersion = 1

type SIMConfig struct {
	IMSI   string `json:"imsi"`
	MCC    string `json:"mcc"`
	MNC    string `json:"mnc"`
	IMEI   string `json:"imei,omitempty"`
	IMEISV string `json:"imeisv,omitempty"`
	MSISDN string `json:"msisdn,omitempty"`
	SMSC   string `json:"smsc,omitempty"`
}

type NetworkConfig struct {
	RekeyMinutes    *int         `json:"rekey_minutes,omitempty"`
	IKERekeyMinutes *int         `json:"ike_rekey_minutes,omitempty"`
	EPDGAddress     string       `json:"epdg_address,omitempty"`
	PCSCF           []string     `json:"pcscf,omitempty"`
	EgressCountry   string       `json:"egress_country,omitempty"`
	APNProfiles     []APNProfile `json:"apn_profiles,omitempty"`
	ActiveAPN       string       `json:"active_apn,omitempty"`
	IMSAPN          string       `json:"ims_apn,omitempty"`
	IDRMode         string       `json:"idr_mode,omitempty"`
	CPMode          string       `json:"cp_mode,omitempty"`
}

// APNProfile is MDD-owned desired data. Agent/modem profile observations are
// projections; they must not silently overwrite this durable source.
type APNProfile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	APN         string `json:"apn"`
	Auth        string `json:"auth"`
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
	PasswordSet bool   `json:"password_set"`
}

type IMSConfig struct {
	IMPI              string `json:"impi,omitempty"`
	IMPU              string `json:"impu,omitempty"`
	Domain            string `json:"domain,omitempty"`
	UserAgent         string `json:"user_agent,omitempty"`
	AccessNetworkInfo string `json:"access_network_info,omitempty"`
	VisitedNetworkID  string `json:"visited_network_id,omitempty"`
	AccessType        string `json:"access_type,omitempty"`
	UserEqualsPhone   bool   `json:"user_equals_phone,omitempty"`
	AKAAppPreference  string `json:"aka_app_preference,omitempty"`
	Network           string `json:"network,omitempty"`
	Codec             string `json:"codec,omitempty"`
	Server            string `json:"server,omitempty"`
	Expires           int    `json:"expires,omitempty"`
}

type Line struct {
	Retry                  *recovery.ContinuousRetry `json:"retry,omitempty"`
	SchemaVersion          int                       `json:"schema_version"`
	ID                     string                    `json:"id"`
	Name                   string                    `json:"name,omitempty"`
	Enabled                bool                      `json:"enabled"`
	CardID                 string                    `json:"card_id"`
	ExecutionMode          string                    `json:"execution_mode,omitempty"`
	Management             string                    `json:"management,omitempty"`
	ProviderKind           string                    `json:"provider_kind,omitempty"`
	HostAgentID            string                    `json:"host_agent_id,omitempty"`
	OwnerPrincipalID       string                    `json:"owner_principal_id,omitempty"`
	SIM                    SIMConfig                 `json:"sim"`
	Network                NetworkConfig             `json:"network"`
	IMS                    IMSConfig                 `json:"ims"`
	Deleted                bool                      `json:"deleted,omitempty"`
	HardwareProvisionState string                    `json:"hardware_provision_state,omitempty"`
}

// IsAgentHosted reports whether this line executes on a remote hosting Agent
// rather than inside Core's VoWiFi/cellular provider processes.
func (line Line) IsAgentHosted() bool {
	return strings.TrimSpace(line.ExecutionMode) == string(telephony.ExecutionAgentHosted)
}

// IsHostOnly reports whether remote Core/WebUI hardware, config, eSIM, proxy,
// and IMEI mutations are prohibited for this line.
func (line Line) IsHostOnly() bool {
	return line.IsAgentHosted() || strings.TrimSpace(line.Management) == string(telephony.ManagementHostOnly)
}

type Snapshot struct {
	Defaults      ProviderDefaults `json:"defaults"`
	SchemaVersion int              `json:"schema_version"`
	Revision      uint64           `json:"revision"`
	Lines         []Line           `json:"lines"`
}

func (line *Line) normalizeAndValidate() error {
	if line == nil {
		return errors.New("line is nil")
	}
	line.ExecutionMode = strings.TrimSpace(line.ExecutionMode)
	line.Management = strings.TrimSpace(line.Management)
	line.ProviderKind = strings.TrimSpace(line.ProviderKind)
	line.HostAgentID = strings.TrimSpace(line.HostAgentID)
	line.OwnerPrincipalID = strings.TrimSpace(line.OwnerPrincipalID)

	if line.ExecutionMode == string(telephony.ExecutionAgentHosted) {
		return line.normalizeAndValidateAgentHosted()
	}
	if line.ExecutionMode != "" && line.ExecutionMode != string(telephony.ExecutionCoreManaged) {
		return errors.New("line execution_mode is invalid")
	}
	if line.Management != "" && line.Management != string(telephony.ManagementCoreManaged) {
		return errors.New("core_managed line cannot use host_only management")
	}
	if line.HostAgentID != "" {
		return errors.New("core_managed line cannot set host_agent_id")
	}
	if line.ProviderKind != "" {
		pk := telephony.ProviderKind(line.ProviderKind)
		if err := pk.Validate(); err != nil || pk.ExecutionKind() != telephony.ExecutionCoreManaged {
			return errors.New("core_managed line has invalid provider_kind")
		}
	}
	if line.OwnerPrincipalID != "" && !validIdentifier(line.OwnerPrincipalID) {
		return errors.New("line owner_principal_id is invalid")
	}
	if line.Retry != nil {
		if _, err := line.Retry.Budget(); err != nil {
			return err
		}
	}
	if line.Network.RekeyMinutes != nil && (*line.Network.RekeyMinutes < 0 || *line.Network.RekeyMinutes > 1440) {
		return errors.New("line rekey period must be 0 or 1..1440 minutes")
	}
	if line.Network.IKERekeyMinutes != nil && (*line.Network.IKERekeyMinutes < 0 || *line.Network.IKERekeyMinutes > 1440) {
		return errors.New("invalid IKE rekey period")
	}
	line.ID = strings.TrimSpace(line.ID)
	line.Name = strings.TrimSpace(line.Name)
	line.CardID = digitsOnly(line.CardID)
	line.SIM.IMSI = digitsOnly(line.SIM.IMSI)
	line.SIM.MCC = digitsOnly(line.SIM.MCC)
	line.SIM.MNC = digitsOnly(line.SIM.MNC)
	line.SIM.IMEI = digitsOnly(line.SIM.IMEI)
	line.SIM.IMEISV = digitsOnly(line.SIM.IMEISV)
	line.SIM.MSISDN = normalizeNumber(line.SIM.MSISDN)
	line.SIM.SMSC = normalizeNumber(line.SIM.SMSC)
	line.Network.EPDGAddress = strings.TrimSpace(line.Network.EPDGAddress)
	if country, ok := normalizeCountry(line.Network.EgressCountry); ok {
		line.Network.EgressCountry = country
	} else {
		return errors.New("line egress country is invalid")
	}
	line.IMS.IMPI = strings.TrimSpace(line.IMS.IMPI)
	line.IMS.IMPU = strings.TrimSpace(line.IMS.IMPU)
	line.IMS.Domain = strings.TrimSpace(line.IMS.Domain)
	line.IMS.UserAgent = strings.TrimSpace(line.IMS.UserAgent)
	line.IMS.AccessNetworkInfo = strings.TrimSpace(line.IMS.AccessNetworkInfo)
	line.IMS.VisitedNetworkID = strings.TrimSpace(line.IMS.VisitedNetworkID)
	line.IMS.AccessType = strings.TrimSpace(line.IMS.AccessType)
	line.IMS.AKAAppPreference = strings.ToLower(strings.TrimSpace(line.IMS.AKAAppPreference))
	line.IMS.Network = strings.ToLower(strings.TrimSpace(line.IMS.Network))
	line.IMS.Codec = normalizeVoiceCodec(line.IMS.Codec)
	line.IMS.Server = strings.TrimSpace(line.IMS.Server)
	line.Network.PCSCF = cleanList(line.Network.PCSCF)
	line.Network.ActiveAPN = strings.TrimSpace(line.Network.ActiveAPN)
	line.Network.IMSAPN = strings.ToLower(strings.TrimSpace(line.Network.IMSAPN))
	line.Network.IDRMode = strings.ToLower(strings.TrimSpace(line.Network.IDRMode))
	line.Network.CPMode = strings.ToLower(strings.TrimSpace(line.Network.CPMode))
	if len(line.Network.APNProfiles) > 32 {
		return errors.New("too many MDD APN profiles")
	}
	profileIDs := make(map[string]struct{}, len(line.Network.APNProfiles))
	for index := range line.Network.APNProfiles {
		profile := &line.Network.APNProfiles[index]
		profile.ID, profile.Name, profile.APN, profile.Auth = strings.TrimSpace(profile.ID), strings.TrimSpace(profile.Name), strings.TrimSpace(profile.APN), strings.ToUpper(strings.TrimSpace(profile.Auth))
		if _, duplicate := profileIDs[profile.ID]; duplicate || !validIdentifier(profile.ID) || profile.Name == "" || len(profile.Name) > 100 || profile.APN == "" || len(profile.APN) > 100 || !validAPNAuth(profile.Auth) || !validAPNText(profile.Name, 100) || !validAPNText(profile.APN, 100) || !validAPNText(profile.Username, 200) || !validAPNText(profile.Password, 500) || !profile.PasswordSet && profile.Password != "" {
			return errors.New("line MDD APN profile is invalid")
		}
		profileIDs[profile.ID] = struct{}{}
	}
	if line.Network.ActiveAPN != "" {
		if _, ok := profileIDs[line.Network.ActiveAPN]; !ok {
			return errors.New("active MDD APN profile is unknown")
		}
	}
	if line.SchemaVersion == 0 {
		line.SchemaVersion = SchemaVersion
	}
	if line.SchemaVersion != SchemaVersion || !validIdentifier(line.ID) || len(line.Name) > 256 {
		return errors.New("line schema, id, or name is invalid")
	}
	if line.HardwareProvisionState != "" && line.HardwareProvisionState != "draft" &&
		line.HardwareProvisionState != "provisioned" {
		return errors.New("line hardware provision state is invalid")
	}
	if line.HardwareProvisionState == "draft" && line.Enabled {
		return errors.New("hardware provision draft cannot be enabled")
	}
	if !digitsBetween(line.CardID, 4, 32) {
		return errors.New("line ICCID is invalid")
	}
	validSIMIdentity := digitsBetween(line.SIM.IMSI, 5, 18) && digitsBetween(line.SIM.MCC, 3, 3) &&
		digitsBetween(line.SIM.MNC, 2, 3)
	if line.Enabled && !validSIMIdentity {
		return errors.New("enabled line IMSI, MCC, or MNC is invalid")
	}
	if !line.Enabled && ((line.SIM.IMSI != "" && !digitsBetween(line.SIM.IMSI, 5, 18)) ||
		(line.SIM.MCC != "" && !digitsBetween(line.SIM.MCC, 3, 3)) ||
		(line.SIM.MNC != "" && !digitsBetween(line.SIM.MNC, 2, 3))) {
		return errors.New("disabled line IMSI, MCC, or MNC is invalid")
	}
	if (line.SIM.IMEI != "" && !digitsBetween(line.SIM.IMEI, 14, 16)) ||
		(line.SIM.IMEISV != "" && !digitsBetween(line.SIM.IMEISV, 16, 16)) ||
		(line.SIM.MSISDN != "" && !validNumber(line.SIM.MSISDN)) ||
		(line.SIM.SMSC != "" && !validNumber(line.SIM.SMSC)) {
		return errors.New("line IMEI, MSISDN, or SMSC is invalid")
	}
	if line.Network.IMSAPN != "" && !validAPNText(line.Network.IMSAPN, 100) ||
		line.Network.IDRMode != "" && line.Network.IDRMode != "apn" && line.Network.IDRMode != "fqdn" ||
		line.Network.CPMode != "" && line.Network.CPMode != "auto" && line.Network.CPMode != "v4" &&
			line.Network.CPMode != "v6" && line.Network.CPMode != "dual" {
		return errors.New("line IMS APN, IDr mode, or CP mode is invalid")
	}
	if !validEndpoint(line.Network.EPDGAddress) || len(line.Network.PCSCF) > 16 {
		return errors.New("line ePDG or P-CSCF configuration is invalid")
	}
	for _, endpoint := range line.Network.PCSCF {
		if !validEndpoint(endpoint) {
			return errors.New("line P-CSCF endpoint is invalid")
		}
	}
	if (line.IMS.AKAAppPreference != "" && line.IMS.AKAAppPreference != "usim" && line.IMS.AKAAppPreference != "isim") ||
		(line.IMS.Network != "" && line.IMS.Network != "udp" && line.IMS.Network != "tcp") ||
		(line.IMS.Codec != "" && line.IMS.Codec != "AMR" && line.IMS.Codec != "AMR-WB" && line.IMS.Codec != "PCMU" && line.IMS.Codec != "PCMA") ||
		line.IMS.Expires < 0 || line.IMS.Expires > 86400 {
		return errors.New("line IMS application, network, codec, or expiry is invalid")
	}
	if (line.IMS.IMPI != "" || line.IMS.IMPU != "" || line.IMS.Domain != "") &&
		(line.IMS.IMPI == "" || line.IMS.IMPU == "" || line.IMS.Domain == "") {
		return errors.New("explicit IMS identity must include IMPI, IMPU, and domain")
	}
	for _, value := range []string{
		line.IMS.IMPI, line.IMS.IMPU, line.IMS.Domain, line.IMS.UserAgent, line.IMS.Server,
		line.IMS.AccessNetworkInfo, line.IMS.VisitedNetworkID, line.IMS.AccessType,
	} {
		if len(value) > 512 || containsControl(value) {
			return errors.New("line IMS endpoint or identity is invalid")
		}
	}
	return nil
}

func (line *Line) normalizeAndValidateAgentHosted() error {
	if line.SchemaVersion == 0 {
		line.SchemaVersion = SchemaVersion
	}
	line.ID = strings.TrimSpace(line.ID)
	line.Name = strings.TrimSpace(line.Name)
	line.CardID = strings.TrimSpace(line.CardID)
	if line.Management == "" {
		line.Management = string(telephony.ManagementHostOnly)
	}
	if line.Management != string(telephony.ManagementHostOnly) {
		return errors.New("agent_hosted line must use host_only management")
	}
	if line.SchemaVersion != SchemaVersion || len(line.Name) > 256 || containsControl(line.Name) {
		return errors.New("hosted line schema or name is invalid")
	}
	if err := telephony.ValidateDecimalICCID(line.CardID); err != nil {
		return errors.New("hosted line ICCID must be 10..22 ASCII digits")
	}
	canonicalID, err := hosted.CanonicalLineID(line.CardID)
	if err != nil || line.ID != canonicalID {
		return errors.New("hosted line ID must be canonical hosted-<ICCID>")
	}
	pk := telephony.ProviderKind(line.ProviderKind)
	if err := pk.Validate(); err != nil || pk.ExecutionKind() != telephony.ExecutionAgentHosted {
		return errors.New("hosted line provider_kind is invalid")
	}
	if !validIdentifier(line.HostAgentID) {
		return errors.New("hosted line host_agent_id is invalid")
	}
	if line.OwnerPrincipalID != "" && !validIdentifier(line.OwnerPrincipalID) {
		return errors.New("hosted line owner_principal_id is invalid")
	}
	line.SIM.MSISDN = normalizeNumber(line.SIM.MSISDN)
	if line.SIM.MSISDN != "" && !validNumber(line.SIM.MSISDN) {
		return errors.New("hosted line MSISDN is invalid")
	}
	// Reject any mixed Core-managed SIM/network/IMS/retry/provisioning metadata.
	if line.Retry != nil || line.HardwareProvisionState != "" ||
		line.SIM.IMSI != "" || line.SIM.MCC != "" || line.SIM.MNC != "" ||
		line.SIM.IMEI != "" || line.SIM.IMEISV != "" || line.SIM.SMSC != "" ||
		line.Network.RekeyMinutes != nil || line.Network.IKERekeyMinutes != nil ||
		line.Network.EPDGAddress != "" || len(line.Network.PCSCF) > 0 ||
		line.Network.EgressCountry != "" || len(line.Network.APNProfiles) > 0 ||
		line.Network.ActiveAPN != "" || line.Network.IMSAPN != "" ||
		line.Network.IDRMode != "" || line.Network.CPMode != "" ||
		line.IMS != (IMSConfig{}) {
		return errors.New("agent_hosted line must not carry core_managed provisioning metadata")
	}
	return nil
}

func validAPNAuth(value string) bool {
	return value == "NONE" || value == "PAP" || value == "CHAP" || value == "MSCHAPV2"
}

func validAPNText(value string, maximum int) bool {
	return len(value) <= maximum && !containsControl(value)
}

func normalizeVoiceCodec(value string) string {
	upper := strings.ToUpper(strings.TrimSpace(value))
	if upper == "AMRWB" {
		return "AMR-WB"
	}
	return upper
}

func normalizeCountry(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", true
	}
	if len(value) != 2 || value[0] < 'a' || value[0] > 'z' || value[1] < 'a' || value[1] > 'z' {
		return "", false
	}
	return value, true
}

func cloneLine(line Line) Line {
	if line.Retry != nil {
		value := *line.Retry
		line.Retry = &value
	}
	line.Network.PCSCF = append([]string(nil), line.Network.PCSCF...)
	line.Network.APNProfiles = append([]APNProfile(nil), line.Network.APNProfiles...)
	return line
}

func cleanList(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func validIdentifier(value string) bool {
	if len(value) < 1 || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' ||
			strings.ContainsRune("-_.:", char) {
			continue
		}
		return false
	}
	return true
}

func digitsOnly(value string) string {
	var result strings.Builder
	for _, char := range strings.TrimSpace(value) {
		if char >= '0' && char <= '9' {
			result.WriteRune(char)
		} else if char != ' ' && char != '-' && char != '\t' {
			result.WriteRune(char)
		}
	}
	return result.String()
}

func digitsBetween(value string, minimum, maximum int) bool {
	if len(value) < minimum || len(value) > maximum {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func normalizeNumber(value string) string {
	value = strings.TrimSpace(value)
	prefix := ""
	if strings.HasPrefix(value, "+") {
		prefix = "+"
		value = strings.TrimPrefix(value, "+")
	}
	return prefix + digitsOnly(value)
}

func validNumber(value string) bool {
	digits := strings.TrimPrefix(value, "+")
	return digitsBetween(digits, 1, 32)
}

func validEndpoint(value string) bool {
	return len(value) <= 512 && !containsControl(value) && !strings.ContainsAny(value, " \t\r\n")
}

func containsControl(value string) bool {
	for _, char := range value {
		if char < 0x20 || char == 0x7f {
			return true
		}
	}
	return false
}
