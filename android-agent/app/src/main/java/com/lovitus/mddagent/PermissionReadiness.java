package com.lovitus.mddagent;

import android.Manifest;
import android.annotation.SuppressLint;
import android.app.Activity;
import android.app.AppOpsManager;
import android.app.NotificationManager;
import android.content.ActivityNotFoundException;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ApplicationInfo;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.os.PowerManager;
import android.os.Process;
import android.provider.Settings;

import java.lang.reflect.Method;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Locale;
import java.util.function.Function;

/**
 * Checks and requests Android runtime notification permission, AOSP battery-optimization
 * exemption, and Chinese-ROM background keepalive permissions (Xiaomi MIUI/HyperOS Auto-Start
 * {@code OP_AUTO_START = 10008}, {@code RUN_ANY_IN_BACKGROUND}, MIUI PowerKeeper unrestricted
 * battery policy, plus ColorOS/OriginOS/EMUI fallbacks).
 */
public final class PermissionReadiness {
    public static final String VENDOR_MIUI = "miui";
    public static final String VENDOR_COLOROS = "coloros";
    public static final String VENDOR_ORIGINOS = "originos";
    public static final String VENDOR_HUAWEI = "huawei";
    public static final String VENDOR_GENERIC = "generic";

    public static final int MODE_UNKNOWN = -1;
    public static final int MODE_ALLOWED = 0;
    public static final int OP_MIUI_AUTOSTART = 10008;
    public static final String OPSTR_RUN_ANY_IN_BACKGROUND = "android:run_any_in_background";
    public static final String ACTION_MIUI_PERM_EDITOR = "miui.intent.action.APP_PERM_EDITOR";

    public static final String COMPANION_PKG_RELEASE = "com.lovitus.mddagent.phonelink";
    public static final String COMPANION_PKG_QA = "com.lovitus.mddagent.phonelink.qa";

    private static volatile boolean forceRealDeviceModeForTest = false;

    public enum AutoStartState {
        ALLOWED,
        DENIED,
        UNKNOWN
    }

    /** Injectable OS probe for deterministic JVM unit tests. */
    public interface RomProbe {
        String manufacturer();
        String brand();
        String systemProperty(String key);
        boolean hasNotificationPermission();
        boolean isIgnoringBatteryOptimizations();
        int checkRunAnyInBackgroundOp();
        int checkNumericOpForSelf(int opCode);
        int checkNumericOpForPackage(int opCode, String packageName);
        String installedCompanionPackage();
    }

    /** Immutable snapshot of app + ROM + optional companion background keepalive readiness. */
    public static final class KeepAliveReadiness {
        public final String vendor;
        public final boolean notificationsOk;
        public final boolean aospBatteryExempt;
        public final boolean runAnyInBackgroundAllowed;
        public final AutoStartState autoStartState;
        public final boolean miuiBatteryPolicyConfirmed;
        public final boolean miuiPowerkeeperOpened;
        public final boolean companionInstalled;
        public final String companionPackage;
        public final AutoStartState companionAutoStartState;
        public final boolean companionBgRestricted;

        public KeepAliveReadiness(String vendor,
                                  boolean notificationsOk,
                                  boolean aospBatteryExempt,
                                  boolean runAnyInBackgroundAllowed,
                                  AutoStartState autoStartState,
                                  boolean miuiBatteryPolicyConfirmed,
                                  boolean miuiPowerkeeperOpened,
                                  boolean companionInstalled,
                                  String companionPackage,
                                  AutoStartState companionAutoStartState,
                                  boolean companionBgRestricted) {
            this.vendor = (vendor == null || vendor.trim().isEmpty())
                ? VENDOR_GENERIC : vendor.trim().toLowerCase(Locale.ROOT);
            this.notificationsOk = notificationsOk;
            this.aospBatteryExempt = aospBatteryExempt;
            this.runAnyInBackgroundAllowed = runAnyInBackgroundAllowed;
            this.autoStartState = autoStartState == null ? AutoStartState.UNKNOWN : autoStartState;
            this.miuiBatteryPolicyConfirmed = miuiBatteryPolicyConfirmed;
            this.miuiPowerkeeperOpened = miuiPowerkeeperOpened;
            this.companionInstalled = companionInstalled;
            this.companionPackage = companionPackage == null ? "" : companionPackage.trim();
            this.companionAutoStartState = companionAutoStartState == null
                ? AutoStartState.UNKNOWN : companionAutoStartState;
            this.companionBgRestricted = companionBgRestricted;
        }

        public boolean isMiui() {
            return VENDOR_MIUI.equals(vendor);
        }

        public boolean isChineseVendorRom() {
            return !VENDOR_GENERIC.equals(vendor);
        }

        public boolean isAutoStartMissing() {
            return isMiui() && autoStartState == AutoStartState.DENIED;
        }

        public boolean isMiuiBatteryPolicyPending() {
            return isMiui() && (!aospBatteryExempt || !runAnyInBackgroundAllowed || !miuiBatteryPolicyConfirmed);
        }

        public boolean isBatteryPolicyReady() {
            return aospBatteryExempt && runAnyInBackgroundAllowed && (!isMiui() || miuiBatteryPolicyConfirmed);
        }

        public boolean isCompanionKeepAliveMissing() {
            return companionInstalled && (companionAutoStartState == AutoStartState.DENIED || companionBgRestricted);
        }

        public boolean isFullyReady() {
            return notificationsOk
                && isBatteryPolicyReady()
                && !isAutoStartMissing()
                && !isCompanionKeepAliveMissing();
        }

        public String structureKey() {
            return vendor + "|" + notificationsOk + "|" + aospBatteryExempt + "|"
                + runAnyInBackgroundAllowed + "|" + autoStartState.name() + "|"
                + miuiBatteryPolicyConfirmed + "|" + miuiPowerkeeperOpened + "|"
                + companionInstalled + "|" + companionAutoStartState.name() + "|"
                + companionBgRestricted;
        }
    }

    /** Pure, JVM-testable descriptor for a ROM settings launch intent. */
    public static final class SettingsIntentSpec {
        public final String action;
        public final String packageName;
        public final String className;
        public final String extraKey1;
        public final String extraVal1;
        public final String extraKey2;
        public final String extraVal2;
        public final String dataUri;

        public SettingsIntentSpec(String action, String packageName, String className,
                                  String extraKey1, String extraVal1,
                                  String extraKey2, String extraVal2,
                                  String dataUri) {
            this.action = action == null ? "" : action;
            this.packageName = packageName == null ? "" : packageName;
            this.className = className == null ? "" : className;
            this.extraKey1 = extraKey1 == null ? "" : extraKey1;
            this.extraVal1 = extraVal1 == null ? "" : extraVal1;
            this.extraKey2 = extraKey2 == null ? "" : extraKey2;
            this.extraVal2 = extraVal2 == null ? "" : extraVal2;
            this.dataUri = dataUri == null ? "" : dataUri;
        }

        public Intent toIntent() {
            Intent intent = action.isEmpty() ? new Intent() : new Intent(action);
            if (!packageName.isEmpty() && !className.isEmpty()) {
                intent.setComponent(new ComponentName(packageName, className));
            } else if (!packageName.isEmpty()) {
                intent.setPackage(packageName);
            }
            if (!extraKey1.isEmpty()) intent.putExtra(extraKey1, extraVal1);
            if (!extraKey2.isEmpty()) intent.putExtra(extraKey2, extraVal2);
            if (!dataUri.isEmpty()) intent.setData(Uri.parse(dataUri));
            return intent;
        }
    }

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

    public static String detectVendor(String manufacturer, String brand, Function<String, String> propLookup) {
        String mfg = manufacturer == null ? "" : manufacturer.trim().toLowerCase(Locale.ROOT);
        String br = brand == null ? "" : brand.trim().toLowerCase(Locale.ROOT);
        if (!safeProp(propLookup, "ro.miui.ui.version.name").isEmpty()
                || !safeProp(propLookup, "ro.miui.ui.version.code").isEmpty()
                || !safeProp(propLookup, "ro.mi.os.version.name").isEmpty()
                || containsAny(mfg, "xiaomi", "redmi", "poco")
                || containsAny(br, "xiaomi", "redmi", "poco")) {
            return VENDOR_MIUI;
        }
        if (!safeProp(propLookup, "ro.build.version.oplusrom").isEmpty()
                || !safeProp(propLookup, "ro.build.version.opporom").isEmpty()
                || containsAny(mfg, "oppo", "oneplus", "realme")
                || containsAny(br, "oppo", "oneplus", "realme")) {
            return VENDOR_COLOROS;
        }
        if (!safeProp(propLookup, "ro.vivo.os.version").isEmpty()
                || !safeProp(propLookup, "ro.iqoo.os.version").isEmpty()
                || containsAny(mfg, "vivo", "iqoo")
                || containsAny(br, "vivo", "iqoo")) {
            return VENDOR_ORIGINOS;
        }
        if (!safeProp(propLookup, "ro.build.version.emui").isEmpty()
                || !safeProp(propLookup, "hw_sc.build.platform.version").isEmpty()
                || containsAny(mfg, "huawei", "honor")
                || containsAny(br, "huawei", "honor")) {
            return VENDOR_HUAWEI;
        }
        return VENDOR_GENERIC;
    }

    public static KeepAliveReadiness inspect(Context context,
                                             KeepAliveStateStore.Snapshot stateSnap,
                                             long latestPowerKillerTsMs,
                                             String companionMissingSummary) {
        return inspectWithProbe(
            new AndroidRomProbe(context),
            stateSnap == null ? KeepAliveStateStore.Snapshot.empty() : stateSnap,
            latestPowerKillerTsMs,
            companionMissingSummary
        );
    }

    static KeepAliveReadiness inspectWithProbe(RomProbe probe,
                                               KeepAliveStateStore.Snapshot stateSnap,
                                               long latestPowerKillerTsMs,
                                               String companionMissingSummary) {
        if (probe == null) {
            return new KeepAliveReadiness(VENDOR_GENERIC, false, false, true,
                AutoStartState.UNKNOWN, true, false, false, "", AutoStartState.UNKNOWN, false);
        }
        KeepAliveStateStore.Snapshot st = stateSnap == null ? KeepAliveStateStore.Snapshot.empty() : stateSnap;
        String vendor = detectVendor(probe.manufacturer(), probe.brand(), probe::systemProperty);
        boolean notifOk = probe.hasNotificationPermission();
        boolean aospBatOk = probe.isIgnoringBatteryOptimizations();
        int bgMode = probe.checkRunAnyInBackgroundOp();
        boolean bgAllowed = (bgMode == MODE_ALLOWED || bgMode == MODE_UNKNOWN);

        AutoStartState selfAuto = AutoStartState.UNKNOWN;
        if (VENDOR_MIUI.equals(vendor)) {
            int mode = probe.checkNumericOpForSelf(OP_MIUI_AUTOSTART);
            selfAuto = toAutoStartState(mode);
        }

        boolean miuiPolicyConfirmed = !VENDOR_MIUI.equals(vendor)
            || (st.miuiBatteryPolicyConfirmedMs > 0L && st.miuiBatteryPolicyConfirmedMs >= latestPowerKillerTsMs);
        boolean miuiPowerkeeperOpened = st.miuiPowerkeeperOpenedMs > 0L
            && st.miuiPowerkeeperOpenedMs >= latestPowerKillerTsMs;

        String compPkg = probe.installedCompanionPackage();
        boolean compInstalled = compPkg != null && !compPkg.trim().isEmpty();
        AutoStartState compAuto = AutoStartState.UNKNOWN;
        boolean compBgRestricted = false;
        if (compInstalled) {
            String summaryLower = companionMissingSummary == null
                ? "" : companionMissingSummary.toLowerCase(Locale.ROOT);
            if (VENDOR_MIUI.equals(vendor)) {
                int cMode = probe.checkNumericOpForPackage(OP_MIUI_AUTOSTART, compPkg);
                compAuto = toAutoStartState(cMode);
                if (compAuto == AutoStartState.UNKNOWN) {
                    if (summaryLower.contains("autostart")) {
                        compAuto = AutoStartState.DENIED;
                    } else if (companionMissingSummary != null) {
                        compAuto = AutoStartState.ALLOWED;
                    }
                }
            }
            if (summaryLower.contains("background execution") || summaryLower.contains("unrestricted battery")) {
                compBgRestricted = true;
            }
        }

        return new KeepAliveReadiness(
            vendor,
            notifOk,
            aospBatOk,
            bgAllowed,
            selfAuto,
            miuiPolicyConfirmed,
            miuiPowerkeeperOpened,
            compInstalled,
            compPkg,
            compAuto,
            compBgRestricted
        );
    }

    private static AutoStartState toAutoStartState(int mode) {
        if (mode == MODE_ALLOWED) return AutoStartState.ALLOWED;
        if (mode == MODE_UNKNOWN) return AutoStartState.UNKNOWN;
        return AutoStartState.DENIED;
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

    /** Builds ordered fallback Intent specs for vendor Auto-Start / Background startup management. */
    public static List<SettingsIntentSpec> buildAutoStartIntentSpecs(String vendor, String targetPackage) {
        String v = vendor == null ? VENDOR_GENERIC : vendor.trim().toLowerCase(Locale.ROOT);
        String pkg = targetPackage == null ? "" : targetPackage.trim();
        List<SettingsIntentSpec> out = new ArrayList<>(5);
        if (VENDOR_MIUI.equals(v)) {
            out.add(new SettingsIntentSpec(
                "",
                "com.miui.securitycenter",
                "com.miui.permcenter.autostart.AutoStartManagementActivity",
                "", "", "", "", ""));
            out.add(new SettingsIntentSpec(
                ACTION_MIUI_PERM_EDITOR,
                "com.miui.securitycenter",
                "com.miui.permcenter.permissions.PermissionsEditorActivity",
                "extra_pkgname", pkg, "", "", ""));
            out.add(new SettingsIntentSpec(
                ACTION_MIUI_PERM_EDITOR,
                "", "",
                "extra_pkgname", pkg, "", "", ""));
        } else if (VENDOR_COLOROS.equals(v)) {
            out.add(new SettingsIntentSpec(
                "",
                "com.coloros.safecenter",
                "com.coloros.safecenter.permission.startup.StartupAppListActivity",
                "packageName", pkg, "", "", ""));
            out.add(new SettingsIntentSpec(
                "",
                "com.oplus.safecenter",
                "com.oplus.safecenter.permission.startup.StartupAppListActivity",
                "packageName", pkg, "", "", ""));
            out.add(new SettingsIntentSpec(
                "",
                "com.coloros.safecenter",
                "com.coloros.safecenter.permission.PermissionManagerActivity",
                "packageName", pkg, "", "", ""));
        } else if (VENDOR_ORIGINOS.equals(v)) {
            out.add(new SettingsIntentSpec(
                "",
                "com.vivo.permissionmanager",
                "com.vivo.permissionmanager.activity.BgStartUpManagerActivity",
                "packagename", pkg, "", "", ""));
            out.add(new SettingsIntentSpec(
                "",
                "com.iqoo.secure",
                "com.iqoo.secure.ui.phoneoptimize.BgStartUpManagerActivity",
                "packagename", pkg, "", "", ""));
        } else if (VENDOR_HUAWEI.equals(v)) {
            out.add(new SettingsIntentSpec(
                "",
                "com.huawei.systemmanager",
                "com.huawei.systemmanager.startupmgr.ui.StartupNormalAppListActivity",
                "", "", "", "", ""));
        }
        out.add(new SettingsIntentSpec(
            Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
            "", "", "", "", "", "",
            "package:" + pkg));
        return Collections.unmodifiableList(out);
    }

    /**
     * Builds ordered fallback Intent specs for vendor Battery Policy ("省电策略：无限制").
     * On MIUI/HyperOS, targets {@code com.miui.powerkeeper/.ui.HiddenAppsConfigActivity}
     * with {@code package_name} and {@code package_label}.
     */
    public static List<SettingsIntentSpec> buildVendorBatteryPolicyIntentSpecs(String vendor,
                                                                               String targetPackage,
                                                                               String targetLabel) {
        String v = vendor == null ? VENDOR_GENERIC : vendor.trim().toLowerCase(Locale.ROOT);
        String pkg = targetPackage == null ? "" : targetPackage.trim();
        String lbl = (targetLabel == null || targetLabel.trim().isEmpty()) ? pkg : targetLabel.trim();
        List<SettingsIntentSpec> out = new ArrayList<>(4);
        if (VENDOR_MIUI.equals(v)) {
            out.add(new SettingsIntentSpec(
                "",
                "com.miui.powerkeeper",
                "com.miui.powerkeeper.ui.HiddenAppsConfigActivity",
                "package_name", pkg,
                "package_label", lbl,
                ""));
        }
        out.add(new SettingsIntentSpec(
            Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS,
            "", "", "", "", "", "", ""));
        out.add(new SettingsIntentSpec(
            Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
            "", "", "", "", "", "",
            "package:" + pkg));
        return Collections.unmodifiableList(out);
    }

    public static boolean openAutoStartSettings(Context context, String vendor, String targetPackage) {
        if (context == null) return false;
        String pkg = (targetPackage == null || targetPackage.trim().isEmpty())
            ? context.getPackageName() : targetPackage.trim();
        return launchFirstResolvable(context, buildAutoStartIntentSpecs(vendor, pkg));
    }

    public static boolean openVendorBatteryPolicySettings(Context context,
                                                          String vendor,
                                                          String targetPackage,
                                                          String targetLabel) {
        if (context == null) return false;
        String pkg = (targetPackage == null || targetPackage.trim().isEmpty())
            ? context.getPackageName() : targetPackage.trim();
        String lbl = targetLabel;
        if (lbl == null || lbl.trim().isEmpty()) {
            lbl = resolveAppLabel(context, pkg);
        }
        if (!VENDOR_MIUI.equalsIgnoreCase(vendor) && pkg.equals(context.getPackageName())
                && !isIgnoringBatteryOptimizations(context)) {
            openBatteryExemptionOrSettings(context, true);
            return true;
        }
        return launchFirstResolvable(context, buildVendorBatteryPolicyIntentSpecs(vendor, pkg, lbl));
    }

    private static boolean launchFirstResolvable(Context context, List<SettingsIntentSpec> specs) {
        if (context == null || specs == null || specs.isEmpty()) return false;
        PackageManager pm = context.getPackageManager();
        boolean nonActivity = !(context instanceof Activity);
        for (int i = 0; i < specs.size(); i++) {
            Intent intent = specs.get(i).toIntent();
            boolean isUniversalFallback = (i == specs.size() - 1);
            if (nonActivity) intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            if (!isUniversalFallback && pm != null) {
                try {
                    if (pm.resolveActivity(intent, 0) == null) continue;
                } catch (Throwable ignored) {
                }
            }
            try {
                context.startActivity(intent);
                return true;
            } catch (ActivityNotFoundException | SecurityException ignored) {
            } catch (RuntimeException ignored) {
            }
        }
        return false;
    }

    static String resolveAppLabel(Context context, String pkg) {
        if (context == null || pkg == null || pkg.isEmpty()) return "";
        try {
            PackageManager pm = context.getPackageManager();
            ApplicationInfo ai = pm.getApplicationInfo(pkg, 0);
            CharSequence cs = pm.getApplicationLabel(ai);
            return cs == null ? pkg : cs.toString();
        } catch (Throwable ignored) {
            return pkg;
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

    private static String safeProp(Function<String, String> propLookup, String key) {
        if (propLookup == null || key == null) return "";
        try {
            String val = propLookup.apply(key);
            return val == null ? "" : val.trim();
        } catch (Throwable ignored) {
            return "";
        }
    }

    private static boolean containsAny(String haystack, String... needles) {
        if (haystack == null || haystack.isEmpty()) return false;
        for (String n : needles) {
            if (haystack.contains(n)) return true;
        }
        return false;
    }

    private static final class AndroidRomProbe implements RomProbe {
        private final Context context;

        AndroidRomProbe(Context context) {
            Context app = null;
            if (context != null) {
                try { app = context.getApplicationContext(); } catch (Throwable ignored) {}
                if (app == null) app = context;
            }
            this.context = app;
        }

        @Override public String manufacturer() { return Build.MANUFACTURER == null ? "" : Build.MANUFACTURER; }
        @Override public String brand() { return Build.BRAND == null ? "" : Build.BRAND; }

        @Override
        public String systemProperty(String key) {
            try {
                Class<?> sp = Class.forName("android.os.SystemProperties");
                Method get = sp.getMethod("get", String.class, String.class);
                Object val = get.invoke(null, key, "");
                return val == null ? "" : val.toString().trim();
            } catch (Throwable ignored) {
                return "";
            }
        }

        @Override
        public boolean hasNotificationPermission() {
            return PermissionReadiness.hasNotificationPermission(context);
        }

        @Override
        public boolean isIgnoringBatteryOptimizations() {
            return PermissionReadiness.isIgnoringBatteryOptimizations(context);
        }

        @Override
        public int checkRunAnyInBackgroundOp() {
            if (context == null) return MODE_UNKNOWN;
            try {
                AppOpsManager aom = context.getSystemService(AppOpsManager.class);
                if (aom == null) return MODE_UNKNOWN;
                String pkg = context.getPackageName();
                int uid = Process.myUid();
                if (Build.VERSION.SDK_INT >= 29) {
                    return aom.unsafeCheckOpNoThrow(OPSTR_RUN_ANY_IN_BACKGROUND, uid, pkg);
                }
                @SuppressWarnings("deprecation")
                int mode = aom.checkOpNoThrow(OPSTR_RUN_ANY_IN_BACKGROUND, uid, pkg);
                return mode;
            } catch (Throwable ignored) {
                return MODE_UNKNOWN;
            }
        }

        @Override
        public int checkNumericOpForSelf(int opCode) {
            if (context == null || opCode < 0) return MODE_UNKNOWN;
            return invokeNumericCheckOp(context, opCode, Process.myUid(), context.getPackageName());
        }

        @Override
        public int checkNumericOpForPackage(int opCode, String packageName) {
            if (context == null || opCode < 0 || packageName == null || packageName.isEmpty()) return MODE_UNKNOWN;
            try {
                PackageManager pm = context.getPackageManager();
                if (pm == null) return MODE_UNKNOWN;
                ApplicationInfo ai = pm.getApplicationInfo(packageName, 0);
                return invokeNumericCheckOp(context, opCode, ai.uid, packageName);
            } catch (Throwable ignored) {
                return MODE_UNKNOWN;
            }
        }

        @Override
        public String installedCompanionPackage() {
            if (context == null) return "";
            PackageManager pm = context.getPackageManager();
            if (pm == null) return "";
            for (String candidate : new String[]{COMPANION_PKG_RELEASE, COMPANION_PKG_QA}) {
                try {
                    pm.getPackageInfo(candidate, 0);
                    return candidate;
                } catch (Throwable ignored) {
                }
            }
            return "";
        }

        private static int invokeNumericCheckOp(Context context, int opCode, int uid, String pkg) {
            try {
                AppOpsManager aom = context.getSystemService(AppOpsManager.class);
                if (aom == null) return MODE_UNKNOWN;
                Method m;
                try {
                    m = AppOpsManager.class.getMethod("checkOpNoThrow", int.class, int.class, String.class);
                } catch (NoSuchMethodException ignored) {
                    m = AppOpsManager.class.getDeclaredMethod("checkOpNoThrow", int.class, int.class, String.class);
                }
                m.setAccessible(true);
                Object res = m.invoke(aom, opCode, uid, pkg);
                if (res instanceof Integer) {
                    return (Integer) res;
                }
            } catch (Throwable ignored) {
            }
            return MODE_UNKNOWN;
        }
    }
}
