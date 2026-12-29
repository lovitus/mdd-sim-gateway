package com.lovitus.mddagent.local;

import android.content.ActivityNotFoundException;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.IBinder;
import android.os.RemoteException;
import android.provider.Settings;

import com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback;
import com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArraySet;

/**
 * {@code :app}-side client controller for the optional MDD-signed {@code :phonelink-companion} APK.
 *
 * <p>Key invariants:
 * <ul>
 *   <li>Verifies Companion package ({@code com.lovitus.mddagent.phonelink} / {@code .qa}) AND
 *       exact APK signing certificate ({@link PackageManager#SIGNATURE_MATCH}) BEFORE
 *       {@code bindService}.</li>
 *   <li>Tracks explicit activation state machine ({@code NOT_INSTALLED -> INSTALLED_NOT_ACTIVATED
 *       -> ACTIVATED -> TELEPHONY_PROBED -> SMS_READY / VOICE_READY -> BINDER_DEAD /
 *       REBOOT_REQUIRED}).</li>
 *   <li>Registers {@link IBinder#linkToDeath} on the Companion service Binder: on death,
 *       immediately transitions to {@code BINDER_DEAD}, releases any {@code PHONELINK_CELLULAR_AUDIO}
 *       HAL lease, and triggers {@link Listener#onCompanionChanged()} so {@code AgentService}
 *       withdraws ONLY {@code phonelink_internal_sim} hosted lines (keeping Gateway client,
 *       USB CCID VoWiFi, and USB eSIM 100% healthy!).</li>
 *   <li>Coordinates {@link DeviceVoiceCallArbiter} for Milestone 5B opt-in single-SIM voice
 *       ({@code single_sim_dedicated_voice_enabled}, default {@code false}) and bridges 16 kHz
 *       (640 B) &lt;-&gt; 8 kHz (320 B) PCM via {@link PolyphaseResampler16k8k} + bounded 5-frame
 *       drop-oldest queue.</li>
 * </ul>
 */
public final class PhoneLinkCompanionController {
    public static final String COMPANION_PKG_RELEASE = "com.lovitus.mddagent.phonelink";
    public static final String COMPANION_PKG_DEBUG = "com.lovitus.mddagent.phonelink.qa";
    public static final String ACTION_BIND_COMPANION = "com.lovitus.mddagent.phonelink.ACTION_BIND_COMPANION";

    public enum State {
        NOT_INSTALLED,
        INSTALLED_NOT_ACTIVATED,
        ACTIVATED,
        TELEPHONY_PROBED,
        SMS_READY,
        VOICE_READY,
        BINDER_DEAD,
        REBOOT_REQUIRED
    }

    public static final class HostedSimLine {
        public final int subId;
        public final int slotIndex;
        public final long subGeneration;
        public final String cardId;
        public final String lineId;
        public final String runtimeId;
        public final String runtimeGeneration;
        public final String msisdn;
        public final String displayName;
        public final boolean smsReady;
        public final boolean voiceReady;
        public final boolean downlinkReady;
        public final boolean uplinkReady;
        public final String presenceState;
        public final String blockingReason;
        public final boolean slotEsimBusy;

        public HostedSimLine(int subId, int slotIndex, long subGeneration, String cardId,
                             String runtimeId, String runtimeGeneration, String msisdn,
                             String displayName, boolean smsReady, boolean voiceReady,
                             boolean downlinkReady, boolean uplinkReady,
                             String presenceState, String blockingReason) {
            this(subId, slotIndex, subGeneration, cardId, runtimeId, runtimeGeneration,
                msisdn, displayName, smsReady, voiceReady, downlinkReady, uplinkReady,
                presenceState, blockingReason, false);
        }

        public HostedSimLine(int subId, int slotIndex, long subGeneration, String cardId,
                             String runtimeId, String runtimeGeneration, String msisdn,
                             String displayName, boolean smsReady, boolean voiceReady,
                             boolean downlinkReady, boolean uplinkReady,
                             String presenceState, String blockingReason, boolean slotEsimBusy) {
            this.subId = subId;
            this.slotIndex = slotIndex;
            this.subGeneration = subGeneration;
            this.cardId = cardId;
            this.lineId = "hosted-" + cardId;
            this.runtimeId = runtimeId;
            this.runtimeGeneration = runtimeGeneration;
            this.msisdn = msisdn == null ? "" : msisdn;
            this.displayName = displayName == null ? "" : displayName;
            this.smsReady = smsReady;
            this.voiceReady = voiceReady;
            this.downlinkReady = downlinkReady;
            this.uplinkReady = uplinkReady;
            this.presenceState = presenceState == null || presenceState.isEmpty() ? "ready" : presenceState;
            this.blockingReason = blockingReason == null ? "" : blockingReason;
            this.slotEsimBusy = slotEsimBusy;
        }

        public String structuralSignature() {
            return cardId + "|" + runtimeId + "|" + runtimeGeneration + "|" + subGeneration
                + "|" + presenceState + "|" + smsReady + "|" + voiceReady + "|" + slotEsimBusy
                + "|" + blockingReason + "|" + msisdn;
        }
    }

    /** Physical SIM slot descriptor returned by Companion {@code executeEsimJson("list_slots")}. */
    public static final class EsimSlotDescriptor {
        public final int slotIndex;
        public final int subId;
        public final boolean cardPresent;
        public final boolean isEuiccHint;
        public final String eidHint;
        public final String displayName;

        public EsimSlotDescriptor(int slotIndex, int subId, boolean cardPresent,
                                  boolean isEuiccHint, String eidHint, String displayName) {
            this.slotIndex = slotIndex;
            this.subId = subId;
            this.cardPresent = cardPresent;
            this.isEuiccHint = isEuiccHint;
            this.eidHint = eidHint == null ? "" : eidHint;
            this.displayName = displayName == null ? "" : displayName;
        }
    }

    /** Per-strategy uplink probe telemetry reported by Companion (R4). */
    public static final class VoiceStrategyProbe {
        public final String strategy;
        public final String status;
        public final String detail;

        public VoiceStrategyProbe(String strategy, String status, String detail) {
            this.strategy = strategy == null ? "" : strategy.trim();
            this.status = status == null ? "" : status.trim();
            this.detail = detail == null ? "" : detail.trim();
        }
    }

    public interface PackageVerifier {
        String findVerifiedCompanionPackage(Context context);
    }

    public interface RootSmsDispatcher {
        JSONObject dispatch(HostedSimLine line, String operationId, String recipient, List<String> parts);
    }

    public interface RootSmsOpJournal {
        String lookup(String operationId);
        void recordSync(String operationId, String fingerprint);
        void removeSync(String operationId);
    }

    public interface CallAudioCompatHook {
        /** Returns true when optional host compat audio setup succeeded (or not needed). */
        boolean onCallAudioStarting();
        void onCallAudioStopped();
    }

    public interface Listener {
        void onCompanionChanged();
        void onInboundSmsEnqueued(PhoneLinkSmsDeduplicator.DedupeResult result);
        void onVoiceEvent(JSONObject event);
        void onDownlinkPcm8k(String callId, byte[] pcm320);
        default void onSmsDeliveryReceipt(String operationId, String messageId, String cardId,
                                          int subId, String phase, int partIndex, int partsTotal,
                                          String deliveryState, String errorCode, long observedAtMs) {}
        default void onOemSmsTimeoutObserved() {}
        default void onVoiceUplinkFailedObserved() {}
    }

    private static final int MAX_TRACKED_SMS_OPS = 256;

    private static final class SmsOpMeta {
        final String cardId;
        final String messageId;

        SmsOpMeta(String cardId, String messageId) {
            this.cardId = cardId == null ? "" : cardId;
            this.messageId = messageId == null ? "" : messageId;
        }
    }

    private final Context appContext;
    private final DeviceVoiceCallArbiter audioHalArbiter;
    private final LocalInboundSmsOutboxStore inboundOutbox;
    private final PolyphaseResampler16k8k resampler = new PolyphaseResampler16k8k();
    private final PolyphaseResampler16k8k.BoundedPcmQueue downlinkQueue8k = new PolyphaseResampler16k8k.BoundedPcmQueue();
    private final Set<Integer> reservedSlotIndices = new CopyOnWriteArraySet<>();
    private final Map<String, SmsOpMeta> smsOpsByOperationId =
        new LinkedHashMap<String, SmsOpMeta>(64, 0.75f, false) {
            @Override
            protected boolean removeEldestEntry(Map.Entry<String, SmsOpMeta> eldest) {
                return size() > MAX_TRACKED_SMS_OPS;
            }
        };

    private static final class CachedRootSmsOp {
        final String fingerprint;
        final JSONObject response;

        CachedRootSmsOp(String fingerprint, JSONObject response) {
            this.fingerprint = fingerprint;
            this.response = response;
        }
    }

    private final Map<String, CachedRootSmsOp> rootSmsOpCache =
        new LinkedHashMap<String, CachedRootSmsOp>(64, 0.75f, false) {
            @Override
            protected boolean removeEldestEntry(Map.Entry<String, CachedRootSmsOp> eldest) {
                return size() > MAX_TRACKED_SMS_OPS;
            }
        };
    private final Map<String, String> rootSmsInFlight = new LinkedHashMap<>();
    private volatile RootSmsDispatcher rootSmsDispatcher;
    private volatile RootSmsOpJournal rootSmsOpJournal;
    private volatile CallAudioCompatHook callAudioCompatHook;
    private volatile String voiceCompatMode = CompatibilityPreferences.VOICE_STRATEGY_AUTO;
    private volatile boolean hasObservedOemSmsBaseline = false;
    private volatile boolean lastSawOemSmsTimeout = false;

    private volatile PackageVerifier packageVerifier = PhoneLinkCompanionController::defaultFindVerifiedCompanion;
    private volatile Listener listener;
    private volatile State state = State.NOT_INSTALLED;
    private volatile String companionPackage = "";
    private volatile String blockingReason = "";
    private volatile String oemVendor = "generic";
    private volatile boolean oemSmsSetupNeeded = false;
    private volatile String oemSmsMissingSummary = "";
    private volatile boolean smsReady;
    private volatile boolean voiceReady;
    private volatile boolean downlinkReady;
    private volatile boolean uplinkReady;
    private volatile String voiceStrategy = "";
    private volatile List<VoiceStrategyProbe> voiceStrategyProbes = Collections.emptyList();
    private volatile boolean singleSimDedicatedVoiceEnabled = false;
    private volatile List<HostedSimLine> activeLines = Collections.emptyList();
    private volatile IMddPhoneLinkCompanion service;
    private volatile IBinder serviceBinder;
    private volatile boolean bound;
    public static final long UNPROMOTED_VOICE_HAL_CEILING_MS = 46_000L;
    private volatile java.util.function.LongSupplier clockMs = System::currentTimeMillis;
    private final Object voiceHalLock = new Object();
    private volatile String activeVoiceHalToken = "";
    private boolean activeVoiceHalPromoted = false;
    private long activeVoiceHalAcquiredAtMs = 0L;

    private final IBinder.DeathRecipient companionDeath = () -> {
        handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
    };

    private volatile IMddPhoneLinkCallback.Stub callback;

    private synchronized IMddPhoneLinkCallback.Stub ensureCallback() {
        if (callback == null && appContext != null) {
            callback = new IMddPhoneLinkCallback.Stub() {
                @Override
                public void onStatusChanged(String statusJson) {
                    applyStatusJson(statusJson);
                }

                @Override
                public void onInboundSms(String smsEventJson) {
                    handleInboundSmsJson(smsEventJson);
                }

                @Override
                public void onSmsDeliveryUpdate(String receiptJson) {
                    handleSmsDeliveryUpdateJson(receiptJson);
                }

                @Override
                public void onVoiceEvent(String voiceEventJson) {
                    handleVoiceEventJson(voiceEventJson);
                }

                @Override
                public void onDownlinkPcm16k(String callId, byte[] pcm640) {
                    handleDownlinkPcm16k(callId, pcm640);
                }
            };
        }
        return callback;
    }

    public void handleInboundSmsJson(String smsEventJson) {
        try {
            JSONObject ev = new JSONObject(smsEventJson);
            PhoneLinkSmsDeduplicator.DedupeResult res =
                PhoneLinkSmsDeduplicator.ingestInboundEvent(ev, inboundOutbox);
            Listener l = listener;
            if (l != null && !res.quarantined && res.newlyEnqueued) {
                l.onInboundSmsEnqueued(res);
            }
        } catch (Exception ignored) {}
    }

    public void handleSmsDeliveryUpdateJson(String receiptJson) {
        if (receiptJson == null || receiptJson.isEmpty()) return;
        try {
            JSONObject ev = new JSONObject(receiptJson);
            String opId = ev.optString("operation_id").trim();
            String phase = ev.optString("phase").trim();
            boolean ok = ev.optBoolean("ok", false);
            int partIndex = Math.max(0, ev.optInt("part_index", 0));
            int partsTotal = Math.max(1, ev.optInt("parts_total", partIndex + 1));
            int subId = ev.optInt("sub_id", -1);
            int resultCode = ev.optInt("result_code", 0);
            long observedAtMs = ev.optLong("observed_at_ms", System.currentTimeMillis());

            final String deliveryState;
            if ("delivered".equals(phase)) {
                deliveryState = ok ? "delivered" : "failed";
            } else if ("sent".equals(phase) && !ok) {
                deliveryState = "failed";
            } else {
                return;
            }
            String errorCode = ok ? ""
                : ("sent".equals(phase) ? ("sms_sent_failed_" + resultCode)
                    : ("sms_delivery_failed_" + resultCode));

            SmsOpMeta meta = null;
            if (!opId.isEmpty()) {
                synchronized (smsOpsByOperationId) {
                    meta = smsOpsByOperationId.get(opId);
                }
            }
            String cardId = meta != null ? meta.cardId : "";
            String messageId = meta != null ? meta.messageId : "";
            if (cardId.isEmpty() && subId > 0) {
                HostedSimLine bySub = findLineBySubId(subId);
                if (bySub != null) cardId = bySub.cardId;
            }
            if (opId.isEmpty() && messageId.isEmpty()) return;
            Listener l = listener;
            if (l != null) {
                l.onSmsDeliveryReceipt(opId, messageId, cardId, subId, phase,
                    partIndex, partsTotal, deliveryState, errorCode, observedAtMs);
            }
        } catch (Exception ignored) {}
    }

    public void handleVoiceEventJson(String voiceEventJson) {
        try {
            JSONObject ev = new JSONObject(voiceEventJson);
            String kind = ev.optString("kind");
            if ("audio_capability_changed".equals(kind)) {
                applyAudioCapabilityChangedEvent(ev);
            } else if ("call_state_changed".equals(kind)) {
                String phase = ev.optString("call_phase");
                if ("ended".equals(phase) || "ended_reconciled".equals(phase)
                        || "answered_elsewhere".equals(phase) || "missed".equals(phase)
                        || "rejected".equals(phase) || "failed".equals(phase)) {
                    releaseVoiceHalLeaseForCall(ev.optString("call_id"));
                }
            }
            Listener l = listener;
            if (l != null) l.onVoiceEvent(ev);
        } catch (Exception ignored) {}
    }

    public void handleDownlinkPcm16k(String callId, byte[] pcm640) {
        if (pcm640 == null || pcm640.length != PolyphaseResampler16k8k.FRAME_BYTES_16K) return;
        byte[] pcm320 = resampler.downsample16kTo8k(pcm640);
        downlinkQueue8k.offerDropOldest(pcm320);
        Listener l = listener;
        if (l != null) {
            byte[] frame;
            while ((frame = downlinkQueue8k.poll()) != null) {
                l.onDownlinkPcm8k(callId, frame);
            }
        }
    }

    private final ServiceConnection connection = new ServiceConnection() {
        @Override
        public void onServiceConnected(ComponentName name, IBinder binder) {
            attachBoundBinder(binder);
        }

        @Override
        public void onServiceDisconnected(ComponentName name) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_service_disconnected");
        }
    };

    public PhoneLinkCompanionController(Context appContext,
                                        DeviceVoiceCallArbiter audioHalArbiter,
                                        LocalInboundSmsOutboxStore inboundOutbox) {
        this.appContext = appContext;
        this.audioHalArbiter = audioHalArbiter == null ? new DeviceVoiceCallArbiter() : audioHalArbiter;
        this.inboundOutbox = inboundOutbox;
    }

    public void setListener(Listener listener) {
        this.listener = listener;
    }

    public void setPackageVerifierForTest(PackageVerifier verifier) {
        if (verifier != null) this.packageVerifier = verifier;
    }

    public void setClockMsForTest(java.util.function.LongSupplier clock) {
        this.clockMs = clock == null ? System::currentTimeMillis : clock;
    }

    public static String defaultFindVerifiedCompanion(Context context) {
        if (context == null) return "";
        PackageManager pm = context.getPackageManager();
        if (pm == null) return "";
        String selfPkg = context.getPackageName();
        boolean selfDebug = selfPkg != null && selfPkg.endsWith(".qa");
        String[] candidates = selfDebug
            ? new String[]{COMPANION_PKG_DEBUG, COMPANION_PKG_RELEASE}
            : new String[]{COMPANION_PKG_RELEASE};
        for (String pkg : candidates) {
            try {
                pm.getPackageInfo(pkg, 0);
                if (pm.checkSignatures(selfPkg, pkg) == PackageManager.SIGNATURE_MATCH) {
                    return pkg;
                }
            } catch (PackageManager.NameNotFoundException ignored) {
            } catch (RuntimeException ignored) {
            }
        }
        return "";
    }

    /** Verifies Companion package &amp; signing cert BEFORE invoking {@code bindService}. */
    public synchronized boolean probeAndBind() {
        String verified = packageVerifier.findVerifiedCompanionPackage(appContext);
        if (verified == null || verified.isEmpty()) {
            boolean stateChanged = state != State.NOT_INSTALLED
                || !companionPackage.isEmpty()
                || !blockingReason.isEmpty()
                || oemSmsSetupNeeded
                || !voiceStrategy.isEmpty()
                || !voiceStrategyProbes.isEmpty()
                || !activeLines.isEmpty();
            companionPackage = "";
            state = State.NOT_INSTALLED;
            blockingReason = "";
            oemVendor = "generic";
            oemSmsSetupNeeded = false;
            oemSmsMissingSummary = "";
            voiceStrategy = "";
            voiceStrategyProbes = Collections.emptyList();
            activeLines = Collections.emptyList();
            reservedSlotIndices.clear();
            if (stateChanged) notifyChanged();
            return false;
        }
        companionPackage = verified;
        if (service != null && serviceBinder != null && serviceBinder.isBinderAlive()) {
            refreshStatus();
            return true;
        }
        if (appContext == null) {
            boolean stateChanged = state != State.INSTALLED_NOT_ACTIVATED;
            state = State.INSTALLED_NOT_ACTIVATED;
            if (stateChanged) notifyChanged();
            return false;
        }
        if (bound) {
            try { appContext.unbindService(connection); } catch (Exception ignored) {}
            bound = false;
        }
        Intent intent = new Intent(ACTION_BIND_COMPANION).setPackage(verified);
        try {
            boolean ok = appContext.bindService(intent, connection, Context.BIND_AUTO_CREATE);
            bound = ok;
            if (!ok) {
                state = State.INSTALLED_NOT_ACTIVATED;
                notifyChanged();
            }
            return ok;
        } catch (SecurityException sec) {
            state = State.NOT_INSTALLED;
            blockingReason = "companion_signature_mismatch";
            notifyChanged();
            return false;
        }
    }

    /** Attaches a bound Companion Binder (also used directly in JVM tests). */
    public synchronized void attachBoundBinder(IBinder binder) {
        unlinkServiceDeathLocked();
        if (binder == null || !binder.isBinderAlive()) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return;
        }
        serviceBinder = binder;
        service = (binder instanceof IMddPhoneLinkCompanion)
            ? (IMddPhoneLinkCompanion) binder
            : IMddPhoneLinkCompanion.Stub.asInterface(binder);
        try {
            binder.linkToDeath(companionDeath, 0);
            IMddPhoneLinkCallback cb = ensureCallback();
            if (cb != null) service.registerCallback(cb);
            service.configureVoiceJson(buildVoiceConfigJson(false).toString());
            refreshStatus();
        } catch (Exception ex) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_attach_failed");
        }
    }

    public synchronized void refreshStatus() {
        IMddPhoneLinkCompanion s = service;
        if (s == null) return;
        try {
            applyStatusJson(s.getStatusJson());
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
        }
    }

    private JSONObject buildVoiceConfigJson(boolean reprobeAudio) throws JSONException {
        JSONObject cfg = new JSONObject();
        cfg.put("single_sim_dedicated_voice_enabled", singleSimDedicatedVoiceEnabled);
        cfg.put("voice_compat_mode", voiceCompatMode);
        if (reprobeAudio) {
            cfg.put("reprobe_audio", true);
        }
        return cfg;
    }

    public synchronized void setSingleSimDedicatedVoiceEnabled(boolean enabled) {
        this.singleSimDedicatedVoiceEnabled = enabled;
        pushVoiceConfigLocked(false);
    }

    public synchronized void setVoiceCompatMode(String mode) {
        String normalized = CompatibilityPreferences.normalizeVoiceStrategy(mode);
        boolean changed = !normalized.equals(this.voiceCompatMode);
        this.voiceCompatMode = normalized;
        pushVoiceConfigLocked(changed);
    }

    public String voiceCompatMode() {
        return voiceCompatMode;
    }

    public synchronized void reprobeAudioCapabilities() {
        pushVoiceConfigLocked(true);
    }

    private void pushVoiceConfigLocked(boolean reprobeAudio) {
        IMddPhoneLinkCompanion s = service;
        if (s != null) {
            try {
                s.configureVoiceJson(buildVoiceConfigJson(reprobeAudio).toString());
                applyStatusJson(s.getStatusJson());
            } catch (Exception ignored) {
                notifyChanged();
            }
        } else {
            notifyChanged();
        }
    }

    public void setRootSmsDispatcher(RootSmsDispatcher dispatcher) {
        this.rootSmsDispatcher = dispatcher;
    }

    public void setRootSmsOpJournal(RootSmsOpJournal journal) {
        this.rootSmsOpJournal = journal;
    }

    public void setCallAudioCompatHook(CallAudioCompatHook hook) {
        this.callAudioCompatHook = hook;
    }

    public boolean isSingleSimDedicatedVoiceEnabled() {
        return singleSimDedicatedVoiceEnabled;
    }

    public State state() { return state; }
    public String companionPackage() { return companionPackage; }
    public String blockingReason() { return blockingReason; }
    public String oemVendor() { return oemVendor; }
    public boolean isOemSmsSetupNeeded() { return oemSmsSetupNeeded; }
    public String oemSmsMissingSummary() { return oemSmsMissingSummary; }
    public boolean isSmsReady() { return smsReady; }
    public LocalInboundSmsOutboxStore inboundSmsOutbox() { return inboundOutbox; }
    public boolean isVoiceReady() { return voiceReady; }
    public boolean isDownlinkReady() { return downlinkReady; }
    public boolean isUplinkReady() { return uplinkReady; }
    public String voiceStrategy() { return voiceStrategy; }
    public List<VoiceStrategyProbe> voiceStrategyProbes() { return voiceStrategyProbes; }
    public boolean hasActiveVoiceHalLease() { return !activeVoiceHalToken.isEmpty(); }
    public List<HostedSimLine> activeLines() { return activeLines; }

    public boolean isActivated() {
        State st = state;
        return service != null && (st == State.ACTIVATED
            || st == State.TELEPHONY_PROBED
            || st == State.SMS_READY
            || st == State.VOICE_READY);
    }

    public int subIdForSlot(int slotIndex) {
        if (slotIndex < 0) return -1;
        for (HostedSimLine l : activeLines) {
            if (l != null && l.slotIndex == slotIndex && l.subId > 0) {
                return l.subId;
            }
        }
        return -1;
    }

    public String displayNameForSlot(int slotIndex) {
        if (slotIndex < 0) return "";
        for (HostedSimLine l : activeLines) {
            if (l != null && l.slotIndex == slotIndex && !l.displayName.isEmpty()) {
                return l.displayName;
            }
        }
        return "";
    }

    public JSONObject executeEsimJson(JSONObject req) {
        IMddPhoneLinkCompanion s = service;
        if (s == null) {
            return esimFailJson("companion_not_bound", "PhoneLink Companion is not bound");
        }
        if (req == null) {
            return esimFailJson("invalid_request", "Missing eSIM request");
        }
        try {
            String raw = s.executeEsimJson(req.toString());
            if (raw == null || raw.trim().isEmpty()) {
                return esimFailJson("empty_response", "Empty eSIM response from Companion");
            }
            return new JSONObject(raw);
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return esimFailJson("companion_binder_dead", "PhoneLink Companion disconnected");
        } catch (Exception ex) {
            return esimFailJson("esim_ipc_error",
                ex.getMessage() == null ? "Companion eSIM IPC failed" : ex.getMessage());
        }
    }

    public List<EsimSlotDescriptor> listEsimSlots() {
        if (!isActivated()) return Collections.emptyList();
        JSONObject req = new JSONObject();
        try {
            req.put("esim_op", "list_slots");
        } catch (JSONException ignored) {
            return Collections.emptyList();
        }
        JSONObject resp = executeEsimJson(req);
        if (!resp.optBoolean("ok", false)) {
            return Collections.emptyList();
        }
        JSONArray arr = resp.optJSONArray("slots");
        if (arr == null || arr.length() == 0) {
            return Collections.emptyList();
        }
        List<EsimSlotDescriptor> out = new ArrayList<>(arr.length());
        for (int i = 0; i < arr.length(); i++) {
            JSONObject row = arr.optJSONObject(i);
            if (row == null) continue;
            int slotIndex = row.optInt("slot_index", -1);
            if (slotIndex < 0) continue;
            out.add(new EsimSlotDescriptor(
                slotIndex,
                row.optInt("sub_id", -1),
                row.optBoolean("card_present", false),
                row.optBoolean("is_euicc_hint", false),
                row.optString("eid_hint", "").trim(),
                row.optString("display_name", "").trim()
            ));
        }
        return Collections.unmodifiableList(out);
    }

    public JSONObject setSlotEsimBarrierResult(int slotIndex, boolean active, long ttlMs) {
        if (slotIndex < 0) {
            return esimFailJson("invalid_slot_index", "Invalid SIM slot index");
        }
        if (service == null) {
            return esimFailJson("companion_not_bound", "PhoneLink Companion is not bound");
        }
        JSONObject req = new JSONObject();
        try {
            req.put("esim_op", "set_slot_barrier");
            req.put("slot_index", slotIndex);
            req.put("active", active);
            req.put("ttl_ms", active ? Math.max(1000L, ttlMs) : 0L);
        } catch (JSONException ignored) {
            return esimFailJson("invalid_request", "Failed to build slot barrier request");
        }
        return executeEsimJson(req);
    }

    public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) {
        return setSlotEsimBarrierResult(slotIndex, active, ttlMs).optBoolean("ok", false);
    }

    public String adbActivationCommand() {
        return adbActivationCommandForSdk(companionPackage, android.os.Build.VERSION.SDK_INT);
    }

    /** Pure JVM-testable descriptor for the OEM SMS permissions settings fallback chain. */
    public static final class OemSettingsIntentSpec {
        public final String action;
        public final String packageName;
        public final String className;
        public final String extraKey;
        public final String extraValue;
        public final String dataUri;

        public OemSettingsIntentSpec(String action, String packageName, String className,
                                     String extraKey, String extraValue, String dataUri) {
            this.action = action == null ? "" : action;
            this.packageName = packageName == null ? "" : packageName;
            this.className = className == null ? "" : className;
            this.extraKey = extraKey == null ? "" : extraKey;
            this.extraValue = extraValue == null ? "" : extraValue;
            this.dataUri = dataUri == null ? "" : dataUri;
        }

        public Intent toIntent() {
            Intent intent = action.isEmpty() ? new Intent() : new Intent(action);
            if (!packageName.isEmpty() && !className.isEmpty()) {
                intent.setComponent(new ComponentName(packageName, className));
            } else if (!packageName.isEmpty()) {
                intent.setPackage(packageName);
            }
            if (!extraKey.isEmpty()) {
                intent.putExtra(extraKey, extraValue);
            }
            if (!dataUri.isEmpty()) {
                intent.setData(Uri.parse(dataUri));
            }
            return intent;
        }
    }

    public static List<OemSettingsIntentSpec> buildOemSmsSettingsIntentSpecs(String oemVendor, String companionPkg) {
        String pkg = (companionPkg == null || companionPkg.trim().isEmpty())
            ? COMPANION_PKG_RELEASE : companionPkg.trim();
        String vendor = oemVendor == null ? "generic" : oemVendor.trim().toLowerCase(java.util.Locale.ROOT);
        List<OemSettingsIntentSpec> out = new ArrayList<>(4);
        if ("miui".equals(vendor)) {
            out.add(new OemSettingsIntentSpec(
                "miui.intent.action.APP_PERM_EDITOR",
                "com.miui.securitycenter",
                "com.miui.permcenter.permissions.PermissionsEditorActivity",
                "extra_pkgname", pkg, ""));
            out.add(new OemSettingsIntentSpec(
                "miui.intent.action.APP_PERM_EDITOR",
                "", "",
                "extra_pkgname", pkg, ""));
        } else if ("coloros".equals(vendor)) {
            out.add(new OemSettingsIntentSpec(
                "",
                "com.coloros.safecenter",
                "com.coloros.safecenter.permission.PermissionManagerActivity",
                "packageName", pkg, ""));
            out.add(new OemSettingsIntentSpec(
                "",
                "com.oplus.safecenter",
                "com.oplus.safecenter.permission.PermissionManagerActivity",
                "packageName", pkg, ""));
            out.add(new OemSettingsIntentSpec(
                "",
                "com.coloros.securitypermission",
                "com.coloros.securitypermission.permission.PermissionAppAllPermissionActivity",
                "packageName", pkg, ""));
        } else if ("originos".equals(vendor)) {
            out.add(new OemSettingsIntentSpec(
                "",
                "com.vivo.permissionmanager",
                "com.vivo.permissionmanager.activity.SoftPermissionDetailActivity",
                "packagename", pkg, ""));
            out.add(new OemSettingsIntentSpec(
                "",
                "com.iqoo.secure",
                "com.iqoo.secure.ui.phoneoptimize.AddWhiteListActivity",
                "packagename", pkg, ""));
        }
        out.add(new OemSettingsIntentSpec(
            Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
            "", "", "", "",
            "package:" + pkg));
        return Collections.unmodifiableList(out);
    }

    public static List<Intent> buildOemSmsSettingsIntents(String oemVendor, String companionPkg) {
        List<OemSettingsIntentSpec> specs = buildOemSmsSettingsIntentSpecs(oemVendor, companionPkg);
        List<Intent> intents = new ArrayList<>(specs.size());
        for (OemSettingsIntentSpec spec : specs) {
            intents.add(spec.toIntent());
        }
        return intents;
    }

    public static boolean openOemSmsSettings(Context context, String oemVendor, String companionPkg) {
        if (context == null) return false;
        String pkg = (companionPkg == null || companionPkg.trim().isEmpty())
            ? COMPANION_PKG_RELEASE : companionPkg.trim();
        PackageManager pm = context.getPackageManager();
        List<Intent> intents = buildOemSmsSettingsIntents(oemVendor, pkg);
        for (int i = 0; i < intents.size(); i++) {
            Intent intent = intents.get(i);
            boolean isUniversalFallback = (i == intents.size() - 1);
            if (!(context instanceof android.app.Activity)) {
                intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            }
            if (!isUniversalFallback && pm != null) {
                try {
                    if (pm.resolveActivity(intent, 0) == null) {
                        continue;
                    }
                } catch (Throwable ignored) {
                }
            }
            try {
                context.startActivity(intent);
                return true;
            } catch (ActivityNotFoundException | SecurityException ignored) {
            } catch (RuntimeException ignored) {
            }
        }
        return false;
    }

    public static String adbActivationCommandForSdk(String companionPackage, int sdkInt) {
        String pkg = (companionPackage == null || companionPackage.isEmpty())
            ? COMPANION_PKG_RELEASE : companionPackage;
        String instrumentArgs = sdkInt < 31 ? "-w " : "--no-restart -w ";
        return "adb shell am startservice -n " + pkg + "/.PrivilegeAnchor && "
            + "adb shell am instrument " + instrumentArgs + pkg + "/.HostInstrumentation";
    }

    /**
     * Returns true if {@code omapiReaderName} (e.g. {@code "OMAPI-SIM1"}, {@code "OMAPI-SIM2"})
     * corresponds to an internal UICC slot currently reserved by PhoneLink hosting.
     */
    public boolean isOmapiSlotExcluded(String omapiReaderName) {
        if (omapiReaderName == null || reservedSlotIndices.isEmpty()) return false;
        String upper = omapiReaderName.toUpperCase(java.util.Locale.ROOT);
        if (!upper.startsWith("OMAPI-SIM")) return false;
        String suffix = upper.substring("OMAPI-SIM".length()).trim();
        try {
            int oneBasedSlot = Integer.parseInt(suffix);
            return oneBasedSlot >= 1 && reservedSlotIndices.contains(oneBasedSlot - 1);
        } catch (NumberFormatException ignored) {
            return false;
        }
    }

    /**
     * Returns publishable {@code phonelink_internal_sim} hosted lines, rejecting any ICCID
     * that collides with an active external USB VoWiFi card fail-closed!
     */
    public List<HostedSimLine> publishableLinesExcluding(String activeUsbVowifiCardId) {
        if (state != State.SMS_READY && state != State.VOICE_READY) {
            return Collections.emptyList();
        }
        String excludeCard = activeUsbVowifiCardId == null ? "" : activeUsbVowifiCardId.trim();
        List<HostedSimLine> cur = activeLines;
        List<HostedSimLine> out = new ArrayList<>(cur.size());
        for (HostedSimLine line : cur) {
            if (line == null || line.cardId.isEmpty()) continue;
            if (!excludeCard.isEmpty() && excludeCard.equals(line.cardId)) {
                continue; // Fail closed on cross-transport duplicate ICCID!
            }
            out.add(line);
        }
        return out;
    }

    public HostedSimLine findLineByCardId(String cardId) {
        if (cardId == null || cardId.isEmpty()) return null;
        for (HostedSimLine l : activeLines) {
            if (cardId.equals(l.cardId)) return l;
        }
        return null;
    }

    public HostedSimLine findLineBySubId(int subId) {
        if (subId <= 0) return null;
        for (HostedSimLine l : activeLines) {
            if (l != null && l.subId == subId) return l;
        }
        return null;
    }

    public JSONObject sendSms(String operationId, String cardId, String recipient, String body) {
        return sendSms(operationId, "", cardId, recipient, body);
    }

    public JSONObject sendSms(String operationId, String messageId, String cardId, String recipient, String body) {
        IMddPhoneLinkCompanion s = service;
        HostedSimLine line = findLineByCardId(cardId);
        if (s == null || line == null || !smsReady || !line.smsReady) {
            String reason = (line != null && !line.blockingReason.isEmpty())
                ? line.blockingReason : "companion_sms_unavailable";
            return failJson("not_ready", reason);
        }
        String cleanOpId = operationId == null ? "" : operationId.trim();
        String cleanMsgId = messageId == null ? "" : messageId.trim();
        RootSmsDispatcher rootDispatcher = this.rootSmsDispatcher;
        if (rootDispatcher != null) {
            return dispatchViaRootSms(rootDispatcher, line, cleanOpId, recipient, body);
        }
        if (!cleanOpId.isEmpty()) {
            synchronized (smsOpsByOperationId) {
                smsOpsByOperationId.put(cleanOpId, new SmsOpMeta(line.cardId, cleanMsgId));
            }
        }
        try {
            JSONObject req = new JSONObject();
            req.put("operation_id", operationId);
            req.put("sub_id", line.subId);
            req.put("expected_iccid", line.cardId);
            req.put("sub_generation", line.subGeneration);
            req.put("recipient", recipient);
            req.put("body", body);
            JSONObject resp = new JSONObject(s.sendSmsJson(req.toString()));
            if (!resp.optBoolean("accepted", false) && !resp.optBoolean("possibly_dispatched", false) && !cleanOpId.isEmpty()) {
                synchronized (smsOpsByOperationId) {
                    smsOpsByOperationId.remove(cleanOpId);
                }
            }
            return resp;
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            return failJson("transport", "sms_dispatch_uncertain");
        }
    }

    public int reconcileInboundSms(long sinceTimestampMs, int limit) {
        IMddPhoneLinkCompanion s = service;
        if (s == null || !smsReady) return 0;
        int added = 0;
        try {
            JSONObject resp = new JSONObject(s.reconcileInboundSmsJson(sinceTimestampMs, limit));
            JSONArray msgs = resp.optJSONArray("messages");
            if (msgs != null) {
                for (int i = 0; i < msgs.length(); i++) {
                    JSONObject ev = msgs.optJSONObject(i);
                    PhoneLinkSmsDeduplicator.DedupeResult res =
                        PhoneLinkSmsDeduplicator.ingestInboundEvent(ev, inboundOutbox);
                    if (!res.quarantined && res.newlyEnqueued) {
                        added++;
                        Listener l = listener;
                        if (l != null) l.onInboundSmsEnqueued(res);
                    }
                }
            }
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
        } catch (Exception ignored) {}
        return added;
    }

    public JSONObject prepareVoiceCall(String callId, String operationId, String cardId, int leaseTtlSeconds) {
        IMddPhoneLinkCompanion s = service;
        HostedSimLine line = findLineByCardId(cardId);
        if (s == null || line == null || !voiceReady || !line.voiceReady) {
            String reason = (line != null && !line.blockingReason.isEmpty())
                ? line.blockingReason
                : (blockingReason.isEmpty() ? "companion_voice_unavailable" : blockingReason);
            return failJson("not_ready", reason);
        }
        String halToken = "phonelink-voice:" + callId;
        final boolean newlyAcquired;
        synchronized (voiceHalLock) {
            long nowMs = clockMs.getAsLong();
            if (halToken.equals(activeVoiceHalToken)) {
                newlyAcquired = false;
            } else {
                if (!activeVoiceHalToken.isEmpty()
                        && !activeVoiceHalPromoted
                        && (nowMs - activeVoiceHalAcquiredAtMs >= UNPROMOTED_VOICE_HAL_CEILING_MS)) {
                    String staleTok = activeVoiceHalToken;
                    activeVoiceHalToken = "";
                    activeVoiceHalPromoted = false;
                    activeVoiceHalAcquiredAtMs = 0L;
                    audioHalArbiter.release(staleTok);
                }
                if (!audioHalArbiter.tryAcquire(halToken, DeviceVoiceCallArbiter.AudioHalOwner.PHONELINK_CELLULAR_AUDIO)) {
                    return failJson("conflict", "device_audio_hal_busy");
                }
                activeVoiceHalToken = halToken;
                activeVoiceHalPromoted = false;
                activeVoiceHalAcquiredAtMs = nowMs;
                newlyAcquired = true;
                resampler.reset();
                downlinkQueue8k.clear();
            }
        }
        try {
            JSONObject req = new JSONObject();
            req.put("call_id", callId);
            req.put("operation_id", operationId);
            req.put("sub_id", line.subId);
            req.put("expected_iccid", line.cardId);
            req.put("sub_generation", line.subGeneration);
            req.put("lease_ttl_seconds", leaseTtlSeconds);
            CallAudioCompatHook h = callAudioCompatHook;
            boolean tinymixConfirmed = false;
            if (h != null) {
                boolean compatOk;
                try { compatOk = h.onCallAudioStarting(); } catch (Throwable ignored) { compatOk = false; }
                if (!compatOk) {
                    if (newlyAcquired) {
                        releaseVoiceHalLeaseIfMatches(halToken);
                    }
                    return failJson("not_ready", "root_tinymix_enable_failed");
                }
                tinymixConfirmed = CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX.equals(voiceCompatMode);
            }
            req.put("tinymix_confirmed", tinymixConfirmed);
            JSONObject resp = new JSONObject(s.prepareVoiceCallJson(req.toString()));
            if (!resp.optBoolean("accepted", false)) {
                if (newlyAcquired) {
                    releaseVoiceHalLeaseIfMatches(halToken);
                } else {
                    notifyCallAudioStopped();
                }
            }
            return resp;
        } catch (RemoteException dead) {
            if (newlyAcquired) {
                releaseVoiceHalLeaseIfMatches(halToken);
            }
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            if (newlyAcquired) {
                releaseVoiceHalLeaseIfMatches(halToken);
            }
            return failJson("transport", "prepare_voice_failed");
        }
    }

    public JSONObject dialVoiceCall(String callId, String operationId, String cardId, String callee) {
        IMddPhoneLinkCompanion s = service;
        HostedSimLine line = findLineByCardId(cardId);
        if (s == null || line == null) return failJson("not_ready", "companion_voice_unavailable");
        try {
            JSONObject req = new JSONObject();
            req.put("call_id", callId);
            req.put("operation_id", operationId);
            req.put("sub_id", line.subId);
            req.put("expected_iccid", line.cardId);
            req.put("sub_generation", line.subGeneration);
            req.put("callee", callee);
            JSONObject resp = new JSONObject(s.dialVoiceCallJson(req.toString()));
            if (resp.optBoolean("accepted", false)) {
                markVoiceHalLeasePromotedForCall(callId);
            } else {
                releaseVoiceHalLeaseForCall(callId);
            }
            return resp;
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            releaseVoiceHalLeaseForCall(callId);
            return failJson("transport", "dial_voice_failed");
        }
    }

    public JSONObject answerVoiceCall(String callId, String operationId, String incomingEventId, String cardId) {
        IMddPhoneLinkCompanion s = service;
        HostedSimLine line = findLineByCardId(cardId);
        if (s == null || line == null) return failJson("not_ready", "companion_voice_unavailable");
        try {
            JSONObject req = new JSONObject();
            req.put("call_id", callId == null ? "" : callId);
            req.put("operation_id", operationId == null ? "" : operationId);
            req.put("incoming_event_id", incomingEventId == null ? "" : incomingEventId);
            req.put("sub_id", line.subId);
            req.put("expected_iccid", line.cardId);
            req.put("sub_generation", line.subGeneration);
            JSONObject resp = new JSONObject(s.answerVoiceCallJson(req.toString()));
            if (resp.optBoolean("accepted", false)) {
                markVoiceHalLeasePromotedForCall(callId);
            } else {
                releaseVoiceHalLeaseForCall(callId);
            }
            return resp;
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            releaseVoiceHalLeaseForCall(callId);
            return failJson("transport", "answer_voice_failed");
        }
    }

    public JSONObject rejectVoiceCall(String callId, String incomingEventId, String cardId) {
        IMddPhoneLinkCompanion s = service;
        HostedSimLine line = findLineByCardId(cardId);
        if (s == null || line == null) return failJson("not_ready", "companion_voice_unavailable");
        try {
            JSONObject req = new JSONObject();
            req.put("call_id", callId == null ? "" : callId);
            req.put("incoming_event_id", incomingEventId == null ? "" : incomingEventId);
            req.put("sub_id", line.subId);
            req.put("expected_iccid", line.cardId);
            req.put("sub_generation", line.subGeneration);
            return new JSONObject(s.rejectVoiceCallJson(req.toString()));
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            return failJson("transport", "reject_voice_failed");
        }
    }

    public JSONObject probeVoiceIdle(String callId) {
        IMddPhoneLinkCompanion s = service;
        if (s == null) return failJson("not_ready", "companion_binder_dead");
        try {
            return new JSONObject(s.probeVoiceIdleJson(callId == null ? "" : callId));
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            return failJson("transport", "probe_voice_idle_failed");
        }
    }

    public JSONObject renewVoiceLease(String callId, long renewalSeq, int leaseTtlSeconds) {
        IMddPhoneLinkCompanion s = service;
        if (s == null) return failJson("not_ready", "companion_binder_dead");
        try {
            return new JSONObject(s.renewVoiceLeaseJson(callId, renewalSeq, leaseTtlSeconds));
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            return failJson("transport", "renew_lease_failed");
        }
    }

    public JSONObject hangupVoiceCall(String callId, String reason) {
        IMddPhoneLinkCompanion s = service;
        if (s == null) {
            releaseVoiceHalLeaseForCall(callId);
            return failJson("not_ready", "companion_binder_dead");
        }
        try {
            JSONObject resp = new JSONObject(s.hangupVoiceCallJson(callId, reason));
            notifyCallAudioStopped();
            if (!"active".equals(resp.optString("call_phase"))) {
                releaseVoiceHalLeaseForCall(callId);
            }
            return resp;
        } catch (RemoteException dead) {
            notifyCallAudioStopped();
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            releaseVoiceHalLeaseForCall(callId);
            notifyCallAudioStopped();
            return failJson("transport", "hangup_voice_failed");
        }
    }

    private void notifyCallAudioStopped() {
        CallAudioCompatHook h = callAudioCompatHook;
        if (h != null) {
            try { h.onCallAudioStopped(); } catch (Throwable ignored) {}
        }
    }

    private JSONObject dispatchViaRootSms(RootSmsDispatcher dispatcher, HostedSimLine line,
                                          String cleanOpId, String recipient, String body) {
        String cleanRecipient = recipient == null ? "" : recipient.trim();
        if (cleanOpId.isEmpty() || line.subId <= 0 || line.slotEsimBusy
                || cleanRecipient.isEmpty() || body == null || body.trim().isEmpty()) {
            return failJson("rejected", line.slotEsimBusy ? "esim_operation_in_progress" : "explicit_subscription_required");
        }
        String fp = line.subId + "|" + line.cardId + "|" + line.subGeneration + "|" + cleanRecipient + "|" + body;
        synchronized (rootSmsOpCache) {
            CachedRootSmsOp prev = rootSmsOpCache.get(cleanOpId);
            if (prev != null) {
                if (!prev.fingerprint.equals(fp)) {
                    return failJson("conflict", "operation_id_reused");
                }
                try { return new JSONObject(prev.response.toString()); } catch (Exception ignored) { return prev.response; }
            }
            RootSmsOpJournal journal = this.rootSmsOpJournal;
            if (journal != null) {
                String persistedFp = journal.lookup(cleanOpId);
                if (persistedFp != null) {
                    if (!persistedFp.equals(fp)) {
                        return failJson("conflict", "operation_id_reused");
                    }
                    return uncertainSmsJson(cleanOpId, "operation_already_attempted_uncertain",
                        "Previous process attempted this operation_id; refusing duplicate paid SMS resend");
                }
            }
            String inFlightFp = rootSmsInFlight.get(cleanOpId);
            if (inFlightFp != null) {
                return failJson("conflict", inFlightFp.equals(fp) ? "operation_in_progress" : "operation_id_reused");
            }
            rootSmsInFlight.put(cleanOpId, fp);
        }
        try {
            // Re-verify live subscription identity immediately before Root ISms dispatch.
            HostedSimLine current = findLineByCardId(line.cardId);
            if (current == null || current.subId != line.subId || current.subGeneration != line.subGeneration
                    || !current.smsReady || current.slotEsimBusy) {
                return failJson("conflict", "subscription_identity_mismatch");
            }
            List<String> parts = divideSmsPartsForRoot(body);
            // Commit operation_id synchronously BEFORE crossing into RootSmsHelper so a crash mid-send never resends!
            RootSmsOpJournal journal = this.rootSmsOpJournal;
            if (journal != null) {
                journal.recordSync(cleanOpId, fp);
            }
            JSONObject raw = dispatcher.dispatch(current, cleanOpId, cleanRecipient, parts);
            JSONObject resp = raw == null
                ? uncertainSmsJson(cleanOpId, "sms_dispatch_uncertain", "RootSmsHelper returned no outcome")
                : raw;
            if (!resp.has("operation_id")) {
                try { resp.put("operation_id", cleanOpId); } catch (JSONException ignored) {}
            }
            boolean accepted = resp.optBoolean("accepted", false);
            String errCode = resp.optString("error_code", "");
            boolean provenNotDispatched = !accepted
                && !resp.optBoolean("possibly_dispatched", false)
                && ("isms_service_unavailable".equals(errCode)
                    || "isms_signature_unsupported".equals(errCode)
                    || "root_isms_invalid_args".equals(errCode)
                    || "apk_path_missing".equals(errCode));
            if (provenNotDispatched) {
                if (journal != null) journal.removeSync(cleanOpId);
            } else {
                // Ensure uncertain/unknown errors mark possibly_dispatched=true and stay cached!
                if (!accepted && !resp.optBoolean("possibly_dispatched", false)) {
                    try {
                        resp.put("possibly_dispatched", true);
                        resp.put("delivery_state", "uncertain");
                    } catch (JSONException ignored) {}
                }
                synchronized (rootSmsOpCache) {
                    rootSmsOpCache.put(cleanOpId, new CachedRootSmsOp(fp, resp));
                }
            }
            return resp;
        } finally {
            synchronized (rootSmsOpCache) {
                rootSmsInFlight.remove(cleanOpId);
            }
        }
    }

    private static JSONObject uncertainSmsJson(String opId, String code, String reason) {
        JSONObject obj = new JSONObject();
        try {
            obj.put("accepted", false);
            obj.put("possibly_dispatched", true);
            obj.put("delivery_state", "uncertain");
            obj.put("failure_kind", "transport");
            obj.put("error_code", code);
            obj.put("reason", reason);
            if (opId != null && !opId.isEmpty()) obj.put("operation_id", opId);
        } catch (JSONException ignored) {}
        return obj;
    }

    static List<String> divideSmsPartsForRoot(String body) {
        if (body == null || body.isEmpty()) return Collections.emptyList();
        try {
            android.telephony.SmsManager mgr = android.telephony.SmsManager.getDefault();
            if (mgr != null) {
                ArrayList<String> divided = mgr.divideMessage(body);
                if (divided != null && !divided.isEmpty()) return divided;
            }
        } catch (Throwable ignored) {}
        boolean asciiOnly = true;
        for (int i = 0; i < body.length(); i++) {
            if (body.charAt(i) > 0x7F) { asciiOnly = false; break; }
        }
        int singleLimit = asciiOnly ? 160 : 70;
        int multiLimit = asciiOnly ? 153 : 67;
        if (body.length() <= singleLimit) return Collections.singletonList(body);
        List<String> parts = new ArrayList<>();
        int pos = 0;
        while (pos < body.length()) {
            int end = Math.min(body.length(), pos + multiLimit);
            if (end < body.length() && end > pos + 1 && Character.isHighSurrogate(body.charAt(end - 1))) {
                end--;
            }
            parts.add(body.substring(pos, end));
            pos = end;
        }
        return parts;
    }

    /** Upsamples one 320B 8 kHz PCM frame to 640B 16 kHz and sends non-blocking oneway over Binder. */
    public void pushUplinkPcm8k(String callId, byte[] pcm320) {
        IMddPhoneLinkCompanion s = service;
        if (s == null || pcm320 == null || pcm320.length != PolyphaseResampler16k8k.FRAME_BYTES_8K) return;
        byte[] pcm640 = resampler.upsample8kTo16k(pcm320);
        try {
            s.pushUplinkPcm16k(callId, pcm640);
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
        }
    }

    public synchronized void shutdown() {
        releaseVoiceHalLease();
        IMddPhoneLinkCompanion s = service;
        IMddPhoneLinkCallback cb = callback;
        if (s != null && cb != null) {
            try { s.unregisterCallback(cb); } catch (Exception ignored) {}
        }
        unlinkServiceDeathLocked();
        service = null;
        if (bound && appContext != null) {
            try { appContext.unbindService(connection); } catch (Exception ignored) {}
            bound = false;
        }
        activeLines = Collections.emptyList();
        reservedSlotIndices.clear();
    }

    private synchronized void applyStatusJson(String statusJson) {
        if (statusJson == null || statusJson.isEmpty()) return;
        try {
            JSONObject obj = new JSONObject(statusJson);
            String stName = obj.optString("state", "INSTALLED_NOT_ACTIVATED");
            try {
                state = State.valueOf(stName);
            } catch (IllegalArgumentException ignored) {
                state = State.INSTALLED_NOT_ACTIVATED;
            }
            smsReady = obj.optBoolean("sms_ready", false);
            voiceReady = obj.optBoolean("voice_ready", false);
            downlinkReady = obj.optBoolean("downlink_ready", false);
            uplinkReady = obj.optBoolean("uplink_ready", false);
            blockingReason = obj.optString("blocking_reason", "");
            String parsedVendor = obj.optString("oem_vendor", "").trim();
            oemVendor = parsedVendor.isEmpty() ? "generic" : parsedVendor.toLowerCase(java.util.Locale.ROOT);
            oemSmsSetupNeeded = obj.optBoolean("oem_sms_setup_needed", false);
            oemSmsMissingSummary = obj.optString("oem_sms_missing_summary", "").trim();
            boolean sawTimeout = oemSmsMissingSummary.contains("SMS send timeout");
            boolean newlyTimedOut = hasObservedOemSmsBaseline && sawTimeout && !lastSawOemSmsTimeout;
            hasObservedOemSmsBaseline = true;
            lastSawOemSmsTimeout = sawTimeout;
            if (newlyTimedOut) {
                Listener l = listener;
                if (l != null) {
                    try { l.onOemSmsTimeoutObserved(); } catch (Throwable ignored) {}
                }
            }
            voiceStrategy = obj.optString("voice_strategy", "").trim();
            voiceStrategyProbes = parseVoiceStrategyProbes(obj.optJSONArray("voice_strategy_probes"));

            List<HostedSimLine> parsed = new ArrayList<>();
            Set<Integer> slots = new CopyOnWriteArraySet<>();
            JSONArray subs = obj.optJSONArray("subscriptions");
            if (subs != null) {
                for (int i = 0; i < subs.length(); i++) {
                    JSONObject row = subs.optJSONObject(i);
                    if (row == null || !row.optBoolean("iccid_valid", false)) continue;
                    String cardId = PhoneLinkSmsDeduplicator.normalizeBcdIccid(row.optString("iccid"), false);
                    if (cardId.isEmpty()) continue;
                    int slotIdx = row.optInt("slot_index", -1);
                    if (slotIdx < 0) continue;
                    slots.add(slotIdx);
                    String dn = row.optString("display_name").trim();
                    if (dn.isEmpty()) dn = row.optString("carrier_name").trim();
                    boolean rowSmsReady = row.optBoolean("sms_ready", smsReady);
                    boolean rowVoiceReady = row.optBoolean("voice_ready", voiceReady);
                    boolean rowSlotEsimBusy = row.optBoolean("slot_esim_busy", false);
                    String rowBlocking = row.has("blocking_reason")
                        ? row.optString("blocking_reason", "")
                        : (rowVoiceReady ? "" : blockingReason);
                    if (rowBlocking.isEmpty() && rowSlotEsimBusy && (!rowSmsReady || !rowVoiceReady)) {
                        rowBlocking = "esim_operation_in_progress";
                    }
                    parsed.add(new HostedSimLine(
                        row.optInt("sub_id", -1),
                        slotIdx,
                        row.optLong("sub_generation", 1L),
                        cardId,
                        row.optString("runtime_id"),
                        row.optString("runtime_generation"),
                        row.optString("msisdn"),
                        dn,
                        rowSmsReady,
                        rowVoiceReady,
                        downlinkReady,
                        uplinkReady,
                        (rowSmsReady || rowVoiceReady) ? "ready" : "degraded",
                        rowBlocking,
                        rowSlotEsimBusy
                    ));
                }
            }
            reservedSlotIndices.clear();
            reservedSlotIndices.addAll(slots);
            activeLines = Collections.unmodifiableList(parsed);
            notifyChanged();
        } catch (JSONException ignored) {}
    }

    private synchronized void handleBinderDisconnected(State nextState, String reason) {
        unlinkServiceDeathLocked();
        service = null;
        state = nextState;
        smsReady = false;
        voiceReady = false;
        downlinkReady = false;
        uplinkReady = false;
        voiceStrategy = "";
        voiceStrategyProbes = Collections.emptyList();
        blockingReason = reason == null ? "" : reason;
        activeLines = Collections.emptyList();
        reservedSlotIndices.clear();
        releaseVoiceHalLease();
        notifyChanged();
    }

    private synchronized void applyAudioCapabilityChangedEvent(JSONObject ev) {
        boolean wasUplinkReady = uplinkReady;
        downlinkReady = ev.optBoolean("downlink_ready", downlinkReady);
        uplinkReady = ev.optBoolean("uplink_ready", uplinkReady);
        if (wasUplinkReady && !uplinkReady) {
            Listener l = listener;
            if (l != null) {
                try { l.onVoiceUplinkFailedObserved(); } catch (Throwable ignored) {}
            }
        }
        if (ev.has("voice_strategy")) {
            voiceStrategy = ev.optString("voice_strategy", "").trim();
        } else if (!uplinkReady) {
            voiceStrategy = "";
        }
        if (ev.has("voice_strategy_probes")) {
            voiceStrategyProbes = parseVoiceStrategyProbes(ev.optJSONArray("voice_strategy_probes"));
        }
        if (!downlinkReady || !uplinkReady) {
            voiceReady = false;
            String eventReason = ev.optString("blocking_reason", "").trim();
            if (eventReason.isEmpty()) {
                eventReason = !downlinkReady ? "capture_audio_output_unavailable" : "incall_music_unavailable";
            }
            blockingReason = eventReason;
            if (state == State.VOICE_READY) {
                state = smsReady ? State.SMS_READY : State.TELEPHONY_PROBED;
            }
            List<HostedSimLine> cur = activeLines;
            if (!cur.isEmpty()) {
                List<HostedSimLine> updated = new ArrayList<>(cur.size());
                for (HostedSimLine line : cur) {
                    if (line == null) continue;
                    String lineBlocking = line.slotEsimBusy
                        ? line.blockingReason
                        : (!line.blockingReason.isEmpty() && !line.voiceReady ? line.blockingReason : eventReason);
                    updated.add(new HostedSimLine(
                        line.subId,
                        line.slotIndex,
                        line.subGeneration,
                        line.cardId,
                        line.runtimeId,
                        line.runtimeGeneration,
                        line.msisdn,
                        line.displayName,
                        line.smsReady,
                        false,
                        downlinkReady,
                        uplinkReady,
                        line.smsReady ? "ready" : "degraded",
                        lineBlocking,
                        line.slotEsimBusy
                    ));
                }
                activeLines = Collections.unmodifiableList(updated);
            }
        }
        notifyChanged();
    }

    private static List<VoiceStrategyProbe> parseVoiceStrategyProbes(JSONArray arr) {
        if (arr == null || arr.length() == 0) {
            return Collections.emptyList();
        }
        List<VoiceStrategyProbe> out = new ArrayList<>(arr.length());
        for (int i = 0; i < arr.length(); i++) {
            JSONObject row = arr.optJSONObject(i);
            if (row == null) continue;
            String strategy = row.optString("strategy", "").trim();
            if (strategy.isEmpty()) continue;
            out.add(new VoiceStrategyProbe(
                strategy,
                row.optString("status", "").trim(),
                row.optString("detail", "").trim()
            ));
        }
        return out.isEmpty() ? Collections.emptyList() : Collections.unmodifiableList(out);
    }

    private void markVoiceHalLeasePromotedForCall(String callId) {
        String clean = callId == null ? "" : callId.trim();
        if (clean.isEmpty()) return;
        String expectedToken = "phonelink-voice:" + clean;
        synchronized (voiceHalLock) {
            if (expectedToken.equals(activeVoiceHalToken)) {
                activeVoiceHalPromoted = true;
            }
        }
    }

    private void releaseVoiceHalLease() {
        boolean released = false;
        synchronized (voiceHalLock) {
            String tok = activeVoiceHalToken;
            activeVoiceHalToken = "";
            activeVoiceHalPromoted = false;
            activeVoiceHalAcquiredAtMs = 0L;
            if (!tok.isEmpty()) {
                audioHalArbiter.release(tok);
                released = true;
            }
        }
        if (released) notifyCallAudioStopped();
    }

    private void releaseVoiceHalLeaseIfMatches(String expectedToken) {
        if (expectedToken == null || expectedToken.isEmpty()) return;
        boolean released = false;
        synchronized (voiceHalLock) {
            if (expectedToken.equals(activeVoiceHalToken)) {
                activeVoiceHalToken = "";
                activeVoiceHalPromoted = false;
                activeVoiceHalAcquiredAtMs = 0L;
                audioHalArbiter.release(expectedToken);
                released = true;
            }
        }
        if (released) notifyCallAudioStopped();
    }

    private void releaseVoiceHalLeaseForCall(String callId) {
        String clean = callId == null ? "" : callId.trim();
        if (clean.isEmpty()) {
            releaseVoiceHalLease();
        } else {
            releaseVoiceHalLeaseIfMatches("phonelink-voice:" + clean);
        }
    }

    private void unlinkServiceDeathLocked() {
        IBinder b = serviceBinder;
        serviceBinder = null;
        if (b != null) {
            try { b.unlinkToDeath(companionDeath, 0); } catch (Exception ignored) {}
        }
    }

    private void notifyChanged() {
        Listener l = listener;
        if (l != null) l.onCompanionChanged();
    }

    private static JSONObject failJson(String kind, String code) {
        JSONObject obj = new JSONObject();
        try {
            obj.put("accepted", false);
            obj.put("failure_kind", kind);
            obj.put("error_code", code);
        } catch (JSONException ignored) {}
        return obj;
    }

    private static JSONObject esimFailJson(String code, String message) {
        JSONObject obj = new JSONObject();
        try {
            obj.put("ok", false);
            obj.put("error_code", code == null ? "" : code);
            obj.put("error", message == null ? "" : message);
        } catch (JSONException ignored) {}
        return obj;
    }
}
