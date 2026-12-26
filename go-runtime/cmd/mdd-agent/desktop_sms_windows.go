//go:build gui && windows

package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

const maxSubmittedSMSJournalEntries = 200

type smsJournalEntry struct {
	Key         string
	LineID      string
	Transport   string
	CardID      string
	Recipient   string
	Body        string
	OperationID string
	MessageID   string
	State       string // "pending" | "submitted" | "uncertain" | "failed"
	Error       string
}

type smsConversation struct {
	Key         string
	Source      string
	CardID      string
	LineID      string
	Transport   string
	Peer        string
	LastAt      time.Time
	Preview     string
	Unread      int
	TotalCount  int
	SummaryOnly bool
	Messages    []providermessages.Record
}

func conversationThreadKey(source, lineID, cardID, transport, peer string) string {
	src := strings.TrimSpace(source)
	if src == "" {
		if isLocalVoWiFiLineID(lineID) {
			src = "local"
		} else {
			src = "core"
		}
	}
	cid := strings.TrimSpace(cardID)
	if src == "core" && cid == "" {
		// Keep legacy Core thread key shape when CardID is absent.
		return lineID + "|" + transport + "|" + peer
	}
	return src + "|" + lineID + "|" + cid + "|" + transport + "|" + peer
}

// --- Idempotent SMS Send Journal & Conversations ---

func (e *desktopCommsEngine) SendSMS(ctx context.Context, lineID, transportPref, rawRecipient, body string) error {
	return e.SendSMSWithFence(ctx, lineID, transportPref, rawRecipient, body, desktopCoreSMSSendFence{})
}

func (e *desktopCommsEngine) SendSMSWithFence(ctx context.Context, lineID, transportPref, rawRecipient, body string, fence desktopCoreSMSSendFence) error {
	recipient, err := normalizeDialTarget(rawRecipient)
	if err != nil {
		return err
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return errors.New("短信内容不能为空")
	}

	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		return errors.New("请先登录 Core 操作员会话")
	}
	line, ok := e.findCatalogLineLocked(lineID)
	if !ok {
		e.mu.Unlock()
		return errors.New("未找到所选线路")
	}
	if isCoreMemberRole(e.role) {
		caps := e.lineCapabilitiesLocked(line.ID)
		if !caps.SendSMS {
			e.mu.Unlock()
			dispatched := false
			retryable := false
			return &coreAPIError{
				Status:              http.StatusForbidden,
				Code:                "grant_revoked",
				Layer:               "authorization",
				DispatchState:       "not_dispatched",
				Dispatched:          &dispatched,
				Retryable:           &retryable,
				LineID:              line.ID,
				Capability:          "send_sms",
				Detail:              "send_sms capability not granted for this line",
				PreDispatchRejected: true,
			}
		}
	}
	meta := e.hostedLineMetaLocked(line.ID)
	effectiveCardID, fenceErr := validateCoreSMSSendFence(line.ID, line.CardID, meta, fence)
	if fenceErr != nil {
		e.mu.Unlock()
		return fenceErr
	}
	transport := e.resolveSMSTransportLocked(line.ID, transportPref)
	if meta.isAgentHosted() && transport == "cellular" && !e.isLineOpReadyLocked(line.ID, "cellular_sms") {
		transport = "vowifi"
	}
	if transport == "" {
		e.mu.Unlock()
		return errors.New("当前线路没有就绪的短信传输通道")
	}
	journalKey := line.ID + "\x00" + transport + "\x00" + recipient + "\x00" + body
	entry := e.smsJournal[journalKey]
	if entry == nil || entry.State == "submitted" {
		opID := strings.TrimSpace(fence.ComposeOpID)
		if opID == "" {
			opID = newDesktopOpID("desktop-sms")
		}
		entry = &smsJournalEntry{
			Key:         journalKey,
			LineID:      line.ID,
			Transport:   transport,
			CardID:      effectiveCardID,
			Recipient:   recipient,
			Body:        body,
			OperationID: opID,
			MessageID:   newDesktopOpID("desktop-msg"),
			State:       "pending",
		}
		e.smsJournal[journalKey] = entry
		e.removeSMSJournalKeyOrderLocked(journalKey)
		e.smsJournalOrder = append(e.smsJournalOrder, journalKey)
	}
	opID := entry.OperationID
	msgID := entry.MessageID
	cardID := firstNonEmpty(effectiveCardID, entry.CardID)
	expectedExecRev := fence.ExpectedExecutionRevision
	if expectedExecRev == 0 && meta.ExecutionRevision > 0 {
		expectedExecRev = meta.ExecutionRevision
	}
	expectedHostAgent := firstNonEmpty(fence.ExpectedHostAgentID, meta.HostAgentID)
	e.mu.Unlock()

	var path string
	if transport == "cellular" {
		path = "/v1/lines/" + url.PathEscape(line.ID) + "/cellular/messages"
	} else {
		path = "/v1/lines/" + url.PathEscape(line.ID) + "/vowifi/messages/send"
	}
	reqBody := map[string]any{
		"operation_id":     opID,
		"message_id":       msgID,
		"expected_card_id": cardID,
		"recipient":        recipient,
		"body":             body,
	}
	if expectedExecRev > 0 {
		reqBody["expected_execution_revision"] = expectedExecRev
	}
	if expectedHostAgent != "" {
		reqBody["expected_host_agent_id"] = expectedHostAgent
	}
	var res map[string]any
	sendErr := e.doCoreJSON(ctx, http.MethodPost, path, reqBody, &res, nil)

	e.mu.Lock()
	if sendErr == nil {
		entry.State = "submitted"
		entry.Error = ""
		e.pruneSMSJournalLocked()
	} else if isAmbiguousCallStartError(sendErr) {
		entry.State = "uncertain"
		entry.Error = sendErr.Error()
	} else {
		// Definite 4xx rejection: allow a fresh operation_id on next user edit/attempt.
		delete(e.smsJournal, journalKey)
		e.removeSMSJournalKeyOrderLocked(journalKey)
	}
	e.mu.Unlock()

	if sendErr == nil {
		e.triggerDeltaRefresh()
	}
	e.emitChange()
	return sendErr
}

func (e *desktopCommsEngine) isLineOpReadyLocked(lineID, opName string) bool {
	for _, lp := range e.lineProjections {
		if lp.LineID == lineID {
			return lp.Operations[opName].Ready
		}
	}
	return false
}

func (e *desktopCommsEngine) resolveSMSTransportLocked(lineID, pref string) string {
	pref = strings.ToLower(strings.TrimSpace(pref))
	if pref == "vowifi" || pref == "cellular" {
		return pref
	}
	for _, lp := range e.lineProjections {
		if lp.LineID != lineID {
			continue
		}
		if lp.Operations["vowifi_sms"].Ready {
			return "vowifi"
		}
		if lp.Operations["cellular_sms"].Ready {
			return "cellular"
		}
	}
	return "vowifi"
}

func (e *desktopCommsEngine) RefreshDeviceSMS(ctx context.Context, deviceID string) error {
	return e.doCoreJSON(ctx, http.MethodPost, "/v1/devices/"+url.PathEscape(deviceID)+"/sms/refresh", map[string]any{}, nil, nil)
}

func (e *desktopCommsEngine) removeSMSJournalKeyOrderLocked(key string) {
	kept := e.smsJournalOrder[:0]
	for _, existing := range e.smsJournalOrder {
		if existing != key {
			kept = append(kept, existing)
		}
	}
	e.smsJournalOrder = kept
}

func (e *desktopCommsEngine) pruneSMSJournalLocked() {
	if len(e.smsJournal) == 0 {
		e.smsJournalOrder = nil
		return
	}
	for key, entry := range e.smsJournal {
		if entry == nil || entry.State != "submitted" {
			continue
		}
		if e.smsJournalEntryReconciledLocked(entry) {
			delete(e.smsJournal, key)
		}
	}
	submittedCount := 0
	for _, entry := range e.smsJournal {
		if entry != nil && entry.State == "submitted" {
			submittedCount++
		}
	}
	if submittedCount > maxSubmittedSMSJournalEntries {
		toDrop := submittedCount - maxSubmittedSMSJournalEntries
		for _, key := range e.smsJournalOrder {
			if toDrop <= 0 {
				break
			}
			entry := e.smsJournal[key]
			if entry != nil && entry.State == "submitted" {
				delete(e.smsJournal, key)
				toDrop--
			}
		}
	}
	kept := e.smsJournalOrder[:0]
	seenInOrder := make(map[string]struct{}, len(e.smsJournal))
	for _, key := range e.smsJournalOrder {
		if _, ok := e.smsJournal[key]; ok {
			if _, dup := seenInOrder[key]; !dup {
				seenInOrder[key] = struct{}{}
				kept = append(kept, key)
			}
		}
	}
	e.smsJournalOrder = kept
}

func (e *desktopCommsEngine) smsJournalEntryReconciledLocked(entry *smsJournalEntry) bool {
	for _, m := range e.messages {
		if m.Kind != providermessages.KindSubmitted {
			continue
		}
		if entry.MessageID != "" && m.MessageID == entry.MessageID {
			return true
		}
		if m.LineID == entry.LineID && m.Transport == entry.Transport &&
			m.Recipient == entry.Recipient && m.Body == entry.Body {
			return true
		}
	}
	return false
}

func (e *desktopCommsEngine) MarkAllSMSRead() {
	if e.markAllSMSReadSilent() {
		e.emitChange()
	}
}

func (e *desktopCommsEngine) markAllSMSReadSilent() bool {
	e.mu.Lock()
	changed := e.unreadSMSCount != 0
	e.unreadSMSCount = 0
	e.mu.Unlock()
	return changed
}

func (e *desktopCommsEngine) notifyIncomingSMS(msg providermessages.Record) {
	preview := strings.TrimSpace(msg.Body)
	if len([]rune(preview)) > 80 {
		preview = string([]rune(preview)[:80]) + "…"
	}
	title := "新短信 · " + firstNonEmpty(msg.Sender, msg.LineID)
	e.mu.Lock()
	cb := e.onDesktopNotify
	e.mu.Unlock()
	if cb != nil {
		cb("incoming_sms", title, preview)
	}
	if e.app == nil {
		return
	}
	e.app.SendNotification(fyne.NewNotification(title, preview))
}

func sortMessagesDesc(in []providermessages.Record) []providermessages.Record {
	out := append([]providermessages.Record(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		ti, tj := out[i].ObservedAt, out[j].ObservedAt
		if ti.IsZero() {
			ti = out[i].ReceivedAt
		}
		if tj.IsZero() {
			tj = out[j].ReceivedAt
		}
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return out[i].EventID > out[j].EventID
	})
	return out
}

func buildConversations(messages []providermessages.Record) []smsConversation {
	grouped := make(map[string]*smsConversation)
	for _, m := range messages {
		if m.Kind == providermessages.KindDelivery {
			continue
		}
		peer := m.Sender
		if m.Kind == providermessages.KindSubmitted {
			peer = m.Recipient
		}
		peer = firstNonEmpty(peer, "unknown")
		src := strings.TrimSpace(m.Source)
		if src == "" {
			if isLocalVoWiFiLineID(m.LineID) {
				src = "local"
			} else {
				src = "core"
			}
		}
		key := conversationThreadKey(src, m.LineID, m.CardID, m.Transport, peer)
		conv := grouped[key]
		if conv == nil {
			conv = &smsConversation{
				Key:       key,
				Source:    src,
				CardID:    strings.TrimSpace(m.CardID),
				LineID:    m.LineID,
				Transport: m.Transport,
				Peer:      peer,
			}
			grouped[key] = conv
		}
		conv.Messages = append(conv.Messages, m)
		ts := m.ObservedAt
		if ts.IsZero() {
			ts = m.ReceivedAt
		}
		if ts.After(conv.LastAt) {
			conv.LastAt = ts
			conv.Preview = m.Body
		}
	}
	out := make([]smsConversation, 0, len(grouped))
	for _, c := range grouped {
		sort.Slice(c.Messages, func(i, j int) bool {
			ti, tj := c.Messages[i].ObservedAt, c.Messages[j].ObservedAt
			if ti.IsZero() {
				ti = c.Messages[i].ReceivedAt
			}
			if tj.IsZero() {
				tj = c.Messages[j].ReceivedAt
			}
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return c.Messages[i].EventID < c.Messages[j].EventID
		})
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastAt.Equal(out[j].LastAt) {
			return out[i].LastAt.After(out[j].LastAt)
		}
		return out[i].Key < out[j].Key
	})
	return out
}
