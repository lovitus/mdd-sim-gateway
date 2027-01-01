package com.lovitus.mddagent;

import android.content.Context;

import com.lovitus.mddagent.audio.VoiceAudioEngine;
import com.lovitus.mddagent.local.WebRtcEngineClient;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.Arrays;
import java.util.Collections;
import java.util.HashSet;
import java.util.Locale;
import java.util.Set;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

/**
 * Interactive Android WebRTC caller audio session using pure-Go {@code go-runtime/webrtcendpoint}
 * (via {@link WebRtcEngineClient}, ZERO {@code org.webrtc}/{@code libwebrtc}) paired with
 * {@link SignalingClient} ({@code /v1/signaling/ws}) and {@link VoiceAudioEngine} (8 kHz mono 20 ms).
 *
 * <p>Uses a completely separate WebRTC handle ({@code bound_runtime_handle = 0}) from local VoWiFi
 * {@code PushUplinkPCM}, enforces {@code relay_only} &amp; {@code peer_encryption_required},
 * supports bounded Wi-Fi ↔ 5G {@code ice_restart}, and supports {@link #disposeTransportOnly()}
 * for zero-redial {@code fallback_wss} without tearing down the call identity.
 */
final class WebRtcCallerAudio implements AutoCloseable {
    interface Events {
        void state(int label);
        void ended(int reason);
    }

    private final Context context;
    private final GatewayApi api;
    private final ExecutorService io;
    private final WebRtcEngineClient engineClient;
    private final Events events;
    private final boolean hardwareAudioEnabled;

    private static final Set<String> TERMINAL_HOST_TRANSPORT_REASONS = Collections.unmodifiableSet(
        new HashSet<>(Arrays.asList(
            "webrtc_create_failed",
            "create_offer_failed",
            "prepare_voice_failed",
            "voice_unavailable",
            "ending_unknown",
            "failed",
            "closed",
            "disconnected",
            "ice_failed",
            "terminated",
            "host_offline",
            "generation_mismatch",
            "card_identity_ambiguous"
        )));

    private volatile VoiceAudioEngine audioEngine;
    private volatile SignalingClient signaling;
    private final AtomicLong webrtcHandle = new AtomicLong(0L);
    private final AtomicBoolean closed = new AtomicBoolean(false);
    private final AtomicBoolean active = new AtomicBoolean(false);
    private final AtomicBoolean muted = new AtomicBoolean(false);
    private final AtomicBoolean preflightStarted = new AtomicBoolean(false);
    private final CountDownLatch hostEvidenceLatch = new CountDownLatch(1);
    private final AtomicBoolean localPreflightReady = new AtomicBoolean(false);
    private final AtomicBoolean hostPreflightReady = new AtomicBoolean(false);
    private final AtomicReference<JSONObject> localPreflightResult = new AtomicReference<>(null);
    private final CompletableFuture<JSONObject> readyFuture = new CompletableFuture<>();

    private volatile String mediaPrivacyPolicy = "direct_allowed";
    private volatile boolean peerEncryptionRequired = false;
    private volatile String preflightChallenge = "";
    private volatile String selectedTier = "webrtc_direct";
    volatile int closedReason = R.string.audio_off;

    WebRtcCallerAudio(Context context, GatewayApi api, ExecutorService io,
                      WebRtcEngineClient engineClient, boolean hardwareAudioEnabled, Events events) {
        this.context = context;
        this.api = api;
        this.io = io;
        this.engineClient = engineClient == null ? new WebRtcEngineClient.Real() : engineClient;
        this.hardwareAudioEnabled = hardwareAudioEnabled;
        this.events = events;
    }

    CompletableFuture<JSONObject> prepare(JSONObject admission, long preflightTimeoutMs) {
        io.execute(() -> {
            try {
                if (closed.get()) throw new IOException("WebRtcCallerAudio closed");
                String wsPath = admission.optString("signaling_ws_path", "/v1/signaling/ws");
                String grant = admission.optString("signaling_grant", "");
                mediaPrivacyPolicy = admission.optString("media_privacy_policy", "direct_allowed");
                peerEncryptionRequired = admission.optBoolean("peer_encryption_required", false);
                preflightChallenge = admission.optString("canary_challenge", "");

                if (hardwareAudioEnabled) {
                    VoiceAudioEngine eng = new VoiceAudioEngine(context, true, 25, new VoiceAudioEngine.Callbacks() {
                        @Override public void onUplinkFrame(byte[] pcm, int length, int sampleRate, boolean isMuted) {
                            long h = webrtcHandle.get();
                            if (h > 0L && !closed.get() && active.get() && length == 320) {
                                engineClient.pushUplinkPcm(h, pcm, length);
                            }
                        }
                        @Override public void onPlaybackFrame(boolean realFrame) {}
                        @Override public void onPermanentFocusLoss() { fail(R.string.audio_focus_lost); }
                        @Override public void onTransientFocusLoss() { if (events != null) events.state(R.string.audio_focus_suspended); }
                        @Override public void onFocusRegained() { if (events != null) events.state(R.string.audio_focus_resumed); }
                        @Override public void onCaptureError() { fail(R.string.audio_capture_stopped); }
                        @Override public void onPlaybackError() { fail(R.string.audio_playback_stopped); }
                    });
                    eng.start();
                    audioEngine = eng;
                }

                SignalingClient sc = new SignalingClient(api, wsPath, grant, new SignalingClient.Events() {
                    @Override public void onReady(JSONObject readyMsg) {
                        handleSignalingReady(readyMsg, preflightTimeoutMs);
                    }
                    @Override public void onMessage(JSONObject signalMsg) {
                        handleSignalingMessage(signalMsg, preflightTimeoutMs);
                    }
                    @Override public void onFallback(JSONObject fallbackMsg) {
                        if (!readyFuture.isDone()) {
                            readyFuture.completeExceptionally(new IOException("fallback_wss_requested"));
                        }
                        hostEvidenceLatch.countDown();
                    }
                    @Override public void onError(String code, String detail) {
                        if (!readyFuture.isDone()) {
                            readyFuture.completeExceptionally(new IOException(code + (detail.isEmpty() ? "" : ": " + detail)));
                        }
                        hostEvidenceLatch.countDown();
                    }
                    @Override public void onClosed(int code, String reason) {
                        if (!readyFuture.isDone()) {
                            readyFuture.completeExceptionally(new IOException("signaling_closed_" + code));
                        }
                        hostEvidenceLatch.countDown();
                    }
                });
                signaling = sc;
                sc.connectAndAwaitReady(6_000L);
            } catch (Exception e) {
                if (!readyFuture.isDone()) readyFuture.completeExceptionally(e);
            }
        });
        return readyFuture;
    }

    private void handleSignalingReady(JSONObject readyMsg, long preflightTimeoutMs) {
        if (closed.get()) return;
        String serverPolicy = readyMsg.optString("media_privacy_policy", "").trim();
        if ("relay_only".equals(mediaPrivacyPolicy)) {
            // Never permit silent downgrade from relay_only to direct_allowed.
            if (!serverPolicy.isEmpty() && !"relay_only".equals(serverPolicy)) {
                readyFuture.completeExceptionally(new IOException("media_privacy_policy_required: relay_only downgrade refused"));
                return;
            }
        } else if (!serverPolicy.isEmpty()) {
            mediaPrivacyPolicy = serverPolicy;
        }
        peerEncryptionRequired = readyMsg.optBoolean("peer_encryption_required", peerEncryptionRequired);
        String ch = readyMsg.optString("preflight_challenge").trim();
        if (!ch.isEmpty()) preflightChallenge = ch;
        JSONArray iceServers = readyMsg.optJSONArray("ice_servers");

        JSONObject cfg = new JSONObject();
        try {
            cfg.put("role", "caller");
            cfg.put("media_privacy_policy", mediaPrivacyPolicy);
            cfg.put("peer_encryption_required", peerEncryptionRequired);
            cfg.put("preflight_challenge", preflightChallenge);
            cfg.put("bound_runtime_handle", 0L); // Strictly separate from local VoWiFi!
            if (iceServers != null) cfg.put("ice_servers", iceServers);
            String dnsJson = context != null ? engineClient.activeDnsServersJson(context) : "[]";
            cfg.put("dns_servers", new JSONArray(dnsJson));
        } catch (JSONException ignored) {}

        long netHandle = context != null ? engineClient.activeNetworkHandle(context) : 0L;
        MddCoreBridge.DnsCallbacks dnsCb = context != null ? engineClient.networkScopedDns(context) : null;
        MddCoreBridge.AudioCallbacks audioCb = new MddCoreBridge.AudioCallbacks() {
            @Override public void onAudioFormat(int sampleRate, int channels) {}
            @Override public void onDownlinkPcm(byte[] pcm) {
                VoiceAudioEngine eng = audioEngine;
                if (eng != null && !closed.get() && pcm != null && pcm.length == 320) {
                    eng.enqueueDownlink(pcm);
                }
            }
        };
        MddCoreBridge.EventCallbacks evCb = eventJson -> {
            if (closed.get() || eventJson == null) return;
            try {
                JSONObject ev = new JSONObject(eventJson);
                String kind = ev.optString("kind");
                if ("local_candidate".equals(kind)) {
                    String cand = ev.optString("candidate");
                    if ("relay_only".equals(mediaPrivacyPolicy) && !cand.contains(" typ relay")) {
                        return;
                    }
                    SignalingClient sc = signaling;
                    if (sc != null) {
                        sc.sendCandidate(cand, ev.optString("sdp_mid", "0"),
                            ev.optInt("sdp_mline_index", 0), ev.optString("username_fragment"));
                    }
                } else if ("connection_state".equals(kind)) {
                    String st = ev.optString("state");
                    if ("failed".equals(st) || "closed".equals(st)) {
                        if (active.get()) {
                            fail(R.string.audio_lost);
                        } else if (!readyFuture.isDone()) {
                            readyFuture.completeExceptionally(new IOException("webrtc_connection_" + st));
                        }
                    }
                }
            } catch (JSONException ignored) {}
        };

        long handle = engineClient.create(audioCb, evCb, dnsCb, netHandle, cfg.toString());
        if (handle <= 0L) {
            readyFuture.completeExceptionally(new IOException("Failed to initialize WebRTC caller engine"));
            return;
        }
        if (!webrtcHandle.compareAndSet(0L, handle)) {
            engineClient.destroy(handle);
        }
    }

    private void tryCompletePreflight() {
        if (closed.get() || readyFuture.isDone()) return;
        if (localPreflightReady.get() && hostPreflightReady.get()) {
            JSONObject res = localPreflightResult.get();
            if (res != null) {
                readyFuture.complete(res);
            }
        }
    }

    private void handleSignalingMessage(JSONObject msg, long preflightTimeoutMs) {
        if (closed.get()) return;
        String kind = msg.optString("kind");

        if ("preflight_evidence".equals(kind)) {
            if ("caller".equalsIgnoreCase(msg.optString("endpoint_role").trim())) {
                return;
            }
            if (msg.optBoolean("preflight_ready", false)) {
                hostPreflightReady.set(true);
                hostEvidenceLatch.countDown();
                tryCompletePreflight();
            } else {
                String reason = msg.optString("reason", "").trim();
                if (!readyFuture.isDone()) {
                    readyFuture.completeExceptionally(
                        new IOException("host_preflight_failed" + (reason.isEmpty() ? "" : ": " + reason)));
                }
                hostEvidenceLatch.countDown();
            }
            return;
        }
        if ("transport_state".equals(kind)) {
            String reason = msg.optString("reason", "").trim().toLowerCase(Locale.ROOT);
            if (!active.get() && TERMINAL_HOST_TRANSPORT_REASONS.contains(reason)) {
                if (!readyFuture.isDone()) {
                    readyFuture.completeExceptionally(new IOException("host_transport_" + reason));
                }
                hostEvidenceLatch.countDown();
            }
            return;
        }
        if ("terminate".equals(kind)) {
            hostEvidenceLatch.countDown();
            if (active.get()) fail(R.string.audio_transport_closed);
            else if (!readyFuture.isDone()) readyFuture.completeExceptionally(new IOException("terminated_by_core"));
            return;
        }

        long h = webrtcHandle.get();
        if (h <= 0L) return;

        if ("offer".equals(kind)) {
            String sdp = msg.optString("sdp");
            io.execute(() -> {
                if (closed.get() || webrtcHandle.get() != h) return;
                try {
                    JSONObject ans = new JSONObject(engineClient.acceptOffer(h, sdp));
                    if (!ans.optBoolean("ok", false)) {
                        throw new IOException(ans.optString("error", "acceptOffer failed"));
                    }
                    SignalingClient sc = signaling;
                    if (sc != null) {
                        sc.sendAnswer(ans.getString("sdp"), ans.optString("username_fragment"));
                    }
                    if (!active.get() && preflightStarted.compareAndSet(false, true)) {
                        runPreflightAsync(h, preflightTimeoutMs);
                    }
                } catch (Exception e) {
                    if (!readyFuture.isDone()) readyFuture.completeExceptionally(e);
                    hostEvidenceLatch.countDown();
                }
            });
        } else if ("ice_candidate".equals(kind)) {
            String cand = msg.optString("candidate");
            if ("relay_only".equals(mediaPrivacyPolicy) && !cand.contains(" typ relay")) return;
            JSONObject cObj = Json.obj(
                "candidate", cand,
                "sdp_mid", msg.optString("sdp_mid", "0"),
                "sdp_mline_index", msg.optInt("sdp_mline_index", 0),
                "username_fragment", msg.optString("username_fragment")
            );
            io.execute(() -> {
                if (!closed.get() && webrtcHandle.get() == h) {
                    engineClient.addCandidate(h, cObj.toString());
                }
            });
        }
    }

    private void runPreflightAsync(long h, long timeoutMs) {
        io.execute(() -> {
            try {
                if (closed.get() || webrtcHandle.get() != h) return;
                long waitMs = Math.max(1_000L, Math.min(15_000L, timeoutMs > 0 ? timeoutMs : 10_000L));
                long startedNs = System.nanoTime();
                JSONObject res = new JSONObject(engineClient.runPreflight(h, preflightChallenge, (int) waitMs));
                if (!res.optBoolean("ok", false) || !res.optBoolean("ready", false)) {
                    throw new IOException(res.optString("error", "webrtc_preflight_failed"));
                }
                String localType = res.optString("local_type");
                String remoteType = res.optString("remote_type");
                if ("relay_only".equals(mediaPrivacyPolicy) && !"relay".equals(localType)) {
                    throw new IOException("media_privacy_policy_required: non-relay local candidate type " + localType);
                }
                selectedTier = ("relay".equals(localType) || "relay".equals(remoteType) || "relay_only".equals(mediaPrivacyPolicy))
                    ? "webrtc_turn" : "webrtc_direct";
                SignalingClient sc = signaling;
                if (sc != null) {
                    sc.sendPreflightEvidence(true, localType, remoteType, selectedTier);
                }
                localPreflightResult.set(res);
                localPreflightReady.set(true);
                tryCompletePreflight();
                if (!readyFuture.isDone() && !closed.get()) {
                    long elapsedMs = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - startedNs);
                    long remMs = Math.max(1_500L, waitMs - elapsedMs);
                    hostEvidenceLatch.await(remMs, TimeUnit.MILLISECONDS);
                    tryCompletePreflight();
                    if (!readyFuture.isDone() && !hostPreflightReady.get()) {
                        readyFuture.completeExceptionally(new IOException("host_preflight_evidence_timeout"));
                    }
                }
            } catch (Exception e) {
                if (!readyFuture.isDone()) readyFuture.completeExceptionally(e);
            }
        });
    }

    void markActive() {
        long h = webrtcHandle.get();
        if (closed.get() || h <= 0L) return;
        active.set(true);
        io.execute(() -> {
            if (!closed.get() && webrtcHandle.get() == h) {
                engineClient.promoteLive(h);
            }
        });
        if (events != null) events.state(R.string.audio_connected);
    }

    void requestIceRestart(String reason) {
        if (closed.get() || !active.get()) return;
        SignalingClient sc = signaling;
        if (sc != null) {
            sc.sendIceRestart(reason);
        }
    }

    boolean isPeerEncryptionRequired() { return peerEncryptionRequired; }
    String selectedTier() { return selectedTier; }
    boolean isActive() { return active.get() && !closed.get(); }
    boolean isClosed() { return closed.get(); }
    boolean isMuted() { return muted.get(); }

    void mute() {
        boolean next = !muted.get();
        muted.set(next);
        VoiceAudioEngine eng = audioEngine;
        if (eng != null) eng.setMuted(next);
        if (events != null) events.state(next ? R.string.audio_muted : R.string.audio_unmuted);
    }

    boolean speakerEnabled() {
        VoiceAudioEngine eng = audioEngine;
        return eng != null && eng.isSpeakerEnabled();
    }

    void speaker() {
        VoiceAudioEngine eng = audioEngine;
        if (eng == null) return;
        boolean next = !eng.isSpeakerEnabled();
        eng.setAudioRoute(next ? VoiceAudioEngine.AudioRoute.SPEAKER : VoiceAudioEngine.AudioRoute.EARPIECE);
        if (events != null) events.state(next ? R.string.audio_speaker : R.string.audio_earpiece);
    }

    UiText description() {
        if (closed.get()) return UiText.of(closedReason);
        if (!active.get()) return UiText.of(R.string.audio_checking);
        VoiceAudioEngine eng = audioEngine;
        VoiceAudioEngine.AudioRoute r = eng == null ? VoiceAudioEngine.AudioRoute.EARPIECE : eng.getAudioRoute();
        int routeRes = r == VoiceAudioEngine.AudioRoute.SPEAKER ? R.string.audio_speaker
            : r == VoiceAudioEngine.AudioRoute.BLUETOOTH ? R.string.audio_route_bluetooth : R.string.audio_earpiece;
        return UiText.of(R.string.audio_live_description,
            UiText.of(muted.get() ? R.string.audio_muted : R.string.audio_unmuted),
            UiText.of(routeRes));
    }

    /**
     * Tears down ONLY the WebRTC peer + signaling socket for zero-redial {@code fallback_wss}
     * without emitting a fatal call-end callback.
     */
    void disposeTransportOnly() {
        closed.set(true);
        hostEvidenceLatch.countDown();
        SignalingClient sc = signaling;
        signaling = null;
        if (sc != null) sc.close();
        long h = webrtcHandle.getAndSet(0L);
        if (h > 0L) engineClient.destroy(h);
        VoiceAudioEngine eng = audioEngine;
        audioEngine = null;
        if (eng != null) eng.close();
    }

    private void fail(int label) {
        if (!closed.compareAndSet(false, true)) return;
        closedReason = label;
        hostEvidenceLatch.countDown();
        readyFuture.completeExceptionally(new IOException("webrtc_audio_failed"));
        SignalingClient sc = signaling;
        signaling = null;
        if (sc != null) sc.close();
        long h = webrtcHandle.getAndSet(0L);
        if (h > 0L) engineClient.destroy(h);
        VoiceAudioEngine eng = audioEngine;
        audioEngine = null;
        if (eng != null) eng.close();
        if (events != null) events.ended(label);
    }

    @Override
    public void close() {
        hostEvidenceLatch.countDown();
        disposeTransportOnly();
        readyFuture.completeExceptionally(new IOException("WebRtcCallerAudio closed"));
    }
}
