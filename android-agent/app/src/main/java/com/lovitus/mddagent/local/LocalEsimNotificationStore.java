package com.lovitus.mddagent.local;

import android.content.Context;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.system.ErrnoException;
import android.system.Os;
import android.system.OsConstants;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileDescriptor;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.nio.charset.StandardCharsets;
import java.security.KeyStore;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;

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

    private final Object lock = new Object();
    private final StorageBackend backend;
    private JSONObject cached;
    private String lastEncoded;
    private boolean unreadable;

    public LocalEsimNotificationStore(Context context) {
        this(new EncryptedFileBackend(new File(context.getNoBackupFilesDir(), "local-esim-notifications-v1")));
    }

    public LocalEsimNotificationStore(StorageBackend backend) {
        this.backend = backend;
    }

    public static LocalEsimNotificationStore inMemory() {
        return new LocalEsimNotificationStore(new InMemoryBackend());
    }

    public void preload() {
        synchronized (lock) {
            ensureLoadedLocked();
        }
    }

    public List<RetainedNotification> listNotifications(String eidFilter) {
        synchronized (lock) {
            JSONObject root = ensureLoadedLocked();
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
    }

    public List<DownloadReceipt> listReceipts() {
        synchronized (lock) {
            JSONObject root = ensureLoadedLocked();
            JSONArray arr = root.optJSONArray("receipts");
            if (arr == null) return Collections.emptyList();
            List<DownloadReceipt> out = new ArrayList<>();
            for (int i = 0; i < arr.length(); i++) {
                JSONObject item = arr.optJSONObject(i);
                if (item != null) out.add(DownloadReceipt.fromJson(item));
            }
            return Collections.unmodifiableList(out);
        }
    }

    public void upsertNotification(RetainedNotification item) {
        if (item == null) return;
        synchronized (lock) {
            JSONObject root = ensureLoadedLocked();
            try {
                JSONObject next = new JSONObject(root.toString());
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
                persistIfChangedLocked(next);
            } catch (JSONException ignored) {
            }
        }
    }

    public void recordReplayError(String eid, long sequenceNumber, String error) {
        synchronized (lock) {
            JSONObject root = ensureLoadedLocked();
            try {
                JSONObject next = new JSONObject(root.toString());
                JSONArray arr = next.optJSONArray("notifications");
                if (arr == null) return;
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
                persistIfChangedLocked(next);
            } catch (JSONException ignored) {
            }
        }
    }

    public void removeNotification(String eid, long sequenceNumber) {
        synchronized (lock) {
            JSONObject root = ensureLoadedLocked();
            try {
                JSONObject next = new JSONObject(root.toString());
                JSONArray arr = next.optJSONArray("notifications");
                if (arr == null) return;
                JSONArray updated = new JSONArray();
                for (int i = 0; i < arr.length(); i++) {
                    JSONObject existing = arr.optJSONObject(i);
                    if (existing == null) continue;
                    if (!sameIdentity(existing, eid, sequenceNumber)) {
                        updated.put(existing);
                    }
                }
                next.put("notifications", updated);
                persistIfChangedLocked(next);
            } catch (JSONException ignored) {
            }
        }
    }

    public void recordDownload(DownloadReceipt receipt) {
        if (receipt == null) return;
        synchronized (lock) {
            JSONObject root = ensureLoadedLocked();
            try {
                JSONObject next = new JSONObject(root.toString());
                JSONArray arr = next.optJSONArray("receipts");
                if (arr == null) arr = new JSONArray();
                JSONArray updated = new JSONArray();
                updated.put(receipt.toJson());
                for (int i = 0; i < arr.length() && updated.length() < MAX_RECEIPTS; i++) {
                    updated.put(arr.get(i));
                }
                next.put("receipts", updated);
                persistIfChangedLocked(next);
            } catch (JSONException ignored) {
            }
        }
    }

    private static boolean sameIdentity(JSONObject existing, String eid, long seq) {
        if (existing.optLong("sequence_number", -1L) != seq) return false;
        String existingEid = existing.optString("eid");
        if (eid == null || eid.isEmpty() || existingEid.isEmpty()) return true;
        return existingEid.equalsIgnoreCase(eid);
    }

    private JSONObject ensureLoadedLocked() {
        if (cached != null) return cached;
        try {
            JSONObject loaded = backend.read();
            cached = loaded == null ? new JSONObject() : loaded;
            lastEncoded = cached.toString();
            unreadable = false;
        } catch (IOException | RuntimeException e) {
            cached = new JSONObject();
            lastEncoded = "";
            unreadable = true;
        }
        return cached;
    }

    private void persistIfChangedLocked(JSONObject next) {
        if (unreadable) {
            throw new UncheckedIOException(new IOException("eSIM notification store is unreadable; refusing to overwrite existing data"));
        }
        String encoded = next.toString();
        if (encoded.equals(lastEncoded)) {
            return; // Zero idle disk writes invariant
        }
        try {
            backend.write(next);
            cached = next;
            lastEncoded = encoded;
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
    }

    public static final class InMemoryBackend implements StorageBackend {
        private JSONObject state = new JSONObject();

        @Override
        public synchronized JSONObject read() {
            try {
                return new JSONObject(state.toString());
            } catch (JSONException e) {
                return new JSONObject();
            }
        }

        @Override
        public synchronized void write(JSONObject root) {
            try {
                state = new JSONObject(root.toString());
            } catch (JSONException ignored) {
            }
        }
    }

    private static final class EncryptedFileBackend implements StorageBackend {
        private final File base;

        EncryptedFileBackend(File base) {
            this.base = base;
        }

        @Override
        public JSONObject read() throws IOException {
            if (!base.exists()) return new JSONObject();
            byte[] raw = readBytes(base);
            if (raw.length < 28 || raw.length > MAX_BYTES) {
                throw new IOException("Invalid eSIM notification store");
            }
            try {
                Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
                c.init(Cipher.DECRYPT_MODE, key(false), new GCMParameterSpec(128, raw, 0, 12));
                String json = new String(c.doFinal(raw, 12, raw.length - 12), StandardCharsets.UTF_8);
                JSONObject env = new JSONObject(json);
                if (env.optInt("schema", 0) != 1) {
                    throw new IOException("Unsupported eSIM notification schema");
                }
                JSONObject data = env.optJSONObject("data");
                return data == null ? new JSONObject() : data;
            } catch (IOException e) {
                throw e;
            } catch (Exception e) {
                throw new IOException("Unable to decrypt eSIM notification store", e);
            }
        }

        @Override
        public void write(JSONObject root) throws IOException {
            try {
                JSONObject env = new JSONObject();
                env.put("schema", 1);
                env.put("data", root);
                byte[] plain = env.toString().getBytes(StandardCharsets.UTF_8);
                if (plain.length > MAX_BYTES - 28) {
                    throw new IOException("eSIM notification store exceeded capacity");
                }
                Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
                c.init(Cipher.ENCRYPT_MODE, key(true));
                byte[] enc = c.doFinal(plain);
                byte[] iv = c.getIV();
                byte[] out = new byte[iv.length + enc.length];
                System.arraycopy(iv, 0, out, 0, iv.length);
                System.arraycopy(enc, 0, out, iv.length, enc.length);

                File parent = base.getParentFile();
                if (parent != null && !parent.exists()) {
                    //noinspection ResultOfMethodCallIgnored
                    parent.mkdirs();
                }
                File staged = new File(base.getPath() + ".new");
                try (FileOutputStream fos = new FileOutputStream(staged)) {
                    fos.write(out);
                    fos.getFD().sync();
                }
                Os.rename(staged.getPath(), base.getPath());
                if (parent != null) syncDir(parent);
            } catch (IOException e) {
                throw e;
            } catch (Exception e) {
                throw new IOException("Unable to write eSIM notification store", e);
            }
        }

        private static SecretKey key(boolean initialize) throws Exception {
            KeyStore ks = KeyStore.getInstance("AndroidKeyStore");
            ks.load(null);
            if (!ks.containsAlias(KEY_ALIAS)) {
                if (!initialize) throw new IOException("eSIM notification key unavailable");
                KeyGenerator gen = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
                gen.init(new KeyGenParameterSpec.Builder(
                    KEY_ALIAS,
                    KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                    .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                    .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                    .build());
                gen.generateKey();
            }
            return (SecretKey) ks.getKey(KEY_ALIAS, null);
        }

        private static byte[] readBytes(File file) throws IOException {
            try (FileInputStream in = new FileInputStream(file);
                 ByteArrayOutputStream out = new ByteArrayOutputStream()) {
                byte[] buf = new byte[4096];
                int n;
                while ((n = in.read(buf)) != -1) {
                    if (out.size() + n > MAX_BYTES) throw new IOException("eSIM notification store too large");
                    out.write(buf, 0, n);
                }
                return out.toByteArray();
            }
        }

        private static void syncDir(File dir) throws IOException {
            try {
                FileDescriptor fd = Os.open(dir.getPath(), OsConstants.O_RDONLY, 0);
                try {
                    Os.fsync(fd);
                } finally {
                    Os.close(fd);
                }
            } catch (ErrnoException e) {
                throw new IOException("Directory sync failed", e);
            }
        }
    }
}
