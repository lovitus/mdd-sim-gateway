package com.lovitus.mddagent;

import android.content.Context;
import android.os.SystemClock;

import com.lovitus.mddagent.audio.VoiceAudioEngine;

import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okio.ByteString;
import org.json.JSONObject;

import java.io.IOException;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

/** 8kHz PCM16LE, 20ms frames, bounded queues; existing Core canary + resume protocol. */
final class NativeAudio implements AutoCloseable {
    interface Events {
        void state(int label);
        void ended(int label);
    }

    private final GatewayApi api;
    private final ScheduledExecutorService timer;
    private final Events events;
    private final Context context;
    private final VoiceAudioEngine engine;

    private final AtomicLong captured = new AtomicLong(), played = new AtomicLong(), callbacks = new AtomicLong();
    private final AtomicLong sent = new AtomicLong(), sentSignal = new AtomicLong();
    private final AtomicLong received = new AtomicLong(), receivedSignal = new AtomicLong();
    private final AtomicLong inputPeak = new AtomicLong(), outputPeak = new AtomicLong();
    private final CompletableFuture<Void> ready = new CompletableFuture<>();
    private final byte[] downlinkFrame = new byte[320];

    private WebSocket socket;
    private String session, path, ticket, resumeTicket = "", challenge = "";
    private long connectionEpoch, epoch, mediaEpoch, recoverUntil, lastInbound;
    volatile boolean closed, started, active, muted;
    private ScheduledFuture<?> evidence, reconnect;
    volatile int closedReason = R.string.audio_off;

    NativeAudio(Context context, GatewayApi api, ScheduledExecutorService timer, Events events) throws Exception {
        this(context, api, timer, true, events);
    }

    NativeAudio(Context context, GatewayApi api, ScheduledExecutorService timer, boolean hardwareAudioEnabled, Events events) throws Exception {
        this.context = context;
        this.api = api;
        this.timer = timer;
        this.events = events;
        if (!hardwareAudioEnabled) {
            this.engine = null;
            return;
        }
        this.engine = new VoiceAudioEngine(context, true, 25, new VoiceAudioEngine.Callbacks() {
            @Override
            public void onUplinkFrame(byte[] pcm, int length, int sampleRate, boolean isMuted) {
                captured.incrementAndGet();
                synchronized (NativeAudio.this) {
                    WebSocket ws = socket;
                    if (!closed && !engine.isFocusSuspended() && started && length == 320
                            && ws != null && ws.queueSize() <= 8000) {
                        boolean signal = measure(pcm, length, inputPeak);
                        if (ws.send(ByteString.of(pcm, 0, length))) {
                            sent.incrementAndGet();
                            if (signal) sentSignal.incrementAndGet();
                        }
                    }
                }
            }

            @Override
            public void onPlaybackFrame(boolean realFrame) {
                callbacks.incrementAndGet();
                if (realFrame) played.incrementAndGet();
            }

            @Override
            public void onPermanentFocusLoss() {
                fail(R.string.audio_focus_lost);
            }

            @Override
            public void onTransientFocusLoss() {
                events.state(R.string.audio_focus_suspended);
            }

            @Override
            public void onFocusRegained() {
                events.state(R.string.audio_focus_resumed);
            }

            @Override
            public void onCaptureError() {
                fail(R.string.audio_capture_stopped);
            }

            @Override
            public void onPlaybackError() {
                fail(R.string.audio_playback_stopped);
            }
        });
        try {
            engine.start();
        } catch (Exception e) {
            close();
            throw e;
        }
    }

    CompletableFuture<Void> prepare(JSONObject lease, String ticket) throws Exception {
        synchronized (this) {
            mediaEpoch = 0;
        }
        session = lease.has("media_session_id")
            ? lease.getString("media_session_id")
            : lease.getString("session_id");
        path = lease.getString("ws_path");
        api.endpoint.path(path);
        this.ticket = ticket;
        evidence = timer.scheduleWithFixedDelay(this::evidence, 100, 250, TimeUnit.MILLISECONDS);
        timer.schedule(() -> {
            if (!ready.isDone()) fail(R.string.audio_check_timeout);
        }, 20, TimeUnit.SECONDS);
        connect(false);
        return ready;
    }

    void audioFocusChanged(int change) {
        if (change == android.media.AudioManager.AUDIOFOCUS_LOSS) fail(R.string.audio_focus_lost);
    }

    boolean focusSuspended() {
        return engine != null && engine.isFocusSuspended();
    }

    private synchronized void connect(boolean resume) {
        if (closed) return;
        long mine = ++epoch;
        started = false;
        if (engine != null) engine.clearDownlinkQueue();
        // Evidence belongs to a claimed connection, never to a queued handshake.
        challenge = "";
        lastInbound = SystemClock.elapsedRealtime();
        socket = api.http.newWebSocket(api.request(path).build(), new WebSocketListener() {
            @Override
            public void onOpen(WebSocket ws, Response r) {
                synchronized (NativeAudio.this) {
                    if (!current(mine, ws)) return;
                    ws.send((resume
                        ? Json.obj("type", "browser.media.resume", "version", 1, "session_id", session,
                            "resume_ticket", resumeTicket, "connection_epoch", connectionEpoch)
                        : Json.obj("type", "browser.media.hello", "version", 1, "session_id", session,
                            "ticket", ticket)).toString());
                }
            }

            @Override
            public void onMessage(WebSocket ws, ByteString bytes) {
                synchronized (NativeAudio.this) {
                    if (!current(mine, ws)) return;
                    lastInbound = SystemClock.elapsedRealtime();
                    if (bytes.size() != 320) {
                        fail(R.string.audio_invalid_frame);
                        return;
                    }
                    for (int i = 0; i < 320; i++) {
                        downlinkFrame[i] = bytes.getByte(i);
                    }
                    received.incrementAndGet();
                    if (measure(downlinkFrame, downlinkFrame.length, outputPeak)) receivedSignal.incrementAndGet();
                    if (engine != null) engine.enqueueDownlink(downlinkFrame);
                }
            }

            @Override
            public void onMessage(WebSocket ws, String text) {
                synchronized (NativeAudio.this) {
                    if (!current(mine, ws)) return;
                    try {
                        lastInbound = SystemClock.elapsedRealtime();
                        if (text.length() > 16384) throw new IOException();
                        JSONObject m = new JSONObject(text);
                        String type = m.getString("type");
                        if (type.equals("browser.media.claimed") || type.equals("browser.media.resumed")) {
                            challenge = m.getString("challenge");
                            resumeTicket = m.getString("resume_ticket");
                            connectionEpoch = m.getLong("connection_epoch");
                            if (challenge.isEmpty() || resumeTicket.isEmpty() || connectionEpoch < 1) {
                                throw new IOException();
                            }
                            if (m.has("media_epoch")) {
                                mediaEpoch = Math.max(mediaEpoch, m.optLong("media_epoch", mediaEpoch));
                            }
                            evidence();
                        } else if (type.equals("browser.media.started")) {
                            String gotPurpose = m.getString("purpose");
                            boolean readyOk = ready.isDone() && !ready.isCompletedExceptionally();
                            boolean allowCallTransition = "call".equals(gotPurpose) && (resume || active || (started && readyOk));
                            boolean allowCanary = "canary".equals(gotPurpose) && !resume && !active && !started;
                            if (!allowCallTransition && !allowCanary) throw new IOException();
                            long nextMediaEpoch = m.optLong("media_epoch", mediaEpoch);
                            if (nextMediaEpoch > mediaEpoch) {
                                mediaEpoch = nextMediaEpoch;
                                if (engine != null) engine.clearDownlinkQueue();
                            }
                            boolean preMarkActiveCallTransition = !resume && !active && started && "call".equals(gotPurpose);
                            started = true;
                            if (resume) recoverUntil = 0;
                            if (!preMarkActiveCallTransition && !(active && !resume && "call".equals(gotPurpose))) {
                                events.state(resume ? R.string.audio_reconnected : R.string.audio_checking);
                            }
                        } else if (type.equals("browser.media.ready")
                                || (type.equals("browser.media.status") && m.optBoolean("ready"))) {
                            ready.complete(null);
                        }
                    } catch (Exception e) {
                        fail(R.string.audio_invalid_handshake);
                    }
                }
            }

            @Override
            public void onClosing(WebSocket ws, int code, String reason) {
                ws.close(code, null);
            }

            @Override
            public void onClosed(WebSocket ws, int code, String reason) {
                synchronized (NativeAudio.this) {
                    if (!current(mine, ws)) return;
                    if (code == 1000 && active) {
                        closedReason = R.string.audio_transport_closed;
                        close();
                        deliverEnded(closedReason);
                    } else {
                        interrupted(mine);
                    }
                }
            }

            @Override
            public void onFailure(WebSocket ws, Throwable e, Response r) {
                synchronized (NativeAudio.this) {
                    if (current(mine, ws)) interrupted(mine);
                }
            }
        });
    }

    private boolean current(long mine, WebSocket ws) {
        return !closed && epoch == mine && socket == ws;
    }

    private synchronized void interrupted(long mine) {
        if (epoch != mine || closed) return;
        epoch++;
        WebSocket old = socket;
        socket = null;
        if (old != null) old.cancel();
        started = false;
        if (engine != null) engine.clearDownlinkQueue();
        if (active && !resumeTicket.isEmpty()) {
            long now = SystemClock.elapsedRealtime();
            if (recoverUntil == 0) recoverUntil = now + 8500;
            if (now < recoverUntil) {
                events.state(R.string.audio_reconnecting);
                reconnect = timer.schedule(() -> connect(true), 500, TimeUnit.MILLISECONDS);
                return;
            }
        }
        fail(R.string.audio_lost);
    }

    void networkChanged() {
        synchronized (this) {
            if (!closed) interrupted(epoch);
        }
    }

    private synchronized void evidence() {
        if (closed) return;
        long now = SystemClock.elapsedRealtime();
        if (recoverUntil > 0 && now >= recoverUntil) {
            fail(R.string.audio_reconnect_expired);
            return;
        }
        if (active && socket != null && now - lastInbound > 5000) {
            interrupted(epoch);
            return;
        }
        if (socket == null || challenge.isEmpty()) return;
        socket.send(Json.obj("type", "browser.media.evidence", "version", 1, "challenge", challenge,
            "capture_callbacks", captured.get(), "playback_callbacks", callbacks.get(),
            "played_frames", played.get()).toString());
    }

    synchronized void markActive() {
        if (closed) return;
        active = true;
        recoverUntil = 0;
        events.state(R.string.audio_connected);
    }

    void mute() {
        muted = !muted;
        if (engine != null) engine.setMuted(muted);
        events.state(muted ? R.string.audio_muted : R.string.audio_unmuted);
    }

    boolean speakerEnabled() {
        return engine != null && engine.isSpeakerEnabled();
    }

    void speaker() {
        boolean nextSpeaker = !speakerEnabled();
        if (engine != null) {
            engine.setAudioRoute(nextSpeaker ? VoiceAudioEngine.AudioRoute.SPEAKER : VoiceAudioEngine.AudioRoute.EARPIECE);
        }
        events.state(nextSpeaker ? R.string.audio_speaker : R.string.audio_earpiece);
    }

    void cycleAudioRoute() {
        if (engine == null) return;
        engine.cycleAudioRoute();
        VoiceAudioEngine.AudioRoute r = engine.getAudioRoute();
        events.state(r == VoiceAudioEngine.AudioRoute.SPEAKER ? R.string.audio_speaker
            : r == VoiceAudioEngine.AudioRoute.BLUETOOTH ? R.string.audio_route_bluetooth : R.string.audio_earpiece);
    }

    private void deliverEnded(int label) {
        try {
            timer.execute(() -> events.ended(label));
        } catch (RejectedExecutionException ignored) {
            /* The owning Service is already shutting down and closes its call resources. */
        }
    }

    synchronized long mediaEpochForTest() {
        return mediaEpoch;
    }

    private synchronized void fail(int label) {
        if (closed) return;
        closedReason = label;
        String msg = context != null ? context.getString(label) : ("audio_error_" + label);
        ready.completeExceptionally(new IOException(msg != null ? msg : ("audio_error_" + label)));
        close();
        deliverEnded(label);
    }

    // Observe the existing Core PCM threshold; never generate or modify audio evidence.
    static boolean measure(byte[] frame, int length, AtomicLong peak) {
        int maximum = 0, signalSamples = 0;
        for (int i = 0; i + 1 < length; i += 2) {
            int sample = (short) ((frame[i] & 255) | (frame[i + 1] << 8));
            int amplitude = Math.abs(sample);
            maximum = Math.max(maximum, amplitude);
            if (amplitude > 8) signalSamples++;
        }
        peak.accumulateAndGet(maximum, Math::max);
        return signalSamples >= 8;
    }

    UiText failureDescription() {
        if (closedReason != R.string.audio_check_timeout) return UiText.of(closedReason);
        return UiText.of(R.string.audio_timeout_evidence, UiText.of(closedReason),
            captured.get(), sent.get(), sentSignal.get(), received.get(), receivedSignal.get(),
            played.get(), inputPeak.get(), outputPeak.get());
    }

    UiText description() {
        if (closed) return UiText.of(closedReason);
        if (engine != null && engine.isFocusSuspended()) return UiText.of(R.string.audio_focus_suspended);
        if (!started) return UiText.of(active ? R.string.audio_reconnecting : R.string.audio_checking);
        if (!active) return UiText.of(R.string.audio_checking);
        VoiceAudioEngine.AudioRoute route = engine == null ? VoiceAudioEngine.AudioRoute.EARPIECE : engine.getAudioRoute();
        int routeRes = route == VoiceAudioEngine.AudioRoute.SPEAKER ? R.string.audio_speaker
            : route == VoiceAudioEngine.AudioRoute.BLUETOOTH ? R.string.audio_route_bluetooth
            : (speakerEnabled() ? R.string.audio_speaker : R.string.audio_earpiece);
        return UiText.of(R.string.audio_live_description,
            UiText.of(muted ? R.string.audio_muted : R.string.audio_unmuted),
            UiText.of(routeRes));
    }

    @Override
    public synchronized void close() {
        if (closed) return;
        closed = true;
        epoch++;
        started = false;
        if (evidence != null) evidence.cancel(false);
        if (reconnect != null) reconnect.cancel(false);
        if (socket != null) socket.cancel();
        socket = null;
        ready.completeExceptionally(new IOException("Audio closed"));
        if (engine != null) engine.close();
    }
}
