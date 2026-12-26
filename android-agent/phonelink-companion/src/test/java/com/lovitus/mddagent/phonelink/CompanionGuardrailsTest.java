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

        // Dual SIM disables dedicated single-SIM voice while keeping SMS_READY!
        CompanionStateMachine.SimSlotFact sim2 = new CompanionStateMachine.SimSlotFact(
            2, 1, 2L, ICCID_2, false, "+10005550522", "SIM2", "Carrier2", "android-pl-2", "pl-g2");
        sm.onTelephonyProbed(Arrays.asList(sim1, sim2));
        CompanionStateMachine.Snapshot dualSim = sm.snapshot();
        assertEquals(CompanionStateMachine.State.SMS_READY, dualSim.state);
        assertTrue(dualSim.smsReady);
        assertFalse(dualSim.voiceReady);
        assertEquals("multi_sim_voice_not_supported", dualSim.voiceBlockingReason);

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

        // Enable dedicated single-SIM voice, but fail if >1 active SIM!
        vc.configureVoice(true);
        sims.set(Arrays.asList(sim1, sim2));
        assertEquals("multi_sim_voice_not_supported", vc.prepareVoiceCall(prepReq).getString("error_code"));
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
    }
}
