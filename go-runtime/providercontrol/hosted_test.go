package providercontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type stubHostedSMSDispatcher struct {
	called int
	last   HostedSMSRequest
	resp   HostedSMSResponse
}

func (s *stubHostedSMSDispatcher) DispatchHostedSMS(_ context.Context, req HostedSMSRequest) HostedSMSResponse {
	s.called++
	s.last = req
	return s.resp
}

func TestProviderControlRoutesHostedSMSBeforeProviderLookupAndBlocksHostOnlyLifecycle(t *testing.T) {
	catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("linecatalog.Open() = %v", err)
	}
	defer catalog.Close()

	cardID := "1234567890123456789"
	hostedLine, _, err := catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
		DisplayName:  "Win Hosted",
	})
	if err != nil {
		t.Fatalf("UpsertHostedLineFromReport() = %v", err)
	}

	// ProviderDirectory has ZERO registered Core VoWiFi providers!
	providers := mediaauth.NewProviderDirectory()
	dispatcher := &stubHostedSMSDispatcher{
		resp: HostedSMSResponse{
			StatusCode: http.StatusOK,
			Body: map[string]any{
				"operation_id":    "op-1",
				"message_id":      "msg-1",
				"accepted":        true,
				"parts_submitted": 1,
				"parts_total":     1,
			},
		},
	}
	handler, err := NewHandler(providers, catalog, nil, WithHostedSMSDispatcher(dispatcher))
	if err != nil {
		t.Fatalf("NewHandler() = %v", err)
	}

	// 1. messages/send on agent_hosted line dispatches to HostedSMSDispatcher BEFORE Core provider lookup.
	sendPayload, _ := json.Marshal(map[string]any{
		"operation_id":                "op-1",
		"message_id":                  "msg-1",
		"recipient":                   "+10005550101",
		"body":                        "hello hosted",
		"expected_card_id":            cardID,
		"expected_execution_revision": 7,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/lines/"+hostedLine.ID+"/vowifi/messages/send", bytes.NewReader(sendPayload))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("lineID", hostedLine.ID)
	req.SetPathValue("operation", "messages/send")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || dispatcher.called != 1 || dispatcher.last.ExpectedExecutionRevision != 7 {
		t.Fatalf("hosted messages/send = %d %s (called=%d, rev=%d)", rec.Code, rec.Body.String(), dispatcher.called, dispatcher.last.ExpectedExecutionRevision)
	}

	// 2. Hardware/provider lifecycle endpoints on host_only line MUST return 403 host_only.
	for _, op := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "status", nil},
		{http.MethodPost, "runtime/start", map[string]any{"operation_id": "op-rt-1"}},
		{http.MethodPost, "runtime/stop", map[string]any{"operation_id": "op-rt-2"}},
		{http.MethodPost, "register", map[string]any{"operation_id": "op-reg-1", "expected_card_id": cardID}},
	} {
		var bodyReader *bytes.Reader
		if op.body != nil {
			raw, _ := json.Marshal(op.body)
			bodyReader = bytes.NewReader(raw)
		} else {
			bodyReader = bytes.NewReader(nil)
		}
		r := httptest.NewRequest(op.method, "/v1/lines/"+hostedLine.ID+"/vowifi/"+op.path, bodyReader)
		if op.body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		r.SetPathValue("lineID", hostedLine.ID)
		r.SetPathValue("operation", op.path)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"host_only"`) {
			t.Fatalf("%s %s on host_only line = %d %s, want 403 host_only", op.method, op.path, w.Code, w.Body.String())
		}
	}
}
