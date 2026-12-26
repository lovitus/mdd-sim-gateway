package mediaauth

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/accesscontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

const maximumLeaseRequestBytes = 4096

type BrowserMutationAuthorizer interface {
	AuthorizeBrowserMutation(*http.Request) (string, error)
}

type BrowserPrincipalMutationAuthorizer interface {
	AuthorizeBrowserMutationPrincipal(*http.Request) (adminauth.PrincipalContext, error)
}

// CallActorLookup resolves the durable actor_principal_id and status for one
// exact (lineID, callID) Core VoWiFi call so members cannot attach media to
// another principal's active call.
type CallActorLookup func(lineID, callID string) (actorPrincipalID, status string, exists bool)

type LeaseHandler struct {
	router          *Router
	providers       *ProviderDirectory
	auth            BrowserMutationAuthorizer
	ttl             time.Duration
	policy          *accesscontrol.PolicyGate
	callActorLookup CallActorLookup
}

func NewLeaseHandler(router *Router, providers *ProviderDirectory, auth BrowserMutationAuthorizer, ttl time.Duration) (*LeaseHandler, error) {
	if router == nil || providers == nil || auth == nil || ttl < 10*time.Second || ttl > 24*time.Hour {
		return nil, errors.New("invalid browser media lease handler configuration")
	}
	return &LeaseHandler{router: router, providers: providers, auth: auth, ttl: ttl}, nil
}

// SetPolicyGate binds durable line-grant enforcement for member media leases.
func (handler *LeaseHandler) SetPolicyGate(gate *accesscontrol.PolicyGate) {
	if handler == nil {
		return
	}
	handler.policy = gate
}

// SetCallActorLookup binds durable call-ownership verification so members
// cannot issue media leases against another principal's active call_id.
func (handler *LeaseHandler) SetCallActorLookup(fn CallActorLookup) {
	if handler == nil {
		return
	}
	handler.callActorLookup = fn
}

func (handler *LeaseHandler) authorizePrincipal(request *http.Request) (string, adminauth.PrincipalContext, error) {
	if pa, ok := handler.auth.(BrowserPrincipalMutationAuthorizer); ok {
		pc, err := pa.AuthorizeBrowserMutationPrincipal(request)
		if err != nil {
			return "", adminauth.PrincipalContext{}, err
		}
		return pc.Subject, pc, nil
	}
	subject, err := handler.auth.AuthorizeBrowserMutation(request)
	if err != nil {
		return "", adminauth.PrincipalContext{}, err
	}
	pc := accesscontrol.PrincipalFromRequest(request)
	pc.Subject = subject
	return subject, pc, nil
}

func (handler *LeaseHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if request.URL.Path != "/v1/media/leases" || request.URL.RawQuery != "" {
		http.NotFound(response, request)
		return
	}
	subject, pc, err := handler.authorizePrincipal(request)
	if err != nil {
		writeLeaseJSON(response, http.StatusForbidden, map[string]string{"code": "browser_authorization_failed"})
		return
	}
	switch request.Method {
	case http.MethodPost:
		handler.issue(response, request, subject, pc)
	case http.MethodDelete:
		handler.revoke(response, request, subject, pc)
	default:
		writeLeaseJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
	}
}

func (handler *LeaseHandler) issue(response http.ResponseWriter, request *http.Request, subject string, pc adminauth.PrincipalContext) {
	var input struct {
		LineID string `json:"line_id"`
		CallID string `json:"call_id"`
	}
	if decodeLeaseRequest(request.Body, &input) != nil || !validID(strings.TrimSpace(input.LineID)) || !validID(strings.TrimSpace(input.CallID)) {
		writeLeaseJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_media_lease"})
		return
	}
	if handler.policy != nil && !pc.IsOwner() {
		_, dialErr := handler.policy.AuthorizeLineCapability(pc, input.LineID, accesscontrol.CapDialOutbound)
		_, ansErr := handler.policy.AuthorizeLineCapability(pc, input.LineID, accesscontrol.CapAnswerIncoming)
		if dialErr != nil && ansErr != nil {
			accesscontrol.WritePolicyError(response, dialErr)
			return
		}
		if ownerPID, active := handler.router.CallOwnerPrincipal(input.LineID, input.CallID); active && ownerPID != pc.PrincipalID {
			writeLeaseJSON(response, http.StatusForbidden, map[string]any{
				"code":           "call_owner_mismatch",
				"layer":          "authorization",
				"line_id":        input.LineID,
				"dispatch_state": "not_dispatched",
				"dispatched":     false,
				"retryable":      false,
			})
			return
		}
		if handler.callActorLookup != nil {
			if actor, status, exists := handler.callActorLookup(input.LineID, input.CallID); exists {
				ringingAnswerAllowed := actor == "" && status == "ringing" && ansErr == nil
				if actor != pc.PrincipalID && !ringingAnswerAllowed {
					writeLeaseJSON(response, http.StatusForbidden, map[string]any{
						"code":           "call_owner_mismatch",
						"layer":          "authorization",
						"line_id":        input.LineID,
						"dispatch_state": "not_dispatched",
						"dispatched":     false,
						"retryable":      false,
					})
					return
				}
			}
		}
	}
	generation, found := handler.providers.CurrentGeneration(input.LineID)
	if !found {
		writeLeaseJSON(response, http.StatusConflict, map[string]string{"code": "media_provider_unavailable"})
		return
	}
	lease, err := handler.router.Issue(LeaseRequest{
		Subject: subject, PrincipalID: pc.PrincipalID, LineID: input.LineID, CallID: input.CallID,
		ProviderGeneration: generation, ExpiresAt: time.Now().UTC().Add(handler.ttl),
	})
	if err != nil {
		writeLeaseJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "media_lease_unavailable"})
		return
	}
	writeLeaseJSON(response, http.StatusCreated, map[string]any{
		"session_id": lease.SessionID,
		"ws_path":    "/api/browser-media/" + lease.SessionID + "/ws",
		"expires_at": lease.ExpiresAt,
	})
}

func (handler *LeaseHandler) revoke(response http.ResponseWriter, request *http.Request, subject string, pc adminauth.PrincipalContext) {
	var input struct {
		SessionID string `json:"session_id"`
	}
	if decodeLeaseRequest(request.Body, &input) != nil || !validID(strings.TrimSpace(input.SessionID)) {
		writeLeaseJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_media_lease"})
		return
	}
	_, authorized := handler.router.RevokeIfAuthorized(input.SessionID, subject, pc.PrincipalID, pc.IsOwner())
	if !authorized {
		writeLeaseJSON(response, http.StatusForbidden, map[string]string{
			"code":  "media_lease_forbidden",
			"layer": "authorization",
		})
		return
	}
	response.WriteHeader(http.StatusNoContent)
}

func decodeLeaseRequest(body io.Reader, target any) error {
	return httpx.DecodeStrictJSON(nil, &http.Request{Body: io.NopCloser(body)}, maximumLeaseRequestBytes, target)
}

func writeLeaseJSON(response http.ResponseWriter, status int, value any) {
	httpx.WriteJSON(response, status, value)
}
