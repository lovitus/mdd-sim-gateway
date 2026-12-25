package com.lovitus.mddagent;

import com.lovitus.mddagent.storage.EncryptedJsonStore;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.io.UncheckedIOException;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

import static org.junit.Assert.*;

/** Unit tests for EncryptedJsonStore fail-closed/zero-idle-write invariants and NativeAudio signal threshold. */
public class EncryptedJsonStoreTest {
    @Test
    public void zeroIdleWriteAndMutatorAbortAvoidUnnecessaryBackendWrites() {
        EncryptedJsonStore.InMemoryBackend mem = new EncryptedJsonStore.InMemoryBackend();
        AtomicInteger writes = new AtomicInteger();
        EncryptedJsonStore store = new EncryptedJsonStore(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() { return mem.read(); }
            @Override public void write(JSONObject root) {
                writes.incrementAndGet();
                mem.write(root);
            }
        }, "test-store");

        store.update(copy -> {
            copy.put("key", "value-1");
            return true;
        });
        assertEquals(1, writes.get());

        // Identical content must not trigger disk write
        store.update(copy -> {
            copy.put("key", "value-1");
            return true;
        });
        assertEquals(1, writes.get());

        // Mutator returning false aborts without writing
        store.update(copy -> {
            copy.put("key", "value-2");
            return false;
        });
        assertEquals(1, writes.get());
        assertEquals("value-1", store.snapshot().optString("key"));
    }

    @Test
    public void unreadableBackendRefusesOverwriteAndWriteFailurePreservesCache() {
        AtomicInteger unreadableWrites = new AtomicInteger();
        EncryptedJsonStore unreadable = new EncryptedJsonStore(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() throws IOException { throw new IOException("corrupt"); }
            @Override public void write(JSONObject root) { unreadableWrites.incrementAndGet(); }
        }, "corrupt-store");

        assertEquals(0, unreadable.snapshot().length());
        assertThrows(UncheckedIOException.class, () -> unreadable.update(copy -> {
            copy.put("x", 1);
            return true;
        }));
        assertEquals(0, unreadableWrites.get());

        EncryptedJsonStore.InMemoryBackend backing = new EncryptedJsonStore.InMemoryBackend();
        AtomicBoolean failWrite = new AtomicBoolean();
        EncryptedJsonStore store = new EncryptedJsonStore(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() { return backing.read(); }
            @Override public void write(JSONObject root) throws IOException {
                if (failWrite.get()) throw new IOException("io-err");
                backing.write(root);
            }
        }, "retry-store");

        store.update(copy -> {
            copy.put("committed", "v1");
            return true;
        });
        failWrite.set(true);
        assertThrows(UncheckedIOException.class, () -> store.update(copy -> {
            copy.put("committed", "v2");
            return true;
        }));
        assertEquals("v1", store.snapshot().optString("committed"));

        failWrite.set(false);
        store.update(copy -> {
            copy.put("committed", "v2");
            return true;
        });
        assertEquals("v2", store.snapshot().optString("committed"));
    }

    @Test
    public void nativeAudioMeasureRespectsAmplitudeAndSampleThreshold() {
        byte[] silence = new byte[320];
        AtomicLong peak = new AtomicLong();
        assertFalse(NativeAudio.measure(silence, silence.length, peak));
        assertEquals(0L, peak.get());

        // 7 samples at amplitude 200 (< 8 required) -> false
        byte[] seven = new byte[320];
        for (int i = 0; i < 7; i++) {
            seven[i * 2] = (byte) 200;
            seven[i * 2 + 1] = 0;
        }
        peak.set(0);
        assertFalse(NativeAudio.measure(seven, seven.length, peak));
        assertEquals(200L, peak.get());

        // 8 samples at amplitude 200 -> true
        byte[] eight = new byte[320];
        for (int i = 0; i < 8; i++) {
            eight[i * 2] = (byte) 200;
            eight[i * 2 + 1] = 0;
        }
        peak.set(0);
        assertTrue(NativeAudio.measure(eight, eight.length, peak));
        assertEquals(200L, peak.get());

        // 8 samples at +-4 LSB and exact +-8 boundary -> false
        for (short amplitude : new short[]{4, -4, 8, -8}) {
            byte[] belowOrBoundary = new byte[320];
            for (int i = 0; i < 8; i++) {
                belowOrBoundary[i * 2] = (byte) (amplitude & 0xff);
                belowOrBoundary[i * 2 + 1] = (byte) ((amplitude >> 8) & 0xff);
            }
            peak.set(0);
            assertFalse("amplitude " + amplitude + " should stay below >8 threshold",
                NativeAudio.measure(belowOrBoundary, belowOrBoundary.length, peak));
            assertEquals(Math.abs((long) amplitude), peak.get());
        }

        // 8 samples at quiet-room physical mic amplitude +-24 -> true
        for (short amplitude : new short[]{24, -24}) {
            byte[] quiet = new byte[320];
            for (int i = 0; i < 8; i++) {
                quiet[i * 2] = (byte) (amplitude & 0xff);
                quiet[i * 2 + 1] = (byte) ((amplitude >> 8) & 0xff);
            }
            peak.set(0);
            assertTrue("amplitude " + amplitude + " should pass >8 threshold",
                NativeAudio.measure(quiet, quiet.length, peak));
            assertEquals(Math.abs((long) amplitude), peak.get());
        }
    }
}
