/*
 * Adapted from shellus/phonelink (commit 985c20a9, host/app/src/main/java/app/phonelink/host/HostInstrumentation.java)
 * Copyright (c) 2026 shellus — Licensed under the MIT License (retained in THIRD_PARTY_LICENSES.md).
 */
package com.lovitus.mddagent.phonelink;

import android.Manifest;
import android.app.Instrumentation;
import android.app.UiAutomation;
import android.content.Context;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.Process;
import android.util.Log;

/**
 * Zygote-owned {@code :privileged} instrumentation entrypoint activated via ADB shell.
 *
 * <p>Fixes upstream {@code HostInstrumentation.java:25}: probes SMS/telephony privileges and
 * {@code CAPTURE_AUDIO_OUTPUT} <b>independently</b> so Milestone 5A SMS works cleanly
 * ({@code sms_ready=true, voice_ready=false, blocking_reason="capture_audio_output_unavailable"})
 * even on OEM ROMs where voice capture permission is absent!
 */
public final class HostInstrumentation extends Instrumentation {
    private static final String TAG = "MddPhoneLinkPriv";
    private static volatile boolean hiddenApiExempted = false;

    @Override
    public void onCreate(Bundle arguments) {
        start();
    }

    static boolean ensureHiddenApiExemptions() {
        if (Build.VERSION.SDK_INT >= 28) {
            try {
                boolean ok = org.lsposed.hiddenapibypass.HiddenApiBypass.addHiddenApiExemptions("L");
                hiddenApiExempted = ok;
                if (!ok) {
                    Log.w(TAG, "HiddenApiBypass.addHiddenApiExemptions(\"L\") returned false");
                }
                return ok;
            } catch (Throwable err) {
                hiddenApiExempted = false;
                Log.w(TAG, "HiddenApiBypass.addHiddenApiExemptions(\"L\") failed", err);
                return false;
            }
        }
        return true;
    }

    static boolean isHiddenApiExempted() {
        return hiddenApiExempted || Build.VERSION.SDK_INT < 28;
    }

    private static void grantDeclaredTelephonyPermissions(UiAutomation uiAutomation, String pkg) {
        if (uiAutomation == null || pkg == null || pkg.isEmpty() || Build.VERSION.SDK_INT < 28) {
            return;
        }
        String[] perms = new String[]{
            Manifest.permission.SEND_SMS,
            Manifest.permission.RECEIVE_SMS,
            Manifest.permission.READ_SMS,
            Manifest.permission.READ_PHONE_STATE,
            Manifest.permission.READ_CALL_LOG
        };
        for (String perm : perms) {
            try {
                uiAutomation.grantRuntimePermission(pkg, perm);
            } catch (Throwable err) {
                Log.w(TAG, "grantRuntimePermission(" + perm + ") skipped", err);
            }
        }
        // On Android 10-14 / LineageOS / Privacy Guard, restricted SMS/telephony permissions can
        // stay blocked by UID-level AppOps ("Uid mode: READ_SMS: ignore") even when runtime
        // permissions report granted=true, causing content://sms queries to return empty cursors
        // and SMS_RECEIVED broadcasts to be silently dropped. Allow both UID and package AppOps
        // via the already-active ADB shell UiAutomation channel.
        String[] ops = new String[]{"READ_SMS", "RECEIVE_SMS", "SEND_SMS", "READ_PHONE_STATE", "READ_CALL_LOG"};
        for (String op : ops) {
            runShellCommandQuietly(uiAutomation, "cmd appops set --uid " + pkg + " " + op + " allow");
            runShellCommandQuietly(uiAutomation, "cmd appops set " + pkg + " " + op + " allow");
        }
    }

    private static String runShellCommandQuietly(UiAutomation uiAutomation, String cmd) {
        if (uiAutomation == null || cmd == null || cmd.isEmpty()) return "";
        try (android.os.ParcelFileDescriptor pfd = uiAutomation.executeShellCommand(cmd);
             java.io.InputStream is = pfd == null ? null : new android.os.ParcelFileDescriptor.AutoCloseInputStream(pfd);
             java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream()) {
            if (is == null) return "";
            byte[] buf = new byte[1024];
            int n;
            int total = 0;
            while ((n = is.read(buf)) > 0 && total < 65536) {
                out.write(buf, 0, n);
                total += n;
            }
            return out.toString("UTF-8");
        } catch (Throwable err) {
            Log.w(TAG, "shell(" + cmd + ") skipped", err);
            return "";
        }
    }

    /**
     * Parses {@code cmd appops get <pkg>} output and returns any critical telephony/SMS ops that are
     * blocked ({@code ignore} or {@code deny}) at either UID-mode or package-mode level.
     * Note: UID-level {@code ignore}/{@code deny} overrides package-level {@code allow} on Android!
     */
    static java.util.List<String> parseBlockedSmsAppOps(String dump) {
        java.util.List<String> blocked = new java.util.ArrayList<>();
        if (dump == null || dump.isEmpty()) return blocked;
        String[] critical = new String[]{"READ_SMS", "RECEIVE_SMS", "SEND_SMS"};
        String[] lines = dump.split("\\r?\\n");
        for (String op : critical) {
            boolean isBlocked = false;
            for (String rawLine : lines) {
                String line = rawLine.trim();
                if (line.isEmpty()) continue;
                if (line.startsWith("Uid mode:")) {
                    line = line.substring("Uid mode:".length()).trim();
                }
                if (line.startsWith(op + ":")) {
                    String rest = line.substring(op.length() + 1).trim();
                    int semi = rest.indexOf(';');
                    String mode = (semi >= 0 ? rest.substring(0, semi) : rest).trim().toLowerCase(java.util.Locale.ROOT);
                    if ("ignore".equals(mode) || "deny".equals(mode) || "errored".equals(mode)) {
                        isBlocked = true;
                    }
                }
            }
            if (isBlocked) {
                blocked.add(op);
            }
        }
        return blocked;
    }

    /**
     * Fallback explicit shell-delegated permissions if {@code com.android.shell} package inspection
     * is unavailable. Intentionally excludes {@code RECEIVE_SMS} and {@code READ_CALL_LOG} so those
     * always evaluate against this companion package's own granted manifest permissions on Android
     * 10-11 (where {@code com.android.shell} does not hold either permission).
     */
    private static final String[] FALLBACK_SHELL_ADOPTED_PERMISSIONS = new String[]{
        Manifest.permission.CALL_PHONE,
        Manifest.permission.READ_PHONE_STATE,
        Manifest.permission.READ_SMS,
        Manifest.permission.SEND_SMS,
        Manifest.permission.RECORD_AUDIO,
        "android.permission.READ_PRIVILEGED_PHONE_STATE",
        "android.permission.READ_PRECISE_PHONE_STATE",
        "android.permission.MODIFY_PHONE_STATE",
        "android.permission.CALL_PRIVILEGED",
        "android.permission.ANSWER_PHONE_CALLS",
        "android.permission.CAPTURE_AUDIO_OUTPUT",
        "android.permission.MODIFY_AUDIO_ROUTING",
        "android.permission.MODIFY_AUDIO_SETTINGS",
        "android.permission.CONTROL_INCALL_EXPERIENCE",
        "android.permission.MANAGE_AUDIO_POLICY",
        "android.permission.CALL_AUDIO_INTERCEPTION",
        "android.permission.REGISTER_CALL_PROVIDER",
        "android.permission.MANAGE_OWN_CALLS",
        "android.permission.READ_CARRIER_APP_INFO",
        "android.permission.USE_ICC_AUTH_WITH_DEVICE_IDENTIFIER",
        "android.permission.SECURE_ELEMENT_PRIVILEGED_OPERATION",
        "android.permission.INTERACT_ACROSS_USERS",
        "android.permission.INTERACT_ACROSS_USERS_FULL",
        "android.permission.GET_APP_OPS_STATS",
        "android.permission.MANAGE_APP_OPS_MODES",
        "android.permission.UPDATE_APP_OPS_STATS",
        "android.permission.WRITE_SECURE_SETTINGS",
        "android.permission.BROADCAST_STICKY",
        "android.permission.DUMP"
    };

    /**
     * Filters {@code com.android.shell}'s declared permissions down to those actually granted to
     * shell while explicitly excluding {@code RECEIVE_SMS} and {@code READ_CALL_LOG}.
     *
     * <p>Why: Android 10-11's {@code com.android.shell} lacks {@code RECEIVE_SMS} and
     * {@code READ_CALL_LOG}. Calling no-arg {@link UiAutomation#adoptShellPermissionIdentity()}
     * delegates EVERY permission check to shell, causing {@code PermissionManagerService} to deny
     * {@code RECEIVE_SMS}/{@code READ_CALL_LOG} and {@code PermissionPolicyService} to force their
     * UID AppOps back to {@code ignore}. Passing an explicit permission subset lets Android's
     * {@code ShellDelegate} delegate only shell-held privileged permissions while keeping
     * {@code RECEIVE_SMS} and {@code READ_CALL_LOG} evaluated against companion's own grants.
     */
    static String[] filterShellAdoptablePermissions(String[] requestedPermissions, int[] requestedFlags) {
        if (requestedPermissions == null || requestedPermissions.length == 0) {
            return new String[0];
        }
        java.util.LinkedHashSet<String> out = new java.util.LinkedHashSet<>();
        for (int i = 0; i < requestedPermissions.length; i++) {
            String perm = requestedPermissions[i];
            if (perm == null || perm.isEmpty()) continue;
            if (Manifest.permission.RECEIVE_SMS.equals(perm)
                || Manifest.permission.READ_CALL_LOG.equals(perm)) {
                continue;
            }
            if (requestedFlags != null && i < requestedFlags.length
                && (requestedFlags[i] & PackageInfo.REQUESTED_PERMISSION_GRANTED) == 0) {
                continue;
            }
            out.add(perm);
        }
        return out.toArray(new String[0]);
    }

    private static String[] resolveShellAdoptablePermissions(Context context) {
        if (context != null) {
            try {
                PackageInfo shellInfo = context.getPackageManager()
                    .getPackageInfo("com.android.shell", PackageManager.GET_PERMISSIONS);
                if (shellInfo != null) {
                    String[] filtered = filterShellAdoptablePermissions(
                        shellInfo.requestedPermissions, shellInfo.requestedPermissionsFlags);
                    if (filtered.length > 0) {
                        return filtered;
                    }
                }
            } catch (Throwable err) {
                Log.w(TAG, "Unable to inspect com.android.shell permissions; using explicit fallback list", err);
            }
        }
        return FALLBACK_SHELL_ADOPTED_PERMISSIONS.clone();
    }

    @Override
    public void onStart() {
        try {
            boolean hiddenApiOk = ensureHiddenApiExemptions();
            UiAutomation uiAutomation = Build.VERSION.SDK_INT >= 31
                ? getUiAutomation(UiAutomation.FLAG_DONT_USE_ACCESSIBILITY)
                : getUiAutomation(UiAutomation.FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES);

            // Grant runtime permissions and clear UID/package AppOps BEFORE adopting shell
            // permission identity. On Android 10-11, com.android.shell does not hold RECEIVE_SMS
            // or READ_CALL_LOG; granting while shell identity is active causes
            // PermissionPolicyService to flip both UID AppOps back to ignore.
            Context target = getTargetContext();
            grantDeclaredTelephonyPermissions(uiAutomation, target.getPackageName());

            String[] shellPerms = resolveShellAdoptablePermissions(target);
            uiAutomation.adoptShellPermissionIdentity(shellPerms);

            String appOpsAfterGrant = runShellCommandQuietly(uiAutomation, "cmd appops get " + target.getPackageName());
            java.util.List<String> blockedSmsOps = parseBlockedSmsAppOps(appOpsAfterGrant);
            if (!blockedSmsOps.isEmpty()) {
                Log.w(TAG, "SMS AppOps still blocked after grant: " + blockedSmsOps);
            }
            CompanionStateMachine.PrivilegeProbe rawProbe = probePrivileges(target);
            boolean smsReady = rawProbe.smsPrivilegeReady && blockedSmsOps.isEmpty();
            // On API 29-30, per-subscription voice/PhoneAccountHandle reflection requires HiddenApiBypass;
            // fail closed on telephony voice privilege if exemption failed while keeping public SMS working.
            boolean telephonyReady = rawProbe.telephonyPrivilegeReady
                && (Build.VERSION.SDK_INT >= 31 || hiddenApiOk);
            CompanionStateMachine.PrivilegeProbe probe = new CompanionStateMachine.PrivilegeProbe(
                smsReady, telephonyReady, rawProbe.captureAudioOutputReady);
            if (!probe.smsPrivilegeReady && !probe.telephonyPrivilegeReady) {
                throw new SecurityException("Neither SMS nor telephony shell privilege available");
            }

            PrivilegedBridge bridge = new PrivilegedBridge(target, Process.myUid(), uiAutomation, probe);
            Uri providerUri = Uri.parse("content://" + target.getPackageName() + ".bridge");
            while (!Thread.currentThread().isInterrupted()) {
                try {
                    Bundle extras = new Bundle();
                    extras.putBinder("bridge", bridge);
                    extras.putInt("version", BuildConfig.VERSION_CODE);
                    extras.putBoolean("sms_privilege_ready", probe.smsPrivilegeReady);
                    extras.putBoolean("telephony_privilege_ready", probe.telephonyPrivilegeReady);
                    extras.putBoolean("capture_audio_output_ready", probe.captureAudioOutputReady);
                    Bundle result = target.getContentResolver().call(providerUri, "attach", null, extras);
                    if (result == null || !result.getBoolean("accepted")) {
                        throw new IllegalStateException("Companion APK version mismatch");
                    }
                } catch (Exception error) {
                    bridge.onClientDisconnected("handoff_failed");
                    Log.e(TAG, "Binder handoff failed", error);
                }
                Thread.sleep(3_000L);
            }
        } catch (Throwable error) {
            Log.e(TAG, "Privilege process terminated", error);
            Bundle result = new Bundle();
            result.putString("error", error.toString());
            finish(1, result);
        }
    }

    /**
     * Independent privilege probe (never throws when CAPTURE_AUDIO_OUTPUT is absent!).
     */
    public static CompanionStateMachine.PrivilegeProbe probePrivileges(Context ctx) {
        if (ctx == null) {
            return new CompanionStateMachine.PrivilegeProbe(false, false, false);
        }
        boolean sendSms = ctx.checkSelfPermission("android.permission.SEND_SMS") == PackageManager.PERMISSION_GRANTED;
        boolean readSms = ctx.checkSelfPermission("android.permission.READ_SMS") == PackageManager.PERMISSION_GRANTED;
        boolean readPhone = ctx.checkSelfPermission("android.permission.READ_PHONE_STATE") == PackageManager.PERMISSION_GRANTED
            || ctx.checkSelfPermission("android.permission.READ_PRIVILEGED_PHONE_STATE") == PackageManager.PERMISSION_GRANTED;
        boolean callPhone = ctx.checkSelfPermission("android.permission.CALL_PHONE") == PackageManager.PERMISSION_GRANTED;
        boolean captureAudio = ctx.checkSelfPermission("android.permission.CAPTURE_AUDIO_OUTPUT") == PackageManager.PERMISSION_GRANTED;
        return new CompanionStateMachine.PrivilegeProbe(sendSms && readSms && readPhone, readPhone && callPhone, captureAudio);
    }
}
