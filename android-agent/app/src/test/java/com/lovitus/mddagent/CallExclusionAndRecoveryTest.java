package com.lovitus.mddagent;

import android.app.ForegroundServiceStartNotAllowedException;
import android.app.Notification;
import android.hardware.usb.UsbDevice;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.junit.Test;

import java.lang.reflect.Field;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

public class CallExclusionAndRecoveryTest {
    private static final String READER_KEY = "072f:90cc:M1TEST01";
    private static final byte[] SAMPLE_ICCID_BCD = new byte[]{
        (byte) 0x98, 0x10, 0x32, 0x54, 0x76, (byte) 0x98, 0x10, 0x32, 0x54, 0x76, (byte) 0x90, 0x00
    };

    private static class StubTransport implements UsbReaderArbiter.CardTransport {
        volatile boolean closed;
        @Override public byte[] transmit(byte[] command) throws Exception {
            if (closed) throw new java.io.IOException("closed");
            if (command != null && command.length >= 2 && command[1] == (byte) 0xB0) {
                return SAMPLE_ICCID_BCD;
            }
            return new byte[]{(byte) 0x90, 0x00};
        }
        @Override public void select(String application) throws Exception {
            throw new java.io.IOException("USIM select skipped in test");
        }
        @Override public byte[] getAtr() { return new byte[]{0x3B, (byte) 0x9F, 0x00}; }
        @Override public long getInsertionGeneration() { return 1L; }
        @Override public boolean isClosed() { return closed; }
        @Override public void status() throws Exception {}
        @Override public void close() { closed = true; }
    }

    private static final class FakeBridge implements UsbReaderArbiter.CoreBridgeClient {
        MddCoreBridge.EventCallbacks events;
        final AtomicInteger dialCount = new AtomicInteger();
        final AtomicInteger answerCount = new AtomicInteger();
        final AtomicInteger rejectCount = new AtomicInteger();
        final AtomicInteger hangupCount = new AtomicInteger();
        final AtomicReference<String> lastRejectedId = new AtomicReference<>();

        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            this.events = events;
            return 11L;
        }

        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) { return "{\"ok\":true,\"iccid\":\"8944110000000001\"}"; }
        @Override public String esimListProfiles(long handle) { return "{\"ok\":true}"; }
        @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }
        @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
        @Override public String esimListNotifications(long handle) { return "{\"ok\":true}"; }
        @Override public String esimReplayNotification(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String esimRemoveNotification(long handle, long sequenceNumber) { return "{\"ok\":true}"; }
        @Override public String esimDownloadProfile(long handle, String requestJson) { return "{\"ok\":true}"; }

        @Override
        public String vowifiRegister(long handle, String configJson) {
            return "{\"ok\":true,\"status\":{\"state\":\"registered\",\"code\":\"ims_200\",\"tunnel_ready\":true,\"ims_registered\":true,\"voice_available\":true,\"messaging_available\":true}}";
        }

        @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiStatus(long handle) { return "{\"ok\":true}"; }

        @Override
        public String vowifiDial(long handle, String callId, String callee) {
            dialCount.incrementAndGet();
            return "{\"ok\":true,\"call_id\":\"" + callId + "\"}";
        }

        @Override
        public String vowifiAnswer(long handle, String callId) {
            answerCount.incrementAndGet();
            return "{\"ok\":true}";
        }

        @Override
        public String vowifiReject(long handle, String callId) {
            rejectCount.incrementAndGet();
            lastRejectedId.set(callId);
            return "{\"ok\":true}";
        }

        @Override
        public String vowifiHangup(long handle, String callId) {
            hangupCount.incrementAndGet();
            return "{\"ok\":true}";
        }

        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
    }

    private static LocalVowifiController newRegisteredController(FakeBridge bridge) throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new StubTransport(), null, null);
        arbiter.onAttached(READER_KEY, "Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        LocalVowifiController ctrl = new LocalVowifiController(null, arbiter, bridge, false);
        ctrl.register(READER_KEY, null);
        return ctrl;
    }

    private static void setServiceField(AgentService svc, String name, Object value) throws Exception {
        Field f = AgentService.class.getDeclaredField(name);
        f.setAccessible(true);
        f.set(svc, value);
    }

    @Test
    public void dialRejectedWhileIncomingRingingAndAnswerRejectedWhileCallActive() throws Exception {
        FakeBridge bridge = new FakeBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);

        // Inject incoming call: pendingIncoming != null must block dial().
        bridge.events.onEvent("{\"kind\":\"incoming_call\",\"call_id\":\"inc-1\",\"caller\":\"+447700900100\"}");
        assertNotNull(ctrl.state().pendingIncoming);
        assertTrue(ctrl.hasActiveCall());

        assertThrows(IllegalStateException.class, () -> ctrl.dial("+447700900200"));
        assertEquals(0, bridge.dialCount.get());

        // Answer incoming call -> activeCall != null must block answering another call.
        ctrl.answer(null);
        assertNotNull(ctrl.state().activeCall);
        assertEquals(1, bridge.answerCount.get());

        assertThrows(IllegalStateException.class, () -> ctrl.answer("inc-2"));
        assertEquals(1, bridge.answerCount.get());
    }

    @Test
    public void remoteCallBlocksLocalDialAnswerAndAutoRejectsIncomingNativeCall() throws Exception {
        FakeBridge bridge = new FakeBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);
        AtomicBoolean remoteBusy = new AtomicBoolean(true);
        ctrl.setExternalCallBusyCheck(remoteBusy::get);

        // Remote call active blocks dial, answer(null), and answer(id).
        assertThrows(IllegalStateException.class, () -> ctrl.dial("+447700900201"));
        assertThrows(IllegalStateException.class, () -> ctrl.answer(null));
        assertThrows(IllegalStateException.class, () -> ctrl.answer("inc-remote-collide"));
        assertEquals(0, bridge.dialCount.get());
        assertEquals(0, bridge.answerCount.get());

        // Incoming native VoWiFi call while remote call is active is auto-rejected without populating pendingIncoming.
        bridge.events.onEvent("{\"kind\":\"incoming_call\",\"call_id\":\"inc-collide-1\",\"caller\":\"+447700900999\"}");
        assertNull(ctrl.state().pendingIncoming);
        assertEquals(1, bridge.rejectCount.get());
        assertEquals("inc-collide-1", bridge.lastRejectedId.get());

        // Once remote call finishes, local incoming & answer work normally, and answer(null) without pendingIncoming fails.
        remoteBusy.set(false);
        assertThrows(IllegalStateException.class, () -> ctrl.answer(null));
        bridge.events.onEvent("{\"kind\":\"incoming_call\",\"call_id\":\"inc-ok-1\",\"caller\":\"+447700900888\"}");
        assertNotNull(ctrl.state().pendingIncoming);
        ctrl.answer(null);
        assertNotNull(ctrl.state().activeCall);
    }

    @Test
    public void localVowifiActiveOrPendingIncomingBlocksAgentServiceBegin() throws Exception {
        FakeBridge bridge = new FakeBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);

        AgentService svc = new AgentService();
        GatewayApi api = new GatewayApi(new Endpoint("https://gateway.example", ""), "tok", "csrf");
        try {
            setServiceField(svc, "available", true);
            setServiceField(svc, "online", true);
            setServiceField(svc, "api", api);
            svc.setTestServices(UsbPreferences.inMemory(), null, null, ctrl);
            svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
                @Override public boolean hasRecordAudioPermission() { return true; }
                @Override public boolean hasPostNotificationsPermission() { return true; }
                @Override public Notification buildAvailabilityNotification() { return null; }
                @Override public void startAvailabilityForeground(int id, Notification note, int type) {}
                @Override public void notifyAvailability(int id, Notification note) {}
            });

            CallPlan plan = new CallPlan(
                Json.obj("id", "line-1", "card_id", "89012345678901234567", "enabled", true),
                "vowifi",
                "+447700900123",
                null
            );

            // 1. pendingIncoming blocks begin(plan) before promote() or creating RemoteCall.
            bridge.events.onEvent("{\"kind\":\"incoming_call\",\"call_id\":\"inc-block-1\",\"caller\":\"+447700900111\"}");
            assertTrue(ctrl.hasActiveCall());
            assertThrows(IllegalStateException.class, () -> svc.begin(plan));
            assertNull(svc.call);
            assertFalse(svc.isForeground());

            // 2. activeCall blocks begin(plan) as well.
            ctrl.answer(null);
            assertNotNull(ctrl.state().activeCall);
            assertThrows(IllegalStateException.class, () -> svc.begin(plan));
            assertNull(svc.call);
            assertFalse(svc.isForeground());
        } finally {
            api.close();
        }
    }

    @Test
    public void promoteCatchesForegroundAndSecurityExceptionsAndHangsUpUnpromotedLocalCall() throws Exception {
        FakeBridge bridge = new FakeBridge();
        LocalVowifiController ctrl = newRegisteredController(bridge);

        AgentService svc = new AgentService();
        setServiceField(svc, "available", true);
        svc.setTestServices(UsbPreferences.inMemory(), null, null, ctrl);

        AtomicInteger fgCalls = new AtomicInteger();
        AtomicInteger notifyCalls = new AtomicInteger();
        List<Integer> fgTypes = new ArrayList<>();
        AtomicBoolean throwFgsNotAllowed = new AtomicBoolean();
        AtomicBoolean throwSecurityOnMic = new AtomicBoolean(true);

        svc.setForegroundHostForTest(new AgentService.ForegroundHost() {
            @Override public boolean hasRecordAudioPermission() { return true; }
            @Override public boolean hasPostNotificationsPermission() { return true; }
            @Override public Notification buildAvailabilityNotification() { return null; }
            @Override public void startAvailabilityForeground(int id, Notification note, int type) {
                fgCalls.incrementAndGet();
                fgTypes.add(type);
                if (throwFgsNotAllowed.get()) {
                    throw new ForegroundServiceStartNotAllowedException("bg restricted");
                }
                if (throwSecurityOnMic.get() && fgCalls.get() == 1) {
                    throw new SecurityException("mic denied");
                }
            }
            @Override public void notifyAvailability(int id, Notification note) {
                notifyCalls.incrementAndGet();
            }
        });

        // 1. SecurityException on promote(true) degrades safely to promote(false) and returns false.
        assertFalse(svc.promote(true));
        assertTrue(svc.isForeground());
        assertEquals(2, fgCalls.get());

        // 2. ForegroundServiceStartNotAllowedException on both mic & fallback does not crash and notifies availability.
        throwSecurityOnMic.set(false);
        throwFgsNotAllowed.set(true);
        assertFalse(svc.promote(true));
        assertTrue(notifyCalls.get() >= 1);

        // 3. When localVowifi transitions to activeCall while promote(true) fails and no remote call exists,
        // AgentService hangs up the unpromoted local call so LocalAudioBridge is closed cleanly.
        ctrl.dial("+447700900333");
        assertNotNull(ctrl.state().activeCall);
        svc.handleLocalVowifiState(ctrl.state());

        long deadline = System.currentTimeMillis() + 3000L;
        while (ctrl.state().activeCall != null && System.currentTimeMillis() < deadline) {
            Thread.sleep(10);
        }
        assertNull(ctrl.state().activeCall);
        assertTrue(bridge.hangupCount.get() >= 1);
    }

    @Test
    public void readerHubScanRecoversWithPolicyViaResetRemoteTransportWithoutReaderIODeadlock() throws Exception {
        ExecutorService readerIO = Executors.newSingleThreadExecutor();
        AtomicInteger openCount = new AtomicInteger();
        AtomicInteger resetCount = new AtomicInteger();
        AtomicInteger withdrawCount = new AtomicInteger();
        AtomicBoolean failStatus = new AtomicBoolean(false);
        AtomicReference<ReaderHub> hubRef = new AtomicReference<>();

        try {
            UsbReaderArbiter arbiter = new UsbReaderArbiter(
                (key, reset) -> {
                    openCount.incrementAndGet();
                    if (reset) {
                        resetCount.incrementAndGet();
                        failStatus.set(false);
                    }
                    return new StubTransport() {
                        @Override
                        public void status() throws Exception {
                            if (failStatus.get()) {
                                throw new UsbCard.TransportFailure("read", 0x65, -5, 12L);
                            }
                        }
                    };
                },
                new UsbReaderArbiter.RemoteOwnerHooks() {
                    @Override public void onRemoteReaderAvailable(String readerKey, UsbReaderArbiter.CardTransport transport) {}
                    @Override public void onWithdrawRemoteReader(String readerKey) {
                        withdrawCount.incrementAndGet();
                        // Simulate AgentService.onWithdrawRemoteReader submitting synchronously to readerIO.
                        // If scan() triggered this while running on readerIO, this would deadlock!
                        try {
                            readerIO.submit(() -> {
                                ReaderHub h = hubRef.get();
                                if (h != null) h.withdrawByReaderKey(readerKey);
                            }).get(3, TimeUnit.SECONDS);
                        } catch (Exception e) {
                            throw new RuntimeException(e);
                        }
                    }
                    @Override public boolean isRemoteBusy(String readerKey) {
                        ReaderHub h = hubRef.get();
                        return h != null && h.isBusy();
                    }
                },
                null
            );

            arbiter.onAttached(READER_KEY, "Remote CCID", true, UsbReaderArbiter.OwnerMode.REMOTE_SHARED);
            assertEquals(1, openCount.get());

            ReaderHub hub = new ReaderHub(new ReaderHub.UsbPort() {
                @Override
                public List<ReaderHub.UsbDeviceDescriptor> listPermittedCcidDevices() {
                    return Collections.singletonList(
                        new ReaderHub.UsbDeviceDescriptor(null, READER_KEY, "USB-test-slot0")
                    );
                }
                @Override public SimProtocol.Card openCard(ReaderHub.UsbDeviceDescriptor dev) { throw new AssertionError("policy != null must not open raw UsbCard"); }
                @Override public SimProtocol.Card resetCard(ReaderHub.UsbDeviceDescriptor dev) { throw new AssertionError("policy != null must not call UsbRecovery.reset directly"); }
                @Override public long insertionGeneration(SimProtocol.Card card) { return 1L; }
            });
            hubRef.set(hub);

            hub.setRemoteCardPolicy(new ReaderHub.RemoteCardPolicy() {
                @Override
                public boolean isRemoteAllowed(UsbDevice device, String readerKey) {
                    UsbReaderArbiter.ReaderSnapshot snap = arbiter.snapshot(readerKey);
                    return snap != null && snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED;
                }
                @Override
                public UsbReaderArbiter.CardTransport borrowTransport(String readerKey) {
                    return arbiter.currentTransport(readerKey);
                }
                @Override
                public UsbReaderArbiter.ApduLease acquireRemoteLease(String readerKey, String owner, long timeoutMs) throws Exception {
                    return arbiter.acquireApduLease(readerKey, owner, UsbReaderArbiter.ApduClass.VOWIFI_AUTH, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, timeoutMs);
                }
                @Override
                public UsbReaderArbiter.CardTransport resetRemoteTransport(String readerKey) throws Exception {
                    return arbiter.resetRemoteTransport(readerKey);
                }
            });

            // Scan 1: initial open succeeds on discover(), then fails status() on next scan.
            Future<?> scan1 = readerIO.submit(() -> hub.scan(false, false, () -> true));
            scan1.get(5, TimeUnit.SECONDS);
            assertEquals(1, hub.topology().getJSONArray("readers").length());
            failStatus.set(true);

            // Scan 2: first status() TransportFailure (UsbRecovery requires 2 consecutive transport failures).
            Future<?> scan2 = readerIO.submit(() -> hub.scan(false, false, () -> true));
            scan2.get(5, TimeUnit.SECONDS);
            assertEquals(0, resetCount.get());

            // Scan 3: second TransportFailure triggers policy.resetRemoteTransport() on readerIO without deadlock!
            Future<?> scan3 = readerIO.submit(() -> hub.scan(false, false, () -> true));
            scan3.get(5, TimeUnit.SECONDS);
            assertEquals(1, resetCount.get());
            assertEquals(2, openCount.get());
            assertEquals(0, withdrawCount.get());
            assertEquals(1, hub.topology().getJSONArray("readers").length());
        } finally {
            readerIO.shutdownNow();
        }
    }

    @Test
    public void arbiterResetRemoteTransportRejectsLocalOwnedAndActiveLease() throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new StubTransport(), null, null);
        arbiter.onAttached(READER_KEY, "Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        UsbReaderArbiter.BusyException localEx = assertThrows(
            UsbReaderArbiter.BusyException.class,
            () -> arbiter.resetRemoteTransport(READER_KEY)
        );
        assertEquals("reader_local_owned", localEx.reasonCode);

        arbiter.switchMode(READER_KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false);
        try (UsbReaderArbiter.ApduLease lease = arbiter.acquireApduLease(
                READER_KEY, "remote-hub", UsbReaderArbiter.ApduClass.VOWIFI_AUTH,
                UsbReaderArbiter.OwnerMode.REMOTE_SHARED, 5000L)) {
            assertNotNull(lease.transport());
            UsbReaderArbiter.BusyException leaseEx = assertThrows(
                UsbReaderArbiter.BusyException.class,
                () -> arbiter.resetRemoteTransport(READER_KEY)
            );
            assertEquals("remote_aka_or_readback_active", leaseEx.reasonCode);
        }
    }
}
