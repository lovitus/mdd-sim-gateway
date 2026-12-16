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
import java.util.concurrent.Executors;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;

/**
 * Offline local VoWiFi & SIP SMS controller over a LOCAL_OWNED USB CCID reader
 * backed by libmddmobile.so (providers/vowifi-go), including single-owner
 * exponential-backoff reconnect and tunnel/IMS health supervision.
 */
public final class LocalVowifiController {
    public static final long[] BACKOFF_STEPS_MS = {
        2_000L, 4_000L, 8_000L, 16_000L, 32_000L, 60_000L, 120_000L
    };
    public static final long HEALTH_POLL_INTERVAL_MS = 25_000L;
    public static final long STABLE_WINDOW_MS = 60_000L;
    public static final long NETWORK_CHANGE_DEBOUNCE_MS = 1_000L;

    public interface ReconnectScheduler {
        interface Cancellable {
            void cancel();
        }

        long nowMs();

        Cancellable schedule(long delayMs, Runnable task);

        default void shutdown() {}
    }

    private static final class DefaultReconnectScheduler implements ReconnectScheduler {
        private final ScheduledExecutorService executor = Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "mdd-local-vowifi-supervisor");
            t.setDaemon(true);
            return t;
        });

        @Override
        public long nowMs() {
            return System.currentTimeMillis();
        }

        @Override
        public Cancellable schedule(long delayMs, Runnable task) {
            try {
                ScheduledFuture<?> f = executor.schedule(task, Math.max(0L, delayMs), TimeUnit.MILLISECONDS);
                return () -> f.cancel(false);
            } catch (RejectedExecutionException ignored) {
                return () -> {};
            }
        }

        @Override
        public void shutdown() {
            executor.shutdownNow();
        }
    }

    public static long computeBackoffDelayMs(int attempt, long carrierHoldoffMs) {
        int idx = Math.max(0, Math.min(Math.max(1, attempt) - 1, BACKOFF_STEPS_MS.length - 1));
        return Math.max(BACKOFF_STEPS_MS[idx], Math.max(0L, carrierHoldoffMs));
    }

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
        public final String smsc;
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
            this(iccid, imsi, mcc, mnc, msisdn, "", epdgFqdn, pinRequired, errorCode, efSpn, efGid1, efGid2, carrierProfile);
        }

        public SimIdentity(String iccid, String imsi, String mcc, String mnc,
                           String msisdn, String smsc, String epdgFqdn, boolean pinRequired, String errorCode,
                           String efSpn, String efGid1, String efGid2, String carrierProfile) {
            this.iccid = iccid == null ? "" : iccid;
            this.imsi = imsi == null ? "" : imsi;
            this.mcc = mcc == null ? "" : mcc;
            this.mnc = mnc == null ? "" : mnc;
            this.msisdn = msisdn == null ? "" : msisdn;
            this.smsc = smsc == null ? "" : smsc;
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
                obj.optString("smsc"),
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
        public final boolean desiredRegistered;
        public final boolean reconnecting;
        public final int reconnectAttempt;
        public final long nextRetryAtMs;

        State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
              String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
              boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
              ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
              LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
              List<LocalSmsRecord> smsMessages, String activeProxyName,
              boolean desiredRegistered, boolean reconnecting, int reconnectAttempt, long nextRetryAtMs) {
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
            this.desiredRegistered = desiredRegistered;
            this.reconnecting = reconnecting;
            this.reconnectAttempt = reconnectAttempt;
            this.nextRetryAtMs = nextRetryAtMs;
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
    private final File sessionFile;
    private String lastSessionEncoded = "";
    private final LocalHistoryStore historyStore;
    private final LocalProxyPoolStore proxyPoolStore;
    private final ReconnectScheduler scheduler;
    private volatile java.util.function.BooleanSupplier externalCallBusyCheck;
    private boolean callOperationInFlight;
    private String locallyCanceledDialId = "";

    private boolean desiredRegistered;
    private String desiredReaderKey = "";
    private int reconnectAttempt;
    private long nextRetryAtMs;
    private long registeredSinceMs;
    private long opGeneration;
    private boolean shuttingDown;
    private ReconnectScheduler.Cancellable retryTimer;
    private ReconnectScheduler.Cancellable healthTimer;

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled) {
        this(context, arbiter, bridge, hardwareAudioEnabled, null, null, null);
    }

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled,
                                 LocalHistoryStore customHistoryStore) {
        this(context, arbiter, bridge, hardwareAudioEnabled, customHistoryStore, null, null);
    }

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled,
                                 LocalHistoryStore customHistoryStore,
                                 LocalProxyPoolStore customProxyPoolStore) {
        this(context, arbiter, bridge, hardwareAudioEnabled, customHistoryStore, customProxyPoolStore, null);
    }

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled,
                                 LocalHistoryStore customHistoryStore,
                                 LocalProxyPoolStore customProxyPoolStore,
                                 ReconnectScheduler customScheduler) {
        this.appContext = context == null ? null : context.getApplicationContext();
        this.arbiter = arbiter;
        this.bridge = bridge;
        this.hardwareAudioEnabled = hardwareAudioEnabled;
        this.overridesFile = this.appContext == null ? null
            : new File(this.appContext.getNoBackupFilesDir(), "local-vowifi-overrides-v1.json");
        // Persist desired registration across OS service restarts only in real hardware runtime.
        this.sessionFile = (this.appContext == null || !hardwareAudioEnabled) ? null
            : new File(this.appContext.getNoBackupFilesDir(), "local-vowifi-session-v1.json");
        this.historyStore = customHistoryStore != null ? customHistoryStore
            : (this.appContext == null ? LocalHistoryStore.inMemory() : new LocalHistoryStore(this.appContext));
        this.proxyPoolStore = customProxyPoolStore != null ? customProxyPoolStore
            : (this.appContext == null ? LocalProxyPoolStore.inMemory() : new LocalProxyPoolStore(this.appContext));
        this.scheduler = customScheduler != null ? customScheduler : new DefaultReconnectScheduler();
        loadOverrides();
        loadSessionIntent();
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

    private void loadSessionIntent() {
        if (sessionFile == null || !sessionFile.exists()) return;
        try (FileInputStream in = new FileInputStream(sessionFile);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[512];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > 8 * 1024) return;
                out.write(buf, 0, n);
            }
            String raw = new String(out.toByteArray(), StandardCharsets.UTF_8);
            JSONObject obj = new JSONObject(raw);
            synchronized (stateLock) {
                desiredRegistered = obj.optBoolean("desired_registered", false);
                desiredReaderKey = obj.optString("reader_key", "").trim();
                lastSessionEncoded = raw;
            }
        } catch (Exception ignored) {
        }
    }

    private void saveSessionIntentLocked() {
        if (sessionFile == null) return;
        try {
            JSONObject obj = new JSONObject();
            obj.put("desired_registered", desiredRegistered);
            obj.put("reader_key", desiredReaderKey == null ? "" : desiredReaderKey);
            String encoded = obj.toString();
            if (encoded.equals(lastSessionEncoded)) return;
            File parent = sessionFile.getParentFile();
            if (parent != null && !parent.exists()) {
                //noinspection ResultOfMethodCallIgnored
                parent.mkdirs();
            }
            try (FileOutputStream fos = new FileOutputStream(sessionFile)) {
                fos.write(encoded.getBytes(StandardCharsets.UTF_8));
                fos.getFD().sync();
            }
            lastSessionEncoded = encoded;
        } catch (Exception ignored) {
        }
    }

    public boolean isDesiredRegistered() {
        synchronized (stateLock) {
            return desiredRegistered && !shuttingDown;
        }
    }

    public State state() {
        synchronized (stateLock) {
            boolean muted = audioBridge != null && audioBridge.isMuted();
            LocalAudioBridge.AudioRoute route = audioBridge == null
                ? LocalAudioBridge.AudioRoute.EARPIECE : audioBridge.getAudioRoute();
            boolean reconnecting = desiredRegistered && !shuttingDown
                && regState != RegistrationState.REGISTERED;
            String effectiveKey = !readerKey.isEmpty() ? readerKey : desiredReaderKey;
            return new State(
                effectiveKey, regState, statusCode, failedLayer, failureDetail,
                tunnelReady, imsRegistered, voiceAvailable, messagingAvailable,
                localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                muted, route, new ArrayList<>(callHistory), new ArrayList<>(smsMessages),
                activeProxyName, desiredRegistered && !shuttingDown, reconnecting,
                reconnectAttempt, nextRetryAtMs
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

    public void onNetworkChanged() {
        updateDnsServers();
        boolean triggerRetry = false;
        synchronized (stateLock) {
            if (!shuttingDown && desiredRegistered && !desiredReaderKey.isEmpty()
                    && activeCall == null && pendingIncoming == null && !callOperationInFlight
                    && regState == RegistrationState.FAILED) {
                cancelRetryTimerLocked();
                reconnectAttempt = 0;
                long delay = NETWORK_CHANGE_DEBOUNCE_MS;
                nextRetryAtMs = scheduler.nowMs() + delay;
                final long expectedGen = opGeneration;
                final String targetKey = desiredReaderKey;
                retryTimer = scheduler.schedule(delay, () -> runScheduledRetry(targetKey, expectedGen));
                triggerRetry = true;
            }
        }
        if (triggerRetry) {
            notifyListeners();
        }
    }

    public void onLocalReaderAvailable(String key) {
        if (key == null || key.isEmpty()) return;
        try {
            SimIdentity sim = readSimIdentity(key);
            boolean shouldStart = false;
            synchronized (stateLock) {
                if (shuttingDown) return;
                if (sim.pinRequired) {
                    return;
                }
                if (overrides.autoRegisterOnLocal
                        || (desiredRegistered && (desiredReaderKey.isEmpty() || key.equals(desiredReaderKey)))) {
                    if (regState != RegistrationState.REGISTERED && regState != RegistrationState.REGISTERING) {
                        desiredRegistered = true;
                        desiredReaderKey = key;
                        reconnectAttempt = 0;
                        saveSessionIntentLocked();
                        shouldStart = true;
                    }
                }
            }
            if (shouldStart) {
                try {
                    attemptRegister(key, null, false);
                } catch (Exception ignored) {
                    // Exponential-backoff retry is already armed by attemptRegister when retryable.
                }
            }
        } catch (Exception ignored) {
        }
    }

    public void retryNow() {
        final String targetKey;
        final long expectedGen;
        synchronized (stateLock) {
            if (shuttingDown) return;
            targetKey = !desiredReaderKey.isEmpty() ? desiredReaderKey : readerKey;
            if (targetKey == null || targetKey.isEmpty() || regState == RegistrationState.REGISTERING) {
                return;
            }
            cancelRetryTimerLocked();
            desiredRegistered = true;
            desiredReaderKey = targetKey;
            reconnectAttempt = 0;
            nextRetryAtMs = 0L;
            opGeneration++;
            expectedGen = opGeneration;
            saveSessionIntentLocked();
        }
        notifyListeners();
        scheduler.schedule(0L, () -> runScheduledRetry(targetKey, expectedGen));
    }

    public State register(String key, Overrides customOverrides) throws Exception {
        return attemptRegister(key, customOverrides, true);
    }

    private State attemptRegister(String key, Overrides customOverrides, boolean manual) throws Exception {
        if (key == null || key.isEmpty()) {
            throw new IllegalArgumentException("USB reader key required");
        }
        if (customOverrides != null) {
            saveOverrides(customOverrides);
        }
        final long gen;
        synchronized (stateLock) {
            if (shuttingDown) {
                throw new IllegalStateException("Local VoWiFi controller shut down");
            }
            if (manual) {
                cancelRetryTimerLocked();
                cancelHealthTimerLocked();
                desiredRegistered = true;
                desiredReaderKey = key;
                reconnectAttempt = 0;
                nextRetryAtMs = 0L;
                registeredSinceMs = 0L;
                opGeneration++;
                saveSessionIntentLocked();
            } else {
                if (!desiredRegistered || !key.equals(desiredReaderKey)) {
                    return state();
                }
                if (regState == RegistrationState.REGISTERING || activeCall != null
                        || pendingIncoming != null || callOperationInFlight) {
                    return state();
                }
            }
            gen = opGeneration;
        }

        if (!manual && arbiter != null) {
            UsbReaderArbiter.ReaderSnapshot snap = arbiter.snapshot(key);
            if (snap == null || !snap.attached || snap.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                synchronized (stateLock) {
                    if (gen == opGeneration) {
                        cancelRetryTimerLocked();
                        nextRetryAtMs = 0L;
                    }
                }
                notifyListeners();
                return state();
            }
            if (snap.barrierActive || snap.activeApduClass == UsbReaderArbiter.ApduClass.EUICC_WRITE) {
                synchronized (stateLock) {
                    if (gen == opGeneration && desiredRegistered) {
                        long deferMs = computeBackoffDelayMs(Math.max(1, reconnectAttempt), 0L);
                        nextRetryAtMs = scheduler.nowMs() + deferMs;
                        retryTimer = scheduler.schedule(deferMs, () -> runScheduledRetry(key, gen));
                    }
                }
                notifyListeners();
                return state();
            }
        }

        long handle;
        try {
            handle = ensureRuntime(key);
        } catch (Exception runtimeErr) {
            handleAttemptFailure(key, gen, "tunnel", "runtime_init_failed",
                runtimeErr.getMessage() == null ? "Failed to open USB reader runtime" : runtimeErr.getMessage(), 0L);
            if (manual) throw runtimeErr;
            return state();
        }
        updateDnsServers();

        synchronized (stateLock) {
            if (gen != opGeneration || !desiredRegistered) {
                return state();
            }
            cancelRetryTimerLocked();
            nextRetryAtMs = 0L;
            regState = RegistrationState.REGISTERING;
            statusCode = reconnectAttempt > 0 ? "reconnecting" : "registering";
            if (manual) {
                failedLayer = "";
                failureDetail = "";
            }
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
        if (sim.pinRequired) {
            IOException pinErr = new IOException("SIM PIN unlock required before local VoWiFi registration");
            handleAttemptFailure(key, gen, "sim", "pin_required", pinErr.getMessage(), 0L);
            if (manual) throw pinErr;
            return state();
        }
        LocalProxyPoolStore.ResolvedRoute localRoute;
        try {
            localRoute = proxyPoolStore.resolveForCard(sim.iccid, "");
        } catch (Exception routeErr) {
            handleAttemptFailure(key, gen, "proxy", "proxy_binding_invalid",
                routeErr.getMessage() == null ? "Invalid local proxy binding" : routeErr.getMessage(), 0L);
            if (manual) throw routeErr;
            return state();
        }
        synchronized (stateLock) {
            if (gen == opGeneration) {
                activeProxyName = localRoute.isDirect() ? "" : localRoute.profile.name;
            }
        }
        notifyListeners();

        JSONObject cfg = new JSONObject();
        cfg.put("line_id", "local:" + key);
        cfg.put("device_id", "android-local");
        cfg.put("codec", ov.codec);
        cfg.put("imei", localRoute.effectiveImei.isEmpty()
            ? LocalProxyPoolStore.PRESET_DEFAULT_IMEI
            : localRoute.effectiveImei);
        if (!localRoute.isDirect() && localRoute.profile != null) {
            cfg.put("proxy_profile", localRoute.profile.toClientProxyJson());
        }
        if (!sim.iccid.isEmpty()) cfg.put("iccid", sim.iccid);
        if (!sim.imsi.isEmpty()) cfg.put("imsi", sim.imsi);
        if (!sim.mcc.isEmpty()) cfg.put("mcc", sim.mcc);
        if (!sim.mnc.isEmpty()) cfg.put("mnc", sim.mnc);
        if (!sim.mcc.isEmpty() && !sim.mnc.isEmpty()) cfg.put("hplmn", sim.mcc + sim.mnc);
        if (!sim.smsc.isEmpty()) cfg.put("smsc", sim.smsc);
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

        final String raw;
        final JSONObject resp;
        try {
            raw = bridge.vowifiRegister(handle, cfg.toString());
            resp = parseJson(raw, "Local VoWiFi registration failed");
        } catch (Exception regEx) {
            handleAttemptFailure(key, gen, "tunnel", "register_exception",
                regEx.getMessage() == null ? "Local VoWiFi registration failed" : regEx.getMessage(), 0L);
            if (manual) throw regEx;
            return state();
        }

        synchronized (stateLock) {
            if (gen != opGeneration || !desiredRegistered) {
                return state();
            }
        }

        if (!resp.optBoolean("ok", false)) {
            String err = resp.optString("error", "Local VoWiFi registration failed");
            JSONObject stObj = resp.optJSONObject("status");
            String errCode = stObj != null ? stObj.optString("code", "failed") : "failed";
            String errLayer = stObj != null ? stObj.optString("failed_layer", "") : "";
            long holdoffMs = parseRetryAfterHoldoffMs(stObj);
            handleAttemptFailure(key, gen, errLayer, errCode, err, holdoffMs);
            if (manual) {
                throw new IOException(err);
            }
            return state();
        }
        applyStatusJson(resp.optJSONObject("status"));
        return state();
    }

    private void runScheduledRetry(String key, long expectedGen) {
        synchronized (stateLock) {
            if (shuttingDown || !desiredRegistered || expectedGen != opGeneration || !key.equals(desiredReaderKey)) {
                return;
            }
            if (regState == RegistrationState.REGISTERED || regState == RegistrationState.REGISTERING
                    || activeCall != null || pendingIncoming != null || callOperationInFlight) {
                return;
            }
        }
        try {
            attemptRegister(key, null, false);
        } catch (Exception ignored) {
        }
    }

    private static boolean isNonRetryableCode(String code, SimIdentity sim) {
        if (sim != null && sim.pinRequired) return true;
        if (code == null) return false;
        switch (code) {
            case "proxy_binding_invalid":
            case "pin_required":
            case "identity_invalid":
                return true;
            default:
                return false;
        }
    }

    private void handleAttemptFailure(String key, long gen, String layer, String code, String detail, long holdoffMs) {
        synchronized (stateLock) {
            if (gen != opGeneration || shuttingDown) {
                return;
            }
            cancelHealthTimerLocked();
            regState = RegistrationState.FAILED;
            statusCode = (code == null || code.isEmpty()) ? "failed" : code;
            failedLayer = layer == null ? "" : layer;
            failureDetail = detail == null ? "" : detail;
            imsRegistered = false;
            tunnelReady = false;
            voiceAvailable = false;
            messagingAvailable = false;
            registeredSinceMs = 0L;
            if ("proxy_binding_invalid".equals(statusCode)) {
                activeProxyName = "";
            }
            if (isNonRetryableCode(statusCode, simIdentity)) {
                cancelRetryTimerLocked();
                desiredRegistered = false;
                nextRetryAtMs = 0L;
                reconnectAttempt = 0;
                saveSessionIntentLocked();
            } else if (desiredRegistered && key.equals(desiredReaderKey)) {
                scheduleReconnectLocked(holdoffMs);
            }
        }
        notifyListeners();
    }

    private void scheduleReconnectLocked(long holdoffMs) {
        if (shuttingDown || !desiredRegistered || desiredReaderKey.isEmpty()) {
            return;
        }
        if (activeCall != null || pendingIncoming != null || callOperationInFlight) {
            nextRetryAtMs = 0L;
            return;
        }
        if (arbiter != null) {
            UsbReaderArbiter.ReaderSnapshot snap = arbiter.snapshot(desiredReaderKey);
            if (snap != null && (!snap.attached || snap.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED)) {
                cancelRetryTimerLocked();
                nextRetryAtMs = 0L;
                return;
            }
        }
        cancelRetryTimerLocked();
        reconnectAttempt++;
        long delayMs = computeBackoffDelayMs(reconnectAttempt, holdoffMs);
        nextRetryAtMs = scheduler.nowMs() + delayMs;
        final String targetKey = desiredReaderKey;
        final long expectedGen = opGeneration;
        retryTimer = scheduler.schedule(delayMs, () -> runScheduledRetry(targetKey, expectedGen));
    }

    private void armHealthPollLocked() {
        cancelHealthTimerLocked();
        if (shuttingDown || !desiredRegistered || regState != RegistrationState.REGISTERED) {
            return;
        }
        final long expectedGen = opGeneration;
        healthTimer = scheduler.schedule(HEALTH_POLL_INTERVAL_MS, () -> runHealthPoll(expectedGen));
    }

    private void runHealthPoll(long expectedGen) {
        synchronized (stateLock) {
            if (shuttingDown || !desiredRegistered || expectedGen != opGeneration
                    || regState != RegistrationState.REGISTERED) {
                return;
            }
        }
        refreshStatus();
        synchronized (stateLock) {
            if (!shuttingDown && desiredRegistered && expectedGen == opGeneration
                    && regState == RegistrationState.REGISTERED) {
                armHealthPollLocked();
            }
        }
    }

    private void cancelRetryTimerLocked() {
        if (retryTimer != null) {
            retryTimer.cancel();
            retryTimer = null;
        }
    }

    private void cancelHealthTimerLocked() {
        if (healthTimer != null) {
            healthTimer.cancel();
            healthTimer = null;
        }
    }

    private long parseRetryAfterHoldoffMs(JSONObject statusObj) {
        if (statusObj == null) return 0L;
        JSONObject health = statusObj.optJSONObject("health");
        if (health == null) return 0L;
        String untilIso = health.optString("ims_retry_after_until", "").trim();
        if (untilIso.isEmpty()) return 0L;
        try {
            long untilMs = java.time.Instant.parse(untilIso).toEpochMilli();
            return Math.max(0L, untilMs - scheduler.nowMs());
        } catch (Exception ignored) {
            return 0L;
        }
    }

    public void unregisterForReader(String key) {
        boolean clearIntent = false;
        if (arbiter != null && key != null && !key.isEmpty()) {
            UsbReaderArbiter.ReaderSnapshot snap = arbiter.snapshot(key);
            if (snap != null && snap.ownerMode == UsbReaderArbiter.OwnerMode.REMOTE_SHARED) {
                clearIntent = true;
            }
        }
        synchronized (stateLock) {
            String current = !readerKey.isEmpty() ? readerKey : desiredReaderKey;
            if (key != null && !key.isEmpty() && !key.equals(current)) {
                return;
            }
        }
        teardownInternal(clearIntent, false);
    }

    public void unregister() {
        teardownInternal(true, false);
    }

    /**
     * Shuts down active native resources and timers on Service onDestroy without
     * wiping persisted desired-registration session state on disk.
     */
    public void shutdown() {
        teardownInternal(false, true);
    }

    private void teardownInternal(boolean clearDesiredIntent, boolean permanentShutdown) {
        long oldHandle;
        LocalAudioBridge oldAudio;
        List<LocalCallRecord> callsSnap = null;
        List<LocalSmsRecord> smsSnap = null;
        synchronized (stateLock) {
            opGeneration++;
            cancelRetryTimerLocked();
            cancelHealthTimerLocked();
            nextRetryAtMs = 0L;
            registeredSinceMs = 0L;
            if (clearDesiredIntent) {
                desiredRegistered = false;
                desiredReaderKey = "";
                reconnectAttempt = 0;
                saveSessionIntentLocked();
            }
            if (permanentShutdown) {
                shuttingDown = true;
            }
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
        if (permanentShutdown) {
            scheduler.shutdown();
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
        long handle;
        String callId = UUID.randomUUID().toString();
        long dialStartedMs = System.currentTimeMillis();
        ActiveCall dialingCall = new ActiveCall(callId, target, "out", "DIALING", dialStartedMs);
        synchronized (callOpLock) {
            if (isExternalCallBusy()) {
                throw new IllegalStateException("Another call is currently active");
            }
            synchronized (stateLock) {
                if (activeCall != null || pendingIncoming != null || callOperationInFlight) {
                    throw new IllegalStateException("Local VoWiFi call is already active or ringing");
                }
                handle = runtimeHandle;
                if (handle <= 0 || !imsRegistered) {
                    throw new IllegalStateException("Local VoWiFi is not registered");
                }
                locallyCanceledDialId = "";
                callOperationInFlight = true;
                activeCall = dialingCall;
            }
            try {
                startAudioBridgeLocked(handle);
            } catch (Exception audioErr) {
                synchronized (stateLock) {
                    if (activeCall != null && activeCall.callId.equals(callId)) {
                        activeCall = null;
                    }
                    callOperationInFlight = false;
                }
                closeAudioBridge();
                notifyListeners();
                throw audioErr;
            }
        }

        // Release callOpLock before the blocking INVITE JNI call so hangup() during
        // ringing can immediately invoke bridge.vowifiHangup -> SIP CANCEL.
        try {
            notifyListeners();
            JSONObject resp = parseOkJson(bridge.vowifiDial(handle, callId, target), "Local VoWiFi dial failed");
            String confirmedId = resp.optString("call_id", callId);
            boolean stillRegistered;
            boolean endedDuringDial = false;
            ActiveCall resolvedCall = null;
            synchronized (stateLock) {
                if (callId.equals(locallyCanceledDialId)) {
                    locallyCanceledDialId = "";
                    endedDuringDial = true;
                }
                stillRegistered = runtimeHandle == handle && imsRegistered;
                if (!stillRegistered) {
                    if (activeCall != null && (activeCall.callId.equals(callId) || activeCall.callId.equals(confirmedId))) {
                        activeCall = null;
                    }
                } else if (activeCall == null || endedDuringDial) {
                    endedDuringDial = true;
                    if (activeCall != null && (activeCall.callId.equals(callId) || activeCall.callId.equals(confirmedId))) {
                        activeCall = null;
                    }
                } else if (activeCall.callId.equals(callId) || activeCall.callId.equals(confirmedId)) {
                    activeCall = new ActiveCall(confirmedId, target, "out", "ACTIVE", activeCall.startedAtMs);
                    resolvedCall = activeCall;
                } else {
                    resolvedCall = activeCall;
                }
            }
            if (!stillRegistered) {
                try {
                    bridge.vowifiHangup(handle, confirmedId);
                } catch (RuntimeException ignored) {
                }
                closeAudioBridge();
                notifyListeners();
                throw new IOException("Local VoWiFi unregistered during dial");
            }
            if (endedDuringDial) {
                closeAudioBridge();
                notifyListeners();
                return null;
            }
            notifyListeners();
            return resolvedCall != null
                ? resolvedCall
                : new ActiveCall(confirmedId, target, "out", "ACTIVE", dialStartedMs);
        } catch (Exception failure) {
            boolean wasLocallyCanceled;
            List<LocalCallRecord> callsSnap = null;
            List<LocalSmsRecord> smsSnap = null;
            synchronized (stateLock) {
                wasLocallyCanceled = callId.equals(locallyCanceledDialId);
                if (wasLocallyCanceled) {
                    locallyCanceledDialId = "";
                }
                if (activeCall != null && activeCall.callId.equals(callId)) {
                    if (!wasLocallyCanceled) {
                        recordCallHistoryLocked(callId, target, "out", "failed", dialStartedMs);
                        callsSnap = new ArrayList<>(callHistory);
                        smsSnap = new ArrayList<>(smsMessages);
                    }
                    activeCall = null;
                }
            }
            closeAudioBridge();
            persistHistory(callsSnap, smsSnap);
            notifyListeners();
            if (wasLocallyCanceled) {
                return null;
            }
            throw failure;
        } finally {
            synchronized (stateLock) {
                callOperationInFlight = false;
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
                if (current != null && "DIALING".equals(current.phase)) {
                    locallyCanceledDialId = current.callId;
                }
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
        long nowMs = System.currentTimeMillis();
        LocalSmsRecord initial = new LocalSmsRecord(
            messageId, "submitted", target, body, "submitted", cardId, nowMs
        );
        synchronized (stateLock) {
            smsMessages.add(0, initial);
            if (smsMessages.size() > LocalHistoryStore.MAX_SMS) smsMessages.remove(smsMessages.size() - 1);
        }
        notifyListeners();
        try {
            parseOkJson(bridge.vowifiSendSms(handle, messageId, target, body), "Local VoWiFi SMS failed");
        } catch (Exception sendErr) {
            List<LocalCallRecord> callsSnap = null;
            List<LocalSmsRecord> smsSnap = null;
            synchronized (stateLock) {
                for (int i = 0; i < smsMessages.size(); i++) {
                    LocalSmsRecord cur = smsMessages.get(i);
                    if (cur.messageId.equals(messageId)) {
                        if ("failed".equals(cur.state)) {
                            callsSnap = new ArrayList<>(callHistory);
                            smsSnap = new ArrayList<>(smsMessages);
                        } else {
                            smsMessages.remove(i);
                        }
                        break;
                    }
                }
            }
            persistHistory(callsSnap, smsSnap);
            notifyListeners();
            throw sendErr;
        }
        LocalSmsRecord record = initial;
        List<LocalCallRecord> callsSnap;
        List<LocalSmsRecord> smsSnap;
        synchronized (stateLock) {
            for (int i = 0; i < smsMessages.size(); i++) {
                LocalSmsRecord cur = smsMessages.get(i);
                if (cur.messageId.equals(messageId)) {
                    record = cur;
                    break;
                }
            }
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
                teardownInternal(false, false);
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
                            failedLayer = "";
                            failureDetail = "";
                            if (registeredSinceMs <= 0L) {
                                registeredSinceMs = scheduler.nowMs();
                            }
                            nextRetryAtMs = 0L;
                            cancelRetryTimerLocked();
                            armHealthPollLocked();
                        } else if ("failed".equalsIgnoreCase(st) || "error".equalsIgnoreCase(st)) {
                            cancelHealthTimerLocked();
                            if (registeredSinceMs > 0L && scheduler.nowMs() - registeredSinceMs >= STABLE_WINDOW_MS) {
                                reconnectAttempt = 0;
                            }
                            registeredSinceMs = 0L;
                            regState = RegistrationState.FAILED;
                            imsRegistered = false;
                            tunnelReady = false;
                            voiceAvailable = false;
                            messagingAvailable = false;
                            failureDetail = ev.optString("detail", statusCode);
                            if (isNonRetryableCode(statusCode, simIdentity)) {
                                desiredRegistered = false;
                                nextRetryAtMs = 0L;
                                reconnectAttempt = 0;
                                saveSessionIntentLocked();
                            } else if (desiredRegistered) {
                                scheduleReconnectLocked(0L);
                            }
                        } else if ("stopped".equalsIgnoreCase(st)) {
                            cancelHealthTimerLocked();
                            registeredSinceMs = 0L;
                            if (!desiredRegistered) {
                                regState = RegistrationState.STOPPED;
                            }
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
                            long connectedAtMs = "ACTIVE".equals(activeCall.phase)
                                ? activeCall.startedAtMs : System.currentTimeMillis();
                            activeCall = new ActiveCall(activeCall.callId, activeCall.peer,
                                activeCall.direction, "ACTIVE", connectedAtMs);
                        } else if (!cid.isEmpty() && !isExternalCallBusy()) {
                            String peer = ev.optString("callee", ev.optString("caller"));
                            activeCall = new ActiveCall(cid, peer, "out", "ACTIVE", System.currentTimeMillis());
                        }
                        break;
                    }
                    case "call_ended": {
                        String cid = ev.optString("call_id");
                        String code = ev.optString("code", "ended");
                        if ("failed".equals(code)) {
                            try {
                                android.util.Log.w("MddLocalVoWiFi", "Local call ended with fault: " + ev.optString("detail", code));
                            } catch (Throwable ignored) {
                            }
                        }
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
                        if (desiredRegistered && regState == RegistrationState.FAILED && nextRetryAtMs == 0L
                                && activeCall == null && pendingIncoming == null) {
                            scheduleReconnectLocked(0L);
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
                                String nextState;
                                if ("failed".equalsIgnoreCase(st) || "error".equalsIgnoreCase(st)) {
                                    nextState = "failed";
                                } else if ("delivered".equalsIgnoreCase(st)) {
                                    nextState = "delivered";
                                } else {
                                    // SIP 202 ("submitted"/"accepted") is not RP-ACK delivery confirmation.
                                    nextState = ("delivered".equals(r.state) || "failed".equals(r.state))
                                        ? r.state : "submitted";
                                }
                                if (!nextState.equals(r.state)) {
                                    smsMessages.set(i, new LocalSmsRecord(r.messageId, r.kind, r.peer, r.body,
                                        nextState, r.cardId, r.observedAtMs));
                                    historyChanged = true;
                                }
                                break;
                            }
                        }
                        break;
                    }
                    case "error": {
                        String errCode = ev.optString("code", "tunnel_fault");
                        statusCode = errCode.isEmpty() ? "tunnel_fault" : errCode;
                        failedLayer = "tunnel";
                        failureDetail = ev.optString("detail", statusCode);
                        cancelHealthTimerLocked();
                        if (registeredSinceMs > 0L && scheduler.nowMs() - registeredSinceMs >= STABLE_WINDOW_MS) {
                            reconnectAttempt = 0;
                        }
                        registeredSinceMs = 0L;
                        regState = RegistrationState.FAILED;
                        imsRegistered = false;
                        tunnelReady = false;
                        voiceAvailable = false;
                        messagingAvailable = false;
                        if (desiredRegistered) {
                            scheduleReconnectLocked(0L);
                        }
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
            JSONObject health = st.optJSONObject("health");
            boolean dpdDead = health != null && health.optBoolean("dpd_dead", false);
            boolean imsRecovering = health != null && health.optBoolean("ims_recovering", false);
            boolean pcscfRebindNeeded = "peer_pcscf_changed".equals(statusCode);
            boolean degradedRunning = "running".equalsIgnoreCase(stateStr)
                && (!tunnelReady || dpdDead || pcscfRebindNeeded || (!imsRegistered && !imsRecovering));

            if (imsRegistered && tunnelReady && !dpdDead && !pcscfRebindNeeded
                    && !"failed".equalsIgnoreCase(stateStr)) {
                regState = RegistrationState.REGISTERED;
                if (registeredSinceMs <= 0L) {
                    registeredSinceMs = scheduler.nowMs();
                } else if (scheduler.nowMs() - registeredSinceMs >= STABLE_WINDOW_MS) {
                    reconnectAttempt = 0;
                }
                nextRetryAtMs = 0L;
                cancelRetryTimerLocked();
                armHealthPollLocked();
            } else if ("failed".equalsIgnoreCase(stateStr) || !failedLayer.isEmpty() || degradedRunning) {
                cancelHealthTimerLocked();
                if (registeredSinceMs > 0L && scheduler.nowMs() - registeredSinceMs >= STABLE_WINDOW_MS) {
                    reconnectAttempt = 0;
                }
                registeredSinceMs = 0L;
                regState = RegistrationState.FAILED;
                imsRegistered = false;
                voiceAvailable = false;
                messagingAvailable = false;
                if (failureDetail.isEmpty()) {
                    if (dpdDead) failureDetail = "SWu tunnel DPD liveness lost";
                    else if (pcscfRebindNeeded) failureDetail = "Carrier P-CSCF changed; re-establishing tunnel";
                    else if (!tunnelReady) failureDetail = "SWu tunnel disconnected";
                    else failureDetail = "IMS registration lost (" + statusCode + ")";
                }
                long holdoffMs = parseRetryAfterHoldoffMs(st);
                if (desiredRegistered && nextRetryAtMs == 0L) {
                    scheduleReconnectLocked(holdoffMs);
                }
            } else if ("stopped".equalsIgnoreCase(stateStr)) {
                cancelHealthTimerLocked();
                registeredSinceMs = 0L;
                if (!desiredRegistered) {
                    regState = RegistrationState.STOPPED;
                }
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
