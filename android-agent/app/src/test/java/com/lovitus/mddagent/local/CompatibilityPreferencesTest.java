package com.lovitus.mddagent.local;

import org.junit.Test;

import java.util.Arrays;
import java.util.Collections;
import java.util.concurrent.atomic.AtomicLong;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

public class CompatibilityPreferencesTest {

    @Test
    public void defaultsAreSafeNonRootAndUnverified() {
        CompatibilityPreferences.InMemoryStore store = new CompatibilityPreferences.InMemoryStore();
        CompatibilityPreferences prefs = new CompatibilityPreferences(store, "xiaomi/polaris/13", () -> 1000L);

        assertEquals(CompatibilityPreferences.VOICE_STRATEGY_AUTO, prefs.voiceState().strategy);
        assertEquals(CompatibilityPreferences.SMS_STRATEGY_OEM_GUIDE, prefs.smsState().strategy);
        assertFalse(prefs.isVoiceVerified());
        assertFalse(prefs.isSmsVerified());
        assertFalse(prefs.needsVoiceCompatAttention(true, ""));
        assertFalse(prefs.needsSmsCompatAttention(true, false));
    }

    @Test
    public void detectedIssuesPromptUntilManuallyVerifiedAndResetOnStrategyOrOtaChange() {
        CompatibilityPreferences.InMemoryStore store = new CompatibilityPreferences.InMemoryStore();
        AtomicLong now = new AtomicLong(10_000L);
        CompatibilityPreferences prefs = new CompatibilityPreferences(store, "xiaomi/polaris/13-ota1", now::get);

        // Detected incall_music_unavailable prompts user to visit Advanced Settings.
        assertTrue(prefs.needsVoiceCompatAttention(true, "incall_music_unavailable"));
        assertFalse(prefs.needsVoiceCompatAttention(false, "incall_music_unavailable"));

        // Selecting a strategy keeps attention active until manually verified.
        prefs.setVoiceStrategy(CompatibilityPreferences.VOICE_STRATEGY_NONROOT_VOICE_TX);
        assertTrue(prefs.needsVoiceCompatAttention(true, "incall_music_unavailable"));
        assertTrue(prefs.needsVoiceCompatAttention(true, ""));

        // Manual verification marks resolved and suppresses prompt.
        prefs.markVoiceVerified();
        assertTrue(prefs.isVoiceVerified());
        assertEquals(10_000L, prefs.voiceState().verifiedAtMs);
        assertFalse(prefs.needsVoiceCompatAttention(true, "incall_music_unavailable"));

        // Switching to another strategy automatically clears manual verification.
        prefs.setVoiceStrategy(CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX);
        assertFalse(prefs.isVoiceVerified());
        assertTrue(prefs.needsVoiceCompatAttention(true, "incall_music_unavailable"));

        // Mark verified again, then simulate ROM OTA fingerprint change -> requires re-verification.
        now.set(20_000L);
        prefs.markVoiceVerified();
        assertTrue(prefs.isVoiceVerified());

        CompatibilityPreferences afterOta = new CompatibilityPreferences(store, "xiaomi/polaris/14-ota2", now::get);
        assertFalse(afterOta.isVoiceVerified());
        assertTrue(afterOta.needsVoiceCompatAttention(true, "incall_music_unavailable"));
    }

    @Test
    public void smsCompatPromptsOnOemMissingOpsAndClearsWhenVerifiedOrReset() {
        CompatibilityPreferences.InMemoryStore store = new CompatibilityPreferences.InMemoryStore();
        CompatibilityPreferences prefs = new CompatibilityPreferences(store, "xiaomi/renoir/13", () -> 5000L);

        assertTrue(prefs.needsSmsCompatAttention(true, true));
        prefs.setSmsStrategy(CompatibilityPreferences.SMS_STRATEGY_ROOT_APPOPS);
        assertTrue(prefs.needsSmsCompatAttention(true, false));

        prefs.markSmsVerified();
        assertTrue(prefs.isSmsVerified());
        assertFalse(prefs.needsSmsCompatAttention(true, true));

        prefs.clearSmsVerification();
        assertFalse(prefs.isSmsVerified());
        assertTrue(prefs.needsSmsCompatAttention(true, true));

        prefs.setSavedTinymixControls(Arrays.asList(
            "Incall_Music Audio Mixer MultiMedia1",
            "Incall_Music Audio Mixer MultiMedia2"));
        assertEquals(2, prefs.getSavedTinymixControls().size());

        prefs.resetAll();
        assertEquals(CompatibilityPreferences.VOICE_STRATEGY_AUTO, prefs.voiceState().strategy);
        assertEquals(CompatibilityPreferences.SMS_STRATEGY_OEM_GUIDE, prefs.smsState().strategy);
        assertEquals(Collections.emptyList(), prefs.getSavedTinymixControls());
    }
}
