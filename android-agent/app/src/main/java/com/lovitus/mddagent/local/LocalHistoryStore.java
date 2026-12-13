package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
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
        JSONArray arr = root.optJSONArray("sms");
        List<LocalVowifiController.LocalSmsRecord> out = new ArrayList<>();
        if (arr == null) return out;
        for (int i = 0; i < arr.length() && out.size() < MAX_SMS; i++) {
            JSONObject obj = arr.optJSONObject(i);
            if (obj == null) continue;
            out.add(new LocalVowifiController.LocalSmsRecord(
                obj.optString("message_id"),
                obj.optString("kind"),
                obj.optString("peer"),
                obj.optString("body"),
                obj.optString("state"),
                obj.optString("card_id"),
                obj.optLong("observed_at_ms", 0L)
            ));
        }
        out.sort(SMS_DESC);
        return out;
    }

    public void saveHistory(List<LocalVowifiController.LocalCallRecord> calls,
                            List<LocalVowifiController.LocalSmsRecord> sms) {
        List<LocalVowifiController.LocalCallRecord> callsCopy = calls == null
            ? new ArrayList<>() : new ArrayList<>(calls);
        List<LocalVowifiController.LocalSmsRecord> smsCopy = sms == null
            ? new ArrayList<>() : new ArrayList<>(sms);
        callsCopy.sort(CALL_DESC);
        smsCopy.sort(SMS_DESC);
        if (callsCopy.size() > MAX_CALLS) {
            callsCopy = new ArrayList<>(callsCopy.subList(0, MAX_CALLS));
        }
        if (smsCopy.size() > MAX_SMS) {
            smsCopy = new ArrayList<>(smsCopy.subList(0, MAX_SMS));
        }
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
            JSONArray smsArr = new JSONArray();
            for (LocalVowifiController.LocalSmsRecord r : finalSms) {
                JSONObject o = new JSONObject();
                o.put("message_id", r.messageId);
                o.put("kind", r.kind);
                o.put("peer", r.peer);
                o.put("body", r.body);
                o.put("state", r.state);
                o.put("card_id", r.cardId);
                o.put("observed_at_ms", r.observedAtMs);
                smsArr.put(o);
            }
            copy.put("calls", callArr);
            copy.put("sms", smsArr);
            return true;
        });
    }
}
