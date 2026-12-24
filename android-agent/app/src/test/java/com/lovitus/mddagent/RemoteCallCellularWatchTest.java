package com.lovitus.mddagent;

import android.app.Notification;

import okhttp3.mockwebserver.Dispatcher;
import okhttp3.mockwebserver.MockResponse;
import okhttp3.mockwebserver.MockWebServer;
import okhttp3.mockwebserver.RecordedRequest;
import okhttp3.tls.HandshakeCertificates;
import okhttp3.tls.HeldCertificate;
import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.lang.reflect.Field;
import java.lang.reflect.Method;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

public class RemoteCallCellularWatchTest {

    private static void setField(Object target, String name, Object value) throws Exception {
        Field f = target.getClass().getDeclaredField(name);
        f.setAccessible(true);
        f.set(target, value);
    }

    private static Object getField(Object target, String name) throws Exception {
        Field f = target.getClass().getDeclaredField(name);
        f.setAccessible(true);
        return f.get(target);
    }

    private static GatewayApi pinnedApi(MockWebServer server, HeldCertificate cert) throws Exception {
        String pin = Json.sha(cert.certificate().getEncoded());
        String origin = server.url("/").toString();
        if (origin.endsWith("/")) origin = origin.substring(0, origin.length() - 1);
        return new GatewayApi(new Endpoint(origin, pin), "test-session", "test-csrf");
    }

    private static void installTestHosts(AgentService svc) {
        svc.setMainDispatcherForTest(r -> {
            r.run();
            return true;
        });
        svc.setTileRefreshHostForTest(ctx -> {});
        svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
            @Override public boolean hasRecordAudioPermission() { return true; }
            @Override public boolean hasPostNotificationsPermission() { return true; }
            @Override public Notification buildAvailabilityNotification() { return null; }
            @Override public void startAvailabilityForeground(int id, Notification note, int type) {}
            @Override public void notifyAvailability(int id, Notification note) {}
        });
    }

    private static RemoteCall setupActiveCellularCall(AgentService svc, GatewayApi api,
                                                      String lineId, String sessionId) throws Exception {
        JSONObject line = Json.obj("id", lineId, "card_id", "card-cell-1", "name", "Cellular Line", "enabled", true);
        CallPlan plan = new CallPlan(line, "cellular", "12345", null);
        RemoteCall call = new RemoteCall(svc, api, plan, svc.io);
        NativeAudio audio = new NativeAudio(null, api, svc.loop, new NativeAudio.Events() {
            @Override public void state(int label) {}
            @Override public void ended(int label) {}
        });
        audio.markActive();
        call.audio = audio;
        call.session = sessionId;
        call.phase = "ACTIVE";
        call.submitted = true;
        call.state = UiText.of(R.string.call_request_accepted);
        setField(call, "admissionAccepted", true);
        setField(call, "starting", false);
        svc.call = call;
        return call;
    }

    private static void awaitCondition(long timeoutMs, java.util.function.BooleanSupplier cond) throws Exception {
        long deadline = System.currentTimeMillis() + timeoutMs;
        while (!cond.getAsBoolean() && System.currentTimeMillis() < deadline) {
            Thread.sleep(15);
        }
    }

    @Test
    public void cellularWatchTracksRingingActiveAndRetiresOnTerminalIdleRow() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        MockWebServer server = new MockWebServer();
        server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);

        AtomicReference<String> currentPhase = new AtomicReference<>("ringing");
        AtomicReference<String> currentCallState = new AtomicReference<>("ringing_out");
        AtomicReference<String> endedAt = new AtomicReference<>("");
        AtomicReference<String> expectedCallId = new AtomicReference<>("");
        AtomicInteger leaseDeletes = new AtomicInteger();

        server.setDispatcher(new Dispatcher() {
            @Override
            public MockResponse dispatch(RecordedRequest req) {
                String path = req.getPath();
                if ("GET".equals(req.getMethod()) && "/v1/lines/line-1/cellular/calls/status".equals(path)) {
                    JSONObject row = Json.obj(
                        "session_id", "sess-1",
                        "call_id", expectedCallId.get(),
                        "phase", currentPhase.get(),
                        "call_state", currentCallState.get()
                    );
                    return new MockResponse().setResponseCode(200)
                        .setBody(Json.obj("line_id", "line-1", "sessions", new JSONArray().put(row)).toString());
                }
                if ("GET".equals(req.getMethod()) && path.startsWith("/v1/calls?")) {
                    JSONObject rec = Json.obj(
                        "call_id", expectedCallId.get(),
                        "line_id", "line-1",
                        "transport", "cellular",
                        "status", "ended",
                        "ended_at", endedAt.get()
                    );
                    return new MockResponse().setResponseCode(200)
                        .setBody(Json.obj("calls", new JSONArray().put(rec)).toString());
                }
                if ("DELETE".equals(req.getMethod()) && "/v1/cellular/media/leases".equals(path)) {
                    leaseDeletes.incrementAndGet();
                    return new MockResponse().setResponseCode(200).setBody("{\"ok\":true}");
                }
                return new MockResponse().setResponseCode(404).setBody("{}");
            }
        });
        server.start();

        AgentService svc = new AgentService();
        GatewayApi api = pinnedApi(server, cert);
        try {
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "api", api);
            installTestHosts(svc);

            RemoteCall call = setupActiveCellularCall(svc, api, "line-1", "sess-1");
            expectedCallId.set(call.plan.id);

            // 1. ringing_out -> call_history_ringing, audio remains open.
            call.pollCellularStatusOnce();
            assertEquals(R.string.call_history_ringing, call.state.resource);
            assertFalse(call.audio.closed);
            assertSame(call, svc.call);

            // 2. active -> state_active, audio remains open.
            currentPhase.set("active");
            currentCallState.set("active");
            call.pollCellularStatusOnce();
            assertEquals(R.string.state_active, call.state.resource);
            assertFalse(call.audio.closed);
            assertSame(call, svc.call);

            // 3. Remote hangup -> call_state=idle / phase=ended -> closes audio, triggers reconcile, retires call!
            currentPhase.set("ended");
            currentCallState.set("idle");
            endedAt.set("2026-12-24T06:00:00Z");
            call.pollCellularStatusOnce();

            awaitCondition(4000L, () -> svc.call == null);
            assertTrue("Audio must close when remote cellular call becomes idle/ended", call.audio.closed);
            assertNull("Call must retire from AgentService", svc.call);
            assertEquals("TERMINAL", call.phase);
            assertEquals(R.string.call_remote_ended, svc.notice.resource);
            assertEquals(1, leaseDeletes.get());
        } finally {
            svc.onDestroy();
            api.close();
            server.shutdown();
        }
    }

    @Test
    public void cellularWatchMissingSessionChecksHistoryClosesAudioAndRetiresEvenWhenLeaseAlreadyGone() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        MockWebServer server = new MockWebServer();
        server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);

        AtomicReference<String> expectedCallId = new AtomicReference<>("");
        AtomicInteger historyCalls = new AtomicInteger();

        server.setDispatcher(new Dispatcher() {
            @Override
            public MockResponse dispatch(RecordedRequest req) {
                String path = req.getPath();
                if ("GET".equals(req.getMethod()) && "/v1/lines/line-2/cellular/calls/status".equals(path)) {
                    // Core already removed the session after remote hangup.
                    return new MockResponse().setResponseCode(200)
                        .setBody(Json.obj("line_id", "line-2", "sessions", new JSONArray()).toString());
                }
                if ("GET".equals(req.getMethod()) && path.startsWith("/v1/calls?")) {
                    historyCalls.incrementAndGet();
                    JSONObject rec = Json.obj(
                        "call_id", expectedCallId.get(),
                        "line_id", "line-2",
                        "transport", "cellular",
                        "status", "ended",
                        "ended_at", "2026-12-24T06:05:00Z"
                    );
                    return new MockResponse().setResponseCode(200)
                        .setBody(Json.obj("calls", new JSONArray().put(rec)).toString());
                }
                if ("DELETE".equals(req.getMethod()) && "/v1/cellular/media/leases".equals(path)) {
                    // Lease already torn down on server -> 404 must not block TERMINAL retirement.
                    return new MockResponse().setResponseCode(404).setBody("{\"code\":\"session_not_found\"}");
                }
                return new MockResponse().setResponseCode(404).setBody("{}");
            }
        });
        server.start();

        AgentService svc = new AgentService();
        GatewayApi api = pinnedApi(server, cert);
        try {
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "api", api);
            installTestHosts(svc);

            RemoteCall call = setupActiveCellularCall(svc, api, "line-2", "sess-gone");
            expectedCallId.set(call.plan.id);

            call.watchCellularTick();
            awaitCondition(4000L, () -> svc.call == null);

            assertTrue("Missing session must query /v1/calls", historyCalls.get() >= 1);
            assertTrue("Audio must close on confirmed remote end", call.audio.closed);
            assertNull("Call must be cleared from AgentService", svc.call);
            assertEquals("TERMINAL", call.phase);
            assertEquals(R.string.call_remote_ended, svc.notice.resource);
        } finally {
            svc.onDestroy();
            api.close();
            server.shutdown();
        }
    }

    @Test
    public void reconcileClosesOpenAudioAndRetiresCellularCallWhenHistoryConfirmsEnded() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        MockWebServer server = new MockWebServer();
        server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);

        AtomicReference<String> expectedCallId = new AtomicReference<>("");
        server.setDispatcher(new Dispatcher() {
            @Override
            public MockResponse dispatch(RecordedRequest req) {
                String path = req.getPath();
                if ("GET".equals(req.getMethod()) && "/v1/lines/line-3/cellular/calls/status".equals(path)) {
                    return new MockResponse().setResponseCode(200)
                        .setBody(Json.obj("line_id", "line-3", "sessions", new JSONArray()).toString());
                }
                if ("GET".equals(req.getMethod()) && path.startsWith("/v1/calls?")) {
                    JSONObject rec = Json.obj(
                        "call_id", expectedCallId.get(),
                        "line_id", "line-3",
                        "transport", "cellular",
                        "status", "ended",
                        "ended_at", "2026-12-24T06:10:00Z"
                    );
                    return new MockResponse().setResponseCode(200)
                        .setBody(Json.obj("calls", new JSONArray().put(rec)).toString());
                }
                if ("DELETE".equals(req.getMethod()) && "/v1/cellular/media/leases".equals(path)) {
                    return new MockResponse().setResponseCode(200).setBody("{\"ok\":true}");
                }
                return new MockResponse().setResponseCode(404).setBody("{}");
            }
        });
        server.start();

        AgentService svc = new AgentService();
        GatewayApi api = pinnedApi(server, cert);
        try {
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "api", api);
            installTestHosts(svc);

            RemoteCall call = setupActiveCellularCall(svc, api, "line-3", "sess-3");
            expectedCallId.set(call.plan.id);
            assertFalse("Audio starts open before reconcile()", call.audio.closed);

            call.reconcile();
            awaitCondition(4000L, () -> svc.call == null);

            assertTrue("reconcile() must close still-open cellular audio on ended_at history", call.audio.closed);
            assertNull(svc.call);
            assertEquals("TERMINAL", call.phase);
            assertEquals(R.string.call_remote_ended, svc.notice.resource);
        } finally {
            svc.onDestroy();
            api.close();
            server.shutdown();
        }
    }

    @Test
    public void startAndCancelCellularWatchAndStateMapping() throws Exception {
        assertEquals(R.string.call_history_dialing, RemoteCall.mapCellularCallState("dialing", "active"));
        assertEquals(R.string.call_history_ringing, RemoteCall.mapCellularCallState("ringing_out", "active"));
        assertEquals(R.string.call_history_ringing, RemoteCall.mapCellularCallState("", "ringing"));
        assertEquals(R.string.state_active, RemoteCall.mapCellularCallState("active", ""));
        assertTrue(RemoteCall.isCellularRowTerminal("idle", "active"));
        assertTrue(RemoteCall.isCellularRowTerminal("active", "ended"));
        assertTrue(RemoteCall.isCellularRowTerminal("", "terminal"));
        assertTrue(RemoteCall.isCellularRowTerminal("", "failed"));
        assertFalse(RemoteCall.isCellularRowTerminal("active", "active"));

        AgentService svc = new AgentService();
        GatewayApi api = new GatewayApi(new Endpoint("https://localhost", ""), "tok", "csrf");
        try {
            RemoteCall call = setupActiveCellularCall(svc, api, "line-4", "sess-4");
            Method startWatch = RemoteCall.class.getDeclaredMethod("startCellularWatch");
            startWatch.setAccessible(true);
            startWatch.invoke(call);

            ScheduledFuture<?> watch = (ScheduledFuture<?>) getField(call, "activeWatch");
            assertNotNull("Cellular watch must be scheduled once started", watch);
            assertFalse(watch.isCancelled());

            call.invalidate();
            assertTrue("invalidate() must cancel activeWatch", watch.isCancelled());
            assertNull(getField(call, "activeWatch"));
        } finally {
            svc.onDestroy();
            api.close();
        }
    }
}
