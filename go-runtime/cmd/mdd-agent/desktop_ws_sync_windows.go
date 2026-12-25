//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

const (
	browserAuthCloseCode        = websocket.StatusCode(4401)
	maxHistoricalSeenMessageIDs = 500
)

// --- WebSocket Snapshot & Delta Sync ---

func (e *desktopCommsEngine) runBrowserWSLoop(ctx context.Context, done chan struct{}, ident commsSessionIdentity) {
	defer close(done)
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		authExpired, gotSnapshot, err := e.runBrowserWSOnce(ctx, ident)
		if authExpired {
			e.handleAuthExpiredForGen(ident.gen)
			return
		}
		if ctx.Err() != nil {
			return
		}
		if gotSnapshot {
			attempt = 0
		}
		e.mu.Lock()
		if ctx.Err() != nil || !e.matchesSessionLocked(ident) {
			e.mu.Unlock()
			return
		}
		e.wssReconnects++
		e.wsState = "connecting"
		if err != nil {
			e.lastRefreshErr = err.Error()
		}
		delays := e.reconnectDelays
		e.mu.Unlock()
		e.emitChange()

		delay := 30 * time.Second
		if len(delays) > 0 {
			idx := min(attempt, len(delays)-1)
			delay = delays[idx]
		}
		attempt++
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (e *desktopCommsEngine) runBrowserWSOnce(ctx context.Context, ident commsSessionIdentity) (authExpired bool, gotSnapshot bool, err error) {
	e.mu.Lock()
	matched := e.matchesSessionLocked(ident)
	e.mu.Unlock()
	if !matched || ident.baseURL == "" || ident.client == nil || ident.token == "" {
		return false, false, context.Canceled
	}

	wsURL := strings.Replace(strings.Replace(ident.baseURL, "https://", "wss://", 1), "http://", "ws://", 1) + "/v1/browser/ws?auth_close=1"
	headers := http.Header{
		"Origin": []string{ident.origin},
		"Cookie": []string{"mdd_session=" + ident.token},
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
	sock, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient:      ident.client,
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return true, false, err
		}
		return false, false, err
	}
	defer sock.CloseNow()
	sock.SetReadLimit(4 << 20)

	e.mu.Lock()
	if !e.matchesSessionLocked(ident) {
		e.mu.Unlock()
		return false, false, context.Canceled
	}
	e.wsState = "connected"
	e.lastRefreshErr = ""
	e.mu.Unlock()
	e.emitChange()

	for {
		kind, payload, readErr := sock.Read(ctx)
		if readErr != nil {
			var closeErr websocket.CloseError
			if errors.As(readErr, &closeErr) && closeErr.Code == browserAuthCloseCode {
				return true, gotSnapshot, readErr
			}
			return false, gotSnapshot, readErr
		}
		if kind != websocket.MessageText || len(payload) == 0 {
			continue
		}
		var snap browserSnapshot
		if unmarshalErr := json.Unmarshal(payload, &snap); unmarshalErr != nil {
			continue
		}
		if snap.Type == "browser.heartbeat" {
			e.applyBrowserHeartbeat(ident, snap, gotSnapshot)
			continue
		}
		if snap.Type != "" && snap.Type != "browser.snapshot" {
			continue
		}
		gotSnapshot = true
		if e.applyBrowserSnapshotForSession(ident, snap) {
			e.triggerDeltaRefreshFor(ident)
		}
	}
}

func (e *desktopCommsEngine) applyBrowserHeartbeat(ident commsSessionIdentity, snap browserSnapshot, gotSnapshot bool) {
	e.mu.Lock()
	if !e.matchesSessionLocked(ident) {
		e.mu.Unlock()
		return
	}
	if !gotSnapshot && e.lastSnapshotID == 0 && len(e.devices) == 0 && e.lastSnapshotAt.IsZero() {
		e.mu.Unlock()
		return
	}
	at := snap.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	e.lastSnapshotAt = at
	e.mu.Unlock()
	e.emitChange()
}

func (e *desktopCommsEngine) applyBrowserSnapshot(snap browserSnapshot) {
	e.applyBrowserSnapshotGuarded(nil, snap)
}

func (e *desktopCommsEngine) applyBrowserSnapshotForSession(ident commsSessionIdentity, snap browserSnapshot) bool {
	return e.applyBrowserSnapshotGuarded(&ident, snap)
}

func (e *desktopCommsEngine) applyBrowserSnapshotGuarded(ident *commsSessionIdentity, snap browserSnapshot) bool {
	var newSMS []providermessages.Record
	var newIncoming []incomingCallItem

	var onNewSMS func(coreNotifyScope, providermessages.Record)
	var onIncoming func(coreNotifyScope, []incomingCallItem)
	var allIncoming []incomingCallItem
	var scope coreNotifyScope
	e.mu.Lock()
	if ident != nil && !e.matchesSessionLocked(*ident) {
		e.mu.Unlock()
		return false
	}
	e.lastSnapshotAt = snap.At
	if e.lastSnapshotAt.IsZero() {
		e.lastSnapshotAt = time.Now().UTC()
	}
	e.lastSnapshotID++
	if !sameLineProjections(e.lineProjections, snap.Lines) {
		e.lineProjections = append([]browserLineProjection(nil), snap.Lines...)
	}
	if !sameCatalog(e.catalog, snap.Catalog) {
		e.catalog = snap.Catalog
	}
	if snap.Devices != nil && !sameDevices(e.devices, snap.Devices) {
		e.devices = append([]coreDeviceProjection(nil), snap.Devices...)
	}
	if snap.Devices != nil {
		e.confirmedRemovedCards = append([]string(nil), snap.ConfirmedRemovedCards...)
	}
	if snap.Agents != nil && !sameAgents(e.agents, snap.Agents) {
		e.agents = append([]agentlink.ConnectionStatus(nil), snap.Agents...)
	}
	if !sameCellularIncoming(e.cellularCalls, snap.CellularCalls) {
		e.cellularCalls = append([]cellularmedia.IncomingCallView(nil), snap.CellularCalls...)
	}
	if !e.seededMessages {
		baseline := snap.At
		for _, m := range snap.Messages {
			if ts := coreMessageOrderingTime(m); ts.After(baseline) {
				baseline = ts
			}
		}
		if baseline.IsZero() {
			baseline = time.Now().UTC()
		}
		e.messageBaselineAt = baseline
		if snap.Messages == nil {
			e.seededMessages = true
		}
	}
	if snap.Messages != nil {
		newSMS = e.mergeMessagesWithBaselineLocked(snap.Messages, time.Time{})
	}
	allIncoming = e.collectIncomingCallsLocked()
	newIncoming = e.detectIncomingCallsLocked()
	onNewSMS = e.onCoreNewSMS
	onIncoming = e.onCoreIncoming
	scope = e.coreScopeLocked()
	e.mu.Unlock()

	for _, msg := range newSMS {
		e.notifyIncomingSMS(msg)
		if onNewSMS != nil {
			onNewSMS(scope, msg)
		}
	}
	for _, call := range newIncoming {
		e.notifyIncomingCall(call)
	}
	if onIncoming != nil {
		onIncoming(scope, allIncoming)
	}
	e.emitChange()
	return true
}

func coreMessageOrderingTime(m providermessages.Record) time.Time {
	if !m.ReceivedAt.IsZero() {
		return m.ReceivedAt
	}
	return m.ObservedAt
}

func (e *desktopCommsEngine) mergeMessagesLocked(incoming []providermessages.Record) []providermessages.Record {
	return e.mergeMessagesWithBaselineLocked(incoming, time.Time{})
}

func (e *desktopCommsEngine) mergeMessagesWithBaselineLocked(incoming []providermessages.Record, seedCutoff time.Time) []providermessages.Record {
	var newlyReceived []providermessages.Record
	if !e.seededMessages {
		maxTS := e.messageBaselineAt
		for _, m := range incoming {
			if _, seen := e.seenMessageIDs[m.EventID]; !seen {
				e.seenMessageIDs[m.EventID] = struct{}{}
				e.seenMessageOrder = append(e.seenMessageOrder, m.EventID)
			}
			if ts := coreMessageOrderingTime(m); ts.After(maxTS) {
				maxTS = ts
			}
		}
		if maxTS.IsZero() {
			maxTS = time.Now().UTC()
		}
		e.messageBaselineAt = maxTS
		e.seededMessages = true
		if !sameMessages(e.messages, incoming) {
			e.messages = sortMessagesDesc(incoming)
		}
		e.pruneSeenMessageIDsLocked()
		e.pruneSMSJournalLocked()
		return nil
	}

	byID := make(map[string]providermessages.Record, len(e.messages)+len(incoming))
	for _, m := range e.messages {
		byID[m.EventID] = m
	}
	for _, m := range incoming {
		if _, seen := e.seenMessageIDs[m.EventID]; !seen {
			e.seenMessageIDs[m.EventID] = struct{}{}
			e.seenMessageOrder = append(e.seenMessageOrder, m.EventID)
			ts := coreMessageOrderingTime(m)
			isHistoricalBackfill := !seedCutoff.IsZero() && (ts.IsZero() || !ts.After(seedCutoff))
			if !isHistoricalBackfill && m.Kind == providermessages.KindReceived {
				newlyReceived = append(newlyReceived, m)
				e.unreadSMSCount++
			}
		}
		byID[m.EventID] = m
	}
	merged := make([]providermessages.Record, 0, len(byID))
	for _, m := range byID {
		merged = append(merged, m)
	}
	merged = sortMessagesDesc(merged)
	if !sameMessages(e.messages, merged) {
		e.messages = merged
	}
	e.pruneSeenMessageIDsLocked()
	e.pruneSMSJournalLocked()
	return newlyReceived
}

func (e *desktopCommsEngine) pruneSeenMessageIDsLocked() {
	if len(e.seenMessageIDs) <= maxHistoricalSeenMessageIDs {
		return
	}
	active := make(map[string]struct{}, len(e.messages))
	for _, m := range e.messages {
		active[m.EventID] = struct{}{}
	}
	historicalCount := 0
	for _, id := range e.seenMessageOrder {
		if _, isActive := active[id]; !isActive {
			historicalCount++
		}
	}
	if historicalCount <= maxHistoricalSeenMessageIDs {
		return
	}
	toDrop := historicalCount - maxHistoricalSeenMessageIDs
	kept := e.seenMessageOrder[:0]
	for _, id := range e.seenMessageOrder {
		if _, isActive := active[id]; !isActive && toDrop > 0 {
			delete(e.seenMessageIDs, id)
			toDrop--
			continue
		}
		kept = append(kept, id)
	}
	e.seenMessageOrder = kept
}

func (e *desktopCommsEngine) detectIncomingCallsLocked() []incomingCallItem {
	current := e.collectIncomingCallsLocked()
	activeKeys := make(map[string]struct{}, len(current))
	var fresh []incomingCallItem
	for _, item := range current {
		activeKeys[item.EventKey] = struct{}{}
		if _, seen := e.seenIncomingCalls[item.EventKey]; !seen {
			e.seenIncomingCalls[item.EventKey] = struct{}{}
			fresh = append(fresh, item)
		}
	}
	// Prune cleared incoming keys so future calls with different event IDs trigger cleanly.
	for key := range e.seenIncomingCalls {
		if _, stillActive := activeKeys[key]; !stillActive {
			delete(e.seenIncomingCalls, key)
		}
	}
	return fresh
}

func (e *desktopCommsEngine) collectIncomingCallsLocked() []incomingCallItem {
	lineByID := make(map[string]linecatalog.Line, len(e.catalog.Lines))
	for _, l := range e.catalog.Lines {
		lineByID[l.ID] = l
	}
	var out []incomingCallItem
	seenVoWiFi := make(map[string]struct{})
	for _, lp := range e.lineProjections {
		if lp.Incoming != nil && lp.Incoming.CallID != "" {
			line := lineByID[lp.LineID]
			key := "vowifi:" + lp.LineID + ":" + lp.Incoming.CallID
			seenVoWiFi[key] = struct{}{}
			out = append(out, incomingCallItem{
				Source:         "core",
				EventKey:       key,
				Mode:           "vowifi",
				LineID:         lp.LineID,
				LineName:       firstNonEmpty(line.Name, lp.LineID),
				ExpectedCardID: line.CardID,
				CallID:         lp.Incoming.CallID,
				Caller:         firstNonEmpty(lp.Incoming.Caller, "未知号码"),
				Actionable:     true,
			})
		}
	}
	for lineID, st := range e.vowifiStatuses {
		if st.PendingIncomingCall != nil && st.PendingIncomingCall.CallID != "" {
			key := "vowifi:" + lineID + ":" + st.PendingIncomingCall.CallID
			if _, dup := seenVoWiFi[key]; dup {
				continue
			}
			line := lineByID[lineID]
			out = append(out, incomingCallItem{
				Source:         "core",
				EventKey:       key,
				Mode:           "vowifi",
				LineID:         lineID,
				LineName:       firstNonEmpty(line.Name, lineID),
				ExpectedCardID: line.CardID,
				CallID:         st.PendingIncomingCall.CallID,
				Caller:         firstNonEmpty(st.PendingIncomingCall.Caller, "未知号码"),
				Actionable:     true,
			})
		}
	}
	for _, cc := range e.cellularCalls {
		if cc.State != "ringing_in" {
			continue
		}
		line := lineByID[cc.LineID]
		out = append(out, incomingCallItem{
			Source:               "core",
			EventKey:             "cellular:" + cc.IncomingEventID,
			Mode:                 "cellular",
			LineID:               cc.LineID,
			LineName:             firstNonEmpty(line.Name, cc.LineID),
			ExpectedCardID:       firstNonEmpty(cc.CardID, line.CardID),
			CallID:               cc.IncomingEventID,
			Caller:               firstNonEmpty(cc.Number, "未知号码"),
			Actionable:           cc.Actionable,
			Blocked:              cc.Blocked,
			SIMSessionGeneration: cc.SIMSessionGeneration,
			NativeCallIndex:      cc.NativeCallIndex,
			CallOccurrence:       cc.Occurrence,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EventKey < out[j].EventKey })
	return out
}

func (e *desktopCommsEngine) triggerDeltaRefresh() {
	e.mu.Lock()
	ident := e.currentSessionIdentityLocked()
	e.mu.Unlock()
	if !ident.valid {
		return
	}
	e.triggerDeltaRefreshFor(ident)
}

func (e *desktopCommsEngine) triggerDeltaRefreshFor(ident commsSessionIdentity) {
	e.mu.Lock()
	if e.closed || !e.matchesSessionLocked(ident) {
		e.mu.Unlock()
		return
	}
	baseCtx := e.sessionCtx
	if baseCtx == nil {
		baseCtx = e.bgCtx
	}
	sessWG := e.sessionWG
	select {
	case e.deltaRefreshSem <- struct{}{}:
		e.bgWG.Add(1)
		if sessWG != nil {
			sessWG.Add(1)
		}
		e.mu.Unlock()
		go func() {
			defer e.bgWG.Done()
			if sessWG != nil {
				defer sessWG.Done()
			}
			defer func() { <-e.deltaRefreshSem }()
			ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
			defer cancel()
			_ = e.refreshDeltasForSession(ctx, ident)
		}()
	default:
		e.mu.Unlock()
	}
}

func (e *desktopCommsEngine) refreshDeltas(ctx context.Context) error {
	e.mu.Lock()
	ident := e.currentSessionIdentityLocked()
	e.mu.Unlock()
	if !ident.valid {
		return nil
	}
	return e.refreshDeltasForSession(ctx, ident)
}

func (e *desktopCommsEngine) refreshDeltasForSession(ctx context.Context, ident commsSessionIdentity) error {
	e.mu.Lock()
	if !e.matchesSessionLocked(ident) {
		e.mu.Unlock()
		return nil
	}
	lines := append([]linecatalog.Line(nil), e.catalog.Lines...)
	e.mu.Unlock()

	var msgOut struct {
		Messages []providermessages.Record `json:"messages"`
	}
	var convOut struct {
		Conversations []providermessages.Conversation `json:"conversations"`
	}
	var callsOut struct {
		Calls []callhistory.Record `json:"calls"`
	}
	var devOut struct {
		Devices               []coreDeviceProjection `json:"devices"`
		ConfirmedRemovedCards []string               `json:"confirmed_removed_cards"`
	}
	var agentsOut struct {
		Agents []agentlink.ConnectionStatus `json:"agents"`
	}

	var errs []error
	_, msgErr := e.doCoreJSONForSession(ctx, ident, http.MethodGet, "/v1/messages?limit=100", nil, &msgOut, nil)
	if msgErr != nil {
		errs = append(errs, msgErr)
	}
	if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodGet, "/v1/messages/conversations?all=true", nil, &convOut, nil); err != nil {
		// Older Core versions without ?all=true remain gracefully tolerated.
		_ = err
	}
	if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodGet, "/v1/calls?limit=100", nil, &callsOut, nil); err != nil {
		errs = append(errs, err)
	}
	if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodGet, "/v1/devices", nil, &devOut, nil); err != nil {
		errs = append(errs, err)
	}
	if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodGet, "/v1/agents", nil, &agentsOut, nil); err != nil {
		_ = err
	}

	vowifiUpdated := make(map[string]vowifiipc.Snapshot)
	for _, line := range lines {
		if !line.Enabled || line.Deleted {
			continue
		}
		var st vowifiipc.Snapshot
		if _, err := e.doCoreJSONForSession(ctx, ident, http.MethodGet, "/v1/lines/"+url.PathEscape(line.ID)+"/vowifi/status", nil, &st, nil); err == nil {
			vowifiUpdated[line.ID] = st
		}
	}

	var newSMS []providermessages.Record
	var newIncoming []incomingCallItem
	var allIncoming []incomingCallItem
	var onNewSMS func(coreNotifyScope, providermessages.Record)
	var onIncoming func(coreNotifyScope, []incomingCallItem)
	var scope coreNotifyScope
	changed := false

	e.mu.Lock()
	if !e.matchesSessionLocked(ident) {
		e.mu.Unlock()
		return nil
	}
	e.lastRefreshAt = time.Now().UTC()
	if len(errs) > 0 {
		e.lastRefreshErr = errs[0].Error()
	} else {
		e.lastRefreshErr = ""
	}
	if msgErr == nil && msgOut.Messages != nil {
		beforeLen := len(e.messages)
		if !e.seededMessages {
			e.seededDeltaMessages = true
			newSMS = e.mergeMessagesWithBaselineLocked(msgOut.Messages, time.Time{})
		} else if !e.seededDeltaMessages {
			e.seededDeltaMessages = true
			newSMS = e.mergeMessagesWithBaselineLocked(msgOut.Messages, e.messageBaselineAt)
		} else {
			newSMS = e.mergeMessagesWithBaselineLocked(msgOut.Messages, time.Time{})
		}
		if len(e.messages) != beforeLen || len(newSMS) > 0 {
			changed = true
		}
	}
	if convOut.Conversations != nil && !sameServerConversations(e.serverConversations, convOut.Conversations) {
		e.serverConversations = append([]providermessages.Conversation(nil), convOut.Conversations...)
		changed = true
	}
	if callsOut.Calls != nil && !sameCalls(e.calls, callsOut.Calls) {
		e.calls = append([]callhistory.Record(nil), callsOut.Calls...)
		changed = true
	}
	if devOut.Devices != nil && !sameDevices(e.devices, devOut.Devices) {
		e.devices = append([]coreDeviceProjection(nil), devOut.Devices...)
		changed = true
	}
	if devOut.Devices != nil && !slices.Equal(e.confirmedRemovedCards, devOut.ConfirmedRemovedCards) {
		e.confirmedRemovedCards = append([]string(nil), devOut.ConfirmedRemovedCards...)
		changed = true
	}
	if agentsOut.Agents != nil && !sameAgents(e.agents, agentsOut.Agents) {
		e.agents = append([]agentlink.ConnectionStatus(nil), agentsOut.Agents...)
		changed = true
	}
	for lineID, st := range vowifiUpdated {
		prev, ok := e.vowifiStatuses[lineID]
		if !ok || !sameVoWiFiStatus(prev, st) {
			e.vowifiStatuses[lineID] = st
			changed = true
		}
	}
	allIncoming = e.collectIncomingCallsLocked()
	newIncoming = e.detectIncomingCallsLocked()
	onNewSMS = e.onCoreNewSMS
	onIncoming = e.onCoreIncoming
	scope = e.coreScopeLocked()
	e.mu.Unlock()

	for _, msg := range newSMS {
		e.notifyIncomingSMS(msg)
		if onNewSMS != nil {
			onNewSMS(scope, msg)
		}
	}
	for _, call := range newIncoming {
		e.notifyIncomingCall(call)
	}
	if onIncoming != nil && (changed || len(newIncoming) > 0) {
		onIncoming(scope, allIncoming)
	}
	if changed || len(newSMS) > 0 || len(newIncoming) > 0 || len(errs) > 0 {
		e.emitChange()
	}
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

func (e *desktopCommsEngine) notifyIncomingCall(call incomingCallItem) {
	modeLabel := "VoWiFi"
	if call.Mode == "cellular" {
		modeLabel = "蜂窝"
	}
	title := "来电 · " + modeLabel
	body := fmt.Sprintf("%s (%s)", call.Caller, call.LineName)
	e.mu.Lock()
	cb := e.onDesktopNotify
	e.mu.Unlock()
	if cb != nil {
		cb("incoming_call", title, body)
	}
	if e.app == nil {
		return
	}
	e.app.SendNotification(fyne.NewNotification(title, body))
}

// --- sameRows Equality Checks (zero idle scroll thrashing / zero idle disk writes) ---

func sameLineProjections(a, b []browserLineProjection) bool {
	return len(a) == len(b) && reflect.DeepEqual(a, b)
}

func sameCatalog(a, b linecatalog.Snapshot) bool {
	return a.Revision == b.Revision && len(a.Lines) == len(b.Lines) && reflect.DeepEqual(a, b)
}

func sameDevices(a, b []coreDeviceProjection) bool {
	return len(a) == len(b) && reflect.DeepEqual(a, b)
}

func sameAgents(a, b []agentlink.ConnectionStatus) bool {
	return len(a) == len(b) && reflect.DeepEqual(a, b)
}

func sameServerConversations(a, b []providermessages.Conversation) bool {
	return len(a) == len(b) && reflect.DeepEqual(a, b)
}

func sameCellularIncoming(a, b []cellularmedia.IncomingCallView) bool {
	return len(a) == len(b) && reflect.DeepEqual(a, b)
}

func sameMessages(a, b []providermessages.Record) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].EventID != b[i].EventID || a[i].State != b[i].State || a[i].Body != b[i].Body {
			return false
		}
	}
	return true
}

func sameCalls(a, b []callhistory.Record) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Status != b[i].Status || a[i].CallID != b[i].CallID {
			return false
		}
	}
	return true
}

func sameVoWiFiStatus(a, b vowifiipc.Snapshot) bool {
	if a.LineID != b.LineID || a.Sequence != b.Sequence || a.IMS.Condition != b.IMS.Condition {
		return false
	}
	if (a.PendingIncomingCall == nil) != (b.PendingIncomingCall == nil) {
		return false
	}
	if a.PendingIncomingCall != nil && a.PendingIncomingCall.CallID != b.PendingIncomingCall.CallID {
		return false
	}
	if (a.ActiveCall == nil) != (b.ActiveCall == nil) {
		return false
	}
	if a.ActiveCall != nil && (a.ActiveCall.CallID != b.ActiveCall.CallID || a.ActiveCall.Condition != b.ActiveCall.Condition) {
		return false
	}
	return true
}
