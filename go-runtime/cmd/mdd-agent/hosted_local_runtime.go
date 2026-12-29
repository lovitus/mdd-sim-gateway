package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	hostedInboundOutboxSchemaVersion = 1
	maxAckedOutboxOriginTombstones   = 2000
	hostedLineIDPrefix               = "hosted-"
)

var (
	hostedRuntimeProcessOnce  sync.Once
	hostedRuntimeProcessNonce string
	hostedRuntimeGenSeq       atomic.Uint64

	errHostOnlyMutationForbidden = errors.New("host_only: remote hardware, SIM, eSIM, proxy, or lifecycle mutations are forbidden on an agent-hosted line")
	errHostedSMSCardMismatch     = errors.New("expected_card_id does not match the current line SIM ICCID")
	errHostedSMSModeMismatch     = errors.New("expected_execution_mode does not match the current line execution mode")
	errHostedSMSRevisionMismatch = errors.New("expected_execution_revision does not match the current hosted line revision")
	errHostedSMSHostMismatch     = errors.New("expected_host_agent_id does not match the current hosted line host")
	errHostedSMSHostOffline      = errors.New("host_offline: hosted line host is offline or unavailable")
	errHostedSMSConflict         = errors.New("card_identity_ambiguous: hosted line is quarantined due to duplicate ICCID conflict")
	errHostedSMSNotReady         = errors.New("hosted line messaging is not ready")
	errHelperStatusPayloadEmpty  = errors.New("helper status response payload is empty")
	errHelperStatusMissingObject = errors.New("helper status response missing status object")
	errHelperStatusStateMissing  = errors.New("helper status response missing runtime state")
	errHostedOutboxUnavailable   = errors.New("hosted inbound SMS outbox store unavailable")
	errHostedOutboxInvalidEntry  = errors.New("hosted inbound SMS outbox entry missing origin_event_id")
)

// initHostedRuntimeProcessNonce generates a process-unique random hex prefix
// once per OS process so distributed hosted runtime_id values never collide
// with a prior process restart starting from counter 1.
func getHostedRuntimeProcessNonce() string {
	hostedRuntimeProcessOnce.Do(func() {
		var buf [8]byte
		if _, err := rand.Read(buf[:]); err == nil {
			hostedRuntimeProcessNonce = hex.EncodeToString(buf[:])
			return
		}
		hostedRuntimeProcessNonce = fmt.Sprintf("%x-%x", os.Getpid(), time.Now().UTC().UnixNano())
	})
	return hostedRuntimeProcessNonce
}

// nextHostedRuntimeIdentity allocates a process-unique runtime_id and monotonic
// runtime_generation suitable for fencing hosted line publications across restarts.
func nextHostedRuntimeIdentity() (runtimeID string, generation uint64) {
	generation = hostedRuntimeGenSeq.Add(1)
	runtimeID = fmt.Sprintf("winrt-%s-%d", getHostedRuntimeProcessNonce(), generation)
	return runtimeID, generation
}

// canonicalHostedICCID validates and canonicalizes a SIM ICCID for distributed
// hosted line identity. Rejects local:<readerName>, hex strings, punctuation,
// and out-of-range lengths via telephony.ValidateDecimalICCID (10..22 digits).
func canonicalHostedICCID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(trimmed), "local:") {
		return "", fmt.Errorf("%w: transient local reader identifier cannot be used as ICCID", telephony.ErrInvalidICCID)
	}
	if err := telephony.ValidateDecimalICCID(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

// hostedLineIDForICCID builds the canonical distributed line identifier
// ("hosted-<ICCID>") after validating canonical decimal ICCID grammar.
func hostedLineIDForICCID(rawICCID string) (string, error) {
	iccid, err := canonicalHostedICCID(rawICCID)
	if err != nil {
		return "", err
	}
	return hostedLineIDPrefix + iccid, nil
}

// helperVoWiFiStatus mirrors the flat JSON schema emitted by
// mdd-local-vowifi-helper (mobilevowifi.Status) without importing the AGPL
// providers/vowifi-go module.
type helperVoWiFiStatus struct {
	State                 string   `json:"state"`
	Code                  string   `json:"code,omitempty"`
	FailedLayer           string   `json:"failed_layer,omitempty"`
	FailureDetail         string   `json:"failure_detail,omitempty"`
	TunnelReady           bool     `json:"tunnel_ready"`
	IMSRegistered         bool     `json:"ims_registered"`
	VoiceAvailable        bool     `json:"voice_available"`
	MessagingAvailable    bool     `json:"messaging_available"`
	ActiveCallID          string   `json:"active_call_id,omitempty"`
	EndingCallID          string   `json:"ending_call_id,omitempty"`
	EndingUnknown         bool     `json:"ending_unknown,omitempty"`
	UncertainCallID       string   `json:"uncertain_call_id,omitempty"`
	PendingIncomingCallID string   `json:"pending_incoming_call_id,omitempty"`
	PendingCaller         string   `json:"pending_caller,omitempty"`
	RetryAfterMS          int64    `json:"retry_after_ms,omitempty"`
	PermanentFailure      bool     `json:"permanent_failure,omitempty"`
	LocalIP               string   `json:"local_ip,omitempty"`
	PDNFamily             string   `json:"pdn_family,omitempty"`
	EPDGAddress           string   `json:"epdg_address,omitempty"`
	AssociatedURIs        []string `json:"associated_uris,omitempty"`
}

type helperStatusEnvelope struct {
	Status          *helperVoWiFiStatus `json:"status"`
	SupportedCodecs []string            `json:"supported_codecs,omitempty"`
}

// decodeHelperStatusResult strictly decodes mdd-local-vowifi-helper's
// statusResult JSON. Any empty payload, invalid JSON, or missing "status"
// object fails closed with an error rather than returning a zero Status.
func decodeHelperStatusResult(raw json.RawMessage) (helperStatusEnvelope, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return helperStatusEnvelope{}, errHelperStatusPayloadEmpty
	}
	var env helperStatusEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return helperStatusEnvelope{}, fmt.Errorf("decode helper status result failed: %w", err)
	}
	if env.Status == nil {
		return helperStatusEnvelope{}, errHelperStatusMissingObject
	}
	return env, nil
}

// helperCallReconciliation captures the fail-closed outcome of checking live
// helper status before deciding whether a local call lease may be cleared.
type helperCallReconciliation struct {
	CanClearLease   bool
	ActiveCallID    string
	EndingCallID    string
	UncertainCallID string
	EndingUnknown   bool
	Summary         string
}

// evaluateHelperCallReconciliation inspects flat mobilevowifi.Status fields and
// refuses clearing any call lease while active_call_id, ending_call_id,
// ending_unknown, or uncertain_call_id indicates an in-flight or unconfirmed call.
func evaluateHelperCallReconciliation(st helperVoWiFiStatus) (helperCallReconciliation, error) {
	state := strings.TrimSpace(st.State)
	if state == "" {
		return helperCallReconciliation{}, errHelperStatusStateMissing
	}
	code := strings.TrimSpace(st.Code)
	if code == "" {
		code = "-"
	}
	activeID := strings.TrimSpace(st.ActiveCallID)
	endingID := strings.TrimSpace(st.EndingCallID)
	uncertainID := strings.TrimSpace(st.UncertainCallID)

	res := helperCallReconciliation{
		ActiveCallID:    activeID,
		EndingCallID:    endingID,
		UncertainCallID: uncertainID,
		EndingUnknown:   st.EndingUnknown,
	}

	if st.EndingUnknown || uncertainID != "" {
		idLabel := uncertainID
		if idLabel == "" {
			idLabel = endingID
		}
		if idLabel == "" {
			idLabel = activeID
		}
		if idLabel == "" {
			idLabel = "unknown"
		}
		res.CanClearLease = false
		res.Summary = fmt.Sprintf("检测到挂断未确认或不确定的本机通话 %s（状态：%s/%s），已保留通话锁", idLabel, state, code)
		return res, nil
	}
	if endingID != "" {
		res.CanClearLease = false
		res.Summary = fmt.Sprintf("检测到正在挂断中的本机通话 %s（状态：%s/%s），已保留通话锁", endingID, state, code)
		return res, nil
	}
	if activeID != "" {
		res.CanClearLease = false
		res.Summary = fmt.Sprintf("已核对本机活跃通话 %s（状态：%s/%s），已保留通话锁", activeID, state, code)
		return res, nil
	}
	res.CanClearLease = true
	res.Summary = fmt.Sprintf("已核对本机 VoWiFi 状态：%s (%s)，当前无活跃通话", state, code)
	return res, nil
}

// localVoWiFiMessagingReady gates local and hosted SMS readiness strictly on
// live SIM alignment, registered state, and mobilevowifi.Status.MessagingAvailable
// (never equating vw.State == "registered" alone to SMS readiness).
func localVoWiFiMessagingReady(state string, matchesLive, messagingAvailable bool) bool {
	return matchesLive && strings.EqualFold(strings.TrimSpace(state), "registered") && messagingAvailable
}

// localVoWiFiVoiceReady gates voice readiness on live SIM alignment, registered
// state, and (when reported by the helper) mobilevowifi.Status.VoiceAvailable.
func localVoWiFiVoiceReady(state string, matchesLive, voiceAvailable, capabilitiesReported bool) bool {
	if !matchesLive || !strings.EqualFold(strings.TrimSpace(state), "registered") {
		return false
	}
	if capabilitiesReported {
		return voiceAvailable
	}
	return true
}

// hostedLineMetadata holds additive hosted-line projection fields parsed from
// Core's /v1/browser/ws snapshot and REST responses.
type hostedLineMetadata struct {
	LineID            string `json:"line_id,omitempty"`
	ID                string `json:"id,omitempty"`
	CardID            string `json:"card_id,omitempty"`
	Name              string `json:"name,omitempty"`
	Enabled           bool   `json:"enabled,omitempty"`
	Deleted           bool   `json:"deleted,omitempty"`
	ExecutionMode     string `json:"execution_mode,omitempty"`
	Management        string `json:"management,omitempty"`
	ProviderKind      string `json:"provider_kind,omitempty"`
	HostAgentID       string `json:"host_agent_id,omitempty"`
	HostLabel         string `json:"host_label,omitempty"`
	PresenceState     string `json:"presence_state,omitempty"`
	SMSReady          *bool  `json:"sms_ready,omitempty"`
	BlockingReason    string `json:"blocking_reason,omitempty"`
	ExecutionRevision uint64 `json:"execution_revision,omitempty"`
	MSISDN            string `json:"msisdn,omitempty"`
	Number            string `json:"number,omitempty"`
}

func (m hostedLineMetadata) normalizedExecutionMode() string {
	mode := strings.ToLower(strings.TrimSpace(m.ExecutionMode))
	if mode == string(telephony.ExecutionAgentHosted) {
		return string(telephony.ExecutionAgentHosted)
	}
	if strings.EqualFold(strings.TrimSpace(m.Management), string(telephony.ManagementHostOnly)) {
		return string(telephony.ExecutionAgentHosted)
	}
	return string(telephony.ExecutionCoreManaged)
}

func (m hostedLineMetadata) normalizedManagement() string {
	mgmt := strings.ToLower(strings.TrimSpace(m.Management))
	if mgmt == string(telephony.ManagementHostOnly) || m.normalizedExecutionMode() == string(telephony.ExecutionAgentHosted) {
		return string(telephony.ManagementHostOnly)
	}
	return string(telephony.ManagementCoreManaged)
}

func (m hostedLineMetadata) isHostOnly() bool {
	return m.normalizedManagement() == string(telephony.ManagementHostOnly)
}

func (m hostedLineMetadata) isAgentHosted() bool {
	return m.normalizedExecutionMode() == string(telephony.ExecutionAgentHosted)
}

func mergeHostedLineMetadata(base, overlay hostedLineMetadata) hostedLineMetadata {
	out := base
	if v := strings.TrimSpace(overlay.LineID); v != "" {
		out.LineID = v
	}
	if v := strings.TrimSpace(overlay.ID); v != "" {
		out.ID = v
	}
	if v := strings.TrimSpace(overlay.CardID); v != "" {
		out.CardID = v
	}
	if v := strings.TrimSpace(overlay.Name); v != "" {
		out.Name = v
	}
	if overlay.Enabled {
		out.Enabled = true
	}
	if overlay.Deleted {
		out.Deleted = true
	}
	if v := strings.TrimSpace(overlay.ExecutionMode); v != "" {
		out.ExecutionMode = v
	}
	if v := strings.TrimSpace(overlay.Management); v != "" {
		out.Management = v
	}
	if v := strings.TrimSpace(overlay.ProviderKind); v != "" {
		out.ProviderKind = v
	}
	if v := strings.TrimSpace(overlay.HostAgentID); v != "" {
		out.HostAgentID = v
	}
	if v := strings.TrimSpace(overlay.HostLabel); v != "" {
		out.HostLabel = v
	}
	if v := strings.TrimSpace(overlay.PresenceState); v != "" {
		out.PresenceState = v
	}
	if overlay.SMSReady != nil {
		v := *overlay.SMSReady
		out.SMSReady = &v
	}
	if v := strings.TrimSpace(overlay.BlockingReason); v != "" {
		out.BlockingReason = v
	}
	if overlay.ExecutionRevision > 0 {
		out.ExecutionRevision = overlay.ExecutionRevision
	}
	if v := strings.TrimSpace(overlay.MSISDN); v != "" {
		out.MSISDN = v
	} else if v := strings.TrimSpace(overlay.Number); v != "" {
		out.MSISDN = v
	}
	return out
}

// extractCatalogHostedMetadata parses additive hosted fields from raw
// browser.snapshot JSON (catalog.lines, lines[], and optional hosted_lines[])
// without requiring internal/linecatalog.Line to have landed those fields yet in Phase 1A.
func extractCatalogHostedMetadata(rawSnapshot []byte) map[string]hostedLineMetadata {
	var envelope struct {
		Catalog struct {
			Lines []hostedLineMetadata `json:"lines"`
		} `json:"catalog"`
		Lines       []hostedLineMetadata `json:"lines"`
		HostedLines []hostedLineMetadata `json:"hosted_lines"`
	}
	if len(bytes.TrimSpace(rawSnapshot)) == 0 {
		return nil
	}
	if err := json.Unmarshal(rawSnapshot, &envelope); err != nil {
		return nil
	}
	out := make(map[string]hostedLineMetadata)
	add := func(items []hostedLineMetadata) {
		for _, item := range items {
			id := strings.TrimSpace(item.ID)
			if id == "" {
				id = strings.TrimSpace(item.LineID)
			}
			if id == "" {
				continue
			}
			if item.MSISDN == "" && item.Number != "" {
				item.MSISDN = item.Number
			}
			item.ID = id
			item.LineID = id
			out[id] = mergeHostedLineMetadata(out[id], item)
		}
	}
	add(envelope.Catalog.Lines)
	add(envelope.Lines)
	add(envelope.HostedLines)
	return out
}

// extractCoreMessageOrigins parses additive origin_event_id / origin_producer_id
// fields from raw browser.snapshot or /v1/messages JSON payloads before
// providermessages.Record adds those Go struct fields in Phase 1B.
func extractCoreMessageOrigins(rawJSON []byte) map[string]string {
	var env struct {
		Messages []struct {
			EventID       string `json:"event_id"`
			OriginEventID string `json:"origin_event_id"`
		} `json:"messages"`
	}
	if len(bytes.TrimSpace(rawJSON)) == 0 {
		return nil
	}
	if err := json.Unmarshal(rawJSON, &env); err != nil {
		return nil
	}
	var out map[string]string
	for _, m := range env.Messages {
		evID := strings.TrimSpace(m.EventID)
		origID := strings.TrimSpace(m.OriginEventID)
		if evID == "" || origID == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[evID] = origID
	}
	return out
}

// shouldPollCoreProviderStatus reports whether Core's providercontrol status
// endpoint (/v1/lines/{id}/vowifi/status) should be polled for a catalog line.
// Agent-hosted / host_only lines MUST be skipped because they do not run in
// Core's local vowifi-provider process.
func shouldPollCoreProviderStatus(enabled, deleted bool, meta hostedLineMetadata) bool {
	if !enabled || deleted {
		return false
	}
	if meta.isAgentHosted() || meta.isHostOnly() {
		return false
	}
	return true
}

// guardRemoteHostOnlyTarget returns errHostOnlyMutationForbidden when lineID or
// cardID matches a host_only / agent_hosted line in hostedMeta.
func guardRemoteHostOnlyTarget(lineID, cardID string, hostedMeta map[string]hostedLineMetadata) error {
	lineID = strings.TrimSpace(lineID)
	cardID = strings.TrimSpace(cardID)
	if lineID != "" {
		if meta, ok := hostedMeta[lineID]; ok && meta.isHostOnly() {
			return fmt.Errorf("%w (line %s)", errHostOnlyMutationForbidden, lineID)
		}
	}
	if cardID != "" {
		for id, meta := range hostedMeta {
			if !meta.isHostOnly() {
				continue
			}
			if strings.TrimSpace(meta.CardID) == cardID {
				return fmt.Errorf("%w (card %s / line %s)", errHostOnlyMutationForbidden, cardID, id)
			}
		}
	}
	return nil
}

// desktopCoreSMSSendFence carries caller-supplied target identity and hosted
// execution fencing fields from /api/desktop/messages/send into Core SMS send.
type desktopCoreSMSSendFence struct {
	ExpectedCardID            string
	ExpectedExecutionMode     string
	ExpectedExecutionRevision uint64
	ExpectedHostAgentID       string
	ComposeOpID               string
}

// validateCoreSMSSendFence verifies expected_card_id and hosted execution fences
// fail-closed before dispatching a billable Core SMS request.
func validateCoreSMSSendFence(lineID, actualCardID string, meta hostedLineMetadata, fence desktopCoreSMSSendFence) (effectiveCardID string, err error) {
	actualCard := strings.TrimSpace(actualCardID)
	if actualCard == "" {
		actualCard = strings.TrimSpace(meta.CardID)
	}
	expectedCard := strings.TrimSpace(fence.ExpectedCardID)
	if expectedCard != "" {
		if actualCard == "" || actualCard != expectedCard {
			return "", fmt.Errorf("%w: expected %s, actual %s", errHostedSMSCardMismatch, expectedCard, actualCard)
		}
		effectiveCardID = expectedCard
	} else {
		effectiveCardID = actualCard
	}

	actualMode := meta.normalizedExecutionMode()
	if expMode := strings.ToLower(strings.TrimSpace(fence.ExpectedExecutionMode)); expMode != "" && expMode != actualMode {
		return "", fmt.Errorf("%w: expected %s, actual %s", errHostedSMSModeMismatch, expMode, actualMode)
	}

	if fence.ExpectedExecutionRevision > 0 && meta.ExecutionRevision > 0 && fence.ExpectedExecutionRevision != meta.ExecutionRevision {
		return "", fmt.Errorf("%w: expected %d, actual %d", errHostedSMSRevisionMismatch, fence.ExpectedExecutionRevision, meta.ExecutionRevision)
	}

	if expHost := strings.TrimSpace(fence.ExpectedHostAgentID); expHost != "" && strings.TrimSpace(meta.HostAgentID) != "" && expHost != strings.TrimSpace(meta.HostAgentID) {
		return "", fmt.Errorf("%w: expected %s, actual %s", errHostedSMSHostMismatch, expHost, meta.HostAgentID)
	}

	if meta.isAgentHosted() {
		pres := strings.ToLower(strings.TrimSpace(meta.PresenceState))
		if pres == "conflict" || strings.Contains(strings.ToLower(meta.BlockingReason), "conflict") {
			return "", errHostedSMSConflict
		}
		if pres == "offline" || strings.EqualFold(strings.TrimSpace(meta.BlockingReason), "host_offline") {
			return "", errHostedSMSHostOffline
		}
		if meta.SMSReady != nil && !*meta.SMSReady {
			if reason := strings.TrimSpace(meta.BlockingReason); reason != "" {
				return "", fmt.Errorf("%w: %s", errHostedSMSNotReady, reason)
			}
			return "", errHostedSMSNotReady
		}
	}

	return effectiveCardID, nil
}

type coreSMSSendRequestInput struct {
	LineID                    string
	Transport                 string
	OperationID               string
	MessageID                 string
	CardID                    string
	Recipient                 string
	Body                      string
	Meta                      hostedLineMetadata
	ExpectedExecutionRevision uint64
}

// buildCoreSMSSendRequest builds the Core HTTP path and strict-JSON request
// body for /v1/lines/{lineID}/{vowifi/messages/send|cellular/messages}.
// Core enforces DisallowUnknownFields on both endpoints:
//   - hosted lines always dispatch via /vowifi/messages/send and fence via
//     expected_card_id + expected_execution_revision (never expected_host_agent_id,
//     which is verified locally by validateCoreSMSSendFence);
//   - cellular SMS (/cellular/messages) does not accept expected_execution_revision.
func buildCoreSMSSendRequest(in coreSMSSendRequestInput) (string, map[string]any) {
	transport := strings.ToLower(strings.TrimSpace(in.Transport))
	if in.Meta.isAgentHosted() {
		transport = "vowifi"
	}
	var path string
	if transport == "cellular" {
		path = "/v1/lines/" + url.PathEscape(in.LineID) + "/cellular/messages"
	} else {
		path = "/v1/lines/" + url.PathEscape(in.LineID) + "/vowifi/messages/send"
	}
	reqBody := map[string]any{
		"operation_id":     in.OperationID,
		"message_id":       in.MessageID,
		"expected_card_id": in.CardID,
		"recipient":        in.Recipient,
		"body":             in.Body,
	}
	if transport != "cellular" && in.ExpectedExecutionRevision > 0 {
		reqBody["expected_execution_revision"] = in.ExpectedExecutionRevision
	}
	return path, reqBody
}

// mergeDeliveryReceipts overlays KindDelivery status/error receipts onto their
// matching KindSubmitted records and normalizes empty State from DeliveryState,
// returning only displayable conversation records (excluding raw KindDelivery).
func mergeDeliveryReceipts(messages []providermessages.Record) []providermessages.Record {
	if len(messages) == 0 {
		return nil
	}
	deliveryTime := func(r providermessages.Record) time.Time {
		if !r.ReceivedAt.IsZero() {
			return r.ReceivedAt
		}
		return r.ObservedAt
	}
	newer := func(candidate, existing providermessages.Record) bool {
		tc, te := deliveryTime(candidate), deliveryTime(existing)
		if !tc.Equal(te) {
			return tc.After(te)
		}
		return candidate.EventID >= existing.EventID
	}

	type partKey struct {
		lineID, transport, msgID string
		part                     int
	}
	type msgKey struct {
		lineID, transport, msgID string
	}
	type refKey struct {
		lineID, transport, ref string
	}

	byPart := make(map[partKey]providermessages.Record)
	byMsg := make(map[msgKey]providermessages.Record)
	byRef := make(map[refKey]providermessages.Record)

	for _, m := range messages {
		if m.Kind != providermessages.KindDelivery {
			continue
		}
		lineID := strings.TrimSpace(m.LineID)
		tr := strings.ToLower(strings.TrimSpace(m.Transport))
		if msgID := strings.TrimSpace(m.MessageID); msgID != "" {
			pk := partKey{lineID: lineID, transport: tr, msgID: msgID, part: m.Part}
			if prev, ok := byPart[pk]; !ok || newer(m, prev) {
				byPart[pk] = m
			}
			mk := msgKey{lineID: lineID, transport: tr, msgID: msgID}
			if prev, ok := byMsg[mk]; !ok || newer(m, prev) {
				byMsg[mk] = m
			}
		}
		if cid := strings.TrimSpace(m.CallID); cid != "" {
			rk := refKey{lineID: lineID, transport: tr, ref: "call:" + cid}
			if prev, ok := byRef[rk]; !ok || newer(m, prev) {
				byRef[rk] = m
			}
		}
		if m.RPMR > 0 {
			rk := refKey{lineID: lineID, transport: tr, ref: "rpmr:" + strconv.Itoa(m.RPMR)}
			if prev, ok := byRef[rk]; !ok || newer(m, prev) {
				byRef[rk] = m
			}
		}
	}

	out := make([]providermessages.Record, 0, len(messages))
	for _, m := range messages {
		if m.Kind == providermessages.KindDelivery {
			continue
		}
		rec := m
		if rec.Kind == providermessages.KindSubmitted {
			lineID := strings.TrimSpace(rec.LineID)
			tr := strings.ToLower(strings.TrimSpace(rec.Transport))
			var rep providermessages.Record
			found := false
			if msgID := strings.TrimSpace(rec.MessageID); msgID != "" {
				if hit, ok := byPart[partKey{lineID: lineID, transport: tr, msgID: msgID, part: rec.Part}]; ok {
					rep, found = hit, true
				} else if hit, ok := byPart[partKey{lineID: lineID, transport: tr, msgID: msgID, part: 0}]; ok {
					rep, found = hit, true
				} else if rec.Part <= 1 {
					if hit, ok := byMsg[msgKey{lineID: lineID, transport: tr, msgID: msgID}]; ok {
						rep, found = hit, true
					}
				}
			}
			if !found {
				if cid := strings.TrimSpace(rec.CallID); cid != "" {
					if hit, ok := byRef[refKey{lineID: lineID, transport: tr, ref: "call:" + cid}]; ok {
						rep, found = hit, true
					}
				}
			}
			if !found && rec.RPMR > 0 {
				if hit, ok := byRef[refKey{lineID: lineID, transport: tr, ref: "rpmr:" + strconv.Itoa(rec.RPMR)}]; ok {
					rep, found = hit, true
				}
			}
			if found {
				if st := strings.TrimSpace(rep.State); st != "" {
					rec.State = st
				} else if ds := strings.TrimSpace(rep.DeliveryState); ds != "" {
					rec.State = ds
				}
				if ds := strings.TrimSpace(rep.DeliveryState); ds != "" {
					rec.DeliveryState = ds
				} else if st := strings.TrimSpace(rep.State); st != "" {
					rec.DeliveryState = st
				}
				if errText := strings.TrimSpace(rep.Error); errText != "" {
					rec.Error = errText
				}
				if rep.SIPCode != 0 {
					rec.SIPCode = rep.SIPCode
				}
				if rep.RPCause != 0 {
					rec.RPCause = rep.RPCause
				}
			}
			if strings.TrimSpace(rec.State) == "" {
				if ds := strings.TrimSpace(rec.DeliveryState); ds != "" {
					rec.State = ds
				} else {
					rec.State = "submitted"
				}
			}
		}
		out = append(out, rec)
	}
	return out
}

// --- Portable User Preferences (publish_local_lines default false on upgrade) ---

type hostedDesktopPrefs struct {
	PlaybackID             string `json:"playback_id,omitempty"`
	CaptureID              string `json:"capture_id,omitempty"`
	AutoReleaseIdleMinutes int    `json:"auto_release_idle_minutes"`
	AutoReleaseConfigured  bool   `json:"auto_release_configured,omitempty"`
	PublishLocalLines      bool   `json:"publish_local_lines,omitempty"`
}

func loadHostedDesktopPrefs(path string) (hostedDesktopPrefs, error) {
	if strings.TrimSpace(path) == "" {
		return hostedDesktopPrefs{}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return hostedDesktopPrefs{}, nil
		}
		return hostedDesktopPrefs{}, err
	}
	var p hostedDesktopPrefs
	if err := json.Unmarshal(raw, &p); err != nil {
		return hostedDesktopPrefs{}, err
	}
	// Missing publish_local_lines on upgrade intentionally decodes as false.
	return p, nil
}

func saveHostedDesktopPrefs(path string, p hostedDesktopPrefs) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// evaluateLocalLinePublishEligibility checks whether this Windows desktop
// session is eligible to publish local lines over the Session-0 Agent pipe
// without ever leaking Agent tokens or implicitly mutating readerModeStore.
func evaluateLocalLinePublishEligibility(standaloneMode, remoteOnlyMode, serviceInstalled, serviceRunning, elevated, hardwareControl, coreConfigured bool) (eligible bool, reason string) {
	switch {
	case remoteOnlyMode:
		return false, "当前处于仅远程模式，本机未托管物理读卡器"
	case standaloneMode || !serviceInstalled:
		return false, "当前为独立本机模式（未安装已注册的 MDDAgent 服务），接入网关服务后方可发布本机电话线路"
	case !serviceRunning:
		return false, "本机 MDDAgent 服务未运行，暂无法向网关发布本机电话线路"
	case !coreConfigured:
		return false, "本机 MDDAgent 服务尚未接入 MDD Core 网关，请先完成服务接入配置"
	case !elevated && !hardwareControl:
		return false, "当前桌面账户缺少本机硬件控制（HardwareControl）授权，禁止发布本机电话线路"
	default:
		return true, ""
	}
}

// --- Durable Inbound SMS Outbox Journal (independent of trimmed display journal) ---

type hostedInboundSMSOutboxEntry struct {
	OriginEventID       string     `json:"origin_event_id"`
	OriginProducerID    string     `json:"origin_producer_id,omitempty"`
	CardID              string     `json:"card_id,omitempty"`
	HostedLineID        string     `json:"hosted_line_id,omitempty"`
	LocalLineID         string     `json:"local_line_id,omitempty"`
	ReaderName          string     `json:"reader_name,omitempty"`
	OwnershipGeneration uint64     `json:"ownership_generation,omitempty"`
	SessionGeneration   string     `json:"session_generation,omitempty"`
	RuntimeID           string     `json:"runtime_id,omitempty"`
	RuntimeGeneration   uint64     `json:"runtime_generation,omitempty"`
	MessageID           string     `json:"message_id,omitempty"`
	Sender              string     `json:"sender,omitempty"`
	Recipient           string     `json:"recipient,omitempty"`
	Body                string     `json:"body,omitempty"`
	Transport           string     `json:"transport,omitempty"`
	ObservedAt          time.Time  `json:"observed_at"`
	CreatedAt           time.Time  `json:"created_at"`
	Acked               bool       `json:"acked,omitempty"`
	AckedAt             *time.Time `json:"acked_at,omitempty"`
	CoreEventID         string     `json:"core_event_id,omitempty"`
}

type hostedInboundOutboxState struct {
	SchemaVersion int                           `json:"schema_version"`
	Entries       []hostedInboundSMSOutboxEntry `json:"entries,omitempty"`
}

// hostedInboundOutboxStore durably persists every locally received inbound SMS
// in a dedicated encrypted file completely separate from dpapiLocalJournalsStore
// (which trims display history at 400 rows). Unacked entries are NEVER evicted;
// acked tombstones are retained for origin-aware Core echo deduplication.
type hostedInboundOutboxStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)

	mu            sync.Mutex
	loaded        bool
	unreadableErr error
	state         hostedInboundOutboxState
	lastCanonical string
}

func newHostedInboundOutboxStore(path string, protect, unprotect func([]byte) ([]byte, error)) *hostedInboundOutboxStore {
	return &hostedInboundOutboxStore{
		path:      strings.TrimSpace(path),
		protect:   protect,
		unprotect: unprotect,
		state:     hostedInboundOutboxState{SchemaVersion: hostedInboundOutboxSchemaVersion},
	}
}

func (s *hostedInboundOutboxStore) ensureLoadedLocked() error {
	if s.loaded {
		return s.unreadableErr
	}
	if s.path == "" {
		s.unreadableErr = errors.New("hosted inbound outbox path unavailable")
		s.loaded = true
		return s.unreadableErr
	}
	rawFile, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.state = hostedInboundOutboxState{SchemaVersion: hostedInboundOutboxSchemaVersion}
			raw, _ := json.Marshal(s.state)
			s.lastCanonical = string(raw)
			s.loaded = true
			return nil
		}
		s.unreadableErr = fmt.Errorf("read hosted inbound outbox failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawFile)))
	if err != nil {
		s.unreadableErr = fmt.Errorf("decode hosted inbound outbox envelope failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	if s.unprotect == nil {
		s.unreadableErr = errors.New("hosted inbound outbox unprotect callback unavailable")
		s.loaded = true
		return s.unreadableErr
	}
	plain, err := s.unprotect(cipher)
	if err != nil {
		s.unreadableErr = fmt.Errorf("decrypt hosted inbound outbox failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	defer clear(plain)

	var loaded hostedInboundOutboxState
	if err := json.Unmarshal(plain, &loaded); err != nil {
		s.unreadableErr = fmt.Errorf("parse hosted inbound outbox JSON failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	if loaded.SchemaVersion == 0 {
		loaded.SchemaVersion = hostedInboundOutboxSchemaVersion
	}
	canonical, _ := json.Marshal(loaded)
	s.state = loaded
	s.lastCanonical = string(canonical)
	s.loaded = true
	return nil
}

func (s *hostedInboundOutboxStore) commitLocked() error {
	if s.unreadableErr != nil {
		return fmt.Errorf("refusing to overwrite unreadable hosted inbound outbox: %w", s.unreadableErr)
	}
	raw, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	canonical := string(raw)
	if s.loaded && canonical == s.lastCanonical {
		clear(raw)
		return nil
	}
	if s.protect == nil {
		clear(raw)
		return errors.New("hosted inbound outbox protect callback unavailable")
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
	s.lastCanonical = canonical
	s.loaded = true
	return nil
}

func cloneOutboxEntries(in []hostedInboundSMSOutboxEntry) []hostedInboundSMSOutboxEntry {
	out := make([]hostedInboundSMSOutboxEntry, len(in))
	copy(out, in)
	return out
}

func (s *hostedInboundOutboxStore) pruneAckedLocked() {
	var pending []hostedInboundSMSOutboxEntry
	var acked []hostedInboundSMSOutboxEntry
	for _, entry := range s.state.Entries {
		if entry.Acked {
			acked = append(acked, entry)
		} else {
			pending = append(pending, entry)
		}
	}
	if len(acked) <= maxAckedOutboxOriginTombstones {
		return
	}
	sort.Slice(acked, func(i, j int) bool {
		ti, tj := acked[i].CreatedAt, acked[j].CreatedAt
		if acked[i].AckedAt != nil {
			ti = *acked[i].AckedAt
		}
		if acked[j].AckedAt != nil {
			tj = *acked[j].AckedAt
		}
		return ti.After(tj)
	})
	acked = acked[:maxAckedOutboxOriginTombstones]
	s.state.Entries = append(pending, acked...)
}

// Enqueue durably records a locally received inbound SMS in the outbox.
// Duplicate calls with the same OriginEventID are idempotent and return added=false.
func (s *hostedInboundOutboxStore) Enqueue(entry hostedInboundSMSOutboxEntry) (bool, error) {
	if s == nil {
		return false, errHostedOutboxUnavailable
	}
	entry.OriginEventID = strings.TrimSpace(entry.OriginEventID)
	if entry.OriginEventID == "" {
		return false, errHostedOutboxInvalidEntry
	}
	if entry.Transport == "" {
		entry.Transport = "vowifi"
	}
	now := time.Now().UTC()
	if entry.ObservedAt.IsZero() {
		entry.ObservedAt = now
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	if canonical, err := canonicalHostedICCID(entry.CardID); err == nil {
		entry.CardID = canonical
		if strings.TrimSpace(entry.HostedLineID) == "" {
			entry.HostedLineID = hostedLineIDPrefix + canonical
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	for _, existing := range s.state.Entries {
		if existing.OriginEventID == entry.OriginEventID {
			return false, nil
		}
	}
	prev := cloneOutboxEntries(s.state.Entries)
	s.state.Entries = append(s.state.Entries, entry)
	s.pruneAckedLocked()
	if err := s.commitLocked(); err != nil {
		s.state.Entries = prev
		return false, err
	}
	return true, nil
}

// Pending returns all unacked inbound SMS outbox entries in chronological FIFO order.
func (s *hostedInboundOutboxStore) Pending() ([]hostedInboundSMSOutboxEntry, error) {
	if s == nil {
		return nil, errHostedOutboxUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	var pending []hostedInboundSMSOutboxEntry
	for _, entry := range s.state.Entries {
		if !entry.Acked {
			pending = append(pending, entry)
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		if !pending[i].ObservedAt.Equal(pending[j].ObservedAt) {
			return pending[i].ObservedAt.Before(pending[j].ObservedAt)
		}
		return pending[i].OriginEventID < pending[j].OriginEventID
	})
	return pending, nil
}

// MarkAcked records Core's durable ACK (and optional Core EventID) for an
// outbox entry while keeping the origin tombstone for echo deduplication.
func (s *hostedInboundOutboxStore) MarkAcked(originEventID, coreEventID string) error {
	if s == nil {
		return errHostedOutboxUnavailable
	}
	originEventID = strings.TrimSpace(originEventID)
	coreEventID = strings.TrimSpace(coreEventID)
	if originEventID == "" {
		return errHostedOutboxInvalidEntry
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	idx := -1
	for i := range s.state.Entries {
		if s.state.Entries[i].OriginEventID == originEventID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	prev := cloneOutboxEntries(s.state.Entries)
	now := time.Now().UTC()
	s.state.Entries[idx].Acked = true
	if s.state.Entries[idx].AckedAt == nil {
		s.state.Entries[idx].AckedAt = &now
	}
	if coreEventID != "" {
		s.state.Entries[idx].CoreEventID = coreEventID
	}
	s.pruneAckedLocked()
	if err := s.commitLocked(); err != nil {
		s.state.Entries = prev
		return err
	}
	return nil
}

// BindCoreEcho checks whether a Core inbound SMS record is an echo of a locally
// originated inbound SMS in the outbox. When matched, it binds coreEventID onto
// the outbox entry (best-effort) and returns matched=true plus the originEventID
// so notification/unread increments are suppressed BEFORE firing.
func (s *hostedInboundOutboxStore) BindCoreEcho(rec providermessages.Record, originEventID string) (matched bool, matchedOriginID string) {
	if s == nil || rec.Kind != providermessages.KindReceived {
		return false, ""
	}
	originEventID = strings.TrimSpace(originEventID)
	coreEvID := strings.TrimSpace(rec.EventID)
	coreMsgID := strings.TrimSpace(rec.MessageID)
	coreCardID := strings.TrimSpace(rec.CardID)
	if coreCardID == "" && strings.HasPrefix(strings.TrimSpace(rec.LineID), hostedLineIDPrefix) {
		coreCardID = strings.TrimPrefix(strings.TrimSpace(rec.LineID), hostedLineIDPrefix)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, ""
	}
	matchIdx := -1
	for i := range s.state.Entries {
		e := s.state.Entries[i]
		// 1. Authoritative origin_event_id match.
		if originEventID != "" && e.OriginEventID == originEventID {
			matchIdx = i
			break
		}
		// 2. Previously bound Core EventID match.
		if coreEvID != "" && (e.CoreEventID == coreEvID || e.OriginEventID == coreEvID) {
			matchIdx = i
			break
		}
		// 3. Exact MessageID + CardID match (when local helper provided a message_id).
		if coreMsgID != "" && e.MessageID != "" && e.MessageID == coreMsgID &&
			(coreCardID == "" || e.CardID == "" || e.CardID == coreCardID) {
			matchIdx = i
			break
		}
	}
	if matchIdx < 0 {
		return false, ""
	}
	entry := s.state.Entries[matchIdx]
	if coreEvID != "" && entry.CoreEventID == "" {
		prev := cloneOutboxEntries(s.state.Entries)
		s.state.Entries[matchIdx].CoreEventID = coreEvID
		if err := s.commitLocked(); err != nil {
			s.state.Entries = prev
		}
	}
	return true, entry.OriginEventID
}

// HasOriginEvent reports whether originEventID has already been recorded in
// this host's durable outbox (pending or acked tombstone), enabling
// origin-aware echo deduplication via clientcore/hosted.InboundOutbox.
func (s *hostedInboundOutboxStore) HasOriginEvent(originEventID string) (bool, error) {
	if s == nil {
		return false, errHostedOutboxUnavailable
	}
	originEventID = strings.TrimSpace(originEventID)
	if originEventID == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	for _, entry := range s.state.Entries {
		if entry.OriginEventID == originEventID {
			return true, nil
		}
	}
	return false, nil
}

// SnapshotEntries returns a defensive copy of all outbox entries (pending + acked).
func (s *hostedInboundOutboxStore) SnapshotEntries() ([]hostedInboundSMSOutboxEntry, error) {
	if s == nil {
		return nil, errHostedOutboxUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	return cloneOutboxEntries(s.state.Entries), nil
}

// filterEchoedLocalMessages removes locally stored messages that are already
// present in Core's echoed messages (matched by origin_event_id, core_event_id,
// or exact message_id + card_id) so a single inbound SMS never renders twice
// when merging Core and local conversation timelines.
func filterEchoedLocalMessages(
	localMsgs []providermessages.Record,
	coreMsgs []providermessages.Record,
	coreOriginByEventID map[string]string,
	outboxEntries []hostedInboundSMSOutboxEntry,
) []providermessages.Record {
	if len(localMsgs) == 0 || len(coreMsgs) == 0 {
		return localMsgs
	}
	coreByEventID := make(map[string]struct{}, len(coreMsgs))
	coreByOriginID := make(map[string]struct{}, len(coreOriginByEventID))
	coreByCardMsgID := make(map[string]struct{}, len(coreMsgs))
	for _, cm := range coreMsgs {
		if evID := strings.TrimSpace(cm.EventID); evID != "" {
			coreByEventID[evID] = struct{}{}
			if orig := strings.TrimSpace(coreOriginByEventID[evID]); orig != "" {
				coreByOriginID[orig] = struct{}{}
			}
		}
		if msgID := strings.TrimSpace(cm.MessageID); msgID != "" {
			cid := strings.TrimSpace(cm.CardID)
			if cid == "" && strings.HasPrefix(strings.TrimSpace(cm.LineID), hostedLineIDPrefix) {
				cid = strings.TrimPrefix(strings.TrimSpace(cm.LineID), hostedLineIDPrefix)
			}
			if cid != "" {
				coreByCardMsgID[cid+"\x00"+msgID] = struct{}{}
			}
		}
	}
	outboxByOrigin := make(map[string]hostedInboundSMSOutboxEntry, len(outboxEntries))
	for _, e := range outboxEntries {
		outboxByOrigin[e.OriginEventID] = e
	}
	filtered := make([]providermessages.Record, 0, len(localMsgs))
	for _, lm := range localMsgs {
		evID := strings.TrimSpace(lm.EventID)
		if _, dup := coreByEventID[evID]; dup {
			continue
		}
		if _, dup := coreByOriginID[evID]; dup {
			continue
		}
		if entry, ok := outboxByOrigin[evID]; ok {
			if entry.CoreEventID != "" {
				if _, dup := coreByEventID[entry.CoreEventID]; dup {
					continue
				}
			}
		}
		if msgID := strings.TrimSpace(lm.MessageID); msgID != "" {
			if cid := strings.TrimSpace(lm.CardID); cid != "" {
				if _, dup := coreByCardMsgID[cid+"\x00"+msgID]; dup {
					continue
				}
			}
		}
		filtered = append(filtered, lm)
	}
	return filtered
}
