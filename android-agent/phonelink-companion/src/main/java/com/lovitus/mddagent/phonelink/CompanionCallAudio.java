/*
 * Adapted from shellus/phonelink (commit 985c20a9, bridge/telephony/CallAudio.java)
 * Copyright (c) 2026 shellus — Licensed under the MIT License (retained in THIRD_PARTY_LICENSES.md).
 */
package com.lovitus.mddagent.phonelink;

import android.annotation.SuppressLint;
import android.content.Context;
import android.media.AudioAttributes;
import android.media.AudioDeviceInfo;
import android.media.AudioFormat;
import android.media.AudioManager;
import android.media.AudioRecord;
import android.media.AudioTrack;
import android.media.MediaRecorder;
import android.os.Build;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.ArrayBlockingQueue;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.TimeUnit;
import java.util.function.LongSupplier;
import java.util.function.Supplier;

/**
 * 16 kHz mono PCM16 cellular HAL audio adapter inside {@code :phonelink-companion}.
 *
 * <p>Hard guardrails (Milestone 5B / M55 / R4):
 * <ul>
 *   <li>Downlink uses {@link MediaRecorder.AudioSource#VOICE_DOWNLINK} exclusively — NEVER
 *       falls back to {@code MIC} or {@code VOICE_CALL}.</li>
 *   <li>Zero {@code AudioTrack.play()} in {@code MODE_NORMAL}: track creation and playback are
 *       deferred strictly until {@code MODE_IN_CALL}.</li>
 *   <li>Uplink supports ordered {@link UplinkAudioStrategy} modes ({@code incall_music_stereo_media}
 *       baseline, {@code incall_music_mono_direct}, and {@code MODE_IN_CALL}-only
 *       {@code voice_tx_communication}) into enumerated {@code AudioDeviceInfo.TYPE_TELEPHONY}
 *       outputs, strictly verifying {@code actual.getId() == preferred.id} AND
 *       {@link AudioPolicyRoute#supportsStrategy(String)} before unmuting.</li>
 *   <li>Mid-call route loss or strategy exhaustion fails closed, emits
 *       {@code onUplinkUnavailable("incall_music_unavailable")}, stops audio, and triggers terminal
 *       call teardown via {@code onFatalError("uplink_playback_failed")}.</li>
 *   <li>Bounded 5-frame (100 ms) drop-oldest uplink queue (never blocks Binder control calls).</li>
 * </ul>
 */
@SuppressLint("MissingPermission")
final class CompanionCallAudio {
    static final int SAMPLE_RATE_HZ = 16000;
    static final int FRAME_BYTES_16K = 640;
    static final int UPLINK_QUEUE_CAPACITY = 5; // 100 ms drop-oldest bound
    private static final long DEFAULT_VERIFY_TIMEOUT_MS = 5_000L;
    private static final long FALLBACK_VERIFY_TIMEOUT_MS = 2_000L;
    private static final short[] SILENCE_PREFILL_STEREO = new short[3200];
    private static final short[] SILENCE_PREFILL_MONO = new short[1600];

    interface Callbacks {
        void onDownlinkFrame(byte[] pcm640);
        void onUplinkUnavailable(String reason);
        void onFatalError(String reason);
        default void onStrategyVerified(String strategy, String status, String detail) {}
    }

    static final class TelephonyEndpoint {
        final int id;
        final AudioDeviceInfo device;

        TelephonyEndpoint(int id, AudioDeviceInfo device) {
            this.id = id;
            this.device = device;
        }
    }

    interface TrackHandle {
        int sessionId();
        boolean setPreferredEndpoint(TelephonyEndpoint endpoint);
        int routedDeviceType();
        int routedDeviceId();
        void setVolume(float vol);
        int write(short[] samples, int offset, int length, boolean blocking);
        void play();
        void release();
    }

    interface HalAdapter {
        boolean isAudioManagerAvailable();
        int getMode();
        List<TelephonyEndpoint> enumerateTelephonyOutputs();
        boolean initDownlinkRecord() throws SecurityException;
        boolean ensureDownlinkRecording();
        int readDownlink(byte[] buf, int offset, int length) throws IOException;
        void releaseDownlinkRecord();
        TrackHandle openTrack(String strategy, TelephonyEndpoint preferred,
                              List<TelephonyEndpoint> allEndpoints,
                              short[] prefillSilence) throws IOException;
    }

    private static final class AndroidTrackHandle implements TrackHandle {
        private final AudioTrack track;

        AndroidTrackHandle(AudioTrack track) {
            this.track = track;
        }

        @Override public int sessionId() {
            return track.getAudioSessionId();
        }

        @Override public boolean setPreferredEndpoint(TelephonyEndpoint endpoint) {
            return endpoint != null && endpoint.device != null && track.setPreferredDevice(endpoint.device);
        }

        @Override public int routedDeviceType() {
            AudioDeviceInfo info = track.getRoutedDevice();
            return info == null ? -1 : info.getType();
        }

        @Override public int routedDeviceId() {
            AudioDeviceInfo info = track.getRoutedDevice();
            return info == null ? -1 : info.getId();
        }

        @Override public void setVolume(float vol) {
            track.setVolume(vol);
        }

        @Override public int write(short[] samples, int offset, int length, boolean blocking) {
            return track.write(samples, offset, length,
                blocking ? AudioTrack.WRITE_BLOCKING : AudioTrack.WRITE_NON_BLOCKING);
        }

        @Override public void play() {
            track.play();
        }

        @Override public void release() {
            releaseAndroidTrack(track);
        }
    }

    private static final class AndroidHalAdapter implements HalAdapter {
        private final Context context;
        private volatile AudioRecord record;

        AndroidHalAdapter(Context context) {
            this.context = context;
        }

        @Override public boolean isAudioManagerAvailable() {
            return context != null && context.getSystemService(AudioManager.class) != null;
        }

        @Override public int getMode() {
            AudioManager am = context == null ? null : context.getSystemService(AudioManager.class);
            return am == null ? AudioManager.MODE_NORMAL : am.getMode();
        }

        @Override public List<TelephonyEndpoint> enumerateTelephonyOutputs() {
            AudioManager am = context == null ? null : context.getSystemService(AudioManager.class);
            List<AudioDeviceInfo> devices = UplinkAudioStrategy.enumerateTelephonyOutputs(am);
            if (devices.isEmpty()) return Collections.emptyList();
            List<TelephonyEndpoint> out = new ArrayList<>(devices.size());
            for (AudioDeviceInfo d : devices) {
                if (d != null) out.add(new TelephonyEndpoint(d.getId(), d));
            }
            return Collections.unmodifiableList(out);
        }

        @Override public boolean initDownlinkRecord() throws SecurityException {
            int minBuf = AudioRecord.getMinBufferSize(
                SAMPLE_RATE_HZ, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT);
            AudioRecord.Builder recordBuilder = new AudioRecord.Builder()
                .setAudioSource(MediaRecorder.AudioSource.VOICE_DOWNLINK)
                .setAudioFormat(new AudioFormat.Builder()
                    .setSampleRate(SAMPLE_RATE_HZ)
                    .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .build())
                .setBufferSizeInBytes(Math.max(4096, minBuf));
            if (Build.VERSION.SDK_INT >= 31) {
                recordBuilder.setContext(context);
            }
            AudioRecord built = recordBuilder.build();
            if (built.getState() != AudioRecord.STATE_INITIALIZED) {
                try { built.release(); } catch (Exception ignored) {}
                return false;
            }
            record = built;
            return true;
        }

        @Override public boolean ensureDownlinkRecording() {
            AudioRecord r = record;
            if (r == null) return false;
            if (r.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) {
                r.startRecording();
            }
            return true;
        }

        @Override public int readDownlink(byte[] buf, int offset, int length) throws IOException {
            AudioRecord r = record;
            if (r == null) throw new IOException("AudioRecord released");
            return r.read(buf, offset, length, AudioRecord.READ_BLOCKING);
        }

        @Override public void releaseDownlinkRecord() {
            AudioRecord r = record;
            record = null;
            if (r != null) {
                try { r.stop(); } catch (Exception ignored) {}
                try { r.release(); } catch (Exception ignored) {}
            }
        }

        @Override public TrackHandle openTrack(String strategy, TelephonyEndpoint preferred,
                                             List<TelephonyEndpoint> allEndpoints,
                                             short[] prefillSilence) throws IOException {
            boolean tinymixMode = UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA.equals(strategy);
            if ((UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION.equals(strategy) || tinymixMode)
                    && getMode() != AudioManager.MODE_IN_CALL) {
                throw new IOException(strategy + " requires MODE_IN_CALL");
            }
            AudioAttributes attrs = UplinkAudioStrategy.buildAudioAttributes(strategy);
            AudioFormat fmt = UplinkAudioStrategy.buildAudioFormat(strategy);
            int bufBytes = UplinkAudioStrategy.resolveTrackBufferBytes(strategy);
            AudioTrack result = new AudioTrack.Builder()
                .setAudioAttributes(attrs)
                .setAudioFormat(fmt)
                .setBufferSizeInBytes(bufBytes)
                .setTransferMode(AudioTrack.MODE_STREAM)
                .build();
            AndroidTrackHandle handle = new AndroidTrackHandle(result);
            try {
                handle.setVolume(0f);
                if (!tinymixMode && !handle.setPreferredEndpoint(preferred)) {
                    throw new IOException("Telephony TX preference rejected for id="
                        + (preferred == null ? -1 : preferred.id));
                }
                int pre = handle.write(prefillSilence, 0, prefillSilence.length, false);
                if (pre < 0) throw new IOException("Telephony TX prefill failed: " + pre);
                handle.play();
                return handle;
            } catch (Exception ex) {
                handle.release();
                throw ex instanceof IOException ? (IOException) ex : new IOException(ex);
            }
        }
    }

    private final HalAdapter hal;
    private final Supplier<String> audioPolicyDumper;
    private final Callbacks callbacks;
    private final String initialStrategy;
    private final boolean hostTinymixConfirmed;
    private final LongSupplier clockMs;
    private final long defaultVerifyTimeoutMs;
    private final long fallbackVerifyTimeoutMs;
    private final ArrayBlockingQueue<byte[]> uplinkQueue = new ArrayBlockingQueue<>(UPLINK_QUEUE_CAPACITY);

    private volatile boolean running;
    private volatile boolean downlinkReady;
    private volatile boolean uplinkVerified;
    private volatile boolean uplinkFailed;
    private volatile TrackHandle track;
    private volatile List<TelephonyEndpoint> telephonyOutputs = Collections.emptyList();
    private volatile TelephonyEndpoint preferredTx;
    private volatile String activeStrategy;
    private volatile short[] activePrefillSilence = SILENCE_PREFILL_STEREO;
    private volatile int trackSessionId = -1;
    private volatile boolean recordStarted;
    private Thread captureThread;
    private Thread playbackThread;

    CompanionCallAudio(Context context, Supplier<String> audioPolicyDumper, Callbacks callbacks) {
        this(context, audioPolicyDumper, callbacks, UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA, false);
    }

    CompanionCallAudio(Context context, Supplier<String> audioPolicyDumper, Callbacks callbacks,
                       String initialStrategy) {
        this(context, audioPolicyDumper, callbacks, initialStrategy, false);
    }

    CompanionCallAudio(Context context, Supplier<String> audioPolicyDumper, Callbacks callbacks,
                       String initialStrategy, boolean hostTinymixConfirmed) {
        this(new AndroidHalAdapter(context), audioPolicyDumper, callbacks, initialStrategy,
            hostTinymixConfirmed, System::currentTimeMillis, DEFAULT_VERIFY_TIMEOUT_MS, FALLBACK_VERIFY_TIMEOUT_MS);
    }

    CompanionCallAudio(HalAdapter hal, Supplier<String> audioPolicyDumper, Callbacks callbacks,
                       String initialStrategy, LongSupplier clockMs,
                       long defaultVerifyTimeoutMs, long fallbackVerifyTimeoutMs) {
        this(hal, audioPolicyDumper, callbacks, initialStrategy, false,
            clockMs, defaultVerifyTimeoutMs, fallbackVerifyTimeoutMs);
    }

    CompanionCallAudio(HalAdapter hal, Supplier<String> audioPolicyDumper, Callbacks callbacks,
                       String initialStrategy, boolean hostTinymixConfirmed, LongSupplier clockMs,
                       long defaultVerifyTimeoutMs, long fallbackVerifyTimeoutMs) {
        this.hal = hal;
        this.audioPolicyDumper = audioPolicyDumper;
        this.callbacks = callbacks;
        this.initialStrategy = UplinkAudioStrategy.isValidStrategy(initialStrategy)
            ? initialStrategy
            : UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA;
        this.hostTinymixConfirmed = hostTinymixConfirmed;
        this.activeStrategy = this.initialStrategy;
        this.clockMs = clockMs == null ? System::currentTimeMillis : clockMs;
        this.defaultVerifyTimeoutMs = Math.max(50L, defaultVerifyTimeoutMs);
        this.fallbackVerifyTimeoutMs = Math.max(50L, fallbackVerifyTimeoutMs);
    }

    synchronized CompanionVoiceController.AudioStartResult start() {
        if (hal == null || !hal.isAudioManagerAvailable()) {
            return new CompanionVoiceController.AudioStartResult(false, false, "audio_manager_unavailable");
        }
        List<TelephonyEndpoint> txDevices = hal.enumerateTelephonyOutputs();
        boolean tinymixMode = UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA.equals(initialStrategy);
        if (txDevices.isEmpty() && !tinymixMode) {
            return new CompanionVoiceController.AudioStartResult(false, false, "telephony_tx_device_unavailable");
        }
        try {
            if (!hal.initDownlinkRecord()) {
                stop();
                return new CompanionVoiceController.AudioStartResult(false, false, "capture_audio_output_unavailable");
            }
            // Downlink AudioRecord is initialized; any subsequent failure belongs strictly to uplink.
            downlinkReady = true;
            telephonyOutputs = txDevices.isEmpty() && tinymixMode
                ? Collections.singletonList(new TelephonyEndpoint(-1, null))
                : txDevices;
            preferredTx = telephonyOutputs.get(0);
            activeStrategy = initialStrategy;
            if (hal.getMode() == AudioManager.MODE_IN_CALL) {
                recordStarted = hal.ensureDownlinkRecording();
            } else {
                recordStarted = false;
            }
            // Zero AudioTrack.play() in MODE_NORMAL: track creation happens strictly in MODE_IN_CALL inside playbackLoop.
            track = null;
            trackSessionId = -1;
            uplinkVerified = false;
            uplinkFailed = false;
            running = true;

            captureThread = new Thread(this::captureLoop, "mdd-pl-downlink");
            playbackThread = new Thread(this::playbackLoop, "mdd-pl-uplink");
            captureThread.setDaemon(true);
            playbackThread.setDaemon(true);
            captureThread.start();
            playbackThread.start();

            return new CompanionVoiceController.AudioStartResult(true, true, "");
        } catch (SecurityException sec) {
            stop();
            return new CompanionVoiceController.AudioStartResult(false, false, "capture_audio_output_unavailable");
        } catch (Exception ex) {
            boolean dl = downlinkReady;
            stop();
            return new CompanionVoiceController.AudioStartResult(dl, false,
                dl ? "incall_music_unavailable" : "capture_audio_output_unavailable");
        }
    }

    void offerUplinkFrame(byte[] pcm640) {
        if (!running || uplinkFailed || pcm640 == null || pcm640.length != FRAME_BYTES_16K) return;
        byte[] copy = pcm640.clone();
        while (!uplinkQueue.offer(copy)) {
            uplinkQueue.poll(); // drop oldest to keep <= 100 ms latency
        }
    }

    static short[] buildPrefillSilence(String strategy, int bufferBytes) {
        if (UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA.equals(strategy)
                || UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA.equals(strategy)) {
            return SILENCE_PREFILL_STEREO;
        }
        int samples = Math.max(1600, bufferBytes / 2);
        return samples == SILENCE_PREFILL_MONO.length ? SILENCE_PREFILL_MONO : new short[samples];
    }

    static short[] convertPcm16kToTrackSamples(byte[] mono, String strategy) {
        boolean isMono = !UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA.equals(strategy)
            && !UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA.equals(strategy);
        short[] out = isMono ? new short[320] : new short[640];
        if (mono != null && mono.length == FRAME_BYTES_16K) {
            for (int i = 0; i < 320; i++) {
                short sample = (short) ((mono[2 * i] & 0xff) | (mono[2 * i + 1] << 8));
                if (isMono) {
                    out[i] = sample;
                } else {
                    out[2 * i] = sample;
                    out[2 * i + 1] = sample;
                }
            }
        }
        return out;
    }

    private void captureLoop() {
        byte[] frame = new byte[FRAME_BYTES_16K];
        try {
            while (running) {
                if (hal.getMode() != AudioManager.MODE_IN_CALL) {
                    Thread.sleep(20L);
                    continue;
                }
                if (!recordStarted) {
                    synchronized (this) {
                        if (!running) return;
                        recordStarted = hal.ensureDownlinkRecording();
                        if (!recordStarted) return;
                    }
                }
                int off = 0;
                boolean modeLeft = false;
                while (running && off < frame.length) {
                    int n = hal.readDownlink(frame, off, frame.length - off);
                    if (n <= 0) {
                        if (!running) return;
                        if (hal.getMode() != AudioManager.MODE_IN_CALL) {
                            modeLeft = true;
                            break;
                        }
                        throw new IOException("Downlink capture read error: " + n);
                    }
                    off += n;
                }
                if (modeLeft) {
                    Thread.sleep(20L);
                    continue;
                }
                if (running && off == frame.length && callbacks != null) {
                    callbacks.onDownlinkFrame(frame.clone());
                }
            }
        } catch (InterruptedException ignored) {
            Thread.currentThread().interrupt();
        } catch (Exception ex) {
            if (running) {
                stop();
                if (callbacks != null) callbacks.onFatalError("downlink_capture_failed");
            }
        }
    }

    /**
     * Non-blocking single-in-flight poller for {@code dumpsys media.audio_policy} so
     * {@code playbackThread} never stalls past the 100 ms (6400-byte) AudioTrack ring buffer
     * while a slow Android 11 {@code UiAutomation} shell dump (200-650 ms) runs.
     */
    static final class AsyncPolicyPoller {
        private static final long RETRY_INTERVAL_MS = 100L;

        private final Supplier<String> dumper;
        private CompletableFuture<String> pendingDump;
        private long nextCheckMs = 0L;

        AsyncPolicyPoller(Supplier<String> dumper) {
            this.dumper = dumper;
        }

        void reset() {
            pendingDump = null;
            nextCheckMs = 0L;
        }

        boolean poll(long nowMs, int sessionId) {
            return poll(nowMs, sessionId, UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA);
        }

        boolean poll(long nowMs, int sessionId, String strategy) {
            if (pendingDump != null && pendingDump.isDone()) {
                String dump = pendingDump.getNow("");
                pendingDump = null;
                nextCheckMs = nowMs + RETRY_INTERVAL_MS;
                return AudioPolicyRoute.find(dump, sessionId).supportsStrategy(strategy);
            }
            if (pendingDump == null && nowMs >= nextCheckMs) {
                final CompletableFuture<String> future = new CompletableFuture<>();
                pendingDump = future;
                if (dumper == null) {
                    future.complete("");
                } else {
                    Thread probe = new Thread(() -> {
                        String result = "";
                        try {
                            String raw = dumper.get();
                            result = raw == null ? "" : raw;
                        } catch (Throwable ignored) {
                        } finally {
                            future.complete(result);
                        }
                    }, "mdd-pl-policy-probe");
                    probe.setDaemon(true);
                    probe.start();
                }
            }
            return false;
        }
    }

    private void playbackLoop() {
        List<String> attemptOrder = UplinkAudioStrategy.buildInCallAttemptOrder(initialStrategy);
        int strategyIdx = 0;
        int deviceIdx = 0;
        long verifyDeadline = 0L;
        AsyncPolicyPoller policyPoller = new AsyncPolicyPoller(audioPolicyDumper);
        boolean routed = false;
        try {
            while (running && !uplinkFailed) {
                int mode = hal.getMode();
                if (mode != AudioManager.MODE_IN_CALL) {
                    // Leaving MODE_IN_CALL invalidates verification & mutes/releases any live track.
                    if (track != null || uplinkVerified || routed) {
                        synchronized (this) {
                            releaseTrackHandle(track);
                            track = null;
                            trackSessionId = -1;
                        }
                        uplinkVerified = false;
                        routed = false;
                        verifyDeadline = 0L;
                        uplinkQueue.clear();
                        policyPoller.reset();
                    }
                    Thread.sleep(10L);
                    continue;
                }

                if (track == null) {
                    if (strategyIdx >= attemptOrder.size()) {
                        failUplinkClosed(UplinkAudioStrategy.STATUS_FAILED,
                            "All uplink strategies exhausted in MODE_IN_CALL");
                        return;
                    }
                    String candidateStrategy = attemptOrder.get(strategyIdx);
                    List<TelephonyEndpoint> eps = telephonyOutputs;
                    if (eps == null || eps.isEmpty() || deviceIdx >= eps.size()) {
                        strategyIdx++;
                        deviceIdx = 0;
                        continue;
                    }
                    TelephonyEndpoint candidateEp = eps.get(deviceIdx);
                    activeStrategy = candidateStrategy;
                    preferredTx = candidateEp;
                    short[] prefill = buildPrefillSilence(candidateStrategy,
                        (UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_STEREO_MEDIA.equals(candidateStrategy)
                                || UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA.equals(candidateStrategy))
                            ? UplinkAudioStrategy.STEREO_BUFFER_BYTES
                            : UplinkAudioStrategy.MONO_MIN_BUFFER_BYTES);
                    try {
                        TrackHandle opened;
                        synchronized (this) {
                            if (!running) return;
                            opened = hal.openTrack(candidateStrategy, candidateEp, eps, prefill);
                            track = opened;
                            trackSessionId = opened.sessionId();
                            activePrefillSilence = prefill;
                        }
                        verifyDeadline = 0L;
                        uplinkVerified = false;
                        policyPoller.reset();
                    } catch (Exception openEx) {
                        String detail = "Failed opening " + candidateStrategy + " on id=" + candidateEp.id;
                        if (callbacks != null) {
                            callbacks.onStrategyVerified(candidateStrategy, UplinkAudioStrategy.STATUS_FAILED, detail);
                        }
                        if (deviceIdx + 1 < eps.size()) {
                            deviceIdx++;
                        } else {
                            strategyIdx++;
                            deviceIdx = 0;
                        }
                        continue;
                    }
                }

                TrackHandle cur = track;
                TelephonyEndpoint expectedEp = preferredTx;
                if (cur == null || expectedEp == null) return;

                boolean tinymixMode = UplinkAudioStrategy.STRATEGY_ROOT_TINYMIX_MEDIA.equals(activeStrategy);
                if (tinymixMode) {
                    if (!hostTinymixConfirmed) {
                        cur.setVolume(0f);
                        failUplinkClosed(UplinkAudioStrategy.STATUS_FAILED,
                            "Host did not confirm allowlisted tinymix Incall_Music controls ON; refusing unmuted speaker playback");
                        return;
                    }
                    if (!uplinkVerified) {
                        uplinkVerified = true;
                        if (callbacks != null) {
                            callbacks.onStrategyVerified(activeStrategy,
                                UplinkAudioStrategy.STATUS_REQUIRES_IN_CALL_VERIFICATION,
                                "Active MODE_IN_CALL media playback with host-confirmed tinymix uplink");
                        }
                    }
                    routed = true;
                    cur.setVolume(0.65f);
                    byte[] mono = uplinkQueue.poll(20L, TimeUnit.MILLISECONDS);
                    short[] samples = convertPcm16kToTrackSamples(mono, activeStrategy);
                    int off = 0;
                    while (running && off < samples.length) {
                        int n = cur.write(samples, off, samples.length - off, true);
                        if (n <= 0) throw new IOException("Root tinymix media write failed: " + n);
                        off += n;
                    }
                    continue;
                }

                int routeType = cur.routedDeviceType();
                int routeId = cur.routedDeviceId();
                boolean safe = routeType == AudioDeviceInfo.TYPE_TELEPHONY
                    && (expectedEp.id <= 0 || routeId == expectedEp.id);

                if (!safe) {
                    cur.setVolume(0f);
                    if (routed) {
                        // Mid-call route hijack after verified audio went live -> terminal teardown!
                        failUplinkClosed(
                            UplinkAudioStrategy.STATUS_ROUTED_NON_TELEPHONY,
                            "Mid-call Telephony TX route hijacked (deviceType=" + routeType
                                + ", deviceId=" + routeId + ", expectedId=" + expectedEp.id + ")");
                        return;
                    }
                    long now = clockMs.getAsLong();
                    boolean hasMoreCandidates = (deviceIdx + 1 < telephonyOutputs.size())
                        || (strategyIdx + 1 < attemptOrder.size());
                    if (verifyDeadline == 0L) {
                        verifyDeadline = now + (hasMoreCandidates ? fallbackVerifyTimeoutMs : defaultVerifyTimeoutMs);
                    }
                    if (now > verifyDeadline) {
                        String detail = "Routed to non-matching output (deviceType=" + routeType
                            + ", deviceId=" + routeId + ", expectedId=" + expectedEp.id + ")";
                        if (callbacks != null) {
                            callbacks.onStrategyVerified(activeStrategy,
                                UplinkAudioStrategy.STATUS_ROUTED_NON_TELEPHONY, detail);
                        }
                        synchronized (this) {
                            releaseTrackHandle(track);
                            track = null;
                            trackSessionId = -1;
                        }
                        policyPoller.reset();
                        verifyDeadline = 0L;
                        if (deviceIdx + 1 < telephonyOutputs.size()) {
                            deviceIdx++;
                            continue;
                        }
                        if (strategyIdx + 1 < attemptOrder.size()) {
                            strategyIdx++;
                            deviceIdx = 0;
                            continue;
                        }
                        failUplinkClosed(UplinkAudioStrategy.STATUS_ROUTED_NON_TELEPHONY, detail);
                        return;
                    }
                    Thread.sleep(10L);
                    continue;
                }

                if (!uplinkVerified) {
                    cur.setVolume(0f);
                    short[] prefill = activePrefillSilence;
                    cur.write(prefill, 0, prefill.length, false);
                    long now = clockMs.getAsLong();
                    boolean hasMoreCandidates = (deviceIdx + 1 < telephonyOutputs.size())
                        || (strategyIdx + 1 < attemptOrder.size());
                    if (verifyDeadline == 0L) {
                        verifyDeadline = now + (hasMoreCandidates ? fallbackVerifyTimeoutMs : defaultVerifyTimeoutMs);
                    }
                    uplinkVerified = policyPoller.poll(now, trackSessionId, activeStrategy);
                    if (!uplinkVerified) {
                        if (now > verifyDeadline) {
                            String detail = "AudioPolicyRoute verification timed out for "
                                + activeStrategy + " (id=" + expectedEp.id + ")";
                            if (callbacks != null) {
                                callbacks.onStrategyVerified(activeStrategy, UplinkAudioStrategy.STATUS_FAILED, detail);
                            }
                            synchronized (this) {
                                releaseTrackHandle(track);
                                track = null;
                                trackSessionId = -1;
                            }
                            policyPoller.reset();
                            verifyDeadline = 0L;
                            if (deviceIdx + 1 < telephonyOutputs.size()) {
                                deviceIdx++;
                                continue;
                            }
                            if (strategyIdx + 1 < attemptOrder.size()) {
                                strategyIdx++;
                                deviceIdx = 0;
                                continue;
                            }
                            failUplinkClosed(UplinkAudioStrategy.STATUS_FAILED, detail);
                            return;
                        }
                        Thread.sleep(10L);
                        continue;
                    }
                    if (callbacks != null) {
                        callbacks.onStrategyVerified(activeStrategy, UplinkAudioStrategy.STATUS_READY,
                            "Verified TYPE_TELEPHONY (id=" + expectedEp.id + ") + AudioPolicyRoute for "
                                + activeStrategy);
                    }
                }

                routed = true;
                cur.setVolume(0.65f);
                byte[] mono = uplinkQueue.poll(20L, TimeUnit.MILLISECONDS);
                short[] samples = convertPcm16kToTrackSamples(mono, activeStrategy);
                int off = 0;
                while (running && off < samples.length) {
                    int n = cur.write(samples, off, samples.length - off, true);
                    if (n <= 0) throw new IOException("Telephony TX write failed: " + n);
                    off += n;
                }
            }
        } catch (InterruptedException ignored) {
            Thread.currentThread().interrupt();
        } catch (Exception ex) {
            if (running) {
                stop();
                if (callbacks != null) callbacks.onFatalError("uplink_playback_failed");
            }
        }
    }

    private void failUplinkClosed(String status, String detail) {
        uplinkFailed = true;
        uplinkVerified = false;
        uplinkQueue.clear();
        if (callbacks != null) {
            callbacks.onStrategyVerified(activeStrategy, status, detail);
            callbacks.onUplinkUnavailable("incall_music_unavailable");
        }
        stop();
        if (callbacks != null) {
            callbacks.onFatalError("uplink_playback_failed");
        }
    }

    synchronized void stop() {
        running = false;
        downlinkReady = false;
        uplinkVerified = false;
        uplinkFailed = true;
        recordStarted = false;
        uplinkQueue.clear();
        if (captureThread != null && captureThread != Thread.currentThread()) {
            captureThread.interrupt();
        }
        if (playbackThread != null && playbackThread != Thread.currentThread()) {
            playbackThread.interrupt();
        }
        if (hal != null) {
            hal.releaseDownlinkRecord();
        }
        releaseTrackHandle(track);
        track = null;
        trackSessionId = -1;
    }

    private static void releaseTrackHandle(TrackHandle handle) {
        if (handle == null) return;
        try { handle.setVolume(0f); } catch (Exception ignored) {}
        try { handle.release(); } catch (Exception ignored) {}
    }

    private static void releaseAndroidTrack(AudioTrack t) {
        if (t == null) return;
        try { t.setVolume(0f); } catch (Exception ignored) {}
        try { t.stop(); } catch (Exception ignored) {}
        try { t.release(); } catch (Exception ignored) {}
    }
}
