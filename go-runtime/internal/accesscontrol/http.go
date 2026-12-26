package accesscontrol

import (
	"errors"
	"net/http"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

const maxAccessControlRequestBytes = 32 << 10

// Handler serves owner-only CRUD endpoints under /v1/access/*:
//   - GET    /v1/access/principals
//   - POST   /v1/access/principals
//   - PATCH  /v1/access/principals/{principalID}
//   - DELETE /v1/access/principals/{principalID}
//   - GET    /v1/access/grants
//   - PUT    /v1/access/grants/{principalID}/{lineID}
//   - DELETE /v1/access/grants/{principalID}/{lineID}
type Handler struct {
	store *Store
}

func NewHandler(store *Store) (*Handler, error) {
	if store == nil {
		return nil, errors.New("access control store is required")
	}
	return &Handler{store: store}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	path := r.URL.Path
	switch {
	case path == "/v1/access/principals":
		switch r.Method {
		case http.MethodGet:
			accounts, principals, err := h.store.ListPrincipals()
			if err != nil {
				httpx.WriteErrorCode(w, http.StatusInternalServerError, "access_control_read_failed")
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"accounts":   accounts,
				"principals": principals,
			})
		case http.MethodPost:
			var req CreatePrincipalRequest
			if err := httpx.DecodeStrictJSON(w, r, maxAccessControlRequestBytes, &req); err != nil {
				httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_principal_request")
				return
			}
			p, err := h.store.CreatePrincipal(req)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusCreated, map[string]any{"principal": p})
		default:
			httpx.WriteErrorCode(w, http.StatusMethodNotAllowed, "method_not_allowed")
		}

	case strings.HasPrefix(path, "/v1/access/principals/"):
		principalID := strings.TrimSpace(strings.TrimPrefix(path, "/v1/access/principals/"))
		if principalID == "" || strings.Contains(principalID, "/") {
			httpx.WriteErrorCode(w, http.StatusNotFound, "principal_not_found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			p, err := h.store.GetPrincipal(principalID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"principal": p})
		case http.MethodPatch:
			var req UpdatePrincipalRequest
			if err := httpx.DecodeStrictJSON(w, r, maxAccessControlRequestBytes, &req); err != nil {
				httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_principal_update")
				return
			}
			p, err := h.store.UpdatePrincipal(principalID, req)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"principal": p})
		case http.MethodDelete:
			if err := h.store.DeletePrincipal(principalID); err != nil {
				writeStoreError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "principal_id": principalID})
		default:
			httpx.WriteErrorCode(w, http.StatusMethodNotAllowed, "method_not_allowed")
		}

	case path == "/v1/access/grants":
		if r.Method != http.MethodGet {
			httpx.WriteErrorCode(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		q := r.URL.Query()
		grants, err := h.store.ListLineGrants(q.Get("principal_id"), q.Get("line_id"))
		if err != nil {
			httpx.WriteErrorCode(w, http.StatusInternalServerError, "access_control_read_failed")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"grants": grants})

	case strings.HasPrefix(path, "/v1/access/grants/"):
		rest := strings.TrimPrefix(path, "/v1/access/grants/")
		parts := strings.Split(rest, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_grant_route")
			return
		}
		principalID, lineID := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		switch r.Method {
		case http.MethodPut:
			var body struct {
				Capabilities      LineCapabilities `json:"capabilities"`
				DestinationPolicy any              `json:"-"`
			}
			_ = body
			var req UpsertLineGrantRequest
			if err := httpx.DecodeStrictJSON(w, r, maxAccessControlRequestBytes, &req); err != nil {
				httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_grant_request")
				return
			}
			req.PrincipalID = principalID
			req.LineID = lineID
			grant, rev, err := h.store.UpsertLineGrant(req)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"grant":          grant,
				"grant_revision": rev,
			})
		case http.MethodDelete:
			rev, err := h.store.DeleteLineGrant(principalID, lineID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"ok":             true,
				"principal_id":   principalID,
				"line_id":        lineID,
				"grant_revision": rev,
			})
		default:
			httpx.WriteErrorCode(w, http.StatusMethodNotAllowed, "method_not_allowed")
		}

	default:
		httpx.WriteErrorCode(w, http.StatusNotFound, "access_route_not_found")
	}
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.WriteErrorCode(w, http.StatusNotFound, "access_record_not_found")
	case errors.Is(err, ErrAlreadyExists):
		httpx.WriteErrorCode(w, http.StatusConflict, "principal_already_exists")
	case errors.Is(err, ErrProtectedPrincipal):
		httpx.WriteErrorCode(w, http.StatusForbidden, "bootstrap_owner_protected")
	case errors.Is(err, ErrInvalidInput):
		httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_access_control_request")
	default:
		httpx.WriteErrorCode(w, http.StatusInternalServerError, "access_control_unavailable")
	}
}
