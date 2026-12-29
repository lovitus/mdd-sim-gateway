package com.lovitus.mddagent.local;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;
import org.xml.sax.InputSource;

import java.io.BufferedReader;
import java.io.BufferedWriter;
import java.io.InputStreamReader;
import java.io.OutputStreamWriter;
import java.io.StringReader;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.TimeUnit;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import javax.xml.parsers.DocumentBuilderFactory;

/**
 * Zero-bootloop runtime Root compatibility manager for {@code :app}.
 *
 * <p>Hard safety guarantees:
 * <ul>
 *   <li>NEVER installs or modifies Magisk/KernelSU modules, NEVER touches {@code /data/adb/modules},
 *       and NEVER writes to {@code /vendor} or {@code /system} partitions.</li>
 *   <li>Runtime audio policy overlay lives strictly in RAM tmpfs ({@link #RAM_PATCH_PATH}) via
 *       {@code su -mm -c "mount --bind ..."}, validates XML well-formedness before mounting,
 *       verifies {@code dumpsys media.audio_policy} health after reload, and auto-unmounts on any
 *       failure. Rebooting always restores 100% stock state.</li>
 *   <li>Runtime {@code tinymix} controls are strictly allowlisted to {@code Incall_Music* Audio Mixer
 *       MultiMedia[1259]} and unconditionally reset to {@code 0} on hangup, error, or startup cleanup.</li>
 *   <li>SMS Root AppOps and {@link RootSmsHelper} NEVER alter {@code ROLE_SMS} (the user's default
 *       SMS app stays untouched) and NEVER auto-retry paid SMS dispatches.</li>
 * </ul>
 */
public final class RootCompatManager {
    public static final String RAM_PATCH_PATH = "/dev/mdd_audio_policy.xml";

    static final List<String> POLICY_XML_CANDIDATES = Collections.unmodifiableList(Arrays.asList(
        "/vendor/etc/audio/audio_policy_configuration.xml",
        "/vendor/etc/audio_policy_configuration.xml",
        "/odm/etc/audio_policy_configuration.xml"
    ));

    static final List<String> ALLOWED_COMPANION_PACKAGES = Collections.unmodifiableList(Arrays.asList(
        PhoneLinkCompanionController.COMPANION_PKG_RELEASE,
        PhoneLinkCompanionController.COMPANION_PKG_DEBUG
    ));

    /** Strict allowlist for ALSA mixer controls toggled by opt-in Root tinymix uplink. */
    private static final Pattern TINYMIX_INCALL_CONTROL = Pattern.compile(
        "^(?:Incall_Music(?:_2)?|INCALL_MUSIC[A-Za-z0-9_]*)\\s+Audio\\s+Mixer\\s+MultiMedia[1259]$");

    private static final Pattern TINYMIX_LINE_PATTERN = Pattern.compile(
        "^\\s*\\d+\\s+\\S+\\s+\\d+\\s+(.+?)\\s+((?:Off|On|\\d+)(?:\\s+(?:Off|On|\\d+))*)\\s*$");

    public static final class ExecResult {
        public final int exitCode;
        public final String stdout;
        public final String stderr;

        public ExecResult(int exitCode, String stdout, String stderr) {
            this.exitCode = exitCode;
            this.stdout = stdout == null ? "" : stdout;
            this.stderr = stderr == null ? "" : stderr;
        }

        public boolean ok() {
            return exitCode == 0;
        }
    }

    /** Injectable shell runner (Production {@code ProcessBuilder} or fake in JVM unit tests). */
    public interface ShellExecutor {
        ExecResult exec(String[] argv, String stdinText, long timeoutMs);
    }

    public static final class XmlPatchResult {
        public final boolean ok;
        public final boolean alreadyRouted;
        public final String mixPortName;
        public final String patchedXml;
        public final String detail;

        XmlPatchResult(boolean ok, boolean alreadyRouted, String mixPortName, String patchedXml, String detail) {
            this.ok = ok;
            this.alreadyRouted = alreadyRouted;
            this.mixPortName = mixPortName == null ? "" : mixPortName;
            this.patchedXml = patchedXml == null ? "" : patchedXml;
            this.detail = detail == null ? "" : detail;
        }
    }

    public static final class VoiceDiagResult {
        public final boolean suAvailable;
        public final String policyXmlPath;
        public final boolean policyAlreadyHasIncallRoute;
        public final boolean policyPatchable;
        public final String policyMixPortName;
        public final boolean runtimeBindActive;
        public final List<String> tinymixControls;
        public final String summary;

        VoiceDiagResult(boolean suAvailable, String policyXmlPath, boolean policyAlreadyHasIncallRoute,
                        boolean policyPatchable, String policyMixPortName, boolean runtimeBindActive,
                        List<String> tinymixControls, String summary) {
            this.suAvailable = suAvailable;
            this.policyXmlPath = policyXmlPath == null ? "" : policyXmlPath;
            this.policyAlreadyHasIncallRoute = policyAlreadyHasIncallRoute;
            this.policyPatchable = policyPatchable;
            this.policyMixPortName = policyMixPortName == null ? "" : policyMixPortName;
            this.runtimeBindActive = runtimeBindActive;
            this.tinymixControls = tinymixControls == null
                ? Collections.emptyList()
                : Collections.unmodifiableList(new ArrayList<>(tinymixControls));
            this.summary = summary == null ? "" : summary;
        }
    }

    public static final class ActionResult {
        public final boolean ok;
        public final String detail;

        public ActionResult(boolean ok, String detail) {
            this.ok = ok;
            this.detail = detail == null ? "" : detail;
        }
    }

    public static final class AppOpsGrantResult {
        public final boolean ok;
        public final String companionPackage;
        public final Map<String, String> observedOps;
        public final String detail;

        public AppOpsGrantResult(boolean ok, String companionPackage,
                                 Map<String, String> observedOps, String detail) {
            this.ok = ok;
            this.companionPackage = companionPackage == null ? "" : companionPackage;
            this.observedOps = observedOps == null
                ? Collections.emptyMap()
                : Collections.unmodifiableMap(new LinkedHashMap<>(observedOps));
            this.detail = detail == null ? "" : detail;
        }
    }

    private final ShellExecutor shell;
    private final java.util.function.Supplier<String> suPathSupplier;
    private final long healthCheckIntervalMs;
    private final int healthCheckAttempts;

    static final List<String> SU_CANDIDATE_PATHS = Collections.unmodifiableList(Arrays.asList(
        "/system/bin/su",
        "/system/xbin/su",
        "/sbin/su",
        "/su/bin/su",
        "/data/adb/ksu/bin/su",
        "/data/adb/ap/bin/su",
        "/vendor/bin/su"
    ));

    public static String findSuBinaryPath() {
        for (String path : SU_CANDIDATE_PATHS) {
            try {
                java.io.File f = new java.io.File(path);
                if (f.exists() && !f.isDirectory()) return path;
            } catch (Throwable ignored) {}
        }
        return "";
    }

    public RootCompatManager() {
        this(RootCompatManager::defaultExec, RootCompatManager::findSuBinaryPath, 600L, 10);
    }

    public RootCompatManager(ShellExecutor shell,
                             java.util.function.Supplier<String> suPathSupplier,
                             long healthCheckIntervalMs,
                             int healthCheckAttempts) {
        this.shell = shell == null ? RootCompatManager::defaultExec : shell;
        this.suPathSupplier = suPathSupplier == null
            ? RootCompatManager::findSuBinaryPath
            : suPathSupplier;
        this.healthCheckIntervalMs = Math.max(10L, healthCheckIntervalMs);
        this.healthCheckAttempts = Math.max(1, healthCheckAttempts);
    }

    private String suBin() {
        String p = suPathSupplier.get();
        return (p == null || p.trim().isEmpty()) ? "su" : p.trim();
    }

    public boolean isSuBinaryPresent() {
        String p = suPathSupplier.get();
        return p != null && !p.trim().isEmpty();
    }

    static String shQuote(String raw) {
        String s = raw == null ? "" : raw;
        return "'" + s.replace("'", "'\\''") + "'";
    }

    /**
     * Parses raw {@code tinymix} output and extracts strictly allowlisted Qualcomm
     * {@code Incall_Music* Audio Mixer MultiMedia[1259]} controls, prioritizing {@code MultiMedia1}
     * and {@code MultiMedia2} (standard Android playback backends).
     */
    public static List<String> parseAllowlistedTinymixControls(String tinymixOutput) {
        if (tinymixOutput == null || tinymixOutput.isEmpty()) return Collections.emptyList();
        Set<String> found = new LinkedHashSet<>();
        for (String line : tinymixOutput.split("\\r?\\n")) {
            Matcher m = TINYMIX_LINE_PATTERN.matcher(line);
            if (!m.matches()) continue;
            String name = m.group(1).trim();
            if (isAllowlistedTinymixControl(name)) {
                found.add(name);
            }
        }
        List<String> prioritized = new ArrayList<>();
        // Prefer MultiMedia1 and MultiMedia2 (primary + deep-buffer playback streams) first.
        String[] preferredOrder = new String[]{
            "Incall_Music Audio Mixer MultiMedia1",
            "Incall_Music Audio Mixer MultiMedia2",
            "Incall_Music_2 Audio Mixer MultiMedia1",
            "Incall_Music_2 Audio Mixer MultiMedia2"
        };
        for (String pref : preferredOrder) {
            if (found.contains(pref)) prioritized.add(pref);
        }
        for (String c : found) {
            if (!prioritized.contains(c) && prioritized.size() < 4) {
                prioritized.add(c);
            }
        }
        return Collections.unmodifiableList(prioritized);
    }

    public static boolean isAllowlistedTinymixControl(String name) {
        return name != null && TINYMIX_INCALL_CONTROL.matcher(name.trim()).matches();
    }

    /** Extracts allowlisted {@code Incall_Music*} controls whose current value is {@code On} / {@code 1}. */
    public static List<String> parseActiveOnTinymixControls(String tinymixOutput) {
        if (tinymixOutput == null || tinymixOutput.isEmpty()) return Collections.emptyList();
        List<String> active = new ArrayList<>();
        for (String line : tinymixOutput.split("\\r?\\n")) {
            Matcher m = TINYMIX_LINE_PATTERN.matcher(line);
            if (!m.matches()) continue;
            String name = m.group(1).trim();
            String values = m.group(2) == null ? "" : m.group(2).trim();
            if (!isAllowlistedTinymixControl(name)) continue;
            for (String tok : values.split("\\s+")) {
                if ("On".equalsIgnoreCase(tok) || "1".equals(tok)) {
                    active.add(name);
                    break;
                }
            }
        }
        return Collections.unmodifiableList(active);
    }

    /**
     * Strictly verifies that {@code dumpsys media.audio_policy} declares an active
     * {@code Sink: "Telephony Tx"} route whose {@code Sources:} line includes {@code expectedMixPort}
     * (or {@code incall_music}), rather than matching unrelated occurrences anywhere in the dump.
     */
    public static boolean verifyTelephonyTxRouteInDump(String dump, String expectedMixPort) {
        if (dump == null || dump.trim().isEmpty()) return false;
        boolean hasOutputs = dump.contains("Outputs") || dump.contains("Output profiles");
        if (!hasOutputs) return false;
        String targetPort = expectedMixPort == null ? "" : expectedMixPort.trim().toLowerCase(Locale.ROOT);
        Matcher sinkMatcher = Pattern.compile("(?m)^[^\\n]*Sink:\\s*\"?Telephony Tx\"?\\s*$").matcher(dump);
        Pattern boundaryPattern = Pattern.compile(
            "(?mi)(?:\\r?\\n\\r?\\n)|^(?:\\s*(?:-\\s*|\\d+\\.\\s*)?(?:Route\\s|Type:\\s*(?:Mix|Mux)|Mix;|Mux;|Sink:|-\\s*inputs:|Inputs\\b|Audio\\s+Patches\\b|Outputs\\b|Output\\s+profiles\\b|MixPorts\\b|Devices\\b))");
        while (sinkMatcher.find()) {
            int afterSink = sinkMatcher.end();
            if (afterSink < dump.length() && dump.charAt(afterSink) == '\r') afterSink++;
            if (afterSink < dump.length() && dump.charAt(afterSink) == '\n') afterSink++;
            if (afterSink >= dump.length()) continue;
            Matcher boundary = boundaryPattern.matcher(dump);
            boundary.region(afterSink, dump.length());
            int blockEnd = boundary.find() ? boundary.start() : dump.length();
            String routeBlock = dump.substring(afterSink, blockEnd);
            int srcIdx = routeBlock.toLowerCase(Locale.ROOT).indexOf("sources:");
            if (srcIdx < 0) continue;
            String srcRest = routeBlock.substring(srcIdx + "sources:".length()).trim();
            int nl = srcRest.indexOf('\n');
            String sourcesLine = (nl >= 0 ? srcRest.substring(0, nl) : srcRest).toLowerCase(Locale.ROOT);
            if ((!targetPort.isEmpty() && sourcesLine.contains(targetPort))
                    || sourcesLine.contains("incall_music")
                    || sourcesLine.contains("incall music")) {
                return true;
            }
        }
        return false;
    }

    /**
     * Pure, XML-validated patcher for {@code audio_policy_configuration.xml}.
     * Appends the file's declared {@code incall_music*} {@code mixPort} name to
     * {@code <route ... sink="Telephony Tx" ... sources="..."/>} without touching any other node.
     */
    public static XmlPatchResult patchAudioPolicyXml(String rawXml) {
        if (rawXml == null || rawXml.trim().isEmpty()) {
            return new XmlPatchResult(false, false, "", "", "Empty audio_policy_configuration.xml");
        }
        String stripped = rawXml.replaceAll("<!--([\\s\\S]*?)-->", "");

        // 1. Discover exact incall_music* mixPort name declared in this ROM's XML.
        String mixPortName = "";
        Matcher mpMatcher = Pattern.compile(
            "<mixPort\\b[^>]*\\bname\\s*=\\s*\"([^\"]*incall_music[^\"]*)\"[^>]*>",
            Pattern.CASE_INSENSITIVE).matcher(stripped);
        if (mpMatcher.find()) {
            mixPortName = mpMatcher.group(1).trim();
        }
        if (mixPortName.isEmpty()) {
            return new XmlPatchResult(false, false, "", "",
                "ROM audio_policy_configuration.xml does not declare an incall_music mixPort");
        }

        // 2. Locate <route ... sink="Telephony Tx" ...> outside XML comments.
        Pattern routePat = Pattern.compile(
            "<route\\b[^>]*\\bsink\\s*=\\s*\"Telephony Tx\"[^>]*>",
            Pattern.CASE_INSENSITIVE);
        Matcher rm = routePat.matcher(rawXml);
        boolean foundRoute = false;
        boolean alreadyRouted = false;
        StringBuffer sb = new StringBuffer();
        while (rm.find()) {
            // Skip if this match lies inside an XML comment.
            int start = rm.start();
            int lastCommentOpen = rawXml.lastIndexOf("<!--", start);
            int lastCommentClose = rawXml.lastIndexOf("-->", start);
            if (lastCommentOpen > lastCommentClose) {
                rm.appendReplacement(sb, Matcher.quoteReplacement(rm.group(0)));
                continue;
            }
            foundRoute = true;
            String tag = rm.group(0);
            Matcher srcMatcher = Pattern.compile("(\\bsources\\s*=\\s*\")([^\"]*)(\")",
                Pattern.CASE_INSENSITIVE).matcher(tag);
            if (!srcMatcher.find()) {
                rm.appendReplacement(sb, Matcher.quoteReplacement(tag));
                continue;
            }
            String existingSources = srcMatcher.group(2).trim();
            String lower = existingSources.toLowerCase(Locale.ROOT);
            if (lower.contains("incall_music") || lower.contains("incall music")) {
                alreadyRouted = true;
                rm.appendReplacement(sb, Matcher.quoteReplacement(tag));
                continue;
            }
            String updatedSources = existingSources.isEmpty()
                ? mixPortName
                : (existingSources + "," + mixPortName);
            String patchedTag = tag.substring(0, srcMatcher.start())
                + srcMatcher.group(1) + updatedSources + srcMatcher.group(3)
                + tag.substring(srcMatcher.end());
            rm.appendReplacement(sb, Matcher.quoteReplacement(patchedTag));
        }
        rm.appendTail(sb);

        if (!foundRoute) {
            return new XmlPatchResult(false, false, mixPortName, "",
                "No <route sink=\"Telephony Tx\"> entry found in audio_policy_configuration.xml");
        }
        if (alreadyRouted) {
            return new XmlPatchResult(true, true, mixPortName, rawXml,
                "Telephony Tx route already includes " + mixPortName);
        }

        String patched = sb.toString();
        String xmlErr = validateXmlWellFormed(patched);
        if (!xmlErr.isEmpty()) {
            return new XmlPatchResult(false, false, mixPortName, "",
                "Patched XML failed validation: " + xmlErr);
        }
        return new XmlPatchResult(true, false, mixPortName, patched,
            "Added " + mixPortName + " to Telephony Tx route");
    }

    static String validateXmlWellFormed(String xml) {
        try {
            DocumentBuilderFactory dbf = DocumentBuilderFactory.newInstance();
            try { dbf.setFeature("http://apache.org/xml/features/disallow-doctype-decl", true); } catch (Throwable ignored) {}
            try { dbf.setFeature("http://xml.org/sax/features/external-general-entities", false); } catch (Throwable ignored) {}
            try { dbf.setFeature("http://xml.org/sax/features/external-parameter-entities", false); } catch (Throwable ignored) {}
            dbf.setExpandEntityReferences(false);
            dbf.newDocumentBuilder().parse(new InputSource(new StringReader(xml)));
            return "";
        } catch (Throwable ex) {
            String msg = ex.getMessage();
            return (msg == null || msg.trim().isEmpty()) ? ex.getClass().getSimpleName() : msg.trim();
        }
    }

    /** Read-only diagnostic probing su, tinymix Incall_Music controls, and audio policy XML patchability. */
    public VoiceDiagResult diagnoseVoiceCompat() {
        String su = suBin();
        ExecResult idRes = shell.exec(new String[]{su, "-c", "id"}, null, 5_000L);
        if (!idRes.ok() || !idRes.stdout.contains("uid=0")) {
            return new VoiceDiagResult(false, "", false, false, "", false,
                Collections.emptyList(), "Root (su) unavailable or denied");
        }

        // 1. Inspect tinymix allowlisted Incall_Music controls (strictly read-only).
        ExecResult tmRes = shell.exec(new String[]{su, "-c", "tinymix"}, null, 6_000L);
        List<String> controls = tmRes.ok() ? parseAllowlistedTinymixControls(tmRes.stdout) : Collections.emptyList();

        // 2. Check active RAM bind mount status.
        ExecResult mountRes = shell.exec(new String[]{su, "-mm", "-c", "cat /proc/mounts"}, null, 4_000L);
        boolean bindActive = mountRes.ok()
            && (mountRes.stdout.contains(RAM_PATCH_PATH)
                || mountRes.stdout.contains("mdd_audio_policy.xml")
                || (mountRes.stdout.contains("audio_policy_configuration.xml") && mountRes.stdout.contains("tmpfs")));

        // 3. Inspect target audio_policy_configuration.xml.
        String targetPath = "";
        String rawXml = "";
        for (String cand : POLICY_XML_CANDIDATES) {
            ExecResult catRes = shell.exec(new String[]{su, "-c", "cat " + shQuote(cand)}, null, 4_000L);
            if (catRes.ok() && !catRes.stdout.trim().isEmpty()) {
                targetPath = cand;
                rawXml = catRes.stdout;
                break;
            }
        }

        boolean alreadyRouted = false;
        boolean patchable = false;
        String mixPortName = "";
        if (!rawXml.isEmpty()) {
            XmlPatchResult pr = patchAudioPolicyXml(rawXml);
            alreadyRouted = pr.ok && pr.alreadyRouted;
            patchable = pr.ok && !pr.alreadyRouted;
            mixPortName = pr.mixPortName;
        }

        StringBuilder summary = new StringBuilder();
        summary.append("su=OK");
        summary.append(" · tinymix=").append(controls.isEmpty() ? "none" : (controls.size() + " (" + controls.get(0) + ")"));
        if (!targetPath.isEmpty()) {
            summary.append(" · XML=").append(alreadyRouted
                ? ("routed(" + mixPortName + ")")
                : (patchable ? ("patchable(" + mixPortName + ")") : "unpatchable"));
        } else {
            summary.append(" · XML=not_found");
        }
        if (bindActive) {
            summary.append(" · RAM bind=ACTIVE");
        }
        return new VoiceDiagResult(true, targetPath, alreadyRouted, patchable,
            mixPortName, bindActive, controls, summary.toString());
    }

    /**
     * Applies a strictly RAM-only {@code mount --bind} onto {@code audio_policy_configuration.xml}
     * via {@code su -mm}, reloads {@code audioserver}, verifies {@code dumpsys media.audio_policy}
     * health, and automatically unmounts &amp; restores stock {@code audioserver} on ANY failure.
     * NEVER touches {@code /data/adb/modules} or {@code /vendor}; vanishes automatically on reboot.
     */
    public ActionResult applyRuntimeBindAudioPolicy() {
        VoiceDiagResult diag = diagnoseVoiceCompat();
        if (!diag.suAvailable) {
            return new ActionResult(false, "Root (su) unavailable or denied");
        }
        if (diag.policyXmlPath.isEmpty()) {
            return new ActionResult(false, "No vendor audio_policy_configuration.xml found");
        }
        String su = suBin();
        ExecResult readRes = shell.exec(new String[]{su, "-c", "cat " + shQuote(diag.policyXmlPath)}, null, 5_000L);
        if (!readRes.ok() || readRes.stdout.trim().isEmpty()) {
            return new ActionResult(false, "Failed reading " + diag.policyXmlPath);
        }
        XmlPatchResult patch = patchAudioPolicyXml(readRes.stdout);
        if (!patch.ok) {
            return new ActionResult(false, patch.detail);
        }
        if (patch.alreadyRouted) {
            return new ActionResult(true, "Telephony Tx already routes " + patch.mixPortName);
        }

        // Record pre-restart audioserver PID so healthcheck proves a NEW audioserver booted with the patched route.
        String target = diag.policyXmlPath;
        ExecResult oldPidRes = shell.exec(new String[]{su, "-c", "pidof audioserver"}, null, 3_000L);
        String oldPid = oldPidRes.ok() ? firstLine(oldPidRes.stdout) : "";
        ExecResult enforceRes = shell.exec(new String[]{su, "-c", "getenforce"}, null, 3_000L);
        // Fail closed: treat unknown/failed getenforce as Enforcing so chcon is required unless explicitly Permissive.
        boolean selinuxEnforcing = !(enforceRes.ok() && enforceRes.stdout.trim().equalsIgnoreCase("Permissive"));

        // Stage patched XML strictly in RAM tmpfs (/dev/mdd_audio_policy.xml) and verify SELinux label BEFORE mounting.
        String stageCmd = "cat > " + shQuote(RAM_PATCH_PATH)
            + " && chmod 0644 " + shQuote(RAM_PATCH_PATH)
            + " && chcon --reference=" + shQuote(target) + " " + shQuote(RAM_PATCH_PATH);
        if (!selinuxEnforcing) {
            stageCmd = "cat > " + shQuote(RAM_PATCH_PATH)
                + " && chmod 0644 " + shQuote(RAM_PATCH_PATH)
                + " && (chcon --reference=" + shQuote(target) + " " + shQuote(RAM_PATCH_PATH) + " 2>/dev/null || true)";
        }
        ExecResult stageRes = shell.exec(new String[]{su, "-mm", "-c", stageCmd}, patch.patchedXml, 8_000L);
        if (!stageRes.ok()) {
            shell.exec(new String[]{su, "-mm", "-c", "rm -f " + shQuote(RAM_PATCH_PATH)}, null, 3_000L);
            return new ActionResult(false, "Failed staging/labeling RAM policy file (audioserver untouched): "
                + firstLine(stageRes.stderr));
        }

        String bindCmd = "(umount " + shQuote(target) + " 2>/dev/null || true)"
            + " && mount --bind " + shQuote(RAM_PATCH_PATH) + " " + shQuote(target)
            + " && (killall audioserver 2>/dev/null || (stop audioserver && start audioserver))";
        ExecResult mountRes = shell.exec(new String[]{su, "-mm", "-c", bindCmd}, null, 10_000L);
        if (!mountRes.ok()) {
            rollbackRuntimeBind(su, target);
            return new ActionResult(false, "Runtime bind mount failed (rolled back): " + firstLine(mountRes.stderr));
        }

        // Healthcheck: require NEW audioserver PID + strict Telephony Tx -> incall_music route edge in dumpsys.
        boolean healthy = false;
        String lastDiag = "audioserver did not restart with Telephony Tx incall route within timeout";
        for (int i = 0; i < healthCheckAttempts; i++) {
            try { Thread.sleep(healthCheckIntervalMs); } catch (InterruptedException ie) {
                Thread.currentThread().interrupt();
                break;
            }
            ExecResult pidRes = shell.exec(new String[]{su, "-c", "pidof audioserver"}, null, 3_000L);
            String curPid = pidRes.ok() ? firstLine(pidRes.stdout) : "";
            if (curPid.isEmpty() || (!oldPid.isEmpty() && curPid.equals(oldPid))) {
                lastDiag = "waiting for new audioserver PID (old=" + oldPid + ", cur=" + curPid + ")";
                continue;
            }
            ExecResult dumpRes = shell.exec(new String[]{su, "-c", "dumpsys media.audio_policy"}, null, 4_000L);
            if (!dumpRes.ok() || dumpRes.stdout.trim().isEmpty()) {
                lastDiag = "audioserver restarted (pid=" + curPid + ") but dumpsys unavailable";
                continue;
            }
            if (verifyTelephonyTxRouteInDump(dumpRes.stdout, patch.mixPortName)) {
                healthy = true;
                break;
            }
            lastDiag = "Telephony Tx route edge missing " + patch.mixPortName + " in new audioserver (pid=" + curPid + ")";
        }

        if (!healthy) {
            rollbackRuntimeBind(su, target);
            return new ActionResult(false, "Healthcheck failed (" + lastDiag + "); auto-rolled back to stock XML");
        }
        return new ActionResult(true, "RAM-only audio policy bind active (" + patch.mixPortName + " -> Telephony Tx; clears on reboot)");
    }

    public ActionResult unmountRuntimeBindAudioPolicy() {
        String su = suBin();
        boolean anyOk = false;
        for (String target : POLICY_XML_CANDIDATES) {
            ExecResult r = shell.exec(new String[]{su, "-mm", "-c",
                "(umount " + shQuote(target) + " 2>/dev/null || true)"}, null, 4_000L);
            if (r.ok()) anyOk = true;
        }
        ExecResult clean = shell.exec(new String[]{su, "-mm", "-c",
            "rm -f " + shQuote(RAM_PATCH_PATH)
            + " && (killall audioserver 2>/dev/null || (stop audioserver && start audioserver))"}, null, 6_000L);
        return new ActionResult(anyOk && clean.ok(),
            clean.ok() ? "Unmounted RAM audio policy overlay and restored stock audioserver"
                : ("Cleanup error: " + firstLine(clean.stderr)));
    }

    private void rollbackRuntimeBind(String su, String target) {
        shell.exec(new String[]{su, "-mm", "-c",
            "(umount " + shQuote(target) + " 2>/dev/null || true); rm -f " + shQuote(RAM_PATCH_PATH)
            + "; (killall audioserver 2>/dev/null || (stop audioserver && start audioserver))"}, null, 6_000L);
    }

    /**
     * Enables or disables allowlisted {@code Incall_Music* Audio Mixer MultiMedia*} controls via su tinymix.
     *
     * <p>When {@code enable == true}: applies controls one-by-one and immediately rolls back any
     * previously enabled control if a subsequent control fails (zero partial-enable leaks!).
     * When {@code enable == false}: disables every allowlisted control unconditionally even if one fails.
     */
    public ActionResult setTinymixIncallControls(List<String> controls, boolean enable) {
        List<String> safe = new ArrayList<>();
        if (controls != null) {
            for (String c : controls) {
                if (isAllowlistedTinymixControl(c)) {
                    safe.add(c.trim());
                }
            }
        }
        if (safe.isEmpty()) {
            return new ActionResult(false, "No allowlisted tinymix Incall_Music controls provided");
        }
        String su = suBin();
        if (enable) {
            List<String> applied = new ArrayList<>(safe.size());
            for (String ctrl : safe) {
                ExecResult r = shell.exec(new String[]{su, "-c", "tinymix " + shQuote(ctrl) + " 1"}, null, 4_000L);
                if (!r.ok()) {
                    // Roll back every control that already flipped ON before returning failure!
                    for (String prev : applied) {
                        shell.exec(new String[]{su, "-c", "tinymix " + shQuote(prev) + " 0"}, null, 4_000L);
                    }
                    return new ActionResult(false,
                        "tinymix ON failed on " + ctrl + " (rolled back " + applied.size() + " controls): "
                            + firstLine(r.stderr));
                }
                applied.add(ctrl);
            }
            return new ActionResult(true, "tinymix ON: " + applied.size() + " controls");
        }
        int okCount = 0;
        String lastErr = "";
        for (String ctrl : safe) {
            ExecResult r = shell.exec(new String[]{su, "-c", "tinymix " + shQuote(ctrl) + " 0"}, null, 4_000L);
            if (r.ok()) okCount++;
            else lastErr = firstLine(r.stderr);
        }
        return new ActionResult(okCount == safe.size(),
            okCount == safe.size()
                ? ("tinymix OFF: " + okCount + " controls")
                : ("tinymix OFF partial (" + okCount + "/" + safe.size() + "): " + lastErr));
    }

    /**
     * Startup crash-recovery sweep: turns OFF both {@code savedControls} AND any allowlisted
     * {@code Incall_Music*} control currently reported as {@code On} by {@code su -c tinymix}.
     */
    public ActionResult resetAnyActiveTinymixControls(List<String> savedControls) {
        if (!isSuBinaryPresent()) {
            return new ActionResult(true, "su absent; no tinymix cleanup needed");
        }
        String su = suBin();
        Set<String> toDisable = new LinkedHashSet<>();
        if (savedControls != null) {
            for (String c : savedControls) {
                if (isAllowlistedTinymixControl(c)) toDisable.add(c.trim());
            }
        }
        ExecResult tmRes = shell.exec(new String[]{su, "-c", "tinymix"}, null, 5_000L);
        if (tmRes.ok()) {
            toDisable.addAll(parseActiveOnTinymixControls(tmRes.stdout));
        }
        if (toDisable.isEmpty()) {
            return new ActionResult(true, "No active tinymix Incall_Music controls found");
        }
        return setTinymixIncallControls(new ArrayList<>(toDisable), false);
    }

    /**
     * Opt-in Root Tier 1 SMS compatibility: grants MIUI/AOSP SMS &amp; background AppOps to the
     * PhoneLink Companion package via {@code su} WITHOUT touching {@code ROLE_SMS}.
     */
    public AppOpsGrantResult grantCompanionSmsAppOps(String companionPackage) {
        String pkg = companionPackage == null ? "" : companionPackage.trim();
        if (!ALLOWED_COMPANION_PACKAGES.contains(pkg)) {
            return new AppOpsGrantResult(false, pkg, Collections.emptyMap(),
                "Rejected non-companion package: " + pkg);
        }
        String su = suBin();
        String[] ops = new String[]{
            "10017", "10039", "10021", "10008",
            "SEND_SMS", "WRITE_SMS", "RUN_ANY_IN_BACKGROUND"
        };
        StringBuilder grantCmd = new StringBuilder();
        for (int i = 0; i < ops.length; i++) {
            if (i > 0) grantCmd.append("; ");
            grantCmd.append("cmd appops set ").append(shQuote(pkg)).append(' ').append(ops[i]).append(" allow");
        }
        ExecResult grantRes = shell.exec(new String[]{su, "-c", grantCmd.toString()}, null, 8_000L);
        ExecResult readbackRes = shell.exec(
            new String[]{su, "-c", "cmd appops get " + shQuote(pkg)}, null, 5_000L);
        Map<String, String> observed = parseAppOpsReadback(readbackRes.stdout);

        boolean allCoreAllowed = "allow".equals(observed.get("SEND_SMS"))
            && (!observed.containsKey("10017") || "allow".equals(observed.get("10017")))
            && (!observed.containsKey("10039") || "allow".equals(observed.get("10039")));
        boolean ok = readbackRes.ok() && !observed.isEmpty() && allCoreAllowed;
        StringBuilder detail = new StringBuilder();
        detail.append("10017=").append(observed.getOrDefault("10017", "n/a"))
            .append(", 10039=").append(observed.getOrDefault("10039", "n/a"))
            .append(", 10021=").append(observed.getOrDefault("10021", "n/a"))
            .append(", 10008=").append(observed.getOrDefault("10008", "n/a"))
            .append(", SEND_SMS=").append(observed.getOrDefault("SEND_SMS", "n/a"));
        if (!ok && !grantRes.stderr.trim().isEmpty()) {
            detail.append(" (").append(firstLine(grantRes.stderr)).append(')');
        }
        return new AppOpsGrantResult(ok, pkg, observed, detail.toString());
    }

    static Map<String, String> parseAppOpsReadback(String raw) {
        Map<String, String> out = new LinkedHashMap<>();
        if (raw == null || raw.isEmpty()) return out;
        Pattern p = Pattern.compile("(?i)^\\s*(?:MIUIOP\\((10008|10017|10021|10039)\\)|(SEND_SMS|WRITE_SMS|RUN_ANY_IN_BACKGROUND))\\s*:\\s*([a-zA-Z]+)\\b");
        for (String line : raw.split("\\r?\\n")) {
            Matcher m = p.matcher(line);
            if (m.find()) {
                String key = m.group(1) != null ? m.group(1) : m.group(2).toUpperCase(Locale.ROOT);
                out.put(key, m.group(3).toLowerCase(Locale.ROOT));
            }
        }
        return out;
    }

    /** Read-only probe verifying {@link RootSmsHelper} via {@code su 1001 + app_process} (ZERO SMS sent). */
    public JSONObject pingRootIsmsHelper(String apkPath) {
        JSONObject req = new JSONObject();
        try { req.put("op", "ping"); } catch (JSONException ignored) {}
        return invokeRootSmsHelper(apkPath, req, 10_000L, false);
    }

    /**
     * Opt-in Root Tier 2 single-shot SMS dispatch via {@link RootSmsHelper} ({@code su 1001}
     * {@code radio} + {@code app_process}). ZERO automatic retry on uncertain outcomes.
     */
    public JSONObject sendSmsViaRootIsms(String apkPath, int subId, String recipient, List<String> parts) {
        JSONObject req = new JSONObject();
        try {
            req.put("op", "send_sms");
            req.put("sub_id", subId);
            req.put("recipient", recipient == null ? "" : recipient.trim());
            JSONArray arr = new JSONArray();
            if (parts != null) {
                for (String p : parts) {
                    if (p != null && !p.isEmpty()) arr.put(p);
                }
            }
            req.put("parts", arr);
        } catch (JSONException ignored) {}
        return invokeRootSmsHelper(apkPath, req, 15_000L, true);
    }

    private JSONObject invokeRootSmsHelper(String apkPath, JSONObject req, long timeoutMs, boolean isPaidDispatch) {
        String cleanApk = apkPath == null ? "" : apkPath.trim();
        if (cleanApk.isEmpty()) {
            return helperFail("apk_path_missing", false, "App APK path unavailable for app_process");
        }
        String su = suBin();
        String inner = "CLASSPATH=" + shQuote(cleanApk)
            + " /system/bin/app_process /system/bin " + RootSmsHelper.class.getName();
        // Prefer nested su -> radio UID 1001 (single Superuser grant for :app, exact PHONE_UID identity).
        String[] argv = new String[]{su, "-c", su + " 1001 -c " + shQuote(inner)};
        ExecResult res = shell.exec(argv, req.toString() + "\n", timeoutMs);
        JSONObject parsed = extractRootSmsResponse(res.stdout);
        if (parsed != null) {
            return parsed;
        }
        // Only fall back to UID 0 root for read-only ping (NEVER retry a potentially dispatched paid SMS!).
        if (!isPaidDispatch) {
            ExecResult rootFallback = shell.exec(new String[]{su, "-c", inner}, req.toString() + "\n", timeoutMs);
            JSONObject parsedFallback = extractRootSmsResponse(rootFallback.stdout);
            if (parsedFallback != null) {
                return parsedFallback;
            }
            String err = firstLine(!rootFallback.stderr.isEmpty() ? rootFallback.stderr : res.stderr);
            return helperFail("root_isms_probe_failed", false, err.isEmpty() ? "No response from RootSmsHelper" : err);
        }
        String err = firstLine(res.stderr);
        return helperFail("sms_dispatch_uncertain", true,
            err.isEmpty() ? "RootSmsHelper exited without response frame" : err);
    }

    static JSONObject extractRootSmsResponse(String stdout) {
        if (stdout == null || stdout.isEmpty()) return null;
        for (String line : stdout.split("\\r?\\n")) {
            JSONObject obj = RootSmsHelper.parseResponseLine(line);
            if (obj != null) return obj;
        }
        return null;
    }

    private static JSONObject helperFail(String code, boolean possiblyDispatched, String reason) {
        JSONObject o = new JSONObject();
        try {
            o.put("ok", false);
            o.put("accepted", false);
            o.put("possibly_dispatched", possiblyDispatched);
            o.put("delivery_state", possiblyDispatched ? "uncertain" : "failed");
            o.put("error_code", code);
            o.put("reason", reason == null ? "" : reason);
        } catch (JSONException ignored) {}
        return o;
    }

    private static String firstLine(String s) {
        if (s == null) return "";
        String t = s.trim();
        int nl = t.indexOf('\n');
        return nl >= 0 ? t.substring(0, nl).trim() : t;
    }

    static ExecResult defaultExec(String[] argv, String stdinText, long timeoutMs) {
        Process p = null;
        try {
            ProcessBuilder pb = new ProcessBuilder(argv);
            p = pb.start();
            if (stdinText != null) {
                try (BufferedWriter bw = new BufferedWriter(new OutputStreamWriter(p.getOutputStream(), StandardCharsets.UTF_8))) {
                    bw.write(stdinText);
                    bw.flush();
                } catch (Throwable ignored) {}
            } else {
                try { p.getOutputStream().close(); } catch (Throwable ignored) {}
            }

            final Process proc = p;
            StringBuilder outBuf = new StringBuilder();
            StringBuilder errBuf = new StringBuilder();
            Thread tOut = new Thread(() -> readStreamBounded(proc.getInputStream(), outBuf, 262_144), "mdd-root-out");
            Thread tErr = new Thread(() -> readStreamBounded(proc.getErrorStream(), errBuf, 65_536), "mdd-root-err");
            tOut.setDaemon(true);
            tErr.setDaemon(true);
            tOut.start();
            tErr.start();

            boolean finished = p.waitFor(Math.max(500L, timeoutMs), TimeUnit.MILLISECONDS);
            if (!finished) {
                p.destroyForcibly();
                tOut.join(300L);
                tErr.join(300L);
                return new ExecResult(124, outBuf.toString(), "Command timed out");
            }
            tOut.join(500L);
            tErr.join(500L);
            return new ExecResult(p.exitValue(), outBuf.toString(), errBuf.toString());
        } catch (Throwable ex) {
            if (p != null) {
                try { p.destroyForcibly(); } catch (Throwable ignored) {}
            }
            String msg = ex.getMessage();
            return new ExecResult(1, "", msg == null ? ex.getClass().getSimpleName() : msg);
        }
    }

    private static void readStreamBounded(java.io.InputStream is, StringBuilder dst, int maxChars) {
        try (BufferedReader br = new BufferedReader(new InputStreamReader(is, StandardCharsets.UTF_8))) {
            char[] buf = new char[2048];
            int n;
            while ((n = br.read(buf)) >= 0) {
                if (dst.length() < maxChars) {
                    int take = Math.min(n, maxChars - dst.length());
                    dst.append(buf, 0, take);
                }
            }
        } catch (Throwable ignored) {}
    }
}
