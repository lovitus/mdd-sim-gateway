package com.lovitus.mddagent.phonelink;

import android.media.AudioAttributes;
import android.media.AudioDeviceInfo;
import android.media.AudioFormat;
import android.media.AudioManager;
import android.media.AudioTrack;

import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Locale;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Ordered safe uplink audio compatibility strategies for {@code :phonelink-companion} (R4).
 *
 * <p>Strategy order:
 * <ol>
 *   <li>{@link #STRATEGY_INCALL_MUSIC_STEREO_MEDIA}: default baseline ({@code USAGE_MEDIA},
 *       {@code CHANNEL_OUT_STEREO}, 6400 B buffer) for working ROMs such as MIUI {@code incall_music_uplink}.</li>
 *   <li>{@link #STRATEGY_INCALL_MUSIC_MONO_DIRECT}: {@code USAGE_MEDIA}, {@code CHANNEL_OUT_MONO},
 *       {@code getMinBufferSize}-clamped frame-aligned buffer ({@code short[320]} writes) for ROMs
 *       routing mono/direct {@code incall_music} to {@code Telephony Tx}.</li>
 *   <li>{@link #STRATEGY_VOICE_TX_COMMUNICATION}: {@code MODE_IN_CALL}-only attempt using
 *       {@code USAGE_VOICE_COMMUNICATION} + {@code CONTENT_TYPE_SPEECH} + {@code CHANNEL_OUT_MONO},
 *       accepted ONLY when {@code getRoutedDevice().getType() == TYPE_TELEPHONY} AND
 *       {@link AudioPolicyRoute} confirms active {@code AUDIO_DEVICE_OUT_TELEPHONY_TX} routing.</li>
 * </ol>
 *
 * <p>Passive startup inspection runs strictly read-only in {@code MODE_NORMAL}: it NEVER calls
 * {@code AudioTrack.play()} and NEVER writes {@code AudioManager.setParameters(...)}.
 */
public final class UplinkAudioStrategy {
    public static final String STRATEGY_INCALL_MUSIC_STEREO_MEDIA = "incall_music_stereo_media";
    public static final String STRATEGY_INCALL_MUSIC_MONO_DIRECT = "incall_music_mono_direct";
    public static final String STRATEGY_VOICE_TX_COMMUNICATION = "voice_tx_communication";
    /** Opt-in Root runtime strategy: plays USAGE_MEDIA in MODE_IN_CALL while host enables ALSA Incall_Music mixer via tinymix. */
    public static final String STRATEGY_ROOT_TINYMIX_MEDIA = "root_tinymix_media";

    public static final String STATUS_READY = "ready";
    public static final String STATUS_UNSUPPORTED = "unsupported";
    public static final String STATUS_XML_ROUTE_MISSING = "xml_route_missing";
    public static final String STATUS_REQUIRES_IN_CALL_VERIFICATION = "requires_in_call_verification";
    public static final String STATUS_ROUTED_NON_TELEPHONY = "routed_non_telephony";
    public static final String STATUS_FAILED = "failed";

    static final int SAMPLE_RATE_HZ = 16000;
    static final int MONO_FRAME_BYTES = 640; // 20 ms @ 16 kHz mono PCM16 (320 samples)
    static final int MONO_MIN_BUFFER_BYTES = 3200; // 5 frames = 100 ms (short[1600])
    static final int MONO_MAX_BUFFER_BYTES = 32000; // 50 frames = 1 s safety clamp
    static final int STEREO_BUFFER_BYTES = 6400; // 5 stereo frames = 100 ms (short[3200])

    public static final List<String> ORDERED_STRATEGIES = Collections.unmodifiableList(
        java.util.Arrays.asList(
            STRATEGY_INCALL_MUSIC_STEREO_MEDIA,
            STRATEGY_INCALL_MUSIC_MONO_DIRECT,
            STRATEGY_VOICE_TX_COMMUNICATION
        )
    );

    public static final class TelephonyDeviceDesc {
        public final int id;
        public final String address;

        public TelephonyDeviceDesc(int id, String address) {
            this.id = id;
            this.address = address == null ? "" : address.trim();
        }

        public String describe() {
            return address.isEmpty() ? ("id=" + id) : ("id=" + id + "(" + address + ")");
        }
    }

    public static final class ProbeRecord {
        public final String strategy;
        public final String status;
        public final String detail;

        public ProbeRecord(String strategy, String status, String detail) {
            this.strategy = strategy == null ? "" : strategy.trim();
            this.status = status == null ? "" : status.trim();
            this.detail = detail == null ? "" : detail.trim();
        }

        public JSONObject toJson() {
            JSONObject obj = new JSONObject();
            try {
                obj.put("strategy", strategy);
                obj.put("status", status);
                obj.put("detail", detail);
            } catch (JSONException ignored) {}
            return obj;
        }
    }

    public static final class StartupProbeResult {
        public final String selectedStrategy;
        public final boolean uplinkReady;
        public final List<ProbeRecord> probes;
        public final List<TelephonyDeviceDesc> telephonyDevices;

        public StartupProbeResult(String selectedStrategy, boolean uplinkReady,
                                  List<ProbeRecord> probes, List<TelephonyDeviceDesc> telephonyDevices) {
            this.selectedStrategy = selectedStrategy == null ? "" : selectedStrategy;
            this.uplinkReady = uplinkReady;
            this.probes = probes == null
                ? Collections.emptyList()
                : Collections.unmodifiableList(new ArrayList<>(probes));
            this.telephonyDevices = telephonyDevices == null
                ? Collections.emptyList()
                : Collections.unmodifiableList(new ArrayList<>(telephonyDevices));
        }
    }

    private UplinkAudioStrategy() {}

    public static boolean isValidStrategy(String id) {
        return STRATEGY_INCALL_MUSIC_STEREO_MEDIA.equals(id)
            || STRATEGY_INCALL_MUSIC_MONO_DIRECT.equals(id)
            || STRATEGY_VOICE_TX_COMMUNICATION.equals(id)
            || STRATEGY_ROOT_TINYMIX_MEDIA.equals(id);
    }

    public static List<String> buildInCallAttemptOrder(String initialStrategy) {
        if (STRATEGY_ROOT_TINYMIX_MEDIA.equals(initialStrategy)) {
            return Collections.singletonList(STRATEGY_ROOT_TINYMIX_MEDIA);
        }
        if (STRATEGY_INCALL_MUSIC_MONO_DIRECT.equals(initialStrategy)) {
            return Collections.unmodifiableList(java.util.Arrays.asList(
                STRATEGY_INCALL_MUSIC_MONO_DIRECT,
                STRATEGY_VOICE_TX_COMMUNICATION
            ));
        }
        if (STRATEGY_VOICE_TX_COMMUNICATION.equals(initialStrategy)
                || initialStrategy == null
                || initialStrategy.trim().isEmpty()) {
            return Collections.singletonList(STRATEGY_VOICE_TX_COMMUNICATION);
        }
        return ORDERED_STRATEGIES;
    }

    /**
     * Enumerates all {@link AudioDeviceInfo#TYPE_TELEPHONY} output devices cleanly for dual-SIM
     * hosts without breaking on the first entry.
     */
    public static List<AudioDeviceInfo> enumerateTelephonyOutputs(AudioManager am) {
        if (am == null) return Collections.emptyList();
        AudioDeviceInfo[] outputs = am.getDevices(AudioManager.GET_DEVICES_OUTPUTS);
        if (outputs == null || outputs.length == 0) return Collections.emptyList();
        List<AudioDeviceInfo> found = new ArrayList<>();
        for (AudioDeviceInfo d : outputs) {
            if (d != null && d.getType() == AudioDeviceInfo.TYPE_TELEPHONY) {
                found.add(d);
            }
        }
        return Collections.unmodifiableList(found);
    }

    public static List<TelephonyDeviceDesc> toDeviceDescs(List<AudioDeviceInfo> devices) {
        if (devices == null || devices.isEmpty()) return Collections.emptyList();
        List<TelephonyDeviceDesc> out = new ArrayList<>(devices.size());
        for (AudioDeviceInfo d : devices) {
            if (d != null) {
                String addr = "";
                try {
                    addr = d.getAddress();
                } catch (Throwable ignored) {}
                out.add(new TelephonyDeviceDesc(d.getId(), addr));
            }
        }
        return Collections.unmodifiableList(out);
    }

    static String summarizeTelephonyDevices(List<TelephonyDeviceDesc> devices) {
        if (devices == null || devices.isEmpty()) return "telephony_tx=0";
        StringBuilder sb = new StringBuilder();
        sb.append("telephony_tx=").append(devices.size()).append(" [");
        for (int i = 0; i < devices.size(); i++) {
            if (i > 0) sb.append(", ");
            TelephonyDeviceDesc d = devices.get(i);
            sb.append("id=").append(d.id);
            if (!d.address.isEmpty()) {
                sb.append("(hasAddress=true)");
            }
        }
        sb.append(']');
        return sb.toString();
    }

    /**
     * Computes a 20 ms mono frame-aligned (640-byte) {@link AudioTrack} buffer size from
     * {@link AudioTrack#getMinBufferSize(int, int, int)}. Rejects invalid ({@code <= 0}) or
     * oversized ({@code > 32000}) HAL buffer sizes explicitly instead of silently clamping.
     */
    public static int computeMonoBufferBytes(int minBufferSize) {
        if (minBufferSize <= 0 || minBufferSize > MONO_MAX_BUFFER_BYTES) {
            throw new IllegalArgumentException(
                "Invalid AudioTrack minBufferSize for mono 16kHz: " + minBufferSize);
        }
        int bounded = Math.max(minBufferSize, MONO_MIN_BUFFER_BYTES);
        int rem = bounded % MONO_FRAME_BYTES;
        if (rem != 0) {
            bounded += (MONO_FRAME_BYTES - rem);
        }
        return bounded;
    }

    public static final class TrackSpec {
        public final String strategy;
        public final int usage;
        public final int contentType;
        public final int channelMask;
        public final int sampleRateHz;
        public final int encoding;
        public final int bufferBytes;
        public final int prefillShorts;
        public final int writeShortsPerFrame;
        public final boolean requiresInCall;

        public TrackSpec(String strategy, int usage, int contentType, int channelMask,
                         int sampleRateHz, int encoding, int bufferBytes,
                         int prefillShorts, int writeShortsPerFrame, boolean requiresInCall) {
            this.strategy = strategy;
            this.usage = usage;
            this.contentType = contentType;
            this.channelMask = channelMask;
            this.sampleRateHz = sampleRateHz;
            this.encoding = encoding;
            this.bufferBytes = bufferBytes;
            this.prefillShorts = prefillShorts;
            this.writeShortsPerFrame = writeShortsPerFrame;
            this.requiresInCall = requiresInCall;
        }
    }

    public static TrackSpec resolveTrackSpec(String strategy, int minMonoBufferSize) {
        if (STRATEGY_ROOT_TINYMIX_MEDIA.equals(strategy)) {
            return new TrackSpec(
                STRATEGY_ROOT_TINYMIX_MEDIA,
                AudioAttributes.USAGE_MEDIA,
                AudioAttributes.CONTENT_TYPE_SPEECH,
                AudioFormat.CHANNEL_OUT_STEREO,
                SAMPLE_RATE_HZ,
                AudioFormat.ENCODING_PCM_16BIT,
                STEREO_BUFFER_BYTES,
                3200,
                640,
                true
            );
        }
        if (STRATEGY_VOICE_TX_COMMUNICATION.equals(strategy)) {
            int buf = computeMonoBufferBytes(minMonoBufferSize);
            return new TrackSpec(
                STRATEGY_VOICE_TX_COMMUNICATION,
                AudioAttributes.USAGE_VOICE_COMMUNICATION,
                AudioAttributes.CONTENT_TYPE_SPEECH,
                AudioFormat.CHANNEL_OUT_MONO,
                SAMPLE_RATE_HZ,
                AudioFormat.ENCODING_PCM_16BIT,
                buf,
                Math.max(1600, buf / 2),
                320,
                true
            );
        }
        if (STRATEGY_INCALL_MUSIC_MONO_DIRECT.equals(strategy)) {
            int buf = computeMonoBufferBytes(minMonoBufferSize);
            return new TrackSpec(
                STRATEGY_INCALL_MUSIC_MONO_DIRECT,
                AudioAttributes.USAGE_MEDIA,
                AudioAttributes.CONTENT_TYPE_MUSIC,
                AudioFormat.CHANNEL_OUT_MONO,
                SAMPLE_RATE_HZ,
                AudioFormat.ENCODING_PCM_16BIT,
                buf,
                Math.max(1600, buf / 2),
                320,
                false
            );
        }
        return new TrackSpec(
            STRATEGY_INCALL_MUSIC_STEREO_MEDIA,
            AudioAttributes.USAGE_MEDIA,
            AudioAttributes.CONTENT_TYPE_MUSIC,
            AudioFormat.CHANNEL_OUT_STEREO,
            SAMPLE_RATE_HZ,
            AudioFormat.ENCODING_PCM_16BIT,
            STEREO_BUFFER_BYTES,
            3200,
            640,
            false
        );
    }

    public static AudioAttributes buildAudioAttributes(String strategy) {
        TrackSpec spec = resolveTrackSpec(strategy, MONO_MIN_BUFFER_BYTES);
        return new AudioAttributes.Builder()
            .setUsage(spec.usage)
            .setContentType(spec.contentType)
            .build();
    }

    public static AudioFormat buildAudioFormat(String strategy) {
        TrackSpec spec = resolveTrackSpec(strategy, MONO_MIN_BUFFER_BYTES);
        return new AudioFormat.Builder()
            .setSampleRate(spec.sampleRateHz)
            .setChannelMask(spec.channelMask)
            .setEncoding(spec.encoding)
            .build();
    }

    public static int resolveTrackBufferBytes(String strategy) {
        if (STRATEGY_INCALL_MUSIC_STEREO_MEDIA.equals(strategy)
                || STRATEGY_ROOT_TINYMIX_MEDIA.equals(strategy)) {
            return STEREO_BUFFER_BYTES;
        }
        int minBuf = AudioTrack.getMinBufferSize(
            SAMPLE_RATE_HZ, AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT);
        return resolveTrackSpec(strategy, minBuf).bufferBytes;
    }

    /**
     * Strictly passive startup inspection (safe in {@code MODE_NORMAL}): inspects enumerated
     * {@code TYPE_TELEPHONY} devices, {@code dumpsys media.audio_policy}, and optional read-only
     * {@code audio_policy_configuration.xml} content without playing audio or writing HAL params.
     */
    public static StartupProbeResult probePassiveStartup(
            List<TelephonyDeviceDesc> telephonyDevices,
            String audioPolicyDump,
            String audioPolicyXml) {
        List<TelephonyDeviceDesc> devices = telephonyDevices == null
            ? Collections.emptyList()
            : telephonyDevices;
        String devSummary = summarizeTelephonyDevices(devices);
        List<ProbeRecord> probes = new ArrayList<>(3);

        if (devices.isEmpty()) {
            probes.add(new ProbeRecord(STRATEGY_INCALL_MUSIC_STEREO_MEDIA, STATUS_UNSUPPORTED,
                "No TYPE_TELEPHONY output device enumerated (" + devSummary + ")"));
            probes.add(new ProbeRecord(STRATEGY_INCALL_MUSIC_MONO_DIRECT, STATUS_UNSUPPORTED,
                "No TYPE_TELEPHONY output device enumerated (" + devSummary + ")"));
            probes.add(new ProbeRecord(STRATEGY_VOICE_TX_COMMUNICATION, STATUS_UNSUPPORTED,
                "No TYPE_TELEPHONY output device enumerated (" + devSummary + ")"));
            return new StartupProbeResult("", false, probes, devices);
        }

        PolicyInspection policy = inspectPolicy(audioPolicyDump, audioPolicyXml);

        // 1. Default baseline: incall_music_stereo_media
        if (policy.hasTelephonyTxIncallRoute && !policy.incallMusicMonoOnly) {
            probes.add(new ProbeRecord(STRATEGY_INCALL_MUSIC_STEREO_MEDIA, STATUS_READY,
                "Telephony Tx route supports stereo incall_music (" + devSummary + ")"));
            return new StartupProbeResult(STRATEGY_INCALL_MUSIC_STEREO_MEDIA, true, probes, devices);
        }

        if (!policy.hasTelephonyTxIncallRoute) {
            String missingDetail = policy.foundTelephonyTxRoute
                ? ("Telephony Tx route omits incall_music (sources: " + policy.telephonyTxSourcesSummary
                    + "; " + devSummary + ")")
                : ("No incall_music route to Telephony Tx detected (" + devSummary + ")");
            probes.add(new ProbeRecord(STRATEGY_INCALL_MUSIC_STEREO_MEDIA, STATUS_XML_ROUTE_MISSING, missingDetail));
            probes.add(new ProbeRecord(STRATEGY_INCALL_MUSIC_MONO_DIRECT, STATUS_XML_ROUTE_MISSING, missingDetail));
        } else {
            // incall_music is routed to Telephony Tx, but mixPort is mono-only!
            probes.add(new ProbeRecord(STRATEGY_INCALL_MUSIC_STEREO_MEDIA, STATUS_UNSUPPORTED,
                "incall_music mixPort requires CHANNEL_OUT_MONO (stereo unsupported; " + devSummary + ")"));
            probes.add(new ProbeRecord(STRATEGY_INCALL_MUSIC_MONO_DIRECT, STATUS_READY,
                "Telephony Tx route supports mono"
                    + (policy.incallMusicDirect ? "/direct" : "")
                    + " incall_music (" + devSummary + ")"));
            return new StartupProbeResult(STRATEGY_INCALL_MUSIC_MONO_DIRECT, true, probes, devices);
        }

        // 3. voice_tx_communication: NEVER probed via AudioTrack.play() in MODE_NORMAL!
        String vtxDetail = policy.hasVoiceTxSource
            ? ("Telephony Tx lists voice_tx; requires MODE_IN_CALL verification (passive startup skips MODE_NORMAL playback; "
                + devSummary + ")")
            : ("Requires MODE_IN_CALL verification (passive startup skips MODE_NORMAL playback; " + devSummary + ")");
        probes.add(new ProbeRecord(STRATEGY_VOICE_TX_COMMUNICATION, STATUS_REQUIRES_IN_CALL_VERIFICATION, vtxDetail));

        return new StartupProbeResult("", false, probes, devices);
    }

    static final class PolicyInspection {
        final boolean foundTelephonyTxRoute;
        final boolean hasTelephonyTxIncallRoute;
        final boolean hasVoiceTxSource;
        final boolean incallMusicMonoOnly;
        final boolean incallMusicDirect;
        final String telephonyTxSourcesSummary;

        PolicyInspection(boolean foundTelephonyTxRoute, boolean hasTelephonyTxIncallRoute,
                         boolean hasVoiceTxSource, boolean incallMusicMonoOnly,
                         boolean incallMusicDirect, String telephonyTxSourcesSummary) {
            this.foundTelephonyTxRoute = foundTelephonyTxRoute;
            this.hasTelephonyTxIncallRoute = hasTelephonyTxIncallRoute;
            this.hasVoiceTxSource = hasVoiceTxSource;
            this.incallMusicMonoOnly = incallMusicMonoOnly;
            this.incallMusicDirect = incallMusicDirect;
            this.telephonyTxSourcesSummary = telephonyTxSourcesSummary == null ? "" : telephonyTxSourcesSummary;
        }
    }

    static PolicyInspection inspectPolicy(String dump, String xml) {
        String dumpText = dump == null ? "" : dump;
        String cleanXml = xml == null ? "" : xml.replaceAll("<!--([\\s\\S]*?)-->", "");

        boolean dumpFoundTxRoute = false;
        boolean dumpHasIncallTx = false;
        boolean dumpHasVoiceTx = false;
        String dumpSources = "";

        if (!dumpText.isEmpty()) {
            Matcher sinkMatcher = Pattern.compile("(?m)^[^\\n]*Sink:\\s*\"?Telephony Tx\"?\\s*$").matcher(dumpText);
            Pattern boundaryPattern = Pattern.compile(
                "(?mi)(?:\\r?\\n\\r?\\n)|^(?:\\s*(?:-\\s*|\\d+\\.\\s*)?(?:Route\\s|Type:\\s*(?:Mix|Mux)|Mix;|Mux;|Sink:|-\\s*inputs:|Inputs\\b|Audio\\s+Patches\\b|Outputs\\b|Output\\s+profiles\\b|MixPorts\\b|Devices\\b))");
            while (sinkMatcher.find()) {
                dumpFoundTxRoute = true;
                int afterSink = sinkMatcher.end();
                if (afterSink < dumpText.length() && dumpText.charAt(afterSink) == '\r') afterSink++;
                if (afterSink < dumpText.length() && dumpText.charAt(afterSink) == '\n') afterSink++;
                if (afterSink >= dumpText.length()) continue;
                Matcher boundary = boundaryPattern.matcher(dumpText);
                boundary.region(afterSink, dumpText.length());
                int blockEnd = boundary.find() ? boundary.start() : dumpText.length();
                String routeBlock = dumpText.substring(afterSink, blockEnd);
                int sourcesIdx = routeBlock.toLowerCase(Locale.ROOT).indexOf("sources:");
                if (sourcesIdx < 0) continue;
                String sourcesRaw = routeBlock.substring(sourcesIdx + "sources:".length()).trim();
                int nl = sourcesRaw.indexOf('\n');
                String sourcesLine = (nl >= 0 ? sourcesRaw.substring(0, nl) : sourcesRaw).trim();
                if (dumpSources.isEmpty()) dumpSources = sourcesLine;
                String sourcesLower = routeBlock.substring(sourcesIdx).toLowerCase(Locale.ROOT);
                if (sourcesLower.contains("incall_music") || sourcesLower.contains("incall music")) {
                    dumpHasIncallTx = true;
                }
                if (sourcesLower.contains("voice_tx") || sourcesLower.contains("voice tx")) {
                    dumpHasVoiceTx = true;
                }
            }
        }

        boolean xmlFoundTxRoute = false;
        boolean xmlHasIncallTx = false;
        boolean xmlHasVoiceTx = false;
        String xmlSources = "";
        if (!cleanXml.isEmpty()) {
            Matcher xmlRoute = Pattern.compile(
                "<route\\b[^>]*\\bsink\\s*=\\s*\"Telephony Tx\"[^>]*>", Pattern.CASE_INSENSITIVE).matcher(cleanXml);
            while (xmlRoute.find()) {
                xmlFoundTxRoute = true;
                String tag = xmlRoute.group(0);
                Matcher srcAttr = Pattern.compile("\\bsources\\s*=\\s*\"([^\"]*)\"", Pattern.CASE_INSENSITIVE).matcher(tag);
                if (srcAttr.find()) {
                    String srcs = srcAttr.group(1).trim();
                    if (xmlSources.isEmpty()) xmlSources = srcs;
                    String srcsLower = srcs.toLowerCase(Locale.ROOT);
                    if (srcsLower.contains("incall_music") || srcsLower.contains("incall music")) {
                        xmlHasIncallTx = true;
                    }
                    if (srcsLower.contains("voice_tx") || srcsLower.contains("voice tx")) {
                        xmlHasVoiceTx = true;
                    }
                }
            }
        }

        boolean foundTxRoute = dumpFoundTxRoute || xmlFoundTxRoute;
        boolean hasVoiceTx = dumpHasVoiceTx || xmlHasVoiceTx;
        String sourcesSummary = !dumpSources.isEmpty() ? dumpSources : xmlSources;

        // Require positive Telephony Tx route confirmation (never infer from Speaker/orphaned flags).
        boolean hasIncallTx = false;
        if (dumpFoundTxRoute) {
            hasIncallTx = dumpHasIncallTx;
        } else if (xmlFoundTxRoute) {
            hasIncallTx = xmlHasIncallTx;
        }

        boolean[] maskAndDirect = inspectIncallMixPortCapabilities(dumpText, cleanXml);
        boolean monoOnly = maskAndDirect[0];
        boolean direct = maskAndDirect[1];

        return new PolicyInspection(foundTxRoute, hasIncallTx, hasVoiceTx, monoOnly, direct, sourcesSummary);
    }

    static boolean hasIncallFlagOrKeywordLegacy(String text) {
        if (text == null || text.isEmpty()) return false;
        String lower = text.toLowerCase(Locale.ROOT);
        return text.contains("AUDIO_OUTPUT_FLAG_INCALL_MUSIC")
            || text.contains("0x80000000")
            || text.contains("00010000")
            || lower.contains("incall_music");
    }

    /**
     * Inspects {@code incall_music*} mixPort/output profile declarations in XML and/or dumpsys
     * to determine whether only {@code AUDIO_CHANNEL_OUT_MONO} is supported (no stereo) and
     * whether {@code AUDIO_OUTPUT_FLAG_DIRECT} is declared.
     */
    private static boolean[] inspectIncallMixPortCapabilities(String dump, String xml) {
        boolean sawIncallSpecWithChannels = false;
        boolean sawStereo = false;
        boolean sawMono = false;
        boolean sawDirect = false;

        if (xml != null && !xml.isEmpty()) {
            Matcher mp = Pattern.compile("<mixPort\\b[^>]*/>|<mixPort\\b[^>]*(?<!/)>([\\s\\S]*?)</mixPort>",
                Pattern.CASE_INSENSITIVE).matcher(xml);
            while (mp.find()) {
                String block = mp.group(0);
                if (!block.toLowerCase(Locale.ROOT).contains("incall_music")) continue;
                if (block.contains("AUDIO_OUTPUT_FLAG_DIRECT")) sawDirect = true;
                boolean blockStereo = block.contains("AUDIO_CHANNEL_OUT_STEREO");
                boolean blockMono = block.contains("AUDIO_CHANNEL_OUT_MONO");
                if (blockStereo || blockMono) {
                    sawIncallSpecWithChannels = true;
                    if (blockStereo) sawStereo = true;
                    if (blockMono) sawMono = true;
                }
            }
        }

        if (dump != null && !dump.isEmpty()) {
            // Match bounded output profile blocks mentioning incall_music without bleeding into sibling ports.
            Matcher prof = Pattern.compile(
                "(?mi)^[^\\n]*(?:incall_music|AUDIO_OUTPUT_FLAG_INCALL_MUSIC)[^\\n]*(?:\\n(?!(?:\\s*(?:-\\s*output\\b|\\d+\\.\\s*Port\\s+ID:|Routes:|Inputs\\b|Audio\\s+Patches)))\\s{2,}[^\\n]+)*")
                .matcher(dump);
            while (prof.find()) {
                String block = prof.group(0);
                // Ignore Routes: / Sink: / Sources: lines which do not declare mixPort channelMasks.
                if (block.trim().startsWith("Sources:") || block.trim().startsWith("- Sources:")) {
                    continue;
                }
                if (block.contains("AUDIO_OUTPUT_FLAG_DIRECT") || block.contains("0x10001")) {
                    sawDirect = true;
                }
                boolean blockStereo = block.contains("AUDIO_CHANNEL_OUT_STEREO");
                boolean blockMono = block.contains("AUDIO_CHANNEL_OUT_MONO");
                if (blockStereo || blockMono) {
                    sawIncallSpecWithChannels = true;
                    if (blockStereo) sawStereo = true;
                    if (blockMono) sawMono = true;
                }
            }
        }

        boolean monoOnly = sawIncallSpecWithChannels && sawMono && !sawStereo;
        return new boolean[]{monoOnly, sawDirect};
    }
}
