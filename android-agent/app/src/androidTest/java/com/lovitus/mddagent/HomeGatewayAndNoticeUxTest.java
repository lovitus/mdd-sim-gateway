package com.lovitus.mddagent;

import android.app.Dialog;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.os.IBinder;
import android.os.SystemClock;
import android.view.View;
import android.view.ViewGroup;
import android.widget.CompoundButton;
import android.widget.TextView;

import androidx.test.core.app.ActivityScenario;
import androidx.test.core.app.ApplicationProvider;
import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import org.json.JSONArray;
import org.json.JSONObject;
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
 * Instrumentation regression suite covering:
 * (a) Top-right gateway_status pill showing online line count and opening Gateway Hub Sheet
 *     (both logged-out sign-in & Settings CTA, and logged-in availability toggle).
 * (b) Dismissible operation_notice_bar manual close via operation_notice_close AND
 *     observed SMS receipt auto-clearing message_result_returned.
 * (c) Ready-first Home line sorting hiding detached card_not_present offline lines by default
 *     without showing Unavailable chips, plus neutral LineStatusView cellular_not_applicable / offline rendering.
 */
@RunWith(AndroidJUnit4.class)
public class HomeGatewayAndNoticeUxTest {
    private final Context context = ApplicationProvider.getApplicationContext();

    private static JSONObject readyVowifiOnlyLine(String id, String name, String number, String cardId) {
        JSONObject cellNa = Json.obj("ready", false,
            "facts", new JSONArray().put(Json.obj("code", "cellular_not_applicable")));
        return Json.obj(
            "id", id,
            "line_id", id,
            "name", name,
            "number", number,
            "sim", Json.obj("msisdn", number),
            "card_id", cardId,
            "enabled", true,
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", true),
                "cellular_call", cellNa,
                "vowifi_sms", Json.obj("ready", true),
                "cellular_sms", cellNa
            )
        );
    }

    private static JSONObject detachedOfflineLine(String id, String name, String cardId) {
        JSONObject missing = Json.obj("ready", false,
            "facts", new JSONArray().put(Json.obj("code", "card_not_present")));
        JSONObject missingCell = Json.obj("ready", false,
            "facts", new JSONArray()
                .put(Json.obj("code", "card_not_present"))
                .put(Json.obj("code", "cellular_not_applicable")));
        return Json.obj(
            "id", id,
            "line_id", id,
            "name", name,
            "number", "",
            "card_id", cardId,
            "enabled", true,
            "operations", Json.obj(
                "vowifi_call", missing,
                "cellular_call", missingCell,
                "vowifi_sms", missing,
                "cellular_sms", missingCell
            )
        );
    }

    @Test
    public void gatewayStatusPillShowsOnlineCountAndOpensGatewayHubSheet() throws Exception {
        ConfigStore store = new ConfigStore(context);
        store.clear();

        // Phase 1: Logged-out pill shows Connect Gateway & opens Gateway Hub login sheet (also from Settings)
        try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
            await(scene, a -> a.service() != null && a.isStorageLoaded() && a.findViewById(R.id.gateway_status) != null);
            scene.onActivity(a -> {
                assertNull("Logged-out Home must not render inline login form", a.findViewById(R.id.gateway_password));
                assertEquals(context.getString(R.string.gateway_pill_connect),
                    ((TextView) a.findViewById(R.id.gateway_status)).getText().toString());
                a.findViewById(R.id.gateway_status).performClick();
            });
            await(scene, a -> a.findGatewayHubView(R.id.gateway_server) != null
                && a.findGatewayHubView(R.id.gateway_username) != null
                && a.findGatewayHubView(R.id.gateway_password) != null
                && a.findGatewayHubView(R.id.connect_gateway) != null);
            scene.onActivity(a -> {
                Dialog d = a.gatewayHubDialog();
                if (d != null && d.isShowing()) d.dismiss();
            });
            await(scene, a -> a.gatewayHubDialog() == null);

            // Settings "Connect Core Gateway" CTA also opens Gateway Hub Sheet
            scene.onActivity(a -> a.openScreenForTest("settings"));
            await(scene, a -> a.findViewById(R.id.gateway_manage) != null);
            scene.onActivity(a -> a.findViewById(R.id.gateway_manage).performClick());
            await(scene, a -> a.findGatewayHubView(R.id.connect_gateway) != null);
        } finally {
            context.stopService(new Intent(context, AgentService.class));
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
        }

        // Phase 2: Logged-in pill displays online ready/attached count & opens live Gateway Hub Sheet
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        CountDownLatch wsOpened = new CountDownLatch(1);
        JSONArray lines = new JSONArray()
            .put(detachedOfflineLine("off-1", "Detached SIM", "8944110000000000010"))
            .put(readyVowifiOnlyLine("ready-1", "Alpha SIM", "+15550100101", "8944110000000000011"))
            .put(readyVowifiOnlyLine("ready-2", "Beta SIM", "+15550100102", "8944110000000000012"));

        try (MockWebServer gateway = new MockWebServer()) {
            gateway.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            gateway.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath();
                    if ("/api/auth/status".equals(path)) {
                        return json(Json.obj("authenticated", true, "username", "operator", "token", "sess-hub", "csrf", "csrf-hub"));
                    }
                    if ("/v1/mobile/ws".equals(path)) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, Response r) {
                                ws.send(Json.obj("type", "mobile.snapshot", "schema_version", 1, "sequence", 1,
                                    "data", Json.obj("lines", lines, "incoming_lines", new JSONArray(),
                                        "messages", new JSONArray(), "cellular_calls", new JSONArray())).toString());
                                wsOpened.countDown();
                            }
                        });
                    }
                    if ("/v1/catalog/lines".equals(path) || "/v1/lines".equals(path)) {
                        return json(Json.obj("lines", lines));
                    }
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });
            gateway.start();

            store.save(Json.obj(
                "server", gateway.url("/").toString().replaceAll("/$", ""),
                "pin", Json.sha(cert.certificate().getEncoded()),
                "token", "sess-hub",
                "csrf", "csrf-hub",
                "available", true,
                "share", false
            ));

            try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
                assertTrue(wsOpened.await(10, TimeUnit.SECONDS));
                await(scene, a -> a.service() != null && a.service().online()
                    && ScreenshotCaptureRule.viewTextContains(a, R.id.gateway_status,
                        context.getString(R.string.gateway_online_counts, 2, 2)));

                scene.onActivity(a -> a.findViewById(R.id.gateway_status).performClick());
                await(scene, a -> a.findGatewayHubView(R.id.home_availability_toggle) != null
                    && a.findGatewayHubView(R.id.home_connection_state) != null
                    && a.findGatewayHubView(R.id.home_availability_state) != null);

                scene.onActivity(a -> {
                    CompoundButton toggle = (CompoundButton) a.findGatewayHubView(R.id.home_availability_toggle);
                    assertTrue(toggle.isChecked());
                    TextView linesSummary = (TextView) a.findGatewayHubView(R.id.gateway_hub_lines_summary);
                    assertEquals(context.getString(R.string.gateway_hub_lines_summary_offline, 2, 2, 1),
                        linesSummary.getText().toString());
                    toggle.performClick();
                });

                await(scene, a -> a.service() != null && !a.service().available()
                    && a.findGatewayHubView(R.id.home_availability_state) != null
                    && ((TextView) a.findGatewayHubView(R.id.home_availability_state)).getText().toString()
                        .contains(context.getString(R.string.paused)));
            } finally {
                context.stopService(new Intent(context, AgentService.class));
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            }
        } finally {
            store.clear();
        }
    }

    @Test
    public void operationNoticeDismissButtonAndObservedSmsReceiptClearNotice() throws Exception {
        ConfigStore store = new ConfigStore(context);
        store.clear();

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        CountDownLatch wsOpened = new CountDownLatch(1);
        AtomicReference<WebSocket> socketRef = new AtomicReference<>();
        AtomicReference<String> lastSentMsgId = new AtomicReference<>("");
        JSONObject line = readyVowifiOnlyLine("line-1", "Notice SIM", "+15550100201", "8944110000000000021");

        try (MockWebServer gateway = new MockWebServer()) {
            gateway.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            gateway.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath();
                    if ("/api/auth/status".equals(path)) {
                        return json(Json.obj("authenticated", true, "username", "operator", "token", "sess-notice", "csrf", "csrf-notice"));
                    }
                    if ("/v1/mobile/ws".equals(path)) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, Response r) {
                                socketRef.set(ws);
                                ws.send(Json.obj("type", "mobile.snapshot", "schema_version", 1, "sequence", 1,
                                    "data", Json.obj("lines", new JSONArray().put(line), "incoming_lines", new JSONArray(),
                                        "messages", new JSONArray(), "cellular_calls", new JSONArray())).toString());
                                wsOpened.countDown();
                            }
                        });
                    }
                    if ("/v1/catalog/lines/line-1".equals(path) || "/v1/lines/line-1".equals(path)) {
                        return json(line);
                    }
                    if ("/v1/lines/line-1/vowifi/messages/send".equals(path)) {
                        try {
                            JSONObject body = new JSONObject(request.getBody().readUtf8());
                            String msgId = body.getString("message_id");
                            lastSentMsgId.set(msgId);
                            return json(Json.obj("accepted", true, "code", "sent",
                                "message_id", msgId, "operation_id", body.getString("operation_id")));
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    }
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });
            gateway.start();

            store.save(Json.obj(
                "server", gateway.url("/").toString().replaceAll("/$", ""),
                "pin", Json.sha(cert.certificate().getEncoded()),
                "token", "sess-notice",
                "csrf", "csrf-notice",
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
                try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
                    assertTrue(wsOpened.await(10, TimeUnit.SECONDS));
                    await(scene, a -> a.service() != null && svc.online());

                    // 1. Manual dismiss via R.id.operation_notice_close
                    scene.onActivity(a -> {
                        try {
                            svc.sendSMS(line, "vowifi", "+15550100991", "manual dismiss test");
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    });
                    await(scene, a -> a.findViewById(R.id.operation_notice_bar).getVisibility() == View.VISIBLE
                        && ScreenshotCaptureRule.viewTextContains(a, R.id.operation_notice,
                            context.getString(R.string.message_result_returned)));

                    scene.onActivity(a -> a.findViewById(R.id.operation_notice_close).performClick());
                    await(scene, a -> a.findViewById(R.id.operation_notice_bar).getVisibility() == View.GONE
                        && svc.notice.empty());

                    // 2. Auto-clear message_result_returned upon observed SMS delivery receipt
                    lastSentMsgId.set("");
                    scene.onActivity(a -> {
                        try {
                            svc.sendSMS(line, "vowifi", "+15550100992", "observed receipt auto-clear test");
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    });
                    await(scene, a -> !lastSentMsgId.get().isEmpty()
                        && a.findViewById(R.id.operation_notice_bar).getVisibility() == View.VISIBLE
                        && ScreenshotCaptureRule.viewTextContains(a, R.id.operation_notice,
                            context.getString(R.string.message_result_returned)));

                    String observedId = lastSentMsgId.get();
                    JSONObject receipt = Json.obj(
                        "line_id", "line-1",
                        "transport", "vowifi",
                        "message_id", observedId,
                        "event_id", "evt-delivery-" + observedId,
                        "kind", "delivery",
                        "state", "delivered",
                        "observed_at", "2026-12-24T06:00:00Z",
                        "received_at", "2026-12-24T06:00:01Z"
                    );
                    assertTrue(socketRef.get().send(Json.obj(
                        "type", "mobile.snapshot",
                        "schema_version", 1,
                        "sequence", 2,
                        "data", Json.obj(
                            "lines", new JSONArray().put(line),
                            "incoming_lines", new JSONArray(),
                            "messages", new JSONArray().put(receipt),
                            "cellular_calls", new JSONArray()
                        )
                    ).toString()));

                    long clearStart = SystemClock.elapsedRealtime();
                    await(scene, a -> a.findViewById(R.id.operation_notice_bar).getVisibility() == View.GONE
                        && svc.notice.empty());
                    assertTrue("Observed SMS receipt must clear notice promptly before the 8s fallback timer",
                        SystemClock.elapsedRealtime() - clearStart < 5000L);
                }
            } finally {
                context.unbindService(conn);
                context.stopService(new Intent(context, AgentService.class));
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            }
        } finally {
            store.clear();
        }
    }

    @Test
    public void homeDisplaysReadyLinesAheadOfDetachedOfflineLinesWithoutUnavailableChips() throws Exception {
        // Also verify LineStatusView neutral styling for cellular_not_applicable and detached card_not_present
        InstrumentationRegistry.getInstrumentation().runOnMainSync(() -> {
            JSONObject vowifiOnly = readyVowifiOnlyLine("ready-1", "Ready Alpha", "+15550100301", "8944110000000000031");
            LineStatusView readyView = new LineStatusView(context);
            readyView.bind(vowifiOnly, true, false);
            TextView cell = readyView.findViewById(R.id.line_cellular_state);
            assertTrue("cellular_not_applicable must render as Cellular · Off",
                cell.getText().toString().contains(context.getString(R.string.route_disabled)));
            assertEquals("cellular_not_applicable must use neutral muted color, not error red",
                UiLabels.routeColor(R.string.route_disabled), cell.getCurrentTextColor());

            JSONObject detached = detachedOfflineLine("off-1", "Offline One", "8944110000000000030");
            LineStatusView offlineView = new LineStatusView(context);
            offlineView.bind(detached, true, false);
            TextView summary = offlineView.findViewById(R.id.line_availability_summary);
            assertEquals("Detached offline card must badge as Offline, not Unavailable",
                context.getString(R.string.route_offline), summary.getText().toString());
            assertEquals(UiLabels.routeColor(R.string.route_offline), summary.getCurrentTextColor());
        });

        ConfigStore store = new ConfigStore(context);
        store.clear();
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        CountDownLatch wsOpened = new CountDownLatch(1);
        // Deliberately place detached offline lines BEFORE ready lines in snapshot order
        JSONArray lines = new JSONArray()
            .put(detachedOfflineLine("off-1", "Offline One", "8944110000000000040"))
            .put(detachedOfflineLine("off-2", "Offline Two", "8944110000000000041"))
            .put(readyVowifiOnlyLine("ready-1", "Ready Alpha", "+15550100401", "8944110000000000042"))
            .put(readyVowifiOnlyLine("ready-2", "Ready Beta", "+15550100402", "8944110000000000043"));

        try (MockWebServer gateway = new MockWebServer()) {
            gateway.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            gateway.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath();
                    if ("/api/auth/status".equals(path)) {
                        return json(Json.obj("authenticated", true, "username", "operator", "token", "sess-sort", "csrf", "csrf-sort"));
                    }
                    if ("/v1/mobile/ws".equals(path)) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, Response r) {
                                ws.send(Json.obj("type", "mobile.snapshot", "schema_version", 1, "sequence", 1,
                                    "data", Json.obj("lines", lines, "incoming_lines", new JSONArray(),
                                        "messages", new JSONArray(), "cellular_calls", new JSONArray())).toString());
                                wsOpened.countDown();
                            }
                        });
                    }
                    if ("/v1/catalog/lines".equals(path) || "/v1/lines".equals(path)) {
                        return json(Json.obj("lines", lines));
                    }
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });
            gateway.start();

            store.save(Json.obj(
                "server", gateway.url("/").toString().replaceAll("/$", ""),
                "pin", Json.sha(cert.certificate().getEncoded()),
                "token", "sess-sort",
                "csrf", "csrf-sort",
                "available", true,
                "share", false
            ));

            try (ActivityScenario<MainActivity> scene = ActivityScenario.launch(MainActivity.class)) {
                assertTrue(wsOpened.await(10, TimeUnit.SECONDS));
                await(scene, a -> a.service() != null && a.service().online()
                    && containsText(a, "Ready Alpha")
                    && containsText(a, "Ready Beta")
                    && a.findViewById(R.id.home_offline_lines_toggle) != null);

                scene.onActivity(a -> {
                    assertEquals(context.getString(R.string.home_ready_lines_with_offline, 2, 2, 2, 2),
                        ((TextView) a.findViewById(R.id.home_line_state)).getText().toString());
                    assertFalse("Detached offline lines must be hidden by default", containsText(a, "Offline One"));
                    assertFalse("Detached offline lines must be hidden by default", containsText(a, "Offline Two"));
                    assertFalse("Home must not show Unavailable chips for detached offline cards",
                        containsText(a, context.getString(R.string.route_unavailable)));
                    TextView toggle = a.findViewById(R.id.home_offline_lines_toggle);
                    assertEquals(context.getString(R.string.home_show_offline_cards, 2), toggle.getText().toString());
                    toggle.performClick();
                });

                await(scene, a -> containsText(a, "Offline One") && containsText(a, "Offline Two"));
                scene.onActivity(a -> {
                    TextView toggle = a.findViewById(R.id.home_offline_lines_toggle);
                    assertEquals(context.getString(R.string.home_hide_offline_cards, 2), toggle.getText().toString());
                    assertFalse("Expanded detached cards must badge as neutral Offline, not Unavailable",
                        containsText(a, context.getString(R.string.route_unavailable)));
                    assertTrue(containsText(a, context.getString(R.string.route_offline)));
                });
            } finally {
                context.stopService(new Intent(context, AgentService.class));
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            }
        } finally {
            store.clear();
        }
    }

    @Test
    public void interiorMessageDeliveryUpdateAndTailLineChangesInvalidateFingerprints() throws Exception {
        // 1. Interior message delivery_state / state updates must change MessagesFragment.messageArrayFingerprint
        JSONArray msgs = new JSONArray();
        for (int i = 0; i < 5; i++) {
            msgs.put(Json.obj(
                "event_id", "evt-" + i,
                "message_id", "msg-" + i,
                "kind", "submitted",
                "direction", "out",
                "state", "submitted",
                "delivery_state", "pending",
                "observed_at", "2026-12-24T06:00:0" + i + "Z",
                "body", "Synthetic message " + i
            ));
        }
        String fpInitial = com.lovitus.mddagent.ui.messages.MessagesFragment.messageArrayFingerprint(msgs);
        String fpRepeat = com.lovitus.mddagent.ui.messages.MessagesFragment.messageArrayFingerprint(msgs);
        assertEquals("Identical messages array must produce stable fingerprint", fpInitial, fpRepeat);

        msgs.getJSONObject(2).put("delivery_state", "delivered");
        String fpInteriorDelivered = com.lovitus.mddagent.ui.messages.MessagesFragment.messageArrayFingerprint(msgs);
        assertNotEquals("Interior delivery_state change must invalidate fingerprint", fpInitial, fpInteriorDelivered);

        msgs.getJSONObject(2).put("state", "failed");
        String fpInteriorFailed = com.lovitus.mddagent.ui.messages.MessagesFragment.messageArrayFingerprint(msgs);
        assertNotEquals("Interior state change must invalidate fingerprint", fpInteriorDelivered, fpInteriorFailed);

        // Same-length body content change must also invalidate fingerprint
        String origBody = msgs.getJSONObject(2).getString("body");
        String sameLenBody = "Synthetic message X";
        assertEquals(origBody.length(), sameLenBody.length());
        msgs.getJSONObject(2).put("body", sameLenBody);
        String fpSameLenBody = com.lovitus.mddagent.ui.messages.MessagesFragment.messageArrayFingerprint(msgs);
        assertNotEquals("Same-length body content change must invalidate fingerprint", fpInteriorFailed, fpSameLenBody);

        // 2. HomeFragment.computeQuickSimsSignature must reflect counts and tail changes beyond 6 ready / 4 active
        java.util.List<JSONObject> ready = new java.util.ArrayList<>();
        for (int i = 0; i < 7; i++) {
            ready.add(readyVowifiOnlyLine("r-" + i, "Ready " + i, "+1555010050" + i, "894411000000000005" + i));
        }
        java.util.List<JSONObject> active = new java.util.ArrayList<>();
        for (int i = 0; i < 5; i++) {
            active.add(Json.obj(
                "id", "a-" + i,
                "name", "Active " + i,
                "card_id", "894411000000000006" + i,
                "enabled", true,
                "operations", Json.obj(
                    "vowifi_call", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "registering"))),
                    "cellular_call", Json.obj("ready", false),
                    "vowifi_sms", Json.obj("ready", false),
                    "cellular_sms", Json.obj("ready", false)
                )
            ));
        }
        java.util.List<JSONObject> offline = java.util.Collections.singletonList(
            detachedOfflineLine("o-0", "Offline 0", "8944110000000000070"));

        String sigBase = com.lovitus.mddagent.ui.home.HomeFragment.computeQuickSimsSignature(
            ready, active, offline, null, true, false);
        assertEquals(sigBase, com.lovitus.mddagent.ui.home.HomeFragment.computeQuickSimsSignature(
            ready, active, offline, null, true, false));

        // Mutate tail ready line at index 6 (beyond MAX_READY_REMOTE_CHIPS=6)
        ready.get(6).getJSONObject("operations").put("cellular_call", Json.obj("ready", true));
        String sigTailReadyChanged = com.lovitus.mddagent.ui.home.HomeFragment.computeQuickSimsSignature(
            ready, active, offline, null, true, false);
        assertNotEquals("Tail ready line status change beyond prefix 6 must invalidate signature",
            sigBase, sigTailReadyChanged);

        // Add an 8th ready line (count change beyond prefix 6)
        ready.add(readyVowifiOnlyLine("r-7", "Ready 7", "+15550100507", "8944110000000000057"));
        String sigReadyCountChanged = com.lovitus.mddagent.ui.home.HomeFragment.computeQuickSimsSignature(
            ready, active, offline, null, true, false);
        assertNotEquals("Ready line count change beyond prefix 6 must invalidate signature",
            sigTailReadyChanged, sigReadyCountChanged);

        // Mutate tail active non-ready line at index 4 (beyond MAX_ACTIVE_NON_READY_CHIPS=4)
        active.get(4).getJSONObject("operations").put("vowifi_call", Json.obj("ready", false));
        String sigTailActiveChanged = com.lovitus.mddagent.ui.home.HomeFragment.computeQuickSimsSignature(
            ready, active, offline, null, true, false);
        assertNotEquals("Tail active line status change beyond prefix 4 must invalidate signature",
            sigReadyCountChanged, sigTailActiveChanged);
    }

    private static MockResponse json(JSONObject body) {
        return new MockResponse().setHeader("Content-Type", "application/json").setBody(body.toString());
    }

    private static boolean containsText(MainActivity a, String needle) {
        return containsTextInView(a.getWindow().getDecorView(), needle);
    }

    private static boolean containsTextInView(View view, String needle) {
        if (view instanceof TextView && ((TextView) view).getText().toString().contains(needle)) return true;
        if (view instanceof ViewGroup) {
            ViewGroup vg = (ViewGroup) view;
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
        assertTrue("Expected Home/Gateway/Notice UI state not reached", ok.get());
    }
}
