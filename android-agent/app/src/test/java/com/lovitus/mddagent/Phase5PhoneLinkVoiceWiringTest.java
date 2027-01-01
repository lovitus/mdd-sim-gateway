package com.lovitus.mddagent;

import android.content.Context;
import android.os.IBinder;

import com.lovitus.mddagent.local.DeviceVoiceCallArbiter;
import com.lovitus.mddagent.local.HostedVoiceSessionManager;
import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.PhoneLinkCompanionController;
import com.lovitus.mddagent.local.PolyphaseResampler16k8k;
import com.lovitus.mddagent.local.WebRtcEngineClient;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback;
import com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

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
 * End-to-end JVM unit tests for pre-deploy PhoneLink voice control/media wiring,
 * WebRTC bridging, watchdog routing, inbound call events, and 1-click hosted enrollment.
 */
public class Phase5PhoneLinkVoiceWiringTest {

    private static final String PL_ICCID = "8944110000000005911";
    private static final String LINE_PL = "hosted-" + PL_ICCID;
    private static final String AGENT_ID = "android-pl-voice-host";
    private static final String AGENT_TOKEN = "tok-pl-voice-1234567890123456789012345678";
    private static final String MEDIA_TOKEN = "media-tok-pl-123456789012345678901234567890";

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

    private static byte[] syntheticPcm(int len, byte fill) {
        byte[] out = new byte[len];
        Arrays.fill(out, fill);
        return out;
    }

    private static JSONObject pollKind(BlockingQueue<JSONObject> q, String kind, long sec) throws Exception {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(sec);
        while (System.nanoTime() < deadline) {
            long rem = Math.max(10L, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime()));
            JSONObject item = q.poll(rem, TimeUnit.MILLISECONDS);
            if (item == null) return null;
            if (kind.equals(item.optString("kind"))) return item;
        }
        return null;
    }

    private static JSONObject pollNewTelephonyEvent(BlockingQueue<JSONObject> q, String excludeOriginEventId, long sec) throws Exception {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(sec);
        while (System.nanoTime() < deadline) {
            long rem = Math.max(10L, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime()));
            JSONObject item = q.poll(rem, TimeUnit.MILLISECONDS);
            if (item == null) return null;
            if ("telephony_event".equals(item.optString("kind"))) {
                JSONObject ev = item.optJSONObject("telephony_event");
                if (ev != null && (excludeOriginEventId == null || excludeOriginEventId.isEmpty()
                        || !excludeOriginEventId.equals(ev.optString("origin_event_id")))) {
                    return ev;
                }
            }
        }
        return null;
    }

    private static JSONObject pollMediaSignalKind(BlockingQueue<JSONObject> q, String sigKind, long sec) throws Exception {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(sec);
        while (System.nanoTime() < deadline) {
            long rem = Math.max(10L, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime()));
            JSONObject item = q.poll(rem, TimeUnit.MILLISECONDS);
            if (item == null) return null;
            if ("media_signal".equals(item.optString("kind"))) {
                JSONObject sig = item.optJSONObject("media_signal");
                if (sig != null && sigKind.equals(sig.optString("kind"))) return item;
            }
        }
        return null;
    }

    private static String voiceReadyCompanionStatusJson() {
        return Json.obj(
            "state", "VOICE_READY",
            "sms_ready", true,
            "voice_ready", true,
            "downlink_ready", true,
            "uplink_ready", true,
            "single_sim_dedicated_voice_enabled", true,
            "subscriptions", new JSONArray().put(Json.obj(
                "sub_id", 7,
                "slot_index", 0,
                "sub_generation", 4L,
                "iccid", PL_ICCID,
                "iccid_valid", true,
                "msisdn", "+10005550911",
                "display_name", "Spare SIM",
                "runtime_id", "android-pl-7-voice",
                "runtime_generation", "pl-g4"
            ))
        ).toString();
    }

    private static final class VoiceFakeCompanionBinder implements IMddPhoneLinkCompanion, IBinder {
        final AtomicReference<String> statusJson = new AtomicReference<>(voiceReadyCompanionStatusJson());
        final AtomicBoolean binderAlive = new AtomicBoolean(true);
        final AtomicReference<DeathRecipient> deathRecipient = new AtomicReference<>();
        final AtomicInteger prepareCalls = new AtomicInteger();
        final AtomicInteger dialCalls = new AtomicInteger();
        final AtomicInteger answerCalls = new AtomicInteger();
        final AtomicInteger rejectCalls = new AtomicInteger();
        final AtomicInteger renewCalls = new AtomicInteger();
        final AtomicInteger hangupCalls = new AtomicInteger();
        final AtomicInteger probeIdleCalls = new AtomicInteger();
        final AtomicBoolean hangupEndingUnknown = new AtomicBoolean(false);
        final AtomicReference<String> probeStatus = new AtomicReference<>("still_active");
        final BlockingQueue<byte[]> uplinkPcm16k = new LinkedBlockingQueue<>();
        final List<JSONObject> dialRequests = new CopyOnWriteArrayList<>();
        final List<JSONObject> answerRequests = new CopyOnWriteArrayList<>();
        final List<JSONObject> rejectRequests = new CopyOnWriteArrayList<>();
        final List<String> hangupReasons = new CopyOnWriteArrayList<>();
        final AtomicReference<CountDownLatch> answerEnteredLatch = new AtomicReference<>();
        final AtomicReference<CountDownLatch> answerReleaseLatch = new AtomicReference<>();
        final AtomicInteger reconcileCalls = new AtomicInteger();
        final AtomicLong lastReconcileSinceMs = new AtomicLong(-1L);
        final AtomicReference<String> reconcileResponseJson = new AtomicReference<>("{\"ok\":true,\"messages\":[]}");
        final AtomicReference<java.util.function.Function<JSONObject, String>> prepareHandler = new AtomicReference<>();

        void simulateBinderDeath() {
            binderAlive.set(false);
            DeathRecipient dr = deathRecipient.get();
            if (dr != null) dr.binderDied();
        }

        @Override public IBinder asBinder() { return this; }
        @Override public String getInterfaceDescriptor() { return IMddPhoneLinkCompanion.DESCRIPTOR; }
        @Override public boolean pingBinder() { return binderAlive.get(); }
        @Override public boolean isBinderAlive() { return binderAlive.get(); }
        @Override public android.os.IInterface queryLocalInterface(String descriptor) { return this; }
        @Override public void dump(java.io.FileDescriptor fd, String[] args) {}
        @Override public void dumpAsync(java.io.FileDescriptor fd, String[] args) {}
        @Override public boolean transact(int code, android.os.Parcel data, android.os.Parcel reply, int flags) { return false; }
        @Override public void linkToDeath(DeathRecipient recipient, int flags) { deathRecipient.set(recipient); }
        @Override public boolean unlinkToDeath(DeathRecipient recipient, int flags) { deathRecipient.compareAndSet(recipient, null); return true; }

        @Override public String getStatusJson() { return statusJson.get(); }
        @Override public void registerCallback(IMddPhoneLinkCallback callback) {}
        @Override public void unregisterCallback(IMddPhoneLinkCallback callback) {}
        @Override public String sendSmsJson(String requestJson) {
            return "{\"accepted\":true,\"parts_total\":1,\"parts_submitted\":1,\"possibly_dispatched\":true,\"delivery_state\":\"submitted\"}";
        }
        @Override public String reconcileInboundSmsJson(long since, int limit) {
            reconcileCalls.incrementAndGet();
            lastReconcileSinceMs.set(since);
            return reconcileResponseJson.get();
        }
        @Override public String configureVoiceJson(String cfg) { return "{\"ok\":true}"; }
        @Override public String prepareVoiceCallJson(String req) {
            prepareCalls.incrementAndGet();
            java.util.function.Function<JSONObject, String> h = prepareHandler.get();
            if (h != null) {
                try {
                    return h.apply(new JSONObject(req));
                } catch (Exception ignored) {}
            }
            return "{\"accepted\":true,\"downlink_ready\":true,\"uplink_ready\":true}";
        }
        @Override public String dialVoiceCallJson(String req) {
            dialCalls.incrementAndGet();
            try { dialRequests.add(new JSONObject(req)); } catch (Exception ignored) {}
            return "{\"accepted\":true,\"code\":\"admitted\",\"downlink_ready\":true,\"uplink_ready\":true}";
        }
        @Override public String answerVoiceCallJson(String req) {
            answerCalls.incrementAndGet();
            try { answerRequests.add(new JSONObject(req)); } catch (Exception ignored) {}
            CountDownLatch entered = answerEnteredLatch.get();
            if (entered != null) entered.countDown();
            CountDownLatch release = answerReleaseLatch.get();
            if (release != null) {
                try { release.await(5, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
            }
            return "{\"accepted\":true,\"code\":\"accepted\",\"downlink_ready\":true,\"uplink_ready\":true}";
        }
        @Override public String rejectVoiceCallJson(String req) {
            rejectCalls.incrementAndGet();
            try { rejectRequests.add(new JSONObject(req)); } catch (Exception ignored) {}
            return "{\"accepted\":true,\"call_phase\":\"rejected\"}";
        }
        @Override public String executeEsimJson(String requestJson) {
            return "{\"ok\":true}";
        }
        @Override public String renewVoiceLeaseJson(String callId, long seq, int ttl) {
            renewCalls.incrementAndGet();
            return "{\"accepted\":true,\"renewal_seq\":" + seq + "}";
        }
        @Override public String hangupVoiceCallJson(String callId, String reason) {
            hangupCalls.incrementAndGet();
            hangupReasons.add(reason == null ? "" : reason);
            if (hangupEndingUnknown.get()) {
                return "{\"accepted\":false,\"call_phase\":\"ending_unknown\",\"ending_unknown\":true,\"error_code\":\"ending_unknown\"}";
            }
            return "{\"accepted\":true,\"call_phase\":\"ended\",\"ending_unknown\":false}";
        }
        @Override public String probeVoiceIdleJson(String callId) {
            probeIdleCalls.incrementAndGet();
            return "{\"status\":\"" + probeStatus.get() + "\",\"quarantined\":" + (!"idle".equals(probeStatus.get())) + "}";
        }
        @Override public void pushUplinkPcm16k(String callId, byte[] pcm640) {
            if (pcm640 != null) uplinkPcm16k.add(pcm640.clone());
        }
    }

    private static final class FakePhoneLinkWebRtcEngine implements WebRtcEngineClient {
        final AtomicLong seq = new AtomicLong(500L);
        final AtomicInteger destroyCount = new AtomicInteger();
        final AtomicInteger promoteCount = new AtomicInteger();
        final List<JSONObject> createdConfigs = new CopyOnWriteArrayList<>();
        final AtomicReference<MddCoreBridge.AudioCallbacks> lastAudioCb = new AtomicReference<>();
        final AtomicReference<MddCoreBridge.EventCallbacks> lastEventCb = new AtomicReference<>();
        final BlockingQueue<byte[]> pushedWebRtcUplink = new LinkedBlockingQueue<>();

        @Override public long create(MddCoreBridge.AudioCallbacks audio, MddCoreBridge.EventCallbacks events,
                                     MddCoreBridge.DnsCallbacks dns, long netHandle, String configJson) {
            lastAudioCb.set(audio);
            lastEventCb.set(events);
            try { createdConfigs.add(new JSONObject(configJson)); } catch (Exception ignored) {}
            return seq.incrementAndGet();
        }
        @Override public void destroy(long handle) { destroyCount.incrementAndGet(); }
        @Override public String createOffer(long handle) {
            return "{\"ok\":true,\"type\":\"offer\",\"sdp\":\"v=0\\r\\na=ice-ufrag:ufragPlHost1\\r\\n\",\"username_fragment\":\"ufragPlHost1\"}";
        }
        @Override public String restartIce(long handle) {
            return "{\"ok\":true,\"type\":\"offer\",\"sdp\":\"v=0\\r\\na=ice-ufrag:ufragPlRestart\\r\\n\",\"username_fragment\":\"ufragPlRestart\"}";
        }
        @Override public String acceptOffer(long handle, String offerSdp) {
            return "{\"ok\":true,\"type\":\"answer\",\"sdp\":\"v=0\\r\\n\",\"username_fragment\":\"ufragAns\"}";
        }
        @Override public String acceptAnswer(long handle, String answerSdp) { return "{\"ok\":true}"; }
        @Override public String addCandidate(long handle, String candidateJson) { return "{\"ok\":true}"; }
        @Override public String runPreflight(long handle, String challenge, int timeoutMs) {
            return "{\"ok\":true,\"ready\":true,\"matched_frames\":3,\"local_type\":\"host\",\"remote_type\":\"host\"}";
        }
        @Override public String promoteLive(long handle) {
            promoteCount.incrementAndGet();
            return "{\"ok\":true}";
        }
        @Override public int pushUplinkPcm(long handle, byte[] pcm, int length) {
            if (pcm != null && length > 0) pushedWebRtcUplink.add(Arrays.copyOf(pcm, length));
            return length;
        }
        @Override public long activeNetworkHandle(Context context) { return 42L; }
        @Override public MddCoreBridge.DnsCallbacks networkScopedDns(Context context) { return host -> new String[0]; }
        @Override public String activeDnsServersJson(Context context) { return "[]"; }
    }

    @Test
    public void phoneLinkDownlinkQueueDrainsAllBufferedFrames() {
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        // Queue 3 frames while listener is null, then attach listener and push a 4th frame:
        // all 4 frames must drain in order without leaving stale frames stuck in downlinkQueue8k!
        for (int i = 0; i < 3; i++) {
            plc.handleDownlinkPcm16k("plcall-q", syntheticPcm(PolyphaseResampler16k8k.FRAME_BYTES_16K, (byte) (i + 1)));
        }
        List<byte[]> received = new CopyOnWriteArrayList<>();
        plc.setListener(new PhoneLinkCompanionController.Listener() {
            @Override public void onCompanionChanged() {}
            @Override public void onInboundSmsEnqueued(com.lovitus.mddagent.local.PhoneLinkSmsDeduplicator.DedupeResult result) {}
            @Override public void onVoiceEvent(JSONObject event) {}
            @Override public void onDownlinkPcm8k(String callId, byte[] pcm320) { received.add(pcm320); }
        });
        plc.handleDownlinkPcm16k("plcall-q", syntheticPcm(PolyphaseResampler16k8k.FRAME_BYTES_16K, (byte) 4));
        assertEquals("handleDownlinkPcm16k must drain ALL queued 8 kHz frames", 4, received.size());
    }

    @Test
    public void phoneLinkWssVoiceLifecycleCanaryDuplexPcmRenewLeaseAndHangup() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        BlockingQueue<ByteString> mediaDownlink = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();
        AtomicReference<WebSocket> mediaWs = new AtomicReference<>();
        CountDownLatch mediaOpened = new CountDownLatch(1);

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    if ("/v1/agent/ws".equals(req.getPath())) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject obj = new JSONObject(text);
                                        if ("hello".equals(obj.optString("kind"))) {
                                            ws.send("{\"kind\":\"hello_ack\"}");
                                        }
                                        agentFrames.add(obj);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if ("/v1/agent/media/ws".equals(req.getPath())) {
                        String sess = req.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                mediaWs.set(ws);
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                                mediaOpened.countDown();
                            }
                            @Override public void onMessage(WebSocket ws, ByteString bytes) { mediaDownlink.add(bytes); }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-plv", "csrf-plv");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-plv", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-PL"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                assertEquals("phonelink_internal_sim", fact.getString("provider_kind"));
                assertTrue(fact.getBoolean("voice_ready"));

                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. observe_status
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-obs",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-obs",
                        "action", "observe_status", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence)).toString());
                JSONObject obsResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(obsResp.getBoolean("accepted"));
                assertTrue(obsResp.getBoolean("voice_ready"));

                // 2. prepare_media -> HeadlessNetworkAudioBridge CANARY + plc.prepareVoiceCall
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-prep",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-prep",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-wss-1", "media_session_id", "msess-pl-1",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-pl-1",
                        "audio_format", Json.obj("sample_rate_hz", 8000, "channels", 1,
                            "encoding", "pcm_s16le", "frame_duration_ms", 20))).toString());
                JSONObject prepResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("prepare_media failed: " + prepResp, prepResp.getBoolean("accepted"));
                assertEquals(1, fakeBinder.prepareCalls.get());
                assertTrue(mediaOpened.await(3, TimeUnit.SECONDS));

                // Canary echoes on WSS without reaching Companion uplink!
                byte[] canary = syntheticPcm(320, (byte) 0x19);
                mediaWs.get().send(ByteString.of(canary));
                assertArrayEquals(canary, mediaDownlink.poll(3, TimeUnit.SECONDS).toByteArray());
                assertEquals(0, fakeBinder.uplinkPcm16k.size());

                // 3. dial -> switchToLiveCall + plc.dialVoiceCall + hostedVoice.admitRemoteLease
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-dial",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-dial",
                        "action", "dial", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-wss-1", "media_session_id", "msess-pl-1",
                        "callee", "+10005550199", "lease_ttl_seconds", 15)).toString());
                JSONObject dialResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("dial failed: " + dialResp, dialResp.getBoolean("accepted"));
                assertEquals("admitted", dialResp.getJSONObject("dial_result").getString("code"));
                assertEquals(1, fakeBinder.dialCalls.get());
                assertTrue(svc.hostedVoiceManager().isActiveRemoteCall("plcall-wss-1"));

                // 4. Live bidirectional PCM: WSS 320B -> Companion 640B 16kHz; Companion 640B -> WSS 320B!
                mediaWs.get().send(ByteString.of(syntheticPcm(320, (byte) 0x2A)));
                byte[] up16 = fakeBinder.uplinkPcm16k.poll(3, TimeUnit.SECONDS);
                assertNotNull("Expected 16 kHz upsampled PCM at Companion", up16);
                assertEquals(640, up16.length);

                plc.handleDownlinkPcm16k("plcall-wss-1", syntheticPcm(640, (byte) 0x3C));
                ByteString dl8 = mediaDownlink.poll(3, TimeUnit.SECONDS);
                assertNotNull("Expected 8 kHz downsampled PCM at Core WSS", dl8);
                assertEquals(320, dl8.size());

                // 5. renew_lease renews BOTH hostedVoice and Companion!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-ren",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-ren",
                        "action", "renew_lease", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-wss-1", "renewal_seq", 2, "lease_ttl_seconds", 15)).toString());
                JSONObject renResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(renResp.getBoolean("accepted"));
                assertEquals(2L, renResp.getLong("renewal_seq"));
                assertEquals(1, fakeBinder.renewCalls.get());

                // 6. hangup closes media, calls Companion hangup, clears hostedVoice lease!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-hang",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-hang",
                        "action", "hangup", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-wss-1")).toString());
                JSONObject hangResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(hangResp.getBoolean("accepted"));
                assertEquals("ended", hangResp.getString("call_phase"));
                assertEquals(1, fakeBinder.hangupCalls.get());
                assertFalse(svc.hostedVoiceManager().isActiveRemoteCall("plcall-wss-1"));
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void phoneLinkWebRtcBridgingInboundEventsAnswerRejectAndWatchdogQuarantine() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        FakePhoneLinkWebRtcEngine fakeRtc = new FakePhoneLinkWebRtcEngine();

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject obj = new JSONObject(text);
                            if ("hello".equals(obj.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                            if ("telephony_event".equals(obj.optString("kind"))) {
                                String oid = obj.getJSONObject("telephony_event").getString("origin_event_id");
                                ws.send(Json.obj("kind", "telephony_event_ack", "telephony_event_ack",
                                    Json.obj("schema_version", 1, "origin_event_id", oid, "accepted", true)).toString());
                            }
                            agentFrames.add(obj);
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-plrtc", "csrf-plrtc");
            AgentService svc = new AgentService();
            AtomicLong fakeClock = new AtomicLong(500_000L);
            svc.hostedVoiceManager().setClockForTest(fakeClock::get);
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setWebRtcEngineClientForTest(fakeRtc);
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-plrtc", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-RTC"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. Companion incoming_call -> buildPhoneLinkVoiceEventEnvelope (phonelink_internal_sim, fence)
                plc.handleVoiceEventJson(Json.obj("kind", "incoming_call", "call_id", "plcall-in-9",
                    "incoming_event_id", "in-pl-9", "card_id", PL_ICCID, "caller", "+10005550177",
                    "observed_at_ms", 1_700_000_001_000L).toString());
                JSONObject incEv = pollKind(agentFrames, "telephony_event", 5).getJSONObject("telephony_event");
                assertEquals("incoming_call", incEv.getString("kind"));
                assertEquals("phonelink_internal_sim", incEv.getString("provider_kind"));
                assertEquals("ringing_in", incEv.getString("call_state"));
                assertEquals(1L, incEv.getJSONObject("fence").getLong("reader_ownership_generation"));
                assertEquals(4L, incEv.getJSONObject("fence").getLong("sim_session_generation"));

                // 2. reject telephony_request routes to Companion rejectVoiceCallJson
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-rej",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-rej",
                        "action", "reject", "line_id", LINE_PL, "card_id", PL_ICCID, "fence", fence,
                        "call_id", "plcall-in-9", "incoming_event_id", "in-pl-9")).toString());
                JSONObject rejResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(rejResp.getBoolean("accepted"));
                assertEquals("rejected", rejResp.getString("call_phase"));
                assertEquals(1, fakeBinder.rejectCalls.get());

                // 3. PhoneLink prepare_webrtc -> NO bound_runtime_handle, binds plDownlinkAudioCb -> answer -> duplex PCM!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-pl-prep", "call_id", "plcall-rtc-1",
                    "operation_id", "op-pl-rtc-1", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-pl-rtc-1", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "prepare_webrtc",
                    "media_privacy_policy", "direct_allowed", "preflight_challenge", "chal-pl-rtc"
                )).toString());
                JSONObject offerEnv = pollMediaSignalKind(agentFrames, "offer", 5);
                assertNotNull("Expected offer for PhoneLink WebRTC", offerEnv);
                assertFalse("PhoneLink WebRTC cfg must NOT contain bound_runtime_handle",
                    fakeRtc.createdConfigs.get(0).has("bound_runtime_handle"));
                assertNotNull("PhoneLink WebRTC must bind plDownlinkAudioCb", fakeRtc.lastAudioCb.get());
                assertEquals(1, fakeBinder.prepareCalls.get());

                // Answer telephony_request promotes WebRTC live + answers Companion!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-ans",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-rtc-1",
                        "action", "answer", "line_id", LINE_PL, "card_id", PL_ICCID, "fence", fence,
                        "call_id", "plcall-rtc-1", "media_session_id", "msess-pl-rtc-1",
                        "incoming_event_id", "in-pl-rtc-1", "lease_ttl_seconds", 15)).toString());
                JSONObject ansResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("answer failed: " + ansResp, ansResp.getBoolean("accepted"));
                assertEquals("accepted", ansResp.getJSONObject("answer_result").getString("code"));
                assertEquals(1, fakeRtc.promoteCount.get());
                assertEquals(1, fakeBinder.answerCalls.get());

                // Bidirectional WebRTC <-> Companion PCM!
                fakeRtc.lastAudioCb.get().onDownlinkPcm(syntheticPcm(320, (byte) 0x55));
                byte[] plUp16 = fakeBinder.uplinkPcm16k.poll(3, TimeUnit.SECONDS);
                assertNotNull(plUp16);
                assertEquals(640, plUp16.length);

                plc.handleDownlinkPcm16k("plcall-rtc-1", syntheticPcm(640, (byte) 0x66));
                byte[] rtcUp8 = fakeRtc.pushedWebRtcUplink.poll(3, TimeUnit.SECONDS);
                assertNotNull("Companion downlink must feed webRtcEngineClient.pushUplinkPcm", rtcUp8);
                assertEquals(320, rtcUp8.length);

                // 4. Watchdog expiry on PhoneLink call routes PHYSICAL_CARRIER_HANGUP + PROBE_CARRIER_IDLE to plc!
                fakeBinder.hangupEndingUnknown.set(true);
                fakeClock.addAndGet(16_000L);
                svc.runHostedVoiceWatchdogTick();
                long deadline = System.currentTimeMillis() + 3000;
                while (fakeBinder.hangupCalls.get() == 0 && System.currentTimeMillis() < deadline) Thread.sleep(15);
                assertEquals("Watchdog must route PhoneLink hangup to Companion", 1, fakeBinder.hangupCalls.get());
                while (!svc.hostedVoiceManager().isQuarantined() && System.currentTimeMillis() < deadline) Thread.sleep(15);
                assertTrue(svc.hostedVoiceManager().isQuarantined());
                assertTrue("Watchdog hangup must close WebRTC handle", fakeRtc.destroyCount.get() >= 1);

                fakeBinder.probeStatus.set("idle");
                fakeClock.addAndGet(3_000L);
                svc.runHostedVoiceWatchdogTick();
                deadline = System.currentTimeMillis() + 3000;
                while (svc.hostedVoiceManager().isQuarantined() && System.currentTimeMillis() < deadline) Thread.sleep(15);
                assertFalse("Idle probe from Companion must clear quarantine", svc.hostedVoiceManager().isQuarantined());
                assertTrue(fakeBinder.probeIdleCalls.get() >= 1);

                JSONObject recEv = pollNewTelephonyEvent(agentFrames, incEv.getString("origin_event_id"), 5);
                assertNotNull("Expected ended_reconciled telephony_event", recEv);
                assertEquals("call_state_changed", recEv.getString("kind"));
                assertEquals("ended_reconciled", recEv.getString("call_state"));
                assertTrue(recEv.getBoolean("reconciled"));
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void oneClickEnrollAndSetPublishLocalLinesIssuesCredPreservesShareFalseAndBlocksMember() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        AtomicInteger enrollPosts = new AtomicInteger();
        AtomicReference<JSONObject> lastEnrollBody = new AtomicReference<>();
        CountDownLatch agentHello = new CountDownLatch(1);
        AtomicReference<String> wsCaps = new AtomicReference<>("");

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    if ("POST".equals(req.getMethod()) && "/api/auth/agent-credentials".equals(req.getPath())) {
                        enrollPosts.incrementAndGet();
                        try {
                            JSONObject body = new JSONObject(req.getBody().readUtf8());
                            lastEnrollBody.set(body);
                            return new MockResponse().setBody(Json.obj(
                                "agent_id", body.getString("agent_id"),
                                "agent_token", "tok-1click-1234567890123456789012345678"
                            ).toString());
                        } catch (Exception e) {
                            return new MockResponse().setResponseCode(400);
                        }
                    }
                    if ("/v1/agent/ws".equals(req.getPath())) {
                        wsCaps.set(req.getHeader("X-MDD-Agent-Capabilities"));
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        if ("hello".equals(new JSONObject(text).optString("kind"))) {
                                            ws.send("{\"kind\":\"hello_ack\"}");
                                            agentHello.countDown();
                                        }
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-1click", "csrf-1click");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "sharing", false);
            setField(svc, "publishLocalLines", false);
            setField(svc, "config", Json.obj("token", "sess-1click", "role", "owner", "principal_id", "owner-1"));

            try {
                // 1. Direct setPublishLocalLines(true) MUST still refuse fail-closed when !hasAgentCredential()!
                svc.setPublishLocalLines(true);
                assertFalse(svc.publishLocalLines());
                assertEquals(0, enrollPosts.get());

                // 2. Member role refused fail-closed by enrollAndSetPublishLocalLines(true)!
                setField(svc, "config", Json.obj("token", "sess-1click", "role", "member", "principal_id", "mem-1"));
                svc.enrollAndSetPublishLocalLines(true);
                assertFalse(svc.publishLocalLines());
                assertEquals(0, enrollPosts.get());

                // 3. Owner role: 1-click enrollAndSetPublishLocalLines(true) auto-enrolls credential,
                //    preserves share=false, creates ZERO ReaderHub, and connects /v1/agent/ws!
                setField(svc, "config", Json.obj("token", "sess-1click", "role", "owner", "principal_id", "owner-1"));
                svc.enrollAndSetPublishLocalLines(true);

                assertTrue("Expected /v1/agent/ws hello after 1-click enrollment", agentHello.await(5, TimeUnit.SECONDS));
                assertEquals(1, enrollPosts.get());
                assertEquals("issue", lastEnrollBody.get().getString("action"));
                assertTrue(svc.hasAgentCredential());
                assertTrue(svc.publishLocalLines());
                assertFalse("1-click hosted enrollment MUST preserve share=false", svc.sharing());
                assertFalse("Persisted share must remain false", svc.config().optBoolean("share", false));
                assertEquals("owner-1", svc.config().optString("agent_owner_principal_id"));
                assertNull("ZERO ReaderHub may be created when share=false", getField(svc, "hub"));
                assertEquals("hosted-telephony-v1,webrtc-media-v1", wsCaps.get());
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void fallbackWssArrivingAfterPrepareMediaDoesNotKillPreparedWssSessionAndEnrichedIncomingPreservesId() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        FakePhoneLinkWebRtcEngine fakeRtc = new FakePhoneLinkWebRtcEngine();

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();
        CountDownLatch wssMediaOpened = new CountDownLatch(1);

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    if ("/v1/agent/ws".equals(req.getPath())) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject obj = new JSONObject(text);
                                        if ("hello".equals(obj.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        if ("telephony_event".equals(obj.optString("kind"))) {
                                            String oid = obj.getJSONObject("telephony_event").getString("origin_event_id");
                                            ws.send(Json.obj("kind", "telephony_event_ack", "telephony_event_ack",
                                                Json.obj("schema_version", 1, "origin_event_id", oid, "accepted", true)).toString());
                                        }
                                        agentFrames.add(obj);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if ("/v1/agent/media/ws".equals(req.getPath())) {
                        String sess = req.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                                wssMediaOpened.countDown();
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-fb", "csrf-fb");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setWebRtcEngineClientForTest(fakeRtc);
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-fb", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-FB"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. Duplicate ringing enrichment reuses exact same (call_id, incoming_event_id) across both telephony_events!
                plc.handleVoiceEventJson(Json.obj("kind", "incoming_call", "call_id", "plcall-enrich-1",
                    "incoming_event_id", "in-pl-enrich-1", "card_id", PL_ICCID, "caller", "",
                    "observed_at_ms", 1_700_000_010_000L).toString());
                JSONObject ev1 = pollKind(agentFrames, "telephony_event", 5).getJSONObject("telephony_event");
                assertEquals("plcall-enrich-1", ev1.getString("call_id"));
                assertEquals("in-pl-enrich-1", ev1.getString("incoming_event_id"));
                assertEquals("", ev1.optString("caller"));

                plc.handleVoiceEventJson(Json.obj("kind", "incoming_call", "call_id", "plcall-enrich-1",
                    "incoming_event_id", "in-pl-enrich-1", "card_id", PL_ICCID, "caller", "+10005550166",
                    "observed_at_ms", 1_700_000_010_050L).toString());
                JSONObject ev2 = pollNewTelephonyEvent(agentFrames, ev1.getString("origin_event_id"), 5);
                assertNotNull("Expected enriched incoming_call telephony_event", ev2);
                assertEquals("plcall-enrich-1", ev2.getString("call_id"));
                assertEquals("in-pl-enrich-1", ev2.getString("incoming_event_id"));
                assertEquals("+10005550166", ev2.getString("caller"));
                assertNotEquals("Each telephony_event envelope must have a distinct origin_event_id",
                    ev1.getString("origin_event_id"), ev2.getString("origin_event_id"));

                // 2. PL-M1: prepare_webrtc -> prepare_media (WSS for same call_id) -> late fallback_wss
                //    MUST close the WebRTC handle WITHOUT calling plc.hangupVoiceCall on the prepared WSS session!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-fb-prep", "call_id", "plcall-fb-1",
                    "operation_id", "op-fb-1", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-rtc-fb", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "prepare_webrtc",
                    "media_privacy_policy", "direct_allowed", "preflight_challenge", "chal-fb-1"
                )).toString());
                assertNotNull(pollMediaSignalKind(agentFrames, "offer", 5));

                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-fb-wss",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-fb-wss",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-fb-1", "media_session_id", "msess-wss-fb",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-fb-wss",
                        "audio_format", Json.obj("sample_rate_hz", 8000, "channels", 1,
                            "encoding", "pcm_s16le", "frame_duration_ms", 20))).toString());
                JSONObject prepWss = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("prepare_media failed: " + prepWss, prepWss.getBoolean("accepted"));
                assertTrue(wssMediaOpened.await(3, TimeUnit.SECONDS));
                assertTrue(svc.hostedVoiceManager().hasPreparedSessionForCall("plcall-fb-1"));

                // Now send late fallback_wss for the old WebRTC session AFTER WSS prepare_media succeeded!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-fb-late", "call_id", "plcall-fb-1",
                    "operation_id", "op-fb-1", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-rtc-fb", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "fallback_wss"
                )).toString());
                long deadline = System.currentTimeMillis() + 3_000L;
                while (fakeRtc.destroyCount.get() == 0 && System.currentTimeMillis() < deadline) {
                    Thread.sleep(15L);
                }
                assertEquals("Old WebRTC handle must be destroyed by fallback_wss", 1, fakeRtc.destroyCount.get());
                assertEquals("Late fallback_wss MUST NOT tear down prepared WSS Companion session",
                    0, fakeBinder.hangupCalls.get());

                // Subsequent dial using msess-wss-fb MUST succeed!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-fb-dial",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-fb-dial",
                        "action", "dial", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-fb-1", "media_session_id", "msess-wss-fb",
                        "callee", "+10005550199", "lease_ttl_seconds", 15)).toString());
                JSONObject dialResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("Dial on WSS session after late fallback_wss must succeed: " + dialResp,
                    dialResp.getBoolean("accepted"));
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void crossSubnetPrepareMediaPrepareWebRtcTimeoutFallbackWssPreservesBridgeAndBridgesDuplexPcm() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        FakePhoneLinkWebRtcEngine fakeRtc = new FakePhoneLinkWebRtcEngine();

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        BlockingQueue<ByteString> mediaDownlink = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();
        AtomicReference<WebSocket> mediaWs = new AtomicReference<>();
        CountDownLatch mediaOpened = new CountDownLatch(1);
        AtomicInteger mediaClosedCount = new AtomicInteger();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    if ("/v1/agent/ws".equals(req.getPath())) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject obj = new JSONObject(text);
                                        if ("hello".equals(obj.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(obj);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if ("/v1/agent/media/ws".equals(req.getPath())) {
                        String sess = req.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                mediaWs.set(ws);
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                                mediaOpened.countDown();
                            }
                            @Override public void onMessage(WebSocket ws, ByteString bytes) { mediaDownlink.add(bytes); }
                            @Override public void onClosing(WebSocket ws, int code, String reason) {
                                mediaClosedCount.incrementAndGet();
                                ws.close(code, null);
                            }
                            @Override public void onClosed(WebSocket ws, int code, String reason) {
                                mediaClosedCount.incrementAndGet();
                            }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-ta5b1", "csrf-ta5b1");
            AgentService svc = new AgentService();
            AtomicLong fakeClock = new AtomicLong(1_000_000L);
            svc.hostedVoiceManager().setClockForTest(fakeClock::get);
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setWebRtcEngineClientForTest(fakeRtc);
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-ta5b1", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-TA5B1"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. Core prepare_media opens standby WSS bridge & prepares Companion ONCE.
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-ta-prep",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-ta-1",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-ta-1", "media_session_id", "msess-ta-1",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-ta-1",
                        "audio_format", Json.obj("sample_rate_hz", 8000, "channels", 1,
                            "encoding", "pcm_s16le", "frame_duration_ms", 20))).toString());
                JSONObject prepResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("prepare_media failed: " + prepResp, prepResp.getBoolean("accepted"));
                assertTrue(mediaOpened.await(3, TimeUnit.SECONDS));
                assertEquals(1, fakeBinder.prepareCalls.get());

                // 2. prepare_webrtc for the SAME (media_session_id, call_id) MUST NOT destroy standby WSS
                //    and MUST NOT double-call plc.prepareVoiceCall!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-ta-prep", "call_id", "plcall-ta-1",
                    "operation_id", "op-ta-1", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-ta-1", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "prepare_webrtc",
                    "media_privacy_policy", "direct_allowed", "preflight_challenge", "chal-ta-rtc"
                )).toString());
                assertNotNull("Expected offer", pollMediaSignalKind(agentFrames, "offer", 5));
                assertEquals("prepare_webrtc must NOT double-call plc.prepareVoiceCall", 1, fakeBinder.prepareCalls.get());
                assertEquals("prepare_webrtc must keep standby WSS bridge alive", 1, svc.hostedVoiceManager().preparedCount());
                assertEquals("Standby WSS socket must remain open", 0, mediaClosedCount.get());

                // 3. 11 s cross-subnet WebRTC preflight timeout elapses -> standby WSS bridge stays alive (45s TTL).
                fakeClock.addAndGet(11_000L);
                svc.hostedVoiceManager().evaluateTick();
                assertEquals("Standby WSS bridge must survive 11 s timeout", 1, svc.hostedVoiceManager().preparedCount());

                // 4. fallback_wss destroys WebRTC handle, refreshes WSS expiry, and NEVER hangs up Companion!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-ta-fb", "call_id", "plcall-ta-1",
                    "operation_id", "op-ta-1", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-ta-1", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "fallback_wss"
                )).toString());
                long deadline = System.currentTimeMillis() + 3_000L;
                while (fakeRtc.destroyCount.get() == 0 && System.currentTimeMillis() < deadline) {
                    Thread.sleep(15L);
                }
                assertEquals("fallback_wss must destroy WebRTC handle", 1, fakeRtc.destroyCount.get());
                assertEquals("fallback_wss must NEVER hang up voice call", 0, fakeBinder.hangupCalls.get());
                assertEquals("fallback_wss must preserve standby WSS bridge", 1, svc.hostedVoiceManager().preparedCount());
                assertEquals("Standby WSS socket must remain open after fallback_wss", 0, mediaClosedCount.get());

                // Verify refreshPreparedExpiry extended expiry past original t0+45s (t0+11s+36s = t0+47s < t0+56s)!
                fakeClock.addAndGet(36_000L);
                svc.hostedVoiceManager().evaluateTick();
                assertEquals("refreshPreparedExpiry must extend standby WSS bridge TTL", 1, svc.hostedVoiceManager().preparedCount());

                // Canary still echoes on preserved standby WSS bridge!
                byte[] canary = syntheticPcm(320, (byte) 0x41);
                mediaWs.get().send(ByteString.of(canary));
                assertArrayEquals(canary, mediaDownlink.poll(3, TimeUnit.SECONDS).toByteArray());

                // 5. dial claims preserved WSS bridge, places call, and bridges full-duplex PCM!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-ta-dial",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-ta-1",
                        "action", "dial", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-ta-1", "media_session_id", "msess-ta-1",
                        "callee", "+10005550199", "lease_ttl_seconds", 15)).toString());
                JSONObject dialResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("dial after fallback_wss must succeed: " + dialResp, dialResp.getBoolean("accepted"));
                assertEquals(1, fakeBinder.dialCalls.get());
                assertEquals(0, fakeRtc.promoteCount.get());

                mediaWs.get().send(ByteString.of(syntheticPcm(320, (byte) 0x2B)));
                byte[] up16 = fakeBinder.uplinkPcm16k.poll(3, TimeUnit.SECONDS);
                assertNotNull("WSS uplink must reach Companion 16kHz", up16);
                assertEquals(640, up16.length);

                plc.handleDownlinkPcm16k("plcall-ta-1", syntheticPcm(640, (byte) 0x3D));
                ByteString dl8 = mediaDownlink.poll(3, TimeUnit.SECONDS);
                assertNotNull("Companion downlink must reach WSS 8kHz", dl8);
                assertEquals(320, dl8.size());
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void prepareMediaThenWebRtcPreflightReadyDialSelectsWebRtcAndClosesStandbyWss() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        FakePhoneLinkWebRtcEngine fakeRtc = new FakePhoneLinkWebRtcEngine();

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();
        CountDownLatch mediaOpened = new CountDownLatch(1);
        CountDownLatch mediaClosed = new CountDownLatch(1);

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest req) {
                    if ("/v1/agent/ws".equals(req.getPath())) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject obj = new JSONObject(text);
                                        if ("hello".equals(obj.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(obj);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if ("/v1/agent/media/ws".equals(req.getPath())) {
                        String sess = req.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                                mediaOpened.countDown();
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) {
                                mediaClosed.countDown();
                                ws.close(code, null);
                            }
                            @Override public void onClosed(WebSocket ws, int code, String reason) {
                                mediaClosed.countDown();
                            }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-rtcwin", "csrf-rtcwin");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setWebRtcEngineClientForTest(fakeRtc);
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-rtcwin", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-RtcWin"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. prepare_media opens standby WSS bridge.
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-rw-prep",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-rw-1",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-rw-1", "media_session_id", "msess-rw-1",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-rw-1",
                        "audio_format", Json.obj("sample_rate_hz", 8000, "channels", 1,
                            "encoding", "pcm_s16le", "frame_duration_ms", 20))).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertTrue(mediaOpened.await(3, TimeUnit.SECONDS));

                // 2. prepare_webrtc + answer -> preflightReady = true!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-rw-prep", "call_id", "plcall-rw-1",
                    "operation_id", "op-rw-1", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-rw-1", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "prepare_webrtc",
                    "media_privacy_policy", "direct_allowed", "preflight_challenge", "chal-rw-rtc"
                )).toString());
                assertNotNull(pollMediaSignalKind(agentFrames, "offer", 5));
                assertEquals("Must not double-prepare Companion", 1, fakeBinder.prepareCalls.get());

                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-rw-ans", "call_id", "plcall-rw-1",
                    "operation_id", "op-rw-1", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-rw-1", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "answer",
                    "sdp", "v=0\r\na=ice-ufrag:ufragCaller1\r\n", "username_fragment", "ufragCaller1"
                )).toString());
                JSONObject pfEnv = pollMediaSignalKind(agentFrames, "preflight_evidence", 5);
                assertNotNull("Expected preflight_evidence", pfEnv);
                assertTrue(pfEnv.getJSONObject("media_signal").getBoolean("preflight_ready"));

                // 3. dial MUST prefer WebRTC (preflightReady==true) and close unused standby WSS!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-rw-dial",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-rw-1",
                        "action", "dial", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-rw-1", "media_session_id", "msess-rw-1",
                        "callee", "+10005550199", "lease_ttl_seconds", 15)).toString());
                JSONObject dialResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("dial with WebRTC winner failed: " + dialResp, dialResp.getBoolean("accepted"));
                assertEquals("WebRTC must be promoted live", 1, fakeRtc.promoteCount.get());
                assertEquals("Unused standby WSS bridge must be removed", 0, svc.hostedVoiceManager().preparedCount());
                assertTrue("Unused standby WSS socket must be closed", mediaClosed.await(3, TimeUnit.SECONDS));

                // Duplex PCM flows over WebRTC <-> Companion!
                fakeRtc.lastAudioCb.get().onDownlinkPcm(syntheticPcm(320, (byte) 0x51));
                assertEquals(640, fakeBinder.uplinkPcm16k.poll(3, TimeUnit.SECONDS).length);

                plc.handleDownlinkPcm16k("plcall-rw-1", syntheticPcm(640, (byte) 0x62));
                assertEquals(320, fakeRtc.pushedWebRtcUplink.poll(3, TimeUnit.SECONDS).length);
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void smsDeliveryUpdateEmitsValidatedTelephonyEventForDeliveredAndFailedSent() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject obj = new JSONObject(text);
                            if ("hello".equals(obj.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                            if ("telephony_event".equals(obj.optString("kind"))) {
                                String oid = obj.getJSONObject("telephony_event").getString("origin_event_id");
                                ws.send(Json.obj("kind", "telephony_event_ack", "telephony_event_ack",
                                    Json.obj("schema_version", 1, "origin_event_id", oid, "accepted", true)).toString());
                            }
                            agentFrames.add(obj);
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-dlv", "csrf-dlv");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-dlv", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-SMS"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. send_sms records operation_id -> (cardId, messageId).
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-sms-1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-sms-dlv-1",
                        "message_id", "msg-sms-dlv-1", "action", "send_sms", "line_id", LINE_PL,
                        "card_id", PL_ICCID, "fence", fence, "recipient", "+10005550199",
                        "body", "hello")).toString());
                JSONObject smsResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("send_sms failed: " + smsResp, smsResp.getBoolean("accepted"));

                // 2. sent + ok=true is ignored (no redundant telephony_event); delivered + ok=true emits sms_delivery!
                plc.handleSmsDeliveryUpdateJson(Json.obj("kind", "sms_delivery_update", "sub_id", 7,
                    "operation_id", "op-sms-dlv-1", "part_index", 0, "parts_total", 1,
                    "phase", "sent", "ok", true, "result_code", -1).toString());
                plc.handleSmsDeliveryUpdateJson(Json.obj("kind", "sms_delivery_update", "sub_id", 7,
                    "operation_id", "op-sms-dlv-1", "part_index", 0, "parts_total", 1,
                    "phase", "delivered", "ok", true, "result_code", -1,
                    "observed_at_ms", 1_700_000_050_000L).toString());

                JSONObject dlvEv = pollNewTelephonyEvent(agentFrames, "", 5);
                assertNotNull("Expected sms_delivery telephony_event", dlvEv);
                assertEquals("sms_delivery", dlvEv.getString("kind"));
                assertEquals("phonelink_internal_sim", dlvEv.getString("provider_kind"));
                assertEquals("pl-dlv-op-sms-dlv-1-delivered-0", dlvEv.getString("origin_event_id"));
                assertEquals("op-sms-dlv-1", dlvEv.getString("operation_id"));
                assertEquals("msg-sms-dlv-1", dlvEv.getString("message_id"));
                assertEquals("op-sms-dlv-1", dlvEv.getString("reference"));
                assertEquals(1, dlvEv.getInt("part"));
                assertEquals("delivered", dlvEv.getString("delivery_state"));
                assertEquals(LINE_PL, dlvEv.getString("line_id"));
                assertEquals(PL_ICCID, dlvEv.getString("card_id"));
                assertFalse(dlvEv.has("error_code"));

                // 3. Failed sent phase (correlated by sub_id fallback) emits sms_delivery{delivery_state:"failed"}!
                plc.handleSmsDeliveryUpdateJson(Json.obj("kind", "sms_delivery_update", "sub_id", 7,
                    "operation_id", "op-sms-fail-2", "part_index", 1, "parts_total", 2,
                    "phase", "sent", "ok", false, "result_code", 4,
                    "observed_at_ms", 1_700_000_051_000L).toString());
                JSONObject failEv = pollNewTelephonyEvent(agentFrames, dlvEv.getString("origin_event_id"), 5);
                assertNotNull("Expected failed sms_delivery telephony_event", failEv);
                assertEquals("sms_delivery", failEv.getString("kind"));
                assertEquals("pl-dlv-op-sms-fail-2-sent-1", failEv.getString("origin_event_id"));
                assertEquals("failed", failEv.getString("delivery_state"));
                assertEquals("sms_sent_failed_4", failEv.getString("error_code"));
                assertEquals(2, failEv.getInt("part"));
                assertEquals("op-sms-fail-2", failEv.getString("reference"));
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void binderDeadAutomaticallyRebindsPeriodicallyAndRepublishesLineWithoutManualRefresh() throws Exception {
        VoiceFakeCompanionBinder initialBinder = new VoiceFakeCompanionBinder();
        VoiceFakeCompanionBinder recoveredBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        AtomicBoolean deadSimulated = new AtomicBoolean(false);
        AtomicInteger rebindProbeAttempts = new AtomicInteger(0);
        plc.setPackageVerifierForTest(ctx -> {
            if (deadSimulated.get()) {
                int attempt = rebindProbeAttempts.incrementAndGet();
                if (attempt >= 2) {
                    plc.attachBoundBinder(recoveredBinder);
                }
            }
            return PhoneLinkCompanionController.COMPANION_PKG_RELEASE;
        });

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject obj = new JSONObject(text);
                            if ("hello".equals(obj.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                            agentFrames.add(obj);
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-rebind", "csrf-rebind");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            svc.setPhoneLinkRebindIntervalsMsForTest(40L, 120L);
            plc.attachBoundBinder(initialBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-rebind", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-Rebind"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject initialReport = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(initialReport);
                assertEquals(1, initialReport.getJSONObject("hosted_line_report").getJSONArray("lines").length());
                assertEquals(PhoneLinkCompanionController.State.VOICE_READY, plc.state());

                // Simulate Companion Binder death: line is withdrawn immediately, then periodic loop rebinds automatically!
                deadSimulated.set(true);
                initialBinder.simulateBinderDeath();

                boolean sawWithdrawal = false;
                boolean sawRepublished = false;
                long deadline = System.currentTimeMillis() + 5_000L;
                while (System.currentTimeMillis() < deadline && (!sawWithdrawal || !sawRepublished)) {
                    JSONObject msg = agentFrames.poll(100, TimeUnit.MILLISECONDS);
                    if (msg != null && "hosted_line_report".equals(msg.optString("kind"))) {
                        int count = msg.getJSONObject("hosted_line_report").getJSONArray("lines").length();
                        if (count == 0) sawWithdrawal = true;
                        else if (sawWithdrawal && count == 1) sawRepublished = true;
                    }
                }
                assertTrue("Binder death must withdraw hosted line", sawWithdrawal);
                assertTrue("Periodic rebind must automatically recover and republish line without manual refresh", sawRepublished);
                assertEquals(PhoneLinkCompanionController.State.VOICE_READY, plc.state());
                assertTrue("Periodic rebind must retry until Companion recovers", rebindProbeAttempts.get() >= 2);
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void r3LoserStopMediaDoesNotHangUpWinnerDuringInFlightAnswer() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        CountDownLatch answerEntered = new CountDownLatch(1);
        CountDownLatch releaseAnswer = new CountDownLatch(1);
        fakeBinder.answerEnteredLatch.set(answerEntered);
        fakeBinder.answerReleaseLatch.set(releaseAnswer);

        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath() == null ? "" : request.getPath();
                    if (path.startsWith("/v1/agent/ws")) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject o = new JSONObject(text);
                                        if ("hello".equals(o.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(o);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if (path.startsWith("/v1/agent/media/")) {
                        String sess = request.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-r3", "csrf-r3");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-r3", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-R3"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // Both B1 (winner) and B2 (loser) prepare standby media for the SAME incoming call_id.
                JSONObject fmt = Json.obj("sample_rate_hz", 8000, "channels", 1, "encoding", "pcm_s16le", "frame_duration_ms", 20);
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-r3-prep-1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-r3-1",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-r3-1", "media_session_id", "msess-r3-win",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-1", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));

                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-r3-prep-2",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-r3-2",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-r3-1", "media_session_id", "msess-r3-lose",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-2", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));

                // Winner B1 starts answer; pause inside Companion.answerVoiceCall BEFORE admitRemoteLease runs!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-r3-ans-1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-r3-1",
                        "action", "answer", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-r3-1", "media_session_id", "msess-r3-win",
                        "incoming_event_id", "inc-r3-1", "lease_ttl_seconds", 15)).toString());
                assertTrue("Winner answer must enter Companion answerVoiceCall", answerEntered.await(3, TimeUnit.SECONDS));

                // Loser B2 concurrently sends stop_media while winner's answer is still in flight!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-r3-stop-2",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-r3-2",
                        "action", "stop_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-r3-1", "media_session_id", "msess-r3-lose")).toString());
                JSONObject stopResp = pollKind(agentFrames, "telephony_response", 5);
                assertNotNull("Expected stop_media response", stopResp);
                assertEquals("req-r3-stop-2", stopResp.getString("request_id"));
                assertTrue(stopResp.getJSONObject("telephony_response").getBoolean("accepted"));

                // Loser stop_media MUST NEVER invoke plc.hangupVoiceCall while winner owns activePhoneLinkCallId!
                assertEquals("Loser stop_media must NOT hang up winner's in-flight PhoneLink call: " + fakeBinder.hangupReasons,
                    0, fakeBinder.hangupCalls.get());

                // Release winner's answer -> completes active with 0 hangups!
                releaseAnswer.countDown();
                JSONObject ansResp = pollKind(agentFrames, "telephony_response", 5);
                assertNotNull("Expected answer response", ansResp);
                assertEquals("req-r3-ans-1", ansResp.getString("request_id"));
                assertTrue(ansResp.getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("active", ansResp.getJSONObject("telephony_response").getString("call_phase"));
                assertEquals(0, fakeBinder.hangupCalls.get());
                assertTrue(svc.hostedVoiceManager().isActiveRemoteCall("plcall-r3-1"));
            } finally {
                releaseAnswer.countDown();
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void agentServiceTriggersPhoneLinkSmsCatchUpOnAgentConnectAndFlushesInboundEvent() throws Exception {
        long testStartMs = System.currentTimeMillis();
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        fakeBinder.reconcileResponseJson.set(Json.obj(
            "ok", true,
            "messages", new JSONArray().put(Json.obj(
                "sub_id", 7,
                "sub_generation", 4L,
                "card_id", PL_ICCID,
                "peer", "+8613800138001",
                "body", "Android 11 catch-up SMS",
                "timestamp_ms", testStartMs + 50L,
                "source_channel", "content_sms",
                "runtime_id", "android-pl-7-voice",
                "runtime_generation", "pl-g4"
            ))
        ).toString());

        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject obj = new JSONObject(text);
                            if ("hello".equals(obj.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                            if ("telephony_event".equals(obj.optString("kind"))) {
                                String oid = obj.getJSONObject("telephony_event").getString("origin_event_id");
                                ws.send(Json.obj("kind", "telephony_event_ack", "telephony_event_ack",
                                    Json.obj("schema_version", 1, "origin_event_id", oid, "accepted", true)).toString());
                            }
                            agentFrames.add(obj);
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-catchup", "csrf-catchup");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-catchup", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-CatchUp"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject ev = pollNewTelephonyEvent(agentFrames, "", 5);
                assertNotNull("AgentService must run PhoneLink SMS catch-up and flush sms_received event", ev);
                assertEquals("sms_received", ev.getString("kind"));
                assertEquals("Android 11 catch-up SMS", ev.getString("body"));
                assertEquals("+8613800138001", ev.getString("sender"));
                assertTrue("reconcileInboundSms must be called", fakeBinder.reconcileCalls.get() >= 1);
                assertTrue("sinceMs must be bounded near service creation (no pre-boot history replay)",
                    fakeBinder.lastReconcileSinceMs.get() >= testStartMs - 10_000L);
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void latePrepareMediaAndPrepareWebRtcWhileCallActiveFailFastCallBusyAndPreserveHalLease() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        FakePhoneLinkWebRtcEngine fakeRtc = new FakePhoneLinkWebRtcEngine();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath() == null ? "" : request.getPath();
                    if (path.startsWith("/v1/agent/ws")) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject o = new JSONObject(text);
                                        if ("hello".equals(o.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(o);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if (path.startsWith("/v1/agent/media/")) {
                        String sess = request.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-pv1-late", "csrf-pv1-late");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setWebRtcEngineClientForTest(fakeRtc);
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-pv1-late", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-PV1"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                // Winner B1 prepares and answers -> active call holding Audio HAL lease!
                JSONObject fmt = Json.obj("sample_rate_hz", 8000, "channels", 1, "encoding", "pcm_s16le", "frame_duration_ms", 20);
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1-prep-win",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1-1",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1-active", "media_session_id", "msess-pv1-win",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-pv1-1", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));

                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1-ans-win",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1-1",
                        "action", "answer", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1-active", "media_session_id", "msess-pv1-win",
                        "incoming_event_id", "inc-pv1-1", "lease_ttl_seconds", 15)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals(1, fakeBinder.prepareCalls.get());
                assertTrue(plc.hasActiveVoiceHalLease());

                // Late contender B2 sends prepare_media while B1 is ACTIVE -> MUST fail fast conflict/call_busy without calling Companion or dropping HAL!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1-prep-late",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1-2",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1-active", "media_session_id", "msess-pv1-late-wss",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-pv1-2", "audio_format", fmt)).toString());
                JSONObject lateWssResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertFalse("Late prepare_media during active call must fail fast", lateWssResp.getBoolean("accepted"));
                assertEquals("call_busy", lateWssResp.getJSONObject("failure").getString("code"));
                assertEquals("conflict", lateWssResp.getJSONObject("failure").getString("kind"));
                assertEquals("Late prepare_media must NOT invoke Companion prepareVoiceCallJson", 1, fakeBinder.prepareCalls.get());
                assertTrue("Late prepare_media must preserve winner's Audio HAL lease", plc.hasActiveVoiceHalLease());

                // Late contender B3 sends prepare_webrtc while B1 is ACTIVE -> MUST fail fast call_busy without calling Companion or dropping HAL!
                agentWs.get().send(Json.obj("kind", "media_signal", "media_signal", Json.obj(
                    "schema_version", 1, "signal_id", "sig-pv1-late-rtc", "call_id", "plcall-pv1-active",
                    "operation_id", "op-pv1-3", "line_id", LINE_PL, "card_id", PL_ICCID,
                    "fence", fence, "media_session_id", "msess-pv1-late-rtc", "media_epoch", 1,
                    "ice_restart_epoch", 0, "endpoint_role", "caller", "kind", "prepare_webrtc",
                    "media_privacy_policy", "direct_allowed", "preflight_challenge", "chal-pv1-3"
                )).toString());
                JSONObject lateRtcState = pollMediaSignalKind(agentFrames, "transport_state", 5);
                assertNotNull("Expected transport_state call_busy for late prepare_webrtc", lateRtcState);
                assertEquals("call_busy", lateRtcState.getJSONObject("media_signal").getString("reason"));
                assertEquals("Late prepare_webrtc must NOT invoke Companion prepareVoiceCallJson", 1, fakeBinder.prepareCalls.get());
                assertTrue("Late prepare_webrtc must preserve winner's Audio HAL lease", plc.hasActiveVoiceHalLease());
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void twoContendersPrepareMediaThenBothStopMediaCallsCompanionPrepareOnceAndHangupOnce() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath() == null ? "" : request.getPath();
                    if (path.startsWith("/v1/agent/ws")) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject o = new JSONObject(text);
                                        if ("hello".equals(o.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(o);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if (path.startsWith("/v1/agent/media/")) {
                        String sess = request.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-pv1-dual", "csrf-pv1-dual");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-pv1-dual", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-PV1-Dual"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                JSONObject fmt = Json.obj("sample_rate_hz", 8000, "channels", 1, "encoding", "pcm_s16le", "frame_duration_ms", 20);
                // Contender 1 prepares -> Companion prepare called ONCE.
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1-c1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1-c1",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1-cancel", "media_session_id", "msess-pv1-c1",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-c1", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals(1, fakeBinder.prepareCalls.get());

                // Contender 2 prepares for SAME callId -> AgentService skips redundant Companion prepare (count stays 1)!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1-c2",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1-c2",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1-cancel", "media_session_id", "msess-pv1-c2",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-c2", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("Second contender prepare_media must skip redundant Companion prepareVoiceCall",
                    1, fakeBinder.prepareCalls.get());

                // Contender 2 cancels -> Contender 1 still prepared, so Companion hangup NOT called yet (0)!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1-stop-c2",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1-c2",
                        "action", "stop_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1-cancel", "media_session_id", "msess-pv1-c2")).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("Stopping non-last contender must not call Companion hangup", 0, fakeBinder.hangupCalls.get());

                // Contender 1 (last contender) cancels -> Companion hangupVoiceCall("media_stopped") called ONCE!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1-stop-c1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1-c1",
                        "action", "stop_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1-cancel", "media_session_id", "msess-pv1-c1")).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("Stopping last contender must invoke Companion hangupVoiceCall once", 1, fakeBinder.hangupCalls.get());
                assertEquals("media_stopped", fakeBinder.hangupReasons.get(0));
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void inFlightPrepareMediaBlocksConcurrentStopMediaFromHangingUpWinner() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        CountDownLatch b1MediaOpened = new CountDownLatch(1);
        CountDownLatch releaseB1Ready = new CountDownLatch(1);
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath() == null ? "" : request.getPath();
                    if (path.startsWith("/v1/agent/ws")) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject o = new JSONObject(text);
                                        if ("hello".equals(o.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(o);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if (path.startsWith("/v1/agent/media/")) {
                        String sess = request.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                if ("msess-pv1b-b1".equals(sess)) {
                                    b1MediaOpened.countDown();
                                    new Thread(() -> {
                                        try {
                                            releaseB1Ready.await(5, TimeUnit.SECONDS);
                                        } catch (InterruptedException ignored) {}
                                        ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                                    }, "b1-ready-gate").start();
                                } else {
                                    ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                                }
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-pv1b", "csrf-pv1b");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-pv1b", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-PV1b"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                JSONObject fmt = Json.obj("sample_rate_hz", 8000, "channels", 1, "encoding", "pcm_s16le", "frame_duration_ms", 20);
                // 1. Contender B2 completes prepare_media -> Companion leasedCall + App HAL token held.
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1b-prep-b2",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1b-b2",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1b-1", "media_session_id", "msess-pv1b-b2",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-b2", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals(1, fakeBinder.prepareCalls.get());
                assertTrue(plc.hasActiveVoiceHalLease());

                // 2. Contender B1 starts prepare_media (skips Companion prepare because B2 is registered) and blocks in connectAndAwaitReady!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1b-prep-b1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1b-b1",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1b-1", "media_session_id", "msess-pv1b-b1",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-b1", "audio_format", fmt)).toString());
                assertTrue("B1 must reach media WS connectAndAwaitReady", b1MediaOpened.await(3, TimeUnit.SECONDS));

                // 3. Concurrently while B1 is in-flight, B2 sends stop_media -> MUST NOT call plc.hangupVoiceCall or drop HAL lease!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1b-stop-b2",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1b-b2",
                        "action", "stop_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1b-1", "media_session_id", "msess-pv1b-b2")).toString());
                JSONObject stopResp = pollKind(agentFrames, "telephony_response", 5);
                assertNotNull("Expected B2 stop_media response", stopResp);
                assertEquals("req-pv1b-stop-b2", stopResp.getString("request_id"));
                assertTrue(stopResp.getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("stop_media while B1 prepare_media is in-flight must NOT call Companion hangup",
                    0, fakeBinder.hangupCalls.get());
                assertTrue("Voice HAL lease must remain held while B1 prepare_media is in-flight",
                    plc.hasActiveVoiceHalLease());

                // 4. Release B1 ready -> B1 completes registration and wins answer cleanly!
                releaseB1Ready.countDown();
                JSONObject b1PrepResp = pollKind(agentFrames, "telephony_response", 5);
                assertNotNull("Expected B1 prepare_media response", b1PrepResp);
                assertEquals("req-pv1b-prep-b1", b1PrepResp.getString("request_id"));
                assertTrue(b1PrepResp.getJSONObject("telephony_response").getBoolean("accepted"));

                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1b-ans-b1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1b-b1",
                        "action", "answer", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-pv1b-1", "media_session_id", "msess-pv1b-b1",
                        "incoming_event_id", "inc-pv1b-1", "lease_ttl_seconds", 15)).toString());
                JSONObject ansResp = pollKind(agentFrames, "telephony_response", 5);
                assertNotNull("Expected B1 answer response", ansResp);
                assertEquals("req-pv1b-ans-b1", ansResp.getString("request_id"));
                assertTrue(ansResp.getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("active", ansResp.getJSONObject("telephony_response").getString("call_phase"));
                assertEquals(0, fakeBinder.hangupCalls.get());
                assertTrue(svc.hostedVoiceManager().isActiveRemoteCall("plcall-pv1b-1"));
            } finally {
                releaseB1Ready.countDown();
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void orphanedPrepareCleansUpOnAgentDisconnectAndPrepareTtlExpiry() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath() == null ? "" : request.getPath();
                    if (path.startsWith("/v1/agent/ws")) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject o = new JSONObject(text);
                                        if ("hello".equals(o.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(o);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if (path.startsWith("/v1/agent/media/")) {
                        String sess = request.getHeader("X-MDD-Media-Session");
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"" + sess + "\"}");
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-pv1d-a", "csrf-pv1d-a");
            AgentService svc = new AgentService();
            AtomicLong nowMs = new AtomicLong(2_000_000L);
            svc.hostedVoiceManager().setClockForTest(nowMs::get);
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-pv1d-a", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-PV1d-A"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                JSONObject fmt = Json.obj("sample_rate_hz", 8000, "channels", 1, "encoding", "pcm_s16le", "frame_duration_ms", 20);
                // Part 1: Prepare plcall-orphan-ttl, advance clock past 45s prepare TTL, tick watchdog -> cleans up Companion & HAL!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1d-ttl",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1d-ttl",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-orphan-ttl", "media_session_id", "msess-orphan-ttl",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-ttl", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertTrue(plc.hasActiveVoiceHalLease());

                nowMs.addAndGet(HostedVoiceSessionManager.DEFAULT_PREPARE_TTL_MS + 1_000L);
                svc.runHostedVoiceWatchdogTick();
                long deadline = System.currentTimeMillis() + 3_000L;
                while (System.currentTimeMillis() < deadline && (fakeBinder.hangupCalls.get() < 1 || plc.hasActiveVoiceHalLease())) {
                    Thread.sleep(20L);
                }
                assertEquals("Expired prepare TTL must trigger Companion media_stopped cleanup", 1, fakeBinder.hangupCalls.get());
                assertEquals("media_stopped", fakeBinder.hangupReasons.get(0));
                assertFalse("Expired prepare TTL must release Voice HAL lease", plc.hasActiveVoiceHalLease());

                // Part 2: Prepare plcall-orphan-ws, then drop /v1/agent/ws -> resetHostedConnectionTracking cleans up Companion & HAL!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pv1d-ws",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pv1d-ws",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-orphan-ws", "media_session_id", "msess-orphan-ws",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-ws", "audio_format", fmt)).toString());
                assertTrue(pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response").getBoolean("accepted"));
                assertTrue(plc.hasActiveVoiceHalLease());

                agentWs.get().close(1001, "network_blip");
                deadline = System.currentTimeMillis() + 3_000L;
                while (System.currentTimeMillis() < deadline && (fakeBinder.hangupCalls.get() < 2 || plc.hasActiveVoiceHalLease())) {
                    Thread.sleep(20L);
                }
                assertEquals("Agent WS disconnect must clean up orphaned PhoneLink prepared call", 2, fakeBinder.hangupCalls.get());
                assertEquals("media_stopped", fakeBinder.hangupReasons.get(1));
                assertFalse("Agent WS disconnect must release orphaned Voice HAL lease", plc.hasActiveVoiceHalLease());

                // New call prepares cleanly without device_audio_hal_busy!
                assertTrue(plc.prepareVoiceCall("plcall-fresh-after", "op-fresh", PL_ICCID, 15).optBoolean("accepted", false));
            } finally {
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void concurrentFirstPreparesWhereAFailsBridgeAndBRejectsPrepareCleansUpOrphanedLease() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        CountDownLatch bEnteredPrepare = new CountDownLatch(1);
        CountDownLatch releaseBPrepare = new CountDownLatch(1);
        fakeBinder.prepareHandler.set(req -> {
            if ("op-trigb-b".equals(req.optString("operation_id"))) {
                bEnteredPrepare.countDown();
                try { releaseBPrepare.await(5, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                return "{\"accepted\":false,\"failure_kind\":\"not_ready\",\"error_code\":\"voice_unavailable\"}";
            }
            return "{\"accepted\":true,\"downlink_ready\":true,\"uplink_ready\":true}";
        });

        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override public MockResponse dispatch(RecordedRequest request) {
                    String path = request.getPath() == null ? "" : request.getPath();
                    if (path.startsWith("/v1/agent/ws")) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) { agentWs.set(ws); }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject o = new JSONObject(text);
                                        if ("hello".equals(o.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                                        agentFrames.add(o);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                            });
                    }
                    if (path.startsWith("/v1/agent/media/")) {
                        // Wait until contender B has entered prepareVoiceCallJson, then fail A's bridge handshake!
                        try { bEnteredPrepare.await(5, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                        return new MockResponse().setResponseCode(500);
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-pv1d-b", "csrf-pv1d-b");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-pv1d-b", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-PV1d-B"));

            try {
                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );

                JSONObject fmt = Json.obj("sample_rate_hz", 8000, "channels", 1, "encoding", "pcm_s16le", "frame_duration_ms", 20);
                // Launch concurrent first prepares A and B for the SAME call_id.
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-trigb-a",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-trigb-a",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-trigb", "media_session_id", "msess-trigb-a",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-a", "audio_format", fmt)).toString());
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-trigb-b",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-trigb-b",
                        "action", "prepare_media", "line_id", LINE_PL, "card_id", PL_ICCID,
                        "fence", fence, "call_id", "plcall-trigb", "media_session_id", "msess-trigb-b",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-b", "audio_format", fmt)).toString());

                // A fails connectAndAwaitReady while B is still in-flight -> A defers cleanup.
                JSONObject respA = pollKind(agentFrames, "telephony_response", 5);
                assertNotNull("Expected failed response for contender A", respA);
                assertEquals("req-trigb-a", respA.getString("request_id"));
                assertFalse(respA.getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("Contender A must defer hangup while contender B is still in-flight",
                    0, fakeBinder.hangupCalls.get());
                assertTrue(plc.hasActiveVoiceHalLease());

                // Release B -> Companion rejects B -> B is now the last contender and MUST clean up A's orphaned Companion/HAL lease!
                releaseBPrepare.countDown();
                JSONObject respB = pollKind(agentFrames, "telephony_response", 5);
                assertNotNull("Expected rejected response for contender B", respB);
                assertEquals("req-trigb-b", respB.getString("request_id"));
                assertFalse(respB.getJSONObject("telephony_response").getBoolean("accepted"));
                assertEquals("Rejected last contender B must clean up orphaned Companion lease",
                    1, fakeBinder.hangupCalls.get());
                assertEquals("media_stopped", fakeBinder.hangupReasons.get(0));
                assertFalse("Rejected last contender B must release Voice HAL lease", plc.hasActiveVoiceHalLease());
            } finally {
                releaseBPrepare.countDown();
                svc.onDestroy();
                api.close();
            }
        }
    }

    @Test
    public void controllerParsesVoiceStrategyProbesAndDowngradesAtomicallyOnAudioCapabilityChanged() throws Exception {
        VoiceFakeCompanionBinder fakeBinder = new VoiceFakeCompanionBinder();
        fakeBinder.statusJson.set(Json.obj(
            "state", "VOICE_READY",
            "sms_ready", true,
            "voice_ready", true,
            "downlink_ready", true,
            "uplink_ready", true,
            "voice_strategy", "incall_music_stereo_media",
            "voice_strategy_probes", new JSONArray()
                .put(Json.obj("strategy", "incall_music_stereo_media", "status", "ready", "detail", "ok")),
            "subscriptions", new JSONArray().put(Json.obj(
                "sub_id", 7,
                "slot_index", 0,
                "sub_generation", 4L,
                "iccid", PL_ICCID,
                "iccid_valid", true,
                "msisdn", "+10005550911",
                "display_name", "Spare SIM",
                "runtime_id", "android-pl-7-voice",
                "runtime_generation", "pl-g4",
                "sms_ready", true,
                "voice_ready", true
            ))
        ).toString());

        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        plc.attachBoundBinder(fakeBinder);

        assertEquals(PhoneLinkCompanionController.State.VOICE_READY, plc.state());
        assertTrue(plc.isVoiceReady());
        assertTrue(plc.isUplinkReady());
        assertEquals("incall_music_stereo_media", plc.voiceStrategy());
        assertEquals(1, plc.activeLines().size());
        assertTrue(plc.activeLines().get(0).voiceReady);

        // Observe state inside onCompanionChanged() when REAL audio_capability_changed event arrives
        AtomicReference<PhoneLinkCompanionController.State> stateDuringCallback = new AtomicReference<>();
        AtomicBoolean lineVoiceDuringCallback = new AtomicBoolean(true);
        AtomicReference<String> lineBlockingDuringCallback = new AtomicReference<>("");
        plc.setListener(new PhoneLinkCompanionController.Listener() {
            @Override public void onCompanionChanged() {
                stateDuringCallback.set(plc.state());
                if (!plc.activeLines().isEmpty()) {
                    lineVoiceDuringCallback.set(plc.activeLines().get(0).voiceReady);
                    lineBlockingDuringCallback.set(plc.activeLines().get(0).blockingReason);
                }
            }
            @Override public void onInboundSmsEnqueued(com.lovitus.mddagent.local.PhoneLinkSmsDeduplicator.DedupeResult result) {}
            @Override public void onVoiceEvent(JSONObject event) {}
            @Override public void onDownlinkPcm8k(String callId, byte[] pcm320) {}
        });

        plc.handleVoiceEventJson(Json.obj(
            "kind", "audio_capability_changed",
            "downlink_ready", true,
            "uplink_ready", false,
            "blocking_reason", "incall_music_unavailable",
            "voice_strategy", "",
            "voice_strategy_probes", new JSONArray()
                .put(Json.obj("strategy", "incall_music_stereo_media", "status", "routed_non_telephony",
                    "detail", "Mid-call route hijacked"))
                .put(Json.obj("strategy", "incall_music_mono_direct", "status", "xml_route_missing",
                    "detail", "Telephony Tx route omits incall_music"))
                .put(Json.obj("strategy", "voice_tx_communication", "status", "requires_in_call_verification",
                    "detail", "Requires MODE_IN_CALL verification"))
        ).toString());

        // Global state + per-line HostedSimLine MUST be atomically downgraded BEFORE notifyChanged()
        assertEquals(PhoneLinkCompanionController.State.SMS_READY, stateDuringCallback.get());
        assertFalse(lineVoiceDuringCallback.get());
        assertEquals("incall_music_unavailable", lineBlockingDuringCallback.get());

        assertEquals(PhoneLinkCompanionController.State.SMS_READY, plc.state());
        assertTrue(plc.isSmsReady());
        assertFalse(plc.isVoiceReady());
        assertFalse(plc.isUplinkReady());
        assertEquals("incall_music_unavailable", plc.blockingReason());
        assertEquals("", plc.voiceStrategy());
        List<PhoneLinkCompanionController.VoiceStrategyProbe> probes = plc.voiceStrategyProbes();
        assertEquals(3, probes.size());
        assertEquals("routed_non_telephony", probes.get(0).status);
        assertEquals("voice_tx_communication", probes.get(2).strategy);
        assertFalse(plc.activeLines().get(0).voiceReady);
        assertFalse(plc.activeLines().get(0).uplinkReady);
        assertEquals("incall_music_unavailable", plc.activeLines().get(0).blockingReason);

        // Binder death resets voiceStrategy and voiceStrategyProbes
        fakeBinder.simulateBinderDeath();
        assertEquals("", plc.voiceStrategy());
        assertTrue(plc.voiceStrategyProbes().isEmpty());
    }
}
