package clientproxy

import "testing"

// TestICCIDOwnsEgressIndependentlyOfSharedOrEmptyIMEI verifies MDD's SIM-centric
// binding invariant:
//  1. Every ICCID automatically resolves a valid 15-digit Luhn registration IMEI
//     from the built-in preset default when the user has not entered a custom IMEI.
//  2. Egress routing is owned strictly by SIM ICCID (CardID) and must never be
//     hijacked or cross-contaminated when multiple ICCIDs share an IMEI.
func TestICCIDOwnsEgressIndependentlyOfSharedOrEmptyIMEI(t *testing.T) {
	cfg := DefaultPoolConfig()
	ukProf, err := cfg.UpsertProfile(Profile{
		ID:     "uk-exit",
		Name:   "UK Exit",
		Type:   ProfileTypeSOCKS5,
		Server: "198.51.100.10",
		Port:   1080,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(uk): %v", err)
	}
	hkProf, err := cfg.UpsertProfile(Profile{
		ID:     "hk-exit",
		Name:   "HK Exit",
		Type:   ProfileTypeSOCKS5,
		Server: "198.51.100.20",
		Port:   1081,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(hk): %v", err)
	}

	const (
		sharedIMEI = "358240051111110"
		cardFresh  = "8944300000000000099"
		cardUK     = "8944300000000000001"
		cardHK     = "8985200000000000002"
		cardNoIMEI = "8944300000000000003"
	)

	// Case 0: Unconfigured SIM on a fresh store must automatically resolve a
	// non-empty 15-digit Luhn-valid preset registration IMEI (never empty), and
	// saving a per-ICCID egress without a custom IMEI keeps that preset IMEI.
	defIMEI, defProxy, defProf, err := cfg.ResolveForCard(cardFresh, "")
	if err != nil || len(defIMEI) != 15 || ValidateIMEI(defIMEI) != nil || defProxy != ModeDirect || defProf != nil {
		t.Fatalf("fresh SIM must resolve a 15-digit Luhn preset IMEI + Direct: imei=%q proxyID=%q prof=%v err=%v", defIMEI, defProxy, defProf, err)
	}
	if err := cfg.SaveBinding(cardNoIMEI, "", hkProf.ID); err != nil {
		t.Fatalf("SaveBinding(cardNoIMEI preset): %v", err)
	}
	presetIMEI, presetProxy, presetProf, err := cfg.ResolveForCard(cardNoIMEI, "")
	if err != nil || len(presetIMEI) != 15 || presetIMEI != defIMEI || presetProxy != hkProf.ID || presetProf == nil || presetProf.ID != hkProf.ID {
		t.Fatalf("ICCID without custom IMEI must inherit 15-digit preset IMEI and keep hk-exit: imei=%q want=%q proxyID=%q prof=%v err=%v", presetIMEI, defIMEI, presetProxy, presetProf, err)
	}

	// Case 1: Two eSIM profiles on the same device share one registration IMEI,
	// while cardUK binds uk-exit and cardHK binds Direct.
	if err := cfg.SaveBinding(cardUK, sharedIMEI, ukProf.ID); err != nil {
		t.Fatalf("SaveBinding(cardUK): %v", err)
	}
	if err := cfg.SaveBinding(cardHK, sharedIMEI, ModeDirect); err != nil {
		t.Fatalf("SaveBinding(cardHK): %v", err)
	}

	imeiUK, proxyUK, profUK, err := cfg.ResolveForCard(cardUK, "")
	if err != nil || imeiUK != sharedIMEI || proxyUK != ukProf.ID || profUK == nil || profUK.ID != ukProf.ID {
		t.Fatalf("cardUK egress was hijacked by shared IMEI: imei=%q proxyID=%q prof=%v err=%v", imeiUK, proxyUK, profUK, err)
	}
	imeiHK, proxyHK, profHK, err := cfg.ResolveForCard(cardHK, "")
	if err != nil || imeiHK != sharedIMEI || proxyHK != ModeDirect || profHK != nil {
		t.Fatalf("cardHK Direct binding mismatch: imei=%q proxyID=%q prof=%v err=%v", imeiHK, proxyHK, profHK, err)
	}

	// Case 2: cardNoIMEI binds hk-exit without a card-specific IMEI override,
	// while default local binding carries sharedIMEI -> Direct.
	if err := cfg.SaveBinding("", sharedIMEI, ModeDirect); err != nil {
		t.Fatalf("SaveBinding(default): %v", err)
	}
	if err := cfg.SaveBinding(cardNoIMEI, "", hkProf.ID); err != nil {
		t.Fatalf("SaveBinding(cardNoIMEI): %v", err)
	}

	imei3, proxy3, prof3, err := cfg.ResolveForCard(cardNoIMEI, "")
	if err != nil || imei3 != sharedIMEI || proxy3 != hkProf.ID || prof3 == nil || prof3.ID != hkProf.ID {
		t.Fatalf("cardNoIMEI egress was hijacked by default IMEI: imei=%q proxyID=%q prof=%v err=%v", imei3, proxy3, prof3, err)
	}
}
