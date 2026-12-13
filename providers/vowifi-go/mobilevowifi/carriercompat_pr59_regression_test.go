// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
)

func expectedPR59PANI(seed, country string) string {
	sum := sha256.Sum256([]byte("mdd-pani:" + seed))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	return fmt.Sprintf("IEEE-802.11; i-wlan-node-id=%q;country=%s", hex.EncodeToString(node[:]), country)
}

func TestResolveCarrierCompatGBFRParityIncludesO2UKUserEqualsPhone(t *testing.T) {
	cases := []struct {
		name        string
		cfg         Config
		wantPANI    string
		wantAccess  string
		wantUEPhone bool
	}{
		{
			name:        "gb 234-10 o2 sets user_equals_phone",
			cfg:         Config{MCC: "234", MNC: "10", IMSI: "234100000000001", CardID: "8944100000000000001", ICCID: "8944100000000000001"},
			wantPANI:    expectedPR59PANI("8944100000000000001", "GB"),
			wantAccess:  "wlan1",
			wantUEPhone: true,
		},
		{
			name:        "gb 234-10 imsi-only infers o2 user_equals_phone",
			cfg:         Config{IMSI: "234100000000001"},
			wantPANI:    expectedPR59PANI("234100000000001", "GB"),
			wantAccess:  "wlan1",
			wantUEPhone: true,
		},
		{
			name:        "gb 234-15 vodafone",
			cfg:         Config{MCC: "234", MNC: "15", IMSI: "234150000000002", CardID: "8944150000000000002"},
			wantPANI:    expectedPR59PANI("8944150000000000002", "GB"),
			wantAccess:  "wlan1",
			wantUEPhone: false,
		},
		{
			name:        "gb 235-02",
			cfg:         Config{MCC: "235", MNC: "02", IMSI: "235020000000003", CardID: "8944500000000000003"},
			wantPANI:    expectedPR59PANI("8944500000000000003", "GB"),
			wantAccess:  "wlan1",
			wantUEPhone: false,
		},
		{
			name:        "fr 208-15 free",
			cfg:         Config{MCC: "208", MNC: "15", IMSI: "208150000000004", CardID: "8933150000000000004"},
			wantPANI:    expectedPR59PANI("8933150000000000004", "FR"),
			wantAccess:  "wlan1",
			wantUEPhone: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveCarrierCompat(tc.cfg)
			if got.AccessNetworkInfo != tc.wantPANI || got.AccessType != tc.wantAccess {
				t.Fatalf("PANI/AccessType = (%q, %q), want (%q, %q)", got.AccessNetworkInfo, got.AccessType, tc.wantPANI, tc.wantAccess)
			}
			if got.UserEqualsPhone != tc.wantUEPhone {
				t.Fatalf("UserEqualsPhone = %t, want %t (profile=%q)", got.UserEqualsPhone, tc.wantUEPhone, got.ProfileName)
			}
		})
	}
}
