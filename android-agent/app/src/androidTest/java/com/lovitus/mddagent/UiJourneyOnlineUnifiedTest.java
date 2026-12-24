package com.lovitus.mddagent;

import android.Manifest;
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
import okio.ByteString;

import static org.junit.Assert.*;

/**
 * Online Unified E2E journey:
 * - Connects to TLS MockWebServer Core with pinned certificate
 * - Simultaneous remote lines + local reader view on Home -> 02_home_online_{light,dark}.png
 * - Remote active call controls (Mute / Speaker / DTMF / Hangup) -> 03_calls_active_{light,dark}.png
 * - Remote SMS inbox conversations + thread preview -> 04_messages_thread_{light,dark}.png
 */
@RunWith(AndroidJUnit4.class)
public class UiJourneyOnlineUnifiedTest {
    private static final String CARD_UK = "8944110000000002420";
    private static final String CARD_US = "8914800000000009001";
    private static final String PEER = "+447700900777";

    @Rule
    public final ScreenshotCaptureRule screenshots = new ScreenshotCaptureRule();

    private static JSONObject lineUk() {
        return Json.obj(
            "id", "line-uk",
            "line_id", "line-uk",
            "name", "UK Primary",
            "number", "+447700900123",
            "sim", Json.obj("msisdn", "+447700900123"),
            "card_id", CARD_UK,
            "enabled", true,
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", true),
                "cellular_call", Json.obj("ready", true),
                "vowifi_sms", Json.obj("ready", true),
                "cellular_sms", Json.obj("ready", true)
            )
        );
    }

    private static JSONObject lineUs() {
        return Json.obj(
            "id", "line-us",
            "line_id", "line-us",
            "name", "US Backup",
            "number", "+15550100888",
            "sim", Json.obj("msisdn", "+15550100888"),
            "card_id", CARD_US,
            "enabled", true,
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", false),
                "cellular_call", Json.obj("ready", true),
                "vowifi_sms", Json.obj("ready", true),
                "cellular_sms", Json.obj("ready", true)
            )
        );
    }

    @Test
    public void onlineUnifiedResourcesCallsAndMessagesJourney() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        InstrumentationRegistry.getInstrumentation().getUiAutomation()
            .executeShellCommand("pm grant " + context.getPackageName() + " " + Manifest.permission.RECORD_AUDIO).close();
        ConfigStore store = new ConfigStore(context);
        store.clear();

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        CountDownLatch wsOpened = new CountDownLatch(1);
        CountDownLatch callEnded = new CountDownLatch(1);
        JSONArray catalogLines = new JSONArray().put(lineUk()).put(lineUs());

        JSONObject msg1 = Json.obj(
            "line_id", "line-uk",
            "kind", "received",
            "transport", "vowifi",
            "sender", PEER,
            "message_id", "msg-otp-1",
            "event_id", "evt-otp-1",
            "body", "Your MDD verification code is 482910.",
            "observed_at", "2026-12-10T08:00:00Z",
            "received_at", "2026-12-10T08:00:01Z"
        );
        JSONObject msg2 = Json.obj(
            "line_id", "line-us",
            "kind", "submitted",
            "state", "delivered",
            "transport", "cellular",
            "recipient", "+15550100999",
            "message_id", "msg-out-2",
            "event_id", "evt-out-2",
            "body", "Confirmed arrival at London Heathrow.",
            "observed_at", "2026-12-10T07:45:00Z",
            "received_at", "2026-12-10T07:45:01Z"
        );

        try (MockWebServer gateway = new MockWebServer()) {
            gateway.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            gateway.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath();
                    if ("/api/auth/status".equals(path)) {
                        return json(Json.obj("authenticated", true, "username", "operator", "token", "sess-1", "csrf", "csrf-1"));
                    }
                    if ("/v1/mobile/ws".equals(path)) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override
                            public void onOpen(WebSocket ws, Response r) {
                                ws.send(Json.obj(
                                    "type", "mobile.snapshot",
                                    "schema_version", 1,
                                    "sequence", 1,
                                    "data", Json.obj(
                                        "lines", catalogLines,
                                        "incoming_lines", new JSONArray(),
                                        "messages", new JSONArray().put(msg1).put(msg2),
                                        "cellular_calls", new JSONArray()
                                    )
                                ).toString());
                                wsOpened.countDown();
                            }
                        });
                    }
                    if ("/v1/catalog/lines".equals(path) || "/v1/lines".equals(path)) {
                        return json(Json.obj("lines", catalogLines));
                    }
                    if ("/v1/catalog/lines/line-uk".equals(path) || "/v1/lines/line-uk".equals(path)) {
                        return json(lineUk());
                    }
                    if ("/v1/calls?limit=100".equals(path)) {
                        return json(Json.obj("calls", new JSONArray().put(Json.obj(
                            "call_id", "hist-1",
                            "peer", PEER,
                            "direction", "in",
                            "status", "answered",
                            "transport", "vowifi",
                            "started_at", "2026-12-10T07:30:00Z"
                        ))));
                    }
                    if ("/v1/messages/conversations?all=true".equals(path)) {
                        return json(Json.obj("conversations", new JSONArray()
                            .put(Json.obj("line_id", "line-uk", "transport", "vowifi", "peer", PEER, "count", 3, "last", msg1))
                            .put(Json.obj("line_id", "line-us", "transport", "cellular", "peer", "+15550100999", "count", 1, "last", msg2))));
                    }
                    if (path != null && path.startsWith("/v1/messages?page=true")) {
                        return json(Json.obj("messages", new JSONArray().put(msg1), "next_before", ""));
                    }
                    if ("/v1/media/leases".equals(path) && "POST".equals(request.getMethod())) {
                        return json(Json.obj("session_id", "lease-online-1", "ws_path", "/fixture-media"));
                    }
                    if ("/fixture-media".equals(path)) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override
                            public void onMessage(WebSocket ws, String text) {
                                try {
                                    JSONObject q = new JSONObject(text);
                                    if ("browser.media.hello".equals(q.optString("type"))) {
                                        ws.send(Json.obj("type", "browser.media.claimed", "challenge", "c", "resume_ticket", "t", "connection_epoch", 1).toString());
                                        ws.send(Json.obj("type", "browser.media.started", "purpose", "canary").toString());
                                        for (int i = 0; i < 8; i++) ws.send(ByteString.of(new byte[320]));
                                    } else if ("browser.media.evidence".equals(q.optString("type"))) {
                                        ws.send(Json.obj("type", "browser.media.ready", "ready", true).toString());
                                    }
                                } catch (Exception e) {
                                    throw new AssertionError(e);
                                }
                            }
                        });
                    }
                    if ("/v1/lines/line-uk/vowifi/calls/incoming/answer".equals(path)) {
                        try {
                            JSONObject body = new JSONObject(request.getBody().readUtf8());
                            return json(Json.obj("accepted", true, "code", "active", "call_id", "inc-call-1", "operation_id", body.getString("operation_id")));
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    }
                    if ("/v1/lines/line-uk/vowifi/calls/end".equals(path)) {
                        callEnded.countDown();
                        try {
                            JSONObject body = new JSONObject(request.getBody().readUtf8());
                            return json(Json.obj("accepted", true, "code", "ended", "call_id", "inc-call-1", "operation_id", body.getString("operation_id")));
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    }
                    if ("/v1/media/leases".equals(path) && "DELETE".equals(request.getMethod())) {
                        return json(new JSONObject());
                    }
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });
            gateway.start();

            store.save(Json.obj(
                "server", gateway.url("/").toString().replaceAll("/$", ""),
                "pin", Json.sha(cert.certificate().getEncoded()),
                "token", "sess-1",
                "csrf", "csrf-1",
                "available", true,
                "share", false
            ));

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
                FakeMddCoreBridge fakeBridge = new FakeMddCoreBridge();
                UsbReaderArbiter arbiter = new UsbReaderArbiter(
                    (k, r) -> new MockUsbCardTransport(k), null, null);
                arbiter.onAttached("072f:90cc:ONLINE01", "ACS ACR39U", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
                svc.setTestServices(
                    UsbPreferences.inMemory(),
                    arbiter,
                    new LocalEsimController(context, arbiter, fakeBridge, LocalEsimNotificationStore.inMemory()),
                    new LocalVowifiController(context, arbiter, fakeBridge, false)
                );

                try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
                    assertTrue(wsOpened.await(10, TimeUnit.SECONDS));
                    java.util.function.Predicate<MainActivity> homeOnlineReady = a ->
                        a.service() != null
                            && a.isStorageLoaded()
                            && svc.online()
                            && a.findViewById(R.id.gateway_status) != null
                            && ScreenshotCaptureRule.viewTextContains(a, R.id.gateway_status,
                                context.getString(R.string.gateway_online_counts, 2, 2))
                            && a.findViewById(R.id.home_line_state) != null
                            && ScreenshotCaptureRule.viewTextContains(a, R.id.home_line_state, "2")
                            && containsText(a, "UK Primary")
                            && containsText(a, "US Backup");
                    await(scene, homeOnlineReady);

                    // 1. Capture Home Online Light & Dark
                    screenshots.captureBothThemes(scene, "02_home_online", "home", R.id.home_line_state, homeOnlineReady);

                    // 2. Capture Messages Inbox Light & Dark
                    java.util.function.Predicate<MainActivity> messagesReady = a ->
                        a.service() != null
                            && svc.online()
                            && a.findViewById(R.id.message_conversation_list) != null
                            && containsText(a, "482910")
                            && containsText(a, "London Heathrow")
                            && !containsText(a, context.getString(R.string.no_conversations));
                    scene.onActivity(a -> a.openScreenForTest("messages"));
                    await(scene, messagesReady);
                    screenshots.captureBothThemes(scene, "04_messages_thread", "messages", R.id.message_conversation_list, messagesReady);

                    // 3. Start remote call and capture Calls Active Light & Dark
                    scene.onActivity(a -> {
                        a.openScreenForTest("calls");
                        try {
                            svc.begin(new CallPlan(lineUk(), "vowifi", "", Json.obj("call_id", "inc-call-1", "caller", PEER)));
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    });
                    java.util.function.Predicate<MainActivity> callsActiveReady = a ->
                        a.service() != null
                            && svc.call != null
                            && svc.call.canSendTone()
                            && a.findViewById(R.id.call_hangup) != null
                            && a.findViewById(R.id.call_mute) != null
                            && containsText(a, PEER);
                    await(scene, callsActiveReady);
                    screenshots.captureBothThemes(scene, "03_calls_active", "calls", R.id.call_hangup, callsActiveReady);

                    // Exercise remote call controls + hangup
                    scene.onActivity(a -> a.findViewById(R.id.call_mute).performClick());
                    assertTrue(svc.call.audio.muted);
                    scene.onActivity(a -> a.findViewById(R.id.call_hangup).performClick());
                    assertTrue(callEnded.await(10, TimeUnit.SECONDS));
                    await(scene, a -> svc.call == null);
                }
            } finally {
                context.unbindService(conn);
                context.stopService(new Intent(context, AgentService.class));
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
                store.clear();
            }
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

    private static void await(ActivityScenario<MainActivity> scene, java.util.function.Predicate<MainActivity> pred) {
        long deadline = SystemClock.elapsedRealtime() + 12000L;
        AtomicBoolean ok = new AtomicBoolean();
        while (!ok.get() && SystemClock.elapsedRealtime() < deadline) {
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            scene.onActivity(a -> ok.set(pred.test(a)));
            if (!ok.get()) SystemClock.sleep(100);
        }
        assertTrue("Online unified journey did not reach expected state", ok.get());
    }
}
