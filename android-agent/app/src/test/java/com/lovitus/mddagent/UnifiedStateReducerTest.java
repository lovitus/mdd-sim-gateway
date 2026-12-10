package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import static org.junit.Assert.*;

public class UnifiedStateReducerTest {

    @Test
    public void loggedOutLocalModeProjectsSimIdentityAndVowifiStateWithoutGatewayLogin() throws Exception {
        UsbPreferences prefs = UsbPreferences.inMemory();
        String readerKey = "072f:90cc:LOCAL01";
        prefs.saveReaderPref(new UsbPreferences.ReaderPref(
            readerKey, "Pocket CCID", true, UsbPreferences.PreferredMode.AUTO, true));

        // Logged out => AUTO + autoShareWhenOnline must still project LOCAL_OWNED
        assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED, prefs.resolveTargetMode(readerKey, false));

        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (k, reset) -> new UsbReaderArbiter.CardTransport() {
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
        arbiter.onAttached(readerKey, "Pocket CCID", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        UsbReaderArbiter.CoreBridgeClient fakeBridge = new UsbReaderArbiter.CoreBridgeClient() {
            MddCoreBridge.EventCallbacks events;
            @Override public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                            MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
                this.events = events;
                return 77L;
            }
            @Override public void destroyRuntime(long handle) {}
            @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }
            @Override public String simReadIdentity(long handle) {
                return Json.obj("ok", true, "iccid", "8944110000000002420", "imsi", "234150000000001",
                    "mcc", "234", "mnc", "15", "msisdn", "+447700900123",
                    "epdg_fqdn", "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org").toString();
            }
            @Override public String esimListProfiles(long handle) { return "{\"ok\":true}"; }
            @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }
            @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
            @Override public String esimListNotifications(long handle) { return "{\"ok\":true}"; }
            @Override public String esimReplayNotification(long handle, String requestJson) { return "{\"ok\":true}"; }
            @Override public String esimRemoveNotification(long handle, long sequenceNumber) { return "{\"ok\":true}"; }
            @Override public String esimDownloadProfile(long handle, String requestJson) { return "{\"ok\":true}"; }
            @Override public String vowifiRegister(long handle, String configJson) {
                return Json.obj("ok", true, "status", Json.obj(
                    "state", "registered", "code", "ims_200",
                    "tunnel_ready", true, "ims_registered", true,
                    "voice_available", true, "messaging_available", true,
                    "local_ip", "10.88.0.2", "epdg_address", "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org"
                )).toString();
            }
            @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
            @Override public String vowifiStatus(long handle) { return "{\"ok\":true}"; }
            @Override public String vowifiDial(long handle, String callId, String callee) { return "{\"ok\":true}"; }
            @Override public String vowifiAnswer(long handle, String callId) { return "{\"ok\":true}"; }
            @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
            @Override public String vowifiHangup(long handle, String callId) { return "{\"ok\":true}"; }
            @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
            @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) {
                return Json.obj("ok", true, "message_id", messageId).toString();
            }
            @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return length; }
        };

        LocalVowifiController lv = new LocalVowifiController(null, arbiter, fakeBridge, false);
        LocalVowifiController.SimIdentity sim = lv.readSimIdentity(readerKey);
        assertEquals("8944110000000002420", sim.iccid);
        assertEquals("+447700900123", sim.msisdn);

        LocalVowifiController.State st = lv.register(readerKey, null);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, st.registrationState);
        assertTrue(st.imsRegistered);
        assertTrue(st.voiceAvailable);
        assertTrue(st.messagingAvailable);
        assertEquals("10.88.0.2", st.localIp);

        LocalVowifiController.LocalSmsRecord sms = lv.sendSms("+447700900456", "Offline VoWiFi SMS");
        assertEquals("submitted", sms.state);
        assertEquals("8944110000000002420", sms.cardId);
        assertEquals(1, lv.state().smsMessages.size());

        lv.unregister();
        assertEquals(LocalVowifiController.RegistrationState.STOPPED, lv.state().registrationState);
        assertFalse(lv.state().imsRegistered);
    }

    @Test
    public void loggedInUnifiedResourceProjectionPreservesRouteAndJournalContracts() throws Exception {
        JSONObject line = Json.obj(
            "id", "line-uk-1",
            "card_id", "8944110000000002420",
            "name", "UK One",
            "number", "+447700900123",
            "enabled", true,
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", true),
                "cellular_call", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "registering"))),
                "vowifi_sms", Json.obj("ready", true),
                "cellular_sms", Json.obj("ready", true)
            )
        );

        assertEquals(R.string.route_ready, UiLabels.routeState(line, "vowifi", false, true));
        assertEquals(R.string.route_connecting, UiLabels.routeState(line, "cellular", false, true));
        assertEquals(R.string.route_ready, UiLabels.routeState(line, "cellular", true, true));
        assertEquals(R.string.route_offline, UiLabels.routeState(line, "vowifi", false, false));

        // Verify GatewayApi scope derivation and ConfigStore.requireResettable invariants
        String scope = GatewayApi.scope("https://gw.test", "aa".repeat(32), "admin");
        assertEquals(64, scope.length());

        JSONObject unresolvedConfig = Json.obj(
            "message_operations", new JSONArray().put(Json.obj("operation_id", "op-1", "state", "unknown"))
        );
        assertThrows(IllegalStateException.class, () -> ConfigStore.requireResettable(unresolvedConfig));
    }
}
