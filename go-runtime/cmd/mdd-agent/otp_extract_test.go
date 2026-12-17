package main

import "testing"

func TestExtractVerificationCode(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "chinese labeled 6-digit",
			body: "【某银行】您的登录验证码：482910，5分钟内有效，请勿泄露。",
			want: "482910",
		},
		{
			name: "chinese bracketed labeled",
			body: "【平台】动态密码为【903142】，用于本次安全校验。",
			want: "903142",
		},
		{
			name: "english labeled 6-digit",
			body: "Your verification code is 739204. Do not share it with anyone.",
			want: "739204",
		},
		{
			name: "english reverse phrasing",
			body: "581290 is your security code for signing in.",
			want: "581290",
		},
		{
			name: "english 4-digit pin",
			body: "Use PIN: 4912 to confirm your request.",
			want: "4912",
		},
		{
			name: "english 8-digit otp",
			body: "One-time passcode: 88271645",
			want: "88271645",
		},
		{
			name: "keyword fallback prefers 6-digit over 4-digit year",
			body: "2026年提醒：请使用以下验证码完成验证 615293",
			want: "615293",
		},
		{
			name: "no keyword plain prose rejected",
			body: "Order 482910 has shipped and will arrive tomorrow at 14:30.",
			want: "",
		},
		{
			name: "phone number not mistaken for otp",
			body: "Verification failed. Please call +447700900123 for support.",
			want: "",
		},
		{
			name: "timestamp not mistaken for otp",
			body: "Your login verification occurred at 12:34 UTC.",
			want: "",
		},
		{
			name: "calendar year rejected",
			body: "Your verification policy was updated in 2026-05-01.",
			want: "",
		},
		{
			name: "iccid rejected",
			body: "SIM verification active for ICCID 8944300000000000001.",
			want: "",
		},
		{
			name: "decimal price rejected",
			body: "Verification charge of 1999.00 will be refunded.",
			want: "",
		},
		{
			name: "empty body",
			body: "   ",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractVerificationCode(tc.body)
			if got != tc.want {
				t.Fatalf("extractVerificationCode(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}
