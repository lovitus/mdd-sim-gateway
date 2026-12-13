package com.lovitus.mddagent;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.content.Context;
import android.content.Intent;
import android.os.Build;

import androidx.test.core.app.ApplicationProvider;
import androidx.test.ext.junit.runners.AndroidJUnit4;

import org.junit.Test;
import org.junit.runner.RunWith;

import static org.junit.Assert.*;

@RunWith(AndroidJUnit4.class)
public class NotificationRoutingTest {
    @Test
    public void incomingCallNotificationUsesFullScreenIntentDoesNotAutoAnswerBodyTapAndDeclinesViaBroadcast() {
        Context ctx = ApplicationProvider.getApplicationContext();
        NotificationManager nm = ctx.getSystemService(NotificationManager.class);
        assertNotNull(nm);
        nm.createNotificationChannel(new NotificationChannel("incoming", "Calls", NotificationManager.IMPORTANCE_HIGH));

        String id = "local_call:test-call-42";
        AgentService.IncomingCallActionSpec spec = AgentService.IncomingCallActionSpec.forLocal(
            ctx.getPackageName(), id, "test-call-42");

        Intent openIntent = new Intent(ctx, MainActivity.class)
            .setAction(spec.openAction)
            .putExtra("incoming_event", id);
        PendingIntent openPi = PendingIntent.getActivity(
            ctx, spec.openRequestCode, openIntent, PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);

        Intent answerIntent = new Intent(ctx, MainActivity.class)
            .setAction(spec.answerAction)
            .putExtra("incoming_event", id)
            .putExtra("answer_incoming", true)
            .putExtra("local_call_id", "test-call-42");
        PendingIntent answerPi = PendingIntent.getActivity(
            ctx, spec.answerRequestCode, answerIntent, PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);

        Intent declineIntent = new Intent(ctx, NotificationActionReceiver.class)
            .setAction(AgentService.ACTION_DECLINE_INCOMING)
            .putExtra("notif_tag", id)
            .putExtra("local_call_id", "test-call-42");
        PendingIntent declinePi = PendingIntent.getBroadcast(
            ctx, spec.declineRequestCode, declineIntent, PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);

        Notification note = AgentService.buildIncomingCallNotification(
            ctx, "+447700900123", openPi, answerPi, declinePi);
        assertNotNull(note.fullScreenIntent);
        assertEquals(openPi, note.fullScreenIntent);
        assertEquals(openPi, note.contentIntent);
        assertNotEquals(answerPi, note.contentIntent);
        assertEquals(Notification.VISIBILITY_PRIVATE, note.visibility);
        assertNotNull(note.publicVersion);

        // Posting CallStyle / compat incoming notification without FGS must succeed on API 28-36.
        if (Build.VERSION.SDK_INT < 33 || ctx.checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)
                == android.content.pm.PackageManager.PERMISSION_GRANTED) {
            nm.notify(id, 3, note);
        }

        // Dispatching broadcast decline when service is stopped must not throw BackgroundServiceStartNotAllowedException.
        NotificationActionReceiver receiver = new NotificationActionReceiver();
        receiver.onReceive(ctx, declineIntent);
    }
}
