package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/damonto/euicc-go/bertlv"
	"github.com/damonto/euicc-go/bertlv/primitive"
	"github.com/damonto/euicc-go/http/rootci"
	"github.com/damonto/euicc-go/lpa"
	sgp22 "github.com/damonto/euicc-go/v2"
)

// Multi-vendor ISD-R AID probing list aligned with vohive/internal/esim/manager.go.
var isdrVendorAIDs = [][]byte{
	lpa.GSMAISDRApplicationAID, // Standard GSMA ISD-R (probed first for compatibility)
	{0xA0, 0x65, 0x73, 0x74, 0x6B, 0x6D, 0x65, 0xFF, 0xFF, 0x49, 0x53, 0x44, 0x2D, 0x52, 0x20, 0x30}, // eSTK.me SE0
	{0xA0, 0x65, 0x73, 0x74, 0x6B, 0x6D, 0x65, 0xFF, 0xFF, 0x49, 0x53, 0x44, 0x2D, 0x52, 0x20, 0x31}, // eSTK.me SE1
	{0xA0, 0x00, 0x00, 0x05, 0x59, 0x10, 0x10, 0x00, 0x00, 0x00, 0x00, 0x89, 0x00, 0x00, 0x03, 0x00}, // eSIM.me
	{0xA0, 0x00, 0x00, 0x05, 0x59, 0x10, 0x10, 0x00, 0x00, 0x00, 0x89, 0x00, 0x00, 0x00, 0x03, 0x00}, // eSIM.me V2
	{0xA0, 0x00, 0x00, 0x05, 0x59, 0x10, 0x10, 0xFF, 0xFF, 0xFF, 0xFF, 0x89, 0x00, 0x05, 0x05, 0x00}, // 5ber.eSIM
	{0xA0, 0x00, 0x00, 0x05, 0x59, 0x10, 0x10, 0xFF, 0xFF, 0xFF, 0xFF, 0x89, 0x00, 0x00, 0x01, 0x77}, // XeSIM
	{0xA0, 0x00, 0x00, 0x05, 0x59, 0x10, 0x4C, 0x69, 0x6E, 0x6B, 0x73, 0x66, 0x69, 0x65, 0x6C, 0x64}, // LinksField
	{0xA0, 0x00, 0x00, 0x06, 0x28, 0x10, 0x10, 0xFF, 0xFF, 0xFF, 0xFF, 0x89, 0x00, 0x00, 0x01, 0x00}, // GlocalMe
	{0xA0, 0x65, 0x73, 0x74, 0x6B, 0x6D, 0x65, 0xFF, 0xFF, 0xFF, 0xFF, 0x49, 0x53, 0x44, 0x2D, 0x52}, // eSTK.me AUX
}

var estkmeAIDPrefix = []byte{0xA0, 0x65, 0x73, 0x74, 0x6B, 0x6D, 0x65}

// basicProfileTags skips TagProfileIconType and TagProfileIcon (PNG blobs) over slow CCID APDUs.
var basicProfileTags = []bertlv.Tag{
	sgp22.TagICCID,
	sgp22.TagProfileState,
	sgp22.TagNickname,
	sgp22.TagServiceProviderName,
	sgp22.TagProfileName,
	sgp22.TagProfileClass,
}

var knownCertificateIssuers = []struct {
	prefix string
	name   string
}{
	{"81370f", "GSM Association - RSP2 Root CI1"},
	{"d7a7d0", "GSM Association - M2M31 Root CI2"},
	{"4c2796", "OISITE GSMA CI G1"},
	{"665a14", "Symantec RSP Test Root CA"},
	{"f54172", "GSMA Test CI (SGP.26 v1)"},
	{"c0bc70", "GSMA Test CI (SGP.26 v1, BRP P256r1)"},
	{"34eecf", "Test CI (SGP.26 v3)"},
	{"2209f6", "Test CI (SGP.26 v3, BRP P256r1)"},
	{"148030", "Taier eSIM Root CA"},
	{"16b5d1", "MNO: China Unicom"},
	{"7c0e54", "MNO: China Unicom"},
	{"3bd3f5", "MNO: China Unicom"},
	{"cdf6d1", "MNO: China Mobile"},
	{"d3ef83", "MNO: China Telecom"},
	{"4eb94e", "MNO: China Telecom"},
	{"b70ba4", "Truphone SAS-UP CA"},
	{"73fca0", "Redtea Mobile CI"},
	{"ea53ad", "SubMan V4.2 CI"},
	{"96524c", "SubMan V4.2 CI"},
	{"b60f0b", "SubMan V4.2 CI Google Pixel"},
	{"cd6e60", "MC4 OT ROOT CI v1"},
	{"066d48", "MC4 CI TEST v2"},
	{"16704b", "Entrust eSIM CA"},
	{"77f0bd", "Gemalto CE CI"},
}

type EsimProfile struct {
	ICCID               string `json:"iccid"`
	State               string `json:"state"`
	Nickname            string `json:"nickname,omitempty"`
	ServiceProviderName string `json:"service_provider_name,omitempty"`
	ProfileName         string `json:"profile_name,omitempty"`
	Class               string `json:"class,omitempty"`
}

type EsimInventory struct {
	EID                    string        `json:"eid"`
	AIDHex                 string        `json:"aid_hex,omitempty"`
	AvailableAIDs          []string      `json:"available_aids,omitempty"`
	Profiles               []EsimProfile `json:"profiles"`
	DefaultSMDP            string        `json:"default_smdp,omitempty"`
	RootSMDS               string        `json:"root_smds,omitempty"`
	FreeNVMBytes           uint64        `json:"free_nvm_bytes,omitempty"`
	Firmware               string        `json:"firmware,omitempty"`
	Certificates           []string      `json:"certificates,omitempty"`
	CIPKIDs                []string      `json:"ci_pkids,omitempty"`
	InfoSource             string        `json:"info_source,omitempty"`
	SASAccreditationNumber string        `json:"sas_accreditation_number,omitempty"`
}

type EsimNotification struct {
	SequenceNumber          int64  `json:"sequence_number"`
	Event                   string `json:"event"`
	ICCID                   string `json:"iccid"`
	Address                 string `json:"address"`
	PendingNotificationB64  string `json:"pending_notification_b64,omitempty"`
	PendingNotificationJSON string `json:"pending_notification_json,omitempty"`
}

type EsimDeleteResult struct {
	Ok           bool              `json:"ok"`
	DeletedICCID string            `json:"deleted_iccid"`
	Notification *EsimNotification `json:"notification,omitempty"`
}

type ReplayNotificationRequest struct {
	SequenceNumber          int64  `json:"sequence_number"`
	Event                   string `json:"event,omitempty"`
	ICCID                   string `json:"iccid,omitempty"`
	Address                 string `json:"address"`
	PendingNotificationB64  string `json:"pending_notification_b64,omitempty"`
	PendingNotificationJSON string `json:"pending_notification_json,omitempty"`
}

type ReplayNotificationResult struct {
	Ok              bool `json:"ok"`
	Acknowledged    bool `json:"acknowledged"`
	RemovedFromCard bool `json:"removed_from_card"`
}

type DownloadProfileRequest struct {
	ActivationCode   string `json:"activation_code"`
	IMEI             string `json:"imei,omitempty"`
	ConfirmationCode string `json:"confirmation_code,omitempty"`
	AIDHex           string `json:"aid_hex,omitempty"`
}

type DownloadProfileResult struct {
	Ok                  bool   `json:"ok"`
	ICCID               string `json:"iccid,omitempty"`
	ServiceProviderName string `json:"service_provider_name,omitempty"`
	ProfileName         string `json:"profile_name,omitempty"`
}

type SetNicknameRequest struct {
	ICCID    string `json:"iccid"`
	Nickname string `json:"nickname"`
	AIDHex   string `json:"aid_hex,omitempty"`
}

const (
	DownloadErrorGeneric                   = "download_failed"
	DownloadErrorEUICCInsufficientMemory   = "euicc_insufficient_memory"
	DownloadErrorEUICCIccidAlreadyExists   = "euicc_iccid_already_exists"
	DownloadErrorEUICCPPRNotAllowed        = "euicc_ppr_not_allowed"
	DownloadErrorEUICCProfileDataMismatch  = "euicc_profile_data_mismatch"
	DownloadErrorEUICCProfileInterrupted   = "euicc_profile_install_interrupted"
	DownloadErrorEUICCProfileInstallFailed = "euicc_profile_install_failed"
	DownloadErrorEUICCCIIncompatible       = "euicc_ci_incompatible"
	DownloadErrorActivationCodeRefused     = "activation_code_refused"
	DownloadErrorProfilePoolEmpty          = "profile_pool_empty"
)

type DownloadErrorInfo struct {
	Code            string `json:"error_code"`
	Message         string `json:"error"`
	Details         string `json:"details,omitempty"`
	BPPCommandID    byte   `json:"bpp_command_id,omitempty"`
	BPPErrorReason  byte   `json:"bpp_error_reason,omitempty"`
	OriginalMessage string `json:"original_message,omitempty"`
}

type DownloadProfileError struct {
	DownloadErrorInfo
	Err error
}

func (e *DownloadProfileError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "profile download failed"
}

func (e *DownloadProfileError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func ClassifyDownloadError(err error) DownloadErrorInfo {
	if err == nil {
		return DownloadErrorInfo{
			Code:    DownloadErrorGeneric,
			Message: "eSIM profile download failed",
		}
	}
	var existing *DownloadProfileError
	if errors.As(err, &existing) && existing != nil && existing.Code != "" {
		return existing.DownloadErrorInfo
	}

	info := DownloadErrorInfo{
		Code:            DownloadErrorGeneric,
		Message:         fmt.Sprintf("eSIM profile download failed: %v", err),
		OriginalMessage: err.Error(),
	}

	var bppPtr *sgp22.LoadBoundProfilePackageError
	var bppValue sgp22.LoadBoundProfilePackageError
	if errors.As(err, &bppPtr) && bppPtr != nil {
		return applyBPPDownloadErrorInfo(info, *bppPtr)
	}
	if errors.As(err, &bppValue) {
		return applyBPPDownloadErrorInfo(info, bppValue)
	}

	var statusPtr *sgp22.StatusCodeData
	var statusVal sgp22.StatusCodeData
	if errors.As(err, &statusPtr) && statusPtr != nil {
		return applyStatusCodeDownloadErrorInfo(info, *statusPtr)
	}
	if errors.As(err, &statusVal) {
		return applyStatusCodeDownloadErrorInfo(info, statusVal)
	}

	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "insufficient") || strings.Contains(lower, "memory"):
		info.Code = DownloadErrorEUICCInsufficientMemory
		info.Message = "Insufficient eUICC storage for this profile; delete unused profiles and retry."
	case strings.Contains(lower, "cert.dpauth") || strings.Contains(lower, "root ca") || strings.Contains(lower, "public key supported by the euicc"):
		info.Code = DownloadErrorEUICCCIIncompatible
		info.Message = "eUICC does not trust this SM-DP+ certificate issuer (CI incompatible)."
	case strings.Contains(lower, "campaign resource pool is empty") || strings.Contains(lower, "no more profile available"):
		info.Code = DownloadErrorProfilePoolEmpty
		info.Message = "SM-DP+ profile pool is empty; no more profiles available for this activation code."
	case (strings.Contains(lower, "matchingid") && strings.Contains(lower, "refused")) || lower == "refused":
		info.Code = DownloadErrorActivationCodeRefused
		info.Message = "Activation code / Matching ID was refused by the SM-DP+ server."
	case strings.Contains(lower, "confirmation code is required"):
		info.Code = DownloadErrorActivationCodeRefused
		info.Message = "SM-DP+ requires a confirmation code for this activation code."
	}
	return info
}

func applyBPPDownloadErrorInfo(info DownloadErrorInfo, err sgp22.LoadBoundProfilePackageError) DownloadErrorInfo {
	info.BPPCommandID = err.BPPCommandID
	info.BPPErrorReason = err.ErrorReason
	info.Details = err.Error()
	if err.BPPCommandID != 5 { // BPPCommandIDLoadProfileElements
		info.Code = DownloadErrorEUICCProfileInstallFailed
		info.Message = fmt.Sprintf("eUICC failed installing profile (%s)", err.Error())
		return info
	}
	switch err.ErrorReason {
	case 9: // installFailedDueToIccidAlreadyExistsOnEuicc
		info.Code = DownloadErrorEUICCIccidAlreadyExists
		info.Message = "A profile with the same ICCID already exists on this eUICC."
	case 10: // installFailedDueToInsufficientMemoryForProfile
		info.Code = DownloadErrorEUICCInsufficientMemory
		info.Message = "Insufficient eUICC storage for this profile; delete unused profiles and retry."
	case 11: // installFailedDueToInterruption
		info.Code = DownloadErrorEUICCProfileInterrupted
		info.Message = "eUICC profile installation was interrupted; please retry."
	case 13: // installFailedDueToDataMismatch
		info.Code = DownloadErrorEUICCProfileDataMismatch
		info.Message = "eUICC profile data verification mismatch during installation."
	case 15: // pprNotAllowed
		info.Code = DownloadErrorEUICCPPRNotAllowed
		info.Message = "eUICC policy rules (PPR) do not allow installing this profile."
	default:
		info.Code = DownloadErrorEUICCProfileInstallFailed
		info.Message = fmt.Sprintf("eUICC failed installing profile (%s)", err.Error())
	}
	return info
}

func applyStatusCodeDownloadErrorInfo(info DownloadErrorInfo, st sgp22.StatusCodeData) DownloadErrorInfo {
	info.Details = st.Error()
	switch {
	case st.SubjectCode == "8.1" && st.ReasonCode == "4.8":
		info.Code = DownloadErrorEUICCInsufficientMemory
		info.Message = "Insufficient eUICC storage for this profile; delete unused profiles and retry."
	case st.SubjectCode == "8.8.4" && st.ReasonCode == "3.7":
		info.Code = DownloadErrorEUICCCIIncompatible
		info.Message = "eUICC does not trust this SM-DP+ certificate issuer (CI incompatible)."
	case st.SubjectCode == "8.2.6" && st.ReasonCode == "3.8":
		info.Code = DownloadErrorActivationCodeRefused
		info.Message = "Activation code / Matching ID was refused by the SM-DP+ server."
	case st.SubjectCode == "8.2.5" && st.ReasonCode == "3.7":
		info.Code = DownloadErrorProfilePoolEmpty
		info.Message = "SM-DP+ profile pool is empty; no more profiles available for this activation code."
	}
	return info
}

func isESTKmeAID(aid []byte) bool {
	return len(aid) >= len(estkmeAIDPrefix) && bytes.Equal(aid[:len(estkmeAIDPrefix)], estkmeAIDPrefix)
}

func parsePreferredAID(aidHex string) ([]byte, error) {
	clean := strings.TrimSpace(aidHex)
	if clean == "" {
		return nil, nil
	}
	raw, err := hex.DecodeString(clean)
	if err != nil || len(raw) < 5 || len(raw) > 16 {
		return nil, errors.New("invalid eUICC ISD-R AID hex")
	}
	return raw, nil
}

func newLPAClientWithAID(transport ApduTransport, dns *DnsBridge, timeout time.Duration, aid []byte) (*lpa.Client, string, error) {
	if transport == nil {
		return nil, "", errors.New("APDU transport unavailable")
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	var candidates [][]byte
	if len(aid) > 0 {
		candidates = [][]byte{aid}
	} else {
		candidates = isdrVendorAIDs
	}

	var lastErr error
	for _, cand := range candidates {
		client, err := lpa.New(&lpa.Options{
			Channel: &euiccCardChannel{transport: transport},
			AID:     cand,
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			Timeout: timeout,
		})
		if err == nil {
			client.HTTP.Client = newPublicOnlyHTTPSClient(dns, timeout)
			return client, strings.ToUpper(hex.EncodeToString(cand)), nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = ErrEUICCApplicationMissing
	}
	return nil, "", lastErr
}

func newLPAClient(transport ApduTransport, dns *DnsBridge, timeout time.Duration) (*lpa.Client, error) {
	client, _, err := newLPAClientWithAID(transport, dns, timeout, nil)
	return client, err
}

func listBasicProfiles(client *lpa.Client, searchCriteria *bertlv.TLV) ([]*sgp22.ProfileInfo, error) {
	if client == nil || client.APDU == nil {
		return nil, errors.New("eUICC APDU channel unavailable")
	}
	response, err := sgp22.InvokeAPDU(client.APDU, &sgp22.ProfileInfoListRequest{
		SearchCriteria: searchCriteria,
		Tags:           basicProfileTags,
	})
	if err != nil {
		return nil, err
	}
	return response.ProfileList, nil
}

func lookupCertificateIssuer(keyIDHex string) string {
	lower := strings.ToLower(strings.TrimSpace(keyIDHex))
	for _, ci := range knownCertificateIssuers {
		if strings.HasPrefix(lower, ci.prefix) {
			return ci.name
		}
	}
	return strings.ToUpper(lower)
}

func enrichInventoryWithEUICCInfo(client *lpa.Client, out *EsimInventory) {
	if client == nil || out == nil {
		return
	}
	if tlv, err := client.EUICCInfo2(); err == nil && tlv != nil {
		applyEUICCInfoTLV(out, "euicc_info2", tlv)
	} else if tlv1, err1 := client.EUICCInfo1(); err1 == nil && tlv1 != nil {
		applyEUICCInfoTLV(out, "euicc_info1", tlv1)
	}
	if addrs, addrErr := client.EUICCConfiguredAddresses(); addrErr == nil && addrs != nil {
		out.DefaultSMDP = strings.TrimSpace(addrs.DefaultSMDPAddress)
		out.RootSMDS = strings.TrimSpace(addrs.RootSMDSAddress)
	}
}

func applyEUICCInfoTLV(out *EsimInventory, source string, tlv *bertlv.TLV) {
	if out == nil || tlv == nil {
		return
	}
	out.InfoSource = source

	if resource := tlv.First(bertlv.ContextSpecific.Primitive(4)); resource != nil {
		parseExtResource(out, resource)
	} else if resourceC := tlv.First(bertlv.ContextSpecific.Constructed(4)); resourceC != nil {
		parseExtResource(out, resourceC)
	}

	if fwVer := tlv.First(bertlv.ContextSpecific.Primitive(3)); fwVer != nil && len(fwVer.Value) == 3 {
		out.Firmware = fmt.Sprintf("%d.%d.%d", fwVer.Value[0], fwVer.Value[1], fwVer.Value[2])
	}

	if sasEntry := tlv.First(bertlv.Universal.Primitive(12)); sasEntry != nil {
		out.SASAccreditationNumber = strings.TrimSpace(string(sasEntry.Value))
	}

	if ciList := tlv.First(bertlv.ContextSpecific.Constructed(10)); ciList != nil {
		for _, child := range ciList.Children {
			if child == nil || len(child.Value) == 0 {
				continue
			}
			kidHex := strings.ToUpper(hex.EncodeToString(child.Value))
			out.CIPKIDs = append(out.CIPKIDs, kidHex)
			out.Certificates = append(out.Certificates, lookupCertificateIssuer(kidHex))
		}
	}
}

func parseExtResource(out *EsimInventory, resource *bertlv.TLV) {
	if out == nil || resource == nil {
		return
	}
	if freeNvEntry := resource.First(bertlv.ContextSpecific.Primitive(2)); freeNvEntry != nil {
		var freeBytes int64
		if err := primitive.UnmarshalInt(&freeBytes).UnmarshalBinary(freeNvEntry.Value); err == nil && freeBytes > 0 {
			out.FreeNVMBytes = uint64(freeBytes)
			return
		}
	}
	data, err := resource.MarshalBinary()
	if err != nil || len(data) == 0 {
		return
	}
	data[0] = 0x30
	var seq bertlv.TLV
	if err := seq.UnmarshalBinary(data); err != nil {
		return
	}
	if freeNvEntry := seq.First(bertlv.ContextSpecific.Primitive(2)); freeNvEntry != nil {
		var freeBytes int64
		if err := primitive.UnmarshalInt(&freeBytes).UnmarshalBinary(freeNvEntry.Value); err == nil && freeBytes > 0 {
			out.FreeNVMBytes = uint64(freeBytes)
		}
	}
}

func ListEsimProfiles(transport ApduTransport) (inv *EsimInventory, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	client, chosenAID, err := newLPAClientWithAID(transport, nil, 30*time.Second, nil)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	eidBytes, err := client.EID()
	if err != nil {
		return nil, err
	}
	profiles, err := listBasicProfiles(client, nil)
	if err != nil {
		return nil, err
	}
	out := &EsimInventory{
		EID:           fmt.Sprintf("%x", eidBytes),
		AIDHex:        chosenAID,
		AvailableAIDs: []string{chosenAID},
		Profiles:      make([]EsimProfile, 0, len(profiles)),
	}
	for _, p := range profiles {
		if p == nil {
			continue
		}
		out.Profiles = append(out.Profiles, EsimProfile{
			ICCID:               p.ICCID.String(),
			State:               p.ProfileState.String(),
			Nickname:            p.ProfileNickname,
			ServiceProviderName: p.ServiceProviderName,
			ProfileName:         p.ProfileName,
			Class:               p.ProfileClass.String(),
		})
	}
	sort.Slice(out.Profiles, func(i, j int) bool { return out.Profiles[i].ICCID < out.Profiles[j].ICCID })
	enrichInventoryWithEUICCInfo(client, out)

	// Probe secondary eSTK.me SE slot if the primary AID was an eSTK.me AID.
	if chosenBytes, decErr := hex.DecodeString(chosenAID); decErr == nil && isESTKmeAID(chosenBytes) {
		for _, cand := range isdrVendorAIDs {
			candHex := strings.ToUpper(hex.EncodeToString(cand))
			if candHex == chosenAID || !isESTKmeAID(cand) {
				continue
			}
			secClient, secHex, secErr := newLPAClientWithAID(transport, nil, 10*time.Second, cand)
			if secErr == nil {
				out.AvailableAIDs = append(out.AvailableAIDs, secHex)
				_ = secClient.Close()
			}
		}
	}
	return out, nil
}

func SetEsimProfileState(transport ApduTransport, iccid string, enabled bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	id, err := sgp22.NewICCID(strings.TrimSpace(iccid))
	if err != nil {
		return err
	}
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	if enabled {
		return client.EnableProfile(id, false)
	}
	return client.DisableProfile(id, false)
}

func SetEsimProfileNickname(transport ApduTransport, req SetNicknameRequest) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	id, err := sgp22.NewICCID(strings.TrimSpace(req.ICCID))
	if err != nil {
		return err
	}
	if !utf8.ValidString(req.Nickname) {
		return errors.New("profile nickname must be valid UTF-8")
	}
	if utf8.RuneCountInString(req.Nickname) > 64 {
		return errors.New("profile nickname must not exceed 64 characters")
	}
	aid, err := parsePreferredAID(req.AIDHex)
	if err != nil {
		return err
	}
	client, _, err := newLPAClientWithAID(transport, nil, 30*time.Second, aid)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return client.SetNickname(id, req.Nickname)
}

func DeleteEsimProfile(transport ApduTransport, iccid string) (res *EsimDeleteResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	iccid = strings.TrimSpace(iccid)
	id, err := sgp22.NewICCID(iccid)
	if err != nil {
		return nil, err
	}
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	existing, err := listBasicProfiles(client, bertlv.NewValue(bertlv.Application.Primitive(26), id))
	if err != nil {
		return nil, err
	}
	if len(existing) == 0 {
		return nil, fmt.Errorf("profile %s not found", iccid)
	}
	if existing[0].ProfileState == sgp22.ProfileEnabled {
		return nil, errors.New("profile must be disabled before physical deletion")
	}

	beforeSeq := make(map[int64]bool)
	if beforeList, listErr := listAllNotificationsWithClient(client); listErr == nil {
		for _, item := range beforeList {
			beforeSeq[int64(item.SequenceNumber)] = true
		}
	}

	if err := client.DeleteProfile(id); err != nil {
		return nil, err
	}

	out := &EsimDeleteResult{Ok: true, DeletedICCID: iccid}
	if pending, retErr := client.RetrieveNotificationList(sgp22.NotificationEventDelete); retErr == nil {
		var chosen *sgp22.PendingNotification
		for _, cand := range pending {
			if cand == nil || cand.Notification == nil || cand.Notification.ICCID.String() != iccid {
				continue
			}
			seq := int64(cand.Notification.SequenceNumber)
			if !beforeSeq[seq] || chosen == nil || seq > int64(chosen.Notification.SequenceNumber) {
				chosen = cand
			}
		}
		if chosen != nil {
			notif := toEsimNotification(chosen.Notification, chosen.PendingNotification)
			out.Notification = &notif
		}
	}
	return out, nil
}

type listAllNotificationsReq struct{}

func (*listAllNotificationsReq) CardResponse() *sgp22.ListNotificationResponse {
	return new(sgp22.ListNotificationResponse)
}

func (*listAllNotificationsReq) MarshalBERTLV() (*bertlv.TLV, error) {
	return bertlv.NewChildren(bertlv.ContextSpecific.Constructed(40)), nil
}

func listAllNotificationsWithClient(client *lpa.Client) ([]*sgp22.NotificationMetadata, error) {
	resp, err := sgp22.InvokeAPDU(client.APDU, &listAllNotificationsReq{})
	if err != nil {
		return nil, err
	}
	return resp.NotificationList, nil
}

func ListEsimNotifications(transport ApduTransport) (items []EsimNotification, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	list, err := listAllNotificationsWithClient(client)
	if err != nil {
		return nil, err
	}
	out := make([]EsimNotification, 0, len(list))
	for _, n := range list {
		if n == nil {
			continue
		}
		out = append(out, toEsimNotification(n, nil))
	}
	return out, nil
}

func ReplayEsimNotification(ctx context.Context, transport ApduTransport, dns *DnsBridge, req ReplayNotificationRequest) (res *ReplayNotificationResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	var payload []byte
	var address string
	var onCard bool
	var client *lpa.Client

	if transport != nil {
		client, err = newLPAClient(transport, dns, 60*time.Second)
		if err == nil {
			defer func() { err = errors.Join(err, client.Close()) }()
			if pending, retErr := client.RetrieveNotificationList(sgp22.SequenceNumber(req.SequenceNumber)); retErr == nil {
				for _, cand := range pending {
					if cand != nil && cand.Notification != nil && int64(cand.Notification.SequenceNumber) == req.SequenceNumber {
						if req.ICCID != "" && cand.Notification.ICCID.String() != req.ICCID {
							return nil, errors.New("eUICC notification ICCID mismatch")
						}
						address = strings.TrimSpace(cand.Notification.Address)
						payload, err = json.Marshal(&sgp22.ES9HandleNotificationRequest{PendingNotification: cand.PendingNotification})
						if err != nil {
							return nil, err
						}
						onCard = true
						break
					}
				}
			}
		}
	}

	if len(payload) == 0 {
		address = strings.TrimSpace(req.Address)
		if req.PendingNotificationJSON != "" {
			payload = []byte(req.PendingNotificationJSON)
		} else if req.PendingNotificationB64 != "" {
			raw, decErr := base64.StdEncoding.DecodeString(req.PendingNotificationB64)
			if decErr != nil {
				return nil, fmt.Errorf("decode retained notification payload: %w", decErr)
			}
			var tlv bertlv.TLV
			if uErr := tlv.UnmarshalBinary(raw); uErr != nil {
				return nil, fmt.Errorf("unmarshal retained notification TLV: %w", uErr)
			}
			payload, err = json.Marshal(&sgp22.ES9HandleNotificationRequest{PendingNotification: &tlv})
			if err != nil {
				return nil, err
			}
		} else {
			return nil, errors.New("notification not found on eUICC and no retained payload provided")
		}
	}

	receiver, err := normalizeNotificationReceiverURL(address)
	if err != nil {
		return nil, err
	}

	httpClient := newPublicOnlyHTTPSClient(dns, 60*time.Second)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	endpoint := receiver.JoinPath("/gsma/rsp2/es9plus/handleNotification")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "gsma-rsp-lpad")
	httpReq.Header.Set("X-Admin-Protocol", "gsma/rsp/v2.5.0")

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusNoContent {
		return nil, fmt.Errorf("SM-DP+ rejected notification with HTTP %d", resp.StatusCode)
	}

	result := &ReplayNotificationResult{Ok: true, Acknowledged: true}
	if onCard && client != nil {
		if rmErr := client.RemoveNotificationFromList(sgp22.SequenceNumber(req.SequenceNumber)); rmErr == nil || errors.Is(rmErr, sgp22.ErrNothingToDelete) {
			result.RemovedFromCard = true
		} else {
			return result, rmErr
		}
	}
	return result, nil
}

func RemoveEsimNotification(transport ApduTransport, sequenceNumber int64) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	err = client.RemoveNotificationFromList(sgp22.SequenceNumber(sequenceNumber))
	if errors.Is(err, sgp22.ErrNothingToDelete) {
		return nil
	}
	return err
}

func DownloadEsimProfile(ctx context.Context, transport ApduTransport, dns *DnsBridge, req DownloadProfileRequest, onProgress func(string)) (res *DownloadProfileResult, err error) {
	return downloadEsimProfileWithHTTP(ctx, transport, dns, req, onProgress, nil)
}

func downloadEsimProfileWithHTTP(
	ctx context.Context,
	transport ApduTransport,
	dns *DnsBridge,
	req DownloadProfileRequest,
	onProgress func(string),
	overrideHTTP *http.Client,
) (res *DownloadProfileResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	rawAC := strings.TrimSpace(req.ActivationCode)
	if err := validateActivationCodeSMDP(rawAC); err != nil {
		return nil, err
	}
	var ac lpa.ActivationCode
	if err := ac.UnmarshalText([]byte(rawAC)); err != nil {
		return nil, errors.New("invalid activation code")
	}
	if ac.SMDP == nil || ac.SMDP.Scheme != "https" || ac.SMDP.Hostname() == "" || ac.SMDP.User != nil {
		return nil, errors.New("invalid SM-DP+ address")
	}
	if overrideHTTP == nil {
		if err := validatePublicHost(ac.SMDP.Hostname()); err != nil {
			return nil, err
		}
	}
	aid, err := parsePreferredAID(req.AIDHex)
	if err != nil {
		return nil, err
	}
	// Preserve MDD-PATCH.md optional IMEI behavior (empty omits IMEI TLV, non-empty requires 15 digits).
	ac.IMEI = strings.TrimSpace(req.IMEI)
	ac.ConfirmationCode = req.ConfirmationCode

	client, _, err := newLPAClientWithAID(transport, dns, 90*time.Second, aid)
	if err != nil {
		return nil, err
	}
	if overrideHTTP != nil {
		client.HTTP.Client = overrideHTTP
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	out := &DownloadProfileResult{Ok: true}
	_, err = client.DownloadProfile(ctx, &ac, &lpa.DownloadOptions{
		OnProgress: func(stage lpa.DownloadStage) {
			if onProgress == nil {
				return
			}
			switch stage {
			case lpa.DownloadStageAuthenticateClient:
				onProgress("authenticate_client")
			case lpa.DownloadStageAuthenticateServer:
				onProgress("authenticate_server")
			case lpa.DownloadStageInstall:
				onProgress("install")
			}
		},
		OnConfirm: func(metadata *sgp22.ProfileInfo) bool {
			if metadata != nil {
				out.ICCID = metadata.ICCID.String()
				out.ServiceProviderName = metadata.ServiceProviderName
				out.ProfileName = metadata.ProfileName
			}
			return true
		},
		OnEnterConfirmationCode: func() string { return req.ConfirmationCode },
	})
	if err != nil {
		info := ClassifyDownloadError(err)
		return nil, &DownloadProfileError{DownloadErrorInfo: info, Err: err}
	}
	return out, nil
}

func toEsimNotification(meta *sgp22.NotificationMetadata, pending *bertlv.TLV) EsimNotification {
	item := EsimNotification{
		SequenceNumber: int64(meta.SequenceNumber),
		Event:          notificationEventLabel(meta.ProfileManagementOperation),
		ICCID:          meta.ICCID.String(),
		Address:        strings.TrimSpace(meta.Address),
	}
	if pending != nil {
		if raw, err := pending.MarshalBinary(); err == nil {
			item.PendingNotificationB64 = base64.StdEncoding.EncodeToString(raw)
		}
		if payload, err := json.Marshal(&sgp22.ES9HandleNotificationRequest{PendingNotification: pending}); err == nil {
			item.PendingNotificationJSON = string(payload)
		}
	}
	return item
}

func notificationEventLabel(event sgp22.NotificationEvent) string {
	switch event {
	case 0:
		return "install"
	case 1, 4:
		return "enable"
	case 2, 5:
		return "disable"
	case 3, 6:
		return "delete"
	case 7:
		return "rpm"
	default:
		return fmt.Sprintf("event-%d", event)
	}
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func validatePublicIP(addr netip.Addr) error {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() ||
		cgnatPrefix.Contains(addr) {
		return fmt.Errorf("refusing non-public IP address %s", addr)
	}
	return nil
}

func validatePublicHost(host string) error {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("refusing localhost receiver or SM-DP+ host")
	}
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return validatePublicIP(addr)
	}
	return nil
}

func validateActivationCodeSMDP(raw string) error {
	if !strings.HasPrefix(raw, "LPA:1$") {
		return errors.New("invalid activation code format")
	}
	parts := strings.Split(raw, "$")
	if len(parts) < 2 {
		return errors.New("invalid activation code format")
	}
	smdp := parts[1]
	if smdp == "" || strings.Contains(smdp, "://") || strings.ContainsAny(smdp, "/?#@ \t\r\n") {
		return errors.New("invalid SM-DP+ host in activation code")
	}
	u, err := url.Parse("https://" + smdp)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid SM-DP+ host in activation code")
	}
	if port := u.Port(); port != "" {
		v, pErr := strconv.Atoi(port)
		if pErr != nil || v < 1 || v > 65535 {
			return errors.New("invalid SM-DP+ port in activation code")
		}
	}
	return validatePublicHost(u.Hostname())
}

func newPublicOnlyHTTPSClient(dns *DnsBridge, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    rootci.TrustedRootCAs(),
			MinVersion: tls.VersionTLS12,
		},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if err := validatePublicHost(host); err != nil {
				return nil, err
			}
			var addrs []netip.Addr
			if dns != nil {
				addrs, err = dns.ResolveContext(ctx, network, host)
			} else {
				addrs, err = net.DefaultResolver.LookupNetIP(ctx, ipNetwork(network), host)
			}
			if err != nil {
				return nil, err
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no addresses resolved for %s", host)
			}
			for _, addr := range addrs {
				if err := validatePublicIP(addr); err != nil {
					return nil, err
				}
			}
			var lastErr error
			for _, addr := range addrs {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

func normalizeNotificationReceiverURL(address string) (*url.URL, error) {
	address = strings.TrimSpace(address)
	if address == "" || strings.Contains(address, "://") || strings.ContainsAny(address, "/?#@") {
		return nil, errors.New("invalid eUICC notification receiver address")
	}
	u, err := url.Parse("https://" + address)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid eUICC notification receiver URL")
	}
	if port := u.Port(); port != "" {
		v, err := strconv.Atoi(port)
		if err != nil || v < 1 || v > 65535 {
			return nil, errors.New("invalid eUICC notification receiver port")
		}
	}
	if err := validatePublicHost(u.Hostname()); err != nil {
		return nil, err
	}
	u.Path = ""
	return u, nil
}
