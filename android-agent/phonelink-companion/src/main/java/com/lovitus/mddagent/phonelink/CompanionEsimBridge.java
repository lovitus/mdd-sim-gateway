package com.lovitus.mddagent.phonelink;

import android.annotation.SuppressLint;
import android.content.Context;
import android.os.Build;
import android.os.IBinder;
import android.telephony.IccOpenLogicalChannelResponse;
import android.telephony.SubscriptionInfo;
import android.telephony.SubscriptionManager;
import android.telephony.TelephonyManager;
import android.telephony.UiccCardInfo;
import android.telephony.UiccPortInfo;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.util.ArrayList;
import java.util.Collection;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;

/**
 * Privileged internal-slot eSIM APDU bridge living inside {@code :privileged}.
 *
 * <p>Provides narrow, lease-guarded logical-channel APDU transport and per-slot write barriers
 * for removable eSIM white cards in physical SIM trays (including blank eSIM slots with
 * {@code sub_id = -1} via {@code HiddenApiBypass} reflection fallback to
 * {@code iccOpenLogicalChannelBySlot} / {@code ByPort}).
 */
public final class CompanionEsimBridge {
    public static final long DEFAULT_BARRIER_TTL_MS = 135_000L;
    public static final long MAX_BARRIER_TTL_MS = 600_000L;
    public static final long DEFAULT_IDLE_SESSION_TTL_MS = 180_000L;

    public static final int STATUS_NO_ERROR = 1;
    public static final int STATUS_MISSING_RESOURCE = 2;
    public static final int STATUS_NO_SUCH_ELEMENT = 3;
    public static final int STATUS_UNKNOWN_ERROR = 4;

    public interface Clock {
        long nowMs();
    }

    public interface CallBusyChecker {
        boolean hasActiveLeasedCall();
        default boolean isCallBusyForSlot(int slotIndex, int subId) {
            return hasActiveLeasedCall();
        }
    }

    public interface BarrierChangeListener {
        void onSlotBarrierChanged();
    }

    public static final class PhysicalSlotInfo {
        public final int slotIndex;
        public final int subId;
        public final boolean cardPresent;
        public final boolean isEuiccHint;
        public final String eidHint;
        public final String displayName;

        public PhysicalSlotInfo(int slotIndex, int subId, boolean cardPresent,
                                boolean isEuiccHint, String eidHint, String displayName) {
            this.slotIndex = slotIndex;
            this.subId = subId;
            this.cardPresent = cardPresent;
            this.isEuiccHint = isEuiccHint;
            this.eidHint = eidHint == null ? "" : eidHint.trim();
            this.displayName = displayName == null ? "" : displayName.trim();
        }
    }

    public static final class OpenChannelResult {
        public final int status;
        public final int channel;
        public final String selectResponseHex;
        public final Object handle;
        public final String errorCode;
        public final String reason;

        public OpenChannelResult(int status, int channel, String selectResponseHex,
                                 Object handle, String errorCode, String reason) {
            this.status = status;
            this.channel = channel;
            this.selectResponseHex = selectResponseHex == null ? "" : selectResponseHex.trim().toUpperCase(Locale.ROOT);
            this.handle = handle;
            this.errorCode = errorCode == null ? "" : errorCode;
            this.reason = reason == null ? "" : reason;
        }

        public static OpenChannelResult ok(int channel, String selectResponseHex, Object handle) {
            return new OpenChannelResult(STATUS_NO_ERROR, channel, selectResponseHex, handle, "", "");
        }

        public static OpenChannelResult statusError(int status, String errorCode, String reason) {
            return new OpenChannelResult(status, -1, "", null, errorCode, reason);
        }
    }

    public interface Backend {
        List<PhysicalSlotInfo> listPhysicalSlots();
        default int resolveActiveSubIdForSlot(int slotIndex) { return -1; }
        OpenChannelResult openChannel(int slotIndex, int resolvedSubId, String aidHex, int p2);
        String transmitApdu(Object handle, int cla, int ins, int p1, int p2, int p3, String dataHex) throws Exception;
        boolean closeChannel(Object handle);
    }

    private static final class ActiveChannelSession {
        final String token;
        final int slotIndex;
        final int subId;
        final int channel;
        final Object handle;
        long lastUsedAtMs;

        ActiveChannelSession(String token, int slotIndex, int subId, int channel, Object handle, long nowMs) {
            this.token = token;
            this.slotIndex = slotIndex;
            this.subId = subId;
            this.channel = channel;
            this.handle = handle;
            this.lastUsedAtMs = nowMs;
        }
    }

    private final Backend backend;
    private final Clock clock;
    private final CallBusyChecker callBusyChecker;
    private final BarrierChangeListener barrierChangeListener;
    private final Map<String, ActiveChannelSession> sessions = new LinkedHashMap<>();
    private final ConcurrentHashMap<Integer, Long> slotBarrierDeadlines = new ConcurrentHashMap<>();

    public CompanionEsimBridge(Backend backend, Clock clock,
                               CallBusyChecker callBusyChecker,
                               BarrierChangeListener barrierChangeListener) {
        this.backend = backend;
        this.clock = clock == null ? System::currentTimeMillis : clock;
        this.callBusyChecker = callBusyChecker;
        this.barrierChangeListener = barrierChangeListener;
    }

    public boolean isSlotBarrierActive(int slotIndex) {
        if (slotIndex < 0) return false;
        Long deadline = slotBarrierDeadlines.get(slotIndex);
        if (deadline == null) return false;
        if (clock.nowMs() >= deadline) {
            slotBarrierDeadlines.remove(slotIndex, deadline);
            return false;
        }
        return true;
    }

    public synchronized int activeSessionCount() {
        return sessions.size();
    }

    public JSONObject execute(JSONObject req) {
        if (req == null) return fail("invalid_esim_request", 0, "", "");
        String op = req.optString("esim_op").trim();
        switch (op) {
            case "list_slots":
                return handleListSlots();
            case "set_slot_barrier":
                return handleSetSlotBarrier(req);
            case "open_channel":
                return handleOpenChannel(req);
            case "transmit_apdu":
                return handleTransmitApdu(req);
            case "close_channel":
                return handleCloseChannel(req);
            default:
                return fail("unsupported_esim_op", 0, "", op);
        }
    }

    private JSONObject handleListSlots() {
        List<PhysicalSlotInfo> slots;
        try {
            slots = backend == null ? Collections.emptyList() : backend.listPhysicalSlots();
        } catch (Throwable ex) {
            return fail("list_slots_failed", 0, "", ex.getMessage());
        }
        JSONArray arr = new JSONArray();
        if (slots != null) {
            for (PhysicalSlotInfo info : slots) {
                if (info == null || info.slotIndex < 0) continue;
                try {
                    JSONObject row = new JSONObject();
                    row.put("slot_index", info.slotIndex);
                    row.put("sub_id", info.subId);
                    row.put("card_present", info.cardPresent);
                    row.put("is_euicc_hint", info.isEuiccHint);
                    row.put("eid_hint", info.eidHint);
                    row.put("display_name", info.displayName);
                    row.put("slot_esim_busy", isSlotBarrierActive(info.slotIndex));
                    arr.put(row);
                } catch (JSONException ignored) {}
            }
        }
        JSONObject resp = new JSONObject();
        try {
            resp.put("ok", true);
            resp.put("slots", arr);
        } catch (JSONException ignored) {}
        return resp;
    }

    private JSONObject handleSetSlotBarrier(JSONObject req) {
        int slotIndex = req.optInt("slot_index", -1);
        if (slotIndex < 0) return fail("invalid_slot_index", 0, "", "");
        boolean active = req.optBoolean("active", false);
        long requestedTtl = req.optLong("ttl_ms", DEFAULT_BARRIER_TTL_MS);
        long expiresAtMs = 0L;
        if (active) {
            int liveSubId = backend == null ? -1 : backend.resolveActiveSubIdForSlot(slotIndex);
            if (callBusyChecker != null && callBusyChecker.isCallBusyForSlot(slotIndex, liveSubId)) {
                return fail("call_busy", 0, "", "Active or quarantined voice call in progress");
            }
            long ttl = requestedTtl > 0L ? Math.min(MAX_BARRIER_TTL_MS, requestedTtl) : DEFAULT_BARRIER_TTL_MS;
            expiresAtMs = clock.nowMs() + ttl;
            slotBarrierDeadlines.put(slotIndex, expiresAtMs);
        } else {
            slotBarrierDeadlines.remove(slotIndex);
        }
        notifyBarrierChangedSafe();
        JSONObject resp = new JSONObject();
        try {
            resp.put("ok", true);
            resp.put("slot_index", slotIndex);
            resp.put("active", active);
            resp.put("expires_at_ms", expiresAtMs);
        } catch (JSONException ignored) {}
        return resp;
    }

    private JSONObject handleOpenChannel(JSONObject req) {
        int slotIndex = req.optInt("slot_index", -1);
        int requestedSubId = req.optInt("sub_id", -1);
        String aidHex = normalizeHex(req.optString("aid_hex"));
        int p2 = req.optInt("p2", 0);
        if (slotIndex < 0 || aidHex.isEmpty() || !isValidEvenHex(aidHex) || p2 < 0 || p2 > 255) {
            return fail("invalid_esim_request", 0, "", "");
        }
        if (backend == null) {
            return fail("open_channel_failed", STATUS_UNKNOWN_ERROR, "", "Backend unavailable");
        }
        int liveSubId = backend.resolveActiveSubIdForSlot(slotIndex);
        if (callBusyChecker != null && callBusyChecker.isCallBusyForSlot(slotIndex, liveSubId)) {
            return fail("call_busy", 0, "", "Active or quarantined voice call in progress");
        }
        if (requestedSubId > 0 && liveSubId > 0 && requestedSubId != liveSubId) {
            return fail("slot_sub_mismatch", 0, "", "sub_id does not match slot_index");
        }
        int resolvedSubId = liveSubId > 0 ? liveSubId : -1;

        synchronized (this) {
            closeSessionsForSlotLocked(slotIndex);
            OpenChannelResult opened;
            try {
                opened = backend.openChannel(slotIndex, resolvedSubId, aidHex, p2);
            } catch (Throwable ex) {
                if (isSecurityException(ex)) {
                    return fail("isdr_restricted", STATUS_UNKNOWN_ERROR, "", rootMessage(ex));
                }
                return fail("open_channel_failed", STATUS_UNKNOWN_ERROR, "", rootMessage(ex));
            }
            if (opened == null) {
                return fail("open_channel_failed", STATUS_UNKNOWN_ERROR, "", "Null openChannel result");
            }
            if (opened.status == STATUS_NO_SUCH_ELEMENT) {
                return fail("aid_not_found", STATUS_NO_SUCH_ELEMENT, "6A82", opened.reason);
            }
            if (opened.status == STATUS_MISSING_RESOURCE) {
                return fail("missing_logical_channel", STATUS_MISSING_RESOURCE, "6A81", opened.reason);
            }
            if (opened.status != STATUS_NO_ERROR || opened.channel <= 0) {
                String err = opened.errorCode.isEmpty() ? "open_channel_failed" : opened.errorCode;
                return fail(err, opened.status, "", opened.reason);
            }

            String token = "esim-" + UUID.randomUUID().toString().replace("-", "").substring(0, 16);
            long now = clock.nowMs();
            sessions.put(token, new ActiveChannelSession(
                token, slotIndex, resolvedSubId, opened.channel, opened.handle, now));

            JSONObject resp = new JSONObject();
            try {
                resp.put("ok", true);
                resp.put("session_token", token);
                resp.put("channel", opened.channel);
                resp.put("select_response_hex", opened.selectResponseHex);
            } catch (JSONException ignored) {}
            return resp;
        }
    }

    private JSONObject handleTransmitApdu(JSONObject req) {
        String token = req.optString("session_token").trim();
        int cla = req.optInt("cla", -1);
        int ins = req.optInt("ins", -1);
        int p1 = req.optInt("p1", -1);
        int p2 = req.optInt("p2", -1);
        int p3 = req.optInt("p3", -1);
        String dataHex = normalizeHex(req.optString("data_hex"));
        if (token.isEmpty() || cla < 0 || cla > 255 || ins < 0 || ins > 255
                || p1 < 0 || p1 > 255 || p2 < 0 || p2 > 255 || p3 < -1 || p3 > 255
                || (!dataHex.isEmpty() && !isValidEvenHex(dataHex))) {
            return fail("invalid_esim_request", 0, "", "");
        }

        synchronized (this) {
            ActiveChannelSession session = sessions.get(token);
            if (session == null) {
                return fail("session_not_found", 0, "", "");
            }
            long now = clock.nowMs();
            if (now - session.lastUsedAtMs >= DEFAULT_IDLE_SESSION_TTL_MS) {
                sessions.remove(token);
                closeHandleQuietly(session.handle);
                return fail("session_expired", 0, "", "");
            }
            session.lastUsedAtMs = now;
            try {
                String rapdu = backend.transmitApdu(session.handle, cla, ins, p1, p2, p3, dataHex);
                String cleanRapdu = normalizeHex(rapdu);
                if (cleanRapdu.isEmpty()) {
                    return fail("transmit_apdu_failed", 0, "", "Empty R-APDU");
                }
                JSONObject resp = new JSONObject();
                resp.put("ok", true);
                resp.put("rapdu_hex", cleanRapdu);
                return resp;
            } catch (Throwable ex) {
                return fail("transmit_apdu_failed", 0, "", ex.getMessage());
            }
        }
    }

    private JSONObject handleCloseChannel(JSONObject req) {
        String token = req.optString("session_token").trim();
        synchronized (this) {
            ActiveChannelSession removed = token.isEmpty() ? null : sessions.remove(token);
            if (removed != null) {
                closeHandleQuietly(removed.handle);
            }
        }
        JSONObject resp = new JSONObject();
        try {
            resp.put("ok", true);
        } catch (JSONException ignored) {}
        return resp;
    }

    public int reapExpired() {
        long now = clock.nowMs();
        int reaped = 0;
        synchronized (this) {
            Iterator<Map.Entry<String, ActiveChannelSession>> it = sessions.entrySet().iterator();
            while (it.hasNext()) {
                ActiveChannelSession s = it.next().getValue();
                if (now - s.lastUsedAtMs >= DEFAULT_IDLE_SESSION_TTL_MS) {
                    it.remove();
                    closeHandleQuietly(s.handle);
                    reaped++;
                }
            }
        }
        boolean barrierExpired = false;
        for (Map.Entry<Integer, Long> entry : slotBarrierDeadlines.entrySet()) {
            Long deadline = entry.getValue();
            if (deadline != null && now >= deadline) {
                if (slotBarrierDeadlines.remove(entry.getKey(), deadline)) {
                    barrierExpired = true;
                }
            }
        }
        if (barrierExpired) {
            notifyBarrierChangedSafe();
        }
        return reaped;
    }

    public void closeAll(String reason) {
        synchronized (this) {
            for (ActiveChannelSession s : sessions.values()) {
                closeHandleQuietly(s.handle);
            }
            sessions.clear();
        }
        boolean hadBarriers = !slotBarrierDeadlines.isEmpty();
        slotBarrierDeadlines.clear();
        if (hadBarriers && !"companion_destroyed".equals(reason)) {
            notifyBarrierChangedSafe();
        }
    }

    private void closeSessionsForSlotLocked(int slotIndex) {
        Iterator<Map.Entry<String, ActiveChannelSession>> it = sessions.entrySet().iterator();
        while (it.hasNext()) {
            ActiveChannelSession s = it.next().getValue();
            if (s.slotIndex == slotIndex) {
                it.remove();
                closeHandleQuietly(s.handle);
            }
        }
    }

    private void closeHandleQuietly(Object handle) {
        if (backend == null || handle == null) return;
        try {
            backend.closeChannel(handle);
        } catch (Throwable ignored) {}
    }

    private void notifyBarrierChangedSafe() {
        BarrierChangeListener l = barrierChangeListener;
        if (l != null) {
            try { l.onSlotBarrierChanged(); } catch (Throwable ignored) {}
        }
    }

    private static JSONObject fail(String errorCode, int status, String swHex, String reason) {
        JSONObject obj = new JSONObject();
        try {
            obj.put("ok", false);
            if (status > 0) obj.put("status", status);
            if (swHex != null && !swHex.isEmpty()) obj.put("sw_hex", swHex);
            obj.put("error_code", errorCode == null || errorCode.isEmpty() ? "esim_error" : errorCode);
            if (reason != null && !reason.isEmpty()) obj.put("reason", reason);
        } catch (JSONException ignored) {}
        return obj;
    }

    static String normalizeHex(String raw) {
        if (raw == null) return "";
        return raw.trim().replace(" ", "").toUpperCase(Locale.ROOT);
    }

    static boolean isValidEvenHex(String hex) {
        if (hex == null || hex.isEmpty() || (hex.length() & 1) != 0) return false;
        for (int i = 0; i < hex.length(); i++) {
            char c = hex.charAt(i);
            boolean ok = (c >= '0' && c <= '9') || (c >= 'A' && c <= 'F');
            if (!ok) return false;
        }
        return true;
    }

    static String bytesToHex(byte[] bytes) {
        if (bytes == null || bytes.length == 0) return "";
        StringBuilder sb = new StringBuilder(bytes.length * 2);
        for (byte b : bytes) {
            sb.append(String.format(Locale.ROOT, "%02X", b & 0xff));
        }
        return sb.toString();
    }

    /**
     * Real Android {@link TelephonyManager} / hidden {@code ITelephony} backend for physical SIM trays.
     */
    @SuppressLint("MissingPermission")
    public static final class AndroidTelephonyEsimBackend implements Backend {
        private enum Mode {
            SUB_ID,
            TM_BY_PORT,
            TM_BY_SLOT,
            ITELEPHONY_BY_PORT,
            ITELEPHONY_BY_SLOT
        }

        private static final class AndroidChannelHandle {
            final Mode mode;
            final int slotIndex;
            final int subId;
            final int channel;

            AndroidChannelHandle(Mode mode, int slotIndex, int subId, int channel) {
                this.mode = mode;
                this.slotIndex = slotIndex;
                this.subId = subId;
                this.channel = channel;
            }
        }

        private final Context context;

        public AndroidTelephonyEsimBackend(Context context) {
            this.context = context;
        }

        @Override
        public List<PhysicalSlotInfo> listPhysicalSlots() {
            TelephonyManager tm = context == null ? null : context.getSystemService(TelephonyManager.class);
            if (tm == null) return Collections.emptyList();

            int phoneCount = 0;
            try {
                if (Build.VERSION.SDK_INT >= 30) {
                    phoneCount = tm.getActiveModemCount();
                } else {
                    @SuppressWarnings("deprecation")
                    int legacyCount = tm.getPhoneCount();
                    phoneCount = legacyCount;
                }
            } catch (Throwable ignored) {}

            Map<Integer, SubscriptionInfo> subsBySlot = new LinkedHashMap<>();
            int maxSlot = phoneCount - 1;
            try {
                SubscriptionManager sm = context.getSystemService(SubscriptionManager.class);
                List<SubscriptionInfo> active = sm == null ? null : sm.getActiveSubscriptionInfoList();
                if (active != null) {
                    for (SubscriptionInfo info : active) {
                        if (info == null || info.getSimSlotIndex() < 0) continue;
                        int slot = info.getSimSlotIndex();
                        subsBySlot.put(slot, info);
                        if (slot > maxSlot) maxSlot = slot;
                    }
                }
            } catch (Throwable ignored) {}

            Map<Integer, UiccCardInfo> uiccBySlot = new LinkedHashMap<>();
            try {
                List<UiccCardInfo> cards = tm.getUiccCardsInfo();
                if (cards != null) {
                    for (UiccCardInfo card : cards) {
                        if (card == null) continue;
                        int slot = readLogicalOrPhysicalSlotIndex(card);
                        if (slot < 0) continue;
                        uiccBySlot.put(slot, card);
                        if (slot > maxSlot) maxSlot = slot;
                    }
                }
            } catch (Throwable ignored) {}

            int totalSlots = Math.max(0, maxSlot + 1);
            List<PhysicalSlotInfo> out = new ArrayList<>(totalSlots);
            for (int slot = 0; slot < totalSlots; slot++) {
                SubscriptionInfo sub = subsBySlot.get(slot);
                UiccCardInfo uicc = uiccBySlot.get(slot);
                int subId = (sub != null && sub.getSubscriptionId() > 0) ? sub.getSubscriptionId() : -1;
                int simState = TelephonyManager.SIM_STATE_UNKNOWN;
                try {
                    simState = tm.getSimState(slot);
                } catch (Throwable ignored) {}
                String eidHint = "";
                boolean isEuiccHint = false;
                boolean uiccPresent = false;
                if (uicc != null) {
                    String eid = uicc.getEid();
                    if (eid != null) eidHint = eid.trim();
                    isEuiccHint = uicc.isEuicc() || !eidHint.isEmpty();
                    uiccPresent = isEuiccHint || uicc.getCardId() >= 0;
                }
                boolean cardPresent = (simState != TelephonyManager.SIM_STATE_ABSENT
                        && simState != TelephonyManager.SIM_STATE_UNKNOWN)
                    || subId > 0
                    || uiccPresent;
                String displayName = "";
                if (sub != null) {
                    CharSequence dn = sub.getDisplayName();
                    CharSequence cn = sub.getCarrierName();
                    if (dn != null && !dn.toString().trim().isEmpty()) {
                        displayName = dn.toString().trim();
                    } else if (cn != null && !cn.toString().trim().isEmpty()) {
                        displayName = cn.toString().trim();
                    }
                }
                out.add(new PhysicalSlotInfo(slot, subId, cardPresent, isEuiccHint, eidHint, displayName));
            }
            return out;
        }

        @Override
        public int resolveActiveSubIdForSlot(int slotIndex) {
            if (context == null || slotIndex < 0) return -1;
            try {
                SubscriptionManager sm = context.getSystemService(SubscriptionManager.class);
                List<SubscriptionInfo> active = sm == null ? null : sm.getActiveSubscriptionInfoList();
                if (active != null) {
                    for (SubscriptionInfo info : active) {
                        if (info != null && info.getSimSlotIndex() == slotIndex && info.getSubscriptionId() > 0) {
                            return info.getSubscriptionId();
                        }
                    }
                }
            } catch (Throwable ignored) {}
            return -1;
        }

        @Override
        public OpenChannelResult openChannel(int slotIndex, int resolvedSubId, String aidHex, int p2) {
            HostInstrumentation.ensureHiddenApiExemptions();
            TelephonyManager tm = context == null ? null : context.getSystemService(TelephonyManager.class);
            if (tm == null) {
                return OpenChannelResult.statusError(STATUS_UNKNOWN_ERROR, "telephony_unavailable", "TelephonyManager unavailable");
            }

            String lastErr = "";
            boolean sawSecurityException = false;
            if (resolvedSubId > 0) {
                try {
                    TelephonyManager subTm = tm.createForSubscriptionId(resolvedSubId);
                    IccOpenLogicalChannelResponse resp = subTm.iccOpenLogicalChannel(aidHex, p2);
                    if (resp != null) {
                        return convertOpenResponse(resp, Mode.SUB_ID, slotIndex, resolvedSubId);
                    }
                } catch (Throwable ex) {
                    if (isSecurityException(ex)) sawSecurityException = true;
                    lastErr = rootMessage(ex);
                }
            }

            // Blank eSIM slot (resolvedSubId <= 0) or fallback: use HiddenApiBypass reflection chain.
            String pkg = context.getPackageName();

            // 1. TelephonyManager.iccOpenLogicalChannelByPort(slotIndex, 0, aidHex, p2) (Android 13+ MEP)
            try {
                Method m = findMethod(TelephonyManager.class, "iccOpenLogicalChannelByPort",
                    int.class, int.class, String.class, int.class);
                if (m != null) {
                    Object res = m.invoke(tm, slotIndex, 0, aidHex, p2);
                    if (res instanceof IccOpenLogicalChannelResponse) {
                        return convertOpenResponse((IccOpenLogicalChannelResponse) res, Mode.TM_BY_PORT, slotIndex, -1);
                    }
                }
            } catch (Throwable ex) {
                if (isSecurityException(ex)) sawSecurityException = true;
                lastErr = rootMessage(ex);
            }

            // 2. TelephonyManager.iccOpenLogicalChannelBySlot(slotIndex, aidHex, p2) (Android 10-12+)
            try {
                Method m = findMethod(TelephonyManager.class, "iccOpenLogicalChannelBySlot",
                    int.class, String.class, int.class);
                if (m != null) {
                    Object res = m.invoke(tm, slotIndex, aidHex, p2);
                    if (res instanceof IccOpenLogicalChannelResponse) {
                        return convertOpenResponse((IccOpenLogicalChannelResponse) res, Mode.TM_BY_SLOT, slotIndex, -1);
                    }
                }
            } catch (Throwable ex) {
                if (isSecurityException(ex)) sawSecurityException = true;
                lastErr = rootMessage(ex);
            }

            Object iTelephony = resolveITelephony(tm);
            if (iTelephony != null) {
                // 3. ITelephony.iccOpenLogicalChannelByPort(slotIndex, 0, pkg, aidHex, p2)
                try {
                    Method m = findMethod(iTelephony.getClass(), "iccOpenLogicalChannelByPort",
                        int.class, int.class, String.class, String.class, int.class);
                    if (m != null) {
                        Object res = m.invoke(iTelephony, slotIndex, 0, pkg, aidHex, p2);
                        if (res instanceof IccOpenLogicalChannelResponse) {
                            return convertOpenResponse((IccOpenLogicalChannelResponse) res, Mode.ITELEPHONY_BY_PORT, slotIndex, -1);
                        }
                    }
                } catch (Throwable ex) {
                    if (isSecurityException(ex)) sawSecurityException = true;
                    lastErr = rootMessage(ex);
                }

                // 4. ITelephony.iccOpenLogicalChannelBySlot(slotIndex, pkg, aidHex, p2)
                try {
                    Method m = findMethod(iTelephony.getClass(), "iccOpenLogicalChannelBySlot",
                        int.class, String.class, String.class, int.class);
                    if (m != null) {
                        Object res = m.invoke(iTelephony, slotIndex, pkg, aidHex, p2);
                        if (res instanceof IccOpenLogicalChannelResponse) {
                            return convertOpenResponse((IccOpenLogicalChannelResponse) res, Mode.ITELEPHONY_BY_SLOT, slotIndex, -1);
                        }
                    }
                } catch (Throwable ex) {
                    if (isSecurityException(ex)) sawSecurityException = true;
                    lastErr = rootMessage(ex);
                }
            }

            if (sawSecurityException) {
                return OpenChannelResult.statusError(STATUS_UNKNOWN_ERROR, "isdr_restricted",
                    lastErr.isEmpty() ? "AOSP restricted ISD-R AID access" : lastErr);
            }
            return OpenChannelResult.statusError(STATUS_UNKNOWN_ERROR, "open_channel_failed",
                lastErr.isEmpty() ? "Slot logical-channel API unavailable" : lastErr);
        }

        @Override
        public String transmitApdu(Object handleObj, int cla, int ins, int p1, int p2, int p3, String dataHex)
                throws Exception {
            if (!(handleObj instanceof AndroidChannelHandle)) {
                throw new IllegalArgumentException("Invalid AndroidChannelHandle");
            }
            AndroidChannelHandle h = (AndroidChannelHandle) handleObj;
            TelephonyManager tm = context == null ? null : context.getSystemService(TelephonyManager.class);
            if (tm == null) throw new IllegalStateException("TelephonyManager unavailable");
            String payload = dataHex == null ? "" : dataHex;

            switch (h.mode) {
                case SUB_ID:
                    return tm.createForSubscriptionId(h.subId)
                        .iccTransmitApduLogicalChannel(h.channel, cla, ins, p1, p2, p3, payload);
                case TM_BY_PORT: {
                    Method m = findMethod(TelephonyManager.class, "iccTransmitApduLogicalChannelByPort",
                        int.class, int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
                    if (m == null) throw new NoSuchMethodException("iccTransmitApduLogicalChannelByPort");
                    return (String) m.invoke(tm, h.slotIndex, 0, h.channel, cla, ins, p1, p2, p3, payload);
                }
                case TM_BY_SLOT: {
                    Method m = findMethod(TelephonyManager.class, "iccTransmitApduLogicalChannelBySlot",
                        int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
                    if (m == null) throw new NoSuchMethodException("iccTransmitApduLogicalChannelBySlot");
                    return (String) m.invoke(tm, h.slotIndex, h.channel, cla, ins, p1, p2, p3, payload);
                }
                case ITELEPHONY_BY_PORT: {
                    Object itel = resolveITelephony(tm);
                    if (itel == null) throw new IllegalStateException("ITelephony unavailable");
                    Method m = findMethod(itel.getClass(), "iccTransmitApduLogicalChannelByPort",
                        int.class, int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
                    if (m == null) throw new NoSuchMethodException("ITelephony.iccTransmitApduLogicalChannelByPort");
                    return (String) m.invoke(itel, h.slotIndex, 0, h.channel, cla, ins, p1, p2, p3, payload);
                }
                case ITELEPHONY_BY_SLOT: {
                    Object itel = resolveITelephony(tm);
                    if (itel == null) throw new IllegalStateException("ITelephony unavailable");
                    Method m = findMethod(itel.getClass(), "iccTransmitApduLogicalChannelBySlot",
                        int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
                    if (m == null) throw new NoSuchMethodException("ITelephony.iccTransmitApduLogicalChannelBySlot");
                    return (String) m.invoke(itel, h.slotIndex, h.channel, cla, ins, p1, p2, p3, payload);
                }
                default:
                    throw new IllegalStateException("Unknown channel mode: " + h.mode);
            }
        }

        @Override
        public boolean closeChannel(Object handleObj) {
            if (!(handleObj instanceof AndroidChannelHandle)) return false;
            AndroidChannelHandle h = (AndroidChannelHandle) handleObj;
            TelephonyManager tm = context == null ? null : context.getSystemService(TelephonyManager.class);
            if (tm == null) return false;
            try {
                switch (h.mode) {
                    case SUB_ID:
                        return tm.createForSubscriptionId(h.subId).iccCloseLogicalChannel(h.channel);
                    case TM_BY_PORT: {
                        Method m = findMethod(TelephonyManager.class, "iccCloseLogicalChannelByPort",
                            int.class, int.class, int.class);
                        if (m == null) return false;
                        Object res = m.invoke(tm, h.slotIndex, 0, h.channel);
                        return Boolean.TRUE.equals(res);
                    }
                    case TM_BY_SLOT: {
                        Method m = findMethod(TelephonyManager.class, "iccCloseLogicalChannelBySlot",
                            int.class, int.class);
                        if (m == null) return false;
                        Object res = m.invoke(tm, h.slotIndex, h.channel);
                        return Boolean.TRUE.equals(res);
                    }
                    case ITELEPHONY_BY_PORT: {
                        Object itel = resolveITelephony(tm);
                        if (itel == null) return false;
                        Method m = findMethod(itel.getClass(), "iccCloseLogicalChannelByPort",
                            int.class, int.class, int.class);
                        if (m == null) return false;
                        Object res = m.invoke(itel, h.slotIndex, 0, h.channel);
                        return Boolean.TRUE.equals(res);
                    }
                    case ITELEPHONY_BY_SLOT: {
                        Object itel = resolveITelephony(tm);
                        if (itel == null) return false;
                        Method m = findMethod(itel.getClass(), "iccCloseLogicalChannelBySlot",
                            int.class, int.class);
                        if (m == null) return false;
                        Object res = m.invoke(itel, h.slotIndex, h.channel);
                        return Boolean.TRUE.equals(res);
                    }
                    default:
                        return false;
                }
            } catch (Throwable ignored) {
                return false;
            }
        }

        private static OpenChannelResult convertOpenResponse(IccOpenLogicalChannelResponse resp,
                                                             Mode mode, int slotIndex, int subId) {
            if (resp == null) {
                return OpenChannelResult.statusError(STATUS_UNKNOWN_ERROR, "open_channel_failed", "Null IccOpenLogicalChannelResponse");
            }
            int status = resp.getStatus();
            if (status == IccOpenLogicalChannelResponse.STATUS_NO_ERROR) {
                int ch = resp.getChannel();
                String selectHex = bytesToHex(resp.getSelectResponse());
                return OpenChannelResult.ok(ch, selectHex, new AndroidChannelHandle(mode, slotIndex, subId, ch));
            }
            if (status == IccOpenLogicalChannelResponse.STATUS_NO_SUCH_ELEMENT) {
                return OpenChannelResult.statusError(STATUS_NO_SUCH_ELEMENT, "aid_not_found", "");
            }
            if (status == IccOpenLogicalChannelResponse.STATUS_MISSING_RESOURCE) {
                return OpenChannelResult.statusError(STATUS_MISSING_RESOURCE, "missing_logical_channel", "");
            }
            return OpenChannelResult.statusError(status, "open_channel_failed", "status=" + status);
        }

        private static int readLogicalOrPhysicalSlotIndex(UiccCardInfo card) {
            if (Build.VERSION.SDK_INT >= 33) {
                try {
                    Collection<UiccPortInfo> ports = card.getPorts();
                    if (ports != null) {
                        for (UiccPortInfo p : ports) {
                            if (p != null && p.isActive() && p.getLogicalSlotIndex() >= 0) {
                                return p.getLogicalSlotIndex();
                            }
                        }
                        for (UiccPortInfo p : ports) {
                            if (p != null && p.getLogicalSlotIndex() >= 0) {
                                return p.getLogicalSlotIndex();
                            }
                        }
                    }
                } catch (Throwable ignored) {}
                int idx = card.getPhysicalSlotIndex();
                if (idx >= 0) return idx;
            }
            @SuppressWarnings("deprecation")
            int legacy = card.getSlotIndex();
            return legacy;
        }

        private static Object resolveITelephony(TelephonyManager tm) {
            try {
                Method m = findMethod(TelephonyManager.class, "getITelephony");
                if (m != null) {
                    Object res = m.invoke(tm);
                    if (res != null) return res;
                }
            } catch (Throwable ignored) {}
            try {
                Class<?> smClass = Class.forName("android.os.ServiceManager");
                Method getService = smClass.getMethod("getService", String.class);
                Object binder = getService.invoke(null, "phone");
                if (binder instanceof IBinder) {
                    Class<?> stubClass = Class.forName("com.android.internal.telephony.ITelephony$Stub");
                    Method asInterface = stubClass.getMethod("asInterface", IBinder.class);
                    return asInterface.invoke(null, binder);
                }
            } catch (Throwable ignored) {}
            return null;
        }

        private static Method findMethod(Class<?> cls, String name, Class<?>... params) {
            try {
                Method m = cls.getMethod(name, params);
                m.setAccessible(true);
                return m;
            } catch (NoSuchMethodException ignored) {}
            try {
                Method m = cls.getDeclaredMethod(name, params);
                m.setAccessible(true);
                return m;
            } catch (NoSuchMethodException ignored) {
                return null;
            }
        }

        private static String rootMessage(Throwable ex) {
            return CompanionEsimBridge.rootMessage(ex);
        }
    }

    private static boolean isSecurityException(Throwable ex) {
        Throwable cur = ex;
        while (cur != null) {
            if (cur instanceof SecurityException) return true;
            cur = cur.getCause();
        }
        return false;
    }

    private static String rootMessage(Throwable ex) {
        if (ex == null) return "";
        Throwable cur = ex;
        while (cur instanceof InvocationTargetException && cur.getCause() != null) {
            cur = cur.getCause();
        }
        String msg = cur.getMessage();
        return msg == null || msg.isEmpty() ? cur.getClass().getSimpleName() : msg;
    }
}
