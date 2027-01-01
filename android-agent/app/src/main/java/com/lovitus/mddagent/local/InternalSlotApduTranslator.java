package com.lovitus.mddagent.local;

import java.io.IOException;
import java.util.Arrays;
import java.util.Locale;
import java.util.NoSuchElementException;

/**
 * Translates raw ISO 7816-4 C-APDUs emitted by {@code android-agent/native-core/apdu_channel.go}
 * ({@code euiccCardChannel}) onto an Android physical SIM-slot logical channel backend (standard
 * OMAPI {@code Channel} or privileged {@code PhoneLinkCompanion} {@code executeEsimJson}).
 *
 * <p>Virtual channel protocol handled:
 * <ul>
 *   <li>{@code 80 AA 00 00 ...} ({@code euiccInitAPDU}) -> {@code 90 00} immediately.</li>
 *   <li>{@code 00 70 00 00 01} ({@code MANAGE CHANNEL OPEN}) -> closes prior handle, allocates
 *       virtual channel {@code 1}, returns {@code 01 90 00}.</li>
 *   <li>{@code <ch> A4 04 <p2> <Lc> <AID>} ({@code SELECT BY DF NAME} when {@code len >= 5 + Lc}
 *       and {@code (cmd[0] & 0x03) == 1}) -> opens real logical channel via backend; maps
 *       {@code aidNotFound} / {@link NoSuchElementException} / {@code 6A82} to {@code 6A 82} so
 *       {@code esim.go} cleanly probes all 10 vendor ISD-R AIDs.</li>
 *   <li>{@code 00 70 80 <ch> 00} ({@code MANAGE CHANNEL CLOSE}) -> closes active handle, clears
 *       state, returns {@code 90 00}.</li>
 *   <li>All other C-APDUs on active virtual channel {@code 1}: strips virtual channel bits via
 *       {@code baseCla = (cmd[0] & 0x40) != 0 ? (cmd[0] & 0xF0) : (cmd[0] & 0xFC)} and retries
 *       {@code INS == 0xC0} ({@code GET RESPONSE}) once with {@code baseCla = 0x00} if
 *       {@code baseCla == 0x80} returns {@code 6E 00}.</li>
 * </ul>
 */
public final class InternalSlotApduTranslator implements AutoCloseable {
    private static final byte[] SW_OK = new byte[]{(byte) 0x90, 0x00};
    private static final byte[] SW_AID_NOT_FOUND = new byte[]{(byte) 0x6A, (byte) 0x82};
    private static final byte[] MANAGE_CHANNEL_OPEN_OK = new byte[]{0x01, (byte) 0x90, 0x00};

    /** Active real logical channel handle opened on OMAPI or Companion. */
    public interface ChannelHandle extends AutoCloseable {
        /**
         * Transmits {@code rawCmd} using channel-stripped {@code baseCla}.
         *
         * @param baseCla CLA byte with virtual logical channel bits stripped.
         * @param rawCmd  Original C-APDU bytes from {@code euiccCardChannel}.
         */
        byte[] transmit(int baseCla, byte[] rawCmd) throws IOException;

        @Override
        void close();
    }

    /** Result of attempting to open a real logical channel for an ISD-R AID. */
    public static final class OpenResult {
        public final boolean aidNotFound;
        public final ChannelHandle handle;
        public final byte[] selectResponse;

        private OpenResult(boolean aidNotFound, ChannelHandle handle, byte[] selectResponse) {
            this.aidNotFound = aidNotFound;
            this.handle = handle;
            this.selectResponse = selectResponse == null ? new byte[0] : selectResponse.clone();
        }

        public static OpenResult aidNotFound() {
            return new OpenResult(true, null, SW_AID_NOT_FOUND);
        }

        public static OpenResult opened(ChannelHandle handle, byte[] selectResponse) {
            if (handle == null) {
                throw new IllegalArgumentException("ChannelHandle must not be null");
            }
            return new OpenResult(false, handle, selectResponse);
        }
    }

    /** Backend responsible for opening a real logical channel on a specific physical SIM slot. */
    public interface ChannelBackend {
        OpenResult openChannel(byte[] aid, int p2) throws IOException;
    }

    /** ISO 7816-4 Case 1/2/3/4 parsed fields for Companion {@code transmit_apdu}. */
    public static final class ParsedApdu {
        public final int cla;
        public final int ins;
        public final int p1;
        public final int p2;
        public final int p3;
        public final String dataHex;

        public ParsedApdu(int cla, int ins, int p1, int p2, int p3, String dataHex) {
            this.cla = cla & 0xFF;
            this.ins = ins & 0xFF;
            this.p1 = p1 & 0xFF;
            this.p2 = p2 & 0xFF;
            this.p3 = p3;
            this.dataHex = dataHex == null ? "" : dataHex;
        }
    }

    private final ChannelBackend backend;
    private ChannelHandle activeHandle;
    private boolean virtualChannelOpen;

    public InternalSlotApduTranslator(ChannelBackend backend) {
        if (backend == null) {
            throw new IllegalArgumentException("ChannelBackend is required");
        }
        this.backend = backend;
    }

    /** Strips virtual logical channel bits from CLA while preserving interindustry/proprietary bits. */
    public static int stripChannelBits(byte claByte) {
        return ((claByte & 0x40) != 0 ? (claByte & 0xF0) : (claByte & 0xFC)) & 0xFF;
    }

    /** Returns a defensive copy of {@code cmd} with {@code copy[0]} replaced by {@code baseCla}. */
    public static byte[] copyWithBaseCla(byte[] cmd, int baseCla) throws IOException {
        if (cmd == null || cmd.length < 4) {
            throw new IOException("Short C-APDU: " + (cmd == null ? 0 : cmd.length));
        }
        byte[] copy = cmd.clone();
        copy[0] = (byte) (baseCla & 0xFF);
        return copy;
    }

    /**
     * Encodes an ISO 7816-4 C-APDU for TelephonyManager / Companion {@code transmit_apdu}:
     * <ul>
     *   <li>Case 1 ({@code len == 4}): {@code p3 = -1, dataHex = ""}</li>
     *   <li>Case 2 ({@code len == 5}): {@code p3 = cmd[4] & 0xFF, dataHex = ""}</li>
     *   <li>Case 3/4 ({@code len >= 5 + Lc}): {@code p3 = Lc, dataHex = hex(cmd, 5, Lc)}</li>
     * </ul>
     */
    public static ParsedApdu parseIso7816Apdu(byte[] cmd, int baseCla) throws IOException {
        if (cmd == null || cmd.length < 4) {
            throw new IOException("Short C-APDU: " + (cmd == null ? 0 : cmd.length));
        }
        int ins = cmd[1] & 0xFF;
        int p1 = cmd[2] & 0xFF;
        int p2 = cmd[3] & 0xFF;
        if (cmd.length == 4) {
            return new ParsedApdu(baseCla, ins, p1, p2, -1, "");
        }
        if (cmd.length == 5) {
            return new ParsedApdu(baseCla, ins, p1, p2, cmd[4] & 0xFF, "");
        }
        int lc = cmd[4] & 0xFF;
        if (cmd.length < 5 + lc) {
            throw new IOException("Truncated C-APDU payload: expected at least " + (5 + lc) + " bytes, got " + cmd.length);
        }
        return new ParsedApdu(baseCla, ins, p1, p2, lc, toHexUpper(cmd, 5, lc));
    }

    public static String toHexUpper(byte[] data, int offset, int length) {
        if (data == null || length <= 0) return "";
        char[] hexChars = "0123456789ABCDEF".toCharArray();
        char[] out = new char[length * 2];
        for (int i = 0; i < length; i++) {
            int v = data[offset + i] & 0xFF;
            out[i * 2] = hexChars[v >>> 4];
            out[i * 2 + 1] = hexChars[v & 0x0F];
        }
        return new String(out);
    }

    public static String toHexUpper(byte[] data) {
        return data == null ? "" : toHexUpper(data, 0, data.length);
    }

    public static byte[] fromHex(String hex) throws IOException {
        if (hex == null) return new byte[0];
        String clean = hex.trim().replaceAll("\\s+", "");
        if (clean.isEmpty()) return new byte[0];
        if ((clean.length() & 1) != 0) {
            throw new IOException("Odd-length hex string");
        }
        byte[] out = new byte[clean.length() / 2];
        for (int i = 0; i < out.length; i++) {
            int hi = Character.digit(clean.charAt(i * 2), 16);
            int lo = Character.digit(clean.charAt(i * 2 + 1), 16);
            if (hi < 0 || lo < 0) {
                throw new IOException("Invalid hex character in APDU payload");
            }
            out[i] = (byte) ((hi << 4) | lo);
        }
        return out;
    }

    public synchronized byte[] transmit(byte[] cmd) throws IOException {
        if (cmd == null || cmd.length < 4) {
            throw new IOException("Short C-APDU: " + (cmd == null ? 0 : cmd.length));
        }
        int cla = cmd[0] & 0xFF;
        int ins = cmd[1] & 0xFF;
        int p1 = cmd[2] & 0xFF;
        int p2 = cmd[3] & 0xFF;

        // 1. euiccInitAPDU (80 AA 00 00 ...) -> 90 00 immediately
        if (cla == 0x80 && ins == 0xAA && p1 == 0x00 && p2 == 0x00) {
            return SW_OK.clone();
        }

        // 2. MANAGE CHANNEL OPEN (00 70 00 00 01) -> close prior handle, allocate virtual channel 1
        if (cla == 0x00 && ins == 0x70 && p1 == 0x00 && p2 == 0x00) {
            closeActiveHandleQuietly();
            virtualChannelOpen = true;
            return MANAGE_CHANNEL_OPEN_OK.clone();
        }

        // 3. MANAGE CHANNEL CLOSE (00 70 80 <ch> 00) -> close active handle, clear state, return 90 00
        if (cla == 0x00 && ins == 0x70 && p1 == 0x80) {
            closeActiveHandleQuietly();
            virtualChannelOpen = false;
            return SW_OK.clone();
        }

        // 4. SELECT BY DF NAME (<ch> A4 04 <p2> <Lc> <AID>) on virtual channel 1
        if (ins == 0xA4 && p1 == 0x04 && (cmd[0] & 0x03) == 1 && cmd.length >= 5) {
            int lc = cmd[4] & 0xFF;
            if (lc > 0 && cmd.length >= 5 + lc) {
                closeActiveHandleQuietly();
                byte[] aid = Arrays.copyOfRange(cmd, 5, 5 + lc);
                OpenResult res;
                try {
                    res = backend.openChannel(aid, p2);
                } catch (NoSuchElementException missing) {
                    return SW_AID_NOT_FOUND.clone();
                }
                if (res == null || res.aidNotFound) {
                    return SW_AID_NOT_FOUND.clone();
                }
                if (isStatusWord(res.selectResponse, 0x6A, 0x82)) {
                    closeHandleQuietly(res.handle);
                    return SW_AID_NOT_FOUND.clone();
                }
                if (res.handle == null) {
                    throw new IOException("eUICC logical channel open returned null handle");
                }
                activeHandle = res.handle;
                virtualChannelOpen = true;
                return normalizeSelectResponse(res.selectResponse);
            }
        }

        // 5. All other C-APDUs on active virtual channel 1
        if (activeHandle == null) {
            throw new IOException(String.format(Locale.ROOT,
                "Internal SIM eUICC logical channel is not open (CLA=%02X INS=%02X)", cla, ins));
        }
        int baseCla = stripChannelBits(cmd[0]);
        byte[] resp = activeHandle.transmit(baseCla, cmd);
        if (ins == 0xC0 && baseCla == 0x80 && isStatusWord(resp, 0x6E, 0x00)) {
            resp = activeHandle.transmit(0x00, cmd);
        }
        if (resp == null || resp.length < 2) {
            throw new IOException("Short R-APDU from internal SIM eUICC logical channel");
        }
        return normalizeProactiveStatusWord(resp);
    }

    public synchronized boolean hasActiveChannel() {
        return activeHandle != null;
    }

    public synchronized boolean isVirtualChannelOpen() {
        return virtualChannelOpen;
    }

    @Override
    public synchronized void close() {
        closeActiveHandleQuietly();
        virtualChannelOpen = false;
    }

    private void closeActiveHandleQuietly() {
        ChannelHandle old = activeHandle;
        activeHandle = null;
        closeHandleQuietly(old);
    }

    private static void closeHandleQuietly(ChannelHandle handle) {
        if (handle != null) {
            try {
                handle.close();
            } catch (Exception ignored) {
            }
        }
    }

    static boolean isStatusWord(byte[] resp, int sw1, int sw2) {
        if (resp == null || resp.length < 2) return false;
        return (resp[resp.length - 2] & 0xFF) == (sw1 & 0xFF)
            && (resp[resp.length - 1] & 0xFF) == (sw2 & 0xFF);
    }

    private static byte[] normalizeProactiveStatusWord(byte[] resp) {
        if (resp != null && resp.length >= 2 && (resp[resp.length - 2] & 0xFF) == 0x91) {
            byte[] normalized = resp.clone();
            normalized[normalized.length - 2] = (byte) 0x90;
            normalized[normalized.length - 1] = 0x00;
            return normalized;
        }
        return resp;
    }

    private static byte[] normalizeSelectResponse(byte[] raw) {
        if (raw == null || raw.length == 0) {
            return SW_OK.clone();
        }
        if (raw.length >= 2) {
            int sw1 = raw[raw.length - 2] & 0xFF;
            int sw2 = raw[raw.length - 1] & 0xFF;
            if ((sw1 == 0x90 && sw2 == 0x00) || sw1 == 0x61) {
                return raw.clone();
            }
            if (sw1 == 0x91) {
                return normalizeProactiveStatusWord(raw);
            }
        }
        byte[] withSw = new byte[raw.length + 2];
        System.arraycopy(raw, 0, withSw, 0, raw.length);
        withSw[raw.length] = (byte) 0x90;
        withSw[raw.length + 1] = 0x00;
        return withSw;
    }
}
