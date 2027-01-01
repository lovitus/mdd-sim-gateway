package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.UnreadAttentionStore;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.lang.reflect.Field;
import java.time.Instant;
import java.util.Arrays;
import java.util.HashSet;
import java.util.Iterator;
import java.util.Set;
import java.util.concurrent.BlockingQueue;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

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
 * Phase 1B Android end-to-end wire tests covering all 6 Core {@code hosted-telephony-v1}
 * JSON envelopes, strict fence verification, {@code operation_id} idempotency, withdrawal
 * on toggle-off/disconnect, durable outbox ACK & echo suppression, and client-side
 * {@code hosted_lines[]} projection + {@link MessageJournal} confirmation.
 */
public class Phase1BHostedWireTest {

    private static final String CARD_HOSTED = "8944110000000002420";
    private static final String LINE_HOSTED = "hosted-" + CARD_HOSTED;
    private static final String READER = "072f:90cc:HOSTED1B";
    private static final String AGENT_ID = "android-hosted-1b";
    private static final String AGENT_TOKEN = "tok-hosted-1b-1234567890123456789012345678";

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

    private static void assertOnlyAllowedKeys(JSONObject obj, String... allowed) {
        Set<String> allowSet = new HashSet<>(Arrays.asList(allowed));
        Iterator<String> it = obj.keys();
        while (it.hasNext()) {
            String key = it.next();
            assertTrue("Unexpected unknown JSON key (Core DisallowUnknownFields): " + key,
                allowSet.contains(key));
        }
    }

    private static JSONObject pollKind(BlockingQueue<JSONObject> queue, String kind, long timeoutSec)
            throws InterruptedException {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(timeoutSec);
        while (System.nanoTime() < deadline) {
            long remMs = Math.max(1L, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime()));
            JSONObject env = queue.poll(Math.min(200L, remMs), TimeUnit.MILLISECONDS);
            if (env != null && kind.equals(env.optString("kind"))) {
                return env;
            }
        }
        return null;
    }

    private static final class TestBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicReference<JSONObject> nextSmsResp = new AtomicReference<>(Json.obj("ok", true));
        final AtomicInteger smsCalls = new AtomicInteger();
        final AtomicInteger nextHandle = new AtomicInteger(10);
        volatile com.lovitus.mddagent.nativebridge.MddCoreBridge.EventCallbacks events;

        @Override public long initRuntime(com.lovitus.mddagent.nativebridge.MddCoreBridge.ApduCallbacks apdu,
                                          com.lovitus.mddagent.nativebridge.MddCoreBridge.AudioCallbacks audio,
                                          com.lovitus.mddagent.nativebridge.MddCoreBridge.EventCallbacks events,
                                          com.lovitus.mddagent.nativebridge.MddCoreBridge.DnsCallbacks dns,
                                          String dnsServersJson) {
            this.events = events;
            return nextHandle.incrementAndGet();
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) {
            return Json.obj("iccid", CARD_HOSTED, "imsi", "234300123456789", "mcc", "234", "mnc", "30",
                "msisdn", "+10005550123", "ef_spn", "TestSim").toString();
        }
        @Override public String esimListProfiles(long handle) { return "{\"profiles\":[]}"; }
        @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }
        @Override public String esimSetNickname(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
        @Override public String esimListNotifications(long handle) { return "{\"notifications\":[]}"; }
        @Override public String esimReplayNotification(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String esimRemoveNotification(long handle, long seq) { return "{\"ok\":true}"; }
        @Override public String esimDownloadProfile(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String vowifiRegister(long handle, String cfgJson) {
            return Json.obj("ok", true, "status", Json.obj("state", "registered", "code", "ims_200",
                "tunnel_ready", true, "ims_registered", true, "voice_available", true,
                "messaging_available", true, "local_ip", "10.88.0.2")).toString();
        }
        @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiStatus(long handle) {
            return Json.obj("state", "registered", "code", "ims_200", "tunnel_ready", true,
                "ims_registered", true, "voice_available", true, "messaging_available", true).toString();
        }
        @Override public String vowifiDial(long handle, String callId, String callee) {
            return Json.obj("ok", true, "call_id", callId).toString();
        }
        @Override public String vowifiAnswer(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) {
            smsCalls.incrementAndGet();
            return nextSmsResp.get().toString();
        }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
    }

    private static final class TestTransport implements UsbReaderArbiter.CardTransport {
        private volatile boolean closed;
        @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
        @Override public long getInsertionGeneration() { return 4L; }
        @Override public boolean isClosed() { return closed; }
        @Override public void status() {}
        @Override public void close() { closed = true; }
    }

    private static final class NoopScheduler implements LocalVowifiController.ReconnectScheduler {
        @Override public long nowMs() { return 1_700_000_000_000L; }
        @Override public Cancellable schedule(long delayMs, Runnable task) { return () -> {}; }
        @Override public void shutdown() {}
    }

    private static LocalVowifiController newRegisteredController(TestBridge bridge,
                                                                 LocalInboundSmsOutboxStore outbox) throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new TestTransport(), null, null);
        arbiter.onAttached(READER, "Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(),
            LocalProxyPoolStore.inMemory(), new NoopScheduler(), null, null, outbox);
        ctrl.register(READER, null);
        return ctrl;
    }

    @Test
    public void hostedLineReportPublishRefreshAckConflictAndWithdrawal() throws Exception {
        TestBridge bridge = new TestBridge();
        LocalInboundSmsOutboxStore outbox = LocalInboundSmsOutboxStore.inMemory();
        LocalVowifiController ctrl = newRegisteredController(bridge, outbox);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> frames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> peer = new AtomicReference<>();
        CountDownLatch wsClosed = new CountDownLatch(1);
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .setHeader("X-MDD-Agent-Features", "hosted-telephony-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject o = new JSONObject(text);
                            peer.set(ws);
                            frames.add(o);
                            if ("hello".equals(o.optString("kind"))) {
                                ws.send("{\"kind\":\"hello_ack\"}");
                            }
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) {
                        ws.close(code, reason);
                        wsClosed.countDown();
                    }
                    @Override public void onClosed(WebSocket ws, int code, String reason) {
                        wsClosed.countDown();
                    }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-1b", "csrf-1b");
            AgentService svc = new AgentService();
            try {
                svc.setMainDispatcherForTest(r -> { r.run(); return true; });
                svc.setTileRefreshHostForTest(ctx -> {});
                svc.setHostedRefreshIntervalMsForTest(80L);
                setField(svc, "api", api);
                setField(svc, "available", true);
                setField(svc, "online", true);
                setField(svc, "sharing", false);
                setField(svc, "publishLocalLines", false);
                setField(svc, "localVowifi", ctrl);
                setField(svc, "config", Json.obj(
                    "token", "sess-1b",
                    "agent_id", AGENT_ID,
                    "agent_token", AGENT_TOKEN,
                    "host_label", "Phone-Lab"
                ));

                svc.setPublishLocalLines(true);
                assertNull("ZERO ReaderHub in (false, true)", getField(svc, "hub"));

                JSONObject reportEnv = pollKind(frames, "hosted_line_report", 5);
                assertNotNull("Expected immediate hosted_line_report on hello_ack", reportEnv);
                assertOnlyAllowedKeys(reportEnv, "kind", "hosted_line_report");
                assertFalse("hosted_line_report MUST NOT set request_id", reportEnv.has("request_id"));
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                assertOnlyAllowedKeys(report, "schema_version", "process_generation", "publication_revision", "lines");
                assertEquals(1, report.getInt("schema_version"));
                assertEquals(svc.processGeneration(), report.getString("process_generation"));
                long firstRev = report.getLong("publication_revision");
                assertTrue(firstRev > 0L);

                JSONArray lines = report.getJSONArray("lines");
                assertEquals(1, lines.length());
                JSONObject fact = lines.getJSONObject(0);
                assertOnlyAllowedKeys(fact,
                    "line_id", "card_id", "provider_kind", "runtime_id", "runtime_generation",
                    "reader_ownership_generation", "sim_session_generation", "publication_revision",
                    "display_name", "msisdn", "host_label", "presence_state", "sms_ready",
                    "voice_ready", "blocking_reason", "ttl_seconds");
                assertEquals(LINE_HOSTED, fact.getString("line_id"));
                assertEquals(CARD_HOSTED, fact.getString("card_id"));
                assertEquals("android_local_vowifi", fact.getString("provider_kind"));
                assertTrue(fact.getString("runtime_id").startsWith("android-rt-"));
                assertFalse(fact.getString("runtime_generation").isEmpty());
                assertEquals(1L, fact.getLong("reader_ownership_generation"));
                assertEquals(4L, fact.getLong("sim_session_generation"));
                assertEquals(firstRev, fact.getLong("publication_revision"));
                assertEquals("TestSim", fact.getString("display_name"));
                assertEquals("+10005550123", fact.getString("msisdn"));
                assertEquals("Phone-Lab", fact.getString("host_label"));
                assertEquals("ready", fact.getString("presence_state"));
                assertTrue(fact.getBoolean("sms_ready"));
                assertEquals(HostedTelephonyWire.DEFAULT_TTL_SECONDS, fact.getInt("ttl_seconds"));

                // Verify periodic heartbeat refreshes with SAME publication_revision when unchanged.
                JSONObject heartbeatEnv = pollKind(frames, "hosted_line_report", 3);
                assertNotNull("Expected periodic hosted_line_report heartbeat", heartbeatEnv);
                assertEquals("Unchanged heartbeat must keep publication_revision stable",
                    firstRev, heartbeatEnv.getJSONObject("hosted_line_report").getLong("publication_revision"));

                // Core sends hosted_line_ack with conflict quarantine -> surfaced cleanly.
                peer.get().send(Json.obj("kind", "hosted_line_ack", "hosted_line_ack", Json.obj(
                    "schema_version", 1,
                    "process_generation", svc.processGeneration(),
                    "publication_revision", firstRev,
                    "accepted", true,
                    "ttl_seconds", 15,
                    "lines", new JSONArray().put(Json.obj(
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "runtime_id", fact.getString("runtime_id"),
                        "accepted", true,
                        "presence_state", "conflict",
                        "code", "card_identity_ambiguous",
                        "ttl_seconds", 15
                    ))
                )).toString());
                long waitUntil = System.nanoTime() + TimeUnit.SECONDS.toNanos(3);
                while (!svc.hasHostedLineProblem() && System.nanoTime() < waitUntil) {
                    Thread.sleep(15);
                }
                assertTrue(svc.hasHostedLineProblem());
                assertTrue(svc.hostedLineAckStatus().hasConflict);
                assertEquals("card_identity_ambiguous", svc.hostedLineAckStatus().primaryProblemCode);

                // Core sends hosted_line_ack with managed_ownership_conflict rejection -> surfaced cleanly.
                peer.get().send(Json.obj("kind", "hosted_line_ack", "hosted_line_ack", Json.obj(
                    "schema_version", 1,
                    "process_generation", svc.processGeneration(),
                    "publication_revision", firstRev + 1,
                    "accepted", true,
                    "ttl_seconds", 15,
                    "lines", new JSONArray().put(Json.obj(
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "runtime_id", fact.getString("runtime_id"),
                        "accepted", false,
                        "presence_state", "rejected",
                        "code", "managed_ownership_conflict",
                        "ttl_seconds", 15
                    ))
                )).toString());
                waitUntil = System.nanoTime() + TimeUnit.SECONDS.toNanos(3);
                while (System.nanoTime() < waitUntil
                        && (svc.hostedLineAckStatus() == null || !svc.hostedLineAckStatus().hasRejection)) {
                    Thread.sleep(15);
                }
                assertTrue(svc.hostedLineAckStatus().hasRejection);
                assertEquals("managed_ownership_conflict", svc.hostedLineAckStatus().primaryProblemCode);

                // Toggle OFF publishLocalLines -> explicit withdrawal (lines: [], bumped rev) BEFORE WS close!
                frames.clear();
                svc.setPublishLocalLines(false);
                JSONObject withdrawEnv = null;
                long wDeadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(4);
                while (System.nanoTime() < wDeadline) {
                    JSONObject cand = pollKind(frames, "hosted_line_report", 1);
                    if (cand != null && cand.getJSONObject("hosted_line_report").getJSONArray("lines").length() == 0) {
                        withdrawEnv = cand;
                        break;
                    }
                }
                assertNotNull("Expected explicit lines:[] withdrawal before closing /v1/agent/ws", withdrawEnv);
                assertTrue("Withdrawal must bump publication_revision",
                    withdrawEnv.getJSONObject("hosted_line_report").getLong("publication_revision") > firstRev);
                assertTrue("WebSocket should close cleanly after withdrawal", wsClosed.await(3, TimeUnit.SECONDS));
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
            }
        }
    }

    @Test
    public void telephonyRequestObserveStatusSendSmsStaleFenceAndIdempotency() throws Exception {
        TestBridge bridge = new TestBridge();
        LocalInboundSmsOutboxStore outbox = LocalInboundSmsOutboxStore.inMemory();
        LocalVowifiController ctrl = newRegisteredController(bridge, outbox);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> frames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> peer = new AtomicReference<>();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .setHeader("X-MDD-Agent-Features", "hosted-telephony-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject o = new JSONObject(text);
                            peer.set(ws);
                            frames.add(o);
                            if ("hello".equals(o.optString("kind"))) {
                                ws.send("{\"kind\":\"hello_ack\"}");
                            }
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-1b-tel", "csrf-1b-tel");
            AgentService svc = new AgentService();
            try {
                svc.setMainDispatcherForTest(r -> { r.run(); return true; });
                svc.setTileRefreshHostForTest(ctx -> {});
                svc.setHostedRefreshIntervalMsForTest(60_000L);
                setField(svc, "api", api);
                setField(svc, "available", true);
                setField(svc, "online", true);
                setField(svc, "sharing", false);
                setField(svc, "publishLocalLines", false);
                setField(svc, "localVowifi", ctrl);
                setField(svc, "config", Json.obj(
                    "token", "sess-1b-tel",
                    "agent_id", AGENT_ID,
                    "agent_token", AGENT_TOKEN
                ));

                svc.setPublishLocalLines(true);
                JSONObject reportEnv = pollKind(frames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject validFence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", report.getString("process_generation"),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", CARD_HOSTED,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. observe_status with exact fence -> accepted: true, presence_state: "ready", sms_ready: true.
                peer.get().send(Json.obj(
                    "kind", "telephony_request",
                    "request_id", "req-obs-1",
                    "telephony_request", Json.obj(
                        "schema_version", 1,
                        "operation_id", "op-obs-1",
                        "action", "observe_status",
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "fence", validFence
                    )
                ).toString());
                JSONObject obsEnv = pollKind(frames, "telephony_response", 5);
                assertNotNull(obsEnv);
                assertOnlyAllowedKeys(obsEnv, "kind", "request_id", "telephony_response");
                assertEquals("req-obs-1", obsEnv.getString("request_id"));
                JSONObject obsResp = obsEnv.getJSONObject("telephony_response");
                assertOnlyAllowedKeys(obsResp,
                    "schema_version", "request_id", "operation_id", "action", "line_id", "card_id",
                    "fence", "accepted", "sms_result", "presence_state", "sms_ready", "voice_ready", "blocking_reason", "failure");
                assertTrue(obsResp.getBoolean("accepted"));
                assertEquals("req-obs-1", obsResp.getString("request_id"));
                assertEquals("op-obs-1", obsResp.getString("operation_id"));
                assertEquals("observe_status", obsResp.getString("action"));
                assertEquals("ready", obsResp.getString("presence_state"));
                assertTrue(obsResp.getBoolean("sms_ready"));
                assertEquals(validFence.toString(), obsResp.getJSONObject("fence").toString());

                // 2. Stale fence (wrong sim_session_generation) -> conflict/generation_mismatch, ZERO JNI calls,
                //    AND echoes req.fence verbatim for Core ValidateFor!
                JSONObject staleFence = new JSONObject(validFence.toString());
                staleFence.put("sim_session_generation", 999L);
                peer.get().send(Json.obj(
                    "kind", "telephony_request",
                    "request_id", "req-stale-1",
                    "telephony_request", Json.obj(
                        "schema_version", 1,
                        "operation_id", "op-stale-1",
                        "action", "send_sms",
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "fence", staleFence,
                        "message_id", "msg-stale-1",
                        "recipient", "+10005550199",
                        "body", "stale attempt"
                    )
                ).toString());
                JSONObject staleEnv = pollKind(frames, "telephony_response", 5);
                assertNotNull(staleEnv);
                JSONObject staleResp = staleEnv.getJSONObject("telephony_response");
                assertFalse(staleResp.getBoolean("accepted"));
                assertEquals("req-stale-1", staleResp.getString("request_id"));
                assertEquals(999L, staleResp.getJSONObject("fence").getLong("sim_session_generation"));
                assertEquals("conflict", staleResp.getJSONObject("failure").getString("kind"));
                assertEquals("generation_mismatch", staleResp.getJSONObject("failure").getString("code"));
                assertEquals("Stale fence MUST NOT invoke carrier JNI", 0, bridge.smsCalls.get());

                // 3. Valid send_sms (2-part success with possibly_dispatched=true) -> accepted: true + parts[]!
                bridge.nextSmsResp.set(Json.obj(
                    "ok", true,
                    "message_id", "msg-out-1",
                    "operation_id", "op-send-1",
                    "outcome", Json.obj(
                        "message_id", "msg-out-1",
                        "parts_submitted", 2,
                        "parts_total", 2,
                        "state", "submitted",
                        "delivery_state", "submitted",
                        "partial_failure", false,
                        "possibly_dispatched", true
                    )
                ));
                peer.get().send(Json.obj(
                    "kind", "telephony_request",
                    "request_id", "req-sms-1",
                    "telephony_request", Json.obj(
                        "schema_version", 1,
                        "operation_id", "op-send-1",
                        "action", "send_sms",
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "fence", validFence,
                        "principal_id", "owner",
                        "message_id", "msg-out-1",
                        "recipient", "+10005550199",
                        "body", "hello hosted sms"
                    )
                ).toString());
                JSONObject smsEnv = pollKind(frames, "telephony_response", 5);
                assertNotNull(smsEnv);
                assertEquals("req-sms-1", smsEnv.getString("request_id"));
                JSONObject smsResp = smsEnv.getJSONObject("telephony_response");
                assertTrue(smsResp.getBoolean("accepted"));
                assertFalse(smsResp.has("failure"));
                JSONObject smsRes = smsResp.getJSONObject("sms_result");
                assertOnlyAllowedKeys(smsRes,
                    "operation_id", "message_id", "parts_submitted", "parts_total",
                    "partial_failure", "possibly_dispatched", "delivery_state",
                    "error_code", "reason", "parts");
                assertEquals("op-send-1", smsRes.getString("operation_id"));
                assertEquals("msg-out-1", smsRes.getString("message_id"));
                assertEquals(2, smsRes.getInt("parts_submitted"));
                assertEquals(2, smsRes.getInt("parts_total"));
                assertTrue(smsRes.getBoolean("possibly_dispatched"));
                assertEquals("submitted", smsRes.getString("delivery_state"));
                assertEquals(2, smsRes.getJSONArray("parts").length());
                assertEquals(0, smsRes.getJSONArray("parts").getJSONObject(0).getInt("part_index"));
                assertEquals(1, smsRes.getJSONArray("parts").getJSONObject(1).getInt("part_index"));
                assertEquals(1, bridge.smsCalls.get());

                // 4. Duplicate operation_id replay (new request_id) -> returns durable receipt, ZERO extra JNI!
                peer.get().send(Json.obj(
                    "kind", "telephony_request",
                    "request_id", "req-sms-1-retry",
                    "telephony_request", Json.obj(
                        "schema_version", 1,
                        "operation_id", "op-send-1",
                        "action", "send_sms",
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "fence", validFence,
                        "message_id", "msg-out-1",
                        "recipient", "+10005550199",
                        "body", "hello hosted sms"
                    )
                ).toString());
                JSONObject replayEnv = pollKind(frames, "telephony_response", 5);
                assertNotNull(replayEnv);
                assertEquals("req-sms-1-retry", replayEnv.getString("request_id"));
                assertTrue(replayEnv.getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals(2, replayEnv.getJSONObject("telephony_response")
                    .getJSONObject("sms_result").getInt("parts_submitted"));
                assertEquals("Replay of same operation_id MUST NOT re-invoke JNI", 1, bridge.smsCalls.get());

                // 5. Same operation_id reused with DIFFERENT body -> conflict/operation_id_reused!
                peer.get().send(Json.obj(
                    "kind", "telephony_request",
                    "request_id", "req-sms-1-reuse",
                    "telephony_request", Json.obj(
                        "schema_version", 1,
                        "operation_id", "op-send-1",
                        "action", "send_sms",
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "fence", validFence,
                        "message_id", "msg-out-1",
                        "recipient", "+10005550199",
                        "body", "tampered body"
                    )
                ).toString());
                JSONObject reuseEnv = pollKind(frames, "telephony_response", 5);
                assertNotNull(reuseEnv);
                assertFalse(reuseEnv.getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("operation_id_reused", reuseEnv.getJSONObject("telephony_response")
                    .getJSONObject("failure").getString("code"));
                assertEquals(1, bridge.smsCalls.get());

                // 6. Partial multipart failure -> accepted: false, partial_failure: true, possibly_dispatched: true!
                bridge.nextSmsResp.set(Json.obj(
                    "ok", false,
                    "error", "part 2 timeout",
                    "message_id", "msg-partial-2",
                    "operation_id", "op-partial-2",
                    "outcome", Json.obj(
                        "message_id", "msg-partial-2",
                        "parts_submitted", 1,
                        "parts_total", 2,
                        "state", "uncertain",
                        "delivery_state", "delivery_unknown",
                        "partial_failure", true,
                        "possibly_dispatched", true
                    )
                ));
                peer.get().send(Json.obj(
                    "kind", "telephony_request",
                    "request_id", "req-partial-2",
                    "telephony_request", Json.obj(
                        "schema_version", 1,
                        "operation_id", "op-partial-2",
                        "action", "send_sms",
                        "line_id", LINE_HOSTED,
                        "card_id", CARD_HOSTED,
                        "fence", validFence,
                        "message_id", "msg-partial-2",
                        "recipient", "+10005550188",
                        "body", "two part sms"
                    )
                ).toString());
                JSONObject partEnv = pollKind(frames, "telephony_response", 5);
                assertNotNull(partEnv);
                JSONObject partResp = partEnv.getJSONObject("telephony_response");
                assertFalse(partResp.getBoolean("accepted"));
                JSONObject partRes = partResp.getJSONObject("sms_result");
                assertEquals(1, partRes.getInt("parts_submitted"));
                assertEquals(2, partRes.getInt("parts_total"));
                assertTrue(partRes.getBoolean("partial_failure"));
                assertTrue(partRes.getBoolean("possibly_dispatched"));
                assertEquals("delivery_unknown", partRes.getString("delivery_state"));
                assertEquals("sms_partial_failure", partResp.getJSONObject("failure").getString("code"));
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
            }
        }
    }

    @Test
    public void durableOutboxFlushesTelephonyEventsAndMarksAckedOnlyOnAcceptedOrDuplicate() throws Exception {
        TestBridge bridge = new TestBridge();
        LocalInboundSmsOutboxStore outbox = LocalInboundSmsOutboxStore.inMemory();
        LocalVowifiController ctrl = newRegisteredController(bridge, outbox);

        // Emit inbound SMS BEFORE /v1/agent/ws is connected (offline backlog).
        bridge.events.onEvent(Json.obj(
            "kind", "sms_received",
            "message_id", "sip-in-100",
            "sender", "+10005550177",
            "body", "Code 482910"
        ).toString());
        assertEquals(1, outbox.pendingCount());
        String originId1 = outbox.pendingEntries().get(0).originEventId;

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> frames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> peer = new AtomicReference<>();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .setHeader("X-MDD-Agent-Features", "hosted-telephony-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject o = new JSONObject(text);
                            peer.set(ws);
                            frames.add(o);
                            if ("hello".equals(o.optString("kind"))) {
                                ws.send("{\"kind\":\"hello_ack\"}");
                            }
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-1b-ev", "csrf-1b-ev");
            AgentService svc = new AgentService();
            try {
                UnreadAttentionStore unread = UnreadAttentionStore.inMemory();
                svc.setMainDispatcherForTest(r -> { r.run(); return true; });
                svc.setTileRefreshHostForTest(ctx -> {});
                svc.setHostedRefreshIntervalMsForTest(60_000L);
                setField(svc, "api", api);
                setField(svc, "available", true);
                setField(svc, "online", true);
                setField(svc, "sharing", false);
                setField(svc, "publishLocalLines", false);
                setField(svc, "unreadStore", unread);
                setField(svc, "seenMessages", true);
                setField(svc, "localVowifi", ctrl);
                setField(svc, "config", Json.obj(
                    "token", "sess-1b-ev",
                    "agent_id", AGENT_ID,
                    "agent_token", AGENT_TOKEN
                ));

                svc.setPublishLocalLines(true);

                // Offline backlog SMS flushes automatically upon hello_ack!
                JSONObject evEnv = pollKind(frames, "telephony_event", 5);
                assertNotNull("Expected automatic telephony_event flush on hello_ack", evEnv);
                assertOnlyAllowedKeys(evEnv, "kind", "telephony_event");
                assertFalse("telephony_event MUST NOT set request_id", evEnv.has("request_id"));
                JSONObject ev = evEnv.getJSONObject("telephony_event");
                assertOnlyAllowedKeys(ev,
                    "schema_version", "origin_event_id", "origin_producer_id", "kind",
                    "line_id", "card_id", "provider_kind", "fence", "observed_at",
                    "sender", "recipient", "body", "message_id", "operation_id",
                    "part", "delivery_state", "reference", "error_code");
                assertEquals(1, ev.getInt("schema_version"));
                assertEquals(originId1, ev.getString("origin_event_id"));
                assertEquals(AGENT_ID, ev.getString("origin_producer_id"));
                assertEquals("sms_received", ev.getString("kind"));
                assertEquals(LINE_HOSTED, ev.getString("line_id"));
                assertEquals(CARD_HOSTED, ev.getString("card_id"));
                assertEquals("android_local_vowifi", ev.getString("provider_kind"));
                assertEquals("+10005550177", ev.getString("sender"));
                assertEquals("Code 482910", ev.getString("body"));
                assertEquals("sip-in-100", ev.getString("message_id"));
                assertNotNull("observed_at must be valid RFC3339", Instant.parse(ev.getString("observed_at")));
                JSONObject evFence = ev.getJSONObject("fence");
                assertEquals(AGENT_ID, evFence.getString("agent_id"));
                assertEquals(svc.processGeneration(), evFence.getString("process_generation"));
                assertEquals(CARD_HOSTED, evFence.getString("card_id"));

                // Retryable NACK MUST NOT mark entry delivered!
                peer.get().send(Json.obj("kind", "telephony_event_ack", "telephony_event_ack", Json.obj(
                    "schema_version", 1,
                    "origin_event_id", originId1,
                    "accepted", false,
                    "retryable", true,
                    "code", "message_store_unavailable"
                )).toString());
                Thread.sleep(100);
                assertEquals("Retryable NACK must keep entry pending", 1, outbox.pendingCount());

                // Accepted ACK marks entry delivered!
                peer.get().send(Json.obj("kind", "telephony_event_ack", "telephony_event_ack", Json.obj(
                    "schema_version", 1,
                    "origin_event_id", originId1,
                    "accepted", true,
                    "core_message_id", "core-msg-1"
                )).toString());
                long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(3);
                while (outbox.pendingCount() > 0 && System.nanoTime() < deadline) {
                    Thread.sleep(15);
                }
                assertEquals(0, outbox.pendingCount());

                // Duplicate ACK (duplicate: true) also marks entry delivered cleanly!
                bridge.events.onEvent(Json.obj(
                    "kind", "sms_received",
                    "message_id", "sip-in-101",
                    "sender", "+10005550178",
                    "body", "Dup test"
                ).toString());
                svc.flushHostedTelephonyEvents(true);
                JSONObject ev2Env = pollKind(frames, "telephony_event", 5);
                assertNotNull(ev2Env);
                String originId2 = ev2Env.getJSONObject("telephony_event").getString("origin_event_id");
                peer.get().send(Json.obj("kind", "telephony_event_ack", "telephony_event_ack", Json.obj(
                    "schema_version", 1,
                    "origin_event_id", originId2,
                    "accepted", false,
                    "duplicate", true,
                    "core_message_id", "core-msg-2"
                )).toString());
                deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(3);
                while (outbox.pendingCount() > 0 && System.nanoTime() < deadline) {
                    Thread.sleep(15);
                }
                assertEquals(0, outbox.pendingCount());

                // Echo of our own acked inbound SMS in mobile.snapshot is suppressed before unread count!
                svc.snapshot = Json.obj(
                    "lines", new JSONArray(),
                    "cellular_calls", new JSONArray(),
                    "messages", new JSONArray()
                        .put(Json.obj("event_id", "core-msg-1", "kind", "received", "line_id", LINE_HOSTED,
                            "card_id", CARD_HOSTED, "transport", "vowifi", "sender", "+10005550177",
                            "body", "Code 482910", "origin_event_id", originId1, "origin_producer_id", AGENT_ID))
                        .put(Json.obj("event_id", "core-msg-remote", "kind", "received", "line_id", "hosted-9999999999999999999",
                            "card_id", "9999999999999999999", "transport", "vowifi", "sender", "+10005550199",
                            "body", "From Windows Host", "origin_event_id", "win-origin-1", "origin_producer_id", "win-agent-1"))
                );
                svc.notifyEvents();
                assertEquals("Echo suppressed; only other host's SMS increments unread count",
                    1, unread.unreadSmsCount());

                // Delivery report event carries non-empty reference (correlating Core KindDelivery CallID).
                LocalInboundSmsOutboxStore.OutboxEntry dlvEntry = outbox.recordDeliveryChecked(
                    "", "msg-dlv-1", "op-dlv-1", CARD_HOSTED, READER, "delivered", 1, "", "",
                    System.currentTimeMillis(), "rt-1", "rg-1", 1L, 4L);
                JSONObject dlvEnv = HostedTelephonyWire.buildTelephonyEventEnvelope(
                    dlvEntry, AGENT_ID, svc.processGeneration(), ctrl.hostedLineSnapshot(), 1L);
                assertNotNull(dlvEnv);
                JSONObject dlvEv = dlvEnv.getJSONObject("telephony_event");
                assertEquals("sms_delivery", dlvEv.getString("kind"));
                assertEquals("delivered", dlvEv.getString("delivery_state"));
                assertEquals("op-dlv-1", dlvEv.getString("reference"));
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
            }
        }
    }

    @Test
    public void clientHostedLinesDirectoryExactLineAndMessageJournalConfirmCoreSchema() throws Exception {
        JSONObject catalogHosted = Json.obj(
            "id", LINE_HOSTED,
            "card_id", CARD_HOSTED,
            "name", "Desk SIM",
            "enabled", true,
            "execution_mode", "agent_hosted",
            "management", "host_only",
            "provider_kind", "windows_local_vowifi",
            "host_agent_id", "win-1"
        );
        JSONObject hostedProjection = Json.obj(
            "id", LINE_HOSTED,
            "line_id", LINE_HOSTED,
            "name", "Desk SIM",
            "card_id", CARD_HOSTED,
            "enabled", true,
            "execution_mode", "agent_hosted",
            "management", "host_only",
            "provider_kind", "windows_local_vowifi",
            "host_agent_id", "win-1",
            "host_label", "Win-Desk",
            "presence_state", "ready",
            "sms_ready", true,
            "voice_ready", false,
            "execution_revision", 12,
            "msisdn", "+10005550101"
        );

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    if ("/v1/catalog/lines".equals(request.getPath())) {
                        return new MockResponse().setBody(Json.obj("lines", new JSONArray().put(catalogHosted)).toString());
                    }
                    if (("/v1/catalog/lines/" + LINE_HOSTED).equals(request.getPath())) {
                        return new MockResponse().setBody(catalogHosted.toString());
                    }
                    if ("/v1/lines".equals(request.getPath())) {
                        return new MockResponse().setBody(Json.obj(
                            "lines", new JSONArray(),
                            "hosted_lines", new JSONArray().put(hostedProjection)
                        ).toString());
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();
            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-dir-1b", "csrf-dir-1b");
            try {
                // 1. directory() merges hosted_lines[] and resolves top-level msisdn!
                JSONObject dir = api.directory("Win-Desk");
                assertEquals(1, dir.getJSONArray("lines").length());
                JSONObject row = dir.getJSONArray("lines").getJSONObject(0);
                assertEquals("+10005550101", row.getString("number"));
                assertEquals("ready", row.getString("presence_state"));
                assertTrue(row.getBoolean("sms_ready"));
                assertEquals(12, row.getInt("execution_revision"));

                // 2. exactLine() resolves host_only line without 404 on /v1/lines/{id}!
                JSONObject exact = api.exactLine(LINE_HOSTED, CARD_HOSTED);
                assertEquals("+10005550101", exact.getString("number"));
                assertEquals("ready", exact.getString("presence_state"));
                GatewayApi.requireReady(exact, "vowifi_sms");
                assertThrows(IOException.class, () -> GatewayApi.requireReady(exact, "cellular_sms"));
                assertThrows(IOException.class, () -> GatewayApi.requireReady(exact, "vowifi_call"));
            } finally {
                api.close();
            }
        }

        // 3. MessageJournal confirms Core hosted SMS HTTP 200 (state="submitted", accepted=true, parts_submitted>0)
        //    and keeps partial failure / delivery_unknown unconfirmed!
        JSONObject cfg = Json.obj("server", "https://gw.example", "pin", "");
        MessageJournal.begin(cfg, "scope-1", "op-hosted-ok", catalogHosted, "vowifi", "+10005550199", "hi");
        MessageJournal.response(cfg, "scope-1", "op-hosted-ok", Json.obj(
            "operation_id", "op-hosted-ok",
            "message_id", "op-hosted-ok",
            "line_id", LINE_HOSTED,
            "state", "submitted",
            "accepted", true,
            "parts_submitted", 1,
            "parts_total", 1,
            "partial_failure", false,
            "possibly_dispatched", true,
            "delivery_state", "submitted"
        ));
        JSONObject okRec = MessageJournal.find(cfg, "scope-1", "op-hosted-ok");
        assertTrue(MessageJournal.resolved(okRec));
        assertEquals("submitted", okRec.getString("state"));

        MessageJournal.begin(cfg, "scope-1", "op-hosted-part", catalogHosted, "vowifi", "+10005550199", "part");
        MessageJournal.response(cfg, "scope-1", "op-hosted-part", Json.obj(
            "operation_id", "op-hosted-part",
            "message_id", "op-hosted-part",
            "line_id", LINE_HOSTED,
            "state", "partial_failure",
            "accepted", false,
            "parts_submitted", 1,
            "parts_total", 2,
            "partial_failure", true,
            "possibly_dispatched", true,
            "delivery_state", "delivery_unknown"
        ));
        JSONObject partRec = MessageJournal.find(cfg, "scope-1", "op-hosted-part");
        assertFalse("Partial failure must stay unresolved", MessageJournal.resolved(partRec));
    }
}
