package com.lovitus.mddagent;

import org.junit.Test;
import static org.junit.Assert.*;

public class UiFormatTest {
    @Test public void middleIccidPreservesPrefixAndSuffixWithoutOverflow(){
        assertEquals("894411…2420",UiLabels.middleIccid("8944110000000002420"));
        assertEquals("898520…0001",UiLabels.middleIccid("  89852000000000000001 "));
        assertEquals("8944112420",UiLabels.middleIccid("8944112420"));
        assertEquals("2420",UiLabels.middleIccid("2420"));
        assertEquals("",UiLabels.middleIccid(""));
        assertEquals("",UiLabels.middleIccid(null));
    }

    @Test public void verificationCodeExtractorFindsOtpAndIgnoresPhoneOrIccid(){
        assertEquals("482910",UiLabels.extractVerificationCode("【MDD】您的验证码是 482910，5分钟内有效，请勿泄露。"));
        assertEquals("739182",UiLabels.extractVerificationCode("Your verification code is: 739182. Valid for 10 minutes."));
        assertEquals("518204",UiLabels.extractVerificationCode("G-518204 is your Google verification code."));
        assertEquals("9042",UiLabels.extractVerificationCode("9042 为您的登录动态码，请勿告知他人。"));
        assertEquals("882319",UiLabels.extractVerificationCode("882319 is your one-time passcode."));
        assertEquals("",UiLabels.extractVerificationCode("Missed call from +447700900123 at 2026-12-02 18:30"));
        assertEquals("",UiLabels.extractVerificationCode("SIM ICCID 8944110000000002420 provisioned"));
        assertEquals("",UiLabels.extractVerificationCode("Hello, let's meet tomorrow afternoon!"));
    }

    @Test public void parseTimestampMsParsesIsoAndEpoch(){
        long utc=UiLabels.parseTimestampMs("2026-12-13T10:15:30Z");
        assertTrue(utc>1_700_000_000_000L);
        long earlier=UiLabels.parseTimestampMs("2026-12-13T09:15:30Z");
        assertEquals(3600_000L,utc-earlier);
        assertEquals(1_765_620_930_000L,UiLabels.parseTimestampMs("1765620930"));
        assertEquals(0L,UiLabels.parseTimestampMs("not-a-timestamp"));
        assertEquals(0L,UiLabels.parseTimestampMs(null));
    }
}
