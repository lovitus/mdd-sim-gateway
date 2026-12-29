package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func TestReconcileActiveCallStatusDecodingAndFailClosedGuards(t *testing.T) {
	// Active call reported via flat mobilevowifi.Status MUST refuse clearing lease.
	activePayload := json.RawMessage(`{
		"status": {
			"state": "running",
			"code": "ready",
			"tunnel_ready": true,
			"ims_registered": true,
			"voice_available": true,
			"messaging_available": true,
			"active_call_id": "local-call-active-1"
		},
		"supported_codecs": ["AMR-WB", "PCMU"]
	}`)
	env, err := decodeHelperStatusResult(activePayload)
	if err != nil {
		t.Fatalf("decode active status failed: %v", err)
	}
	res, err := evaluateHelperCallReconciliation(*env.Status)
	if err != nil {
		t.Fatalf("evaluate active status failed: %v", err)
	}
	if res.CanClearLease {
		t.Fatalf("must refuse clearing lease while active_call_id=%q is set", res.ActiveCallID)
	}
	if res.ActiveCallID != "local-call-active-1" || !strings.Contains(res.Summary, "local-call-active-1") {
		t.Fatalf("unexpected active reconciliation result: %+v", res)
	}

	// Ending call MUST refuse clearing lease.
	endingPayload := json.RawMessage(`{"status":{"state":"running","code":"ready","ending_call_id":"local-call-ending-2"}}`)
	env, err = decodeHelperStatusResult(endingPayload)
	if err != nil {
		t.Fatalf("decode ending status failed: %v", err)
	}
	res, err = evaluateHelperCallReconciliation(*env.Status)
	if err != nil {
		t.Fatalf("evaluate ending status failed: %v", err)
	}
	if res.CanClearLease || res.EndingCallID != "local-call-ending-2" {
		t.Fatalf("must refuse clearing lease while ending_call_id is set: %+v", res)
	}

	// ending_unknown=true MUST refuse clearing lease even when active_call_id is empty.
	endingUnknownPayload := json.RawMessage(`{"status":{"state":"running","code":"ending_unknown","ending_unknown":true}}`)
	env, err = decodeHelperStatusResult(endingUnknownPayload)
	if err != nil {
		t.Fatalf("decode ending_unknown status failed: %v", err)
	}
	res, err = evaluateHelperCallReconciliation(*env.Status)
	if err != nil {
		t.Fatalf("evaluate ending_unknown status failed: %v", err)
	}
	if res.CanClearLease || !res.EndingUnknown {
		t.Fatalf("must refuse clearing lease when ending_unknown=true: %+v", res)
	}

	// uncertain_call_id MUST refuse clearing lease even if ending_unknown=false.
	uncertainPayload := json.RawMessage(`{"status":{"state":"running","code":"start_unknown","uncertain_call_id":"local-call-uncertain-3"}}`)
	env, err = decodeHelperStatusResult(uncertainPayload)
	if err != nil {
		t.Fatalf("decode uncertain status failed: %v", err)
	}
	res, err = evaluateHelperCallReconciliation(*env.Status)
	if err != nil {
		t.Fatalf("evaluate uncertain status failed: %v", err)
	}
	if res.CanClearLease || res.UncertainCallID != "local-call-uncertain-3" {
		t.Fatalf("must refuse clearing lease when uncertain_call_id is set: %+v", res)
	}

	// Malformed JSON, empty payload, missing status object, and blank state MUST fail closed with error.
	for name, raw := range map[string]json.RawMessage{
		"empty":          json.RawMessage(``),
		"invalid_json":   json.RawMessage(`{"status":`),
		"missing_status": json.RawMessage(`{"supported_codecs":["AMR-WB"]}`),
	} {
		if _, err := decodeHelperStatusResult(raw); err == nil {
			t.Fatalf("case %s: expected decode error, got nil", name)
		}
	}
	if _, err := evaluateHelperCallReconciliation(helperVoWiFiStatus{}); !errors.Is(err, errHelperStatusStateMissing) {
		t.Fatalf("expected errHelperStatusStateMissing for empty state, got %v", err)
	}

	// Clean idle status allows clearing lease.
	idlePayload := json.RawMessage(`{"status":{"state":"running","code":"ready","tunnel_ready":true,"ims_registered":true,"messaging_available":true}}`)
	env, err = decodeHelperStatusResult(idlePayload)
	if err != nil {
		t.Fatalf("decode idle status failed: %v", err)
	}
	res, err = evaluateHelperCallReconciliation(*env.Status)
	if err != nil {
		t.Fatalf("evaluate idle status failed: %v", err)
	}
	if !res.CanClearLease {
		t.Fatalf("expected CanClearLease=true on clean idle status, got %+v", res)
	}
}

func TestHostedRuntimeIdentityCanonicalICCIDAndMessagingGate(t *testing.T) {
	rt1, gen1 := nextHostedRuntimeIdentity()
	rt2, gen2 := nextHostedRuntimeIdentity()
	if rt1 == "" || rt2 == "" || rt1 == rt2 {
		t.Fatalf("expected unique non-empty runtime IDs, got %q and %q", rt1, rt2)
	}
	if rt1 == "1" || rt2 == "2" {
		t.Fatalf("runtime ID must include process-unique prefix, not bare counter: %q / %q", rt1, rt2)
	}
	if gen2 <= gen1 {
		t.Fatalf("expected monotonic runtime generations, got %d -> %d", gen1, gen2)
	}

	// Canonical decimal ICCID validation rejects local:<readerName> and non-decimal values.
	for _, bad := range []string{"", "local:ACS ACR39U", "LOCAL:Reader0", "894412345678901234F", "8944123", "8944 1234 5678 9012"} {
		if _, err := canonicalHostedICCID(bad); err == nil {
			t.Fatalf("expected canonicalHostedICCID(%q) to fail", bad)
		}
		if _, err := hostedLineIDForICCID(bad); err == nil {
			t.Fatalf("expected hostedLineIDForICCID(%q) to fail", bad)
		}
	}
	iccid, err := canonicalHostedICCID("  8944100000123456789  ")
	if err != nil || iccid != "8944100000123456789" {
		t.Fatalf("unexpected canonicalHostedICCID result: %q err=%v", iccid, err)
	}
	lineID, err := hostedLineIDForICCID(iccid)
	if err != nil || lineID != "hosted-8944100000123456789" {
		t.Fatalf("unexpected hostedLineIDForICCID result: %q err=%v", lineID, err)
	}

	// MessagingAvailable gating: vw.State=="registered" alone MUST NOT report SMS ready!
	if localVoWiFiMessagingReady("registered", true, false) {
		t.Fatal("registered without MessagingAvailable=true must NOT be messaging ready")
	}
	if localVoWiFiMessagingReady("registered", false, true) {
		t.Fatal("stale non-live reader must NOT be messaging ready")
	}
	if localVoWiFiMessagingReady("retrying", true, true) {
		t.Fatal("retrying state must NOT be messaging ready")
	}
	if !localVoWiFiMessagingReady("registered", true, true) {
		t.Fatal("live registered session with MessagingAvailable=true must be messaging ready")
	}
}

func TestHostedLineSkipPollingHostOnlyGuardAndSMSSendFence(t *testing.T) {
	rawSnap := []byte(`{
		"type": "browser.snapshot",
		"catalog": {
			"revision": 9,
			"lines": [
				{"id": "managed-1", "name": "Managed", "enabled": true, "card_id": "8944100000111111111"},
				{
					"id": "hosted-8944100000222222222",
					"name": "Windows Host Line",
					"enabled": true,
					"card_id": "8944100000222222222",
					"execution_mode": "agent_hosted",
					"management": "host_only",
					"provider_kind": "windows_local_vowifi",
					"host_agent_id": "win-desk-1",
					"host_label": "Office PC",
					"presence_state": "online",
					"sms_ready": true,
					"execution_revision": 4,
					"msisdn": "+447700900222"
				}
			]
		},
		"lines": [
			{"line_id": "managed-1", "operations": {"vowifi_sms": {"ready": true}}},
			{
				"line_id": "hosted-8944100000222222222",
				"execution_mode": "agent_hosted",
				"management": "host_only",
				"provider_kind": "windows_local_vowifi",
				"host_agent_id": "win-desk-1",
				"host_label": "Office PC",
				"presence_state": "online",
				"sms_ready": true,
				"execution_revision": 5,
				"msisdn": "+447700900222"
			}
		],
		"messages": [
			{"event_id": "core-ev-101", "origin_event_id": "local-origin-55"}
		]
	}`)

	meta := extractCatalogHostedMetadata(rawSnap)
	if len(meta) != 2 {
		t.Fatalf("expected 2 metadata entries, got %d", len(meta))
	}
	if !shouldPollCoreProviderStatus(true, false, meta["managed-1"]) {
		t.Fatal("managed enabled line should still poll providercontrol status")
	}
	if shouldPollCoreProviderStatus(true, false, meta["hosted-8944100000222222222"]) {
		t.Fatal("agent_hosted line MUST skip Core providercontrol status polling")
	}
	if meta["hosted-8944100000222222222"].ExecutionRevision != 5 {
		t.Fatalf("live projection execution_revision should overlay catalog: got %d", meta["hosted-8944100000222222222"].ExecutionRevision)
	}

	origins := extractCoreMessageOrigins(rawSnap)
	if origins["core-ev-101"] != "local-origin-55" {
		t.Fatalf("expected extracted origin_event_id local-origin-55, got %+v", origins)
	}

	// host_only guard blocks both lineID and cardID mutations while permitting managed lines.
	if err := guardRemoteHostOnlyTarget("managed-1", "8944100000111111111", meta); err != nil {
		t.Fatalf("managed line should not be blocked by host_only guard: %v", err)
	}
	if err := guardRemoteHostOnlyTarget("hosted-8944100000222222222", "", meta); !errors.Is(err, errHostOnlyMutationForbidden) {
		t.Fatalf("expected host_only error by lineID, got %v", err)
	}
	if err := guardRemoteHostOnlyTarget("", "8944100000222222222", meta); !errors.Is(err, errHostOnlyMutationForbidden) {
		t.Fatalf("expected host_only error by cardID, got %v", err)
	}

	// SMS send execution fence checks.
	hostedMeta := meta["hosted-8944100000222222222"]
	effCard, err := validateCoreSMSSendFence("hosted-8944100000222222222", hostedMeta.CardID, hostedMeta, desktopCoreSMSSendFence{
		ExpectedCardID:            "8944100000222222222",
		ExpectedExecutionMode:     "agent_hosted",
		ExpectedExecutionRevision: 5,
		ExpectedHostAgentID:       "win-desk-1",
	})
	if err != nil || effCard != "8944100000222222222" {
		t.Fatalf("expected valid hosted SMS fence to pass, got card=%q err=%v", effCard, err)
	}
	if _, err := validateCoreSMSSendFence("hosted-8944100000222222222", hostedMeta.CardID, hostedMeta, desktopCoreSMSSendFence{
		ExpectedCardID: "8944100000999999999",
	}); !errors.Is(err, errHostedSMSCardMismatch) {
		t.Fatalf("expected card mismatch error, got %v", err)
	}
	if _, err := validateCoreSMSSendFence("hosted-8944100000222222222", hostedMeta.CardID, hostedMeta, desktopCoreSMSSendFence{
		ExpectedExecutionRevision: 4,
	}); !errors.Is(err, errHostedSMSRevisionMismatch) {
		t.Fatalf("expected execution_revision mismatch error, got %v", err)
	}
	offlineMeta := hostedMeta
	offlineMeta.PresenceState = "offline"
	if _, err := validateCoreSMSSendFence("hosted-8944100000222222222", offlineMeta.CardID, offlineMeta, desktopCoreSMSSendFence{}); !errors.Is(err, errHostedSMSHostOffline) {
		t.Fatalf("expected host_offline error, got %v", err)
	}
	conflictMeta := hostedMeta
	conflictMeta.PresenceState = "conflict"
	if _, err := validateCoreSMSSendFence("hosted-8944100000222222222", conflictMeta.CardID, conflictMeta, desktopCoreSMSSendFence{}); !errors.Is(err, errHostedSMSConflict) {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

func TestPublishLocalLinesPreferenceDefaultsFalseOnUpgradeAndEligibility(t *testing.T) {
	dir := t.TempDir()
	prefsPath := filepath.Join(dir, "desktop-ui-prefs.json")

	// Legacy preferences file without publish_local_lines MUST default to false on upgrade.
	if err := os.WriteFile(prefsPath, []byte(`{"playback_id":"spk-1","auto_release_idle_minutes":5,"auto_release_configured":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadHostedDesktopPrefs(prefsPath)
	if err != nil {
		t.Fatalf("load legacy prefs failed: %v", err)
	}
	if loaded.PublishLocalLines {
		t.Fatal("publish_local_lines MUST default to false on upgrade")
	}

	// Saving publish_local_lines=true persists independently without touching any reader mode file.
	loaded.PublishLocalLines = true
	if err := saveHostedDesktopPrefs(prefsPath, loaded); err != nil {
		t.Fatalf("save prefs failed: %v", err)
	}
	reloaded, err := loadHostedDesktopPrefs(prefsPath)
	if err != nil || !reloaded.PublishLocalLines {
		t.Fatalf("expected persisted publish_local_lines=true, got %+v err=%v", reloaded, err)
	}

	// Eligibility: standalone and HardwareControl=false non-admin fail closed.
	if ok, _ := evaluateLocalLinePublishEligibility(true, false, false, false, true, true, true); ok {
		t.Fatal("standalone mode must not be eligible to publish hosted lines")
	}
	if ok, _ := evaluateLocalLinePublishEligibility(false, false, true, true, false, false, true); ok {
		t.Fatal("ConnectionAuthority-only caller without HardwareControl must not be eligible")
	}
	if ok, _ := evaluateLocalLinePublishEligibility(false, false, true, true, false, true, true); !ok {
		t.Fatal("enrolled running service with HardwareControl must be eligible")
	}
}

func TestHostedInboundOutboxDurabilityAndOriginAwareEchoMerge(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "hosted-inbound-outbox.dpapi")
	identityCipher := func(in []byte) ([]byte, error) { return append([]byte(nil), in...), nil }

	store := newHostedInboundOutboxStore(outboxPath, identityCipher, identityCipher)
	t0 := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)

	// Enqueue 450 messages (exceeding display journal's 400-row trim cap): zero pending entries may be dropped!
	for i := 0; i < 450; i++ {
		added, err := store.Enqueue(hostedInboundSMSOutboxEntry{
			OriginEventID: "origin-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String(),
			CardID:        "8944100000123456789",
			LocalLineID:   "local:Reader0",
			ReaderName:    "Reader0",
			MessageID:     "msg-" + time.Duration(i).String(),
			Sender:        "+447700900123",
			Body:          "hello",
			ObservedAt:    t0.Add(time.Duration(i) * time.Second),
		})
		if err != nil || !added {
			t.Fatalf("enqueue %d failed: added=%v err=%v", i, added, err)
		}
	}
	pending, err := store.Pending()
	if err != nil || len(pending) != 450 {
		t.Fatalf("expected all 450 unacked outbox entries preserved, got %d err=%v", len(pending), err)
	}

	// Reopen from disk to prove durable persistence across restarts.
	reopened := newHostedInboundOutboxStore(outboxPath, identityCipher, identityCipher)
	targetOrigin := pending[0].OriginEventID
	addedAgain, err := reopened.Enqueue(pending[0])
	if err != nil || addedAgain {
		t.Fatalf("duplicate origin enqueue must be idempotent: added=%v err=%v", addedAgain, err)
	}

	// MarkAcked binds Core EventID and removes from Pending while retaining echo match.
	if err := reopened.MarkAcked(targetOrigin, "core-event-9001"); err != nil {
		t.Fatalf("MarkAcked failed: %v", err)
	}
	pendingAfterAck, err := reopened.Pending()
	if err != nil || len(pendingAfterAck) != 449 {
		t.Fatalf("expected 449 pending entries after ack, got %d err=%v", len(pendingAfterAck), err)
	}

	// Origin-aware echo detection matches before notification fires.
	coreEcho := providermessages.Record{
		Event: providermessages.Event{
			EventID:   "core-event-9001",
			LineID:    "hosted-8944100000123456789",
			Kind:      providermessages.KindReceived,
			MessageID: pending[0].MessageID,
			Sender:    "+447700900123",
			Body:      "hello",
		},
		Transport: "vowifi",
		CardID:    "8944100000123456789",
	}
	matched, matchedOrigin := reopened.BindCoreEcho(coreEcho, targetOrigin)
	if !matched || matchedOrigin != targetOrigin {
		t.Fatalf("expected Core echo to match origin %q, got matched=%v origin=%q", targetOrigin, matched, matchedOrigin)
	}

	// Conversation merge deduplicates locally persisted message when Core echo is present.
	localMsgs := []providermessages.Record{
		{
			Event: providermessages.Event{
				EventID:   targetOrigin,
				LineID:    "local:Reader0",
				Kind:      providermessages.KindReceived,
				MessageID: pending[0].MessageID,
				Sender:    "+447700900123",
				Body:      "hello",
			},
			Transport: "vowifi",
			Source:    "local",
			CardID:    "8944100000123456789",
		},
		{
			Event: providermessages.Event{
				EventID:   "local-unsynced-2",
				LineID:    "local:Reader0",
				Kind:      providermessages.KindReceived,
				MessageID: "msg-unsynced",
				Sender:    "+447700900123",
				Body:      "unsynced",
			},
			Transport: "vowifi",
			Source:    "local",
			CardID:    "8944100000123456789",
		},
	}
	entries, _ := reopened.SnapshotEntries()
	filtered := filterEchoedLocalMessages(
		localMsgs,
		[]providermessages.Record{coreEcho},
		map[string]string{"core-event-9001": targetOrigin},
		entries,
	)
	if len(filtered) != 1 || filtered[0].EventID != "local-unsynced-2" {
		t.Fatalf("expected echoed local message filtered out, got %+v", filtered)
	}

	// Fail closed on corrupt outbox file.
	corruptPath := filepath.Join(dir, "corrupt.dpapi")
	if err := os.WriteFile(corruptPath, []byte("not-valid-base64!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptStore := newHostedInboundOutboxStore(corruptPath, identityCipher, identityCipher)
	if _, err := corruptStore.Enqueue(hostedInboundSMSOutboxEntry{OriginEventID: "o1"}); err == nil {
		t.Fatal("expected corrupt outbox store to fail closed")
	}
}

type stubCoreHostedSMSDispatcher struct {
	mu     sync.Mutex
	called int
	last   providercontrol.HostedSMSRequest
}

func (s *stubCoreHostedSMSDispatcher) DispatchHostedSMS(_ context.Context, req providercontrol.HostedSMSRequest) providercontrol.HostedSMSResponse {
	s.mu.Lock()
	s.called++
	s.last = req
	s.mu.Unlock()
	return providercontrol.HostedSMSResponse{
		StatusCode: http.StatusOK,
		Body: map[string]any{
			"operation_id":    req.OperationID,
			"message_id":      req.MessageID,
			"accepted":        true,
			"parts_submitted": 1,
			"parts_total":     1,
		},
	}
}

func (s *stubCoreHostedSMSDispatcher) snapshot() (int, providercontrol.HostedSMSRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.called, s.last
}

func TestBuildCoreSMSSendRequestStrictCoreContract(t *testing.T) {
	catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("linecatalog.Open() = %v", err)
	}
	defer catalog.Close()

	cardID := "89860123801493160866"
	hostedLine, _, err := catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderPhoneLinkInternalSIM),
		HostAgentID:  "android-25b581a7-28b4-4704-9a4d-d5d6121abbcb",
		DisplayName:  "小米移动",
	})
	if err != nil {
		t.Fatalf("UpsertHostedLineFromReport() = %v", err)
	}

	dispatcher := &stubCoreHostedSMSDispatcher{}
	handler, err := providercontrol.NewHandler(
		mediaauth.NewProviderDirectory(),
		catalog,
		nil,
		providercontrol.WithHostedSMSDispatcher(dispatcher),
	)
	if err != nil {
		t.Fatalf("providercontrol.NewHandler() = %v", err)
	}

	hostedMeta := hostedLineMetadata{
		LineID:            hostedLine.ID,
		CardID:            cardID,
		ExecutionMode:     "agent_hosted",
		Management:        "host_only",
		HostAgentID:       "android-25b581a7-28b4-4704-9a4d-d5d6121abbcb",
		ProviderKind:      string(telephony.ProviderPhoneLinkInternalSIM),
		ExecutionRevision: 3,
		PresenceState:     "ready",
	}

	// 0. Local host_agent_id fence still rejects host drift before dispatching to Core.
	if _, err := validateCoreSMSSendFence(hostedLine.ID, cardID, hostedMeta, desktopCoreSMSSendFence{
		ExpectedCardID:            cardID,
		ExpectedExecutionMode:     "agent_hosted",
		ExpectedExecutionRevision: 3,
		ExpectedHostAgentID:       "android-other-host",
	}); !errors.Is(err, errHostedSMSHostMismatch) {
		t.Fatalf("expected errHostedSMSHostMismatch for mismatched host agent, got %v", err)
	}

	// 1. Agent-hosted PhoneLink SMS must be accepted by Core's real strict JSON
	//    POST /v1/lines/{lineID}/vowifi/messages/send handler (must NOT send
	//    unknown field expected_host_agent_id which causes HTTP 400 invalid_request).
	for _, prefTransport := range []string{"vowifi", "cellular"} {
		path, body := buildCoreSMSSendRequest(coreSMSSendRequestInput{
			LineID:                    hostedLine.ID,
			Transport:                 prefTransport,
			OperationID:               "desktop-sms-" + prefTransport + "-1",
			MessageID:                 "desktop-msg-" + prefTransport + "-1",
			CardID:                    cardID,
			Recipient:                 "+8615970220828",
			Body:                      "8939 2 0828",
			Meta:                      hostedMeta,
			ExpectedExecutionRevision: 3,
		})
		wantPath := "/v1/lines/" + hostedLine.ID + "/vowifi/messages/send"
		if path != wantPath {
			t.Fatalf("hosted transport=%q path = %q, want %q", prefTransport, path, wantPath)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("json.Marshal() = %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("lineID", hostedLine.ID)
		req.SetPathValue("operation", "messages/send")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("real Core providercontrol hosted SMS (%s) = HTTP %d %s (payload=%s)", prefTransport, rec.Code, strings.TrimSpace(rec.Body.String()), string(raw))
		}
		if _, leaked := body["expected_host_agent_id"]; leaked {
			t.Fatalf("hosted SMS Core payload leaked unsupported expected_host_agent_id: %+v", body)
		}
	}
	if called, last := dispatcher.snapshot(); called != 2 || last.ExpectedExecutionRevision != 3 || last.Recipient != "+8615970220828" {
		t.Fatalf("unexpected hosted dispatcher state: called=%d last=%+v", called, last)
	}

	// 2. Core-managed cellular SMS must satisfy cellularmessages.SendRequest strict JSON
	//    (must NOT include expected_execution_revision or expected_host_agent_id).
	cellPath, cellBody := buildCoreSMSSendRequest(coreSMSSendRequestInput{
		LineID:                    "line-cell-1",
		Transport:                 "cellular",
		OperationID:               "desktop-sms-cell-1",
		MessageID:                 "desktop-msg-cell-1",
		CardID:                    "8985230000000003089",
		Recipient:                 "+8615970220828",
		Body:                      "hello cellular",
		Meta:                      hostedLineMetadata{ExecutionMode: "core_managed"},
		ExpectedExecutionRevision: 5,
	})
	if cellPath != "/v1/lines/line-cell-1/cellular/messages" {
		t.Fatalf("cellular path = %q", cellPath)
	}
	cellRaw, err := json.Marshal(cellBody)
	if err != nil {
		t.Fatalf("json.Marshal(cellular) = %v", err)
	}
	cellReq := httptest.NewRequest(http.MethodPost, cellPath, bytes.NewReader(cellRaw))
	cellReq.Header.Set("Content-Type", "application/json")
	var decoded cellularmessages.SendRequest
	if err := httpx.DecodeStrictJSONContentType(nil, cellReq, 20<<10, &decoded); err != nil {
		t.Fatalf("cellularmessages.SendRequest strict JSON rejected payload %s: %v", string(cellRaw), err)
	}
	if decoded.OperationID != "desktop-sms-cell-1" || decoded.ExpectedCardID != "8985230000000003089" || decoded.Recipient != "+8615970220828" {
		t.Fatalf("unexpected decoded cellular SendRequest: %+v", decoded)
	}
}

func TestMergeDeliveryReceiptsOverlaysHostedAndCellularStatus(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	msgs := []providermessages.Record{
		// 1. Hosted PhoneLink submitted record with empty State + DeliveryState:"submitted",
		//    followed by an older failed delivery and a newer delivered receipt.
		{
			Event: providermessages.Event{
				EventID:       "hosted-sub-1",
				LineID:        "hosted-89860123801493160866",
				Kind:          providermessages.KindSubmitted,
				MessageID:     "desktop-msg-1",
				Part:          1,
				Recipient:     "+8615970220828",
				Body:          "hello hosted",
				DeliveryState: "submitted",
				ObservedAt:    t0,
			},
			Transport:  "vowifi",
			ReceivedAt: t0,
			CardID:     "89860123801493160866",
		},
		{
			Event: providermessages.Event{
				EventID:       "hosted-del-old",
				LineID:        "hosted-89860123801493160866",
				Kind:          providermessages.KindDelivery,
				MessageID:     "desktop-msg-1",
				Part:          1,
				State:         "failed",
				DeliveryState: "failed",
				Error:         "transient",
				ObservedAt:    t0.Add(2 * time.Second),
			},
			Transport:  "vowifi",
			ReceivedAt: t0.Add(2 * time.Second),
			CardID:     "89860123801493160866",
		},
		{
			Event: providermessages.Event{
				EventID:       "hosted-del-new",
				LineID:        "hosted-89860123801493160866",
				Kind:          providermessages.KindDelivery,
				MessageID:     "desktop-msg-1",
				Part:          1,
				State:         "delivered",
				DeliveryState: "delivered",
				ObservedAt:    t0.Add(7 * time.Second),
			},
			Transport:  "vowifi",
			ReceivedAt: t0.Add(7 * time.Second),
			CardID:     "89860123801493160866",
		},
		// 2. Hosted submitted SMS without any delivery receipt yet must normalize State="submitted".
		{
			Event: providermessages.Event{
				EventID:       "hosted-sub-2",
				LineID:        "hosted-89860123801493160866",
				Kind:          providermessages.KindSubmitted,
				MessageID:     "desktop-msg-2",
				Part:          1,
				Recipient:     "+8615970220828",
				Body:          "awaiting receipt",
				DeliveryState: "submitted",
				ObservedAt:    t0.Add(10 * time.Second),
			},
			Transport:  "vowifi",
			ReceivedAt: t0.Add(10 * time.Second),
			CardID:     "89860123801493160866",
		},
		// 3. Cellular/VoWiFi SMS matched via RPMR with failed delivery + error text.
		{
			Event: providermessages.Event{
				EventID:    "cell-sub-1",
				LineID:     "line-cell-1",
				Kind:       providermessages.KindSubmitted,
				RPMR:       42,
				Recipient:  "+85222333322",
				Body:       "cell text",
				ObservedAt: t0.Add(12 * time.Second),
			},
			Transport:  "cellular",
			ReceivedAt: t0.Add(12 * time.Second),
		},
		{
			Event: providermessages.Event{
				EventID:    "cell-del-1",
				LineID:     "line-cell-1",
				Kind:       providermessages.KindDelivery,
				RPMR:       42,
				State:      "failed",
				Error:      "cms_error_500",
				RPCause:    41,
				ObservedAt: t0.Add(15 * time.Second),
			},
			Transport:  "cellular",
			ReceivedAt: t0.Add(15 * time.Second),
		},
		// 4. Inbound message stays untouched.
		{
			Event: providermessages.Event{
				EventID:    "in-1",
				LineID:     "hosted-89860123801493160866",
				Kind:       providermessages.KindReceived,
				Sender:     "+8615970220828",
				Body:       "reply",
				ObservedAt: t0.Add(20 * time.Second),
			},
			Transport:  "vowifi",
			ReceivedAt: t0.Add(20 * time.Second),
			CardID:     "89860123801493160866",
		},
	}

	got := mergeDeliveryReceipts(msgs)
	if len(got) != 4 {
		t.Fatalf("mergeDeliveryReceipts len = %d, want 4 (delivery events must be folded, not emitted separately)", len(got))
	}
	byID := make(map[string]providermessages.Record, len(got))
	for _, r := range got {
		if r.Kind == providermessages.KindDelivery {
			t.Fatalf("unexpected raw delivery record in output: %+v", r)
		}
		byID[r.EventID] = r
	}
	if r := byID["hosted-sub-1"]; r.State != "delivered" || r.DeliveryState != "delivered" {
		t.Fatalf("hosted-sub-1 state=%q delivery_state=%q, want delivered/delivered", r.State, r.DeliveryState)
	}
	if r := byID["hosted-sub-2"]; r.State != "submitted" || r.DeliveryState != "submitted" {
		t.Fatalf("hosted-sub-2 state=%q delivery_state=%q, want submitted/submitted", r.State, r.DeliveryState)
	}
	if r := byID["cell-sub-1"]; r.State != "failed" || r.Error != "cms_error_500" || r.RPCause != 41 {
		t.Fatalf("cell-sub-1 = %+v, want failed with cms_error_500 and RPCause=41", r)
	}
	if r := byID["in-1"]; r.Kind != providermessages.KindReceived || r.Body != "reply" {
		t.Fatalf("in-1 mutated unexpectedly: %+v", r)
	}
}
