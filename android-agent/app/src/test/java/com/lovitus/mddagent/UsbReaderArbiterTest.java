package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.JSONArray;
import org.junit.Test;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

public class UsbReaderArbiterTest {
    private static final String KEY = "072f:90cc:SERIAL01";

    private static class FakeTransport implements UsbReaderArbiter.CardTransport {
        final String key;
        final byte[] atr;
        final AtomicBoolean closed = new AtomicBoolean();
        final AtomicInteger activeTransmits = new AtomicInteger();
        final AtomicInteger maxConcurrentTransmits = new AtomicInteger();
        final AtomicInteger totalTransmits = new AtomicInteger();
        volatile long transmitDelayMs;
        volatile boolean failOpenAtr;

        FakeTransport(String key, byte[] atr) {
            this.key = key;
            this.atr = atr;
        }

        @Override
        public byte[] transmit(byte[] command) throws Exception {
            if (closed.get()) throw new IOException("transport closed");
            int now = activeTransmits.incrementAndGet();
            maxConcurrentTransmits.accumulateAndGet(now, Math::max);
            try {
                if (transmitDelayMs > 0) Thread.sleep(transmitDelayMs);
                totalTransmits.incrementAndGet();
                byte[] reply = new byte[command.length + 2];
                System.arraycopy(command, 0, reply, 0, command.length);
                reply[command.length] = (byte) 0x90;
                reply[command.length + 1] = 0x00;
                return reply;
            } finally {
                activeTransmits.decrementAndGet();
            }
        }

        @Override public void select(String application) {}
        @Override public byte[] getAtr() { return failOpenAtr ? null : atr; }
        @Override public long getInsertionGeneration() { return 1L; }
        @Override public boolean isClosed() { return closed.get(); }
        @Override public void status() throws Exception { if (closed.get()) throw new IOException("closed"); }
        @Override public void close() { closed.set(true); }
    }

    private static final class Harness {
        final AtomicInteger openCount = new AtomicInteger();
        final AtomicInteger liveTransports = new AtomicInteger();
        final AtomicInteger maxLiveTransports = new AtomicInteger();
        final AtomicInteger globalActiveTransmits = new AtomicInteger();
        final AtomicInteger globalMaxConcurrentTransmits = new AtomicInteger();
        final AtomicInteger globalTotalTransmits = new AtomicInteger();
        final List<String> events = Collections.synchronizedList(new ArrayList<>());
        final AtomicBoolean remoteBusy = new AtomicBoolean();
        final AtomicBoolean localCallActive = new AtomicBoolean();
        final AtomicReference<FakeTransport> current = new AtomicReference<>();
        volatile long defaultTransmitDelayMs;

        final UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> {
                openCount.incrementAndGet();
                FakeTransport t = new FakeTransport(key, new byte[]{0x3B, (byte) 0x9F, 0x00}) {
                    @Override
                    public byte[] transmit(byte[] command) throws Exception {
                        int now = globalActiveTransmits.incrementAndGet();
                        globalMaxConcurrentTransmits.accumulateAndGet(now, Math::max);
                        try {
                            byte[] reply = super.transmit(command);
                            globalTotalTransmits.incrementAndGet();
                            return reply;
                        } finally {
                            globalActiveTransmits.decrementAndGet();
                        }
                    }

                    @Override
                    public void close() {
                        if (closed.compareAndSet(false, true)) {
                            liveTransports.decrementAndGet();
                            events.add("close:" + key);
                        }
                    }
                };
                t.transmitDelayMs = defaultTransmitDelayMs;
                int live = liveTransports.incrementAndGet();
                maxLiveTransports.accumulateAndGet(live, Math::max);
                current.set(t);
                events.add("open:" + key + ":reset=" + reset);
                return t;
            },
            new UsbReaderArbiter.RemoteOwnerHooks() {
                @Override public void onRemoteReaderAvailable(String readerKey, UsbReaderArbiter.CardTransport transport) {
                    events.add("remote_avail:" + readerKey);
                }
                @Override public void onWithdrawRemoteReader(String readerKey) {
                    events.add("remote_withdraw:" + readerKey);
                }
                @Override public boolean isRemoteBusy(String readerKey) {
                    return remoteBusy.get();
                }
            },
            new UsbReaderArbiter.LocalOwnerHooks() {
                @Override public void onLocalReaderAvailable(String readerKey) {
                    events.add("local_avail:" + readerKey);
                }
                @Override public void onTeardownLocalReader(String readerKey, boolean forceEndCall) {
                    events.add("local_teardown:" + readerKey + ":force=" + forceEndCall);
                    if (forceEndCall) localCallActive.set(false);
                }
                @Override public boolean isLocalCallActive(String readerKey) {
                    return localCallActive.get();
                }
            }
        );
    }

    @Test
    public void strictSingleOwnerMutualExclusionUnderConcurrentThreads() throws Exception {
        Harness h = new Harness();
        h.defaultTransmitDelayMs = 1L;
        UsbReaderArbiter.ReaderSnapshot initial = h.arbiter.onAttached(KEY, "CCID Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, initial.state);
        assertEquals(1, h.liveTransports.get());

        ExecutorService pool = Executors.newFixedThreadPool(6);
        try {
            CountDownLatch start = new CountDownLatch(1);
            List<Future<?>> futures = new ArrayList<>();
            for (int i = 0; i < 4; i++) {
                final int idx = i;
                futures.add(pool.submit(() -> {
                    start.await(5, TimeUnit.SECONDS);
                    for (int n = 0; n < 25; n++) {
                        try {
                            h.arbiter.transmitLocalApdu(KEY, "worker-" + idx, UsbReaderArbiter.ApduClass.READ_INFO, new byte[]{0x00, (byte) 0xA4});
                        } catch (IOException ignored) {
                            // Expected during mode switches
                        }
                        Thread.sleep(2);
                    }
                    return null;
                }));
            }
            futures.add(pool.submit(() -> {
                start.await(5, TimeUnit.SECONDS);
                for (int n = 0; n < 6; n++) {
                    UsbReaderArbiter.OwnerMode target = (n % 2 == 0)
                        ? UsbReaderArbiter.OwnerMode.REMOTE_SHARED
                        : UsbReaderArbiter.OwnerMode.LOCAL_OWNED;
                    try {
                        h.arbiter.switchMode(KEY, target, false);
                    } catch (UsbReaderArbiter.BusyException ignored) {
                    }
                    Thread.sleep(8);
                }
                return null;
            }));
            start.countDown();
            for (Future<?> f : futures) f.get(15, TimeUnit.SECONDS);
        } finally {
            pool.shutdownNow();
        }

        // At no point may two open CardTransports coexist for the same readerKey
        assertEquals(1, h.maxLiveTransports.get());
        assertEquals(1, h.liveTransports.get());
        assertTrue(h.globalTotalTransmits.get() > 0);
        assertEquals(1, h.globalMaxConcurrentTransmits.get());
    }

    @Test
    public void euiccWriteBarrierBlocksVowifiAuthAndReadInfoUntilReleased() throws Exception {
        Harness h = new Harness();
        h.arbiter.onAttached(KEY, "eUICC Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        ExecutorService pool = Executors.newFixedThreadPool(2);
        try {
            List<String> order = Collections.synchronizedList(new ArrayList<>());
            CountDownLatch authWaiting = new CountDownLatch(1);
            try (UsbReaderArbiter.BarrierLease barrier = h.arbiter.beginEuiccWriteBarrier(KEY, "esim-download", 5000L)) {
                assertTrue(h.arbiter.snapshot(KEY).barrierActive);
                Future<byte[]> blockedAuth = pool.submit(() -> {
                    authWaiting.countDown();
                    byte[] resp = h.arbiter.transmitLocalApdu(KEY, "vowifi", UsbReaderArbiter.ApduClass.VOWIFI_AUTH, new byte[]{0x00, (byte) 0x88});
                    order.add("vowifi_auth_done");
                    return resp;
                });
                assertTrue(authWaiting.await(2, TimeUnit.SECONDS));
                // Give auth thread time to enter wait loop and confirm it is blocked by barrier
                Thread.sleep(100);
                assertFalse(blockedAuth.isDone());

                // EUICC_WRITE leases still run inside the barrier owner
                byte[] writeResp = h.arbiter.transmitLocalApdu(KEY, "esim", UsbReaderArbiter.ApduClass.EUICC_WRITE, new byte[]{(byte) 0x80, (byte) 0xE2});
                assertEquals(4, writeResp.length);
                order.add("euicc_write_done");
                assertFalse(blockedAuth.isDone());
            }
            // Once barrier is closed, blocked VOWIFI_AUTH proceeds cleanly
            Thread.sleep(50);
            assertEquals(2, order.size());
            assertEquals("euicc_write_done", order.get(0));
            assertEquals("vowifi_auth_done", order.get(1));
        } finally {
            pool.shutdownNow();
        }
    }

    @Test
    public void busySwitchRejectsDuringEuiccBarrierLocalCallAndRemoteBusy() throws Exception {
        Harness h = new Harness();
        h.arbiter.onAttached(KEY, "Dual Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        // 1. Busy guard during active EUICC_WRITE barrier
        try (UsbReaderArbiter.BarrierLease ignored = h.arbiter.beginEuiccWriteBarrier(KEY, "esim-delete", 5000L)) {
            UsbReaderArbiter.BusyException ex = assertThrows(UsbReaderArbiter.BusyException.class,
                () -> h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, true));
            assertEquals("esim_write_in_progress", ex.reasonCode);
        }

        // 2. Busy guard during active local VoWiFi call (non-forced rejected, forced succeeds)
        h.localCallActive.set(true);
        UsbReaderArbiter.BusyException callEx = assertThrows(UsbReaderArbiter.BusyException.class,
            () -> h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false));
        assertEquals("local_call_active", callEx.reasonCode);

        UsbReaderArbiter.ReaderSnapshot forced = h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, true);
        assertEquals(UsbReaderArbiter.ReaderState.REMOTE_SHARED, forced.state);
        assertFalse(h.localCallActive.get());

        // 3. Busy guard during active remote AKA/readback
        h.remoteBusy.set(true);
        UsbReaderArbiter.BusyException remoteEx = assertThrows(UsbReaderArbiter.BusyException.class,
            () -> h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.LOCAL_OWNED, false));
        assertEquals("remote_aka_or_readback_active", remoteEx.reasonCode);
        h.remoteBusy.set(false);
    }

    @Test
    public void cleanSwitchTeardownReopenSequenceAndImmediateDetachCleanup() throws Exception {
        Harness h = new Harness();
        h.arbiter.onAttached(KEY, "Smart Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        h.events.clear();

        UsbReaderArbiter.ReaderSnapshot toRemote = h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false);
        assertEquals(UsbReaderArbiter.ReaderState.REMOTE_SHARED, toRemote.state);
        assertEquals(UsbReaderArbiter.OwnerMode.REMOTE_SHARED, toRemote.ownerMode);
        assertEquals("3B9F00", toRemote.atrHex);
        assertEquals(1, h.liveTransports.get());

        int localTeardownIdx = h.events.indexOf("local_teardown:" + KEY + ":force=false");
        int closeIdx = h.events.indexOf("close:" + KEY);
        int openIdx = h.events.indexOf("open:" + KEY + ":reset=false");
        int remoteAvailIdx = h.events.indexOf("remote_avail:" + KEY);
        assertTrue(localTeardownIdx >= 0 && closeIdx > localTeardownIdx && openIdx > closeIdx && remoteAvailIdx > openIdx);

        h.events.clear();
        UsbReaderArbiter.ReaderSnapshot toLocal = h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.LOCAL_OWNED, false);
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, toLocal.state);
        int withdrawIdx = h.events.indexOf("remote_withdraw:" + KEY);
        int close2Idx = h.events.indexOf("close:" + KEY);
        int open2Idx = h.events.indexOf("open:" + KEY + ":reset=false");
        int localAvailIdx = h.events.indexOf("local_avail:" + KEY);
        assertTrue(withdrawIdx >= 0 && close2Idx > withdrawIdx && open2Idx > close2Idx && localAvailIdx > open2Idx);

        // Detach immediately closes transport, cancels waiting APDU leases, and tears down local owner
        ExecutorService pool = Executors.newSingleThreadExecutor();
        try {
            try (UsbReaderArbiter.BarrierLease barrier = h.arbiter.beginEuiccWriteBarrier(KEY, "esim-op", 5000L)) {
                CountDownLatch waiting = new CountDownLatch(1);
                Future<Exception> waiter = pool.submit(() -> {
                    waiting.countDown();
                    try {
                        h.arbiter.transmitLocalApdu(KEY, "vowifi", UsbReaderArbiter.ApduClass.VOWIFI_AUTH, new byte[]{0x00});
                        return null;
                    } catch (Exception ex) {
                        return ex;
                    }
                });
                assertTrue(waiting.await(2, TimeUnit.SECONDS));
                Thread.sleep(50);

                h.arbiter.onDetached(KEY);
                Exception cancelled = waiter.get(5, TimeUnit.SECONDS);
                assertNotNull(cancelled);
            }
        } finally {
            pool.shutdownNow();
        }

        UsbReaderArbiter.ReaderSnapshot detached = h.arbiter.snapshot(KEY);
        assertEquals(UsbReaderArbiter.ReaderState.DETACHED, detached.state);
        assertEquals(UsbReaderArbiter.OwnerMode.NONE, detached.ownerMode);
        assertFalse(detached.attached);
        assertEquals(0, h.liveTransports.get());
        assertTrue(h.events.contains("local_teardown:" + KEY + ":force=true"));
    }

    @Test
    public void concurrentOnAttachedNeverOpensMoreThanOneCardTransport() throws Exception {
        AtomicInteger openCount = new AtomicInteger();
        AtomicInteger liveTransports = new AtomicInteger();
        AtomicInteger maxLiveTransports = new AtomicInteger();
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> {
                openCount.incrementAndGet();
                Thread.sleep(40);
                int live = liveTransports.incrementAndGet();
                maxLiveTransports.accumulateAndGet(live, Math::max);
                return new FakeTransport(key, new byte[]{0x3B, (byte) 0x9F, 0x00}) {
                    @Override
                    public void close() {
                        if (closed.compareAndSet(false, true)) {
                            liveTransports.decrementAndGet();
                        }
                    }
                };
            },
            null,
            null
        );

        int threads = 6;
        ExecutorService pool = Executors.newFixedThreadPool(threads);
        try {
            CountDownLatch start = new CountDownLatch(1);
            List<Future<UsbReaderArbiter.ReaderSnapshot>> futures = new ArrayList<>();
            for (int i = 0; i < threads; i++) {
                futures.add(pool.submit(() -> {
                    start.await(5, TimeUnit.SECONDS);
                    return arbiter.onAttached(KEY, "CCID Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
                }));
            }
            start.countDown();
            for (Future<UsbReaderArbiter.ReaderSnapshot> f : futures) {
                UsbReaderArbiter.ReaderSnapshot snap = f.get(10, TimeUnit.SECONDS);
                assertNotNull(snap);
            }
        } finally {
            pool.shutdownNow();
        }

        assertEquals(1, openCount.get());
        assertEquals(1, maxLiveTransports.get());
        assertEquals(1, liveTransports.get());
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, arbiter.snapshot(KEY).state);
    }

    @Test
    public void switchModeRejectedMidVowifiAuthLease() throws Exception {
        Harness h = new Harness();
        h.arbiter.onAttached(KEY, "Auth Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        try (UsbReaderArbiter.ApduLease authLease = h.arbiter.acquireApduLease(
                KEY, "vowifi-aka", UsbReaderArbiter.ApduClass.VOWIFI_AUTH,
                UsbReaderArbiter.OwnerMode.LOCAL_OWNED, 5000L)) {
            assertNotNull(authLease.transport());
            UsbReaderArbiter.BusyException busy = assertThrows(UsbReaderArbiter.BusyException.class,
                () -> h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false));
            assertEquals("vowifi_auth_active", busy.reasonCode);
            assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, h.arbiter.snapshot(KEY).state);
        }

        UsbReaderArbiter.ReaderSnapshot switched = h.arbiter.switchMode(KEY, UsbReaderArbiter.OwnerMode.REMOTE_SHARED, false);
        assertEquals(UsbReaderArbiter.ReaderState.REMOTE_SHARED, switched.state);
    }

    @Test
    public void queuedEuiccWriteBarrierDoesNotDeadlockActiveEuiccWriteLease() throws Exception {
        Harness h = new Harness();
        h.arbiter.onAttached(KEY, "eUICC Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        ExecutorService pool = Executors.newSingleThreadExecutor();
        try {
            Future<Void> queuedBarrierFuture;
            try (UsbReaderArbiter.BarrierLease barrier1 = h.arbiter.beginEuiccWriteBarrier(KEY, "esim-op-1", 5000L)) {
                CountDownLatch secondSubmitted = new CountDownLatch(1);
                queuedBarrierFuture = pool.submit(() -> {
                    secondSubmitted.countDown();
                    try (UsbReaderArbiter.BarrierLease barrier2 = h.arbiter.beginEuiccWriteBarrier(KEY, "esim-op-2", 5000L)) {
                        assertEquals("esim-op-2", barrier2.owner);
                        return null;
                    }
                });
                assertTrue(secondSubmitted.await(2, TimeUnit.SECONDS));
                long deadline = System.currentTimeMillis() + 3000L;
                while (h.arbiter.snapshot(KEY).queueDepth == 0 && System.currentTimeMillis() < deadline) {
                    Thread.sleep(10);
                }
                assertTrue(h.arbiter.snapshot(KEY).queueDepth >= 1);

                // Even with barrier2 queued ahead in e.queue, barrier1's EUICC_WRITE APDU must proceed cleanly
                byte[] reply = h.arbiter.transmitLocalApdu(
                    KEY, "esim-op-1", UsbReaderArbiter.ApduClass.EUICC_WRITE, new byte[]{(byte) 0x80, (byte) 0xE2});
                assertEquals(4, reply.length);
            }
            queuedBarrierFuture.get(5, TimeUnit.SECONDS);
            assertFalse(h.arbiter.snapshot(KEY).barrierActive);
        } finally {
            pool.shutdownNow();
        }
    }

    @Test
    public void localEsimConcurrentLoadInventoryDuringEuiccWriteDoesNotOverwriteApduClass() throws Exception {
        List<UsbReaderArbiter.ApduClass> observedWriteClasses = Collections.synchronizedList(new ArrayList<>());
        AtomicReference<UsbReaderArbiter> arbiterRef = new AtomicReference<>();
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> new FakeTransport(key, new byte[]{0x3B, (byte) 0x9F, 0x00}) {
                @Override
                public byte[] transmit(byte[] command) throws Exception {
                    UsbReaderArbiter.ReaderSnapshot snap = arbiterRef.get().snapshot(key);
                    if (snap != null && snap.barrierActive) {
                        observedWriteClasses.add(snap.activeApduClass);
                    }
                    return super.transmit(command);
                }
            },
            null,
            null
        );
        arbiterRef.set(arbiter);
        arbiter.onAttached(KEY, "eUICC Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        CountDownLatch writeInsideBarrier = new CountDownLatch(1);
        CountDownLatch inventoryLaunched = new CountDownLatch(1);
        AtomicReference<MddCoreBridge.ApduCallbacks> capturedApdu = new AtomicReference<>();
        UsbReaderArbiter.CoreBridgeClient bridge = new UsbReaderArbiter.CoreBridgeClient() {
            @Override
            public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                    MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
                capturedApdu.set(apdu);
                return 7L;
            }
            @Override public void destroyRuntime(long handle) {}
            @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
            @Override public String simReadIdentity(long handle) { return "{\"ok\":true}"; }
            @Override public String esimListProfiles(long handle) {
                try {
                    capturedApdu.get().transmit(new byte[]{0x00, (byte) 0xA4});
                } catch (Exception e) {
                    throw new RuntimeException(e);
                }
                return Json.obj("ok", true, "eid", "89049032001001234500012345678901",
                    "default_smdp", "smdp.carrier.test", "free_nvm_bytes", 65536, "profiles", new JSONArray()).toString();
            }
            @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) {
                writeInsideBarrier.countDown();
                try {
                    assertTrue(inventoryLaunched.await(5, TimeUnit.SECONDS));
                    Thread.sleep(50);
                    capturedApdu.get().transmit(new byte[]{(byte) 0x80, (byte) 0xE2});
                } catch (Exception e) {
                    throw new RuntimeException(e);
                }
                return "{\"ok\":true}";
            }
            @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
            @Override public String esimListNotifications(long handle) { return Json.obj("ok", true, "notifications", new JSONArray()).toString(); }
            @Override public String esimReplayNotification(long handle, String requestJson) { return "{\"ok\":true,\"acknowledged\":true}"; }
            @Override public String esimRemoveNotification(long handle, long sequenceNumber) { return "{\"ok\":true}"; }
            @Override public String esimDownloadProfile(long handle, String requestJson) { return "{\"ok\":true}"; }
            @Override public String vowifiRegister(long handle, String configJson) { return "{\"ok\":true}"; }
            @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
            @Override public String vowifiStatus(long handle) { return "{\"ok\":true}"; }
            @Override public String vowifiDial(long handle, String callId, String callee) { return "{\"ok\":true}"; }
            @Override public String vowifiAnswer(long handle, String callId) { return "{\"ok\":true}"; }
            @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
            @Override public String vowifiHangup(long handle, String callId) { return "{\"ok\":true}"; }
            @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
            @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
            @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
        };

        LocalEsimController ctrl = new LocalEsimController(null, arbiter, bridge, LocalEsimNotificationStore.inMemory());
        ExecutorService pool = Executors.newFixedThreadPool(2);
        try {
            Future<Void> writeFuture = pool.submit(() -> {
                ctrl.setProfileEnabled(KEY, "8944110000000002420", true);
                return null;
            });
            assertTrue(writeInsideBarrier.await(5, TimeUnit.SECONDS));
            Future<LocalEsimController.InventorySnapshot> invFuture = pool.submit(() -> {
                inventoryLaunched.countDown();
                return ctrl.loadInventory(KEY);
            });

            writeFuture.get(10, TimeUnit.SECONDS);
            LocalEsimController.InventorySnapshot snap = invFuture.get(10, TimeUnit.SECONDS);
            assertNotNull(snap);
            assertEquals(Collections.singletonList(UsbReaderArbiter.ApduClass.EUICC_WRITE), observedWriteClasses);
        } finally {
            pool.shutdownNow();
        }
    }

    @Test
    public void onAttachedAutoResetsWedgedCcidReaderOnColdStartWriteTimeout() throws Exception {
        AtomicInteger normalOpenCalls = new AtomicInteger();
        AtomicInteger resetOpenCalls = new AtomicInteger();
        List<String> events = Collections.synchronizedList(new ArrayList<>());
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> {
                if (!reset) {
                    normalOpenCalls.incrementAndGet();
                    throw new UsbCard.WriteFailure(0x62, -110, 2000L);
                }
                resetOpenCalls.incrementAndGet();
                return new FakeTransport(key, new byte[]{0x3B, (byte) 0x9F, 0x00});
            },
            null,
            new UsbReaderArbiter.LocalOwnerHooks() {
                @Override public void onLocalReaderAvailable(String readerKey) {
                    events.add("local_avail:" + readerKey);
                }
                @Override public void onTeardownLocalReader(String readerKey, boolean forceEndCall) {}
                @Override public boolean isLocalCallActive(String readerKey) { return false; }
            }
        );

        UsbReaderArbiter.ReaderSnapshot snap = arbiter.onAttached(
            KEY, "EMV Smartcard Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        assertEquals("Cold-start WriteFailure(-110) must auto-escalate to USB port reset and enter LOCAL_OWNED",
            UsbReaderArbiter.ReaderState.LOCAL_OWNED, snap.state);
        assertEquals(UsbReaderArbiter.OwnerMode.LOCAL_OWNED, snap.ownerMode);
        assertEquals(1, normalOpenCalls.get());
        assertEquals(1, resetOpenCalls.get());
        assertTrue("Recovered cold-start reader must notify local_avail",
            events.contains("local_avail:" + KEY));
    }
}
