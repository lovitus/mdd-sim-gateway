package com.lovitus.mddagent;

import android.app.Notification;

import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.storage.EncryptedJsonStore;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.lang.reflect.Field;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Iterator;
import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

/**
 * Behavioral regression and table-driven tests for Android Local VoWiFi
 * exponential-backoff automatic reconnect, mid-session tunnel/DPD/P-CSCF fault
 * recovery, fail-closed non-retryable guards, and Offline Local Mode foreground
 * service continuity.
 */
public class LocalVowifiReconnectTest {
    private static final String READER = "072f:90cc:TEST_UK";
    private static final String CARD_UK = "8944100000000009991";

    private static final class StubTransport implements UsbReaderArbiter.CardTransport {
        @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
        @Override public long getInsertionGeneration() { return 1L; }
        @Override public boolean isClosed() { return false; }
        @Override public void status() {}
        @Override public void close() {}
    }

    private static final class DeterministicScheduler implements LocalVowifiController.ReconnectScheduler {
        private static final class TaskEntry {
            final long dueAtMs;
            final Runnable task;
            boolean cancelled;

            TaskEntry(long dueAtMs, Runnable task) {
                this.dueAtMs = dueAtMs;
                this.task = task;
            }
        }

        private long nowMs = 1_000_000L;
        private final List<TaskEntry> queue = new ArrayList<>();
        private final List<Long> recordedDelays = new ArrayList<>();

        @Override
        public long nowMs() {
            return nowMs;
        }

        @Override
        public Cancellable schedule(long delayMs, Runnable task) {
            long clamped = Math.max(0L, delayMs);
            recordedDelays.add(clamped);
            TaskEntry entry = new TaskEntry(nowMs + clamped, task);
            queue.add(entry);
            return () -> entry.cancelled = true;
        }

        List<Long> drainRecordedDelays() {
            List<Long> out = new ArrayList<>(recordedDelays);
            recordedDelays.clear();
            return out;
        }

        int pendingCount() {
            int n = 0;
            for (TaskEntry e : queue) {
                if (!e.cancelled) n++;
            }
            return n;
        }

        void advanceBy(long deltaMs) {
            long target = nowMs + Math.max(0L, deltaMs);
            while (true) {
                TaskEntry next = null;
                for (TaskEntry e : queue) {
                    if (e.cancelled || e.dueAtMs > target) continue;
                    if (next == null || e.dueAtMs < next.dueAtMs) {
                        next = e;
                    }
                }
                if (next == null) break;
                nowMs = next.dueAtMs;
                queue.remove(next);
                next.task.run();
            }
            nowMs = target;
            for (Iterator<TaskEntry> it = queue.iterator(); it.hasNext(); ) {
                if (it.next().cancelled) it.remove();
            }
        }
    }

    private static final class ProgrammableBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicInteger registerCalls = new AtomicInteger();
        final AtomicInteger unregisterCalls = new AtomicInteger();
        final AtomicBoolean pinRequired = new AtomicBoolean(false);
        final AtomicReference<JSONObject> nextRegisterResponse = new AtomicReference<>(registeredResponse("2001:db8::2"));
        final AtomicReference<JSONObject> nextStatusResponse = new AtomicReference<>(registeredStatus("2001:db8::2"));
        volatile MddCoreBridge.EventCallbacks events;

        static JSONObject registeredStatus(String ip) {
            return Json.obj(
                "state", "running",
                "code", "ready",
                "tunnel_ready", true,
                "ims_registered", true,
                "voice_available", true,
                "messaging_available", true,
                "local_ip", ip,
                "epdg_address", "epdg.epc.mnc033.mcc234.pub.3gppnetwork.org",
                "health", Json.obj("dpd_enabled", true, "dpd_dead", false, "ims_registered", true, "ims_recovering", false)
            );
        }

        static JSONObject registeredResponse(String ip) {
            return Json.obj("ok", true, "status", registeredStatus(ip));
        }

        static JSONObject failedResponse(String layer, String code, String error, String retryAfterIso) {
            JSONObject health = Json.obj("dpd_dead", false, "ims_registered", false);
            if (retryAfterIso != null && !retryAfterIso.isEmpty()) {
                try {
                    health.put("ims_retry_after_until", retryAfterIso);
                } catch (Exception ignored) {
                }
            }
            return Json.obj(
                "ok", false,
                "error", error,
                "status", Json.obj(
                    "state", "failed",
                    "code", code,
                    "failed_layer", layer,
                    "failure_detail", error,
                    "tunnel_ready", false,
                    "ims_registered", false,
                    "health", health
                )
            );
        }

        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            this.events = events;
            return 91L;
        }

        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public void destroyRuntime(long handle) {}

        @Override
        public String simReadIdentity(long handle) {
            return Json.obj(
                "ok", true,
                "iccid", CARD_UK,
                "imsi", "234330000000001",
                "mcc", "234",
                "mnc", "33",
                "msisdn", "+447700900123",
                "epdg_fqdn", "epdg.epc.mnc033.mcc234.pub.3gppnetwork.org",
                "ef_spn", "EE",
                "pin_required", pinRequired.get()
            ).toString();
        }

        @Override public String esimListProfiles(long handle) { return "{\"ok\":true}"; }
        @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }
        @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
        @Override public String esimSetNickname(long handle, String reqJson) { return "{\"ok\":true}"; }
        @Override public String esimListNotifications(long handle) { return "{\"ok\":true}"; }
        @Override public String esimReplayNotification(long handle, String reqJson) { return "{\"ok\":true}"; }
        @Override public String esimRemoveNotification(long handle, long seqNumber) { return "{\"ok\":true}"; }
        @Override public String esimDownloadProfile(long handle, String reqJson) { return "{\"ok\":true}"; }

        @Override
        public String vowifiRegister(long handle, String configJson) {
            registerCalls.incrementAndGet();
            return nextRegisterResponse.get().toString();
        }

        @Override
        public String vowifiUnregister(long handle) {
            unregisterCalls.incrementAndGet();
            return "{\"ok\":true}";
        }

        @Override
        public String vowifiStatus(long handle) {
            return nextStatusResponse.get().toString();
        }

        @Override public String vowifiResolveCarrierCompat(String configJson) { return "{\"ok\":true}"; }
        @Override public String proxyTest(long handle, String reqJson) { return "{\"ok\":true,\"udp_ready\":true}"; }
        @Override public String vowifiDial(long handle, String callId, String callee) { return Json.obj("ok", true, "call_id", callId).toString(); }
        @Override public String vowifiAnswer(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
    }

    private static UsbReaderArbiter newLocalArbiter() {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new StubTransport(), null, null);
        arbiter.onAttached(READER, "EMV Smartcard Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        return arbiter;
    }

    @Test
    public void manualFailureArmsExponentialBackoffAndRecoversAutomatically() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        // Simulate transient manual registration failure (e.g. final IKE_AUTH / initial IMS REGISTER: EOF).
        bridge.nextRegisterResponse.set(ProgrammableBridge.failedResponse(
            "tunnel", "swu_open_failed", "final IKE_AUTH exchange: IKE exchange remained unanswered", ""));

        assertThrows(IOException.class, () -> ctrl.register(READER, null));
        assertEquals(1, bridge.registerCalls.get());
        LocalVowifiController.State s1 = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, s1.registrationState);
        assertTrue("desiredRegistered must stay true for retryable failures", s1.desiredRegistered);
        assertTrue("reconnecting must be true while waiting in backoff", s1.reconnecting);
        assertEquals(1, s1.reconnectAttempt);
        assertEquals(scheduler.nowMs() + 2_000L, s1.nextRetryAtMs);

        // Verify exponential backoff progression: 2s -> 4s -> 8s -> 16s -> 32s -> 60s -> 120s -> 120s cap.
        long[] expectedSteps = {4_000L, 8_000L, 16_000L, 32_000L, 60_000L, 120_000L, 120_000L};
        long prevWait = 2_000L;
        for (int i = 0; i < expectedSteps.length; i++) {
            scheduler.drainRecordedDelays();
            scheduler.advanceBy(prevWait);
            assertEquals(i + 2, bridge.registerCalls.get());
            LocalVowifiController.State st = ctrl.state();
            assertEquals(i + 2, st.reconnectAttempt);
            assertEquals(scheduler.nowMs() + expectedSteps[i], st.nextRetryAtMs);
            prevWait = expectedSteps[i];
        }

        // Network change while backed off to 120s must reset backoff and retry after 1s debounce!
        bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::99"));
        ctrl.onNetworkChanged();
        assertEquals(scheduler.nowMs() + LocalVowifiController.NETWORK_CHANGE_DEBOUNCE_MS, ctrl.state().nextRetryAtMs);

        int callsBeforeWake = bridge.registerCalls.get();
        scheduler.advanceBy(LocalVowifiController.NETWORK_CHANGE_DEBOUNCE_MS);
        assertEquals(callsBeforeWake + 1, bridge.registerCalls.get());
        LocalVowifiController.State recovered = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, recovered.registrationState);
        assertTrue(recovered.imsRegistered);
        assertFalse(recovered.reconnecting);
        assertEquals("2001:db8::99", recovered.localIp);
    }

    @Test
    public void midSessionTunnelFaultAndHealthDegradationTriggerAutoReconnectAndStableWindowReset() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        ctrl.register(READER, null);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        assertEquals(1, bridge.registerCalls.get());

        // 1. Mid-session native EventError (ePDG DELETE / DPD dead) must immediately mark FAILED and retry in 2s.
        bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::10"));
        bridge.events.onEvent("{\"kind\":\"error\",\"code\":\"peer_delete\",\"detail\":\"ePDG deleted IKE SA\"}");
        LocalVowifiController.State faulted = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, faulted.registrationState);
        assertFalse(faulted.imsRegistered);
        assertTrue(faulted.reconnecting);
        assertEquals(1, faulted.reconnectAttempt);
        assertEquals(scheduler.nowMs() + 2_000L, faulted.nextRetryAtMs);

        // Quick flap (<60s stable window): recover at +2s, then fault again at +10s -> escalates to attempt #2 (4s)!
        scheduler.advanceBy(2_000L);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        scheduler.advanceBy(10_000L);
        bridge.events.onEvent("{\"kind\":\"registration_state\",\"state\":\"failed\",\"code\":\"tunnel_fault\",\"detail\":\"UDP socket lost\"}");
        assertEquals(2, ctrl.state().reconnectAttempt);
        assertEquals(scheduler.nowMs() + 4_000L, ctrl.state().nextRetryAtMs);

        // Recover at +4s and hold healthy >= 60s (STABLE_WINDOW_MS) across periodic health polls -> resets backoff to #1 (2s)!
        scheduler.advanceBy(4_000L);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        scheduler.advanceBy(LocalVowifiController.STABLE_WINDOW_MS + 5_000L);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);

        // 2. Periodic health poll observing DPDDead transitions out of REGISTERED and schedules fresh 2s retry!
        // Note: after +65s advance above (from t=+16s to t=+81s), the 25s health polls fired at +41s and +66s,
        // so the next scheduled 25s health poll is due at +91s (10s from current nowMs)!
        bridge.nextStatusResponse.set(Json.obj(
            "state", "running",
            "code", "ready",
            "tunnel_ready", true,
            "ims_registered", true,
            "health", Json.obj("dpd_enabled", true, "dpd_dead", true, "ims_registered", true)
        ));
        bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::77"));
        scheduler.advanceBy(10_000L);
        assertEquals(LocalVowifiController.RegistrationState.FAILED, ctrl.state().registrationState);
        assertEquals(1, ctrl.state().reconnectAttempt);
        bridge.nextStatusResponse.set(ProgrammableBridge.registeredStatus("2001:db8::77"));
        scheduler.advanceBy(2_000L);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        assertEquals("2001:db8::77", ctrl.state().localIp);
    }

    @Test
    public void nonRetryableGuardsCarrierHoldoffEuiccBarrierAndUnregisterCancel() throws Exception {
        // Case A: Missing bound proxy (proxy_binding_invalid) fails closed with ZERO retries.
        EncryptedJsonStore.InMemoryBackend mem = new EncryptedJsonStore.InMemoryBackend();
        EncryptedJsonStore rawStore = new EncryptedJsonStore(mem, "test-pool");
        LocalProxyPoolStore pool = new LocalProxyPoolStore(rawStore);
        LocalProxyPoolStore.ProxyProfile prof = new LocalProxyPoolStore.ProxyProfile(
            "uk-ss", "UK Exit", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.1", 1080, "", "", "");
        pool.upsertProfile(prof);
        pool.saveLocalBinding(CARD_UK, "", "uk-ss");
        // Corrupt/remove profile while keeping binding so resolveForCard throws fail-closed.
        rawStore.update(root -> {
            root.put("profiles", new JSONArray());
            return true;
        });

        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), pool, scheduler);

        assertThrows(IOException.class, () -> ctrl.register(READER, null));
        assertFalse("proxy_binding_invalid must not arm auto-reconnect", ctrl.state().desiredRegistered);
        assertFalse(ctrl.state().reconnecting);
        assertEquals(0, ctrl.state().nextRetryAtMs);
        scheduler.advanceBy(120_000L);
        assertEquals(0, bridge.registerCalls.get());

        // Case B: SIM PIN required fails closed with ZERO retries.
        ProgrammableBridge pinBridge = new ProgrammableBridge();
        pinBridge.pinRequired.set(true);
        DeterministicScheduler pinSched = new DeterministicScheduler();
        LocalVowifiController pinCtrl = new LocalVowifiController(
            null, arbiter, pinBridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), pinSched);
        assertThrows(IOException.class, () -> pinCtrl.register(READER, null));
        assertFalse("pin_required must not arm auto-reconnect", pinCtrl.state().desiredRegistered);
        pinSched.advanceBy(120_000L);
        assertEquals(0, pinBridge.registerCalls.get());

        // Case C: Carrier Retry-After holdoff > 2s is honored, EUICC_WRITE barrier defers without APDU collision,
        // and explicit unregister() cancels pending backoff immediately.
        ProgrammableBridge holdBridge = new ProgrammableBridge();
        DeterministicScheduler holdSched = new DeterministicScheduler();
        LocalVowifiController holdCtrl = new LocalVowifiController(
            null, arbiter, holdBridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), holdSched);

        String holdUntil = Instant.ofEpochMilli(holdSched.nowMs() + 45_000L).toString();
        holdBridge.nextRegisterResponse.set(ProgrammableBridge.failedResponse(
            "ims", "ims_register_failed", "503 Service Unavailable", holdUntil));
        assertThrows(IOException.class, () -> holdCtrl.register(READER, null));
        assertEquals("Carrier 45s Retry-After holdoff must override 2s step",
            holdSched.nowMs() + 45_000L, holdCtrl.state().nextRetryAtMs);

        // Acquire EUICC_WRITE barrier before 45s timer fires -> retry defers without calling vowifiRegister!
        int callsBeforeBarrier = holdBridge.registerCalls.get();
        try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(
                READER, "esim-download", 1_000L)) {
            holdSched.advanceBy(45_000L);
            assertEquals("Reconnect must defer while EUICC_WRITE barrier is active",
                callsBeforeBarrier, holdBridge.registerCalls.get());
            assertTrue(holdCtrl.state().reconnecting);
        }

        // Explicit unregister() cancels remaining timers and stops reconnecting immediately.
        holdCtrl.unregister();
        assertEquals(LocalVowifiController.RegistrationState.STOPPED, holdCtrl.state().registrationState);
        assertFalse(holdCtrl.state().desiredRegistered);
        assertFalse(holdCtrl.state().reconnecting);
        int callsAfterStop = holdBridge.registerCalls.get();
        holdSched.advanceBy(300_000L);
        assertEquals(callsAfterStop, holdBridge.registerCalls.get());
    }

    @Test
    public void agentServiceKeepsForegroundInOfflineLocalModeWhileLocalVowifiDesired() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        AgentService svc = new AgentService();
        Field availField = AgentService.class.getDeclaredField("available");
        availField.setAccessible(true);
        availField.set(svc, false); // Offline Local Mode (not signed in / availability off)

        AtomicInteger fgStarts = new AtomicInteger();
        svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
            @Override public boolean hasRecordAudioPermission() { return true; }
            @Override public boolean hasPostNotificationsPermission() { return true; }
            @Override public Notification buildAvailabilityNotification() { return null; }
            @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                fgStarts.incrementAndGet();
            }
            @Override public void notifyAvailability(int id, Notification note) {}
        });
        svc.setTestServices(UsbPreferences.inMemory(), arbiter, null, ctrl);

        // 1. Register Local VoWiFi in Offline Mode -> AgentService promotes to foreground!
        ctrl.register(READER, null);
        svc.handleLocalVowifiState(ctrl.state());
        assertTrue("AgentService must stay foreground in Offline Local Mode while Local VoWiFi is registered",
            svc.isForeground());
        assertTrue(fgStarts.get() >= 1);

        // 2. Mid-session disconnect while reconnecting -> AgentService remains foreground so retry timer survives!
        bridge.events.onEvent("{\"kind\":\"error\",\"code\":\"tunnel_fault\",\"detail\":\"roam\"}");
        svc.handleLocalVowifiState(ctrl.state());
        assertTrue("AgentService must remain foreground during Local VoWiFi auto-reconnect",
            svc.isForeground());

        // 3. Explicit Unregister -> AgentService drops foreground cleanly in Offline Mode!
        ctrl.unregister();
        svc.handleLocalVowifiState(ctrl.state());
        assertFalse("AgentService must drop foreground after explicit Local VoWiFi unregister in Offline Mode",
            svc.isForeground());
    }
}
