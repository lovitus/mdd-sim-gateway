package com.lovitus.mddagent;

import android.app.Notification;

import com.lovitus.mddagent.local.DeviceCallArbiter;
import com.lovitus.mddagent.local.HeadlessNetworkAudioBridge;
import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.lang.reflect.Field;
import java.util.Arrays;
import java.util.concurrent.BlockingQueue;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.Request;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okhttp3.mockwebserver.MockResponse;
import okhttp3.mockwebserver.MockWebServer;
import okhttp3.mockwebserver.RecordedRequest;
import okhttp3.tls.HandshakeCertificates;
import okhttp3.tls.HeldCertificate;
import okio.ByteString;

import static org.junit.Assert.*;

/**
 * Phase 2A Android unit tests:
 * 1. HeadlessNetworkAudioBridge: /v1/agent/media/ws auth headers, strict agent.media.ready ACK,
 *    isolated pre-admission CANARY echo + flush on switchToLiveCall(), exact 320B 8 kHz binary PCM
 *    + 16 kHz AMR-WB resampling, and bounded 5-frame (~100 ms) drop-oldest queue.
 * 2. REMOTE_CORE headless call mic-FGS exemption: zero RECORD_AUDIO / mic FGS, explicitly exempt
 *    from AgentService.handleLocalVowifiState mic-promotion auto-hangup (while LOCAL_USER still enforces it).
 * 3. Atomic DeviceCallArbiter exclusion across REMOTE_CALL / LOCAL_VOWIFI_USER / HOSTED_VOWIFI_REMOTE
 *    and local-user-wins answered_elsewhere race protection.
 * 4. callOpLock released before blocking vowifiAnswer JNI so concurrent hangup never deadlocks,
 *    plus typed AnswerOutcome ending_unknown propagation.
 */
public class Phase2AHeadlessVoiceTest {

    private static final String CARD_HOSTED = "8944110000000002420";
    private static final String READER = "072f:90cc:HOSTED2A";
    private static final String AGENT_ID = "android-hosted-2a";
    private static final String AGENT_TOKEN = "tok-hosted-2a-1234567890123456789012345678";
    private static final String MEDIA_TOKEN = "media-tok-2a-123456789012345678901234567890";

    private static void setField(AgentService svc, String name, Object value) throws Exception {
        Field f = AgentService.class.getDeclaredField(name);
        f.setAccessible(true);
        f.set(svc, value);
    }

    private static byte[] syntheticPcmFrame(int length, byte fill) {
        byte[] frame = new byte[length];
        Arrays.fill(frame, fill);
        return frame;
    }

    private static final class VoiceTestBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicInteger dialCalls = new AtomicInteger();
        final AtomicInteger answerCalls = new AtomicInteger();
        final AtomicInteger hangupCalls = new AtomicInteger();
        final AtomicInteger uplinkPcmCalls = new AtomicInteger();
        final BlockingQueue<byte[]> uplinkFrames = new LinkedBlockingQueue<>();
        final AtomicReference<JSONObject> nextDialResp = new AtomicReference<>();
        final AtomicReference<JSONObject> nextAnswerResp = new AtomicReference<>();
        volatile CountDownLatch answerEntered;
        volatile CountDownLatch releaseAnswer;
        volatile CountDownLatch hangupEntered;
        volatile MddCoreBridge.AudioCallbacks audioCallbacks;
        volatile MddCoreBridge.EventCallbacks eventCallbacks;

        @Override public long initRuntime(MddCoreBridge.ApduCallbacks apdu,
                                          MddCoreBridge.AudioCallbacks audio,
                                          MddCoreBridge.EventCallbacks events,
                                          MddCoreBridge.DnsCallbacks dns,
                                          String dnsServersJson) {
            this.audioCallbacks = audio;
            this.eventCallbacks = events;
            return 21L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) {
            return Json.obj("iccid", CARD_HOSTED, "imsi", "234300123456789", "mcc", "234", "mnc", "30",
                "msisdn", "+10005550123", "ef_spn", "VoiceSim").toString();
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
            dialCalls.incrementAndGet();
            JSONObject custom = nextDialResp.get();
            if (custom != null) return custom.toString();
            return Json.obj("ok", true, "call_id", callId,
                "outcome", Json.obj("call_id", callId, "outcome", "accepted", "sip_code", 200)).toString();
        }
        @Override public String vowifiAnswer(long handle, String callId) {
            answerCalls.incrementAndGet();
            CountDownLatch entered = answerEntered;
            if (entered != null) entered.countDown();
            CountDownLatch release = releaseAnswer;
            if (release != null) {
                try { release.await(5, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
            }
            JSONObject custom = nextAnswerResp.get();
            if (custom != null) return custom.toString();
            return Json.obj("ok", true, "call_id", callId,
                "outcome", Json.obj("call_id", callId, "outcome", "accepted")).toString();
        }
        @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long handle, String callId) {
            hangupCalls.incrementAndGet();
            CountDownLatch he = hangupEntered;
            if (he != null) he.countDown();
            return "{\"ok\":true}";
        }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) {
            uplinkPcmCalls.incrementAndGet();
            if (pcm != null && length > 0) {
                uplinkFrames.add(Arrays.copyOf(pcm, length));
            }
            return length;
        }
    }

    private static final class SimpleTransport implements UsbReaderArbiter.CardTransport {
        private volatile boolean closed;
        @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
        @Override public long getInsertionGeneration() { return 6L; }
        @Override public boolean isClosed() { return closed; }
        @Override public void status() {}
        @Override public void close() { closed = true; }
    }

    private static LocalVowifiController newRegisteredController(VoiceTestBridge bridge) throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new SimpleTransport(), null, null);
        arbiter.onAttached(READER, "Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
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

    @Test
    public void headlessNetworkAudioBridgeCanaryFlushLiveDuplexAndResampling() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<ByteString> serverReceivedBinary = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> serverWs = new AtomicReference<>();
        CountDownLatch wsOpened = new CountDownLatch(1);
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);

            // 1. First attempt: wrong session_id in agent.media.ready MUST fail closed!
            server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                    ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"wrong-sess\"}");
                }
                @Override public void onClosing(WebSocket ws, int code, String reason) {
                    ws.close(code, null);
                }
            }));

            // 2. Second attempt: valid agent.media.ready -> canary echo -> switchToLiveCall() -> live duplex + 16k resample!
            server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                    serverWs.set(ws);
                    ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"msess-2a\"}");
                    wsOpened.countDown();
                }
                @Override public void onMessage(WebSocket ws, ByteString bytes) {
                    serverReceivedBinary.add(bytes);
                }
                @Override public void onClosing(WebSocket ws, int code, String reason) {
                    ws.close(code, null);
                }
            }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "browser-sess", "csrf-2a");
            try {
                Request badReq = HeadlessNetworkAudioBridge.buildMediaWebSocketRequest(
                    api.request("/v1/agent/media/ws"), AGENT_ID, AGENT_TOKEN, "proc-2a", "msess-bad", MEDIA_TOKEN);
                HeadlessNetworkAudioBridge badBridge = new HeadlessNetworkAudioBridge(
                    api.http, badReq, "msess-bad", (r, p, l) -> {}, null);
                assertThrows(IOException.class, () -> badBridge.connectAndAwaitReady(3000));
                assertFalse(badBridge.isReady());
                server.takeRequest(2, TimeUnit.SECONDS);

                BlockingQueue<byte[]> liveUplink = new LinkedBlockingQueue<>();
                AtomicInteger lastUplinkRate = new AtomicInteger();
                Request req = HeadlessNetworkAudioBridge.buildMediaWebSocketRequest(
                    api.request("/v1/agent/media/ws"), AGENT_ID, AGENT_TOKEN, "proc-2a", "msess-2a", MEDIA_TOKEN);
                try (HeadlessNetworkAudioBridge bridge = new HeadlessNetworkAudioBridge(
                        api.http, req, "msess-2a", (rate, pcm, len) -> {
                            lastUplinkRate.set(rate);
                            liveUplink.add(Arrays.copyOf(pcm, len));
                        }, null, 5)) {
                    bridge.connectAndAwaitReady(3000);
                    assertTrue(bridge.isReady());
                    assertEquals(HeadlessNetworkAudioBridge.Mode.CANARY, bridge.mode());

                    RecordedRequest upgrade = server.takeRequest(2, TimeUnit.SECONDS);
                    assertNotNull(upgrade);
                    assertEquals("/v1/agent/media/ws", upgrade.getPath());
                    assertEquals("Bearer " + AGENT_TOKEN, upgrade.getHeader("Authorization"));
                    assertEquals(AGENT_ID, upgrade.getHeader("X-MDD-Agent-ID"));
                    assertEquals("proc-2a", upgrade.getHeader("X-MDD-Agent-Generation"));
                    assertEquals("msess-2a", upgrade.getHeader("X-MDD-Media-Session"));
                    assertEquals(MEDIA_TOKEN, upgrade.getHeader("X-MDD-Media-Token"));
                    assertNull("Session cookie must be stripped on /v1/agent/media/ws", upgrade.getHeader("Cookie"));
                    assertNull("X-MDD-Session must be stripped on /v1/agent/media/ws", upgrade.getHeader("X-MDD-Session"));

                    assertTrue(wsOpened.await(3, TimeUnit.SECONDS));

                    // Pre-admission CANARY mode: binary frames echo back to Core, NEVER reaching carrier uplinkSink!
                    byte[] canaryFrame = syntheticPcmFrame(320, (byte) 0x2A);
                    serverWs.get().send(ByteString.of(canaryFrame));
                    ByteString echoed = serverReceivedBinary.poll(3, TimeUnit.SECONDS);
                    assertNotNull("Expected canary echo frame back on /v1/agent/media/ws", echoed);
                    assertEquals(320, echoed.size());
                    assertArrayEquals(canaryFrame, echoed.toByteArray());
                    assertEquals("Canary MUST NEVER reach carrier uplink", 0, liveUplink.size());
                    assertEquals(1L, bridge.canaryEchoedFrames());

                    // Carrier downlink during CANARY mode MUST be dropped (never leaked to Core).
                    bridge.onDownlinkPcm(syntheticPcmFrame(320, (byte) 0x77));
                    assertNull(serverReceivedBinary.poll(80, TimeUnit.MILLISECONDS));

                    // Switch to LIVE call -> flushes canary state; live 8 kHz bidirectional PCM flows!
                    bridge.switchToLiveCall();
                    assertEquals(HeadlessNetworkAudioBridge.Mode.LIVE, bridge.mode());

                    byte[] up8k = syntheticPcmFrame(320, (byte) 0x33);
                    serverWs.get().send(ByteString.of(up8k));
                    byte[] gotUp = liveUplink.poll(3, TimeUnit.SECONDS);
                    assertNotNull(gotUp);
                    assertEquals(8000, lastUplinkRate.get());
                    assertArrayEquals(up8k, gotUp);

                    byte[] down8k = syntheticPcmFrame(320, (byte) 0x44);
                    bridge.onDownlinkPcm(down8k);
                    ByteString gotDown = serverReceivedBinary.poll(3, TimeUnit.SECONDS);
                    assertNotNull(gotDown);
                    assertEquals(320, gotDown.size());
                    assertArrayEquals(down8k, gotDown.toByteArray());

                    // Fragmented 160B + 160B carrier downlink -> assembled into one exact 320B binary frame.
                    bridge.onDownlinkPcm(syntheticPcmFrame(160, (byte) 0x51));
                    assertNull(serverReceivedBinary.poll(50, TimeUnit.MILLISECONDS));
                    bridge.onDownlinkPcm(syntheticPcmFrame(160, (byte) 0x52));
                    ByteString gotAssembled = serverReceivedBinary.poll(3, TimeUnit.SECONDS);
                    assertNotNull(gotAssembled);
                    assertEquals(320, gotAssembled.size());
                    assertEquals((byte) 0x51, gotAssembled.getByte(0));
                    assertEquals((byte) 0x52, gotAssembled.getByte(160));

                    // AMR-WB 16 kHz carrier format -> resampled cleanly to exact 320B 8 kHz on wire!
                    bridge.onAudioFormat(16000, 1);
                    byte[] down16k = syntheticPcmFrame(640, (byte) 0x10);
                    bridge.onDownlinkPcm(down16k);
                    ByteString gotDecimated = serverReceivedBinary.poll(3, TimeUnit.SECONDS);
                    assertNotNull(gotDecimated);
                    assertEquals("16 kHz 640B carrier frame must emit exact 320B 8 kHz frame", 320, gotDecimated.size());

                    serverWs.get().send(ByteString.of(syntheticPcmFrame(320, (byte) 0x12)));
                    byte[] gotUp16k = liveUplink.poll(3, TimeUnit.SECONDS);
                    assertNotNull(gotUp16k);
                    assertEquals(16000, lastUplinkRate.get());
                    assertEquals("8 kHz 320B wire frame must upsample to 640B for 16 kHz carrier", 640, gotUp16k.length);
                }
            } finally {
                api.close();
            }
        }
    }

    @Test
    public void remoteCoreHostedCallNeedsZeroMicFgsAndIsExemptFromMicAutoHangup() throws Exception {
        VoiceTestBridge bridge = new VoiceTestBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);
        LocalVowifiController.HostedLineSnapshot snap = ctrl.hostedLineSnapshot();
        assertTrue(snap.publishable);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<ByteString> serverDownlink = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> serverWs = new AtomicReference<>();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                    serverWs.set(ws);
                    ws.send("{\"type\":\"agent.media.ready\",\"version\":1,\"session_id\":\"msess-nomic\"}");
                }
                @Override public void onMessage(WebSocket ws, ByteString bytes) {
                    serverDownlink.add(bytes);
                }
                @Override public void onClosing(WebSocket ws, int code, String reason) {
                    ws.close(code, null);
                }
            }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-nomic", "csrf-nomic");
            AgentService svc = new AgentService();
            try {
                AtomicBoolean sawMicFgsAttempt = new AtomicBoolean(false);
                AtomicInteger micPermissionChecks = new AtomicInteger(0);
                AtomicInteger nonMicPromoteCount = new AtomicInteger(0);
                svc.setMainDispatcherForTest(r -> { r.run(); return true; });
                svc.setTileRefreshHostForTest(c -> {});
                svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
                    @Override public boolean hasRecordAudioPermission() {
                        micPermissionChecks.incrementAndGet();
                        return false;
                    }
                    @Override public boolean hasPostNotificationsPermission() { return false; }
                    @Override public Notification buildAvailabilityNotification() { return null; }
                    @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                        if ((type & android.content.pm.ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE) != 0) {
                            sawMicFgsAttempt.set(true);
                            throw new SecurityException("RECORD_AUDIO not granted");
                        }
                        nonMicPromoteCount.incrementAndGet();
                    }
                    @Override public void notifyAvailability(int id, Notification note) {}
                });
                setField(svc, "api", api);
                setField(svc, "available", true);
                setField(svc, "online", true);
                setField(svc, "config", Json.obj("token", "sess-nomic", "agent_id", AGENT_ID, "agent_token", AGENT_TOKEN));
                svc.setTestServices(null, null, null, ctrl);

                HeadlessNetworkAudioBridge headless = svc.openHeadlessMediaBridge(
                    "msess-nomic", MEDIA_TOKEN, ctrl.currentUplinkSinkForHandle(ctrl.currentRuntimeHandle()), null);
                headless.connectAndAwaitReady(3000);

                LocalVowifiController.HostedVoiceExecution exec = ctrl.dialHosted(
                    "hosted-call-1", snap.cardId, snap.runtimeId, snap.runtimeGeneration,
                    snap.readerOwnershipGeneration, snap.simSessionGeneration,
                    "+10005550199", headless, "hosted-res-1");
                assertTrue("Expected hosted dial admitted: " + exec.reason, exec.accepted);
                assertEquals("admitted", exec.outcome);
                assertNotNull(ctrl.state().activeCall);
                assertTrue(ctrl.state().activeCall.isRemoteCoreHosted());
                assertFalse("REMOTE_CORE call must not claim local user mic", ctrl.hasLocalUserActiveCall());

                // Trigger handleLocalVowifiState explicitly with RECORD_AUDIO denied -> MUST NOT hang up hosted call!
                svc.handleLocalVowifiState(ctrl.state());
                Thread.sleep(80);
                assertEquals("REMOTE_CORE call must NEVER even probe RECORD_AUDIO for mic FGS", 0, micPermissionChecks.get());
                assertFalse("REMOTE_CORE call must NEVER request microphone FGS", sawMicFgsAttempt.get());
                assertTrue("Expected non-mic FGS promote for hosted call", nonMicPromoteCount.get() > 0);
                assertEquals("REMOTE_CORE call must be EXEMPT from mic-promotion auto-hangup", 0, bridge.hangupCalls.get());
                assertNotNull("Hosted call must stay active without mic permission", ctrl.state().activeCall);

                // Prove live duplex PCM flows through headless bridge with ZERO LocalAudioBridge!
                byte[] fromCaller = syntheticPcmFrame(320, (byte) 0x5A);
                serverWs.get().send(ByteString.of(fromCaller));
                byte[] gotCarrierUp = bridge.uplinkFrames.poll(3, TimeUnit.SECONDS);
                assertNotNull(gotCarrierUp);
                assertArrayEquals(fromCaller, gotCarrierUp);

                byte[] fromCarrier = syntheticPcmFrame(320, (byte) 0x6B);
                bridge.audioCallbacks.onDownlinkPcm(fromCarrier);
                ByteString gotServerDown = serverDownlink.poll(3, TimeUnit.SECONDS);
                assertNotNull(gotServerDown);
                assertArrayEquals(fromCarrier, gotServerDown.toByteArray());

                // Hang up hosted call -> releases DeviceCallArbiter and closes headless bridge cleanly!
                ctrl.hangup();
                assertNull(ctrl.state().activeCall);
                assertFalse(svc.deviceCallArbiter().isBusy());
                assertTrue(headless.isClosed());

                // Contrast: LOCAL_USER active call without RECORD_AUDIO MUST still check mic permission and auto-hangup!
                CountDownLatch localHangup = new CountDownLatch(1);
                bridge.hangupEntered = localHangup;
                ctrl.dialForCard(READER, CARD_HOSTED, ctrl.state().sessionToken(), "+10005550177");
                if (ctrl.hasLocalUserActiveCall()) {
                    svc.handleLocalVowifiState(ctrl.state());
                }
                assertTrue("LOCAL_USER call without RECORD_AUDIO must still auto-hangup",
                    localHangup.await(3, TimeUnit.SECONDS));
                assertTrue("LOCAL_USER call must have checked RECORD_AUDIO permission", micPermissionChecks.get() > 0);
            } finally {
                svc.onDestroy();
                api.close();
                ctrl.shutdown();
            }
        }
    }

    @Test
    public void atomicDeviceCallArbiterAndLocalUserWinsAnsweredElsewhereAndCallOpLockNonBlocking() throws Exception {
        // 1. Atomic DeviceCallArbiter exclusion + loser-release guard.
        DeviceCallArbiter arbiter = new DeviceCallArbiter();
        assertTrue(arbiter.tryAcquire("tok-a", DeviceCallArbiter.OwnerKind.REMOTE_CALL));
        assertFalse("Second owner cannot acquire while tok-a holds device",
            arbiter.tryAcquire("tok-b", DeviceCallArbiter.OwnerKind.HOSTED_VOWIFI_REMOTE));
        assertFalse("Losing token MUST NOT release winner's reservation", arbiter.release("tok-b"));
        assertTrue(arbiter.isBusy());
        assertTrue("Same token+kind upgrade is idempotent",
            arbiter.tryAcquire("tok-a", DeviceCallArbiter.OwnerKind.REMOTE_CALL));
        assertTrue(arbiter.release("tok-a"));
        assertFalse(arbiter.isBusy());

        // 2. Local-user-wins race: local user answers incoming call -> hosted answer returns answered_elsewhere!
        VoiceTestBridge bridge = new VoiceTestBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);
        ctrl.setDeviceCallArbiter(arbiter);
        LocalVowifiController.HostedLineSnapshot snap = ctrl.hostedLineSnapshot();
        try {
            bridge.eventCallbacks.onEvent(Json.obj("kind", "incoming_call", "call_id", "in-race-1", "caller", "+10005550155").toString());
            assertNotNull(ctrl.state().pendingIncoming);

            // Physical local user answers first!
            ctrl.answer("in-race-1");
            assertEquals(1, bridge.answerCalls.get());
            assertNotNull(ctrl.state().activeCall);
            assertFalse(ctrl.state().activeCall.isRemoteCoreHosted());

            // Core arrives 50 ms later with answerHosted -> answered_elsewhere, ZERO extra JNI answer, local call intact!
            HeadlessNetworkAudioBridge dummyHeadless = new HeadlessNetworkAudioBridge(
                new okhttp3.OkHttpClient(),
                new Request.Builder().url("https://localhost/v1/agent/media/ws").build(),
                "msess-race", (r, p, l) -> {}, null);
            LocalVowifiController.HostedVoiceExecution raceExec = ctrl.answerHosted(
                "in-race-1", snap.cardId, snap.runtimeId, snap.runtimeGeneration,
                snap.readerOwnershipGeneration, snap.simSessionGeneration,
                dummyHeadless, "hosted-race-1");
            assertFalse(raceExec.accepted);
            assertEquals("answered_elsewhere", raceExec.outcome);
            assertEquals("answered_elsewhere", raceExec.failureCode);
            assertEquals("Local-user-wins must NOT re-invoke vowifiAnswer", 1, bridge.answerCalls.get());
            assertEquals("Local user's call must stay active", "in-race-1", ctrl.state().activeCall.callId);
            dummyHeadless.close();
            ctrl.hangup();
            assertFalse(arbiter.isBusy());

            // 3. answer() releases callOpLock BEFORE blocking JNI so concurrent hangup() NEVER deadlocks!
            bridge.eventCallbacks.onEvent(Json.obj("kind", "incoming_call", "call_id", "in-block-2", "caller", "+10005550166").toString());
            CountDownLatch enteredAnswer = new CountDownLatch(1);
            CountDownLatch releaseAnswer = new CountDownLatch(1);
            CountDownLatch enteredHangup = new CountDownLatch(1);
            bridge.answerEntered = enteredAnswer;
            bridge.releaseAnswer = releaseAnswer;
            bridge.hangupEntered = enteredHangup;
            bridge.nextAnswerResp.set(Json.obj("ok", false, "call_id", "in-block-2", "error", "canceled",
                "outcome", Json.obj("call_id", "in-block-2", "outcome", "ending_unknown")));

            Thread answerThread = new Thread(() -> {
                try { ctrl.answer("in-block-2"); } catch (Exception ignored) {}
            });
            answerThread.start();
            assertTrue("answer() should enter blocking JNI", enteredAnswer.await(3, TimeUnit.SECONDS));

            // While answer() is STILL blocked inside JNI, hangup() must acquire callOpLock immediately
            // AND invoke bridge.vowifiHangup for the in-flight answering call!
            Thread hangupThread = new Thread(() -> {
                try { ctrl.hangup(); } catch (Exception ignored) {}
            });
            hangupThread.start();
            assertTrue("hangup() MUST invoke bridge.vowifiHangup while vowifiAnswer is blocked",
                enteredHangup.await(2, TimeUnit.SECONDS));
            hangupThread.join(2000);
            assertFalse("hangup() must finish without waiting for blocked vowifiAnswer", hangupThread.isAlive());

            releaseAnswer.countDown();
            answerThread.join(3000);
            assertTrue("ending_unknown AnswerOutcome must propagate to controller state", ctrl.state().endingUnknown);
            assertEquals("in-block-2", ctrl.state().uncertainCallId);
        } finally {
            ctrl.shutdown();
        }
    }
}
