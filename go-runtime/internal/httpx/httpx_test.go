package httpx

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteJSONAndErrorCode(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("ETag", `"7"`)
	WriteErrorCode(rec, http.StatusConflict, "line_active")

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("ETag"); got != `"7"` {
		t.Fatalf("ETag lost: %q", got)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["code"] != "line_active" {
		t.Fatalf("body = %q err=%v", rec.Body.String(), err)
	}
}

func TestDecodeStrictJSONAndContentType(t *testing.T) {
	type sample struct {
		Name string `json:"name"`
	}
	for _, tc := range []struct {
		name        string
		contentType string
		body        string
		maxBytes    int64
		requireCT   bool
		wantErr     error
		wantAnyErr  bool
		wantName    string
	}{
		{name: "valid_without_ct", body: `{"name":"ok"}`, maxBytes: 128, wantName: "ok"},
		{name: "valid_with_ct_charset", contentType: "application/json; charset=utf-8", body: `{"name":"ok"}`, maxBytes: 128, requireCT: true, wantName: "ok"},
		{name: "missing_ct_rejected", body: `{"name":"ok"}`, maxBytes: 128, requireCT: true, wantErr: ErrUnsupportedMediaType},
		{name: "wrong_ct_rejected", contentType: "text/plain", body: `{"name":"ok"}`, maxBytes: 128, requireCT: true, wantErr: ErrUnsupportedMediaType},
		{name: "empty_body", body: "", maxBytes: 128, wantErr: io.EOF},
		{name: "unknown_field", body: `{"name":"ok","extra":1}`, maxBytes: 128, wantAnyErr: true},
		{name: "trailing_json", body: `{"name":"ok"}{"name":"two"}`, maxBytes: 128, wantAnyErr: true},
		{name: "oversized", body: `{"name":"` + strings.Repeat("a", 64) + `"}`, maxBytes: 16, wantAnyErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			var dst sample
			var err error
			if tc.requireCT {
				err = DecodeStrictJSONContentType(rec, req, tc.maxBytes, &dst)
			} else {
				err = DecodeStrictJSON(rec, req, tc.maxBytes, &dst)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.wantAnyErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil || dst.Name != tc.wantName {
				t.Fatalf("dst=%+v err=%v", dst, err)
			}
		})
	}
}

func TestETagOriginLoopbackAndAuthHelpers(t *testing.T) {
	if got := FormatETag(42); got != `"42"` {
		t.Fatalf("FormatETag = %q", got)
	}
	for _, tc := range []struct {
		header  string
		want    uint64
		wantErr bool
	}{
		{`"42"`, 42, false},
		{`  "0"  `, 0, false},
		{`W/"42"`, 0, true},
		{`42`, 0, true},
		{`""`, 0, true},
		{`"-1"`, 0, true},
		{`"1"2"`, 0, true},
	} {
		got, err := ParseETagRevision(tc.header)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("ParseETagRevision(%q) = (%d, %v), want (%d, err=%t)", tc.header, got, err, tc.want, tc.wantErr)
		}
	}

	for _, tc := range []struct {
		host   string
		origin string
		want   bool
	}{
		{"example.com:8443", "", true},
		{"example.com:8443", "https://EXAMPLE.COM:8443", true},
		{"example.com:8443", "https://evil.com:8443", false},
		{"example.com:8443", "not a url", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "https://"+tc.host+"/ws", nil)
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if got := SameOrigin(req); got != tc.want {
			t.Errorf("SameOrigin(%q, %q) = %t, want %t", tc.host, tc.origin, got, tc.want)
		}
	}

	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:12345", true},
		{"[::1]:12345", true},
		{"192.0.2.1:12345", false},
		{"localhost:12345", false},
		{"127.0.0.1", false},
	} {
		if got := IsLoopbackRemote(tc.addr); got != tc.want {
			t.Errorf("IsLoopbackRemote(%q) = %t, want %t", tc.addr, got, tc.want)
		}
	}

	if !SecureEqual("secret", "secret") || SecureEqual("secret", "secre") {
		t.Fatal("SecureEqual mismatch")
	}
	if !ConstantTimeBearerMatch("Bearer tok-123", "tok-123") ||
		ConstantTimeBearerMatch("Bearer tok-123", "") ||
		ConstantTimeBearerMatch("Basic tok-123", "tok-123") ||
		ConstantTimeBearerMatch("Bearer wrong", "tok-123") {
		t.Fatal("ConstantTimeBearerMatch failure")
	}
	hash := sha256.Sum256([]byte("tok-123"))
	if !ConstantTimeBearerHashMatch("Bearer tok-123", hash) || ConstantTimeBearerHashMatch("Bearer bad", hash) {
		t.Fatal("ConstantTimeBearerHashMatch failure")
	}
}

func TestIDAndCardIDHelpers(t *testing.T) {
	id, err := RandomHexID("op-", 16)
	if err != nil || !strings.HasPrefix(id, "op-") || len(id) != 35 {
		t.Fatalf("RandomHexID = %q err=%v", id, err)
	}
	if _, err := RandomHexID("op-", 0); err == nil {
		t.Fatal("expected error for 0-byte RandomHexID")
	}
	if !ValidID("line-1", 64) || ValidID("", 64) || ValidID("a b", 64) || ValidID("abc", 2) {
		t.Fatal("ValidID check failed")
	}
	if !ValidSafeID("abc_1.2:3-4", 64) || ValidSafeID("a/b", 64) || ValidSafeID("", 64) {
		t.Fatal("ValidSafeID check failed")
	}
	if !ValidCardID("8944100000000000001", 4, 32) || ValidCardID("123", 4, 32) || ValidCardID("8944abcd", 4, 32) {
		t.Fatal("ValidCardID check failed")
	}
}
