package com.lovitus.mddagent.phonelink;

import org.json.JSONException;
import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Milestone 5A explicit-subscription SMS controller inside {@code :phonelink-companion}.
 *
 * <p>Hard guardrails:
 * <ul>
 *   <li>ZERO default-SIM fallback: requires exact {@code (sub_id, expected_iccid, sub_generation)}
 *       matching a currently active SIM slot ({@code slotIndex >= 0}) right before dispatch.</li>
 *   <li>Host-side {@code operation_id} idempotency ({@code operation_id_reused} on payload
 *       mismatch; cached outcome on exact repeat; ZERO automatic paid retry).</li>
 *   <li>Bounded receipt tracking with TTL &amp; max-capacity cleanup (no dynamic receiver leak).</li>
 *   <li>Inbound attribution quarantines {@code sms_subscription_unattributable} when {@code subId <= 0}
 *       cannot be proven against a single active SIM.</li>
 * </ul>
 */
public final class CompanionSmsController {
    public static final int MAX_CACHED_OPERATIONS = 256;
    public static final long RECEIPT_TTL_MS = 120_000L;

    public interface Clock {
        long nowMs();
    }

    public static final class DispatchOutcome {
        public final boolean accepted;
        public final int partsTotal;
        public final int partsSubmitted;
        public final boolean partialFailure;
        public final boolean possiblyDispatched;
        public final String deliveryState;
        public final String errorCode;
        public final String reason;

        public DispatchOutcome(boolean accepted, int partsTotal, int partsSubmitted,
                               boolean partialFailure, boolean possiblyDispatched,
                               String deliveryState, String errorCode, String reason) {
            this.accepted = accepted;
            this.partsTotal = Math.max(0, partsTotal);
            this.partsSubmitted = Math.max(0, partsSubmitted);
            this.partialFailure = partialFailure;
            this.possiblyDispatched = possiblyDispatched;
            this.deliveryState = deliveryState == null ? "" : deliveryState;
            this.errorCode = errorCode == null ? "" : errorCode;
            this.reason = reason == null ? "" : reason;
        }
    }

    public interface SmsBackend {
        List<CompanionStateMachine.SimSlotFact> activeSubscriptions();
        DispatchOutcome dispatchMultipartSms(int subId, String operationId, String recipient, String body);
        default void cleanupExpiredReceivers(long nowMs) {}
    }

    private static final class CachedOperation {
        final String fingerprint;
        final JSONObject response;
        final long createdAtMs;

        CachedOperation(String fingerprint, JSONObject response, long createdAtMs) {
            this.fingerprint = fingerprint;
            this.response = response;
            this.createdAtMs = createdAtMs;
        }
    }

    private final SmsBackend backend;
    private final Clock clock;
    private final Map<String, CachedOperation> opCache = new LinkedHashMap<>();
    private final Map<String, String> inFlightOps = new LinkedHashMap<>();

    public CompanionSmsController(SmsBackend backend, Clock clock) {
        this.backend = backend;
        this.clock = clock == null ? System::currentTimeMillis : clock;
    }

    public JSONObject sendSms(JSONObject req) {
        long now = clock.nowMs();
        if (req == null) return errorResponse("", "rejected", "invalid_request", "Missing SMS request", false);
        String opId = req.optString("operation_id").trim();
        int subId = req.optInt("sub_id", -1);
        String expectedIccid = req.optString("expected_iccid").trim();
        long expectedGen = req.optLong("sub_generation", 0L);
        String recipient = req.optString("recipient").trim();
        String body = req.optString("body");

        if (opId.isEmpty() || subId <= 0 || expectedIccid.isEmpty() || expectedGen <= 0L
                || recipient.isEmpty() || body == null || body.trim().isEmpty()) {
            return errorResponse(opId, "rejected", "explicit_subscription_required",
                "operation_id, sub_id, expected_iccid, sub_generation, recipient, and body are required (no default SIM fallback)", false);
        }
        CompanionIccidValidator.Result normExpected = CompanionIccidValidator.normalize(expectedIccid, false);
        if (!normExpected.valid) {
            return errorResponse(opId, "rejected", CompanionIccidValidator.ERR_NON_DECIMAL,
                "Expected ICCID must be canonical 10..22 decimal digits", false);
        }

        String fp = sha256(subId + "|" + normExpected.canonicalIccid + "|" + expectedGen + "|" + recipient + "|" + body);
        synchronized (this) {
            purgeExpiredLocked(now);
            CachedOperation prev = opCache.get(opId);
            if (prev != null) {
                if (!prev.fingerprint.equals(fp)) {
                    return errorResponse(opId, "conflict", "operation_id_reused",
                        "operation_id was already used for a different SMS payload", false);
                }
                return copyJson(prev.response);
            }
            String inFlightFp = inFlightOps.get(opId);
            if (inFlightFp != null) {
                if (!inFlightFp.equals(fp)) {
                    return errorResponse(opId, "conflict", "operation_id_reused",
                        "operation_id is already in flight for a different SMS payload", false);
                }
                return errorResponse(opId, "conflict", "operation_in_progress",
                    "operation_id is already in progress", false);
            }
            inFlightOps.put(opId, fp);
        }

        try {
            backend.cleanupExpiredReceivers(now);

            // Re-verify active subscription immediately before dispatch — ZERO default-SIM fallback!
            CompanionStateMachine.SimSlotFact matched = null;
            List<CompanionStateMachine.SimSlotFact> active = backend.activeSubscriptions();
            if (active != null) {
                for (CompanionStateMachine.SimSlotFact sim : active) {
                    if (sim != null && sim.subId == subId && sim.slotIndex >= 0
                            && sim.iccidValid
                            && normExpected.canonicalIccid.equals(sim.canonicalIccid)
                            && sim.subGeneration == expectedGen) {
                        matched = sim;
                        break;
                    }
                }
            }
            if (matched == null) {
                return errorResponse(opId, "conflict", "subscription_identity_mismatch",
                    "Active SIM subscription does not match exact (sub_id, expected_iccid, sub_generation)", false);
            }
            if (matched.slotEsimBusy) {
                return errorResponse(opId, "conflict", "esim_operation_in_progress",
                    "Slot has an active eSIM operation barrier", false);
            }

            DispatchOutcome outcome;
            try {
                outcome = backend.dispatchMultipartSms(matched.subId, opId, recipient, body);
            } catch (Exception ex) {
                outcome = new DispatchOutcome(false, 1, 0, false, true,
                    "delivery_unknown", "sms_dispatch_uncertain", ex.getMessage());
            }
            if (outcome == null) {
                outcome = new DispatchOutcome(false, 1, 0, false, true,
                    "delivery_unknown", "sms_dispatch_uncertain", "Empty dispatch outcome");
            }

            JSONObject resp = new JSONObject();
            try {
                resp.put("accepted", outcome.accepted);
                resp.put("operation_id", opId);
                resp.put("sub_id", matched.subId);
                resp.put("card_id", matched.canonicalIccid);
                resp.put("parts_total", outcome.partsTotal);
                resp.put("parts_submitted", outcome.partsSubmitted);
                resp.put("partial_failure", outcome.partialFailure);
                resp.put("possibly_dispatched", outcome.possiblyDispatched || outcome.partsSubmitted > 0);
                resp.put("delivery_state", outcome.deliveryState.isEmpty()
                    ? (outcome.accepted ? "submitted" : (outcome.possiblyDispatched ? "delivery_unknown" : "failed"))
                    : outcome.deliveryState);
                if (!outcome.accepted) {
                    resp.put("failure_kind", (outcome.possiblyDispatched || outcome.partsSubmitted > 0) ? "transport" : "failed");
                }
                if (!outcome.errorCode.isEmpty()) resp.put("error_code", outcome.errorCode);
                if (!outcome.reason.isEmpty()) resp.put("reason", outcome.reason);
            } catch (JSONException ignored) {}

            synchronized (this) {
                cacheOperationLocked(opId, fp, resp, clock.nowMs());
                inFlightOps.remove(opId);
            }
            return copyJson(resp);
        } finally {
            synchronized (this) {
                inFlightOps.remove(opId);
            }
        }
    }

    /**
     * Attributes an inbound SMS (from either {@code SMS_RECEIVED} PDU or {@code content://sms}).
     * If {@code subId <= 0} and attribution cannot be proven against a single valid active SIM,
     * returns a quarantined event ({@code unattributable=true, blocking_reason="sms_subscription_unattributable"})
     * instead of guessing Android's default SIM!
     */
    public JSONObject attributeInboundSms(int subId, String sender, String body,
                                          long timestampMs, String reference, String sourceChannel) {
        List<CompanionStateMachine.SimSlotFact> active = backend.activeSubscriptions();
        CompanionStateMachine.SimSlotFact matched = null;
        int validActiveCount = 0;
        CompanionStateMachine.SimSlotFact soleValid = null;
        if (active != null) {
            for (CompanionStateMachine.SimSlotFact s : active) {
                if (s == null || s.slotIndex < 0 || s.subId <= 0) continue;
                if (s.iccidValid) {
                    validActiveCount++;
                    soleValid = s;
                }
                if (subId > 0 && s.subId == subId) {
                    matched = s;
                }
            }
        }
        // Only infer sole SIM when subId was absent (-1) AND there is unambiguously 1 active valid SIM.
        if (matched == null && subId <= 0 && validActiveCount == 1) {
            matched = soleValid;
        }

        JSONObject ev = new JSONObject();
        try {
            ev.put("provider_kind", "phonelink_internal_sim");
            ev.put("source_channel", sourceChannel == null ? "pdu" : sourceChannel);
            ev.put("peer", sender == null ? "" : sender.trim());
            ev.put("body", body == null ? "" : body);
            ev.put("timestamp_ms", timestampMs);
            if (reference != null && !reference.isEmpty()) ev.put("reference", reference);

            if (matched == null) {
                ev.put("unattributable", true);
                ev.put("blocking_reason", "sms_subscription_unattributable");
                ev.put("sub_id", subId);
                return ev;
            }
            if (!matched.iccidValid) {
                ev.put("unattributable", true);
                ev.put("blocking_reason", CompanionIccidValidator.ERR_NON_DECIMAL);
                ev.put("sub_id", matched.subId);
                return ev;
            }
            ev.put("unattributable", false);
            ev.put("sub_id", matched.subId);
            ev.put("sub_generation", matched.subGeneration);
            ev.put("card_id", matched.canonicalIccid);
            ev.put("line_id", "hosted-" + matched.canonicalIccid);
            ev.put("runtime_id", matched.runtimeId);
            ev.put("runtime_generation", matched.runtimeGeneration);
        } catch (JSONException ignored) {}
        return ev;
    }

    public synchronized int cachedOperationCount() {
        return opCache.size();
    }

    public void purgeExpired() {
        long now = clock.nowMs();
        synchronized (this) {
            purgeExpiredLocked(now);
        }
        backend.cleanupExpiredReceivers(now);
    }

    private void cacheOperationLocked(String opId, String fp, JSONObject resp, long now) {
        opCache.put(opId, new CachedOperation(fp, copyJson(resp), now));
        while (opCache.size() > MAX_CACHED_OPERATIONS) {
            Iterator<String> it = opCache.keySet().iterator();
            if (!it.hasNext()) break;
            it.next();
            it.remove();
        }
    }

    private void purgeExpiredLocked(long nowMs) {
        Iterator<Map.Entry<String, CachedOperation>> it = opCache.entrySet().iterator();
        while (it.hasNext()) {
            if (nowMs - it.next().getValue().createdAtMs >= RECEIPT_TTL_MS) {
                it.remove();
            }
        }
    }

    private static JSONObject errorResponse(String opId, String kind, String code, String reason, boolean possiblyDispatched) {
        JSONObject r = new JSONObject();
        try {
            r.put("accepted", false);
            if (opId != null && !opId.isEmpty()) r.put("operation_id", opId);
            r.put("failure_kind", kind);
            r.put("error_code", code);
            r.put("reason", reason);
            r.put("possibly_dispatched", possiblyDispatched);
            r.put("delivery_state", possiblyDispatched ? "delivery_unknown" : "failed");
        } catch (JSONException ignored) {}
        return r;
    }

    private static JSONObject copyJson(JSONObject src) {
        try { return new JSONObject(src.toString()); } catch (JSONException e) { return new JSONObject(); }
    }

    private static String sha256(String input) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(input.getBytes(StandardCharsets.UTF_8));
            StringBuilder sb = new StringBuilder(d.length * 2);
            for (byte b : d) sb.append(String.format("%02x", b & 0xff));
            return sb.toString();
        } catch (Exception e) {
            throw new IllegalStateException(e);
        }
    }
}
