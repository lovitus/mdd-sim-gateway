/*
 * Adapted from shellus/phonelink (commit 985c20a9, host/app/src/main/java/app/phonelink/host/BridgeProvider.java)
 * Copyright (c) 2026 shellus — Licensed under the MIT License (retained in THIRD_PARTY_LICENSES.md).
 */
package com.lovitus.mddagent.phonelink;

import android.content.ContentProvider;
import android.content.ContentValues;
import android.database.Cursor;
import android.net.Uri;
import android.os.Binder;
import android.os.Bundle;
import android.os.IBinder;
import android.os.Process;
import android.os.RemoteException;

/**
 * Strictly shell-only ({@code android.permission.DUMP}) diagnostics + same-UID internal
 * {@code :privileged} Binder handoff. Exposes ZERO business telephony or network APIs.
 */
public final class BridgeProvider extends ContentProvider {
    static volatile IBinder privilegedBinder;
    static volatile CompanionStateMachine.PrivilegeProbe lastProbe =
        new CompanionStateMachine.PrivilegeProbe(false, false, false);

    interface AttachListener {
        void onPrivilegedAttached(IBinder binder, CompanionStateMachine.PrivilegeProbe probe);
    }

    static volatile AttachListener attachListener;

    @Override
    public boolean onCreate() {
        return true;
    }

    @Override
    public Bundle call(String method, String arg, Bundle extras) {
        int callingUid = Binder.getCallingUid();
        if (callingUid == CallerVerifier.SHELL_UID) {
            if ("status".equals(method)) {
                Bundle status = new Bundle();
                IBinder cur = privilegedBinder;
                status.putBoolean("activated", cur != null && cur.isBinderAlive());
                status.putBoolean("sms_privilege_ready", lastProbe.smsPrivilegeReady);
                status.putBoolean("telephony_privilege_ready", lastProbe.telephonyPrivilegeReady);
                status.putBoolean("capture_audio_output_ready", lastProbe.captureAudioOutputReady);
                return status;
            }
            if ("deactivate".equals(method)) {
                IBinder cur = privilegedBinder;
                privilegedBinder = null;
                long ident = Binder.clearCallingIdentity();
                try {
                    if (cur != null) IPrivilegedCore.Stub.asInterface(cur).destroy();
                } catch (RemoteException ignored) {
                } finally {
                    Binder.restoreCallingIdentity(ident);
                }
                return Bundle.EMPTY;
            }
            throw new IllegalArgumentException("Unsupported shell method: " + method);
        }
        if (callingUid != Process.myUid()) {
            throw new SecurityException("Only same-UID :privileged process may attach");
        }
        if (!"attach".equals(method) || extras == null) {
            throw new IllegalArgumentException("Invalid attach handoff");
        }
        Bundle result = new Bundle();
        result.putInt("version", BuildConfig.VERSION_CODE);
        if (extras.getInt("version", -1) != BuildConfig.VERSION_CODE) {
            return result;
        }
        IBinder candidate = extras.getBinder("bridge");
        if (candidate == null || !candidate.isBinderAlive()) {
            throw new IllegalArgumentException("Dead privileged bridge");
        }
        CompanionStateMachine.PrivilegeProbe probe = new CompanionStateMachine.PrivilegeProbe(
            extras.getBoolean("sms_privilege_ready", false),
            extras.getBoolean("telephony_privilege_ready", false),
            extras.getBoolean("capture_audio_output_ready", false)
        );
        privilegedBinder = candidate;
        lastProbe = probe;
        AttachListener listener = attachListener;
        if (listener != null) {
            long ident = Binder.clearCallingIdentity();
            try { listener.onPrivilegedAttached(candidate, probe); } finally { Binder.restoreCallingIdentity(ident); }
        }
        result.putBoolean("accepted", true);
        return result;
    }

    @Override public Cursor query(Uri u, String[] p, String s, String[] a, String o) { throw new UnsupportedOperationException(); }
    @Override public String getType(Uri u) { return null; }
    @Override public Uri insert(Uri u, ContentValues v) { throw new UnsupportedOperationException(); }
    @Override public int delete(Uri u, String s, String[] a) { throw new UnsupportedOperationException(); }
    @Override public int update(Uri u, ContentValues v, String s, String[] a) { throw new UnsupportedOperationException(); }
}
