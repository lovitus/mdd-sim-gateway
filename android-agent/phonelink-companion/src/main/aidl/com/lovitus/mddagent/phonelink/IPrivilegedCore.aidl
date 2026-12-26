package com.lovitus.mddagent.phonelink;

import com.lovitus.mddagent.phonelink.IPrivilegedEvents;

/**
 * Same-UID internal Binder exposed by :privileged HostInstrumentation to CompanionService.
 * Strictly enforces Binder.getCallingUid() == Process.myUid().
 */
interface IPrivilegedCore {
    void initialize(IPrivilegedEvents events);
    String executeJson(String requestJson);
    oneway void pushUplinkPcm16k(String callId, in byte[] pcm640);
    void onClientDisconnected(String reason);
    void destroy();
}
