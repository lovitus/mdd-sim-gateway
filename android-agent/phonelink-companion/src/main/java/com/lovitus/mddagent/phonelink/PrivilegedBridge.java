package com.lovitus.mddagent.phonelink;

import android.annotation.SuppressLint;
import android.app.Activity;
import android.app.PendingIntent;
import android.app.UiAutomation;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.database.ContentObserver;
import android.database.Cursor;
import android.media.AudioDeviceInfo;
import android.media.AudioManager;
import android.net.Uri;
import android.os.Binder;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.Looper;
import android.os.Parcel;
import android.os.ParcelFileDescriptor;
import android.os.RemoteException;
import android.provider.Telephony;
import android.telecom.PhoneAccount;
import android.telecom.PhoneAccountHandle;
import android.telecom.TelecomManager;
import android.telephony.SmsManager;
import android.telephony.SmsMessage;
import android.telephony.SubscriptionInfo;
import android.telephony.SubscriptionManager;
import android.telephony.TelephonyManager;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.FileInputStream;
import java.io.InputStreamReader;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashSet;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicIntegerArray;
import java.util.concurrent.atomic.AtomicLong;
import java.util.function.BooleanSupplier;
import java.util.function.IntFunction;
import java.util.function.Supplier;

/**
 * Same-UID privileged telephony Binder living inside {@code :privileged} instrumentation process.
 *
 * <p>Strictly enforces {@code Binder.getCallingUid() == ownerUid} on every transaction.
 * Excludes {@code StkProfileSwitcher}, {@code switch_profile}, airplane-mode toggles, and
 * lockscreen bypass completely (preserving {@code PHONELINK_DUAL_SIM_AND_ESIM_DEFERRED}).
 */
@SuppressLint({"MissingPermission", "UnspecifiedRegisterReceiverFlag"})
public final class PrivilegedBridge extends IPrivilegedCore.Stub {
    static final String ACTION_SMS_SENT = "com.lovitus.mddagent.phonelink.SMS_SENT";
    static final String ACTION_SMS_DELIVERED = "com.lovitus.mddagent.phonelink.SMS_DELIVERED";
    static final long DEFAULT_SMS_SENT_AWAIT_MS = 8_000L;
    private static final String ACTION_OPPO_SMS = "android.provider.Telephony.OPPO_SPEECH_SMS_RECEIVED";

    private final Context context;
    private final int ownerUid;
    private final UiAutomation uiAutomation;
    private final CompanionStateMachine stateMachine = new CompanionStateMachine();
    private final OemSmsPermissionAdvisor oemSmsAdvisor;
    private final CompanionSmsController smsController;
    private final CompanionVoiceController voiceController;
    private final CompanionEsimBridge esimBridge;
    private final ScheduledExecutorService watchdog = Executors.newSingleThreadScheduledExecutor();
    private final HandlerThread smsWorkerThread;
    private final Handler smsWorkerHandler;
    private final Object smsCursorLock = new Object();
    private long lastObservedSmsRowId = -1L;
    private volatile ContentObserver smsContentObserver;
    private final AtomicInteger watchdogTickCounter = new AtomicInteger(0);
    private final Map<Integer, Long> subGenerations = new LinkedHashMap<>();
    private final Map<Integer, String> subRuntimeIds = new LinkedHashMap<>();
    private final Map<String, Long> pendingReceiptReceivers = new LinkedHashMap<>();
    private final Map<String, BroadcastReceiver> activeReceiptReceivers = new LinkedHashMap<>();
    @SuppressWarnings("deprecation")
    private final Map<Integer, android.telephony.PhoneStateListener> subPhoneStateListeners = new LinkedHashMap<>();
    private final ConcurrentHashMap<Integer, CompanionVoiceController.TelecomCallState> observedSubCallStates =
        new ConcurrentHashMap<>();
    private final Set<Integer> syncedListenerSubIds = new HashSet<>();
    private final AtomicLong generationSeq = new AtomicLong(1L);
    private final String processGeneration = "pl-" + UUID.randomUUID().toString().replace("-", "").substring(0, 12);

    private volatile IPrivilegedEvents events;
    private volatile CompanionCallAudio activeAudio;
    private volatile boolean receiversRegistered;
    private volatile boolean audioCapabilitiesProbed;
    private volatile String voiceCompatMode = "auto";
    private volatile boolean currentCallTinymixConfirmed = false;

    private final BroadcastReceiver phoneStateReceiver = new BroadcastReceiver() {
        @Override
        public void onReceive(Context ctx, Intent intent) {
            if (intent == null || !TelephonyManager.ACTION_PHONE_STATE_CHANGED.equals(intent.getAction())) return;
            try {
                String stateStr = intent.getStringExtra(TelephonyManager.EXTRA_STATE);
                int subId = extractSubscriptionId(intent, stateMachine.snapshot().sims);
                if (TelephonyManager.EXTRA_STATE_RINGING.equals(stateStr)) {
                    @SuppressWarnings("deprecation")
                    String rawCaller = intent.getStringExtra(TelephonyManager.EXTRA_INCOMING_NUMBER);
                    if (subId > 0) {
                        observedSubCallStates.put(subId, CompanionVoiceController.TelecomCallState.RINGING);
                    }
                    handleObservedPhoneState(subId, TelephonyManager.CALL_STATE_RINGING, rawCaller);
                } else if (TelephonyManager.EXTRA_STATE_OFFHOOK.equals(stateStr)) {
                    if (subId > 0) {
                        observedSubCallStates.put(subId, CompanionVoiceController.TelecomCallState.OFFHOOK);
                    }
                    handleObservedPhoneState(subId, TelephonyManager.CALL_STATE_OFFHOOK, "");
                } else if (TelephonyManager.EXTRA_STATE_IDLE.equals(stateStr)) {
                    if (subId > 0) {
                        observedSubCallStates.put(subId, CompanionVoiceController.TelecomCallState.IDLE);
                    }
                    handleObservedPhoneState(subId, TelephonyManager.CALL_STATE_IDLE, "");
                }
            } catch (Exception ignored) {}
        }
    };

    void handleObservedPhoneState(int state, String rawNumber) {
        handleObservedPhoneState(-1, state, rawNumber);
    }

    void handleObservedPhoneState(int observedSubId, int state, String rawNumber) {
        JSONObject outgoingEvent = null;
        synchronized (voiceController) {
            try {
                if (state == TelephonyManager.CALL_STATE_RINGING) {
                    outgoingEvent = processIncomingRinging(
                        voiceController,
                        observedSubId,
                        rawNumber,
                        this::probeActiveSubscriptions,
                        () -> stateMachine.snapshot().voiceReady,
                        this::queryCallStateForSub,
                        System.currentTimeMillis());
                } else if (state == TelephonyManager.CALL_STATE_OFFHOOK) {
                    if (observedSubId > 0) {
                        voiceController.onObservedTelecomState(
                            observedSubId, CompanionVoiceController.TelecomCallState.OFFHOOK);
                    } else {
                        voiceController.evaluateWatchdogTick();
                    }
                } else if (state == TelephonyManager.CALL_STATE_IDLE) {
                    if (observedSubId > 0) {
                        voiceController.onObservedTelecomState(
                            observedSubId, CompanionVoiceController.TelecomCallState.IDLE);
                    } else {
                        voiceController.evaluateWatchdogTick();
                    }
                }
            } catch (Exception ignored) {}
        }
        if (outgoingEvent != null) {
            emitEvent(outgoingEvent);
        }
    }

    static JSONObject processIncomingRinging(
            CompanionVoiceController voiceController,
            int observedSubId,
            String rawNumber,
            Supplier<List<CompanionStateMachine.SimSlotFact>> simsSupplier,
            BooleanSupplier voiceReadySupplier,
            IntFunction<CompanionVoiceController.TelecomCallState> subStateLookup,
            long nowMs) {
        String caller = rawNumber == null ? "" : rawNumber.trim();
        // Run pending incoming caller enrichment BEFORE checking hasActiveLeasedCall() so
        // Android 12-15 Broadcast #2 still enriches caller ID even if prepare_voice landed first (CV-L1).
        if (voiceController.hasPendingIncomingRinging()) {
            int pendingSub = voiceController.pendingIncomingSubId();
            boolean subMatches = observedSubId <= 0 || pendingSub <= 0 || observedSubId == pendingSub;
            if (subMatches && !caller.isEmpty() && voiceController.pendingIncomingCaller().isEmpty()) {
                CompanionVoiceController.PendingIncoming enriched =
                    voiceController.enrichPendingIncomingCaller(caller);
                if (enriched != null) {
                    return buildIncomingCallEvent(enriched.callId, enriched.incomingEventId,
                        enriched.canonicalIccid, enriched.caller, nowMs);
                }
            }
            return null;
        }
        if (voiceController.hasActiveLeasedCall()) return null;
        List<CompanionStateMachine.SimSlotFact> sims = simsSupplier == null ? Collections.emptyList() : simsSupplier.get();
        if (voiceReadySupplier == null || !voiceReadySupplier.getAsBoolean()) return null;
        CompanionStateMachine.SimSlotFact ringingSim = resolveUniqueRingingSim(sims, subStateLookup);
        if (ringingSim == null) return null;
        String effectiveCaller = (observedSubId <= 0 || observedSubId == ringingSim.subId) ? caller : "";
        String callId = "plcall-" + UUID.randomUUID().toString().replace("-", "").substring(0, 16);
        String incomingEventId = "in-pl-" + UUID.randomUUID().toString().replace("-", "").substring(0, 16);
        voiceController.recordIncomingRinging(
            callId, incomingEventId, ringingSim.subId, ringingSim.canonicalIccid, effectiveCaller);
        return buildIncomingCallEvent(callId, incomingEventId, ringingSim.canonicalIccid, effectiveCaller, nowMs);
    }

    private static JSONObject buildIncomingCallEvent(String callId, String incomingEventId, String cardId,
                                                     String caller, long observedAtMs) {
        JSONObject ev = new JSONObject();
        try {
            ev.put("kind", "incoming_call");
            ev.put("call_id", callId);
            ev.put("incoming_event_id", incomingEventId);
            ev.put("card_id", cardId);
            ev.put("caller", caller == null ? "" : caller);
            ev.put("observed_at_ms", observedAtMs);
            return ev;
        } catch (JSONException ignored) {
            return null;
        }
    }

    private final BroadcastReceiver inboundSmsReceiver = new BroadcastReceiver() {
        @Override
        public void onReceive(Context ctx, Intent intent) {
            if (intent == null) return;
            try {
                SmsMessage[] msgs = Telephony.Sms.Intents.getMessagesFromIntent(intent);
                if (msgs == null || msgs.length == 0) return;
                int subId = extractSubscriptionId(intent, stateMachine.snapshot().sims);
                String sender = msgs[0].getOriginatingAddress();
                long ts = msgs[0].getTimestampMillis();
                StringBuilder body = new StringBuilder();
                for (SmsMessage m : msgs) {
                    if (m != null && m.getMessageBody() != null) body.append(m.getMessageBody());
                }
                JSONObject ev = smsController.attributeInboundSms(
                    subId, sender, body.toString(), ts > 0 ? ts : System.currentTimeMillis(), "", "pdu");
                ev.put("kind", "inbound_sms");
                emitEvent(ev);
            } catch (Exception ignored) {}
        }
    };

    public PrivilegedBridge(Context context, int ownerUid, UiAutomation uiAutomation,
                            CompanionStateMachine.PrivilegeProbe probe) {
        HostInstrumentation.ensureHiddenApiExemptions();
        this.context = context;
        this.ownerUid = ownerUid;
        this.uiAutomation = uiAutomation;
        this.smsWorkerThread = new HandlerThread("mdd-pl-sms");
        this.smsWorkerThread.start();
        this.smsWorkerHandler = new Handler(this.smsWorkerThread.getLooper());
        this.stateMachine.onPrivilegedAttached(probe);
        String pkg = context != null ? context.getPackageName() : "";
        this.oemSmsAdvisor = OemSmsPermissionAdvisor.forContext(
            context,
            pkg.isEmpty() ? null : () -> execShellCommand("cmd appops get " + pkg));
        refreshOemSmsAdvice();
        probeInitialAudioCapabilities();

        this.smsController = new CompanionSmsController(new CompanionSmsController.SmsBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() {
                return probeActiveSubscriptions();
            }
            @Override public CompanionSmsController.DispatchOutcome dispatchMultipartSms(
                    int subId, String operationId, String recipient, String body) {
                return dispatchMultipartSmsInternal(subId, operationId, recipient, body);
            }
            @Override public void cleanupExpiredReceivers(long nowMs) {
                cleanupExpiredReceiptReceiversLocked(nowMs);
            }
        }, System::currentTimeMillis);

        this.voiceController = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() {
                return probeActiveSubscriptions();
            }
            @Override public boolean hasPhoneAccountHandle(int subId) {
                return resolvePhoneAccountHandle(subId) != null;
            }
            @Override public boolean isEmergencyNumber(String number) {
                try {
                    TelephonyManager tm = context.getSystemService(TelephonyManager.class);
                    return tm != null && tm.isEmergencyNumber(number);
                } catch (Throwable ignored) {
                    return false;
                }
            }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() {
                return queryTelecomCallState();
            }
            @Override public CompanionVoiceController.TelecomCallState queryCallStateForSub(int subId) {
                return PrivilegedBridge.this.queryCallStateForSub(subId);
            }
            @Override public boolean hasOtherNonIdleSubscription(int excludedSubId) {
                return PrivilegedBridge.this.hasOtherNonIdleSubscription(excludedSubId);
            }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() {
                return false;
            }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                String strategy = stateMachine.snapshot().voiceStrategy;
                boolean tinymixConfirmed = currentCallTinymixConfirmed;
                CompanionCallAudio audio = new CompanionCallAudio(context, PrivilegedBridge.this::dumpAudioPolicy,
                    new CompanionCallAudio.Callbacks() {
                        @Override public void onDownlinkFrame(byte[] pcm640) {
                            voiceController.onCapturedDownlinkPcm16k(pcm640);
                        }
                        @Override public void onStrategyVerified(String verifiedStrategy, String status, String detail) {
                            stateMachine.recordStrategyProbeUpdate(verifiedStrategy, status, detail);
                        }
                        @Override public void onUplinkUnavailable(String reason) {
                            stateMachine.updateAudioCapabilities(true, false, true);
                            CompanionStateMachine.Snapshot snap = stateMachine.snapshot();
                            JSONObject ev = new JSONObject();
                            try {
                                ev.put("kind", "audio_capability_changed");
                                ev.put("downlink_ready", true);
                                ev.put("uplink_ready", false);
                                ev.put("blocking_reason", reason);
                                ev.put("voice_strategy", snap.voiceStrategy);
                                JSONArray probes = new JSONArray();
                                for (UplinkAudioStrategy.ProbeRecord p : snap.voiceStrategyProbes) {
                                    if (p != null) probes.put(p.toJson());
                                }
                                ev.put("voice_strategy_probes", probes);
                            } catch (JSONException ignored) {}
                            emitEvent(ev);
                        }
                        @Override public void onFatalError(String reason) {
                            voiceController.onClientDisconnected(reason);
                        }
                    }, strategy, tinymixConfirmed);
                activeAudio = audio;
                return audio.start();
            }
            @Override public void stopCallAudio() {
                currentCallTinymixConfirmed = false;
                CompanionCallAudio a = activeAudio;
                activeAudio = null;
                if (a != null) a.stop();
            }
            @Override public void pushUplinkPcm16k(byte[] pcm640) {
                CompanionCallAudio a = activeAudio;
                if (a != null) a.offerUplinkFrame(pcm640);
            }
            @Override public boolean placeCall(int subId, String number) {
                try {
                    TelecomManager telecom = context.getSystemService(TelecomManager.class);
                    PhoneAccountHandle handle = resolvePhoneAccountHandle(subId);
                    if (telecom == null || handle == null) return false;
                    Bundle extras = new Bundle();
                    extras.putParcelable(TelecomManager.EXTRA_PHONE_ACCOUNT_HANDLE, handle);
                    telecom.placeCall(Uri.fromParts("tel", number, null), extras);
                    return true;
                } catch (Throwable ignored) {
                    return false;
                }
            }
            @Override public boolean acceptRingingCall() {
                try {
                    TelecomManager telecom = context.getSystemService(TelecomManager.class);
                    if (telecom == null) return false;
                    @SuppressWarnings("deprecation")
                    boolean ok = true;
                    telecom.acceptRingingCall();
                    return ok;
                } catch (Throwable ignored) {
                    return false;
                }
            }
            @Override public boolean endCall() {
                try {
                    TelecomManager telecom = context.getSystemService(TelecomManager.class);
                    if (telecom == null) return false;
                    @SuppressWarnings("deprecation")
                    boolean ended = telecom.endCall();
                    return ended;
                } catch (Throwable ignored) {
                    return false;
                }
            }
            @Override public void emitVoiceEvent(JSONObject event) {
                emitEvent(event);
            }
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {
                IPrivilegedEvents sink = events;
                if (sink == null) return;
                try { sink.onDownlinkPcm16k(callId, pcm640); } catch (RemoteException ignored) {}
            }
        }, stateMachine, System::currentTimeMillis);

        this.esimBridge = new CompanionEsimBridge(
            new CompanionEsimBridge.AndroidTelephonyEsimBackend(context),
            System::currentTimeMillis,
            new CompanionEsimBridge.CallBusyChecker() {
                @Override public boolean hasActiveLeasedCall() {
                    return voiceController.hasActiveLeasedCall()
                        || voiceController.isQuarantined()
                        || queryTelecomCallState() != CompanionVoiceController.TelecomCallState.IDLE;
                }
                @Override public boolean isCallBusyForSlot(int slotIndex, int subId) {
                    if (hasActiveLeasedCall()) return true;
                    return subId > 0
                        && queryCallStateForSub(subId) != CompanionVoiceController.TelecomCallState.IDLE;
                }
            },
            this::onEsimBarrierChanged);

        // Autonomous 1 s watchdog inside :privileged so lease expiry, quarantine, and eSIM sessions
        // self-heal even if :app freezes or its Binder dies!
        watchdog.scheduleWithFixedDelay(() -> {
            try {
                if (!voiceController.hasActiveLeasedCall() && !voiceController.hasPendingIncomingRinging()) {
                    boolean anyRinging = queryTelecomCallState() == CompanionVoiceController.TelecomCallState.RINGING;
                    if (!anyRinging) {
                        for (CompanionStateMachine.SimSlotFact sim : stateMachine.snapshot().sims) {
                            if (sim != null && sim.subId > 0
                                    && queryCallStateForSub(sim.subId) == CompanionVoiceController.TelecomCallState.RINGING) {
                                anyRinging = true;
                                break;
                            }
                        }
                    }
                    if (anyRinging) {
                        handleObservedPhoneState(-1, TelephonyManager.CALL_STATE_RINGING, "");
                    }
                }
                voiceController.evaluateWatchdogTick();
                smsController.purgeExpired();
                esimBridge.reapExpired();
                if (watchdogTickCounter.incrementAndGet() % 3 == 0 && receiversRegistered) {
                    smsWorkerHandler.post(this::pollNewInboundContentSms);
                }
            } catch (Throwable ignored) {}
        }, 1_000L, 1_000L, TimeUnit.MILLISECONDS);
    }

    @Override
    public boolean onTransact(int code, Parcel data, Parcel reply, int flags) throws RemoteException {
        if (Binder.getCallingUid() != ownerUid) {
            throw new SecurityException("Only same-UID CompanionService may invoke PrivilegedBridge");
        }
        return super.onTransact(code, data, reply, flags);
    }

    @Override
    public synchronized void initialize(IPrivilegedEvents callback) {
        long ident = Binder.clearCallingIdentity();
        try {
            this.events = callback;
            if (!receiversRegistered) {
                IntentFilter filter = new IntentFilter(Telephony.Sms.Intents.SMS_RECEIVED_ACTION);
                filter.addAction(ACTION_OPPO_SMS);
                filter.setPriority(IntentFilter.SYSTEM_HIGH_PRIORITY);
                IntentFilter phoneFilter = new IntentFilter(TelephonyManager.ACTION_PHONE_STATE_CHANGED);
                if (Build.VERSION.SDK_INT >= 33) {
                    context.registerReceiver(inboundSmsReceiver, filter, Context.RECEIVER_EXPORTED);
                    context.registerReceiver(phoneStateReceiver, phoneFilter, Context.RECEIVER_EXPORTED);
                } else {
                    context.registerReceiver(inboundSmsReceiver, filter);
                    context.registerReceiver(phoneStateReceiver, phoneFilter);
                }
                receiversRegistered = true;
            }
            synchronized (smsCursorLock) {
                if (lastObservedSmsRowId < 0L) {
                    seedInitialMaxSmsRowIdLocked();
                }
                if (smsContentObserver == null) {
                    ContentObserver observer = new ContentObserver(smsWorkerHandler) {
                        @Override
                        public void onChange(boolean selfChange) {
                            pollNewInboundContentSms();
                        }

                        @Override
                        public void onChange(boolean selfChange, Uri uri) {
                            pollNewInboundContentSms();
                        }
                    };
                    try {
                        context.getContentResolver().registerContentObserver(
                            Telephony.Sms.CONTENT_URI, true, observer);
                        smsContentObserver = observer;
                    } catch (Throwable ignored) {}
                }
            }
            probeActiveSubscriptions();
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
    }

    @Override
    public String executeJson(String requestJson) {
        long ident = Binder.clearCallingIdentity();
        try {
            JSONObject req = new JSONObject(requestJson == null ? "{}" : requestJson);
            String op = req.optString("op").trim();
            JSONObject args = req.optJSONObject("args");
            if (args == null) args = new JSONObject();

            switch (op) {
                case "status": {
                    if (!audioCapabilitiesProbed) {
                        probeInitialAudioCapabilities();
                    }
                    probeActiveSubscriptions();
                    return stateMachine.snapshot().toJson().toString();
                }
                case "send_sms":
                    return smsController.sendSms(args).toString();
                case "reconcile_inbound_sms":
                    return reconcileContentSms(args.optLong("since_ms", 0L), args.optInt("limit", 50)).toString();
                case "configure_voice": {
                    boolean enabled = args.optBoolean("single_sim_dedicated_voice_enabled", false);
                    String requestedCompat = normalizeVoiceCompatMode(args.optString("voice_compat_mode", voiceCompatMode));
                    boolean reprobe = args.optBoolean("reprobe_audio", false) || !requestedCompat.equals(voiceCompatMode);
                    voiceCompatMode = requestedCompat;
                    JSONObject res = voiceController.configureVoice(enabled);
                    if (reprobe) {
                        probeInitialAudioCapabilities(true);
                    }
                    try {
                        res.put("voice_compat_mode", voiceCompatMode);
                        res.put("uplink_ready", stateMachine.snapshot().uplinkReady);
                        res.put("voice_strategy", stateMachine.snapshot().voiceStrategy);
                    } catch (JSONException ignored) {}
                    try {
                        JSONObject statusEv = stateMachine.snapshot().toJson();
                        statusEv.put("kind", "status_changed");
                        emitEvent(statusEv);
                    } catch (JSONException ignored) {}
                    return res.toString();
                }
                case "prepare_voice":
                    currentCallTinymixConfirmed = args.optBoolean("tinymix_confirmed", false);
                    return voiceController.prepareVoiceCall(args).toString();
                case "dial_voice":
                    return voiceController.dialVoiceCall(args).toString();
                case "answer_voice":
                    return voiceController.answerVoiceCall(args).toString();
                case "reject_voice":
                    return voiceController.rejectVoiceCall(args).toString();
                case "renew_lease":
                    return voiceController.renewVoiceLease(
                        args.optString("call_id"), args.optLong("renewal_seq", 0L), args.optInt("lease_ttl_seconds", 15)).toString();
                case "hangup_voice":
                    return voiceController.hangupVoiceCall(args.optString("call_id"), args.optString("reason")).toString();
                case "probe_idle":
                    return voiceController.probeVoiceIdle(args.optString("call_id")).toString();
                case "esim":
                    return esimBridge.execute(args).toString();
                default:
                    // Strictly reject any unknown or deferred op (e.g. switch_profile / airplane mode).
                    return new JSONObject().put("accepted", false).put("error_code", "unsupported_operation").toString();
            }
        } catch (Exception ex) {
            try {
                return new JSONObject().put("accepted", false).put("error_code", "bridge_error")
                    .put("reason", ex.getMessage() == null ? "error" : ex.getMessage()).toString();
            } catch (JSONException ignored) {
                return "{\"accepted\":false,\"error_code\":\"bridge_error\"}";
            }
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
    }

    @Override
    public void pushUplinkPcm16k(String callId, byte[] pcm640) {
        long ident = Binder.clearCallingIdentity();
        try {
            voiceController.pushUplinkPcm16k(callId, pcm640);
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
    }

    @Override
    public void onClientDisconnected(String reason) {
        long ident = Binder.clearCallingIdentity();
        try {
            voiceController.onClientDisconnected(reason);
            esimBridge.closeAll(reason);
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
    }

    @Override
    public void destroy() {
        long ident = Binder.clearCallingIdentity();
        try {
            voiceController.onClientDisconnected("companion_destroyed");
            esimBridge.closeAll("companion_destroyed");
            watchdog.shutdownNow();
            if (receiversRegistered) {
                try { context.unregisterReceiver(inboundSmsReceiver); } catch (Exception ignored) {}
                try { context.unregisterReceiver(phoneStateReceiver); } catch (Exception ignored) {}
                receiversRegistered = false;
            }
            synchronized (smsCursorLock) {
                ContentObserver obs = smsContentObserver;
                smsContentObserver = null;
                if (obs != null) {
                    try { context.getContentResolver().unregisterContentObserver(obs); } catch (Exception ignored) {}
                }
            }
            unregisterAllPerSubListeners();
            cleanupAllReceiptReceivers();
            smsWorkerThread.quitSafely();
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
        android.os.Process.killProcess(android.os.Process.myPid());
    }

    private void onEsimBarrierChanged() {
        probeActiveSubscriptions();
        try {
            JSONObject ev = stateMachine.snapshot().toJson();
            ev.put("kind", "status_changed");
            emitEvent(ev);
        } catch (JSONException ignored) {}
    }

    private synchronized List<CompanionStateMachine.SimSlotFact> probeActiveSubscriptions() {
        List<CompanionStateMachine.SimSlotFact> pass1 = new ArrayList<>();
        try {
            SubscriptionManager sm = context.getSystemService(SubscriptionManager.class);
            if (sm == null) {
                stateMachine.onTelephonyProbed(pass1);
                refreshOemSmsAdvice();
                syncPerSubscriptionListeners(pass1);
                return pass1;
            }
            List<SubscriptionInfo> active = sm.getActiveSubscriptionInfoList();
            if (active != null) {
                for (SubscriptionInfo info : active) {
                    if (info == null || info.getSimSlotIndex() < 0 || info.getSubscriptionId() <= 0) continue;
                    int subId = info.getSubscriptionId();
                    int slotIndex = info.getSimSlotIndex();
                    long gen = subGenerations.computeIfAbsent(subId, k -> generationSeq.getAndIncrement());
                    String rtId = subRuntimeIds.computeIfAbsent(subId,
                        k -> "android-pl-" + subId + "-" + UUID.randomUUID().toString().replace("-", "").substring(0, 8));
                    String rawIccid = info.getIccId() == null ? "" : info.getIccId().trim();
                    String msisdn = readMsisdnSafe(sm, info);
                    CharSequence dn = info.getDisplayName();
                    CharSequence cn = info.getCarrierName();
                    // SubscriptionInfo.getIccId() on Android derives from UICC EF_ICCID (BCD padded when 19 digits + F).
                    boolean bcdProven = rawIccid.length() == 20 && (rawIccid.endsWith("F") || rawIccid.endsWith("f"));
                    boolean slotBusy = esimBridge != null && esimBridge.isSlotBarrierActive(slotIndex);
                    pass1.add(new CompanionStateMachine.SimSlotFact(
                        subId, slotIndex, gen, rawIccid, bcdProven,
                        msisdn, dn == null ? "" : dn.toString(), cn == null ? "" : cn.toString(),
                        rtId, processGeneration + "-g" + gen, true, slotBusy));
                }
            }
        } catch (Throwable ignored) {}

        List<CompanionStateMachine.SimSlotFact> out = new ArrayList<>(pass1.size());
        for (CompanionStateMachine.SimSlotFact s : pass1) {
            boolean callAcctReady = s.iccidValid && resolvePhoneAccountHandle(s.subId, pass1) != null;
            out.add(new CompanionStateMachine.SimSlotFact(
                s.subId, s.slotIndex, s.subGeneration, s.rawIccid, s.bcdProven,
                s.msisdn, s.displayName, s.carrierName, s.runtimeId, s.runtimeGeneration,
                callAcctReady, s.slotEsimBusy));
        }
        stateMachine.onTelephonyProbed(out);
        refreshOemSmsAdvice();
        syncPerSubscriptionListeners(out);
        return out;
    }

    private void refreshOemSmsAdvice() {
        try {
            if (oemSmsAdvisor != null) {
                stateMachine.setOemSmsAdvice(oemSmsAdvisor.inspect());
            }
        } catch (Throwable ignored) {
        }
    }

    private void syncPerSubscriptionListeners(List<CompanionStateMachine.SimSlotFact> sims) {
        if (!receiversRegistered || context == null) return;
        Set<Integer> desired = new HashSet<>();
        if (sims != null) {
            for (CompanionStateMachine.SimSlotFact sim : sims) {
                if (sim != null && sim.slotIndex >= 0 && sim.subId > 0) {
                    desired.add(sim.subId);
                }
            }
        }
        synchronized (syncedListenerSubIds) {
            if (syncedListenerSubIds.equals(desired)) return;
            syncedListenerSubIds.clear();
            syncedListenerSubIds.addAll(desired);
        }
        final Set<Integer> targetSubs = new HashSet<>(desired);
        try {
            Looper mainLooper = Looper.getMainLooper();
            if (mainLooper == null) return;
            new Handler(mainLooper).post(() -> {
                long hIdent = Binder.clearCallingIdentity();
                try {
                    TelephonyManager tm = context.getSystemService(TelephonyManager.class);
                    if (tm == null || !receiversRegistered) return;
                    synchronized (subPhoneStateListeners) {
                        @SuppressWarnings("deprecation")
                        Iterator<Map.Entry<Integer, android.telephony.PhoneStateListener>> it =
                            subPhoneStateListeners.entrySet().iterator();
                        while (it.hasNext()) {
                            Map.Entry<Integer, android.telephony.PhoneStateListener> entry = it.next();
                            if (!targetSubs.contains(entry.getKey())) {
                                try {
                                    @SuppressWarnings("deprecation")
                                    int none = android.telephony.PhoneStateListener.LISTEN_NONE;
                                    tm.createForSubscriptionId(entry.getKey()).listen(entry.getValue(), none);
                                } catch (Throwable ignored) {}
                                observedSubCallStates.remove(entry.getKey());
                                it.remove();
                            }
                        }
                        for (int subId : targetSubs) {
                            if (subPhoneStateListeners.containsKey(subId)) continue;
                            final int boundSubId = subId;
                            @SuppressWarnings("deprecation")
                            android.telephony.PhoneStateListener listener = new android.telephony.PhoneStateListener() {
                                @Override
                                public void onCallStateChanged(int state, String phoneNumber) {
                                    observedSubCallStates.put(boundSubId, mapCallState(state));
                                    handleObservedPhoneState(boundSubId, state, phoneNumber);
                                }
                            };
                            try {
                                @SuppressWarnings("deprecation")
                                int eventsMask = android.telephony.PhoneStateListener.LISTEN_CALL_STATE;
                                tm.createForSubscriptionId(boundSubId).listen(listener, eventsMask);
                                subPhoneStateListeners.put(boundSubId, listener);
                            } catch (Throwable ignored) {}
                        }
                    }
                } catch (Throwable ignored) {
                } finally {
                    Binder.restoreCallingIdentity(hIdent);
                }
            });
        } catch (Throwable ignored) {}
    }

    private void unregisterAllPerSubListeners() {
        synchronized (syncedListenerSubIds) {
            syncedListenerSubIds.clear();
        }
        observedSubCallStates.clear();
        synchronized (subPhoneStateListeners) {
            if (subPhoneStateListeners.isEmpty()) return;
            try {
                TelephonyManager tm = context == null ? null : context.getSystemService(TelephonyManager.class);
                if (tm != null) {
                    @SuppressWarnings("deprecation")
                    int none = android.telephony.PhoneStateListener.LISTEN_NONE;
                    for (Map.Entry<Integer, android.telephony.PhoneStateListener> entry : subPhoneStateListeners.entrySet()) {
                        try {
                            tm.createForSubscriptionId(entry.getKey()).listen(entry.getValue(), none);
                        } catch (Throwable ignored) {}
                    }
                }
            } catch (Throwable ignored) {}
            subPhoneStateListeners.clear();
        }
    }

    private String readMsisdnSafe(SubscriptionManager sm, SubscriptionInfo info) {
        if (Build.VERSION.SDK_INT >= 33) {
            try {
                String n = sm.getPhoneNumber(info.getSubscriptionId());
                if (n != null && !n.trim().isEmpty()) return n.trim();
            } catch (Throwable ignored) {}
        }
        try {
            @SuppressWarnings("deprecation")
            String stored = info.getNumber();
            if (stored != null && !stored.trim().isEmpty()) return stored.trim();
        } catch (Throwable ignored) {}
        return "";
    }

    private CompanionSmsController.DispatchOutcome dispatchMultipartSmsInternal(
            int subId, String operationId, String recipient, String body) {
        SmsManager sms;
        if (Build.VERSION.SDK_INT >= 31) {
            SmsManager base = context.getSystemService(SmsManager.class);
            if (base == null) {
                return new CompanionSmsController.DispatchOutcome(false, 1, 0, false, false,
                    "failed", "sms_manager_unavailable", "SmsManager unavailable");
            }
            sms = base.createForSubscriptionId(subId);
        } else {
            @SuppressWarnings("deprecation")
            SmsManager legacy = SmsManager.getSmsManagerForSubscriptionId(subId);
            sms = legacy;
        }
        if (sms == null) {
            return new CompanionSmsController.DispatchOutcome(false, 1, 0, false, false,
                "failed", "sms_manager_unavailable", "SmsManager unavailable");
        }
        ArrayList<String> parts = sms.divideMessage(body);
        if (parts == null || parts.isEmpty()) {
            return new CompanionSmsController.DispatchOutcome(false, 0, 0, false, false,
                "failed", "empty_sms_body", "Message body empty");
        }
        int totalParts = parts.size();
        CountDownLatch sentLatch = new CountDownLatch(totalParts);
        AtomicIntegerArray partResults = new AtomicIntegerArray(totalParts);
        for (int i = 0; i < totalParts; i++) {
            partResults.set(i, Integer.MIN_VALUE);
        }
        AtomicBoolean waitFinished = new AtomicBoolean(false);

        ArrayList<PendingIntent> sentIntents = new ArrayList<>(totalParts);
        ArrayList<PendingIntent> deliveredIntents = new ArrayList<>(totalParts);
        for (int i = 0; i < totalParts; i++) {
            sentIntents.add(registerReceiptIntent(
                ACTION_SMS_SENT, subId, operationId, i, totalParts, sentLatch, partResults, waitFinished));
            deliveredIntents.add(registerReceiptIntent(
                ACTION_SMS_DELIVERED, subId, operationId, i, totalParts, null, null, null));
        }
        try {
            sms.sendMultipartTextMessage(recipient, null, parts, sentIntents, deliveredIntents);
        } catch (RuntimeException ex) {
            waitFinished.set(true);
            throw ex;
        }
        boolean completed;
        if (Looper.myLooper() == smsWorkerHandler.getLooper()) {
            completed = false;
        } else {
            try {
                completed = sentLatch.await(DEFAULT_SMS_SENT_AWAIT_MS, TimeUnit.MILLISECONDS);
            } catch (InterruptedException ie) {
                Thread.currentThread().interrupt();
                completed = false;
            }
        }
        waitFinished.set(true);
        int[] snapshot = new int[totalParts];
        for (int i = 0; i < totalParts; i++) {
            snapshot[i] = partResults.get(i);
        }
        CompanionSmsController.DispatchOutcome outcome = resolveMultipartSentOutcome(totalParts, snapshot, completed);
        if (oemSmsAdvisor != null) {
            if (outcome.accepted) {
                oemSmsAdvisor.recordSmsSentOk();
                refreshOemSmsAdvice();
            } else if ("sms_sent_ack_timeout".equals(outcome.errorCode) && outcome.possiblyDispatched) {
                oemSmsAdvisor.recordSmsSentAckTimeout();
                refreshOemSmsAdvice();
                try {
                    JSONObject statusEv = stateMachine.snapshot().toJson();
                    statusEv.put("kind", "status_changed");
                    emitEvent(statusEv);
                } catch (JSONException ignored) {}
            }
        }
        return outcome;
    }

    static CompanionSmsController.DispatchOutcome resolveMultipartSentOutcome(
            int totalParts, int[] resultCodes, boolean completedWithinTimeout) {
        if (totalParts <= 0) {
            return new CompanionSmsController.DispatchOutcome(false, 0, 0, false, false,
                "failed", "empty_sms_body", "Message body empty");
        }
        int okParts = 0;
        int failedParts = 0;
        int firstErrorCode = Integer.MIN_VALUE;
        int len = resultCodes == null ? 0 : Math.min(totalParts, resultCodes.length);
        for (int i = 0; i < len; i++) {
            int code = resultCodes[i];
            if (code == Integer.MIN_VALUE) continue;
            if (code == Activity.RESULT_OK) {
                okParts++;
            } else {
                failedParts++;
                if (firstErrorCode == Integer.MIN_VALUE) {
                    firstErrorCode = code;
                }
            }
        }
        if (okParts == totalParts) {
            return new CompanionSmsController.DispatchOutcome(true, totalParts, totalParts, false, false,
                "submitted", "", "");
        }
        if (failedParts == totalParts && okParts == 0) {
            String codeTag = firstErrorCode < 0
                ? ("neg" + Math.abs((long) firstErrorCode))
                : String.valueOf(firstErrorCode);
            return new CompanionSmsController.DispatchOutcome(false, totalParts, 0, false, false,
                "failed", "sms_sent_failed_" + codeTag, "SMS send rejected (" + firstErrorCode + ")");
        }
        if (okParts > 0 && okParts < totalParts) {
            return new CompanionSmsController.DispatchOutcome(false, totalParts, okParts, true, true,
                "delivery_unknown",
                failedParts > 0 ? "sms_multipart_partial_failure" : "sms_sent_ack_timeout",
                "Multipart SMS partially acknowledged");
        }
        return new CompanionSmsController.DispatchOutcome(false, totalParts, 0, false, true,
            "delivery_unknown", "sms_sent_ack_timeout", "Timed out awaiting SMS_SENT confirmation");
    }

    static JSONObject buildSmsDeliveryUpdateJson(String actionPrefix, int subId, String opId,
                                                 int part, int total, int resultCode) {
        boolean sentPhase = ACTION_SMS_SENT.equals(actionPrefix);
        JSONObject ev = new JSONObject();
        try {
            ev.put("kind", "sms_delivery_update");
            ev.put("sub_id", subId);
            ev.put("operation_id", opId == null ? "" : opId);
            ev.put("part_index", part);
            ev.put("parts_total", total);
            ev.put("phase", sentPhase ? "sent" : "delivered");
            ev.put("ok", resultCode == Activity.RESULT_OK);
            ev.put("result_code", resultCode);
        } catch (JSONException ignored) {}
        return ev;
    }

    private synchronized PendingIntent registerReceiptIntent(String actionPrefix, int subId,
                                                             String opId, int part, int total,
                                                             CountDownLatch sentLatch,
                                                             AtomicIntegerArray partResults,
                                                             AtomicBoolean waitFinished) {
        String key = actionPrefix + ":" + opId + ":" + part;
        String uniqueAction = actionPrefix + "." + Math.abs(key.hashCode()) + "." + part;
        BroadcastReceiver receiver = new BroadcastReceiver() {
            @Override
            public void onReceive(Context ctx, Intent intent) {
                int code = getResultCode();
                if (partResults != null && part >= 0 && part < partResults.length()) {
                    partResults.set(part, code);
                }
                if (sentLatch != null) {
                    sentLatch.countDown();
                }
                if (ACTION_SMS_SENT.equals(actionPrefix) && code == Activity.RESULT_OK && oemSmsAdvisor != null) {
                    oemSmsAdvisor.recordSmsSentOk();
                    refreshOemSmsAdvice();
                }
                if (waitFinished == null || waitFinished.get()) {
                    emitEvent(buildSmsDeliveryUpdateJson(actionPrefix, subId, opId, part, total, code));
                }
                unregisterReceiptKey(key);
            }
        };
        IntentFilter filter = new IntentFilter(uniqueAction);
        if (Build.VERSION.SDK_INT >= 33) {
            context.registerReceiver(receiver, filter, null, smsWorkerHandler, Context.RECEIVER_NOT_EXPORTED);
        } else {
            context.registerReceiver(receiver, filter, null, smsWorkerHandler);
        }
        activeReceiptReceivers.put(key, receiver);
        pendingReceiptReceivers.put(key, System.currentTimeMillis());

        Intent explicit = new Intent(uniqueAction).setPackage(context.getPackageName());
        int flags = PendingIntent.FLAG_ONE_SHOT | PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE;
        return PendingIntent.getBroadcast(context, key.hashCode(), explicit, flags);
    }

    private synchronized void unregisterReceiptKey(String key) {
        BroadcastReceiver r = activeReceiptReceivers.remove(key);
        pendingReceiptReceivers.remove(key);
        if (r != null) {
            try { context.unregisterReceiver(r); } catch (Exception ignored) {}
        }
    }

    private synchronized void cleanupExpiredReceiptReceiversLocked(long nowMs) {
        Iterator<Map.Entry<String, Long>> it = pendingReceiptReceivers.entrySet().iterator();
        while (it.hasNext()) {
            Map.Entry<String, Long> e = it.next();
            if (nowMs - e.getValue() >= CompanionSmsController.RECEIPT_TTL_MS) {
                BroadcastReceiver r = activeReceiptReceivers.remove(e.getKey());
                it.remove();
                if (r != null) {
                    try { context.unregisterReceiver(r); } catch (Exception ignored) {}
                }
            }
        }
    }

    private synchronized void cleanupAllReceiptReceivers() {
        for (BroadcastReceiver r : activeReceiptReceivers.values()) {
            try { context.unregisterReceiver(r); } catch (Exception ignored) {}
        }
        activeReceiptReceivers.clear();
        pendingReceiptReceivers.clear();
    }

    private void seedInitialMaxSmsRowIdLocked() {
        long maxId = 0L;
        try (Cursor c = context.getContentResolver().query(
                Telephony.Sms.CONTENT_URI, new String[]{"_id"}, null, null, "_id DESC")) {
            if (c != null && c.moveToFirst()) {
                maxId = Math.max(0L, c.getLong(0));
            }
        } catch (Throwable ignored) {}
        lastObservedSmsRowId = maxId;
    }

    static long resolveEffectiveSmsTimestampMs(long dateMs, long dateSentMs, long nowMs) {
        if (dateSentMs > 0L && dateMs > 0L && Math.abs(dateMs - dateSentMs) <= 600_000L) {
            return dateSentMs;
        }
        return dateMs > 0L ? dateMs : nowMs;
    }

    static final long INITIAL_EMPTY_CURSOR_LOOKBACK_MS = 15L * 60L * 1000L;

    static String[] buildSafeInboundSelection(long lastObservedRowId, long nowMs) {
        if (lastObservedRowId > 0L) {
            return new String[]{"_id > ?", String.valueOf(lastObservedRowId)};
        }
        // If startup saw an empty cursor (e.g. READ_SMS was temporarily blocked), bound the first
        // catch-up query to recent messages so years of historical SMS are never flooded to Core.
        long floorMs = Math.max(0L, nowMs - INITIAL_EMPTY_CURSOR_LOOKBACK_MS);
        return new String[]{"_id > 0 AND date >= ?", String.valueOf(floorMs)};
    }

    private void pollNewInboundContentSms() {
        long ident = Binder.clearCallingIdentity();
        List<JSONObject> eventsToEmit = new ArrayList<>();
        try {
            synchronized (smsCursorLock) {
                if (lastObservedSmsRowId < 0L) return;
                String[] sel = buildSafeInboundSelection(lastObservedSmsRowId, System.currentTimeMillis());
                String selection = sel[0];
                String[] selectionArgs = new String[]{sel[1]};
                boolean queried = false;
                try (Cursor c = context.getContentResolver().query(
                        Telephony.Sms.Inbox.CONTENT_URI,
                        new String[]{"_id", "address", "body", "date", "date_sent", "sub_id"},
                        selection, selectionArgs, "_id ASC")) {
                    queried = true;
                    collectInboundSmsRowsLocked(c, true, eventsToEmit);
                } catch (Throwable ignored) {}
                if (!queried) {
                    try (Cursor c = context.getContentResolver().query(
                            Telephony.Sms.Inbox.CONTENT_URI,
                            new String[]{"_id", "address", "body", "date", "sub_id"},
                            selection, selectionArgs, "_id ASC")) {
                        collectInboundSmsRowsLocked(c, false, eventsToEmit);
                    } catch (Throwable ignored) {}
                }
            }
            for (JSONObject ev : eventsToEmit) {
                emitEvent(ev);
            }
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
    }

    private void collectInboundSmsRowsLocked(Cursor c, boolean hasDateSent, List<JSONObject> out) {
        if (c == null) return;
        int subCol = hasDateSent ? 5 : 4;
        while (c.moveToNext()) {
            long rowId = c.getLong(0);
            if (rowId > lastObservedSmsRowId) {
                lastObservedSmsRowId = rowId;
            }
            String addr = c.getString(1);
            String body = c.getString(2);
            long dateMs = c.isNull(3) ? 0L : c.getLong(3);
            long dateSentMs = (hasDateSent && !c.isNull(4)) ? c.getLong(4) : 0L;
            int subId = c.isNull(subCol) ? -1 : c.getInt(subCol);
            long effectiveTs = resolveEffectiveSmsTimestampMs(dateMs, dateSentMs, System.currentTimeMillis());
            JSONObject ev = smsController.attributeInboundSms(subId, addr, body, effectiveTs, "", "content_sms");
            try {
                ev.put("kind", "inbound_sms");
            } catch (JSONException ignored) {}
            out.add(ev);
        }
    }

    private JSONObject reconcileContentSms(long sinceMs, int limit) {
        JSONArray rows = new JSONArray();
        int cap = Math.max(1, Math.min(200, limit));
        String selection = sinceMs > 0L ? "date >= ?" : null;
        String[] selectionArgs = sinceMs > 0L ? new String[]{String.valueOf(sinceMs)} : null;
        boolean queried = false;
        try (Cursor c = context.getContentResolver().query(
                Telephony.Sms.Inbox.CONTENT_URI,
                new String[]{"address", "body", "date", "date_sent", "sub_id"},
                selection, selectionArgs, "date DESC")) {
            queried = true;
            if (c != null) {
                while (c.moveToNext() && rows.length() < cap) {
                    String addr = c.getString(0);
                    String body = c.getString(1);
                    long dateMs = c.isNull(2) ? 0L : c.getLong(2);
                    long dateSentMs = c.isNull(3) ? 0L : c.getLong(3);
                    int subId = c.isNull(4) ? -1 : c.getInt(4);
                    long effectiveTs = resolveEffectiveSmsTimestampMs(dateMs, dateSentMs, System.currentTimeMillis());
                    rows.put(smsController.attributeInboundSms(subId, addr, body, effectiveTs, "", "content_sms"));
                }
            }
        } catch (Throwable ignored) {}
        if (!queried) {
            try (Cursor c = context.getContentResolver().query(
                    Telephony.Sms.Inbox.CONTENT_URI,
                    new String[]{"address", "body", "date", "sub_id"},
                    selection, selectionArgs, "date DESC")) {
                if (c != null) {
                    while (c.moveToNext() && rows.length() < cap) {
                        String addr = c.getString(0);
                        String body = c.getString(1);
                        long dateMs = c.isNull(2) ? 0L : c.getLong(2);
                        int subId = c.isNull(3) ? -1 : c.getInt(3);
                        long effectiveTs = resolveEffectiveSmsTimestampMs(dateMs, 0L, System.currentTimeMillis());
                        rows.put(smsController.attributeInboundSms(subId, addr, body, effectiveTs, "", "content_sms"));
                    }
                }
            } catch (Throwable ignored) {}
        }
        JSONObject resp = new JSONObject();
        try {
            resp.put("ok", true);
            resp.put("messages", rows);
        } catch (JSONException ignored) {}
        return resp;
    }

    private static String normalizeVoiceCompatMode(String raw) {
        if (raw == null) return "auto";
        String s = raw.trim();
        if ("nonroot_voice_tx".equals(s) || "root_tinymix_uplink".equals(s) || "root_runtime_bind_policy".equals(s)) {
            return s;
        }
        return "auto";
    }

    private synchronized void probeInitialAudioCapabilities() {
        probeInitialAudioCapabilities(false);
    }

    private synchronized void probeInitialAudioCapabilities(boolean force) {
        if (audioCapabilitiesProbed && !force) return;
        CompanionStateMachine.Snapshot snap = stateMachine.snapshot();
        if (!snap.captureAudioOutputReady) {
            audioCapabilitiesProbed = true;
            return;
        }
        List<UplinkAudioStrategy.TelephonyDeviceDesc> txDescs = Collections.emptyList();
        boolean audioManagerPresent = false;
        try {
            AudioManager am = context.getSystemService(AudioManager.class);
            if (am != null) {
                audioManagerPresent = true;
                txDescs = UplinkAudioStrategy.toDeviceDescs(UplinkAudioStrategy.enumerateTelephonyOutputs(am));
            }
        } catch (Throwable ignored) {}
        String dump = dumpAudioPolicy();
        String xml = readVendorAudioPolicyXml();
        UplinkAudioStrategy.StartupProbeResult probeResult =
            UplinkAudioStrategy.probePassiveStartup(txDescs, dump, xml);
        boolean effectiveUplinkReady = probeResult.uplinkReady;
        String effectiveStrategy = probeResult.selectedStrategy;
        List<UplinkAudioStrategy.ProbeRecord> effectiveProbes = new ArrayList<>(probeResult.probes);
        String mode = voiceCompatMode;
        if (!effectiveUplinkReady) {
            if ("nonroot_voice_tx".equals(mode) && !txDescs.isEmpty()) {
                effectiveUplinkReady = true;
                effectiveStrategy = UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION;
                effectiveProbes.add(new UplinkAudioStrategy.ProbeRecord(
                    UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION,
                    UplinkAudioStrategy.STATUS_REQUIRES_IN_CALL_VERIFICATION,
                    "User opt-in experimental voice_tx_communication enabled (requires in-call speech verification)"));
            } else if ("root_tinymix_uplink".equals(mode)) {
                effectiveUplinkReady = true;
                effectiveStrategy = UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA;
                effectiveProbes.add(new UplinkAudioStrategy.ProbeRecord(
                    UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA,
                    UplinkAudioStrategy.STATUS_REQUIRES_IN_CALL_VERIFICATION,
                    "User opt-in Root tinymix runtime uplink enabled (requires host tinymix confirmation & manual check)"));
            }
        }
        this.stateMachine.updateAudioCapabilities(
            true,
            effectiveUplinkReady,
            !effectiveUplinkReady,
            effectiveStrategy,
            effectiveProbes);
        if (audioManagerPresent && (uiAutomation == null || !dump.isEmpty())) {
            audioCapabilitiesProbed = true;
        }
    }

    private static String readVendorAudioPolicyXml() {
        String[] candidates = new String[]{
            "/vendor/etc/audio/audio_policy_configuration.xml",
            "/vendor/etc/audio_policy_configuration.xml",
            "/odm/etc/audio_policy_configuration.xml"
        };
        for (String path : candidates) {
            try (BufferedReader br = new BufferedReader(new InputStreamReader(
                    new FileInputStream(path), StandardCharsets.UTF_8))) {
                StringBuilder sb = new StringBuilder();
                String line;
                int total = 0;
                while ((line = br.readLine()) != null) {
                    sb.append(line).append('\n');
                    total += line.length();
                    if (total > 262_144) break;
                }
                if (sb.length() > 0) return sb.toString();
            } catch (Throwable ignored) {}
        }
        return "";
    }

    static boolean hasIncallMusicProfile(String dump) {
        if (dump == null || dump.isEmpty()) return false;
        UplinkAudioStrategy.PolicyInspection policy = UplinkAudioStrategy.inspectPolicy(dump, "");
        if (policy.foundTelephonyTxRoute) {
            return policy.hasTelephonyTxIncallRoute;
        }
        return UplinkAudioStrategy.hasIncallFlagOrKeywordLegacy(dump);
    }

    static CompanionStateMachine.SimSlotFact resolveUniqueRingingSim(
            List<CompanionStateMachine.SimSlotFact> sims,
            IntFunction<CompanionVoiceController.TelecomCallState> subStateLookup) {
        if (sims == null || sims.isEmpty() || subStateLookup == null) return null;
        CompanionStateMachine.SimSlotFact ringingSim = null;
        int ringingCount = 0;
        int otherNonIdleCount = 0;
        for (CompanionStateMachine.SimSlotFact sim : sims) {
            if (sim == null || sim.slotIndex < 0 || sim.subId <= 0) continue;
            CompanionVoiceController.TelecomCallState st = subStateLookup.apply(sim.subId);
            if (st == CompanionVoiceController.TelecomCallState.RINGING) {
                ringingCount++;
                ringingSim = sim;
            } else if (st != null && st != CompanionVoiceController.TelecomCallState.IDLE) {
                otherNonIdleCount++;
            }
        }
        if (ringingCount != 1 || otherNonIdleCount > 0 || ringingSim == null) {
            return null;
        }
        if (!ringingSim.iccidValid || !ringingSim.callAccountReady || ringingSim.slotEsimBusy) {
            return null;
        }
        return ringingSim;
    }

    static final class PhoneAccountCandidate<T> {
        final T handle;
        final String id;
        final int api31SubId;
        final int legacyReflectedSubId;

        PhoneAccountCandidate(T handle, String id, int api31SubId, int legacyReflectedSubId) {
            this.handle = handle;
            this.id = id == null ? "" : id.trim();
            this.api31SubId = api31SubId;
            this.legacyReflectedSubId = legacyReflectedSubId;
        }
    }

    static <T> T matchPhoneAccountHandle(int sdkInt, int subId,
                                         List<CompanionStateMachine.SimSlotFact> sims,
                                         List<PhoneAccountCandidate<T>> candidates) {
        if (subId <= 0 || candidates == null || candidates.isEmpty()) return null;

        int validActiveSimCount = 0;
        CompanionStateMachine.SimSlotFact simForSub = null;
        if (sims != null) {
            for (CompanionStateMachine.SimSlotFact s : sims) {
                if (s == null || s.slotIndex < 0 || s.subId <= 0) continue;
                if (s.iccidValid) validActiveSimCount++;
                if (s.subId == subId) simForSub = s;
            }
        }

        // 1. API 31+: TelephonyManager.getSubscriptionId(PhoneAccountHandle)
        if (sdkInt >= 31) {
            for (PhoneAccountCandidate<T> c : candidates) {
                if (c != null && c.api31SubId == subId) return c.handle;
            }
        }

        // 2a. API 29-30 (and fallback): reflection TelephonyManager.getSubIdForPhoneAccount(PhoneAccount)
        for (PhoneAccountCandidate<T> c : candidates) {
            if (c != null && c.legacyReflectedSubId == subId) return c.handle;
        }

        // 2b. Exact string match on PhoneAccountHandle.getId()
        String subStr = String.valueOf(subId);
        for (PhoneAccountCandidate<T> c : candidates) {
            if (c != null && subStr.equals(c.id)) return c.handle;
        }

        // 2c. Normalized ICCID match against SimSlotFact for subId
        if (simForSub != null && simForSub.iccidValid && !simForSub.canonicalIccid.isEmpty()) {
            String targetIccid = simForSub.canonicalIccid;
            for (PhoneAccountCandidate<T> c : candidates) {
                if (c == null || c.id.isEmpty()) continue;
                CompanionIccidValidator.Result norm = CompanionIccidValidator.normalize(c.id, true);
                if ((norm.valid && targetIccid.equals(norm.canonicalIccid)) || c.id.contains(targetIccid)) {
                    return c.handle;
                }
            }
        }

        // 3. Fail-closed single-SIM fallback: ONLY when active valid SIM count == 1!
        if (candidates.size() == 1 && validActiveSimCount == 1
                && simForSub != null && simForSub.iccidValid) {
            PhoneAccountCandidate<T> sole = candidates.get(0);
            return sole == null ? null : sole.handle;
        }
        return null;
    }

    private PhoneAccountHandle resolvePhoneAccountHandle(int subId) {
        return resolvePhoneAccountHandle(subId, stateMachine.snapshot().sims);
    }

    private PhoneAccountHandle resolvePhoneAccountHandle(int subId, List<CompanionStateMachine.SimSlotFact> sims) {
        try {
            TelecomManager telecom = context.getSystemService(TelecomManager.class);
            TelephonyManager tm = context.getSystemService(TelephonyManager.class);
            if (telecom == null || tm == null) return null;
            List<PhoneAccountHandle> accounts = telecom.getCallCapablePhoneAccounts();
            if (accounts == null || accounts.isEmpty()) return null;

            List<PhoneAccountCandidate<PhoneAccountHandle>> candidates = new ArrayList<>(accounts.size());
            for (PhoneAccountHandle h : accounts) {
                if (h == null) continue;
                int api31Sub = -1;
                if (Build.VERSION.SDK_INT >= 31) {
                    try {
                        api31Sub = tm.getSubscriptionId(h);
                    } catch (Throwable ignored) {}
                }
                int legacySub = readLegacySubIdForPhoneAccount(tm, telecom, h);
                candidates.add(new PhoneAccountCandidate<>(h, h.getId(), api31Sub, legacySub));
            }
            return matchPhoneAccountHandle(Build.VERSION.SDK_INT, subId, sims, candidates);
        } catch (Throwable ignored) {}
        return null;
    }

    private static int readLegacySubIdForPhoneAccount(TelephonyManager tm, TelecomManager telecom, PhoneAccountHandle h) {
        try {
            PhoneAccount pa = telecom.getPhoneAccount(h);
            if (pa == null) return -1;
            Method m;
            try {
                m = TelephonyManager.class.getMethod("getSubIdForPhoneAccount", PhoneAccount.class);
            } catch (NoSuchMethodException ignored) {
                m = TelephonyManager.class.getDeclaredMethod("getSubIdForPhoneAccount", PhoneAccount.class);
            }
            m.setAccessible(true);
            Object res = m.invoke(tm, pa);
            if (res instanceof Integer) return (Integer) res;
        } catch (Throwable ignored) {}
        return -1;
    }

    private CompanionVoiceController.TelecomCallState queryCallStateForSub(int subId) {
        if (subId <= 0) return queryTelecomCallState();
        try {
            TelephonyManager tm = context.getSystemService(TelephonyManager.class);
            if (tm == null) {
                CompanionVoiceController.TelecomCallState obs = observedSubCallStates.get(subId);
                return obs != null ? obs : CompanionVoiceController.TelecomCallState.IDLE;
            }
            if (Build.VERSION.SDK_INT >= 31) {
                try {
                    TelephonyManager subTm = tm.createForSubscriptionId(subId);
                    if (subTm != null) {
                        return mapCallState(subTm.getCallStateForSubscription());
                    }
                } catch (Throwable ignored) {}
            }
            // API 29-30 reflection fallback: TelephonyManager.getCallState(int subId)
            try {
                Method m;
                try {
                    m = TelephonyManager.class.getMethod("getCallState", int.class);
                } catch (NoSuchMethodException ignored) {
                    m = TelephonyManager.class.getDeclaredMethod("getCallState", int.class);
                }
                m.setAccessible(true);
                Object res = m.invoke(tm, subId);
                if (res instanceof Integer) {
                    return mapCallState((Integer) res);
                }
            } catch (Throwable ignored) {}

            CompanionVoiceController.TelecomCallState obs = observedSubCallStates.get(subId);
            if (obs != null) return obs;

            // Allow device-global 0-arg getCallState() fallback ONLY when active valid SIM count <= 1 (CV-H1/LOW-2).
            if (countValidActiveSims(stateMachine.snapshot().sims) <= 1) {
                TelephonyManager subTm = tm.createForSubscriptionId(subId);
                if (subTm != null) {
                    @SuppressWarnings("deprecation")
                    int st = subTm.getCallState();
                    return mapCallState(st);
                }
            }
        } catch (Throwable ignored) {}
        return CompanionVoiceController.TelecomCallState.IDLE;
    }

    private static int countValidActiveSims(List<CompanionStateMachine.SimSlotFact> sims) {
        if (sims == null) return 0;
        int count = 0;
        for (CompanionStateMachine.SimSlotFact s : sims) {
            if (s != null && s.iccidValid && s.slotIndex >= 0 && s.subId > 0) count++;
        }
        return count;
    }

    private boolean hasOtherNonIdleSubscription(int excludedSubId) {
        List<CompanionStateMachine.SimSlotFact> sims = stateMachine.snapshot().sims;
        if (sims == null || sims.isEmpty()) {
            sims = probeActiveSubscriptions();
        }
        if (sims != null) {
            for (CompanionStateMachine.SimSlotFact sim : sims) {
                if (sim == null || sim.slotIndex < 0 || sim.subId <= 0 || sim.subId == excludedSubId) continue;
                if (queryCallStateForSub(sim.subId) != CompanionVoiceController.TelecomCallState.IDLE) {
                    return true;
                }
            }
        }
        return false;
    }

    private CompanionVoiceController.TelecomCallState queryTelecomCallState() {
        try {
            TelephonyManager tm = context.getSystemService(TelephonyManager.class);
            if (tm == null) return CompanionVoiceController.TelecomCallState.IDLE;
            @SuppressWarnings("deprecation")
            int st = tm.getCallState();
            return mapCallState(st);
        } catch (Throwable ignored) {
            return CompanionVoiceController.TelecomCallState.IDLE;
        }
    }

    private static CompanionVoiceController.TelecomCallState mapCallState(int st) {
        if (st == TelephonyManager.CALL_STATE_RINGING) return CompanionVoiceController.TelecomCallState.RINGING;
        if (st == TelephonyManager.CALL_STATE_OFFHOOK) return CompanionVoiceController.TelecomCallState.OFFHOOK;
        return CompanionVoiceController.TelecomCallState.IDLE;
    }

    private String dumpAudioPolicy() {
        return execShellCommand("dumpsys media.audio_policy");
    }

    private String execShellCommand(String command) {
        if (uiAutomation == null || command == null || command.trim().isEmpty()) return "";
        try (ParcelFileDescriptor pfd = uiAutomation.executeShellCommand(command);
             BufferedReader br = new BufferedReader(new InputStreamReader(
                 new FileInputStream(pfd.getFileDescriptor()), StandardCharsets.UTF_8))) {
            StringBuilder sb = new StringBuilder();
            String line;
            while ((line = br.readLine()) != null) sb.append(line).append('\n');
            return sb.toString();
        } catch (Throwable ignored) {
            return "";
        }
    }

    static int extractSubscriptionId(Intent intent, List<CompanionStateMachine.SimSlotFact> sims) {
        if (intent == null) return -1;
        int subId = intent.getIntExtra("subscription", -1);
        if (subId <= 0) subId = intent.getIntExtra("android.telephony.extra.SUBSCRIPTION_INDEX", -1);
        if (subId <= 0) subId = intent.getIntExtra("sub_id", -1);
        if (subId > 0) return subId;

        int slotIndex = intent.getIntExtra("slot", -1);
        if (slotIndex < 0) slotIndex = intent.getIntExtra("android.telephony.extra.SLOT_INDEX", -1);
        if (slotIndex < 0) slotIndex = intent.getIntExtra("phone", -1);
        if (slotIndex < 0) slotIndex = intent.getIntExtra("simId", -1);
        if (slotIndex < 0) slotIndex = intent.getIntExtra("slot_id", -1);
        if (slotIndex >= 0 && sims != null) {
            for (CompanionStateMachine.SimSlotFact sim : sims) {
                if (sim != null && sim.slotIndex == slotIndex && sim.subId > 0) {
                    return sim.subId;
                }
            }
        }
        return -1;
    }

    private void emitEvent(JSONObject ev) {
        IPrivilegedEvents sink = events;
        if (sink == null || ev == null) return;
        try { sink.onEvent(ev.toString()); } catch (RemoteException ignored) {}
    }
}
