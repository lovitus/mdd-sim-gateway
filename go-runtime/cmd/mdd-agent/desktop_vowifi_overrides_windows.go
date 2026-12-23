//go:build gui && windows

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

type localVoWiFiCarrierOverrides struct {
	Preset              string `json:"preset,omitempty"`                 // "auto" | "3gpp" | "uk_carriers" | "fr_free" | "de_o2" | "us_att" | "custom"
	EPDGAddress         string `json:"epdg_address,omitempty"`           // custom ePDG host/IP
	PCSCF               string `json:"pcscf,omitempty"`                  // comma/space separated P-CSCF addresses
	IMSAPN              string `json:"ims_apn,omitempty"`                // e.g. "ims"
	AccessNetworkInfo   string `json:"access_network_info,omitempty"`    // P-Access-Network-Info
	UserAgent           string `json:"user_agent,omitempty"`             // custom SIP User-Agent
	Codec               string `json:"codec,omitempty"`                  // "" (auto) | "AMR-WB" | "AMR" | "PCMU" | "PCMA"
	PDNFamily           string `json:"pdn_family,omitempty"`             // "" (auto) | "v4" | "v6" | "dual"
	SIPNetwork          string `json:"sip_network,omitempty"`            // "" (auto) | "tcp" | "udp"
	IDRMode             string `json:"idr_mode,omitempty"`               // "" (auto) | "apn" | "fqdn"
	UserEqualsPhoneMode string `json:"user_equals_phone_mode,omitempty"` // "" (auto) | "true" | "false"
}

type localVoWiFiOverridesState struct {
	SchemaVersion       int                                    `json:"schema_version"`
	AutoRegisterOnLocal bool                                   `json:"auto_register_on_local"`
	DefaultOverrides    localVoWiFiCarrierOverrides            `json:"default_overrides"`
	CardOverrides       map[string]localVoWiFiCarrierOverrides `json:"card_overrides,omitempty"`
}

type helperCarrierCompatResult struct {
	ProfileName       string `json:"profile_name,omitempty"`
	Score             int    `json:"score,omitempty"`
	EPDGFQDN          string `json:"epdg_fqdn,omitempty"`
	IMSAPN            string `json:"ims_apn,omitempty"`
	AccessNetworkInfo string `json:"access_network_info,omitempty"`
	AccessType        string `json:"access_type,omitempty"`
	PDNFamily         string `json:"pdn_family,omitempty"`
	SIPNetwork        string `json:"sip_network,omitempty"`
	Codec             string `json:"codec,omitempty"`
	UserAgent         string `json:"user_agent,omitempty"`
	VisitedNetworkID  string `json:"visited_network_id,omitempty"`
	UserEqualsPhone   bool   `json:"user_equals_phone"`
}

type dpapiVoWiFiOverridesStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)

	mu            sync.Mutex
	loaded        bool
	unreadableErr error
	state         localVoWiFiOverridesState
}

func defaultDPAPIVoWiFiOverridesStore() *dpapiVoWiFiOverridesStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &dpapiVoWiFiOverridesStore{
			loaded: true,
			state:  localVoWiFiOverridesState{SchemaVersion: 1, CardOverrides: make(map[string]localVoWiFiCarrierOverrides)},
		}
	}
	return newDPAPIVoWiFiOverridesStore(
		filepath.Join(baseDir, "MDD", "desktop-vowifi-overrides.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
}

func newDPAPIVoWiFiOverridesStore(path string, protect, unprotect func([]byte) ([]byte, error)) *dpapiVoWiFiOverridesStore {
	return &dpapiVoWiFiOverridesStore{
		path:      strings.TrimSpace(path),
		protect:   protect,
		unprotect: unprotect,
		state: localVoWiFiOverridesState{
			SchemaVersion: 1,
			CardOverrides: make(map[string]localVoWiFiCarrierOverrides),
		},
	}
}

func (s *dpapiVoWiFiOverridesStore) HealthError() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	return s.unreadableErr
}

func (s *dpapiVoWiFiOverridesStore) ensureLoadedLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	if s.state.CardOverrides == nil {
		s.state.CardOverrides = make(map[string]localVoWiFiCarrierOverrides)
	}
	if s.path == "" || s.unprotect == nil {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		s.unreadableErr = fmt.Errorf("read local VoWiFi overrides failed: %w", err)
		return
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		s.unreadableErr = fmt.Errorf("decode local VoWiFi overrides DPAPI envelope failed: %w", err)
		return
	}
	plain, err := s.unprotect(cipher)
	if err != nil {
		s.unreadableErr = fmt.Errorf("decrypt local VoWiFi overrides DPAPI failed: %w", err)
		return
	}
	defer clear(plain)
	var loaded localVoWiFiOverridesState
	if err := json.Unmarshal(plain, &loaded); err != nil {
		s.unreadableErr = fmt.Errorf("parse local VoWiFi overrides JSON failed: %w", err)
		return
	}
	if loaded.SchemaVersion == 0 {
		loaded.SchemaVersion = 1
	}
	if loaded.CardOverrides == nil {
		loaded.CardOverrides = make(map[string]localVoWiFiCarrierOverrides)
	}
	s.state = loaded
}

func (s *dpapiVoWiFiOverridesStore) cloneStateLocked() localVoWiFiOverridesState {
	cp := s.state
	cp.SchemaVersion = 1
	cp.CardOverrides = make(map[string]localVoWiFiCarrierOverrides, len(s.state.CardOverrides))
	for k, v := range s.state.CardOverrides {
		cp.CardOverrides[k] = v
	}
	return cp
}

func (s *dpapiVoWiFiOverridesStore) commitStateLocked(next localVoWiFiOverridesState) error {
	if s.unreadableErr != nil {
		return fmt.Errorf("refusing to overwrite unreadable local VoWiFi overrides: %w", s.unreadableErr)
	}
	if s.path == "" || s.protect == nil {
		return nil
	}
	next.SchemaVersion = 1
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	cipher, err := s.protect(raw)
	clear(raw)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(base64.StdEncoding.EncodeToString(cipher)), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (s *dpapiVoWiFiOverridesStore) Snapshot() localVoWiFiOverridesState {
	if s == nil {
		return localVoWiFiOverridesState{SchemaVersion: 1, CardOverrides: make(map[string]localVoWiFiCarrierOverrides)}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	cp := s.state
	cp.CardOverrides = make(map[string]localVoWiFiCarrierOverrides, len(s.state.CardOverrides))
	for k, v := range s.state.CardOverrides {
		cp.CardOverrides[k] = v
	}
	return cp
}

func (s *dpapiVoWiFiOverridesStore) EffectiveForCard(cardICCID string) localVoWiFiCarrierOverrides {
	snap := s.Snapshot()
	if key := strings.TrimSpace(cardICCID); key != "" {
		if ov, ok := snap.CardOverrides[key]; ok {
			return normalizeCarrierOverrides(ov)
		}
	}
	return normalizeCarrierOverrides(snap.DefaultOverrides)
}

type localVoWiFiCarrierOverridesPatch struct {
	Preset              *string `json:"preset,omitempty"`
	EPDGAddress         *string `json:"epdg_address,omitempty"`
	PCSCF               *string `json:"pcscf,omitempty"`
	IMSAPN              *string `json:"ims_apn,omitempty"`
	AccessNetworkInfo   *string `json:"access_network_info,omitempty"`
	UserAgent           *string `json:"user_agent,omitempty"`
	Codec               *string `json:"codec,omitempty"`
	PDNFamily           *string `json:"pdn_family,omitempty"`
	SIPNetwork          *string `json:"sip_network,omitempty"`
	IDRMode             *string `json:"idr_mode,omitempty"`
	UserEqualsPhoneMode *string `json:"user_equals_phone_mode,omitempty"`
}

func applyCarrierOverridesPatch(base localVoWiFiCarrierOverrides, patch localVoWiFiCarrierOverridesPatch) localVoWiFiCarrierOverrides {
	out := base
	if patch.Preset != nil {
		out.Preset = *patch.Preset
	}
	if patch.EPDGAddress != nil {
		out.EPDGAddress = *patch.EPDGAddress
	}
	if patch.PCSCF != nil {
		out.PCSCF = *patch.PCSCF
	}
	if patch.IMSAPN != nil {
		out.IMSAPN = *patch.IMSAPN
	}
	if patch.AccessNetworkInfo != nil {
		out.AccessNetworkInfo = *patch.AccessNetworkInfo
	}
	if patch.UserAgent != nil {
		out.UserAgent = *patch.UserAgent
	}
	if patch.Codec != nil {
		out.Codec = *patch.Codec
	}
	if patch.PDNFamily != nil {
		out.PDNFamily = *patch.PDNFamily
	}
	if patch.SIPNetwork != nil {
		out.SIPNetwork = *patch.SIPNetwork
	}
	if patch.IDRMode != nil {
		out.IDRMode = *patch.IDRMode
	}
	if patch.UserEqualsPhoneMode != nil {
		out.UserEqualsPhoneMode = *patch.UserEqualsPhoneMode
	}
	return normalizeCarrierOverrides(out)
}

func (s *dpapiVoWiFiOverridesStore) Save(cardICCID string, ov localVoWiFiCarrierOverrides, autoRegister *bool) error {
	if s == nil {
		return errors.New("overrides store unavailable")
	}
	norm := normalizeCarrierOverrides(ov)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	next := s.cloneStateLocked()
	if autoRegister != nil {
		next.AutoRegisterOnLocal = *autoRegister
	}
	if key := strings.TrimSpace(cardICCID); key != "" {
		next.CardOverrides[key] = norm
	} else {
		next.DefaultOverrides = norm
	}
	if err := s.commitStateLocked(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

// Patch updates only the non-nil fields in patch while preserving all other
// persisted carrier settings (such as PCSCF, SIPNetwork, Codec, UserAgent).
// In-memory state is published only after durable commit succeeds.
func (s *dpapiVoWiFiOverridesStore) Patch(cardICCID string, patch localVoWiFiCarrierOverridesPatch, autoRegister *bool) error {
	if s == nil {
		return errors.New("overrides store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	next := s.cloneStateLocked()
	if autoRegister != nil {
		next.AutoRegisterOnLocal = *autoRegister
	}
	hasPatchField := patch.Preset != nil || patch.EPDGAddress != nil || patch.PCSCF != nil ||
		patch.IMSAPN != nil || patch.AccessNetworkInfo != nil || patch.UserAgent != nil ||
		patch.Codec != nil || patch.PDNFamily != nil || patch.SIPNetwork != nil ||
		patch.IDRMode != nil || patch.UserEqualsPhoneMode != nil
	if hasPatchField {
		if key := strings.TrimSpace(cardICCID); key != "" {
			next.CardOverrides[key] = applyCarrierOverridesPatch(next.CardOverrides[key], patch)
		} else {
			next.DefaultOverrides = applyCarrierOverridesPatch(next.DefaultOverrides, patch)
		}
	}
	if err := s.commitStateLocked(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

func (s *dpapiVoWiFiOverridesStore) DeleteCardOverride(cardICCID string) error {
	if s == nil {
		return nil
	}
	key := strings.TrimSpace(cardICCID)
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	next := s.cloneStateLocked()
	delete(next.CardOverrides, key)
	if err := s.commitStateLocked(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

func normalizePDNFamilyValue(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ""
	case "v4", "ipv4":
		return "v4"
	case "v6", "ipv6":
		return "v6"
	case "dual", "v4v6", "ipv4v6":
		return "dual"
	default:
		return ""
	}
}

func normalizeCarrierOverrides(ov localVoWiFiCarrierOverrides) localVoWiFiCarrierOverrides {
	ov.Preset = strings.ToLower(strings.TrimSpace(ov.Preset))
	if ov.Preset == "" {
		ov.Preset = "auto"
	}
	ov.EPDGAddress = strings.TrimSpace(ov.EPDGAddress)
	ov.PCSCF = strings.TrimSpace(ov.PCSCF)
	ov.IMSAPN = strings.TrimSpace(ov.IMSAPN)
	ov.AccessNetworkInfo = strings.TrimSpace(ov.AccessNetworkInfo)
	ov.UserAgent = strings.TrimSpace(ov.UserAgent)
	switch strings.ToUpper(strings.TrimSpace(ov.Codec)) {
	case "AMR-WB", "AMR", "PCMU", "PCMA":
		ov.Codec = strings.ToUpper(strings.TrimSpace(ov.Codec))
	default:
		ov.Codec = ""
	}
	ov.PDNFamily = normalizePDNFamilyValue(ov.PDNFamily)
	switch strings.ToLower(strings.TrimSpace(ov.SIPNetwork)) {
	case "tcp", "udp":
		ov.SIPNetwork = strings.ToLower(strings.TrimSpace(ov.SIPNetwork))
	default:
		ov.SIPNetwork = ""
	}
	switch strings.ToLower(strings.TrimSpace(ov.IDRMode)) {
	case "apn", "fqdn":
		ov.IDRMode = strings.ToLower(strings.TrimSpace(ov.IDRMode))
	default:
		ov.IDRMode = ""
	}
	switch strings.ToLower(strings.TrimSpace(ov.UserEqualsPhoneMode)) {
	case "true", "false":
		ov.UserEqualsPhoneMode = strings.ToLower(strings.TrimSpace(ov.UserEqualsPhoneMode))
	default:
		ov.UserEqualsPhoneMode = ""
	}
	return ov
}

// applyOverridesToRegisterRequest overlays explicit user overrides onto regReq
// while leaving empty fields unset so mobilevowifi.ApplyCarrierCompat resolves
// exact SIM/carrier defaults automatically (never hardcoding AMR-WB when Auto).
func applyOverridesToRegisterRequest(regReq map[string]any, ov localVoWiFiCarrierOverrides) {
	ov = normalizeCarrierOverrides(ov)
	if ov.EPDGAddress != "" {
		regReq["epdg_address"] = ov.EPDGAddress
	}
	if ov.PCSCF != "" {
		parts := strings.FieldsFunc(ov.PCSCF, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
		})
		if len(parts) > 0 {
			regReq["pcscf"] = parts
		}
	}
	if ov.IMSAPN != "" {
		regReq["ims_apn"] = ov.IMSAPN
	}
	if ov.AccessNetworkInfo != "" {
		regReq["access_network_info"] = ov.AccessNetworkInfo
	}
	if ov.UserAgent != "" {
		regReq["user_agent"] = ov.UserAgent
	}
	if ov.Codec != "" {
		regReq["codec"] = ov.Codec
	}
	if ov.PDNFamily != "" {
		regReq["pdn_family"] = ov.PDNFamily
	}
	if ov.SIPNetwork != "" {
		regReq["sip_network"] = ov.SIPNetwork
	}
	if ov.IDRMode != "" {
		regReq["idr_mode"] = ov.IDRMode
	}
	if ov.UserEqualsPhoneMode == "true" {
		regReq["user_equals_phone"] = true
	} else if ov.UserEqualsPhoneMode == "false" {
		regReq["user_equals_phone"] = false
	}
}

type voWiFiCarrierPresetSpec struct {
	ID       string
	Label    string
	Override localVoWiFiCarrierOverrides
}

var builtInVoWiFiCarrierPresets = []voWiFiCarrierPresetSpec{
	{
		ID:    "auto",
		Label: "自动匹配 SIM 运营商兼容库 (推荐)",
		Override: localVoWiFiCarrierOverrides{
			Preset: "auto",
		},
	},
	{
		ID:    "3gpp",
		Label: "标准 3GPP 默认 (ims / TCP / Auto)",
		Override: localVoWiFiCarrierOverrides{
			Preset:     "3gpp",
			IMSAPN:     "ims",
			SIPNetwork: "tcp",
			IDRMode:    "apn",
		},
	},
	{
		ID:    "uk_carriers",
		Label: "英国运营商预设 (EE / CTExcel / O2 / Vodafone · 234/235)",
		Override: localVoWiFiCarrierOverrides{
			Preset:              "uk_carriers",
			IMSAPN:              "ims",
			PDNFamily:           "v6",
			SIPNetwork:          "tcp",
			IDRMode:             "apn",
			UserEqualsPhoneMode: "true",
		},
	},
	{
		ID:    "fr_free",
		Label: "法国 Free Mobile (208-15)",
		Override: localVoWiFiCarrierOverrides{
			Preset:              "fr_free",
			IMSAPN:              "ims",
			PDNFamily:           "v6",
			SIPNetwork:          "tcp",
			IDRMode:             "apn",
			UserEqualsPhoneMode: "true",
		},
	},
	{
		ID:    "de_o2",
		Label: "德国 O2 / Telefónica (262-07)",
		Override: localVoWiFiCarrierOverrides{
			Preset:     "de_o2",
			IMSAPN:     "ims",
			PDNFamily:  "dual",
			SIPNetwork: "tcp",
			IDRMode:    "apn",
		},
	},
	{
		ID:    "us_att",
		Label: "美国 AT&T / Cricket (310-410)",
		Override: localVoWiFiCarrierOverrides{
			Preset:     "us_att",
			IMSAPN:     "ims",
			PDNFamily:  "dual",
			SIPNetwork: "tcp",
			IDRMode:    "apn",
		},
	},
}

func (ws *windowsDesktopWorkspace) getVoWiFiOverridesStore() *dpapiVoWiFiOverridesStore {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.vowifiOverrides == nil {
		ws.vowifiOverrides = defaultDPAPIVoWiFiOverridesStore()
	}
	return ws.vowifiOverrides
}

func (ws *windowsDesktopWorkspace) showLocalVoWiFiOverridesModal(initialCardID string) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	store := ws.getVoWiFiOverridesStore()
	snap := store.Snapshot()

	// Build target scope options: Global Default + detected local ICCIDs + saved per-card ICCIDs.
	const defaultScopeLabel = "默认全局参数（未单独配置的 SIM）"
	scopeByLabel := map[string]string{defaultScopeLabel: ""}
	scopeOpts := []string{defaultScopeLabel}
	seenICCID := map[string]bool{}
	addCardOpt := func(iccid, readerHint string) {
		iccid = strings.TrimSpace(iccid)
		if iccid == "" || seenICCID[iccid] {
			return
		}
		seenICCID[iccid] = true
		lbl := "SIM " + middleRedactedICCID(iccid)
		if readerHint != "" {
			lbl += " (" + readerHint + ")"
		}
		scopeOpts = append(scopeOpts, lbl)
		scopeByLabel[lbl] = iccid
	}
	ws.mu.Lock()
	ls := ws.localStatus
	ws.mu.Unlock()
	if ls != nil {
		for _, r := range ls.Readers {
			if r.CardPresent && r.CardID != "" {
				addCardOpt(r.CardID, r.ReaderName)
			}
		}
	}
	savedKeys := make([]string, 0, len(snap.CardOverrides))
	for k := range snap.CardOverrides {
		savedKeys = append(savedKeys, k)
	}
	sort.Strings(savedKeys)
	for _, k := range savedKeys {
		addCardOpt(k, "已保存覆盖")
	}

	selectedScopeLabel := defaultScopeLabel
	if strings.TrimSpace(initialCardID) != "" {
		for lbl, cid := range scopeByLabel {
			if cid == strings.TrimSpace(initialCardID) {
				selectedScopeLabel = lbl
				break
			}
		}
	}

	presetLabels := make([]string, 0, len(builtInVoWiFiCarrierPresets)+1)
	presetByLabel := make(map[string]voWiFiCarrierPresetSpec, len(builtInVoWiFiCarrierPresets))
	presetLabelByID := make(map[string]string, len(builtInVoWiFiCarrierPresets))
	for _, p := range builtInVoWiFiCarrierPresets {
		presetLabels = append(presetLabels, p.Label)
		presetByLabel[p.Label] = p
		presetLabelByID[p.ID] = p.Label
	}
	const customPresetLabel = "自定义参数 (Custom)"
	presetLabels = append(presetLabels, customPresetLabel)

	codecOpts := []string{"自动 (运营商默认)", "AMR-WB", "AMR", "PCMU", "PCMA"}
	pdnOpts := []string{"自动 (Auto)", "IPv6 (v6)", "IPv4 (v4)", "双栈 (dual)"}
	sipOpts := []string{"自动 (Auto)", "TCP", "UDP"}
	idrOpts := []string{"自动 (Auto)", "APN (apn)", "FQDN (fqdn)"}
	uepOpts := []string{"自动 (Auto)", "强制启用 (true)", "强制关闭 (false)"}

	epdgEntry := widget.NewEntry()
	epdgEntry.SetPlaceHolder("留空按 SIM MCC/MNC 自动推导 epdg.epc...")
	pcscfEntry := widget.NewEntry()
	pcscfEntry.SetPlaceHolder("留空由 IKEv2 CFG_REPLY 自动下发，多个用逗号分隔")
	apnEntry := widget.NewEntry()
	apnEntry.SetPlaceHolder("留空自动（通常为 ims）")
	paniEntry := widget.NewEntry()
	paniEntry.SetPlaceHolder("留空按运营商兼容库自动生成 P-Access-Network-Info")
	uaEntry := widget.NewEntry()
	uaEntry.SetPlaceHolder("留空使用默认 SIP User-Agent")

	codecSel := widget.NewSelect(codecOpts, nil)
	pdnSel := widget.NewSelect(pdnOpts, nil)
	sipSel := widget.NewSelect(sipOpts, nil)
	idrSel := widget.NewSelect(idrOpts, nil)
	uepSel := widget.NewSelect(uepOpts, nil)
	presetSel := widget.NewSelect(presetLabels, nil)
	autoRegChk := widget.NewCheck("读卡器切至「本机独占」或启动发现本机独占卡时，自动注册本机 VoWiFi", nil)
	autoRegChk.SetChecked(snap.AutoRegisterOnLocal)
	statusLbl := guiLabel("", false)

	loadIntoForm := func(ov localVoWiFiCarrierOverrides) {
		ov = normalizeCarrierOverrides(ov)
		if lbl, ok := presetLabelByID[ov.Preset]; ok {
			presetSel.SetSelected(lbl)
		} else {
			presetSel.SetSelected(customPresetLabel)
		}
		epdgEntry.SetText(ov.EPDGAddress)
		pcscfEntry.SetText(ov.PCSCF)
		apnEntry.SetText(ov.IMSAPN)
		paniEntry.SetText(ov.AccessNetworkInfo)
		uaEntry.SetText(ov.UserAgent)
		switch ov.Codec {
		case "AMR-WB", "AMR", "PCMU", "PCMA":
			codecSel.SetSelected(ov.Codec)
		default:
			codecSel.SetSelected(codecOpts[0])
		}
		switch ov.PDNFamily {
		case "v6":
			pdnSel.SetSelected("IPv6 (v6)")
		case "v4":
			pdnSel.SetSelected("IPv4 (v4)")
		case "dual":
			pdnSel.SetSelected("双栈 (dual)")
		default:
			pdnSel.SetSelected(pdnOpts[0])
		}
		switch ov.SIPNetwork {
		case "tcp":
			sipSel.SetSelected("TCP")
		case "udp":
			sipSel.SetSelected("UDP")
		default:
			sipSel.SetSelected(sipOpts[0])
		}
		switch ov.IDRMode {
		case "apn":
			idrSel.SetSelected("APN (apn)")
		case "fqdn":
			idrSel.SetSelected("FQDN (fqdn)")
		default:
			idrSel.SetSelected(idrOpts[0])
		}
		switch ov.UserEqualsPhoneMode {
		case "true":
			uepSel.SetSelected("强制启用 (true)")
		case "false":
			uepSel.SetSelected("强制关闭 (false)")
		default:
			uepSel.SetSelected(uepOpts[0])
		}
	}

	readFromForm := func() localVoWiFiCarrierOverrides {
		presetID := "custom"
		if spec, ok := presetByLabel[presetSel.Selected]; ok {
			presetID = spec.ID
		}
		codecVal := ""
		if codecSel.Selected != codecOpts[0] {
			codecVal = codecSel.Selected
		}
		pdnVal := ""
		switch pdnSel.Selected {
		case "IPv6 (v6)":
			pdnVal = "v6"
		case "IPv4 (v4)":
			pdnVal = "v4"
		case "双栈 (dual)":
			pdnVal = "dual"
		}
		sipVal := ""
		switch sipSel.Selected {
		case "TCP":
			sipVal = "tcp"
		case "UDP":
			sipVal = "udp"
		}
		idrVal := ""
		switch idrSel.Selected {
		case "APN (apn)":
			idrVal = "apn"
		case "FQDN (fqdn)":
			idrVal = "fqdn"
		}
		uepVal := ""
		switch uepSel.Selected {
		case "强制启用 (true)":
			uepVal = "true"
		case "强制关闭 (false)":
			uepVal = "false"
		}
		return normalizeCarrierOverrides(localVoWiFiCarrierOverrides{
			Preset:              presetID,
			EPDGAddress:         epdgEntry.Text,
			PCSCF:               pcscfEntry.Text,
			IMSAPN:              apnEntry.Text,
			AccessNetworkInfo:   paniEntry.Text,
			UserAgent:           uaEntry.Text,
			Codec:               codecVal,
			PDNFamily:           pdnVal,
			SIPNetwork:          sipVal,
			IDRMode:             idrVal,
			UserEqualsPhoneMode: uepVal,
		})
	}

	scopeSel := widget.NewSelect(scopeOpts, func(sel string) {
		cid := scopeByLabel[sel]
		loadIntoForm(store.EffectiveForCard(cid))
	})
	presetSel.OnChanged = func(sel string) {
		if spec, ok := presetByLabel[sel]; ok {
			loadIntoForm(spec.Override)
		}
	}
	scopeSel.SetSelected(selectedScopeLabel)
	loadIntoForm(store.EffectiveForCard(scopeByLabel[selectedScopeLabel]))

	probeBtn := widget.NewButtonWithIcon("探测当前本机 SIM 推荐参数", theme.SearchIcon(), func() {
		statusLbl.SetText("正在从本机独占 SIM 与 helper 兼容库解析推荐参数…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			ws.mu.Lock()
			curLS := ws.localStatus
			ws.mu.Unlock()
			var targetReader *localReaderStatus
			if curLS != nil {
				for i := range curLS.Readers {
					r := curLS.Readers[i]
					if r.SharingMode == readerModeLocal && r.CardPresent {
						cp := r
						targetReader = &cp
						break
					}
				}
			}
			if targetReader == nil {
				doFyneUI(func() {
					statusLbl.SetText("未找到处于「本机独占」且已插卡的读卡器；请先切换读卡器为本机独占后再探测。")
				})
				return
			}
			ops := ws.getLocalOps()
			if ops == nil {
				doFyneUI(func() { statusLbl.SetText("本机管理通道不可用") })
				return
			}
			simID, err := ops.ReadSIMIdentity(ctx, localSIMIdentityRequest{
				ReaderName:          targetReader.ReaderName,
				OwnershipGeneration: targetReader.OwnershipGeneration,
			})
			if err != nil {
				doFyneUI(func() { statusLbl.SetText("读取 SIM 身份失败：" + err.Error()) })
				return
			}
			compat, err := ws.localVoWiFi.ResolveCarrierCompatViaHelper(ctx, simID)
			doFyneUI(func() {
				if err != nil {
					statusLbl.SetText("解析兼容库失败：" + err.Error())
					return
				}
				statusLbl.SetText(fmt.Sprintf("已匹配兼容配置 %s (得分 %d) · 推导 ePDG: %s · APN: %s · PDN: %s · SIP: %s · user=phone: %t · PANI: %s",
					guiPresent(compat.ProfileName), compat.Score, guiPresent(compat.EPDGFQDN),
					firstNonEmpty(compat.IMSAPN, "ims (默认)"), firstNonEmpty(compat.PDNFamily, "auto"),
					firstNonEmpty(compat.SIPNetwork, "tcp"), compat.UserEqualsPhone, guiPresent(compat.AccessNetworkInfo)))
			})
		})
	})

	var d dialog.Dialog
	resetBtn := widget.NewButton("恢复自动默认", func() {
		cid := scopeByLabel[scopeSel.Selected]
		if cid != "" {
			_ = store.DeleteCardOverride(cid)
		}
		loadIntoForm(localVoWiFiCarrierOverrides{Preset: "auto"})
		statusLbl.SetText("已恢复自动匹配默认参数（点击保存生效）")
	})
	cancelBtn := widget.NewButton("关闭", func() {
		if d != nil {
			d.Hide()
		}
	})
	saveBtn := widget.NewButtonWithIcon("保存参数", theme.DocumentSaveIcon(), func() {
		cid := scopeByLabel[scopeSel.Selected]
		ov := readFromForm()
		autoReg := autoRegChk.Checked
		if err := store.Save(cid, ov, &autoReg); err != nil {
			statusLbl.SetText("保存失败：" + err.Error())
			return
		}
		statusLbl.SetText("已保存到本地 DPAPI 存储（下次启动或重连本机 VoWiFi 生效）")
		if d != nil {
			d.Hide()
		}
		ws.renderNow()
	})
	saveBtn.Importance = widget.HighImportance

	form := widget.NewForm(
		widget.NewFormItem("生效范围", scopeSel),
		widget.NewFormItem("运营商预设", presetSel),
		widget.NewFormItem("ePDG 地址", epdgEntry),
		widget.NewFormItem("P-CSCF", pcscfEntry),
		widget.NewFormItem("IMS APN", apnEntry),
		widget.NewFormItem("PANI 接入头", paniEntry),
		widget.NewFormItem("语音编解码", codecSel),
		widget.NewFormItem("PDN 协议族", pdnSel),
		widget.NewFormItem("SIP 传输", sipSel),
		widget.NewFormItem("IKE IDr", idrSel),
		widget.NewFormItem("user=phone", uepSel),
		widget.NewFormItem("User-Agent", uaEntry),
	)

	body := container.NewVScroll(container.NewVBox(
		guiLabel("配置客户端本机 VoWiFi 注册参数（支持按 ICCID 覆盖，留空项自动沿用运营商兼容数据库，不硬编码覆盖 Codec）", false),
		container.NewHBox(probeBtn, resetBtn),
		form,
		autoRegChk,
		statusLbl,
	))
	body.SetMinSize(fyne.NewSize(600, 440))

	content := container.NewBorder(nil, container.NewVBox(widget.NewSeparator(), container.NewHBox(layout.NewSpacer(), cancelBtn, saveBtn)), nil, nil, body)
	d = dialog.NewCustomWithoutButtons("本机 VoWiFi 运营商预设与高级参数", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(640, 560))
	d.Show()
}
