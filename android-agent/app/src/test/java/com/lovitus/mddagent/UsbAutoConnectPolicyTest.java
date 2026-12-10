package com.lovitus.mddagent;

import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.JSONObject;
import org.junit.Test;

import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.*;

public class UsbAutoConnectPolicyTest {

    private static final class SpyBackend implements UsbPreferences.StorageBackend {
        final UsbPreferences.InMemoryBackend inner = new UsbPreferences.InMemoryBackend();
        final AtomicInteger reads = new AtomicInteger();
        final AtomicInteger writes = new AtomicInteger();

        @Override
        public JSONObject read() {
            reads.incrementAndGet();
            return inner.read();
        }

        @Override
        public void write(JSONObject root) {
            writes.incrementAndGet();
            inner.write(root);
        }
    }

    @Test
    public void prePermissionResolveReaderKeyIsNullAndSecurityExceptionSafe() {
        assertEquals("usb:unknown", UsbPreferences.resolveReaderKey(null, null, 0, 1));
        assertEquals("usb:unknown", UsbPreferences.resolveReaderKey(null, null));
        assertEquals("USB CCID", UsbPreferences.buildLabel(null, null));
    }

    @Test
    public void persistedVidPidSerialAndCompositeIfIndexRoundTripWithZeroIdleWrites() {
        SpyBackend spy = new SpyBackend();
        UsbPreferences prefs = new UsbPreferences(spy);

        String singleKey = "072f:90cc:SN123456";
        String compositeKey = "072f:90cc:SN123456:if1";

        UsbPreferences.ReaderPref p1 = new UsbPreferences.ReaderPref(
            singleKey, "ACS ACR39U", true, UsbPreferences.PreferredMode.AUTO, true);
        UsbPreferences.ReaderPref p2 = new UsbPreferences.ReaderPref(
            compositeKey, "Composite Slot 1", false, UsbPreferences.PreferredMode.LOCAL, false);

        prefs.saveReaderPref(p1);
        prefs.saveReaderPref(p2);
        assertEquals(2, spy.writes.get());

        // Re-saving identical preferences must not write to disk (zero-idle-write invariant)
        prefs.saveReaderPref(p1);
        prefs.saveReaderPref(p2);
        assertEquals(2, spy.writes.get());

        // Fresh instance reading from backend restores exact persisted values
        UsbPreferences reloaded = new UsbPreferences(spy);
        UsbPreferences.ReaderPref loaded1 = reloaded.getReaderPref(singleKey, "fallback");
        assertEquals(singleKey, loaded1.readerKey);
        assertEquals("ACS ACR39U", loaded1.label);
        assertTrue(loaded1.autoConnect);
        assertEquals(UsbPreferences.PreferredMode.AUTO, loaded1.preferredMode);
        assertTrue(loaded1.autoShareWhenOnline);

        UsbPreferences.ReaderPref loaded2 = reloaded.getReaderPref(compositeKey, "fallback");
        assertEquals(compositeKey, loaded2.readerKey);
        assertFalse(loaded2.autoConnect);
        assertEquals(UsbPreferences.PreferredMode.LOCAL, loaded2.preferredMode);
        assertFalse(loaded2.autoShareWhenOnline);
        assertEquals(2, reloaded.allReaderPrefs().size());
    }

    @Test
    public void autoModeResolvesLocalWhenLoggedOutAndRespectsAutoShareWhenOnline() {
        UsbPreferences prefs = UsbPreferences.inMemory();
        String key = "0bda:0165:READER1";

        // Default AUTO with autoShareWhenOnline == false -> LOCAL_OWNED even when logged in
        assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED, prefs.resolveTargetMode(key, false));
        assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED, prefs.resolveTargetMode(key, true));

        // AUTO with autoShareWhenOnline == true -> REMOTE_SHARED when online, LOCAL_OWNED when logged out
        prefs.saveReaderPref(new UsbPreferences.ReaderPref(
            key, "Reader 1", true, UsbPreferences.PreferredMode.AUTO, true));
        assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED, prefs.resolveTargetMode(key, false));
        assertEquals(UsbPreferences.TargetMode.REMOTE_SHARED, prefs.resolveTargetMode(key, true));

        // Explicit LOCAL stays LOCAL_OWNED even when online
        prefs.saveReaderPref(prefs.getReaderPref(key, key).withPreferredMode(UsbPreferences.PreferredMode.LOCAL));
        assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED, prefs.resolveTargetMode(key, true));

        // Explicit REMOTE uses REMOTE_SHARED when online, falls back to LOCAL_OWNED when logged out
        prefs.saveReaderPref(prefs.getReaderPref(key, key).withPreferredMode(UsbPreferences.PreferredMode.REMOTE));
        assertEquals(UsbPreferences.TargetMode.REMOTE_SHARED, prefs.resolveTargetMode(key, true));
        assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED, prefs.resolveTargetMode(key, false));
    }

    @Test
    public void attachWithoutPermissionDoesNotOpenTransportAndPermissionGrantAutoConnectsOnce() {
        AtomicInteger opens = new AtomicInteger();
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (readerKey, reset) -> {
                opens.incrementAndGet();
                return new UsbReaderArbiter.CardTransport() {
                    @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
                    @Override public void select(String application) {}
                    @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
                    @Override public long getInsertionGeneration() { return 1L; }
                    @Override public boolean isClosed() { return false; }
                    @Override public void status() {}
                    @Override public void close() {}
                };
            },
            null,
            null
        );

        String key = "072f:90cc:AUTO1";
        // Pre-permission attach stays in ACQUIRING_USB without opening hardware
        UsbReaderArbiter.ReaderSnapshot waiting = arbiter.onAttached(key, "CCID", false, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        assertEquals(UsbReaderArbiter.ReaderState.ACQUIRING_USB, waiting.state);
        assertFalse(waiting.hasPermission);
        assertEquals(0, opens.get());

        // Once Android permission is granted ("Always open MDD Agent" or first grant), immediate auto-connect opens once
        UsbReaderArbiter.ReaderSnapshot connected = arbiter.onPermissionGranted(key, "CCID", UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, connected.state);
        assertTrue(connected.hasPermission);
        assertEquals(1, opens.get());

        // Subsequent attach sync while already owned does not reopen or re-prompt
        UsbReaderArbiter.ReaderSnapshot idempotent = arbiter.onAttached(key, "CCID", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        assertEquals(UsbReaderArbiter.ReaderState.LOCAL_OWNED, idempotent.state);
        assertEquals(1, opens.get());
    }
}
