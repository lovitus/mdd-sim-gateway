package com.lovitus.mddagent.local;

import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;

/**
 * Coordinates Phase 2B Android hosted voice sessions without owning extra threads or timers:
 * <ul>
 *   <li>Prepared {@link HeadlessNetworkAudioBridge} slots keyed by {@code media_session_id}
 *       with bounded preparation expiry (45 s default).</li>
 *   <li>15 s {@code HostLeaseGuard} control-lease &amp; peer-media watchdog (matching
 *       {@code go-runtime/callsafety/lease_watchdog.go} and {@code clientcore/call/lease.go},
 *       including {@code transitionToActive} so 40 s rings never false-hangup).</li>
 *   <li>3 s probe / 3-retry / 45 s hard-ceiling {@code QuarantineReconciler} (matching
 *       {@code go-runtime/callsafety/reconciler.go}) for bounded {@code ending_unknown}
 *       self-healing back to {@code Ready}.</li>
 * </ul>
 */
public final class HostedVoiceSessionManager {
    public static final long DEFAULT_PREPARE_TTL_MS = 45_000L;
    public static final long DEFAULT_LEASE_TTL_MS = 15_000L;
    public static final long DEFAULT_MEDIA_SILENCE_GRACE_MS = 15_000L;
    public static final long DEFAULT_PROBE_INTERVAL_MS = 3_000L;
    public static final int DEFAULT_MAX_TEARDOWN_RETRIES = 3;
    public static final long DEFAULT_QUARANTINE_HARD_CEILING_MS = 45_000L;
    public static final int MAX_PREPARED_BRIDGES = 16;

    public interface Clock {
        long nowMs();
    }

    public enum TickActionKind {
        NONE,
        PHYSICAL_CARRIER_HANGUP,
        PROBE_CARRIER_IDLE,
        RETRY_LOCAL_TEARDOWN,
        RESET_CALL_HANDLE
    }

    public static final class TickDirective {
        public final TickActionKind action;
        public final String callId;
        public final String reason;
        public final long peerLostAtMs;

        public TickDirective(TickActionKind action, String callId, String reason) {
            this(action, callId, reason, 0L);
        }

        public TickDirective(TickActionKind action, String callId, String reason, long peerLostAtMs) {
            this.action = action;
            this.callId = callId == null ? "" : callId;
            this.reason = reason == null ? "" : reason;
            this.peerLostAtMs = peerLostAtMs;
        }
    }

    /**
     * Tracks one host-side pure-Go {@code webrtcendpoint} session across pre-admission
     * preparation and active live hosted voice (Phase 3).
     */
    public static final class WebRtcHostSession {
        public final String mediaSessionId;
        public final String callId;
        public final String operationId;
        public final String cardId;
        public final String fenceJson;
        public final long mediaEpoch;
        public final String mediaPrivacyPolicy;
        public final boolean peerEncryptionRequired;
        public final String preflightChallenge;
        public final long webrtcHandle;
        public final Runnable destroyAction;
        public final long expiresAtMs;

        public volatile long iceRestartEpoch;
        public volatile boolean live;
        public volatile boolean preflightStarted;
        public volatile boolean preflightReady;
        public volatile String selectedLocalType = "";
        public volatile String selectedRemoteType = "";
        public volatile String transportTier = "webrtc_direct";
        public volatile long lastTransportStateSentMs;
        public volatile long lastIceRestartRequestedMs;
        public volatile boolean closed;

        public WebRtcHostSession(String mediaSessionId, String callId, String operationId,
                                 String cardId, String fenceJson, long mediaEpoch, long iceRestartEpoch,
                                 String mediaPrivacyPolicy, boolean peerEncryptionRequired,
                                 String preflightChallenge, long webrtcHandle,
                                 Runnable destroyAction, long expiresAtMs) {
            this.mediaSessionId = mediaSessionId;
            this.callId = callId == null ? "" : callId;
            this.operationId = operationId == null ? "" : operationId;
            this.cardId = cardId == null ? "" : cardId;
            this.fenceJson = fenceJson == null ? "{}" : fenceJson;
            this.mediaEpoch = mediaEpoch;
            this.iceRestartEpoch = Math.max(0L, iceRestartEpoch);
            this.mediaPrivacyPolicy = mediaPrivacyPolicy == null || mediaPrivacyPolicy.isEmpty()
                ? "direct_allowed" : mediaPrivacyPolicy;
            this.peerEncryptionRequired = peerEncryptionRequired;
            this.preflightChallenge = preflightChallenge == null ? "" : preflightChallenge;
            this.webrtcHandle = webrtcHandle;
            this.destroyAction = destroyAction;
            this.expiresAtMs = expiresAtMs;
        }

        public void closeHandleOnce() {
            boolean run = false;
            synchronized (this) {
                if (!closed) {
                    closed = true;
                    run = true;
                }
            }
            if (run && destroyAction != null) {
                try { destroyAction.run(); } catch (RuntimeException ignored) {}
            }
        }
    }

    public static final class RenewResult {
        public final boolean accepted;
        public final long renewalSeq;
        public final long leaseExpiresAtMs;
        public final String failureKind;
        public final String failureCode;

        public RenewResult(boolean accepted, long renewalSeq, long leaseExpiresAtMs,
                           String failureKind, String failureCode) {
            this.accepted = accepted;
            this.renewalSeq = renewalSeq;
            this.leaseExpiresAtMs = leaseExpiresAtMs;
            this.failureKind = failureKind == null ? "" : failureKind;
            this.failureCode = failureCode == null ? "" : failureCode;
        }
    }

    public static final class ReconcileResolution {
        public final boolean resolved;
        public final boolean retryTeardown;
        public final String callId;
        public final String diagnosticCode;

        public ReconcileResolution(boolean resolved, boolean retryTeardown, String callId, String diagnosticCode) {
            this.resolved = resolved;
            this.retryTeardown = retryTeardown;
            this.callId = callId == null ? "" : callId;
            this.diagnosticCode = diagnosticCode == null ? "" : diagnosticCode;
        }
    }

    private static final class PreparedBridge {
        final String mediaSessionId;
        final String callId;
        final HeadlessNetworkAudioBridge bridge;
        long expiresAtMs;

        PreparedBridge(String mediaSessionId, String callId, HeadlessNetworkAudioBridge bridge, long expiresAtMs) {
            this.mediaSessionId = mediaSessionId;
            this.callId = callId == null ? "" : callId;
            this.bridge = bridge;
            this.expiresAtMs = expiresAtMs;
        }
    }

    private static final class ActiveHostedLease {
        final String callId;
        final String mediaSessionId;
        String phase; // "dialing" | "active" | "ending"
        long renewalSeq;
        long createdAtMs;
        long activatedAtMs;
        long lastRenewedAtMs;
        long leaseExpiresAtMs;
        long lastPeerMediaAtMs;
        boolean mediaActive;
        long leaseTtlMs;

        ActiveHostedLease(String callId, String mediaSessionId, String phase, long nowMs, long leaseTtlMs) {
            this.callId = callId;
            this.mediaSessionId = mediaSessionId == null ? "" : mediaSessionId;
            this.phase = phase;
            this.renewalSeq = 1L;
            this.createdAtMs = nowMs;
            this.activatedAtMs = "active".equals(phase) ? nowMs : 0L;
            this.lastRenewedAtMs = nowMs;
            this.leaseTtlMs = leaseTtlMs;
            this.leaseExpiresAtMs = nowMs + leaseTtlMs;
        }
    }

    private static final class QuarantineRecord {
        final String callId;
        final long enteredAtMs;
        long nextProbeAtMs;
        int probeCount;
        int teardownRetries;
        boolean resetIssued;

        QuarantineRecord(String callId, long nowMs) {
            this.callId = callId;
            this.enteredAtMs = nowMs;
            this.nextProbeAtMs = nowMs;
        }
    }

    private final Object lock = new Object();
    private final Map<String, PreparedBridge> prepared = new LinkedHashMap<>();
    private final Map<String, WebRtcHostSession> webrtcHostSessions = new LinkedHashMap<>();
    private final Set<String> expiredPreparedCallIds = new LinkedHashSet<>();
    private ActiveHostedLease activeLease;
    private QuarantineRecord quarantine;

    private volatile Clock clock;
    private volatile long prepareTtlMs = DEFAULT_PREPARE_TTL_MS;
    private volatile long defaultLeaseTtlMs = DEFAULT_LEASE_TTL_MS;
    private volatile long mediaSilenceGraceMs = DEFAULT_MEDIA_SILENCE_GRACE_MS;
    private volatile long probeIntervalMs = DEFAULT_PROBE_INTERVAL_MS;
    private volatile int maxTeardownRetries = DEFAULT_MAX_TEARDOWN_RETRIES;
    private volatile long quarantineHardCeilingMs = DEFAULT_QUARANTINE_HARD_CEILING_MS;

    public HostedVoiceSessionManager() {
        this(System::currentTimeMillis);
    }

    public HostedVoiceSessionManager(Clock clock) {
        this.clock = clock == null ? System::currentTimeMillis : clock;
    }

    public void setClockForTest(Clock clock) {
        if (clock != null) this.clock = clock;
    }

    public void configureTimingsForTest(long prepareTtlMs, long defaultLeaseTtlMs,
                                        long mediaSilenceGraceMs, long probeIntervalMs,
                                        long quarantineHardCeilingMs) {
        if (prepareTtlMs > 0L) this.prepareTtlMs = prepareTtlMs;
        if (defaultLeaseTtlMs > 0L) this.defaultLeaseTtlMs = defaultLeaseTtlMs;
        if (mediaSilenceGraceMs > 0L) this.mediaSilenceGraceMs = mediaSilenceGraceMs;
        if (probeIntervalMs > 0L) this.probeIntervalMs = probeIntervalMs;
        if (quarantineHardCeilingMs > 0L) this.quarantineHardCeilingMs = quarantineHardCeilingMs;
    }

    public long nowMs() {
        return clock.nowMs();
    }

    public long prepareTtlMs() {
        return prepareTtlMs;
    }

    public void refreshPreparedExpiry(String mediaSessionId) {
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty()) return;
        String cleanId = mediaSessionId.trim();
        long now = clock.nowMs();
        synchronized (lock) {
            PreparedBridge pb = prepared.get(cleanId);
            if (pb != null && !pb.bridge.isClosed()) {
                long nextExp = now + prepareTtlMs;
                if (nextExp > pb.expiresAtMs) {
                    pb.expiresAtMs = nextExp;
                }
            }
        }
    }

    public void registerPrepared(String mediaSessionId, String callId, HeadlessNetworkAudioBridge bridge) {
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty() || bridge == null) return;
        String cleanId = mediaSessionId.trim();
        long now = clock.nowMs();
        List<HeadlessNetworkAudioBridge> toClose = new ArrayList<>();
        synchronized (lock) {
            purgeExpiredPreparedLocked(now, toClose);
            PreparedBridge prev = prepared.remove(cleanId);
            if (prev != null && prev.bridge != bridge) {
                toClose.add(prev.bridge);
            }
            while (prepared.size() >= MAX_PREPARED_BRIDGES) {
                Iterator<Map.Entry<String, PreparedBridge>> it = prepared.entrySet().iterator();
                if (!it.hasNext()) break;
                PreparedBridge evicted = it.next().getValue();
                it.remove();
                toClose.add(evicted.bridge);
            }
            prepared.put(cleanId, new PreparedBridge(cleanId, callId, bridge, now + prepareTtlMs));
        }
        for (HeadlessNetworkAudioBridge b : toClose) {
            try { b.close(); } catch (RuntimeException ignored) {}
        }
    }

    public HeadlessNetworkAudioBridge claimPrepared(String mediaSessionId) {
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty()) return null;
        String cleanId = mediaSessionId.trim();
        long now = clock.nowMs();
        List<HeadlessNetworkAudioBridge> expired = new ArrayList<>();
        HeadlessNetworkAudioBridge claimed = null;
        synchronized (lock) {
            purgeExpiredPreparedLocked(now, expired);
            PreparedBridge entry = prepared.remove(cleanId);
            if (entry != null) {
                if (entry.bridge.isClosed() || now >= entry.expiresAtMs) {
                    expired.add(entry.bridge);
                } else {
                    claimed = entry.bridge;
                }
            }
        }
        for (HeadlessNetworkAudioBridge b : expired) {
            try { b.close(); } catch (RuntimeException ignored) {}
        }
        return claimed;
    }

    public boolean stopPrepared(String mediaSessionId) {
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty()) return false;
        String cleanId = mediaSessionId.trim();
        PreparedBridge entry;
        synchronized (lock) {
            entry = prepared.remove(cleanId);
        }
        if (entry != null) {
            try { entry.bridge.close(); } catch (RuntimeException ignored) {}
            return true;
        }
        return false;
    }

    public Set<String> closeAllPrepared() {
        List<HeadlessNetworkAudioBridge> all;
        List<WebRtcHostSession> allRtc;
        Set<String> closedCallIds = new LinkedHashSet<>();
        synchronized (lock) {
            all = new ArrayList<>(prepared.size());
            for (PreparedBridge pb : prepared.values()) {
                all.add(pb.bridge);
                if (pb.callId != null && !pb.callId.isEmpty()) {
                    closedCallIds.add(pb.callId);
                }
            }
            prepared.clear();
            allRtc = new ArrayList<>(webrtcHostSessions.size());
            for (WebRtcHostSession s : webrtcHostSessions.values()) {
                allRtc.add(s);
                if (!s.live && s.callId != null && !s.callId.isEmpty()) {
                    closedCallIds.add(s.callId);
                }
            }
            webrtcHostSessions.clear();
            if (!expiredPreparedCallIds.isEmpty()) {
                closedCallIds.addAll(expiredPreparedCallIds);
                expiredPreparedCallIds.clear();
            }
        }
        for (HeadlessNetworkAudioBridge b : all) {
            try { b.close(); } catch (RuntimeException ignored) {}
        }
        for (WebRtcHostSession s : allRtc) {
            s.closeHandleOnce();
        }
        return closedCallIds;
    }

    public Set<String> drainExpiredPreparedCallIds() {
        synchronized (lock) {
            if (expiredPreparedCallIds.isEmpty()) return Collections.emptySet();
            Set<String> drained = new LinkedHashSet<>(expiredPreparedCallIds);
            expiredPreparedCallIds.clear();
            return drained;
        }
    }

    public int preparedCount() {
        synchronized (lock) {
            return prepared.size();
        }
    }

    public boolean hasPreparedSessionForCall(String callId) {
        if (callId == null || callId.trim().isEmpty()) return false;
        String cleanId = callId.trim();
        long now = clock.nowMs();
        synchronized (lock) {
            for (PreparedBridge pb : prepared.values()) {
                if (pb != null && !pb.bridge.isClosed() && now < pb.expiresAtMs && cleanId.equals(pb.callId)) {
                    return true;
                }
            }
            for (WebRtcHostSession s : webrtcHostSessions.values()) {
                if (s != null && !s.closed && (s.live || now < s.expiresAtMs) && cleanId.equals(s.callId)) {
                    return true;
                }
            }
            return false;
        }
    }

    public void registerWebRtcHostSession(WebRtcHostSession session) {
        if (session == null || session.mediaSessionId == null || session.mediaSessionId.trim().isEmpty()) return;
        String cleanId = session.mediaSessionId.trim();
        long now = clock.nowMs();
        List<WebRtcHostSession> toClose = new ArrayList<>();
        synchronized (lock) {
            purgeExpiredWebRtcLocked(now, toClose);
            WebRtcHostSession prev = webrtcHostSessions.remove(cleanId);
            if (prev != null && prev != session) {
                toClose.add(prev);
            }
            while (webrtcHostSessions.size() >= MAX_PREPARED_BRIDGES) {
                Iterator<Map.Entry<String, WebRtcHostSession>> it = webrtcHostSessions.entrySet().iterator();
                boolean evictedAny = false;
                while (it.hasNext()) {
                    WebRtcHostSession candidate = it.next().getValue();
                    if (!candidate.live) {
                        it.remove();
                        toClose.add(candidate);
                        evictedAny = true;
                        break;
                    }
                }
                if (!evictedAny) break;
            }
            webrtcHostSessions.put(cleanId, session);
        }
        for (WebRtcHostSession s : toClose) {
            s.closeHandleOnce();
        }
    }

    public WebRtcHostSession getWebRtcHostSession(String mediaSessionId) {
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty()) return null;
        String cleanId = mediaSessionId.trim();
        long now = clock.nowMs();
        List<WebRtcHostSession> expired = new ArrayList<>();
        WebRtcHostSession found;
        synchronized (lock) {
            purgeExpiredWebRtcLocked(now, expired);
            found = webrtcHostSessions.get(cleanId);
            if (found != null && found.closed) {
                webrtcHostSessions.remove(cleanId);
                found = null;
            }
        }
        for (WebRtcHostSession s : expired) {
            s.closeHandleOnce();
        }
        return found;
    }

    public WebRtcHostSession claimWebRtcHostSessionForLive(String mediaSessionId) {
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty()) return null;
        String cleanId = mediaSessionId.trim();
        long now = clock.nowMs();
        List<WebRtcHostSession> expired = new ArrayList<>();
        WebRtcHostSession claimed = null;
        synchronized (lock) {
            purgeExpiredWebRtcLocked(now, expired);
            WebRtcHostSession entry = webrtcHostSessions.get(cleanId);
            if (entry != null) {
                if (entry.closed || (!entry.live && now >= entry.expiresAtMs)) {
                    webrtcHostSessions.remove(cleanId);
                    expired.add(entry);
                } else {
                    entry.live = true;
                    claimed = entry;
                }
            }
        }
        for (WebRtcHostSession s : expired) {
            s.closeHandleOnce();
        }
        return claimed;
    }

    public WebRtcHostSession activeLiveWebRtcHostSession() {
        synchronized (lock) {
            for (WebRtcHostSession s : webrtcHostSessions.values()) {
                if (s != null && s.live && !s.closed) return s;
            }
            return null;
        }
    }

    public boolean closeWebRtcHostSession(String mediaSessionId) {
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty()) return false;
        WebRtcHostSession removed;
        synchronized (lock) {
            removed = webrtcHostSessions.remove(mediaSessionId.trim());
        }
        if (removed != null) {
            removed.closeHandleOnce();
            return true;
        }
        return false;
    }

    public int webRtcHostSessionCount() {
        synchronized (lock) {
            return webrtcHostSessions.size();
        }
    }

    /** Admits a renewable {@code remote_core} hosted call lease. Returns expiry timestamp ms. */
    public long admitRemoteLease(String callId, String mediaSessionId, String phase, int leaseTtlSeconds) {
        long now = clock.nowMs();
        long ttlMs = leaseTtlSeconds > 0 ? leaseTtlSeconds * 1000L : defaultLeaseTtlMs;
        if (ttlMs < 5_000L && defaultLeaseTtlMs >= 5_000L) {
            ttlMs = defaultLeaseTtlMs;
        }
        String cleanPhase = (phase == null || phase.trim().isEmpty()) ? "dialing" : phase.trim();
        synchronized (lock) {
            activeLease = new ActiveHostedLease(callId, mediaSessionId, cleanPhase, now, ttlMs);
            return activeLease.leaseExpiresAtMs;
        }
    }

    /** Transitions an admitted {@code remote_core} lease from dialing to active, anchoring media grace. */
    public void transitionToActive(String callId) {
        if (callId == null || callId.trim().isEmpty()) return;
        long now = clock.nowMs();
        synchronized (lock) {
            if (activeLease != null && callId.equals(activeLease.callId)
                    && !"ending".equals(activeLease.phase)) {
                activeLease.phase = "active";
                if (activeLease.activatedAtMs <= 0L) {
                    activeLease.activatedAtMs = now;
                }
            }
        }
    }

    /** Records live peer uplink PCM receipt (NEVER host filler) for media silence watchdog. */
    public void recordPeerMedia(String callId) {
        if (callId == null || callId.trim().isEmpty()) return;
        long now = clock.nowMs();
        synchronized (lock) {
            if (activeLease != null && callId.equals(activeLease.callId)
                    && !"ending".equals(activeLease.phase)) {
                activeLease.lastPeerMediaAtMs = now;
                activeLease.mediaActive = true;
            }
        }
    }

    /**
     * Renews an active unexpired {@code remote_core} call lease enforcing monotonic
     * {@code renewalSeq}. Executes solely under {@code lock}, never contending on JNI locks.
     */
    public RenewResult renewLease(String callId, long renewalSeq, int leaseTtlSeconds) {
        long now = clock.nowMs();
        synchronized (lock) {
            if (activeLease == null || callId == null || !callId.equals(activeLease.callId)) {
                return new RenewResult(false, 0L, 0L, "not_ready", "call_not_active");
            }
            if (!"dialing".equals(activeLease.phase) && !"active".equals(activeLease.phase)) {
                return new RenewResult(false, activeLease.renewalSeq, activeLease.leaseExpiresAtMs,
                    "conflict", "call_ending");
            }
            if (now >= activeLease.leaseExpiresAtMs) {
                return new RenewResult(false, activeLease.renewalSeq, activeLease.leaseExpiresAtMs,
                    "not_ready", "lease_expired");
            }
            if (renewalSeq <= activeLease.renewalSeq) {
                return new RenewResult(false, activeLease.renewalSeq, activeLease.leaseExpiresAtMs,
                    "conflict", "stale_renewal_seq");
            }
            long ttlMs = leaseTtlSeconds > 0 ? leaseTtlSeconds * 1000L : activeLease.leaseTtlMs;
            if (ttlMs <= 0L) ttlMs = defaultLeaseTtlMs;
            activeLease.renewalSeq = renewalSeq;
            activeLease.lastRenewedAtMs = now;
            activeLease.leaseTtlMs = ttlMs;
            activeLease.leaseExpiresAtMs = now + ttlMs;
            return new RenewResult(true, activeLease.renewalSeq, activeLease.leaseExpiresAtMs, "", "");
        }
    }

    public boolean isActiveRemoteCall(String callId) {
        if (callId == null || callId.isEmpty()) return false;
        synchronized (lock) {
            return activeLease != null && callId.equals(activeLease.callId);
        }
    }

    public boolean isMediaSessionBoundToActiveCall(String mediaSessionId) {
        if (mediaSessionId == null || mediaSessionId.isEmpty()) return false;
        synchronized (lock) {
            return activeLease != null && mediaSessionId.equals(activeLease.mediaSessionId);
        }
    }

    public String activeLeaseCallId() {
        synchronized (lock) {
            return activeLease == null ? "" : activeLease.callId;
        }
    }

    public void clearActiveLease(String callId) {
        synchronized (lock) {
            if (activeLease != null && (callId == null || callId.isEmpty() || callId.equals(activeLease.callId))) {
                activeLease = null;
            }
        }
    }

    public void enterQuarantine(String callId) {
        enterQuarantineFromPeerLoss(callId, 0L);
    }

    /**
     * Enters {@code ending_unknown} quarantine anchoring the 45 s hard ceiling at
     * {@code peerLostAtMs} ({@code T+0} peer/lease loss) when valid, unifying the
     * {@code T+0 -> T+15s hangup -> T+45s Ready} budget (matching
     * {@code go-runtime/callsafety/reconciler.go:EnterFromPeerLoss}).
     */
    public void enterQuarantineFromPeerLoss(String callId, long peerLostAtMs) {
        if (callId == null || callId.trim().isEmpty()) return;
        long now = clock.nowMs();
        long anchor = (peerLostAtMs > 0L && peerLostAtMs <= now) ? peerLostAtMs : now;
        synchronized (lock) {
            if (activeLease != null && callId.equals(activeLease.callId)) {
                activeLease = null;
            }
            if (quarantine == null || !callId.equals(quarantine.callId)) {
                QuarantineRecord qr = new QuarantineRecord(callId.trim(), anchor);
                qr.nextProbeAtMs = now;
                quarantine = qr;
            }
        }
    }

    public boolean isQuarantined() {
        synchronized (lock) {
            return quarantine != null;
        }
    }

    public String quarantinedCallId() {
        synchronized (lock) {
            return quarantine == null ? "" : quarantine.callId;
        }
    }

    public void clearQuarantine(String callId) {
        synchronized (lock) {
            if (quarantine != null && (callId == null || callId.isEmpty() || callId.equals(quarantine.callId))) {
                quarantine = null;
            }
        }
    }

    public boolean needsWatchdogTick() {
        synchronized (lock) {
            return !prepared.isEmpty() || !webrtcHostSessions.isEmpty() || activeLease != null || quarantine != null;
        }
    }

    /**
     * Evaluates prepared-bridge expiry, {@code ending_unknown} quarantine probes / 45 s
     * hard-ceiling reset, and the 15 s {@code HostLeaseGuard} watchdog.
     */
    public TickDirective evaluateTick() {
        long now = clock.nowMs();
        List<HeadlessNetworkAudioBridge> expiredBridges = new ArrayList<>();
        List<WebRtcHostSession> expiredRtc = new ArrayList<>();
        TickDirective directive = new TickDirective(TickActionKind.NONE, "", "");
        synchronized (lock) {
            purgeExpiredPreparedLocked(now, expiredBridges);
            purgeExpiredWebRtcLocked(now, expiredRtc);

            if (quarantine != null) {
                if (now - quarantine.enteredAtMs >= quarantineHardCeilingMs && !quarantine.resetIssued) {
                    quarantine.resetIssued = true;
                    quarantine.nextProbeAtMs = now + probeIntervalMs;
                    directive = new TickDirective(TickActionKind.RESET_CALL_HANDLE,
                        quarantine.callId, "ending_unknown_hard_ceiling_reached");
                } else if (now >= quarantine.nextProbeAtMs) {
                    quarantine.probeCount++;
                    quarantine.nextProbeAtMs = now + probeIntervalMs;
                    directive = new TickDirective(TickActionKind.PROBE_CARRIER_IDLE,
                        quarantine.callId, "quarantine_carrier_idle_probe");
                }
            } else if (activeLease != null && !"ending".equals(activeLease.phase)) {
                if (now >= activeLease.leaseExpiresAtMs) {
                    activeLease.phase = "ending";
                    long lostAt = Math.min(now, Math.max(activeLease.lastRenewedAtMs,
                        activeLease.leaseExpiresAtMs - activeLease.leaseTtlMs));
                    directive = new TickDirective(TickActionKind.PHYSICAL_CARRIER_HANGUP,
                        activeLease.callId, "control_lease_expired", lostAt);
                } else if ("active".equals(activeLease.phase)) {
                    long baseline = activeLease.mediaActive
                        ? activeLease.lastPeerMediaAtMs
                        : (activeLease.activatedAtMs > 0L ? activeLease.activatedAtMs : activeLease.createdAtMs);
                    if (baseline > 0L && now - baseline >= mediaSilenceGraceMs) {
                        activeLease.phase = "ending";
                        directive = new TickDirective(TickActionKind.PHYSICAL_CARRIER_HANGUP,
                            activeLease.callId, "peer_media_silent", baseline);
                    }
                }
            }
        }
        for (HeadlessNetworkAudioBridge b : expiredBridges) {
            try { b.close(); } catch (RuntimeException ignored) {}
        }
        for (WebRtcHostSession s : expiredRtc) {
            s.closeHandleOnce();
        }
        return directive;
    }

    public ReconcileResolution observeProbeResult(String callId, String probeStatus) {
        synchronized (lock) {
            if (quarantine == null || (callId != null && !callId.isEmpty() && !callId.equals(quarantine.callId))) {
                return new ReconcileResolution(false, false, callId, "");
            }
            String qCallId = quarantine.callId;
            if ("idle".equals(probeStatus)) {
                quarantine = null;
                return new ReconcileResolution(true, false, qCallId, "termination_reconciled_idle");
            }
            if ("still_active".equals(probeStatus) && quarantine.teardownRetries < maxTeardownRetries) {
                quarantine.teardownRetries++;
                return new ReconcileResolution(false, true, qCallId, "");
            }
            return new ReconcileResolution(false, false, qCallId, "");
        }
    }

    public ReconcileResolution observeHandleResetResult(String callId, boolean idleProven) {
        synchronized (lock) {
            if (quarantine == null || (callId != null && !callId.isEmpty() && !callId.equals(quarantine.callId))) {
                return new ReconcileResolution(false, false, callId, "");
            }
            String qCallId = quarantine.callId;
            if (idleProven) {
                quarantine = null;
                return new ReconcileResolution(true, false, qCallId, "termination_reconciled_by_reset");
            }
            return new ReconcileResolution(false, false, qCallId, "");
        }
    }

    private void purgeExpiredPreparedLocked(long nowMs, List<HeadlessNetworkAudioBridge> toClose) {
        Iterator<Map.Entry<String, PreparedBridge>> it = prepared.entrySet().iterator();
        while (it.hasNext()) {
            PreparedBridge pb = it.next().getValue();
            if (pb.bridge.isClosed() || nowMs >= pb.expiresAtMs) {
                if (pb.callId != null && !pb.callId.isEmpty()) {
                    expiredPreparedCallIds.add(pb.callId);
                }
                toClose.add(pb.bridge);
                it.remove();
            }
        }
    }

    private void purgeExpiredWebRtcLocked(long nowMs, List<WebRtcHostSession> toClose) {
        Iterator<Map.Entry<String, WebRtcHostSession>> it = webrtcHostSessions.entrySet().iterator();
        while (it.hasNext()) {
            WebRtcHostSession s = it.next().getValue();
            if (s.closed || (!s.live && nowMs >= s.expiresAtMs)) {
                if (!s.live && s.callId != null && !s.callId.isEmpty()) {
                    expiredPreparedCallIds.add(s.callId);
                }
                toClose.add(s);
                it.remove();
            }
        }
    }
}
