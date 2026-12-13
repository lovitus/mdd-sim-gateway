package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeStrictJSONPreservesMaxBytesErrorOnTrailingOverflow(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "trailing_whitespace_exceeds_max_bytes",
			body: `{"name":"ok"}` + strings.Repeat(" ", 64),
		},
		{
			name: "trailing_json_exceeds_max_bytes",
			body: `{"name":"ok"}` + `{"name":"` + strings.Repeat("x", 64) + `"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			var dst payload
			err := DecodeStrictJSONContentType(httptest.NewRecorder(), req, 32, &dst)
			var tooLarge *http.MaxBytesError
			if !errors.As(err, &tooLarge) {
				t.Fatalf("DecodeStrictJSONContentType err = %v (%T), want *http.MaxBytesError", err, err)
			}
		})
	}
}
