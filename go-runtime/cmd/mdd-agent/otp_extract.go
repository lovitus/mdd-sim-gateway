package main

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Pure-Go RE2 verification-code extractor mirroring Android UiLabels.java
// without PCRE lookbehind/lookahead assertions (which panic in Go regexp).
var (
	reOTPKeyword = regexp.MustCompile(`(?i)(?:验证码|校验码|动态码|动态密码|确认码|安全码|口令|认证码|code|otp|pin|passcode|verification|verify|auth|2fa)`)
	reOTPLabeled = regexp.MustCompile(`(?i)(?:验证码|校验码|动态码|动态密码|确认码|安全码|口令|认证码|verification\s*code|security\s*code|passcode|one[- ]time\s*(?:password|code)|otp|code|pin)\s*(?:is|为|是|:|：|#|-|–)?\s*[\[\(【「"'\s]*([0-9]{4,8})[\]\)】」"'\s]*`)
	reOTPReverse = regexp.MustCompile(`(?i)([0-9]{4,8})\s*(?:is\s+your|为您的|是您的|用于)\s*(?:verification|security|login|sign[- ]?in|otp|one[- ]time|验证|校验|动态|确认|登录)`)
	reOTPDigits  = regexp.MustCompile(`[0-9]{4,8}`)
	reOTPDate    = regexp.MustCompile(`^(?:19|20)[0-9]{2}$`)
	reOTPTime    = regexp.MustCompile(`^[0-2][0-9]:[0-5][0-9]$`)
)

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isDigitOrWordBoundary(s string, start, end int) bool {
	if start > 0 {
		prev, size := utf8.DecodeLastRuneInString(s[:start])
		if unicode.IsDigit(prev) || isASCIILetter(prev) || prev == '+' || prev == '.' {
			return false
		}
		if prev == ':' || prev == '-' {
			if beforeStart := start - size; beforeStart > 0 {
				beforePrev, _ := utf8.DecodeLastRuneInString(s[:beforeStart])
				if unicode.IsDigit(beforePrev) {
					return false
				}
			}
		}
	}
	if end < len(s) {
		next, size := utf8.DecodeRuneInString(s[end:])
		if unicode.IsDigit(next) || isASCIILetter(next) || next == '%' {
			return false
		}
		if (next == '.' || next == ':' || next == '-') && end+size < len(s) {
			afterNext, _ := utf8.DecodeRuneInString(s[end+size:])
			if unicode.IsDigit(afterNext) {
				return false
			}
		}
	}
	return true
}

func isPlausibleOTP(candidate string, full string, start, end int) bool {
	if len(candidate) < 4 || len(candidate) > 8 {
		return false
	}
	if !isDigitOrWordBoundary(full, start, end) {
		return false
	}
	if reOTPDate.MatchString(candidate) {
		// Reject bare calendar years (e.g. 2026) unless immediately adjacent to a strong OTP label.
		if end < len(full) && (full[end] == '-' || full[end] == '/' || strings.HasPrefix(full[end:], "年")) {
			return false
		}
	}
	if start >= 2 && end <= len(full) {
		if reOTPTime.MatchString(full[start:min(len(full), end+3)]) {
			return false
		}
	}
	return true
}

// extractVerificationCode extracts a 4-8 digit OTP / verification code from an
// SMS message body when verification context is present. Returns "" if no
// plausible code is found.
func extractVerificationCode(body string) string {
	text := strings.TrimSpace(body)
	if text == "" {
		return ""
	}
	// 1. Labeled forward pattern: "验证码：123456", "Your verification code is 482910"
	for _, loc := range reOTPLabeled.FindAllStringSubmatchIndex(text, -1) {
		if len(loc) >= 4 && loc[2] >= 0 && loc[3] > loc[2] {
			code := text[loc[2]:loc[3]]
			if isPlausibleOTP(code, text, loc[2], loc[3]) {
				return code
			}
		}
	}
	// 2. Reverse pattern: "123456 is your verification code"
	for _, loc := range reOTPReverse.FindAllStringSubmatchIndex(text, -1) {
		if len(loc) >= 4 && loc[2] >= 0 && loc[3] > loc[2] {
			code := text[loc[2]:loc[3]]
			if isPlausibleOTP(code, text, loc[2], loc[3]) {
				return code
			}
		}
	}
	// 3. Fallback when an OTP keyword exists anywhere in the SMS: prefer 6-digit,
	// then 4-8 digit isolated token.
	if !reOTPKeyword.MatchString(text) {
		return ""
	}
	best := ""
	for _, loc := range reOTPDigits.FindAllStringIndex(text, -1) {
		code := text[loc[0]:loc[1]]
		if !isPlausibleOTP(code, text, loc[0], loc[1]) {
			continue
		}
		if len(code) == 6 {
			return code
		}
		if best == "" {
			best = code
		}
	}
	return best
}
