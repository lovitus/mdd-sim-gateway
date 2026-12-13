package com.lovitus.mddagent.usb;

import android.content.Context;
import android.hardware.usb.UsbDevice;
import android.hardware.usb.UsbInterface;
import android.hardware.usb.UsbManager;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.Locale;
import java.util.Map;

/**
 * Encrypted, zero-idle-write persistence for per-reader USB auto-connect and dual-mode preferences,
 * plus API 29+ safe CCID reader key derivation.
 */
public final class UsbPreferences {
    public enum PreferredMode {
        AUTO("auto"),
        LOCAL("local"),
        REMOTE("remote");

        public final String wire;

        PreferredMode(String wire) {
            this.wire = wire;
        }

        public static PreferredMode parse(String raw) {
            if ("local".equalsIgnoreCase(raw)) return LOCAL;
            if ("remote".equalsIgnoreCase(raw)) return REMOTE;
            return AUTO;
        }
    }

    public enum TargetMode {
        LOCAL_OWNED,
        REMOTE_SHARED
    }

    public static final class ReaderPref {
        public final String readerKey;
        public final String label;
        public final boolean autoConnect;
        public final PreferredMode preferredMode;
        public final boolean autoShareWhenOnline;

        public ReaderPref(String readerKey, String label, boolean autoConnect,
                          PreferredMode preferredMode, boolean autoShareWhenOnline) {
            this.readerKey = readerKey == null ? "" : readerKey;
            this.label = label == null ? "" : label;
            this.autoConnect = autoConnect;
            this.preferredMode = preferredMode == null ? PreferredMode.AUTO : preferredMode;
            this.autoShareWhenOnline = autoShareWhenOnline;
        }

        public ReaderPref withAutoConnect(boolean value) {
            return new ReaderPref(readerKey, label, value, preferredMode, autoShareWhenOnline);
        }

        public ReaderPref withPreferredMode(PreferredMode mode) {
            return new ReaderPref(readerKey, label, autoConnect, mode, autoShareWhenOnline);
        }

        public ReaderPref withAutoShareWhenOnline(boolean value) {
            return new ReaderPref(readerKey, label, autoConnect, preferredMode, value);
        }

        public ReaderPref withLabel(String value) {
            return new ReaderPref(readerKey, value, autoConnect, preferredMode, autoShareWhenOnline);
        }

        JSONObject toJson() throws JSONException {
            JSONObject obj = new JSONObject();
            obj.put("reader_key", readerKey);
            obj.put("label", label);
            obj.put("auto_connect", autoConnect);
            obj.put("preferred_mode", preferredMode.wire);
            obj.put("auto_share_when_online", autoShareWhenOnline);
            return obj;
        }

        static ReaderPref fromJson(String key, JSONObject obj, GlobalDefaults defaults) {
            if (obj == null) {
                return new ReaderPref(key, key, defaults.defaultAutoConnect,
                    defaults.defaultPreferredMode, defaults.defaultAutoShareWhenOnline);
            }
            return new ReaderPref(
                obj.optString("reader_key", key),
                obj.optString("label", key),
                obj.optBoolean("auto_connect", defaults.defaultAutoConnect),
                PreferredMode.parse(obj.optString("preferred_mode", defaults.defaultPreferredMode.wire)),
                obj.optBoolean("auto_share_when_online", defaults.defaultAutoShareWhenOnline)
            );
        }
    }

    public static final class GlobalDefaults {
        public final boolean defaultAutoConnect;
        public final PreferredMode defaultPreferredMode;
        public final boolean defaultAutoShareWhenOnline;

        public GlobalDefaults(boolean defaultAutoConnect, PreferredMode defaultPreferredMode,
                              boolean defaultAutoShareWhenOnline) {
            this.defaultAutoConnect = defaultAutoConnect;
            this.defaultPreferredMode = defaultPreferredMode == null ? PreferredMode.AUTO : defaultPreferredMode;
            this.defaultAutoShareWhenOnline = defaultAutoShareWhenOnline;
        }
    }

    public interface StorageBackend {
        JSONObject read() throws IOException;
        void write(JSONObject root) throws IOException;
    }

    private static final String KEY_ALIAS = "mdd-agent-v2-usb-prefs";
    private static final int MAX_BYTES = 512 * 1024;
    private static final String STORE_LABEL = "USB preferences store";

    private final EncryptedJsonStore store;

    public UsbPreferences(Context context) {
        this(new EncryptedJsonStore.EncryptedFileBackend(
            new File(context.getNoBackupFilesDir(), "usb-preferences-v1"), KEY_ALIAS, MAX_BYTES, STORE_LABEL));
    }

    public UsbPreferences(StorageBackend backend) {
        this(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() throws IOException { return backend.read(); }
            @Override public void write(JSONObject root) throws IOException { backend.write(root); }
        });
    }

    private UsbPreferences(EncryptedJsonStore.Backend backend) {
        this.store = new EncryptedJsonStore(backend, STORE_LABEL);
    }

    public static UsbPreferences inMemory() {
        return new UsbPreferences(new InMemoryBackend());
    }

    public void preload() {
        store.preload();
    }

    /**
     * Derives a stable, persistent reader key for a USB CCID interface.
     * API 29+ safety: calls UsbDevice.getSerialNumber() ONLY when UsbManager.hasPermission(device) == true,
     * wrapped in try/catch SecurityException, and never persists ephemeral /dev/bus/usb/... deviceName.
     */
    public static String resolveReaderKey(UsbManager usb, UsbDevice device, int ccidInterfaceIndex, int totalCcidInterfaces) {
        if (device == null) {
            return "usb:unknown";
        }
        String vid = String.format(Locale.ROOT, "%04x", device.getVendorId() & 0xFFFF);
        String pid = String.format(Locale.ROOT, "%04x", device.getProductId() & 0xFFFF);
        String serial = "";
        if (usb != null) {
            boolean permitted = false;
            try {
                permitted = usb.hasPermission(device);
            } catch (RuntimeException ignored) {
                permitted = false;
            }
            if (permitted) {
                try {
                    String raw = device.getSerialNumber();
                    if (raw != null) {
                        serial = sanitizeKeyPart(raw);
                    }
                } catch (SecurityException ignored) {
                    serial = "";
                } catch (RuntimeException ignored) {
                    serial = "";
                }
            }
        }
        StringBuilder key = new StringBuilder();
        key.append(vid).append(':').append(pid);
        if (!serial.isEmpty()) {
            key.append(':').append(serial);
        }
        if (totalCcidInterfaces > 1) {
            key.append(":if").append(ccidInterfaceIndex);
        }
        return key.toString();
    }

    public static String resolveReaderKey(UsbManager usb, UsbDevice device) {
        int ccidCount = 0;
        int firstCcidIdx = 0;
        if (device != null) {
            for (int i = 0; i < device.getInterfaceCount(); i++) {
                UsbInterface intf = device.getInterface(i);
                if (intf != null && intf.getInterfaceClass() == 11) {
                    if (ccidCount == 0) {
                        firstCcidIdx = intf.getId();
                    }
                    ccidCount++;
                }
            }
        }
        return resolveReaderKey(usb, device, firstCcidIdx, Math.max(1, ccidCount));
    }

    public static String buildLabel(UsbManager usb, UsbDevice device) {
        if (device == null) {
            return "USB CCID";
        }
        String product = "";
        try {
            product = device.getProductName();
        } catch (RuntimeException ignored) {
            product = "";
        }
        if (product != null && !product.trim().isEmpty()) {
            return product.trim();
        }
        return String.format(Locale.ROOT, "USB CCID %04X:%04X",
            device.getVendorId() & 0xFFFF, device.getProductId() & 0xFFFF);
    }

    private static String sanitizeKeyPart(String raw) {
        String trimmed = raw.trim();
        if (trimmed.isEmpty()) return "";
        StringBuilder sb = new StringBuilder(Math.min(64, trimmed.length()));
        for (int i = 0; i < trimmed.length() && sb.length() < 64; i++) {
            char c = trimmed.charAt(i);
            if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
                || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-') {
                sb.append(c);
            } else {
                sb.append('_');
            }
        }
        return sb.toString();
    }

    public GlobalDefaults getGlobalDefaults() {
        return readDefaults(store.snapshot());
    }

    public void setGlobalDefaults(GlobalDefaults defaults) {
        if (defaults == null) return;
        store.update(copy -> {
            JSONObject defObj = copy.optJSONObject("defaults");
            if (defObj == null) defObj = new JSONObject();
            defObj.put("auto_connect", defaults.defaultAutoConnect);
            defObj.put("preferred_mode", defaults.defaultPreferredMode.wire);
            defObj.put("auto_share_when_online", defaults.defaultAutoShareWhenOnline);
            copy.put("defaults", defObj);
            return true;
        });
    }

    public ReaderPref getReaderPref(String readerKey, String fallbackLabel) {
        JSONObject root = store.snapshot();
        GlobalDefaults defaults = readDefaults(root);
        JSONObject readers = root.optJSONObject("readers");
        JSONObject entry = readers == null ? null : readers.optJSONObject(readerKey);
        if (entry == null) {
            return new ReaderPref(readerKey, fallbackLabel == null ? readerKey : fallbackLabel,
                defaults.defaultAutoConnect, defaults.defaultPreferredMode, defaults.defaultAutoShareWhenOnline);
        }
        return ReaderPref.fromJson(readerKey, entry, defaults);
    }

    public Map<String, ReaderPref> allReaderPrefs() {
        JSONObject root = store.snapshot();
        GlobalDefaults defaults = readDefaults(root);
        JSONObject readers = root.optJSONObject("readers");
        if (readers == null) return Collections.emptyMap();
        Map<String, ReaderPref> out = new LinkedHashMap<>();
        for (Iterator<String> it = readers.keys(); it.hasNext(); ) {
            String k = it.next();
            out.put(k, ReaderPref.fromJson(k, readers.optJSONObject(k), defaults));
        }
        return Collections.unmodifiableMap(out);
    }

    public void saveReaderPref(ReaderPref pref) {
        if (pref == null || pref.readerKey.isEmpty()) return;
        store.update(copy -> {
            JSONObject readers = copy.optJSONObject("readers");
            if (readers == null) readers = new JSONObject();
            readers.put(pref.readerKey, pref.toJson());
            copy.put("readers", readers);
            return true;
        });
    }

    /**
     * Resolves the target ownership mode for a reader upon attach or policy evaluation.
     * - Logged out => always LOCAL_OWNED (never blocks offline workflows)
     * - preferredMode == LOCAL => LOCAL_OWNED
     * - preferredMode == REMOTE => REMOTE_SHARED (if logged in, else LOCAL_OWNED)
     * - preferredMode == AUTO => REMOTE_SHARED if loggedIn && autoShareWhenOnline, else LOCAL_OWNED
     */
    public TargetMode resolveTargetMode(String readerKey, boolean loggedInAndOnline) {
        ReaderPref pref = getReaderPref(readerKey, readerKey);
        return resolveTargetMode(pref, loggedInAndOnline);
    }

    public static TargetMode resolveTargetMode(ReaderPref pref, boolean loggedInAndOnline) {
        if (!loggedInAndOnline) {
            return TargetMode.LOCAL_OWNED;
        }
        if (pref == null) {
            return TargetMode.LOCAL_OWNED;
        }
        switch (pref.preferredMode) {
            case LOCAL:
                return TargetMode.LOCAL_OWNED;
            case REMOTE:
                return TargetMode.REMOTE_SHARED;
            case AUTO:
            default:
                return pref.autoShareWhenOnline ? TargetMode.REMOTE_SHARED : TargetMode.LOCAL_OWNED;
        }
    }

    private static GlobalDefaults readDefaults(JSONObject root) {
        JSONObject defObj = root.optJSONObject("defaults");
        if (defObj == null) {
            return new GlobalDefaults(true, PreferredMode.AUTO, false);
        }
        return new GlobalDefaults(
            defObj.optBoolean("auto_connect", true),
            PreferredMode.parse(defObj.optString("preferred_mode", "auto")),
            defObj.optBoolean("auto_share_when_online", false)
        );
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
