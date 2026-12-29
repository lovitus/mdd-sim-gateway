package com.lovitus.mddagent.phonelink;

import org.junit.Test;

import java.util.ArrayList;
import java.util.List;

import static org.junit.Assert.*;

public class CompanionReviveWatchdogTest {

    @Test
    public void callerVerifierResolvesVerifiedMddPackageName() {
        CallerVerifier verifier = new CallerVerifier(new CallerVerifier.Backend() {
            @Override public String[] getPackagesForUid(int uid) {
                if (uid == 10674) return new String[]{CallerVerifier.ALLOWED_APP_RELEASE};
                if (uid == 10999) return new String[]{"com.evil.spoof"};
                return new String[0];
            }
            @Override public boolean signaturesMatch(String selfPackage, String callerPackage) {
                return CallerVerifier.ALLOWED_APP_RELEASE.equals(callerPackage);
            }
            @Override public int myUid() { return 10392; }
            @Override public String myPackageName() { return "com.lovitus.mddagent.phonelink"; }
        }, false);

        assertEquals(CallerVerifier.ALLOWED_APP_RELEASE, verifier.resolveAllowedMddPackage(10674));
        assertTrue(verifier.isAllowedMddCaller(10674));
        assertEquals("", verifier.resolveAllowedMddPackage(10999));
        assertFalse(verifier.isAllowedMddCaller(10999));
    }

    @Test
    public void companionReviveEnforcesGracefulUnregisterAndCooldown() {
        CompanionService svc = new CompanionService();
        List<String> sent = new ArrayList<>();

        // 1. Unexpected client death (clientExplicitlyUnregistered=false) triggers revive once.
        svc.configureReviveForTest(
            CallerVerifier.ALLOWED_APP_RELEASE,
            false,
            -CompanionService.REVIVE_COOLDOWN_MS,
            (pkg, reason) -> sent.add(pkg + ":" + reason)
        );
        assertTrue(svc.executeHostReviveIfNeeded(CallerVerifier.ALLOWED_APP_RELEASE, "app_binder_died", 10_000L));
        assertEquals(1, sent.size());
        assertEquals(CallerVerifier.ALLOWED_APP_RELEASE + ":app_binder_died", sent.get(0));

        // 2. Within 30s cooldown -> suppressed (prevents restart storm).
        assertFalse(svc.executeHostReviveIfNeeded(CallerVerifier.ALLOWED_APP_RELEASE, "app_binder_died", 25_000L));
        assertEquals(1, sent.size());

        // 3. After cooldown elapses -> allowed again.
        assertTrue(svc.executeHostReviveIfNeeded(CallerVerifier.ALLOWED_APP_RELEASE, "app_binder_died", 41_000L));
        assertEquals(2, sent.size());

        // 4. Explicit graceful unregisterCallback -> MUST NOT revive.
        svc.configureReviveForTest(
            CallerVerifier.ALLOWED_APP_RELEASE,
            true,
            0L,
            (pkg, reason) -> sent.add(pkg + ":" + reason)
        );
        assertFalse(svc.executeHostReviveIfNeeded(CallerVerifier.ALLOWED_APP_RELEASE, "app_unexpected_unbind", 90_000L));
        assertEquals(2, sent.size());
    }
}
