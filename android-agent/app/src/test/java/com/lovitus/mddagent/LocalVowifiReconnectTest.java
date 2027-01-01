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

import java.io.File;
import java.io.IOException;
import java.lang.reflect.Field;
import java.nio.file.Files;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Iterator;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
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
    private static final String READER_B = "072f:90cc:TEST_FR";
    private static final String CARD_UK = "8944100000000009991";
    private static final String CARD_FR = "8933100000000008882";

    private static final class StubTransport implements UsbReaderArbiter.CardTransport {
        final AtomicLong insertionGen = new AtomicLong(1L);
        final AtomicBoolean closed = new AtomicBoolean(false);
        final AtomicInteger closeCalls = new AtomicInteger(0);
        @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
        @Override public long getInsertionGeneration() { return insertionGen.get(); }
        @Override public boolean isClosed() { return closed.get(); }
        @Override public void status() {}
        @Override public void close() { closed.set(true); closeCalls.incrementAndGet(); }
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
        final AtomicInteger sendSmsCalls = new AtomicInteger();
        final AtomicBoolean pinRequired = new AtomicBoolean(false);
        final AtomicReference<String> nextSimIccid = new AtomicReference<>(CARD_UK);
        final AtomicReference<JSONObject> nextRegisterResponse = new AtomicReference<>(registeredResponse("2001:db8::2"));
        final AtomicReference<String> nextRawRegisterResponse = new AtomicReference<>(null);
        final AtomicReference<String> emitBeforeRegisterReply = new AtomicReference<>("");
        final AtomicReference<String> lastRegisterConfigJson = new AtomicReference<>("");
        final AtomicLong lastRegisterHandle = new AtomicLong(0L);
        final AtomicReference<JSONObject> nextStatusResponse = new AtomicReference<>(registeredStatus("2001:db8::2"));
        final AtomicReference<JSONObject> nextHangupResponse = new AtomicReference<>(Json.obj("ok", true));
        final AtomicReference<JSONObject> nextSmsResponse = new AtomicReference<>(Json.obj("ok", true));
        final AtomicReference<String> nextImpi = new AtomicReference<>("");
        final AtomicReference<String> nextImpu = new AtomicReference<>("");
        final AtomicReference<String> nextImsDomain = new AtomicReference<>("");
        final AtomicLong nextHandle = new AtomicLong(90L);
        final List<Long> destroyedHandles = java.util.Collections.synchronizedList(new ArrayList<>());
        final AtomicReference<Runnable> onInitRuntimeHook = new AtomicReference<>(null);
        final AtomicReference<Runnable> onRegisterHook = new AtomicReference<>(null);
        final AtomicReference<Runnable> onSendSmsHook = new AtomicReference<>(null);
        final java.util.concurrent.ConcurrentHashMap<Long, MddCoreBridge.ApduCallbacks> apduByHandle =
            new java.util.concurrent.ConcurrentHashMap<>();
        final AtomicBoolean exerciseApduOnSimRead = new AtomicBoolean(false);
        final AtomicBoolean exerciseApduOnRegister = new AtomicBoolean(false);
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
            long handle = nextHandle.incrementAndGet();
            if (apdu != null) {
                apduByHandle.put(handle, apdu);
            }
            if (events != null) {
                this.events = events;
                Runnable hook = onInitRuntimeHook.getAndSet(null);
                if (hook != null) hook.run();
            }
            return handle;
        }

        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public void destroyRuntime(long handle) {
            apduByHandle.remove(handle);
            destroyedHandles.add(handle);
        }

        @Override
        public String simReadIdentity(long handle) {
            if (exerciseApduOnSimRead.get()) {
                MddCoreBridge.ApduCallbacks cb = apduByHandle.get(handle);
                if (cb != null) {
                    try {
                        cb.transmit(new byte[]{0x00, (byte) 0xA4, 0x00, 0x04, 0x02, 0x3F, 0x00});
                    } catch (Exception ex) {
                        return Json.obj("ok", false, "error", ex.getMessage() == null ? "APDU failed" : ex.getMessage()).toString();
                    }
                }
            }
            JSONObject out = Json.obj(
                "ok", true,
                "iccid", nextSimIccid.get(),
                "imsi", "234330000000001",
                "mcc", "234",
                "mnc", "33",
                "msisdn", "+447700900123",
                "epdg_fqdn", "epdg.epc.mnc033.mcc234.pub.3gppnetwork.org",
                "ef_spn", "EE",
                "pin_required", pinRequired.get()
            );
            try {
                if (!nextImpi.get().isEmpty()) out.put("impi", nextImpi.get());
                if (!nextImpu.get().isEmpty()) out.put("impu", new JSONArray().put(nextImpu.get()));
                if (!nextImsDomain.get().isEmpty()) out.put("ims_domain", nextImsDomain.get());
            } catch (Exception ignored) {
            }
            return out.toString();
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
            lastRegisterHandle.set(handle);
            lastRegisterConfigJson.set(configJson);
            Runnable regHook = onRegisterHook.getAndSet(null);
            if (regHook != null) regHook.run();
            if (exerciseApduOnRegister.get()) {
                MddCoreBridge.ApduCallbacks cb = apduByHandle.get(handle);
                if (cb != null) {
                    try {
                        cb.transmit(new byte[]{0x00, (byte) 0x88, 0x00, (byte) 0x81, 0x00});
                    } catch (Exception ex) {
                        long aid = 0L;
                        try {
                            aid = new JSONObject(configJson).optLong("attempt_id", 0L);
                        } catch (Exception ignored) {
                        }
                        String msg = "establish upstream SWu tunnel: EAP-AKA exchange: "
                            + (ex.getMessage() == null ? "USB I/O failed" : ex.getMessage());
                        JSONObject fail = failedResponse("tunnel", "swu_open_failed", msg, "");
                        if (aid > 0L) {
                            try {
                                fail.put("attempt_id", aid);
                            } catch (Exception ignored) {
                            }
                        }
                        return fail.toString();
                    }
                }
            }
            String preEv = emitBeforeRegisterReply.get();
            if (preEv != null && !preEv.isEmpty() && events != null) {
                events.onEvent(preEv);
            }
            String rawOverride = nextRawRegisterResponse.getAndSet(null);
            if (rawOverride != null) {
                return rawOverride;
            }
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
        @Override public String vowifiHangup(long handle, String callId) { return nextHangupResponse.get().toString(); }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override
        public String vowifiSendSms(long handle, String messageId, String recipient, String body) {
            sendSmsCalls.incrementAndGet();
            Runnable hook = onSendSmsHook.getAndSet(null);
            if (hook != null) hook.run();
            return nextSmsResponse.get().toString();
        }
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

        // Verify exponential backoff progression: 2s -> 4s -> 8s -> 16s -> 32s -> 60s -> 120s -> 300s -> 600s -> 600s cap.
        long[] expectedSteps = {4_000L, 8_000L, 16_000L, 32_000L, 60_000L, 120_000L, 300_000L, 600_000L, 600_000L};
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

    @Test
    public void multiReaderObserveSimIdentityDoesNotTearDownActiveSession() throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new StubTransport(), null, null);
        arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        arbiter.onAttached(READER_B, "Reader B", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        ctrl.register(READER, null);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        assertEquals(CARD_UK, ctrl.state().simIdentity.iccid);

        // Observe Reader B with a completely different SIM card while Reader A is registered.
        bridge.nextSimIccid.set(CARD_FR);
        LocalVowifiController.SimIdentity simB = ctrl.observeSimIdentity(READER_B);
        assertEquals(CARD_FR, simB.iccid);
        assertEquals(CARD_FR, ctrl.simForReader(READER_B).iccid);

        // Reader A's active VoWiFi session & SIM identity MUST remain completely undisturbed!
        assertEquals(0, bridge.unregisterCalls.get());
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        assertEquals(READER, ctrl.state().readerKey);
        assertEquals(CARD_UK, ctrl.state().simIdentity.iccid);
    }

    @Test
    public void concurrentSwitchModeAndApplyNeverDeadlocksAndRespectsQueuedEuiccBarrier() throws Exception {
        AtomicReference<LocalVowifiController> ctrlRef = new AtomicReference<>();
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (k, r) -> new StubTransport(),
            new UsbReaderArbiter.RemoteOwnerHooks() {
                @Override public void onRemoteReaderAvailable(String k, UsbReaderArbiter.CardTransport t) {}
                @Override public void onWithdrawRemoteReader(String k) {}
                @Override public boolean isRemoteBusy(String k) { return false; }
            },
            new UsbReaderArbiter.LocalOwnerHooks() {
                @Override public void onLocalReaderAvailable(String k) {}
                @Override public void onTeardownLocalReader(String k, boolean forceEndCall) {}
                @Override public boolean isLocalCallActive(String k) {
                    LocalVowifiController c = ctrlRef.get();
                    return c != null && c.isCallActiveForReader(k);
                }
            }
        );
        arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);
        ctrlRef.set(ctrl);

        ctrl.register(READER, null);
        ctrl.dial("+447700900456");
        assertTrue(ctrl.isCallActiveForReader(READER));

        // Active call must defer applyConfigAndReconnect and reject switchMode without deadlocking
        ExecutorService pool = Executors.newFixedThreadPool(3);
        CountDownLatch done = new CountDownLatch(3);
        AtomicReference<Throwable> unexpected = new AtomicReference<>();
        try {
            pool.execute(() -> {
                try {
                    for (int i = 0; i < 20; i++) {
                        assertEquals(LocalVowifiController.ApplyResult.DEFERRED_BUSY,
                            ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
                    }
                } catch (Throwable t) {
                    unexpected.compareAndSet(null, t);
                } finally {
                    done.countDown();
                }
            });
            pool.execute(() -> {
                try {
                    for (int i = 0; i < 20; i++) {
                        try {
                            arbiter.switchMode(READER, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false);
                            unexpected.compareAndSet(null, new AssertionError("Expected BusyException while local call active"));
                        } catch (UsbReaderArbiter.BusyException expected) {
                            assertEquals("local_call_active", expected.reasonCode);
                        }
                    }
                } catch (Throwable t) {
                    unexpected.compareAndSet(null, t);
                } finally {
                    done.countDown();
                }
            });
            pool.execute(() -> {
                try {
                    for (int i = 0; i < 20; i++) {
                        ctrl.onNetworkChanged();
                    }
                } catch (Throwable t) {
                    unexpected.compareAndSet(null, t);
                } finally {
                    done.countDown();
                }
            });
            assertTrue("Concurrent arbiter/controller calls must finish without deadlock", done.await(5, TimeUnit.SECONDS));
            assertNull(unexpected.get());
        } finally {
            pool.shutdownNow();
        }

        // End call cleanly, then hold active EUICC_WRITE barrier -> applyConfigAndReconnect must defer
        ctrl.hangup();
        try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(READER, "esim-op", 5000L)) {
            assertEquals(LocalVowifiController.ApplyResult.DEFERRED_BUSY,
                ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
        }
        assertEquals(LocalVowifiController.ApplyResult.APPLIED,
            ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
    }

    @Test
    public void cardSwapDuringCallBlocksStaleDialSmsAndPreservesEndingUnknownHangup() throws Exception {
        StubTransport transport = new StubTransport();
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> transport, null, null);
        arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        ctrl.register(READER, null);
        LocalVowifiController.ActiveCall call = ctrl.dialForCard(READER, CARD_UK, "+447700900456");
        assertNotNull(call);

        // Simulate physical SIM swap while call is active
        transport.insertionGen.set(2L);
        bridge.nextSimIccid.set(CARD_FR);
        ctrl.observeSimIdentity(READER);

        LocalVowifiController.State swapped = ctrl.state();
        assertTrue(swapped.staleCardSwapBlocked);
        assertEquals("stale_runtime_blocked", swapped.statusCode);
        assertEquals("call_lease", swapped.failedLayer);
        assertNotNull("Active call must remain hangup-able after SIM swap", swapped.activeCall);
        assertThrows(IllegalStateException.class, () -> ctrl.dialForCard(READER, CARD_UK, "+447700900456"));
        assertThrows(IllegalStateException.class, () -> ctrl.sendSmsForCard(READER, CARD_UK, "+447700900456", "hi"));

        // Hangup returning ending_unknown must keep endingUnknown latched until call_ended confirms!
        bridge.nextHangupResponse.set(Json.obj(
            "ok", false,
            "error", "SIP BYE timed out",
            "status", Json.obj("ending_unknown", true, "uncertain_call_id", call.callId)
        ));
        assertThrows(IOException.class, ctrl::hangup);
        assertTrue(ctrl.state().endingUnknown);
        assertTrue(ctrl.isCallActiveForReader(READER));

        // Confirm termination via call_ended clears endingUnknown
        bridge.events.onEvent(Json.obj("kind", "call_ended", "call_id", call.callId, "code", "ended").toString());
        assertFalse(ctrl.state().endingUnknown);
        assertFalse(ctrl.isCallActiveForReader(READER));
    }

    @Test
    public void initialRetryAfterPreservedAcrossConfigChangesAndPermanentFailurePersistsAcrossRestart() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-session").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            LocalProxyPoolStore pool = LocalProxyPoolStore.inMemory();
            pool.upsertProfile(new LocalProxyPoolStore.ProxyProfile(
                "uk-2", "UK Exit 2", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.2", 1080, "", "", ""));
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), pool, scheduler, sessionFile);

            // Real event-before-reply ordering on transient failure with retry_after_ms=45000 (no health obj)
            bridge.emitBeforeRegisterReply.set(Json.obj(
                "kind", "registration_state", "state", "failed", "code", "ims_503",
                "retry_after_ms", 45_000L, "detail", "503 Service Unavailable"
            ).toString());
            bridge.nextRegisterResponse.set(Json.obj(
                "ok", false,
                "error", "503 Service Unavailable",
                "status", Json.obj(
                    "state", "failed",
                    "code", "ims_503",
                    "failed_layer", "ims_sip",
                    "retry_after_ms", 45_000L
                )
            ));
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            long expectedDeadline = scheduler.nowMs() + 45_000L;
            assertEquals("Event-before-reply must reduce terminal outcome once", 1, ctrl.state().reconnectAttempt);
            assertEquals(expectedDeadline, ctrl.state().nextRetryAtMs);

            // Network change after 5s MUST NOT shrink remaining 40s carrier Retry-After holdoff!
            scheduler.advanceBy(5_000L);
            ctrl.onNetworkChanged();
            assertEquals(expectedDeadline, ctrl.state().nextRetryAtMs);

            // Changing bound proxy during active Retry-After MUST STILL honor the carrier holdoff (DEFERRED_HOLDOFF)!
            pool.saveLocalBinding(CARD_UK, "", "uk-2");
            int callsBefore = bridge.registerCalls.get();
            assertEquals(LocalVowifiController.ApplyResult.DEFERRED_HOLDOFF,
                ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
            assertEquals("Proxy edit must not bypass carrier Retry-After holdoff", callsBefore, bridge.registerCalls.get());

            // Advance past holdoff: switch bridge away from the stale 503 Retry-After fixture first
            // so the deferred retry timer fires cleanly once holdoff expires without arming a second holdoff,
            // then trigger real event-before-reply PERMANENT failure (SIP 403):
            // applyConfigAndReconnect MUST throw instead of returning APPLIED!
            bridge.emitBeforeRegisterReply.set("");
            bridge.nextRegisterResponse.set(Json.obj(
                "ok", false,
                "error", "IKE timeout",
                "status", Json.obj(
                    "state", "failed",
                    "code", "ike_timeout",
                    "failed_layer", "epdg_ike"
                )
            ));
            scheduler.advanceBy(40_000L);
            assertEquals("Deferred holdoff timer must fire once holdoff expires",
                callsBefore + 1, bridge.registerCalls.get());
            bridge.emitBeforeRegisterReply.set(Json.obj(
                "kind", "registration_state", "state", "failed", "code", "ims_403",
                "sip_code", 403, "permanent", true, "detail", "403 Forbidden"
            ).toString());
            bridge.nextRegisterResponse.set(Json.obj(
                "ok", false,
                "error", "403 Forbidden",
                "sip_code", 403,
                "status", Json.obj(
                    "state", "failed",
                    "code", "ims_403",
                    "failed_layer", "ims_sip",
                    "permanent_failure", true
                )
            ));
            assertThrows(IOException.class, () -> ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
            LocalVowifiController.State perm = ctrl.state();
            assertTrue(perm.permanentFailure);
            assertFalse(perm.desiredRegistered);
            assertFalse(perm.reconnecting);
            assertEquals(0L, perm.nextRetryAtMs);
            assertEquals(403, perm.sipStatusCode);
            assertTrue("Session file must be atomically committed on real filesystem", sessionFile.isFile());
            assertFalse("Staged .new file must not remain after atomic rename", new File(sessionFile.getPath() + ".new").exists());

            // Ordinary applyConfigAndReconnect (including Settings save with autoRegisterOnLocal=true)
            // MUST NOT clear the permanent carrier rejection latch!
            int callsBeforeApplyPerm = bridge.registerCalls.get();
            assertEquals(LocalVowifiController.ApplyResult.PERMANENT_BLOCKED,
                ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
            assertEquals(LocalVowifiController.ApplyResult.PERMANENT_BLOCKED,
                ctrl.applyConfigAndReconnect("", "", true));
            assertEquals(callsBeforeApplyPerm, bridge.registerCalls.get());

            // Recreate controller on same sessionFile: permanent failure persists & blocks ordinary register()/retryNow()!
            LocalVowifiController recreated = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), pool, scheduler, sessionFile);
            int callsBeforeRec = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> recreated.register(READER, null));
            assertEquals(LocalVowifiController.ApplyResult.PERMANENT_BLOCKED,
                recreated.applyConfigAndReconnect(READER, CARD_UK, true));
            assertEquals(callsBeforeRec, bridge.registerCalls.get());

            // Explicit recovery REQUIRES a non-empty verified ICCID, clears permanent latch, and succeeds once config is fixed
            assertThrows(IllegalArgumentException.class, () -> recreated.acknowledgePermanentFailureAndRegister(READER, ""));
            bridge.emitBeforeRegisterReply.set("");
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::42"));
            LocalVowifiController.State recovered = recreated.acknowledgePermanentFailureAndRegister(READER, CARD_UK);
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, recovered.registrationState);
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void manualStopPersistsAcrossRecreationAndPropagatesWriteFailure() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-stop").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            LocalVowifiController.Overrides cur = ctrl.getOverrides();
            LocalVowifiController.Overrides autoOn = new LocalVowifiController.Overrides(
                cur.epdgAddress, cur.pcscf, cur.imsApn, cur.pani, cur.codec,
                true, cur.idrMode, cur.pdnFamily, cur.sipNetwork, cur.userAgent,
                cur.userEqualsPhone, cur.presetId
            );
            ctrl.saveOverridesChecked(autoOn);
            ctrl.register(READER, null);
            assertEquals(1, bridge.registerCalls.get());

            // Explicit Stop persists manual_stop to sessionFile
            ctrl.unregisterChecked();
            assertTrue(ctrl.state().manuallyStopped);
            assertTrue("Session file must exist after atomic write on JVM", sessionFile.isFile());
            assertFalse("Staged .new file must be moved into place", new File(sessionFile.getPath() + ".new").exists());

            // Fresh controller reading same sessionFile MUST stay stopped on onLocalReaderAvailable(same card)
            LocalVowifiController recreated = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            recreated.saveOverridesChecked(autoOn);
            recreated.onLocalReaderAvailable(READER);
            assertEquals("Persisted manual Stop must survive controller recreation", 1, bridge.registerCalls.get());

            // Swapping to a different SIM clears manual stop and auto-starts!
            bridge.nextSimIccid.set(CARD_FR);
            recreated.onLocalReaderAvailable(READER);
            assertEquals(2, bridge.registerCalls.get());
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, recreated.state().registrationState);

            // Replace sessionFile with a non-empty directory AFTER registration so atomic Stop write fails -> unregisterChecked() must throw!
            File badSessionTarget = new File(tmpDir, "unwritable-dir");
            LocalVowifiController failStopCtrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, badSessionTarget);
            failStopCtrl.register(READER, null);
            assertTrue(badSessionTarget.delete() || !badSessionTarget.exists());
            assertTrue(badSessionTarget.mkdir());
            assertTrue(new File(badSessionTarget, "blocker").createNewFile());
            assertThrows(IOException.class, failStopCtrl::unregisterChecked);
        } finally {
            File badDir = new File(tmpDir, "unwritable-dir");
            new File(badDir, "blocker").delete();
            badDir.delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void liveInsertionGenerationFenceUncertainSmsAndEfImsIdentityPreserved() throws Exception {
        StubTransport transport = new StubTransport();
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> transport, null, null);
        arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        ProgrammableBridge bridge = new ProgrammableBridge();
        bridge.nextImpi.set("ef.custom.impi@ims.mnc033.mcc234.3gppnetwork.org");
        bridge.nextImpu.set("sip:ef.custom.impu@ims.mnc033.mcc234.3gppnetwork.org");
        bridge.nextImsDomain.set("ef.ims.mnc033.mcc234.3gppnetwork.org");
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalHistoryStore history = LocalHistoryStore.inMemory();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, history, LocalProxyPoolStore.inMemory(), scheduler);

        ctrl.register(READER, null);
        JSONObject regCfg = new JSONObject(bridge.lastRegisterConfigJson.get());
        assertEquals("ef.custom.impi@ims.mnc033.mcc234.3gppnetwork.org", regCfg.getString("impi"));
        assertEquals("sip:ef.custom.impu@ims.mnc033.mcc234.3gppnetwork.org", regCfg.getString("impu"));
        assertEquals("ef.ims.mnc033.mcc234.3gppnetwork.org", regCfg.getString("ims_domain"));
        String validToken = ctrl.state().sessionToken();
        assertFalse(validToken.isEmpty());

        // 1. Possibly-dispatched SMS stays "uncertain" durably and blocks duplicate send until confirmed with ID!
        bridge.nextSmsResponse.set(Json.obj(
            "ok", false,
            "error", "RP-ACK timed out",
            "outcome", Json.obj("partial_failure", true, "possibly_dispatched", true, "parts_submitted", 1, "parts_total", 2)
        ));
        assertThrows(IOException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, validToken, "+447700900555", "hello", ""));
        assertEquals("uncertain", history.loadSms().get(0).state);
        String uncertainId = history.loadSms().get(0).messageId;

        LocalVowifiController.UncertainSmsException dupErr = assertThrows(
            LocalVowifiController.UncertainSmsException.class,
            () -> ctrl.sendSmsForCard(READER, CARD_UK, validToken, "+447700900555", "hello", ""));
        assertEquals(uncertainId, dupErr.priorMessageId);

        // Explicit confirmation carrying priorMessageId permits deliberate resend and transitions to submitted
        bridge.nextSmsResponse.set(Json.obj("ok", true));
        LocalVowifiController.LocalSmsRecord resent = ctrl.sendSmsForCard(
            READER, CARD_UK, validToken, "+447700900555", "hello", uncertainId);
        assertEquals("submitted", resent.state);

        // 2. Bump transport insertionGeneration WITHOUT calling observeSimIdentity():
        // both dialForCard and sendSmsForCard MUST refuse immediately!
        transport.insertionGen.set(2L);
        assertThrows(IllegalStateException.class, () ->
            ctrl.dialForCard(READER, CARD_UK, validToken, "+447700900456"));
        assertThrows(IllegalStateException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, validToken, "+447700900456", "test", ""));
        assertTrue(ctrl.state().staleCardSwapBlocked);
    }

    @Test
    public void runtimeReplacementBetweenReadersAndStopDuringInitRuntime() throws Exception {
        final String readerB = "usb-reader-b";
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new StubTransport(), null, null);
        arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        arbiter.onAttached(readerB, "Reader B", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        // 1. Register Reader A, then explicitly switch VoWiFi to Reader B via applyConfigAndReconnect:
        // replacing A's handle MUST NOT self-invalidate B's registration attempt!
        ctrl.register(READER, null);
        long handleA = bridge.lastRegisterHandle.get();
        assertEquals(1, bridge.registerCalls.get());
        assertEquals(READER, ctrl.state().readerKey);

        bridge.nextSimIccid.set(CARD_FR);
        ctrl.observeSimIdentity(readerB);
        LocalVowifiController.ApplyResult appliedB = ctrl.applyConfigAndReconnect(readerB, CARD_FR, true);
        assertEquals(LocalVowifiController.ApplyResult.APPLIED, appliedB);
        assertEquals("Reader B registration must actually dispatch vowifiRegister", 2, bridge.registerCalls.get());
        assertEquals(readerB, ctrl.state().readerKey);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        assertTrue("Replaced Reader A handle must be destroyed", bridge.destroyedHandles.contains(handleA));

        // 2. Concurrent Stop during bridge.initRuntime MUST destroy the newly created handle and report SUPERSEDED!
        ctrl.unregisterChecked();
        int callsBeforeStopRace = bridge.registerCalls.get();
        bridge.destroyedHandles.clear();
        bridge.onInitRuntimeHook.set(() -> ctrl.unregister());
        LocalVowifiController.ApplyResult raceRes = ctrl.applyConfigAndReconnect(readerB, CARD_FR, true);
        assertEquals(LocalVowifiController.ApplyResult.SUPERSEDED, raceRes);
        assertEquals("Superseded attempt must not call vowifiRegister", callsBeforeStopRace, bridge.registerCalls.get());
        assertEquals(LocalVowifiController.RegistrationState.STOPPED, ctrl.state().registrationState);
        assertFalse("Superseded native handle must be destroyed immediately", bridge.destroyedHandles.isEmpty());
    }

    @Test
    public void refusedSwitchModePreservesRetainedSessionGenerationAndFencedOps() throws Exception {
        StubTransport transport = new StubTransport();
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> transport, null, null);
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);
        final AtomicInteger busyCheckCount = new AtomicInteger(0);
        final AtomicBoolean sawTransitionPendingDuringCheck = new AtomicBoolean(false);
        final AtomicBoolean simulateDetachReattachInCheck = new AtomicBoolean(false);
        arbiter.setHooks(null, null, new UsbReaderArbiter.LocalOwnerHooks() {
            @Override public void onLocalReaderAvailable(String key) {}
            @Override public void onTeardownLocalReader(String key, boolean forceEndCall) throws Exception {
                ctrl.unregisterForReader(key, forceEndCall);
            }
            @Override public boolean isLocalCallActive(String key) {
                int callNo = busyCheckCount.incrementAndGet();
                if (simulateDetachReattachInCheck.get()) {
                    if (callNo == 1) return false; // Enter reservation window
                    // Detach and reattach under the same key during the out-of-lock busy check!
                    arbiter.onDetached(key);
                    arbiter.onAttached(key, "Reader A Reattached", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
                    return false;
                }
                if (callNo == 1) {
                    // Return false on the initial in-lock check so switchMode ENTERS the reservation window!
                    return false;
                }
                // Inside out-of-lock check: reservation MUST be active, and now report active call.
                sawTransitionPendingDuringCheck.set(arbiter.snapshot(key).transitionPending);
                return ctrl.isCallActiveForReader(key);
            }
        });
        arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        ctrl.register(READER, null);
        long owGenBefore = arbiter.snapshot(READER).ownershipGeneration;
        long insGenBefore = arbiter.snapshot(READER).insertionGeneration;
        String tokenBefore = ctrl.state().sessionToken();

        // Start active call; switchMode enters reservation window then refuses on out-of-lock check.
        ctrl.dialForCard(READER, CARD_UK, tokenBefore, "+447700900111");
        UsbReaderArbiter.BusyException busy = assertThrows(
            UsbReaderArbiter.BusyException.class,
            () -> arbiter.switchMode(READER, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false));
        assertEquals("local_call_active", busy.reasonCode);
        assertTrue("switchMode must hold transitionPending during out-of-lock busy check",
            sawTransitionPendingDuringCheck.get());
        assertFalse("transitionPending must clear after refusal", arbiter.snapshot(READER).transitionPending);

        // Refused switch MUST NOT bump ownershipGeneration or invalidate retained session APDU/SMS/hangup!
        assertEquals(owGenBefore, arbiter.snapshot(READER).ownershipGeneration);
        byte[] apduResp = arbiter.transmitLocalApduFenced(
            READER, owGenBefore, insGenBefore, "local-vowifi",
            UsbReaderArbiter.ApduClass.VOWIFI_AUTH, new byte[]{0x00, (byte) 0xA4, 0x00, 0x00, 0x00});
        assertEquals(2, apduResp.length);
        LocalVowifiController.LocalSmsRecord sms = ctrl.sendSmsForCard(
            READER, CARD_UK, tokenBefore, "+447700900222", "still valid", "");
        assertEquals("submitted", sms.state);
        ctrl.hangup();
        assertNull(ctrl.state().activeCall);

        // Detach + reattach during out-of-lock check must reject the stale switch without touching the new attachment!
        busyCheckCount.set(0);
        simulateDetachReattachInCheck.set(true);
        assertThrows(IOException.class,
            () -> arbiter.switchMode(READER, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false));
        UsbReaderArbiter.ReaderSnapshot reattached = arbiter.snapshot(READER);
        assertTrue(reattached.attached);
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, reattached.state);
        assertFalse(reattached.transitionPending);
    }

    @Test
    public void cardSpecificApplyAbortsOnSimSwapWithoutTeardownOrDeferredRegister() throws Exception {
        StubTransport transport = new StubTransport();
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> transport, null, null);
        arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        ctrl.register(READER, null);
        assertEquals(1, bridge.registerCalls.get());
        int unregBefore = bridge.unregisterCalls.get();

        // 1. Physically swap SIM A -> SIM B (insertionGen bumps & new SIM reports CARD_FR):
        // card-specific Apply for SIM A MUST reject with ZERO teardown and ZERO REGISTER!
        transport.insertionGen.set(2L);
        bridge.nextSimIccid.set(CARD_FR);
        LocalVowifiController.ApplyResult res = ctrl.applyConfigAndReconnect(READER, CARD_UK, true);
        assertEquals(LocalVowifiController.ApplyResult.NO_MATCHING_LOCAL_READER, res);
        assertEquals("Card-specific Apply mismatch must NOT tear down existing runtime",
            unregBefore, bridge.unregisterCalls.get());
        assertEquals("Card-specific Apply for SIM A must NOT register replacement SIM B",
            1, bridge.registerCalls.get());

        // 2. Save & Start for stopped SIM A deferred by carrier Retry-After: swapping to SIM B before timer
        // fires MUST NOT register SIM B when the holdoff timer expires!
        ctrl.unregisterChecked();
        transport.insertionGen.set(3L);
        bridge.nextSimIccid.set(CARD_UK);
        ctrl.observeSimIdentity(READER);
        bridge.nextRegisterResponse.set(Json.obj(
            "ok", false,
            "error", "503 Retry-After 30s",
            "status", Json.obj("state", "failed", "code", "ims_503", "failed_layer", "ims_sip", "retry_after_ms", 30_000L)
        ));
        assertThrows(IOException.class, () -> ctrl.register(READER, null));
        ctrl.unregisterChecked();

        // Save & Start for stopped CARD_UK defers on Retry-After
        LocalVowifiController.ApplyResult holdRes = ctrl.applyConfigAndReconnect(READER, CARD_UK, true);
        assertEquals(LocalVowifiController.ApplyResult.DEFERRED_HOLDOFF, holdRes);
        int regBeforeSwap = bridge.registerCalls.get();

        // Swap to SIM B before holdoff timer fires, then advance past holdoff
        transport.insertionGen.set(4L);
        bridge.nextSimIccid.set(CARD_FR);
        bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::99"));
        scheduler.advanceBy(35_000L);
        assertEquals("Deferred holdoff timer for SIM A must NOT register replacement SIM B",
            regBeforeSwap, bridge.registerCalls.get());

        // 3. Deferred Apply hits an active eSIM write barrier when timer fires, re-arms retry,
        // barrier clears, SIM A is swapped to SIM B, and onNetworkChanged() fires: MUST NOT register SIM B!
        transport.insertionGen.set(5L);
        bridge.nextSimIccid.set(CARD_UK);
        ctrl.observeSimIdentity(READER);
        bridge.nextRegisterResponse.set(Json.obj(
            "ok", false,
            "error", "503 Retry-After 20s",
            "status", Json.obj("state", "failed", "code", "ims_503", "failed_layer", "ims_sip", "retry_after_ms", 20_000L)
        ));
        assertThrows(IOException.class, () -> ctrl.register(READER, null));
        ctrl.unregisterChecked();
        assertEquals(LocalVowifiController.ApplyResult.DEFERRED_HOLDOFF,
            ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
        int regBeforeBarrier = bridge.registerCalls.get();

        try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(READER, "esim-write", 5_000L)) {
            // Timer fires during barrier -> attemptRegister defers cleanly preserving (CARD_UK, owGen, insGen=5)
            scheduler.advanceBy(25_000L);
            assertEquals(regBeforeBarrier, bridge.registerCalls.get());
        }
        // Swap to SIM B after barrier releases, then test network-change rescheduling from FAILED state!
        transport.insertionGen.set(6L);
        bridge.nextSimIccid.set(CARD_FR);
        bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::98"));
        scheduler.advanceBy(60_000L);
        assertEquals("Barrier deferral must preserve SIM tuple and reject SIM B",
            regBeforeBarrier, bridge.registerCalls.get());

        // 4. Real FAILED state -> onNetworkChanged() replaces retry timer -> swap to SIM B -> ZERO REGISTER!
        transport.insertionGen.set(7L);
        bridge.nextSimIccid.set(CARD_UK);
        ctrl.observeSimIdentity(READER);
        bridge.nextRegisterResponse.set(ProgrammableBridge.failedResponse("epdg_ike", "ike_timeout", "IKE timeout", ""));
        assertThrows(IOException.class, () -> ctrl.applyConfigAndReconnect(READER, CARD_UK, true));
        assertEquals(LocalVowifiController.RegistrationState.FAILED, ctrl.state().registrationState);
        scheduler.drainRecordedDelays();
        ctrl.onNetworkChanged();
        List<Long> netDelays = scheduler.drainRecordedDelays();
        assertFalse("onNetworkChanged() must actually reschedule retry from FAILED state", netDelays.isEmpty());
        assertEquals(LocalVowifiController.NETWORK_CHANGE_DEBOUNCE_MS, netDelays.get(0).longValue());
        int regBeforeNetSwap = bridge.registerCalls.get();
        transport.insertionGen.set(8L);
        bridge.nextSimIccid.set(CARD_FR);
        bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::97"));
        scheduler.advanceBy(5_000L);
        assertEquals("Network-change reschedule must preserve SIM tuple and reject SIM B",
            regBeforeNetSwap, bridge.registerCalls.get());
    }

    @Test
    public void restartedControllerDoesNotRestoreSimADeferredApplyOntoReplacementSimB() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-desired-card").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            StubTransport transport = new StubTransport();
            UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> transport, null, null);
            arbiter.onAttached(READER, "Reader A", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            // Auto-start is OFF; trigger Retry-After on SIM A then Save & Start -> DEFERRED_HOLDOFF persists desired_card_id=CARD_UK
            bridge.nextRegisterResponse.set(Json.obj(
                "ok", false, "error", "503 Retry-After 30s",
                "status", Json.obj("state", "failed", "code", "ims_503", "failed_layer", "ims_sip", "retry_after_ms", 30_000L)
            ));
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            ctrl.unregisterChecked();
            assertEquals(LocalVowifiController.ApplyResult.DEFERRED_HOLDOFF,
                ctrl.applyConfigAndReconnect(READER, CARD_UK, true));

            // Restart controller (autoRegisterOnLocal still false) and attach SIM B under the same reader key!
            int callsBeforeRestart = bridge.registerCalls.get();
            transport.insertionGen.set(2L);
            bridge.nextSimIccid.set(CARD_FR);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::96"));
            LocalVowifiController restarted = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            restarted.onLocalReaderAvailable(READER);
            assertEquals("Restarted controller with auto-start off must NOT register SIM B for SIM A's saved desire",
                callsBeforeRestart, bridge.registerCalls.get());
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void savingCarrierOverridesPreservesExplicitManualStop() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        LocalVowifiController.Overrides cur = ctrl.getOverrides();
        LocalVowifiController.Overrides autoOn = new LocalVowifiController.Overrides(
            cur.epdgAddress, cur.pcscf, cur.imsApn, cur.pani, cur.codec,
            true, cur.idrMode, cur.pdnFamily, cur.sipNetwork, cur.userAgent,
            cur.userEqualsPhone, cur.presetId
        );
        ctrl.saveOverridesChecked(autoOn);
        ctrl.register(READER, null);
        assertEquals(1, bridge.registerCalls.get());

        // User explicitly taps Stop
        ctrl.unregisterChecked();
        assertTrue(ctrl.state().manuallyStopped);

        // User edits carrier overrides in Settings (keeping autoRegisterOnLocal = true) and saves:
        // Settings invokes applyConfigAndReconnect("", "", false) -> MUST return SAVED_ONLY,
        // dispatch ZERO REGISTER calls, and preserve manualStop!
        LocalVowifiController.Overrides edited = new LocalVowifiController.Overrides(
            "epdg.custom.example", cur.pcscf, cur.imsApn, cur.pani, cur.codec,
            true, cur.idrMode, cur.pdnFamily, cur.sipNetwork, cur.userAgent,
            cur.userEqualsPhone, cur.presetId
        );
        ctrl.saveOverridesChecked(edited);
        LocalVowifiController.ApplyResult res = ctrl.applyConfigAndReconnect("", "", false);
        assertEquals(LocalVowifiController.ApplyResult.SAVED_ONLY, res);
        assertEquals("Settings override save must not undo explicit manual Stop", 1, bridge.registerCalls.get());
        assertTrue("Manual stop intent must remain intact", ctrl.state().manuallyStopped);
    }

    @Test
    public void smsJournalWriteFailureDoesNotWedgeBusyGuardAndConcurrentCallbacksPreserveUncertainIntent() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();

        // 1. Failing history backend on write must abort BEFORE JNI and leave busy guard clear!
        LocalHistoryStore failingHistory = new LocalHistoryStore(new com.lovitus.mddagent.storage.EncryptedJsonStore.Backend() {
            @Override public JSONObject read() { return new JSONObject(); }
            @Override public void write(JSONObject root) throws IOException {
                throw new IOException("Keystore temporarily locked");
            }
        });
        LocalVowifiController failCtrl = new LocalVowifiController(
            null, arbiter, bridge, false, failingHistory, LocalProxyPoolStore.inMemory(), scheduler);
        failCtrl.register(READER, null);
        String tok = failCtrl.state().sessionToken();
        assertThrows(IOException.class, () ->
            failCtrl.sendSmsForCard(READER, CARD_UK, tok, "+447700900333", "blocked", ""));
        assertEquals("JNI vowifiSendSms must not run if durable journal write failed", 0, bridge.sendSmsCalls.get());
        assertFalse("smsInFlightCount must not stay wedged after journal write failure",
            failCtrl.isCallActiveForReader(READER));

        // 2. Concurrent incoming sms_received callback during in-flight send MUST NOT erase the pending uncertain intent!
        LocalHistoryStore sharedHistory = LocalHistoryStore.inMemory();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, sharedHistory, LocalProxyPoolStore.inMemory(), scheduler);
        ctrl.register(READER, null);
        String tok2 = ctrl.state().sessionToken();
        bridge.nextSmsResponse.set(Json.obj(
            "ok", false,
            "error", "RP-ACK lost",
            "outcome", Json.obj("possibly_dispatched", true, "parts_submitted", 1, "parts_total", 1)
        ));
        bridge.onSendSmsHook.set(() -> {
            // Simulate concurrent native callback writing an incoming SMS while outbound SMS is in flight
            if (bridge.events != null) {
                bridge.events.onEvent(Json.obj(
                    "kind", "sms_received",
                    "message_id", "inbound-concurrent-1",
                    "sender", "+447700900999",
                    "body", "concurrent inbound"
                ).toString());
            }
        });
        assertThrows(IOException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, tok2, "+447700900444", "outbound uncertain", ""));
        List<LocalVowifiController.LocalSmsRecord> persisted = sharedHistory.loadSms();
        boolean sawOutboundUncertain = false;
        boolean sawInbound = false;
        for (LocalVowifiController.LocalSmsRecord r : persisted) {
            if ("outbound uncertain".equals(r.body) && "uncertain".equals(r.state)) sawOutboundUncertain = true;
            if ("inbound-concurrent-1".equals(r.messageId)) sawInbound = true;
        }
        assertTrue("Concurrent callback must not erase pending uncertain outbound SMS", sawOutboundUncertain);
        assertTrue("Concurrent inbound SMS must also be preserved", sawInbound);

        // 3. Routine SMS history eviction (>200 inbound SMS) MUST NOT evict the unresolved "uncertain" safeguard!
        for (int i = 0; i < 220; i++) {
            bridge.events.onEvent(Json.obj(
                "kind", "sms_received",
                "message_id", "flood-" + i,
                "sender", "+447700900888",
                "body", "msg #" + i
            ).toString());
        }
        boolean stillInHistory = false;
        for (LocalVowifiController.LocalSmsRecord r : sharedHistory.loadSms()) {
            if ("outbound uncertain".equals(r.body) && "uncertain".equals(r.state)) {
                stillInHistory = true;
                break;
            }
        }
        assertTrue("Unresolved uncertain SMS must survive 220 routine inbound messages", stillInHistory);
        assertThrows(LocalVowifiController.UncertainSmsException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, tok2, "+447700900444", "retry after flood", ""));
    }

    @Test
    public void carrierPolicyPersistFailureFailsClosedAcrossRecreationEvenWhenMarkerWriteFails() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-policy-fail").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        File dirtyFile = new File(tmpDir, "session.json.policy-dirty");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            LocalVowifiController.Overrides cur = ctrl.getOverrides();
            LocalVowifiController.Overrides autoOn = new LocalVowifiController.Overrides(
                cur.epdgAddress, cur.pcscf, cur.imsApn, cur.pani, cur.codec,
                true, cur.idrMode, cur.pdnFamily, cur.sipNetwork, cur.userAgent,
                cur.userEqualsPhone, cur.presetId
            );
            ctrl.saveOverridesChecked(autoOn);

            // Simulate mid-flight storage failure AFTER pre-register WAL commit (policy_reconcile_pending=true):
            // make parent directory read-only during vowifiRegister so BOTH sessionFile update AND .policy-dirty
            // creation fail when 403 Forbidden returns!
            bridge.onRegisterHook.set(() -> tmpDir.setWritable(false));
            bridge.nextRegisterResponse.set(Json.obj(
                "ok", false,
                "error", "403 Forbidden",
                "sip_code", 403,
                "status", Json.obj("state", "failed", "code", "ims_403", "failed_layer", "ims_sip", "permanent_failure", true)
            ));
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            assertFalse("Policy persistence failure must mark session unhealthy", ctrl.isSessionFileHealthy());
            assertFalse("Marker file could not be created in read-only dir", dirtyFile.exists());

            // Restore directory writability (simulating reboot onto recovered filesystem) and recreate controller:
            // Pre-register WAL pending_policy_cards on disk MUST still fail closed for CARD_UK (blocking
            // auto-start and ordinary register() with 0 REGISTER calls), while allowing explicit card-verified
            // reconciliation via acknowledgePermanentFailureAndRegister(READER, CARD_UK) without root/file edits!
            assertTrue(tmpDir.setWritable(true));
            int callsBeforeRec = bridge.registerCalls.get();
            LocalVowifiController recreated = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            recreated.saveOverridesChecked(autoOn);
            assertFalse("Recreated controller must detect pending WAL fail-closed state",
                recreated.isSessionFileHealthy());
            assertFalse("Intact session.json with pending WAL must remain card-reconcilable (not bricked)",
                recreated.state().policyStorageUnrecoverable);
            assertTrue("CARD_UK must remain marked carrier-policy-unknown via pre-register WAL",
                recreated.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertTrue("In-place pre-allocated .policy-slot must ALSO preserve the 403 permanent rejection across read-only failure",
                recreated.state().isPermanentFailureFor(CARD_UK, READER));
            recreated.onLocalReaderAvailable(READER);
            assertEquals("Auto-start must be refused until explicitly reconciled", callsBeforeRec, bridge.registerCalls.get());
            assertThrows("Ordinary register() must NOT silently clear unknown carrier policy",
                IOException.class, () -> recreated.register(READER, null));
            assertEquals("Zero REGISTER calls allowed before explicit card-verified reconciliation",
                callsBeforeRec, bridge.registerCalls.get());

            // Explicit card-verified reconciliation recovers cleanly on recovered storage.
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::77"));
            LocalVowifiController.State reconciled = recreated.acknowledgePermanentFailureAndRegister(READER, CARD_UK);
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, reconciled.registrationState);
            assertTrue(recreated.isSessionFileHealthy());
        } finally {
            tmpDir.setWritable(true);
            new File(sessionFile, "blocker").delete();
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            dirtyFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void lostRegisterReplyPreservesPreReplyCarrierRejectionAndWalGuard() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-lost-reply").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            // Emit carrier permanent rejection event BEFORE reply, then lose/corrupt the JNI reply ("")
            bridge.emitBeforeRegisterReply.set(Json.obj(
                "kind", "registration_state", "state", "failed", "code", "ims_403",
                "sip_code", 403, "permanent", true, "detail", "403 Forbidden"
            ).toString());
            bridge.nextRawRegisterResponse.set("");
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            LocalVowifiController.State st = ctrl.state();
            assertTrue("Lost reply must keep carrierPolicyUnknown active", st.carrierPolicyUnknown);
            assertTrue("Suppressed pre-reply permanent failure must be retained", st.permanentFailure);
            assertFalse("Lost reply must not auto-retry", st.reconnecting);
            assertEquals(0, scheduler.pendingCount());

            // Recreate controller on same sessionFile: WAL guard + permanent failure MUST block ordinary register!
            bridge.emitBeforeRegisterReply.set("");
            int callsBefore = bridge.registerCalls.get();
            LocalVowifiController recreated = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue(recreated.state().carrierPolicyUnknown);
            assertThrows(IOException.class, () -> recreated.register(READER, null));
            assertEquals(callsBefore, bridge.registerCalls.get());

            // Explicit card-verified reconciliation succeeds once fixed
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::55"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                recreated.acknowledgePermanentFailureAndRegister(READER, CARD_UK).registrationState);

            // 2. Statusless JSON error ({"ok":false,"error":"panic recovered"} with NO status object) after
            // pre-reply carrier rejection MUST ALSO be treated as ambiguous and preserve policy!
            bridge.emitBeforeRegisterReply.set(Json.obj(
                "kind", "registration_state", "state", "failed", "code", "ims_403",
                "sip_code", 403, "permanent", true, "detail", "403 Forbidden"
            ).toString());
            bridge.nextRawRegisterResponse.set("{\"ok\":false,\"error\":\"panic recovered\"}");
            assertThrows(IOException.class, () -> recreated.register(READER, null));
            assertTrue("Statusless native error must retain carrierPolicyUnknown", recreated.state().carrierPolicyUnknown);
            assertTrue("Statusless native error must retain pre-reply permanent failure", recreated.state().permanentFailure);
            assertEquals(0, scheduler.pendingCount());

            // 3. Per-card pending isolation: recovering SIM B MUST NOT clear SIM A's pending carrier-policy record!
            bridge.emitBeforeRegisterReply.set("");
            bridge.nextSimIccid.set(CARD_FR);
            recreated.observeSimIdentity(READER);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::56"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                recreated.acknowledgePermanentFailureAndRegister(READER, CARD_FR).registrationState);
            recreated.unregisterChecked();

            // Reinsert SIM A: ordinary register() MUST STILL be blocked because SIM A was never reconciled!
            bridge.nextSimIccid.set(CARD_UK);
            recreated.observeSimIdentity(READER);
            int callsBeforeSimA = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> recreated.register(READER, null));
            assertEquals(callsBeforeSimA, bridge.registerCalls.get());
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void supersededAmbiguousAttemptCannotConsumeNewerAttemptCapturedHoldoff() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        java.util.concurrent.CountDownLatch aEntered = new java.util.concurrent.CountDownLatch(1);
        java.util.concurrent.CountDownLatch releaseA = new java.util.concurrent.CountDownLatch(1);
        java.util.concurrent.CountDownLatch bEntered = new java.util.concurrent.CountDownLatch(1);
        java.util.concurrent.CountDownLatch releaseB = new java.util.concurrent.CountDownLatch(1);
        AtomicInteger callSeq = new AtomicInteger(0);
        AtomicReference<MddCoreBridge.EventCallbacks> evRef = new AtomicReference<>();

        UsbReaderArbiter.CoreBridgeClient raceBridge = new UsbReaderArbiter.CoreBridgeClient() {
            final AtomicLong hSeq = new AtomicLong(10L);
            @Override public long initRuntime(MddCoreBridge.ApduCallbacks a, MddCoreBridge.AudioCallbacks au,
                                              MddCoreBridge.EventCallbacks ev, MddCoreBridge.DnsCallbacks d, String j) {
                if (ev != null) evRef.set(ev);
                return hSeq.incrementAndGet();
            }
            @Override public int updateDnsServers(long h, String j) { return 0; }
            @Override public void destroyRuntime(long h) {}
            @Override public String simReadIdentity(long h) {
                return Json.obj("ok", true, "iccid", CARD_UK, "imsi", "234330000000001",
                    "mcc", "234", "mnc", "33", "epdg_fqdn", "epdg.example.test").toString();
            }
            @Override public String esimListProfiles(long h) { return "{\"ok\":true}"; }
            @Override public String esimSetProfileState(long h, String i, boolean e) { return "{\"ok\":true}"; }
            @Override public String esimDeleteProfile(long h, String i) { return "{\"ok\":true}"; }
            @Override public String esimSetNickname(long h, String r) { return "{\"ok\":true}"; }
            @Override public String esimListNotifications(long h) { return "{\"ok\":true}"; }
            @Override public String esimReplayNotification(long h, String r) { return "{\"ok\":true}"; }
            @Override public String esimRemoveNotification(long h, long s) { return "{\"ok\":true}"; }
            @Override public String esimDownloadProfile(long h, String r) { return "{\"ok\":true}"; }
            @Override public String vowifiResolveCarrierCompat(String c) { return "{\"ok\":true}"; }
            @Override public String proxyTest(long h, String r) { return "{\"ok\":true}"; }
            @Override public String vowifiUnregister(long h) { return "{\"ok\":true}"; }
            @Override public String vowifiStatus(long h) { return "{\"state\":\"stopped\"}"; }
            @Override public String vowifiDial(long h, String c, String t) { return "{\"ok\":true}"; }
            @Override public String vowifiAnswer(long h, String c) { return "{\"ok\":true}"; }
            @Override public String vowifiReject(long h, String c) { return "{\"ok\":true}"; }
            @Override public String vowifiHangup(long h, String c) { return "{\"ok\":true}"; }
            @Override public String vowifiSendDtmf(long h, String c, String s, int d) { return "{\"ok\":true}"; }
            @Override public String vowifiSendSms(long h, String m, String r, String b) { return "{\"ok\":true}"; }
            @Override public int pushUplinkPcm(long h, int s, byte[] p, int l) { return l; }
            @Override public String vowifiRegister(long h, String cfgJson) {
                int n = callSeq.incrementAndGet();
                if (n == 1) {
                    aEntered.countDown();
                    try { releaseA.await(5, java.util.concurrent.TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                    return ""; // Late ambiguous failure from superseded attempt A
                }
                long attemptId = 0L;
                try { attemptId = new JSONObject(cfgJson).optLong("attempt_id", 0L); } catch (Exception ignored) {}
                // Attempt B captures a pre-reply Retry-After callback before waiting for A to finish
                if (evRef.get() != null) {
                    evRef.get().onEvent(Json.obj(
                        "kind", "registration_state", "attempt_id", attemptId,
                        "state", "failed", "code", "ims_503", "retry_after_ms", 45_000L
                    ).toString());
                }
                bEntered.countDown();
                try { releaseB.await(5, java.util.concurrent.TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                return ""; // Attempt B also loses reply
            }
        };

        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, raceBridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);
        Thread tA = new Thread(() -> { try { ctrl.register(READER, null); } catch (Exception ignored) {} });
        tA.start();
        assertTrue(aEntered.await(5, java.util.concurrent.TimeUnit.SECONDS));

        Thread tB = new Thread(() -> { try { ctrl.acknowledgePermanentFailureAndRegister(READER, CARD_UK); } catch (Exception ignored) {} });
        tB.start();
        assertTrue(bEntered.await(5, java.util.concurrent.TimeUnit.SECONDS));

        // Let stale attempt A return its ambiguous failure FIRST while B is still in flight
        releaseA.countDown();
        tA.join(5000L);
        // Now let attempt B lose its reply -> B MUST still retain its 45s carrier holdoff!
        releaseB.countDown();
        tB.join(5000L);
        assertTrue("Superseded attempt A must not consume attempt B's captured Retry-After holdoff",
            ctrl.state().carrierHoldoffUntilMs >= scheduler.nowMs() + 45_000L);
    }

    @Test
    public void sessionTokenIncludesIncarnationSoRepeatedCountersAfterProcessDeathAreRejected() throws Exception {
        // Two independent (arbiter, controller) pairs whose ownership/insertion counters BOTH start at 1
        UsbReaderArbiter arbiter1 = newLocalArbiter();
        ProgrammableBridge bridge1 = new ProgrammableBridge();
        LocalVowifiController ctrl1 = new LocalVowifiController(
            null, arbiter1, bridge1, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), new DeterministicScheduler());
        ctrl1.register(READER, null);
        String tokenBeforeDeath = ctrl1.state().sessionToken();
        assertFalse(tokenBeforeDeath.isEmpty());

        UsbReaderArbiter arbiter2 = newLocalArbiter();
        ProgrammableBridge bridge2 = new ProgrammableBridge();
        LocalVowifiController ctrl2 = new LocalVowifiController(
            null, arbiter2, bridge2, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), new DeterministicScheduler());
        ctrl2.register(READER, null);
        String tokenAfterDeath = ctrl2.state().sessionToken();
        assertFalse(tokenAfterDeath.isEmpty());
        assertNotEquals("Fresh process/runtime incarnation must produce a distinct session token",
            tokenBeforeDeath, tokenAfterDeath);

        // Restored draft token from prior process MUST be rejected even though reader/ICCID/counters repeat!
        assertThrows(IllegalStateException.class, () ->
            ctrl2.dialForCard(READER, CARD_UK, tokenBeforeDeath, "+447700900111"));
        assertThrows(IllegalStateException.class, () ->
            ctrl2.sendSmsForCard(READER, CARD_UK, tokenBeforeDeath, "+447700900111", "stale draft", ""));
    }

    @Test
    public void consecutiveUncertainSmsAvoidsLoopAndReconcileUnblocksCapacity() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        LocalHistoryStore history = LocalHistoryStore.inMemory();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, history, LocalProxyPoolStore.inMemory(), new DeterministicScheduler());
        ctrl.register(READER, null);
        String tok = ctrl.state().sessionToken();

        // 1. Two consecutive ambiguous sends to the same recipient -> confirming the full set breaks any loop!
        bridge.nextSmsResponse.set(Json.obj(
            "ok", false, "error", "timeout",
            "outcome", Json.obj("possibly_dispatched", true, "parts_submitted", 1, "parts_total", 1)
        ));
        assertThrows(IOException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, tok, "+447700900777", "try 1", ""));
        String id1 = history.loadSms().get(0).messageId;

        assertThrows(IOException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, tok, "+447700900777", "try 2", java.util.Collections.singleton(id1)));
        String id2 = history.loadSms().get(0).messageId;
        assertNotEquals(id1, id2);

        // Next send with only id2 fails asking for BOTH {id1, id2}
        LocalVowifiController.UncertainSmsException ex = assertThrows(
            LocalVowifiController.UncertainSmsException.class,
            () -> ctrl.sendSmsForCard(READER, CARD_UK, tok, "+447700900777", "try 3", java.util.Collections.singleton(id2)));
        assertTrue(ex.priorMessageIds.contains(id1));
        assertTrue(ex.priorMessageIds.contains(id2));

        // Confirming exact outstanding set succeeds cleanly
        bridge.nextSmsResponse.set(Json.obj("ok", true));
        LocalVowifiController.LocalSmsRecord okRec = ctrl.sendSmsForCard(
            READER, CARD_UK, tok, "+447700900777", "try 3", new java.util.LinkedHashSet<>(ex.priorMessageIds));
        assertEquals("submitted", okRec.state);

        // 2. Fill up to MAX_UNRESOLVED_SMS (64) and verify reconcileUncertainSms preserves record & unblocks!
        bridge.nextSmsResponse.set(Json.obj(
            "ok", false, "error", "timeout",
            "outcome", Json.obj("possibly_dispatched", true, "parts_submitted", 1, "parts_total", 1)
        ));
        for (int i = 2; i < LocalHistoryStore.MAX_UNRESOLVED_SMS; i++) {
            final String peer = "+4477009" + String.format(java.util.Locale.ROOT, "%05d", i);
            final String body = "cap " + i;
            assertThrows(IOException.class, () ->
                ctrl.sendSmsForCard(READER, CARD_UK, tok, peer, body, ""));
        }
        bridge.nextSmsResponse.set(Json.obj("ok", true));
        assertThrows("65th send at capacity must fail until operator reconciles", IOException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, tok, "+447700999999", "over cap", ""));

        assertTrue(ctrl.reconcileUncertainSms(id1));
        boolean preservedAsReconciled = false;
        for (LocalVowifiController.LocalSmsRecord r : history.loadSms()) {
            if (id1.equals(r.messageId) && "reconciled_uncertain".equals(r.state)) {
                preservedAsReconciled = true;
                break;
            }
        }
        assertTrue("Reconciled record must remain preserved in history as reconciled_uncertain", preservedAsReconciled);
        LocalVowifiController.LocalSmsRecord unblocked = ctrl.sendSmsForCard(
            READER, CARD_UK, tok, "+447700999999", "unblocked", "");
        assertEquals("submitted", unblocked.state);

        // 3. Conditional durable reconciliation: if an authoritative "delivered" callback commits on disk
        // before reconcileUncertainSms writes, reconciliation MUST return false and preserve "delivered"!
        bridge.nextSmsResponse.set(Json.obj(
            "ok", false, "error", "timeout",
            "outcome", Json.obj("possibly_dispatched", true, "parts_submitted", 1, "parts_total", 1)
        ));
        assertThrows(IOException.class, () ->
            ctrl.sendSmsForCard(READER, CARD_UK, tok, "+447700988888", "race delivery", ""));
        String raceId = history.loadSms().get(0).messageId;
        // Persist authoritative "delivered" directly in durable store (simulating delivery commit right
        // before reconcile's durable transition) while in-memory still sees "uncertain":
        history.updateSmsStateChecked(raceId, "delivered");
        assertFalse("Reconciliation must NOT overwrite a concurrently persisted delivered state",
            ctrl.reconcileUncertainSms(raceId));
        String persistedState = "";
        for (LocalVowifiController.LocalSmsRecord r : history.loadSms()) {
            if (raceId.equals(r.messageId)) { persistedState = r.state; break; }
        }
        assertEquals("delivered", persistedState);
    }

    @Test
    public void resetReaderDoesNotCloseReplacementTransportOnDetachReattachDuringTeardown() throws Exception {
        final StubTransport initialTransport = new StubTransport();
        final StubTransport replacementTransport = new StubTransport();
        final AtomicInteger openCount = new AtomicInteger(0);
        final AtomicBoolean detachReattachTriggered = new AtomicBoolean(false);
        final UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (k, r) -> openCount.incrementAndGet() == 1 ? initialTransport : replacementTransport,
            null,
            null
        );
        arbiter.setHooks(null, null, new UsbReaderArbiter.LocalOwnerHooks() {
            @Override public void onLocalReaderAvailable(String key) {}
            @Override public void onTeardownLocalReader(String key, boolean forceEndCall) {
                if (detachReattachTriggered.compareAndSet(false, true)) {
                    // One-shot guard prevents recursion when onDetached synchronously invokes this hook!
                    arbiter.onDetached(key);
                    arbiter.onAttached(key, "Reader Replacement", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
                }
            }
            @Override public boolean isLocalCallActive(String key) { return false; }
        });
        arbiter.onAttached(READER, "Reader Initial", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, arbiter.snapshot(READER).state);

        assertThrows("Superseded reset must throw instead of returning replacement state",
            IOException.class, () -> arbiter.resetReader(READER, false));
        assertTrue("Initial transport should have been closed on detach", initialTransport.isClosed());
        assertFalse("Reset must NEVER close replacement transport attached during teardown",
            replacementTransport.isClosed());
        assertEquals(0, replacementTransport.closeCalls.get());
        UsbReaderArbiter.ReaderSnapshot live = arbiter.snapshot(READER);
        assertTrue(live.attached);
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, live.state);
    }

    @Test
    public void pendingOnlyRecordSurvivesOtherCardRecoveryAndRecreate() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-pending-only").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            // 1. SIM A gets a lost/empty reply with NO pre-reply permanent failure:
            // under Plan A.1 self-healing, this arms a bounded safety cooldown (10 min) and keeps
            // desiredRegistered=true for automatic recovery instead of permanently locking out until manual Reconcile!
            bridge.emitBeforeRegisterReply.set("");
            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRawRegisterResponse.set("");
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            LocalVowifiController.State stA = ctrl.state();
            assertFalse("Non-permanent lost reply must NOT set permanent failure latch", stA.permanentFailure);
            assertFalse("Non-permanent lost reply must NOT permanently lock into manual Reconcile",
                stA.isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertTrue("Non-permanent lost reply must keep desiredRegistered for automatic cooldown recovery",
                stA.desiredRegistered);
            assertTrue("Bounded cooldown reconnect timer must be armed", stA.reconnecting && stA.nextRetryAtMs > scheduler.nowMs());
            assertFalse("Healthy SIM B must NOT be affected by SIM A cooldown", stA.isCarrierPolicyUnknownFor(CARD_FR, READER));

            // 2. Register SIM B cleanly while SIM A's interrupted cooldown stays persisted on disk
            bridge.nextRawRegisterResponse.set(null);
            bridge.nextSimIccid.set(CARD_FR);
            ctrl.observeSimIdentity(READER);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::61"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                ctrl.register(READER, null).registrationState);

            // 3. Shut down SIM B cleanly and recreate controller from disk: SIM B restores cleanly
            ctrl.shutdown();
            int callsBeforeRestart = bridge.registerCalls.get();
            LocalVowifiController recreated = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertFalse(recreated.state().isPermanentFailureFor(CARD_UK, READER));
            assertTrue("Healthy SIM B's saved registration intent must be preserved",
                recreated.isDesiredRegistered());

            recreated.onLocalReaderAvailable(READER);
            assertEquals(callsBeforeRestart + 1, bridge.registerCalls.get());
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, recreated.state().registrationState);
            recreated.unregisterChecked();

            // 4. Reinsert SIM A while inside 10-minute cooldown: auto-attach defers until cooldown expires,
            // then automatically registers with ZERO manual Reconcile!
            recreated.saveOverrides(new LocalVowifiController.Overrides("", "", "", "", "amr-wb", true));
            bridge.nextSimIccid.set(CARD_UK);
            int callsBeforeSimA = bridge.registerCalls.get();
            recreated.onLocalReaderAvailable(READER);
            assertEquals("Inside interrupted-attempt cooldown, auto-attach must defer without immediate carrier retry",
                callsBeforeSimA, bridge.registerCalls.get());
            assertTrue("Auto-retry must stay armed after cooldown", recreated.isDesiredRegistered());
            scheduler.advanceBy(LocalVowifiController.INTERRUPTED_ATTEMPT_COOLDOWN_MS + 1_000L);
            assertEquals("Once cooldown expires, SIM A must recover automatically without manual Reconcile",
                callsBeforeSimA + 1, bridge.registerCalls.get());
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, recreated.state().registrationState);
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void dirtyMarkerPreservesPerCardPolicyAcrossOtherCardRecoveryAndRestart() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-dirty-per-card").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        File dirtyFile = new File(tmpDir, "session.json.policy-dirty");
        File atomicBlockerDir = new File(tmpDir, "session.json.new");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            // 1. Register SIM A cleanly (sessionFile is healthy and has NO pending cards)
            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::71"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                ctrl.register(READER, null).registrationState);
            assertTrue(ctrl.isSessionFileHealthy());

            // 2. Block atomic sessionFile write (directory at session.json.new) while .policy-dirty stays writable,
            // then deliver a mid-session Retry-After status update for SIM A!
            assertTrue(atomicBlockerDir.mkdir());
            bridge.nextStatusResponse.set(Json.obj(
                "state", "failed",
                "code", "ims_503",
                "failed_layer", "ims_sip",
                "failure_detail", "503 Retry-After",
                "tunnel_ready", false,
                "ims_registered", false,
                "retry_after_ms", 120_000L
            ));
            ctrl.refreshStatus();
            assertTrue(".policy-dirty marker must be written with SIM A identity", dirtyFile.exists());
            assertTrue("SIM A must be marked carrierPolicyUnknown in memory",
                ctrl.state().isCarrierPolicyUnknownFor(CARD_UK, READER));

            // 3. Storage recovers (remove .new blocker) and controller restarts from disk + .policy-dirty
            assertTrue(atomicBlockerDir.delete());
            LocalVowifiController restarted1 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue("Startup must parse SIM A card key from .policy-dirty",
                restarted1.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertFalse("Identified .policy-dirty entry must NOT trigger global lock on healthy SIM B",
                restarted1.state().isCarrierPolicyUnknownFor(CARD_FR, READER));

            // 3b. Immediate same-card explicit recovery for SIM A inside the 120s Retry-After holdoff MUST
            // preserve the holdoff deadline from .policy-dirty and dispatch ZERO REGISTER calls!
            int callsBeforeHoldoffRecover = bridge.registerCalls.get();
            assertThrows("Explicit recovery inside dirty-marker Retry-After deadline must defer with CarrierHoldoffException",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> restarted1.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Zero REGISTER calls may be dispatched before dirty-marker Retry-After expires",
                callsBeforeHoldoffRecover, bridge.registerCalls.get());
            assertTrue("SIM A must remain unverified while still inside Retry-After holdoff",
                restarted1.state().isCarrierPolicyUnknownFor(CARD_UK, READER));

            // 4. Recover/register SIM B -> writes merged pending_policy_cards into sessionFile and deletes .policy-dirty
            bridge.nextSimIccid.set(CARD_FR);
            restarted1.observeSimIdentity(READER);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::72"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                restarted1.acknowledgePermanentFailureAndRegister(READER, CARD_FR).registrationState);
            assertFalse(".policy-dirty should be deleted once sessionFile durably holds SIM A's pending record",
                dirtyFile.exists());
            assertTrue("SIM A must STILL be pending after SIM B recovery flushed .policy-dirty",
                restarted1.state().isCarrierPolicyUnknownFor(CARD_UK, READER));

            // 5. Cleanly shut down SIM B's live session and recreate controller a second time:
            // SIM A MUST STILL be blocked from ordinary register()!
            restarted1.shutdown();
            LocalVowifiController restarted2 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue(restarted2.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            bridge.nextSimIccid.set(CARD_UK);
            restarted2.observeSimIdentity(READER);
            int callsBeforeSimA = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> restarted2.register(READER, null));
            assertEquals("Recovering SIM B must NEVER discard SIM A's dirty holdoff guard",
                callsBeforeSimA, bridge.registerCalls.get());
        } finally {
            atomicBlockerDir.delete();
            dirtyFile.delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void okReplyValidationAndAttemptOwnedWalFinalization() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-ok-wal").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            // 1. ok:true missing "status" must fail cleanly and arm bounded cooldown (no permanent lockout)!
            bridge.nextRawRegisterResponse.set("{\"ok\":true}");
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            assertEquals("Statusless ok:true must enter bounded cooldown instead of REGISTERED",
                LocalVowifiController.RegistrationState.FAILED, ctrl.state().registrationState);
            assertTrue("Statusless ok:true must keep automatic recovery armed", ctrl.state().reconnecting);

            // 2. ok:true with mismatched attempt_id must ALSO fail cleanly and arm bounded cooldown!
            bridge.nextRawRegisterResponse.set(Json.obj(
                "ok", true,
                "attempt_id", 999_999L,
                "status", ProgrammableBridge.registeredStatus("2001:db8::81")
            ).toString());
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            assertEquals("Attempt-mismatched ok:true must enter bounded cooldown instead of REGISTERED",
                LocalVowifiController.RegistrationState.FAILED, ctrl.state().registrationState);
            assertTrue("Attempt-mismatched ok:true must keep automatic recovery armed", ctrl.state().reconnecting);

            // 3. Superseded attempt A returning ok:true after attempt B starts on the SAME ICCID
            // must NEVER clear attempt B's durable WAL pending guard!
            java.util.concurrent.CountDownLatch aEntered = new java.util.concurrent.CountDownLatch(1);
            java.util.concurrent.CountDownLatch releaseA = new java.util.concurrent.CountDownLatch(1);
            java.util.concurrent.CountDownLatch bEntered = new java.util.concurrent.CountDownLatch(1);
            java.util.concurrent.CountDownLatch releaseB = new java.util.concurrent.CountDownLatch(1);
            AtomicInteger seq = new AtomicInteger(0);
            UsbReaderArbiter.CoreBridgeClient raceBridge = new UsbReaderArbiter.CoreBridgeClient() {
                final AtomicLong hSeq = new AtomicLong(50L);
                @Override public long initRuntime(MddCoreBridge.ApduCallbacks a, MddCoreBridge.AudioCallbacks au,
                                                  MddCoreBridge.EventCallbacks ev, MddCoreBridge.DnsCallbacks d, String j) {
                    return hSeq.incrementAndGet();
                }
                @Override public int updateDnsServers(long h, String j) { return 0; }
                @Override public void destroyRuntime(long h) {}
                @Override public String simReadIdentity(long h) {
                    return Json.obj("ok", true, "iccid", CARD_UK, "imsi", "234330000000001",
                        "mcc", "234", "mnc", "33", "epdg_fqdn", "epdg.example.test").toString();
                }
                @Override public String esimListProfiles(long h) { return "{\"ok\":true}"; }
                @Override public String esimSetProfileState(long h, String i, boolean e) { return "{\"ok\":true}"; }
                @Override public String esimDeleteProfile(long h, String i) { return "{\"ok\":true}"; }
                @Override public String esimSetNickname(long h, String r) { return "{\"ok\":true}"; }
                @Override public String esimListNotifications(long h) { return "{\"ok\":true}"; }
                @Override public String esimReplayNotification(long h, String r) { return "{\"ok\":true}"; }
                @Override public String esimRemoveNotification(long h, long s) { return "{\"ok\":true}"; }
                @Override public String esimDownloadProfile(long h, String r) { return "{\"ok\":true}"; }
                @Override public String vowifiResolveCarrierCompat(String c) { return "{\"ok\":true}"; }
                @Override public String proxyTest(long h, String r) { return "{\"ok\":true}"; }
                @Override public String vowifiUnregister(long h) { return "{\"ok\":true}"; }
                @Override public String vowifiStatus(long h) { return "{\"state\":\"stopped\"}"; }
                @Override public String vowifiDial(long h, String c, String t) { return "{\"ok\":true}"; }
                @Override public String vowifiAnswer(long h, String c) { return "{\"ok\":true}"; }
                @Override public String vowifiReject(long h, String c) { return "{\"ok\":true}"; }
                @Override public String vowifiHangup(long h, String c) { return "{\"ok\":true}"; }
                @Override public String vowifiSendDtmf(long h, String c, String s, int d) { return "{\"ok\":true}"; }
                @Override public String vowifiSendSms(long h, String m, String r, String b) { return "{\"ok\":true}"; }
                @Override public int pushUplinkPcm(long h, int s, byte[] p, int l) { return l; }
                @Override public String vowifiRegister(long h, String cfgJson) {
                    int n = seq.incrementAndGet();
                    long aid = 0L;
                    try { aid = new JSONObject(cfgJson).optLong("attempt_id", 0L); } catch (Exception ignored) {}
                    if (n == 1) {
                        aEntered.countDown();
                        try { releaseA.await(5, java.util.concurrent.TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                        return Json.obj("ok", true, "attempt_id", aid,
                            "status", ProgrammableBridge.registeredStatus("2001:db8::91")).toString();
                    }
                    bEntered.countDown();
                    try { releaseB.await(5, java.util.concurrent.TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                    return Json.obj("ok", true, "attempt_id", aid,
                        "status", ProgrammableBridge.registeredStatus("2001:db8::92")).toString();
                }
            };
            File raceFile = new File(tmpDir, "race-session.json");
            try {
                LocalVowifiController raceCtrl = new LocalVowifiController(
                    null, arbiter, raceBridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, raceFile);
                AtomicReference<Throwable> errA = new AtomicReference<>();
                Thread tA = new Thread(() -> {
                    try { raceCtrl.register(READER, null); } catch (Throwable t) { errA.set(t); }
                });
                tA.start();
                assertTrue(aEntered.await(5, java.util.concurrent.TimeUnit.SECONDS));

                // Supersede A by reconciling & starting B on the same ICCID while A is still in flight
                AtomicReference<Throwable> errB = new AtomicReference<>();
                Thread tB = new Thread(() -> {
                    try { raceCtrl.acknowledgePermanentFailureAndRegister(READER, CARD_UK); } catch (Throwable t) { errB.set(t); }
                });
                tB.start();
                assertTrue(bEntered.await(5, java.util.concurrent.TimeUnit.SECONDS));

                // Release A first: A returns ok:true while B is still in flight!
                releaseA.countDown();
                tA.join(5_000);
                assertTrue("Superseded attempt A must throw SupersededAttemptException",
                    errA.get() instanceof LocalVowifiController.SupersededAttemptException);
                // B is STILL in flight -> live in-flight attempt guard is exposed separately from unresolved recovery!
                LocalVowifiController.State liveBState = raceCtrl.state();
                assertTrue("Superseded attempt A must NOT clear in-flight attempt B's live WAL guard",
                    liveBState.isInFlightGuardActiveFor(CARD_UK, READER));
                assertFalse("Healthy in-flight attempt B must NOT surface as Carrier Policy Unverified",
                    liveBState.isCarrierPolicyUnknownFor(CARD_UK, READER));
                LocalVowifiController crashReload = new LocalVowifiController(
                    null, arbiter, raceBridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, raceFile);
                assertTrue("Crash during explicit recovery B must keep B's durable intent/guard safely on disk",
                    crashReload.state().isCarrierPolicyUnknownFor(CARD_UK, READER) || crashReload.isDesiredRegistered());

                // Now let B complete cleanly -> WAL guard finalizes
                releaseB.countDown();
                tB.join(5_000);
                assertNull(errB.get());
                assertFalse("After attempt B completes cleanly, its WAL guard is finalized",
                    raceCtrl.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
                assertFalse(raceCtrl.state().isInFlightGuardActiveFor(CARD_UK, READER));
            } finally {
                raceFile.delete();
            }
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void explicitRecoveryPreservesGuardsOnFailedWriteAndMidSetupRestart() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-recover-atomic").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        File atomicBlockerDir = new File(tmpDir, "session.json.new");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            // Seed permanent 403 rejection on SIM A
            bridge.nextRegisterResponse.set(Json.obj(
                "ok", false,
                "error", "403 Forbidden",
                "sip_code", 403,
                "status", Json.obj("state", "failed", "code", "ims_403", "failed_layer", "ims_sip", "permanent_failure", true)
            ));
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            assertTrue(ctrl.state().isPermanentFailureFor(CARD_UK, READER));

            // 1. Block sessionFile atomic write during explicit recovery -> save throws BEFORE REGISTER!
            assertTrue(atomicBlockerDir.mkdir());
            int callsBeforeFailedRecover = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> ctrl.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Failed recovery save must not dispatch REGISTER", callsBeforeFailedRecover, bridge.registerCalls.get());

            // Restore storage in the SAME process: prior permanent guard MUST STILL block ordinary register()!
            assertTrue(atomicBlockerDir.delete());
            assertTrue("Failed recovery save must roll back in-memory permanent failure guard",
                ctrl.state().isPermanentFailureFor(CARD_UK, READER));
            assertThrows("Ordinary Start after failed recovery save must remain blocked",
                IOException.class, () -> ctrl.register(READER, null));
            assertEquals(callsBeforeFailedRecover, bridge.registerCalls.get());

            // 2. Restart between recovery admission and REGISTER dispatch (fail during initRuntime before pre-dispatch commit):
            // old permanent guard on disk MUST remain untouched with ZERO unguarded window!
            LocalVowifiController midSetupCtrl = new LocalVowifiController(
                null, arbiter, new UsbReaderArbiter.CoreBridgeClient() {
                    @Override public long initRuntime(MddCoreBridge.ApduCallbacks a, MddCoreBridge.AudioCallbacks au,
                                                      MddCoreBridge.EventCallbacks ev, MddCoreBridge.DnsCallbacks d, String j) {
                        if (ev != null) return 0L; // Fail active runtime init right after recovery admission!
                        return 101L; // Allow side-effect-free SIM observe handle
                    }
                    @Override public int updateDnsServers(long h, String j) { return 0; }
                    @Override public void destroyRuntime(long h) {}
                    @Override public String simReadIdentity(long h) {
                        return Json.obj("ok", true, "iccid", CARD_UK, "imsi", "234330000000001",
                            "mcc", "234", "mnc", "33", "epdg_fqdn", "epdg.example.test").toString();
                    }
                    @Override public String esimListProfiles(long h) { return "{\"ok\":true}"; }
                    @Override public String esimSetProfileState(long h, String i, boolean e) { return "{\"ok\":true}"; }
                    @Override public String esimDeleteProfile(long h, String i) { return "{\"ok\":true}"; }
                    @Override public String esimSetNickname(long h, String r) { return "{\"ok\":true}"; }
                    @Override public String esimListNotifications(long h) { return "{\"ok\":true}"; }
                    @Override public String esimReplayNotification(long h, String r) { return "{\"ok\":true}"; }
                    @Override public String esimRemoveNotification(long h, long s) { return "{\"ok\":true}"; }
                    @Override public String esimDownloadProfile(long h, String r) { return "{\"ok\":true}"; }
                    @Override public String vowifiResolveCarrierCompat(String c) { return "{\"ok\":true}"; }
                    @Override public String proxyTest(long h, String r) { return "{\"ok\":true}"; }
                    @Override public String vowifiRegister(long h, String c) { throw new AssertionError("must not dispatch"); }
                    @Override public String vowifiUnregister(long h) { return "{\"ok\":true}"; }
                    @Override public String vowifiStatus(long h) { return "{\"state\":\"stopped\"}"; }
                    @Override public String vowifiDial(long h, String c, String t) { return "{\"ok\":true}"; }
                    @Override public String vowifiAnswer(long h, String c) { return "{\"ok\":true}"; }
                    @Override public String vowifiReject(long h, String c) { return "{\"ok\":true}"; }
                    @Override public String vowifiHangup(long h, String c) { return "{\"ok\":true}"; }
                    @Override public String vowifiSendDtmf(long h, String c, String s, int d) { return "{\"ok\":true}"; }
                    @Override public String vowifiSendSms(long h, String m, String r, String b) { return "{\"ok\":true}"; }
                    @Override public int pushUplinkPcm(long h, int s, byte[] p, int l) { return l; }
                }, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertThrows(IOException.class, () -> midSetupCtrl.acknowledgePermanentFailureAndRegister(READER, CARD_UK));

            // Simulate process restart right after that interrupted recovery admission:
            LocalVowifiController afterRestart = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue("Permanent guard on disk must survive interrupted recovery before dispatch",
                afterRestart.state().isPermanentFailureFor(CARD_UK, READER));
            int callsAfterRestart = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> afterRestart.register(READER, null));
            assertEquals(callsAfterRestart, bridge.registerCalls.get());
        } finally {
            atomicBlockerDir.delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void truncatedDirtyMarkerDeadlineStaysBlockedOnRestart() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-dirty-trunc").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        File dirtyFile = new File(tmpDir, "session.json.policy-dirty");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();

            // Write a dirty marker originally encoding a 1-hour Retry-After deadline, truncated right
            // inside the epoch-ms deadline (missing trailing digits, crc32, and newline)
            long oneHourDeadline = scheduler.nowMs() + 3_600_000L;
            String fullUntilStr = String.valueOf(oneHourDeadline);
            String truncated = "dirty:holdoff:card:" + CARD_UK + "|until="
                + fullUntilStr.substring(0, Math.max(1, fullUntilStr.length() - 2));
            Files.write(dirtyFile.toPath(), truncated.getBytes(java.nio.charset.StandardCharsets.UTF_8));

            LocalVowifiController restarted = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue("Truncated dirty marker must trigger fail-closed carrierPolicyUnknown",
                restarted.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertTrue("Truncated dirty marker must set globalPolicyUnknown", restarted.state().globalPolicyUnknown);

            // Both ordinary register AND immediate explicit recovery MUST be blocked with 0 REGISTER calls!
            int callsBefore = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> restarted.register(READER, null));
            assertThrows("Truncated holdoff marker must block immediate explicit recovery",
                IOException.class,
                () -> restarted.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Zero REGISTER calls allowed immediately on truncated marker",
                callsBefore, bridge.registerCalls.get());

            // Advance 5 minutes (still inside original 1-hour Retry-After!) -> MUST STILL dispatch 0 REGISTER calls!
            scheduler.advanceBy(300_000L);
            assertThrows("Explicit recovery after 5 minutes must STILL be blocked when a 1-hour holdoff record was torn",
                IOException.class,
                () -> restarted.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Zero REGISTER calls allowed after 5 minutes on torn 1-hour holdoff marker",
                callsBefore, bridge.registerCalls.get());
            assertTrue("Corrupt dirty marker must NOT be deleted while deadline is unrecoverable", dirtyFile.exists());

            // Even after 25 hours, a torn marker whose Retry-After deadline cannot be recovered stays fail-closed!
            scheduler.advanceBy(25L * 60L * 60L * 1000L);
            assertThrows("Unrecoverable torn marker must keep admission blocked until deadline can be recovered",
                IOException.class,
                () -> restarted.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals(callsBefore, bridge.registerCalls.get());
            assertTrue(dirtyFile.exists());

            // Once an intact CRC32-checked 1-hour holdoff record is recovered on disk (relative to current clock),
            // verify the exact 1-hour deadline is enforced (0 REGISTER calls at +5m) and succeeds after expiry!
            long recoveredDeadline = scheduler.nowMs() + 3_600_000L;
            String body = "dirty:holdoff:card:" + CARD_UK + "|until=" + recoveredDeadline;
            java.util.zip.CRC32 crc = new java.util.zip.CRC32();
            crc.update(body.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            String intactRecord = body + "|crc32=" + String.format(java.util.Locale.ROOT, "%08x", crc.getValue()) + "\n";
            Files.write(dirtyFile.toPath(), intactRecord.getBytes(java.nio.charset.StandardCharsets.UTF_8));

            LocalVowifiController recovered = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            scheduler.advanceBy(300_000L); // +5m, 55m remaining
            assertThrows("Recovered 1-hour holdoff must still block explicit recovery at +5m",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> recovered.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals(callsBefore, bridge.registerCalls.get());

            scheduler.advanceBy(3_301_000L); // >1h elapsed
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::95"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                recovered.acknowledgePermanentFailureAndRegister(READER, CARD_UK).registrationState);
            assertFalse(dirtyFile.exists());
        } finally {
            dirtyFile.delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void combinedPermanentAndRetryAfterCommitsAtomicallyInSingleWrite() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-perm-holdoff").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        File firstImageFile = new File(tmpDir, "first-post-jni-image.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            // Capture ONLY durable session.json writes occurring AFTER JNI vowifiRegister returns!
            final List<String> postJniDurableImages = new ArrayList<>();
            bridge.onRegisterHook.set(() -> ctrl.onSessionWrittenHook = postJniDurableImages::add);

            // Return BOTH permanent_failure=true AND retry_after_ms=120s in one carrier rejection
            bridge.nextRegisterResponse.set(Json.obj(
                "ok", false,
                "error", "403 Forbidden (Retry-After 120s)",
                "sip_code", 403,
                "status", Json.obj(
                    "state", "failed",
                    "code", "ims_403",
                    "failed_layer", "ims_sip",
                    "permanent_failure", true,
                    "retry_after_ms", 120_000L
                )
            ));
            assertThrows(IOException.class, () -> ctrl.register(READER, null));
            assertEquals("Combined permanent + Retry-After outcome must commit in ONE single durable write",
                1, postJniDurableImages.size());

            // Persist the VERY FIRST durable post-JNI image into an isolated file and reload a fresh
            // controller from THAT image alone (proving a crash immediately after the first write loses nothing!).
            Files.write(firstImageFile.toPath(), postJniDurableImages.get(0).getBytes(java.nio.charset.StandardCharsets.UTF_8));
            LocalVowifiController firstImageReload = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, firstImageFile);
            assertFalse("First durable image must already finalize the attempt WAL guard",
                firstImageReload.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertTrue("First durable image must already persist permanent rejection latch",
                firstImageReload.state().isPermanentFailureFor(CARD_UK, READER));
            assertFalse("First durable image must already clear desired_registered intent",
                firstImageReload.isDesiredRegistered());

            int callsBefore = bridge.registerCalls.get();
            // Inside 120s: explicit recovery defers with CarrierHoldoffException (0 REGISTER calls)
            assertThrows("First durable image must already persist the 120s Retry-After deadline",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> firstImageReload.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals(callsBefore, bridge.registerCalls.get());

            // Advance past 120s: ordinary register() MUST STILL be blocked by permanent latch!
            scheduler.advanceBy(121_000L);
            assertThrows(IOException.class, () -> firstImageReload.register(READER, null));
            assertEquals("Permanent latch from first durable image must block ordinary register after holdoff expires",
                callsBefore, bridge.registerCalls.get());
        } finally {
            firstImageFile.delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void postJniReplyBeforeTerminalReductionDoesNotExposeFalseRecoveryAction() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-post-reply-guide").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);

            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::99"));
            AtomicReference<com.lovitus.mddagent.ui.common.CardLifecycleGuide.GuideModel> midGuide = new AtomicReference<>();
            AtomicReference<LocalVowifiController.State> midState = new AtomicReference<>();
            ctrl.beforeTerminalReduceHook = () -> {
                LocalVowifiController.State st = ctrl.state();
                midState.set(st);
                com.lovitus.mddagent.ui.common.CardLifecycleGuide.Input in = new com.lovitus.mddagent.ui.common.CardLifecycleGuide.Input();
                in.readerKey = READER;
                in.readerSnapshot = arbiter.snapshot(READER);
                in.observedSim = ctrl.simForReader(READER);
                in.vowifiState = st;
                midGuide.set(com.lovitus.mddagent.ui.common.CardLifecycleGuide.deriveForReader(in, false));
            };

            LocalVowifiController.State done = ctrl.register(READER, null);
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, done.registrationState);
            assertNotNull("Hook must have observed post-JNI pre-reduction state", midState.get());
            assertFalse("Post-JNI pre-reduction state must NOT report carrierPolicyUnknown",
                midState.get().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertTrue("Post-JNI pre-reduction state must still expose live in-flight guard",
                midState.get().isInFlightGuardActiveFor(CARD_UK, READER));
            assertNotNull(midGuide.get());
            assertEquals("Guide between JNI reply and terminal reduction must stay BUSY, not ERR recovery",
                com.lovitus.mddagent.ui.common.CardLifecycleGuide.Tone.BUSY, midGuide.get().tone);
            assertEquals(com.lovitus.mddagent.ui.common.CardLifecycleGuide.ActionId.STOP_VOWIFI,
                midGuide.get().primaryAction.id);
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void largeValidSessionReloadsAndUnreadableSessionCannotBeOverwrittenByOtherCardRecovery() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-session-bounds").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();

            // 1. Valid session > 16 KiB (e.g. ~22 KiB of policy entries including SIM A's unexpired 1-hour holdoff)
            // MUST load cleanly on restart (consistent 256 KiB read/write limit)!
            long simAHoldoffUntil = scheduler.nowMs() + 3_600_000L;
            JSONObject largeValid = new JSONObject();
            largeValid.put("desired_registered", false);
            largeValid.put("reader_key", "");
            largeValid.put("desired_card_id", "");
            JSONObject holdoffs = new JSONObject();
            holdoffs.put(LocalVowifiController.cardPolicyKey(CARD_UK, READER), simAHoldoffUntil);
            JSONObject perms = new JSONObject();
            StringBuilder pad = new StringBuilder();
            for (int i = 0; i < 400; i++) pad.append("x");
            for (int i = 0; i < 50; i++) {
                perms.put("card:8900000000000000" + String.format(java.util.Locale.ROOT, "%03d", i),
                    Json.obj("code", "ims_403", "detail", pad.toString(), "sip_code", 403));
            }
            largeValid.put("carrier_holdoffs", holdoffs);
            largeValid.put("permanent_failures", perms);
            byte[] largeValidBytes = largeValid.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8);
            assertTrue("Fixture must exceed legacy 16 KiB limit", largeValidBytes.length > 20 * 1024);
            Files.write(sessionFile.toPath(), largeValidBytes);

            LocalVowifiController reloadedLarge = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertFalse("Valid >16 KiB session within 256 KiB bound must load cleanly",
                reloadedLarge.state().policyStorageUnrecoverable);
            int callsBeforeHoldoff = bridge.registerCalls.get();
            assertThrows("SIM A's 1-hour holdoff from >16 KiB session must remain enforced",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> reloadedLarge.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals(callsBeforeHoldoff, bridge.registerCalls.get());

            // 2. Unreadable / oversized (> MAX_SESSION_FILE_BYTES) session containing SIM A's holdoff:
            // recovering SIM B MUST fail closed, dispatch 0 REGISTER calls, and NEVER overwrite sessionFile!
            StringBuilder oversized = new StringBuilder(LocalVowifiController.MAX_SESSION_FILE_BYTES + 1024);
            oversized.append("{\"carrier_holdoffs\":{\"card:").append(CARD_UK).append("\":").append(simAHoldoffUntil).append("},\"pad\":\"");
            while (oversized.length() < LocalVowifiController.MAX_SESSION_FILE_BYTES + 512) {
                oversized.append('z');
            }
            oversized.append("\"}");
            byte[] oversizedBytes = oversized.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8);
            Files.write(sessionFile.toPath(), oversizedBytes);

            LocalVowifiController unreadableCtrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue("Unreadable/oversized session must expose policyStorageUnrecoverable",
                unreadableCtrl.state().policyStorageUnrecoverable);

            bridge.nextSimIccid.set(CARD_FR);
            unreadableCtrl.observeSimIdentity(READER);
            int callsBeforeSimB = bridge.registerCalls.get();
            assertThrows("Recovering SIM B must NEVER overwrite an unreadable session containing SIM A's policy",
                IOException.class,
                () -> unreadableCtrl.acknowledgePermanentFailureAndRegister(READER, CARD_FR));
            assertEquals(callsBeforeSimB, bridge.registerCalls.get());
            assertEquals("Original unreadable sessionFile must remain intact on disk until restored",
                oversizedBytes.length, Files.readAllBytes(sessionFile.toPath()).length);
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void malformedPolicyFieldTypesFailClosedWithoutOverwritingOriginalBytes() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-malformed-policy").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();
            long simADeadline = scheduler.nowMs() + 3_600_000L;

            // 1. carrier_holdoffs as an ARRAY (wrong JSON type) containing SIM A's record:
            // must NOT silently load as healthy empty map!
            String wrongTypeJson = "{\"desired_registered\":false,\"carrier_holdoffs\":[{\"card:" + CARD_UK + "\":" + simADeadline + "}]}";
            byte[] wrongTypeBytes = wrongTypeJson.getBytes(java.nio.charset.StandardCharsets.UTF_8);
            Files.write(sessionFile.toPath(), wrongTypeBytes);

            LocalVowifiController ctrl1 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue("Wrong-type carrier_holdoffs must route to policyStorageUnrecoverable",
                ctrl1.state().policyStorageUnrecoverable);
            assertFalse(ctrl1.isSessionFileHealthy());
            int callsBefore = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> ctrl1.register(READER, null));
            assertThrows(IOException.class, () -> ctrl1.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Zero REGISTER calls allowed on malformed carrier_holdoffs",
                callsBefore, bridge.registerCalls.get());
            assertEquals("Original malformed sessionFile bytes must be preserved untouched",
                wrongTypeJson, new String(Files.readAllBytes(sessionFile.toPath()), java.nio.charset.StandardCharsets.UTF_8));

            // 2. Non-numeric / negative deadline inside carrier_holdoffs object -> must ALSO fail closed!
            String badDeadlineJson = "{\"desired_registered\":false,\"carrier_holdoffs\":{\"card:" + CARD_UK + "\":\"not-a-number\"}}";
            Files.write(sessionFile.toPath(), badDeadlineJson.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            LocalVowifiController ctrl2 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue(ctrl2.state().policyStorageUnrecoverable);
            assertThrows(IOException.class, () -> ctrl2.register(READER, null));
            assertEquals(callsBefore, bridge.registerCalls.get());
            assertEquals(badDeadlineJson, new String(Files.readAllBytes(sessionFile.toPath()), java.nio.charset.StandardCharsets.UTF_8));

            // 3. Noncanonical key with trailing space ("card:<ICCID> ") -> must NOT pass validation and miss lookup!
            String trailingSpaceJson = "{\"desired_registered\":false,\"carrier_holdoffs\":{\"card:" + CARD_UK + " \":" + simADeadline + "}}";
            Files.write(sessionFile.toPath(), trailingSpaceJson.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            LocalVowifiController ctrl3 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue("Noncanonical trailing-space policy key must fail closed",
                ctrl3.state().policyStorageUnrecoverable);
            assertThrows(IOException.class, () -> ctrl3.register(READER, null));
            assertThrows(IOException.class, () -> ctrl3.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Zero REGISTER calls allowed on noncanonical trailing-space holdoff key",
                callsBefore, bridge.registerCalls.get());
            assertEquals(trailingSpaceJson, new String(Files.readAllBytes(sessionFile.toPath()), java.nio.charset.StandardCharsets.UTF_8));
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void dirtyMarkerCompactsBoundedlyWhenCrossingMaxSizeThroughFallbackWriter() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-dirty-compact").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        File dirtyFile = new File(tmpDir, "session.json.policy-dirty");
        File incompleteFile = new File(tmpDir, "session.json.policy-incomplete");
        File atomicBlockerDir = new File(tmpDir, "session.json.new");
        File dirtyBlockerDir = new File(tmpDir, "session.json.policy-dirty.new");
        final String CARD_C = "8933000000000000009";
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();

            // 0. Seed a clean, already-persisted 60s holdoff for unrelated SIM C in session.json!
            long simCDeadline = scheduler.nowMs() + 60_000L;
            JSONObject initialSession = new JSONObject();
            initialSession.put("desired_registered", false);
            initialSession.put("reader_key", "");
            initialSession.put("desired_card_id", "");
            initialSession.put("carrier_holdoffs", Json.obj(
                LocalVowifiController.cardPolicyKey(CARD_C, READER), simCDeadline
            ));
            Files.write(sessionFile.toPath(), initialSession.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8));

            // 1. Register SIM A cleanly first (session.json retains SIM C's clean 60s holdoff!)
            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::a1"));
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                ctrl.register(READER, null).registrationState);

            // 2. Seed a valid CRC32-checked .policy-dirty just below MAX_SESSION_FILE_BYTES (256 KiB)
            // holding an unexpired 1-hour deadline for SIM B (CARD_FR) repeated many times!
            long simBDeadline = scheduler.nowMs() + 3_600_000L;
            String bodyB = "dirty:holdoff:card:" + CARD_FR + "|until=" + simBDeadline;
            java.util.zip.CRC32 crc = new java.util.zip.CRC32();
            crc.update(bodyB.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            String lineB = bodyB + "|crc32=" + String.format(java.util.Locale.ROOT, "%08x", crc.getValue()) + "\n";
            StringBuilder seeded = new StringBuilder(LocalVowifiController.MAX_SESSION_FILE_BYTES);
            while (seeded.length() + lineB.length() <= LocalVowifiController.MAX_SESSION_FILE_BYTES - 20) {
                seeded.append(lineB);
            }
            byte[] seededDirtyBytes = seeded.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8);
            Files.write(dirtyFile.toPath(), seededDirtyBytes);
            assertTrue("Seeded dirty marker must sit just below MAX_SESSION_FILE_BYTES",
                dirtyFile.length() > LocalVowifiController.MAX_SESSION_FILE_BYTES - 200
                    && dirtyFile.length() <= LocalVowifiController.MAX_SESSION_FILE_BYTES);

            // 3. Force session.json write failure (directory at session.json.new) and deliver a 120s Retry-After
            // for SIM A through the REAL fallback writer, crossing the 256 KiB boundary!
            assertTrue(atomicBlockerDir.mkdir());
            bridge.nextStatusResponse.set(Json.obj(
                "state", "failed",
                "code", "ims_503",
                "failed_layer", "ims_sip",
                "failure_detail", "503 Retry-After",
                "tunnel_ready", false,
                "ims_registered", false,
                "retry_after_ms", 120_000L
            ));
            ctrl.refreshStatus();
            assertTrue("Fallback writer must compact .policy-dirty within MAX_SESSION_FILE_BYTES",
                dirtyFile.exists() && dirtyFile.length() <= LocalVowifiController.MAX_SESSION_FILE_BYTES);
            assertFalse("Incomplete guard must be cleared after compaction succeeded", incompleteFile.exists());

            // 4. Remove blocker and restart: controller MUST load cleanly (NOT unrecoverable!),
            // enforce BOTH SIM A's 120s holdoff AND SIM B's 1-hour holdoff, AND NOT mark clean SIM C pending!
            assertTrue(atomicBlockerDir.delete());
            LocalVowifiController restarted = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertFalse("Compacted .policy-dirty must load cleanly without global unrecoverable lock",
                restarted.state().policyStorageUnrecoverable);
            assertTrue(restarted.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertTrue(restarted.state().isCarrierPolicyUnknownFor(CARD_FR, READER));
            assertFalse("Unrelated clean SIM C with session.json holdoff must NOT become pending after compaction",
                restarted.state().isCarrierPolicyUnknownFor(CARD_C, READER));

            int callsBefore = bridge.registerCalls.get();
            assertThrows("SIM A's 120s deadline must survive compaction",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> restarted.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            bridge.nextSimIccid.set(CARD_FR);
            restarted.observeSimIdentity(READER);
            assertThrows("SIM B's 1-hour deadline must survive compaction",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> restarted.acknowledgePermanentFailureAndRegister(READER, CARD_FR));
            assertEquals(callsBefore, bridge.registerCalls.get());

            // Verify unrelated SIM C's clean 60s holdoff expires normally and allows ordinary register() without recovery!
            bridge.nextSimIccid.set(CARD_C);
            restarted.observeSimIdentity(READER);
            assertThrows("SIM C still respects its 60s session.json holdoff before expiry",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> restarted.register(READER, null));
            scheduler.advanceBy(61_000L);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::c1"));
            assertEquals("Clean SIM C must register normally after its 60s holdoff expires without explicit recovery",
                LocalVowifiController.RegistrationState.REGISTERED,
                restarted.register(READER, null).registrationState);

            // 5a. Compaction blocked while .policy-slot IS writable (even when .policy-incomplete deletion fails,
            // simulating crash after .policy-slot write and before .policy-incomplete delete):
            // .policy-slot embeds the shared txId + 120s Retry-After, so restart reconciles .policy-incomplete
            // cleanly via .policy-slot's txId WITHOUT bricking unrelated cards, while enforcing SIM A's 120s holdoff!
            File slotFile = new File(tmpDir, sessionFile.getName() + ".policy-slot");
            final java.util.function.Predicate<File> refuseIncompleteDelete =
                f -> !f.getName().endsWith(".policy-incomplete") && f.delete();
            scheduler.advanceBy(61_000L); // clear SIM A's earlier 120s holdoff so we can register SIM A cleanly
            LocalVowifiController slotFallbackCtrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile, refuseIncompleteDelete);
            bridge.nextSimIccid.set(CARD_UK);
            slotFallbackCtrl.observeSimIdentity(READER);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::a2"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                slotFallbackCtrl.acknowledgePermanentFailureAndRegister(READER, CARD_UK).registrationState);
            Files.write(dirtyFile.toPath(), seededDirtyBytes);
            assertTrue(atomicBlockerDir.mkdir());
            assertTrue(dirtyBlockerDir.mkdir());
            slotFallbackCtrl.refreshStatus();
            assertTrue("Simulated undeletable .policy-incomplete remains on disk", incompleteFile.exists());
            assertFalse("Live controller must NOT lock out when .policy-slot durably recorded the shared txId",
                slotFallbackCtrl.state().policyStorageUnrecoverable);
            assertTrue(atomicBlockerDir.delete());
            assertTrue(dirtyBlockerDir.delete());

            LocalVowifiController afterSlotFallback = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile);
            assertFalse("Matched .policy-incomplete via .policy-slot shared txId must NOT brick storage",
                afterSlotFallback.state().policyStorageUnrecoverable);
            assertFalse("Matched .policy-incomplete must be cleaned up on restart once deletable",
                incompleteFile.exists());
            assertTrue("SIM A must remain carrier-policy-unknown via .policy-slot",
                afterSlotFallback.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            int callsBeforeSlotHold = bridge.registerCalls.get();
            assertThrows("SIM A's 120s Retry-After from .policy-slot must still block explicit recovery",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> afterSlotFallback.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals(callsBeforeSlotHold, bridge.registerCalls.get());

            // 5b. Failed compaction AND unwritable .policy-slot: BOTH .policy-dirty AND .policy-slot fail while
            // .policy-incomplete WAS written on disk -> unmatched .policy-incomplete MUST lock storage fail-closed!
            scheduler.advanceBy(121_000L);
            bridge.nextSimIccid.set(CARD_UK);
            afterSlotFallback.observeSimIdentity(READER);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::a2b"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                afterSlotFallback.acknowledgePermanentFailureAndRegister(READER, CARD_UK).registrationState);
            Files.write(dirtyFile.toPath(), seededDirtyBytes);
            assertTrue(atomicBlockerDir.mkdir());
            assertTrue(dirtyBlockerDir.mkdir());
            assertTrue(slotFile.setWritable(false));
            try {
                afterSlotFallback.refreshStatus();
                assertTrue("Unmatched .policy-incomplete must remain on disk when BOTH compaction and .policy-slot fail",
                    incompleteFile.exists());
                assertTrue("Live controller must lock fail-closed when both fallbacks fail",
                    afterSlotFallback.state().policyStorageUnrecoverable);
            } finally {
                slotFile.setWritable(true);
                atomicBlockerDir.delete();
                dirtyBlockerDir.delete();
            }

            LocalVowifiController afterFailedCompaction = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            assertTrue("Restart after unmatched .policy-incomplete must stay locked fail-closed",
                afterFailedCompaction.state().policyStorageUnrecoverable);
            int callsBeforeFailedCompact = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> afterFailedCompaction.register(READER, null));
            assertThrows(IOException.class, () -> afterFailedCompaction.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Zero REGISTER calls allowed after failed compaction + failed slot fallback",
                callsBeforeFailedCompact, bridge.registerCalls.get());

            // 5c. Read-only directory after SIM A is REGISTERED: session.json replacement, .policy-incomplete
            // creation, AND .policy-dirty compaction ALL fail simultaneously -> pre-allocated in-place
            // .policy-slot MUST still durably persist SIM A's 120s Retry-After across SIGKILL + restart!
            assertTrue(incompleteFile.delete());
            assertTrue(dirtyFile.delete());
            assertTrue(sessionFile.delete());
            slotFile.delete();
            LocalVowifiController roCtrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::a3"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                roCtrl.register(READER, null).registrationState);
            assertTrue("Pre-allocated 4 KiB .policy-slot must exist once registered",
                slotFile.exists() && slotFile.length() == 4096L);
            Files.write(dirtyFile.toPath(), seededDirtyBytes);
            assertTrue(tmpDir.setWritable(false));
            try {
                roCtrl.refreshStatus();
                assertFalse("Read-only directory must refuse creating .policy-incomplete", incompleteFile.exists());
                assertFalse("In-memory controller must mark session unhealthy after in-place slot fallback",
                    roCtrl.isSessionFileHealthy());
                assertTrue("CARD_UK must be marked pending via in-place .policy-slot fallback",
                    roCtrl.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            } finally {
                assertTrue(tmpDir.setWritable(true));
            }
            // Simulate Android SIGKILL (drop roCtrl without shutdown()) and restart onto recovered filesystem:
            LocalVowifiController afterReadOnlyRestart = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler, sessionFile);
            LocalVowifiController.Overrides curRo = afterReadOnlyRestart.getOverrides();
            afterReadOnlyRestart.saveOverridesChecked(new LocalVowifiController.Overrides(
                curRo.epdgAddress, curRo.pcscf, curRo.imsApn, curRo.pani, curRo.codec,
                true, curRo.idrMode, curRo.pdnFamily, curRo.sipNetwork, curRo.userAgent,
                curRo.userEqualsPhone, curRo.presetId
            ));
            assertFalse("In-place .policy-slot must keep SIM A pending without bricking storage",
                afterReadOnlyRestart.state().policyStorageUnrecoverable);
            assertTrue("In-place .policy-slot must keep SIM A policy-unknown across SIGKILL + restart",
                afterReadOnlyRestart.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertFalse("Persisted desired_registered must be cleared for SIM A after unpersisted Retry-After",
                afterReadOnlyRestart.state().desiredRegistered);
            int callsBeforeRo = bridge.registerCalls.get();
            afterReadOnlyRestart.onLocalReaderAvailable(READER);
            assertThrows("Ordinary register() must stay blocked during Retry-After",
                IOException.class, () -> afterReadOnlyRestart.register(READER, null));
            assertThrows("Even explicit card-verified recovery must honor the 120s Retry-After from .policy-slot",
                LocalVowifiController.CarrierHoldoffException.class,
                () -> afterReadOnlyRestart.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals("Zero REGISTER calls allowed during .policy-slot Retry-After window after SIGKILL",
                callsBeforeRo, bridge.registerCalls.get());
            scheduler.advanceBy(121_000L);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::a4"));
            assertEquals("Once 120s Retry-After expires, explicit verified recovery succeeds and cleans .policy-slot",
                LocalVowifiController.RegistrationState.REGISTERED,
                afterReadOnlyRestart.acknowledgePermanentFailureAndRegister(READER, CARD_UK).registrationState);

            // 5d. When BOTH tmpDir AND .policy-slot are unwritable simultaneously, live controller locks fail-closed!
            assertTrue(slotFile.setWritable(false));
            assertTrue(tmpDir.setWritable(false));
            try {
                afterReadOnlyRestart.refreshStatus();
                assertTrue("In-memory controller must immediately lock when ALL persistence paths including .policy-slot fail",
                    afterReadOnlyRestart.state().policyStorageUnrecoverable);
                int callsWhileFullyLocked = bridge.registerCalls.get();
                assertThrows(IOException.class, () -> afterReadOnlyRestart.register(READER, null));
                assertThrows(IOException.class, () -> afterReadOnlyRestart.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
                assertEquals("Zero REGISTER calls allowed when every persistence path failed",
                    callsWhileFullyLocked, bridge.registerCalls.get());
            } finally {
                tmpDir.setWritable(true);
                slotFile.setWritable(true);
            }
        } finally {
            tmpDir.setWritable(true);
            File slotCleanup = new File(tmpDir, sessionFile.getName() + ".policy-slot");
            slotCleanup.setWritable(true);
            slotCleanup.delete();
            dirtyBlockerDir.delete();
            atomicBlockerDir.delete();
            incompleteFile.delete();
            dirtyFile.delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void incompleteGuardSharedTxClearsMatchedAndLocksUnmatchedAcrossCrashAndFailedDelete() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-incomplete-tx").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        File dirtyFile = new File(tmpDir, "session.json.policy-dirty");
        File incompleteFile = new File(tmpDir, "session.json.policy-incomplete");
        File atomicBlockerDir = new File(tmpDir, "session.json.new");
        final java.util.function.Predicate<File> refuseIncompleteDelete =
            f -> !f.getName().endsWith(".policy-incomplete") && f.delete();
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();

            // Part A: Crash AFTER .policy-dirty records the outcome + shared txId and BEFORE .policy-incomplete
            // is deleted (simulated via refuseIncompleteDelete on the crashing instance, normal File::delete on restart).
            LocalVowifiController ctrlA1 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile, refuseIncompleteDelete);
            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::d1"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                ctrlA1.register(READER, null).registrationState);

            assertTrue(atomicBlockerDir.mkdir());
            bridge.nextStatusResponse.set(Json.obj(
                "state", "failed",
                "code", "ims_503",
                "failed_layer", "ims_sip",
                "failure_detail", "503 Retry-After",
                "tunnel_ready", false,
                "ims_registered", false,
                "retry_after_ms", 120_000L
            ));
            ctrlA1.refreshStatus();
            assertTrue(".policy-dirty must exist with shared tx and session stx", dirtyFile.exists());
            assertTrue(".policy-incomplete remains on disk simulating crash before cleanup", incompleteFile.exists());
            assertFalse("Live controller must NOT lock out when .policy-dirty succeeded",
                ctrlA1.state().policyStorageUnrecoverable);
            assertTrue(atomicBlockerDir.delete());

            LocalVowifiController ctrlA2 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile);
            assertFalse("Matched .policy-incomplete must NOT lock out all SIMs on restart",
                ctrlA2.state().policyStorageUnrecoverable);
            assertFalse("Startup must delete matched .policy-incomplete once deletion succeeds",
                incompleteFile.exists());
            assertTrue("SIM A remains pending with its 120s Retry-After holdoff",
                ctrlA2.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertFalse("Healthy SIM B remains unaffected",
                ctrlA2.state().isCarrierPolicyUnknownFor(CARD_FR, READER));
            int callsBeforeSimAHoldoff = bridge.registerCalls.get();
            assertThrows(LocalVowifiController.CarrierHoldoffException.class,
                () -> ctrlA2.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals(callsBeforeSimAHoldoff, bridge.registerCalls.get());
            bridge.nextSimIccid.set(CARD_FR);
            ctrlA2.observeSimIdentity(READER);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::d2"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                ctrlA2.register(READER, null).registrationState);
            ctrlA2.shutdown();

            // Part B: Persistent .policy-incomplete delete failure across TWO restarts, even AFTER .policy-dirty
            // is flushed into session.json (committed_guard_txs) and deleted!
            assertTrue(sessionFile.delete());
            assertFalse(dirtyFile.exists());
            assertFalse(incompleteFile.exists());

            LocalVowifiController ctrlB1 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile, refuseIncompleteDelete);
            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::e1"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                ctrlB1.register(READER, null).registrationState);

            assertTrue(atomicBlockerDir.mkdir());
            ctrlB1.refreshStatus(); // 120s Retry-After written to .policy-dirty; .policy-incomplete stays on disk
            assertTrue(dirtyFile.exists());
            assertTrue(incompleteFile.exists());
            assertTrue(atomicBlockerDir.delete());

            // First restart (delete of .policy-incomplete STILL fails!)
            LocalVowifiController ctrlB2 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile, refuseIncompleteDelete);
            assertFalse("Matched guard must NOT lock out even when delete fails on first restart",
                ctrlB2.state().policyStorageUnrecoverable);
            assertTrue("Simulated undeletable .policy-incomplete still exists", incompleteFile.exists());

            // Register healthy SIM B -> flushes committed_guard_txs into session.json and deletes .policy-dirty!
            bridge.nextSimIccid.set(CARD_FR);
            ctrlB2.observeSimIdentity(READER);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::e2"));
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,
                ctrlB2.register(READER, null).registrationState);
            assertFalse(".policy-dirty must be deleted after session.json flush", dirtyFile.exists());
            assertTrue(".policy-incomplete STILL survives because fileDeleter refused deleting it",
                incompleteFile.exists());
            ctrlB2.shutdown();

            // Second restart (now .policy-dirty is GONE, while .policy-incomplete STILL sits on disk!):
            // session.json's committed_guard_txs MUST keep matching that txId so restart stays healthy!
            LocalVowifiController ctrlB3 = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile, refuseIncompleteDelete);
            assertFalse("Persisted committed_guard_txs must keep matched .policy-incomplete non-blocking after .policy-dirty is deleted",
                ctrlB3.state().policyStorageUnrecoverable);
            assertTrue("SIM A stays pending with its 120s holdoff enforced",
                ctrlB3.state().isCarrierPolicyUnknownFor(CARD_UK, READER));
            assertFalse("SIM B stays healthy",
                ctrlB3.state().isCarrierPolicyUnknownFor(CARD_FR, READER));
            bridge.nextSimIccid.set(CARD_UK);
            ctrlB3.observeSimIdentity(READER);
            int callsBeforeHoldB = bridge.registerCalls.get();
            assertThrows(LocalVowifiController.CarrierHoldoffException.class,
                () -> ctrlB3.acknowledgePermanentFailureAndRegister(READER, CARD_UK));
            assertEquals(callsBeforeHoldB, bridge.registerCalls.get());
            ctrlB3.shutdown();

            // Part C: Unmatched .policy-incomplete txId (e.g. crash BEFORE .policy-dirty write completed)
            // MUST fail closed with policyStorageUnrecoverable == true and 0 REGISTER calls!
            String unmatchedTx = "0123456789abcdef0123456789abcdef";
            String unmatchedBody = "incomplete:holdoff:card:" + CARD_UK + "|tx=" + unmatchedTx;
            java.util.zip.CRC32 crc = new java.util.zip.CRC32();
            crc.update(unmatchedBody.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            String unmatchedRecord = unmatchedBody + "|crc32="
                + String.format(java.util.Locale.ROOT, "%08x", crc.getValue()) + "\n";
            Files.write(incompleteFile.toPath(), unmatchedRecord.getBytes(java.nio.charset.StandardCharsets.UTF_8));

            LocalVowifiController ctrlC = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile);
            assertTrue("Unmatched .policy-incomplete tx must lock storage fail-closed",
                ctrlC.state().policyStorageUnrecoverable);
            assertTrue(ctrlC.state().globalPolicyUnknown);
            assertTrue("Unmatched .policy-incomplete must remain preserved on disk", incompleteFile.exists());
            bridge.nextSimIccid.set(CARD_FR);
            ctrlC.observeSimIdentity(READER);
            int callsBeforeUnmatched = bridge.registerCalls.get();
            assertThrows(IOException.class, () -> ctrlC.register(READER, null));
            assertThrows(IOException.class, () -> ctrlC.acknowledgePermanentFailureAndRegister(READER, CARD_FR));
            assertEquals("Zero REGISTER calls allowed when .policy-incomplete tx is unmatched",
                callsBeforeUnmatched, bridge.registerCalls.get());
        } finally {
            atomicBlockerDir.delete();
            incompleteFile.delete();
            dirtyFile.delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void registeredSessionSurvivesUncleanProcessKillAndAutoRestoresOnReaderAttach() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-vowifi-sigkill-restore").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        try {
            UsbReaderArbiter arbiter = newLocalArbiter();
            ProgrammableBridge bridge = new ProgrammableBridge();
            DeterministicScheduler scheduler = new DeterministicScheduler();

            // Part A: Exact v339 on-disk JSON produced by an established REGISTERED session that was later
            // SIGKILLed by Android LMK / MIUI without running Service.onDestroy() -> shutdown().
            JSONObject legacyV339 = new JSONObject();
            legacyV339.put("desired_registered", true);
            legacyV339.put("reader_key", READER);
            legacyV339.put("desired_card_id", CARD_UK);
            legacyV339.put("manual_stop_reader_key", "");
            legacyV339.put("manual_stop_iccid", "");
            legacyV339.put("pending_policy_cards", new org.json.JSONArray());
            legacyV339.put("active_carrier_sessions", new JSONObject()
                .put(LocalVowifiController.cardPolicyKey(CARD_UK, READER), "6482e3e06b5e4ca1bffc8e220d58f22c"));
            legacyV339.put("committed_guard_txs", new org.json.JSONArray());
            legacyV339.put("carrier_holdoffs", new JSONObject());
            legacyV339.put("permanent_failures", new JSONObject());
            Files.write(sessionFile.toPath(), legacyV339.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8));

            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::f1"));
            LocalVowifiController migrated = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile);
            assertFalse("Legacy v339 session after SIGKILL must NOT lock into policyStorageUnrecoverable",
                migrated.state().policyStorageUnrecoverable);
            assertFalse("Legacy v339 session must NOT set globalPolicyUnknown",
                migrated.state().globalPolicyUnknown);
            assertTrue("Legacy v339 session must load healthy", migrated.isSessionFileHealthy());
            assertTrue("Persisted desired_registered intent must survive SIGKILL",
                migrated.state().desiredRegistered);
            assertFalse("autoRegisterOnLocal stays false by default while savedIntentMatches restores the active card",
                migrated.getOverrides().autoRegisterOnLocal);

            // Reader attaches on restart -> automatically restores VoWiFi for CARD_UK without user tapping Start!
            int callsBeforeLegacyRestore = bridge.registerCalls.get();
            migrated.onLocalReaderAvailable(READER);
            assertEquals("Expected exactly one auto-restore REGISTER attempt",
                callsBeforeLegacyRestore + 1, bridge.registerCalls.get());
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, migrated.state().registrationState);
            assertTrue(migrated.state().imsRegistered);
            String migratedJson = new String(Files.readAllBytes(sessionFile.toPath()), java.nio.charset.StandardCharsets.UTF_8);
            assertFalse("Migrated session file must omit legacy active_carrier_sessions field",
                new JSONObject(migratedJson).has("active_carrier_sessions"));

            // Part B: Drop live REGISTERED controller WITHOUT calling shutdown() (simulating Android SIGKILL / force-stop),
            // then instantiate a brand-new controller over the same sessionFile and attach the reader!
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::f2"));
            LocalVowifiController restarted = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile);
            assertFalse("Unclean SIGKILL while REGISTERED must NOT set policyStorageUnrecoverable",
                restarted.state().policyStorageUnrecoverable);
            assertTrue("Session file must remain healthy across SIGKILL while REGISTERED",
                restarted.isSessionFileHealthy());
            assertTrue("desired_registered intent must persist across SIGKILL",
                restarted.state().desiredRegistered);
            int callsBeforeKillRestore = bridge.registerCalls.get();
            restarted.onLocalReaderAvailable(READER);
            assertEquals("Expected automatic re-registration on reader attach after SIGKILL",
                callsBeforeKillRestore + 1, bridge.registerCalls.get());
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED, restarted.state().registrationState);
            assertEquals("2001:db8::f2", restarted.state().localIp);
        } finally {
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void agentServiceDeduplicatesSteadyStateHealthPollForegroundNotifications() throws Exception {
        UsbReaderArbiter arbiter = newLocalArbiter();
        ProgrammableBridge bridge = new ProgrammableBridge();
        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        AgentService svc = new AgentService();
        Field availField = AgentService.class.getDeclaredField("available");
        availField.setAccessible(true);
        availField.set(svc, false);

        AtomicInteger fgStarts = new AtomicInteger();
        AtomicInteger notifyCalls = new AtomicInteger();
        svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
            @Override public boolean hasRecordAudioPermission() { return true; }
            @Override public boolean hasPostNotificationsPermission() { return true; }
            @Override public Notification buildAvailabilityNotification() { return null; }
            @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                fgStarts.incrementAndGet();
            }
            @Override public void notifyAvailability(int id, Notification note) {
                notifyCalls.incrementAndGet();
            }
        });
        svc.setTestServices(UsbPreferences.inMemory(), arbiter, null, ctrl);
        ctrl.addListener(st -> {
            svc.handleLocalVowifiState(st);
            svc.updateForegroundNotificationIfChanged();
        });

        // 1. Initial registration promotes foreground service ONCE (registering) and updates notification ONCE
        // when transitioning to REGISTERED (with zero duplicate notify() calls from changed()).
        bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::99"));
        bridge.nextStatusResponse.set(ProgrammableBridge.registeredResponse("2001:db8::99").getJSONObject("status"));
        ctrl.register(READER, null);
        assertTrue(svc.isForeground());
        int fgAfterReg = fgStarts.get();
        int notifyAfterReg = notifyCalls.get();
        assertEquals("Initial registration should call startAvailabilityForeground once", 1, fgAfterReg);
        assertEquals("Registering -> registered transition should emit exactly one notification update",
            1, notifyAfterReg);
        svc.updateForegroundNotificationIfChanged();
        assertEquals("Immediate changed() re-check must emit zero duplicate notifications",
            notifyAfterReg, notifyCalls.get());

        // 2. Advance 4 consecutive 25-second steady-state health polls with identical REGISTERED state & IP:
        // ZERO additional startForeground or NotificationManager.notify() calls must occur!
        for (int i = 0; i < 4; i++) {
            scheduler.advanceBy(LocalVowifiController.HEALTH_POLL_INTERVAL_MS);
        }
        assertEquals("Steady-state health polls must not re-invoke startForeground", fgAfterReg, fgStarts.get());
        assertEquals("Steady-state health polls must not churn NotificationManager.notify()",
            notifyAfterReg, notifyCalls.get());

        // 3. When VoWiFi state genuinely changes (e.g. tunnel drops -> reconnecting #1), notification updates once!
        bridge.events.onEvent("{\"kind\":\"error\",\"code\":\"tunnel_fault\",\"detail\":\"roam\"}");
        assertTrue("Service must stay foreground during reconnect", svc.isForeground());
        assertEquals("State transition on same foreground type must not re-call startForeground",
            fgAfterReg, fgStarts.get());
        assertEquals("Real state transition must update availability notification once",
            notifyAfterReg + 1, notifyCalls.get());
    }

    @Test
    public void agentServiceUsbSyncRetriesTransientScanAndAttachFailures() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-service-usb-retry").toFile();
        File sessionFile = new File(tmpDir, "session.json");
        AgentService svc = null;
        try {
            JSONObject persisted = new JSONObject();
            persisted.put("desired_registered", true);
            persisted.put("reader_key", READER);
            persisted.put("desired_card_id", CARD_UK);
            persisted.put("pending_policy_cards", new org.json.JSONArray());
            Files.write(sessionFile.toPath(), persisted.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8));

            ProgrammableBridge bridge = new ProgrammableBridge();
            bridge.nextSimIccid.set(CARD_UK);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::ab"));

            AtomicInteger openAttempts = new AtomicInteger();
            AtomicInteger scanAttempts = new AtomicInteger();
            AtomicBoolean failNextOpen = new AtomicBoolean(true);
            AtomicReference<LocalVowifiController> ctrlRef = new AtomicReference<>();
            UsbReaderArbiter arbiter = new UsbReaderArbiter(
                (key, reset) -> {
                    openAttempts.incrementAndGet();
                    if (failNextOpen.compareAndSet(true, false)) {
                        throw new IOException("transient ccid busy");
                    }
                    return new StubTransport();
                },
                null,
                new UsbReaderArbiter.LocalOwnerHooks() {
                    @Override public void onLocalReaderAvailable(String key) {
                        LocalVowifiController c = ctrlRef.get();
                        if (c != null) c.onLocalReaderAvailable(key);
                    }
                    @Override public void onTeardownLocalReader(String key, boolean forceEndCall) {
                        LocalVowifiController c = ctrlRef.get();
                        if (c != null) c.unregisterForReader(key, forceEndCall);
                    }
                    @Override public boolean isLocalCallActive(String key) { return false; }
                }
            );
            DeterministicScheduler scheduler = new DeterministicScheduler();
            LocalVowifiController ctrl = new LocalVowifiController(
                null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
                scheduler, sessionFile);
            ctrlRef.set(ctrl);

            svc = new AgentService();
            Field availField = AgentService.class.getDeclaredField("available");
            availField.setAccessible(true);
            availField.set(svc, false);
            svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
                @Override public boolean hasRecordAudioPermission() { return true; }
                @Override public boolean hasPostNotificationsPermission() { return true; }
                @Override public Notification buildAvailabilityNotification() { return null; }
                @Override public void startAvailabilityForeground(int id, Notification note, int type) {}
                @Override public void notifyAvailability(int id, Notification note) {}
            });
            svc.setTestServices(UsbPreferences.inMemory(), arbiter, null, ctrl);
            svc.setUsbInventoryHostForTest(() -> {
                if (scanAttempts.incrementAndGet() == 1) {
                    throw new RuntimeException("transient usb inventory error");
                }
                return java.util.Collections.singletonList(
                    new AgentService.AttachedCcidInfo(READER, "Alcorlink CCID", true, null));
            });

            // Part 1: Initial sync hits scan #1 throw -> retry #1 keeps shouldKeepLocalVowifiAlive true,
            // scan #2 triggers transport open #1 failure (ERROR_RECOVERY) -> retry #2 succeeds & restores VoWiFi!
            svc.syncAttachedUsbWithArbiter(false);
            assertTrue("Keepalive must remain true while bounded USB sync retry is pending after scan failure",
                svc.shouldKeepLocalVowifiAlive(ctrl.state()));

            long deadline = System.currentTimeMillis() + 6000L;
            while (!ctrl.state().imsRegistered && System.currentTimeMillis() < deadline) {
                Thread.sleep(50);
            }
            assertTrue("Expected at least 3 USB inventory attempts (fail -> attach fail -> success)",
                scanAttempts.get() >= 3);
            assertTrue("Expected at least 2 transport open attempts (fail -> success)",
                openAttempts.get() >= 2);
            assertEquals("Persisted local VoWiFi session must auto-restore after transient USB failures",
                LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
            svc.handleLocalVowifiState(ctrl.state());
            assertTrue("Service must be foreground once initial sync succeeds", svc.isForeground());

            // Part 2: Post-initial hot detach & reattach transient failure AFTER initialUsbSyncCompleted==true!
            // Service MUST keep shouldKeepLocalVowifiAlive==true and stay foreground while retry recovers the reader!
            int opensBeforeReattach = openAttempts.get();
            arbiter.onDetached(READER);
            failNextOpen.set(true);
            bridge.nextRegisterResponse.set(ProgrammableBridge.registeredResponse("2001:db8::ac"));
            svc.syncAttachedUsbWithArbiter(false);

            long errorWait = System.currentTimeMillis() + 3000L;
            while ((openAttempts.get() == opensBeforeReattach
                    || arbiter.snapshot(READER) == null
                    || arbiter.snapshot(READER).state != UsbReaderArbiter.ReaderState.ERROR_RECOVERY)
                    && System.currentTimeMillis() < errorWait) {
                Thread.sleep(10);
            }
            // During the ERROR_RECOVERY retry window, local controller notification must NOT drop foreground!
            svc.handleLocalVowifiState(ctrl.state());
            assertTrue("Keepalive must remain true during post-initial reattach retry",
                svc.shouldKeepLocalVowifiAlive(ctrl.state()));
            assertTrue("Foreground service must NOT drop during post-initial USB reattach retry",
                svc.isForeground());

            long reattachDeadline = System.currentTimeMillis() + 6000L;
            while (!(ctrl.state().imsRegistered && "2001:db8::ac".equals(ctrl.state().localIp))
                    && System.currentTimeMillis() < reattachDeadline) {
                Thread.sleep(50);
            }
            assertEquals("Post-initial USB reattach retry must restore VoWiFi REGISTERED",
                LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
            assertEquals("2001:db8::ac", ctrl.state().localIp);
            assertTrue(svc.isForeground());
        } finally {
            if (svc != null) svc.onDestroy();
            new File(tmpDir, sessionFile.getName() + ".policy-slot").delete();
            sessionFile.delete();
            tmpDir.delete();
        }
    }

    @Test
    public void usbWriteTimeoutDuringEapAkaResetsLocalReaderAndRecoversOnNextRetry_andClearsStaleSip200() throws Exception {
        final AtomicBoolean firstCardWedged = new AtomicBoolean(false);
        final AtomicBoolean secondCardWedged = new AtomicBoolean(false);
        final AtomicBoolean failNextResetOpen = new AtomicBoolean(false);
        final AtomicBoolean swapToSimBOnNextReset = new AtomicBoolean(false);
        final AtomicInteger resetOpenCalls = new AtomicInteger(0);
        final AtomicInteger freshCardApduCalls = new AtomicInteger(0);
        final AtomicInteger simBCardApduCalls = new AtomicInteger(0);

        final UsbReaderArbiter.CardTransport initialTransport = new UsbReaderArbiter.CardTransport() {
            final AtomicBoolean closed = new AtomicBoolean(false);
            @Override public byte[] transmit(byte[] command) throws Exception {
                if (firstCardWedged.get()) {
                    throw new IOException("USB write failed (-110); outcome unknown");
                }
                return new byte[]{(byte) 0x90, 0x00};
            }
            @Override public void select(String application) {}
            @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
            @Override public long getInsertionGeneration() { return 1L; }
            @Override public boolean isClosed() { return closed.get(); }
            @Override public void status() {}
            @Override public void close() { closed.set(true); }
        };

        final UsbReaderArbiter.CardTransport freshTransport = new UsbReaderArbiter.CardTransport() {
            final AtomicBoolean closed = new AtomicBoolean(false);
            @Override public byte[] transmit(byte[] command) throws Exception {
                if (secondCardWedged.get()) {
                    throw new IOException("USB write failed (-110); outcome unknown");
                }
                freshCardApduCalls.incrementAndGet();
                return new byte[]{(byte) 0x90, 0x00};
            }
            @Override public void select(String application) {}
            @Override public byte[] getAtr() { return new byte[]{0x3B, 0x01}; }
            @Override public long getInsertionGeneration() { return 2L; }
            @Override public boolean isClosed() { return closed.get(); }
            @Override public void status() {}
            @Override public void close() { closed.set(true); }
        };

        final UsbReaderArbiter.CardTransport swappedSimBTransport = new UsbReaderArbiter.CardTransport() {
            final AtomicBoolean closed = new AtomicBoolean(false);
            @Override public byte[] transmit(byte[] command) {
                simBCardApduCalls.incrementAndGet();
                return new byte[]{(byte) 0x90, 0x00};
            }
            @Override public void select(String application) {}
            @Override public byte[] getAtr() { return new byte[]{0x3B, 0x02}; }
            @Override public long getInsertionGeneration() { return 3L; }
            @Override public boolean isClosed() { return closed.get(); }
            @Override public void status() {}
            @Override public void close() { closed.set(true); }
        };

        ProgrammableBridge bridge = new ProgrammableBridge();
        bridge.exerciseApduOnSimRead.set(true);
        bridge.exerciseApduOnRegister.set(true);

        UsbReaderArbiter arbiter = new UsbReaderArbiter((key, reset) -> {
            if (reset) {
                resetOpenCalls.incrementAndGet();
                if (failNextResetOpen.getAndSet(false)) {
                    throw new IOException("Transient USB reset timeout");
                }
                if (swapToSimBOnNextReset.getAndSet(false)) {
                    bridge.nextSimIccid.set(CARD_FR);
                    return swappedSimBTransport;
                }
                return freshTransport;
            }
            return initialTransport;
        }, null, null);
        arbiter.onAttached(READER, "EMV Smartcard Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        JSONObject reg200 = ProgrammableBridge.registeredResponse("2001:db8::1");
        reg200.getJSONObject("status").getJSONObject("health").put("ims_status_code", 200);
        bridge.nextRegisterResponse.set(reg200);

        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        // 1. Reader-level register(READER, null) registers SIM A with SIP 200.
        ctrl.register(READER, null);
        LocalVowifiController.State initialState = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, initialState.registrationState);
        assertEquals(200, initialState.sipStatusCode);

        // 2. Failed status poll carrying stale health.ims_status_code=200 must clear sipStatusCode to 0.
        bridge.nextStatusResponse.set(Json.obj(
            "state", "failed",
            "code", "dpd_timeout",
            "failed_layer", "tunnel",
            "failure_detail", "SWu DPD timeout",
            "tunnel_ready", false,
            "ims_registered", false,
            "voice_available", false,
            "messaging_available", false,
            "health", Json.obj("dpd_dead", true, "ims_registered", false, "ims_status_code", 200)
        ));
        ctrl.refreshStatus();
        LocalVowifiController.State afterPollDrop = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, afterPollDrop.registrationState);
        assertEquals("Failed status poll with stale health.ims_status_code=200 must clear sipStatusCode",
            0, afterPollDrop.sipStatusCode);
        assertTrue("Retry must be armed after DPD drop", afterPollDrop.reconnecting);

        // 3. First retry hits wedged USB (-110) during EAP-AKA while the first USB reset fails transiently
        //    (putting arbiter into ERROR_RECOVERY). Reconnect must survive ERROR_RECOVERY and self-heal after cooldown.
        firstCardWedged.set(true);
        failNextResetOpen.set(true);
        JSONObject nextOk = ProgrammableBridge.registeredResponse("2001:db8::9");
        nextOk.getJSONObject("status").getJSONObject("health").put("ims_status_code", 200);
        bridge.nextRegisterResponse.set(nextOk);
        JSONObject nextStatusOk = ProgrammableBridge.registeredStatus("2001:db8::9");
        nextStatusOk.getJSONObject("health").put("ims_status_code", 200);
        bridge.nextStatusResponse.set(nextStatusOk);

        scheduler.advanceBy(2_000L);
        LocalVowifiController.State afterUsbFail = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, afterUsbFail.registrationState);
        assertEquals("Stale SIP 200 must stay cleared after USB EAP-AKA failure", 0, afterUsbFail.sipStatusCode);
        assertEquals("USB write timeout during EAP-AKA must surface on eap_aka layer", "eap_aka", afterUsbFail.failedLayer);
        assertEquals("usb_reader_io_error", afterUsbFail.statusCode);
        assertEquals("LOCAL_OWNED arbiter must attempt USB reset on -110 failure", 1, resetOpenCalls.get());
        assertTrue("Wedged initial USB transport must be closed during reset", initialTransport.isClosed());
        assertEquals("Transient USB reset failure leaves reader in ERROR_RECOVERY",
            UsbReaderArbiter.ReaderState.ERROR_RECOVERY, arbiter.snapshot(READER).state);
        assertTrue("Local VoWiFi must keep retry scheduled across transient ERROR_RECOVERY",
            afterUsbFail.reconnecting && afterUsbFail.nextRetryAtMs > 0L);

        // Advance past backoff + LOCAL_USB_RESET_COOLDOWN_MS (15s) so scheduled retry recovers ERROR_RECOVERY -> REGISTERED.
        scheduler.advanceBy(35_000L);
        LocalVowifiController.State recovered = ctrl.state();
        assertEquals("Local VoWiFi must recover from ERROR_RECOVERY to REGISTERED after USB cooldown",
            LocalVowifiController.RegistrationState.REGISTERED, recovered.registrationState);
        assertTrue(recovered.imsRegistered);
        assertEquals(200, recovered.sipStatusCode);
        assertEquals("2001:db8::9", recovered.localIp);
        assertEquals(2, resetOpenCalls.get());
        assertTrue("Fresh reset USB transport must serve post-reset SIM read and EAP-AKA APDUs",
            freshCardApduCalls.get() >= 2);

        // 4. SIM swap during USB recovery after reader-level register(READER, null) must abort auto-retry
        //    with sim_identity_mismatch and require an explicit fresh start for SIM B.
        scheduler.advanceBy(LocalVowifiController.STABLE_WINDOW_MS);
        secondCardWedged.set(true);
        swapToSimBOnNextReset.set(true);
        JSONObject simBOk = ProgrammableBridge.registeredResponse("2001:db8::b");
        simBOk.getJSONObject("status").getJSONObject("health").put("ims_status_code", 200);
        bridge.nextRegisterResponse.set(simBOk);
        JSONObject simBStatusOk = ProgrammableBridge.registeredStatus("2001:db8::b");
        simBStatusOk.getJSONObject("health").put("ims_status_code", 200);
        bridge.nextStatusResponse.set(simBStatusOk);

        bridge.events.onEvent(Json.obj(
            "kind", "registration_state",
            "state", "failed",
            "code", "tunnel_fault",
            "detail", "SWu DPD timeout"
        ).toString());
        assertEquals(0, ctrl.state().sipStatusCode);

        int regsBeforeSwapAttempt = bridge.registerCalls.get();
        scheduler.advanceBy(2_000L);
        LocalVowifiController.State afterSwap = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, afterSwap.registrationState);
        assertEquals("sim", afterSwap.failedLayer);
        assertEquals("sim_identity_mismatch", afterSwap.statusCode);
        assertFalse("Swapped SIM must clear desiredRegistered to require explicit start", afterSwap.desiredRegistered);
        assertFalse("Swapped SIM must cancel automatic reconnect", afterSwap.reconnecting);
        assertEquals(0L, afterSwap.nextRetryAtMs);
        assertTrue("Swapped SIM must mark staleCardSwapBlocked", afterSwap.staleCardSwapBlocked);
        assertEquals(regsBeforeSwapAttempt + 1, bridge.registerCalls.get());

        // Advancing time must never auto-register SIM B.
        scheduler.advanceBy(60_000L);
        assertEquals("No automatic registration may run for swapped SIM B",
            regsBeforeSwapAttempt + 1, bridge.registerCalls.get());

        // Explicit fresh user start registers SIM B cleanly.
        ctrl.register(READER, null);
        LocalVowifiController.State simBState = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, simBState.registrationState);
        assertEquals(CARD_FR, simBState.simIdentity.iccid);
        assertEquals("2001:db8::b", simBState.localIp);
        assertTrue(simBCardApduCalls.get() >= 2);
    }

    @Test
    public void reconnectSurvivesInsertionDriftErrorRecoveryTransientAttachAndUnexpectedStop() throws Exception {
        final AtomicLong currentInsGen = new AtomicLong(2L);
        final AtomicBoolean failNextResetOpen = new AtomicBoolean(false);
        final AtomicBoolean failNextSimReadWithUsbTimeout = new AtomicBoolean(false);
        final AtomicInteger resetOpenCalls = new AtomicInteger(0);

        final UsbReaderArbiter.CardTransport initialTransport = new UsbReaderArbiter.CardTransport() {
            final AtomicBoolean closed = new AtomicBoolean(false);
            @Override public byte[] transmit(byte[] command) throws Exception {
                if (failNextSimReadWithUsbTimeout.getAndSet(false)) {
                    throw new UsbCard.WriteFailure(0x62, -110, 2000L);
                }
                return new byte[]{(byte) 0x90, 0x00};
            }
            @Override public void select(String application) {}
            @Override public byte[] getAtr() { return new byte[]{0x3B, 0x10}; }
            @Override public long getInsertionGeneration() { return currentInsGen.get(); }
            @Override public boolean isClosed() { return closed.get(); }
            @Override public void status() {}
            @Override public void close() { closed.set(true); }
        };

        final AtomicLong resetTransportInsGen = new AtomicLong(1L);
        final UsbReaderArbiter.CardTransport resetTransport = new UsbReaderArbiter.CardTransport() {
            final AtomicBoolean closed = new AtomicBoolean(false);
            @Override public byte[] transmit(byte[] command) {
                return new byte[]{(byte) 0x90, 0x00};
            }
            @Override public void select(String application) {}
            @Override public byte[] getAtr() { return new byte[]{0x3B, 0x11}; }
            @Override public long getInsertionGeneration() { return resetTransportInsGen.get(); }
            @Override public boolean isClosed() { return closed.get(); }
            @Override public void status() {}
            @Override public void close() { closed.set(true); }
        };

        ProgrammableBridge bridge = new ProgrammableBridge();
        bridge.exerciseApduOnSimRead.set(true);
        bridge.exerciseApduOnRegister.set(true);

        UsbReaderArbiter arbiter = new UsbReaderArbiter((key, reset) -> {
            if (reset) {
                resetOpenCalls.incrementAndGet();
                if (failNextResetOpen.getAndSet(false)) {
                    throw new IOException("Transient USB reset timeout");
                }
                return resetTransport;
            }
            return initialTransport;
        }, null, null);
        arbiter.onAttached(READER, "EMV Smartcard Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        JSONObject reg200 = ProgrammableBridge.registeredResponse("2001:db8::21");
        reg200.getJSONObject("status").getJSONObject("health").put("ims_status_code", 200);
        bridge.nextRegisterResponse.set(reg200);
        JSONObject statusOk = ProgrammableBridge.registeredStatus("2001:db8::21");
        statusOk.getJSONObject("health").put("ims_status_code", 200);
        bridge.nextStatusResponse.set(statusOk);

        DeterministicScheduler scheduler = new DeterministicScheduler();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);

        // 1. Register SIM A when CCID reader insertionGen is 2 (e.g., post power-up 0x50 0x03).
        ctrl.register(READER, null);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        assertEquals(2L, ctrl.state().sessionInsertionGen);

        // Put arbiter into ERROR_RECOVERY while old runtimeHandle (>0, sessionInsertionGen=2) is still held,
        // then trigger DPD drop on health poll so scheduled retry recovers ERROR_RECOVERY -> fresh UsbCard (insGen=1 != 2).
        // attemptRegister() MUST NOT self-destruct into STOPPED when reading SIM identity!
        failNextResetOpen.set(true);
        assertThrows(IOException.class, () -> arbiter.recoverLocalTransport(READER));
        assertEquals(UsbReaderArbiter.ReaderState.ERROR_RECOVERY, arbiter.snapshot(READER).state);

        bridge.nextStatusResponse.set(Json.obj(
            "state", "failed",
            "code", "dpd_timeout",
            "failed_layer", "tunnel",
            "failure_detail", "SWu DPD timeout",
            "tunnel_ready", false,
            "ims_registered", false,
            "voice_available", false,
            "messaging_available", false,
            "health", Json.obj("dpd_dead", true, "ims_registered", false, "ims_status_code", 200)
        ));
        ctrl.refreshStatus();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, ctrl.state().registrationState);
        assertTrue(ctrl.state().reconnecting);

        bridge.nextStatusResponse.set(statusOk);
        scheduler.advanceBy(25_000L);
        LocalVowifiController.State afterErrRec = ctrl.state();
        assertEquals("Recovering ERROR_RECOVERY with different fresh insertionGen must NOT self-destruct into STOPPED",
            LocalVowifiController.RegistrationState.REGISTERED, afterErrRec.registrationState);
        assertTrue(afterErrRec.imsRegistered);
        assertEquals(1L, afterErrRec.sessionInsertionGen);
        scheduler.advanceBy(LocalVowifiController.STABLE_WINDOW_MS);

        // 2. Mid-session CCID interrupt event bumps insertionGen (1 -> 3) on the EXACT SAME SIM A,
        //    followed by a tunnel drop. Scheduled retry must re-verify CARD_UK and recover to REGISTERED!
        resetTransportInsGen.set(3L);
        bridge.events.onEvent(Json.obj(
            "kind", "registration_state",
            "state", "failed",
            "code", "tunnel_fault",
            "detail", "SWu tunnel dropped after CCID slot event"
        ).toString());
        assertEquals(LocalVowifiController.RegistrationState.FAILED, ctrl.state().registrationState);

        scheduler.advanceBy(5_000L);
        LocalVowifiController.State afterDrift = ctrl.state();
        assertEquals("Same-SIM insertionGen drift during retry must re-verify ICCID and recover to REGISTERED",
            LocalVowifiController.RegistrationState.REGISTERED, afterDrift.registrationState);
        assertTrue(afterDrift.imsRegistered);
        assertEquals(3L, afterDrift.sessionInsertionGen);
        scheduler.advanceBy(LocalVowifiController.STABLE_WINDOW_MS);

        // 3. Unexpected "stopped" status poll while desiredRegistered == true must arm reconnect and recover!
        bridge.nextStatusResponse.set(Json.obj(
            "state", "stopped",
            "code", "stopped",
            "tunnel_ready", false,
            "ims_registered", false,
            "voice_available", false,
            "messaging_available", false
        ));
        ctrl.refreshStatus();
        LocalVowifiController.State afterUnexpectedStop = ctrl.state();
        assertEquals("Unexpected runtime stop while desiredRegistered must transition to FAILED with retry armed",
            LocalVowifiController.RegistrationState.FAILED, afterUnexpectedStop.registrationState);
        assertTrue("Unexpected runtime stop must schedule backoff retry",
            afterUnexpectedStop.reconnecting && afterUnexpectedStop.nextRetryAtMs > 0L);
        bridge.nextStatusResponse.set(statusOk);
        scheduler.advanceBy(5_000L);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, ctrl.state().registrationState);
        scheduler.advanceBy(LocalVowifiController.STABLE_WINDOW_MS);

        // 4. Mid-session insertionGen drift (3 -> 4) with a SWAPPED SIM B must fail closed with sim_identity_mismatch
        //    and ZERO vowifiRegister dispatch to SIM B!
        resetTransportInsGen.set(4L);
        bridge.nextSimIccid.set(CARD_FR);
        bridge.events.onEvent(Json.obj(
            "kind", "registration_state",
            "state", "failed",
            "code", "tunnel_fault",
            "detail", "SWu tunnel dropped after SIM swap"
        ).toString());
        int regsBeforeSwap = bridge.registerCalls.get();
        scheduler.advanceBy(5_000L);
        LocalVowifiController.State afterSwap = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, afterSwap.registrationState);
        assertEquals("sim_identity_mismatch", afterSwap.statusCode);
        assertFalse(afterSwap.desiredRegistered);
        assertFalse(afterSwap.reconnecting);
        assertEquals("Swapped SIM B must NEVER trigger vowifiRegister", regsBeforeSwap, bridge.registerCalls.get());

        // 5. onLocalReaderAvailable with autoRegisterOnLocal=true hitting a transient USB -110 SIM read timeout
        //    must arm backoff retry and self-heal instead of stranding in STOPPED!
        bridge.nextSimIccid.set(CARD_UK);
        UsbReaderArbiter arbiter2 = new UsbReaderArbiter((key, reset) -> reset ? resetTransport : initialTransport, null, null);
        arbiter2.onAttached(READER, "EMV Smartcard Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        LocalVowifiController ctrl2 = new LocalVowifiController(
            null, arbiter2, bridge, false, LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(), scheduler);
        LocalVowifiController.Overrides curOv = ctrl2.getOverrides();
        ctrl2.saveOverridesChecked(new LocalVowifiController.Overrides(
            curOv.epdgAddress, curOv.pcscf, curOv.imsApn, curOv.pani, curOv.codec,
            true, curOv.idrMode, curOv.pdnFamily, curOv.sipNetwork, curOv.userAgent,
            curOv.userEqualsPhone, curOv.presetId
        ));
        failNextSimReadWithUsbTimeout.set(true);
        ctrl2.onLocalReaderAvailable(READER);
        LocalVowifiController.State afterTransientAttachErr = ctrl2.state();
        assertEquals("Transient SIM read timeout on onLocalReaderAvailable must transition to FAILED with retry armed",
            LocalVowifiController.RegistrationState.FAILED, afterTransientAttachErr.registrationState);
        assertTrue("Transient SIM read timeout on onLocalReaderAvailable must schedule backoff retry",
            afterTransientAttachErr.reconnecting && afterTransientAttachErr.nextRetryAtMs > 0L);

        scheduler.advanceBy(5_000L);
        assertEquals("Armed retry after transient onLocalReaderAvailable failure must register cleanly",
            LocalVowifiController.RegistrationState.REGISTERED, ctrl2.state().registrationState);
    }
}
