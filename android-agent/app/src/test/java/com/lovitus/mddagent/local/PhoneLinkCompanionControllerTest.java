package com.lovitus.mddagent.local;

import android.os.IBinder;
import android.os.IInterface;
import android.os.Parcel;
import android.provider.Settings;

import com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback;
import com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.FileDescriptor;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

/**
 * Deterministic JVM unit tests for {@link PhoneLinkCompanionController} OEM SMS advice parsing
 * and vendor settings deep-link fallback intent chains.
 */
public class PhoneLinkCompanionControllerTest {

    private static final class StubCompanionBinder implements IMddPhoneLinkCompanion, IBinder {
        final AtomicReference<String> statusJson = new AtomicReference<>("{}");

        @Override public String getStatusJson() { return statusJson.get(); }
        @Override public void registerCallback(IMddPhoneLinkCallback callback) {}
        @Override public void unregisterCallback(IMddPhoneLinkCallback callback) {}
        @Override public String sendSmsJson(String requestJson) { return "{\"accepted\":false}"; }
        @Override public String reconcileInboundSmsJson(long sinceTimestampMs, int limit) { return "{\"ok\":true,\"messages\":[]}"; }
        @Override public String configureVoiceJson(String configJson) { return "{\"ok\":true}"; }
        @Override public String prepareVoiceCallJson(String requestJson) { return "{\"accepted\":false}"; }
        @Override public String dialVoiceCallJson(String requestJson) { return "{\"accepted\":false}"; }
        @Override public String answerVoiceCallJson(String requestJson) { return "{\"accepted\":false}"; }
        @Override public String rejectVoiceCallJson(String requestJson) { return "{\"accepted\":false}"; }
        @Override public String renewVoiceLeaseJson(String callId, long renewalSeq, int leaseTtlSeconds) { return "{\"accepted\":false}"; }
        @Override public String hangupVoiceCallJson(String callId, String reason) { return "{\"accepted\":false}"; }
        @Override public String probeVoiceIdleJson(String callId) { return "{\"idle\":true}"; }
        @Override public void pushUplinkPcm16k(String callId, byte[] pcm640) {}
        @Override public String executeEsimJson(String requestJson) { return "{\"ok\":false}"; }
        @Override public IBinder asBinder() { return this; }
        @Override public String getInterfaceDescriptor() { return "com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion"; }
        @Override public boolean pingBinder() { return true; }
        @Override public boolean isBinderAlive() { return true; }
        @Override public IInterface queryLocalInterface(String descriptor) { return this; }
        @Override public void dump(FileDescriptor fd, String[] args) {}
        @Override public void dumpAsync(FileDescriptor fd, String[] args) {}
        @Override public boolean transact(int code, Parcel data, Parcel reply, int flags) { return false; }
        @Override public void linkToDeath(DeathRecipient recipient, int flags) {}
        @Override public boolean unlinkToDeath(DeathRecipient recipient, int flags) { return true; }
    }

    @Test
    public void parsesOemSmsAdviceFromStatusJsonAndClearsWhenNotInstalled() throws Exception {
        PhoneLinkCompanionController ctrl = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        AtomicInteger changeCount = new AtomicInteger();
        ctrl.setListener(new PhoneLinkCompanionController.Listener() {
            @Override public void onCompanionChanged() { changeCount.incrementAndGet(); }
            @Override public void onInboundSmsEnqueued(PhoneLinkSmsDeduplicator.DedupeResult result) {}
            @Override public void onVoiceEvent(JSONObject event) {}
            @Override public void onDownlinkPcm8k(String callId, byte[] pcm320) {}
        });

        assertEquals("generic", ctrl.oemVendor());
        assertFalse(ctrl.isOemSmsSetupNeeded());
        assertEquals("", ctrl.oemSmsMissingSummary());

        StubCompanionBinder binder = new StubCompanionBinder();
        binder.statusJson.set(new JSONObject()
            .put("state", "SMS_READY")
            .put("sms_ready", true)
            .put("voice_ready", false)
            .put("oem_vendor", "miui")
            .put("oem_sms_setup_needed", true)
            .put("oem_sms_missing_summary", "MIUI service SMS (10039), background execution, autostart")
            .put("subscriptions", new JSONArray())
            .toString());

        ctrl.attachBoundBinder(binder);
        assertEquals(PhoneLinkCompanionController.State.SMS_READY, ctrl.state());
        assertTrue(ctrl.isSmsReady());
        assertEquals("miui", ctrl.oemVendor());
        assertTrue(ctrl.isOemSmsSetupNeeded());
        assertEquals("MIUI service SMS (10039), background execution, autostart", ctrl.oemSmsMissingSummary());
        assertTrue(changeCount.get() >= 1);

        // Subsequent refresh after user grants permissions clears oemSmsSetupNeeded while keeping vendor
        binder.statusJson.set(new JSONObject()
            .put("state", "SMS_READY")
            .put("sms_ready", true)
            .put("oem_vendor", "miui")
            .put("oem_sms_setup_needed", false)
            .put("oem_sms_missing_summary", "")
            .put("subscriptions", new JSONArray())
            .toString());
        ctrl.refreshStatus();
        assertEquals("miui", ctrl.oemVendor());
        assertFalse(ctrl.isOemSmsSetupNeeded());
        assertEquals("", ctrl.oemSmsMissingSummary());

        // Uninstall / NOT_INSTALLED resets OEM fields cleanly
        ctrl.setPackageVerifierForTest(ctx -> "");
        assertFalse(ctrl.probeAndBind());
        assertEquals(PhoneLinkCompanionController.State.NOT_INSTALLED, ctrl.state());
        assertEquals("generic", ctrl.oemVendor());
        assertFalse(ctrl.isOemSmsSetupNeeded());
        assertEquals("", ctrl.oemSmsMissingSummary());
    }

    @Test
    public void buildsExpectedOemSmsSettingsFallbackIntentChains() {
        List<PhoneLinkCompanionController.OemSettingsIntentSpec> miui =
            PhoneLinkCompanionController.buildOemSmsSettingsIntentSpecs(
                "miui", PhoneLinkCompanionController.COMPANION_PKG_DEBUG);
        assertEquals(3, miui.size());
        assertEquals("miui.intent.action.APP_PERM_EDITOR", miui.get(0).action);
        assertEquals("com.miui.securitycenter", miui.get(0).packageName);
        assertEquals("com.miui.permcenter.permissions.PermissionsEditorActivity", miui.get(0).className);
        assertEquals("extra_pkgname", miui.get(0).extraKey);
        assertEquals(PhoneLinkCompanionController.COMPANION_PKG_DEBUG, miui.get(0).extraValue);
        assertEquals("miui.intent.action.APP_PERM_EDITOR", miui.get(1).action);
        assertEquals("", miui.get(1).packageName);
        assertEquals(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, miui.get(2).action);
        assertEquals("package:" + PhoneLinkCompanionController.COMPANION_PKG_DEBUG, miui.get(2).dataUri);

        List<PhoneLinkCompanionController.OemSettingsIntentSpec> coloros =
            PhoneLinkCompanionController.buildOemSmsSettingsIntentSpecs("coloros", "");
        assertEquals(4, coloros.size());
        assertEquals("com.coloros.safecenter", coloros.get(0).packageName);
        assertEquals(PhoneLinkCompanionController.COMPANION_PKG_RELEASE, coloros.get(0).extraValue);
        assertEquals("package:" + PhoneLinkCompanionController.COMPANION_PKG_RELEASE, coloros.get(3).dataUri);

        List<PhoneLinkCompanionController.OemSettingsIntentSpec> originos =
            PhoneLinkCompanionController.buildOemSmsSettingsIntentSpecs(
                "originos", PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        assertEquals(3, originos.size());
        assertEquals("com.vivo.permissionmanager", originos.get(0).packageName);
        assertEquals(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, originos.get(2).action);

        List<PhoneLinkCompanionController.OemSettingsIntentSpec> generic =
            PhoneLinkCompanionController.buildOemSmsSettingsIntentSpecs(
                "generic", PhoneLinkCompanionController.COMPANION_PKG_RELEASE);
        assertEquals(1, generic.size());
        assertEquals(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, generic.get(0).action);
        assertEquals("package:" + PhoneLinkCompanionController.COMPANION_PKG_RELEASE, generic.get(0).dataUri);
    }

    @Test
    public void preExistingOemSmsTimeoutOnAttachDoesNotFireFalseResetButLiveTransitionDoes() throws Exception {
        PhoneLinkCompanionController ctrl = new PhoneLinkCompanionController(
            null, new DeviceVoiceCallArbiter(), LocalInboundSmsOutboxStore.inMemory());
        AtomicInteger timeoutEvents = new AtomicInteger();
        ctrl.setListener(new PhoneLinkCompanionController.Listener() {
            @Override public void onCompanionChanged() {}
            @Override public void onInboundSmsEnqueued(PhoneLinkSmsDeduplicator.DedupeResult result) {}
            @Override public void onVoiceEvent(JSONObject event) {}
            @Override public void onDownlinkPcm8k(String callId, byte[] pcm320) {}
            @Override public void onOemSmsTimeoutObserved() { timeoutEvents.incrementAndGet(); }
        });

        StubCompanionBinder binder = new StubCompanionBinder();
        // Simulate process restart rebinding to a :privileged companion that already carries
        // a historical "SMS send timeout" string from BEFORE the user switched strategies & marked verified.
        binder.statusJson.set(new JSONObject()
            .put("state", "SMS_READY")
            .put("sms_ready", true)
            .put("oem_vendor", "miui")
            .put("oem_sms_setup_needed", true)
            .put("oem_sms_missing_summary", "SMS send timeout (possible OEM security prompt)")
            .put("subscriptions", new JSONArray())
            .toString());

        ctrl.attachBoundBinder(binder);
        assertEquals("Initial baseline attach with stale timeout must NOT wipe sms_verified",
            0, timeoutEvents.get());

        // Clearing timeout then experiencing a NEW live timeout MUST fire onOemSmsTimeoutObserved() once.
        binder.statusJson.set(new JSONObject()
            .put("state", "SMS_READY")
            .put("sms_ready", true)
            .put("oem_vendor", "miui")
            .put("oem_sms_setup_needed", false)
            .put("oem_sms_missing_summary", "")
            .put("subscriptions", new JSONArray())
            .toString());
        ctrl.refreshStatus();
        assertEquals(0, timeoutEvents.get());

        binder.statusJson.set(new JSONObject()
            .put("state", "SMS_READY")
            .put("sms_ready", true)
            .put("oem_vendor", "miui")
            .put("oem_sms_setup_needed", true)
            .put("oem_sms_missing_summary", "SMS send timeout (possible OEM security prompt)")
            .put("subscriptions", new JSONArray())
            .toString());
        ctrl.refreshStatus();
        assertEquals("Live false->true timeout transition after baseline must notify listener",
            1, timeoutEvents.get());

        // Repeated status polls while timeout remains set must NOT re-fire.
        ctrl.refreshStatus();
        assertEquals(1, timeoutEvents.get());
    }
}
