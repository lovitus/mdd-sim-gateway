package euiccprofiles

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

type stubEUICCAgents struct {
	statuses []agentlink.ConnectionStatus
	execErr  error
	calls    int
}

func (s *stubEUICCAgents) Statuses() []agentlink.ConnectionStatus { return s.statuses }
func (s *stubEUICCAgents) ExecuteEUICCProfileCommand(context.Context, agentlink.EUICCProfileCommand) (agentlink.EUICCProfileResponse, error) {
	s.calls++
	return agentlink.EUICCProfileResponse{}, s.execErr
}
func (s *stubEUICCAgents) ExecuteEUICCDownloadCommand(context.Context, agentlink.EUICCDownloadCommand) (agentlink.EUICCDownloadResponse, error) {
	s.calls++
	return agentlink.EUICCDownloadResponse{}, s.execErr
}
func (s *stubEUICCAgents) ExecuteEUICCDiscoveryCommand(context.Context, agentlink.EUICCDiscoveryCommand) (agentlink.EUICCDiscoveryResponse, error) {
	s.calls++
	return agentlink.EUICCDiscoveryResponse{}, s.execErr
}
func (s *stubEUICCAgents) ExecuteEUICCNotificationCommand(context.Context, agentlink.EUICCNotificationCommand) (agentlink.EUICCNotificationResponse, error) {
	s.calls++
	return agentlink.EUICCNotificationResponse{}, s.execErr
}

type noopProviderStatus struct{}

func (noopProviderStatus) Status(context.Context, string) (vowifiipc.Snapshot, error) {
	return vowifiipc.Snapshot{}, nil
}

func TestEUICCProfilesReturns403HostOnlyBefore422AndGuardsEIDRoutes(t *testing.T) {
	// 1. writeEUICCError MUST map host_only -> 403 BEFORE generic rejected -> 422.
	recErr := httptest.NewRecorder()
	writeEUICCError(recErr, &agentlink.RemoteError{Kind: "rejected", Code: "host_only"}, "fallback")
	if recErr.Code != http.StatusForbidden || !strings.Contains(recErr.Body.String(), `"host_only"`) {
		t.Fatalf("writeEUICCError(RemoteError host_only) = %d %s, want 403 host_only", recErr.Code, recErr.Body.String())
	}
	recErr2 := httptest.NewRecorder()
	writeEUICCError(recErr2, agentlink.ErrHostOnly, "fallback")
	if recErr2.Code != http.StatusForbidden || !strings.Contains(recErr2.Body.String(), `"host_only"`) {
		t.Fatalf("writeEUICCError(ErrHostOnly) = %d %s, want 403 host_only", recErr2.Code, recErr2.Body.String())
	}

	// 2. EID-only route (/v1/euiccs/{eid}/refresh) targeting an eUICC carrying a host_only ICCID MUST return 403 host_only with zero Agent calls.
	catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("linecatalog.Open() = %v", err)
	}
	defer catalog.Close()

	cardID := "1234567890123456789"
	eid := "00000000000000000000000000000001"
	if _, _, err := catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
	}); err != nil {
		t.Fatalf("UpsertHostedLineFromReport() = %v", err)
	}

	agents := &stubEUICCAgents{
		statuses: []agentlink.ConnectionStatus{{
			AgentID: "agent-other",
			Topology: &agentlink.TopologySnapshot{
				ReaderCondition: agentlink.ReaderReady,
				Readers: []agentlink.ReaderFact{{
					ReaderName:    "USB 0",
					CardPresent:   true,
					IdentityState: agentlink.CardIdentified,
					CardID:        cardID,
					EUICC: &agentlink.EUICCFact{
						EID:               eid,
						ProfilesAvailable: true,
						Profiles:          []agentlink.EUICCProfileFact{{ICCID: cardID, State: agentlink.EUICCProfileEnabled}},
					},
				}},
			},
		}},
	}
	svc, err := New(agents, WithDownloadSafety(catalog, noopProviderStatus{}))
	if err != nil {
		t.Fatalf("New() = %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/euiccs/"+eid+"/refresh", nil)
	req.SetPathValue("eid", eid)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"host_only"`) || agents.calls != 0 {
		t.Fatalf("EID refresh on host_only target = %d %s (calls=%d), want 403 host_only with 0 calls", rec.Code, rec.Body.String(), agents.calls)
	}
}
