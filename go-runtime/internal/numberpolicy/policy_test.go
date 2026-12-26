package numberpolicy

import (
	"errors"
	"testing"
)

func TestEvaluateNANPAndCountrySeparation(t *testing.T) {
	usOnly := Policy{AllowedCountries: []string{"US"}}

	cases := []struct {
		name        string
		policy      Policy
		dest        string
		wantAllowed bool
		wantReason  string
		wantCountry string
		wantClass   NumberClass
		wantE164    string
	}{
		{
			name:        "US geographic allowed",
			policy:      usOnly,
			dest:        "+1 (415) 555-0199",
			wantAllowed: true,
			wantCountry: "US",
			wantClass:   ClassE164Standard,
			wantE164:    "+14155550199",
		},
		{
			name:        "00 international prefix normalized to US",
			policy:      usOnly,
			dest:        "0014155550199",
			wantAllowed: true,
			wantCountry: "US",
			wantClass:   ClassE164Standard,
			wantE164:    "+14155550199",
		},
		{
			name:        "Canada NPA denied by US-only policy",
			policy:      usOnly,
			dest:        "+1 416 555 0100",
			wantAllowed: false,
			wantReason:  ReasonCountryDenied,
			wantCountry: "CA",
			wantClass:   ClassE164Standard,
			wantE164:    "+14165550100",
		},
		{
			name:        "Jamaica NPA denied by US-only policy",
			policy:      usOnly,
			dest:        "+1-876-555-0100",
			wantAllowed: false,
			wantReason:  ReasonCountryDenied,
			wantCountry: "JM",
			wantClass:   ClassE164Standard,
			wantE164:    "+18765550100",
		},
		{
			name:        "Puerto Rico NPA classified as PR",
			policy:      Policy{AllowedCountries: []string{"PR"}},
			dest:        "+1-787-555-0100",
			wantAllowed: true,
			wantCountry: "PR",
			wantClass:   ClassE164Standard,
			wantE164:    "+17875550100",
		},
		{
			name:        "NANP 900 premium-rate denied even under US-only",
			policy:      usOnly,
			dest:        "+1-900-555-0100",
			wantAllowed: false,
			wantReason:  ReasonPremiumRateDenied,
			wantCountry: "US",
			wantClass:   ClassPremiumRate,
			wantE164:    "+19005550100",
		},
		{
			name:        "NANP toll-free allowed under US",
			policy:      usOnly,
			dest:        "+1-800-555-0100",
			wantAllowed: true,
			wantCountry: "US",
			wantClass:   ClassNANPTollFree,
			wantE164:    "+18005550100",
		},
		{
			name:        "UK standard allowed",
			policy:      Policy{AllowedCountries: []string{"GB"}},
			dest:        "+44 20 7946 0100",
			wantAllowed: true,
			wantCountry: "GB",
			wantClass:   ClassE164Standard,
			wantE164:    "+442079460100",
		},
		{
			name:        "UK 09xx premium-rate denied",
			policy:      Policy{AllowedCountries: []string{"GB"}},
			dest:        "+44 900 123 4567",
			wantAllowed: false,
			wantReason:  ReasonPremiumRateDenied,
			wantCountry: "GB",
			wantClass:   ClassPremiumRate,
			wantE164:    "+449001234567",
		},
		{
			name:        "Satellite +881 denied by default",
			policy:      Policy{},
			dest:        "+881612345678",
			wantAllowed: false,
			wantReason:  ReasonPremiumRateDenied,
			wantClass:   ClassSatelliteService,
			wantE164:    "+881612345678",
		},
		{
			name:        "MMI forwarding code denied by default",
			policy:      Policy{},
			dest:        "*21*+14155550199#",
			wantAllowed: false,
			wantReason:  ReasonMMIDenied,
			wantClass:   ClassMMI,
		},
		{
			name:        "Emergency 911 denied by default",
			policy:      Policy{},
			dest:        "911",
			wantAllowed: false,
			wantReason:  ReasonEmergencyDenied,
			wantClass:   ClassEmergency,
		},
		{
			name:        "Short code denied by default",
			policy:      Policy{},
			dest:        "10086",
			wantAllowed: false,
			wantReason:  ReasonShortCodeDenied,
			wantClass:   ClassShortCode,
		},
		{
			name:        "Short code allowed when toggle + allowlist match",
			policy:      Policy{AllowShortCodes: true, AllowedShortCodes: []string{"10086"}},
			dest:        "10086",
			wantAllowed: true,
			wantClass:   ClassShortCode,
		},
		{
			name:        "Ambiguous national number fails closed",
			policy:      Policy{},
			dest:        "07911123456",
			wantAllowed: false,
			wantReason:  ReasonAmbiguousDestination,
			wantClass:   ClassAmbiguous,
		},
		{
			name:        "SIP URI injection fails closed",
			policy:      Policy{},
			dest:        "+14155550199@ims.example",
			wantAllowed: false,
			wantReason:  ReasonAmbiguousDestination,
			wantClass:   ClassAmbiguous,
		},
		{
			name:        "Deny overrides Allow for same country",
			policy:      Policy{AllowedCountries: []string{"US", "GB"}, DeniedCountries: []string{"GB"}},
			dest:        "+442079460100",
			wantAllowed: false,
			wantReason:  ReasonCountryDenied,
			wantCountry: "GB",
			wantClass:   ClassE164Standard,
			wantE164:    "+442079460100",
		},
		{
			name:        "Kazakhstan +7 7xx separated from Russia +7 9xx",
			policy:      Policy{AllowedCountries: []string{"KZ"}},
			dest:        "+77015550100",
			wantAllowed: true,
			wantCountry: "KZ",
			wantClass:   ClassE164Standard,
			wantE164:    "+77015550100",
		},
		{
			name:        "Russia +7 9xx denied under KZ-only",
			policy:      Policy{AllowedCountries: []string{"KZ"}},
			dest:        "+79015550100",
			wantAllowed: false,
			wantReason:  ReasonCountryDenied,
			wantCountry: "RU",
			wantClass:   ClassE164Standard,
			wantE164:    "+79015550100",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.policy.Validate(); err != nil {
				t.Fatalf("policy.Validate() = %v", err)
			}
			ev, err := Evaluate(tc.policy, tc.dest)
			if tc.wantAllowed {
				if err != nil || !ev.Allowed {
					t.Fatalf("Evaluate(%q) = (%+v, %v), want allowed", tc.dest, ev, err)
				}
			} else {
				var rej *RejectionError
				if !errors.As(err, &rej) || ev.Allowed {
					t.Fatalf("Evaluate(%q) = (%+v, %v), want RejectionError", tc.dest, ev, err)
				}
				if rej.Reason != tc.wantReason {
					t.Fatalf("reason = %q, want %q", rej.Reason, tc.wantReason)
				}
				body := rej.Body()
				if body["code"] != "destination_rejected" || body["dispatched"] != false || body["dispatch_state"] != "not_dispatched" || body["layer"] != "number_policy" {
					t.Fatalf("unexpected rejection body: %+v", body)
				}
			}
			if tc.wantCountry != "" && ev.DestCountry != tc.wantCountry {
				t.Fatalf("DestCountry = %q, want %q", ev.DestCountry, tc.wantCountry)
			}
			if tc.wantClass != "" && ev.NumberClass != tc.wantClass {
				t.Fatalf("NumberClass = %q, want %q", ev.NumberClass, tc.wantClass)
			}
			if tc.wantE164 != "" && ev.NormalizedE164 != tc.wantE164 {
				t.Fatalf("NormalizedE164 = %q, want %q", ev.NormalizedE164, tc.wantE164)
			}
		})
	}
}
