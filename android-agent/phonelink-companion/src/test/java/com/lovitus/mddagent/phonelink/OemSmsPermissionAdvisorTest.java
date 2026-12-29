package com.lovitus.mddagent.phonelink;

import android.provider.Settings;

import org.json.JSONObject;
import org.junit.Test;

import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

import static org.junit.Assert.*;

/**
 * Deterministic JVM unit tests for Task 2 ({@link OemSmsPermissionAdvisor} and
 * {@link CompanionStateMachine} OEM SMS guidance fields).
 */
public class OemSmsPermissionAdvisorTest {

    private static final class FakeProbe implements OemSmsPermissionAdvisor.Probe {
        String manufacturer = "Google";
        String brand = "google";
        final Map<String, String> props = new HashMap<>();
        final Map<String, Integer> strOps = new HashMap<>();
        final Map<Integer, Integer> numOps = new HashMap<>();
        boolean ignoringBattery = true;
        boolean sendSmsRuntimeGranted = true;

        @Override public String manufacturer() { return manufacturer; }
        @Override public String brand() { return brand; }
        @Override public String systemProperty(String key) { return props.getOrDefault(key, ""); }
        @Override public int checkOpStrNoThrow(String opStr) {
            return strOps.getOrDefault(opStr, OemSmsPermissionAdvisor.MODE_ALLOWED);
        }
        @Override public int checkNumericOpNoThrow(int opCode) {
            return numOps.getOrDefault(opCode, OemSmsPermissionAdvisor.MODE_UNKNOWN);
        }
        @Override public boolean isIgnoringBatteryOptimizations() { return ignoringBattery; }
        @Override public boolean isSendSmsRuntimeGranted() { return sendSmsRuntimeGranted; }
    }

    @Test
    public void detectsVendorFamiliesAccurately() {
        assertEquals("miui", OemSmsPermissionAdvisor.detectVendor("Xiaomi", "Redmi", k -> ""));
        assertEquals("miui", OemSmsPermissionAdvisor.detectVendor("POCO", "POCO", k -> ""));
        assertEquals("miui", OemSmsPermissionAdvisor.detectVendor("Generic", "Generic",
            k -> "ro.miui.ui.version.name".equals(k) ? "V14" : ""));
        assertEquals("miui", OemSmsPermissionAdvisor.detectVendor("Generic", "Generic",
            k -> "ro.mi.os.version.name".equals(k) ? "OS1.0" : ""));
        assertEquals("coloros", OemSmsPermissionAdvisor.detectVendor("OnePlus", "OnePlus", k -> ""));
        assertEquals("coloros", OemSmsPermissionAdvisor.detectVendor("OPPO", "realme", k -> ""));
        assertEquals("originos", OemSmsPermissionAdvisor.detectVendor("vivo", "iQOO", k -> ""));
        assertEquals("generic", OemSmsPermissionAdvisor.detectVendor("Google", "google", k -> ""));
    }

    @Test
    public void miui14DefaultsFlagServiceSms10039BackgroundAutostartAndClearOnceGranted() {
        FakeProbe probe = new FakeProbe();
        probe.manufacturer = "Xiaomi";
        probe.brand = "Redmi";
        probe.props.put("ro.miui.ui.version.name", "V14");
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_SEND_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_RUN_ANY_IN_BACKGROUND, OemSmsPermissionAdvisor.MODE_IGNORED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_SERVICE_SMS, OemSmsPermissionAdvisor.MODE_MIUI_ASK);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_AUTOSTART, OemSmsPermissionAdvisor.MODE_IGNORED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_BACKGROUND_POPUP, OemSmsPermissionAdvisor.MODE_IGNORED);
        probe.ignoringBattery = false;

        OemSmsPermissionAdvisor advisor = new OemSmsPermissionAdvisor(probe);
        OemSmsPermissionAdvisor.Advice initial = advisor.inspect();
        assertEquals("miui", initial.oemVendor);
        assertTrue(initial.oemSmsSetupNeeded);
        assertTrue(initial.oemSmsMissingSummary.contains("MIUI service SMS (10039)"));
        assertTrue(initial.oemSmsMissingSummary.contains("background execution"));
        assertTrue(initial.oemSmsMissingSummary.contains("autostart"));
        assertTrue(initial.oemSmsMissingSummary.contains("background pop-up"));
        assertTrue(initial.oemSmsMissingSummary.contains("unrestricted battery"));

        // Also record a runtime sms_sent_ack_timeout while ops are still restricted
        advisor.recordSmsSentAckTimeout();
        assertTrue(advisor.inspect().oemSmsSetupNeeded);

        // Once all MIUI ops + battery optimization are granted, setup warning AND sticky timeout clear cleanly!
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_RUN_ANY_IN_BACKGROUND, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_SERVICE_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_AUTOSTART, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_BACKGROUND_POPUP, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.ignoringBattery = true;

        OemSmsPermissionAdvisor.Advice resolved = advisor.inspect();
        assertEquals("miui", resolved.oemVendor);
        assertFalse("All ops granted must clear MIUI warning and sticky timeout", resolved.oemSmsSetupNeeded);
        assertEquals("", resolved.oemSmsMissingSummary);
    }

    @Test
    public void runtimeTimeoutSignalOnColorOsPersistsUntilSubsequentSmsSentOkAndGenericDoesNotFalseTrigger() {
        FakeProbe colorOs = new FakeProbe();
        colorOs.manufacturer = "OPPO";
        colorOs.brand = "OPPO";
        colorOs.ignoringBattery = true;

        OemSmsPermissionAdvisor advisor = new OemSmsPermissionAdvisor(colorOs);
        assertFalse(advisor.inspect().oemSmsSetupNeeded);

        // Runtime sms_sent_ack_timeout on vendor ROM raises sticky warning even when AppOps look allowed
        advisor.recordSmsSentAckTimeout();
        OemSmsPermissionAdvisor.Advice afterTimeout = advisor.inspect();
        assertEquals("coloros", afterTimeout.oemVendor);
        assertTrue(afterTimeout.oemSmsSetupNeeded);
        assertTrue(afterTimeout.oemSmsMissingSummary.contains("timeout"));

        // Subsequent ACTION_SMS_SENT RESULT_OK clears sticky signal
        advisor.recordSmsSentOk();
        OemSmsPermissionAdvisor.Advice afterOk = advisor.inspect();
        assertFalse(afterOk.oemSmsSetupNeeded);
        assertEquals("", afterOk.oemSmsMissingSummary);

        // Generic AOSP does NOT false-trigger on battery optimization or runtime timeout
        FakeProbe generic = new FakeProbe();
        generic.ignoringBattery = false;
        OemSmsPermissionAdvisor genericAdvisor = new OemSmsPermissionAdvisor(generic);
        genericAdvisor.recordSmsSentAckTimeout();
        OemSmsPermissionAdvisor.Advice genericAdvice = genericAdvisor.inspect();
        assertEquals("generic", genericAdvice.oemVendor);
        assertFalse(genericAdvice.oemSmsSetupNeeded);
        assertEquals("", genericAdvice.oemSmsMissingSummary);
    }

    @Test
    public void stateMachineSnapshotSerializesOemAdviceWithoutBreakingSmsReady() throws Exception {
        CompanionStateMachine sm = new CompanionStateMachine();
        sm.onPrivilegedAttached(new CompanionStateMachine.PrivilegeProbe(true, true, false));
        sm.onTelephonyProbed(Collections.singletonList(new CompanionStateMachine.SimSlotFact(
            1, 0, 1L, "8944110000000005111", false, "+10005550511", "SIM 1", "Carrier", "android-pl-1", "pl-g1")));
        sm.setOemSmsAdvice(new OemSmsPermissionAdvisor.Advice(
            "miui", true, "MIUI service SMS (10039), background execution, autostart"));

        JSONObject json = sm.snapshot().toJson();
        assertTrue("sms_ready must stay true on MIUI", json.getBoolean("sms_ready"));
        assertEquals("miui", json.getString("oem_vendor"));
        assertTrue(json.getBoolean("oem_sms_setup_needed"));
        assertEquals("MIUI service SMS (10039), background execution, autostart",
            json.getString("oem_sms_missing_summary"));
    }

    @Test
    public void settingsIntentSpecsBuildExpectedFallbackChains() {
        String pkg = "com.lovitus.mddagent.phonelink.qa";

        List<OemSmsPermissionAdvisor.SettingsIntentSpec> miui =
            OemSmsPermissionAdvisor.buildSettingsIntentSpecs("miui", pkg);
        assertEquals(3, miui.size());
        assertEquals("miui.intent.action.APP_PERM_EDITOR", miui.get(0).action);
        assertEquals("com.miui.securitycenter", miui.get(0).packageName);
        assertEquals("com.miui.permcenter.permissions.PermissionsEditorActivity", miui.get(0).className);
        assertEquals("extra_pkgname", miui.get(0).extraKey);
        assertEquals(pkg, miui.get(0).extraValue);
        assertEquals("miui.intent.action.APP_PERM_EDITOR", miui.get(1).action);
        assertEquals("", miui.get(1).packageName);
        assertEquals(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, miui.get(2).action);
        assertEquals("package:" + pkg, miui.get(2).dataUri);

        List<OemSmsPermissionAdvisor.SettingsIntentSpec> coloros =
            OemSmsPermissionAdvisor.buildSettingsIntentSpecs("coloros", pkg);
        assertEquals(4, coloros.size());
        assertEquals("com.coloros.safecenter", coloros.get(0).packageName);
        assertEquals(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, coloros.get(3).action);

        List<OemSmsPermissionAdvisor.SettingsIntentSpec> originos =
            OemSmsPermissionAdvisor.buildSettingsIntentSpecs("originos", pkg);
        assertEquals(3, originos.size());
        assertEquals("com.vivo.permissionmanager", originos.get(0).packageName);
        assertEquals(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, originos.get(2).action);

        List<OemSmsPermissionAdvisor.SettingsIntentSpec> generic =
            OemSmsPermissionAdvisor.buildSettingsIntentSpecs("generic", pkg);
        assertEquals(1, generic.size());
        assertEquals(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, generic.get(0).action);
    }

    @Test
    public void missingRuntimeSendSmsPermissionTriggersAdvisorAndClearsWhenGranted() {
        FakeProbe probe = new FakeProbe();
        probe.manufacturer = "Xiaomi";
        probe.brand = "Redmi";
        probe.sendSmsRuntimeGranted = false;
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_SEND_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_RUN_ANY_IN_BACKGROUND, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.ignoringBattery = true;

        OemSmsPermissionAdvisor advisor = new OemSmsPermissionAdvisor(probe);
        OemSmsPermissionAdvisor.Advice denied = advisor.inspect();
        assertTrue(denied.oemSmsSetupNeeded);
        assertTrue(denied.oemSmsMissingSummary.contains("SEND_SMS"));

        probe.sendSmsRuntimeGranted = true;
        OemSmsPermissionAdvisor.Advice granted = advisor.inspect();
        assertFalse(granted.oemSmsSetupNeeded);
        assertEquals("", granted.oemSmsMissingSummary);
    }

    @Test
    public void miui14AppOpsShellFallbackDetectsAskAndIgnoreWhenReflectionReturnsUnknown() {
        FakeProbe probe = new FakeProbe();
        probe.manufacturer = "Xiaomi";
        probe.brand = "Xiaomi";
        probe.props.put("ro.miui.ui.version.name", "V14");
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_SEND_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_RUN_ANY_IN_BACKGROUND, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.ignoringBattery = true;
        // Reflection returns MODE_UNKNOWN for all MIUI numeric ops >= _NUM_OP on Android 13 / MIUI 14.

        final int[] shellCalls = new int[]{0};
        final String[] dumpHolder = new String[]{
            "SEND_SMS: allow\n"
            + "RUN_ANY_IN_BACKGROUND: allow; time=+3d19h59m5s501ms ago\n"
            + "MIUIOP(10008): allow\n"
            + "MIUIOP(10017): ask; rejectTime=+2m ago\n"
            + "MIUIOP(10021): ignore\n"
            + "MIUIOP(10039): ask\n"
        };

        OemSmsPermissionAdvisor advisor = new OemSmsPermissionAdvisor(probe, () -> {
            shellCalls[0]++;
            return dumpHolder[0];
        });

        OemSmsPermissionAdvisor.Advice initial = advisor.inspect();
        assertEquals("miui", initial.oemVendor);
        assertTrue("Must detect MIUIOP ask/ignore via shell fallback", initial.oemSmsSetupNeeded);
        assertTrue(initial.oemSmsMissingSummary.contains("MIUI service SMS (10039)"));
        assertTrue(initial.oemSmsMissingSummary.contains("MIUI SMS (10017)"));
        assertTrue(initial.oemSmsMissingSummary.contains("background pop-up"));
        assertFalse(initial.oemSmsMissingSummary.contains("autostart"));
        assertEquals("Shell dump must execute at most once per inspect() pass", 1, shellCalls[0]);

        // After user or Root AppOps allows all MIUI ops, warning clears immediately on next inspect().
        dumpHolder[0] =
            "MIUIOP(10008): allow\n"
            + "MIUIOP(10017): allow\n"
            + "MIUIOP(10021): allow\n"
            + "MIUIOP(10039): allow\n";
        OemSmsPermissionAdvisor.Advice cleared = advisor.inspect();
        assertFalse("Clearing MIUIOPs to allow must clear warning", cleared.oemSmsSetupNeeded);
        assertEquals("", cleared.oemSmsMissingSummary);
        assertEquals(2, shellCalls[0]);
    }

    @Test
    public void parseNumericOpFromAppOpsDumpHandlesModesAndAvoidsPrefixCollisions() {
        String dump =
            "MIUIOP(1001): allow\n"
            + "  MIUIOP(10017): ask; time=+1m ago\n"
            + "OP(10021): ignore\n"
            + "MIUIOP(10039): errored\n"
            + "MIUIOP(10022): foreground\n"
            + "MIUIOP(10008): default\n";
        assertEquals(OemSmsPermissionAdvisor.MODE_ALLOWED,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump(dump, 1001));
        assertEquals(OemSmsPermissionAdvisor.MODE_MIUI_ASK,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump(dump, 10017));
        assertEquals(OemSmsPermissionAdvisor.MODE_IGNORED,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump(dump, 10021));
        assertEquals(OemSmsPermissionAdvisor.MODE_ERRORED,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump(dump, 10039));
        assertEquals(OemSmsPermissionAdvisor.MODE_FOREGROUND,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump(dump, 10022));
        assertEquals(OemSmsPermissionAdvisor.MODE_DEFAULT,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump(dump, 10008));
        assertEquals(OemSmsPermissionAdvisor.MODE_UNKNOWN,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump(dump, 10099));
        assertEquals(OemSmsPermissionAdvisor.MODE_UNKNOWN,
            OemSmsPermissionAdvisor.parseNumericOpFromAppOpsDump("", 10017));
    }

    @Test
    public void miui14AppOpsShellOverridesFalseAllowedFromReflection() {
        // Real MIUI 14 (Android 13) behavior: IAppOpsService.checkOperation(10017/10039/10021)
        // returns 0 (MODE_ALLOWED) even while cmd appops get reports ask/ignore.
        FakeProbe probe = new FakeProbe();
        probe.manufacturer = "Xiaomi";
        probe.brand = "Xiaomi";
        probe.props.put("ro.miui.ui.version.name", "V14");
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_SEND_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.strOps.put(OemSmsPermissionAdvisor.OPSTR_RUN_ANY_IN_BACKGROUND, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_AUTOSTART, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_BACKGROUND_POPUP, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.numOps.put(OemSmsPermissionAdvisor.OP_MIUI_SERVICE_SMS, OemSmsPermissionAdvisor.MODE_ALLOWED);
        probe.ignoringBattery = true;

        final int[] shellCalls = new int[]{0};
        String dump =
            "MIUIOP(10008): allow\n"
            + "MIUIOP(10017): ask\n"
            + "MIUIOP(10021): ignore\n"
            + "MIUIOP(10039): ask\n";

        OemSmsPermissionAdvisor advisor = new OemSmsPermissionAdvisor(probe, () -> {
            shellCalls[0]++;
            return dump;
        });

        OemSmsPermissionAdvisor.Advice advice = advisor.inspect();
        assertEquals("miui", advice.oemVendor);
        assertTrue("Authoritative cmd appops get must override false MODE_ALLOWED from checkOpNoThrow",
            advice.oemSmsSetupNeeded);
        assertTrue(advice.oemSmsMissingSummary.contains("MIUI service SMS (10039)"));
        assertTrue(advice.oemSmsMissingSummary.contains("MIUI SMS (10017)"));
        assertTrue(advice.oemSmsMissingSummary.contains("background pop-up"));
        assertEquals(1, shellCalls[0]);
    }
}
