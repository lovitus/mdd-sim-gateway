package com.lovitus.mddagent.usb;

import com.lovitus.mddagent.nativebridge.MddCoreBridge;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Single-owner USB CCID reader arbiter adapted from vohive/internal/apduarbiter/arbiter.go.
 * Guarantees at most one CardTransport per readerKey, mutual exclusion between REMOTE_SHARED
 * (/v1/agent/ws) and LOCAL_OWNED (euicc-go + vowifi-go), and intra-local APDU priority barrier
 * (EUICC_WRITE > VOWIFI_AUTH > READ_INFO).
 */
public final class UsbReaderArbiter {
    public enum ReaderState {
        DETACHED,
        ACQUIRING_USB,
        REMOTE_SHARED,
        LOCAL_OWNED,
        SWITCHING,
        ERROR_RECOVERY
    }

    public enum OwnerMode {
        NONE,
        LOCAL_OWNED,
        REMOTE_SHARED
    }

    public enum ApduClass {
        EUICC_WRITE(3),
        VOWIFI_AUTH(2),
        READ_INFO(1);

        public final int priority;

        ApduClass(int priority) {
            this.priority = priority;
        }
    }

    public interface CardTransport extends AutoCloseable {
        byte[] transmit(byte[] command) throws Exception;
        void select(String application) throws Exception;
        byte[] getAtr();
        long getInsertionGeneration();
        boolean isClosed();
        void status() throws Exception;
        default String transportType() { return "usb"; }
        @Override
        void close();
    }

    public interface UsbTransportFactory {
        CardTransport open(String readerKey, boolean reset) throws Exception;
    }

    /** Seam for pluggable card transports (USB CCID, OMAPI, future BLE CCID). */
    public interface CardTransportFactory extends UsbTransportFactory {
    }

    public interface CoreBridgeClient {
        long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                         MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson);
        void destroyRuntime(long handle);
        int updateDnsServers(long handle, String dnsServersJson);
        String simReadIdentity(long handle);
        String esimListProfiles(long handle);
        String esimSetProfileState(long handle, String iccid, boolean enabled);
        default String esimSetNickname(long handle, String requestJson) { return "{\"ok\":true}"; }
        String esimDeleteProfile(long handle, String iccid);
        String esimListNotifications(long handle);
        String esimReplayNotification(long handle, String requestJson);
        String esimRemoveNotification(long handle, long sequenceNumber);
        String esimDownloadProfile(long handle, String requestJson);
        default String vowifiResolveCarrierCompat(String configJson) { return "{\"ok\":false}"; }
        default String proxyTest(long handle, String requestJson) { return "{\"ok\":false,\"error\":\"unavailable\"}"; }
        default String proxyPoolOp(String requestJson) { return "{\"ok\":false,\"error\":\"unavailable\"}"; }
        String vowifiRegister(long handle, String configJson);
        String vowifiUnregister(long handle);
        String vowifiStatus(long handle);
        String vowifiDial(long handle, String callId, String callee);
        String vowifiAnswer(long handle, String callId);
        String vowifiReject(long handle, String callId);
        String vowifiHangup(long handle, String callId);
        String vowifiSendDtmf(long handle, String callId, String signal, int durationMs);
        String vowifiSendSms(long handle, String messageId, String recipient, String body);
        int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length);
    }

    public static final class RealCoreBridgeClient implements CoreBridgeClient {
        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            return MddCoreBridge.initRuntime(apdu, audio, events, dns, dnsServersJson);
        }
        @Override
        public void destroyRuntime(long handle) { MddCoreBridge.destroyRuntime(handle); }
        @Override
        public int updateDnsServers(long handle, String dnsServersJson) { return MddCoreBridge.updateDnsServers(handle, dnsServersJson); }
        @Override
        public String simReadIdentity(long handle) { return MddCoreBridge.simReadIdentity(handle); }
        @Override
        public String esimListProfiles(long handle) { return MddCoreBridge.esimListProfiles(handle); }
        @Override
        public String esimSetProfileState(long handle, String iccid, boolean enabled) { return MddCoreBridge.esimSetProfileState(handle, iccid, enabled); }
        @Override
        public String esimSetNickname(long handle, String requestJson) { return MddCoreBridge.esimSetNickname(handle, requestJson); }
        @Override
        public String esimDeleteProfile(long handle, String iccid) { return MddCoreBridge.esimDeleteProfile(handle, iccid); }
        @Override
        public String esimListNotifications(long handle) { return MddCoreBridge.esimListNotifications(handle); }
        @Override
        public String esimReplayNotification(long handle, String requestJson) { return MddCoreBridge.esimReplayNotification(handle, requestJson); }
        @Override
        public String esimRemoveNotification(long handle, long sequenceNumber) { return MddCoreBridge.esimRemoveNotification(handle, sequenceNumber); }
        @Override
        public String esimDownloadProfile(long handle, String requestJson) { return MddCoreBridge.esimDownloadProfile(handle, requestJson); }
        @Override
        public String vowifiResolveCarrierCompat(String configJson) { return MddCoreBridge.vowifiResolveCarrierCompat(configJson); }
        @Override
        public String proxyTest(long handle, String requestJson) { return MddCoreBridge.proxyTest(handle, requestJson); }
        @Override
        public String proxyPoolOp(String requestJson) { return MddCoreBridge.proxyPoolOp(requestJson); }
        @Override
        public String vowifiRegister(long handle, String configJson) { return MddCoreBridge.vowifiRegister(handle, configJson); }
        @Override
        public String vowifiUnregister(long handle) { return MddCoreBridge.vowifiUnregister(handle); }
        @Override
        public String vowifiStatus(long handle) { return MddCoreBridge.vowifiStatus(handle); }
        @Override
        public String vowifiDial(long handle, String callId, String callee) { return MddCoreBridge.vowifiDial(handle, callId, callee); }
        @Override
        public String vowifiAnswer(long handle, String callId) { return MddCoreBridge.vowifiAnswer(handle, callId); }
        @Override
        public String vowifiReject(long handle, String callId) { return MddCoreBridge.vowifiReject(handle, callId); }
        @Override
        public String vowifiHangup(long handle, String callId) { return MddCoreBridge.vowifiHangup(handle, callId); }
        @Override
        public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return MddCoreBridge.vowifiSendDtmf(handle, callId, signal, durationMs); }
        @Override
        public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return MddCoreBridge.vowifiSendSms(handle, messageId, recipient, body); }
        @Override
        public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return MddCoreBridge.pushUplinkPcm(handle, sampleRate, pcm, length); }
    }

    public interface RemoteOwnerHooks {
        void onRemoteReaderAvailable(String readerKey, CardTransport transport);
        void onWithdrawRemoteReader(String readerKey);
        boolean isRemoteBusy(String readerKey);
    }

    public interface LocalOwnerHooks {
        void onLocalReaderAvailable(String readerKey);
        void onTeardownLocalReader(String readerKey, boolean forceEndCall) throws Exception;
        boolean isLocalCallActive(String readerKey);
    }

    public interface StateListener {
        void onReaderStateChanged(ReaderSnapshot snapshot);
    }

    public static final class BusyException extends IOException {
        public final String reasonCode;

        public BusyException(String reasonCode, String message) {
            super(message);
            this.reasonCode = reasonCode;
        }
    }

    /** Marker preserved across R8 minification for recoverable USB CCID transport stalls (e.g. -ETIMEDOUT/-110). */
    public interface RecoverableUsbIoException {
        default boolean isRecoverableUsbIo() {
            return true;
        }
    }

    public static boolean isRecoverableUsbIoFailureMessage(String message) {
        if (message == null || message.isEmpty()) return false;
        String lower = message.toLowerCase(Locale.ROOT);
        if (lower.contains("native_library") || lower.contains("device_shape") || lower.contains("permission")) {
            return false;
        }
        return lower.contains("usb write failed")
            || lower.contains("usb read failed")
            || lower.contains("usb response timeout")
            || lower.contains("incomplete ccid response")
            || lower.contains("ccid stale response")
            || lower.contains("usb card transport unavailable")
            || lower.contains("reader closed");
    }

    public static boolean isRecoverableUsbIoFailure(Throwable t) {
        Throwable cur = t;
        for (int depth = 0; cur != null && depth < 16; depth++, cur = cur.getCause()) {
            if (cur instanceof RecoverableUsbIoException) {
                return ((RecoverableUsbIoException) cur).isRecoverableUsbIo();
            }
            if (isRecoverableUsbIoFailureMessage(cur.getMessage())) {
                return true;
            }
        }
        return false;
    }

    public static final class ReaderSnapshot {
        public final String readerKey;
        public final String label;
        public final ReaderState state;
        public final OwnerMode ownerMode;
        public final boolean attached;
        public final boolean hasPermission;
        public final ApduClass activeApduClass;
        public final boolean barrierActive;
        public final String barrierOwner;
        public final String atrHex;
        public final String lastError;
        public final int queueDepth;
        public final String transportType;
        public final String resetStage;
        public final long ownershipGeneration;
        public final long insertionGeneration;
        public final boolean barrierQueued;
        public final boolean transitionPending;
        public final OwnerMode intendedOwnerMode;

        ReaderSnapshot(ReaderEntry e) {
            this(
                e.readerKey, e.label, e.state, e.ownerMode, e.attached, e.hasPermission,
                e.activeLease == null ? null : e.activeLease.apduClass,
                e.activeBarrier != null,
                e.activeBarrier == null ? "" : e.activeBarrier.owner,
                e.atrHex, e.lastError, e.queue.size(),
                (e.card != null ? e.card.transportType() : e.lastTransportType),
                extractResetStage(e.lastFailure),
                e.generation,
                e.card != null ? e.card.getInsertionGeneration() : 0L,
                hasQueuedBarrierLocked(e),
                isTransitionPendingLocked(e),
                e.intendedOwnerMode
            );
        }

        public ReaderSnapshot(String readerKey, String label, ReaderState state, OwnerMode ownerMode,
                              boolean attached, boolean hasPermission, ApduClass activeApduClass,
                              boolean barrierActive, String barrierOwner, String atrHex, String lastError,
                              int queueDepth, String transportType, String resetStage,
                              long ownershipGeneration, long insertionGeneration, boolean barrierQueued) {
            this(readerKey, label, state, ownerMode, attached, hasPermission, activeApduClass,
                barrierActive, barrierOwner, atrHex, lastError, queueDepth, transportType, resetStage,
                ownershipGeneration, insertionGeneration, barrierQueued, false, ownerMode);
        }

        public ReaderSnapshot(String readerKey, String label, ReaderState state, OwnerMode ownerMode,
                              boolean attached, boolean hasPermission, ApduClass activeApduClass,
                              boolean barrierActive, String barrierOwner, String atrHex, String lastError,
                              int queueDepth, String transportType, String resetStage,
                              long ownershipGeneration, long insertionGeneration, boolean barrierQueued,
                              boolean transitionPending) {
            this(readerKey, label, state, ownerMode, attached, hasPermission, activeApduClass,
                barrierActive, barrierOwner, atrHex, lastError, queueDepth, transportType, resetStage,
                ownershipGeneration, insertionGeneration, barrierQueued, transitionPending, ownerMode);
        }

        public ReaderSnapshot(String readerKey, String label, ReaderState state, OwnerMode ownerMode,
                              boolean attached, boolean hasPermission, ApduClass activeApduClass,
                              boolean barrierActive, String barrierOwner, String atrHex, String lastError,
                              int queueDepth, String transportType, String resetStage,
                              long ownershipGeneration, long insertionGeneration, boolean barrierQueued,
                              boolean transitionPending, OwnerMode intendedOwnerMode) {
            this.readerKey = readerKey == null ? "" : readerKey;
            this.label = label == null ? "" : label;
            this.state = state == null ? ReaderState.DETACHED : state;
            this.ownerMode = ownerMode == null ? OwnerMode.NONE : ownerMode;
            this.attached = attached;
            this.hasPermission = hasPermission;
            this.activeApduClass = activeApduClass;
            this.barrierActive = barrierActive;
            this.barrierOwner = barrierOwner == null ? "" : barrierOwner;
            this.atrHex = atrHex == null ? "" : atrHex;
            this.lastError = lastError == null ? "" : lastError;
            this.queueDepth = queueDepth;
            this.transportType = (transportType == null || transportType.isEmpty()) ? "usb" : transportType;
            this.resetStage = resetStage == null ? "" : resetStage;
            this.ownershipGeneration = ownershipGeneration;
            this.insertionGeneration = insertionGeneration;
            this.barrierQueued = barrierQueued;
            this.transitionPending = transitionPending;
            this.intendedOwnerMode = intendedOwnerMode == null ? this.ownerMode : intendedOwnerMode;
        }

        public boolean hasActiveOrQueuedBarrier() {
            return barrierActive || barrierQueued || activeApduClass == ApduClass.EUICC_WRITE;
        }

        public boolean isLocalOwnedOrRecoverable() {
            return attached && hasPermission && (state == ReaderState.LOCAL_OWNED
                || (state == ReaderState.ERROR_RECOVERY && intendedOwnerMode == OwnerMode.LOCAL_OWNED));
        }

        static String extractResetStage(Exception failure) {
            Throwable cur = failure;
            while (cur != null) {
                if (cur instanceof com.lovitus.mddagent.UsbRecovery.Failure) {
                    String s = ((com.lovitus.mddagent.UsbRecovery.Failure) cur).stage;
                    return s == null ? "" : s;
                }
                cur = cur.getCause();
            }
            return "";
        }
    }

    public final class ApduLease implements AutoCloseable {
        private final ReaderEntry entry;
        private final long id;
        private final long expectedOwnershipGen;
        private final long expectedInsertionGen;
        public final ApduClass apduClass;
        public final String owner;
        private final AtomicBoolean released = new AtomicBoolean();

        ApduLease(ReaderEntry entry, long id, ApduClass apduClass, String owner) {
            this(entry, id, 0L, 0L, apduClass, owner);
        }

        ApduLease(ReaderEntry entry, long id, long expectedOwnershipGen, long expectedInsertionGen,
                  ApduClass apduClass, String owner) {
            this.entry = entry;
            this.id = id;
            this.expectedOwnershipGen = expectedOwnershipGen;
            this.expectedInsertionGen = expectedInsertionGen;
            this.apduClass = apduClass;
            this.owner = owner;
        }

        public CardTransport transport() throws IOException {
            synchronized (entry.lock) {
                if (released.get() || entry.activeLease == null || entry.activeLease.id != id || entry.card == null) {
                    throw new IOException("APDU lease no longer active");
                }
                if (expectedOwnershipGen > 0L && entry.generation != expectedOwnershipGen) {
                    throw new IOException("Reader ownership generation changed");
                }
                if (expectedInsertionGen > 0L && entry.card.getInsertionGeneration() != expectedInsertionGen) {
                    throw new IOException("SIM card insertion generation changed");
                }
                return entry.card;
            }
        }

        @Override
        public void close() {
            if (!released.compareAndSet(false, true)) return;
            synchronized (entry.lock) {
                if (entry.activeLease != null && entry.activeLease.id == id) {
                    entry.activeLease = null;
                    entry.lock.notifyAll();
                }
            }
            notifyListeners(entry);
        }
    }

    public final class BarrierLease implements AutoCloseable {
        private final ReaderEntry entry;
        private final long id;
        public final String owner;
        private final AtomicBoolean released = new AtomicBoolean();

        BarrierLease(ReaderEntry entry, long id, String owner) {
            this.entry = entry;
            this.id = id;
            this.owner = owner;
        }

        @Override
        public void close() {
            if (!released.compareAndSet(false, true)) return;
            synchronized (entry.lock) {
                if (entry.activeBarrier != null && entry.activeBarrier.id == id) {
                    entry.activeBarrier = null;
                    entry.lock.notifyAll();
                }
            }
            notifyListeners(entry);
        }
    }

    private static final long TRANSPORT_AGING_MS = 500L;

    private static final class WaitTicket {
        final long id;
        final String owner;
        final ApduClass apduClass;
        final boolean isBarrier;
        final long enqueuedAtMs;

        WaitTicket(long id, String owner, ApduClass apduClass, boolean isBarrier, long enqueuedAtMs) {
            this.id = id;
            this.owner = owner;
            this.apduClass = apduClass;
            this.isBarrier = isBarrier;
            this.enqueuedAtMs = enqueuedAtMs;
        }
    }

    private static final class ActiveLease {
        final long id;
        final String owner;
        final ApduClass apduClass;

        ActiveLease(long id, String owner, ApduClass apduClass) {
            this.id = id;
            this.owner = owner;
            this.apduClass = apduClass;
        }
    }

    private static final class ActiveBarrier {
        final long id;
        final String owner;

        ActiveBarrier(long id, String owner) {
            this.id = id;
            this.owner = owner;
        }
    }

    private static final class ReaderEntry {
        final Object lock = new Object();
        final Object acquireLock = new Object();
        final String readerKey;
        String label;
        ReaderState state = ReaderState.DETACHED;
        OwnerMode ownerMode = OwnerMode.NONE;
        OwnerMode intendedOwnerMode = OwnerMode.NONE;
        boolean attached;
        boolean hasPermission;
        boolean acquiringInFlight;
        long transitionReserveId;
        long transitionReserveGen;
        CardTransport card;
        String atrHex = "";
        String lastTransportType = "usb";
        String lastError = "";
        Exception lastFailure;
        ActiveLease activeLease;
        ActiveBarrier activeBarrier;
        final List<WaitTicket> queue = new ArrayList<>();
        long generation;

        ReaderEntry(String readerKey, String label) {
            this.readerKey = readerKey;
            this.label = label == null ? readerKey : label;
        }
    }

    private final AtomicLong seq = new AtomicLong();
    private final Map<String, ReaderEntry> readers = new LinkedHashMap<>();
    private final CopyOnWriteArrayList<StateListener> listeners = new CopyOnWriteArrayList<>();

    private volatile UsbTransportFactory transportFactory;
    private volatile RemoteOwnerHooks remoteHooks;
    private volatile LocalOwnerHooks localHooks;

    public UsbReaderArbiter(UsbTransportFactory transportFactory,
                            RemoteOwnerHooks remoteHooks,
                            LocalOwnerHooks localHooks) {
        this.transportFactory = transportFactory;
        this.remoteHooks = remoteHooks;
        this.localHooks = localHooks;
    }

    public void setHooks(UsbTransportFactory transportFactory,
                         RemoteOwnerHooks remoteHooks,
                         LocalOwnerHooks localHooks) {
        if (transportFactory != null) this.transportFactory = transportFactory;
        if (remoteHooks != null) this.remoteHooks = remoteHooks;
        if (localHooks != null) this.localHooks = localHooks;
    }

    public void addListener(StateListener listener) {
        if (listener != null) listeners.addIfAbsent(listener);
    }

    public void removeListener(StateListener listener) {
        listeners.remove(listener);
    }

    private static boolean isTransitionPendingLocked(ReaderEntry e) {
        return e.transitionReserveId != 0L && e.transitionReserveGen == e.generation;
    }

    private ReaderEntry entryFor(String readerKey, String label) {
        synchronized (readers) {
            ReaderEntry e = readers.get(readerKey);
            if (e == null) {
                e = new ReaderEntry(readerKey, label);
                readers.put(readerKey, e);
            } else if (label != null && !label.isEmpty()) {
                e.label = label;
            }
            return e;
        }
    }

    private ReaderEntry getEntry(String readerKey) {
        synchronized (readers) {
            return readers.get(readerKey);
        }
    }

    public ReaderSnapshot snapshot(String readerKey) {
        ReaderEntry e = getEntry(readerKey);
        if (e == null) return null;
        synchronized (e.lock) {
            return new ReaderSnapshot(e);
        }
    }

    public List<ReaderSnapshot> snapshots() {
        List<ReaderEntry> copy;
        synchronized (readers) {
            copy = new ArrayList<>(readers.values());
        }
        List<ReaderSnapshot> out = new ArrayList<>(copy.size());
        for (ReaderEntry e : copy) {
            synchronized (e.lock) {
                out.add(new ReaderSnapshot(e));
            }
        }
        return Collections.unmodifiableList(out);
    }

    public boolean hasAnyEuiccWriteBarrier() {
        List<ReaderEntry> copy;
        synchronized (readers) {
            copy = new ArrayList<>(readers.values());
        }
        for (ReaderEntry e : copy) {
            synchronized (e.lock) {
                if (e.activeBarrier != null
                        || hasQueuedBarrierLocked(e)
                        || (e.activeLease != null && e.activeLease.apduClass == ApduClass.EUICC_WRITE)) {
                    return true;
                }
            }
        }
        return false;
    }

    /**
     * Registers or refreshes an attached CCID reader.
     * If hasPermission == true and reader is not already owned, immediately acquires the single
     * CardTransport and enters targetMode (LOCAL_OWNED or REMOTE_SHARED) with zero confirmation prompt.
     */
    public ReaderSnapshot onAttached(String readerKey, String label, boolean hasPermission, OwnerMode targetMode) {
        if (readerKey == null || readerKey.isEmpty()) {
            throw new IllegalArgumentException("readerKey required");
        }
        OwnerMode desired = targetMode == OwnerMode.REMOTE_SHARED ? OwnerMode.REMOTE_SHARED : OwnerMode.LOCAL_OWNED;
        ReaderEntry e = entryFor(readerKey, label);
        boolean shouldAcquire = false;
        long expectedGen = 0L;
        synchronized (e.lock) {
            e.attached = true;
            e.hasPermission = hasPermission;
            if (!hasPermission) {
                e.acquiringInFlight = false;
                e.generation++;
                closeCardLocked(e);
                e.state = ReaderState.ACQUIRING_USB;
                e.ownerMode = OwnerMode.NONE;
                e.intendedOwnerMode = OwnerMode.NONE;
                e.lastError = "";
            } else if (e.state == ReaderState.SWITCHING || e.acquiringInFlight) {
                // Do not clobber an active mode switch or start a duplicate acquire.
                shouldAcquire = false;
            } else if (e.state == ReaderState.DETACHED || e.state == ReaderState.ACQUIRING_USB
                    || e.state == ReaderState.ERROR_RECOVERY || e.card == null || e.card.isClosed()) {
                e.state = ReaderState.ACQUIRING_USB;
                e.intendedOwnerMode = desired;
                e.acquiringInFlight = true;
                e.lastError = "";
                expectedGen = ++e.generation;
                shouldAcquire = true;
            } else if (e.intendedOwnerMode == OwnerMode.NONE && e.ownerMode != OwnerMode.NONE) {
                e.intendedOwnerMode = e.ownerMode;
            }
        }
        notifyListeners(e);
        if (shouldAcquire) {
            acquireAndEnterMode(e, desired, false, expectedGen);
        }
        synchronized (e.lock) {
            return new ReaderSnapshot(e);
        }
    }

    public ReaderSnapshot onPermissionGranted(String readerKey, String label, OwnerMode targetMode) {
        return onAttached(readerKey, label, true, targetMode);
    }

    /**
     * Immediately transitions the reader to DETACHED, cancels pending APDU waiters,
     * terminates local VoWiFi bound to that reader, and withdraws remote reader inventory.
     */
    public void onDetached(String readerKey) {
        if (readerKey == null || readerKey.isEmpty()) return;
        ReaderEntry e = getEntry(readerKey);
        if (e == null) return;
        OwnerMode priorOwner;
        synchronized (e.lock) {
            priorOwner = e.ownerMode;
            e.attached = false;
            e.hasPermission = false;
            e.acquiringInFlight = false;
            e.transitionReserveId = 0L;
            e.transitionReserveGen = 0L;
            e.state = ReaderState.DETACHED;
            e.ownerMode = OwnerMode.NONE;
            e.intendedOwnerMode = OwnerMode.NONE;
            e.activeBarrier = null;
            e.activeLease = null;
            e.queue.clear();
            e.generation++;
            closeCardLocked(e);
            e.lock.notifyAll();
        }
        notifyListeners(e);

        if (priorOwner == OwnerMode.LOCAL_OWNED || priorOwner == OwnerMode.NONE) {
            LocalOwnerHooks lh = localHooks;
            if (lh != null) {
                try {
                    lh.onTeardownLocalReader(readerKey, true);
                } catch (Exception ignored) {
                }
            }
        }
        if (priorOwner == OwnerMode.REMOTE_SHARED || priorOwner == OwnerMode.NONE) {
            RemoteOwnerHooks rh = remoteHooks;
            if (rh != null) {
                rh.onWithdrawRemoteReader(readerKey);
            }
        }
    }

    /**
     * Safely switches ownership between LOCAL_OWNED and REMOTE_SHARED.
     * Rejects with BusyException if REMOTE_SHARED has active AKA/readback, LOCAL_OWNED holds an
     * EUICC_WRITE barrier, or local VoWiFi call is active (unless force == true).
     */
    public ReaderSnapshot switchMode(String readerKey, OwnerMode targetMode, boolean force) throws Exception {
        if (targetMode != OwnerMode.LOCAL_OWNED && targetMode != OwnerMode.REMOTE_SHARED) {
            throw new IllegalArgumentException("Target mode must be LOCAL_OWNED or REMOTE_SHARED");
        }
        ReaderEntry e = getEntry(readerKey);
        if (e == null) {
            throw new IOException("Reader is not attached");
        }

        OwnerMode previousMode;
        long switchGeneration;
        final long reserveId = seq.incrementAndGet();
        final long reserveGen;
        boolean reserved = false;
        synchronized (e.lock) {
            if (!e.attached) {
                throw new IOException("Reader is detached");
            }
            if (!e.hasPermission) {
                throw new IOException("USB permission not granted");
            }
            if (e.state == ReaderState.SWITCHING || isTransitionPendingLocked(e)) {
                throw new BusyException("switch_in_progress", "Mode switch already in progress");
            }
            if (e.ownerMode == targetMode && e.state == modeToState(targetMode)
                    && e.card != null && !e.card.isClosed()) {
                return new ReaderSnapshot(e);
            }
            if (e.activeBarrier != null || hasQueuedBarrierLocked(e)) {
                throw new BusyException("esim_write_in_progress",
                    "Cannot switch mode while eSIM write operation is active");
            }
            if (e.ownerMode == OwnerMode.REMOTE_SHARED) {
                RemoteOwnerHooks rh = remoteHooks;
                if ((rh != null && rh.isRemoteBusy(readerKey)) || e.activeLease != null) {
                    throw new BusyException("remote_aka_or_readback_active",
                        "Cannot switch mode while remote SIM authentication or readback is active");
                }
            }
            if (e.ownerMode == OwnerMode.LOCAL_OWNED) {
                LocalOwnerHooks lh = localHooks;
                if (!force && lh != null && lh.isLocalCallActive(readerKey)) {
                    throw new BusyException("local_call_active",
                        "Active local VoWiFi call must be ended before switching to remote mode");
                }
                if (e.activeLease != null) {
                    if (e.activeLease.apduClass == ApduClass.EUICC_WRITE) {
                        throw new BusyException("esim_write_in_progress",
                            "Cannot switch mode while eSIM write operation is active");
                    }
                    if (!force) {
                        throw new BusyException(
                            e.activeLease.apduClass == ApduClass.VOWIFI_AUTH
                                ? "vowifi_auth_active" : "apdu_active",
                            "Cannot switch mode while a local APDU operation is active");
                    }
                }
            }
            previousMode = e.ownerMode;
            // Reserve the transition bound to (reserveId, reserveGen) WITHOUT mutating committed
            // e.state or e.generation yet. If the reader detaches/reattaches or a call enters
            // admission, we detect generation drift or roll back cleanly without disturbing e.generation.
            reserveGen = e.generation;
            e.transitionReserveId = reserveId;
            e.transitionReserveGen = reserveGen;
            reserved = true;
        }
        try {
            if (previousMode == OwnerMode.LOCAL_OWNED && !force) {
                LocalOwnerHooks lh = localHooks;
                if (lh != null && lh.isLocalCallActive(readerKey)) {
                    throw new BusyException("local_call_active",
                        "Active local VoWiFi call must be ended before switching to remote mode");
                }
            }
            synchronized (e.lock) {
                if (!e.attached || e.generation != reserveGen || e.transitionReserveId != reserveId) {
                    throw new IOException("Reader detached or reattached during mode switch");
                }
                if (e.activeBarrier != null || hasQueuedBarrierLocked(e)) {
                    throw new BusyException("esim_write_in_progress",
                        "Cannot switch mode while eSIM write operation is active");
                }
                if (e.ownerMode == OwnerMode.REMOTE_SHARED) {
                    RemoteOwnerHooks rh = remoteHooks;
                    if ((rh != null && rh.isRemoteBusy(readerKey)) || e.activeLease != null) {
                        throw new BusyException("remote_aka_or_readback_active",
                            "Cannot switch mode while remote SIM authentication or readback is active");
                    }
                }
                if (e.ownerMode == OwnerMode.LOCAL_OWNED && e.activeLease != null) {
                    if (e.activeLease.apduClass == ApduClass.EUICC_WRITE) {
                        throw new BusyException("esim_write_in_progress",
                            "Cannot switch mode while eSIM write operation is active");
                    }
                    if (!force) {
                        throw new BusyException(
                            e.activeLease.apduClass == ApduClass.VOWIFI_AUTH
                                ? "vowifi_auth_active" : "apdu_active",
                            "Cannot switch mode while a local APDU operation is active");
                    }
                }
                previousMode = e.ownerMode;
                e.state = ReaderState.SWITCHING;
                e.ownerMode = OwnerMode.NONE;
                e.intendedOwnerMode = targetMode;
                e.acquiringInFlight = true;
                e.transitionReserveId = 0L;
                e.transitionReserveGen = 0L;
                reserved = false;
                e.lastError = "";
                e.queue.clear();
                switchGeneration = ++e.generation;
                e.lock.notifyAll();
            }
        } finally {
            if (reserved) {
                synchronized (e.lock) {
                    if (e.transitionReserveId == reserveId) {
                        e.transitionReserveId = 0L;
                        e.transitionReserveGen = 0L;
                        e.lock.notifyAll();
                    }
                }
            }
        }
        notifyListeners(e);

        try {
            if (previousMode == OwnerMode.REMOTE_SHARED) {
                RemoteOwnerHooks rh = remoteHooks;
                if (rh != null) {
                    rh.onWithdrawRemoteReader(readerKey);
                }
            } else if (previousMode == OwnerMode.LOCAL_OWNED) {
                LocalOwnerHooks lh = localHooks;
                if (lh != null) {
                    lh.onTeardownLocalReader(readerKey, force);
                }
            }

            synchronized (e.lock) {
                if (!e.attached || e.generation != switchGeneration) {
                    throw new IOException("Reader detached during mode switch");
                }
                closeCardLocked(e);
            }

            // Re-open card & verify ATR cleanly on target handoff
            acquireAndEnterMode(e, targetMode, false, switchGeneration);
            synchronized (e.lock) {
                if (e.generation != switchGeneration) {
                    throw new IOException("Mode switch superseded by newer attachment or transition");
                }
                if (e.state == ReaderState.ERROR_RECOVERY) {
                    throw new IOException(e.lastError.isEmpty() ? "Failed to reopen USB card" : e.lastError);
                }
                return new ReaderSnapshot(e);
            }
        } catch (Exception failure) {
            synchronized (e.lock) {
                if (e.generation == switchGeneration) {
                    e.acquiringInFlight = false;
                }
                if (e.attached && e.generation == switchGeneration && e.state == ReaderState.SWITCHING) {
                    e.state = ReaderState.ERROR_RECOVERY;
                    e.ownerMode = OwnerMode.NONE;
                    e.lastError = safeMsg(failure);
                }
                e.lock.notifyAll();
            }
            notifyListeners(e);
            throw failure;
        }
    }

    public ReaderSnapshot resetReader(String readerKey, boolean force) throws Exception {
        ReaderEntry e = getEntry(readerKey);
        if (e == null) throw new IOException("Reader not attached");
        OwnerMode restoreMode;
        long gen;
        final long reserveId = seq.incrementAndGet();
        final long reserveGen;
        boolean reserved = false;
        synchronized (e.lock) {
            if (!e.attached || !e.hasPermission) throw new IOException("Reader unavailable");
            if (e.state == ReaderState.SWITCHING || isTransitionPendingLocked(e)) throw new BusyException("switch_in_progress", "Mode switch in progress");
            if (e.activeBarrier != null || hasQueuedBarrierLocked(e)) throw new BusyException("esim_write_in_progress", "eSIM write active");
            if (e.ownerMode == OwnerMode.LOCAL_OWNED) {
                LocalOwnerHooks lh = localHooks;
                if (!force && lh != null && lh.isLocalCallActive(readerKey)) {
                    throw new BusyException("local_call_active", "Active call on reader");
                }
                if (e.activeLease != null && (!force || e.activeLease.apduClass == ApduClass.EUICC_WRITE)) {
                    throw new BusyException("apdu_active", "Local APDU operation active");
                }
            }
            if (e.ownerMode == OwnerMode.REMOTE_SHARED) {
                RemoteOwnerHooks rh = remoteHooks;
                if ((rh != null && rh.isRemoteBusy(readerKey)) || e.activeLease != null) {
                    throw new BusyException("remote_aka_or_readback_active", "Remote operation active");
                }
            }
            restoreMode = e.ownerMode != OwnerMode.NONE
                ? e.ownerMode
                : (e.intendedOwnerMode == OwnerMode.REMOTE_SHARED ? OwnerMode.REMOTE_SHARED : OwnerMode.LOCAL_OWNED);
            reserveGen = e.generation;
            e.transitionReserveId = reserveId;
            e.transitionReserveGen = reserveGen;
            reserved = true;
        }
        try {
            if (restoreMode == OwnerMode.LOCAL_OWNED && !force) {
                LocalOwnerHooks lh = localHooks;
                if (lh != null && lh.isLocalCallActive(readerKey)) {
                    throw new BusyException("local_call_active", "Active call on reader");
                }
            }
            synchronized (e.lock) {
                if (!e.attached || !e.hasPermission || e.generation != reserveGen || e.transitionReserveId != reserveId) {
                    throw new IOException("Reader detached or reattached during reset");
                }
                if (e.activeBarrier != null || hasQueuedBarrierLocked(e)) throw new BusyException("esim_write_in_progress", "eSIM write active");
                if (e.ownerMode == OwnerMode.LOCAL_OWNED && e.activeLease != null
                        && (!force || e.activeLease.apduClass == ApduClass.EUICC_WRITE)) {
                    throw new BusyException("apdu_active", "Local APDU operation active");
                }
                if (e.ownerMode == OwnerMode.REMOTE_SHARED) {
                    RemoteOwnerHooks rh = remoteHooks;
                    if ((rh != null && rh.isRemoteBusy(readerKey)) || e.activeLease != null) {
                        throw new BusyException("remote_aka_or_readback_active", "Remote operation active");
                    }
                }
                restoreMode = e.ownerMode != OwnerMode.NONE
                    ? e.ownerMode
                    : (e.intendedOwnerMode == OwnerMode.REMOTE_SHARED ? OwnerMode.REMOTE_SHARED : OwnerMode.LOCAL_OWNED);
                e.state = ReaderState.SWITCHING;
                e.ownerMode = OwnerMode.NONE;
                e.intendedOwnerMode = restoreMode;
                e.acquiringInFlight = true;
                e.transitionReserveId = 0L;
                e.transitionReserveGen = 0L;
                reserved = false;
                gen = ++e.generation;
                e.lock.notifyAll();
            }
        } finally {
            if (reserved) {
                synchronized (e.lock) {
                    if (e.transitionReserveId == reserveId) {
                        e.transitionReserveId = 0L;
                        e.transitionReserveGen = 0L;
                        e.lock.notifyAll();
                    }
                }
            }
        }
        notifyListeners(e);

        try {
            if (restoreMode == OwnerMode.REMOTE_SHARED && remoteHooks != null) {
                remoteHooks.onWithdrawRemoteReader(readerKey);
            } else if (restoreMode == OwnerMode.LOCAL_OWNED && localHooks != null) {
                localHooks.onTeardownLocalReader(readerKey, force);
            }

            synchronized (e.lock) {
                if (!e.attached || e.generation != gen || e.state != ReaderState.SWITCHING) {
                    throw new IOException("Reader detached or reattached during reset");
                }
                closeCardLocked(e);
            }
            acquireAndEnterMode(e, restoreMode, true, gen);
            synchronized (e.lock) {
                if (e.generation != gen) {
                    throw new IOException("USB reset superseded by newer attachment or transition");
                }
                if (e.state == ReaderState.ERROR_RECOVERY) {
                    throw new IOException(e.lastError.isEmpty() ? "USB reset failed" : e.lastError);
                }
                return new ReaderSnapshot(e);
            }
        } catch (Exception failure) {
            synchronized (e.lock) {
                if (e.generation == gen) e.acquiringInFlight = false;
                if (e.attached && e.generation == gen && e.state == ReaderState.SWITCHING) {
                    e.state = ReaderState.ERROR_RECOVERY;
                    e.ownerMode = OwnerMode.NONE;
                    e.lastError = safeMsg(failure);
                    e.lastFailure = failure;
                }
                e.lock.notifyAll();
            }
            notifyListeners(e);
            throw failure;
        }
    }

    /**
     * Resets and reopens a wedged LOCAL_OWNED USB reader transport without invoking
     * LocalOwnerHooks.onTeardownLocalReader or onLocalReaderAvailable (caller keeps
     * single-owner reconnect scheduling). Refuses if a call/SMS, eSIM write barrier,
     * active APDU lease, or mode transition is active.
     */
    public ReaderSnapshot recoverLocalTransport(String readerKey) throws Exception {
        ReaderEntry e = getEntry(readerKey);
        if (e == null) throw new IOException("Reader not attached");
        final long gen;
        synchronized (e.lock) {
            if (!e.attached || !e.hasPermission) throw new IOException("Reader unavailable");
            if (e.state == ReaderState.SWITCHING || isTransitionPendingLocked(e)) {
                throw new BusyException("switch_in_progress", "Mode switch in progress");
            }
            if (e.activeBarrier != null || hasQueuedBarrierLocked(e)) {
                throw new BusyException("esim_write_in_progress", "eSIM write active");
            }
            if (e.activeLease != null) {
                throw new BusyException("apdu_active", "Local APDU operation active");
            }
            if (e.ownerMode != OwnerMode.LOCAL_OWNED
                    && !(e.ownerMode == OwnerMode.NONE && e.state == ReaderState.ERROR_RECOVERY
                        && e.intendedOwnerMode != OwnerMode.REMOTE_SHARED)) {
                throw new BusyException("reader_not_local_owned", "Reader is not in LOCAL_OWNED mode");
            }
            LocalOwnerHooks lh = localHooks;
            if (lh != null && lh.isLocalCallActive(readerKey)) {
                throw new BusyException("local_call_active", "Active call on reader");
            }
            e.state = ReaderState.SWITCHING;
            e.ownerMode = OwnerMode.NONE;
            e.intendedOwnerMode = OwnerMode.LOCAL_OWNED;
            e.acquiringInFlight = true;
            e.lastError = "";
            e.lastFailure = null;
            gen = ++e.generation;
            e.lock.notifyAll();
        }
        notifyListeners(e);

        UsbTransportFactory factory = transportFactory;
        CardTransport opened = null;
        try {
            if (factory == null) {
                throw new IOException("USB transport factory unavailable");
            }
            synchronized (e.acquireLock) {
                synchronized (e.lock) {
                    if (!e.attached || !e.hasPermission || e.generation != gen) {
                        throw new IOException("Reader detached or superseded during USB recovery");
                    }
                    closeCardLocked(e);
                }
                try {
                    opened = factory.open(e.readerKey, true);
                } catch (Exception resetErr) {
                    if ("device_shape".equals(ReaderSnapshot.extractResetStage(resetErr))) {
                        opened = factory.open(e.readerKey, false);
                    } else {
                        throw resetErr;
                    }
                }
                byte[] atr = opened == null ? null : opened.getAtr();
                if (opened == null || atr == null || atr.length == 0) {
                    if (opened != null) {
                        try {
                            opened.close();
                        } catch (Exception ignored) {
                        }
                        opened = null;
                    }
                    throw new IOException("Card power-on did not return an ATR");
                }
                String atrHex = toHex(atr);
                ReaderSnapshot recovered;
                synchronized (e.lock) {
                    if (!e.attached || !e.hasPermission || e.generation != gen) {
                        opened.close();
                        opened = null;
                        throw new IOException("Reader detached or superseded during USB recovery");
                    }
                    closeCardLocked(e);
                    e.card = opened;
                    opened = null;
                    e.atrHex = atrHex;
                    String tt = e.card.transportType();
                    e.lastTransportType = (tt == null || tt.isEmpty()) ? "usb" : tt;
                    e.ownerMode = OwnerMode.LOCAL_OWNED;
                    e.state = ReaderState.LOCAL_OWNED;
                    e.acquiringInFlight = false;
                    e.lastError = "";
                    e.lastFailure = null;
                    recovered = new ReaderSnapshot(e);
                    e.lock.notifyAll();
                }
                notifyListeners(e);
                return recovered;
            }
        } catch (Exception failure) {
            if (opened != null) {
                try {
                    opened.close();
                } catch (Exception ignored) {
                }
            }
            synchronized (e.lock) {
                if (e.generation == gen) e.acquiringInFlight = false;
                if (e.attached && e.generation == gen && e.state == ReaderState.SWITCHING) {
                    e.state = ReaderState.ERROR_RECOVERY;
                    e.ownerMode = OwnerMode.NONE;
                    e.lastError = safeMsg(failure);
                    e.lastFailure = failure;
                }
                e.lock.notifyAll();
            }
            notifyListeners(e);
            throw failure;
        }
    }

    /**
     * Resets a REMOTE_SHARED USB reader transport synchronously from ReaderHub.scan()
     * without invoking RemoteOwnerHooks.onWithdrawRemoteReader (which would re-enter readerIO
     * and deadlock while scan() already holds readerIO and removed the failed entry).
     */
    public CardTransport resetRemoteTransport(String readerKey) throws Exception {
        ReaderEntry e = getEntry(readerKey);
        if (e == null) throw new IOException("Reader not attached");
        long gen;
        synchronized (e.lock) {
            if (!e.attached || !e.hasPermission) throw new IOException("Reader unavailable");
            if (e.state == ReaderState.SWITCHING) throw new BusyException("switch_in_progress", "Mode switch in progress");
            if (e.activeBarrier != null || hasQueuedBarrierLocked(e)) throw new BusyException("esim_write_in_progress", "eSIM write active");
            if (e.ownerMode == OwnerMode.LOCAL_OWNED || e.state == ReaderState.LOCAL_OWNED) {
                throw new BusyException("reader_local_owned", "Reader is locally owned");
            }
            if (e.ownerMode != OwnerMode.REMOTE_SHARED
                    && !(e.ownerMode == OwnerMode.NONE && e.state == ReaderState.ERROR_RECOVERY
                        && e.intendedOwnerMode != OwnerMode.LOCAL_OWNED)) {
                throw new BusyException("reader_not_remote_shared", "Reader is not in REMOTE_SHARED mode");
            }
            if (e.activeLease != null) {
                throw new BusyException("remote_aka_or_readback_active", "Remote operation active");
            }
            e.state = ReaderState.SWITCHING;
            e.ownerMode = OwnerMode.NONE;
            e.intendedOwnerMode = OwnerMode.REMOTE_SHARED;
            e.acquiringInFlight = true;
            e.lastError = "";
            e.lastFailure = null;
            gen = ++e.generation;
            e.lock.notifyAll();
        }
        notifyListeners(e);

        try {
            synchronized (e.lock) {
                closeCardLocked(e);
            }
            acquireAndEnterMode(e, OwnerMode.REMOTE_SHARED, true, gen);
            synchronized (e.lock) {
                if (e.state == ReaderState.ERROR_RECOVERY || e.card == null || e.card.isClosed()) {
                    if (e.lastFailure != null) throw e.lastFailure;
                    throw new IOException(e.lastError.isEmpty() ? "USB reset failed" : e.lastError);
                }
                return e.card;
            }
        } catch (Exception failure) {
            synchronized (e.lock) {
                if (e.generation == gen) e.acquiringInFlight = false;
                if (e.attached && e.generation == gen && e.state == ReaderState.SWITCHING) {
                    e.state = ReaderState.ERROR_RECOVERY;
                    e.ownerMode = OwnerMode.NONE;
                    e.lastError = safeMsg(failure);
                    e.lastFailure = failure;
                }
                e.lock.notifyAll();
            }
            notifyListeners(e);
            throw failure;
        }
    }

    /**
     * Acquires an intra-local APDU barrier (e.g. EUICC_WRITE) blocking lower-priority classes
     * (VOWIFI_AUTH, READ_INFO) until the long eSIM operation finishes safely.
     */
    public BarrierLease beginEuiccWriteBarrier(String readerKey, String owner, long timeoutMs) throws Exception {
        ReaderEntry e = getEntry(readerKey);
        if (e == null) throw new IOException("Reader unavailable");
        long ticketId = seq.incrementAndGet();
        long deadline = System.currentTimeMillis() + Math.max(1000L, timeoutMs);
        WaitTicket ticket = new WaitTicket(ticketId, normalizeOwner(owner), ApduClass.EUICC_WRITE, true, System.currentTimeMillis());

        synchronized (e.lock) {
            e.queue.add(ticket);
            e.lock.notifyAll();
            try {
                while (true) {
                    if (!e.attached || e.state != ReaderState.LOCAL_OWNED || e.ownerMode != OwnerMode.LOCAL_OWNED) {
                        throw new IOException("Reader is not in LOCAL_OWNED mode");
                    }
                    if (!isTransitionPendingLocked(e) && e.activeBarrier == null && e.activeLease == null && firstBarrierTicketIdLocked(e) == ticketId) {
                        e.queue.remove(ticket);
                        e.activeBarrier = new ActiveBarrier(ticketId, ticket.owner);
                        e.lock.notifyAll();
                        break;
                    }
                    long remaining = deadline - System.currentTimeMillis();
                    if (remaining <= 0) {
                        throw new BusyException("apdu_barrier_timeout", "Timed out waiting for eSIM write barrier");
                    }
                    e.lock.wait(remaining);
                }
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
                e.queue.remove(ticket);
                e.lock.notifyAll();
                throw new IOException("Interrupted waiting for eSIM write barrier", interrupted);
            } catch (Exception ex) {
                e.queue.remove(ticket);
                e.lock.notifyAll();
                throw ex;
            }
        }
        notifyListeners(e);
        return new BarrierLease(e, ticketId, ticket.owner);
    }

    /**
     * Acquires an exclusive single-APDU or short-sequence transport lease for the given reader.
     * Priority: EUICC_WRITE > VOWIFI_AUTH > READ_INFO (with 500ms aging for READ_INFO).
     */
    public ApduLease acquireApduLease(String readerKey, String owner, ApduClass apduClass,
                                      OwnerMode requiredOwner, long timeoutMs) throws Exception {
        return acquireApduLeaseFenced(readerKey, 0L, 0L, owner, apduClass, requiredOwner, timeoutMs);
    }

    /**
     * Generation-fenced variant of {@link #acquireApduLease}: rejects immediately if the reader's
     * ownership generation or card insertion generation diverged from the caller's bound session.
     */
    public ApduLease acquireApduLeaseFenced(String readerKey, long expectedOwnershipGen, long expectedInsertionGen,
                                            String owner, ApduClass apduClass,
                                            OwnerMode requiredOwner, long timeoutMs) throws Exception {
        ReaderEntry e = getEntry(readerKey);
        if (e == null) throw new IOException("Reader unavailable");
        ApduClass effectiveClass = apduClass == null ? ApduClass.READ_INFO : apduClass;
        long ticketId = seq.incrementAndGet();
        long now = System.currentTimeMillis();
        long deadline = now + Math.max(500L, timeoutMs);
        WaitTicket ticket = new WaitTicket(ticketId, normalizeOwner(owner), effectiveClass, false, now);

        synchronized (e.lock) {
            e.queue.add(ticket);
            e.lock.notifyAll();
            try {
                while (true) {
                    if (!e.attached || e.card == null || e.card.isClosed()) {
                        throw new IOException("USB card transport unavailable");
                    }
                    if (e.ownerMode != requiredOwner || e.state != modeToState(requiredOwner)) {
                        throw new IOException("Reader owner changed (" + e.state + ")");
                    }
                    if (expectedOwnershipGen > 0L && e.generation != expectedOwnershipGen) {
                        throw new IOException("Reader ownership generation changed (" + e.generation + " != " + expectedOwnershipGen + ")");
                    }
                    if (expectedInsertionGen > 0L && e.card.getInsertionGeneration() != expectedInsertionGen) {
                        throw new IOException("SIM card insertion generation changed");
                    }
                    boolean blockedByBarrier = e.activeBarrier != null && effectiveClass != ApduClass.EUICC_WRITE;
                    boolean pendingBarrierAhead = hasPendingBarrierAheadLocked(e, ticketId) && effectiveClass != ApduClass.EUICC_WRITE;
                    if (!blockedByBarrier && !pendingBarrierAhead && e.activeLease == null
                            && selectedLeaseTicketIdLocked(e, System.currentTimeMillis()) == ticketId) {
                        e.queue.remove(ticket);
                        e.activeLease = new ActiveLease(ticketId, ticket.owner, effectiveClass);
                        e.lock.notifyAll();
                        break;
                    }
                    long remaining = deadline - System.currentTimeMillis();
                    if (remaining <= 0) {
                        throw new BusyException("apdu_busy", "Timed out waiting for APDU transport lease");
                    }
                    e.lock.wait(Math.min(remaining, 250L));
                }
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
                e.queue.remove(ticket);
                e.lock.notifyAll();
                throw new IOException("Interrupted waiting for APDU lease", interrupted);
            } catch (Exception ex) {
                e.queue.remove(ticket);
                e.lock.notifyAll();
                throw ex;
            }
        }
        notifyListeners(e);
        return new ApduLease(e, ticketId, expectedOwnershipGen, expectedInsertionGen, effectiveClass, ticket.owner);
    }

    public byte[] transmitLocalApdu(String readerKey, String owner, ApduClass apduClass, byte[] command) throws Exception {
        return transmitLocalApduFenced(readerKey, 0L, 0L, owner, apduClass, command);
    }

    public byte[] transmitLocalApduFenced(String readerKey, long expectedOwnershipGen, long expectedInsertionGen,
                                          String owner, ApduClass apduClass, byte[] command) throws Exception {
        try (ApduLease lease = acquireApduLeaseFenced(
                readerKey, expectedOwnershipGen, expectedInsertionGen, owner, apduClass, OwnerMode.LOCAL_OWNED, 15000L)) {
            return lease.transport().transmit(command);
        }
    }

    public byte[] transmitRemoteApdu(String readerKey, String owner, byte[] command) throws Exception {
        try (ApduLease lease = acquireApduLease(readerKey, owner, ApduClass.VOWIFI_AUTH, OwnerMode.REMOTE_SHARED, 15000L)) {
            return lease.transport().transmit(command);
        }
    }

    public CardTransport currentTransport(String readerKey) {
        ReaderEntry e = getEntry(readerKey);
        if (e == null) return null;
        synchronized (e.lock) {
            return e.card;
        }
    }

    public void shutdown() {
        List<ReaderEntry> copy;
        synchronized (readers) {
            copy = new ArrayList<>(readers.values());
        }
        for (ReaderEntry e : copy) {
            synchronized (e.lock) {
                e.attached = false;
                e.hasPermission = false;
                e.acquiringInFlight = false;
                e.state = ReaderState.DETACHED;
                e.ownerMode = OwnerMode.NONE;
                e.activeBarrier = null;
                e.activeLease = null;
                e.queue.clear();
                e.generation++;
                closeCardLocked(e);
                e.lock.notifyAll();
            }
        }
    }

    private void acquireAndEnterMode(ReaderEntry e, OwnerMode targetMode, boolean resetFirst, long expectedGen) {
        UsbTransportFactory factory = transportFactory;
        if (factory == null) {
            synchronized (e.lock) {
                if (e.generation == expectedGen) {
                    e.acquiringInFlight = false;
                    e.state = ReaderState.ERROR_RECOVERY;
                    e.lastError = "USB transport factory unavailable";
                    e.lock.notifyAll();
                }
            }
            notifyListeners(e);
            return;
        }

        CardTransport availableTransport = null;
        synchronized (e.acquireLock) {
            CardTransport opened = null;
            try {
                synchronized (e.lock) {
                    if (!e.attached || !e.hasPermission || e.generation != expectedGen) {
                        return;
                    }
                    if (!resetFirst && e.card != null && !e.card.isClosed()
                            && e.state == modeToState(targetMode) && e.ownerMode == targetMode) {
                        e.acquiringInFlight = false;
                        e.lock.notifyAll();
                        return;
                    }
                    closeCardLocked(e);
                }

                boolean usedReset = resetFirst;
                if (!resetFirst) {
                    try {
                        opened = factory.open(e.readerKey, false);
                    } catch (Exception firstOpenErr) {
                        if (!isRecoverableUsbIoFailure(firstOpenErr)) {
                            throw firstOpenErr;
                        }
                        usedReset = true;
                        try {
                            opened = factory.open(e.readerKey, true);
                        } catch (Exception resetErr) {
                            if ("device_shape".equals(ReaderSnapshot.extractResetStage(resetErr))) {
                                throw firstOpenErr;
                            }
                            throw resetErr;
                        }
                    }
                } else {
                    opened = factory.open(e.readerKey, true);
                }
                byte[] atr = opened == null ? null : opened.getAtr();
                if (!usedReset && (opened == null || atr == null || atr.length == 0)) {
                    if (opened != null) {
                        opened.close();
                        opened = null;
                    }
                    opened = factory.open(e.readerKey, true);
                    atr = opened == null ? null : opened.getAtr();
                }
                if (opened == null || atr == null || atr.length == 0) {
                    throw new IOException("Card power-on did not return an ATR");
                }
                String atrHex = toHex(atr);
                synchronized (e.lock) {
                    if (!e.attached || !e.hasPermission || e.generation != expectedGen) {
                        opened.close();
                        return;
                    }
                    closeCardLocked(e);
                    e.card = opened;
                    opened = null;
                    e.atrHex = atrHex;
                    String tt = e.card.transportType();
                    e.lastTransportType = (tt == null || tt.isEmpty()) ? "usb" : tt;
                    e.ownerMode = targetMode;
                    e.state = modeToState(targetMode);
                    e.acquiringInFlight = false;
                    e.lastError = "";
                    e.lastFailure = null;
                    availableTransport = e.card;
                    e.lock.notifyAll();
                }
            } catch (Exception failure) {
                if (opened != null) {
                    try {
                        opened.close();
                    } catch (Exception ignored) {
                    }
                }
                synchronized (e.lock) {
                    if (e.generation == expectedGen) {
                        e.acquiringInFlight = false;
                        if (e.attached) {
                            closeCardLocked(e);
                            e.state = ReaderState.ERROR_RECOVERY;
                            e.ownerMode = OwnerMode.NONE;
                            e.lastError = safeMsg(failure);
                            e.lastFailure = failure;
                        }
                        e.lock.notifyAll();
                    }
                }
                notifyListeners(e);
                return;
            }
        }

        if (availableTransport == null) {
            return;
        }
        notifyListeners(e);

        if (targetMode == OwnerMode.REMOTE_SHARED) {
            RemoteOwnerHooks rh = remoteHooks;
            if (rh != null) {
                rh.onRemoteReaderAvailable(e.readerKey, availableTransport);
            }
        } else {
            LocalOwnerHooks lh = localHooks;
            if (lh != null) {
                lh.onLocalReaderAvailable(e.readerKey);
            }
        }
    }

    private static ReaderState modeToState(OwnerMode mode) {
        if (mode == OwnerMode.REMOTE_SHARED) return ReaderState.REMOTE_SHARED;
        if (mode == OwnerMode.LOCAL_OWNED) return ReaderState.LOCAL_OWNED;
        return ReaderState.DETACHED;
    }

    private static void closeCardLocked(ReaderEntry e) {
        if (e.card != null) {
            try {
                e.card.close();
            } catch (Exception ignored) {
            }
            e.card = null;
        }
        e.atrHex = "";
    }

    private static long firstBarrierTicketIdLocked(ReaderEntry e) {
        for (WaitTicket t : e.queue) {
            if (t.isBarrier) return t.id;
        }
        return -1L;
    }

    private static boolean hasQueuedBarrierLocked(ReaderEntry e) {
        for (WaitTicket t : e.queue) {
            if (t.isBarrier) return true;
        }
        return false;
    }

    private static boolean hasPendingBarrierAheadLocked(ReaderEntry e, long ticketId) {
        for (WaitTicket t : e.queue) {
            if (t.id == ticketId) return false;
            if (t.isBarrier) return true;
        }
        return false;
    }

    /**
     * Mirrors arbiter.go selectedTransportLocked:
     * Priority: EUICC_WRITE > aged READ_INFO (>500ms) > VOWIFI_AUTH > READ_INFO.
     */
    private static long selectedLeaseTicketIdLocked(ReaderEntry e, long nowMs) {
        WaitTicket oldestEligible = null;
        WaitTicket oldestEuiccWrite = null;
        WaitTicket oldestAgedRead = null;
        WaitTicket oldestVowifiAuth = null;

        for (WaitTicket t : e.queue) {
            if (t.isBarrier) {
                if (e.activeBarrier == null) {
                    break;
                }
                continue;
            }
            if (e.activeBarrier != null && t.apduClass != ApduClass.EUICC_WRITE) {
                continue;
            }
            if (oldestEligible == null) {
                oldestEligible = t;
            }
            if (t.apduClass == ApduClass.EUICC_WRITE) {
                if (oldestEuiccWrite == null) oldestEuiccWrite = t;
            } else if (t.apduClass == ApduClass.VOWIFI_AUTH) {
                if (oldestVowifiAuth == null) oldestVowifiAuth = t;
            } else if (oldestAgedRead == null && nowMs - t.enqueuedAtMs >= TRANSPORT_AGING_MS) {
                oldestAgedRead = t;
            }
        }
        if (oldestEuiccWrite != null) return oldestEuiccWrite.id;
        if (oldestAgedRead != null) return oldestAgedRead.id;
        if (oldestVowifiAuth != null) return oldestVowifiAuth.id;
        if (oldestEligible != null) return oldestEligible.id;
        return -1L;
    }

    private void notifyListeners(ReaderEntry e) {
        ReaderSnapshot snap;
        synchronized (e.lock) {
            snap = new ReaderSnapshot(e);
        }
        for (StateListener l : listeners) {
            try {
                l.onReaderStateChanged(snap);
            } catch (RuntimeException ignored) {
            }
        }
    }

    private static String normalizeOwner(String owner) {
        if (owner == null) return "unknown";
        String trimmed = owner.trim();
        return trimmed.isEmpty() ? "unknown" : trimmed;
    }

    private static String safeMsg(Throwable t) {
        String m = t == null ? null : t.getMessage();
        return (m == null || m.isEmpty()) ? "USB reader error" : m;
    }

    private static String toHex(byte[] bytes) {
        StringBuilder sb = new StringBuilder(bytes.length * 2);
        for (byte b : bytes) {
            sb.append(String.format(Locale.ROOT, "%02X", b & 0xFF));
        }
        return sb.toString();
    }
}
