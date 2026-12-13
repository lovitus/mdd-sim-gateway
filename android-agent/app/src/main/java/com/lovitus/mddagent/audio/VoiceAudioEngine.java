package com.lovitus.mddagent.audio;

import android.annotation.SuppressLint;
import android.content.Context;
import android.media.AudioAttributes;
import android.media.AudioDeviceInfo;
import android.media.AudioFocusRequest;
import android.media.AudioFormat;
import android.media.AudioManager;
import android.media.AudioRecord;
import android.media.AudioTrack;
import android.media.MediaRecorder;
import android.media.audiofx.AcousticEchoCanceler;
import android.media.audiofx.NoiseSuppressor;
import android.os.Build;
import android.os.SystemClock;

import java.io.IOException;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Shared full-duplex voice audio engine (8kHz/16kHz PCM16LE, 20ms frames) encapsulating
 * AudioRecord, AudioTrack, AcousticEchoCanceler, NoiseSuppressor, AudioFocusRequest,
 * pre-allocated frame scratch buffers, and API 31+ communication device / Bluetooth routing.
 */
public final class VoiceAudioEngine implements AutoCloseable {
    public enum AudioRoute {
        EARPIECE,
        SPEAKER,
        BLUETOOTH
    }

    public interface Callbacks {
        void onUplinkFrame(byte[] pcm, int length, int sampleRate, boolean muted);
        default void onPlaybackFrame(boolean realFrame) {}
        default void onAudioStateChanged() {}
        default void onTransientFocusLoss() {}
        default void onFocusRegained() {}
        default void onPermanentFocusLoss() {}
        default void onCaptureError() {}
        default void onPlaybackError() {}
    }

    private static final byte[] SILENCE_8K = new byte[320];
    private static final byte[] SILENCE_16K = new byte[640];
    private static final int DEFAULT_SLOT_BYTES = 640;
    private static final int MAX_DOWNLINK_FRAME_BYTES = 4096;

    private final boolean hardwareEnabled;
    private final AudioManager audioManager;
    private final AudioAttributes attributes;
    private final AudioFocusRequest focusRequest;
    private final Object ringLock = new Object();
    private final int ringCapacity;
    private final byte[][] ringSlots;
    private final int[] ringLengths;
    private int ringHead;
    private int ringTail;
    private int ringCount;
    private final Callbacks callbacks;
    private final AtomicBoolean closed = new AtomicBoolean();
    private final Object hwLock = new Object();

    private volatile int sampleRate = 8000;
    private volatile boolean active;
    private volatile boolean muted;
    private volatile boolean focusSuspended;
    private volatile long focusEpoch;
    private volatile AudioRoute route = AudioRoute.EARPIECE;

    private AudioRecord record;
    private AudioTrack track;
    private AcousticEchoCanceler aec;
    private NoiseSuppressor ns;
    private Thread captureThread;
    private Thread playbackThread;

    public VoiceAudioEngine(Context context, boolean hardwareEnabled, int queueCapacity, Callbacks callbacks) {
        Context appCtx = context == null ? null : context.getApplicationContext();
        this.hardwareEnabled = hardwareEnabled && appCtx != null;
        this.callbacks = callbacks;
        this.ringCapacity = Math.max(8, queueCapacity);
        this.ringSlots = new byte[this.ringCapacity][DEFAULT_SLOT_BYTES];
        this.ringLengths = new int[this.ringCapacity];
        this.audioManager = appCtx == null ? null : appCtx.getSystemService(AudioManager.class);
        if (this.hardwareEnabled && this.audioManager != null) {
            this.attributes = new AudioAttributes.Builder()
                .setUsage(AudioAttributes.USAGE_VOICE_COMMUNICATION)
                .setContentType(AudioAttributes.CONTENT_TYPE_SPEECH)
                .build();
            this.focusRequest = new AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN_TRANSIENT)
                .setAudioAttributes(attributes)
                .setOnAudioFocusChangeListener(this::handleFocusChange)
                .build();
        } else {
            this.attributes = null;
            this.focusRequest = null;
        }
    }

    public synchronized void start() throws IOException {
        if (closed.get() || active) return;
        if (!hardwareEnabled || audioManager == null) {
            active = true;
            callbacks.onAudioStateChanged();
            return;
        }
        int granted = audioManager.requestAudioFocus(focusRequest);
        if (granted != AudioManager.AUDIOFOCUS_REQUEST_GRANTED) {
            throw new IOException("Audio is in use by another call");
        }
        try {
            audioManager.setMode(AudioManager.MODE_IN_COMMUNICATION);
            synchronized (hwLock) {
                initStreamsLocked(sampleRate);
            }
            active = true;
            captureThread = new Thread(this::captureLoop, "mdd-voice-mic");
            playbackThread = new Thread(this::playbackLoop, "mdd-voice-spk");
            captureThread.setDaemon(true);
            playbackThread.setDaemon(true);
            captureThread.start();
            playbackThread.start();
        } catch (IOException | RuntimeException failure) {
            active = false;
            synchronized (hwLock) {
                releaseStreamsLocked();
            }
            try {
                audioManager.setMode(AudioManager.MODE_NORMAL);
                audioManager.abandonAudioFocusRequest(focusRequest);
            } catch (RuntimeException ignored) {
            }
            if (failure instanceof IOException) throw (IOException) failure;
            throw new IOException("Unable to start voice audio engine", failure);
        }
        callbacks.onAudioStateChanged();
    }

    @SuppressLint("MissingPermission")
    private void initStreamsLocked(int rate) throws IOException {
        releaseStreamsLocked();
        int effectiveRate = (rate == 16000) ? 16000 : 8000;
        int minRec = AudioRecord.getMinBufferSize(effectiveRate, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT);
        int minPlay = AudioTrack.getMinBufferSize(effectiveRate, AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT);
        int bufSize = Math.max(effectiveRate == 16000 ? 6400 : 3200, Math.max(minRec, minPlay));

        record = new AudioRecord(
            MediaRecorder.AudioSource.VOICE_COMMUNICATION,
            effectiveRate,
            AudioFormat.CHANNEL_IN_MONO,
            AudioFormat.ENCODING_PCM_16BIT,
            bufSize
        );
        track = new AudioTrack.Builder()
            .setAudioAttributes(attributes)
            .setAudioFormat(new AudioFormat.Builder()
                .setSampleRate(effectiveRate)
                .setChannelMask(AudioFormat.CHANNEL_OUT_MONO)
                .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                .build())
            .setBufferSizeInBytes(bufSize)
            .setTransferMode(AudioTrack.MODE_STREAM)
            .build();

        if (record.getState() != AudioRecord.STATE_INITIALIZED || track.getState() != AudioTrack.STATE_INITIALIZED) {
            releaseStreamsLocked();
            throw new IOException(effectiveRate == 8000 ? "8 kHz voice audio unavailable" : "Voice audio hardware initialization failed");
        }
        if (AcousticEchoCanceler.isAvailable()) {
            aec = AcousticEchoCanceler.create(record.getAudioSessionId());
            if (aec != null) aec.setEnabled(true);
        }
        if (NoiseSuppressor.isAvailable()) {
            ns = NoiseSuppressor.create(record.getAudioSessionId());
            if (ns != null) ns.setEnabled(true);
        }
        record.startRecording();
        track.play();
    }

    public void setSampleRate(int newSampleRate) {
        int normalized = (newSampleRate == 16000) ? 16000 : 8000;
        if (normalized == this.sampleRate) return;
        this.sampleRate = normalized;
        if (!active || !hardwareEnabled || closed.get()) return;
        synchronized (hwLock) {
            try {
                clearDownlinkQueue();
                initStreamsLocked(normalized);
            } catch (IOException ignored) {
            }
        }
        callbacks.onAudioStateChanged();
    }

    public void enqueueDownlink(byte[] pcm) {
        if (closed.get() || !active || focusSuspended || pcm == null || pcm.length == 0 || pcm.length > MAX_DOWNLINK_FRAME_BYTES) {
            return;
        }
        synchronized (ringLock) {
            if (closed.get() || !active || focusSuspended) {
                return;
            }
            if (ringCount == ringCapacity) {
                ringHead = (ringHead + 1) % ringCapacity;
                ringCount--;
            }
            byte[] slot = ringSlots[ringTail];
            if (slot.length < pcm.length) {
                slot = new byte[pcm.length];
                ringSlots[ringTail] = slot;
            }
            System.arraycopy(pcm, 0, slot, 0, pcm.length);
            ringLengths[ringTail] = pcm.length;
            ringTail = (ringTail + 1) % ringCapacity;
            ringCount++;
            ringLock.notifyAll();
        }
    }

    public void clearDownlinkQueue() {
        synchronized (ringLock) {
            ringHead = 0;
            ringTail = 0;
            ringCount = 0;
            ringLock.notifyAll();
        }
    }

    int pollDownlink(byte[] dst, long timeoutMs) throws InterruptedException {
        if (dst == null || dst.length == 0) {
            return 0;
        }
        long deadlineNs = timeoutMs > 0 ? System.nanoTime() + TimeUnit.MILLISECONDS.toNanos(timeoutMs) : 0L;
        synchronized (ringLock) {
            while (ringCount == 0) {
                if (closed.get() || !active || focusSuspended || timeoutMs <= 0) {
                    return 0;
                }
                long remainingNs = deadlineNs - System.nanoTime();
                if (remainingNs <= 0) {
                    return 0;
                }
                long waitMs = remainingNs / 1_000_000L;
                int waitNanos = (int) (remainingNs % 1_000_000L);
                ringLock.wait(waitMs, waitNanos);
            }
            int len = ringLengths[ringHead];
            int copyLen = Math.min(len, dst.length);
            System.arraycopy(ringSlots[ringHead], 0, dst, 0, copyLen);
            ringHead = (ringHead + 1) % ringCapacity;
            ringCount--;
            return copyLen;
        }
    }

    public boolean isClosed() {
        return closed.get();
    }

    public boolean isFocusSuspended() {
        return focusSuspended;
    }

    public boolean isMuted() {
        return muted;
    }

    public void setMuted(boolean value) {
        this.muted = value;
        callbacks.onAudioStateChanged();
    }

    public void toggleMute() {
        setMuted(!muted);
    }

    public AudioRoute getAudioRoute() {
        return route;
    }

    public boolean isSpeakerEnabled() {
        return route == AudioRoute.SPEAKER || (audioManager != null && audioManager.isSpeakerphoneOn());
    }

    public void cycleAudioRoute() {
        if (route == AudioRoute.EARPIECE) {
            setAudioRoute(AudioRoute.SPEAKER);
        } else if (route == AudioRoute.SPEAKER && isBluetoothAvailable()) {
            setAudioRoute(AudioRoute.BLUETOOTH);
        } else {
            setAudioRoute(AudioRoute.EARPIECE);
        }
    }

    public boolean isBluetoothAvailable() {
        if (audioManager == null) return false;
        AudioDeviceInfo[] outputs = audioManager.getDevices(AudioManager.GET_DEVICES_OUTPUTS);
        for (AudioDeviceInfo dev : outputs) {
            int t = dev.getType();
            if (t == AudioDeviceInfo.TYPE_BLUETOOTH_SCO || t == AudioDeviceInfo.TYPE_BLE_HEADSET) {
                return true;
            }
        }
        return false;
    }

    public void setAudioRoute(AudioRoute nextRoute) {
        if (nextRoute == null) return;
        this.route = nextRoute;
        if (audioManager != null) {
            try {
                if (Build.VERSION.SDK_INT >= 31) {
                    if (nextRoute == AudioRoute.SPEAKER) {
                        setCommunicationDeviceByType(AudioDeviceInfo.TYPE_BUILTIN_SPEAKER);
                    } else if (nextRoute == AudioRoute.BLUETOOTH) {
                        if (!setCommunicationDeviceByType(AudioDeviceInfo.TYPE_BLUETOOTH_SCO)) {
                            setCommunicationDeviceByType(AudioDeviceInfo.TYPE_BLE_HEADSET);
                        }
                    } else {
                        audioManager.clearCommunicationDevice();
                    }
                } else {
                    audioManager.setSpeakerphoneOn(nextRoute == AudioRoute.SPEAKER);
                    if (nextRoute == AudioRoute.BLUETOOTH) {
                        audioManager.startBluetoothSco();
                        audioManager.setBluetoothScoOn(true);
                    } else {
                        audioManager.setBluetoothScoOn(false);
                        audioManager.stopBluetoothSco();
                    }
                }
            } catch (RuntimeException ignored) {
            }
        }
        callbacks.onAudioStateChanged();
    }

    private boolean setCommunicationDeviceByType(int deviceType) {
        if (Build.VERSION.SDK_INT < 31 || audioManager == null) return false;
        for (AudioDeviceInfo dev : audioManager.getAvailableCommunicationDevices()) {
            if (dev.getType() == deviceType) {
                return audioManager.setCommunicationDevice(dev);
            }
        }
        return false;
    }

    private void captureLoop() {
        byte[] scratch = new byte[640];
        while (!closed.get() && active) {
            if (focusSuspended) {
                SystemClock.sleep(20);
                continue;
            }
            long ownerEpoch = focusEpoch;
            int rate = sampleRate;
            int frameBytes = (rate / 50) * 2;
            if (scratch.length != frameBytes) {
                scratch = new byte[frameBytes];
            }
            int offset = 0;
            try {
                while (offset < frameBytes && !closed.get() && active && !focusSuspended && focusEpoch == ownerEpoch) {
                    AudioRecord r;
                    synchronized (hwLock) {
                        if (closed.get() || focusSuspended || focusEpoch != ownerEpoch) break;
                        r = record;
                        if (r != null && r.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) {
                            r.startRecording();
                        }
                    }
                    if (r == null) break;
                    int read = r.read(scratch, offset, frameBytes - offset, AudioRecord.READ_BLOCKING);
                    if (read <= 0) {
                        if (!closed.get() && active && !focusSuspended && focusEpoch == ownerEpoch) {
                            callbacks.onCaptureError();
                            SystemClock.sleep(20);
                        }
                        break;
                    }
                    offset += read;
                }
                if (offset == frameBytes && !closed.get() && active && !focusSuspended && focusEpoch == ownerEpoch) {
                    boolean isMuted = muted;
                    byte[] payload = isMuted ? silenceForRate(rate) : scratch;
                    callbacks.onUplinkFrame(payload, frameBytes, rate, isMuted);
                }
            } catch (RuntimeException error) {
                if (closed.get()) return;
                if (!focusSuspended && focusEpoch == ownerEpoch) {
                    callbacks.onCaptureError();
                    SystemClock.sleep(20);
                }
            }
        }
    }

    private void playbackLoop() {
        byte[] scratch = new byte[MAX_DOWNLINK_FRAME_BYTES];
        while (!closed.get() && active) {
            if (focusSuspended) {
                SystemClock.sleep(20);
                continue;
            }
            long ownerEpoch = focusEpoch;
            try {
                int rate = sampleRate;
                int frameLen = pollDownlink(scratch, 20);
                if (closed.get() || !active || focusSuspended || focusEpoch != ownerEpoch) continue;
                boolean real = frameLen > 0;
                byte[] pcm;
                int pcmLen;
                if (real) {
                    pcm = scratch;
                    pcmLen = frameLen;
                } else {
                    pcm = silenceForRate(rate);
                    pcmLen = pcm.length;
                }
                AudioTrack t;
                synchronized (hwLock) {
                    if (closed.get() || focusSuspended || focusEpoch != ownerEpoch) continue;
                    t = track;
                    if (t != null && t.getPlayState() != AudioTrack.PLAYSTATE_PLAYING) {
                        t.play();
                    }
                }
                if (t != null) {
                    int n = t.write(pcm, 0, pcmLen, AudioTrack.WRITE_BLOCKING);
                    if (n != pcmLen) {
                        if (!closed.get() && active && !focusSuspended && focusEpoch == ownerEpoch) {
                            callbacks.onPlaybackError();
                            SystemClock.sleep(20);
                        }
                        continue;
                    }
                    callbacks.onPlaybackFrame(real);
                }
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
                return;
            } catch (RuntimeException error) {
                if (closed.get()) return;
                if (!focusSuspended && focusEpoch == ownerEpoch) {
                    callbacks.onPlaybackError();
                    SystemClock.sleep(20);
                }
            }
        }
    }

    private static byte[] silenceForRate(int rate) {
        return rate == 16000 ? SILENCE_16K : SILENCE_8K;
    }

    private void handleFocusChange(int change) {
        if (change == AudioManager.AUDIOFOCUS_LOSS) {
            callbacks.onPermanentFocusLoss();
            return;
        }
        if (change == AudioManager.AUDIOFOCUS_LOSS_TRANSIENT || change == AudioManager.AUDIOFOCUS_LOSS_TRANSIENT_CAN_DUCK) {
            synchronized (hwLock) {
                if (closed.get() || focusSuspended) return;
                focusSuspended = true;
                focusEpoch++;
                clearDownlinkQueue();
                try {
                    if (record != null && record.getRecordingState() == AudioRecord.RECORDSTATE_RECORDING) record.stop();
                    if (track != null && track.getPlayState() == AudioTrack.PLAYSTATE_PLAYING) {
                        track.pause();
                        track.flush();
                    }
                } catch (RuntimeException failure) {
                    callbacks.onTransientFocusLoss();
                    return;
                }
            }
            callbacks.onTransientFocusLoss();
            callbacks.onAudioStateChanged();
            return;
        }
        if (change == AudioManager.AUDIOFOCUS_GAIN || change == AudioManager.AUDIOFOCUS_GAIN_TRANSIENT
                || change == AudioManager.AUDIOFOCUS_GAIN_TRANSIENT_EXCLUSIVE
                || change == AudioManager.AUDIOFOCUS_GAIN_TRANSIENT_MAY_DUCK) {
            synchronized (hwLock) {
                if (closed.get() || !focusSuspended) return;
                focusEpoch++;
                clearDownlinkQueue();
                focusSuspended = false;
                try {
                    if (record != null && record.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) record.startRecording();
                    if (track != null && track.getPlayState() != AudioTrack.PLAYSTATE_PLAYING) track.play();
                } catch (RuntimeException ignored) {
                }
            }
            callbacks.onFocusRegained();
            callbacks.onAudioStateChanged();
        }
    }

    private void releaseStreamsLocked() {
        try { if (record != null) record.stop(); } catch (Exception ignored) {}
        try { if (track != null) track.stop(); } catch (Exception ignored) {}
        if (aec != null) { try { aec.release(); } catch (Exception ignored) {} aec = null; }
        if (ns != null) { try { ns.release(); } catch (Exception ignored) {} ns = null; }
        if (record != null) { try { record.release(); } catch (Exception ignored) {} record = null; }
        if (track != null) { try { track.release(); } catch (Exception ignored) {} track = null; }
    }

    @Override
    public void close() {
        if (!closed.compareAndSet(false, true)) return;
        active = false;
        clearDownlinkQueue();
        synchronized (hwLock) {
            releaseStreamsLocked();
        }
        if (audioManager != null) {
            try {
                if (Build.VERSION.SDK_INT >= 31) {
                    audioManager.clearCommunicationDevice();
                } else {
                    audioManager.setSpeakerphoneOn(false);
                    audioManager.setBluetoothScoOn(false);
                    audioManager.stopBluetoothSco();
                }
                audioManager.setMode(AudioManager.MODE_NORMAL);
                if (focusRequest != null) audioManager.abandonAudioFocusRequest(focusRequest);
            } catch (RuntimeException ignored) {
            }
        }
        callbacks.onAudioStateChanged();
    }
}
