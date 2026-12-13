// SPDX-License-Identifier: AGPL-3.0-only

package swuruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
)

func TestPrepareIdentityEnforcesFullIMSIdentityAndAKAPreference(t *testing.T) {
	base := IdentityConfig{
		DeviceID: "dev-1",
		Profile:  identity.Profile{IMSI: "234100000000001", MCC: "234", MNC: "10"},
	}

	// Bug 1: partial IMPI/IMPU/IMSDomain must be rejected.
	for _, partial := range []IdentityConfig{
		{DeviceID: base.DeviceID, Profile: base.Profile, IMPI: "user@ims.example"},
		{DeviceID: base.DeviceID, Profile: base.Profile, IMPU: "sip:user@ims.example"},
		{DeviceID: base.DeviceID, Profile: base.Profile, IMSDomain: "ims.example"},
		{DeviceID: base.DeviceID, Profile: base.Profile, IMPI: "u@d", IMPU: "sip:u@d"},
	} {
		if _, err := PrepareIdentity(partial); err == nil {
			t.Fatalf("expected partial IMS identity error for %+v", partial)
		}
	}

	// Bug 1: unsupported AKAAppPreference must be rejected.
	badPref := base
	badPref.AKAAppPreference = "unknown_app"
	if _, err := PrepareIdentity(badPref); err == nil {
		t.Fatal("expected unsupported AKAAppPreference to fail")
	}

	// Valid complete identity + valid preference succeeds.
	valid := base
	valid.IMPI = "234100000000001@ims.mnc010.mcc234.3gppnetwork.org"
	valid.IMPU = "sip:234100000000001@ims.mnc010.mcc234.3gppnetwork.org"
	valid.IMSDomain = "ims.mnc010.mcc234.3gppnetwork.org"
	valid.AKAAppPreference = identity.AKAAppPreferenceISIM
	valid.ObservedPCSCF = []string{" 10.0.0.1 ", ""}
	prepared, err := PrepareIdentity(valid)
	if err != nil {
		t.Fatalf("valid PrepareIdentity failed: %v", err)
	}
	if !prepared.IMSIdentity.Applied || prepared.IMSIdentity.AKAAppPreference != identity.AKAAppPreferenceISIM ||
		len(prepared.PCSCFFQDNs) != 1 || prepared.PCSCFFQDNs[0] != "10.0.0.1" {
		t.Fatalf("unexpected prepared identity: %+v", prepared)
	}
}

func TestRunSWUIKEInitWithPreservesPrimaryErrorOnFallbackFailure(t *testing.T) {
	primaryErr := ikev2.NotifyErrorFor(ikev2.Notify{NotifyType: ikev2.NotifyNoProposalChosen})
	fallbackErr := errors.New("modp1024 timeout")
	calls := 0
	_, err := RunSWUIKEInitWith(context.Background(), ikev2.InitConfig{SA: SWUIKEProposalForDH(ikev2.DHGroup2048BitMODP)}, func(_ context.Context, cfg ikev2.InitConfig) (ikev2.InitResult, error) {
		calls++
		if calls == 1 {
			return ikev2.InitResult{}, primaryErr
		}
		return ikev2.InitResult{}, fallbackErr
	})
	if calls != 2 || !errors.Is(err, primaryErr) || !errors.Is(err, fallbackErr) {
		t.Fatalf("Bug 2 failed: calls=%d err=%v (must join primary and fallback errors)", calls, err)
	}
}

func TestStartCallWithRecoveryRetriesOnceOnStaleRegistration(t *testing.T) {
	core := &Core{}
	core.SetRegistration(runtimehost.IMSRegistrationResult{
		Registered: true,
		Reason:     "stale",
		Recover: func(context.Context) (runtimehost.IMSRegistrationResult, error) {
			return runtimehost.IMSRegistrationResult{Registered: true, Reason: "fresh"}, nil
		},
	})
	attempts := 0
	call, res, err := StartCallWithRecovery(core, context.Background(), func(reg runtimehost.IMSRegistrationResult) (string, bool, voicehost.OutboundCallResult, error) {
		attempts++
		if attempts == 1 {
			return "", false, voicehost.OutboundCallResult{RegistrationRecoveryNeeded: true}, errors.New("stale flow")
		}
		if reg.Reason != "fresh" {
			return "", false, voicehost.OutboundCallResult{}, fmt.Errorf("got reason %q", reg.Reason)
		}
		return "call-ok", true, voicehost.OutboundCallResult{Accepted: true}, nil
	})
	if err != nil || !res.Accepted || call != "call-ok" || attempts != 2 {
		t.Fatalf("unexpected StartCallWithRecovery: call=%q res=%+v err=%v attempts=%d", call, res, err, attempts)
	}
}

func TestApplyCarrierSIPDefaultsAndParseCodec(t *testing.T) {
	sum := sha256.Sum256([]byte("mdd-pani:8944100000000000001"))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe
	wantGB := fmt.Sprintf("IEEE-802.11; i-wlan-node-id=%q;country=GB", hex.EncodeToString(node[:]))

	pani, access := ApplyCarrierSIPDefaults("234", "10", "234100000000001", "8944100000000000001")
	if pani != wantGB || access != "wlan1" {
		t.Fatalf("GB mismatch: pani=%q access=%q", pani, access)
	}
	frPani, frAccess := ApplyCarrierSIPDefaults("208", "15", "208150000000004", "8933150000000000004")
	if frAccess != "wlan1" || !strings.HasSuffix(frPani, ";country=FR") {
		t.Fatalf("FR mismatch: pani=%q access=%q", frPani, frAccess)
	}

	for in, want := range map[string]string{"": "AMR", "amr-nb": "AMR", "pcmu": "PCMU", " PCMA ": "PCMA"} {
		got, err := ParseCodec(in)
		if err != nil || got != want {
			t.Fatalf("ParseCodec(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	if _, err := ParseCodec("OPUS"); err == nil {
		t.Fatal("expected invalid codec error")
	}

	health := ComputeRuntimeHealth(nil, runtimehost.IMSRegistrationResult{Registered: true, StatusCode: 200, ExpiresAt: time.Now().Add(time.Hour)}, true)
	if health.IMSRegistered {
		t.Fatal("ComputeRuntimeHealth should clear IMSRegistered when rebindPending=true")
	}
}
