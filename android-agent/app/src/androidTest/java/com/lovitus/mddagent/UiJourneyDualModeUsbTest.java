package com.lovitus.mddagent;

import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.os.IBinder;
import android.os.SystemClock;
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

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.runner.RunWith;

import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okhttp3.mockwebserver.Dispatcher;
import okhttp3.mockwebserver.MockResponse;
import okhttp3.mockwebserver.MockWebServer;
import okhttp3.mockwebserver.RecordedRequest;
import okhttp3.tls.HandshakeCertificates;
import okhttp3.tls.HeldCertificate;

import static org.junit.Assert.*;

/**
 * Dual-mode USB CCID E2E journey:
 * - Simulates USB attach -> auto-connect into LOCAL_OWNED
 * - Captures 06_readers_dual_mode_{light,dark}.png
 * - Verifies busy guard rejects switch during active EUICC_WRITE barrier
 * - Verifies clean switch LOCAL_OWNED <-> REMOTE_SHARED when idle & clean detach cleanup
 */
@RunWith(AndroidJUnit4.class)
public class UiJourneyDualModeUsbTest {
    private static final String READER_KEY = "072f:90cc:DUAL01";

    @Rule
    public final ScreenshotCaptureRule screenshots = new ScreenshotCaptureRule();

    @Test
    public void usbAttachAutoConnectAndDualModeSwitchingWithBusyGuard() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        ConfigStore store = new ConfigStore(context);
        store.clear();

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        CountDownLatch wsOpened = new CountDownLatch(1);
        try (MockWebServer gateway = new MockWebServer()) {
            gateway.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            gateway.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath();
                    if ("/api/auth/status".equals(path)) {
                        return json(Json.obj("authenticated", true, "username", "operator", "token", "sess-dual", "csrf", "csrf-dual"));
                    }
                    if ("/v1/mobile/ws".equals(path)) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, Response r) {
                                ws.send(Json.obj("type", "mobile.snapshot", "schema_version", 1, "sequence", 1,
                                    "data", Json.obj("lines", new JSONArray(), "incoming_lines", new JSONArray(),
                                        "messages", new JSONArray(), "cellular_calls", new JSONArray())).toString());
                                wsOpened.countDown();
                            }
                        });
                    }
                    if ("/v1/agent/ws".equals(path)) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onMessage(WebSocket ws, String text) {
                                if (text.contains("\"hello\"")) ws.send("{\"kind\":\"hello_ack\"}");
                            }
                        });
                    }
                    if ("/api/auth/agent-credentials".equals(path)) {
                        return json(Json.obj("agent_token", "scoped-agent-tok"));
                    }
                    if ("/v1/catalog/lines".equals(path) || "/v1/lines".equals(path)) {
                        return json(Json.obj("lines", new JSONArray()));
                    }
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });
            gateway.start();

            store.save(Json.obj(
                "server", gateway.url("/").toString().replaceAll("/$", ""),
                "pin", Json.sha(cert.certificate().getEncoded()),
                "token", "sess-dual",
                "csrf", "csrf-dual",
                "agent_id", "android-dual",
                "agent_token", "scoped-agent-tok",
                "available", true,
                "share", true
            ));

            UsbPreferences prefs = UsbPreferences.inMemory();
            prefs.saveReaderPref(new UsbPreferences.ReaderPref(
                READER_KEY, "ACS ACR39U Dual", true, UsbPreferences.PreferredMode.LOCAL, false));

            AtomicReference<AgentService> svcRef = new AtomicReference<>();
            CountDownLatch bound = new CountDownLatch(1);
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
                FakeMddCoreBridge fakeBridge = new FakeMddCoreBridge();
                UsbReaderArbiter arbiter = new UsbReaderArbiter(
                    (k, r) -> new MockUsbCardTransport(k),
                    new UsbReaderArbiter.RemoteOwnerHooks() {
                        @Override public void onRemoteReaderAvailable(String k, UsbReaderArbiter.CardTransport t) {}
                        @Override public void onWithdrawRemoteReader(String k) {}
                        @Override public boolean isRemoteBusy(String k) { return false; }
                    },
                    new UsbReaderArbiter.LocalOwnerHooks() {
                        @Override public void onLocalReaderAvailable(String k) {}
                        @Override public void onTeardownLocalReader(String k, boolean forceEndCall) {}
                        @Override public boolean isLocalCallActive(String k) { return false; }
                    }
                );
                svc.setTestServices(
                    prefs,
                    arbiter,
                    new LocalEsimController(context, arbiter, fakeBridge, LocalEsimNotificationStore.inMemory()),
                    new LocalVowifiController(context, arbiter, fakeBridge, false)
                );

                // Pre-permission attach -> ACQUIRING_USB; permission granted -> auto-connect LOCAL_OWNED
                arbiter.onAttached(READER_KEY, "ACS ACR39U Dual", false, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
                assertEquals(UsbReaderArbiter.ReaderState.ACQUIRING_USB, arbiter.snapshot(READER_KEY).state);
                arbiter.onPermissionGranted(READER_KEY, "ACS ACR39U Dual", UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
                assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, arbiter.snapshot(READER_KEY).state);

                try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
                    assertTrue(wsOpened.await(10, TimeUnit.SECONDS));
                    await(scene, a -> a.service() != null && svc.online());
                    java.util.function.Predicate<MainActivity> readersReady = a ->
                        a.service() != null
                            && a.findViewById(R.id.reader_items) != null
                            && containsText(a, "ACS ACR39U Dual")
                            && containsText(a, context.getString(R.string.usb_owner_local))
                            && !containsText(a, "3B9F96801FC700")
                            && findInfoButton(a, "ACS ACR39U Dual") != null;
                    scene.onActivity(a -> a.openScreenForTest("readers"));
                    await(scene, readersReady);

                    // Capture Readers Dual-Mode Light & Dark
                    screenshots.captureBothThemes(scene, "06_readers_dual_mode", "readers", R.id.reader_items, readersReady);

                    // Verify R2 technical detail disclosure: raw ATR & USB path moved into the ℹ️ InfoPopover
                    scene.onActivity(a -> {
                        android.widget.ImageButton infoBtn = findInfoButton(a, "ACS ACR39U Dual");
                        assertNotNull(infoBtn);
                        infoBtn.performClick();
                    });
                    await(scene, a -> {
                        android.view.View pop = com.lovitus.mddagent.ui.common.InfoPopoverHelper.activePopoverContentView();
                        return pop != null
                            && containsTextInView(pop, "3B9F96801FC700")
                            && containsTextInView(pop, READER_KEY);
                    });
                    scene.onActivity(a -> com.lovitus.mddagent.ui.common.InfoPopoverHelper.dismissActivePopover());
                    InstrumentationRegistry.getInstrumentation().waitForIdleSync();
                    assertNull(com.lovitus.mddagent.ui.common.InfoPopoverHelper.activePopoverContentView());

                    // Verify Guided Card Lifecycle & inline Local VoWiFi Quick Config are visible in LOCAL_OWNED
                    await(scene, a ->
                        containsText(a, context.getString(R.string.guide_quick_config_title))
                            && containsText(a, context.getString(R.string.guide_save_and_start_vowifi)));

                    // Busy guard during active EUICC_WRITE barrier rejects switch
                    AtomicReference<Exception> busyErr = new AtomicReference<>();
                    CountDownLatch switchAttempted = new CountDownLatch(1);
                    try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(READER_KEY, "esim-op", 5000L)) {
                        svc.switchReaderMode(READER_KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false,
                            snap -> switchAttempted.countDown(),
                            err -> {
                                busyErr.set(err);
                                switchAttempted.countDown();
                            });
                        assertTrue(switchAttempted.await(5, TimeUnit.SECONDS));
                    }
                    assertTrue(busyErr.get() instanceof UsbReaderArbiter.BusyException);
                    assertEquals("esim_write_in_progress", ((UsbReaderArbiter.BusyException) busyErr.get()).reasonCode);
                    assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, arbiter.snapshot(READER_KEY).state);

                    // Clean switch LOCAL_OWNED -> REMOTE_SHARED when idle
                    CountDownLatch toRemoteDone = new CountDownLatch(1);
                    AtomicReference<UsbReaderArbiter.ReaderSnapshot> remoteSnap = new AtomicReference<>();
                    svc.switchReaderMode(READER_KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false,
                        snap -> { remoteSnap.set(snap); toRemoteDone.countDown(); },
                        err -> toRemoteDone.countDown());
                    assertTrue(toRemoteDone.await(5, TimeUnit.SECONDS));
                    assertNotNull(remoteSnap.get());
                    assertEquals(UsbReaderArbiter.ReaderState.REMOTE_SHARED, remoteSnap.get().state);
                    await(scene, a -> containsText(a, context.getString(R.string.usb_owner_remote))
                        && containsText(a, "Core")
                        && !containsText(a, context.getString(R.string.guide_quick_config_title)));

                    // Clean switch REMOTE_SHARED -> LOCAL_OWNED
                    CountDownLatch toLocalDone = new CountDownLatch(1);
                    svc.switchReaderMode(READER_KEY, UsbReaderArbiter.OwnerMode.LOCAL_OWNED, false,
                        snap -> toLocalDone.countDown(),
                        err -> toLocalDone.countDown());
                    assertTrue(toLocalDone.await(5, TimeUnit.SECONDS));
                    assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, arbiter.snapshot(READER_KEY).state);

                    // Detach removes reader cleanly
                    arbiter.onDetached(READER_KEY);
                    await(scene, a -> containsText(a, context.getString(R.string.reader_usb_none)));
                }
            } finally {
                context.unbindService(conn);
                context.stopService(new Intent(context, AgentService.class));
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
                store.clear();
            }
        }
    }

    @Test
    public void localDraftSessionTokenSurvivesActivityRecreationAndRejectsReinsertedSim() throws Exception {
        JSONObject reinsertedSameCard = Json.obj(
            "id", "local:" + READER_KEY,
            "card_id", "8944110000000002420",
            "is_local", true,
            "local_session_token", READER_KEY + "|8944110000000002420|1|2"
        );
        // Active local draft with OLD token (insGen=1) MUST NOT match reinserted same SIM (insGen=2)
        assertFalse(com.lovitus.mddagent.ui.common.LineRouteSelectorHelper.matchesPriorLine(
            reinsertedSameCard, "local:" + READER_KEY, "8944110000000002420",
            READER_KEY + "|8944110000000002420|1|1", true));
        // Restored local draft lacking any token MUST ALSO require explicit reselection
        assertFalse(com.lovitus.mddagent.ui.common.LineRouteSelectorHelper.matchesPriorLine(
            reinsertedSameCard, "local:" + READER_KEY, "8944110000000002420", "", true));
        // Exact matching tuple matches cleanly
        assertTrue(com.lovitus.mddagent.ui.common.LineRouteSelectorHelper.matchesPriorLine(
            reinsertedSameCard, "local:" + READER_KEY, "8944110000000002420",
            READER_KEY + "|8944110000000002420|1|2", true));

        // Verify MainActivity preserves selectedLocalToken across Activity recreation (onSaveInstanceState)
        try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
            final String token = READER_KEY + "|8944110000000002420|1|1";
            scene.onActivity(a -> {
                a.setDraftNumber("+447700900123");
                a.setDraftMessage("draft bound to session 1");
                a.setSelectedLine("local:" + READER_KEY, "8944110000000002420", token);
            });
            scene.recreate();
            AtomicReference<String> restoredTok = new AtomicReference<>("");
            AtomicReference<String> restoredBody = new AtomicReference<>("");
            scene.onActivity(a -> {
                restoredTok.set(a.getSelectedLocalToken());
                restoredBody.set(a.getDraftMessage());
            });
            assertEquals(token, restoredTok.get());
            assertEquals("draft bound to session 1", restoredBody.get());
        }
    }

    private static MockResponse json(JSONObject body) {
        return new MockResponse().setHeader("Content-Type", "application/json").setBody(body.toString());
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

    private static android.widget.ImageButton findInfoButton(MainActivity a, String contentDesc) {
        return findInfoButtonInView(a.getWindow().getDecorView(), contentDesc);
    }

    private static android.widget.ImageButton findInfoButtonInView(android.view.View view, String contentDesc) {
        if (view == null || view.getVisibility() != android.view.View.VISIBLE) return null;
        if (view instanceof android.widget.ImageButton) {
            CharSequence desc = view.getContentDescription();
            if (desc != null && contentDesc.contentEquals(desc)) {
                return (android.widget.ImageButton) view;
            }
        }
        if (view instanceof android.view.ViewGroup) {
            android.view.ViewGroup vg = (android.view.ViewGroup) view;
            for (int i = 0; i < vg.getChildCount(); i++) {
                android.widget.ImageButton match = findInfoButtonInView(vg.getChildAt(i), contentDesc);
                if (match != null) return match;
            }
        }
        return null;
    }

    private static void await(ActivityScenario<MainActivity> scene, java.util.function.Predicate<MainActivity> pred) {
        long deadline = SystemClock.elapsedRealtime() + 12000L;
        AtomicBoolean ok = new AtomicBoolean();
        while (!ok.get() && SystemClock.elapsedRealtime() < deadline) {
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            scene.onActivity(a -> ok.set(pred.test(a)));
            if (!ok.get()) SystemClock.sleep(100);
        }
        assertTrue("Dual-mode USB journey did not reach expected state", ok.get());
    }
}
