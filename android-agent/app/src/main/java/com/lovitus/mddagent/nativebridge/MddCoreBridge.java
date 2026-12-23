package com.lovitus.mddagent.nativebridge;

import android.content.Context;
import android.net.ConnectivityManager;
import android.net.LinkProperties;
import android.net.Network;

import org.json.JSONArray;

import java.net.InetAddress;
import java.util.ArrayList;
import java.util.List;

/**
 * JNI bridge to the embedded Go native core (libmddmobile.so + libmdd_bridge.so).
 */
public final class MddCoreBridge {
    private static volatile boolean loaded;

    public interface ApduCallbacks {
        byte[] transmit(byte[] command) throws Exception;
    }

    public interface AudioCallbacks {
        void onAudioFormat(int sampleRate, int channels);
        void onDownlinkPcm(byte[] pcm);
    }

    public interface EventCallbacks {
        void onEvent(String eventJson);
    }

    public interface DnsCallbacks {
        String[] resolveHost(String host) throws Exception;
    }

    private MddCoreBridge() {}

    public static synchronized void ensureLoaded() {
        if (!loaded) {
            System.loadLibrary("mddmobile");
            System.loadLibrary("mdd_bridge");
            loaded = true;
        }
    }

    public static DnsCallbacks defaultDnsCallbacks(Context context) {
        final Context appContext = context != null ? context.getApplicationContext() : null;
        return host -> {
            if (host == null || host.isEmpty()) {
                return new String[0];
            }
            InetAddress[] addresses = null;
            if (appContext != null) {
                ConnectivityManager cm = appContext.getSystemService(ConnectivityManager.class);
                if (cm != null) {
                    Network active = cm.getActiveNetwork();
                    if (active != null) {
                        addresses = active.getAllByName(host);
                    }
                }
            }
            if (addresses == null || addresses.length == 0) {
                addresses = InetAddress.getAllByName(host);
            }
            List<String> out = new ArrayList<>(addresses.length);
            for (InetAddress addr : addresses) {
                String ip = addr.getHostAddress();
                if (ip != null) {
                    int pct = ip.indexOf('%');
                    if (pct > 0) {
                        ip = ip.substring(0, pct);
                    }
                    out.add(ip);
                }
            }
            return out.toArray(new String[0]);
        };
    }

    public static String activeDnsServersJson(Context context) {
        JSONArray arr = new JSONArray();
        if (context != null) {
            ConnectivityManager cm = context.getSystemService(ConnectivityManager.class);
            if (cm != null) {
                Network active = cm.getActiveNetwork();
                LinkProperties lp = active != null ? cm.getLinkProperties(active) : null;
                if (lp != null) {
                    for (InetAddress dns : lp.getDnsServers()) {
                        String host = dns.getHostAddress();
                        if (host != null && !host.isEmpty()) {
                            int pct = host.indexOf('%');
                            if (pct > 0) {
                                host = host.substring(0, pct);
                            }
                            arr.put(host);
                        }
                    }
                }
            }
        }
        return arr.toString();
    }

    public static long initRuntime(ApduCallbacks apdu, AudioCallbacks audio, EventCallbacks events, DnsCallbacks dns, String dnsServersJson) {
        ensureLoaded();
        return nativeInitRuntime(apdu, audio, events, dns, dnsServersJson);
    }

    public static void destroyRuntime(long handle) {
        if (handle > 0 && loaded) {
            nativeDestroyRuntime(handle);
        }
    }

    public static int updateDnsServers(long handle, String dnsServersJson) {
        ensureLoaded();
        return nativeUpdateDnsServers(handle, dnsServersJson);
    }

    public static String simReadIdentity(long handle) {
        ensureLoaded();
        return nativeSimReadIdentity(handle);
    }

    public static String esimListProfiles(long handle) {
        ensureLoaded();
        return nativeEsimListProfiles(handle);
    }

    public static String esimSetProfileState(long handle, String iccid, boolean enabled) {
        ensureLoaded();
        return nativeEsimSetProfileState(handle, iccid, enabled);
    }

    public static String esimSetNickname(long handle, String requestJson) {
        ensureLoaded();
        return nativeEsimSetNickname(handle, requestJson);
    }

    public static String esimDeleteProfile(long handle, String iccid) {
        ensureLoaded();
        return nativeEsimDeleteProfile(handle, iccid);
    }

    public static String esimListNotifications(long handle) {
        ensureLoaded();
        return nativeEsimListNotifications(handle);
    }

    public static String esimReplayNotification(long handle, String requestJson) {
        ensureLoaded();
        return nativeEsimReplayNotification(handle, requestJson);
    }

    public static String esimRemoveNotification(long handle, long sequenceNumber) {
        ensureLoaded();
        return nativeEsimRemoveNotification(handle, sequenceNumber);
    }

    public static String esimDownloadProfile(long handle, String requestJson) {
        ensureLoaded();
        return nativeEsimDownloadProfile(handle, requestJson);
    }

    public static String vowifiRegister(long handle, String configJson) {
        ensureLoaded();
        return nativeVowifiRegister(handle, configJson);
    }

    public static String vowifiResolveCarrierCompat(String configJson) {
        ensureLoaded();
        return nativeVowifiResolveCarrierCompat(configJson);
    }

    public static String proxyTest(long handle, String requestJson) {
        ensureLoaded();
        return nativeProxyTest(handle, requestJson);
    }

    public static String proxyPoolOp(String requestJson) {
        ensureLoaded();
        byte[] utf8 = (requestJson == null ? "{}" : requestJson).getBytes(java.nio.charset.StandardCharsets.UTF_8);
        return nativeProxyPoolOp(utf8);
    }

    public static String notifyDeliver(String requestJson) {
        ensureLoaded();
        byte[] utf8 = (requestJson == null ? "{}" : requestJson).getBytes(java.nio.charset.StandardCharsets.UTF_8);
        return nativeNotifyDeliver(utf8);
    }

    public static String vowifiUnregister(long handle) {
        ensureLoaded();
        return nativeVowifiUnregister(handle);
    }

    public static String vowifiStatus(long handle) {
        ensureLoaded();
        return nativeVowifiStatus(handle);
    }

    public static String vowifiDial(long handle, String callId, String callee) {
        ensureLoaded();
        return nativeVowifiDial(handle, callId, callee);
    }

    public static String vowifiAnswer(long handle, String callId) {
        ensureLoaded();
        return nativeVowifiAnswer(handle, callId);
    }

    public static String vowifiReject(long handle, String callId) {
        ensureLoaded();
        return nativeVowifiReject(handle, callId);
    }

    public static String vowifiHangup(long handle, String callId) {
        ensureLoaded();
        return nativeVowifiHangup(handle, callId);
    }

    public static String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) {
        ensureLoaded();
        return nativeVowifiSendDtmf(handle, callId, signal, durationMs);
    }

    public static String vowifiSendSms(long handle, String messageId, String recipient, String body) {
        ensureLoaded();
        return nativeVowifiSendSms(handle, messageId, recipient, body);
    }

    public static int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) {
        ensureLoaded();
        return nativePushUplinkPcm(handle, sampleRate, pcm, length);
    }

    private static native long nativeInitRuntime(ApduCallbacks apdu, AudioCallbacks audio, EventCallbacks events, DnsCallbacks dns, String dnsServersJson);
    private static native void nativeDestroyRuntime(long handle);
    private static native int nativeUpdateDnsServers(long handle, String dnsServersJson);
    private static native String nativeSimReadIdentity(long handle);
    private static native String nativeEsimListProfiles(long handle);
    private static native String nativeEsimSetProfileState(long handle, String iccid, boolean enabled);
    private static native String nativeEsimSetNickname(long handle, String requestJson);
    private static native String nativeEsimDeleteProfile(long handle, String iccid);
    private static native String nativeEsimListNotifications(long handle);
    private static native String nativeEsimReplayNotification(long handle, String requestJson);
    private static native String nativeEsimRemoveNotification(long handle, long sequenceNumber);
    private static native String nativeEsimDownloadProfile(long handle, String requestJson);
    private static native String nativeVowifiRegister(long handle, String configJson);
    private static native String nativeVowifiResolveCarrierCompat(String configJson);
    private static native String nativeProxyTest(long handle, String requestJson);
    private static native String nativeProxyPoolOp(byte[] requestUtf8);
    private static native String nativeNotifyDeliver(byte[] requestUtf8);
    private static native String nativeVowifiUnregister(long handle);
    private static native String nativeVowifiStatus(long handle);
    private static native String nativeVowifiDial(long handle, String callId, String callee);
    private static native String nativeVowifiAnswer(long handle, String callId);
    private static native String nativeVowifiReject(long handle, String callId);
    private static native String nativeVowifiHangup(long handle, String callId);
    private static native String nativeVowifiSendDtmf(long handle, String callId, String signal, int durationMs);
    private static native String nativeVowifiSendSms(long handle, String messageId, String recipient, String body);
    private static native int nativePushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length);
}
