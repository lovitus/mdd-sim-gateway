// Package httpx provides shared, dependency-free HTTP, JSON, ETag, and
// constant-time authentication helpers for internal go-runtime packages.
package httpx

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ErrUnsupportedMediaType is returned by DecodeStrictJSONContentType when the
// request Content-Type header is not application/json.
var ErrUnsupportedMediaType = errors.New("unsupported media type")

// WriteJSON writes status, standard JSON/security response headers, and JSON-encodes value.
func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// WriteErrorCode writes a JSON error payload {"code": code} with standard headers.
func WriteErrorCode(w http.ResponseWriter, status int, code string) {
	WriteJSON(w, status, map[string]string{"code": code})
}

// DecodeStrictJSON reads at most maxBytes from r.Body, rejects unknown fields,
// and requires exactly one non-empty JSON value.
func DecodeStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r == nil || r.Body == nil {
		return errors.New("empty JSON request body")
	}
	body := io.Reader(r.Body)
	if maxBytes > 0 {
		body = http.MaxBytesReader(w, r.Body, maxBytes)
	}
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// DecodeStrictJSONContentType verifies Content-Type is application/json
// (returning ErrUnsupportedMediaType otherwise) before calling DecodeStrictJSON.
func DecodeStrictJSONContentType(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r == nil {
		return errors.New("nil HTTP request")
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return ErrUnsupportedMediaType
	}
	return DecodeStrictJSON(w, r, maxBytes, dst)
}

// FormatETag formats a numeric revision as a strong HTTP ETag header value.
func FormatETag(rev uint64) string {
	return `"` + strconv.FormatUint(rev, 10) + `"`
}

// ParseETagRevision parses a strong quoted integer ETag (e.g. If-Match header).
func ParseETagRevision(headerValue string) (uint64, error) {
	value := strings.TrimSpace(headerValue)
	if len(value) < 3 || value[0] != '"' || value[len(value)-1] != '"' {
		return 0, errors.New("invalid ETag revision")
	}
	return strconv.ParseUint(value[1:len(value)-1], 10, 64)
}

// SameOrigin returns true if the request has no Origin header or its Origin host
// matches r.Host case-insensitively.
func SameOrigin(r *http.Request) bool {
	if r == nil {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host != "" && strings.EqualFold(parsed.Host, r.Host)
}

// IsLoopbackRemote reports whether remoteAddr (host:port) is a literal loopback IP.
func IsLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SecureEqual compares two strings in constant time via SHA-256 digests so
// string lengths are not leaked by timing.
func SecureEqual(a, b string) bool {
	ah := sha256.Sum256([]byte(a))
	bh := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ah[:], bh[:]) == 1
}

// ConstantTimeBearerMatch checks that headerValue is a "Bearer <token>" header
// whose token matches expectedToken in constant time. Empty expectedToken fails closed.
func ConstantTimeBearerMatch(headerValue, expectedToken string) bool {
	if expectedToken == "" {
		return false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(headerValue, prefix) {
		return false
	}
	return SecureEqual(headerValue[len(prefix):], expectedToken)
}

// ConstantTimeBearerHashMatch checks that headerValue is a "Bearer <token>"
// header whose SHA-256 digest matches expectedHash in constant time.
func ConstantTimeBearerHashMatch(headerValue string, expectedHash [sha256.Size]byte) bool {
	const prefix = "Bearer "
	if !strings.HasPrefix(headerValue, prefix) {
		return false
	}
	presented := sha256.Sum256([]byte(headerValue[len(prefix):]))
	return subtle.ConstantTimeCompare(presented[:], expectedHash[:]) == 1
}

// RandomHexID returns prefix followed by nBytes of cryptographically random hex.
func RandomHexID(prefix string, nBytes int) (string, error) {
	if nBytes <= 0 {
		return "", errors.New("random ID byte length must be positive")
	}
	raw := make([]byte, nBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw), nil
}

// ValidID checks that value is non-empty, within maxLen bytes, and contains no
// whitespace or ASCII control characters.
func ValidID(value string, maxLen int) bool {
	if len(value) < 1 || len(value) > maxLen {
		return false
	}
	for _, ch := range value {
		if ch <= 0x20 || ch == 0x7f {
			return false
		}
	}
	return true
}

// ValidSafeID checks that value (after TrimSpace) is 1..maxLen characters drawn
// strictly from ASCII letters, digits, and "-_.:".
func ValidSafeID(value string, maxLen int) bool {
	value = strings.TrimSpace(value)
	if len(value) < 1 || len(value) > maxLen {
		return false
	}
	for _, ch := range value {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' ||
			ch >= '0' && ch <= '9' || strings.ContainsRune("-_.:", ch) {
			continue
		}
		return false
	}
	return true
}

// ValidCardID checks that value (after TrimSpace) consists of minLen..maxLen ASCII digits.
func ValidCardID(value string, minLen, maxLen int) bool {
	value = strings.TrimSpace(value)
	if len(value) < minLen || len(value) > maxLen {
		return false
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}
