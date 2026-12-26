package telephony

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestOutcomeEnumsAndPrivacyPolicy(t *testing.T) {
	for _, k := range []ExecutionKind{ExecutionCoreManaged, ExecutionAgentHosted} {
		if err := k.Validate(); err != nil {
			t.Fatalf("ExecutionKind(%q).Validate() = %v", k, err)
		}
	}
	if err := ExecutionKind("invalid").Validate(); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("invalid ExecutionKind err = %v", err)
	}

	for _, m := range []ManagementMode{ManagementCoreManaged, ManagementHostOnly} {
		if err := m.Validate(); err != nil {
			t.Fatalf("ManagementMode(%q).Validate() = %v", m, err)
		}
	}
	if err := ManagementMode("remote").Validate(); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("invalid ManagementMode err = %v", err)
	}

	providerExec := map[ProviderKind]ExecutionKind{
		ProviderCoreVoWiFi:           ExecutionCoreManaged,
		ProviderCoreCellular:         ExecutionCoreManaged,
		ProviderWindowsLocalVoWiFi:   ExecutionAgentHosted,
		ProviderAndroidLocalVoWiFi:   ExecutionAgentHosted,
		ProviderPhoneLinkInternalSIM: ExecutionAgentHosted,
	}
	for p, wantExec := range providerExec {
		if err := p.Validate(); err != nil {
			t.Fatalf("ProviderKind(%q).Validate() = %v", p, err)
		}
		if got := p.ExecutionKind(); got != wantExec {
			t.Fatalf("ProviderKind(%q).ExecutionKind() = %q, want %q", p, got, wantExec)
		}
	}
	if err := ProviderKind("unknown").Validate(); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("invalid ProviderKind err = %v", err)
	}

	// RFC 8828 relay_only policy MUST reject direct ICE while allowing TURN and WSS.
	if MediaPrivacyRelayOnly.AllowsTier(TransportWebRTCDirect) {
		t.Fatal("relay_only must prohibit webrtc_direct")
	}
	if !MediaPrivacyRelayOnly.AllowsTier(TransportWebRTCTURN) || !MediaPrivacyRelayOnly.AllowsTier(TransportCoreWSS) {
		t.Fatal("relay_only must permit webrtc_turn and core_wss")
	}
	if !MediaPrivacyDirectAllowed.AllowsTier(TransportWebRTCDirect) ||
		!MediaPrivacyDirectAllowed.AllowsTier(TransportWebRTCTURN) ||
		!MediaPrivacyDirectAllowed.AllowsTier(TransportCoreWSS) {
		t.Fatal("direct_allowed must permit all three valid transport tiers")
	}
	if MediaPrivacyDirectAllowed.AllowsTier(TransportTier("bogus")) {
		t.Fatal("unknown transport tier must not be allowed")
	}
	if err := MediaPrivacyPolicy("bogus").Validate(); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("invalid MediaPrivacyPolicy err = %v", err)
	}
	if err := TransportTier("bogus").Validate(); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("invalid TransportTier err = %v", err)
	}
}

func TestVoiceCapabilitiesHalfDuplexTruthfulness(t *testing.T) {
	full := VoiceCapabilities{DownlinkReady: true, UplinkReady: true}
	if !full.FullDuplexReady() || full.HalfDuplexOnly() {
		t.Fatalf("full duplex flags wrong: %+v", full)
	}

	downlinkOnly := VoiceCapabilities{DownlinkReady: true, UplinkReady: false}
	if downlinkOnly.FullDuplexReady() || !downlinkOnly.HalfDuplexOnly() {
		t.Fatalf("downlink-only must report HalfDuplexOnly and NOT FullDuplexReady: %+v", downlinkOnly)
	}

	neither := VoiceCapabilities{}
	if neither.FullDuplexReady() || neither.HalfDuplexOnly() {
		t.Fatalf("neither ready flags wrong: %+v", neither)
	}
}

func TestDialResultValidationAndRetryProhibition(t *testing.T) {
	validCodes := []DialOutcomeCode{
		DialOutcomeAdmitted,
		DialOutcomeDispatchedUncertain,
		DialOutcomeRejected,
		DialOutcomeHostOffline,
		DialOutcomeGenerationMismatch,
		DialOutcomeConflict,
	}
	for _, code := range validCodes {
		if err := code.Validate(); err != nil {
			t.Fatalf("DialOutcomeCode(%q).Validate() = %v", code, err)
		}
	}

	admitted := DialResult{
		OperationID:    "op-dial-1",
		CallID:         "call-1",
		MediaSessionID: "ms-1",
		Code:           DialOutcomeAdmitted,
		SIPCode:        200,
		Capabilities:   &VoiceCapabilities{DownlinkReady: true, UplinkReady: true},
	}
	if err := admitted.Validate(); err != nil {
		t.Fatalf("admitted.Validate() = %v", err)
	}
	if !admitted.ProhibitsAutomaticRetry() {
		t.Fatal("admitted dial must prohibit automatic retry")
	}

	uncertain := DialResult{
		OperationID:   "op-dial-2",
		CallID:        "call-2",
		Code:          DialOutcomeDispatchedUncertain,
		EndingUnknown: true,
		Reason:        "sip invite response lost",
	}
	if err := uncertain.Validate(); err != nil {
		t.Fatalf("uncertain.Validate() = %v", err)
	}
	if !uncertain.ProhibitsAutomaticRetry() {
		t.Fatal("dispatched_uncertain dial must prohibit automatic retry")
	}

	offline := DialResult{
		OperationID: "op-dial-3",
		Code:        DialOutcomeHostOffline,
		Reason:      "hosting agent offline",
	}
	if err := offline.Validate(); err != nil {
		t.Fatalf("offline.Validate() = %v", err)
	}
	if offline.ProhibitsAutomaticRetry() {
		t.Fatal("host_offline pre-dispatch rejection should not mark carrier-uncertain")
	}

	// Admitted without CallID must fail validation.
	badAdmitted := DialResult{OperationID: "op-dial-4", Code: DialOutcomeAdmitted}
	if err := badAdmitted.Validate(); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("admitted without CallID err = %v, want ErrInvalidOutcome", err)
	}

	// JSON round-trip check.
	raw, err := json.Marshal(admitted)
	if err != nil {
		t.Fatalf("json.Marshal(DialResult) = %v", err)
	}
	var decoded DialResult
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(DialResult) = %v", err)
	}
	if decoded.OperationID != admitted.OperationID || decoded.CallID != admitted.CallID ||
		decoded.Code != admitted.Code || decoded.Capabilities == nil || !decoded.Capabilities.FullDuplexReady() {
		t.Fatalf("DialResult JSON round-trip mismatch: %+v", decoded)
	}
}

func TestSMSResultValidationAndPartialOrUncertainRetryProhibition(t *testing.T) {
	// Counterexample #5: lost SMS response with PartsSubmitted=0 and PossiblyDispatched=true.
	lostReply := SMSResult{
		OperationID:        "op-sms-1",
		MessageID:          "msg-1",
		PartsSubmitted:     0,
		PartsTotal:         1,
		PossiblyDispatched: true,
		DeliveryState:      SMSDeliveryUnknown,
		Reason:             "agent response lost after dispatch",
	}
	if err := lostReply.Validate(); err != nil {
		t.Fatalf("lostReply.Validate() = %v", err)
	}
	if !lostReply.ProhibitsAutomaticRetry() {
		t.Fatal("PossiblyDispatched SMS MUST prohibit automatic paid retry")
	}

	// Counterexample #6: partial multipart SMS failure preserves per-part receipts.
	partial := SMSResult{
		OperationID:    "op-sms-2",
		MessageID:      "msg-2",
		PartsSubmitted: 1,
		PartsTotal:     3,
		PartialFailure: true,
		DeliveryState:  SMSDeliveryFailed,
		Parts: []SMSPartReceipt{
			{PartIndex: 0, Submitted: true, Reference: "mr-101", DeliveryState: SMSDeliverySubmitted},
			{PartIndex: 1, Submitted: false, ErrorCode: "timeout", PossiblyDispatched: true, DeliveryState: SMSDeliveryUnknown},
			{PartIndex: 2, Submitted: false, ErrorCode: "aborted", DeliveryState: SMSDeliveryFailed},
		},
	}
	if err := partial.Validate(); err != nil {
		t.Fatalf("partial.Validate() = %v", err)
	}
	if !partial.ProhibitsAutomaticRetry() {
		t.Fatal("partial multipart SMS failure MUST prohibit automatic whole-message retry")
	}

	// Pre-dispatch offline fail-fast rejection has zero carrier submission.
	offline := SMSResult{
		OperationID: "op-sms-3",
		ErrorCode:   string(DialOutcomeHostOffline),
		Reason:      "host offline",
	}
	if err := offline.Validate(); err != nil {
		t.Fatalf("offline.Validate() = %v", err)
	}
	if offline.ProhibitsAutomaticRetry() {
		t.Fatal("pre-dispatch host_offline rejection should not flag carrier dispatch")
	}

	// Validation rejects impossible part counts or duplicate part indexes.
	invalidResults := []SMSResult{
		{OperationID: "op-bad-1", PartsSubmitted: 3, PartsTotal: 2},
		{OperationID: "op-bad-2", PartsSubmitted: -1, PartsTotal: 1},
		{
			OperationID: "op-bad-3",
			PartsTotal:  2,
			Parts: []SMSPartReceipt{
				{PartIndex: 0, Submitted: true},
				{PartIndex: 0, Submitted: false},
			},
		},
		{
			OperationID: "op-bad-4",
			PartsTotal:  2,
			Parts:       []SMSPartReceipt{{PartIndex: 2}},
		},
	}
	for i, res := range invalidResults {
		if err := res.Validate(); !errors.Is(err, ErrInvalidOutcome) {
			t.Fatalf("invalid case %d: Validate() = %v, want ErrInvalidOutcome", i, err)
		}
	}

	raw, err := json.Marshal(partial)
	if err != nil {
		t.Fatalf("json.Marshal(SMSResult) = %v", err)
	}
	var decoded SMSResult
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(SMSResult) = %v", err)
	}
	if decoded.PartsSubmitted != 1 || decoded.PartsTotal != 3 || !decoded.PartialFailure || len(decoded.Parts) != 3 {
		t.Fatalf("SMSResult JSON round-trip mismatch: %+v", decoded)
	}
}

func TestAnswerResultAndHostedRelayFormatGuards(t *testing.T) {
	for _, code := range []AnswerOutcomeCode{
		AnswerOutcomeAccepted,
		AnswerOutcomePreAnswerFailed,
		AnswerOutcomeEndedAfterAttachFailed,
		AnswerOutcomeEndingUnknown,
		AnswerOutcomeAnsweredElsewhere,
	} {
		if err := code.Validate(); err != nil {
			t.Fatalf("AnswerOutcomeCode(%q).Validate() = %v", code, err)
		}
	}

	okAns := AnswerResult{
		OperationID:    "op-ans-1",
		CallID:         "call-1",
		MediaSessionID: "ms-1",
		Code:           AnswerOutcomeAccepted,
		Capabilities:   &VoiceCapabilities{DownlinkReady: true, UplinkReady: true},
	}
	if err := okAns.Validate(); err != nil {
		t.Fatalf("okAns.Validate() = %v", err)
	}

	// Half-duplex accepted answer MUST fail validation (M55 truthfulness).
	halfAns := okAns
	halfAns.Capabilities = &VoiceCapabilities{DownlinkReady: true, UplinkReady: false}
	if err := halfAns.Validate(); !errors.Is(err, ErrHalfDuplexUnsupported) {
		t.Fatalf("half-duplex accepted AnswerResult err = %v, want ErrHalfDuplexUnsupported", err)
	}

	// Phase 2 Core WSS relay strictly requires 8 kHz 320-byte mono S16LE (rejects 16 kHz).
	if err := ValidateHostedRelayFormat(PCM8kMono20ms()); err != nil {
		t.Fatalf("ValidateHostedRelayFormat(8k) = %v", err)
	}
	if err := ValidateHostedRelayFormat(PCM16kMono20ms()); !errors.Is(err, ErrInvalidAudioFormat) {
		t.Fatalf("ValidateHostedRelayFormat(16k) = %v, want ErrInvalidAudioFormat", err)
	}
	if err := RequireFullDuplexVoice(VoiceCapabilities{DownlinkReady: true, UplinkReady: false}); !errors.Is(err, ErrHalfDuplexUnsupported) {
		t.Fatalf("RequireFullDuplexVoice(half) = %v, want ErrHalfDuplexUnsupported", err)
	}
}
