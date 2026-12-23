package com.lovitus.mddagent.storage;

import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.system.ErrnoException;
import android.system.Os;
import android.system.OsConstants;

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

import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;

/**
 * Shared AES-GCM encrypted JSON document store with zero-idle-write caching,
 * fail-closed unreadable refusal, and atomic Os.rename + Os.fsync publication.
 * ConfigStore remains separate due to its specialized .reset archive recovery protocol.
 */
public final class EncryptedJsonStore {
    public interface Backend {
        JSONObject read() throws IOException;
        void write(JSONObject root) throws IOException;
    }

    @FunctionalInterface
    public interface Mutator {
        /** Return true to proceed with persistence, false to abort mutation cleanly. */
        boolean mutate(JSONObject copy) throws JSONException;
    }

    private final Object lock = new Object();
    private final Backend backend;
    private final String label;
    private JSONObject cached;
    private String lastEncoded;
    private boolean unreadable;
    private String unreadableDetail = "";

    public EncryptedJsonStore(Backend backend, String label) {
        this.backend = backend;
        this.label = label == null || label.isEmpty() ? "Encrypted store" : label;
    }

    public static EncryptedJsonStore encrypted(File base, String keyAlias, int maxBytes, String label) {
        return new EncryptedJsonStore(new EncryptedFileBackend(base, keyAlias, maxBytes, label), label);
    }

    public void preload() {
        synchronized (lock) {
            ensureLoadedLocked();
        }
    }

    public JSONObject snapshot() {
        synchronized (lock) {
            return ensureLoadedLocked();
        }
    }

    public boolean isHealthy() {
        synchronized (lock) {
            ensureLoadedLocked();
            return !unreadable;
        }
    }

    public String healthError() {
        synchronized (lock) {
            ensureLoadedLocked();
            return unreadable ? unreadableDetail : "";
        }
    }

    public void update(Mutator mutator) {
        synchronized (lock) {
            JSONObject root = ensureLoadedLocked();
            try {
                JSONObject next = new JSONObject(root.toString());
                if (!mutator.mutate(next)) {
                    return;
                }
                persistIfChangedLocked(next);
            } catch (JSONException ignored) {
            }
        }
    }

    private JSONObject ensureLoadedLocked() {
        if (cached != null) return cached;
        try {
            JSONObject loaded = backend.read();
            cached = loaded == null ? new JSONObject() : loaded;
            lastEncoded = cached.toString();
            unreadable = false;
            unreadableDetail = "";
        } catch (IOException | RuntimeException e) {
            cached = new JSONObject();
            lastEncoded = "";
            unreadable = true;
            String msg = e.getMessage();
            unreadableDetail = (msg == null || msg.trim().isEmpty()) ? e.getClass().getSimpleName() : msg.trim();
        }
        return cached;
    }

    private void persistIfChangedLocked(JSONObject next) {
        if (unreadable) {
            throw new UncheckedIOException(new IOException(label + " is unreadable; refusing to overwrite existing data"));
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

    public static final class InMemoryBackend implements Backend {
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

    public static final class EncryptedFileBackend implements Backend {
        private final File base;
        private final String keyAlias;
        private final int maxBytes;
        private final String label;

        public EncryptedFileBackend(File base, String keyAlias, int maxBytes, String label) {
            this.base = base;
            this.keyAlias = keyAlias;
            this.maxBytes = maxBytes;
            this.label = label;
        }

        @Override
        public JSONObject read() throws IOException {
            if (!base.exists()) return new JSONObject();
            byte[] raw = readBytes(base);
            if (raw.length < 28 || raw.length > maxBytes) {
                throw new IOException("Invalid " + label);
            }
            try {
                Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
                c.init(Cipher.DECRYPT_MODE, key(false), new GCMParameterSpec(128, raw, 0, 12));
                String json = new String(c.doFinal(raw, 12, raw.length - 12), StandardCharsets.UTF_8);
                JSONObject env = new JSONObject(json);
                if (env.optInt("schema", 0) != 1) {
                    throw new IOException("Unsupported " + label + " schema");
                }
                JSONObject data = env.optJSONObject("data");
                return data == null ? new JSONObject() : data;
            } catch (IOException e) {
                throw e;
            } catch (Exception e) {
                throw new IOException("Unable to decrypt " + label, e);
            }
        }

        @Override
        public void write(JSONObject root) throws IOException {
            try {
                JSONObject env = new JSONObject();
                env.put("schema", 1);
                env.put("data", root);
                byte[] plain = env.toString().getBytes(StandardCharsets.UTF_8);
                if (plain.length > maxBytes - 28) {
                    throw new IOException(label + " exceeded capacity");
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
                throw new IOException("Unable to write " + label, e);
            }
        }

        private SecretKey key(boolean initialize) throws Exception {
            KeyStore ks = KeyStore.getInstance("AndroidKeyStore");
            ks.load(null);
            if (!ks.containsAlias(keyAlias)) {
                if (!initialize) throw new IOException(label + " key unavailable");
                KeyGenerator gen = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
                gen.init(new KeyGenParameterSpec.Builder(
                    keyAlias,
                    KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                    .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                    .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                    .build());
                gen.generateKey();
            }
            return (SecretKey) ks.getKey(keyAlias, null);
        }

        private byte[] readBytes(File file) throws IOException {
            try (FileInputStream in = new FileInputStream(file);
                 ByteArrayOutputStream out = new ByteArrayOutputStream()) {
                byte[] buf = new byte[4096];
                int n;
                while ((n = in.read(buf)) != -1) {
                    if (out.size() + n > maxBytes) throw new IOException(label + " too large");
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
