package com.lovitus.mddagent;

import android.app.ActivityManager;
import android.app.ApplicationExitInfo;
import android.content.Context;
import android.os.Build;

import java.text.SimpleDateFormat;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Date;
import java.util.List;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Inspects Android API 30+ {@link ApplicationExitInfo} history (up to the most recent 10 entries,
 * NEVER index 0 alone, because {@code adb install -r} / app updates insert
 * {@code REASON_USER_REQUESTED (installPackageLI)} at index 0 and push prior ROM kills to index 1+).
 */
public final class ProcessExitMonitor {
    public static final int MAX_RECORDS = 10;

    // Mirror ApplicationExitInfo.REASON_* constants so classification logic is 100% JVM unit-testable.
    public static final int REASON_UNKNOWN = 0;
    public static final int REASON_EXIT_SELF = 1;
    public static final int REASON_SIGNALED = 2;
    public static final int REASON_LOW_MEMORY = 3;
    public static final int REASON_CRASH = 4;
    public static final int REASON_CRASH_NATIVE = 5;
    public static final int REASON_ANR = 6;
    public static final int REASON_INITIALIZATION_FAILURE = 7;
    public static final int REASON_PERMISSION_CHANGE = 8;
    public static final int REASON_EXCESSIVE_RESOURCE_USAGE = 9;
    public static final int REASON_USER_REQUESTED = 10;
    public static final int REASON_USER_STOPPED = 11;
    public static final int REASON_DEPENDENCY_DIED = 12;
    public static final int REASON_OTHER = 13;
    public static final int REASON_FREEZER = 14;

    private static final Pattern ROM_KILLER_PATTERN = Pattern.compile(
        "(?i)(ScreenOffCPU|PowerKeeper|MiuiMemory|SmartPower|Killer|OomAdjuster|AppFreezer|BatteryStats|HansManager|Athena)"
    );

    private static final Pattern INSTALL_UPDATE_PATTERN = Pattern.compile(
        "(?i)(installPackageLI|pkg\\s+removed|update|reinstall|clearApplicationUserData)"
    );

    public static final class ExitRecord {
        public final long timestampMs;
        public final int reason;
        public final int subreason;
        public final int importance;
        public final String processName;
        public final String description;

        public ExitRecord(long timestampMs, int reason, int subreason, int importance,
                          String processName, String description) {
            this.timestampMs = Math.max(0L, timestampMs);
            this.reason = reason;
            this.subreason = subreason;
            this.importance = importance;
            this.processName = processName == null ? "" : processName.trim();
            this.description = description == null ? "" : description.trim();
        }
    }

    public static final class AbnormalKill {
        public final long timestampMs;
        public final int reason;
        public final String reasonCode;
        public final String description;
        public final int importance;
        public final boolean powerOrBackgroundKiller;

        public AbnormalKill(long timestampMs, int reason, String reasonCode, String description,
                            int importance, boolean powerOrBackgroundKiller) {
            this.timestampMs = Math.max(0L, timestampMs);
            this.reason = reason;
            this.reasonCode = reasonCode == null ? "" : reasonCode;
            this.description = description == null ? "" : description;
            this.importance = importance;
            this.powerOrBackgroundKiller = powerOrBackgroundKiller;
        }

        public String formattedTimestamp() {
            if (timestampMs <= 0L) return "";
            try {
                return new SimpleDateFormat("yyyy-MM-dd HH:mm:ss", Locale.getDefault())
                    .format(new Date(timestampMs));
            } catch (RuntimeException ignored) {
                return String.valueOf(timestampMs);
            }
        }

        public String summaryText() {
            StringBuilder sb = new StringBuilder();
            String ts = formattedTimestamp();
            if (!ts.isEmpty()) sb.append(ts);
            String detail = !description.isEmpty() ? description : reasonCode;
            if (!detail.isEmpty()) {
                if (sb.length() > 0) sb.append(" · ");
                sb.append(detail);
            }
            if (!description.isEmpty() && !reasonCode.isEmpty()
                    && !description.toLowerCase(Locale.ROOT).contains(reasonCode.toLowerCase(Locale.ROOT))) {
                sb.append(" (").append(reasonCode).append(')');
            }
            return sb.toString();
        }
    }

    private ProcessExitMonitor() {}

    /**
     * Scans all supplied exit records (not just index 0) and returns the newest abnormal system/ROM
     * kill strictly later than {@code lastAcknowledgedTsMs}, filtering out normal app installs
     * ({@code installPackageLI}) and voluntary exits.
     */
    public static AbnormalKill findLatestUnacknowledgedKill(List<ExitRecord> records, long lastAcknowledgedTsMs) {
        if (records == null || records.isEmpty()) return null;
        AbnormalKill newest = null;
        for (ExitRecord rec : records) {
            if (rec == null || rec.timestampMs <= 0L) continue;
            if (rec.timestampMs <= lastAcknowledgedTsMs) continue;
            AbnormalKill classified = classifyIfAbnormal(rec);
            if (classified == null) continue;
            if (newest == null || classified.timestampMs > newest.timestampMs) {
                newest = classified;
            }
        }
        return newest;
    }

    /**
     * Finds the newest power/background-killer exit timestamp across all records (ignoring
     * {@code lastAcknowledgedTsMs}) so MIUI battery confirmation can automatically invalidate
     * if a newer {@code ScreenOffCPUCheckKill} / {@code PowerKeeper} kill occurs afterward.
     */
    public static long findLatestPowerKillerTimestamp(List<ExitRecord> records) {
        if (records == null || records.isEmpty()) return 0L;
        long maxTs = 0L;
        for (ExitRecord rec : records) {
            if (rec == null || rec.timestampMs <= 0L) continue;
            AbnormalKill k = classifyIfAbnormal(rec);
            if (k != null && k.powerOrBackgroundKiller && k.timestampMs > maxTs) {
                maxTs = k.timestampMs;
            }
        }
        return maxTs;
    }

    static AbnormalKill classifyIfAbnormal(ExitRecord rec) {
        if (rec == null) return null;
        String desc = rec.description;
        if (!desc.isEmpty() && INSTALL_UPDATE_PATTERN.matcher(desc).find()) {
            return null;
        }
        boolean matchesRomKiller = !desc.isEmpty() && ROM_KILLER_PATTERN.matcher(desc).find();
        if (rec.reason == REASON_EXIT_SELF) {
            return null;
        }
        if ((rec.reason == REASON_USER_REQUESTED || rec.reason == REASON_USER_STOPPED) && !matchesRomKiller) {
            return null;
        }
        boolean abnormal;
        boolean powerOrBg = matchesRomKiller;
        switch (rec.reason) {
            case REASON_OTHER:
            case REASON_EXCESSIVE_RESOURCE_USAGE:
            case REASON_LOW_MEMORY:
            case REASON_FREEZER:
                abnormal = true;
                powerOrBg = true;
                break;
            case REASON_SIGNALED:
            case REASON_CRASH:
            case REASON_CRASH_NATIVE:
            case REASON_ANR:
            case REASON_DEPENDENCY_DIED:
                abnormal = true;
                break;
            default:
                abnormal = matchesRomKiller;
                break;
        }
        if (!abnormal) return null;
        return new AbnormalKill(
            rec.timestampMs,
            rec.reason,
            reasonName(rec.reason),
            desc,
            rec.importance,
            powerOrBg
        );
    }

    public static String reasonName(int reason) {
        switch (reason) {
            case REASON_EXIT_SELF: return "EXIT_SELF";
            case REASON_SIGNALED: return "SIGNALED";
            case REASON_LOW_MEMORY: return "LOW_MEMORY";
            case REASON_CRASH: return "APP_CRASH";
            case REASON_CRASH_NATIVE: return "NATIVE_CRASH";
            case REASON_ANR: return "ANR";
            case REASON_INITIALIZATION_FAILURE: return "INIT_FAILURE";
            case REASON_PERMISSION_CHANGE: return "PERMISSION_CHANGE";
            case REASON_EXCESSIVE_RESOURCE_USAGE: return "EXCESSIVE_RESOURCE_USAGE";
            case REASON_USER_REQUESTED: return "USER_REQUESTED";
            case REASON_USER_STOPPED: return "USER_STOPPED";
            case REASON_DEPENDENCY_DIED: return "DEPENDENCY_DIED";
            case REASON_OTHER: return "OTHER_KILLS_BY_SYSTEM";
            case REASON_FREEZER: return "FREEZER";
            default: return "UNKNOWN(" + reason + ")";
        }
    }

    public static List<ExitRecord> readHistoricalExits(Context context) {
        if (context == null || Build.VERSION.SDK_INT < Build.VERSION_CODES.R) {
            return Collections.emptyList();
        }
        try {
            ActivityManager am = context.getSystemService(ActivityManager.class);
            if (am == null) return Collections.emptyList();
            List<ApplicationExitInfo> infos = am.getHistoricalProcessExitReasons(
                context.getPackageName(), 0, MAX_RECORDS);
            if (infos == null || infos.isEmpty()) return Collections.emptyList();
            List<ExitRecord> out = new ArrayList<>(infos.size());
            for (ApplicationExitInfo info : infos) {
                if (info == null) continue;
                int sub = 0;
                out.add(new ExitRecord(
                    info.getTimestamp(),
                    info.getReason(),
                    sub,
                    info.getImportance(),
                    info.getProcessName(),
                    info.getDescription()
                ));
            }
            return out;
        } catch (Throwable ignored) {
            return Collections.emptyList();
        }
    }

    public static AbnormalKill inspectCurrentProcess(Context context, long lastAcknowledgedTsMs) {
        return findLatestUnacknowledgedKill(readHistoricalExits(context), lastAcknowledgedTsMs);
    }
}
