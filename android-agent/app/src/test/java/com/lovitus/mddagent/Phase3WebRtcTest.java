package com.lovitus.mddagent;

import android.app.Notification;
import android.content.Context;

import com.lovitus.mddagent.local.HostedVoiceSessionManager;
import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.WebRtcEngineClient;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.lang.reflect.Field;
import java.util.Arrays;
import java.util.List;
import java.util.concurrent.BlockingQueue;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.Request;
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
 * Phase 3 Android end-to-end JVM unit tests:
 * 1. {@code webrtc-media-v1} capability negotiation &amp; {@code HostedTelephonyWire} size/schema caps.
 * 2. Host {@code media_signal} lifecycle ({@code prepare_webrtc} -> {@code offer}, {@code relay_only}
 *    candidate filtering, {@code answer}, {@code preflight_evidence} bound to {@code preflight_challenge},
 *    headless {@code dialHostedWebRtc} with ZERO mic FGS, live {@code peer_media} liveness,
 *    {@code ice_restart}, {@code fallback_wss}/{@code terminate}, and unified {@code T+0->15s->45s}
 *    peer-loss quarantine budget).
 * 3. {@link SignalingClient} explicit non-empty {@code Origin} header (Opus Audit 1 #161), zero query
 *    string, and {@code signaling.auth} first frame.
 * 4. Interactive Android {@link RemoteCall} WebRTC-first admission, zero-redial {@code fallback_wss}
 *    preserving {@code call_id}/{@code operation_id}, and fail-closed blocking under
 *    {@code peer_encryption_required}.
 */
public class Phase3WebRtcTest {

    private static final String CARD_HOSTED = "8944110000000003331";
    private static final String LINE_HOSTED = "hosted-" + CARD_HOSTED;
    private static final String READER = "072f:90cc:HOSTED3A";
    private static final String AGENT_ID = "android-hosted-3a";
    private static final String AGENT_TOKEN = "tok-hosted-3a-1234567890123456789012345678";

    private static void setField(AgentService svc, String name, Object value) throws Exception {
        Field f = AgentService.class.getDeclaredField(name);
        f.setAccessible(true);
        f.set(svc, value);
    }

    private static JSONObject pollKind(BlockingQueue<JSONObject> queue, String kind, long timeoutSec) throws Exception {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(timeoutSec);
        while (System.nanoTime() < deadline) {
            long remMs = Math.max(10L, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime()));
            JSONObject item = queue.poll(remMs, TimeUnit.MILLISECONDS);
            if (item == null) return null;
            if (kind.equals(item.optString("kind"))) return item;
        }
        return null;
    }

    private static JSONObject pollMediaSignalKind(BlockingQueue<JSONObject> queue, String sigKind, long timeoutSec) throws Exception {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(timeoutSec);
        while (System.nanoTime() < deadline) {
            long remMs = Math.max(10L, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime()));
            JSONObject item = queue.poll(remMs, TimeUnit.MILLISECONDS);
            if (item == null) return null;
            if ("media_signal".equals(item.optString("kind"))) {
                JSONObject sig = item.optJSONObject("media_signal");
                if (sig != null && sigKind.equals(sig.optString("kind"))) return item;
            }
        }
        return null;
    }

    private static final class SimpleTransport implements UsbReaderArbiter.CardTransport {
        private volatile boolean closed;
        @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
        @Override public long getInsertionGeneration() { return 9L; }
        @Override public boolean isClosed() { return closed; }
        @Override public void status() {}
        @Override public void close() { closed = true; }
    }

    private static final class Phase3CoreBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicInteger dialCalls = new AtomicInteger();
        final AtomicInteger hangupCalls = new AtomicInteger();
        final AtomicBoolean hangupEndingUnknown = new AtomicBoolean();
        final AtomicReference<String> probeState = new AtomicReference<>("still_active");
        volatile MddCoreBridge.EventCallbacks eventCallbacks;

        @Override public long initRuntime(MddCoreBridge.ApduCallbacks a, MddCoreBridge.AudioCallbacks au,
                                          MddCoreBridge.EventCallbacks ev, MddCoreBridge.DnsCallbacks d, String dns) {
            this.eventCallbacks = ev;
            return 9001L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) {
            return Json.obj("iccid", CARD_HOSTED, "imsi", "234150000000333", "msisdn", "+10005550333",
                "mcc", "234", "mnc", "15", "ef_spn", "Voice3ASim").toString();
        }
        @Override public String esimListProfiles(long handle) { return "{\"profiles\":[]}"; }
        @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }
        @Override public String esimSetNickname(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
        @Override public String esimListNotifications(long handle) { return "{\"notifications\":[]}"; }
        @Override public String esimReplayNotification(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String esimRemoveNotification(long handle, long seq) { return "{\"ok\":true}"; }
        @Override public String esimDownloadProfile(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String vowifiRegister(long handle, String configJson) {
            return Json.obj("ok", true, "status", Json.obj("state", "registered", "code", "ims_200",
                "tunnel_ready", true, "ims_registered", true, "voice_available", true,
                "messaging_available", true, "local_ip", "10.88.0.3")).toString();
        }
        @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiStatus(long handle) {
            String ps = probeState.get();
            if ("idle".equals(ps)) {
                return "{\"ok\":true,\"registered\":true,\"voice_available\":true,\"active_call\":null}";
            }
            return "{\"ok\":true,\"registered\":true,\"voice_available\":true,\"active_call\":{\"call_id\":\"wcall-1\",\"phase\":\"ACTIVE\"}}";
        }
        @Override public String vowifiDial(long handle, String callId, String number) {
            dialCalls.incrementAndGet();
            return "{\"ok\":true,\"call_id\":\"" + callId + "\",\"outcome\":{\"outcome\":\"admitted\",\"sip_code\":200}}";
        }
        @Override public String vowifiAnswer(long handle, String callId) {
            return "{\"ok\":true,\"call_id\":\"" + callId + "\",\"outcome\":{\"outcome\":\"accepted\"}}";
        }
        @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long handle, String callId) {
            hangupCalls.incrementAndGet();
            if (hangupEndingUnknown.get()) {
                return "{\"ok\":false,\"error\":\"bye timeout\",\"outcome\":{\"outcome\":\"ending_unknown\",\"ending_unknown\":true}}";
            }
            return "{\"ok\":true}";
        }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
    }

    private static final class FakeWebRtcEngine implements WebRtcEngineClient {
        final AtomicLong seq = new AtomicLong(100L);
        final AtomicInteger createCount = new AtomicInteger();
        final AtomicInteger destroyCount = new AtomicInteger();
        final AtomicInteger promoteCount = new AtomicInteger();
        final AtomicInteger restartCount = new AtomicInteger();
        final List<JSONObject> createdConfigs = new CopyOnWriteArrayList<>();
        final List<JSONObject> addedCandidates = new CopyOnWriteArrayList<>();
        final AtomicReference<MddCoreBridge.EventCallbacks> lastEventCb = new AtomicReference<>();
        final AtomicBoolean preflightShouldPass = new AtomicBoolean(true);
        final AtomicReference<String> localType = new AtomicReference<>("relay");
        final AtomicReference<String> remoteType = new AtomicReference<>("relay");

        @Override public long create(MddCoreBridge.AudioCallbacks audio, MddCoreBridge.EventCallbacks events,
                                     MddCoreBridge.DnsCallbacks dns, long netHandle, String configJson) {
            createCount.incrementAndGet();
            lastEventCb.set(events);
            try { createdConfigs.add(new JSONObject(configJson)); } catch (Exception ignored) {}
            return seq.incrementAndGet();
        }
        @Override public void destroy(long handle) { destroyCount.incrementAndGet(); }
        @Override public String createOffer(long handle) {
            return "{\"ok\":true,\"type\":\"offer\",\"sdp\":\"v=0\\r\\na=ice-ufrag:ufragHost1\\r\\n\",\"username_fragment\":\"ufragHost1\"}";
        }
        @Override public String acceptOffer(long handle, String offerSdp) {
            return "{\"ok\":true,\"type\":\"answer\",\"sdp\":\"v=0\\r\\na=ice-ufrag:ufragCall1\\r\\n\",\"username_fragment\":\"ufragCall1\"}";
        }
        @Override public String acceptAnswer(long handle, String answerSdp) { return "{\"ok\":true}"; }
        @Override public String addCandidate(long handle, String candidateJson) {
            try { addedCandidates.add(new JSONObject(candidateJson)); } catch (Exception ignored) {}
            return "{\"ok\":true}";
        }
        @Override public String runPreflight(long handle, String challenge, int timeoutMs) {
            if (!preflightShouldPass.get()) {
                return "{\"ok\":false,\"ready\":false,\"error\":\"preflight_timeout\"}";
            }
            return "{\"ok\":true,\"ready\":true,\"matched_frames\":3,\"local_type\":\""
                + localType.get() + "\",\"remote_type\":\"" + remoteType.get() + "\"}";
        }
        @Override public String promoteLive(long handle) {
            promoteCount.incrementAndGet();
            return "{\"ok\":true}";
        }
        @Override public String restartIce(long handle) {
            int n = restartCount.incrementAndGet();
            return "{\"ok\":true,\"type\":\"offer\",\"sdp\":\"v=0\\r\\na=ice-ufrag:ufragRestart" + n
                + "\\r\\n\",\"username_fragment\":\"ufragRestart" + n + "\"}";
        }
        @Override public int pushUplinkPcm(long handle, byte[] pcm, int length) { return length; }
        @Override public long activeNetworkHandle(Context context) { return 77L; }
        @Override public MddCoreBridge.DnsCallbacks networkScopedDns(Context context) { return host -> new String[0]; }
        @Override public String activeDnsServersJson(Context context) { return "[]"; }
    }

    private static LocalVowifiController newRegisteredController(Phase3CoreBridge bridge) throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new SimpleTransport(), null, null);
        arbiter.onAttached(READER, "Reader3A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(),
            LocalProxyPoolStore.inMemory(),
            new LocalVowifiController.ReconnectScheduler() {
                @Override public long nowMs() { return 1_700_000_000_000L; }
                @Override public Cancellable schedule(long delayMs, Runnable task) { return () -> {}; }
            }, null, null, LocalInboundSmsOutboxStore.inMemory());
        ctrl.register(READER, null);
        return ctrl;
    }

    private static AgentService newNoMicService(GatewayApi api, LocalVowifiController ctrl,
                                                FakeWebRtcEngine rtc, AtomicInteger micChecks) throws Exception {
        AgentService svc = new AgentService();
        svc.setMainDispatcherForTest(r -> { r.run(); return true; });
        svc.setTileRefreshHostForTest(c -> {});
        svc.setWebRtcEngineClientForTest(rtc);
        svc.setCallerHardwareAudioEnabledForTest(false);
        svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
            @Override public boolean hasRecordAudioPermission() {
                if (micChecks != null) micChecks.incrementAndGet();
                return false;
            }
            @Override public boolean hasPostNotificationsPermission() { return false; }
            @Override public Notification buildAvailabilityNotification() { return null; }
            @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                if ((type & android.content.pm.ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE) != 0) {
                    throw new SecurityException("RECORD_AUDIO not granted");
                }
            }
            @Override public void notifyAvailability(int id, Notification note) {}
        });
        setField(svc, "api", api);
        setField(svc, "available", true);
        setField(svc, "online", true);
        setField(svc, "publishLocalLines", true);
        setField(svc, "config", Json.obj("token", "sess-3a", "agent_id", AGENT_ID,
            "agent_token", AGENT_TOKEN, "host_label", "Pixel-3A"));
        svc.setTestServices(null, null, null, ctrl);
        return svc;
    }

    @Test
    public void mediaSignalWireCapsAndWebRtcHeaderNegotiation() {
        assertEquals("hosted-telephony-v1,webrtc-media-v1", AgentService.agentCapabilitiesFor(false, true));
        assertEquals("reader-readback-v1,reader-sim-identity-v1,hosted-telephony-v1,webrtc-media-v1",
            AgentService.agentCapabilitiesFor(true, true));
        assertEquals("reader-readback-v1,reader-sim-identity-v1", AgentService.agentCapabilitiesFor(true, false));

        JSONObject fence = Json.obj("agent_id", AGENT_ID, "process_generation", "pgen-1",
            "runtime_id", "rt-1", "runtime_generation", "rgen-1",
            "reader_ownership_generation", 1, "sim_session_generation", 1,
            "card_id", CARD_HOSTED, "publication_revision", 1);

        JSONObject valid = HostedTelephonyWire.buildMediaSignalEnvelope(
            "sig-1", "call-1", "op-1", CARD_HOSTED, fence, "msess-1", 1L, 0L,
            "host", "preflight_evidence", "", "", "", 0, "ufrag123",
            "webrtc_turn", "relay_only", true, "chal-3a-1", true, "relay", "relay", "");
        assertNotNull(valid);
        assertEquals("media_signal", valid.optString("kind"));
        JSONObject sig = valid.optJSONObject("media_signal");
        assertNotNull(sig);
        assertEquals(LINE_HOSTED, sig.optString("line_id"));
        assertEquals("chal-3a-1", sig.optString("preflight_challenge"));
        assertEquals("ufrag123", sig.optString("username_fragment"));
        assertTrue(sig.optBoolean("preflight_ready"));

        // Reject > 32 KiB SDP
        char[] bigSdp = new char[33_000];
        Arrays.fill(bigSdp, 'a');
        assertNull(HostedTelephonyWire.buildMediaSignalEnvelope(
            "sig-2", "call-1", "op-1", CARD_HOSTED, fence, "msess-1", 1L, 0L,
            "host", "offer", new String(bigSdp), "", "", 0, "ufrag1",
            "webrtc_direct", "direct_allowed", false, "", false, "", "", ""));

        // Reject > 256 SDP lines
        StringBuilder manyLines = new StringBuilder();
        for (int i = 0; i < 260; i++) manyLines.append("a=x\r\n");
        assertNull(HostedTelephonyWire.buildMediaSignalEnvelope(
            "sig-3", "call-1", "op-1", CARD_HOSTED, fence, "msess-1", 1L, 0L,
            "host", "offer", manyLines.toString(), "", "", 0, "ufrag1",
            "webrtc_direct", "direct_allowed", false, "", false, "", "", ""));

        // Reject candidate with newline or > 1 KiB
        assertNull(HostedTelephonyWire.buildMediaSignalEnvelope(
            "sig-4", "call-1", "op-1", CARD_HOSTED, fence, "msess-1", 1L, 0L,
            "host", "ice_candidate", "", "candidate:1\r\ninjected", "0", 0, "ufrag1",
            "webrtc_direct", "direct_allowed", false, "", false, "", "", ""));
        char[] bigCand = new char[1100];
        Arrays.fill(bigCand, 'c');
        assertNull(HostedTelephonyWire.buildMediaSignalEnvelope(
            "sig-5", "call-1", "op-1", CARD_HOSTED, fence, "msess-1", 1L, 0L,
            "host", "ice_candidate", "", new String(bigCand), "0", 0, "ufrag1",
            "webrtc_direct", "direct_allowed", false, "", false, "", "", ""));
    }

    @Test
    public void hostMediaSignalLifecyclePreflightDialZeroMicIceRestartAndUnified45sQuarantine() throws Exception {
        Phase3CoreBridge bridge = new Phase3CoreBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);
        FakeWebRtcEngine rtc = new FakeWebRtcEngine();
        AtomicInteger micChecks = new AtomicInteger();
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();

        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();
        List<WebSocket> openServerSockets = new CopyOnWriteArrayList<>();
        AtomicReference<String> negotiatedCaps = new AtomicReference<>("");

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    negotiatedCaps.set(req.getHeader("X-MDD-Agent-Capabilities"));
                    return new MockResponse()
                        .setHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                        .withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                openServerSockets.add(ws);
                                agentWs.set(ws);
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) {
                                ws.close(code, null);
                            }
                            @Override public void onMessage(WebSocket ws, String text) {
                                try {
                                    agentWs.set(ws);
                                    JSONObject env = new JSONObject(text);
                                    agentFrames.add(env);
                                    if ("hello".equals(env.optString("kind"))) {
                                        ws.send("{\"kind\":\"hello_ack\"}");
                                    }
                                } catch (Exception e) {
                                    throw new AssertionError(e);
                                }
                            }
                        });
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-3a", "csrf-3a");
            AgentService svc = newNoMicService(api, ctrl, rtc, micChecks);
            AtomicLong fakeClock = new AtomicLong(100_000L);
            svc.hostedVoiceManager().setClockForTest(fakeClock::get);

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                assertEquals("hosted-telephony-v1,webrtc-media-v1", negotiatedCaps.get());
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", CARD_HOSTED,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. prepare_webrtc (relay_only + peer_encryption_required) -> offer with explicit ufrag
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-prep-1", "call_id", "wcall-1",
                    "operation_id", "op-w-1", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                    "fence", fence, "media_session_id", "wsess-1", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "prepare_webrtc",
                    "media_privacy_policy", "relay_only", "peer_encryption_required", true,
                    "preflight_challenge", "chal-host-1"
                )).toString());

                JSONObject offerEnv = pollMediaSignalKind(agentFrames, "offer", 5);
                assertNotNull("Expected host offer media_signal", offerEnv);
                JSONObject offerSig = offerEnv.getJSONObject("media_signal");
                assertEquals("host", offerSig.getString("endpoint_role"));
                assertEquals("ufragHost1", offerSig.getString("username_fragment"));
                assertEquals(9001L, rtc.createdConfigs.get(0).getLong("bound_runtime_handle"));
                assertEquals("host", rtc.createdConfigs.get(0).getString("role"));

                // 2. relay_only drops host local_candidate, forwards relay local_candidate with ufrag!
                rtc.lastEventCb.get().onEvent(Json.obj("kind", "local_candidate",
                    "candidate", "candidate:1 1 udp 2122260223 192.168.1.9 50000 typ host",
                    "sdp_mid", "0", "sdp_mline_index", 0, "username_fragment", "ufragHost1").toString());
                rtc.lastEventCb.get().onEvent(Json.obj("kind", "local_candidate",
                    "candidate", "candidate:2 1 udp 16777215 198.51.100.2 50001 typ relay raddr 0.0.0.0 rport 9",
                    "sdp_mid", "0", "sdp_mline_index", 0, "username_fragment", "ufragHost1").toString());
                JSONObject candEnv = pollMediaSignalKind(agentFrames, "ice_candidate", 5);
                assertNotNull(candEnv);
                assertTrue(candEnv.getJSONObject("media_signal").getString("candidate").contains(" typ relay "));
                assertEquals("ufragHost1", candEnv.getJSONObject("media_signal").getString("username_fragment"));

                // 3. answer -> triggers preflight -> emits host preflight_evidence echoing preflight_challenge!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-ans-1", "call_id", "wcall-1",
                    "operation_id", "op-w-1", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                    "fence", fence, "media_session_id", "wsess-1", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "answer",
                    "sdp", "v=0\r\na=ice-ufrag:ufragCall1\r\n", "username_fragment", "ufragCall1"
                )).toString());
                JSONObject pfEnv = pollMediaSignalKind(agentFrames, "preflight_evidence", 5);
                assertNotNull("Expected host preflight_evidence", pfEnv);
                JSONObject pfSig = pfEnv.getJSONObject("media_signal");
                assertTrue(pfSig.getBoolean("preflight_ready"));
                assertEquals("chal-host-1", pfSig.getString("preflight_challenge"));
                assertEquals("webrtc_turn", pfSig.getString("transport_tier"));
                assertEquals("relay", pfSig.getString("selected_local_type"));

                // 4. dial telephony_request claims prepared WebRTC host session -> promoteLive + REMOTE_CORE + 0 mic!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-dial-rtc",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-w-1",
                        "action", "dial", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence, "call_id", "wcall-1", "media_session_id", "wsess-1",
                        "callee", "+10005550199", "lease_ttl_seconds", 15)).toString());
                JSONObject dialResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(dialResp.getBoolean("accepted"));
                assertEquals("admitted", dialResp.getJSONObject("dial_result").getString("code"));
                assertEquals(1, rtc.promoteCount.get());
                assertEquals(1, bridge.dialCalls.get());
                assertEquals(0, micChecks.get());
                assertTrue(ctrl.state().activeCall.isRemoteCoreHosted());

                // 5. peer_media updates lease & emits throttled transport_state (Core H1 liveness)
                fakeClock.set(105_000L);
                rtc.lastEventCb.get().onEvent(Json.obj("kind", "peer_media", "now_ms", 105_000L).toString());
                JSONObject tsEnv = pollMediaSignalKind(agentFrames, "transport_state", 5);
                assertNotNull("Expected peer_media_active transport_state", tsEnv);
                assertEquals("peer_media_active", tsEnv.getJSONObject("media_signal").getString("reason"));

                // 6. ice_restart -> fresh offer with incremented ice_restart_epoch!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-rest-1", "call_id", "wcall-1",
                    "operation_id", "op-w-1", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                    "fence", fence, "media_session_id", "wsess-1", "media_epoch", 1,
                    "ice_restart_epoch", 1, "endpoint_role", "caller", "kind", "ice_restart",
                    "reason", "wifi_to_5g"
                )).toString());
                JSONObject reOfferEnv = pollMediaSignalKind(agentFrames, "offer", 5);
                assertNotNull("Expected ICE restart fresh offer", reOfferEnv);
                assertEquals(1L, reOfferEnv.getJSONObject("media_signal").getLong("ice_restart_epoch"));
                assertEquals("ufragRestart1", reOfferEnv.getJSONObject("media_signal").getString("username_fragment"));

                // 7. Unified T+0 -> T+15s hangup -> T+45s Ready quarantine budget (NOT T+60s!):
                //    Peer media last arrived at T=105_000ms. Keep lease renewed so peer_media_silent triggers at T+15s!
                svc.hostedVoiceManager().renewLease("wcall-1", 2L, 60);
                bridge.hangupEndingUnknown.set(true);
                fakeClock.set(120_000L); // T+15s after last peer_media (105_000)
                HostedVoiceSessionManager.TickDirective d1 = svc.hostedVoiceManager().evaluateTick();
                assertEquals(HostedVoiceSessionManager.TickActionKind.PHYSICAL_CARRIER_HANGUP, d1.action);
                assertEquals("peer_media_silent", d1.reason);
                assertEquals("peerLostAtMs must anchor at T+0 (105_000)", 105_000L, d1.peerLostAtMs);

                // Enter quarantine anchored at T+0 (105_000)
                svc.hostedVoiceManager().enterQuarantineFromPeerLoss("wcall-1", d1.peerLostAtMs);
                assertTrue(svc.hostedVoiceManager().isQuarantined());

                // At T+44s (149_000ms), hard ceiling NOT yet reached -> PROBE_CARRIER_IDLE
                fakeClock.set(149_000L);
                assertEquals(HostedVoiceSessionManager.TickActionKind.PROBE_CARRIER_IDLE,
                    svc.hostedVoiceManager().evaluateTick().action);

                // At T+45s from peer loss (150_000ms, only 30s after T+15s hangup!), RESET_CALL_HANDLE fires!
                fakeClock.set(150_000L);
                assertEquals(HostedVoiceSessionManager.TickActionKind.RESET_CALL_HANDLE,
                    svc.hostedVoiceManager().evaluateTick().action);

                // 8. fallback_wss tears down WebRTC host handle cleanly
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-fb-1", "call_id", "wcall-1",
                    "operation_id", "op-w-1", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                    "fence", fence, "media_session_id", "wsess-1", "media_epoch", 1,
                    "ice_restart_epoch", 1, "endpoint_role", "caller", "kind", "fallback_wss"
                )).toString());
                long deadline = System.currentTimeMillis() + 3_000L;
                while (rtc.destroyCount.get() == 0 && System.currentTimeMillis() < deadline) {
                    Thread.sleep(20L);
                }
                assertTrue("fallback_wss must destroy host WebRTC handle", rtc.destroyCount.get() >= 1);
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
                for (WebSocket sws : openServerSockets) {
                    try { sws.close(1000, null); } catch (RuntimeException ignored) {}
                }
            }
        }
    }

    @Test
    public void signalingClientEnforcesOriginHeaderZeroQueryStringAndAuthFirstFrame() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        AtomicReference<String> observedOrigin = new AtomicReference<>("");
        AtomicReference<String> observedHost = new AtomicReference<>("");
        AtomicReference<String> observedPath = new AtomicReference<>("");
        AtomicReference<String> observedCookie = new AtomicReference<>("");
        BlockingQueue<JSONObject> serverReceived = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> serverWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { serverWs.set(ws); }
                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                @Override public void onMessage(WebSocket ws, String text) {
                    try {
                        JSONObject msg = new JSONObject(text);
                        serverReceived.add(msg);
                        if ("signaling.auth".equals(msg.optString("type"))) {
                            ws.send(Json.obj("type", "signaling.ready", "version", 1,
                                "media_session_id", "msess-sig-1", "media_epoch", 1,
                                "media_privacy_policy", "relay_only", "peer_encryption_required", true,
                                "preflight_challenge", "chal-sig-1").toString());
                        }
                    } catch (Exception e) {
                        throw new AssertionError(e);
                    }
                }
            }));
            server.start();

            String origin = "https://localhost:" + server.getPort();
            GatewayApi api = new GatewayApi(
                new Endpoint(origin, Json.sha(cert.certificate().getEncoded())),
                "sess-sig", "csrf-sig");
            try {
                // Reject query strings fail-closed!
                assertThrows(IllegalArgumentException.class, () ->
                    new SignalingClient(api, "/v1/signaling/ws?grant=leak", "g-1", null));

                SignalingClient sc = new SignalingClient(api, "/v1/signaling/ws", "grant-ephemeral-1", null);
                Request req = sc.buildUpgradeRequest();
                assertEquals(origin, req.header("Origin"));
                assertNull(req.url().query());

                JSONObject ready = sc.connectAndAwaitReady(5_000L);
                assertEquals("signaling.ready", ready.getString("type"));
                assertEquals("relay_only", ready.getString("media_privacy_policy"));

                RecordedRequest upgrade = server.takeRequest(2, TimeUnit.SECONDS);
                observedOrigin.set(upgrade.getHeader("Origin"));
                observedHost.set(upgrade.getHeader("Host"));
                observedPath.set(upgrade.getPath());
                observedCookie.set(upgrade.getHeader("Cookie"));

                assertEquals("/v1/signaling/ws", observedPath.get());
                assertEquals("https://" + observedHost.get(), observedOrigin.get());
                assertEquals("mdd_session=sess-sig", observedCookie.get());

                JSONObject firstFrame = serverReceived.poll(3, TimeUnit.SECONDS);
                assertNotNull(firstFrame);
                assertEquals("signaling.auth", firstFrame.getString("type"));
                assertEquals("grant-ephemeral-1", firstFrame.getString("grant"));
                sc.close();
                WebSocket sws = serverWs.get();
                if (sws != null) sws.close(1000, null);
            } finally {
                api.close();
            }
        }
    }

    @Test
    public void remoteCallWebRtcFirstZeroRedialFallbackWssAndPeerEncryptionFailClosed() throws Exception {
        // Scenario 1: WebRTC preflight succeeds -> commits with ZERO fallback_wss!
        runCallerAdmissionScenario(true, false, true);

        // Scenario 2: WebRTC preflight fails & !peer_encryption_required -> zero-redial fallback_wss -> NativeAudio -> commit!
        runCallerAdmissionScenario(false, false, true);

        // Scenario 3: WebRTC preflight fails & peer_encryption_required == true -> FAIL CLOSED, ZERO fallback_wss, DELETE admission!
        runCallerAdmissionScenario(false, true, false);
    }

    private static void runCallerAdmissionScenario(boolean webrtcPreflightPass,
                                                   boolean peerEncryptionRequired,
                                                   boolean expectActiveCommit) throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        AtomicInteger admissionPosts = new AtomicInteger();
        AtomicInteger fallbackWssPosts = new AtomicInteger();
        AtomicInteger commitPosts = new AtomicInteger();
        AtomicInteger deleteAdmissions = new AtomicInteger();
        AtomicReference<String> prepareCallId = new AtomicReference<>("");
        AtomicReference<String> prepareOpId = new AtomicReference<>("");
        AtomicReference<String> commitOpId = new AtomicReference<>("");
        AtomicInteger iceRestartSignals = new AtomicInteger();
        CountDownLatch terminalOrActive = new CountDownLatch(1);
        List<WebSocket> openServerSockets = new CopyOnWriteArrayList<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    String path = req.getPath();
                    String method = req.getMethod();
                    try {
                        if ("GET".equals(method) && path.startsWith("/v1/catalog/lines/")) {
                            return new MockResponse().setBody(Json.obj(
                                "id", LINE_HOSTED, "card_id", CARD_HOSTED, "name", "Pixel Hosted",
                                "enabled", true, "execution_mode", "agent_hosted", "management", "host_only",
                                "provider_kind", "android_local_vowifi", "host_agent_id", AGENT_ID,
                                "host_label", "Pixel-3A", "presence_state", "ready", "sms_ready", true,
                                "voice_ready", true, "execution_revision", 3
                            ).toString());
                        }
                        if ("GET".equals(method) && "/v1/lines".equals(path)) {
                            return new MockResponse().setBody(Json.obj(
                                "hosted_lines", new JSONArray().put(Json.obj(
                                    "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                                    "presence_state", "ready", "sms_ready", true, "voice_ready", true,
                                    "execution_revision", 3)),
                                "voice_routes", new JSONArray().put(Json.obj(
                                    "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                                    "execution_kind", "agent_hosted", "management_mode", "host_only",
                                    "presence_state", "ready", "voice_ready", true, "quarantined", false,
                                    "execution_revision", 3))
                            ).toString());
                        }
                        if ("POST".equals(method) && "/v1/calls/admissions".equals(path)) {
                            admissionPosts.incrementAndGet();
                            JSONObject body = new JSONObject(req.getBody().readUtf8());
                            prepareCallId.set(body.getString("call_id"));
                            prepareOpId.set(body.getString("operation_id"));
                            JSONArray allowed = new JSONArray().put("webrtc_direct").put("webrtc_turn");
                            if (!peerEncryptionRequired) allowed.put("core_wss");
                            return new MockResponse().setBody(Json.obj(
                                "admission_id", "adm-3a-1",
                                "call_id", body.getString("call_id"),
                                "media_session_id", "msess-rtc-1",
                                "owner_lease_id", "lease-3a-1",
                                "media_epoch", 1,
                                "transport_tier", "webrtc_turn",
                                "allowed_transports", allowed,
                                "media_privacy_policy", "relay_only",
                                "peer_encryption_required", peerEncryptionRequired,
                                "signaling_ws_path", "/v1/signaling/ws",
                                "signaling_grant", "grant-3a-1",
                                "canary_challenge", "chal-caller-1"
                            ).toString());
                        }
                        if ("GET".equals(method) && "/v1/signaling/ws".equals(path)) {
                            AtomicBoolean hostEvidenceSent = new AtomicBoolean(false);
                            return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response r) { openServerSockets.add(ws); }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject m = new JSONObject(text);
                                        String type = m.optString("type");
                                        if ("signaling.auth".equals(type)) {
                                            ws.send(Json.obj("type", "signaling.ready", "version", 1,
                                                "media_session_id", "msess-rtc-1", "media_epoch", 1,
                                                "media_privacy_policy", "relay_only",
                                                "peer_encryption_required", peerEncryptionRequired,
                                                "preflight_challenge", "chal-caller-1").toString());
                                            ws.send(Json.obj("type", "signaling.message", "version", 1,
                                                "kind", "offer", "sdp", "v=0\r\na=ice-ufrag:ufragHost1\r\n",
                                                "username_fragment", "ufragHost1").toString());
                                        } else if ("signaling.message".equals(type)
                                                && webrtcPreflightPass
                                                && ("answer".equals(m.optString("kind"))
                                                    || "preflight_evidence".equals(m.optString("kind")))
                                                && hostEvidenceSent.compareAndSet(false, true)) {
                                            ws.send(Json.obj("type", "signaling.message", "version", 1,
                                                "kind", "preflight_evidence",
                                                "endpoint_role", "host",
                                                "preflight_ready", true,
                                                "preflight_challenge", "chal-caller-1").toString());
                                        } else if ("signaling.message".equals(type)
                                                && "ice_restart".equals(m.optString("kind"))) {
                                            iceRestartSignals.incrementAndGet();
                                        }
                                    } catch (Exception e) {
                                        throw new AssertionError(e);
                                    }
                                }
                            });
                        }
                        if ("POST".equals(method) && "/v1/calls/admissions/adm-3a-1/actions".equals(path)) {
                            JSONObject body = new JSONObject(req.getBody().readUtf8());
                            if ("fallback_wss".equals(body.optString("action"))) {
                                fallbackWssPosts.incrementAndGet();
                                return new MockResponse().setBody(Json.obj(
                                    "admission_id", "adm-3a-1",
                                    "call_id", prepareCallId.get(),
                                    "media_session_id", "msess-wss-fb-1",
                                    "media_epoch", 2,
                                    "ws_path", "/api/hosted-browser-media/msess-wss-fb-1/ws",
                                    "initial_ticket", "wss-fb-ticket-1",
                                    "transport_tier", "core_wss",
                                    "action", "fallback_wss",
                                    "state", "ready",
                                    "code", "fallback_wss_ready"
                                ).toString());
                            }
                            if ("hangup".equals(body.optString("action"))) {
                                return new MockResponse().setBody(Json.obj(
                                    "admission_id", "adm-3a-1", "state", "ended", "code", "ended").toString());
                            }
                        }
                        if ("GET".equals(method) && "/api/hosted-browser-media/msess-wss-fb-1/ws".equals(path)) {
                            return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response r) { openServerSockets.add(ws); }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject m = new JSONObject(text);
                                        if ("browser.media.hello".equals(m.optString("type"))) {
                                            ws.send(Json.obj("type", "browser.media.claimed", "version", 1,
                                                "challenge", "fb-chal-1", "resume_ticket", "fb-res-1",
                                                "connection_epoch", 1).toString());
                                            ws.send(Json.obj("type", "browser.media.started", "version", 1,
                                                "purpose", "canary").toString());
                                            ws.send(Json.obj("type", "browser.media.ready", "version", 1).toString());
                                        }
                                    } catch (Exception e) {
                                        throw new AssertionError(e);
                                    }
                                }
                            });
                        }
                        if ("POST".equals(method) && "/v1/calls/admissions/adm-3a-1/commit".equals(path)) {
                            commitPosts.incrementAndGet();
                            JSONObject body = new JSONObject(req.getBody().readUtf8());
                            commitOpId.set(body.getString("operation_id"));
                            return new MockResponse().setBody(Json.obj(
                                "admission_id", "adm-3a-1",
                                "call_id", prepareCallId.get(),
                                "state", "active",
                                "code", "admitted"
                            ).toString());
                        }
                        if ("DELETE".equals(method) && "/v1/calls/admissions/adm-3a-1".equals(path)) {
                            deleteAdmissions.incrementAndGet();
                            return new MockResponse().setBody("{\"ok\":true}");
                        }
                        if ("GET".equals(method) && "/v1/calls/admissions/adm-3a-1".equals(path)) {
                            return new MockResponse().setBody(Json.obj(
                                "admission_id", "adm-3a-1", "state", "active", "call_phase", "active").toString());
                        }
                    } catch (Exception e) {
                        return new MockResponse().setResponseCode(500).setBody("{\"error\":\"" + e.getMessage() + "\"}");
                    }
                    return new MockResponse().setResponseCode(404).setBody("{\"error\":\"not found\"}");
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint("https://localhost:" + server.getPort(), Json.sha(cert.certificate().getEncoded())),
                "sess-caller", "csrf-caller");
            FakeWebRtcEngine rtc = new FakeWebRtcEngine();
            rtc.preflightShouldPass.set(webrtcPreflightPass);
            AgentService svc = newNoMicService(api, null, rtc, null);
            svc.setPublishLocalLines(false);
            try {
                JSONObject line = Json.obj(
                    "id", LINE_HOSTED, "card_id", CARD_HOSTED, "name", "Pixel Hosted",
                    "enabled", true, "execution_mode", "agent_hosted", "management", "host_only",
                    "provider_kind", "android_local_vowifi", "voice_ready", true, "execution_revision", 3);
                CallPlan plan = new CallPlan(line, "vowifi", "+10005550199", null);
                RemoteCall call = new RemoteCall(svc, api, plan, svc.io);
                setField(svc, "call", call);
                svc.addListener(() -> {
                    if ("ACTIVE".equals(call.phase) || !svc.ownsCall(call)) {
                        terminalOrActive.countDown();
                    }
                });
                call.start();
                assertTrue("Timed out waiting for RemoteCall completion", terminalOrActive.await(8, TimeUnit.SECONDS));

                assertEquals("Must never redial (only 1 POST /v1/calls/admissions)", 1, admissionPosts.get());
                if (expectActiveCommit) {
                    assertEquals("ACTIVE", call.phase);
                    assertEquals(1, commitPosts.get());
                    assertEquals("Zero-redial commit must reuse exact plan.operation", prepareOpId.get(), commitOpId.get());
                    assertTrue(call.hasLiveAudio());
                    assertTrue(call.isAudioActive());
                    assertTrue(call.canSendTone());
                    if (webrtcPreflightPass) {
                        assertEquals("WebRTC success must NEVER call fallback_wss", 0, fallbackWssPosts.get());
                        assertNotNull(call.webrtcAudio);
                        assertNull(call.audio);
                        assertEquals(0L, rtc.createdConfigs.get(0).getLong("bound_runtime_handle"));
                        assertEquals("caller", rtc.createdConfigs.get(0).getString("role"));
                        // Trigger networkChanged -> sends ice_restart over /v1/signaling/ws!
                        call.networkChanged();
                        long dl = System.currentTimeMillis() + 2_000L;
                        while (iceRestartSignals.get() == 0 && System.currentTimeMillis() < dl) Thread.sleep(20L);
                        assertEquals(1, iceRestartSignals.get());
                    } else {
                        assertEquals("Fallback allowed must issue exact 1 zero-redial fallback_wss", 1, fallbackWssPosts.get());
                        assertNull(call.webrtcAudio);
                        assertNotNull(call.audio);
                        assertEquals("msess-wss-fb-1", call.session);
                        assertEquals("core_wss", call.selectedTransportTier);
                    }
                    call.hangup();
                } else {
                    assertEquals("peer_encryption_required MUST NEVER call fallback_wss", 0, fallbackWssPosts.get());
                    assertEquals("peer_encryption_required failure must NOT commit", 0, commitPosts.get());
                    assertFalse("Call must retire cleanly on fail-closed preflight failure", svc.ownsCall(call));
                    assertEquals("Prepared admission must be released via DELETE", 1, deleteAdmissions.get());
                }
            } finally {
                svc.onDestroy();
                api.close();
                for (WebSocket sws : openServerSockets) {
                    try { sws.close(1000, null); } catch (RuntimeException ignored) {}
                }
            }
        }
    }

    @Test
    public void callerWaitsForHostPreflightEvidenceBeforeCommitAndFallsBackFastOnHostFailure() throws Exception {
        // 1. Delayed host preflight_evidence (200 ms after caller answer):
        //    /commit returns 412 hosted_media_not_ready if called before host preflight_evidence arrives!
        runHostEvidenceRaceScenario("delayed_ok", 200L);

        // 2. Host preflight_evidence{preflight_ready:false} -> fast <1.5s zero-redial fallback_wss!
        runHostEvidenceRaceScenario("host_preflight_false", 50L);

        // 3. Host transport_state{reason:"webrtc_create_failed"} (no offer) -> fast <1.5s zero-redial fallback_wss!
        runHostEvidenceRaceScenario("host_transport_create_failed", 20L);
    }

    private static void runHostEvidenceRaceScenario(String mode, long hostDelayMs) throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        AtomicInteger admissionPosts = new AtomicInteger();
        AtomicInteger fallbackWssPosts = new AtomicInteger();
        AtomicInteger commitPosts = new AtomicInteger();
        AtomicInteger commit412s = new AtomicInteger();
        AtomicBoolean hostEvidenceSent = new AtomicBoolean(false);
        AtomicBoolean hostActionScheduled = new AtomicBoolean(false);
        AtomicReference<String> prepareCallId = new AtomicReference<>("");
        CountDownLatch terminalOrActive = new CountDownLatch(1);
        List<WebSocket> openServerSockets = new CopyOnWriteArrayList<>();
        java.util.concurrent.ScheduledExecutorService mockSched =
            java.util.concurrent.Executors.newSingleThreadScheduledExecutor();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    String path = req.getPath();
                    String method = req.getMethod();
                    try {
                        if ("GET".equals(method) && path.startsWith("/v1/catalog/lines/")) {
                            return new MockResponse().setBody(Json.obj(
                                "id", LINE_HOSTED, "card_id", CARD_HOSTED, "name", "Pixel Hosted",
                                "enabled", true, "execution_mode", "agent_hosted", "management", "host_only",
                                "provider_kind", "android_local_vowifi", "host_agent_id", AGENT_ID,
                                "host_label", "Pixel-3A", "presence_state", "ready", "sms_ready", true,
                                "voice_ready", true, "execution_revision", 3
                            ).toString());
                        }
                        if ("GET".equals(method) && "/v1/lines".equals(path)) {
                            return new MockResponse().setBody(Json.obj(
                                "hosted_lines", new JSONArray().put(Json.obj(
                                    "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                                    "presence_state", "ready", "sms_ready", true, "voice_ready", true,
                                    "execution_revision", 3)),
                                "voice_routes", new JSONArray().put(Json.obj(
                                    "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                                    "execution_kind", "agent_hosted", "management_mode", "host_only",
                                    "presence_state", "ready", "voice_ready", true, "quarantined", false,
                                    "execution_revision", 3))
                            ).toString());
                        }
                        if ("POST".equals(method) && "/v1/calls/admissions".equals(path)) {
                            admissionPosts.incrementAndGet();
                            JSONObject body = new JSONObject(req.getBody().readUtf8());
                            prepareCallId.set(body.getString("call_id"));
                            return new MockResponse().setBody(Json.obj(
                                "admission_id", "adm-race-1",
                                "call_id", body.getString("call_id"),
                                "media_session_id", "msess-race-1",
                                "owner_lease_id", "lease-race-1",
                                "media_epoch", 1,
                                "transport_tier", "webrtc_direct",
                                "allowed_transports", new JSONArray().put("webrtc_direct").put("core_wss"),
                                "media_privacy_policy", "direct_allowed",
                                "peer_encryption_required", false,
                                "signaling_ws_path", "/v1/signaling/ws",
                                "signaling_grant", "grant-race-1",
                                "canary_challenge", "chal-race-1"
                            ).toString());
                        }
                        if ("GET".equals(method) && "/v1/signaling/ws".equals(path)) {
                            return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response r) { openServerSockets.add(ws); }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject m = new JSONObject(text);
                                        String type = m.optString("type");
                                        if ("signaling.auth".equals(type)) {
                                            ws.send(Json.obj("type", "signaling.ready", "version", 1,
                                                "media_session_id", "msess-race-1", "media_epoch", 1,
                                                "media_privacy_policy", "direct_allowed",
                                                "peer_encryption_required", false,
                                                "preflight_challenge", "chal-race-1").toString());
                                            if ("host_transport_create_failed".equals(mode)) {
                                                mockSched.schedule(() -> ws.send(Json.obj(
                                                    "type", "signaling.message", "version", 1,
                                                    "kind", "transport_state",
                                                    "endpoint_role", "host",
                                                    "reason", "webrtc_create_failed"
                                                ).toString()), hostDelayMs, TimeUnit.MILLISECONDS);
                                            } else {
                                                ws.send(Json.obj("type", "signaling.message", "version", 1,
                                                    "kind", "offer", "sdp", "v=0\r\na=ice-ufrag:ufragHost1\r\n",
                                                    "username_fragment", "ufragHost1").toString());
                                            }
                                        } else if ("signaling.message".equals(type)
                                                && "answer".equals(m.optString("kind"))
                                                && hostActionScheduled.compareAndSet(false, true)) {
                                            if ("delayed_ok".equals(mode)) {
                                                // Echo caller role first to prove caller-role frame is ignored!
                                                ws.send(Json.obj("type", "signaling.message", "version", 1,
                                                    "kind", "preflight_evidence",
                                                    "endpoint_role", "caller",
                                                    "preflight_ready", true).toString());
                                                mockSched.schedule(() -> {
                                                    hostEvidenceSent.set(true);
                                                    ws.send(Json.obj("type", "signaling.message", "version", 1,
                                                        "kind", "preflight_evidence",
                                                        "endpoint_role", "host",
                                                        "preflight_ready", true,
                                                        "preflight_challenge", "chal-race-1").toString());
                                                }, hostDelayMs, TimeUnit.MILLISECONDS);
                                            } else if ("host_preflight_false".equals(mode)) {
                                                mockSched.schedule(() -> ws.send(Json.obj(
                                                    "type", "signaling.message", "version", 1,
                                                    "kind", "preflight_evidence",
                                                    "endpoint_role", "host",
                                                    "preflight_ready", false,
                                                    "reason", "preflight_timeout"
                                                ).toString()), hostDelayMs, TimeUnit.MILLISECONDS);
                                            }
                                        }
                                    } catch (Exception e) {
                                        throw new AssertionError(e);
                                    }
                                }
                            });
                        }
                        if ("POST".equals(method) && "/v1/calls/admissions/adm-race-1/actions".equals(path)) {
                            JSONObject body = new JSONObject(req.getBody().readUtf8());
                            if ("fallback_wss".equals(body.optString("action"))) {
                                fallbackWssPosts.incrementAndGet();
                                return new MockResponse().setBody(Json.obj(
                                    "admission_id", "adm-race-1",
                                    "call_id", prepareCallId.get(),
                                    "media_session_id", "msess-race-fb-1",
                                    "media_epoch", 2,
                                    "ws_path", "/api/hosted-browser-media/msess-race-fb-1/ws",
                                    "initial_ticket", "wss-race-ticket-1",
                                    "transport_tier", "core_wss",
                                    "action", "fallback_wss",
                                    "state", "ready",
                                    "code", "fallback_wss_ready"
                                ).toString());
                            }
                            if ("hangup".equals(body.optString("action"))) {
                                return new MockResponse().setBody(Json.obj(
                                    "admission_id", "adm-race-1", "state", "ended", "code", "ended").toString());
                            }
                        }
                        if ("GET".equals(method) && "/api/hosted-browser-media/msess-race-fb-1/ws".equals(path)) {
                            return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response r) { openServerSockets.add(ws); }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject m = new JSONObject(text);
                                        if ("browser.media.hello".equals(m.optString("type"))) {
                                            ws.send(Json.obj("type", "browser.media.claimed", "version", 1,
                                                "challenge", "fb-chal-1", "resume_ticket", "fb-res-1",
                                                "connection_epoch", 1).toString());
                                            ws.send(Json.obj("type", "browser.media.started", "version", 1,
                                                "purpose", "canary").toString());
                                            ws.send(Json.obj("type", "browser.media.ready", "version", 1).toString());
                                        }
                                    } catch (Exception e) {
                                        throw new AssertionError(e);
                                    }
                                }
                            });
                        }
                        if ("POST".equals(method) && "/v1/calls/admissions/adm-race-1/commit".equals(path)) {
                            commitPosts.incrementAndGet();
                            if ("delayed_ok".equals(mode) && !hostEvidenceSent.get()) {
                                commit412s.incrementAndGet();
                                return new MockResponse().setResponseCode(412)
                                    .setBody("{\"code\":\"hosted_media_not_ready\",\"error\":\"host preflight not ready\"}");
                            }
                            return new MockResponse().setBody(Json.obj(
                                "admission_id", "adm-race-1",
                                "call_id", prepareCallId.get(),
                                "state", "active",
                                "code", "admitted"
                            ).toString());
                        }
                        if ("DELETE".equals(method) && "/v1/calls/admissions/adm-race-1".equals(path)) {
                            return new MockResponse().setBody("{\"ok\":true}");
                        }
                    } catch (Exception e) {
                        return new MockResponse().setResponseCode(500).setBody("{\"error\":\"" + e.getMessage() + "\"}");
                    }
                    return new MockResponse().setResponseCode(404).setBody("{\"error\":\"not found\"}");
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint("https://localhost:" + server.getPort(), Json.sha(cert.certificate().getEncoded())),
                "sess-caller", "csrf-caller");
            FakeWebRtcEngine rtc = new FakeWebRtcEngine();
            rtc.localType.set("host");
            rtc.remoteType.set("host");
            AgentService svc = newNoMicService(api, null, rtc, null);
            svc.setPublishLocalLines(false);
            try {
                JSONObject line = Json.obj(
                    "id", LINE_HOSTED, "card_id", CARD_HOSTED, "name", "Pixel Hosted",
                    "enabled", true, "execution_mode", "agent_hosted", "management", "host_only",
                    "provider_kind", "android_local_vowifi", "voice_ready", true, "execution_revision", 3);
                CallPlan plan = new CallPlan(line, "vowifi", "+10005550199", null);
                RemoteCall call = new RemoteCall(svc, api, plan, svc.io);
                setField(svc, "call", call);
                svc.addListener(() -> {
                    if ("ACTIVE".equals(call.phase) || !svc.ownsCall(call)) {
                        terminalOrActive.countDown();
                    }
                });
                long startMs = System.currentTimeMillis();
                call.start();
                assertTrue("Timed out in mode=" + mode, terminalOrActive.await(6, TimeUnit.SECONDS));
                long elapsedMs = System.currentTimeMillis() - startMs;

                assertEquals("Zero redials (1 admission POST) in mode=" + mode, 1, admissionPosts.get());
                assertEquals("ACTIVE", call.phase);
                assertEquals(1, commitPosts.get());
                if ("delayed_ok".equals(mode)) {
                    assertEquals("Commit MUST wait for host preflight_evidence (0 HTTP 412s)", 0, commit412s.get());
                    assertEquals("Must NOT fall back to WSS when host preflight arrives", 0, fallbackWssPosts.get());
                    assertNotNull(call.webrtcAudio);
                    assertNull(call.audio);
                } else {
                    assertEquals("Host failure must trigger 1 zero-redial fallback_wss in mode=" + mode, 1, fallbackWssPosts.get());
                    assertEquals("core_wss", call.selectedTransportTier);
                    assertTrue("Fast host failure fallback must finish in <1.5s (took " + elapsedMs + "ms) in mode=" + mode,
                        elapsedMs < 1_500L);
                }
                call.hangup();
            } finally {
                mockSched.shutdownNow();
                svc.onDestroy();
                api.close();
                for (WebSocket sws : openServerSockets) {
                    try { sws.close(1000, null); } catch (RuntimeException ignored) {}
                }
            }
        }
    }
}
