package com.lovitus.mddagent.local;

import android.os.IBinder;
import android.os.IInterface;
import android.os.Parcel;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.BufferedReader;
import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.FileDescriptor;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.io.PipedInputStream;
import java.io.PipedOutputStream;
import java.io.PrintStream;
import java.io.StringReader;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

/**
 * Deterministic JVM unit tests for Task 1 (D.2):
 * <ul>
 *   <li>Tier-1 OMAPI -> Tier-2 Companion -> Opt-In Tier-3 Root fallback order &amp; fail-closed default.</li>
 *   <li>Slot 1 discovery absent from OMAPI &amp; Companion via opt-in Tier-3 RootBackend.</li>
 *   <li>Existing {@code call_busy} guard and Companion {@code set_slot_barrier} preservation.</li>
 *   <li>{@link RootEsimHelper} framed JSON protocol, OpenEUICC empty-AID manual-SELECT fallback
 *       (including multi-round {@code 61xx GET RESPONSE} and {@code 6A82} close), and EOF leak cleanup.</li>
 *   <li>Dynamic reflection matcher across Android 13-16 {@code ITelephony} parameter variants.</li>
 * </ul>
 */
public class InternalSlotEsimPortTest {

    private static final String GSMA_AID = InternalSlotEsimPort.GSMA_ISDR_AID_HEX;
    private static final String ESTK_AID = "A06573746B6D65FFFF4953442D522030";

    @Test
    public void tier3RootFailsClosedWhenDisabledAndSucceedsWhenEnabledIncludingSlot1() throws Exception {
        AtomicInteger rootListCalls = new AtomicInteger();
        AtomicInteger rootExecCalls = new AtomicInteger();
        AtomicInteger rootCloseBackendCalls = new AtomicInteger();
        List<String> rootOps = new CopyOnWriteArrayList<>();

        InternalSlotEsimPort.OmapiBackend araDenySlot0OnlyOmapi = new InternalSlotEsimPort.OmapiBackend() {
            @Override
            public List<InternalSlotEsimPort.OmapiSlot> listSlots() {
                // Only SIM1 (Slot 0) visible; SIM2 (Slot 1) absent from OMAPI!
                return Collections.singletonList(new InternalSlotEsimPort.OmapiSlot(0, "SIM1", true));
            }

            @Override
            public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2) {
                if (slotIndex == 0) {
                    throw new SecurityException("ARA-M certificate mismatch");
                }
                return null;
            }
        };

        InternalSlotEsimPort.CompanionBackend isdrRestrictedComp = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return true; }

            @Override
            public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() {
                return Collections.singletonList(
                    new PhoneLinkCompanionController.EsimSlotDescriptor(0, 12, true, true, "", "SIM 1"));
            }

            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                JSONObject err = new JSONObject();
                try {
                    err.put("ok", false);
                    err.put("error_code", "isdr_restricted");
                    err.put("error", "PhoneInterfaceManager rejected ISD-R for non-radio caller");
                } catch (Exception ignored) {}
                return err;
            }

            @Override public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) { return true; }
            @Override public void refreshStatus() {}
            @Override public int subIdForSlot(int slotIndex) { return slotIndex == 0 ? 12 : -1; }
        };

        InternalSlotEsimPort.RootBackend fakeRoot = new InternalSlotEsimPort.RootBackend() {
            @Override public boolean isSuBinaryPresent() { return true; }

            @Override
            public List<PhoneLinkCompanionController.EsimSlotDescriptor> listSlots() {
                rootListCalls.incrementAndGet();
                return Arrays.asList(
                    new PhoneLinkCompanionController.EsimSlotDescriptor(0, 12, true, true, "", "SIM 1"),
                    new PhoneLinkCompanionController.EsimSlotDescriptor(1, -1, true, true, "", "Removable eSIM Slot 1")
                );
            }

            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                rootExecCalls.incrementAndGet();
                String op = req.optString("op");
                rootOps.add(op + ":slot=" + req.optInt("slot_index", -1));
                JSONObject resp = new JSONObject();
                try {
                    if ("open_channel".equals(op)) {
                        resp.put("ok", true);
                        resp.put("session_token", "root-tok-" + req.optInt("slot_index"));
                        resp.put("channel", 2);
                        resp.put("select_response_hex", "6F0201029000");
                    } else if ("transmit_apdu".equals(op)) {
                        int ins = req.optInt("ins");
                        int cla = req.optInt("cla");
                        if (ins == 0xC0 && cla == 0x80) {
                            resp.put("ok", true);
                            resp.put("rapdu_hex", "6E00");
                        } else {
                            resp.put("ok", true);
                            resp.put("rapdu_hex", "BF3E0211229000");
                        }
                    } else if ("close_channel".equals(op)) {
                        resp.put("ok", true);
                    }
                } catch (Exception ignored) {}
                return resp;
            }

            @Override
            public void close() {
                rootCloseBackendCalls.incrementAndGet();
            }
        };

        InternalSlotEsimPort port = new InternalSlotEsimPort(
            araDenySlot0OnlyOmapi, isdrRestrictedComp, fakeRoot, () -> false);

        // 1. Default is DISABLED (root_internal_esim_enabled == false) -> NEVER touches RootBackend!
        assertFalse(port.isRootInternalEsimEnabled());
        assertTrue(port.isSuBinaryPresent());
        List<InternalSlotEsimPort.InternalSlotInfo> slotsDisabled = port.listInternalSlots();
        assertEquals("Slot 1 must NOT be probed via root while disabled", 1, slotsDisabled.size());
        assertEquals(0, rootListCalls.get());

        try (InternalSlotApduTranslator tr = port.newTranslator(0)) {
            tr.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            IOException restrictedErr = assertThrows(IOException.class, () -> tr.transmit(
                InternalSlotApduTranslator.fromHex("01A4040010" + GSMA_AID)));
            assertTrue("Error must report isdr_restricted: " + restrictedErr.getMessage(),
                restrictedErr.getMessage().contains("isdr_restricted"));
            assertTrue("Error must hint at Root Internal-Slot eSIM Mode when su is present: " + restrictedErr.getMessage(),
                restrictedErr.getMessage().contains("Root Internal-Slot eSIM Mode"));
            assertTrue(port.hasIsdrRestrictionDiagnostic("internal-slot:0"));
        }
        assertEquals("RootBackend must NEVER be called when disabled", 0, rootExecCalls.get());

        // 2. Enable opt-in Root Mode -> discovers Slot 1 AND succeeds on both Slot 0 and Slot 1!
        port.setRootInternalEsimEnabled(true);
        assertTrue(port.isRootInternalEsimEnabled());
        List<InternalSlotEsimPort.InternalSlotInfo> slotsEnabled = port.listInternalSlots();
        assertEquals(2, slotsEnabled.size());
        assertEquals("internal-slot:0", slotsEnabled.get(0).targetKey);
        assertTrue(slotsEnabled.get(0).rootAvailable);
        assertEquals("internal-slot:1", slotsEnabled.get(1).targetKey);
        assertFalse(slotsEnabled.get(1).omapiAvailable);
        assertFalse(slotsEnabled.get(1).companionAvailable);
        assertTrue(slotsEnabled.get(1).rootAvailable);
        assertEquals(-1, slotsEnabled.get(1).subId);

        // Open Slot 0 (Tier 1 ARA-M -> Tier 2 isdr_restricted -> Tier 3 Root!)
        try (InternalSlotApduTranslator tr0 = port.newTranslator(0)) {
            assertEquals("019000", InternalSlotApduTranslator.toHexUpper(
                tr0.transmit(InternalSlotApduTranslator.fromHex("0070000001"))));
            assertEquals("6F0201029000", InternalSlotApduTranslator.toHexUpper(
                tr0.transmit(InternalSlotApduTranslator.fromHex("01A4040010" + GSMA_AID))));
            // Verify GET RESPONSE 80 C0 -> 6E00 -> 00 C0 retry works identically over Tier 3 Root!
            assertEquals("BF3E0211229000", InternalSlotApduTranslator.toHexUpper(
                tr0.transmit(InternalSlotApduTranslator.fromHex("81C0000010"))));
        }
        assertFalse(port.hasIsdrRestrictionDiagnostic("internal-slot:0"));

        // Open Slot 1 (absent from OMAPI, Companion rejects -> Tier 3 Root succeeds!)
        try (InternalSlotApduTranslator tr1 = port.newTranslator(1)) {
            assertEquals("019000", InternalSlotApduTranslator.toHexUpper(
                tr1.transmit(InternalSlotApduTranslator.fromHex("0070000001"))));
            assertEquals("6F0201029000", InternalSlotApduTranslator.toHexUpper(
                tr1.transmit(InternalSlotApduTranslator.fromHex("01A4040010" + GSMA_AID))));
        }
        assertTrue(rootOps.contains("open_channel:slot=0"));
        assertTrue(rootOps.contains("open_channel:slot=1"));
        assertTrue(rootOps.contains("close_channel:slot=-1"));

        // 3. Disabling Root Mode immediately closes the persistent RootBackend!
        port.setRootInternalEsimEnabled(false);
        assertEquals(1, rootCloseBackendCalls.get());
    }

    @Test
    public void tierPriorityCallBusyAndCompanionBarrierPreservedWhenRootEnabled() throws Exception {
        AtomicBoolean callActive = new AtomicBoolean(false);
        AtomicInteger rootHits = new AtomicInteger();
        AtomicInteger companionHits = new AtomicInteger();
        List<String> barrierLog = new ArrayList<>();

        InternalSlotEsimPort.OmapiBackend omapiAllowSlot0Only = new InternalSlotEsimPort.OmapiBackend() {
            @Override public List<InternalSlotEsimPort.OmapiSlot> listSlots() {
                return Collections.singletonList(new InternalSlotEsimPort.OmapiSlot(0, "SIM1", true));
            }
            @Override public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2) {
                if (slotIndex == 0) {
                    return InternalSlotApduTranslator.OpenResult.opened(new InternalSlotApduTranslator.ChannelHandle() {
                        @Override public byte[] transmit(int baseCla, byte[] rawCmd) { return new byte[]{(byte) 0x90, 0x00}; }
                        @Override public void close() {}
                    }, new byte[]{(byte) 0x90, 0x00});
                }
                throw new SecurityException("ARA-M blocked on slot 1");
            }
        };

        InternalSlotEsimPort.CompanionBackend compAllowEstkOnSlot1 = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return true; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() { return Collections.emptyList(); }
            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                companionHits.incrementAndGet();
                JSONObject ok = new JSONObject();
                try {
                    ok.put("ok", true);
                    ok.put("session_token", "comp-slot1");
                    ok.put("select_response_hex", "9000");
                } catch (Exception ignored) {}
                return ok;
            }
            @Override
            public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) {
                barrierLog.add(slotIndex + ":" + active);
                return true;
            }
            @Override public void refreshStatus() {}
        };

        InternalSlotEsimPort.RootBackend spyRoot = new InternalSlotEsimPort.RootBackend() {
            @Override public boolean isSuBinaryPresent() { return true; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listSlots() { return Collections.emptyList(); }
            @Override public JSONObject executeEsimJson(JSONObject req) {
                rootHits.incrementAndGet();
                return new JSONObject();
            }
        };

        InternalSlotEsimPort port = new InternalSlotEsimPort(
            omapiAllowSlot0Only, compAllowEstkOnSlot1, spyRoot, callActive::get);
        port.setRootInternalEsimEnabled(true);

        // Tier 1 OMAPI succeeds on Slot 0 -> NEVER touches Companion or Root!
        try (InternalSlotApduTranslator tr0 = port.newTranslator(0)) {
            tr0.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            assertEquals("9000", InternalSlotApduTranslator.toHexUpper(
                tr0.transmit(InternalSlotApduTranslator.fromHex("01A4040010" + GSMA_AID))));
        }
        assertEquals(0, companionHits.get());
        assertEquals(0, rootHits.get());

        // Tier 1 ARA-M fails on Slot 1, Tier 2 Companion succeeds -> NEVER touches Root!
        try (InternalSlotApduTranslator tr1 = port.newTranslator(1)) {
            tr1.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            assertEquals("9000", InternalSlotApduTranslator.toHexUpper(
                tr1.transmit(InternalSlotApduTranslator.fromHex("01A4040010" + ESTK_AID))));
        }
        assertTrue(companionHits.get() >= 1);
        assertEquals(0, rootHits.get());

        // Companion slot barrier is still acquired & released cleanly while Root mode is enabled!
        try (InternalSlotEsimPort.SlotBarrierLease lease = port.beginSlotWriteBarrier(0, 30_000L)) {
            assertNotNull(lease);
        }
        assertEquals(Arrays.asList("0:true", "0:false"), barrierLog);

        // Active cellular call blocks ALL tiers including Tier 3 Root fail-closed!
        callActive.set(true);
        try (InternalSlotApduTranslator trBusy = port.newTranslator(1)) {
            trBusy.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            IOException busyErr = assertThrows(IOException.class, () -> trBusy.transmit(
                InternalSlotApduTranslator.fromHex("01A4040010" + GSMA_AID)));
            assertTrue(busyErr.getMessage().contains("call_busy"));
        }
        assertEquals(0, rootHits.get());
    }

    @Test
    public void rootEsimHelperFramingEmptyAidManualSelectGetResponseAndEofCleanup() throws Exception {
        // Verify calling package selection by UID
        assertEquals("com.android.phone", RootEsimHelper.chooseCallingPackage(RootEsimHelper.UID_RADIO));
        assertEquals("com.android.phone", RootEsimHelper.chooseCallingPackage(RootEsimHelper.UID_ROOT));
        assertEquals("com.android.se", RootEsimHelper.chooseCallingPackage(RootEsimHelper.UID_SECURE_ELEMENT));

        // Verify response framing ignores stray Android framework stdout chatter
        assertNull(RootEsimHelper.parseResponseLine("W/Telephony: stray log line"));
        assertNull(RootEsimHelper.parseResponseLine("{\"ok\":true}"));
        JSONObject framed = RootEsimHelper.parseResponseLine(
            RootEsimHelper.formatResponseLine(new JSONObject().put("ok", true).put("uid", 1001)));
        assertNotNull(framed);
        assertTrue(framed.getBoolean("ok"));
        assertEquals(1001, framed.getInt("uid"));

        List<String> closedChannels = new ArrayList<>();
        AtomicInteger nextChannel = new AtomicInteger(1);

        RootEsimHelper.TelephonyOps fakeOps = new RootEsimHelper.TelephonyOps() {
            @Override public int myUid() { return RootEsimHelper.UID_RADIO; }
            @Override public String callingPackage() { return "com.android.phone"; }

            @Override
            public List<RootEsimHelper.SlotRecord> listSlots() {
                return Arrays.asList(
                    new RootEsimHelper.SlotRecord(0, 7, true, false, "", "Carrier A"),
                    new RootEsimHelper.SlotRecord(1, -1, true, true, "89049032001001234500012345678901", "")
                );
            }

            @Override
            public RootEsimHelper.RawOpenResponse openLogicalChannel(
                    RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                    int subId, String aidHex, int p2) {
                // Simulate vendor RIL rejecting explicit ISD-R AID, accepting empty AID ""!
                if (aidHex != null && !aidHex.isEmpty()) {
                    return RootEsimHelper.RawOpenResponse.error(
                        RootEsimHelper.STATUS_UNKNOWN_ERROR, false, "RIL rejected explicit AID");
                }
                if (mode == RootEsimHelper.ChannelMode.BY_PORT && "".equals(aidHex)) {
                    return RootEsimHelper.RawOpenResponse.ok(nextChannel.getAndIncrement(), "");
                }
                return null;
            }

            @Override
            public String transmitApdu(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                       int subId, int channel, int cla, int ins, int p1, int p2, int p3, String dataHex) {
                if (ins == 0xA4) {
                    if (GSMA_AID.equals(dataHex)) {
                        // Return 61 04 to test multi-round GET RESPONSE during manual SELECT!
                        return "6104";
                    }
                    // Unknown vendor AID -> 6A82 (helper must close channel immediately!)
                    return "6A82";
                }
                if (ins == 0xC0) {
                    if (p3 == 4) return "6F0411226102";
                    if (p3 == 2) return "33449000";
                }
                if (ins == 0xE2) {
                    return "AA559000";
                }
                return "9000";
            }

            @Override
            public boolean closeLogicalChannel(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                               int subId, int channel) {
                closedChannels.add(mode + ":slot=" + slotIndex + ":ch=" + channel);
                return true;
            }
        };

        String inputScript = ""
            + "{\"op\":\"ping\"}\n"
            + "{\"op\":\"list_slots\"}\n"
            + "{\"op\":\"open_channel\",\"slot_index\":1,\"sub_id\":-1,\"aid_hex\":\"" + ESTK_AID + "\",\"p2\":0}\n"
            + "{\"op\":\"open_channel\",\"slot_index\":1,\"sub_id\":-1,\"aid_hex\":\"" + GSMA_AID + "\",\"p2\":0}\n";

        ByteArrayOutputStream rawOut = new ByteArrayOutputStream();
        try (BufferedReader in = new BufferedReader(new StringReader(inputScript));
             PrintStream out = new PrintStream(rawOut, true, StandardCharsets.UTF_8.name())) {
            RootEsimHelper.runLoop(in, out, fakeOps);
        }

        String[] lines = new String(rawOut.toByteArray(), StandardCharsets.UTF_8).trim().split("\n");
        assertEquals(4, lines.length);

        JSONObject pingResp = RootEsimHelper.parseResponseLine(lines[0]);
        assertNotNull(pingResp);
        assertTrue(pingResp.getBoolean("ok"));
        assertEquals(1001, pingResp.getInt("uid"));
        assertEquals("com.android.phone", pingResp.getString("calling_pkg"));

        JSONObject slotsResp = RootEsimHelper.parseResponseLine(lines[1]);
        assertNotNull(slotsResp);
        JSONArray slots = slotsResp.getJSONArray("slots");
        assertEquals(2, slots.length());
        assertEquals(1, slots.getJSONObject(1).getInt("slot_index"));
        assertEquals(-1, slots.getJSONObject(1).getInt("sub_id"));

        // Manual SELECT returning 6A82 -> immediately closed channel 1 and returned aid_not_found
        JSONObject missingResp = RootEsimHelper.parseResponseLine(lines[2]);
        assertNotNull(missingResp);
        assertFalse(missingResp.getBoolean("ok"));
        assertEquals("aid_not_found", missingResp.getString("error_code"));
        assertEquals("6A82", missingResp.getString("sw_hex"));
        assertTrue("Channel 1 must be closed immediately on 6A82",
            closedChannels.contains("BY_PORT:slot=1:ch=1"));

        // Manual SELECT returning 61 04 -> GET RESPONSE -> 61 02 -> GET RESPONSE -> 90 00!
        JSONObject openedResp = RootEsimHelper.parseResponseLine(lines[3]);
        assertNotNull(openedResp);
        assertTrue(openedResp.getBoolean("ok"));
        assertEquals(2, openedResp.getInt("channel"));
        assertEquals("6F04112233449000", openedResp.getString("select_response_hex"));

        // Stdin EOF triggered finally cleanup closing leaked channel 2!
        assertTrue("Leaked open channel 2 must be closed on stdin EOF",
            closedChannels.contains("BY_PORT:slot=1:ch=2"));
    }

    @SuppressWarnings("unused")
    public static final class IccLogicalChannelRequest {
        public int subId = -1;
        public int slotIndex = -1;
        public int portIndex = -1;
        public String callingPackage;
        public String aid;
        public int p2;
        public int channel = -1;
        public IBinder binder;
    }

    private static final class StubIBinder implements IBinder {
        @Override public String getInterfaceDescriptor() { return "test.binder"; }
        @Override public boolean pingBinder() { return true; }
        @Override public boolean isBinderAlive() { return true; }
        @Override public IInterface queryLocalInterface(String descriptor) { return null; }
        @Override public void dump(FileDescriptor fd, String[] args) {}
        @Override public void dumpAsync(FileDescriptor fd, String[] args) {}
        @Override public boolean transact(int code, Parcel data, Parcel reply, int flags) { return false; }
        @Override public void linkToDeath(DeathRecipient recipient, int flags) {}
        @Override public boolean unlinkToDeath(DeathRecipient recipient, int flags) { return true; }
    }

    @SuppressWarnings("unused")
    private static final class FakeITelephonyApi31Legacy {
        public String iccOpenLogicalChannelByPort(int slotIndex, int portIndex, String callingPkg, String aid, int p2) {
            return "open31:" + slotIndex + ":" + portIndex + ":" + callingPkg + ":" + aid + ":" + p2;
        }
        public String iccOpenLogicalChannelBySlot(int slotIndex, String callingPkg, String aid, int p2) {
            return "slot31:" + slotIndex + ":" + callingPkg + ":" + aid + ":" + p2;
        }
        public String iccTransmitApduLogicalChannelByPort(int slot, int port, int ch, int cla, int ins, int p1, int p2, int p3, String data) {
            return "tx31:" + slot + ":" + port + ":" + ch + ":" + data;
        }
        public boolean iccCloseLogicalChannelByPort(int slot, int port, int ch) {
            return true;
        }
    }

    /** Matches exact AOSP Android 13-16 ITelephony.aidl logical-channel signatures. */
    @SuppressWarnings("unused")
    private static final class FakeITelephonyApi36 {
        IccLogicalChannelRequest lastOpenReq;
        IccLogicalChannelRequest lastCloseReq;

        public String iccOpenLogicalChannel(IccLogicalChannelRequest request) {
            this.lastOpenReq = request;
            return "open36:sub=" + request.subId + ":slot=" + request.slotIndex + ":port=" + request.portIndex
                + ":pkg=" + request.callingPackage + ":aid=" + request.aid + ":p2=" + request.p2
                + ":binder=" + (request.binder != null);
        }
        public boolean iccCloseLogicalChannel(IccLogicalChannelRequest request) {
            this.lastCloseReq = request;
            return request.channel > 0 && "com.android.phone".equals(request.callingPackage);
        }
        public String iccTransmitApduLogicalChannelByPort(int slot, int port, int ch, int cla, int ins, int p1, int p2, int p3, String data) {
            return "txPort36:" + slot + ":" + port + ":" + ch + ":" + data;
        }
        public String iccTransmitApduLogicalChannel(int subId, int ch, int cla, int ins, int p1, int p2, int p3, String data) {
            return "txSub36:" + subId + ":" + ch + ":" + data;
        }
    }

    @Test
    public void dynamicReflectionMatcherHandlesAndroid13Through16IccLogicalChannelRequestAndLegacy() throws Exception {
        // 1. Legacy Android 10-12 primitive overloads still supported as fallback
        FakeITelephonyApi31Legacy legacy = new FakeITelephonyApi31Legacy();
        assertEquals("open31:1:0:com.android.phone:" + GSMA_AID + ":0",
            RootEsimHelper.matchOpenByPort(legacy.getClass(), 1, 0, "com.android.phone", GSMA_AID, 0).invoke(legacy));
        assertEquals("slot31:1:com.android.phone:" + GSMA_AID + ":0",
            RootEsimHelper.matchOpenBySlot(legacy.getClass(), 1, "com.android.phone", GSMA_AID, 0).invoke(legacy));
        assertEquals("tx31:1:0:2:BF3E00",
            RootEsimHelper.matchTransmitByPort(legacy.getClass(), 1, 0, "com.android.phone",
                2, 0x80, 0xE2, 0x91, 0x00, 3, "BF3E00").invoke(legacy));
        assertEquals(Boolean.TRUE,
            RootEsimHelper.matchCloseByPort(legacy.getClass(), 1, 0, "com.android.phone", 2).invoke(legacy));

        // 2. Real AOSP Android 13-16 1-arg IccLogicalChannelRequest open/close + ByPort/BySub transmit!
        FakeITelephonyApi36 api36 = new FakeITelephonyApi36();
        IBinder clientBinder = new StubIBinder();

        assertEquals("open36:sub=-1:slot=1:port=0:pkg=com.android.phone:aid=" + GSMA_AID + ":p2=0:binder=true",
            RootEsimHelper.matchOpenByPort(api36.getClass(), 1, 0, "com.android.phone", GSMA_AID, 0, clientBinder).invoke(api36));
        assertSame(clientBinder, api36.lastOpenReq.binder);
        assertEquals(-1, api36.lastOpenReq.subId);
        assertEquals(1, api36.lastOpenReq.slotIndex);
        assertEquals(0, api36.lastOpenReq.portIndex);

        assertEquals("open36:sub=-1:slot=1:port=0:pkg=com.android.phone:aid=" + GSMA_AID + ":p2=12:binder=true",
            RootEsimHelper.matchOpenBySlot(api36.getClass(), 1, "com.android.phone", GSMA_AID, 12, clientBinder).invoke(api36));

        assertEquals("open36:sub=9:slot=-1:port=0:pkg=com.android.phone:aid=" + GSMA_AID + ":p2=0:binder=true",
            RootEsimHelper.matchOpenBySub(api36.getClass(), 9, "com.android.phone", GSMA_AID, 0, clientBinder).invoke(api36));
        assertEquals(9, api36.lastOpenReq.subId);
        assertEquals(-1, api36.lastOpenReq.slotIndex);

        assertEquals("txPort36:1:0:2:BF3E00",
            RootEsimHelper.matchTransmitByPort(api36.getClass(), 1, 0, "com.android.phone",
                2, 0x80, 0xE2, 0x91, 0x00, 3, "BF3E00").invoke(api36));
        // matchTransmitBySlot falls back to ByPort(slotIndex, 0, ...) when BySlot is absent on API 33-36!
        assertEquals("txPort36:1:0:2:BF3E00",
            RootEsimHelper.matchTransmitBySlot(api36.getClass(), 1, "com.android.phone",
                2, 0x80, 0xE2, 0x91, 0x00, 3, "BF3E00").invoke(api36));
        assertEquals("txSub36:9:2:BF3E00",
            RootEsimHelper.matchTransmitBySub(api36.getClass(), 9, "com.android.phone",
                2, 0x80, 0xE2, 0x91, 0x00, 3, "BF3E00").invoke(api36));

        assertEquals(Boolean.TRUE,
            RootEsimHelper.matchCloseByPort(api36.getClass(), 1, 0, "com.android.phone", 2).invoke(api36));
        assertEquals(-1, api36.lastCloseReq.subId);
        assertEquals(1, api36.lastCloseReq.slotIndex);
        assertEquals(0, api36.lastCloseReq.portIndex);
        assertEquals(2, api36.lastCloseReq.channel);

        assertEquals(Boolean.TRUE,
            RootEsimHelper.matchCloseBySlot(api36.getClass(), 1, "com.android.phone", 3).invoke(api36));
        assertEquals(3, api36.lastCloseReq.channel);

        assertEquals(Boolean.TRUE,
            RootEsimHelper.matchCloseBySub(api36.getClass(), 9, "com.android.phone", 4).invoke(api36));
        assertEquals(9, api36.lastCloseReq.subId);
        assertEquals(-1, api36.lastCloseReq.slotIndex);
        assertEquals(4, api36.lastCloseReq.channel);
    }

    @Test
    public void explicitNotFoundSkipsEmptyAidFallbackAndPreservesMultiAidScan() throws Exception {
        AtomicInteger emptyAidOpenAttempts = new AtomicInteger();
        RootEsimHelper.TelephonyOps vendorCardOps = new RootEsimHelper.TelephonyOps() {
            @Override public int myUid() { return RootEsimHelper.UID_RADIO; }
            @Override public String callingPackage() { return "com.android.phone"; }
            @Override public List<RootEsimHelper.SlotRecord> listSlots() { return Collections.emptyList(); }

            @Override
            public RootEsimHelper.RawOpenResponse openLogicalChannel(
                    RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                    int subId, String aidHex, int p2) {
                if (aidHex == null || aidHex.isEmpty()) {
                    emptyAidOpenAttempts.incrementAndGet();
                    return RootEsimHelper.RawOpenResponse.ok(7, "");
                }
                if (GSMA_AID.equals(aidHex)) {
                    // Card explicitly answers 6A82 (absent GSMA AID on vendor white card)
                    return RootEsimHelper.RawOpenResponse.error(
                        RootEsimHelper.STATUS_NO_SUCH_ELEMENT, false, "STATUS_NO_SUCH_ELEMENT");
                }
                if (ESTK_AID.equals(aidHex)) {
                    return RootEsimHelper.RawOpenResponse.ok(3, "6F0201029000");
                }
                return RootEsimHelper.RawOpenResponse.error(
                    RootEsimHelper.STATUS_NO_SUCH_ELEMENT, false, "STATUS_NO_SUCH_ELEMENT");
            }

            @Override
            public String transmitApdu(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                       int subId, int channel, int cla, int ins, int p1, int p2, int p3, String dataHex) {
                // Simulate modem rejecting manual INS=0xA4 with 6999 if Step 4 were wrongly entered!
                return "6999";
            }

            @Override
            public boolean closeLogicalChannel(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                               int subId, int channel) {
                return true;
            }
        };

        RootEsimHelper.SessionProcessor processor = new RootEsimHelper.SessionProcessor(vendorCardOps);
        try {
            // Probe #1: absent GSMA AID -> MUST return aid_not_found (6A82) without entering Step 4!
            JSONObject resp1 = processor.handle(new JSONObject()
                .put("op", "open_channel").put("slot_index", 0).put("sub_id", -1)
                .put("aid_hex", GSMA_AID).put("p2", 0));
            assertFalse(resp1.getBoolean("ok"));
            assertEquals("aid_not_found", resp1.getString("error_code"));
            assertEquals("6A82", resp1.getString("sw_hex"));
            assertEquals("STATUS_NO_SUCH_ELEMENT must skip Step 4 empty-AID manual SELECT",
                0, emptyAidOpenAttempts.get());

            // Probe #2: vendor ESTK AID -> succeeds cleanly so euicc-go multi-AID scan works!
            JSONObject resp2 = processor.handle(new JSONObject()
                .put("op", "open_channel").put("slot_index", 0).put("sub_id", -1)
                .put("aid_hex", ESTK_AID).put("p2", 0));
            assertTrue(resp2.getBoolean("ok"));
            assertEquals(3, resp2.getInt("channel"));
            assertEquals("6F0201029000", resp2.getString("select_response_hex"));
        } finally {
            processor.closeAllChannels();
        }

        // Also verify inside Step 4 (when explicit open fails with STATUS_UNKNOWN_ERROR):
        // non-9000/non-6A82 SW on "" empty-AID records lastError and continues to null empty-AID!
        List<String> step4Closed = new ArrayList<>();
        RootEsimHelper.TelephonyOps step4ContinueOps = new RootEsimHelper.TelephonyOps() {
            @Override public int myUid() { return RootEsimHelper.UID_RADIO; }
            @Override public String callingPackage() { return "com.android.phone"; }
            @Override public List<RootEsimHelper.SlotRecord> listSlots() { return Collections.emptyList(); }
            @Override
            public RootEsimHelper.RawOpenResponse openLogicalChannel(
                    RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                    int subId, String aidHex, int p2) {
                if (aidHex != null && !aidHex.isEmpty()) {
                    return RootEsimHelper.RawOpenResponse.error(
                        RootEsimHelper.STATUS_UNKNOWN_ERROR, false, "RIL rejected explicit AID");
                }
                if (mode != RootEsimHelper.ChannelMode.BY_PORT) return null;
                return RootEsimHelper.RawOpenResponse.ok(aidHex == null ? 5 : 4, "");
            }
            @Override
            public String transmitApdu(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                       int subId, int channel, int cla, int ins, int p1, int p2, int p3, String dataHex) {
                // Channel 4 ("" AID) returns 6999 -> must close ch 4 and continue to null AID (ch 5 -> 9000)!
                return channel == 4 ? "6999" : "6F009000";
            }
            @Override
            public boolean closeLogicalChannel(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                               int subId, int channel) {
                step4Closed.add("ch=" + channel);
                return true;
            }
        };
        RootEsimHelper.SessionProcessor step4Proc = new RootEsimHelper.SessionProcessor(step4ContinueOps);
        try {
            JSONObject resp = step4Proc.handle(new JSONObject()
                .put("op", "open_channel").put("slot_index", 0).put("sub_id", -1)
                .put("aid_hex", GSMA_AID).put("p2", 0));
            assertTrue("Step 4 must continue past 6999 on '' AID to succeed on null AID", resp.getBoolean("ok"));
            assertEquals(5, resp.getInt("channel"));
            assertTrue(step4Closed.contains("ch=4"));
        } finally {
            step4Proc.closeAllChannels();
        }
    }

    @Test
    public void disablingRootBlocksInFlightHandleAndNeverRespawnsSu() throws Exception {
        // 1. SuAppProcessRootBackend fails closed with root_disabled before touching ioLock or su
        InternalSlotEsimPort.SuAppProcessRootBackend prodBackend =
            new InternalSlotEsimPort.SuAppProcessRootBackend(null);
        JSONObject disabledResp = prodBackend.executeEsimJson(new JSONObject().put("op", "ping"));
        assertFalse(disabledResp.getBoolean("ok"));
        assertEquals("root_disabled", disabledResp.getString("error_code"));
        assertTrue(prodBackend.listSlots().isEmpty());

        // Toggling setEnabled(false) returns asynchronously without blocking
        prodBackend.setEnabled(true);
        prodBackend.setEnabled(false);
        JSONObject afterOffResp = prodBackend.executeEsimJson(new JSONObject().put("op", "ping"));
        assertFalse(afterOffResp.getBoolean("ok"));
        assertEquals("root_disabled", afterOffResp.getString("error_code"));

        // 2. An in-flight RootChannelHandle opened while enabled must NOT invoke rootBackend.executeEsimJson
        //    on transmit() or close() after setRootInternalEsimEnabled(false)!
        AtomicInteger execCallsAfterDisable = new AtomicInteger();
        AtomicBoolean backendEnabled = new AtomicBoolean(false);
        InternalSlotEsimPort.OmapiBackend nullOmapi = new InternalSlotEsimPort.OmapiBackend() {
            @Override public List<InternalSlotEsimPort.OmapiSlot> listSlots() { return Collections.emptyList(); }
            @Override public InternalSlotApduTranslator.OpenResult openChannel(int slotIndex, byte[] aid, int p2) { return null; }
        };
        InternalSlotEsimPort.CompanionBackend inactiveComp = new InternalSlotEsimPort.CompanionBackend() {
            @Override public boolean isActivated() { return false; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listEsimSlots() { return Collections.emptyList(); }
            @Override public JSONObject executeEsimJson(JSONObject req) { return new JSONObject(); }
            @Override public boolean setSlotEsimBarrier(int slotIndex, boolean active, long ttlMs) { return false; }
            @Override public void refreshStatus() {}
        };
        InternalSlotEsimPort.RootBackend guardedRoot = new InternalSlotEsimPort.RootBackend() {
            @Override public boolean isSuBinaryPresent() { return true; }
            @Override public List<PhoneLinkCompanionController.EsimSlotDescriptor> listSlots() { return Collections.emptyList(); }
            @Override public void setEnabled(boolean enabled) { backendEnabled.set(enabled); }
            @Override
            public JSONObject executeEsimJson(JSONObject req) {
                if (!backendEnabled.get()) {
                    execCallsAfterDisable.incrementAndGet();
                    JSONObject err = new JSONObject();
                    try { err.put("ok", false); err.put("error_code", "root_disabled"); } catch (Exception ignored) {}
                    return err;
                }
                JSONObject ok = new JSONObject();
                try {
                    ok.put("ok", true);
                    ok.put("session_token", "tok-inflight");
                    ok.put("select_response_hex", "9000");
                } catch (Exception ignored) {}
                return ok;
            }
        };

        InternalSlotEsimPort port = new InternalSlotEsimPort(nullOmapi, inactiveComp, guardedRoot, () -> false);
        port.setRootInternalEsimEnabled(true);
        assertTrue(backendEnabled.get());

        try (InternalSlotApduTranslator tr = port.newTranslator(0)) {
            tr.transmit(InternalSlotApduTranslator.fromHex("0070000001"));
            assertEquals("9000", InternalSlotApduTranslator.toHexUpper(
                tr.transmit(InternalSlotApduTranslator.fromHex("01A4040010" + GSMA_AID))));

            // User toggles Root Mode OFF while channel is open
            port.setRootInternalEsimEnabled(false);
            assertFalse(backendEnabled.get());

            // In-flight transmit fails closed without calling rootBackend.executeEsimJson!
            IOException offErr = assertThrows(IOException.class,
                () -> tr.transmit(InternalSlotApduTranslator.fromHex("81E2910003BF3E00")));
            assertTrue(offErr.getMessage().contains("disabled"));

            // Closing translator / MANAGE CHANNEL CLOSE also must NOT invoke rootBackend.executeEsimJson!
            assertEquals("9000", InternalSlotApduTranslator.toHexUpper(
                tr.transmit(InternalSlotApduTranslator.fromHex("0070800100"))));
        }
        assertEquals("Disabling root must NEVER invoke rootBackend.executeEsimJson on transmit or close",
            0, execCallsAfterDisable.get());
    }

    @Test
    public void suCandidateCommandsOrderMagiskRadioFirstAndQuoteApkPathSafely() {
        List<String[]> cmds = InternalSlotEsimPort.SuAppProcessRootBackend.buildCandidateCommands(
            "/product/bin/su", "/data/app/test'dir/base.apk");
        assertEquals(5, cmds.size());
        // 1. Magisk single-prompt nested su -> UID 1001
        assertEquals("/product/bin/su", cmds.get(0)[0]);
        assertEquals("-c", cmds.get(0)[1]);
        assertTrue(cmds.get(0)[2].contains("/product/bin/su 1001 -c "));
        assertTrue(cmds.get(0)[2].contains(RootEsimHelper.class.getName()));
        // 2. Direct su 1001
        assertEquals("1001", cmds.get(1)[1]);
        assertTrue(cmds.get(1)[3].contains("CLASSPATH='/data/app/test'\\''dir/base.apk'"));
        // 3-4. UID 1068 (secure_element)
        assertTrue(cmds.get(2)[2].contains("1068"));
        assertEquals("1068", cmds.get(3)[1]);
        // 5. UID 0 fallback
        assertEquals("-c", cmds.get(4)[1]);
        assertFalse(cmds.get(4)[2].contains("1001"));
    }

    @Test
    public void physicalSlotPortResolutionAndMissingResourceFallsThroughToBySub() throws Exception {
        // 1. Blank eSIM on Physical Slot 1, Port 1 mapped to Logical Slot 0 (subId = -1)
        List<String> calls = new ArrayList<>();
        RootEsimHelper.TelephonyOps mepOps = new RootEsimHelper.TelephonyOps() {
            @Override public int myUid() { return RootEsimHelper.UID_RADIO; }
            @Override public String callingPackage() { return "com.android.phone"; }
            @Override public List<RootEsimHelper.SlotRecord> listSlots() { return Collections.emptyList(); }
            @Override public int[] resolvePhysicalSlotAndPort(int logicalSlotIndex) {
                return logicalSlotIndex == 0 ? new int[]{1, 1} : new int[]{logicalSlotIndex, 0};
            }
            @Override
            public RootEsimHelper.RawOpenResponse openLogicalChannel(
                    RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                    int subId, String aidHex, int p2) {
                calls.add("open:" + mode + ":phys=" + slotIndex + ":port=" + portIndex + ":sub=" + subId);
                if (mode == RootEsimHelper.ChannelMode.BY_PORT && slotIndex == 1 && portIndex == 1) {
                    return RootEsimHelper.RawOpenResponse.ok(2, "6F009000");
                }
                return RootEsimHelper.RawOpenResponse.error(RootEsimHelper.STATUS_MISSING_RESOURCE, false, "no uicc");
            }
            @Override
            public String transmitApdu(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                       int subId, int channel, int cla, int ins, int p1, int p2, int p3, String dataHex) {
                calls.add("tx:" + mode + ":phys=" + slotIndex + ":port=" + portIndex + ":ch=" + channel);
                return "AA559000";
            }
            @Override
            public boolean closeLogicalChannel(RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                                               int subId, int channel) {
                calls.add("close:" + mode + ":phys=" + slotIndex + ":port=" + portIndex + ":ch=" + channel);
                return true;
            }
        };
        RootEsimHelper.SessionProcessor mepProc = new RootEsimHelper.SessionProcessor(mepOps);
        try {
            JSONObject openResp = mepProc.handle(new JSONObject()
                .put("op", "open_channel").put("slot_index", 0).put("sub_id", -1)
                .put("aid_hex", GSMA_AID).put("p2", 0));
            assertTrue(openResp.getBoolean("ok"));
            String tok = openResp.getString("session_token");
            JSONObject txResp = mepProc.handle(new JSONObject()
                .put("op", "transmit_apdu").put("session_token", tok)
                .put("cla", 0x80).put("ins", 0xE2).put("p1", 0x91).put("p2", 0).put("p3", 0).put("data_hex", ""));
            assertTrue(txResp.getBoolean("ok"));
            // Re-opening logical slot 0 must close prior handle tracked by logicalSlotIndex!
            JSONObject reopenResp = mepProc.handle(new JSONObject()
                .put("op", "open_channel").put("slot_index", 0).put("sub_id", -1)
                .put("aid_hex", GSMA_AID).put("p2", 0));
            assertTrue(reopenResp.getBoolean("ok"));
        } finally {
            mepProc.closeAllChannels();
        }
        assertTrue(calls.contains("open:BY_PORT:phys=1:port=1:sub=-1"));
        assertTrue(calls.contains("tx:BY_PORT:phys=1:port=1:ch=2"));
        assertEquals(2, calls.stream().filter(c -> c.equals("close:BY_PORT:phys=1:port=1:ch=2")).count());

        // 2. Empty Physical Slot 0 -> BY_PORT & BY_SLOT return STATUS_MISSING_RESOURCE, BY_SUB (subId=15) succeeds!
        RootEsimHelper.TelephonyOps bySubFallbackOps = new RootEsimHelper.TelephonyOps() {
            @Override public int myUid() { return RootEsimHelper.UID_RADIO; }
            @Override public String callingPackage() { return "com.android.phone"; }
            @Override public List<RootEsimHelper.SlotRecord> listSlots() { return Collections.emptyList(); }
            @Override public int resolveSubIdForSlot(int slotIndex) { return slotIndex == 0 ? 15 : -1; }
            @Override
            public RootEsimHelper.RawOpenResponse openLogicalChannel(
                    RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                    int subId, String aidHex, int p2) {
                if (mode != RootEsimHelper.ChannelMode.BY_SUB) {
                    return RootEsimHelper.RawOpenResponse.error(
                        RootEsimHelper.STATUS_MISSING_RESOURCE, false, "No UICC on slot 0 port 0");
                }
                if (subId == 15) {
                    return RootEsimHelper.RawOpenResponse.ok(3, "6F0201029000");
                }
                return RootEsimHelper.RawOpenResponse.error(RootEsimHelper.STATUS_UNKNOWN_ERROR, false, "bad sub");
            }
            @Override public String transmitApdu(RootEsimHelper.ChannelMode m, int s, int p, int sub, int ch,
                                                 int cla, int ins, int p1, int p2, int p3, String d) { return "9000"; }
            @Override public boolean closeLogicalChannel(RootEsimHelper.ChannelMode m, int s, int p, int sub, int ch) { return true; }
        };
        RootEsimHelper.SessionProcessor bySubProc = new RootEsimHelper.SessionProcessor(bySubFallbackOps);
        try {
            JSONObject resp = bySubProc.handle(new JSONObject()
                .put("op", "open_channel").put("slot_index", 0).put("sub_id", -1)
                .put("aid_hex", GSMA_AID).put("p2", 0));
            assertTrue("STATUS_MISSING_RESOURCE on BY_PORT must fall through to BY_SUB", resp.getBoolean("ok"));
            assertEquals(3, resp.getInt("channel"));
        } finally {
            bySubProc.closeAllChannels();
        }

        // 3. BY_PORT returns STATUS_MISSING_RESOURCE, BY_SUB explicit AID rejected (STATUS_UNKNOWN_ERROR)
        //    -> Step 4 empty-AID on BY_PORT returns STATUS_MISSING_RESOURCE, continues to BY_SUB manual SELECT -> OK!
        RootEsimHelper.TelephonyOps step4BySubOps = new RootEsimHelper.TelephonyOps() {
            @Override public int myUid() { return RootEsimHelper.UID_RADIO; }
            @Override public String callingPackage() { return "com.android.phone"; }
            @Override public List<RootEsimHelper.SlotRecord> listSlots() { return Collections.emptyList(); }
            @Override
            public RootEsimHelper.RawOpenResponse openLogicalChannel(
                    RootEsimHelper.ChannelMode mode, int slotIndex, int portIndex,
                    int subId, String aidHex, int p2) {
                if (mode != RootEsimHelper.ChannelMode.BY_SUB) {
                    return RootEsimHelper.RawOpenResponse.error(
                        RootEsimHelper.STATUS_MISSING_RESOURCE, false, "No UICC on slot 0 port 0");
                }
                if (aidHex != null && !aidHex.isEmpty()) {
                    return RootEsimHelper.RawOpenResponse.error(
                        RootEsimHelper.STATUS_UNKNOWN_ERROR, false, "RIL rejected explicit AID");
                }
                return RootEsimHelper.RawOpenResponse.ok(4, "");
            }
            @Override public String transmitApdu(RootEsimHelper.ChannelMode m, int s, int p, int sub, int ch,
                                                 int cla, int ins, int p1, int p2, int p3, String d) {
                return (m == RootEsimHelper.ChannelMode.BY_SUB && ins == 0xA4 && GSMA_AID.equals(d))
                    ? "6F01AA9000" : "6A82";
            }
            @Override public boolean closeLogicalChannel(RootEsimHelper.ChannelMode m, int s, int p, int sub, int ch) { return true; }
        };
        RootEsimHelper.SessionProcessor step4BySubProc = new RootEsimHelper.SessionProcessor(step4BySubOps);
        try {
            JSONObject resp = step4BySubProc.handle(new JSONObject()
                .put("op", "open_channel").put("slot_index", 0).put("sub_id", 15)
                .put("aid_hex", GSMA_AID).put("p2", 0));
            assertTrue("Step 4 must skip BY_PORT STATUS_MISSING_RESOURCE and succeed on BY_SUB", resp.getBoolean("ok"));
            assertEquals(4, resp.getInt("channel"));
            assertEquals("6F01AA9000", resp.getString("select_response_hex"));
        } finally {
            step4BySubProc.closeAllChannels();
        }
    }

    /** Controllable fake child Process for deterministic SuAppProcessRootBackend race tests. */
    private static final class FakeChildProcess extends Process {
        private final PipedOutputStream procStdoutWriter = new PipedOutputStream();
        private final PipedInputStream procStdoutReader;
        private final PipedOutputStream procStdinWriter = new PipedOutputStream();
        private final PipedInputStream procStdinReader;
        final AtomicBoolean destroyed = new AtomicBoolean(false);
        final CountDownLatch pingReceived = new CountDownLatch(1);
        private final boolean holdPingUntilDestroyed;
        private final Thread worker;

        FakeChildProcess(boolean holdPingUntilDestroyed) throws IOException {
            this.holdPingUntilDestroyed = holdPingUntilDestroyed;
            this.procStdoutReader = new PipedInputStream(procStdoutWriter);
            this.procStdinReader = new PipedInputStream(procStdinWriter);
            this.worker = new Thread(this::serve, "fake-root-helper");
            this.worker.setDaemon(true);
            this.worker.start();
        }

        private void serve() {
            try (BufferedReader br = new BufferedReader(
                     new java.io.InputStreamReader(procStdinReader, StandardCharsets.UTF_8));
                 PrintStream ps = new PrintStream(procStdoutWriter, true, StandardCharsets.UTF_8.name())) {
                String line;
                while (!destroyed.get() && (line = br.readLine()) != null) {
                    JSONObject req = new JSONObject(line);
                    String op = req.optString("op");
                    if ("ping".equals(op)) {
                        pingReceived.countDown();
                        if (holdPingUntilDestroyed) {
                            while (!destroyed.get()) {
                                try { Thread.sleep(10L); } catch (InterruptedException ie) { break; }
                            }
                            break;
                        }
                        ps.println(RootEsimHelper.formatResponseLine(new JSONObject().put("ok", true).put("uid", 1001)));
                    } else {
                        ps.println(RootEsimHelper.formatResponseLine(
                            new JSONObject().put("ok", true).put("op_echo", op)));
                    }
                    ps.flush();
                }
            } catch (Throwable ignored) {
            } finally {
                try { procStdoutWriter.close(); } catch (Throwable ignored) {}
            }
        }

        @Override public OutputStream getOutputStream() { return procStdinWriter; }
        @Override public InputStream getInputStream() { return procStdoutReader; }
        @Override public InputStream getErrorStream() { return new ByteArrayInputStream(new byte[0]); }
        @Override public int waitFor() { return 0; }
        @Override public boolean waitFor(long timeout, TimeUnit unit) { return destroyed.get(); }
        @Override public int exitValue() { return destroyed.get() ? 1 : 0; }
        @Override public boolean isAlive() { return !destroyed.get(); }

        @Override
        public void destroy() {
            if (destroyed.compareAndSet(false, true)) {
                try { procStdoutWriter.close(); } catch (Throwable ignored) {}
                try { procStdinReader.close(); } catch (Throwable ignored) {}
                worker.interrupt();
            }
        }

        @Override
        public Process destroyForcibly() {
            destroy();
            return this;
        }
    }

    @Test
    public void suBackendMidStartupDisableStopsCandidateSpawnAndOffOnRacePreservesLiveHelper() throws Exception {
        // Race B: setEnabled(false) while candidate 0 is blocked in ping MUST abort immediately
        //         and MUST NEVER spawn su candidates 1..4!
        AtomicInteger raceBSpawns = new AtomicInteger();
        AtomicReference<FakeChildProcess> candidate0Ref = new AtomicReference<>();
        InternalSlotEsimPort.SuAppProcessRootBackend raceBBackend =
            new InternalSlotEsimPort.SuAppProcessRootBackend(
                null, () -> "/product/bin/su", () -> "/data/app/base.apk",
                cmd -> {
                    raceBSpawns.incrementAndGet();
                    FakeChildProcess p = new FakeChildProcess(true);
                    candidate0Ref.compareAndSet(null, p);
                    return p;
                });
        raceBBackend.setEnabled(true);

        AtomicReference<JSONObject> raceBResult = new AtomicReference<>();
        CountDownLatch raceBDone = new CountDownLatch(1);
        Thread startupThread = new Thread(() -> {
            try {
                raceBResult.set(raceBBackend.executeEsimJson(new JSONObject().put("op", "list_slots")));
            } catch (Exception ignored) {
            } finally {
                raceBDone.countDown();
            }
        });
        startupThread.start();

        // Wait until candidate 0 has received ping and is blocked
        long waitDeadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(5);
        while (candidate0Ref.get() == null && System.nanoTime() < waitDeadline) {
            Thread.sleep(10L);
        }
        assertNotNull("Candidate 0 should have started", candidate0Ref.get());
        assertTrue("Candidate 0 should have received ping",
            candidate0Ref.get().pingReceived.await(5, TimeUnit.SECONDS));

        // Toggle OFF mid-startup: must return immediately and abort startup loop without trying candidates 1..4
        raceBBackend.setEnabled(false);
        assertTrue("executeEsimJson must abort promptly after setEnabled(false)",
            raceBDone.await(5, TimeUnit.SECONDS));
        assertNotNull(raceBResult.get());
        assertFalse(raceBResult.get().getBoolean("ok"));
        assertEquals("root_disabled", raceBResult.get().getString("error_code"));
        assertEquals("Mid-startup disable MUST NOT spawn su candidates 1..4", 1, raceBSpawns.get());

        // Race A: setEnabled(false) -> immediate setEnabled(true) MUST NOT let the queued async reaper
        //         destroy the newly spawned Process #2!
        AtomicInteger raceASpawns = new AtomicInteger();
        List<FakeChildProcess> spawnedA = new CopyOnWriteArrayList<>();
        InternalSlotEsimPort.SuAppProcessRootBackend raceABackend =
            new InternalSlotEsimPort.SuAppProcessRootBackend(
                null, () -> "/product/bin/su", () -> "/data/app/base.apk",
                cmd -> {
                    raceASpawns.incrementAndGet();
                    FakeChildProcess p = new FakeChildProcess(false);
                    spawnedA.add(p);
                    return p;
                });
        try {
            raceABackend.setEnabled(true);
            JSONObject r1 = raceABackend.executeEsimJson(new JSONObject().put("op", "list_slots"));
            assertTrue(r1.getBoolean("ok"));
            assertEquals(1, raceASpawns.get());

            // Toggle OFF then immediately ON, then start a new command spawning Process #2
            raceABackend.setEnabled(false);
            raceABackend.setEnabled(true);
            JSONObject r2 = raceABackend.executeEsimJson(new JSONObject().put("op", "open_channel"));
            assertTrue(r2.getBoolean("ok"));
            assertEquals(2, raceASpawns.get());

            // Give idleReaper ample time to run the queued disable task from setEnabled(false)
            Thread.sleep(150L);
            assertFalse("Queued disable cleanup MUST NOT kill newly spawned Process #2 while enabled==true",
                spawnedA.get(1).destroyed.get());

            // Subsequent transmit_apdu must reuse Process #2 without respawning!
            JSONObject r3 = raceABackend.executeEsimJson(new JSONObject().put("op", "transmit_apdu"));
            assertTrue(r3.getBoolean("ok"));
            assertEquals("Process #2 must remain alive and reused across subsequent commands", 2, raceASpawns.get());
        } finally {
            raceABackend.close();
        }
    }
}
