package com.lovitus.mddagent;

import com.lovitus.mddagent.usb.UsbReaderArbiter;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Deterministic mock CCID CardTransport for Android instrumentation tests.
 * Simulates APDU exchanges, ATR, insertion generation, and hot-detach.
 */
public final class MockUsbCardTransport implements UsbReaderArbiter.CardTransport {
    private final String readerKey;
    private final byte[] atr;
    private final AtomicLong insertionGeneration = new AtomicLong(1L);
    private final AtomicBoolean closed = new AtomicBoolean(false);
    private final List<byte[]> transmittedCommands = Collections.synchronizedList(new ArrayList<>());
    private volatile IOException injectedFailure;

    public MockUsbCardTransport(String readerKey) {
        this(readerKey, new byte[]{0x3B, (byte) 0x9F, (byte) 0x96, (byte) 0x80, 0x1F, (byte) 0xC7, 0x00});
    }

    public MockUsbCardTransport(String readerKey, byte[] atr) {
        this.readerKey = readerKey;
        this.atr = atr == null ? new byte[0] : atr.clone();
    }

    public String readerKey() {
        return readerKey;
    }

    public void setInjectedFailure(IOException failure) {
        this.injectedFailure = failure;
    }

    public List<byte[]> transmittedCommands() {
        return Collections.unmodifiableList(new ArrayList<>(transmittedCommands));
    }

    public void bumpInsertionGeneration() {
        insertionGeneration.incrementAndGet();
    }

    @Override
    public byte[] transmit(byte[] command) throws Exception {
        if (closed.get()) throw new IOException("Mock USB CCID transport closed");
        if (injectedFailure != null) throw injectedFailure;
        transmittedCommands.add(command == null ? new byte[0] : command.clone());
        return new byte[]{(byte) 0x90, 0x00};
    }

    @Override
    public void select(String application) throws Exception {
        if (closed.get()) throw new IOException("Mock USB CCID transport closed");
        if (injectedFailure != null) throw injectedFailure;
    }

    @Override
    public byte[] getAtr() {
        return atr.clone();
    }

    @Override
    public long getInsertionGeneration() {
        return insertionGeneration.get();
    }

    @Override
    public boolean isClosed() {
        return closed.get();
    }

    @Override
    public void status() throws Exception {
        if (closed.get()) throw new IOException("Mock USB CCID transport closed");
        if (injectedFailure != null) throw injectedFailure;
    }

    @Override
    public void close() {
        closed.set(true);
    }
}
