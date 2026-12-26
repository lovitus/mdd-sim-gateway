package com.lovitus.mddagent;

import android.app.Notification;

import com.lovitus.mddagent.local.HostedVoiceSessionManager;
import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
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
 * Phase 2B Android end-to-end JVM unit tests:
 * 1. Full #120 hosted-telephony-v1 voice wire lifecycle (voice_ready=true, prepare_media,
 *    canary echo, dial -> switchToLiveCall duplex PCM, dtmf, prioritized renew_lease while
 *    io pool is saturated, stop_media, hangup) with ZERO mic FGS / RECORD_AUDIO.
 * 2. 15 s HostLeaseGuard physical carrier hangup watchdog (40 s ring safe, dropped renewals
 *    force hangup) + 3 s probe / 45 s hard-ceiling QuarantineReconciler back to Ready.
 * 3. Incoming hosted call telephony_event (incoming_call ringing_in) + local-user-wins
 *    answered_elsewhere + remote hangup blocked against local_user call.
 * 4. Android caller voice_routes[] + hosted_calls[] + /v1/calls/admissions (prepare, commit,
 *    actions dtmf/hangup/reject, DELETE loser-only release) preserving incoming loser-hangup guard.
 */
public class Phase2BHostedVoiceTest {

    private static final String CARD_HOSTED = "8944110000000002421";
    private static final String LINE_HOSTED = "hosted-" + CARD_HOSTED;
    private static final String READER = "072f:90cc:HOSTED2B";
    private static final String AGENT_ID = "android-hosted-2b";
    private static final String AGENT_TOKEN = "tok-hosted-2b-1234567890123456789012345678";
    private static final String MEDIA_TOKEN = "media-tok-2b-123456789012345678901234567890";

    private static void setField(AgentService svc, String name, Object value) throws Exception {
        Field f = AgentService.class.getDeclaredField(name);
        f.setAccessible(true);
        f.set(svc, value);
    }

    private static byte[] syntheticPcm(int length, byte fill) {
        byte[] out = new byte[length];
        Arrays.fill(out, fill);
        return out;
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

    private static final class Voice2BBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicInteger dialCalls = new AtomicInteger();
        final AtomicInteger answerCalls = new AtomicInteger();
        final AtomicInteger rejectCalls = new AtomicInteger();
        final AtomicInteger hangupCalls = new AtomicInteger();
        final AtomicInteger dtmfCalls = new AtomicInteger();
        final AtomicInteger statusCalls = new AtomicInteger();
        final BlockingQueue<byte[]> uplinkFrames = new LinkedBlockingQueue<>();
        final AtomicReference<JSONObject> nextHangupResp = new AtomicReference<>();
        final AtomicReference<JSONObject> nextStatusResp = new AtomicReference<>();
        volatile MddCoreBridge.AudioCallbacks audioCallbacks;
        volatile MddCoreBridge.EventCallbacks eventCallbacks;

        @Override public long initRuntime(MddCoreBridge.ApduCallbacks apdu,
                                          MddCoreBridge.AudioCallbacks audio,
                                          MddCoreBridge.EventCallbacks events,
                                          MddCoreBridge.DnsCallbacks dns,
                                          String dnsServersJson) {
            this.audioCallbacks = audio;
            this.eventCallbacks = events;
            return 31L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) {
            return Json.obj("iccid", CARD_HOSTED, "imsi", "234300123456789", "mcc", "234", "mnc", "30",
                "msisdn", "+10005550129", "ef_spn", "Voice2BSim").toString();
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
            statusCalls.incrementAndGet();
            JSONObject custom = nextStatusResp.get();
            if (custom != null) return custom.toString();
            return Json.obj("state", "registered", "code", "ims_200", "tunnel_ready", true,
                "ims_registered", true, "voice_available", true, "messaging_available", true).toString();
        }
        @Override public String vowifiDial(long handle, String callId, String callee) {
            dialCalls.incrementAndGet();
            return Json.obj("ok", true, "call_id", callId,
                "outcome", Json.obj("call_id", callId, "outcome", "admitted", "sip_code", 200)).toString();
        }
        @Override public String vowifiAnswer(long handle, String callId) {
            answerCalls.incrementAndGet();
            return Json.obj("ok", true, "call_id", callId,
                "outcome", Json.obj("call_id", callId, "outcome", "accepted")).toString();
        }
        @Override public String vowifiReject(long handle, String callId) {
            rejectCalls.incrementAndGet();
            return "{\"ok\":true}";
        }
        @Override public String vowifiHangup(long handle, String callId) {
            hangupCalls.incrementAndGet();
            JSONObject custom = nextHangupResp.get();
            if (custom != null) return custom.toString();
            return "{\"ok\":true}";
        }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) {
            dtmfCalls.incrementAndGet();
            return "{\"ok\":true}";
        }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) {
            return "{\"ok\":true}";
        }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) {
            if (pcm != null && length > 0) uplinkFrames.add(Arrays.copyOf(pcm, length));
            return length;
        }
    }

    private static final class SimpleTransport implements UsbReaderArbiter.CardTransport {
        private volatile boolean closed;
        @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
        @Override public long getInsertionGeneration() { return 7L; }
        @Override public boolean isClosed() { return closed; }
        @Override public void status() {}
        @Override public void close() { closed = true; }
    }

    private static LocalVowifiController newRegisteredController(Voice2BBridge bridge) throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new SimpleTransport(), null, null);
        arbiter.onAttached(READER, "Reader2B", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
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

    private static AgentService newTestService(GatewayApi api, LocalVowifiController ctrl,
                                               AtomicInteger micPermissionChecks,
                                               boolean grantRecordAudio) throws Exception {
        AgentService svc = new AgentService();
        svc.setMainDispatcherForTest(r -> { r.run(); return true; });
        svc.setTileRefreshHostForTest(c -> {});
        svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
            @Override public boolean hasRecordAudioPermission() {
                if (micPermissionChecks != null) micPermissionChecks.incrementAndGet();
                return grantRecordAudio;
            }
            @Override public boolean hasPostNotificationsPermission() { return false; }
            @Override public Notification buildAvailabilityNotification() { return null; }
            @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                if (!grantRecordAudio && (type & android.content.pm.ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE) != 0) {
                    throw new SecurityException("RECORD_AUDIO not granted");
                }
            }
            @Override public void notifyAvailability(int id, Notification note) {}
        });
        setField(svc, "api", api);
        setField(svc, "available", true);
        setField(svc, "online", true);
        setField(svc, "publishLocalLines", true);
        setField(svc, "config", Json.obj("token", "sess-2b", "agent_id", AGENT_ID,
            "agent_token", AGENT_TOKEN, "host_label", "Pixel-2B"));
        svc.setTestServices(null, null, null, ctrl);
        return svc;
    }

    private static AgentService newNoMicService(GatewayApi api, LocalVowifiController ctrl,
                                                AtomicInteger micPermissionChecks) throws Exception {
        return newTestService(api, ctrl, micPermissionChecks, false);
    }

    @Test
    public void fullHostedVoiceWireLifecyclePrioritizedRenewLeaseAndZeroMicFgs() throws Exception {
        Voice2BBridge bridge = new Voice2BBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();

        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        BlockingQueue<ByteString> mediaDownlink = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();
        AtomicReference<WebSocket> mediaWs = new AtomicReference<>();
        CountDownLatch mediaOpened = new CountDownLatch(1);

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest req) {
                    if ("/v1/agent/ws".equals(req.getPath())) {
                        return new MockResponse()
                            .addHeader("X-MDD-Agent-Features", Link.CAP_HOSTED_TELEPHONY)
                            .withWebSocketUpgrade(new WebSocketListener() {
                                @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                                    agentWs.set(ws);
                                }
                                @Override public void onMessage(WebSocket ws, String text) {
                                    try {
                                        JSONObject obj = new JSONObject(text);
                                        if ("hello".equals(obj.optString("kind"))) {
                                            ws.send(Json.obj("kind", "hello_ack",
                                                "hello_ack", Json.obj("schema_version", 1)).toString());
                                        }
                                        agentFrames.add(obj);
                                    } catch (Exception ignored) {}
                                }
                                @Override public void onClosing(WebSocket ws, int code, String reason) {
                                    ws.close(code, null);
                                }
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
                            @Override public void onMessage(WebSocket ws, ByteString bytes) {
                                mediaDownlink.add(bytes);
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) {
                                ws.close(code, null);
                            }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-2b", "csrf-2b");
            AtomicInteger micChecks = new AtomicInteger(0);
            AgentService svc = newNoMicService(api, ctrl, micChecks);
            try {
                svc.reconcileAgentLinks(true);

                // 1. Initial hosted_line_report MUST publish voice_ready: true!
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull("Expected initial hosted_line_report", reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONObject fact = report.getJSONArray("lines").getJSONObject(0);
                assertTrue("Phase 2B must publish voice_ready=true", fact.getBoolean("voice_ready"));
                assertTrue(fact.getBoolean("sms_ready"));
                long pubRev = report.getLong("publication_revision");

                JSONObject fence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", fact.getString("runtime_id"),
                    "runtime_generation", fact.getString("runtime_generation"),
                    "reader_ownership_generation", fact.getLong("reader_ownership_generation"),
                    "sim_session_generation", fact.getLong("sim_session_generation"),
                    "card_id", CARD_HOSTED,
                    "publication_revision", pubRev
                );

                // 2. observe_status -> voice_ready: true
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-obs",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-obs",
                        "action", "observe_status", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence)).toString());
                JSONObject obsResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(obsResp.getBoolean("accepted"));
                assertTrue(obsResp.getBoolean("voice_ready"));

                // 3. prepare_media -> connects /v1/agent/media/ws + canary echo!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-prep",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-prep",
                        "action", "prepare_media", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence, "call_id", "hcall-1", "media_session_id", "msess-2b",
                        "media_token", MEDIA_TOKEN, "canary_challenge", "chal-2b",
                        "audio_format", Json.obj("sample_rate_hz", 8000, "channels", 1,
                            "encoding", "pcm_s16le", "frame_duration_ms", 20))).toString());
                JSONObject prepResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("prepare_media must succeed: " + prepResp, prepResp.getBoolean("accepted"));
                assertEquals("msess-2b", prepResp.getString("media_session_id"));
                assertTrue(mediaOpened.await(3, TimeUnit.SECONDS));

                // Pre-admission canary echo works over /v1/agent/media/ws without touching carrier!
                byte[] canary = syntheticPcm(320, (byte) 0x22);
                mediaWs.get().send(ByteString.of(canary));
                ByteString echoed = mediaDownlink.poll(3, TimeUnit.SECONDS);
                assertNotNull(echoed);
                assertArrayEquals(canary, echoed.toByteArray());
                assertEquals(0, bridge.uplinkFrames.size());

                // 4. dial -> switchToLiveCall() + headless REMOTE_CORE call + ZERO mic permission checks!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-dial",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-dial",
                        "action", "dial", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence, "call_id", "hcall-1", "media_session_id", "msess-2b",
                        "callee", "+10005550188", "lease_ttl_seconds", 15)).toString());
                JSONObject dialResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue("dial must succeed: " + dialResp, dialResp.getBoolean("accepted"));
                assertEquals("hcall-1", dialResp.getString("call_id"));
                assertEquals("admitted", dialResp.getJSONObject("dial_result").getString("code"));
                assertFalse(dialResp.optString("lease_expires_at").isEmpty());
                assertEquals("ZERO RECORD_AUDIO checks allowed on hosted call", 0, micChecks.get());

                // Live bidirectional 320B PCM flows!
                byte[] up = syntheticPcm(320, (byte) 0x3A);
                mediaWs.get().send(ByteString.of(up));
                assertArrayEquals(up, bridge.uplinkFrames.poll(3, TimeUnit.SECONDS));
                byte[] down = syntheticPcm(320, (byte) 0x4B);
                bridge.audioCallbacks.onDownlinkPcm(down);
                assertArrayEquals(down, mediaDownlink.poll(3, TimeUnit.SECONDS).toByteArray());

                // 5. Prioritized renew_lease completes promptly EVEN WHILE all 4 io threads are saturated!
                CountDownLatch ioBlocker = new CountDownLatch(1);
                CountDownLatch allIoBusy = new CountDownLatch(4);
                for (int i = 0; i < 4; i++) {
                    svc.io.execute(() -> {
                        allIoBusy.countDown();
                        try { ioBlocker.await(5, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                    });
                }
                assertTrue(allIoBusy.await(2, TimeUnit.SECONDS));
                try {
                    agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-ren-2",
                        "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-ren-2",
                            "action", "renew_lease", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                            "fence", fence, "call_id", "hcall-1", "renewal_seq", 2, "lease_ttl_seconds", 15)).toString());
                    JSONObject renResp = pollKind(agentFrames, "telephony_response", 3).getJSONObject("telephony_response");
                    assertTrue("Prioritized renew_lease must complete despite saturated io pool", renResp.getBoolean("accepted"));
                    assertEquals(2L, renResp.getLong("renewal_seq"));

                    // Stale duplicate renewal_seq=2 must be rejected cleanly!
                    agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-ren-dup",
                        "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-ren-dup",
                            "action", "renew_lease", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                            "fence", fence, "call_id", "hcall-1", "renewal_seq", 2, "lease_ttl_seconds", 15)).toString());
                    JSONObject dupResp = pollKind(agentFrames, "telephony_response", 3).getJSONObject("telephony_response");
                    assertFalse(dupResp.getBoolean("accepted"));
                    assertEquals("stale_renewal_seq", dupResp.getJSONObject("failure").getString("code"));
                } finally {
                    ioBlocker.countDown();
                }

                // 6. dtmf + hangup
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-dtmf",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-dtmf",
                        "action", "dtmf", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence, "call_id", "hcall-1", "dtmf_signal", "5", "dtmf_duration_ms", 120)).toString());
                JSONObject dtmfResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(dtmfResp.getBoolean("accepted"));
                assertEquals(1, bridge.dtmfCalls.get());

                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-hang",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-hang",
                        "action", "hangup", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence, "call_id", "hcall-1")).toString());
                JSONObject hangResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(hangResp.getBoolean("accepted"));
                assertEquals("ended", hangResp.getString("call_phase"));
                assertEquals(1, bridge.hangupCalls.get());
                assertEquals(0, micChecks.get());
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
            }
        }
    }

    @Test
    public void leaseExpiryWatchdogPhysicalHangupAndQuarantineReconcilerBackToReady() throws Exception {
        Voice2BBridge bridge = new Voice2BBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                    ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"msess-wd\"}");
                }
                @Override public void onClosing(WebSocket ws, int code, String reason) {
                    ws.close(code, null);
                }
            }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-wd", "csrf-wd");
            AgentService svc = newNoMicService(api, ctrl, null);
            AtomicLong fakeNow = new AtomicLong(1_700_000_000_000L);
            HostedVoiceSessionManager mgr = svc.hostedVoiceManager();
            mgr.setClockForTest(fakeNow::get);
            try {
                // Prepare & dial a hosted call directly.
                com.lovitus.mddagent.local.HeadlessNetworkAudioBridge hb = svc.openHeadlessMediaBridge(
                    "msess-wd", MEDIA_TOKEN, ctrl.currentUplinkSinkForHandle(ctrl.currentRuntimeHandle()), null);
                hb.connectAndAwaitReady(3000);
                LocalVowifiController.HostedLineSnapshot snap = ctrl.hostedLineSnapshot();
                LocalVowifiController.HostedVoiceExecution exec = ctrl.dialHosted(
                    "wd-call-1", snap.cardId, snap.runtimeId, snap.runtimeGeneration,
                    snap.readerOwnershipGeneration, snap.simSessionGeneration,
                    "+10005550144", hb, "wd-res-1");
                assertTrue(exec.accepted);
                mgr.admitRemoteLease("wd-call-1", "msess-wd", "dialing", 15);

                // 40 s ring with periodic 5 s renewals MUST NOT false-hangup!
                for (long seq = 2; seq <= 8; seq++) {
                    fakeNow.addAndGet(5_000L);
                    HostedVoiceSessionManager.RenewResult rr = mgr.renewLease("wd-call-1", seq, 15);
                    assertTrue("Ring renewal #" + seq + " must succeed", rr.accepted);
                    svc.runHostedVoiceWatchdogTick();
                    Thread.sleep(20);
                    assertEquals("Live renewals during 40s ring must NOT trigger hangup", 0, bridge.hangupCalls.get());
                }

                // Transition to active; simulate Core disconnect (no more renewals) + uncertain hangup!
                mgr.transitionToActive("wd-call-1");
                bridge.nextHangupResp.set(Json.obj("ok", false, "error", "sip_bye_unconfirmed",
                    "status", Json.obj("ending_unknown", true, "uncertain_call_id", "wd-call-1")));
                bridge.nextStatusResp.set(Json.obj("state", "registered", "ims_registered", true,
                    "voice_available", true, "messaging_available", true,
                    "active_call", Json.obj("call_id", "wd-call-1")));

                fakeNow.addAndGet(16_000L); // Past 15 s lease expiry!
                svc.runHostedVoiceWatchdogTick();
                long deadline = System.currentTimeMillis() + 3000;
                while (bridge.hangupCalls.get() == 0 && System.currentTimeMillis() < deadline) {
                    Thread.sleep(15);
                }
                assertEquals("Expired 15s lease MUST trigger physical carrier hangup", 1, bridge.hangupCalls.get());
                while (!mgr.isQuarantined() && System.currentTimeMillis() < deadline) {
                    Thread.sleep(15);
                }
                assertTrue("Unconfirmed hangup must enter QuarantineReconciler", mgr.isQuarantined());
                assertFalse("voice_ready MUST be false while quarantined", ctrl.hostedLineSnapshot().voiceReady);
                assertEquals("ending_unknown", ctrl.hostedLineSnapshot().blockingReason);

                // Carrier still reports active at T+3s -> probe observes still_active and retries hangup;
                // then carrier reports idle at T+6s -> quarantine resolves back to Ready!
                fakeNow.addAndGet(3_000L);
                svc.runHostedVoiceWatchdogTick();
                Thread.sleep(60);
                assertTrue("Quarantine probe should have queried vowifiStatus", bridge.statusCalls.get() >= 1);

                bridge.nextStatusResp.set(Json.obj("state", "registered", "ims_registered", true,
                    "voice_available", true, "messaging_available", true));
                fakeNow.addAndGet(3_000L);
                svc.runHostedVoiceWatchdogTick();
                deadline = System.currentTimeMillis() + 3000;
                while (mgr.isQuarantined() && System.currentTimeMillis() < deadline) {
                    Thread.sleep(15);
                }
                assertFalse("QuarantineReconciler MUST unlock line once carrier reports idle", mgr.isQuarantined());
                assertTrue("voice_ready MUST return to true after reconciliation", ctrl.hostedLineSnapshot().voiceReady);
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
            }
        }
    }

    @Test
    public void incomingHostedCallEventsAndLocalUserWinsAnsweredElsewhere() throws Exception {
        Voice2BBridge bridge = new Voice2BBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();

        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", Link.CAP_HOSTED_TELEPHONY)
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                        agentWs.set(ws);
                    }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            JSONObject obj = new JSONObject(text);
                            if ("hello".equals(obj.optString("kind"))) {
                                ws.send(Json.obj("kind", "hello_ack",
                                    "hello_ack", Json.obj("schema_version", 1)).toString());
                            }
                            if ("telephony_event".equals(obj.optString("kind"))) {
                                String oid = obj.getJSONObject("telephony_event").getString("origin_event_id");
                                ws.send(Json.obj("kind", "telephony_event_ack",
                                    "telephony_event_ack", Json.obj("schema_version", 1,
                                        "origin_event_id", oid, "accepted", true)).toString());
                            }
                            agentFrames.add(obj);
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) {
                        ws.close(code, null);
                    }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-inc", "csrf-inc");
            // Physical local user answers locally in this test, so RECORD_AUDIO is granted.
            AgentService svc = newTestService(api, ctrl, null, true);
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
                    "card_id", CARD_HOSTED,
                    "publication_revision", report.getLong("publication_revision")
                );

                // 1. Native incoming_call -> emits telephony_event kind="incoming_call" call_state="ringing_in"!
                bridge.eventCallbacks.onEvent(Json.obj("kind", "incoming_call",
                    "call_id", "inc-2b-1", "caller", "+10005550133").toString());
                JSONObject incEvEnv = pollKind(agentFrames, "telephony_event", 5);
                assertNotNull("Expected incoming_call telephony_event", incEvEnv);
                JSONObject incEv = incEvEnv.getJSONObject("telephony_event");
                assertEquals("incoming_call", incEv.getString("kind"));
                assertEquals("inc-2b-1", incEv.getString("call_id"));
                assertEquals("ringing_in", incEv.getString("call_state"));
                String incomingEventId = incEv.getString("incoming_event_id");
                assertFalse(incomingEventId.isEmpty());

                // 2. Physical local user answers FIRST -> emits call_state_changed answered_elsewhere!
                ctrl.answer("inc-2b-1");
                JSONObject elseEvEnv = null;
                long elseDeadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(5);
                while (System.nanoTime() < elseDeadline) {
                    JSONObject cand = pollKind(agentFrames, "telephony_event", 2);
                    if (cand == null) break;
                    if ("call_state_changed".equals(cand.getJSONObject("telephony_event").optString("kind"))) {
                        elseEvEnv = cand;
                        break;
                    }
                }
                assertNotNull("Expected call_state_changed answered_elsewhere event", elseEvEnv);
                assertEquals("call_state_changed", elseEvEnv.getJSONObject("telephony_event").getString("kind"));
                assertEquals("answered_elsewhere", elseEvEnv.getJSONObject("telephony_event").getString("call_state"));

                // 3. Core sends answer telephony_request -> answered_elsewhere, ZERO extra JNI answer!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-ans-late",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-ans-late",
                        "action", "answer", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence, "call_id", "inc-2b-1", "media_session_id", "msess-late",
                        "incoming_event_id", incomingEventId, "lease_ttl_seconds", 15)).toString());
                JSONObject ansResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertFalse(ansResp.getBoolean("accepted"));
                assertEquals("answered_elsewhere", ansResp.getJSONObject("answer_result").getString("code"));
                assertEquals("answered_elsewhere", ansResp.getJSONObject("failure").getString("code"));
                assertEquals(1, bridge.answerCalls.get());

                // 4. Core remote hangup MUST NOT tear down local_user's active call!
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-hang-local",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-hang-local",
                        "action", "hangup", "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                        "fence", fence, "call_id", "inc-2b-1")).toString());
                JSONObject hangResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertFalse(hangResp.getBoolean("accepted"));
                assertEquals("owner_scope_mismatch", hangResp.getJSONObject("failure").getString("code"));
                assertEquals(0, bridge.hangupCalls.get());
                assertNotNull("Local user call must stay intact", ctrl.state().activeCall);
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
            }
        }
    }

    @Test
    public void androidCallerVoiceRoutesAdmissionsAndLoserHangupGuard() throws Exception {
        // 1. Snapshot normalization merges voice_routes[] and hosted_calls[] cleanly!
        AgentService svc = new AgentService();
        try {
            JSONObject snap = svc.normalizeSnapshot(Json.obj(
                "lines", new JSONArray().put(Json.obj(
                    "id", LINE_HOSTED, "card_id", CARD_HOSTED, "name", "Pixel Hosted",
                    "enabled", true, "execution_mode", "agent_hosted", "management", "host_only",
                    "provider_kind", "android_local_vowifi", "host_agent_id", AGENT_ID,
                    "host_label", "Pixel-2B", "presence_state", "ready", "sms_ready", true
                )),
                "voice_routes", new JSONArray().put(Json.obj(
                    "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                    "execution_kind", "agent_hosted", "management_mode", "host_only",
                    "provider_kind", "android_local_vowifi", "presence_state", "ready",
                    "voice_ready", true, "quarantined", false, "execution_revision", 4
                )),
                "hosted_calls", new JSONArray().put(Json.obj(
                    "incoming_event_id", "iev-caller-1", "call_id", "hcall-in-1",
                    "line_id", LINE_HOSTED, "card_id", CARD_HOSTED,
                    "caller", "+10005550111", "state", "ringing_in",
                    "actionable", true, "answered_elsewhere", false, "execution_revision", 4
                )),
                "cellular_calls", new JSONArray(),
                "messages", new JSONArray()
            ));
            JSONObject line = snap.getJSONArray("lines").getJSONObject(0);
            assertTrue(line.getBoolean("voice_ready"));
            assertEquals(4L, line.getLong("execution_revision"));
            assertEquals(R.string.route_ready, UiLabels.routeState(line, "vowifi", false, true));
            JSONObject hostedInc = line.getJSONObject("hosted_incoming");
            assertEquals("iev-caller-1", hostedInc.getString("incoming_event_id"));
            GatewayApi.requireReady(line, "vowifi_call");

            // Quarantined route fails closed!
            JSONObject quarantinedLine = new JSONObject(line.toString()).put("quarantined", true);
            assertEquals(R.string.route_unavailable, UiLabels.routeState(quarantinedLine, "vowifi", false, true));
            assertThrows(IOException.class, () -> GatewayApi.requireReady(quarantinedLine, "vowifi_call"));

            // 2. CallPlan + CallRecovery contracts for hosted outbound & incoming admissions!
            CallPlan outPlan = new CallPlan(line, "vowifi", "+10005550199", null);
            assertTrue(outPlan.hosted);
            assertEquals("/v1/calls/admissions", outPlan.admissionPath());
            JSONObject prepBody = outPlan.admissionPrepareBody("android-caller");
            assertEquals("out", prepBody.getString("direction"));
            assertEquals(4L, prepBody.getLong("expected_execution_revision"));
            assertEquals("+10005550199", prepBody.getString("callee"));

            CallPlan inPlan = new CallPlan(line, "vowifi", "", hostedInc);
            assertTrue(inPlan.hosted);
            assertEquals("iev-caller-1", inPlan.incomingEventId);
            assertEquals("hcall-in-1", inPlan.id);
            assertTrue(CallRecovery.rejectedAdmission(inPlan,
                new GatewayApi.Failure(409, Json.obj("code", "incoming_call_already_claimed"))));
            assertTrue(CallRecovery.rejectedAdmission(inPlan,
                new GatewayApi.Failure(409, Json.obj("code", "answered_elsewhere"))));
            assertTrue(CallRecovery.rejectedAdmission(inPlan,
                new GatewayApi.Failure(412, Json.obj("code", "hosted_media_not_ready"))));
            assertTrue(CallRecovery.terminal(inPlan, "ms-1", Json.obj("state", "ended", "code", "ended")));

            // 3. Incoming loser-hangup protection on RemoteCall: unconfirmed incoming hosted call
            //    hanging up MUST send ONLY DELETE /v1/calls/admissions/{id}, NEVER POST /actions hangup!
            HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
            List<String> seenRequests = new CopyOnWriteArrayList<>();
            try (MockWebServer server = new MockWebServer()) {
                server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
                server.setDispatcher(new Dispatcher() {
                    @Override public MockResponse dispatch(RecordedRequest req) {
                        seenRequests.add(req.getMethod() + " " + req.getPath());
                        if ("DELETE".equals(req.getMethod()) && "/v1/calls/admissions/adm-loser-1".equals(req.getPath())) {
                            return new MockResponse().setResponseCode(204);
                        }
                        if ("POST".equals(req.getMethod()) && "/v1/calls/admissions".equals(req.getPath())) {
                            return new MockResponse().setResponseCode(201).setBody(Json.obj(
                                "admission_id", "adm-rej-1", "owner_lease_id", "lease-rej-1",
                                "media_session_id", "ms-rej-1", "ws_path", "/api/hosted-browser-media/ms-rej-1/ws",
                                "initial_ticket", "ticket-12345678901234567890123456789012"
                            ).toString());
                        }
                        if ("POST".equals(req.getMethod()) && "/v1/calls/admissions/adm-rej-1/actions".equals(req.getPath())) {
                            return new MockResponse().setResponseCode(200).setBody(Json.obj(
                                "admission_id", "adm-rej-1", "call_id", "hcall-in-1",
                                "action", "reject", "state", "ended", "code", "rejected"
                            ).toString());
                        }
                        if ("GET".equals(req.getMethod()) && "/v1/calls/admissions/adm-loser-1".equals(req.getPath())) {
                            return new MockResponse().setResponseCode(404).setBody("{\"code\":\"call_admission_not_found\"}");
                        }
                        return new MockResponse().setResponseCode(200).setBody("{}");
                    }
                });
                server.start();
                GatewayApi api = new GatewayApi(
                    new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                    "sess-caller", "csrf-caller");
                try {
                    svc.setMainDispatcherForTest(r -> { r.run(); return true; });
                    svc.setTileRefreshHostForTest(c -> {});
                    svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
                        @Override public boolean hasRecordAudioPermission() { return true; }
                        @Override public boolean hasPostNotificationsPermission() { return false; }
                        @Override public Notification buildAvailabilityNotification() { return null; }
                        @Override public void startAvailabilityForeground(int id, Notification note, int type) {}
                        @Override public void notifyAvailability(int id, Notification note) {}
                    });
                    setField(svc, "api", api);
                    setField(svc, "available", true);
                    setField(svc, "online", true);

                    RemoteCall loser = new RemoteCall(svc, api, inPlan, svc.io);
                    setField(svc, "call", loser);
                    loser.admissionId = "adm-loser-1";
                    loser.ownerLeaseId = "lease-loser-1";
                    loser.session = "ms-loser-1";
                    loser.submitted = true;
                    // admissionAccepted remains FALSE (unconfirmed loser!)
                    loser.hangup();

                    long deadline = System.currentTimeMillis() + 3000;
                    while (!seenRequests.contains("DELETE /v1/calls/admissions/adm-loser-1")
                            && System.currentTimeMillis() < deadline) {
                        Thread.sleep(20);
                    }
                    assertTrue("Loser MUST send DELETE /v1/calls/admissions/adm-loser-1, saw=" + seenRequests,
                        seenRequests.contains("DELETE /v1/calls/admissions/adm-loser-1"));
                    assertFalse("Loser MUST NEVER send POST /actions hangup against winner's call!",
                        seenRequests.contains("POST /v1/calls/admissions/adm-loser-1/actions"));

                    // 4. Hosted incoming reject via AgentService.reject() -> POST /admissions + POST /actions reject!
                    setField(svc, "call", null);
                    CountDownLatch rejected = new CountDownLatch(1);
                    svc.reject(line, "vowifi", hostedInc, rejected::countDown);
                    assertTrue("Hosted reject must succeed", rejected.await(3, TimeUnit.SECONDS));
                    assertTrue(seenRequests.contains("POST /v1/calls/admissions"));
                    assertTrue(seenRequests.contains("POST /v1/calls/admissions/adm-rej-1/actions"));
                } finally {
                    api.close();
                }
            }
        } finally {
            svc.onDestroy();
        }
    }

    @Test
    public void nativeAudioAcceptsPreMarkActiveCallTransitionAfterCanaryReadyAndRejectsInvalidPurposes() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        java.util.concurrent.ScheduledExecutorService timer = java.util.concurrent.Executors.newSingleThreadScheduledExecutor();
        android.content.Context testCtx = new android.content.ContextWrapper(null);

        try {
            // (a) Happy path (TA-5B-2): canary ready -> browser.media.started{purpose:"call", media_epoch:2}
            //     arriving BEFORE markActive() MUST NOT close socket, must continue receiving 320B PCM,
            //     and must transition cleanly on markActive() without regressing state to audio_checking.
            AtomicReference<WebSocket> srvWsA = new AtomicReference<>();
            CountDownLatch gotHelloA = new CountDownLatch(1);
            try (MockWebServer server = new MockWebServer()) {
                server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
                server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onOpen(WebSocket ws, okhttp3.Response response) { srvWsA.set(ws); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            if ("browser.media.hello".equals(new JSONObject(text).optString("type"))) {
                                gotHelloA.countDown();
                            }
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
                server.start();

                GatewayApi api = new GatewayApi(
                    new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                    "sess-na-a", "csrf-na-a");
                List<Integer> states = new CopyOnWriteArrayList<>();
                List<Integer> ended = new CopyOnWriteArrayList<>();
                NativeAudio audio = new NativeAudio(testCtx, api, timer, false, new NativeAudio.Events() {
                    @Override public void state(int label) { states.add(label); }
                    @Override public void ended(int label) { ended.add(label); }
                });
                try {
                    java.util.concurrent.CompletableFuture<Void> ready = audio.prepare(
                        Json.obj("media_session_id", "ms-na-a", "ws_path", "/api/hosted-browser-media/ms-na-a/ws"),
                        "ticket-na-a-123456789012345678901234567890");
                    assertTrue(gotHelloA.await(3, TimeUnit.SECONDS));

                    srvWsA.get().send(Json.obj("type", "browser.media.claimed", "version", 1,
                        "challenge", "chal-a", "resume_ticket", "res-a", "connection_epoch", 1, "media_epoch", 1).toString());
                    srvWsA.get().send(Json.obj("type", "browser.media.started", "version", 1,
                        "purpose", "canary", "media_epoch", 1).toString());
                    srvWsA.get().send(Json.obj("type", "browser.media.status", "version", 1, "ready", true).toString());
                    ready.get(3, TimeUnit.SECONDS);
                    assertFalse(audio.closed);
                    assertTrue(audio.started);
                    assertFalse(audio.active);

                    int statesBeforeCallStart = states.size();
                    // Core Commit() pushes browser.media.started{purpose:"call", media_epoch:2} BEFORE HTTP 200 -> markActive()!
                    srvWsA.get().send(Json.obj("type", "browser.media.started", "version", 1,
                        "purpose", "call", "media_epoch", 2).toString());
                    srvWsA.get().send(ByteString.of(syntheticPcm(320, (byte) 0x33)));
                    srvWsA.get().send(ByteString.of(syntheticPcm(320, (byte) 0x44)));

                    Field receivedField = NativeAudio.class.getDeclaredField("received");
                    receivedField.setAccessible(true);
                    AtomicLong receivedCount = (AtomicLong) receivedField.get(audio);
                    long deadline = System.currentTimeMillis() + 3_000L;
                    while (receivedCount.get() < 2L && !audio.closed && System.currentTimeMillis() < deadline) {
                        Thread.sleep(15L);
                    }
                    assertFalse("Pre-markActive call transition MUST NOT close NativeAudio (reason="
                        + audio.closedReason + ", ended=" + ended + ")", audio.closed);
                    assertTrue("ended must remain empty on valid pre-markActive call transition", ended.isEmpty());
                    assertEquals("NativeAudio must continue receiving 320B PCM frames after call transition",
                        2L, receivedCount.get());
                    assertEquals("Pre-markActive call transition must not emit audio_checking again",
                        statesBeforeCallStart, states.size());
                    assertEquals("media_epoch must advance to 2", 2L, audio.mediaEpochForTest());

                    audio.markActive();
                    assertTrue(audio.active);
                    assertTrue(states.contains(R.string.audio_connected));

                    // Fail-closed even while active: unsolicited "canary" during active call MUST fail!
                    srvWsA.get().send(Json.obj("type", "browser.media.started", "version", 1,
                        "purpose", "canary", "media_epoch", 2).toString());
                    deadline = System.currentTimeMillis() + 3_000L;
                    while (ended.isEmpty() && System.currentTimeMillis() < deadline) {
                        Thread.sleep(15L);
                    }
                    assertTrue("Unsolicited canary while active must fail closed", audio.closed);
                    assertEquals(Integer.valueOf(R.string.audio_invalid_handshake), ended.get(0));
                } finally {
                    audio.close();
                    api.close();
                }
            }

            // (b) Fail-closed: unsolicited "call" BEFORE canary ready MUST fail with audio_invalid_handshake!
            AtomicReference<WebSocket> srvWsB = new AtomicReference<>();
            CountDownLatch gotHelloB = new CountDownLatch(1);
            try (MockWebServer server = new MockWebServer()) {
                server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
                server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onOpen(WebSocket ws, okhttp3.Response response) { srvWsB.set(ws); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            if ("browser.media.hello".equals(new JSONObject(text).optString("type"))) {
                                gotHelloB.countDown();
                            }
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
                server.start();

                GatewayApi api = new GatewayApi(
                    new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                    "sess-na-b", "csrf-na-b");
                CountDownLatch endedLatchB = new CountDownLatch(1);
                AtomicInteger endedReasonB = new AtomicInteger();
                NativeAudio audio = new NativeAudio(testCtx, api, timer, false, new NativeAudio.Events() {
                    @Override public void state(int label) {}
                    @Override public void ended(int label) { endedReasonB.set(label); endedLatchB.countDown(); }
                });
                try {
                    audio.prepare(
                        Json.obj("media_session_id", "ms-na-b", "ws_path", "/api/hosted-browser-media/ms-na-b/ws"),
                        "ticket-na-b-123456789012345678901234567890");
                    assertTrue(gotHelloB.await(3, TimeUnit.SECONDS));
                    srvWsB.get().send(Json.obj("type", "browser.media.claimed", "version", 1,
                        "challenge", "chal-b", "resume_ticket", "res-b", "connection_epoch", 1).toString());
                    srvWsB.get().send(Json.obj("type", "browser.media.started", "version", 1,
                        "purpose", "call", "media_epoch", 2).toString());
                    assertTrue(endedLatchB.await(3, TimeUnit.SECONDS));
                    assertEquals(R.string.audio_invalid_handshake, endedReasonB.get());
                    assertTrue(audio.closed);
                } finally {
                    audio.close();
                    api.close();
                }
            }

            // (c) Fail-closed: duplicate "canary" AFTER started == true MUST fail with audio_invalid_handshake!
            AtomicReference<WebSocket> srvWsC = new AtomicReference<>();
            CountDownLatch gotHelloC = new CountDownLatch(1);
            try (MockWebServer server = new MockWebServer()) {
                server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
                server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onOpen(WebSocket ws, okhttp3.Response response) { srvWsC.set(ws); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            if ("browser.media.hello".equals(new JSONObject(text).optString("type"))) {
                                gotHelloC.countDown();
                            }
                        } catch (Exception ignored) {}
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
                server.start();

                GatewayApi api = new GatewayApi(
                    new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                    "sess-na-c", "csrf-na-c");
                CountDownLatch endedLatchC = new CountDownLatch(1);
                AtomicInteger endedReasonC = new AtomicInteger();
                NativeAudio audio = new NativeAudio(testCtx, api, timer, false, new NativeAudio.Events() {
                    @Override public void state(int label) {}
                    @Override public void ended(int label) { endedReasonC.set(label); endedLatchC.countDown(); }
                });
                try {
                    audio.prepare(
                        Json.obj("media_session_id", "ms-na-c", "ws_path", "/api/hosted-browser-media/ms-na-c/ws"),
                        "ticket-na-c-123456789012345678901234567890");
                    assertTrue(gotHelloC.await(3, TimeUnit.SECONDS));
                    srvWsC.get().send(Json.obj("type", "browser.media.claimed", "version", 1,
                        "challenge", "chal-c", "resume_ticket", "res-c", "connection_epoch", 1).toString());
                    srvWsC.get().send(Json.obj("type", "browser.media.started", "version", 1,
                        "purpose", "canary", "media_epoch", 1).toString());
                    srvWsC.get().send(Json.obj("type", "browser.media.started", "version", 1,
                        "purpose", "canary", "media_epoch", 1).toString());
                    assertTrue(endedLatchC.await(3, TimeUnit.SECONDS));
                    assertEquals(R.string.audio_invalid_handshake, endedReasonC.get());
                    assertTrue(audio.closed);
                } finally {
                    audio.close();
                    api.close();
                }
            }
        } finally {
            timer.shutdownNow();
        }
    }
}
