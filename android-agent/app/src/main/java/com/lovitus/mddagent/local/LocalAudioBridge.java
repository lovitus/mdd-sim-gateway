package com.lovitus.mddagent.local;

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

import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import java.io.IOException;
import java.util.concurrent.ArrayBlockingQueue;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Full-duplex local VoWiFi audio bridge using Android AudioRecord/AudioTrack
 * (MODE_IN_COMMUNICATION + AudioFocusRequest) connected to MddCoreBridge.pushUplinkPcm
 * and AudioCallbacks.onDownlinkPcm.
 */
public final class LocalAudioBridge implements MddCoreBridge.AudioCallbacks, AutoCloseable {
    public enum AudioRoute {
        EARPIECE,
        SPEAKER,
        BLUETOOTH
    }

    public interface Listener {
        void onAudioStateChanged();
    }

    private final Context context;
    private final UsbReaderArbiter.CoreBridgeClient bridge;
    private final long runtimeHandle;
    private final boolean hardwareEnabled;
    private final Listener listener;
    private final AudioManager audioManager;
    private final AudioAttributes attributes;
    private final AudioFocusRequest focusRequest;
    private final ArrayBlockingQueue<byte[]> downlinkQueue = new ArrayBlockingQueue<>(32);
    private final AtomicBoolean closed = new AtomicBoolean();
    private final Object hwLock = new Object();

    private volatile int sampleRate = 8000;
    private volatile boolean active;
    private volatile boolean muted;
    private volatile boolean focusSuspended;
    private volatile AudioRoute route = AudioRoute.EARPIECE;
    private volatile Runnable permanentFocusLossListener;

    private AudioRecord record;
    private AudioTrack track;
    private AcousticEchoCanceler aec;
    private NoiseSuppressor ns;
    private Thread captureThread;
    private Thread playbackThread;

    public LocalAudioBridge(Context context,
                            UsbReaderArbiter.CoreBridgeClient bridge,
                            long runtimeHandle,
                            boolean hardwareEnabled,
                            Listener listener) {
        this.context = context == null ? null : context.getApplicationContext();
        this.bridge = bridge;
        this.runtimeHandle = runtimeHandle;
        this.hardwareEnabled = hardwareEnabled && this.context != null;
        this.listener = listener;
        this.audioManager = this.context == null ? null : this.context.getSystemService(AudioManager.class);
        if (this.hardwareEnabled) {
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

    public void setOnPermanentFocusLossListener(Runnable listener) {
        this.permanentFocusLossListener = listener;
    }

    public synchronized void start() throws IOException {
        if (closed.get() || active) return;
        if (!hardwareEnabled || audioManager == null) {
            active = true;
            notifyChanged();
            return;
        }
        synchronized (hwLock) {
            initStreamsLocked(sampleRate);
        }
        int granted = audioManager.requestAudioFocus(focusRequest);
        if (granted != AudioManager.AUDIOFOCUS_REQUEST_GRANTED) {
            synchronized (hwLock) {
                releaseStreamsLocked();
            }
            throw new IOException("Audio focus is held by another call");
        }
        try {
            audioManager.setMode(AudioManager.MODE_IN_COMMUNICATION);
            active = true;
            captureThread = new Thread(this::captureLoop, "mdd-local-mic");
            playbackThread = new Thread(this::playbackLoop, "mdd-local-spk");
            captureThread.setDaemon(true);
            playbackThread.setDaemon(true);
            captureThread.start();
            playbackThread.start();
        } catch (RuntimeException failure) {
            active = false;
            synchronized (hwLock) {
                releaseStreamsLocked();
            }
            try {
                audioManager.setMode(AudioManager.MODE_NORMAL);
                audioManager.abandonAudioFocusRequest(focusRequest);
            } catch (RuntimeException ignored) {
            }
            throw new IOException("Unable to start local audio bridge", failure);
        }
        notifyChanged();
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
            throw new IOException("Voice audio hardware initialization failed");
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

    @Override
    public void onAudioFormat(int newSampleRate, int channels) {
        int normalized = (newSampleRate == 16000) ? 16000 : 8000;
        if (normalized == this.sampleRate) return;
        this.sampleRate = normalized;
        if (!active || !hardwareEnabled || closed.get()) return;
        synchronized (hwLock) {
            try {
                downlinkQueue.clear();
                initStreamsLocked(normalized);
            } catch (IOException ignored) {
            }
        }
        notifyChanged();
    }

    @Override
    public void onDownlinkPcm(byte[] pcm) {
        if (closed.get() || !active || focusSuspended || pcm == null || pcm.length == 0) return;
        if (!downlinkQueue.offer(pcm)) {
            downlinkQueue.poll();
            downlinkQueue.offer(pcm);
        }
    }

    public boolean isMuted() {
        return muted;
    }

    public void setMuted(boolean value) {
        this.muted = value;
        notifyChanged();
    }

    public void toggleMute() {
        setMuted(!muted);
    }

    public AudioRoute getAudioRoute() {
        return route;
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
        notifyChanged();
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
        while (!closed.get() && active) {
            if (focusSuspended) {
                SystemClock.sleep(20);
                continue;
            }
            int rate = sampleRate;
            int frameBytes = (rate / 50) * 2;
            byte[] buf = new byte[frameBytes];
            int offset = 0;
            try {
                while (offset < frameBytes && !closed.get() && active && !focusSuspended) {
                    AudioRecord r;
                    synchronized (hwLock) {
                        r = record;
                    }
                    if (r == null) break;
                    int read = r.read(buf, offset, frameBytes - offset, AudioRecord.READ_BLOCKING);
                    if (read <= 0) break;
                    offset += read;
                }
                if (offset == frameBytes && !closed.get() && active && !focusSuspended) {
                    byte[] payload = muted ? new byte[frameBytes] : buf;
                    bridge.pushUplinkPcm(runtimeHandle, rate, payload, payload.length);
                }
            } catch (RuntimeException ignored) {
                SystemClock.sleep(20);
            }
        }
    }

    private void playbackLoop() {
        while (!closed.get() && active) {
            if (focusSuspended) {
                SystemClock.sleep(20);
                continue;
            }
            try {
                int rate = sampleRate;
                int fallbackBytes = (rate / 50) * 2;
                byte[] pcm = downlinkQueue.poll(20, TimeUnit.MILLISECONDS);
                if (closed.get() || !active || focusSuspended) continue;
                if (pcm == null) pcm = new byte[fallbackBytes];
                AudioTrack t;
                synchronized (hwLock) {
                    t = track;
                }
                if (t != null) {
                    t.write(pcm, 0, pcm.length, AudioTrack.WRITE_BLOCKING);
                }
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
                return;
            } catch (RuntimeException ignored) {
                SystemClock.sleep(20);
            }
        }
    }

    private void handleFocusChange(int change) {
        if (change == AudioManager.AUDIOFOCUS_LOSS) {
            close();
            Runnable cb = permanentFocusLossListener;
            if (cb != null) cb.run();
            return;
        }
        if (change == AudioManager.AUDIOFOCUS_LOSS_TRANSIENT || change == AudioManager.AUDIOFOCUS_LOSS_TRANSIENT_CAN_DUCK) {
            focusSuspended = true;
            downlinkQueue.clear();
            synchronized (hwLock) {
                try {
                    if (record != null && record.getRecordingState() == AudioRecord.RECORDSTATE_RECORDING) record.stop();
                    if (track != null && track.getPlayState() == AudioTrack.PLAYSTATE_PLAYING) {
                        track.pause();
                        track.flush();
                    }
                } catch (RuntimeException ignored) {
                }
            }
            notifyChanged();
        } else if (change == AudioManager.AUDIOFOCUS_GAIN || change == AudioManager.AUDIOFOCUS_GAIN_TRANSIENT) {
            focusSuspended = false;
            downlinkQueue.clear();
            synchronized (hwLock) {
                try {
                    if (record != null && record.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) record.startRecording();
                    if (track != null && track.getPlayState() != AudioTrack.PLAYSTATE_PLAYING) track.play();
                } catch (RuntimeException ignored) {
                }
            }
            notifyChanged();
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

    private void notifyChanged() {
        if (listener != null) listener.onAudioStateChanged();
    }

    @Override
    public void close() {
        if (!closed.compareAndSet(false, true)) return;
        active = false;
        downlinkQueue.clear();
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
                audioManager.abandonAudioFocusRequest(focusRequest);
            } catch (RuntimeException ignored) {
            }
        }
        notifyChanged();
    }
}
