package pintls

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPinnedClientAcceptsExactSelfSignedCertificateAndRejectsMismatch(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	certificate := server.Certificate().Raw
	fingerprint := sha256.Sum256(certificate)
	client, err := NewHTTPClient(strings.Replace(server.URL, "https://", "wss://", 1)+"/v1/agent/ws", hex.EncodeToString(fingerprint[:]), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.ForceAttemptHTTP2 || transport.TLSNextProto == nil ||
		len(transport.TLSClientConfig.NextProtos) != 1 || transport.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatalf("pinned WSS transport permits HTTP/2: %+v", transport)
	}
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	response, err := client.Do(request)
	if err != nil || response.StatusCode != http.StatusNoContent {
		t.Fatalf("pinned request response=%v err=%v", response, err)
	}
	_ = response.Body.Close()

	wrong := strings.Repeat("00", sha256.Size)
	client, _ = NewHTTPClient(strings.Replace(server.URL, "https://", "wss://", 1)+"/v1/agent/ws", wrong, time.Second)
	_, err = client.Do(request)
	if err == nil {
		t.Fatal("mismatched certificate pin was accepted")
	}
}

func TestPinnedClientRejectsInvalidURLPinAndTimeout(t *testing.T) {
	validPin := strings.Repeat("00", sha256.Size)
	for _, test := range []struct {
		url, pin string
		timeout  time.Duration
	}{
		{"https://example.com:443/path", validPin, time.Second},
		{"wss://example.com/path", validPin, time.Second},
		{"wss://example.com:443/path", "00", time.Second},
		{"wss://example.com:443/path", validPin, 0},
	} {
		if _, err := NewHTTPClient(test.url, test.pin, test.timeout); err == nil {
			t.Fatalf("NewHTTPClient(%q) accepted invalid configuration", test.url)
		}
	}
}

func TestNormalizePinAndParseOriginURL(t *testing.T) {
	upperColon := "AA:BB:CC:DD:" + strings.Repeat("EE:", 27) + "FF"
	got, err := NormalizePin("  " + upperColon + "  ")
	if err != nil {
		t.Fatalf("NormalizePin valid failed: %v", err)
	}
	want := "aabbccdd" + strings.Repeat("ee", 27) + "ff"
	if got != want {
		t.Fatalf("NormalizePin = %q, want %q", got, want)
	}
	for _, bad := range []string{"", "00", strings.Repeat("zz", 32), strings.Repeat("aa", 31)} {
		if _, err := NormalizePin(bad); err == nil {
			t.Fatalf("NormalizePin(%q) unexpectedly succeeded", bad)
		}
	}

	for _, tc := range []struct {
		raw        string
		wantBase   string
		wantOrigin string
		wantSecure bool
		wantErr    bool
	}{
		{"https://gateway.example:8443/path", "https://gateway.example:8443", "https://gateway.example:8443", true, false},
		{"wss://gateway.example:8443/v1/agent/ws", "https://gateway.example:8443", "https://gateway.example:8443", true, false},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080", "http://127.0.0.1:8080", false, false},
		{"ws://127.0.0.1:8080/ws", "http://127.0.0.1:8080", "http://127.0.0.1:8080", false, false},
		{"ftp://gateway.example:21", "", "", false, true},
		{"https://user:pass@gateway.example:8443", "", "", false, true},
		{"not-a-url", "", "", false, true},
	} {
		base, origin, secure, err := ParseOriginURL(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseOriginURL(%q) err=%v wantErr=%v", tc.raw, err, tc.wantErr)
		}
		if base != tc.wantBase || origin != tc.wantOrigin || secure != tc.wantSecure {
			t.Fatalf("ParseOriginURL(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, base, origin, secure, tc.wantBase, tc.wantOrigin, tc.wantSecure)
		}
	}
}

func TestNewOriginHTTPClient(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/ok", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	fp := sha256.Sum256(server.Certificate().Raw)
	pin := hex.EncodeToString(fp[:])
	wssURL := strings.Replace(server.URL, "https://", "wss://", 1) + "/v1/agent/ws"

	client, base, origin, secure, err := NewOriginHTTPClient(wssURL, "pin", pin, 2*time.Second)
	if err != nil {
		t.Fatalf("NewOriginHTTPClient valid pin failed: %v", err)
	}
	if base != server.URL || origin != server.URL || !secure {
		t.Fatalf("parsed=(%q, %q, %v), want (%q, %q, true)", base, origin, secure, server.URL, server.URL)
	}
	if client.Timeout != 0 {
		t.Fatalf("client.Timeout = %v, want 0 so WebSockets outlive dial timeout", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.TLSHandshakeTimeout != 2*time.Second || tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil {
		t.Fatalf("unexpected transport config: %+v", tr)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base, nil)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("pinned Do err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	redirReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/redirect", nil)
	if _, err := client.Do(redirReq); err == nil {
		t.Fatal("expected redirect refusal")
	}

	// Invalid pin must still return parsed URL metadata.
	badClient, badBase, badOrigin, badSecure, err := NewOriginHTTPClient(wssURL, "pin", "invalid", time.Second)
	if err == nil || badClient != nil {
		t.Fatalf("expected error and nil client on bad pin, got client=%v err=%v", badClient, err)
	}
	if badBase != server.URL || badOrigin != server.URL || !badSecure {
		t.Fatalf("bad pin should still return parsed metadata, got (%q, %q, %v)", badBase, badOrigin, badSecure)
	}

	// System mode rejects pin.
	if _, _, _, _, err := NewOriginHTTPClient(wssURL, "system", pin, time.Second); err == nil {
		t.Fatal("system mode accepted pin")
	}

	// Plain HTTP leaves TLSClientConfig nil.
	plainClient, plainBase, plainOrigin, plainSecure, err := NewOriginHTTPClient("http://127.0.0.1:8080/test", "", "", 0)
	if err != nil {
		t.Fatalf("plain NewOriginHTTPClient failed: %v", err)
	}
	if plainBase != "http://127.0.0.1:8080" || plainOrigin != "http://127.0.0.1:8080" || plainSecure {
		t.Fatalf("plain parsed=(%q, %q, %v)", plainBase, plainOrigin, plainSecure)
	}
	if ptr, ok := plainClient.Transport.(*http.Transport); !ok || ptr.TLSClientConfig != nil {
		t.Fatalf("plain client should have nil TLSClientConfig, got %+v", plainClient.Transport)
	}
}
