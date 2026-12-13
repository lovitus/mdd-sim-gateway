package providerfacts

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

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

	client := Client{URL: server.URL + "/v1/provider/facts", Token: testToken}
	now := time.Now().UTC()
	for i := uint64(1); i <= 5; i++ {
		if err := client.Report(context.Background(), readySnapshot("generation-1", i, now)); err != nil {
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
		URL:        redirectServer.URL + "/v1/provider/facts",
		Token:      testToken,
		HTTPClient: callerClient,
	}
	err := client.Report(context.Background(), readySnapshot("generation-1", 1, time.Now().UTC()))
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
