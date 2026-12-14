package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.CopyOnWriteArrayList;

/**
 * Offline local VoWiFi & SIP SMS controller over a LOCAL_OWNED USB CCID reader
 * backed by libmddmobile.so (providers/vowifi-go).
 */
public final class LocalVowifiController {
    public enum RegistrationState {
        STOPPED,
        REGISTERING,
        REGISTERED,
        FAILED
    }

    public static final class Overrides {
        public final String epdgAddress;
        public final String pcscf;
        public final String imsApn;
        public final String pani;
        public final String codec;
        public final boolean autoRegisterOnLocal;
        public final String idrMode;
        public final String pdnFamily;
        public final String sipNetwork;
        public final String userAgent;
        public final boolean userEqualsPhone;
        public final String presetId;

        public Overrides(String epdgAddress, String pcscf, String imsApn,
                         String pani, String codec, boolean autoRegisterOnLocal) {
            this(epdgAddress, pcscf, imsApn, pani, codec, autoRegisterOnLocal,
                "", "auto", "tcp", "", false, "auto");
        }

        public Overrides(String epdgAddress, String pcscf, String imsApn,
                         String pani, String codec, boolean autoRegisterOnLocal,
                         String idrMode, String pdnFamily, String sipNetwork,
                         String userAgent, boolean userEqualsPhone, String presetId) {
            this.epdgAddress = epdgAddress == null ? "" : epdgAddress.trim();
            this.pcscf = pcscf == null ? "" : pcscf.trim();
            this.imsApn = imsApn == null ? "" : imsApn.trim();
            this.pani = pani == null ? "" : pani.trim();
            this.codec = normalizeCodec(codec);
            this.autoRegisterOnLocal = autoRegisterOnLocal;
            this.idrMode = normalizeIdrMode(idrMode);
            this.pdnFamily = normalizePdnFamily(pdnFamily);
            this.sipNetwork = normalizeSipNetwork(sipNetwork);
            this.userAgent = userAgent == null ? "" : userAgent.trim();
            this.userEqualsPhone = userEqualsPhone;
            this.presetId = (presetId == null || presetId.trim().isEmpty()) ? "auto" : presetId.trim();
        }

        private static String normalizeCodec(String raw) {
            if (raw == null || raw.trim().isEmpty()) return "AMR";
            String v = raw.trim().toUpperCase(java.util.Locale.ROOT);
            if ("AMR-NB".equals(v)) return "AMR";
            if ("AMR-WB".equals(v) || "PCMU".equals(v) || "PCMA".equals(v) || "AMR".equals(v)) {
                return v;
            }
            return "AMR";
        }

        private static String normalizeIdrMode(String raw) {
            if (raw == null) return "";
            String v = raw.trim().toLowerCase(java.util.Locale.ROOT);
            if ("apn".equals(v) || "fqdn".equals(v)) return v;
            return "";
        }

        private static String normalizePdnFamily(String raw) {
            if (raw == null) return "auto";
            String v = raw.trim().toLowerCase(java.util.Locale.ROOT);
            if ("v4".equals(v) || "v6".equals(v) || "dual".equals(v) || "auto".equals(v)) return v;
            return "auto";
        }

        private static String normalizeSipNetwork(String raw) {
            if (raw == null) return "tcp";
            String v = raw.trim().toLowerCase(java.util.Locale.ROOT);
            if ("udp".equals(v) || "tcp".equals(v)) return v;
            return "tcp";
        }

        public static Overrides defaults() {
            return new Overrides("", "", "", "", "AMR", false);
        }

        JSONObject toJson() throws JSONException {
            JSONObject obj = new JSONObject();
            obj.put("epdg_address", epdgAddress);
            obj.put("pcscf", pcscf);
            obj.put("ims_apn", imsApn);
            obj.put("access_network_info", pani);
            obj.put("codec", codec);
            obj.put("auto_register_local", autoRegisterOnLocal);
            obj.put("idr_mode", idrMode);
            obj.put("pdn_family", pdnFamily);
            obj.put("sip_network", sipNetwork);
            obj.put("user_agent", userAgent);
            obj.put("user_equals_phone", userEqualsPhone);
            obj.put("preset_id", presetId);
            return obj;
        }

        static Overrides fromJson(JSONObject obj) {
            if (obj == null) return defaults();
            return new Overrides(
                obj.optString("epdg_address"),
                obj.optString("pcscf"),
                obj.optString("ims_apn"),
                obj.optString("access_network_info"),
                obj.optString("codec", "AMR"),
                obj.optBoolean("auto_register_local", false),
                obj.optString("idr_mode"),
                obj.optString("pdn_family", "auto"),
                obj.optString("sip_network", "tcp"),
                obj.optString("user_agent"),
                obj.optBoolean("user_equals_phone", false),
                obj.optString("preset_id", "auto")
            );
        }
    }

    public static final class SimIdentity {
        public final String iccid;
        public final String imsi;
        public final String mcc;
        public final String mnc;
        public final String msisdn;
        public final String epdgFqdn;
        public final boolean pinRequired;
        public final String errorCode;
        public final String efSpn;
        public final String efGid1;
        public final String efGid2;
        public final String carrierProfile;

        public SimIdentity(String iccid, String imsi, String mcc, String mnc,
                           String msisdn, String epdgFqdn, boolean pinRequired, String errorCode) {
            this(iccid, imsi, mcc, mnc, msisdn, epdgFqdn, pinRequired, errorCode, "", "", "", "");
        }

        public SimIdentity(String iccid, String imsi, String mcc, String mnc,
                           String msisdn, String epdgFqdn, boolean pinRequired, String errorCode,
                           String efSpn, String efGid1, String efGid2, String carrierProfile) {
            this.iccid = iccid == null ? "" : iccid;
            this.imsi = imsi == null ? "" : imsi;
            this.mcc = mcc == null ? "" : mcc;
            this.mnc = mnc == null ? "" : mnc;
            this.msisdn = msisdn == null ? "" : msisdn;
            this.epdgFqdn = epdgFqdn == null ? "" : epdgFqdn;
            this.pinRequired = pinRequired;
            this.errorCode = errorCode == null ? "" : errorCode;
            this.efSpn = efSpn == null ? "" : efSpn;
            this.efGid1 = efGid1 == null ? "" : efGid1;
            this.efGid2 = efGid2 == null ? "" : efGid2;
            this.carrierProfile = carrierProfile == null ? "" : carrierProfile;
        }

        static SimIdentity fromJson(JSONObject obj) {
            if (obj == null) return new SimIdentity("", "", "", "", "", "", false, "");
            return new SimIdentity(
                obj.optString("iccid"),
                obj.optString("imsi"),
                obj.optString("mcc"),
                obj.optString("mnc"),
                obj.optString("msisdn"),
                obj.optString("epdg_fqdn"),
                obj.optBoolean("pin_required"),
                obj.optString("error_code"),
                obj.optString("ef_spn"),
                obj.optString("ef_gid1"),
                obj.optString("ef_gid2"),
                obj.optString("carrier_profile")
            );
        }
    }

    public static final class ActiveCall {
        public final String callId;
        public final String peer;
        public final String direction; // "out" | "in"
        public final String phase;     // "DIALING" | "ACTIVE" | "ENDING"
        public final long startedAtMs;

        public ActiveCall(String callId, String peer, String direction, String phase, long startedAtMs) {
            this.callId = callId;
            this.peer = peer;
            this.direction = direction;
            this.phase = phase;
            this.startedAtMs = startedAtMs;
        }
    }

    public static final class IncomingCall {
        public final String callId;
        public final String caller;
        public final long observedAtMs;

        public IncomingCall(String callId, String caller, long observedAtMs) {
            this.callId = callId;
            this.caller = caller;
            this.observedAtMs = observedAtMs;
        }
    }

    public static final class LocalCallRecord {
        public final String callId;
        public final String peer;
        public final String direction;
        public final String status;
        public final String cardId;
        public final long startedAtMs;

        public LocalCallRecord(String callId, String peer, String direction, String status, String cardId, long startedAtMs) {
            this.callId = callId;
            this.peer = peer;
            this.direction = direction;
            this.status = status;
            this.cardId = cardId;
            this.startedAtMs = startedAtMs;
        }
    }

    public static final class LocalSmsRecord {
        public final String messageId;
        public final String kind; // "received" | "submitted"
        public final String peer;
        public final String body;
        public final String state; // "received" | "submitted" | "delivered" | "failed"
        public final String cardId;
        public final long observedAtMs;

        public LocalSmsRecord(String messageId, String kind, String peer, String body,
                              String state, String cardId, long observedAtMs) {
            this.messageId = messageId;
            this.kind = kind;
            this.peer = peer;
            this.body = body;
            this.state = state;
            this.cardId = cardId;
            this.observedAtMs = observedAtMs;
        }
    }

    public static final class State {
        public final String readerKey;
        public final RegistrationState registrationState;
        public final String statusCode;
        public final String failedLayer;
        public final String failureDetail;
        public final boolean tunnelReady;
        public final boolean imsRegistered;
        public final boolean voiceAvailable;
        public final boolean messagingAvailable;
        public final String localIp;
        public final String epdgAddress;
        public final SimIdentity simIdentity;
        public final ActiveCall activeCall;
        public final IncomingCall pendingIncoming;
        public final boolean audioMuted;
        public final LocalAudioBridge.AudioRoute audioRoute;
        public final List<LocalCallRecord> callHistory;
        public final List<LocalSmsRecord> smsMessages;
        public final String activeProxyName;

        State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
              String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
              boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
              ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
              LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
              List<LocalSmsRecord> smsMessages, String activeProxyName) {
            this.readerKey = readerKey;
            this.registrationState = registrationState;
            this.statusCode = statusCode;
            this.failedLayer = failedLayer;
            this.failureDetail = failureDetail;
            this.tunnelReady = tunnelReady;
            this.imsRegistered = imsRegistered;
            this.voiceAvailable = voiceAvailable;
            this.messagingAvailable = messagingAvailable;
            this.localIp = localIp;
            this.epdgAddress = epdgAddress;
            this.simIdentity = simIdentity;
            this.activeCall = activeCall;
            this.pendingIncoming = pendingIncoming;
            this.audioMuted = audioMuted;
            this.audioRoute = audioRoute;
            this.callHistory = Collections.unmodifiableList(callHistory);
            this.smsMessages = Collections.unmodifiableList(smsMessages);
            this.activeProxyName = activeProxyName == null ? "" : activeProxyName;
        }
    }

    public interface Listener {
        void onLocalVowifiChanged(State state);
    }

    private final Context appContext;
    private final UsbReaderArbiter arbiter;
    private final UsbReaderArbiter.CoreBridgeClient bridge;
    private final boolean hardwareAudioEnabled;
    private final Object stateLock = new Object();
    private final Object callOpLock = new Object();
    private final Object runtimeOpLock = new Object();
    private final CopyOnWriteArrayList<Listener> listeners = new CopyOnWriteArrayList<>();

    private final List<LocalCallRecord> callHistory = new ArrayList<>();
    private final List<LocalSmsRecord> smsMessages = new ArrayList<>();

    private String readerKey = "";
    private long runtimeHandle;
    private LocalAudioBridge audioBridge;
    private RegistrationState regState = RegistrationState.STOPPED;
    private String statusCode = "stopped";
    private String failedLayer = "";
    private String failureDetail = "";
    private boolean tunnelReady;
    private boolean imsRegistered;
    private boolean voiceAvailable;
    private boolean messagingAvailable;
    private String localIp = "";
    private String epdgAddress = "";
    private String activeProxyName = "";
    private SimIdentity simIdentity = new SimIdentity("", "", "", "", "", "", false, "");
    private ActiveCall activeCall;
    private IncomingCall pendingIncoming;

    private Overrides overrides = Overrides.defaults();
    private String lastOverridesEncoded = "";
    private final File overridesFile;
    private final LocalHistoryStore historyStore;
    private final LocalProxyPoolStore proxyPoolStore;
    private volatile java.util.function.BooleanSupplier externalCallBusyCheck;
    private boolean callOperationInFlight;

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled) {
        this(context, arbiter, bridge, hardwareAudioEnabled, null);
    }

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled,
                                 LocalHistoryStore customHistoryStore) {
        this(context, arbiter, bridge, hardwareAudioEnabled, customHistoryStore, null);
    }

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled,
                                 LocalHistoryStore customHistoryStore,
                                 LocalProxyPoolStore customProxyPoolStore) {
        this.appContext = context == null ? null : context.getApplicationContext();
        this.arbiter = arbiter;
        this.bridge = bridge;
        this.hardwareAudioEnabled = hardwareAudioEnabled;
        this.overridesFile = this.appContext == null ? null
            : new File(this.appContext.getNoBackupFilesDir(), "local-vowifi-overrides-v1.json");
        this.historyStore = customHistoryStore != null ? customHistoryStore
            : (this.appContext == null ? LocalHistoryStore.inMemory() : new LocalHistoryStore(this.appContext));
        this.proxyPoolStore = customProxyPoolStore != null ? customProxyPoolStore
            : (this.appContext == null ? LocalProxyPoolStore.inMemory() : new LocalProxyPoolStore(this.appContext));
        loadOverrides();
        loadHistory();
    }

    public LocalProxyPoolStore proxyPool() {
        return proxyPoolStore;
    }

    public JSONObject testProxyProfile(LocalProxyPoolStore.ProxyProfile profile, boolean checkExit) throws Exception {
        if (bridge == null) throw new IOException("Native core bridge unavailable");
        if (profile == null) throw new IOException("Proxy profile is empty");
        LocalProxyPoolStore.validateProfileBasic(profile);
        long handle;
        synchronized (stateLock) {
            handle = runtimeHandle;
        }
        JSONObject req = new JSONObject();
        req.put("profile", profile.toClientProxyJson());
        req.put("check_exit", checkExit);
        if (appContext != null) {
            req.put("dns_servers", new JSONArray(MddCoreBridge.activeDnsServersJson(appContext)));
        }
        String raw = bridge.proxyTest(handle, req.toString());
        return parseJson(raw, "Proxy probe failed");
    }

    public void addListener(Listener listener) {
        if (listener != null) listeners.addIfAbsent(listener);
    }

    public void removeListener(Listener listener) {
        listeners.remove(listener);
    }

    public Overrides getOverrides() {
        synchronized (stateLock) {
            return overrides;
        }
    }

    public void saveOverrides(Overrides next) {
        if (next == null) return;
        synchronized (stateLock) {
            try {
                String encoded = next.toJson().toString();
                this.overrides = next;
                if (overridesFile == null || encoded.equals(lastOverridesEncoded)) {
                    return; // Zero idle disk writes
                }
                File parent = overridesFile.getParentFile();
                if (parent != null && !parent.exists()) {
                    //noinspection ResultOfMethodCallIgnored
                    parent.mkdirs();
                }
                try (FileOutputStream fos = new FileOutputStream(overridesFile)) {
                    fos.write(encoded.getBytes(StandardCharsets.UTF_8));
                    fos.getFD().sync();
                }
                lastOverridesEncoded = encoded;
            } catch (Exception ignored) {
            }
        }
        notifyListeners();
    }

    private void loadOverrides() {
        if (overridesFile == null || !overridesFile.exists()) return;
        try (FileInputStream in = new FileInputStream(overridesFile);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[2048];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > 64 * 1024) return;
                out.write(buf, 0, n);
            }
            String raw = new String(out.toByteArray(), StandardCharsets.UTF_8);
            overrides = Overrides.fromJson(new JSONObject(raw));
            lastOverridesEncoded = raw;
        } catch (Exception ignored) {
        }
    }

    private void loadHistory() {
        List<LocalCallRecord> calls = historyStore.loadCalls();
        List<LocalSmsRecord> sms = historyStore.loadSms();
        synchronized (stateLock) {
            callHistory.clear();
            callHistory.addAll(calls);
            smsMessages.clear();
            smsMessages.addAll(sms);
        }
    }

    private void persistHistory(List<LocalCallRecord> callsSnap, List<LocalSmsRecord> smsSnap) {
        if (callsSnap == null && smsSnap == null) return;
        historyStore.saveHistory(callsSnap, smsSnap);
    }

    public String resolveCarrierCompatJson(JSONObject config) {
        if (bridge == null) return "{\"ok\":false}";
        return bridge.vowifiResolveCarrierCompat(config == null ? "{}" : config.toString());
    }

    public State state() {
        synchronized (stateLock) {
            boolean muted = audioBridge != null && audioBridge.isMuted();
            LocalAudioBridge.AudioRoute route = audioBridge == null
                ? LocalAudioBridge.AudioRoute.EARPIECE : audioBridge.getAudioRoute();
            return new State(
                readerKey, regState, statusCode, failedLayer, failureDetail,
                tunnelReady, imsRegistered, voiceAvailable, messagingAvailable,
                localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                muted, route, new ArrayList<>(callHistory), new ArrayList<>(smsMessages),
                activeProxyName
            );
        }
    }

    public void setExternalCallBusyCheck(java.util.function.BooleanSupplier check) {
        this.externalCallBusyCheck = check;
    }

    private boolean isExternalCallBusy() {
        java.util.function.BooleanSupplier check = externalCallBusyCheck;
        return check != null && check.getAsBoolean();
    }

    public boolean hasActiveCall() {
        synchronized (stateLock) {
            return activeCall != null || pendingIncoming != null || callOperationInFlight;
        }
    }

    public boolean isCallActiveForReader(String key) {
        synchronized (stateLock) {
            return key != null && key.equals(readerKey) && (activeCall != null || callOperationInFlight);
        }
    }

    public void updateDnsServers() {
        long handle;
        synchronized (stateLock) {
            handle = runtimeHandle;
        }
        if (handle > 0 && appContext != null) {
            bridge.updateDnsServers(handle, MddCoreBridge.activeDnsServersJson(appContext));
        }
    }

    public SimIdentity readSimIdentity(String key) throws Exception {
        long handle = ensureRuntime(key);
        String raw = bridge.simReadIdentity(handle);
        if (raw == null || raw.isEmpty()) throw new IOException("Empty SIM identity response");
        JSONObject obj = new JSONObject(raw);
        if (obj.has("ok") && !obj.optBoolean("ok", true)) {
            throw new IOException(obj.optString("error", "Failed to read local SIM identity"));
        }
        SimIdentity parsed = SimIdentity.fromJson(obj);
        synchronized (stateLock) {
            simIdentity = parsed;
        }
        notifyListeners();
        return parsed;
    }

    public State register(String key, Overrides customOverrides) throws Exception {
        if (customOverrides != null) {
            saveOverrides(customOverrides);
        }
        long handle = ensureRuntime(key);
        updateDnsServers();

        synchronized (stateLock) {
            regState = RegistrationState.REGISTERING;
            statusCode = "registering";
            failedLayer = "";
            failureDetail = "";
        }
        notifyListeners();

        Overrides ov;
        SimIdentity sim;
        synchronized (stateLock) {
            ov = overrides;
            sim = simIdentity;
        }
        if (sim.iccid.isEmpty()) {
            try {
                sim = readSimIdentity(key);
            } catch (Exception ignored) {
                // Fall back to Go-side EF readback during VoWiFiRegister if pre-read fails.
            }
        }
        LocalProxyPoolStore.ResolvedRoute localRoute;
        try {
            localRoute = proxyPoolStore.resolveForCard(sim.iccid, "");
        } catch (Exception routeErr) {
            synchronized (stateLock) {
                regState = RegistrationState.FAILED;
                statusCode = "proxy_binding_invalid";
                failedLayer = "proxy";
                failureDetail = routeErr.getMessage() == null ? "Invalid local proxy binding" : routeErr.getMessage();
                activeProxyName = "";
            }
            notifyListeners();
            throw routeErr;
        }
        synchronized (stateLock) {
            activeProxyName = localRoute.isDirect() ? "" : localRoute.profile.name;
        }
        notifyListeners();

        JSONObject cfg = new JSONObject();
        cfg.put("line_id", "local:" + key);
        cfg.put("device_id", "android-local");
        cfg.put("codec", ov.codec);
        if (!localRoute.effectiveImei.isEmpty()) cfg.put("imei", localRoute.effectiveImei);
        if (!localRoute.isDirect() && localRoute.profile != null) {
            cfg.put("proxy_profile", localRoute.profile.toClientProxyJson());
        }
        if (!sim.iccid.isEmpty()) cfg.put("iccid", sim.iccid);
        if (!sim.imsi.isEmpty()) cfg.put("imsi", sim.imsi);
        if (!sim.mcc.isEmpty()) cfg.put("mcc", sim.mcc);
        if (!sim.mnc.isEmpty()) cfg.put("mnc", sim.mnc);
        if (!sim.mcc.isEmpty() && !sim.mnc.isEmpty()) cfg.put("hplmn", sim.mcc + sim.mnc);
        if (!sim.efSpn.isEmpty()) cfg.put("ef_spn", sim.efSpn);
        if (!sim.efGid1.isEmpty()) cfg.put("ef_gid1", sim.efGid1);
        if (!sim.efGid2.isEmpty()) cfg.put("ef_gid2", sim.efGid2);
        if (!ov.epdgAddress.isEmpty()) cfg.put("epdg_address", ov.epdgAddress);
        if (!ov.pcscf.isEmpty()) {
            JSONArray pcscfArr = new JSONArray();
            for (String p : ov.pcscf.split(",")) {
                String trimmed = p.trim();
                if (!trimmed.isEmpty()) pcscfArr.put(trimmed);
            }
            cfg.put("pcscf", pcscfArr);
        }
        if (!ov.imsApn.isEmpty()) cfg.put("ims_apn", ov.imsApn);
        if (!ov.pani.isEmpty()) cfg.put("access_network_info", ov.pani);
        if (!ov.idrMode.isEmpty()) cfg.put("idr_mode", ov.idrMode);
        if (!ov.pdnFamily.isEmpty() && !"auto".equals(ov.pdnFamily)) cfg.put("pdn_family", ov.pdnFamily);
        if (!ov.sipNetwork.isEmpty()) cfg.put("sip_network", ov.sipNetwork);
        if (!ov.userAgent.isEmpty()) cfg.put("user_agent", ov.userAgent);
        if (ov.userEqualsPhone) cfg.put("user_equals_phone", true);
        if (appContext != null) {
            cfg.put("dns_servers", new JSONArray(MddCoreBridge.activeDnsServersJson(appContext)));
        }

        String raw = bridge.vowifiRegister(handle, cfg.toString());
        JSONObject resp = parseJson(raw, "Local VoWiFi registration failed");
        if (!resp.optBoolean("ok", false)) {
            String err = resp.optString("error", "Local VoWiFi registration failed");
            synchronized (stateLock) {
                regState = RegistrationState.FAILED;
                statusCode = "failed";
                failureDetail = err;
            }
            notifyListeners();
            throw new IOException(err);
        }
        applyStatusJson(resp.optJSONObject("status"));
        return state();
    }

    public void unregisterForReader(String key) {
        synchronized (stateLock) {
            if (key != null && !key.isEmpty() && !key.equals(readerKey)) {
                return;
            }
        }
        unregister();
    }

    public void unregister() {
        long oldHandle;
        LocalAudioBridge oldAudio;
        List<LocalCallRecord> callsSnap = null;
        List<LocalSmsRecord> smsSnap = null;
        synchronized (stateLock) {
            oldHandle = runtimeHandle;
            runtimeHandle = 0;
            oldAudio = audioBridge;
            audioBridge = null;
            if (activeCall != null) {
                recordCallHistoryLocked(activeCall.callId, activeCall.peer, activeCall.direction, "ended", activeCall.startedAtMs);
                callsSnap = new ArrayList<>(callHistory);
                smsSnap = new ArrayList<>(smsMessages);
            }
            activeCall = null;
            pendingIncoming = null;
            regState = RegistrationState.STOPPED;
            statusCode = "stopped";
            tunnelReady = false;
            imsRegistered = false;
            voiceAvailable = false;
            messagingAvailable = false;
            localIp = "";
            epdgAddress = "";
            activeProxyName = "";
            failedLayer = "";
            failureDetail = "";
        }
        if (oldAudio != null) {
            oldAudio.close();
        }
        if (oldHandle > 0) {
            try {
                bridge.vowifiUnregister(oldHandle);
            } catch (RuntimeException ignored) {
            }
            bridge.destroyRuntime(oldHandle);
        }
        persistHistory(callsSnap, smsSnap);
        notifyListeners();
    }

    public State refreshStatus() {
        long handle;
        synchronized (stateLock) {
            handle = runtimeHandle;
        }
        if (handle <= 0) return state();
        try {
            String raw = bridge.vowifiStatus(handle);
            if (raw != null && !raw.isEmpty()) {
                applyStatusJson(new JSONObject(raw));
            }
        } catch (Exception ignored) {
        }
        return state();
    }

    public ActiveCall dial(String callee) throws Exception {
        String target = normalizeDialTarget(callee);
        synchronized (callOpLock) {
            if (isExternalCallBusy()) {
                throw new IllegalStateException("Another call is currently active");
            }
            long handle;
            synchronized (stateLock) {
                if (activeCall != null || pendingIncoming != null || callOperationInFlight) {
                    throw new IllegalStateException("Local VoWiFi call is already active or ringing");
                }
                handle = runtimeHandle;
                if (handle <= 0 || !imsRegistered) {
                    throw new IllegalStateException("Local VoWiFi is not registered");
                }
                callOperationInFlight = true;
            }

            String callId = UUID.randomUUID().toString();
            try {
                startAudioBridgeLocked(handle);
                JSONObject resp = parseOkJson(bridge.vowifiDial(handle, callId, target), "Local VoWiFi dial failed");
                String confirmedId = resp.optString("call_id", callId);
                ActiveCall call = new ActiveCall(confirmedId, target, "out", "DIALING", System.currentTimeMillis());
                boolean stillRegistered;
                synchronized (stateLock) {
                    stillRegistered = runtimeHandle == handle && imsRegistered;
                    if (stillRegistered) {
                        activeCall = call;
                    }
                }
                if (!stillRegistered) {
                    try {
                        bridge.vowifiHangup(handle, confirmedId);
                    } catch (RuntimeException ignored) {
                    }
                    throw new IOException("Local VoWiFi unregistered during dial");
                }
                notifyListeners();
                return call;
            } catch (Exception failure) {
                closeAudioBridge();
                throw failure;
            } finally {
                synchronized (stateLock) {
                    callOperationInFlight = false;
                }
            }
        }
    }

    public void answer(String callId) throws Exception {
        synchronized (callOpLock) {
            if (isExternalCallBusy()) {
                throw new IllegalStateException("Another call is currently active");
            }
            long handle;
            String targetCallId;
            String peer;
            synchronized (stateLock) {
                if (activeCall != null || callOperationInFlight) {
                    throw new IllegalStateException("Local VoWiFi call is already active");
                }
                handle = runtimeHandle;
                if (handle <= 0) throw new IllegalStateException("Local VoWiFi is not registered");
                targetCallId = (callId == null || callId.isEmpty()) && pendingIncoming != null
                    ? pendingIncoming.callId : callId;
                if (targetCallId == null || targetCallId.isEmpty()) {
                    throw new IllegalStateException("No incoming local call to answer");
                }
                peer = pendingIncoming != null && targetCallId.equals(pendingIncoming.callId)
                    ? pendingIncoming.caller : "";
                callOperationInFlight = true;
            }

            try {
                startAudioBridgeLocked(handle);
                parseOkJson(bridge.vowifiAnswer(handle, targetCallId), "Failed to answer local call");
                boolean stillValid;
                synchronized (stateLock) {
                    stillValid = runtimeHandle == handle;
                    if (stillValid) {
                        pendingIncoming = null;
                        activeCall = new ActiveCall(targetCallId, peer, "in", "ACTIVE", System.currentTimeMillis());
                    }
                }
                if (!stillValid) {
                    try {
                        bridge.vowifiHangup(handle, targetCallId);
                    } catch (RuntimeException ignored) {
                    }
                    throw new IOException("Local VoWiFi unregistered during answer");
                }
                notifyListeners();
            } catch (Exception failure) {
                closeAudioBridge();
                throw failure;
            } finally {
                synchronized (stateLock) {
                    callOperationInFlight = false;
                }
            }
        }
    }

    public void reject(String callId) throws Exception {
        long handle;
        String targetCallId;
        String peer = "";
        synchronized (stateLock) {
            handle = runtimeHandle;
            if (handle <= 0) throw new IllegalStateException("Local VoWiFi is not registered");
            targetCallId = (callId == null || callId.isEmpty()) && pendingIncoming != null
                ? pendingIncoming.callId : callId;
            if (pendingIncoming != null && targetCallId.equals(pendingIncoming.callId)) {
                peer = pendingIncoming.caller;
            }
        }
        parseOkJson(bridge.vowifiReject(handle, targetCallId), "Failed to reject local call");
        List<LocalCallRecord> callsSnap = null;
        List<LocalSmsRecord> smsSnap = null;
        synchronized (stateLock) {
            if (pendingIncoming != null && targetCallId.equals(pendingIncoming.callId)) {
                recordCallHistoryLocked(targetCallId, peer, "in", "rejected", System.currentTimeMillis());
                pendingIncoming = null;
                callsSnap = new ArrayList<>(callHistory);
                smsSnap = new ArrayList<>(smsMessages);
            }
        }
        persistHistory(callsSnap, smsSnap);
        notifyListeners();
    }

    public void hangup() throws Exception {
        synchronized (callOpLock) {
            long handle;
            ActiveCall current;
            synchronized (stateLock) {
                handle = runtimeHandle;
                current = activeCall;
            }
            closeAudioBridge();
            if (handle > 0 && current != null) {
                try {
                    parseOkJson(bridge.vowifiHangup(handle, current.callId), "Failed to hang up local call");
                } finally {
                    List<LocalCallRecord> callsSnap = null;
                    List<LocalSmsRecord> smsSnap = null;
                    synchronized (stateLock) {
                        if (activeCall != null && activeCall.callId.equals(current.callId)) {
                            recordCallHistoryLocked(current.callId, current.peer, current.direction, "ended", current.startedAtMs);
                            activeCall = null;
                            callsSnap = new ArrayList<>(callHistory);
                            smsSnap = new ArrayList<>(smsMessages);
                        }
                    }
                    persistHistory(callsSnap, smsSnap);
                    notifyListeners();
                }
            }
        }
    }

    public void sendDtmf(String signal) throws Exception {
        if (signal == null || !signal.matches("[0-9*#A-D]")) {
            throw new IllegalArgumentException("Invalid DTMF digit");
        }
        long handle;
        ActiveCall current;
        synchronized (stateLock) {
            handle = runtimeHandle;
            current = activeCall;
        }
        if (handle <= 0 || current == null) {
            throw new IllegalStateException("No active local call");
        }
        parseOkJson(bridge.vowifiSendDtmf(handle, current.callId, signal, 160), "DTMF rejected");
    }

    public void toggleMute() {
        LocalAudioBridge ab;
        synchronized (stateLock) {
            ab = audioBridge;
        }
        if (ab != null) ab.toggleMute();
    }

    public void cycleAudioRoute() {
        LocalAudioBridge ab;
        synchronized (stateLock) {
            ab = audioBridge;
        }
        if (ab != null) ab.cycleAudioRoute();
    }

    public LocalSmsRecord sendSms(String recipient, String body) throws Exception {
        String target = normalizeDialTarget(recipient);
        if (body == null || body.trim().isEmpty() || body.length() > 4096) {
            throw new IllegalArgumentException("Message is empty or too large");
        }
        long handle;
        String cardId;
        synchronized (stateLock) {
            handle = runtimeHandle;
            cardId = simIdentity.iccid;
            if (handle <= 0 || !imsRegistered) {
                throw new IllegalStateException("Local VoWiFi is not registered");
            }
        }
        String messageId = UUID.randomUUID().toString();
        parseOkJson(bridge.vowifiSendSms(handle, messageId, target, body), "Local VoWiFi SMS failed");
        LocalSmsRecord record = new LocalSmsRecord(
            messageId, "submitted", target, body, "submitted", cardId, System.currentTimeMillis()
        );
        List<LocalCallRecord> callsSnap;
        List<LocalSmsRecord> smsSnap;
        synchronized (stateLock) {
            smsMessages.add(0, record);
            if (smsMessages.size() > LocalHistoryStore.MAX_SMS) smsMessages.remove(smsMessages.size() - 1);
            callsSnap = new ArrayList<>(callHistory);
            smsSnap = new ArrayList<>(smsMessages);
        }
        persistHistory(callsSnap, smsSnap);
        notifyListeners();
        return record;
    }

    public static String normalizeDialTarget(String raw) {
        if (raw == null) throw new IllegalArgumentException("Phone number is required");
        String v = raw.trim().replaceAll("[\\s().-]", "");
        if (v.startsWith("00")) {
            v = "+" + v.substring(2);
        }
        if (!v.matches("\\+[1-9][0-9]{5,14}|[0-9]{2,6}")) {
            throw new IllegalArgumentException("Use an international +number or 2-6 digit service code");
        }
        return v;
    }

    private long ensureRuntime(String key) throws Exception {
        if (key == null || key.isEmpty()) {
            throw new IllegalArgumentException("USB reader key required");
        }
        synchronized (runtimeOpLock) {
            long existing;
            synchronized (stateLock) {
                if (runtimeHandle > 0 && key.equals(readerKey)) {
                    return runtimeHandle;
                }
                existing = runtimeHandle;
            }
            if (existing > 0) {
                unregister();
            }
            final String boundReader = key;
            MddCoreBridge.ApduCallbacks apdu = cmd ->
                arbiter.transmitLocalApdu(boundReader, "local-vowifi", UsbReaderArbiter.ApduClass.VOWIFI_AUTH, cmd);
            MddCoreBridge.AudioCallbacks audioCb = new MddCoreBridge.AudioCallbacks() {
                @Override
                public void onAudioFormat(int sampleRate, int channels) {
                    LocalAudioBridge ab;
                    synchronized (stateLock) {
                        ab = audioBridge;
                    }
                    if (ab != null) ab.onAudioFormat(sampleRate, channels);
                }

                @Override
                public void onDownlinkPcm(byte[] pcm) {
                    LocalAudioBridge ab;
                    synchronized (stateLock) {
                        ab = audioBridge;
                    }
                    if (ab != null) ab.onDownlinkPcm(pcm);
                }
            };
            MddCoreBridge.EventCallbacks eventCb = this::onNativeEvent;
            MddCoreBridge.DnsCallbacks dns = appContext != null
                ? MddCoreBridge.defaultDnsCallbacks(appContext)
                : host -> new String[0];
            String dnsJson = appContext != null ? MddCoreBridge.activeDnsServersJson(appContext) : "[]";

            long handle = bridge.initRuntime(apdu, audioCb, eventCb, dns, dnsJson);
            if (handle <= 0) {
                throw new IOException("Unable to initialize local VoWiFi native runtime");
            }
            synchronized (stateLock) {
                readerKey = key;
                runtimeHandle = handle;
            }
            return handle;
        }
    }

    private void startAudioBridgeLocked(long handle) throws IOException {
        if (hardwareAudioEnabled && appContext != null
                && appContext.checkSelfPermission(android.Manifest.permission.RECORD_AUDIO)
                != android.content.pm.PackageManager.PERMISSION_GRANTED) {
            throw new SecurityException("Microphone permission required for local VoWiFi call");
        }
        LocalAudioBridge ab;
        synchronized (stateLock) {
            if (audioBridge != null) audioBridge.close();
            ab = new LocalAudioBridge(appContext, bridge, handle, hardwareAudioEnabled, this::notifyListeners);
            ab.setOnPermanentFocusLossListener(() -> {
                Thread t = new Thread(() -> {
                    try {
                        hangup();
                    } catch (Exception ignored) {
                    }
                }, "mdd-focus-hangup");
                t.setDaemon(true);
                t.start();
            });
            audioBridge = ab;
        }
        try {
            ab.start();
        } catch (IOException | RuntimeException failure) {
            closeAudioBridge();
            throw failure;
        }
    }

    private void closeAudioBridge() {
        LocalAudioBridge old;
        synchronized (stateLock) {
            old = audioBridge;
            audioBridge = null;
        }
        if (old != null) old.close();
    }

    private void onNativeEvent(String eventJson) {
        if (eventJson == null || eventJson.isEmpty()) return;
        try {
            JSONObject ev = new JSONObject(eventJson);
            String kind = ev.optString("kind");
            boolean audioToClose = false;
            long rejectHandle = 0;
            String rejectCallId = null;
            boolean historyChanged = false;
            List<LocalCallRecord> callsSnap = null;
            List<LocalSmsRecord> smsSnap = null;
            synchronized (stateLock) {
                switch (kind) {
                    case "registration_state": {
                        String st = ev.optString("state");
                        statusCode = ev.optString("code", st);
                        localIp = ev.optString("local_ip", localIp);
                        if ("registered".equalsIgnoreCase(st) || "ready".equalsIgnoreCase(st)) {
                            regState = RegistrationState.REGISTERED;
                            imsRegistered = true;
                            tunnelReady = true;
                            voiceAvailable = true;
                            messagingAvailable = true;
                            failureDetail = "";
                        } else if ("failed".equalsIgnoreCase(st) || "error".equalsIgnoreCase(st)) {
                            regState = RegistrationState.FAILED;
                            imsRegistered = false;
                            voiceAvailable = false;
                            messagingAvailable = false;
                            failureDetail = ev.optString("detail", statusCode);
                        } else if ("stopped".equalsIgnoreCase(st)) {
                            regState = RegistrationState.STOPPED;
                            imsRegistered = false;
                            tunnelReady = false;
                            voiceAvailable = false;
                            messagingAvailable = false;
                        } else {
                            regState = RegistrationState.REGISTERING;
                        }
                        break;
                    }
                    case "incoming_call": {
                        String cid = ev.optString("call_id");
                        String caller = ev.optString("caller");
                        if (!cid.isEmpty()) {
                            if (activeCall != null || callOperationInFlight || isExternalCallBusy()) {
                                rejectHandle = runtimeHandle;
                                rejectCallId = cid;
                            } else {
                                pendingIncoming = new IncomingCall(cid, caller, System.currentTimeMillis());
                            }
                        }
                        break;
                    }
                    case "call_active": {
                        String cid = ev.optString("call_id");
                        if (activeCall != null && (cid.isEmpty() || cid.equals(activeCall.callId))) {
                            activeCall = new ActiveCall(activeCall.callId, activeCall.peer,
                                activeCall.direction, "ACTIVE", activeCall.startedAtMs);
                        } else if (!cid.isEmpty() && !isExternalCallBusy()) {
                            String peer = ev.optString("callee", ev.optString("caller"));
                            activeCall = new ActiveCall(cid, peer, "out", "ACTIVE", System.currentTimeMillis());
                        }
                        break;
                    }
                    case "call_ended": {
                        String cid = ev.optString("call_id");
                        String code = ev.optString("code", "ended");
                        if (pendingIncoming != null && (cid.isEmpty() || cid.equals(pendingIncoming.callId))) {
                            recordCallHistoryLocked(pendingIncoming.callId, pendingIncoming.caller, "in",
                                "rejected".equals(code) ? "rejected" : "missed", pendingIncoming.observedAtMs);
                            pendingIncoming = null;
                            historyChanged = true;
                        }
                        if (activeCall != null && (cid.isEmpty() || cid.equals(activeCall.callId))) {
                            recordCallHistoryLocked(activeCall.callId, activeCall.peer, activeCall.direction,
                                "failed".equals(code) ? "failed" : "ended", activeCall.startedAtMs);
                            activeCall = null;
                            audioToClose = true;
                            historyChanged = true;
                        }
                        break;
                    }
                    case "sms_received": {
                        String msgId = ev.optString("message_id", UUID.randomUUID().toString());
                        String sender = ev.optString("sender");
                        String body = ev.optString("body");
                        smsMessages.add(0, new LocalSmsRecord(
                            msgId, "received", sender, body, "received", simIdentity.iccid, System.currentTimeMillis()
                        ));
                        if (smsMessages.size() > LocalHistoryStore.MAX_SMS) smsMessages.remove(smsMessages.size() - 1);
                        historyChanged = true;
                        break;
                    }
                    case "sms_delivery": {
                        String msgId = ev.optString("message_id");
                        String st = ev.optString("state", "delivered");
                        for (int i = 0; i < smsMessages.size(); i++) {
                            LocalSmsRecord r = smsMessages.get(i);
                            if (r.messageId.equals(msgId)) {
                                smsMessages.set(i, new LocalSmsRecord(r.messageId, r.kind, r.peer, r.body,
                                    "failed".equalsIgnoreCase(st) ? "failed" : "delivered", r.cardId, r.observedAtMs));
                                historyChanged = true;
                                break;
                            }
                        }
                        break;
                    }
                    case "error": {
                        failureDetail = ev.optString("detail", ev.optString("code"));
                        break;
                    }
                    default:
                        break;
                }
                if (historyChanged) {
                    callsSnap = new ArrayList<>(callHistory);
                    smsSnap = new ArrayList<>(smsMessages);
                }
            }
            if (historyChanged) {
                persistHistory(callsSnap, smsSnap);
            }
            if (rejectHandle > 0 && rejectCallId != null && !rejectCallId.isEmpty()) {
                try {
                    bridge.vowifiReject(rejectHandle, rejectCallId);
                } catch (RuntimeException ignored) {
                }
            }
            if (audioToClose) {
                closeAudioBridge();
            }
            notifyListeners();
        } catch (JSONException ignored) {
        }
    }

    private void applyStatusJson(JSONObject st) {
        if (st == null) return;
        synchronized (stateLock) {
            statusCode = st.optString("code", st.optString("state", statusCode));
            failedLayer = st.optString("failed_layer");
            failureDetail = st.optString("failure_detail");
            tunnelReady = st.optBoolean("tunnel_ready");
            imsRegistered = st.optBoolean("ims_registered");
            voiceAvailable = st.optBoolean("voice_available");
            messagingAvailable = st.optBoolean("messaging_available");
            localIp = st.optString("local_ip");
            epdgAddress = st.optString("epdg_address");
            String stateStr = st.optString("state");
            if (imsRegistered || "registered".equalsIgnoreCase(stateStr)) {
                regState = RegistrationState.REGISTERED;
            } else if ("failed".equalsIgnoreCase(stateStr) || !failedLayer.isEmpty()) {
                regState = RegistrationState.FAILED;
            } else if ("stopped".equalsIgnoreCase(stateStr)) {
                regState = RegistrationState.STOPPED;
            } else {
                regState = RegistrationState.REGISTERING;
            }
            String pendingId = st.optString("pending_incoming_call_id");
            if (!pendingId.isEmpty() && activeCall == null && !callOperationInFlight && !isExternalCallBusy()
                    && (pendingIncoming == null || !pendingId.equals(pendingIncoming.callId))) {
                pendingIncoming = new IncomingCall(pendingId, st.optString("pending_caller"), System.currentTimeMillis());
            }
        }
        notifyListeners();
    }

    private void recordCallHistoryLocked(String callId, String peer, String direction, String status, long startedAtMs) {
        callHistory.add(0, new LocalCallRecord(callId, peer, direction, status, simIdentity.iccid, startedAtMs));
        if (callHistory.size() > LocalHistoryStore.MAX_CALLS) callHistory.remove(callHistory.size() - 1);
    }

    private void notifyListeners() {
        State snap = state();
        for (Listener l : listeners) {
            try {
                l.onLocalVowifiChanged(snap);
            } catch (RuntimeException ignored) {
            }
        }
    }

    private static JSONObject parseJson(String raw, String fallback) throws IOException {
        if (raw == null || raw.trim().isEmpty()) throw new IOException(fallback);
        try {
            return new JSONObject(raw);
        } catch (JSONException e) {
            throw new IOException(fallback, e);
        }
    }

    private static JSONObject parseOkJson(String raw, String fallback) throws IOException {
        JSONObject obj = parseJson(raw, fallback);
        if (obj.has("ok") && !obj.optBoolean("ok", true)) {
            throw new IOException(obj.optString("error", fallback));
        }
        return obj;
    }
}
