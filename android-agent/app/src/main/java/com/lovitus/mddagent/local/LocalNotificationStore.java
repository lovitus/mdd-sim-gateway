package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Locale;

/**
 * Keystore-encrypted local store for Android outbound notification channels
 * (Telegram Bot API and SMTP Email), event subscriptions, remote-event opt-in,
 * and a bounded 20-entry redacted delivery receipt log.
 */
public final class LocalNotificationStore {
    public static final String CHANNEL_TELEGRAM = "telegram";
    public static final String CHANNEL_EMAIL = "email";

    public static final String EVENT_INCOMING_SMS = "incoming_sms";
    public static final String EVENT_INCOMING_CALL = "incoming_call";
    public static final String EVENT_FAULT_ALERT = "fault_alert";
    public static final String EVENT_TEST = "test";

    public static final String SECURITY_AUTO = "auto";
    public static final String SECURITY_TLS = "tls";
    public static final String SECURITY_STARTTLS = "starttls";

    public static final int MAX_HISTORY = 20;

    private static final String FILE_NAME = "local-notifications-v1.enc";
    private static final String KEY_ALIAS = "mdd_local_notifications_v1";
    private static final int MAX_BYTES = 128 * 1024;
    private static final String LABEL = "Local outbound notifications";

    public static final class EventFlags {
        public final boolean incomingSms;
        public final boolean incomingCall;
        public final boolean faultAlert;

        public EventFlags(boolean incomingSms, boolean incomingCall, boolean faultAlert) {
            this.incomingSms = incomingSms;
            this.incomingCall = incomingCall;
            this.faultAlert = faultAlert;
        }

        public static EventFlags defaults() {
            return new EventFlags(true, true, true);
        }

        public boolean matches(String eventType) {
            if (EVENT_TEST.equals(eventType)) return true;
            if (EVENT_INCOMING_SMS.equals(eventType)) return incomingSms;
            if (EVENT_INCOMING_CALL.equals(eventType)) return incomingCall;
            if (EVENT_FAULT_ALERT.equals(eventType)) return faultAlert;
            return false;
        }

        JSONObject toJson() throws JSONException {
            JSONObject o = new JSONObject();
            o.put("incoming_sms", incomingSms);
            o.put("incoming_call", incomingCall);
            o.put("fault_alert", faultAlert);
            return o;
        }

        static EventFlags fromJson(JSONObject o) {
            if (o == null) return defaults();
            return new EventFlags(
                o.optBoolean("incoming_sms", true),
                o.optBoolean("incoming_call", true),
                o.optBoolean("fault_alert", true)
            );
        }
    }

    public static final class TelegramConfig {
        public final boolean enabled;
        public final String botToken;
        public final String chatId;
        public final String proxyId;
        public final EventFlags events;

        public TelegramConfig(boolean enabled, String botToken, String chatId, String proxyId, EventFlags events) {
            this.enabled = enabled;
            this.botToken = trim(botToken);
            this.chatId = trim(chatId);
            this.proxyId = LocalProxyPoolStore.normalizeProxyId(proxyId);
            this.events = events == null ? EventFlags.defaults() : events;
        }

        public static TelegramConfig defaults() {
            return new TelegramConfig(false, "", "", LocalProxyPoolStore.MODE_DIRECT, EventFlags.defaults());
        }

        JSONObject toJson() throws JSONException {
            JSONObject o = new JSONObject();
            o.put("enabled", enabled);
            o.put("bot_token", botToken);
            o.put("chat_id", chatId);
            o.put("proxy_id", proxyId);
            o.put("events", events.toJson());
            return o;
        }

        static TelegramConfig fromJson(JSONObject o) {
            if (o == null) return defaults();
            return new TelegramConfig(
                o.optBoolean("enabled", false),
                o.optString("bot_token"),
                o.optString("chat_id"),
                o.optString("proxy_id", LocalProxyPoolStore.MODE_DIRECT),
                EventFlags.fromJson(o.optJSONObject("events"))
            );
        }
    }

    public static final class EmailConfig {
        public final boolean enabled;
        public final String host;
        public final int port;
        public final String security;
        public final String username;
        public final String password;
        public final String from;
        public final String to;
        public final String proxyId;
        public final EventFlags events;

        public EmailConfig(boolean enabled, String host, int port, String security,
                           String username, String password, String from, String to,
                           String proxyId, EventFlags events) {
            this.enabled = enabled;
            this.host = trim(host);
            this.security = normalizeSecurity(security);
            this.port = port > 0 ? port : (SECURITY_STARTTLS.equals(this.security) ? 587 : 465);
            this.username = trim(username);
            this.password = password == null ? "" : password;
            this.from = trim(from);
            this.to = trim(to);
            this.proxyId = LocalProxyPoolStore.normalizeProxyId(proxyId);
            this.events = events == null ? EventFlags.defaults() : events;
        }

        public static EmailConfig defaults() {
            return new EmailConfig(false, "", 465, SECURITY_AUTO, "", "", "", "",
                LocalProxyPoolStore.MODE_DIRECT, EventFlags.defaults());
        }

        JSONObject toJson() throws JSONException {
            JSONObject o = new JSONObject();
            o.put("enabled", enabled);
            o.put("host", host);
            o.put("port", port);
            o.put("security", security);
            o.put("username", username);
            o.put("password", password);
            o.put("from", from);
            o.put("to", to);
            o.put("proxy_id", proxyId);
            o.put("events", events.toJson());
            return o;
        }

        static EmailConfig fromJson(JSONObject o) {
            if (o == null) return defaults();
            return new EmailConfig(
                o.optBoolean("enabled", false),
                o.optString("host"),
                o.optInt("port", 465),
                o.optString("security", SECURITY_AUTO),
                o.optString("username"),
                o.optString("password"),
                o.optString("from"),
                o.optString("to"),
                o.optString("proxy_id", LocalProxyPoolStore.MODE_DIRECT),
                EventFlags.fromJson(o.optJSONObject("events"))
            );
        }
    }

    public static final class DeliveryReceipt {
        public final long timestampMs;
        public final String channel;
        public final String eventType;
        public final boolean ok;
        public final long latencyMs;
        public final String detail;

        public DeliveryReceipt(long timestampMs, String channel, String eventType,
                               boolean ok, long latencyMs, String detail) {
            this.timestampMs = timestampMs;
            this.channel = trim(channel);
            this.eventType = trim(eventType);
            this.ok = ok;
            this.latencyMs = Math.max(0L, latencyMs);
            this.detail = trim(detail);
        }

        JSONObject toJson() throws JSONException {
            JSONObject o = new JSONObject();
            o.put("ts", timestampMs);
            o.put("channel", channel);
            o.put("event", eventType);
            o.put("ok", ok);
            o.put("latency_ms", latencyMs);
            o.put("detail", detail);
            return o;
        }

        static DeliveryReceipt fromJson(JSONObject o) {
            if (o == null) return null;
            return new DeliveryReceipt(
                o.optLong("ts", 0L),
                o.optString("channel"),
                o.optString("event"),
                o.optBoolean("ok", false),
                o.optLong("latency_ms", 0L),
                o.optString("detail")
            );
        }
    }

    public static final class Snapshot {
        public final TelegramConfig telegram;
        public final EmailConfig email;
        public final boolean forwardRemoteEvents;
        public final List<DeliveryReceipt> history;

        Snapshot(TelegramConfig telegram, EmailConfig email,
                 boolean forwardRemoteEvents, List<DeliveryReceipt> history) {
            this.telegram = telegram == null ? TelegramConfig.defaults() : telegram;
            this.email = email == null ? EmailConfig.defaults() : email;
            this.forwardRemoteEvents = forwardRemoteEvents;
            this.history = Collections.unmodifiableList(history);
        }
    }

    private final EncryptedJsonStore store;

    public LocalNotificationStore(Context context) {
        this(EncryptedJsonStore.encrypted(
            new File(context.getApplicationContext().getNoBackupFilesDir(), FILE_NAME),
            KEY_ALIAS,
            MAX_BYTES,
            LABEL
        ));
    }

    public LocalNotificationStore(EncryptedJsonStore customStore) {
        this.store = customStore;
    }

    public static LocalNotificationStore inMemory() {
        return new LocalNotificationStore(
            new EncryptedJsonStore(new EncryptedJsonStore.InMemoryBackend(), LABEL)
        );
    }

    public void preload() {
        store.preload();
    }

    public Snapshot snapshot() {
        JSONObject root = store.snapshot();
        TelegramConfig tg = TelegramConfig.fromJson(root.optJSONObject("telegram"));
        EmailConfig email = EmailConfig.fromJson(root.optJSONObject("email"));
        boolean forwardRemote = root.optBoolean("forward_remote_events", false);
        List<DeliveryReceipt> history = new ArrayList<>();
        JSONArray arr = root.optJSONArray("history");
        if (arr != null) {
            for (int i = 0; i < arr.length() && history.size() < MAX_HISTORY; i++) {
                DeliveryReceipt r = DeliveryReceipt.fromJson(arr.optJSONObject(i));
                if (r != null) history.add(r);
            }
        }
        return new Snapshot(tg, email, forwardRemote, history);
    }

    public void saveConfig(TelegramConfig telegram, EmailConfig email, boolean forwardRemoteEvents) throws IOException {
        TelegramConfig tg = telegram == null ? TelegramConfig.defaults() : telegram;
        EmailConfig em = email == null ? EmailConfig.defaults() : email;
        if (tg.enabled) validateTelegram(tg);
        if (em.enabled) validateEmail(em);

        store.update(root -> {
            root.put("telegram", tg.toJson());
            root.put("email", em.toJson());
            root.put("forward_remote_events", forwardRemoteEvents);
            return true;
        });
    }

    public void appendReceipt(DeliveryReceipt receipt) {
        if (receipt == null) return;
        store.update(root -> {
            JSONArray prev = root.optJSONArray("history");
            JSONArray next = new JSONArray();
            next.put(receipt.toJson());
            if (prev != null) {
                for (int i = 0; i < prev.length() && next.length() < MAX_HISTORY; i++) {
                    JSONObject item = prev.optJSONObject(i);
                    if (item != null) next.put(item);
                }
            }
            root.put("history", next);
            return true;
        });
    }

    public void clearHistory() {
        store.update(root -> {
            JSONArray prev = root.optJSONArray("history");
            if (prev == null || prev.length() == 0) return false;
            root.put("history", new JSONArray());
            return true;
        });
    }

    public static void validateTelegram(TelegramConfig tg) throws IOException {
        if (tg == null || tg.botToken.isEmpty() || tg.chatId.isEmpty()) {
            throw new IOException("Telegram Bot Token and Chat ID are required");
        }
        if (hasControl(tg.botToken) || hasControl(tg.chatId)) {
            throw new IOException("Telegram Bot Token or Chat ID contains invalid control characters");
        }
    }

    public static void validateEmail(EmailConfig em) throws IOException {
        if (em == null || em.host.isEmpty()) {
            throw new IOException("SMTP server host is required");
        }
        if (hasControl(em.host) || em.host.contains(" ")) {
            throw new IOException("SMTP server host is invalid");
        }
        if (em.port < 1 || em.port > 65535) {
            throw new IOException("SMTP port must be between 1 and 65535");
        }
        if (hasControl(em.username) || hasControl(em.password)) {
            throw new IOException("SMTP credentials contain invalid control characters");
        }
        String effectiveFrom = em.from.isEmpty() ? em.username : em.from;
        if (effectiveFrom.isEmpty() || !isPlausibleEmail(effectiveFrom)) {
            throw new IOException("A valid From email address (or email Username) is required");
        }
        if (em.to.isEmpty() || hasControl(em.to)) {
            throw new IOException("At least one valid recipient To email address is required");
        }
        String[] parts = em.to.split("[,;]");
        int validCount = 0;
        for (String p : parts) {
            String addr = p.trim();
            if (addr.isEmpty()) continue;
            if (!isPlausibleEmail(addr)) {
                throw new IOException("Invalid recipient email address: " + addr);
            }
            validCount++;
        }
        if (validCount == 0 || validCount > 16) {
            throw new IOException("Enter between 1 and 16 valid recipient email addresses");
        }
    }

    public static String normalizeSecurity(String raw) {
        String s = trim(raw).toLowerCase(Locale.ROOT);
        if (SECURITY_TLS.equals(s) || SECURITY_STARTTLS.equals(s)) return s;
        return SECURITY_AUTO;
    }

    private static boolean isPlausibleEmail(String raw) {
        String s = trim(raw);
        if (s.isEmpty() || s.length() > 254 || hasControl(s) || s.contains(" ")) return false;
        int at = s.indexOf('@');
        return at > 0 && at == s.lastIndexOf('@') && at < s.length() - 1;
    }

    private static boolean hasControl(String s) {
        if (s == null) return false;
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            if (c < 0x20 || c == 0x7f) return true;
        }
        return false;
    }

    private static String trim(String s) {
        return s == null ? "" : s.trim();
    }
}
