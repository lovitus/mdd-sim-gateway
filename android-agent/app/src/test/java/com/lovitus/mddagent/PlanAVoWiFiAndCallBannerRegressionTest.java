package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import okhttp3.mockwebserver.MockResponse;
import okhttp3.mockwebserver.MockWebServer;
import okhttp3.tls.HandshakeCertificates;
import okhttp3.tls.HeldCertificate;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.File;
import java.lang.reflect.Field;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.*;

/**
 * Deterministic Red->Green regression tests for:
 * 1) Plan A.1: Local VoWiFi interrupted-attempt cooldown self-healing (no permanent Reconcile lockout after MIUI kill)
 * 2) Plan A.2: 600s max backoff ceiling (reducing ScreenOffCPUCheckKill risk)
 * 3) Bug #2: RemoteCall hosted admission 404 falling back to ended /v1/calls history cleanly
 */
public class PlanAVoWiFiAndCallBannerRegressionTest {

    private static final String READER = "2ce3:9563@usb:002/002";
    private static final String CARD_UK = "8944300000000000001";

    private static final class FakeScheduler implements LocalVowifiController.ReconnectScheduler {
        long now = 1_800_000_000_000L;
        final List<Long> delays = new ArrayList<>();
        final List<Runnable> tasks = new ArrayList<>();

        @Override public long nowMs() { return now; }
        @Override public Cancellable schedule(long delayMs, Runnable task) {
            delays.add(delayMs);
            tasks.add(task);
            return () -> tasks.remove(task);
        }
        void advanceAndRunAll(long deltaMs) {
            now += deltaMs;
            List<Runnable> copy = new ArrayList<>(tasks);
            tasks.clear();
            for (Runnable r : copy) r.run();
        }
    }

    private static final class StubBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicInteger registerCalls = new AtomicInteger(0);

        @Override public long initRuntime(MddCoreBridge.ApduCallbacks a, MddCoreBridge.AudioCallbacks au,
                                          MddCoreBridge.EventCallbacks ev, MddCoreBridge.DnsCallbacks d, String dns) { return 1L; }
        @Override public int updateDnsServers(long h, String dns) { return 0; }
        @Override public void destroyRuntime(long h) {}
        @Override public String simReadIdentity(long h) {
            return Json.obj("ok", true, "iccid", CARD_UK, "imsi", "234300000000001",
                "mcc", "234", "mnc", "30", "msisdn", "+447700900001",
                "epdg_fqdn", "epdg.epc.mnc030.mcc234.pub.3gppnetwork.org", "pin_required", false).toString();
        }
        @Override public String esimListProfiles(long h) { return "{\"ok\":true}"; }
        @Override public String esimSetProfileState(long h, String i, boolean e) { return "{\"ok\":true}"; }
        @Override public String esimDeleteProfile(long h, String i) { return "{\"ok\":true}"; }
        @Override public String esimSetNickname(long h, String r) { return "{\"ok\":true}"; }
        @Override public String esimListNotifications(long h) { return "{\"ok\":true}"; }
        @Override public String esimReplayNotification(long h, String r) { return "{\"ok\":true}"; }
        @Override public String esimRemoveNotification(long h, long s) { return "{\"ok\":true}"; }
        @Override public String esimDownloadProfile(long h, String r) { return "{\"ok\":true}"; }
        @Override public String vowifiRegister(long h, String cfg) {
            registerCalls.incrementAndGet();
            long aid = 1L;
            try { aid = new JSONObject(cfg).optLong("attempt_id", 1L); } catch (Exception ignored) {}
            return Json.obj("ok", true, "attempt_id", aid, "status",
                Json.obj("state", "running", "code", "ready", "tunnel_ready", true,
                    "ims_registered", true, "voice_available", true, "messaging_available", true,
                    "local_ip", "2001:db8::99")).toString();
        }
        @Override public String vowifiUnregister(long h) { return "{\"ok\":true}"; }
        @Override public String vowifiStatus(long h) { return "{\"state\":\"running\",\"code\":\"ready\"}"; }
        @Override public String vowifiResolveCarrierCompat(String c) { return "{\"ok\":true}"; }
        @Override public String proxyTest(long h, String r) { return "{\"ok\":true,\"udp_ready\":true}"; }
        @Override public String vowifiDial(long h, String c, String cal) { return Json.obj("ok", true, "call_id", c).toString(); }
        @Override public String vowifiAnswer(long h, String c) { return "{\"ok\":true}"; }
        @Override public String vowifiReject(long h, String c) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long h, String c) { return "{\"ok\":true}"; }
        @Override public String vowifiSendDtmf(long h, String c, String s, int d) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long h, String m, String r, String b) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long h, int sr, byte[] p, int l) { return l; }
    }

    private static UsbReaderArbiter newLocalArbiter() {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new UsbReaderArbiter.CardTransport() {
            @Override public byte[] transmit(byte[] cmd) { return new byte[]{(byte) 0x90, 0x00}; }
            @Override public void select(String app) {}
            @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
            @Override public long getInsertionGeneration() { return 1L; }
            @Override public boolean isClosed() { return false; }
            @Override public void status() {}
            @Override public void close() {}
        }, null, null);
        arbiter.onAttached(READER, "Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        return arbiter;
    }

    @Test
    public void backoffMaxReachesTenMinutesToReduceScreenOffCpuKills() {
        long maxBackoff = LocalVowifiController.BACKOFF_STEPS_MS[LocalVowifiController.BACKOFF_STEPS_MS.length - 1];
        assertTrue("Expected max backoff >= 600000ms (10 min), got " + maxBackoff, maxBackoff >= 600_000L);
    }

    @Test
    public void legacyPendingPolicyFromProcessKillSelfHealsAfterCooldownWithoutPermanentDisable() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-plan-a1-selfheal").toFile();
        File sessionFile = new File(tmpDir, "local-vowifi-session-v1.json");
        try {
            JSONObject crashedDuringProxyOutage = new JSONObject();
            crashedDuringProxyOutage.put("desired_registered", true);
            crashedDuringProxyOutage.put("reader_key", READER);
            crashedDuringProxyOutage.put("desired_card_id", CARD_UK);
            crashedDuringProxyOutage.put("manual_stop_reader_key", "");
            crashedDuringProxyOutage.put("manual_stop_iccid", "");
            crashedDuringProxyOutage.put("pending_policy_cards", new JSONArray()
                .put(LocalVowifiController.cardPolicyKey(CARD_UK, READER)));
            crashedDuringProxyOutage.put("committed_guard_txs", new JSONArray());
            crashedDuringProxyOutage.put("carrier_holdoffs", new JSONObject());
            crashedDuringProxyOutage.put("permanent_failures", new JSONObject());
            Files.write(sessionFile.toPath(), crashedDuringProxyOutage.toString().getBytes(StandardCharsets.UTF_8));

            FakeScheduler scheduler = new FakeScheduler();
            StubBridge bridge = new StubBridge();
            UsbReaderArbiter arbiter = newLocalArbiter();

            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(),
                LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            assertTrue("Process kill during proxy outage must NOT permanently wipe desiredRegistered",
                ctrl.isDesiredRegistered());
            assertFalse("Clean session.json interrupted-attempt must NOT permanently require manual Reconcile",
                ctrl.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void hostedReconcile404FallsBackToEndedCallHistoryAndRetires() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        ExecutorService io = Executors.newSingleThreadExecutor();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.start();
            String origin = server.url("/").toString();
            String pin = Json.sha(cert.certificate().getEncoded());
            GatewayApi api = new GatewayApi(new Endpoint(origin, pin), "tok", "csrf");
            try {
                AgentService svc = new AgentService();
                CountDownLatch clearedLatch = new CountDownLatch(1);
                svc.setMainDispatcherForTest(r -> { r.run(); return true; });
                JSONObject line = Json.obj(
                    "id", "hosted-8986010000000000002",
                    "card_id", "8986010000000000002",
                    "enabled", true,
                    "name", "mi uni",
                    "execution_mode", "agent_hosted",
                    "management", "host_only",
                    "provider_kind", "phonelink_internal_sim"
                );
                CallPlan plan = new CallPlan(line, "vowifi", "10010", null);
                RemoteCall call = new RemoteCall(svc, api, plan, io);
                svc.call = call;
                call.admissionId = "adm-ended-123";
                call.ownerLeaseId = "lease-123";
                call.session = "ms-123";
                call.submitted = true;
                call.phase = "ACTIVE";
                Field startingF = RemoteCall.class.getDeclaredField("starting");
                startingF.setAccessible(true);
                startingF.setBoolean(call, false);
                Field acceptedF = RemoteCall.class.getDeclaredField("admissionAccepted");
                acceptedF.setAccessible(true);
                acceptedF.setBoolean(call, true);

                // 1. GET /v1/calls/admissions/adm-ended-123 -> 404 (Core already cleaned up completed admission)
                server.enqueue(new MockResponse().setResponseCode(404).setBody("{\"code\":\"call_admission_not_found\"}"));
                // 2. Fallback GET /v1/calls?... -> contains durable ended record for plan.id!
                server.enqueue(new MockResponse().setResponseCode(200).setBody(Json.obj(
                    "calls", new JSONArray().put(Json.obj(
                        "call_id", plan.id,
                        "line_id", plan.line,
                        "transport", "vowifi",
                        "status", "ended",
                        "ended_at", "2026-12-31T17:07:58.011Z"
                    ))
                ).toString()));

                svc.addListener(() -> { if (svc.call == null) clearedLatch.countDown(); });
                call.reconcile();
                boolean cleared = clearedLatch.await(3, TimeUnit.SECONDS);
                assertTrue("Hosted call 404 with ended /v1/calls history must retire & clear banner, got state=" + call.state.resource,
                    cleared && "TERMINAL".equals(call.phase) && svc.call == null);

                // Also verify safe manual dismiss escape hatch when 404 AND /v1/calls has no record at all:
                RemoteCall orphan = new RemoteCall(svc, api, new CallPlan(line, "vowifi", "10010", null), io);
                svc.call = orphan;
                orphan.admissionId = "adm-missing-999";
                orphan.ownerLeaseId = "lease-999";
                orphan.session = "ms-999";
                orphan.submitted = true;
                orphan.phase = "ACTIVE";
                startingF.setBoolean(orphan, false);
                acceptedF.setBoolean(orphan, false);
                server.enqueue(new MockResponse().setResponseCode(404).setBody("{\"code\":\"call_admission_not_found\"}"));
                server.enqueue(new MockResponse().setResponseCode(200).setBody("{\"calls\":[]}"));
                CountDownLatch unavailLatch = new CountDownLatch(1);
                svc.addListener(() -> {
                    if (orphan.canDismissUnavailable()) unavailLatch.countDown();
                });
                orphan.reconcile();
                assertTrue("404 without history must become dismissable instead of trapping user",
                    unavailLatch.await(3, TimeUnit.SECONDS));
                orphan.dismissUnavailable();
                assertNull("dismissUnavailable must cleanly clear service.call", svc.call);
            } finally {
                api.close();
            }
        } finally {
            io.shutdownNow();
        }
    }

    @Test
    public void proxyPreProbeFailsFastWithoutNativeCallAndNudgeWakesBackoff() throws Exception {
        FakeScheduler scheduler = new FakeScheduler();
        StubBridge bridge = new StubBridge();
        UsbReaderArbiter arbiter = newLocalArbiter();
        LocalProxyPoolStore pool = LocalProxyPoolStore.inMemory();
        LocalProxyPoolStore.ProxyProfile socks = new LocalProxyPoolStore.ProxyProfile(
            "uk-socks", "UK-GB", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.10", 1080, "", "", "");
        pool.upsertProfile(socks);
        pool.saveLocalBinding(CARD_UK, LocalProxyPoolStore.PRESET_DEFAULT_IMEI, socks.id);

        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), pool, scheduler, null);
        // Proxy unreachable -> fails fast before calling bridge.vowifiRegister()!
        ctrl.setProxyReachabilityProbeForTest((host, port, timeoutMs) -> "Proxy " + host + ":" + port + " refused");
        try {
            ctrl.register(READER, null);
            fail("Expected proxy_unreachable failure");
        } catch (Exception expected) {
            assertTrue(expected.getMessage().contains("198.51.100.10:1080"));
        }
        assertEquals("Proxy pre-probe must avoid spinning up native VoWiFi/sing-box", 0, bridge.registerCalls.get());
        assertEquals("proxy_unreachable", ctrl.state().statusCode);
        assertTrue("Auto-retry must stay armed after proxy_unreachable", ctrl.isDesiredRegistered() && ctrl.isReconnectPending());

        // Proxy recovers -> screen-on/Doze wake nudge immediately triggers reconnect!
        ctrl.setProxyReachabilityProbeForTest((host, port, timeoutMs) -> "");
        assertTrue("nudgeReconnectIfDue must wake backed-off FAILED session", ctrl.nudgeReconnectIfDue());
        scheduler.advanceAndRunAll(1_000L);
        assertEquals(1, bridge.registerCalls.get());
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
    }
}
