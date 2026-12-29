package com.lovitus.mddagent.phonelink;

import android.media.AudioAttributes;
import android.media.AudioDeviceInfo;
import android.media.AudioFormat;
import android.media.AudioManager;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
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
 * JVM unit tests for R4 ordered {@link UplinkAudioStrategy} selection, passive startup inspection,
 * dual-SIM {@code TYPE_TELEPHONY} enumeration, mono/direct buffer sizing, {@link AudioPolicyRoute}
 * verification, {@link CompanionCallAudio} {@code MODE_IN_CALL} fallback, and mid-call route-hijack
 * terminal teardown.
 */
public class UplinkAudioStrategyTest {

    private static final String ICCID_1 = "8944110000000005111";
    private static final String ICCID_2 = "8944110000000005222";

    private static final String RENOIR_XML = ""
        + "<audioPolicyConfiguration version=\"7.0\">\n"
        + "  <modules>\n"
        + "    <module name=\"primary\">\n"
        + "      <mixPorts>\n"
        + "        <mixPort name=\"incall_music_uplink\" role=\"source\" flags=\"AUDIO_OUTPUT_FLAG_INCALL_MUSIC\">\n"
        + "          <profile name=\"\" format=\"AUDIO_FORMAT_PCM_16_BIT\" samplingRates=\"8000,16000,48000\" channelMasks=\"AUDIO_CHANNEL_OUT_STEREO\"/>\n"
        + "        </mixPort>\n"
        + "      </mixPorts>\n"
        + "      <routes>\n"
        + "        <route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx,incall_music_uplink\"/>\n"
        + "      </routes>\n"
        + "    </module>\n"
        + "  </modules>\n"
        + "</audioPolicyConfiguration>\n";

    private static final String RENOIR_DUMP = ""
        + "Outputs:\n"
        + "  1. Port ID: 14; I/O handle: 69; Latency: 20; 0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
        + "     Devices: AUDIO_DEVICE_OUT_TELEPHONY_TX\n"
        + "     AudioTrack clients (1):\n"
        + "     1. Port ID: 18; Session ID: 701; State: Active\n"
        + "Routes:\n"
        + "  - Mix; Sink: \"Telephony Tx\"\n"
        + "    Sources: \"voice_tx\", \"incall_music_uplink\"\n";

    private static final String POLARIS_XML = ""
        + "<audioPolicyConfiguration version=\"1.0\">\n"
        + "  <modules>\n"
        + "    <module name=\"primary\">\n"
        + "      <mixPorts>\n"
        + "        <mixPort name=\"incall_music\" role=\"source\" flags=\"AUDIO_OUTPUT_FLAG_DIRECT|AUDIO_OUTPUT_FLAG_INCALL_MUSIC\">\n"
        + "          <profile name=\"\" format=\"AUDIO_FORMAT_PCM_16_BIT\" samplingRates=\"8000,16000\" channelMasks=\"AUDIO_CHANNEL_OUT_MONO\"/>\n"
        + "        </mixPort>\n"
        + "      </mixPorts>\n"
        + "      <routes>\n"
        + "        <route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx\"/>\n"
        + "      </routes>\n"
        + "    </module>\n"
        + "  </modules>\n"
        + "</audioPolicyConfiguration>\n";

    private static final String POLARIS_DUMP = ""
        + "Output profiles:\n"
        + "  - output 10 (incall_music): flags: 0x10001 (AUDIO_OUTPUT_FLAG_DIRECT|AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
        + "    Channel masks: AUDIO_CHANNEL_OUT_MONO\n"
        + "Routes:\n"
        + "  Route 14:\n"
        + "   - Type: Mix\n"
        + "   - Sink: Telephony Tx\n"
        + "   - Sources: voice_tx\n"
        + "  Route 15:\n"
        + "   - Type: Mix\n"
        + "   - Sink: Speaker\n"
        + "   - Sources: primary output, incall_music\n";

    private static final String MONO_DIRECT_ROUTED_XML = ""
        + "<audioPolicyConfiguration version=\"1.0\">\n"
        + "  <modules>\n"
        + "    <module name=\"primary\">\n"
        + "      <mixPorts>\n"
        + "        <mixPort name=\"incall_music\" role=\"source\" flags=\"AUDIO_OUTPUT_FLAG_DIRECT|AUDIO_OUTPUT_FLAG_INCALL_MUSIC\" channelMasks=\"AUDIO_CHANNEL_OUT_MONO\"/>\n"
        + "      </mixPorts>\n"
        + "      <routes>\n"
        + "        <route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx,incall_music\"/>\n"
        + "      </routes>\n"
        + "    </module>\n"
        + "  </modules>\n"
        + "</audioPolicyConfiguration>\n";

    @Test
    public void renoirBaselineImmediatelySelectsStereoMediaWithZeroFallback() {
        List<UplinkAudioStrategy.TelephonyDeviceDesc> devs = Collections.singletonList(
            new UplinkAudioStrategy.TelephonyDeviceDesc(12, ""));
        UplinkAudioStrategy.StartupProbeResult res =
            UplinkAudioStrategy.probePassiveStartup(devs, RENOIR_DUMP, RENOIR_XML);

        assertTrue("renoir baseline must be uplinkReady", res.uplinkReady);
        assertEquals(UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA, res.selectedStrategy);
        assertEquals("Working baseline must stop immediately after strategy 1", 1, res.probes.size());
        assertEquals(UplinkAudioStrategy.STATUS_READY, res.probes.get(0).status);

        AudioPolicyRoute route = AudioPolicyRoute.find(RENOIR_DUMP, 701);
        assertTrue(route.injectable());
        assertTrue(route.supportsStrategy(UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA));
    }

    @Test
    public void polarisDualSimFailsClosedToSmsOnlyAndEmitsStructuredProbes() throws Exception {
        List<UplinkAudioStrategy.TelephonyDeviceDesc> sharedTx = Collections.singletonList(
            new UplinkAudioStrategy.TelephonyDeviceDesc(9, "tx0"));
        UplinkAudioStrategy.StartupProbeResult res =
            UplinkAudioStrategy.probePassiveStartup(sharedTx, POLARIS_DUMP, POLARIS_XML);

        assertFalse("polaris ROM gap must fail closed (uplinkReady=false)", res.uplinkReady);
        assertEquals("", res.selectedStrategy);
        assertEquals(3, res.probes.size());

        assertEquals(UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA, res.probes.get(0).strategy);
        assertEquals(UplinkAudioStrategy.STATUS_XML_ROUTE_MISSING, res.probes.get(0).status);

        assertEquals(UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT, res.probes.get(1).strategy);
        assertEquals(UplinkAudioStrategy.STATUS_XML_ROUTE_MISSING, res.probes.get(1).status);

        assertEquals(UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION, res.probes.get(2).strategy);
        assertEquals(UplinkAudioStrategy.STATUS_REQUIRES_IN_CALL_VERIFICATION, res.probes.get(2).status);
        assertTrue(res.probes.get(2).detail.contains("MODE_IN_CALL"));

        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        sm.onTelephonyProbed(Arrays.asList(
            new CompanionStateMachine.SimSlotFact(1, 0, 1L, ICCID_1, false, "+10005550171", "SIM1", "MVNO1", "rt-1", "g1"),
            new CompanionStateMachine.SimSlotFact(2, 1, 2L, ICCID_2, false, "+10005550172", "SIM2", "MVNO2", "rt-2", "g2")
        ));
        sm.setSingleSimDedicatedVoiceEnabled(true);
        sm.updateAudioCapabilities(true, res.uplinkReady, !res.uplinkReady, res.selectedStrategy, res.probes);

        CompanionStateMachine.Snapshot snap = sm.snapshot();
        assertEquals(CompanionStateMachine.State.SMS_READY, snap.state);
        assertTrue(snap.smsReady);
        assertFalse(snap.voiceReady);
        assertEquals("incall_music_unavailable", snap.blockingReason);
        assertEquals("", snap.voiceStrategy);
        assertEquals(3, snap.voiceStrategyProbes.size());

        JSONObject json = snap.toJson();
        assertEquals("incall_music_unavailable", json.getString("blocking_reason"));
        assertEquals("", json.getString("voice_strategy"));
        JSONArray probesJson = json.getJSONArray("voice_strategy_probes");
        assertEquals(3, probesJson.length());
        assertEquals(UplinkAudioStrategy.STATUS_XML_ROUTE_MISSING, probesJson.getJSONObject(0).getString("status"));
        assertEquals(UplinkAudioStrategy.STATUS_REQUIRES_IN_CALL_VERIFICATION, probesJson.getJSONObject(2).getString("status"));
    }

    @Test
    public void monoDirectStrategySelectsMonoFrameAlignedBuffersRejectsInvalidSizesAndVerifiesRoute() {
        List<UplinkAudioStrategy.TelephonyDeviceDesc> devs = Collections.singletonList(
            new UplinkAudioStrategy.TelephonyDeviceDesc(15, "tx-mono"));
        UplinkAudioStrategy.StartupProbeResult res =
            UplinkAudioStrategy.probePassiveStartup(devs, "", MONO_DIRECT_ROUTED_XML);

        assertTrue(res.uplinkReady);
        assertEquals(UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT, res.selectedStrategy);
        assertEquals(2, res.probes.size());
        assertEquals(UplinkAudioStrategy.STATUS_UNSUPPORTED, res.probes.get(0).status);
        assertEquals(UplinkAudioStrategy.STATUS_READY, res.probes.get(1).status);

        // Invalid or oversized minBuf must throw explicitly rather than silently clamping
        assertThrows(IllegalArgumentException.class, () -> UplinkAudioStrategy.computeMonoBufferBytes(0));
        assertThrows(IllegalArgumentException.class, () -> UplinkAudioStrategy.computeMonoBufferBytes(-2));
        assertThrows(IllegalArgumentException.class, () -> UplinkAudioStrategy.computeMonoBufferBytes(32001));

        // Valid sizes clamp to >= 3200 and align to 640-byte mono 20 ms frames
        assertEquals(3200, UplinkAudioStrategy.computeMonoBufferBytes(1920));
        assertEquals(4480, UplinkAudioStrategy.computeMonoBufferBytes(4000));
        assertEquals(32000, UplinkAudioStrategy.computeMonoBufferBytes(32000));

        byte[] pcm640 = new byte[640];
        pcm640[0] = 0x34;
        pcm640[1] = 0x12;
        short[] monoSamples = CompanionCallAudio.convertPcm16kToTrackSamples(
            pcm640, UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT);
        assertEquals(320, monoSamples.length);
        assertEquals((short) 0x1234, monoSamples[0]);

        short[] stereoSamples = CompanionCallAudio.convertPcm16kToTrackSamples(
            pcm640, UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA);
        assertEquals(640, stereoSamples.length);
        assertEquals((short) 0x1234, stereoSamples[0]);
        assertEquals((short) 0x1234, stereoSamples[1]);

        String monoDirectDump = ""
            + "  2. Port ID: 8; I/O handle: 33; Latency: 20; 0x10001 (AUDIO_OUTPUT_FLAG_DIRECT|AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
            + "     Devices: AUDIO_DEVICE_OUT_TELEPHONY_TX\n"
            + "     AudioTrack clients (1):\n"
            + "     1. Port ID: 12; Session ID: 55; State: Active\n";
        AudioPolicyRoute monoRoute = AudioPolicyRoute.find(monoDirectDump, 55);
        assertTrue(monoRoute.direct);
        assertTrue(monoRoute.supportsStrategy(UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT));

        String nonTelDump = monoDirectDump.replace("AUDIO_DEVICE_OUT_TELEPHONY_TX", "AUDIO_DEVICE_OUT_SPEAKER");
        assertFalse(AudioPolicyRoute.find(nonTelDump, 55)
            .supportsStrategy(UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT));
    }

    @Test
    public void voiceTxCommunicationVerificationAcceptsTelephonyTxAndRejectsSpeakerOrEarpiece() {
        UplinkAudioStrategy.TrackSpec vtxSpec = UplinkAudioStrategy.resolveTrackSpec(
            UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION, 1920);
        assertEquals(AudioAttributes.USAGE_VOICE_COMMUNICATION, vtxSpec.usage);
        assertEquals(AudioAttributes.CONTENT_TYPE_SPEECH, vtxSpec.contentType);
        assertEquals(AudioFormat.CHANNEL_OUT_MONO, vtxSpec.channelMask);
        assertEquals(16000, vtxSpec.sampleRateHz);
        assertEquals(320, vtxSpec.writeShortsPerFrame);
        assertEquals(3200, vtxSpec.bufferBytes);
        assertTrue("voice_tx_communication must require MODE_IN_CALL", vtxSpec.requiresInCall);

        UplinkAudioStrategy.TrackSpec monoSpec = UplinkAudioStrategy.resolveTrackSpec(
            UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT, 4000);
        assertEquals(AudioAttributes.USAGE_MEDIA, monoSpec.usage);
        assertEquals(AudioAttributes.CONTENT_TYPE_MUSIC, monoSpec.contentType);
        assertEquals(AudioFormat.CHANNEL_OUT_MONO, monoSpec.channelMask);
        assertEquals(4480, monoSpec.bufferBytes);
        assertEquals(2240, monoSpec.prefillShorts);
        assertEquals(320, monoSpec.writeShortsPerFrame);

        UplinkAudioStrategy.TrackSpec stereoSpec = UplinkAudioStrategy.resolveTrackSpec(
            UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA, 0);
        assertEquals(AudioAttributes.USAGE_MEDIA, stereoSpec.usage);
        assertEquals(AudioAttributes.CONTENT_TYPE_MUSIC, stereoSpec.contentType);
        assertEquals(AudioFormat.CHANNEL_OUT_STEREO, stereoSpec.channelMask);
        assertEquals(6400, stereoSpec.bufferBytes);
        assertEquals(3200, stereoSpec.prefillShorts);
        assertEquals(640, stereoSpec.writeShortsPerFrame);

        String voiceTxDump = ""
            + "- Output 61 dump:\n"
            + " Flags 00000000\n"
            + " Devices: {type:0x10000,@:}\n"
            + " AudioTrack Clients:\n"
            + "  Client 1:\n"
            + "   - Port Id: 88\n"
            + "   - Session Id: 301\n"
            + "   - State: Active\n"
            + " AudioTrack active\n";

        AudioPolicyRoute txRoute = AudioPolicyRoute.find(voiceTxDump, 301);
        assertFalse("voice_tx output without INCALL_MUSIC must not satisfy stereo incall_music",
            txRoute.injectable());
        assertTrue("Active AUDIO_DEVICE_OUT_TELEPHONY_TX must verify voice_tx_communication",
            txRoute.supportsStrategy(UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION));

        String speakerDump = voiceTxDump.replace("type:0x10000", "type:0x2");
        assertFalse("Speaker route must be rejected for voice_tx_communication",
            AudioPolicyRoute.find(speakerDump, 301)
                .supportsStrategy(UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION));

        String earpieceDump = voiceTxDump.replace("type:0x10000", "type:0x1");
        assertFalse("Earpiece route must be rejected for voice_tx_communication",
            AudioPolicyRoute.find(earpieceDump, 301)
                .supportsStrategy(UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION));

        String inactiveDump = voiceTxDump.replace("- State: Active", "- State: Inactive");
        assertFalse("Inactive track must be rejected for voice_tx_communication",
            AudioPolicyRoute.find(inactiveDump, 301)
                .supportsStrategy(UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION));
    }

    @Test
    public void enumeratesAllTelephonyDevicesWithoutLeakingRawAddressesAndFailsClosedWhenEmpty() {
        List<UplinkAudioStrategy.TelephonyDeviceDesc> dualTx = Arrays.asList(
            new UplinkAudioStrategy.TelephonyDeviceDesc(10, "slot0-raw-addr"),
            new UplinkAudioStrategy.TelephonyDeviceDesc(11, "slot1-raw-addr")
        );
        UplinkAudioStrategy.StartupProbeResult multiRes =
            UplinkAudioStrategy.probePassiveStartup(dualTx, POLARIS_DUMP, POLARIS_XML);
        String detail = multiRes.probes.get(0).detail;
        assertTrue(detail.contains("telephony_tx=2"));
        assertTrue(detail.contains("id=10(hasAddress=true)"));
        assertTrue(detail.contains("id=11(hasAddress=true)"));
        assertFalse("Raw device address must not appear in telemetry detail", detail.contains("slot0-raw-addr"));
        assertFalse("Raw device address must not appear in telemetry detail", detail.contains("slot1-raw-addr"));

        UplinkAudioStrategy.StartupProbeResult emptyRes =
            UplinkAudioStrategy.probePassiveStartup(Collections.emptyList(), RENOIR_DUMP, RENOIR_XML);
        assertFalse(emptyRes.uplinkReady);
        assertEquals("", emptyRes.selectedStrategy);
        assertEquals(3, emptyRes.probes.size());
        for (UplinkAudioStrategy.ProbeRecord p : emptyRes.probes) {
            assertEquals(UplinkAudioStrategy.STATUS_UNSUPPORTED, p.status);
        }
    }

    @Test
    public void speakerOnlyCommentedXmlAndAudioPatchesBoundaryFailClosed() {
        List<UplinkAudioStrategy.TelephonyDeviceDesc> devs = Collections.singletonList(
            new UplinkAudioStrategy.TelephonyDeviceDesc(12, ""));

        // Speaker-only incall_music dump without Telephony Tx route MUST fail closed
        String speakerOnlyDump = ""
            + "Outputs:\n"
            + "  1. Port ID: 14; I/O handle: 69; Latency: 20; 0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
            + "Routes:\n"
            + "  - Mix; Sink: \"Speaker\"\n"
            + "    Sources: \"primary output\", \"incall_music\"\n";
        UplinkAudioStrategy.StartupProbeResult spkRes =
            UplinkAudioStrategy.probePassiveStartup(devs, speakerOnlyDump, "");
        assertFalse("Speaker-only incall_music must never report uplinkReady", spkRes.uplinkReady);
        assertEquals("", spkRes.selectedStrategy);

        // Commented-out XML route MUST be ignored
        String commentedXml = ""
            + "<audioPolicyConfiguration version=\"1.0\">\n"
            + "  <modules><module name=\"primary\"><routes>\n"
            + "    <!-- <route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx,incall_music\"/> -->\n"
            + "    <route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx\"/>\n"
            + "  </routes></module></modules>\n"
            + "</audioPolicyConfiguration>\n";
        UplinkAudioStrategy.StartupProbeResult cmtRes =
            UplinkAudioStrategy.probePassiveStartup(devs, "", commentedXml);
        assertFalse("Commented XML route must be ignored", cmtRes.uplinkReady);
        assertEquals(UplinkAudioStrategy.STATUS_XML_ROUTE_MISSING, cmtRes.probes.get(0).status);

        // Audio Patches following Telephony Tx without blank line must NOT bleed incall_music into Telephony Tx
        String audioPatchesDump = ""
            + "Routes:\n"
            + "  - Mix; Sink: \"Telephony Tx\"\n"
            + "    Sources: \"voice_tx\"\n"
            + "Audio Patches (1):\n"
            + "  1. Patch: sources: incall_music\n";
        UplinkAudioStrategy.StartupProbeResult patchRes =
            UplinkAudioStrategy.probePassiveStartup(devs, audioPatchesDump, "");
        assertFalse("Audio Patches section must bound Telephony Tx route block", patchRes.uplinkReady);
    }

    @Test
    public void audioPolicyRouteRejectsMixedSpeakerEarpieceAndSupportsNegativeLatency() {
        String negativeLatencyDump = ""
            + "Outputs:\n"
            + "  1. Port ID: 14; I/O handle: 69; Latency: -1; 0x80000000 (AUDIO_OUTPUT_FLAG_INCALL_MUSIC)\n"
            + "     Devices: AUDIO_DEVICE_OUT_TELEPHONY_TX\n"
            + "     AudioTrack clients (1):\n"
            + "     1. Port ID: 18; Session ID: 701; State: Active\n";
        assertTrue("Latency: -1 must parse cleanly",
            AudioPolicyRoute.find(negativeLatencyDump, 701).injectable());

        String mixedModernDump = negativeLatencyDump.replace(
            "Devices: AUDIO_DEVICE_OUT_TELEPHONY_TX",
            "Devices: AUDIO_DEVICE_OUT_TELEPHONY_TX, AUDIO_DEVICE_OUT_SPEAKER");
        AudioPolicyRoute mixedModern = AudioPolicyRoute.find(mixedModernDump, 701);
        assertFalse("Mixed TELEPHONY_TX + SPEAKER must be rejected", mixedModern.telephony);
        assertFalse(mixedModern.injectable());
        assertFalse(mixedModern.supportsStrategy(UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION));

        String mixedLegacyDump = ""
            + "- Output 61 dump:\n"
            + " Flags 00010000\n"
            + " Devices: {type:0x10000,@:}, {type:0x2,@:}\n"
            + " AudioTrack Clients:\n"
            + "  Client 1:\n"
            + "   - Session Id: 2041\n"
            + "   - State: Active\n"
            + " AudioTrack active\n";
        assertFalse("Legacy mixed TELEPHONY_TX + SPEAKER must be rejected",
            AudioPolicyRoute.find(mixedLegacyDump, 2041).telephony);

        String nonDeviceFieldSpoof = ""
            + "- Output 61 dump:\n"
            + " Flags 00010000\n"
            + " Note: AUDIO_DEVICE_OUT_TELEPHONY_TX\n"
            + " Devices: {type:0x2,@:}\n"
            + " AudioTrack Clients:\n"
            + "  Client 1:\n"
            + "   - Session Id: 2041\n"
            + "   - State: Active\n"
            + " AudioTrack active\n";
        assertFalse("Non-device line mentioning TELEPHONY_TX must not spoof Devices: Speaker",
            AudioPolicyRoute.find(nonDeviceFieldSpoof, 2041).telephony);
    }

    private static final class FakeHalTrack implements CompanionCallAudio.TrackHandle {
        final String strategy;
        final int sessionId;
        final int preferredId;
        final AtomicInteger routedType = new AtomicInteger(AudioDeviceInfo.TYPE_TELEPHONY);
        final AtomicInteger routedId;
        final AtomicBoolean released = new AtomicBoolean(false);
        final AtomicReference<Float> lastVolume = new AtomicReference<>(0f);
        final List<short[]> writes = new CopyOnWriteArrayList<>();

        FakeHalTrack(String strategy, int sessionId, int preferredId) {
            this.strategy = strategy;
            this.sessionId = sessionId;
            this.preferredId = preferredId;
            this.routedId = new AtomicInteger(preferredId);
        }

        @Override public int sessionId() { return sessionId; }
        @Override public boolean setPreferredEndpoint(CompanionCallAudio.TelephonyEndpoint endpoint) { return true; }
        @Override public int routedDeviceType() { return routedType.get(); }
        @Override public int routedDeviceId() { return routedId.get(); }
        @Override public void setVolume(float vol) { lastVolume.set(vol); }
        @Override public int write(short[] samples, int offset, int length, boolean blocking) {
            writes.add(Arrays.copyOfRange(samples, offset, offset + length));
            return length;
        }
        @Override public void play() {}
        @Override public void release() { released.set(true); }
    }

    @Test
    public void callAudioDefersTrackUntilInCallFallsBackToVoiceTxAndHandlesModeLeave() throws Exception {
        AtomicInteger mode = new AtomicInteger(AudioManager.MODE_NORMAL);
        AtomicInteger sessionSeq = new AtomicInteger(100);
        List<String> openedStrategies = new CopyOnWriteArrayList<>();
        AtomicReference<FakeHalTrack> activeFakeTrack = new AtomicReference<>();
        AtomicBoolean downlinkReleased = new AtomicBoolean(false);

        CompanionCallAudio.HalAdapter hal = new CompanionCallAudio.HalAdapter() {
            @Override public boolean isAudioManagerAvailable() { return true; }
            @Override public int getMode() { return mode.get(); }
            @Override public List<CompanionCallAudio.TelephonyEndpoint> enumerateTelephonyOutputs() {
                return Collections.singletonList(new CompanionCallAudio.TelephonyEndpoint(10, null));
            }
            @Override public boolean initDownlinkRecord() { return true; }
            @Override public boolean ensureDownlinkRecording() { return true; }
            @Override public int readDownlink(byte[] buf, int offset, int length) throws IOException {
                try { Thread.sleep(20L); } catch (InterruptedException ie) { throw new IOException("stopped"); }
                return length;
            }
            @Override public void releaseDownlinkRecord() { downlinkReleased.set(true); }
            @Override public CompanionCallAudio.TrackHandle openTrack(
                    String strategy,
                    CompanionCallAudio.TelephonyEndpoint preferred,
                    List<CompanionCallAudio.TelephonyEndpoint> allEndpoints,
                    short[] prefillSilence) throws IOException {
                assertEquals("Zero AudioTrack.play() allowed in MODE_NORMAL", AudioManager.MODE_IN_CALL, mode.get());
                openedStrategies.add(strategy);
                if (UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT.equals(strategy)) {
                    throw new IOException("mono/direct rejected by HAL");
                }
                FakeHalTrack t = new FakeHalTrack(strategy, sessionSeq.incrementAndGet(), preferred.id);
                activeFakeTrack.set(t);
                return t;
            }
        };

        List<UplinkAudioStrategy.ProbeRecord> verifiedProbes = new CopyOnWriteArrayList<>();
        CountDownLatch strategy3Ready = new CountDownLatch(1);
        AtomicReference<String> fatalErr = new AtomicReference<>("");

        CompanionCallAudio audio = new CompanionCallAudio(
            hal,
            () -> {
                FakeHalTrack t = activeFakeTrack.get();
                if (t == null) return "";
                if (UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION.equals(t.strategy)) {
                    return ""
                        + "- Output 61 dump:\n"
                        + " Flags 00000000\n"
                        + " Devices: {type:0x10000,@:}\n"
                        + " AudioTrack Clients:\n"
                        + "  Client 1:\n"
                        + "   - Session Id: " + t.sessionId + "\n"
                        + "   - State: Active\n"
                        + " AudioTrack active\n";
                }
                // Strategy 1 lacks INCALL_MUSIC flag in dump
                return ""
                    + "- Output 61 dump:\n"
                    + " Flags 00000000\n"
                    + " Devices: {type:0x10000,@:}\n"
                    + " AudioTrack Clients:\n"
                    + "  Client 1:\n"
                    + "   - Session Id: " + t.sessionId + "\n"
                    + "   - State: Active\n"
                    + " AudioTrack active\n";
            },
            new CompanionCallAudio.Callbacks() {
                @Override public void onDownlinkFrame(byte[] pcm640) {}
                @Override public void onUplinkUnavailable(String reason) {}
                @Override public void onFatalError(String reason) { fatalErr.set(reason); }
                @Override public void onStrategyVerified(String strategy, String status, String detail) {
                    verifiedProbes.add(new UplinkAudioStrategy.ProbeRecord(strategy, status, detail));
                    if (UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION.equals(strategy)
                            && UplinkAudioStrategy.STATUS_READY.equals(status)) {
                        strategy3Ready.countDown();
                    }
                }
            },
            UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA,
            System::currentTimeMillis,
            150L,
            80L);

        try {
            CompanionVoiceController.AudioStartResult startRes = audio.start();
            assertTrue(startRes.downlinkReady);
            assertTrue(startRes.uplinkReady);
            Thread.sleep(60L);
            assertEquals("Zero tracks may open while still in MODE_NORMAL", 0, openedStrategies.size());

            // Enter MODE_IN_CALL -> tries stereo (fails AudioPolicyRoute), mono_direct (open throws), then voice_tx_communication (succeeds!)
            mode.set(AudioManager.MODE_IN_CALL);
            assertTrue("Expected MODE_IN_CALL fallback to reach voice_tx_communication",
                strategy3Ready.await(3, TimeUnit.SECONDS));
            assertEquals(Arrays.asList(
                UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA,
                UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT,
                UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION
            ), openedStrategies);

            audio.offerUplinkFrame(new byte[640]);
            Thread.sleep(60L);
            FakeHalTrack liveTrack = activeFakeTrack.get();
            assertNotNull(liveTrack);
            assertEquals(0.65f, liveTrack.lastVolume.get(), 0.01f);
            assertFalse(liveTrack.writes.isEmpty());
            assertEquals("voice_tx_communication must write short[320] mono frames",
                320, liveTrack.writes.get(liveTrack.writes.size() - 1).length);

            // Leaving MODE_IN_CALL releases track and resets verification cleanly without fatal error
            mode.set(AudioManager.MODE_NORMAL);
            long deadline = System.currentTimeMillis() + 1_500L;
            while (!liveTrack.released.get() && System.currentTimeMillis() < deadline) {
                Thread.sleep(10L);
            }
            assertTrue("Leaving MODE_IN_CALL must release track", liveTrack.released.get());
            assertEquals("", fatalErr.get());
        } finally {
            audio.stop();
            assertTrue(downlinkReleased.get());
        }
    }

    @Test
    public void midCallRouteHijackAndWrongDeviceIdTriggerTerminalTeardown() throws Exception {
        AtomicInteger mode = new AtomicInteger(AudioManager.MODE_IN_CALL);
        AtomicInteger sessionSeq = new AtomicInteger(200);
        List<Integer> triedDeviceIds = new CopyOnWriteArrayList<>();
        AtomicReference<FakeHalTrack> activeFakeTrack = new AtomicReference<>();

        CompanionCallAudio.HalAdapter hal = new CompanionCallAudio.HalAdapter() {
            @Override public boolean isAudioManagerAvailable() { return true; }
            @Override public int getMode() { return mode.get(); }
            @Override public List<CompanionCallAudio.TelephonyEndpoint> enumerateTelephonyOutputs() {
                return Arrays.asList(
                    new CompanionCallAudio.TelephonyEndpoint(10, null),
                    new CompanionCallAudio.TelephonyEndpoint(11, null)
                );
            }
            @Override public boolean initDownlinkRecord() { return true; }
            @Override public boolean ensureDownlinkRecording() { return true; }
            @Override public int readDownlink(byte[] buf, int offset, int length) throws IOException {
                try { Thread.sleep(20L); } catch (InterruptedException ie) { throw new IOException("stopped"); }
                return length;
            }
            @Override public void releaseDownlinkRecord() {}
            @Override public CompanionCallAudio.TrackHandle openTrack(
                    String strategy,
                    CompanionCallAudio.TelephonyEndpoint preferred,
                    List<CompanionCallAudio.TelephonyEndpoint> allEndpoints,
                    short[] prefillSilence) {
                triedDeviceIds.add(preferred.id);
                FakeHalTrack t = new FakeHalTrack(strategy, sessionSeq.incrementAndGet(), preferred.id);
                // First device (id=10) routes to mismatched id=99; second device (id=11) routes cleanly to id=11!
                if (preferred.id == 10) {
                    t.routedId.set(99);
                }
                activeFakeTrack.set(t);
                return t;
            }
        };

        CountDownLatch liveVerified = new CountDownLatch(1);
        CountDownLatch uplinkUnavailable = new CountDownLatch(1);
        CountDownLatch fatalTeardown = new CountDownLatch(1);
        AtomicReference<String> unavailableReason = new AtomicReference<>("");
        AtomicReference<String> fatalReason = new AtomicReference<>("");
        List<String> probeStatuses = new CopyOnWriteArrayList<>();

        CompanionCallAudio audio = new CompanionCallAudio(
            hal,
            () -> {
                FakeHalTrack t = activeFakeTrack.get();
                if (t == null) return "";
                return ""
                    + "- Output 61 dump:\n"
                    + " Flags 00010000\n"
                    + " Devices: {type:0x10000,@:}\n"
                    + " AudioTrack Clients:\n"
                    + "  Client 1:\n"
                    + "   - Session Id: " + t.sessionId + "\n"
                    + "   - State: Active\n"
                    + " AudioTrack active\n";
            },
            new CompanionCallAudio.Callbacks() {
                @Override public void onDownlinkFrame(byte[] pcm640) {}
                @Override public void onUplinkUnavailable(String reason) {
                    unavailableReason.set(reason);
                    uplinkUnavailable.countDown();
                }
                @Override public void onFatalError(String reason) {
                    fatalReason.set(reason);
                    fatalTeardown.countDown();
                }
                @Override public void onStrategyVerified(String strategy, String status, String detail) {
                    probeStatuses.add(status);
                    if (UplinkAudioStrategy.STATUS_READY.equals(status)) {
                        liveVerified.countDown();
                    }
                }
            },
            UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA,
            System::currentTimeMillis,
            150L,
            80L);

        try {
            audio.start();
            assertTrue("Should rotate from mismatched id=10 to id=11 and verify",
                liveVerified.await(3, TimeUnit.SECONDS));
            assertEquals(Arrays.asList(10, 11), triedDeviceIds);

            // Simulate mid-call route hijack to Speaker!
            FakeHalTrack live = activeFakeTrack.get();
            assertNotNull(live);
            live.routedType.set(AudioDeviceInfo.TYPE_BUILTIN_SPEAKER);

            assertTrue("Mid-call route hijack must emit onUplinkUnavailable",
                uplinkUnavailable.await(3, TimeUnit.SECONDS));
            assertTrue("Mid-call route hijack must trigger terminal onFatalError teardown",
                fatalTeardown.await(3, TimeUnit.SECONDS));
            assertEquals("incall_music_unavailable", unavailableReason.get());
            assertEquals("uplink_playback_failed", fatalReason.get());
            assertTrue(probeStatuses.contains(UplinkAudioStrategy.STATUS_ROUTED_NON_TELEPHONY));
            assertTrue("Live track must be released on teardown", live.released.get());
        } finally {
            audio.stop();
        }
    }

    @Test
    public void onClientDisconnectedUplinkFailureEndsCarrierCallAndRejectsLeaseRenewal() throws Exception {
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, true));
        CompanionStateMachine.SimSlotFact sim1 = new CompanionStateMachine.SimSlotFact(
            5, 0, 11L, ICCID_1, false, "+10005550511", "SIM1", "C1", "android-pl-5", "pl-g11", true, false);
        sm.onTelephonyProbed(Collections.singletonList(sim1));
        sm.setSingleSimDedicatedVoiceEnabled(true);
        sm.updateAudioCapabilities(true, true, false);
        AtomicInteger endCalls = new AtomicInteger();
        AtomicInteger stopAudioCalls = new AtomicInteger();
        AtomicReference<CompanionVoiceController.TelecomCallState> callState =
            new AtomicReference<>(CompanionVoiceController.TelecomCallState.IDLE);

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
                return new CompanionVoiceController.AudioStartResult(true, true, "");
            }
            @Override public void stopCallAudio() { stopAudioCalls.incrementAndGet(); }
            @Override public void pushUplinkPcm16k(byte[] pcm640) {}
            @Override public boolean placeCall(int subId, String number) {
                callState.set(CompanionVoiceController.TelecomCallState.OFFHOOK);
                return true;
            }
            @Override public boolean acceptRingingCall() { return false; }
            @Override public boolean endCall() {
                endCalls.incrementAndGet();
                callState.set(CompanionVoiceController.TelecomCallState.IDLE);
                return true;
            }
            @Override public void emitVoiceEvent(JSONObject event) {}
            @Override public void emitDownlinkPcm16k(String callId, byte[] pcm640) {}
        }, sm, () -> 1_000_000L);
        vc.configureVoice(true);

        JSONObject prep = new JSONObject().put("call_id", "pl-uplink-drop").put("operation_id", "op-1")
            .put("sub_id", 5).put("expected_iccid", ICCID_1).put("sub_generation", 11L).put("lease_ttl_seconds", 15);
        assertTrue(vc.prepareVoiceCall(prep).getBoolean("accepted"));
        assertTrue(vc.dialVoiceCall(new JSONObject(prep.toString()).put("callee", "+10005550199")).getBoolean("accepted"));
        assertTrue(vc.renewVoiceLease("pl-uplink-drop", 2L, 15).getBoolean("accepted"));

        // Uplink teardown triggers onClientDisconnected("uplink_playback_failed") -> physical endCall() & lease revocation
        vc.onClientDisconnected("uplink_playback_failed");
        assertEquals(1, endCalls.get());
        assertEquals(1, stopAudioCalls.get());
        assertFalse(vc.hasActiveLeasedCall());
        JSONObject renewAfterDrop = vc.renewVoiceLease("pl-uplink-drop", 3L, 15);
        assertFalse("Lease renewal must be rejected after uplink teardown", renewAfterDrop.getBoolean("accepted"));
        assertEquals("call_not_active", renewAfterDrop.getString("error_code"));
    }

    @Test
    public void rootTinymixStrategyEnforcesInCallModeAndBypassesTelephonyTxRouteCheck() throws Exception {
        assertTrue(UplinkAudioStrategy.isValidStrategy(UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA));
        assertEquals(
            Collections.singletonList(UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA),
            UplinkAudioStrategy.buildInCallAttemptOrder(UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA));

        UplinkAudioStrategy.TrackSpec spec = UplinkAudioStrategy.resolveTrackSpec(
            UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA, 1920);
        assertEquals(AudioAttributes.USAGE_MEDIA, spec.usage);
        assertEquals(AudioFormat.CHANNEL_OUT_STEREO, spec.channelMask);
        assertEquals(6400, spec.bufferBytes);
        assertTrue("root_tinymix_media must require MODE_IN_CALL", spec.requiresInCall);

        AtomicInteger mode = new AtomicInteger(AudioManager.MODE_NORMAL);
        AtomicInteger openedTracks = new AtomicInteger(0);
        AtomicInteger writtenFrames = new AtomicInteger(0);
        CountDownLatch verifiedLatch = new CountDownLatch(1);
        CountDownLatch writeLatch = new CountDownLatch(1);

        CompanionCallAudio.HalAdapter fakeHal = new CompanionCallAudio.HalAdapter() {
            @Override public boolean isAudioManagerAvailable() { return true; }
            @Override public int getMode() { return mode.get(); }
            @Override public List<CompanionCallAudio.TelephonyEndpoint> enumerateTelephonyOutputs() {
                return Collections.emptyList(); // Allowed when STRATEGY_ROOT_TINYMIX_MEDIA is explicitly selected
            }
            @Override public boolean initDownlinkRecord() { return true; }
            @Override public boolean ensureDownlinkRecording() { return true; }
            @Override public int readDownlink(byte[] buf, int offset, int length) throws IOException {
                try { Thread.sleep(20L); } catch (InterruptedException e) { throw new IOException(e); }
                return length;
            }
            @Override public void releaseDownlinkRecord() {}
            @Override public CompanionCallAudio.TrackHandle openTrack(
                    String strategy, CompanionCallAudio.TelephonyEndpoint preferred,
                    List<CompanionCallAudio.TelephonyEndpoint> allEndpoints, short[] prefillSilence) {
                assertEquals(UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA, strategy);
                assertEquals(AudioManager.MODE_IN_CALL, mode.get());
                openedTracks.incrementAndGet();
                return new CompanionCallAudio.TrackHandle() {
                    @Override public int sessionId() { return 901; }
                    @Override public boolean setPreferredEndpoint(CompanionCallAudio.TelephonyEndpoint endpoint) { return true; }
                    @Override public int routedDeviceType() { return AudioDeviceInfo.TYPE_BUILTIN_SPEAKER; }
                    @Override public int routedDeviceId() { return 2; }
                    @Override public void setVolume(float vol) {}
                    @Override public int write(short[] samples, int offset, int length, boolean blocking) {
                        if (writtenFrames.incrementAndGet() >= 1) writeLatch.countDown();
                        return length;
                    }
                    @Override public void play() {}
                    @Override public void release() {}
                };
            }
        };

        AtomicBoolean failed = new AtomicBoolean(false);
        CompanionCallAudio audio = new CompanionCallAudio(
            fakeHal,
            () -> "",
            new CompanionCallAudio.Callbacks() {
                @Override public void onDownlinkFrame(byte[] pcm640) {}
                @Override public void onUplinkUnavailable(String reason) { failed.set(true); }
                @Override public void onFatalError(String reason) { failed.set(true); }
                @Override public void onStrategyVerified(String strategy, String status, String detail) {
                    if (UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA.equals(strategy)
                            && UplinkAudioStrategy.STATUS_REQUIRES_IN_CALL_VERIFICATION.equals(status)) {
                        verifiedLatch.countDown();
                    }
                }
            },
            UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA,
            true,
            System::currentTimeMillis,
            500L,
            250L);

        CompanionVoiceController.AudioStartResult start = audio.start();
        assertTrue(start.downlinkReady);
        assertTrue(start.uplinkReady);
        Thread.sleep(60L);
        assertEquals("Zero tracks may open in MODE_NORMAL", 0, openedTracks.get());

        mode.set(AudioManager.MODE_IN_CALL);
        audio.offerUplinkFrame(new byte[640]);
        assertTrue("root_tinymix_media should verify in MODE_IN_CALL", verifiedLatch.await(2, TimeUnit.SECONDS));
        assertTrue("PCM should write in MODE_IN_CALL", writeLatch.await(2, TimeUnit.SECONDS));
        assertFalse(failed.get());
        audio.stop();

        // Without hostTinymixConfirmed=true, root_tinymix_media MUST fail closed and never unmute!
        CountDownLatch refusedLatch = new CountDownLatch(1);
        CompanionCallAudio unconfirmed = new CompanionCallAudio(
            fakeHal,
            () -> "",
            new CompanionCallAudio.Callbacks() {
                @Override public void onDownlinkFrame(byte[] pcm640) {}
                @Override public void onUplinkUnavailable(String reason) { refusedLatch.countDown(); }
                @Override public void onFatalError(String reason) {}
            },
            UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA,
            false,
            System::currentTimeMillis,
            500L,
            250L);
        unconfirmed.start();
        assertTrue("Unconfirmed root_tinymix_media must fail closed without unmuting",
            refusedLatch.await(2, TimeUnit.SECONDS));
        unconfirmed.stop();
    }
}
