package com.lovitus.mddagent.phonelink;

/**
 * Exact Java mirror of {@code go-runtime/telephony/ids.go:NormalizeBCDICCID}.
 *
 * <p>Admits strictly 10..22 ASCII decimal digits ({@code '0'..'9'}). Strips a single trailing
 * {@code 'F'}/{@code 'f'} ONLY when {@code bcdProven == true} (proven UICC EF_ICCID BCD pad
 * nibble). Non-decimal hexadecimal ICCIDs, multiple trailing {@code 'F'}s, or unproven trailing
 * {@code 'F'}s are quarantined fail-closed with {@code non_decimal_iccid_unsupported} — NEVER
 * truncated or hashed.
 */
public final class CompanionIccidValidator {
    public static final int MIN_DIGITS = 10;
    public static final int MAX_DIGITS = 22;
    public static final String ERR_NON_DECIMAL = "non_decimal_iccid_unsupported";

    public static final class Result {
        public final boolean valid;
        public final String canonicalIccid;
        public final String errorCode;

        private Result(boolean valid, String canonicalIccid, String errorCode) {
            this.valid = valid;
            this.canonicalIccid = canonicalIccid;
            this.errorCode = errorCode;
        }

        public static Result ok(String iccid) {
            return new Result(true, iccid, "");
        }

        public static Result quarantined(String code) {
            return new Result(false, "", code);
        }
    }

    private CompanionIccidValidator() {}

    public static Result normalize(String raw, boolean bcdProven) {
        if (raw == null || raw.isEmpty()) {
            return Result.quarantined(ERR_NON_DECIMAL);
        }
        String candidate = raw;
        if (bcdProven && (candidate.endsWith("F") || candidate.endsWith("f"))) {
            candidate = candidate.substring(0, candidate.length() - 1);
        }
        if (candidate.length() < MIN_DIGITS || candidate.length() > MAX_DIGITS) {
            return Result.quarantined(ERR_NON_DECIMAL);
        }
        for (int i = 0; i < candidate.length(); i++) {
            char c = candidate.charAt(i);
            if (c < '0' || c > '9') {
                return Result.quarantined(ERR_NON_DECIMAL);
            }
        }
        return Result.ok(candidate);
    }

    public static boolean isValidDecimal(String raw) {
        return normalize(raw, false).valid;
    }
}
