package com.lovitus.mddagent.phonelink;

import org.json.JSONException;
import org.json.JSONObject;

import java.util.List;

/**
 * Milestone 5B dedicated single-SIM spare-phone voice controller inside {@code :phonelink-companion}.
 *
 * <p>Critical safety invariants:
 * <ul>
 *   <li>Strictly gated behind explicit {@code single_sim_dedicated_voice_enabled} (default {@code false}).</li>
 *   <li>Requires <b>EXACTLY 1 active valid SIM</b>, explicit {@code (sub_id, expected_iccid, sub_generation)},
 *       and mandatory {@code PhoneAccountHandle} binding on dial; rejects concurrent/held/waiting/emergency/
 *       externally-initiated calls.</li>
 *   <li>Pre-admission PCM gate: NEVER emits {@code VOICE_DOWNLINK} PCM before explicit {@code prepareVoiceCall}.</li>
 *   <li><b>Fixes upstream {@code TelephonyCore.disconnect():898} paid-call leak:</b> runs an autonomous
 *       15 s lease watchdog and Binder-death disconnect handler that immediately executes physical
 *       {@code telecom.endCall()} (ONLY for MDD's leased call, never an unleased local call!), stops audio,
 *       and drives 3 s {@code TelephonyManager} idle readback + 1 retry + 45 s {@code ending_unknown} ceiling.</li>
 *   <li>Honest independent {@code downlink_ready} / {@code uplink_ready}: never substitutes
 *       {@code AudioSource.MIC} or {@code VOICE_CALL}, and never silently degrades to uplink-only.</li>
 * </ul>
 */
public final class CompanionVoiceController {
    public static final long DEFAULT_PREPARE_TTL_MS = 45_000L;
    public static final long DEFAULT_LEASE_TTL_MS = 15_000L;
    public static final long DEFAULT_PROBE_INTERVAL_MS = 3_000L;
    public static final long DEFAULT_QUARANTINE_CEILING_MS = 45_000L;
    public static final int DEFAULT_MAX_TEARDOWN_RETRIES = 1;
    public static final int PCM_16K_FRAME_BYTES = 640;

    public interface Clock {
        long nowMs();
    }

    public enum TelecomCallState {
        IDLE,
        RINGING,
        OFFHOOK
    }

    public static final class AudioStartResult {
        public final boolean downlinkReady;
        public final boolean uplinkReady;
        public final String blockingReason;

        public AudioStartResult(boolean downlinkReady, boolean uplinkReady, String blockingReason) {
            this.downlinkReady = downlinkReady;
            this.uplinkReady = uplinkReady;
            this.blockingReason = blockingReason == null ? "" : blockingReason;
        }
    }

    public interface VoiceBackend {
        List<CompanionStateMachine.SimSlotFact> activeSubscriptions();
        boolean hasPhoneAccountHandle(int subId);
        boolean isEmergencyNumber(String number);
        TelecomCallState queryCallState();
        default TelecomCallState queryCallStateForSub(int subId) { return queryCallState(); }
        default boolean hasOtherNonIdleSubscription(int excludedSubId) { return false; }
        boolean hasHeldOrWaitingOrConcurrentCall();
        AudioStartResult startCallAudio(String callId);
        void stopCallAudio();
        void pushUplinkPcm16k(byte[] pcm640);
        boolean placeCall(int subId, String number);
        boolean acceptRingingCall();
        boolean endCall();
        void emitVoiceEvent(JSONObject event);
        void emitDownlinkPcm16k(String callId, byte[] pcm640);
    }

    private static final class LeasedCall {
        final String callId;
        final String operationId;
        final int subId;
        final String iccid;
        final long subGeneration;
        boolean prepared;
        int prepareRefCount = 1;
        boolean active;
        boolean ending;
        long dialedAtMs;
        boolean sawOffhook;
        long renewalSeq;
        long leaseTtlMs;
        long lastRenewedAtMs;
        long leaseExpiresAtMs;
        long prepareExpiresAtMs;

        LeasedCall(String callId, String operationId, int subId, String iccid, long subGeneration,
                   long nowMs, long leaseTtlMs) {
            this.callId = callId;
            this.operationId = operationId;
            this.subId = subId;
            this.iccid = iccid;
            this.subGeneration = subGeneration;
            this.prepared = true;
            this.renewalSeq = 1L;
            this.leaseTtlMs = leaseTtlMs;
            this.lastRenewedAtMs = nowMs;
            this.leaseExpiresAtMs = nowMs + leaseTtlMs;
            this.prepareExpiresAtMs = nowMs + Math.max(DEFAULT_PREPARE_TTL_MS, leaseTtlMs);
        }
    }

    private static final class Quarantine {
        final String callId;
        final int subId;
        final String iccid;
        final long anchoredAtMs;
        long nextProbeAtMs;
        int retries;

        Quarantine(String callId, int subId, String iccid, long anchoredAtMs, long nowMs) {
            this.callId = callId;
            this.subId = subId;
            this.iccid = iccid == null ? "" : iccid;
            this.anchoredAtMs = anchoredAtMs;
            this.nextProbeAtMs = nowMs;
        }
    }

    public static final class PendingIncoming {
        public final String callId;
        public final String incomingEventId;
        public final int subId;
        public final String canonicalIccid;
        public final String caller;

        PendingIncoming(String callId, String incomingEventId, int subId, String canonicalIccid, String caller) {
            this.callId = callId;
            this.incomingEventId = incomingEventId;
            this.subId = subId;
            this.canonicalIccid = canonicalIccid;
            this.caller = caller;
        }
    }

    private final VoiceBackend backend;
    private final CompanionStateMachine stateMachine;
    private final Clock clock;

    private boolean singleSimDedicatedVoiceEnabled = false;
    private LeasedCall leasedCall;
    private Quarantine quarantine;
    private String pendingIncomingCallId = "";
    private String pendingIncomingEventId = "";
    private int pendingIncomingSubId = -1;
    private String pendingIncomingIccid = "";
    private String pendingIncomingCaller = "";
    private String lastAnsweredElsewhereEventId = "";

    public CompanionVoiceController(VoiceBackend backend, CompanionStateMachine stateMachine, Clock clock) {
        this.backend = backend;
        this.stateMachine = stateMachine;
        this.clock = clock == null ? System::currentTimeMillis : clock;
    }

    public synchronized JSONObject configureVoice(boolean enabled) {
        this.singleSimDedicatedVoiceEnabled = enabled;
        if (stateMachine != null) {
            stateMachine.setSingleSimDedicatedVoiceEnabled(enabled);
        }
        JSONObject resp = new JSONObject();
        try {
            resp.put("ok", true);
            resp.put("single_sim_dedicated_voice_enabled", enabled);
        } catch (JSONException ignored) {}
        return resp;
    }

    public synchronized boolean isSingleSimDedicatedVoiceEnabled() {
        return singleSimDedicatedVoiceEnabled;
    }

    public synchronized void recordIncomingRinging(String incomingEventId, int subId, String canonicalIccid) {
        recordIncomingRinging("", incomingEventId, subId, canonicalIccid, "");
    }

    public synchronized void recordIncomingRinging(String callId, String incomingEventId,
                                                   int subId, String canonicalIccid, String caller) {
        String cleanEventId = incomingEventId == null ? "" : incomingEventId.trim();
        this.pendingIncomingCallId = callId == null ? "" : callId.trim();
        this.pendingIncomingEventId = cleanEventId;
        this.pendingIncomingSubId = subId;
        this.pendingIncomingIccid = canonicalIccid == null ? "" : canonicalIccid.trim();
        this.pendingIncomingCaller = caller == null ? "" : caller.trim();
        if (!cleanEventId.isEmpty() && !cleanEventId.equals(this.lastAnsweredElsewhereEventId)) {
            this.lastAnsweredElsewhereEventId = "";
        }
    }

    public synchronized boolean hasPendingIncomingRinging() {
        return !pendingIncomingEventId.isEmpty();
    }

    public synchronized String pendingIncomingCaller() {
        return pendingIncomingCaller;
    }

    public synchronized int pendingIncomingSubId() {
        return pendingIncomingSubId;
    }

    public synchronized PendingIncoming enrichPendingIncomingCaller(String caller) {
        String clean = caller == null ? "" : caller.trim();
        if (pendingIncomingEventId.isEmpty() || clean.isEmpty() || !pendingIncomingCaller.isEmpty()) {
            return null;
        }
        this.pendingIncomingCaller = clean;
        return new PendingIncoming(pendingIncomingCallId, pendingIncomingEventId,
            pendingIncomingSubId, pendingIncomingIccid, clean);
    }

    private void clearPendingIncomingLocked() {
        this.pendingIncomingCallId = "";
        this.pendingIncomingEventId = "";
        this.pendingIncomingSubId = -1;
        this.pendingIncomingIccid = "";
        this.pendingIncomingCaller = "";
    }

    private void stopPreparedLeaseIfMatchesLocked(String callId) {
        if (leasedCall != null && !leasedCall.active
                && callId != null && !callId.isEmpty() && callId.equals(leasedCall.callId)) {
            leasedCall.prepareRefCount = 0;
            backend.stopCallAudio();
            leasedCall = null;
        }
    }

    public synchronized JSONObject prepareVoiceCall(JSONObject req) {
        String guardErr = checkVoiceEligibilityLocked(req);
        if (!guardErr.isEmpty()) return fail(guardErr);

        String callId = req.optString("call_id").trim();
        String opId = req.optString("operation_id").trim();
        int subId = req.optInt("sub_id", -1);
        String expectedIccid = req.optString("expected_iccid").trim();
        CompanionIccidValidator.Result normIccid = CompanionIccidValidator.normalize(expectedIccid, false);
        long subGen = req.optLong("sub_generation", 0L);
        long ttlMs = normalizeTtlMs(req.optInt("lease_ttl_seconds", 15));
        if (callId.isEmpty() || opId.isEmpty()) return fail("invalid_voice_prepare");

        if (leasedCall != null) {
            if (!leasedCall.active
                    && callId.equals(leasedCall.callId)
                    && leasedCall.subId == subId
                    && normIccid.valid
                    && normIccid.canonicalIccid.equals(leasedCall.iccid)
                    && leasedCall.subGeneration == subGen) {
                if (backend.hasHeldOrWaitingOrConcurrentCall() || backend.hasOtherNonIdleSubscription(subId)) {
                    return fail("concurrent_call_rejected");
                }
                leasedCall.prepareRefCount++;
                long now = clock.nowMs();
                leasedCall.leaseTtlMs = Math.max(leasedCall.leaseTtlMs, ttlMs);
                leasedCall.prepareExpiresAtMs = Math.max(leasedCall.prepareExpiresAtMs, now + DEFAULT_PREPARE_TTL_MS);
                leasedCall.leaseExpiresAtMs = Math.max(leasedCall.leaseExpiresAtMs, now + leasedCall.leaseTtlMs);
                JSONObject ok = new JSONObject();
                try {
                    ok.put("accepted", true);
                    ok.put("call_id", callId);
                    ok.put("downlink_ready", true);
                    ok.put("uplink_ready", true);
                    ok.put("lease_expires_at_ms", leasedCall.leaseExpiresAtMs);
                } catch (JSONException ignored) {}
                return ok;
            }
            return fail("call_busy");
        }
        if (backend.hasHeldOrWaitingOrConcurrentCall() || backend.hasOtherNonIdleSubscription(subId)) {
            return fail("concurrent_call_rejected");
        }

        AudioStartResult audio = backend.startCallAudio(callId);
        if (audio == null || !audio.downlinkReady || !audio.uplinkReady) {
            backend.stopCallAudio();
            boolean dl = audio != null && audio.downlinkReady;
            boolean ul = audio != null && audio.uplinkReady;
            boolean incallFailed = dl && !ul;
            if (stateMachine != null) {
                stateMachine.updateAudioCapabilities(dl, ul, incallFailed);
            }
            String reason = (audio != null && !audio.blockingReason.isEmpty())
                ? audio.blockingReason
                : (dl ? "incall_music_unavailable" : "capture_audio_output_unavailable");
            return failAudio(reason, dl, ul);
        }
        if (stateMachine != null) {
            stateMachine.updateAudioCapabilities(true, true, false);
        }

        long now = clock.nowMs();
        leasedCall = new LeasedCall(callId, opId, subId, normIccid.canonicalIccid, subGen, now, ttlMs);
        JSONObject ok = new JSONObject();
        try {
            ok.put("accepted", true);
            ok.put("call_id", callId);
            ok.put("downlink_ready", true);
            ok.put("uplink_ready", true);
            ok.put("lease_expires_at_ms", leasedCall.leaseExpiresAtMs);
        } catch (JSONException ignored) {}
        return ok;
    }

    public synchronized JSONObject dialVoiceCall(JSONObject req) {
        String callId = req == null ? "" : req.optString("call_id").trim();
        String guardErr = checkVoiceEligibilityLocked(req);
        if (!guardErr.isEmpty()) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail(guardErr);
        }

        String callee = req.optString("callee").trim();
        if (callId.isEmpty() || callee.isEmpty()) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("invalid_dial_request");
        }
        if (backend.isEmergencyNumber(callee)) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("emergency_number_rejected");
        }
        if (leasedCall == null || !leasedCall.prepared || !callId.equals(leasedCall.callId)) {
            return fail("media_not_prepared");
        }
        if (backend.hasOtherNonIdleSubscription(leasedCall.subId) || backend.hasHeldOrWaitingOrConcurrentCall()) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("concurrent_call_rejected");
        }
        if (backend.queryCallStateForSub(leasedCall.subId) != TelecomCallState.IDLE
                || backend.queryCallState() != TelecomCallState.IDLE) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("call_busy");
        }
        if (!backend.hasPhoneAccountHandle(leasedCall.subId)) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("phone_account_handle_missing");
        }
        boolean placed = backend.placeCall(leasedCall.subId, callee);
        if (!placed) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("telecom_place_call_failed");
        }
        long now = clock.nowMs();
        leasedCall.active = true;
        leasedCall.dialedAtMs = now;
        leasedCall.sawOffhook = (backend.queryCallStateForSub(leasedCall.subId) == TelecomCallState.OFFHOOK);
        leasedCall.lastRenewedAtMs = now;
        leasedCall.leaseExpiresAtMs = now + leasedCall.leaseTtlMs;
        JSONObject ok = new JSONObject();
        try {
            ok.put("accepted", true);
            ok.put("call_id", callId);
            ok.put("code", "admitted");
            ok.put("downlink_ready", true);
            ok.put("uplink_ready", true);
        } catch (JSONException ignored) {}
        return ok;
    }

    public synchronized JSONObject answerVoiceCall(JSONObject req) {
        String callId = req == null ? "" : req.optString("call_id").trim();
        String incomingEventId = req == null ? "" : req.optString("incoming_event_id").trim();
        String guardErr = checkVoiceEligibilityLocked(req);
        if (!guardErr.isEmpty()) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail(guardErr);
        }

        if (callId.isEmpty() || incomingEventId.isEmpty()) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("invalid_answer_request");
        }
        if (incomingEventId.equals(lastAnsweredElsewhereEventId)
                || (incomingEventId.equals(pendingIncomingEventId)
                    && pendingIncomingSubId > 0
                    && backend.queryCallStateForSub(pendingIncomingSubId) == TelecomCallState.OFFHOOK)) {
            if (leasedCall != null && !leasedCall.active && callId.equals(leasedCall.callId)) {
                leasedCall.prepareRefCount = 0;
            }
            stopPreparedLeaseIfMatchesLocked(callId);
            if (incomingEventId.equals(pendingIncomingEventId)) {
                lastAnsweredElsewhereEventId = incomingEventId;
                String cid = !callId.isEmpty() ? callId : pendingIncomingCallId;
                String cardId = pendingIncomingIccid;
                clearPendingIncomingLocked();
                emitEvent("answered_elsewhere", cid, incomingEventId, cardId, "answered_on_host");
            }
            return failConflict("answered_elsewhere");
        }
        if (leasedCall == null || !leasedCall.prepared || !callId.equals(leasedCall.callId)) {
            return fail("media_not_prepared");
        }
        if (!incomingEventId.equals(pendingIncomingEventId)
                || leasedCall.subId != pendingIncomingSubId
                || !leasedCall.iccid.equals(pendingIncomingIccid)) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("incoming_identity_mismatch");
        }
        if (backend.hasOtherNonIdleSubscription(leasedCall.subId) || backend.hasHeldOrWaitingOrConcurrentCall()) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("concurrent_call_rejected");
        }
        if (backend.queryCallStateForSub(leasedCall.subId) != TelecomCallState.RINGING) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("call_not_ringing_or_background_active");
        }
        boolean answered = backend.acceptRingingCall();
        if (!answered) {
            stopPreparedLeaseIfMatchesLocked(callId);
            return fail("telecom_answer_failed");
        }
        long now = clock.nowMs();
        leasedCall.active = true;
        leasedCall.sawOffhook = true;
        leasedCall.lastRenewedAtMs = now;
        leasedCall.leaseExpiresAtMs = now + leasedCall.leaseTtlMs;
        clearPendingIncomingLocked();
        JSONObject ok = new JSONObject();
        try {
            ok.put("accepted", true);
            ok.put("call_id", callId);
            ok.put("code", "accepted");
            ok.put("downlink_ready", true);
            ok.put("uplink_ready", true);
        } catch (JSONException ignored) {}
        return ok;
    }

    public synchronized JSONObject rejectVoiceCall(JSONObject req) {
        String guardErr = checkVoiceEligibilityLocked(req);
        if (!guardErr.isEmpty()) return fail(guardErr);

        String callId = req.optString("call_id").trim();
        String incomingEventId = req.optString("incoming_event_id").trim();
        int subId = req.optInt("sub_id", -1);
        CompanionIccidValidator.Result norm = CompanionIccidValidator.normalize(req.optString("expected_iccid").trim(), false);
        if (incomingEventId.isEmpty() || !norm.valid) return fail("invalid_reject_request");
        if (leasedCall != null && leasedCall.active) return fail("call_busy");
        if (!incomingEventId.equals(pendingIncomingEventId)
                || subId != pendingIncomingSubId
                || !norm.canonicalIccid.equals(pendingIncomingIccid)) {
            return fail("incoming_identity_mismatch");
        }
        if (backend.hasOtherNonIdleSubscription(subId) || backend.hasHeldOrWaitingOrConcurrentCall()) {
            return fail("concurrent_call_rejected");
        }
        if (backend.queryCallStateForSub(subId) != TelecomCallState.RINGING) {
            return fail("call_not_ringing");
        }
        boolean ended = backend.endCall();
        if (!ended) {
            return fail("telecom_reject_failed");
        }
        String resolvedCallId = !callId.isEmpty() ? callId : pendingIncomingCallId;
        String resolvedCardId = pendingIncomingIccid;
        clearPendingIncomingLocked();
        emitEvent("rejected", resolvedCallId, incomingEventId, resolvedCardId, "remote_rejected");
        JSONObject ok = new JSONObject();
        try {
            ok.put("accepted", true);
            if (!resolvedCallId.isEmpty()) ok.put("call_id", resolvedCallId);
            ok.put("incoming_event_id", incomingEventId);
            ok.put("call_phase", "rejected");
        } catch (JSONException ignored) {}
        return ok;
    }

    public synchronized void onObservedTelecomState(TelecomCallState st) {
        onObservedTelecomState(-1, st);
    }

    public synchronized void onObservedTelecomState(int subId, TelecomCallState st) {
        if (st == null) return;
        if (leasedCall != null && leasedCall.active && !leasedCall.ending) {
            if (subId > 0 && subId != leasedCall.subId) return;
            if (st == TelecomCallState.OFFHOOK && !leasedCall.sawOffhook) {
                leasedCall.sawOffhook = true;
                emitEvent("active", leasedCall.callId, "", leasedCall.iccid, "carrier_offhook");
                return;
            }
            if (leasedCall.sawOffhook && st == TelecomCallState.IDLE) {
                LeasedCall ended = leasedCall;
                leasedCall = null;
                backend.stopCallAudio();
                emitEvent("ended", ended.callId, "", ended.iccid, "carrier_call_ended");
                return;
            }
            if (!leasedCall.sawOffhook && leasedCall.dialedAtMs > 0L
                    && clock.nowMs() - leasedCall.dialedAtMs >= 15_000L
                    && st == TelecomCallState.IDLE) {
                LeasedCall ended = leasedCall;
                leasedCall = null;
                backend.stopCallAudio();
                emitEvent("ended", ended.callId, "", ended.iccid, "dial_never_offhook");
                return;
            }
            return;
        }
        if ((leasedCall == null || !leasedCall.active) && !pendingIncomingEventId.isEmpty()) {
            if (subId > 0 && pendingIncomingSubId > 0 && subId != pendingIncomingSubId) return;
            if (st == TelecomCallState.OFFHOOK || st == TelecomCallState.IDLE) {
                if (leasedCall != null && !leasedCall.active) {
                    backend.stopCallAudio();
                    leasedCall = null;
                }
                String cid = pendingIncomingCallId;
                String iev = pendingIncomingEventId;
                String cardId = pendingIncomingIccid;
                clearPendingIncomingLocked();
                if (st == TelecomCallState.OFFHOOK) {
                    lastAnsweredElsewhereEventId = iev;
                    emitEvent("answered_elsewhere", cid, iev, cardId, "answered_on_host");
                } else {
                    emitEvent("missed", cid, iev, cardId, "caller_abandoned");
                }
            }
        }
    }

    public synchronized JSONObject renewVoiceLease(String callId, long renewalSeq, int leaseTtlSeconds) {
        long now = clock.nowMs();
        if (leasedCall == null || callId == null || !callId.equals(leasedCall.callId)) {
            return fail("call_not_active");
        }
        if (leasedCall.ending) return fail("call_ending");
        if (now >= leasedCall.leaseExpiresAtMs) return fail("lease_expired");
        if (renewalSeq <= leasedCall.renewalSeq) return fail("stale_renewal_seq");
        long ttlMs = leaseTtlSeconds > 0 ? normalizeTtlMs(leaseTtlSeconds) : leasedCall.leaseTtlMs;
        leasedCall.renewalSeq = renewalSeq;
        leasedCall.leaseTtlMs = ttlMs;
        leasedCall.lastRenewedAtMs = now;
        leasedCall.leaseExpiresAtMs = now + ttlMs;
        JSONObject ok = new JSONObject();
        try {
            ok.put("accepted", true);
            ok.put("call_id", callId);
            ok.put("renewal_seq", leasedCall.renewalSeq);
            ok.put("lease_expires_at_ms", leasedCall.leaseExpiresAtMs);
        } catch (JSONException ignored) {}
        return ok;
    }

    public synchronized JSONObject hangupVoiceCall(String callId, String reason) {
        if (leasedCall == null || (callId != null && !callId.isEmpty() && !callId.equals(leasedCall.callId))) {
            // NEVER hang up an unleased local call!
            JSONObject ok = new JSONObject();
            try { ok.put("accepted", true); ok.put("call_phase", "ended"); } catch (JSONException ignored) {}
            return ok;
        }
        String cleanReason = (reason == null || reason.trim().isEmpty()) ? "remote_hangup" : reason.trim();
        boolean preAdmissionMediaCleanup = "media_stopped".equals(cleanReason)
            || "fallback_wss".equals(cleanReason)
            || "terminate".equals(cleanReason);
        if (preAdmissionMediaCleanup) {
            if (leasedCall.active) {
                JSONObject ok = new JSONObject();
                try {
                    ok.put("accepted", true);
                    ok.put("call_id", leasedCall.callId);
                    ok.put("call_phase", "active");
                    ok.put("ending_unknown", false);
                } catch (JSONException ignored) {}
                return ok;
            }
            // AgentService ref-counts prepared contenders in HostedVoiceSessionManager and sends
            // media_stopped/terminate only after the last prepared session for callId closes (PV-1).
            leasedCall.prepareRefCount = 0;
        }
        return executePhysicalHangupLocked(clock.nowMs(), cleanReason);
    }

    /**
     * Fixes upstream {@code TelephonyCore.disconnect():898} paid-call leak:
     * on `:app` Binder death or explicit client disconnect, immediately executes physical
     * {@code telecom.endCall()} ONLY if MDD owns an active leased call, never leaving a paid
     * carrier leg dangling!
     */
    public synchronized void onClientDisconnected(String reason) {
        if (leasedCall == null) {
            backend.stopCallAudio();
            return;
        }
        executePhysicalHangupLocked(clock.nowMs(), reason == null ? "client_binder_died" : reason);
    }

    /**
     * Autonomous 15 s lease watchdog + 3 s idle readback + 45 s {@code ending_unknown} ceiling tick.
     */
    public synchronized void evaluateWatchdogTick() {
        long now = clock.nowMs();
        if (leasedCall != null && !leasedCall.ending) {
            if (leasedCall.active && now >= leasedCall.leaseExpiresAtMs) {
                long lostAt = Math.min(now, Math.max(leasedCall.lastRenewedAtMs,
                    leasedCall.leaseExpiresAtMs - leasedCall.leaseTtlMs));
                executePhysicalHangupLocked(lostAt, "control_lease_expired");
                return;
            }
            if (!leasedCall.active && now >= leasedCall.prepareExpiresAtMs) {
                leasedCall.prepareRefCount = 0;
                executePhysicalHangupLocked(now, "media_stopped");
                return;
            }
        }
        if (quarantine != null && now >= quarantine.nextProbeAtMs) {
            TelecomCallState st = backend.queryCallStateForSub(quarantine.subId);
            boolean siblingBusy = backend.hasOtherNonIdleSubscription(quarantine.subId);
            if (st == TelecomCallState.IDLE
                    && (siblingBusy || backend.queryCallState() == TelecomCallState.IDLE)) {
                String resolvedId = quarantine.callId;
                String resolvedCardId = quarantine.iccid;
                quarantine = null;
                if (stateMachine != null) stateMachine.setQuarantined(false);
                emitEvent("ended_reconciled", resolvedId, "", resolvedCardId, "telephony_idle_verified");
                return;
            }
            if (now - quarantine.anchoredAtMs >= DEFAULT_QUARANTINE_CEILING_MS) {
                if (siblingBusy && st != TelecomCallState.IDLE) {
                    quarantine.nextProbeAtMs = now + DEFAULT_PROBE_INTERVAL_MS;
                    return;
                }
                if (!siblingBusy && (st != TelecomCallState.IDLE
                        || backend.queryCallState() != TelecomCallState.IDLE)) {
                    backend.endCall();
                }
                backend.stopCallAudio();
                String expiredId = quarantine.callId;
                String expiredCardId = quarantine.iccid;
                quarantine = null;
                if (stateMachine != null) stateMachine.setQuarantined(false);
                emitEvent("ended_reconciled", expiredId, "", expiredCardId, "ending_unknown_ceiling_reconciled");
                return;
            }
            if (!siblingBusy && quarantine.retries < DEFAULT_MAX_TEARDOWN_RETRIES) {
                quarantine.retries++;
                backend.endCall();
            }
            quarantine.nextProbeAtMs = now + DEFAULT_PROBE_INTERVAL_MS;
            return;
        }
        if (leasedCall != null && leasedCall.active && !leasedCall.ending) {
            onObservedTelecomState(leasedCall.subId, backend.queryCallStateForSub(leasedCall.subId));
        } else if ((leasedCall == null || !leasedCall.active) && !pendingIncomingEventId.isEmpty() && pendingIncomingSubId > 0) {
            onObservedTelecomState(pendingIncomingSubId, backend.queryCallStateForSub(pendingIncomingSubId));
        }
    }

    public synchronized JSONObject probeVoiceIdle(String callId) {
        boolean idle;
        if (quarantine != null && (callId == null || callId.isEmpty() || callId.equals(quarantine.callId))) {
            TelecomCallState st = backend.queryCallStateForSub(quarantine.subId);
            boolean siblingBusy = backend.hasOtherNonIdleSubscription(quarantine.subId);
            idle = st == TelecomCallState.IDLE
                && (siblingBusy || backend.queryCallState() == TelecomCallState.IDLE);
        } else if (leasedCall != null && (callId == null || callId.isEmpty() || callId.equals(leasedCall.callId))) {
            idle = backend.queryCallStateForSub(leasedCall.subId) == TelecomCallState.IDLE;
        } else {
            idle = backend.queryCallState() == TelecomCallState.IDLE;
        }
        if (idle && quarantine != null && (callId == null || callId.isEmpty() || callId.equals(quarantine.callId))) {
            String resolvedId = quarantine.callId;
            String resolvedCardId = quarantine.iccid;
            quarantine = null;
            if (stateMachine != null) stateMachine.setQuarantined(false);
            emitEvent("ended_reconciled", resolvedId, "", resolvedCardId, "telephony_idle_verified");
        }
        JSONObject r = new JSONObject();
        try {
            r.put("status", idle ? "idle" : "still_active");
            r.put("quarantined", quarantine != null);
        } catch (JSONException ignored) {}
        return r;
    }

    /** Pre-admission PCM gate: NEVER emit captured downlink PCM without an admitted leased call! */
    public synchronized void onCapturedDownlinkPcm16k(byte[] pcm640) {
        if (leasedCall == null || !leasedCall.active || leasedCall.ending) return;
        if (pcm640 == null || pcm640.length != PCM_16K_FRAME_BYTES) return;
        backend.emitDownlinkPcm16k(leasedCall.callId, pcm640);
    }

    public synchronized void pushUplinkPcm16k(String callId, byte[] pcm640) {
        if (leasedCall == null || !leasedCall.active || leasedCall.ending) return;
        if (callId == null || !callId.equals(leasedCall.callId)) return;
        if (pcm640 == null || pcm640.length != PCM_16K_FRAME_BYTES) return;
        backend.pushUplinkPcm16k(pcm640);
    }

    public synchronized boolean isQuarantined() {
        return quarantine != null;
    }

    public synchronized boolean hasActiveLeasedCall() {
        return leasedCall != null;
    }

    private JSONObject executePhysicalHangupLocked(long anchorAtMs, String reason) {
        LeasedCall cur = leasedCall;
        leasedCall = null;
        cur.ending = true;
        backend.stopCallAudio();
        if (!cur.active) {
            boolean quietMediaCleanup = "media_stopped".equals(reason)
                || "fallback_wss".equals(reason)
                || "terminate".equals(reason);
            if (!quietMediaCleanup) {
                emitEvent("ended", cur.callId, "", cur.iccid, reason);
            }
            JSONObject ok = new JSONObject();
            try {
                ok.put("accepted", true);
                ok.put("call_id", cur.callId);
                ok.put("call_phase", quietMediaCleanup ? "stopped" : "ended");
                ok.put("ending_unknown", false);
            } catch (JSONException ignored) {}
            return ok;
        }
        // Cross-SIM hangup fence (CV-H1):
        // - Skip global telecom.endCall() ONLY when our leased subId is confirmed IDLE outside the
        //   async placeCall() setup window AND either a sibling SIM is busy or global state is IDLE.
        // - When a sibling SIM is non-idle while our leased sub is non-idle or still in dial setup,
        //   defer global endCall() by entering Quarantine so we never hang up the sibling SIM call.
        long now = clock.nowMs();
        TelecomCallState subSt = backend.queryCallStateForSub(cur.subId);
        boolean siblingBusy = backend.hasOtherNonIdleSubscription(cur.subId);
        boolean inDialSetup = !cur.sawOffhook && cur.dialedAtMs > 0L && (now - cur.dialedAtMs) < 15_000L;

        if (subSt == TelecomCallState.IDLE && !inDialSetup
                && (siblingBusy || backend.queryCallState() == TelecomCallState.IDLE)) {
            emitEvent("ended", cur.callId, "", cur.iccid, reason);
            JSONObject ok = new JSONObject();
            try {
                ok.put("accepted", true);
                ok.put("call_id", cur.callId);
                ok.put("call_phase", "ended");
                ok.put("ending_unknown", false);
            } catch (JSONException ignored) {}
            return ok;
        }

        boolean idleNow = false;
        if (!siblingBusy) {
            boolean endOk = backend.endCall();
            TelecomCallState postSub = backend.queryCallStateForSub(cur.subId);
            TelecomCallState postGlobal = backend.queryCallState();
            idleNow = endOk && postSub == TelecomCallState.IDLE && postGlobal == TelecomCallState.IDLE;
        }
        if (!idleNow) {
            long anchor = (anchorAtMs > 0L && anchorAtMs <= now) ? anchorAtMs : now;
            quarantine = new Quarantine(cur.callId, cur.subId, cur.iccid, anchor, now + DEFAULT_PROBE_INTERVAL_MS);
            if (stateMachine != null) stateMachine.setQuarantined(true);
            emitEvent("ending_unknown", cur.callId, "", cur.iccid, reason);
            JSONObject r = new JSONObject();
            try {
                r.put("accepted", false);
                r.put("call_id", cur.callId);
                r.put("call_phase", "ending_unknown");
                r.put("ending_unknown", true);
                r.put("error_code", "ending_unknown");
            } catch (JSONException ignored) {}
            return r;
        }
        emitEvent("ended", cur.callId, "", cur.iccid, reason);
        JSONObject ok = new JSONObject();
        try {
            ok.put("accepted", true);
            ok.put("call_id", cur.callId);
            ok.put("call_phase", "ended");
            ok.put("ending_unknown", false);
        } catch (JSONException ignored) {}
        return ok;
    }

    private String checkVoiceEligibilityLocked(JSONObject req) {
        if (!singleSimDedicatedVoiceEnabled) return "dedicated_single_sim_voice_disabled";
        if (quarantine != null) return "ending_unknown";
        if (req == null) return "invalid_request";

        int subId = req.optInt("sub_id", -1);
        String expectedIccid = req.optString("expected_iccid").trim();
        long expectedGen = req.optLong("sub_generation", 0L);
        if (subId <= 0 || expectedIccid.isEmpty() || expectedGen <= 0L) {
            return "explicit_subscription_required";
        }
        CompanionIccidValidator.Result norm = CompanionIccidValidator.normalize(expectedIccid, false);
        if (!norm.valid) return CompanionIccidValidator.ERR_NON_DECIMAL;

        List<CompanionStateMachine.SimSlotFact> active = backend.activeSubscriptions();
        int validActiveCount = 0;
        CompanionStateMachine.SimSlotFact matched = null;
        if (active != null) {
            for (CompanionStateMachine.SimSlotFact sim : active) {
                if (sim == null || sim.slotIndex < 0 || sim.subId <= 0) continue;
                if (sim.iccidValid) validActiveCount++;
                if (sim.subId == subId && sim.iccidValid
                        && norm.canonicalIccid.equals(sim.canonicalIccid)
                        && sim.subGeneration == expectedGen) {
                    matched = sim;
                }
            }
        }
        if (validActiveCount == 0) return "no_active_sim";
        if (matched == null) return "subscription_identity_mismatch";
        if (matched.slotEsimBusy) return "esim_operation_in_progress";
        if (!matched.callAccountReady || !backend.hasPhoneAccountHandle(matched.subId)) {
            return "phone_account_handle_missing";
        }
        return "";
    }

    private void emitEvent(String phase, String callId, String incomingEventId, String cardId, String reason) {
        JSONObject ev = new JSONObject();
        try {
            ev.put("kind", "call_state_changed");
            if (callId != null && !callId.isEmpty()) ev.put("call_id", callId);
            if (incomingEventId != null && !incomingEventId.isEmpty()) ev.put("incoming_event_id", incomingEventId);
            if (cardId != null && !cardId.isEmpty()) ev.put("card_id", cardId);
            ev.put("call_phase", phase);
            ev.put("reason", reason == null ? "" : reason);
        } catch (JSONException ignored) {}
        backend.emitVoiceEvent(ev);
    }

    private static long normalizeTtlMs(int ttlSec) {
        long ms = ttlSec > 0 ? ttlSec * 1000L : DEFAULT_LEASE_TTL_MS;
        return Math.max(5_000L, Math.min(30_000L, ms));
    }

    private static JSONObject fail(String code) {
        JSONObject r = new JSONObject();
        try {
            r.put("accepted", false);
            r.put("error_code", code);
        } catch (JSONException ignored) {}
        return r;
    }

    private static JSONObject failConflict(String code) {
        JSONObject r = fail(code);
        try {
            r.put("failure_kind", "conflict");
        } catch (JSONException ignored) {}
        return r;
    }

    private static JSONObject failAudio(String code, boolean dl, boolean ul) {
        JSONObject r = fail(code);
        try {
            r.put("downlink_ready", dl);
            r.put("uplink_ready", ul);
        } catch (JSONException ignored) {}
        return r;
    }
}
