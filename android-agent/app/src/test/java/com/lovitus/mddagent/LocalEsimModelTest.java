package com.lovitus.mddagent;

import com.lovitus.mddagent.local.InternalSlotApduTranslator;
import com.lovitus.mddagent.local.InternalSlotEsimPort;
import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.PhoneLinkCompanionController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.io.UncheckedIOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.NoSuchElementException;
import java.util.concurrent.CopyOnWriteArrayList;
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
        boolean failDelete = false;
        String listProfilesOverride = "";
        String structuredDownloadErrorCode = "";
        MddCoreBridge.ApduCallbacks apduCb;
        MddCoreBridge.EventCallbacks eventCb;
        Runnable onListProfilesApduProbe;
        Runnable onDeleteApduProbe;

        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            this.apduCb = apdu;
            this.eventCb = events;
            return 101L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override public String simReadIdentity(long handle) { return "{\"ok\":true}"; }

        @Override
        public String esimListProfiles(long handle) {
            if (onListProfilesApduProbe != null) {
                onListProfilesApduProbe.run();
            }
            if (!listProfilesOverride.isEmpty()) {
                return listProfilesOverride;
            }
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
            if (onDeleteApduProbe != null) {
                onDeleteApduProbe.run();
            }
            if (failDelete) {
                return Json.obj("ok", false, "error", "Simulated eUICC delete I/O failure").toString();
            }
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

    @Test
    public void internalSlotApduTranslatorFullFlowMultiAidAndGetResponseRetry() throws Exception {
        final byte[] gsmaAid = InternalSlotApduTranslator.fromHex("A0000005591010FFFFFFFF8900000100");
        final byte[] estkAid = InternalSlotApduTranslator.fromHex("A06573746B6D65FFFF4953442D522030");
        final List<String> openedAidHexes = new ArrayList<>();
        final List<Integer> openedP2s = new ArrayList<>();
        final List<Integer> txBaseClas = new ArrayList<>();
        final List<String> txOmapiCmds = new ArrayList<>();
        final AtomicInteger closeCalls = new AtomicInteger();

        InternalSlotApduTranslator translator = new InternalSlotApduTranslator((aid, p2) -> {
            String hex = InternalSlotApduTranslator.toHexUpper(aid);
            openedAidHexes.add(hex);
            openedP2s.add(p2);
            if (Arrays.equals(aid, gsmaAid)) {
                throw new NoSuchElementException("GSMA AID absent on vendor white card");
            }
            InternalSlotApduTranslator.ChannelHandle handle = new InternalSlotApduTranslator.ChannelHandle() {
                @Override
                public byte[] transmit(int baseCla, byte[] rawCmd) throws IOException {
                    txBaseClas.add(baseCla);
                    byte[] omapiCopy = InternalSlotApduTranslator.copyWithBaseCla(rawCmd, baseCla);
                    txOmapiCmds.add(InternalSlotApduTranslator.toHexUpper(omapiCopy));
                    int ins = rawCmd[1] & 0xFF;
                    if (ins == 0xE2) {
                        // STORE DATA -> 61 04 (4 bytes ready via GET RESPONSE)
                        return new byte[]{(byte) 0x61, 0x04};
                    }
                    if (ins == 0xC0) {
                        // Reject 80 C0 with 6E 00 so translator must retry once with 00 C0!
                        if (baseCla == 0x80) {
                            return new byte[]{(byte) 0x6E, 0x00};
                        }
                        if (baseCla == 0x00) {
                            return new byte[]{(byte) 0xDE, (byte) 0xAD, (byte) 0xBE, (byte) 0xEF, (byte) 0x90, 0x00};
                        }
                    }
                    return new byte[]{(byte) 0x90, 0x00};
                }

                @Override
                public void close() {
                    closeCalls.incrementAndGet();
                }
            };
            // Return bare FCI without trailing 9000 to verify normalization appends 9000
            return InternalSlotApduTranslator.OpenResult.opened(handle, new byte[]{0x6F, 0x02, 0x01, 0x02});
        });

        // 1. euiccInitAPDU (80 AA 00 00 ...) -> 90 00 immediately
        byte[] initResp = translator.transmit(InternalSlotApduTranslator.fromHex(
            "80AA00000AA9088100820101830107"));
        assertEquals("9000", InternalSlotApduTranslator.toHexUpper(initResp));
        assertTrue(openedAidHexes.isEmpty());

        // 2. MANAGE CHANNEL OPEN (00 70 00 00 01) -> 01 90 00
        byte[] openResp = translator.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
        assertEquals("019000", InternalSlotApduTranslator.toHexUpper(openResp));

        // 3. Multi-AID probe #1: GSMA AID -> 6A 82 (so esim.go probes next vendor AID cleanly)
        byte[] sel1 = new byte[5 + gsmaAid.length];
        sel1[0] = 0x01; sel1[1] = (byte) 0xA4; sel1[2] = 0x04; sel1[3] = 0x00; sel1[4] = (byte) gsmaAid.length;
        System.arraycopy(gsmaAid, 0, sel1, 5, gsmaAid.length);
        assertEquals("6A82", InternalSlotApduTranslator.toHexUpper(translator.transmit(sel1)));
        assertFalse(translator.hasActiveChannel());

        // Close & reopen virtual channel just like apdu_channel.go OpenLogicalChannel
        assertEquals("9000", InternalSlotApduTranslator.toHexUpper(
            translator.transmit(InternalSlotApduTranslator.fromHex("0070800100"))));
        assertEquals("019000", InternalSlotApduTranslator.toHexUpper(
            translator.transmit(InternalSlotApduTranslator.fromHex("0070000001"))));

        // 4. Multi-AID probe #2: eSTK AID -> FCI + normalized 9000
        byte[] sel2 = new byte[5 + estkAid.length];
        sel2[0] = 0x01; sel2[1] = (byte) 0xA4; sel2[2] = 0x04; sel2[3] = 0x0C; sel2[4] = (byte) estkAid.length;
        System.arraycopy(estkAid, 0, sel2, 5, estkAid.length);
        assertEquals("6F0201029000", InternalSlotApduTranslator.toHexUpper(translator.transmit(sel2)));
        assertTrue(translator.hasActiveChannel());
        assertEquals(2, openedAidHexes.size());
        assertEquals(Integer.valueOf(0x0C), openedP2s.get(1));

        // 5. STORE DATA (81 E2 91 00 03 BF 3E 00) -> virtual channel bit stripped to 80 E2 ...
        byte[] storeResp = translator.transmit(InternalSlotApduTranslator.fromHex("81E2910003BF3E00"));
        assertEquals("6104", InternalSlotApduTranslator.toHexUpper(storeResp));
        assertEquals("80E2910003BF3E00", txOmapiCmds.get(0));

        // 6. GET RESPONSE (81 C0 00 00 04) -> 80 C0 returns 6E00 -> auto-retry once with 00 C0 -> DEADBEEF9000!
        byte[] getResp = translator.transmit(InternalSlotApduTranslator.fromHex("81C0000004"));
        assertEquals("DEADBEEF9000", InternalSlotApduTranslator.toHexUpper(getResp));
        assertEquals(Arrays.asList(0x80, 0x80, 0x00), txBaseClas);
        assertEquals("80C0000004", txOmapiCmds.get(1));
        assertEquals("00C0000004", txOmapiCmds.get(2));

        // 7. ISO 7816-4 Case 1 / Case 2 / Case 3 / Case 4 encoding for Companion transmit_apdu
        InternalSlotApduTranslator.ParsedApdu case1 = InternalSlotApduTranslator.parseIso7816Apdu(
            InternalSlotApduTranslator.fromHex("81AA0000"), 0x80);
        assertEquals(-1, case1.p3);
        assertEquals("", case1.dataHex);

        InternalSlotApduTranslator.ParsedApdu case2 = InternalSlotApduTranslator.parseIso7816Apdu(
            InternalSlotApduTranslator.fromHex("81C0000020"), 0x00);
        assertEquals(0x00, case2.cla);
        assertEquals(0x20, case2.p3);
        assertEquals("", case2.dataHex);

        InternalSlotApduTranslator.ParsedApdu case3 = InternalSlotApduTranslator.parseIso7816Apdu(
            InternalSlotApduTranslator.fromHex("81E2910003BF3E00"), 0x80);
        assertEquals(3, case3.p3);
        assertEquals("BF3E00", case3.dataHex);

        InternalSlotApduTranslator.ParsedApdu case4 = InternalSlotApduTranslator.parseIso7816Apdu(
            InternalSlotApduTranslator.fromHex("81E2910003BF3E0000"), 0x80);
        assertEquals(3, case4.p3);
        assertEquals("BF3E00", case4.dataHex);

        // Extended logical channel stripping (bit 6 set: 0xC5 -> 0xC0)
        assertEquals(0xC0, InternalSlotApduTranslator.stripChannelBits((byte) 0xC5));

        // 8. MANAGE CHANNEL CLOSE (00 70 80 01 00) -> closes handle, clears state, returns 90 00
        assertEquals("9000", InternalSlotApduTranslator.toHexUpper(
            translator.transmit(InternalSlotApduTranslator.fromHex("0070800100"))));
        assertEquals(1, closeCalls.get());
        assertFalse(translator.hasActiveChannel());
        assertThrows(IOException.class,
            () -> translator.transmit(InternalSlotApduTranslator.fromHex("81E2910003BF3E00")));
    }

    @Test
    public void internalSlotOmapiSecurityExceptionFallbackCompanionDeleteAndBarrierReleaseOnFailure() throws Exception {
        assertEquals("internal-slot:0", InternalSlotEsimPort.slotKey(0));
        assertTrue(InternalSlotEsimPort.isInternalSlotKey("internal-slot:1"));
        assertFalse(InternalSlotEsimPort.isInternalSlotKey(READER));
        assertEquals(1, InternalSlotEsimPort.parseSlotIndex("internal-slot:1"));
        assertEquals(0, InternalSlotEsimPort.parseOmapiSlotIndex("SIM"));
        assertEquals(0, InternalSlotEsimPort.parseOmapiSlotIndex("SIM1"));
        assertEquals(1, InternalSlotEsimPort.parseOmapiSlotIndex("SIM2"));
        assertEquals(-1, InternalSlotEsimPort.parseOmapiSlotIndex("eSE1"));

        // OMAPI always throws SecurityException (ARA-M cert mismatch!)
        InternalSlotEsimPort.OmapiBackend denyingOmapi = new InternalSlotEsimPort.OmapiBackend() {
            @Override
            public List<InternalSlotEsimPort.OmapiSlot> listSlots() {
                return Collections.singletonList(new InternalSlotEsimPort.OmapiSlot(0, "SIM1", true));
            }

            @Override
            public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2) {
                throw new SecurityException("ARA-M access rule denied");
            }
        };

        // 1. When OMAPI throws SecurityException AND Companion is NOT activated -> actionable ARA-M IOException
        InternalSlotEsimPort.CompanionBackend inactiveCompanion = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return false; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() { return Collections.emptyList(); }
            @Override public JSONObject executeEsimJson(JSONObject req) { return Json.obj("ok", false, "error_code", "companion_not_bound"); }
            @Override public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) { return false; }
            @Override public void refreshStatus() {}
        };
        InternalSlotEsimPort noCompPort = new InternalSlotEsimPort(denyingOmapi, inactiveCompanion);
        try (InternalSlotApduTranslator tr = noCompPort.newTranslator(0)) {
            assertEquals("019000", InternalSlotApduTranslator.toHexUpper(
                tr.transmit(InternalSlotApduTranslator.fromHex("0070000001"))));
            IOException araErr = assertThrows(IOException.class, () -> tr.transmit(
                InternalSlotApduTranslator.fromHex("01A4040010A0000005591010FFFFFFFF8900000100")));
            assertTrue("Error must explain ARA-M restriction: " + araErr.getMessage(),
                araErr.getMessage().contains("ARA-M"));
            assertTrue("Error must point to PhoneLink Companion in Settings: " + araErr.getMessage(),
                araErr.getMessage().contains("PhoneLink Companion") && araErr.getMessage().contains("Settings"));
        }

        // 2. When Companion IS activated -> automatic Tier 2 fallback to executeEsimJson!
        final List<String> barrierEvents = new CopyOnWriteArrayList<>();
        final AtomicInteger refreshCount = new AtomicInteger();
        final List<JSONObject> companionOps = new CopyOnWriteArrayList<>();
        final AtomicInteger companionCloseCount = new AtomicInteger();

        InternalSlotEsimPort.CompanionBackend activeCompanion = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return true; }

            @Override
            public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() {
                return Arrays.asList(
                    new PhoneLinkCompanionController.EsimSlotDescriptor(0, 20, true, true, EID, "SIM 1 Carrier"),
                    new PhoneLinkCompanionController.EsimSlotDescriptor(1, -1, true, true, "", "Blank eSIM"),
                    new PhoneLinkCompanionController.EsimSlotDescriptor(2, -1, false, false, "", "Empty Tray")
                );
            }

            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                companionOps.add(req);
                String op = req.optString("esim_op");
                if ("open_channel".equals(op)) {
                    String aidHex = req.optString("aid_hex");
                    if ("A0000005591010FFFFFFFF8900000100".equals(aidHex)) {
                        return Json.obj("ok", false, "status", 3, "sw_hex", "6A82", "error_code", "aid_not_found");
                    }
                    return Json.obj("ok", true, "session_token", "tok-slot0-1", "channel", 2,
                        "select_response_hex", "6F009000");
                }
                if ("transmit_apdu".equals(op)) {
                    int ins = req.optInt("ins");
                    int cla = req.optInt("cla");
                    if (ins == 0xC0 && cla == 0x80) {
                        return Json.obj("ok", true, "rapdu_hex", "6E00");
                    }
                    return Json.obj("ok", true, "rapdu_hex", "CAFE9000");
                }
                if ("close_channel".equals(op)) {
                    companionCloseCount.incrementAndGet();
                    return Json.obj("ok", true);
                }
                return Json.obj("ok", false, "error", "unknown_op");
            }

            @Override
            public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) {
                barrierEvents.add("slot=" + slotIndex + ":active=" + active + ":ttl=" + ttlMs);
                return true;
            }

            @Override
            public void refreshStatus() {
                refreshCount.incrementAndGet();
            }

            @Override
            public int subIdForSlot(int slotIndex) {
                return slotIndex == 0 ? 20 : -1;
            }
        };

        InternalSlotEsimPort dualTierPort = new InternalSlotEsimPort(denyingOmapi, activeCompanion);
        // Verify merged slot discovery (SIM 1 OMAPI+Companion + Blank eSIM Companion-only; Empty Tray omitted)
        List<InternalSlotEsimPort.InternalSlotInfo> slots = dualTierPort.listInternalSlots();
        assertEquals(2, slots.size());
        assertEquals("internal-slot:0", slots.get(0).targetKey);
        assertTrue(slots.get(0).omapiAvailable && slots.get(0).companionAvailable);
        assertEquals(20, slots.get(0).subId);
        assertEquals("internal-slot:1", slots.get(1).targetKey);
        assertEquals(-1, slots.get(1).subId);
        assertFalse(slots.get(1).omapiAvailable);
        assertTrue(slots.get(1).companionAvailable);

        // Wire into LocalEsimController with a USB arbiter that would THROW if accidentally touched!
        UsbReaderArbiter unusedUsbArbiter = new UsbReaderArbiter(
            (key, reset) -> { throw new AssertionError("USB arbiter must never be touched for internal-slot keys"); },
            null, null);
        FakeEsimBridge bridge = new FakeEsimBridge();
        LocalEsimNotificationStore store = LocalEsimNotificationStore.inMemory();
        LocalEsimController ctrl = new LocalEsimController(null, unusedUsbArbiter, bridge, store, dualTierPort);
        assertEquals(2, ctrl.listInternalEsimSlots().size());

        // Probe real APDU routing through LocalEsimController's internal translator during deleteProfile!
        bridge.onDeleteApduProbe = () -> {
            try {
                assertEquals("9000", InternalSlotApduTranslator.toHexUpper(
                    bridge.apduCb.transmit(InternalSlotApduTranslator.fromHex("80AA00000AA9088100820101830107"))));
                assertEquals("019000", InternalSlotApduTranslator.toHexUpper(
                    bridge.apduCb.transmit(InternalSlotApduTranslator.fromHex("0070000001"))));
                // AID #1 -> Companion 6A82
                assertEquals("6A82", InternalSlotApduTranslator.toHexUpper(
                    bridge.apduCb.transmit(InternalSlotApduTranslator.fromHex(
                        "01A4040010A0000005591010FFFFFFFF8900000100"))));
                // AID #2 -> Companion opens logical channel after OMAPI SecurityException!
                assertEquals("6F009000", InternalSlotApduTranslator.toHexUpper(
                    bridge.apduCb.transmit(InternalSlotApduTranslator.fromHex(
                        "01A4040010A06573746B6D65FFFF4953442D522030"))));
                // STORE DATA + GET RESPONSE (with 80C0->00C0 retry)
                assertEquals("CAFE9000", InternalSlotApduTranslator.toHexUpper(
                    bridge.apduCb.transmit(InternalSlotApduTranslator.fromHex("81E2910003BF3E00"))));
                assertEquals("CAFE9000", InternalSlotApduTranslator.toHexUpper(
                    bridge.apduCb.transmit(InternalSlotApduTranslator.fromHex("81C0000004"))));
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        };

        // ESIM_FINAL physical delete on internal-slot:0 persists retained notification & brackets with barrier!
        LocalEsimNotificationStore.RetainedNotification retained =
            ctrl.deleteProfile("internal-slot:0", "8944110000000002420", EID);
        assertNotNull(retained);
        assertEquals(42L, retained.sequenceNumber);
        assertEquals("delete", retained.event);
        assertEquals(1, store.listNotifications(EID).size());
        assertEquals(Arrays.asList("slot=0:active=true:ttl=60000", "slot=0:active=false:ttl=0"), barrierEvents);
        assertEquals(2, refreshCount.get());

        // Failure case: deleteProfile throws -> slot barrier MUST still be released in finally!
        barrierEvents.clear();
        bridge.onDeleteApduProbe = null;
        bridge.failDelete = true;
        assertThrows(IOException.class,
            () -> ctrl.deleteProfile("internal-slot:0", "8944110000000002420", EID));
        assertEquals(Arrays.asList("slot=0:active=true:ttl=60000", "slot=0:active=false:ttl=0"), barrierEvents);
        assertEquals(4, refreshCount.get());

        // Verify closeRuntime closes active internal translator (sending close_channel to Companion)
        ctrl.closeRuntime();
        assertEquals(1, companionCloseCount.get());
    }

    @Test
    public void internalSlotProactive91xxStaleSubIdEvictionAndFailClosedBarrierRedGreen() throws Exception {
        // 1. EA-M1: 91 xx proactive UICC REFRESH SW must be normalized to 90 00 preserving payload bytes
        InternalSlotApduTranslator translator = new InternalSlotApduTranslator((aid, p2) ->
            InternalSlotApduTranslator.OpenResult.opened(new InternalSlotApduTranslator.ChannelHandle() {
                @Override
                public byte[] transmit(int baseCla, byte[] rawCmd) {
                    return new byte[]{(byte) 0xBF, 0x31, 0x03, (byte) 0x80, 0x01, 0x00, (byte) 0x91, 0x1A};
                }
                @Override public void close() {}
            }, new byte[]{0x6F, 0x02, 0x01, 0x02, (byte) 0x91, 0x0E}));

        assertEquals("019000", InternalSlotApduTranslator.toHexUpper(
            translator.transmit(InternalSlotApduTranslator.fromHex("0070000001"))));
        byte[] selResp = translator.transmit(InternalSlotApduTranslator.fromHex(
            "01A4040010A06573746B6D65FFFF4953442D522030"));
        assertEquals("SELECT trailing 91 0E must rewrite to 90 00 preserving FCI",
            "6F0201029000", InternalSlotApduTranslator.toHexUpper(selResp));
        byte[] storeResp = translator.transmit(InternalSlotApduTranslator.fromHex("81E2910003BF3100"));
        assertEquals("STORE DATA trailing 91 1A must rewrite to 90 00 preserving payload",
            "BF31038001009000", InternalSlotApduTranslator.toHexUpper(storeResp));

        // 2. EA-M2 (a): Stale subId eviction — once slot 0 is blanked (subIdForSlot returns -1),
        //    open_channel MUST pass sub_id = -1 instead of a stale cached sub_id = 20!
        final AtomicInteger liveSubId = new AtomicInteger(20);
        final List<JSONObject> compReqs = new CopyOnWriteArrayList<>();
        final AtomicBoolean rejectBarrier = new AtomicBoolean(false);
        InternalSlotEsimPort.OmapiBackend nullOmapi = new InternalSlotEsimPort.OmapiBackend() {
            @Override public List<InternalSlotEsimPort.OmapiSlot> listSlots() { return Collections.emptyList(); }
            @Override public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2) {
                return null; // EA-L1: OMAPI openLogicalChannel == null must fall through to Tier 2
            }
        };
        InternalSlotEsimPort.CompanionBackend comp = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return true; }
            @Override
            public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() {
                return Collections.singletonList(
                    new PhoneLinkCompanionController.EsimSlotDescriptor(0, liveSubId.get(), true, true, "", "Slot 0"));
            }
            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                compReqs.add(req);
                if ("open_channel".equals(req.optString("esim_op"))) {
                    return Json.obj("ok", true, "session_token", "tok-live", "select_response_hex", "9000");
                }
                return Json.obj("ok", true);
            }
            @Override
            public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) {
                return !rejectBarrier.get();
            }
            @Override public void refreshStatus() {}
            @Override public int subIdForSlot(int slotIndex) { return slotIndex == 0 ? liveSubId.get() : -1; }
        };
        InternalSlotEsimPort port = new InternalSlotEsimPort(nullOmapi, comp);
        // First listInternalSlots sees sub_id = 20
        assertEquals(20, port.listInternalSlots().get(0).subId);
        // Now card in slot 0 is swapped/blanked -> live subId becomes -1
        liveSubId.set(-1);
        try (InternalSlotApduTranslator tr = port.newTranslator(0)) {
            tr.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            assertEquals("9000", InternalSlotApduTranslator.toHexUpper(tr.transmit(
                InternalSlotApduTranslator.fromHex("01A4040010A06573746B6D65FFFF4953442D522030"))));
        }
        JSONObject openReq = compReqs.stream()
            .filter(r -> "open_channel".equals(r.optString("esim_op"))).findFirst().orElse(null);
        assertNotNull(openReq);
        assertEquals("Blanked slot must NOT reuse stale cached sub_id", -1, openReq.getInt("sub_id"));

        // 3. EA-M2 (b): Fail-closed setSlotEsimBarrier — when Companion rejects with call_busy,
        //    throw IOException propagating call_busy without mutating card, and unlock cleanly!
        rejectBarrier.set(true);
        final AtomicBoolean localCallActive = new AtomicBoolean(false);
        InternalSlotEsimPort.CompanionBackend busyBarrierComp = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return true; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() { return Collections.emptyList(); }
            @Override public JSONObject executeEsimJson(JSONObject req) { return Json.obj("ok", true); }
            @Override public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) { return !rejectBarrier.get(); }
            @Override
            public JSONObject setSlotEsimBarrierJson(int slotIndex, boolean active, long ttlMs) {
                if (active && rejectBarrier.get()) {
                    return Json.obj("ok", false, "error_code", "call_busy", "error", "Active cellular call on slot");
                }
                return Json.obj("ok", true);
            }
            @Override public void refreshStatus() {}
        };
        InternalSlotEsimPort.OmapiBackend tier1AllowOmapi = new InternalSlotEsimPort.OmapiBackend() {
            @Override public List<InternalSlotEsimPort.OmapiSlot> listSlots() {
                return Collections.singletonList(new InternalSlotEsimPort.OmapiSlot(0, "SIM1", true));
            }
            @Override
            public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2) {
                return InternalSlotApduTranslator.OpenResult.opened(new InternalSlotApduTranslator.ChannelHandle() {
                    @Override public byte[] transmit(int baseCla, byte[] rawCmd) { return new byte[]{(byte) 0x90, 0x00}; }
                    @Override public void close() {}
                }, new byte[]{(byte) 0x90, 0x00});
            }
        };
        InternalSlotEsimPort guardedPort = new InternalSlotEsimPort(tier1AllowOmapi, busyBarrierComp, localCallActive::get);
        FakeEsimBridge bridge = new FakeEsimBridge();
        AtomicInteger deleteProbeHits = new AtomicInteger();
        bridge.onDeleteApduProbe = deleteProbeHits::incrementAndGet;
        LocalEsimController ctrl = new LocalEsimController(null, localArbiter(), bridge,
            LocalEsimNotificationStore.inMemory(), guardedPort);

        IOException barrierErr = assertThrows(IOException.class,
            () -> ctrl.deleteProfile("internal-slot:0", "8944110000000002420", EID));
        assertTrue("Barrier error must propagate call_busy: " + barrierErr.getMessage(),
            barrierErr.getMessage().contains("call_busy"));
        assertEquals("Card must NOT be mutated when barrier fails closed", 0, deleteProbeHits.get());

        // Also verify local in-call guard blocks BOTH Tier 1 OMAPI openChannel AND beginSlotWriteBarrier!
        rejectBarrier.set(false);
        localCallActive.set(true);
        try (InternalSlotApduTranslator tr = guardedPort.newTranslator(0)) {
            tr.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            IOException omBusy = assertThrows(IOException.class, () -> tr.transmit(
                InternalSlotApduTranslator.fromHex("01A4040010A06573746B6D65FFFF4953442D522030")));
            assertTrue("Local in-call guard must block Tier 1 OMAPI: " + omBusy.getMessage(),
                omBusy.getMessage().contains("call_busy"));
        }
        IOException localCallBarrierErr = assertThrows(IOException.class,
            () -> ctrl.deleteProfile("internal-slot:0", "8944110000000002420", EID));
        assertTrue(localCallBarrierErr.getMessage().contains("call_busy"));
        assertEquals(0, deleteProbeHits.get());

        // After call ends, slot lock is NOT deadlocked and delete succeeds cleanly!
        localCallActive.set(false);
        assertNotNull(ctrl.deleteProfile("internal-slot:0", "8944110000000002420", EID));
        assertEquals(1, deleteProbeHits.get());

        // 4. EA-M2 (c): ARA-M + isdr_restricted on standard GSMA ISD-R enriches "eUICC application not found"
        InternalSlotEsimPort.OmapiBackend araDenyOmapi = new InternalSlotEsimPort.OmapiBackend() {
            @Override public List<InternalSlotEsimPort.OmapiSlot> listSlots() {
                return Collections.singletonList(new InternalSlotEsimPort.OmapiSlot(0, "SIM1", true));
            }
            @Override public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2) {
                throw new SecurityException("ARA-M denied");
            }
        };
        InternalSlotEsimPort.CompanionBackend isdrRestrictedComp = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return true; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() { return Collections.emptyList(); }
            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                if ("open_channel".equals(req.optString("esim_op"))) {
                    if (InternalSlotEsimPort.GSMA_ISDR_AID_HEX.equals(req.optString("aid_hex"))) {
                        return Json.obj("ok", false, "error_code", "isdr_restricted",
                            "error", "Standard GSMA ISD-R restricted to EuiccService");
                    }
                    return Json.obj("ok", false, "status", 3, "sw_hex", "6A82", "error_code", "aid_not_found");
                }
                return Json.obj("ok", true);
            }
            @Override public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) { return true; }
            @Override public void refreshStatus() {}
        };
        InternalSlotEsimPort restrictedPort = new InternalSlotEsimPort(araDenyOmapi, isdrRestrictedComp);
        FakeEsimBridge isdrBridge = new FakeEsimBridge();
        isdrBridge.onListProfilesApduProbe = () -> {
            try {
                // Probe #1: standard GSMA ISD-R -> Tier 1 ARA-M denied + Tier 2 isdr_restricted
                isdrBridge.apduCb.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
                assertThrows(IOException.class, () -> isdrBridge.apduCb.transmit(
                    InternalSlotApduTranslator.fromHex("01A4040010" + InternalSlotEsimPort.GSMA_ISDR_AID_HEX)));
                // Probe #2: vendor AID -> 6A82
                isdrBridge.apduCb.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
                assertEquals("6A82", InternalSlotApduTranslator.toHexUpper(
                    isdrBridge.apduCb.transmit(InternalSlotApduTranslator.fromHex(
                        "01A4040010A06573746B6D65FFFF4953442D522030"))));
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        };
        isdrBridge.listProfilesOverride = Json.obj("ok", false, "error", "eUICC application not found").toString();
        LocalEsimController restrictedCtrl = new LocalEsimController(null, localArbiter(), isdrBridge,
            LocalEsimNotificationStore.inMemory(), restrictedPort);
        IOException enriched = assertThrows(IOException.class, () -> restrictedCtrl.loadInventory("internal-slot:0"));
        assertTrue("Enriched error must mention ARA-M: " + enriched.getMessage(),
            enriched.getMessage().contains("ARA-M"));
        assertTrue("Enriched error must mention isdr_restricted: " + enriched.getMessage(),
            enriched.getMessage().contains("isdr_restricted"));

        // 5. EA-L2: Busy logical channel (6A81 / missing_logical_channel) on GSMA ISD-R after OMAPI ARA-M
        //    must report 6A81 and MUST NOT be mislabeled as isdr_restricted!
        InternalSlotEsimPort.CompanionBackend busyChannelComp = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return true; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() { return Collections.emptyList(); }
            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                return Json.obj("ok", false, "status", 2, "sw_hex", "6A81", "error_code", "missing_logical_channel");
            }
            @Override public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) { return true; }
            @Override public void refreshStatus() {}
        };
        InternalSlotEsimPort busyChanPort = new InternalSlotEsimPort(araDenyOmapi, busyChannelComp);
        try (InternalSlotApduTranslator tr = busyChanPort.newTranslator(0)) {
            tr.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            IOException chErr = assertThrows(IOException.class, () -> tr.transmit(
                InternalSlotApduTranslator.fromHex("01A4040010" + InternalSlotEsimPort.GSMA_ISDR_AID_HEX)));
            assertTrue("6A81 must report missing logical channel: " + chErr.getMessage(),
                chErr.getMessage().contains("6A81"));
            assertFalse("6A81 must NOT be mislabeled isdr_restricted: " + chErr.getMessage(),
                chErr.getMessage().contains("isdr_restricted"));
            assertEquals("eUICC application not found",
                busyChanPort.enrichInternalSlotError("internal-slot:0", "eUICC application not found"));
        }
    }
}
