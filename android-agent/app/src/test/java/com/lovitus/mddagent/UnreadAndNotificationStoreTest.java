package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalNotificationDispatcher;
import com.lovitus.mddagent.local.LocalNotificationStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.UnreadAttentionStore;

import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

import static org.junit.Assert.*;

/**
 * Table-driven JVM unit tests covering UnreadAttentionStore, LocalNotificationStore
 * validation/persistence, and LocalNotificationDispatcher routing, deduplication,
 * remote-event opt-in, fault cooldowns, and fail-closed proxy enforcement.
 */
public class UnreadAndNotificationStoreTest {

    @Test
    public void unreadStoreTracksMissedCallsAndSmsThreadsWithDeduplicationAndClear() {
        UnreadAttentionStore store = UnreadAttentionStore.inMemory();
        assertEquals(0, store.missedCallCount());
        assertEquals(0, store.unreadSmsCount());

        // Missed calls increment and deduplicate by key
        assertTrue(store.recordMissedCall("missed_local_call:c1"));
        assertFalse(store.recordMissedCall("missed_local_call:c1"));
        assertTrue(store.recordMissedCall("missed_call:r2"));
        assertEquals(2, store.missedCallCount());

        List<String> clearedCalls = store.clearMissedCalls();
        assertEquals(2, clearedCalls.size());
        assertEquals(0, store.missedCallCount());
        assertTrue(store.clearMissedCalls().isEmpty());

        // Incoming SMS tracked across local and remote threads
        String localThreadA = UnreadAttentionStore.localThreadKey("+447700900111");
        String localThreadB = UnreadAttentionStore.localThreadKey("+447700900222");
        String remoteThread = UnreadAttentionStore.remoteThreadKey("acct1", "line-uk", "vowifi", "+447700900333");

        assertTrue(store.recordUnreadSms("local_sms:m1", localThreadA));
        assertFalse(store.recordUnreadSms("local_sms:m1", localThreadA));
        assertTrue(store.recordUnreadSms("local_sms:m2", localThreadA));
        assertTrue(store.recordUnreadSms("local_sms:m3", localThreadB));
        assertTrue(store.recordUnreadSms("sms:r1", remoteThread));

        assertEquals(4, store.unreadSmsCount());
        assertEquals(2, store.unreadSmsCountForThread(localThreadA));
        assertEquals(1, store.unreadSmsCountForThread(localThreadB));
        assertEquals(1, store.unreadSmsCountForThread(remoteThread));

        // Single SMS read (e.g. Copy OTP notification action)
        assertTrue(store.markSmsRead("local_sms:m1"));
        assertFalse(store.markSmsRead("local_sms:m1"));
        assertEquals(1, store.unreadSmsCountForThread(localThreadA));
        assertEquals(3, store.unreadSmsCount());

        // Thread read clears only that thread
        List<String> clearedA = store.markThreadRead(localThreadA);
        assertEquals(1, clearedA.size());
        assertEquals("local_sms:m2", clearedA.get(0));
        assertEquals(0, store.unreadSmsCountForThread(localThreadA));
        assertEquals(2, store.unreadSmsCount());

        // Line prefix read clears remote line
        List<String> clearedRemote = store.markThreadPrefixRead(
            UnreadAttentionStore.remoteLinePrefix("acct1", "line-uk", "vowifi"));
        assertEquals(1, clearedRemote.size());
        assertEquals("sms:r1", clearedRemote.get(0));
        assertEquals(1, store.unreadSmsCount());

        // Mark all read empties remainder
        assertEquals(1, store.clearAllUnreadSms().size());
        assertEquals(0, store.unreadSmsCount());

        // Bounded MAX_ITEMS eviction
        for (int i = 0; i < UnreadAttentionStore.MAX_ITEMS + 25; i++) {
            store.recordMissedCall("mc:" + i);
            store.recordUnreadSms("ms:" + i, localThreadB);
        }
        assertEquals(UnreadAttentionStore.MAX_ITEMS, store.missedCallCount());
        assertEquals(UnreadAttentionStore.MAX_ITEMS, store.unreadSmsCount());
    }

    @Test
    public void notificationStoreValidatesChannelsAndBoundsHistoryTo20() throws Exception {
        LocalNotificationStore store = LocalNotificationStore.inMemory();
        LocalNotificationStore.Snapshot initial = store.snapshot();
        assertFalse(initial.telegram.enabled);
        assertFalse(initial.email.enabled);
        assertFalse(initial.forwardRemoteEvents);
        assertTrue(initial.history.isEmpty());

        // Invalid Telegram configs when enabled
        Object[][] badTg = {
            {"", "12345"},
            {"123:ABC", ""},
            {"123:ABC\r\nX-Inject: 1", "12345"},
            {"123:ABC", "12345\nEvil"},
        };
        for (Object[] row : badTg) {
            try {
                store.saveConfig(
                    new LocalNotificationStore.TelegramConfig(true, (String) row[0], (String) row[1], "direct", null),
                    LocalNotificationStore.EmailConfig.defaults(),
                    false
                );
                fail("Expected Telegram validation failure");
            } catch (IOException expected) {
                // expected
            }
        }

        // Invalid SMTP configs when enabled
        LocalNotificationStore.EmailConfig[] badEmails = {
            new LocalNotificationStore.EmailConfig(true, "", 465, "tls", "u@e.test", "pw", "u@e.test", "to@e.test", "direct", null),
            new LocalNotificationStore.EmailConfig(true, "smtp.e.test\r\nRCPT", 465, "tls", "u@e.test", "pw", "u@e.test", "to@e.test", "direct", null),
            new LocalNotificationStore.EmailConfig(true, "smtp.e.test", 70000, "tls", "u@e.test", "pw", "u@e.test", "to@e.test", "direct", null),
            new LocalNotificationStore.EmailConfig(true, "smtp.e.test", 465, "tls", "u@e.test", "pw", "bad-email", "to@e.test", "direct", null),
            new LocalNotificationStore.EmailConfig(true, "smtp.e.test", 465, "tls", "u@e.test", "pw", "u@e.test", "not-an-email", "direct", null),
            new LocalNotificationStore.EmailConfig(true, "smtp.e.test", 465, "tls", "u@e.test", "pw", "u@e.test", "to@e.test\r\nBcc:x@y.z", "direct", null),
        };
        for (LocalNotificationStore.EmailConfig em : badEmails) {
            try {
                store.saveConfig(LocalNotificationStore.TelegramConfig.defaults(), em, false);
                fail("Expected SMTP validation failure for host=" + em.host);
            } catch (IOException expected) {
                // expected
            }
        }

        // Valid save persists cleanly
        store.saveConfig(
            new LocalNotificationStore.TelegramConfig(true, "123456:TESTTOKEN", "-100999", "direct",
                new LocalNotificationStore.EventFlags(true, false, true)),
            new LocalNotificationStore.EmailConfig(true, "smtp.example.test", 587, LocalNotificationStore.SECURITY_STARTTLS,
                "alerts@example.test", "app-pass", "", "a@example.test, b@example.test", "direct",
                new LocalNotificationStore.EventFlags(true, true, false)),
            true
        );
        LocalNotificationStore.Snapshot saved = store.snapshot();
        assertTrue(saved.telegram.enabled);
        assertEquals("123456:TESTTOKEN", saved.telegram.botToken);
        assertFalse(saved.telegram.events.incomingCall);
        assertTrue(saved.email.enabled);
        assertEquals(587, saved.email.port);
        assertEquals(LocalNotificationStore.SECURITY_STARTTLS, saved.email.security);
        assertTrue(saved.forwardRemoteEvents);

        // Receipt history caps at 20 newest-first
        for (int i = 1; i <= 25; i++) {
            store.appendReceipt(new LocalNotificationStore.DeliveryReceipt(
                i * 1000L, LocalNotificationStore.CHANNEL_TELEGRAM, LocalNotificationStore.EVENT_INCOMING_SMS,
                true, 12L, "ok-" + i
            ));
        }
        List<LocalNotificationStore.DeliveryReceipt> hist = store.snapshot().history;
        assertEquals(LocalNotificationStore.MAX_HISTORY, hist.size());
        assertEquals("ok-25", hist.get(0).detail);
        assertEquals("ok-6", hist.get(19).detail);

        store.clearHistory();
        assertTrue(store.snapshot().history.isEmpty());
    }

    @Test
    public void dispatcherEnforcesEventFiltersRemoteOptInFaultCooldownAndFailClosedProxy() throws Exception {
        LocalNotificationStore notifyStore = LocalNotificationStore.inMemory();
        LocalProxyPoolStore proxyPool = LocalProxyPoolStore.inMemory();
        LocalProxyPoolStore.ProxyProfile savedProxy = new LocalProxyPoolStore.ProxyProfile(
            "uk-socks", "UK Proxy", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.10", 1080, "u", "p", ""
        );
        proxyPool.upsertProfile(savedProxy);

        notifyStore.saveConfig(
            new LocalNotificationStore.TelegramConfig(true, "111:TOKEN", "222", savedProxy.id,
                new LocalNotificationStore.EventFlags(true, true, true)),
            new LocalNotificationStore.EmailConfig(true, "smtp.example.test", 465, LocalNotificationStore.SECURITY_TLS,
                "u@example.test", "pw", "u@example.test", "dest@example.test", LocalProxyPoolStore.MODE_DIRECT,
                new LocalNotificationStore.EventFlags(true, false, true)),
            false
        );

        List<JSONObject> deliveredRequests = new ArrayList<>();
        AtomicLong clock = new AtomicLong(1_000_000L);
        LocalNotificationDispatcher dispatcher = new LocalNotificationDispatcher(
            null,
            notifyStore,
            proxyPool,
            reqJson -> {
                try {
                    JSONObject parsed = new JSONObject(reqJson);
                    deliveredRequests.add(parsed);
                    return "{\"ok\":true,\"channel\":\"" + parsed.optString("channel") + "\",\"code\":\"delivered\",\"latency_ms\":23}";
                } catch (Exception e) {
                    return "{\"ok\":false,\"error\":\"parse\"}";
                }
            },
            Runnable::run,
            clock::get
        );

        // 1. Local SMS hits BOTH Telegram (with proxy_profile) and Email (direct)
        dispatcher.dispatchEventAsync("local_sms:1", LocalNotificationStore.EVENT_INCOMING_SMS, false,
            "SMS from +44", "Code 123456", null);
        assertEquals(2, deliveredRequests.size());
        assertEquals("telegram", deliveredRequests.get(0).optString("channel"));
        assertNotNull("Bound proxy profile must be attached to Telegram request",
            deliveredRequests.get(0).optJSONObject("proxy_profile"));
        assertEquals("email", deliveredRequests.get(1).optString("channel"));
        assertNull("Direct Email must not attach proxy_profile",
            deliveredRequests.get(1).optJSONObject("proxy_profile"));

        // Duplicate eventKey is ignored
        dispatcher.dispatchEventAsync("local_sms:1", LocalNotificationStore.EVENT_INCOMING_SMS, false,
            "SMS from +44", "Code 123456", null);
        assertEquals(2, deliveredRequests.size());

        // 2. Remote event skipped while forwardRemoteEvents == false
        dispatcher.dispatchEventAsync("sms:remote1", LocalNotificationStore.EVENT_INCOMING_SMS, true,
            "Remote SMS", "Hello", null);
        assertEquals(2, deliveredRequests.size());

        // 3. Local incoming call triggers Telegram only (Email has incomingCall=false)
        dispatcher.dispatchEventAsync("missed_local_call:c9", LocalNotificationStore.EVENT_INCOMING_CALL, false,
            "Missed Call", "+447700900555", null);
        assertEquals(3, deliveredRequests.size());
        assertEquals("telegram", deliveredRequests.get(2).optString("channel"));

        // 4. Fault alert cooldown: first sends (2 channels), +10s suppressed, +61s sends again
        dispatcher.dispatchEventAsync("local_fault:tunnel", LocalNotificationStore.EVENT_FAULT_ALERT, false,
            "VoWiFi Fault", "DPD timeout", null);
        assertEquals(5, deliveredRequests.size());
        clock.addAndGet(10_000L);
        dispatcher.dispatchEventAsync("local_fault:tunnel", LocalNotificationStore.EVENT_FAULT_ALERT, false,
            "VoWiFi Fault", "DPD timeout", null);
        assertEquals(5, deliveredRequests.size());
        clock.addAndGet(LocalNotificationDispatcher.FAULT_COOLDOWN_MS + 1_000L);
        dispatcher.dispatchEventAsync("local_fault:tunnel", LocalNotificationStore.EVENT_FAULT_ALERT, false,
            "VoWiFi Fault", "DPD timeout", null);
        assertEquals(7, deliveredRequests.size());

        // 5. Missing bound proxy fails closed — NEVER falls back to direct transport
        proxyPool.deleteProfile(savedProxy.id);
        int beforeFailClosed = deliveredRequests.size();
        LocalNotificationDispatcher.DeliverOutcome failOut = dispatcher.testTelegramSync(
            notifyStore.snapshot().telegram, "Test", "Body", null);
        assertFalse(failOut.ok);
        assertEquals("proxy_missing", failOut.code);
        assertEquals("Missing proxy must never invoke transport directly", beforeFailClosed, deliveredRequests.size());

        // 6. Enabling forwardRemoteEvents allows remote events through direct Email
        LocalNotificationStore.Snapshot cur = notifyStore.snapshot();
        notifyStore.saveConfig(
            new LocalNotificationStore.TelegramConfig(false, "", "", LocalProxyPoolStore.MODE_DIRECT, cur.telegram.events),
            cur.email,
            true
        );
        dispatcher.dispatchEventAsync("sms:remote2", LocalNotificationStore.EVENT_INCOMING_SMS, true,
            "Remote SMS", "OTP 999999", null);
        assertEquals(beforeFailClosed + 1, deliveredRequests.size());
        assertEquals("email", deliveredRequests.get(deliveredRequests.size() - 1).optString("channel"));
    }
}
