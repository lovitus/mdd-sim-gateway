//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

func summarizeLineBlockers(lp browserLineProjection, vw vowifiipc.Snapshot) string {
	seen := make(map[string]bool)
	var parts []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		parts = append(parts, s)
	}
	for _, f := range lp.Facts {
		cond := strings.ToLower(strings.TrimSpace(string(f.Condition)))
		if cond == "blocked" || cond == "failed" || cond == "degraded" {
			lbl := string(f.Layer)
			if strings.TrimSpace(f.Code) != "" {
				lbl += ":" + strings.TrimSpace(f.Code)
			}
			add(lbl)
		}
	}
	if op, ok := lp.Operations["vowifi_call"]; ok && !op.Ready {
		for _, b := range op.Blocked {
			add(string(b))
		}
	}
	if len(parts) == 0 && vw.IMS.Code != "" && vw.IMS.Condition != "ready" {
		add("ims:" + vw.IMS.Code)
	}
	if len(parts) > 3 {
		parts = parts[:3]
	}
	return strings.Join(parts, ", ")
}

func mergeServerConversationSummaries(built []smsConversation, server []providermessages.Conversation, lines []linecatalog.Line) []smsConversation {
	if len(server) == 0 {
		return built
	}
	cardByLine := make(map[string]string, len(lines))
	for _, l := range lines {
		if !l.Deleted && strings.TrimSpace(l.CardID) != "" {
			cardByLine[l.ID] = strings.TrimSpace(l.CardID)
		}
	}
	idxByKey := make(map[string]int, (len(built)+len(server))*2)
	out := make([]smsConversation, 0, len(built)+len(server))
	for i := range built {
		cp := built[i]
		out = append(out, cp)
		idx := len(out) - 1
		idxByKey[cp.Key] = idx
		// Also index by (lineID|transport|peer) without cardID so summary merges seamlessly.
		idxByKey[conversationThreadKey("core", cp.LineID, "", cp.Transport, cp.Peer)] = idx
	}
	for _, sc := range server {
		cardID := cardByLine[sc.LineID]
		kWithCard := conversationThreadKey("core", sc.LineID, cardID, sc.Transport, sc.Peer)
		kNoCard := conversationThreadKey("core", sc.LineID, "", sc.Transport, sc.Peer)
		if idx, ok := idxByKey[kWithCard]; ok {
			if out[idx].TotalCount < sc.Count {
				out[idx].TotalCount = sc.Count
			}
			continue
		}
		if idx, ok := idxByKey[kNoCard]; ok {
			if out[idx].TotalCount < sc.Count {
				out[idx].TotalCount = sc.Count
			}
			continue
		}
		lastTs := sc.Last.ObservedAt
		if lastTs.IsZero() {
			lastTs = sc.Last.ReceivedAt
		}
		conv := smsConversation{
			Key:         kWithCard,
			Source:      "core",
			CardID:      cardID,
			LineID:      sc.LineID,
			Transport:   sc.Transport,
			Peer:        firstNonEmpty(sc.Peer, "unknown"),
			LastAt:      lastTs,
			Preview:     sc.Last.Body,
			TotalCount:  sc.Count,
			SummaryOnly: true,
		}
		if sc.Last.EventID != "" && sc.Last.Kind != providermessages.KindDelivery {
			conv.Messages = []providermessages.Record{sc.Last}
		}
		out = append(out, conv)
		idx := len(out) - 1
		idxByKey[kWithCard] = idx
		idxByKey[kNoCard] = idx
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastAt.Equal(out[j].LastAt) {
			return out[i].LastAt.After(out[j].LastAt)
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// --- Core Line Runtime, Catalog, Candidates, Fleet & History Client Methods ---

func (e *desktopCommsEngine) SetCoreLineVoWiFiRuntime(ctx context.Context, lineID, action, expectedCardID string) error {
	action = strings.ToLower(strings.TrimSpace(action))
	if action != "start" && action != "stop" {
		return errors.New("action must be start or stop")
	}
	body := map[string]any{
		"operation_id": newDesktopOpID("desktop-vowifi-" + action),
	}
	if strings.TrimSpace(expectedCardID) != "" {
		body["expected_card_id"] = strings.TrimSpace(expectedCardID)
	}
	path := fmt.Sprintf("/v1/lines/%s/vowifi/runtime/%s", url.PathEscape(strings.TrimSpace(lineID)), action)
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) TriggerCoreLineVoWiFiRegister(ctx context.Context, lineID, expectedCardID string) error {
	body := map[string]any{
		"operation_id":     newDesktopOpID("desktop-ims-reg"),
		"expected_card_id": strings.TrimSpace(expectedCardID),
	}
	path := fmt.Sprintf("/v1/lines/%s/vowifi/register", url.PathEscape(strings.TrimSpace(lineID)))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) GetCoreResourceLifecycle(ctx context.Context) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/resources/lifecycle", nil, &raw, nil); err != nil {
		return nil, err
	}
	return raw, nil
}

func (e *desktopCommsEngine) MutateCoreResourceLifecycle(ctx context.Context, kind, resourceID, action, label string) error {
	kind = strings.TrimSpace(kind)
	resourceID = strings.TrimSpace(resourceID)
	action = strings.TrimSpace(action)
	if kind == "" || resourceID == "" || action == "" {
		return errors.New("kind, resource_id, and action are required")
	}
	body := map[string]any{"action": action}
	if action == "set_label" {
		body["label"] = strings.TrimSpace(label)
	}
	path := fmt.Sprintf("/v1/resources/%s/%s/lifecycle", url.PathEscape(kind), url.PathEscape(resourceID))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) RetryCoreLineExitRecovery(ctx context.Context, lineID string) error {
	path := fmt.Sprintf("/v1/lines/%s/recovery", url.PathEscape(strings.TrimSpace(lineID)))
	var status struct {
		Revision  uint64 `json:"revision"`
		FailureID string `json:"failure_id"`
	}
	if err := e.doCoreJSON(ctx, http.MethodGet, path, nil, &status, nil); err != nil {
		return err
	}
	if strings.TrimSpace(status.FailureID) == "" {
		return errors.New("当前线路无待恢复的出口故障")
	}
	body := map[string]any{
		"expected_revision": status.Revision,
		"failure_id":        status.FailureID,
	}
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) UpdateCoreCatalogLine(ctx context.Context, lineID string, mutate func(*linecatalog.Line)) error {
	var snap linecatalog.Snapshot
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/catalog/lines", nil, &snap, nil); err != nil {
		return err
	}
	var target *linecatalog.Line
	for i := range snap.Lines {
		if snap.Lines[i].ID == lineID && !snap.Lines[i].Deleted {
			cp := snap.Lines[i]
			target = &cp
			break
		}
	}
	if target == nil {
		return errors.New("未找到目标线路")
	}
	if mutate != nil {
		mutate(target)
	}
	headers := map[string]string{
		"If-Match": `"` + strconv.FormatUint(snap.Revision, 10) + `"`,
	}
	path := "/v1/catalog/lines/" + url.PathEscape(lineID)
	if err := e.doCoreJSON(ctx, http.MethodPut, path, target, nil, headers); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

type coreLineCandidateView struct {
	ID            string `json:"id"`
	CardID        string `json:"card_id"`
	ICCID         string `json:"iccid"`
	MSISDN        string `json:"msisdn"`
	Carrier       string `json:"carrier"`
	AgentID       string `json:"agent_id"`
	DeviceID      string `json:"device_id"`
	ReaderName    string `json:"reader_name"`
	EquipmentID   string `json:"equipment_id"`
	SuggestedName string `json:"suggested_name"`
}

func (e *desktopCommsEngine) ListCoreLineCandidates(ctx context.Context) ([]coreLineCandidateView, uint64, error) {
	var out struct {
		CatalogRevision uint64                  `json:"catalog_revision"`
		Revision        uint64                  `json:"revision"`
		Candidates      []coreLineCandidateView `json:"candidates"`
	}
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/line-candidates", nil, &out, nil); err != nil {
		return nil, 0, err
	}
	rev := out.CatalogRevision
	if rev == 0 {
		rev = out.Revision
	}
	if rev == 0 {
		var cat linecatalog.Snapshot
		if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/catalog/lines", nil, &cat, nil); err == nil {
			rev = cat.Revision
		}
	}
	return out.Candidates, rev, nil
}

func (e *desktopCommsEngine) ClaimCoreLineCandidate(ctx context.Context, candidateID, name string, catalogRev uint64) error {
	if strings.TrimSpace(candidateID) == "" {
		return errors.New("candidate_id is required")
	}
	if catalogRev == 0 {
		var cat linecatalog.Snapshot
		if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/catalog/lines", nil, &cat, nil); err == nil {
			catalogRev = cat.Revision
		}
	}
	body := map[string]any{
		"schema_version": 1,
		"operation_id":   newDesktopOpID("desktop-line-claim"),
		"name":           strings.TrimSpace(name),
	}
	headers := map[string]string{
		"If-Match": `"` + strconv.FormatUint(catalogRev, 10) + `"`,
	}
	path := fmt.Sprintf("/v1/line-candidates/%s/claim", url.PathEscape(strings.TrimSpace(candidateID)))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, headers); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) ReadbackCoreReader(ctx context.Context, dev coreDeviceProjection) error {
	if dev.Reader == nil || dev.ObservedOnly {
		return errors.New("reader snapshot unavailable")
	}
	cardID := strings.TrimSpace(dev.Reader.CardID)
	if dev.AgentID == "" || dev.ProcessGeneration == "" || dev.Reader.ReaderName == "" || cardID == "" || dev.Reader.SessionGeneration == "" {
		return errors.New("reader readback identity incomplete")
	}
	body := map[string]any{
		"operation_id":           newDesktopOpID("desktop-reader-readback"),
		"process_generation":     dev.ProcessGeneration,
		"reader_name":            dev.Reader.ReaderName,
		"card_id":                cardID,
		"sim_session_generation": dev.Reader.SessionGeneration,
	}
	headers := map[string]string{
		"X-MDD-Agent-ID": dev.AgentID,
	}
	if err := e.doCoreJSON(ctx, http.MethodPost, "/v1/readers/readback", body, nil, headers); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) RestartCoreAgent(ctx context.Context, agentID, processGen string) error {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return errors.New("agent_id is required")
	}
	body := map[string]any{
		"operation_id":       newDesktopOpID("desktop-agent-restart"),
		"process_generation": strings.TrimSpace(processGen),
	}
	path := fmt.Sprintf("/v1/agents/%s/restart", url.PathEscape(agentID))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) SoftRestartCoreModem(ctx context.Context, lineID string, dev coreDeviceProjection) error {
	if dev.Modem == nil || dev.ObservedOnly {
		return errors.New("modem target unavailable")
	}
	cardID := strings.TrimSpace(dev.Modem.SIM.ICCID)
	sessGen := strings.TrimSpace(dev.Modem.SIM.SessionGeneration)
	target := agentlink.ModemControlIdentity{
		AgentID:              dev.AgentID,
		ProcessGeneration:    dev.ProcessGeneration,
		EquipmentID:          dev.Modem.EquipmentID,
		AttachmentID:         dev.Modem.AttachmentID,
		CardID:               cardID,
		SIMSessionGeneration: sessGen,
	}
	body := map[string]any{
		"operation_id":     newDesktopOpID("desktop-modem-soft-restart"),
		"expected_card_id": cardID,
		"equipment_id":     dev.Modem.EquipmentID,
		"expected_target":  target,
	}
	path := fmt.Sprintf("/v1/lines/%s/cellular/soft-restart", url.PathEscape(strings.TrimSpace(lineID)))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) GetCoreDeviceProfiles(ctx context.Context, deviceID string) ([]agentlink.ModemProfileView, error) {
	var out struct {
		Profiles []agentlink.ModemProfileView `json:"profiles"`
	}
	path := fmt.Sprintf("/v1/devices/%s/profiles", url.PathEscape(strings.TrimSpace(deviceID)))
	if err := e.doCoreJSON(ctx, http.MethodGet, path, nil, &out, nil); err != nil {
		return nil, err
	}
	return out.Profiles, nil
}

func (e *desktopCommsEngine) GetCoreDonorBudget(ctx context.Context, lineID string) (map[string]any, error) {
	var out map[string]any
	path := fmt.Sprintf("/v1/lines/%s/cellular/data/budget", url.PathEscape(strings.TrimSpace(lineID)))
	if err := e.doCoreJSON(ctx, http.MethodGet, path, nil, &out, nil); err != nil {
		return nil, err
	}
	return out, nil
}

func (e *desktopCommsEngine) HideOfflineCoreDevice(ctx context.Context, dev coreDeviceProjection) error {
	if !dev.ObservedOnly || strings.TrimSpace(dev.ObservationVersion) == "" {
		return errors.New("device is not proven offline")
	}
	body := map[string]any{
		"expected_observation": dev.ObservationVersion,
	}
	path := fmt.Sprintf("/v1/devices/%s/hide", url.PathEscape(strings.TrimSpace(dev.ID)))
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) LoadCoreConversationPage(ctx context.Context, lineID, transport, peer, before string) (providermessages.HistoryPage, error) {
	q := url.Values{}
	q.Set("page", "true")
	q.Set("line_id", strings.TrimSpace(lineID))
	q.Set("transport", strings.TrimSpace(transport))
	q.Set("peer", strings.TrimSpace(peer))
	if strings.TrimSpace(before) != "" {
		q.Set("before", strings.TrimSpace(before))
	}
	q.Set("limit", "100")

	var page providermessages.HistoryPage
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/messages?"+q.Encode(), nil, &page, nil); err != nil {
		return page, err
	}
	e.mu.Lock()
	// Merge fetched page messages into engine messages without triggering new-SMS notifications.
	byID := make(map[string]providermessages.Record, len(e.messages)+len(page.Messages))
	for _, m := range e.messages {
		byID[m.EventID] = m
	}
	for _, m := range page.Messages {
		if m.EventID != "" {
			if _, seen := e.seenMessageIDs[m.EventID]; !seen {
				e.seenMessageIDs[m.EventID] = struct{}{}
				e.seenMessageOrder = append(e.seenMessageOrder, m.EventID)
			}
			byID[m.EventID] = m
		}
	}
	merged := make([]providermessages.Record, 0, len(byID))
	for _, m := range byID {
		merged = append(merged, m)
	}
	e.messages = sortMessagesDesc(merged)
	cardID := ""
	if line, ok := e.findCatalogLineLocked(lineID); ok {
		cardID = line.CardID
	}
	kWithCard := conversationThreadKey("core", lineID, cardID, transport, peer)
	kNoCard := conversationThreadKey("core", lineID, "", transport, peer)
	if e.convoNextBefore == nil {
		e.convoNextBefore = make(map[string]string)
	}
	e.convoNextBefore[kWithCard] = page.NextBefore
	e.convoNextBefore[kNoCard] = page.NextBefore
	e.mu.Unlock()
	e.emitChange()
	return page, nil
}

func (e *desktopCommsEngine) DeleteCoreMessages(ctx context.Context, lineID, transport, peer string, eventIDs []string, all bool) (int, error) {
	return e.DeleteCoreMessagesForScope(ctx, e.CoreScope(), lineID, transport, peer, eventIDs, all)
}

func (e *desktopCommsEngine) DeleteCoreMessagesForScope(ctx context.Context, expectedScope coreNotifyScope, lineID, transport, peer string, eventIDs []string, all bool) (int, error) {
	cleanLine := strings.TrimSpace(lineID)
	cleanTransport := strings.TrimSpace(transport)
	cleanPeer := strings.TrimSpace(peer)
	cleanEventIDs := make([]string, 0, len(eventIDs))
	for _, id := range eventIDs {
		cleanEventIDs = append(cleanEventIDs, strings.TrimSpace(id))
	}
	if err := validateCoreSMSDeleteRequest(cleanLine, cleanTransport, cleanPeer, cleanEventIDs, all); err != nil {
		return 0, err
	}
	body := map[string]any{
		"line_id": cleanLine,
	}
	if cleanTransport != "" {
		body["transport"] = cleanTransport
	}
	if cleanPeer != "" {
		body["peer"] = cleanPeer
	}
	if len(cleanEventIDs) > 0 {
		body["event_ids"] = cleanEventIDs
	}
	if all {
		body["all"] = true
	}
	var out struct {
		Deleted int `json:"deleted"`
	}
	e.mu.Lock()
	if !e.authenticated || !expectedScope.Valid() || e.authSessionGen != expectedScope.AuthSessionGen || e.coreScopeLocked().OwnerKey != expectedScope.OwnerKey {
		e.mu.Unlock()
		return 0, &coreAPIError{Status: http.StatusConflict, Code: "core_session_changed", Detail: "Core session changed before deletion"}
	}
	ident := e.currentSessionIdentityLocked()
	e.mu.Unlock()
	if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodDelete, "/v1/messages", body, &out, nil); err != nil {
		return 0, err
	}
	// Prune deleted items locally right away across all 3 authoritative Core modes
	// before delta refresh completes, fenced to the issuing session identity.
	idSet := make(map[string]bool, len(cleanEventIDs))
	for _, id := range cleanEventIDs {
		idSet[id] = true
	}
	e.mu.Lock()
	if !e.matchesSessionLocked(ident) {
		e.mu.Unlock()
		return out.Deleted, nil
	}
	kept := make([]providermessages.Record, 0, len(e.messages))
	for _, m := range e.messages {
		if len(idSet) > 0 {
			if idSet[m.EventID] && m.LineID == cleanLine && (cleanTransport == "" || m.Transport == cleanTransport) {
				continue
			}
		} else if all {
			if m.LineID == cleanLine && (cleanTransport == "" || m.Transport == cleanTransport) {
				continue
			}
		} else if cleanPeer != "" {
			if m.LineID == cleanLine &&
				(cleanTransport == "" || m.Transport == cleanTransport) &&
				(m.Sender == cleanPeer || m.Recipient == cleanPeer) {
				continue
			}
		}
		kept = append(kept, m)
	}
	e.messages = kept
	if all || cleanPeer != "" {
		keptConv := make([]providermessages.Conversation, 0, len(e.serverConversations))
		for _, c := range e.serverConversations {
			if c.LineID == cleanLine &&
				(cleanTransport == "" || c.Transport == cleanTransport) &&
				(cleanPeer == "" || c.Peer == cleanPeer) {
				continue
			}
			keptConv = append(keptConv, c)
		}
		e.serverConversations = keptConv
	}
	e.mu.Unlock()
	e.emitChange()
	e.triggerDeltaRefreshFor(ident)
	return out.Deleted, nil
}

func (e *desktopCommsEngine) FetchCoreCalls(ctx context.Context, limit int) ([]callhistory.Record, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	e.mu.Lock()
	ident := e.currentSessionIdentityLocked()
	if !ident.valid {
		e.mu.Unlock()
		return nil, errors.New("Core operator session is not active")
	}
	e.refreshReqSeq++
	reqSeq := e.refreshReqSeq
	e.mu.Unlock()

	callsReqStartedAt := time.Now().UTC()
	var out struct {
		Calls []callhistory.Record `json:"calls"`
	}
	if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodGet, fmt.Sprintf("/v1/calls?limit=%d", limit), nil, &out, nil); err != nil {
		return nil, err
	}
	var onCallsRefreshed func(coreNotifyScope, bool, time.Time)
	var scope coreNotifyScope
	applied := false
	e.mu.Lock()
	if e.matchesSessionLocked(ident) && reqSeq >= e.appliedCallsRefreshSeq && out.Calls != nil {
		e.appliedCallsRefreshSeq = reqSeq
		e.calls = append([]callhistory.Record(nil), out.Calls...)
		e.callsHydratedBefore = callsReqStartedAt
		e.callsPageTruncated = len(out.Calls) >= limit
		var oldest time.Time
		for _, rec := range out.Calls {
			if !rec.StartedAt.IsZero() && (oldest.IsZero() || rec.StartedAt.Before(oldest)) {
				oldest = rec.StartedAt
			}
		}
		e.oldestCallStartedAt = oldest
		e.markExternallyAnsweredCallsLocked()
		onCallsRefreshed = e.onCoreCallsRefreshed
		scope = e.coreScopeLocked()
		applied = true
	}
	e.mu.Unlock()
	if applied {
		if onCallsRefreshed != nil {
			onCallsRefreshed(scope, true, callsReqStartedAt)
		}
		e.emitChange()
	}
	return out.Calls, nil
}

func (e *desktopCommsEngine) DeleteCoreCallHistory(ctx context.Context, ids []string, lineID, transport string, all bool) (int, error) {
	return e.DeleteCoreCallHistoryForScope(ctx, e.CoreScope(), ids, lineID, transport, all)
}

func (e *desktopCommsEngine) DeleteCoreCallHistoryForScope(ctx context.Context, expectedScope coreNotifyScope, ids []string, lineID, transport string, all bool) (int, error) {
	cleanLine := strings.TrimSpace(lineID)
	cleanTransport := strings.TrimSpace(transport)
	body := map[string]any{}
	if all {
		body["all"] = true
		body["line_id"] = cleanLine
		if cleanTransport != "" {
			body["transport"] = cleanTransport
		}
	} else {
		body["ids"] = ids
	}
	var out struct {
		Deleted int `json:"deleted"`
	}
	e.mu.Lock()
	if !e.authenticated || !expectedScope.Valid() || e.authSessionGen != expectedScope.AuthSessionGen || e.coreScopeLocked().OwnerKey != expectedScope.OwnerKey {
		e.mu.Unlock()
		return 0, &coreAPIError{Status: http.StatusConflict, Code: "core_session_changed", Detail: "Core session changed before deletion"}
	}
	ident := e.currentSessionIdentityLocked()
	e.mu.Unlock()
	if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodDelete, "/v1/calls", body, &out, nil); err != nil {
		return 0, err
	}
	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	e.mu.Lock()
	if !e.matchesSessionLocked(ident) {
		e.mu.Unlock()
		return out.Deleted, nil
	}
	kept := make([]callhistory.Record, 0, len(e.calls))
	for _, c := range e.calls {
		if !all && idSet[c.ID] {
			continue
		}
		if all && (cleanLine == "" || c.LineID == cleanLine) && (cleanTransport == "" || c.Transport == cleanTransport) {
			continue
		}
		kept = append(kept, c)
	}
	e.calls = kept
	e.mu.Unlock()
	e.emitChange()
	e.triggerDeltaRefreshFor(ident)
	return out.Deleted, nil
}

func (e *desktopCommsEngine) ReconcileCoreOperation(ctx context.Context, opID string) (map[string]any, error) {
	var out map[string]any
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/operations/"+url.PathEscape(strings.TrimSpace(opID)), nil, &out, nil); err != nil {
		return nil, err
	}
	e.triggerDeltaRefresh()
	return out, nil
}

func (e *desktopCommsEngine) ReconcileCurrentCall(ctx context.Context) (string, error) {
	e.mu.Lock()
	session := e.activeCall
	e.mu.Unlock()
	if session == nil {
		return "当前无活跃 Core 通话", nil
	}
	e.reconcileAmbiguousCall(ctx, session)
	e.mu.Lock()
	cur := e.activeCall
	e.mu.Unlock()
	if cur == nil {
		return "核对完成：该通话已在运营商/Core 侧结束", nil
	}
	return fmt.Sprintf("核对完成：通话状态 %s (%s)", cur.Phase, cur.Message), nil
}

// --- Remote Core Lines Directory, Runtime Controls & Candidate Claim Modal ---

func (ws *windowsDesktopWorkspace) showLinesDirectoryModal() {
	if ws.ctrl == nil || ws.ctrl.window == nil || ws.comms == nil {
		return
	}
	if !ws.comms.Snapshot().Authenticated {
		ws.showLoginModal()
		return
	}
	searchEntry := widget.NewEntry()
	searchEntry.SetPlaceHolder("按线路名、号码、ICCID、出口国家搜索…")
	statusLbl := guiLabel("", false)
	candidatesBox := container.NewVBox(guiLabel("正在检查待认领新插卡…", false))
	linesBox := container.NewVBox()

	var d dialog.Dialog
	var renderLines func()
	renderLines = func() {
		st := ws.comms.Snapshot()
		query := strings.ToLower(strings.TrimSpace(searchEntry.Text))
		projByID := make(map[string]browserLineProjection, len(st.LineProjections))
		for _, lp := range st.LineProjections {
			projByID[lp.LineID] = lp
		}
		objs := []fyne.CanvasObject{}
		for _, opt := range st.Lines {
			if opt.Source != "core" {
				continue
			}
			lineOpt := opt
			if query != "" {
				hay := strings.ToLower(lineOpt.Name + " " + lineOpt.LineID + " " + lineOpt.MSISDN + " " + lineOpt.CardID + " " + lineOpt.EgressCountry)
				if !strings.Contains(hay, query) {
					continue
				}
			}
			lp := projByID[lineOpt.LineID]
			factsSummary := []string{}
			for _, f := range lp.Facts {
				factsSummary = append(factsSummary, fmt.Sprintf("%s=%s", f.Layer, f.Condition))
			}
			header := formatDesktopLineOptionLabel(lineOpt)
			if lineOpt.EgressCountry != "" {
				header += " · 出口:" + strings.ToUpper(lineOpt.EgressCountry)
			}
			sub := "分层状态: " + firstNonEmpty(strings.Join(factsSummary, " · "), "等待快照")
			if lineOpt.BlockedSummary != "" {
				sub += " · 阻塞: " + lineOpt.BlockedSummary
			}

			pickBtn := widget.NewButton("选为当前线路", func() {
				ws.selectLineAndOpenComms(lineOpt, false)
				if d != nil {
					d.Hide()
				}
			})
			pickBtn.Importance = widget.HighImportance
			startBtn := widget.NewButton("启动 VoWiFi", func() {
				statusLbl.SetText("正在启动 " + lineOpt.Name + " VoWiFi 运行时…")
				ws.launchBG(func(baseCtx context.Context) {
					ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
					defer cancel()
					err := ws.comms.SetCoreLineVoWiFiRuntime(ctx, lineOpt.LineID, "start", lineOpt.CardID)
					doFyneUI(func() {
						if err != nil {
							statusLbl.SetText("启动失败：" + err.Error())
						} else {
							statusLbl.SetText("已发送启动 VoWiFi 指令")
							renderLines()
						}
					})
				})
			})
			stopBtn := widget.NewButton("停止 VoWiFi", func() {
				statusLbl.SetText("正在停止 " + lineOpt.Name + " VoWiFi 运行时…")
				ws.launchBG(func(baseCtx context.Context) {
					ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
					defer cancel()
					err := ws.comms.SetCoreLineVoWiFiRuntime(ctx, lineOpt.LineID, "stop", lineOpt.CardID)
					doFyneUI(func() {
						if err != nil {
							statusLbl.SetText("停止失败：" + err.Error())
						} else {
							statusLbl.SetText("已发送停止 VoWiFi 指令")
							renderLines()
						}
					})
				})
			})
			regBtn := widget.NewButton("重注册 IMS", func() {
				statusLbl.SetText("正在触发 " + lineOpt.Name + " IMS 注册…")
				ws.launchBG(func(baseCtx context.Context) {
					ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
					defer cancel()
					err := ws.comms.TriggerCoreLineVoWiFiRegister(ctx, lineOpt.LineID, lineOpt.CardID)
					doFyneUI(func() {
						if err != nil {
							statusLbl.SetText("重注册失败：" + err.Error())
						} else {
							statusLbl.SetText("已触发 IMS 注册")
						}
					})
				})
			})
			recBtn := widget.NewButton("重试出口恢复", func() {
				statusLbl.SetText("正在检查并触发 " + lineOpt.Name + " 出口恢复…")
				ws.launchBG(func(baseCtx context.Context) {
					ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
					defer cancel()
					err := ws.comms.RetryCoreLineExitRecovery(ctx, lineOpt.LineID)
					doFyneUI(func() {
						if err != nil {
							statusLbl.SetText("出口恢复：" + err.Error())
						} else {
							statusLbl.SetText("已触发出口恢复")
						}
					})
				})
			})
			editBtn := widget.NewButton("编辑线路", func() {
				ws.showEditCoreLineModal(lineOpt, func() {
					renderLines()
				})
			})

			objs = append(objs, container.NewVBox(
				guiLabel(header, true),
				guiLabel(sub, false),
				container.NewHBox(pickBtn, startBtn, stopBtn, regBtn, recBtn, editBtn),
				widget.NewSeparator(),
			))
		}
		if len(objs) == 0 {
			objs = append(objs, guiLabel("没有匹配的远程 Core 线路", false))
		}
		linesBox.Objects = objs
		linesBox.Refresh()
	}

	loadCandidates := func() {
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			cands, rev, err := ws.comms.ListCoreLineCandidates(ctx)
			doFyneUI(func() {
				if err != nil {
					candidatesBox.Objects = []fyne.CanvasObject{guiLabel("查询待认领插卡失败："+err.Error(), false)}
					candidatesBox.Refresh()
					return
				}
				if len(cands) == 0 {
					candidatesBox.Objects = []fyne.CanvasObject{guiLabel("当前无待认领的新插卡", false)}
					candidatesBox.Refresh()
					return
				}
				objs := []fyne.CanvasObject{}
				for _, c := range cands {
					cand := c
					cardID := firstNonEmpty(cand.ICCID, cand.CardID)
					nameEntry := widget.NewEntry()
					nameEntry.SetText(firstNonEmpty(cand.SuggestedName, cand.Carrier, "新线路-"+middleRedactedICCID(cardID)))
					claimBtn := widget.NewButton("一键认领为线路", func() {
						nm := strings.TrimSpace(nameEntry.Text)
						statusLbl.SetText("正在认领新插卡 " + middleRedactedICCID(cardID) + "…")
						ws.launchBG(func(bCtx context.Context) {
							cCtx, cCancel := context.WithTimeout(bCtx, 20*time.Second)
							defer cCancel()
							cErr := ws.comms.ClaimCoreLineCandidate(cCtx, cand.ID, nm, rev)
							doFyneUI(func() {
								if cErr != nil {
									statusLbl.SetText("认领失败：" + cErr.Error())
								} else {
									statusLbl.SetText("已成功认领新线路：" + nm)
									renderLines()
								}
							})
						})
					})
					claimBtn.Importance = widget.HighImportance
					objs = append(objs, container.NewVBox(
						guiLabel(fmt.Sprintf("待认领卡 · Agent: %s · ICCID: %s · 号码: %s", guiPresent(cand.AgentID), middleRedactedICCID(cardID), guiPresent(cand.MSISDN)), true),
						container.NewBorder(nil, nil, guiInlineLabel("线路名:", false), claimBtn, nameEntry),
						widget.NewSeparator(),
					))
				}
				candidatesBox.Objects = objs
				candidatesBox.Refresh()
			})
		})
	}

	searchEntry.OnChanged = func(string) { renderLines() }
	refreshBtn := widget.NewButtonWithIcon("刷新列表", theme.ViewRefreshIcon(), func() {
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			_ = ws.comms.RefreshNow(ctx)
			doFyneUI(func() {
				renderLines()
				loadCandidates()
			})
		})
	})
	closeBtn := widget.NewButton("关闭", func() {
		if d != nil {
			d.Hide()
		}
	})

	renderLines()
	loadCandidates()

	scroll := container.NewVScroll(container.NewVBox(
		guiLabel("新插卡发现与认领 (/v1/line-candidates)", true),
		candidatesBox,
		widget.NewSeparator(),
		guiLabel("远程 Core 托管线路目录与运行控制", true),
		linesBox,
	))
	scroll.SetMinSize(fyne.NewSize(740, 440))

	content := container.NewBorder(
		container.NewVBox(container.NewBorder(nil, nil, nil, refreshBtn, searchEntry), statusLbl, widget.NewSeparator()),
		container.NewVBox(widget.NewSeparator(), container.NewHBox(layout.NewSpacer(), closeBtn)),
		nil, nil,
		scroll,
	)
	d = dialog.NewCustomWithoutButtons("远程 Core 线路目录与托管控制", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(780, 580))
	d.Show()
}

func (ws *windowsDesktopWorkspace) showEditCoreLineModal(opt desktopLineOption, onSaved func()) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	nameEntry := widget.NewEntry()
	nameEntry.SetText(opt.Name)
	countryEntry := widget.NewEntry()
	countryEntry.SetText(opt.EgressCountry)
	countryEntry.SetPlaceHolder("两位国家代码，如 gb / us / fr（留空保持不变）")
	enabledChk := widget.NewCheck("启用该线路", nil)
	enabledChk.SetChecked(opt.Enabled)
	statusLbl := guiLabel("", false)

	var d dialog.Dialog
	cancelBtn := widget.NewButton("取消", func() {
		if d != nil {
			d.Hide()
		}
	})
	saveBtn := widget.NewButtonWithIcon("保存修改", theme.DocumentSaveIcon(), func() {
		newName := strings.TrimSpace(nameEntry.Text)
		newCountry := strings.ToLower(strings.TrimSpace(countryEntry.Text))
		newEnabled := enabledChk.Checked
		if newName == "" {
			statusLbl.SetText("线路名称不能为空")
			return
		}
		if newCountry != "" && len(newCountry) != 2 {
			statusLbl.SetText("出口国家代码必须为 2 位 ISO 字母（如 gb）")
			return
		}
		statusLbl.SetText("正在提交线路目录修改…")
		ws.launchBG(func(baseCtx context.Context) {
			ctx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
			defer cancel()
			err := ws.comms.UpdateCoreCatalogLine(ctx, opt.LineID, func(line *linecatalog.Line) {
				line.Name = newName
				line.Enabled = newEnabled
				if newCountry != "" {
					line.Network.EgressCountry = newCountry
				}
			})
			doFyneUI(func() {
				if err != nil {
					statusLbl.SetText("保存失败：" + err.Error())
					return
				}
				if d != nil {
					d.Hide()
				}
				if onSaved != nil {
					onSaved()
				}
			})
		})
	})
	saveBtn.Importance = widget.HighImportance

	content := container.NewVBox(
		guiLabel(fmt.Sprintf("线路 ID：%s · ICCID：%s", opt.LineID, middleRedactedICCID(guiPresent(opt.CardID))), true),
		widget.NewForm(
			widget.NewFormItem("线路名称", nameEntry),
			widget.NewFormItem("出口国家", countryEntry),
		),
		enabledChk,
		statusLbl,
		widget.NewSeparator(),
		container.NewHBox(layout.NewSpacer(), cancelBtn, saveBtn),
	)
	d = dialog.NewCustomWithoutButtons("编辑远程 Core 线路", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(480, 310))
	d.Show()
}

func (ws *windowsDesktopWorkspace) showCoreModemProfilesModal(dev coreDeviceProjection, onPick func(profileName string)) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	listBox := container.NewVBox(guiLabel("正在从 Core 读取 Modem APN 配置列表…", false))
	var d dialog.Dialog
	closeBtn := widget.NewButton("关闭", func() {
		if d != nil {
			d.Hide()
		}
	})
	content := container.NewBorder(
		guiLabel("选择 Modem APN Profile · "+dev.ID, true),
		container.NewHBox(layout.NewSpacer(), closeBtn),
		nil, nil,
		container.NewVScroll(listBox),
	)
	d = dialog.NewCustomWithoutButtons("Modem APN 配置列表", content, ws.ctrl.window)
	d.Resize(fyne.NewSize(520, 360))
	d.Show()

	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
		defer cancel()
		profiles, err := ws.comms.GetCoreDeviceProfiles(ctx, dev.ID)
		doFyneUI(func() {
			if err != nil {
				listBox.Objects = []fyne.CanvasObject{guiStatus("读取 APN 列表失败："+err.Error(), widget.DangerImportance)}
				listBox.Refresh()
				return
			}
			if len(profiles) == 0 {
				listBox.Objects = []fyne.CanvasObject{guiLabel("该 Modem 未报告可用 APN Profile", false)}
				listBox.Refresh()
				return
			}
			objs := []fyne.CanvasObject{}
			for _, p := range profiles {
				prof := p
				btn := widget.NewButton(fmt.Sprintf("%s (APN: %s · Auth: %s)", prof.Name, guiPresent(prof.APN), guiPresent(prof.Auth)), func() {
					if onPick != nil {
						onPick(prof.Name)
					}
					if d != nil {
						d.Hide()
					}
				})
				objs = append(objs, btn)
			}
			listBox.Objects = objs
			listBox.Refresh()
		})
	})
}

func (ws *windowsDesktopWorkspace) showCoreDonorBudgetModal(lineID string) {
	if ws.ctrl == nil || ws.ctrl.window == nil {
		return
	}
	bodyLbl := guiLabel("正在读取该线路 4G 流量租借预算…", false)
	var d dialog.Dialog
	closeBtn := widget.NewButton("关闭", func() {
		if d != nil {
			d.Hide()
		}
	})
	d = dialog.NewCustomWithoutButtons("4G 流量租借预算 ("+lineID+")", container.NewVBox(
		bodyLbl,
		widget.NewSeparator(),
		container.NewHBox(layout.NewSpacer(), closeBtn),
	), ws.ctrl.window)
	d.Resize(fyne.NewSize(520, 300))
	d.Show()

	ws.launchBG(func(baseCtx context.Context) {
		ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
		defer cancel()
		data, err := ws.comms.GetCoreDonorBudget(ctx, lineID)
		doFyneUI(func() {
			if err != nil {
				bodyLbl.SetText("读取流量预算失败：" + err.Error())
				return
			}
			raw, _ := json.MarshalIndent(data, "", "  ")
			bodyLbl.SetText(string(raw))
		})
	})
}
