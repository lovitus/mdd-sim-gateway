package redactedlog

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestRedactStringTableDriven(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		required  []string
	}{
		{
			name:      "ICCID labeled and bare",
			input:     "card detected iccid=8944100000000001234 bare=8986000000000005678",
			forbidden: []string{"894410000000000", "898600000000000"},
			required:  []string{"iccid=****1234", "****5678"},
		},
		{
			name:      "IMSI and IMEI",
			input:     "imsi: 234100000009876 imei=867530900004321",
			forbidden: []string{"23410000000", "86753090000"},
			required:  []string{"****9876", "****4321"},
		},
		{
			name:      "EID",
			input:     "euicc eid=89049032001001234500012345679988 ready",
			forbidden: []string{"8904903200100123450001234567"},
			required:  []string{"eid=****9988"},
		},
		{
			name:      "MSISDN E164 and 00 prefix",
			input:     "dialing msisdn=+447700901234 fallback 00447700905678",
			forbidden: []string{"+44770090", "0044770090"},
			required:  []string{"****1234", "****5678"},
		},
		{
			name:      "Bearer and API tokens",
			input:     "Authorization: Bearer mdd_secret_token_abcd1234 api_key=\"key_secret_9876\" control_token=0123456789abcdef0123456789abef99",
			forbidden: []string{"mdd_secret_token_", "key_secret_", "0123456789abcdef0123456789ab"},
			required:  []string{"Bearer ****1234", "****9876", "****ef99"},
		},
		{
			name:      "PIN PUK and password fully masked",
			input:     "unlock failed pin=2468 puk=12345678 password=\"hunter2\"",
			forbidden: []string{"2468", "12345678", "hunter2"},
			required:  []string{"pin=****", "puk=****", "password=\"****\""},
		},
		{
			name:      "SIP and TEL URIs",
			input:     "From: <sip:+447700901122@ims.mnc010.mcc234.3gppnetwork.org>;tag=1 To: tel:+447700903344",
			forbidden: []string{"+447700901122", "+447700903344"},
			required:  []string{"sip:****1122@ims.mnc010.mcc234.3gppnetwork.org", "tel:****3344"},
		},
		{
			name:      "JSON encoded secrets and identities",
			input:     `{"pin":"2468","password":"hunter2","token":"tok_secret_1234","x-mdd-csrf-token":"csrf999","iccid":"8944100000000001234","authorization":"Bearer auth_tok_5678"}`,
			forbidden: []string{"2468", "hunter2", "tok_secret_", "csrf999", "894410000000000", "auth_tok_"},
			required:  []string{`"pin":"****"`, `"password":"****"`, `"token":"****1234"`, `"x-mdd-csrf-token":"****"`, `"iccid":"****1234"`, `"Bearer ****5678"`},
		},
		{
			name:      "URL userinfo credentials",
			input:     "connecting https://operator:supersecret99@core.example:8443/api and wss://tokuser:tokpass@gw.example/ws",
			forbidden: []string{"operator", "supersecret99", "tokuser", "tokpass"},
			required:  []string{"https://****@core.example:8443/api", "wss://****@gw.example/ws"},
		},
		{
			name:      "23 to 31 digit numbers",
			input:     "trace id24=123456789012345678901234 id31=9876543210987654321098765432109",
			forbidden: []string{"12345678901234567890", "987654321098765432109876543"},
			required:  []string{"****1234", "****2109"},
		},
		{
			name:      "preserves timestamps and ports",
			input:     "2026/12/13 10:15:30.123456 connected wss://gateway:8443/v1/agent/ws",
			forbidden: []string{},
			required:  []string{"2026/12/13 10:15:30.123456", ":8443"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactString(tc.input)
			for _, bad := range tc.forbidden {
				if strings.Contains(got, bad) {
					t.Fatalf("RedactString(%q) leaked %q in %q", tc.input, bad, got)
				}
			}
			for _, want := range tc.required {
				if !strings.Contains(got, want) {
					t.Fatalf("RedactString(%q) missing %q in %q", tc.input, want, got)
				}
			}
		})
	}
}

func TestBufferRingBoundMultilineAndConcurrency(t *testing.T) {
	buf := New(5)
	_, err := buf.Write([]byte("first iccid=8944100000000000001\nsecond pin=9876\n"))
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	for i := 0; i < 8; i++ {
		_, _ = fmt.Fprintf(buf, "line-%d token=secret_tok_%04d\n", i, i)
	}
	lines := buf.Lines(0)
	if len(lines) != 5 {
		t.Fatalf("Lines len = %d, want 5", len(lines))
	}
	if !strings.HasPrefix(lines[0], "line-3 ") || !strings.HasPrefix(lines[4], "line-7 ") {
		t.Fatalf("unexpected ring window: %v", lines)
	}
	for _, l := range lines {
		if strings.Contains(l, "secret_tok_") {
			t.Fatalf("unredacted token in ring: %q", l)
		}
	}
	if limited := buf.Lines(2); len(limited) != 2 || !strings.HasPrefix(limited[0], "line-6 ") {
		t.Fatalf("Lines(2) = %v, want last 2", limited)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_, _ = fmt.Fprintf(buf, "g=%d i=%d msisdn=+44770090%04d\n", id, i, i)
				_ = buf.Lines(3)
			}
		}(g)
	}
	wg.Wait()
	if got := len(buf.Lines(100)); got != 5 {
		t.Fatalf("post-concurrency len = %d, want 5", got)
	}
}
