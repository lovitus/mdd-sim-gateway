// Package webrtcendpoint provides MDD's pure-Go (CGO_ENABLED=0) G.711 WebRTC
// audio endpoint built on pion/webrtc/v4. It enforces an explicit G.711-only
// MediaEngine (PCMU/PCMA 8 kHz, zero Opus/CGO), restricted transport/v5.Net
// with fail-closed 4G isolation and OS socket-binding hooks, dual-endpoint
// relay_only IP privacy, M55 challenge-bound RTP audio preflight, bounded
// mid-call ICE restart, and redacting diagnostics.
package webrtcendpoint

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/pion/logging"
)

var (
	reIPv4       = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reIPv6       = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{0,4}:){2,7}[0-9a-f]{0,4}\b`)
	reSDPSecret  = regexp.MustCompile(`(?i)(a=ice-(?:pwd|ufrag):|a=fingerprint:[^\s]+\s+|password=|credential=|raddr\s+)(\S+)`)
	reCandidateL = regexp.MustCompile(`(?i)candidate:[^\r\n]+`)
)

// RedactMessage strips IPv4/IPv6 literals, ICE candidates, ICE passwords,
// fingerprints, and credentials from Pion diagnostic strings so logs never leak
// home/carrier IPs or signaling secrets.
func RedactMessage(msg string) string {
	if msg == "" {
		return ""
	}
	out := reCandidateL.ReplaceAllString(msg, "candidate:<redacted>")
	out = reSDPSecret.ReplaceAllString(out, "${1}<redacted>")
	out = reIPv4.ReplaceAllString(out, "<ip>")
	out = reIPv6.ReplaceAllString(out, "<ip6>")
	return out
}

// RedactingLoggerFactory implements pion/logging.LoggerFactory and scrubs every
// log line through RedactMessage before invoking an optional sink.
type RedactingLoggerFactory struct {
	Sink func(scope, level, message string)
}

// NewRedactingLoggerFactory returns a Pion LoggerFactory that redacts IPs,
// SDP secrets, and ICE candidates. A nil sink discards logs cleanly.
func NewRedactingLoggerFactory(sink func(scope, level, message string)) *RedactingLoggerFactory {
	return &RedactingLoggerFactory{Sink: sink}
}

func (f *RedactingLoggerFactory) NewLogger(scope string) logging.LeveledLogger {
	return &redactingLogger{scope: scope, sink: f.Sink}
}

type redactingLogger struct {
	scope string
	sink  func(scope, level, message string)
}

func (l *redactingLogger) emit(level, msg string) {
	if l == nil || l.sink == nil {
		return
	}
	l.sink(l.scope, level, RedactMessage(strings.TrimSpace(msg)))
}

func (l *redactingLogger) Trace(msg string) { l.emit("TRACE", msg) }
func (l *redactingLogger) Tracef(format string, args ...any) {
	l.emit("TRACE", fmt.Sprintf(format, args...))
}
func (l *redactingLogger) Debug(msg string) { l.emit("DEBUG", msg) }
func (l *redactingLogger) Debugf(format string, args ...any) {
	l.emit("DEBUG", fmt.Sprintf(format, args...))
}
func (l *redactingLogger) Info(msg string) { l.emit("INFO", msg) }
func (l *redactingLogger) Infof(format string, args ...any) {
	l.emit("INFO", fmt.Sprintf(format, args...))
}
func (l *redactingLogger) Warn(msg string) { l.emit("WARN", msg) }
func (l *redactingLogger) Warnf(format string, args ...any) {
	l.emit("WARN", fmt.Sprintf(format, args...))
}
func (l *redactingLogger) Error(msg string) { l.emit("ERROR", msg) }
func (l *redactingLogger) Errorf(format string, args ...any) {
	l.emit("ERROR", fmt.Sprintf(format, args...))
}
