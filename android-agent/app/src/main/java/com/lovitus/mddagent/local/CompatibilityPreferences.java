package com.lovitus.mddagent.local;

import android.content.Context;
import android.content.SharedPreferences;
import android.os.Build;

import java.util.Collections;
import java.util.HashMap;
import java.util.Map;
import java.util.function.LongSupplier;

/**
 * Persistent preference and manual-verification ledger for PhoneLink OEM compatibility workarounds
 * (Voice Uplink routing and OEM/MIUI SMS security prompts).
 *
 * <p>Design guarantees:
 * <ul>
 *   <li>Defaults to zero-root, safe standard behavior ({@link #VOICE_STRATEGY_AUTO} and
 *       {@link #SMS_STRATEGY_OEM_GUIDE}).</li>
 *   <li>Manual verification marks are bound to {@code (strategy, Build.FINGERPRINT)} so switching
 *       strategies or installing a ROM OTA automatically requires re-verification.</li>
 *   <li>Pure JVM-testable via {@link KeyValueStore}, injectable fingerprint, and clock.</li>
 * </ul>
 */
public final class CompatibilityPreferences {
    public static final String PREFS_NAME = "mdd_compat_preferences";

    public static final String VOICE_STRATEGY_AUTO = "auto";
    public static final String VOICE_STRATEGY_NONROOT_VOICE_TX = "nonroot_voice_tx";
    public static final String VOICE_STRATEGY_ROOT_TINYMIX = "root_tinymix_uplink";
    public static final String VOICE_STRATEGY_ROOT_RUNTIME_BIND = "root_runtime_bind_policy";

    public static final String SMS_STRATEGY_OEM_GUIDE = "oem_guide";
    public static final String SMS_STRATEGY_ROOT_APPOPS = "root_appops";
    public static final String SMS_STRATEGY_ROOT_ISMS = "root_isms_dispatch";

    private static final String KEY_VOICE_STRATEGY = "voice_strategy";
    private static final String KEY_VOICE_VERIFIED = "voice_verified";
    private static final String KEY_VOICE_VERIFIED_STRATEGY = "voice_verified_strategy";
    private static final String KEY_VOICE_VERIFIED_FP = "voice_verified_fp";
    private static final String KEY_VOICE_VERIFIED_AT = "voice_verified_at_ms";
    private static final String KEY_VOICE_DIAG_SUMMARY = "voice_diag_summary";
    private static final String KEY_VOICE_TINYMIX_CONTROLS = "voice_tinymix_controls";

    private static final String KEY_SMS_STRATEGY = "sms_strategy";
    private static final String KEY_SMS_VERIFIED = "sms_verified";
    private static final String KEY_SMS_VERIFIED_STRATEGY = "sms_verified_strategy";
    private static final String KEY_SMS_VERIFIED_FP = "sms_verified_fp";
    private static final String KEY_SMS_VERIFIED_AT = "sms_verified_at_ms";
    private static final String KEY_SMS_DIAG_SUMMARY = "sms_diag_summary";
    private static final String KEY_ROOT_SMS_OP_JOURNAL = "root_sms_op_journal_v1";
    private static final int MAX_PERSISTED_ROOT_SMS_OPS = 2048;

    public interface KeyValueStore {
        String getString(String key, String defValue);
        boolean getBoolean(String key, boolean defValue);
        long getLong(String key, long defValue);
        void putString(String key, String value);
        default void putStringSync(String key, String value) { putString(key, value); }
        void putBoolean(String key, boolean value);
        void putLong(String key, long value);
    }

    public static final class InMemoryStore implements KeyValueStore {
        private final Map<String, Object> map = new HashMap<>();

        @Override public synchronized String getString(String key, String defValue) {
            Object v = map.get(key);
            return v instanceof String ? (String) v : defValue;
        }

        @Override public synchronized boolean getBoolean(String key, boolean defValue) {
            Object v = map.get(key);
            return v instanceof Boolean ? (Boolean) v : defValue;
        }

        @Override public synchronized long getLong(String key, long defValue) {
            Object v = map.get(key);
            return v instanceof Long ? (Long) v : defValue;
        }

        @Override public synchronized void putString(String key, String value) {
            map.put(key, value == null ? "" : value);
        }

        @Override public synchronized void putBoolean(String key, boolean value) {
            map.put(key, value);
        }

        @Override public synchronized void putLong(String key, long value) {
            map.put(key, value);
        }
    }

    private static final class SharedPrefsStore implements KeyValueStore {
        private final SharedPreferences sp;

        SharedPrefsStore(SharedPreferences sp) {
            this.sp = sp;
        }

        @Override public String getString(String key, String defValue) {
            return sp.getString(key, defValue);
        }

        @Override public boolean getBoolean(String key, boolean defValue) {
            return sp.getBoolean(key, defValue);
        }

        @Override public long getLong(String key, long defValue) {
            return sp.getLong(key, defValue);
        }

        @Override public void putString(String key, String value) {
            sp.edit().putString(key, value == null ? "" : value).apply();
        }

        @Override public void putStringSync(String key, String value) {
            sp.edit().putString(key, value == null ? "" : value).commit();
        }

        @Override public void putBoolean(String key, boolean value) {
            sp.edit().putBoolean(key, value).apply();
        }

        @Override public void putLong(String key, long value) {
            sp.edit().putLong(key, value).apply();
        }
    }

    public static final class DomainState {
        public final String strategy;
        public final boolean verified;
        public final String verifiedStrategy;
        public final String verifiedFingerprint;
        public final long verifiedAtMs;
        public final String diagnosticSummary;

        public DomainState(String strategy, boolean verified, String verifiedStrategy,
                           String verifiedFingerprint, long verifiedAtMs, String diagnosticSummary) {
            this.strategy = strategy == null ? "" : strategy;
            this.verified = verified;
            this.verifiedStrategy = verifiedStrategy == null ? "" : verifiedStrategy;
            this.verifiedFingerprint = verifiedFingerprint == null ? "" : verifiedFingerprint;
            this.verifiedAtMs = Math.max(0L, verifiedAtMs);
            this.diagnosticSummary = diagnosticSummary == null ? "" : diagnosticSummary;
        }

        public boolean isVerifiedFor(String currentFingerprint) {
            String fp = currentFingerprint == null ? "" : currentFingerprint.trim();
            return verified
                && !strategy.isEmpty()
                && strategy.equals(verifiedStrategy)
                && !fp.isEmpty()
                && fp.equals(verifiedFingerprint);
        }
    }

    private final KeyValueStore store;
    private final String buildFingerprint;
    private final LongSupplier clockMs;

    public CompatibilityPreferences(Context context) {
        this(new SharedPrefsStore(context.getApplicationContext()
                .getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)),
            safeBuildFingerprint(),
            System::currentTimeMillis);
    }

    public CompatibilityPreferences(KeyValueStore store, String buildFingerprint, LongSupplier clockMs) {
        this.store = store == null ? new InMemoryStore() : store;
        String fp = buildFingerprint == null ? "" : buildFingerprint.trim();
        this.buildFingerprint = fp.isEmpty() ? "unknown" : fp;
        this.clockMs = clockMs == null ? System::currentTimeMillis : clockMs;
    }

    private static String safeBuildFingerprint() {
        try {
            String fp = Build.FINGERPRINT;
            if (fp != null && !fp.trim().isEmpty()) return fp.trim();
        } catch (Throwable ignored) {}
        return "unknown";
    }

    public static String normalizeVoiceStrategy(String raw) {
        if (raw == null) return VOICE_STRATEGY_AUTO;
        String s = raw.trim();
        if (VOICE_STRATEGY_NONROOT_VOICE_TX.equals(s)
                || VOICE_STRATEGY_ROOT_TINYMIX.equals(s)
                || VOICE_STRATEGY_ROOT_RUNTIME_BIND.equals(s)) {
            return s;
        }
        return VOICE_STRATEGY_AUTO;
    }

    public static String normalizeSmsStrategy(String raw) {
        if (raw == null) return SMS_STRATEGY_OEM_GUIDE;
        String s = raw.trim();
        if (SMS_STRATEGY_ROOT_APPOPS.equals(s) || SMS_STRATEGY_ROOT_ISMS.equals(s)) {
            return s;
        }
        return SMS_STRATEGY_OEM_GUIDE;
    }

    public static boolean isRootVoiceStrategy(String strategy) {
        String s = normalizeVoiceStrategy(strategy);
        return VOICE_STRATEGY_ROOT_TINYMIX.equals(s) || VOICE_STRATEGY_ROOT_RUNTIME_BIND.equals(s);
    }

    public static boolean isRootSmsStrategy(String strategy) {
        String s = normalizeSmsStrategy(strategy);
        return SMS_STRATEGY_ROOT_APPOPS.equals(s) || SMS_STRATEGY_ROOT_ISMS.equals(s);
    }

    public String buildFingerprint() {
        return buildFingerprint;
    }

    public synchronized DomainState voiceState() {
        String strategy = normalizeVoiceStrategy(store.getString(KEY_VOICE_STRATEGY, VOICE_STRATEGY_AUTO));
        return new DomainState(
            strategy,
            store.getBoolean(KEY_VOICE_VERIFIED, false),
            store.getString(KEY_VOICE_VERIFIED_STRATEGY, ""),
            store.getString(KEY_VOICE_VERIFIED_FP, ""),
            store.getLong(KEY_VOICE_VERIFIED_AT, 0L),
            store.getString(KEY_VOICE_DIAG_SUMMARY, ""));
    }

    public synchronized DomainState smsState() {
        String strategy = normalizeSmsStrategy(store.getString(KEY_SMS_STRATEGY, SMS_STRATEGY_OEM_GUIDE));
        return new DomainState(
            strategy,
            store.getBoolean(KEY_SMS_VERIFIED, false),
            store.getString(KEY_SMS_VERIFIED_STRATEGY, ""),
            store.getString(KEY_SMS_VERIFIED_FP, ""),
            store.getLong(KEY_SMS_VERIFIED_AT, 0L),
            store.getString(KEY_SMS_DIAG_SUMMARY, ""));
    }

    public synchronized boolean isVoiceVerified() {
        return voiceState().isVerifiedFor(buildFingerprint);
    }

    public synchronized boolean isSmsVerified() {
        return smsState().isVerifiedFor(buildFingerprint);
    }

    public synchronized void setVoiceStrategy(String rawStrategy) {
        String next = normalizeVoiceStrategy(rawStrategy);
        String prev = normalizeVoiceStrategy(store.getString(KEY_VOICE_STRATEGY, VOICE_STRATEGY_AUTO));
        store.putString(KEY_VOICE_STRATEGY, next);
        if (!next.equals(prev)) {
            clearVoiceVerification();
        }
    }

    public synchronized void markVoiceVerified() {
        String cur = normalizeVoiceStrategy(store.getString(KEY_VOICE_STRATEGY, VOICE_STRATEGY_AUTO));
        store.putBoolean(KEY_VOICE_VERIFIED, true);
        store.putString(KEY_VOICE_VERIFIED_STRATEGY, cur);
        store.putString(KEY_VOICE_VERIFIED_FP, buildFingerprint);
        store.putLong(KEY_VOICE_VERIFIED_AT, clockMs.getAsLong());
    }

    public synchronized void clearVoiceVerification() {
        store.putBoolean(KEY_VOICE_VERIFIED, false);
        store.putString(KEY_VOICE_VERIFIED_STRATEGY, "");
        store.putString(KEY_VOICE_VERIFIED_FP, "");
        store.putLong(KEY_VOICE_VERIFIED_AT, 0L);
    }

    public synchronized void setVoiceDiagnosticSummary(String summary) {
        store.putString(KEY_VOICE_DIAG_SUMMARY, summary == null ? "" : summary.trim());
    }

    public synchronized java.util.List<String> getSavedTinymixControls() {
        String raw = store.getString(KEY_VOICE_TINYMIX_CONTROLS, "");
        if (raw == null || raw.trim().isEmpty()) return Collections.emptyList();
        java.util.List<String> out = new java.util.ArrayList<>();
        for (String line : raw.split("\n")) {
            String trimmed = line.trim();
            if (!trimmed.isEmpty()) out.add(trimmed);
        }
        return Collections.unmodifiableList(out);
    }

    public synchronized void setSavedTinymixControls(java.util.List<String> controls) {
        if (controls == null || controls.isEmpty()) {
            store.putStringSync(KEY_VOICE_TINYMIX_CONTROLS, "");
            return;
        }
        StringBuilder sb = new StringBuilder();
        for (String c : controls) {
            if (c == null || c.trim().isEmpty()) continue;
            if (sb.length() > 0) sb.append('\n');
            sb.append(c.trim());
        }
        // Synchronous commit so crash-recovery cleanup always sees enabled controls after SIGKILL.
        store.putStringSync(KEY_VOICE_TINYMIX_CONTROLS, sb.toString());
    }

    /**
     * Durable crash-safe paid-SMS operation journal (bounded to 256 entries, committed synchronously
     * BEFORE invoking {@link RootSmsHelper}) so a process crash after ISms dispatch can NEVER
     * re-send the same paid {@code operation_id}.
     */
    public synchronized String lookupPersistedRootSmsOp(String operationId) {
        if (operationId == null || operationId.trim().isEmpty()) return null;
        java.util.LinkedHashMap<String, String> journal = loadRootSmsJournalLocked();
        return journal.get(operationId.trim());
    }

    public synchronized void recordPersistedRootSmsOpSync(String operationId, String fingerprint) {
        if (operationId == null || operationId.trim().isEmpty()) return;
        java.util.LinkedHashMap<String, String> journal = loadRootSmsJournalLocked();
        String op = operationId.trim();
        journal.remove(op);
        journal.put(op, fingerprint == null ? "" : fingerprint);
        while (journal.size() > MAX_PERSISTED_ROOT_SMS_OPS) {
            String oldest = journal.keySet().iterator().next();
            journal.remove(oldest);
        }
        saveRootSmsJournalSyncLocked(journal);
    }

    public synchronized void removePersistedRootSmsOpSync(String operationId) {
        if (operationId == null || operationId.trim().isEmpty()) return;
        java.util.LinkedHashMap<String, String> journal = loadRootSmsJournalLocked();
        if (journal.remove(operationId.trim()) != null) {
            saveRootSmsJournalSyncLocked(journal);
        }
    }

    private java.util.LinkedHashMap<String, String> loadRootSmsJournalLocked() {
        java.util.LinkedHashMap<String, String> out = new java.util.LinkedHashMap<>();
        String raw = store.getString(KEY_ROOT_SMS_OP_JOURNAL, "");
        if (raw == null || raw.trim().isEmpty()) return out;
        try {
            org.json.JSONArray arr = new org.json.JSONArray(raw);
            for (int i = 0; i < arr.length(); i++) {
                org.json.JSONObject item = arr.optJSONObject(i);
                if (item == null) continue;
                String op = item.optString("op").trim();
                String fp = item.optString("fp");
                if (!op.isEmpty()) out.put(op, fp);
            }
        } catch (Throwable ignored) {}
        return out;
    }

    private void saveRootSmsJournalSyncLocked(java.util.LinkedHashMap<String, String> journal) {
        org.json.JSONArray arr = new org.json.JSONArray();
        for (Map.Entry<String, String> e : journal.entrySet()) {
            try {
                org.json.JSONObject item = new org.json.JSONObject();
                item.put("op", e.getKey());
                item.put("fp", e.getValue());
                arr.put(item);
            } catch (Throwable ignored) {}
        }
        store.putStringSync(KEY_ROOT_SMS_OP_JOURNAL, arr.toString());
    }

    public synchronized void setSmsStrategy(String rawStrategy) {
        String next = normalizeSmsStrategy(rawStrategy);
        String prev = normalizeSmsStrategy(store.getString(KEY_SMS_STRATEGY, SMS_STRATEGY_OEM_GUIDE));
        store.putString(KEY_SMS_STRATEGY, next);
        if (!next.equals(prev)) {
            clearSmsVerification();
        }
    }

    public synchronized void markSmsVerified() {
        String cur = normalizeSmsStrategy(store.getString(KEY_SMS_STRATEGY, SMS_STRATEGY_OEM_GUIDE));
        store.putBoolean(KEY_SMS_VERIFIED, true);
        store.putString(KEY_SMS_VERIFIED_STRATEGY, cur);
        store.putString(KEY_SMS_VERIFIED_FP, buildFingerprint);
        store.putLong(KEY_SMS_VERIFIED_AT, clockMs.getAsLong());
    }

    public synchronized void clearSmsVerification() {
        store.putBoolean(KEY_SMS_VERIFIED, false);
        store.putString(KEY_SMS_VERIFIED_STRATEGY, "");
        store.putString(KEY_SMS_VERIFIED_FP, "");
        store.putLong(KEY_SMS_VERIFIED_AT, 0L);
    }

    public synchronized void setSmsDiagnosticSummary(String summary) {
        store.putString(KEY_SMS_DIAG_SUMMARY, summary == null ? "" : summary.trim());
    }

    public synchronized void resetAll() {
        setVoiceStrategy(VOICE_STRATEGY_AUTO);
        clearVoiceVerification();
        setVoiceDiagnosticSummary("");
        setSavedTinymixControls(Collections.emptyList());
        setSmsStrategy(SMS_STRATEGY_OEM_GUIDE);
        clearSmsVerification();
        setSmsDiagnosticSummary("");
    }

    /**
     * Returns true when PhoneLink voice compatibility needs user attention in Settings -> Advanced Settings:
     * either ROM lacks {@code incall_music} routing, or user selected a non-default compatibility
     * strategy that has not yet been manually verified on the current ROM build.
     */
    public synchronized boolean needsVoiceCompatAttention(boolean companionActivated, String blockingReason) {
        if (!companionActivated) return false;
        DomainState st = voiceState();
        if (st.isVerifiedFor(buildFingerprint)) return false;
        if ("incall_music_unavailable".equals(blockingReason)) return true;
        return !VOICE_STRATEGY_AUTO.equals(st.strategy);
    }

    /**
     * Returns true when OEM/MIUI SMS compatibility needs user attention in Settings -> Advanced Settings:
     * either Companion detected missing OEM SMS ops / timeout, or user selected a Root SMS strategy
     * that has not yet been manually verified on the current ROM build.
     */
    public synchronized boolean needsSmsCompatAttention(boolean companionActivated, boolean oemSmsSetupNeeded) {
        if (!companionActivated) return false;
        DomainState st = smsState();
        if (st.isVerifiedFor(buildFingerprint)) return false;
        if (oemSmsSetupNeeded) return true;
        return !SMS_STRATEGY_OEM_GUIDE.equals(st.strategy);
    }

    public synchronized String structureKey() {
        DomainState v = voiceState();
        DomainState s = smsState();
        return v.strategy + ":" + v.isVerifiedFor(buildFingerprint) + ":" + v.verifiedAtMs + ":" + v.diagnosticSummary.hashCode()
            + "|" + s.strategy + ":" + s.isVerifiedFor(buildFingerprint) + ":" + s.verifiedAtMs + ":" + s.diagnosticSummary.hashCode();
    }
}
