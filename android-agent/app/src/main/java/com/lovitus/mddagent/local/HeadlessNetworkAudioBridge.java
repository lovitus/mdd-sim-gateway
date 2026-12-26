package com.lovitus.mddagent.local;

import com.lovitus.mddagent.nativebridge.MddCoreBridge;

import org.json.JSONObject;

import java.io.IOException;
import java.util.ArrayDeque;
import java.util.Arrays;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okio.ByteString;

/**
 * Headless binary PCM bridge for Core's {@code /v1/agent/media/ws} broker
 * ({@code go-runtime/internal/agentmedia/broker.go} + {@code hostedmedia/browser.go}).
 *
 * <p>Invariants:
 * <ul>
 *   <li>ZERO {@code VoiceAudioEngine}, ZERO {@code AudioRecord}/{@code AudioTrack}, ZERO
 *       {@code RECORD_AUDIO} permission, and ZERO microphone FGS requirement.</li>
 *   <li>Strict initial {@code agent.media.ready} JSON ACK verification before becoming ready.</li>
 *   <li>Exact 320-byte 8 kHz mono S16LE binary PCM frames (zero per-frame JSON) with automatic
 *       16 kHz ↔ 8 kHz conversion when a carrier negotiates AMR-WB.</li>
 *   <li>Bounded drop-oldest 5-frame (~100 ms) outbound queue drained by a dedicated writer thread
 *       so slow network I/O never stalls carrier RTP callbacks or control teardown.</li>
 *   <li>Pre-admission {@link Mode#CANARY} echoes incoming 320B binary canary frames back to Core
 *       without ever touching carrier uplink or host audio; {@link #switchToLiveCall()} atomically
 *       flushes the outbound queue and framing buffer before live carrier PCM admission.</li>
 * </ul>
 */
public final class HeadlessNetworkAudioBridge implements MddCoreBridge.AudioCallbacks, AutoCloseable {
    public static final int WIRE_SAMPLE_RATE = 8000;
    public static final int PCM_FRAME_BYTES = 320; // 8000 Hz * 2 bytes * 20 ms
    public static final int DEFAULT_QUEUE_CAPACITY = 5; // ~100 ms drop-oldest low-latency queue

    public enum Mode {
        CANARY,
        LIVE
    }

    public interface UplinkSink {
        void onUplinkPcm(int sampleRate, byte[] pcm, int length);
    }

    private final OkHttpClient httpClient;
    private final Request request;
    private final String mediaSessionId;
    private final UplinkSink uplinkSink;
    private final Runnable onDisconnected;
    private final int queueCapacity;

    private final Object queueLock = new Object();
    private final ArrayDeque<byte[]> outboundQueue = new ArrayDeque<>();
    private final byte[] downlinkResidual = new byte[PCM_FRAME_BYTES];
    private int downlinkResidualLen = 0;

    private final AtomicReference<Mode> mode = new AtomicReference<>(Mode.CANARY);
    private final AtomicLong epoch = new AtomicLong(0L);
    private final AtomicBoolean closed = new AtomicBoolean(false);
    private final AtomicBoolean disconnectNotified = new AtomicBoolean(false);

    private final CountDownLatch readyLatch = new CountDownLatch(1);
    private volatile boolean ready;
    private volatile String readyFailure = "";
    private volatile WebSocket socket;
    private volatile Thread writerThread;
    private volatile int carrierSampleRate = WIRE_SAMPLE_RATE;

    private final AtomicLong droppedDownlinkFrames = new AtomicLong(0L);
    private final AtomicLong canaryEchoedFrames = new AtomicLong(0L);
    private final AtomicLong liveUplinkFrames = new AtomicLong(0L);
    private final AtomicLong liveDownlinkFrames = new AtomicLong(0L);

    public HeadlessNetworkAudioBridge(OkHttpClient httpClient,
                                      Request request,
                                      String mediaSessionId,
                                      UplinkSink uplinkSink,
                                      Runnable onDisconnected) {
        this(httpClient, request, mediaSessionId, uplinkSink, onDisconnected, DEFAULT_QUEUE_CAPACITY);
    }

    public HeadlessNetworkAudioBridge(OkHttpClient httpClient,
                                      Request request,
                                      String mediaSessionId,
                                      UplinkSink uplinkSink,
                                      Runnable onDisconnected,
                                      int queueCapacity) {
        if (httpClient == null) throw new IllegalArgumentException("OkHttpClient is required");
        if (request == null) throw new IllegalArgumentException("WebSocket Request is required");
        if (mediaSessionId == null || mediaSessionId.trim().isEmpty()) {
            throw new IllegalArgumentException("mediaSessionId is required");
        }
        this.httpClient = httpClient;
        this.request = request;
        this.mediaSessionId = mediaSessionId.trim();
        this.uplinkSink = uplinkSink;
        this.onDisconnected = onDisconnected;
        this.queueCapacity = Math.max(1, queueCapacity);
    }

    /**
     * Configures an authenticated Agent media WebSocket upgrade request matching Core's
     * {@code agentmedia.Broker.ServeHTTP} headers while stripping browser session cookies.
     */
    public static Request buildMediaWebSocketRequest(Request.Builder baseBuilder,
                                                     String agentId,
                                                     String agentToken,
                                                     String processGeneration,
                                                     String mediaSessionId,
                                                     String mediaToken) {
        if (baseBuilder == null) throw new IllegalArgumentException("Request.Builder is required");
        return baseBuilder
            .removeHeader("X-MDD-Session")
            .removeHeader("Cookie")
            .header("Authorization", "Bearer " + (agentToken == null ? "" : agentToken.trim()))
            .header("X-MDD-Agent-ID", agentId == null ? "" : agentId.trim())
            .header("X-MDD-Agent-Generation", processGeneration == null ? "" : processGeneration.trim())
            .header("X-MDD-Media-Session", mediaSessionId == null ? "" : mediaSessionId.trim())
            .header("X-MDD-Media-Token", mediaToken == null ? "" : mediaToken.trim())
            .build();
    }

    /**
     * Opens {@code /v1/agent/media/ws} and blocks until Core sends the strict
     * {@code agent.media.ready} ACK for {@code mediaSessionId} or {@code timeoutMs} elapses.
     */
    public void connectAndAwaitReady(long timeoutMs) throws IOException {
        if (closed.get()) throw new IOException("Headless media bridge is already closed");
        final long myEpoch = epoch.incrementAndGet();
        final WebSocket ws = httpClient.newWebSocket(request, new WebSocketListener() {
            @Override
            public void onMessage(WebSocket webSocket, String text) {
                if (closed.get() || epoch.get() != myEpoch || socket != webSocket) return;
                if (!ready) {
                    try {
                        JSONObject ack = new JSONObject(text);
                        if (!"agent.media.ready".equals(ack.optString("type"))
                                || ack.optInt("version", 0) != 1
                                || !mediaSessionId.equals(ack.optString("session_id"))) {
                            failConnection(myEpoch, webSocket, "Invalid agent.media.ready ACK");
                            return;
                        }
                        ready = true;
                        startWriterThread(myEpoch, webSocket);
                        readyLatch.countDown();
                    } catch (Exception invalid) {
                        failConnection(myEpoch, webSocket, "Malformed agent.media.ready ACK");
                    }
                    return;
                }
                // After agent.media.ready, /v1/agent/media/ws carries strictly 320-byte binary PCM.
                failConnection(myEpoch, webSocket, "Unexpected text frame on agent media WebSocket");
            }

            @Override
            public void onMessage(WebSocket webSocket, ByteString bytes) {
                if (closed.get() || epoch.get() != myEpoch || socket != webSocket || !ready) return;
                if (bytes == null || bytes.size() != PCM_FRAME_BYTES) {
                    failConnection(myEpoch, webSocket, "Invalid binary PCM frame size from Core");
                    return;
                }
                byte[] frame = bytes.toByteArray();
                if (mode.get() == Mode.CANARY) {
                    // Isolated end-to-end duplex canary: echo straight back to Core, never touching carrier.
                    canaryEchoedFrames.incrementAndGet();
                    enqueueOutboundFrame(frame);
                    return;
                }
                liveUplinkFrames.incrementAndGet();
                UplinkSink sink = uplinkSink;
                if (sink != null) {
                    int rate = carrierSampleRate;
                    if (rate == 16000) {
                        byte[] up16 = upsample8kTo16k(frame);
                        sink.onUplinkPcm(16000, up16, up16.length);
                    } else {
                        sink.onUplinkPcm(WIRE_SAMPLE_RATE, frame, frame.length);
                    }
                }
            }

            @Override
            public void onClosing(WebSocket webSocket, int code, String reason) {
                webSocket.close(code, null);
            }

            @Override
            public void onClosed(WebSocket webSocket, int code, String reason) {
                failConnection(myEpoch, webSocket, "Agent media WebSocket closed (" + code + ")");
            }

            @Override
            public void onFailure(WebSocket webSocket, Throwable t, Response response) {
                int code = response == null ? 0 : response.code();
                String msg = t == null ? "transport failure" : t.getMessage();
                failConnection(myEpoch, webSocket, "Agent media WebSocket failed (http=" + code + "): " + msg);
            }
        });
        socket = ws;
        if (closed.get() || epoch.get() != myEpoch) {
            ws.cancel();
            throw new IOException("Headless media bridge closed during connect");
        }
        long waitMs = Math.max(100L, timeoutMs);
        try {
            if (!readyLatch.await(waitMs, TimeUnit.MILLISECONDS)) {
                close();
                throw new IOException("Timed out waiting for agent.media.ready ACK");
            }
        } catch (InterruptedException interrupted) {
            Thread.currentThread().interrupt();
            close();
            throw new IOException("Interrupted waiting for agent.media.ready ACK", interrupted);
        }
        if (!ready) {
            String err = readyFailure.isEmpty() ? "Agent media handshake failed" : readyFailure;
            close();
            throw new IOException(err);
        }
    }

    /**
     * Atomically transitions from pre-admission {@link Mode#CANARY} to {@link Mode#LIVE},
     * flushing all buffered canary frames and framing residuals so zero canary audio can
     * leak into the live carrier call.
     */
    public void switchToLiveCall() {
        synchronized (queueLock) {
            outboundQueue.clear();
            downlinkResidualLen = 0;
            mode.set(Mode.LIVE);
            queueLock.notifyAll();
        }
    }

    public Mode mode() {
        return mode.get();
    }

    public boolean isReady() {
        return ready && !closed.get();
    }

    public boolean isClosed() {
        return closed.get();
    }

    public String mediaSessionId() {
        return mediaSessionId;
    }

    public long droppedDownlinkFrames() {
        return droppedDownlinkFrames.get();
    }

    public long canaryEchoedFrames() {
        return canaryEchoedFrames.get();
    }

    public long liveUplinkFrames() {
        return liveUplinkFrames.get();
    }

    public long liveDownlinkFrames() {
        return liveDownlinkFrames.get();
    }

    @Override
    public void onAudioFormat(int sampleRate, int channels) {
        if (sampleRate == 16000 || sampleRate == 8000) {
            carrierSampleRate = sampleRate;
        }
    }

    @Override
    public void onDownlinkPcm(byte[] pcm) {
        if (pcm == null || pcm.length == 0 || closed.get() || !ready) return;
        if (mode.get() != Mode.LIVE) return; // Never leak carrier frames during canary preflight.

        byte[] pcm8k = (carrierSampleRate == 16000) ? downsample16kTo8k(pcm) : pcm;
        if (pcm8k.length == 0) return;

        synchronized (queueLock) {
            if (closed.get() || mode.get() != Mode.LIVE) return;
            // Fast path: exact 320B aligned frame with empty residual.
            if (downlinkResidualLen == 0 && pcm8k.length == PCM_FRAME_BYTES) {
                enqueueOutboundFrameLocked(Arrays.copyOf(pcm8k, PCM_FRAME_BYTES));
                liveDownlinkFrames.incrementAndGet();
                return;
            }
            int offset = 0;
            while (offset < pcm8k.length) {
                int need = PCM_FRAME_BYTES - downlinkResidualLen;
                int take = Math.min(need, pcm8k.length - offset);
                System.arraycopy(pcm8k, offset, downlinkResidual, downlinkResidualLen, take);
                downlinkResidualLen += take;
                offset += take;
                if (downlinkResidualLen == PCM_FRAME_BYTES) {
                    enqueueOutboundFrameLocked(Arrays.copyOf(downlinkResidual, PCM_FRAME_BYTES));
                    liveDownlinkFrames.incrementAndGet();
                    downlinkResidualLen = 0;
                }
            }
        }
    }

    /** Enqueues one exact 320-byte frame non-blockingly with drop-oldest overflow bound. */
    void enqueueOutboundFrame(byte[] frame) {
        if (frame == null || frame.length != PCM_FRAME_BYTES || closed.get()) return;
        synchronized (queueLock) {
            if (closed.get()) return;
            enqueueOutboundFrameLocked(frame);
        }
    }

    private void enqueueOutboundFrameLocked(byte[] frame) {
        while (outboundQueue.size() >= queueCapacity) {
            outboundQueue.pollFirst();
            droppedDownlinkFrames.incrementAndGet();
        }
        outboundQueue.addLast(frame);
        queueLock.notifyAll();
    }

    private void startWriterThread(long myEpoch, WebSocket ws) {
        Thread t = new Thread(() -> {
            try {
                while (!closed.get() && epoch.get() == myEpoch && socket == ws) {
                    byte[] next;
                    synchronized (queueLock) {
                        while (!closed.get() && epoch.get() == myEpoch && outboundQueue.isEmpty()) {
                            queueLock.wait(250L);
                        }
                        if (closed.get() || epoch.get() != myEpoch) break;
                        next = outboundQueue.pollFirst();
                    }
                    if (next == null) continue;
                    if (!ws.send(ByteString.of(next))) {
                        failConnection(myEpoch, ws, "Agent media WebSocket send failed");
                        break;
                    }
                }
            } catch (InterruptedException ignored) {
                Thread.currentThread().interrupt();
            }
        }, "mdd-headless-pcm-" + mediaSessionId.substring(0, Math.min(8, mediaSessionId.length())));
        t.setDaemon(true);
        writerThread = t;
        t.start();
    }

    private void failConnection(long myEpoch, WebSocket ws, String reason) {
        if (epoch.get() != myEpoch) return;
        if (!ready && readyFailure.isEmpty()) {
            readyFailure = reason == null ? "Agent media disconnected" : reason;
        }
        readyLatch.countDown();
        boolean firstClose = closed.compareAndSet(false, true);
        epoch.incrementAndGet();
        synchronized (queueLock) {
            outboundQueue.clear();
            downlinkResidualLen = 0;
            queueLock.notifyAll();
        }
        if (ws != null) {
            try {
                ws.cancel();
            } catch (RuntimeException ignored) {
            }
        }
        if (socket == ws) socket = null;
        Thread wt = writerThread;
        writerThread = null;
        if (wt != null && wt != Thread.currentThread()) wt.interrupt();
        if (firstClose && disconnectNotified.compareAndSet(false, true)) {
            Runnable cb = onDisconnected;
            if (cb != null) {
                try {
                    cb.run();
                } catch (RuntimeException ignored) {
                }
            }
        }
    }

    @Override
    public void close() {
        boolean first = closed.compareAndSet(false, true);
        epoch.incrementAndGet();
        readyLatch.countDown();
        synchronized (queueLock) {
            outboundQueue.clear();
            downlinkResidualLen = 0;
            queueLock.notifyAll();
        }
        WebSocket ws = socket;
        socket = null;
        if (ws != null) {
            try {
                ws.close(1000, "closed");
            } catch (RuntimeException ignored) {
                ws.cancel();
            }
        }
        Thread wt = writerThread;
        writerThread = null;
        if (wt != null && wt != Thread.currentThread()) wt.interrupt();
        if (first) {
            disconnectNotified.set(true);
        }
    }

    /** 2:1 averaged decimation for AMR-WB 16 kHz mono S16LE -> Core WSS 8 kHz mono S16LE. */
    static byte[] downsample16kTo8k(byte[] in16) {
        int pairs = in16.length / 4;
        if (pairs <= 0) return new byte[0];
        byte[] out = new byte[pairs * 2];
        for (int i = 0; i < pairs; i++) {
            int idx = i * 4;
            short s0 = (short) ((in16[idx] & 0xFF) | (in16[idx + 1] << 8));
            short s1 = (short) ((in16[idx + 2] & 0xFF) | (in16[idx + 3] << 8));
            short avg = (short) ((s0 + s1) >> 1);
            out[i * 2] = (byte) (avg & 0xFF);
            out[i * 2 + 1] = (byte) ((avg >>> 8) & 0xFF);
        }
        return out;
    }

    /** 1:2 linear interpolation for Core WSS 8 kHz mono S16LE -> AMR-WB 16 kHz mono S16LE. */
    static byte[] upsample8kTo16k(byte[] in8) {
        int samples = in8.length / 2;
        if (samples <= 0) return new byte[0];
        byte[] out = new byte[samples * 4];
        for (int i = 0; i < samples; i++) {
            int idx = i * 2;
            short cur = (short) ((in8[idx] & 0xFF) | (in8[idx + 1] << 8));
            short next = (i + 1 < samples)
                ? (short) ((in8[idx + 2] & 0xFF) | (in8[idx + 3] << 8))
                : cur;
            short mid = (short) ((cur + next) >> 1);
            int o = i * 4;
            out[o] = (byte) (cur & 0xFF);
            out[o + 1] = (byte) ((cur >>> 8) & 0xFF);
            out[o + 2] = (byte) (mid & 0xFF);
            out[o + 3] = (byte) ((mid >>> 8) & 0xFF);
        }
        return out;
    }
}
