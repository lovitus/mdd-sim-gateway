package com.lovitus.mddagent.local;

import android.content.Context;
import android.media.AudioManager;
import android.se.omapi.Channel;
import android.se.omapi.Reader;
import android.se.omapi.SEService;
import android.se.omapi.Session;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.BufferedWriter;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStreamWriter;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.NoSuchElementException;
import java.util.TreeMap;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.locks.ReentrantLock;
import java.util.function.Supplier;

/**
 * Dual-tier port for removable eSIM LPA management in Android physical SIM slots
 * ({@code "internal-slot:<slotIndex>"}).
 *
 * <ul>
 *   <li>Slot discovery merges standard Android OMAPI {@link SEService} ({@code SIM1 -> 0},
 *       {@code SIM2 -> 1}, {@code SIM -> 0}) with {@link PhoneLinkCompanionController#listEsimSlots()}.</li>
 *   <li>Logical channel opening tries Tier 1 (standard Android OMAPI) first so white cards whose
 *       ARA-M permits this app work without PhoneLink Companion; on {@link SecurityException}
 *       (ARA-M mismatch) or absent/disconnected OMAPI reader, automatically falls back to Tier 2
 *       ({@link PhoneLinkCompanionController#executeEsimJson(JSONObject)}).</li>
 *   <li>If OMAPI fails with {@link SecurityException} and Companion is not activated, throws a
 *       clear actionable {@link IOException} describing the ARA-M restriction and pointing to
 *       PhoneLink Companion activation in Settings.</li>
 *   <li>All eSIM writes are serialized per physical slot via a {@link ReentrantLock} AND bracketed
 *       by {@link PhoneLinkCompanionController#setSlotEsimBarrier(int, boolean, long)} +
 *       {@link PhoneLinkCompanionController#refreshStatus()} with guaranteed release in
 *       {@code finally}.</li>
 * </ul>
 */
public final class InternalSlotEsimPort implements AutoCloseable {
    public static final String TARGET_PREFIX = "internal-slot:";
    public static final String GSMA_ISDR_AID_HEX = "A0000005591010FFFFFFFF8900000100";

    public static String slotKey(int slotIndex) {
        if (slotIndex < 0) {
            throw new IllegalArgumentException("slotIndex must be >= 0");
        }
        return TARGET_PREFIX + slotIndex;
    }

    public static boolean isInternalSlotKey(String key) {
        return parseSlotIndex(key) >= 0;
    }

    public static int parseSlotIndex(String key) {
        if (key == null || !key.startsWith(TARGET_PREFIX)) return -1;
        String suffix = key.substring(TARGET_PREFIX.length()).trim();
        if (suffix.isEmpty()) return -1;
        try {
            int idx = Integer.parseInt(suffix);
            return idx >= 0 ? idx : -1;
        } catch (NumberFormatException ignored) {
            return -1;
        }
    }

    /** Parses standard Android OMAPI SIM reader names ({@code SIM1->0, SIM2->1, SIM->0}). */
    public static int parseOmapiSlotIndex(String readerName) {
        if (readerName == null) return -1;
        String upper = readerName.trim().toUpperCase(Locale.ROOT);
        if (upper.startsWith("OMAPI-")) {
            upper = upper.substring("OMAPI-".length()).trim();
        }
        if ("SIM".equals(upper)) return 0;
        if (!upper.startsWith("SIM")) return -1;
        String suffix = upper.substring("SIM".length()).trim();
        if (suffix.isEmpty()) return 0;
        try {
            int oneBased = Integer.parseInt(suffix);
            return oneBased >= 1 ? oneBased - 1 : -1;
        } catch (NumberFormatException ignored) {
            return -1;
        }
    }

    /** Discovered physical SIM slot summary merged from OMAPI, PhoneLink Companion, and optional Root helper. */
    public static final class InternalSlotInfo {
        public final int slotIndex;
        public final String targetKey;
        public final int subId;
        public final boolean cardPresent;
        public final boolean omapiAvailable;
        public final boolean companionAvailable;
        public final boolean rootAvailable;
        public final boolean isEuiccHint;
        public final String eidHint;
        public final String displayName;
        public final String omapiReaderName;

        public InternalSlotInfo(int slotIndex, int subId, boolean cardPresent,
                                boolean omapiAvailable, boolean companionAvailable,
                                boolean isEuiccHint, String eidHint,
                                String displayName, String omapiReaderName) {
            this(slotIndex, subId, cardPresent, omapiAvailable, companionAvailable, false,
                isEuiccHint, eidHint, displayName, omapiReaderName);
        }

        public InternalSlotInfo(int slotIndex, int subId, boolean cardPresent,
                                boolean omapiAvailable, boolean companionAvailable,
                                boolean rootAvailable,
                                boolean isEuiccHint, String eidHint,
                                String displayName, String omapiReaderName) {
            this.slotIndex = slotIndex;
            this.targetKey = slotKey(slotIndex);
            this.subId = subId;
            this.cardPresent = cardPresent;
            this.omapiAvailable = omapiAvailable;
            this.companionAvailable = companionAvailable;
            this.rootAvailable = rootAvailable;
            this.isEuiccHint = isEuiccHint;
            this.eidHint = eidHint == null ? "" : eidHint;
            this.displayName = displayName == null ? "" : displayName;
            this.omapiReaderName = omapiReaderName == null ? "" : omapiReaderName;
        }
    }

    /** Slot discovered via OMAPI {@link SEService}. */
    public static final class OmapiSlot {
        public final int slotIndex;
        public final String readerName;
        public final boolean cardPresent;

        public OmapiSlot(int slotIndex, String readerName, boolean cardPresent) {
            this.slotIndex = slotIndex;
            this.readerName = readerName == null ? "" : readerName;
            this.cardPresent = cardPresent;
        }
    }

    /** Tier 1 OMAPI backend (injectable for deterministic JVM tests). */
    public interface OmapiBackend extends AutoCloseable {
        List<OmapiSlot> listSlots();

        /**
         * Opens a logical channel on {@code slotIndex}. Returns {@code null} when the OMAPI
         * reader for {@code slotIndex} is absent or disconnected so Tier 2 Companion can run.
         */
        InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2)
            throws IOException, SecurityException;

        @Override
        default void close() {}
    }

    /** Tier 2 PhoneLink Companion backend (injectable for deterministic JVM tests). */
    public interface CompanionBackend {
        boolean isActivated();
        List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots();
        JSONObject executeEsimJson(JSONObject req);
        boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs);
        default JSONObject setSlotEsimBarrierJson(int slotIndex, boolean active, long ttlMs) {
            boolean ok = setSlotEsimBarrier(slotIndex, active, ttlMs);
            JSONObject obj = new JSONObject();
            try {
                obj.put("ok", ok);
                if (!ok) {
                    obj.put("error_code", "slot_barrier_rejected");
                    obj.put("error", "PhoneLink Companion rejected slot eSIM barrier");
                }
            } catch (JSONException ignored) {}
            return obj;
        }
        void refreshStatus();
        default int subIdForSlot(int slotIndex) { return -1; }
        default String displayNameForSlot(int slotIndex) { return ""; }
    }

    /**
     * Opt-in Tier 3 Root ({@code su} + {@code app_process} {@link RootEsimHelper}) backend
     * (injectable for deterministic JVM tests). Never invoked unless {@code root_internal_esim_enabled}
     * is explicitly opted in by the user.
     */
    public interface RootBackend extends AutoCloseable {
        boolean isSuBinaryPresent();
        List<PhoneLinkCompanionController.EsimSlotDescriptor> listSlots();
        JSONObject executeEsimJson(JSONObject req);
        default void setEnabled(boolean enabled) {
            if (!enabled) {
                close();
            }
        }

        @Override
        default void close() {}
    }

    /** Local cellular in-call guard (protects Tier 1 OMAPI, Tier 2 Companion, and Tier 3 Root). */
    public interface CallBusyChecker {
        boolean isLocalCellularCallActive();
    }

    /** ReentrantLock + Companion slot barrier lease with idempotent release in {@code finally}. */
    public final class SlotBarrierLease implements AutoCloseable {
        private final int slotIndex;
        private final ReentrantLock lock;
        private final boolean companionBarrierRequested;
        private final AtomicBoolean released = new AtomicBoolean();

        SlotBarrierLease(int slotIndex, ReentrantLock lock, boolean companionBarrierRequested) {
            this.slotIndex = slotIndex;
            this.lock = lock;
            this.companionBarrierRequested = companionBarrierRequested;
        }

        @Override
        public void close() {
            if (!released.compareAndSet(false, true)) return;
            try {
                CompanionBackend cb = companionBackend;
                if (cb != null && (companionBarrierRequested || cb.isActivated())) {
                    try {
                        cb.setSlotEsimBarrier(slotIndex, false, 0L);
                    } catch (Exception ignored) {
                    }
                    try {
                        cb.refreshStatus();
                    } catch (Exception ignored) {
                    }
                }
            } finally {
                lock.unlock();
            }
        }
    }

    private final OmapiBackend omapiBackend;
    private final CompanionBackend companionBackend;
    private final RootBackend rootBackend;
    private final CallBusyChecker callBusyChecker;
    private final ConcurrentHashMap<Integer, ReentrantLock> slotLocks = new ConcurrentHashMap<>();
    private final ConcurrentHashMap<Integer, String> gsmaIsdrRestrictionBySlot = new ConcurrentHashMap<>();
    private volatile boolean rootInternalEsimEnabled;

    public InternalSlotEsimPort(Context context, Supplier<PhoneLinkCompanionController> companionSupplier) {
        this(
            context == null ? null : new AndroidOmapiBackend(context.getApplicationContext()),
            new PhoneLinkCompanionBackend(companionSupplier),
            context == null ? null : new SuAppProcessRootBackend(context.getApplicationContext()),
            defaultCallBusyChecker(context == null ? null : context.getApplicationContext(), companionSupplier)
        );
    }

    public InternalSlotEsimPort(OmapiBackend omapiBackend, CompanionBackend companionBackend) {
        this(omapiBackend, companionBackend, null, () -> false);
    }

    public InternalSlotEsimPort(OmapiBackend omapiBackend, CompanionBackend companionBackend,
                                CallBusyChecker callBusyChecker) {
        this(omapiBackend, companionBackend, null, callBusyChecker);
    }

    public InternalSlotEsimPort(OmapiBackend omapiBackend, CompanionBackend companionBackend,
                                RootBackend rootBackend, CallBusyChecker callBusyChecker) {
        this.omapiBackend = omapiBackend;
        this.companionBackend = companionBackend;
        this.rootBackend = rootBackend;
        this.callBusyChecker = callBusyChecker == null ? () -> false : callBusyChecker;
    }

    public boolean isRootInternalEsimEnabled() {
        return rootInternalEsimEnabled;
    }

    public void setRootInternalEsimEnabled(boolean enabled) {
        this.rootInternalEsimEnabled = enabled;
        if (rootBackend != null) {
            try {
                rootBackend.setEnabled(enabled);
            } catch (Exception ignored) {
            }
        }
    }

    public boolean isSuBinaryPresent() {
        return rootBackend != null && rootBackend.isSuBinaryPresent();
    }

    public boolean hasIsdrRestrictionDiagnostic(String readerKey) {
        if (!isInternalSlotKey(readerKey)) return false;
        String msg = gsmaIsdrRestrictionBySlot.get(parseSlotIndex(readerKey));
        return msg != null && !msg.isEmpty();
    }

    private static CallBusyChecker defaultCallBusyChecker(Context appContext,
                                                          Supplier<PhoneLinkCompanionController> companionSupplier) {
        return () -> {
            PhoneLinkCompanionController plc = companionSupplier == null ? null : companionSupplier.get();
            if (plc != null && plc.hasActiveVoiceHalLease()) {
                return true;
            }
            if (appContext != null) {
                try {
                    AudioManager am = appContext.getSystemService(AudioManager.class);
                    if (am != null) {
                        int mode = am.getMode();
                        if (mode == AudioManager.MODE_IN_CALL || mode == AudioManager.MODE_RINGTONE) {
                            return true;
                        }
                    }
                } catch (Throwable ignored) {
                }
            }
            return false;
        };
    }

    public void clearSlotDiagnostic(int slotIndex) {
        if (slotIndex >= 0) {
            gsmaIsdrRestrictionBySlot.remove(slotIndex);
        }
    }

    /**
     * Enriches generic {@code "eUICC application not found"} errors on internal slots when
     * Tier 1 OMAPI was blocked by ARA-M and Tier 2 hit AOSP's {@code isdr_restricted} check on
     * standard GSMA ISD-R (with no vendor ISD-R AID present on the card).
     */
    public String enrichInternalSlotError(String readerKey, String rawError) {
        if (!isInternalSlotKey(readerKey) || rawError == null || rawError.isEmpty()) {
            return rawError;
        }
        int slotIndex = parseSlotIndex(readerKey);
        String restriction = gsmaIsdrRestrictionBySlot.get(slotIndex);
        if (restriction != null && !restriction.isEmpty()
                && rawError.toLowerCase(Locale.ROOT).contains("euicc application not found")) {
            return restriction;
        }
        return rawError;
    }

    public List<InternalSlotInfo> listInternalSlots() {
        Map<Integer, SlotAccumulator> merged = new TreeMap<>();

        if (omapiBackend != null) {
            try {
                List<OmapiSlot> omapiSlots = omapiBackend.listSlots();
                if (omapiSlots != null) {
                    for (OmapiSlot s : omapiSlots) {
                        if (s == null || s.slotIndex < 0) continue;
                        SlotAccumulator acc = merged.computeIfAbsent(s.slotIndex, SlotAccumulator::new);
                        acc.omapiAvailable = true;
                        if (s.cardPresent) acc.cardPresent = true;
                        if (!s.readerName.isEmpty()) acc.omapiReaderName = s.readerName;
                    }
                }
            } catch (Throwable ignored) {
            }
        }

        if (companionBackend != null && companionBackend.isActivated()) {
            try {
                List<PhoneLinkCompanionController.EsimSlotDescriptor> compSlots = companionBackend.listEsimSlots();
                if (compSlots != null) {
                    for (PhoneLinkCompanionController.EsimSlotDescriptor s : compSlots) {
                        if (s == null || s.slotIndex < 0) continue;
                        if (!s.cardPresent && !merged.containsKey(s.slotIndex)) continue;
                        SlotAccumulator acc = merged.computeIfAbsent(s.slotIndex, SlotAccumulator::new);
                        acc.companionAvailable = true;
                        if (s.cardPresent) acc.cardPresent = true;
                        if (s.subId > 0) acc.subId = s.subId;
                        if (s.isEuiccHint) acc.isEuiccHint = true;
                        if (!s.eidHint.isEmpty()) acc.eidHint = s.eidHint;
                        if (!s.displayName.isEmpty()) acc.displayName = s.displayName;
                    }
                }
            } catch (Throwable ignored) {
            }
        }

        if (rootInternalEsimEnabled && rootBackend != null) {
            try {
                List<PhoneLinkCompanionController.EsimSlotDescriptor> rootSlots = rootBackend.listSlots();
                if (rootSlots != null) {
                    for (PhoneLinkCompanionController.EsimSlotDescriptor s : rootSlots) {
                        if (s == null || s.slotIndex < 0) continue;
                        if (!s.cardPresent && !merged.containsKey(s.slotIndex)) continue;
                        SlotAccumulator acc = merged.computeIfAbsent(s.slotIndex, SlotAccumulator::new);
                        acc.rootAvailable = true;
                        if (s.cardPresent) acc.cardPresent = true;
                        if (acc.subId <= 0 && s.subId > 0) acc.subId = s.subId;
                        if (s.isEuiccHint) acc.isEuiccHint = true;
                        if (acc.eidHint.isEmpty() && !s.eidHint.isEmpty()) acc.eidHint = s.eidHint;
                        if (acc.displayName.isEmpty() && !s.displayName.isEmpty()) acc.displayName = s.displayName;
                    }
                }
            } catch (Throwable ignored) {
            }
        }

        List<InternalSlotInfo> out = new ArrayList<>();
        for (SlotAccumulator acc : merged.values()) {
            if (!acc.cardPresent) continue;
            if (acc.subId <= 0 && companionBackend != null) {
                int sub = companionBackend.subIdForSlot(acc.slotIndex);
                if (sub > 0) {
                    acc.subId = sub;
                }
            }
            if (acc.displayName.isEmpty() && companionBackend != null) {
                String dn = companionBackend.displayNameForSlot(acc.slotIndex);
                if (dn != null && !dn.isEmpty()) acc.displayName = dn;
            }
            out.add(acc.build());
        }
        return Collections.unmodifiableList(out);
    }

    /** Creates an APDU translator bound to physical {@code slotIndex} with OMAPI -> Companion fallback. */
    public InternalSlotApduTranslator newTranslator(int slotIndex) {
        if (slotIndex < 0) {
            throw new IllegalArgumentException("slotIndex must be >= 0");
        }
        gsmaIsdrRestrictionBySlot.remove(slotIndex);
        return new InternalSlotApduTranslator((aid, p2) -> openDualTierChannel(slotIndex, aid, p2));
    }

    /**
     * Acquires per-slot write serialization lock and raises Companion {@code set_slot_barrier}
     * (when Companion is activated) so hosted SMS/voice on this slot are paused during eSIM writes.
     * Fails closed if a local cellular call is active or Companion rejects the barrier.
     */
    public SlotBarrierLease beginSlotWriteBarrier(int slotIndex, long ttlMs) throws IOException {
        if (slotIndex < 0) {
            throw new IllegalArgumentException("slotIndex must be >= 0");
        }
        ReentrantLock lock = slotLocks.computeIfAbsent(slotIndex, ignored -> new ReentrantLock(true));
        lock.lock();
        boolean companionRequested = false;
        try {
            if (callBusyChecker != null && callBusyChecker.isLocalCellularCallActive()) {
                throw new IOException("SIM " + (slotIndex + 1) + " (Slot " + slotIndex
                    + ") busy: active cellular call in progress (call_busy)");
            }
            CompanionBackend cb = companionBackend;
            if (cb != null && cb.isActivated()) {
                JSONObject barrierResp = cb.setSlotEsimBarrierJson(slotIndex, true, Math.max(1000L, ttlMs));
                if (barrierResp == null || !barrierResp.optBoolean("ok", false)) {
                    String errCode = barrierResp == null ? "" : barrierResp.optString("error_code", "").trim();
                    String errMsg = barrierResp == null ? "" : barrierResp.optString("error", "").trim();
                    String detail;
                    if (!errMsg.isEmpty() && !errCode.isEmpty() && !errMsg.contains(errCode)) {
                        detail = errMsg + " (" + errCode + ")";
                    } else if (!errMsg.isEmpty()) {
                        detail = errMsg;
                    } else if (!errCode.isEmpty()) {
                        detail = "PhoneLink Companion rejected slot eSIM barrier (" + errCode + ")";
                    } else {
                        detail = "PhoneLink Companion rejected slot eSIM barrier (slot_barrier_rejected)";
                    }
                    throw new IOException(detail);
                }
                companionRequested = true;
                cb.refreshStatus();
            }
            return new SlotBarrierLease(slotIndex, lock, companionRequested);
        } catch (IOException | RuntimeException ex) {
            if (companionRequested && companionBackend != null) {
                try { companionBackend.setSlotEsimBarrier(slotIndex, false, 0L); } catch (Exception ignored) {}
                try { companionBackend.refreshStatus(); } catch (Exception ignored) {}
            }
            lock.unlock();
            throw ex;
        }
    }

    @Override
    public void close() {
        if (omapiBackend != null) {
            try {
                omapiBackend.close();
            } catch (Exception ignored) {
            }
        }
        if (rootBackend != null) {
            try {
                rootBackend.close();
            } catch (Exception ignored) {
            }
        }
    }

    private InternalSlotApduTranslator.OpenResult openDualTierChannel(int slotIndex, byte[] aid, int p2) throws IOException {
        if (callBusyChecker != null && callBusyChecker.isLocalCellularCallActive()) {
            throw new IOException("SIM " + (slotIndex + 1) + " (Slot " + slotIndex
                + ") busy: active cellular call in progress (call_busy)");
        }
        String aidHex = InternalSlotApduTranslator.toHexUpper(aid);
        SecurityException omapiSecurityError = null;
        IOException omapiIoError = null;

        // Tier 1: Standard Android OMAPI SEService (SIM<slotIndex+1>)
        if (omapiBackend != null) {
            try {
                InternalSlotApduTranslator.OpenResult omapiRes = omapiBackend.openChannel(slotIndex, aid, p2);
                if (omapiRes != null) {
                    if (!omapiRes.aidNotFound) {
                        gsmaIsdrRestrictionBySlot.remove(slotIndex);
                    }
                    return omapiRes;
                }
            } catch (SecurityException sec) {
                omapiSecurityError = sec;
            } catch (NoSuchElementException missing) {
                return InternalSlotApduTranslator.OpenResult.aidNotFound();
            } catch (IOException io) {
                omapiIoError = io;
            } catch (RuntimeException rt) {
                omapiIoError = new IOException("OMAPI logical channel failed: " + rt.getMessage(), rt);
            }
        }

        // Tier 2: PhoneLink Companion executeEsimJson (open_channel / transmit_apdu / close_channel)
        IOException companionFallbackError = null;
        if (companionBackend != null && companionBackend.isActivated()) {
            CompanionOpenAttempt compAttempt = openCompanionChannel(slotIndex, aidHex, p2, omapiSecurityError != null);
            if (compAttempt.result != null) {
                return compAttempt.result;
            }
            if (!compAttempt.allowTier3Fallback || !(rootInternalEsimEnabled && rootBackend != null)) {
                throw compAttempt.error;
            }
            companionFallbackError = compAttempt.error;
        }

        // Tier 3 (Opt-in): Root (su + app_process) OpenEUICC-compatible ITelephony bridge
        if (rootInternalEsimEnabled && rootBackend != null) {
            return openRootChannel(slotIndex, aidHex, p2);
        }

        if (companionFallbackError != null) {
            throw companionFallbackError;
        }
        if (omapiSecurityError != null) {
            String hint = isSuBinaryPresent()
                ? " Root (su) was detected on this device — you can alternatively enable Root Internal-Slot eSIM Mode in Settings."
                : "";
            String msg = "SIM " + (slotIndex + 1) + " (Slot " + slotIndex + ") blocked OMAPI eSIM access due to ARA-M "
                + "certificate restriction. Install and activate PhoneLink Companion in Settings to manage "
                + "removable eSIM cards on this slot." + hint;
            if (GSMA_ISDR_AID_HEX.equals(aidHex)) {
                gsmaIsdrRestrictionBySlot.put(slotIndex, msg);
            }
            throw new IOException(msg, omapiSecurityError);
        }
        if (omapiIoError != null) {
            throw omapiIoError;
        }
        String suHint = isSuBinaryPresent()
            ? " Root (su) is available — enable Root Internal-Slot eSIM Mode in Settings to access this slot."
            : "";
        throw new IOException(
            "SIM " + (slotIndex + 1) + " (Slot " + slotIndex + ") is unavailable via OMAPI and "
                + "PhoneLink Companion is not activated." + suHint);
    }

    private static final class CompanionOpenAttempt {
        final InternalSlotApduTranslator.OpenResult result;
        final IOException error;
        final boolean allowTier3Fallback;

        private CompanionOpenAttempt(InternalSlotApduTranslator.OpenResult result,
                                     IOException error,
                                     boolean allowTier3Fallback) {
            this.result = result;
            this.error = error;
            this.allowTier3Fallback = allowTier3Fallback;
        }

        static CompanionOpenAttempt ok(InternalSlotApduTranslator.OpenResult res) {
            return new CompanionOpenAttempt(res, null, false);
        }

        static CompanionOpenAttempt fail(IOException err, boolean allowTier3Fallback) {
            return new CompanionOpenAttempt(null, err, allowTier3Fallback);
        }
    }

    private CompanionOpenAttempt openCompanionChannel(int slotIndex, String aidHex,
                                                      int p2, boolean omapiAraBlocked) throws IOException {
        int subId = companionBackend.subIdForSlot(slotIndex);
        JSONObject req = new JSONObject();
        try {
            req.put("esim_op", "open_channel");
            req.put("slot_index", slotIndex);
            req.put("sub_id", subId);
            req.put("aid_hex", aidHex);
            req.put("p2", p2 & 0xFF);
        } catch (JSONException ex) {
            throw new IOException("Failed to build Companion open_channel request", ex);
        }

        JSONObject resp = companionBackend.executeEsimJson(req);
        if (resp == null) {
            return CompanionOpenAttempt.fail(
                new IOException("Companion open_channel returned null response"), true);
        }
        if (!resp.optBoolean("ok", false)) {
            int status = resp.optInt("status", -1);
            String swHex = resp.optString("sw_hex", "").trim().toUpperCase(Locale.ROOT);
            String errorCode = resp.optString("error_code", "").trim();
            String errorMsg = resp.optString("error", "").trim();
            if (status == 3 || "6A82".equals(swHex) || "aid_not_found".equals(errorCode)) {
                return CompanionOpenAttempt.ok(InternalSlotApduTranslator.OpenResult.aidNotFound());
            }
            if ("call_busy".equals(errorCode)) {
                return CompanionOpenAttempt.fail(
                    new IOException("SIM slot " + slotIndex + " busy: active cellular call in progress (call_busy)"), false);
            }
            if (status == 2 || "6A81".equals(swHex) || "missing_logical_channel".equals(errorCode)) {
                return CompanionOpenAttempt.fail(
                    new IOException("SIM slot " + slotIndex + " has no free logical channel (6A81)"), false);
            }
            if ("isdr_restricted".equals(errorCode)
                    || (omapiAraBlocked && GSMA_ISDR_AID_HEX.equals(aidHex))) {
                String rootHint = (!rootInternalEsimEnabled && isSuBinaryPresent())
                    ? " Root (su) was detected on this device — enable Root Internal-Slot eSIM Mode in Settings or the eSIM tab to access standard GSMA ISD-R."
                    : "";
                String msg = "SIM " + (slotIndex + 1) + " (Slot " + slotIndex + ") "
                    + (omapiAraBlocked ? "blocked OMAPI via ARA-M and " : "")
                    + "Android restricts privileged access to standard GSMA ISD-R (isdr_restricted); "
                    + "only removable eSIM cards exposing a vendor ISD-R AID (e.g. eSTK.me / 5ber / eSIM.me) "
                    + "or an ARA-M-permitted card can be managed in an internal tray." + rootHint;
                if (!rootInternalEsimEnabled || rootBackend == null) {
                    gsmaIsdrRestrictionBySlot.put(slotIndex, msg);
                }
                return CompanionOpenAttempt.fail(new IOException(msg), true);
            }
            boolean fallbackEligible = "open_channel_failed".equals(errorCode)
                || "telephony_unavailable".equals(errorCode)
                || "companion_not_bound".equals(errorCode)
                || "companion_binder_dead".equals(errorCode);
            String detail = !errorMsg.isEmpty() ? errorMsg : (!errorCode.isEmpty() ? errorCode : "Companion open_channel failed");
            return CompanionOpenAttempt.fail(new IOException(detail), fallbackEligible);
        }

        final String sessionToken = resp.optString("session_token", "").trim();
        if (sessionToken.isEmpty()) {
            return CompanionOpenAttempt.fail(
                new IOException("Companion open_channel missing session_token"), true);
        }
        gsmaIsdrRestrictionBySlot.remove(slotIndex);
        byte[] selectResp = InternalSlotApduTranslator.fromHex(resp.optString("select_response_hex", ""));
        InternalSlotApduTranslator.ChannelHandle handle = new CompanionChannelHandle(companionBackend, sessionToken);
        return CompanionOpenAttempt.ok(InternalSlotApduTranslator.OpenResult.opened(handle, selectResp));
    }

    private InternalSlotApduTranslator.OpenResult openRootChannel(int slotIndex, String aidHex, int p2) throws IOException {
        int subId = (companionBackend != null && companionBackend.isActivated())
            ? companionBackend.subIdForSlot(slotIndex)
            : -1;
        JSONObject req = new JSONObject();
        try {
            req.put("op", "open_channel");
            req.put("slot_index", slotIndex);
            req.put("sub_id", subId);
            req.put("aid_hex", aidHex);
            req.put("p2", p2 & 0xFF);
        } catch (JSONException ex) {
            throw new IOException("Failed to build Root open_channel request", ex);
        }

        JSONObject resp = rootBackend.executeEsimJson(req);
        if (resp == null) {
            throw new IOException("Root eSIM helper open_channel returned null response");
        }
        if (!resp.optBoolean("ok", false)) {
            int status = resp.optInt("status", -1);
            String swHex = resp.optString("sw_hex", "").trim().toUpperCase(Locale.ROOT);
            String errorCode = resp.optString("error_code", "").trim();
            String errorMsg = resp.optString("error", "").trim();
            if (status == 3 || "6A82".equals(swHex) || "aid_not_found".equals(errorCode)) {
                return InternalSlotApduTranslator.OpenResult.aidNotFound();
            }
            if (status == 2 || "6A81".equals(swHex) || "missing_logical_channel".equals(errorCode)) {
                throw new IOException("SIM slot " + slotIndex + " has no free logical channel (6A81)");
            }
            String detail = !errorMsg.isEmpty() ? errorMsg
                : (!errorCode.isEmpty() ? errorCode : "Root eSIM helper open_channel failed");
            throw new IOException("Root internal-slot eSIM open failed: " + detail);
        }

        final String sessionToken = resp.optString("session_token", "").trim();
        if (sessionToken.isEmpty()) {
            throw new IOException("Root eSIM helper open_channel missing session_token");
        }
        gsmaIsdrRestrictionBySlot.remove(slotIndex);
        byte[] selectResp = InternalSlotApduTranslator.fromHex(resp.optString("select_response_hex", ""));
        InternalSlotApduTranslator.ChannelHandle handle =
            new RootChannelHandle(rootBackend, sessionToken, () -> this.rootInternalEsimEnabled);
        return InternalSlotApduTranslator.OpenResult.opened(handle, selectResp);
    }

    private static final class RootChannelHandle implements InternalSlotApduTranslator.ChannelHandle {
        private final RootBackend rootBackend;
        private final String sessionToken;
        private final Supplier<Boolean> enabledSupplier;
        private final AtomicBoolean closed = new AtomicBoolean();

        RootChannelHandle(RootBackend rootBackend, String sessionToken, Supplier<Boolean> enabledSupplier) {
            this.rootBackend = rootBackend;
            this.sessionToken = sessionToken;
            this.enabledSupplier = enabledSupplier;
        }

        private boolean isEnabled() {
            return enabledSupplier == null || Boolean.TRUE.equals(enabledSupplier.get());
        }

        @Override
        public byte[] transmit(int baseCla, byte[] rawCmd) throws IOException {
            if (closed.get()) {
                throw new IOException("Root eUICC logical channel is closed");
            }
            if (!isEnabled()) {
                throw new IOException("Root internal-slot eSIM mode was disabled");
            }
            InternalSlotApduTranslator.ParsedApdu parsed = InternalSlotApduTranslator.parseIso7816Apdu(rawCmd, baseCla);
            JSONObject req = new JSONObject();
            try {
                req.put("op", "transmit_apdu");
                req.put("session_token", sessionToken);
                req.put("cla", parsed.cla);
                req.put("ins", parsed.ins);
                req.put("p1", parsed.p1);
                req.put("p2", parsed.p2);
                req.put("p3", parsed.p3);
                req.put("data_hex", parsed.dataHex);
            } catch (JSONException ex) {
                throw new IOException("Failed to build Root transmit_apdu request", ex);
            }
            JSONObject resp = rootBackend.executeEsimJson(req);
            if (resp == null) {
                throw new IOException("Root eSIM helper transmit_apdu returned null response");
            }
            if (!resp.optBoolean("ok", false)) {
                String msg = resp.optString("error", resp.optString("error_code", "Root transmit_apdu failed"));
                throw new IOException(msg);
            }
            byte[] rapdu = InternalSlotApduTranslator.fromHex(resp.optString("rapdu_hex", ""));
            if (rapdu.length < 2) {
                throw new IOException("Short R-APDU from Root transmit_apdu");
            }
            return rapdu;
        }

        @Override
        public void close() {
            if (!closed.compareAndSet(false, true)) return;
            if (!isEnabled()) return;
            try {
                JSONObject req = new JSONObject();
                req.put("op", "close_channel");
                req.put("session_token", sessionToken);
                rootBackend.executeEsimJson(req);
            } catch (Exception ignored) {
            }
        }
    }

    private static final class CompanionChannelHandle implements InternalSlotApduTranslator.ChannelHandle {
        private final CompanionBackend companion;
        private final String sessionToken;
        private final AtomicBoolean closed = new AtomicBoolean();

        CompanionChannelHandle(CompanionBackend companion, String sessionToken) {
            this.companion = companion;
            this.sessionToken = sessionToken;
        }

        @Override
        public byte[] transmit(int baseCla, byte[] rawCmd) throws IOException {
            if (closed.get()) {
                throw new IOException("Companion eUICC logical channel is closed");
            }
            InternalSlotApduTranslator.ParsedApdu parsed = InternalSlotApduTranslator.parseIso7816Apdu(rawCmd, baseCla);
            JSONObject req = new JSONObject();
            try {
                req.put("esim_op", "transmit_apdu");
                req.put("session_token", sessionToken);
                req.put("cla", parsed.cla);
                req.put("ins", parsed.ins);
                req.put("p1", parsed.p1);
                req.put("p2", parsed.p2);
                req.put("p3", parsed.p3);
                req.put("data_hex", parsed.dataHex);
            } catch (JSONException ex) {
                throw new IOException("Failed to build Companion transmit_apdu request", ex);
            }
            JSONObject resp = companion.executeEsimJson(req);
            if (resp == null) {
                throw new IOException("Companion transmit_apdu returned null response");
            }
            if (!resp.optBoolean("ok", false)) {
                String msg = resp.optString("error", resp.optString("error_code", "Companion transmit_apdu failed"));
                throw new IOException(msg);
            }
            byte[] rapdu = InternalSlotApduTranslator.fromHex(resp.optString("rapdu_hex", ""));
            if (rapdu.length < 2) {
                throw new IOException("Short R-APDU from Companion transmit_apdu");
            }
            return rapdu;
        }

        @Override
        public void close() {
            if (!closed.compareAndSet(false, true)) return;
            try {
                JSONObject req = new JSONObject();
                req.put("esim_op", "close_channel");
                req.put("session_token", sessionToken);
                companion.executeEsimJson(req);
            } catch (Exception ignored) {
            }
        }
    }

    private static final class SlotAccumulator {
        final int slotIndex;
        int subId = -1;
        boolean cardPresent;
        boolean omapiAvailable;
        boolean companionAvailable;
        boolean rootAvailable;
        boolean isEuiccHint;
        String eidHint = "";
        String displayName = "";
        String omapiReaderName = "";

        SlotAccumulator(int slotIndex) {
            this.slotIndex = slotIndex;
        }

        InternalSlotInfo build() {
            return new InternalSlotInfo(
                slotIndex, subId, cardPresent, omapiAvailable, companionAvailable, rootAvailable,
                isEuiccHint, eidHint, displayName, omapiReaderName
            );
        }
    }

    /** Production Tier 1 OMAPI backend over standard Android {@link SEService}. */
    private static final class AndroidOmapiBackend implements OmapiBackend {
        private static final long CONNECT_TIMEOUT_MS = 2_000L;
        private static final long RECONNECT_COOLDOWN_MS = 5_000L;
        private final Context appContext;
        private final Object lock = new Object();
        private SEService seService;
        private CountDownLatch connectedLatch;
        private long lastConnectFailureNanos;
        private boolean shutDown;

        AndroidOmapiBackend(Context appContext) {
            this.appContext = appContext;
        }

        private SEService ensureConnected() {
            if (appContext == null) return null;
            CountDownLatch latchToAwait;
            SEService serviceRef;
            SEService staleToShutdown = null;
            long nowNs = System.nanoTime();
            synchronized (lock) {
                if (shutDown) return null;
                if (seService != null && seService.isConnected()) {
                    return seService;
                }
                if (seService != null && connectedLatch != null && connectedLatch.getCount() > 0L) {
                    // Initial bind to com.android.se is still in flight — join it instead of tearing down.
                    serviceRef = seService;
                    latchToAwait = connectedLatch;
                } else {
                    if (seService != null) {
                        // Service disconnected after connecting (connectedLatch == null or count == 0).
                        staleToShutdown = seService;
                        seService = null;
                        connectedLatch = null;
                    }
                    if (lastConnectFailureNanos != 0L
                            && TimeUnit.NANOSECONDS.toMillis(nowNs - lastConnectFailureNanos) < RECONNECT_COOLDOWN_MS) {
                        serviceRef = null;
                        latchToAwait = null;
                    } else {
                        connectedLatch = new CountDownLatch(1);
                        final CountDownLatch latch = connectedLatch;
                        try {
                            seService = new SEService(appContext, Runnable::run, latch::countDown);
                            serviceRef = seService;
                            latchToAwait = latch;
                        } catch (Throwable ignored) {
                            seService = null;
                            connectedLatch = null;
                            lastConnectFailureNanos = nowNs;
                            serviceRef = null;
                            latchToAwait = null;
                        }
                    }
                }
            }
            if (staleToShutdown != null) {
                try { staleToShutdown.shutdown(); } catch (Exception ignored) {}
            }
            if (serviceRef == null) return null;
            if (!serviceRef.isConnected() && latchToAwait != null) {
                try {
                    latchToAwait.await(CONNECT_TIMEOUT_MS, TimeUnit.MILLISECONDS);
                } catch (InterruptedException ie) {
                    Thread.currentThread().interrupt();
                }
            }
            if (serviceRef.isConnected()) {
                synchronized (lock) {
                    lastConnectFailureNanos = 0L;
                }
                return serviceRef;
            }
            boolean shouldShutdown = false;
            synchronized (lock) {
                if (seService == serviceRef) {
                    seService = null;
                    connectedLatch = null;
                    lastConnectFailureNanos = System.nanoTime();
                    shouldShutdown = true;
                }
            }
            if (shouldShutdown) {
                try { serviceRef.shutdown(); } catch (Exception ignored) {}
            }
            return null;
        }

        @Override
        public List<OmapiSlot> listSlots() {
            SEService se = ensureConnected();
            if (se == null) return Collections.emptyList();
            Reader[] readers;
            try {
                readers = se.getReaders();
            } catch (Throwable ignored) {
                return Collections.emptyList();
            }
            if (readers == null || readers.length == 0) return Collections.emptyList();
            List<OmapiSlot> out = new ArrayList<>();
            for (Reader r : readers) {
                if (r == null) continue;
                int slotIdx = parseOmapiSlotIndex(r.getName());
                if (slotIdx < 0) continue;
                boolean present = false;
                try {
                    present = r.isSecureElementPresent();
                } catch (Throwable ignored) {
                }
                out.add(new OmapiSlot(slotIdx, r.getName(), present));
            }
            return out;
        }

        @Override
        public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2)
                throws IOException, SecurityException {
            SEService se = ensureConnected();
            if (se == null) return null;
            Reader target = null;
            try {
                Reader[] readers = se.getReaders();
                if (readers != null) {
                    for (Reader r : readers) {
                        if (r != null && parseOmapiSlotIndex(r.getName()) == slotIndex) {
                            target = r;
                            break;
                        }
                    }
                }
            } catch (Throwable ignored) {
                return null;
            }
            if (target == null) return null;
            boolean present;
            try {
                present = target.isSecureElementPresent();
            } catch (SecurityException sec) {
                throw sec;
            } catch (Throwable ignored) {
                return null;
            }
            if (!present) return null;

            Session session = null;
            try {
                session = target.openSession();
                Channel channel = session.openLogicalChannel(aid, (byte) (p2 & 0xFF));
                if (channel == null) {
                    closeSessionQuietly(session);
                    // null indicates no free logical channel / OMAPI unavailable (not 6A82);
                    // return null so Tier 2 Companion fallback runs cleanly!
                    return null;
                }
                byte[] selectResp = channel.getSelectResponse();
                final Session boundSession = session;
                final Channel boundChannel = channel;
                InternalSlotApduTranslator.ChannelHandle handle = new InternalSlotApduTranslator.ChannelHandle() {
                    private final AtomicBoolean closed = new AtomicBoolean();

                    @Override
                    public byte[] transmit(int baseCla, byte[] rawCmd) throws IOException {
                        if (closed.get() || !boundChannel.isOpen()) {
                            throw new IOException("OMAPI eUICC logical channel is closed");
                        }
                        byte[] copy = InternalSlotApduTranslator.copyWithBaseCla(rawCmd, baseCla);
                        return boundChannel.transmit(copy);
                    }

                    @Override
                    public void close() {
                        if (!closed.compareAndSet(false, true)) return;
                        try { boundChannel.close(); } catch (Exception ignored) {}
                        closeSessionQuietly(boundSession);
                    }
                };
                return InternalSlotApduTranslator.OpenResult.opened(handle, selectResp);
            } catch (NoSuchElementException missing) {
                closeSessionQuietly(session);
                return InternalSlotApduTranslator.OpenResult.aidNotFound();
            } catch (SecurityException sec) {
                closeSessionQuietly(session);
                throw sec;
            } catch (IOException io) {
                closeSessionQuietly(session);
                throw io;
            } catch (RuntimeException rt) {
                closeSessionQuietly(session);
                throw new IOException("OMAPI channel open error: " + rt.getMessage(), rt);
            }
        }

        private static void closeSessionQuietly(Session session) {
            if (session != null) {
                try { session.close(); } catch (Exception ignored) {}
            }
        }

        @Override
        public void close() {
            SEService old;
            synchronized (lock) {
                shutDown = true;
                old = seService;
                seService = null;
                connectedLatch = null;
            }
            if (old != null) {
                try { old.shutdown(); } catch (Exception ignored) {}
            }
        }
    }

    /** Production Tier 2 backend delegating to the active {@link PhoneLinkCompanionController}. */
    private static final class PhoneLinkCompanionBackend implements CompanionBackend {
        private final Supplier<PhoneLinkCompanionController> supplier;

        PhoneLinkCompanionBackend(Supplier<PhoneLinkCompanionController> supplier) {
            this.supplier = supplier;
        }

        private PhoneLinkCompanionController controller() {
            return supplier == null ? null : supplier.get();
        }

        @Override
        public boolean isActivated() {
            PhoneLinkCompanionController plc = controller();
            return plc != null && plc.isActivated();
        }

        @Override
        public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() {
            PhoneLinkCompanionController plc = controller();
            return plc == null ? Collections.emptyList() : plc.listEsimSlots();
        }

        @Override
        public JSONObject executeEsimJson(JSONObject req) {
            PhoneLinkCompanionController plc = controller();
            if (plc == null) {
                JSONObject err = new JSONObject();
                try {
                    err.put("ok", false);
                    err.put("error_code", "companion_not_bound");
                    err.put("error", "PhoneLink Companion is unavailable");
                } catch (JSONException ignored) {}
                return err;
            }
            return plc.executeEsimJson(req);
        }

        @Override
        public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) {
            PhoneLinkCompanionController plc = controller();
            return plc != null && plc.setSlotEsimBarrier(slotIndex, active, ttlMs);
        }

        @Override
        public JSONObject setSlotEsimBarrierJson(int slotIndex, boolean active, long ttlMs) {
            PhoneLinkCompanionController plc = controller();
            if (plc == null) {
                JSONObject err = new JSONObject();
                try {
                    err.put("ok", false);
                    err.put("error_code", "companion_not_bound");
                    err.put("error", "PhoneLink Companion is unavailable");
                } catch (JSONException ignored) {}
                return err;
            }
            return plc.setSlotEsimBarrierResult(slotIndex, active, ttlMs);
        }

        @Override
        public void refreshStatus() {
            PhoneLinkCompanionController plc = controller();
            if (plc != null) plc.refreshStatus();
        }

        @Override
        public int subIdForSlot(int slotIndex) {
            PhoneLinkCompanionController plc = controller();
            return plc == null ? -1 : plc.subIdForSlot(slotIndex);
        }

        @Override
        public String displayNameForSlot(int slotIndex) {
            PhoneLinkCompanionController plc = controller();
            return plc == null ? "" : plc.displayNameForSlot(slotIndex);
        }
    }

    /**
     * Production Tier 3 opt-in Root backend launching persistent idle-reaped
     * {@link RootEsimHelper} via {@code su} + {@code /system/bin/app_process}.
     */
    public static final class SuAppProcessRootBackend implements RootBackend {
        static final String[] SU_CANDIDATE_PATHS = {
            "/product/bin/su",
            "/system/bin/su",
            "/system/xbin/su",
            "/sbin/su",
            "/debug_ramdisk/su"
        };
        private static final long FIRST_PING_TIMEOUT_MS = 15_000L;
        private static final long SUBSEQUENT_PING_TIMEOUT_MS = 5_000L;
        private static final long COMMAND_TIMEOUT_MS = 30_000L;
        private static final long IDLE_REAP_MS = 60_000L;

        interface ProcessLauncher {
            Process start(String[] cmd) throws IOException;
        }

        private final Context appContext;
        private final Supplier<String> suPathSupplier;
        private final Supplier<String> apkPathSupplier;
        private final ProcessLauncher processLauncher;
        private final Object ioLock = new Object();
        private final ExecutorService readExecutor = Executors.newSingleThreadExecutor(r -> {
            Thread t = new Thread(r, "mdd-root-esim-read");
            t.setDaemon(true);
            return t;
        });
        private final ScheduledExecutorService idleReaper = Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "mdd-root-esim-reaper");
            t.setDaemon(true);
            return t;
        });

        private volatile boolean enabled = false;
        private volatile Process activeProcess;
        private BufferedWriter activeIn;
        private BufferedReader activeOut;
        private ScheduledFuture<?> reapFuture;
        private long lastUsedNanos;

        public SuAppProcessRootBackend(Context appContext) {
            this(
                appContext,
                SuAppProcessRootBackend::findSuBinaryPath,
                () -> {
                    if (appContext != null && appContext.getApplicationInfo() != null
                            && appContext.getApplicationInfo().sourceDir != null) {
                        return appContext.getApplicationInfo().sourceDir.trim();
                    }
                    return "";
                },
                cmd -> {
                    ProcessBuilder pb = new ProcessBuilder(cmd);
                    pb.redirectErrorStream(false);
                    return pb.start();
                }
            );
        }

        SuAppProcessRootBackend(Context appContext,
                                Supplier<String> suPathSupplier,
                                Supplier<String> apkPathSupplier,
                                ProcessLauncher processLauncher) {
            this.appContext = appContext;
            this.suPathSupplier = suPathSupplier == null ? SuAppProcessRootBackend::findSuBinaryPath : suPathSupplier;
            this.apkPathSupplier = apkPathSupplier == null ? () -> "" : apkPathSupplier;
            this.processLauncher = processLauncher;
        }

        @Override
        public void setEnabled(boolean enabled) {
            this.enabled = enabled;
            if (!enabled) {
                Process running = activeProcess;
                if (running != null) {
                    try { running.destroy(); } catch (Throwable ignored) {}
                }
                try {
                    idleReaper.execute(() -> {
                        synchronized (ioLock) {
                            if (!this.enabled) {
                                cancelReapLocked();
                                destroyProcessLocked();
                            }
                        }
                    });
                } catch (Throwable ignored) {
                }
            }
        }

        public static String findSuBinaryPath() {
            for (String path : SU_CANDIDATE_PATHS) {
                try {
                    File f = new File(path);
                    if (f.exists() && !f.isDirectory()) {
                        return path;
                    }
                } catch (Throwable ignored) {
                }
            }
            return "";
        }

        static String shQuote(String raw) {
            String s = raw == null ? "" : raw;
            return "'" + s.replace("'", "'\\''") + "'";
        }

        static List<String[]> buildCandidateCommands(String suBinary, String apkPath) {
            String su = (suBinary == null || suBinary.trim().isEmpty()) ? "su" : suBinary.trim();
            String inner = "CLASSPATH=" + shQuote(apkPath)
                + " /system/bin/app_process /system/bin " + RootEsimHelper.class.getName();
            List<String[]> candidates = new ArrayList<>(5);
            // 1. Magisk-friendly nested su: single Superuser grant for :app -> root, then drop to radio UID 1001.
            candidates.add(new String[]{su, "-c", su + " 1001 -c " + shQuote(inner)});
            // 2. Direct UID switch to radio (1001, com.android.phone).
            candidates.add(new String[]{su, "1001", "-c", inner});
            // 3. Magisk-friendly nested su -> secure_element (1068, com.android.se).
            candidates.add(new String[]{su, "-c", su + " 1068 -c " + shQuote(inner)});
            // 4. Direct UID switch to secure_element (1068, com.android.se).
            candidates.add(new String[]{su, "1068", "-c", inner});
            // 5. UID 0 root fallback.
            candidates.add(new String[]{su, "-c", inner});
            return candidates;
        }

        @Override
        public boolean isSuBinaryPresent() {
            String p = suPathSupplier.get();
            return p != null && !p.isEmpty();
        }

        @Override
        public List<PhoneLinkCompanionController.EsimSlotDescriptor> listSlots() {
            if (!enabled) {
                return Collections.emptyList();
            }
            JSONObject req = new JSONObject();
            try {
                req.put("op", "list_slots");
            } catch (JSONException ignored) {
                return Collections.emptyList();
            }
            JSONObject resp = executeEsimJson(req);
            if (resp == null || !resp.optBoolean("ok", false)) {
                return Collections.emptyList();
            }
            JSONArray arr = resp.optJSONArray("slots");
            if (arr == null || arr.length() == 0) {
                return Collections.emptyList();
            }
            List<PhoneLinkCompanionController.EsimSlotDescriptor> out = new ArrayList<>(arr.length());
            for (int i = 0; i < arr.length(); i++) {
                JSONObject row = arr.optJSONObject(i);
                if (row == null) continue;
                int slotIndex = row.optInt("slot_index", -1);
                if (slotIndex < 0) continue;
                out.add(new PhoneLinkCompanionController.EsimSlotDescriptor(
                    slotIndex,
                    row.optInt("sub_id", -1),
                    row.optBoolean("card_present", false),
                    row.optBoolean("is_euicc_hint", false),
                    row.optString("eid_hint", "").trim(),
                    row.optString("display_name", "").trim()
                ));
            }
            return Collections.unmodifiableList(out);
        }

        @Override
        public JSONObject executeEsimJson(JSONObject req) {
            if (!enabled) {
                return rootErrorJson("root_disabled", "Root internal-slot eSIM mode is disabled");
            }
            if (req == null) {
                return rootErrorJson("invalid_request", "Missing root eSIM request");
            }
            synchronized (ioLock) {
                if (!enabled) {
                    return rootErrorJson("root_disabled", "Root internal-slot eSIM mode is disabled");
                }
                String startupErr = ensureProcessStartedLocked();
                if (!enabled) {
                    destroyProcessLocked();
                    return rootErrorJson("root_disabled", "Root internal-slot eSIM mode is disabled");
                }
                if (startupErr != null) {
                    return rootErrorJson("root_helper_unavailable", startupErr);
                }
                try {
                    JSONObject resp = sendAndReadLocked(req, COMMAND_TIMEOUT_MS);
                    if (resp == null) {
                        destroyProcessLocked();
                        return rootErrorJson("root_helper_eof", "Root eSIM helper closed unexpectedly");
                    }
                    lastUsedNanos = System.nanoTime();
                    scheduleIdleReapLocked();
                    return resp;
                } catch (Exception ex) {
                    destroyProcessLocked();
                    return rootErrorJson("root_helper_io_error",
                        ex.getMessage() == null ? ex.getClass().getSimpleName() : ex.getMessage());
                }
            }
        }

        @Override
        public void close() {
            synchronized (ioLock) {
                cancelReapLocked();
                destroyProcessLocked();
            }
        }

        private String ensureProcessStartedLocked() {
            if (!enabled) {
                destroyProcessLocked();
                return "Root internal-slot eSIM mode is disabled";
            }
            if (activeProcess != null && activeProcess.isAlive() && activeIn != null && activeOut != null) {
                return null;
            }
            destroyProcessLocked();
            String suBinary = suPathSupplier.get();
            if (suBinary == null || suBinary.isEmpty()) {
                return "su binary not found on this device";
            }
            String apkPath = apkPathSupplier.get();
            if (apkPath == null || apkPath.isEmpty()) {
                return "Unable to locate :app APK sourceDir for app_process";
            }

            List<String[]> candidates = buildCandidateCommands(suBinary, apkPath);
            String lastErr = "Failed to launch root eSIM helper";
            for (int i = 0; i < candidates.size(); i++) {
                if (!enabled) {
                    destroyProcessLocked();
                    return "Root internal-slot eSIM mode is disabled";
                }
                String[] cmd = candidates.get(i);
                long pingTimeout = (i == 0) ? FIRST_PING_TIMEOUT_MS : SUBSEQUENT_PING_TIMEOUT_MS;
                Process proc = null;
                try {
                    proc = processLauncher.start(cmd);
                    drainStreamAsync(proc.getErrorStream());
                    BufferedWriter in = new BufferedWriter(
                        new OutputStreamWriter(proc.getOutputStream(), StandardCharsets.UTF_8));
                    BufferedReader out = new BufferedReader(
                        new InputStreamReader(proc.getInputStream(), StandardCharsets.UTF_8));

                    activeProcess = proc;
                    activeIn = in;
                    activeOut = out;
                    if (!enabled) {
                        destroyProcessLocked();
                        return "Root internal-slot eSIM mode is disabled";
                    }
                    JSONObject pingReq = new JSONObject();
                    pingReq.put("op", "ping");
                    JSONObject pingResp = sendAndReadLocked(pingReq, pingTimeout);
                    if (!enabled) {
                        destroyProcessLocked();
                        return "Root internal-slot eSIM mode is disabled";
                    }
                    if (pingResp != null && pingResp.optBoolean("ok", false)) {
                        lastUsedNanos = System.nanoTime();
                        scheduleIdleReapLocked();
                        return null;
                    }
                    lastErr = pingResp == null
                        ? "Root helper exited without ping response (check Superuser grant)"
                        : pingResp.optString("error", "Root helper ping rejected");
                    destroyProcessLocked();
                } catch (Throwable ex) {
                    lastErr = ex.getMessage() == null ? ex.getClass().getSimpleName() : ex.getMessage();
                    if (activeProcess == proc) {
                        destroyProcessLocked();
                    } else if (proc != null) {
                        try { proc.destroyForcibly(); } catch (Throwable ignored) {}
                    }
                    if (!enabled) {
                        return "Root internal-slot eSIM mode is disabled";
                    }
                }
            }
            return lastErr;
        }

        private JSONObject sendAndReadLocked(JSONObject req, long timeoutMs) throws Exception {
            BufferedWriter in = activeIn;
            BufferedReader out = activeOut;
            if (in == null || out == null) {
                throw new IOException("Root helper streams unavailable");
            }
            in.write(req.toString());
            in.newLine();
            in.flush();

            Future<JSONObject> fut = readExecutor.submit(() -> {
                String line;
                while ((line = out.readLine()) != null) {
                    JSONObject parsed = RootEsimHelper.parseResponseLine(line);
                    if (parsed != null) {
                        return parsed;
                    }
                }
                return null;
            });
            try {
                return fut.get(timeoutMs, TimeUnit.MILLISECONDS);
            } catch (TimeoutException te) {
                fut.cancel(true);
                throw new IOException("Root eSIM helper timed out after " + timeoutMs + " ms", te);
            }
        }

        private void scheduleIdleReapLocked() {
            cancelReapLocked();
            final long scheduledStamp = lastUsedNanos;
            reapFuture = idleReaper.schedule(() -> {
                synchronized (ioLock) {
                    if (activeProcess != null && lastUsedNanos == scheduledStamp
                            && TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - lastUsedNanos) >= IDLE_REAP_MS) {
                        destroyProcessLocked();
                    }
                }
            }, IDLE_REAP_MS, TimeUnit.MILLISECONDS);
        }

        private void cancelReapLocked() {
            ScheduledFuture<?> f = reapFuture;
            reapFuture = null;
            if (f != null) {
                f.cancel(false);
            }
        }

        private void destroyProcessLocked() {
            BufferedWriter in = activeIn;
            BufferedReader out = activeOut;
            Process proc = activeProcess;
            activeIn = null;
            activeOut = null;
            activeProcess = null;
            if (in != null) {
                try { in.close(); } catch (Throwable ignored) {}
            }
            if (proc != null) {
                try {
                    if (!proc.waitFor(300L, TimeUnit.MILLISECONDS)) {
                        proc.destroy();
                        if (!proc.waitFor(200L, TimeUnit.MILLISECONDS)) {
                            proc.destroyForcibly();
                        }
                    }
                } catch (InterruptedException ie) {
                    Thread.currentThread().interrupt();
                    try { proc.destroyForcibly(); } catch (Throwable ignored) {}
                } catch (Throwable ignored) {
                    try { proc.destroyForcibly(); } catch (Throwable ignored2) {}
                }
            }
            if (out != null) {
                try { out.close(); } catch (Throwable ignored) {}
            }
        }

        private static void drainStreamAsync(InputStream errStream) {
            if (errStream == null) return;
            Thread drainer = new Thread(() -> {
                byte[] buf = new byte[1024];
                try (InputStream is = errStream) {
                    while (is.read(buf) != -1) {
                        // Discard stderr chatter to prevent pipe backpressure deadlock
                    }
                } catch (Throwable ignored) {
                }
            }, "mdd-root-esim-stderr");
            drainer.setDaemon(true);
            drainer.start();
        }

        private static JSONObject rootErrorJson(String code, String message) {
            JSONObject obj = new JSONObject();
            try {
                obj.put("ok", false);
                obj.put("error_code", code == null ? "root_error" : code);
                obj.put("error", message == null ? "" : message);
            } catch (JSONException ignored) {}
            return obj;
        }
    }
}
