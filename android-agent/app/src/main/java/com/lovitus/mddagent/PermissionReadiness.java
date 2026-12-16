package com.lovitus.mddagent;

import android.Manifest;
import android.annotation.SuppressLint;
import android.app.Activity;
import android.app.NotificationManager;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.os.PowerManager;
import android.provider.Settings;

/**
 * Checks and requests Android runtime notification permission and background
 * battery-optimization exemption required for reliable VoWiFi tunnel keepalive,
 * incoming/missed call alerts, and SMS notifications.
 */
public final class PermissionReadiness {
    private static volatile boolean forceRealDeviceModeForTest = false;

    private PermissionReadiness() {}

    public static void setForceRealDeviceModeForTest(boolean force) {
        forceRealDeviceModeForTest = force;
    }

    /**
     * Detects when running inside an AndroidJUnitRunner instrumentation process
     * so automatic system permission/battery Activities do not steal focus from
     * deterministic UI journey and screenshot tests.
     */
    public static boolean isInstrumentationTestProcess() {
        if (forceRealDeviceModeForTest) return false;
        try {
            Class<?> reg = Class.forName("androidx.test.platform.app.InstrumentationRegistry");
            Object inst = reg.getMethod("getInstrumentation").invoke(null);
            return inst != null;
        } catch (Throwable ignored) {
            return false;
        }
    }

    public static boolean hasNotificationPermission(Context context) {
        if (context == null) return false;
        if (Build.VERSION.SDK_INT >= 33) {
            if (context.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS)
                    != PackageManager.PERMISSION_GRANTED) {
                return false;
            }
        }
        try {
            NotificationManager nm = context.getSystemService(NotificationManager.class);
            return nm == null || nm.areNotificationsEnabled();
        } catch (RuntimeException ignored) {
            return true;
        }
    }

    public static boolean isIgnoringBatteryOptimizations(Context context) {
        if (context == null) return true;
        try {
            PowerManager pm = context.getSystemService(PowerManager.class);
            return pm == null || pm.isIgnoringBatteryOptimizations(context.getPackageName());
        } catch (RuntimeException ignored) {
            return true;
        }
    }

    @SuppressLint("BatteryLife")
    public static Intent buildBatteryExemptionIntent(Context context, boolean directRequestWhenMissing) {
        String pkg = context.getPackageName();
        if (directRequestWhenMissing && !isIgnoringBatteryOptimizations(context)) {
            return new Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:" + pkg));
        }
        return new Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS);
    }

    @SuppressLint("BatteryLife")
    public static void openBatteryExemptionOrSettings(Context context, boolean directRequestWhenMissing) {
        if (context == null) return;
        String pkg = context.getPackageName();
        boolean nonActivity = !(context instanceof Activity);
        if (directRequestWhenMissing && !isIgnoringBatteryOptimizations(context)) {
            try {
                Intent direct = new Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:" + pkg));
                if (nonActivity) direct.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
                context.startActivity(direct);
                return;
            } catch (Exception ignored) {
            }
        }
        try {
            Intent list = new Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS);
            if (nonActivity) list.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            context.startActivity(list);
        } catch (Exception ignored) {
            Intent appDetails = new Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:" + pkg));
            if (nonActivity) appDetails.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            context.startActivity(appDetails);
        }
    }

    public static void openAppNotificationSettings(Context context) {
        if (context == null) return;
        String pkg = context.getPackageName();
        boolean nonActivity = !(context instanceof Activity);
        try {
            Intent i = new Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                .putExtra(Settings.EXTRA_APP_PACKAGE, pkg);
            if (nonActivity) i.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            context.startActivity(i);
        } catch (Exception ignored) {
            Intent appDetails = new Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:" + pkg));
            if (nonActivity) appDetails.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            context.startActivity(appDetails);
        }
    }
}
