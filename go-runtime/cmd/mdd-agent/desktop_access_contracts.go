package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// desktopLineCapabilities mirrors Phase 4 Core LineGrant capabilities for both
// communication-projection snapshots and Windows Desktop Bridge DTOs.
type desktopLineCapabilities struct {
	ViewAvailability    bool   `json:"view_availability"`
	DialOutbound        bool   `json:"dial_outbound"`
	ReceiveIncomingRing bool   `json:"receive_incoming_ring"`
	AnswerIncoming      bool   `json:"answer_incoming"`
	SendSMS             bool   `json:"send_sms"`
	ReadReceivedSMS     bool   `json:"read_received_sms"`
	ViewHistory         string `json:"view_history,omitempty"`
	MediaPrivacyPolicy  string `json:"media_privacy_policy,omitempty"`
}

func normalizeCorePrincipalRole(role, principalID string, authenticated bool) string {
	clean := strings.ToLower(strings.TrimSpace(role))
	switch clean {
	case "owner", "member":
		return clean
	case "":
		// Backward compatibility with legacy single-admin Core servers that omit role/principal_id.
		if authenticated && strings.TrimSpace(principalID) == "" {
			return "owner"
		}
		return ""
	default:
		return ""
	}
}

func isCoreMemberRole(role string) bool {
	return strings.ToLower(strings.TrimSpace(role)) == "member"
}

func resolveDesktopLineCapabilities(role string, explicit *desktopLineCapabilities, fallbackPolicy string) desktopLineCapabilities {
	cleanRole := strings.ToLower(strings.TrimSpace(role))
	if cleanRole == "" || cleanRole == "owner" {
		pol := strings.ToLower(strings.TrimSpace(fallbackPolicy))
		if pol == "" {
			pol = "direct_allowed"
		}
		return desktopLineCapabilities{
			ViewAvailability:    true,
			DialOutbound:        true,
			ReceiveIncomingRing: true,
			AnswerIncoming:      true,
			SendSMS:             true,
			ReadReceivedSMS:     true,
			ViewHistory:         "line_all",
			MediaPrivacyPolicy:  pol,
		}
	}
	if explicit == nil {
		// Fail closed for non-owner sessions lacking explicit capabilities.
		return desktopLineCapabilities{
			ViewHistory:        "own_only",
			MediaPrivacyPolicy: "relay_only",
		}
	}
	pol := strings.ToLower(strings.TrimSpace(explicit.MediaPrivacyPolicy))
	if pol == "" {
		pol = strings.ToLower(strings.TrimSpace(fallbackPolicy))
	}
	if pol != "direct_allowed" {
		pol = "relay_only"
	}
	hist := "own_only"
	if strings.ToLower(strings.TrimSpace(explicit.ViewHistory)) == "line_all" {
		hist = "line_all"
	}
	return desktopLineCapabilities{
		ViewAvailability:    explicit.ViewAvailability,
		DialOutbound:        explicit.DialOutbound,
		ReceiveIncomingRing: explicit.ReceiveIncomingRing,
		AnswerIncoming:      explicit.AnswerIncoming,
		SendSMS:             explicit.SendSMS,
		ReadReceivedSMS:     explicit.ReadReceivedSMS,
		ViewHistory:         hist,
		MediaPrivacyPolicy:  pol,
	}
}

// coreAPIError carries both legacy Core API fields and Phase 4 structured
// policy/authorization/quota metadata across the Go client and Desktop bridge.
type coreAPIError struct {
	Status              int    `json:"status,omitempty"`
	Code                string `json:"code,omitempty"`
	Detail              string `json:"detail,omitempty"`
	Layer               string `json:"layer,omitempty"`
	Reason              string `json:"reason,omitempty"`
	DispatchState       string `json:"dispatch_state,omitempty"`
	Dispatched          *bool  `json:"dispatched,omitempty"`
	Retryable           *bool  `json:"retryable,omitempty"`
	NormalizedE164      string `json:"normalized_e164,omitempty"`
	DestCountry         string `json:"dest_country,omitempty"`
	NumberClass         string `json:"number_class,omitempty"`
	Window              string `json:"window,omitempty"`
	Metric              string `json:"metric,omitempty"`
	Limit               *int64 `json:"limit,omitempty"`
	Used                *int64 `json:"used,omitempty"`
	Reserved            *int64 `json:"reserved,omitempty"`
	Requested           *int64 `json:"requested,omitempty"`
	ResetsAt            string `json:"resets_at,omitempty"`
	Capability          string `json:"capability,omitempty"`
	LineID              string `json:"line_id,omitempty"`
	PreDispatchRejected bool   `json:"pre_dispatch_rejected,omitempty"`
}

func (e *coreAPIError) Error() string {
	if e == nil {
		return ""
	}
	detail := e.Detail
	if detail == "" {
		detail = e.Reason
	}
	if detail != "" && e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s): %s", e.Status, e.Code, detail)
	}
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s)", e.Status, e.Code)
	}
	if detail != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, detail)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func (e *coreAPIError) BridgeErrorPayload(fallbackCode string) map[string]any {
	code := strings.TrimSpace(e.Code)
	if code == "" {
		code = fallbackCode
	}
	detail := strings.TrimSpace(e.Detail)
	if detail == "" {
		detail = e.Error()
	}
	out := map[string]any{
		"ok":     false,
		"code":   code,
		"detail": detail,
	}
	if e.Layer != "" {
		out["layer"] = e.Layer
	}
	if e.Reason != "" {
		out["reason"] = e.Reason
	}
	if e.DispatchState != "" {
		out["dispatch_state"] = e.DispatchState
	}
	if e.Dispatched != nil {
		out["dispatched"] = *e.Dispatched
	}
	if e.Retryable != nil {
		out["retryable"] = *e.Retryable
	}
	if e.NormalizedE164 != "" {
		out["normalized_e164"] = e.NormalizedE164
	}
	if e.DestCountry != "" {
		out["dest_country"] = e.DestCountry
	}
	if e.NumberClass != "" {
		out["number_class"] = e.NumberClass
	}
	if e.Window != "" {
		out["window"] = e.Window
	}
	if e.Metric != "" {
		out["metric"] = e.Metric
	}
	if e.Limit != nil {
		out["limit"] = *e.Limit
	}
	if e.Used != nil {
		out["used"] = *e.Used
	}
	if e.Reserved != nil {
		out["reserved"] = *e.Reserved
	}
	if e.Requested != nil {
		out["requested"] = *e.Requested
	}
	if e.ResetsAt != "" {
		out["resets_at"] = e.ResetsAt
	}
	if e.Capability != "" {
		out["capability"] = e.Capability
	}
	if e.LineID != "" {
		out["line_id"] = e.LineID
	}
	if e.PreDispatchRejected {
		out["pre_dispatch_rejected"] = true
	}
	return out
}

func parseStructuredCoreAPIError(status int, raw []byte) *coreAPIError {
	var parsed struct {
		Code           string `json:"code"`
		Detail         any    `json:"detail"`
		Error          string `json:"error"`
		Message        string `json:"message"`
		Layer          string `json:"layer"`
		Reason         string `json:"reason"`
		DispatchState  string `json:"dispatch_state"`
		Dispatched     *bool  `json:"dispatched"`
		Retryable      *bool  `json:"retryable"`
		NormalizedE164 string `json:"normalized_e164"`
		DestCountry    string `json:"dest_country"`
		NumberClass    string `json:"number_class"`
		Window         string `json:"window"`
		Metric         string `json:"metric"`
		Limit          *int64 `json:"limit"`
		Used           *int64 `json:"used"`
		Reserved       *int64 `json:"reserved"`
		Requested      *int64 `json:"requested"`
		ResetsAt       string `json:"resets_at"`
		Capability     string `json:"capability"`
		LineID         string `json:"line_id"`
	}
	_ = json.Unmarshal(raw, &parsed)

	apiErr := &coreAPIError{
		Status:         status,
		Code:           strings.TrimSpace(parsed.Code),
		Detail:         strings.TrimSpace(parsed.Error),
		Layer:          strings.TrimSpace(parsed.Layer),
		Reason:         strings.TrimSpace(parsed.Reason),
		DispatchState:  strings.TrimSpace(parsed.DispatchState),
		Dispatched:     parsed.Dispatched,
		Retryable:      parsed.Retryable,
		NormalizedE164: strings.TrimSpace(parsed.NormalizedE164),
		DestCountry:    strings.TrimSpace(parsed.DestCountry),
		NumberClass:    strings.TrimSpace(parsed.NumberClass),
		Window:         strings.TrimSpace(parsed.Window),
		Metric:         strings.TrimSpace(parsed.Metric),
		Limit:          parsed.Limit,
		Used:           parsed.Used,
		Reserved:       parsed.Reserved,
		Requested:      parsed.Requested,
		ResetsAt:       strings.TrimSpace(parsed.ResetsAt),
		Capability:     strings.TrimSpace(parsed.Capability),
		LineID:         strings.TrimSpace(parsed.LineID),
	}
	if apiErr.Detail == "" && strings.TrimSpace(parsed.Message) != "" {
		apiErr.Detail = strings.TrimSpace(parsed.Message)
	}
	switch d := parsed.Detail.(type) {
	case string:
		if strings.TrimSpace(d) != "" {
			apiErr.Detail = strings.TrimSpace(d)
		}
	case map[string]any:
		if msg, ok := d["message"].(string); ok && strings.TrimSpace(msg) != "" {
			apiErr.Detail = strings.TrimSpace(msg)
		}
		if code, ok := d["code"].(string); ok && apiErr.Code == "" {
			apiErr.Code = strings.TrimSpace(code)
		}
		if reason, ok := d["reason"].(string); ok && apiErr.Reason == "" {
			apiErr.Reason = strings.TrimSpace(reason)
		}
		if layer, ok := d["layer"].(string); ok && apiErr.Layer == "" {
			apiErr.Layer = strings.TrimSpace(layer)
		}
		if ds, ok := d["dispatch_state"].(string); ok && apiErr.DispatchState == "" {
			apiErr.DispatchState = strings.TrimSpace(ds)
		}
	}

	if apiErr.DispatchState == "not_dispatched" || (apiErr.Dispatched != nil && !*apiErr.Dispatched) {
		apiErr.PreDispatchRejected = true
	}
	switch strings.ToLower(apiErr.Code) {
	case "destination_rejected", "quota_exceeded", "grant_revoked",
		"media_privacy_policy_required", "owner_required", "host_only":
		apiErr.PreDispatchRejected = true
	}
	return apiErr
}

func isDefinitiveNotDispatchedCoreError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *coreAPIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	if apiErr.PreDispatchRejected {
		return true
	}
	if apiErr.DispatchState == "not_dispatched" || (apiErr.Dispatched != nil && !*apiErr.Dispatched) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(apiErr.Code)) {
	case "destination_rejected", "quota_exceeded", "grant_revoked",
		"media_privacy_policy_required", "owner_required", "host_only":
		return true
	default:
		return false
	}
}

// incomingCallItem uses explicit snake_case JSON tags so the desktop loopback
// bridge SSE snapshot and /calls/answer / /calls/reject payloads match React.
type incomingCallItem struct {
	Source               string `json:"source"`
	EventKey             string `json:"event_key"`
	Mode                 string `json:"mode"`
	LineID               string `json:"line_id"`
	LineName             string `json:"line_name"`
	ExpectedCardID       string `json:"expected_card_id,omitempty"`
	CallID               string `json:"call_id"`
	IncomingEventID      string `json:"incoming_event_id,omitempty"`
	Caller               string `json:"caller"`
	Actionable           bool   `json:"actionable"`
	CanAnswer            bool   `json:"can_answer"`
	CanReject            bool   `json:"can_reject"`
	Blocked              string `json:"blocked,omitempty"`
	AnsweredElsewhere    bool   `json:"answered_elsewhere,omitempty"`
	HostAgentID          string `json:"host_agent_id,omitempty"`
	HostLabel            string `json:"host_label,omitempty"`
	ProviderKind         string `json:"provider_kind,omitempty"`
	ExecutionRevision    uint64 `json:"execution_revision,omitempty"`
	SIMSessionGeneration string `json:"sim_session_generation,omitempty"`
	NativeCallIndex      int    `json:"native_call_index,omitempty"`
	CallOccurrence       uint64 `json:"call_occurrence,omitempty"`
}

func filterIncomingCallsByRole(items []incomingCallItem, role string, capsByLine map[string]desktopLineCapabilities) []incomingCallItem {
	out := make([]incomingCallItem, 0, len(items))
	member := isCoreMemberRole(role)
	for _, item := range items {
		if item.Source == "local" || !member {
			item.CanAnswer = true
			item.CanReject = true
			out = append(out, item)
			continue
		}
		caps, ok := capsByLine[item.LineID]
		if !ok || !caps.ReceiveIncomingRing {
			continue
		}
		item.CanAnswer = caps.AnswerIncoming
		item.CanReject = caps.AnswerIncoming
		out = append(out, item)
	}
	return out
}

func shouldSuppressRevokedMissedCalls(prevGrantRev, nextGrantRev uint64, prevPrincipal, nextPrincipal string) bool {
	if prevGrantRev > 0 && nextGrantRev > prevGrantRev {
		return true
	}
	if prevPrincipal != "" && nextPrincipal != "" && prevPrincipal != nextPrincipal {
		return true
	}
	return false
}

// desktopCatalogLineCandidate + desktopProjectedLineCandidate provide a
// portable unified granted-line resolver so member sessions (whose catalog is
// empty by design) still resolve granted Core-managed and hosted lines.
type desktopCatalogLineCandidate struct {
	ID      string
	Name    string
	CardID  string
	MSISDN  string
	Enabled bool
	Deleted bool
}

type desktopProjectedLineCandidate struct {
	LineID             string
	Name               string
	CardID             string
	MSISDN             string
	Enabled            bool
	GrantID            string
	Capabilities       *desktopLineCapabilities
	MediaPrivacyPolicy string
}

type desktopResolvedCoreLine struct {
	ID                 string
	Name               string
	CardID             string
	MSISDN             string
	Enabled            bool
	GrantID            string
	Capabilities       *desktopLineCapabilities
	MediaPrivacyPolicy string
}

func resolveDesktopCoreLine(
	lineID string,
	catalogLines []desktopCatalogLineCandidate,
	projectedLines []desktopProjectedLineCandidate,
	hostedMeta map[string]hostedLineMetadata,
) (desktopResolvedCoreLine, bool) {
	target := strings.TrimSpace(lineID)
	if target == "" {
		return desktopResolvedCoreLine{}, false
	}

	var proj *desktopProjectedLineCandidate
	for i := range projectedLines {
		if strings.TrimSpace(projectedLines[i].LineID) == target {
			cp := projectedLines[i]
			proj = &cp
			break
		}
	}
	meta, hasMeta := hostedMeta[target]

	for _, c := range catalogLines {
		if c.Deleted || strings.TrimSpace(c.ID) != target {
			continue
		}
		res := desktopResolvedCoreLine{
			ID:      c.ID,
			Name:    c.Name,
			CardID:  strings.TrimSpace(c.CardID),
			MSISDN:  strings.TrimSpace(c.MSISDN),
			Enabled: c.Enabled,
		}
		if proj != nil {
			if res.Name == "" {
				res.Name = strings.TrimSpace(proj.Name)
			}
			if res.CardID == "" {
				res.CardID = strings.TrimSpace(proj.CardID)
			}
			if res.MSISDN == "" {
				res.MSISDN = strings.TrimSpace(proj.MSISDN)
			}
			res.GrantID = strings.TrimSpace(proj.GrantID)
			res.Capabilities = proj.Capabilities
			res.MediaPrivacyPolicy = strings.TrimSpace(proj.MediaPrivacyPolicy)
		}
		if hasMeta {
			if res.CardID == "" {
				res.CardID = strings.TrimSpace(meta.CardID)
			}
			if res.MSISDN == "" {
				res.MSISDN = strings.TrimSpace(meta.MSISDN)
			}
		}
		return res, true
	}

	if proj != nil {
		name := strings.TrimSpace(proj.Name)
		cardID := strings.TrimSpace(proj.CardID)
		msisdn := strings.TrimSpace(proj.MSISDN)
		if hasMeta {
			if name == "" {
				name = strings.TrimSpace(meta.Name)
			}
			if cardID == "" {
				cardID = strings.TrimSpace(meta.CardID)
			}
			if msisdn == "" {
				msisdn = strings.TrimSpace(meta.MSISDN)
			}
		}
		if name == "" {
			name = target
		}
		return desktopResolvedCoreLine{
			ID:                 target,
			Name:               name,
			CardID:             cardID,
			MSISDN:             msisdn,
			Enabled:            proj.Enabled,
			GrantID:            strings.TrimSpace(proj.GrantID),
			Capabilities:       proj.Capabilities,
			MediaPrivacyPolicy: strings.TrimSpace(proj.MediaPrivacyPolicy),
		}, true
	}

	if hasMeta && !meta.Deleted {
		name := strings.TrimSpace(meta.Name)
		if name == "" {
			name = target
		}
		return desktopResolvedCoreLine{
			ID:      target,
			Name:    name,
			CardID:  strings.TrimSpace(meta.CardID),
			MSISDN:  strings.TrimSpace(meta.MSISDN),
			Enabled: true,
		}, true
	}

	return desktopResolvedCoreLine{}, false
}

// isMemberBlockedDesktopBridgePath blocks remote Core admin / fleet / remote eSIM
// / history deletion mutations for a Core member session while keeping ALL
// independent local-exclusive Windows VoWiFi, reader, proxy-pool, and local eSIM
// routes completely usable.
func isMemberBlockedDesktopBridgePath(path string) bool {
	p := strings.TrimSpace(path)
	if strings.HasPrefix(p, "/esim/remote/") {
		return true
	}
	if strings.HasPrefix(p, "/fleet/line/") ||
		strings.HasPrefix(p, "/fleet/candidates/") ||
		strings.HasPrefix(p, "/fleet/agent/") ||
		strings.HasPrefix(p, "/fleet/resource/") {
		return true
	}
	switch p {
	case "/messages/delete", "/messages/refresh-device", "/calls/history/delete":
		return true
	default:
		return false
	}
}
