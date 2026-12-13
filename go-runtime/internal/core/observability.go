package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/notifications"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systemstatus"
)

type ReadinessCheck struct {
	Name  string
	Check func(context.Context) error
}

type EgressBundleProfile struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Type string `json:"type"`
}

type EgressBundleExit struct {
	Country        string `json:"country"`
	Ready          bool   `json:"ready"`
	Mode           string `json:"mode,omitempty"`
	Node           string `json:"node,omitempty"`
	CandidateCount int    `json:"candidate_count,omitempty"`
	Error          string `json:"error,omitempty"`
}

type EgressBundleStatus struct {
	Available         bool                  `json:"available"`
	ConfigEnabled     bool                  `json:"config_enabled"`
	ConfigRevision    uint64                `json:"config_revision,omitempty"`
	DesiredGeneration string                `json:"desired_generation,omitempty"`
	Error             string                `json:"error,omitempty"`
	Profiles          []EgressBundleProfile `json:"profiles,omitempty"`
	Exits             []EgressBundleExit    `json:"exits,omitempty"`
}

func WithReadinessCheck(name string, check func(context.Context) error) Option {
	return func(server *Server) {
		if name != "" && check != nil {
			server.readinessChecks = append(server.readinessChecks, ReadinessCheck{Name: name, Check: check})
		}
	}
}

func WithEgressBundleSource(source func() (EgressBundleStatus, error)) Option {
	return func(server *Server) { server.egressBundleSource = source }
}

func WithNotificationsSummarySource(source func() (notifications.StoreSummary, error)) Option {
	return func(server *Server) { server.notificationsSummary = source }
}

func WithSystemStatusSource(source func(time.Time) systemstatus.Snapshot) Option {
	return func(server *Server) { server.systemStatusSource = source }
}

func (s *Server) SetShuttingDown(shuttingDown bool) {
	if s != nil {
		s.shuttingDown.Store(shuttingDown)
	}
}

func (s *Server) evaluateReadiness(ctx context.Context) (bool, map[string]string) {
	checks := map[string]string{}
	if s == nil || s.shuttingDown.Load() {
		checks["lifecycle"] = "shutting_down"
		return false, checks
	}
	checks["lifecycle"] = "ready"
	ready := true
	if s.replay == nil {
		checks["replay"] = "uninitialized"
		ready = false
	} else {
		checks["replay"] = "ready"
	}
	if s.catalog != nil {
		if _, err := s.catalog.Snapshot(); err != nil {
			checks["catalog"] = "unavailable"
			ready = false
		} else {
			checks["catalog"] = "ready"
		}
	}
	if s.messages != nil {
		if _, err := s.messages.List("", 1); err != nil {
			checks["messages"] = "unavailable"
			ready = false
		} else {
			checks["messages"] = "ready"
		}
	}
	for _, probe := range s.readinessChecks {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := probe.Check(probeCtx)
		cancel()
		if err != nil {
			checks[probe.Name] = "unavailable"
			ready = false
		} else {
			checks[probe.Name] = "ready"
		}
	}
	return ready, checks
}

func (s *Server) readyz(response http.ResponseWriter, request *http.Request) {
	ready, checks := s.evaluateReadiness(request.Context())
	if !ready {
		writeJSON(response, http.StatusServiceUnavailable, map[string]any{
			"status": "not_ready",
			"checks": checks,
		})
		return
	}
	writeJSON(response, http.StatusOK, map[string]any{
		"status": "ready",
		"checks": checks,
	})
}

// metrics serves an authenticated, strictly PII-free Prometheus exposition
// with bounded label cardinality (no ICCIDs, MSISDNs, serials, tokens, or line IDs).
func (s *Server) metrics(response http.ResponseWriter, request *http.Request) {
	ready, _ := s.evaluateReadiness(request.Context())
	readyVal := 0
	if ready {
		readyVal = 1
	}
	now := s.now().UTC()
	uptime := now.Sub(s.startedAt).Seconds()
	if uptime < 0 {
		uptime = 0
	}
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	linesTotal := 0
	if s.catalog != nil {
		if snap, err := s.catalog.Snapshot(); err == nil {
			linesTotal = len(snap.Lines)
		}
	} else if s.replay != nil {
		linesTotal = len(s.replay.Projections(now))
	}
	agentsConnected := 0
	if s.agents != nil {
		agentsConnected = len(s.agents.Statuses())
	}
	notifPending, notifUncertain := 0, 0
	if s.notificationsSummary != nil {
		if summary, err := s.notificationsSummary(); err == nil {
			notifPending = summary.DeliveryCounts[notifications.DeliveryPending]
			notifUncertain = summary.DeliveryCounts[notifications.DeliveryUncertain]
		}
	}

	response.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.WriteHeader(http.StatusOK)

	fmt.Fprint(response, "# HELP mdd_up Whether the Core server process is running.\n# TYPE mdd_up gauge\nmdd_up 1\n")
	fmt.Fprintf(response, "# HELP mdd_ready Whether Core dependencies are ready.\n# TYPE mdd_ready gauge\nmdd_ready %d\n", readyVal)
	fmt.Fprintf(response, "# HELP mdd_uptime_seconds Core process uptime in seconds.\n# TYPE mdd_uptime_seconds gauge\nmdd_uptime_seconds %.3f\n", uptime)
	fmt.Fprintf(response, "# HELP mdd_go_goroutines Current Go goroutine count.\n# TYPE mdd_go_goroutines gauge\nmdd_go_goroutines %d\n", runtime.NumGoroutine())
	fmt.Fprintf(response, "# HELP mdd_go_heap_alloc_bytes Current Go heap allocation in bytes.\n# TYPE mdd_go_heap_alloc_bytes gauge\nmdd_go_heap_alloc_bytes %d\n", memStats.HeapAlloc)
	fmt.Fprint(response, "# HELP mdd_ws_clients Active authenticated WebSocket clients by stream kind.\n# TYPE mdd_ws_clients gauge\n")
	fmt.Fprintf(response, "mdd_ws_clients{kind=\"browser\"} %d\n", s.browserWSClients.Load())
	fmt.Fprintf(response, "mdd_ws_clients{kind=\"mobile\"} %d\n", s.mobileWSClients.Load())
	fmt.Fprintf(response, "# HELP mdd_lines_total Configured or projected line count.\n# TYPE mdd_lines_total gauge\nmdd_lines_total %d\n", linesTotal)
	fmt.Fprintf(response, "# HELP mdd_agents_connected Currently connected remote agents.\n# TYPE mdd_agents_connected gauge\nmdd_agents_connected %d\n", agentsConnected)
	fmt.Fprintf(response, "# HELP mdd_notifications_pending Pending outbound notification deliveries.\n# TYPE mdd_notifications_pending gauge\nmdd_notifications_pending %d\n", notifPending)
	fmt.Fprintf(response, "# HELP mdd_notifications_uncertain Uncertain outbound notification deliveries awaiting review.\n# TYPE mdd_notifications_uncertain gauge\nmdd_notifications_uncertain %d\n", notifUncertain)
}

var (
	openAPIOnce sync.Once
	openAPIJSON []byte
)

func (s *Server) openAPI(response http.ResponseWriter, _ *http.Request) {
	openAPIOnce.Do(func() {
		doc := buildOpenAPISpec()
		encoded, err := json.MarshalIndent(doc, "", "  ")
		if err == nil {
			openAPIJSON = append(encoded, '\n')
		}
	})
	if len(openAPIJSON) == 0 {
		writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "openapi_unavailable"})
		return
	}
	response.Header().Set("Content-Type", "application/json; charset=utf-8")
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write(openAPIJSON)
}

func buildOpenAPISpec() map[string]any {
	type routeDef struct {
		path    string
		method  string
		summary string
		public  bool
	}
	routes := []routeDef{
		{"/healthz", "get", "Liveness probe", true},
		{"/readyz", "get", "Readiness probe", true},
		{"/metrics", "get", "Prometheus metrics (authenticated, PII-free)", false},
		{"/v1/openapi.json", "get", "OpenAPI 3.1 specification", false},
		{"/v1/lines", "get", "List projected lines", false},
		{"/v1/lines/{lineID}", "get", "Get projected line", false},
		{"/v1/lines/{lineID}/availability", "get", "Get line availability", false},
		{"/v1/lines/{lineID}/recovery", "get", "Get exit recovery status", false},
		{"/v1/lines/{lineID}/recovery", "post", "Trigger manual exit recovery retry", false},
		{"/v1/agents", "get", "List connected agents", false},
		{"/v1/agents/{agentID}", "get", "Get agent status", false},
		{"/v1/agents/{agentID}/restart", "post", "Restart an idle agent", false},
		{"/v1/devices", "get", "List projected hardware devices", false},
		{"/v1/devices/{deviceID}/diagnostics", "get", "Get device diagnostics", false},
		{"/v1/devices/{deviceID}/policy", "get", "Get device modem policy", false},
		{"/v1/devices/{deviceID}/policy", "patch", "Update device modem policy", false},
		{"/v1/catalog/lines", "get", "List desired line catalog", false},
		{"/v1/catalog/lines/{lineID}", "put", "Update desired line configuration", false},
		{"/v1/catalog/lines/{lineID}/permanent-delete", "post", "Permanently delete a line", false},
		{"/v1/messages", "get", "List SMS messages", false},
		{"/v1/messages/conversations", "get", "List SMS conversations", false},
		{"/v1/calls", "get", "List call history", false},
		{"/v1/euiccs", "get", "List eUICC inventory", false},
		{"/v1/egress/config", "get", "Get egress configuration", false},
		{"/v1/egress/config", "put", "Update egress configuration", false},
		{"/v1/egress/config/apply", "post", "Apply egress configuration", false},
		{"/v1/egress/exits", "get", "List country exit runtime status", false},
		{"/v1/egress/exits/{country}/test", "post", "Probe applied country exit (UDP DNS and optional public IP)", false},
		{"/v1/egress/profiles/{profileID}/test", "post", "Probe egress profile (UDP DNS and optional public IP)", false},
		{"/v1/notifications/config", "get", "Get redacted notification configuration", false},
		{"/v1/notifications/config", "put", "Update notification configuration", false},
		{"/v1/notifications/deliveries", "get", "List notification deliveries", false},
		{"/v1/notifications/deliveries", "delete", "Clear terminal notification deliveries", false},
		{"/v1/notifications/tests/{channel}", "post", "Enqueue notification channel test", false},
		{"/v1/system/runtime", "get", "Get Core runtime transport info", false},
		{"/v1/system/status", "get", "Get host system status snapshot", false},
		{"/v1/system/audit", "get", "Get admin audit history", false},
		{"/v1/system/backups", "post", "Export consistent backup archive", false},
		{"/v1/diagnostics", "get", "Get Core diagnostics snapshot", false},
		{"/v1/diagnostics/support-bundle", "get", "Download redacted diagnostic support bundle (.zip)", false},
		{"/v1/diagnostics/lines/{lineID}/logs", "get", "Get redacted line diagnostic logs", false},
	}

	paths := map[string]map[string]any{}
	keys := make([]string, 0, len(routes))
	seenPath := map[string]bool{}
	for _, r := range routes {
		if !seenPath[r.path] {
			seenPath[r.path] = true
			keys = append(keys, r.path)
			paths[r.path] = map[string]any{}
		}
		op := map[string]any{
			"summary": r.summary,
			"responses": map[string]any{
				"200": map[string]any{"description": "OK"},
			},
		}
		if !r.public {
			op["security"] = []map[string]any{{"cookieAuth": []string{}}}
			if r.method != "get" {
				op["security"] = []map[string]any{{"cookieAuth": []string{}, "csrfToken": []string{}}}
			}
		}
		paths[r.path][r.method] = op
	}
	sort.Strings(keys)
	orderedPaths := make(map[string]any, len(keys))
	for _, k := range keys {
		orderedPaths[k] = paths[k]
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   "MDD Sim Gateway Core API",
			"version": "1.0.0",
		},
		"paths": orderedPaths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"cookieAuth": map[string]any{
					"type": "apiKey",
					"in":   "cookie",
					"name": "mdd_session",
				},
				"csrfToken": map[string]any{
					"type": "apiKey",
					"in":   "header",
					"name": "X-MDD-CSRF-Token",
				},
			},
		},
	}
}
