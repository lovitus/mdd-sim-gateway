package usageledger

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

// GrantQuotaLookup optionally enriches /v1/usage/me with per-line quota limits.
type GrantQuotaLookup func(principalID string) map[string]QuotaLimits

// Handler exposes:
//   - GET /v1/usage/ledger (owner-only; mounted behind protectOwner)
//   - GET /v1/usage/me     (self-scoped for member & owner; mounted behind protectScoped)
type Handler struct {
	store  *Store
	quotas GrantQuotaLookup
	now    func() time.Time
}

func NewHandler(store *Store, quotas GrantQuotaLookup, now func() time.Time) (*Handler, error) {
	if store == nil {
		return nil, errors.New("usage ledger store is required")
	}
	if now == nil {
		now = time.Now
	}
	return &Handler{store: store, quotas: quotas, now: now}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		httpx.WriteErrorCode(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	switch r.URL.Path {
	case "/v1/usage/ledger":
		h.handleOwnerLedger(w, r)
	case "/v1/usage/me":
		h.handleSelfUsage(w, r)
	default:
		httpx.WriteErrorCode(w, http.StatusNotFound, "usage_route_not_found")
	}
}

func (h *Handler) handleOwnerLedger(w http.ResponseWriter, r *http.Request) {
	filter, window, err := parseQuery(r, "")
	if err != nil {
		httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_usage_query")
		return
	}
	res, err := h.store.Query(filter)
	if err != nil {
		httpx.WriteErrorCode(w, http.StatusInternalServerError, "usage_ledger_read_failed")
		return
	}
	summary, err := h.store.Summarize(filter.PrincipalID, filter.LineID, window, h.now().UTC())
	if err != nil {
		httpx.WriteErrorCode(w, http.StatusInternalServerError, "usage_ledger_read_failed")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"summary":     summary,
		"entries":     res.Entries,
		"next_before": res.NextBefore,
	})
}

func (h *Handler) handleSelfUsage(w http.ResponseWriter, r *http.Request) {
	pc, ok := adminauth.PrincipalFromContext(r.Context())
	if !ok {
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "authentication_required")
		return
	}
	filter, window, err := parseQuery(r, pc.PrincipalID)
	if err != nil {
		httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_usage_query")
		return
	}
	res, err := h.store.Query(filter)
	if err != nil {
		httpx.WriteErrorCode(w, http.StatusInternalServerError, "usage_ledger_read_failed")
		return
	}
	now := h.now().UTC()
	summary, err := h.store.Summarize(pc.PrincipalID, filter.LineID, window, now)
	if err != nil {
		httpx.WriteErrorCode(w, http.StatusInternalServerError, "usage_ledger_read_failed")
		return
	}
	type lineUsage struct {
		LineID  string       `json:"line_id"`
		Quota   QuotaLimits  `json:"quota"`
		Summary UsageSummary `json:"summary"`
	}
	lines := []lineUsage{}
	if h.quotas != nil {
		for lid, q := range h.quotas(pc.PrincipalID) {
			if filter.LineID != "" && lid != filter.LineID {
				continue
			}
			wName := q.Window
			if wName == "" {
				wName = window
			}
			ls, sErr := h.store.Summarize(pc.PrincipalID, lid, wName, now)
			if sErr == nil {
				lines = append(lines, lineUsage{LineID: lid, Quota: q, Summary: ls})
			}
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"account_id":     pc.AccountID,
		"principal_id":   pc.PrincipalID,
		"role":           pc.Role,
		"grant_revision": pc.GrantRevision,
		"summary":        summary,
		"lines":          lines,
		"entries":        res.Entries,
		"next_before":    res.NextBefore,
	})
}

func parseQuery(r *http.Request, forcedPrincipalID string) (QueryFilter, string, error) {
	q := r.URL.Query()
	filter := QueryFilter{
		PrincipalID: strings.TrimSpace(q.Get("principal_id")),
		LineID:      strings.TrimSpace(q.Get("line_id")),
		Kind:        strings.TrimSpace(q.Get("kind")),
		Limit:       100,
	}
	if forcedPrincipalID != "" {
		filter.PrincipalID = forcedPrincipalID
	}
	if filter.Kind != "" && filter.Kind != KindCall && filter.Kind != KindSMS {
		return QueryFilter{}, "", ErrInvalidRequest
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 500 {
			return QueryFilter{}, "", ErrInvalidRequest
		}
		filter.Limit = v
	}
	if raw := strings.TrimSpace(q.Get("before")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || v == 0 {
			return QueryFilter{}, "", ErrInvalidRequest
		}
		filter.BeforeSeq = v
	}
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return QueryFilter{}, "", ErrInvalidRequest
		}
		filter.From = t.UTC()
	}
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return QueryFilter{}, "", ErrInvalidRequest
		}
		filter.To = t.UTC()
	}
	window := strings.TrimSpace(q.Get("window"))
	if window == "" {
		window = WindowMonthly
	}
	if window != WindowMonthly && window != WindowDaily {
		return QueryFilter{}, "", ErrInvalidRequest
	}
	return filter, window, nil
}
