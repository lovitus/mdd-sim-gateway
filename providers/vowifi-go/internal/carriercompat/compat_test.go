// SPDX-License-Identifier: AGPL-3.0-only

package carriercompat

import (
	"testing"
)

func TestEmbeddedProfilesLoaded(t *testing.T) {
	if count := BuiltinProfileCount(); count < 600 {
		t.Fatalf("expected >600 embedded carrier profiles, got %d", count)
	}
}

func TestSpecificityScoringRanksSelectors(t *testing.T) {
	rules := []profileRule{
		{
			ID:    "host-plmn-only",
			Match: profileMatch{HomePLMNs: []string{"310410"}},
			EPDG:  profileEPDG{Hostname: "host.epc.att.net"},
		},
		{
			ID:    "host-plus-iccid",
			Match: profileMatch{HomePLMNs: []string{"310410"}, ICCIDPrefixes: []string{"890141"}},
			EPDG:  profileEPDG{Hostname: "iccid.epc.att.net"},
		},
		{
			ID:    "host-plus-imsi",
			Match: profileMatch{HomePLMNs: []string{"310410"}, IMSIPrefixes: []string{"31041012"}},
			EPDG:  profileEPDG{Hostname: "imsi.epc.att.net"},
		},
		{
			ID:    "host-plus-gid2",
			Match: profileMatch{HomePLMNs: []string{"310410"}, GID2Prefixes: []string{"53"}},
			EPDG:  profileEPDG{Hostname: "gid2.epc.att.net"},
		},
		{
			ID:    "host-plus-gid1",
			Match: profileMatch{HomePLMNs: []string{"310410"}, GID1Prefixes: []string{"2A"}},
			EPDG:  profileEPDG{Hostname: "gid1.epc.att.net"},
		},
		{
			ID:    "host-plus-spn",
			Match: profileMatch{HomePLMNs: []string{"310410"}, SPNs: []string{"Cricket"}},
			EPDG:  profileEPDG{Hostname: "spn.epc.att.net"},
		},
	}

	cases := []struct {
		name      string
		id        SIMIdentity
		wantID    string
		wantScore int
	}{
		{
			name:      "bare hplmn",
			id:        SIMIdentity{HomeMCC: "310", HomeMNC: "410"},
			wantID:    "host-plmn-only",
			wantScore: 100,
		},
		{
			name:      "spn adds 20",
			id:        SIMIdentity{HomeMCC: "310", HomeMNC: "410", SPN: "cricket"},
			wantID:    "host-plus-spn",
			wantScore: 120,
		},
		{
			name:      "iccid beats spn",
			id:        SIMIdentity{HomeMCC: "310", HomeMNC: "410", ICCID: "89014100001", SPN: "Cricket"},
			wantID:    "host-plus-iccid",
			wantScore: 170,
		},
		{
			name:      "imsi beats iccid",
			id:        SIMIdentity{HomeMCC: "310", HomeMNC: "410", IMSI: "310410123456789", ICCID: "89014100001"},
			wantID:    "host-plus-imsi",
			wantScore: 180,
		},
		{
			name:      "gid2 beats imsi",
			id:        SIMIdentity{HomeMCC: "310", HomeMNC: "410", GID2: "53FF", IMSI: "310410123456789", ICCID: "89014100001"},
			wantID:    "host-plus-gid2",
			wantScore: 185,
		},
		{
			name:      "gid1 beats gid2 and imsi",
			id:        SIMIdentity{HomeMCC: "310", HomeMNC: "410", GID1: "2a", GID2: "53FF", IMSI: "310410123456789", ICCID: "89014100001"},
			wantID:    "host-plus-gid1",
			wantScore: 190,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRules(rules, tc.id)
			if got.ID != tc.wantID || got.Score != tc.wantScore {
				t.Fatalf("got (%s, %d), want (%s, %d)", got.ID, got.Score, tc.wantID, tc.wantScore)
			}
		})
	}
}

func TestResolveCarrierProfileGBFRParity(t *testing.T) {
	gb := ResolveCarrierProfile(SIMIdentity{
		HomeMCC: "234",
		HomeMNC: "15",
		IMSI:    "234150000000001",
		CardID:  "card-gb-1",
	})
	wantGBPani, wantGBAccess := ApplyLegacyGBFRSIPDefaults("234", "15", "234150000000001", "card-gb-1")
	if gb.AccessNetworkInfo != wantGBPani || gb.AccessType != wantGBAccess {
		t.Fatalf("GB mismatch: got (%q, %q), want (%q, %q)", gb.AccessNetworkInfo, gb.AccessType, wantGBPani, wantGBAccess)
	}

	fr := ResolveCarrierProfile(SIMIdentity{
		HomeMCC: "208",
		HomeMNC: "15",
		IMSI:    "208150000000001",
		CardID:  "card-fr-1",
	})
	wantFRPani, wantFRAccess := ApplyLegacyGBFRSIPDefaults("208", "15", "208150000000001", "card-fr-1")
	if fr.AccessNetworkInfo != wantFRPani || fr.AccessType != wantFRAccess {
		t.Fatalf("FR mismatch: got (%q, %q), want (%q, %q)", fr.AccessNetworkInfo, fr.AccessType, wantFRPani, wantFRAccess)
	}
}

func TestResolveEmbeddedMVNOGID1BeatsHostPLMN(t *testing.T) {
	// Embedded rule matches 23410 + GID1 616c6f73696d31 (AloSIM) or 310410 + GID1 2A (RedPocket/AT&T MVNO).
	host := ResolveCarrierProfile(SIMIdentity{
		HomeMCC: "310",
		HomeMNC: "410",
		IMSI:    "310410000000001",
	})
	mvno := ResolveCarrierProfile(SIMIdentity{
		HomeMCC: "310",
		HomeMNC: "410",
		IMSI:    "310410000000001",
		GID1:    "2A",
	})
	if mvno.Score <= host.Score {
		t.Fatalf("expected GID1 MVNO score (%d, %s) > host score (%d, %s)", mvno.Score, mvno.ID, host.Score, host.ID)
	}
}

func TestEPDGDNSClientSubnet(t *testing.T) {
	cases := []struct {
		host string
		want string
	}{
		{"epdg.epc.mnc010.mcc234.pub.3gppnetwork.org", "212.183.0.0/16"},
		{"epdg.epc.mnc007.mcc262.pub.3gppnetwork.org", "139.7.0.0/16"},
		{"epdg.epc.mnc015.mcc208.pub.3gppnetwork.org", "194.51.0.0/16"},
		{"epdg.epc.att.net", ""},
	}
	for _, tc := range cases {
		if got := EPDGDNSClientSubnet(tc.host); got != tc.want {
			t.Errorf("EPDGDNSClientSubnet(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}
