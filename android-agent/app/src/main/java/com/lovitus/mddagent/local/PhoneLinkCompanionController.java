package com.lovitus.mddagent.local;

import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.content.pm.PackageManager;
import android.os.IBinder;
import android.os.RemoteException;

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

        public HostedSimLine(int subId, int slotIndex, long subGeneration, String cardId,
                             String runtimeId, String runtimeGeneration, String msisdn,
                             String displayName, boolean smsReady, boolean voiceReady,
                             boolean downlinkReady, boolean uplinkReady,
                             String presenceState, String blockingReason) {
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
        }

        public String structuralSignature() {
            return cardId + "|" + runtimeId + "|" + runtimeGeneration + "|" + subGeneration
                + "|" + presenceState + "|" + smsReady + "|" + voiceReady + "|" + blockingReason + "|" + msisdn;
        }
    }

    public interface PackageVerifier {
        String findVerifiedCompanionPackage(Context context);
    }

    public interface Listener {
        void onCompanionChanged();
        void onInboundSmsEnqueued(PhoneLinkSmsDeduplicator.DedupeResult result);
        void onVoiceEvent(JSONObject event);
        void onDownlinkPcm8k(String callId, byte[] pcm320);
        default void onSmsDeliveryReceipt(String operationId, String messageId, String cardId,
                                          int subId, String phase, int partIndex, int partsTotal,
                                          String deliveryState, String errorCode, long observedAtMs) {}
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

    private volatile PackageVerifier packageVerifier = PhoneLinkCompanionController::defaultFindVerifiedCompanion;
    private volatile Listener listener;
    private volatile State state = State.NOT_INSTALLED;
    private volatile String companionPackage = "";
    private volatile String blockingReason = "";
    private volatile boolean smsReady;
    private volatile boolean voiceReady;
    private volatile boolean downlinkReady;
    private volatile boolean uplinkReady;
    private volatile boolean singleSimDedicatedVoiceEnabled = false;
    private volatile List<HostedSimLine> activeLines = Collections.emptyList();
    private volatile IMddPhoneLinkCompanion service;
    private volatile IBinder serviceBinder;
    private volatile boolean bound;
    private volatile String activeVoiceHalToken = "";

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
                downlinkReady = ev.optBoolean("downlink_ready", downlinkReady);
                uplinkReady = ev.optBoolean("uplink_ready", uplinkReady);
                if (!uplinkReady) {
                    voiceReady = false;
                    blockingReason = ev.optString("blocking_reason", "incall_music_unavailable");
                }
                notifyChanged();
            } else if ("call_state_changed".equals(kind)) {
                String phase = ev.optString("call_phase");
                if ("ended".equals(phase) || "ended_reconciled".equals(phase)
                        || "answered_elsewhere".equals(phase) || "missed".equals(phase)
                        || "rejected".equals(phase) || "failed".equals(phase)) {
                    releaseVoiceHalLease();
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
                || !activeLines.isEmpty();
            companionPackage = "";
            state = State.NOT_INSTALLED;
            blockingReason = "";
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
            service.configureVoiceJson(new JSONObject()
                .put("single_sim_dedicated_voice_enabled", singleSimDedicatedVoiceEnabled).toString());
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

    public synchronized void setSingleSimDedicatedVoiceEnabled(boolean enabled) {
        this.singleSimDedicatedVoiceEnabled = enabled;
        IMddPhoneLinkCompanion s = service;
        if (s != null) {
            try {
                s.configureVoiceJson(new JSONObject()
                    .put("single_sim_dedicated_voice_enabled", enabled).toString());
                applyStatusJson(s.getStatusJson());
            } catch (Exception ignored) {
                notifyChanged();
            }
        } else {
            notifyChanged();
        }
    }

    public boolean isSingleSimDedicatedVoiceEnabled() {
        return singleSimDedicatedVoiceEnabled;
    }

    public State state() { return state; }
    public String companionPackage() { return companionPackage; }
    public String blockingReason() { return blockingReason; }
    public boolean isSmsReady() { return smsReady; }
    public boolean isVoiceReady() { return voiceReady; }
    public boolean isDownlinkReady() { return downlinkReady; }
    public boolean isUplinkReady() { return uplinkReady; }

    public String adbActivationCommand() {
        String pkg = companionPackage.isEmpty() ? COMPANION_PKG_RELEASE : companionPackage;
        return "adb shell am startservice -n " + pkg + "/.PrivilegeAnchor && "
            + "adb shell am instrument --no-restart -w " + pkg + "/.HostInstrumentation";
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
        if (s == null || line == null || !smsReady) {
            return failJson("not_ready", "companion_sms_unavailable");
        }
        String cleanOpId = operationId == null ? "" : operationId.trim();
        String cleanMsgId = messageId == null ? "" : messageId.trim();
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
        if (s == null || line == null || !voiceReady) {
            return failJson("not_ready", blockingReason.isEmpty() ? "companion_voice_unavailable" : blockingReason);
        }
        String halToken = "phonelink-voice:" + callId;
        if (halToken.equals(activeVoiceHalToken)) {
            releaseVoiceHalLease();
        }
        if (!audioHalArbiter.tryAcquire(halToken, DeviceVoiceCallArbiter.AudioHalOwner.PHONELINK_CELLULAR_AUDIO)) {
            return failJson("conflict", "device_audio_hal_busy");
        }
        activeVoiceHalToken = halToken;
        resampler.reset();
        downlinkQueue8k.clear();
        try {
            JSONObject req = new JSONObject();
            req.put("call_id", callId);
            req.put("operation_id", operationId);
            req.put("sub_id", line.subId);
            req.put("expected_iccid", line.cardId);
            req.put("sub_generation", line.subGeneration);
            req.put("lease_ttl_seconds", leaseTtlSeconds);
            JSONObject resp = new JSONObject(s.prepareVoiceCallJson(req.toString()));
            if (!resp.optBoolean("accepted", false)) {
                releaseVoiceHalLease();
            }
            return resp;
        } catch (RemoteException dead) {
            releaseVoiceHalLease();
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            releaseVoiceHalLease();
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
            if (!resp.optBoolean("accepted", false)) releaseVoiceHalLease();
            return resp;
        } catch (RemoteException dead) {
            releaseVoiceHalLease();
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            releaseVoiceHalLease();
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
            if (!resp.optBoolean("accepted", false)) releaseVoiceHalLease();
            return resp;
        } catch (RemoteException dead) {
            releaseVoiceHalLease();
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            releaseVoiceHalLease();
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
        releaseVoiceHalLease();
        IMddPhoneLinkCompanion s = service;
        if (s == null) return failJson("not_ready", "companion_binder_dead");
        try {
            return new JSONObject(s.hangupVoiceCallJson(callId, reason));
        } catch (RemoteException dead) {
            handleBinderDisconnected(State.BINDER_DEAD, "companion_binder_dead");
            return failJson("transport", "companion_binder_dead");
        } catch (Exception ex) {
            return failJson("transport", "hangup_voice_failed");
        }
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
                    parsed.add(new HostedSimLine(
                        row.optInt("sub_id", -1),
                        slotIdx,
                        row.optLong("sub_generation", 1L),
                        cardId,
                        row.optString("runtime_id"),
                        row.optString("runtime_generation"),
                        row.optString("msisdn"),
                        dn,
                        smsReady,
                        voiceReady,
                        downlinkReady,
                        uplinkReady,
                        (smsReady || voiceReady) ? "ready" : "degraded",
                        blockingReason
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
        blockingReason = reason == null ? "" : reason;
        activeLines = Collections.emptyList();
        reservedSlotIndices.clear();
        releaseVoiceHalLease();
        notifyChanged();
    }

    private void releaseVoiceHalLease() {
        String tok = activeVoiceHalToken;
        activeVoiceHalToken = "";
        if (!tok.isEmpty()) audioHalArbiter.release(tok);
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
}
