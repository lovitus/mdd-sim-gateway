package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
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
	Source               string    `json:"source"`
	EventKey             string    `json:"event_key"`
	Mode                 string    `json:"mode"`
	LineID               string    `json:"line_id"`
	LineName             string    `json:"line_name"`
	ExpectedCardID       string    `json:"expected_card_id,omitempty"`
	CallID               string    `json:"call_id"`
	IncomingEventID      string    `json:"incoming_event_id,omitempty"`
	Caller               string    `json:"caller"`
	Actionable           bool      `json:"actionable"`
	CanAnswer            bool      `json:"can_answer"`
	CanReject            bool      `json:"can_reject"`
	Blocked              string    `json:"blocked,omitempty"`
	AnsweredElsewhere    bool      `json:"answered_elsewhere,omitempty"`
	HostAgentID          string    `json:"host_agent_id,omitempty"`
	HostLabel            string    `json:"host_label,omitempty"`
	ProviderKind         string    `json:"provider_kind,omitempty"`
	ExecutionRevision    uint64    `json:"execution_revision,omitempty"`
	SIMSessionGeneration string    `json:"sim_session_generation,omitempty"`
	NativeCallIndex      int       `json:"native_call_index,omitempty"`
	CallOccurrence       uint64    `json:"call_occurrence,omitempty"`
	FirstObservedAt      time.Time `json:"first_observed_at,omitempty"`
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

const coreAttentionOrphanGrace = 5 * time.Second

func classifyAttentionSMSThreadSource(explicitSource, threadKey string) string {
	switch strings.ToLower(strings.TrimSpace(explicitSource)) {
	case "core":
		return "core"
	case "local":
		return "local"
	}
	tk := strings.TrimSpace(threadKey)
	if strings.HasPrefix(tk, "core|") {
		return "core"
	}
	if strings.HasPrefix(tk, "local|") {
		return "local"
	}
	// Legacy conversationThreadKey("core", lineID, "", transport, peer) produces
	// a 3-part key "lineID|transport|peer" without a "core|" prefix.
	if parts := strings.Split(tk, "|"); len(parts) == 3 {
		lineID := strings.TrimSpace(parts[0])
		if lineID != "" && !strings.HasPrefix(lineID, "local:") {
			return "core"
		}
	}
	return "local"
}

func isCoreAttentionSMSThread(explicitSource, threadKey string) bool {
	return classifyAttentionSMSThreadSource(explicitSource, threadKey) == "core"
}

func isCoreAttentionMissedKey(missedKey string) bool {
	return strings.HasPrefix(strings.TrimSpace(missedKey), "missed:core:")
}

func extractMissedAttentionCallID(source, missedKey string) (string, bool) {
	prefix := "missed:" + strings.TrimSpace(source) + ":"
	key := strings.TrimSpace(missedKey)
	if !strings.HasPrefix(key, prefix) {
		return "", false
	}
	id := strings.TrimSpace(strings.TrimPrefix(key, prefix))
	return id, id != ""
}

func isExternallyAnsweredLiveIncomingState(state string, answeredElsewhere bool) bool {
	if answeredElsewhere {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "active", "answered", "connected", "in_call", "held":
		return true
	default:
		return false
	}
}

func isExternallyAnsweredCallHistoryRecord(status string, hasAnsweredAt bool) bool {
	if hasAnsweredAt {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active", "answered", "connected", "in_call", "held":
		return true
	default:
		return false
	}
}

// classifyCoreCallHistoryRecordOutcome distinguishes confirmed terminal outcomes
// from unresolved live/in-progress states so cached "ringing" or remotely
// "rejected" records never produce false missed-call badges or notifications.
func classifyCoreCallHistoryRecordOutcome(status string, hasAnsweredAt bool) string {
	if isExternallyAnsweredCallHistoryRecord(status, hasAnsweredAt) {
		return "answered"
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "rejected", "declined", "cancelled", "canceled", "busy":
		return "rejected"
	case "missed":
		return "missed"
	default:
		return "pending"
	}
}

// validateCoreSMSDeleteRequest enforces the three mutually exclusive Core
// DELETE /v1/messages modes (providermessages/store.go):
//  1. Specific event IDs (len(eventIDs) > 0, peer == "", !all)
//  2. Entire conversation (peer != "", len(eventIDs) == 0, !all)
//  3. Entire line/transport (all == true, peer == "", len(eventIDs) == 0)
func validateCoreSMSDeleteRequest(lineID, transport, peer string, eventIDs []string, all bool) error {
	cleanLine := strings.TrimSpace(lineID)
	cleanTransport := strings.TrimSpace(transport)
	cleanPeer := strings.TrimSpace(peer)
	if cleanLine == "" {
		return errors.New("line_id is required")
	}
	if cleanTransport != "" && cleanTransport != "vowifi" && cleanTransport != "cellular" {
		return fmt.Errorf("invalid sms transport: %q", cleanTransport)
	}
	if len(eventIDs) > 500 {
		return errors.New("too many event_ids (max 500)")
	}
	for _, id := range eventIDs {
		if strings.TrimSpace(id) == "" {
			return errors.New("event_ids must not contain blank values")
		}
	}
	if all {
		if cleanPeer != "" || len(eventIDs) > 0 {
			return errors.New("all=true cannot be combined with peer or event_ids")
		}
		return nil
	}
	if cleanPeer != "" && len(eventIDs) > 0 {
		return errors.New("event_ids deletion cannot be combined with peer (would delete entire conversation)")
	}
	if cleanPeer == "" && len(eventIDs) == 0 {
		return errors.New("one of event_ids, peer, or all=true is required")
	}
	return nil
}

// desktopCoreOwnerKey produces the canonical persistent Core account ownership
// key matching desktop_core_client_windows.go session identity semantics
// (origin/baseURL + account + principal + username).
func desktopCoreOwnerKey(baseURL, accountID, principalID, role, username string) string {
	b := strings.TrimRight(strings.ToLower(strings.TrimSpace(baseURL)), "/")
	if b == "" {
		return ""
	}
	normRole := normalizeCorePrincipalRole(role, principalID, true)
	normAccount := strings.ToLower(strings.TrimSpace(accountID))
	if normAccount == "" {
		normAccount = "default"
	}
	normPrincipal := strings.ToLower(strings.TrimSpace(principalID))
	if normPrincipal == "" {
		if normRole == "owner" {
			normPrincipal = "owner"
		} else {
			normPrincipal = strings.ToLower(strings.TrimSpace(username))
		}
	}
	normUser := strings.ToLower(strings.TrimSpace(username))
	return b + "|" + normAccount + "|" + normPrincipal + "|" + normUser
}

func isStaleOrphanedCoreAttentionEntry(tsNano int64, hydratedBefore time.Time) bool {
	if hydratedBefore.IsZero() {
		return false
	}
	if tsNano <= 0 {
		return true
	}
	return hydratedBefore.Sub(time.Unix(0, tsNano)) > coreAttentionOrphanGrace
}

type desktopCoreAttentionHydration struct {
	IncludeCore          bool
	ExpectedCoreOwnerKey string
	StoredCoreOwnerKey   string
	ConvsHydratedBefore  time.Time
	VisibleConvKeys      map[string]struct{}
	CallsHydratedBefore  time.Time
	CallsPageTruncated   bool
	OldestCallStartedAt  time.Time
	AnsweredCoreCallIDs  map[string]struct{}
	VisibleCoreCallIDs   map[string]struct{}
}

func projectVisibleDesktopAttention(
	unreadSMS map[string]string,
	unreadSMSSources map[string]string,
	unreadMissed map[string]struct{},
	timestamps map[string]int64,
	unreadCallStartedAt map[string]int64,
	hyd desktopCoreAttentionHydration,
) (smsCount int, missedCount int, perThread map[string]int, visibleMissedKeys map[string]bool, staleCoreSMSIDs []string, staleCoreMissedKeys []string) {
	perThread = make(map[string]int)
	visibleMissedKeys = make(map[string]bool)

	storedOwner := strings.TrimSpace(hyd.StoredCoreOwnerKey)
	expectedOwner := strings.TrimSpace(hyd.ExpectedCoreOwnerKey)
	// Fail closed: Core records are only visible/prunable when authenticated AND
	// the persisted CoreOwnerKey explicitly matches the expected active owner.
	// Unowned legacy Core records (storedOwner == "") and foreign records are hidden.
	effectiveIncludeCore := hyd.IncludeCore && storedOwner != "" && expectedOwner != "" && storedOwner == expectedOwner

	for evID, tk := range unreadSMS {
		explicitSrc := ""
		if unreadSMSSources != nil {
			explicitSrc = unreadSMSSources[evID]
		}
		if isCoreAttentionSMSThread(explicitSrc, tk) {
			if !effectiveIncludeCore {
				continue
			}
			if !hyd.ConvsHydratedBefore.IsZero() {
				if _, ok := hyd.VisibleConvKeys[tk]; !ok {
					ts := int64(0)
					if timestamps != nil {
						ts = timestamps["sms:"+evID]
					}
					if isStaleOrphanedCoreAttentionEntry(ts, hyd.ConvsHydratedBefore) {
						staleCoreSMSIDs = append(staleCoreSMSIDs, evID)
						continue
					}
				}
			}
		}
		smsCount++
		if tk != "" {
			perThread[tk]++
		}
	}

	for mk := range unreadMissed {
		if callID, isCore := extractMissedAttentionCallID("core", mk); isCore {
			if !effectiveIncludeCore {
				continue
			}
			if hyd.AnsweredCoreCallIDs != nil {
				if _, answered := hyd.AnsweredCoreCallIDs[callID]; answered {
					staleCoreMissedKeys = append(staleCoreMissedKeys, mk)
					continue
				}
			}
			if !hyd.CallsHydratedBefore.IsZero() {
				if _, ok := hyd.VisibleCoreCallIDs[callID]; !ok {
					ts := int64(0)
					if timestamps != nil {
						ts = timestamps["missed:"+mk]
					}
					if isStaleOrphanedCoreAttentionEntry(ts, hyd.CallsHydratedBefore) {
						callStartNano := int64(0)
						if unreadCallStartedAt != nil {
							callStartNano = unreadCallStartedAt[mk]
						}
						coveredByPage := !hyd.CallsPageTruncated ||
							(callStartNano > 0 && !hyd.OldestCallStartedAt.IsZero() && hyd.OldestCallStartedAt.Before(time.Unix(0, callStartNano)))
						if coveredByPage {
							staleCoreMissedKeys = append(staleCoreMissedKeys, mk)
							continue
						}
					}
				}
			}
		}
		missedCount++
		visibleMissedKeys[mk] = true
	}
	return smsCount, missedCount, perThread, visibleMissedKeys, staleCoreSMSIDs, staleCoreMissedKeys
}

func isValidStrictE164(s string) bool {
	if len(s) < 7 || len(s) > 16 || s[0] != '+' {
		return false
	}
	if s[1] < '1' || s[1] > '9' {
		return false
	}
	for i := 2; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// extractE164FromIMSURI extracts a strict international E.164 phone number
// (+[1-9][0-9]{5,14}) from a tel:, sip:, or sips: URI. IMSI-derived IMS URIs
// without a leading '+' (e.g. sip:234101234567890@ims...) return "".
func extractE164FromIMSURI(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "tel:"):
		s = s[4:]
	case strings.HasPrefix(lower, "sip:"):
		s = s[4:]
	case strings.HasPrefix(lower, "sips:"):
		s = s[5:]
	default:
		return ""
	}
	if idx := strings.IndexByte(s, '@'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, ';'); idx >= 0 {
		s = s[:idx]
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '-', '.', '(', ')':
			continue
		default:
			b.WriteByte(s[i])
		}
	}
	cleaned := b.String()
	if !isValidStrictE164(cleaned) {
		return ""
	}
	return cleaned
}

func extractE164FromURIs(uris []string) string {
	for _, u := range uris {
		if num := extractE164FromIMSURI(u); num != "" {
			return num
		}
	}
	return ""
}

func knownCarrierFromMCCMNC(mcc, mnc string) string {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	if mcc == "" || mnc == "" {
		return ""
	}
	if len(mnc) == 1 {
		mnc = "0" + mnc
	}
	key := mcc + "-" + mnc
	switch key {
	case "234-10":
		return "O2 / giffgaff"
	case "234-15":
		return "Vodafone UK"
	case "234-20":
		return "Three UK"
	case "234-30", "234-33":
		return "EE UK"
	case "460-00", "460-02", "460-04", "460-07", "460-08":
		return "中国移动"
	case "460-01", "460-06", "460-09":
		return "中国联通"
	case "460-03", "460-05", "460-11":
		return "中国电信"
	case "460-15":
		return "中国广电"
	case "454-00", "454-02", "454-19":
		return "CSL HK"
	case "454-03", "454-04", "454-05":
		return "3HK"
	case "454-06", "454-15", "454-17":
		return "SmarTone HK"
	case "454-12", "454-13":
		return "CMHK"
	case "455-01", "455-04":
		return "澳门电讯 CTM"
	case "455-02", "455-07":
		return "中国电信澳门"
	case "455-03", "455-05":
		return "3 Macau"
	default:
		return key
	}
}

func isHexString(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func splitGeneratedAgentSuffix(raw string) (prefix string, suffix string, ok bool) {
	s := strings.TrimSpace(raw)
	if len(s) <= 22 {
		return "", "", false
	}
	lower := strings.ToLower(s)
	// Match android-<uuid> or <prefix>-<long-hex-or-uuid>
	for _, p := range []string{"android-", "agent-shadow-", "agent-", "win-", "macos-", "linux-"} {
		if !strings.HasPrefix(lower, p) {
			continue
		}
		rest := s[len(p):]
		compactHex := strings.ReplaceAll(rest, "-", "")
		if len(compactHex) >= 16 && isHexString(compactHex) {
			return strings.TrimSuffix(p, "-"), compactHex, true
		}
	}
	// Bare UUID without prefix
	compactHex := strings.ReplaceAll(s, "-", "")
	if len(compactHex) == 32 && strings.Count(s, "-") == 4 && isHexString(compactHex) {
		return "", compactHex, true
	}
	return "", "", false
}

func isRawGeneratedAgentID(raw string) bool {
	_, _, ok := splitGeneratedAgentSuffix(raw)
	return ok
}

func isSyntheticCoreLineID(name, lineID string) bool {
	clean := strings.TrimSpace(name)
	if clean == "" {
		return true
	}
	if strings.TrimSpace(lineID) != "" && clean == strings.TrimSpace(lineID) {
		lower := strings.ToLower(clean)
		if strings.HasPrefix(lower, "line-") || strings.HasPrefix(lower, "hosted-") {
			return true
		}
	}
	return false
}

// compactAgentDisplayLabel prefers an explicit human label, then host OS
// hostname, and finally compacts generated UUID/hex agent IDs so desktop cards
// and pills stay concise and readable.
func compactAgentDisplayLabel(label, hostname, agentID string) string {
	lbl := strings.TrimSpace(label)
	host := strings.TrimSpace(hostname)
	id := strings.TrimSpace(agentID)

	if lbl != "" && !strings.EqualFold(lbl, id) && !isRawGeneratedAgentID(lbl) {
		return lbl
	}
	if host != "" {
		return host
	}
	candidate := lbl
	if candidate == "" {
		candidate = id
	}
	if prefix, hexTail, ok := splitGeneratedAgentSuffix(candidate); ok {
		short := hexTail[:4] + "…" + hexTail[len(hexTail)-4:]
		if strings.EqualFold(prefix, "android") {
			return "Android · " + short
		}
		return "Agent · " + short
	}
	return candidate
}

func agentTopologyHostname(ag agentlink.ConnectionStatus) string {
	if ag.Topology == nil || ag.Topology.Host == nil {
		return ""
	}
	return strings.TrimSpace(ag.Topology.Host.Hostname)
}
