package com.lovitus.mddagent.local;

import org.junit.Test;

import java.util.Arrays;

import okhttp3.OkHttpClient;
import okhttp3.Request;

import static org.junit.Assert.*;

/**
 * Deterministic unit tests for {@link HeadlessNetworkAudioBridge} bounded drop-oldest
 * queue capacity (~100 ms / 5 frames), canary flush isolation, and 16 kHz ↔ 8 kHz resampling.
 */
public class HeadlessNetworkAudioBridgeQueueTest {

    @Test
    public void boundedDropOldestQueueAndResamplingMath() {
        OkHttpClient client = new OkHttpClient();
        Request req = new Request.Builder().url("https://localhost/v1/agent/media/ws").build();
        try (HeadlessNetworkAudioBridge bridge = new HeadlessNetworkAudioBridge(
                client, req, "msess-q", (r, p, l) -> {}, null, 5)) {
            assertEquals(HeadlessNetworkAudioBridge.Mode.CANARY, bridge.mode());
            for (int i = 0; i < 8; i++) {
                byte[] f = new byte[HeadlessNetworkAudioBridge.PCM_FRAME_BYTES];
                Arrays.fill(f, (byte) i);
                bridge.enqueueOutboundFrame(f);
            }
            assertEquals("8 frames into capacity-5 queue must drop exactly 3 oldest non-blockingly",
                3L, bridge.droppedDownlinkFrames());

            // Invalid frame length must be ignored without corrupting queue.
            bridge.enqueueOutboundFrame(new byte[160]);
            assertEquals(3L, bridge.droppedDownlinkFrames());

            // switchToLiveCall() flushes any buffered canary frames cleanly.
            bridge.switchToLiveCall();
            assertEquals(HeadlessNetworkAudioBridge.Mode.LIVE, bridge.mode());
            for (int i = 0; i < 5; i++) {
                byte[] f = new byte[HeadlessNetworkAudioBridge.PCM_FRAME_BYTES];
                Arrays.fill(f, (byte) (10 + i));
                bridge.enqueueOutboundFrame(f);
            }
            assertEquals("After flush, 5 new frames fit without additional drops",
                3L, bridge.droppedDownlinkFrames());
            bridge.enqueueOutboundFrame(new byte[HeadlessNetworkAudioBridge.PCM_FRAME_BYTES]);
            assertEquals("6th frame triggers drop-oldest overflow", 4L, bridge.droppedDownlinkFrames());
        }

        // Verify 16 kHz <-> 8 kHz exact framing and DC signal preservation.
        byte[] in16 = new byte[640];
        for (int i = 0; i < 320; i++) {
            short sample = 1000;
            in16[i * 2] = (byte) (sample & 0xFF);
            in16[i * 2 + 1] = (byte) ((sample >>> 8) & 0xFF);
        }
        byte[] down8 = HeadlessNetworkAudioBridge.downsample16kTo8k(in16);
        assertEquals(320, down8.length);
        short s0 = (short) ((down8[0] & 0xFF) | (down8[1] << 8));
        assertEquals(1000, s0);

        byte[] up16 = HeadlessNetworkAudioBridge.upsample8kTo16k(down8);
        assertEquals(640, up16.length);
        short u0 = (short) ((up16[0] & 0xFF) | (up16[1] << 8));
        short u1 = (short) ((up16[2] & 0xFF) | (up16[3] << 8));
        assertEquals(1000, u0);
        assertEquals(1000, u1);
    }
}
