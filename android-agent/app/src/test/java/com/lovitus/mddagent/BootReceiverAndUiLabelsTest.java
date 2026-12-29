package com.lovitus.mddagent;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.*;

public class BootReceiverAndUiLabelsTest {

    // --- BootReceiver decision matrix ---

    @Test
    public void decideBootActionMatrixCoversLockedGatewayLocalPausedAndEmpty() throws Exception {
        JSONObject gwAvailable = Json.obj("available", true, "token", "session-tok-1");
        JSONObject gwBlankToken = Json.obj("available", true, "token", "   ");
        JSONObject gwPaused = Json.obj("available", false, "token", "session-tok-1");
        JSONObject emptyCfg = new JSONObject();

        // Locked direct-boot must NEVER start service even when both gateway and local want restore.
        assertNull(BootReceiver.decideBootAction(false, gwAvailable, true, true));
        assertNull(BootReceiver.decideBootAction(false, gwPaused, true, true));

        // Gateway-only without USB reader -> RESTORE (uses REMOTE_MESSAGING FGS type).
        assertEquals(AgentService.RESTORE,
            BootReceiver.decideBootAction(true, gwAvailable, false, false));

        // Both Gateway and Local active -> Gateway RESTORE starts service (which also syncs USB).
        assertEquals(AgentService.RESTORE,
            BootReceiver.decideBootAction(true, gwAvailable, true, true));

        // Gateway available but missing/blank token -> falls through to local or null.
        assertNull(BootReceiver.decideBootAction(true, gwBlankToken, false, false));
        assertEquals(AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE,
            BootReceiver.decideBootAction(true, gwBlankToken, true, true));

        // Local-only with permitted USB CCID reader -> ACTION_LOCAL_VOWIFI_KEEPALIVE.
        assertEquals(AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE,
            BootReceiver.decideBootAction(true, null, true, true));
        assertEquals(AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE,
            BootReceiver.decideBootAction(true, emptyCfg, true, true));
        assertEquals(AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE,
            BootReceiver.decideBootAction(true, gwPaused, true, true));

        // Local desired WITHOUT permitted USB CCID reader -> null.
        assertNull(BootReceiver.decideBootAction(true, null, true, false));
        assertNull(BootReceiver.decideBootAction(true, gwPaused, true, false));

        // Paused & empty -> null.
        assertNull(BootReceiver.decideBootAction(true, gwPaused, false, false));
        assertNull(BootReceiver.decideBootAction(true, emptyCfg, false, false));
        assertNull(BootReceiver.decideBootAction(true, null, false, false));
    }

    @Test
    public void readLocalDesiredRegisteredParsesStrictBooleanSafely() throws Exception {
        File tmpDir = Files.createTempDirectory("mdd-boot-session-test").toFile();
        File sessionFile = new File(tmpDir, "local-vowifi-session-v1.json");
        try {
            assertFalse(BootReceiver.readLocalDesiredRegistered(null));
            assertFalse(BootReceiver.readLocalDesiredRegistered(sessionFile));

            Files.write(sessionFile.toPath(), "{\"desired_registered\":true}".getBytes(StandardCharsets.UTF_8));
            assertTrue(BootReceiver.readLocalDesiredRegistered(sessionFile));

            Files.write(sessionFile.toPath(), "{\"desired_registered\":false}".getBytes(StandardCharsets.UTF_8));
            assertFalse(BootReceiver.readLocalDesiredRegistered(sessionFile));

            Files.write(sessionFile.toPath(), "{\"desired_registered\":\"true\"}".getBytes(StandardCharsets.UTF_8));
            assertFalse(BootReceiver.readLocalDesiredRegistered(sessionFile));

            Files.write(sessionFile.toPath(), "{not-json".getBytes(StandardCharsets.UTF_8));
            assertFalse(BootReceiver.readLocalDesiredRegistered(sessionFile));
        } finally {
            //noinspection ResultOfMethodCallIgnored
            sessionFile.delete();
            //noinspection ResultOfMethodCallIgnored
            tmpDir.delete();
        }
    }

    @Test
    public void resolveBootActionWithRetryHandlesDelayedUsbEnumerationAndNeverStartsWithoutPermittedCcid() {
        JSONObject gwAvailable = Json.obj("available", true, "token", "session-tok-1");
        JSONObject gwPaused = Json.obj("available", false, "token", "session-tok-1");

        // 1. Gateway RESTORE returns immediately without polling USB or sleeping.
        AtomicInteger usbPolls = new AtomicInteger();
        List<Long> sleeps = new ArrayList<>();
        assertEquals(AgentService.RESTORE, BootReceiver.resolveBootActionWithRetry(
            true, gwAvailable, true,
            () -> { usbPolls.incrementAndGet(); return false; },
            sleeps::add));
        assertEquals(0, usbPolls.get());
        assertTrue(sleeps.isEmpty());

        // 2. Offline local-only: USB absent on check 0 & 1, settles permitted on final retry (attempt 2) -> starts keepalive!
        usbPolls.set(0);
        sleeps.clear();
        assertEquals(AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE, BootReceiver.resolveBootActionWithRetry(
            true, gwPaused, true,
            () -> usbPolls.incrementAndGet() >= 3,
            sleeps::add));
        assertEquals(3, usbPolls.get());
        assertEquals(BootReceiver.LOCAL_USB_RECHECK_RETRIES, sleeps.size());
        for (Long delay : sleeps) {
            assertEquals(Long.valueOf(BootReceiver.LOCAL_USB_RECHECK_DELAY_MS), delay);
        }

        // 3. Offline local-only: USB settles on retry 1 -> stops retrying early after 1 sleep.
        usbPolls.set(0);
        sleeps.clear();
        assertEquals(AgentService.ACTION_LOCAL_VOWIFI_KEEPALIVE, BootReceiver.resolveBootActionWithRetry(
            true, null, true,
            () -> usbPolls.incrementAndGet() >= 2,
            sleeps::add));
        assertEquals(2, usbPolls.get());
        assertEquals(1, sleeps.size());

        // 4. Offline local-only: USB never appears/permitted -> stays silent (returns null) after bounded retries.
        usbPolls.set(0);
        sleeps.clear();
        assertNull(BootReceiver.resolveBootActionWithRetry(
            true, gwPaused, true,
            () -> { usbPolls.incrementAndGet(); return false; },
            sleeps::add));
        assertEquals(BootReceiver.LOCAL_USB_RECHECK_RETRIES + 1, usbPolls.get());
        assertEquals(BootReceiver.LOCAL_USB_RECHECK_RETRIES, sleeps.size());

        // 5. Locked direct-boot or localDesired=false -> returns null with 0 polls and 0 sleeps.
        usbPolls.set(0);
        sleeps.clear();
        assertNull(BootReceiver.resolveBootActionWithRetry(
            false, gwPaused, true,
            () -> { usbPolls.incrementAndGet(); return true; },
            sleeps::add));
        assertNull(BootReceiver.resolveBootActionWithRetry(
            true, gwPaused, false,
            () -> { usbPolls.incrementAndGet(); return true; },
            sleeps::add));
        assertEquals(0, usbPolls.get());
        assertTrue(sleeps.isEmpty());
    }

    // --- UiLabels helpers ---

    private static JSONObject op(boolean ready, String... factCodes) throws Exception {
        JSONArray facts = new JSONArray();
        for (String code : factCodes) {
            facts.put(Json.obj("code", code));
        }
        return Json.obj("ready", ready, "facts", facts);
    }

    private static JSONObject detachedLine(String id, boolean enabled) throws Exception {
        return Json.obj(
            "id", id,
            "name", "Detached " + id,
            "enabled", enabled,
            "operations", Json.obj(
                "vowifi_call", op(false, "vowifi_disabled", "card_not_present"),
                "cellular_call", op(false, "agent_target_not_found", "hardware_not_found", "card_not_present"),
                "vowifi_sms", op(false, "card_not_present"),
                "cellular_sms", op(false, "hardware_not_found")
            )
        );
    }

    private static JSONObject pcscReaderLine(String id, boolean wifiReady) throws Exception {
        return Json.obj(
            "id", id,
            "name", "Reader " + id,
            "enabled", true,
            "operations", Json.obj(
                "vowifi_call", wifiReady ? op(true, "card_route_current") : op(false, "card_route_current", "registering"),
                "cellular_call", op(false, "agent_connected", "hardware_ready", "card_present", "cellular_voice_unavailable"),
                "vowifi_sms", wifiReady ? op(true, "card_route_current") : op(false, "card_route_current", "registering"),
                "cellular_sms", op(false, "agent_connected", "hardware_ready", "card_present", "cellular_sms_unavailable")
            )
        );
    }

    @Test
    public void isDetachedOfflineLineDetectsAbsentCardsAndProtectsActiveOrLocalLines() throws Exception {
        assertFalse(UiLabels.isDetachedOfflineLine(null));
        assertFalse(UiLabels.isDetachedOfflineLine(Json.obj("id", "empty", "enabled", true)));
        assertFalse(UiLabels.isDetachedOfflineLine(Json.obj("id", "empty-ops", "enabled", true, "operations", new JSONObject())));

        // Detached remote line -> true
        JSONObject detached = detachedLine("line-off", true);
        assertTrue(UiLabels.isDetachedOfflineLine(detached));
        assertTrue(UiLabels.isDetachedOfflineLine(detachedLine("line-off-dis", false)));

        // Local synthetic line -> never detached remote offline
        JSONObject localDetached = new JSONObject(detached.toString()).put("is_local", true);
        assertFalse(UiLabels.isDetachedOfflineLine(localDetached));

        // Active or incoming call -> never detached offline
        assertFalse(UiLabels.isDetachedOfflineLine(
            new JSONObject(detached.toString()).put("active", Json.obj("call_id", "c-1"))));
        assertFalse(UiLabels.isDetachedOfflineLine(
            new JSONObject(detached.toString()).put("incoming", Json.obj("call_id", "inc-1"))));
        assertFalse(UiLabels.isDetachedOfflineLine(
            new JSONObject(detached.toString()).put("cellular_incoming", Json.obj("incoming_event_id", "cev-1", "actionable", true))));

        // Attached line with failure (no detached fact codes) -> false
        assertFalse(UiLabels.isDetachedOfflineLine(pcscReaderLine("line-reader", false)));
        assertFalse(UiLabels.isDetachedOfflineLine(pcscReaderLine("line-reader-ok", true)));
    }

    @Test
    public void isCellularNotApplicableSeparatesLocalAndPcscReadersFromCellularModems() throws Exception {
        assertFalse(UiLabels.isCellularNotApplicable(null));

        // Local synthetic reader -> always cellular not applicable
        assertTrue(UiLabels.isCellularNotApplicable(Json.obj("id", "local-1", "is_local", true, "enabled", true)));

        // Explicit cellular_not_applicable fact on call or sms
        JSONObject explicitCall = Json.obj("id", "l1", "enabled", true, "operations", Json.obj(
            "cellular_call", op(false, "cellular_not_applicable")));
        JSONObject explicitSms = Json.obj("id", "l2", "enabled", true, "operations", Json.obj(
            "cellular_sms", op(false, "cellular_not_applicable")));
        assertTrue(UiLabels.isCellularNotApplicable(explicitCall));
        assertTrue(UiLabels.isCellularNotApplicable(explicitSms));

        // PC/SC reader-only line (VoWiFi ready or card_route_current + hardware_ready + cellular_voice_unavailable)
        assertTrue(UiLabels.isCellularNotApplicable(pcscReaderLine("reader-ready", true)));
        assertTrue(UiLabels.isCellularNotApplicable(pcscReaderLine("reader-connecting", false)));

        // Real cellular modem with cellular_sms ready (voice unavailable) -> cellular IS applicable
        JSONObject modemSmsOnly = Json.obj("id", "modem-1", "enabled", true, "operations", Json.obj(
            "vowifi_call", op(true, "card_route_current"),
            "cellular_call", op(false, "hardware_ready", "cellular_voice_unavailable"),
            "cellular_sms", op(true, "hardware_ready", "smsc_ready")
        ));
        assertFalse(UiLabels.isCellularNotApplicable(modemSmsOnly));

        // Real cellular modem with cellular_data_guarded or pin_not_required -> cellular IS applicable
        JSONObject modemDataCapable = Json.obj("id", "modem-2", "enabled", true, "operations", Json.obj(
            "vowifi_call", op(true, "card_route_current"),
            "cellular_call", op(false, "hardware_ready", "pin_not_required", "cellular_voice_unavailable"),
            "cellular_data", op(true, "cellular_data_guarded")
        ));
        assertFalse(UiLabels.isCellularNotApplicable(modemDataCapable));

        // Detached line has hardware_not_found (not hardware_ready) -> false
        assertFalse(UiLabels.isCellularNotApplicable(detachedLine("detached-1", true)));
    }

    @Test
    public void routeStateDistinguishesOfflineDisabledConnectingUnknownBusyAndUnavailable() throws Exception {
        // Preserved CommunicationUxTest behaviors
        JSONObject readyLine = Json.obj("id", "l-ok", "enabled", true, "operations", Json.obj(
            "vowifi_call", Json.obj("ready", true),
            "cellular_call", Json.obj("ready", false),
            "vowifi_sms", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "registering"))),
            "cellular_sms", new JSONObject()
        ));
        assertEquals(R.string.route_offline, UiLabels.routeState(readyLine, "vowifi", false, false));
        assertEquals(R.string.route_ready, UiLabels.routeState(readyLine, "vowifi", false, true));
        assertEquals(R.string.route_unavailable, UiLabels.routeState(readyLine, "cellular", false, true));
        assertEquals(R.string.route_connecting, UiLabels.routeState(readyLine, "vowifi", true, true));
        assertEquals(R.string.route_unknown, UiLabels.routeState(readyLine, "cellular", true, true));

        JSONObject disabledLine = Json.obj("id", "l-dis", "enabled", false,
            "operations", Json.obj("vowifi_call", Json.obj("ready", true)));
        assertEquals(R.string.route_disabled, UiLabels.routeState(disabledLine, "vowifi", false, true));

        JSONObject vowifiDisabled = Json.obj("id", "l-vd", "enabled", true, "operations", Json.obj(
            "vowifi_call", op(false, "vowifi_disabled"),
            "vowifi_sms", op(false, "runtime_intent_uninitialized")
        ));
        assertEquals(R.string.route_disabled, UiLabels.routeState(vowifiDisabled, "vowifi", false, true));
        assertEquals(R.string.route_disabled, UiLabels.routeState(vowifiDisabled, "vowifi", true, true));

        JSONObject busyLine = Json.obj("id", "l-busy", "enabled", true,
            "active", Json.obj("call_id", "call-active-1"),
            "operations", Json.obj("vowifi_call", Json.obj("ready", true)));
        assertEquals(R.string.route_busy, UiLabels.routeState(busyLine, "vowifi", false, true));

        // New cellular_not_applicable / is_local -> route_disabled
        JSONObject localLine = Json.obj("id", "local-sim", "is_local", true, "enabled", true,
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", true),
                "cellular_call", op(false, "cellular_not_applicable")));
        assertEquals(R.string.route_disabled, UiLabels.routeState(localLine, "cellular", false, true));
        assertEquals(R.string.route_disabled, UiLabels.routeState(localLine, "cellular", true, true));

        JSONObject remoteCellNA = Json.obj("id", "r-na", "enabled", true,
            "operations", Json.obj("cellular_call", op(false, "cellular_not_applicable")));
        assertEquals(R.string.route_disabled, UiLabels.routeState(remoteCellNA, "cellular", false, true));

        // Detached facts -> route_offline (NOT route_unavailable)
        JSONObject detached = detachedLine("l-det", true);
        assertEquals(R.string.route_offline, UiLabels.routeState(detached, "vowifi", false, true));
        assertEquals(R.string.route_offline, UiLabels.routeState(detached, "cellular", false, true));
        assertEquals(R.string.route_offline, UiLabels.routeState(detached, "vowifi", true, true));
        assertEquals(R.string.route_offline, UiLabels.routeState(detached, "cellular", true, true));
    }

    @Test
    public void countRemoteLineReadinessExcludesDetachedAndDisabledFromAttachedDenominator() throws Exception {
        assertArrayEquals(new int[]{0, 0, 0}, UiLabels.countRemoteLineReadiness(null, true));
        assertArrayEquals(new int[]{0, 0, 0}, UiLabels.countRemoteLineReadiness(new JSONArray(), true));

        JSONObject smsOnlyReady = Json.obj("id", "l-sms", "enabled", true, "operations", Json.obj(
            "vowifi_call", op(false, "card_route_current", "ims_voice_unavailable"),
            "cellular_call", op(false, "hardware_ready", "cellular_voice_unavailable"),
            "vowifi_sms", op(true, "card_route_current"),
            "cellular_sms", op(false, "hardware_ready", "cellular_sms_unavailable")
        ));
        JSONObject disabledAttached = Json.obj("id", "l-dis", "enabled", false, "operations", Json.obj(
            "vowifi_call", op(false, "line_disabled")
        ));

        JSONArray lines = new JSONArray()
            .put(pcscReaderLine("l-ready", true))       // ready + attached
            .put(smsOnlyReady)                          // ready (sms) + attached
            .put(pcscReaderLine("l-conn", false))       // not ready + attached
            .put(detachedLine("l-detached", true))      // detached offline -> excluded from attached
            .put(disabledAttached);                     // disabled -> excluded from attached

        assertArrayEquals(new int[]{2, 3, 5}, UiLabels.countRemoteLineReadiness(lines, true));
        assertArrayEquals(new int[]{0, 3, 5}, UiLabels.countRemoteLineReadiness(lines, false));
    }

    @Test
    public void messageEventLabelResRecognizesHostedDeliveryStateFallback() throws Exception {
        // Hosted submitted SMS from Core carries empty state + delivery_state:"submitted"
        // and MUST map to message_submitted (never message_delivery_unknown!).
        assertEquals(R.string.message_submitted, UiLabels.messageEventLabelRes(
            Json.obj("kind", "submitted", "state", "", "delivery_state", "submitted", "part", 1)));
        assertEquals(R.string.message_delivered, UiLabels.messageEventLabelRes(
            Json.obj("kind", "delivery", "state", "", "delivery_state", "delivered", "part", 1)));
        assertEquals(R.string.message_failed, UiLabels.messageEventLabelRes(
            Json.obj("kind", "delivery", "state", "failed", "delivery_state", "failed", "part", 1)));
        assertEquals(R.string.message_delivery_pending, UiLabels.messageEventLabelRes(
            Json.obj("kind", "submitted", "state", "", "delivery_state", "pending")));
        assertEquals(R.string.message_delivery_unknown, UiLabels.messageEventLabelRes(
            Json.obj("kind", "delivery", "state", "", "delivery_state", "unknown")));
        assertEquals(R.string.message_received, UiLabels.messageEventLabelRes(
            Json.obj("kind", "received", "state", "")));
    }
}
