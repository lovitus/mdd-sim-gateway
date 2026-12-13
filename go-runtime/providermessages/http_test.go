package providermessages

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
)

const handlerTestToken = "0123456789abcdef0123456789abcdef"

func TestHandlerRequiresLoopbackTokenAndCurrentProviderGeneration(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	providers := mediaauth.NewProviderDirectory()
	if err := providers.Replace(mediaauth.Provider{
		LineID: "line-1", ProviderID: "provider-1", Generation: "generation-1",
		CardID:  "8944100000000000001",
		BaseURL: "ws://127.0.0.1:9000", Token: handlerTestToken,
	}); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(providers, store, handlerTestToken)
	if err != nil {
		t.Fatal(err)
	}
	event := validEvent()

	request := messageRequest(t, event, handlerTestToken, "127.0.0.1:1234")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("accepted status=%d body=%s", response.Code, response.Body.String())
	}

	stale := event
	stale.EventID = "generation-2:received:call:1"
	stale.ProcessGeneration = "generation-2"
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, messageRequest(t, stale, handlerTestToken, "127.0.0.1:1234"))
	if response.Code != http.StatusConflict {
		t.Fatalf("stale status=%d body=%s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, messageRequest(t, event, "wrong-wrong-wrong-wrong-wrong-wrong", "127.0.0.1:1234"))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("bad token status=%d", response.Code)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, messageRequest(t, event, handlerTestToken, "192.0.2.10:1234"))
	if response.Code != http.StatusForbidden {
		t.Fatalf("remote status=%d", response.Code)
	}
}

func TestPublicHandlerReadsPersistedMessages(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, _, err := store.Accept(validEvent(), time.Now()); err != nil {
		t.Fatal(err)
	}
	handler, _ := NewPublicHandler(store)
	request := httptest.NewRequest(http.MethodGet, "/v1/messages?line_id=line-1&limit=10", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Messages []Record `json:"messages"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || len(payload.Messages) != 1 || payload.Messages[0].Body != "hello" {
		t.Fatalf("messages=%+v err=%v", payload.Messages, err)
	}
}

func TestPublicHandlerDeletesExactConversationHistory(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	event := validEvent()
	event.Sender = "+44111"
	if _, _, err := store.Accept(event, time.Now()); err != nil {
		t.Fatal(err)
	}
	handler, _ := NewPublicHandler(store)
	request := httptest.NewRequest(http.MethodDelete, "/v1/messages", bytes.NewBufferString(
		`{"line_id":"line-1","transport":"vowifi","peer":"+44111"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"deleted":1`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestCompatibleProviderWithoutCardIDStillPersistsMessageButCreatesNoNotification(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	providers := mediaauth.NewProviderDirectory()
	if err := providers.Replace(mediaauth.Provider{
		LineID: "line-1", ProviderID: "provider-1", Generation: "generation-1",
		BaseURL: "ws://127.0.0.1:9000", Token: handlerTestToken,
	}); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(providers, store, handlerTestToken)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, messageRequest(t, validEvent(), handlerTestToken, "127.0.0.1:1234"))
	if response.Code != http.StatusNoContent {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	records, err := store.List("line-1", 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%+v err=%v", records, err)
	}
	if sources, err := store.PendingNotificationSources(10); err != nil || len(sources) != 0 {
		t.Fatalf("sources=%+v err=%v", sources, err)
	}
}

func messageRequest(t *testing.T, event Event, token, remote string) *http.Request {
	t.Helper()
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/provider/messages", bytes.NewReader(payload))
	request.RemoteAddr = remote
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	return request
}

func TestClientReusesPooledTransportAndIgnoresProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")

	var newConns atomic.Int64
	var requests atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		response.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	client := Client{URL: server.URL + "/v1/provider/messages", Token: handlerTestToken}
	for i := 0; i < 5; i++ {
		event := validEvent()
		event.EventID = "pool-event-" + string(rune('a'+i))
		if err := client.Report(context.Background(), event); err != nil {
			t.Fatalf("Report #%d failed: %v", i, err)
		}
	}
	if requests.Load() != 5 {
		t.Fatalf("requests=%d, want 5", requests.Load())
	}
	if newConns.Load() != 1 {
		t.Fatalf("new connections=%d, want 1 pooled connection", newConns.Load())
	}
}

func TestClientPreservesCallerHTTPClientAndBlocksRedirects(t *testing.T) {
	redirectServer := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		http.Redirect(response, request, "/other", http.StatusFound)
	}))
	defer redirectServer.Close()

	var usedCustomTransport atomic.Bool
	baseTransport := http.DefaultTransport.(*http.Transport).Clone()
	callerClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			usedCustomTransport.Store(true)
			return baseTransport.RoundTrip(req)
		}),
	}
	client := Client{
		URL:        redirectServer.URL + "/v1/provider/messages",
		Token:      handlerTestToken,
		HTTPClient: callerClient,
	}
	err := client.Report(context.Background(), validEvent())
	if err == nil {
		t.Fatal("expected redirect response to be rejected")
	}
	if !usedCustomTransport.Load() {
		t.Fatal("caller HTTPClient transport was not used")
	}
	if callerClient.CheckRedirect != nil {
		t.Fatal("caller HTTPClient was mutated")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}
