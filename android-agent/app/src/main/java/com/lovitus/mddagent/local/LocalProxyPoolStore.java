package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.net.URI;
import java.net.URLDecoder;
import java.security.SecureRandom;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.UUID;

/**
 * Encrypted local proxy pool and per-SIM (ICCID) Local Mode egress + mandatory
 * 15-digit registration IMEI binding store for Local Mode VoWiFi (LOCAL_OWNED
 * USB reader). Egress routing is bound strictly to ICCID (with default fallback
 * for unmatched SIMs); every ICCID registers with a 15-digit Luhn IMEI (custom
 * per-ICCID override or default / built-in {@link #PRESET_DEFAULT_IMEI}), and
 * IMEI never indexes or overrides egress routing. Remote reader sharing
 * (REMOTE_SHARED) continues to use server-side routing unchanged.
 */
public final class LocalProxyPoolStore {
    public static final String MODE_DIRECT = "direct";
    /**
     * Built-in 15-digit Luhn-valid smartphone IMEI (GSMA BABT TAC 35824005 +
     * non-zero SNR 643809 + check digit 6) used for 3GPP VoWiFi registration
     * (IKEv2 DEVICE_IDENTITY 41101 and IMS SIP +sip.instance) whenever a local
     * SIM (ICCID) has not been assigned a custom registration IMEI.
     */
    public static final String PRESET_DEFAULT_IMEI = "358240056438096";
    public static final String TYPE_SOCKS5 = "socks5";
    public static final String TYPE_NODE = "node";

    private static final String FILE_NAME = "local-proxy-pool-v1.enc";
    private static final String KEY_ALIAS = "mdd_local_proxy_pool_v1";
    private static final int MAX_BYTES = 512 * 1024;
    private static final SecureRandom RNG = new SecureRandom();

    public static final class PoolUnreadableException extends IOException {
        public PoolUnreadableException(String message) {
            super(message);
        }
    }

    public static final class SubscriptionDeletedException extends IOException {
        public SubscriptionDeletedException(String message) {
            super(message);
        }
    }

    public static final class SubscriptionSource {
        public final String id;
        public final String name;
        public final String url;
        public final String updatedAt;
        public final int nodeCount;
        public final String lastError;
        public final long revision;

        public SubscriptionSource(String id, String name, String url,
                                  String updatedAt, int nodeCount, String lastError) {
            this(id, name, url, updatedAt, nodeCount, lastError, 1L);
        }

        public SubscriptionSource(String id, String name, String url,
                                  String updatedAt, int nodeCount, String lastError, long revision) {
            String normId = trim(id);
            this.id = normId.isEmpty() ? "sub-" + UUID.randomUUID().toString().substring(0, 8) : normId;
            this.url = trim(url);
            String normName = trim(name);
            if (normName.isEmpty()) {
                String inferred = inferHost(this.url);
                normName = inferred.isEmpty() ? "Subscription" : inferred;
            }
            this.name = normName;
            this.updatedAt = trim(updatedAt);
            this.nodeCount = Math.max(0, nodeCount);
            this.lastError = trim(lastError);
            this.revision = Math.max(1L, revision);
        }

        private static String inferHost(String rawUrl) {
            try {
                URI u = URI.create(rawUrl);
                return u.getHost() == null ? "" : u.getHost();
            } catch (Exception ignored) {
                return "";
            }
        }

        /**
         * Renders ONLY the safe origin (scheme://host[:port]) and omits userinfo,
         * path segments (which may carry bearer tokens), query parameters, and fragments.
         */
        public String redactedUrl() {
            if (url.isEmpty()) return "";
            try {
                URI u = URI.create(url);
                String scheme = u.getScheme() == null ? "https" : u.getScheme();
                String host = u.getHost() == null ? "" : u.getHost();
                if (host.isEmpty()) return "redacted-url";
                int port = u.getPort();
                String path = u.getRawPath() == null ? "" : u.getRawPath();
                StringBuilder sb = new StringBuilder();
                sb.append(scheme).append("://").append(host);
                if (port > 0) sb.append(':').append(port);
                if (!path.isEmpty() && !"/".equals(path)) {
                    sb.append("/...");
                }
                return sb.toString();
            } catch (Exception ignored) {
                return "redacted-url";
            }
        }

        JSONObject toJson() throws JSONException {
            JSONObject obj = new JSONObject();
            obj.put("id", id);
            obj.put("name", name);
            obj.put("url", url);
            if (!updatedAt.isEmpty()) obj.put("updated_at", updatedAt);
            obj.put("node_count", nodeCount);
            if (!lastError.isEmpty()) obj.put("last_error", lastError);
            obj.put("revision", revision);
            return obj;
        }

        static SubscriptionSource fromJson(JSONObject obj) {
            if (obj == null) return null;
            String rawUrl = trim(obj.optString("url"));
            if (rawUrl.isEmpty()) return null;
            return new SubscriptionSource(
                obj.optString("id"),
                obj.optString("name"),
                rawUrl,
                obj.optString("updated_at"),
                obj.optInt("node_count", 0),
                obj.optString("last_error"),
                obj.optLong("revision", 1L)
            );
        }
    }

    public static final class ImportBatchResult {
        public final int added;
        public final int updated;

        public ImportBatchResult(int added, int updated) {
            this.added = added;
            this.updated = updated;
        }
    }

    public static final class DeleteSubscriptionResult {
        public final int removedNodes;
        public final int keptBoundNodes;

        public DeleteSubscriptionResult(int removedNodes, int keptBoundNodes) {
            this.removedNodes = removedNodes;
            this.keptBoundNodes = keptBoundNodes;
        }
    }

    public static final class ProxyProfile {
        public final String id;
        public final String name;
        public final String type; // "socks5" | "node"
        public final String subscriptionId;
        public final String server;
        public final int port;
        public final String username;
        public final String password;
        public final String value;

        public ProxyProfile(String id, String name, String type,
                            String server, int port, String username, String password,
                            String value) {
            this(id, name, type, "", server, port, username, password, value);
        }

        public ProxyProfile(String id, String name, String type, String subscriptionId,
                            String server, int port, String username, String password,
                            String value) {
            String normId = trim(id);
            this.id = normId.isEmpty() ? "proxy-" + UUID.randomUUID().toString().substring(0, 8) : normId;
            String normType = trim(type).toLowerCase(Locale.ROOT);
            if (!TYPE_SOCKS5.equals(normType) && !TYPE_NODE.equals(normType)) {
                normType = !trim(value).isEmpty() ? TYPE_NODE : TYPE_SOCKS5;
            }
            this.type = normType;
            this.subscriptionId = trim(subscriptionId);
            this.server = trim(server);
            this.port = port <= 0 ? 1080 : port;
            this.username = trim(username);
            this.password = password == null ? "" : password;
            this.value = trim(value);
            String normName = trim(name);
            if (normName.isEmpty()) {
                normName = inferName(this.type, this.server, this.port, this.value);
            }
            this.name = normName;
        }

        public ProxyProfile withIdAndSubscription(String nextId, String nextSubId) {
            return new ProxyProfile(nextId, name, type, nextSubId, server, port, username, password, value);
        }

        private static String lp(String s) {
            String v = s == null ? "" : s;
            return v.length() + ":" + v + ";";
        }

        String endpointKey() {
            if (TYPE_SOCKS5.equals(type)) {
                return "socks5|" + lp(server.toLowerCase(Locale.ROOT)) + port + "|" + lp(username) + lp(password);
            }
            return "node|" + lp(value);
        }

        String matchKey() {
            if (!name.isEmpty()) {
                return "name:" + name.toLowerCase(Locale.ROOT);
            }
            return "val:" + endpointKey();
        }

        private static String inferName(String type, String server, int port, String value) {
            if (TYPE_SOCKS5.equals(type)) {
                return server.isEmpty() ? "SOCKS5 Proxy" : ("SOCKS5 " + server + ":" + port);
            }
            int hashIdx = value.lastIndexOf('#');
            if (hashIdx >= 0 && hashIdx + 1 < value.length()) {
                String frag = value.substring(hashIdx + 1).trim();
                int nl = frag.indexOf('\n');
                if (nl >= 0) frag = frag.substring(0, nl).trim();
                try {
                    String decoded = URLDecoder.decode(frag, "UTF-8").trim();
                    if (!decoded.isEmpty()) return decoded;
                } catch (Exception ignored) {
                    if (!frag.isEmpty()) return frag;
                }
            }
            int schemeIdx = value.indexOf("://");
            if (schemeIdx > 0) {
                return value.substring(0, schemeIdx).toUpperCase(Locale.ROOT) + " Node";
            }
            return "Proxy Node";
        }

        public String redactedSummary() {
            if (TYPE_SOCKS5.equals(type)) {
                return "SOCKS5 · " + server + ":" + port + (username.isEmpty() ? "" : " (auth)");
            }
            String[] lines = value.split("\\r?\\n");
            List<String> nonEmpty = new ArrayList<>();
            for (String ln : lines) {
                if (!ln.trim().isEmpty()) nonEmpty.add(ln.trim());
            }
            if (nonEmpty.isEmpty()) return "Node";
            String last = nonEmpty.get(nonEmpty.size() - 1);
            if (last.startsWith("{")) {
                try {
                    JSONObject obj = new JSONObject(last);
                    String kind = obj.optString("type", "json").toUpperCase(Locale.ROOT);
                    String host = obj.optString("server", "");
                    int p = obj.optInt("server_port", 0);
                    return kind + (host.isEmpty() ? "" : " · " + host + (p > 0 ? ":" + p : ""));
                } catch (JSONException ignored) {
                    return "JSON Outbound";
                }
            }
            int schemeIdx = last.indexOf("://");
            String proto = schemeIdx > 0 ? last.substring(0, schemeIdx).toUpperCase(Locale.ROOT) : "NODE";
            if ("SOCKS".equals(proto)) proto = "SOCKS5";
            String endpoint = extractEndpointSafe(last);
            String hopsTag = nonEmpty.size() > 1 ? " (" + nonEmpty.size() + " hops)" : "";
            return proto + hopsTag + (endpoint.isEmpty() ? "" : " · " + endpoint);
        }

        private static String extractEndpointSafe(String uri) {
            try {
                int at = uri.lastIndexOf('@');
                if (at > 0) {
                    String tail = uri.substring(at + 1);
                    int cut = tail.length();
                    for (char c : new char[]{'?', '#', '/'}) {
                        int idx = tail.indexOf(c);
                        if (idx >= 0 && idx < cut) cut = idx;
                    }
                    String ep = tail.substring(0, cut).trim();
                    if (!ep.isEmpty()) return ep;
                }
                URI parsed = URI.create(uri);
                if (parsed.getHost() != null) {
                    return parsed.getPort() > 0 ? parsed.getHost() + ":" + parsed.getPort() : parsed.getHost();
                }
            } catch (Exception ignored) {
            }
            return "";
        }

        public JSONObject toClientProxyJson() throws JSONException {
            JSONObject obj = new JSONObject();
            obj.put("id", id);
            obj.put("name", name);
            obj.put("type", type);
            if (!subscriptionId.isEmpty()) obj.put("subscription_id", subscriptionId);
            if (TYPE_SOCKS5.equals(type)) {
                obj.put("server", server);
                obj.put("port", port);
                if (!username.isEmpty()) obj.put("username", username);
                if (!password.isEmpty()) obj.put("password", password);
            } else {
                obj.put("value", value);
            }
            return obj;
        }

        public static ProxyProfile fromJson(JSONObject obj) {
            if (obj == null) return null;
            return new ProxyProfile(
                obj.optString("id"),
                obj.optString("name"),
                obj.optString("type"),
                obj.optString("subscription_id"),
                obj.optString("server"),
                obj.optInt("port", 1080),
                obj.optString("username"),
                obj.optString("password"),
                obj.optString("value")
            );
        }
    }

    public static final class CardBinding {
        public final String cardId;
        public final String imei;
        public final String proxyId;

        public CardBinding(String cardId, String imei, String proxyId) {
            this.cardId = trim(cardId);
            this.imei = trim(imei);
            this.proxyId = normalizeProxyId(proxyId);
        }

        JSONObject toJson() throws JSONException {
            JSONObject obj = new JSONObject();
            obj.put("card_id", cardId);
            obj.put("imei", imei);
            obj.put("proxy_id", proxyId);
            return obj;
        }

        static CardBinding fromJson(String fallbackCardId, JSONObject obj) {
            if (obj == null) return new CardBinding(fallbackCardId, "", MODE_DIRECT);
            String cid = trim(obj.optString("card_id"));
            return new CardBinding(
                cid.isEmpty() ? fallbackCardId : cid,
                obj.optString("imei"),
                obj.optString("proxy_id")
            );
        }
    }

    public static final class ResolvedRoute {
        public final String effectiveImei;
        public final String proxyId;
        public final ProxyProfile profile; // null when Direct

        public ResolvedRoute(String effectiveImei, String proxyId, ProxyProfile profile) {
            this.effectiveImei = trim(effectiveImei);
            this.proxyId = normalizeProxyId(proxyId);
            this.profile = profile;
        }

        public boolean isDirect() {
            return profile == null || MODE_DIRECT.equals(proxyId);
        }
    }

    public static final class Snapshot {
        public final String defaultImei;
        public final String defaultProxyId;
        public final List<ProxyProfile> profiles;
        public final List<SubscriptionSource> subscriptions;
        public final Map<String, CardBinding> cardBindings;
        public final boolean healthy;

        Snapshot(String defaultImei, String defaultProxyId,
                 List<ProxyProfile> profiles,
                 List<SubscriptionSource> subscriptions,
                 Map<String, CardBinding> cardBindings,
                 boolean healthy) {
            String normDefImei = trim(defaultImei);
            this.defaultImei = normDefImei.isEmpty() ? PRESET_DEFAULT_IMEI : normDefImei;
            this.defaultProxyId = normalizeProxyId(defaultProxyId);
            this.profiles = Collections.unmodifiableList(profiles);
            this.subscriptions = Collections.unmodifiableList(subscriptions);
            this.cardBindings = Collections.unmodifiableMap(cardBindings);
            this.healthy = healthy;
        }

        public ProxyProfile findProfile(String id) {
            String target = trim(id);
            for (ProxyProfile p : profiles) {
                if (p.id.equals(target)) return p;
            }
            return null;
        }

        public SubscriptionSource findSubscription(String id) {
            String target = trim(id);
            for (SubscriptionSource s : subscriptions) {
                if (s.id.equals(target)) return s;
            }
            return null;
        }
    }

    private final EncryptedJsonStore store;

    public LocalProxyPoolStore(Context context) {
        File file = new File(context.getApplicationContext().getNoBackupFilesDir(), FILE_NAME);
        this.store = EncryptedJsonStore.encrypted(file, KEY_ALIAS, MAX_BYTES, "Local proxy pool");
    }

    public LocalProxyPoolStore(EncryptedJsonStore customStore) {
        this.store = customStore;
    }

    public static LocalProxyPoolStore inMemory() {
        return new LocalProxyPoolStore(new EncryptedJsonStore(new EncryptedJsonStore.InMemoryBackend(), "Local proxy pool"));
    }

    public boolean isHealthy() {
        return store.isHealthy();
    }

    public String healthError() {
        return store.healthError();
    }

    public void requireHealthy() throws PoolUnreadableException {
        if (!store.isHealthy()) {
            String err = store.healthError();
            throw new PoolUnreadableException("Local proxy pool storage is unreadable"
                + (err.isEmpty() ? "" : " (" + err + ")") + "; refusing Direct fallback");
        }
    }

    public Snapshot snapshot() {
        boolean healthy = store.isHealthy();
        JSONObject root = store.snapshot();
        String rawDefImei = trim(root.optString("default_imei"));
        String defProxy = normalizeProxyId(root.optString("default_proxy_id", MODE_DIRECT));

        List<ProxyProfile> profiles = new ArrayList<>();
        JSONArray profArr = root.optJSONArray("profiles");
        if (profArr != null) {
            for (int i = 0; i < profArr.length(); i++) {
                ProxyProfile p = ProxyProfile.fromJson(profArr.optJSONObject(i));
                if (p != null) profiles.add(p);
            }
        }

        List<SubscriptionSource> subscriptions = new ArrayList<>();
        JSONArray subArr = root.optJSONArray("subscriptions");
        if (subArr != null) {
            for (int i = 0; i < subArr.length(); i++) {
                SubscriptionSource s = SubscriptionSource.fromJson(subArr.optJSONObject(i));
                if (s != null) subscriptions.add(s);
            }
        }

        Map<String, String> legacyImeiMap = new LinkedHashMap<>();
        JSONObject legacyImeiObj = root.optJSONObject("imei_bindings");
        if (legacyImeiObj != null) {
            Iterator<String> keys = legacyImeiObj.keys();
            while (keys.hasNext()) {
                String k = trim(keys.next());
                if (!k.isEmpty()) {
                    legacyImeiMap.put(k, normalizeProxyId(legacyImeiObj.optString(k)));
                }
            }
        }

        Map<String, CardBinding> cardMap = new LinkedHashMap<>();
        JSONObject cardObj = root.optJSONObject("card_bindings");
        if (cardObj != null) {
            Iterator<String> keys = cardObj.keys();
            while (keys.hasNext()) {
                String k = trim(keys.next());
                if (!k.isEmpty()) {
                    CardBinding cb = CardBinding.fromJson(k, cardObj.optJSONObject(k));
                    // One-way migration from older v1 encrypted files that stored egress only under imei_bindings.
                    if (MODE_DIRECT.equals(cb.proxyId) && !cb.imei.isEmpty()) {
                        String migrated = legacyImeiMap.get(cb.imei);
                        if (migrated != null && !MODE_DIRECT.equals(migrated)) {
                            cb = new CardBinding(cb.cardId, cb.imei, migrated);
                        }
                    }
                    cardMap.put(k, cb);
                }
            }
        }
        if (MODE_DIRECT.equals(defProxy) && !rawDefImei.isEmpty()) {
            String migratedDef = legacyImeiMap.get(rawDefImei);
            if (migratedDef != null && !MODE_DIRECT.equals(migratedDef)) {
                defProxy = migratedDef;
            }
        }

        return new Snapshot(rawDefImei, defProxy, profiles, subscriptions, cardMap, healthy);
    }

    private interface CheckedMutator {
        boolean mutate(JSONObject root) throws IOException, JSONException;
    }

    private void updateChecked(CheckedMutator mutator) throws IOException {
        requireHealthy();
        try {
            store.update(root -> {
                try {
                    return mutator.mutate(root);
                } catch (IOException ioEx) {
                    throw new UncheckedIOException(ioEx);
                }
            });
        } catch (UncheckedIOException wrapped) {
            IOException cause = wrapped.getCause();
            throw cause != null ? cause : new IOException(wrapped.getMessage(), wrapped);
        }
    }

    /**
     * Atomically migrates ALL legacy v1 imei_bindings entries onto matching
     * card_bindings[*] and default_proxy_id before removing imei_bindings so
     * editing one SIM never discards another SIM's legacy proxy mapping.
     */
    private static boolean migrateLegacyImeiBindingsInPlace(JSONObject root) throws JSONException {
        JSONObject legacyImeiObj = root.optJSONObject("imei_bindings");
        if (legacyImeiObj == null) {
            return false;
        }
        Map<String, String> legacy = new LinkedHashMap<>();
        Iterator<String> legacyKeys = legacyImeiObj.keys();
        while (legacyKeys.hasNext()) {
            String k = trim(legacyKeys.next());
            if (!k.isEmpty()) {
                legacy.put(k, normalizeProxyId(legacyImeiObj.optString(k)));
            }
        }
        if (!legacy.isEmpty()) {
            JSONObject cardObj = root.optJSONObject("card_bindings");
            if (cardObj != null) {
                List<String> keys = new ArrayList<>();
                Iterator<String> it = cardObj.keys();
                while (it.hasNext()) keys.add(it.next());
                for (String key : keys) {
                    String cleanKey = trim(key);
                    if (cleanKey.isEmpty()) continue;
                    CardBinding cb = CardBinding.fromJson(cleanKey, cardObj.optJSONObject(key));
                    if (MODE_DIRECT.equals(cb.proxyId) && !cb.imei.isEmpty()) {
                        String migrated = legacy.get(cb.imei);
                        if (migrated != null && !MODE_DIRECT.equals(migrated)) {
                            cardObj.put(cleanKey, new CardBinding(cb.cardId, cb.imei, migrated).toJson());
                        }
                    }
                }
                root.put("card_bindings", cardObj);
            }
            String rawDefImei = trim(root.optString("default_imei"));
            String defProxy = normalizeProxyId(root.optString("default_proxy_id", MODE_DIRECT));
            if (MODE_DIRECT.equals(defProxy) && !rawDefImei.isEmpty()) {
                String migratedDef = legacy.get(rawDefImei);
                if (migratedDef != null && !MODE_DIRECT.equals(migratedDef)) {
                    root.put("default_proxy_id", migratedDef);
                }
            }
        }
        root.remove("imei_bindings");
        return true;
    }

    private static boolean findProfileInRoot(JSONObject root, String profileId) {
        JSONArray arr = root.optJSONArray("profiles");
        if (arr == null) return false;
        for (int i = 0; i < arr.length(); i++) {
            JSONObject item = arr.optJSONObject(i);
            if (item != null && profileId.equals(trim(item.optString("id")))) {
                return true;
            }
        }
        return false;
    }

    private static boolean isProfileBoundInRoot(JSONObject root, String profileId) {
        String id = trim(profileId);
        if (id.isEmpty() || MODE_DIRECT.equalsIgnoreCase(id)) return false;
        if (id.equals(normalizeProxyId(root.optString("default_proxy_id", MODE_DIRECT)))) {
            return true;
        }
        JSONObject cardObj = root.optJSONObject("card_bindings");
        if (cardObj != null) {
            Iterator<String> keys = cardObj.keys();
            while (keys.hasNext()) {
                JSONObject cb = cardObj.optJSONObject(keys.next());
                if (cb != null && id.equals(normalizeProxyId(cb.optString("proxy_id", MODE_DIRECT)))) {
                    return true;
                }
            }
        }
        return false;
    }

    public void upsertProfile(ProxyProfile profile) throws IOException {
        if (profile == null) throw new IOException("Proxy profile is empty");
        validateProfileBasic(profile);
        updateChecked(root -> {
            migrateLegacyImeiBindingsInPlace(root);
            JSONArray arr = root.optJSONArray("profiles");
            JSONArray next = new JSONArray();
            boolean replaced = false;
            if (arr != null) {
                for (int i = 0; i < arr.length(); i++) {
                    JSONObject item = arr.optJSONObject(i);
                    if (item != null && profile.id.equals(item.optString("id"))) {
                        next.put(profile.toClientProxyJson());
                        replaced = true;
                    } else if (item != null) {
                        next.put(item);
                    }
                }
            }
            if (!replaced) {
                next.put(profile.toClientProxyJson());
            }
            root.put("profiles", next);
            return true;
        });
    }

    public boolean isProfileBound(String profileId) {
        String id = trim(profileId);
        if (id.isEmpty()) return false;
        Snapshot snap = snapshot();
        if (id.equals(snap.defaultProxyId)) return true;
        for (CardBinding cb : snap.cardBindings.values()) {
            if (id.equals(cb.proxyId)) return true;
        }
        return false;
    }

    public void deleteProfile(String profileId) throws IOException {
        String id = trim(profileId);
        if (id.isEmpty()) return;
        updateChecked(root -> {
            migrateLegacyImeiBindingsInPlace(root);
            if (isProfileBoundInRoot(root, id)) {
                throw new IOException("This proxy is currently bound to a local SIM (ICCID) or default local egress. Switch the binding to Direct or remove it first.");
            }
            JSONArray arr = root.optJSONArray("profiles");
            if (arr == null) return false;
            JSONArray next = new JSONArray();
            boolean removed = false;
            for (int i = 0; i < arr.length(); i++) {
                JSONObject item = arr.optJSONObject(i);
                if (item != null && id.equals(item.optString("id"))) {
                    removed = true;
                } else if (item != null) {
                    next.put(item);
                }
            }
            if (!removed) return false;
            root.put("profiles", next);
            return true;
        });
    }

    public void saveLocalBinding(String cardId, String imei, String proxyId) throws IOException {
        String cleanCard = trim(cardId);
        String cleanImei = trim(imei);
        String cleanProxy = normalizeProxyId(proxyId);
        if (!cleanImei.isEmpty() && !isValidImei(cleanImei)) {
            throw new IOException("IMEI must be 15 digits with a valid Luhn check digit");
        }
        updateChecked(root -> {
            migrateLegacyImeiBindingsInPlace(root);
            if (!MODE_DIRECT.equals(cleanProxy) && !findProfileInRoot(root, cleanProxy)) {
                throw new IOException("Selected proxy does not exist in local proxy pool");
            }
            if (!cleanCard.isEmpty()) {
                JSONObject cardObj = root.optJSONObject("card_bindings");
                if (cardObj == null) cardObj = new JSONObject();
                cardObj.put(cleanCard, new CardBinding(cleanCard, cleanImei, cleanProxy).toJson());
                root.put("card_bindings", cardObj);
            } else {
                root.put("default_imei", cleanImei.isEmpty() ? PRESET_DEFAULT_IMEI : cleanImei);
                root.put("default_proxy_id", cleanProxy);
            }
            return true;
        });
    }

    public void removeCardBinding(String cardId) {
        String cleanCard = trim(cardId);
        store.update(root -> {
            boolean changed = migrateLegacyImeiBindingsInPlace(root);
            if (cleanCard.isEmpty()) {
                String curDefImei = trim(root.optString("default_imei"));
                String effDefImei = curDefImei.isEmpty() ? PRESET_DEFAULT_IMEI : curDefImei;
                if (!PRESET_DEFAULT_IMEI.equals(effDefImei)
                    || !MODE_DIRECT.equals(normalizeProxyId(root.optString("default_proxy_id")))) {
                    root.put("default_imei", PRESET_DEFAULT_IMEI);
                    root.put("default_proxy_id", MODE_DIRECT);
                    changed = true;
                }
                return changed;
            }
            JSONObject cardObj = root.optJSONObject("card_bindings");
            if (cardObj != null && cardObj.has(cleanCard)) {
                cardObj.remove(cleanCard);
                root.put("card_bindings", cardObj);
                changed = true;
            }
            return changed;
        });
    }

    public ImportBatchResult importBatchProfiles(List<ProxyProfile> incoming) throws IOException {
        if (incoming == null || incoming.isEmpty()) {
            throw new IOException("Import list is empty");
        }
        for (ProxyProfile raw : incoming) {
            if (raw == null) throw new IOException("Null proxy profile in batch");
            validateProfileBasic(raw);
        }
        final int[] counts = new int[2];
        updateChecked(root -> {
            migrateLegacyImeiBindingsInPlace(root);
            List<ProxyProfile> existing = new ArrayList<>();
            JSONArray arr = root.optJSONArray("profiles");
            if (arr != null) {
                for (int i = 0; i < arr.length(); i++) {
                    ProxyProfile p = ProxyProfile.fromJson(arr.optJSONObject(i));
                    if (p != null) existing.add(p);
                }
            }
            Map<String, Integer> standaloneByEndpoint = new HashMap<>();
            Map<String, Integer> unboundStandaloneByKey = new HashMap<>();
            for (int i = 0; i < existing.size(); i++) {
                ProxyProfile p = existing.get(i);
                if (p.subscriptionId.isEmpty()) {
                    standaloneByEndpoint.put(p.endpointKey(), i);
                    if (!isProfileBoundInRoot(root, p.id)) {
                        unboundStandaloneByKey.put(p.matchKey(), i);
                    }
                }
            }
            int added = 0;
            int updated = 0;
            for (ProxyProfile raw : incoming) {
                ProxyProfile standalone = raw.withIdAndSubscription(raw.id, "");
                String epKey = standalone.endpointKey();
                String nameKey = standalone.matchKey();
                Integer idx = standaloneByEndpoint.get(epKey);
                if (idx == null) {
                    // Never hijack a bound standalone profile by display name when endpoint/credentials differ.
                    idx = unboundStandaloneByKey.get(nameKey);
                }
                if (idx != null) {
                    ProxyProfile prev = existing.get(idx);
                    ProxyProfile nextProf = standalone.withIdAndSubscription(prev.id, "");
                    existing.set(idx, nextProf);
                    standaloneByEndpoint.put(nextProf.endpointKey(), idx);
                    if (!isProfileBoundInRoot(root, prev.id)) {
                        unboundStandaloneByKey.put(nextProf.matchKey(), idx);
                    }
                    updated++;
                } else {
                    String nextId = "proxy-" + UUID.randomUUID().toString().substring(0, 8);
                    ProxyProfile created = standalone.withIdAndSubscription(nextId, "");
                    int newIdx = existing.size();
                    standaloneByEndpoint.put(created.endpointKey(), newIdx);
                    unboundStandaloneByKey.put(created.matchKey(), newIdx);
                    existing.add(created);
                    added++;
                }
            }
            JSONArray nextArr = new JSONArray();
            for (ProxyProfile p : existing) {
                nextArr.put(p.toClientProxyJson());
            }
            root.put("profiles", nextArr);
            counts[0] = added;
            counts[1] = updated;
            return true;
        });
        return new ImportBatchResult(counts[0], counts[1]);
    }

    public SubscriptionSource syncSubscription(String subId, String name, String url,
                                               List<ProxyProfile> incoming) throws IOException {
        return syncSubscriptionInternal(subId, false, 0L, name, url, incoming);
    }

    /**
     * Conditionally refreshes an existing subscription only if it still exists at
     * {@code expectedRevision}. Prevents a late in-flight sync from resurrecting
     * a deleted subscription or overwriting a newer refresh.
     */
    public SubscriptionSource syncExistingSubscription(String subId, long expectedRevision,
                                                       String name, String url,
                                                       List<ProxyProfile> incoming) throws IOException {
        if (trim(subId).isEmpty()) {
            throw new SubscriptionDeletedException("Subscription no longer exists");
        }
        return syncSubscriptionInternal(subId, true, expectedRevision, name, url, incoming);
    }

    private SubscriptionSource syncSubscriptionInternal(String subId, boolean requireExisting,
                                                        long expectedRevision,
                                                        String name, String url,
                                                        List<ProxyProfile> incoming) throws IOException {
        String cleanUrl = trim(url);
        if (cleanUrl.isEmpty()) {
            throw new IOException("Subscription URL is required");
        }
        if (incoming == null || incoming.isEmpty()) {
            throw new IOException("Subscription returned no valid proxy nodes");
        }
        for (ProxyProfile raw : incoming) {
            if (raw == null) throw new IOException("Null proxy profile in subscription");
            validateProfileBasic(raw);
        }
        final SubscriptionSource[] saved = new SubscriptionSource[1];
        updateChecked(root -> {
            migrateLegacyImeiBindingsInPlace(root);
            String effectiveSubId = trim(subId);
            if (effectiveSubId.isEmpty()) {
                effectiveSubId = "sub-" + UUID.randomUUID().toString().substring(0, 8);
            }

            // Locate existing subscription record & enforce conditional revision check if requested.
            JSONArray subArr = root.optJSONArray("subscriptions");
            SubscriptionSource existingSub = null;
            if (subArr != null) {
                for (int i = 0; i < subArr.length(); i++) {
                    SubscriptionSource item = SubscriptionSource.fromJson(subArr.optJSONObject(i));
                    if (item != null && effectiveSubId.equals(item.id)) {
                        existingSub = item;
                        break;
                    }
                }
            }
            if (requireExisting) {
                if (existingSub == null) {
                    throw new SubscriptionDeletedException("Subscription was removed while syncing; result discarded");
                }
                if (expectedRevision > 0L && existingSub.revision != expectedRevision) {
                    throw new SubscriptionDeletedException("Subscription was updated concurrently; stale sync discarded");
                }
            }

            List<ProxyProfile> keptOthers = new ArrayList<>();
            Map<String, ProxyProfile> oldSubByEndpoint = new LinkedHashMap<>();
            Map<String, ProxyProfile> oldUnboundSubByKey = new LinkedHashMap<>();
            Map<String, ProxyProfile> oldSubById = new LinkedHashMap<>();
            JSONArray arr = root.optJSONArray("profiles");
            if (arr != null) {
                for (int i = 0; i < arr.length(); i++) {
                    ProxyProfile p = ProxyProfile.fromJson(arr.optJSONObject(i));
                    if (p == null) continue;
                    if (effectiveSubId.equals(p.subscriptionId)) {
                        oldSubByEndpoint.put(p.endpointKey(), p);
                        if (!isProfileBoundInRoot(root, p.id)) {
                            oldUnboundSubByKey.put(p.matchKey(), p);
                        }
                        oldSubById.put(p.id, p);
                    } else {
                        keptOthers.add(p);
                    }
                }
            }

            Set<String> seenNewIds = new HashSet<>();
            List<ProxyProfile> synced = new ArrayList<>(incoming.size());
            for (ProxyProfile raw : incoming) {
                ProxyProfile candidate = raw.withIdAndSubscription("", effectiveSubId);
                // Match bound nodes strictly by unambiguous canonical endpoint/payload so a modified feed
                // can NEVER silently remap a SIM-bound node ID to a different proxy server by display name!
                ProxyProfile prev = oldSubByEndpoint.get(candidate.endpointKey());
                if (prev == null || seenNewIds.contains(prev.id)) {
                    ProxyProfile byName = oldUnboundSubByKey.get(candidate.matchKey());
                    if (byName != null && !seenNewIds.contains(byName.id)) {
                        prev = byName;
                    } else {
                        prev = null;
                    }
                }
                String nextId = (prev != null && !seenNewIds.contains(prev.id))
                    ? prev.id : ("proxy-" + UUID.randomUUID().toString().substring(0, 8));
                ProxyProfile finalProf = candidate.withIdAndSubscription(nextId, effectiveSubId);
                seenNewIds.add(finalProf.id);
                synced.add(finalProf);
            }

            // Retain any previously bound subscription node whose exact endpoint vanished or changed
            // upstream by detaching it intact into a standalone profile so active SIM bindings stay pinned.
            for (ProxyProfile old : oldSubById.values()) {
                if (!seenNewIds.contains(old.id) && isProfileBoundInRoot(root, old.id)) {
                    keptOthers.add(old.withIdAndSubscription(old.id, ""));
                }
            }

            JSONArray nextProfiles = new JSONArray();
            for (ProxyProfile p : keptOthers) nextProfiles.put(p.toClientProxyJson());
            for (ProxyProfile p : synced) nextProfiles.put(p.toClientProxyJson());
            root.put("profiles", nextProfiles);

            long nextRev = existingSub == null ? 1L : (existingSub.revision + 1L);
            SubscriptionSource nextSub = new SubscriptionSource(
                effectiveSubId, name, cleanUrl, Instant.now().toString(), synced.size(), "", nextRev
            );
            JSONArray nextSubs = new JSONArray();
            boolean replaced = false;
            if (subArr != null) {
                for (int i = 0; i < subArr.length(); i++) {
                    JSONObject item = subArr.optJSONObject(i);
                    if (item == null) continue;
                    if (effectiveSubId.equals(trim(item.optString("id")))) {
                        nextSubs.put(nextSub.toJson());
                        replaced = true;
                    } else {
                        nextSubs.put(item);
                    }
                }
            }
            if (!replaced) {
                nextSubs.put(nextSub.toJson());
            }
            root.put("subscriptions", nextSubs);
            saved[0] = nextSub;
            return true;
        });
        return saved[0];
    }

    public void recordSubscriptionError(String subId, String redactedError) {
        recordSubscriptionError(subId, 0L, redactedError);
    }

    /**
     * Records a redacted sync failure ONLY if the subscription still exists and matches
     * {@code expectedRevision} (when > 0), preventing late failures from overwriting a newer
     * successful sync.
     */
    public boolean recordSubscriptionError(String subId, long expectedRevision, String redactedError) {
        String target = trim(subId);
        if (target.isEmpty() || !store.isHealthy()) return false;
        final boolean[] recorded = new boolean[1];
        store.update(root -> {
            JSONArray subArr = root.optJSONArray("subscriptions");
            if (subArr == null) return false;
            boolean changed = false;
            JSONArray next = new JSONArray();
            for (int i = 0; i < subArr.length(); i++) {
                JSONObject item = subArr.optJSONObject(i);
                if (item == null) continue;
                if (target.equals(trim(item.optString("id")))) {
                    SubscriptionSource prev = SubscriptionSource.fromJson(item);
                    if (prev != null) {
                        if (expectedRevision > 0L && prev.revision != expectedRevision) {
                            return false;
                        }
                        SubscriptionSource updated = new SubscriptionSource(
                            prev.id, prev.name, prev.url, prev.updatedAt, prev.nodeCount,
                            trim(redactedError), prev.revision
                        );
                        next.put(updated.toJson());
                        changed = true;
                        continue;
                    }
                }
                next.put(item);
            }
            if (changed) {
                root.put("subscriptions", next);
                recorded[0] = true;
            }
            return changed;
        });
        return recorded[0];
    }

    public DeleteSubscriptionResult deleteSubscription(String subId) throws IOException {
        String target = trim(subId);
        if (target.isEmpty()) return new DeleteSubscriptionResult(0, 0);
        final int[] counts = new int[2];
        updateChecked(root -> {
            migrateLegacyImeiBindingsInPlace(root);
            JSONArray subArr = root.optJSONArray("subscriptions");
            JSONArray nextSubs = new JSONArray();
            if (subArr != null) {
                for (int i = 0; i < subArr.length(); i++) {
                    JSONObject item = subArr.optJSONObject(i);
                    if (item != null && !target.equals(trim(item.optString("id")))) {
                        nextSubs.put(item);
                    }
                }
            }
            root.put("subscriptions", nextSubs);

            JSONArray profArr = root.optJSONArray("profiles");
            JSONArray nextProfs = new JSONArray();
            int removed = 0;
            int keptBound = 0;
            if (profArr != null) {
                for (int i = 0; i < profArr.length(); i++) {
                    ProxyProfile p = ProxyProfile.fromJson(profArr.optJSONObject(i));
                    if (p == null) continue;
                    if (!target.equals(p.subscriptionId)) {
                        nextProfs.put(p.toClientProxyJson());
                        continue;
                    }
                    if (isProfileBoundInRoot(root, p.id)) {
                        nextProfs.put(p.withIdAndSubscription(p.id, "").toClientProxyJson());
                        keptBound++;
                    } else {
                        removed++;
                    }
                }
            }
            root.put("profiles", nextProfs);
            counts[0] = removed;
            counts[1] = keptBound;
            return true;
        });
        return new DeleteSubscriptionResult(counts[0], counts[1]);
    }

    /**
     * Resolves the mandatory 15-digit registration IMEI and bound egress proxy
     * profile strictly by SIM ICCID (CardID), falling back to default / built-in
     * {@link #PRESET_DEFAULT_IMEI} when not customized per-card. IMEI never
     * indexes or overrides egress routing.
     * Mirrors clientproxy.PoolConfig.ResolveForCard (fail-closed if storage is
     * unreadable or a bound non-direct profile is missing).
     */
    public ResolvedRoute resolveForCard(String cardId, String explicitImei) throws IOException {
        requireHealthy();
        Snapshot snap = snapshot();
        String cleanCard = trim(cardId);
        String cleanExplicit = trim(explicitImei);

        CardBinding cb = cleanCard.isEmpty() ? null : snap.cardBindings.get(cleanCard);
        String effectiveImei;
        if (!cleanExplicit.isEmpty()) {
            effectiveImei = cleanExplicit;
        } else if (cb != null && !cb.imei.isEmpty()) {
            effectiveImei = cb.imei;
        } else if (!snap.defaultImei.isEmpty()) {
            effectiveImei = snap.defaultImei;
        } else {
            effectiveImei = PRESET_DEFAULT_IMEI;
        }
        if (!isValidImei(effectiveImei)) {
            throw new IOException("Invalid configured local IMEI: " + effectiveImei);
        }

        String proxyId = normalizeProxyId(cb != null ? cb.proxyId : snap.defaultProxyId);
        if (MODE_DIRECT.equals(proxyId)) {
            return new ResolvedRoute(effectiveImei, MODE_DIRECT, null);
        }
        ProxyProfile profile = snap.findProfile(proxyId);
        if (profile == null) {
            throw new IOException("Bound local proxy (" + proxyId + ") is missing from proxy pool; refusing direct fallback");
        }
        return new ResolvedRoute(effectiveImei, proxyId, profile);
    }

    public static void validateProfileBasic(ProxyProfile p) throws IOException {
        if (TYPE_SOCKS5.equals(p.type)) {
            if (p.server.isEmpty() || p.port < 1 || p.port > 65535) {
                throw new IOException("Enter a valid SOCKS5 server address and port (1-65535)");
            }
            if (p.username.isEmpty() && !p.password.isEmpty()) {
                throw new IOException("SOCKS5 username is required when a password is set");
            }
            return;
        }
        if (p.value.isEmpty()) {
            throw new IOException("Paste a node link (ss://, socks5://, trojan://, vless://, vmess://) or sing-box outbound JSON");
        }
        String[] lines = p.value.split("\\r?\\n");
        int hops = 0;
        for (String raw : lines) {
            String ln = raw.trim();
            if (ln.isEmpty()) continue;
            hops++;
            if (ln.startsWith("{")) continue;
            String lower = ln.toLowerCase(Locale.ROOT);
            if (!lower.startsWith("ss://")
                && !lower.startsWith("socks5://")
                && !lower.startsWith("socks://")
                && !lower.startsWith("socks5h://")
                && !lower.startsWith("trojan://")
                && !lower.startsWith("vless://")
                && !lower.startsWith("vmess://")) {
                throw new IOException("Unsupported node scheme; use ss://, socks5://, trojan://, vless://, vmess://, or JSON");
            }
        }
        if (hops == 0 || hops > 4) {
            throw new IOException("Node profile must contain between 1 and 4 hops");
        }
    }

    public static boolean isValidImei(String raw) {
        String s = trim(raw);
        if (s.length() != 15) return false;
        int sum = 0;
        for (int i = 0; i < 15; i++) {
            char c = s.charAt(i);
            if (c < '0' || c > '9') return false;
            int d = c - '0';
            if (i % 2 == 1) {
                d *= 2;
                if (d > 9) d -= 9;
            }
            sum += d;
        }
        return sum % 10 == 0;
    }

    public static String generateValidImei() {
        StringBuilder sb = new StringBuilder(15);
        sb.append("35824005");
        for (int i = 0; i < 6; i++) {
            sb.append((char) ('0' + RNG.nextInt(10)));
        }
        int sum = 0;
        for (int i = 0; i < 14; i++) {
            int d = sb.charAt(i) - '0';
            if (i % 2 == 1) {
                d *= 2;
                if (d > 9) d -= 9;
            }
            sum += d;
        }
        int check = (10 - (sum % 10)) % 10;
        sb.append((char) ('0' + check));
        return sb.toString();
    }

    public static String normalizeProxyId(String raw) {
        String v = trim(raw);
        return (v.isEmpty() || MODE_DIRECT.equalsIgnoreCase(v)) ? MODE_DIRECT : v;
    }

    private static String trim(String s) {
        return s == null ? "" : s.trim();
    }
}
