package com.lovitus.mddagent;

import android.Manifest;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.os.IBinder;
import android.os.SystemClock;
import android.view.View;
import android.view.ViewGroup;
import android.widget.TextView;

import androidx.test.core.app.ActivityScenario;
import androidx.test.core.app.ApplicationProvider;
import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import com.google.android.material.badge.BadgeDrawable;
import com.google.android.material.bottomnavigation.BottomNavigationView;
import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.junit.Test;
import org.junit.runner.RunWith;

import java.io.File;
import java.util.Arrays;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

/**
 * Instrumentation E2E verification for:
 * 1. Battery-optimization keepalive permission declared in AndroidManifest.
 * 2. Bottom-navigation red count badges on Calls (missed local call) and Messages
 *    (incoming local SMS), clearing cleanly when viewed.
 *
 * Uses only HEAD^1 symbols so behavioral Red-to-Green compiles cleanly against main.
 */
@RunWith(AndroidJUnit4.class)
public class TabBadgeAndPermissionTest {
    private static final String READER_KEY = "072f:90cc:BADGE01";

    private static final class EventCapturingBridge implements UsbReaderArbiter.CoreBridgeClient {
        private final FakeMddCoreBridge delegate = new FakeMddCoreBridge();
        private volatile MddCoreBridge.EventCallbacks capturedEvents;

        void emitEvent(String json) {
            MddCoreBridge.EventCallbacks cb = capturedEvents;
            if (cb != null) cb.onEvent(json);
        }

        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            this.capturedEvents = events;
            return delegate.initRuntime(apdu, audio, events, dns, dnsServersJson);
        }
        @Override public void destroyRuntime(long h) { delegate.destroyRuntime(h); }
        @Override public int updateDnsServers(long h, String d) { return delegate.updateDnsServers(h, d); }
        @Override public String simReadIdentity(long h) { return delegate.simReadIdentity(h); }
        @Override public String esimListProfiles(long h) { return delegate.esimListProfiles(h); }
        @Override public String esimSetProfileState(long h, String i, boolean e) { return delegate.esimSetProfileState(h, i, e); }
        @Override public String esimSetNickname(long h, String r) { return delegate.esimSetNickname(h, r); }
        @Override public String esimDeleteProfile(long h, String i) { return delegate.esimDeleteProfile(h, i); }
        @Override public String esimListNotifications(long h) { return delegate.esimListNotifications(h); }
        @Override public String esimReplayNotification(long h, String r) { return delegate.esimReplayNotification(h, r); }
        @Override public String esimRemoveNotification(long h, long s) { return delegate.esimRemoveNotification(h, s); }
        @Override public String esimDownloadProfile(long h, String r) { return delegate.esimDownloadProfile(h, r); }
        @Override public String vowifiResolveCarrierCompat(String c) { return delegate.vowifiResolveCarrierCompat(c); }
        @Override public String proxyTest(long h, String r) { return delegate.proxyTest(h, r); }
        @Override public String vowifiRegister(long h, String c) { return delegate.vowifiRegister(h, c); }
        @Override public String vowifiUnregister(long h) { return delegate.vowifiUnregister(h); }
        @Override public String vowifiStatus(long h) { return delegate.vowifiStatus(h); }
        @Override public String vowifiDial(long h, String cid, String callee) { return delegate.vowifiDial(h, cid, callee); }
        @Override public String vowifiAnswer(long h, String cid) { return delegate.vowifiAnswer(h, cid); }
        @Override public String vowifiReject(long h, String cid) { return delegate.vowifiReject(h, cid); }
        @Override public String vowifiHangup(long h, String cid) { return delegate.vowifiHangup(h, cid); }
        @Override public String vowifiSendDtmf(long h, String cid, String s, int d) { return delegate.vowifiSendDtmf(h, cid, s, d); }
        @Override public String vowifiSendSms(long h, String mid, String to, String body) { return delegate.vowifiSendSms(h, mid, to, body); }
        @Override public int pushUplinkPcm(long h, int sr, byte[] pcm, int len) { return delegate.pushUplinkPcm(h, sr, pcm, len); }
    }

    @Test
    public void manifestDeclaresBatteryOptimizationExemptionPermission() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        PackageInfo info = context.getPackageManager()
            .getPackageInfo(context.getPackageName(), PackageManager.GET_PERMISSIONS);
        assertNotNull("PackageInfo requestedPermissions missing", info.requestedPermissions);
        assertTrue(
            "AndroidManifest must declare REQUEST_IGNORE_BATTERY_OPTIMIZATIONS for reliable background keepalive",
            Arrays.asList(info.requestedPermissions).contains(Manifest.permission.REQUEST_IGNORE_BATTERY_OPTIMIZATIONS)
        );
    }

    @Test
    public void missedLocalCallAndIncomingSmsDriveBottomTabRedBadgesAndClearOnView() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        clearUnreadPersistenceFile(context);
        ConfigStore store = new ConfigStore(context);
        store.clear();

        EventCapturingBridge fakeBridge = new EventCapturingBridge();
        UsbPreferences usbPrefs = UsbPreferences.inMemory();
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> new MockUsbCardTransport(key),
            null,
            null
        );
        LocalEsimNotificationStore notifStore = LocalEsimNotificationStore.inMemory();
        LocalEsimController localEsim = new LocalEsimController(context, arbiter, fakeBridge, notifStore);
        LocalVowifiController localVowifi = new LocalVowifiController(context, arbiter, fakeBridge, false);

        arbiter.onAttached(READER_KEY, "ACS ACR39U Pocket", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        localVowifi.readSimIdentity(READER_KEY);
        localVowifi.register(READER_KEY, null);

        CountDownLatch bound = new CountDownLatch(1);
        AtomicReference<AgentService> svcRef = new AtomicReference<>();
        ServiceConnection conn = new ServiceConnection() {
            @Override public void onServiceConnected(ComponentName name, IBinder binder) {
                svcRef.set(((AgentService.LocalBinder) binder).service());
                bound.countDown();
            }
            @Override public void onServiceDisconnected(ComponentName name) {}
        };
        assertTrue(context.bindService(new Intent(context, AgentService.class), conn, Context.BIND_AUTO_CREATE));
        try {
            assertTrue(bound.await(10, TimeUnit.SECONDS));
            AgentService svc = svcRef.get();
            svc.setTestServices(usbPrefs, arbiter, localEsim, localVowifi);

            try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
                await(scene, a -> a.service() != null && a.isStorageLoaded() && a.findViewById(R.id.home_connection_state) != null);

                // 1. Incoming local call -> missed call triggers red count badge on Calls tab
                fakeBridge.emitEvent(Json.obj(
                    "kind", "incoming_call",
                    "call_id", "missed-badge-call-1",
                    "caller", "+447700900555"
                ).toString());
                fakeBridge.emitEvent(Json.obj(
                    "kind", "call_ended",
                    "call_id", "missed-badge-call-1",
                    "code", "canceled"
                ).toString());

                await(scene, a -> hasNumericBadge(a, R.id.tab_calls, 1));

                // 2. Incoming local SMS triggers red count badge on Messages tab
                fakeBridge.emitEvent(Json.obj(
                    "kind", "sms_received",
                    "message_id", "unread-badge-sms-1",
                    "sender", "+447700900777",
                    "body", "Your login code is 654321"
                ).toString());

                await(scene, a -> hasNumericBadge(a, R.id.tab_messages, 1));

                // 3. Switching to Calls tab clears missed-call badge while Messages badge stays 1
                scene.onActivity(a -> a.openScreenForTest("calls"));
                await(scene, a -> isBadgeCleared(a, R.id.tab_calls) && hasNumericBadge(a, R.id.tab_messages, 1));

                // 4. Switching to Messages tab and opening the unread thread clears Messages badge
                scene.onActivity(a -> a.openScreenForTest("messages"));
                await(scene, a -> findClickableThreadCard(a, "+447700900777") != null);
                scene.onActivity(a -> {
                    View card = findClickableThreadCard(a, "+447700900777");
                    assertNotNull(card);
                    card.performClick();
                });
                await(scene, a -> isBadgeCleared(a, R.id.tab_messages));
            }
        } finally {
            localVowifi.shutdown();
            context.unbindService(conn);
            context.stopService(new Intent(context, AgentService.class));
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            clearUnreadPersistenceFile(context);
            store.clear();
        }
    }

    private static void clearUnreadPersistenceFile(Context context) {
        File dir = context.getNoBackupFilesDir();
        for (String name : new String[]{"unread-attention-v1.enc", "local-history-v1", "local-vowifi-session.json"}) {
            File f = new File(dir, name);
            if (f.exists()) {
                //noinspection ResultOfMethodCallIgnored
                f.delete();
            }
        }
    }

    private static boolean hasNumericBadge(MainActivity a, int menuId, int expected) {
        BottomNavigationView nav = a.findViewById(R.id.bottom_navigation);
        if (nav == null) return false;
        BadgeDrawable badge = nav.getBadge(menuId);
        return badge != null && badge.isVisible() && badge.hasNumber() && badge.getNumber() == expected;
    }

    private static boolean isBadgeCleared(MainActivity a, int menuId) {
        BottomNavigationView nav = a.findViewById(R.id.bottom_navigation);
        if (nav == null) return false;
        BadgeDrawable badge = nav.getBadge(menuId);
        return badge == null || !badge.isVisible() || badge.getNumber() <= 0;
    }

    private static View findClickableThreadCard(MainActivity a, String peer) {
        View list = a.findViewById(R.id.message_conversation_list);
        if (!(list instanceof ViewGroup)) return null;
        ViewGroup vg = (ViewGroup) list;
        for (int i = 0; i < vg.getChildCount(); i++) {
            View child = vg.getChildAt(i);
            if (containsText(child, peer)) return child;
        }
        return null;
    }

    private static boolean containsText(View v, String needle) {
        if (v instanceof TextView && ((TextView) v).getText().toString().contains(needle)) return true;
        if (v instanceof ViewGroup) {
            ViewGroup vg = (ViewGroup) v;
            for (int i = 0; i < vg.getChildCount(); i++) {
                if (containsText(vg.getChildAt(i), needle)) return true;
            }
        }
        return false;
    }

    private static void await(ActivityScenario<MainActivity> scene, java.util.function.Predicate<MainActivity> pred) {
        long deadline = SystemClock.elapsedRealtime() + 12000L;
        AtomicBoolean ok = new AtomicBoolean();
        while (!ok.get() && SystemClock.elapsedRealtime() < deadline) {
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            scene.onActivity(a -> ok.set(pred.test(a)));
            if (!ok.get()) SystemClock.sleep(100);
        }
        assertTrue("Condition was not satisfied within timeout", ok.get());
    }
}
