/*
 * Adapted from shellus/phonelink (commit 985c20a9, host/app/src/main/java/app/phonelink/host/PrivilegeAnchor.java)
 * Copyright (c) 2026 shellus — Licensed under the MIT License (retained in THIRD_PARTY_LICENSES.md).
 */
package com.lovitus.mddagent.phonelink;

import android.app.Service;
import android.content.Intent;
import android.os.IBinder;

/** Fixed shell-only lifecycle anchor spawning the {@code :privileged} process before {@code am instrument --no-restart}. */
public final class PrivilegeAnchor extends Service {
    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        return START_NOT_STICKY;
    }
}
