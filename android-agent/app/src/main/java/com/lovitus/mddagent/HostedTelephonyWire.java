package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.PhoneLinkCompanionController;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/**
 * Strict JSON wire builders, parsers, and fence validators for Core's
 * {@code hosted-telephony-v1} protocol ({@code go-runtime/agentlink/{hosted_line,telephony,protocol}.go}).
 *
 * <p>Core decodes every envelope with {@code DisallowUnknownFields()} and enforces
 * {@code TelephonyResponse.ValidateFor(requestID, req)} strictly across identity and
 * execution fence fields.
 */
final class HostedTelephonyWire {
    static final int SCHEMA_VERSION = 1;
    static final int DEFAULT_TTL_SECONDS = 15;
    static final long REFRESH_INTERVAL_MS = 5_000L;
    static final long EVENT_RETRY_INTERVAL_MS = 5_000L;
    static final String PROVIDER_KIND_ANDROID = "android_local_vowifi";
    static final String PROVIDER_KIND_PHONELINK = "phonelink_internal_sim";
    static final String KIND_SMS_DELIVERY = "sms_delivery";
    static final String KIND_INCOMING_CALL = "incoming_call";
    static final String KIND_CALL_STATE_CHANGED = "call_state_changed";
    static final int MAX_MEDIA_SIGNAL_SDP_BYTES = 32 * 1024;
    static final int MAX_MEDIA_SIGNAL_SDP_LINES = 256;
    static final int MAX_MEDIA_SIGNAL_CANDIDATE_BYTES = 1024;
    static final int MAX_MEDIA_SIGNAL_WIRE_BYTES = 65536;

    private HostedTelephonyWire() {}

    static final class HostedLineAckItemStatus {
        final String lineId;
        final String cardId;
        final String runtimeId;
        final boolean accepted;
        final String presenceState;
        final String code;
        final int ttlSeconds;

        HostedLineAckItemStatus(String lineId, String cardId, String runtimeId,
                                boolean accepted, String presenceState, String code, int ttlSeconds) {
            this.lineId = lineId == null ? "" : lineId;
            this.cardId = cardId == null ? "" : cardId;
            this.runtimeId = runtimeId == null ? "" : runtimeId;
            this.accepted = accepted;
            this.presenceState = presenceState == null ? "" : presenceState;
            this.code = code == null ? "" : code;
            this.ttlSeconds = Math.max(0, ttlSeconds);
        }

        boolean isConflict() {
            return "conflict".equals(presenceState);
        }

        boolean isRejected() {
            return !accepted || "rejected".equals(presenceState);
        }
    }

    static final class HostedLineAckStatus {
        final String processGeneration;
        final long publicationRevision;
        final boolean accepted;
        final int ttlSeconds;
        final String code;
        final List<HostedLineAckItemStatus> lines;
        final boolean hasConflict;
        final boolean hasRejection;
        final String primaryProblemCode;
        final String primaryProblemLineId;

        HostedLineAckStatus(String processGeneration, long publicationRevision, boolean accepted,
                            int ttlSeconds, String code, List<HostedLineAckItemStatus> lines) {
            this.processGeneration = processGeneration == null ? "" : processGeneration;
            this.publicationRevision = publicationRevision;
            this.accepted = accepted;
            this.ttlSeconds = Math.max(0, ttlSeconds);
            this.code = code == null ? "" : code;
            List<HostedLineAckItemStatus> copy = lines == null
                ? Collections.emptyList() : Collections.unmodifiableList(new ArrayList<>(lines));
            this.lines = copy;
            boolean conflict = false;
            boolean rejected = !accepted;
            String problemCode = !accepted ? this.code : "";
            String problemLine = "";
            for (HostedLineAckItemStatus item : copy) {
                if (item.isConflict()) {
                    conflict = true;
                    if (problemCode.isEmpty()) {
                        problemCode = item.code.isEmpty() ? "card_identity_ambiguous" : item.code;
                        problemLine = item.lineId;
                    }
                } else if (item.isRejected()) {
                    rejected = true;
                    if (problemCode.isEmpty()) {
                        problemCode = item.code.isEmpty() ? "hosted_line_rejected" : item.code;
                        problemLine = item.lineId;
                    }
                }
            }
            this.hasConflict = conflict;
            this.hasRejection = rejected;
            this.primaryProblemCode = problemCode;
            this.primaryProblemLineId = problemLine;
        }
    }

    static boolean isValidIdentifier(String raw) {
        if (raw == null || raw.isEmpty() || raw.length() > 128) return false;
        for (int i = 0; i < raw.length(); i++) {
            char c = raw.charAt(i);
            boolean ok = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
                || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == ':';
            if (!ok) return false;
        }
        return true;
    }

    static boolean isValidDecimalIccid(String raw) {
        return !LocalVowifiController.canonicalDecimalIccid(raw).isEmpty();
    }

    static boolean isValidTelephone(String raw) {
        if (raw == null || raw.isEmpty() || raw.length() > 32) return false;
        int digits = 0;
        for (int i = 0; i < raw.length(); i++) {
            char c = raw.charAt(i);
            if (c >= '0' && c <= '9') {
                digits++;
                continue;
            }
            if (c == '+' && i == 0) continue;
            return false;
        }
        return digits > 0;
    }

    static String truncateUtf8(String raw, int maxBytes) {
        if (raw == null || raw.isEmpty() || maxBytes <= 0) return "";
        String clean = raw.replace('\u0000', ' ').trim();
        byte[] bytes = clean.getBytes(StandardCharsets.UTF_8);
        if (bytes.length <= maxBytes) return clean;
        int end = clean.length();
        while (end > 0 && clean.substring(0, end).getBytes(StandardCharsets.UTF_8).length > maxBytes) {
            end--;
        }
        return clean.substring(0, end);
    }

    static String sanitizeCode(String raw, String fallback) {
        String clean = raw == null ? "" : raw.trim().replace(' ', '_');
        if (isValidIdentifier(clean)) return clean;
        return fallback;
    }

    static JSONObject buildHostedLineReportEnvelope(String processGeneration,
                                                    long publicationRevision,
                                                    LocalVowifiController.HostedLineSnapshot snap,
                                                    String hostLabel) {
        return buildHostedLineReportEnvelope(processGeneration, publicationRevision, snap,
            Collections.emptyList(), hostLabel);
    }

    /**
     * Builds a multi-line {@code hosted_line_report} combining optional local USB VoWiFi
     * ({@code android_local_vowifi}) and optional internal-SIM PhoneLink Companion
     * ({@code phonelink_internal_sim}) lines on one {@code /v1/agent/ws} connection,
     * rejecting cross-transport duplicate ICCIDs fail-closed.
     */
    static JSONObject buildHostedLineReportEnvelope(String processGeneration,
                                                    long publicationRevision,
                                                    LocalVowifiController.HostedLineSnapshot snap,
                                                    List<PhoneLinkCompanionController.HostedSimLine> phoneLinkLines,
                                                    String hostLabel) {
        if (!isValidIdentifier(processGeneration) || publicationRevision <= 0L) return null;
        try {
            JSONArray lines = new JSONArray();
            java.util.HashSet<String> seenCardIds = new java.util.HashSet<>();
            String cleanHost = truncateUtf8(hostLabel, 128);

            if (snap != null && snap.publishable
                    && isValidDecimalIccid(snap.cardId)
                    && isValidIdentifier(snap.runtimeId)
                    && isValidIdentifier(snap.runtimeGeneration)
                    && ("ready".equals(snap.presenceState)
                        || "degraded".equals(snap.presenceState)
                        || "conflict".equals(snap.presenceState))) {
                seenCardIds.add(snap.cardId);
                JSONObject fact = new JSONObject();
                fact.put("line_id", "hosted-" + snap.cardId);
                fact.put("card_id", snap.cardId);
                fact.put("provider_kind", PROVIDER_KIND_ANDROID);
                fact.put("runtime_id", snap.runtimeId);
                fact.put("runtime_generation", snap.runtimeGeneration);
                fact.put("reader_ownership_generation", Math.max(0L, snap.readerOwnershipGeneration));
                fact.put("sim_session_generation", Math.max(0L, snap.simSessionGeneration));
                fact.put("publication_revision", publicationRevision);
                String cleanDisplay = truncateUtf8(snap.displayName, 256);
                if (!cleanDisplay.isEmpty()) fact.put("display_name", cleanDisplay);
                String cleanMsisdn = LocalVowifiController.sanitizeHostedMsisdn(snap.msisdn);
                if (isValidTelephone(cleanMsisdn)) fact.put("msisdn", cleanMsisdn);
                if (!cleanHost.isEmpty()) fact.put("host_label", cleanHost);
                fact.put("presence_state", snap.presenceState);
                fact.put("sms_ready", snap.smsReady);
                if (snap.voiceReady) fact.put("voice_ready", true);
                String cleanBlocking = truncateUtf8(snap.blockingReason, 128);
                if (!cleanBlocking.isEmpty()) fact.put("blocking_reason", cleanBlocking);
                fact.put("ttl_seconds", DEFAULT_TTL_SECONDS);
                lines.put(fact);
            }
            if (phoneLinkLines != null) {
                for (PhoneLinkCompanionController.HostedSimLine pl : phoneLinkLines) {
                    if (pl == null || !isValidDecimalIccid(pl.cardId)
                            || !isValidIdentifier(pl.runtimeId)
                            || !isValidIdentifier(pl.runtimeGeneration)) {
                        continue;
                    }
                    // Fail closed on duplicate ICCID across transports!
                    if (!seenCardIds.add(pl.cardId)) continue;
                    JSONObject fact = new JSONObject();
                    fact.put("line_id", "hosted-" + pl.cardId);
                    fact.put("card_id", pl.cardId);
                    fact.put("provider_kind", PROVIDER_KIND_PHONELINK);
                    fact.put("runtime_id", pl.runtimeId);
                    fact.put("runtime_generation", pl.runtimeGeneration);
                    fact.put("reader_ownership_generation", Math.max(0L, (long) pl.slotIndex + 1L));
                    fact.put("sim_session_generation", Math.max(1L, pl.subGeneration));
                    fact.put("publication_revision", publicationRevision);
                    String cleanDisplay = truncateUtf8(pl.displayName, 256);
                    if (!cleanDisplay.isEmpty()) fact.put("display_name", cleanDisplay);
                    String cleanMsisdn = LocalVowifiController.sanitizeHostedMsisdn(pl.msisdn);
                    if (isValidTelephone(cleanMsisdn)) fact.put("msisdn", cleanMsisdn);
                    if (!cleanHost.isEmpty()) fact.put("host_label", cleanHost);
                    fact.put("presence_state", pl.presenceState);
                    fact.put("sms_ready", pl.smsReady);
                    if (pl.voiceReady) fact.put("voice_ready", true);
                    String cleanBlocking = truncateUtf8(pl.blockingReason, 128);
                    if (!cleanBlocking.isEmpty()) fact.put("blocking_reason", cleanBlocking);
                    fact.put("ttl_seconds", DEFAULT_TTL_SECONDS);
                    lines.put(fact);
                }
            }
            JSONObject report = new JSONObject();
            report.put("schema_version", SCHEMA_VERSION);
            report.put("process_generation", processGeneration);
            report.put("publication_revision", publicationRevision);
            report.put("lines", lines);
            JSONObject env = new JSONObject();
            env.put("kind", "hosted_line_report");
            env.put("hosted_line_report", report);
            return env;
        } catch (JSONException ignored) {
            return null;
        }
    }

    static JSONObject buildWithdrawalEnvelope(String processGeneration, long publicationRevision) {
        return buildHostedLineReportEnvelope(processGeneration, publicationRevision, null, "");
    }

    static HostedLineAckStatus parseHostedLineAck(JSONObject ackObj, String expectedProcessGeneration) {
        if (ackObj == null) return null;
        if (ackObj.optInt("schema_version", 0) != SCHEMA_VERSION) return null;
        String procGen = ackObj.optString("process_generation").trim();
        if (expectedProcessGeneration != null && !expectedProcessGeneration.isEmpty()
                && !expectedProcessGeneration.equals(procGen)) {
            return null;
        }
        long pubRev = ackObj.optLong("publication_revision", 0L);
        if (pubRev <= 0L) return null;
        boolean accepted = ackObj.optBoolean("accepted", false);
        int ttlSeconds = ackObj.optInt("ttl_seconds", DEFAULT_TTL_SECONDS);
        String code = ackObj.optString("code").trim();
        JSONArray arr = ackObj.optJSONArray("lines");
        List<HostedLineAckItemStatus> items = new ArrayList<>();
        if (arr != null) {
            for (int i = 0; i < arr.length(); i++) {
                JSONObject row = arr.optJSONObject(i);
                if (row == null) continue;
                items.add(new HostedLineAckItemStatus(
                    row.optString("line_id").trim(),
                    row.optString("card_id").trim(),
                    row.optString("runtime_id").trim(),
                    row.optBoolean("accepted", false),
                    row.optString("presence_state").trim(),
                    row.optString("code").trim(),
                    row.optInt("ttl_seconds", ttlSeconds)
                ));
            }
        }
        return new HostedLineAckStatus(procGen, pubRev, accepted, ttlSeconds, code, items);
    }

    static JSONObject buildRemoteError(String kind, String code, boolean retryable) {
        String safeKind;
        switch (kind == null ? "" : kind) {
            case "not_ready":
            case "conflict":
            case "rejected":
            case "transport":
            case "failed":
                safeKind = kind;
                break;
            default:
                safeKind = "failed";
                break;
        }
        JSONObject err = new JSONObject();
        try {
            err.put("kind", safeKind);
            err.put("code", sanitizeCode(code, "hosted_telephony_failed"));
            err.put("retryable", retryable);
        } catch (JSONException ignored) {
        }
        return err;
    }

    static JSONObject buildSmsResult(String operationId, String messageId,
                                     LocalVowifiController.HostedSmsExecution exec) {
        if (exec == null) return null;
        try {
            JSONObject r = new JSONObject();
            r.put("operation_id", operationId);
            if (messageId != null && !messageId.isEmpty() && isValidIdentifier(messageId)) {
                r.put("message_id", messageId);
            }
            int partsSubmitted = Math.max(0, exec.partsSubmitted);
            int partsTotal = Math.max(exec.partsTotal, partsSubmitted);
            r.put("parts_submitted", partsSubmitted);
            r.put("parts_total", partsTotal);
            if (exec.partialFailure) r.put("partial_failure", true);
            if (exec.possiblyDispatched) r.put("possibly_dispatched", true);
            if (!exec.deliveryState.isEmpty()) r.put("delivery_state", exec.deliveryState);
            if (!exec.errorCode.isEmpty()) r.put("error_code", truncateUtf8(exec.errorCode, 128));
            if (!exec.reason.isEmpty()) r.put("reason", truncateUtf8(exec.reason, 256));
            if (partsTotal > 0) {
                JSONArray parts = new JSONArray();
                for (int idx = 0; idx < partsTotal; idx++) {
                    boolean partSub = idx < partsSubmitted;
                    JSONObject p = new JSONObject();
                    p.put("part_index", idx);
                    p.put("submitted", partSub);
                    if (partSub) {
                        p.put("delivery_state", exec.deliveryState.isEmpty() ? "submitted" : exec.deliveryState);
                        p.put("possibly_dispatched", true);
                    } else {
                        boolean partUncertain = exec.possiblyDispatched && (idx == partsSubmitted);
                        p.put("delivery_state", partUncertain ? "delivery_unknown" : "failed");
                        if (partUncertain) p.put("possibly_dispatched", true);
                        if (!exec.errorCode.isEmpty()) p.put("error_code", truncateUtf8(exec.errorCode, 128));
                    }
                    parts.put(p);
                }
                r.put("parts", parts);
            }
            return r;
        } catch (JSONException ignored) {
            return null;
        }
    }

    /**
     * Builds a {@code telephony_response} payload echoing exact {@code request_id},
     * {@code operation_id}, {@code action}, {@code line_id}, {@code card_id}, and {@code fence}
     * from {@code req} so Core's {@code TelephonyResponse.ValidateFor} always succeeds.
     */
    static JSONObject buildTelephonyResponse(String requestId, JSONObject req,
                                             boolean accepted, JSONObject smsResult,
                                             String presenceState, Boolean smsReady,
                                             String blockingReason, JSONObject failure) {
        return buildVoiceTelephonyResponse(requestId, req, accepted, "", "", smsResult,
            null, null, "", presenceState, smsReady, null, blockingReason, 0L, 0L, failure);
    }

    static boolean isValidHostedAudioFormat(JSONObject fmt) {
        if (fmt == null || fmt.length() == 0) return true; // optional on wire; defaults to 8k mono 20ms
        return fmt.optInt("sample_rate_hz", 0) == 8000
            && fmt.optInt("channels", 0) == 1
            && "pcm_s16le".equals(fmt.optString("encoding").trim())
            && fmt.optInt("frame_duration_ms", 0) == 20;
    }

    static JSONObject buildDialResult(String operationId, String callId, String mediaSessionId,
                                      LocalVowifiController.HostedVoiceExecution exec) {
        if (exec == null || !isValidIdentifier(operationId)) return null;
        try {
            String code = sanitizeDialOutcomeCode(exec.outcome, exec.accepted);
            JSONObject r = new JSONObject();
            r.put("operation_id", operationId);
            String cid = (exec.callId != null && !exec.callId.isEmpty()) ? exec.callId : callId;
            if (isValidIdentifier(cid)) r.put("call_id", cid);
            if (isValidIdentifier(mediaSessionId)) r.put("media_session_id", mediaSessionId);
            r.put("code", code);
            if (exec.sipCode > 0 && exec.sipCode <= 699) r.put("sip_code", exec.sipCode);
            String reason = truncateUtf8(exec.reason, 256);
            if (!reason.isEmpty()) r.put("reason", reason);
            if (exec.endingUnknown) r.put("ending_unknown", true);
            if ("admitted".equals(code)) {
                r.put("capabilities", Json.obj("downlink_ready", true, "uplink_ready", true));
            }
            return r;
        } catch (JSONException ignored) {
            return null;
        }
    }

    static JSONObject buildAnswerResult(String operationId, String callId, String mediaSessionId,
                                        LocalVowifiController.HostedVoiceExecution exec) {
        if (exec == null || !isValidIdentifier(operationId)) return null;
        try {
            String code = sanitizeAnswerOutcomeCode(exec.outcome, exec.accepted);
            JSONObject r = new JSONObject();
            r.put("operation_id", operationId);
            String cid = (exec.callId != null && !exec.callId.isEmpty()) ? exec.callId : callId;
            if (isValidIdentifier(cid)) r.put("call_id", cid);
            if (isValidIdentifier(mediaSessionId)) r.put("media_session_id", mediaSessionId);
            r.put("code", code);
            String reason = truncateUtf8(exec.reason, 256);
            if (!reason.isEmpty()) r.put("reason", reason);
            if (exec.endingUnknown) r.put("ending_unknown", true);
            if ("accepted".equals(code)) {
                r.put("capabilities", Json.obj("downlink_ready", true, "uplink_ready", true));
            }
            return r;
        } catch (JSONException ignored) {
            return null;
        }
    }

    private static String sanitizeDialOutcomeCode(String raw, boolean accepted) {
        String c = raw == null ? "" : raw.trim();
        switch (c) {
            case "admitted":
            case "dispatched_uncertain":
            case "rejected":
            case "host_offline":
            case "generation_mismatch":
            case "conflict":
                return c;
            default:
                return accepted ? "admitted" : "rejected";
        }
    }

    private static String sanitizeAnswerOutcomeCode(String raw, boolean accepted) {
        String c = raw == null ? "" : raw.trim();
        switch (c) {
            case "accepted":
            case "pre_answer_failed":
            case "ended_after_attach_failure":
            case "ending_unknown":
            case "answered_elsewhere":
                return c;
            default:
                return accepted ? "accepted" : "pre_answer_failed";
        }
    }

    static JSONObject buildVoiceTelephonyResponse(String requestId, JSONObject req,
                                                  boolean accepted,
                                                  String callId, String mediaSessionId,
                                                  JSONObject smsResult,
                                                  JSONObject dialResult, JSONObject answerResult,
                                                  String callPhase,
                                                  String presenceState, Boolean smsReady, Boolean voiceReady,
                                                  String blockingReason,
                                                  long renewalSeq, long leaseExpiresAtMs,
                                                  JSONObject failure) {
        if (req == null || !isValidIdentifier(requestId)) return null;
        try {
            JSONObject resp = new JSONObject();
            resp.put("schema_version", SCHEMA_VERSION);
            resp.put("request_id", requestId);
            resp.put("operation_id", req.optString("operation_id"));
            resp.put("action", req.optString("action"));
            resp.put("line_id", req.optString("line_id"));
            resp.put("card_id", req.optString("card_id"));
            JSONObject fence = req.optJSONObject("fence");
            resp.put("fence", fence != null ? new JSONObject(fence.toString()) : new JSONObject());
            resp.put("accepted", failure == null && accepted);
            String resolvedCallId = (callId != null && !callId.isEmpty()) ? callId : req.optString("call_id").trim();
            if (isValidIdentifier(resolvedCallId)) resp.put("call_id", resolvedCallId);
            String resolvedMediaId = (mediaSessionId != null && !mediaSessionId.isEmpty())
                ? mediaSessionId : req.optString("media_session_id").trim();
            if (isValidIdentifier(resolvedMediaId)) resp.put("media_session_id", resolvedMediaId);
            if (smsResult != null) resp.put("sms_result", smsResult);
            if (dialResult != null) resp.put("dial_result", dialResult);
            if (answerResult != null) resp.put("answer_result", answerResult);
            if (callPhase != null && !callPhase.isEmpty()) resp.put("call_phase", callPhase);
            if (presenceState != null && !presenceState.isEmpty()) {
                resp.put("presence_state", presenceState);
            }
            if (smsReady != null && smsReady) {
                resp.put("sms_ready", true);
            }
            if (voiceReady != null && voiceReady) {
                resp.put("voice_ready", true);
            }
            String cleanBlock = truncateUtf8(blockingReason, 128);
            if (!cleanBlock.isEmpty()) resp.put("blocking_reason", cleanBlock);
            if (renewalSeq > 0L) resp.put("renewal_seq", renewalSeq);
            if (leaseExpiresAtMs > 0L) resp.put("lease_expires_at", Instant.ofEpochMilli(leaseExpiresAtMs).toString());
            if (failure != null) resp.put("failure", failure);
            return resp;
        } catch (JSONException ignored) {
            return null;
        }
    }

    static JSONObject buildVoiceTelephonyEventEnvelope(String originEventId,
                                                       String kind,
                                                       String agentId,
                                                       String processGeneration,
                                                       LocalVowifiController.HostedLineSnapshot snap,
                                                       long publicationRevision,
                                                       String callId,
                                                       String incomingEventId,
                                                       String caller,
                                                       String callee,
                                                       String callState,
                                                       String diagnosticCode,
                                                       boolean reconciled,
                                                       long observedAtMs) {
        if (!isValidIdentifier(originEventId) || !isValidIdentifier(agentId)
                || !isValidIdentifier(processGeneration) || snap == null) {
            return null;
        }
        String cardId = LocalVowifiController.canonicalDecimalIccid(snap.cardId);
        if (cardId.isEmpty() || !isValidIdentifier(snap.runtimeId) || !isValidIdentifier(snap.runtimeGeneration)) {
            return null;
        }
        boolean isIncoming = KIND_INCOMING_CALL.equals(kind);
        boolean isStateChanged = KIND_CALL_STATE_CHANGED.equals(kind);
        if (!isIncoming && !isStateChanged) return null;
        if (isIncoming && (!isValidIdentifier(incomingEventId) || !isValidIdentifier(callId))) return null;
        if (isStateChanged && !isValidIdentifier(callId) && !isValidIdentifier(incomingEventId)) return null;
        try {
            JSONObject fence = new JSONObject();
            fence.put("agent_id", agentId);
            fence.put("process_generation", processGeneration);
            fence.put("runtime_id", snap.runtimeId);
            fence.put("runtime_generation", snap.runtimeGeneration);
            fence.put("reader_ownership_generation", Math.max(0L, snap.readerOwnershipGeneration));
            fence.put("sim_session_generation", Math.max(0L, snap.simSessionGeneration));
            fence.put("card_id", cardId);
            fence.put("publication_revision", Math.max(1L, publicationRevision));

            long obsMs = observedAtMs > 0L ? observedAtMs : System.currentTimeMillis();
            JSONObject ev = new JSONObject();
            ev.put("schema_version", SCHEMA_VERSION);
            ev.put("origin_event_id", originEventId);
            ev.put("origin_producer_id", agentId);
            ev.put("kind", kind);
            ev.put("line_id", "hosted-" + cardId);
            ev.put("card_id", cardId);
            ev.put("provider_kind", PROVIDER_KIND_ANDROID);
            ev.put("fence", fence);
            ev.put("observed_at", Instant.ofEpochMilli(obsMs).toString());

            if (isValidIdentifier(callId)) ev.put("call_id", callId);
            if (isValidIdentifier(incomingEventId)) ev.put("incoming_event_id", incomingEventId);
            String cleanCaller = truncateUtf8(caller, 512);
            if (!cleanCaller.isEmpty()) ev.put("caller", cleanCaller);
            String cleanCallee = truncateUtf8(callee, 512);
            if (!cleanCallee.isEmpty()) ev.put("callee", cleanCallee);
            if (isIncoming) {
                ev.put("call_state", "ringing_in");
            } else {
                String cleanState = (callState == null || callState.trim().isEmpty()) ? "ended" : callState.trim();
                ev.put("call_state", cleanState);
            }
            String cleanDiag = truncateUtf8(diagnosticCode, 128);
            if (!cleanDiag.isEmpty()) ev.put("diagnostic_code", cleanDiag);
            if (reconciled) ev.put("reconciled", true);

            JSONObject env = new JSONObject();
            env.put("kind", "telephony_event");
            env.put("telephony_event", ev);
            return env;
        } catch (JSONException ignored) {
            return null;
        }
    }

    static String buildPhoneLinkSmsDeliveryOriginEventId(String operationId, String phase, int partIndex) {
        String cleanOp = sanitizeCode(operationId, "");
        String cleanPhase = "sent".equals(phase) ? "sent" : "delivered";
        int safePart = Math.max(0, partIndex);
        String suffix = "-" + cleanPhase + "-" + safePart;
        if (cleanOp.isEmpty()) cleanOp = Json.id();
        String candidate = "pl-dlv-" + cleanOp + suffix;
        if (candidate.length() <= 128 && isValidIdentifier(candidate)) {
            return candidate;
        }
        String hash = Json.sha((cleanOp + suffix).getBytes(StandardCharsets.UTF_8));
        if (hash.length() > 32) hash = hash.substring(0, 32);
        return "pl-dlv-" + hash + suffix;
    }

    static JSONObject buildPhoneLinkSmsDeliveryEventEnvelope(String originEventId,
                                                             String agentId,
                                                             String processGeneration,
                                                             PhoneLinkCompanionController.HostedSimLine line,
                                                             long publicationRevision,
                                                             String operationId,
                                                             String messageId,
                                                             int part,
                                                             String deliveryState,
                                                             String errorCode,
                                                             long observedAtMs) {
        if (!isValidIdentifier(originEventId) || !isValidIdentifier(agentId)
                || !isValidIdentifier(processGeneration) || line == null) {
            return null;
        }
        String cardId = LocalVowifiController.canonicalDecimalIccid(line.cardId);
        if (cardId.isEmpty() || !isValidIdentifier(line.runtimeId) || !isValidIdentifier(line.runtimeGeneration)) {
            return null;
        }
        String cleanDeliv = truncateUtf8(deliveryState, 64);
        if (cleanDeliv.isEmpty()) return null;
        String cleanOpId = operationId == null ? "" : operationId.trim();
        String cleanMsgId = messageId == null ? "" : messageId.trim();
        boolean validOp = isValidIdentifier(cleanOpId);
        boolean validMsg = isValidIdentifier(cleanMsgId);
        String ref = !cleanOpId.isEmpty() ? truncateUtf8(cleanOpId, 128) : truncateUtf8(cleanMsgId, 128);
        if (!validOp && !validMsg && ref.isEmpty()) return null;
        try {
            JSONObject fence = new JSONObject();
            fence.put("agent_id", agentId);
            fence.put("process_generation", processGeneration);
            fence.put("runtime_id", line.runtimeId);
            fence.put("runtime_generation", line.runtimeGeneration);
            fence.put("reader_ownership_generation", Math.max(0L, (long) line.slotIndex + 1L));
            fence.put("sim_session_generation", Math.max(1L, line.subGeneration));
            fence.put("card_id", cardId);
            fence.put("publication_revision", Math.max(1L, publicationRevision));

            long obsMs = observedAtMs > 0L ? observedAtMs : System.currentTimeMillis();
            JSONObject ev = new JSONObject();
            ev.put("schema_version", SCHEMA_VERSION);
            ev.put("origin_event_id", originEventId);
            ev.put("origin_producer_id", agentId);
            ev.put("kind", KIND_SMS_DELIVERY);
            ev.put("line_id", "hosted-" + cardId);
            ev.put("card_id", cardId);
            ev.put("provider_kind", PROVIDER_KIND_PHONELINK);
            ev.put("fence", fence);
            ev.put("observed_at", Instant.ofEpochMilli(obsMs).toString());
            if (validMsg) ev.put("message_id", cleanMsgId);
            if (validOp) ev.put("operation_id", cleanOpId);
            if (part > 0) ev.put("part", part);
            ev.put("delivery_state", cleanDeliv);
            if (!ref.isEmpty()) ev.put("reference", ref);
            String cleanErr = truncateUtf8(errorCode, 128);
            if (!cleanErr.isEmpty()) ev.put("error_code", cleanErr);

            JSONObject env = new JSONObject();
            env.put("kind", "telephony_event");
            env.put("telephony_event", ev);
            return env;
        } catch (JSONException ignored) {
            return null;
        }
    }

    static JSONObject buildPhoneLinkVoiceEventEnvelope(String originEventId,
                                                       String kind,
                                                       String agentId,
                                                       String processGeneration,
                                                       PhoneLinkCompanionController.HostedSimLine line,
                                                       long publicationRevision,
                                                       String callId,
                                                       String incomingEventId,
                                                       String caller,
                                                       String callee,
                                                       String callState,
                                                       String diagnosticCode,
                                                       boolean reconciled,
                                                       long observedAtMs) {
        if (!isValidIdentifier(originEventId) || !isValidIdentifier(agentId)
                || !isValidIdentifier(processGeneration) || line == null) {
            return null;
        }
        String cardId = LocalVowifiController.canonicalDecimalIccid(line.cardId);
        if (cardId.isEmpty() || !isValidIdentifier(line.runtimeId) || !isValidIdentifier(line.runtimeGeneration)) {
            return null;
        }
        boolean isIncoming = KIND_INCOMING_CALL.equals(kind);
        boolean isStateChanged = KIND_CALL_STATE_CHANGED.equals(kind);
        if (!isIncoming && !isStateChanged) return null;
        if (isIncoming && (!isValidIdentifier(incomingEventId) || !isValidIdentifier(callId))) return null;
        if (isStateChanged && !isValidIdentifier(callId) && !isValidIdentifier(incomingEventId)) return null;
        try {
            JSONObject fence = new JSONObject();
            fence.put("agent_id", agentId);
            fence.put("process_generation", processGeneration);
            fence.put("runtime_id", line.runtimeId);
            fence.put("runtime_generation", line.runtimeGeneration);
            fence.put("reader_ownership_generation", Math.max(0L, (long) line.slotIndex + 1L));
            fence.put("sim_session_generation", Math.max(1L, line.subGeneration));
            fence.put("card_id", cardId);
            fence.put("publication_revision", Math.max(1L, publicationRevision));

            long obsMs = observedAtMs > 0L ? observedAtMs : System.currentTimeMillis();
            JSONObject ev = new JSONObject();
            ev.put("schema_version", SCHEMA_VERSION);
            ev.put("origin_event_id", originEventId);
            ev.put("origin_producer_id", agentId);
            ev.put("kind", kind);
            ev.put("line_id", "hosted-" + cardId);
            ev.put("card_id", cardId);
            ev.put("provider_kind", PROVIDER_KIND_PHONELINK);
            ev.put("fence", fence);
            ev.put("observed_at", Instant.ofEpochMilli(obsMs).toString());

            if (isValidIdentifier(callId)) ev.put("call_id", callId);
            if (isValidIdentifier(incomingEventId)) ev.put("incoming_event_id", incomingEventId);
            String cleanCaller = truncateUtf8(caller, 512);
            if (!cleanCaller.isEmpty()) ev.put("caller", cleanCaller);
            String cleanCallee = truncateUtf8(callee, 512);
            if (!cleanCallee.isEmpty()) ev.put("callee", cleanCallee);
            if (isIncoming) {
                ev.put("call_state", "ringing_in");
            } else {
                String cleanState = (callState == null || callState.trim().isEmpty()) ? "ended" : callState.trim();
                ev.put("call_state", cleanState);
            }
            String cleanDiag = truncateUtf8(diagnosticCode, 128);
            if (!cleanDiag.isEmpty()) ev.put("diagnostic_code", cleanDiag);
            if (reconciled) ev.put("reconciled", true);

            JSONObject env = new JSONObject();
            env.put("kind", "telephony_event");
            env.put("telephony_event", ev);
            return env;
        } catch (JSONException ignored) {
            return null;
        }
    }

    /**
     * Verifies that {@code req} and its {@code fence} exactly match the connected Agent identity,
     * process generation, published revision, and live {@link LocalVowifiController.HostedLineSnapshot}.
     *
     * @return empty string on exact match; otherwise machine failure code ({@code generation_mismatch}
     *         or {@code host_offline}).
     */
    static String verifyFenceMatchesLive(JSONObject req, String expectedAgentId,
                                         String expectedProcessGen, long currentPublicationRevision,
                                         LocalVowifiController.HostedLineSnapshot liveSnap) {
        if (req == null) return "generation_mismatch";
        JSONObject fence = req.optJSONObject("fence");
        if (fence == null) return "generation_mismatch";
        String reqCard = req.optString("card_id").trim();
        String reqLine = req.optString("line_id").trim();
        String fenceCard = fence.optString("card_id").trim();
        if (!isValidDecimalIccid(reqCard) || !reqCard.equals(fenceCard)
                || !("hosted-" + reqCard).equals(reqLine)) {
            return "generation_mismatch";
        }
        if (expectedAgentId == null || !expectedAgentId.equals(fence.optString("agent_id").trim())) {
            return "generation_mismatch";
        }
        if (expectedProcessGen == null || !expectedProcessGen.equals(fence.optString("process_generation").trim())) {
            return "generation_mismatch";
        }
        long reqPubRev = fence.optLong("publication_revision", 0L);
        if (reqPubRev <= 0L || (currentPublicationRevision > 0L && reqPubRev != currentPublicationRevision)) {
            return "generation_mismatch";
        }
        if (liveSnap == null || !liveSnap.publishable) {
            return "generation_mismatch";
        }
        if (!liveSnap.cardId.equals(reqCard)
                || !liveSnap.runtimeId.equals(fence.optString("runtime_id").trim())
                || !liveSnap.runtimeGeneration.equals(fence.optString("runtime_generation").trim())
                || liveSnap.readerOwnershipGeneration != fence.optLong("reader_ownership_generation", -1L)
                || liveSnap.simSessionGeneration != fence.optLong("sim_session_generation", -1L)) {
            return "generation_mismatch";
        }
        return "";
    }

    static String verifyFenceMatchesPhoneLink(JSONObject req, String expectedAgentId,
                                              String expectedProcessGen, long currentPublicationRevision,
                                              PhoneLinkCompanionController.HostedSimLine line) {
        if (req == null || line == null) return "generation_mismatch";
        JSONObject fence = req.optJSONObject("fence");
        if (fence == null) return "generation_mismatch";
        String reqCard = req.optString("card_id").trim();
        String reqLine = req.optString("line_id").trim();
        String fenceCard = fence.optString("card_id").trim();
        if (!isValidDecimalIccid(reqCard) || !reqCard.equals(fenceCard)
                || !("hosted-" + reqCard).equals(reqLine)) {
            return "generation_mismatch";
        }
        if (expectedAgentId == null || !expectedAgentId.equals(fence.optString("agent_id").trim())) {
            return "generation_mismatch";
        }
        if (expectedProcessGen == null || !expectedProcessGen.equals(fence.optString("process_generation").trim())) {
            return "generation_mismatch";
        }
        long reqPubRev = fence.optLong("publication_revision", 0L);
        if (reqPubRev <= 0L || (currentPublicationRevision > 0L && reqPubRev != currentPublicationRevision)) {
            return "generation_mismatch";
        }
        if (!line.cardId.equals(reqCard)
                || !line.runtimeId.equals(fence.optString("runtime_id").trim())
                || !line.runtimeGeneration.equals(fence.optString("runtime_generation").trim())
                || line.subGeneration != fence.optLong("sim_session_generation", -1L)) {
            return "generation_mismatch";
        }
        return "";
    }

    static JSONObject buildPhoneLinkSmsResult(String operationId, String messageId, JSONObject companionResp) {
        if (companionResp == null || !isValidIdentifier(operationId)) return null;
        try {
            JSONObject r = new JSONObject();
            r.put("operation_id", operationId);
            if (messageId != null && !messageId.isEmpty() && isValidIdentifier(messageId)) {
                r.put("message_id", messageId);
            }
            int partsSubmitted = Math.max(0, companionResp.optInt("parts_submitted", 0));
            int partsTotal = Math.max(companionResp.optInt("parts_total", partsSubmitted), partsSubmitted);
            r.put("parts_submitted", partsSubmitted);
            r.put("parts_total", partsTotal);
            if (companionResp.optBoolean("partial_failure", false)) r.put("partial_failure", true);
            if (companionResp.optBoolean("possibly_dispatched", false)) r.put("possibly_dispatched", true);
            String ds = companionResp.optString("delivery_state").trim();
            if (!ds.isEmpty()) r.put("delivery_state", ds);
            String ec = truncateUtf8(companionResp.optString("error_code"), 128);
            if (!ec.isEmpty()) r.put("error_code", ec);
            String reason = truncateUtf8(companionResp.optString("reason"), 256);
            if (!reason.isEmpty()) r.put("reason", reason);
            return r;
        } catch (JSONException ignored) {
            return null;
        }
    }

    /**
     * Builds a {@code telephony_event} envelope for a durable outbox entry. Returns {@code null}
     * if the entry lacks a valid canonical decimal ICCID or required kind-specific fields so an
     * invalid frame is never sent over {@code /v1/agent/ws}.
     */
    static JSONObject buildTelephonyEventEnvelope(LocalInboundSmsOutboxStore.OutboxEntry entry,
                                                  String agentId, String processGeneration,
                                                  LocalVowifiController.HostedLineSnapshot liveSnap,
                                                  long currentPublicationRevision) {
        if (entry == null || !isValidIdentifier(entry.originEventId)
                || !isValidIdentifier(agentId) || !isValidIdentifier(processGeneration)) {
            return null;
        }
        String cardId = LocalVowifiController.canonicalDecimalIccid(entry.cardId);
        if (cardId.isEmpty()) return null;

        boolean liveMatch = liveSnap != null && liveSnap.publishable && cardId.equals(liveSnap.cardId);
        String rtId = liveMatch ? liveSnap.runtimeId
            : (isValidIdentifier(entry.runtimeId) ? entry.runtimeId : "android-outbox");
        String rtGen = liveMatch ? liveSnap.runtimeGeneration
            : (isValidIdentifier(entry.runtimeGeneration) ? entry.runtimeGeneration : "backlog");
        long owGen = liveMatch ? liveSnap.readerOwnershipGeneration : Math.max(0L, entry.readerOwnershipGeneration);
        long insGen = liveMatch ? liveSnap.simSessionGeneration : Math.max(0L, entry.simSessionGeneration);
        long pubRev = Math.max(1L, currentPublicationRevision);

        try {
            JSONObject fence = new JSONObject();
            fence.put("agent_id", agentId);
            fence.put("process_generation", processGeneration);
            fence.put("runtime_id", rtId);
            fence.put("runtime_generation", rtGen);
            fence.put("reader_ownership_generation", owGen);
            fence.put("sim_session_generation", insGen);
            fence.put("card_id", cardId);
            fence.put("publication_revision", pubRev);

            long obsMs = entry.observedAtMs > 0L ? entry.observedAtMs : System.currentTimeMillis();
            JSONObject ev = new JSONObject();
            ev.put("schema_version", SCHEMA_VERSION);
            ev.put("origin_event_id", entry.originEventId);
            ev.put("origin_producer_id", agentId);
            ev.put("kind", entry.kind);
            ev.put("line_id", "hosted-" + cardId);
            ev.put("card_id", cardId);
            boolean isPhoneLink = (entry.readerKey != null && entry.readerKey.startsWith("phonelink:"))
                || (rtId != null && rtId.startsWith("android-pl-"));
            ev.put("provider_kind", isPhoneLink ? PROVIDER_KIND_PHONELINK : PROVIDER_KIND_ANDROID);
            ev.put("fence", fence);
            ev.put("observed_at", Instant.ofEpochMilli(obsMs).toString());

            if (isValidIdentifier(entry.messageId)) {
                ev.put("message_id", entry.messageId);
            }
            if (isValidIdentifier(entry.operationId)) {
                ev.put("operation_id", entry.operationId);
            }

            if (LocalInboundSmsOutboxStore.KIND_SMS_RECEIVED.equals(entry.kind)) {
                String sender = truncateUtf8(entry.sender, 512);
                if (sender.isEmpty()) sender = "unknown";
                ev.put("sender", sender);
                String body = truncateUtf8(entry.body, 16 * 1024);
                if (body.isEmpty() && !ev.has("message_id")) {
                    body = "(empty)";
                }
                if (!body.isEmpty()) ev.put("body", body);
            } else if (LocalInboundSmsOutboxStore.KIND_SMS_DELIVERY.equals(entry.kind)) {
                String deliv = truncateUtf8(entry.deliveryState, 64);
                if (deliv.isEmpty()) return null;
                ev.put("delivery_state", deliv);
                if (entry.part > 0) ev.put("part", entry.part);
                String ref = truncateUtf8(entry.reference, 128);
                if (ref.isEmpty()) {
                    ref = !entry.operationId.isEmpty() ? truncateUtf8(entry.operationId, 128)
                        : truncateUtf8(entry.messageId, 128);
                }
                if (!ref.isEmpty()) ev.put("reference", ref);
                String err = truncateUtf8(entry.errorCode, 128);
                if (!err.isEmpty()) ev.put("error_code", err);
                if (!ev.has("message_id") && !ev.has("operation_id") && ref.isEmpty()) {
                    return null;
                }
            } else {
                return null;
            }

            JSONObject env = new JSONObject();
            env.put("kind", "telephony_event");
            env.put("telephony_event", ev);
            return env;
        } catch (JSONException ignored) {
            return null;
        }
    }

    /**
     * Builds a strictly validated, size-checked (<= 64 KiB serialized wire, <= 32 KiB / 256-line
     * SDP, <= 1 KiB candidate) {@code media_signal} envelope for {@code webrtc-media-v1} matching
     * {@code go-runtime/agentlink/media_signal.go} verbatim.
     */
    static JSONObject buildMediaSignalEnvelope(String signalId,
                                               String callId,
                                               String operationId,
                                               String cardId,
                                               JSONObject fence,
                                               String mediaSessionId,
                                               long mediaEpoch,
                                               long iceRestartEpoch,
                                               String endpointRole,
                                               String kind,
                                               String sdp,
                                               String candidate,
                                               String sdpMid,
                                               int sdpMLineIndex,
                                               String usernameFragment,
                                               String transportTier,
                                               String mediaPrivacyPolicy,
                                               boolean peerEncryptionRequired,
                                               boolean preflightReady,
                                               String selectedLocalType,
                                               String selectedRemoteType,
                                               String reason) {
        return buildMediaSignalEnvelope(signalId, callId, operationId, cardId, fence,
            mediaSessionId, mediaEpoch, iceRestartEpoch, endpointRole, kind,
            sdp, candidate, sdpMid, sdpMLineIndex, usernameFragment,
            transportTier, mediaPrivacyPolicy, peerEncryptionRequired,
            "", preflightReady, selectedLocalType, selectedRemoteType, reason);
    }

    static JSONObject buildMediaSignalEnvelope(String signalId,
                                               String callId,
                                               String operationId,
                                               String cardId,
                                               JSONObject fence,
                                               String mediaSessionId,
                                               long mediaEpoch,
                                               long iceRestartEpoch,
                                               String endpointRole,
                                               String kind,
                                               String sdp,
                                               String candidate,
                                               String sdpMid,
                                               int sdpMLineIndex,
                                               String usernameFragment,
                                               String transportTier,
                                               String mediaPrivacyPolicy,
                                               boolean peerEncryptionRequired,
                                               String preflightChallenge,
                                               boolean preflightReady,
                                               String selectedLocalType,
                                               String selectedRemoteType,
                                               String reason) {
        if (!isValidIdentifier(signalId) || !isValidIdentifier(callId)
                || !isValidIdentifier(operationId) || !isValidIdentifier(mediaSessionId)
                || mediaEpoch <= 0L || fence == null || !isValidDecimalIccid(cardId)) {
            return null;
        }
        String role = ("caller".equals(endpointRole) || "host".equals(endpointRole)) ? endpointRole : "host";
        if (kind == null || kind.isEmpty()) return null;
        if (sdp != null && !sdp.isEmpty()) {
            if (sdp.getBytes(StandardCharsets.UTF_8).length > MAX_MEDIA_SIGNAL_SDP_BYTES) return null;
            int lines = sdp.replace("\r\n", "\n").split("\n", -1).length;
            if (lines > MAX_MEDIA_SIGNAL_SDP_LINES) return null;
        }
        if (candidate != null && !candidate.isEmpty()) {
            if (candidate.getBytes(StandardCharsets.UTF_8).length > MAX_MEDIA_SIGNAL_CANDIDATE_BYTES
                    || candidate.indexOf('\r') >= 0 || candidate.indexOf('\n') >= 0) {
                return null;
            }
        }
        try {
            JSONObject sig = new JSONObject();
            sig.put("schema_version", SCHEMA_VERSION);
            sig.put("signal_id", signalId);
            sig.put("call_id", callId);
            sig.put("operation_id", operationId);
            sig.put("line_id", "hosted-" + cardId);
            sig.put("card_id", cardId);
            sig.put("fence", new JSONObject(fence.toString()));
            sig.put("media_session_id", mediaSessionId);
            sig.put("media_epoch", mediaEpoch);
            sig.put("ice_restart_epoch", Math.max(0L, iceRestartEpoch));
            sig.put("endpoint_role", role);
            sig.put("kind", kind);
            if (sdp != null && !sdp.isEmpty()) sig.put("sdp", sdp);
            if (candidate != null && !candidate.isEmpty()) {
                sig.put("candidate", candidate);
                if (sdpMid != null && !sdpMid.isEmpty() && sdpMid.length() <= 64) {
                    sig.put("sdp_mid", sdpMid);
                }
                if (sdpMLineIndex > 0) sig.put("sdp_mline_index", sdpMLineIndex);
            }
            if (isValidIdentifier(usernameFragment)) {
                sig.put("username_fragment", usernameFragment);
            }
            if (transportTier != null && !transportTier.isEmpty()) {
                sig.put("transport_tier", transportTier);
            }
            if (mediaPrivacyPolicy != null && !mediaPrivacyPolicy.isEmpty()) {
                sig.put("media_privacy_policy", mediaPrivacyPolicy);
            }
            if (peerEncryptionRequired) {
                sig.put("peer_encryption_required", true);
            }
            if (isValidIdentifier(preflightChallenge)) {
                sig.put("preflight_challenge", preflightChallenge);
            }
            if (preflightReady) {
                sig.put("preflight_ready", true);
            }
            String cleanLocal = truncateUtf8(selectedLocalType, 32);
            if (!cleanLocal.isEmpty()) sig.put("selected_local_type", cleanLocal);
            String cleanRemote = truncateUtf8(selectedRemoteType, 32);
            if (!cleanRemote.isEmpty()) sig.put("selected_remote_type", cleanRemote);
            String cleanReason = truncateUtf8(reason, 128);
            if (!cleanReason.isEmpty()) sig.put("reason", cleanReason);
            sig.put("sent_at", Instant.now().toString());

            JSONObject env = new JSONObject();
            env.put("kind", "media_signal");
            env.put("media_signal", sig);
            if (env.toString().getBytes(StandardCharsets.UTF_8).length > MAX_MEDIA_SIGNAL_WIRE_BYTES) {
                return null;
            }
            return env;
        } catch (JSONException ignored) {
            return null;
        }
    }
}
