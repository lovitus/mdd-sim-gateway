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
import java.io.RandomAccessFile;
import java.nio.charset.StandardCharsets;
import java.nio.file.AtomicMoveNotSupportedException;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.Executors;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicReference;
import java.util.function.Predicate;
import java.util.zip.CRC32;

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
    public static final long LOCAL_USB_RESET_COOLDOWN_MS = 15_000L;
    /** Shared symmetric byte limit enforced on BOTH reading and writing local-vowifi-session-v1.json and .policy-dirty. */
    public static final int MAX_SESSION_FILE_BYTES = 256 * 1024;
    private static final int POLICY_SLOT_BYTES = 4096;
    private static final int MAX_SLOT_TXS_PER_CARD = 4;
    private static final int MAX_COMMITTED_GUARD_TXS = 32;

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

    public enum ApplyResult {
        APPLIED,
        SAVED_ONLY,
        DEFERRED_BUSY,
        DEFERRED_HOLDOFF,
        PERMANENT_BLOCKED,
        SUPERSEDED,
        NO_MATCHING_LOCAL_READER
    }

    public static final class SupersededAttemptException extends IOException {
        public SupersededAttemptException(String message) {
            super(message);
        }
    }

    public static final class UncertainSmsException extends IllegalStateException {
        public final String priorMessageId;
        public final List<String> priorMessageIds;
        public final String recipient;

        public UncertainSmsException(String priorMessageId, String recipient, String message) {
            this(priorMessageId == null || priorMessageId.isEmpty()
                ? Collections.emptyList() : Collections.singletonList(priorMessageId), recipient, message);
        }

        public UncertainSmsException(List<String> priorMessageIds, String recipient, String message) {
            super(message);
            List<String> copy = priorMessageIds == null ? Collections.emptyList() : new ArrayList<>(priorMessageIds);
            this.priorMessageIds = Collections.unmodifiableList(copy);
            this.priorMessageId = copy.isEmpty() ? "" : copy.get(0);
            this.recipient = recipient == null ? "" : recipient;
        }
    }

    public static final class CarrierHoldoffException extends IOException {
        public final long remainingMs;

        public CarrierHoldoffException(long remainingMs, String message) {
            super(message);
            this.remainingMs = Math.max(0L, remainingMs);
        }
    }

    private static final class PermanentFailureRecord {
        final String code;
        final String detail;
        final int sipCode;

        PermanentFailureRecord(String code, String detail, int sipCode) {
            this.code = code == null ? "" : code;
            this.detail = detail == null ? "" : detail;
            this.sipCode = sipCode;
        }
    }

    private static final class ObservedSimEntry {
        final SimIdentity sim;
        final long ownershipGeneration;
        final long insertionGeneration;
        final long observedAtMs;

        ObservedSimEntry(SimIdentity sim, long ownershipGeneration, long insertionGeneration, long observedAtMs) {
            this.sim = sim;
            this.ownershipGeneration = ownershipGeneration;
            this.insertionGeneration = insertionGeneration;
            this.observedAtMs = observedAtMs;
        }
    }

    private static final class ReaderBusyState {
        static final ReaderBusyState IDLE = new ReaderBusyState("", false, false);
        final String readerKey;
        final boolean busy;
        final boolean endingUnknown;

        ReaderBusyState(String readerKey, boolean busy, boolean endingUnknown) {
            this.readerKey = readerKey == null ? "" : readerKey;
            this.busy = busy;
            this.endingUnknown = endingUnknown;
        }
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
        public final String impi;
        public final String impu;
        public final String imsDomain;
        public final String pani;
        public final String accessType;

        public SimIdentity(String iccid, String imsi, String mcc, String mnc,
                           String msisdn, String epdgFqdn, boolean pinRequired, String errorCode) {
            this(iccid, imsi, mcc, mnc, msisdn, "", epdgFqdn, pinRequired, errorCode,
                "", "", "", "", "", "", "", "", "");
        }

        public SimIdentity(String iccid, String imsi, String mcc, String mnc,
                           String msisdn, String epdgFqdn, boolean pinRequired, String errorCode,
                           String efSpn, String efGid1, String efGid2, String carrierProfile) {
            this(iccid, imsi, mcc, mnc, msisdn, "", epdgFqdn, pinRequired, errorCode,
                efSpn, efGid1, efGid2, carrierProfile, "", "", "", "", "");
        }

        public SimIdentity(String iccid, String imsi, String mcc, String mnc,
                           String msisdn, String smsc, String epdgFqdn, boolean pinRequired, String errorCode,
                           String efSpn, String efGid1, String efGid2, String carrierProfile) {
            this(iccid, imsi, mcc, mnc, msisdn, smsc, epdgFqdn, pinRequired, errorCode,
                efSpn, efGid1, efGid2, carrierProfile, "", "", "", "", "");
        }

        public SimIdentity(String iccid, String imsi, String mcc, String mnc,
                           String msisdn, String smsc, String epdgFqdn, boolean pinRequired, String errorCode,
                           String efSpn, String efGid1, String efGid2, String carrierProfile,
                           String impi, String impu, String imsDomain, String pani, String accessType) {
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
            this.impi = impi == null ? "" : impi;
            this.impu = impu == null ? "" : impu;
            this.imsDomain = imsDomain == null ? "" : imsDomain;
            this.pani = pani == null ? "" : pani;
            this.accessType = accessType == null ? "" : accessType;
        }

        static SimIdentity fromJson(JSONObject obj) {
            if (obj == null) return new SimIdentity("", "", "", "", "", "", false, "");
            String firstImpu = "";
            JSONArray impuArr = obj.optJSONArray("impu");
            if (impuArr != null && impuArr.length() > 0) {
                firstImpu = impuArr.optString(0, "");
            } else {
                firstImpu = obj.optString("impu", "");
            }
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
                obj.optString("carrier_profile"),
                obj.optString("impi"),
                firstImpu,
                obj.optString("ims_domain"),
                obj.optString("pani"),
                obj.optString("access_type")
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
        public final String registrationStage;
        public final String stageDetail;
        public final String pdnFamily;
        public final int sipStatusCode;
        public final boolean permanentFailure;
        public final boolean endingUnknown;
        public final String uncertainCallId;
        public final boolean staleCardSwapBlocked;
        public final boolean overridesHealthy;
        public final boolean manuallyStopped;
        public final long carrierHoldoffUntilMs;
        public final String sessionIccid;
        public final String activeProxyId;
        public final long sessionOwnershipGen;
        public final long sessionInsertionGen;
        public final String sessionIncarnation;
        public final boolean carrierPolicyUnknown;
        public final boolean globalPolicyUnknown;
        public final boolean policyStorageUnrecoverable;
        public final Set<String> pendingPolicyCardKeys;
        public final Set<String> activeAttemptGuardCardKeys;
        public final Set<String> permanentFailureCardKeys;

        public State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
                     String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
                     boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
                     ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
                     LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
                     List<LocalSmsRecord> smsMessages, String activeProxyName,
                     boolean desiredRegistered, boolean reconnecting, int reconnectAttempt, long nextRetryAtMs,
                     String registrationStage, String stageDetail, String pdnFamily, int sipStatusCode,
                     boolean permanentFailure, boolean endingUnknown, String uncertainCallId,
                     boolean staleCardSwapBlocked, boolean overridesHealthy, boolean manuallyStopped,
                     long carrierHoldoffUntilMs, String sessionIccid, String activeProxyId) {
            this(readerKey, registrationState, statusCode, failedLayer, failureDetail, tunnelReady, imsRegistered,
                voiceAvailable, messagingAvailable, localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                audioMuted, audioRoute, callHistory, smsMessages, activeProxyName, desiredRegistered, reconnecting,
                reconnectAttempt, nextRetryAtMs, registrationStage, stageDetail, pdnFamily, sipStatusCode,
                permanentFailure, endingUnknown, uncertainCallId, staleCardSwapBlocked, overridesHealthy,
                manuallyStopped, carrierHoldoffUntilMs, sessionIccid, activeProxyId, 0L, 0L, "", false,
                false, false, Collections.emptySet(), Collections.emptySet(), Collections.emptySet());
        }

        public State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
                     String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
                     boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
                     ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
                     LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
                     List<LocalSmsRecord> smsMessages, String activeProxyName,
                     boolean desiredRegistered, boolean reconnecting, int reconnectAttempt, long nextRetryAtMs,
                     String registrationStage, String stageDetail, String pdnFamily, int sipStatusCode,
                     boolean permanentFailure, boolean endingUnknown, String uncertainCallId,
                     boolean staleCardSwapBlocked, boolean overridesHealthy, boolean manuallyStopped,
                     long carrierHoldoffUntilMs, String sessionIccid, String activeProxyId,
                     long sessionOwnershipGen, long sessionInsertionGen) {
            this(readerKey, registrationState, statusCode, failedLayer, failureDetail, tunnelReady, imsRegistered,
                voiceAvailable, messagingAvailable, localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                audioMuted, audioRoute, callHistory, smsMessages, activeProxyName, desiredRegistered, reconnecting,
                reconnectAttempt, nextRetryAtMs, registrationStage, stageDetail, pdnFamily, sipStatusCode,
                permanentFailure, endingUnknown, uncertainCallId, staleCardSwapBlocked, overridesHealthy,
                manuallyStopped, carrierHoldoffUntilMs, sessionIccid, activeProxyId,
                sessionOwnershipGen, sessionInsertionGen, "", false,
                false, false, Collections.emptySet(), Collections.emptySet(), Collections.emptySet());
        }

        public State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
                     String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
                     boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
                     ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
                     LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
                     List<LocalSmsRecord> smsMessages, String activeProxyName,
                     boolean desiredRegistered, boolean reconnecting, int reconnectAttempt, long nextRetryAtMs,
                     String registrationStage, String stageDetail, String pdnFamily, int sipStatusCode,
                     boolean permanentFailure, boolean endingUnknown, String uncertainCallId,
                     boolean staleCardSwapBlocked, boolean overridesHealthy, boolean manuallyStopped,
                     long carrierHoldoffUntilMs, String sessionIccid, String activeProxyId,
                     long sessionOwnershipGen, long sessionInsertionGen,
                     String sessionIncarnation, boolean carrierPolicyUnknown) {
            this(readerKey, registrationState, statusCode, failedLayer, failureDetail, tunnelReady, imsRegistered,
                voiceAvailable, messagingAvailable, localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                audioMuted, audioRoute, callHistory, smsMessages, activeProxyName, desiredRegistered, reconnecting,
                reconnectAttempt, nextRetryAtMs, registrationStage, stageDetail, pdnFamily, sipStatusCode,
                permanentFailure, endingUnknown, uncertainCallId, staleCardSwapBlocked, overridesHealthy,
                manuallyStopped, carrierHoldoffUntilMs, sessionIccid, activeProxyId,
                sessionOwnershipGen, sessionInsertionGen, sessionIncarnation, carrierPolicyUnknown,
                carrierPolicyUnknown, false, Collections.emptySet(), Collections.emptySet(), Collections.emptySet());
        }

        public State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
                     String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
                     boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
                     ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
                     LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
                     List<LocalSmsRecord> smsMessages, String activeProxyName,
                     boolean desiredRegistered, boolean reconnecting, int reconnectAttempt, long nextRetryAtMs,
                     String registrationStage, String stageDetail, String pdnFamily, int sipStatusCode,
                     boolean permanentFailure, boolean endingUnknown, String uncertainCallId,
                     boolean staleCardSwapBlocked, boolean overridesHealthy, boolean manuallyStopped,
                     long carrierHoldoffUntilMs, String sessionIccid, String activeProxyId,
                     long sessionOwnershipGen, long sessionInsertionGen,
                     String sessionIncarnation, boolean carrierPolicyUnknown,
                     boolean globalPolicyUnknown, Set<String> pendingPolicyCardKeys,
                     Set<String> permanentFailureCardKeys) {
            this(readerKey, registrationState, statusCode, failedLayer, failureDetail, tunnelReady, imsRegistered,
                voiceAvailable, messagingAvailable, localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                audioMuted, audioRoute, callHistory, smsMessages, activeProxyName, desiredRegistered, reconnecting,
                reconnectAttempt, nextRetryAtMs, registrationStage, stageDetail, pdnFamily, sipStatusCode,
                permanentFailure, endingUnknown, uncertainCallId, staleCardSwapBlocked, overridesHealthy,
                manuallyStopped, carrierHoldoffUntilMs, sessionIccid, activeProxyId,
                sessionOwnershipGen, sessionInsertionGen, sessionIncarnation, carrierPolicyUnknown,
                globalPolicyUnknown, false, pendingPolicyCardKeys, Collections.emptySet(), permanentFailureCardKeys);
        }

        public State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
                     String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
                     boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
                     ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
                     LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
                     List<LocalSmsRecord> smsMessages, String activeProxyName,
                     boolean desiredRegistered, boolean reconnecting, int reconnectAttempt, long nextRetryAtMs,
                     String registrationStage, String stageDetail, String pdnFamily, int sipStatusCode,
                     boolean permanentFailure, boolean endingUnknown, String uncertainCallId,
                     boolean staleCardSwapBlocked, boolean overridesHealthy, boolean manuallyStopped,
                     long carrierHoldoffUntilMs, String sessionIccid, String activeProxyId,
                     long sessionOwnershipGen, long sessionInsertionGen,
                     String sessionIncarnation, boolean carrierPolicyUnknown,
                     boolean globalPolicyUnknown, Set<String> pendingPolicyCardKeys,
                     Set<String> activeAttemptGuardCardKeys,
                     Set<String> permanentFailureCardKeys) {
            this(readerKey, registrationState, statusCode, failedLayer, failureDetail, tunnelReady, imsRegistered,
                voiceAvailable, messagingAvailable, localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                audioMuted, audioRoute, callHistory, smsMessages, activeProxyName, desiredRegistered, reconnecting,
                reconnectAttempt, nextRetryAtMs, registrationStage, stageDetail, pdnFamily, sipStatusCode,
                permanentFailure, endingUnknown, uncertainCallId, staleCardSwapBlocked, overridesHealthy,
                manuallyStopped, carrierHoldoffUntilMs, sessionIccid, activeProxyId,
                sessionOwnershipGen, sessionInsertionGen, sessionIncarnation, carrierPolicyUnknown,
                globalPolicyUnknown, false, pendingPolicyCardKeys, activeAttemptGuardCardKeys, permanentFailureCardKeys);
        }

        public State(String readerKey, RegistrationState registrationState, String statusCode, String failedLayer,
                     String failureDetail, boolean tunnelReady, boolean imsRegistered, boolean voiceAvailable,
                     boolean messagingAvailable, String localIp, String epdgAddress, SimIdentity simIdentity,
                     ActiveCall activeCall, IncomingCall pendingIncoming, boolean audioMuted,
                     LocalAudioBridge.AudioRoute audioRoute, List<LocalCallRecord> callHistory,
                     List<LocalSmsRecord> smsMessages, String activeProxyName,
                     boolean desiredRegistered, boolean reconnecting, int reconnectAttempt, long nextRetryAtMs,
                     String registrationStage, String stageDetail, String pdnFamily, int sipStatusCode,
                     boolean permanentFailure, boolean endingUnknown, String uncertainCallId,
                     boolean staleCardSwapBlocked, boolean overridesHealthy, boolean manuallyStopped,
                     long carrierHoldoffUntilMs, String sessionIccid, String activeProxyId,
                     long sessionOwnershipGen, long sessionInsertionGen,
                     String sessionIncarnation, boolean carrierPolicyUnknown,
                     boolean globalPolicyUnknown, boolean policyStorageUnrecoverable,
                     Set<String> pendingPolicyCardKeys,
                     Set<String> activeAttemptGuardCardKeys,
                     Set<String> permanentFailureCardKeys) {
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
            this.registrationStage = registrationStage == null ? "stopped" : registrationStage;
            this.stageDetail = stageDetail == null ? "" : stageDetail;
            this.pdnFamily = pdnFamily == null ? "" : pdnFamily;
            this.sipStatusCode = sipStatusCode;
            this.permanentFailure = permanentFailure;
            this.endingUnknown = endingUnknown;
            this.uncertainCallId = uncertainCallId == null ? "" : uncertainCallId;
            this.staleCardSwapBlocked = staleCardSwapBlocked;
            this.overridesHealthy = overridesHealthy;
            this.manuallyStopped = manuallyStopped;
            this.carrierHoldoffUntilMs = carrierHoldoffUntilMs;
            this.sessionIccid = sessionIccid == null ? "" : sessionIccid;
            this.activeProxyId = activeProxyId == null ? LocalProxyPoolStore.MODE_DIRECT : activeProxyId;
            this.sessionOwnershipGen = sessionOwnershipGen;
            this.sessionInsertionGen = sessionInsertionGen;
            this.sessionIncarnation = sessionIncarnation == null ? "" : sessionIncarnation;
            this.carrierPolicyUnknown = carrierPolicyUnknown;
            this.globalPolicyUnknown = globalPolicyUnknown;
            this.policyStorageUnrecoverable = policyStorageUnrecoverable;
            this.pendingPolicyCardKeys = pendingPolicyCardKeys == null
                ? Collections.emptySet()
                : Collections.unmodifiableSet(new LinkedHashSet<>(pendingPolicyCardKeys));
            this.activeAttemptGuardCardKeys = activeAttemptGuardCardKeys == null
                ? Collections.emptySet()
                : Collections.unmodifiableSet(new LinkedHashSet<>(activeAttemptGuardCardKeys));
            this.permanentFailureCardKeys = permanentFailureCardKeys == null
                ? Collections.emptySet()
                : Collections.unmodifiableSet(new LinkedHashSet<>(permanentFailureCardKeys));
        }

        public boolean isCarrierPolicyUnknownFor(String iccid, String readerKey) {
            if (globalPolicyUnknown) return true;
            String cleanIccid = iccid == null ? "" : iccid.trim();
            if (!cleanIccid.isEmpty()) {
                return pendingPolicyCardKeys.contains(cardPolicyKey(cleanIccid, readerKey));
            }
            String cleanKey = readerKey == null ? "" : readerKey.trim();
            if (!cleanKey.isEmpty() && pendingPolicyCardKeys.contains("reader:" + cleanKey)) {
                return true;
            }
            return false;
        }

        public boolean isInFlightGuardActiveFor(String iccid, String readerKey) {
            String cleanIccid = iccid == null ? "" : iccid.trim();
            if (!cleanIccid.isEmpty()) {
                return activeAttemptGuardCardKeys.contains(cardPolicyKey(cleanIccid, readerKey));
            }
            String cleanKey = readerKey == null ? "" : readerKey.trim();
            if (!cleanKey.isEmpty() && activeAttemptGuardCardKeys.contains("reader:" + cleanKey)) {
                return true;
            }
            return false;
        }

        public boolean isPermanentFailureFor(String iccid, String readerKey) {
            String cleanIccid = iccid == null ? "" : iccid.trim();
            if (!cleanIccid.isEmpty()) {
                return permanentFailureCardKeys.contains(cardPolicyKey(cleanIccid, readerKey));
            }
            String cleanKey = readerKey == null ? "" : readerKey.trim();
            if (!cleanKey.isEmpty() && permanentFailureCardKeys.contains("reader:" + cleanKey)) {
                return true;
            }
            return permanentFailure && (cleanKey.isEmpty() || cleanKey.equals(this.readerKey));
        }

        public String sessionToken() {
            if (!imsRegistered || readerKey == null || readerKey.isEmpty() || sessionIncarnation.isEmpty()) return "";
            String card = !sessionIccid.isEmpty() ? sessionIccid : (simIdentity == null ? "" : simIdentity.iccid);
            return readerKey + "|" + card + "|" + sessionOwnershipGen + "|" + sessionInsertionGen + "|" + sessionIncarnation;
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
    private final Map<String, ObservedSimEntry> observedByReader = new LinkedHashMap<>();
    private final Map<String, Long> lastLocalUsbResetAtMs = new LinkedHashMap<>();
    private final Set<String> usbResetFastRetryUsed = new LinkedHashSet<>();
    private final Map<String, Long> carrierHoldoffUntilByCard = new LinkedHashMap<>();
    private final Map<String, PermanentFailureRecord> permanentFailuresByCard = new LinkedHashMap<>();
    private final AtomicReference<ReaderBusyState> busySnapshot = new AtomicReference<>(ReaderBusyState.IDLE);

    private static final String PROCESS_INCARNATION = UUID.randomUUID().toString().substring(0, 8);

    private String readerKey = "";
    private String sessionReaderKey = "";
    private long sessionOwnershipGen;
    private long sessionInsertionGen;
    private String sessionIncarnation = "";
    private String sessionIccid = "";
    private long runtimeHandle;
    private LocalAudioBridge audioBridge;
    private RegistrationState regState = RegistrationState.STOPPED;
    private String registrationStage = "stopped";
    private String stageDetail = "";
    private String statusCode = "stopped";
    private String failedLayer = "";
    private String failureDetail = "";
    private boolean tunnelReady;
    private boolean imsRegistered;
    private boolean voiceAvailable;
    private boolean messagingAvailable;
    private String localIp = "";
    private String pdnFamily = "";
    private String epdgAddress = "";
    private String activeProxyName = "";
    private String activeProxyId = LocalProxyPoolStore.MODE_DIRECT;
    private int sipStatusCode;
    private boolean permanentFailure;
    private boolean endingUnknown;
    private String uncertainCallId = "";
    private boolean staleCardSwapBlocked;
    private SimIdentity simIdentity = new SimIdentity("", "", "", "", "", "", false, "");
    private ActiveCall activeCall;
    private IncomingCall pendingIncoming;

    private Overrides overrides = Overrides.defaults();
    private boolean overridesHealthy = true;
    private boolean sessionFileHealthy = true;
    private boolean carrierPolicyPersistFailed = false;
    private boolean globalPolicyUnknown = false;
    private boolean dirtyMarkerNeedsFlush = false;
    private boolean slotNeedsFlush = false;
    private boolean unrecoverableDirtyPolicy = false;
    private final Set<String> pendingPolicyCards = new LinkedHashSet<>();
    private final Map<String, Long> pendingPolicyAttemptByCard = new LinkedHashMap<>();
    private final LinkedHashSet<String> committedGuardTxs = new LinkedHashSet<>();
    private final Predicate<File> fileDeleter;
    public volatile Runnable beforeTerminalReduceHook;
    public volatile java.util.function.Consumer<String> onSessionWrittenHook;
    private long pendingInFlightAttemptId;
    private long pendingInFlightHoldoffMs;
    private boolean pendingInFlightPermanent;
    private String pendingInFlightPermCode = "";
    private String pendingInFlightPermDetail = "";
    private int pendingInFlightSipCode;
    private String lastOverridesEncoded = "";
    private final File overridesFile;
    private final File sessionFile;
    private String lastSessionEncoded = "";
    private final LocalHistoryStore historyStore;
    private final LocalProxyPoolStore proxyPoolStore;
    private final ReconnectScheduler scheduler;
    private volatile java.util.function.BooleanSupplier externalCallBusyCheck;
    private boolean callOperationInFlight;
    private int smsInFlightCount;
    private boolean lifecycleTransitionInFlight;
    private long registerInFlightAttemptId;
    private long lastUsbApduFailureAttemptId;
    private String locallyCanceledDialId = "";

    private boolean desiredRegistered;
    private String desiredReaderKey = "";
    private String desiredCardId = "";
    private long desiredOwnershipGen;
    private long desiredInsertionGen;
    private volatile String volatileDesiredReaderKey = "";
    private String manualStopReaderKey = "";
    private String manualStopCardId = "";
    private int reconnectAttempt;
    private long nextRetryAtMs;
    private long activeCarrierHoldoffUntilMs;
    private long registeredSinceMs;
    private long opGeneration;
    private long attemptSeq;
    private long activeAttemptId;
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
        this(context, arbiter, bridge, hardwareAudioEnabled, customHistoryStore, customProxyPoolStore, customScheduler, null);
    }

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled,
                                 LocalHistoryStore customHistoryStore,
                                 LocalProxyPoolStore customProxyPoolStore,
                                 ReconnectScheduler customScheduler,
                                 File customSessionFile) {
        this(context, arbiter, bridge, hardwareAudioEnabled, customHistoryStore, customProxyPoolStore,
            customScheduler, customSessionFile, null);
    }

    public LocalVowifiController(Context context,
                                 UsbReaderArbiter arbiter,
                                 UsbReaderArbiter.CoreBridgeClient bridge,
                                 boolean hardwareAudioEnabled,
                                 LocalHistoryStore customHistoryStore,
                                 LocalProxyPoolStore customProxyPoolStore,
                                 ReconnectScheduler customScheduler,
                                 File customSessionFile,
                                 Predicate<File> customFileDeleter) {
        this.appContext = context == null ? null : context.getApplicationContext();
        this.arbiter = arbiter;
        this.bridge = bridge;
        this.hardwareAudioEnabled = hardwareAudioEnabled;
        this.fileDeleter = customFileDeleter != null ? customFileDeleter : File::delete;
        this.overridesFile = this.appContext == null ? null
            : new File(this.appContext.getNoBackupFilesDir(), "local-vowifi-overrides-v1.json");
        // Persist desired registration, manual-stop, carrier holdoffs & permanent failures across restarts.
        this.sessionFile = customSessionFile != null ? customSessionFile
            : ((this.appContext == null || !hardwareAudioEnabled) ? null
                : new File(this.appContext.getNoBackupFilesDir(), "local-vowifi-session-v1.json"));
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

    public JSONObject proxyPoolOp(JSONObject request) throws Exception {
        if (bridge == null) throw new IOException("Native core bridge unavailable");
        JSONObject req = request == null ? new JSONObject() : new JSONObject(request.toString());
        if (appContext != null && !req.has("dns_servers")) {
            req.put("dns_servers", new JSONArray(MddCoreBridge.activeDnsServersJson(appContext)));
        }
        String raw = bridge.proxyPoolOp(req.toString());
        return parseJson(raw, "Proxy pool operation failed");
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

    public boolean isOverridesHealthy() {
        synchronized (stateLock) {
            return overridesHealthy;
        }
    }

    private static void writeAtomicUtf8(File target, String content) throws IOException {
        if (target.isDirectory()) {
            throw new IOException("Atomic write target is a directory: " + target.getPath());
        }
        File parent = target.getParentFile();
        if (parent != null && !parent.exists()) {
            //noinspection ResultOfMethodCallIgnored
            parent.mkdirs();
        }
        File staged = new File(target.getPath() + ".new");
        try (FileOutputStream fos = new FileOutputStream(staged)) {
            fos.write(content.getBytes(StandardCharsets.UTF_8));
            fos.getFD().sync();
        }
        try {
            Files.move(staged.toPath(), target.toPath(),
                StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
        } catch (AtomicMoveNotSupportedException fallback) {
            try {
                Files.move(staged.toPath(), target.toPath(), StandardCopyOption.REPLACE_EXISTING);
            } catch (IOException moveErr) {
                //noinspection ResultOfMethodCallIgnored
                staged.delete();
                throw new IOException("Atomic file replace failed: " + moveErr.getMessage(), moveErr);
            }
        } catch (IOException moveErr) {
            //noinspection ResultOfMethodCallIgnored
            staged.delete();
            throw new IOException("Atomic rename failed: " + moveErr.getMessage(), moveErr);
        }
    }

    private File policyDirtyFile() {
        if (sessionFile == null) return null;
        return new File(sessionFile.getParentFile(), sessionFile.getName() + ".policy-dirty");
    }

    private File policyIncompleteFile() {
        if (sessionFile == null) return null;
        return new File(sessionFile.getParentFile(), sessionFile.getName() + ".policy-incomplete");
    }

    private File policySlotFile() {
        if (sessionFile == null) return null;
        return new File(sessionFile.getParentFile(), sessionFile.getName() + ".policy-slot");
    }

    private static final class PolicySlotParseResult {
        final Set<String> cardKeys = new LinkedHashSet<>();
        final Map<String, Long> holdoffUntilByCard = new LinkedHashMap<>();
        final Map<String, PermanentFailureRecord> permanentByCard = new LinkedHashMap<>();
        final Set<String> committedTxIds = new LinkedHashSet<>();
        final Map<String, Set<String>> committedTxIdsByCard = new LinkedHashMap<>();
        boolean corrupt;
    }

    private static String encodeHexUtf8(String value, int maxBytes) {
        if (value == null || value.isEmpty()) return "";
        byte[] raw = value.getBytes(StandardCharsets.UTF_8);
        int len = raw.length;
        if (len > maxBytes) {
            // Trim on UTF-8 character boundary so decodeHexUtf8 never produces invalid sequences.
            StringBuilder trimmed = new StringBuilder();
            int used = 0;
            for (int i = 0; i < value.length(); ) {
                int cp = value.codePointAt(i);
                int charCount = Character.charCount(cp);
                byte[] chunk = value.substring(i, i + charCount).getBytes(StandardCharsets.UTF_8);
                if (used + chunk.length > maxBytes) break;
                trimmed.append(value, i, i + charCount);
                used += chunk.length;
                i += charCount;
            }
            raw = trimmed.toString().getBytes(StandardCharsets.UTF_8);
            len = raw.length;
        }
        StringBuilder hex = new StringBuilder(len * 2);
        for (int i = 0; i < len; i++) {
            hex.append(String.format(Locale.ROOT, "%02x", raw[i] & 0xFF));
        }
        return hex.toString();
    }

    private static String decodeHexUtf8(String hex) {
        if (hex == null) return null;
        if (hex.isEmpty()) return "";
        if ((hex.length() & 1) != 0) return null;
        byte[] out = new byte[hex.length() / 2];
        for (int i = 0; i < out.length; i++) {
            int hi = Character.digit(hex.charAt(i * 2), 16);
            int lo = Character.digit(hex.charAt(i * 2 + 1), 16);
            if (hi < 0 || lo < 0) return null;
            out[i] = (byte) ((hi << 4) | lo);
        }
        return new String(out, StandardCharsets.UTF_8);
    }

    private static byte[] buildPolicySlotFrame(String payloadLines) {
        byte[] payloadBytes = payloadLines.getBytes(StandardCharsets.UTF_8);
        // Trailer: "slot:end:" (9) + padSpaces + "|crc32=" (7) + 8hex + "\n" (1) = 25 + padSpaces bytes.
        int trailerFixed = 25;
        if (payloadBytes.length + trailerFixed > POLICY_SLOT_BYTES) {
            return null;
        }
        int padSpaces = POLICY_SLOT_BYTES - payloadBytes.length - trailerFixed;
        StringBuilder endBody = new StringBuilder(9 + padSpaces);
        endBody.append("slot:end:");
        for (int i = 0; i < padSpaces; i++) {
            endBody.append(' ');
        }
        String trailer = endBody + "|crc32=" + dirtyRecordCrc32Hex(endBody.toString()) + "\n";
        byte[] full = (payloadLines + trailer).getBytes(StandardCharsets.UTF_8);
        return full.length == POLICY_SLOT_BYTES ? full : null;
    }

    private static void writePolicySlotBytes(File slot, byte[] frame) throws IOException {
        if (frame == null || frame.length != POLICY_SLOT_BYTES) {
            throw new IOException("Invalid policy slot frame size");
        }
        File parent = slot.getParentFile();
        if (parent != null && !parent.exists()) {
            //noinspection ResultOfMethodCallIgnored
            parent.mkdirs();
        }
        try (RandomAccessFile raf = new RandomAccessFile(slot, "rw")) {
            if (raf.length() != POLICY_SLOT_BYTES) {
                raf.setLength(POLICY_SLOT_BYTES);
            }
            raf.seek(0L);
            raf.write(frame, 0, POLICY_SLOT_BYTES);
            raf.getFD().sync();
        }
    }

    private void writePolicySlotCleanLocked(File slot) throws IOException {
        String cleanLine = "slot:clean|crc32=" + dirtyRecordCrc32Hex("slot:clean") + "\n";
        writePolicySlotBytes(slot, buildPolicySlotFrame(cleanLine));
    }

    private void ensurePolicySlotProvisionedLocked() throws IOException {
        File slot = policySlotFile();
        if (slot == null) return;
        if (!slot.exists()) {
            writePolicySlotCleanLocked(slot);
            return;
        }
        if (!slot.isFile() || !slot.canWrite()) {
            throw new IOException("Policy recovery slot is not writable: " + slot.getName());
        }
        if (!slotNeedsFlush && slot.length() != POLICY_SLOT_BYTES) {
            writePolicySlotCleanLocked(slot);
        }
    }

    private static PolicySlotParseResult readPolicySlot(File slot) {
        PolicySlotParseResult res = new PolicySlotParseResult();
        if (slot == null || !slot.exists()) return res;
        try (FileInputStream in = new FileInputStream(slot);
             ByteArrayOutputStream out = new ByteArrayOutputStream(POLICY_SLOT_BYTES)) {
            byte[] buf = new byte[1024];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > POLICY_SLOT_BYTES) {
                    res.corrupt = true;
                    return res;
                }
                out.write(buf, 0, n);
            }
            if (out.size() != POLICY_SLOT_BYTES) {
                res.corrupt = true;
                return res;
            }
            String text = new String(out.toByteArray(), StandardCharsets.UTF_8);
            if (!text.endsWith("\n")) {
                res.corrupt = true;
                return res;
            }
            String[] rawLines = text.split("\n", -1);
            if (rawLines.length < 3 || !rawLines[rawLines.length - 1].isEmpty()) {
                res.corrupt = true;
                return res;
            }
            String endLine = rawLines[rawLines.length - 2];
            int endCrcIdx = endLine.lastIndexOf("|crc32=");
            if (endCrcIdx <= 0) {
                res.corrupt = true;
                return res;
            }
            String endBody = endLine.substring(0, endCrcIdx);
            String endExpected = endLine.substring(endCrcIdx + "|crc32=".length()).toLowerCase(Locale.ROOT);
            if (endExpected.length() != 8 || !dirtyRecordCrc32Hex(endBody).equals(endExpected)
                    || !endBody.startsWith("slot:end:")) {
                res.corrupt = true;
                return res;
            }
            for (int i = "slot:end:".length(); i < endBody.length(); i++) {
                if (endBody.charAt(i) != ' ') {
                    res.corrupt = true;
                    return res;
                }
            }
            int payloadCount = rawLines.length - 2;
            for (int li = 0; li < payloadCount; li++) {
                String line = rawLines[li];
                int crcIdx = line.lastIndexOf("|crc32=");
                if (crcIdx <= 0) {
                    res.corrupt = true;
                    return res;
                }
                String body = line.substring(0, crcIdx);
                String expectedCrc = line.substring(crcIdx + "|crc32=".length()).toLowerCase(Locale.ROOT);
                if (expectedCrc.length() != 8 || !dirtyRecordCrc32Hex(body).equals(expectedCrc)) {
                    res.corrupt = true;
                    return res;
                }
                if ("slot:clean".equals(body)) {
                    if (payloadCount != 1) {
                        res.corrupt = true;
                    }
                    return res;
                }
                if ("slot:overflow".equals(body) || !body.startsWith("slot:dirty:")) {
                    res.corrupt = true;
                    return res;
                }
                String rest = body.substring("slot:dirty:".length());
                int sep = rest.indexOf(':');
                if (sep <= 0 || sep + 1 >= rest.length()) {
                    res.corrupt = true;
                    return res;
                }
                String payload = rest.substring(sep + 1);
                String[] parts = payload.split("\\|", -1);
                String ck = parts[0];
                if (!isValidPolicyCardKey(ck)) {
                    res.corrupt = true;
                    return res;
                }
                long parsedUntil = 0L;
                PermanentFailureRecord parsedPerm = null;
                Set<String> lineTxs = new LinkedHashSet<>();
                for (int i = 1; i < parts.length; i++) {
                    String tok = parts[i];
                    if (tok.startsWith("until=")) {
                        String rawNum = tok.substring("until=".length());
                        if (!rawNum.equals(rawNum.trim())) {
                            res.corrupt = true;
                            return res;
                        }
                        long v = Long.parseLong(rawNum);
                        if (v <= 0L) {
                            res.corrupt = true;
                            return res;
                        }
                        if (v > parsedUntil) parsedUntil = v;
                    } else if (tok.startsWith("tx=")) {
                        String tx = tok.substring("tx=".length());
                        if (!isValidTokenId(tx)) {
                            res.corrupt = true;
                            return res;
                        }
                        lineTxs.add(tx);
                    } else if (tok.startsWith("perm=")) {
                        String[] pFields = tok.substring("perm=".length()).split(":", -1);
                        if (pFields.length != 3) {
                            res.corrupt = true;
                            return res;
                        }
                        int sip = Integer.parseInt(pFields[0]);
                        if (sip < 0) {
                            res.corrupt = true;
                            return res;
                        }
                        String pCode = decodeHexUtf8(pFields[1]);
                        String pDetail = decodeHexUtf8(pFields[2]);
                        if (pCode == null || pDetail == null) {
                            res.corrupt = true;
                            return res;
                        }
                        parsedPerm = new PermanentFailureRecord(pCode, pDetail, sip);
                    } else {
                        res.corrupt = true;
                        return res;
                    }
                }
                res.cardKeys.add(ck);
                if (parsedUntil > 0L) {
                    Long prev = res.holdoffUntilByCard.get(ck);
                    if (prev == null || parsedUntil > prev) {
                        res.holdoffUntilByCard.put(ck, parsedUntil);
                    }
                }
                if (parsedPerm != null) {
                    res.permanentByCard.put(ck, parsedPerm);
                }
                if (!lineTxs.isEmpty()) {
                    res.committedTxIds.addAll(lineTxs);
                    Set<String> cardTxs = res.committedTxIdsByCard.computeIfAbsent(ck, k -> new LinkedHashSet<>());
                    cardTxs.addAll(lineTxs);
                }
            }
            if (res.cardKeys.isEmpty()) {
                res.corrupt = true;
            }
        } catch (Exception unreadable) {
            res.corrupt = true;
        }
        return res;
    }

    private boolean writePolicySlotDirtyLocked(String reason, String ck, String newTxId) {
        File slot = policySlotFile();
        if (slot == null || !slot.exists() || !slot.isFile() || !isValidPolicyCardKey(ck)) {
            return false;
        }
        PolicySlotParseResult existing = readPolicySlot(slot);
        if (existing.corrupt) {
            return false;
        }
        long now = scheduler.nowMs();
        String safeReason = (reason == null || reason.trim().isEmpty())
            ? "policy"
            : reason.trim().replace(':', '_').replace('|', '_').replace('\n', '_').replace('\r', '_');
        Set<String> dirtyCards = new LinkedHashSet<>(existing.cardKeys);
        dirtyCards.addAll(pendingPolicyCards);
        dirtyCards.add(ck);
        StringBuilder payload = new StringBuilder();
        for (String cardKey : dirtyCards) {
            if (!isValidPolicyCardKey(cardKey)) return false;
            String recReason = cardKey.equals(ck) ? safeReason : "retained";
            StringBuilder lineBody = new StringBuilder();
            lineBody.append("slot:dirty:").append(recReason).append(':').append(cardKey);
            long deadline = 0L;
            Long existingDl = existing.holdoffUntilByCard.get(cardKey);
            if (existingDl != null && existingDl.longValue() > now) deadline = existingDl.longValue();
            Long memDl = carrierHoldoffUntilByCard.get(cardKey);
            if (memDl != null && memDl.longValue() > now && memDl.longValue() > deadline) deadline = memDl.longValue();
            if (deadline > now) {
                lineBody.append("|until=").append(deadline);
            }
            PermanentFailureRecord perm = permanentFailuresByCard.get(cardKey);
            if (perm == null) perm = existing.permanentByCard.get(cardKey);
            if (perm != null) {
                lineBody.append("|perm=")
                    .append(Math.max(0, perm.sipCode)).append(':')
                    .append(encodeHexUtf8(perm.code, 48)).append(':')
                    .append(encodeHexUtf8(perm.detail, 96));
            }
            LinkedHashSet<String> cardTxs = new LinkedHashSet<>();
            Set<String> prevTxs = existing.committedTxIdsByCard.get(cardKey);
            if (prevTxs != null) {
                for (String t : prevTxs) {
                    if (isValidTokenId(t)) {
                        cardTxs.remove(t);
                        cardTxs.add(t);
                    }
                }
            }
            if (cardKey.equals(ck) && isValidTokenId(newTxId)) {
                cardTxs.remove(newTxId);
                cardTxs.add(newTxId);
            }
            while (cardTxs.size() > MAX_SLOT_TXS_PER_CARD) {
                Iterator<String> it = cardTxs.iterator();
                if (!it.hasNext()) break;
                it.next();
                it.remove();
            }
            for (String t : cardTxs) {
                lineBody.append("|tx=").append(t);
            }
            payload.append(lineBody).append("|crc32=").append(dirtyRecordCrc32Hex(lineBody.toString())).append('\n');
        }
        byte[] frame = buildPolicySlotFrame(payload.toString());
        if (frame == null) {
            try {
                String ovLine = "slot:overflow|crc32=" + dirtyRecordCrc32Hex("slot:overflow") + "\n";
                writePolicySlotBytes(slot, buildPolicySlotFrame(ovLine));
            } catch (IOException ignored) {
            }
            return false;
        }
        try {
            writePolicySlotBytes(slot, frame);
            return true;
        } catch (IOException ignored) {
            return false;
        }
    }

    private void mergeSlotPolicyLocked(PolicySlotParseResult slotParse) {
        if (slotParse == null) return;
        long now = scheduler.nowMs();
        if (slotParse.corrupt) {
            unrecoverableDirtyPolicy = true;
        }
        if (!slotParse.cardKeys.isEmpty()) {
            pendingPolicyCards.addAll(slotParse.cardKeys);
            slotNeedsFlush = true;
            dirtyMarkerNeedsFlush = true;
        }
        for (Map.Entry<String, Long> e : slotParse.holdoffUntilByCard.entrySet()) {
            long until = e.getValue() == null ? 0L : e.getValue().longValue();
            if (until > now) {
                Long prev = carrierHoldoffUntilByCard.get(e.getKey());
                if (prev == null || until > prev) {
                    carrierHoldoffUntilByCard.put(e.getKey(), until);
                }
            }
        }
        for (Map.Entry<String, PermanentFailureRecord> e : slotParse.permanentByCard.entrySet()) {
            if (e.getValue() != null && !permanentFailuresByCard.containsKey(e.getKey())) {
                permanentFailuresByCard.put(e.getKey(), e.getValue());
            }
        }
        if (!slotParse.corrupt) {
            for (String tx : slotParse.committedTxIds) {
                recordCommittedGuardTxLocked(tx);
            }
        }
    }

    private boolean deleteFile(File f) {
        if (f == null || !f.exists()) return true;
        return fileDeleter.test(f);
    }

    private static String newGuardTokenId() {
        return UUID.randomUUID().toString().replace("-", "").toLowerCase(Locale.ROOT);
    }

    private static boolean isValidTokenId(String token) {
        if (token == null || token.length() != 32) return false;
        for (int i = 0; i < token.length(); i++) {
            char c = token.charAt(i);
            boolean hex = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f');
            if (!hex) return false;
        }
        return true;
    }

    private void recordCommittedGuardTxLocked(String txId) {
        if (!isValidTokenId(txId)) return;
        committedGuardTxs.remove(txId);
        committedGuardTxs.add(txId);
        while (committedGuardTxs.size() > MAX_COMMITTED_GUARD_TXS) {
            Iterator<String> it = committedGuardTxs.iterator();
            if (!it.hasNext()) break;
            it.next();
            it.remove();
        }
    }

    private static void addBoundedToken(Set<String> set, String token) {
        if (!isValidTokenId(token)) return;
        set.remove(token);
        set.add(token);
        while (set.size() > MAX_COMMITTED_GUARD_TXS) {
            Iterator<String> it = set.iterator();
            if (!it.hasNext()) break;
            it.next();
            it.remove();
        }
    }

    private boolean writeIncompletePolicyGuardLocked(String reason, String ck, String txId) {
        File guard = policyIncompleteFile();
        if (guard == null || !isValidPolicyCardKey(ck) || !isValidTokenId(txId)) return false;
        String safeReason = (reason == null || reason.trim().isEmpty())
            ? "policy"
            : reason.trim().replace(':', '_').replace('|', '_').replace('\n', '_').replace('\r', '_');
        String body = "incomplete:" + safeReason + ":" + ck + "|tx=" + txId;
        String payload = body + "|crc32=" + dirtyRecordCrc32Hex(body) + "\n";
        try (FileOutputStream fos = new FileOutputStream(guard, false)) {
            fos.write(payload.getBytes(StandardCharsets.UTF_8));
            fos.getFD().sync();
            return true;
        } catch (IOException ignored) {
            return false;
        }
    }

    private boolean deleteIncompletePolicyGuardLocked() {
        return deleteFile(policyIncompleteFile());
    }

    private static final class IncompleteGuardParseResult {
        String cardKey = "";
        String txId = "";
        boolean corrupt;
    }

    private static IncompleteGuardParseResult readIncompletePolicyGuard(File guard) {
        IncompleteGuardParseResult res = new IncompleteGuardParseResult();
        if (guard == null || !guard.exists()) return res;
        try (FileInputStream in = new FileInputStream(guard);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[512];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > MAX_SESSION_FILE_BYTES) {
                    res.corrupt = true;
                    return res;
                }
                out.write(buf, 0, n);
            }
            String text = new String(out.toByteArray(), StandardCharsets.UTF_8);
            if (text.isEmpty() || !text.endsWith("\n")) {
                res.corrupt = true;
                return res;
            }
            String[] lines = text.split("\n", -1);
            if (lines.length != 2 || !lines[1].isEmpty()) {
                res.corrupt = true;
                return res;
            }
            String line = lines[0].trim();
            int crcIdx = line.lastIndexOf("|crc32=");
            if (crcIdx <= 0) {
                res.corrupt = true;
                return res;
            }
            String body = line.substring(0, crcIdx);
            String expectedCrc = line.substring(crcIdx + "|crc32=".length()).trim().toLowerCase(Locale.ROOT);
            if (expectedCrc.length() != 8 || !dirtyRecordCrc32Hex(body).equals(expectedCrc)) {
                res.corrupt = true;
                return res;
            }
            if (!body.startsWith("incomplete:")) {
                res.corrupt = true;
                return res;
            }
            String rest = body.substring("incomplete:".length());
            int sep = rest.indexOf(':');
            if (sep <= 0 || sep + 1 >= rest.length()) {
                res.corrupt = true;
                return res;
            }
            String payload = rest.substring(sep + 1);
            String[] parts = payload.split("\\|", -1);
            if (parts.length != 2) {
                res.corrupt = true;
                return res;
            }
            String ck = parts[0];
            String txTok = parts[1];
            if (!isValidPolicyCardKey(ck) || !txTok.startsWith("tx=")) {
                res.corrupt = true;
                return res;
            }
            String tx = txTok.substring("tx=".length());
            if (!isValidTokenId(tx)) {
                res.corrupt = true;
                return res;
            }
            res.cardKey = ck;
            res.txId = tx;
            return res;
        } catch (Exception unreadable) {
            res.corrupt = true;
            return res;
        }
    }

    private static final class DirtyMarkerParseResult {
        final Set<String> cardKeys = new LinkedHashSet<>();
        final Map<String, Long> holdoffUntilByCard = new LinkedHashMap<>();
        final Set<String> committedTxIds = new LinkedHashSet<>();
        final Map<String, Set<String>> committedTxIdsByCard = new LinkedHashMap<>();
        boolean hasUnidentified;
    }

    private static boolean isValidPolicyCardKey(String ck) {
        if (ck == null || !ck.equals(ck.trim())) return false;
        if (ck.indexOf('\n') >= 0 || ck.indexOf('\r') >= 0 || ck.indexOf('|') >= 0) return false;
        if (ck.startsWith("card:")) {
            String id = ck.substring("card:".length());
            return !id.isEmpty() && id.equals(id.trim());
        }
        if (ck.startsWith("reader:")) {
            String id = ck.substring("reader:".length());
            return !id.isEmpty() && id.equals(id.trim());
        }
        return false;
    }

    private static String dirtyRecordCrc32Hex(String body) {
        CRC32 crc = new CRC32();
        crc.update(body.getBytes(StandardCharsets.UTF_8));
        return String.format(Locale.ROOT, "%08x", crc.getValue());
    }

    private boolean appendDirtyPolicyMarkerLocked(String reason, String ck, String txId) {
        Long holdoffUntil = carrierHoldoffUntilByCard.get(ck);
        return appendDirtyPolicyMarkerLocked(reason, ck, holdoffUntil == null ? 0L : holdoffUntil.longValue(), txId);
    }

    private boolean appendDirtyPolicyMarkerLocked(String reason, String ck, long holdoffUntilMs,
                                                  String txId) {
        File dirty = policyDirtyFile();
        if (dirty == null || !isValidPolicyCardKey(ck)) return false;
        String safeReason = (reason == null || reason.trim().isEmpty())
            ? "policy"
            : reason.trim().replace(':', '_').replace('|', '_').replace('\n', '_').replace('\r', '_');
        StringBuilder body = new StringBuilder();
        body.append("dirty:").append(safeReason).append(':').append(ck);
        if (holdoffUntilMs > 0L) {
            body.append("|until=").append(holdoffUntilMs);
        }
        if (isValidTokenId(txId)) {
            body.append("|tx=").append(txId);
        }
        String record = body.toString() + "|crc32=" + dirtyRecordCrc32Hex(body.toString()) + "\n";
        byte[] recordBytes = record.getBytes(StandardCharsets.UTF_8);
        if (recordBytes.length > MAX_SESSION_FILE_BYTES) {
            return false;
        }
        if (dirty.exists() && dirty.length() + recordBytes.length > MAX_SESSION_FILE_BYTES) {
            return compactDirtyPolicyMarkerLocked(dirty, safeReason, ck, holdoffUntilMs, txId);
        }
        try (FileOutputStream fos = new FileOutputStream(dirty, true)) {
            fos.write(recordBytes);
            fos.getFD().sync();
            return true;
        } catch (IOException ignored) {
            return false;
        }
    }

    private boolean compactDirtyPolicyMarkerLocked(File dirty, String newReason, String newCk,
                                                   long newHoldoffUntilMs, String newTxId) {
        DirtyMarkerParseResult existing = readDirtyPolicyMarker(dirty);
        if (existing.hasUnidentified) {
            // Never overwrite an already-corrupted dirty marker; fail closed so caller preserves bytes.
            return false;
        }
        long now = scheduler.nowMs();
        // Compact ONLY pending/dirty cards (existing dirty marker entries, pendingPolicyCards, and newCk).
        // Never sweep unrelated clean cards already persisted in session.json into .policy-dirty!
        Set<String> dirtyCards = new LinkedHashSet<>(existing.cardKeys);
        dirtyCards.addAll(pendingPolicyCards);
        dirtyCards.add(newCk);
        Map<String, Long> mergedDeadlines = new LinkedHashMap<>();
        for (Map.Entry<String, Long> e : existing.holdoffUntilByCard.entrySet()) {
            if (dirtyCards.contains(e.getKey()) && e.getValue() != null && e.getValue().longValue() > now) {
                mergedDeadlines.put(e.getKey(), e.getValue());
            }
        }
        for (String cardKey : dirtyCards) {
            Long memDl = carrierHoldoffUntilByCard.get(cardKey);
            if (memDl != null && memDl.longValue() > now) {
                Long prev = mergedDeadlines.get(cardKey);
                if (prev == null || memDl.longValue() > prev.longValue()) {
                    mergedDeadlines.put(cardKey, memDl);
                }
            }
        }
        if (newHoldoffUntilMs > now) {
            Long prev = mergedDeadlines.get(newCk);
            if (prev == null || newHoldoffUntilMs > prev.longValue()) {
                mergedDeadlines.put(newCk, newHoldoffUntilMs);
            }
        }
        StringBuilder compacted = new StringBuilder();
        for (String cardKey : dirtyCards) {
            if (!isValidPolicyCardKey(cardKey)) return false;
            String recReason = cardKey.equals(newCk) ? newReason : "compacted";
            StringBuilder lineBody = new StringBuilder();
            lineBody.append("dirty:").append(recReason).append(':').append(cardKey);
            Long dl = mergedDeadlines.get(cardKey);
            if (dl != null && dl.longValue() > now) {
                lineBody.append("|until=").append(dl.longValue());
            }
            Set<String> cardTxs = new LinkedHashSet<>();
            Set<String> prevTxs = existing.committedTxIdsByCard.get(cardKey);
            if (prevTxs != null) {
                for (String t : prevTxs) addBoundedToken(cardTxs, t);
            }
            if (cardKey.equals(newCk)) {
                addBoundedToken(cardTxs, newTxId);
            }
            for (String t : cardTxs) {
                lineBody.append("|tx=").append(t);
            }
            compacted.append(lineBody).append("|crc32=").append(dirtyRecordCrc32Hex(lineBody.toString())).append('\n');
        }
        String text = compacted.toString();
        if (text.getBytes(StandardCharsets.UTF_8).length > MAX_SESSION_FILE_BYTES) {
            return false;
        }
        try {
            writeAtomicUtf8(dirty, text);
            return true;
        } catch (IOException ignored) {
            return false;
        }
    }

    private static DirtyMarkerParseResult readDirtyPolicyMarker(File dirty) {
        DirtyMarkerParseResult res = new DirtyMarkerParseResult();
        if (dirty == null || !dirty.exists()) return res;
        try (FileInputStream in = new FileInputStream(dirty);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[512];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > MAX_SESSION_FILE_BYTES) {
                    res.hasUnidentified = true;
                    return res;
                }
                out.write(buf, 0, n);
            }
            String text = new String(out.toByteArray(), StandardCharsets.UTF_8);
            if (text.isEmpty() || !text.endsWith("\n")) {
                // Partial/truncated write without terminating newline: NEVER trust truncated tail!
                res.hasUnidentified = true;
            }
            String[] rawLines = text.split("\n", -1);
            // Only parse lines strictly terminated by '\n' (elements 0 .. rawLines.length - 2).
            int completeCount = rawLines.length - 1;
            int nonEmptyLines = 0;
            for (int li = 0; li < completeCount; li++) {
                String line = rawLines[li].trim();
                if (line.isEmpty()) continue;
                nonEmptyLines++;
                int crcIdx = line.lastIndexOf("|crc32=");
                if (crcIdx <= 0) {
                    res.hasUnidentified = true;
                    continue;
                }
                String body = line.substring(0, crcIdx);
                String expectedCrc = line.substring(crcIdx + "|crc32=".length()).trim().toLowerCase(Locale.ROOT);
                if (expectedCrc.length() != 8 || !dirtyRecordCrc32Hex(body).equals(expectedCrc)) {
                    res.hasUnidentified = true;
                    continue;
                }
                if (!body.startsWith("dirty:")) {
                    res.hasUnidentified = true;
                    continue;
                }
                String rest = body.substring("dirty:".length());
                int sep = rest.indexOf(':');
                if (sep <= 0 || sep + 1 >= rest.length()) {
                    res.hasUnidentified = true;
                    continue;
                }
                String payload = rest.substring(sep + 1);
                String[] parts = payload.split("\\|", -1);
                String ck = parts[0];
                if (!isValidPolicyCardKey(ck)) {
                    res.hasUnidentified = true;
                    continue;
                }
                boolean metaValid = true;
                long parsedUntil = 0L;
                Set<String> lineTxs = new LinkedHashSet<>();
                for (int i = 1; i < parts.length; i++) {
                    String tok = parts[i];
                    if (tok.startsWith("until=")) {
                        try {
                            String rawNum = tok.substring("until=".length());
                            if (!rawNum.equals(rawNum.trim())) {
                                metaValid = false;
                                break;
                            }
                            long v = Long.parseLong(rawNum);
                            if (v <= 0L) {
                                metaValid = false;
                                break;
                            }
                            if (v > parsedUntil) parsedUntil = v;
                        } catch (NumberFormatException nfe) {
                            metaValid = false;
                            break;
                        }
                    } else if (tok.startsWith("tx=")) {
                        String tx = tok.substring("tx=".length());
                        if (!isValidTokenId(tx)) {
                            metaValid = false;
                            break;
                        }
                        lineTxs.add(tx);
                    } else if (tok.startsWith("stx=")) {
                        // Backward compatibility: accept valid legacy stx tokens from v339 dirty markers.
                        String stx = tok.substring("stx=".length());
                        if (!isValidTokenId(stx)) {
                            metaValid = false;
                            break;
                        }
                    } else {
                        metaValid = false;
                        break;
                    }
                }
                if (!metaValid) {
                    res.hasUnidentified = true;
                    continue;
                }
                res.cardKeys.add(ck);
                if (parsedUntil > 0L) {
                    Long prev = res.holdoffUntilByCard.get(ck);
                    if (prev == null || parsedUntil > prev) {
                        res.holdoffUntilByCard.put(ck, parsedUntil);
                    }
                }
                if (!lineTxs.isEmpty()) {
                    res.committedTxIds.addAll(lineTxs);
                    Set<String> cardTxs = res.committedTxIdsByCard.computeIfAbsent(ck, k -> new LinkedHashSet<>());
                    cardTxs.addAll(lineTxs);
                }
            }
            if (nonEmptyLines == 0) {
                res.hasUnidentified = true;
            }
        } catch (Exception unreadable) {
            res.hasUnidentified = true;
        }
        return res;
    }

    private void mergeDirtyHoldoffsLocked(DirtyMarkerParseResult dirtyParse) {
        if (dirtyParse == null) return;
        long now = scheduler.nowMs();
        if (dirtyParse.hasUnidentified) {
            unrecoverableDirtyPolicy = true;
        }
        for (Map.Entry<String, Long> e : dirtyParse.holdoffUntilByCard.entrySet()) {
            long until = e.getValue() == null ? 0L : e.getValue().longValue();
            if (until > now) {
                Long prev = carrierHoldoffUntilByCard.get(e.getKey());
                if (prev == null || until > prev) {
                    carrierHoldoffUntilByCard.put(e.getKey(), until);
                }
            }
        }
    }

    public boolean isSessionFileHealthy() {
        synchronized (stateLock) {
            return sessionFileHealthy && !carrierPolicyPersistFailed && !globalPolicyUnknown
                && pendingPolicyCards.isEmpty() && !dirtyMarkerNeedsFlush && !slotNeedsFlush;
        }
    }

    private boolean isCardPolicyUnverifiedLocked(String iccid, String key) {
        if (!sessionFileHealthy || carrierPolicyPersistFailed || globalPolicyUnknown) return true;
        return pendingPolicyCards.contains(cardPolicyKey(iccid, key));
    }

    public void saveOverridesChecked(Overrides next) throws IOException {
        if (next == null) return;
        final String encoded;
        try {
            encoded = next.toJson().toString();
        } catch (JSONException e) {
            throw new IOException("Invalid VoWiFi overrides", e);
        }
        synchronized (stateLock) {
            if (overridesFile != null && !encoded.equals(lastOverridesEncoded)) {
                writeAtomicUtf8(overridesFile, encoded);
                lastOverridesEncoded = encoded;
            }
            this.overrides = next;
            this.overridesHealthy = true;
        }
        notifyListeners();
    }

    public void saveOverrides(Overrides next) {
        try {
            saveOverridesChecked(next);
        } catch (IOException ignored) {
            // Do not publish unpersisted overrides into memory on disk write failure.
        }
    }

    private void loadOverrides() {
        if (overridesFile == null || !overridesFile.exists()) {
            synchronized (stateLock) {
                overridesHealthy = true;
            }
            return;
        }
        try (FileInputStream in = new FileInputStream(overridesFile);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[2048];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > 64 * 1024) {
                    throw new IOException("VoWiFi overrides file too large");
                }
                out.write(buf, 0, n);
            }
            String raw = new String(out.toByteArray(), StandardCharsets.UTF_8);
            Overrides parsed = Overrides.fromJson(new JSONObject(raw));
            synchronized (stateLock) {
                overrides = parsed;
                lastOverridesEncoded = raw;
                overridesHealthy = true;
            }
        } catch (Exception unreadable) {
            synchronized (stateLock) {
                overrides = Overrides.defaults();
                lastOverridesEncoded = "";
                overridesHealthy = false;
            }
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

    public String resolveCarrierCompatJson(JSONObject config) {
        if (bridge == null) return "{\"ok\":false}";
        return bridge.vowifiResolveCarrierCompat(config == null ? "{}" : config.toString());
    }

    private void loadSessionIntent() {
        File dirty = policyDirtyFile();
        boolean dirtyExists = dirty != null && dirty.exists();
        File incomplete = policyIncompleteFile();
        boolean incompleteExists = incomplete != null && incomplete.exists();
        File slot = policySlotFile();
        boolean slotExists = slot != null && slot.exists();
        DirtyMarkerParseResult dirtyParse = dirtyExists ? readDirtyPolicyMarker(dirty) : new DirtyMarkerParseResult();
        IncompleteGuardParseResult incompleteParse = incompleteExists
            ? readIncompletePolicyGuard(incomplete) : new IncompleteGuardParseResult();
        PolicySlotParseResult slotParse = slotExists ? readPolicySlot(slot) : new PolicySlotParseResult();
        boolean slotHasDirty = !slotParse.cardKeys.isEmpty();
        if (sessionFile == null || !sessionFile.exists()) {
            boolean incompleteMatched = incompleteExists && !incompleteParse.corrupt
                && ((dirtyExists && !dirtyParse.hasUnidentified && dirtyParse.committedTxIds.contains(incompleteParse.txId))
                    || (slotExists && !slotParse.corrupt && slotParse.committedTxIds.contains(incompleteParse.txId)));
            boolean incompleteUnmatched = incompleteExists && !incompleteMatched;
            synchronized (stateLock) {
                desiredRegistered = false;
                desiredReaderKey = "";
                desiredCardId = "";
                volatileDesiredReaderKey = "";
                pendingPolicyCards.clear();
                pendingPolicyAttemptByCard.clear();
                committedGuardTxs.clear();
                slotNeedsFlush = false;
                if (incompleteMatched) {
                    recordCommittedGuardTxLocked(incompleteParse.txId);
                    deleteFile(incomplete);
                }
                unrecoverableDirtyPolicy = incompleteUnmatched || slotParse.corrupt;
                if (dirtyExists || incompleteUnmatched || slotHasDirty || slotParse.corrupt) {
                    if (dirtyExists) {
                        pendingPolicyCards.addAll(dirtyParse.cardKeys);
                        mergeDirtyHoldoffsLocked(dirtyParse);
                        if (!dirtyParse.hasUnidentified) {
                            for (String tx : dirtyParse.committedTxIds) {
                                recordCommittedGuardTxLocked(tx);
                            }
                        }
                        dirtyMarkerNeedsFlush = true;
                    } else {
                        dirtyMarkerNeedsFlush = false;
                    }
                    if (slotExists) {
                        mergeSlotPolicyLocked(slotParse);
                    }
                    if (incompleteUnmatched || dirtyParse.hasUnidentified || slotParse.corrupt) {
                        unrecoverableDirtyPolicy = true;
                        sessionFileHealthy = false;
                        carrierPolicyPersistFailed = true;
                        globalPolicyUnknown = true;
                    } else {
                        sessionFileHealthy = true;
                        carrierPolicyPersistFailed = false;
                        globalPolicyUnknown = false;
                    }
                    statusCode = "carrier_policy_persist_failed";
                    failureDetail = "Prior carrier holdoff/rejection policy write failed; explicit recovery with verified ICCID required";
                } else {
                    dirtyMarkerNeedsFlush = false;
                    sessionFileHealthy = true;
                    carrierPolicyPersistFailed = false;
                    globalPolicyUnknown = false;
                }
            }
            return;
        }
        try (FileInputStream in = new FileInputStream(sessionFile);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[2048];
            int n;
            while ((n = in.read(buf)) != -1) {
                if (out.size() + n > MAX_SESSION_FILE_BYTES) throw new IOException("Session file too large");
                out.write(buf, 0, n);
            }
            String raw = new String(out.toByteArray(), StandardCharsets.UTF_8);
            JSONObject obj = new JSONObject(raw);
            // Strictly validate ALL present policy & intent fields BEFORE publishing any state:
            // wrong JSON types or invalid deadlines must route to unrecoverablePolicyStorage (never silently default!).
            long now = scheduler.nowMs();
            String parsedManualStopReader = readOptionalStringStrict(obj, "manual_stop_reader_key");
            String parsedManualStopCard = readOptionalStringStrict(obj, "manual_stop_iccid");
            Map<String, Long> parsedHoldoffs = new LinkedHashMap<>();
            if (obj.has("carrier_holdoffs")) {
                Object rawHold = obj.get("carrier_holdoffs");
                if (!(rawHold instanceof JSONObject)) {
                    throw new IOException("Malformed carrier_holdoffs field: expected JSON object");
                }
                JSONObject holdObj = (JSONObject) rawHold;
                Iterator<String> it = holdObj.keys();
                while (it.hasNext()) {
                    String ck = it.next();
                    if (!isValidPolicyCardKey(ck)) {
                        throw new IOException("Malformed carrier_holdoffs key: " + ck);
                    }
                    long until = readPositiveLongStrict(holdObj.get(ck), "carrier_holdoffs[" + ck + "]");
                    if (until > now) {
                        parsedHoldoffs.put(ck, until);
                    }
                }
            }
            Map<String, PermanentFailureRecord> parsedPerms = new LinkedHashMap<>();
            if (obj.has("permanent_failures")) {
                Object rawPerm = obj.get("permanent_failures");
                if (!(rawPerm instanceof JSONObject)) {
                    throw new IOException("Malformed permanent_failures field: expected JSON object");
                }
                JSONObject permObj = (JSONObject) rawPerm;
                Iterator<String> it = permObj.keys();
                while (it.hasNext()) {
                    String ck = it.next();
                    if (!isValidPolicyCardKey(ck)) {
                        throw new IOException("Malformed permanent_failures key: " + ck);
                    }
                    Object recVal = permObj.get(ck);
                    if (!(recVal instanceof JSONObject)) {
                        throw new IOException("Malformed permanent_failures entry for " + ck);
                    }
                    JSONObject rec = (JSONObject) recVal;
                    String pCode = readOptionalStringStrict(rec, "code");
                    String pDetail = readOptionalStringStrict(rec, "detail");
                    int pSip = readOptionalNonNegativeIntStrict(rec, "sip_code");
                    parsedPerms.put(ck, new PermanentFailureRecord(pCode, pDetail, pSip));
                }
            }
            Set<String> parsedPending = new LinkedHashSet<>();
            boolean parsedGlobalUnknown = false;
            if (obj.has("pending_policy_cards")) {
                Object rawPending = obj.get("pending_policy_cards");
                if (!(rawPending instanceof JSONArray)) {
                    throw new IOException("Malformed pending_policy_cards field: expected JSON array");
                }
                JSONArray pendingArr = (JSONArray) rawPending;
                for (int i = 0; i < pendingArr.length(); i++) {
                    Object elem = pendingArr.get(i);
                    if (!(elem instanceof String)) {
                        throw new IOException("Malformed pending_policy_cards element at index " + i);
                    }
                    String ck = (String) elem;
                    if (!isValidPolicyCardKey(ck)) {
                        throw new IOException("Malformed pending_policy_cards key: " + ck);
                    }
                    parsedPending.add(ck);
                }
            }
            // Validate legacy active_carrier_sessions shape if present (reject malformed JSON types),
            // but do NOT treat a prior established session left behind by normal Android process death
            // (SIGKILL / LMK / swipe-away / reboot) as corrupt policy storage.
            if (obj.has("active_carrier_sessions") && !obj.isNull("active_carrier_sessions")) {
                Object rawActive = obj.get("active_carrier_sessions");
                if (!(rawActive instanceof JSONObject)) {
                    throw new IOException("Malformed active_carrier_sessions field: expected JSON object");
                }
                JSONObject activeObj = (JSONObject) rawActive;
                Iterator<String> it = activeObj.keys();
                while (it.hasNext()) {
                    String ck = it.next();
                    if (!isValidPolicyCardKey(ck)) {
                        throw new IOException("Malformed active_carrier_sessions key: " + ck);
                    }
                    Object tokVal = activeObj.get(ck);
                    if (!(tokVal instanceof String) || !isValidTokenId((String) tokVal)) {
                        throw new IOException("Malformed active_carrier_sessions token for " + ck);
                    }
                }
            }
            LinkedHashSet<String> parsedCommittedTxs = new LinkedHashSet<>();
            if (obj.has("committed_guard_txs")) {
                Object rawTxs = obj.get("committed_guard_txs");
                if (!(rawTxs instanceof JSONArray)) {
                    throw new IOException("Malformed committed_guard_txs field: expected JSON array");
                }
                JSONArray txArr = (JSONArray) rawTxs;
                for (int i = 0; i < txArr.length(); i++) {
                    Object elem = txArr.get(i);
                    if (!(elem instanceof String) || !isValidTokenId((String) elem)) {
                        throw new IOException("Malformed committed_guard_txs element at index " + i);
                    }
                    parsedCommittedTxs.add((String) elem);
                }
            }
            boolean legacyWal = readOptionalBooleanStrict(obj, "policy_reconcile_pending");
            String legacyIccid = readOptionalStringStrict(obj, "policy_reconcile_iccid");
            if (legacyWal) {
                if (!legacyIccid.isEmpty()) {
                    parsedPending.add(cardPolicyKey(legacyIccid, ""));
                } else {
                    parsedGlobalUnknown = true;
                }
            }
            boolean loadedDesired = readOptionalBooleanStrict(obj, "desired_registered");
            String loadedKey = readOptionalStringStrict(obj, "reader_key");
            String loadedCard = readOptionalStringStrict(obj, "desired_card_id");

            boolean incompleteMatched = incompleteExists && !incompleteParse.corrupt
                && ((dirtyExists && !dirtyParse.hasUnidentified && dirtyParse.committedTxIds.contains(incompleteParse.txId))
                    || (slotExists && !slotParse.corrupt && slotParse.committedTxIds.contains(incompleteParse.txId))
                    || parsedCommittedTxs.contains(incompleteParse.txId));
            boolean incompleteUnmatched = incompleteExists && !incompleteMatched;

            synchronized (stateLock) {
                // Always publish validated policy maps even when dirty/WAL-pending so known holdoffs
                // and permanent rejections are NEVER discarded on restart.
                manualStopReaderKey = parsedManualStopReader;
                manualStopCardId = parsedManualStopCard;
                carrierHoldoffUntilByCard.clear();
                carrierHoldoffUntilByCard.putAll(parsedHoldoffs);
                permanentFailuresByCard.clear();
                permanentFailuresByCard.putAll(parsedPerms);
                pendingPolicyCards.clear();
                pendingPolicyAttemptByCard.clear();
                pendingPolicyCards.addAll(parsedPending);
                committedGuardTxs.clear();
                for (String tx : parsedCommittedTxs) {
                    recordCommittedGuardTxLocked(tx);
                }
                slotNeedsFlush = false;
                globalPolicyUnknown = parsedGlobalUnknown;
                unrecoverableDirtyPolicy = incompleteUnmatched || slotParse.corrupt;
                if (dirtyExists) {
                    pendingPolicyCards.addAll(dirtyParse.cardKeys);
                    mergeDirtyHoldoffsLocked(dirtyParse);
                    if (!dirtyParse.hasUnidentified) {
                        for (String tx : dirtyParse.committedTxIds) {
                            recordCommittedGuardTxLocked(tx);
                        }
                    }
                    dirtyMarkerNeedsFlush = true;
                    if (dirtyParse.hasUnidentified) {
                        globalPolicyUnknown = true;
                    }
                } else {
                    dirtyMarkerNeedsFlush = false;
                }
                if (slotExists) {
                    mergeSlotPolicyLocked(slotParse);
                }
                if (incompleteMatched) {
                    recordCommittedGuardTxLocked(incompleteParse.txId);
                    deleteFile(incomplete);
                }
                if (incompleteUnmatched || slotParse.corrupt) {
                    globalPolicyUnknown = true;
                    unrecoverableDirtyPolicy = true;
                }
                if (globalPolicyUnknown) {
                    desiredRegistered = false;
                    desiredReaderKey = "";
                    desiredCardId = "";
                    volatileDesiredReaderKey = "";
                    sessionFileHealthy = false;
                    carrierPolicyPersistFailed = true;
                    statusCode = "carrier_policy_persist_failed";
                    failureDetail = "Prior carrier registration/policy write did not finalize; explicit recovery with verified ICCID required";
                } else {
                    sessionFileHealthy = true;
                    carrierPolicyPersistFailed = false;
                    lastSessionEncoded = (dirtyExists || slotHasDirty) ? "" : raw;
                    // Preserve saved registration intent for a healthy card even if another card
                    // has a pending policy record; gate per-card admission at attach/register time.
                    boolean savedIntentBlockedByPending = !pendingPolicyCards.isEmpty()
                        && (loadedCard.isEmpty() || pendingPolicyCards.contains(cardPolicyKey(loadedCard, loadedKey)));
                    if (loadedDesired && !savedIntentBlockedByPending) {
                        desiredRegistered = true;
                        desiredReaderKey = loadedKey;
                        desiredCardId = loadedCard;
                        volatileDesiredReaderKey = desiredReaderKey;
                    } else {
                        desiredRegistered = false;
                        desiredReaderKey = "";
                        desiredCardId = "";
                        volatileDesiredReaderKey = "";
                    }
                    if (!pendingPolicyCards.isEmpty() && !desiredRegistered) {
                        statusCode = "carrier_policy_persist_failed";
                        failureDetail = "Prior carrier registration/policy write did not finalize for a SIM; explicit recovery with verified ICCID required";
                    }
                }
            }
        } catch (Exception unreadable) {
            synchronized (stateLock) {
                desiredRegistered = false;
                desiredReaderKey = "";
                desiredCardId = "";
                volatileDesiredReaderKey = "";
                pendingPolicyAttemptByCard.clear();
                slotNeedsFlush = false;
                if (dirtyExists) {
                    pendingPolicyCards.addAll(dirtyParse.cardKeys);
                    mergeDirtyHoldoffsLocked(dirtyParse);
                }
                if (slotExists) {
                    mergeSlotPolicyLocked(slotParse);
                }
                dirtyMarkerNeedsFlush = dirtyExists || slotNeedsFlush;
                unrecoverableDirtyPolicy = true;
                sessionFileHealthy = false;
                carrierPolicyPersistFailed = true;
                globalPolicyUnknown = true;
                statusCode = "carrier_policy_persist_failed";
                failureDetail = "Local VoWiFi session policy file unreadable; restore intact policy journal before registering";
            }
        }
    }

    private static String readOptionalStringStrict(JSONObject obj, String key) throws IOException, JSONException {
        if (!obj.has(key) || obj.isNull(key)) return "";
        Object val = obj.get(key);
        if (!(val instanceof String)) {
            throw new IOException("Malformed string field " + key);
        }
        return ((String) val).trim();
    }

    private static boolean readOptionalBooleanStrict(JSONObject obj, String key) throws IOException, JSONException {
        if (!obj.has(key) || obj.isNull(key)) return false;
        Object val = obj.get(key);
        if (!(val instanceof Boolean)) {
            throw new IOException("Malformed boolean field " + key);
        }
        return ((Boolean) val).booleanValue();
    }

    private static int readOptionalNonNegativeIntStrict(JSONObject obj, String key) throws IOException, JSONException {
        if (!obj.has(key) || obj.isNull(key)) return 0;
        Object val = obj.get(key);
        if (val instanceof Integer || val instanceof Long) {
            long n = ((Number) val).longValue();
            if (n < 0L || n > Integer.MAX_VALUE) {
                throw new IOException("Out-of-range integer field " + key);
            }
            return (int) n;
        }
        throw new IOException("Malformed integer field " + key);
    }

    private static long readPositiveLongStrict(Object val, String label) throws IOException {
        if (val instanceof Integer || val instanceof Long) {
            long n = ((Number) val).longValue();
            if (n > 0L) return n;
        }
        throw new IOException("Malformed positive long value for " + label);
    }

    private void saveSessionIntentLockedChecked() throws IOException {
        saveSessionIntentLockedChecked(false);
    }

    private void saveSessionIntentLockedChecked(boolean allowClearGlobalUnknown) throws IOException {
        volatileDesiredReaderKey = desiredReaderKey == null ? "" : desiredReaderKey;
        if (sessionFile == null) return;
        if (unrecoverableDirtyPolicy) {
            throw new IOException("Corrupt carrier policy dirty marker: Retry-After deadline cannot be recovered; refusing to overwrite or clear dirty marker");
        }
        if ((globalPolicyUnknown || !sessionFileHealthy) && !allowClearGlobalUnknown) {
            throw new IOException("Carrier policy state is unverified; explicit recovery with verified ICCID required before writing session");
        }
        final String encoded;
        try {
            JSONObject obj = new JSONObject();
            obj.put("desired_registered", desiredRegistered);
            obj.put("reader_key", desiredReaderKey == null ? "" : desiredReaderKey);
            obj.put("desired_card_id", desiredCardId == null ? "" : desiredCardId);
            obj.put("manual_stop_reader_key", manualStopReaderKey == null ? "" : manualStopReaderKey);
            obj.put("manual_stop_iccid", manualStopCardId == null ? "" : manualStopCardId);
            JSONArray pendingArr = new JSONArray();
            for (String ck : pendingPolicyCards) {
                if (ck != null && !ck.isEmpty()) pendingArr.put(ck);
            }
            obj.put("pending_policy_cards", pendingArr);
            JSONArray txArr = new JSONArray();
            for (String tx : committedGuardTxs) {
                if (isValidTokenId(tx)) txArr.put(tx);
            }
            obj.put("committed_guard_txs", txArr);
            JSONObject holdObj = new JSONObject();
            long now = scheduler.nowMs();
            for (Map.Entry<String, Long> e : carrierHoldoffUntilByCard.entrySet()) {
                if (e.getValue() != null && e.getValue() > now) {
                    holdObj.put(e.getKey(), e.getValue().longValue());
                }
            }
            obj.put("carrier_holdoffs", holdObj);
            JSONObject permObj = new JSONObject();
            for (Map.Entry<String, PermanentFailureRecord> e : permanentFailuresByCard.entrySet()) {
                PermanentFailureRecord rec = e.getValue();
                if (rec == null) continue;
                JSONObject r = new JSONObject();
                r.put("code", rec.code);
                r.put("detail", rec.detail);
                r.put("sip_code", rec.sipCode);
                permObj.put(e.getKey(), r);
            }
            obj.put("permanent_failures", permObj);
            encoded = obj.toString();
        } catch (JSONException jsonErr) {
            throw new IOException("Failed to serialize local VoWiFi session state", jsonErr);
        }
        if (encoded.getBytes(StandardCharsets.UTF_8).length > MAX_SESSION_FILE_BYTES) {
            throw new IOException("Local VoWiFi session policy exceeds maximum size (" + MAX_SESSION_FILE_BYTES + " bytes)");
        }
        File dirty = policyDirtyFile();
        File incomplete = policyIncompleteFile();
        File slot = policySlotFile();
        boolean dirtyPresent = dirtyMarkerNeedsFlush || slotNeedsFlush || (dirty != null && dirty.exists());
        if (encoded.equals(lastSessionEncoded) && sessionFileHealthy && !carrierPolicyPersistFailed
                && !globalPolicyUnknown && !dirtyPresent) {
            if (incomplete != null && incomplete.exists()) {
                IncompleteGuardParseResult gp = readIncompletePolicyGuard(incomplete);
                if (!gp.corrupt && committedGuardTxs.contains(gp.txId)) {
                    deleteFile(incomplete);
                }
            }
            return;
        }
        writeAtomicUtf8(sessionFile, encoded);
        java.util.function.Consumer<String> writtenHook = onSessionWrittenHook;
        if (writtenHook != null) {
            writtenHook.accept(encoded);
        }
        if (dirty != null && dirty.exists() && (!globalPolicyUnknown || allowClearGlobalUnknown)) {
            // Safe to remove .policy-dirty only AFTER writeAtomicUtf8 durably persisted all merged pending_policy_cards!
            deleteFile(dirty);
        }
        if (slot != null && slot.exists() && slotNeedsFlush && (!globalPolicyUnknown || allowClearGlobalUnknown)) {
            try {
                writePolicySlotCleanLocked(slot);
                slotNeedsFlush = false;
            } catch (IOException ignored) {
                slotNeedsFlush = true;
            }
        }
        if (incomplete != null && incomplete.exists()) {
            IncompleteGuardParseResult gp = readIncompletePolicyGuard(incomplete);
            if (!gp.corrupt && committedGuardTxs.contains(gp.txId)) {
                deleteFile(incomplete);
            }
        }
        dirtyMarkerNeedsFlush = slotNeedsFlush || (dirty != null && dirty.exists());
        lastSessionEncoded = encoded;
        sessionFileHealthy = true;
        carrierPolicyPersistFailed = false;
        if (allowClearGlobalUnknown) {
            globalPolicyUnknown = false;
        }
    }

    private void commitCarrierOutcomeLocked(String iccid, String key, long holdoffMs,
                                            boolean permanent, String code, String detail, int sipCode,
                                            boolean clearDesiredIntent, long ownerAttemptId) {
        String ck = cardPolicyKey(iccid, key);
        if (holdoffMs > 0L) {
            long until = scheduler.nowMs() + holdoffMs;
            Long existing = carrierHoldoffUntilByCard.get(ck);
            if (existing == null || until > existing) {
                carrierHoldoffUntilByCard.put(ck, until);
            }
            if (until > activeCarrierHoldoffUntilMs) {
                activeCarrierHoldoffUntilMs = until;
            }
        }
        if (permanent) {
            permanentFailuresByCard.put(ck, new PermanentFailureRecord(code, detail, sipCode));
            permanentFailure = true;
        } else {
            permanentFailure = permanentFailureForLocked(iccid, key) != null;
        }
        if (clearDesiredIntent) {
            cancelRetryTimerLocked();
            desiredRegistered = false;
            nextRetryAtMs = 0L;
            reconnectAttempt = 0;
        }
        boolean hasCarrierPolicy = holdoffMs > 0L || permanent;
        boolean canFinalizeWal = ownerAttemptId > 0L
            && Long.valueOf(ownerAttemptId).equals(pendingPolicyAttemptByCard.get(ck));
        if (canFinalizeWal) {
            pendingPolicyAttemptByCard.remove(ck);
            pendingPolicyCards.remove(ck);
        }
        if (hasCarrierPolicy || canFinalizeWal) {
            String reason = (permanent && holdoffMs > 0L) ? "holdoff_and_permanent"
                : (permanent ? "permanent_rejection" : (holdoffMs > 0L ? "holdoff" : "finalize"));
            try {
                saveSessionIntentLockedChecked(false);
            } catch (IOException persistErr) {
                pendingPolicyCards.add(ck);
                pendingPolicyAttemptByCard.remove(ck);
                // Persist an incomplete-policy guard with a shared txId BEFORE relying on .policy-dirty
                // append/compaction, and fall back to the pre-allocated in-place .policy-slot (with the same
                // shared txId) if .policy-dirty is unavailable so carrier Retry-After & permanent rejections
                // survive SIGKILL and reconcile cleanly with .policy-incomplete!
                String txId = newGuardTokenId();
                writeIncompletePolicyGuardLocked(reason, ck, txId);
                boolean dirtyRecorded = appendDirtyPolicyMarkerLocked(reason, ck, txId);
                if (dirtyRecorded) {
                    recordCommittedGuardTxLocked(txId);
                    deleteIncompletePolicyGuardLocked();
                    dirtyMarkerNeedsFlush = true;
                } else {
                    boolean slotRecorded = writePolicySlotDirtyLocked(reason, ck, txId);
                    if (slotRecorded) {
                        recordCommittedGuardTxLocked(txId);
                        deleteIncompletePolicyGuardLocked();
                        dirtyMarkerNeedsFlush = true;
                        slotNeedsFlush = true;
                    } else {
                        carrierPolicyPersistFailed = true;
                        globalPolicyUnknown = true;
                        unrecoverableDirtyPolicy = true;
                        sessionFileHealthy = false;
                    }
                }
                desiredRegistered = false;
                cancelRetryTimerLocked();
                nextRetryAtMs = 0L;
                reconnectAttempt = 0;
                statusCode = "carrier_policy_persist_failed";
                failureDetail = "Failed to persist carrier " + reason + " policy ("
                    + (persistErr.getMessage() == null ? "IO error" : persistErr.getMessage())
                    + "); automatic admission paused until storage recovers";
            }
        } else if (clearDesiredIntent) {
            saveSessionIntentLocked();
        }
    }

    private void finalizeAttemptWalLocked(String ck, long ownerAttemptId) {
        if (ck == null || ck.isEmpty() || ownerAttemptId <= 0L) return;
        if (!Long.valueOf(ownerAttemptId).equals(pendingPolicyAttemptByCard.get(ck))) {
            return;
        }
        pendingPolicyAttemptByCard.remove(ck);
        if (!pendingPolicyCards.remove(ck)) {
            return;
        }
        try {
            saveSessionIntentLockedChecked(false);
        } catch (IOException persistErr) {
            pendingPolicyCards.add(ck);
            String txId = newGuardTokenId();
            writeIncompletePolicyGuardLocked("finalize", ck, txId);
            boolean dirtyRecorded = appendDirtyPolicyMarkerLocked("finalize", ck, txId);
            if (dirtyRecorded) {
                recordCommittedGuardTxLocked(txId);
                deleteIncompletePolicyGuardLocked();
                dirtyMarkerNeedsFlush = true;
            } else {
                boolean slotRecorded = writePolicySlotDirtyLocked("finalize", ck, txId);
                if (slotRecorded) {
                    recordCommittedGuardTxLocked(txId);
                    deleteIncompletePolicyGuardLocked();
                    dirtyMarkerNeedsFlush = true;
                    slotNeedsFlush = true;
                } else {
                    carrierPolicyPersistFailed = true;
                    globalPolicyUnknown = true;
                    unrecoverableDirtyPolicy = true;
                    sessionFileHealthy = false;
                }
            }
        }
    }

    private void saveSessionIntentLocked() {
        try {
            saveSessionIntentLockedChecked();
        } catch (IOException ignored) {
            // Best-effort background persistence; explicit Stop uses saveSessionIntentLockedChecked().
        }
    }

    private boolean isManuallyStoppedLocked(String key, String iccid) {
        if (manualStopReaderKey == null || manualStopReaderKey.isEmpty()) return false;
        if (key == null || !key.equals(manualStopReaderKey)) return false;
        if (manualStopCardId == null || manualStopCardId.isEmpty()) return true;
        return iccid == null || iccid.isEmpty() || manualStopCardId.equals(iccid);
    }

    private void clearManualStopLocked() {
        if (!manualStopReaderKey.isEmpty() || !manualStopCardId.isEmpty()) {
            manualStopReaderKey = "";
            manualStopCardId = "";
            saveSessionIntentLocked();
        }
    }

    private boolean hasBusyPaidOpLocked() {
        return activeCall != null || pendingIncoming != null || callOperationInFlight
            || smsInFlightCount > 0 || endingUnknown;
    }

    private void refreshBusySnapshotLocked() {
        String key = !sessionReaderKey.isEmpty() ? sessionReaderKey : readerKey;
        busySnapshot.set(new ReaderBusyState(key, hasBusyPaidOpLocked(), endingUnknown));
    }

    public boolean isDesiredRegistered() {
        synchronized (stateLock) {
            return desiredRegistered && !shuttingDown;
        }
    }

    public SimIdentity simForReader(String key) {
        synchronized (stateLock) {
            if (key != null && !key.isEmpty()) {
                ObservedSimEntry obs = observedByReader.get(key);
                if (obs != null && obs.sim != null) {
                    return obs.sim;
                }
                if (key.equals(readerKey) || key.equals(sessionReaderKey)) {
                    return simIdentity;
                }
            }
            return new SimIdentity("", "", "", "", "", "", false, "");
        }
    }

    public State state() {
        synchronized (stateLock) {
            boolean muted = audioBridge != null && audioBridge.isMuted();
            LocalAudioBridge.AudioRoute route = audioBridge == null
                ? LocalAudioBridge.AudioRoute.EARPIECE : audioBridge.getAudioRoute();
            boolean reconnecting = desiredRegistered && !shuttingDown
                && regState != RegistrationState.REGISTERED
                && (regState == RegistrationState.FAILED
                    || (regState == RegistrationState.REGISTERING && reconnectAttempt > 0)
                    || nextRetryAtMs > 0L);
            String effectiveKey = !readerKey.isEmpty() ? readerKey : desiredReaderKey;
            boolean manuallyStopped = isManuallyStoppedLocked(effectiveKey, simIdentity.iccid);
            String activeCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
            boolean globalUnknown = !sessionFileHealthy || carrierPolicyPersistFailed || globalPolicyUnknown;
            // Expose live in-flight attempt WAL guards separately from unresolved entries requiring recovery,
            // so a healthy REGISTERING attempt shows live progress + Stop rather than Carrier Policy Unverified!
            Set<String> unresolvedPending = new LinkedHashSet<>();
            Set<String> liveAttemptGuards = new LinkedHashSet<>();
            for (String ck : pendingPolicyCards) {
                Long ownerAttempt = pendingPolicyAttemptByCard.get(ck);
                boolean isLiveAttempt = ownerAttempt != null
                    && registerInFlightAttemptId > 0L
                    && activeAttemptId == registerInFlightAttemptId
                    && ownerAttempt.longValue() == registerInFlightAttemptId;
                if (isLiveAttempt) {
                    liveAttemptGuards.add(ck);
                } else {
                    unresolvedPending.add(ck);
                }
            }
            boolean policyUnknownForState = globalUnknown
                || (!activeCard.isEmpty() && unresolvedPending.contains(cardPolicyKey(activeCard, effectiveKey)))
                || (activeCard.isEmpty() && !unresolvedPending.isEmpty());
            return new State(
                effectiveKey, regState, statusCode, failedLayer, failureDetail,
                tunnelReady, imsRegistered, voiceAvailable, messagingAvailable,
                localIp, epdgAddress, simIdentity, activeCall, pendingIncoming,
                muted, route, new ArrayList<>(callHistory), new ArrayList<>(smsMessages),
                activeProxyName, desiredRegistered && !shuttingDown, reconnecting,
                reconnectAttempt, nextRetryAtMs, registrationStage, stageDetail,
                pdnFamily, sipStatusCode, permanentFailure, endingUnknown,
                uncertainCallId, staleCardSwapBlocked, overridesHealthy,
                manuallyStopped, activeCarrierHoldoffUntilMs, sessionIccid, activeProxyId,
                sessionOwnershipGen, sessionInsertionGen, sessionIncarnation,
                policyUnknownForState, globalUnknown, unrecoverableDirtyPolicy,
                unresolvedPending, liveAttemptGuards,
                permanentFailuresByCard.keySet()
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
        return busySnapshot.get().busy;
    }

    /**
     * Lock-free reader call/SMS/ending-unknown busy check safe to invoke from
     * UsbReaderArbiter while holding a reader entry lock (zero stateLock inversion).
     */
    public boolean isCallActiveForReader(String key) {
        if (key == null || key.isEmpty()) return false;
        ReaderBusyState snap = busySnapshot.get();
        return snap.busy && key.equals(snap.readerKey);
    }

    private boolean isReaderLocallyEligible(String key) {
        if (arbiter == null || key == null || key.isEmpty()) return true;
        UsbReaderArbiter.ReaderSnapshot snap = arbiter.snapshot(key);
        return snap == null || snap.isLocalOwnedOrRecoverable();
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

    /**
     * Pure side-effect-free SIM EF identity read using a short-lived fenced READ_INFO handle.
     * Does NOT mutate runtimeHandle, simIdentity, manualStop state, or trigger teardown.
     */
    private SimIdentity readSimIdentitySideEffectFree(String key, long owGen, long insGen) throws Exception {
        if (key == null || key.isEmpty()) {
            throw new IllegalArgumentException("USB reader key required");
        }
        if (bridge == null) {
            throw new IOException("Native core bridge unavailable");
        }
        MddCoreBridge.ApduCallbacks apdu = cmd -> {
            if (arbiter == null) throw new IOException("USB arbiter unavailable");
            return arbiter.transmitLocalApduFenced(
                key, owGen, insGen, "sim-observe", UsbReaderArbiter.ApduClass.READ_INFO, cmd);
        };
        long obsHandle = bridge.initRuntime(apdu, null, null, null, "[]");
        if (obsHandle <= 0) {
            throw new IOException("Unable to initialize SIM observation runtime");
        }
        final String raw;
        try {
            raw = bridge.simReadIdentity(obsHandle);
        } finally {
            try {
                bridge.destroyRuntime(obsHandle);
            } catch (RuntimeException ignored) {
            }
        }
        if (raw == null || raw.isEmpty()) throw new IOException("Empty SIM identity response");
        JSONObject obj = new JSONObject(raw);
        if (obj.has("ok") && !obj.optBoolean("ok", true)) {
            throw new IOException(obj.optString("error", "Failed to read local SIM identity"));
        }
        if (arbiter != null && owGen > 0L) {
            UsbReaderArbiter.ReaderSnapshot snapAfter = arbiter.snapshot(key);
            if (snapAfter == null || !snapAfter.attached
                    || snapAfter.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED
                    || snapAfter.ownershipGeneration != owGen
                    || (insGen > 0L && snapAfter.insertionGeneration != insGen)) {
                throw new IOException("Reader or SIM card changed during identity readback");
            }
        }
        return SimIdentity.fromJson(obj);
    }

    /**
     * Reads SIM EF identity for an already-fenced attemptRegister() without tearing down
     * prior runtime handles or bumping opGeneration out from under the active attempt.
     */
    private SimIdentity readAndCacheSimForAttempt(String key, long expectedGen, long owGen, long insGen) throws Exception {
        if (key == null || key.isEmpty()) {
            throw new IllegalArgumentException("USB reader key required");
        }
        if (bridge == null) {
            throw new IOException("Native core bridge unavailable");
        }
        UsbReaderArbiter.ReaderSnapshot snapBefore = arbiter == null ? null : arbiter.snapshot(key);
        if (snapBefore != null) {
            if (!snapBefore.attached || snapBefore.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                throw new IOException("Reader is not in LOCAL_OWNED mode");
            }
            if (snapBefore.hasActiveOrQueuedBarrier()) {
                throw new UsbReaderArbiter.BusyException("esim_write_in_progress",
                    "Cannot read SIM identity while eSIM write barrier is active or queued");
            }
        }
        final long effOwGen = owGen > 0L ? owGen : (snapBefore != null ? snapBefore.ownershipGeneration : 0L);
        final long effInsGen = insGen > 0L ? insGen : (snapBefore != null ? snapBefore.insertionGeneration : 0L);
        SimIdentity parsed = readSimIdentitySideEffectFree(key, effOwGen, effInsGen);
        synchronized (stateLock) {
            if (!shuttingDown && expectedGen == opGeneration) {
                observedByReader.put(key, new ObservedSimEntry(parsed, effOwGen, effInsGen, scheduler.nowMs()));
                if (!parsed.iccid.isEmpty() && key.equals(manualStopReaderKey)
                        && !manualStopCardId.isEmpty() && !parsed.iccid.equals(manualStopCardId)) {
                    clearManualStopLocked();
                }
                boolean sameOrNoSessionCard = sessionIccid.isEmpty() || parsed.iccid.isEmpty()
                    || sessionIccid.equals(parsed.iccid);
                if (runtimeHandle <= 0L) {
                    if (readerKey.isEmpty() || key.equals(readerKey)) {
                        simIdentity = parsed;
                        staleCardSwapBlocked = false;
                    }
                } else if (key.equals(sessionReaderKey) && sameOrNoSessionCard) {
                    simIdentity = parsed;
                }
                refreshBusySnapshotLocked();
            }
        }
        notifyListeners();
        return parsed;
    }

    /**
     * Non-destructive per-reader SIM EF readback using a short-lived fenced READ_INFO
     * handle. Reading Reader B never tears down or relabels Reader A's active VoWiFi
     * session; detecting a SIM swap on the active reader marks stale_runtime_blocked if
     * a paid call/SMS is active, or tears down the idle stale session cleanly.
     */
    public SimIdentity observeSimIdentity(String key) throws Exception {
        if (key == null || key.isEmpty()) {
            throw new IllegalArgumentException("USB reader key required");
        }
        if (bridge == null) {
            throw new IOException("Native core bridge unavailable");
        }
        UsbReaderArbiter.ReaderSnapshot snapBefore = arbiter == null ? null : arbiter.snapshot(key);
        if (snapBefore != null) {
            if (!snapBefore.attached || snapBefore.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                throw new IOException("Reader is not in LOCAL_OWNED mode");
            }
            if (snapBefore.hasActiveOrQueuedBarrier()) {
                throw new UsbReaderArbiter.BusyException("esim_write_in_progress",
                    "Cannot read SIM identity while eSIM write barrier is active or queued");
            }
        }
        final long owGen = snapBefore != null ? snapBefore.ownershipGeneration : 0L;
        final long insGen = snapBefore != null ? snapBefore.insertionGeneration : 0L;
        SimIdentity parsed = readSimIdentitySideEffectFree(key, owGen, insGen);
        long staleHandleToTeardown = 0L;
        boolean clearIntentOnTeardown = false;
        boolean scheduleRebindAfterTeardown = false;
        synchronized (stateLock) {
            observedByReader.put(key, new ObservedSimEntry(parsed, owGen, insGen, scheduler.nowMs()));
            if (!parsed.iccid.isEmpty() && key.equals(manualStopReaderKey)
                    && !manualStopCardId.isEmpty() && !parsed.iccid.equals(manualStopCardId)) {
                clearManualStopLocked();
            }
            if (runtimeHandle <= 0L) {
                if (readerKey.isEmpty() || key.equals(readerKey)) {
                    simIdentity = parsed;
                    staleCardSwapBlocked = false;
                }
            } else if (key.equals(sessionReaderKey)) {
                boolean iccidChanged = !parsed.iccid.isEmpty() && !sessionIccid.isEmpty()
                    && !parsed.iccid.equals(sessionIccid);
                boolean owChanged = owGen > 0L && sessionOwnershipGen > 0L && owGen != sessionOwnershipGen;
                boolean insChanged = insGen > 0L && sessionInsertionGen > 0L && insGen != sessionInsertionGen;
                if (iccidChanged) {
                    if (hasBusyPaidOpLocked() || lifecycleTransitionInFlight) {
                        staleCardSwapBlocked = true;
                        failedLayer = "call_lease";
                        statusCode = "stale_runtime_blocked";
                        failureDetail = "SIM changed while previous call or SMS session is active/unconfirmed; end call before switching SIM";
                    } else {
                        staleHandleToTeardown = runtimeHandle;
                        clearIntentOnTeardown = true;
                        simIdentity = parsed;
                        staleCardSwapBlocked = false;
                    }
                } else if (owChanged || insChanged) {
                    if (hasBusyPaidOpLocked()) {
                        staleCardSwapBlocked = true;
                        failedLayer = "call_lease";
                        statusCode = "stale_runtime_blocked";
                        failureDetail = "SIM session generation changed while previous call or SMS session is active/unconfirmed; end call before switching SIM";
                    } else if (!lifecycleTransitionInFlight && regState != RegistrationState.REGISTERING) {
                        staleHandleToTeardown = runtimeHandle;
                        scheduleRebindAfterTeardown = desiredRegistered && key.equals(desiredReaderKey)
                            && !permanentFailure
                            && permanentFailureForLocked(parsed.iccid, key) == null
                            && !isCardPolicyUnverifiedLocked(parsed.iccid, key);
                        simIdentity = parsed;
                        staleCardSwapBlocked = false;
                    }
                } else {
                    simIdentity = parsed;
                }
            }
            // If runtimeHandle > 0 for another reader A, never modify A's runtimeHandle or simIdentity!
            refreshBusySnapshotLocked();
        }
        if (staleHandleToTeardown > 0L) {
            try {
                teardownExactHandle(staleHandleToTeardown, clearIntentOnTeardown, false, false, false, true);
            } catch (Exception ignored) {
            }
            if (scheduleRebindAfterTeardown) {
                boolean readerEligible = isReaderLocallyEligible(key);
                synchronized (stateLock) {
                    if (!shuttingDown && desiredRegistered && key.equals(desiredReaderKey)
                            && regState == RegistrationState.STOPPED
                            && !hasBusyPaidOpLocked() && !lifecycleTransitionInFlight
                            && !permanentFailure
                            && permanentFailureForLocked(parsed.iccid, key) == null
                            && !isCardPolicyUnverifiedLocked(parsed.iccid, key)) {
                        desiredCardId = parsed.iccid;
                        desiredOwnershipGen = owGen;
                        desiredInsertionGen = insGen;
                        regState = RegistrationState.FAILED;
                        statusCode = "reader_session_rebound";
                        failureDetail = "Reader session generation changed; reconnecting VoWiFi";
                        long effHoldoff = remainingCarrierHoldoffLocked(parsed.iccid, key);
                        scheduleReconnectLocked(effHoldoff, readerEligible);
                    }
                }
            }
        }
        notifyListeners();
        return parsed;
    }

    public SimIdentity readSimIdentity(String key) throws Exception {
        return observeSimIdentity(key);
    }

    public static String cardPolicyKey(String iccid, String readerKey) {
        String cleanIccid = iccid == null ? "" : iccid.trim();
        if (!cleanIccid.isEmpty()) return "card:" + cleanIccid;
        return "reader:" + (readerKey == null ? "" : readerKey.trim());
    }

    private long remainingCarrierHoldoffLocked(String iccid, String key) {
        String ck = cardPolicyKey(iccid, key);
        Long until = carrierHoldoffUntilByCard.get(ck);
        if (until == null) return 0L;
        long rem = until - scheduler.nowMs();
        if (rem <= 0L) {
            carrierHoldoffUntilByCard.remove(ck);
            return 0L;
        }
        return rem;
    }

    private PermanentFailureRecord permanentFailureForLocked(String iccid, String key) {
        return permanentFailuresByCard.get(cardPolicyKey(iccid, key));
    }

    public void onNetworkChanged() {
        updateDnsServers();
        boolean readerEligible = isReaderLocallyEligible(volatileDesiredReaderKey);
        boolean triggerRetry = false;
        synchronized (stateLock) {
            String curCard = !desiredCardId.isEmpty() ? desiredCardId : (!sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid);
            boolean permBlocked = permanentFailure || permanentFailureForLocked(curCard, desiredReaderKey) != null;
            if (!shuttingDown && !isCardPolicyUnverifiedLocked(curCard, desiredReaderKey)
                    && desiredRegistered && !desiredReaderKey.isEmpty()
                    && readerEligible && !permBlocked
                    && !hasBusyPaidOpLocked() && !lifecycleTransitionInFlight
                    && (regState == RegistrationState.FAILED
                        || (regState == RegistrationState.STOPPED && nextRetryAtMs == 0L))) {
                cancelRetryTimerLocked();
                reconnectAttempt = 0;
                long now = scheduler.nowMs();
                long cardHoldoff = remainingCarrierHoldoffLocked(curCard, desiredReaderKey);
                long activeHoldoff = Math.max(cardHoldoff, Math.max(0L, activeCarrierHoldoffUntilMs - now));
                long delay = Math.max(NETWORK_CHANGE_DEBOUNCE_MS, activeHoldoff);
                nextRetryAtMs = now + delay;
                final long expectedGen = opGeneration;
                final String targetKey = desiredReaderKey;
                final String targetCard = desiredCardId;
                final long targetOw = desiredOwnershipGen;
                final long targetIns = desiredInsertionGen;
                retryTimer = scheduler.schedule(delay, () ->
                    runScheduledRetry(targetKey, expectedGen, targetCard, targetOw, targetIns));
                triggerRetry = true;
            }
        }
        if (triggerRetry) {
            notifyListeners();
        }
    }

    public void onLocalReaderAvailable(String key) {
        if (key == null || key.isEmpty()) return;
        long liveOwGen = 0L;
        long liveInsGen = 0L;
        try {
            UsbReaderArbiter.ReaderSnapshot liveSnap = arbiter == null ? null : arbiter.snapshot(key);
            liveOwGen = liveSnap != null ? liveSnap.ownershipGeneration : 0L;
            liveInsGen = liveSnap != null ? liveSnap.insertionGeneration : 0L;
            SimIdentity sim = observeSimIdentity(key);
            boolean poolHealthy = proxyPoolStore.isHealthy();
            boolean shouldStart = false;
            synchronized (stateLock) {
                if (shuttingDown || !overridesHealthy || !poolHealthy) return;
                if (isCardPolicyUnverifiedLocked(sim.iccid, key)) return;
                if (sim.pinRequired || staleCardSwapBlocked
                        || permanentFailureForLocked(sim.iccid, key) != null) {
                    return;
                }
                if (isManuallyStoppedLocked(key, sim.iccid)) {
                    return;
                }
                // Restoring persisted desiredRegistered (with autoRegisterOnLocal == false) MUST verify
                // the persisted desired_card_id matches the attached SIM so SIM B never inherits SIM A's deferred Apply!
                boolean savedIntentMatches = desiredRegistered
                    && (desiredReaderKey.isEmpty() || key.equals(desiredReaderKey))
                    && (desiredCardId.isEmpty() || desiredCardId.equals(sim.iccid));
                if (overrides.autoRegisterOnLocal || savedIntentMatches) {
                    if (regState != RegistrationState.REGISTERED && regState != RegistrationState.REGISTERING
                            && !hasBusyPaidOpLocked() && !lifecycleTransitionInFlight) {
                        desiredRegistered = true;
                        desiredReaderKey = key;
                        desiredCardId = sim.iccid;
                        desiredOwnershipGen = liveOwGen;
                        desiredInsertionGen = liveInsGen;
                        reconnectAttempt = 0;
                        saveSessionIntentLocked();
                        shouldStart = true;
                    }
                }
            }
            if (shouldStart) {
                try {
                    attemptRegister(key, null, false, false, sim.iccid, liveOwGen, liveInsGen);
                } catch (Exception ignored) {
                    // Exponential-backoff / holdoff retry is already armed by attemptRegister when retryable.
                }
            }
        } catch (Exception simErr) {
            boolean armRetry = false;
            long gen = 0L;
            String pinnedCard = "";
            boolean poolHealthy = proxyPoolStore.isHealthy();
            synchronized (stateLock) {
                if (!shuttingDown && overridesHealthy && poolHealthy
                        && sessionFileHealthy && !carrierPolicyPersistFailed && !globalPolicyUnknown
                        && !unrecoverableDirtyPolicy
                        && regState != RegistrationState.REGISTERED && regState != RegistrationState.REGISTERING
                        && !hasBusyPaidOpLocked() && !lifecycleTransitionInFlight
                        && !staleCardSwapBlocked && !permanentFailure) {
                    boolean savedIntent = desiredRegistered
                        && (desiredReaderKey.isEmpty() || key.equals(desiredReaderKey));
                    boolean autoStart = !desiredRegistered && overrides.autoRegisterOnLocal
                        && !isManuallyStoppedLocked(key, "");
                    String candidateCard = savedIntent ? desiredCardId : "";
                    if ((savedIntent || autoStart)
                            && !isCardPolicyUnverifiedLocked(candidateCard, key)
                            && permanentFailureForLocked(candidateCard, key) == null) {
                        desiredRegistered = true;
                        desiredReaderKey = key;
                        desiredOwnershipGen = liveOwGen;
                        desiredInsertionGen = liveInsGen;
                        opGeneration++;
                        gen = opGeneration;
                        pinnedCard = candidateCard;
                        armRetry = true;
                    }
                }
            }
            if (armRetry) {
                String msg = simErr.getMessage() == null ? "Failed to read local SIM identity" : simErr.getMessage();
                boolean usbIoErr = UsbReaderArbiter.isRecoverableUsbIoFailure(simErr);
                String failCode = usbIoErr ? "usb_reader_io_error" : "sim_read_failed";
                String failCard = pinnedCard;
                if (usbIoErr) {
                    UsbRecoveryOutcome recovery = recoverLocalUsbAfterIoFailure(key, gen, pinnedCard);
                    if (recovery.kind == UsbRecoveryOutcome.Kind.SIM_MISMATCH) {
                        failCode = "sim_identity_mismatch";
                        msg = recovery.detail;
                        if (!recovery.pinnedIccid.isEmpty()) failCard = recovery.pinnedIccid;
                    }
                }
                handleAttemptFailure(key, gen, 0L, "sim", failCode, msg, 0L, false, 0, failCard);
            }
        }
    }

    public void retryNow() {
        final String targetKey;
        final long expectedGen;
        final String targetCard;
        final long targetOw;
        final long targetIns;
        synchronized (stateLock) {
            if (shuttingDown || !sessionFileHealthy || carrierPolicyPersistFailed || globalPolicyUnknown) return;
            targetKey = !desiredReaderKey.isEmpty() ? desiredReaderKey : readerKey;
            if (targetKey == null || targetKey.isEmpty() || regState == RegistrationState.REGISTERING
                    || hasBusyPaidOpLocked() || lifecycleTransitionInFlight) {
                return;
            }
            String cardId = !desiredCardId.isEmpty() ? desiredCardId
                : (!sessionIccid.isEmpty() ? sessionIccid : simForReader(targetKey).iccid);
            if (isCardPolicyUnverifiedLocked(cardId, targetKey)) {
                return;
            }
            if (permanentFailure || permanentFailureForLocked(cardId, targetKey) != null) {
                return; // Permanent carrier rejection requires explicit acknowledgePermanentFailureAndRegister().
            }
            long remHoldoff = remainingCarrierHoldoffLocked(cardId, targetKey);
            cancelRetryTimerLocked();
            clearManualStopLocked();
            staleCardSwapBlocked = false;
            desiredRegistered = true;
            desiredReaderKey = targetKey;
            reconnectAttempt = 0;
            usbResetFastRetryUsed.remove(targetKey);
            opGeneration++;
            expectedGen = opGeneration;
            targetCard = desiredCardId;
            targetOw = desiredOwnershipGen;
            targetIns = desiredInsertionGen;
            if (remHoldoff > 0L) {
                long now = scheduler.nowMs();
                activeCarrierHoldoffUntilMs = now + remHoldoff;
                nextRetryAtMs = activeCarrierHoldoffUntilMs;
                retryTimer = scheduler.schedule(remHoldoff, () ->
                    runScheduledRetry(targetKey, expectedGen, targetCard, targetOw, targetIns));
                saveSessionIntentLocked();
                notifyListeners();
                return;
            }
            nextRetryAtMs = 0L;
            saveSessionIntentLocked();
        }
        notifyListeners();
        scheduler.schedule(0L, () -> runScheduledRetry(targetKey, expectedGen, targetCard, targetOw, targetIns));
    }

    /**
     * Explicit user recovery action after a permanent carrier rejection (e.g. SIP 403/404/604)
     * once the user has inspected and corrected SIM/proxy/carrier settings. Still honors any
     * active carrier Retry-After deadline.
     */
    /**
     * Explicit user recovery action after a permanent carrier rejection (e.g. SIP 403/404/604)
     * or carrier-policy persistence failure once the user has inspected and corrected SIM/proxy/carrier
     * settings. Requires a non-empty verified SIM ICCID and still honors any active carrier Retry-After deadline.
     */
    public State acknowledgePermanentFailureAndRegister(String key, String expectedCardId) throws Exception {
        String cleanCard = expectedCardId == null ? "" : expectedCardId.trim();
        if (cleanCard.isEmpty()) {
            throw new IllegalArgumentException("Verified SIM ICCID is required to acknowledge permanent carrier rejection");
        }
        return attemptRegister(key, null, true, true, cleanCard, 0L, 0L);
    }

    /**
     * Immediately applies updated local proxy pool / IMEI / carrier override
     * configuration to the matching attached LOCAL_OWNED reader without interrupting
     * an active call, ringing call, in-flight SMS, unconfirmed call termination,
     * active/queued eSIM write barrier, pending mode switch, permanent carrier rejection,
     * or active carrier Retry-After holdoff.
     */
    public ApplyResult applyConfigAndReconnect(String targetReaderKey, String targetCardId,
                                               boolean startIfStopped) throws Exception {
        proxyPoolStore.requireHealthy();
        synchronized (stateLock) {
            if (!overridesHealthy) {
                throw new IOException("VoWiFi overrides storage is unreadable");
            }
            if (unrecoverableDirtyPolicy) {
                throw new IOException("Corrupt carrier policy dirty marker: Retry-After deadline cannot be recovered; refusing registration");
            }
            if (!sessionFileHealthy || carrierPolicyPersistFailed || globalPolicyUnknown) {
                throw new IOException("Carrier policy persistence requires explicit recovery before applying VoWiFi start/reconnect");
            }
        }
        String wantReader = targetReaderKey == null ? "" : targetReaderKey.trim();
        String wantCard = targetCardId == null ? "" : targetCardId.trim();

        UsbReaderArbiter.ReaderSnapshot matchedSnap = null;
        SimIdentity matchedSim = null;
        if (arbiter != null) {
            if (!wantReader.isEmpty()) {
                UsbReaderArbiter.ReaderSnapshot s = arbiter.snapshot(wantReader);
                if (s != null && s.attached && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                    matchedSnap = s;
                    matchedSim = simForReader(s.readerKey);
                }
            } else {
                List<UsbReaderArbiter.ReaderSnapshot> all = arbiter.snapshots();
                String currentActiveReader;
                synchronized (stateLock) {
                    currentActiveReader = !sessionReaderKey.isEmpty() ? sessionReaderKey : readerKey;
                }
                for (UsbReaderArbiter.ReaderSnapshot s : all) {
                    if (!s.attached || s.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) continue;
                    SimIdentity sim = simForReader(s.readerKey);
                    if (!wantCard.isEmpty()) {
                        if (wantCard.equals(sim.iccid)) {
                            matchedSnap = s;
                            matchedSim = sim;
                            break;
                        }
                    } else if (s.readerKey.equals(currentActiveReader)) {
                        matchedSnap = s;
                        matchedSim = sim;
                        break;
                    } else if (matchedSnap == null) {
                        matchedSnap = s;
                        matchedSim = sim;
                    }
                }
                if (matchedSnap == null && !wantCard.isEmpty()) {
                    for (UsbReaderArbiter.ReaderSnapshot s : all) {
                        if (!s.attached || s.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) continue;
                        if (s.hasActiveOrQueuedBarrier() || s.transitionPending) continue;
                        try {
                            SimIdentity observed = observeSimIdentity(s.readerKey);
                            if (wantCard.equals(observed.iccid)) {
                                matchedSnap = arbiter.snapshot(s.readerKey);
                                matchedSim = observed;
                                break;
                            }
                        } catch (Exception ignored) {
                        }
                    }
                }
            }
        } else {
            String fallbackKey;
            synchronized (stateLock) {
                fallbackKey = !wantReader.isEmpty() ? wantReader : (!readerKey.isEmpty() ? readerKey : desiredReaderKey);
                matchedSim = simIdentity;
            }
            if (fallbackKey == null || fallbackKey.isEmpty()) {
                return ApplyResult.NO_MATCHING_LOCAL_READER;
            }
        }

        if (arbiter != null && matchedSnap == null) {
            return ApplyResult.NO_MATCHING_LOCAL_READER;
        }
        String matchedKey = matchedSnap != null ? matchedSnap.readerKey
            : (!wantReader.isEmpty() ? wantReader : readerKey);
        if (matchedSnap != null && (matchedSnap.hasActiveOrQueuedBarrier() || matchedSnap.transitionPending)) {
            return ApplyResult.DEFERRED_BUSY;
        }

        // Verify LIVE reader state, insertion generation, and ICCID BEFORE reserving teardown
        // so a card swap to SIM B before the apply worker ran never tears down A and registers B.
        long verifiedOwGen = matchedSnap != null ? matchedSnap.ownershipGeneration : 0L;
        long verifiedInsGen = matchedSnap != null ? matchedSnap.insertionGeneration : 0L;
        if (arbiter != null) {
            UsbReaderArbiter.ReaderSnapshot liveBefore = arbiter.snapshot(matchedKey);
            if (liveBefore == null || !liveBefore.attached || liveBefore.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                return ApplyResult.NO_MATCHING_LOCAL_READER;
            }
            if (liveBefore.hasActiveOrQueuedBarrier() || liveBefore.transitionPending) {
                return ApplyResult.DEFERRED_BUSY;
            }
            verifiedOwGen = liveBefore.ownershipGeneration;
            verifiedInsGen = liveBefore.insertionGeneration;
            ObservedSimEntry cachedObs;
            synchronized (stateLock) {
                cachedObs = observedByReader.get(matchedKey);
            }
            boolean obsFresh = cachedObs != null && cachedObs.sim != null && !cachedObs.sim.iccid.isEmpty()
                && (verifiedOwGen == 0L || cachedObs.ownershipGeneration == verifiedOwGen)
                && (verifiedInsGen == 0L || cachedObs.insertionGeneration == verifiedInsGen);
            if (obsFresh) {
                matchedSim = cachedObs.sim;
            } else {
                // Use strictly side-effect-free identity readback during Apply validation so a
                // mismatched card swap NEVER tears down an existing runtime before rejection!
                matchedSim = readSimIdentitySideEffectFree(matchedKey, verifiedOwGen, verifiedInsGen);
                UsbReaderArbiter.ReaderSnapshot liveAfter = arbiter.snapshot(matchedKey);
                if (liveAfter == null || !liveAfter.attached || liveAfter.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED
                        || liveAfter.ownershipGeneration != verifiedOwGen || liveAfter.insertionGeneration != verifiedInsGen) {
                    return ApplyResult.NO_MATCHING_LOCAL_READER;
                }
            }
            if (!wantCard.isEmpty() && (matchedSim == null || !wantCard.equals(matchedSim.iccid))) {
                return ApplyResult.NO_MATCHING_LOCAL_READER;
            }
        }

        boolean shouldActivate;
        long activeHandleToTeardown = 0L;
        String currentIccid = matchedSim != null ? matchedSim.iccid : "";
        final String retryExpectedCard = !wantCard.isEmpty() ? wantCard : currentIccid;
        final long retryExpectedOwGen = verifiedOwGen;
        final long retryExpectedInsGen = verifiedInsGen;
        boolean permBlocked;
        long holdoffRem;

        synchronized (stateLock) {
            if (hasBusyPaidOpLocked() || lifecycleTransitionInFlight) {
                return ApplyResult.DEFERRED_BUSY;
            }
            if (!wantCard.isEmpty() && !currentIccid.isEmpty() && !wantCard.equals(currentIccid)) {
                return ApplyResult.NO_MATCHING_LOCAL_READER;
            }
            String currentKey = !sessionReaderKey.isEmpty() ? sessionReaderKey : readerKey;
            boolean sameReader = matchedKey.equals(currentKey);
            boolean wasActive = sameReader && (regState == RegistrationState.REGISTERED
                || regState == RegistrationState.REGISTERING || desiredRegistered);
            boolean manuallyStopped = isManuallyStoppedLocked(matchedKey, currentIccid);
            shouldActivate = wasActive || startIfStopped || (overrides.autoRegisterOnLocal && !manuallyStopped);
            if (!shouldActivate) {
                return ApplyResult.SAVED_ONLY;
            }
            if (isCardPolicyUnverifiedLocked(currentIccid, matchedKey)) {
                throw new IOException("Carrier policy for this SIM is unverified; use explicit recovery with verified ICCID");
            }
            // Ordinary Save & Apply NEVER clears a permanent carrier rejection latch;
            // user must invoke explicit acknowledgePermanentFailureAndRegister().
            permBlocked = permanentFailureForLocked(currentIccid, matchedKey) != null;
            if (permBlocked) {
                return ApplyResult.PERMANENT_BLOCKED;
            }
            holdoffRem = remainingCarrierHoldoffLocked(currentIccid, matchedKey);
            if (holdoffRem > 0L) {
                cancelRetryTimerLocked();
                desiredRegistered = true;
                desiredReaderKey = matchedKey;
                desiredCardId = retryExpectedCard;
                desiredOwnershipGen = retryExpectedOwGen;
                desiredInsertionGen = retryExpectedInsGen;
                activeCarrierHoldoffUntilMs = scheduler.nowMs() + holdoffRem;
                nextRetryAtMs = activeCarrierHoldoffUntilMs;
                opGeneration++;
                final long expectedGen = opGeneration;
                retryTimer = scheduler.schedule(holdoffRem, () ->
                    runScheduledRetry(matchedKey, expectedGen, retryExpectedCard, retryExpectedOwGen, retryExpectedInsGen));
                saveSessionIntentLocked();
                notifyListeners();
                return ApplyResult.DEFERRED_HOLDOFF;
            }
            // Reserve lifecycle transition atomically before any teardown/register so paid calls/SMS cannot enter.
            lifecycleTransitionInFlight = true;
            if (wasActive && runtimeHandle > 0L) {
                activeHandleToTeardown = runtimeHandle;
            }
            clearManualStopLocked();
            staleCardSwapBlocked = false;
        }

        try {
            // Re-check live arbiter barrier & generations right before teardown under our reservation.
            if (arbiter != null) {
                UsbReaderArbiter.ReaderSnapshot live = arbiter.snapshot(matchedKey);
                if (live == null || !live.attached || live.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                    return ApplyResult.NO_MATCHING_LOCAL_READER;
                }
                if (live.hasActiveOrQueuedBarrier() || live.transitionPending) {
                    return ApplyResult.DEFERRED_BUSY;
                }
                if ((verifiedOwGen > 0L && live.ownershipGeneration != verifiedOwGen)
                        || (verifiedInsGen > 0L && live.insertionGeneration != verifiedInsGen)) {
                    return ApplyResult.NO_MATCHING_LOCAL_READER;
                }
            }
            if (activeHandleToTeardown > 0L) {
                teardownExactHandle(activeHandleToTeardown, false, false, false, false, true);
            }
            attemptRegister(matchedKey, null, true, false,
                !wantCard.isEmpty() ? wantCard : currentIccid, verifiedOwGen, verifiedInsGen);
            return ApplyResult.APPLIED;
        } catch (CarrierHoldoffException holdoffEx) {
            return ApplyResult.DEFERRED_HOLDOFF;
        } catch (SupersededAttemptException supersededEx) {
            return ApplyResult.SUPERSEDED;
        } finally {
            synchronized (stateLock) {
                lifecycleTransitionInFlight = false;
                refreshBusySnapshotLocked();
            }
        }
    }

    public State register(String key, Overrides customOverrides) throws Exception {
        return attemptRegister(key, customOverrides, true, false, "", 0L, 0L);
    }

    private State attemptRegister(String key, Overrides customOverrides, boolean manual, boolean allowClearPermanent) throws Exception {
        return attemptRegister(key, customOverrides, manual, allowClearPermanent, "", 0L, 0L);
    }

    private State attemptRegister(String key, Overrides customOverrides, boolean manual, boolean allowClearPermanent,
                                  String expectedCardId, long expectedOwGen, long expectedInsGen) throws Exception {
        if (key == null || key.isEmpty()) {
            throw new IllegalArgumentException("USB reader key required");
        }
        String cleanExpectedCard = expectedCardId == null ? "" : expectedCardId.trim();
        if (customOverrides != null) {
            saveOverridesChecked(customOverrides);
        }
        final long gen;
        synchronized (stateLock) {
            if (shuttingDown) {
                throw new IllegalStateException("Local VoWiFi controller shut down");
            }
            if (!overridesHealthy) {
                failedLayer = "sim";
                statusCode = "overrides_unreadable";
                failureDetail = "Local VoWiFi overrides file is unreadable; refusing registration";
                regState = RegistrationState.FAILED;
                desiredRegistered = false;
                saveSessionIntentLocked();
                if (manual) throw new IOException(failureDetail);
                return state();
            }
            if (unrecoverableDirtyPolicy) {
                if (manual) {
                    throw new IOException("Corrupt carrier policy dirty marker: Retry-After deadline cannot be recovered; refusing registration");
                }
                return state();
            }
            if (!sessionFileHealthy || carrierPolicyPersistFailed || globalPolicyUnknown) {
                if (!allowClearPermanent) {
                    if (manual) {
                        throw new IOException("Carrier policy state is unverified after prior storage failure; use explicit recovery with verified ICCID");
                    }
                    return state();
                }
            }
            if (hasBusyPaidOpLocked()) {
                if (manual) {
                    throw new IllegalStateException("Cannot start or restart VoWiFi while a local call or SMS is active/unconfirmed");
                }
                return state();
            }
            if (manual) {
                cancelRetryTimerLocked();
                cancelHealthTimerLocked();
                clearManualStopLocked();
                staleCardSwapBlocked = false;
                desiredRegistered = true;
                desiredReaderKey = key;
                desiredCardId = cleanExpectedCard;
                desiredOwnershipGen = expectedOwGen;
                desiredInsertionGen = expectedInsGen;
                reconnectAttempt = 0;
                usbResetFastRetryUsed.remove(key);
                nextRetryAtMs = 0L;
                registeredSinceMs = 0L;
                opGeneration++;
                if (sessionFileHealthy && !globalPolicyUnknown && !carrierPolicyPersistFailed) {
                    saveSessionIntentLocked();
                }
            } else {
                if (!desiredRegistered || !key.equals(desiredReaderKey)) {
                    return state();
                }
                if (regState == RegistrationState.REGISTERING) {
                    return state();
                }
            }
            gen = opGeneration;
        }

        long effectiveOwGen = expectedOwGen;
        long effectiveInsGen = expectedInsGen;
        UsbReaderArbiter.ReaderSnapshot readerSnap = arbiter != null ? arbiter.snapshot(key) : null;
        if (arbiter != null) {
            if (readerSnap != null && readerSnap.isLocalOwnedOrRecoverable()
                    && readerSnap.state == UsbReaderArbiter.ReaderState.ERROR_RECOVERY) {
                boolean runRecovery = false;
                synchronized (stateLock) {
                    if (!shuttingDown && gen == opGeneration && desiredRegistered
                            && key.equals(desiredReaderKey) && !hasBusyPaidOpLocked()) {
                        long now = scheduler.nowMs();
                        Long prev = lastLocalUsbResetAtMs.get(key);
                        if (manual || prev == null || now - prev >= LOCAL_USB_RESET_COOLDOWN_MS) {
                            lastLocalUsbResetAtMs.put(key, now);
                            runRecovery = true;
                        }
                    }
                }
                if (!runRecovery) {
                    String waitMsg = readerSnap.lastError.isEmpty()
                        ? "USB reader recovery awaiting cooldown" : readerSnap.lastError;
                    handleAttemptFailure(key, gen, 0L, "sim", "usb_reader_io_error",
                        waitMsg, 0L, false, 0, cleanExpectedCard);
                    return state();
                }
                try {
                    readerSnap = arbiter.recoverLocalTransport(key);
                } catch (Exception recErr) {
                    String recMsg = recErr.getMessage() == null ? "USB reader reset failed" : recErr.getMessage();
                    handleAttemptFailure(key, gen, 0L, "sim", "usb_reader_io_error",
                        recMsg, 0L, false, 0, cleanExpectedCard);
                    if (manual) throw recErr;
                    return state();
                }
                if (readerSnap != null && readerSnap.attached
                        && readerSnap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                    effectiveOwGen = readerSnap.ownershipGeneration;
                    effectiveInsGen = readerSnap.insertionGeneration;
                    synchronized (stateLock) {
                        if (!shuttingDown && gen == opGeneration && desiredRegistered && key.equals(desiredReaderKey)) {
                            desiredOwnershipGen = effectiveOwGen;
                            desiredInsertionGen = effectiveInsGen;
                            observedByReader.remove(key);
                        }
                    }
                }
            }
            if (readerSnap == null || !readerSnap.attached || readerSnap.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                synchronized (stateLock) {
                    if (gen == opGeneration) {
                        cancelRetryTimerLocked();
                        nextRetryAtMs = 0L;
                    }
                }
                notifyListeners();
                if (manual) throw new IOException("USB reader is not in LOCAL_OWNED mode");
                return state();
            }
            if (readerSnap.hasActiveOrQueuedBarrier() || readerSnap.transitionPending) {
                if (!manual) {
                    final long retryOwGen = effectiveOwGen;
                    final long retryInsGen = effectiveInsGen;
                    synchronized (stateLock) {
                        if (gen == opGeneration && desiredRegistered) {
                            long deferMs = computeBackoffDelayMs(Math.max(1, reconnectAttempt), 0L);
                            nextRetryAtMs = scheduler.nowMs() + deferMs;
                            retryTimer = scheduler.schedule(deferMs, () ->
                                runScheduledRetry(key, gen, cleanExpectedCard, retryOwGen, retryInsGen));
                        }
                    }
                    notifyListeners();
                    return state();
                }
                throw new UsbReaderArbiter.BusyException(
                    readerSnap.transitionPending ? "switch_in_progress" : "esim_write_in_progress",
                    readerSnap.transitionPending
                        ? "Reader mode switch or reset is currently in progress"
                        : "Reader is currently locked by an eSIM write operation");
            }
            if ((effectiveOwGen > 0L && readerSnap.ownershipGeneration != effectiveOwGen)
                    || (effectiveInsGen > 0L && readerSnap.insertionGeneration != effectiveInsGen)) {
                if (!manual && !cleanExpectedCard.isEmpty()) {
                    // Re-verify pinned SIM ICCID on the live reader generation instead of silently
                    // dropping auto-reconnect; SIM swaps are caught fail-closed before carrier/runtime setup.
                    effectiveOwGen = readerSnap.ownershipGeneration;
                    effectiveInsGen = readerSnap.insertionGeneration;
                } else {
                    synchronized (stateLock) {
                        if (gen == opGeneration) {
                            cancelRetryTimerLocked();
                            nextRetryAtMs = 0L;
                        }
                    }
                    notifyListeners();
                    if (manual) throw new IOException("USB reader or SIM card changed before registration started");
                    return state();
                }
            }
        }

        final long owGen = readerSnap != null ? readerSnap.ownershipGeneration : 0L;
        final long insGen = readerSnap != null ? readerSnap.insertionGeneration : 0L;

        synchronized (stateLock) {
            if (shuttingDown || gen != opGeneration || !desiredRegistered) {
                if (manual) throw new SupersededAttemptException("Registration attempt superseded before SIM check");
                return state();
            }
            cancelRetryTimerLocked();
            nextRetryAtMs = 0L;
            regState = RegistrationState.REGISTERING;
            registrationStage = "sim_check";
            stageDetail = "";
            statusCode = reconnectAttempt > 0 ? "reconnecting" : "registering";
            if (manual) {
                failedLayer = "";
                failureDetail = "";
                sipStatusCode = 0;
            }
        }
        notifyListeners();

        // Pre-read fresh SIM EF identity BEFORE initializing active VoWiFi runtime; abort on error
        // so stale SIM identities from an earlier card can never be carried forward.
        SimIdentity sim;
        ObservedSimEntry cachedObs;
        synchronized (stateLock) {
            cachedObs = observedByReader.get(key);
        }
        boolean obsFresh = cachedObs != null && cachedObs.sim != null && !cachedObs.sim.iccid.isEmpty()
            && (owGen == 0L || cachedObs.ownershipGeneration == owGen)
            && (insGen == 0L || cachedObs.insertionGeneration == insGen);
        if (obsFresh) {
            sim = cachedObs.sim;
        } else {
            try {
                sim = readAndCacheSimForAttempt(key, gen, owGen, insGen);
            } catch (Exception simErr) {
                String msg = simErr.getMessage() == null ? "Failed to read local SIM identity" : simErr.getMessage();
                boolean usbIoErr = UsbReaderArbiter.isRecoverableUsbIoFailure(simErr);
                String failCode = usbIoErr ? "usb_reader_io_error" : "sim_read_failed";
                String failCard = cleanExpectedCard;
                if (usbIoErr) {
                    UsbRecoveryOutcome recovery = recoverLocalUsbAfterIoFailure(key, gen, cleanExpectedCard);
                    if (recovery.kind == UsbRecoveryOutcome.Kind.SIM_MISMATCH) {
                        failCode = "sim_identity_mismatch";
                        msg = recovery.detail;
                        if (!recovery.pinnedIccid.isEmpty()) failCard = recovery.pinnedIccid;
                    }
                }
                handleAttemptFailure(key, gen, 0L, "sim", failCode, msg, 0L, false, 0, failCard);
                if (manual) throw simErr;
                return state();
            }
        }
        if (!cleanExpectedCard.isEmpty() && !cleanExpectedCard.equals(sim.iccid)) {
            long staleSwapHandle = 0L;
            synchronized (stateLock) {
                if (!shuttingDown && gen == opGeneration && runtimeHandle > 0L
                        && key.equals(sessionReaderKey) && !hasBusyPaidOpLocked()) {
                    staleSwapHandle = runtimeHandle;
                }
            }
            if (staleSwapHandle > 0L) {
                teardownRuntimeOnlyForUsbRecovery(staleSwapHandle, gen);
            }
            IOException swapErr = new IOException("SIM card changed (" + sim.iccid + " != expected " + cleanExpectedCard + "); aborting registration");
            handleAttemptFailure(key, gen, 0L, "sim", "sim_identity_mismatch", swapErr.getMessage(), 0L, false, 0, sim.iccid);
            if (manual) throw swapErr;
            return state();
        }
        if (sim.pinRequired) {
            IOException pinErr = new IOException("SIM PIN unlock required before local VoWiFi registration");
            handleAttemptFailure(key, gen, 0L, "sim", "pin_required", pinErr.getMessage(), 0L, false, 0, sim.iccid);
            if (manual) throw pinErr;
            return state();
        }

        // Unified carrier admission gate for EVERY trigger (manual, auto-start, retry, apply):
        // check carrier Retry-After deadline FIRST (even during explicit permanent-failure recovery),
        // then verify permanent/unverified authorization WITHOUT clearing the old durable guard yet!
        // The old guard is atomically replaced by the new attempt's WAL guard in a SINGLE durable write
        // immediately before REGISTER dispatch so neither a failed save nor a mid-setup restart can drop it.
        final boolean deferredRecoveryCommit;
        synchronized (stateLock) {
            if (shuttingDown || gen != opGeneration || !desiredRegistered) {
                if (manual) throw new SupersededAttemptException("Registration attempt superseded before carrier gate");
                return state();
            }
            long pendingHoldoffRem = remainingCarrierHoldoffLocked(sim.iccid, key);
            if (pendingHoldoffRem > 0L) {
                long now = scheduler.nowMs();
                activeCarrierHoldoffUntilMs = now + pendingHoldoffRem;
                nextRetryAtMs = activeCarrierHoldoffUntilMs;
                regState = RegistrationState.FAILED;
                registrationStage = "stopped";
                statusCode = "carrier_retry_after";
                failedLayer = "ims_sip";
                long sec = Math.max(1L, (pendingHoldoffRem + 999L) / 1000L);
                failureDetail = "Carrier Retry-After holdoff active (" + sec + "s remaining)";
                PermanentFailureRecord permRecHold = permanentFailureForLocked(sim.iccid, key);
                boolean cardUnverifiedHold = isCardPolicyUnverifiedLocked(sim.iccid, key);
                if (permRecHold == null && !cardUnverifiedHold) {
                    final String holdCard = !cleanExpectedCard.isEmpty() ? cleanExpectedCard : sim.iccid;
                    desiredCardId = holdCard;
                    desiredOwnershipGen = owGen;
                    desiredInsertionGen = insGen;
                    retryTimer = scheduler.schedule(pendingHoldoffRem, () ->
                        runScheduledRetry(key, gen, holdCard, owGen, insGen));
                    saveSessionIntentLocked();
                } else {
                    desiredRegistered = false;
                }
                notifyListeners();
                if (manual) {
                    throw new CarrierHoldoffException(pendingHoldoffRem, failureDetail);
                }
                return state();
            }
            PermanentFailureRecord permRec = permanentFailureForLocked(sim.iccid, key);
            boolean cardUnverified = isCardPolicyUnverifiedLocked(sim.iccid, key);
            if (permRec != null || cardUnverified) {
                if (allowClearPermanent && !cleanExpectedCard.isEmpty() && cleanExpectedCard.equals(sim.iccid)) {
                    // Defer clearing old guard until the single atomic pre-dispatch WAL commit below.
                    deferredRecoveryCommit = true;
                } else {
                    if (permRec != null) {
                        permanentFailure = true;
                        statusCode = permRec.code.isEmpty() ? "permanent_rejection" : permRec.code;
                        failureDetail = permRec.detail.isEmpty() ? "Carrier permanently rejected registration" : permRec.detail;
                        sipStatusCode = permRec.sipCode;
                    } else {
                        statusCode = "carrier_policy_persist_failed";
                        failureDetail = "Prior carrier registration/policy for this SIM is unverified; use explicit card-verified recovery";
                    }
                    regState = RegistrationState.FAILED;
                    registrationStage = "stopped";
                    failedLayer = "ims_sip";
                    desiredRegistered = false;
                    nextRetryAtMs = 0L;
                    if (sessionFileHealthy && !globalPolicyUnknown && !carrierPolicyPersistFailed) {
                        saveSessionIntentLocked();
                    }
                    notifyListeners();
                    if (manual) {
                        throw new IOException(failureDetail);
                    }
                    return state();
                }
            } else {
                deferredRecoveryCommit = false;
            }
        }

        LocalProxyPoolStore.ResolvedRoute localRoute;
        try {
            localRoute = proxyPoolStore.resolveForCard(sim.iccid, "");
        } catch (LocalProxyPoolStore.PoolUnreadableException unreadableErr) {
            handleAttemptFailure(key, gen, 0L, "proxy", "proxy_pool_unreadable",
                unreadableErr.getMessage(), 0L, false, 0, sim.iccid);
            if (manual) throw unreadableErr;
            return state();
        } catch (Exception routeErr) {
            handleAttemptFailure(key, gen, 0L, "proxy", "proxy_binding_invalid",
                routeErr.getMessage() == null ? "Invalid local proxy binding" : routeErr.getMessage(),
                0L, false, 0, sim.iccid);
            if (manual) throw routeErr;
            return state();
        }

        Overrides ov;
        synchronized (stateLock) {
            if (shuttingDown || gen != opGeneration || !desiredRegistered) {
                if (manual) throw new SupersededAttemptException("Registration attempt superseded before runtime init");
                return state();
            }
            ov = overrides;
            activeProxyId = localRoute.proxyId;
            activeProxyName = localRoute.isDirect() ? "" : localRoute.profile.name;
            simIdentity = sim;
            if (desiredCardId.isEmpty() && !sim.iccid.isEmpty()) {
                desiredCardId = sim.iccid;
            }
            if (owGen > 0L) {
                desiredOwnershipGen = owGen;
            }
            if (insGen > 0L) {
                desiredInsertionGen = insGen;
            }
        }
        notifyListeners();

        long handle;
        try {
            handle = ensureRuntime(key, gen, owGen, insGen, sim.iccid);
        } catch (SupersededAttemptException superseded) {
            if (manual) throw superseded;
            return state();
        } catch (Exception runtimeErr) {
            handleAttemptFailure(key, gen, 0L, "tunnel", "runtime_init_failed",
                runtimeErr.getMessage() == null ? "Failed to open USB reader runtime" : runtimeErr.getMessage(),
                0L, false, 0, sim.iccid);
            if (manual) throw runtimeErr;
            return state();
        }
        updateDnsServers();

        final long attemptId;
        final String walCardKey = cardPolicyKey(sim.iccid, key);
        IOException walPersistFailure = null;
        synchronized (stateLock) {
            if (shuttingDown || gen != opGeneration || !desiredRegistered || runtimeHandle != handle) {
                if (manual) throw new SupersededAttemptException("Registration attempt superseded before VoWiFiRegister");
                return state();
            }
            attemptId = ++attemptSeq;
            // Single atomic pre-dispatch commit: transition directly from any prior permanent/pending guard
            // into THIS attempt's WAL guard with lossless rollback on IOException!
            PermanentFailureRecord prevPerm = permanentFailuresByCard.get(walCardKey);
            boolean prevPermFlag = permanentFailure;
            boolean alreadyPending = pendingPolicyCards.contains(walCardKey);
            Long prevAttemptOwner = pendingPolicyAttemptByCard.get(walCardKey);
            if (deferredRecoveryCommit) {
                permanentFailuresByCard.remove(walCardKey);
                permanentFailure = false;
            }
            pendingPolicyCards.add(walCardKey);
            pendingPolicyAttemptByCard.put(walCardKey, attemptId);
            if (sessionFile != null) {
                try {
                    ensurePolicySlotProvisionedLocked();
                    saveSessionIntentLockedChecked(deferredRecoveryCommit);
                } catch (IOException walErr) {
                    // Roll back EVERY in-memory policy mutation so failed recovery never drops prior guards!
                    if (deferredRecoveryCommit) {
                        if (prevPerm != null) permanentFailuresByCard.put(walCardKey, prevPerm);
                        permanentFailure = prevPermFlag;
                    }
                    if (!alreadyPending) pendingPolicyCards.remove(walCardKey);
                    if (prevAttemptOwner == null) pendingPolicyAttemptByCard.remove(walCardKey);
                    else pendingPolicyAttemptByCard.put(walCardKey, prevAttemptOwner);
                    desiredRegistered = false;
                    regState = RegistrationState.FAILED;
                    registrationStage = "stopped";
                    statusCode = "carrier_policy_persist_failed";
                    failureDetail = "Storage unavailable for carrier policy journal before registration: " + walErr.getMessage();
                    walPersistFailure = walErr;
                }
            }
            if (walPersistFailure == null) {
                activeAttemptId = attemptId;
                registerInFlightAttemptId = attemptId;
                lastUsbApduFailureAttemptId = 0L;
                pendingInFlightAttemptId = 0L;
                pendingInFlightHoldoffMs = 0L;
                pendingInFlightPermanent = false;
                pendingInFlightPermCode = "";
                pendingInFlightPermDetail = "";
                pendingInFlightSipCode = 0;
                registrationStage = "epdg_connecting";
                stageDetail = "";
            }
        }
        notifyListeners();
        if (walPersistFailure != null) {
            if (manual) throw walPersistFailure;
            return state();
        }

        JSONObject cfg = new JSONObject();
        cfg.put("attempt_id", attemptId);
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
        if (!sim.impi.isEmpty()) cfg.put("impi", sim.impi);
        if (!sim.impu.isEmpty()) cfg.put("impu", sim.impu);
        if (!sim.imsDomain.isEmpty()) cfg.put("ims_domain", sim.imsDomain);
        if (!sim.accessType.isEmpty()) cfg.put("access_type", sim.accessType);
        if (!ov.epdgAddress.isEmpty()) {
            cfg.put("epdg_address", ov.epdgAddress);
        } else if (!sim.epdgFqdn.isEmpty()) {
            cfg.put("epdg_address", sim.epdgFqdn);
        }
        if (!ov.pcscf.isEmpty()) {
            JSONArray pcscfArr = new JSONArray();
            for (String p : ov.pcscf.split(",")) {
                String trimmed = p.trim();
                if (!trimmed.isEmpty()) pcscfArr.put(trimmed);
            }
            cfg.put("pcscf", pcscfArr);
        }
        if (!ov.imsApn.isEmpty()) cfg.put("ims_apn", ov.imsApn);
        if (!ov.pani.isEmpty()) {
            cfg.put("access_network_info", ov.pani);
        } else if (!sim.pani.isEmpty()) {
            cfg.put("access_network_info", sim.pani);
        }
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
        boolean terminalReduced = false;
        try {
            try {
                raw = bridge.vowifiRegister(handle, cfg.toString());
                resp = parseJson(raw, "Local VoWiFi registration failed");
            } catch (Exception regEx) {
                terminalReduced = true;
                boolean owned = handleAmbiguousRegisterReply(key, gen, attemptId, handle, sim.iccid,
                    regEx.getMessage() == null ? "lost reply" : regEx.getMessage());
                if (!owned && manual) {
                    throw new SupersededAttemptException("Registration attempt superseded while in flight");
                }
                if (manual) throw regEx;
                return state();
            }

            Runnable hook = beforeTerminalReduceHook;
            if (hook != null) hook.run();

            // Single authoritative terminal reducer: clear registerInFlightAttemptId strictly inside
            // the same stateLock transition that publishes terminal state and finalizes WAL!
            JSONObject stObj = resp.optJSONObject("status");
            long respAttemptId = resp.optLong("attempt_id", 0L);
            if (stObj == null || (respAttemptId > 0L && respAttemptId != attemptId)) {
                String err = resp.optString("error", "Incomplete or mismatched registration status");
                terminalReduced = true;
                boolean owned = handleAmbiguousRegisterReply(key, gen, attemptId, handle, sim.iccid, err);
                if (!owned && manual) {
                    throw new SupersededAttemptException("Registration attempt superseded while in flight");
                }
                if (manual) throw new IOException(err);
                return state();
            }

            if (!resp.optBoolean("ok", false)) {
                String err = resp.optString("error", "Local VoWiFi registration failed");
                String errCode = stObj.optString("code", "failed");
                String errLayer = stObj.optString("failed_layer", "");
                boolean isPerm = stObj.optBoolean("permanent_failure", false);
                int rawSip = resp.optInt("sip_code", 0);
                if (rawSip <= 0) {
                    JSONObject health = stObj.optJSONObject("health");
                    if (health != null) rawSip = health.optInt("ims_status_code", 0);
                }
                long holdoffMs = parseRetryAfterHoldoffMs(stObj);
                int sipCode = terminalFailureSipCode(rawSip, errLayer, isPerm, holdoffMs);
                boolean apduUsbIoFailed;
                synchronized (stateLock) {
                    apduUsbIoFailed = (lastUsbApduFailureAttemptId == attemptId);
                    if (apduUsbIoFailed) {
                        lastUsbApduFailureAttemptId = 0L;
                    }
                }
                boolean usbIoErr = apduUsbIoFailed || UsbReaderArbiter.isRecoverableUsbIoFailureMessage(err);
                if (usbIoErr) {
                    UsbRecoveryOutcome recovery = recoverLocalUsbAfterIoFailure(key, gen, sim.iccid);
                    if (recovery.kind == UsbRecoveryOutcome.Kind.SIM_MISMATCH) {
                        errLayer = "sim";
                        errCode = "sim_identity_mismatch";
                        err = recovery.detail;
                        holdoffMs = 0L;
                    } else {
                        errLayer = "eap_aka";
                        errCode = "usb_reader_io_error";
                    }
                    isPerm = false;
                    sipCode = 0;
                }
                terminalReduced = true;
                boolean applied = handleAttemptFailure(key, gen, attemptId, errLayer, errCode, err, holdoffMs, isPerm, sipCode, sim.iccid);
                if (!applied && manual) {
                    throw new SupersededAttemptException("Registration attempt superseded while in flight");
                }
                if (manual) {
                    throw new IOException(err);
                }
                return state();
            }
            terminalReduced = true;
            boolean applied = applyStatusJsonFor(stObj, handle, gen, attemptId, walCardKey);
            if (!applied && manual) {
                throw new SupersededAttemptException("Registration attempt superseded before status finalization");
            }
            return state();
        } finally {
            if (!terminalReduced) {
                synchronized (stateLock) {
                    if (registerInFlightAttemptId == attemptId) {
                        registerInFlightAttemptId = 0L;
                    }
                }
            }
        }
    }

    /**
     * Handles lost, malformed, statusless, or attempt-mismatched registration replies after
     * REGISTER dispatch. Checks attempt ownership BEFORE reading/clearing pendingInFlight*
     * so a superseded attempt can NEVER consume a newer attempt's captured carrier policy.
     */
    private boolean handleAmbiguousRegisterReply(String key, long gen, long attemptId, long handle,
                                                 String iccid, String errMsg) {
        synchronized (stateLock) {
            if (registerInFlightAttemptId == attemptId) {
                registerInFlightAttemptId = 0L;
            }
            if (shuttingDown || gen != opGeneration || activeAttemptId != attemptId || runtimeHandle != handle) {
                return false; // Superseded attempt: do NOT touch newer attempt's captured policy!
            }
            long capturedHoldoff = 0L;
            boolean capturedPerm = false;
            String capturedCode = "";
            String capturedDetail = "";
            int capturedSip = 0;
            if (pendingInFlightAttemptId == attemptId) {
                capturedHoldoff = pendingInFlightHoldoffMs;
                capturedPerm = pendingInFlightPermanent;
                capturedCode = pendingInFlightPermCode;
                capturedDetail = pendingInFlightPermDetail;
                capturedSip = pendingInFlightSipCode;
                pendingInFlightAttemptId = 0L;
                pendingInFlightHoldoffMs = 0L;
                pendingInFlightPermanent = false;
                pendingInFlightPermCode = "";
                pendingInFlightPermDetail = "";
                pendingInFlightSipCode = 0;
            }
            cancelRetryTimerLocked();
            cancelHealthTimerLocked();
            regState = RegistrationState.FAILED;
            registrationStage = "stopped";
            stageDetail = "";
            imsRegistered = false;
            tunnelReady = false;
            voiceAvailable = false;
            messagingAvailable = false;
            desiredRegistered = false;
            nextRetryAtMs = 0L;
            reconnectAttempt = 0;
            String ck = cardPolicyKey(iccid, key);
            pendingPolicyCards.add(ck);
            pendingPolicyAttemptByCard.remove(ck);
            if (capturedHoldoff > 0L) {
                long until = scheduler.nowMs() + capturedHoldoff;
                Long prev = carrierHoldoffUntilByCard.get(ck);
                if (prev == null || until > prev) carrierHoldoffUntilByCard.put(ck, until);
                if (until > activeCarrierHoldoffUntilMs) activeCarrierHoldoffUntilMs = until;
            }
            if (capturedPerm) {
                permanentFailuresByCard.put(ck, new PermanentFailureRecord(capturedCode, capturedDetail, capturedSip));
                permanentFailure = true;
                if (capturedSip > 0) sipStatusCode = capturedSip;
            }
            failedLayer = capturedPerm ? "ims_sip" : "tunnel";
            statusCode = capturedPerm && !capturedCode.isEmpty() ? capturedCode : "carrier_policy_persist_failed";
            failureDetail = capturedPerm && !capturedDetail.isEmpty()
                ? capturedDetail
                : ("Ambiguous registration reply (" + errMsg + "); reconcile carrier policy for this SIM before retrying");
            // Persist this card's pending_policy_cards entry + captured policy cleanly.
            try {
                saveSessionIntentLockedChecked(false);
            } catch (IOException ignored) {
                String txId = newGuardTokenId();
                writeIncompletePolicyGuardLocked("ambiguous", ck, txId);
                boolean dirtyRecorded = appendDirtyPolicyMarkerLocked("ambiguous", ck, txId);
                if (dirtyRecorded) {
                    recordCommittedGuardTxLocked(txId);
                    deleteIncompletePolicyGuardLocked();
                    dirtyMarkerNeedsFlush = true;
                } else {
                    boolean slotRecorded = writePolicySlotDirtyLocked("ambiguous", ck, txId);
                    if (slotRecorded) {
                        recordCommittedGuardTxLocked(txId);
                        deleteIncompletePolicyGuardLocked();
                        dirtyMarkerNeedsFlush = true;
                        slotNeedsFlush = true;
                    } else {
                        carrierPolicyPersistFailed = true;
                        globalPolicyUnknown = true;
                        unrecoverableDirtyPolicy = true;
                        sessionFileHealthy = false;
                    }
                }
            }
        }
        notifyListeners();
        return true;
    }

    private void runScheduledRetry(String key, long expectedGen) {
        runScheduledRetry(key, expectedGen, "", 0L, 0L);
    }

    private void runScheduledRetry(String key, long expectedGen, String expectedCardId,
                                   long expectedOwGen, long expectedInsGen) {
        synchronized (stateLock) {
            if (shuttingDown || isCardPolicyUnverifiedLocked(expectedCardId, key)
                    || !desiredRegistered || expectedGen != opGeneration || !key.equals(desiredReaderKey)) {
                return;
            }
            if (regState == RegistrationState.REGISTERED || regState == RegistrationState.REGISTERING
                    || hasBusyPaidOpLocked() || lifecycleTransitionInFlight || permanentFailure) {
                return;
            }
        }
        try {
            attemptRegister(key, null, false, false, expectedCardId, expectedOwGen, expectedInsGen);
        } catch (Exception ignored) {
        }
    }

    private static boolean isNonRetryableCode(String code, SimIdentity sim) {
        if (sim != null && sim.pinRequired) return true;
        if (code == null) return false;
        switch (code) {
            case "proxy_binding_invalid":
            case "proxy_pool_unreadable":
            case "overrides_unreadable":
            case "carrier_policy_persist_failed":
            case "pin_required":
            case "identity_invalid":
            case "stale_runtime_blocked":
            case "sim_identity_mismatch":
                return true;
            default:
                return false;
        }
    }

    private boolean handleAttemptFailure(String key, long gen, long expectedAttemptId,
                                         String layer, String code, String detail,
                                         long holdoffMs, boolean permanent, int sipCode,
                                         String cardIccid) {
        boolean readerEligible = isReaderLocallyEligible(key);
        synchronized (stateLock) {
            if (expectedAttemptId > 0L && registerInFlightAttemptId == expectedAttemptId) {
                registerInFlightAttemptId = 0L;
            }
            if (gen != opGeneration || shuttingDown) {
                return false;
            }
            if (expectedAttemptId > 0L && activeAttemptId != expectedAttemptId) {
                return false;
            }
            cancelHealthTimerLocked();
            regState = RegistrationState.FAILED;
            registrationStage = "stopped";
            stageDetail = "";
            statusCode = (code == null || code.isEmpty()) ? "failed" : code;
            failedLayer = layer == null ? "" : layer;
            failureDetail = detail == null ? "" : detail;
            sipStatusCode = terminalFailureSipCode(sipCode, failedLayer, permanent, holdoffMs);
            imsRegistered = false;
            tunnelReady = false;
            voiceAvailable = false;
            messagingAvailable = false;
            registeredSinceMs = 0L;
            if ("proxy_binding_invalid".equals(statusCode) || "proxy_pool_unreadable".equals(statusCode)) {
                activeProxyName = "";
            }
            if ("sim_identity_mismatch".equals(statusCode)) {
                desiredRegistered = false;
                staleCardSwapBlocked = true;
                cancelRetryTimerLocked();
                nextRetryAtMs = 0L;
            }
            boolean nonRetryable = permanent || isNonRetryableCode(statusCode, simIdentity);
            commitCarrierOutcomeLocked(cardIccid, key, holdoffMs, permanent, statusCode, failureDetail, sipStatusCode,
                nonRetryable, expectedAttemptId);
            if ("sim_identity_mismatch".equals(statusCode) && expectedAttemptId == 0L
                    && sessionFileHealthy && !globalPolicyUnknown && !carrierPolicyPersistFailed) {
                saveSessionIntentLocked();
            }
            if (!nonRetryable && desiredRegistered && key.equals(desiredReaderKey)) {
                long effectiveHoldoff = Math.max(holdoffMs, remainingCarrierHoldoffLocked(cardIccid, key));
                scheduleReconnectLocked(effectiveHoldoff, readerEligible);
            }
        }
        notifyListeners();
        return true;
    }

    private void scheduleReconnectLocked(long holdoffMs, boolean readerEligible) {
        if (shuttingDown || !desiredRegistered || desiredReaderKey.isEmpty() || permanentFailure) {
            return;
        }
        if (hasBusyPaidOpLocked()) {
            nextRetryAtMs = 0L;
            return;
        }
        if (!readerEligible) {
            cancelRetryTimerLocked();
            nextRetryAtMs = 0L;
            return;
        }
        cancelRetryTimerLocked();
        reconnectAttempt++;
        long delayMs = computeBackoffDelayMs(reconnectAttempt, holdoffMs);
        nextRetryAtMs = scheduler.nowMs() + delayMs;
        final String targetKey = desiredReaderKey;
        final long expectedGen = opGeneration;
        final String targetCard = desiredCardId;
        final long targetOw = desiredOwnershipGen;
        final long targetIns = desiredInsertionGen;
        retryTimer = scheduler.schedule(delayMs, () ->
            runScheduledRetry(targetKey, expectedGen, targetCard, targetOw, targetIns));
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
        long directMs = Math.max(0L, statusObj.optLong("retry_after_ms", 0L));
        long healthMs = 0L;
        JSONObject health = statusObj.optJSONObject("health");
        if (health != null) {
            String untilIso = health.optString("ims_retry_after_until", "").trim();
            if (!untilIso.isEmpty()) {
                try {
                    long untilMs = java.time.Instant.parse(untilIso).toEpochMilli();
                    healthMs = Math.max(0L, untilMs - scheduler.nowMs());
                } catch (Exception ignored) {
                }
            }
        }
        return Math.max(directMs, healthMs);
    }

    public void unregisterForReader(String key) {
        unregisterForReader(key, true);
    }

    public void unregisterForReader(String key, boolean forceEndCall) {
        boolean clearIntent = false;
        boolean detached = false;
        if (arbiter != null && key != null && !key.isEmpty()) {
            UsbReaderArbiter.ReaderSnapshot snap = arbiter.snapshot(key);
            if (snap == null || !snap.attached) {
                detached = true;
            } else if (snap.ownerMode == UsbReaderArbiter.OwnerMode.REMOTE_SHARED) {
                clearIntent = true;
            }
        }
        boolean matchesActive;
        synchronized (stateLock) {
            if (key != null && !key.isEmpty()) {
                observedByReader.remove(key);
                if (detached) {
                    lastLocalUsbResetAtMs.remove(key);
                    usbResetFastRetryUsed.remove(key);
                }
                if (detached && key.equals(manualStopReaderKey)) {
                    clearManualStopLocked();
                }
            }
            String current = !sessionReaderKey.isEmpty() ? sessionReaderKey
                : (!readerKey.isEmpty() ? readerKey : desiredReaderKey);
            matchesActive = key == null || key.isEmpty() || key.equals(current);
        }
        if (!matchesActive) {
            notifyListeners();
            return;
        }
        try {
            teardownExactHandle(0L, clearIntent, false, false, forceEndCall, true);
        } catch (Exception ignored) {
        }
    }

    /**
     * Explicit user Stop action: refuses if a local call or SMS is active/unconfirmed
     * (Hangup and Reject remain independent), and persists Stop intent atomically BEFORE
     * clearing state so a disk write failure is never masked as a successful Stop.
     */
    public void unregisterChecked() throws IOException {
        teardownExactHandle(0L, true, false, true, false, true);
    }

    public void unregister() {
        try {
            teardownExactHandle(0L, true, false, true, false, true);
        } catch (IOException persistErr) {
            synchronized (stateLock) {
                statusCode = "session_persist_failed";
                failureDetail = persistErr.getMessage() == null ? "Failed to persist stop state" : persistErr.getMessage();
            }
            notifyListeners();
        }
    }

    /**
     * Shuts down active native resources and timers on Service onDestroy without
     * wiping persisted desired-registration session state on disk.
     */
    public void shutdown() {
        try {
            teardownExactHandle(0L, false, true, false, true, true);
        } catch (IOException ignored) {
        }
    }

    private void teardownExactHandle(long expectedHandle, boolean clearDesiredIntent,
                                     boolean permanentShutdown, boolean recordManualStop,
                                     boolean forceEndCall, boolean bumpOpGeneration) throws IOException {
        long oldHandle;
        LocalAudioBridge oldAudio;
        LocalCallRecord endedCallRecord = null;
        synchronized (stateLock) {
            if (expectedHandle > 0L && runtimeHandle != expectedHandle) {
                return; // Runtime already replaced or torn down
            }
            if (!forceEndCall && !permanentShutdown && hasBusyPaidOpLocked()) {
                throw new IllegalStateException("Cannot stop or replace local VoWiFi while a call or SMS is active/unconfirmed; hang up first");
            }
            // Snapshot old intent values so a failed atomic session write rolls back cleanly.
            boolean prevDesired = desiredRegistered;
            String prevDesiredReader = desiredReaderKey;
            String prevDesiredCard = desiredCardId;
            long prevDesiredOwGen = desiredOwnershipGen;
            long prevDesiredInsGen = desiredInsertionGen;
            String prevStopReader = manualStopReaderKey;
            String prevStopCard = manualStopCardId;
            int prevReconnectAttempt = reconnectAttempt;

            if (recordManualStop) {
                String stopKey = !sessionReaderKey.isEmpty() ? sessionReaderKey
                    : (!readerKey.isEmpty() ? readerKey : desiredReaderKey);
                String stopCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                if (stopKey != null && !stopKey.isEmpty()) {
                    manualStopReaderKey = stopKey;
                    manualStopCardId = stopCard == null ? "" : stopCard;
                }
            }
            if (clearDesiredIntent) {
                desiredRegistered = false;
                desiredReaderKey = "";
                desiredCardId = "";
                desiredOwnershipGen = 0L;
                desiredInsertionGen = 0L;
                reconnectAttempt = 0;
            }
            if (recordManualStop) {
                try {
                    saveSessionIntentLockedChecked();
                } catch (IOException persistErr) {
                    desiredRegistered = prevDesired;
                    desiredReaderKey = prevDesiredReader;
                    desiredCardId = prevDesiredCard;
                    desiredOwnershipGen = prevDesiredOwGen;
                    desiredInsertionGen = prevDesiredInsGen;
                    volatileDesiredReaderKey = prevDesiredReader;
                    manualStopReaderKey = prevStopReader;
                    manualStopCardId = prevStopCard;
                    reconnectAttempt = prevReconnectAttempt;
                    throw persistErr;
                }
            } else if (clearDesiredIntent) {
                saveSessionIntentLocked();
            }

            if (bumpOpGeneration) {
                opGeneration++;
                cancelRetryTimerLocked();
                nextRetryAtMs = 0L;
            }
            activeAttemptId = ++attemptSeq;
            registerInFlightAttemptId = 0L;
            cancelHealthTimerLocked();
            registeredSinceMs = 0L;
            if (permanentShutdown) {
                shuttingDown = true;
            }
            oldHandle = runtimeHandle;
            runtimeHandle = 0;
            sessionReaderKey = "";
            sessionOwnershipGen = 0L;
            sessionInsertionGen = 0L;
            sessionIncarnation = "";
            sessionIccid = "";
            oldAudio = audioBridge;
            audioBridge = null;
            if (activeCall != null) {
                endedCallRecord = recordCallHistoryLocked(activeCall.callId, activeCall.peer, activeCall.direction, "ended", activeCall.startedAtMs);
            }
            activeCall = null;
            pendingIncoming = null;
            endingUnknown = false;
            uncertainCallId = "";
            staleCardSwapBlocked = false;
            if (bumpOpGeneration || !desiredRegistered) {
                regState = RegistrationState.STOPPED;
                registrationStage = "stopped";
                stageDetail = "";
                statusCode = "stopped";
            }
            tunnelReady = false;
            imsRegistered = false;
            voiceAvailable = false;
            messagingAvailable = false;
            localIp = "";
            pdnFamily = "";
            epdgAddress = "";
            activeProxyName = "";
            failedLayer = "";
            failureDetail = "";
            sipStatusCode = 0;
            permanentFailure = false;
            refreshBusySnapshotLocked();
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
        if (endedCallRecord != null) {
            try {
                historyStore.upsertCallChecked(endedCallRecord);
            } catch (IOException ignored) {
            }
        }
        notifyListeners();
    }

    public State refreshStatus() {
        long handle;
        long gen;
        synchronized (stateLock) {
            handle = runtimeHandle;
            gen = opGeneration;
        }
        if (handle <= 0) return state();
        try {
            String raw = bridge.vowifiStatus(handle);
            if (raw != null && !raw.isEmpty()) {
                applyStatusJsonFor(new JSONObject(raw), handle, gen);
            }
        } catch (Exception ignored) {
        }
        return state();
    }

    /**
     * Validates live UsbReaderArbiter ownership and physical SIM insertion generations
     * outside stateLock before admitting any paid call or SMS operation.
     */
    private void verifyLiveReaderSessionOrThrow(String activeReader, long expectedOwGen, long expectedInsGen, String action) {
        if (arbiter == null || activeReader == null || activeReader.isEmpty()) return;
        UsbReaderArbiter.ReaderSnapshot live = arbiter.snapshot(activeReader);
        if (live == null || !live.attached || live.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
            throw new IllegalStateException("Local reader is no longer in LOCAL_OWNED mode; re-select line before " + action);
        }
        if (live.hasActiveOrQueuedBarrier()) {
            throw new IllegalStateException("eSIM write barrier active on reader; wait before " + action);
        }
        if (live.transitionPending) {
            throw new IllegalStateException("USB reader mode switch or reset is in progress; retry before " + action);
        }
        boolean owChanged = expectedOwGen > 0L && live.ownershipGeneration != expectedOwGen;
        boolean insChanged = expectedInsGen > 0L && live.insertionGeneration != expectedInsGen;
        if (owChanged || insChanged) {
            synchronized (stateLock) {
                if (activeReader.equals(sessionReaderKey) && (sessionOwnershipGen == expectedOwGen || sessionInsertionGen == expectedInsGen)) {
                    staleCardSwapBlocked = true;
                    failedLayer = "call_lease";
                    statusCode = "stale_runtime_blocked";
                    failureDetail = "SIM card or reader ownership changed; re-read SIM and re-register before " + action;
                }
            }
            notifyListeners();
            throw new IllegalStateException("SIM card or reader session changed; re-select line before " + action);
        }
    }

    public ActiveCall dial(String callee) throws Exception {
        return dialForCard("", "", null, callee);
    }

    public ActiveCall dialForCard(String expectedReaderKey, String expectedCardId, String callee) throws Exception {
        return dialForCard(expectedReaderKey, expectedCardId, null, callee);
    }

    public ActiveCall dialForCard(String expectedReaderKey, String expectedCardId,
                                  String expectedSessionToken, String callee) throws Exception {
        String target = normalizeDialTarget(callee);
        String wantReader = expectedReaderKey == null ? "" : expectedReaderKey.trim();
        String wantCard = expectedCardId == null ? "" : expectedCardId.trim();
        long handle;
        String callId = UUID.randomUUID().toString();
        long dialStartedMs = System.currentTimeMillis();
        ActiveCall dialingCall = new ActiveCall(callId, target, "out", "DIALING", dialStartedMs);
        synchronized (callOpLock) {
            if (isExternalCallBusy()) {
                throw new IllegalStateException("Another call is currently active");
            }
            // Pre-read active session generations & validate live arbiter BEFORE mutating admission flags.
            final String activeReaderSnap;
            final long expectedOwGen;
            final long expectedInsGen;
            synchronized (stateLock) {
                activeReaderSnap = !sessionReaderKey.isEmpty() ? sessionReaderKey : readerKey;
                expectedOwGen = sessionOwnershipGen;
                expectedInsGen = sessionInsertionGen;
            }
            verifyLiveReaderSessionOrThrow(activeReaderSnap, expectedOwGen, expectedInsGen, "dialing");

            synchronized (stateLock) {
                if (lifecycleTransitionInFlight) {
                    throw new IllegalStateException("Local VoWiFi session is restarting; retry dial once ready");
                }
                if (staleCardSwapBlocked || endingUnknown) {
                    throw new IllegalStateException("Previous SIM call termination is unconfirmed; reconcile or end call before dialing");
                }
                if (activeCall != null || pendingIncoming != null || callOperationInFlight) {
                    throw new IllegalStateException("Local VoWiFi call is already active or ringing");
                }
                handle = runtimeHandle;
                if (handle <= 0 || !imsRegistered) {
                    throw new IllegalStateException("Local VoWiFi is not registered");
                }
                String curReader = !sessionReaderKey.isEmpty() ? sessionReaderKey : readerKey;
                if (!curReader.equals(activeReaderSnap) || sessionOwnershipGen != expectedOwGen || sessionInsertionGen != expectedInsGen) {
                    throw new IllegalStateException("Local VoWiFi session changed; re-select line before dialing");
                }
                if (!wantReader.isEmpty() && !wantReader.equals(sessionReaderKey) && !wantReader.equals(readerKey)) {
                    throw new IllegalStateException("Selected local reader changed; re-select line before dialing");
                }
                String activeIccid = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                if (!wantCard.isEmpty() && !wantCard.equals(activeIccid)) {
                    throw new IllegalStateException("Selected SIM card changed; re-select line before dialing");
                }
                if (expectedSessionToken != null) {
                    String currentToken = curReader + "|" + activeIccid + "|" + sessionOwnershipGen
                        + "|" + sessionInsertionGen + "|" + sessionIncarnation;
                    if (expectedSessionToken.trim().isEmpty() || sessionIncarnation.isEmpty()
                            || !expectedSessionToken.trim().equals(currentToken)) {
                        throw new IllegalStateException("Local SIM session token expired or mismatched; re-select line before dialing");
                    }
                }
                locallyCanceledDialId = "";
                callOperationInFlight = true;
                activeCall = dialingCall;
                refreshBusySnapshotLocked();
            }
            try {
                // Re-verify live arbiter after setting busySnapshot so any concurrent switchMode observes our call.
                verifyLiveReaderSessionOrThrow(activeReaderSnap, expectedOwGen, expectedInsGen, "dialing");
                startAudioBridgeLocked(handle);
            } catch (Exception audioErr) {
                synchronized (stateLock) {
                    if (activeCall != null && activeCall.callId.equals(callId)) {
                        activeCall = null;
                    }
                    callOperationInFlight = false;
                    refreshBusySnapshotLocked();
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
                refreshBusySnapshotLocked();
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
            LocalCallRecord failedCallRec = null;
            synchronized (stateLock) {
                wasLocallyCanceled = callId.equals(locallyCanceledDialId);
                if (wasLocallyCanceled) {
                    locallyCanceledDialId = "";
                }
                if (activeCall != null && activeCall.callId.equals(callId)) {
                    if (!wasLocallyCanceled) {
                        failedCallRec = recordCallHistoryLocked(callId, target, "out", "failed", dialStartedMs);
                    }
                    activeCall = null;
                }
                refreshBusySnapshotLocked();
            }
            closeAudioBridge();
            if (failedCallRec != null) {
                try {
                    historyStore.upsertCallChecked(failedCallRec);
                } catch (IOException ignored) {
                }
            }
            notifyListeners();
            if (wasLocallyCanceled) {
                return null;
            }
            throw failure;
        } finally {
            synchronized (stateLock) {
                callOperationInFlight = false;
                refreshBusySnapshotLocked();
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
                if (staleCardSwapBlocked || endingUnknown) {
                    throw new IllegalStateException("Previous SIM call termination is unconfirmed");
                }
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
                refreshBusySnapshotLocked();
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
                    refreshBusySnapshotLocked();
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
                    refreshBusySnapshotLocked();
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
        LocalCallRecord rejectedRec = null;
        synchronized (stateLock) {
            if (pendingIncoming != null && targetCallId.equals(pendingIncoming.callId)) {
                rejectedRec = recordCallHistoryLocked(targetCallId, peer, "in", "rejected", System.currentTimeMillis());
                pendingIncoming = null;
            }
            refreshBusySnapshotLocked();
        }
        if (rejectedRec != null) {
            try {
                historyStore.upsertCallChecked(rejectedRec);
            } catch (IOException ignored) {
            }
        }
        notifyListeners();
    }

    public void hangup() throws Exception {
        synchronized (callOpLock) {
            long handle;
            ActiveCall current;
            String currentUncertain;
            synchronized (stateLock) {
                handle = runtimeHandle;
                current = activeCall;
                currentUncertain = uncertainCallId;
                if (current != null && "DIALING".equals(current.phase)) {
                    locallyCanceledDialId = current.callId;
                }
            }
            closeAudioBridge();
            String callIdToEnd = current != null ? current.callId : currentUncertain;
            if (handle > 0 && callIdToEnd != null && !callIdToEnd.isEmpty()) {
                boolean unconfirmed = false;
                String unconfirmedId = callIdToEnd;
                IOException hangErr = null;
                try {
                    JSONObject resp = parseJson(bridge.vowifiHangup(handle, callIdToEnd), "Failed to hang up local call");
                    JSONObject st = resp.optJSONObject("status");
                    if (st != null && st.optBoolean("ending_unknown", false)) {
                        unconfirmed = true;
                        String cid = st.optString("uncertain_call_id", st.optString("ending_call_id", callIdToEnd));
                        if (!cid.isEmpty()) unconfirmedId = cid;
                    }
                    if (resp.has("ok") && !resp.optBoolean("ok", true)) {
                        String msg = resp.optString("error", "Failed to hang up local call");
                        if (st == null && (msg.toLowerCase(java.util.Locale.ROOT).contains("unconfirmed")
                                || msg.toLowerCase(java.util.Locale.ROOT).contains("ending_unknown"))) {
                            unconfirmed = true;
                        }
                        hangErr = new IOException(msg);
                    }
                } catch (Exception ex) {
                    unconfirmed = true;
                    hangErr = ex instanceof IOException ? (IOException) ex : new IOException(ex.getMessage(), ex);
                }

                LocalCallRecord endedRec = null;
                synchronized (stateLock) {
                    if (unconfirmed) {
                        endingUnknown = true;
                        uncertainCallId = unconfirmedId;
                        if (activeCall != null && activeCall.callId.equals(callIdToEnd)) {
                            activeCall = new ActiveCall(activeCall.callId, activeCall.peer,
                                activeCall.direction, "ENDING", activeCall.startedAtMs);
                        }
                    } else {
                        endingUnknown = false;
                        uncertainCallId = "";
                        if (activeCall != null && activeCall.callId.equals(callIdToEnd)) {
                            endedRec = recordCallHistoryLocked(activeCall.callId, activeCall.peer, activeCall.direction, "ended", activeCall.startedAtMs);
                            activeCall = null;
                        }
                    }
                    refreshBusySnapshotLocked();
                }
                if (endedRec != null) {
                    try {
                        historyStore.upsertCallChecked(endedRec);
                    } catch (IOException ignored) {
                    }
                }
                notifyListeners();
                if (hangErr != null) {
                    throw hangErr;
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
        return sendSmsForCard("", "", null, recipient, body, "");
    }

    public LocalSmsRecord sendSmsForCard(String expectedReaderKey, String expectedCardId,
                                         String recipient, String body) throws Exception {
        return sendSmsForCard(expectedReaderKey, expectedCardId, null, recipient, body, "");
    }

    public LocalSmsRecord sendSmsForCard(String expectedReaderKey, String expectedCardId,
                                         String expectedSessionToken,
                                         String recipient, String body,
                                         String acknowledgeUncertainId) throws Exception {
        String ack = acknowledgeUncertainId == null ? "" : acknowledgeUncertainId.trim();
        Set<String> ackSet = ack.isEmpty() ? Collections.emptySet() : Collections.singleton(ack);
        return sendSmsForCard(expectedReaderKey, expectedCardId, expectedSessionToken, recipient, body, ackSet);
    }

    /**
     * Operator reconciliation of an unresolved "uncertain" SMS intent after inspecting
     * recipient/carrier delivery state. Preserves the original history record as
     * "reconciled_uncertain" (never fabricating "delivered" or "failed") and releases
     * it from blocking future sends or unresolved-intent capacity.
     */
    public boolean reconcileUncertainSms(String messageId) throws IOException {
        String id = messageId == null ? "" : messageId.trim();
        if (id.isEmpty()) return false;
        boolean found = false;
        synchronized (stateLock) {
            for (int i = 0; i < smsMessages.size(); i++) {
                LocalSmsRecord cur = smsMessages.get(i);
                if (id.equals(cur.messageId) && "uncertain".equals(cur.state)) {
                    found = true;
                    break;
                }
            }
        }
        if (!found) return false;
        // Conditional durable transition: only update if the persisted record is STILL "uncertain",
        // never downgrading an authoritative "delivered" callback that committed concurrently!
        boolean updated = historyStore.updateSmsStateIfCurrentChecked(id, "uncertain", "reconciled_uncertain");
        if (!updated) return false;
        synchronized (stateLock) {
            for (int i = 0; i < smsMessages.size(); i++) {
                LocalSmsRecord cur = smsMessages.get(i);
                if (id.equals(cur.messageId) && "uncertain".equals(cur.state)) {
                    smsMessages.set(i, new LocalSmsRecord(cur.messageId, cur.kind, cur.peer, cur.body,
                        "reconciled_uncertain", cur.cardId, cur.observedAtMs));
                    break;
                }
            }
        }
        notifyListeners();
        return true;
    }

    public LocalSmsRecord sendSmsForCard(String expectedReaderKey, String expectedCardId,
                                         String expectedSessionToken,
                                         String recipient, String body,
                                         Set<String> acknowledgedUncertainIds) throws Exception {
        String target = normalizeDialTarget(recipient);
        if (body == null || body.trim().isEmpty() || body.length() > 4096) {
            throw new IllegalArgumentException("Message is empty or too large");
        }
        String wantReader = expectedReaderKey == null ? "" : expectedReaderKey.trim();
        String wantCard = expectedCardId == null ? "" : expectedCardId.trim();
        Set<String> ackSet = acknowledgedUncertainIds == null ? Collections.emptySet() : acknowledgedUncertainIds;

        final String activeReaderSnap;
        final long expectedOwGen;
        final long expectedInsGen;
        synchronized (stateLock) {
            activeReaderSnap = !sessionReaderKey.isEmpty() ? sessionReaderKey : readerKey;
            expectedOwGen = sessionOwnershipGen;
            expectedInsGen = sessionInsertionGen;
        }
        verifyLiveReaderSessionOrThrow(activeReaderSnap, expectedOwGen, expectedInsGen, "sending SMS");

        long handle;
        String cardId;
        String messageId = UUID.randomUUID().toString();
        long nowMs = System.currentTimeMillis();
        LocalSmsRecord initial;
        synchronized (stateLock) {
            if (lifecycleTransitionInFlight) {
                throw new IllegalStateException("Local VoWiFi session is restarting; wait before sending SMS");
            }
            if (staleCardSwapBlocked) {
                throw new IllegalStateException("SIM card changed; finish or reconcile session before sending SMS");
            }
            handle = runtimeHandle;
            cardId = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
            if (handle <= 0 || !imsRegistered) {
                throw new IllegalStateException("Local VoWiFi is not registered");
            }
            String curReader = !sessionReaderKey.isEmpty() ? sessionReaderKey : readerKey;
            if (!curReader.equals(activeReaderSnap) || sessionOwnershipGen != expectedOwGen || sessionInsertionGen != expectedInsGen) {
                throw new IllegalStateException("Local VoWiFi session changed; re-select line before sending SMS");
            }
            if (!wantReader.isEmpty() && !wantReader.equals(sessionReaderKey) && !wantReader.equals(readerKey)) {
                throw new IllegalStateException("Selected local reader changed; re-select line before sending SMS");
            }
            if (!wantCard.isEmpty() && !wantCard.equals(cardId)) {
                throw new IllegalStateException("Selected SIM card changed; re-select line before sending SMS");
            }
            if (expectedSessionToken != null) {
                String currentToken = curReader + "|" + cardId + "|" + sessionOwnershipGen
                    + "|" + sessionInsertionGen + "|" + sessionIncarnation;
                if (expectedSessionToken.trim().isEmpty() || sessionIncarnation.isEmpty()
                        || !expectedSessionToken.trim().equals(currentToken)) {
                    throw new IllegalStateException("Local SIM session token expired or mismatched; re-select line before sending SMS");
                }
            }
            // Require explicit confirmation covering the ENTIRE outstanding set of uncertain
            // message IDs to this recipient on this SIM (eliminating loops on consecutive uncertain sends).
            int unresolvedCount = 0;
            List<String> outstandingIds = new ArrayList<>();
            for (LocalSmsRecord existing : smsMessages) {
                if ("uncertain".equals(existing.state)) {
                    unresolvedCount++;
                    if (target.equals(existing.peer) && (cardId.isEmpty() || cardId.equals(existing.cardId))) {
                        outstandingIds.add(existing.messageId);
                    }
                }
            }
            if (!outstandingIds.isEmpty() && !ackSet.containsAll(outstandingIds)) {
                throw new UncertainSmsException(
                    outstandingIds, target,
                    "Prior SMS to " + target + " (" + String.join(", ", outstandingIds)
                        + ") may have been dispatched; confirm all outstanding IDs before resending"
                );
            }
            if (unresolvedCount >= LocalHistoryStore.MAX_UNRESOLVED_SMS) {
                throw new IOException("Too many unconfirmed local SMS intents (" + unresolvedCount
                    + "); reconcile pending messages before sending more");
            }
            smsInFlightCount++;
            initial = new LocalSmsRecord(messageId, "submitted", target, body, "uncertain", cardId, nowMs);
            smsMessages.add(0, initial);
            List<LocalSmsRecord> trimmed = LocalHistoryStore.trimSmsPreservingUncertain(smsMessages);
            smsMessages.clear();
            smsMessages.addAll(trimmed);
            refreshBusySnapshotLocked();
        }

        boolean dispatchedToNative = false;
        try {
            // Persist uncertain intent DURABLY inside try/finally BEFORE JNI dispatch so a storage
            // failure rolls back admission cleanly without wedging smsInFlightCount, and concurrent
            // callbacks cannot clobber this message_id entry.
            try {
                historyStore.upsertSmsChecked(initial);
            } catch (IOException | RuntimeException persistErr) {
                synchronized (stateLock) {
                    for (int i = 0; i < smsMessages.size(); i++) {
                        if (messageId.equals(smsMessages.get(i).messageId)) {
                            smsMessages.remove(i);
                            break;
                        }
                    }
                }
                notifyListeners();
                if (persistErr instanceof IOException) throw (IOException) persistErr;
                throw new IOException("Failed to journal SMS intent before dispatch: " + persistErr.getMessage(), persistErr);
            }
            notifyListeners();

            // Re-verify live arbiter after busySnapshot & durable journaling before invoking JNI.
            verifyLiveReaderSessionOrThrow(activeReaderSnap, expectedOwGen, expectedInsGen, "sending SMS");

            dispatchedToNative = true;
            JSONObject resp = parseJson(bridge.vowifiSendSms(handle, messageId, target, body), "Local VoWiFi SMS failed");
            if (resp.has("ok") && !resp.optBoolean("ok", true)) {
                JSONObject outcome = resp.optJSONObject("outcome");
                boolean provenNotDispatched = outcome != null
                    && !outcome.optBoolean("partial_failure", false)
                    && !outcome.optBoolean("possibly_dispatched", false)
                    && outcome.optInt("parts_submitted", 0) == 0;
                String errMsg = resp.optString("error", "Local VoWiFi SMS failed");
                String nextState = provenNotDispatched ? "failed" : "uncertain";
                if (!provenNotDispatched) {
                    int submitted = outcome == null ? 0 : outcome.optInt("parts_submitted", 0);
                    int total = outcome == null ? 0 : outcome.optInt("parts_total", 0);
                    errMsg = errMsg + " (uncertain/possibly dispatched " + submitted + "/" + total + ", id=" + messageId + ")";
                }
                synchronized (stateLock) {
                    for (int i = 0; i < smsMessages.size(); i++) {
                        LocalSmsRecord cur = smsMessages.get(i);
                        if (cur.messageId.equals(messageId)) {
                            smsMessages.set(i, new LocalSmsRecord(cur.messageId, cur.kind, cur.peer, cur.body,
                                nextState, cur.cardId, cur.observedAtMs));
                            break;
                        }
                    }
                }
                try {
                    historyStore.updateSmsStateChecked(messageId, nextState);
                } catch (IOException ignored) {
                }
                notifyListeners();
                throw new IOException(errMsg);
            }
        } catch (IOException ioErr) {
            throw ioErr;
        } catch (Exception sendErr) {
            // Pre-dispatch rejection removes the unsent entry; post-dispatch exception keeps uncertain.
            boolean preDispatchRejected = !dispatchedToNative;
            synchronized (stateLock) {
                for (int i = 0; i < smsMessages.size(); i++) {
                    LocalSmsRecord cur = smsMessages.get(i);
                    if (cur.messageId.equals(messageId)) {
                        if (preDispatchRejected) {
                            smsMessages.remove(i);
                        } else {
                            smsMessages.set(i, new LocalSmsRecord(cur.messageId, cur.kind, cur.peer, cur.body,
                                "uncertain", cur.cardId, cur.observedAtMs));
                        }
                        break;
                    }
                }
            }
            try {
                if (preDispatchRejected) {
                    historyStore.removeSmsChecked(messageId);
                } else {
                    historyStore.updateSmsStateChecked(messageId, "uncertain");
                }
            } catch (IOException ignored) {
            }
            notifyListeners();
            throw sendErr;
        } finally {
            synchronized (stateLock) {
                if (smsInFlightCount > 0) smsInFlightCount--;
                refreshBusySnapshotLocked();
            }
        }
        LocalSmsRecord record = initial;
        synchronized (stateLock) {
            for (int i = 0; i < smsMessages.size(); i++) {
                LocalSmsRecord cur = smsMessages.get(i);
                if (cur.messageId.equals(messageId)) {
                    // Transition uncertain -> submitted (SIP 202 accepted, distinct from RP-ACK delivered).
                    if ("uncertain".equals(cur.state)) {
                        cur = new LocalSmsRecord(cur.messageId, cur.kind, cur.peer, cur.body,
                            "submitted", cur.cardId, cur.observedAtMs);
                        smsMessages.set(i, cur);
                    }
                    record = cur;
                    break;
                }
            }
        }
        try {
            historyStore.updateSmsStateChecked(messageId, record.state);
        } catch (IOException ignored) {
        }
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

    private static final class UsbRecoveryOutcome {
        enum Kind { NOT_RECOVERED, RECOVERED, SIM_MISMATCH }

        final Kind kind;
        final String pinnedIccid;
        final String detail;

        private UsbRecoveryOutcome(Kind kind, String pinnedIccid, String detail) {
            this.kind = kind;
            this.pinnedIccid = pinnedIccid == null ? "" : pinnedIccid;
            this.detail = detail == null ? "" : detail;
        }

        static UsbRecoveryOutcome notRecovered(String pinnedIccid) {
            return new UsbRecoveryOutcome(Kind.NOT_RECOVERED, pinnedIccid, "");
        }

        static UsbRecoveryOutcome recovered(String pinnedIccid) {
            return new UsbRecoveryOutcome(Kind.RECOVERED, pinnedIccid, "");
        }

        static UsbRecoveryOutcome simMismatch(String pinnedIccid, String detail) {
            return new UsbRecoveryOutcome(Kind.SIM_MISMATCH, pinnedIccid, detail);
        }
    }

    private static int terminalFailureSipCode(int candidateSip, String failedLayer,
                                              boolean permanentFailure, long holdoffMs) {
        if (candidateSip < 300) {
            return 0;
        }
        if (permanentFailure || holdoffMs > 0L || "ims_sip".equalsIgnoreCase(failedLayer)
                || failedLayer == null || failedLayer.isEmpty()) {
            return candidateSip;
        }
        return 0;
    }

    private UsbRecoveryOutcome recoverLocalUsbAfterIoFailure(String key, long gen, String expectedIccid) {
        if (key == null || key.isEmpty()) return UsbRecoveryOutcome.notRecovered("");
        long staleHandle = 0L;
        boolean attemptReset = false;
        String pinnedIccid = expectedIccid == null ? "" : expectedIccid.trim();
        synchronized (stateLock) {
            if (shuttingDown || gen != opGeneration || !desiredRegistered || !key.equals(desiredReaderKey)
                    || hasBusyPaidOpLocked()) {
                return UsbRecoveryOutcome.notRecovered(pinnedIccid);
            }
            if (pinnedIccid.isEmpty()) {
                pinnedIccid = !desiredCardId.isEmpty() ? desiredCardId
                    : (!sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid);
            }
            if (!pinnedIccid.isEmpty() && desiredCardId.isEmpty()) {
                desiredCardId = pinnedIccid;
            }
            observedByReader.remove(key);
            if (runtimeHandle > 0L && key.equals(sessionReaderKey)) {
                staleHandle = runtimeHandle;
            }
            if (arbiter != null) {
                long now = scheduler.nowMs();
                Long prev = lastLocalUsbResetAtMs.get(key);
                if (prev == null || now - prev >= LOCAL_USB_RESET_COOLDOWN_MS) {
                    lastLocalUsbResetAtMs.put(key, now);
                    attemptReset = true;
                }
            }
        }
        if (staleHandle > 0L) {
            teardownRuntimeOnlyForUsbRecovery(staleHandle, gen);
        }
        if (!attemptReset) {
            return UsbRecoveryOutcome.notRecovered(pinnedIccid);
        }
        UsbReaderArbiter.ReaderSnapshot recovered;
        try {
            recovered = arbiter.recoverLocalTransport(key);
        } catch (Exception ignored) {
            return UsbRecoveryOutcome.notRecovered(pinnedIccid);
        }
        if (recovered == null || !recovered.attached
                || recovered.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
            return UsbRecoveryOutcome.notRecovered(pinnedIccid);
        }
        final long newOwGen = recovered.ownershipGeneration;
        final long newInsGen = recovered.insertionGeneration;
        synchronized (stateLock) {
            if (shuttingDown || gen != opGeneration || !desiredRegistered || !key.equals(desiredReaderKey)) {
                return UsbRecoveryOutcome.notRecovered(pinnedIccid);
            }
            desiredOwnershipGen = newOwGen;
            desiredInsertionGen = newInsGen;
            if (!pinnedIccid.isEmpty() && desiredCardId.isEmpty()) {
                desiredCardId = pinnedIccid;
            }
        }
        if (!pinnedIccid.isEmpty()) {
            SimIdentity postSim;
            try {
                postSim = readSimIdentitySideEffectFree(key, newOwGen, newInsGen);
            } catch (Exception ignored) {
                return UsbRecoveryOutcome.notRecovered(pinnedIccid);
            }
            if (postSim == null || postSim.iccid.isEmpty()) {
                return UsbRecoveryOutcome.notRecovered(pinnedIccid);
            }
            if (!pinnedIccid.equals(postSim.iccid)) {
                String mismatchDetail = "SIM card changed during USB recovery ("
                    + postSim.iccid + " != expected " + pinnedIccid + "); explicit start required";
                synchronized (stateLock) {
                    if (!shuttingDown && gen == opGeneration && key.equals(desiredReaderKey)) {
                        observedByReader.put(key, new ObservedSimEntry(postSim, newOwGen, newInsGen, scheduler.nowMs()));
                        simIdentity = postSim;
                        desiredRegistered = false;
                        staleCardSwapBlocked = true;
                        cancelRetryTimerLocked();
                        nextRetryAtMs = 0L;
                    }
                }
                return UsbRecoveryOutcome.simMismatch(pinnedIccid, mismatchDetail);
            }
            synchronized (stateLock) {
                if (!shuttingDown && gen == opGeneration && desiredRegistered && key.equals(desiredReaderKey)) {
                    observedByReader.put(key, new ObservedSimEntry(postSim, newOwGen, newInsGen, scheduler.nowMs()));
                    if (usbResetFastRetryUsed.add(key)) {
                        reconnectAttempt = 0;
                    }
                    return UsbRecoveryOutcome.recovered(pinnedIccid);
                }
            }
            return UsbRecoveryOutcome.notRecovered(pinnedIccid);
        }
        synchronized (stateLock) {
            if (!shuttingDown && gen == opGeneration && desiredRegistered && key.equals(desiredReaderKey)) {
                if (usbResetFastRetryUsed.add(key)) {
                    reconnectAttempt = 0;
                }
                return UsbRecoveryOutcome.recovered(pinnedIccid);
            }
        }
        return UsbRecoveryOutcome.notRecovered(pinnedIccid);
    }

    private void teardownRuntimeOnlyForUsbRecovery(long expectedHandle, long expectedGen) {
        if (expectedHandle <= 0L) return;
        long toDestroy = 0L;
        synchronized (runtimeOpLock) {
            synchronized (stateLock) {
                if (runtimeHandle != expectedHandle || opGeneration != expectedGen || hasBusyPaidOpLocked()) {
                    return;
                }
                toDestroy = runtimeHandle;
                runtimeHandle = 0L;
                sessionReaderKey = "";
                sessionOwnershipGen = 0L;
                sessionInsertionGen = 0L;
                sessionIncarnation = "";
                sessionIccid = "";
                refreshBusySnapshotLocked();
            }
            if (toDestroy > 0L) {
                try {
                    bridge.vowifiUnregister(toDestroy);
                } catch (RuntimeException ignored) {
                }
                try {
                    bridge.destroyRuntime(toDestroy);
                } catch (RuntimeException ignored) {
                }
            }
        }
    }

    private long ensureRuntime(String key, long expectedGen, long owGen, long insGen, String iccid) throws Exception {
        if (key == null || key.isEmpty()) {
            throw new IllegalArgumentException("USB reader key required");
        }
        synchronized (runtimeOpLock) {
            long existing;
            synchronized (stateLock) {
                if (shuttingDown || !desiredRegistered || opGeneration != expectedGen) {
                    throw new SupersededAttemptException("Registration attempt superseded before runtime setup");
                }
                boolean sameGen = (owGen == 0L || sessionOwnershipGen == 0L || sessionOwnershipGen == owGen)
                    && (insGen == 0L || sessionInsertionGen == 0L || sessionInsertionGen == insGen)
                    && (iccid == null || iccid.isEmpty() || sessionIccid.isEmpty() || sessionIccid.equals(iccid));
                if (runtimeHandle > 0 && key.equals(sessionReaderKey) && sameGen) {
                    if (owGen > 0L) sessionOwnershipGen = owGen;
                    if (insGen > 0L) sessionInsertionGen = insGen;
                    if (iccid != null && !iccid.isEmpty()) sessionIccid = iccid;
                    return runtimeHandle;
                }
                existing = runtimeHandle;
            }
            if (existing > 0) {
                // Replacing an older runtime for the caller's already-fenced expectedGen must NOT bump opGeneration.
                teardownExactHandle(existing, false, false, false, false, false);
            }
            synchronized (stateLock) {
                if (shuttingDown || !desiredRegistered || opGeneration != expectedGen) {
                    throw new SupersededAttemptException("Registration attempt superseded during old runtime teardown");
                }
            }
            final String boundReader = key;
            final long boundOwGen = owGen;
            final long boundInsGen = insGen;
            MddCoreBridge.ApduCallbacks apdu = cmd -> {
                boolean stageAdvanced = false;
                long curAttempt;
                synchronized (stateLock) {
                    curAttempt = registerInFlightAttemptId;
                    if (boundReader.equals(sessionReaderKey) && regState == RegistrationState.REGISTERING
                            && ("sim_check".equals(registrationStage) || "epdg_connecting".equals(registrationStage))) {
                        registrationStage = "aka_auth";
                        stageAdvanced = true;
                    }
                }
                if (stageAdvanced) {
                    notifyListeners();
                }
                if (arbiter == null) throw new IOException("USB arbiter unavailable");
                try {
                    return arbiter.transmitLocalApduFenced(
                        boundReader, boundOwGen, boundInsGen, "local-vowifi", UsbReaderArbiter.ApduClass.VOWIFI_AUTH, cmd);
                } catch (Exception ex) {
                    if (UsbReaderArbiter.isRecoverableUsbIoFailure(ex)) {
                        synchronized (stateLock) {
                            if (curAttempt > 0L && curAttempt == registerInFlightAttemptId) {
                                lastUsbApduFailureAttemptId = curAttempt;
                            }
                        }
                    }
                    throw ex;
                }
            };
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
            boolean superseded = false;
            synchronized (stateLock) {
                if (shuttingDown || !desiredRegistered || opGeneration != expectedGen) {
                    superseded = true;
                } else {
                    readerKey = key;
                    sessionReaderKey = key;
                    sessionOwnershipGen = owGen;
                    sessionInsertionGen = insGen;
                    sessionIncarnation = PROCESS_INCARNATION + "-" + UUID.randomUUID().toString().substring(0, 8);
                    sessionIccid = iccid == null ? "" : iccid;
                    runtimeHandle = handle;
                    refreshBusySnapshotLocked();
                }
            }
            if (superseded) {
                try {
                    bridge.destroyRuntime(handle);
                } catch (RuntimeException ignored) {
                }
                throw new SupersededAttemptException("Registration attempt superseded during runtime initialization");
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
            long evAttemptId = ev.optLong("attempt_id", 0L);
            boolean readerEligible = isReaderLocallyEligible(volatileDesiredReaderKey);
            boolean audioToClose = false;
            boolean scheduleCapabilityRefresh = false;
            long rejectHandle = 0;
            String rejectCallId = null;
            List<LocalCallRecord> callsToUpsert = null;
            LocalSmsRecord smsToUpsert = null;
            String smsDeliveryMsgId = null;
            String smsDeliveryNextState = null;
            synchronized (stateLock) {
                if (evAttemptId > 0L && activeAttemptId > 0L && evAttemptId != activeAttemptId) {
                    return; // Stale event from superseded registration attempt
                }
                switch (kind) {
                    case "registration_state": {
                        String st = ev.optString("state");
                        String code = ev.optString("code", st);
                        statusCode = code;
                        String ip = ev.optString("local_ip", "");
                        if (!ip.isEmpty()) localIp = ip;
                        String fam = ev.optString("pdn_family", "");
                        if (!fam.isEmpty()) pdnFamily = fam;
                        int evSip = ev.optInt("sip_code", 0);
                        if ("registered".equalsIgnoreCase(st) || "ready".equalsIgnoreCase(st)) {
                            if (evSip > 0) sipStatusCode = evSip;
                            if (registerInFlightAttemptId > 0L && (evAttemptId == 0L || evAttemptId == registerInFlightAttemptId)) {
                                // Authoritative synchronous VoWiFiRegister response reduces terminal outcome once.
                                registrationStage = "ready";
                                tunnelReady = true;
                                break;
                            }
                            regState = RegistrationState.REGISTERED;
                            registrationStage = "ready";
                            stageDetail = "";
                            imsRegistered = true;
                            tunnelReady = true;
                            if (ev.has("voice_available")) {
                                voiceAvailable = ev.optBoolean("voice_available");
                            }
                            if (ev.has("messaging_available")) {
                                messagingAvailable = ev.optBoolean("messaging_available");
                            }
                            if ((!ev.has("voice_available") || !ev.has("messaging_available")) && runtimeHandle > 0L) {
                                scheduleCapabilityRefresh = true;
                            }
                            failedLayer = "";
                            failureDetail = "";
                            permanentFailure = false;
                            if (!sessionReaderKey.isEmpty()) usbResetFastRetryUsed.remove(sessionReaderKey);
                            if (!readerKey.isEmpty()) usbResetFastRetryUsed.remove(readerKey);
                            if (registeredSinceMs <= 0L) {
                                registeredSinceMs = scheduler.nowMs();
                            }
                            nextRetryAtMs = 0L;
                            cancelRetryTimerLocked();
                            armHealthPollLocked();
                        } else if ("failed".equalsIgnoreCase(st) || "error".equalsIgnoreCase(st)) {
                            if (registerInFlightAttemptId > 0L && (evAttemptId == 0L || evAttemptId == registerInFlightAttemptId)) {
                                // Defer terminal reduction to attemptRegister()'s synchronous response,
                                // while capturing any carrier Retry-After / permanent rejection policy
                                // bound to this exact attemptId so a lost/statusless reply never drops it
                                // and a superseded attempt can never consume it!
                                pendingInFlightAttemptId = registerInFlightAttemptId;
                                long evHold = Math.max(0L, ev.optLong("retry_after_ms", 0L));
                                if (evHold > pendingInFlightHoldoffMs) pendingInFlightHoldoffMs = evHold;
                                if (ev.optBoolean("permanent", false)) {
                                    pendingInFlightPermanent = true;
                                    pendingInFlightPermCode = code;
                                    pendingInFlightPermDetail = ev.optString("detail", code);
                                    if (evSip > 0) pendingInFlightSipCode = evSip;
                                }
                                break;
                            }
                            cancelHealthTimerLocked();
                            if (registeredSinceMs > 0L && scheduler.nowMs() - registeredSinceMs >= STABLE_WINDOW_MS) {
                                reconnectAttempt = 0;
                            }
                            registeredSinceMs = 0L;
                            regState = RegistrationState.FAILED;
                            registrationStage = "stopped";
                            stageDetail = "";
                            String evLayer = ev.optString("failed_layer", failedLayer);
                            if (!evLayer.isEmpty()) failedLayer = evLayer;
                            boolean isPerm = ev.optBoolean("permanent", false);
                            long holdoffMs = Math.max(0L, ev.optLong("retry_after_ms", 0L));
                            sipStatusCode = terminalFailureSipCode(evSip, failedLayer, isPerm, holdoffMs);
                            imsRegistered = false;
                            tunnelReady = false;
                            voiceAvailable = false;
                            messagingAvailable = false;
                            failureDetail = ev.optString("detail", statusCode);
                            String curCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                            String curKey = !sessionReaderKey.isEmpty() ? sessionReaderKey : desiredReaderKey;
                            boolean nonRetryable = isPerm || isNonRetryableCode(statusCode, simIdentity);
                            commitCarrierOutcomeLocked(curCard, curKey, holdoffMs, isPerm, statusCode, failureDetail, sipStatusCode,
                                nonRetryable, 0L);
                            if (!nonRetryable && desiredRegistered) {
                                long effHoldoff = Math.max(holdoffMs, remainingCarrierHoldoffLocked(curCard, curKey));
                                scheduleReconnectLocked(effHoldoff, readerEligible);
                            }
                        } else if ("stopped".equalsIgnoreCase(st)) {
                            if (registerInFlightAttemptId > 0L && (evAttemptId == 0L || evAttemptId == registerInFlightAttemptId)) {
                                break;
                            }
                            cancelHealthTimerLocked();
                            if (registeredSinceMs > 0L && scheduler.nowMs() - registeredSinceMs >= STABLE_WINDOW_MS) {
                                reconnectAttempt = 0;
                            }
                            registeredSinceMs = 0L;
                            imsRegistered = false;
                            tunnelReady = false;
                            voiceAvailable = false;
                            messagingAvailable = false;
                            if (!desiredRegistered) {
                                regState = RegistrationState.STOPPED;
                                registrationStage = "stopped";
                            } else {
                                regState = RegistrationState.FAILED;
                                registrationStage = "stopped";
                                stageDetail = "";
                                statusCode = "runtime_stopped";
                                failedLayer = "tunnel";
                                if (failureDetail.isEmpty()) {
                                    failureDetail = "VoWiFi runtime stopped unexpectedly; reconnecting";
                                }
                                sipStatusCode = 0;
                                if (!permanentFailure && nextRetryAtMs == 0L) {
                                    String curCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                                    String curKey = !sessionReaderKey.isEmpty() ? sessionReaderKey : desiredReaderKey;
                                    long effHoldoff = remainingCarrierHoldoffLocked(curCard, curKey);
                                    scheduleReconnectLocked(effHoldoff, readerEligible);
                                }
                            }
                        } else {
                            regState = RegistrationState.REGISTERING;
                            stageDetail = ev.optString("detail", stageDetail);
                            if ("opening_swu".equals(code)) {
                                if ("stopped".equals(registrationStage) || "sim_check".equals(registrationStage)) {
                                    registrationStage = "epdg_connecting";
                                }
                            } else if ("tunnel_up".equals(code)) {
                                registrationStage = "tunnel_up";
                                tunnelReady = true;
                            } else if ("ims_registering".equals(code)) {
                                registrationStage = "ims_registering";
                                tunnelReady = true;
                            }
                        }
                        break;
                    }
                    case "incoming_call": {
                        String cid = ev.optString("call_id");
                        String caller = ev.optString("caller");
                        if (!cid.isEmpty()) {
                            if (activeCall != null || callOperationInFlight || endingUnknown || isExternalCallBusy()) {
                                rejectHandle = runtimeHandle;
                                rejectCallId = cid;
                            } else {
                                pendingIncoming = new IncomingCall(cid, caller, System.currentTimeMillis());
                                refreshBusySnapshotLocked();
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
                        refreshBusySnapshotLocked();
                        break;
                    }
                    case "call_ending_unknown": {
                        String cid = ev.optString("call_id");
                        endingUnknown = true;
                        if (!cid.isEmpty()) uncertainCallId = cid;
                        if (activeCall != null && (cid.isEmpty() || cid.equals(activeCall.callId))) {
                            activeCall = new ActiveCall(activeCall.callId, activeCall.peer,
                                activeCall.direction, "ENDING", activeCall.startedAtMs);
                        }
                        refreshBusySnapshotLocked();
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
                        if (cid.isEmpty() || cid.equals(uncertainCallId)) {
                            endingUnknown = false;
                            uncertainCallId = "";
                        }
                        if (pendingIncoming != null && (cid.isEmpty() || cid.equals(pendingIncoming.callId))) {
                            LocalCallRecord rec = recordCallHistoryLocked(pendingIncoming.callId, pendingIncoming.caller, "in",
                                "rejected".equals(code) ? "rejected" : "missed", pendingIncoming.observedAtMs);
                            if (callsToUpsert == null) callsToUpsert = new ArrayList<>(2);
                            callsToUpsert.add(rec);
                            pendingIncoming = null;
                        }
                        if (activeCall != null && (cid.isEmpty() || cid.equals(activeCall.callId))) {
                            LocalCallRecord rec = recordCallHistoryLocked(activeCall.callId, activeCall.peer, activeCall.direction,
                                "failed".equals(code) ? "failed" : "ended", activeCall.startedAtMs);
                            if (callsToUpsert == null) callsToUpsert = new ArrayList<>(2);
                            callsToUpsert.add(rec);
                            activeCall = null;
                            audioToClose = true;
                        }
                        refreshBusySnapshotLocked();
                        if (desiredRegistered && regState == RegistrationState.FAILED && nextRetryAtMs == 0L
                                && !hasBusyPaidOpLocked() && !permanentFailure) {
                            String curCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                            String curKey = !sessionReaderKey.isEmpty() ? sessionReaderKey : desiredReaderKey;
                            long effHoldoff = remainingCarrierHoldoffLocked(curCard, curKey);
                            scheduleReconnectLocked(effHoldoff, readerEligible);
                        }
                        break;
                    }
                    case "sms_received": {
                        String msgId = ev.optString("message_id", UUID.randomUUID().toString());
                        String sender = ev.optString("sender");
                        String body = ev.optString("body");
                        String smsCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                        LocalSmsRecord rec = new LocalSmsRecord(
                            msgId, "received", sender, body, "received", smsCard, System.currentTimeMillis()
                        );
                        smsMessages.add(0, rec);
                        List<LocalSmsRecord> trimmedIn = LocalHistoryStore.trimSmsPreservingUncertain(smsMessages);
                        smsMessages.clear();
                        smsMessages.addAll(trimmedIn);
                        smsToUpsert = rec;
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
                                    smsDeliveryMsgId = r.messageId;
                                    smsDeliveryNextState = nextState;
                                }
                                break;
                            }
                        }
                        break;
                    }
                    case "error": {
                        if (registerInFlightAttemptId > 0L && (evAttemptId == 0L || evAttemptId == registerInFlightAttemptId)) {
                            break;
                        }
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
                        registrationStage = "stopped";
                        stageDetail = "";
                        sipStatusCode = 0;
                        imsRegistered = false;
                        tunnelReady = false;
                        voiceAvailable = false;
                        messagingAvailable = false;
                        if (desiredRegistered && !permanentFailure) {
                            String curCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                            String curKey = !sessionReaderKey.isEmpty() ? sessionReaderKey : desiredReaderKey;
                            long effHoldoff = remainingCarrierHoldoffLocked(curCard, curKey);
                            scheduleReconnectLocked(effHoldoff, readerEligible);
                        }
                        break;
                    }
                    default:
                        break;
                }
            }
            if (callsToUpsert != null) {
                for (LocalCallRecord rec : callsToUpsert) {
                    try {
                        historyStore.upsertCallChecked(rec);
                    } catch (IOException ignored) {
                    }
                }
            }
            if (smsToUpsert != null) {
                try {
                    historyStore.upsertSmsChecked(smsToUpsert);
                } catch (IOException ignored) {
                }
            }
            if (smsDeliveryMsgId != null && smsDeliveryNextState != null) {
                try {
                    historyStore.updateSmsStateChecked(smsDeliveryMsgId, smsDeliveryNextState);
                } catch (IOException ignored) {
                }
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
            if (scheduleCapabilityRefresh) {
                scheduler.schedule(0L, this::refreshStatus);
            }
            notifyListeners();
        } catch (JSONException ignored) {
        }
    }

    private boolean applyStatusJsonFor(JSONObject st, long expectedHandle, long expectedGen) {
        return applyStatusJsonFor(st, expectedHandle, expectedGen, 0L, "");
    }

    private boolean applyStatusJsonFor(JSONObject st, long expectedHandle, long expectedGen,
                                       long expectedAttemptId, String finalizeCardKey) {
        if (st == null) return false;
        boolean readerEligible = isReaderLocallyEligible(volatileDesiredReaderKey);
        synchronized (stateLock) {
            if (expectedAttemptId > 0L && registerInFlightAttemptId == expectedAttemptId) {
                registerInFlightAttemptId = 0L;
            }
            if (shuttingDown) return false;
            if (expectedHandle > 0L && (runtimeHandle != expectedHandle || opGeneration != expectedGen)) {
                return false; // Stale status poll or reply after teardown/replacement
            }
            if (expectedAttemptId > 0L && activeAttemptId != expectedAttemptId) {
                return false; // Superseded registration attempt: never touch state or newer WAL guard!
            }
            statusCode = st.optString("code", st.optString("state", statusCode));
            failedLayer = st.optString("failed_layer");
            failureDetail = st.optString("failure_detail");
            tunnelReady = st.optBoolean("tunnel_ready");
            imsRegistered = st.optBoolean("ims_registered");
            voiceAvailable = st.optBoolean("voice_available");
            messagingAvailable = st.optBoolean("messaging_available");
            localIp = st.optString("local_ip");
            String fam = st.optString("pdn_family", "");
            if (!fam.isEmpty()) pdnFamily = fam;
            epdgAddress = st.optString("epdg_address");
            boolean stEndingUnknown = st.optBoolean("ending_unknown", false);
            String stUncertainId = st.optString("uncertain_call_id", st.optString("ending_call_id", ""));
            if (stEndingUnknown) {
                endingUnknown = true;
                if (!stUncertainId.isEmpty()) uncertainCallId = stUncertainId;
            } else if (endingUnknown && st.has("ending_unknown")) {
                endingUnknown = false;
                uncertainCallId = "";
            }
            String stateStr = st.optString("state");
            JSONObject health = st.optJSONObject("health");
            int rawHealthSip = health != null ? health.optInt("ims_status_code", 0) : 0;
            boolean isPerm = st.optBoolean("permanent_failure", false);
            boolean dpdDead = health != null && health.optBoolean("dpd_dead", false);
            boolean imsRecovering = health != null && health.optBoolean("ims_recovering", false);
            boolean pcscfRebindNeeded = "peer_pcscf_changed".equals(statusCode);
            boolean degradedRunning = "running".equalsIgnoreCase(stateStr)
                && (!tunnelReady || dpdDead || pcscfRebindNeeded || (!imsRegistered && !imsRecovering));

            boolean finalizedByPolicySave = false;
            if (imsRegistered && tunnelReady && !dpdDead && !pcscfRebindNeeded
                    && !"failed".equalsIgnoreCase(stateStr)) {
                if (rawHealthSip > 0) {
                    sipStatusCode = rawHealthSip;
                }
                regState = RegistrationState.REGISTERED;
                registrationStage = "ready";
                stageDetail = "";
                permanentFailure = false;
                if (!sessionReaderKey.isEmpty()) usbResetFastRetryUsed.remove(sessionReaderKey);
                if (!readerKey.isEmpty()) usbResetFastRetryUsed.remove(readerKey);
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
                registrationStage = "stopped";
                stageDetail = "";
                long holdoffMs = parseRetryAfterHoldoffMs(st);
                int rawSip = st.optInt("sip_code", rawHealthSip);
                sipStatusCode = terminalFailureSipCode(rawSip, failedLayer, isPerm, holdoffMs);
                imsRegistered = false;
                voiceAvailable = false;
                messagingAvailable = false;
                permanentFailure = isPerm;
                if (failureDetail.isEmpty()) {
                    if (dpdDead) failureDetail = "SWu tunnel DPD liveness lost";
                    else if (pcscfRebindNeeded) failureDetail = "Carrier P-CSCF changed; re-establishing tunnel";
                    else if (!tunnelReady) failureDetail = "SWu tunnel disconnected";
                    else failureDetail = "IMS registration lost (" + statusCode + ")";
                }
                String curCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                String curKey = !sessionReaderKey.isEmpty() ? sessionReaderKey : desiredReaderKey;
                boolean nonRetryable = isPerm || isNonRetryableCode(statusCode, simIdentity);
                commitCarrierOutcomeLocked(curCard, curKey, holdoffMs, isPerm, statusCode, failureDetail, sipStatusCode,
                    nonRetryable, expectedAttemptId);
                finalizedByPolicySave = holdoffMs > 0L || isPerm || expectedAttemptId > 0L;
                if (!nonRetryable && desiredRegistered && nextRetryAtMs == 0L) {
                    long effHoldoff = Math.max(holdoffMs, remainingCarrierHoldoffLocked(curCard, curKey));
                    scheduleReconnectLocked(effHoldoff, readerEligible);
                }
            } else if ("stopped".equalsIgnoreCase(stateStr)) {
                cancelHealthTimerLocked();
                if (registeredSinceMs > 0L && scheduler.nowMs() - registeredSinceMs >= STABLE_WINDOW_MS) {
                    reconnectAttempt = 0;
                }
                registeredSinceMs = 0L;
                imsRegistered = false;
                tunnelReady = false;
                voiceAvailable = false;
                messagingAvailable = false;
                if (!desiredRegistered) {
                    regState = RegistrationState.STOPPED;
                    registrationStage = "stopped";
                } else {
                    regState = RegistrationState.FAILED;
                    registrationStage = "stopped";
                    stageDetail = "";
                    statusCode = "runtime_stopped";
                    failedLayer = "tunnel";
                    if (failureDetail.isEmpty()) {
                        failureDetail = "VoWiFi runtime stopped unexpectedly; reconnecting";
                    }
                    sipStatusCode = 0;
                    if (!permanentFailure && nextRetryAtMs == 0L) {
                        String curCard = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
                        String curKey = !sessionReaderKey.isEmpty() ? sessionReaderKey : desiredReaderKey;
                        long effHoldoff = remainingCarrierHoldoffLocked(curCard, curKey);
                        scheduleReconnectLocked(effHoldoff, readerEligible);
                    }
                }
            } else {
                regState = RegistrationState.REGISTERING;
                if (tunnelReady && !"ims_registering".equals(registrationStage)) {
                    registrationStage = "tunnel_up";
                }
            }
            if (!finalizedByPolicySave && expectedAttemptId > 0L && finalizeCardKey != null && !finalizeCardKey.isEmpty()) {
                finalizeAttemptWalLocked(finalizeCardKey, expectedAttemptId);
            }
            String pendingId = st.optString("pending_incoming_call_id");
            if (!pendingId.isEmpty() && activeCall == null && !callOperationInFlight && !endingUnknown && !isExternalCallBusy()
                    && (pendingIncoming == null || !pendingId.equals(pendingIncoming.callId))) {
                pendingIncoming = new IncomingCall(pendingId, st.optString("pending_caller"), System.currentTimeMillis());
            }
            refreshBusySnapshotLocked();
        }
        notifyListeners();
        return true;
    }

    private LocalCallRecord recordCallHistoryLocked(String callId, String peer, String direction, String status, long startedAtMs) {
        String cardId = !sessionIccid.isEmpty() ? sessionIccid : simIdentity.iccid;
        LocalCallRecord rec = new LocalCallRecord(callId, peer, direction, status, cardId, startedAtMs);
        callHistory.add(0, rec);
        if (callHistory.size() > LocalHistoryStore.MAX_CALLS) callHistory.remove(callHistory.size() - 1);
        return rec;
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
