package com.lovitus.mddagent.local;

import android.os.Binder;
import android.os.Build;
import android.os.IBinder;
import android.os.Looper;
import android.os.Process;
import android.telephony.IccOpenLogicalChannelResponse;
import android.telephony.SubscriptionInfo;
import android.telephony.TelephonyManager;
import android.telephony.UiccCardInfo;
import android.telephony.UiccPortInfo;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.ByteArrayOutputStream;
import java.io.InputStreamReader;
import java.io.PrintStream;
import java.lang.reflect.Constructor;
import java.lang.reflect.Field;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collection;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.TreeMap;
import java.util.UUID;

/**
 * Standalone {@code app_process} CLI helper launched via {@code su} from {@code :app}
 * for opt-in Tier-3 root internal-slot eUICC APDU access (OpenEUICC-compatible).
 *
 * <p>Protocol:
 * <ul>
 *   <li>Reads newline-delimited JSON requests from {@code stdin}.</li>
 *   <li>Writes single-line JSON responses prefixed with {@link #RESPONSE_PREFIX} so stray
 *       Android framework {@code stdout}/{@code stderr} chatter cannot corrupt framing.</li>
 *   <li>Tracks every open logical channel in memory and closes all remaining channels in
 *       {@code finally} when {@code stdin} reaches EOF so modem logical channels never leak.</li>
 * </ul>
 */
public final class RootEsimHelper {
    public static final String RESPONSE_PREFIX = "MDD_ROOT_ESIM:";

    public static final int UID_ROOT = 0;
    public static final int UID_RADIO = 1001;
    public static final int UID_SECURE_ELEMENT = 1068;

    public static final int STATUS_NO_ERROR = 1;
    public static final int STATUS_MISSING_RESOURCE = 2;
    public static final int STATUS_NO_SUCH_ELEMENT = 3;
    public static final int STATUS_UNKNOWN_ERROR = 4;

    static final int MAX_GET_RESPONSE_BYTES = 64 * 1024;
    static final int MAX_GET_RESPONSE_ROUNDS = 256;

    enum ChannelMode {
        BY_PORT,
        BY_SLOT,
        BY_SUB
    }

    /** Normalized physical slot summary returned by {@code list_slots}. */
    static final class SlotRecord {
        final int slotIndex;
        final int subId;
        final boolean cardPresent;
        final boolean isEuiccHint;
        final String eidHint;
        final String displayName;

        SlotRecord(int slotIndex, int subId, boolean cardPresent,
                   boolean isEuiccHint, String eidHint, String displayName) {
            this.slotIndex = slotIndex;
            this.subId = subId;
            this.cardPresent = cardPresent;
            this.isEuiccHint = isEuiccHint;
            this.eidHint = eidHint == null ? "" : eidHint.trim();
            this.displayName = displayName == null ? "" : displayName.trim();
        }
    }

    /** Raw result of one {@code ITelephony.iccOpenLogicalChannel*} invocation. */
    static final class RawOpenResponse {
        final int status;
        final int channel;
        final String selectResponseHex;
        final boolean securityException;
        final String error;

        RawOpenResponse(int status, int channel, String selectResponseHex,
                        boolean securityException, String error) {
            this.status = status;
            this.channel = channel;
            this.selectResponseHex = selectResponseHex == null ? "" : selectResponseHex.trim().toUpperCase(Locale.ROOT);
            this.securityException = securityException;
            this.error = error == null ? "" : error;
        }

        static RawOpenResponse ok(int channel, String selectResponseHex) {
            return new RawOpenResponse(STATUS_NO_ERROR, channel, selectResponseHex, false, "");
        }

        static RawOpenResponse error(int status, boolean securityException, String error) {
            return new RawOpenResponse(status, -1, "", securityException, error);
        }
    }

    /** Active opened handle tracked until {@code close_channel} or EOF cleanup. */
    static final class OpenHandle {
        final String token;
        final ChannelMode mode;
        final int logicalSlotIndex;
        final int slotIndex;
        final int portIndex;
        final int subId;
        final int channel;

        OpenHandle(String token, ChannelMode mode, int logicalSlotIndex, int slotIndex,
                   int portIndex, int subId, int channel) {
            this.token = token;
            this.mode = mode;
            this.logicalSlotIndex = logicalSlotIndex;
            this.slotIndex = slotIndex;
            this.portIndex = portIndex;
            this.subId = subId;
            this.channel = channel;
        }
    }

    /** Telephony IPC abstraction (production binder reflection or fake in JVM unit tests). */
    interface TelephonyOps {
        int myUid();
        String callingPackage();
        List<SlotRecord> listSlots();
        default int resolveSubIdForSlot(int slotIndex) { return -1; }
        /**
         * Resolves a logical SIM slot index ({@code internal-slot:<logicalSlot>}) to
         * {@code [physicalSlotIndex, portIndex]} for AOSP 13-16 {@code IccLogicalChannelRequest}.
         */
        default int[] resolvePhysicalSlotAndPort(int logicalSlotIndex) {
            return new int[]{logicalSlotIndex, 0};
        }
        RawOpenResponse openLogicalChannel(ChannelMode mode, int slotIndex, int portIndex,
                                           int subId, String aidHex, int p2);
        String transmitApdu(ChannelMode mode, int slotIndex, int portIndex, int subId, int channel,
                            int cla, int ins, int p1, int p2, int p3, String dataHex) throws Exception;
        boolean closeLogicalChannel(ChannelMode mode, int slotIndex, int portIndex, int subId, int channel);
    }

    /** Chooses callingPackage matching the process UID expected by Android PhoneInterfaceManager. */
    public static String chooseCallingPackage(int uid) {
        if (uid == UID_SECURE_ELEMENT) {
            return "com.android.se";
        }
        return "com.android.phone";
    }

    /** Formats a framed single-line JSON protocol message. */
    public static String formatResponseLine(JSONObject response) {
        String raw = response == null ? "{}" : response.toString();
        raw = raw.replace('\n', ' ').replace('\r', ' ');
        return RESPONSE_PREFIX + raw;
    }

    /** Extracts a framed JSON payload if {@code line} starts with {@link #RESPONSE_PREFIX}; else null. */
    public static JSONObject parseResponseLine(String line) {
        if (line == null || !line.startsWith(RESPONSE_PREFIX)) {
            return null;
        }
        String payload = line.substring(RESPONSE_PREFIX.length()).trim();
        if (payload.isEmpty()) return null;
        try {
            return new JSONObject(payload);
        } catch (JSONException ignored) {
            return null;
        }
    }

    public static void main(String[] args) {
        PrintStream protocolOut = System.out;
        // Redirect stray framework System.out chatter to stderr while writing protocol frames to original stdout.
        System.setOut(System.err);
        prepareLooperSafely();
        enableHiddenApiExemptionsSafely();

        int uid = UID_ROOT;
        try {
            uid = Process.myUid();
        } catch (Throwable ignored) {
        }
        String callingPkg = chooseCallingPackage(uid);
        TelephonyOps ops = new BinderTelephonyOps(uid, callingPkg);
        try (BufferedReader reader = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8))) {
            runLoop(reader, protocolOut, ops);
        } catch (Throwable err) {
            try {
                protocolOut.println(formatResponseLine(fail("helper_fatal", 0, "", rootMessage(err))));
                protocolOut.flush();
            } catch (Throwable ignored) {
            }
        }
    }

    static void runLoop(BufferedReader reader, PrintStream out, TelephonyOps ops) throws Exception {
        SessionProcessor processor = new SessionProcessor(ops);
        try {
            String line;
            while ((line = reader.readLine()) != null) {
                String trimmed = line.trim();
                if (trimmed.isEmpty()) continue;
                JSONObject resp;
                try {
                    JSONObject req = new JSONObject(trimmed);
                    resp = processor.handle(req);
                } catch (Throwable ex) {
                    resp = fail("invalid_request", 0, "", rootMessage(ex));
                }
                out.println(formatResponseLine(resp));
                out.flush();
            }
        } finally {
            processor.closeAllChannels();
        }
    }

    static final class SessionProcessor {
        private final TelephonyOps ops;
        private final Map<String, OpenHandle> openHandles = new LinkedHashMap<>();

        SessionProcessor(TelephonyOps ops) {
            this.ops = ops;
        }

        int openHandleCount() {
            return openHandles.size();
        }

        JSONObject handle(JSONObject req) {
            if (req == null) return fail("invalid_request", 0, "", "Missing request");
            String op = req.optString("op", req.optString("esim_op", "")).trim();
            switch (op) {
                case "ping":
                    return handlePing();
                case "list_slots":
                    return handleListSlots();
                case "open_channel":
                    return handleOpenChannel(req);
                case "transmit_apdu":
                    return handleTransmitApdu(req);
                case "close_channel":
                    return handleCloseChannel(req);
                default:
                    return fail("unsupported_op", 0, "", op);
            }
        }

        private JSONObject handlePing() {
            JSONObject resp = new JSONObject();
            try {
                resp.put("ok", true);
                resp.put("uid", ops.myUid());
                resp.put("calling_pkg", ops.callingPackage());
            } catch (JSONException ignored) {}
            return resp;
        }

        private JSONObject handleListSlots() {
            List<SlotRecord> slots;
            try {
                slots = ops.listSlots();
            } catch (Throwable ex) {
                return fail("list_slots_failed", 0, "", rootMessage(ex));
            }
            JSONArray arr = new JSONArray();
            if (slots != null) {
                for (SlotRecord s : slots) {
                    if (s == null || s.slotIndex < 0) continue;
                    try {
                        JSONObject row = new JSONObject();
                        row.put("slot_index", s.slotIndex);
                        row.put("sub_id", s.subId);
                        row.put("card_present", s.cardPresent);
                        row.put("is_euicc_hint", s.isEuiccHint);
                        row.put("eid_hint", s.eidHint);
                        row.put("display_name", s.displayName);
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

        private JSONObject handleOpenChannel(JSONObject req) {
            int logicalSlotIndex = req.optInt("slot_index", -1);
            int subId = req.optInt("sub_id", -1);
            String aidHex = normalizeHex(req.optString("aid_hex", ""));
            int p2 = req.optInt("p2", 0);
            if (logicalSlotIndex < 0 || aidHex.isEmpty() || !isValidEvenHex(aidHex) || p2 < 0 || p2 > 255) {
                return fail("invalid_esim_request", 0, "", "Invalid slot_index, aid_hex, or p2");
            }
            if (subId <= 0) {
                try {
                    int live = ops.resolveSubIdForSlot(logicalSlotIndex);
                    if (live > 0) subId = live;
                } catch (Throwable ignored) {}
            }
            int physSlotIndex = logicalSlotIndex;
            int portIndex = 0;
            try {
                int[] resolved = ops.resolvePhysicalSlotAndPort(logicalSlotIndex);
                if (resolved != null && resolved.length >= 1 && resolved[0] >= 0) {
                    physSlotIndex = resolved[0];
                }
                if (resolved != null && resolved.length >= 2 && resolved[1] >= 0) {
                    portIndex = resolved[1];
                }
            } catch (Throwable ignored) {}

            closeHandlesForSlot(logicalSlotIndex);

            List<ChannelMode> modes = new ArrayList<>(3);
            modes.add(ChannelMode.BY_PORT);
            modes.add(ChannelMode.BY_SLOT);
            if (subId > 0) {
                modes.add(ChannelMode.BY_SUB);
            }

            boolean explicitNotFound = false;
            boolean explicitMissingResource = false;
            boolean explicitOtherFailure = false;
            boolean explicitSecurityError = false;
            String lastError = "";

            // 1-3. Explicit AID open: ByPort -> BySlot -> BySub
            for (ChannelMode mode : modes) {
                RawOpenResponse res = ops.openLogicalChannel(mode, physSlotIndex, portIndex, subId, aidHex, p2);
                if (res == null) continue;
                if (res.status == STATUS_NO_ERROR && res.channel > 0) {
                    return registerOpenedChannel(mode, logicalSlotIndex, physSlotIndex, portIndex, subId,
                        res.channel, res.selectResponseHex);
                }
                if (res.status == STATUS_NO_SUCH_ELEMENT) {
                    explicitNotFound = true;
                    if (!res.error.isEmpty()) lastError = res.error;
                    break;
                }
                if (res.status == STATUS_MISSING_RESOURCE) {
                    // Do NOT break here: PhoneInterfaceManager also returns STATUS_MISSING_RESOURCE when
                    // (physicalSlot, portIndex) has no active UiccPort, so BY_SUB must still be tried!
                    explicitMissingResource = true;
                } else {
                    explicitOtherFailure = true;
                }
                if (res.securityException) {
                    explicitSecurityError = true;
                }
                if (!res.error.isEmpty()) {
                    lastError = res.error;
                }
            }

            if (explicitNotFound) {
                // Card explicitly answered 6A82 (STATUS_NO_SUCH_ELEMENT): skip Step 4 empty-AID fallback
                // so euicc-go's multi-AID vendor scan advances cleanly without clobbering 6A82.
                return fail("aid_not_found", STATUS_NO_SUCH_ELEMENT, "6A82", lastError);
            }
            if (explicitMissingResource && !explicitOtherFailure) {
                return fail("missing_logical_channel", STATUS_MISSING_RESOURCE, "6A81",
                    lastError.isEmpty() ? "No free logical channel on SIM slot" : lastError);
            }

            // 4. OpenEUICC Empty-AID Manual-SELECT Fallback: only when explicit open failed (!explicitNotFound)
            boolean step4MissingResource = false;
            String[] emptyAids = new String[]{"", null};
            for (String emptyAid : emptyAids) {
                for (ChannelMode mode : modes) {
                    RawOpenResponse emptyRes = ops.openLogicalChannel(mode, physSlotIndex, portIndex, subId, emptyAid, 0);
                    if (emptyRes == null || emptyRes.status != STATUS_NO_ERROR || emptyRes.channel <= 0) {
                        if (emptyRes != null && emptyRes.status == STATUS_MISSING_RESOURCE) {
                            step4MissingResource = true;
                            if (!emptyRes.error.isEmpty()) lastError = emptyRes.error;
                        }
                        continue;
                    }
                    int ch = emptyRes.channel;
                    try {
                        int aidLen = aidHex.length() / 2;
                        String rawSelectResp = ops.transmitApdu(
                            mode, physSlotIndex, portIndex, subId, ch,
                            0x00, 0xA4, 0x04, p2 & 0xFF, aidLen, aidHex);
                        SelectOutcome sel = collectSelectWithGetResponse(mode, physSlotIndex, portIndex, subId, ch, rawSelectResp);
                        if (sel.sw1 == 0x90 && sel.sw2 == 0x00) {
                            return registerOpenedChannel(mode, logicalSlotIndex, physSlotIndex, portIndex, subId,
                                ch, sel.fullResponseHex);
                        }
                        if (sel.sw1 == 0x91) {
                            String normalized = replaceTrailingSw9000(sel.fullResponseHex);
                            return registerOpenedChannel(mode, logicalSlotIndex, physSlotIndex, portIndex, subId,
                                ch, normalized);
                        }
                        ops.closeLogicalChannel(mode, physSlotIndex, portIndex, subId, ch);
                        String swHex = String.format(Locale.ROOT, "%02X%02X", sel.sw1 & 0xFF, sel.sw2 & 0xFF);
                        if (sel.sw1 == 0x6A && sel.sw2 == 0x82) {
                            return fail("aid_not_found", STATUS_NO_SUCH_ELEMENT, "6A82",
                                "Manual SELECT returned 6A82");
                        }
                        if (sel.sw1 == 0x6A && sel.sw2 == 0x81) {
                            step4MissingResource = true;
                            lastError = "Manual SELECT returned 6A81";
                            continue;
                        }
                        lastError = "Manual SELECT failed with SW=" + swHex;
                    } catch (Throwable ex) {
                        ops.closeLogicalChannel(mode, physSlotIndex, portIndex, subId, ch);
                        lastError = rootMessage(ex);
                    }
                }
            }

            if (explicitSecurityError) {
                return fail("isdr_restricted", STATUS_UNKNOWN_ERROR, "",
                    lastError.isEmpty() ? "Root helper blocked from opening ISD-R AID" : lastError);
            }
            if (explicitMissingResource || step4MissingResource) {
                return fail("missing_logical_channel", STATUS_MISSING_RESOURCE, "6A81",
                    lastError.isEmpty() ? "No free logical channel on SIM slot" : lastError);
            }
            return fail("open_channel_failed", STATUS_UNKNOWN_ERROR, "",
                lastError.isEmpty() ? "Unable to open logical channel via root ITelephony" : lastError);
        }

        private SelectOutcome collectSelectWithGetResponse(ChannelMode mode, int slotIndex, int portIndex,
                                                           int subId, int channel, String firstRapduHex) throws Exception {
            String currentHex = normalizeHex(firstRapduHex);
            byte[] current = fromHex(currentHex);
            if (current.length < 2) {
                throw new IllegalStateException("Short manual SELECT R-APDU");
            }
            int sw1 = current[current.length - 2] & 0xFF;
            int sw2 = current[current.length - 1] & 0xFF;
            if (sw1 != 0x61) {
                return new SelectOutcome(sw1, sw2, currentHex);
            }

            ByteArrayOutputStream payload = new ByteArrayOutputStream();
            if (current.length > 2) {
                payload.write(current, 0, current.length - 2);
            }
            int rounds = 0;
            while (sw1 == 0x61 && rounds < MAX_GET_RESPONSE_ROUNDS) {
                rounds++;
                int le = sw2 & 0xFF;
                String nextHex = normalizeHex(ops.transmitApdu(
                    mode, slotIndex, portIndex, subId, channel,
                    0x00, 0xC0, 0x00, 0x00, le, ""));
                byte[] next = fromHex(nextHex);
                if (next.length < 2) {
                    throw new IllegalStateException("Short GET RESPONSE R-APDU during manual SELECT");
                }
                int nextSw1 = next[next.length - 2] & 0xFF;
                int nextSw2 = next[next.length - 1] & 0xFF;
                if (nextSw1 == 0x6C) {
                    // Wrong Le: retry once with card-indicated length
                    nextHex = normalizeHex(ops.transmitApdu(
                        mode, slotIndex, portIndex, subId, channel,
                        0x00, 0xC0, 0x00, 0x00, nextSw2 & 0xFF, ""));
                    next = fromHex(nextHex);
                    if (next.length < 2) {
                        throw new IllegalStateException("Short GET RESPONSE R-APDU after 6Cxx retry");
                    }
                    nextSw1 = next[next.length - 2] & 0xFF;
                    nextSw2 = next[next.length - 1] & 0xFF;
                }
                if (next.length > 2) {
                    if (payload.size() + (next.length - 2) > MAX_GET_RESPONSE_BYTES) {
                        throw new IllegalStateException("Manual SELECT GET RESPONSE exceeded 64 KiB cap");
                    }
                    payload.write(next, 0, next.length - 2);
                }
                sw1 = nextSw1;
                sw2 = nextSw2;
            }
            payload.write(sw1);
            payload.write(sw2);
            return new SelectOutcome(sw1, sw2, bytesToHex(payload.toByteArray()));
        }

        private JSONObject registerOpenedChannel(ChannelMode mode, int logicalSlotIndex,
                                                 int physSlotIndex, int portIndex,
                                                 int subId, int channel, String selectRespHex) {
            String token = "root-" + UUID.randomUUID().toString().replace("-", "").substring(0, 16);
            openHandles.put(token, new OpenHandle(token, mode, logicalSlotIndex, physSlotIndex, portIndex, subId, channel));
            JSONObject resp = new JSONObject();
            try {
                resp.put("ok", true);
                resp.put("session_token", token);
                resp.put("channel", channel);
                resp.put("select_response_hex", selectRespHex == null ? "" : selectRespHex);
            } catch (JSONException ignored) {}
            return resp;
        }

        private JSONObject handleTransmitApdu(JSONObject req) {
            String token = req.optString("session_token", "").trim();
            int cla = req.optInt("cla", -1);
            int ins = req.optInt("ins", -1);
            int p1 = req.optInt("p1", -1);
            int p2 = req.optInt("p2", -1);
            int p3 = req.optInt("p3", -1);
            String dataHex = normalizeHex(req.optString("data_hex", ""));
            if (token.isEmpty() || cla < 0 || cla > 255 || ins < 0 || ins > 255
                    || p1 < 0 || p1 > 255 || p2 < 0 || p2 > 255 || p3 < -1 || p3 > 255
                    || (!dataHex.isEmpty() && !isValidEvenHex(dataHex))) {
                return fail("invalid_esim_request", 0, "", "Invalid transmit_apdu fields");
            }
            OpenHandle h = openHandles.get(token);
            if (h == null) {
                return fail("session_not_found", 0, "", "Logical channel session not found");
            }
            try {
                String rapdu = normalizeHex(ops.transmitApdu(
                    h.mode, h.slotIndex, h.portIndex, h.subId, h.channel,
                    cla, ins, p1, p2, p3, dataHex));
                if (rapdu.length() < 4) {
                    return fail("transmit_apdu_failed", 0, "", "Empty or short R-APDU");
                }
                JSONObject resp = new JSONObject();
                resp.put("ok", true);
                resp.put("rapdu_hex", rapdu);
                return resp;
            } catch (Throwable ex) {
                return fail("transmit_apdu_failed", 0, "", rootMessage(ex));
            }
        }

        private JSONObject handleCloseChannel(JSONObject req) {
            String token = req.optString("session_token", "").trim();
            OpenHandle h = token.isEmpty() ? null : openHandles.remove(token);
            if (h != null) {
                try {
                    ops.closeLogicalChannel(h.mode, h.slotIndex, h.portIndex, h.subId, h.channel);
                } catch (Throwable ignored) {}
            }
            JSONObject resp = new JSONObject();
            try { resp.put("ok", true); } catch (JSONException ignored) {}
            return resp;
        }

        private void closeHandlesForSlot(int logicalSlotIndex) {
            Iterator<Map.Entry<String, OpenHandle>> it = openHandles.entrySet().iterator();
            while (it.hasNext()) {
                OpenHandle h = it.next().getValue();
                if (h.logicalSlotIndex == logicalSlotIndex) {
                    it.remove();
                    try {
                        ops.closeLogicalChannel(h.mode, h.slotIndex, h.portIndex, h.subId, h.channel);
                    } catch (Throwable ignored) {}
                }
            }
        }

        void closeAllChannels() {
            for (OpenHandle h : openHandles.values()) {
                try {
                    ops.closeLogicalChannel(h.mode, h.slotIndex, h.portIndex, h.subId, h.channel);
                } catch (Throwable ignored) {}
            }
            openHandles.clear();
        }
    }

    private static final class SelectOutcome {
        final int sw1;
        final int sw2;
        final String fullResponseHex;

        SelectOutcome(int sw1, int sw2, String fullResponseHex) {
            this.sw1 = sw1;
            this.sw2 = sw2;
            this.fullResponseHex = fullResponseHex;
        }
    }

    // -------------------------------------------------------------------------
    // Dynamic reflection matcher across Android 10-16 ITelephony / ISub variants
    // -------------------------------------------------------------------------

    static final class InvocationPlan {
        final Method method;
        final Object[] args;

        InvocationPlan(Method method, Object[] args) {
            this.method = method;
            this.args = args;
        }

        Object invoke(Object target) throws Exception {
            method.setAccessible(true);
            return method.invoke(target, args);
        }
    }

    static Method findLogicalChannelRequestMethod(Class<?> cls, String methodName) {
        if (cls == null || methodName == null) return null;
        for (Method m : cls.getMethods()) {
            if (methodName.equals(m.getName()) && m.getParameterCount() == 1) {
                Class<?> p = m.getParameterTypes()[0];
                if (!p.isPrimitive()
                        && ("com.android.internal.telephony.IccLogicalChannelRequest".equals(p.getName())
                            || "IccLogicalChannelRequest".equals(p.getSimpleName()))) {
                    m.setAccessible(true);
                    return m;
                }
            }
        }
        for (Class<?> cur = cls; cur != null; cur = cur.getSuperclass()) {
            for (Method m : cur.getDeclaredMethods()) {
                if (methodName.equals(m.getName()) && m.getParameterCount() == 1) {
                    Class<?> p = m.getParameterTypes()[0];
                    if (!p.isPrimitive()
                            && ("com.android.internal.telephony.IccLogicalChannelRequest".equals(p.getName())
                                || "IccLogicalChannelRequest".equals(p.getSimpleName()))) {
                        m.setAccessible(true);
                        return m;
                    }
                }
            }
        }
        return null;
    }

    static Object buildLogicalChannelRequest(Class<?> reqCls, int subId, int slotIndex, int portIndex,
                                             String callingPkg, String aid, int p2, int channel,
                                             IBinder binder, boolean isOpen) {
        if (reqCls == null) return null;
        try {
            Constructor<?> ctor = reqCls.getDeclaredConstructor();
            ctor.setAccessible(true);
            Object req = ctor.newInstance();
            setFieldIfPresent(req, "subId", subId);
            setFieldIfPresent(req, "slotIndex", slotIndex);
            setFieldIfPresent(req, "portIndex", portIndex);
            setFieldIfPresent(req, "callingPackage", callingPkg);
            if (isOpen) {
                setFieldIfPresent(req, "aid", aid);
                setFieldIfPresent(req, "p2", p2);
                setFieldIfPresent(req, "channel", -1);
                if (binder != null) {
                    setFieldIfPresent(req, "binder", binder);
                }
            } else {
                setFieldIfPresent(req, "channel", channel);
            }
            return req;
        } catch (Throwable ignored) {
            return null;
        }
    }

    private static void setFieldIfPresent(Object target, String fieldName, Object value) {
        if (target == null || fieldName == null) return;
        for (Class<?> cur = target.getClass(); cur != null; cur = cur.getSuperclass()) {
            try {
                Field f = cur.getDeclaredField(fieldName);
                f.setAccessible(true);
                f.set(target, value);
                return;
            } catch (NoSuchFieldException ignored) {
            } catch (Throwable ignored) {
                return;
            }
        }
    }

    static InvocationPlan matchOpenByPort(Class<?> cls, int slotIndex, int portIndex,
                                          String callingPkg, String aid, int p2) {
        return matchOpenByPort(cls, slotIndex, portIndex, callingPkg, aid, p2, null);
    }

    static InvocationPlan matchOpenByPort(Class<?> cls, int slotIndex, int portIndex,
                                          String callingPkg, String aid, int p2, IBinder clientBinder) {
        // Android 13-16 AOSP ITelephony.iccOpenLogicalChannel(IccLogicalChannelRequest)
        Method reqMethod = findLogicalChannelRequestMethod(cls, "iccOpenLogicalChannel");
        if (reqMethod != null) {
            Object req = buildLogicalChannelRequest(reqMethod.getParameterTypes()[0],
                -1, slotIndex, portIndex, callingPkg, aid, p2, -1, clientBinder, true);
            if (req != null) return new InvocationPlan(reqMethod, new Object[]{req});
        }
        // Legacy Android 10-12 primitive overloads
        Method m = findMethod(cls, "iccOpenLogicalChannelByPort",
            int.class, int.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, callingPkg, aid, p2});
        m = findMethod(cls, "iccOpenLogicalChannelByPort",
            int.class, int.class, String.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, callingPkg, null, aid, p2});
        m = findMethod(cls, "iccOpenLogicalChannelByPort",
            int.class, int.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, aid, p2});
        return null;
    }

    static InvocationPlan matchOpenBySlot(Class<?> cls, int slotIndex,
                                          String callingPkg, String aid, int p2) {
        return matchOpenBySlot(cls, slotIndex, callingPkg, aid, p2, null);
    }

    static InvocationPlan matchOpenBySlot(Class<?> cls, int slotIndex,
                                          String callingPkg, String aid, int p2, IBinder clientBinder) {
        // Android 13-16 AOSP ITelephony.iccOpenLogicalChannel(IccLogicalChannelRequest)
        Method reqMethod = findLogicalChannelRequestMethod(cls, "iccOpenLogicalChannel");
        if (reqMethod != null) {
            Object req = buildLogicalChannelRequest(reqMethod.getParameterTypes()[0],
                -1, slotIndex, 0, callingPkg, aid, p2, -1, clientBinder, true);
            if (req != null) return new InvocationPlan(reqMethod, new Object[]{req});
        }
        // Legacy Android 10-12 primitive overloads
        Method m = findMethod(cls, "iccOpenLogicalChannelBySlot",
            int.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, callingPkg, aid, p2});
        m = findMethod(cls, "iccOpenLogicalChannelBySlot",
            int.class, String.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, callingPkg, null, aid, p2});
        m = findMethod(cls, "iccOpenLogicalChannelBySlot",
            int.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, aid, p2});
        return null;
    }

    static InvocationPlan matchOpenBySub(Class<?> cls, int subId,
                                         String callingPkg, String aid, int p2) {
        return matchOpenBySub(cls, subId, callingPkg, aid, p2, null);
    }

    static InvocationPlan matchOpenBySub(Class<?> cls, int subId,
                                         String callingPkg, String aid, int p2, IBinder clientBinder) {
        // Android 13-16 AOSP ITelephony.iccOpenLogicalChannel(IccLogicalChannelRequest)
        Method reqMethod = findLogicalChannelRequestMethod(cls, "iccOpenLogicalChannel");
        if (reqMethod != null) {
            Object req = buildLogicalChannelRequest(reqMethod.getParameterTypes()[0],
                subId, -1, 0, callingPkg, aid, p2, -1, clientBinder, true);
            if (req != null) return new InvocationPlan(reqMethod, new Object[]{req});
        }
        // Legacy Android 10-12 primitive overloads
        Method m = findMethod(cls, "iccOpenLogicalChannel",
            int.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, callingPkg, aid, p2});
        m = findMethod(cls, "iccOpenLogicalChannel",
            int.class, String.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, callingPkg, null, aid, p2});
        m = findMethod(cls, "iccOpenLogicalChannel",
            int.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, aid, p2});
        return null;
    }

    static InvocationPlan matchTransmitByPort(Class<?> cls, int slotIndex, int portIndex,
                                              String callingPkg, int channel, int cla, int ins,
                                              int p1, int p2, int p3, String data) {
        Method m = findMethod(cls, "iccTransmitApduLogicalChannelByPort",
            int.class, int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, channel, cla, ins, p1, p2, p3, data});
        m = findMethod(cls, "iccTransmitApduLogicalChannelByPort",
            int.class, int.class, String.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, callingPkg, channel, cla, ins, p1, p2, p3, data});
        m = findMethod(cls, "iccTransmitApduLogicalChannelByPort",
            int.class, int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, channel, cla, ins, p1, p2, p3, data, callingPkg});
        m = findMethod(cls, "iccTransmitApduLogicalChannelByPort",
            int.class, int.class, String.class, String.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, callingPkg, null, channel, cla, ins, p1, p2, p3, data});
        return null;
    }

    static InvocationPlan matchTransmitBySlot(Class<?> cls, int slotIndex,
                                              String callingPkg, int channel, int cla, int ins,
                                              int p1, int p2, int p3, String data) {
        Method m = findMethod(cls, "iccTransmitApduLogicalChannelBySlot",
            int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, channel, cla, ins, p1, p2, p3, data});
        m = findMethod(cls, "iccTransmitApduLogicalChannelBySlot",
            int.class, String.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, callingPkg, channel, cla, ins, p1, p2, p3, data});
        m = findMethod(cls, "iccTransmitApduLogicalChannelBySlot",
            int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, channel, cla, ins, p1, p2, p3, data, callingPkg});
        m = findMethod(cls, "iccTransmitApduLogicalChannelBySlot",
            int.class, String.class, String.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, callingPkg, null, channel, cla, ins, p1, p2, p3, data});
        // Android 13-16 removed iccTransmitApduLogicalChannelBySlot; TelephonyManager delegates to ByPort(slotIndex, 0, ...)
        return matchTransmitByPort(cls, slotIndex, 0, callingPkg, channel, cla, ins, p1, p2, p3, data);
    }

    static InvocationPlan matchTransmitBySub(Class<?> cls, int subId,
                                             String callingPkg, int channel, int cla, int ins,
                                             int p1, int p2, int p3, String data) {
        Method m = findMethod(cls, "iccTransmitApduLogicalChannel",
            int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, channel, cla, ins, p1, p2, p3, data});
        m = findMethod(cls, "iccTransmitApduLogicalChannel",
            int.class, String.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, callingPkg, channel, cla, ins, p1, p2, p3, data});
        m = findMethod(cls, "iccTransmitApduLogicalChannel",
            int.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, channel, cla, ins, p1, p2, p3, data, callingPkg});
        m = findMethod(cls, "iccTransmitApduLogicalChannel",
            int.class, String.class, String.class, int.class, int.class, int.class, int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, callingPkg, null, channel, cla, ins, p1, p2, p3, data});
        return null;
    }

    static InvocationPlan matchCloseByPort(Class<?> cls, int slotIndex, int portIndex,
                                           String callingPkg, int channel) {
        // Android 13-16 AOSP ITelephony.iccCloseLogicalChannel(IccLogicalChannelRequest)
        Method reqMethod = findLogicalChannelRequestMethod(cls, "iccCloseLogicalChannel");
        if (reqMethod != null) {
            Object req = buildLogicalChannelRequest(reqMethod.getParameterTypes()[0],
                -1, slotIndex, portIndex, callingPkg, null, 0, channel, null, false);
            if (req != null) return new InvocationPlan(reqMethod, new Object[]{req});
        }
        // Legacy Android 10-12 primitive overloads
        Method m = findMethod(cls, "iccCloseLogicalChannelByPort",
            int.class, int.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, channel});
        m = findMethod(cls, "iccCloseLogicalChannelByPort",
            int.class, int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, channel, callingPkg});
        m = findMethod(cls, "iccCloseLogicalChannelByPort",
            int.class, int.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, callingPkg, channel});
        m = findMethod(cls, "iccCloseLogicalChannelByPort",
            int.class, int.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, portIndex, callingPkg, null, channel});
        return null;
    }

    static InvocationPlan matchCloseBySlot(Class<?> cls, int slotIndex,
                                           String callingPkg, int channel) {
        // Android 13-16 AOSP ITelephony.iccCloseLogicalChannel(IccLogicalChannelRequest)
        Method reqMethod = findLogicalChannelRequestMethod(cls, "iccCloseLogicalChannel");
        if (reqMethod != null) {
            Object req = buildLogicalChannelRequest(reqMethod.getParameterTypes()[0],
                -1, slotIndex, 0, callingPkg, null, 0, channel, null, false);
            if (req != null) return new InvocationPlan(reqMethod, new Object[]{req});
        }
        // Legacy Android 10-12 primitive overloads
        Method m = findMethod(cls, "iccCloseLogicalChannelBySlot",
            int.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, channel});
        m = findMethod(cls, "iccCloseLogicalChannelBySlot",
            int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, channel, callingPkg});
        m = findMethod(cls, "iccCloseLogicalChannelBySlot",
            int.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, callingPkg, channel});
        m = findMethod(cls, "iccCloseLogicalChannelBySlot",
            int.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{slotIndex, callingPkg, null, channel});
        return null;
    }

    static InvocationPlan matchCloseBySub(Class<?> cls, int subId,
                                          String callingPkg, int channel) {
        // Android 13-16 AOSP ITelephony.iccCloseLogicalChannel(IccLogicalChannelRequest)
        Method reqMethod = findLogicalChannelRequestMethod(cls, "iccCloseLogicalChannel");
        if (reqMethod != null) {
            Object req = buildLogicalChannelRequest(reqMethod.getParameterTypes()[0],
                subId, -1, 0, callingPkg, null, 0, channel, null, false);
            if (req != null) return new InvocationPlan(reqMethod, new Object[]{req});
        }
        // Legacy Android 10-12 primitive overloads
        Method m = findMethod(cls, "iccCloseLogicalChannel",
            int.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, channel});
        m = findMethod(cls, "iccCloseLogicalChannel",
            int.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, callingPkg, channel});
        m = findMethod(cls, "iccCloseLogicalChannel",
            int.class, int.class, String.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, channel, callingPkg});
        m = findMethod(cls, "iccCloseLogicalChannel",
            int.class, String.class, String.class, int.class);
        if (m != null) return new InvocationPlan(m, new Object[]{subId, callingPkg, null, channel});
        return null;
    }

    // -------------------------------------------------------------------------
    // Production Binder-backed TelephonyOps (ITelephony + ISub)
    // -------------------------------------------------------------------------

    private static final class BinderTelephonyOps implements TelephonyOps {
        private final int uid;
        private final String callingPkg;
        // Process-lifetime strong reference so PhoneInterfaceManager's death recipient never closes
        // open logical channels due to GC finalizing a transient BBinder mid-download!
        private final IBinder clientBinder;
        private Object iTelephony;
        private Object iSub;

        BinderTelephonyOps(int uid, String callingPkg) {
            this.uid = uid;
            this.callingPkg = callingPkg;
            IBinder binder = null;
            try {
                binder = new Binder();
            } catch (Throwable ignored) {
            }
            this.clientBinder = binder;
        }

        @Override public int myUid() { return uid; }
        @Override public String callingPackage() { return callingPkg; }

        private synchronized Object telephony() {
            if (iTelephony == null) {
                iTelephony = resolveBinderInterface("phone", "com.android.internal.telephony.ITelephony$Stub");
            }
            return iTelephony;
        }

        private synchronized Object subService() {
            if (iSub == null) {
                iSub = resolveBinderInterface("isub", "com.android.internal.telephony.ISub$Stub");
            }
            return iSub;
        }

        @Override
        public List<SlotRecord> listSlots() {
            Object itel = telephony();
            Object isub = subService();
            int modemCount = queryActiveModemCount(itel);
            int maxSlot = modemCount - 1;

            Map<Integer, SlotAccumulator> map = new TreeMap<>();

            // 1. Query ISub active subscriptions
            for (SubscriptionInfo info : queryActiveSubscriptions(isub, callingPkg)) {
                if (info == null) continue;
                int slot = info.getSimSlotIndex();
                if (slot < 0) continue;
                if (slot > maxSlot) maxSlot = slot;
                SlotAccumulator acc = map.computeIfAbsent(slot, SlotAccumulator::new);
                if (info.getSubscriptionId() > 0) acc.subId = info.getSubscriptionId();
                acc.cardPresent = true;
                CharSequence dn = info.getDisplayName();
                CharSequence cn = info.getCarrierName();
                if (dn != null && !dn.toString().trim().isEmpty()) {
                    acc.displayName = dn.toString().trim();
                } else if (cn != null && !cn.toString().trim().isEmpty()) {
                    acc.displayName = cn.toString().trim();
                }
            }

            // 2. Query ITelephony.getUiccCardsInfo(callingPkg) (API 29+)
            if (Build.VERSION.SDK_INT >= 29) {
                for (UiccCardInfo card : queryUiccCardsInfo(itel, callingPkg)) {
                    if (card == null) continue;
                    int slot = readUiccCardSlotIndex(card);
                    if (slot < 0) continue;
                    if (slot > maxSlot) maxSlot = slot;
                    SlotAccumulator acc = map.computeIfAbsent(slot, SlotAccumulator::new);
                    String eid = card.getEid();
                    if (eid != null && !eid.trim().isEmpty()) {
                        acc.eidHint = eid.trim();
                    }
                    if (card.isEuicc() || !acc.eidHint.isEmpty()) {
                        acc.isEuiccHint = true;
                    }
                    if (acc.isEuiccHint || card.getCardId() >= 0) {
                        acc.cardPresent = true;
                    }
                }
            }

            // 3. Query ITelephony.getUiccSlotsInfo() (detects blank/inactive removable eSIM cards with subId = -1!)
            Object[] uiccSlots = queryUiccSlotsInfo(itel);
            if (uiccSlots != null) {
                for (int idx = 0; idx < uiccSlots.length; idx++) {
                    Object slotObj = uiccSlots[idx];
                    if (slotObj == null) continue;
                    int logicalSlot = readUiccSlotInfoLogicalIndex(slotObj, idx);
                    if (logicalSlot < 0) continue;
                    if (logicalSlot > maxSlot) maxSlot = logicalSlot;
                    SlotAccumulator acc = map.computeIfAbsent(logicalSlot, SlotAccumulator::new);
                    int cardState = readIntProperty(slotObj, "getCardStateInfo", -1);
                    // UiccSlotInfo.CARD_STATE_INFO_PRESENT == 2
                    if (cardState == 2) {
                        acc.cardPresent = true;
                    }
                    if (readBoolProperty(slotObj, "getIsEuicc", false)) {
                        acc.isEuiccHint = true;
                    }
                    String cardId = readStringProperty(slotObj, "getCardId");
                    if (!cardId.isEmpty() && acc.isEuiccHint && acc.eidHint.isEmpty() && cardId.length() >= 32) {
                        acc.eidHint = cardId;
                    }
                }
            }

            // 4. Probe per-slot SIM state across 0..maxSlot so all physical slots (including Slot 0 & Slot 1) are checked!
            int totalSlots = Math.max(0, maxSlot + 1);
            List<SlotRecord> out = new ArrayList<>(totalSlots);
            for (int slot = 0; slot < totalSlots; slot++) {
                SlotAccumulator acc = map.computeIfAbsent(slot, SlotAccumulator::new);
                int simState = querySimStateForSlot(itel, slot);
                if (simState != TelephonyManager.SIM_STATE_ABSENT
                        && simState != TelephonyManager.SIM_STATE_UNKNOWN) {
                    acc.cardPresent = true;
                }
                if (acc.subId <= 0) {
                    int resolved = querySubIdForSlot(isub, slot, callingPkg);
                    if (resolved > 0) acc.subId = resolved;
                }
                out.add(new SlotRecord(slot, acc.subId, acc.cardPresent, acc.isEuiccHint, acc.eidHint, acc.displayName));
            }
            return out;
        }

        @Override
        public int resolveSubIdForSlot(int slotIndex) {
            return querySubIdForSlot(subService(), slotIndex, callingPkg);
        }

        @Override
        public int[] resolvePhysicalSlotAndPort(int logicalSlotIndex) {
            if (logicalSlotIndex < 0) {
                return new int[]{logicalSlotIndex, 0};
            }
            Object itel = telephony();
            // 1. Android 13+ UiccCardInfo.getPorts() -> (physicalSlotIndex, portIndex)
            if (Build.VERSION.SDK_INT >= 33) {
                int[] fallback = null;
                for (UiccCardInfo card : queryUiccCardsInfo(itel, callingPkg)) {
                    if (card == null) continue;
                    int physSlot = card.getPhysicalSlotIndex();
                    if (physSlot < 0) continue;
                    try {
                        Collection<UiccPortInfo> ports = card.getPorts();
                        if (ports != null) {
                            for (UiccPortInfo p : ports) {
                                if (p != null && p.getLogicalSlotIndex() == logicalSlotIndex) {
                                    int[] pair = new int[]{physSlot, Math.max(0, p.getPortIndex())};
                                    if (p.isActive()) return pair;
                                    if (fallback == null) fallback = pair;
                                }
                            }
                        }
                    } catch (Throwable ignored) {}
                }
                if (fallback != null) return fallback;
            }
            // 2. UiccSlotInfo[] -> (physicalSlotIndex, portIndex)
            Object[] uiccSlots = queryUiccSlotsInfo(itel);
            if (uiccSlots != null) {
                int[] fallback = null;
                for (int physIdx = 0; physIdx < uiccSlots.length; physIdx++) {
                    Object slotObj = uiccSlots[physIdx];
                    if (slotObj == null) continue;
                    try {
                        Method getPorts = findMethod(slotObj.getClass(), "getPorts");
                        if (getPorts != null) {
                            Object portsObj = getPorts.invoke(slotObj);
                            if (portsObj instanceof Collection) {
                                for (Object p : (Collection<?>) portsObj) {
                                    if (p == null) continue;
                                    if (readIntProperty(p, "getLogicalSlotIndex", -1) == logicalSlotIndex) {
                                        int portIdx = Math.max(0, readIntProperty(p, "getPortIndex", 0));
                                        int[] pair = new int[]{physIdx, portIdx};
                                        if (readBoolProperty(p, "isActive", false)) return pair;
                                        if (fallback == null) fallback = pair;
                                    }
                                }
                            }
                        }
                    } catch (Throwable ignored) {}
                    if (fallback == null
                            && readIntProperty(slotObj, "getLogicalSlotIndex", -1) == logicalSlotIndex) {
                        fallback = new int[]{physIdx, 0};
                    }
                }
                if (fallback != null) return fallback;
            }
            return new int[]{logicalSlotIndex, 0};
        }

        @Override
        public RawOpenResponse openLogicalChannel(ChannelMode mode, int slotIndex, int portIndex,
                                                  int subId, String aidHex, int p2) {
            Object itel = telephony();
            if (itel == null) {
                return RawOpenResponse.error(STATUS_UNKNOWN_ERROR, false, "ITelephony service unavailable");
            }
            InvocationPlan plan;
            switch (mode) {
                case BY_PORT:
                    plan = matchOpenByPort(itel.getClass(), slotIndex, portIndex, callingPkg, aidHex, p2, clientBinder);
                    break;
                case BY_SLOT:
                    plan = matchOpenBySlot(itel.getClass(), slotIndex, callingPkg, aidHex, p2, clientBinder);
                    break;
                case BY_SUB:
                    if (subId <= 0) return null;
                    plan = matchOpenBySub(itel.getClass(), subId, callingPkg, aidHex, p2, clientBinder);
                    break;
                default:
                    plan = null;
            }
            if (plan == null) return null;
            try {
                Object res = plan.invoke(itel);
                if (!(res instanceof IccOpenLogicalChannelResponse)) {
                    return RawOpenResponse.error(STATUS_UNKNOWN_ERROR, false, "Null IccOpenLogicalChannelResponse");
                }
                IccOpenLogicalChannelResponse resp = (IccOpenLogicalChannelResponse) res;
                int st = resp.getStatus();
                if (st == IccOpenLogicalChannelResponse.STATUS_NO_ERROR) {
                    return RawOpenResponse.ok(resp.getChannel(), bytesToHex(resp.getSelectResponse()));
                }
                if (st == IccOpenLogicalChannelResponse.STATUS_NO_SUCH_ELEMENT) {
                    return RawOpenResponse.error(STATUS_NO_SUCH_ELEMENT, false, "STATUS_NO_SUCH_ELEMENT");
                }
                if (st == IccOpenLogicalChannelResponse.STATUS_MISSING_RESOURCE) {
                    return RawOpenResponse.error(STATUS_MISSING_RESOURCE, false, "STATUS_MISSING_RESOURCE");
                }
                return RawOpenResponse.error(st, false, "open status=" + st);
            } catch (Throwable ex) {
                return RawOpenResponse.error(STATUS_UNKNOWN_ERROR, isSecurityException(ex), rootMessage(ex));
            }
        }

        @Override
        public String transmitApdu(ChannelMode mode, int slotIndex, int portIndex, int subId, int channel,
                                   int cla, int ins, int p1, int p2, int p3, String dataHex) throws Exception {
            Object itel = telephony();
            if (itel == null) throw new IllegalStateException("ITelephony service unavailable");
            String payload = dataHex == null ? "" : dataHex;
            InvocationPlan plan;
            switch (mode) {
                case BY_PORT:
                    plan = matchTransmitByPort(itel.getClass(), slotIndex, portIndex, callingPkg,
                        channel, cla, ins, p1, p2, p3, payload);
                    break;
                case BY_SLOT:
                    plan = matchTransmitBySlot(itel.getClass(), slotIndex, callingPkg,
                        channel, cla, ins, p1, p2, p3, payload);
                    break;
                case BY_SUB:
                    plan = matchTransmitBySub(itel.getClass(), subId, callingPkg,
                        channel, cla, ins, p1, p2, p3, payload);
                    break;
                default:
                    plan = null;
            }
            if (plan == null) {
                throw new NoSuchMethodException("No matching ITelephony transmit APDU method for " + mode);
            }
            Object res = plan.invoke(itel);
            return res == null ? "" : res.toString();
        }

        @Override
        public boolean closeLogicalChannel(ChannelMode mode, int slotIndex, int portIndex, int subId, int channel) {
            Object itel = telephony();
            if (itel == null) return false;
            InvocationPlan plan;
            switch (mode) {
                case BY_PORT:
                    plan = matchCloseByPort(itel.getClass(), slotIndex, portIndex, callingPkg, channel);
                    break;
                case BY_SLOT:
                    plan = matchCloseBySlot(itel.getClass(), slotIndex, callingPkg, channel);
                    break;
                case BY_SUB:
                    plan = matchCloseBySub(itel.getClass(), subId, callingPkg, channel);
                    break;
                default:
                    plan = null;
            }
            if (plan == null) return false;
            try {
                Object res = plan.invoke(itel);
                return res == null || Boolean.TRUE.equals(res);
            } catch (Throwable ignored) {
                return false;
            }
        }
    }

    private static final class SlotAccumulator {
        final int slotIndex;
        int subId = -1;
        boolean cardPresent;
        boolean isEuiccHint;
        String eidHint = "";
        String displayName = "";

        SlotAccumulator(int slotIndex) {
            this.slotIndex = slotIndex;
        }
    }

    // -------------------------------------------------------------------------
    // Android ServiceManager / Hidden API / Reflection Utilities
    // -------------------------------------------------------------------------

    private static void prepareLooperSafely() {
        try {
            if (Looper.getMainLooper() == null) {
                Looper.prepareMainLooper();
            }
        } catch (Throwable ignored) {
        }
    }

    private static void enableHiddenApiExemptionsSafely() {
        try {
            Method forName = Class.class.getDeclaredMethod("forName", String.class);
            Method getDeclaredMethod = Class.class.getDeclaredMethod("getDeclaredMethod", String.class, Class[].class);
            Class<?> vmRuntimeCls = (Class<?>) forName.invoke(null, "dalvik.system.VMRuntime");
            Method getRuntime = (Method) getDeclaredMethod.invoke(vmRuntimeCls, "getRuntime", new Class<?>[0]);
            Method setExemptions = (Method) getDeclaredMethod.invoke(
                vmRuntimeCls, "setHiddenApiExemptions", new Class<?>[]{String[].class});
            Object runtime = getRuntime.invoke(null);
            setExemptions.invoke(runtime, (Object) new String[]{"L"});
            return;
        } catch (Throwable ignored) {
        }
        try {
            Class<?> vmRuntimeCls = Class.forName("dalvik.system.VMRuntime");
            Object runtime = vmRuntimeCls.getDeclaredMethod("getRuntime").invoke(null);
            vmRuntimeCls.getDeclaredMethod("setHiddenApiExemptions", String[].class)
                .invoke(runtime, (Object) new String[]{"L"});
        } catch (Throwable ignored) {
        }
    }

    private static Object resolveBinderInterface(String serviceName, String stubClassName) {
        try {
            Class<?> smClass = Class.forName("android.os.ServiceManager");
            Method getService = smClass.getMethod("getService", String.class);
            Object binder = getService.invoke(null, serviceName);
            if (binder instanceof IBinder) {
                Class<?> stubClass = Class.forName(stubClassName);
                Method asInterface = stubClass.getMethod("asInterface", IBinder.class);
                return asInterface.invoke(null, binder);
            }
        } catch (Throwable ignored) {
        }
        return null;
    }

    private static int queryActiveModemCount(Object itel) {
        if (itel == null) return 0;
        String[] methodNames = {"getActiveModemCount", "getNumOfActiveModems", "getDefaultPhoneCount", "getPhoneCount"};
        for (String name : methodNames) {
            try {
                Method m = findMethod(itel.getClass(), name);
                if (m != null) {
                    Object v = m.invoke(itel);
                    if (v instanceof Integer && (Integer) v > 0) {
                        return (Integer) v;
                    }
                }
            } catch (Throwable ignored) {}
        }
        return 0;
    }

    private static int querySimStateForSlot(Object itel, int slotIndex) {
        if (itel == null) return TelephonyManager.SIM_STATE_UNKNOWN;
        String[] methodNames = {"getSimStateForSlotIndex", "getSimState"};
        for (String name : methodNames) {
            try {
                Method m = findMethod(itel.getClass(), name, int.class);
                if (m != null) {
                    Object v = m.invoke(itel, slotIndex);
                    if (v instanceof Integer) {
                        return (Integer) v;
                    }
                }
            } catch (Throwable ignored) {}
        }
        return TelephonyManager.SIM_STATE_UNKNOWN;
    }

    @SuppressWarnings("unchecked")
    private static List<SubscriptionInfo> queryActiveSubscriptions(Object isub, String callingPkg) {
        if (isub == null) return Collections.emptyList();
        try {
            Method m = findMethod(isub.getClass(), "getActiveSubscriptionInfoList",
                String.class, String.class, boolean.class);
            if (m != null) {
                Object res = m.invoke(isub, callingPkg, null, true);
                if (res instanceof List) return (List<SubscriptionInfo>) res;
            }
        } catch (Throwable ignored) {}
        try {
            Method m = findMethod(isub.getClass(), "getActiveSubscriptionInfoList",
                String.class, String.class);
            if (m != null) {
                Object res = m.invoke(isub, callingPkg, null);
                if (res instanceof List) return (List<SubscriptionInfo>) res;
            }
        } catch (Throwable ignored) {}
        try {
            Method m = findMethod(isub.getClass(), "getActiveSubscriptionInfoList", String.class);
            if (m != null) {
                Object res = m.invoke(isub, callingPkg);
                if (res instanceof List) return (List<SubscriptionInfo>) res;
            }
        } catch (Throwable ignored) {}
        return Collections.emptyList();
    }

    private static int querySubIdForSlot(Object isub, int slotIndex, String callingPkg) {
        if (isub == null || slotIndex < 0) return -1;
        try {
            Method m = findMethod(isub.getClass(), "getActiveSubscriptionInfoForSimSlotIndex",
                int.class, String.class, String.class);
            if (m != null) {
                Object res = m.invoke(isub, slotIndex, callingPkg, null);
                if (res instanceof SubscriptionInfo) {
                    int id = ((SubscriptionInfo) res).getSubscriptionId();
                    if (id > 0) return id;
                }
            }
        } catch (Throwable ignored) {}
        try {
            Method m = findMethod(isub.getClass(), "getSubId", int.class);
            if (m != null) {
                Object res = m.invoke(isub, slotIndex);
                if (res instanceof int[] && ((int[]) res).length > 0 && ((int[]) res)[0] > 0) {
                    return ((int[]) res)[0];
                }
                if (res instanceof Integer && (Integer) res > 0) {
                    return (Integer) res;
                }
            }
        } catch (Throwable ignored) {}
        return -1;
    }

    @SuppressWarnings("unchecked")
    private static List<UiccCardInfo> queryUiccCardsInfo(Object itel, String callingPkg) {
        if (itel == null) return Collections.emptyList();
        try {
            Method m = findMethod(itel.getClass(), "getUiccCardsInfo", String.class);
            if (m != null) {
                Object res = m.invoke(itel, callingPkg);
                if (res instanceof List) return (List<UiccCardInfo>) res;
            }
        } catch (Throwable ignored) {}
        try {
            Method m = findMethod(itel.getClass(), "getUiccCardsInfo", String.class, String.class);
            if (m != null) {
                Object res = m.invoke(itel, callingPkg, null);
                if (res instanceof List) return (List<UiccCardInfo>) res;
            }
        } catch (Throwable ignored) {}
        return Collections.emptyList();
    }

    private static Object[] queryUiccSlotsInfo(Object itel) {
        if (itel == null) return null;
        try {
            Method m = findMethod(itel.getClass(), "getUiccSlotsInfo");
            if (m != null) {
                Object res = m.invoke(itel);
                if (res instanceof Object[]) return (Object[]) res;
            }
        } catch (Throwable ignored) {}
        return null;
    }

    private static int readUiccCardSlotIndex(UiccCardInfo card) {
        if (Build.VERSION.SDK_INT < 29 || card == null) return -1;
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
            try {
                int idx = card.getPhysicalSlotIndex();
                if (idx >= 0) return idx;
            } catch (Throwable ignored) {}
        }
        try {
            @SuppressWarnings("deprecation")
            int legacy = card.getSlotIndex();
            return legacy;
        } catch (Throwable ignored) {
            return -1;
        }
    }

    private static int readUiccSlotInfoLogicalIndex(Object slotObj, int fallbackPhysicalIndex) {
        try {
            Method getPorts = findMethod(slotObj.getClass(), "getPorts");
            if (getPorts != null) {
                Object portsObj = getPorts.invoke(slotObj);
                if (portsObj instanceof Collection) {
                    int fallback = -1;
                    for (Object p : (Collection<?>) portsObj) {
                        if (p == null) continue;
                        int logIdx = readIntProperty(p, "getLogicalSlotIndex", -1);
                        boolean active = readBoolProperty(p, "isActive", false);
                        if (logIdx >= 0 && active) return logIdx;
                        if (logIdx >= 0 && fallback < 0) fallback = logIdx;
                    }
                    if (fallback >= 0) return fallback;
                }
            }
        } catch (Throwable ignored) {}
        int legacy = readIntProperty(slotObj, "getLogicalSlotIndex", -1);
        return legacy >= 0 ? legacy : fallbackPhysicalIndex;
    }

    private static int readIntProperty(Object target, String methodName, int fallback) {
        try {
            Method m = findMethod(target.getClass(), methodName);
            if (m != null) {
                Object res = m.invoke(target);
                if (res instanceof Integer) return (Integer) res;
            }
        } catch (Throwable ignored) {}
        return fallback;
    }

    private static boolean readBoolProperty(Object target, String methodName, boolean fallback) {
        try {
            Method m = findMethod(target.getClass(), methodName);
            if (m != null) {
                Object res = m.invoke(target);
                if (res instanceof Boolean) return (Boolean) res;
            }
        } catch (Throwable ignored) {}
        return fallback;
    }

    private static String readStringProperty(Object target, String methodName) {
        try {
            Method m = findMethod(target.getClass(), methodName);
            if (m != null) {
                Object res = m.invoke(target);
                if (res != null) return res.toString().trim();
            }
        } catch (Throwable ignored) {}
        return "";
    }

    static Method findMethod(Class<?> cls, String name, Class<?>... params) {
        if (cls == null || name == null) return null;
        try {
            Method m = cls.getMethod(name, params);
            m.setAccessible(true);
            return m;
        } catch (NoSuchMethodException ignored) {}
        for (Class<?> cur = cls; cur != null; cur = cur.getSuperclass()) {
            try {
                Method m = cur.getDeclaredMethod(name, params);
                m.setAccessible(true);
                return m;
            } catch (NoSuchMethodException ignored) {}
        }
        return null;
    }

    private static JSONObject fail(String errorCode, int status, String swHex, String reason) {
        JSONObject obj = new JSONObject();
        try {
            obj.put("ok", false);
            if (status > 0) obj.put("status", status);
            if (swHex != null && !swHex.isEmpty()) obj.put("sw_hex", swHex);
            obj.put("error_code", errorCode == null || errorCode.isEmpty() ? "root_esim_error" : errorCode);
            if (reason != null && !reason.isEmpty()) obj.put("error", reason);
        } catch (JSONException ignored) {}
        return obj;
    }

    static String normalizeHex(String raw) {
        if (raw == null) return "";
        return raw.trim().replaceAll("\\s+", "").toUpperCase(Locale.ROOT);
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

    static byte[] fromHex(String hex) {
        if (hex == null || hex.isEmpty() || (hex.length() & 1) != 0) return new byte[0];
        byte[] out = new byte[hex.length() / 2];
        for (int i = 0; i < out.length; i++) {
            int hi = Character.digit(hex.charAt(i * 2), 16);
            int lo = Character.digit(hex.charAt(i * 2 + 1), 16);
            if (hi < 0 || lo < 0) return new byte[0];
            out[i] = (byte) ((hi << 4) | lo);
        }
        return out;
    }

    static String bytesToHex(byte[] bytes) {
        if (bytes == null || bytes.length == 0) return "";
        char[] chars = "0123456789ABCDEF".toCharArray();
        char[] out = new char[bytes.length * 2];
        for (int i = 0; i < bytes.length; i++) {
            int v = bytes[i] & 0xFF;
            out[i * 2] = chars[v >>> 4];
            out[i * 2 + 1] = chars[v & 0x0F];
        }
        return new String(out);
    }

    private static String replaceTrailingSw9000(String hex) {
        if (hex == null || hex.length() < 4) return "9000";
        return hex.substring(0, hex.length() - 4) + "9000";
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
