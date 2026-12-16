package com.lovitus.mddagent;

import android.app.NotificationManager;
import android.content.BroadcastReceiver;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.Intent;
import android.widget.Toast;

/**
 * Handles one-tap notification actions (OTP clipboard copy and incoming call decline)
 * directly in-process via broadcasts so background decline never triggers
 * BackgroundServiceStartNotAllowedException on API 26+.
 */
public final class NotificationActionReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context context, Intent intent) {
        if (context == null || intent == null) return;
        String action = intent.getAction();
        if (AgentService.ACTION_COPY_OTP.equals(action)) {
            String otp = intent.getStringExtra("otp");
            if (otp == null || otp.trim().isEmpty()) return;
            ClipboardManager cm = context.getSystemService(ClipboardManager.class);
            if (cm != null) {
                cm.setPrimaryClip(ClipData.newPlainText("OTP", otp.trim()));
                Toast.makeText(context.getApplicationContext(), R.string.copied_toast, Toast.LENGTH_SHORT).show();
            }
            String unreadKey = intent.getStringExtra("sms_unread_key");
            if (unreadKey != null && !unreadKey.isEmpty() && AgentService.activeInstance != null) {
                AgentService.activeInstance.markSmsKeyRead(unreadKey);
            }
            return;
        }
        if (AgentService.ACTION_DECLINE_INCOMING.equals(action)) {
            dispatchDecline(
                context,
                intent.getStringExtra("notif_tag"),
                intent.getStringExtra("local_call_id"),
                intent.getStringExtra("remote_line_json"),
                intent.getStringExtra("remote_mode"),
                intent.getStringExtra("remote_incoming_json"),
                AgentService.activeInstance
            );
        }
    }

    static void dispatchDecline(Context context, String tag, String localCid,
                                String lineJson, String mode, String incJson,
                                AgentService service) {
        if (context != null && tag != null && !tag.isEmpty()) {
            try {
                NotificationManager nm = context.getSystemService(NotificationManager.class);
                if (nm != null) nm.cancel(tag, 3);
            } catch (RuntimeException ignored) {
            }
        }
        if (service != null) {
            service.handleDeclineAction(tag, localCid, lineJson, mode, incJson);
        }
    }
}
