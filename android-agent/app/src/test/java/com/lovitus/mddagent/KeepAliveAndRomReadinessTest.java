package com.lovitus.mddagent;

import android.app.Notification;

import com.lovitus.mddagent.local.UnreadAttentionStore;

import org.json.JSONArray;
import org.junit.Test;

import java.io.File;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

import static org.junit.Assert.*;

public class KeepAliveAndRomReadinessTest {

    private static final class FakeRomProbe implements PermissionReadiness.RomProbe {
        String manufacturer = "Xiaomi";
        String brand = "Xiaomi";
        final Map<String, String> props = new HashMap<>();
        boolean notifOk = true;
        boolean aospBatOk = true;
        int runAnyBgMode = PermissionReadiness.MODE_ALLOWED;
        int selfAutoStartMode = 1; // MODE_IGNORED
        int companionAutoStartMode = PermissionReadiness.MODE_UNKNOWN;
        String companionPkg = PermissionReadiness.COMPANION_PKG_RELEASE;

        @Override public String manufacturer() { return manufacturer; }
        @Override public String brand() { return brand; }
        @Override public String systemProperty(String key) { return props.getOrDefault(key, ""); }
        @Override public boolean hasNotificationPermission() { return notifOk; }
        @Override public boolean isIgnoringBatteryOptimizations() { return aospBatOk; }
        @Override public int checkRunAnyInBackgroundOp() { return runAnyBgMode; }
        @Override public int checkNumericOpForSelf(int opCode) { return opCode == PermissionReadiness.OP_MIUI_AUTOSTART ? selfAutoStartMode : PermissionReadiness.MODE_UNKNOWN; }
        @Override public int checkNumericOpForPackage(int opCode, String packageName) { return opCode == PermissionReadiness.OP_MIUI_AUTOSTART ? companionAutoStartMode : PermissionReadiness.MODE_UNKNOWN; }
        @Override public String installedCompanionPackage() { return companionPkg; }
    }

    @Test
    public void miuiReadinessNeverShowsGreenWhenOp10008IgnoredOrPowerKeeperUnconfirmed() {
        FakeRomProbe probe = new FakeRomProbe();
        probe.props.put("ro.miui.ui.version.name", "V140");
        probe.aospBatOk = true;
        probe.runAnyBgMode = PermissionReadiness.MODE_ALLOWED;
        probe.selfAutoStartMode = 1; // ignore
        probe.companionAutoStartMode = PermissionReadiness.MODE_UNKNOWN;

        // Red state: AOSP battery exemption is true, yet MIUI op 10008 is ignore & PowerKeeper unconfirmed
        PermissionReadiness.KeepAliveReadiness red = PermissionReadiness.inspectWithProbe(
            probe, KeepAliveStateStore.Snapshot.empty(), 0L, "autostart, background execution");
        assertTrue(red.isMiui());
        assertTrue(red.isAutoStartMissing());
        assertTrue(red.isMiuiBatteryPolicyPending());
        assertFalse(red.isBatteryPolicyReady());
        assertTrue(red.isCompanionKeepAliveMissing());
        assertFalse("MIUI with op 10008 ignored MUST NOT report fully ready", red.isFullyReady());

        // Transition to Green: op 10008 allowed, PowerKeeper confirmed newer than kill, companion clean
        probe.selfAutoStartMode = PermissionReadiness.MODE_ALLOWED;
        probe.companionAutoStartMode = PermissionReadiness.MODE_ALLOWED;
        long killTs = 1_767_057_548_753L;
        KeepAliveStateStore.Snapshot confirmed = new KeepAliveStateStore.Snapshot(
            killTs, killTs, killTs + 60_000L, killTs + 50_000L);
        PermissionReadiness.KeepAliveReadiness green = PermissionReadiness.inspectWithProbe(
            probe, confirmed, killTs, "");
        assertFalse(green.isAutoStartMissing());
        assertTrue(green.isBatteryPolicyReady());
        assertFalse(green.isCompanionKeepAliveMissing());
        assertTrue(green.isFullyReady());

        // New ScreenOffCPUCheckKill AFTER confirmation automatically invalidates MIUI battery confirmation
        PermissionReadiness.KeepAliveReadiness regressed = PermissionReadiness.inspectWithProbe(
            probe, confirmed, killTs + 120_000L, "");
        assertFalse(regressed.miuiBatteryPolicyConfirmed);
        assertFalse(regressed.isBatteryPolicyReady());
        assertFalse(regressed.isFullyReady());
    }

    @Test
    public void romIntentChainsIncludeMiuiAutoStartAndPowerKeeperExtras() {
        List<PermissionReadiness.SettingsIntentSpec> autoSpecs =
            PermissionReadiness.buildAutoStartIntentSpecs(PermissionReadiness.VENDOR_MIUI, "com.lovitus.mddagent.preview");
        assertTrue(autoSpecs.size() >= 3);
        assertEquals("com.miui.securitycenter", autoSpecs.get(0).packageName);
        assertEquals("com.miui.permcenter.autostart.AutoStartManagementActivity", autoSpecs.get(0).className);
        assertEquals(PermissionReadiness.ACTION_MIUI_PERM_EDITOR, autoSpecs.get(1).action);
        assertEquals("extra_pkgname", autoSpecs.get(1).extraKey1);
        assertEquals("com.lovitus.mddagent.preview", autoSpecs.get(1).extraVal1);

        List<PermissionReadiness.SettingsIntentSpec> batSpecs =
            PermissionReadiness.buildVendorBatteryPolicyIntentSpecs(
                PermissionReadiness.VENDOR_MIUI, "com.lovitus.mddagent.preview", "MDD Agent");
        assertTrue(batSpecs.size() >= 2);
        assertEquals("com.miui.powerkeeper", batSpecs.get(0).packageName);
        assertEquals("com.miui.powerkeeper.ui.HiddenAppsConfigActivity", batSpecs.get(0).className);
        assertEquals("package_name", batSpecs.get(0).extraKey1);
        assertEquals("com.lovitus.mddagent.preview", batSpecs.get(0).extraVal1);
        assertEquals("package_label", batSpecs.get(0).extraKey2);
        assertEquals("MDD Agent", batSpecs.get(0).extraVal2);

        // ColorOS / OriginOS fallbacks resolve cleanly
        List<PermissionReadiness.SettingsIntentSpec> colorOs =
            PermissionReadiness.buildAutoStartIntentSpecs(PermissionReadiness.VENDOR_COLOROS, "pkg.a");
        assertEquals("com.coloros.safecenter", colorOs.get(0).packageName);
        List<PermissionReadiness.SettingsIntentSpec> vivo =
            PermissionReadiness.buildAutoStartIntentSpecs(PermissionReadiness.VENDOR_ORIGINOS, "pkg.a");
        assertEquals("com.vivo.permissionmanager", vivo.get(0).packageName);
    }

    @Test
    public void processExitMonitorScansPastInstallPackageLIAndPersistsAck() throws Exception {
        long killTs = 1_767_057_548_753L;   // 2026-12-30 09:19:08.753
        long installTs = killTs + 3_600_000L; // adb install -r pushes kill to index #1!

        List<ProcessExitMonitor.ExitRecord> exits = Arrays.asList(
            new ProcessExitMonitor.ExitRecord(
                installTs, ProcessExitMonitor.REASON_USER_REQUESTED, 21, 125,
                "com.lovitus.mddagent.preview",
                "stop com.lovitus.mddagent.preview due to installPackageLI"),
            new ProcessExitMonitor.ExitRecord(
                killTs, ProcessExitMonitor.REASON_OTHER, 0, 125,
                "com.lovitus.mddagent.preview",
                "ScreenOffCPUCheckKill"),
            new ProcessExitMonitor.ExitRecord(
                killTs - 86_400_000L, ProcessExitMonitor.REASON_USER_REQUESTED, 21, 100,
                "com.lovitus.mddagent.preview",
                "stop com.lovitus.mddagent.preview due to installPackageLI")
        );

        // Must NOT be fooled by index #0 being installPackageLI; must detect #1 ScreenOffCPUCheckKill!
        ProcessExitMonitor.AbnormalKill detected = ProcessExitMonitor.findLatestUnacknowledgedKill(exits, 0L);
        assertNotNull(detected);
        assertEquals(killTs, detected.timestampMs);
        assertEquals(ProcessExitMonitor.REASON_OTHER, detected.reason);
        assertEquals("ScreenOffCPUCheckKill", detected.description);
        assertTrue(detected.powerOrBackgroundKiller);
        assertEquals(killTs, ProcessExitMonitor.findLatestPowerKillerTimestamp(exits));

        // Acknowledge & persist across reload -> same kill is now dismissed
        File tmpDir = Files.createTempDirectory("mdd-ka-store").toFile();
        File storeFile = new File(tmpDir, KeepAliveStateStore.FILE_NAME);
        try {
            KeepAliveStateStore store = new KeepAliveStateStore(storeFile);
            store.markExitNotified(killTs);
            store.markExitAcknowledged(killTs);
            store.confirmMiuiBatteryPolicy(installTs);

            KeepAliveStateStore reloaded = new KeepAliveStateStore(storeFile);
            KeepAliveStateStore.Snapshot snap = reloaded.snapshot();
            assertEquals(killTs, snap.lastAcknowledgedExitTsMs);
            assertEquals(killTs, snap.lastNotifiedExitTsMs);
            assertEquals(installTs, snap.miuiBatteryPolicyConfirmedMs);
            assertNull(ProcessExitMonitor.findLatestUnacknowledgedKill(exits, snap.lastAcknowledgedExitTsMs));

            // A newer abnormal kill still surfaces
            List<ProcessExitMonitor.ExitRecord> newerExits = new ArrayList<>(exits);
            newerExits.add(0, new ProcessExitMonitor.ExitRecord(
                installTs + 10_000L, ProcessExitMonitor.REASON_EXCESSIVE_RESOURCE_USAGE, 0, 125,
                "com.lovitus.mddagent.preview", "PowerKeeper CPU limit"));
            ProcessExitMonitor.AbnormalKill newer =
                ProcessExitMonitor.findLatestUnacknowledgedKill(newerExits, snap.lastAcknowledgedExitTsMs);
            assertNotNull(newer);
            assertEquals(installTs + 10_000L, newer.timestampMs);
        } finally {
            //noinspection ResultOfMethodCallIgnored
            storeFile.delete();
            //noinspection ResultOfMethodCallIgnored
            tmpDir.delete();
        }
    }

    @Test
    public void screenOffPoliciesThrottleHealthSkipUsbScanAndStaggerNetworkReconnect() {
        assertEquals(AgentService.HEALTH_INTERVAL_ACTIVE_MS, AgentService.computeHealthIntervalMs(true, false));
        assertEquals(AgentService.HEALTH_INTERVAL_SCREEN_OFF_MS, AgentService.computeHealthIntervalMs(false, false));
        assertEquals(AgentService.HEALTH_INTERVAL_ACTIVE_MS, AgentService.computeHealthIntervalMs(false, true));

        assertTrue(AgentService.shouldSkipHealthReaderScan(false, false, false));
        assertFalse(AgentService.shouldSkipHealthReaderScan(false, false, true));
        assertFalse(AgentService.shouldSkipHealthReaderScan(true, false, false));
        assertFalse(AgentService.shouldSkipHealthReaderScan(false, true, false));

        assertTrue(AgentService.computeNetworkDebounceMs(false, false)
            > AgentService.computeNetworkDebounceMs(true, false));
        assertTrue(AgentService.computeNetworkDebounceMs(true, false)
            > AgentService.computeNetworkDebounceMs(false, true));
        assertEquals(0L, AgentService.computeAgentReconnectStaggerMs(false, true));
        assertEquals(0L, AgentService.computeLocalVowifiStaggerMs(false, true));
        assertTrue(AgentService.computeLocalVowifiStaggerMs(false, false)
            > AgentService.computeAgentReconnectStaggerMs(false, false));
    }

    @Test
    public void screenOffForegroundNotificationCoalescesRapidStatusFlaps() throws Exception {
        AgentService svc = new AgentService();
        try {
            AtomicLong fakeClock = new AtomicLong(10_000L);
            AtomicInteger fgStarts = new AtomicInteger();
            AtomicInteger notifyCalls = new AtomicInteger();
            UnreadAttentionStore unread = UnreadAttentionStore.inMemory();
            java.lang.reflect.Field fUnread = AgentService.class.getDeclaredField("unreadStore");
            fUnread.setAccessible(true);
            fUnread.set(svc, unread);
            svc.setElapsedClockForTest(fakeClock::get);
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(ctx -> {});
            svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
                @Override public boolean hasRecordAudioPermission() { return true; }
                @Override public boolean hasPostNotificationsPermission() { return true; }
                @Override public Notification buildAvailabilityNotification() { return null; }
                @Override public void startAvailabilityForeground(int id, Notification note, int type) { fgStarts.incrementAndGet(); }
                @Override public void notifyAvailability(int id, Notification note) { notifyCalls.incrementAndGet(); }
            });

            svc.setScreenInteractiveForTest(false);
            svc.promote(false);
            assertEquals(1, fgStarts.get());
            assertEquals(0, notifyCalls.get());

            // 300ms after initial foreground start while screen is OFF -> throttled!
            fakeClock.set(10_300L);
            svc.connection = UiText.of(R.string.link_network_changed);
            svc.updateForegroundNotificationIfChanged();
            assertEquals("Screen-off flap within 300ms must be coalesced", 0, notifyCalls.get());

            // 500ms after initial start -> still throttled!
            fakeClock.set(10_500L);
            svc.connection = UiText.of(R.string.link_connecting);
            svc.updateForegroundNotificationIfChanged();
            assertEquals("Second flap within 500ms must also coalesce", 0, notifyCalls.get());

            // Once 2s coalesce window passes, emits once
            fakeClock.set(12_100L);
            svc.connection = UiText.of(R.string.link_online);
            svc.updateForegroundNotificationIfChanged();
            assertEquals("After 2s window, single coalesced notify emits", 1, notifyCalls.get());

            // Identical signature emits zero even after another 5s
            fakeClock.set(17_100L);
            svc.updateForegroundNotificationIfChanged();
            assertEquals(1, notifyCalls.get());

            // Urgent unread SMS bypasses screen-off throttle immediately
            fakeClock.set(17_300L);
            svc.snapshot = Json.obj("lines", new JSONArray());
            unread.recordUnreadSms("sms:urgent-1", UnreadAttentionStore.localThreadKey("peer-1"));
            svc.updateForegroundNotificationIfChanged();
            assertEquals("Urgent unread alert must bypass screen-off throttle", 2, notifyCalls.get());
        } finally {
            svc.onDestroy();
        }
    }

    @Test
    public void keepAliveJobSchedulePersistsAndCancelsOnPause() {
        List<String> ops = new ArrayList<>();
        boolean[] pending = new boolean[]{false};
        KeepAliveJobService.SchedulerBackend backend = new KeepAliveJobService.SchedulerBackend() {
            @Override public boolean hasPendingJob(int jobId) { return jobId == KeepAliveJobService.JOB_ID_PERIODIC && pending[0]; }
            @Override public boolean schedulePeriodic(int jobId, long intervalMs, boolean persisted) {
                ops.add("schedule:" + jobId + ":" + intervalMs + ":" + persisted);
                pending[0] = true;
                return true;
            }
            @Override public boolean scheduleOneShot(int jobId, long minLatencyMs, long maxDelayMs) {
                ops.add("oneshot:" + jobId);
                return true;
            }
            @Override public void cancel(int jobId) {
                ops.add("cancel:" + jobId);
                if (jobId == KeepAliveJobService.JOB_ID_PERIODIC) pending[0] = false;
            }
        };

        KeepAliveJobService.syncScheduleWithBackend(backend, true);
        KeepAliveJobService.syncScheduleWithBackend(backend, true); // idempotent when already pending
        assertEquals(Collections.singletonList(
            "schedule:" + KeepAliveJobService.JOB_ID_PERIODIC + ":" + KeepAliveJobService.PERIODIC_INTERVAL_MS + ":true"),
            ops);

        KeepAliveJobService.syncScheduleWithBackend(backend, false);
        assertTrue(ops.contains("cancel:" + KeepAliveJobService.JOB_ID_PERIODIC));
        assertTrue(ops.contains("cancel:" + KeepAliveJobService.JOB_ID_QUICK_RECOVERY));
    }

    @Test
    public void networkChangeTrackerIgnoresStartupCallbackAndDuplicateLinkProperties() {
        AgentService.NetworkChangeTracker tracker = new AgentService.NetworkChangeTracker();
        // Initial registration callbacks MUST NOT trigger a spurious disconnect/reconnect!
        assertFalse("Initial onAvailable on startup must not tear down freshly opened links",
            tracker.onAvailable("100"));
        assertFalse("Initial onLinkPropertiesChanged for same network must only seed fingerprint",
            tracker.onLinkPropertiesChanged("100", "wlan0|192.0.2.10"));
        assertFalse("Duplicate onLinkPropertiesChanged with identical IP must be ignored",
            tracker.onLinkPropertiesChanged("100", "wlan0|192.0.2.10"));
        assertFalse("Duplicate onAvailable for same network must be ignored",
            tracker.onAvailable("100"));

        // Real IP change on same network triggers reconnect once
        assertTrue("Real IP change must trigger reconnect",
            tracker.onLinkPropertiesChanged("100", "wlan0|192.0.2.25"));
        assertFalse("Repeated callback with new IP must be ignored",
            tracker.onLinkPropertiesChanged("100", "wlan0|192.0.2.25"));

        // Network handoff to cellular triggers reconnect, while its initial link props do not re-trigger
        assertTrue("Handoff to different network must trigger reconnect",
            tracker.onAvailable("101"));
        assertFalse("Initial link properties on handed-off network seed fingerprint without double reconnect",
            tracker.onLinkPropertiesChanged("101", "rmnet0|198.51.100.4"));

        // Stale onLost for old network 100 is ignored; real onLost for 101 triggers once
        assertFalse("Stale onLost for previous network must be ignored", tracker.onLost("100"));
        assertTrue("Real onLost for active network must trigger", tracker.onLost("101"));
        assertFalse("Duplicate onLost must be ignored", tracker.onLost("101"));
        assertTrue("Recovery onAvailable after lost must trigger", tracker.onAvailable("102"));
    }
}
