package com.lovitus.mddagent;

import android.service.quicksettings.Tile;

import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.storage.EncryptedJsonStore;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONException;
import org.json.JSONObject;
import org.junit.Test;

import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

public class M2ContinuityAndDiagnosticsTest {
    private static final String READER = "072f:90cc:CONT01";

    private static final class SpyJsonBackend implements EncryptedJsonStore.Backend {
        JSONObject stored = new JSONObject();
        final AtomicInteger writes = new AtomicInteger();

        @Override
        public synchronized JSONObject read() {
            try {
                return new JSONObject(stored.toString());
            } catch (JSONException e) {
                return new JSONObject();
            }
        }

        @Override
        public synchronized void write(JSONObject root) {
            writes.incrementAndGet();
            try {
                stored = root == null ? new JSONObject() : new JSONObject(root.toString());
            } catch (JSONException e) {
                stored = new JSONObject();
            }
        }
    }

    private static final class FakeVowifiBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicReference<String> lastRegisterCfg = new AtomicReference<>("");
        MddCoreBridge.EventCallbacks eventCb;

        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            this.eventCb = events;
            return 202L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
        @Override
        public String simReadIdentity(long handle) {
            return Json.obj(
                "ok", true,
                "iccid", "8944110000000001122",
                "imsi", "234150000000099",
                "mcc", "234",
                "mnc", "15",
                "msisdn", "+447700900456",
                "ef_spn", "Vodafone UK",
                "ef_gid1", "2A",
                "ef_gid2", "5301",
                "carrier_profile", "UK Vodafone (234-15)",
                "epdg_fqdn", "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org"
            ).toString();
        }
        @Override public String esimListProfiles(long handle) { return "{\"ok\":true}"; }
        @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }
        @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
        @Override public String esimListNotifications(long handle) { return "{\"ok\":true}"; }
        @Override public String esimReplayNotification(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String esimRemoveNotification(long handle, long sequenceNumber) { return "{\"ok\":true}"; }
        @Override public String esimDownloadProfile(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override
        public String vowifiRegister(long handle, String configJson) {
            lastRegisterCfg.set(configJson);
            return Json.obj(
                "ok", true,
                "status", Json.obj(
                    "state", "registered",
                    "code", "ims_200",
                    "tunnel_ready", true,
                    "ims_registered", true,
                    "voice_available", true,
                    "messaging_available", true,
                    "local_ip", "10.99.0.1",
                    "epdg_address", "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org"
                )
            ).toString();
        }
        @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiStatus(long handle) { return "{\"ok\":true}"; }
        @Override
        public String vowifiDial(long handle, String callId, String callee) {
            return Json.obj("ok", true, "call_id", callId).toString();
        }
        @Override public String vowifiAnswer(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
    }

    private static UsbReaderArbiter attachedLocalArbiter() {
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
        arbiter.onAttached(READER, "Continuity Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        return arbiter;
    }

    @Test
    public void localHistoryPersistsAcrossControllerRestartsAndModeSwitches() throws Exception {
        SpyJsonBackend backend = new SpyJsonBackend();
        UsbReaderArbiter arbiter = attachedLocalArbiter();
        FakeVowifiBridge bridge = new FakeVowifiBridge();

        LocalVowifiController first = new LocalVowifiController(
            null, arbiter, bridge, false, new LocalHistoryStore(backend));
        first.readSimIdentity(READER);
        first.register(READER, null);
        first.dial("+447700900111");
        first.hangup();
        first.sendSms("+447700900222", "Offline hello");
        bridge.eventCb.onEvent(Json.obj(
            "kind", "sms_received",
            "message_id", "in-msg-1",
            "sender", "+447700900333",
            "body", "Code 482910"
        ).toString());

        // Switching to REMOTE_SHARED triggers unregister; persisted history must survive intact.
        first.unregister();
        int writesAfterActivity = backend.writes.get();
        assertTrue(writesAfterActivity > 0);
        first.unregister();
        assertEquals("Repeated idle unregister must not perform extra disk writes",
            writesAfterActivity, backend.writes.get());

        // Recreate controller after simulated process restart with same backend
        LocalVowifiController restored = new LocalVowifiController(
            null, arbiter, bridge, false, new LocalHistoryStore(backend));
        LocalVowifiController.State st = restored.state();
        assertEquals(1, st.callHistory.size());
        assertEquals("+447700900111", st.callHistory.get(0).peer);
        assertEquals("ended", st.callHistory.get(0).status);
        assertEquals(2, st.smsMessages.size());
        assertEquals("in-msg-1", st.smsMessages.get(0).messageId);
        assertEquals("received", st.smsMessages.get(0).kind);
        assertEquals("+447700900222", st.smsMessages.get(1).peer);
    }

    @Test
    public void overridesAndSimEfFieldsPassToRegister() throws Exception {
        UsbReaderArbiter arbiter = attachedLocalArbiter();
        FakeVowifiBridge bridge = new FakeVowifiBridge();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory());

        LocalVowifiController.SimIdentity sim = ctrl.readSimIdentity(READER);
        assertEquals("Vodafone UK", sim.efSpn);
        assertEquals("2A", sim.efGid1);
        assertEquals("5301", sim.efGid2);

        LocalVowifiController.Overrides ov = new LocalVowifiController.Overrides(
            "epdg.custom.net", "10.0.0.10", "ims", "", "AMR-WB", true,
            "fqdn", "dual", "tcp", "MDD-Agent/2.2", true, "uk_234");
        ctrl.register(READER, ov);

        JSONObject sent = new JSONObject(bridge.lastRegisterCfg.get());
        assertEquals("8944110000000001122", sent.getString("iccid"));
        assertEquals("23415", sent.getString("hplmn"));
        assertEquals("Vodafone UK", sent.getString("ef_spn"));
        assertEquals("2A", sent.getString("ef_gid1"));
        assertEquals("5301", sent.getString("ef_gid2"));
        assertEquals("AMR-WB", sent.getString("codec"));
        assertEquals("fqdn", sent.getString("idr_mode"));
        assertEquals("dual", sent.getString("pdn_family"));
        assertEquals("tcp", sent.getString("sip_network"));
        assertEquals("MDD-Agent/2.2", sent.getString("user_agent"));
        assertTrue(sent.getBoolean("user_equals_phone"));
    }

    @Test
    public void diagnosticsSanitizesSensitiveIdentifiers() throws Exception {
        UsbReaderArbiter arbiter = attachedLocalArbiter();
        FakeVowifiBridge bridge = new FakeVowifiBridge();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, bridge, false, LocalHistoryStore.inMemory());
        ctrl.readSimIdentity(READER);
        ctrl.register(READER, null);
        ctrl.sendSms("+447700900987", "Secret OTP 991122");

        LocalEsimNotificationStore esimStore = LocalEsimNotificationStore.inMemory();
        esimStore.upsertNotification(new LocalEsimNotificationStore.RetainedNotification(
            "89049032001001234500012345678901", 9L, "delete",
            "8944110000000001122", "smdp.carrier.test", "AQID", "", 1000L, 0, ""));

        AgentDiagnostics diag = new AgentDiagnostics();
        AgentDiagnostics.populateControllerFacts(diag, arbiter, ctrl, esimStore);
        String json = diag.share();
        JSONObject obj = new JSONObject(json);
        assertEquals("1 / 0 / 0", obj.getString("arbiter_readers"));
        assertEquals("registered", obj.getString("local_vowifi_state"));
        assertEquals(1, obj.getInt("retained_esim_notifications"));
        assertEquals("0 / 1", obj.getString("local_history_counts"));

        assertFalse("ICCID must never leak in diagnostics", json.contains("8944110000000001122"));
        assertFalse("IMSI must never leak in diagnostics", json.contains("234150000000099"));
        assertFalse("EID must never leak in diagnostics", json.contains("89049032001001234500012345678901"));
        assertFalse("Phone number must never leak in diagnostics", json.contains("+447700900987"));
    }

    @Test
    public void tileSpecEnforcesActiveCallAndEuiccWriteGuards() {
        AgentTileService.TileSpec off = AgentTileService.computeTileSpec(false, false, false);
        assertEquals(Tile.STATE_INACTIVE, off.tileState);
        assertFalse(off.toggleBlocked);

        AgentTileService.TileSpec on = AgentTileService.computeTileSpec(true, false, false);
        assertEquals(Tile.STATE_ACTIVE, on.tileState);
        assertFalse(on.toggleBlocked);

        AgentTileService.TileSpec callBusy = AgentTileService.computeTileSpec(true, true, false);
        assertEquals(Tile.STATE_UNAVAILABLE, callBusy.tileState);
        assertTrue(callBusy.toggleBlocked);

        AgentTileService.TileSpec esimBusy = AgentTileService.computeTileSpec(true, false, true);
        assertEquals(Tile.STATE_UNAVAILABLE, esimBusy.tileState);
        assertTrue(esimBusy.toggleBlocked);
    }

    @Test
    public void incomingCallActionSpecSeparatesOpenFromAnswerAndUsesBroadcastDecline() throws Exception {
        AgentService.IncomingCallActionSpec local = AgentService.IncomingCallActionSpec.forLocal(
            "com.lovitus.mddagent", "local_call:cid-1", "cid-1");
        assertFalse("Open/fullScreen intent must NOT auto-answer", local.openAutoAnswer);
        assertTrue("Answer action must pass auto-answer flag", local.answerAutoAnswer);
        assertNotEquals(local.openAction, local.answerAction);
        assertNotEquals(local.openRequestCode, local.answerRequestCode);
        assertTrue(local.setsFullScreenIntent);
        assertEquals(AgentService.ACTION_DECLINE_INCOMING, local.declineAction);
        assertEquals(NotificationActionReceiver.class, local.declineReceiver);
        assertEquals("cid-1", local.localCallId);

        AgentService.IncomingCallActionSpec remote = AgentService.IncomingCallActionSpec.forRemote(
            "com.lovitus.mddagent",
            "call:r-9",
            new JSONObject().put("id", "line-1"),
            "vowifi",
            new JSONObject().put("call_id", "r-9"));
        assertFalse(remote.openAutoAnswer);
        assertTrue(remote.answerAutoAnswer);
        assertNotEquals(remote.openAction, remote.answerAction);
        assertEquals(NotificationActionReceiver.class, remote.declineReceiver);
        assertEquals("vowifi", remote.remoteMode);

        // Background broadcast decline when service is stopped/null must not throw
        NotificationActionReceiver.dispatchDecline(
            null, "local_call:cid-1", "cid-1", "", "", "", null);
    }
}
