package com.lovitus.mddagent.local;

import java.util.concurrent.atomic.AtomicReference;

/**
 * Device-wide Android Audio HAL ownership arbiter (Phase 5B).
 *
 * <p>Coordinates mutually exclusive Android {@code AudioManager} hardware ownership tokens:
 * <ul>
 *   <li>{@link AudioHalOwner#LOCAL_VOWIFI_AUDIO} ({@code VoiceAudioEngine} {@code MODE_IN_COMMUNICATION})</li>
 *   <li>{@link AudioHalOwner#REMOTE_CALL_AUDIO} ({@code NativeAudio} / {@code WebRtcCallerAudio} {@code MODE_IN_COMMUNICATION})</li>
 *   <li>{@link AudioHalOwner#PHONELINK_CELLULAR_AUDIO} ({@code :phonelink-companion} {@code MODE_IN_CALL} / {@code VOICE_DOWNLINK} / {@code TYPE_TELEPHONY})</li>
 * </ul>
 *
 * <p><b>Explicit Concurrency Guarantee:</b> Headless {@code android_local_vowifi} hosted calls
 * ({@code CallAudioOwner.REMOTE_CORE}) and {@code REMOTE_SHARED} USB CCID readers touch ZERO
 * Android Audio HAL and NEVER acquire this arbiter — they run 100% concurrently with PhoneLink.
 */
public final class DeviceVoiceCallArbiter {
    public enum AudioHalOwner {
        LOCAL_VOWIFI_AUDIO,
        REMOTE_CALL_AUDIO,
        PHONELINK_CELLULAR_AUDIO
    }

    public static final class Lease {
        public final String token;
        public final AudioHalOwner owner;

        public Lease(String token, AudioHalOwner owner) {
            this.token = token == null ? "" : token;
            this.owner = owner;
        }
    }

    private final AtomicReference<Lease> active = new AtomicReference<>(null);

    /**
     * Returns false for headless {@code android_local_vowifi} hosted calls and {@code REMOTE_SHARED}
     * USB CCID readers (which touch zero Android audio HAL and run concurrently with PhoneLink).
     */
    public static boolean requiresAndroidAudioHal(String workloadKind) {
        if (workloadKind == null) return false;
        switch (workloadKind) {
            case "local_vowifi_user":
            case "remote_call_caller":
            case "phonelink_cellular_voice":
                return true;
            case "hosted_vowifi_headless":
            case "remote_shared_usb_reader":
            default:
                return false;
        }
    }

    public boolean tryAcquire(String token, AudioHalOwner owner) {
        String clean = token == null ? "" : token.trim();
        if (clean.isEmpty() || owner == null) return false;
        Lease next = new Lease(clean, owner);
        while (true) {
            Lease cur = active.get();
            if (cur == null) {
                if (active.compareAndSet(null, next)) return true;
                continue;
            }
            return cur.token.equals(clean) && cur.owner == owner;
        }
    }

    public boolean release(String token) {
        String clean = token == null ? "" : token.trim();
        if (clean.isEmpty()) return false;
        while (true) {
            Lease cur = active.get();
            if (cur == null || !cur.token.equals(clean)) return false;
            if (active.compareAndSet(cur, null)) return true;
        }
    }

    public Lease current() {
        return active.get();
    }

    public boolean isBusy() {
        return active.get() != null;
    }

    public boolean isBusyByOther(String token) {
        Lease cur = active.get();
        if (cur == null) return false;
        String clean = token == null ? "" : token.trim();
        return clean.isEmpty() || !cur.token.equals(clean);
    }
}
