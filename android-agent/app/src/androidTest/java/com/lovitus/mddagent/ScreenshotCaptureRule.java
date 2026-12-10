package com.lovitus.mddagent;

import android.app.UiAutomation;
import android.graphics.Bitmap;
import android.graphics.Rect;
import android.os.ParcelFileDescriptor;
import android.os.SystemClock;
import android.view.View;
import android.view.ViewGroup;
import android.widget.TextView;

import androidx.appcompat.app.AppCompatDelegate;
import androidx.test.core.app.ActivityScenario;
import androidx.test.platform.app.InstrumentationRegistry;

import com.lovitus.mddagent.ui.common.ThemeTokens;

import org.junit.rules.ExternalResource;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.function.Predicate;

import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

/**
 * Deterministic Light/Dark screenshot capture rule writing PNGs to /data/local/tmp/mdd-screens/
 * (pulled by .github/workflows/android-agent.yml into android-screens/).
 */
public final class ScreenshotCaptureRule extends ExternalResource {
    public static final String OUTPUT_DIR = "/data/local/tmp/mdd-screens";

    @Override
    protected void before() throws Throwable {
        shell("mkdir -p " + OUTPUT_DIR);
        InstrumentationRegistry.getInstrumentation().runOnMainSync(
            () -> AppCompatDelegate.setDefaultNightMode(AppCompatDelegate.MODE_NIGHT_NO));
    }

    @Override
    protected void after() {
        try {
            InstrumentationRegistry.getInstrumentation().runOnMainSync(
                () -> AppCompatDelegate.setDefaultNightMode(AppCompatDelegate.MODE_NIGHT_FOLLOW_SYSTEM));
        } catch (Throwable ignored) {
        }
    }

    public void captureBothThemes(ActivityScenario<MainActivity> scene,
                                  String baseName,
                                  String screenName,
                                  int requiredViewId) throws Exception {
        captureBothThemes(scene, baseName, screenName, requiredViewId, a -> true);
    }

    public void captureBothThemes(ActivityScenario<MainActivity> scene,
                                  String baseName,
                                  String screenName,
                                  int requiredViewId,
                                  Predicate<MainActivity> contentReady) throws Exception {
        applyThemeAndCapture(scene, AppCompatDelegate.MODE_NIGHT_NO, screenName, requiredViewId, contentReady, baseName + "_light.png");
        applyThemeAndCapture(scene, AppCompatDelegate.MODE_NIGHT_YES, screenName, requiredViewId, contentReady, baseName + "_dark.png");
        // Restore light theme and wait for populated content before continuing flow interactions
        setNightMode(scene, AppCompatDelegate.MODE_NIGHT_NO, screenName, requiredViewId, contentReady);
    }

    public void applyThemeAndCapture(ActivityScenario<MainActivity> scene,
                                     int nightMode,
                                     String screenName,
                                     int requiredViewId,
                                     Predicate<MainActivity> contentReady,
                                     String filename) throws Exception {
        setNightMode(scene, nightMode, screenName, requiredViewId, contentReady);
        capture(filename);
    }

    public void setNightMode(ActivityScenario<MainActivity> scene,
                             int nightMode,
                             String screenName,
                             int requiredViewId,
                             Predicate<MainActivity> contentReady) throws Exception {
        final boolean expectDark = (nightMode == AppCompatDelegate.MODE_NIGHT_YES);
        InstrumentationRegistry.getInstrumentation().runOnMainSync(
            () -> AppCompatDelegate.setDefaultNightMode(nightMode));
        InstrumentationRegistry.getInstrumentation().waitForIdleSync();
        awaitTheme(scene, expectDark);
        scene.onActivity(a -> a.openScreenForTest(screenName));
        InstrumentationRegistry.getInstrumentation().waitForIdleSync();
        awaitView(scene, requiredViewId);
        awaitContent(scene, screenName, expectDark, contentReady);
        InstrumentationRegistry.getInstrumentation().getUiAutomation().waitForIdle(200, 5000);
        SystemClock.sleep(200);
    }

    public void capture(String filename) throws Exception {
        UiAutomation ui = InstrumentationRegistry.getInstrumentation().getUiAutomation();
        InstrumentationRegistry.getInstrumentation().waitForIdleSync();
        ui.waitForIdle(200, 5000);
        Bitmap sanity = ui.takeScreenshot();
        assertNotNull("Screenshot bitmap must not be null for " + filename, sanity);
        try {
            shell("mkdir -p " + OUTPUT_DIR);
            String outPath = OUTPUT_DIR + "/" + filename;
            String screencapOut = shell("screencap -p " + outPath).trim();
            long size = fileSizeBytes(outPath);
            if (size <= 0) {
                File extCache = InstrumentationRegistry.getInstrumentation().getTargetContext().getExternalCacheDir();
                if (extCache != null) {
                    File tmp = File.createTempFile("mdd-cap-", ".png", extCache);
                    try {
                        try (FileOutputStream fos = new FileOutputStream(tmp)) {
                            sanity.compress(Bitmap.CompressFormat.PNG, 100, fos);
                        }
                        shell("cp " + tmp.getAbsolutePath() + " " + outPath);
                        size = fileSizeBytes(outPath);
                    } finally {
                        //noinspection ResultOfMethodCallIgnored
                        tmp.delete();
                    }
                }
            }
            assertTrue("Screenshot file missing or empty: " + outPath
                + " (bytes=" + size + ", screencap='" + screencapOut + "')", size > 0);
        } finally {
            sanity.recycle();
        }
    }

    private static long fileSizeBytes(String outPath) throws Exception {
        long bytes = parseLeadingLong(shell("wc -c " + outPath));
        if (bytes > 0) return bytes;
        return parseLeadingLong(shell("stat -c %s " + outPath));
    }

    private static long parseLeadingLong(String raw) {
        if (raw == null) return -1L;
        String trimmed = raw.trim();
        if (trimmed.isEmpty()) return -1L;
        String first = trimmed.split("\\s+")[0];
        try {
            return Long.parseLong(first);
        } catch (NumberFormatException ignored) {
            return -1L;
        }
    }

    private static void awaitTheme(ActivityScenario<MainActivity> scene, boolean expectDark) {
        long deadline = SystemClock.elapsedRealtime() + 10000L;
        AtomicBoolean matched = new AtomicBoolean();
        while (!matched.get() && SystemClock.elapsedRealtime() < deadline) {
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            scene.onActivity(a -> matched.set(ThemeTokens.isDark(a) == expectDark));
            if (!matched.get()) SystemClock.sleep(100);
        }
        assertTrue("Activity did not settle into expected theme (dark=" + expectDark + ")", matched.get());
    }

    public static void awaitView(ActivityScenario<MainActivity> scene, int viewId) {
        long deadline = SystemClock.elapsedRealtime() + 10000L;
        AtomicBoolean found = new AtomicBoolean();
        while (!found.get() && SystemClock.elapsedRealtime() < deadline) {
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            scene.onActivity(a -> {
                View v = a.findViewById(viewId);
                found.set(v != null && v.getGlobalVisibleRect(new Rect()));
            });
            if (!found.get()) SystemClock.sleep(100);
        }
        assertTrue("Expected view did not become visible: " + viewId, found.get());
    }

    public static void awaitContent(ActivityScenario<MainActivity> scene,
                                    String screenName,
                                    boolean expectDark,
                                    Predicate<MainActivity> contentReady) {
        if (contentReady == null) return;
        long deadline = SystemClock.elapsedRealtime() + 12000L;
        AtomicBoolean ready = new AtomicBoolean();
        while (!ready.get() && SystemClock.elapsedRealtime() < deadline) {
            InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            scene.onActivity(a -> ready.set(contentReady.test(a)));
            if (!ready.get()) SystemClock.sleep(100);
        }
        assertTrue("Screen '" + screenName + "' (dark=" + expectDark + ") did not render expected populated content before capture",
            ready.get());
    }

    public static boolean containsText(MainActivity a, String needle) {
        if (a == null || needle == null) return false;
        return containsTextInView(a.getWindow().getDecorView(), needle);
    }

    public static boolean containsTextInView(View view, String needle) {
        if (view instanceof TextView) {
            CharSequence text = ((TextView) view).getText();
            if (text != null && text.toString().contains(needle)) return true;
        }
        if (view instanceof ViewGroup) {
            ViewGroup vg = (ViewGroup) view;
            for (int i = 0; i < vg.getChildCount(); i++) {
                if (containsTextInView(vg.getChildAt(i), needle)) return true;
            }
        }
        return false;
    }

    public static boolean viewTextContains(MainActivity a, int viewId, String needle) {
        if (a == null || needle == null) return false;
        View v = a.findViewById(viewId);
        if (!(v instanceof TextView)) return false;
        CharSequence text = ((TextView) v).getText();
        return text != null && text.toString().contains(needle);
    }

    public static String shell(String command) throws Exception {
        ParcelFileDescriptor pfd = InstrumentationRegistry.getInstrumentation().getUiAutomation().executeShellCommand(command);
        try (InputStream in = new ParcelFileDescriptor.AutoCloseInputStream(pfd);
             ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[4096];
            int n;
            while ((n = in.read(buf)) != -1) {
                out.write(buf, 0, n);
            }
            return new String(out.toByteArray(), StandardCharsets.UTF_8);
        }
    }
}
