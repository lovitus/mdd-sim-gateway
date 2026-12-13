package com.lovitus.mddagent.local;

import android.content.Context;

import com.lovitus.mddagent.audio.VoiceAudioEngine;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import java.io.IOException;

/**
 * Full-duplex local VoWiFi audio bridge delegating hardware AudioRecord/AudioTrack/AudioFocus
 * and API 31+ Bluetooth/Speaker routing to VoiceAudioEngine.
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

    private final UsbReaderArbiter.CoreBridgeClient bridge;
    private final long runtimeHandle;
    private final Listener listener;
    private final VoiceAudioEngine engine;
    private volatile Runnable permanentFocusLossListener;

    public LocalAudioBridge(Context context,
                            UsbReaderArbiter.CoreBridgeClient bridge,
                            long runtimeHandle,
                            boolean hardwareEnabled,
                            Listener listener) {
        this.bridge = bridge;
        this.runtimeHandle = runtimeHandle;
        this.listener = listener;
        this.engine = new VoiceAudioEngine(context, hardwareEnabled, 32, new VoiceAudioEngine.Callbacks() {
            @Override
            public void onUplinkFrame(byte[] pcm, int length, int sampleRate, boolean muted) {
                if (pcm == null || length <= 0) return;
                LocalAudioBridge.this.bridge.pushUplinkPcm(LocalAudioBridge.this.runtimeHandle, sampleRate, pcm, length);
            }

            @Override
            public void onAudioStateChanged() {
                notifyChanged();
            }

            @Override
            public void onPermanentFocusLoss() {
                close();
                Runnable cb = permanentFocusLossListener;
                if (cb != null) cb.run();
            }
        });
    }

    public void setOnPermanentFocusLossListener(Runnable listener) {
        this.permanentFocusLossListener = listener;
    }

    public synchronized void start() throws IOException {
        engine.start();
    }

    @Override
    public void onAudioFormat(int newSampleRate, int channels) {
        engine.setSampleRate(newSampleRate);
    }

    @Override
    public void onDownlinkPcm(byte[] pcm) {
        engine.enqueueDownlink(pcm);
    }

    public boolean isMuted() {
        return engine.isMuted();
    }

    public void setMuted(boolean value) {
        engine.setMuted(value);
    }

    public void toggleMute() {
        engine.toggleMute();
    }

    public AudioRoute getAudioRoute() {
        VoiceAudioEngine.AudioRoute r = engine.getAudioRoute();
        if (r == VoiceAudioEngine.AudioRoute.SPEAKER) return AudioRoute.SPEAKER;
        if (r == VoiceAudioEngine.AudioRoute.BLUETOOTH) return AudioRoute.BLUETOOTH;
        return AudioRoute.EARPIECE;
    }

    public void cycleAudioRoute() {
        engine.cycleAudioRoute();
    }

    public boolean isBluetoothAvailable() {
        return engine.isBluetoothAvailable();
    }

    public void setAudioRoute(AudioRoute nextRoute) {
        if (nextRoute == null) return;
        VoiceAudioEngine.AudioRoute mapped = nextRoute == AudioRoute.SPEAKER ? VoiceAudioEngine.AudioRoute.SPEAKER
            : nextRoute == AudioRoute.BLUETOOTH ? VoiceAudioEngine.AudioRoute.BLUETOOTH
            : VoiceAudioEngine.AudioRoute.EARPIECE;
        engine.setAudioRoute(mapped);
    }

    private void notifyChanged() {
        if (listener != null) listener.onAudioStateChanged();
    }

    @Override
    public void close() {
        engine.close();
    }
}
