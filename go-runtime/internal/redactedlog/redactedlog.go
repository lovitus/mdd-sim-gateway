// Package redactedlog provides a bounded, thread-safe in-memory rolling log
// buffer with suffix-only redaction for telecom identifiers and credentials.
// It performs zero disk or bbolt writes.
package redactedlog

import (
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	DefaultCapacity     = 500
	maxPendingLineBytes = 8192
)

var (
	bearerHeaderPattern      = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+("[^"]+"|'[^']+'|[^\s,;}"'\]]+)`)
	urlUserInfoPattern       = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/@\s"']+)@`)
	secretAssignPattern      = regexp.MustCompile(`(?i)\b(pin|puk|password|passwd|secret|x-mdd-csrf-token|mdd_session|csrf)(["']?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&}\]]+)`)
	tokenAssignPattern       = regexp.MustCompile(`(?i)\b([a-z0-9_-]*token|api[_-]?key|authorization)(["']?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&}\]]+)`)
	labeledIdentityPattern   = regexp.MustCompile(`(?i)\b(iccid|imsi|msisdn|imei|imeisv|eid|supi|suci)(["']?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	sipURIIdentityPattern    = regexp.MustCompile(`(?i)\b(sips?|tel):([^@;>,\s]+)(@[^;>,\s]+)?`)
	internationalPhoneRegexp = regexp.MustCompile(`(?:\+|00)[1-9][0-9 ()-]{5,}[0-9]`)
	longHexTokenPattern      = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
	longDigitPattern         = regexp.MustCompile(`\b[0-9]{7,}\b`)
)

// Entry represents one redacted log line captured in memory.
type Entry struct {
	Time time.Time `json:"time"`
	Line string    `json:"line"`
}

// Buffer is a bounded in-memory ring buffer implementing io.Writer.
type Buffer struct {
	mu        sync.Mutex
	capacity  int
	entries   []Entry
	head      int
	count     int
	pending   strings.Builder
	pendingAt time.Time
}

// New creates a bounded in-memory ring buffer with the given line capacity.
func New(capacity int) *Buffer {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	return &Buffer{
		capacity: capacity,
		entries:  make([]Entry, capacity),
	}
}

var defaultBuffer = New(DefaultCapacity)

// Default returns the process-wide bounded redacted log buffer.
func Default() *Buffer {
	return defaultBuffer
}

// RedactString masks sensitive telecom identifiers and credentials using
// suffix-only masking (****1234) where correlation is helpful, and full
// masking (****) for PINs, passwords, and short secrets.
func RedactString(value string) string {
	if value == "" {
		return value
	}
	value = bearerHeaderPattern.ReplaceAllStringFunc(value, func(match string) string {
		parts := bearerHeaderPattern.FindStringSubmatch(match)
		if len(parts) != 3 {
			return "Bearer ****"
		}
		return parts[1] + " " + maskPreservingQuotes(parts[2], true)
	})
	value = urlUserInfoPattern.ReplaceAllString(value, "${1}****@")
	value = secretAssignPattern.ReplaceAllStringFunc(value, func(match string) string {
		parts := secretAssignPattern.FindStringSubmatch(match)
		if len(parts) != 4 {
			return "****"
		}
		return parts[1] + parts[2] + maskPreservingQuotes(parts[3], false)
	})
	value = tokenAssignPattern.ReplaceAllStringFunc(value, func(match string) string {
		parts := tokenAssignPattern.FindStringSubmatch(match)
		if len(parts) != 4 {
			return "****"
		}
		unquoted := strings.ToLower(strings.TrimSpace(strings.Trim(parts[3], `"'`)))
		if strings.EqualFold(parts[1], "authorization") &&
			(unquoted == "bearer" || unquoted == "basic" || strings.HasPrefix(unquoted, "bearer ") || strings.HasPrefix(unquoted, "basic ")) {
			return match
		}
		return parts[1] + parts[2] + maskPreservingQuotes(parts[3], true)
	})
	value = labeledIdentityPattern.ReplaceAllStringFunc(value, func(match string) string {
		parts := labeledIdentityPattern.FindStringSubmatch(match)
		if len(parts) != 4 {
			return "****"
		}
		return parts[1] + parts[2] + maskPreservingQuotes(parts[3], true)
	})
	value = sipURIIdentityPattern.ReplaceAllStringFunc(value, func(match string) string {
		parts := sipURIIdentityPattern.FindStringSubmatch(match)
		if len(parts) < 3 {
			return "****"
		}
		domain := ""
		if len(parts) > 3 {
			domain = parts[3]
		}
		return parts[1] + ":" + maskSuffix(parts[2]) + domain
	})
	value = internationalPhoneRegexp.ReplaceAllStringFunc(value, maskSuffix)
	value = longHexTokenPattern.ReplaceAllStringFunc(value, maskSuffix)
	return longDigitPattern.ReplaceAllStringFunc(value, maskSuffix)
}

func maskPreservingQuotes(raw string, allowSuffix bool) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && ((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
		quote := string(trimmed[0])
		inner := trimmed[1 : len(trimmed)-1]
		if !allowSuffix {
			return quote + "****" + quote
		}
		return quote + maskSuffix(inner) + quote
	}
	if !allowSuffix {
		return "****"
	}
	return maskSuffix(trimmed)
}

func maskSuffix(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "****") {
		if value == "" {
			return "****"
		}
		return value
	}
	// Prefer trailing 4 digits if any digits exist near the end, else trailing 4 alphanumerics.
	runes := []rune(value)
	var tail []rune
	for i := len(runes) - 1; i >= 0 && len(tail) < 4; i-- {
		r := runes[i]
		if unicode.IsDigit(r) || unicode.IsLetter(r) {
			tail = append(tail, r)
		}
	}
	if len(runes) < 8 || len(tail) < 4 {
		return "****"
	}
	for l, r := 0, len(tail)-1; l < r; l, r = l+1, r-1 {
		tail[l], tail[r] = tail[r], tail[l]
	}
	return "****" + string(tail)
}

func (b *Buffer) Write(p []byte) (int, error) {
	if b == nil || len(p) == 0 {
		return len(p), nil
	}
	now := time.Now().UTC()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending.Len() == 0 {
		b.pendingAt = now
	}
	b.pending.Write(p)
	text := b.pending.String()
	for {
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(text[:idx], "\r")
		b.appendLineLocked(b.pendingAt, line)
		text = text[idx+1:]
		b.pendingAt = now
	}
	b.pending.Reset()
	if len(text) > maxPendingLineBytes {
		b.appendLineLocked(now, text)
	} else if text != "" {
		b.pending.WriteString(text)
	}
	return len(p), nil
}

func (b *Buffer) appendLineLocked(ts time.Time, line string) {
	line = strings.TrimSpace(strings.ToValidUTF8(line, "?"))
	if line == "" {
		return
	}
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	b.entries[b.head] = Entry{Time: ts, Line: RedactString(line)}
	b.head = (b.head + 1) % b.capacity
	if b.count < b.capacity {
		b.count++
	}
}

// Entries returns up to limit entries in chronological order (oldest to newest).
func (b *Buffer) Entries(limit int) []Entry {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	hasPending := b.pending.Len() > 0
	total := b.count
	if hasPending {
		total++
	}
	if total == 0 {
		return nil
	}
	n := total
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]Entry, 0, n)
	ringTake := n
	if hasPending && ringTake > b.count {
		ringTake = b.count
	} else if hasPending && ringTake == n {
		ringTake = n - 1
	}
	start := (b.head - ringTake + b.capacity) % b.capacity
	for i := 0; i < ringTake; i++ {
		out = append(out, b.entries[(start+i)%b.capacity])
	}
	if hasPending && len(out) < n {
		pendingLine := strings.TrimSpace(strings.ToValidUTF8(strings.TrimRight(b.pending.String(), "\r"), "?"))
		if pendingLine != "" {
			out = append(out, Entry{Time: b.pendingAt, Line: RedactString(pendingLine)})
		}
	}
	return out
}

// Lines returns up to limit redacted log lines in chronological order.
func (b *Buffer) Lines(limit int) []string {
	entries := b.Entries(limit)
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Line
	}
	return out
}

// Clear resets the ring buffer.
func (b *Buffer) Clear() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.head = 0
	b.count = 0
	b.pending.Reset()
	clear(b.entries)
	b.mu.Unlock()
}
