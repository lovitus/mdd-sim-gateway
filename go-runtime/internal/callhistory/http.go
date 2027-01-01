package callhistory

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

type AccessResolver func(*http.Request) (*AccessFilter, bool)

type Handler struct {
	store          *Store
	accessResolver AccessResolver
}

func NewHandler(store *Store) (*Handler, error) {
	if store == nil {
		return nil, errors.New("call history store is required")
	}
	return &Handler{store: store}, nil
}

// SetAccessResolver attaches per-request pre-LIMIT call history scoping for members.
func (handler *Handler) SetAccessResolver(fn AccessResolver) {
	if handler == nil {
		return
	}
	handler.accessResolver = fn
}

// ActorForCall delegates an O(1) durable call-actor lookup to the underlying store.
func (handler *Handler) ActorForCall(lineID, transport, callID string) (string, string, bool) {
	if handler == nil || handler.store == nil {
		return "", "", false
	}
	return handler.store.ActorForCall(lineID, transport, callID)
}

func (handler *Handler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	switch request.Method {
	case http.MethodGet:
		for key, values := range request.URL.Query() {
			if (key != "line_id" && key != "limit" && key != "transport") || len(values) != 1 {
				writeHTTP(response, http.StatusBadRequest, map[string]string{"code": "invalid_call_history_query"})
				return
			}
		}
		limit := 100
		if raw := request.URL.Query().Get("limit"); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				writeHTTP(response, http.StatusBadRequest, map[string]string{"code": "invalid_call_history_query"})
				return
			}
			limit = parsed
		}
		transport := request.URL.Query().Get("transport")
		if limit < 1 || limit > 500 || transport != "" && transport != "vowifi" && transport != "cellular" {
			writeHTTP(response, http.StatusBadRequest, map[string]string{"code": "invalid_call_history_query"})
			return
		}
		var filter *AccessFilter
		if handler.accessResolver != nil {
			if resolved, scoped := handler.accessResolver(request); scoped {
				filter = resolved
			}
		}
		records, err := handler.store.ListTransportFiltered(strings.TrimSpace(request.URL.Query().Get("line_id")), transport, limit, filter)
		if err != nil {
			writeHTTP(response, http.StatusInternalServerError, map[string]string{"code": "call_history_read_failed"})
			return
		}
		writeHTTP(response, http.StatusOK, map[string]any{"calls": records})
	case http.MethodDelete:
		var input struct {
			IDs       []string `json:"ids"`
			LineID    string   `json:"line_id,omitempty"`
			Transport string   `json:"transport,omitempty"`
			All       bool     `json:"all,omitempty"`
		}
		if request.URL.RawQuery != "" || httpx.DecodeStrictJSON(response, request, 64<<10, &input) != nil {
			writeHTTP(response, http.StatusBadRequest, map[string]string{"code": "invalid_call_history_deletion"})
			return
		}
		if input.All && (input.LineID == "" || len(input.IDs) != 0) || !input.All && (input.LineID != "" || input.Transport != "") {
			writeHTTP(response, http.StatusBadRequest, map[string]string{"code": "invalid_call_history_deletion"})
			return
		}
		var deleted int
		var err error
		if input.All {
			deleted, err = handler.store.ClearLine(input.LineID, input.Transport)
		} else {
			deleted, err = handler.store.Delete(input.IDs)
		}
		if err != nil {
			writeHTTP(response, http.StatusConflict, map[string]string{"code": "call_history_delete_conflict"})
			return
		}
		writeHTTP(response, http.StatusOK, map[string]any{"deleted": deleted})
	default:
		writeHTTP(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
	}
}

func writeHTTP(response http.ResponseWriter, status int, value any) {
	httpx.WriteJSON(response, status, value)
}
