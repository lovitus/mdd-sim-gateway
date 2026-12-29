package com.lovitus.mddagent.local;

import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.util.Locale;

/**
 * Unified dual-channel ({@code SMS_RECEIVED} PDU + {@code content://sms} cursor reconciliation)
 * inbound SMS deduplicator &amp; strict BCD-F ICCID canonicalizer for {@code phonelink_internal_sim}.
 *
 * <p>Key invariants (Milestone 5A):
 * <ul>
 *   <li>Immune to Android SMS {@code _id} reuse after deletion: builds deterministic
 *       {@code origin_event_id} strictly from {@code (provider_kind, sub_generation, line_id,
 *       reference, normalized_peer, timestamp_bucket_30s, sha256(body))} — NEVER from {@code _id}!</li>
 *   <li>Mirrors {@code go-runtime/telephony/ids.go:NormalizeBCDICCID}: strips a single trailing
 *       {@code 'F'}/{@code 'f'} ONLY when {@code bcdProven == true}, enforcing 10..22 decimal digits
 *       and quarantining non-decimal hex ICCIDs ({@code non_decimal_iccid_unsupported}).</li>
 *   <li>Unattributable inbound rows ({@code unattributable == true} or invalid ICCID /
 *       {@code sub_generation <= 0}) are quarantined rather than guessed onto a default SIM.</li>
 * </ul>
 */
public final class PhoneLinkSmsDeduplicator {
    public static final String PROVIDER_KIND = "phonelink_internal_sim";
    public static final String ERR_NON_DECIMAL_ICCID = "non_decimal_iccid_unsupported";
    public static final String ERR_UNATTRIBUTABLE = "sms_subscription_unattributable";
    public static final long TIMESTAMP_BUCKET_MS = 30_000L;

    public static final class DedupeResult {
        public final boolean quarantined;
        public final String quarantineReason;
        public final String originEventId;
        public final String cardId;
        public final String lineId;
        public final String peer;
        public final String body;
        public final long receivedAtMs;
        public final boolean newlyEnqueued;

        private DedupeResult(boolean quarantined, String quarantineReason, String originEventId,
                             String cardId, String lineId, String peer, String body,
                             long receivedAtMs, boolean newlyEnqueued) {
            this.quarantined = quarantined;
            this.quarantineReason = quarantineReason;
            this.originEventId = originEventId;
            this.cardId = cardId;
            this.lineId = lineId;
            this.peer = peer;
            this.body = body;
            this.receivedAtMs = receivedAtMs;
            this.newlyEnqueued = newlyEnqueued;
        }

        public static DedupeResult quarantined(String reason) {
            return new DedupeResult(true, reason, "", "", "", "", "", 0L, false);
        }

        public static DedupeResult accepted(String originEventId, String cardId, String lineId,
                                            String peer, String body, long receivedAtMs,
                                            boolean newlyEnqueued) {
            return new DedupeResult(false, "", originEventId, cardId, lineId, peer, body, receivedAtMs, newlyEnqueued);
        }
    }

    private PhoneLinkSmsDeduplicator() {}

    /**
     * Exact mirror of {@code go-runtime/telephony/ids.go:NormalizeBCDICCID(raw, bcdProven)}.
     * Returns empty string when invalid/hex (caller must quarantine with {@link #ERR_NON_DECIMAL_ICCID}).
     */
    public static String normalizeBcdIccid(String raw, boolean bcdProven) {
        if (raw == null || raw.isEmpty()) return "";
        String candidate = raw;
        if (bcdProven && (candidate.endsWith("F") || candidate.endsWith("f"))) {
            candidate = candidate.substring(0, candidate.length() - 1);
        }
        if (candidate.length() < 10 || candidate.length() > 22) return "";
        for (int i = 0; i < candidate.length(); i++) {
            char c = candidate.charAt(i);
            if (c < '0' || c > '9') return "";
        }
        return candidate;
    }

    /**
     * Computes deterministic {@code origin_event_id} independent of Android's mutable SQLite {@code _id}.
     */
    public static String computeOriginEventId(long subGeneration, String canonicalIccid,
                                              String reference, String peer,
                                              long timestampMs, String body) {
        String lineId = "hosted-" + canonicalIccid;
        String cleanPeer = normalizePeer(peer);
        String cleanRef = reference == null ? "" : reference.trim();
        long bucket = Math.max(0L, timestampMs) / TIMESTAMP_BUCKET_MS;
        String bodyHash = sha256Hex(body == null ? "" : body);
        String material = PROVIDER_KIND + "|" + subGeneration + "|" + lineId + "|"
            + cleanRef + "|" + cleanPeer + "|" + bucket + "|" + bodyHash;
        return "pl-sms-" + sha256Hex(material).substring(0, 24);
    }

    /**
     * Validates, fingerprints, and durably enqueues an inbound PhoneLink SMS into
     * {@link LocalInboundSmsOutboxStore} (deduping PDU + {@code content://sms} channels).
     */
    public static DedupeResult ingestInboundEvent(JSONObject smsEvent,
                                                  LocalInboundSmsOutboxStore outbox) {
        if (smsEvent == null) return DedupeResult.quarantined(ERR_UNATTRIBUTABLE);
        if (smsEvent.optBoolean("unattributable", false)) {
            return DedupeResult.quarantined(smsEvent.optString("blocking_reason", ERR_UNATTRIBUTABLE));
        }
        String rawCard = smsEvent.optString("card_id").trim();
        String cardId = normalizeBcdIccid(rawCard, false);
        if (cardId.isEmpty()) {
            return DedupeResult.quarantined(ERR_NON_DECIMAL_ICCID);
        }
        long subGen = smsEvent.optLong("sub_generation", 0L);
        if (subGen <= 0L) {
            return DedupeResult.quarantined(ERR_UNATTRIBUTABLE);
        }
        String peer = smsEvent.optString("peer").trim();
        String body = smsEvent.optString("body", "");
        long ts = smsEvent.optLong("timestamp_ms", System.currentTimeMillis());
        String ref = smsEvent.optString("reference").trim();
        int subId = smsEvent.optInt("sub_id", 0);
        String rtId = smsEvent.optString("runtime_id", "android-pl-" + subId);
        String rtGen = smsEvent.optString("runtime_generation", "pl-g" + subGen);
        String lineId = "hosted-" + cardId;
        String cleanPeer = normalizePeer(peer);
        String originId = computeOriginEventId(subGen, cardId, ref, peer, ts, body);

        boolean newlyAdded = true;
        long effectiveTs = ts;
        if (outbox != null) {
            synchronized (outbox) {
                boolean already = false;
                for (LocalInboundSmsOutboxStore.OutboxEntry e : outbox.allEntries()) {
                    if (originId.equals(e.originEventId)) {
                        already = true;
                        effectiveTs = e.observedAtMs;
                        break;
                    }
                    if (LocalInboundSmsOutboxStore.KIND_SMS_RECEIVED.equals(e.kind)
                            && cardId.equals(e.cardId)
                            && subGen == e.simSessionGeneration
                            && body.equals(e.body)
                            && cleanPeer.equals(normalizePeer(e.sender))
                            && Math.abs(ts - e.observedAtMs) <= TIMESTAMP_BUCKET_MS) {
                        originId = e.originEventId;
                        effectiveTs = e.observedAtMs;
                        already = true;
                        break;
                    }
                }
                if (!already) {
                    try {
                        outbox.recordInboundChecked(originId, "", cardId, "phonelink:" + subId,
                            peer, body, ts, rtId, rtGen, 1L, subGen);
                    } catch (Exception ignored) {}
                } else {
                    newlyAdded = false;
                }
            }
        }
        return DedupeResult.accepted(originId, cardId, lineId, peer, body, effectiveTs, newlyAdded);
    }

    private static String normalizePeer(String raw) {
        if (raw == null) return "";
        String t = raw.trim();
        StringBuilder sb = new StringBuilder(t.length());
        for (int i = 0; i < t.length(); i++) {
            char c = t.charAt(i);
            if ((c >= '0' && c <= '9') || (c == '+' && sb.length() == 0)) {
                sb.append(c);
            } else if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
                sb.append(Character.toLowerCase(c));
            }
        }
        return sb.length() > 0 ? sb.toString() : t.toLowerCase(Locale.ROOT);
    }

    private static String sha256Hex(String input) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(input.getBytes(StandardCharsets.UTF_8));
            StringBuilder sb = new StringBuilder(d.length * 2);
            for (byte b : d) sb.append(String.format(Locale.ROOT, "%02x", b & 0xff));
            return sb.toString();
        } catch (Exception e) {
            throw new IllegalStateException(e);
        }
    }
}
