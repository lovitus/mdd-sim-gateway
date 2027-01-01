package com.lovitus.mddagent;

import com.lovitus.mddagent.local.DeviceVoiceCallArbiter;
import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalInboundSmsOutboxStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.PhoneLinkCompanionController;
import com.lovitus.mddagent.local.PhoneLinkSmsDeduplicator;
import com.lovitus.mddagent.local.PolyphaseResampler16k8k;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback;
import com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import android.os.Binder;
import android.os.IBinder;

import java.lang.reflect.Field;
import java.security.MessageDigest;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.BlockingQueue;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okhttp3.mockwebserver.MockResponse;
import okhttp3.mockwebserver.MockWebServer;
import okhttp3.tls.HandshakeCertificates;
import okhttp3.tls.HeldCertificate;

import static org.junit.Assert.*;

/**
 * Phase 5 {@code :app}-side guardrail &amp; integration tests:
 * 1. Bit-for-bit 64-tap Kaiser 16↔8 kHz FIR resampler parity against {@code go-runtime/telephony/audio.go}
 *    golden SHA-256 vectors + 5-frame drop-oldest {@code BoundedPcmQueue}.
 * 2. {@link ReaderHub} pre-enumeration OMAPI slot exclusion + session drain + generation invalidation
 *    while preserving external USB CCID independence.
 * 3. {@link PhoneLinkSmsDeduplicator} dual-channel ({@code SMS_RECEIVED} PDU + {@code content://sms})
 *    {@code _id}-reuse-safe deduplication, unattributable quarantine, and BCD-F/hex ICCID validation.
 * 4. {@link DeviceVoiceCallArbiter} Android Audio HAL mutual exclusion + headless VoWiFi/USB concurrency.
 * 5. {@link AgentService} multi-{@code HostedLine} coexistence ({@code android_local_vowifi} +
 *    {@code phonelink_internal_sim}), cross-transport duplicate-ICCID rejection, PhoneLink SMS
 *    {@code telephony_request} routing, and {@code linkToDeath} immediate withdrawal of ONLY
 *    {@code phonelink_internal_sim} lines while keeping USB VoWiFi 100% healthy.
 */
public class Phase5PhoneLinkTest {

    private static final String USB_ICCID = "8944110000000005801";
    private static final String PL_ICCID = "8944110000000005901";
    private static final String AGENT_ID = "android-p5-host";
    private static final String AGENT_TOKEN = "tok-p5-host-1234567890123456789012345678";
    private static final String READER = "072f:90cc:HOSTED5A";

    private static void setField(AgentService svc, String name, Object value) throws Exception {
        Field f = AgentService.class.getDeclaredField(name);
        f.setAccessible(true);
        f.set(svc, value);
    }

    private static String sha256Hex(byte[] data) throws Exception {
        byte[] d = MessageDigest.getInstance("SHA-256").digest(data);
        StringBuilder sb = new StringBuilder(d.length * 2);
        for (byte b : d) sb.append(String.format("%02x", b & 0xff));
        return sb.toString();
    }

    private static JSONObject pollKind(BlockingQueue<JSONObject> q, String kind, long sec) throws Exception {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(sec);
        while (System.nanoTime() < deadline) {
            long rem = Math.max(10L, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime()));
            JSONObject item = q.poll(rem, TimeUnit.MILLISECONDS);
            if (item == null) return null;
            if (kind.equals(item.optString("kind"))) return item;
        }
        return null;
    }

    @Test
    public void polyphaseResamplerMatchesGo64TapKaiserGoldenVectorsBitForBit() throws Exception {
        // Exact same 960-sample (3 x 640B) 1000 Hz + 5500 Hz signal run through go-runtime/telephony/audio.go!
        byte[] in16 = new byte[960 * 2];
        for (int i = 0; i < 960; i++) {
            double v = 12000.0 * Math.sin(2.0 * Math.PI * 1000.0 * i / 16000.0)
                + 5000.0 * Math.sin(2.0 * Math.PI * 5500.0 * i / 16000.0);
            short s = PolyphaseResampler16k8k.clampS16(v);
            in16[i * 2] = (byte) (s & 0xff);
            in16[i * 2 + 1] = (byte) ((s >>> 8) & 0xff);
        }

        PolyphaseResampler16k8k r = new PolyphaseResampler16k8k();
        byte[] downAll = new byte[960];
        byte[] upAll = new byte[1920];
        for (int f = 0; f < 3; f++) {
            byte[] chunk16 = new byte[640];
            System.arraycopy(in16, f * 640, chunk16, 0, 640);
            byte[] d = r.downsample16kTo8k(chunk16);
            assertEquals(320, d.length);
            byte[] u = r.upsample8kTo16k(d);
            assertEquals(640, u.length);
            System.arraycopy(d, 0, downAll, f * 320, 320);
            System.arraycopy(u, 0, upAll, f * 640, 640);
        }

        // Bit-for-bit golden SHA-256 vectors from go-runtime/telephony/audio.go (N=64, fc=3500, beta=6.0)!
        assertEquals("264be2a1c5cb373a7406d3b7e47d5a5fcb5734e3b799bd7f461db69da4901da8", sha256Hex(downAll));
        assertEquals("71d3c8bb31972bda170b7bd5f7c81c865b73b2a86bf48c8f94276b793f873d0b", sha256Hex(upAll));

        // Reset restores deterministic initial history
        r.reset();
        byte[] firstFrame = new byte[640];
        System.arraycopy(in16, 0, firstFrame, 0, 640);
        byte[] again = r.downsample16kTo8k(firstFrame);
        for (int i = 0; i < 320; i++) assertEquals(downAll[i], again[i]);

        // Bounded 5-frame (100 ms) drop-oldest IPC queue
        PolyphaseResampler16k8k.BoundedPcmQueue q = new PolyphaseResampler16k8k.BoundedPcmQueue(5);
        for (int i = 0; i < 8; i++) q.offerDropOldest(new byte[]{(byte) i});
        assertEquals(5, q.size());
        assertEquals(3L, q.droppedCount());
        assertEquals((byte) 3, q.poll()[0]);
    }

    @Test
    public void readerHubPreEnumerationOmapiExclusionDrainsSessionsAndInvalidatesGenerations() {
        ReaderHub hub = new ReaderHub(new ReaderHub.UsbPort() {
            @Override public List<ReaderHub.UsbDeviceDescriptor> listPermittedCcidDevices() { return Collections.emptyList(); }
            @Override public SimProtocol.Card openCard(ReaderHub.UsbDeviceDescriptor dev) { return null; }
            @Override public SimProtocol.Card resetCard(ReaderHub.UsbDeviceDescriptor dev) { return null; }
            @Override public long insertionGeneration(SimProtocol.Card card) { return 0L; }
        });
        AtomicBoolean sim1Closed = new AtomicBoolean();
        AtomicBoolean sim2Closed = new AtomicBoolean();
        SimProtocol.Card sim1Card = new SimProtocol.Card() {
            @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
            @Override public void select(String application) {}
            @Override public void close() { sim1Closed.set(true); }
        };
        SimProtocol.Card sim2Card = new SimProtocol.Card() {
            @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
            @Override public void select(String application) {}
            @Override public void close() { sim2Closed.set(true); }
        };

        hub.registerOmapiEntryForTest("OMAPI-SIM1", PL_ICCID, sim1Card);
        hub.registerOmapiEntryForTest("OMAPI-SIM2", USB_ICCID, sim2Card);
        JSONObject beforeTopo = hub.topology();
        long revBefore = hub.topologyRevision();
        assertEquals(2, beforeTopo.optJSONArray("readers").length());

        // Exclude OMAPI-SIM1 -> drains session, closes card, bumps topologyRevision, drops from topology!
        hub.setOmapiSlotExclusionPolicy(name -> "OMAPI-SIM1".equals(name));
        assertTrue(hub.drainExcludedOmapiSlots());
        assertTrue("Excluded OMAPI card session must be closed", sim1Closed.get());
        assertFalse("Non-excluded OMAPI-SIM2 must stay open", sim2Closed.get());
        assertTrue("topologyRevision must advance on drain", hub.topologyRevision() > revBefore);

        JSONObject afterTopo = hub.topology();
        assertEquals(1, afterTopo.optJSONArray("readers").length());
        assertEquals("OMAPI-SIM2", afterTopo.optJSONArray("readers").optJSONObject(0).optString("reader_name"));

        // retainCurrentIdentities immediately drops the invalidated OMAPI-SIM1 generation!
        JSONObject retained = hub.retainCurrentIdentities(beforeTopo);
        assertEquals(1, retained.optJSONArray("readers").length());
        assertEquals("OMAPI-SIM2", retained.optJSONArray("readers").optJSONObject(0).optString("reader_name"));
    }

    @Test
    public void smsDeduplicatorHandlesIdReuseQuarantinesUnattributableAndValidatesBcdIccid() throws Exception {
        // BCD-F / hex validation
        assertEquals(PL_ICCID, PhoneLinkSmsDeduplicator.normalizeBcdIccid(PL_ICCID + "F", true));
        assertEquals("", PhoneLinkSmsDeduplicator.normalizeBcdIccid(PL_ICCID + "F", false));
        assertEquals("", PhoneLinkSmsDeduplicator.normalizeBcdIccid("8944A10000000005901", true));

        LocalInboundSmsOutboxStore outbox = LocalInboundSmsOutboxStore.inMemory();
        long baseTs = 1_700_000_010_000L;

        // 1. Same SMS arrives via SMS_RECEIVED PDU (_id=0) AND content://sms poll (_id=42) -> ONE outbox entry!
        JSONObject pduEv = Json.obj("sub_id", 3, "sub_generation", 7L, "card_id", PL_ICCID,
            "peer", "+1 (000) 555-0144", "body", "Code 482910", "timestamp_ms", baseTs,
            "source_channel", "pdu", "runtime_id", "android-pl-3", "runtime_generation", "pl-g7");
        JSONObject dbEv = Json.obj("sub_id", 3, "sub_generation", 7L, "card_id", PL_ICCID,
            "peer", "+10005550144", "body", "Code 482910", "timestamp_ms", baseTs + 2_000L,
            "source_channel", "content_sms", "runtime_id", "android-pl-3", "runtime_generation", "pl-g7");

        PhoneLinkSmsDeduplicator.DedupeResult r1 = PhoneLinkSmsDeduplicator.ingestInboundEvent(pduEv, outbox);
        PhoneLinkSmsDeduplicator.DedupeResult r2 = PhoneLinkSmsDeduplicator.ingestInboundEvent(dbEv, outbox);
        assertFalse(r1.quarantined);
        assertTrue(r1.newlyEnqueued);
        assertFalse(r2.quarantined);
        assertFalse("Dual-channel echo must dedupe to existing origin_event_id", r2.newlyEnqueued);
        assertEquals(r1.originEventId, r2.originEventId);
        assertEquals(1, outbox.pendingCount());

        // 2. Android deletes row _id=42 and later inserts a DIFFERENT SMS reusing _id=42 -> DISTINCT origin_event_id!
        JSONObject reusedIdDifferentSms = Json.obj("sub_id", 3, "sub_generation", 7L, "card_id", PL_ICCID,
            "peer", "+10005550144", "body", "Code 991204", "timestamp_ms", baseTs + 60_000L,
            "source_channel", "content_sms", "runtime_id", "android-pl-3", "runtime_generation", "pl-g7");
        PhoneLinkSmsDeduplicator.DedupeResult r3 = PhoneLinkSmsDeduplicator.ingestInboundEvent(reusedIdDifferentSms, outbox);
        assertTrue(r3.newlyEnqueued);
        assertNotEquals(r1.originEventId, r3.originEventId);
        assertEquals(2, outbox.pendingCount());

        // 3. Unattributable SMS & hex ICCID are quarantined cleanly!
        PhoneLinkSmsDeduplicator.DedupeResult q1 = PhoneLinkSmsDeduplicator.ingestInboundEvent(
            Json.obj("unattributable", true, "blocking_reason", "sms_subscription_unattributable", "body", "x"), outbox);
        assertTrue(q1.quarantined);
        assertEquals("sms_subscription_unattributable", q1.quarantineReason);

        PhoneLinkSmsDeduplicator.DedupeResult q2 = PhoneLinkSmsDeduplicator.ingestInboundEvent(
            Json.obj("sub_id", 3, "sub_generation", 7L, "card_id", "8944A10000000005901", "body", "x"), outbox);
        assertTrue(q2.quarantined);
        assertEquals(PhoneLinkSmsDeduplicator.ERR_NON_DECIMAL_ICCID, q2.quarantineReason);
        assertEquals(2, outbox.pendingCount());
    }

    @Test
    public void deviceVoiceCallArbiterCoordinatesAudioHalWhileHeadlessAndUsbStayConcurrent() {
        DeviceVoiceCallArbiter arbiter = new DeviceVoiceCallArbiter();
        assertTrue(DeviceVoiceCallArbiter.requiresAndroidAudioHal("local_vowifi_user"));
        assertTrue(DeviceVoiceCallArbiter.requiresAndroidAudioHal("remote_call_caller"));
        assertTrue(DeviceVoiceCallArbiter.requiresAndroidAudioHal("phonelink_cellular_voice"));
        assertFalse("Headless hosted VoWiFi touches zero Android audio HAL",
            DeviceVoiceCallArbiter.requiresAndroidAudioHal("hosted_vowifi_headless"));
        assertFalse("REMOTE_SHARED USB reader touches zero Android audio HAL",
            DeviceVoiceCallArbiter.requiresAndroidAudioHal("remote_shared_usb_reader"));

        assertTrue(arbiter.tryAcquire("tok-pl-1", DeviceVoiceCallArbiter.AudioHalOwner.PHONELINK_CELLULAR_AUDIO));
        assertFalse("Remote call audio must be blocked while PhoneLink owns Audio HAL",
            arbiter.tryAcquire("tok-rc-1", DeviceVoiceCallArbiter.AudioHalOwner.REMOTE_CALL_AUDIO));
        assertFalse("Non-owner cannot release PhoneLink Audio HAL token", arbiter.release("tok-rc-1"));
        assertTrue(arbiter.release("tok-pl-1"));
        assertTrue(arbiter.tryAcquire("tok-lv-1", DeviceVoiceCallArbiter.AudioHalOwner.LOCAL_VOWIFI_AUDIO));
    }

    private static final class FakeCompanionBinder implements IMddPhoneLinkCompanion, IBinder {
        final AtomicReference<String> statusJson;
        final AtomicReference<IBinder.DeathRecipient> deathRecipient = new AtomicReference<>();
        final AtomicBoolean alive = new AtomicBoolean(true);
        final AtomicInteger sendSmsCalls = new AtomicInteger();
        final List<JSONObject> sentSmsRequests = new CopyOnWriteArrayList<>();
        final AtomicInteger prepareVoiceCalls = new AtomicInteger();
        final AtomicReference<String> prepareVoiceOverrideJson = new AtomicReference<>("");
        final AtomicReference<String> hangupVoiceOverrideJson = new AtomicReference<>("");

        FakeCompanionBinder(String initialStatus) {
            this.statusJson = new AtomicReference<>(initialStatus);
        }

        @Override public IBinder asBinder() { return this; }
        @Override public String getInterfaceDescriptor() { return IMddPhoneLinkCompanion.DESCRIPTOR; }
        @Override public boolean pingBinder() { return alive.get(); }
        @Override public boolean isBinderAlive() { return alive.get(); }
        @Override public android.os.IInterface queryLocalInterface(String descriptor) { return this; }
        @Override public void dump(java.io.FileDescriptor fd, String[] args) {}
        @Override public void dumpAsync(java.io.FileDescriptor fd, String[] args) {}
        @Override public boolean transact(int code, android.os.Parcel data, android.os.Parcel reply, int flags) { return false; }
        @Override public void linkToDeath(DeathRecipient recipient, int flags) { deathRecipient.set(recipient); }
        @Override public boolean unlinkToDeath(DeathRecipient recipient, int flags) { return deathRecipient.compareAndSet(recipient, null); }

        void simulateBinderDeath() {
            alive.set(false);
            DeathRecipient dr = deathRecipient.get();
            if (dr != null) dr.binderDied();
        }

        @Override public String getStatusJson() { return statusJson.get(); }
        @Override public void registerCallback(IMddPhoneLinkCallback callback) {}
        @Override public void unregisterCallback(IMddPhoneLinkCallback callback) {}
        @Override public String sendSmsJson(String requestJson) {
            sendSmsCalls.incrementAndGet();
            try { sentSmsRequests.add(new JSONObject(requestJson)); } catch (Exception ignored) {}
            return "{\"accepted\":true,\"parts_total\":1,\"parts_submitted\":1,\"possibly_dispatched\":true,\"delivery_state\":\"submitted\"}";
        }
        @Override public String reconcileInboundSmsJson(long since, int limit) { return "{\"ok\":true,\"messages\":[]}"; }
        @Override public String configureVoiceJson(String cfg) { return "{\"ok\":true}"; }
        @Override public String prepareVoiceCallJson(String req) {
            prepareVoiceCalls.incrementAndGet();
            String ov = prepareVoiceOverrideJson.get();
            return (ov != null && !ov.isEmpty()) ? ov : "{\"accepted\":true}";
        }
        @Override public String dialVoiceCallJson(String req) { return "{\"accepted\":true}"; }
        @Override public String answerVoiceCallJson(String req) { return "{\"accepted\":true}"; }
        @Override public String rejectVoiceCallJson(String req) { return "{\"accepted\":true,\"call_phase\":\"rejected\"}"; }
        @Override public String renewVoiceLeaseJson(String callId, long seq, int ttl) { return "{\"accepted\":true,\"renewal_seq\":" + seq + "}"; }
        @Override public String hangupVoiceCallJson(String callId, String reason) {
            String ov = hangupVoiceOverrideJson.get();
            return (ov != null && !ov.isEmpty()) ? ov : "{\"accepted\":true,\"call_phase\":\"ended\"}";
        }
        @Override public String probeVoiceIdleJson(String callId) { return "{\"status\":\"idle\"}"; }
        @Override public void pushUplinkPcm16k(String callId, byte[] pcm640) {}

        final List<JSONObject> esimRequests = new CopyOnWriteArrayList<>();
        @Override public String executeEsimJson(String requestJson) {
            try {
                JSONObject req = new JSONObject(requestJson);
                esimRequests.add(req);
                String op = req.optString("esim_op");
                if ("list_slots".equals(op)) {
                    return Json.obj("ok", true, "slots", new JSONArray()
                        .put(Json.obj("slot_index", 0, "sub_id", 20, "card_present", true,
                            "is_euicc_hint", true, "eid_hint", "89049032001001234500012345678901",
                            "display_name", "SIM 1"))
                        .put(Json.obj("slot_index", 1, "sub_id", -1, "card_present", true,
                            "is_euicc_hint", true, "eid_hint", "",
                            "display_name", "Blank eSIM"))).toString();
                }
                if ("set_slot_barrier".equals(op)) {
                    return "{\"ok\":true}";
                }
                return "{\"ok\":true}";
            } catch (Exception ex) {
                return "{\"ok\":false,\"error\":\"parse_failed\"}";
            }
        }
    }

    @Test
    public void agentServiceCoexistsPhoneLinkAndUsbVoWiFiWithdrawsOnlyPhoneLinkOnBinderDeath() throws Exception {
        // Verify UiLabels recognizes phonelink_internal_sim as hosted cellular (NOT cellular-not-applicable!)
        JSONObject plUiLine = Json.obj("id", "hosted-" + PL_ICCID, "card_id", PL_ICCID, "enabled", true,
            "execution_mode", "agent_hosted", "management", "host_only",
            "provider_kind", UiLabels.PROVIDER_KIND_PHONELINK, "presence_state", "ready", "sms_ready", true);
        assertTrue(UiLabels.isAgentHostedLine(plUiLine));
        assertFalse(UiLabels.isCellularNotApplicable(plUiLine));
        assertEquals(R.string.route_ready, UiLabels.routeState(plUiLine, "cellular", true, true));

        // Build registered USB VoWiFi controller (android_local_vowifi)
        UsbReaderArbiter.CoreBridgeClient usbBridge = new UsbReaderArbiter.CoreBridgeClient() {
            @Override public long initRuntime(MddCoreBridge.ApduCallbacks a, MddCoreBridge.AudioCallbacks au, MddCoreBridge.EventCallbacks ev, MddCoreBridge.DnsCallbacks d, String dns) { return 8100L; }
            @Override public void destroyRuntime(long h) {}
            @Override public int updateDnsServers(long h, String j) { return 0; }
            @Override public String simReadIdentity(long h) { return Json.obj("iccid", USB_ICCID, "imsi", "234150000000801", "mcc", "234", "mnc", "15", "msisdn", "+10005550801").toString(); }
            @Override public String esimListProfiles(long h) { return "{\"profiles\":[]}"; }
            @Override public String esimSetProfileState(long h, String i, boolean e) { return "{\"ok\":true}"; }
            @Override public String esimSetNickname(long h, String r) { return "{\"ok\":true}"; }
            @Override public String esimDeleteProfile(long h, String i) { return "{\"ok\":true}"; }
            @Override public String esimListNotifications(long h) { return "{\"notifications\":[]}"; }
            @Override public String esimReplayNotification(long h, String r) { return "{\"ok\":true}"; }
            @Override public String esimRemoveNotification(long h, long s) { return "{\"ok\":true}"; }
            @Override public String esimDownloadProfile(long h, String r) { return "{\"ok\":true}"; }
            @Override public String vowifiRegister(long h, String c) {
                return Json.obj("ok", true, "status", Json.obj("state", "registered", "code", "ims_200",
                    "tunnel_ready", true, "ims_registered", true, "voice_available", true,
                    "messaging_available", true, "local_ip", "10.88.0.5")).toString();
            }
            @Override public String vowifiUnregister(long h) { return "{\"ok\":true}"; }
            @Override public String vowifiStatus(long h) { return "{\"state\":\"registered\",\"ims_registered\":true,\"voice_available\":true}"; }
            @Override public String vowifiDial(long h, String c, String n) { return "{\"ok\":true}"; }
            @Override public String vowifiAnswer(long h, String c) { return "{\"ok\":true}"; }
            @Override public String vowifiReject(long h, String c) { return "{\"ok\":true}"; }
            @Override public String vowifiHangup(long h, String c) { return "{\"ok\":true}"; }
            @Override public String vowifiSendDtmf(long h, String c, String s, int d) { return "{\"ok\":true}"; }
            @Override public String vowifiSendSms(long h, String m, String r, String b) { return "{\"ok\":true}"; }
            @Override public int pushUplinkPcm(long h, int sr, byte[] p, int l) { return l; }
        };
        UsbReaderArbiter arbiter = new UsbReaderArbiter((k, r) -> new UsbReaderArbiter.CardTransport() {
            boolean closed;
            @Override public byte[] transmit(byte[] c) { return new byte[]{(byte) 0x90, 0x00}; }
            @Override public void select(String a) {}
            @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
            @Override public long getInsertionGeneration() { return 3L; }
            @Override public boolean isClosed() { return closed; }
            @Override public void status() {}
            @Override public void close() { closed = true; }
        }, null, null);
        arbiter.onAttached(READER, "UsbP5", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        LocalInboundSmsOutboxStore outbox = LocalInboundSmsOutboxStore.inMemory();
        LocalVowifiController lvCtrl = new LocalVowifiController(null, arbiter, usbBridge, false,
            LocalHistoryStore.inMemory(), LocalProxyPoolStore.inMemory(),
            new LocalVowifiController.ReconnectScheduler() {
                @Override public long nowMs() { return 1_700_000_000_000L; }
                @Override public Cancellable schedule(long d, Runnable t) { return () -> {}; }
            }, null, null, outbox);
        lvCtrl.register(READER, null);

        // Build Fake PhoneLink Companion (1 distinct SIM + 1 colliding USB ICCID to verify duplicate rejection!)
        JSONObject companionStatus = Json.obj(
            "state", "SMS_READY",
            "sms_ready", true,
            "voice_ready", false,
            "blocking_reason", "capture_audio_output_unavailable",
            "subscriptions", new JSONArray()
                .put(Json.obj("sub_id", 4, "slot_index", 0, "sub_generation", 2L,
                    "iccid", PL_ICCID, "iccid_valid", true, "msisdn", "+10005550901",
                    "display_name", "Internal SIM", "runtime_id", "android-pl-4-abc",
                    "runtime_generation", "pl-g2"))
                .put(Json.obj("sub_id", 9, "slot_index", 1, "sub_generation", 3L,
                    "iccid", USB_ICCID, "iccid_valid", true, "msisdn", "+10005550801",
                    "display_name", "Duplicate ICCID", "runtime_id", "android-pl-9-dup",
                    "runtime_generation", "pl-g3"))
        );
        FakeCompanionBinder fakeBinder = new FakeCompanionBinder(companionStatus.toString());
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(null, new DeviceVoiceCallArbiter(), outbox);
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);

        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        BlockingQueue<JSONObject> agentFrames = new LinkedBlockingQueue<>();
        AtomicReference<WebSocket> agentWs = new AtomicReference<>();

        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.enqueue(new MockResponse()
                .setHeader("X-MDD-Agent-Features", "hosted-telephony-v1,webrtc-media-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                    @Override public void onMessage(WebSocket ws, String text) {
                        try {
                            agentWs.set(ws);
                            JSONObject o = new JSONObject(text);
                            agentFrames.add(o);
                            if ("hello".equals(o.optString("kind"))) ws.send("{\"kind\":\"hello_ack\"}");
                        } catch (Exception e) { throw new AssertionError(e); }
                    }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-p5", "csrf-p5");
            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            svc.setTileRefreshHostForTest(c -> {});
            svc.setTestServices(null, null, null, lvCtrl);
            svc.setPhoneLinkCompanionForTest(plc);
            plc.attachBoundBinder(fakeBinder);
            setField(svc, "api", api);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "publishLocalLines", true);
            setField(svc, "config", Json.obj("token", "sess-p5", "agent_id", AGENT_ID,
                "agent_token", AGENT_TOKEN, "host_label", "Spare-P5"));

            try {
                assertTrue("OMAPI-SIM1 (slot 0) must be excluded when PhoneLink hosts slot 0",
                    plc.isOmapiSlotExcluded("OMAPI-SIM1"));

                svc.reconcileAgentLinks(true);
                JSONObject reportEnv = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull(reportEnv);
                JSONObject report = reportEnv.getJSONObject("hosted_line_report");
                JSONArray lines = report.getJSONArray("lines");
                // Exactly 2 lines: android_local_vowifi (USB_ICCID) + phonelink_internal_sim (PL_ICCID); duplicate USB_ICCID rejected!
                assertEquals("Must publish USB VoWiFi + distinct PhoneLink SIM and drop cross-transport duplicate", 2, lines.length());
                JSONObject usbFact = lines.getJSONObject(0);
                JSONObject plFact = lines.getJSONObject(1);
                assertEquals("android_local_vowifi", usbFact.getString("provider_kind"));
                assertEquals(USB_ICCID, usbFact.getString("card_id"));
                assertEquals("phonelink_internal_sim", plFact.getString("provider_kind"));
                assertEquals(PL_ICCID, plFact.getString("card_id"));
                assertTrue(plFact.getBoolean("sms_ready"));
                assertFalse(plFact.optBoolean("voice_ready", false));

                // Route telephony_request send_sms to PhoneLink Companion!
                JSONObject plFence = Json.obj(
                    "agent_id", AGENT_ID,
                    "process_generation", svc.processGeneration(),
                    "runtime_id", plFact.getString("runtime_id"),
                    "runtime_generation", plFact.getString("runtime_generation"),
                    "reader_ownership_generation", plFact.getLong("reader_ownership_generation"),
                    "sim_session_generation", plFact.getLong("sim_session_generation"),
                    "card_id", PL_ICCID,
                    "publication_revision", report.getLong("publication_revision")
                );
                agentWs.get().send(Json.obj("kind", "telephony_request", "request_id", "req-pl-sms-1",
                    "telephony_request", Json.obj("schema_version", 1, "operation_id", "op-pl-sms-1",
                        "action", "send_sms", "line_id", "hosted-" + PL_ICCID, "card_id", PL_ICCID,
                        "fence", plFence, "message_id", "msg-pl-1", "recipient", "+10005550199",
                        "body", "Phase 5A SMS")).toString());
                JSONObject smsResp = pollKind(agentFrames, "telephony_response", 5).getJSONObject("telephony_response");
                assertTrue(smsResp.getBoolean("accepted"));
                assertEquals(1, fakeBinder.sendSmsCalls.get());
                assertEquals(4, fakeBinder.sentSmsRequests.get(0).getInt("sub_id"));
                assertEquals(PL_ICCID, fakeBinder.sentSmsRequests.get(0).getString("expected_iccid"));

                // Simulate Companion Binder death -> IMMEDIATELY withdraws ONLY phonelink_internal_sim while keeping USB VoWiFi healthy!
                fakeBinder.simulateBinderDeath();
                assertEquals(PhoneLinkCompanionController.State.BINDER_DEAD, plc.state());
                JSONObject afterDeathReport = pollKind(agentFrames, "hosted_line_report", 5);
                assertNotNull("Binder death must immediately trigger withdrawal report", afterDeathReport);
                JSONArray remaining = afterDeathReport.getJSONObject("hosted_line_report").getJSONArray("lines");
                assertEquals("Only USB VoWiFi must remain after Companion Binder death", 1, remaining.length());
                assertEquals("android_local_vowifi", remaining.getJSONObject(0).getString("provider_kind"));
                assertEquals(USB_ICCID, remaining.getJSONObject(0).getString("card_id"));
            } finally {
                svc.onDestroy();
                api.close();
                lvCtrl.shutdown();
            }
        }
    }

    @Test
    public void dualSimPerSlotVoiceReadyAndSingleSlotEsimBusyIsolation() throws Exception {
        String sim0Iccid = "8944110000000007001";
        String sim1Iccid = "8944110000000007002";
        JSONObject dualStatus = Json.obj(
            "state", "VOICE_READY",
            "sms_ready", true,
            "voice_ready", true,
            "downlink_ready", true,
            "uplink_ready", true,
            "blocking_reason", "",
            "subscriptions", new JSONArray()
                .put(Json.obj(
                    "sub_id", 20,
                    "slot_index", 0,
                    "sub_generation", 5L,
                    "iccid", sim0Iccid,
                    "iccid_valid", true,
                    "msisdn", "+10005557001",
                    "display_name", "SIM 1 Busy",
                    "runtime_id", "android-pl-20",
                    "runtime_generation", "pl-g5",
                    "slot_esim_busy", true,
                    "sms_ready", false,
                    "voice_ready", false,
                    "blocking_reason", "esim_operation_in_progress"))
                .put(Json.obj(
                    "sub_id", 21,
                    "slot_index", 1,
                    "sub_generation", 6L,
                    "iccid", sim1Iccid,
                    "iccid_valid", true,
                    "msisdn", "+10005557002",
                    "display_name", "SIM 2 Ready",
                    "runtime_id", "android-pl-21",
                    "runtime_generation", "pl-g6",
                    "slot_esim_busy", false,
                    "sms_ready", true,
                    "voice_ready", true,
                    "blocking_reason", ""))
        );
        FakeCompanionBinder binder = new FakeCompanionBinder(dualStatus.toString());
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        plc.attachBoundBinder(binder);

        PhoneLinkCompanionController.HostedSimLine slot0 = plc.findLineByCardId(sim0Iccid);
        PhoneLinkCompanionController.HostedSimLine slot1 = plc.findLineByCardId(sim1Iccid);
        assertNotNull(slot0);
        assertNotNull(slot1);

        // Slot 0 under slot_esim_busy must be isolated: smsReady=false, voiceReady=false, degraded, esim_operation_in_progress
        assertFalse("Busy slot 0 must not report smsReady", slot0.smsReady);
        assertFalse("Busy slot 0 must not report voiceReady", slot0.voiceReady);
        assertEquals("degraded", slot0.presenceState);
        assertEquals("esim_operation_in_progress", slot0.blockingReason);

        // Sibling Slot 1 must remain fully ready for both SMS and Voice
        assertTrue("Healthy sibling slot 1 must stay smsReady", slot1.smsReady);
        assertTrue("Healthy sibling slot 1 must stay voiceReady", slot1.voiceReady);
        assertEquals("ready", slot1.presenceState);
        assertEquals("", slot1.blockingReason);

        // Sending SMS / preparing voice on busy Slot 0 fails closed with esim_operation_in_progress; Slot 1 succeeds!
        JSONObject busySms = plc.sendSms("op-busy-sms", "msg-1", sim0Iccid, "+10005559999", "hi");
        assertFalse("SMS on busy slot 0 must be rejected fail-closed", busySms.optBoolean("accepted", false));
        assertEquals("esim_operation_in_progress", busySms.optString("error_code"));

        JSONObject busyVoice = plc.prepareVoiceCall("call-busy-0", "op-busy-v0", sim0Iccid, 15);
        assertFalse("Voice on busy slot 0 must be rejected fail-closed", busyVoice.optBoolean("accepted", false));
        assertEquals("esim_operation_in_progress", busyVoice.optString("error_code"));

        JSONObject okSms = plc.sendSms("op-ok-sms", "msg-2", sim1Iccid, "+10005559999", "hi");
        assertTrue("SMS on healthy sibling slot 1 must succeed", okSms.optBoolean("accepted", false));

        JSONObject okVoice = plc.prepareVoiceCall("call-ok-1", "op-ok-v1", sim1Iccid, 15);
        assertTrue("Voice on healthy sibling slot 1 must succeed", okVoice.optBoolean("accepted", false));
        plc.hangupVoiceCall("call-ok-1", "test_cleanup");

        // Verify HostedTelephonyWire publishes per-slot readiness & blocking_reason independently
        JSONObject reportEnv = HostedTelephonyWire.buildHostedLineReportEnvelope(
            "proc-dual-1", 1L, null, plc.publishableLinesExcluding(""), "Dual-Host");
        assertNotNull(reportEnv);
        JSONArray published = reportEnv.getJSONObject("hosted_line_report").getJSONArray("lines");
        assertEquals(2, published.length());
        assertEquals("degraded", published.getJSONObject(0).getString("presence_state"));
        assertFalse(published.getJSONObject(0).getBoolean("sms_ready"));
        assertFalse(published.getJSONObject(0).optBoolean("voice_ready", false));
        assertEquals("esim_operation_in_progress", published.getJSONObject(0).getString("blocking_reason"));
        assertEquals("ready", published.getJSONObject(1).getString("presence_state"));
        assertTrue(published.getJSONObject(1).getBoolean("sms_ready"));
        assertTrue(published.getJSONObject(1).getBoolean("voice_ready"));
        assertEquals("", published.getJSONObject(1).optString("blocking_reason", ""));

        // Verify Companion executeEsimJson / listEsimSlots / setSlotEsimBarrier helpers
        List<PhoneLinkCompanionController.EsimSlotDescriptor> slots = plc.listEsimSlots();
        assertEquals(2, slots.size());
        assertEquals(0, slots.get(0).slotIndex);
        assertEquals(20, slots.get(0).subId);
        assertTrue(slots.get(0).cardPresent);
        assertEquals(1, slots.get(1).slotIndex);
        assertEquals(-1, slots.get(1).subId);
        assertTrue(slots.get(1).cardPresent);
        assertTrue(plc.setSlotEsimBarrier(0, true, 60_000L));
        assertTrue(plc.setSlotEsimBarrier(0, false, 0L));
        assertEquals("set_slot_barrier", binder.esimRequests.get(binder.esimRequests.size() - 2).getString("esim_op"));
        assertTrue(binder.esimRequests.get(binder.esimRequests.size() - 2).getBoolean("active"));
        assertFalse(binder.esimRequests.get(binder.esimRequests.size() - 1).getBoolean("active"));
    }

    @Test
    public void adbActivationCommandOmitsNoRestartBelowApi31AndKeepsItOnApi31Plus() {
        String api29 = PhoneLinkCompanionController.adbActivationCommandForSdk("", 29);
        String api30 = PhoneLinkCompanionController.adbActivationCommandForSdk("com.lovitus.mddagent.phonelink", 30);
        String api31 = PhoneLinkCompanionController.adbActivationCommandForSdk("com.lovitus.mddagent.phonelink", 31);
        String api36 = PhoneLinkCompanionController.adbActivationCommandForSdk("com.lovitus.mddagent.phonelink.qa", 36);

        assertFalse("API 29 must omit --no-restart", api29.contains("--no-restart"));
        assertTrue(api29.contains("am instrument -w com.lovitus.mddagent.phonelink/.HostInstrumentation"));
        assertFalse("API 30 (Android 11) must omit --no-restart", api30.contains("--no-restart"));
        assertTrue(api30.contains("am instrument -w com.lovitus.mddagent.phonelink/.HostInstrumentation"));
        assertTrue("API 31+ must keep --no-restart",
            api31.contains("am instrument --no-restart -w com.lovitus.mddagent.phonelink/.HostInstrumentation"));
        assertTrue("API 36 debug pkg must keep --no-restart",
            api36.contains("am instrument --no-restart -w com.lovitus.mddagent.phonelink.qa/.HostInstrumentation"));
    }

    @Test
    public void smsDeduplicatorMergesCrossChannelEventsAcross30sBucketBoundary() {
        LocalInboundSmsOutboxStore outbox = LocalInboundSmsOutboxStore.inMemory();
        long boundary = 56_666_668L * PhoneLinkSmsDeduplicator.TIMESTAMP_BUCKET_MS;
        long pduTs = boundary - 100L;       // bucket N (29,900 ms into bucket)
        long contentTs = boundary + 200L;   // bucket N+1 (200 ms into next bucket, 300 ms later)

        JSONObject pduEv = Json.obj(
            "sub_id", 5, "sub_generation", 9L, "card_id", PL_ICCID,
            "peer", "+86 138-0013-8000", "body", "OTP 731904",
            "timestamp_ms", pduTs, "source_channel", "pdu",
            "runtime_id", "android-pl-5", "runtime_generation", "pl-g9");
        JSONObject contentEv = Json.obj(
            "sub_id", 5, "sub_generation", 9L, "card_id", PL_ICCID,
            "peer", "+8613800138000", "body", "OTP 731904",
            "timestamp_ms", contentTs, "source_channel", "content_sms",
            "runtime_id", "android-pl-5", "runtime_generation", "pl-g9");

        PhoneLinkSmsDeduplicator.DedupeResult r1 = PhoneLinkSmsDeduplicator.ingestInboundEvent(pduEv, outbox);
        PhoneLinkSmsDeduplicator.DedupeResult r2 = PhoneLinkSmsDeduplicator.ingestInboundEvent(contentEv, outbox);

        assertFalse(r1.quarantined);
        assertTrue(r1.newlyEnqueued);
        assertFalse(r2.quarantined);
        assertFalse("Cross-channel arrival within 30s across bucket boundary must dedupe", r2.newlyEnqueued);
        assertEquals("Must reuse existing origin_event_id across 30s bucket boundary", r1.originEventId, r2.originEventId);
        assertEquals("Must preserve first observed timestamp on cross-channel match", pduTs, r2.receivedAtMs);
        assertEquals("Must keep only 1 outbox entry", 1, outbox.pendingCount());

        // Distinct later identical message beyond 30s window must still enqueue separately.
        JSONObject laterEv = Json.obj(
            "sub_id", 5, "sub_generation", 9L, "card_id", PL_ICCID,
            "peer", "+8613800138000", "body", "OTP 731904",
            "timestamp_ms", pduTs + 31_000L, "source_channel", "content_sms",
            "runtime_id", "android-pl-5", "runtime_generation", "pl-g9");
        PhoneLinkSmsDeduplicator.DedupeResult r3 = PhoneLinkSmsDeduplicator.ingestInboundEvent(laterEv, outbox);
        assertTrue("Identical message >30s later must enqueue as new event", r3.newlyEnqueued);
        assertNotEquals(r1.originEventId, r3.originEventId);
        assertEquals(2, outbox.pendingCount());
    }

    @Test
    public void linkRecoversFromTransient1008AdmissionOverlapAndTerminatesOnInvalidHelloOrOwner4401() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        ScheduledExecutorService loop = Executors.newSingleThreadScheduledExecutor();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            // Case 1: Agent WS gets transient 1008 "Agent admission changed" on WS #1 -> MUST stay non-terminal and reconnect on WS #2!
            AtomicInteger agentAttempt = new AtomicInteger(0);
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onMessage(WebSocket ws, String text) {
                        agentAttempt.incrementAndGet();
                        ws.close(1008, "Agent admission changed");
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onMessage(WebSocket ws, String text) {
                        agentAttempt.incrementAndGet();
                        ws.send("{\"kind\":\"hello_ack\"}");
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            // Case 2: Agent WS gets 1008 "invalid hello" -> MUST latch terminal=true and never reconnect!
            server.enqueue(new MockResponse()
                .addHeader("X-MDD-Agent-Features", "hosted-telephony-v1")
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onMessage(WebSocket ws, String text) {
                        ws.close(1008, "invalid hello");
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            // Case 3: Owner WS (agentID="") gets 4401 -> MUST latch terminal=true and fire authenticationRequired!
            server.enqueue(new MockResponse()
                .withWebSocketUpgrade(new WebSocketListener() {
                    @Override public void onOpen(WebSocket ws, okhttp3.Response response) {
                        ws.close(4401, "unauthorized");
                    }
                    @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                }));
            server.start();

            GatewayApi api = new GatewayApi(
                new Endpoint(server.url("/").toString(), Json.sha(cert.certificate().getEncoded())),
                "sess-link", "csrf-link");
            try {
                // Verify Case 1: Agent WS recovers automatically from 1008 "Agent admission changed"
                CountDownLatch reconnected = new CountDownLatch(1);
                AtomicBoolean sawAuthRequiredLabel = new AtomicBoolean(false);
                Link transientLink = new Link(api, loop, "/v1/agent/ws", AGENT_ID, AGENT_TOKEN, "proc-link-1",
                    new Link.Events() {
                        @Override public void message(JSONObject o) {}
                        @Override public void state(int label, boolean connected) {
                            if (label == R.string.link_auth_required) sawAuthRequiredLabel.set(true);
                            if (connected) reconnected.countDown();
                        }
                    });
                transientLink.connect();
                try {
                    assertTrue("Agent WS must automatically reconnect after transient 1008 Agent admission changed",
                        reconnected.await(5, TimeUnit.SECONDS));
                    assertFalse("Transient 1008 admission overlap must not report terminal auth_required state",
                        sawAuthRequiredLabel.get());
                    assertEquals(2, agentAttempt.get());
                } finally {
                    transientLink.close();
                }

                // Verify Case 2: Agent WS latches terminal=true on 1008 "invalid hello"
                CountDownLatch invalidHelloTerminal = new CountDownLatch(1);
                Link invalidLink = new Link(api, loop, "/v1/agent/ws", AGENT_ID, AGENT_TOKEN, "proc-link-2",
                    new Link.Events() {
                        @Override public void message(JSONObject o) {}
                        @Override public void state(int label, boolean connected) {
                            if (label == R.string.link_auth_required && !connected) invalidHelloTerminal.countDown();
                        }
                    });
                invalidLink.connect();
                try {
                    assertTrue("1008 invalid hello must latch terminal auth_required",
                        invalidHelloTerminal.await(3, TimeUnit.SECONDS));
                    assertEquals("ws_close_1008_invalid_hello", invalidLink.diagnostic());
                    Field termField = Link.class.getDeclaredField("terminal");
                    termField.setAccessible(true);
                    assertTrue("1008 invalid hello must set terminal=true", termField.getBoolean(invalidLink));
                } finally {
                    invalidLink.close();
                }

                // Verify Case 3: Owner WS (empty agentID) latches terminal=true and fires authenticationRequired on 4401
                CountDownLatch ownerAuthRequired = new CountDownLatch(1);
                CountDownLatch ownerTerminalState = new CountDownLatch(1);
                Link ownerLink = new Link(api, loop, "/v1/mobile/ws", "", "", "proc-owner-1",
                    new Link.Events() {
                        @Override public void message(JSONObject o) {}
                        @Override public void state(int label, boolean connected) {
                            if (label == R.string.link_auth_required && !connected) ownerTerminalState.countDown();
                        }
                        @Override public void authenticationRequired() {
                            ownerAuthRequired.countDown();
                        }
                    });
                ownerLink.connect();
                try {
                    assertTrue("Owner WS 4401 must fire authenticationRequired", ownerAuthRequired.await(3, TimeUnit.SECONDS));
                    assertTrue("Owner WS 4401 must transition to link_auth_required", ownerTerminalState.await(3, TimeUnit.SECONDS));
                    Field termField = Link.class.getDeclaredField("terminal");
                    termField.setAccessible(true);
                    assertTrue("Owner WS 4401 must set terminal=true", termField.getBoolean(ownerLink));
                } finally {
                    ownerLink.close();
                }
            } finally {
                api.close();
            }
        } finally {
            loop.shutdownNow();
        }
    }

    @Test
    public void prepareVoiceCallReusesExistingHalLeaseAndPreservesItOnCallBusyFailure() {
        String iccid = "8944110000000007711";
        JSONObject voiceStatus = Json.obj(
            "state", "VOICE_READY",
            "sms_ready", true,
            "voice_ready", true,
            "downlink_ready", true,
            "uplink_ready", true,
            "blocking_reason", "",
            "subscriptions", new JSONArray().put(Json.obj(
                "sub_id", 31,
                "slot_index", 0,
                "sub_generation", 8L,
                "iccid", iccid,
                "iccid_valid", true,
                "msisdn", "+10005557711",
                "display_name", "SIM 1",
                "runtime_id", "android-pl-31",
                "runtime_generation", "pl-g8",
                "sms_ready", true,
                "voice_ready", true,
                "blocking_reason", ""))
        );
        FakeCompanionBinder binder = new FakeCompanionBinder(voiceStatus.toString());
        DeviceVoiceCallArbiter arbiter = new DeviceVoiceCallArbiter();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, arbiter, LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        plc.attachBoundBinder(binder);

        // 1. Initial prepare acquires Audio HAL lease for call-hal-1.
        JSONObject first = plc.prepareVoiceCall("call-hal-1", "op-hal-1", iccid, 15);
        assertTrue(first.optBoolean("accepted", false));
        assertTrue("Initial prepare must hold active Voice HAL lease", plc.hasActiveVoiceHalLease());
        assertFalse("Arbiter must block competing Audio HAL owner while call-hal-1 holds lease",
            arbiter.tryAcquire("remote-other", DeviceVoiceCallArbiter.AudioHalOwner.REMOTE_CALL_AUDIO));

        // 2. Duplicate/late prepare for the SAME callId fails with call_busy -> MUST NOT release existing HAL lease!
        binder.prepareVoiceOverrideJson.set("{\"accepted\":false,\"failure_kind\":\"conflict\",\"error_code\":\"call_busy\"}");
        JSONObject second = plc.prepareVoiceCall("call-hal-1", "op-hal-2", iccid, 15);
        assertFalse(second.optBoolean("accepted", false));
        assertEquals("call_busy", second.optString("error_code"));
        assertTrue("Failed duplicate prepare on already-held callId MUST preserve active Voice HAL lease",
            plc.hasActiveVoiceHalLease());
        assertFalse("Arbiter must still protect active Voice HAL lease after failed duplicate prepare",
            arbiter.tryAcquire("remote-other", DeviceVoiceCallArbiter.AudioHalOwner.REMOTE_CALL_AUDIO));

        // 3. Prepare for a DIFFERENT callId while call-hal-1 holds lease must fail device_audio_hal_busy and keep call-hal-1's lease!
        binder.prepareVoiceOverrideJson.set("");
        JSONObject otherCall = plc.prepareVoiceCall("call-hal-other", "op-hal-3", iccid, 15);
        assertFalse(otherCall.optBoolean("accepted", false));
        assertEquals("device_audio_hal_busy", otherCall.optString("error_code"));
        assertTrue("Rejected other-call prepare must preserve call-hal-1's active Voice HAL lease",
            plc.hasActiveVoiceHalLease());
    }

    @Test
    public void hangupVoiceCallPreservesActiveCallHalLeaseForOtherCallOrActivePhase() {
        String iccid = "8944110000000007722";
        JSONObject voiceStatus = Json.obj(
            "state", "VOICE_READY",
            "sms_ready", true,
            "voice_ready", true,
            "downlink_ready", true,
            "uplink_ready", true,
            "blocking_reason", "",
            "subscriptions", new JSONArray().put(Json.obj(
                "sub_id", 32,
                "slot_index", 0,
                "sub_generation", 9L,
                "iccid", iccid,
                "iccid_valid", true,
                "msisdn", "+10005557722",
                "display_name", "SIM 1",
                "runtime_id", "android-pl-32",
                "runtime_generation", "pl-g9",
                "sms_ready", true,
                "voice_ready", true,
                "blocking_reason", ""))
        );
        FakeCompanionBinder binder = new FakeCompanionBinder(voiceStatus.toString());
        DeviceVoiceCallArbiter arbiter = new DeviceVoiceCallArbiter();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, arbiter, LocalInboundSmsOutboxStore.inMemory());
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        plc.attachBoundBinder(binder);

        // Call 1 acquires HAL lease.
        assertTrue(plc.prepareVoiceCall("call-1", "op-1", iccid, 15).optBoolean("accepted", false));
        assertTrue(plc.hasActiveVoiceHalLease());

        // 1. hangupVoiceCall for a DIFFERENT call-2 MUST NOT drop call-1's HAL lease!
        binder.hangupVoiceOverrideJson.set("{\"accepted\":true,\"call_phase\":\"ended\"}");
        plc.hangupVoiceCall("call-2", "media_stopped");
        assertTrue("hangupVoiceCall for unrelated call-2 must preserve call-1's Voice HAL lease",
            plc.hasActiveVoiceHalLease());
        assertFalse("Arbiter must still protect call-1's HAL lease after call-2 hangup",
            arbiter.tryAcquire("remote-other", DeviceVoiceCallArbiter.AudioHalOwner.REMOTE_CALL_AUDIO));

        // 2. hangupVoiceCall for call-1 returning call_phase="active" (pre-admission no-op) MUST NOT drop call-1's HAL lease!
        binder.hangupVoiceOverrideJson.set("{\"accepted\":true,\"call_phase\":\"active\"}");
        plc.hangupVoiceCall("call-1", "media_stopped");
        assertTrue("hangupVoiceCall returning call_phase=active must preserve call-1's Voice HAL lease",
            plc.hasActiveVoiceHalLease());
        assertFalse("Arbiter must still protect call-1's HAL lease when Companion kept call active",
            arbiter.tryAcquire("remote-other", DeviceVoiceCallArbiter.AudioHalOwner.REMOTE_CALL_AUDIO));

        // 3. Real remote_hangup for call-1 returning call_phase="ended" MUST release call-1's HAL lease!
        binder.hangupVoiceOverrideJson.set("{\"accepted\":true,\"call_phase\":\"ended\"}");
        plc.hangupVoiceCall("call-1", "remote_hangup");
        assertFalse("Ended call-1 must release Voice HAL lease", plc.hasActiveVoiceHalLease());
        assertTrue("Arbiter must allow new HAL owner once call-1 ended",
            arbiter.tryAcquire("remote-other", DeviceVoiceCallArbiter.AudioHalOwner.REMOTE_CALL_AUDIO));
    }

    @Test
    public void unpromotedVoiceHalLeaseEvictsAfter46sCeilingWhilePromotedActiveCallNeverEvicts() {
        String iccid = "8944110000000007733";
        JSONObject voiceStatus = Json.obj(
            "state", "VOICE_READY",
            "sms_ready", true,
            "voice_ready", true,
            "downlink_ready", true,
            "uplink_ready", true,
            "blocking_reason", "",
            "subscriptions", new JSONArray().put(Json.obj(
                "sub_id", 33,
                "slot_index", 0,
                "sub_generation", 10L,
                "iccid", iccid,
                "iccid_valid", true,
                "msisdn", "+10005557733",
                "display_name", "SIM 1",
                "runtime_id", "android-pl-33",
                "runtime_generation", "pl-g10",
                "sms_ready", true,
                "voice_ready", true,
                "blocking_reason", ""))
        );
        FakeCompanionBinder binder = new FakeCompanionBinder(voiceStatus.toString());
        DeviceVoiceCallArbiter arbiter = new DeviceVoiceCallArbiter();
        PhoneLinkCompanionController plc = new PhoneLinkCompanionController(
            null, arbiter, LocalInboundSmsOutboxStore.inMemory());
        java.util.concurrent.atomic.AtomicLong nowMs = new java.util.concurrent.atomic.AtomicLong(1_000_000L);
        plc.setClockMsForTest(nowMs::get);
        plc.setPackageVerifierForTest(ctx -> PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        plc.attachBoundBinder(binder);

        // 1. Unpromoted prepare for call-x holds HAL lease; before 46s, call-y is blocked.
        assertTrue(plc.prepareVoiceCall("call-x", "op-x", iccid, 15).optBoolean("accepted", false));
        nowMs.addAndGet(45_999L);
        JSONObject tooEarly = plc.prepareVoiceCall("call-y", "op-y1", iccid, 15);
        assertFalse("Unpromoted lease must not evict before 46s ceiling", tooEarly.optBoolean("accepted", false));
        assertEquals("device_audio_hal_busy", tooEarly.optString("error_code"));

        // 2. At 46s, unpromoted lease auto-evicts so call-y succeeds!
        nowMs.addAndGet(1L);
        JSONObject evictedOk = plc.prepareVoiceCall("call-y", "op-y2", iccid, 15);
        assertTrue("Expired unpromoted HAL lease must auto-evict at 46s ceiling", evictedOk.optBoolean("accepted", false));
        assertTrue(plc.hasActiveVoiceHalLease());

        // 3. Once call-y is promoted via answerVoiceCall, it MUST NEVER evict even after 60s!
        assertTrue(plc.answerVoiceCall("call-y", "op-y2", "inc-y", iccid).optBoolean("accepted", false));
        nowMs.addAndGet(60_000L);
        JSONObject blockedByPromoted = plc.prepareVoiceCall("call-z", "op-z", iccid, 15);
        assertFalse("Promoted active call HAL lease must NEVER auto-evict after 60s",
            blockedByPromoted.optBoolean("accepted", false));
        assertEquals("device_audio_hal_busy", blockedByPromoted.optString("error_code"));
        assertTrue(plc.hasActiveVoiceHalLease());
    }
}
