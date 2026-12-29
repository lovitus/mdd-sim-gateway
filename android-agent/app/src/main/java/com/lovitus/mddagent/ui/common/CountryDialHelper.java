package com.lovitus.mddagent.ui.common;

import android.content.Context;

import org.json.JSONObject;

import java.util.Arrays;
import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.Locale;
import java.util.Map;
import java.util.Set;

/**
 * Shared SIM home-country normalization, dial-target E.164 country parsing, and
 * cross-country call detection matching {@code webui/src/simCountry.js} and SPEC §2.1.
 *
 * <p>Precedence for SIM home country: {@code msisdn -> mcc/mcc_mnc -> iccid (E.118)}.
 * Never uses {@code egress_country} (proxy exit node), and fails open when unknown.
 */
public final class CountryDialHelper {
    private CountryDialHelper() {}

    public static final class CrossCountryResult {
        public final boolean crossCountry;
        public final String lineCountry;
        public final String targetCountry;
        public final String normalizedTarget;

        public CrossCountryResult(boolean crossCountry, String lineCountry,
                                  String targetCountry, String normalizedTarget) {
            this.crossCountry = crossCountry;
            this.lineCountry = lineCountry == null ? "" : lineCountry;
            this.targetCountry = targetCountry == null ? "" : targetCountry;
            this.normalizedTarget = normalizedTarget == null ? "" : normalizedTarget;
        }
    }

    private static final Set<String> ZONE_PLUS_1 = Collections.unmodifiableSet(new HashSet<>(Arrays.asList(
        "us", "ca", "pr", "vi", "gu", "as", "mp", "jm", "bb", "bs", "bm", "do", "tt",
        "ag", "ai", "dm", "gd", "kn", "lc", "ms", "tc", "vc", "vg", "ky", "sx"
    )));

    private static final Set<String> ZONE_PLUS_7 = Collections.unmodifiableSet(new HashSet<>(Arrays.asList(
        "ru", "kz"
    )));

    private static final Set<String> NANP_CANADA_NPAS = Collections.unmodifiableSet(new HashSet<>(Arrays.asList(
        "204", "226", "236", "249", "250", "263", "289",
        "306", "343", "354", "365", "367", "368", "382", "387",
        "403", "416", "418", "428", "431", "437", "438", "450", "468", "474",
        "506", "514", "519", "548", "579", "581", "584", "587",
        "604", "613", "639", "647", "672", "683",
        "705", "709", "742", "753", "778", "780", "782",
        "807", "819", "825", "867", "873", "879",
        "902", "905", "942"
    )));

    private static final Map<String, String> NANP_TERRITORY_NPAS;
    static {
        Map<String, String> n = new HashMap<>(32);
        n.put("242", "bs");
        n.put("246", "bb");
        n.put("264", "ai");
        n.put("268", "ag");
        n.put("284", "vg");
        n.put("340", "vi");
        n.put("345", "ky");
        n.put("441", "bm");
        n.put("473", "gd");
        n.put("649", "tc");
        n.put("658", "jm");
        n.put("664", "ms");
        n.put("670", "mp");
        n.put("671", "gu");
        n.put("684", "as");
        n.put("721", "sx");
        n.put("758", "lc");
        n.put("767", "dm");
        n.put("784", "vc");
        n.put("787", "pr");
        n.put("809", "do");
        n.put("829", "do");
        n.put("849", "do");
        n.put("868", "tt");
        n.put("869", "kn");
        n.put("876", "jm");
        n.put("939", "pr");
        NANP_TERRITORY_NPAS = Collections.unmodifiableMap(n);
    }

    // Longest-prefix-first ITU-T E.118 IIN prefix -> ISO-3166-1 alpha-2.
    private static final String[][] ICCID_PREFIX_TABLE = {
        {"89852", "hk"},
        {"89853", "mo"},
        {"89886", "tw"},
        {"89302", "ca"},
        {"8986", "cn"},
        {"8944", "gb"},
        {"8981", "jp"},
        {"8982", "kr"},
        {"8933", "fr"},
        {"8949", "de"},
        {"8965", "sg"},
        {"8961", "au"},
        {"8901", "us"},
        {"897", "ru"}
    };

    // Full MCC -> ISO-3166-1 alpha-2 map matching go-runtime/internal/linecatalog/mcc_country.json.
    private static final Map<String, String> MCC_COUNTRY_MAP;
    static {
        Map<String, String> m = new HashMap<>(256);
        m.put("289", "ge"); m.put("412", "af"); m.put("276", "al"); m.put("603", "dz");
        m.put("544", "as"); m.put("213", "ad"); m.put("631", "ao"); m.put("365", "ai");
        m.put("344", "ag"); m.put("722", "ar"); m.put("283", "am"); m.put("363", "aw");
        m.put("505", "au"); m.put("232", "at"); m.put("400", "az"); m.put("364", "bs");
        m.put("426", "bh"); m.put("470", "bd"); m.put("342", "bb"); m.put("257", "by");
        m.put("206", "be"); m.put("702", "bz"); m.put("616", "bj"); m.put("350", "bm");
        m.put("402", "bt"); m.put("736", "bo"); m.put("218", "ba"); m.put("652", "bw");
        m.put("724", "br"); m.put("348", "vg"); m.put("528", "bn"); m.put("284", "bg");
        m.put("613", "bf"); m.put("642", "bi"); m.put("456", "kh"); m.put("624", "cm");
        m.put("302", "ca"); m.put("625", "cv"); m.put("346", "ky"); m.put("623", "cf");
        m.put("622", "td"); m.put("730", "cl"); m.put("460", "cn"); m.put("732", "co");
        m.put("654", "km"); m.put("630", "cd"); m.put("629", "cg"); m.put("548", "ck");
        m.put("712", "cr"); m.put("219", "hr"); m.put("368", "cu"); m.put("362", "an");
        m.put("280", "cy"); m.put("230", "cz"); m.put("238", "dk"); m.put("638", "dj");
        m.put("366", "dm"); m.put("370", "do"); m.put("740", "ec"); m.put("602", "eg");
        m.put("706", "sv"); m.put("627", "gq"); m.put("657", "er"); m.put("248", "ee");
        m.put("636", "et"); m.put("750", "fk"); m.put("288", "fo"); m.put("542", "fj");
        m.put("244", "fi"); m.put("208", "fr"); m.put("340", "mq"); m.put("547", "pf");
        m.put("628", "ga"); m.put("607", "gm"); m.put("282", "ge"); m.put("262", "de");
        m.put("620", "gh"); m.put("266", "gi"); m.put("202", "gr"); m.put("290", "gl");
        m.put("352", "gd"); m.put("310", "us"); m.put("311", "us"); m.put("704", "gt");
        m.put("611", "gn"); m.put("632", "gw"); m.put("738", "gy"); m.put("372", "ht");
        m.put("708", "hn"); m.put("454", "hk"); m.put("216", "hu"); m.put("274", "is");
        m.put("404", "in"); m.put("405", "in"); m.put("510", "id"); m.put("432", "ir");
        m.put("418", "iq"); m.put("272", "ie"); m.put("425", "ps"); m.put("222", "it");
        m.put("612", "ci"); m.put("338", "jm"); m.put("440", "jp"); m.put("441", "jp");
        m.put("416", "jo"); m.put("401", "kz"); m.put("639", "ke"); m.put("545", "ki");
        m.put("467", "kp"); m.put("450", "kr"); m.put("419", "kw"); m.put("437", "kg");
        m.put("457", "la"); m.put("247", "lv"); m.put("415", "lb"); m.put("651", "ls");
        m.put("618", "lr"); m.put("606", "ly"); m.put("295", "li"); m.put("246", "lt");
        m.put("270", "lu"); m.put("455", "mo"); m.put("294", "mk"); m.put("646", "mg");
        m.put("650", "mw"); m.put("502", "my"); m.put("472", "mv"); m.put("610", "ml");
        m.put("278", "mt"); m.put("609", "mr"); m.put("617", "mu"); m.put("334", "mx");
        m.put("550", "fm"); m.put("259", "md"); m.put("212", "mc"); m.put("428", "mn");
        m.put("297", "me"); m.put("354", "ms"); m.put("604", "ma"); m.put("643", "mz");
        m.put("414", "mm"); m.put("649", "na"); m.put("429", "np"); m.put("204", "nl");
        m.put("546", "nc"); m.put("530", "nz"); m.put("710", "ni"); m.put("614", "ne");
        m.put("621", "ng"); m.put("555", "nu"); m.put("242", "no"); m.put("422", "om");
        m.put("410", "pk"); m.put("552", "pw"); m.put("714", "pa"); m.put("537", "pg");
        m.put("744", "py"); m.put("716", "pe"); m.put("515", "ph"); m.put("260", "pl");
        m.put("268", "pt"); m.put("330", "pr"); m.put("427", "qa"); m.put("647", "re");
        m.put("226", "ro"); m.put("250", "ru"); m.put("635", "rw"); m.put("356", "kn");
        m.put("358", "lc"); m.put("549", "ws"); m.put("292", "sm"); m.put("626", "st");
        m.put("420", "sa"); m.put("608", "sn"); m.put("220", "rs"); m.put("633", "sc");
        m.put("619", "sl"); m.put("525", "sg"); m.put("231", "sk"); m.put("293", "si");
        m.put("540", "sb"); m.put("637", "so"); m.put("655", "za"); m.put("659", "ss");
        m.put("214", "es"); m.put("413", "lk"); m.put("308", "pm"); m.put("360", "vc");
        m.put("634", "sd"); m.put("746", "sr"); m.put("653", "sz"); m.put("240", "se");
        m.put("228", "ch"); m.put("417", "sy"); m.put("466", "tw"); m.put("436", "tk");
        m.put("640", "tz"); m.put("520", "th"); m.put("514", "tp"); m.put("615", "tg");
        m.put("539", "to"); m.put("374", "tt"); m.put("605", "tn"); m.put("286", "tr");
        m.put("438", "tm"); m.put("376", "vi"); m.put("553", "tv"); m.put("641", "ug");
        m.put("255", "ua"); m.put("424", "ae"); m.put("431", "ae"); m.put("430", "ae");
        m.put("234", "gb"); m.put("235", "gb"); m.put("312", "us"); m.put("316", "us");
        m.put("748", "uy"); m.put("434", "uz"); m.put("541", "vu"); m.put("734", "ve");
        m.put("452", "vn"); m.put("421", "ye"); m.put("645", "zm"); m.put("648", "zw");
        MCC_COUNTRY_MAP = Collections.unmodifiableMap(m);
    }

    // ITU-T E.164 2-digit country calling codes (aligned with simCountry.js).
    private static final Map<String, String> E164_CC2;
    static {
        Map<String, String> c = new HashMap<>(64);
        c.put("20", "eg"); c.put("27", "za");
        c.put("30", "gr"); c.put("31", "nl"); c.put("32", "be"); c.put("33", "fr");
        c.put("34", "es"); c.put("36", "hu"); c.put("39", "it");
        c.put("40", "ro"); c.put("41", "ch"); c.put("43", "at"); c.put("44", "gb");
        c.put("45", "dk"); c.put("46", "se"); c.put("47", "no"); c.put("48", "pl");
        c.put("49", "de");
        c.put("51", "pe"); c.put("52", "mx"); c.put("53", "cu"); c.put("54", "ar");
        c.put("55", "br"); c.put("56", "cl"); c.put("57", "co"); c.put("58", "ve");
        c.put("60", "my"); c.put("61", "au"); c.put("62", "id"); c.put("63", "ph");
        c.put("64", "nz"); c.put("65", "sg"); c.put("66", "th");
        c.put("81", "jp"); c.put("82", "kr"); c.put("84", "vn"); c.put("86", "cn");
        c.put("90", "tr"); c.put("91", "in"); c.put("92", "pk"); c.put("93", "af");
        c.put("94", "lk"); c.put("95", "mm"); c.put("98", "ir");
        E164_CC2 = Collections.unmodifiableMap(c);
    }

    // ITU-T E.164 3-digit country calling codes (aligned with simCountry.js).
    private static final Map<String, String> E164_CC3;
    static {
        Map<String, String> c = new HashMap<>(256);
        c.put("211", "ss"); c.put("212", "ma"); c.put("213", "dz"); c.put("216", "tn");
        c.put("218", "ly"); c.put("220", "gm"); c.put("221", "sn"); c.put("222", "mr");
        c.put("223", "ml"); c.put("224", "gn"); c.put("225", "ci"); c.put("226", "bf");
        c.put("227", "ne"); c.put("228", "tg"); c.put("229", "bj"); c.put("230", "mu");
        c.put("231", "lr"); c.put("232", "sl"); c.put("233", "gh"); c.put("234", "ng");
        c.put("235", "td"); c.put("236", "cf"); c.put("237", "cm"); c.put("238", "cv");
        c.put("239", "st"); c.put("240", "gq"); c.put("241", "ga"); c.put("242", "cg");
        c.put("243", "cd"); c.put("244", "ao"); c.put("245", "gw"); c.put("246", "io");
        c.put("247", "ac"); c.put("248", "sc"); c.put("249", "sd"); c.put("250", "rw");
        c.put("251", "et"); c.put("252", "so"); c.put("253", "dj"); c.put("254", "ke");
        c.put("255", "tz"); c.put("256", "ug"); c.put("257", "bi"); c.put("258", "mz");
        c.put("260", "zm"); c.put("261", "mg"); c.put("262", "re"); c.put("263", "zw");
        c.put("264", "na"); c.put("265", "mw"); c.put("266", "ls"); c.put("267", "bw");
        c.put("268", "sz"); c.put("269", "km"); c.put("290", "sh"); c.put("291", "er");
        c.put("297", "aw"); c.put("298", "fo"); c.put("299", "gl");
        c.put("350", "gi"); c.put("351", "pt"); c.put("352", "lu"); c.put("353", "ie");
        c.put("354", "is"); c.put("355", "al"); c.put("356", "mt"); c.put("357", "cy");
        c.put("358", "fi"); c.put("359", "bg"); c.put("370", "lt"); c.put("371", "lv");
        c.put("372", "ee"); c.put("373", "md"); c.put("374", "am"); c.put("375", "by");
        c.put("376", "ad"); c.put("377", "mc"); c.put("378", "sm"); c.put("379", "va");
        c.put("380", "ua"); c.put("381", "rs"); c.put("382", "me"); c.put("383", "xk");
        c.put("385", "hr"); c.put("386", "si"); c.put("387", "ba"); c.put("389", "mk");
        c.put("420", "cz"); c.put("421", "sk"); c.put("423", "li");
        c.put("500", "fk"); c.put("501", "bz"); c.put("502", "gt"); c.put("503", "sv");
        c.put("504", "hn"); c.put("505", "ni"); c.put("506", "cr"); c.put("507", "pa");
        c.put("508", "pm"); c.put("509", "ht");
        c.put("590", "gp"); c.put("591", "bo"); c.put("592", "gy"); c.put("593", "ec");
        c.put("594", "gf"); c.put("595", "py"); c.put("596", "mq"); c.put("597", "sr");
        c.put("598", "uy"); c.put("599", "cw");
        c.put("670", "tl"); c.put("672", "nf"); c.put("673", "bn"); c.put("674", "nr");
        c.put("675", "pg"); c.put("676", "to"); c.put("677", "sb"); c.put("678", "vu");
        c.put("679", "fj"); c.put("680", "pw"); c.put("681", "wf"); c.put("682", "ck");
        c.put("683", "nu"); c.put("685", "ws"); c.put("686", "ki"); c.put("687", "nc");
        c.put("688", "tv"); c.put("689", "pf"); c.put("690", "tk"); c.put("691", "fm");
        c.put("692", "mh");
        c.put("850", "kp"); c.put("852", "hk"); c.put("853", "mo"); c.put("855", "kh");
        c.put("856", "la"); c.put("880", "bd"); c.put("886", "tw");
        c.put("960", "mv"); c.put("961", "lb"); c.put("962", "jo"); c.put("963", "sy");
        c.put("964", "iq"); c.put("965", "kw"); c.put("966", "sa"); c.put("967", "ye");
        c.put("968", "om"); c.put("970", "ps"); c.put("971", "ae"); c.put("972", "il");
        c.put("973", "bh"); c.put("974", "qa"); c.put("975", "bt"); c.put("976", "mn");
        c.put("977", "np"); c.put("992", "tj"); c.put("993", "tm"); c.put("994", "az");
        c.put("995", "ge"); c.put("996", "kg"); c.put("998", "uz");
        E164_CC3 = Collections.unmodifiableMap(c);
    }

    public static String normalizeCountryCode(String code) {
        if (code == null) return "";
        String c = code.trim().toLowerCase(Locale.ROOT);
        if ("uk".equals(c)) return "gb";
        if (c.length() != 2 || c.charAt(0) < 'a' || c.charAt(0) > 'z'
                || c.charAt(1) < 'a' || c.charAt(1) > 'z') {
            return "";
        }
        return c;
    }

    public static String simHomeCountry(String mccOrMccMnc) {
        if (mccOrMccMnc == null) return "";
        String raw = mccOrMccMnc.trim();
        if (raw.isEmpty()) return "";
        String head = raw.split("[-_/]")[0].replaceAll("\\D", "");
        if (head.isEmpty()) return "";
        if (head.length() >= 3) {
            head = head.substring(0, 3);
        } else {
            while (head.length() < 3) head = "0" + head;
        }
        String found = MCC_COUNTRY_MAP.get(head);
        return normalizeCountryCode(found);
    }

    public static String countryFromIccid(String iccid) {
        if (iccid == null) return "";
        String clean = iccid.replaceAll("\\D", "");
        if (clean.length() < 4 || !clean.startsWith("89")) return "";
        for (String[] entry : ICCID_PREFIX_TABLE) {
            if (clean.startsWith(entry[0])) {
                return normalizeCountryCode(entry[1]);
            }
        }
        return "";
    }

    public static String normalizeDialTarget(String raw) {
        if (raw == null) return "";
        String stripped = raw.trim().replaceAll("[\\s().-]", "");
        if (stripped.matches("\\d{2,6}")) {
            return stripped;
        }
        if (stripped.startsWith("00")) {
            return "+" + stripped.substring(2);
        }
        return stripped;
    }

    /**
     * Parses the destination ISO-3166-1 alpha-2 country from a dialed target or E.164 MSISDN.
     *
     * <ul>
     *   <li>{@code 2–6} digit short codes (including {@code 0044}/{@code 00441}) return {@code null}.</li>
     *   <li>{@code 00<digits>} (>6 digits) normalizes to {@code +<digits>} and resolves its country code.</li>
     *   <li>Single-leading-{@code 0} domestic trunk numbers return {@code null} (fail-open).</li>
     *   <li>{@code +1} requires at least 4 digits and disambiguates CA/territories vs US.</li>
     *   <li>{@code +7} requires at least 2 digits and disambiguates {@code +76}/{@code +77} -> {@code kz} vs {@code ru}.</li>
     * </ul>
     */
    public static String parseDialTargetCountry(String raw) {
        if (raw == null) return null;
        String stripped = raw.trim().replaceAll("[\\s().-]", "");
        if (stripped.isEmpty()) return null;

        // 2-6 digit short codes bypass cross-country checks (matches simCountry.js).
        if (stripped.matches("\\d{2,6}")) {
            return null;
        }
        // Convert international 00 prefix -> +; single-leading-0 trunk numbers fail open (null).
        if (stripped.startsWith("00")) {
            stripped = "+" + stripped.substring(2);
        }
        if (!stripped.startsWith("+")) {
            return null;
        }
        String digits = stripped.substring(1);
        if (digits.isEmpty() || !digits.matches("[1-9][0-9]*")) {
            return null;
        }

        if (digits.charAt(0) == '1') {
            if (digits.length() < 4) return null;
            String npa = digits.substring(1, 4);
            if (NANP_CANADA_NPAS.contains(npa)) return "ca";
            String territory = NANP_TERRITORY_NPAS.get(npa);
            return territory != null ? territory : "us";
        }
        if (digits.charAt(0) == '7') {
            if (digits.length() < 2) return null;
            return (digits.charAt(1) == '6' || digits.charAt(1) == '7') ? "kz" : "ru";
        }
        if (digits.length() >= 3) {
            String cc3 = E164_CC3.get(digits.substring(0, 3));
            if (cc3 != null) return normalizeCountryCode(cc3);
        }
        if (digits.length() >= 2) {
            String cc2 = E164_CC2.get(digits.substring(0, 2));
            if (cc2 != null) return normalizeCountryCode(cc2);
        }
        return null;
    }

    /**
     * Resolves SIM home country strictly from SIM identity fields:
     * {@code msisdn -> mcc/mcc_mnc -> iccid}. Never inspects {@code egress_country}.
     */
    public static String resolveLineHomeCountry(JSONObject line) {
        if (line == null) return "";
        JSONObject sim = line.optJSONObject("sim");

        // 1. Line's own MSISDN (msisdn -> number -> display_number -> sim.msisdn)
        String[] msisdnCandidates = {
            line.optString("msisdn"),
            line.optString("number"),
            line.optString("display_number"),
            sim == null ? "" : sim.optString("msisdn")
        };
        for (String msisdn : msisdnCandidates) {
            if (msisdn == null || msisdn.trim().isEmpty()) continue;
            String c = parseDialTargetCountry(msisdn);
            if (c != null && !c.isEmpty()) return normalizeCountryCode(c);
        }

        // 2. MCC / MCC-MNC
        String[] mccCandidates = {
            line.optString("mcc"),
            line.optString("mcc_mnc"),
            sim == null ? "" : sim.optString("mcc"),
            sim == null ? "" : sim.optString("mcc_mnc")
        };
        for (String candidate : mccCandidates) {
            String c = simHomeCountry(candidate);
            if (!c.isEmpty()) return c;
        }

        // 3. ICCID / card_id ITU-T E.118 prefix (never treats raw reader keys as ICCIDs)
        String[] iccidCandidates = {
            line.optString("card_id"),
            line.optString("iccid"),
            sim == null ? "" : sim.optString("iccid")
        };
        for (String candidate : iccidCandidates) {
            String c = countryFromIccid(candidate);
            if (!c.isEmpty()) return c;
        }

        return "";
    }

    public static String callingZone(String countryCode) {
        String c = normalizeCountryCode(countryCode);
        if (c.isEmpty()) return "";
        if (ZONE_PLUS_1.contains(c)) return "zone:+1";
        if (ZONE_PLUS_7.contains(c)) return "zone:+7";
        return c;
    }

    public static boolean isSameCallingZone(String a, String b) {
        String za = callingZone(a);
        String zb = callingZone(b);
        return !za.isEmpty() && za.equals(zb);
    }

    public static CrossCountryResult checkCrossCountryDial(JSONObject line, String dialTarget) {
        String normalized = normalizeDialTarget(dialTarget);
        String lineCountry = resolveLineHomeCountry(line);
        String targetCountry = parseDialTargetCountry(dialTarget);
        if (lineCountry.isEmpty() || targetCountry == null || targetCountry.isEmpty()) {
            return new CrossCountryResult(false, lineCountry, targetCountry == null ? "" : targetCountry, normalized);
        }
        boolean cross = !isSameCallingZone(lineCountry, targetCountry);
        return new CrossCountryResult(cross, lineCountry, targetCountry, normalized);
    }

    public static String countryDisplayLabel(Context context, String isoCode) {
        String c = normalizeCountryCode(isoCode);
        if (c.isEmpty()) return "";
        String upper = c.toUpperCase(Locale.ROOT);
        try {
            Locale displayLocale = context != null
                ? context.getResources().getConfiguration().getLocales().get(0)
                : Locale.getDefault();
            String name = new Locale.Builder().setRegion(upper).build().getDisplayCountry(displayLocale);
            if (name != null && !name.isEmpty() && !name.equalsIgnoreCase(upper)) {
                return name + " (" + upper + ")";
            }
        } catch (RuntimeException ignored) {
        }
        return upper;
    }
}
