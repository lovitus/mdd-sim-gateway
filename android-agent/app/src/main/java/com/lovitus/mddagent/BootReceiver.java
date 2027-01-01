package com.lovitus.mddagent;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.hardware.usb.UsbDevice;
import android.hardware.usb.UsbManager;
import android.os.UserManager;

import com.lovitus.mddagent.local.LocalVowifiController;

import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.nio.charset.StandardCharsets;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.function.BooleanSupplier;

/**
 * Restores persisted gateway availability or local VoWiFi keepalive after device reboot
 * or app update once credential-encrypted storage is unlocked.
 */
public final class BootReceiver extends BroadcastReceiver {
    private static final String LOCAL_VOWIFI_SESSION_FILE = "local-vowifi-session-v1.json";
    static final int LOCAL_USB_RECHECK_RETRIES = 2;
    static final long LOCAL_USB_RECHECK_DELAY_MS = 1_000L;
    private static final ExecutorService BOOT_EXECUTOR = Executors.newSingleThreadExecutor(r -> {
        Thread t = new Thread(r, "mdd-boot-restore");
        t.setDaemon(true);
        return t;
    });

    interface SleepFn {
        void sleep(long millis) throws InterruptedException;
    }

    @Override
    public void onReceive(Context context, Intent intent) {
        if (context == null || intent == null) return;
        String action = intent.getAction();
        if (!Intent.ACTION_BOOT_COMPLETED.equals(action)
                && !Intent.ACTION_LOCKED_BOOT_COMPLETED.equals(action)
                && !Intent.ACTION_MY_PACKAGE_REPLACED.equals(action)) {
            return;
        }
        enqueuePersistedRestore(context, goAsync());
    }

    static void enqueuePersistedRestore(Context context, PendingResult pending) {
        if (context == null) {
            if (pending != null) pending.finish();
            return;
        }
        Context appCtx = context.getApplicationContext();
        if (appCtx == null) appCtx = context;
        if (!isUserUnlocked(appCtx)) {
            if (pending != null) pending.finish();
            return;
        }

        final Context targetCtx = appCtx;
        try {
            BOOT_EXECUTOR.execute(() -> {
                try {
                    String serviceAction = resolvePersistedRestoreAction(targetCtx);
                    if (serviceAction != null) {
                        try {
                            targetCtx.startForegroundService(
                                new Intent(targetCtx, AgentService.class).setAction(serviceAction));
                        } catch (RuntimeException ignored) {
                            // Defensive guard for ForegroundServiceStartNotAllowedException / SecurityException.
                        }
                    }
                } finally {
                    if (pending != null) pending.finish();
                }
            });
        } catch (RuntimeException rejected) {
            if (pending != null) pending.finish();
        }
    }

    static String resolvePersistedRestoreAction(Context targetCtx) {
        if (targetCtx == null || !isUserUnlocked(targetCtx)) return null;
        JSONObject savedConfig = null;
        try {
            savedConfig = new ConfigStore(targetCtx).load();
        } catch (RuntimeException ignored) {
            // Unreadable or absent encrypted config must not block local-mode restore check.
        }
        boolean localDesired = readLocalDesiredRegistered(
            new File(targetCtx.getNoBackupFilesDir(), LOCAL_VOWIFI_SESSION_FILE));
        return resolveBootActionWithRetry(
            true,
            savedConfig,
            localDesired,
            () -> isUserUnlocked(targetCtx) && hasPermittedAttachedCcid(targetCtx),
            Thread::sleep
        );
    }

    static String resolveBootActionWithRetry(boolean userUnlocked,
                                             JSONObject savedConfig,
                                             boolean localDesiredRegistered,
                                             BooleanSupplier hasPermittedCcidSupplier,
                                             SleepFn sleeper) {
        if (!userUnlocked) return null;
        String gatewayAction = decideBootAction(true, savedConfig, false, false);
        if (gatewayAction != null) return gatewayAction;
        if (!localDesiredRegistered || hasPermittedCcidSupplier == null) return null;

        for (int attempt = 0; attempt <= LOCAL_USB_RECHECK_RETRIES; attempt++) {
            if (hasPermittedCcidSupplier.getAsBoolean()) {
                return decideBootAction(true, savedConfig, true, true);
            }
            if (attempt < LOCAL_USB_RECHECK_RETRIES) {
                try {
                    if (sleeper != null) sleeper.sleep(LOCAL_USB_RECHECK_DELAY_MS);
                } catch (InterruptedException interrupted) {
                    Thread.currentThread().interrupt();
                    return null;
                }
            }
        }
        return null;
    }

    static String decideBootAction(boolean userUnlocked, JSONObject savedConfig,
                                   boolean localDesiredRegistered, boolean hasPermittedCcid) {
        if (!userUnlocked) return null;
        if (savedConfig != null
                && savedConfig.optBoolean("available", false)
                && !savedConfig.optString("token").trim().isEmpty()) {
            return AgentService.RESTORE;
        }
        if (localDesiredRegistered && hasPermittedCcid) {
            return AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE;
        }
        return null;
    }

    static boolean readLocalDesiredRegistered(File sessionFile) {
        if (sessionFile == null || !sessionFile.isFile()) return false;
        long len = sessionFile.length();
        if (len <= 0L || len > LocalVowifiController.MAX_SESSION_FILE_BYTES) return false;
        try (FileInputStream in = new FileInputStream(sessionFile);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[2048];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > LocalVowifiController.MAX_SESSION_FILE_BYTES) return false;
                out.write(buf, 0, n);
            }
            JSONObject obj = new JSONObject(new String(out.toByteArray(), StandardCharsets.UTF_8));
            return Boolean.TRUE.equals(obj.opt("desired_registered"));
        } catch (Exception ignored) {
            return false;
        }
    }

    private static boolean isUserUnlocked(Context context) {
        try {
            UserManager um = context.getSystemService(UserManager.class);
            return um == null || um.isUserUnlocked();
        } catch (RuntimeException ignored) {
            return false;
        }
    }

    private static boolean hasPermittedAttachedCcid(Context context) {
        try {
            UsbManager usb = context.getSystemService(UsbManager.class);
            if (usb == null) return false;
            for (UsbDevice dev : usb.getDeviceList().values()) {
                if (ReaderUsbAccess.isCcidDevice(dev) && usb.hasPermission(dev)) {
                    return true;
                }
            }
            return false;
        } catch (RuntimeException ignored) {
            return false;
        }
    }
}
