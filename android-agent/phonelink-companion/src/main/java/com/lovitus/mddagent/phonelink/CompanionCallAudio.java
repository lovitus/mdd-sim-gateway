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

import java.io.IOException;
import java.util.concurrent.ArrayBlockingQueue;
import java.util.concurrent.TimeUnit;
import java.util.function.Supplier;

/**
 * 16 kHz mono PCM16 cellular HAL audio adapter inside {@code :phonelink-companion}.
 *
 * <p>Hard guardrails (Milestone 5B / M55):
 * <ul>
 *   <li>Downlink uses {@link MediaRecorder.AudioSource#VOICE_DOWNLINK} exclusively — NEVER
 *       falls back to {@code MIC} or {@code VOICE_CALL}.</li>
 *   <li>Uplink duplicates 16 kHz mono (640 B) to stereo into {@code AudioDeviceInfo.TYPE_TELEPHONY}
 *       and verifies {@link AudioPolicyRoute#injectable()} ({@code AUDIO_OUTPUT_FLAG_INCALL_MUSIC})
 *       before reporting {@code uplink_ready=true}.</li>
 *   <li>Replaces upstream's silent {@code degradeUplinkOnly()} fallback with explicit
 *       {@code incall_music_unavailable} capability reporting.</li>
 *   <li>Bounded 5-frame (100 ms) drop-oldest uplink queue (never blocks Binder control calls).</li>
 * </ul>
 */
@SuppressLint("MissingPermission")
final class CompanionCallAudio {
    static final int SAMPLE_RATE_HZ = 16000;
    static final int FRAME_BYTES_16K = 640;
    static final int UPLINK_QUEUE_CAPACITY = 5; // 100 ms drop-oldest bound

    interface Callbacks {
        void onDownlinkFrame(byte[] pcm640);
        void onUplinkUnavailable(String reason);
        void onFatalError(String reason);
    }

    private final Context context;
    private final Supplier<String> audioPolicyDumper;
    private final Callbacks callbacks;
    private final ArrayBlockingQueue<byte[]> uplinkQueue = new ArrayBlockingQueue<>(UPLINK_QUEUE_CAPACITY);

    private volatile boolean running;
    private volatile boolean downlinkReady;
    private volatile boolean uplinkVerified;
    private volatile boolean uplinkFailed;
    private volatile AudioRecord record;
    private volatile AudioTrack track;
    private volatile AudioDeviceInfo preferredTx;
    private volatile int trackSessionId = -1;
    private volatile boolean openedInCall;
    private volatile boolean recordStarted;
    private Thread captureThread;
    private Thread playbackThread;

    CompanionCallAudio(Context context, Supplier<String> audioPolicyDumper, Callbacks callbacks) {
        this.context = context;
        this.audioPolicyDumper = audioPolicyDumper;
        this.callbacks = callbacks;
    }

    synchronized CompanionVoiceController.AudioStartResult start() {
        AudioManager am = context.getSystemService(AudioManager.class);
        if (am == null) {
            return new CompanionVoiceController.AudioStartResult(false, false, "audio_manager_unavailable");
        }
        AudioDeviceInfo tx = null;
        for (AudioDeviceInfo d : am.getDevices(AudioManager.GET_DEVICES_OUTPUTS)) {
            if (d.getType() == AudioDeviceInfo.TYPE_TELEPHONY) {
                tx = d;
                break;
            }
        }
        if (tx == null) {
            return new CompanionVoiceController.AudioStartResult(false, false, "telephony_tx_device_unavailable");
        }
        try {
            int minBuf = AudioRecord.getMinBufferSize(
                SAMPLE_RATE_HZ, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT);
            record = new AudioRecord.Builder()
                .setContext(context)
                .setAudioSource(MediaRecorder.AudioSource.VOICE_DOWNLINK)
                .setAudioFormat(new AudioFormat.Builder()
                    .setSampleRate(SAMPLE_RATE_HZ)
                    .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .build())
                .setBufferSizeInBytes(Math.max(4096, minBuf))
                .build();
            if (record.getState() != AudioRecord.STATE_INITIALIZED) {
                stop();
                return new CompanionVoiceController.AudioStartResult(false, false, "capture_audio_output_unavailable");
            }
            preferredTx = tx;
            openedInCall = am.getMode() == AudioManager.MODE_IN_CALL;
            track = openTelephonyTxTrack(tx);
            if (openedInCall) {
                record.startRecording();
                recordStarted = true;
            } else {
                recordStarted = false;
            }
            downlinkReady = true;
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

    private AudioTrack openTelephonyTxTrack(AudioDeviceInfo tx) throws IOException {
        AudioTrack result = new AudioTrack.Builder()
            .setAudioAttributes(new AudioAttributes.Builder()
                .setUsage(AudioAttributes.USAGE_MEDIA)
                .setContentType(AudioAttributes.CONTENT_TYPE_MUSIC)
                .build())
            .setAudioFormat(new AudioFormat.Builder()
                .setSampleRate(SAMPLE_RATE_HZ)
                .setChannelMask(AudioFormat.CHANNEL_OUT_STEREO)
                .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                .build())
            .setBufferSizeInBytes(6400)
            .setTransferMode(AudioTrack.MODE_STREAM)
            .build();
        try {
            result.setVolume(0f);
            if (!result.setPreferredDevice(tx)) {
                throw new IOException("Telephony TX preference rejected");
            }
            int pre = result.write(new short[3200], 0, 3200, AudioTrack.WRITE_NON_BLOCKING);
            if (pre < 0) throw new IOException("Telephony TX prefill failed: " + pre);
            result.play();
            trackSessionId = result.getAudioSessionId();
            return result;
        } catch (Exception ex) {
            releaseTrack(result);
            throw ex instanceof IOException ? (IOException) ex : new IOException(ex);
        }
    }

    private void captureLoop() {
        byte[] frame = new byte[FRAME_BYTES_16K];
        AudioManager am = context.getSystemService(AudioManager.class);
        try {
            while (running) {
                if (am == null || am.getMode() != AudioManager.MODE_IN_CALL) {
                    Thread.sleep(20L);
                    continue;
                }
                AudioRecord r = record;
                if (r == null) return;
                if (!recordStarted || r.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) {
                    synchronized (this) {
                        r = record;
                        if (!running || r == null) return;
                        if (!recordStarted || r.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) {
                            r.startRecording();
                            recordStarted = true;
                        }
                    }
                }
                int off = 0;
                boolean modeLeft = false;
                while (running && off < frame.length) {
                    r = record;
                    if (r == null) return;
                    int n = r.read(frame, off, frame.length - off, AudioRecord.READ_BLOCKING);
                    if (n <= 0) {
                        if (!running) return;
                        if (am.getMode() != AudioManager.MODE_IN_CALL) {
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

    private void playbackLoop() {
        long verifyDeadline = 0L;
        long nextCheck = 0L;
        boolean routed = false;
        AudioManager am = context.getSystemService(AudioManager.class);
        try {
            while (running && !uplinkFailed) {
                int mode = am == null ? AudioManager.MODE_NORMAL : am.getMode();
                if (mode == AudioManager.MODE_IN_CALL && !openedInCall) {
                    synchronized (this) {
                        if (!running) return;
                        releaseTrack(track);
                        track = openTelephonyTxTrack(preferredTx);
                        openedInCall = true;
                    }
                }
                AudioTrack cur = track;
                if (cur == null) return;
                AudioDeviceInfo actual = cur.getRoutedDevice();
                int routeType = actual == null ? -1 : actual.getType();
                boolean safe = mode == AudioManager.MODE_IN_CALL && routeType == AudioDeviceInfo.TYPE_TELEPHONY;
                if (!safe) {
                    cur.setVolume(0f);
                    if (routed) throw new IOException("Telephony TX route changed mid-call");
                    Thread.sleep(10L);
                    continue;
                }
                if (!uplinkVerified) {
                    long now = System.currentTimeMillis();
                    if (verifyDeadline == 0L) verifyDeadline = now + 5_000L;
                    if (now >= nextCheck) {
                        String dump = audioPolicyDumper == null ? "" : audioPolicyDumper.get();
                        AudioPolicyRoute route = AudioPolicyRoute.find(dump, trackSessionId);
                        uplinkVerified = route.injectable();
                        nextCheck = now + 100L;
                    }
                    if (!uplinkVerified) {
                        if (now > verifyDeadline) {
                            uplinkFailed = true;
                            uplinkQueue.clear();
                            synchronized (this) {
                                releaseTrack(track);
                                track = null;
                            }
                            if (callbacks != null) callbacks.onUplinkUnavailable("incall_music_unavailable");
                            return;
                        }
                        Thread.sleep(10L);
                        continue;
                    }
                }
                routed = true;
                cur.setVolume(0.65f);
                byte[] mono = uplinkQueue.poll(20L, TimeUnit.MILLISECONDS);
                short[] stereo = new short[640];
                if (mono != null && mono.length == FRAME_BYTES_16K) {
                    for (int i = 0; i < 320; i++) {
                        short sample = (short) ((mono[2 * i] & 0xff) | (mono[2 * i + 1] << 8));
                        stereo[2 * i] = sample;
                        stereo[2 * i + 1] = sample;
                    }
                }
                int off = 0;
                while (running && off < stereo.length) {
                    int n = cur.write(stereo, off, stereo.length - off, AudioTrack.WRITE_BLOCKING);
                    if (n <= 0) throw new IOException("Telephony TX write failed: " + n);
                    off += n;
                }
            }
        } catch (Exception ex) {
            if (running) {
                stop();
                if (callbacks != null) callbacks.onFatalError("uplink_playback_failed");
            }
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
        if (record != null) {
            try { record.stop(); } catch (Exception ignored) {}
            try { record.release(); } catch (Exception ignored) {}
            record = null;
        }
        releaseTrack(track);
        track = null;
    }

    private static void releaseTrack(AudioTrack t) {
        if (t == null) return;
        try { t.setVolume(0f); } catch (Exception ignored) {}
        try { t.stop(); } catch (Exception ignored) {}
        try { t.release(); } catch (Exception ignored) {}
    }
}
