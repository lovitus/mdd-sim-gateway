package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.List;

/**
 * Durable encrypted inbound SMS outbox keyed by stable {@code origin_event_id}, completely
 * independent of {@link LocalHistoryStore}'s display history cap (MAX_SMS = 200).
 *
 * <p>Pending entries are NEVER evicted until Core acknowledges them via {@code telephony_event_ack}.
 * Acknowledged {@code origin_event_id}s remain retained in a bounded ring for origin-aware echo
 * suppression before Android notifications and unread badges are triggered.
 */
public final class LocalInboundSmsOutboxStore {
    public static final String STATE_PENDING = "pending";
    public static final String STATE_ACKED = "acked";
    public static final String KIND_SMS_RECEIVED = "sms_received";
    public static final String KIND_SMS_DELIVERY = "sms_delivery";
    public static final int MAX_ACKED_RETAINED = 512;

    private static final String FILE_BASE = "local-inbound-sms-outbox-v1";
    private static final String KEY_ALIAS = "mdd-agent-v2-inbound-sms-outbox";
    private static final int MAX_BYTES = 1024 * 1024;
    private static final String LABEL = "Local inbound SMS outbox";

    private static final Comparator<OutboxEntry> OBSERVED_ASC =
        (a, b) -> Long.compare(a.observedAtMs, b.observedAtMs);

    public static final class OutboxEntry {
        public final String originEventId;
        public final String kind;
        public final String messageId;
        public final String operationId;
        public final String cardId;
        public final String readerKey;
        public final String sender;
        public final String body;
        public final String deliveryState;
        public final int part;
        public final String reference;
        public final String errorCode;
        public final String runtimeId;
        public final String runtimeGeneration;
        public final long readerOwnershipGeneration;
        public final long simSessionGeneration;
        public final long observedAtMs;
        public final String state;
        public final long ackedAtMs;
        public final int deliveryAttempts;
        public final String lastError;

        public OutboxEntry(String originEventId, String messageId, String cardId, String readerKey,
                           String sender, String body, long observedAtMs, String state,
                           long ackedAtMs, int deliveryAttempts, String lastError) {
            this(originEventId, KIND_SMS_RECEIVED, messageId, "", cardId, readerKey, sender, body,
                "", 0, "", "", "", "", 0L, 0L, observedAtMs, state, ackedAtMs, deliveryAttempts, lastError);
        }

        public OutboxEntry(String originEventId, String kind, String messageId, String operationId,
                           String cardId, String readerKey, String sender, String body,
                           String deliveryState, int part, String reference, String errorCode,
                           String runtimeId, String runtimeGeneration,
                           long readerOwnershipGeneration, long simSessionGeneration,
                           long observedAtMs, String state, long ackedAtMs,
                           int deliveryAttempts, String lastError) {
            this.originEventId = originEventId == null ? "" : originEventId;
            this.kind = KIND_SMS_DELIVERY.equals(kind) ? KIND_SMS_DELIVERY : KIND_SMS_RECEIVED;
            this.messageId = messageId == null ? "" : messageId;
            this.operationId = operationId == null ? "" : operationId;
            this.cardId = cardId == null ? "" : cardId;
            this.readerKey = readerKey == null ? "" : readerKey;
            this.sender = sender == null ? "" : sender;
            this.body = body == null ? "" : body;
            this.deliveryState = deliveryState == null ? "" : deliveryState;
            this.part = Math.max(0, part);
            this.reference = reference == null ? "" : reference;
            this.errorCode = errorCode == null ? "" : errorCode;
            this.runtimeId = runtimeId == null ? "" : runtimeId;
            this.runtimeGeneration = runtimeGeneration == null ? "" : runtimeGeneration;
            this.readerOwnershipGeneration = Math.max(0L, readerOwnershipGeneration);
            this.simSessionGeneration = Math.max(0L, simSessionGeneration);
            this.observedAtMs = observedAtMs;
            this.state = STATE_ACKED.equals(state) ? STATE_ACKED : STATE_PENDING;
            this.ackedAtMs = ackedAtMs;
            this.deliveryAttempts = Math.max(0, deliveryAttempts);
            this.lastError = lastError == null ? "" : lastError;
        }

        public boolean isPending() {
            return STATE_PENDING.equals(state);
        }

        public boolean isAcked() {
            return STATE_ACKED.equals(state);
        }

        OutboxEntry withAcked(long atMs) {
            return new OutboxEntry(originEventId, kind, messageId, operationId, cardId, readerKey,
                sender, body, deliveryState, part, reference, errorCode,
                runtimeId, runtimeGeneration, readerOwnershipGeneration, simSessionGeneration,
                observedAtMs, STATE_ACKED, atMs > 0L ? atMs : System.currentTimeMillis(),
                deliveryAttempts, "");
        }

        OutboxEntry withFlushError(String error) {
            return new OutboxEntry(originEventId, kind, messageId, operationId, cardId, readerKey,
                sender, body, deliveryState, part, reference, errorCode,
                runtimeId, runtimeGeneration, readerOwnershipGeneration, simSessionGeneration,
                observedAtMs, state, ackedAtMs, deliveryAttempts + 1,
                error == null ? "" : error);
        }

        JSONObject toJson() throws JSONException {
            JSONObject o = new JSONObject();
            o.put("origin_event_id", originEventId);
            if (!KIND_SMS_RECEIVED.equals(kind)) o.put("kind", kind);
            o.put("message_id", messageId);
            if (!operationId.isEmpty()) o.put("operation_id", operationId);
            o.put("card_id", cardId);
            o.put("reader_key", readerKey);
            o.put("sender", sender);
            o.put("body", body);
            if (!deliveryState.isEmpty()) o.put("delivery_state", deliveryState);
            if (part > 0) o.put("part", part);
            if (!reference.isEmpty()) o.put("reference", reference);
            if (!errorCode.isEmpty()) o.put("error_code", errorCode);
            if (!runtimeId.isEmpty()) o.put("runtime_id", runtimeId);
            if (!runtimeGeneration.isEmpty()) o.put("runtime_generation", runtimeGeneration);
            if (readerOwnershipGeneration > 0L) o.put("reader_ownership_generation", readerOwnershipGeneration);
            if (simSessionGeneration > 0L) o.put("sim_session_generation", simSessionGeneration);
            o.put("observed_at_ms", observedAtMs);
            o.put("state", state);
            o.put("acked_at_ms", ackedAtMs);
            o.put("delivery_attempts", deliveryAttempts);
            if (!lastError.isEmpty()) o.put("last_error", lastError);
            return o;
        }

        static OutboxEntry fromJson(JSONObject o) {
            if (o == null) return null;
            String id = o.optString("origin_event_id").trim();
            if (id.isEmpty()) return null;
            return new OutboxEntry(
                id,
                o.optString("kind", KIND_SMS_RECEIVED),
                o.optString("message_id"),
                o.optString("operation_id"),
                o.optString("card_id"),
                o.optString("reader_key"),
                o.optString("sender"),
                o.optString("body"),
                o.optString("delivery_state"),
                o.optInt("part", 0),
                o.optString("reference"),
                o.optString("error_code"),
                o.optString("runtime_id"),
                o.optString("runtime_generation"),
                o.optLong("reader_ownership_generation", 0L),
                o.optLong("sim_session_generation", 0L),
                o.optLong("observed_at_ms", 0L),
                o.optString("state", STATE_PENDING),
                o.optLong("acked_at_ms", 0L),
                o.optInt("delivery_attempts", 0),
                o.optString("last_error")
            );
        }
    }

    private final EncryptedJsonStore store;

    public LocalInboundSmsOutboxStore(Context context) {
        this(EncryptedJsonStore.encrypted(
            new File(context.getApplicationContext().getNoBackupFilesDir(), FILE_BASE),
            KEY_ALIAS,
            MAX_BYTES,
            LABEL
        ));
    }

    public LocalInboundSmsOutboxStore(EncryptedJsonStore.Backend backend) {
        this(new EncryptedJsonStore(backend, LABEL));
    }

    private LocalInboundSmsOutboxStore(EncryptedJsonStore store) {
        this.store = store;
        this.store.preload();
    }

    public static LocalInboundSmsOutboxStore inMemory() {
        return new LocalInboundSmsOutboxStore(new EncryptedJsonStore.InMemoryBackend());
    }

    /**
     * Computes a deterministic, process-generation-independent {@code origin_event_id} conforming
     * to MDD's {@code [A-Za-z0-9-_.:]{1,128}} identifier contract.
     */
    public static String computeOriginEventId(String cardId, String messageId,
                                              String sender, String body, long observedAtMs) {
        String cleanCard = cardId == null ? "" : cardId.trim();
        String cleanMsg = messageId == null ? "" : messageId.trim();
        String material;
        if (!cleanMsg.isEmpty()) {
            material = "msg\u0000" + cleanCard + "\u0000" + cleanMsg;
        } else {
            material = "fb\u0000" + cleanCard + "\u0000"
                + (sender == null ? "" : sender.trim()) + "\u0000"
                + (body == null ? "" : body) + "\u0000" + observedAtMs;
        }
        String sha = sha256Hex(material.getBytes(StandardCharsets.UTF_8));
        return "android-sms-" + sha.substring(0, Math.min(32, sha.length()));
    }

    private static String sha256Hex(byte[] input) {
        try {
            byte[] digest = MessageDigest.getInstance("SHA-256").digest(input);
            char[] hex = new char[digest.length * 2];
            final char[] digits = "0123456789abcdef".toCharArray();
            for (int i = 0; i < digest.length; i++) {
                int v = digest[i] & 0xFF;
                hex[i * 2] = digits[v >>> 4];
                hex[i * 2 + 1] = digits[v & 0x0F];
            }
            return new String(hex);
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 unavailable", e);
        }
    }

    public static String computeDeliveryOriginEventId(String cardId, String messageId,
                                                      String operationId, String deliveryState,
                                                      int part) {
        String cleanCard = cardId == null ? "" : cardId.trim();
        String cleanMsg = messageId == null ? "" : messageId.trim();
        String cleanOp = operationId == null ? "" : operationId.trim();
        String cleanState = deliveryState == null ? "" : deliveryState.trim().toLowerCase(java.util.Locale.ROOT);
        String material = "dlv\u0000" + cleanCard + "\u0000" + cleanMsg + "\u0000"
            + cleanOp + "\u0000" + cleanState + "\u0000" + Math.max(0, part);
        String sha = sha256Hex(material.getBytes(StandardCharsets.UTF_8));
        return "android-dlv-" + sha.substring(0, Math.min(32, sha.length()));
    }

    /**
     * Atomically records an inbound SMS as {@code pending} keyed by {@code originEventId}.
     * Duplicate calls with the same {@code originEventId} are idempotent no-ops returning the
     * existing entry. Pending entries are never evicted.
     */
    public OutboxEntry recordInboundChecked(String originEventId, String messageId, String cardId,
                                            String readerKey, String sender, String body,
                                            long observedAtMs) throws IOException {
        return recordInboundChecked(originEventId, messageId, cardId, readerKey, sender, body,
            observedAtMs, "", "", 0L, 0L);
    }

    public OutboxEntry recordInboundChecked(String originEventId, String messageId, String cardId,
                                            String readerKey, String sender, String body,
                                            long observedAtMs, String runtimeId,
                                            String runtimeGeneration, long readerOwnershipGeneration,
                                            long simSessionGeneration) throws IOException {
        String id = originEventId == null ? "" : originEventId.trim();
        if (id.isEmpty()) {
            id = computeOriginEventId(cardId, messageId, sender, body, observedAtMs);
        }
        final OutboxEntry candidate = new OutboxEntry(
            id, KIND_SMS_RECEIVED, messageId, "", cardId, readerKey, sender, body,
            "", 0, "", "", runtimeId, runtimeGeneration,
            readerOwnershipGeneration, simSessionGeneration,
            observedAtMs > 0L ? observedAtMs : System.currentTimeMillis(),
            STATE_PENDING, 0L, 0, ""
        );
        return recordEntryChecked(candidate);
    }

    public OutboxEntry recordDeliveryChecked(String originEventId, String messageId,
                                             String operationId, String cardId, String readerKey,
                                             String deliveryState, int part, String reference,
                                             String errorCode, long observedAtMs,
                                             String runtimeId, String runtimeGeneration,
                                             long readerOwnershipGeneration,
                                             long simSessionGeneration) throws IOException {
        String id = originEventId == null ? "" : originEventId.trim();
        if (id.isEmpty()) {
            id = computeDeliveryOriginEventId(cardId, messageId, operationId, deliveryState, part);
        }
        final OutboxEntry candidate = new OutboxEntry(
            id, KIND_SMS_DELIVERY, messageId, operationId, cardId, readerKey, "", "",
            deliveryState, part, reference, errorCode, runtimeId, runtimeGeneration,
            readerOwnershipGeneration, simSessionGeneration,
            observedAtMs > 0L ? observedAtMs : System.currentTimeMillis(),
            STATE_PENDING, 0L, 0, ""
        );
        return recordEntryChecked(candidate);
    }

    private OutboxEntry recordEntryChecked(OutboxEntry candidate) throws IOException {
        final String finalId = candidate.originEventId;
        final OutboxEntry[] result = new OutboxEntry[]{candidate};
        try {
            store.update(copy -> {
                List<OutboxEntry> list = parseEntries(copy.optJSONArray("entries"));
                for (OutboxEntry existing : list) {
                    if (finalId.equals(existing.originEventId)) {
                        result[0] = existing;
                        return false;
                    }
                }
                list.add(candidate);
                copy.put("entries", toJsonArray(trimAckedOnly(list)));
                return true;
            });
            return result[0];
        } catch (UncheckedIOException ioWrap) {
            throw ioWrap.getCause() != null ? ioWrap.getCause()
                : new IOException("Failed to persist telephony outbox entry", ioWrap);
        }
    }

    /** Returns all pending entries ordered oldest-first ready for Phase 1B {@code telephony_event} flush. */
    public List<OutboxEntry> pendingEntries() {
        List<OutboxEntry> all = parseEntries(store.snapshot().optJSONArray("entries"));
        List<OutboxEntry> pending = new ArrayList<>();
        for (OutboxEntry e : all) {
            if (e.isPending()) pending.add(e);
        }
        pending.sort(OBSERVED_ASC);
        return pending;
    }

    public List<OutboxEntry> allEntries() {
        List<OutboxEntry> all = parseEntries(store.snapshot().optJSONArray("entries"));
        all.sort(OBSERVED_ASC);
        return all;
    }

    public int pendingCount() {
        int count = 0;
        for (OutboxEntry e : parseEntries(store.snapshot().optJSONArray("entries"))) {
            if (e.isPending()) count++;
        }
        return count;
    }

    /**
     * Marks a pending entry acknowledged after Core {@code telephony_event_ack}, while retaining
     * its {@code origin_event_id} in the bounded acked set for echo suppression.
     */
    public boolean markAckedChecked(String originEventId, long ackedAtMs) throws IOException {
        String id = originEventId == null ? "" : originEventId.trim();
        if (id.isEmpty()) return false;
        final boolean[] changed = new boolean[1];
        try {
            store.update(copy -> {
                List<OutboxEntry> list = parseEntries(copy.optJSONArray("entries"));
                for (int i = 0; i < list.size(); i++) {
                    OutboxEntry cur = list.get(i);
                    if (id.equals(cur.originEventId)) {
                        if (cur.isAcked()) return false;
                        list.set(i, cur.withAcked(ackedAtMs));
                        changed[0] = true;
                        break;
                    }
                }
                if (!changed[0]) return false;
                copy.put("entries", toJsonArray(trimAckedOnly(list)));
                return true;
            });
            return changed[0];
        } catch (UncheckedIOException ioWrap) {
            throw ioWrap.getCause() != null ? ioWrap.getCause()
                : new IOException("Failed to mark inbound SMS outbox entry acked", ioWrap);
        }
    }

    public void recordFlushError(String originEventId, String error) {
        String id = originEventId == null ? "" : originEventId.trim();
        if (id.isEmpty()) return;
        try {
            store.update(copy -> {
                List<OutboxEntry> list = parseEntries(copy.optJSONArray("entries"));
                for (int i = 0; i < list.size(); i++) {
                    OutboxEntry cur = list.get(i);
                    if (id.equals(cur.originEventId)) {
                        if (cur.isAcked()) return false;
                        list.set(i, cur.withFlushError(error));
                        copy.put("entries", toJsonArray(list));
                        return true;
                    }
                }
                return false;
            });
        } catch (RuntimeException ignored) {
        }
    }

    public boolean hasOriginEventId(String originEventId) {
        String id = originEventId == null ? "" : originEventId.trim();
        if (id.isEmpty()) return false;
        for (OutboxEntry e : parseEntries(store.snapshot().optJSONArray("entries"))) {
            if (id.equals(e.originEventId)) return true;
        }
        return false;
    }

    /**
     * Checks whether a remote Core message is an echo of an inbound SMS originally received by
     * this device. Matches strictly on {@code origin_event_id} or exact {@code (card_id, message_id)}
     * (when {@code origin_event_id} is absent), never by sender/body heuristics.
     */
    public boolean matchesLocalOrigin(String originEventId, String messageId, String cardId) {
        String cleanOrigin = originEventId == null ? "" : originEventId.trim();
        String cleanMsg = messageId == null ? "" : messageId.trim();
        String cleanCard = cardId == null ? "" : cardId.trim();
        if (cleanOrigin.isEmpty() && cleanMsg.isEmpty()) return false;
        for (OutboxEntry e : parseEntries(store.snapshot().optJSONArray("entries"))) {
            if (!KIND_SMS_RECEIVED.equals(e.kind)) continue;
            if (!cleanOrigin.isEmpty() && cleanOrigin.equals(e.originEventId)) {
                return true;
            }
            if (cleanOrigin.isEmpty() && !cleanMsg.isEmpty() && cleanMsg.equals(e.messageId)) {
                if (cleanCard.isEmpty() || e.cardId.isEmpty() || cleanCard.equals(e.cardId)) {
                    return true;
                }
            }
        }
        return false;
    }

    private static List<OutboxEntry> parseEntries(JSONArray arr) {
        List<OutboxEntry> out = new ArrayList<>();
        if (arr == null) return out;
        for (int i = 0; i < arr.length(); i++) {
            OutboxEntry e = OutboxEntry.fromJson(arr.optJSONObject(i));
            if (e != null) out.add(e);
        }
        return out;
    }

    /** Preserves ALL pending entries unconditionally; bounds only acked echo-suppression history. */
    private static List<OutboxEntry> trimAckedOnly(List<OutboxEntry> input) {
        List<OutboxEntry> pending = new ArrayList<>();
        List<OutboxEntry> acked = new ArrayList<>();
        for (OutboxEntry e : input) {
            if (e.isPending()) pending.add(e);
            else acked.add(e);
        }
        if (acked.size() > MAX_ACKED_RETAINED) {
            acked.sort((a, b) -> Long.compare(b.ackedAtMs > 0 ? b.ackedAtMs : b.observedAtMs,
                a.ackedAtMs > 0 ? a.ackedAtMs : a.observedAtMs));
            acked = new ArrayList<>(acked.subList(0, MAX_ACKED_RETAINED));
        }
        List<OutboxEntry> combined = new ArrayList<>(pending.size() + acked.size());
        combined.addAll(pending);
        combined.addAll(acked);
        return combined;
    }

    private static JSONArray toJsonArray(List<OutboxEntry> list) throws JSONException {
        JSONArray arr = new JSONArray();
        for (OutboxEntry e : list) {
            arr.put(e.toJson());
        }
        return arr;
    }
}
