package adminauth

import (
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

type Handler struct {
	manager         *Manager
	invalidate      func(string)
	admitEnrollment func(string) (func(), bool)
}

type HandlerOption func(*Handler) error

func WithAgentEnrollmentAdmission(admit func(string) (func(), bool)) HandlerOption {
	return func(handler *Handler) error {
		if admit == nil {
			return errors.New("known Agent identity lookup is required")
		}
		handler.admitEnrollment = admit
		return nil
	}
}

func WithAgentCredentialInvalidator(invalidate func(string)) HandlerOption {
	return func(handler *Handler) error {
		if invalidate == nil {
			return errors.New("Agent credential invalidator is required")
		}
		handler.invalidate = invalidate
		return nil
	}
}

func NewHandler(manager *Manager, options ...HandlerOption) (*Handler, error) {
	if manager == nil {
		return nil, errors.New("administrator auth manager is required")
	}
	handler := &Handler{manager: manager}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("nil administrator auth handler option")
		}
		if err := option(handler); err != nil {
			return nil, err
		}
	}
	return handler, nil
}

func (handler *Handler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	switch request.URL.Path {
	case "/api/auth/status":
		if request.Method != http.MethodGet {
			writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
			return
		}
		handler.status(response, request)
	case "/api/auth/login":
		if request.Method != http.MethodPost {
			writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
			return
		}
		handler.login(response, request)
	case "/api/auth/logout":
		if request.Method != http.MethodPost {
			writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
			return
		}
		handler.logout(response, request)
	case "/api/auth/password":
		if request.Method != http.MethodPost {
			writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
			return
		}
		handler.password(response, request)
	case "/api/auth/agent-credentials":
		handler.agentCredentials(response, request)
	case "/api/auth/agent-credentials/check":
		var input struct {
			AgentID    string `json:"agent_id"`
			AgentToken string `json:"agent_token"`
		}
		if request.Method != http.MethodPost || decodeStrict(request, &input, 4096) != nil {
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
			return
		}
		token, err := handler.manager.TokenForAgent(request.Context(), input.AgentID)
		if err != nil || !secureEqual(token, input.AgentToken) {
			writeJSON(response, http.StatusUnauthorized, map[string]string{"code": "agent_credential_rejected"})
			return
		}
		writeJSON(response, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "auth_route_not_found"})
	}
}

func (handler *Handler) agentCredentials(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodPost {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	session, err := handler.manager.Authorize(request, request.Method == http.MethodPost)
	if err != nil {
		status := http.StatusUnauthorized
		if errors.Is(err, ErrCSRF) {
			status = http.StatusForbidden
		}
		writeJSON(response, status, map[string]string{"detail": "authentication or CSRF validation failed"})
		return
	}
	if PrincipalFromSession(session).Role != RoleOwner {
		writeJSON(response, http.StatusForbidden, map[string]string{
			"code":  "owner_required",
			"layer": "authorization",
		})
		return
	}
	if request.Method == http.MethodGet {
		writeJSON(response, http.StatusOK, handler.manager.AgentCredentials())
		return
	}
	var input struct {
		Action       string `json:"action"`
		AgentID      string `json:"agent_id,omitempty"`
		Mode         string `json:"mode,omitempty"`
		EnrollmentID string `json:"enrollment_id,omitempty"`
		Label        string `json:"label,omitempty"`
		Region       string `json:"region,omitempty"`
		Notes        string `json:"notes,omitempty"`
	}
	if err := decodeStrict(request, &input, 4096); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
		return
	}
	if input.Action != "create" && input.EnrollmentID != "" {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
		return
	}
	if strings.TrimSpace(input.Action) != "set_metadata" && (input.Label != "" || input.Region != "" || input.Notes != "") {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
		return
	}
	switch strings.TrimSpace(input.Action) {
	case "create":
		if input.Mode != "" {
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
			return
		}
		token, err := handler.manager.CreateAgentToken(input.AgentID, input.EnrollmentID, handler.admitEnrollment)
		if err != nil {
			handler.writeAgentCredentialError(response, err)
			return
		}
		writeJSON(response, http.StatusOK, map[string]any{"ok": true, "agent_id": input.AgentID,
			"agent_token": token, "credentials": handler.manager.AgentCredentials()})
	case "issue":
		if strings.TrimSpace(input.Mode) != "" {
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
			return
		}
		token, err := handler.manager.IssueAgentToken(input.AgentID)
		if err != nil {
			handler.writeAgentCredentialError(response, err)
			return
		}
		if handler.invalidate != nil {
			handler.invalidate(strings.TrimSpace(input.AgentID))
		}
		writeJSON(response, http.StatusOK, map[string]any{"ok": true, "agent_id": strings.TrimSpace(input.AgentID),
			"agent_token": token, "agent_must_restart": true, "credentials": handler.manager.AgentCredentials()})
	case "revoke":
		if strings.TrimSpace(input.Mode) != "" {
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
			return
		}
		if err := handler.manager.RevokeAgentToken(input.AgentID); err != nil {
			handler.writeAgentCredentialError(response, err)
			return
		}
		if handler.invalidate != nil {
			handler.invalidate(strings.TrimSpace(input.AgentID))
		}
		writeJSON(response, http.StatusOK, map[string]any{"ok": true, "agent_id": strings.TrimSpace(input.AgentID),
			"credentials": handler.manager.AgentCredentials()})
	case "unenroll":
		if strings.TrimSpace(input.Mode) != "" {
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
			return
		}
		if err := handler.manager.UnenrollAgentToken(input.AgentID); err != nil {
			handler.writeAgentCredentialError(response, err)
			return
		}
		if handler.invalidate != nil {
			handler.invalidate(strings.TrimSpace(input.AgentID))
		}
		writeJSON(response, http.StatusOK, map[string]any{"ok": true, "agent_id": strings.TrimSpace(input.AgentID),
			"credentials": handler.manager.AgentCredentials()})
	case "set_mode":
		if strings.TrimSpace(input.AgentID) != "" {
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
			return
		}
		changed, err := handler.manager.SetAgentCredentialMode(input.Mode)
		if err != nil {
			handler.writeAgentCredentialError(response, err)
			return
		}
		if changed && handler.invalidate != nil {
			handler.invalidate("")
		}
		writeJSON(response, http.StatusOK, map[string]any{"ok": true, "changed": changed,
			"credentials": handler.manager.AgentCredentials()})
	case "set_metadata":
		if strings.TrimSpace(input.Mode) != "" {
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
			return
		}
		meta, err := handler.manager.SetAgentMetadata(input.AgentID, input.Label, input.Region, input.Notes)
		if err != nil {
			handler.writeAgentCredentialError(response, err)
			return
		}
		writeJSON(response, http.StatusOK, map[string]any{"ok": true, "agent_id": strings.TrimSpace(input.AgentID),
			"metadata": meta, "credentials": handler.manager.AgentCredentials()})
	default:
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
	}
}

func (handler *Handler) writeAgentCredentialError(response http.ResponseWriter, err error) {
	if errors.Is(err, ErrEnrollmentConflict) {
		writeJSON(response, http.StatusConflict, map[string]string{"code": "agent_enrollment_conflict"})
		return
	}
	if errors.Is(err, ErrCredentialPending) {
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "agent_enrollment_unconfirmed"})
		return
	}
	if errors.Is(err, ErrAgentCredential) {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_agent_credential_request"})
		return
	}
	writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "agent_credential_update_unavailable"})
}

func (handler *Handler) password(response http.ResponseWriter, request *http.Request) {
	session, err := handler.manager.Authorize(request, true)
	if err != nil {
		status, detail := http.StatusUnauthorized, "authentication required"
		if errors.Is(err, ErrCSRF) {
			status, detail = http.StatusForbidden, "invalid CSRF token"
		}
		writeJSON(response, status, map[string]string{"detail": detail})
		return
	}
	var input struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := decodeStrict(request, &input, 4096); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"detail": "invalid password request"})
		return
	}
	if err := handler.manager.ChangePasswordForSession(session, input.CurrentPassword, input.NewPassword); err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			writeJSON(response, http.StatusUnauthorized, map[string]string{"detail": "invalid current or new password"})
			return
		}
		writeJSON(response, http.StatusInternalServerError, map[string]string{"detail": "password update unavailable"})
		return
	}
	http.SetCookie(response, &http.Cookie{Name: SessionCookie, Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: handler.manager.SecureCookies(), SameSite: http.SameSiteLaxMode})
	writeJSON(response, http.StatusOK, map[string]bool{"ok": true})
}

func (handler *Handler) status(response http.ResponseWriter, request *http.Request) {
	token := TokenFromRequest(request)
	session, found := handler.manager.Session(token)
	result := map[string]any{"configured": true, "authenticated": found, "username": handler.manager.Username(), "token": "", "csrf": ""}
	if found {
		pc := PrincipalFromSession(session)
		result["username"] = pc.Username
		result["token"] = token
		result["csrf"] = session.CSRF
		result["account_id"] = pc.AccountID
		result["principal_id"] = pc.PrincipalID
		result["role"] = pc.Role
		result["grant_revision"] = pc.GrantRevision
	}
	writeJSON(response, http.StatusOK, result)
}

func (handler *Handler) login(response http.ResponseWriter, request *http.Request) {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeStrict(request, &input, 4096); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"detail": "invalid login request"})
		return
	}
	result, err := handler.manager.Login(input.Username, input.Password, remoteHost(request.RemoteAddr))
	if err != nil {
		var throttle *ThrottleError
		switch {
		case errors.As(err, &throttle):
			response.Header().Set("Retry-After", strconv.Itoa(throttle.RetryAfter))
			writeJSON(response, http.StatusTooManyRequests, map[string]any{"detail": "too many attempts", "retry_after": throttle.RetryAfter})
		case errors.Is(err, ErrInvalidCredentials):
			writeJSON(response, http.StatusUnauthorized, map[string]string{"detail": err.Error()})
		default:
			writeJSON(response, http.StatusServiceUnavailable, map[string]string{"detail": "authentication unavailable"})
		}
		return
	}
	pc := PrincipalFromSession(result.Session)
	http.SetCookie(response, &http.Cookie{Name: SessionCookie, Value: result.Token, Path: "/",
		MaxAge: int(SessionTTL.Seconds()), HttpOnly: true, Secure: handler.manager.SecureCookies(), SameSite: http.SameSiteLaxMode})
	writeJSON(response, http.StatusOK, map[string]any{
		"ok":             true,
		"authenticated":  true,
		"token":          result.Token,
		"csrf":           result.Session.CSRF,
		"username":       pc.Username,
		"account_id":     pc.AccountID,
		"principal_id":   pc.PrincipalID,
		"role":           pc.Role,
		"grant_revision": pc.GrantRevision,
	})
}

func (handler *Handler) logout(response http.ResponseWriter, request *http.Request) {
	if _, err := handler.manager.Authorize(request, true); err != nil {
		status, detail := http.StatusUnauthorized, "authentication required"
		if errors.Is(err, ErrCSRF) {
			status, detail = http.StatusForbidden, "invalid CSRF token"
		}
		writeJSON(response, status, map[string]string{"detail": detail})
		return
	}
	handler.manager.Logout(TokenFromRequest(request))
	http.SetCookie(response, &http.Cookie{Name: SessionCookie, Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: handler.manager.SecureCookies(), SameSite: http.SameSiteLaxMode})
	writeJSON(response, http.StatusOK, map[string]bool{"ok": true})
}

func decodeStrict(request *http.Request, target any, limit int64) error {
	return httpx.DecodeStrictJSON(nil, request, limit, target)
}

func remoteHost(remote string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remote))
	if err != nil {
		return ""
	}
	return host
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	httpx.WriteJSON(response, status, value)
}
