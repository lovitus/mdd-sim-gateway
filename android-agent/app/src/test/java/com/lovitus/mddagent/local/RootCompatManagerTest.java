package com.lovitus.mddagent.local;

import android.app.PendingIntent;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.lang.reflect.Method;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

public class RootCompatManagerTest {

    private static final String POLARIS_XML = ""
        + "<audioPolicyConfiguration version=\"1.0\">\n"
        + "  <modules>\n"
        + "    <module name=\"primary\">\n"
        + "      <mixPorts>\n"
        + "        <mixPort name=\"incall_music\" role=\"source\" flags=\"AUDIO_OUTPUT_FLAG_DIRECT|AUDIO_OUTPUT_FLAG_INCALL_MUSIC\">\n"
        + "          <profile name=\"\" format=\"AUDIO_FORMAT_PCM_16_BIT\" samplingRates=\"8000,16000\" channelMasks=\"AUDIO_CHANNEL_OUT_MONO\"/>\n"
        + "        </mixPort>\n"
        + "      </mixPorts>\n"
        + "      <routes>\n"
        + "        <!-- <route type=\"mix\" sink=\"Telephony Tx\" sources=\"commented_out\"/> -->\n"
        + "        <route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx\"/>\n"
        + "      </routes>\n"
        + "    </module>\n"
        + "  </modules>\n"
        + "</audioPolicyConfiguration>\n";

    private static final String RENOIR_XML = ""
        + "<audioPolicyConfiguration version=\"7.0\">\n"
        + "  <modules>\n"
        + "    <module name=\"primary\">\n"
        + "      <mixPorts>\n"
        + "        <mixPort name=\"incall_music_uplink\" role=\"source\" flags=\"AUDIO_OUTPUT_FLAG_INCALL_MUSIC\"/>\n"
        + "      </mixPorts>\n"
        + "      <routes>\n"
        + "        <route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx,incall_music_uplink\"/>\n"
        + "      </routes>\n"
        + "    </module>\n"
        + "  </modules>\n"
        + "</audioPolicyConfiguration>\n";

    @Test
    public void patchAudioPolicyXmlFixesPolarisValidatesXmlAndIsIdempotent() {
        RootCompatManager.XmlPatchResult r = RootCompatManager.patchAudioPolicyXml(POLARIS_XML);
        assertTrue(r.ok);
        assertFalse(r.alreadyRouted);
        assertEquals("incall_music", r.mixPortName);
        assertTrue(r.patchedXml.contains("sources=\"voice_tx,incall_music\""));
        assertTrue("Commented route must stay untouched", r.patchedXml.contains("sources=\"commented_out\""));
        assertEquals("", RootCompatManager.validateXmlWellFormed(r.patchedXml));

        RootCompatManager.XmlPatchResult second = RootCompatManager.patchAudioPolicyXml(r.patchedXml);
        assertTrue(second.ok);
        assertTrue(second.alreadyRouted);

        RootCompatManager.XmlPatchResult renoir = RootCompatManager.patchAudioPolicyXml(RENOIR_XML);
        assertTrue(renoir.ok);
        assertTrue(renoir.alreadyRouted);
        assertEquals("incall_music_uplink", renoir.mixPortName);

        RootCompatManager.XmlPatchResult noMixPort = RootCompatManager.patchAudioPolicyXml(
            "<audioPolicyConfiguration><routes><route type=\"mix\" sink=\"Telephony Tx\" sources=\"voice_tx\"/></routes></audioPolicyConfiguration>");
        assertFalse(noMixPort.ok);
    }

    @Test
    public void tinymixParserEnforcesStrictAllowlistAndPriorityOrder() {
        String sample = ""
            + "1\tINT\t3\tVoice Tx Mute                            -1 -1 -1\n"
            + "1816\tBOOL\t2\tIncall_Music Audio Mixer MultiMedia1     Off Off\n"
            + "1817\tBOOL\t2\tIncall_Music Audio Mixer MultiMedia2     Off Off\n"
            + "1818\tBOOL\t2\tIncall_Music Audio Mixer MultiMedia4     Off Off\n"
            + "1820\tBOOL\t2\tIncall_Music Audio Mixer MultiMedia9     Off Off\n"
            + "1821\tBOOL\t2\tIncall_Music_2 Audio Mixer MultiMedia1   Off Off\n"
            + "1999\tBOOL\t2\tEvil; rm -rf / Audio Mixer MultiMedia1   Off Off\n";

        List<String> parsed = RootCompatManager.parseAllowlistedTinymixControls(sample);
        assertEquals(4, parsed.size());
        assertEquals("Incall_Music Audio Mixer MultiMedia1", parsed.get(0));
        assertEquals("Incall_Music Audio Mixer MultiMedia2", parsed.get(1));
        assertEquals("Incall_Music_2 Audio Mixer MultiMedia1", parsed.get(2));
        assertEquals("Incall_Music Audio Mixer MultiMedia9", parsed.get(3));

        assertFalse(RootCompatManager.isAllowlistedTinymixControl("Incall_Music Audio Mixer MultiMedia1; id"));
        assertFalse(RootCompatManager.isAllowlistedTinymixControl("Voice Tx Mute"));
    }

    @Test
    public void runtimeBindAudioPolicyMountsRamOnlyAndRollsBackAutomaticallyWhenHealthcheckFails() {
        List<String> executedCmds = new ArrayList<>();
        RootCompatManager.ShellExecutor unhealthyShell = (argv, stdin, timeout) -> {
            String joined = String.join(" ", argv);
            executedCmds.add(joined);
            if (joined.contains(" -c id")) return new RootCompatManager.ExecResult(0, "uid=0(root)", "");
            if (joined.contains("tinymix")) return new RootCompatManager.ExecResult(0, "", "");
            if (joined.contains("/proc/mounts")) return new RootCompatManager.ExecResult(0, "", "");
            if (joined.contains("getenforce")) return new RootCompatManager.ExecResult(0, "Enforcing", "");
            if (joined.contains("pidof audioserver")) return new RootCompatManager.ExecResult(0, "202", "");
            if (joined.contains("cat '/vendor/etc/audio/audio_policy_configuration.xml'")) {
                return new RootCompatManager.ExecResult(0, POLARIS_XML, "");
            }
            if (joined.contains("cat > '" + RootCompatManager.RAM_PATCH_PATH + "'")) {
                assertFalse("Must NEVER touch /data/adb/modules", joined.contains("/data/adb/modules"));
                assertTrue("Must require chcon without || true under Enforcing", !joined.contains("|| true"));
                assertTrue(stdin != null && stdin.contains("sources=\"voice_tx,incall_music\""));
                return new RootCompatManager.ExecResult(0, "", "");
            }
            if (joined.contains("mount --bind")) {
                assertFalse("Must NEVER touch /data/adb/modules", joined.contains("/data/adb/modules"));
                assertTrue("Must stage strictly in RAM tmpfs /dev/mdd_audio_policy.xml",
                    joined.contains(RootCompatManager.RAM_PATCH_PATH));
                return new RootCompatManager.ExecResult(0, "", "");
            }
            if (joined.contains("dumpsys media.audio_policy")) {
                // Stock polaris dump has BOTH "Telephony Tx" AND "incall_music" (on Speaker) — strict verifier MUST reject!
                return new RootCompatManager.ExecResult(0,
                    "Output profiles:\n  - output 10 (incall_music)\nRoutes:\n  - Sink: Telephony Tx\n    Sources: voice_tx\n  - Sink: Speaker\n    Sources: primary output, incall_music\n", "");
            }
            return new RootCompatManager.ExecResult(0, "", "");
        };

        RootCompatManager mgr = new RootCompatManager(unhealthyShell, () -> "/system/bin/su", 10L, 2);
        RootCompatManager.ActionResult res = mgr.applyRuntimeBindAudioPolicy();
        assertFalse("Unhealthy reload must fail and trigger rollback", res.ok);
        assertTrue(res.detail.contains("auto-rolled back"));
        boolean sawRollbackUnmount = false;
        for (String c : executedCmds) {
            if (c.contains("umount") && c.contains("rm -f '" + RootCompatManager.RAM_PATCH_PATH + "'")) {
                sawRollbackUnmount = true;
            }
        }
        assertTrue("Rollback must unmount and delete RAM patch", sawRollbackUnmount);
    }

    @Test
    public void grantCompanionSmsAppOpsRejectsUnknownPackageAndNeverTouchesDefaultSmsRole() {
        List<String> executed = new ArrayList<>();
        RootCompatManager.ShellExecutor fakeShell = (argv, stdin, timeout) -> {
            String cmd = String.join(" ", argv);
            executed.add(cmd);
            if (cmd.contains("cmd appops get")) {
                return new RootCompatManager.ExecResult(0,
                    "SEND_SMS: allow\nWRITE_SMS: allow\nRUN_ANY_IN_BACKGROUND: allow\n"
                        + "MIUIOP(10008): allow\nMIUIOP(10017): allow\nMIUIOP(10021): allow\nMIUIOP(10039): allow\n", "");
            }
            return new RootCompatManager.ExecResult(0, "", "");
        };

        RootCompatManager mgr = new RootCompatManager(fakeShell, () -> "/system/bin/su", 10L, 1);

        // Reject arbitrary/injected package names
        RootCompatManager.AppOpsGrantResult rejected = mgr.grantCompanionSmsAppOps("com.evil.app; rm -rf /");
        assertFalse(rejected.ok);
        assertTrue(executed.isEmpty());

        // Valid companion package grants 10017/10039 without touching ROLE_SMS
        RootCompatManager.AppOpsGrantResult granted = mgr.grantCompanionSmsAppOps(
            PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        assertTrue(granted.ok);
        assertEquals("allow", granted.observedOps.get("10017"));
        assertEquals("allow", granted.observedOps.get("10039"));
        assertEquals("allow", granted.observedOps.get("SEND_SMS"));
        for (String c : executed) {
            assertFalse("Must NEVER alter ROLE_SMS", c.contains("cmd role"));
            assertFalse("Must NEVER touch /data/adb/modules", c.contains("/data/adb/modules"));
        }
    }

    @SuppressWarnings("unused")
    public static final class FakeIsmsApi33 {
        public void sendTextForSubscriber(int subId, String callingPkg, String attrTag,
                                          String destAddr, String scAddr, String text,
                                          PendingIntent sent, PendingIntent delivery,
                                          boolean persist, long msgId) {}
        public void sendMultipartTextForSubscriber(int subId, String callingPkg, String attrTag,
                                                   String destAddr, String scAddr, List<String> parts,
                                                   List<PendingIntent> sent, List<PendingIntent> delivery,
                                                   boolean persist, long msgId) {}
    }

    @Test
    public void rootSmsHelperMatchesApi33SignaturesAndHandlesPingAndDispatch() throws Exception {
        Method single = FakeIsmsApi33.class.getMethod("sendTextForSubscriber",
            int.class, String.class, String.class, String.class, String.class, String.class,
            PendingIntent.class, PendingIntent.class, boolean.class, long.class);
        Object[] sArgs = RootSmsHelper.matchSinglePartArgs(single, 7, "com.android.phone", "+15550001", "hello");
        assertNotNull(sArgs);
        assertEquals(7, sArgs[0]);
        assertEquals("com.android.phone", sArgs[1]);
        assertNull(sArgs[2]);
        assertEquals("+15550001", sArgs[3]);
        assertEquals("hello", sArgs[5]);
        assertEquals(Boolean.FALSE, sArgs[8]);

        Method multi = FakeIsmsApi33.class.getMethod("sendMultipartTextForSubscriber",
            int.class, String.class, String.class, String.class, String.class, List.class,
            List.class, List.class, boolean.class, long.class);
        Object[] mArgs = RootSmsHelper.matchMultipartArgs(multi, 7, "com.android.phone", "+15550001", Arrays.asList("a", "b"));
        assertNotNull(mArgs);
        assertEquals(2, ((List<?>) mArgs[5]).size());

        RootSmsHelper.SmsOps fakeOps = new RootSmsHelper.SmsOps() {
            @Override public int myUid() { return RootSmsHelper.UID_RADIO; }
            @Override public String callingPackage() { return "com.android.phone"; }
            @Override public boolean isServiceAvailable() { return true; }
            @Override public List<String> resolvedMethods() { return Collections.singletonList("sendTextForSubscriber(10)"); }
            @Override public RootSmsHelper.SendResult sendSms(int subId, String recipient, List<String> parts) {
                return new RootSmsHelper.SendResult(true, false, parts.size(), parts.size(),
                    "submitted", "", "", "sendTextForSubscriber(10)");
            }
        };

        JSONObject pingResp = RootSmsHelper.handleRequest(new JSONObject().put("op", "ping"), fakeOps);
        assertTrue(pingResp.getBoolean("ok"));
        assertEquals(1001, pingResp.getInt("uid"));

        JSONObject sendReq = new JSONObject()
            .put("op", "send_sms")
            .put("sub_id", 21)
            .put("recipient", "+15550001")
            .put("parts", new JSONArray().put("hi"));
        JSONObject sendResp = RootSmsHelper.handleRequest(sendReq, fakeOps);
        assertTrue(sendResp.getBoolean("accepted"));
        assertEquals("submitted", sendResp.getString("delivery_state"));
        assertEquals(1, sendResp.getInt("parts_submitted"));

        String framed = RootSmsHelper.formatResponseLine(sendResp);
        assertTrue(framed.startsWith(RootSmsHelper.RESPONSE_PREFIX));
        assertTrue(RootSmsHelper.parseResponseLine(framed).getBoolean("accepted"));
    }

    @Test
    public void rootSmsDispatchPreservesOperationIdempotencyAndZeroRetry() throws Exception {
        DeviceVoiceCallArbiter arbiter = new DeviceVoiceCallArbiter();
        PhoneLinkCompanionController ctrl = new PhoneLinkCompanionController(null, arbiter, null);
        // Inject one active SMS-ready subscription via fake Binder status JSON.
        String statusJson = new JSONObject()
            .put("state", "SMS_READY")
            .put("sms_ready", true)
            .put("voice_ready", false)
            .put("subscriptions", new JSONArray().put(new JSONObject()
                .put("sub_id", 20)
                .put("slot_index", 0)
                .put("sub_generation", 1L)
                .put("iccid", "8986010000000004219")
                .put("iccid_valid", true)
                .put("sms_ready", true)
                .put("voice_ready", false)
                .put("slot_esim_busy", false)
                .put("runtime_id", "rt-20")
                .put("runtime_generation", "g1")))
            .toString();

        final class FakeCompanionBinder implements com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion, android.os.IBinder {
            @Override public String getStatusJson() { return statusJson; }
            @Override public void registerCallback(com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback cb) {}
            @Override public void unregisterCallback(com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback cb) {}
            @Override public String sendSmsJson(String req) { throw new AssertionError("Should route via RootSmsDispatcher"); }
            @Override public String reconcileInboundSmsJson(long s, int l) { return "{\"ok\":true}"; }
            @Override public String configureVoiceJson(String c) { return "{\"ok\":true}"; }
            @Override public String prepareVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String dialVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String answerVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String renewVoiceLeaseJson(String c, long seq, int ttl) { return "{\"accepted\":false}"; }
            @Override public String hangupVoiceCallJson(String c, String reason) { return "{\"accepted\":false}"; }
            @Override public String probeVoiceIdleJson(String c) { return "{\"idle\":true}"; }
            @Override public void pushUplinkPcm16k(String c, byte[] p) {}
            @Override public String rejectVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String executeEsimJson(String r) { return "{\"ok\":false}"; }
            @Override public android.os.IBinder asBinder() { return this; }
            @Override public String getInterfaceDescriptor() { return "com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion"; }
            @Override public boolean pingBinder() { return true; }
            @Override public boolean isBinderAlive() { return true; }
            @Override public android.os.IInterface queryLocalInterface(String descriptor) { return this; }
            @Override public void dump(java.io.FileDescriptor fd, String[] args) {}
            @Override public void dumpAsync(java.io.FileDescriptor fd, String[] args) {}
            @Override public boolean transact(int code, android.os.Parcel data, android.os.Parcel reply, int flags) { return false; }
            @Override public void linkToDeath(DeathRecipient recipient, int flags) {}
            @Override public boolean unlinkToDeath(DeathRecipient recipient, int flags) { return true; }
        }
        ctrl.attachBoundBinder(new FakeCompanionBinder());

        AtomicInteger dispatches = new AtomicInteger(0);
        ctrl.setRootSmsDispatcher((line, opId, recipient, parts) -> {
            dispatches.incrementAndGet();
            JSONObject r = new JSONObject();
            try {
                r.put("accepted", true);
                r.put("delivery_state", "submitted");
                r.put("parts_total", parts.size());
                r.put("parts_submitted", parts.size());
            } catch (Exception ignored) {}
            return r;
        });

        JSONObject r1 = ctrl.sendSms("op-root-1", "m1", "8986010000000004219", "+15550001", "hello");
        assertTrue(r1.getBoolean("accepted"));
        assertEquals(1, dispatches.get());

        // Exact repeat with same operationId returns cached outcome WITHOUT re-dispatching paid SMS!
        JSONObject r2 = ctrl.sendSms("op-root-1", "m1", "8986010000000004219", "+15550001", "hello");
        assertTrue(r2.getBoolean("accepted"));
        assertEquals(1, dispatches.get());

        // Reusing operationId with different payload is rejected with conflict!
        JSONObject r3 = ctrl.sendSms("op-root-1", "m2", "8986010000000004219", "+15550001", "different");
        assertFalse(r3.getBoolean("accepted"));
        assertEquals("operation_id_reused", r3.getString("error_code"));
        assertEquals(1, dispatches.get());
    }

    @Test
    public void tinymixPartialEnableRollsBackAndStartupSweepResetsActiveOnControls() {
        List<String> cmds = new ArrayList<>();
        RootCompatManager.ShellExecutor partialFailShell = (argv, stdin, timeout) -> {
            String cmd = String.join(" ", argv);
            cmds.add(cmd);
            if (cmd.contains("MultiMedia2' 1")) {
                return new RootCompatManager.ExecResult(1, "", "mixer control busy");
            }
            if (cmd.endsWith(" -c tinymix")) {
                return new RootCompatManager.ExecResult(0,
                    "1816\tBOOL\t2\tIncall_Music Audio Mixer MultiMedia1     On Off\n"
                        + "1817\tBOOL\t2\tIncall_Music Audio Mixer MultiMedia2     Off Off\n", "");
            }
            return new RootCompatManager.ExecResult(0, "", "");
        };
        RootCompatManager mgr = new RootCompatManager(partialFailShell, () -> "/system/bin/su", 10L, 1);
        RootCompatManager.ActionResult res = mgr.setTinymixIncallControls(Arrays.asList(
            "Incall_Music Audio Mixer MultiMedia1",
            "Incall_Music Audio Mixer MultiMedia2"), true);
        assertFalse(res.ok);
        assertTrue("First enabled control must be rolled back to 0",
            cmds.stream().anyMatch(c -> c.contains("Incall_Music Audio Mixer MultiMedia1' 0")));

        cmds.clear();
        RootCompatManager.ActionResult sweep = mgr.resetAnyActiveTinymixControls(Collections.emptyList());
        assertTrue(sweep.ok);
        assertTrue("Startup sweep must disable allowlisted controls currently On",
            cmds.stream().anyMatch(c -> c.contains("Incall_Music Audio Mixer MultiMedia1' 0")));
    }

    @Test
    public void runtimeBindFailsClosedOnChconAndVerifiesStrictTelephonyTxRouteEdge() {
        List<String> cmds = new ArrayList<>();
        RootCompatManager.ShellExecutor chconFailShell = (argv, stdin, timeout) -> {
            String cmd = String.join(" ", argv);
            cmds.add(cmd);
            if (cmd.contains(" -c id")) return new RootCompatManager.ExecResult(0, "uid=0(root)", "");
            if (cmd.contains("getenforce")) return new RootCompatManager.ExecResult(0, "Enforcing", "");
            if (cmd.contains("cat '/vendor/etc/audio/audio_policy_configuration.xml'")) {
                return new RootCompatManager.ExecResult(0, POLARIS_XML, "");
            }
            if (cmd.contains("chcon --reference=")) {
                return new RootCompatManager.ExecResult(1, "", "chcon: permission denied");
            }
            return new RootCompatManager.ExecResult(0, "", "");
        };
        RootCompatManager mgr = new RootCompatManager(chconFailShell, () -> "/system/bin/su", 10L, 1);
        RootCompatManager.ActionResult res = mgr.applyRuntimeBindAudioPolicy();
        assertFalse("SELinux Enforcing chcon failure must abort before mount/killall", res.ok);
        assertFalse("Must NOT bind mount after chcon failure",
            cmds.stream().anyMatch(c -> c.contains("mount --bind")));
        assertFalse("Must NOT kill audioserver after chcon failure",
            cmds.stream().anyMatch(c -> c.contains("killall audioserver")));

        // Verify strict dumpsys Telephony Tx route-edge parser rejects Speaker-only incall_music and accepts Telephony Tx edge
        String stockPolarisDump = "Output profiles:\n  - output 10 (incall_music)\nRoutes:\n  - Sink: Telephony Tx\n    Sources: voice_tx\n  - Sink: Speaker\n    Sources: primary output, incall_music\n";
        assertFalse(RootCompatManager.verifyTelephonyTxRouteInDump(stockPolarisDump, "incall_music"));
        String patchedPolarisDump = "Output profiles:\n  - output 10 (incall_music)\nRoutes:\n  - Sink: Telephony Tx\n    Sources: voice_tx, incall_music\n";
        assertTrue(RootCompatManager.verifyTelephonyTxRouteInDump(patchedPolarisDump, "incall_music"));
    }

    @Test
    public void rootSmsPersistedJournalSurvivesRestartAndCachesNullUncertainOutcome() throws Exception {
        CompatibilityPreferences.InMemoryStore sharedDisk = new CompatibilityPreferences.InMemoryStore();
        CompatibilityPreferences prefs1 = new CompatibilityPreferences(sharedDisk, "xiaomi/renoir/13", () -> 1000L);

        String statusJson = new JSONObject()
            .put("state", "SMS_READY")
            .put("sms_ready", true)
            .put("subscriptions", new JSONArray().put(new JSONObject()
                .put("sub_id", 20)
                .put("slot_index", 0)
                .put("sub_generation", 1L)
                .put("iccid", "8986010000000004219")
                .put("iccid_valid", true)
                .put("sms_ready", true)
                .put("slot_esim_busy", false)
                .put("runtime_id", "rt-20")
                .put("runtime_generation", "g1")))
            .toString();

        final class StubBinder implements com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion, android.os.IBinder {
            @Override public String getStatusJson() { return statusJson; }
            @Override public void registerCallback(com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback cb) {}
            @Override public void unregisterCallback(com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback cb) {}
            @Override public String sendSmsJson(String req) { return "{\"accepted\":false}"; }
            @Override public String reconcileInboundSmsJson(long s, int l) { return "{\"ok\":true}"; }
            @Override public String configureVoiceJson(String c) { return "{\"ok\":true}"; }
            @Override public String prepareVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String dialVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String answerVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String renewVoiceLeaseJson(String c, long seq, int ttl) { return "{\"accepted\":false}"; }
            @Override public String hangupVoiceCallJson(String c, String reason) { return "{\"accepted\":false}"; }
            @Override public String probeVoiceIdleJson(String c) { return "{\"idle\":true}"; }
            @Override public void pushUplinkPcm16k(String c, byte[] p) {}
            @Override public String rejectVoiceCallJson(String r) { return "{\"accepted\":false}"; }
            @Override public String executeEsimJson(String r) { return "{\"ok\":false}"; }
            @Override public android.os.IBinder asBinder() { return this; }
            @Override public String getInterfaceDescriptor() { return "com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion"; }
            @Override public boolean pingBinder() { return true; }
            @Override public boolean isBinderAlive() { return true; }
            @Override public android.os.IInterface queryLocalInterface(String descriptor) { return this; }
            @Override public void dump(java.io.FileDescriptor fd, String[] args) {}
            @Override public void dumpAsync(java.io.FileDescriptor fd, String[] args) {}
            @Override public boolean transact(int code, android.os.Parcel data, android.os.Parcel reply, int flags) { return false; }
            @Override public void linkToDeath(DeathRecipient recipient, int flags) {}
            @Override public boolean unlinkToDeath(DeathRecipient recipient, int flags) { return true; }
        }

        // Process 1: dispatcher returns null (crash/timeout mid-call) -> must return possibly_dispatched=true & cache!
        PhoneLinkCompanionController ctrl1 = new PhoneLinkCompanionController(null, new DeviceVoiceCallArbiter(), null);
        ctrl1.attachBoundBinder(new StubBinder());
        ctrl1.setRootSmsOpJournal(new PhoneLinkCompanionController.RootSmsOpJournal() {
            @Override public String lookup(String op) { return prefs1.lookupPersistedRootSmsOp(op); }
            @Override public void recordSync(String op, String fp) { prefs1.recordPersistedRootSmsOpSync(op, fp); }
            @Override public void removeSync(String op) { prefs1.removePersistedRootSmsOpSync(op); }
        });
        AtomicInteger calls1 = new AtomicInteger(0);
        ctrl1.setRootSmsDispatcher((line, opId, recipient, parts) -> {
            calls1.incrementAndGet();
            return null;
        });
        JSONObject first = ctrl1.sendSms("op-crash-1", "m1", "8986010000000004219", "+15550001", "hello");
        assertFalse(first.getBoolean("accepted"));
        assertTrue("Null outcome must mark possibly_dispatched=true", first.getBoolean("possibly_dispatched"));
        assertEquals(1, calls1.get());
        // Retry in same process must hit cache without calling dispatcher again
        JSONObject sameProcRetry = ctrl1.sendSms("op-crash-1", "m1", "8986010000000004219", "+15550001", "hello");
        assertTrue(sameProcRetry.getBoolean("possibly_dispatched"));
        assertEquals(1, calls1.get());

        // Process 2 (fresh in-memory controller reading same persisted store after simulated crash):
        CompatibilityPreferences prefs2 = new CompatibilityPreferences(sharedDisk, "xiaomi/renoir/13", () -> 2000L);
        PhoneLinkCompanionController ctrl2 = new PhoneLinkCompanionController(null, new DeviceVoiceCallArbiter(), null);
        ctrl2.attachBoundBinder(new StubBinder());
        ctrl2.setRootSmsOpJournal(new PhoneLinkCompanionController.RootSmsOpJournal() {
            @Override public String lookup(String op) { return prefs2.lookupPersistedRootSmsOp(op); }
            @Override public void recordSync(String op, String fp) { prefs2.recordPersistedRootSmsOpSync(op, fp); }
            @Override public void removeSync(String op) { prefs2.removePersistedRootSmsOpSync(op); }
        });
        AtomicInteger calls2 = new AtomicInteger(0);
        ctrl2.setRootSmsDispatcher((line, opId, recipient, parts) -> {
            calls2.incrementAndGet();
            return new JSONObject();
        });
        JSONObject afterRestart = ctrl2.sendSms("op-crash-1", "m1", "8986010000000004219", "+15550001", "hello");
        assertFalse(afterRestart.getBoolean("accepted"));
        assertTrue(afterRestart.getBoolean("possibly_dispatched"));
        assertEquals("operation_already_attempted_uncertain", afterRestart.getString("error_code"));
        assertEquals("Must NEVER resend paid SMS after restart", 0, calls2.get());
    }
}
