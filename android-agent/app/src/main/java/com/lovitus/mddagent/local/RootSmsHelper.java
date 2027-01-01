package com.lovitus.mddagent.local;

import android.app.PendingIntent;
import android.os.IBinder;
import android.os.Looper;
import android.os.Process;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.io.PrintStream;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;

/**
 * Standalone {@code app_process} CLI helper launched via {@code su 1001} ({@code radio} /
 * {@code com.android.phone}) from {@code :app} for opt-in runtime Root SMS dispatch
 * bypassing OEM third-party SMS confirmation dialogs WITHOUT modifying {@code ROLE_SMS}.
 *
 * <p>Mirrors {@link RootEsimHelper}:
 * <ul>
 *   <li>Reads newline-delimited JSON commands from {@code stdin}.</li>
 *   <li>Writes framed single-line JSON responses prefixed with {@link #RESPONSE_PREFIX}.</li>
 *   <li>Supports read-only {@code ping} (checks {@code ISms} binder &amp; method resolution without
 *       sending any SMS) and single-shot {@code send_sms} (zero automatic retry).</li>
 * </ul>
 */
public final class RootSmsHelper {
    public static final String RESPONSE_PREFIX = "MDD_ROOT_SMS:";
    public static final int UID_ROOT = 0;
    public static final int UID_RADIO = 1001;

    /** Result of a single {@code ISms} reflection dispatch attempt. */
    static final class SendResult {
        final boolean accepted;
        final boolean possiblyDispatched;
        final int partsTotal;
        final int partsSubmitted;
        final String deliveryState;
        final String errorCode;
        final String reason;
        final String resolvedMethod;

        SendResult(boolean accepted, boolean possiblyDispatched, int partsTotal, int partsSubmitted,
                   String deliveryState, String errorCode, String reason, String resolvedMethod) {
            this.accepted = accepted;
            this.possiblyDispatched = possiblyDispatched;
            this.partsTotal = Math.max(0, partsTotal);
            this.partsSubmitted = Math.max(0, partsSubmitted);
            this.deliveryState = deliveryState == null ? "" : deliveryState;
            this.errorCode = errorCode == null ? "" : errorCode;
            this.reason = reason == null ? "" : reason;
            this.resolvedMethod = resolvedMethod == null ? "" : resolvedMethod;
        }
    }

    /** Injectable ISms backend (Binder reflection in production; fake in JVM unit tests). */
    interface SmsOps {
        int myUid();
        String callingPackage();
        boolean isServiceAvailable();
        List<String> resolvedMethods();
        SendResult sendSms(int subId, String recipient, List<String> parts);
    }

    private RootSmsHelper() {}

    public static String chooseCallingPackage(int uid) {
        return "com.android.phone";
    }

    public static String formatResponseLine(JSONObject response) {
        String raw = response == null ? "{}" : response.toString();
        raw = raw.replace('\n', ' ').replace('\r', ' ');
        return RESPONSE_PREFIX + raw;
    }

    public static JSONObject parseResponseLine(String line) {
        if (line == null || !line.startsWith(RESPONSE_PREFIX)) return null;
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
        System.setOut(System.err);
        prepareLooperSafely();
        enableHiddenApiExemptionsSafely();

        int uid = UID_ROOT;
        try {
            uid = Process.myUid();
        } catch (Throwable ignored) {}
        String callingPkg = chooseCallingPackage(uid);
        SmsOps ops = new BinderSmsOps(uid, callingPkg);
        try (BufferedReader reader = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8))) {
            runLoop(reader, protocolOut, ops);
        } catch (Throwable err) {
            try {
                protocolOut.println(formatResponseLine(fail("helper_fatal", false, rootMessage(err))));
                protocolOut.flush();
            } catch (Throwable ignored) {}
        }
    }

    static void runLoop(BufferedReader reader, PrintStream out, SmsOps ops) throws Exception {
        String line;
        while ((line = reader.readLine()) != null) {
            String trimmed = line.trim();
            if (trimmed.isEmpty()) continue;
            JSONObject resp;
            try {
                JSONObject req = new JSONObject(trimmed);
                resp = handleRequest(req, ops);
            } catch (Throwable ex) {
                resp = fail("invalid_request", false, rootMessage(ex));
            }
            out.println(formatResponseLine(resp));
            out.flush();
        }
    }

    static JSONObject handleRequest(JSONObject req, SmsOps ops) {
        if (req == null) return fail("invalid_request", false, "Missing JSON request");
        String op = req.optString("op").trim();
        if ("ping".equals(op)) {
            boolean avail = ops.isServiceAvailable();
            List<String> methods = ops.resolvedMethods();
            JSONObject out = new JSONObject();
            try {
                out.put("ok", avail && !methods.isEmpty());
                out.put("service_available", avail);
                out.put("uid", ops.myUid());
                out.put("calling_package", ops.callingPackage());
                JSONArray mArr = new JSONArray();
                for (String m : methods) mArr.put(m);
                out.put("methods", mArr);
                if (!avail) {
                    out.put("error_code", "isms_service_unavailable");
                    out.put("reason", "ISms binder service not found");
                } else if (methods.isEmpty()) {
                    out.put("error_code", "isms_signature_unsupported");
                    out.put("reason", "No compatible ISms send*ForSubscriber method found");
                }
            } catch (JSONException ignored) {}
            return out;
        }
        if ("send_sms".equals(op)) {
            int subId = req.optInt("sub_id", -1);
            String recipient = req.optString("recipient").trim();
            List<String> parts = new ArrayList<>();
            JSONArray partsArr = req.optJSONArray("parts");
            if (partsArr != null) {
                for (int i = 0; i < partsArr.length(); i++) {
                    String p = partsArr.optString(i, "");
                    if (!p.isEmpty()) parts.add(p);
                }
            } else {
                String body = req.optString("body", "");
                if (!body.isEmpty()) parts.add(body);
            }
            if (subId <= 0 || recipient.isEmpty() || parts.isEmpty()) {
                return fail("invalid_sms_request", false, "sub_id, recipient, and non-empty parts are required");
            }
            SendResult r = ops.sendSms(subId, recipient, parts);
            JSONObject out = new JSONObject();
            try {
                out.put("ok", r.accepted);
                out.put("accepted", r.accepted);
                out.put("possibly_dispatched", r.possiblyDispatched);
                out.put("parts_total", r.partsTotal);
                out.put("parts_submitted", r.partsSubmitted);
                out.put("delivery_state", r.deliveryState);
                out.put("uid", ops.myUid());
                if (!r.resolvedMethod.isEmpty()) out.put("method", r.resolvedMethod);
                if (!r.errorCode.isEmpty()) out.put("error_code", r.errorCode);
                if (!r.reason.isEmpty()) out.put("reason", r.reason);
            } catch (JSONException ignored) {}
            return out;
        }
        return fail("unsupported_op", false, "Unsupported op: " + op);
    }

    private static JSONObject fail(String code, boolean possiblyDispatched, String reason) {
        JSONObject out = new JSONObject();
        try {
            out.put("ok", false);
            out.put("accepted", false);
            out.put("possibly_dispatched", possiblyDispatched);
            out.put("delivery_state", possiblyDispatched ? "uncertain" : "failed");
            out.put("error_code", code == null ? "helper_error" : code);
            if (reason != null && !reason.isEmpty()) out.put("reason", reason);
        } catch (JSONException ignored) {}
        return out;
    }

    private static void prepareLooperSafely() {
        try {
            if (Looper.myLooper() == null) {
                Looper.prepareMainLooper();
            }
        } catch (Throwable ignored) {}
    }

    private static void enableHiddenApiExemptionsSafely() {
        try {
            Class<?> vmRuntimeCls = Class.forName("dalvik.system.VMRuntime");
            Method getRuntime = vmRuntimeCls.getDeclaredMethod("getRuntime");
            Object runtime = getRuntime.invoke(null);
            Method setExemptions = vmRuntimeCls.getDeclaredMethod("setHiddenApiExemptions", String[].class);
            setExemptions.invoke(runtime, (Object) new String[]{"L"});
        } catch (Throwable ignored) {}
    }

    private static String rootMessage(Throwable t) {
        Throwable cur = t;
        while (cur instanceof InvocationTargetException && cur.getCause() != null) {
            cur = cur.getCause();
        }
        if (cur == null) return "unknown_error";
        String msg = cur.getMessage();
        return (msg == null || msg.trim().isEmpty()) ? cur.getClass().getSimpleName() : msg.trim();
    }

    /**
     * Pure reflection argument-builder matching Android 10–15 {@code ISms.sendTextForSubscriber}
     * and {@code sendMultipartTextForSubscriber} signatures cleanly across AOSP &amp; OEM builds.
     */
    static Object[] matchSinglePartArgs(Method m, int subId, String callingPkg, String recipient, String text) {
        if (m == null || !"sendTextForSubscriber".equals(m.getName())) return null;
        Class<?>[] p = m.getParameterTypes();
        if (p.length < 7 || p[0] != int.class || p[1] != String.class) return null;
        // Variant A (API 31-35): (int subId, String callingPkg, String attributionTag, String destAddr, String scAddr, String text, PendingIntent sent, PendingIntent delivery, boolean persist, long messageId)
        if (p.length == 10 && p[2] == String.class && p[3] == String.class && p[4] == String.class
                && p[5] == String.class && p[6] == PendingIntent.class && p[7] == PendingIntent.class
                && p[8] == boolean.class && p[9] == long.class) {
            return new Object[]{subId, callingPkg, null, recipient, null, text, null, null, Boolean.FALSE, 0L};
        }
        // Variant B (API 30): (int subId, String callingPkg, String attributionTag, String destAddr, String scAddr, String text, PendingIntent sent, PendingIntent delivery, boolean persist)
        if (p.length == 9 && p[2] == String.class && p[3] == String.class && p[4] == String.class
                && p[5] == String.class && p[6] == PendingIntent.class && p[7] == PendingIntent.class
                && p[8] == boolean.class) {
            return new Object[]{subId, callingPkg, null, recipient, null, text, null, null, Boolean.FALSE};
        }
        // Variant C (API 29): (int subId, String callingPkg, String destAddr, String scAddr, String text, PendingIntent sent, PendingIntent delivery, boolean persist)
        if (p.length == 8 && p[2] == String.class && p[3] == String.class && p[4] == String.class
                && p[5] == PendingIntent.class && p[6] == PendingIntent.class && p[7] == boolean.class) {
            return new Object[]{subId, callingPkg, recipient, null, text, null, null, Boolean.FALSE};
        }
        // Variant D (API 28-): (int subId, String callingPkg, String destAddr, String scAddr, String text, PendingIntent sent, PendingIntent delivery)
        if (p.length == 7 && p[2] == String.class && p[3] == String.class && p[4] == String.class
                && p[5] == PendingIntent.class && p[6] == PendingIntent.class) {
            return new Object[]{subId, callingPkg, recipient, null, text, null, null};
        }
        return null;
    }

    static Object[] matchMultipartArgs(Method m, int subId, String callingPkg, String recipient, List<String> parts) {
        if (m == null || !"sendMultipartTextForSubscriber".equals(m.getName())) return null;
        Class<?>[] p = m.getParameterTypes();
        if (p.length < 7 || p[0] != int.class || p[1] != String.class) return null;
        // Variant A (API 31-35): (int subId, String callingPkg, String attributionTag, String destAddr, String scAddr, List<String> parts, List<PendingIntent> sent, List<PendingIntent> delivery, boolean persist, long messageId)
        if (p.length == 10 && p[2] == String.class && p[3] == String.class && p[4] == String.class
                && List.class.isAssignableFrom(p[5]) && List.class.isAssignableFrom(p[6]) && List.class.isAssignableFrom(p[7])
                && p[8] == boolean.class && p[9] == long.class) {
            return new Object[]{subId, callingPkg, null, recipient, null, parts, null, null, Boolean.FALSE, 0L};
        }
        // Variant B (API 30): (int subId, String callingPkg, String attributionTag, String destAddr, String scAddr, List<String> parts, List<PendingIntent> sent, List<PendingIntent> delivery, boolean persist)
        if (p.length == 9 && p[2] == String.class && p[3] == String.class && p[4] == String.class
                && List.class.isAssignableFrom(p[5]) && List.class.isAssignableFrom(p[6]) && List.class.isAssignableFrom(p[7])
                && p[8] == boolean.class) {
            return new Object[]{subId, callingPkg, null, recipient, null, parts, null, null, Boolean.FALSE};
        }
        // Variant C (API 29): (int subId, String callingPkg, String destAddr, String scAddr, List<String> parts, List<PendingIntent> sent, List<PendingIntent> delivery, boolean persist)
        if (p.length == 8 && p[2] == String.class && p[3] == String.class
                && List.class.isAssignableFrom(p[4]) && List.class.isAssignableFrom(p[5]) && List.class.isAssignableFrom(p[6])
                && p[7] == boolean.class) {
            return new Object[]{subId, callingPkg, recipient, null, parts, null, null, Boolean.FALSE};
        }
        // Variant D (API 28-): (int subId, String callingPkg, String destAddr, String scAddr, List<String> parts, List<PendingIntent> sent, List<PendingIntent> delivery)
        if (p.length == 7 && p[2] == String.class && p[3] == String.class
                && List.class.isAssignableFrom(p[4]) && List.class.isAssignableFrom(p[5]) && List.class.isAssignableFrom(p[6])) {
            return new Object[]{subId, callingPkg, recipient, null, parts, null, null};
        }
        return null;
    }

    private static final class BinderSmsOps implements SmsOps {
        private final int uid;
        private final String callingPkg;
        private Object ismsProxy;

        BinderSmsOps(int uid, String callingPkg) {
            this.uid = uid;
            this.callingPkg = callingPkg;
            this.ismsProxy = resolveIsmsProxy();
        }

        private static Object resolveIsmsProxy() {
            try {
                Class<?> smCls = Class.forName("android.os.ServiceManager");
                Method getService = smCls.getMethod("getService", String.class);
                IBinder binder = (IBinder) getService.invoke(null, "isms");
                if (binder == null) return null;
                Class<?> stubCls = Class.forName("com.android.internal.telephony.ISms$Stub");
                Method asInterface = stubCls.getMethod("asInterface", IBinder.class);
                return asInterface.invoke(null, binder);
            } catch (Throwable ignored) {
                return null;
            }
        }

        private synchronized Object ensureProxy() {
            if (ismsProxy == null) {
                ismsProxy = resolveIsmsProxy();
            }
            return ismsProxy;
        }

        @Override public int myUid() { return uid; }
        @Override public String callingPackage() { return callingPkg; }

        @Override public boolean isServiceAvailable() {
            return ensureProxy() != null;
        }

        @Override public List<String> resolvedMethods() {
            Object proxy = ensureProxy();
            if (proxy == null) return Collections.emptyList();
            List<String> out = new ArrayList<>();
            for (Method m : proxy.getClass().getMethods()) {
                if (matchSinglePartArgs(m, 1, callingPkg, "0", "x") != null
                        || matchMultipartArgs(m, 1, callingPkg, "0", Arrays.asList("x", "y")) != null) {
                    out.add(m.getName() + "(" + m.getParameterTypes().length + ")");
                }
            }
            return out;
        }

        @Override public SendResult sendSms(int subId, String recipient, List<String> parts) {
            Object proxy = ensureProxy();
            if (proxy == null) {
                return new SendResult(false, false, parts.size(), 0,
                    "failed", "isms_service_unavailable", "ISms binder service unavailable", "");
            }
            Method target = null;
            Object[] invokeArgs = null;
            boolean singlePart = parts.size() == 1;
            Method[] methods = proxy.getClass().getMethods();
            if (singlePart) {
                for (Method m : methods) {
                    Object[] cand = matchSinglePartArgs(m, subId, callingPkg, recipient, parts.get(0));
                    if (cand != null) {
                        target = m;
                        invokeArgs = cand;
                        break;
                    }
                }
            }
            if (target == null) {
                for (Method m : methods) {
                    Object[] cand = matchMultipartArgs(m, subId, callingPkg, recipient, parts);
                    if (cand != null) {
                        target = m;
                        invokeArgs = cand;
                        break;
                    }
                }
            }
            if (target == null || invokeArgs == null) {
                return new SendResult(false, false, parts.size(), 0,
                    "failed", "isms_signature_unsupported",
                    "No compatible ISms send*ForSubscriber method matched on this Android build", "");
            }
            String methodSig = target.getName() + "(" + target.getParameterTypes().length + ")";
            try {
                target.invoke(proxy, invokeArgs);
                return new SendResult(true, false, parts.size(), parts.size(),
                    "submitted", "", "", methodSig);
            } catch (InvocationTargetException ite) {
                Throwable cause = ite.getCause() == null ? ite : ite.getCause();
                if (cause instanceof SecurityException) {
                    return new SendResult(false, false, parts.size(), 0,
                        "failed", "root_isms_security_denied", rootMessage(cause), methodSig);
                }
                if (cause instanceof IllegalArgumentException) {
                    return new SendResult(false, false, parts.size(), 0,
                        "failed", "root_isms_invalid_args", rootMessage(cause), methodSig);
                }
                return new SendResult(false, true, parts.size(), 0,
                    "uncertain", "root_isms_dispatch_uncertain", rootMessage(cause), methodSig);
            } catch (Throwable err) {
                return new SendResult(false, true, parts.size(), 0,
                    "uncertain", "root_isms_dispatch_uncertain", rootMessage(err), methodSig);
            }
        }
    }
}
