package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.storage.EncryptedJsonStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.net.URI;
import java.net.URLDecoder;
import java.security.SecureRandom;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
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
    private static final int MAX_BYTES = 128 * 1024;
    private static final SecureRandom RNG = new SecureRandom();

    public static final class ProxyProfile {
        public final String id;
        public final String name;
        public final String type; // "socks5" | "node"
        public final String server;
        public final int port;
        public final String username;
        public final String password;
        public final String value;

        public ProxyProfile(String id, String name, String type,
                            String server, int port, String username, String password,
                            String value) {
            String normId = trim(id);
            this.id = normId.isEmpty() ? "proxy-" + UUID.randomUUID().toString().substring(0, 8) : normId;
            String normType = trim(type).toLowerCase(Locale.ROOT);
            if (!TYPE_SOCKS5.equals(normType) && !TYPE_NODE.equals(normType)) {
                normType = !trim(value).isEmpty() ? TYPE_NODE : TYPE_SOCKS5;
            }
            this.type = normType;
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

        static ProxyProfile fromJson(JSONObject obj) {
            if (obj == null) return null;
            return new ProxyProfile(
                obj.optString("id"),
                obj.optString("name"),
                obj.optString("type"),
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
        public final Map<String, CardBinding> cardBindings;

        Snapshot(String defaultImei, String defaultProxyId,
                 List<ProxyProfile> profiles,
                 Map<String, CardBinding> cardBindings) {
            String normDefImei = trim(defaultImei);
            this.defaultImei = normDefImei.isEmpty() ? PRESET_DEFAULT_IMEI : normDefImei;
            this.defaultProxyId = normalizeProxyId(defaultProxyId);
            this.profiles = Collections.unmodifiableList(profiles);
            this.cardBindings = Collections.unmodifiableMap(cardBindings);
        }

        public ProxyProfile findProfile(String id) {
            String target = trim(id);
            for (ProxyProfile p : profiles) {
                if (p.id.equals(target)) return p;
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

    public Snapshot snapshot() {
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

        return new Snapshot(rawDefImei, defProxy, profiles, cardMap);
    }

    public void upsertProfile(ProxyProfile profile) throws IOException {
        if (profile == null) throw new IOException("Proxy profile is empty");
        validateProfileBasic(profile);
        store.update(root -> {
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
        if (isProfileBound(id)) {
            throw new IOException("This proxy is currently bound to a local SIM (ICCID) or default local egress. Switch the binding to Direct or remove it first.");
        }
        store.update(root -> {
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
        if (!MODE_DIRECT.equals(cleanProxy) && snapshot().findProfile(cleanProxy) == null) {
            throw new IOException("Selected proxy does not exist in local proxy pool");
        }
        store.update(root -> {
            root.remove("imei_bindings");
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
            boolean changed = root.remove("imei_bindings") != null;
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

    /**
     * Resolves the mandatory 15-digit registration IMEI and bound egress proxy
     * profile strictly by SIM ICCID (CardID), falling back to default / built-in
     * {@link #PRESET_DEFAULT_IMEI} when not customized per-card. IMEI never
     * indexes or overrides egress routing.
     * Mirrors clientproxy.PoolConfig.ResolveForCard (fail-closed if a bound
     * non-direct profile is missing).
     */
    public ResolvedRoute resolveForCard(String cardId, String explicitImei) throws IOException {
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
