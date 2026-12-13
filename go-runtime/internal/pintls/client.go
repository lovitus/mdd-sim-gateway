// Package pintls constructs HTTPS/WSS clients that authenticate one exact
// SHA-256 certificate fingerprint, including self-signed MDD deployments.
package pintls

import (
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewHTTPClient builds an HTTP client pinned to one exact SHA-256 leaf certificate fingerprint.
func NewHTTPClient(rawURL, fingerprint string, timeout time.Duration) (*http.Client, error) {
	return NewPolicyHTTPClient(rawURL, "pin", fingerprint, timeout)
}

// NormalizePin validates and canonicalizes a SHA-256 TLS certificate fingerprint
// into lowercase 64-character hexadecimal.
func NormalizePin(value string) (string, error) {
	clean := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), ":", ""))
	if len(clean) != sha256.Size*2 {
		return "", errors.New("TLS fingerprint must contain exactly 32 SHA-256 bytes")
	}
	if _, err := hex.DecodeString(clean); err != nil {
		return "", errors.New("TLS fingerprint must contain valid hexadecimal")
	}
	return clean, nil
}

// ParseOriginURL parses an http/https/ws/wss endpoint URL and returns its canonical
// HTTP(S) base URL, Origin header value, and whether TLS is required.
func ParseOriginURL(rawURL string) (baseOrWSURL string, origin string, secure bool, err error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.User != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return "", "", false, errors.New("invalid server URL")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https", "wss":
		origin = "https://" + parsed.Host
		return origin, origin, true, nil
	case "http", "ws":
		origin = "http://" + parsed.Host
		return origin, origin, false, nil
	default:
		return "", "", false, errors.New("URL scheme must be https, wss, http, or ws")
	}
}

// NewTLSConfig builds a TLS 1.2+ HTTP/1.1 tls.Config for either "system" trust
// or exact leaf-certificate SHA-256 pinning ("" or "pin").
func NewTLSConfig(mode, pin string) (*tls.Config, error) {
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
	switch strings.TrimSpace(mode) {
	case "system":
		if strings.TrimSpace(pin) != "" {
			return nil, errors.New("system TLS mode cannot also contain a certificate pin")
		}
	case "", "pin":
		expected, err := normalizeFingerprint(pin)
		if err != nil {
			return nil, err
		}
		tlsConfig.InsecureSkipVerify = true // #nosec G402 -- exact leaf certificate verification below.
		tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("TLS peer supplied no certificate")
			}
			actual := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(actual[:], expected) != 1 {
				return errors.New("TLS certificate fingerprint mismatch")
			}
			return nil
		}
	default:
		return nil, errors.New("TLS mode must be system or pin")
	}
	return tlsConfig, nil
}

// NewOriginHTTPClient parses rawURL and builds an HTTP/1.1 client suitable for both
// REST calls and long-lived WebSocket upgrades (http.Client.Timeout is 0; timeout
// bounds DialContext and TLSHandshakeTimeout). Parsed URL metadata is returned even
// if NewTLSConfig fails due to an invalid pin or mode.
func NewOriginHTTPClient(rawURL, mode, pin string, timeout time.Duration) (client *http.Client, baseOrWSURL string, origin string, secure bool, err error) {
	baseOrWSURL, origin, secure, err = ParseOriginURL(rawURL)
	if err != nil {
		return nil, "", "", false, err
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	redirectRefused := func(*http.Request, []*http.Request) error {
		return errors.New("endpoint redirect refused")
	}
	if !secure {
		return &http.Client{
			Transport: &http.Transport{
				DialContext:       dialer.DialContext,
				ForceAttemptHTTP2: false,
			},
			CheckRedirect: redirectRefused,
		}, baseOrWSURL, origin, false, nil
	}
	tlsConfig, err := NewTLSConfig(mode, pin)
	if err != nil {
		return nil, baseOrWSURL, origin, true, err
	}
	transport := &http.Transport{
		TLSClientConfig:     tlsConfig,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: timeout,
		ForceAttemptHTTP2:   false,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: redirectRefused,
	}, baseOrWSURL, origin, true, nil
}

// Empty mode retains the legacy exact-pin contract, never system fallback.
func NewPolicyHTTPClient(rawURL, mode, fingerprint string, timeout time.Duration) (*http.Client, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme != "wss" || parsed.User != nil || parsed.Hostname() == "" || parsed.Port() == "" ||
		parsed.Path == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("pinned TLS client requires an exact wss URL")
	}
	if timeout <= 0 || timeout > time.Minute {
		return nil, errors.New("pinned TLS timeout must be between zero and one minute")
	}
	tlsConfig, err := NewTLSConfig(mode, fingerprint)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		TLSClientConfig:     tlsConfig,
		DialContext:         (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: timeout,
		ForceAttemptHTTP2:   false,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("Agent endpoint redirect refused")
	}}, nil
}

func normalizeFingerprint(value string) ([]byte, error) {
	normalized, err := NormalizePin(value)
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(normalized)
}
