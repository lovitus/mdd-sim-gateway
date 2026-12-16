package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.util.ArrayList;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * Encrypted, bounded persistence for in-app unread incoming SMS and unseen
 * missed-call indicators across both Local Mode VoWiFi and Online Unified Mode.
 * Performs zero idle writes when state is unchanged.
 */
public final class UnreadAttentionStore {
    public static final int MAX_ITEMS = 200;

    private static final String FILE_NAME = "unread-attention-v1.enc";
    private static final String KEY_ALIAS = "mdd_unread_attention_v1";
    private static final int MAX_BYTES = 64 * 1024;
    private static final String LABEL = "Unread attention";

    private final EncryptedJsonStore store;
    private final Object lock = new Object();
    private final LinkedHashSet<String> missedCallIds = new LinkedHashSet<>();
    private final LinkedHashMap<String, String> unreadSmsById = new LinkedHashMap<>();

    public UnreadAttentionStore(Context context) {
        this(EncryptedJsonStore.encrypted(
            new File(context.getApplicationContext().getNoBackupFilesDir(), FILE_NAME),
            KEY_ALIAS,
            MAX_BYTES,
            LABEL
        ));
    }

    public UnreadAttentionStore(EncryptedJsonStore customStore) {
        this.store = customStore;
        loadFromStore();
    }

    public static UnreadAttentionStore inMemory() {
        return new UnreadAttentionStore(
            new EncryptedJsonStore(new EncryptedJsonStore.InMemoryBackend(), LABEL)
        );
    }

    public static String normalizePeer(String peer) {
        if (peer == null) return "";
        return peer.trim().toLowerCase(Locale.ROOT);
    }

    public static String localThreadKey(String peer) {
        return "local:" + normalizePeer(peer);
    }

    public static String remoteThreadKey(String scope, String lineId, String transport, String peer) {
        return "remote:" + safe(scope) + "|" + safe(lineId) + "|" + safe(transport) + "|" + normalizePeer(peer);
    }

    public static String remoteLinePrefix(String scope, String lineId, String transport) {
        return "remote:" + safe(scope) + "|" + safe(lineId) + "|" + safe(transport) + "|";
    }

    private void loadFromStore() {
        JSONObject root = store.snapshot();
        synchronized (lock) {
            missedCallIds.clear();
            JSONArray calls = root.optJSONArray("missed_calls");
            if (calls != null) {
                for (int i = 0; i < calls.length(); i++) {
                    String k = safe(calls.optString(i));
                    if (!k.isEmpty()) missedCallIds.add(k);
                }
            }
            trimSetLocked(missedCallIds);

            unreadSmsById.clear();
            JSONArray sms = root.optJSONArray("unread_sms");
            if (sms != null) {
                for (int i = 0; i < sms.length(); i++) {
                    JSONObject item = sms.optJSONObject(i);
                    if (item == null) continue;
                    String id = safe(item.optString("id"));
                    String thread = safe(item.optString("thread"));
                    if (!id.isEmpty()) unreadSmsById.put(id, thread);
                }
            }
            trimMapLocked(unreadSmsById);
        }
    }

    public int missedCallCount() {
        synchronized (lock) {
            return missedCallIds.size();
        }
    }

    public int unreadSmsCount() {
        synchronized (lock) {
            return unreadSmsById.size();
        }
    }

    public int unreadSmsCountForThread(String threadKey) {
        String target = safe(threadKey);
        if (target.isEmpty()) return 0;
        int count = 0;
        synchronized (lock) {
            for (String v : unreadSmsById.values()) {
                if (target.equals(v)) count++;
            }
        }
        return count;
    }

    public boolean recordMissedCall(String callKey) {
        String k = safe(callKey);
        if (k.isEmpty()) return false;
        synchronized (lock) {
            if (!missedCallIds.add(k)) return false;
            trimSetLocked(missedCallIds);
        }
        persist();
        return true;
    }

    public List<String> clearMissedCalls() {
        List<String> cleared;
        synchronized (lock) {
            if (missedCallIds.isEmpty()) return new ArrayList<>();
            cleared = new ArrayList<>(missedCallIds);
            missedCallIds.clear();
        }
        persist();
        return cleared;
    }

    public boolean recordUnreadSms(String smsKey, String threadKey) {
        String id = safe(smsKey);
        if (id.isEmpty()) return false;
        String thread = safe(threadKey);
        synchronized (lock) {
            if (unreadSmsById.containsKey(id)) return false;
            unreadSmsById.put(id, thread);
            trimMapLocked(unreadSmsById);
        }
        persist();
        return true;
    }

    public boolean markSmsRead(String smsKey) {
        String id = safe(smsKey);
        if (id.isEmpty()) return false;
        synchronized (lock) {
            if (unreadSmsById.remove(id) == null) return false;
        }
        persist();
        return true;
    }

    public List<String> markThreadRead(String threadKey) {
        String target = safe(threadKey);
        if (target.isEmpty()) return new ArrayList<>();
        List<String> removed = new ArrayList<>();
        synchronized (lock) {
            Iterator<Map.Entry<String, String>> it = unreadSmsById.entrySet().iterator();
            while (it.hasNext()) {
                Map.Entry<String, String> e = it.next();
                if (target.equals(e.getValue())) {
                    removed.add(e.getKey());
                    it.remove();
                }
            }
        }
        if (!removed.isEmpty()) persist();
        return removed;
    }

    public List<String> markThreadPrefixRead(String threadPrefix) {
        String prefix = safe(threadPrefix);
        if (prefix.isEmpty()) return new ArrayList<>();
        List<String> removed = new ArrayList<>();
        synchronized (lock) {
            Iterator<Map.Entry<String, String>> it = unreadSmsById.entrySet().iterator();
            while (it.hasNext()) {
                Map.Entry<String, String> e = it.next();
                if (e.getValue() != null && e.getValue().startsWith(prefix)) {
                    removed.add(e.getKey());
                    it.remove();
                }
            }
        }
        if (!removed.isEmpty()) persist();
        return removed;
    }

    public List<String> clearAllUnreadSms() {
        List<String> removed;
        synchronized (lock) {
            if (unreadSmsById.isEmpty()) return new ArrayList<>();
            removed = new ArrayList<>(unreadSmsById.keySet());
            unreadSmsById.clear();
        }
        persist();
        return removed;
    }

    private void persist() {
        final List<String> callsSnap;
        final List<Map.Entry<String, String>> smsSnap;
        synchronized (lock) {
            callsSnap = new ArrayList<>(missedCallIds);
            smsSnap = new ArrayList<>(unreadSmsById.entrySet());
        }
        store.update(root -> {
            JSONArray callArr = new JSONArray();
            for (String k : callsSnap) callArr.put(k);
            JSONArray smsArr = new JSONArray();
            for (Map.Entry<String, String> e : smsSnap) {
                JSONObject item = new JSONObject();
                item.put("id", e.getKey());
                item.put("thread", e.getValue());
                smsArr.put(item);
            }
            root.put("missed_calls", callArr);
            root.put("unread_sms", smsArr);
            return true;
        });
    }

    private static void trimSetLocked(LinkedHashSet<String> set) {
        while (set.size() > MAX_ITEMS) {
            Iterator<String> it = set.iterator();
            if (!it.hasNext()) break;
            it.next();
            it.remove();
        }
    }

    private static void trimMapLocked(LinkedHashMap<String, String> map) {
        while (map.size() > MAX_ITEMS) {
            Iterator<Map.Entry<String, String>> it = map.entrySet().iterator();
            if (!it.hasNext()) break;
            it.next();
            it.remove();
        }
    }

    private static String safe(String s) {
        return s == null ? "" : s.trim();
    }
}
