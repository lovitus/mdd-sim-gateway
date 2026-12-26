package com.lovitus.mddagent.phonelink;

import android.annotation.SuppressLint;
import android.app.Activity;
import android.app.PendingIntent;
import android.app.UiAutomation;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.database.Cursor;
import android.media.AudioDeviceInfo;
import android.media.AudioManager;
import android.net.Uri;
import android.os.Binder;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.os.Parcel;
import android.os.ParcelFileDescriptor;
import android.os.RemoteException;
import android.provider.Telephony;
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
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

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
    private static final String ACTION_OPPO_SMS = "android.provider.Telephony.OPPO_SPEECH_SMS_RECEIVED";

    private final Context context;
    private final int ownerUid;
    private final UiAutomation uiAutomation;
    private final CompanionStateMachine stateMachine = new CompanionStateMachine();
    private final CompanionSmsController smsController;
    private final CompanionVoiceController voiceController;
    private final ScheduledExecutorService watchdog = Executors.newSingleThreadScheduledExecutor();
    private final Map<Integer, Long> subGenerations = new LinkedHashMap<>();
    private final Map<Integer, String> subRuntimeIds = new LinkedHashMap<>();
    private final Map<String, Long> pendingReceiptReceivers = new LinkedHashMap<>();
    private final Map<String, BroadcastReceiver> activeReceiptReceivers = new LinkedHashMap<>();
    private final AtomicLong generationSeq = new AtomicLong(1L);
    private final String processGeneration = "pl-" + UUID.randomUUID().toString().replace("-", "").substring(0, 12);

    private volatile IPrivilegedEvents events;
    private volatile CompanionCallAudio activeAudio;
    private volatile boolean receiversRegistered;
    private volatile boolean phoneStateListenerRegistered;
    @SuppressWarnings("deprecation")
    private volatile android.telephony.PhoneStateListener phoneStateListener;
    private volatile boolean audioCapabilitiesProbed;

    private final BroadcastReceiver phoneStateReceiver = new BroadcastReceiver() {
        @Override
        public void onReceive(Context ctx, Intent intent) {
            if (intent == null || !TelephonyManager.ACTION_PHONE_STATE_CHANGED.equals(intent.getAction())) return;
            try {
                String stateStr = intent.getStringExtra(TelephonyManager.EXTRA_STATE);
                if (TelephonyManager.EXTRA_STATE_RINGING.equals(stateStr)) {
                    @SuppressWarnings("deprecation")
                    String rawCaller = intent.getStringExtra(TelephonyManager.EXTRA_INCOMING_NUMBER);
                    handleObservedPhoneState(TelephonyManager.CALL_STATE_RINGING, rawCaller);
                } else if (TelephonyManager.EXTRA_STATE_OFFHOOK.equals(stateStr)) {
                    handleObservedPhoneState(TelephonyManager.CALL_STATE_OFFHOOK, "");
                } else if (TelephonyManager.EXTRA_STATE_IDLE.equals(stateStr)) {
                    handleObservedPhoneState(TelephonyManager.CALL_STATE_IDLE, "");
                }
            } catch (Exception ignored) {}
        }
    };

    void handleObservedPhoneState(int state, String rawNumber) {
        JSONObject outgoingEvent = null;
        synchronized (voiceController) {
            try {
                if (state == TelephonyManager.CALL_STATE_RINGING) {
                    if (voiceController.hasActiveLeasedCall()) return;
                    String caller = rawNumber == null ? "" : rawNumber.trim();
                    if (voiceController.hasPendingIncomingRinging()) {
                        if (!caller.isEmpty() && voiceController.pendingIncomingCaller().isEmpty()) {
                            CompanionVoiceController.PendingIncoming enriched =
                                voiceController.enrichPendingIncomingCaller(caller);
                            if (enriched != null) {
                                outgoingEvent = buildIncomingCallEvent(enriched.callId, enriched.incomingEventId,
                                    enriched.canonicalIccid, enriched.caller, System.currentTimeMillis());
                            }
                        }
                    } else {
                        List<CompanionStateMachine.SimSlotFact> sims = probeActiveSubscriptions();
                        if (!stateMachine.snapshot().voiceReady) return;
                        CompanionStateMachine.SimSlotFact soleSim = findSoleActiveValidSim(sims);
                        if (soleSim == null) return;
                        String callId = "plcall-" + UUID.randomUUID().toString().replace("-", "").substring(0, 16);
                        String incomingEventId = "in-pl-" + UUID.randomUUID().toString().replace("-", "").substring(0, 16);
                        long now = System.currentTimeMillis();
                        voiceController.recordIncomingRinging(callId, incomingEventId, soleSim.subId, soleSim.canonicalIccid, caller);
                        outgoingEvent = buildIncomingCallEvent(callId, incomingEventId, soleSim.canonicalIccid, caller, now);
                    }
                } else if (state == TelephonyManager.CALL_STATE_OFFHOOK) {
                    voiceController.onObservedTelecomState(CompanionVoiceController.TelecomCallState.OFFHOOK);
                } else if (state == TelephonyManager.CALL_STATE_IDLE) {
                    voiceController.onObservedTelecomState(CompanionVoiceController.TelecomCallState.IDLE);
                }
            } catch (Exception ignored) {}
        }
        if (outgoingEvent != null) {
            emitEvent(outgoingEvent);
        }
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
                int subId = extractSubscriptionId(intent);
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
        this.context = context;
        this.ownerUid = ownerUid;
        this.uiAutomation = uiAutomation;
        this.stateMachine.onPrivilegedAttached(probe);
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
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() {
                return false;
            }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                CompanionCallAudio audio = new CompanionCallAudio(context, PrivilegedBridge.this::dumpAudioPolicy,
                    new CompanionCallAudio.Callbacks() {
                        @Override public void onDownlinkFrame(byte[] pcm640) {
                            voiceController.onCapturedDownlinkPcm16k(pcm640);
                        }
                        @Override public void onUplinkUnavailable(String reason) {
                            stateMachine.updateAudioCapabilities(true, false, true);
                            JSONObject ev = new JSONObject();
                            try {
                                ev.put("kind", "audio_capability_changed");
                                ev.put("downlink_ready", true);
                                ev.put("uplink_ready", false);
                                ev.put("blocking_reason", reason);
                            } catch (JSONException ignored) {}
                            emitEvent(ev);
                        }
                        @Override public void onFatalError(String reason) {
                            voiceController.onClientDisconnected(reason);
                        }
                    });
                activeAudio = audio;
                return audio.start();
            }
            @Override public void stopCallAudio() {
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

        // Autonomous 1 s watchdog inside :privileged so lease expiry & quarantine self-heal
        // even if :app freezes or its Binder dies!
        watchdog.scheduleWithFixedDelay(() -> {
            try {
                if (queryTelecomCallState() == CompanionVoiceController.TelecomCallState.RINGING
                        && !voiceController.hasActiveLeasedCall()
                        && !voiceController.hasPendingIncomingRinging()) {
                    handleObservedPhoneState(TelephonyManager.CALL_STATE_RINGING, "");
                }
                voiceController.evaluateWatchdogTick();
                smsController.purgeExpired();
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
            if (!phoneStateListenerRegistered) {
                phoneStateListenerRegistered = true;
                new Handler(Looper.getMainLooper()).post(() -> {
                    long hIdent = Binder.clearCallingIdentity();
                    try {
                        TelephonyManager tm = context.getSystemService(TelephonyManager.class);
                        if (tm == null || !receiversRegistered) return;
                        @SuppressWarnings("deprecation")
                        android.telephony.PhoneStateListener listener = new android.telephony.PhoneStateListener() {
                            @Override
                            public void onCallStateChanged(int state, String phoneNumber) {
                                handleObservedPhoneState(state, phoneNumber);
                            }
                        };
                        phoneStateListener = listener;
                        tm.listen(listener, android.telephony.PhoneStateListener.LISTEN_CALL_STATE);
                    } catch (Throwable ignored) {
                    } finally {
                        Binder.restoreCallingIdentity(hIdent);
                    }
                });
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
                case "configure_voice":
                    return voiceController.configureVoice(args.optBoolean("single_sim_dedicated_voice_enabled", false)).toString();
                case "prepare_voice":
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
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
    }

    @Override
    public void destroy() {
        long ident = Binder.clearCallingIdentity();
        try {
            voiceController.onClientDisconnected("companion_destroyed");
            watchdog.shutdownNow();
            if (receiversRegistered) {
                try { context.unregisterReceiver(inboundSmsReceiver); } catch (Exception ignored) {}
                try { context.unregisterReceiver(phoneStateReceiver); } catch (Exception ignored) {}
                receiversRegistered = false;
            }
            @SuppressWarnings("deprecation")
            android.telephony.PhoneStateListener psl = phoneStateListener;
            phoneStateListener = null;
            phoneStateListenerRegistered = false;
            if (psl != null) {
                try {
                    TelephonyManager tm = context.getSystemService(TelephonyManager.class);
                    if (tm != null) tm.listen(psl, android.telephony.PhoneStateListener.LISTEN_NONE);
                } catch (Throwable ignored) {}
            }
            cleanupAllReceiptReceivers();
        } finally {
            Binder.restoreCallingIdentity(ident);
        }
        android.os.Process.killProcess(android.os.Process.myPid());
    }

    private synchronized List<CompanionStateMachine.SimSlotFact> probeActiveSubscriptions() {
        List<CompanionStateMachine.SimSlotFact> out = new ArrayList<>();
        try {
            SubscriptionManager sm = context.getSystemService(SubscriptionManager.class);
            if (sm == null) {
                stateMachine.onTelephonyProbed(out);
                return out;
            }
            List<SubscriptionInfo> active = sm.getActiveSubscriptionInfoList();
            if (active != null) {
                for (SubscriptionInfo info : active) {
                    if (info == null || info.getSimSlotIndex() < 0 || info.getSubscriptionId() <= 0) continue;
                    int subId = info.getSubscriptionId();
                    long gen = subGenerations.computeIfAbsent(subId, k -> generationSeq.getAndIncrement());
                    String rtId = subRuntimeIds.computeIfAbsent(subId,
                        k -> "android-pl-" + subId + "-" + UUID.randomUUID().toString().replace("-", "").substring(0, 8));
                    String rawIccid = info.getIccId() == null ? "" : info.getIccId().trim();
                    String msisdn = readMsisdnSafe(sm, info);
                    CharSequence dn = info.getDisplayName();
                    CharSequence cn = info.getCarrierName();
                    // SubscriptionInfo.getIccId() on Android derives from UICC EF_ICCID (BCD padded when 19 digits + F).
                    boolean bcdProven = rawIccid.length() == 20 && (rawIccid.endsWith("F") || rawIccid.endsWith("f"));
                    out.add(new CompanionStateMachine.SimSlotFact(
                        subId, info.getSimSlotIndex(), gen, rawIccid, bcdProven,
                        msisdn, dn == null ? "" : dn.toString(), cn == null ? "" : cn.toString(),
                        rtId, processGeneration + "-g" + gen));
                }
            }
        } catch (Throwable ignored) {}
        stateMachine.onTelephonyProbed(out);
        return out;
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
        SmsManager base = context.getSystemService(SmsManager.class);
        if (base == null) {
            return new CompanionSmsController.DispatchOutcome(false, 1, 0, false, false,
                "failed", "sms_manager_unavailable", "SmsManager unavailable");
        }
        SmsManager sms = base.createForSubscriptionId(subId);
        ArrayList<String> parts = sms.divideMessage(body);
        if (parts == null || parts.isEmpty()) {
            return new CompanionSmsController.DispatchOutcome(false, 0, 0, false, false,
                "failed", "empty_sms_body", "Message body empty");
        }
        ArrayList<PendingIntent> sentIntents = new ArrayList<>(parts.size());
        ArrayList<PendingIntent> deliveredIntents = new ArrayList<>(parts.size());
        for (int i = 0; i < parts.size(); i++) {
            sentIntents.add(registerReceiptIntent(ACTION_SMS_SENT, subId, operationId, i, parts.size()));
            deliveredIntents.add(registerReceiptIntent(ACTION_SMS_DELIVERED, subId, operationId, i, parts.size()));
        }
        sms.sendMultipartTextMessage(recipient, null, parts, sentIntents, deliveredIntents);
        return new CompanionSmsController.DispatchOutcome(true, parts.size(), parts.size(), false, true,
            "submitted", "", "");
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
                                                             String opId, int part, int total) {
        String key = actionPrefix + ":" + opId + ":" + part;
        String uniqueAction = actionPrefix + "." + Math.abs(key.hashCode()) + "." + part;
        BroadcastReceiver receiver = new BroadcastReceiver() {
            @Override
            public void onReceive(Context ctx, Intent intent) {
                int code = getResultCode();
                emitEvent(buildSmsDeliveryUpdateJson(actionPrefix, subId, opId, part, total, code));
                unregisterReceiptKey(key);
            }
        };
        IntentFilter filter = new IntentFilter(uniqueAction);
        if (Build.VERSION.SDK_INT >= 33) {
            context.registerReceiver(receiver, filter, Context.RECEIVER_NOT_EXPORTED);
        } else {
            context.registerReceiver(receiver, filter);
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

    private JSONObject reconcileContentSms(long sinceMs, int limit) {
        JSONArray rows = new JSONArray();
        int cap = Math.max(1, Math.min(200, limit));
        String[] projection = new String[]{"address", "body", "date", "sub_id"};
        String selection = sinceMs > 0L ? "date >= ?" : null;
        String[] selectionArgs = sinceMs > 0L ? new String[]{String.valueOf(sinceMs)} : null;
        try (Cursor c = context.getContentResolver().query(
                Telephony.Sms.Inbox.CONTENT_URI, projection, selection, selectionArgs, "date DESC")) {
            if (c != null) {
                while (c.moveToNext() && rows.length() < cap) {
                    String addr = c.getString(0);
                    String body = c.getString(1);
                    long dateMs = c.getLong(2);
                    int subId = c.isNull(3) ? -1 : c.getInt(3);
                    rows.put(smsController.attributeInboundSms(subId, addr, body, dateMs, "", "content_sms"));
                }
            }
        } catch (Throwable ignored) {}
        JSONObject resp = new JSONObject();
        try {
            resp.put("ok", true);
            resp.put("messages", rows);
        } catch (JSONException ignored) {}
        return resp;
    }

    private synchronized void probeInitialAudioCapabilities() {
        if (audioCapabilitiesProbed) return;
        CompanionStateMachine.Snapshot snap = stateMachine.snapshot();
        if (!snap.captureAudioOutputReady) {
            audioCapabilitiesProbed = true;
            return;
        }
        boolean hasTx = false;
        boolean audioManagerPresent = false;
        try {
            AudioManager am = context.getSystemService(AudioManager.class);
            if (am != null) {
                audioManagerPresent = true;
                AudioDeviceInfo[] outputs = am.getDevices(AudioManager.GET_DEVICES_OUTPUTS);
                if (outputs != null) {
                    for (AudioDeviceInfo d : outputs) {
                        if (d != null && d.getType() == AudioDeviceInfo.TYPE_TELEPHONY) {
                            hasTx = true;
                            break;
                        }
                    }
                }
            }
        } catch (Throwable ignored) {}
        String dump = dumpAudioPolicy();
        boolean hasIncallProfile = hasIncallMusicProfile(dump);
        boolean uplinkOk = hasTx && hasIncallProfile;
        this.stateMachine.updateAudioCapabilities(true, uplinkOk, !uplinkOk);
        if (audioManagerPresent && (uiAutomation == null || !dump.isEmpty())) {
            audioCapabilitiesProbed = true;
        }
    }

    static boolean hasIncallMusicProfile(String dump) {
        if (dump == null || dump.isEmpty()) return false;
        if (dump.contains("AUDIO_OUTPUT_FLAG_INCALL_MUSIC")
                || dump.contains("0x80000000")
                || dump.contains("00010000")) {
            return true;
        }
        String lower = dump.toLowerCase(Locale.ROOT);
        return lower.contains("incall_music") || lower.contains("0x80000000");
    }

    private static CompanionStateMachine.SimSlotFact findSoleActiveValidSim(List<CompanionStateMachine.SimSlotFact> sims) {
        if (sims == null) return null;
        CompanionStateMachine.SimSlotFact sole = null;
        int valid = 0;
        for (CompanionStateMachine.SimSlotFact sim : sims) {
            if (sim == null || !sim.iccidValid || sim.slotIndex < 0 || sim.subId <= 0) continue;
            valid++;
            sole = sim;
        }
        return valid == 1 ? sole : null;
    }

    private PhoneAccountHandle resolvePhoneAccountHandle(int subId) {
        try {
            TelecomManager telecom = context.getSystemService(TelecomManager.class);
            TelephonyManager tm = context.getSystemService(TelephonyManager.class);
            if (telecom == null || tm == null) return null;
            List<PhoneAccountHandle> accounts = telecom.getCallCapablePhoneAccounts();
            if (accounts == null) return null;
            for (PhoneAccountHandle h : accounts) {
                if (h == null) continue;
                try {
                    if (tm.getSubscriptionId(h) == subId) return h;
                } catch (Throwable ignored) {}
            }
            for (PhoneAccountHandle h : accounts) {
                if (h == null) continue;
                String id = h.getId();
                if (id != null && id.equals(String.valueOf(subId))) return h;
            }
            if (accounts.size() == 1) return accounts.get(0);
        } catch (Throwable ignored) {}
        return null;
    }

    private CompanionVoiceController.TelecomCallState queryTelecomCallState() {
        try {
            TelephonyManager tm = context.getSystemService(TelephonyManager.class);
            if (tm == null) return CompanionVoiceController.TelecomCallState.IDLE;
            @SuppressWarnings("deprecation")
            int st = tm.getCallState();
            if (st == TelephonyManager.CALL_STATE_RINGING) return CompanionVoiceController.TelecomCallState.RINGING;
            if (st == TelephonyManager.CALL_STATE_OFFHOOK) return CompanionVoiceController.TelecomCallState.OFFHOOK;
            return CompanionVoiceController.TelecomCallState.IDLE;
        } catch (Throwable ignored) {
            return CompanionVoiceController.TelecomCallState.IDLE;
        }
    }

    private String dumpAudioPolicy() {
        if (uiAutomation == null) return "";
        try (ParcelFileDescriptor pfd = uiAutomation.executeShellCommand("dumpsys media.audio_policy");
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

    private static int extractSubscriptionId(Intent intent) {
        int subId = intent.getIntExtra("subscription", -1);
        if (subId <= 0) subId = intent.getIntExtra("android.telephony.extra.SUBSCRIPTION_INDEX", -1);
        if (subId <= 0) subId = intent.getIntExtra("sub_id", -1);
        return subId;
    }

    private void emitEvent(JSONObject ev) {
        IPrivilegedEvents sink = events;
        if (sink == null || ev == null) return;
        try { sink.onEvent(ev.toString()); } catch (RemoteException ignored) {}
    }
}
