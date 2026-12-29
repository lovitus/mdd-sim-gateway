// Package providercontrol routes authenticated public line operations to the
// current same-host VoWiFi provider without exposing its loopback token.
package providercontrol

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

const (
	maximumRequestBytes      = 64 << 10
	maximumOperationDuration = 125 * time.Second
)

type Handler struct {
	admit       func() (func(), error)
	providers   *mediaauth.ProviderDirectory
	http        *http.Client
	catalog     PaidActionCatalog
	cardRoutes  CardRouteResolver
	allowance   AllowanceDispatchAuthorizer
	hostedSMS   HostedSMSDispatcher
	calls       CallRecorder
	policy      *accesscontrol.PolicyGate
	requestMu   sync.RWMutex
	requester   RuntimeIntentRequester
	callTimeout func() (time.Duration, error)
	callOpsMu   sync.Mutex
	callOps     map[string]string // lineID+"\x00"+callID -> operationID for ledger settlement
	callActors  map[string]string // lineID+"\x00"+callID -> actor principal_id mirror
}

// HostedSMSRequest carries a validated outbound SMS dispatch for an
// agent_hosted line before Core touches the Core-managed provider directory.
type HostedSMSRequest struct {
	LineID                    string
	CardID                    string
	OperationID               string
	MessageID                 string
	Recipient                 string
	Body                      string
	PrincipalID               string
	GrantID                   string
	AllowanceQueryID          string
	ExpectedExecutionRevision uint64
}

// HostedSMSResponse carries the HTTP status and JSON body produced by Core's
// hosted SMS dispatcher.
type HostedSMSResponse struct {
	StatusCode int
	Body       any
}

// HostedSMSDispatcher handles POST /v1/lines/{lineID}/vowifi/messages/send
// for agent_hosted lines before Core looks up any local VoWiFi provider.
type HostedSMSDispatcher interface {
	DispatchHostedSMS(ctx context.Context, req HostedSMSRequest) HostedSMSResponse
}

type CallRecorder interface {
	Start(lineID, transport, callID, direction, peer string, at time.Time) error
	Active(lineID, transport, callID string, at time.Time) error
	Finish(lineID, transport, callID, status string, at time.Time) error
}

// PaidActionCatalog resolves the current durable SIM identity immediately
// before an outgoing carrier action is dispatched.
type PaidActionCatalog interface {
	Get(string) (linecatalog.Line, error)
}

type CardRouteResolver interface {
	ResolveCardRoute(string) (agentlink.CardRouteTarget, error)
}

type AllowanceDispatchAuthorizer interface {
	AuthorizeDispatch(queryID, transport, lineID, expectedCardID, operationID, messageID, recipient, body string) error
}

// RuntimeIntentRequester is the narrow synchronous facade implemented by the
// runtime reconciler. Public lifecycle requests persist intent through it and
// wait for an exact observed target; they never invoke a Provider directly.
type RuntimeIntentRequester interface {
	RequestIntent(context.Context, string, bool, string, ...string) (vowifiipc.OperationResult, error)
}

type Option func(*Handler) error

func WithAdmission(admit func() (func(), error)) Option {
	return func(handler *Handler) error { handler.admit = admit; return nil }
}

// WithPolicyGate attaches durable LineGrant, numberpolicy, and usageledger
// enforcement to /v1/lines/{lineID}/vowifi/{operation...}.
func WithPolicyGate(gate *accesscontrol.PolicyGate) Option {
	return func(handler *Handler) error { handler.policy = gate; return nil }
}

// SetPolicyGate binds or updates the PolicyGate after construction.
func (handler *Handler) SetPolicyGate(gate *accesscontrol.PolicyGate) {
	if handler == nil {
		return
	}
	handler.policy = gate
}

func (handler *Handler) operationDuration(prepared preparedOperation) (time.Duration, error) {
	if prepared.call == nil || prepared.call.action != "start" || handler.callTimeout == nil {
		return maximumOperationDuration, nil
	}
	duration, err := handler.callTimeout()
	if err != nil {
		return 0, err
	}
	if duration < 5*time.Second || duration > 180*time.Second {
		return 0, errors.New("invalid outbound call timeout")
	}
	return duration, nil
}

func WithOutboundCallTimeout(read func() (time.Duration, error)) Option {
	return func(handler *Handler) error {
		if read == nil {
			return errors.New("outbound call timeout reader is required")
		}
		handler.callTimeout = read
		return nil
	}
}

func WithCallRecorder(recorder CallRecorder) Option {
	return func(handler *Handler) error {
		if recorder == nil {
			return errors.New("call recorder is required")
		}
		handler.calls = recorder
		return nil
	}
}

func WithCardRouteResolver(resolver CardRouteResolver) Option {
	return func(handler *Handler) error {
		if resolver == nil {
			return errors.New("card route resolver is required")
		}
		handler.cardRoutes = resolver
		return nil
	}
}

func WithHostedSMSDispatcher(dispatcher HostedSMSDispatcher) Option {
	return func(handler *Handler) error {
		if dispatcher == nil {
			return errors.New("hosted SMS dispatcher is required")
		}
		handler.hostedSMS = dispatcher
		return nil
	}
}

func (handler *Handler) BindHostedSMSDispatcher(dispatcher HostedSMSDispatcher) error {
	if handler == nil || dispatcher == nil {
		return errors.New("hosted SMS dispatcher is required")
	}
	handler.requestMu.Lock()
	defer handler.requestMu.Unlock()
	if handler.hostedSMS != nil {
		return errors.New("hosted SMS dispatcher is already bound")
	}
	handler.hostedSMS = dispatcher
	return nil
}

func (handler *Handler) hostedSMSDispatcher() HostedSMSDispatcher {
	handler.requestMu.RLock()
	defer handler.requestMu.RUnlock()
	return handler.hostedSMS
}

func (handler *Handler) BindAllowanceDispatchAuthorizer(authorizer AllowanceDispatchAuthorizer) error {
	if handler == nil || authorizer == nil {
		return errors.New("allowance dispatch authorizer is required")
	}
	handler.requestMu.Lock()
	defer handler.requestMu.Unlock()
	if handler.allowance != nil {
		return errors.New("allowance dispatch authorizer is already bound")
	}
	handler.allowance = authorizer
	return nil
}

// BindRuntimeIntentRequester resolves the construction cycle between the
// Provider client and the reconciler. It is deliberately one-shot and must be
// called before the public server starts accepting lifecycle requests.
func (handler *Handler) BindRuntimeIntentRequester(requester RuntimeIntentRequester) error {
	if handler == nil || requester == nil {
		return errors.New("runtime intent requester is required")
	}
	handler.requestMu.Lock()
	defer handler.requestMu.Unlock()
	if handler.requester != nil {
		return errors.New("runtime intent requester is already bound")
	}
	handler.requester = requester
	return nil
}

func (handler *Handler) runtimeIntentRequester() RuntimeIntentRequester {
	handler.requestMu.RLock()
	defer handler.requestMu.RUnlock()
	return handler.requester
}

func (handler *Handler) allowanceDispatchAuthorizer() AllowanceDispatchAuthorizer {
	handler.requestMu.RLock()
	defer handler.requestMu.RUnlock()
	return handler.allowance
}

// Observe returns one current provider-owned snapshot together with the exact
// route fence used for that read. It performs the same generation and line
// identity validation as ServeHTTP.
func (handler *Handler) Observe(ctx context.Context, lineID string) (vowifiipc.Snapshot, mediaauth.ProviderFence, error) {
	var result vowifiipc.Snapshot
	var fence mediaauth.ProviderFence
	err := handler.providers.UseCurrent(ctx, strings.TrimSpace(lineID), func(provider mediaauth.Provider) error {
		fence = provider.Fence()
		client, err := handler.client(provider)
		if err != nil {
			return err
		}
		result, err = client.Status(ctx)
		if err != nil {
			return err
		}
		return validateIdentity(result, lineID, provider.ProviderID, provider.Generation)
	})
	return result, fence, err
}

func (handler *Handler) Status(ctx context.Context, lineID string) (vowifiipc.Snapshot, error) {
	lineID = strings.TrimSpace(lineID)
	if line, catalogErr := handler.catalog.Get(lineID); catalogErr == nil && line.IsAgentHosted() {
		return vowifiipc.Snapshot{}, &vowifiipc.OperationError{
			Kind: vowifiipc.ErrorRejected, Code: "host_only", Layer: "card_route",
			Detail: "agent_hosted line has no Core VoWiFi provider runtime",
		}
	}
	status, fence, err := handler.Observe(ctx, lineID)
	if err != nil {
		return status, err
	}
	line, err := handler.catalog.Get(lineID)
	if err != nil {
		if errors.Is(err, linecatalog.ErrNotFound) {
			return status, &vowifiipc.OperationError{
				Kind: vowifiipc.ErrorNotFound, Code: "line_not_found", Layer: "card_route",
			}
		}
		return status, &vowifiipc.OperationError{
			Kind: vowifiipc.ErrorFailed, Code: "provider_card_binding_unavailable", Layer: "card_route",
		}
	}
	if fence.CardID != line.CardID {
		return status, &vowifiipc.OperationError{
			Kind: vowifiipc.ErrorConflict, Code: "provider_card_mismatch", Layer: "card_route",
			Detail: "the current Provider is bound to a different SIM identity",
		}
	}
	return status, nil
}

// VerifyMessageRoute proves the current Provider generation and the live
// AKA-capable Agent attachment describe the same selected ICCID. It performs
// no paid action and grants no reusable capability.
func (handler *Handler) VerifyMessageRoute(ctx context.Context, lineID, expectedCardID string) error {
	lineID, expectedCardID = strings.TrimSpace(lineID), strings.TrimSpace(expectedCardID)
	line, err := handler.catalog.Get(lineID)
	if err != nil || !line.Enabled || line.CardID != expectedCardID || handler.cardRoutes == nil {
		return &vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "card_route_unavailable", Layer: "card_route"}
	}
	return handler.providers.UseCurrent(ctx, lineID, func(provider mediaauth.Provider) error {
		if provider.CardID != expectedCardID {
			return errPaidCardMismatch
		}
		if _, routeErr := handler.cardRoutes.ResolveCardRoute(expectedCardID); routeErr != nil {
			return &vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "card_route_unavailable", Layer: "card_route"}
		}
		client, clientErr := handler.client(provider)
		if clientErr != nil {
			return clientErr
		}
		status, statusErr := client.Status(ctx)
		if statusErr != nil {
			return statusErr
		}
		if validateIdentity(status, lineID, provider.ProviderID, provider.Generation) != nil {
			return errInvalidResponse
		}
		if !status.Messaging.Available || status.Maintenance.Draining {
			return &vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "messaging_transport_unavailable", Layer: "messaging"}
		}
		return nil
	})
}

func (handler *Handler) Start(ctx context.Context, lineID string, fence mediaauth.ProviderFence, request vowifiipc.LifecycleRequest) (vowifiipc.OperationResult, error) {
	return handler.lifecycle(ctx, lineID, fence, request, true)
}

func (handler *Handler) Stop(ctx context.Context, lineID string, fence mediaauth.ProviderFence, request vowifiipc.LifecycleRequest) (vowifiipc.OperationResult, error) {
	return handler.lifecycle(ctx, lineID, fence, request, false)
}

func (handler *Handler) lifecycle(ctx context.Context, lineID string, fence mediaauth.ProviderFence, request vowifiipc.LifecycleRequest, start bool) (vowifiipc.OperationResult, error) {
	if handler.admit != nil {
		done, err := handler.admit()
		if err != nil {
			return vowifiipc.OperationResult{}, err
		}
		defer done()
	}
	var result vowifiipc.OperationResult
	lineID = strings.TrimSpace(lineID)
	if request.Validate() != nil || fence.LineID != lineID {
		return result, errInvalidRequest
	}
	err := handler.providers.UseExpected(ctx, fence, func(provider mediaauth.Provider) error {
		client, err := handler.client(provider)
		if err != nil {
			return err
		}
		if !start && request.RequireIdle {
			supported, probeErr := client.SupportsRecoveryStop(ctx)
			if probeErr != nil {
				return &vowifiipc.OperationError{
					Kind: vowifiipc.ErrorNotReady, Code: "recovery_stop_capability_unavailable", Layer: "runtime",
				}
			}
			if !supported {
				return &vowifiipc.OperationError{
					Kind: vowifiipc.ErrorNotReady, Code: "recovery_stop_unsupported", Layer: "runtime",
				}
			}
		}
		if start {
			result, err = client.Start(ctx, request)
		} else {
			result, err = client.Stop(ctx, request)
		}
		if err != nil {
			return err
		}
		return validateIdentity(result, lineID, provider.ProviderID, provider.Generation)
	})
	return result, err
}

func NewHandler(providers *mediaauth.ProviderDirectory, catalog PaidActionCatalog, client *http.Client, options ...Option) (*Handler, error) {
	if providers == nil || catalog == nil {
		return nil, errors.New("provider control directory and paid-action catalog are required")
	}
	if client == nil {
		client = &http.Client{Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
		}}
	} else {
		clone := *client
		client = &clone
	}
	handler := &Handler{providers: providers, catalog: catalog, http: client, callOps: make(map[string]string)}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("nil provider control option")
		}
		if err := option(handler); err != nil {
			return nil, err
		}
	}
	return handler, nil
}

func (handler *Handler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	lineID := strings.TrimSpace(request.PathValue("lineID"))
	operation := strings.Trim(request.PathValue("operation"), "/")
	if lineID == "" || operation == "" {
		writeFailure(response, http.StatusBadRequest, vowifiipc.OperationError{Kind: vowifiipc.ErrorInvalid, Code: "invalid_route"})
		return
	}
	if !knownOperation(operation) {
		handler.writeError(response, errUnknownOperation)
		return
	}
	pc := accesscontrol.PrincipalFromRequest(request)
	// Phase 4 split inside wildcard /v1/lines/{lineID}/vowifi/{operation...}:
	// status, runtime/start, runtime/stop, and register are strictly owner-only!
	switch operation {
	case "status", "runtime/start", "runtime/stop", "register":
		if !pc.IsOwner() {
			writeJSON(response, http.StatusForbidden, map[string]string{
				"code":  "owner_required",
				"layer": "authorization",
			})
			return
		}
	}
	prepared, err := prepareOperation(request, operation)
	if err != nil {
		handler.writeError(response, err)
		return
	}
	if request.Method != http.MethodGet && operation != "calls/end" && operation != "calls/incoming/reject" && handler.admit != nil {
		done, err := handler.admit()
		if err != nil {
			writeFailure(response, http.StatusConflict, vowifiipc.OperationError{Kind: vowifiipc.ErrorConflict, Code: "system_update_maintenance"})
			return
		}
		defer done()
	}
	var catalogLine linecatalog.Line
	var hasCatalogLine bool
	if line, catalogErr := handler.catalog.Get(lineID); catalogErr == nil {
		catalogLine = line
		hasCatalogLine = true
	} else if prepared.expectedCardID != "" {
		if errors.Is(catalogErr, linecatalog.ErrNotFound) {
			writeFailure(response, http.StatusNotFound, vowifiipc.OperationError{
				Kind: vowifiipc.ErrorNotFound, Code: "line_not_found", Layer: "card_route",
			})
			return
		}
		writeFailure(response, http.StatusInternalServerError, vowifiipc.OperationError{
			Kind: vowifiipc.ErrorFailed, Code: "paid_action_identity_unavailable", Layer: "card_route",
		})
		return
	}

	// Phase 4: Authorize exact LineGrant, numberpolicy, and usageledger pre-dispatch!
	var activeGrantID string
	var reservedSMSOpID string
	var reservedCallOpID string
	if handler.policy != nil {
		switch operation {
		case "messages/send":
			cardForPolicy := prepared.expectedCardID
			if cardForPolicy == "" && hasCatalogLine {
				cardForPolicy = catalogLine.CardID
			}
			provKind := "core_vowifi"
			hostAgent := ""
			if hasCatalogLine && catalogLine.IsAgentHosted() {
				provKind = catalogLine.ProviderKind
				hostAgent = catalogLine.HostAgentID
			}
			adm, admErr := handler.policy.AdmitPaidDispatch(
				pc, usageledger.KindSMS, lineID, cardForPolicy,
				prepared.messageRequest.OperationID, prepared.messageRequest.Recipient,
				provKind, hostAgent, "", prepared.messageRequest.MessageID, 1,
			)
			if admErr != nil {
				accesscontrol.WritePolicyError(response, admErr)
				return
			}
			activeGrantID = adm.Grant.ID
			reservedSMSOpID = prepared.messageRequest.OperationID
		case "calls/start":
			if prepared.call != nil {
				if actor, status, exists := handler.callStateFor(lineID, prepared.call.callID); exists && isActiveCallStatus(status) {
					if actor != "" && actor != pc.PrincipalID {
						writeCallOwnerMismatch(response, lineID)
						return
					}
					writeCallAlreadyActive(response, lineID)
					return
				}
			}
			cardForPolicy := prepared.expectedCardID
			if cardForPolicy == "" && hasCatalogLine {
				cardForPolicy = catalogLine.CardID
			}
			adm, admErr := handler.policy.AdmitPaidDispatch(
				pc, usageledger.KindCall, lineID, cardForPolicy,
				prepared.call.operationID, prepared.call.peer,
				"core_vowifi", "", "", prepared.call.callID, 1,
			)
			if admErr != nil {
				accesscontrol.WritePolicyError(response, admErr)
				return
			}
			activeGrantID = adm.Grant.ID
			reservedCallOpID = prepared.call.operationID
		case "calls/incoming/answer":
			grant, grantErr := handler.policy.AuthorizeLineCapability(pc, lineID, accesscontrol.CapAnswerIncoming)
			if grantErr != nil {
				accesscontrol.WritePolicyError(response, grantErr)
				return
			}
			if prepared.call != nil {
				if actor, status, exists := handler.callStateFor(lineID, prepared.call.callID); exists && isActiveCallStatus(status) {
					if actor != "" && actor != pc.PrincipalID {
						writeCallOwnerMismatch(response, lineID)
						return
					}
					if status == "answered" {
						writeCallAlreadyActive(response, lineID)
						return
					}
				}
			}
			activeGrantID = grant.ID
		case "calls/incoming/reject":
			grant, grantErr := handler.policy.AuthorizeLineCapability(pc, lineID, accesscontrol.CapAnswerIncoming)
			if grantErr != nil {
				accesscontrol.WritePolicyError(response, grantErr)
				return
			}
			if prepared.call != nil {
				if actor, status, exists := handler.callStateFor(lineID, prepared.call.callID); exists && isActiveCallStatus(status) {
					if actor != "" && actor != pc.PrincipalID {
						writeCallOwnerMismatch(response, lineID)
						return
					}
					if status == "answered" {
						writeCallAlreadyActive(response, lineID)
						return
					}
				}
			}
			activeGrantID = grant.ID
		case "calls/end", "calls/dtmf":
			if !pc.IsOwner() {
				_, dialErr := handler.policy.AuthorizeLineCapability(pc, lineID, accesscontrol.CapDialOutbound)
				_, ansErr := handler.policy.AuthorizeLineCapability(pc, lineID, accesscontrol.CapAnswerIncoming)
				if dialErr != nil && ansErr != nil {
					accesscontrol.WritePolicyError(response, dialErr)
					return
				}
				callID := ""
				if prepared.call != nil {
					callID = strings.TrimSpace(prepared.call.callID)
				}
				actor := handler.callActorFor(lineID, callID)
				if actor == "" || actor != pc.PrincipalID {
					writeCallOwnerMismatch(response, lineID)
					return
				}
			}
		}
	}

	if hasCatalogLine && catalogLine.IsAgentHosted() {
		switch operation {
		case "messages/send":
			if catalogLine.CardID != prepared.expectedCardID {
				handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "paid_action_card_mismatch")
				writeFailure(response, http.StatusConflict, vowifiipc.OperationError{
					Kind: vowifiipc.ErrorConflict, Code: "paid_action_card_mismatch", Layer: "card_route",
					Detail: "the selected SIM identity changed before the carrier action",
				})
				return
			}
			if !catalogLine.Enabled {
				handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "line_disabled")
				writeFailure(response, http.StatusPreconditionFailed, vowifiipc.OperationError{
					Kind: vowifiipc.ErrorNotReady, Code: "line_disabled", Layer: "intent",
				})
				return
			}
			if prepared.allowanceQueryID != "" {
				authorizer := handler.allowanceDispatchAuthorizer()
				if authorizer == nil || prepared.messageRequest == nil {
					handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "allowance_query_unavailable")
					writeFailure(response, http.StatusPreconditionFailed, vowifiipc.OperationError{
						Kind: vowifiipc.ErrorNotReady, Code: "allowance_query_unavailable", Layer: "messaging",
					})
					return
				}
				message := prepared.messageRequest
				if err := authorizer.AuthorizeDispatch(prepared.allowanceQueryID, "vowifi", lineID, prepared.expectedCardID,
					message.OperationID, message.MessageID, message.Recipient, message.Body); err != nil {
					handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "allowance_query_changed")
					writeFailure(response, http.StatusConflict, vowifiipc.OperationError{
						Kind: vowifiipc.ErrorConflict, Code: "allowance_query_changed", Layer: "messaging",
					})
					return
				}
			}
			dispatcher := handler.hostedSMSDispatcher()
			if dispatcher == nil {
				handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "host_offline")
				writeFailure(response, http.StatusServiceUnavailable, vowifiipc.OperationError{
					Kind: vowifiipc.ErrorNotReady, Code: "host_offline", Layer: "messaging",
				})
				return
			}
			operationContext, cancel := context.WithTimeout(request.Context(), maximumOperationDuration)
			defer cancel()
			callerPrincipalID := pc.PrincipalID
			if callerPrincipalID == "" {
				callerPrincipalID = catalogLine.OwnerPrincipalID
			}
			hostedResp := dispatcher.DispatchHostedSMS(operationContext, HostedSMSRequest{
				LineID:                    lineID,
				CardID:                    catalogLine.CardID,
				OperationID:               prepared.messageRequest.OperationID,
				MessageID:                 prepared.messageRequest.MessageID,
				Recipient:                 prepared.messageRequest.Recipient,
				Body:                      prepared.messageRequest.Body,
				PrincipalID:               callerPrincipalID,
				GrantID:                   activeGrantID,
				AllowanceQueryID:          prepared.allowanceQueryID,
				ExpectedExecutionRevision: prepared.expectedExecutionRevision,
			})
			status := hostedResp.StatusCode
			if status == 0 {
				status = http.StatusOK
			}
			handler.settleHostedSMSLedger(reservedSMSOpID, prepared.messageRequest.MessageID, status, hostedResp.Body)
			writeJSON(response, status, hostedResp.Body)
			return
		case "status", "runtime/start", "runtime/stop", "register":
			writeJSON(response, http.StatusForbidden, map[string]string{"code": "host_only"})
			return
		default:
			writeFailure(response, http.StatusServiceUnavailable, vowifiipc.OperationError{
				Kind: vowifiipc.ErrorNotReady, Code: "hosted_voice_not_enabled", Layer: "voice",
			})
			return
		}
	}
	if prepared.expectedCardID != "" {
		if catalogLine.CardID != prepared.expectedCardID {
			handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "paid_action_card_mismatch")
			handler.settleCallLedger(reservedCallOpID, "", usageledger.StateRejected, "paid_action_card_mismatch", nil, nil)
			writeFailure(response, http.StatusConflict, vowifiipc.OperationError{
				Kind: vowifiipc.ErrorConflict, Code: "paid_action_card_mismatch", Layer: "card_route",
				Detail: "the selected SIM identity changed before the carrier action",
			})
			return
		}
		if !catalogLine.Enabled {
			handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "line_disabled")
			handler.settleCallLedger(reservedCallOpID, "", usageledger.StateRejected, "line_disabled", nil, nil)
			writeFailure(response, http.StatusPreconditionFailed, vowifiipc.OperationError{
				Kind: vowifiipc.ErrorNotReady, Code: "line_disabled", Layer: "intent",
			})
			return
		}
	}
	if prepared.allowanceQueryID != "" {
		authorizer := handler.allowanceDispatchAuthorizer()
		if authorizer == nil || prepared.messageRequest == nil {
			handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "allowance_query_unavailable")
			writeFailure(response, http.StatusPreconditionFailed, vowifiipc.OperationError{
				Kind: vowifiipc.ErrorNotReady, Code: "allowance_query_unavailable", Layer: "messaging",
			})
			return
		}
		message := prepared.messageRequest
		if err := authorizer.AuthorizeDispatch(prepared.allowanceQueryID, "vowifi", lineID, prepared.expectedCardID,
			message.OperationID, message.MessageID, message.Recipient, message.Body); err != nil {
			handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, "allowance_query_changed")
			writeFailure(response, http.StatusConflict, vowifiipc.OperationError{
				Kind: vowifiipc.ErrorConflict, Code: "allowance_query_changed", Layer: "messaging",
			})
			return
		}
	}
	duration, timeoutErr := handler.operationDuration(prepared)
	if timeoutErr != nil {
		writeFailure(response, http.StatusServiceUnavailable, vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "call_timeout_configuration_unavailable"})
		return
	}
	operationContext, cancel := context.WithTimeout(request.Context(), duration)
	defer cancel()
	if prepared.status {
		result, statusErr := handler.Status(operationContext, lineID)
		if statusErr != nil {
			handler.writeError(response, statusErr)
			return
		}
		writeJSON(response, http.StatusOK, result)
		return
	}
	if prepared.runtime != nil {
		requester := handler.runtimeIntentRequester()
		if requester == nil {
			handler.writeError(response, errRuntimeCoordinatorUnavailable)
			return
		}
		result, requestErr := requester.RequestIntent(operationContext, lineID,
			prepared.runtime.enabled, prepared.runtime.operationID, prepared.runtime.expectedCard...)
		if requestErr != nil {
			handler.writeError(response, requestErr)
			return
		}
		writeJSON(response, http.StatusOK, result)
		return
	}
	if prepared.call != nil && prepared.call.action == "start" {
		now := time.Now().UTC()
		if handler.calls != nil {
			_ = handler.calls.Start(lineID, "vowifi", prepared.call.callID,
				prepared.call.direction, prepared.call.peer, now)
		}
		if pc.PrincipalID != "" && prepared.call.callID != "" {
			handler.recordCallActor(lineID, prepared.call.callID, pc.PrincipalID, activeGrantID, now)
		}
	}
	if reservedCallOpID != "" && prepared.call != nil && prepared.call.callID != "" {
		handler.callOpsMu.Lock()
		key := lineID + "\x00" + prepared.call.callID
		if handler.callOps[key] == "" {
			handler.callOps[key] = reservedCallOpID
		}
		handler.callOpsMu.Unlock()
	}

	var result any
	err = handler.providers.UseCurrent(operationContext, lineID, func(provider mediaauth.Provider) error {
		if prepared.expectedCardID != "" && provider.CardID != prepared.expectedCardID {
			return errPaidCardMismatch
		}
		if prepared.message {
			if handler.cardRoutes == nil {
				return &vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "card_route_unavailable", Layer: "card_route"}
			}
			if _, routeErr := handler.cardRoutes.ResolveCardRoute(prepared.expectedCardID); routeErr != nil {
				return &vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "card_route_unavailable", Layer: "card_route"}
			}
		}
		client, err := handler.client(provider)
		if err != nil {
			return err
		}
		result, err = prepared.invoke(operationContext, client)
		if err != nil {
			return err
		}
		return validateIdentity(result, lineID, provider.ProviderID, provider.Generation)
	})
	if err != nil {
		now := time.Now().UTC()
		if prepared.call != nil && prepared.call.action == "start" {
			existingActor := handler.callActorFor(lineID, prepared.call.callID)
			if existingActor == "" || existingActor == pc.PrincipalID {
				if handler.calls != nil {
					_ = handler.calls.Finish(lineID, "vowifi", prepared.call.callID, "failed", now)
				}
				handler.clearCallTracking(lineID, prepared.call.callID)
			}
		}
		if reservedSMSOpID != "" {
			if isPreDispatchFailure(err) {
				handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateRejected, err.Error())
			} else {
				handler.settleSMSLedger(reservedSMSOpID, "", 0, usageledger.StateUncertain, err.Error())
			}
		}
		if reservedCallOpID != "" {
			if isPreDispatchFailure(err) {
				handler.settleCallLedger(reservedCallOpID, "", usageledger.StateRejected, err.Error(), nil, &now)
			} else {
				handler.settleCallLedger(reservedCallOpID, "", usageledger.StateUncertain, err.Error(), nil, nil)
			}
		}
		handler.writeError(response, err)
		return
	}
	now := time.Now().UTC()
	if reservedSMSOpID != "" {
		msgID := ""
		if prepared.messageRequest != nil {
			msgID = prepared.messageRequest.MessageID
		}
		handler.settleSMSLedger(reservedSMSOpID, msgID, 1, usageledger.StateCompleted, "")
	}
	if prepared.call != nil {
		switch prepared.call.action {
		case "start":
			if handler.calls != nil {
				_ = handler.calls.Active(lineID, "vowifi", prepared.call.callID, now)
			}
			if reservedCallOpID != "" && handler.policy != nil && handler.policy.Ledger != nil {
				_ = handler.policy.Ledger.MarkActive(reservedCallOpID, prepared.call.callID, "core_wss", now)
			}
		case "answer":
			if handler.calls != nil {
				_ = handler.calls.Start(lineID, "vowifi", prepared.call.callID, "in", "", now)
				_ = handler.calls.Active(lineID, "vowifi", prepared.call.callID, now)
			}
			if pc.PrincipalID != "" && prepared.call.callID != "" {
				handler.recordCallActor(lineID, prepared.call.callID, pc.PrincipalID, activeGrantID, now)
			}
		case "end":
			if handler.calls != nil {
				_ = handler.calls.Finish(lineID, "vowifi", prepared.call.callID, "ended", now)
			}
			opID := handler.clearCallTracking(lineID, prepared.call.callID)
			if opID != "" {
				handler.settleCallLedger(opID, prepared.call.callID, usageledger.StateCompleted, "", nil, &now)
			} else if handler.policy != nil && handler.policy.Ledger != nil {
				_, _ = handler.policy.Ledger.SettleCallByCarrierID(lineID, prepared.call.callID, usageledger.StateCompleted, "", nil, &now, now)
			}
		case "reject":
			if handler.calls != nil {
				_ = handler.calls.Start(lineID, "vowifi", prepared.call.callID, "in", prepared.call.peer, now)
				_ = handler.calls.Finish(lineID, "vowifi", prepared.call.callID, "rejected", now)
			}
		}
	}
	writeJSON(response, http.StatusOK, result)
}

func (handler *Handler) recordCallActor(lineID, callID, principalID, grantID string, at time.Time) {
	if strings.TrimSpace(lineID) == "" || strings.TrimSpace(callID) == "" || strings.TrimSpace(principalID) == "" {
		return
	}
	handler.callOpsMu.Lock()
	if handler.callActors == nil {
		handler.callActors = make(map[string]string)
	}
	key := lineID + "\x00" + callID
	if existing := handler.callActors[key]; existing == "" || existing == principalID {
		handler.callActors[key] = principalID
	}
	handler.callOpsMu.Unlock()
	if actorSetter, ok := handler.calls.(interface {
		SetActor(lineID, transport, callID, actorPrincipalID, grantID string, at time.Time) error
	}); ok {
		_ = actorSetter.SetActor(lineID, "vowifi", callID, principalID, grantID, at)
	}
}

func isActiveCallStatus(status string) bool {
	return status == "dialing" || status == "ringing" || status == "answered"
}

func writeCallOwnerMismatch(response http.ResponseWriter, lineID string) {
	writeJSON(response, http.StatusForbidden, map[string]any{
		"code":           "call_owner_mismatch",
		"layer":          "authorization",
		"line_id":        lineID,
		"dispatch_state": "not_dispatched",
		"dispatched":     false,
		"retryable":      false,
	})
}

func writeCallAlreadyActive(response http.ResponseWriter, lineID string) {
	writeJSON(response, http.StatusConflict, map[string]any{
		"code":           "call_already_active",
		"layer":          "voice",
		"line_id":        lineID,
		"dispatch_state": "not_dispatched",
		"dispatched":     false,
		"retryable":      false,
	})
}

func (handler *Handler) callStateFor(lineID, callID string) (actor, status string, exists bool) {
	lineID = strings.TrimSpace(lineID)
	callID = strings.TrimSpace(callID)
	if lineID == "" || callID == "" {
		return "", "", false
	}
	if lookup, ok := handler.calls.(interface {
		ActorForCall(lineID, transport, callID string) (string, string, bool)
	}); ok {
		if a, st, found := lookup.ActorForCall(lineID, "vowifi", callID); found {
			actor, status, exists = a, st, true
		}
	}
	if actor == "" {
		handler.callOpsMu.Lock()
		a := handler.callActors[lineID+"\x00"+callID]
		handler.callOpsMu.Unlock()
		if a != "" {
			actor = a
			if !exists {
				status = "dialing"
				exists = true
			}
		}
	}
	return actor, status, exists
}

func (handler *Handler) callActorFor(lineID, callID string) string {
	actor, _, _ := handler.callStateFor(lineID, callID)
	return actor
}

func (handler *Handler) clearCallTracking(lineID, callID string) string {
	key := strings.TrimSpace(lineID) + "\x00" + strings.TrimSpace(callID)
	handler.callOpsMu.Lock()
	opID := handler.callOps[key]
	delete(handler.callOps, key)
	delete(handler.callActors, key)
	handler.callOpsMu.Unlock()
	return opID
}

func isPreDispatchFailure(err error) bool {
	if errors.Is(err, mediaauth.ErrProviderUnavailable) || errors.Is(err, errPaidCardMismatch) {
		return true
	}
	var opErr *vowifiipc.OperationError
	if errors.As(err, &opErr) && (opErr.Kind == vowifiipc.ErrorNotReady || opErr.Kind == vowifiipc.ErrorInvalid || opErr.Kind == vowifiipc.ErrorConflict) {
		return true
	}
	return false
}

func (handler *Handler) settleSMSLedger(opID, carrierID string, parts int, state, reason string) {
	if handler == nil || handler.policy == nil || handler.policy.Ledger == nil || opID == "" {
		return
	}
	_ = handler.policy.Ledger.SettleSMS(opID, carrierID, parts, state, reason, time.Now().UTC())
}

func (handler *Handler) settleHostedSMSLedger(opID, msgID string, status int, body any) {
	if handler == nil || handler.policy == nil || handler.policy.Ledger == nil || opID == "" {
		return
	}
	parts := 0
	state := usageledger.StateCompleted
	reason := ""
	if m, ok := body.(map[string]any); ok {
		if ps, ok := m["parts_submitted"].(int); ok {
			parts = ps
		}
		if code, ok := m["code"].(string); ok {
			reason = code
		}
		if st, ok := m["state"].(string); ok {
			switch st {
			case "submitted":
				state = usageledger.StateCompleted
				if parts <= 0 {
					parts = 1
				}
			case "rejected":
				state = usageledger.StateRejected
				parts = 0
			default:
				state = usageledger.StateUncertain
			}
		} else if status >= 400 {
			state = usageledger.StateRejected
		}
	} else if status >= 400 {
		state = usageledger.StateRejected
	}
	_ = handler.policy.Ledger.SettleSMS(opID, msgID, parts, state, reason, time.Now().UTC())
}

func (handler *Handler) settleCallLedger(opID, carrierID, state, reason string, answeredAt, endedAt *time.Time) {
	if handler == nil || handler.policy == nil || handler.policy.Ledger == nil || opID == "" {
		return
	}
	_ = handler.policy.Ledger.SettleCall(opID, carrierID, "core_wss", state, reason, answeredAt, endedAt, time.Now().UTC())
}

type invocation func(context.Context, *vowifiipc.Client) (any, error)

type preparedOperation struct {
	invoke                    invocation
	expectedCardID            string
	expectedExecutionRevision uint64
	message                   bool
	allowanceQueryID          string
	messageRequest            *vowifiipc.SendMessageRequest
	call                      *callMutation
	runtime                   *runtimeMutation
	status                    bool
}

type callMutation struct {
	action, callID, direction, peer, operationID string
}

type runtimeMutation struct {
	operationID  string
	enabled      bool
	expectedCard []string
}

func prepareOperation(request *http.Request, operation string) (preparedOperation, error) {
	if request.URL.RawQuery != "" {
		return preparedOperation{}, errInvalidRequest
	}
	switch operation {
	case "status":
		if request.Method != http.MethodGet {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{status: true}, nil
	case "runtime/start", "runtime/stop":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input struct {
			vowifiipc.LifecycleRequest
			ExpectedCardID string `json:"expected_card_id,omitempty"`
		}
		if err := decodeRequest(request, &input); err != nil || input.Validate() != nil || input.RequireIdle {
			return preparedOperation{}, errInvalidRequest
		}
		var expected []string
		if input.ExpectedCardID != "" && !validCardID(input.ExpectedCardID) {
			return preparedOperation{}, errInvalidRequest
		}
		if input.ExpectedCardID != "" {
			expected = []string{input.ExpectedCardID}
		}
		// Not the paid-action guard: stop intent must remain writable while
		// offline or globally disabled. The store verifies the card atomically.
		return preparedOperation{runtime: &runtimeMutation{operationID: input.OperationID,
			enabled: operation == "runtime/start", expectedCard: expected}}, nil
	case "register":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input struct {
			OperationID    string `json:"operation_id"`
			ExpectedCardID string `json:"expected_card_id"`
		}
		if err := decodeRequest(request, &input); err != nil || !validCardID(input.ExpectedCardID) {
			return preparedOperation{}, errInvalidRequest
		}
		providerRequest := vowifiipc.RegisterRequest{OperationID: input.OperationID}
		if providerRequest.Validate() != nil {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{expectedCardID: strings.TrimSpace(input.ExpectedCardID),
			invoke: func(ctx context.Context, client *vowifiipc.Client) (any, error) {
				supported, err := client.SupportsManualRegister(ctx)
				if err != nil || !supported {
					return nil, &vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady,
						Code: "manual_register_unsupported", Layer: "ims"}
				}
				return client.Register(ctx, providerRequest)
			}}, nil
	case "calls/start":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input struct {
			OperationID    string `json:"operation_id"`
			CallID         string `json:"call_id"`
			MediaSessionID string `json:"media_session_id,omitempty"`
			Callee         string `json:"callee"`
			MediaBufferMS  int    `json:"media_buffer_ms"`
			ExpectedCardID string `json:"expected_card_id"`
		}
		if err := decodeRequest(request, &input); err != nil || !validCardID(input.ExpectedCardID) {
			return preparedOperation{}, errInvalidRequest
		}
		providerRequest := vowifiipc.StartCallRequest{
			OperationID: input.OperationID, CallID: input.CallID, MediaSessionID: input.MediaSessionID,
			Callee: input.Callee, MediaBufferMS: input.MediaBufferMS,
		}
		if providerRequest.Validate() != nil {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{
			expectedCardID: strings.TrimSpace(input.ExpectedCardID),
			call:           &callMutation{action: "start", callID: input.CallID, direction: "out", peer: input.Callee, operationID: input.OperationID},
			invoke: func(ctx context.Context, client *vowifiipc.Client) (any, error) {
				return client.StartCall(ctx, providerRequest)
			},
		}, nil
	case "calls/end":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input vowifiipc.EndCallRequest
		if err := decodeRequest(request, &input); err != nil || input.Validate() != nil {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{call: &callMutation{action: "end", callID: input.CallID}, invoke: func(ctx context.Context, client *vowifiipc.Client) (any, error) { return client.EndCall(ctx, input) }}, nil
	case "calls/dtmf":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input vowifiipc.SendDTMFRequest
		if err := decodeRequest(request, &input); err != nil || input.Validate() != nil {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{call: &callMutation{action: "dtmf", callID: input.CallID}, invoke: func(ctx context.Context, client *vowifiipc.Client) (any, error) {
			return client.SendDTMF(ctx, input)
		}}, nil
	case "calls/incoming/answer":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input vowifiipc.AnswerIncomingCallRequest
		if err := decodeRequest(request, &input); err != nil || input.Validate() != nil {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{call: &callMutation{action: "answer", callID: input.CallID, direction: "in"}, invoke: func(ctx context.Context, client *vowifiipc.Client) (any, error) {
			return client.AnswerIncomingCall(ctx, input)
		}}, nil
	case "calls/incoming/reject":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input vowifiipc.RejectIncomingCallRequest
		if err := decodeRequest(request, &input); err != nil || input.Validate() != nil {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{call: &callMutation{action: "reject", callID: input.CallID, direction: "in"}, invoke: func(ctx context.Context, client *vowifiipc.Client) (any, error) {
			return client.RejectIncomingCall(ctx, input)
		}}, nil
	case "messages/send":
		if request.Method != http.MethodPost {
			return preparedOperation{}, errInvalidRequest
		}
		var input struct {
			OperationID               string `json:"operation_id"`
			MessageID                 string `json:"message_id"`
			Recipient                 string `json:"recipient"`
			Body                      string `json:"body"`
			ExpectedCardID            string `json:"expected_card_id"`
			AllowanceQueryID          string `json:"allowance_query_id,omitempty"`
			ExpectedExecutionRevision uint64 `json:"expected_execution_revision,omitempty"`
		}
		if err := decodeRequest(request, &input); err != nil {
			return preparedOperation{}, errInvalidRequest
		}
		providerRequest := vowifiipc.SendMessageRequest{
			OperationID: input.OperationID, MessageID: input.MessageID, Recipient: input.Recipient, Body: input.Body,
		}
		if providerRequest.Validate() != nil || !validCardID(input.ExpectedCardID) {
			return preparedOperation{}, errInvalidRequest
		}
		return preparedOperation{expectedCardID: strings.TrimSpace(input.ExpectedCardID),
			expectedExecutionRevision: input.ExpectedExecutionRevision, message: true,
			allowanceQueryID: strings.TrimSpace(input.AllowanceQueryID), messageRequest: &providerRequest,
			invoke: func(ctx context.Context, client *vowifiipc.Client) (any, error) {
				return client.SendMessage(ctx, providerRequest)
			}}, nil
	default:
		return preparedOperation{}, errUnknownOperation
	}
}

func validCardID(value string) bool {
	return httpx.ValidCardID(value, 4, 32)
}

func knownOperation(operation string) bool {
	switch operation {
	case "status", "runtime/start", "runtime/stop", "register", "calls/start", "calls/end", "calls/dtmf", "calls/incoming/answer", "calls/incoming/reject", "messages/send":
		return true
	default:
		return false
	}
}

var (
	errInvalidRequest                = errors.New("invalid public provider request")
	errUnknownOperation              = errors.New("unknown provider operation")
	errInvalidResponse               = errors.New("provider returned mismatched runtime identity")
	errPaidCardMismatch              = errors.New("selected SIM identity does not match the current provider")
	errRuntimeCoordinatorUnavailable = errors.New("runtime intent coordinator is unavailable")
)

func (handler *Handler) client(provider mediaauth.Provider) (*vowifiipc.Client, error) {
	parsed, err := url.Parse(provider.BaseURL)
	if err != nil || parsed.Scheme != "ws" {
		return nil, errInvalidResponse
	}
	parsed.Scheme = "http"
	return vowifiipc.NewClient(parsed.String(), provider.Token, handler.http)
}

func validateIdentity(result any, lineID, providerID, generation string) error {
	var status vowifiipc.Snapshot
	switch value := result.(type) {
	case vowifiipc.Snapshot:
		status = value
	case vowifiipc.OperationResult:
		status = value.Status
	case vowifiipc.CallResult:
		status = value.Status
	case vowifiipc.MessageResult:
		status = value.Status
	default:
		return errInvalidResponse
	}
	if status.LineID != lineID || status.ProviderID != providerID || status.ProcessGeneration != generation {
		return errInvalidResponse
	}
	return nil
}

func decodeRequest(request *http.Request, target any) error {
	if httpx.DecodeStrictJSONContentType(nil, request, maximumRequestBytes, target) != nil {
		return errInvalidRequest
	}
	return nil
}

func (handler *Handler) writeError(response http.ResponseWriter, err error) {
	var providerFailure *vowifiipc.ResponseError
	var operationFailure *vowifiipc.OperationError
	switch {
	case errors.Is(err, errUnknownOperation):
		writeFailure(response, http.StatusNotFound, vowifiipc.OperationError{Kind: vowifiipc.ErrorNotFound, Code: "operation_not_found"})
	case errors.Is(err, errInvalidRequest):
		writeFailure(response, http.StatusBadRequest, vowifiipc.OperationError{Kind: vowifiipc.ErrorInvalid, Code: "invalid_request"})
	case errors.Is(err, errPaidCardMismatch):
		writeFailure(response, http.StatusConflict, vowifiipc.OperationError{
			Kind: vowifiipc.ErrorConflict, Code: "paid_action_card_mismatch", Layer: "card_route",
			Detail: "the selected SIM identity does not match the current Provider binding",
		})
	case errors.Is(err, mediaauth.ErrProviderUnavailable):
		writeFailure(response, http.StatusPreconditionFailed, vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "provider_unavailable", Layer: "runtime"})
	case errors.Is(err, mediaauth.ErrProviderFenceConflict):
		writeFailure(response, http.StatusConflict, vowifiipc.OperationError{Kind: vowifiipc.ErrorConflict, Code: "provider_route_changed", Layer: "runtime"})
	case errors.Is(err, errRuntimeCoordinatorUnavailable):
		writeFailure(response, http.StatusServiceUnavailable, vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "runtime_coordinator_unavailable", Layer: "intent"})
	case errors.As(err, &providerFailure):
		writeFailure(response, providerFailure.Status, providerFailure.Failure)
	case errors.As(err, &operationFailure):
		writeFailure(response, statusForOperationFailure(operationFailure.Kind), *operationFailure)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeFailure(response, http.StatusGatewayTimeout, vowifiipc.OperationError{Kind: vowifiipc.ErrorFailed, Code: "operation_timeout"})
	case errors.Is(err, errInvalidResponse):
		writeFailure(response, http.StatusBadGateway, vowifiipc.OperationError{Kind: vowifiipc.ErrorFailed, Code: "invalid_provider_response"})
	default:
		writeFailure(response, http.StatusBadGateway, vowifiipc.OperationError{Kind: vowifiipc.ErrorFailed, Code: "provider_transport_failed"})
	}
}

func statusForOperationFailure(kind vowifiipc.ErrorKind) int {
	switch kind {
	case vowifiipc.ErrorInvalid:
		return http.StatusBadRequest
	case vowifiipc.ErrorConflict, vowifiipc.ErrorRejected:
		return http.StatusConflict
	case vowifiipc.ErrorNotReady:
		return http.StatusPreconditionFailed
	case vowifiipc.ErrorNotFound:
		return http.StatusNotFound
	default:
		return http.StatusBadGateway
	}
}

func writeFailure(response http.ResponseWriter, status int, failure vowifiipc.OperationError) {
	writeJSON(response, status, failure)
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	httpx.WriteJSON(response, status, value)
}
