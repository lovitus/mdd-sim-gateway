package com.lovitus.mddagent;

import android.Manifest;
import android.app.UiAutomation;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.os.IBinder;
import android.os.SystemClock;
import android.view.View;
import android.view.ViewGroup;
import android.view.accessibility.AccessibilityNodeInfo;
import android.widget.Button;
import android.widget.EditText;
import android.widget.TextView;

import androidx.test.core.app.ActivityScenario;
import androidx.test.core.app.ApplicationProvider;
import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.junit.Rule;
import org.junit.Test;
import org.junit.runner.RunWith;

import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

/**
 * Offline / Logged-out E2E journey:
 * - Launches logged-out into functional Offline Local Mode
 * - Captures 01_home_offline_{light,dark}.png
 * - Inspects eSIM profiles, toggles state, performs double-confirmed physical delete & notification replay
 * - Captures 05_esim_profiles_{light,dark}.png
 * - Renders Local VoWiFi dialer & places/hangs up a local VoWiFi call
 * - Captures 07_settings_{light,dark}.png
 */
@RunWith(AndroidJUnit4.class)
public class UiJourneyOfflineEsimTest {
    private static final String READER_KEY = "072f:90cc:SIMHUB01";

    @Rule
    public final ScreenshotCaptureRule screenshots = new ScreenshotCaptureRule();

    @Test
    public void offlineEsimManagementAndLocalVowifiJourney() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        InstrumentationRegistry.getInstrumentation().getUiAutomation()
            .executeShellCommand("pm grant " + context.getPackageName() + " " + Manifest.permission.RECORD_AUDIO).close();
        ConfigStore store = new ConfigStore(context);
        store.clear();

        FakeMddCoreBridge fakeBridge = new FakeMddCoreBridge();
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
                java.util.function.Predicate<MainActivity> homeOfflineReady = a ->
                    a.service() != null
                        && a.isStorageLoaded()
                        && a.findViewById(R.id.home_connection_state) != null
                        && a.findViewById(R.id.gateway_password) == null
                        && a.findViewById(R.id.gateway_status) != null
                        && ScreenshotCaptureRule.viewTextContains(a, R.id.gateway_status, context.getString(R.string.gateway_pill_connect))
                        && ScreenshotCaptureRule.viewTextContains(a, R.id.home_connection_state, "10.88.0.2")
                        && ScreenshotCaptureRule.viewTextContains(a, R.id.home_line_state, "1");
                await(scene, homeOfflineReady);

                // 1. Capture Home Offline Light & Dark (awaiting populated state after each theme recreation)
                screenshots.captureBothThemes(scene, "01_home_offline", "home", R.id.home_connection_state, homeOfflineReady);

                // 2. Open eSIM workspace & verify profiles loaded
                java.util.function.Predicate<MainActivity> esimProfilesReady = a ->
                    a.service() != null
                        && a.findViewById(R.id.esim_eid_pill) != null
                        && !ScreenshotCaptureRule.viewTextContains(a, R.id.esim_eid_pill, context.getString(R.string.connecting))
                        && containsText(a, "smdp.carrier.test")
                        && containsText(a, "UK Main")
                        && containsText(a, "FR Travel");
                scene.onActivity(a -> a.openScreenForTest("esim"));
                await(scene, esimProfilesReady);

                screenshots.captureBothThemes(scene, "05_esim_profiles", "esim", R.id.esim_eid_pill, esimProfilesReady);

                // 3a. Guard check: Physical Delete on enabled profile ("UK Main") requires disabling first
                clickProfileActionButton(scene, "UK Main", context.getString(R.string.esim_delete));
                waitText(context.getString(R.string.esim_delete_disable_first));
                dialogButton(true);

                // 3b. Double-confirmed Physical Delete specifically targeting disabled profile ("FR Travel")
                clickProfileActionButton(scene, "FR Travel", context.getString(R.string.esim_delete));
                waitText(context.getString(R.string.esim_delete_confirm_1, "FR Travel", UiLabels.middleIccid("8933100000000008811")).substring(0, 18));
                dialogButton(true);
                waitText("Final confirmation");
                dialogButton(true);

                await(scene, a -> !containsText(a, "FR Travel") && containsText(a, "delete"));
                assertFalse(fakeBridge.profiles().containsKey("8933100000000008811"));
                assertEquals(1, notifStore.listNotifications(FakeMddCoreBridge.DEFAULT_EID).size());

                // 4. Double-confirmed Retained Notification Replay
                clickText(context.getString(R.string.esim_replay));
                waitText("Replay");
                dialogButton(true);
                waitText("Final confirmation");
                dialogButton(true);

                await(scene, a -> notifStore.listNotifications(FakeMddCoreBridge.DEFAULT_EID).isEmpty());

                // 5. Local VoWiFi dialer render & call flow without Gateway login
                scene.onActivity(a -> a.openScreenForTest("calls"));
                await(scene, a -> a.findViewById(R.id.dial_number) != null && a.findViewById(R.id.call_dial) != null);
                scene.onActivity(a -> {
                    ((EditText) a.findViewById(R.id.dial_number)).setText("+447700900456");
                    a.findViewById(R.id.call_dial).performClick();
                });
                dialogButton(true);
                await(scene, a -> a.findViewById(R.id.call_hangup) != null && a.findViewById(R.id.call_mute) != null);
                scene.onActivity(a -> a.findViewById(R.id.call_hangup).performClick());
                await(scene, a -> a.findViewById(R.id.call_dial) != null);
                assertEquals(1, localVowifi.state().callHistory.size());

                // 6. Capture Settings Light & Dark (awaiting USB & Local VoWiFi cards after theme recreation)
                java.util.function.Predicate<MainActivity> settingsReady = a ->
                    a.service() != null
                        && a.isStorageLoaded()
                        && a.findViewById(R.id.gateway_manage) != null
                        && a.findViewById(R.id.diagnostics_open) != null
                        && containsText(a, context.getString(R.string.usb_defaults_section))
                        && containsText(a, context.getString(R.string.local_vowifi_settings_section));
                scene.onActivity(a -> a.openScreenForTest("settings"));
                await(scene, settingsReady);
                screenshots.captureBothThemes(scene, "07_settings", "settings", R.id.gateway_manage, settingsReady);
            }
        } finally {
            context.unbindService(conn);
            context.stopService(new Intent(context, AgentService.class));
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            store.clear();
        }
    }

    private static boolean containsText(MainActivity a, String needle) {
        return containsTextInView(a.getWindow().getDecorView(), needle);
    }

    private static boolean containsTextInView(android.view.View view, String needle) {
        if (view instanceof TextView && ((TextView) view).getText().toString().contains(needle)) return true;
        if (view instanceof android.view.ViewGroup) {
            android.view.ViewGroup vg = (android.view.ViewGroup) view;
            for (int i = 0; i < vg.getChildCount(); i++) {
                if (containsTextInView(vg.getChildAt(i), needle)) return true;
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
        assertTrue("Offline eSIM journey did not reach expected state", ok.get());
    }

    private static AccessibilityNodeInfo waitNode(String query, boolean byId) {
        UiAutomation ui = InstrumentationRegistry.getInstrumentation().getUiAutomation();
        android.accessibilityservice.AccessibilityServiceInfo info = ui.getServiceInfo();
        info.flags |= android.accessibilityservice.AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS;
        ui.setServiceInfo(info);
        long deadline = SystemClock.elapsedRealtime() + 10000L;
        while (SystemClock.elapsedRealtime() < deadline) {
            try { ui.waitForIdle(100, 5000); } catch (Exception ignored) {}
            AccessibilityNodeInfo root = ui.getRootInActiveWindow();
            if (root != null) {
                List<AccessibilityNodeInfo> nodes = byId
                    ? root.findAccessibilityNodeInfosByViewId(query)
                    : root.findAccessibilityNodeInfosByText(query);
                for (AccessibilityNodeInfo n : nodes) {
                    if (n.isVisibleToUser()) return n;
                }
            }
            SystemClock.sleep(100);
        }
        throw new AssertionError("Missing UI node: " + query);
    }

    private static void clickProfileActionButton(ActivityScenario<MainActivity> scene,
                                                 String profileName,
                                                 String buttonLabel) {
        AtomicBoolean clicked = new AtomicBoolean();
        scene.onActivity(a -> {
            View list = a.findViewById(R.id.esim_profile_list);
            if (!(list instanceof ViewGroup)) return;
            ViewGroup profList = (ViewGroup) list;
            for (int i = 0; i < profList.getChildCount(); i++) {
                View card = profList.getChildAt(i);
                if (containsTextInView(card, profileName)) {
                    Button target = findButtonByText(card, buttonLabel);
                    if (target != null) {
                        card.requestRectangleOnScreen(new android.graphics.Rect(0, 0, card.getWidth(), card.getHeight()), true);
                        target.performClick();
                        clicked.set(true);
                        return;
                    }
                }
            }
        });
        assertTrue("Action button '" + buttonLabel + "' not found for eSIM profile '" + profileName + "'", clicked.get());
        try {
            InstrumentationRegistry.getInstrumentation().getUiAutomation().waitForIdle(200, 5000);
        } catch (Exception ignored) {
        }
    }

    private static Button findButtonByText(View view, String label) {
        if (view instanceof Button) {
            CharSequence text = ((Button) view).getText();
            if (text != null && text.toString().equals(label)) {
                return (Button) view;
            }
        }
        if (view instanceof ViewGroup) {
            ViewGroup vg = (ViewGroup) view;
            for (int i = 0; i < vg.getChildCount(); i++) {
                Button hit = findButtonByText(vg.getChildAt(i), label);
                if (hit != null) return hit;
            }
        }
        return null;
    }

    private static void clickText(String text) {
        AccessibilityNodeInfo n = waitNode(text, false);
        while (n != null && !n.isClickable()) n = n.getParent();
        assertNotNull("Clickable parent missing for " + text, n);
        assertTrue(n.performAction(AccessibilityNodeInfo.ACTION_CLICK));
    }

    private static void waitText(String text) {
        assertNotNull(waitNode(text, false));
    }

    private static void dialogButton(boolean positive) {
        assertTrue(waitNode("android:id/button" + (positive ? "1" : "2"), true)
            .performAction(AccessibilityNodeInfo.ACTION_CLICK));
        try {
            InstrumentationRegistry.getInstrumentation().getUiAutomation().waitForIdle(200, 5000);
        } catch (Exception ignored) {
        }
    }
}
