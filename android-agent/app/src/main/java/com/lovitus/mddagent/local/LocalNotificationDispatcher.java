package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.nativebridge.MddCoreBridge;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.HashMap;
import java.util.LinkedHashSet;
import java.util.Map;
import java.util.concurrent.Executor;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.function.LongSupplier;

/**
 * Asynchronous outbound dispatcher for Android Telegram & SMTP Email notifications.
 * Enforces event deduplication, 60s fault-alert cooldowns, fail-closed missing-proxy
 * protection, and redacted delivery receipt recording.
 */
public final class LocalNotificationDispatcher {
    public static final long FAULT_COOLDOWN_MS = 60_000L;
    private static final int MAX_SEEN_EVENTS = 512;

    public interface Transport {
        String deliver(String requestJson);
    }

    public static final class DeliverOutcome {
        public final boolean ok;
        public final String channel;
        public final String code;
        public final long latencyMs;
        public final String error;

        public DeliverOutcome(boolean ok, String channel, String code, long latencyMs, String error) {
            this.ok = ok;
            this.channel = channel == null ? "" : channel;
            this.code = code == null ? "" : code;
            this.latencyMs = Math.max(0L, latencyMs);
            this.error = error == null ? "" : error;
        }
    }

    private final Context appContext;
    private final LocalNotificationStore store;
    private final LocalProxyPoolStore proxyPool;
    private final Transport transport;
    private final Executor executor;
    private final ExecutorService ownedExecutor;
    private final LongSupplier clockMs;

    private final Object dedupLock = new Object();
    private final LinkedHashSet<String> seenEvents = new LinkedHashSet<>();
    private final Map<String, Long> faultLastSentAtMs = new HashMap<>();

    public LocalNotificationDispatcher(Context context,
                                       LocalNotificationStore store,
                                       LocalProxyPoolStore proxyPool) {
        this(context, store, proxyPool, MddCoreBridge::notifyDeliver, null, System::currentTimeMillis);
    }

    public LocalNotificationDispatcher(Context context,
                                       LocalNotificationStore store,
                                       LocalProxyPoolStore proxyPool,
                                       Transport transport,
                                       Executor customExecutor,
                                       LongSupplier clockMs) {
        this.appContext = context == null ? null : context.getApplicationContext();
        this.store = store;
        this.proxyPool = proxyPool;
        this.transport = transport == null ? MddCoreBridge::notifyDeliver : transport;
        if (customExecutor != null) {
            this.executor = customExecutor;
            this.ownedExecutor = null;
        } else {
            this.ownedExecutor = Executors.newSingleThreadExecutor(r -> {
                Thread t = new Thread(r, "mdd-local-notify");
                t.setDaemon(true);
                return t;
            });
            this.executor = this.ownedExecutor;
        }
        this.clockMs = clockMs == null ? System::currentTimeMillis : clockMs;
    }

    public void shutdown() {
        if (ownedExecutor != null) {
            ownedExecutor.shutdownNow();
        }
    }

    public void dispatchEventAsync(String eventKey,
                                   String eventType,
                                   boolean isRemote,
                                   String title,
                                   String body,
                                   Runnable onReceiptRecorded) {
        if (store == null || eventType == null || eventType.isEmpty()) return;
        LocalNotificationStore.Snapshot snap = store.snapshot();
        if (isRemote && !snap.forwardRemoteEvents) return;

        boolean sendTg = snap.telegram.enabled && snap.telegram.events.matches(eventType);
        boolean sendEmail = snap.email.enabled && snap.email.events.matches(eventType);
        if (!sendTg && !sendEmail) return;

        long now = clockMs.getAsLong();
        String key = eventKey == null ? "" : eventKey.trim();
        synchronized (dedupLock) {
            if (LocalNotificationStore.EVENT_FAULT_ALERT.equals(eventType)) {
                String faultKey = key.isEmpty() ? title : key;
                Long prev = faultLastSentAtMs.get(faultKey);
                if (prev != null && (now - prev) < FAULT_COOLDOWN_MS) {
                    return;
                }
                faultLastSentAtMs.put(faultKey, now);
                if (faultLastSentAtMs.size() > 128) faultLastSentAtMs.clear();
            } else if (!key.isEmpty()) {
                if (!seenEvents.add(key)) return;
                while (seenEvents.size() > MAX_SEEN_EVENTS) {
                    seenEvents.remove(seenEvents.iterator().next());
                }
            }
        }

        executor.execute(() -> {
            boolean recorded = false;
            if (sendTg) {
                deliverTelegramInternal(snap.telegram, eventType, title, body);
                recorded = true;
            }
            if (sendEmail) {
                deliverEmailInternal(snap.email, eventType, title, body);
                recorded = true;
            }
            if (recorded && onReceiptRecorded != null) {
                try {
                    onReceiptRecorded.run();
                } catch (RuntimeException ignored) {
                }
            }
        });
    }

    public DeliverOutcome testTelegramSync(LocalNotificationStore.TelegramConfig draft,
                                           String title,
                                           String body,
                                           Runnable onReceiptRecorded) {
        try {
            LocalNotificationStore.validateTelegram(draft);
        } catch (IOException ex) {
            DeliverOutcome fail = new DeliverOutcome(false, LocalNotificationStore.CHANNEL_TELEGRAM,
                "telegram_config_invalid", 0L, ex.getMessage());
            recordReceipt(LocalNotificationStore.CHANNEL_TELEGRAM, LocalNotificationStore.EVENT_TEST, fail, onReceiptRecorded);
            return fail;
        }
        DeliverOutcome out = deliverTelegramInternal(draft, LocalNotificationStore.EVENT_TEST, title, body);
        if (onReceiptRecorded != null) {
            try { onReceiptRecorded.run(); } catch (RuntimeException ignored) {}
        }
        return out;
    }

    public DeliverOutcome testEmailSync(LocalNotificationStore.EmailConfig draft,
                                        String title,
                                        String body,
                                        Runnable onReceiptRecorded) {
        try {
            LocalNotificationStore.validateEmail(draft);
        } catch (IOException ex) {
            DeliverOutcome fail = new DeliverOutcome(false, LocalNotificationStore.CHANNEL_EMAIL,
                "email_config_invalid", 0L, ex.getMessage());
            recordReceipt(LocalNotificationStore.CHANNEL_EMAIL, LocalNotificationStore.EVENT_TEST, fail, onReceiptRecorded);
            return fail;
        }
        DeliverOutcome out = deliverEmailInternal(draft, LocalNotificationStore.EVENT_TEST, title, body);
        if (onReceiptRecorded != null) {
            try { onReceiptRecorded.run(); } catch (RuntimeException ignored) {}
        }
        return out;
    }

    private DeliverOutcome deliverTelegramInternal(LocalNotificationStore.TelegramConfig cfg,
                                                   String eventType,
                                                   String title,
                                                   String body) {
        LocalProxyPoolStore.ProxyProfile proxy;
        try {
            proxy = resolveProxyFailClosed(cfg.proxyId);
        } catch (IOException ex) {
            DeliverOutcome fail = new DeliverOutcome(false, LocalNotificationStore.CHANNEL_TELEGRAM,
                "proxy_missing", 0L, ex.getMessage());
            recordReceipt(LocalNotificationStore.CHANNEL_TELEGRAM, eventType, fail, null);
            return fail;
        }
        try {
            JSONObject req = new JSONObject();
            req.put("channel", LocalNotificationStore.CHANNEL_TELEGRAM);
            req.put("title", title == null ? "" : title);
            req.put("body", body == null ? "" : body);
            JSONObject tg = new JSONObject();
            tg.put("bot_token", cfg.botToken);
            tg.put("chat_id", cfg.chatId);
            req.put("telegram", tg);
            attachNetworkAndProxy(req, proxy);
            DeliverOutcome out = invokeTransport(LocalNotificationStore.CHANNEL_TELEGRAM, req);
            recordReceipt(LocalNotificationStore.CHANNEL_TELEGRAM, eventType, out, null);
            return out;
        } catch (Exception ex) {
            DeliverOutcome fail = new DeliverOutcome(false, LocalNotificationStore.CHANNEL_TELEGRAM,
                "dispatch_error", 0L, ex.getMessage() == null ? "delivery failed" : ex.getMessage());
            recordReceipt(LocalNotificationStore.CHANNEL_TELEGRAM, eventType, fail, null);
            return fail;
        }
    }

    private DeliverOutcome deliverEmailInternal(LocalNotificationStore.EmailConfig cfg,
                                                String eventType,
                                                String title,
                                                String body) {
        LocalProxyPoolStore.ProxyProfile proxy;
        try {
            proxy = resolveProxyFailClosed(cfg.proxyId);
        } catch (IOException ex) {
            DeliverOutcome fail = new DeliverOutcome(false, LocalNotificationStore.CHANNEL_EMAIL,
                "proxy_missing", 0L, ex.getMessage());
            recordReceipt(LocalNotificationStore.CHANNEL_EMAIL, eventType, fail, null);
            return fail;
        }
        try {
            JSONObject req = new JSONObject();
            req.put("channel", LocalNotificationStore.CHANNEL_EMAIL);
            req.put("title", title == null ? "" : title);
            req.put("body", body == null ? "" : body);
            JSONObject em = new JSONObject();
            em.put("host", cfg.host);
            em.put("port", cfg.port);
            em.put("security", cfg.security);
            if (!cfg.username.isEmpty()) em.put("username", cfg.username);
            if (!cfg.password.isEmpty()) em.put("password", cfg.password);
            if (!cfg.from.isEmpty()) em.put("from", cfg.from);
            em.put("to", cfg.to);
            req.put("email", em);
            attachNetworkAndProxy(req, proxy);
            DeliverOutcome out = invokeTransport(LocalNotificationStore.CHANNEL_EMAIL, req);
            recordReceipt(LocalNotificationStore.CHANNEL_EMAIL, eventType, out, null);
            return out;
        } catch (Exception ex) {
            DeliverOutcome fail = new DeliverOutcome(false, LocalNotificationStore.CHANNEL_EMAIL,
                "dispatch_error", 0L, ex.getMessage() == null ? "delivery failed" : ex.getMessage());
            recordReceipt(LocalNotificationStore.CHANNEL_EMAIL, eventType, fail, null);
            return fail;
        }
    }

    private LocalProxyPoolStore.ProxyProfile resolveProxyFailClosed(String proxyId) throws IOException {
        String clean = LocalProxyPoolStore.normalizeProxyId(proxyId);
        if (LocalProxyPoolStore.MODE_DIRECT.equals(clean)) return null;
        if (proxyPool == null) {
            throw new IOException("Bound local proxy (" + clean + ") unavailable; refusing direct fallback");
        }
        LocalProxyPoolStore.ProxyProfile found = proxyPool.snapshot().findProfile(clean);
        if (found == null) {
            throw new IOException("Bound local proxy (" + clean + ") is missing from proxy pool; refusing direct fallback");
        }
        return found;
    }

    private void attachNetworkAndProxy(JSONObject req, LocalProxyPoolStore.ProxyProfile proxy) throws JSONException {
        if (proxy != null) {
            req.put("proxy_profile", proxy.toClientProxyJson());
        }
        if (appContext != null) {
            req.put("dns_servers", new JSONArray(MddCoreBridge.activeDnsServersJson(appContext)));
        }
    }

    private DeliverOutcome invokeTransport(String channel, JSONObject req) {
        String raw = transport.deliver(req.toString());
        if (raw == null || raw.trim().isEmpty()) {
            return new DeliverOutcome(false, channel, "empty_response", 0L, "Native delivery returned empty response");
        }
        try {
            JSONObject resp = new JSONObject(raw);
            return new DeliverOutcome(
                resp.optBoolean("ok", false),
                resp.optString("channel", channel),
                resp.optString("code", resp.optBoolean("ok", false) ? "delivered" : "failed"),
                resp.optLong("latency_ms", 0L),
                resp.optString("error", "")
            );
        } catch (JSONException ex) {
            return new DeliverOutcome(false, channel, "invalid_response", 0L, "Invalid native delivery JSON");
        }
    }

    private void recordReceipt(String channel, String eventType, DeliverOutcome out, Runnable callback) {
        if (store != null) {
            String detail = out.ok ? out.code : (out.error.isEmpty() ? out.code : out.error);
            if (detail.length() > 160) detail = detail.substring(0, 157) + "…";
            store.appendReceipt(new LocalNotificationStore.DeliveryReceipt(
                clockMs.getAsLong(), channel, eventType, out.ok, out.latencyMs, detail
            ));
        }
        if (callback != null) {
            try { callback.run(); } catch (RuntimeException ignored) {}
        }
    }
}
