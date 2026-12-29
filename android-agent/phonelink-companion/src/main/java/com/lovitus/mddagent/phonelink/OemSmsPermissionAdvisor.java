package com.lovitus.mddagent.phonelink;

import android.app.AppOpsManager;
import android.content.ActivityNotFoundException;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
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
import java.util.function.Supplier;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Pure, testable Android vendor ROM (MIUI / HyperOS / ColorOS / OriginOS) SMS security prompt
 * detector and settings deep-link advisor for {@code :phonelink-companion}.
 *
 * <p>Does NOT alter {@code sms_ready} on non-blocking ROMs; exposes explicit user-facing setup
 * guidance ({@code oem_vendor}, {@code oem_sms_setup_needed}, {@code oem_sms_missing_summary})
 * when vendor AppOps (such as MIUI {@code OP_SERVICE_SMS = 10039}, {@code OP_AUTOSTART = 10008},
 * {@code RUN_ANY_IN_BACKGROUND}) or battery restrictions can block unattended background/dual-SIM
 * SMS with a system confirmation dialog.
 */
public final class OemSmsPermissionAdvisor {
    public static final String VENDOR_MIUI = "miui";
    public static final String VENDOR_COLOROS = "coloros";
    public static final String VENDOR_ORIGINOS = "originos";
    public static final String VENDOR_GENERIC = "generic";

    public static final int MODE_UNKNOWN = -1;
    public static final int MODE_ALLOWED = 0;
    public static final int MODE_IGNORED = 1;
    public static final int MODE_ERRORED = 2;
    public static final int MODE_DEFAULT = 3;
    public static final int MODE_FOREGROUND = 4;
    public static final int MODE_MIUI_ASK = 5;

    public static final int OP_MIUI_AUTOSTART = 10008;
    public static final int OP_MIUI_SMS = 10017;
    public static final int OP_MIUI_BACKGROUND_POPUP = 10021;
    public static final int OP_MIUI_SERVICE_SMS = 10039;

    public static final String OPSTR_SEND_SMS = "android:send_sms";
    public static final String OPSTR_RUN_ANY_IN_BACKGROUND = "android:run_any_in_background";

    public static final String ACTION_MIUI_PERM_EDITOR = "miui.intent.action.APP_PERM_EDITOR";

    /** Injectable OS probe interface for deterministic JVM unit tests. */
    public interface Probe {
        String manufacturer();
        String brand();
        String systemProperty(String key);
        int checkOpStrNoThrow(String opStr);
        int checkNumericOpNoThrow(int opCode);
        boolean isIgnoringBatteryOptimizations();
        default boolean isSendSmsRuntimeGranted() { return true; }
    }

    /** Immutable OEM SMS permission inspection snapshot. */
    public static final class Advice {
        public final String oemVendor;
        public final boolean oemSmsSetupNeeded;
        public final String oemSmsMissingSummary;

        public Advice(String oemVendor, boolean oemSmsSetupNeeded, String oemSmsMissingSummary) {
            this.oemVendor = (oemVendor == null || oemVendor.trim().isEmpty())
                ? VENDOR_GENERIC : oemVendor.trim().toLowerCase(Locale.ROOT);
            this.oemSmsSetupNeeded = oemSmsSetupNeeded;
            this.oemSmsMissingSummary = oemSmsMissingSummary == null ? "" : oemSmsMissingSummary.trim();
        }

        public static Advice none() {
            return new Advice(VENDOR_GENERIC, false, "");
        }
    }

    /** Pure, JVM-testable descriptor for an OEM settings launch intent. */
    public static final class SettingsIntentSpec {
        public final String action;
        public final String packageName;
        public final String className;
        public final String extraKey;
        public final String extraValue;
        public final String dataUri;

        public SettingsIntentSpec(String action, String packageName, String className,
                                  String extraKey, String extraValue, String dataUri) {
            this.action = action == null ? "" : action;
            this.packageName = packageName == null ? "" : packageName;
            this.className = className == null ? "" : className;
            this.extraKey = extraKey == null ? "" : extraKey;
            this.extraValue = extraValue == null ? "" : extraValue;
            this.dataUri = dataUri == null ? "" : dataUri;
        }

        public Intent toIntent() {
            Intent intent = action.isEmpty() ? new Intent() : new Intent(action);
            if (!packageName.isEmpty() && !className.isEmpty()) {
                intent.setComponent(new ComponentName(packageName, className));
            } else if (!packageName.isEmpty()) {
                intent.setPackage(packageName);
            }
            if (!extraKey.isEmpty()) {
                intent.putExtra(extraKey, extraValue);
            }
            if (!dataUri.isEmpty()) {
                intent.setData(Uri.parse(dataUri));
            }
            return intent;
        }
    }

    private final Probe probe;
    private final Supplier<String> appOpsShellDump;
    private boolean smsTimeoutObserved;
    private boolean timeoutHadMissingOps;

    public OemSmsPermissionAdvisor(Probe probe) {
        this(probe, null);
    }

    public OemSmsPermissionAdvisor(Probe probe, Supplier<String> appOpsShellDump) {
        this.probe = probe;
        this.appOpsShellDump = appOpsShellDump;
    }

    public static OemSmsPermissionAdvisor forContext(Context context) {
        return forContext(context, null);
    }

    public static OemSmsPermissionAdvisor forContext(Context context, Supplier<String> appOpsShellDump) {
        return new OemSmsPermissionAdvisor(new AndroidProbe(context), appOpsShellDump);
    }

    public static String detectVendor(String manufacturer, String brand, Function<String, String> propLookup) {
        String mfg = manufacturer == null ? "" : manufacturer.trim().toLowerCase(Locale.ROOT);
        String br = brand == null ? "" : brand.trim().toLowerCase(Locale.ROOT);
        String miuiProp = safeProp(propLookup, "ro.miui.ui.version.name");
        String hyperOsProp = safeProp(propLookup, "ro.mi.os.version.name");
        if (!miuiProp.isEmpty() || !hyperOsProp.isEmpty()
                || containsAny(mfg, "xiaomi", "redmi", "poco")
                || containsAny(br, "xiaomi", "redmi", "poco")) {
            return VENDOR_MIUI;
        }

        String oplusProp = safeProp(propLookup, "ro.build.version.oplusrom");
        String oppoProp = safeProp(propLookup, "ro.build.version.opporom");
        if (!oplusProp.isEmpty() || !oppoProp.isEmpty()
                || containsAny(mfg, "oppo", "oneplus", "realme")
                || containsAny(br, "oppo", "oneplus", "realme")) {
            return VENDOR_COLOROS;
        }

        String vivoProp = safeProp(propLookup, "ro.vivo.os.version");
        String iqooProp = safeProp(propLookup, "ro.iqoo.os.version");
        if (!vivoProp.isEmpty() || !iqooProp.isEmpty()
                || containsAny(mfg, "vivo", "iqoo")
                || containsAny(br, "vivo", "iqoo")) {
            return VENDOR_ORIGINOS;
        }

        return VENDOR_GENERIC;
    }

    public synchronized void recordSmsSentAckTimeout() {
        if (probe == null) return;
        String vendor = detectVendor(probe.manufacturer(), probe.brand(), probe::systemProperty);
        if (VENDOR_GENERIC.equals(vendor)) {
            return;
        }
        smsTimeoutObserved = true;
        timeoutHadMissingOps = !collectMissingOps(vendor, probe, appOpsShellDump).isEmpty();
    }

    public synchronized void recordSmsSentOk() {
        smsTimeoutObserved = false;
        timeoutHadMissingOps = false;
    }

    public synchronized Advice inspect() {
        if (probe == null) {
            return Advice.none();
        }
        String vendor = detectVendor(probe.manufacturer(), probe.brand(), probe::systemProperty);
        List<String> missing = collectMissingOps(vendor, probe, appOpsShellDump);
        if (smsTimeoutObserved) {
            if (VENDOR_GENERIC.equals(vendor) || (timeoutHadMissingOps && missing.isEmpty())) {
                smsTimeoutObserved = false;
                timeoutHadMissingOps = false;
            } else {
                missing.add("SMS send timeout (possible OEM security prompt)");
            }
        }
        boolean needed = !missing.isEmpty();
        return new Advice(vendor, needed, joinComma(missing));
    }

    static List<String> collectMissingOps(String vendor, Probe probe) {
        return collectMissingOps(vendor, probe, null);
    }

    static List<String> collectMissingOps(String vendor, Probe probe, Supplier<String> appOpsShellDump) {
        List<String> missing = new ArrayList<>();
        if (probe == null) return missing;

        boolean vendorRom = !VENDOR_GENERIC.equals(vendor);
        // Single-pass lazy cache so cmd appops get runs at most once per inspect() on ROMs
        // (such as Android 13 / MIUI 14) where AppOpsManager.checkOpNoThrow(int,...) rejects
        // vendor numeric op codes >= _NUM_OP with MODE_UNKNOWN.
        String[] dumpSlot = new String[1];

        int sendSmsMode = probe.checkOpStrNoThrow(OPSTR_SEND_SMS);
        if (!probe.isSendSmsRuntimeGranted() || isDisallowedMode(sendSmsMode)) {
            missing.add("SEND_SMS");
        }

        if (VENDOR_MIUI.equals(vendor)) {
            int serviceSmsMode = resolveNumericOp(probe, OP_MIUI_SERVICE_SMS, appOpsShellDump, dumpSlot);
            if (isDisallowedMode(serviceSmsMode)) {
                missing.add("MIUI service SMS (10039)");
            }
            int miuiSmsMode = resolveNumericOp(probe, OP_MIUI_SMS, appOpsShellDump, dumpSlot);
            if (isDisallowedMode(miuiSmsMode)) {
                missing.add("MIUI SMS (10017)");
            }
        }

        int bgMode = probe.checkOpStrNoThrow(OPSTR_RUN_ANY_IN_BACKGROUND);
        if (isDisallowedMode(bgMode)) {
            missing.add("background execution");
        }

        if (VENDOR_MIUI.equals(vendor)) {
            int autoStartMode = resolveNumericOp(probe, OP_MIUI_AUTOSTART, appOpsShellDump, dumpSlot);
            if (isDisallowedMode(autoStartMode)) {
                missing.add("autostart");
            }
            int bgPopupMode = resolveNumericOp(probe, OP_MIUI_BACKGROUND_POPUP, appOpsShellDump, dumpSlot);
            if (isDisallowedMode(bgPopupMode)) {
                missing.add("background pop-up");
            }
        }

        if (vendorRom && !probe.isIgnoringBatteryOptimizations()) {
            missing.add("unrestricted battery");
        }
        return missing;
    }

    private static int resolveNumericOp(Probe probe, int opCode, Supplier<String> appOpsShellDump, String[] dumpSlot) {
        if (appOpsShellDump != null) {
            if (dumpSlot[0] == null) {
                String raw = "";
                try {
                    String fetched = appOpsShellDump.get();
                    if (fetched != null) raw = fetched;
                } catch (Throwable ignored) {
                    raw = "";
                }
                dumpSlot[0] = raw;
            }
            int shellMode = parseNumericOpFromAppOpsDump(dumpSlot[0], opCode);
            if (shellMode != MODE_UNKNOWN) {
                return shellMode;
            }
        }
        return probe.checkNumericOpNoThrow(opCode);
    }

    /**
     * Parses a MIUI/vendor numeric op mode from {@code cmd appops get <pkg>} output, e.g.
     * {@code MIUIOP(10039): ask} or {@code MIUIOP(10017): ignore; rejectTime=+5s ago}.
     */
    public static int parseNumericOpFromAppOpsDump(String dump, int opCode) {
        if (dump == null || dump.isEmpty() || opCode < 0) {
            return MODE_UNKNOWN;
        }
        Pattern p = Pattern.compile(
            "(?m)^\\s*(?:MIUIOP|OP)\\s*\\(\\s*" + opCode + "\\s*\\)\\s*:\\s*([a-zA-Z_]+)");
        Matcher m = p.matcher(dump);
        if (!m.find()) {
            return MODE_UNKNOWN;
        }
        return parseAppOpsModeToken(m.group(1));
    }

    static int parseAppOpsModeToken(String token) {
        if (token == null) return MODE_UNKNOWN;
        switch (token.trim().toLowerCase(Locale.ROOT)) {
            case "allow":
                return MODE_ALLOWED;
            case "ignore":
                return MODE_IGNORED;
            case "deny":
            case "errored":
            case "error":
                return MODE_ERRORED;
            case "default":
                return MODE_DEFAULT;
            case "foreground":
                return MODE_FOREGROUND;
            case "ask":
                return MODE_MIUI_ASK;
            default:
                return MODE_UNKNOWN;
        }
    }

    static boolean isDisallowedMode(int mode) {
        return mode != MODE_ALLOWED && mode != MODE_UNKNOWN;
    }

    /** Builds the fallback intent chain for opening OEM SMS / app permissions for {@code targetPackage}. */
    public static List<SettingsIntentSpec> buildSettingsIntentSpecs(String oemVendor, String targetPackage) {
        String pkg = targetPackage == null ? "" : targetPackage.trim();
        String vendor = oemVendor == null ? VENDOR_GENERIC : oemVendor.trim().toLowerCase(Locale.ROOT);
        List<SettingsIntentSpec> out = new ArrayList<>(4);
        if (VENDOR_MIUI.equals(vendor)) {
            out.add(new SettingsIntentSpec(
                ACTION_MIUI_PERM_EDITOR,
                "com.miui.securitycenter",
                "com.miui.permcenter.permissions.PermissionsEditorActivity",
                "extra_pkgname", pkg, ""));
            out.add(new SettingsIntentSpec(
                ACTION_MIUI_PERM_EDITOR,
                "", "",
                "extra_pkgname", pkg, ""));
        } else if (VENDOR_COLOROS.equals(vendor)) {
            out.add(new SettingsIntentSpec(
                "",
                "com.coloros.safecenter",
                "com.coloros.safecenter.permission.PermissionManagerActivity",
                "packageName", pkg, ""));
            out.add(new SettingsIntentSpec(
                "",
                "com.oplus.safecenter",
                "com.oplus.safecenter.permission.PermissionManagerActivity",
                "packageName", pkg, ""));
            out.add(new SettingsIntentSpec(
                "",
                "com.coloros.securitypermission",
                "com.coloros.securitypermission.permission.PermissionAppAllPermissionActivity",
                "packageName", pkg, ""));
        } else if (VENDOR_ORIGINOS.equals(vendor)) {
            out.add(new SettingsIntentSpec(
                "",
                "com.vivo.permissionmanager",
                "com.vivo.permissionmanager.activity.SoftPermissionDetailActivity",
                "packagename", pkg, ""));
            out.add(new SettingsIntentSpec(
                "",
                "com.iqoo.secure",
                "com.iqoo.secure.ui.phoneoptimize.AddWhiteListActivity",
                "packagename", pkg, ""));
        }
        out.add(new SettingsIntentSpec(
            Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
            "", "", "", "",
            "package:" + pkg));
        return Collections.unmodifiableList(out);
    }

    public static List<Intent> buildSettingsIntents(String oemVendor, String targetPackage) {
        List<SettingsIntentSpec> specs = buildSettingsIntentSpecs(oemVendor, targetPackage);
        List<Intent> intents = new ArrayList<>(specs.size());
        for (SettingsIntentSpec spec : specs) {
            intents.add(spec.toIntent());
        }
        return intents;
    }

    public static boolean openOemSmsSettings(Context context, String oemVendor, String targetPackage) {
        if (context == null || targetPackage == null || targetPackage.trim().isEmpty()) {
            return false;
        }
        PackageManager pm = context.getPackageManager();
        List<Intent> intents = buildSettingsIntents(oemVendor, targetPackage.trim());
        for (int i = 0; i < intents.size(); i++) {
            Intent intent = intents.get(i);
            boolean isUniversalFallback = (i == intents.size() - 1);
            if (!(context instanceof android.app.Activity)) {
                intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            }
            if (!isUniversalFallback && pm != null) {
                try {
                    if (pm.resolveActivity(intent, 0) == null) {
                        continue;
                    }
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

    private static String joinComma(List<String> items) {
        if (items == null || items.isEmpty()) return "";
        StringBuilder sb = new StringBuilder();
        for (int i = 0; i < items.size(); i++) {
            if (i > 0) sb.append(", ");
            sb.append(items.get(i));
        }
        return sb.toString();
    }

    /** Real Android AppOpsManager + PowerManager + SystemProperties probe for Companion package. */
    private static final class AndroidProbe implements Probe {
        private final Context context;

        AndroidProbe(Context context) {
            Context app = null;
            if (context != null) {
                try {
                    app = context.getApplicationContext();
                } catch (Throwable ignored) {
                    app = null;
                }
            }
            this.context = app;
        }

        @Override
        public String manufacturer() {
            return Build.MANUFACTURER == null ? "" : Build.MANUFACTURER;
        }

        @Override
        public String brand() {
            return Build.BRAND == null ? "" : Build.BRAND;
        }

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
        public int checkOpStrNoThrow(String opStr) {
            if (context == null || opStr == null || opStr.isEmpty()) return MODE_UNKNOWN;
            try {
                AppOpsManager aom = context.getSystemService(AppOpsManager.class);
                if (aom == null) return MODE_UNKNOWN;
                String pkg = context.getPackageName();
                int uid = Process.myUid();
                if (Build.VERSION.SDK_INT >= 29) {
                    return aom.unsafeCheckOpNoThrow(opStr, uid, pkg);
                }
                @SuppressWarnings("deprecation")
                int mode = aom.checkOpNoThrow(opStr, uid, pkg);
                return mode;
            } catch (Throwable ignored) {
                return MODE_UNKNOWN;
            }
        }

        @Override
        public int checkNumericOpNoThrow(int opCode) {
            if (context == null || opCode < 0) return MODE_UNKNOWN;
            try {
                HostInstrumentation.ensureHiddenApiExemptions();
                AppOpsManager aom = context.getSystemService(AppOpsManager.class);
                if (aom == null) return MODE_UNKNOWN;
                Method m;
                try {
                    m = AppOpsManager.class.getMethod("checkOpNoThrow", int.class, int.class, String.class);
                } catch (NoSuchMethodException ignored) {
                    m = AppOpsManager.class.getDeclaredMethod("checkOpNoThrow", int.class, int.class, String.class);
                }
                m.setAccessible(true);
                Object res = m.invoke(aom, opCode, Process.myUid(), context.getPackageName());
                if (res instanceof Integer) {
                    return (Integer) res;
                }
            } catch (Throwable ignored) {
            }
            return MODE_UNKNOWN;
        }

        @Override
        public boolean isIgnoringBatteryOptimizations() {
            if (context == null) return true;
            try {
                PowerManager pm = context.getSystemService(PowerManager.class);
                return pm == null || pm.isIgnoringBatteryOptimizations(context.getPackageName());
            } catch (Throwable ignored) {
                return true;
            }
        }

        @Override
        public boolean isSendSmsRuntimeGranted() {
            if (context == null) return true;
            try {
                PackageManager pm = context.getPackageManager();
                if (pm == null) return true;
                String pkg = context.getPackageName();
                return pm.checkPermission(android.Manifest.permission.SEND_SMS, pkg)
                        == PackageManager.PERMISSION_GRANTED
                    && pm.checkPermission(android.Manifest.permission.READ_SMS, pkg)
                        == PackageManager.PERMISSION_GRANTED
                    && pm.checkPermission(android.Manifest.permission.RECEIVE_SMS, pkg)
                        == PackageManager.PERMISSION_GRANTED;
            } catch (Throwable ignored) {
                return true;
            }
        }
    }
}
