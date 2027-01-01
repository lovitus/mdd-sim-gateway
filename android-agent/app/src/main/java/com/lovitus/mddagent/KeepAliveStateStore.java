package com.lovitus.mddagent;

import android.content.Context;

import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.nio.charset.StandardCharsets;

/**
 * Lightweight, non-secret persistence for background keepalive UX state:
 * <ul>
 *   <li>{@code last_acknowledged_exit_ts_ms}: newest abnormal kill dismissed by the user.</li>
 *   <li>{@code last_notified_exit_ts_ms}: newest abnormal kill already dispatched via MDD alerts.</li>
 *   <li>{@code miui_battery_policy_confirmed_ms}: timestamp when user confirmed MIUI "无限制".</li>
 *   <li>{@code miui_powerkeeper_opened_ms}: timestamp when user launched MIUI PowerKeeper from app.</li>
 * </ul>
 */
public final class KeepAliveStateStore {
    static final String FILE_NAME = "keepalive-state-v1.json";
    private static final int MAX_BYTES = 16 * 1024;

    public static final class Snapshot {
        public final long lastAcknowledgedExitTsMs;
        public final long lastNotifiedExitTsMs;
        public final long miuiBatteryPolicyConfirmedMs;
        public final long miuiPowerkeeperOpenedMs;

        public Snapshot(long lastAcknowledgedExitTsMs,
                        long lastNotifiedExitTsMs,
                        long miuiBatteryPolicyConfirmedMs,
                        long miuiPowerkeeperOpenedMs) {
            this.lastAcknowledgedExitTsMs = Math.max(0L, lastAcknowledgedExitTsMs);
            this.lastNotifiedExitTsMs = Math.max(0L, lastNotifiedExitTsMs);
            this.miuiBatteryPolicyConfirmedMs = Math.max(0L, miuiBatteryPolicyConfirmedMs);
            this.miuiPowerkeeperOpenedMs = Math.max(0L, miuiPowerkeeperOpenedMs);
        }

        public static Snapshot empty() {
            return new Snapshot(0L, 0L, 0L, 0L);
        }
    }

    private final File file;
    private boolean loaded;
    private long lastAcknowledgedExitTsMs;
    private long lastNotifiedExitTsMs;
    private long miuiBatteryPolicyConfirmedMs;
    private long miuiPowerkeeperOpenedMs;

    public KeepAliveStateStore(Context context) {
        this(resolveFile(context));
    }

    public KeepAliveStateStore(File file) {
        this.file = file;
    }

    private static File resolveFile(Context context) {
        if (context == null) return null;
        try {
            File dir = context.getNoBackupFilesDir();
            if (dir == null) dir = context.getFilesDir();
            return dir == null ? null : new File(dir, FILE_NAME);
        } catch (RuntimeException ignored) {
            return null;
        }
    }

    public synchronized Snapshot snapshot() {
        ensureLoadedLocked();
        return new Snapshot(
            lastAcknowledgedExitTsMs,
            lastNotifiedExitTsMs,
            miuiBatteryPolicyConfirmedMs,
            miuiPowerkeeperOpenedMs
        );
    }

    public synchronized void preload() {
        ensureLoadedLocked();
    }

    public synchronized void markExitAcknowledged(long exitTimestampMs) {
        ensureLoadedLocked();
        if (exitTimestampMs > lastAcknowledgedExitTsMs) {
            lastAcknowledgedExitTsMs = exitTimestampMs;
            persistLocked();
        }
    }

    public synchronized void markExitNotified(long exitTimestampMs) {
        ensureLoadedLocked();
        if (exitTimestampMs > lastNotifiedExitTsMs) {
            lastNotifiedExitTsMs = exitTimestampMs;
            persistLocked();
        }
    }

    public synchronized void markMiuiPowerkeeperOpened(long nowMs) {
        ensureLoadedLocked();
        if (nowMs > miuiPowerkeeperOpenedMs) {
            miuiPowerkeeperOpenedMs = nowMs;
            persistLocked();
        }
    }

    public synchronized void confirmMiuiBatteryPolicy(long nowMs) {
        ensureLoadedLocked();
        if (nowMs > miuiBatteryPolicyConfirmedMs) {
            miuiBatteryPolicyConfirmedMs = nowMs;
            if (nowMs > miuiPowerkeeperOpenedMs) {
                miuiPowerkeeperOpenedMs = nowMs;
            }
            persistLocked();
        }
    }

    private void ensureLoadedLocked() {
        if (loaded) return;
        loaded = true;
        if (file == null || !file.isFile()) return;
        long len = file.length();
        if (len <= 0L || len > MAX_BYTES) return;
        try (FileInputStream in = new FileInputStream(file);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[1024];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > MAX_BYTES) return;
                out.write(buf, 0, n);
            }
            JSONObject obj = new JSONObject(new String(out.toByteArray(), StandardCharsets.UTF_8));
            lastAcknowledgedExitTsMs = Math.max(0L, obj.optLong("last_acknowledged_exit_ts_ms", 0L));
            lastNotifiedExitTsMs = Math.max(0L, obj.optLong("last_notified_exit_ts_ms", 0L));
            miuiBatteryPolicyConfirmedMs = Math.max(0L, obj.optLong("miui_battery_policy_confirmed_ms", 0L));
            miuiPowerkeeperOpenedMs = Math.max(0L, obj.optLong("miui_powerkeeper_opened_ms", 0L));
        } catch (Exception ignored) {
        }
    }

    private void persistLocked() {
        if (file == null) return;
        try {
            File parent = file.getParentFile();
            if (parent != null && !parent.exists()) {
                //noinspection ResultOfMethodCallIgnored
                parent.mkdirs();
            }
            JSONObject obj = new JSONObject();
            obj.put("schema_version", 1);
            obj.put("last_acknowledged_exit_ts_ms", lastAcknowledgedExitTsMs);
            obj.put("last_notified_exit_ts_ms", lastNotifiedExitTsMs);
            obj.put("miui_battery_policy_confirmed_ms", miuiBatteryPolicyConfirmedMs);
            obj.put("miui_powerkeeper_opened_ms", miuiPowerkeeperOpenedMs);
            byte[] bytes = obj.toString().getBytes(StandardCharsets.UTF_8);
            File tmp = new File(file.getParentFile(), file.getName() + ".tmp");
            try (FileOutputStream fos = new FileOutputStream(tmp)) {
                fos.write(bytes);
                fos.getFD().sync();
            }
            if (!tmp.renameTo(file)) {
                try (FileOutputStream fos = new FileOutputStream(file)) {
                    fos.write(bytes);
                    fos.getFD().sync();
                }
                //noinspection ResultOfMethodCallIgnored
                tmp.delete();
            }
        } catch (Exception ignored) {
        }
    }
}
