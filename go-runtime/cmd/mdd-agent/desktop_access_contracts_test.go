package main

import (
	"encoding/json"
	"net/http"
	"testing"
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
