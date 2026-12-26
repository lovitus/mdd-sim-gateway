package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.List;

/**
 * Encrypted persistent local VoWiFi call & SMS history backed by EncryptedJsonStore.
 * Survives service restarts and LOCAL_OWNED <-> REMOTE_SHARED owner switches without
 * triggering automatic replay to Core.
 */
public final class LocalHistoryStore {
    public static final int MAX_CALLS = 100;
    public static final int MAX_SMS = 200;
    public static final int MAX_UNRESOLVED_SMS = 64;

    private static final String FILE_BASE = "local-history-v1";
    private static final String KEY_ALIAS = "mdd-agent-v2-local-history";
    private static final int MAX_BYTES = 1024 * 1024;
    private static final String LABEL = "Local VoWiFi history";

    private static final Comparator<LocalVowifiController.LocalCallRecord> CALL_DESC =
        (a, b) -> Long.compare(b.startedAtMs, a.startedAtMs);
    private static final Comparator<LocalVowifiController.LocalSmsRecord> SMS_DESC =
        (a, b) -> Long.compare(b.observedAtMs, a.observedAtMs);

    private final EncryptedJsonStore store;

    public LocalHistoryStore(Context context) {
        this(EncryptedJsonStore.encrypted(
            new File(context.getApplicationContext().getNoBackupFilesDir(), FILE_BASE),
            KEY_ALIAS,
            MAX_BYTES,
            LABEL
        ));
    }

    public LocalHistoryStore(EncryptedJsonStore.Backend backend) {
        this(new EncryptedJsonStore(backend, LABEL));
    }

    private LocalHistoryStore(EncryptedJsonStore store) {
        this.store = store;
        this.store.preload();
    }

    public static LocalHistoryStore inMemory() {
        return new LocalHistoryStore(new EncryptedJsonStore.Backend() {
            private JSONObject data = new JSONObject();

            @Override
            public synchronized JSONObject read() {
                try {
                    return new JSONObject(data.toString());
                } catch (JSONException e) {
                    return new JSONObject();
                }
            }

            @Override
            public synchronized void write(JSONObject root) {
                try {
                    data = root == null ? new JSONObject() : new JSONObject(root.toString());
                } catch (JSONException e) {
                    data = new JSONObject();
                }
            }
        });
    }

    public List<LocalVowifiController.LocalCallRecord> loadCalls() {
        JSONObject root = store.snapshot();
        JSONArray arr = root.optJSONArray("calls");
        List<LocalVowifiController.LocalCallRecord> out = new ArrayList<>();
        if (arr == null) return out;
        for (int i = 0; i < arr.length() && out.size() < MAX_CALLS; i++) {
            JSONObject obj = arr.optJSONObject(i);
            if (obj == null) continue;
            out.add(new LocalVowifiController.LocalCallRecord(
                obj.optString("call_id"),
                obj.optString("peer"),
                obj.optString("direction"),
                obj.optString("status"),
                obj.optString("card_id"),
                obj.optLong("started_at_ms", 0L)
            ));
        }
        out.sort(CALL_DESC);
        return out;
    }

    public List<LocalVowifiController.LocalSmsRecord> loadSms() {
        JSONObject root = store.snapshot();
        List<LocalVowifiController.LocalSmsRecord> out = parseSmsArray(root.optJSONArray("sms"));
        return trimSmsPreservingUncertain(out);
    }

    public void saveHistory(List<LocalVowifiController.LocalCallRecord> calls,
                            List<LocalVowifiController.LocalSmsRecord> sms) {
        List<LocalVowifiController.LocalCallRecord> callsCopy = calls == null
            ? new ArrayList<>() : new ArrayList<>(calls);
        List<LocalVowifiController.LocalSmsRecord> smsCopy = sms == null
            ? new ArrayList<>() : new ArrayList<>(sms);
        callsCopy.sort(CALL_DESC);
        if (callsCopy.size() > MAX_CALLS) {
            callsCopy = new ArrayList<>(callsCopy.subList(0, MAX_CALLS));
        }
        smsCopy = trimSmsPreservingUncertain(smsCopy);
        final List<LocalVowifiController.LocalCallRecord> finalCalls = callsCopy;
        final List<LocalVowifiController.LocalSmsRecord> finalSms = smsCopy;

        store.update(copy -> {
            JSONArray callArr = new JSONArray();
            for (LocalVowifiController.LocalCallRecord r : finalCalls) {
                JSONObject o = new JSONObject();
                o.put("call_id", r.callId);
                o.put("peer", r.peer);
                o.put("direction", r.direction);
                o.put("status", r.status);
                o.put("card_id", r.cardId);
                o.put("started_at_ms", r.startedAtMs);
                callArr.put(o);
            }
            copy.put("calls", callArr);
            copy.put("sms", toSmsArray(finalSms));
            return true;
        });
    }

    /**
     * Atomically upserts a single SMS record keyed by message_id without clobbering
     * concurrently persisted sibling SMS or call entries.
     */
    public void upsertSmsChecked(LocalVowifiController.LocalSmsRecord record) throws IOException {
        if (record == null || record.messageId == null || record.messageId.isEmpty()) return;
        try {
            store.update(copy -> {
                List<LocalVowifiController.LocalSmsRecord> list = parseSmsArray(copy.optJSONArray("sms"));
                boolean replaced = false;
                for (int i = 0; i < list.size(); i++) {
                    LocalVowifiController.LocalSmsRecord cur = list.get(i);
                    if (record.messageId.equals(cur.messageId)) {
                        list.set(i, record);
                        replaced = true;
                        break;
                    }
                }
                if (!replaced) {
                    list.add(0, record);
                }
                list = trimSmsPreservingUncertain(list);
                copy.put("sms", toSmsArray(list));
                return true;
            });
        } catch (UncheckedIOException ioWrap) {
            throw ioWrap.getCause() != null ? ioWrap.getCause() : new IOException("Failed to persist local SMS history", ioWrap);
        }
    }

    /**
     * Atomically updates the state of a single SMS record keyed by message_id.
     */
    public void updateSmsStateChecked(String messageId, String nextState) throws IOException {
        updateSmsStateIfCurrentChecked(messageId, null, nextState);
    }

    /**
     * Conditionally updates the state of a single SMS record keyed by message_id ONLY if its
     * current persisted state equals {@code expectedCurrentState} (when non-null). Prevents
     * operator reconciliation from downgrading an authoritative "delivered" callback that
     * persisted concurrently.
     */
    public boolean updateSmsStateIfCurrentChecked(String messageId, String expectedCurrentState,
                                                  String nextState) throws IOException {
        if (messageId == null || messageId.isEmpty() || nextState == null || nextState.isEmpty()) return false;
        final boolean[] updated = new boolean[1];
        try {
            store.update(copy -> {
                List<LocalVowifiController.LocalSmsRecord> list = parseSmsArray(copy.optJSONArray("sms"));
                boolean changed = false;
                for (int i = 0; i < list.size(); i++) {
                    LocalVowifiController.LocalSmsRecord cur = list.get(i);
                    if (messageId.equals(cur.messageId)) {
                        if (expectedCurrentState != null && !expectedCurrentState.equals(cur.state)) {
                            return false;
                        }
                        if (!nextState.equals(cur.state)) {
                            list.set(i, cur.withState(nextState));
                            changed = true;
                        }
                        break;
                    }
                }
                if (!changed) return false;
                copy.put("sms", toSmsArray(list));
                updated[0] = true;
                return true;
            });
            return updated[0];
        } catch (UncheckedIOException ioWrap) {
            throw ioWrap.getCause() != null ? ioWrap.getCause() : new IOException("Failed to update local SMS history", ioWrap);
        }
    }

    /**
     * Atomically removes a single pre-dispatch SMS record keyed by message_id.
     */
    public void removeSmsChecked(String messageId) throws IOException {
        if (messageId == null || messageId.isEmpty()) return;
        try {
            store.update(copy -> {
                List<LocalVowifiController.LocalSmsRecord> list = parseSmsArray(copy.optJSONArray("sms"));
                boolean removed = false;
                for (int i = 0; i < list.size(); i++) {
                    if (messageId.equals(list.get(i).messageId)) {
                        list.remove(i);
                        removed = true;
                        break;
                    }
                }
                if (!removed) return false;
                copy.put("sms", toSmsArray(list));
                return true;
            });
        } catch (UncheckedIOException ioWrap) {
            throw ioWrap.getCause() != null ? ioWrap.getCause() : new IOException("Failed to remove local SMS history entry", ioWrap);
        }
    }

    /**
     * Atomically upserts a single call record keyed by call_id without modifying SMS history.
     */
    public void upsertCallChecked(LocalVowifiController.LocalCallRecord record) throws IOException {
        if (record == null || record.callId == null || record.callId.isEmpty()) return;
        try {
            store.update(copy -> {
                List<LocalVowifiController.LocalCallRecord> list = parseCallArray(copy.optJSONArray("calls"));
                boolean replaced = false;
                for (int i = 0; i < list.size(); i++) {
                    if (record.callId.equals(list.get(i).callId)) {
                        list.set(i, record);
                        replaced = true;
                        break;
                    }
                }
                if (!replaced) {
                    list.add(0, record);
                }
                list.sort(CALL_DESC);
                if (list.size() > MAX_CALLS) {
                    list = new ArrayList<>(list.subList(0, MAX_CALLS));
                }
                copy.put("calls", toCallArray(list));
                return true;
            });
        } catch (UncheckedIOException ioWrap) {
            throw ioWrap.getCause() != null ? ioWrap.getCause() : new IOException("Failed to persist local call history", ioWrap);
        }
    }

    /**
     * Retains ALL unresolved "uncertain" SMS intents (never evicted by routine received/delivered
     * display history), while capping resolved display entries at MAX_SMS.
     */
    public static List<LocalVowifiController.LocalSmsRecord> trimSmsPreservingUncertain(
            List<LocalVowifiController.LocalSmsRecord> input) {
        if (input == null) return new ArrayList<>();
        List<LocalVowifiController.LocalSmsRecord> sorted = new ArrayList<>(input);
        sorted.sort(SMS_DESC);
        List<LocalVowifiController.LocalSmsRecord> out = new ArrayList<>(Math.min(sorted.size(), MAX_SMS + MAX_UNRESOLVED_SMS));
        int resolvedCount = 0;
        for (LocalVowifiController.LocalSmsRecord r : sorted) {
            if ("uncertain".equals(r.state)) {
                out.add(r);
            } else if (resolvedCount < MAX_SMS) {
                out.add(r);
                resolvedCount++;
            }
        }
        return out;
    }

    private static List<LocalVowifiController.LocalSmsRecord> parseSmsArray(JSONArray arr) {
        List<LocalVowifiController.LocalSmsRecord> out = new ArrayList<>();
        if (arr == null) return out;
        int hardLimit = MAX_SMS + MAX_UNRESOLVED_SMS + 32;
        for (int i = 0; i < arr.length() && out.size() < hardLimit; i++) {
            JSONObject obj = arr.optJSONObject(i);
            if (obj == null) continue;
            out.add(new LocalVowifiController.LocalSmsRecord(
                obj.optString("message_id"),
                obj.optString("kind"),
                obj.optString("peer"),
                obj.optString("body"),
                obj.optString("state"),
                obj.optString("card_id"),
                obj.optLong("observed_at_ms", 0L),
                obj.optInt("parts_submitted", 0),
                obj.optInt("parts_total", 0),
                obj.optBoolean("partial_failure", false),
                obj.optBoolean("possibly_dispatched", false),
                obj.optString("delivery_state"),
                obj.optString("operation_id"),
                obj.optString("origin_event_id")
            ));
        }
        return out;
    }

    private static List<LocalVowifiController.LocalCallRecord> parseCallArray(JSONArray arr) {
        List<LocalVowifiController.LocalCallRecord> out = new ArrayList<>();
        if (arr == null) return out;
        for (int i = 0; i < arr.length() && out.size() < MAX_CALLS; i++) {
            JSONObject obj = arr.optJSONObject(i);
            if (obj == null) continue;
            out.add(new LocalVowifiController.LocalCallRecord(
                obj.optString("call_id"),
                obj.optString("peer"),
                obj.optString("direction"),
                obj.optString("status"),
                obj.optString("card_id"),
                obj.optLong("started_at_ms", 0L)
            ));
        }
        return out;
    }

    private static JSONArray toSmsArray(List<LocalVowifiController.LocalSmsRecord> sms) throws JSONException {
        JSONArray smsArr = new JSONArray();
        for (LocalVowifiController.LocalSmsRecord r : sms) {
            JSONObject o = new JSONObject();
            o.put("message_id", r.messageId);
            o.put("kind", r.kind);
            o.put("peer", r.peer);
            o.put("body", r.body);
            o.put("state", r.state);
            o.put("card_id", r.cardId);
            o.put("observed_at_ms", r.observedAtMs);
            if (r.partsSubmitted > 0 || r.partsTotal > 0 || r.partialFailure || r.possiblyDispatched) {
                o.put("parts_submitted", r.partsSubmitted);
                o.put("parts_total", r.partsTotal);
                o.put("partial_failure", r.partialFailure);
                o.put("possibly_dispatched", r.possiblyDispatched);
            }
            if (!r.deliveryState.isEmpty()) o.put("delivery_state", r.deliveryState);
            if (!r.operationId.isEmpty()) o.put("operation_id", r.operationId);
            if (!r.originEventId.isEmpty()) o.put("origin_event_id", r.originEventId);
            smsArr.put(o);
        }
        return smsArr;
    }

    private static JSONArray toCallArray(List<LocalVowifiController.LocalCallRecord> calls) throws JSONException {
        JSONArray callArr = new JSONArray();
        for (LocalVowifiController.LocalCallRecord r : calls) {
            JSONObject o = new JSONObject();
            o.put("call_id", r.callId);
            o.put("peer", r.peer);
            o.put("direction", r.direction);
            o.put("status", r.status);
            o.put("card_id", r.cardId);
            o.put("started_at_ms", r.startedAtMs);
            callArr.put(o);
        }
        return callArr;
    }
}
