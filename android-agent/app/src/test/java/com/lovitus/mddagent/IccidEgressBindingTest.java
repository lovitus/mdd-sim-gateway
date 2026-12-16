package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalProxyPoolStore;

import org.junit.Test;

import static org.junit.Assert.*;

/**
 * Behavioral regression proving:
 * 1. Every unconfigured SIM (ICCID) automatically resolves a non-empty 15-digit
 *    Luhn-valid preset registration IMEI for 3GPP VoWiFi registration.
 * 2. SIM ICCID (CardID) owns local egress routing independently of shared IMEIs.
 */
public class IccidEgressBindingTest {
    private static final String SHARED_IMEI = "358240051111110";
    private static final String CARD_FRESH = "8944300000000000099";
    private static final String CARD_UK = "8944300000000000001";
    private static final String CARD_HK = "8985200000000000002";
    private static final String CARD_NO_IMEI = "8944300000000000003";

    @Test
    public void iccidOwnsEgressIndependentlyOfSharedOrEmptyImei() throws Exception {
        LocalProxyPoolStore pool = LocalProxyPoolStore.inMemory();
        pool.upsertProfile(new LocalProxyPoolStore.ProxyProfile(
            "uk-exit", "UK Exit", LocalProxyPoolStore.TYPE_SOCKS5,
            "198.51.100.10", 1080, "", "", ""
        ));
        pool.upsertProfile(new LocalProxyPoolStore.ProxyProfile(
            "hk-exit", "HK Exit", LocalProxyPoolStore.TYPE_SOCKS5,
            "198.51.100.20", 1081, "", "", ""
        ));

        // Case 0: Unconfigured SIM on a fresh store must automatically resolve
        // a valid 15-digit Luhn preset registration IMEI (never empty), and
        // saving a per-ICCID egress without a custom IMEI keeps that preset IMEI.
        LocalProxyPoolStore.ResolvedRoute freshRoute = pool.resolveForCard(CARD_FRESH, "");
        assertTrue("Fresh SIM must default to Direct", freshRoute.isDirect());
        assertEquals("Fresh SIM must resolve a 15-digit preset registration IMEI", 15, freshRoute.effectiveImei.length());
        assertTrue("Preset registration IMEI must pass Luhn validation", LocalProxyPoolStore.isValidImei(freshRoute.effectiveImei));

        pool.saveLocalBinding(CARD_NO_IMEI, "", "hk-exit");
        LocalProxyPoolStore.ResolvedRoute presetProxyRoute = pool.resolveForCard(CARD_NO_IMEI, "");
        assertFalse("CARD_NO_IMEI must keep hk-exit", presetProxyRoute.isDirect());
        assertEquals(freshRoute.effectiveImei, presetProxyRoute.effectiveImei);
        assertEquals("hk-exit", presetProxyRoute.proxyId);

        // Case 1: Two eSIM profiles share the same device registration IMEI,
        // while CARD_UK binds uk-exit and CARD_HK binds Direct.
        pool.saveLocalBinding(CARD_UK, SHARED_IMEI, "uk-exit");
        pool.saveLocalBinding(CARD_HK, SHARED_IMEI, LocalProxyPoolStore.MODE_DIRECT);

        LocalProxyPoolStore.ResolvedRoute ukRoute = pool.resolveForCard(CARD_UK, "");
        assertFalse("CARD_UK egress must not be overwritten when CARD_HK shares the same IMEI", ukRoute.isDirect());
        assertEquals(SHARED_IMEI, ukRoute.effectiveImei);
        assertEquals("uk-exit", ukRoute.proxyId);
        assertNotNull(ukRoute.profile);

        LocalProxyPoolStore.ResolvedRoute hkRoute = pool.resolveForCard(CARD_HK, "");
        assertTrue("CARD_HK must stay Direct", hkRoute.isDirect());
        assertEquals(SHARED_IMEI, hkRoute.effectiveImei);

        // Case 2: CARD_NO_IMEI binds hk-exit without a per-card IMEI override
        // while default local binding sets SHARED_IMEI -> Direct.
        pool.saveLocalBinding("", SHARED_IMEI, LocalProxyPoolStore.MODE_DIRECT);
        pool.saveLocalBinding(CARD_NO_IMEI, "", "hk-exit");

        LocalProxyPoolStore.ResolvedRoute noImeiRoute = pool.resolveForCard(CARD_NO_IMEI, "");
        assertFalse("CARD_NO_IMEI egress must not be hijacked by default IMEI", noImeiRoute.isDirect());
        assertEquals(SHARED_IMEI, noImeiRoute.effectiveImei);
        assertEquals("hk-exit", noImeiRoute.proxyId);
        assertNotNull(noImeiRoute.profile);
    }
}
