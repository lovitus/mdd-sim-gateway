package com.lovitus.mddagent;

import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Deterministic CoreBridgeClient fake for instrumentation tests covering local eSIM profiles,
 * retained notifications, and local VoWiFi registration/calls/SMS without JNI or live carrier I/O.
 */
public final class FakeMddCoreBridge implements UsbReaderArbiter.CoreBridgeClient {
    public static final String DEFAULT_EID = "89049032001001234500012345678901";

    public static final class Profile {
        public final String iccid;
        public String state;
        public String nickname;
        public final String spn;
        public final String profileName;

        public Profile(String iccid, String state, String nickname, String spn, String profileName) {
            this.iccid = iccid;
            this.state = state;
            this.nickname = nickname;
            this.spn = spn;
            this.profileName = profileName;
        }
    }

    private final AtomicLong nextHandle = new AtomicLong(1000L);
    private final Map<String, Profile> profiles = Collections.synchronizedMap(new LinkedHashMap<>());
    private final Map<Long, JSONObject> cardNotifications = Collections.synchronizedMap(new LinkedHashMap<>());
    private final List<String> sentDtmf = Collections.synchronizedList(new ArrayList<>());
    private final List<String> sentSms = Collections.synchronizedList(new ArrayList<>());
    private final AtomicLong nextSeq = new AtomicLong(10L);

    private volatile MddCoreBridge.EventCallbacks latestEvents;
    private volatile boolean registered;
    private volatile String activeCallId = "";
    private volatile boolean replayShouldFail;

    public FakeMddCoreBridge() {
        profiles.put("8944110000000002420", new Profile(
            "8944110000000002420", "enabled", "UK Main", "Carrier UK", "Pay Monthly"));
        profiles.put("8933100000000008811", new Profile(
            "8933100000000008811", "disabled", "FR Travel", "Carrier FR", "Travel Data 10GB"));
    }

    public Map<String, Profile> profiles() {
        return profiles;
    }

    public void setReplayShouldFail(boolean fail) {
        this.replayShouldFail = fail;
    }

    public List<String> sentDtmf() {
        return sentDtmf;
    }

    public List<String> sentSms() {
        return sentSms;
    }

    public void emitIncomingLocalCall(String callId, String caller) {
        if (latestEvents != null) {
            latestEvents.onEvent(Json.obj(
                "kind", "incoming_call",
                "call_id", callId,
                "caller", caller
            ).toString());
        }
    }

    public void emitIncomingLocalSms(String messageId, String sender, String body) {
        if (latestEvents != null) {
            latestEvents.onEvent(Json.obj(
                "kind", "sms_received",
                "message_id", messageId,
                "sender", sender,
                "body", body
            ).toString());
        }
    }

    @Override
    public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                            MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
        this.latestEvents = events;
        return nextHandle.incrementAndGet();
    }

    @Override public void destroyRuntime(long handle) {}
    @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }

    @Override
    public String simReadIdentity(long handle) {
        return Json.obj(
            "ok", true,
            "iccid", "8944110000000002420",
            "imsi", "234150000000001",
            "mcc", "234",
            "mnc", "15",
            "msisdn", "+447700900123",
            "ef_spn", "Vodafone UK",
            "ef_gid1", "00",
            "epdg_fqdn", "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org"
        ).toString();
    }

    @Override
    public String esimListProfiles(long handle) {
        JSONArray arr = new JSONArray();
        synchronized (profiles) {
            for (Profile p : profiles.values()) {
                arr.put(Json.obj(
                    "iccid", p.iccid,
                    "state", p.state,
                    "nickname", p.nickname,
                    "service_provider_name", p.spn,
                    "profile_name", p.profileName
                ));
            }
        }
        return Json.obj(
            "ok", true,
            "eid", DEFAULT_EID,
            "default_smdp", "smdp.carrier.test",
            "free_nvm_bytes", 131072,
            "aid_hex", "A0000005591010FFFFFFFF8900000100",
            "firmware", "4.3.0",
            "profiles", arr
        ).toString();
    }

    @Override
    public String esimSetProfileState(long handle, String iccid, boolean enabled) {
        synchronized (profiles) {
            if (enabled) {
                for (Profile p : profiles.values()) {
                    p.state = "disabled";
                }
            }
            Profile target = profiles.get(iccid);
            if (target == null) {
                return Json.obj("ok", false, "error", "Profile not found").toString();
            }
            target.state = enabled ? "enabled" : "disabled";
        }
        return "{\"ok\":true}";
    }

    @Override
    public String esimSetNickname(long handle, String requestJson) {
        try {
            JSONObject req = new JSONObject(requestJson);
            String iccid = req.optString("iccid", "");
            String nickname = req.optString("nickname", "");
            synchronized (profiles) {
                Profile target = profiles.get(iccid);
                if (target == null) {
                    return Json.obj("ok", false, "error", "Profile not found").toString();
                }
                target.nickname = nickname;
            }
            return "{\"ok\":true}";
        } catch (JSONException e) {
            return Json.obj("ok", false, "error", e.getMessage()).toString();
        }
    }

    @Override
    public String esimDeleteProfile(long handle, String iccid) {
        Profile removed;
        synchronized (profiles) {
            Profile existing = profiles.get(iccid);
            if (existing == null) return Json.obj("ok", false, "error", "Profile missing").toString();
            if ("enabled".equalsIgnoreCase(existing.state)) {
                return Json.obj("ok", false, "error", "Disable profile before physical deletion").toString();
            }
            removed = profiles.remove(iccid);
        }
        long seq = nextSeq.incrementAndGet();
        JSONObject notif = Json.obj(
            "sequence_number", seq,
            "event", "delete",
            "iccid", removed.iccid,
            "address", "smdp.carrier.test",
            "pending_notification_b64", "AQIDBA=="
        );
        cardNotifications.put(seq, notif);
        return Json.obj("ok", true, "notification", notif).toString();
    }

    @Override
    public String esimListNotifications(long handle) {
        JSONArray arr = new JSONArray();
        synchronized (cardNotifications) {
            for (JSONObject n : cardNotifications.values()) {
                arr.put(n);
            }
        }
        return Json.obj("ok", true, "notifications", arr).toString();
    }

    @Override
    public String esimReplayNotification(long handle, String requestJson) {
        if (replayShouldFail) {
            return Json.obj("ok", false, "error", "SM-DP+ transient error").toString();
        }
        try {
            JSONObject req = new JSONObject(requestJson);
            long seq = req.optLong("sequence_number", -1L);
            cardNotifications.remove(seq);
        } catch (JSONException ignored) {
        }
        return Json.obj("ok", true, "acknowledged", true).toString();
    }

    @Override
    public String esimRemoveNotification(long handle, long sequenceNumber) {
        cardNotifications.remove(sequenceNumber);
        return "{\"ok\":true}";
    }

    @Override
    public String esimDownloadProfile(long handle, String requestJson) {
        if (latestEvents != null) {
            latestEvents.onEvent("{\"kind\":\"esim_download_progress\",\"stage\":\"authenticate_server\"}");
            latestEvents.onEvent("{\"kind\":\"esim_download_progress\",\"stage\":\"install\"}");
        }
        String iccid = "8944110000000007777";
        profiles.put(iccid, new Profile(iccid, "disabled", "Downloaded eSIM", "Carrier Three", "Instant Plan"));
        return Json.obj(
            "ok", true,
            "iccid", iccid,
            "service_provider_name", "Carrier Three",
            "profile_name", "Instant Plan"
        ).toString();
    }

    @Override
    public String vowifiResolveCarrierCompat(String configJson) {
        return Json.obj(
            "ok", true,
            "profile_name", "UK Vodafone (234-15)",
            "score", 10,
            "ims_apn", "ims",
            "pdn_family", "dual",
            "sip_network", "tcp",
            "codec", "AMR-WB",
            "user_equals_phone", true
        ).toString();
    }

    @Override
    public String proxyPoolOp(String requestJson) {
        try {
            JSONObject req = requestJson == null || requestJson.isEmpty() ? new JSONObject() : new JSONObject(requestJson);
            String action = req.optString("action", "");
            if ("parse_batch".equals(action) || "fetch_subscription".equals(action)) {
                String subId = req.optString("sub_id", "");
                String prefix = req.optString("name_prefix", "");
                String payload = "fetch_subscription".equals(action)
                    ? "socks5://198.51.100.10:1080#UK-Sub-Node"
                    : req.optString("payload", "");
                if ("fetch_subscription".equals(action)) {
                    String url = req.optString("url", "").trim();
                    if (!url.startsWith("http://") && !url.startsWith("https://")) {
                        return Json.obj("ok", false, "error", "Invalid subscription URL").toString();
                    }
                }
                JSONArray parsed = new JSONArray();
                int skipped = 0;
                for (String raw : payload.split("\\r?\\n")) {
                    String line = raw.trim();
                    if (line.isEmpty() || line.startsWith("#")) continue;
                    String lower = line.toLowerCase(java.util.Locale.ROOT);
                    if (lower.startsWith("ss://") || lower.startsWith("socks5://")
                            || lower.startsWith("socks://") || lower.startsWith("trojan://")
                            || lower.startsWith("vless://") || lower.startsWith("vmess://")
                            || line.startsWith("{")) {
                        String name = "Imported Node " + (parsed.length() + 1);
                        int hash = line.lastIndexOf('#');
                        if (hash > 0 && hash + 1 < line.length()) {
                            name = line.substring(hash + 1).trim();
                        }
                        if (!prefix.isEmpty()) name = prefix + " · " + name;
                        JSONObject prof = Json.obj(
                            "name", name,
                            "type", "node",
                            "subscription_id", subId,
                            "value", line
                        );
                        parsed.put(prof);
                    } else {
                        skipped++;
                    }
                }
                if (parsed.length() == 0) {
                    return Json.obj("ok", false, "error", "No valid proxy nodes parsed", "skipped", skipped).toString();
                }
                return Json.obj("ok", true, "profiles", parsed, "skipped", skipped).toString();
            }
            if ("batch_test".equals(action)) {
                JSONArray profs = req.optJSONArray("profiles");
                JSONObject results = new JSONObject();
                if (profs != null) {
                    for (int i = 0; i < profs.length(); i++) {
                        JSONObject p = profs.optJSONObject(i);
                        if (p == null) continue;
                        String pid = p.optString("id", "idx-" + i);
                        results.put(pid, Json.obj(
                            "ok", true,
                            "udp_ok", true,
                            "latency_ms", 42 + i * 7,
                            "exit_ip", "198.51.100." + (10 + i),
                            "exit_country", "GB"
                        ));
                    }
                }
                return Json.obj("ok", true, "results", results).toString();
            }
            return Json.obj("ok", false, "error", "Unsupported proxy pool op: " + action).toString();
        } catch (JSONException e) {
            return Json.obj("ok", false, "error", e.getMessage()).toString();
        }
    }

    @Override
    public String vowifiRegister(long handle, String configJson) {
        long attemptId = 0L;
        try {
            if (configJson != null && !configJson.isEmpty()) {
                attemptId = new JSONObject(configJson).optLong("attempt_id", 0L);
            }
        } catch (JSONException ignored) {
        }
        registered = true;
        JSONObject status = Json.obj(
            "state", "registered",
            "code", "ims_200",
            "tunnel_ready", true,
            "ims_registered", true,
            "voice_available", true,
            "messaging_available", true,
            "local_ip", "10.88.0.2",
            "pdn_family", "v4",
            "epdg_address", "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org"
        );
        if (latestEvents != null) {
            try {
                JSONObject ev = new JSONObject(status.toString());
                ev.put("kind", "registration_state");
                if (attemptId > 0L) ev.put("attempt_id", attemptId);
                latestEvents.onEvent(ev.toString());
            } catch (JSONException ignored) {
            }
        }
        return Json.obj("ok", true, "status", status, "attempt_id", attemptId).toString();
    }

    @Override
    public String vowifiUnregister(long handle) {
        registered = false;
        activeCallId = "";
        return "{\"ok\":true}";
    }

    @Override
    public String vowifiStatus(long handle) {
        return Json.obj(
            "state", registered ? "registered" : "stopped",
            "code", registered ? "ims_200" : "stopped",
            "tunnel_ready", registered,
            "ims_registered", registered,
            "voice_available", registered,
            "messaging_available", registered,
            "local_ip", registered ? "10.88.0.2" : "",
            "epdg_address", registered ? "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org" : ""
        ).toString();
    }

    @Override
    public String vowifiDial(long handle, String callId, String callee) {
        activeCallId = callId;
        if (latestEvents != null) {
            latestEvents.onEvent(Json.obj("kind", "call_active", "call_id", callId, "callee", callee).toString());
        }
        return Json.obj("ok", true, "call_id", callId).toString();
    }

    @Override
    public String vowifiAnswer(long handle, String callId) {
        activeCallId = callId;
        if (latestEvents != null) {
            latestEvents.onEvent(Json.obj("kind", "call_active", "call_id", callId).toString());
        }
        return "{\"ok\":true}";
    }

    @Override
    public String vowifiReject(long handle, String callId) {
        return "{\"ok\":true}";
    }

    @Override
    public String vowifiHangup(long handle, String callId) {
        activeCallId = "";
        if (latestEvents != null) {
            latestEvents.onEvent(Json.obj("kind", "call_ended", "call_id", callId, "status", "ended").toString());
        }
        return Json.obj("ok", true, "status", Json.obj("ending_unknown", false)).toString();
    }

    @Override
    public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) {
        sentDtmf.add(signal);
        return "{\"ok\":true}";
    }

    @Override
    public String vowifiSendSms(long handle, String messageId, String recipient, String body) {
        sentSms.add(recipient + ":" + body);
        return Json.obj("ok", true, "message_id", messageId).toString();
    }

    @Override
    public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) {
        return length;
    }
}
