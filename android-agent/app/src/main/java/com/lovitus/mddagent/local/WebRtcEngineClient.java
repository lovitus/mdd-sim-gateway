package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.nativebridge.MddCoreBridge;

/**
 * Narrow Java abstraction over {@code android-agent/native-core}'s pure-Go
 * {@code webrtcendpoint} JNI exports so production binds every socket and DNS lookup
 * strictly to Android's active {@code Network} while JVM unit tests can inject
 * deterministic loopback/mock implementations.
 */
public interface WebRtcEngineClient {
    long create(MddCoreBridge.AudioCallbacks audio,
                MddCoreBridge.EventCallbacks events,
                MddCoreBridge.DnsCallbacks dns,
                long networkHandle,
                String configJson);

    void destroy(long handle);

    String createOffer(long handle);

    String restartIce(long handle);

    String acceptOffer(long handle, String offerSdp);

    String acceptAnswer(long handle, String answerSdp);

    String addCandidate(long handle, String candidateJson);

    String runPreflight(long handle, String challenge, int timeoutMs);

    String promoteLive(long handle);

    int pushUplinkPcm(long handle, byte[] pcm, int length);

    default long activeNetworkHandle(Context context) {
        return MddCoreBridge.activeNetworkHandle(context);
    }

    default MddCoreBridge.DnsCallbacks networkScopedDns(Context context) {
        return MddCoreBridge.networkScopedDnsCallbacks(context);
    }

    default String activeDnsServersJson(Context context) {
        return MddCoreBridge.activeDnsServersJson(context);
    }

    /** Production JNI-backed client delegating strictly to {@link MddCoreBridge}. */
    final class Real implements WebRtcEngineClient {
        @Override
        public long create(MddCoreBridge.AudioCallbacks audio,
                           MddCoreBridge.EventCallbacks events,
                           MddCoreBridge.DnsCallbacks dns,
                           long networkHandle,
                           String configJson) {
            return MddCoreBridge.webrtcCreate(audio, events, dns, networkHandle, configJson);
        }

        @Override
        public void destroy(long handle) {
            MddCoreBridge.webrtcDestroy(handle);
        }

        @Override
        public String createOffer(long handle) {
            return MddCoreBridge.webrtcCreateOffer(handle);
        }

        @Override
        public String restartIce(long handle) {
            return MddCoreBridge.webrtcRestartIce(handle);
        }

        @Override
        public String acceptOffer(long handle, String offerSdp) {
            return MddCoreBridge.webrtcAcceptOffer(handle, offerSdp);
        }

        @Override
        public String acceptAnswer(long handle, String answerSdp) {
            return MddCoreBridge.webrtcAcceptAnswer(handle, answerSdp);
        }

        @Override
        public String addCandidate(long handle, String candidateJson) {
            return MddCoreBridge.webrtcAddCandidate(handle, candidateJson);
        }

        @Override
        public String runPreflight(long handle, String challenge, int timeoutMs) {
            return MddCoreBridge.webrtcRunPreflight(handle, challenge, timeoutMs);
        }

        @Override
        public String promoteLive(long handle) {
            return MddCoreBridge.webrtcPromoteLive(handle);
        }

        @Override
        public int pushUplinkPcm(long handle, byte[] pcm, int length) {
            return MddCoreBridge.webrtcPushUplinkPcm(handle, pcm, length);
        }
    }
}
