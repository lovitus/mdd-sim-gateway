package com.lovitus.mddagent;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.Request;
import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;

/**
 * Dedicated client for Core's {@code GET /v1/signaling/ws} WebRTC signaling channel
 * ({@code go-runtime/internal/signaling/service.go}).
 *
 * <p>Invariants:
 * <ul>
 *   <li>NO query string on upgrade URL; authenticates via session cookie + HTTPS {@code Origin}.</li>
 *   <li>First frame sent immediately on open is {@code {"type":"signaling.auth","version":1,"grant":"..."}}.</li>
 *   <li>Consumes {@code signaling.ready}, {@code signaling.message}, {@code signaling.fallback},
 *       and {@code signaling.error} strictly within the 64 KiB frame cap.</li>
 * </ul>
 */
final class SignalingClient implements AutoCloseable {
    interface Events {
        void onReady(JSONObject readyMsg);
        void onMessage(JSONObject signalMsg);
        void onFallback(JSONObject fallbackMsg);
        void onError(String code, String detail);
        void onClosed(int code, String reason);
    }

    private final GatewayApi api;
    private final String wsPath;
    private final String grant;
    private final Events events;

    private final AtomicBoolean closed = new AtomicBoolean(false);
    private final CountDownLatch readyLatch = new CountDownLatch(1);
    private final AtomicReference<JSONObject> readyPayload = new AtomicReference<>();
    private final AtomicReference<String> connectFailure = new AtomicReference<>("");
    private volatile WebSocket socket;

    SignalingClient(GatewayApi api, String wsPath, String grant, Events events) {
        if (api == null) throw new IllegalArgumentException("GatewayApi is required");
        if (wsPath == null || wsPath.trim().isEmpty() || wsPath.contains("?")) {
            throw new IllegalArgumentException("Signaling wsPath must not contain query parameters");
        }
        if (grant == null || grant.trim().isEmpty()) {
            throw new IllegalArgumentException("Signaling grant is required");
        }
        this.api = api;
        this.wsPath = wsPath.trim();
        this.grant = grant.trim();
        this.events = events;
    }

    Request buildUpgradeRequest() throws IOException {
        String origin = api.endpoint == null || api.endpoint.origin == null ? "" : api.endpoint.origin.trim();
        if (origin.isEmpty()) {
            throw new IOException("Signaling Origin header is required");
        }
        return api.request(wsPath).header("Origin", origin).build();
    }

    JSONObject connectAndAwaitReady(long timeoutMs) throws IOException {
        if (closed.get()) throw new IOException("SignalingClient is already closed");
        Request req = buildUpgradeRequest();
        WebSocket ws = api.http.newWebSocket(req, new WebSocketListener() {
            @Override
            public void onOpen(WebSocket webSocket, Response response) {
                if (closed.get()) {
                    webSocket.cancel();
                    return;
                }
                JSONObject auth = Json.obj("type", "signaling.auth", "version", 1, "grant", grant);
                if (!webSocket.send(auth.toString())) {
                    failReady("Failed to send signaling.auth frame");
                }
            }

            @Override
            public void onMessage(WebSocket webSocket, String text) {
                if (closed.get() || webSocket != socket) return;
                if (text == null || text.length() > HostedTelephonyWire.MAX_MEDIA_SIGNAL_WIRE_BYTES) {
                    failReady("Signaling frame exceeds 64 KiB cap");
                    close();
                    return;
                }
                try {
                    JSONObject msg = new JSONObject(text);
                    String type = msg.optString("type");
                    if ("signaling.ready".equals(type)) {
                        readyPayload.set(msg);
                        readyLatch.countDown();
                        if (events != null) events.onReady(msg);
                    } else if ("signaling.message".equals(type)) {
                        if (events != null) events.onMessage(msg);
                    } else if ("signaling.fallback".equals(type)) {
                        if (events != null) events.onFallback(msg);
                    } else if ("signaling.error".equals(type)) {
                        String code = msg.optString("code", "signaling_error");
                        failReady("Signaling error: " + code);
                        if (events != null) events.onError(code, msg.optString("detail", code));
                    }
                } catch (JSONException invalid) {
                    failReady("Malformed signaling JSON frame");
                    close();
                }
            }

            @Override
            public void onClosing(WebSocket webSocket, int code, String reason) {
                webSocket.close(code, null);
            }

            @Override
            public void onClosed(WebSocket webSocket, int code, String reason) {
                if (webSocket != socket) return;
                failReady("Signaling WebSocket closed (" + code + ")");
                closed.set(true);
                if (events != null) events.onClosed(code, reason == null ? "" : reason);
            }

            @Override
            public void onFailure(WebSocket webSocket, Throwable t, Response response) {
                if (webSocket != socket) return;
                int status = response == null ? 0 : response.code();
                String detail = t == null ? "transport failure" : t.getMessage();
                failReady("Signaling WebSocket failed (http=" + status + "): " + detail);
                closed.set(true);
                if (events != null) events.onError("signaling_transport_failed", detail == null ? "" : detail);
            }
        });
        socket = ws;
        if (closed.get()) {
            ws.cancel();
            throw new IOException("SignalingClient closed during connect");
        }
        try {
            if (!readyLatch.await(Math.max(200L, timeoutMs), TimeUnit.MILLISECONDS)) {
                close();
                throw new IOException("Timed out waiting for signaling.ready");
            }
        } catch (InterruptedException interrupted) {
            Thread.currentThread().interrupt();
            close();
            throw new IOException("Interrupted waiting for signaling.ready", interrupted);
        }
        JSONObject ready = readyPayload.get();
        if (ready == null) {
            String err = connectFailure.get();
            close();
            throw new IOException(err.isEmpty() ? "Signaling authentication failed" : err);
        }
        return ready;
    }

    private void failReady(String reason) {
        connectFailure.compareAndSet("", reason == null ? "signaling failed" : reason);
        readyLatch.countDown();
    }

    boolean sendAnswer(String sdp, String usernameFragment) {
        JSONObject m = Json.obj("type", "signaling.message", "version", 1, "kind", "answer", "sdp", sdp);
        if (usernameFragment != null && !usernameFragment.isEmpty()) {
            try { m.put("username_fragment", usernameFragment); } catch (JSONException ignored) {}
        }
        return sendRaw(m);
    }

    boolean sendCandidate(String candidate, String sdpMid, int sdpMLineIndex, String usernameFragment) {
        JSONObject m = Json.obj("type", "signaling.message", "version", 1, "kind", "ice_candidate",
            "candidate", candidate, "sdp_mid", sdpMid == null ? "0" : sdpMid, "sdp_mline_index", Math.max(0, sdpMLineIndex));
        if (usernameFragment != null && !usernameFragment.isEmpty()) {
            try { m.put("username_fragment", usernameFragment); } catch (JSONException ignored) {}
        }
        return sendRaw(m);
    }

    boolean sendIceRestart(String reason) {
        return sendRaw(Json.obj("type", "signaling.message", "version", 1, "kind", "ice_restart",
            "reason", reason == null ? "network_changed" : reason));
    }

    boolean sendPreflightEvidence(boolean ready, String localType, String remoteType, String transportTier) {
        JSONObject m = Json.obj("type", "signaling.message", "version", 1, "kind", "preflight_evidence",
            "preflight_ready", ready);
        try {
            if (localType != null && !localType.isEmpty()) m.put("selected_local_type", localType);
            if (remoteType != null && !remoteType.isEmpty()) m.put("selected_remote_type", remoteType);
            if (transportTier != null && !transportTier.isEmpty()) m.put("transport_tier", transportTier);
        } catch (JSONException ignored) {}
        return sendRaw(m);
    }

    boolean sendFallbackWss(String reason) {
        return sendRaw(Json.obj("type", "signaling.message", "version", 1, "kind", "fallback_wss",
            "reason", reason == null ? "webrtc_preflight_failed" : reason));
    }

    private boolean sendRaw(JSONObject payload) {
        if (closed.get() || payload == null) return false;
        WebSocket ws = socket;
        if (ws == null) return false;
        String encoded = payload.toString();
        if (encoded.getBytes(java.nio.charset.StandardCharsets.UTF_8).length > HostedTelephonyWire.MAX_MEDIA_SIGNAL_WIRE_BYTES) {
            return false;
        }
        return ws.send(encoded);
    }

    boolean isClosed() {
        return closed.get();
    }

    @Override
    public void close() {
        closed.set(true);
        readyLatch.countDown();
        WebSocket ws = socket;
        socket = null;
        if (ws != null) {
            try { ws.close(1000, "closed"); } catch (RuntimeException ignored) { ws.cancel(); }
        }
    }
}
