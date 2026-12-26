package com.lovitus.mddagent.local;

import java.util.ArrayDeque;

/**
 * Exact Java port of {@code go-runtime/telephony/audio.go:Resampler16k8k}.
 *
 * <p>Stateful, anti-aliased, bidirectional 16 kHz (640 B / 20 ms) &lt;-&gt; 8 kHz (320 B / 20 ms)
 * mono S16LE polyphase FIR converter:
 * <ul>
 *   <li>Even-length symmetric Type-II linear-phase FIR: {@code N = 64} taps ({@code L = 32} taps
 *       per polyphase branch) for zero DC ripple during 1:2 interpolation.</li>
 *   <li>Cutoff frequency {@code fc = 3500 Hz} at {@code fs = 16000 Hz}, Kaiser window
 *       {@code beta = 6.0} (~63 dB stopband attenuation).</li>
 *   <li>Total round-trip group delay: exactly 62 samples @ 16 kHz (31 samples @ 8 kHz).</li>
 *   <li>Independent decimation and interpolation filter histories for full-duplex continuity,
 *       with {@link #reset()} called on every call-epoch change.</li>
 * </ul>
 */
public final class PolyphaseResampler16k8k {
    public static final int TOTAL_TAPS = 64;
    public static final int PHASE_TAPS = TOTAL_TAPS / 2;
    public static final double CUTOFF_HZ = 3500.0;
    public static final double HIGH_RATE_HZ = 16000.0;
    public static final double KAISER_BETA = 6.0;
    public static final int FRAME_BYTES_8K = 320;
    public static final int FRAME_BYTES_16K = 640;

    private static final double[] DECIM_PHASE_EVEN = new double[PHASE_TAPS];
    private static final double[] DECIM_PHASE_ODD = new double[PHASE_TAPS];
    private static final double[] INTERP_PHASE_0 = new double[PHASE_TAPS];
    private static final double[] INTERP_PHASE_1 = new double[PHASE_TAPS];

    static {
        double[] coeffs = new double[TOTAL_TAPS];
        double fcNorm = CUTOFF_HZ / HIGH_RATE_HZ;
        double center = (TOTAL_TAPS - 1) / 2.0;
        double denomI0 = besselI0(KAISER_BETA);

        double sum = 0.0;
        for (int n = 0; n < TOTAL_TAPS; n++) {
            double x = n - center;
            double sinc = (x == 0.0)
                ? (2.0 * fcNorm)
                : (Math.sin(2.0 * Math.PI * fcNorm * x) / (Math.PI * x));
            double normPos = (2.0 * n) / (double) (TOTAL_TAPS - 1) - 1.0;
            double arg = 1.0 - normPos * normPos;
            if (arg < 0.0) arg = 0.0;
            double window = besselI0(KAISER_BETA * Math.sqrt(arg)) / denomI0;
            coeffs[n] = sinc * window;
            sum += coeffs[n];
        }
        for (int n = 0; n < TOTAL_TAPS; n++) {
            coeffs[n] /= sum;
        }
        for (int j = 0; j < PHASE_TAPS; j++) {
            DECIM_PHASE_EVEN[j] = coeffs[2 * j];
            DECIM_PHASE_ODD[j] = coeffs[2 * j + 1];
            INTERP_PHASE_0[j] = 2.0 * coeffs[2 * j];
            INTERP_PHASE_1[j] = 2.0 * coeffs[2 * j + 1];
        }
    }

    private static double besselI0(double x) {
        double halfX = x / 2.0;
        double sum = 1.0;
        double term = 1.0;
        for (int k = 1; k <= 32; k++) {
            double ratio = halfX / k;
            term *= ratio * ratio;
            sum += term;
            if (term <= 1e-16 * sum) break;
        }
        return sum;
    }

    /** Matches Go {@code math.Round} (round half away from zero) clamped to int16. */
    public static short clampS16(double v) {
        double rounded = v >= 0.0 ? Math.floor(v + 0.5) : Math.ceil(v - 0.5);
        if (rounded > Short.MAX_VALUE) return Short.MAX_VALUE;
        if (rounded < Short.MIN_VALUE) return Short.MIN_VALUE;
        return (short) rounded;
    }

    private final Object downLock = new Object();
    private final double[] downEvenHist = new double[PHASE_TAPS];
    private final double[] downOddHist = new double[PHASE_TAPS];
    private int downPos;

    private final Object upLock = new Object();
    private final double[] upHist = new double[PHASE_TAPS];
    private int upPos;

    public void reset() {
        synchronized (downLock) {
            java.util.Arrays.fill(downEvenHist, 0.0);
            java.util.Arrays.fill(downOddHist, 0.0);
            downPos = 0;
        }
        synchronized (upLock) {
            java.util.Arrays.fill(upHist, 0.0);
            upPos = 0;
        }
    }

    /** Converts mono S16LE PCM from 16 kHz to 8 kHz (input length must be a multiple of 4 bytes). */
    public byte[] downsample16kTo8k(byte[] pcm16k) {
        if (pcm16k == null || pcm16k.length == 0) return new byte[0];
        if ((pcm16k.length & 3) != 0) {
            throw new IllegalArgumentException("16k->8k input length must be multiple of 4 bytes, got " + pcm16k.length);
        }
        int outSamples = pcm16k.length / 4;
        byte[] out = new byte[outSamples * 2];
        synchronized (downLock) {
            for (int m = 0; m < outSamples; m++) {
                int off = m * 4;
                short sEven = (short) ((pcm16k[off] & 0xff) | (pcm16k[off + 1] << 8));
                short sOdd = (short) ((pcm16k[off + 2] & 0xff) | (pcm16k[off + 3] << 8));
                downEvenHist[downPos] = sEven;
                downOddHist[downPos] = sOdd;

                double acc = 0.0;
                int idx = downPos;
                for (int j = 0; j < PHASE_TAPS; j++) {
                    acc += DECIM_PHASE_EVEN[j] * downOddHist[idx] + DECIM_PHASE_ODD[j] * downEvenHist[idx];
                    idx--;
                    if (idx < 0) idx = PHASE_TAPS - 1;
                }
                downPos++;
                if (downPos == PHASE_TAPS) downPos = 0;

                short q = clampS16(acc);
                out[m * 2] = (byte) (q & 0xff);
                out[m * 2 + 1] = (byte) ((q >>> 8) & 0xff);
            }
        }
        return out;
    }

    /** Converts mono S16LE PCM from 8 kHz to 16 kHz (input length must be a multiple of 2 bytes). */
    public byte[] upsample8kTo16k(byte[] pcm8k) {
        if (pcm8k == null || pcm8k.length == 0) return new byte[0];
        if ((pcm8k.length & 1) != 0) {
            throw new IllegalArgumentException("8k->16k input length must be multiple of 2 bytes, got " + pcm8k.length);
        }
        int inSamples = pcm8k.length / 2;
        byte[] out = new byte[inSamples * 4];
        synchronized (upLock) {
            for (int m = 0; m < inSamples; m++) {
                short x = (short) ((pcm8k[m * 2] & 0xff) | (pcm8k[m * 2 + 1] << 8));
                upHist[upPos] = x;

                double acc0 = 0.0;
                double acc1 = 0.0;
                int idx = upPos;
                for (int j = 0; j < PHASE_TAPS; j++) {
                    double s = upHist[idx];
                    acc0 += INTERP_PHASE_0[j] * s;
                    acc1 += INTERP_PHASE_1[j] * s;
                    idx--;
                    if (idx < 0) idx = PHASE_TAPS - 1;
                }
                upPos++;
                if (upPos == PHASE_TAPS) upPos = 0;

                short q0 = clampS16(acc0);
                short q1 = clampS16(acc1);
                int outOff = m * 4;
                out[outOff] = (byte) (q0 & 0xff);
                out[outOff + 1] = (byte) ((q0 >>> 8) & 0xff);
                out[outOff + 2] = (byte) (q1 & 0xff);
                out[outOff + 3] = (byte) ((q1 >>> 8) & 0xff);
            }
        }
        return out;
    }

    /**
     * Bounded 5-frame (100 ms) drop-oldest PCM queue for non-blocking Companion Binder IPC.
     */
    public static final class BoundedPcmQueue {
        public static final int DEFAULT_CAPACITY = 5;

        private final int capacity;
        private final ArrayDeque<byte[]> queue = new ArrayDeque<>();
        private long droppedCount;

        public BoundedPcmQueue() {
            this(DEFAULT_CAPACITY);
        }

        public BoundedPcmQueue(int capacity) {
            this.capacity = Math.max(1, capacity);
        }

        public synchronized void offerDropOldest(byte[] frame) {
            if (frame == null || frame.length == 0) return;
            while (queue.size() >= capacity) {
                queue.pollFirst();
                droppedCount++;
            }
            queue.offerLast(frame.clone());
        }

        public synchronized byte[] poll() {
            return queue.pollFirst();
        }

        public synchronized void clear() {
            queue.clear();
        }

        public synchronized int size() {
            return queue.size();
        }

        public synchronized long droppedCount() {
            return droppedCount;
        }
    }
}
