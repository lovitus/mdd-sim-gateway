package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.UnreadAttentionStore;
import com.lovitus.mddagent.storage.EncryptedJsonStore;
import com.lovitus.mddagent.ui.esim.EsimFragment;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.lang.reflect.Field;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.BlockingQueue;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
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
 * Phase 1A Android foundations unit tests:
 * 1. 4-state (share, publishLocalLines) matrix, agentEpoch vs readerEpoch, zero ReaderHub/OMAPI
 *    when share=false, hosted-telephony-v1 header negotiation, explicit hardware RPC denial.
 * 2. Strict typed SMS outcome parsing (empty {} never provenNotDispatched, possibly_dispatched=true
 *    on full success, durable retention of segment counts + delivery_state + Core operation_id).
 * 3. Durable inbound SMS outbox store independent of LocalHistoryStore MAX_SMS display cap +
 *    origin-aware echo suppression before notifications/unread counts.
 * 4. host_only exclusions in EsimFragment + mutateRemoteCardLifecycle, and hosted metadata +
 *    number preservation in normalizeSnapshot() and GatewayApi.directory().
 */
public class Phase1AHostedFoundationsTest {

    private static final String CARD_HOSTED = "8944110000000002420";
    private static final String CARD_MANAGED = "8914800000000009001";
    private static final String READER = "072f:90cc:HOSTED01";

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

    private static final class SimpleBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicReference<JSONObject> nextSmsResp = new AtomicReference<>(Json.obj("ok", true));
        final AtomicInteger smsCalls = new AtomicInteger();
        volatile com.lovitus.mddagent.nativebridge.MddCoreBridge.EventCallbacks events;

        @Override public long initRuntime(com.lovitus.mddagent.nativebridge.MddCoreBridge.ApduCallbacks apdu,
                                          com.lovitus.mddagent.nativebridge.MddCoreBridge.AudioCallbacks audio,
                                          com.lovitus.mddagent.nativebridge.MddCoreBridge.EventCallbacks events,
                                          com.lovitus.mddagent.nativebridge.MddCoreBridge.DnsCallbacks dns,
                                          String dnsServersJson) {
            this.events = events;
            return 1L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) {
            return Json.obj("iccid", CARD_HOSTED, "imsi", "234300123456789", "mcc", "234", "mnc", "30",
                "msisdn", "+447700900123").toString();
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

    private static final class SimpleTransport implements UsbReaderArbiter.CardTransport {
        private volatile boolean closed;
        @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
        @Override public long getInsertionGeneration() { return 1L; }
        @Override public boolean isClosed() { return closed; }
        @Override public void status() {}
        @Override public void close() { closed = true; }
    }

    private static final class NoopScheduler implements LocalVowifiController.ReconnectScheduler {
        @Override public long nowMs() { return 1_000_000L; }
        @Override public Cancellable schedule(long delayMs, Runnable task) { return () -> {}; }
        @Override public void shutdown() {}
    }

    @Test
    public void agentCapabilitiesMatrixAndHostedOnlySocketDeniesHardwareRpcsWithoutReaderHub() throws Exception {
        // 1. Exact capability strings across all 4 (share, publishLocalLines) states.
        assertEquals("", AgentService.agentCapabilitiesFor(false, false));
        assertEquals("hosted-telephony-v1,webrtc-media-v1", AgentService.agentCapabilitiesFor(false, true));
        assertEquals("reader-readback-v1,reader-sim-identity-v1", AgentService.agentCapabilitiesFor(true, false));
        assertEquals("reader-readback-v1,reader-sim-identity-v1,hosted-telephony-v1,webrtc-media-v1",
            AgentService.agentCapabilitiesFor(true, true));

        // 2. Real TLS MockWebServer exercising state (share=false, publishLocalLines=true):
        //    - /v1/agent/ws opens with hosted-telephony-v1 header
        //    - empty Topology.Readers published on hello_ack
        //    - ZERO ReaderHub created (hub == null), readerLinkOnline == false, agentLinkOnline == true
        //    - unsolicited aka_request, reader_readback_request, and euicc_*_request are explicitly denied!
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> frames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> peer = new AtomicReference<>();
        CountDownLatch helloReceived = new CountDownLatch(1);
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
                                helloReceived.countDown();
                            }
                        } catch (Exception e) {
                            throw new AssertionError(e);
                        }
                    }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-1", "csrf-1");
            AgentService svc = new AgentService();
            try {
                svc.setMainDispatcherForTest(r -> { r.run(); return true; });
                svc.setTileRefreshHostForTest(ctx -> {});
                setField(svc, "api", api);
                setField(svc, "available", true);
                setField(svc, "online", true);
                setField(svc, "sharing", false);
                setField(svc, "publishLocalLines", false);
                setField(svc, "config", Json.obj("token", "sess-1"));

                // Without agent credentials, enabling publishLocalLines is refused fail-closed.
                svc.setPublishLocalLines(true);
                assertFalse(svc.publishLocalLines());
                assertNull(getField(svc, "agent"));
                assertNull(getField(svc, "hub"));

                // Provide enrolled credentials (still share=false) -> enable publishLocalLines -> state (false, true).
                setField(svc, "config", Json.obj(
                    "token", "sess-1", "agent_id", "android-hosted-1", "agent_token", "tok-hosted-123456789012345678901234567890"));
                svc.setPublishLocalLines(true);
                assertTrue(svc.publishLocalLines());
                assertFalse(svc.sharing());
                assertNull("ZERO ReaderHub may be created in (false, true) mode", getField(svc, "hub"));

                assertTrue("hello must be sent over /v1/agent/ws", helloReceived.await(5, TimeUnit.SECONDS));
                RecordedRequest upgrade = server.takeRequest(2, TimeUnit.SECONDS);
                assertNotNull(upgrade);
                assertEquals("/v1/agent/ws", upgrade.getPath());
                assertEquals("hosted-telephony-v1,webrtc-media-v1", upgrade.getHeader("X-MDD-Agent-Capabilities"));
                assertNull(upgrade.getHeader("Cookie"));

                JSONObject hello = frames.poll(3, TimeUnit.SECONDS);
                assertNotNull(hello);
                assertEquals("hello", hello.getString("kind"));

                JSONObject healthEnv = frames.poll(3, TimeUnit.SECONDS);
                assertNotNull(healthEnv);
                assertEquals("health", healthEnv.getString("kind"));
                JSONObject topo = healthEnv.getJSONObject("health").getJSONObject("topology");
                assertEquals("ready", topo.getString("reader_condition"));
                assertEquals("", topo.optString("reader_detail"));
                assertEquals(0, topo.getJSONArray("readers").length());
                assertEquals("disabled", topo.getString("modem_condition"));
                assertTrue(svc.isAgentLinkOnline());
                assertTrue(svc.isHostedTelephonyNegotiated());
                assertFalse("readerLinkOnline must remain false when share=false", svc.isReaderLinkOnline());
                assertNull("ReaderHub must remain null after hello_ack in (false, true)", getField(svc, "hub"));

                // Unsolicited aka_request -> explicit host_only denial, zero ReaderHub!
                peer.get().send(Json.obj("kind", "aka_request", "request_id", "req-aka-1", "aka_request",
                    Json.obj("operation_id", "op-aka-1", "session_generation", "sess-gen-1")).toString());
                JSONObject akaRespEnv = frames.poll(3, TimeUnit.SECONDS);
                assertNotNull(akaRespEnv);
                assertEquals("aka_response", akaRespEnv.getString("kind"));
                assertEquals("req-aka-1", akaRespEnv.getString("request_id"));
                JSONObject akaFail = akaRespEnv.getJSONObject("aka_response").getJSONObject("failure");
                assertEquals("rejected", akaFail.getString("kind"));
                assertEquals("host_only", akaFail.getString("code"));
                assertFalse(akaFail.getBoolean("retryable"));

                // Unsolicited reader_readback_request -> explicit host_only denial!
                peer.get().send(Json.obj("kind", "reader_readback_request", "request_id", "req-rb-1", "reader_readback_request",
                    Json.obj("scope", "sim_identity", "operation_id", "op-rb-1", "process_generation", "p1",
                        "reader_name", "R1", "card_id", CARD_HOSTED, "sim_session_generation", "sg1")).toString());
                JSONObject rbRespEnv = frames.poll(3, TimeUnit.SECONDS);
                assertNotNull(rbRespEnv);
                assertEquals("reader_readback_response", rbRespEnv.getString("kind"));
                assertEquals("req-rb-1", rbRespEnv.getString("request_id"));
                JSONObject rbBody = rbRespEnv.getJSONObject("reader_readback_response");
                assertEquals("failed", rbBody.getString("state"));
                assertEquals("host_only", rbBody.getString("error_code"));

                // Unsolicited euicc_profile_request -> explicit host_only denial!
                peer.get().send(Json.obj("kind", "euicc_profile_request", "request_id", "req-euicc-1", "euicc_profile_request",
                    Json.obj("operation_id", "op-euicc-1", "session_generation", "sg1",
                        "eid", "89000000000000000000000000000001", "iccid", CARD_HOSTED, "action", "delete")).toString());
                JSONObject euiccRespEnv = frames.poll(3, TimeUnit.SECONDS);
                assertNotNull(euiccRespEnv);
                assertEquals("euicc_profile_response", euiccRespEnv.getString("kind"));
                assertEquals("req-euicc-1", euiccRespEnv.getString("request_id"));
                assertEquals("host_only", euiccRespEnv.getJSONObject("euicc_profile_response")
                    .getJSONObject("failure").getString("code"));
                assertNull(getField(svc, "hub"));

                // Verify publishLocalLines=true NEVER forces USB target mode to REMOTE_SHARED!
                UsbPreferences.ReaderPref autoPref = new UsbPreferences.ReaderPref(
                    READER, "Local Reader", true, UsbPreferences.PreferredMode.AUTO, true);
                assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED,
                    UsbPreferences.resolveTargetMode(autoPref, false));

                // Transition (false, true) -> (false, false) closes /v1/agent/ws cleanly.
                svc.setPublishLocalLines(false);
                assertFalse(svc.publishLocalLines());
                assertNull(getField(svc, "agent"));
                assertFalse(svc.isAgentLinkOnline());
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void strictSmsOutcomeParsingRetainsMultipartFieldsAndEnforcesOperationIdempotency() throws Exception {
        // 1. Empty {} outcome on ok=false MUST NEVER be treated as provenNotDispatched.
        LocalVowifiController.ParsedSmsOutcome emptyOutcome = LocalVowifiController.parseSmsOutcome(
            Json.obj("ok", false, "error", "timeout", "outcome", new JSONObject()), "m-empty", "op-empty");
        assertFalse(emptyOutcome.provenNotDispatched);
        assertEquals("uncertain", emptyOutcome.nextState);
        assertTrue(emptyOutcome.possiblyDispatched);
        assertEquals("delivery_unknown", emptyOutcome.deliveryState);
        assertEquals("op-empty", emptyOutcome.operationId);

        // 2. Missing outcome on ok=false -> uncertain.
        LocalVowifiController.ParsedSmsOutcome missingOutcome = LocalVowifiController.parseSmsOutcome(
            Json.obj("ok", false, "error", "transport dropped"), "m-miss", "op-miss");
        assertFalse(missingOutcome.provenNotDispatched);
        assertEquals("uncertain", missingOutcome.nextState);
        assertTrue(missingOutcome.possiblyDispatched);

        // 3. Explicit clean precheck failure -> provenNotDispatched=true, state="failed".
        LocalVowifiController.ParsedSmsOutcome cleanFail = LocalVowifiController.parseSmsOutcome(
            Json.obj("ok", false, "error", "not registered", "outcome", Json.obj(
                "message_id", "m-pre", "parts_submitted", 0, "parts_total", 0,
                "state", "failed", "partial_failure", false, "possibly_dispatched", false)),
            "m-pre", "op-pre");
        assertTrue(cleanFail.provenNotDispatched);
        assertEquals("failed", cleanFail.nextState);
        assertFalse(cleanFail.possiblyDispatched);

        // 4. Full success WITH possibly_dispatched=true (matching mobilevowifi/client.go:1155) ->
        //    MUST promote to "submitted" (NOT stuck in "uncertain") while retaining all fields!
        LocalVowifiController.ParsedSmsOutcome fullOk = LocalVowifiController.parseSmsOutcome(
            Json.obj("ok", true, "message_id", "m-ok", "operation_id", "op-core-7", "outcome", Json.obj(
                "message_id", "m-ok", "parts_submitted", 2, "parts_total", 2,
                "state", "submitted", "delivery_state", "pending",
                "partial_failure", false, "possibly_dispatched", true)),
            "m-ok", "op-core-7");
        assertTrue(fullOk.ok);
        assertEquals("submitted", fullOk.nextState);
        assertEquals(2, fullOk.partsSubmitted);
        assertEquals(2, fullOk.partsTotal);
        assertFalse(fullOk.partialFailure);
        assertTrue(fullOk.possiblyDispatched);
        assertEquals("pending", fullOk.deliveryState);
        assertEquals("op-core-7", fullOk.operationId);

        // 5. End-to-end persistence through LocalVowifiController + LocalHistoryStore.
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new SimpleTransport(), null, null);
        arbiter.onAttached(READER, "Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        SimpleBridge bridge = new SimpleBridge();
        EncryptedJsonStore.InMemoryBackend histBackend = new EncryptedJsonStore.InMemoryBackend();
        LocalHistoryStore history = new LocalHistoryStore(histBackend);
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, history, LocalProxyPoolStore.inMemory(), new NoopScheduler());
        ctrl.register(READER, null);
        String token = ctrl.state().sessionToken();

        // 5a. Empty {} outcome stays uncertain durably.
        bridge.nextSmsResp.set(Json.obj("ok", false, "error", "unknown", "outcome", new JSONObject()));
        assertThrows(IOException.class, () ->
            ctrl.sendSmsForCardWithOperation(READER, CARD_HOSTED, token, "core-op-empty", "+447700900555", "hi", Collections.emptySet()));
        LocalVowifiController.LocalSmsRecord reloadedEmpty = new LocalHistoryStore(histBackend).loadSms().get(0);
        assertEquals("uncertain", reloadedEmpty.state);
        assertTrue(reloadedEmpty.possiblyDispatched);
        assertEquals("core-op-empty", reloadedEmpty.operationId);
        assertTrue(ctrl.reconcileUncertainSms(reloadedEmpty.messageId));

        // 5b. Full success with possibly_dispatched=true retains all outcome metadata + Core operation_id.
        bridge.nextSmsResp.set(Json.obj(
            "ok", true, "message_id", "core-op-ok", "operation_id", "core-op-ok",
            "outcome", Json.obj("message_id", "core-op-ok", "parts_submitted", 3, "parts_total", 3,
                "state", "submitted", "delivery_state", "pending", "partial_failure", false, "possibly_dispatched", true)));
        LocalVowifiController.LocalSmsRecord okRec = ctrl.sendSmsForCardWithOperation(
            READER, CARD_HOSTED, token, "core-op-ok", "+447700900555", "multipart message", Collections.emptySet());
        assertEquals("submitted", okRec.state);
        assertEquals(3, okRec.partsSubmitted);
        assertEquals(3, okRec.partsTotal);
        assertFalse(okRec.partialFailure);
        assertTrue(okRec.possiblyDispatched);
        assertEquals("pending", okRec.deliveryState);
        assertEquals("core-op-ok", okRec.operationId);

        LocalVowifiController.LocalSmsRecord reloadedOk = new LocalHistoryStore(histBackend).loadSms().get(0);
        assertEquals("core-op-ok", reloadedOk.operationId);
        assertEquals(3, reloadedOk.partsSubmitted);
        assertEquals(3, reloadedOk.partsTotal);
        assertTrue(reloadedOk.possiblyDispatched);
        assertEquals("pending", reloadedOk.deliveryState);

        // 5c. Repeating same Core operation_id NEVER re-dispatches to carrier JNI!
        int callsBeforeDup = bridge.smsCalls.get();
        LocalVowifiController.LocalSmsRecord dupRec = ctrl.sendSmsForCardWithOperation(
            READER, CARD_HOSTED, token, "core-op-ok", "+447700900555", "multipart message", Collections.emptySet());
        assertEquals("Duplicate Core operation_id must not re-invoke carrier JNI", callsBeforeDup, bridge.smsCalls.get());
        assertEquals("core-op-ok", dupRec.operationId);
    }

    @Test
    public void durableInboundOutboxSurvivesHistoryCapAndSuppressesEchoBeforeUnreadCount() throws Exception {
        // 1. Outbox is completely independent of LocalHistoryStore MAX_SMS=200 cap.
        LocalInboundSmsOutboxStore outbox = LocalInboundSmsOutboxStore.inMemory();
        LocalHistoryStore history = LocalHistoryStore.inMemory();
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new SimpleTransport(), null, null);
        arbiter.onAttached(READER, "Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        SimpleBridge bridge = new SimpleBridge();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, history, LocalProxyPoolStore.inMemory(),
            new NoopScheduler(), null, null, outbox);
        ctrl.register(READER, null);

        for (int i = 0; i < 215; i++) {
            bridge.events.onEvent(Json.obj(
                "kind", "sms_received",
                "message_id", "sip-in-" + i,
                "sender", "+447700900888",
                "body", "msg #" + i
            ).toString());
        }
        assertEquals("Display history remains bounded at MAX_SMS", LocalHistoryStore.MAX_SMS, ctrl.state().smsMessages.size());
        assertEquals("Durable inbound outbox must retain ALL 215 pending events beyond display cap",
            215, outbox.pendingCount());

        String firstOriginId = outbox.pendingEntries().get(0).originEventId;
        assertTrue(firstOriginId.matches("[A-Za-z0-9_.:-]{1,128}"));
        assertTrue(outbox.markAckedChecked(firstOriginId, System.currentTimeMillis()));
        assertEquals(214, outbox.pendingCount());
        assertTrue("Acked origin_event_id remains recognized for echo suppression",
            outbox.matchesLocalOrigin(firstOriginId, "", CARD_HOSTED));

        // 2. Origin-aware echo suppression in AgentService.notifyEvents() BEFORE unread counts!
        AgentService svc = new AgentService();
        try {
            UnreadAttentionStore unread = UnreadAttentionStore.inMemory();
            setField(svc, "unreadStore", unread);
            setField(svc, "localVowifi", ctrl);
            setField(svc, "seenMessages", true);
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(ctx -> {});

            // Echo of our own local inbound SMS (matching origin_event_id) + genuine remote SMS.
            svc.snapshot = Json.obj(
                "lines", new JSONArray(),
                "cellular_calls", new JSONArray(),
                "messages", new JSONArray()
                    .put(Json.obj("event_id", "core-ev-echo", "kind", "received", "line_id", "line-hosted-1",
                        "card_id", CARD_HOSTED, "transport", "vowifi", "peer", "+447700900888",
                        "body", "msg #0", "origin_event_id", firstOriginId))
                    .put(Json.obj("event_id", "core-ev-remote", "kind", "received", "line_id", "line-other",
                        "card_id", CARD_MANAGED, "transport", "vowifi", "peer", "+15550100111",
                        "body", "hello from remote", "origin_event_id", "other-agent-origin-99"))
            );
            svc.notifyEvents();
            assertEquals("Echo must be suppressed before unread count; only genuine remote SMS counts",
                1, unread.unreadSmsCount());
        } finally {
            svc.onDestroy();
        }

        // 3. Outbox persistence failure surfaces explicitly on lastInboundOutboxError().
        LocalInboundSmsOutboxStore failingOutbox = new LocalInboundSmsOutboxStore(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() { return new JSONObject(); }
            @Override public void write(JSONObject root) throws IOException { throw new IOException("disk full"); }
        });
        SimpleBridge bridge2 = new SimpleBridge();
        LocalVowifiController ctrl2 = new LocalVowifiController(
            null, arbiter, bridge2, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
            new NoopScheduler(), null, null, failingOutbox);
        ctrl2.register(READER, null);
        bridge2.events.onEvent(Json.obj("kind", "sms_received", "message_id", "sip-fail-1", "sender", "+447700900111", "body", "x").toString());
        assertTrue("Outbox failure must surface explicitly", ctrl2.lastInboundOutboxError().contains("disk full"));
    }

    @Test
    public void hostOnlyExclusionsAndHostedProjectionPreserveFieldsAndNumber() throws Exception {
        JSONObject hostedLine = Json.obj(
            "id", "line-hosted-1",
            "card_id", CARD_HOSTED,
            "name", "Office Phone",
            "number", "+447700900123",
            "enabled", true,
            "execution_mode", "agent_hosted",
            "management", "host_only",
            "provider_kind", "windows_local_vowifi",
            "host_agent_id", "win-desk-1",
            "host_label", "Desk PC",
            "presence_state", "active",
            "sms_ready", true,
            "blocking_reason", "",
            "execution_revision", 7
        );
        JSONObject managedLine = Json.obj(
            "id", "line-managed-1",
            "card_id", CARD_MANAGED,
            "name", "Core SIM",
            "enabled", true,
            "execution_mode", "core_managed",
            "management", "core_managed",
            "sim", Json.obj("msisdn", "+15550100999")
        );

        // 1. EsimFragment.filterManageableRemoteLines excludes host_only lines.
        List<JSONObject> filtered = EsimFragment.filterManageableRemoteLines(
            new JSONArray().put(hostedLine).put(managedLine));
        assertEquals(1, filtered.size());
        assertEquals("line-managed-1", filtered.get(0).getString("id"));
        assertTrue(UiLabels.isHostOnlyLine(hostedLine));
        assertFalse(UiLabels.isHostOnlyLine(managedLine));

        // 2. AgentService.normalizeSnapshot preserves ALL hosted fields + number even without catalogNumbers;
        //    and mutateRemoteCardLifecycle refuses host_only cards BEFORE any HTTP dispatch.
        AgentService svc = new AgentService();
        try {
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            JSONObject normalized = svc.normalizeSnapshot(Json.obj(
                "lines", new JSONArray().put(new JSONObject(hostedLine.toString())),
                "cellular_calls", new JSONArray()));
            JSONObject got = normalized.getJSONArray("lines").getJSONObject(0);
            assertEquals("+447700900123", got.getString("number"));
            assertEquals("agent_hosted", got.getString("execution_mode"));
            assertEquals("host_only", got.getString("management"));
            assertEquals("windows_local_vowifi", got.getString("provider_kind"));
            assertEquals("win-desk-1", got.getString("host_agent_id"));
            assertEquals("Desk PC", got.getString("host_label"));
            assertEquals("active", got.getString("presence_state"));
            assertTrue(got.getBoolean("sms_ready"));
            assertEquals(7, got.getInt("execution_revision"));

            svc.snapshot = normalized;
            AtomicReference<String> lifecycleErr = new AtomicReference<>("");
            svc.mutateRemoteCardLifecycle(CARD_HOSTED, "confirm_remove",
                () -> fail("host_only card must never succeed in mutateRemoteCardLifecycle"),
                lifecycleErr::set);
            assertTrue("Expected host_only block message, got: " + lifecycleErr.get(),
                lifecycleErr.get().contains("host-only"));
        } finally {
            svc.onDestroy();
        }

        // 3. GatewayApi.directory() preserves hosted fields + number and matches host_label queries.
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    if ("/v1/catalog/lines".equals(request.getPath())) {
                        return new MockResponse().setBody(Json.obj("lines", new JSONArray().put(hostedLine).put(managedLine)).toString());
                    }
                    if ("/v1/lines".equals(request.getPath())) {
                        JSONObject hostedState = Json.obj(
                            "line_id", "line-hosted-1",
                            "execution_mode", "agent_hosted",
                            "management", "host_only",
                            "provider_kind", "windows_local_vowifi",
                            "host_agent_id", "win-desk-1",
                            "host_label", "Desk PC",
                            "presence_state", "active",
                            "sms_ready", true,
                            "blocking_reason", "none",
                            "execution_revision", 9,
                            "operations", Json.obj("vowifi_sms", Json.obj("ready", true))
                        );
                        return new MockResponse().setBody(Json.obj("lines", new JSONArray().put(hostedState)).toString());
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();
            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-dir", "csrf-dir");
            try {
                JSONObject dir = api.directory("Desk PC");
                JSONArray found = dir.getJSONArray("lines");
                assertEquals(1, found.length());
                JSONObject row = found.getJSONObject(0);
                assertEquals("line-hosted-1", row.getString("id"));
                assertEquals("+447700900123", row.getString("number"));
                assertEquals("agent_hosted", row.getString("execution_mode"));
                assertEquals("host_only", row.getString("management"));
                assertEquals("windows_local_vowifi", row.getString("provider_kind"));
                assertEquals("win-desk-1", row.getString("host_agent_id"));
                assertEquals("Desk PC", row.getString("host_label"));
                assertEquals("active", row.getString("presence_state"));
                assertTrue(row.getBoolean("sms_ready"));
                assertEquals("none", row.getString("blocking_reason"));
                assertEquals(9, row.getInt("execution_revision"));
            } finally {
                api.close();
            }
        }
    }
}
