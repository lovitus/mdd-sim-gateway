package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.io.UncheckedIOException;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

public class LocalEsimModelTest {
    private static final String READER = "072f:90cc:ESIM01";
    private static final String EID = "89049032001001234500012345678901";

    private static final class SpyNotificationBackend implements LocalEsimNotificationStore.StorageBackend {
        final LocalEsimNotificationStore.InMemoryBackend inner = new LocalEsimNotificationStore.InMemoryBackend();
        final AtomicInteger writes = new AtomicInteger();

        @Override
        public JSONObject read() {
            return inner.read();
        }

        @Override
        public void write(JSONObject root) {
            writes.incrementAndGet();
            inner.write(root);
        }
    }

    private static final class FakeEsimBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicReference<String> lastDownloadRequest = new AtomicReference<>("");
        final AtomicReference<String> lastReplayRequest = new AtomicReference<>("");
        final AtomicReference<String> lastNicknameRequest = new AtomicReference<>("");
        final AtomicInteger removedCount = new AtomicInteger();
        boolean ackReplay = true;
        String structuredDownloadErrorCode = "";
        MddCoreBridge.EventCallbacks eventCb;

        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            this.eventCb = events;
            return 101L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) { return "{\"ok\":true}"; }

        @Override
        public String esimListProfiles(long handle) {
            return Json.obj(
                "ok", true,
                "eid", EID,
                "default_smdp", "smdp.carrier.test",
                "free_nvm_bytes", 131072,
                "aid_hex", "A0000005591010FFFFFFFF8900000100",
                "available_aids", new JSONArray().put("A0000005591010FFFFFFFF8900000100"),
                "firmware", "4.3.0",
                "root_smds", "test.smds.gsma.com",
                "certificates", new JSONArray().put("GSMA Live CI"),
                "ci_pkids", new JSONArray().put("81370f5125d0b1d408d4c3b232e6d25e795bebfb"),
                "profiles", new JSONArray().put(Json.obj(
                    "iccid", "8944110000000002420",
                    "state", "disabled",
                    "nickname", "Travel eSIM",
                    "service_provider_name", "Carrier One",
                    "profile_name", "UK Data"
                ))
            ).toString();
        }

        @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }

        @Override
        public String esimSetNickname(long handle, String requestJson) {
            lastNicknameRequest.set(requestJson);
            return "{\"ok\":true}";
        }

        @Override
        public String esimDeleteProfile(long handle, String iccid) {
            return Json.obj(
                "ok", true,
                "notification", Json.obj(
                    "sequence_number", 42L,
                    "event", "delete",
                    "iccid", iccid,
                    "address", "smdp.carrier.test",
                    "pending_notification_b64", "AQID"
                )
            ).toString();
        }

        @Override
        public String esimListNotifications(long handle) {
            return Json.obj("ok", true, "notifications", new JSONArray()).toString();
        }

        @Override
        public String esimReplayNotification(long handle, String requestJson) {
            lastReplayRequest.set(requestJson);
            if (!ackReplay) {
                return Json.obj("ok", false, "error", "SM-DP+ unreachable").toString();
            }
            return Json.obj("ok", true, "acknowledged", true).toString();
        }

        @Override
        public String esimRemoveNotification(long handle, long sequenceNumber) {
            removedCount.incrementAndGet();
            return "{\"ok\":true}";
        }

        @Override
        public String esimDownloadProfile(long handle, String requestJson) {
            lastDownloadRequest.set(requestJson);
            if (!structuredDownloadErrorCode.isEmpty()) {
                return Json.obj(
                    "ok", false,
                    "error", "Insufficient NVM free space on eUICC",
                    "error_code", structuredDownloadErrorCode,
                    "details", "Insufficient memory"
                ).toString();
            }
            if (eventCb != null) {
                eventCb.onEvent("{\"kind\":\"esim_download_progress\",\"stage\":\"authenticate_server\"}");
                eventCb.onEvent("{\"kind\":\"esim_download_progress\",\"stage\":\"install\"}");
            }
            return Json.obj(
                "ok", true,
                "iccid", "8944110000000009999",
                "service_provider_name", "Carrier Two",
                "profile_name", "Global Plan"
            ).toString();
        }

        @Override public String vowifiRegister(long handle, String configJson) { return "{\"ok\":true}"; }
        @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiStatus(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiDial(long handle, String callId, String callee) { return "{\"ok\":true}"; }
        @Override public String vowifiAnswer(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
    }

    private static UsbReaderArbiter localArbiter() {
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> new UsbReaderArbiter.CardTransport() {
                @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
                @Override public void select(String application) {}
                @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
                @Override public long getInsertionGeneration() { return 1L; }
                @Override public boolean isClosed() { return false; }
                @Override public void status() {}
                @Override public void close() {}
            },
            null,
            null
        );
        arbiter.onAttached(READER, "eUICC", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        return arbiter;
    }

    @Test
    public void activationCodeAndOptionalImeiPreservationAndValidation() throws Exception {
        UsbReaderArbiter arbiter = localArbiter();
        FakeEsimBridge bridge = new FakeEsimBridge();
        LocalEsimNotificationStore store = LocalEsimNotificationStore.inMemory();
        LocalEsimController ctrl = new LocalEsimController(null, arbiter, bridge, store);

        // Blank activation code rejected
        assertThrows(IllegalArgumentException.class,
            () -> ctrl.downloadProfile(READER, EID, "   ", "", "", null));

        // Malformed IMEI rejected before touching runtime
        assertThrows(IllegalArgumentException.class,
            () -> ctrl.downloadProfile(READER, EID, "LPA:1$smdp.carrier.test$MATCH-001", "12345", "", null));

        // Valid download WITHOUT IMEI omits "imei" field cleanly
        List<String> stages = new ArrayList<>();
        LocalEsimController.DownloadResult r1 = ctrl.downloadProfile(
            READER, EID, "LPA:1$smdp.carrier.test$MATCH-001", "", "conf-1", stages::add);
        assertEquals("8944110000000009999", r1.iccid);
        JSONObject req1 = new JSONObject(bridge.lastDownloadRequest.get());
        assertFalse("Empty IMEI must be omitted per MDD-PATCH.md", req1.has("imei"));
        assertEquals("conf-1", req1.getString("confirmation_code"));
        assertEquals(2, stages.size());

        // Valid download WITH 15-digit IMEI preserves IMEI
        ctrl.downloadProfile(READER, EID, "LPA:1$smdp.carrier.test$MATCH-002", "356938035643809", "", null);
        JSONObject req2 = new JSONObject(bridge.lastDownloadRequest.get());
        assertEquals("356938035643809", req2.getString("imei"));

        List<LocalEsimNotificationStore.DownloadReceipt> receipts = store.listReceipts();
        assertEquals(2, receipts.size());
        assertEquals("smdp.carrier.test", receipts.get(0).smdpHost);
    }

    @Test
    public void physicalDeletePersistsRetainedNotificationAndZeroIdleWriteCaching() throws Exception {
        UsbReaderArbiter arbiter = localArbiter();
        FakeEsimBridge bridge = new FakeEsimBridge();
        SpyNotificationBackend spy = new SpyNotificationBackend();
        LocalEsimNotificationStore store = new LocalEsimNotificationStore(spy);
        LocalEsimController ctrl = new LocalEsimController(null, arbiter, bridge, store);

        LocalEsimNotificationStore.RetainedNotification retained =
            ctrl.deleteProfile(READER, "8944110000000002420", EID);
        assertNotNull(retained);
        assertEquals(42L, retained.sequenceNumber);
        assertEquals("delete", retained.event);
        assertEquals(1, spy.writes.get());

        // Re-upserting identical notification must NOT write to disk (zero-idle-write invariant)
        store.upsertNotification(retained);
        assertEquals(1, spy.writes.get());

        // Failed replay retains notification and increments attempt counter
        bridge.ackReplay = false;
        assertThrows(IOException.class, () -> ctrl.replayNotification(READER, retained));
        List<LocalEsimNotificationStore.RetainedNotification> afterFail = store.listNotifications(EID);
        assertEquals(1, afterFail.size());
        assertEquals(1, afterFail.get(0).replayAttempts);
        assertTrue(afterFail.get(0).lastError.contains("SM-DP+"));

        // Successful replay removes notification from queue
        bridge.ackReplay = true;
        ctrl.replayNotification(READER, afterFail.get(0));
        assertTrue(store.listNotifications(EID).isEmpty());
    }

    @Test
    public void dialTargetNormalizationAcceptsInternationalAndServiceCodes() {
        assertEquals("+447700900123", LocalVowifiController.normalizeDialTarget("0044 7700-900123"));
        assertEquals("+15550100123", LocalVowifiController.normalizeDialTarget("+1 (555) 010-0123"));
        assertEquals("1001", LocalVowifiController.normalizeDialTarget("1001"));
        assertThrows(IllegalArgumentException.class, () -> LocalVowifiController.normalizeDialTarget("07700900123"));
        assertThrows(IllegalArgumentException.class, () -> LocalVowifiController.normalizeDialTarget(""));
    }

    @Test
    public void notificationStoreRefusesOverwriteWhenUnreadableAndPreservesCacheOnWriteFailure() {
        AtomicInteger unreadableWrites = new AtomicInteger();
        LocalEsimNotificationStore unreadableStore = new LocalEsimNotificationStore(new LocalEsimNotificationStore.StorageBackend() {
            @Override
            public JSONObject read() throws IOException {
                throw new IOException("corrupt ciphertext");
            }

            @Override
            public void write(JSONObject root) {
                unreadableWrites.incrementAndGet();
            }
        });
        assertTrue(unreadableStore.listNotifications(EID).isEmpty());
        LocalEsimNotificationStore.RetainedNotification item = new LocalEsimNotificationStore.RetainedNotification(
            EID, 7L, "delete", "8944110000000002420", "smdp.carrier.test", "AQID", "", 1000L, 0, "");
        assertThrows(UncheckedIOException.class, () -> unreadableStore.upsertNotification(item));
        assertThrows(UncheckedIOException.class, () -> unreadableStore.recordDownload(
            new LocalEsimNotificationStore.DownloadReceipt(EID, "8944110000000009999", "Carrier", "Plan", "smdp.carrier.test", 2000L)));
        assertEquals(0, unreadableWrites.get());

        // Valid backend whose subsequent write() fails must NOT mutate in-memory cached state
        LocalEsimNotificationStore.InMemoryBackend backing = new LocalEsimNotificationStore.InMemoryBackend();
        AtomicBoolean failWrite = new AtomicBoolean();
        LocalEsimNotificationStore store = new LocalEsimNotificationStore(new LocalEsimNotificationStore.StorageBackend() {
            @Override
            public JSONObject read() {
                return backing.read();
            }

            @Override
            public void write(JSONObject root) throws IOException {
                if (failWrite.get()) {
                    throw new IOException("disk full");
                }
                backing.write(root);
            }
        });
        store.upsertNotification(item);
        assertEquals(1, store.listNotifications(EID).size());

        failWrite.set(true);
        LocalEsimNotificationStore.RetainedNotification second = new LocalEsimNotificationStore.RetainedNotification(
            EID, 8L, "delete", "8944110000000008888", "smdp.carrier.test", "BAUG", "", 3000L, 0, "");
        assertThrows(UncheckedIOException.class, () -> store.upsertNotification(second));
        // Cached view must still contain ONLY the first committed notification
        List<LocalEsimNotificationStore.RetainedNotification> cachedAfterFail = store.listNotifications(EID);
        assertEquals(1, cachedAfterFail.size());
        assertEquals(7L, cachedAfterFail.get(0).sequenceNumber);

        // Retrying the same write once I/O recovers must succeed (lastEncoded was not poisoned)
        failWrite.set(false);
        store.upsertNotification(second);
        assertEquals(2, store.listNotifications(EID).size());
    }

    @Test
    public void usbPreferencesRefusesOverwriteWhenUnreadableAndPreservesCacheOnWriteFailure() {
        AtomicInteger unreadableWrites = new AtomicInteger();
        UsbPreferences unreadablePrefs = new UsbPreferences(new UsbPreferences.StorageBackend() {
            @Override
            public JSONObject read() throws IOException {
                throw new IOException("corrupt usb prefs");
            }

            @Override
            public void write(JSONObject root) {
                unreadableWrites.incrementAndGet();
            }
        });
        assertTrue(unreadablePrefs.getGlobalDefaults().defaultAutoConnect);
        assertThrows(UncheckedIOException.class, () -> unreadablePrefs.setGlobalDefaults(
            new UsbPreferences.GlobalDefaults(false, UsbPreferences.PreferredMode.REMOTE, true)));
        assertThrows(UncheckedIOException.class, () -> unreadablePrefs.saveReaderPref(
            new UsbPreferences.ReaderPref(READER, "Reader", false, UsbPreferences.PreferredMode.REMOTE, true)));
        assertEquals(0, unreadableWrites.get());

        // Valid backend whose subsequent write() fails must NOT mutate in-memory cached state
        UsbPreferences.InMemoryBackend backing = new UsbPreferences.InMemoryBackend();
        AtomicBoolean failWrite = new AtomicBoolean();
        UsbPreferences prefs = new UsbPreferences(new UsbPreferences.StorageBackend() {
            @Override
            public JSONObject read() {
                return backing.read();
            }

            @Override
            public void write(JSONObject root) throws IOException {
                if (failWrite.get()) {
                    throw new IOException("read-only filesystem");
                }
                backing.write(root);
            }
        });
        prefs.saveReaderPref(new UsbPreferences.ReaderPref(
            READER, "Committed Reader", true, UsbPreferences.PreferredMode.LOCAL, false));

        failWrite.set(true);
        assertThrows(UncheckedIOException.class, () -> prefs.saveReaderPref(new UsbPreferences.ReaderPref(
            READER, "Uncommitted Reader", false, UsbPreferences.PreferredMode.REMOTE, true)));
        assertThrows(UncheckedIOException.class, () -> prefs.setGlobalDefaults(
            new UsbPreferences.GlobalDefaults(false, UsbPreferences.PreferredMode.REMOTE, true)));

        // Cached state remains at the previously committed values
        UsbPreferences.ReaderPref cachedPref = prefs.getReaderPref(READER, "Fallback");
        assertEquals("Committed Reader", cachedPref.label);
        assertTrue(cachedPref.autoConnect);
        assertEquals(UsbPreferences.PreferredMode.LOCAL, cachedPref.preferredMode);
        assertTrue(prefs.getGlobalDefaults().defaultAutoConnect);
        assertEquals(UsbPreferences.PreferredMode.AUTO, prefs.getGlobalDefaults().defaultPreferredMode);

        // Retrying after write recovers persists cleanly
        failWrite.set(false);
        prefs.saveReaderPref(new UsbPreferences.ReaderPref(
            READER, "Updated Reader", false, UsbPreferences.PreferredMode.REMOTE, true));
        assertEquals("Updated Reader", prefs.getReaderPref(READER, "Fallback").label);
        assertEquals(UsbPreferences.PreferredMode.REMOTE, prefs.getReaderPref(READER, "Fallback").preferredMode);
    }

    @Test
    public void inventoryCapturesEuiccInfo2SetNicknameAndStructuredDownloadError() throws Exception {
        UsbReaderArbiter arbiter = localArbiter();
        FakeEsimBridge bridge = new FakeEsimBridge();
        LocalEsimNotificationStore store = LocalEsimNotificationStore.inMemory();
        LocalEsimController ctrl = new LocalEsimController(null, arbiter, bridge, store);

        LocalEsimController.InventorySnapshot snap = ctrl.loadInventory(READER);
        assertEquals("A0000005591010FFFFFFFF8900000100", snap.aidHex);
        assertEquals(1, snap.availableAidHexes.size());
        assertEquals("4.3.0", snap.firmware);
        assertEquals("test.smds.gsma.com", snap.rootSmds);
        assertEquals("GSMA Live CI", snap.certificates.get(0));
        assertEquals("81370f5125d0b1d408d4c3b232e6d25e795bebfb", snap.ciPkids.get(0));

        ctrl.setProfileNickname(READER, "8944110000000002420", "Work UK", snap.aidHex);
        JSONObject nickReq = new JSONObject(bridge.lastNicknameRequest.get());
        assertEquals("8944110000000002420", nickReq.getString("iccid"));
        assertEquals("Work UK", nickReq.getString("nickname"));
        assertEquals("A0000005591010FFFFFFFF8900000100", nickReq.getString("aid_hex"));
        assertThrows(IllegalArgumentException.class,
            () -> ctrl.setProfileNickname(READER, "8944110000000002420",
                "01234567890123456789012345678901234567890123456789012345678901234", snap.aidHex));

        bridge.structuredDownloadErrorCode = "bpp_memory";
        LocalEsimController.EsimDownloadException dex = assertThrows(
            LocalEsimController.EsimDownloadException.class,
            () -> ctrl.downloadProfile(READER, EID, "LPA:1$smdp.carrier.test$MATCH-02", "", "", null));
        assertEquals("bpp_memory", dex.errorCode);
        assertEquals("Insufficient memory", dex.details);
    }

    @Test
    public void parseActivationCodePreviewCoversLpaVariants() {
        LocalEsimController.ParsedActivationCode valid = LocalEsimController.parseActivationCode(
            "LPA:1$smdp.example.com$MATCH-123$1.2.3.4$1");
        assertTrue(valid.valid);
        assertEquals("smdp.example.com", valid.smdpHost);
        assertEquals("MATCH-123", valid.matchingId);
        assertEquals("1.2.3.4", valid.oid);
        assertTrue(valid.confirmationRequired);

        LocalEsimController.ParsedActivationCode noCc = LocalEsimController.parseActivationCode(
            "LPA:1$rsp.carrier.net$ABC");
        assertTrue(noCc.valid);
        assertFalse(noCc.confirmationRequired);

        assertFalse(LocalEsimController.parseActivationCode("not-an-lpa-code").valid);
        assertFalse(LocalEsimController.parseActivationCode(null).valid);
    }
}
