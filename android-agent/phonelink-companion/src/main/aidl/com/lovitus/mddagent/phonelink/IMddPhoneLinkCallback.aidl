package com.lovitus.mddagent.phonelink;

/**
 * Narrow asynchronous callback channel from :phonelink-companion to MDD :app.
 * All methods are strictly oneway so Companion never blocks on client processing.
 */
interface IMddPhoneLinkCallback {
    oneway void onStatusChanged(String statusJson);
    oneway void onInboundSms(String smsEventJson);
    oneway void onSmsDeliveryUpdate(String receiptJson);
    oneway void onVoiceEvent(String voiceEventJson);
    oneway void onDownlinkPcm16k(String callId, in byte[] pcm640);
}
