package com.lovitus.mddagent.phonelink;

/**
 * Same-UID internal callback from :privileged instrumentation process to CompanionService.
 */
interface IPrivilegedEvents {
    oneway void onEvent(String eventJson);
    oneway void onDownlinkPcm16k(String callId, in byte[] pcm640);
}
