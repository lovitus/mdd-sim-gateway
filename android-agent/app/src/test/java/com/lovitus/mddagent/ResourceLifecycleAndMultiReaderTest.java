package com.lovitus.mddagent;

import com.lovitus.mddagent.usb.UsbPreferences;
import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.util.Map;

import static org.junit.Assert.*;

public class ResourceLifecycleAndMultiReaderTest {

    @Test
    public void identicalOtgReadersGetDistinctRuntimeKeysWhileSharingModelPreferencesWithoutPersistingDevBusPaths() {
        // Two identical 2ce3:9563 readers plugged into an OTG hub with empty serials.
        String keyA = UsbPreferences.resolveRuntimeReaderKey(0x2ce3, 0x9563, 1001, "/dev/bus/usb/001/003", "", 0, 1, false);
        String keyB = UsbPreferences.resolveRuntimeReaderKey(0x2ce3, 0x9563, 1002, "/dev/bus/usb/001/004", "", 0, 1, false);

        assertEquals("2ce3:9563@usb:001/003", keyA);
        assertEquals("2ce3:9563@usb:001/004", keyB);
        assertNotEquals("Identical OTG readers must not collide in runtime arbiter maps", keyA, keyB);
        assertEquals("usb:001/003", UsbPreferences.runtimePortFromReaderKey(keyA));
        assertEquals("usb:001/004", UsbPreferences.runtimePortFromReaderKey(keyB));

        // Colliding factory serials across 2 attached readers must ALSO disambiguate by USB port path.
        String dupA = UsbPreferences.resolveRuntimeReaderKey(0x2ce3, 0x9563, 1001, "/dev/bus/usb/001/003", "FACT998877", 0, 1, true);
        String dupB = UsbPreferences.resolveRuntimeReaderKey(0x2ce3, 0x9563, 1002, "/dev/bus/usb/001/004", "FACT998877", 0, 1, true);
        assertEquals("2ce3:9563@usb:001/003", dupA);
        assertEquals("2ce3:9563@usb:001/004", dupB);

        // Verified unique hardware serial does not append ephemeral @usb suffix.
        String unique = UsbPreferences.resolveRuntimeReaderKey(0x072f, 0x90cc, 1003, "/dev/bus/usb/001/005", "ACR38U998877", 0, 1, false);
        assertEquals("072f:90cc:ACR38U998877", unique);

        // Fake / placeholder serials fall back to port-path disambiguation.
        assertFalse(UsbPreferences.isPlausibleHardwareSerial("00000000"));
        assertFalse(UsbPreferences.isPlausibleHardwareSerial("12345678"));
        assertFalse(UsbPreferences.isPlausibleHardwareSerial("5&1A2B3C4D&0&3"));
        assertTrue(UsbPreferences.isPlausibleHardwareSerial("ACR38U998877"));

        // Saving preference via runtime key persists ONLY the normalized model key ("2ce3:9563"),
        // never ephemeral "@usb:001/003", and automatically applies to the second identical reader!
        UsbPreferences prefs = UsbPreferences.inMemory();
        prefs.saveReaderPref(new UsbPreferences.ReaderPref(
            keyA, "Alcorlink CCID", true, UsbPreferences.PreferredMode.REMOTE, true));

        Map<String, UsbPreferences.ReaderPref> stored = prefs.allReaderPrefs();
        assertEquals(1, stored.size());
        assertTrue("Durable pref must be stored under model key", stored.containsKey("2ce3:9563"));
        assertFalse("Ephemeral /dev/bus/usb runtime suffix must never be persisted", stored.containsKey(keyA));

        UsbPreferences.ReaderPref inheritedByB = prefs.getReaderPref(keyB, "Alcorlink CCID");
        assertEquals(UsbPreferences.PreferredMode.REMOTE, inheritedByB.preferredMode);
        assertTrue(inheritedByB.autoShareWhenOnline);
        assertEquals(UsbPreferences.TargetMode.REMOTE_SHARED, prefs.resolveTargetMode(keyB, true));
    }

    @Test
    public void uiLabelsHonorsStandardizedOfflineAndMigratedPresenceStates() {
        // Detached VoWiFi-only line with expired/non-card_not_present cellular facts:
        // authoritative presence_state="offline" calmly classifies it as offline instead of Unavailable!
        JSONObject offlineVoWiFiOnly = Json.obj(
            "id", "line-uk-1",
            "name", "UK Spare",
            "card_id", "8944110000000000001",
            "enabled", true,
            "presence_state", "offline",
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", false, "facts", new JSONArray()),
                "cellular_call", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "cellular_not_applicable"))),
                "vowifi_sms", Json.obj("ready", false, "facts", new JSONArray()),
                "cellular_sms", Json.obj("ready", false, "facts", new JSONArray().put(Json.obj("code", "cellular_not_applicable")))
            )
        );
        assertTrue("presence_state=offline must be recognized as detached offline line",
            UiLabels.isDetachedOfflineLine(offlineVoWiFiOnly));
        assertEquals(R.string.route_offline, UiLabels.routeState(offlineVoWiFiOnly, "vowifi", false, true));
        assertEquals(R.string.route_offline, UiLabels.routeState(offlineVoWiFiOnly, "cellular", false, true));

        // Migrated live line must NEVER be treated as detached offline.
        JSONObject migratedLine = Json.obj(
            "id", "line-uk-2",
            "name", "UK Active",
            "card_id", "8944110000000000002",
            "enabled", true,
            "presence_state", "migrated",
            "agent_id", "agent-win",
            "previous_agent_id", "agent-linux",
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", true, "facts", new JSONArray()),
                "vowifi_sms", Json.obj("ready", true, "facts", new JSONArray())
            )
        );
        assertFalse(UiLabels.isDetachedOfflineLine(migratedLine));
        assertEquals(R.string.route_ready, UiLabels.routeState(migratedLine, "vowifi", false, true));

        int[] counts = UiLabels.countRemoteLineReadiness(
            new JSONArray().put(offlineVoWiFiOnly).put(migratedLine), true);
        assertEquals(1, counts[0]); // 1 ready
        assertEquals(1, counts[1]); // 1 active attached (offline card excluded from denominator!)
        assertEquals(2, counts[2]); // 2 total
    }
}
