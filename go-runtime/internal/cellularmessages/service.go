// Package cellularmessages exposes typed cellular SMS operations through the
// existing authenticated Core HTTPS listener. Hardware access remains owned
// by the exact live Agent attachment; Core only resolves line identity,
// records durable business events, and preserves submission idempotency.
package cellularmessages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/operations"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

const maximumRequestBytes = 20 << 10

type Catalog interface {
	Get(string) (linecatalog.Line, error)
}

type AgentRuntime interface {
	ResolveModemTargetForCardAction(string, agentlink.ModemAction) (agentlink.ModemTarget, error)
	ExecuteModem(context.Context, string, string, agentlink.ModemRequest) (agentlink.ModemResponse, error)
}

type Service struct {
	catalog    Catalog
	agents     AgentRuntime
	store      *providermessages.Store
	operations *OperationStore
	now        func() time.Time
	allowance  AllowanceDispatchAuthorizer
	policy     *accesscontrol.PolicyGate
}

// SetPolicyGate binds LineGrant, numberpolicy, and usageledger enforcement to
// GET/POST /v1/lines/{lineID}/cellular/messages.
func (service *Service) SetPolicyGate(gate *accesscontrol.PolicyGate) {
	if service == nil {
		return
	}
	service.policy = gate
}

type AllowanceDispatchAuthorizer interface {
	AuthorizeDispatch(queryID, transport, lineID, expectedCardID, operationID, messageID, recipient, body string) error
}

type SendRequest struct {
	ReconcileOnly    bool   `json:"reconcile_only,omitempty"`
	OperationID      string `json:"operation_id"`
	MessageID        string `json:"message_id"`
	Recipient        string `json:"recipient"`
	Body             string `json:"body"`
	ExpectedCardID   string `json:"expected_card_id"`
	AllowanceQueryID string `json:"allowance_query_id,omitempty"`
}

func New(catalog Catalog, agents AgentRuntime, store *providermessages.Store, operations *OperationStore) (*Service, error) {
	if catalog == nil || agents == nil || store == nil || operations == nil {
		return nil, errors.New("invalid cellular message configuration")
	}
	return &Service{catalog: catalog, agents: agents, store: store, operations: operations, now: time.Now}, nil
}

func (service *Service) BindAllowanceDispatchAuthorizer(authorizer AllowanceDispatchAuthorizer) error {
	if service == nil || authorizer == nil {
		return errors.New("allowance dispatch authorizer is required")
	}
	if service.allowance != nil {
		return errors.New("allowance dispatch authorizer is already bound")
	}
	service.allowance = authorizer
	return nil
}

// VerifyMessageRoute resolves the same exact modem/SIM action target used by
// send without performing a modem operation.
func (service *Service) VerifyMessageRoute(lineID, expectedCardID string) error {
	line, err := service.catalog.Get(strings.TrimSpace(lineID))
	if err != nil || !line.Enabled || line.CardID != strings.TrimSpace(expectedCardID) {
		return agentlink.ErrModemOffline
	}
	target, err := service.agents.ResolveModemTargetForCardAction(line.CardID, agentlink.ModemSMSSend)
	if err != nil {
		return err
	}
	if target.SIMSessionGeneration == "" {
		return agentlink.ErrModemOffline
	}
	if ready, code := operations.CellularSMSCAdmission(line.SIM.SMSC, target.SMSC, target.SMSError,
		target.SMSConfigured, target.TopologyObservedAt, service.now().UTC()); !ready {
		return errors.New(code)
	}
	return nil
}

func (service *Service) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if request.URL.RawQuery != "" {
		writeFailure(response, http.StatusBadRequest, "invalid_cellular_message_request")
		return
	}
	lineID := strings.TrimSpace(request.PathValue("lineID"))
	line, err := service.catalog.Get(lineID)
	if err != nil {
		writeFailure(response, http.StatusNotFound, "cellular_line_not_found")
		return
	}
	cardID := strings.TrimSpace(line.CardID)
	if cardID == "" {
		writeFailure(response, http.StatusPreconditionFailed, "cellular_sms_target_unconfigured")
		return
	}
	switch request.Method {
	case http.MethodGet:
		service.list(response, request, lineID, cardID)
	case http.MethodPost:
		service.send(response, request, line)
	default:
		writeFailure(response, http.StatusMethodNotAllowed, "method_not_allowed")
	}
}

func (service *Service) list(response http.ResponseWriter, request *http.Request, lineID, cardID string) {
	pc := accesscontrol.PrincipalFromRequest(request)
	if service.policy != nil {
		if _, grantErr := service.policy.AuthorizeLineCapability(pc, lineID, accesscontrol.CapReadReceivedSMS); grantErr != nil {
			accesscontrol.WritePolicyError(response, grantErr)
			return
		}
	}
	target, err := service.agents.ResolveModemTargetForCardAction(cardID, agentlink.ModemSMSList)
	if err != nil {
		writeAgentFailure(response, err)
		return
	}
	if target.SIMSessionGeneration == "" {
		writeFailure(response, http.StatusPreconditionFailed, "cellular_sms_session_unavailable")
		return
	}
	operationID, err := randomID("sms-list-")
	if err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_identity_failed")
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 35*time.Second)
	result, err := service.agents.ExecuteModem(ctx, target.AgentID, target.ProcessGeneration, agentlink.ModemRequest{
		OperationID: operationID, AttachmentID: target.AttachmentID, EquipmentID: target.EquipmentID,
		CardID: cardID, SIMSessionGeneration: target.SIMSessionGeneration, Action: agentlink.ModemSMSList,
	})
	cancel()
	if err != nil {
		writeAgentFailure(response, err)
		return
	}
	hardwareEventIDs := make([]string, 0, len(result.SMS.Messages))
	for _, message := range result.SMS.Messages {
		eventID, identityErr := providermessages.CellularEventID(target.CardID, message.Fingerprint)
		if identityErr != nil {
			writeFailure(response, http.StatusBadGateway, "cellular_sms_hardware_identity_invalid")
			return
		}
		hardwareEventIDs = append(hardwareEventIDs, eventID)
		if err := service.acceptFact(lineID, target, message); err != nil {
			writeFailure(response, http.StatusInternalServerError, "cellular_sms_persist_failed")
			return
		}
	}
	records, err := service.store.List(lineID, 100)
	if err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_read_failed")
		return
	}
	writeJSON(response, http.StatusOK, map[string]any{"code": "cellular_sms_listed", "messages": records,
		"hardware_session_generation": target.SIMSessionGeneration, "hardware_storage_event_ids": hardwareEventIDs})
}

func (service *Service) send(response http.ResponseWriter, request *http.Request, line linecatalog.Line) {
	lineID, cardID := line.ID, strings.TrimSpace(line.CardID)
	var input SendRequest
	if decodeRequest(request, &input) != nil || !validID(input.OperationID) || !validID(input.MessageID) ||
		strings.TrimSpace(input.Recipient) == "" || len(input.Recipient) > 64 || strings.TrimSpace(input.Body) == "" || len(input.Body) > 16<<10 {
		writeFailure(response, http.StatusBadRequest, "invalid_cellular_sms_submit")
		return
	}
	pc := accesscontrol.PrincipalFromRequest(request)
	var activeGrantID string
	var reservedOpID string
	if service.policy != nil {
		if input.ReconcileOnly {
			grant, grantErr := service.policy.AuthorizeLineCapability(pc, lineID, accesscontrol.CapSendSMS)
			if grantErr != nil {
				accesscontrol.WritePolicyError(response, grantErr)
				return
			}
			activeGrantID = grant.ID
		} else {
			adm, admErr := service.policy.AdmitPaidDispatch(
				pc, usageledger.KindSMS, lineID, cardID,
				input.OperationID, input.Recipient,
				"core_cellular", "", "", input.MessageID, 1,
			)
			if admErr != nil {
				accesscontrol.WritePolicyError(response, admErr)
				return
			}
			activeGrantID = adm.Grant.ID
			reservedOpID = input.OperationID
		}
	}
	if !validTelephone(input.Recipient) {
		service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, "invalid_cellular_sms_submit")
		writeFailure(response, http.StatusBadRequest, "invalid_cellular_sms_submit")
		return
	}
	if strings.TrimSpace(input.ExpectedCardID) != cardID {
		service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, "cellular_sms_card_mismatch")
		writeFailure(response, http.StatusConflict, "cellular_sms_card_mismatch")
		return
	}
	if !line.Enabled && !input.ReconcileOnly {
		service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, "cellular_sms_line_disabled")
		writeFailure(response, http.StatusPreconditionFailed, "cellular_sms_line_disabled")
		return
	}
	if input.AllowanceQueryID != "" {
		if service.allowance == nil || service.allowance.AuthorizeDispatch(strings.TrimSpace(input.AllowanceQueryID), "cellular",
			lineID, cardID, input.OperationID, input.MessageID, input.Recipient, input.Body) != nil {
			service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, "allowance_query_changed")
			writeFailure(response, http.StatusConflict, "allowance_query_changed")
			return
		}
	}
	digest := sha256.Sum256([]byte(input.Body))
	requestIdentity := OperationRecord{
		OperationID: input.OperationID, MessageID: input.MessageID, LineID: lineID,
		CardID: cardID, Recipient: input.Recipient,
		BodySHA256: hex.EncodeToString(digest[:]),
	}
	prior, found, err := service.operations.Get(input.OperationID)
	if err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_operation_read_failed")
		return
	}
	if found {
		if !sameBrowserOperation(prior, requestIdentity) {
			writeFailure(response, http.StatusConflict, "cellular_sms_operation_conflict")
			return
		}
		if input.ReconcileOnly && prior.State != "submitted" {
			service.reconcileReceipt(response, request, prior, input, pc.PrincipalID, activeGrantID)
			return
		}
		service.replayOperation(response, prior, input.Body, pc.PrincipalID, activeGrantID)
		return
	}
	if input.ReconcileOnly {
		writeFailure(response, http.StatusNotFound, "cellular_sms_operation_not_found")
		return
	}
	target, err := service.agents.ResolveModemTargetForCardAction(cardID, agentlink.ModemSMSSend)
	if err != nil {
		service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, err.Error())
		writeAgentFailure(response, err)
		return
	}
	if target.SIMSessionGeneration == "" {
		service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, "cellular_sms_session_unavailable")
		writeFailure(response, http.StatusPreconditionFailed, "cellular_sms_session_unavailable")
		return
	}
	if ready, code := operations.CellularSMSCAdmission(line.SIM.SMSC, target.SMSC, target.SMSError,
		target.SMSConfigured, target.TopologyObservedAt, service.now().UTC()); !ready {
		service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, code)
		writeFailure(response, http.StatusPreconditionFailed, code)
		return
	}
	requestIdentity.AgentID = target.AgentID
	requestIdentity.ProcessGeneration = target.ProcessGeneration
	requestIdentity.AttachmentID = target.AttachmentID
	requestIdentity.EquipmentID = target.EquipmentID
	requestIdentity.CreatedAt = service.now().UTC()
	operation, created, err := service.operations.Begin(requestIdentity)
	if err != nil {
		if errors.Is(err, ErrOperationConflict) {
			writeFailure(response, http.StatusConflict, "cellular_sms_operation_conflict")
		} else {
			writeFailure(response, http.StatusInternalServerError, "cellular_sms_operation_persist_failed")
		}
		return
	}
	if !created {
		service.replayOperation(response, operation, input.Body, pc.PrincipalID, activeGrantID)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 135*time.Second)
	result, err := service.agents.ExecuteModem(ctx, target.AgentID, target.ProcessGeneration, agentlink.ModemRequest{
		OperationID: input.OperationID, AttachmentID: target.AttachmentID, EquipmentID: target.EquipmentID,
		CardID: cardID, SIMSessionGeneration: target.SIMSessionGeneration,
		Action: agentlink.ModemSMSSend, Number: input.Recipient, Body: input.Body,
	})
	cancel()
	if err != nil {
		if definitelyUnsent(err) {
			_ = service.operations.Delete(input.OperationID)
			service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateRejected, err.Error())
			writeAgentFailure(response, err)
		} else {
			diagnostic := submissionDiagnostic(err)
			_, _ = service.operations.Mark(input.OperationID, "uncertain", nil, diagnostic)
			service.settleSMSLedger(reservedOpID, "", 0, usageledger.StateUncertain, diagnostic)
			writeSubmissionUncertain(response, diagnostic)
		}
		return
	}
	operation, err = service.operations.Mark(input.OperationID, "submitted", result.SMS.References)
	if err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_operation_persist_failed")
		return
	}
	partsSubmitted := len(operation.References)
	if partsSubmitted <= 0 {
		partsSubmitted = 1
	}
	service.settleSMSLedger(reservedOpID, operation.MessageID, partsSubmitted, usageledger.StateCompleted, "")
	if err := service.persistSubmission(operation, input.Body, pc.PrincipalID, activeGrantID); err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_persist_failed")
		return
	}
	service.writeSubmitted(response, operation)
}

func (service *Service) reconcileReceipt(response http.ResponseWriter, request *http.Request, record OperationRecord, input SendRequest, principalID, grantID string) {
	agents, ok := service.agents.(interface {
		Status(string) (agentlink.ConnectionStatus, bool)
	})
	if !ok {
		writeFailure(response, http.StatusServiceUnavailable, "sms_receipt_unavailable")
		return
	}
	status, found := agents.Status(record.AgentID)
	if !found {
		writeFailure(response, http.StatusServiceUnavailable, "sms_receipt_agent_offline")
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 15*time.Second)
	defer cancel()
	result, err := service.agents.ExecuteModem(ctx, record.AgentID, status.ProcessGeneration, agentlink.ModemRequest{
		OperationID: record.OperationID, AttachmentID: record.AttachmentID, EquipmentID: record.EquipmentID, CardID: record.CardID,
		Action: agentlink.ModemSMSReceipt, Number: record.Recipient, Body: input.Body,
	})
	if err != nil {
		writeSubmissionUncertain(response, submissionDiagnostic(err))
		return
	}
	if result.SMS == nil || result.SMS.ValidateFor(agentlink.ModemSMSReceipt) != nil {
		writeFailure(response, http.StatusBadGateway, "invalid_sms_receipt")
		return
	}
	updated, err := service.operations.Mark(record.OperationID, "submitted", result.SMS.References)
	if err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_operation_persist_failed")
		return
	}
	partsSubmitted := len(updated.References)
	if partsSubmitted <= 0 {
		partsSubmitted = 1
	}
	service.settleSMSLedger(record.OperationID, updated.MessageID, partsSubmitted, usageledger.StateCompleted, "")
	if err := service.persistSubmission(updated, input.Body, principalID, grantID); err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_persist_failed")
		return
	}
	service.writeSubmitted(response, updated)
}

func (service *Service) replayOperation(response http.ResponseWriter, operation OperationRecord, body, principalID, grantID string) {
	if operation.State != "submitted" {
		writeSubmissionUncertain(response, operation.DiagnosticCode)
		return
	}
	if err := service.persistSubmission(operation, body, principalID, grantID); err != nil {
		writeFailure(response, http.StatusInternalServerError, "cellular_sms_persist_failed")
		return
	}
	service.writeSubmitted(response, operation)
}

func (service *Service) settleSMSLedger(opID, carrierID string, parts int, state, reason string) {
	if service == nil || service.policy == nil || service.policy.Ledger == nil || opID == "" {
		return
	}
	_ = service.policy.Ledger.SettleSMS(opID, carrierID, parts, state, reason, service.now().UTC())
}

func submissionDiagnostic(err error) string {
	var remote *agentlink.RemoteError
	if errors.As(err, &remote) {
		switch remote.Code {
		case "modem_sms_submit_uncertain_timeout", "modem_sms_submit_uncertain_missing_reference", "modem_sms_submit_uncertain_invalid_reference", "modem_sms_submit_uncertain_transport", "modem_sms_submit_uncertain_persistence":
			return remote.Code
		}
	}
	return ""
}

func writeSubmissionUncertain(response http.ResponseWriter, diagnostic string) {
	result := map[string]string{"code": "modem_sms_submit_uncertain"}
	if safe := submissionDiagnostic(&agentlink.RemoteError{Code: diagnostic}); safe != "" {
		result["diagnostic_code"] = safe
	}
	writeJSON(response, http.StatusConflict, result)
}

func (service *Service) persistSubmission(operation OperationRecord, body, principalID, grantID string) error {
	for index, reference := range operation.References {
		event := providermessages.Event{
			SchemaVersion: providermessages.SchemaVersion,
			EventID:       "cellular-submit-" + operation.OperationID + "-" + stringID(index+1),
			LineID:        operation.LineID, ProviderID: "cellular", ProcessGeneration: operation.ProcessGeneration,
			Kind: providermessages.KindSubmitted, ObservedAt: operation.CreatedAt, MessageID: operation.MessageID,
			Part: index + 1, Recipient: operation.Recipient, CallID: messageReferenceID(reference), RPMR: reference,
			State: "submitted", Body: body, PrincipalID: principalID, GrantID: grantID, OperationID: operation.OperationID,
		}
		if err := service.acceptSubmitted(event); err != nil {
			return err
		}
	}
	return nil
}

func (service *Service) writeSubmitted(response http.ResponseWriter, operation OperationRecord) {
	writeJSON(response, http.StatusOK, map[string]any{
		"code": "cellular_sms_submitted", "message_id": operation.MessageID, "references": operation.References,
	})
}

func sameBrowserOperation(stored, request OperationRecord) bool {
	return stored.OperationID == request.OperationID && stored.MessageID == request.MessageID &&
		stored.LineID == request.LineID && stored.CardID == request.CardID &&
		stored.Recipient == request.Recipient && stored.BodySHA256 == request.BodySHA256
}

func definitelyUnsent(err error) bool {
	var remote *agentlink.RemoteError
	if !errors.As(err, &remote) {
		return false
	}
	switch remote.Code {
	case "modem_at_unavailable", "modem_target_replaced", "modem_sms_submit_failed", "modem_paid_call_active", "agent_operation_limit":
		return true
	default:
		return false
	}
}

func (service *Service) acceptSubmitted(event providermessages.Event) error {
	if matched, err := service.submittedExists(event); err != nil || matched {
		return err
	}
	_, _, err := service.store.Accept(event, service.now().UTC())
	if !errors.Is(err, providermessages.ErrConflict) {
		return err
	}
	matched, readErr := service.submittedExists(event)
	if readErr != nil || !matched {
		return errors.Join(err, readErr)
	}
	return nil
}

func (service *Service) submittedExists(event providermessages.Event) (bool, error) {
	record, found, err := service.store.Find(event.LineID, event.ProviderID, event.EventID)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if record.Kind != event.Kind || record.MessageID != event.MessageID || record.Part != event.Part ||
		record.Recipient != event.Recipient || record.CallID != event.CallID || record.RPMR != event.RPMR ||
		record.State != event.State {
		return false, providermessages.ErrConflict
	}
	return true, nil
}

func (service *Service) acceptFact(lineID string, target agentlink.ModemTarget, message agentlink.ModemSMSMessage) error {
	eventID, err := providermessages.CellularEventID(target.CardID, message.Fingerprint)
	if err != nil {
		return err
	}
	event := providermessages.Event{
		SchemaVersion: providermessages.SchemaVersion, EventID: eventID,
		LineID: lineID, ProviderID: "cellular", ProcessGeneration: target.ProcessGeneration,
		ObservedAt: message.ObservedAt,
	}
	switch message.State {
	case "received":
		event.Kind, event.MessageID = providermessages.KindReceived, message.Fingerprint
		event.Sender, event.Body = message.Peer, message.Body
	case "delivery":
		event.Kind, event.State = providermessages.KindDelivery, message.Delivery
		event.CallID, event.RPMR = messageReferenceID(message.Reference), message.Reference
	default:
		return nil
	}
	if legacy, found, readErr := service.store.FindEvent(lineID, "cellular-"+message.Fingerprint); readErr != nil {
		return readErr
	} else if found {
		candidate := event
		candidate.EventID = legacy.EventID
		candidate.ProcessGeneration = legacy.ProcessGeneration
		candidate.ProviderID = legacy.ProviderID
		if legacy.Event == candidate {
			return nil
		}
		return providermessages.ErrConflict
	}
	_, _, err = service.store.Accept(event, service.now().UTC())
	return err
}

func decodeRequest(request *http.Request, target any) error {
	return httpx.DecodeStrictJSONContentType(nil, request, maximumRequestBytes, target)
}

func randomID(prefix string) (string, error) {
	return httpx.RandomHexID(prefix, 16)
}

func validID(value string) bool {
	return httpx.ValidID(value, 200)
}

func validTelephone(value string) bool {
	if len(value) < 1 || len(value) > 32 {
		return false
	}
	digits := 0
	for index, character := range value {
		if character >= '0' && character <= '9' {
			digits++
		} else if character != '+' || index != 0 {
			return false
		}
	}
	return digits > 0
}

func messageReferenceID(reference int) string { return "cellular-mr-" + stringID(reference) }

func stringID(value int) string {
	const digits = "0123456789"
	if value == 0 {
		return "0"
	}
	buffer := [20]byte{}
	position := len(buffer)
	for value > 0 {
		position--
		buffer[position] = digits[value%10]
		value /= 10
	}
	return string(buffer[position:])
}

func writeAgentFailure(response http.ResponseWriter, err error) {
	var remote *agentlink.RemoteError
	switch {
	case errors.As(err, &remote) && remote.Code == "modem_sms_submit_uncertain":
		writeFailure(response, http.StatusConflict, remote.Code)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeFailure(response, http.StatusGatewayTimeout, "cellular_sms_timeout")
	case errors.Is(err, agentlink.ErrModemAmbiguous):
		writeFailure(response, http.StatusConflict, "cellular_sms_target_ambiguous")
	case errors.Is(err, agentlink.ErrModemOffline), errors.Is(err, agentlink.ErrAgentOffline),
		errors.Is(err, agentlink.ErrGenerationMismatch):
		writeFailure(response, http.StatusPreconditionFailed, "cellular_sms_target_unavailable")
	case errors.As(err, &remote):
		writeFailure(response, http.StatusBadGateway, remote.Code)
	default:
		writeFailure(response, http.StatusBadGateway, "cellular_sms_transport_failed")
	}
}

func writeFailure(response http.ResponseWriter, status int, code string) {
	httpx.WriteErrorCode(response, status, code)
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	httpx.WriteJSON(response, status, value)
}
