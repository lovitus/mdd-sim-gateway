package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/**
 * Dedicated private encrypted store under context.getNoBackupFilesDir() for local eSIM
 * retained notifications & download receipts (never stored in ConfigStore's 1 MiB cap).
 */
public final class LocalEsimNotificationStore {
    public static final class RetainedNotification {
        public final String eid;
        public final long sequenceNumber;
        public final String event;
        public final String iccid;
        public final String address;
        public final String pendingNotificationB64;
        public final String pendingNotificationJson;
        public final long retainedAtMs;
        public final int replayAttempts;
        public final String lastError;

        public RetainedNotification(String eid, long sequenceNumber, String event, String iccid,
                                    String address, String pendingNotificationB64, String pendingNotificationJson,
                                    long retainedAtMs, int replayAttempts, String lastError) {
            this.eid = eid == null ? "" : eid;
            this.sequenceNumber = sequenceNumber;
            this.event = event == null ? "" : event;
            this.iccid = iccid == null ? "" : iccid;
            this.address = address == null ? "" : address;
            this.pendingNotificationB64 = pendingNotificationB64 == null ? "" : pendingNotificationB64;
            this.pendingNotificationJson = pendingNotificationJson == null ? "" : pendingNotificationJson;
            this.retainedAtMs = retainedAtMs;
            this.replayAttempts = replayAttempts;
            this.lastError = lastError == null ? "" : lastError;
        }

        public RetainedNotification withReplayError(String error) {
            return new RetainedNotification(eid, sequenceNumber, event, iccid, address,
                pendingNotificationB64, pendingNotificationJson, retainedAtMs, replayAttempts + 1, error);
        }

        JSONObject toJson() throws JSONException {
            JSONObject obj = new JSONObject();
            obj.put("eid", eid);
            obj.put("sequence_number", sequenceNumber);
            obj.put("event", event);
            obj.put("iccid", iccid);
            obj.put("address", address);
            if (!pendingNotificationB64.isEmpty()) obj.put("pending_notification_b64", pendingNotificationB64);
            if (!pendingNotificationJson.isEmpty()) obj.put("pending_notification_json", pendingNotificationJson);
            obj.put("retained_at_ms", retainedAtMs);
            obj.put("replay_attempts", replayAttempts);
            if (!lastError.isEmpty()) obj.put("last_error", lastError);
            return obj;
        }

        static RetainedNotification fromJson(JSONObject obj) {
            return new RetainedNotification(
                obj.optString("eid"),
                obj.optLong("sequence_number"),
                obj.optString("event"),
                obj.optString("iccid"),
                obj.optString("address"),
                obj.optString("pending_notification_b64"),
                obj.optString("pending_notification_json"),
                obj.optLong("retained_at_ms"),
                obj.optInt("replay_attempts"),
                obj.optString("last_error")
            );
        }
    }

    public static final class DownloadReceipt {
        public final String eid;
        public final String iccid;
        public final String serviceProviderName;
        public final String profileName;
        public final String smdpHost;
        public final long downloadedAtMs;

        public DownloadReceipt(String eid, String iccid, String serviceProviderName,
                               String profileName, String smdpHost, long downloadedAtMs) {
            this.eid = eid == null ? "" : eid;
            this.iccid = iccid == null ? "" : iccid;
            this.serviceProviderName = serviceProviderName == null ? "" : serviceProviderName;
            this.profileName = profileName == null ? "" : profileName;
            this.smdpHost = smdpHost == null ? "" : smdpHost;
            this.downloadedAtMs = downloadedAtMs;
        }

        JSONObject toJson() throws JSONException {
            JSONObject obj = new JSONObject();
            obj.put("eid", eid);
            obj.put("iccid", iccid);
            obj.put("service_provider_name", serviceProviderName);
            obj.put("profile_name", profileName);
            obj.put("smdp_host", smdpHost);
            obj.put("downloaded_at_ms", downloadedAtMs);
            return obj;
        }

        static DownloadReceipt fromJson(JSONObject obj) {
            return new DownloadReceipt(
                obj.optString("eid"),
                obj.optString("iccid"),
                obj.optString("service_provider_name"),
                obj.optString("profile_name"),
                obj.optString("smdp_host"),
                obj.optLong("downloaded_at_ms")
            );
        }
    }

    public interface StorageBackend {
        JSONObject read() throws IOException;
        void write(JSONObject root) throws IOException;
    }

    private static final String KEY_ALIAS = "mdd-agent-v2-esim-notifs";
    private static final int MAX_BYTES = 2 * 1024 * 1024;
    private static final int MAX_RECEIPTS = 64;
    private static final String STORE_LABEL = "eSIM notification store";

    private final EncryptedJsonStore store;

    public LocalEsimNotificationStore(Context context) {
        this(new EncryptedJsonStore.EncryptedFileBackend(
            new File(context.getNoBackupFilesDir(), "local-esim-notifications-v1"), KEY_ALIAS, MAX_BYTES, STORE_LABEL));
    }

    public LocalEsimNotificationStore(StorageBackend backend) {
        this(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() throws IOException { return backend.read(); }
            @Override public void write(JSONObject root) throws IOException { backend.write(root); }
        });
    }

    private LocalEsimNotificationStore(EncryptedJsonStore.Backend backend) {
        this.store = new EncryptedJsonStore(backend, STORE_LABEL);
    }

    public static LocalEsimNotificationStore inMemory() {
        return new LocalEsimNotificationStore(new InMemoryBackend());
    }

    public void preload() {
        store.preload();
    }

    public List<RetainedNotification> listNotifications(String eidFilter) {
        JSONObject root = store.snapshot();
        JSONArray arr = root.optJSONArray("notifications");
        if (arr == null) return Collections.emptyList();
        List<RetainedNotification> out = new ArrayList<>();
        for (int i = 0; i < arr.length(); i++) {
            JSONObject item = arr.optJSONObject(i);
            if (item == null) continue;
            RetainedNotification rn = RetainedNotification.fromJson(item);
            if (eidFilter == null || eidFilter.isEmpty() || rn.eid.isEmpty() || eidFilter.equalsIgnoreCase(rn.eid)) {
                out.add(rn);
            }
        }
        return Collections.unmodifiableList(out);
    }

    public List<DownloadReceipt> listReceipts() {
        JSONObject root = store.snapshot();
        JSONArray arr = root.optJSONArray("receipts");
        if (arr == null) return Collections.emptyList();
        List<DownloadReceipt> out = new ArrayList<>();
        for (int i = 0; i < arr.length(); i++) {
            JSONObject item = arr.optJSONObject(i);
            if (item != null) out.add(DownloadReceipt.fromJson(item));
        }
        return Collections.unmodifiableList(out);
    }

    public void upsertNotification(RetainedNotification item) {
        if (item == null) return;
        store.update(next -> {
            JSONArray arr = next.optJSONArray("notifications");
            if (arr == null) arr = new JSONArray();
            JSONArray updated = new JSONArray();
            boolean replaced = false;
            for (int i = 0; i < arr.length(); i++) {
                JSONObject existing = arr.optJSONObject(i);
                if (existing == null) continue;
                if (sameIdentity(existing, item.eid, item.sequenceNumber)) {
                    // Preserve retained payload & attempt counters if new observation omitted them
                    RetainedNotification prev = RetainedNotification.fromJson(existing);
                    String b64 = !item.pendingNotificationB64.isEmpty() ? item.pendingNotificationB64 : prev.pendingNotificationB64;
                    String json = !item.pendingNotificationJson.isEmpty() ? item.pendingNotificationJson : prev.pendingNotificationJson;
                    long retainedAt = prev.retainedAtMs > 0 ? prev.retainedAtMs : item.retainedAtMs;
                    int attempts = Math.max(prev.replayAttempts, item.replayAttempts);
                    String err = !item.lastError.isEmpty() ? item.lastError : prev.lastError;
                    RetainedNotification merged = new RetainedNotification(
                        item.eid.isEmpty() ? prev.eid : item.eid,
                        item.sequenceNumber,
                        item.event.isEmpty() ? prev.event : item.event,
                        item.iccid.isEmpty() ? prev.iccid : item.iccid,
                        item.address.isEmpty() ? prev.address : item.address,
                        b64, json, retainedAt, attempts, err
                    );
                    updated.put(merged.toJson());
                    replaced = true;
                } else {
                    updated.put(existing);
                }
            }
            if (!replaced) {
                updated.put(item.toJson());
            }
            next.put("notifications", updated);
            return true;
        });
    }

    public void recordReplayError(String eid, long sequenceNumber, String error) {
        store.update(next -> {
            JSONArray arr = next.optJSONArray("notifications");
            if (arr == null) return false;
            JSONArray updated = new JSONArray();
            for (int i = 0; i < arr.length(); i++) {
                JSONObject existing = arr.optJSONObject(i);
                if (existing == null) continue;
                if (sameIdentity(existing, eid, sequenceNumber)) {
                    updated.put(RetainedNotification.fromJson(existing).withReplayError(error).toJson());
                } else {
                    updated.put(existing);
                }
            }
            next.put("notifications", updated);
            return true;
        });
    }

    public void removeNotification(String eid, long sequenceNumber) {
        store.update(next -> {
            JSONArray arr = next.optJSONArray("notifications");
            if (arr == null) return false;
            JSONArray updated = new JSONArray();
            for (int i = 0; i < arr.length(); i++) {
                JSONObject existing = arr.optJSONObject(i);
                if (existing == null) continue;
                if (!sameIdentity(existing, eid, sequenceNumber)) {
                    updated.put(existing);
                }
            }
            next.put("notifications", updated);
            return true;
        });
    }

    public void recordDownload(DownloadReceipt receipt) {
        if (receipt == null) return;
        store.update(next -> {
            JSONArray arr = next.optJSONArray("receipts");
            if (arr == null) arr = new JSONArray();
            JSONArray updated = new JSONArray();
            updated.put(receipt.toJson());
            for (int i = 0; i < arr.length() && updated.length() < MAX_RECEIPTS; i++) {
                updated.put(arr.get(i));
            }
            next.put("receipts", updated);
            return true;
        });
    }

    private static boolean sameIdentity(JSONObject existing, String eid, long seq) {
        if (existing.optLong("sequence_number", -1L) != seq) return false;
        String existingEid = existing.optString("eid");
        if (eid == null || eid.isEmpty() || existingEid.isEmpty()) return true;
        return existingEid.equalsIgnoreCase(eid);
    }

    public static final class InMemoryBackend implements StorageBackend {
        private final EncryptedJsonStore.InMemoryBackend delegate = new EncryptedJsonStore.InMemoryBackend();

        @Override
        public JSONObject read() {
            return delegate.read();
        }

        @Override
        public void write(JSONObject root) {
            delegate.write(root);
        }
    }
}
