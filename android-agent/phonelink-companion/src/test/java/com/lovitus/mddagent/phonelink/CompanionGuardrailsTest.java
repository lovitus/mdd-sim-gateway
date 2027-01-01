package com.lovitus.mddagent.phonelink;

import org.json.JSONObject;
import org.junit.Test;

import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

/**
 * JVM unit tests covering every {@code :phonelink-companion} Phase 5 guardrail:
 * 1. Double-gated CallerVerifier package + signing-certificate enforcement.
 * 2. Strict BCD-F / decimal ICCID canonicalization &amp; hex quarantine.
 * 3. Independent SMS vs CAPTURE_AUDIO_OUTPUT vs INCALL_MUSIC state machine &amp; Binder death.
 * 4. AudioPolicyRoute Android 12 &amp; 13+ INCALL_MUSIC parsing.
 * 5. Milestone 5A explicit-subscription SMS (zero default-SIM fallback), operation_id idempotency,
 *    bounded receiver cleanup, and unattributable inbound SMS quarantine.
 * 6. Milestone 5B single-SIM opt-in voice guard, pre-admission PCM gate, honest downlink/uplink
 *    reporting, and autonomous 15 s / Binder-death physical hangup + 45 s quarantine ceiling.
 */
public class CompanionGuardrailsTest {

    private static final String ICCID_1 = "8944110000000005111";
    private static final String ICCID_2 = "8944110000000005222";

    @Test
    public void callerVerifierEnforcesAllowedPackageAndSignatureMatch() {
        CallerVerifier.Backend backend = new CallerVerifier.Backend() {
            @Override public String[] getPackagesForUid(int uid) {
                if (uid == 10001) return new String[]{CallerVerifier.ALLOWED_APP_RELEASE};
                if (uid == 10002) return new String[]{CallerVerifier.ALLOWED_APP_DEBUG};
                if (uid == 10003) return new String[]{"com.evil.impostor"};
                if (uid == 10004) return new String[]{CallerVerifier.ALLOWED_APP_RELEASE};
                return null;
            }
            @Override public boolean signaturesMatch(String selfPackage, String callerPackage) {
                return !"com.evil.impostor".equals(callerPackage);
            }
            @Override public int myUid() { return 10099; }
            @Override public String myPackageName() { return "com.lovitus.mddagent.phonelink"; }
        };

        // Release build: ONLY .preview allowed; .qa and impostors rejected!
        CallerVerifier releaseVerifier = new CallerVerifier(backend, false);
        assertTrue(releaseVerifier.isAllowedMddCaller(10001));
        assertFalse("Release Companion must reject .qa debug caller", releaseVerifier.isAllowedMddCaller(10002));
        assertFalse(releaseVerifier.isAllowedMddCaller(10003));
        assertThrows(SecurityException.class, () -> releaseVerifier.enforceAllowedMddCaller(10003));

        // Debug build: allows both .preview and .qa when signatures match, still rejects mismatch!
        CallerVerifier debugVerifier = new CallerVerifier(backend, true);
        assertTrue(debugVerifier.isAllowedMddCaller(10001));
        assertTrue(debugVerifier.isAllowedMddCaller(10002));
        assertFalse(debugVerifier.isAllowedMddCaller(10003));

        // Certificate mismatch fails closed even for the exact allowed package name!
        CallerVerifier mismatchVerifier = new CallerVerifier(new CallerVerifier.Backend() {
            @Override public String[] getPackagesForUid(int uid) { return new String[]{CallerVerifier.ALLOWED_APP_RELEASE}; }
            @Override public boolean signaturesMatch(String s, String c) { return false; }
            @Override public int myUid() { return 10099; }
            @Override public String myPackageName() { return "com.lovitus.mddagent.phonelink"; }
        }, false);
        assertFalse("Signing certificate mismatch must fail closed", mismatchVerifier.isAllowedMddCaller(10001));
    }

    @Test
    public void iccidValidatorMirrorsNormalizeBcdIccidAndQuarantinesHex() {
        assertTrue(CompanionIccidValidator.normalize(ICCID_1, false).valid);
        assertEquals(ICCID_1, CompanionIccidValidator.normalize(ICCID_1, false).canonicalIccid);

        // Single trailing F/f stripped ONLY when bcdProven == true
        CompanionIccidValidator.Result bcdOk = CompanionIccidValidator.normalize(ICCID_1 + "F", true);
        assertTrue(bcdOk.valid);
        assertEquals(ICCID_1, bcdOk.canonicalIccid);
        assertTrue(CompanionIccidValidator.normalize(ICCID_1 + "f", true).valid);

        // Unproven trailing F, double FF, and raw hex MUST be quarantined!
        assertFalse(CompanionIccidValidator.normalize(ICCID_1 + "F", false).valid);
        assertEquals(CompanionIccidValidator.ERR_NON_DECIMAL, CompanionIccidValidator.normalize(ICCID_1 + "F", false).errorCode);
        assertFalse(CompanionIccidValidator.normalize(ICCID_1 + "FF", true).valid);
        assertFalse(CompanionIccidValidator.normalize("8944A10000000005111", true).valid);
        assertFalse(CompanionIccidValidator.normalize("12345", true).valid);
    }

    @Test
    public void stateMachineProbesSmsAndAudioIndependentlyAndHandlesBinderDeath() {
        CompanionStateMachine sm = new CompanionStateMachine();
        assertEquals(CompanionStateMachine.State.INSTALLED_NOT_ACTIVATED, sm.snapshot().state);

        // Independent privilege probing: SMS works even when CAPTURE_AUDIO_OUTPUT is absent!
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, false));
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            1, 0, 1L, ICCID_1 + "F", true, "+10005550511", "Spare SIM", "Carrier", "android-pl-1", "pl-g1");
        sm.onTelephonyProbed(Collections.singletonList(sim1));

        CompanionStateMachine.Snapshot smsOnly = sm.snapshot();
        assertEquals(CompanionStateMachine.State.SMS_READY, smsOnly.state);
        assertTrue(smsOnly.smsReady);
        assertFalse(smsOnly.voiceReady);
        assertEquals("capture_audio_output_unavailable", smsOnly.voiceBlockingReason);
        assertEquals("capture_audio_output_unavailable", smsOnly.blockingReason);

        // CAPTURE_AUDIO_OUTPUT present, INCALL_MUSIC failed -> honest downlink_ready=true, uplink_ready=false!
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.updateAudioCapabilities(true, false, true);
        sm.setSingleSimDedicatedVoiceEnabled(true);
        CompanionStateMachine.Snapshot halfDuplex = sm.snapshot();
        assertTrue(halfDuplex.downlinkReady);
        assertFalse(halfDuplex.uplinkReady);
        assertFalse(halfDuplex.voiceReady);
        assertEquals("incall_music_unavailable", halfDuplex.voiceBlockingReason);

        // Full verified downlink + INCALL_MUSIC uplink + single SIM + opt-in -> VOICE_READY!
        sm.updateAudioCapabilities(true, true, false);
        CompanionStateMachine.Snapshot voiceReady = sm.snapshot();
        assertEquals(CompanionStateMachine.State.VOICE_READY, voiceReady.state);
        assertTrue(voiceReady.voiceReady);
        assertTrue(voiceReady.smsReady);

        // Dual SIM preserves VOICE_READY per subscription (retiring multi_sim_voice_not_supported)!
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            2, 1, 2L, ICCID_2, false, "+10005550522", "SIM2", "Carrier2", "android-pl-2", "pl-g2");
        sm.onTelephonyProbed(Arrays.asList(sim1, sim2));
        CompanionStateMachine.Snapshot dualSim = sm.snapshot();
        assertEquals(CompanionStateMachine.State.VOICE_READY, dualSim.state);
        assertTrue(dualSim.smsReady);
        assertTrue(dualSim.voiceReady);
        assertEquals("", dualSim.voiceBlockingReason);

        // Binder death immediately clears lines & transitions to BINDER_DEAD!
        sm.onPrivilegedBinderDied(false);
        assertEquals(CompanionStateMachine.State.BINDER_DEAD, sm.snapshot().state);
        assertFalse(sm.snapshot().smsReady);
        assertFalse(sm.snapshot().voiceReady);
        assertTrue(sm.snapshot().sims.isEmpty());

        sm.onPrivilegedBinderDied(true);
        assertEquals(CompanionStateMachine.State.REBOOT_REQUIRED, sm.snapshot().state);
    }

    @Test
    public void audioPolicyRouteParsesAndroid12AndAndroid13IncallMusicDumps() {
        String android12 = ""
            + "- Output 13 dump:\n"
            + " Flags 00010000\n"
            + " Devices: {type:0x10000, addr:}\n"
            + " AudioTrack Clients:\n"
            + "  Client 1: Session Id: 42 - State: Active\n"
            + " AudioTrack active\n";
        AudioPolicyRoute r12 = AudioPolicyRoute.find(android12, 42);
        assertTrue(r12.injectable());
        assertEquals(13, r12.output);
        assertFalse(AudioPolicyRoute.find(android12, 99).injectable());

        String android13 = ""
            + "  1. Port ID: 7; I/O handle: 21; Latency: 20; 0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
            + "     Devices: AUDIO_DEVICE_OUT_TELEPHONY_TX\n"
            + "     AudioTrack clients (1):\n"
            + "     1. Port ID: 9; Session ID: 77; State: Active\n";
        AudioPolicyRoute r13 = AudioPolicyRoute.find(android13, 77);
        assertTrue(r13.injectable());
        assertEquals(21, r13.output);

        String missingIncall = android13.replace("0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)", "0x00000002 (AUDIO_OUTPUT_FLAG_PRIMARY)");
        assertFalse("Missing INCALL_MUSIC flag must not be marked injectable", AudioPolicyRoute.find(missingIncall, 77).injectable());
    }

    @Test
    public void smsControllerEnforcesExplicitSubIdIdempotencyAndQuarantinesUnattributableInbound() throws Exception {
        AtomicLong clock = new AtomicLong(1_000_000L);
        AtomicInteger dispatchCalls = new AtomicInteger();
        AtomicInteger cleanupCalls = new AtomicInteger();
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier", "android-pl-5", "pl-g11");
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            6, 1, 12L, ICCID_2, false, "+10005550522", "SIM2", "Carrier", "android-pl-6", "pl-g12");
        AtomicReference<List<CompanionStateMachine.SimSlotFact>> sims = new AtomicReference<>(Collections.singletonList(sim1));

        CompanionSmsController ctrl = new CompanionSmsController(new CompanionSmsController.SmsBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return sims.get(); }
            @Override public CompanionSmsController.DispatchOutcome dispatchMultipartSms(int subId, String opId, String recipient, String body) {
                dispatchCalls.incrementAndGet();
                return new CompanionSmsController.DispatchOutcome(true, 2, 2, false, true, "submitted", "", "");
            }
            @Override public void cleanupExpiredReceivers(long nowMs) { cleanupCalls.incrementAndGet(); }
        }, clock::get);

        // 1. Missing sub_id -> rejected (ZERO default-SIM fallback!)
        JSONObject noSub = ctrl.sendSms(new JSONObject().put("operation_id", "op-1")
            .put("expected_iccid", ICCID_1).put("sub_generation", 11L)
            .put("recipient", "+10005550199").put("body", "hi"));
        assertFalse(noSub.getBoolean("accepted"));
        assertEquals("explicit_subscription_required", noSub.getString("error_code"));
        assertEquals(0, dispatchCalls.get());

        // 2. Wrong generation / ICCID mismatch -> rejected!
        JSONObject wrongGen = ctrl.sendSms(new JSONObject().put("operation_id", "op-2")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 99L)
            .put("recipient", "+10005550199").put("body", "hi"));
        assertFalse(wrongGen.getBoolean("accepted"));
        assertEquals("subscription_identity_mismatch", wrongGen.getString("error_code"));
        assertEquals(0, dispatchCalls.get());

        // 3. Exact match -> dispatches ONCE; repeat returns cached outcome; payload conflict rejected!
        JSONObject validReq = new JSONObject().put("operation_id", "op-3")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L)
            .put("recipient", "+10005550199").put("body", "hello world");
        JSONObject r1 = ctrl.sendSms(validReq);
        assertTrue(r1.getBoolean("accepted"));
        assertEquals(2, r1.getInt("parts_submitted"));
        assertTrue(r1.getBoolean("possibly_dispatched"));
        assertEquals(1, dispatchCalls.get());

        JSONObject r2 = ctrl.sendSms(validReq);
        assertTrue(r2.getBoolean("accepted"));
        assertEquals("Exact operation_id retry must NOT double-send paid SMS", 1, dispatchCalls.get());

        JSONObject conflictReq = new JSONObject(validReq.toString()).put("body", "different body");
        JSONObject r3 = ctrl.sendSms(conflictReq);
        assertFalse(r3.getBoolean("accepted"));
        assertEquals("operation_id_reused", r3.getString("error_code"));
        assertEquals(1, dispatchCalls.get());

        // 4. Bounded TTL cleanup evicts expired cache & runs receiver cleanup
        clock.addAndGet(CompanionSmsController.RECEIPT_TTL_MS + 1_000L);
        ctrl.purgeExpired();
        assertEquals(0, ctrl.cachedOperationCount());
        assertTrue(cleanupCalls.get() > 0);

        // 5. Inbound SMS attribution with subId=-1 and 2 active SIMs -> QUARANTINED (never guess default SIM!)
        sims.set(Arrays.asList(sim1, sim2));
        JSONObject unattr = ctrl.attributeInboundSms(-1, "+10005550100", "otp 1234", 1_700_000_000_000L, "", "pdu");
        assertTrue(unattr.getBoolean("unattributable"));
        assertEquals("sms_subscription_unattributable", unattr.getString("blocking_reason"));
    }

    @Test
    public void voiceControllerSingleSimGuardPreAdmissionGateAndAutonomous15sBinderDeathHangup() throws Exception {
        AtomicLong clock = new AtomicLong(500_000L);
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier", "android-pl-5", "pl-g11");
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            6, 1, 12L, ICCID_2, false, "+10005550522", "SIM2", "Carrier", "android-pl-6", "pl-g12");
        AtomicReference<List<CompanionStateMachine.SimSlotFact>> sims = new AtomicReference<>(Collections.singletonList(sim1));
        AtomicReference<CompanionVoiceController.TelecomCallState> callState =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.IDLE);
        AtomicReference<CompanionVoiceController.AudioStartResult> audioStart =
            new AtomicReference<>(new CompanionVoiceController.AudioStartResult(true, true, ""));
        AtomicInteger endCalls = new AtomicInteger();
        AtomicInteger stopAudioCalls = new AtomicInteger();
        AtomicBoolean endCallClearsToIdle = new AtomicBoolean(true);
        List<byte[]> emittedDownlink = new CopyOnWriteArrayList<>();
        List<JSONObject> voiceEvents = new CopyOnWriteArrayList<>();

        CompanionVoiceController vc = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return sims.get(); }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 5; }
            @Override public boolean isEmergencyNumber(String number) { return "911".equals(number) || "112".equals(number); }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() { return callState.get(); }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) { return audioStart.get(); }
            @Override public void stopCallAudio() { stopAudioCalls.incrementAndGet(); }
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) {
                callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean acceptRingingCall() {
                callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean endCall() {
                endCalls.incrementAndGet();
                if (endCallClearsToIdle.get()) {
                    callState.set(CompanionVoiceController.TelecomCallState.IDLE);
                }
                return true;
            }
            @Override public void emitVoiceEvent(JSONObject event) { voiceEvents.add(event); }
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) { emittedDownlink.add(pcm640); }
        }, sm, clock::get);

        // 1. Disabled by default!
        JSONObject prepReq = new JSONObject().put("call_id", "pl-call-1").put("operation_id", "op-v-1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertEquals("dedicated_single_sim_voice_disabled", vc.prepareVoiceCall(prepReq).getString("error_code"));

        // Pre-admission PCM gate: NEVER emit captured downlink before prepareVoiceCall!
        vc.onCapturedDownlinkPcm16k(new byte[640]);
        assertTrue("Downlink PCM must never leak before Core admission", emittedDownlink.isEmpty());

        // Enable dedicated voice: dual-SIM explicit sub_id prepare succeeds and clean-stops before half-duplex check!
        vc.configureVoice(true);
        sims.set(Arrays.asList(sim1, sim2));
        JSONObject dualPrep = vc.prepareVoiceCall(prepReq);
        assertTrue("Dual-SIM explicit sub_id prepareVoiceCall must succeed", dualPrep.getBoolean("accepted"));
        assertTrue(vc.hangupVoiceCall("pl-call-1", "media_stopped").getBoolean("accepted"));
        sims.set(Collections.singletonList(sim1));

        // Honest half-duplex rejection: downlink OK + INCALL_MUSIC failed -> incall_music_unavailable!
        audioStart.set(new CompanionVoiceController.AudioStartResult(true, false, "incall_music_unavailable"));
        JSONObject halfResp = vc.prepareVoiceCall(prepReq);
        assertFalse(halfResp.getBoolean("accepted"));
        assertEquals("incall_music_unavailable", halfResp.getString("error_code"));
        assertTrue(halfResp.getBoolean("downlink_ready"));
        assertFalse(halfResp.getBoolean("uplink_ready"));

        // 2. Full duplex prepare + pre-admission PCM gate + emergency rejection cleanup + valid dial -> Binder death MUST hang up carrier leg!
        audioStart.set(new CompanionVoiceController.AudioStartResult(true, true, ""));
        assertTrue(vc.prepareVoiceCall(prepReq).getBoolean("accepted"));
        vc.onCapturedDownlinkPcm16k(new byte[640]);
        assertTrue("Downlink PCM must remain gated until dial/answer activates leased call", emittedDownlink.isEmpty());

        int stopBeforeEmerg = stopAudioCalls.get();
        JSONObject emergDial = new JSONObject(prepReq.toString()).put("callee", "911");
        assertEquals("emergency_number_rejected", vc.dialVoiceCall(emergDial).getString("error_code"));
        assertFalse("Failed dial must clear prepared leasedCall immediately", vc.hasActiveLeasedCall());
        assertEquals("Failed dial must stop prepared CompanionCallAudio immediately", stopBeforeEmerg + 1, stopAudioCalls.get());

        // Re-prepare after clean rejection, then valid dial activates leased call and admits downlink PCM!
        assertTrue(vc.prepareVoiceCall(prepReq).getBoolean("accepted"));
        JSONObject validDial = new JSONObject(prepReq.toString()).put("callee", "+10005550199");
        assertTrue(vc.dialVoiceCall(validDial).getBoolean("accepted"));
        assertEquals(CompanionVoiceController.TelecomCallState.OFFHOOK, callState.get());
        vc.onCapturedDownlinkPcm16k(new byte[640]);
        assertEquals("Active leased call must emit captured downlink PCM", 1, emittedDownlink.size());

        // Simulate :app Binder death -> FIXES upstream disconnect():898 leak by executing physical endCall()!
        vc.onClientDisconnected("app_binder_died");
        assertEquals("Binder death MUST execute physical telecom.endCall()", 1, endCalls.get());
        assertEquals(CompanionVoiceController.TelecomCallState.IDLE, callState.get());
        assertFalse(vc.hasActiveLeasedCall());

        // Calling onClientDisconnected when NO MDD call is leased MUST NEVER hang up an unrelated local call!
        callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
        vc.onClientDisconnected("unrelated_disconnect");
        assertEquals("Must never hang up unleased local call", 1, endCalls.get());
        callState.set(CompanionVoiceController.TelecomCallState.IDLE);

        // 3. Autonomous 15 s lease expiry watchdog + ending_unknown quarantine + 3 s idle readback!
        JSONObject prepReq2 = new JSONObject(prepReq.toString()).put("call_id", "pl-call-2");
        assertTrue(vc.prepareVoiceCall(prepReq2).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prepReq2.toString()).put("callee", "+10005550199")).getBoolean("accepted"));
        endCallClearsToIdle.set(false); // Simulate wedged carrier leg!

        clock.addAndGet(15_000L);
        vc.evaluateWatchdogTick();
        assertEquals("15 s lease expiry MUST trigger physical telecom.endCall()", 2, endCalls.get());
        assertTrue("Non-idle post-hangup must enter ending_unknown quarantine", vc.isQuarantined());

        // 3 s probe retries teardown once; once TelephonyManager reports IDLE, quarantine self-heals!
        clock.addAndGet(3_000L);
        vc.evaluateWatchdogTick();
        assertEquals("First quarantine probe retries teardown", 3, endCalls.get());
        assertTrue(vc.isQuarantined());

        callState.set(CompanionVoiceController.TelecomCallState.IDLE);
        clock.addAndGet(3_000L);
        vc.evaluateWatchdogTick();
        assertFalse("TelephonyManager IDLE must clear ending_unknown quarantine back to Ready", vc.isQuarantined());
    }

    @Test
    public void startupIncallMusicProfileDetectionCoversAndroid12And13Formats() {
        assertTrue(PrivilegedBridge.hasIncallMusicProfile("Flags: 0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)"));
        assertTrue(PrivilegedBridge.hasIncallMusicProfile("Profile: incall_music_tx"));
        assertTrue(PrivilegedBridge.hasIncallMusicProfile("0x80000000"));
        assertTrue(PrivilegedBridge.hasIncallMusicProfile(" Flags 00010000\n"));
        assertFalse(PrivilegedBridge.hasIncallMusicProfile("0x00000002 (AUDIO_OUTPUT_FLAG_PRIMARY)"));
        assertFalse(PrivilegedBridge.hasIncallMusicProfile(""));
        assertFalse(PrivilegedBridge.hasIncallMusicProfile(null));
    }

    @Test
    public void voiceControllerObservedTelecomTransitionsIncomingAnswerRejectAndDialNeverOffhook() throws Exception {
        AtomicLong clock = new AtomicLong(900_000L);
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier", "android-pl-5", "pl-g11");
        AtomicReference<CompanionVoiceController.TelecomCallState> callState =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.IDLE);
        AtomicInteger endCalls = new AtomicInteger();
        AtomicInteger stopAudioCalls = new AtomicInteger();
        List<JSONObject> voiceEvents = new CopyOnWriteArrayList<>();

        CompanionVoiceController vc = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return Collections.singletonList(sim1); }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 5; }
            @Override public boolean isEmergencyNumber(String number) { return false; }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() { return callState.get(); }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() { stopAudioCalls.incrementAndGet(); }
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) { return true; }
            @Override public boolean acceptRingingCall() {
                callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean endCall() {
                endCalls.incrementAndGet();
                callState.set(CompanionVoiceController.TelecomCallState.IDLE);
                return true;
            }
            @Override public void emitVoiceEvent(JSONObject event) { voiceEvents.add(event); }
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {}
        }, sm, clock::get);
        vc.configureVoice(true);

        // 1. Outgoing dial: stays IDLE initially -> OFFHOOK emits active(carrier_offhook) -> IDLE emits ended(carrier_call_ended).
        JSONObject prep1 = new JSONObject().put("call_id", "pl-out-1").put("operation_id", "op-out-1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 30);
        assertTrue(vc.prepareVoiceCall(prep1).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prep1.toString()).put("callee", "+10005550199")).getBoolean("accepted"));

        callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
        vc.evaluateWatchdogTick();
        assertEquals(1, voiceEvents.size());
        assertEquals("active", voiceEvents.get(0).getString("call_phase"));
        assertEquals("carrier_offhook", voiceEvents.get(0).getString("reason"));

        callState.set(CompanionVoiceController.TelecomCallState.IDLE);
        vc.evaluateWatchdogTick();
        assertEquals(2, voiceEvents.size());
        assertEquals("ended", voiceEvents.get(1).getString("call_phase"));
        assertEquals("carrier_call_ended", voiceEvents.get(1).getString("reason"));
        assertFalse(vc.hasActiveLeasedCall());
        assertEquals(1, stopAudioCalls.get());

        // 2. Outgoing dial that NEVER reaches OFFHOOK -> at >= 15 s while still IDLE emits ended(dial_never_offhook)!
        voiceEvents.clear();
        JSONObject prep2 = new JSONObject().put("call_id", "pl-out-2").put("operation_id", "op-out-2")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 30);
        assertTrue(vc.prepareVoiceCall(prep2).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prep2.toString()).put("callee", "+10005550199")).getBoolean("accepted"));
        clock.addAndGet(14_000L);
        vc.evaluateWatchdogTick();
        assertTrue("Under 15 s should not yet timeout dial_never_offhook", vc.hasActiveLeasedCall());
        assertTrue(voiceEvents.isEmpty());

        clock.addAndGet(1_000L);
        vc.evaluateWatchdogTick();
        assertFalse(vc.hasActiveLeasedCall());
        assertEquals(1, voiceEvents.size());
        assertEquals("ended", voiceEvents.get(0).getString("call_phase"));
        assertEquals("dial_never_offhook", voiceEvents.get(0).getString("reason"));

        // 3. Incoming ringing answered locally on host -> emits answered_elsewhere(answered_on_host) & clears pending!
        voiceEvents.clear();
        callState.set(CompanionVoiceController.TelecomCallState.RINGING);
        vc.recordIncomingRinging("plcall-in-1", "in-pl-1", 5, ICCID_1, "+10005550111");
        assertTrue(vc.hasPendingIncomingRinging());
        callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
        vc.onObservedTelecomState(CompanionVoiceController.TelecomCallState.OFFHOOK);
        assertFalse(vc.hasPendingIncomingRinging());
        assertEquals(1, voiceEvents.size());
        assertEquals("answered_elsewhere", voiceEvents.get(0).getString("call_phase"));
        assertEquals("plcall-in-1", voiceEvents.get(0).getString("call_id"));
        assertEquals("in-pl-1", voiceEvents.get(0).getString("incoming_event_id"));
        assertEquals("answered_on_host", voiceEvents.get(0).getString("reason"));

        // Subsequent IDLE emits nothing because pending incoming was cleared!
        vc.onObservedTelecomState(CompanionVoiceController.TelecomCallState.IDLE);
        assertEquals(1, voiceEvents.size());

        // 4. Incoming ringing abandoned by caller -> emits missed(caller_abandoned) & clears pending!
        voiceEvents.clear();
        callState.set(CompanionVoiceController.TelecomCallState.RINGING);
        vc.recordIncomingRinging("plcall-in-2", "in-pl-2", 5, ICCID_1, "+10005550112");
        callState.set(CompanionVoiceController.TelecomCallState.IDLE);
        vc.evaluateWatchdogTick();
        assertFalse(vc.hasPendingIncomingRinging());
        assertEquals(1, voiceEvents.size());
        assertEquals("missed", voiceEvents.get(0).getString("call_phase"));
        assertEquals("plcall-in-2", voiceEvents.get(0).getString("call_id"));
        assertEquals("in-pl-2", voiceEvents.get(0).getString("incoming_event_id"));
        assertEquals("caller_abandoned", voiceEvents.get(0).getString("reason"));

        // 5. rejectVoiceCall validates identity & RINGING state before calling backend.endCall()!
        voiceEvents.clear();
        callState.set(CompanionVoiceController.TelecomCallState.RINGING);
        vc.recordIncomingRinging("plcall-in-3", "in-pl-3", 5, ICCID_1, "+10005550113");
        JSONObject badReject = vc.rejectVoiceCall(new JSONObject().put("call_id", "plcall-in-3")
            .put("incoming_event_id", "wrong-id").put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L));
        assertFalse(badReject.getBoolean("accepted"));
        assertEquals("incoming_identity_mismatch", badReject.getString("error_code"));
        assertEquals(0, endCalls.get());

        // Refuse reject if call is OFFHOOK (never hang up host-answered call!)
        callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
        JSONObject notRinging = vc.rejectVoiceCall(new JSONObject().put("call_id", "plcall-in-3")
            .put("incoming_event_id", "in-pl-3").put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L));
        assertFalse(notRinging.getBoolean("accepted"));
        assertEquals("call_not_ringing", notRinging.getString("error_code"));
        assertEquals(0, endCalls.get());

        callState.set(CompanionVoiceController.TelecomCallState.RINGING);
        JSONObject goodReject = vc.rejectVoiceCall(new JSONObject().put("call_id", "plcall-in-3")
            .put("incoming_event_id", "in-pl-3").put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L));
        assertTrue(goodReject.getBoolean("accepted"));
        assertEquals("rejected", goodReject.getString("call_phase"));
        assertEquals(1, endCalls.get());
        assertFalse(vc.hasPendingIncomingRinging());

        // 6. Pre-admission media_stopped while incoming call is RINGING must NEVER hang up telecom call!
        voiceEvents.clear();
        callState.set(CompanionVoiceController.TelecomCallState.RINGING);
        vc.recordIncomingRinging("plcall-in-4", "in-pl-4", 5, ICCID_1, "+10005550114");
        JSONObject prepIn = new JSONObject().put("call_id", "plcall-in-4").put("operation_id", "op-in-4")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc.prepareVoiceCall(prepIn).getBoolean("accepted"));
        JSONObject cleanupResp = vc.hangupVoiceCall("plcall-in-4", "media_stopped");
        assertTrue(cleanupResp.getBoolean("accepted"));
        assertEquals("media_stopped before answer must NOT call telecom.endCall()", 1, endCalls.get());
        assertTrue("Incoming call must remain ringing", vc.hasPendingIncomingRinging());
        assertTrue("Quiet media cleanup must not emit ended event", voiceEvents.isEmpty());

        // 7. Answering incoming call sets sawOffhook=true and clears pendingIncoming so ending emits ONLY carrier_call_ended!
        assertTrue(vc.prepareVoiceCall(prepIn).getBoolean("accepted"));
        JSONObject ansResp = vc.answerVoiceCall(new JSONObject(prepIn.toString()).put("incoming_event_id", "in-pl-4"));
        assertTrue(ansResp.getBoolean("accepted"));
        assertFalse(vc.hasPendingIncomingRinging());
        callState.set(CompanionVoiceController.TelecomCallState.IDLE);
        vc.evaluateWatchdogTick();
        assertEquals(1, voiceEvents.size());
        assertEquals("ended", voiceEvents.get(0).getString("call_phase"));
        assertEquals("carrier_call_ended", voiceEvents.get(0).getString("reason"));

        // 8. PL-H2: Host answers locally (OFFHOOK) AFTER prepareVoiceCall -> immediately stops prepared audio,
        //    blocks onCapturedDownlinkPcm16k, emits answered_elsewhere, and subsequent answerVoiceCall returns answered_elsewhere!
        voiceEvents.clear();
        List<byte[]> hostLocalPcm = new CopyOnWriteArrayList<>();
        AtomicInteger hostStopCalls = new AtomicInteger();
        AtomicReference<CompanionVoiceController.TelecomCallState> hostState =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.RINGING);
        CompanionVoiceController vc2 = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return Collections.singletonList(sim1); }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 5; }
            @Override public boolean isEmergencyNumber(String number) { return false; }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() { return hostState.get(); }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() { hostStopCalls.incrementAndGet(); }
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) { return true; }
            @Override public boolean acceptRingingCall() { return true; }
            @Override public boolean endCall() { return true; }
            @Override public void emitVoiceEvent(JSONObject event) { voiceEvents.add(event); }
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) { hostLocalPcm.add(pcm640); }
        }, sm, clock::get);
        vc2.configureVoice(true);

        // 8a. PL-H1 caller enrichment on duplicate ringing signal without minting a second incoming_event_id!
        vc2.recordIncomingRinging("plcall-in-host", "in-pl-host", 5, ICCID_1, "");
        assertEquals("", vc2.pendingIncomingCaller());
        CompanionVoiceController.PendingIncoming enriched = vc2.enrichPendingIncomingCaller("+10005550198");
        assertNotNull("Empty caller must be enriched on second ringing signal", enriched);
        assertEquals("plcall-in-host", enriched.callId);
        assertEquals("in-pl-host", enriched.incomingEventId);
        assertEquals("+10005550198", enriched.caller);
        assertNull("Already-populated caller must NOT re-emit duplicate enrichment",
            vc2.enrichPendingIncomingCaller("+10005550198"));

        // 8b. Remote prepare runs while RINGING -> downlink PCM stays blocked pre-admission!
        JSONObject prepHost = new JSONObject().put("call_id", "plcall-in-host").put("operation_id", "op-in-host")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc2.prepareVoiceCall(prepHost).getBoolean("accepted"));
        vc2.onCapturedDownlinkPcm16k(new byte[640]);
        assertTrue("Pre-admission downlink capture must NEVER emit host audio", hostLocalPcm.isEmpty());

        // 8c. Host user taps Answer on the phone (OFFHOOK) during preparation -> stops audio, clears lease, emits answered_elsewhere!
        hostState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
        vc2.onObservedTelecomState(CompanionVoiceController.TelecomCallState.OFFHOOK);
        assertEquals("Host local OFFHOOK during prepare MUST stop CompanionCallAudio immediately", 1, hostStopCalls.get());
        assertFalse("Host local OFFHOOK during prepare MUST clear prepared leasedCall", vc2.hasActiveLeasedCall());
        vc2.onCapturedDownlinkPcm16k(new byte[640]);
        assertTrue("Private host call PCM must NEVER be emitted", hostLocalPcm.isEmpty());
        assertEquals(1, voiceEvents.size());
        assertEquals("answered_elsewhere", voiceEvents.get(0).getString("call_phase"));
        assertEquals("in-pl-host", voiceEvents.get(0).getString("incoming_event_id"));
        assertEquals("answered_on_host", voiceEvents.get(0).getString("reason"));

        // 8d. Subsequent in-flight answerVoiceCall MUST return conflict/answered_elsewhere!
        JSONObject lateAns = vc2.answerVoiceCall(new JSONObject(prepHost.toString()).put("incoming_event_id", "in-pl-host"));
        assertFalse(lateAns.getBoolean("accepted"));
        assertEquals("conflict", lateAns.getString("failure_kind"));
        assertEquals("answered_elsewhere", lateAns.getString("error_code"));

        // 8e. Direct OFFHOOK race where answerVoiceCall arrives BEFORE onObservedTelecomState!
        voiceEvents.clear();
        hostState.set(CompanionVoiceController.TelecomCallState.RINGING);
        vc2.recordIncomingRinging("plcall-in-race", "in-pl-race", 5, ICCID_1, "+10005550197");
        JSONObject prepRace = new JSONObject().put("call_id", "plcall-in-race").put("operation_id", "op-in-race")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc2.prepareVoiceCall(prepRace).getBoolean("accepted"));
        hostState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
        JSONObject raceAns = vc2.answerVoiceCall(new JSONObject(prepRace.toString()).put("incoming_event_id", "in-pl-race"));
        assertFalse(raceAns.getBoolean("accepted"));
        assertEquals("answered_elsewhere", raceAns.getString("error_code"));
        assertEquals("Racing host OFFHOOK in answerVoiceCall must stop prepared audio", 2, hostStopCalls.get());
        assertFalse(vc2.hasActiveLeasedCall());
        assertEquals(1, voiceEvents.size());
        assertEquals("answered_elsewhere", voiceEvents.get(0).getString("call_phase"));
    }

    @Test
    public void smsDeliveryUpdateJsonIncludesSubIdAndVoiceControllerPrepareTtlAnchorsActiveLeaseOnDial() throws Exception {
        // 1. TA-5A-1: PrivilegedBridge delivery update payload includes sub_id for both delivered and sent phases.
        JSONObject dlvOk = PrivilegedBridge.buildSmsDeliveryUpdateJson(
            PrivilegedBridge.ACTION_SMS_DELIVERED, 20, "op-sub-1", 0, 2, android.app.Activity.RESULT_OK);
        assertEquals("sms_delivery_update", dlvOk.getString("kind"));
        assertEquals(20, dlvOk.getInt("sub_id"));
        assertEquals("op-sub-1", dlvOk.getString("operation_id"));
        assertEquals(0, dlvOk.getInt("part_index"));
        assertEquals(2, dlvOk.getInt("parts_total"));
        assertEquals("delivered", dlvOk.getString("phase"));
        assertTrue(dlvOk.getBoolean("ok"));
        assertEquals(android.app.Activity.RESULT_OK, dlvOk.getInt("result_code"));

        JSONObject sentFail = PrivilegedBridge.buildSmsDeliveryUpdateJson(
            PrivilegedBridge.ACTION_SMS_SENT, 20, "op-sub-2", 1, 2, 4);
        assertEquals(20, sentFail.getInt("sub_id"));
        assertEquals("sent", sentFail.getString("phase"));
        assertFalse(sentFail.getBoolean("ok"));
        assertEquals(4, sentFail.getInt("result_code"));

        // 2. TA-5B-1 Companion safety: prepared call survives >15s WebRTC timeout + fallback_wss (45s prepare TTL),
        //    and dialVoiceCall re-anchors the 15s active lease so carrier call is NEVER falsely hung up 2-3s after dial!
        AtomicLong clock = new AtomicLong(2_000_000L);
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            20, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier", "android-pl-20", "pl-g11");
        AtomicReference<CompanionVoiceController.TelecomCallState> callState =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.IDLE);
        AtomicInteger endCalls = new AtomicInteger();
        AtomicInteger stopAudioCalls = new AtomicInteger();
        CompanionVoiceController vc = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return Collections.singletonList(sim1); }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 20; }
            @Override public boolean isEmergencyNumber(String number) { return false; }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() { return callState.get(); }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() { stopAudioCalls.incrementAndGet(); }
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) {
                callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean acceptRingingCall() { return true; }
            @Override public boolean endCall() {
                endCalls.incrementAndGet();
                callState.set(CompanionVoiceController.TelecomCallState.IDLE);
                return true;
            }
            @Override public void emitVoiceEvent(JSONObject event) {}
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {}
        }, sm, clock::get);
        vc.configureVoice(true);

        JSONObject prep = new JSONObject().put("call_id", "pl-fb-1").put("operation_id", "op-fb-1")
            .put("sub_id", 20).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc.prepareVoiceCall(prep).getBoolean("accepted"));

        // 18s elapses during cross-subnet WebRTC preflight timeout + fallback_wss + WSS canary (< 45s prepare TTL).
        clock.addAndGet(18_000L);
        vc.evaluateWatchdogTick();
        assertTrue("Prepared voice call must survive 18s cross-subnet fallback window", vc.hasActiveLeasedCall());
        assertEquals(0, stopAudioCalls.get());
        assertEquals(0, endCalls.get());

        // Dial at t=18s -> re-anchors active 15s lease to t=33s!
        assertTrue(vc.dialVoiceCall(new JSONObject(prep.toString()).put("callee", "+10005550199")).getBoolean("accepted"));
        clock.addAndGet(10_000L); // t=28s (only 10s since dial)
        vc.evaluateWatchdogTick();
        assertTrue("Active call 10s after dial must NOT be prematurely hung up", vc.hasActiveLeasedCall());
        assertEquals(0, endCalls.get());

        clock.addAndGet(5_000L); // t=33s (15s since dial without renewal)
        vc.evaluateWatchdogTick();
        assertEquals("Active call must still enforce 15s lease expiry watchdog", 1, endCalls.get());
        assertFalse(vc.hasActiveLeasedCall());

        // Abandoned prepared call (never dialed) cleanly stops audio at 45s without calling telecom.endCall()!
        JSONObject prepAbandon = new JSONObject(prep.toString()).put("call_id", "pl-ab-1");
        assertTrue(vc.prepareVoiceCall(prepAbandon).getBoolean("accepted"));
        int stopsBefore = stopAudioCalls.get();
        clock.addAndGet(CompanionVoiceController.DEFAULT_PREPARE_TTL_MS);
        vc.evaluateWatchdogTick();
        assertFalse("Abandoned prepared call must expire at 45s", vc.hasActiveLeasedCall());
        assertEquals(stopsBefore + 1, stopAudioCalls.get());
        assertEquals("Expired prepared call must NEVER call telecom.endCall()", 1, endCalls.get());
    }

    @Test
    public void companionServiceReplaysCachedVoiceConfigOnAttachPrivilegedBeforeStatusPush() throws Exception {
        CompanionService svc = new CompanionService();
        IMddPhoneLinkCompanion facade = svc.facadeForTest();

        List<String> pushedStatuses = new CopyOnWriteArrayList<>();
        IMddPhoneLinkCallback clientCb = new IMddPhoneLinkCallback.Stub() {
            @Override public void onStatusChanged(String statusJson) { pushedStatuses.add(statusJson); }
            @Override public void onInboundSms(String smsEventJson) {}
            @Override public void onSmsDeliveryUpdate(String receiptJson) {}
            @Override public void onVoiceEvent(String voiceEventJson) {}
            @Override public void onDownlinkPcm16k(String callId, byte[] pcm640) {}
        };
        facade.registerCallback(clientCb);

        // 1. Pre-attach configureVoiceJson arrives BEFORE :privileged attaches (hands-free auto-rebind race TA-4-2).
        facade.configureVoiceJson(new JSONObject().put("single_sim_dedicated_voice_enabled", true).toString());

        // 2. Now :privileged attaches to CompanionService -> MUST replay configure_voice BEFORE status push!
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.updateAudioCapabilities(true, true, false);
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            20, 0, 1L, ICCID_1, false, "+10005550511", "SIM1", "Carrier", "android-pl-20", "pl-g1");
        sm.onTelephonyProbed(Collections.singletonList(sim1));

        List<String> observedOps = new CopyOnWriteArrayList<>();
        IPrivilegedCore.Stub fakeCore = new IPrivilegedCore.Stub() {
            @Override public void initialize(IPrivilegedEvents events) { observedOps.add("initialize"); }
            @Override public String executeJson(String requestJson) {
                try {
                    JSONObject req = new JSONObject(requestJson);
                    String op = req.optString("op");
                    observedOps.add(op);
                    if ("configure_voice".equals(op)) {
                        JSONObject args = req.optJSONObject("args");
                        boolean enabled = args != null && args.optBoolean("single_sim_dedicated_voice_enabled", false);
                        sm.setSingleSimDedicatedVoiceEnabled(enabled);
                        return new JSONObject().put("ok", true).put("single_sim_dedicated_voice_enabled", enabled).toString();
                    }
                    if ("status".equals(op)) {
                        return sm.snapshot().toJson().toString();
                    }
                } catch (Exception ignored) {}
                return "{}";
            }
            @Override public void pushUplinkPcm16k(String callId, byte[] pcm640) {}
            @Override public void onClientDisconnected(String reason) {}
            @Override public void destroy() {}
        };
        android.os.IBinder fakeBinder = new android.os.IBinder() {
            @Override public String getInterfaceDescriptor() { return IPrivilegedCore.DESCRIPTOR; }
            @Override public boolean pingBinder() { return true; }
            @Override public boolean isBinderAlive() { return true; }
            @Override public android.os.IInterface queryLocalInterface(String descriptor) { return fakeCore; }
            @Override public void dump(java.io.FileDescriptor fd, String[] args) {}
            @Override public void dumpAsync(java.io.FileDescriptor fd, String[] args) {}
            @Override public boolean transact(int code, android.os.Parcel data, android.os.Parcel reply, int flags) { return false; }
            @Override public void linkToDeath(DeathRecipient recipient, int flags) {}
            @Override public boolean unlinkToDeath(DeathRecipient recipient, int flags) { return true; }
        };

        svc.attachPrivileged(fakeBinder, new CompanionStateMachine.PrivilegeProbe(true, true, true));

        assertEquals("Expected initialize -> configure_voice -> status replay order",
            Arrays.asList("initialize", "configure_voice", "status"), observedOps);
        assertEquals("Expected status push to client after replay", 1, pushedStatuses.size());
        JSONObject pushed = new JSONObject(pushedStatuses.get(0));
        assertTrue("Replayed voice opt-in must be true in pushed status",
            pushed.getBoolean("single_sim_dedicated_voice_enabled"));
        assertTrue("Replayed voice opt-in must yield voice_ready=true", pushed.getBoolean("voice_ready"));
        assertEquals("VOICE_READY", pushed.getString("state"));

        // 3. executeEsimJson routes through IPrivilegedCore with op="esim".
        String esimResp = facade.executeEsimJson(new JSONObject().put("esim_op", "list_slots").toString());
        assertNotNull(esimResp);
        assertTrue("executeEsimJson must invoke privileged core op=esim", observedOps.contains("esim"));
    }

    @Test
    public void stateMachinePerSlotVoiceAndEsimBarrierIsolation() throws Exception {
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.updateAudioCapabilities(true, true, false);
        sm.setSingleSimDedicatedVoiceEnabled(true);

        // Slot 0 has active eSIM write barrier; Slot 1 is clean and call-account ready!
        CompanionStateMachine.SimSlotFact sim1Busy = new CompanionStateMachine.SimSlotFact(
            11, 0, 1L, ICCID_1, false, "+10005550511", "SIM1", "Carrier1",
            "android-pl-11", "pl-g1", true, true);
        CompanionStateMachine.SimSlotFact sim2Ready = new CompanionStateMachine.SimSlotFact(
            12, 1, 2L, ICCID_2, false, "+10005550522", "SIM2", "Carrier2",
            "android-pl-12", "pl-g2", true, false);
        sm.onTelephonyProbed(Arrays.asList(sim1Busy, sim2Ready));

        CompanionStateMachine.Snapshot snap = sm.snapshot();
        assertEquals(CompanionStateMachine.State.VOICE_READY, snap.state);
        assertTrue(snap.smsReady);
        assertTrue(snap.voiceReady);

        JSONObject json = snap.toJson();
        org.json.JSONArray subs = json.getJSONArray("subscriptions");
        assertEquals(2, subs.length());

        JSONObject row0 = subs.getJSONObject(0);
        assertTrue(row0.getBoolean("call_account_ready"));
        assertTrue(row0.getBoolean("slot_esim_busy"));
        assertFalse(row0.getBoolean("sms_ready"));
        assertFalse(row0.getBoolean("voice_ready"));
        assertEquals("esim_operation_in_progress", row0.getString("blocking_reason"));

        JSONObject row1 = subs.getJSONObject(1);
        assertTrue(row1.getBoolean("call_account_ready"));
        assertFalse(row1.getBoolean("slot_esim_busy"));
        assertTrue(row1.getBoolean("sms_ready"));
        assertTrue(row1.getBoolean("voice_ready"));
        assertEquals("", row1.getString("blocking_reason"));

        // Slot 1 missing PhoneAccountHandle -> row 1 SMS ready, voice blocked with phone_account_handle_missing;
        // top-level voice_ready becomes false (SMS_READY) when Slot 0 is eSIM busy!
        CompanionStateMachine.SimSlotFact sim2NoAccount = new CompanionStateMachine.SimSlotFact(
            12, 1, 2L, ICCID_2, false, "+10005550522", "SIM2", "Carrier2",
            "android-pl-12", "pl-g2", false, false);
        sm.onTelephonyProbed(Arrays.asList(sim1Busy, sim2NoAccount));
        CompanionStateMachine.Snapshot noVoiceSnap = sm.snapshot();
        assertEquals(CompanionStateMachine.State.SMS_READY, noVoiceSnap.state);
        assertTrue(noVoiceSnap.smsReady);
        assertFalse(noVoiceSnap.voiceReady);
        assertEquals("phone_account_handle_missing", noVoiceSnap.voiceBlockingReason);
        JSONObject row1Missing = noVoiceSnap.toJson().getJSONArray("subscriptions").getJSONObject(1);
        assertFalse(row1Missing.getBoolean("call_account_ready"));
        assertTrue(row1Missing.getBoolean("sms_ready"));
        assertFalse(row1Missing.getBoolean("voice_ready"));
        assertEquals("phone_account_handle_missing", row1Missing.getString("blocking_reason"));

        // SMS controller also respects slotEsimBusy fail-closed on the busy slot while allowing sibling slot!
        AtomicInteger smsDispatches = new AtomicInteger();
        CompanionSmsController smsCtrl = new CompanionSmsController(new CompanionSmsController.SmsBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() {
                return Arrays.asList(sim1Busy, sim2Ready);
            }
            @Override public CompanionSmsController.DispatchOutcome dispatchMultipartSms(
                    int subId, String opId, String recipient, String body) {
                smsDispatches.incrementAndGet();
                return new CompanionSmsController.DispatchOutcome(true, 1, 1, false, true, "submitted", "", "");
            }
        }, () -> 1_000_000L);
        JSONObject busySms = smsCtrl.sendSms(new JSONObject().put("operation_id", "op-busy-1")
            .put("sub_id", 11).put("expected_iccid", ICCID_1).put("sub_generation", 1L)
            .put("recipient", "+10005550199").put("body", "blocked"));
        assertFalse(busySms.getBoolean("accepted"));
        assertEquals("esim_operation_in_progress", busySms.getString("error_code"));
        assertEquals(0, smsDispatches.get());
    }

    @Test
    public void dualSimIncomingAttributionAndCrossSimCheckToActionFence() throws Exception {
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier1", "android-pl-5", "pl-g11", true, false);
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            6, 1, 12L, ICCID_2, false, "+10005550522", "SIM2", "Carrier2", "android-pl-6", "pl-g12", true, false);
        List<CompanionStateMachine.SimSlotFact> bothSims = Arrays.asList(sim1, sim2);

        // 1. Incoming RINGING attribution: uniquely identifies SIM1 or SIM2 when sibling is IDLE;
        //    fails closed (null) if 0 or >=2 non-idle SIMs!
        assertEquals(5, PrivilegedBridge.resolveUniqueRingingSim(bothSims,
            sub -> sub == 5 ? CompanionVoiceController.TelecomCallState.RINGING : CompanionVoiceController.TelecomCallState.IDLE).subId);
        assertEquals(6, PrivilegedBridge.resolveUniqueRingingSim(bothSims,
            sub -> sub == 6 ? CompanionVoiceController.TelecomCallState.RINGING : CompanionVoiceController.TelecomCallState.IDLE).subId);
        assertNull("Dual-ringing must fail closed", PrivilegedBridge.resolveUniqueRingingSim(bothSims,
            sub -> CompanionVoiceController.TelecomCallState.RINGING));
        assertNull("Ringing SIM1 while SIM2 is OFFHOOK must fail closed", PrivilegedBridge.resolveUniqueRingingSim(bothSims,
            sub -> sub == 5 ? CompanionVoiceController.TelecomCallState.RINGING : CompanionVoiceController.TelecomCallState.OFFHOOK));
        assertNull("All IDLE must return null", PrivilegedBridge.resolveUniqueRingingSim(bothSims,
            sub -> CompanionVoiceController.TelecomCallState.IDLE));

        CompanionStateMachine.SimSlotFact sim1Busy = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier1", "android-pl-5", "pl-g11", true, true);
        assertNull("Ringing SIM with slotEsimBusy must fail closed", PrivilegedBridge.resolveUniqueRingingSim(
            Arrays.asList(sim1Busy, sim2),
            sub -> sub == 5 ? CompanionVoiceController.TelecomCallState.RINGING : CompanionVoiceController.TelecomCallState.IDLE));

        // 2. Cross-SIM VoiceController fences: slotEsimBusy, concurrent answer/reject/dial,
        //    hangup skip when leased sub is ALREADY IDLE, and quarantine per-subId reconciliation!
        AtomicLong clock = new AtomicLong(3_000_000L);
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.updateAudioCapabilities(true, true, false);

        AtomicReference<List<CompanionStateMachine.SimSlotFact>> activeSims = new AtomicReference<>(bothSims);
        java.util.Map<Integer, CompanionVoiceController.TelecomCallState> subStates = new java.util.HashMap<>();
        subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
        subStates.put(6, CompanionVoiceController.TelecomCallState.IDLE);
        AtomicInteger endCalls = new AtomicInteger();
        AtomicInteger acceptCalls = new AtomicInteger();
        AtomicBoolean endCallClearsSub5 = new AtomicBoolean(true);
        List<JSONObject> events = new CopyOnWriteArrayList<>();

        CompanionVoiceController vc = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return activeSims.get(); }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 5 || subId == 6; }
            @Override public boolean isEmergencyNumber(String number) { return false; }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() {
                if (subStates.containsValue(CompanionVoiceController.TelecomCallState.OFFHOOK)) {
                    return CompanionVoiceController.TelecomCallState.OFFHOOK;
                }
                if (subStates.containsValue(CompanionVoiceController.TelecomCallState.RINGING)) {
                    return CompanionVoiceController.TelecomCallState.RINGING;
                }
                return CompanionVoiceController.TelecomCallState.IDLE;
            }
            @Override public CompanionVoiceController.TelecomCallState queryCallStateForSub(int subId) {
                return subStates.getOrDefault(subId, CompanionVoiceController.TelecomCallState.IDLE);
            }
            @Override public boolean hasOtherNonIdleSubscription(int excludedSubId) {
                for (java.util.Map.Entry<Integer, CompanionVoiceController.TelecomCallState> e : subStates.entrySet()) {
                    if (e.getKey() != excludedSubId && e.getValue() != CompanionVoiceController.TelecomCallState.IDLE) {
                        return true;
                    }
                }
                return false;
            }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() {}
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) {
                subStates.put(subId, CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean acceptRingingCall() {
                acceptCalls.incrementAndGet();
                return true;
            }
            @Override public boolean endCall() {
                endCalls.incrementAndGet();
                if (endCallClearsSub5.get()) {
                    subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
                }
                return true;
            }
            @Override public void emitVoiceEvent(JSONObject event) { events.add(event); }
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {}
        }, sm, clock::get);
        vc.configureVoice(true);

        // 2a. slotEsimBusy blocks SIM1 while allowing SIM2!
        activeSims.set(Arrays.asList(sim1Busy, sim2));
        JSONObject prepSim1 = new JSONObject().put("call_id", "c-sim1").put("operation_id", "op-sim1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertEquals("esim_operation_in_progress", vc.prepareVoiceCall(prepSim1).getString("error_code"));

        JSONObject prepSim2 = new JSONObject().put("call_id", "c-sim2").put("operation_id", "op-sim2")
            .put("sub_id", 6).put("expected_iccid", ICCID_2).put("sub_generation", 12L).put("lease_ttl_seconds", 15);
        assertTrue(vc.prepareVoiceCall(prepSim2).getBoolean("accepted"));
        assertTrue(vc.hangupVoiceCall("c-sim2", "media_stopped").getBoolean("accepted"));
        activeSims.set(bothSims);

        // 2b. Answer / Reject cross-SIM fence: SIM1 RINGING while SIM2 goes OFFHOOK -> concurrent_call_rejected!
        subStates.put(5, CompanionVoiceController.TelecomCallState.RINGING);
        subStates.put(6, CompanionVoiceController.TelecomCallState.IDLE);
        vc.recordIncomingRinging("c-in-1", "in-1", 5, ICCID_1, "+10005550101");
        JSONObject prepIn1 = new JSONObject().put("call_id", "c-in-1").put("operation_id", "op-in-1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc.prepareVoiceCall(prepIn1).getBoolean("accepted"));

        subStates.put(6, CompanionVoiceController.TelecomCallState.OFFHOOK);
        JSONObject ansBlocked = vc.answerVoiceCall(new JSONObject(prepIn1.toString()).put("incoming_event_id", "in-1"));
        assertFalse(ansBlocked.getBoolean("accepted"));
        assertEquals("concurrent_call_rejected", ansBlocked.getString("error_code"));
        assertEquals("Must NOT call acceptRingingCall when sibling SIM is non-idle", 0, acceptCalls.get());

        JSONObject rejBlocked = vc.rejectVoiceCall(new JSONObject().put("call_id", "c-in-1")
            .put("incoming_event_id", "in-1").put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L));
        assertFalse(rejBlocked.getBoolean("accepted"));
        assertEquals("concurrent_call_rejected", rejBlocked.getString("error_code"));
        assertEquals("Must NOT call endCall to reject SIM1 when sibling SIM2 is OFFHOOK", 0, endCalls.get());

        // Clear incoming state
        subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
        subStates.put(6, CompanionVoiceController.TelecomCallState.IDLE);
        vc.onObservedTelecomState(5, CompanionVoiceController.TelecomCallState.IDLE);

        // 2c. Cross-SIM hangup fence: SIM1 leased call ends remotely (sub 5 IDLE) while sibling SIM2 is OFFHOOK ->
        //     hangupVoiceCall MUST SKIP backend.endCall() so SIM2's unleased local call is never hung up!
        events.clear();
        assertTrue(vc.prepareVoiceCall(prepSim1).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prepSim1.toString()).put("callee", "+10005550199")).getBoolean("accepted"));
        // Sibling SIM2 IDLE event must NOT kill SIM1's active call!
        vc.onObservedTelecomState(6, CompanionVoiceController.TelecomCallState.IDLE);
        assertTrue("Sibling SIM2 IDLE must not terminate SIM1 active call", vc.hasActiveLeasedCall());

        // Now SIM1 ends remotely while SIM2 becomes OFFHOOK locally!
        subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
        subStates.put(6, CompanionVoiceController.TelecomCallState.OFFHOOK);
        JSONObject safeHangup = vc.hangupVoiceCall("c-sim1", "remote_hangup");
        assertTrue(safeHangup.getBoolean("accepted"));
        assertEquals("ended", safeHangup.getString("call_phase"));
        assertEquals("Hangup MUST skip backend.endCall() when leased subId is already IDLE!", 0, endCalls.get());

        // 2d. Cross-SIM quarantine fence: SIM1 enters quarantine (sub 5 still OFFHOOK), SIM2 goes OFFHOOK;
        //     once SIM1 settles to IDLE while SIM2 remains OFFHOOK, watchdog MUST skip endCall() and reconcile!
        subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
        subStates.put(6, CompanionVoiceController.TelecomCallState.IDLE);
        JSONObject prepSim1Q = new JSONObject(prepSim1.toString()).put("call_id", "c-sim1-q");
        assertTrue(vc.prepareVoiceCall(prepSim1Q).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prepSim1Q.toString()).put("callee", "+10005550199")).getBoolean("accepted"));

        endCallClearsSub5.set(false);
        JSONObject qResp = vc.hangupVoiceCall("c-sim1-q", "remote_hangup");
        assertTrue(qResp.getBoolean("ending_unknown"));
        assertTrue(vc.isQuarantined());
        assertEquals(1, endCalls.get());

        // SIM1 settles to IDLE while SIM2 is OFFHOOK locally!
        subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
        subStates.put(6, CompanionVoiceController.TelecomCallState.OFFHOOK);
        events.clear();
        clock.addAndGet(CompanionVoiceController.DEFAULT_PROBE_INTERVAL_MS);
        vc.evaluateWatchdogTick();
        assertFalse("Quarantine must reconcile when leased subId 5 is IDLE even if sibling subId 6 is OFFHOOK", vc.isQuarantined());
        assertEquals("Quarantine reconciliation MUST skip endCall() when leased subId is IDLE", 1, endCalls.get());
        assertEquals(1, events.size());
        assertEquals("ended_reconciled", events.get(0).getString("call_phase"));
    }

    @Test
    public void api29And30PhoneAccountHandleMatchingAndFailClosedMultiSimRule() {
        // HiddenApiBypass startup helper stays pure on JVM (Build.VERSION.SDK_INT == 0).
        HostInstrumentation.ensureHiddenApiExemptions();

        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "", "SIM1", "C1", "rt-5", "g-1");
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            6, 1, 12L, ICCID_2, false, "", "SIM2", "C2", "rt-6", "g-2");
        List<CompanionStateMachine.SimSlotFact> twoSims = Arrays.asList(sim1, sim2);
        List<CompanionStateMachine.SimSlotFact> oneSim = Collections.singletonList(sim1);

        // 1. API 31+ uses api31SubId first
        List<PrivilegedBridge.PhoneAccountCandidate<String>> api31List = Arrays.asList(
            new PrivilegedBridge.PhoneAccountCandidate<>("H1", "opaque-1", 5, -1),
            new PrivilegedBridge.PhoneAccountCandidate<>("H2", "opaque-2", 6, -1));
        assertEquals("H2", PrivilegedBridge.matchPhoneAccountHandle(31, 6, twoSims, api31List));
        // On API 30, api31SubId is guarded/ignored -> fails closed when no API 29-30 match!
        assertNull("API 30 must guard tm.getSubscriptionId(h) and never match via api31SubId",
            PrivilegedBridge.matchPhoneAccountHandle(30, 6, twoSims, api31List));

        // 2a. API 29-30 reflection getSubIdForPhoneAccount match
        List<PrivilegedBridge.PhoneAccountCandidate<String>> legacyRefl = Arrays.asList(
            new PrivilegedBridge.PhoneAccountCandidate<>("REF1", "opaque-a", -1, 5),
            new PrivilegedBridge.PhoneAccountCandidate<>("REF2", "opaque-b", -1, 6));
        assertEquals("REF2", PrivilegedBridge.matchPhoneAccountHandle(29, 6, twoSims, legacyRefl));

        // 2b. Exact String.valueOf(subId) match on handle ID
        List<PrivilegedBridge.PhoneAccountCandidate<String>> idMatch = Arrays.asList(
            new PrivilegedBridge.PhoneAccountCandidate<>("ID1", "5", -1, -1),
            new PrivilegedBridge.PhoneAccountCandidate<>("ID2", "6", -1, -1));
        assertEquals("ID1", PrivilegedBridge.matchPhoneAccountHandle(30, 5, twoSims, idMatch));
        assertEquals("ID2", PrivilegedBridge.matchPhoneAccountHandle(30, 6, twoSims, idMatch));

        // 2c. Normalized ICCID match (BCD trailing F and contains canonical ICCID)
        List<PrivilegedBridge.PhoneAccountCandidate<String>> iccidMatch = Arrays.asList(
            new PrivilegedBridge.PhoneAccountCandidate<>("IC1", ICCID_1 + "F", -1, -1),
            new PrivilegedBridge.PhoneAccountCandidate<>("IC2", "icc_" + ICCID_2 + "_slot1", -1, -1));
        assertEquals("IC1", PrivilegedBridge.matchPhoneAccountHandle(30, 5, twoSims, iccidMatch));
        assertEquals("IC2", PrivilegedBridge.matchPhoneAccountHandle(30, 6, twoSims, iccidMatch));

        // 3. Fail-closed single-SIM fallback: ONLY allowed when validActiveSimCount == 1!
        List<PrivilegedBridge.PhoneAccountCandidate<String>> soleOpaque = Collections.singletonList(
            new PrivilegedBridge.PhoneAccountCandidate<>("SOLE", "opaque-single", -1, -1));
        assertEquals("Single active valid SIM may use sole PhoneAccountHandle",
            "SOLE", PrivilegedBridge.matchPhoneAccountHandle(30, 5, oneSim, soleOpaque));
        assertNull("Multi-SIM MUST NEVER fall back to sole opaque handle for wrong SIM!",
            PrivilegedBridge.matchPhoneAccountHandle(30, 5, twoSims, soleOpaque));
        assertNull("Multi-SIM MUST NEVER fall back to sole opaque handle for SIM2!",
            PrivilegedBridge.matchPhoneAccountHandle(30, 6, twoSims, soleOpaque));
    }

    @Test
    public void esimBridgeOpen6a82TransmitCloseBarrierTtlReaperAndBinderDeathCleanup() throws Exception {
        AtomicLong clock = new AtomicLong(10_000_000L);
        AtomicBoolean callActive = new AtomicBoolean(false);
        AtomicInteger barrierNotifications = new AtomicInteger();
        AtomicInteger closeCount = new AtomicInteger();
        List<String> closedHandles = new CopyOnWriteArrayList<>();
        AtomicInteger nextHandleId = new AtomicInteger(1);
        AtomicReference<String> lastTransmit = new AtomicReference<>("");

        CompanionEsimBridge.Backend fakeBackend = new CompanionEsimBridge.Backend() {
            @Override public List<CompanionEsimBridge.PhysicalSlotInfo> listPhysicalSlots() {
                return Arrays.asList(
                    new CompanionEsimBridge.PhysicalSlotInfo(0, 5, true, false, "", "Carrier1"),
                    new CompanionEsimBridge.PhysicalSlotInfo(1, -1, true, true, "89049032001001234500012345678901", "")
                );
            }
            @Override public int resolveActiveSubIdForSlot(int slotIndex) {
                return slotIndex == 0 ? 5 : -1;
            }
            @Override public CompanionEsimBridge.OpenChannelResult openChannel(
                    int slotIndex, int resolvedSubId, String aidHex, int p2) {
                if ("A0000005591010FFFFFFFF8900000100".equals(aidHex)) {
                    String h = "h-" + slotIndex + "-" + resolvedSubId + "-" + nextHandleId.getAndIncrement();
                    return CompanionEsimBridge.OpenChannelResult.ok(1, "6F108410A0000005591010FFFFFFFF89000001009000", h);
                }
                if ("A0000005591010FFFFFFFF8900000200".equals(aidHex)) {
                    return CompanionEsimBridge.OpenChannelResult.statusError(
                        CompanionEsimBridge.STATUS_NO_SUCH_ELEMENT, "aid_not_found", "");
                }
                return CompanionEsimBridge.OpenChannelResult.statusError(
                    CompanionEsimBridge.STATUS_MISSING_RESOURCE, "missing_logical_channel", "");
            }
            @Override public String transmitApdu(Object handle, int cla, int ins, int p1, int p2, int p3, String dataHex) {
                lastTransmit.set(handle + "|" + cla + "|" + ins + "|" + p1 + "|" + p2 + "|" + p3 + "|" + dataHex);
                return "BF2E045A029000";
            }
            @Override public boolean closeChannel(Object handle) {
                closeCount.incrementAndGet();
                closedHandles.add(String.valueOf(handle));
                return true;
            }
        };

        CompanionEsimBridge bridge = new CompanionEsimBridge(
            fakeBackend, clock::get, callActive::get, barrierNotifications::incrementAndGet);

        // 1. list_slots covers active SIM and blank eSIM slot (sub_id = -1)
        JSONObject slotsResp = bridge.execute(new JSONObject().put("esim_op", "list_slots"));
        assertTrue(slotsResp.getBoolean("ok"));
        org.json.JSONArray slots = slotsResp.getJSONArray("slots");
        assertEquals(2, slots.length());
        assertEquals(0, slots.getJSONObject(0).getInt("slot_index"));
        assertEquals(5, slots.getJSONObject(0).getInt("sub_id"));
        assertEquals(1, slots.getJSONObject(1).getInt("slot_index"));
        assertEquals(-1, slots.getJSONObject(1).getInt("sub_id"));
        assertTrue(slots.getJSONObject(1).getBoolean("card_present"));
        assertTrue(slots.getJSONObject(1).getBoolean("is_euicc_hint"));
        assertEquals("89049032001001234500012345678901", slots.getJSONObject(1).getString("eid_hint"));

        // 2. set_slot_barrier sets & expires automatically and triggers notifications!
        JSONObject barrierOn = bridge.execute(new JSONObject()
            .put("esim_op", "set_slot_barrier").put("slot_index", 1).put("active", true).put("ttl_ms", 135_000L));
        assertTrue(barrierOn.getBoolean("ok"));
        assertTrue(bridge.isSlotBarrierActive(1));
        assertFalse(bridge.isSlotBarrierActive(0));
        assertEquals(1, barrierNotifications.get());

        // 3. open_channel rejected with call_busy during active leased voice call!
        callActive.set(true);
        JSONObject busyOpen = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1).put("sub_id", -1)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000100").put("p2", 0));
        assertFalse(busyOpen.getBoolean("ok"));
        assertEquals("call_busy", busyOpen.getString("error_code"));
        callActive.set(false);

        // 4. STATUS_NO_SUCH_ELEMENT (3) -> 6A82 / aid_not_found; STATUS_MISSING_RESOURCE (2) -> 6A81 / missing_logical_channel!
        JSONObject notFound = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1).put("sub_id", -1)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000200").put("p2", 0));
        assertFalse(notFound.getBoolean("ok"));
        assertEquals(3, notFound.getInt("status"));
        assertEquals("6A82", notFound.getString("sw_hex"));
        assertEquals("aid_not_found", notFound.getString("error_code"));

        JSONObject noResource = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1).put("sub_id", -1)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000999").put("p2", 0));
        assertFalse(noResource.getBoolean("ok"));
        assertEquals(2, noResource.getInt("status"));
        assertEquals("6A81", noResource.getString("sw_hex"));
        assertEquals("missing_logical_channel", noResource.getString("error_code"));

        // 5. Open, transmit (including Case 1 p3=-1 and Case 3 data_hex), close!
        JSONObject opened = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1).put("sub_id", -1)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000100").put("p2", 0));
        assertTrue(opened.getBoolean("ok"));
        String token1 = opened.getString("session_token");
        assertEquals(1, opened.getInt("channel"));
        assertTrue(opened.getString("select_response_hex").endsWith("9000"));
        assertEquals(1, bridge.activeSessionCount());

        JSONObject txResp = bridge.execute(new JSONObject()
            .put("esim_op", "transmit_apdu").put("session_token", token1)
            .put("cla", 0x80).put("ins", 0xE2).put("p1", 0x91).put("p2", 0x00).put("p3", 3).put("data_hex", "BF3E00"));
        assertTrue(txResp.getBoolean("ok"));
        assertEquals("BF2E045A029000", txResp.getString("rapdu_hex"));
        assertEquals("h-1--1-1|128|226|145|0|3|BF3E00", lastTransmit.get());

        // Case 1 (p3 = -1, empty data_hex) must be accepted!
        JSONObject txCase1 = bridge.execute(new JSONObject()
            .put("esim_op", "transmit_apdu").put("session_token", token1)
            .put("cla", 0x00).put("ins", 0xC0).put("p1", 0x00).put("p2", 0x00).put("p3", -1).put("data_hex", ""));
        assertTrue(txCase1.getBoolean("ok"));

        // Re-opening on the same slot closes stale channel h-1--1-1 first!
        JSONObject opened2 = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1).put("sub_id", -1)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000100").put("p2", 0));
        assertTrue(opened2.getBoolean("ok"));
        String token2 = opened2.getString("session_token");
        assertEquals(1, closeCount.get());
        assertEquals("h-1--1-1", closedHandles.get(0));

        // Explicit close_channel closes handle and removes session
        JSONObject closed = bridge.execute(new JSONObject().put("esim_op", "close_channel").put("session_token", token2));
        assertTrue(closed.getBoolean("ok"));
        assertEquals(2, closeCount.get());
        assertEquals(0, bridge.activeSessionCount());
        JSONObject txAfterClose = bridge.execute(new JSONObject()
            .put("esim_op", "transmit_apdu").put("session_token", token2)
            .put("cla", 0x80).put("ins", 0xE2).put("p1", 0x91).put("p2", 0x00).put("p3", 0).put("data_hex", ""));
        assertFalse(txAfterClose.getBoolean("ok"));
        assertEquals("session_not_found", txAfterClose.getString("error_code"));

        // 6. 180 s idle TTL reaper closes leaked session + auto-expires barrier!
        JSONObject leaked = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 0)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000100").put("p2", 0));
        assertTrue(leaked.getBoolean("ok"));
        assertEquals(1, bridge.activeSessionCount());

        clock.addAndGet(135_000L);
        assertEquals("Session must not be reaped before 180 s idle", 0, bridge.reapExpired());
        assertFalse("135 s slot barrier must auto-expire during reapExpired", bridge.isSlotBarrierActive(1));
        assertEquals(2, barrierNotifications.get());

        clock.addAndGet(45_000L); // Total 180_000 ms idle
        assertEquals("180 s idle session MUST be reaped", 1, bridge.reapExpired());
        assertEquals(0, bridge.activeSessionCount());
        assertEquals(3, closeCount.get());

        // 7. Binder-death / client-disconnect cleanup closes ALL active channels and clears barriers!
        assertTrue(bridge.execute(new JSONObject()
            .put("esim_op", "set_slot_barrier").put("slot_index", 0).put("active", true).put("ttl_ms", 135_000L))
            .getBoolean("ok"));
        assertTrue(bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 0)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000100").put("p2", 0)).getBoolean("ok"));
        assertTrue(bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000100").put("p2", 0)).getBoolean("ok"));
        assertEquals(2, bridge.activeSessionCount());

        bridge.closeAll("app_binder_died");
        assertEquals(0, bridge.activeSessionCount());
        assertEquals("closeAll must physically close both open channels", 5, closeCount.get());
        assertFalse("closeAll must clear active slot barriers", bridge.isSlotBarrierActive(0));
        assertEquals(4, barrierNotifications.get());
    }

    @Test
    public void cvH1AsyncPlaceCallHangupAndDsdaSiblingBusyQuarantineFence() throws Exception {
        AtomicLong clock = new AtomicLong(5_000_000L);
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.updateAudioCapabilities(true, true, false);
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "C1", "android-pl-5", "pl-g11", true, false);
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            6, 1, 12L, ICCID_2, false, "+10005550522", "SIM2", "C2", "android-pl-6", "pl-g12", true, false);
        List<CompanionStateMachine.SimSlotFact> bothSims = Arrays.asList(sim1, sim2);

        java.util.Map<Integer, CompanionVoiceController.TelecomCallState> subStates = new java.util.HashMap<>();
        subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
        subStates.put(6, CompanionVoiceController.TelecomCallState.IDLE);
        AtomicReference<CompanionVoiceController.TelecomCallState> globalState =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.IDLE);
        AtomicInteger endCalls = new AtomicInteger();
        AtomicBoolean endCallClearsGlobal = new AtomicBoolean(false);
        AtomicBoolean endCallClearsSub5 = new AtomicBoolean(true);

        CompanionVoiceController vc = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return bothSims; }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 5 || subId == 6; }
            @Override public boolean isEmergencyNumber(String number) { return false; }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() { return globalState.get(); }
            @Override public CompanionVoiceController.TelecomCallState queryCallStateForSub(int subId) {
                return subStates.getOrDefault(subId, CompanionVoiceController.TelecomCallState.IDLE);
            }
            @Override public boolean hasOtherNonIdleSubscription(int excludedSubId) {
                for (java.util.Map.Entry<Integer, CompanionVoiceController.TelecomCallState> e : subStates.entrySet()) {
                    if (e.getKey() != excludedSubId && e.getValue() != CompanionVoiceController.TelecomCallState.IDLE) {
                        return true;
                    }
                }
                return false;
            }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() {}
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) {
                // Simulate async TelecomManager.placeCall(): global state transitions CONNECTING/OFFHOOK
                // while per-sub TelephonyManager state is STILL IDLE!
                globalState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean acceptRingingCall() { return true; }
            @Override public boolean endCall() {
                endCalls.incrementAndGet();
                if (endCallClearsSub5.get()) subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
                if (endCallClearsGlobal.get()) globalState.set(CompanionVoiceController.TelecomCallState.IDLE);
                return true;
            }
            @Override public void emitVoiceEvent(JSONObject event) {}
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {}
        }, sm, clock::get);
        vc.configureVoice(true);

        // 1. Async placeCall leaves per-sub 5 IDLE while global Telecom is OFFHOOK:
        //    immediate hangup / Binder death MUST call endCall() and quarantine if global stays OFFHOOK!
        JSONObject prep1 = new JSONObject().put("call_id", "c-async-1").put("operation_id", "op-async-1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc.prepareVoiceCall(prep1).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prep1.toString()).put("callee", "+10005550199")).getBoolean("accepted"));

        vc.onClientDisconnected("app_binder_died");
        assertEquals("Immediate disconnect during async placeCall MUST invoke endCall()", 1, endCalls.get());
        assertTrue("Non-idle global state after async dial hangup MUST enter quarantine", vc.isQuarantined());

        // Settle both sub5 and global to IDLE -> quarantine reconciles cleanly
        endCallClearsGlobal.set(true);
        clock.addAndGet(CompanionVoiceController.DEFAULT_PROBE_INTERVAL_MS);
        vc.evaluateWatchdogTick();
        assertEquals(2, endCalls.get());
        clock.addAndGet(CompanionVoiceController.DEFAULT_PROBE_INTERVAL_MS);
        vc.evaluateWatchdogTick();
        assertFalse(vc.isQuarantined());

        // 2. DSDA siblingBusy defer: SIM1 active OFFHOOK + sibling SIM2 becomes OFFHOOK ->
        //    hangup MUST NOT invoke global endCall() (would kill SIM2!), must enter quarantine and
        //    defer retry endCall() without consuming retries until sibling SIM2 goes IDLE!
        endCalls.set(0);
        subStates.put(5, CompanionVoiceController.TelecomCallState.IDLE);
        subStates.put(6, CompanionVoiceController.TelecomCallState.IDLE);
        globalState.set(CompanionVoiceController.TelecomCallState.IDLE);
        JSONObject prep2 = new JSONObject(prep1.toString()).put("call_id", "c-dsda-1");
        assertTrue(vc.prepareVoiceCall(prep2).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prep2.toString()).put("callee", "+10005550199")).getBoolean("accepted"));
        subStates.put(5, CompanionVoiceController.TelecomCallState.OFFHOOK);
        vc.onObservedTelecomState(5, CompanionVoiceController.TelecomCallState.OFFHOOK);

        // User answers personal SIM2 call while SIM1 leased call is still OFFHOOK
        subStates.put(6, CompanionVoiceController.TelecomCallState.OFFHOOK);
        JSONObject deferredHangup = vc.hangupVoiceCall("c-dsda-1", "remote_hangup");
        assertTrue("DSDA hangup while sibling SIM2 is OFFHOOK must enter quarantine", deferredHangup.getBoolean("ending_unknown"));
        assertTrue(vc.isQuarantined());
        assertEquals("DSDA hangup MUST NOT invoke global endCall() while sibling SIM2 is non-idle", 0, endCalls.get());

        // Probe ticks while sibling SIM2 is still busy (including past the 45 s ceiling, CV-M2)
        // MUST keep quarantine armed and MUST NOT invoke endCall() or emit false reconciliation!
        clock.addAndGet(CompanionVoiceController.DEFAULT_PROBE_INTERVAL_MS);
        vc.evaluateWatchdogTick();
        clock.addAndGet(CompanionVoiceController.DEFAULT_PROBE_INTERVAL_MS);
        vc.evaluateWatchdogTick();
        assertEquals("Quarantine ticks must NOT call endCall() while sibling SIM2 is busy", 0, endCalls.get());
        assertTrue(vc.isQuarantined());

        clock.addAndGet(CompanionVoiceController.DEFAULT_QUARANTINE_CEILING_MS);
        vc.evaluateWatchdogTick();
        assertTrue("45 s ceiling while sibling SIM2 is OFFHOOK and SIM1 is OFFHOOK must keep quarantine armed",
            vc.isQuarantined());
        assertEquals("45 s ceiling while sibling SIM2 is OFFHOOK must NOT invoke global endCall()",
            0, endCalls.get());

        // Now sibling SIM2 hangs up (IDLE) while SIM1 is still OFFHOOK -> next tick invokes endCall() and reconciles!
        subStates.put(6, CompanionVoiceController.TelecomCallState.IDLE);
        clock.addAndGet(CompanionVoiceController.DEFAULT_PROBE_INTERVAL_MS);
        vc.evaluateWatchdogTick();
        assertEquals("Once sibling SIM2 is IDLE, quarantine MUST invoke endCall() for SIM1", 1, endCalls.get());
        assertFalse("After endCall() runs at ceiling with sibling IDLE, quarantine reconciles cleanly", vc.isQuarantined());
    }

    @Test
    public void ceH1AndCeM1SlotSubMismatchBlankSlotRoutingCallBusyAndIsdrRestricted() throws Exception {
        AtomicLong clock = new AtomicLong(20_000_000L);
        AtomicBoolean busyFlag = new AtomicBoolean(false);
        AtomicInteger lastOpenedSlot = new AtomicInteger(-1);
        AtomicInteger lastOpenedSub = new AtomicInteger(-99);
        java.util.Map<Integer, Integer> liveSubBySlot = new java.util.HashMap<>();
        liveSubBySlot.put(0, 5);
        liveSubBySlot.put(1, -1); // Blank eSIM white card in slot 1

        CompanionEsimBridge bridge = new CompanionEsimBridge(new CompanionEsimBridge.Backend() {
            @Override public List<CompanionEsimBridge.PhysicalSlotInfo> listPhysicalSlots() {
                return Collections.emptyList();
            }
            @Override public int resolveActiveSubIdForSlot(int slotIndex) {
                return liveSubBySlot.getOrDefault(slotIndex, -1);
            }
            @Override public CompanionEsimBridge.OpenChannelResult openChannel(
                    int slotIndex, int resolvedSubId, String aidHex, int p2) {
                lastOpenedSlot.set(slotIndex);
                lastOpenedSub.set(resolvedSubId);
                if ("A0000005591010FFFFFFFF8900000100".equals(aidHex)) {
                    throw new SecurityException("Not allowed to open GSMA ISD-R AID");
                }
                return CompanionEsimBridge.OpenChannelResult.ok(1, "9000", "h-" + slotIndex + "-" + resolvedSubId);
            }
            @Override public String transmitApdu(Object handle, int cla, int ins, int p1, int p2, int p3, String dataHex) {
                return "9000";
            }
            @Override public boolean closeChannel(Object handle) { return true; }
        }, clock::get, busyFlag::get, null);

        // 1. CE-H1: Stale sub_id=5 (which moved to slot 0) passed for blank slot 1 -> MUST pass resolvedSubId=-1!
        JSONObject blankOpen = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1).put("sub_id", 5)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000177").put("p2", 0));
        assertTrue(blankOpen.getBoolean("ok"));
        assertEquals(1, lastOpenedSlot.get());
        assertEquals("Blank slot MUST route via ByPort/BySlot (resolvedSubId=-1), never stale sub_id=5!", -1, lastOpenedSub.get());

        // 2. CE-H1: Wrong sub_id=6 passed for slot 0 (whose live sub_id is 5) -> MUST reject slot_sub_mismatch!
        JSONObject mismatchOpen = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 0).put("sub_id", 6)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000177").put("p2", 0));
        assertFalse(mismatchOpen.getBoolean("ok"));
        assertEquals("slot_sub_mismatch", mismatchOpen.getString("error_code"));

        // 3. MED-2: SecurityException on GSMA ISD-R AID -> MUST map to error_code="isdr_restricted"!
        JSONObject isdrResp = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 1).put("sub_id", -1)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000100").put("p2", 0));
        assertFalse(isdrResp.getBoolean("ok"));
        assertEquals("isdr_restricted", isdrResp.getString("error_code"));

        // 4. CE-M1: set_slot_barrier(active=true) & open_channel MUST reject with call_busy during
        //    leased call, quarantine, or unleased native call, while set_slot_barrier(active=false) is allowed!
        busyFlag.set(true);
        JSONObject busyBarrier = bridge.execute(new JSONObject()
            .put("esim_op", "set_slot_barrier").put("slot_index", 0).put("active", true).put("ttl_ms", 135_000L));
        assertFalse(busyBarrier.getBoolean("ok"));
        assertEquals("call_busy", busyBarrier.getString("error_code"));
        assertFalse(bridge.isSlotBarrierActive(0));

        JSONObject busyOpen = bridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 0).put("sub_id", 5)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000177").put("p2", 0));
        assertFalse(busyOpen.getBoolean("ok"));
        assertEquals("call_busy", busyOpen.getString("error_code"));

        JSONObject clearBarrier = bridge.execute(new JSONObject()
            .put("esim_op", "set_slot_barrier").put("slot_index", 0).put("active", false));
        assertTrue(clearBarrier.getBoolean("ok"));

        // Per-slot unleased call check (isCallBusyForSlot) also blocks open_channel & set_slot_barrier(active=true)!
        AtomicInteger unleasedBusySub = new AtomicInteger(5);
        CompanionEsimBridge perSlotBusyBridge = new CompanionEsimBridge(new CompanionEsimBridge.Backend() {
            @Override public List<CompanionEsimBridge.PhysicalSlotInfo> listPhysicalSlots() { return Collections.emptyList(); }
            @Override public int resolveActiveSubIdForSlot(int slotIndex) { return slotIndex == 0 ? 5 : -1; }
            @Override public CompanionEsimBridge.OpenChannelResult openChannel(int slotIndex, int resolvedSubId, String aidHex, int p2) {
                return CompanionEsimBridge.OpenChannelResult.ok(1, "9000", "h-ok");
            }
            @Override public String transmitApdu(Object handle, int cla, int ins, int p1, int p2, int p3, String dataHex) { return "9000"; }
            @Override public boolean closeChannel(Object handle) { return true; }
        }, clock::get, new CompanionEsimBridge.CallBusyChecker() {
            @Override public boolean hasActiveLeasedCall() { return false; }
            @Override public boolean isCallBusyForSlot(int slotIndex, int subId) {
                return subId > 0 && subId == unleasedBusySub.get();
            }
        }, null);
        assertEquals("call_busy", perSlotBusyBridge.execute(new JSONObject()
            .put("esim_op", "set_slot_barrier").put("slot_index", 0).put("active", true).put("ttl_ms", 135_000L))
            .getString("error_code"));
        assertEquals("call_busy", perSlotBusyBridge.execute(new JSONObject()
            .put("esim_op", "open_channel").put("slot_index", 0)
            .put("aid_hex", "A0000005591010FFFFFFFF8900000177").put("p2", 0))
            .getString("error_code"));
    }

    @Test
    public void cvL1IncomingCallerEnrichmentSucceedsWhileLeaseIsPrepared() throws Exception {
        assertTrue("HiddenApiBypass helper stays pure and true on JVM", HostInstrumentation.ensureHiddenApiExemptions());
        assertTrue(HostInstrumentation.isHiddenApiExempted());

        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.updateAudioCapabilities(true, true, false);
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "C1", "android-pl-5", "pl-g11", true, false);
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            6, 1, 12L, ICCID_2, false, "+10005550522", "SIM2", "C2", "android-pl-6", "pl-g12", true, false);
        List<CompanionStateMachine.SimSlotFact> bothSims = Arrays.asList(sim1, sim2);
        sm.onTelephonyProbed(bothSims);

        AtomicReference<CompanionVoiceController.TelecomCallState> sim1State =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.RINGING);
        CompanionVoiceController vc = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() { return bothSims; }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 5 || subId == 6; }
            @Override public boolean isEmergencyNumber(String number) { return false; }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() { return sim1State.get(); }
            @Override public CompanionVoiceController.TelecomCallState queryCallStateForSub(int subId) {
                return subId == 5 ? sim1State.get() : CompanionVoiceController.TelecomCallState.IDLE;
            }
            @Override public boolean hasOtherNonIdleSubscription(int excludedSubId) { return false; }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() {}
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) { return true; }
            @Override public boolean acceptRingingCall() {
                sim1State.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean endCall() { return true; }
            @Override public void emitVoiceEvent(JSONObject event) {}
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {}
        }, sm, () -> 30_000_000L);
        vc.configureVoice(true);

        // 1. Broadcast #1 arrives with empty caller number -> creates pending incoming call on SIM1.
        JSONObject ev1 = PrivilegedBridge.processIncomingRinging(
            vc, 5, "", () -> bothSims, () -> sm.snapshot().voiceReady,
            sub -> sub == 5 ? sim1State.get() : CompanionVoiceController.TelecomCallState.IDLE,
            30_000_000L);
        assertNotNull(ev1);
        assertEquals("", ev1.getString("caller"));
        String callId = ev1.getString("call_id");
        String inId = ev1.getString("incoming_event_id");

        // 2. Core calls prepareVoiceCall BEFORE Broadcast #2 arrives -> hasActiveLeasedCall() is now true (PREPARED)!
        JSONObject prepReq = new JSONObject().put("call_id", callId).put("operation_id", "op-prep-enrich")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc.prepareVoiceCall(prepReq).getBoolean("accepted"));
        assertTrue(vc.hasActiveLeasedCall());

        // 3. Broadcast #2 arrives with caller phone number while lease is PREPARED -> MUST enrich caller!
        JSONObject ev2 = PrivilegedBridge.processIncomingRinging(
            vc, 5, "+10005550199", () -> bothSims, () -> sm.snapshot().voiceReady,
            sub -> sub == 5 ? sim1State.get() : CompanionVoiceController.TelecomCallState.IDLE,
            30_000_100L);
        assertNotNull("Broadcast #2 MUST enrich pending incoming caller even after prepareVoiceCall!", ev2);
        assertEquals(callId, ev2.getString("call_id"));
        assertEquals(inId, ev2.getString("incoming_event_id"));
        assertEquals("+10005550199", ev2.getString("caller"));

        // 4. After answer clears pending incoming, active lease still suppresses duplicate incoming events.
        assertTrue(vc.answerVoiceCall(new JSONObject(prepReq.toString()).put("incoming_event_id", inId)).getBoolean("accepted"));
        assertNull(PrivilegedBridge.processIncomingRinging(
            vc, 5, "+10005550199", () -> bothSims, () -> sm.snapshot().voiceReady,
            sub -> sub == 5 ? CompanionVoiceController.TelecomCallState.RINGING : CompanionVoiceController.TelecomCallState.IDLE,
            30_000_200L));
    }

    @Test
    public void adbHintStripsNoRestartFlagBelowApi31AndPreservesOnApi31Plus() {
        String rawEn = "Run over ADB on this spare hosting phone:\n"
            + "adb shell am startservice -n com.lovitus.mddagent.phonelink/.PrivilegeAnchor\n"
            + "adb shell am instrument --no-restart -w com.lovitus.mddagent.phonelink/.HostInstrumentation";
        String expectedLegacyEn = "Run over ADB on this spare hosting phone:\n"
            + "adb shell am startservice -n com.lovitus.mddagent.phonelink/.PrivilegeAnchor\n"
            + "adb shell am instrument -w com.lovitus.mddagent.phonelink/.HostInstrumentation";

        assertEquals(expectedLegacyEn, CompanionStatusActivity.formatAdbHintForSdk(rawEn, 29));
        assertEquals(expectedLegacyEn, CompanionStatusActivity.formatAdbHintForSdk(rawEn, 30));
        assertFalse(CompanionStatusActivity.formatAdbHintForSdk(rawEn, 30).contains("--no-restart"));

        assertEquals(rawEn, CompanionStatusActivity.formatAdbHintForSdk(rawEn, 31));
        assertEquals(rawEn, CompanionStatusActivity.formatAdbHintForSdk(rawEn, 36));
        assertTrue(CompanionStatusActivity.formatAdbHintForSdk(rawEn, 31).contains("--no-restart"));

        String rawZh = "请在此备用托管手机上通过 ADB 执行：\n"
            + "adb shell am startservice -n com.lovitus.mddagent.phonelink/.PrivilegeAnchor\n"
            + "adb shell am instrument --no-restart -w com.lovitus.mddagent.phonelink/.HostInstrumentation";
        assertFalse(CompanionStatusActivity.formatAdbHintForSdk(rawZh, 30).contains("--no-restart"));
        assertTrue(CompanionStatusActivity.formatAdbHintForSdk(rawZh, 30)
            .contains("adb shell am instrument -w com.lovitus.mddagent.phonelink/.HostInstrumentation"));
        assertEquals(rawZh, CompanionStatusActivity.formatAdbHintForSdk(rawZh, 31));

        assertEquals("", CompanionStatusActivity.formatAdbHintForSdk(null, 30));
        assertEquals("", CompanionStatusActivity.formatAdbHintForSdk(null, 31));
    }

    @Test
    public void audioPolicyRouteRejectsOutputFlagsZeroEvenWithClientIncallMusicFlag() {
        String android11VoiceTx = ""
            + "- Output 61 dump:\n"
            + " Flags 00000000\n"
            + " Devices: {type:0x10000,@:}\n"
            + " AudioTrack Clients:\n"
            + "  Client 1:\n"
            + "   - Port Id: 88\n"
            + "   - Session Id: 2041\n"
            + "   - Stream: 3 flags: 00010000\n"
            + "   - State: Active\n"
            + " AudioTrack active\n";

        AudioPolicyRoute voiceTxRoute = AudioPolicyRoute.find(android11VoiceTx, 2041);
        assertEquals(61, voiceTxRoute.output);
        assertFalse("Output header Flags 00000000 (voice_tx) MUST NOT pass injectable() even with client flag 00010000",
            voiceTxRoute.injectable());
        assertTrue(voiceTxRoute.active);
        assertTrue(voiceTxRoute.telephony);
        assertFalse(voiceTxRoute.incallMusic);

        String realIncallHeader = android11VoiceTx.replace("Flags 00000000", "Flags 00010000");
        AudioPolicyRoute realIncallRoute = AudioPolicyRoute.find(realIncallHeader, 2041);
        assertTrue("Output header Flags 00010000 + TELEPHONY_TX + Active must be injectable",
            realIncallRoute.injectable());

        String inactiveTx = realIncallHeader.replace("- State: Active", "- State: Inactive");
        AudioPolicyRoute inactiveRoute = AudioPolicyRoute.find(inactiveTx, 2041);
        assertFalse("Inactive AudioTrack client must NOT be injectable", inactiveRoute.injectable());
        assertFalse(inactiveRoute.active);

        String nonTelephonyTx = realIncallHeader.replace("Devices: {type:0x10000,@:}", "Devices: {type:0x2,@:}");
        AudioPolicyRoute nonTelRoute = AudioPolicyRoute.find(nonTelephonyTx, 2041);
        assertFalse("Non-TELEPHONY_TX device must NOT be injectable", nonTelRoute.injectable());
        assertFalse(nonTelRoute.telephony);

        // CA-L1: malformed >16-hex-digit output header flags must fail closed without throwing NumberFormatException.
        String malformedHeaderFlags = realIncallHeader.replace("Flags 00010000", "Flags 11112222333344445555");
        AudioPolicyRoute badHeaderRoute = AudioPolicyRoute.find(malformedHeaderFlags, 2041);
        assertFalse("Malformed >16-hex-digit output header flags must fail closed without throwing", badHeaderRoute.injectable());
    }

    @Test
    public void asyncPolicyPollerNeverBlocksPlaybackTicksDuringSlow250msDumpsys() throws Exception {
        String android12IncallTx = ""
            + "- Output 61 dump:\n"
            + " Flags 00010000\n"
            + " Devices: {type:0x10000,@:}\n"
            + " AudioTrack Clients:\n"
            + "  Client 1:\n"
            + "   - Session Id: 2041\n"
            + "   - State: Active\n"
            + " AudioTrack active\n";

        AtomicInteger dumpInvocations = new AtomicInteger();
        CompanionCallAudio.AsyncPolicyPoller poller = new CompanionCallAudio.AsyncPolicyPoller(() -> {
            dumpInvocations.incrementAndGet();
            try { Thread.sleep(250L); } catch (InterruptedException ignored) {}
            return android12IncallTx;
        });

        int ticksDuringDump = 0;
        boolean verified = false;
        long startMs = System.currentTimeMillis();
        long deadlineMs = startMs + 2_000L;
        while (!verified && System.currentTimeMillis() < deadlineMs) {
            long tickStart = System.currentTimeMillis();
            verified = poller.poll(tickStart, 2041);
            long tickElapsed = System.currentTimeMillis() - tickStart;
            assertTrue("AsyncPolicyPoller.poll() must never block caller ticks (took " + tickElapsed + " ms)",
                tickElapsed < 50L);
            if (!verified) {
                ticksDuringDump++;
                Thread.sleep(10L);
            }
        }

        assertTrue("Slow 250 ms dumpsys must still verify cleanly once background probe completes", verified);
        assertEquals("At most 1 background probe thread may run for an in-flight dumpsys", 1, dumpInvocations.get());
        assertTrue("Caller loop must execute >= 10 non-blocking 10 ms silence-top-up ticks during 250 ms dumpsys (ran "
            + ticksDuringDump + ")", ticksDuringDump >= 10);
    }

    @Test
    public void bug1MultiContenderPrepareRefCountAndActiveCallProtectionAgainstLoserStopMedia() throws Exception {
        AtomicLong clock = new AtomicLong(40_000_000L);
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.updateAudioCapabilities(true, true, false);
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "C1", "android-pl-5", "pl-g11", true, false);
        AtomicReference<CompanionVoiceController.TelecomCallState> callState =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.RINGING);
        AtomicInteger startAudioCalls = new AtomicInteger();
        AtomicInteger stopAudioCalls = new AtomicInteger();
        AtomicInteger endCalls = new AtomicInteger();

        CompanionVoiceController vc = new CompanionVoiceController(new CompanionVoiceController.VoiceBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() {
                return Collections.singletonList(sim1);
            }
            @Override public boolean hasPhoneAccountHandle(int subId) { return subId == 5; }
            @Override public boolean isEmergencyNumber(String number) { return false; }
            @Override public CompanionVoiceController.TelecomCallState queryCallState() { return callState.get(); }
            @Override public CompanionVoiceController.TelecomCallState queryCallStateForSub(int subId) { return callState.get(); }
            @Override public boolean hasOtherNonIdleSubscription(int excludedSubId) { return false; }
            @Override public boolean hasHeldOrWaitingOrConcurrentCall() { return false; }
            @Override public CompanionVoiceController.AudioStartResult startCallAudio(String callId) {
                startAudioCalls.incrementAndGet();
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() { stopAudioCalls.incrementAndGet(); }
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) { return true; }
            @Override public boolean acceptRingingCall() {
                callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean endCall() {
                endCalls.incrementAndGet();
                callState.set(CompanionVoiceController.TelecomCallState.IDLE);
                return true;
            }
            @Override public void emitVoiceEvent(JSONObject event) {}
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {}
        }, sm, clock::get);
        vc.configureVoice(true);
        vc.recordIncomingRinging("pl-race-1", "in-race-1", 5, ICCID_1, "+10005550199");

        JSONObject prepB1 = new JSONObject().put("call_id", "pl-race-1").put("operation_id", "op-b1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        JSONObject prepB2 = new JSONObject().put("call_id", "pl-race-1").put("operation_id", "op-b2")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 20);

        // 1. Duplicate prepareVoiceCall for same unactive callId reuses audio idempotently (startCallAudio == 1)!
        assertTrue(vc.prepareVoiceCall(prepB1).getBoolean("accepted"));
        assertTrue(vc.prepareVoiceCall(prepB2).getBoolean("accepted"));
        assertEquals("Second contender prepare for same callId MUST reuse audio without restarting!", 1, startAudioCalls.get());
        assertEquals(0, stopAudioCalls.get());

        // 2. PV-1: media_stopped while !active tears down prepared lease & stops audio immediately (no 45 s call_busy leak)!
        JSONObject stopPre = vc.hangupVoiceCall("pl-race-1", "media_stopped");
        assertTrue(stopPre.getBoolean("accepted"));
        assertEquals("stopped", stopPre.getString("call_phase"));
        assertEquals("media_stopped while !active must immediately stop prepared audio", 1, stopAudioCalls.get());
        assertEquals("media_stopped while !active must never call telecom.endCall()", 0, endCalls.get());
        assertFalse("Prepared lease must be freed immediately so subsequent calls never hit 45 s call_busy",
            vc.hasActiveLeasedCall());

        // Re-prepare B1 & B2 -> B1 answers and wins -> call becomes active!
        assertTrue(vc.prepareVoiceCall(prepB1).getBoolean("accepted"));
        assertTrue(vc.prepareVoiceCall(prepB2).getBoolean("accepted"));
        assertEquals(2, startAudioCalls.get());
        assertTrue(vc.answerVoiceCall(new JSONObject(prepB1.toString()).put("incoming_event_id", "in-race-1")).getBoolean("accepted"));

        // 3. Loser B2's late stop_media / fallback_wss / terminate MUST NOT stop audio or call endCall() on Winner B1!
        for (String cleanupReason : new String[]{"media_stopped", "fallback_wss", "terminate"}) {
            JSONObject loserStop = vc.hangupVoiceCall("pl-race-1", cleanupReason);
            assertTrue(loserStop.getBoolean("accepted"));
            assertEquals("active", loserStop.getString("call_phase"));
            assertEquals("Loser " + cleanupReason + " MUST NOT stop active call audio", 1, stopAudioCalls.get());
            assertEquals("Loser " + cleanupReason + " MUST NOT invoke telecom.endCall()", 0, endCalls.get());
            assertTrue(vc.hasActiveLeasedCall());
        }

        // 4. Genuine remote_hangup still hangs up the active call cleanly!
        JSONObject realHangup = vc.hangupVoiceCall("pl-race-1", "remote_hangup");
        assertTrue(realHangup.getBoolean("accepted"));
        assertEquals("ended", realHangup.getString("call_phase"));
        assertEquals(2, stopAudioCalls.get());
        assertEquals(1, endCalls.get());
        assertFalse(vc.hasActiveLeasedCall());

        // 5. Prepare TTL expiry cleans up even after idempotent duplicate prepare!
        callState.set(CompanionVoiceController.TelecomCallState.RINGING);
        assertTrue(vc.prepareVoiceCall(prepB1).getBoolean("accepted"));
        assertTrue(vc.prepareVoiceCall(prepB2).getBoolean("accepted"));
        clock.addAndGet(CompanionVoiceController.DEFAULT_PREPARE_TTL_MS);
        vc.evaluateWatchdogTick();
        assertFalse("Prepare TTL expiry must clear prepared lease", vc.hasActiveLeasedCall());
        assertEquals(3, stopAudioCalls.get());
        assertEquals("Prepare TTL expiry must never call endCall()", 1, endCalls.get());
    }

    @Test
    public void hasIncallMusicProfileVerifiesTelephonyTxRouteOnAndroid11VsAndroid13() {
        // Real Android 11 (142) dump: incall_music output exists, but Sink: Telephony Tx ONLY routes voice_tx!
        String android11NoIncallRoute = ""
            + "Output profiles:\n"
            + "  - output 10 (incall_music): flags: 0x10001 (AUDIO_OUTPUT_FLAG_DIRECT|AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
            + "Routes:\n"
            + "  Route 14:\n"
            + "   - Type: Mix\n"
            + "   - Sink: Telephony Tx\n"
            + "   - Sources: voice_tx\n"
            + "  Route 15:\n"
            + "   - Type: Mix\n"
            + "   - Sink: Speaker\n"
            + "   - Sources: primary output, incall_music\n";
        assertFalse("Android 11 Telephony Tx with only voice_tx MUST report hasIncallMusicProfile=false",
            PrivilegedBridge.hasIncallMusicProfile(android11NoIncallRoute));

        // Real Android 13 (102) dump: Mix; Sink: "Telephony Tx" routes both "voice_tx" and "incall_music_uplink"!
        String android13WithIncallRoute = ""
            + "Outputs:\n"
            + "  1. Port ID: 14; I/O handle: 69; Latency: 20; 0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
            + "Routes:\n"
            + "  - Mix; Sink: \"Telephony Tx\"\n"
            + "    Sources: \"voice_tx\", \"incall_music_uplink\"\n"
            + "  - Mix; Sink: \"Speaker\"\n"
            + "    Sources: \"primary output\"\n";
        assertTrue("Android 13 Telephony Tx with incall_music_uplink MUST report hasIncallMusicProfile=true",
            PrivilegedBridge.hasIncallMusicProfile(android13WithIncallRoute));

        // Variant with space-separated "incall music"
        String spaceIncallRoute = android13WithIncallRoute.replace("incall_music_uplink", "incall music");
        assertTrue("Telephony Tx with space-separated 'incall music' must report true",
            PrivilegedBridge.hasIncallMusicProfile(spaceIncallRoute));

        // Following "N. Mux; Sink:" entry MUST act as a route boundary so its Sources cannot bleed into Telephony Tx!
        String muxFollowingNoIncall = ""
            + "Outputs:\n"
            + "  1. Port ID: 14; I/O handle: 69; Latency: 20; 0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
            + "Routes:\n"
            + "  14. Mix; Sink: \"Telephony Tx\"\n"
            + "      Sources: \"voice_tx\"\n"
            + "  15. Mux; Sink: \"Speaker\"\n"
            + "      Sources: \"incall_music_uplink\"\n";
        assertFalse("Following Mux; route entry MUST bound Telephony Tx Sources block",
            PrivilegedBridge.hasIncallMusicProfile(muxFollowingNoIncall));
    }

    @Test
    public void bug2EffectiveSmsTimestampAlignsDateSentWithPdu() {
        long now = 1_700_000_500_000L;
        long dateMs = 1_700_000_120_000L;
        long dateSentNear = 1_700_000_115_000L; // 5 s earlier (within 600 s)
        assertEquals(dateSentNear, PrivilegedBridge.resolveEffectiveSmsTimestampMs(dateMs, dateSentNear, now));

        long dateSentBoundary = dateMs - 600_000L; // exact 600 s boundary
        assertEquals(dateSentBoundary, PrivilegedBridge.resolveEffectiveSmsTimestampMs(dateMs, dateSentBoundary, now));

        long dateSentSkewed = dateMs - 600_001L; // > 600 s skew -> fall back to dateMs
        assertEquals(dateMs, PrivilegedBridge.resolveEffectiveSmsTimestampMs(dateMs, dateSentSkewed, now));

        assertEquals(dateMs, PrivilegedBridge.resolveEffectiveSmsTimestampMs(dateMs, 0L, now));
        assertEquals(now, PrivilegedBridge.resolveEffectiveSmsTimestampMs(0L, 0L, now));
    }

    @Test
    public void finding3ResolveMultipartSentOutcomeAndSmsControllerFailureKind() throws Exception {
        // 1. All parts RESULT_OK -> submitted
        CompanionSmsController.DispatchOutcome allOk = PrivilegedBridge.resolveMultipartSentOutcome(
            2, new int[]{android.app.Activity.RESULT_OK, android.app.Activity.RESULT_OK}, true);
        assertTrue(allOk.accepted);
        assertEquals(2, allOk.partsTotal);
        assertEquals(2, allOk.partsSubmitted);
        assertFalse(allOk.partialFailure);
        assertFalse(allOk.possiblyDispatched);
        assertEquals("submitted", allOk.deliveryState);
        assertEquals("", allOk.errorCode);

        // 2. All parts failed (positive & negative error codes) -> failed, possiblyDispatched=false
        CompanionSmsController.DispatchOutcome allFailPos = PrivilegedBridge.resolveMultipartSentOutcome(
            2, new int[]{4, 1}, true);
        assertFalse(allFailPos.accepted);
        assertEquals(0, allFailPos.partsSubmitted);
        assertFalse(allFailPos.possiblyDispatched);
        assertEquals("failed", allFailPos.deliveryState);
        assertEquals("sms_sent_failed_4", allFailPos.errorCode);

        CompanionSmsController.DispatchOutcome allFailNeg = PrivilegedBridge.resolveMultipartSentOutcome(
            1, new int[]{-5}, true);
        assertFalse(allFailNeg.accepted);
        assertEquals("sms_sent_failed_neg5", allFailNeg.errorCode);
        assertFalse(allFailNeg.possiblyDispatched);

        // 3. Partial success (1 OK + 1 fail; and 1 OK + 1 timeout) -> delivery_unknown, partialFailure=true
        CompanionSmsController.DispatchOutcome partialFail = PrivilegedBridge.resolveMultipartSentOutcome(
            2, new int[]{android.app.Activity.RESULT_OK, 1}, true);
        assertFalse(partialFail.accepted);
        assertEquals(1, partialFail.partsSubmitted);
        assertTrue(partialFail.partialFailure);
        assertTrue(partialFail.possiblyDispatched);
        assertEquals("delivery_unknown", partialFail.deliveryState);
        assertEquals("sms_multipart_partial_failure", partialFail.errorCode);

        CompanionSmsController.DispatchOutcome partialTimeout = PrivilegedBridge.resolveMultipartSentOutcome(
            2, new int[]{android.app.Activity.RESULT_OK, Integer.MIN_VALUE}, false);
        assertFalse(partialTimeout.accepted);
        assertEquals(1, partialTimeout.partsSubmitted);
        assertTrue(partialTimeout.partialFailure);
        assertTrue(partialTimeout.possiblyDispatched);
        assertEquals("delivery_unknown", partialTimeout.deliveryState);
        assertEquals("sms_sent_ack_timeout", partialTimeout.errorCode);

        // 4. Timeout with 0 OK parts -> delivery_unknown, sms_sent_ack_timeout, possiblyDispatched=true
        CompanionSmsController.DispatchOutcome zeroOkTimeout = PrivilegedBridge.resolveMultipartSentOutcome(
            2, new int[]{Integer.MIN_VALUE, Integer.MIN_VALUE}, false);
        assertFalse(zeroOkTimeout.accepted);
        assertEquals(0, zeroOkTimeout.partsSubmitted);
        assertFalse(zeroOkTimeout.partialFailure);
        assertTrue(zeroOkTimeout.possiblyDispatched);
        assertEquals("delivery_unknown", zeroOkTimeout.deliveryState);
        assertEquals("sms_sent_ack_timeout", zeroOkTimeout.errorCode);

        // 5. CompanionSmsController.sendSms populates failure_kind="failed" vs "transport" on !accepted!
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier", "android-pl-5", "pl-g11");
        AtomicReference<CompanionSmsController.DispatchOutcome> nextOutcome = new AtomicReference<>(allFailPos);
        CompanionSmsController ctrl = new CompanionSmsController(new CompanionSmsController.SmsBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() {
                return Collections.singletonList(sim1);
            }
            @Override public CompanionSmsController.DispatchOutcome dispatchMultipartSms(
                    int subId, String opId, String recipient, String body) {
                return nextOutcome.get();
            }
        }, () -> 50_000_000L);

        JSONObject failResp = ctrl.sendSms(new JSONObject().put("operation_id", "op-f-1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L)
            .put("recipient", "+10005550199").put("body", "hello"));
        assertFalse(failResp.getBoolean("accepted"));
        assertEquals("failed", failResp.getString("failure_kind"));
        assertEquals("failed", failResp.getString("delivery_state"));
        assertEquals("sms_sent_failed_4", failResp.getString("error_code"));

        nextOutcome.set(zeroOkTimeout);
        JSONObject timeoutResp = ctrl.sendSms(new JSONObject().put("operation_id", "op-f-2")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L)
            .put("recipient", "+10005550199").put("body", "hello"));
        assertFalse(timeoutResp.getBoolean("accepted"));
        assertEquals("transport", timeoutResp.getString("failure_kind"));
        assertEquals("delivery_unknown", timeoutResp.getString("delivery_state"));
        assertEquals("sms_sent_ack_timeout", timeoutResp.getString("error_code"));
    }

    @Test
    public void sms1SendSmsDoesNotBlockWatchdogPurgeExpiredAndRejectsConcurrentDuplicateOpId() throws Exception {
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "Carrier", "android-pl-5", "pl-g11");
        java.util.concurrent.CountDownLatch enteredDispatch = new java.util.concurrent.CountDownLatch(1);
        java.util.concurrent.CountDownLatch releaseDispatch = new java.util.concurrent.CountDownLatch(1);
        AtomicInteger dispatchCalls = new AtomicInteger();
        AtomicInteger cleanupCalls = new AtomicInteger();

        CompanionSmsController ctrl = new CompanionSmsController(new CompanionSmsController.SmsBackend() {
            @Override public List<CompanionStateMachine.SimSlotFact> activeSubscriptions() {
                return Collections.singletonList(sim1);
            }
            @Override public CompanionSmsController.DispatchOutcome dispatchMultipartSms(
                    int subId, String opId, String recipient, String body) {
                dispatchCalls.incrementAndGet();
                enteredDispatch.countDown();
                try { releaseDispatch.await(5, java.util.concurrent.TimeUnit.SECONDS); }
                catch (InterruptedException ignored) {}
                return new CompanionSmsController.DispatchOutcome(true, 1, 1, false, false, "submitted", "", "");
            }
            @Override public void cleanupExpiredReceivers(long nowMs) {
                cleanupCalls.incrementAndGet();
            }
        }, () -> 60_000_000L);

        JSONObject req = new JSONObject().put("operation_id", "op-inflight-1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L)
            .put("recipient", "+10005550199").put("body", "slow ack");

        AtomicReference<JSONObject> firstResult = new AtomicReference<>();
        Thread sender = new Thread(() -> firstResult.set(ctrl.sendSms(req)), "test-sms-sender");
        sender.start();
        assertTrue("Sender thread must enter dispatchMultipartSms",
            enteredDispatch.await(2, java.util.concurrent.TimeUnit.SECONDS));

        // 1. Watchdog purgeExpired() MUST complete immediately while sendSms is blocked in dispatchMultipartSms!
        long t0 = System.currentTimeMillis();
        ctrl.purgeExpired();
        long elapsedMs = System.currentTimeMillis() - t0;
        assertTrue("purgeExpired() must NOT stall behind in-flight sendSms (took " + elapsedMs + " ms)",
            elapsedMs < 200L);
        assertTrue(cleanupCalls.get() >= 1);

        // 2. Concurrent duplicate opId with same payload gets operation_in_progress without double-dispatch!
        JSONObject dupResp = ctrl.sendSms(req);
        assertFalse(dupResp.getBoolean("accepted"));
        assertEquals("conflict", dupResp.getString("failure_kind"));
        assertEquals("operation_in_progress", dupResp.getString("error_code"));
        assertEquals("Concurrent duplicate opId must NOT invoke dispatchMultipartSms twice", 1, dispatchCalls.get());

        // 3. Concurrent duplicate opId with different payload gets operation_id_reused!
        JSONObject reuseResp = ctrl.sendSms(new JSONObject(req.toString()).put("body", "tampered"));
        assertFalse(reuseResp.getBoolean("accepted"));
        assertEquals("operation_id_reused", reuseResp.getString("error_code"));
        assertEquals(1, dispatchCalls.get());

        // 4. Release first send -> completes cleanly and caches result for subsequent idempotent retry!
        releaseDispatch.countDown();
        sender.join(2_000L);
        assertNotNull(firstResult.get());
        assertTrue(firstResult.get().getBoolean("accepted"));
        assertEquals("submitted", firstResult.get().getString("delivery_state"));

        JSONObject replayResp = ctrl.sendSms(req);
        assertTrue(replayResp.getBoolean("accepted"));
        assertEquals("Cached replay after completion must still have 1 dispatch", 1, dispatchCalls.get());
    }
}
