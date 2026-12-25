package com.lovitus.mddagent;

import android.app.Notification;
import android.content.Context;
import android.content.ContextWrapper;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.service.quicksettings.Tile;

import com.lovitus.mddagent.local.LocalAudioBridge;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.UnreadAttentionStore;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.File;
import java.lang.reflect.Field;
import java.lang.reflect.Method;
import java.nio.file.Files;
import java.util.ArrayDeque;
import java.util.Collections;
import java.util.Queue;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.*;

public class AgentServiceHardeningTest {

    private static void setField(AgentService svc, String name, Object value) throws Exception {
        Field f = AgentService.class.getDeclaredField(name);
        f.setAccessible(true);
        f.set(svc, value);
    }

    private static Object getField(AgentService svc, String name) throws Exception {
        Field f = AgentService.class.getDeclaredField(name);
        f.setAccessible(true);
        return f.get(svc);
    }

    private static LocalVowifiController.State makeLocalState(
            LocalVowifiController.RegistrationState regState,
            boolean imsRegistered,
            boolean desiredRegistered,
            boolean reconnecting,
            int reconnectAttempt,
            String spn,
            String cardId,
            String tunnelTag) {
        LocalVowifiController.SimIdentity sim = new LocalVowifiController.SimIdentity(
            cardId, "", "001", "01", "", "", false, "", spn, "", "", "");
        return new LocalVowifiController.State(
            "reader-local-1",
            regState,
            imsRegistered ? "ims_200" : "stopped",
            "",
            "",
            imsRegistered,
            imsRegistered,
            imsRegistered,
            imsRegistered,
            tunnelTag,
            "",
            sim,
            null,
            null,
            false,
            LocalAudioBridge.AudioRoute.EARPIECE,
            Collections.emptyList(),
            Collections.emptyList(),
            "",
            desiredRegistered,
            reconnecting,
            reconnectAttempt,
            0L,
            imsRegistered ? "registered" : "stopped",
            "",
            "",
            0,
            false,
            false,
            "",
            false,
            true,
            false,
            0L,
            cardId,
            "direct",
            1L,
            1L,
            "inc-1",
            false,
            false,
            false,
            Collections.emptySet(),
            Collections.emptySet(),
            Collections.emptySet()
        );
    }

    @Test
    public void changedCoalescesBurstUpdatesAndGatesTileRefreshToActualTransitions() throws Exception {
        AgentService svc = new AgentService();
        try {
            Queue<Runnable> mainQueue = new ArrayDeque<>();
            AtomicInteger tileRefreshes = new AtomicInteger();
            AtomicInteger listenerCalls = new AtomicInteger();
            svc.setMainDispatcherForTest(r -> {
                mainQueue.add(r);
                return true;
            });
            svc.setTileRefreshHostForTest(ctx -> tileRefreshes.incrementAndGet());
            svc.addListener(listenerCalls::incrementAndGet);

            // Burst of 10 changed() calls with identical tile state:
            // must enqueue ONLY 1 main dispatch and trigger ONLY 1 initial tile refresh.
            for (int i = 0; i < 10; i++) {
                svc.changed();
            }
            assertEquals("10 burst changed() calls must coalesce to 1 UI dispatch", 1, mainQueue.size());
            assertEquals("Initial tile signature change must refresh tile once", 1, tileRefreshes.get());

            // Drain -> listener executes once.
            mainQueue.poll().run();
            assertEquals(1, listenerCalls.get());

            // Subsequent burst with unchanged tile state -> 1 UI dispatch, 0 tile refreshes.
            for (int i = 0; i < 5; i++) {
                svc.changed();
            }
            assertEquals(1, mainQueue.size());
            assertEquals("Unchanged tile signature must not call requestRefresh", 1, tileRefreshes.get());
            mainQueue.poll().run();
            assertEquals(2, listenerCalls.get());

            // Real tile state change (available false -> true) triggers tile refresh once.
            setField(svc, "available", true);
            svc.changed();
            svc.changed();
            assertEquals("Transition available=true must refresh tile exactly once", 2, tileRefreshes.get());
            assertEquals(1, mainQueue.size());

            // Re-entrant changed() inside a listener schedules a follow-up pass because uiDispatchPending
            // was cleared before iterating listeners.
            AtomicInteger nestedTriggers = new AtomicInteger();
            svc.addListener(() -> {
                if (nestedTriggers.incrementAndGet() == 1) {
                    svc.changed();
                }
            });
            mainQueue.poll().run();
            assertEquals("Re-entrant changed() inside listener must schedule follow-up dispatch", 1, mainQueue.size());
            mainQueue.poll().run();
            assertEquals(2, nestedTriggers.get());

            // TileSpec busy guards stay consistent.
            assertEquals(Tile.STATE_ACTIVE, AgentTileService.computeTileSpec(true, false, false).tileState);
            assertTrue(AgentTileService.computeTileSpec(true, true, false).toggleBlocked);
            assertTrue(AgentTileService.computeTileSpec(true, false, true).toggleBlocked);
        } finally {
            svc.onDestroy();
        }
    }

    @Test
    public void buildNotificationSummaryCombinesGatewayLocalSimAndUnreadWithoutRawCardLeak() throws Exception {
        JSONObject readyLine = Json.obj("id", "l1", "enabled", true, "operations", Json.obj(
            "vowifi_call", Json.obj("ready", true)));
        JSONObject pendingLine = Json.obj("id", "l2", "enabled", true, "operations", Json.obj(
            "vowifi_call", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "registering")))));
        JSONObject detachedLine = Json.obj("id", "l3", "enabled", true, "operations", Json.obj(
            "vowifi_call", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "card_not_present"))),
            "cellular_call", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "card_not_present")))));
        JSONArray lines = new JSONArray().put(readyLine).put(pendingLine).put(detachedLine);

        // 1. Gateway online (1/2 active, 1 detached offline) + Local VoWiFi Ready with carrier name + unread/missed.
        LocalVowifiController.State localReady = makeLocalState(
            LocalVowifiController.RegistrationState.REGISTERED, true, true, false, 0,
            "CarrierA", "card-000000001234", "tun-a");
        AgentService.NotificationSummary onlineSum = AgentService.buildNotificationSummary(
            true, true, "Gateway online", lines, localReady, true, false, false, false, 2, 1);
        assertEquals(1, onlineSum.readyCount);
        assertEquals(2, onlineSum.attachedCount);
        assertEquals(3, onlineSum.totalCount);
        assertEquals(3, onlineSum.badgeNumber);
        assertTrue(onlineSum.title.contains("Gateway online (1/2)"));
        assertTrue(onlineSum.title.contains("3 new"));
        assertTrue(onlineSum.oneLineText.contains("Gateway online · 1/2"));
        assertTrue(onlineSum.oneLineText.contains("Local VoWiFi Ready · CarrierA"));
        assertTrue(onlineSum.oneLineText.contains("2 unread SMS"));
        assertTrue(onlineSum.oneLineText.contains("1 missed"));
        assertTrue(onlineSum.expandedText.contains("(1 offline)"));
        assertFalse("Full card identifier must never appear in notification",
            onlineSum.expandedText.contains("card-000000001234"));

        // 2. Local VoWiFi Ready without carrier name uses middle-ellipsized identifier (never full raw ID).
        LocalVowifiController.State localNoCarrier = makeLocalState(
            LocalVowifiController.RegistrationState.REGISTERED, true, true, false, 0,
            "", "card-000000001234", "tun-a");
        AgentService.NotificationSummary offlineSum = AgentService.buildNotificationSummary(
            false, false, "Paused", new JSONArray(), localNoCarrier, true, false, false, false, 0, 0);
        assertEquals("MDD · Local VoWiFi Ready", offlineSum.title);
        assertTrue(offlineSum.localPart.contains("card-0…1234"));
        assertFalse(offlineSum.localPart.contains("card-000000001234"));
        assertTrue(offlineSum.oneLineText.contains("Offline Local Mode"));

        // 3. Reconnecting / Registering / Shared / No local reader variants.
        LocalVowifiController.State localRecon = makeLocalState(
            LocalVowifiController.RegistrationState.FAILED, false, true, true, 2,
            "", "", "");
        assertTrue(AgentService.buildNotificationSummary(
            false, false, "Paused", new JSONArray(), localRecon, true, false, false, false, 0, 0)
            .localPart.contains("Reconnecting (#2)"));

        assertEquals("Shared", AgentService.buildNotificationSummary(
            true, true, "Gateway online", new JSONArray(), null, false, true, true, false, 0, 0).localPart);
        assertEquals("No local reader", AgentService.buildNotificationSummary(
            true, true, "Gateway online", new JSONArray(), null, false, false, false, false, 0, 0).localPart);
    }

    @Test
    public void notificationSignatureDeduplicatesSteadyStateAndUpdatesOnLineOrUnreadChanges() throws Exception {
        AgentService svc = new AgentService();
        try {
            UnreadAttentionStore unread = UnreadAttentionStore.inMemory();
            setField(svc, "unreadStore", unread);
            setField(svc, "available", true);
            setField(svc, "online", true);
            svc.connection = UiText.of(R.string.link_online);

            AtomicInteger fgStarts = new AtomicInteger();
            AtomicInteger notifyCalls = new AtomicInteger();
            svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
                @Override public boolean hasRecordAudioPermission() { return true; }
                @Override public boolean hasPostNotificationsPermission() { return true; }
                @Override public Notification buildAvailabilityNotification() { return null; }
                @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                    fgStarts.incrementAndGet();
                }
                @Override public void notifyAvailability(int id, Notification note) {
                    notifyCalls.incrementAndGet();
                }
            });

            // Initial promote starts foreground once.
            svc.promote(false);
            assertEquals(1, fgStarts.get());
            assertEquals(0, notifyCalls.get());

            // Repeated steady-state checks emit 0 redundant notifications.
            svc.updateForegroundNotificationIfChanged();
            svc.updateForegroundNotificationIfChanged();
            assertEquals(0, notifyCalls.get());

            // Line readiness changes -> updates notification once.
            svc.snapshot = Json.obj("lines", new JSONArray().put(
                Json.obj("id", "l1", "enabled", true, "operations", Json.obj("vowifi_call", Json.obj("ready", true)))
            ));
            svc.updateForegroundNotificationIfChanged();
            assertEquals(1, notifyCalls.get());
            svc.updateForegroundNotificationIfChanged();
            assertEquals(1, notifyCalls.get());

            // Unread SMS recorded -> updates notification once.
            unread.recordUnreadSms("sms:k1", UnreadAttentionStore.localThreadKey("peer-1"));
            svc.updateForegroundNotificationIfChanged();
            assertEquals(2, notifyCalls.get());

            // Unread SMS cleared -> updates notification once.
            svc.markAllSmsRead();
            svc.updateForegroundNotificationIfChanged();
            assertEquals(3, notifyCalls.get());
        } finally {
            svc.onDestroy();
        }
    }

    @Test
    public void dismissNoticeAndSmsReceiptAutoClearHandleTimerSuccessAndFailure() throws Exception {
        AgentService svc = new AgentService();
        try {
            AtomicInteger changedCount = new AtomicInteger();
            svc.setMainDispatcherForTest(r -> {
                r.run();
                return true;
            });
            svc.setTileRefreshHostForTest(ctx -> {});
            svc.addListener(changedCount::incrementAndGet);

            // 1. Manual dismissNotice clears notice, opId, and cancels pending timer.
            svc.notice = UiText.of(R.string.message_result_returned);
            setField(svc, "lastSmsNoticeOpId", "op-dismiss-1");
            svc.setSmsNoticeAutoClearDelayMsForTest(5_000L);
            svc.scheduleSmsNoticeAutoClear("op-dismiss-1");
            assertNotNull(getField(svc, "smsNoticeClearTask"));

            svc.dismissNotice();
            assertTrue(svc.notice.empty());
            assertEquals("", getField(svc, "lastSmsNoticeOpId"));
            assertNull(getField(svc, "smsNoticeClearTask"));
            assertTrue(changedCount.get() >= 1);

            // 2. Scheduled auto-clear clears matching message_result_returned after timeout.
            svc.notice = UiText.of(R.string.message_result_returned);
            setField(svc, "lastSmsNoticeOpId", "op-timer-1");
            svc.setSmsNoticeAutoClearDelayMsForTest(40L);
            svc.scheduleSmsNoticeAutoClear("op-timer-1");
            long deadline = System.currentTimeMillis() + 2000L;
            while (!svc.notice.empty() && System.currentTimeMillis() < deadline) {
                Thread.sleep(10);
            }
            assertTrue("Auto-clear timer must clear message_result_returned", svc.notice.empty());
            assertEquals("", getField(svc, "lastSmsNoticeOpId"));

            // 3. Observed submitted/delivery event immediately clears message_result_returned.
            svc.notice = UiText.of(R.string.message_result_returned);
            setField(svc, "lastSmsNoticeOpId", "op-rx-ok");
            svc.setSmsNoticeAutoClearDelayMsForTest(60_000L);
            svc.scheduleSmsNoticeAutoClear("op-rx-ok");

            // Unrelated message_id must not clear notice.
            assertFalse(svc.reconcileSmsNoticeFromEvents(new JSONArray()
                .put(Json.obj("message_id", "other-op", "kind", "submitted", "state", "submitted"))));
            assertEquals(R.string.message_result_returned, svc.notice.resource);

            assertTrue(svc.reconcileSmsNoticeFromEvents(new JSONArray()
                .put(Json.obj("message_id", "op-rx-ok", "kind", "delivery", "state", "delivered"))));
            assertTrue(svc.notice.empty());
            assertEquals("", getField(svc, "lastSmsNoticeOpId"));
            assertNull(getField(svc, "smsNoticeClearTask"));

            // 4. Observed failed event overrides with message_failure_observed (even if another part submitted).
            svc.notice = UiText.of(R.string.message_result_returned);
            setField(svc, "lastSmsNoticeOpId", "op-rx-fail");
            svc.scheduleSmsNoticeAutoClear("op-rx-fail");
            assertTrue(svc.reconcileSmsNoticeFromEvents(new JSONArray()
                .put(Json.obj("message_id", "op-rx-fail", "kind", "submitted", "state", "submitted"))
                .put(Json.obj("message_id", "op-rx-fail", "kind", "delivery", "state", "failed"))));
            assertEquals(R.string.message_failure_observed, svc.notice.resource);
            assertEquals("", getField(svc, "lastSmsNoticeOpId"));
            assertNull(getField(svc, "smsNoticeClearTask"));
        } finally {
            svc.onDestroy();
        }
    }

    @Test
    public void foregroundServiceTypeGatesConnectedDeviceStrictlyOnPermittedAttachedCcid() throws Exception {
        AgentService svc = new AgentService();
        try {
            setField(svc, "available", true);
            setField(svc, "sharing", true);

            // 1. sharing=true with NO attached CCID reader -> MUST NOT request CONNECTED_DEVICE on API 34+.
            svc.setUsbInventoryHostForTest(Collections::emptyList);
            assertFalse("sharing=true without attached CCID must return false",
                svc.hasPermittedUsbForegroundDevice());
            assertEquals(ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING,
                svc.computeForegroundServiceType(34, false));
            assertEquals(
                ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING | ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE,
                svc.computeForegroundServiceType(34, true));

            // 2. sharing=true with an UNPERMITTED CCID reader -> still MUST NOT request CONNECTED_DEVICE.
            svc.setUsbInventoryHostForTest(() -> Collections.singletonList(
                new AgentService.AttachedCcidInfo("072f:90cc:UNPERM", "Test CCID", false, null)));
            assertFalse("Unpermitted CCID reader must not request CONNECTED_DEVICE",
                svc.hasPermittedUsbForegroundDevice());
            assertEquals(ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING,
                svc.computeForegroundServiceType(34, false));

            // 3. sharing=true with a PERMITTED attached CCID reader -> adds CONNECTED_DEVICE.
            svc.setUsbInventoryHostForTest(() -> Collections.singletonList(
                new AgentService.AttachedCcidInfo("072f:90cc:PERM1", "Test CCID", true, null)));
            assertTrue("Permitted attached CCID with sharing=true must enable CONNECTED_DEVICE",
                svc.hasPermittedUsbForegroundDevice());
            assertEquals(
                ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING | ServiceInfo.FOREGROUND_SERVICE_TYPE_CONNECTED_DEVICE,
                svc.computeForegroundServiceType(34, false));

            // 4. sharing=false and no localVoWiFi desired -> even with permitted CCID, stays REMOTE_MESSAGING-only.
            setField(svc, "sharing", false);
            assertFalse(svc.hasPermittedUsbForegroundDevice());
            assertEquals(ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING,
                svc.computeForegroundServiceType(34, false));
        } finally {
            svc.onDestroy();
        }
    }

    @Test
    public void detachedStoppedReaderDoesNotShowStaleReconnectingNotificationAndKeepaliveSurvivesErrorRecovery() throws Exception {
        // 1. STOPPED with retained desiredRegistered + prior reconnectAttempt=1 and reconnecting=false
        //    must NOT display a stale "Local VoWiFi Reconnecting (#1)" notification!
        LocalVowifiController.State detachedStopped = makeLocalState(
            LocalVowifiController.RegistrationState.STOPPED, false, true, false, 1,
            "CTExcel", "card-000000001234", "");
        AgentService.NotificationSummary detachedSum = AgentService.buildNotificationSummary(
            true, true, "Gateway online", new JSONArray(), detachedStopped,
            false, false, false, false, 0, 0);
        assertEquals("Detached STOPPED reader must report No local reader, not stale Reconnecting (#1)",
            "No local reader", detachedSum.localPart);

        AgentService.NotificationSummary attachedIdleSum = AgentService.buildNotificationSummary(
            true, true, "Gateway online", new JSONArray(), detachedStopped,
            true, false, false, false, 0, 0);
        assertEquals("Attached idle STOPPED reader must report Local SIM rather than stale Reconnecting (#1)",
            "Local SIM · CTExcel", attachedIdleSum.localPart);

        // 2. Offline Local Mode foreground keepalive must stay alive while reader is in ERROR_RECOVERY (LOCAL_OWNED intended).
        AgentService svc = new AgentService();
        try {
            UsbReaderArbiter arbiter = new UsbReaderArbiter((k, reset) -> {
                throw new java.io.IOException("USB write failed (-110); outcome unknown");
            }, null, null);
            arbiter.onAttached("2ce3:9563", "EMV Smartcard Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
            assertEquals(UsbReaderArbiter.ReaderState.ERROR_RECOVERY, arbiter.snapshot("2ce3:9563").state);
            setField(svc, "arbiter", arbiter);
            ((java.util.concurrent.atomic.AtomicBoolean) getField(svc, "initialUsbSyncCompleted")).set(true);

            LocalVowifiController.State desiredFailed = makeLocalState(
                LocalVowifiController.RegistrationState.FAILED, false, true, true, 1,
                "CTExcel", "card-000000001234", "");
            assertTrue("Offline Local Mode keepalive must survive ERROR_RECOVERY for local reader",
                svc.shouldKeepLocalVowifiAlive(desiredFailed));
        } finally {
            svc.onDestroy();
        }
    }

    @Test
    public void onStartCommandAlwaysInvokesStartForegroundEvenWhenAlreadyForeground() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-fgs-reentrant-test").toFile();
        AgentService svc = new AgentService();
        try {
            Context fakeCtx = new ContextWrapper(null) {
                @Override public Context getApplicationContext() { return this; }
                @Override public File getNoBackupFilesDir() { return tmpDir; }
            };
            Method attachBase = ContextWrapper.class.getDeclaredMethod("attachBaseContext", Context.class);
            attachBase.setAccessible(true);
            attachBase.invoke(svc, fakeCtx);

            setField(svc, "available", true);
            setField(svc, "online", true);
            svc.connection = UiText.of(R.string.link_online);
            svc.setMainDispatcherForTest(r -> true);
            svc.setTileRefreshHostForTest(ctx -> {});

            AtomicInteger fgStarts = new AtomicInteger();
            AtomicInteger notifyCalls = new AtomicInteger();
            svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
                @Override public boolean hasRecordAudioPermission() { return true; }
                @Override public boolean hasPostNotificationsPermission() { return true; }
                @Override public Notification buildAvailabilityNotification() { return null; }
                @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                    fgStarts.incrementAndGet();
                }
                @Override public void notifyAvailability(int id, Notification note) {
                    notifyCalls.incrementAndGet();
                }
            });

            // 1. Initial foreground promotion (e.g. MainActivity starts AgentService).
            svc.promote(false);
            assertEquals(1, fgStarts.get());
            assertTrue(svc.isForeground());

            // 2. Re-entrant startForegroundService(RESTORE) (e.g. BootReceiver MY_PACKAGE_REPLACED
            //    arriving right after MainActivity). Android 8-16 system_server requires a fresh
            //    Service.startForeground() call for EVERY startForegroundService() token; skipping
            //    via NotificationManager.notify() triggers ForegroundServiceDidNotStartInTimeException!
            Intent restoreIntent = new Intent() {
                @Override public String getAction() { return AgentService.RESTORE; }
            };
            svc.onStartCommand(restoreIntent, 0, 2);
            assertEquals("Re-entrant RESTORE start command must invoke Service.startForeground() even when already foreground",
                2, fgStarts.get());

            // 3. Re-entrant ACTION_LOCAL_VOWIFI_KEEPALIVE when not keeping alive must still
            //    invoke Service.startForeground() before stopping/returning so BootReceiver's
            //    startForegroundService(ACTION_LOCAL_VOWIFI_KEEPALIVE) never times out.
            Intent keepaliveIntent = new Intent() {
                @Override public String getAction() { return AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE; }
            };
            svc.onStartCommand(keepaliveIntent, 0, 3);
            assertEquals("ACTION_LOCAL_VOWIFI_KEEPALIVE start command must invoke Service.startForeground()",
                3, fgStarts.get());

            // 4. Steady-state status refreshes must STILL deduplicate without extra startForeground() calls.
            svc.updateForegroundNotificationIfChanged();
            svc.updateForegroundNotificationIfChanged();
            assertEquals("Steady-state notification checks must not issue redundant startForeground() calls",
                3, fgStarts.get());
        } finally {
            svc.onDestroy();
        }
    }
}
