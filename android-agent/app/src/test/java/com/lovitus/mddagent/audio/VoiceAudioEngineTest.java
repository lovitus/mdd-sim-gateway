package com.lovitus.mddagent.audio;

import org.junit.Test;

import java.util.Arrays;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;

public class VoiceAudioEngineTest {
    private static VoiceAudioEngine newStartedRingEngine(int capacity) throws Exception {
        VoiceAudioEngine engine = new VoiceAudioEngine(null, false, capacity, new VoiceAudioEngine.Callbacks() {
            @Override
            public void onUplinkFrame(byte[] pcm, int length, int sampleRate, boolean muted) {}
        });
        engine.start();
        return engine;
    }

    @Test
    public void enqueueDownlinkCopiesSynchronouslyBeforeReturning() throws Exception {
        try (VoiceAudioEngine engine = newStartedRingEngine(8)) {
            byte[] callerBuf = new byte[320];
            Arrays.fill(callerBuf, (byte) 0x5A);
            engine.enqueueDownlink(callerBuf);

            // Immediately overwrite the caller buffer (simulating JNI/WebSocket buffer reuse).
            Arrays.fill(callerBuf, (byte) 0x11);

            byte[] out = new byte[320];
            int len = engine.pollDownlink(out, 0);
            assertEquals(320, len);
            byte[] expected = new byte[320];
            Arrays.fill(expected, (byte) 0x5A);
            assertArrayEquals(expected, out);
        }
    }

    @Test
    public void circularRingWrapsAroundAndDropsOldestOnOverflow() throws Exception {
        // Queue capacity is clamped to at least 8 slots.
        try (VoiceAudioEngine engine = newStartedRingEngine(8)) {
            byte[] frame = new byte[320];
            byte[] out = new byte[640];

            // First wrap-around cycle: enqueue 6, drain 6.
            for (int i = 1; i <= 6; i++) {
                Arrays.fill(frame, (byte) i);
                engine.enqueueDownlink(frame);
            }
            for (int i = 1; i <= 6; i++) {
                assertEquals(320, engine.pollDownlink(out, 0));
                assertEquals((byte) i, out[0]);
                assertEquals((byte) i, out[319]);
            }
            // Empty queue returns 0 on underrun.
            assertEquals(0, engine.pollDownlink(out, 0));

            // Overflow across wrap-around: push 11 frames into 8-slot ring -> frames 4..11 remain.
            for (int i = 1; i <= 11; i++) {
                Arrays.fill(frame, (byte) i);
                engine.enqueueDownlink(frame);
            }
            for (int i = 4; i <= 11; i++) {
                assertEquals(320, engine.pollDownlink(out, 0));
                assertEquals((byte) i, out[0]);
                assertEquals((byte) i, out[319]);
            }
            assertEquals(0, engine.pollDownlink(out, 0));
        }
    }

    @Test
    public void supports16kHzFramesAndClearDownlinkQueue() throws Exception {
        try (VoiceAudioEngine engine = newStartedRingEngine(8)) {
            byte[] frame16k = new byte[640];
            Arrays.fill(frame16k, (byte) 0x7F);
            engine.enqueueDownlink(frame16k);
            Arrays.fill(frame16k, (byte) 0x00);

            byte[] out = new byte[640];
            assertEquals(640, engine.pollDownlink(out, 0));
            assertEquals((byte) 0x7F, out[0]);
            assertEquals((byte) 0x7F, out[639]);

            engine.enqueueDownlink(new byte[320]);
            engine.clearDownlinkQueue();
            assertEquals(0, engine.pollDownlink(out, 0));
        }
    }
}
