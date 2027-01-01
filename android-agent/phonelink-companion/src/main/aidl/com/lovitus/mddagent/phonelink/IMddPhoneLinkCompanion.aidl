package com.lovitus.mddagent.phonelink;

import com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback;

/**
 * Narrow double-gated AIDL facade exposed by :phonelink-companion exclusively to
 * MDD :app (verified by BIND_PHONELINK_COMPANION signature permission + runtime
 * Binder.getCallingUid() package & signing certificate match in onBind & onTransact).
 *
 * ZERO MDD Core credentials, TLS pins, proxy configs, or StkProfileSwitcher operations
 * ever cross this interface.
 */
interface IMddPhoneLinkCompanion {
    String getStatusJson();
    void registerCallback(IMddPhoneLinkCallback callback);
    void unregisterCallback(IMddPhoneLinkCallback callback);
    String sendSmsJson(String requestJson);
    String reconcileInboundSmsJson(long sinceTimestampMs, int limit);
    String configureVoiceJson(String configJson);
    String prepareVoiceCallJson(String requestJson);
    String dialVoiceCallJson(String requestJson);
    String answerVoiceCallJson(String requestJson);
    String renewVoiceLeaseJson(String callId, long renewalSeq, int leaseTtlSeconds);
    String hangupVoiceCallJson(String callId, String reason);
    String probeVoiceIdleJson(String callId);
    oneway void pushUplinkPcm16k(String callId, in byte[] pcm640);
    String rejectVoiceCallJson(String requestJson);
    String executeEsimJson(String requestJson);
}
