package com.lovitus.mddagent.local;

import java.util.concurrent.atomic.AtomicReference;

/**
 * Single atomic device-level call reservation shared across Android's {@code RemoteCall},
 * local-user {@code LocalVowifiController} calls, and headless {@code REMOTE_CORE} hosted calls.
 *
 * <p>Eliminates TOCTOU admission races between local UI actions and incoming Core hosted call
 * requests, and guarantees that a losing or cancelled claimant can never release a winning
 * call's reservation.
 */
public final class DeviceCallArbiter {
    public enum OwnerKind {
        REMOTE_CALL,
        LOCAL_VOWIFI_USER,
        HOSTED_VOWIFI_REMOTE
    }

    public static final class Reservation {
        public final String token;
        public final OwnerKind kind;

        public Reservation(String token, OwnerKind kind) {
            this.token = token == null ? "" : token;
            this.kind = kind;
        }
    }

    private final AtomicReference<Reservation> active = new AtomicReference<>(null);

    /**
     * Atomically reserves the device call slot for {@code (token, kind)}. Re-entering with the
     * exact same non-empty {@code token} and {@code kind} is idempotent so a prepared hosted
     * media session can upgrade cleanly into its committed call without releasing the slot.
     */
    public boolean tryAcquire(String token, OwnerKind kind) {
        String cleanToken = token == null ? "" : token.trim();
        if (cleanToken.isEmpty() || kind == null) return false;
        Reservation next = new Reservation(cleanToken, kind);
        while (true) {
            Reservation cur = active.get();
            if (cur == null) {
                if (active.compareAndSet(null, next)) return true;
                continue;
            }
            return cur.token.equals(cleanToken) && cur.kind == kind;
        }
    }

    /**
     * Atomically releases the reservation ONLY if it is still owned by {@code token}.
     */
    public boolean release(String token) {
        String cleanToken = token == null ? "" : token.trim();
        if (cleanToken.isEmpty()) return false;
        while (true) {
            Reservation cur = active.get();
            if (cur == null || !cur.token.equals(cleanToken)) return false;
            if (active.compareAndSet(cur, null)) return true;
        }
    }

    public Reservation current() {
        return active.get();
    }

    public boolean isBusy() {
        return active.get() != null;
    }

    public boolean isBusyByOther(String token) {
        Reservation cur = active.get();
        if (cur == null) return false;
        String cleanToken = token == null ? "" : token.trim();
        return cleanToken.isEmpty() || !cur.token.equals(cleanToken);
    }
}
