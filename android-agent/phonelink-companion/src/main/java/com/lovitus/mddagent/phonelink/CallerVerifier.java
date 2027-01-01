package com.lovitus.mddagent.phonelink;

import android.content.Context;
import android.content.pm.PackageManager;

import java.util.Arrays;
import java.util.Collections;
import java.util.HashSet;
import java.util.Set;

/**
 * Runtime double-gate caller identity verifier enforced in BOTH {@code Service.onBind} AND
 * {@code Binder.onTransact}.
 *
 * <p>Verifies that {@code callingUid} resolves to an explicitly allowed MDD {@code :app}
 * package ({@code com.lovitus.mddagent.preview} for release builds, or
 * {@code com.lovitus.mddagent.preview.qa} for debug builds) AND shares our exact APK signing
 * certificate ({@link PackageManager#SIGNATURE_MATCH}).
 */
public final class CallerVerifier {
    public static final String ALLOWED_APP_RELEASE = "com.lovitus.mddagent.preview";
    public static final String ALLOWED_APP_DEBUG = "com.lovitus.mddagent.preview.qa";
    public static final int SHELL_UID = 2000;

    public interface Backend {
        String[] getPackagesForUid(int uid);
        boolean signaturesMatch(String selfPackage, String callerPackage);
        int myUid();
        String myPackageName();
    }

    private final Backend backend;
    private final Set<String> allowedPackages;

    public CallerVerifier(Backend backend, boolean debugBuild) {
        this.backend = backend;
        if (debugBuild) {
            this.allowedPackages = Collections.unmodifiableSet(
                new HashSet<>(Arrays.asList(ALLOWED_APP_RELEASE, ALLOWED_APP_DEBUG)));
        } else {
            this.allowedPackages = Collections.unmodifiableSet(
                Collections.singleton(ALLOWED_APP_RELEASE));
        }
    }

    public static CallerVerifier forContext(Context context, boolean debugBuild) {
        final PackageManager pm = context.getPackageManager();
        final String selfPkg = context.getPackageName();
        final int selfUid = android.os.Process.myUid();
        return new CallerVerifier(new Backend() {
            @Override public String[] getPackagesForUid(int uid) {
                return pm.getPackagesForUid(uid);
            }
            @Override public boolean signaturesMatch(String selfPackage, String callerPackage) {
                return pm.checkSignatures(selfPackage, callerPackage) == PackageManager.SIGNATURE_MATCH;
            }
            @Override public int myUid() { return selfUid; }
            @Override public String myPackageName() { return selfPkg; }
        }, debugBuild);
    }

    /**
     * Returns the verified MDD {@code :app} package name for {@code callingUid}, or empty string
     * if unauthorized.
     */
    public String resolveAllowedMddPackage(int callingUid) {
        if (callingUid <= 0) return "";
        String[] pkgs = backend.getPackagesForUid(callingUid);
        if (pkgs == null || pkgs.length == 0) return "";
        String selfPkg = backend.myPackageName();
        for (String pkg : pkgs) {
            if (pkg != null && allowedPackages.contains(pkg)
                    && backend.signaturesMatch(selfPkg, pkg)) {
                return pkg;
            }
        }
        return "";
    }

    /**
     * Returns true iff {@code callingUid} belongs to an allowed MDD {@code :app} package
     * signed with our exact release/preview certificate.
     */
    public boolean isAllowedMddCaller(int callingUid) {
        return !resolveAllowedMddPackage(callingUid).isEmpty();
    }

    /** Throws {@link SecurityException} fail-closed if caller UID is unauthorized. */
    public void enforceAllowedMddCaller(int callingUid) {
        if (!isAllowedMddCaller(callingUid)) {
            throw new SecurityException("Unauthorized PhoneLink Companion caller uid=" + callingUid);
        }
    }

    public boolean isSameUid(int callingUid) {
        return callingUid == backend.myUid();
    }

    public boolean isShellUid(int callingUid) {
        return callingUid == SHELL_UID;
    }
}
