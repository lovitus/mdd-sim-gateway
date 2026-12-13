package atparse

import (
	"reflect"
	"testing"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
)

func TestParseIMSI(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"valid_cimi", "AT+CIMI\r\n454001234567890\r\nOK\r\n", "454001234567890"},
		{"skips_short_digits", "12345\r\n234101234567890\r\n", "234101234567890"},
		{"only_short", "1234567890123\r\nOK\r\n", ""},
		{"empty", "ERROR\r\n", ""},
	} {
		if got := ParseIMSI([]byte(tc.raw)); got != tc.want {
			t.Errorf("%s: ParseIMSI=%q want %q", tc.name, got, tc.want)
		}
	}
}

func TestParseMSISDNs(t *testing.T) {
	raw := "+CNUM: ,\"+85212345678\",145\r\n+CNUM: \"Line 1\",\"+85212345678\",145\r\n+CNUM: ,\"\",145\r\n+CNUM: ,\"+447700900123\",145\r\n"
	want := []string{"+85212345678", "+447700900123"}
	if got := ParseMSISDNs([]byte(raw)); !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseMSISDNs=%v want %v", got, want)
	}
}

func TestParseRegistration(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want agentmodem.RegistrationState
	}{
		{"+CEREG: 2,0\r\n", agentmodem.RegistrationUnregistered},
		{"+CREG: 1\r\n", agentmodem.RegistrationHome},
		{"+CGREG: 2,2\r\n", agentmodem.RegistrationSearching},
		{"+CREG: 2,3\r\n", agentmodem.RegistrationDenied},
		{"+CEREG: 2,5\r\n", agentmodem.RegistrationRoaming},
		{"+CREG: 2,9\r\n", agentmodem.RegistrationUnknown},
		{"OK\r\n", agentmodem.RegistrationUnknown},
	} {
		if got := ParseRegistration([]byte(tc.raw)); got != tc.want {
			t.Errorf("ParseRegistration(%q)=%q want %q", tc.raw, got, tc.want)
		}
	}
}

func TestParseOperator(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		wantID   string
		wantName string
	}{
		{`+COPS: 0,2,"23410",7`, "23410", ""},
		{`+COPS: 0,0,"giffgaff",7`, "", "giffgaff"},
		{`+COPS: 0`, "", ""},
	} {
		id, name := ParseOperator([]byte(tc.raw))
		if id != tc.wantID || name != tc.wantName {
			t.Errorf("ParseOperator(%q)=(%q,%q) want (%q,%q)", tc.raw, id, name, tc.wantID, tc.wantName)
		}
	}
}

func TestParseSignal(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		wantNil bool
		wantVal uint32
	}{
		{"+CSQ: 0,99\r\n", false, 0},
		{"+CSQ: 31,99\r\n", false, 100},
		{"+CSQ: 40,99\r\n", false, 100},
		{"+CSQ: 99,99\r\n", true, 0},
		{"OK\r\n", true, 0},
	} {
		got := ParseSignal([]byte(tc.raw))
		if tc.wantNil {
			if got != nil {
				t.Errorf("ParseSignal(%q)=%d want nil", tc.raw, *got)
			}
			continue
		}
		if got == nil || *got != tc.wantVal {
			t.Errorf("ParseSignal(%q)=%v want %d", tc.raw, got, tc.wantVal)
		}
	}
}

func TestParseRadioAndSMSC(t *testing.T) {
	if got := ParseRadio([]byte("+CFUN: 1\r\n")); got != agentmodem.RadioOn {
		t.Fatalf("ParseRadio(1)=%q", got)
	}
	if got := ParseRadio([]byte("+CFUN: 0\r\n")); got != agentmodem.RadioOff {
		t.Fatalf("ParseRadio(0)=%q", got)
	}
	if got := ParseRadio([]byte("OK\r\n")); got != agentmodem.RadioUnknown {
		t.Fatalf("ParseRadio(OK)=%q", got)
	}
	if got := ParseSMSC([]byte("+CSCA: \"+447785016005\",145\r\n")); got != "+447785016005" {
		t.Fatalf("ParseSMSC=%q", got)
	}
	if got := ParseSMSC([]byte("OK\r\n")); got != "" {
		t.Fatalf("ParseSMSC empty=%q", got)
	}
}

func TestBounded(t *testing.T) {
	if got := Bounded("  hello\xffworld  ", 8); got != "hello?wo" {
		t.Fatalf("Bounded invalid UTF-8=%q", got)
	}
	if got := Bounded("  abc  ", 10); got != "abc" {
		t.Fatalf("Bounded=%q", got)
	}
}
