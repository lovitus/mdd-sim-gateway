package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Local offline eSIM manager over a LOCAL_OWNED USB CCID reader using euicc-go (libmddmobile.so).
 * Enforces EUICC_WRITE barrier against VoWiFi AKA and persists retained notifications in
 * LocalEsimNotificationStore (ESIM_FINAL).
 */
public final class LocalEsimController {
    public static final class EsimProfileItem {
        public final String iccid;
        public final String state;
        public final String nickname;
        public final String serviceProviderName;
        public final String profileName;

        public EsimProfileItem(String iccid, String state, String nickname,
                               String serviceProviderName, String profileName) {
            this.iccid = iccid == null ? "" : iccid;
            this.state = state == null ? "" : state;
            this.nickname = nickname == null ? "" : nickname;
            this.serviceProviderName = serviceProviderName == null ? "" : serviceProviderName;
            this.profileName = profileName == null ? "" : profileName;
        }

        public boolean isEnabled() {
            return "enabled".equalsIgnoreCase(state);
        }

        public String displayName() {
            if (!nickname.isEmpty()) return nickname;
            if (!profileName.isEmpty()) return profileName;
            if (!serviceProviderName.isEmpty()) return serviceProviderName;
            return iccid;
        }
    }

    public static final class InventorySnapshot {
        public final String readerKey;
        public final String eid;
        public final String defaultSmdp;
        public final long freeNvmBytes;
        public final List<EsimProfileItem> profiles;
        public final List<LocalEsimNotificationStore.RetainedNotification> notifications;
        public final List<LocalEsimNotificationStore.DownloadReceipt> receipts;

        public InventorySnapshot(String readerKey, String eid, String defaultSmdp, long freeNvmBytes,
                                 List<EsimProfileItem> profiles,
                                 List<LocalEsimNotificationStore.RetainedNotification> notifications,
                                 List<LocalEsimNotificationStore.DownloadReceipt> receipts) {
            this.readerKey = readerKey;
            this.eid = eid;
            this.defaultSmdp = defaultSmdp;
            this.freeNvmBytes = freeNvmBytes;
            this.profiles = Collections.unmodifiableList(profiles);
            this.notifications = Collections.unmodifiableList(notifications);
            this.receipts = Collections.unmodifiableList(receipts);
        }
    }

    public static final class DownloadResult {
        public final String iccid;
        public final String serviceProviderName;
        public final String profileName;

        public DownloadResult(String iccid, String serviceProviderName, String profileName) {
            this.iccid = iccid;
            this.serviceProviderName = serviceProviderName;
            this.profileName = profileName;
        }
    }

    public interface DownloadProgressListener {
        void onStage(String stage);
    }

    private final Context appContext;
    private final UsbReaderArbiter arbiter;
    private final UsbReaderArbiter.CoreBridgeClient bridge;
    private final LocalEsimNotificationStore notificationStore;
    private final Object runtimeLock = new Object();
    private final Object operationLock = new Object();

    private volatile String activeReaderKey = "";
    private volatile UsbReaderArbiter.ApduClass activeOperationApduClass = UsbReaderArbiter.ApduClass.READ_INFO;
    private volatile DownloadProgressListener progressListener;
    private long runtimeHandle;

    public LocalEsimController(Context context,
                               UsbReaderArbiter arbiter,
                               UsbReaderArbiter.CoreBridgeClient bridge,
                               LocalEsimNotificationStore notificationStore) {
        this.appContext = context == null ? null : context.getApplicationContext();
        this.arbiter = arbiter;
        this.bridge = bridge;
        this.notificationStore = notificationStore;
    }

    public LocalEsimNotificationStore notificationStore() {
        return notificationStore;
    }

    public void updateDnsServers() {
        long handle;
        synchronized (runtimeLock) {
            handle = runtimeHandle;
        }
        if (handle > 0 && appContext != null) {
            bridge.updateDnsServers(handle, MddCoreBridge.activeDnsServersJson(appContext));
        }
    }

    public void closeRuntime() {
        closeRuntimeForReader(null);
    }

    public void closeRuntimeForReader(String readerKey) {
        long old = 0;
        synchronized (runtimeLock) {
            if (runtimeHandle > 0 && (readerKey == null || readerKey.isEmpty() || readerKey.equals(activeReaderKey))) {
                old = runtimeHandle;
                runtimeHandle = 0;
                activeReaderKey = "";
            }
        }
        if (old > 0) {
            bridge.destroyRuntime(old);
        }
    }

    public InventorySnapshot loadInventory(String readerKey) throws Exception {
        synchronized (operationLock) {
            long handle = ensureRuntime(readerKey);
            activeOperationApduClass = UsbReaderArbiter.ApduClass.READ_INFO;
            JSONObject inv = parseOkJson(bridge.esimListProfiles(handle), "Unable to read local eSIM profiles");
            String eid = inv.optString("eid");
            String defaultSmdp = inv.optString("default_smdp");
            long freeNvm = inv.optLong("free_nvm_bytes", 0L);

            List<EsimProfileItem> profiles = new ArrayList<>();
            JSONArray arr = inv.optJSONArray("profiles");
            if (arr != null) {
                for (int i = 0; i < arr.length(); i++) {
                    JSONObject p = arr.optJSONObject(i);
                    if (p == null) continue;
                    profiles.add(new EsimProfileItem(
                        p.optString("iccid"),
                        p.optString("state"),
                        p.optString("nickname"),
                        p.optString("service_provider_name"),
                        p.optString("profile_name")
                    ));
                }
            }

            // Also sync card notifications into LocalEsimNotificationStore
            try {
                JSONObject notifResp = parseOkJson(bridge.esimListNotifications(handle), "Unable to list eSIM notifications");
                JSONArray cardNotifs = notifResp.optJSONArray("notifications");
                if (cardNotifs != null) {
                    long now = System.currentTimeMillis();
                    for (int i = 0; i < cardNotifs.length(); i++) {
                        JSONObject n = cardNotifs.optJSONObject(i);
                        if (n == null) continue;
                        notificationStore.upsertNotification(new LocalEsimNotificationStore.RetainedNotification(
                            eid,
                            n.optLong("sequence_number"),
                            n.optString("event"),
                            n.optString("iccid"),
                            n.optString("address"),
                            n.optString("pending_notification_b64"),
                            n.optString("pending_notification_json"),
                            now,
                            0,
                            ""
                        ));
                    }
                }
            } catch (Exception ignored) {
            }

            return new InventorySnapshot(
                readerKey,
                eid,
                defaultSmdp,
                freeNvm,
                profiles,
                mergeNotifications(eid),
                notificationStore.listReceipts()
            );
        }
    }

    public void setProfileEnabled(String readerKey, String iccid, boolean enabled) throws Exception {
        synchronized (operationLock) {
            long handle = ensureRuntime(readerKey);
            try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(readerKey, "esim-state", 45000L)) {
                activeOperationApduClass = UsbReaderArbiter.ApduClass.EUICC_WRITE;
                try {
                    parseOkJson(bridge.esimSetProfileState(handle, iccid, enabled),
                        enabled ? "Failed to enable eSIM profile" : "Failed to disable eSIM profile");
                } finally {
                    activeOperationApduClass = UsbReaderArbiter.ApduClass.READ_INFO;
                }
            }
        }
    }

    public LocalEsimNotificationStore.RetainedNotification deleteProfile(String readerKey, String iccid, String knownEid) throws Exception {
        synchronized (operationLock) {
            long handle = ensureRuntime(readerKey);
            try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(readerKey, "esim-delete", 60000L)) {
                activeOperationApduClass = UsbReaderArbiter.ApduClass.EUICC_WRITE;
                try {
                    JSONObject res = parseOkJson(bridge.esimDeleteProfile(handle, iccid), "Failed to physically delete eSIM profile");
                    JSONObject n = res.optJSONObject("notification");
                    if (n != null) {
                        LocalEsimNotificationStore.RetainedNotification retained =
                            new LocalEsimNotificationStore.RetainedNotification(
                                knownEid == null ? "" : knownEid,
                                n.optLong("sequence_number"),
                                n.optString("event", "delete"),
                                n.optString("iccid", iccid),
                                n.optString("address"),
                                n.optString("pending_notification_b64"),
                                n.optString("pending_notification_json"),
                                System.currentTimeMillis(),
                                0,
                                ""
                            );
                        notificationStore.upsertNotification(retained);
                        return retained;
                    }
                    return null;
                } finally {
                    activeOperationApduClass = UsbReaderArbiter.ApduClass.READ_INFO;
                }
            }
        }
    }

    public DownloadResult downloadProfile(String readerKey, String knownEid, String activationCode,
                                          String optionalImei, String confirmationCode,
                                          DownloadProgressListener listener) throws Exception {
        String ac = activationCode == null ? "" : activationCode.trim();
        if (ac.isEmpty()) {
            throw new IllegalArgumentException("Activation code is required");
        }
        String imei = optionalImei == null ? "" : optionalImei.trim();
        if (!imei.isEmpty() && !imei.matches("[0-9]{15}")) {
            throw new IllegalArgumentException("IMEI must be empty or 15 digits");
        }

        synchronized (operationLock) {
            long handle = ensureRuntime(readerKey);
            updateDnsServers();

            JSONObject req = new JSONObject();
            req.put("activation_code", ac);
            if (!imei.isEmpty()) req.put("imei", imei);
            if (confirmationCode != null && !confirmationCode.trim().isEmpty()) {
                req.put("confirmation_code", confirmationCode.trim());
            }

            progressListener = listener;
            try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(readerKey, "esim-download", 130000L)) {
                activeOperationApduClass = UsbReaderArbiter.ApduClass.EUICC_WRITE;
                try {
                    JSONObject res = parseOkJson(bridge.esimDownloadProfile(handle, req.toString()), "Failed to download eSIM profile");
                    DownloadResult out = new DownloadResult(
                        res.optString("iccid"),
                        res.optString("service_provider_name"),
                        res.optString("profile_name")
                    );
                    notificationStore.recordDownload(new LocalEsimNotificationStore.DownloadReceipt(
                        knownEid == null ? "" : knownEid,
                        out.iccid,
                        out.serviceProviderName,
                        out.profileName,
                        extractSmdpHost(ac),
                        System.currentTimeMillis()
                    ));
                    return out;
                } finally {
                    activeOperationApduClass = UsbReaderArbiter.ApduClass.READ_INFO;
                    progressListener = null;
                }
            }
        }
    }

    public void replayNotification(String readerKey, LocalEsimNotificationStore.RetainedNotification item) throws Exception {
        if (item == null) throw new IllegalArgumentException("Notification missing");
        synchronized (operationLock) {
            long handle = ensureRuntime(readerKey);
            updateDnsServers();

            JSONObject req = new JSONObject();
            req.put("sequence_number", item.sequenceNumber);
            req.put("event", item.event);
            req.put("iccid", item.iccid);
            req.put("address", item.address);
            if (!item.pendingNotificationB64.isEmpty()) {
                req.put("pending_notification_b64", item.pendingNotificationB64);
            }
            if (!item.pendingNotificationJson.isEmpty()) {
                req.put("pending_notification_json", item.pendingNotificationJson);
            }

            if (readerKey != null && !readerKey.isEmpty()
                    && arbiter.snapshot(readerKey) != null
                    && arbiter.snapshot(readerKey).state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(readerKey, "esim-replay", 65000L)) {
                    activeOperationApduClass = UsbReaderArbiter.ApduClass.EUICC_WRITE;
                    try {
                        performReplay(handle, item, req);
                    } finally {
                        activeOperationApduClass = UsbReaderArbiter.ApduClass.READ_INFO;
                    }
                }
            } else {
                // Replay using retained offline payload when card is not attached
                performReplay(handle, item, req);
            }
        }
    }

    private void performReplay(long handle, LocalEsimNotificationStore.RetainedNotification item, JSONObject req) throws Exception {
        try {
            JSONObject res = parseOkJson(bridge.esimReplayNotification(handle, req.toString()), "Notification replay rejected");
            if (res.optBoolean("acknowledged")) {
                notificationStore.removeNotification(item.eid, item.sequenceNumber);
            } else {
                throw new IOException("Notification replay was not acknowledged");
            }
        } catch (Exception failure) {
            notificationStore.recordReplayError(item.eid, item.sequenceNumber,
                failure.getMessage() == null ? "Replay failed" : failure.getMessage());
            throw failure;
        }
    }

    public void removeNotification(String readerKey, String eid, long sequenceNumber) throws Exception {
        synchronized (operationLock) {
            if (readerKey != null && !readerKey.isEmpty()) {
                UsbReaderArbiter.ReaderSnapshot snap = arbiter.snapshot(readerKey);
                if (snap != null && snap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                    long handle = ensureRuntime(readerKey);
                    try (UsbReaderArbiter.BarrierLease ignored = arbiter.beginEuiccWriteBarrier(readerKey, "esim-notif-remove", 35000L)) {
                        activeOperationApduClass = UsbReaderArbiter.ApduClass.EUICC_WRITE;
                        try {
                            parseOkJson(bridge.esimRemoveNotification(handle, sequenceNumber), "Failed to remove eSIM notification");
                        } finally {
                            activeOperationApduClass = UsbReaderArbiter.ApduClass.READ_INFO;
                        }
                    }
                }
            }
            notificationStore.removeNotification(eid, sequenceNumber);
        }
    }

    private List<LocalEsimNotificationStore.RetainedNotification> mergeNotifications(String eid) {
        Map<String, LocalEsimNotificationStore.RetainedNotification> dedup = new LinkedHashMap<>();
        for (LocalEsimNotificationStore.RetainedNotification n : notificationStore.listNotifications(eid)) {
            dedup.put(n.eid + ":" + n.sequenceNumber, n);
        }
        return new ArrayList<>(dedup.values());
    }

    private long ensureRuntime(String readerKey) throws Exception {
        synchronized (runtimeLock) {
            if (runtimeHandle > 0 && (readerKey == null || readerKey.isEmpty() || readerKey.equals(activeReaderKey))) {
                return runtimeHandle;
            }
            if (runtimeHandle > 0) {
                bridge.destroyRuntime(runtimeHandle);
                runtimeHandle = 0;
            }
            activeReaderKey = readerKey == null ? "" : readerKey;
            final String boundReader = activeReaderKey;
            MddCoreBridge.ApduCallbacks apdu = command -> {
                if (boundReader.isEmpty()) {
                    throw new IOException("No LOCAL_OWNED USB reader active");
                }
                return arbiter.transmitLocalApdu(boundReader, "local-esim", activeOperationApduClass, command);
            };
            MddCoreBridge.AudioCallbacks audio = new MddCoreBridge.AudioCallbacks() {
                @Override public void onAudioFormat(int sampleRate, int channels) {}
                @Override public void onDownlinkPcm(byte[] pcm) {}
            };
            MddCoreBridge.EventCallbacks events = eventJson -> {
                if (eventJson == null) return;
                try {
                    JSONObject ev = new JSONObject(eventJson);
                    if ("esim_download_progress".equals(ev.optString("kind"))) {
                        DownloadProgressListener l = progressListener;
                        if (l != null) {
                            l.onStage(ev.optString("stage"));
                        }
                    }
                } catch (JSONException ignored) {
                }
            };
            MddCoreBridge.DnsCallbacks dns = appContext != null ? MddCoreBridge.defaultDnsCallbacks(appContext) : host -> new String[0];
            String dnsJson = appContext != null ? MddCoreBridge.activeDnsServersJson(appContext) : "[]";
            long h = bridge.initRuntime(apdu, audio, events, dns, dnsJson);
            if (h <= 0) {
                throw new IOException("Failed to initialize local eSIM runtime");
            }
            runtimeHandle = h;
            return h;
        }
    }

    private static JSONObject parseOkJson(String raw, String fallbackError) throws Exception {
        if (raw == null || raw.trim().isEmpty()) {
            throw new IOException(fallbackError);
        }
        JSONObject obj = new JSONObject(raw);
        if (obj.has("ok") && !obj.optBoolean("ok", true)) {
            throw new IOException(obj.optString("error", fallbackError));
        }
        return obj;
    }

    private static String extractSmdpHost(String ac) {
        String[] parts = ac.split("\\$");
        if (parts.length >= 2 && "LPA:1".equalsIgnoreCase(parts[0])) {
            return parts[1];
        }
        return "";
    }
}
