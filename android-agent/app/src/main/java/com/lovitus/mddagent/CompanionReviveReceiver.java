package com.lovitus.mddagent;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/**
 * Signature-permission-gated receiver ({@code com.lovitus.mddagent.permission.BIND_PHONELINK_COMPANION})
 * invoked by {@code :phonelink-companion} when the companion detects an unexpected Binder death of the
 * main MDD {@code :app} process while gateway availability or local VoWiFi keepalive is still desired.
 *
 * <p>Kept separate from {@link BootReceiver} so {@code system_server} boot broadcasts
 * ({@code BOOT_COMPLETED} / {@code MY_PACKAGE_REPLACED}) are never blocked by the custom signature
 * permission, while still reusing {@link BootReceiver}'s exact persisted-intent restore logic.
 */
public final class CompanionReviveReceiver extends BroadcastReceiver {
    public static final String ACTION_COMPANION_REVIVE_HOST = "com.lovitus.mddagent.ACTION_COMPANION_REVIVE_HOST";

    @Override
    public void onReceive(Context context, Intent intent) {
        if (context == null || intent == null) return;
        if (!ACTION_COMPANION_REVIVE_HOST.equals(intent.getAction())) return;
        if (AgentService.isServiceRunning()) return;
        BootReceiver.enqueuePersistedRestore(context, goAsync());
    }
}
