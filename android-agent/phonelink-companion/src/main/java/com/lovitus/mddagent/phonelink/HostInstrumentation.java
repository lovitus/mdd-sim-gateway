/*
 * Adapted from shellus/phonelink (commit 985c20a9, host/app/src/main/java/app/phonelink/host/HostInstrumentation.java)
 * Copyright (c) 2026 shellus — Licensed under the MIT License (retained in THIRD_PARTY_LICENSES.md).
 */
package com.lovitus.mddagent.phonelink;

import android.app.Instrumentation;
import android.app.UiAutomation;
import android.content.Context;
import android.content.pm.PackageManager;
import android.net.Uri;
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

    @Override
    public void onCreate(Bundle arguments) {
        start();
    }

    @Override
    public void onStart() {
        try {
            if (!org.lsposed.hiddenapibypass.HiddenApiBypass.addHiddenApiExemptions(
                    "Landroid/app/", "Landroid/os/", "Landroid/content/",
                    "Landroid/telephony/", "Landroid/telecom/", "Lcom/android/internal/")) {
                throw new IllegalStateException("Hidden API exemption unavailable");
            }
            UiAutomation uiAutomation = getUiAutomation(UiAutomation.FLAG_DONT_USE_ACCESSIBILITY);
            uiAutomation.adoptShellPermissionIdentity();

            Context target = getTargetContext();
            CompanionStateMachine.PrivilegeProbe probe = probePrivileges(target);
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
