package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

func TestParseStructuredCoreAPIErrorAndBridgePayload(t *testing.T) {
	t.Run("destination_rejected", func(t *testing.T) {
		raw := []byte(`{
			"code":"destination_rejected",
			"layer":"number_policy",
			"dispatch_state":"not_dispatched",
			"dispatched":false,
			"retryable":false,
			"reason":"country_not_allowed",
			"normalized_e164":"+18765550199",
			"dest_country":"JM",
			"number_class":"standard"
		}`)
		err := parseStructuredCoreAPIError(http.StatusForbidden, raw)
		if err.Code != "destination_rejected" || err.Layer != "number_policy" {
			t.Fatalf("unexpected code/layer: %+v", err)
		}
		if err.DestCountry != "JM" || err.NumberClass != "standard" || err.Reason != "country_not_allowed" {
			t.Fatalf("missing number policy fields: %+v", err)
		}
		if !err.PreDispatchRejected || !isDefinitiveNotDispatchedCoreError(err) {
			t.Fatalf("destination_rejected must be definitive not_dispatched")
		}
		payload := err.BridgeErrorPayload("sms_send_failed")
		if payload["code"] != "destination_rejected" || payload["dest_country"] != "JM" || payload["dispatch_state"] != "not_dispatched" {
			t.Fatalf("bridge payload dropped structured fields: %+v", payload)
		}
	})

	t.Run("quota_exceeded", func(t *testing.T) {
		raw := []byte(`{
			"code":"quota_exceeded",
			"layer":"usage_ledger",
			"dispatch_state":"not_dispatched",
			"dispatched":false,
			"retryable":false,
			"window":"monthly",
			"metric":"sms_parts",
			"limit":5,
			"used":5,
			"reserved":0,
			"requested":1,
			"resets_at":"2027-01-01T00:00:00Z"
		}`)
		err := parseStructuredCoreAPIError(http.StatusForbidden, raw)
		if err.Code != "quota_exceeded" || err.Window != "monthly" || err.Metric != "sms_parts" {
			t.Fatalf("unexpected quota error: %+v", err)
		}
		if err.Limit == nil || *err.Limit != 5 || err.Used == nil || *err.Used != 5 {
			t.Fatalf("missing quota counters: %+v", err)
		}
		if !isDefinitiveNotDispatchedCoreError(err) {
			t.Fatalf("quota_exceeded must be definitive not_dispatched")
		}
		payload := err.BridgeErrorPayload("sms_send_failed")
		if payload["window"] != "monthly" || payload["metric"] != "sms_parts" || payload["resets_at"] != "2027-01-01T00:00:00Z" {
			t.Fatalf("bridge payload dropped quota metadata: %+v", payload)
		}
	})

	t.Run("grant_revoked_and_media_privacy_policy_required", func(t *testing.T) {
		for _, tc := range []struct {
			code string
			raw  string
		}{
			{
				code: "grant_revoked",
				raw:  `{"code":"grant_revoked","layer":"authorization","dispatch_state":"not_dispatched","dispatched":false,"retryable":false,"line_id":"line-1","capability":"send_sms"}`,
			},
			{
				code: "media_privacy_policy_required",
				raw:  `{"code":"media_privacy_policy_required","layer":"authorization","dispatch_state":"not_dispatched","dispatched":false,"retryable":false,"line_id":"line-1","capability":"media_privacy_policy"}`,
			},
			{
				code: "owner_required",
				raw:  `{"code":"owner_required","layer":"authorization"}`,
			},
		} {
			err := parseStructuredCoreAPIError(http.StatusForbidden, []byte(tc.raw))
			if err.Code != tc.code || !isDefinitiveNotDispatchedCoreError(err) {
				t.Fatalf("expected definitive not_dispatched for %s, got %+v", tc.code, err)
			}
		}
	})

	t.Run("transient_503_not_pre_dispatch_rejected", func(t *testing.T) {
		err := parseStructuredCoreAPIError(http.StatusServiceUnavailable, []byte(`{"code":"provider_transport_failed","error":"upstream timeout"}`))
		if isDefinitiveNotDispatchedCoreError(err) {
			t.Fatalf("503 provider_transport_failed must NOT be marked definitive not_dispatched")
		}
	})
}

func TestResolveDesktopCoreLineUnifiedForMemberAndOwner(t *testing.T) {
	sendOnlyCaps := &desktopLineCapabilities{
		ViewAvailability:    true,
		DialOutbound:        true,
		ReceiveIncomingRing: true,
		AnswerIncoming:      false,
		SendSMS:             true,
		ReadReceivedSMS:     false,
		ViewHistory:         "own_only",
		MediaPrivacyPolicy:  "relay_only",
	}

	// Member session has ZERO catalog.Lines — must still resolve granted Core-managed and hosted lines.
	projected := []desktopProjectedLineCandidate{
		{
			LineID:             "line-core-1",
			Name:               "Home Fiber SIM",
			CardID:             "8901260123456789012",
			MSISDN:             "+14155550101",
			Enabled:            true,
			GrantID:            "gr-1",
			Capabilities:       sendOnlyCaps,
			MediaPrivacyPolicy: "relay_only",
		},
	}
	hostedMeta := map[string]hostedLineMetadata{
		"hosted-8901260999888777666": {
			LineID:        "hosted-8901260999888777666",
			Name:          "Laptop SIM",
			CardID:        "8901260999888777666",
			ExecutionMode: "agent_hosted",
			Management:    "host_only",
		},
	}

	gotCore, ok := resolveDesktopCoreLine("line-core-1", nil, projected, hostedMeta)
	if !ok {
		t.Fatalf("member Core-managed line must resolve even when catalog is empty")
	}
	if gotCore.CardID != "8901260123456789012" || gotCore.GrantID != "gr-1" || gotCore.Capabilities == nil || gotCore.Capabilities.ReadReceivedSMS {
		t.Fatalf("unexpected resolved member line: %+v", gotCore)
	}

	gotHosted, ok := resolveDesktopCoreLine("hosted-8901260999888777666", nil, projected, hostedMeta)
	if !ok || gotHosted.CardID != "8901260999888777666" {
		t.Fatalf("hosted line must resolve from hostedMeta when catalog is empty: %+v", gotHosted)
	}

	// Disabled projected line must preserve Enabled=false (D2).
	disabledProj := []desktopProjectedLineCandidate{
		{
			LineID:  "line-disabled-1",
			Name:    "Disabled SIM",
			CardID:  "8901260111222333444",
			Enabled: false,
		},
	}
	gotDisabled, ok := resolveDesktopCoreLine("line-disabled-1", nil, disabledProj, nil)
	if !ok {
		t.Fatalf("disabled projected line must still resolve")
	}
	if gotDisabled.Enabled {
		t.Fatalf("disabled projected line must preserve Enabled=false, got true")
	}

	// Catalog deleted line must not resolve when absent from projection.
	if _, ok := resolveDesktopCoreLine("line-deleted", []desktopCatalogLineCandidate{{ID: "line-deleted", Deleted: true}}, nil, nil); ok {
		t.Fatalf("deleted catalog line must not resolve")
	}
}

func TestIncomingCallItemJSONTagsAndRoleFiltering(t *testing.T) {
	item := incomingCallItem{
		Source:            "core",
		EventKey:          "hosted:evt-1",
		Mode:              "hosted",
		LineID:            "hosted-1",
		LineName:          "Home Line",
		ExpectedCardID:    "8901260123456789012",
		CallID:            "call-1",
		IncomingEventID:   "evt-1",
		Caller:            "+14155550199",
		Actionable:        true,
		CanAnswer:         false,
		CanReject:         true,
		HostLabel:         "Home PC",
		ExecutionRevision: 7,
	}
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal incomingCallItem: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(encoded, &m); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	for _, key := range []string{"source", "event_key", "mode", "line_id", "line_name", "caller", "actionable", "can_answer", "can_reject", "host_label"} {
		if _, exists := m[key]; !exists {
			t.Fatalf("incomingCallItem JSON missing snake_case key %q: %s", key, string(encoded))
		}
	}
	if m["can_answer"] != false || m["can_reject"] != true {
		t.Fatalf("unexpected can_answer/can_reject JSON values: %+v", m)
	}

	// Round-trip decode matching /calls/answer and /calls/reject bridge handlers.
	var decoded incomingCallItem
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("round-trip decode: %v", err)
	}
	if decoded.LineID != "hosted-1" || decoded.CallID != "call-1" || decoded.HostLabel != "Home PC" || decoded.CanAnswer {
		t.Fatalf("round-trip mismatch: %+v", decoded)
	}

	// Role-based filtering: ring-only member keeps ring with CanAnswer=false;
	// member without receive_incoming_ring drops Core call; local calls remain actionable.
	capsByLine := map[string]desktopLineCapabilities{
		"line-ring-only": {ReceiveIncomingRing: true, AnswerIncoming: false},
		"line-no-ring":   {ReceiveIncomingRing: false, AnswerIncoming: false},
	}
	filtered := filterIncomingCallsByRole([]incomingCallItem{
		{Source: "core", EventKey: "core:1", LineID: "line-ring-only", CallID: "c1", Actionable: true},
		{Source: "core", EventKey: "core:2", LineID: "line-no-ring", CallID: "c2", Actionable: true},
		{Source: "local", EventKey: "local:1", LineID: "local:Reader 0", CallID: "c3", Actionable: true},
	}, "member", capsByLine)

	if len(filtered) != 2 {
		t.Fatalf("expected 2 incoming items (ring-only + local), got %d: %+v", len(filtered), filtered)
	}
	if filtered[0].LineID != "line-ring-only" || filtered[0].CanAnswer || filtered[0].CanReject {
		t.Fatalf("ring-only member item must have CanAnswer=false, CanReject=false: %+v", filtered[0])
	}
	if filtered[1].Source != "local" || !filtered[1].CanAnswer || !filtered[1].CanReject {
		t.Fatalf("independent local VoWiFi call must remain CanAnswer=true for member: %+v", filtered[1])
	}
}

func TestRevocationAntiPhantomMissedCallAndMemberBridgeGuard(t *testing.T) {
	if !shouldSuppressRevokedMissedCalls(1, 2, "usr-alice", "usr-alice") {
		t.Fatalf("grant_revision bump must suppress phantom missed calls")
	}
	if !shouldSuppressRevokedMissedCalls(2, 2, "usr-alice", "usr-bob") {
		t.Fatalf("principal switch must suppress phantom missed calls")
	}
	if shouldSuppressRevokedMissedCalls(2, 2, "usr-alice", "usr-alice") {
		t.Fatalf("unchanged grant_revision & principal must NOT suppress genuine missed calls")
	}

	// Remote admin routes must be blocked for member sessions.
	for _, blocked := range []string{
		"/esim/remote/list",
		"/esim/remote/delete",
		"/fleet/line/update",
		"/fleet/line/vowifi-runtime",
		"/fleet/agent/restart",
		"/fleet/candidates/list",
		"/fleet/resource/lifecycle",
		"/messages/delete",
		"/messages/refresh-device",
		"/calls/history/delete",
	} {
		if !isMemberBlockedDesktopBridgePath(blocked) {
			t.Fatalf("expected member bridge path %q to be blocked", blocked)
		}
	}

	// Independent local-exclusive Windows VoWiFi / reader / proxy / local eSIM / comms routes MUST remain allowed.
	for _, allowed := range []string{
		"/readers/rescan",
		"/readers/mode",
		"/readers/vowifi/start",
		"/proxypool/profile",
		"/esim/local/inventory",
		"/calls/start",
		"/calls/answer",
		"/messages/send",
		"/hosted/publish-local-lines",
		"/fleet/data-guard/reconcile",
		"/core/refresh",
	} {
		if isMemberBlockedDesktopBridgePath(allowed) {
			t.Fatalf("expected local/comms desktop bridge path %q to remain allowed for member", allowed)
		}
	}
}

func TestDesktopAttentionAuthScopeAnsweredElsewhereAndOrphanReconcile(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	// 1. Live incoming and call-history answered detection (table-driven, including cellular "held").
	liveCases := []struct {
		state             string
		answeredElsewhere bool
		want              bool
	}{
		{"ringing_in", false, false},
		{"ringing_in", true, true},
		{"active", false, true},
		{"answered", false, true},
		{"connected", false, true},
		{"in_call", false, true},
		{"held", false, true},
		{"missed", false, false},
		{"ended", false, false},
	}
	for _, tc := range liveCases {
		if got := isExternallyAnsweredLiveIncomingState(tc.state, tc.answeredElsewhere); got != tc.want {
			t.Fatalf("isExternallyAnsweredLiveIncomingState(%q, %v) = %v, want %v", tc.state, tc.answeredElsewhere, got, tc.want)
		}
	}

	histCases := []struct {
		status        string
		hasAnsweredAt bool
		want          bool
		wantOutcome   string
	}{
		{"missed", false, false, "missed"},
		{"rejected", false, false, "rejected"},
		{"declined", false, false, "rejected"},
		{"cancelled", false, false, "rejected"},
		{"busy", false, false, "rejected"},
		{"ringing", false, false, "pending"},
		{"dialing", false, false, "pending"},
		{"interrupted", false, false, "pending"},
		{"ended", false, false, "pending"},
		{"ended", true, true, "answered"},
		{"answered", false, true, "answered"},
		{"active", false, true, "answered"},
		{"connected", false, true, "answered"},
		{"in_call", false, true, "answered"},
		{"held", false, true, "answered"},
		{"failed", false, false, "pending"},
	}
	for _, tc := range histCases {
		if got := isExternallyAnsweredCallHistoryRecord(tc.status, tc.hasAnsweredAt); got != tc.want {
			t.Fatalf("isExternallyAnsweredCallHistoryRecord(%q, %v) = %v, want %v", tc.status, tc.hasAnsweredAt, got, tc.want)
		}
		if got := classifyCoreCallHistoryRecordOutcome(tc.status, tc.hasAnsweredAt); got != tc.wantOutcome {
			t.Fatalf("classifyCoreCallHistoryRecordOutcome(%q, %v) = %q, want %q", tc.status, tc.hasAnsweredAt, got, tc.wantOutcome)
		}
	}

	// Validate 3-mode Core SMS deletion contract (H5).
	if err := validateCoreSMSDeleteRequest("line-1", "vowifi", "", []string{"ev-1"}, false); err != nil {
		t.Fatalf("valid Mode 1 (event_ids) rejected: %v", err)
	}
	if err := validateCoreSMSDeleteRequest("line-1", "vowifi", "+4412345", nil, false); err != nil {
		t.Fatalf("valid Mode 2 (peer) rejected: %v", err)
	}
	if err := validateCoreSMSDeleteRequest("line-1", "vowifi", "", nil, true); err != nil {
		t.Fatalf("valid Mode 3 (all) rejected: %v", err)
	}
	for _, bad := range []struct {
		name     string
		line     string
		tr       string
		peer     string
		eventIDs []string
		all      bool
	}{
		{"peer_and_event_ids", "line-1", "vowifi", "+441", []string{"ev-1"}, false},
		{"peer_and_all", "line-1", "vowifi", "+441", nil, true},
		{"event_ids_and_all", "line-1", "vowifi", "", []string{"ev-1"}, true},
		{"empty_selection", "line-1", "vowifi", "", nil, false},
		{"blank_line", "", "vowifi", "+441", nil, false},
		{"bad_transport", "line-1", "pstn", "+441", nil, false},
		{"blank_event_id", "line-1", "vowifi", "", []string{" "}, false},
	} {
		if err := validateCoreSMSDeleteRequest(bad.line, bad.tr, bad.peer, bad.eventIDs, bad.all); err == nil {
			t.Fatalf("expected error for invalid SMS delete case %s", bad.name)
		}
	}

	// 2. Unified SMS thread source classification (explicit source + core| + local| + legacy 3-part empty-CardID Core keys).
	srcCases := []struct {
		explicit  string
		threadKey string
		wantCore  bool
	}{
		{"", "core|hosted-1|card1|vowifi|+441", true},
		{"", "line-1|vowifi|+4412345", true},       // legacy Core empty-CardID 3-part key
		{"", "hosted-2|cellular|+861380000", true}, // legacy Core empty-CardID 3-part key
		{"", "local|local:Reader 1||vowifi|+441", false},
		{"", "local:Reader 1|vowifi|+441", false},  // local: prefix never misclassified as Core
		{"", "thread-legacy", false},               // 1-part synthetic local key
		{"core", "thread-legacy", true},            // explicit source overrides heuristic
		{"local", "line-1|vowifi|+4412345", false}, // explicit source overrides heuristic
	}
	for _, tc := range srcCases {
		if got := isCoreAttentionSMSThread(tc.explicit, tc.threadKey); got != tc.wantCore {
			t.Fatalf("isCoreAttentionSMSThread(%q, %q) = %v, want %v", tc.explicit, tc.threadKey, got, tc.wantCore)
		}
	}

	// 3. Canonical Core owner key includes endpoint, accountID, principalID, and username.
	ownerAlice := desktopCoreOwnerKey("https://Core.Example:8443/", "acct-1", "usr-owner", "owner", "Admin")
	ownerAliceAcct2 := desktopCoreOwnerKey("https://core.example:8443", "acct-2", "usr-owner", "owner", "admin")
	ownerBob := desktopCoreOwnerKey("https://core.example:8443", "acct-1", "usr-member", "member", "member1")
	if ownerAlice == "" || ownerAliceAcct2 == "" || ownerBob == "" {
		t.Fatalf("expected non-empty owner keys: alice=%q acct2=%q bob=%q", ownerAlice, ownerAliceAcct2, ownerBob)
	}
	if ownerAlice == ownerAliceAcct2 || ownerAlice == ownerBob || ownerAliceAcct2 == ownerBob {
		t.Fatalf("expected distinct owner keys across account/principal: alice=%q acct2=%q bob=%q", ownerAlice, ownerAliceAcct2, ownerBob)
	}
	if got := desktopCoreOwnerKey("", "acct-1", "usr-owner", "owner", "admin"); got != "" {
		t.Fatalf("expected empty owner key when baseURL is empty, got %q", got)
	}

	// 4. Unauthenticated (IncludeCore=false): hides both core| and legacy 3-part empty-CardID Core SMS + Core missed calls without pruning disk.
	unreadSMS := map[string]string{
		"core-sms-visible":      "core|hosted-1|card1|vowifi|+441",
		"core-sms-legacy-3part": "line-legacy|vowifi|+44555",
		"core-sms-orphan":       "core|hosted-2|card2|vowifi|+442",
		"core-sms-4s":           "core|hosted-3|card3|vowifi|+443",
		"core-sms-5s-exact":     "core|hosted-4|card4|vowifi|+444",
		"core-sms-after-req":    "core|hosted-5|card5|vowifi|+445",
		"local-sms-1":           "local|local:Reader 1|cardL|vowifi|+449",
	}
	unreadMissed := map[string]struct{}{
		"missed:core:plcall-answered":         {},
		"missed:core:plcall-missed":           {},
		"missed:core:plcall-orphan":           {},
		"missed:core:plcall-4s":               {},
		"missed:core:plcall-5s-exact":         {},
		"missed:core:plcall-after-req":        {},
		"missed:core:plcall-old-page2":        {},
		"missed:core:plcall-skew-start-page2": {},
		"missed:local:local-call-1":           {},
	}
	timestamps := map[string]int64{
		"sms:core-sms-visible":                now.Add(-30 * time.Second).UnixNano(),
		"sms:core-sms-legacy-3part":           now.Add(-30 * time.Second).UnixNano(),
		"sms:core-sms-orphan":                 now.Add(-5*time.Second - time.Millisecond).UnixNano(),
		"sms:core-sms-4s":                     now.Add(-4 * time.Second).UnixNano(),
		"sms:core-sms-5s-exact":               now.Add(-5 * time.Second).UnixNano(),
		"sms:core-sms-after-req":              now.Add(1 * time.Second).UnixNano(), // arrived AFTER REST started!
		"missed:missed:core:plcall-answered":  now.Add(-30 * time.Second).UnixNano(),
		"missed:missed:core:plcall-missed":    now.Add(-30 * time.Second).UnixNano(),
		"missed:missed:core:plcall-orphan":    now.Add(-5*time.Second - time.Millisecond).UnixNano(),
		"missed:missed:core:plcall-4s":        now.Add(-4 * time.Second).UnixNano(),
		"missed:missed:core:plcall-5s-exact":  now.Add(-5 * time.Second).UnixNano(),
		"missed:missed:core:plcall-after-req": now.Add(1 * time.Second).UnixNano(),
		"missed:missed:core:plcall-old-page2": now.Add(-2 * time.Hour).UnixNano(),
		// M1: attention recorded at now-1m (AFTER page oldest now-10m), but call StartedAt was now-11m (BEFORE page oldest)!
		"missed:missed:core:plcall-skew-start-page2": now.Add(-1 * time.Minute).UnixNano(),
	}
	callStartedAt := map[string]int64{
		"missed:core:plcall-orphan":           now.Add(-2 * time.Minute).UnixNano(),  // inside page (oldest = now-10m)
		"missed:core:plcall-old-page2":        now.Add(-2 * time.Hour).UnixNano(),    // outside page
		"missed:core:plcall-skew-start-page2": now.Add(-11 * time.Minute).UnixNano(), // call StartedAt outside page despite newer local record time!
	}

	smsOut, missedOut, perThreadOut, missedKeysOut, staleSMSOut, staleMissedOut := projectVisibleDesktopAttention(
		unreadSMS, nil, unreadMissed, timestamps, callStartedAt,
		desktopCoreAttentionHydration{IncludeCore: false},
	)
	if smsOut != 1 || missedOut != 1 || perThreadOut["local|local:Reader 1|cardL|vowifi|+449"] != 1 || !missedKeysOut["missed:local:local-call-1"] {
		t.Fatalf("logged-out projection = (sms=%d missed=%d perThread=%v missedKeys=%v), want only local (1, 1)", smsOut, missedOut, perThreadOut, missedKeysOut)
	}
	if _, leakedLegacy := perThreadOut["line-legacy|vowifi|+44555"]; leakedLegacy {
		t.Fatalf("legacy 3-part Core thread leaked when logged out: %v", perThreadOut)
	}
	if len(staleSMSOut) != 0 || len(staleMissedOut) != 0 {
		t.Fatalf("logged-out projection must not prune Core disk entries implicitly, got staleSMS=%v staleMissed=%v", staleSMSOut, staleMissedOut)
	}

	// 5a. Fail-closed foreign owner guard: StoredCoreOwnerKey != ExpectedCoreOwnerKey hides all Core entries and performs zero pruning.
	smsForeign, missedForeign, perThreadForeign, _, staleSMSForeign, staleMissedForeign := projectVisibleDesktopAttention(
		unreadSMS, nil, unreadMissed, timestamps, callStartedAt,
		desktopCoreAttentionHydration{
			IncludeCore:          true,
			StoredCoreOwnerKey:   ownerAlice,
			ExpectedCoreOwnerKey: ownerBob,
			ConvsHydratedBefore:  now,
			CallsHydratedBefore:  now,
		},
	)
	if smsForeign != 1 || missedForeign != 1 || len(perThreadForeign) != 1 || len(staleSMSForeign) != 0 || len(staleMissedForeign) != 0 {
		t.Fatalf("foreign owner must fail closed without leaking or pruning: sms=%d missed=%d threads=%v staleSMS=%v staleMissed=%v",
			smsForeign, missedForeign, perThreadForeign, staleSMSForeign, staleMissedForeign)
	}

	// 5b. Fail-closed legacy ownerless guard (H3): StoredCoreOwnerKey == "" with IncludeCore=true hides all unowned Core entries!
	smsUnowned, missedUnowned, perThreadUnowned, _, staleSMSUnowned, staleMissedUnowned := projectVisibleDesktopAttention(
		unreadSMS, nil, unreadMissed, timestamps, callStartedAt,
		desktopCoreAttentionHydration{
			IncludeCore:          true,
			StoredCoreOwnerKey:   "",
			ExpectedCoreOwnerKey: ownerBob,
			ConvsHydratedBefore:  now,
			CallsHydratedBefore:  now,
		},
	)
	if smsUnowned != 1 || missedUnowned != 1 || len(perThreadUnowned) != 1 || len(staleSMSUnowned) != 0 || len(staleMissedUnowned) != 0 {
		t.Fatalf("unowned legacy Core records must fail closed: sms=%d missed=%d threads=%v staleSMS=%v staleMissed=%v",
			smsUnowned, missedUnowned, perThreadUnowned, staleSMSUnowned, staleMissedUnowned)
	}

	// 6. Authenticated hydration with truncated /v1/calls page (page oldest = now-10m) and failed /v1/messages/conversations (ConvsHydratedBefore zero):
	// - No Core SMS may be pruned when ConvsHydratedBefore is zero (Failure B).
	// - plcall-answered MUST be pruned even when CallsPageTruncated=true.
	// - plcall-orphan (StartedAt now-2m, newer than oldestCall=now-10m, local ts >5s old) IS covered by the page -> pruned.
	// - plcall-old-page2 AND plcall-skew-start-page2 (StartedAt now-11m < oldestCall=now-10m despite local ts now-1m!) MUST NOT be pruned (M1).
	// - plcall-4s, plcall-5s-exact, and plcall-after-req (arrived after request start, Failure C) MUST be preserved!
	visibleConvs := map[string]struct{}{
		"core|hosted-1|card1|vowifi|+441":        {},
		"line-legacy|vowifi|+44555":              {},
		"local|local:Reader 1|cardL|vowifi|+449": {},
	}
	answeredCoreCalls := map[string]struct{}{
		"plcall-answered": {},
	}
	visibleCoreCalls := map[string]struct{}{
		"plcall-missed": {},
	}
	smsPartial, missedTrunc, _, missedKeysTrunc, staleSMSPartial, staleMissedTrunc := projectVisibleDesktopAttention(
		unreadSMS, nil, unreadMissed, timestamps, callStartedAt,
		desktopCoreAttentionHydration{
			IncludeCore:          true,
			StoredCoreOwnerKey:   ownerAlice,
			ExpectedCoreOwnerKey: ownerAlice,
			ConvsHydratedBefore:  time.Time{}, // conversations request failed -> zero watermark
			VisibleConvKeys:      visibleConvs,
			CallsHydratedBefore:  now,
			CallsPageTruncated:   true,
			OldestCallStartedAt:  now.Add(-10 * time.Minute),
			AnsweredCoreCallIDs:  answeredCoreCalls,
			VisibleCoreCallIDs:   visibleCoreCalls,
		},
	)
	if smsPartial != len(unreadSMS) || len(staleSMSPartial) != 0 {
		t.Fatalf("failed conversations fetch must not prune Core SMS: count=%d stale=%v", smsPartial, staleSMSPartial)
	}
	if !missedKeysTrunc["missed:core:plcall-old-page2"] ||
		!missedKeysTrunc["missed:core:plcall-skew-start-page2"] ||
		!missedKeysTrunc["missed:core:plcall-4s"] ||
		!missedKeysTrunc["missed:core:plcall-5s-exact"] ||
		!missedKeysTrunc["missed:core:plcall-after-req"] ||
		!missedKeysTrunc["missed:core:plcall-missed"] ||
		!missedKeysTrunc["missed:local:local-call-1"] {
		t.Fatalf("unexpectedly dropped non-stale or page-2 missed calls: keys=%v stale=%v", missedKeysTrunc, staleMissedTrunc)
	}
	if missedKeysTrunc["missed:core:plcall-answered"] || missedKeysTrunc["missed:core:plcall-orphan"] || missedTrunc != 7 || len(staleMissedTrunc) != 2 {
		t.Fatalf("expected exactly plcall-answered + plcall-orphan pruned (remaining 7), got missed=%d keys=%v stale=%v",
			missedTrunc, missedKeysTrunc, staleMissedTrunc)
	}

	// 7. Full unpaginated hydration (ConvsHydratedBefore=now, CallsPageTruncated=false):
	// - core-sms-orphan (5.001s old) pruned; 4s, 5s-exact, after-req, visible, legacy-3part, local preserved (6 total).
	// - plcall-old-page2 & plcall-skew-start-page2 ARE pruned when CallsPageTruncated=false (entire history returned!).
	smsFull, missedFull, _, _, staleSMSFull, staleMissedFull := projectVisibleDesktopAttention(
		unreadSMS, nil, unreadMissed, timestamps, callStartedAt,
		desktopCoreAttentionHydration{
			IncludeCore:          true,
			StoredCoreOwnerKey:   ownerAlice,
			ExpectedCoreOwnerKey: ownerAlice,
			ConvsHydratedBefore:  now,
			VisibleConvKeys:      visibleConvs,
			CallsHydratedBefore:  now,
			CallsPageTruncated:   false,
			AnsweredCoreCallIDs:  answeredCoreCalls,
			VisibleCoreCallIDs:   visibleCoreCalls,
		},
	)
	if smsFull != 6 || len(staleSMSFull) != 1 || staleSMSFull[0] != "core-sms-orphan" {
		t.Fatalf("full SMS hydration = (count=%d stale=%v), want 6 and [core-sms-orphan]", smsFull, staleSMSFull)
	}
	if missedFull != 5 || len(staleMissedFull) != 4 {
		t.Fatalf("full unpaginated calls hydration = (count=%d stale=%v), want 5 and 4 stale", missedFull, staleMissedFull)
	}
}

func TestDesktopLinePresentationHelpers(t *testing.T) {
	// 1. Strict E.164 extraction from IMS URIs (must reject IMSI-based URIs without leading '+').
	uriCases := []struct {
		raw  string
		want string
	}{
		{"tel:+447700900123", "+447700900123"},
		{"<sip:+447700900123@ims.mnc010.mcc234.3gppnetwork.org;user=phone>", "+447700900123"},
		{"SIPS:+86-138-0013-8000@ims.example.com", "+8613800138000"},
		{"sip:234101234567890@ims.mnc010.mcc234.3gppnetwork.org", ""}, // IMSI URI must NOT be treated as MSISDN
		{"tel:10010", ""},       // short code without '+' is not E.164
		{"tel:+0123456789", ""}, // leading 0 after '+' invalid in E.164
		{"+447700900123", ""},   // missing scheme
		{"", ""},
	}
	for _, tc := range uriCases {
		if got := extractE164FromIMSURI(tc.raw); got != tc.want {
			t.Fatalf("extractE164FromIMSURI(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if got := extractE164FromURIs([]string{
		"sip:234101234567890@ims.mnc010.mcc234.3gppnetwork.org",
		"tel:+447700900456",
	}); got != "+447700900456" {
		t.Fatalf("extractE164FromURIs = %q, want +447700900456", got)
	}

	// 2. Carrier lookup from MCC-MNC.
	carrierCases := []struct {
		mcc, mnc, want string
	}{
		{"234", "10", "O2 / giffgaff"},
		{"234", "33", "EE UK"},
		{"460", "1", "中国联通"},
		{"460", "00", "中国移动"},
		{"454", "00", "CSL HK"},
		{"455", "07", "中国电信澳门"},
		{"999", "88", "999-88"},
		{"", "10", ""},
	}
	for _, tc := range carrierCases {
		if got := knownCarrierFromMCCMNC(tc.mcc, tc.mnc); got != tc.want {
			t.Fatalf("knownCarrierFromMCCMNC(%q, %q) = %q, want %q", tc.mcc, tc.mnc, got, tc.want)
		}
	}

	// 3. Agent display label prioritization & generated UUID compaction (synthetic fixtures only).
	agentCases := []struct {
		label, hostname, agentID, want string
	}{
		{"Office Win11", "DESKTOP-01", "win-agent-1", "Office Win11"},
		{"", "workstation-1", "win-agent-1", "workstation-1"},
		{"agent-shadow-1111222233334444", "macmini-box.lan", "agent-shadow-1111222233334444", "macmini-box.lan"},
		{"android-00001111-2222-4333-8444-555566667777", "", "android-00001111-2222-4333-8444-555566667777", "Android · 0000…7777"},
		{"", "", "agent-shadow-1111222233334444", "Agent · 1111…4444"},
		{"", "", "win-agent-test", "win-agent-test"},
	}
	for _, tc := range agentCases {
		if got := compactAgentDisplayLabel(tc.label, tc.hostname, tc.agentID); got != tc.want {
			t.Fatalf("compactAgentDisplayLabel(%q, %q, %q) = %q, want %q", tc.label, tc.hostname, tc.agentID, got, tc.want)
		}
	}

	if !isSyntheticCoreLineID("line-aaaa1111bbbb2222cccc3333", "line-aaaa1111bbbb2222cccc3333") {
		t.Fatalf("expected raw line-hex ID to be classified as synthetic")
	}
	if isSyntheticCoreLineID("TestSIM-01", "line-aaaa1111bbbb2222cccc3333") {
		t.Fatalf("human line name must not be classified as synthetic")
	}
}

func TestAgentTopologyHostnameHandlesNilTopologyAndNilHost(t *testing.T) {
	if got := agentTopologyHostname(agentlink.ConnectionStatus{AgentID: "a-nil-topo"}); got != "" {
		t.Fatalf("nil Topology = %q, want empty", got)
	}
	// Live Android agents report Topology != nil with Host == nil; must never panic.
	if got := agentTopologyHostname(agentlink.ConnectionStatus{
		AgentID:  "android-00001111-2222-4333-8444-555566667777",
		Topology: &agentlink.TopologySnapshot{Host: nil},
	}); got != "" {
		t.Fatalf("nil Topology.Host = %q, want empty", got)
	}
	if got := agentTopologyHostname(agentlink.ConnectionStatus{
		AgentID: "win-1",
		Topology: &agentlink.TopologySnapshot{
			Host: &agentlink.AgentHostFact{Hostname: " office-pc "},
		},
	}); got != "office-pc" {
		t.Fatalf("non-nil Topology.Host = %q, want office-pc", got)
	}
}
