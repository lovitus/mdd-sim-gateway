package com.lovitus.mddagent;

import com.lovitus.mddagent.ui.common.CountryDialHelper;

import org.json.JSONObject;
import org.junit.Test;

import static org.junit.Assert.*;

/**
 * Unit tests for {@link CountryDialHelper} (SPEC §2.1) and {@link UiLabels#readableLineSummary}.
 * Uses strictly synthetic test identifiers and numbers.
 */
public class CountryDialHelperTest {

    @Test
    public void normalizeCountryCodeMapsUkToGbAndRejectsEmptyOrNa() {
        assertEquals("gb", CountryDialHelper.normalizeCountryCode("uk"));
        assertEquals("gb", CountryDialHelper.normalizeCountryCode("  UK "));
        assertEquals("cn", CountryDialHelper.normalizeCountryCode("CN"));
        assertEquals("na", CountryDialHelper.normalizeCountryCode("NA"));
        assertEquals("na", CountryDialHelper.simHomeCountry("649"));
        assertEquals("na", CountryDialHelper.parseDialTargetCountry("+264811234567"));
        assertEquals("", CountryDialHelper.normalizeCountryCode("n/a"));
        assertEquals("", CountryDialHelper.normalizeCountryCode("  "));
        assertEquals("", CountryDialHelper.normalizeCountryCode(null));
    }

    @Test
    public void parseDialTargetCountryHandlesE16400PrefixSingleZeroTrunkAndShortCodes() {
        // Standard E.164
        assertEquals("gb", CountryDialHelper.parseDialTargetCountry("+447700900123"));
        assertEquals("cn", CountryDialHelper.parseDialTargetCountry("+86 130 0000 0001"));
        assertEquals("hk", CountryDialHelper.parseDialTargetCountry("+852-5550-0123"));
        assertEquals("us", CountryDialHelper.parseDialTargetCountry("+1 (212) 555-0100"));
        assertEquals("ca", CountryDialHelper.parseDialTargetCountry("+14165550100"));
        assertEquals("ru", CountryDialHelper.parseDialTargetCountry("+79005550100"));
        assertEquals("kz", CountryDialHelper.parseDialTargetCountry("+77011234567"));
        assertEquals("gb", CountryDialHelper.simHomeCountry("234_15"));

        // Mid-typing +1 / +12 / +7 must not prematurely guess country
        assertNull(CountryDialHelper.parseDialTargetCountry("+1"));
        assertNull(CountryDialHelper.parseDialTargetCountry("+12"));
        assertNull(CountryDialHelper.parseDialTargetCountry("+141"));
        assertNull(CountryDialHelper.parseDialTargetCountry("+7"));
        assertEquals("pr", CountryDialHelper.parseDialTargetCountry("+17875550100"));
        assertEquals("kz", CountryDialHelper.parseDialTargetCountry("+76011234567"));
        assertEquals("gb", CountryDialHelper.simHomeCountry("234/15"));

        // 00 international prefix (>6 digits) normalizes to +, while 2-6 digit 00xxx short codes bypass
        assertEquals("gb", CountryDialHelper.parseDialTargetCountry("00447700900123"));
        assertEquals("+447700900123", CountryDialHelper.normalizeDialTarget("0044 7700 900123"));
        assertNull(CountryDialHelper.parseDialTargetCountry("0044"));
        assertNull(CountryDialHelper.parseDialTargetCountry("00441"));
        assertEquals("0044", CountryDialHelper.normalizeDialTarget("0044"));

        // Single-0 domestic trunk MUST fail open (null)
        assertNull(CountryDialHelper.parseDialTargetCountry("07700900123"));
        assertNull(CountryDialHelper.parseDialTargetCountry("01012345678"));
        assertNull(CountryDialHelper.parseDialTargetCountry("0"));

        // 2-6 digit short codes MUST bypass cross-country detection (null)
        assertNull(CountryDialHelper.parseDialTargetCountry("10086"));
        assertNull(CountryDialHelper.parseDialTargetCountry("999"));
        assertNull(CountryDialHelper.parseDialTargetCountry("112"));
        assertNull(CountryDialHelper.parseDialTargetCountry("123456"));

        // Empty / non-numeric
        assertNull(CountryDialHelper.parseDialTargetCountry(""));
        assertNull(CountryDialHelper.parseDialTargetCountry(null));
    }

    @Test
    public void simHomeCountryPrecedenceIsMsisdnThenMccThenIccidNeverEgress() throws Exception {
        // 1. MSISDN wins over conflicting number, MCC, ICCID, and egress_country
        JSONObject msisdnFirst = new JSONObject()
            .put("msisdn", "+85255500123")
            .put("number", "+8613000000001")
            .put("mcc_mnc", "234-15")
            .put("card_id", "8944110000000000001")
            .put("egress_country", "gb");
        assertEquals("hk", CountryDialHelper.resolveLineHomeCountry(msisdnFirst));

        JSONObject numberFirst = new JSONObject()
            .put("number", "+8613000000001")
            .put("mcc_mnc", "234-15")
            .put("card_id", "8944110000000000001")
            .put("egress_country", "gb");
        assertEquals("cn", CountryDialHelper.resolveLineHomeCountry(numberFirst));

        // 2. MCC / MCC-MNC wins over ICCID and egress_country when MSISDN is absent
        JSONObject mccSecond = new JSONObject()
            .put("mcc_mnc", "234-15")
            .put("card_id", "8986000000000000001")
            .put("egress_country", "us");
        assertEquals("gb", CountryDialHelper.resolveLineHomeCountry(mccSecond));

        // Nested sim.mcc also works
        JSONObject nestedMcc = new JSONObject()
            .put("sim", new JSONObject().put("mcc", "454"));
        assertEquals("hk", CountryDialHelper.resolveLineHomeCountry(nestedMcc));

        // 3. ICCID E.118 prefix fallback (longest prefix wins: 89852 before 8986/etc.)
        assertEquals("hk", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8985200000000000001")));
        assertEquals("mo", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8985300000000000001")));
        assertEquals("tw", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8988600000000000001")));
        assertEquals("ca", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8930200000000000001")));
        assertEquals("cn", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8986000000000000001")));
        assertEquals("gb", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8944110000000000001")));
        assertEquals("jp", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8981000000000000001")));
        assertEquals("kr", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8982000000000000001")));
        assertEquals("fr", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8933100000000000001")));
        assertEquals("de", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8949000000000000001")));
        assertEquals("sg", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8965000000000000001")));
        assertEquals("au", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8961000000000000001")));
        assertEquals("us", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8901410000000000001")));
        assertEquals("ru", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("card_id", "8970100000000000001")));

        // 4. Raw reader key or short non-89 string is NEVER treated as ICCID
        assertEquals("", CountryDialHelper.countryFromIccid("072f:90cc:READER1"));
        assertEquals("", CountryDialHelper.countryFromIccid("89"));
        assertEquals("", CountryDialHelper.resolveLineHomeCountry(
            new JSONObject().put("id", "local:072f:90cc:READER1").put("card_id", "072f:90cc:READER1")));

        // 5. egress_country ONLY must NEVER resolve SIM home country (fail open)
        JSONObject egressOnly = new JSONObject()
            .put("id", "line-egress-only")
            .put("egress_country", "gb");
        assertEquals("", CountryDialHelper.resolveLineHomeCountry(egressOnly));
    }

    @Test
    public void crossCountryDialRespectsSharedCallingZonesAndFailOpenBehavior() throws Exception {
        JSONObject cnLineWithGbProxy = new JSONObject()
            .put("id", "line-cn")
            .put("number", "+8613000000001")
            .put("egress_country", "gb");

        // CN SIM dialing UK (+44 or 0044) -> cross-country TRUE despite GB proxy egress!
        CountryDialHelper.CrossCountryResult cnToGb =
            CountryDialHelper.checkCrossCountryDial(cnLineWithGbProxy, "+447700900123");
        assertTrue(cnToGb.crossCountry);
        assertEquals("cn", cnToGb.lineCountry);
        assertEquals("gb", cnToGb.targetCountry);

        CountryDialHelper.CrossCountryResult cnToGb00 =
            CountryDialHelper.checkCrossCountryDial(cnLineWithGbProxy, "00447700900123");
        assertTrue(cnToGb00.crossCountry);
        assertEquals("+447700900123", cnToGb00.normalizedTarget);

        // Same-country CN -> CN -> FALSE
        assertFalse(CountryDialHelper.checkCrossCountryDial(cnLineWithGbProxy, "+8613000000002").crossCountry);

        // Single-0 domestic trunk & short codes -> fail open (FALSE)
        assertFalse(CountryDialHelper.checkCrossCountryDial(cnLineWithGbProxy, "07700900123").crossCountry);
        assertFalse(CountryDialHelper.checkCrossCountryDial(cnLineWithGbProxy, "10086").crossCountry);

        // Shared +1 NANP zone across all 25 territories (including ag, ai, dm, gd, kn, lc, ms, tc, vc, vg, ky, sx)
        JSONObject caSim = new JSONObject().put("mcc_mnc", "302-720");
        assertFalse(CountryDialHelper.checkCrossCountryDial(caSim, "+12125550100").crossCountry);
        JSONObject usSim = new JSONObject().put("mcc", "310");
        assertFalse(CountryDialHelper.checkCrossCountryDial(usSim, "+14165550100").crossCountry);
        for (String territory : new String[]{"ag", "ai", "dm", "gd", "kn", "lc", "ms", "tc", "vc", "vg", "ky", "sx"}) {
            assertTrue("Expected +1 zone equivalence for " + territory,
                CountryDialHelper.isSameCallingZone("us", territory));
            assertTrue("Expected +1 zone equivalence between ca and " + territory,
                CountryDialHelper.isSameCallingZone("ca", territory));
        }
        assertFalse(CountryDialHelper.checkCrossCountryDial(
            new JSONObject().put("mcc", "346"), "+12125550100").crossCountry); // ky -> us
        // US SIM dialing GB -> TRUE
        assertTrue(CountryDialHelper.checkCrossCountryDial(usSim, "+447700900123").crossCountry);

        // Shared +7 zone: RU SIM dialing KZ (+7700...) -> FALSE
        JSONObject ruSim = new JSONObject().put("mcc", "250");
        assertFalse(CountryDialHelper.checkCrossCountryDial(ruSim, "+77005550100").crossCountry);
        JSONObject kzSim = new JSONObject().put("mcc", "401");
        assertFalse(CountryDialHelper.checkCrossCountryDial(kzSim, "+79005550100").crossCountry);

        // Unknown SIM identity -> fail open (FALSE)
        JSONObject unknownSim = new JSONObject().put("id", "unknown").put("egress_country", "gb");
        assertFalse(CountryDialHelper.checkCrossCountryDial(unknownSim, "+447700900123").crossCountry);
        assertFalse(CountryDialHelper.checkCrossCountryDial(null, "+447700900123").crossCountry);
    }

    @Test
    public void readableLineSummaryOmitsHostedAgentAndIccidClutter() throws Exception {
        JSONObject hostedLine = new JSONObject()
            .put("id", "hosted-8944110000000000001")
            .put("name", "UK Primary")
            .put("number", "+447700900123")
            .put("card_id", "8944110000000000001")
            .put("execution_mode", "agent_hosted")
            .put("host_agent_id", "agent-uuid-12345")
            .put("host_label", "Pixel-Spare");
        String summary = UiLabels.readableLineSummary(null, hostedLine);
        assertEquals("UK Primary · +447700900123", summary);
        assertFalse(summary.contains("Hosted"));
        assertFalse(summary.contains("Pixel-Spare"));
        assertFalse(summary.contains("agent-uuid"));
        assertFalse(summary.contains("894411"));

        // Synthetic names (name == id, hosted-..., Android · hex, ICCID, readerKey) must be rejected
        for (String syntheticName : new String[]{
            "hosted-8944110000000000001",
            "Android · a1b2c3d4",
            "Hosted · deadbeef",
            "8944110000000000001",
            "072f:90cc:READER1"
        }) {
            JSONObject synth = new JSONObject()
                .put("id", "hosted-8944110000000000001")
                .put("name", syntheticName)
                .put("number", "+447700900123")
                .put("card_id", "8944110000000000001");
            assertEquals("+447700900123", UiLabels.readableLineSummary(null, synth));
            assertEquals("+447700900123", UiLabels.readableLineName(null, synth));
        }
    }
}
