package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressstatus"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providerconfig"
)

func expectedCarrierPANI(seed, country string) string {
	sum := sha256.Sum256([]byte("mdd-pani:" + seed))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	return fmt.Sprintf("IEEE-802.11; i-wlan-node-id=%q;country=%s", hex.EncodeToString(node[:]), country)
}

func TestUKVoWiFiRegressionRenderSynthesizesCarrierSIPDefaults(t *testing.T) {
	directory := t.TempDir()
	catalog, err := linecatalog.Open(filepath.Join(directory, "lines.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()

	lines := []linecatalog.Line{
		{
			ID: "line-uk-o2", Enabled: true, CardID: "8944100000000000001",
			SIM:     linecatalog.SIMConfig{IMSI: "234100000000001", MCC: "234", MNC: "10"},
			Network: linecatalog.NetworkConfig{EgressCountry: "gb"},
		},
		{
			ID: "line-uk-ee", Enabled: true, CardID: "8944300000000000002",
			SIM:     linecatalog.SIMConfig{IMSI: "234330000000002", MCC: "234", MNC: "33"},
			Network: linecatalog.NetworkConfig{EgressCountry: "gb"},
		},
		{
			ID: "line-uk-235", Enabled: true, CardID: "8944500000000000003",
			SIM:     linecatalog.SIMConfig{IMSI: "235020000000003", MCC: "235", MNC: "02"},
			Network: linecatalog.NetworkConfig{EgressCountry: "gb"},
		},
		{
			ID: "line-fr-free", Enabled: true, CardID: "8933150000000000004",
			SIM:     linecatalog.SIMConfig{IMSI: "208150000000004", MCC: "208", MNC: "15"},
			Network: linecatalog.NetworkConfig{EgressCountry: "fr"},
		},
		{
			ID: "line-uk-override", Enabled: true, CardID: "8944100000000000005",
			SIM:     linecatalog.SIMConfig{IMSI: "234100000000005", MCC: "234", MNC: "10"},
			Network: linecatalog.NetworkConfig{EgressCountry: "gb"},
			IMS: linecatalog.IMSConfig{
				AccessNetworkInfo: `IEEE-802.11; i-wlan-node-id="021122334455";country=GB`,
				AccessType:        "custom-wlan",
				Codec:             "AMR-WB",
			},
		},
		{
			ID: "line-test-001", Enabled: true, CardID: "8901010000000000006",
			SIM:     linecatalog.SIMConfig{IMSI: "001010000000006", MCC: "001", MNC: "01"},
			Network: linecatalog.NetworkConfig{EgressCountry: "gb"},
		},
	}
	for _, line := range lines {
		if _, err := catalog.Put(line); err != nil {
			t.Fatal(err)
		}
	}

	snapshot, err := catalog.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	settings := config{}
	settings.Local.Listen = "127.0.0.1:39002"
	settings.Local.Token = strings.Repeat("c", 32)
	exits := egressstatus.Snapshot{Exits: map[string]egressstatus.Exit{
		"gb": {Ready: true, HostProxyHost: "127.0.0.1", ProxyPort: 22157},
		"fr": {Ready: true, HostProxyHost: "127.0.0.1", ProxyPort: 22158},
	}}
	outputDir := filepath.Join(directory, "rendered")
	manifest, err := renderProviderDirectory(settings, snapshot, exits, outputDir, filepath.Join(directory, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := providerconfig.LoadDirectory(outputDir); err != nil {
		t.Fatal(err)
	}

	byLine := make(map[string]providerconfig.Config, len(manifest.Providers))
	for _, entry := range manifest.Providers {
		payload, err := os.ReadFile(filepath.Join(outputDir, entry.ConfigFile))
		if err != nil {
			t.Fatal(err)
		}
		var cfg providerconfig.Config
		if err := json.Unmarshal(payload, &cfg); err != nil {
			t.Fatal(err)
		}
		byLine[entry.LineID] = cfg
	}

	wantDefaults := map[string]struct {
		pani, access string
	}{
		"line-uk-o2":   {pani: expectedCarrierPANI("8944100000000000001", "GB"), access: "wlan1"},
		"line-uk-ee":   {pani: expectedCarrierPANI("8944300000000000002", "GB"), access: "wlan1"},
		"line-uk-235":  {pani: expectedCarrierPANI("8944500000000000003", "GB"), access: "wlan1"},
		"line-fr-free": {pani: expectedCarrierPANI("8933150000000000004", "FR"), access: "wlan1"},
		"line-uk-override": {
			pani:   `IEEE-802.11; i-wlan-node-id="021122334455";country=GB`,
			access: "custom-wlan",
		},
		"line-test-001": {pani: "", access: ""},
	}
	for id, want := range wantDefaults {
		got, ok := byLine[id]
		if !ok {
			t.Fatalf("missing rendered provider for %s", id)
		}
		if got.IMS.AccessNetworkInfo != want.pani || got.IMS.AccessType != want.access {
			t.Fatalf("rendered UK/FR provider config omitted automatic carrier SIP defaults for %s: got pani=%q access=%q, want pani=%q access=%q",
				id, got.IMS.AccessNetworkInfo, got.IMS.AccessType, want.pani, want.access)
		}
	}
	if byLine["line-uk-o2"].IMS.AccessNetworkInfo == byLine["line-uk-ee"].IMS.AccessNetworkInfo {
		t.Fatal("distinct SIM CardIDs produced identical Wi-Fi node IDs")
	}
	if byLine["line-uk-override"].IMS.Codec != "AMR-WB" {
		t.Fatalf("rendered provider config did not propagate IMS.Codec: got %q, want %q", byLine["line-uk-override"].IMS.Codec, "AMR-WB")
	}

	after, err := catalog.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, stored := range after.Lines {
		if stored.ID == "line-uk-override" {
			continue
		}
		if stored.IMS.AccessNetworkInfo != "" || stored.IMS.AccessType != "" {
			t.Fatalf("render mutated stored catalog blank IMS fields for %s: %+v", stored.ID, stored.IMS)
		}
	}
}
