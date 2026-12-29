package com.lovitus.mddagent.phonelink;

import android.app.Service;
import android.content.Intent;
import android.os.Binder;
import android.os.IBinder;
import android.os.Parcel;
import android.os.RemoteException;
import android.os.SystemClock;

import org.json.JSONException;
import org.json.JSONObject;

import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;

/**
 * Narrow double-gated AIDL façade exposed by {@code :phonelink-companion} to MDD {@code :app}.
 *
 * <p>Security &amp; lifecycle invariants:
 * <ul>
 *   <li>Bind-time access is gated by AMS via {@code android:permission="...BIND_PHONELINK_COMPANION"}
 *       ({@code protectionLevel="signature"}) and explicit {@link #ACTION_BIND_COMPANION} check in
 *       {@link #onBind}, and every IPC transaction enforces {@code Binder.getCallingUid()} against
 *       allowed MDD {@code :app} packages + signing certificate in {@code Stub.onTransact}.</li>
 *   <li>Registers {@link IBinder#linkToDeath} on BOTH the inner {@code :privileged} Binder
 *       (immediately notifying {@code :app} of {@code BINDER_DEAD}) AND the connected {@code :app}
 *       callback Binder (immediately notifying {@code :privileged} to physically hang up any
 *       MDD-leased cellular call!).</li>
 * </ul>
 */
public final class CompanionService extends Service {
    public static final String ACTION_BIND_COMPANION = "com.lovitus.mddagent.phonelink.ACTION_BIND_COMPANION";
    public static final String ACTION_COMPANION_REVIVE_HOST = "com.lovitus.mddagent.ACTION_COMPANION_REVIVE_HOST";
    public static final String PERM_BIND_COMPANION = "com.lovitus.mddagent.permission.BIND_PHONELINK_COMPANION";
    public static final String HOST_REVIVE_RECEIVER_CLASS = "com.lovitus.mddagent.CompanionReviveReceiver";
    static final long REVIVE_DELAY_MS = 5_000L;
    static final long REVIVE_COOLDOWN_MS = 30_000L;

    interface HostReviveSender {
        void sendReviveBroadcast(String targetPackage, String reason);
    }

    private volatile CallerVerifier verifier;
    private volatile IPrivilegedCore privilegedCore;
    private volatile IBinder privilegedRawBinder;
    private volatile IMddPhoneLinkCallback clientCallback;
    private volatile IBinder clientCallbackBinder;
    private volatile String lastAuthorizedClientPackage = "";
    private volatile boolean clientExplicitlyUnregistered;
    private volatile long lastReviveBroadcastElapsedMs = -REVIVE_COOLDOWN_MS;
    private final Object reviveLock = new Object();
    private ScheduledExecutorService reviveScheduler;
    private ScheduledFuture<?> pendingReviveTask;
    private volatile HostReviveSender reviveSender;
    private String cachedVoiceConfigJson;

    private final IBinder.DeathRecipient privilegedDeath = () -> {
        privilegedCore = null;
        privilegedRawBinder = null;
        BridgeProvider.privilegedBinder = null;
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedBinderDied(false);
        notifyClientStatus(sm.snapshot().toJson().toString());
    };

    private final IBinder.DeathRecipient clientDeath = () -> {
        clientCallback = null;
        clientCallbackBinder = null;
        IPrivilegedCore core = privilegedCore;
        if (core != null) {
            try { core.onClientDisconnected("app_binder_died"); } catch (RemoteException ignored) {}
        }
        maybeScheduleHostRevive("app_binder_died");
    };

    private final IPrivilegedEvents.Stub privilegedEvents = new IPrivilegedEvents.Stub() {
        @Override
        public void onEvent(String eventJson) {
            IMddPhoneLinkCallback cb = clientCallback;
            if (cb == null || eventJson == null) return;
            try {
                JSONObject ev = new JSONObject(eventJson);
                String kind = ev.optString("kind");
                if ("inbound_sms".equals(kind)) cb.onInboundSms(eventJson);
                else if ("sms_delivery_update".equals(kind)) cb.onSmsDeliveryUpdate(eventJson);
                else if ("status_changed".equals(kind)) cb.onStatusChanged(eventJson);
                else cb.onVoiceEvent(eventJson);
            } catch (Exception ignored) {}
        }

        @Override
        public void onDownlinkPcm16k(String callId, byte[] pcm640) {
            IMddPhoneLinkCallback cb = clientCallback;
            if (cb == null || pcm640 == null) return;
            try { cb.onDownlinkPcm16k(callId, pcm640); } catch (RemoteException ignored) {}
        }
    };

    private final IMddPhoneLinkCompanion.Stub facade = new IMddPhoneLinkCompanion.Stub() {
        @Override
        public boolean onTransact(int code, Parcel data, Parcel reply, int flags) throws RemoteException {
            CallerVerifier v = verifier;
            if (v == null) throw new SecurityException("Companion verifier uninitialized");
            v.enforceAllowedMddCaller(Binder.getCallingUid());
            return super.onTransact(code, data, reply, flags);
        }

        @Override
        public String getStatusJson() {
            return invokePrivileged("status", null);
        }

        @Override
        public void registerCallback(IMddPhoneLinkCallback callback) {
            unlinkClientDeath();
            clientCallback = callback;
            clientExplicitlyUnregistered = false;
            cancelPendingHostRevive();
            CallerVerifier v = verifier;
            if (v != null) {
                String pkg = v.resolveAllowedMddPackage(Binder.getCallingUid());
                if (!pkg.isEmpty()) {
                    lastAuthorizedClientPackage = pkg;
                }
            }
            if (callback != null) {
                IBinder b = callback.asBinder();
                clientCallbackBinder = b;
                try { b.linkToDeath(clientDeath, 0); } catch (RemoteException ignored) { clientDeath.binderDied(); }
            }
        }

        @Override
        public void unregisterCallback(IMddPhoneLinkCallback callback) {
            if (callback == null || clientCallback == null
                    || callback.asBinder() == clientCallback.asBinder()) {
                clientExplicitlyUnregistered = true;
                cancelPendingHostRevive();
                unlinkClientDeath();
                clientCallback = null;
            }
        }

        @Override
        public String sendSmsJson(String requestJson) {
            return invokePrivileged("send_sms", parseObj(requestJson));
        }

        @Override
        public String reconcileInboundSmsJson(long sinceTimestampMs, int limit) {
            JSONObject args = new JSONObject();
            try { args.put("since_ms", sinceTimestampMs); args.put("limit", limit); } catch (JSONException ignored) {}
            return invokePrivileged("reconcile_inbound_sms", args);
        }

        @Override
        public String configureVoiceJson(String configJson) {
            JSONObject parsed = parseObj(configJson);
            synchronized (CompanionService.this) {
                if (parsed != null && parsed.length() > 0) {
                    cachedVoiceConfigJson = parsed.toString();
                }
            }
            return invokePrivileged("configure_voice", parsed);
        }

        @Override
        public String prepareVoiceCallJson(String requestJson) {
            return invokePrivileged("prepare_voice", parseObj(requestJson));
        }

        @Override
        public String dialVoiceCallJson(String requestJson) {
            return invokePrivileged("dial_voice", parseObj(requestJson));
        }

        @Override
        public String answerVoiceCallJson(String requestJson) {
            return invokePrivileged("answer_voice", parseObj(requestJson));
        }

        @Override
        public String rejectVoiceCallJson(String requestJson) {
            return invokePrivileged("reject_voice", parseObj(requestJson));
        }

        @Override
        public String executeEsimJson(String requestJson) {
            return invokePrivileged("esim", parseObj(requestJson));
        }

        @Override
        public String renewVoiceLeaseJson(String callId, long renewalSeq, int leaseTtlSeconds) {
            JSONObject args = new JSONObject();
            try {
                args.put("call_id", callId == null ? "" : callId);
                args.put("renewal_seq", renewalSeq);
                args.put("lease_ttl_seconds", leaseTtlSeconds);
            } catch (JSONException ignored) {}
            return invokePrivileged("renew_lease", args);
        }

        @Override
        public String hangupVoiceCallJson(String callId, String reason) {
            JSONObject args = new JSONObject();
            try {
                args.put("call_id", callId == null ? "" : callId);
                args.put("reason", reason == null ? "" : reason);
            } catch (JSONException ignored) {}
            return invokePrivileged("hangup_voice", args);
        }

        @Override
        public String probeVoiceIdleJson(String callId) {
            JSONObject args = new JSONObject();
            try { args.put("call_id", callId == null ? "" : callId); } catch (JSONException ignored) {}
            return invokePrivileged("probe_idle", args);
        }

        @Override
        public void pushUplinkPcm16k(String callId, byte[] pcm640) {
            IPrivilegedCore core = privilegedCore;
            if (core == null || pcm640 == null) return;
            try { core.pushUplinkPcm16k(callId, pcm640); } catch (RemoteException ignored) {}
        }
    };

    @Override
    public void onCreate() {
        super.onCreate();
        verifier = CallerVerifier.forContext(this, BuildConfig.DEBUG);
        reviveSender = (targetPkg, reason) -> {
            if (targetPkg == null || targetPkg.isEmpty()) return;
            try {
                Intent revive = new Intent(ACTION_COMPANION_REVIVE_HOST);
                revive.setClassName(targetPkg, HOST_REVIVE_RECEIVER_CLASS);
                revive.putExtra("reason", reason == null ? "" : reason);
                sendBroadcast(revive, PERM_BIND_COMPANION);
            } catch (RuntimeException ignored) {
            }
        };
        BridgeProvider.attachListener = this::attachPrivileged;
        IBinder existing = BridgeProvider.privilegedBinder;
        if (existing != null && existing.isBinderAlive()) {
            attachPrivileged(existing, BridgeProvider.lastProbe);
        }
    }

    @Override
    public IBinder onBind(Intent intent) {
        // Bind-time access is enforced by AMS via android:permission="...BIND_PHONELINK_COMPANION"
        // (protectionLevel="signature"); verify explicit action here and enforce calling UID/package/cert
        // on every IPC inside IMddPhoneLinkCompanion.Stub.onTransact().
        if (verifier == null || intent == null || !ACTION_BIND_COMPANION.equals(intent.getAction())) {
            return null;
        }
        return facade;
    }

    @Override
    public boolean onUnbind(Intent intent) {
        boolean unexpected = !clientExplicitlyUnregistered && !lastAuthorizedClientPackage.isEmpty();
        unlinkClientDeath();
        clientCallback = null;
        IPrivilegedCore core = privilegedCore;
        if (core != null) {
            try { core.onClientDisconnected("app_unbound"); } catch (RemoteException ignored) {}
        }
        if (unexpected) {
            maybeScheduleHostRevive("app_unexpected_unbind");
        }
        return false;
    }

    @Override
    public void onDestroy() {
        BridgeProvider.attachListener = null;
        cancelPendingHostRevive();
        synchronized (reviveLock) {
            if (reviveScheduler != null) {
                reviveScheduler.shutdownNow();
                reviveScheduler = null;
            }
        }
        unlinkClientDeath();
        unlinkPrivilegedDeath();
        super.onDestroy();
    }

    void maybeScheduleHostRevive(String reason) {
        final String targetPkg = lastAuthorizedClientPackage;
        if (targetPkg == null || targetPkg.isEmpty() || clientExplicitlyUnregistered) return;
        synchronized (reviveLock) {
            if (pendingReviveTask != null && !pendingReviveTask.isDone()) return;
            if (reviveScheduler == null || reviveScheduler.isShutdown()) {
                reviveScheduler = Executors.newSingleThreadScheduledExecutor(r -> {
                    Thread t = new Thread(r, "mdd-companion-revive");
                    t.setDaemon(true);
                    return t;
                });
            }
            pendingReviveTask = reviveScheduler.schedule(() -> executeHostReviveIfNeeded(targetPkg, reason, SystemClock.elapsedRealtime()),
                REVIVE_DELAY_MS, TimeUnit.MILLISECONDS);
        }
    }

    boolean executeHostReviveIfNeeded(String targetPkg, String reason, long nowElapsedMs) {
        if (targetPkg == null || targetPkg.isEmpty()) return false;
        if (clientCallback != null || clientExplicitlyUnregistered) return false;
        if (nowElapsedMs - lastReviveBroadcastElapsedMs < REVIVE_COOLDOWN_MS) return false;
        lastReviveBroadcastElapsedMs = nowElapsedMs;
        HostReviveSender sender = reviveSender;
        if (sender == null) return false;
        sender.sendReviveBroadcast(targetPkg, reason);
        return true;
    }

    private void cancelPendingHostRevive() {
        synchronized (reviveLock) {
            if (pendingReviveTask != null) {
                pendingReviveTask.cancel(false);
                pendingReviveTask = null;
            }
        }
    }

    void configureReviveForTest(String authorizedPkg, boolean explicitlyUnregistered,
                                long lastBroadcastElapsedMs, HostReviveSender sender) {
        this.lastAuthorizedClientPackage = authorizedPkg == null ? "" : authorizedPkg;
        this.clientExplicitlyUnregistered = explicitlyUnregistered;
        this.lastReviveBroadcastElapsedMs = lastBroadcastElapsedMs;
        this.reviveSender = sender;
    }

    IMddPhoneLinkCompanion facadeForTest() {
        return facade;
    }

    synchronized void attachPrivileged(IBinder binder, CompanionStateMachine.PrivilegeProbe probe) {
        if (binder == null || !binder.isBinderAlive()) return;
        unlinkPrivilegedDeath();
        privilegedRawBinder = binder;
        privilegedCore = IPrivilegedCore.Stub.asInterface(binder);
        try {
            binder.linkToDeath(privilegedDeath, 0);
            privilegedCore.initialize(privilegedEvents);
            if (cachedVoiceConfigJson != null) {
                invokePrivileged("configure_voice", parseObj(cachedVoiceConfigJson));
            }
            if (privilegedCore != null) {
                notifyClientStatus(invokePrivileged("status", null));
            }
        } catch (RemoteException ignored) {
            privilegedDeath.binderDied();
        }
    }

    private String invokePrivileged(String op, JSONObject args) {
        IPrivilegedCore core = privilegedCore;
        if (core == null || privilegedRawBinder == null || !privilegedRawBinder.isBinderAlive()) {
            CompanionStateMachine sm = new CompanionStateMachine();
            sm.setOemSmsAdvice(OemSmsPermissionAdvisor.forContext(this).inspect());
            return sm.snapshot().toJson().toString();
        }
        try {
            JSONObject req = new JSONObject();
            req.put("op", op);
            if (args != null) req.put("args", args);
            return core.executeJson(req.toString());
        } catch (RemoteException dead) {
            privilegedDeath.binderDied();
            CompanionStateMachine sm = new CompanionStateMachine();
            sm.onPrivilegedBinderDied(false);
            sm.setOemSmsAdvice(OemSmsPermissionAdvisor.forContext(this).inspect());
            return sm.snapshot().toJson().toString();
        } catch (JSONException ignored) {
            return "{\"accepted\":false,\"error_code\":\"invalid_json\"}";
        }
    }

    private void notifyClientStatus(String statusJson) {
        IMddPhoneLinkCallback cb = clientCallback;
        if (cb == null || statusJson == null) return;
        try { cb.onStatusChanged(statusJson); } catch (RemoteException ignored) {}
    }

    private void unlinkClientDeath() {
        IBinder b = clientCallbackBinder;
        clientCallbackBinder = null;
        if (b != null) {
            try { b.unlinkToDeath(clientDeath, 0); } catch (Exception ignored) {}
        }
    }

    private void unlinkPrivilegedDeath() {
        IBinder b = privilegedRawBinder;
        privilegedRawBinder = null;
        if (b != null) {
            try { b.unlinkToDeath(privilegedDeath, 0); } catch (Exception ignored) {}
        }
    }

    private static JSONObject parseObj(String raw) {
        try { return new JSONObject(raw == null || raw.isEmpty() ? "{}" : raw); }
        catch (JSONException e) { return new JSONObject(); }
    }
}
