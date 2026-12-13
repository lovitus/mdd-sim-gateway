package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/notifications"
)

func TestReadyzReportsReadyAnd503OnShutdownOrProbeFailure(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	var probeErr error
	server := NewServer(testReplay(t, now), func() time.Time { return now },
		WithReadinessCheck("test_store", func(context.Context) error { return probeErr }))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /readyz status=%d want=200 body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["status"] != "ready" {
		t.Fatalf("GET /readyz body=%s err=%v", rec.Body.String(), err)
	}

	probeErr = errors.New("db closed")
	recFail := httptest.NewRecorder()
	server.ServeHTTP(recFail, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recFail.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz failed check status=%d want=503 body=%s", recFail.Code, recFail.Body.String())
	}

	probeErr = nil
	server.SetShuttingDown(true)
	recDown := httptest.NewRecorder()
	server.ServeHTTP(recDown, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recDown.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz shutting down status=%d want=503 body=%s", recDown.Code, recDown.Body.String())
	}
}

func TestMetricsRequiresAuthAndContainsZeroPII(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Test-Auth") != "ok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	agents := fixedAgentFacts{statuses: []agentlink.ConnectionStatus{
		{AgentID: "secret-agent-serial-123", ConnectedAt: now, LastSeen: now},
	}}
	server := NewServer(testReplay(t, now), func() time.Time { return now },
		WithManagementAuth(authMW),
		WithAgentFacts(agents),
		WithNotificationsSummarySource(func() (notifications.StoreSummary, error) {
			return notifications.StoreSummary{
				DeliveryCounts: map[string]int{
					notifications.DeliveryPending:   3,
					notifications.DeliveryUncertain: 2,
				},
			}, nil
		}))

	unauth := httptest.NewRecorder()
	server.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /metrics status=%d want=401", unauth.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Test-Auth", "ok")
	authRec := httptest.NewRecorder()
	server.ServeHTTP(authRec, req)
	if authRec.Code != http.StatusOK {
		t.Fatalf("authenticated /metrics status=%d want=200 body=%s", authRec.Code, authRec.Body.String())
	}
	body := authRec.Body.String()
	for _, metric := range []string{
		"mdd_up 1",
		"mdd_ready 1",
		"mdd_uptime_seconds ",
		"mdd_go_goroutines ",
		`mdd_ws_clients{kind="browser"} 0`,
		`mdd_ws_clients{kind="mobile"} 0`,
		"mdd_lines_total 1",
		"mdd_agents_connected 1",
		"mdd_notifications_pending 3",
		"mdd_notifications_uncertain 2",
	} {
		if !strings.Contains(body, metric) {
			t.Fatalf("/metrics missing %q:\n%s", metric, body)
		}
	}
	for _, forbidden := range []string{"secret-agent-serial-123", "line-1", "8944", "+44"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("/metrics leaked PII/identity %q:\n%s", forbidden, body)
		}
	}
}

func TestOpenAPIRequiresAuthAndCoversCoreRoutes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Test-Auth") != "ok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	server := NewServer(testReplay(t, now), func() time.Time { return now }, WithManagementAuth(authMW))

	unauth := httptest.NewRecorder()
	server.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/v1/openapi.json", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /v1/openapi.json status=%d want=401", unauth.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/openapi.json", nil)
	req.Header.Set("X-Test-Auth", "ok")
	authRec := httptest.NewRecorder()
	server.ServeHTTP(authRec, req)
	if authRec.Code != http.StatusOK {
		t.Fatalf("authenticated /v1/openapi.json status=%d want=200 body=%s", authRec.Code, authRec.Body.String())
	}
	var spec struct {
		OpenAPI string         `json:"openapi"`
		Paths   map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(authRec.Body.Bytes(), &spec); err != nil || !strings.HasPrefix(spec.OpenAPI, "3.") {
		t.Fatalf("invalid openapi json: err=%v body=%s", err, authRec.Body.String())
	}
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/v1/lines", "/v1/devices", "/v1/diagnostics/support-bundle", "/v1/notifications/config", "/v1/egress/exits/{country}/test"} {
		if _, ok := spec.Paths[path]; !ok {
			t.Fatalf("openapi spec missing path %s", path)
		}
	}
}
