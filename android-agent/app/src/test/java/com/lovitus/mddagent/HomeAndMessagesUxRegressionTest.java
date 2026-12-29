package com.lovitus.mddagent;

import com.lovitus.mddagent.ui.common.LineRouteSelectorHelper;
import com.lovitus.mddagent.ui.home.HomeFragment;
import com.lovitus.mddagent.ui.messages.MessagesFragment;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.util.ArrayList;
import java.util.List;

import static org.junit.Assert.*;

/**
 * Regression tests for Android Home full online-line listing, ☎️/✉️ preferred route selection,
 * and Messages inbox "All lines" + per-line filter matching.
 */
public class HomeAndMessagesUxRegressionTest {

    private static JSONObject lineWithOps(String id, String card, boolean wifiCall, boolean cellCall,
                                          boolean wifiSms, boolean cellSms) throws Exception {
        return new JSONObject()
            .put("id", id)
            .put("card_id", card)
            .put("name", "SIM-" + id)
            .put("enabled", true)
            .put("operations", new JSONObject()
                .put("vowifi_call", new JSONObject().put("ready", wifiCall))
                .put("cellular_call", new JSONObject().put("ready", cellCall))
                .put("vowifi_sms", new JSONObject().put("ready", wifiSms))
                .put("cellular_sms", new JSONObject().put("ready", cellSms)));
    }

    @Test
    public void homeCollectDisplayableOnlineLinesDoesNotTruncateBeyondSixReadyOrFourActive() throws Exception {
        List<JSONObject> ready = new ArrayList<>();
        for (int i = 0; i < 8; i++) {
            ready.add(lineWithOps("line-" + i, "894400000000000000" + i, true, false, true, false));
        }
        List<JSONObject> active = new ArrayList<>();
        for (int i = 0; i < 5; i++) {
            active.add(lineWithOps("act-" + i, "898600000000000000" + i, false, false, false, false));
        }

        List<JSONObject> displayed = HomeFragment.collectDisplayableOnlineLines(ready, active);
        assertEquals("Home must display all 8 ready + 5 active lines without silent 6/4 truncation",
            13, displayed.size());
        assertEquals("line-7", displayed.get(7).getString("id"));
        assertEquals("act-4", displayed.get(12).getString("id"));
    }

    @Test
    public void homePreferredRouteSelectsCellularForCellularOnlyAndVowifiOtherwise() throws Exception {
        JSONObject cellularOnly = lineWithOps("cell-1", "8985000000000000001", false, true, false, true);
        JSONObject vowifiOnly = lineWithOps("wifi-1", "8944000000000000001", true, false, true, false);
        JSONObject dualReady = lineWithOps("dual-1", "8986000000000000001", true, true, true, true);
        JSONObject localLine = lineWithOps("local:reader-0", "8944000000000000002", true, false, true, false)
            .put("is_local", true);

        assertEquals(1, HomeFragment.selectPreferredRoute(cellularOnly, false, true));
        assertEquals(1, HomeFragment.selectPreferredRoute(cellularOnly, true, true));
        assertEquals(0, HomeFragment.selectPreferredRoute(vowifiOnly, false, true));
        assertEquals(0, HomeFragment.selectPreferredRoute(vowifiOnly, true, true));
        assertEquals(0, HomeFragment.selectPreferredRoute(dualReady, false, true));
        assertEquals(0, HomeFragment.selectPreferredRoute(dualReady, true, true));
        assertEquals(0, HomeFragment.selectPreferredRoute(localLine, false, false));
    }

    @Test
    public void messagesInboxLineFilterMatchesAllRemoteAndLocalThreadsAccurately() {
        // Empty filter = "All lines" -> matches everything
        assertTrue(MessagesFragment.matchesInboxLineFilter("", true, "local:reader-0", ""));
        assertTrue(MessagesFragment.matchesInboxLineFilter("", false, "local:reader-0", "hosted-1001"));

        // Specific remote/hosted line filter -> matches only that line
        assertTrue(MessagesFragment.matchesInboxLineFilter("hosted-1001", false, "local:reader-0", "hosted-1001"));
        assertFalse(MessagesFragment.matchesInboxLineFilter("hosted-1001", false, "local:reader-0", "hosted-1002"));
        assertFalse(MessagesFragment.matchesInboxLineFilter("hosted-1001", true, "local:reader-0", ""));

        // Specific local VoWiFi filter -> matches only matching local reader
        assertTrue(MessagesFragment.matchesInboxLineFilter("local:reader-0", true, "local:reader-0", ""));
        assertFalse(MessagesFragment.matchesInboxLineFilter("local:reader-1", true, "local:reader-0", ""));
        assertFalse(MessagesFragment.matchesInboxLineFilter("local:reader-0", false, "local:reader-0", "hosted-1001"));
    }

    @Test
    public void orderedLineSnapshotLookupFindsAllOptionAndExactLineMatch() throws Exception {
        JSONArray snap = new JSONArray()
            .put(new JSONObject().put("id", "").put("card_id", "").put("all_lines_option", true))
            .put(new JSONObject().put("id", "hosted-1").put("card_id", "8986000000000000011"))
            .put(new JSONObject().put("id", "hosted-2").put("card_id", "8986000000000000022"))
            .put(new JSONObject().put("id", "local:reader-0").put("card_id", "8944000000000000033").put("is_local", true));

        assertEquals(0, LineRouteSelectorHelper.findLineIndexById(snap, "", ""));
        assertEquals(1, LineRouteSelectorHelper.findLineIndexById(snap, "hosted-1", "8986000000000000011"));
        assertEquals(2, LineRouteSelectorHelper.findLineIndexById(snap, "hosted-2", ""));
        assertEquals(3, LineRouteSelectorHelper.findLineIndexById(snap, "local:reader-0", "8944000000000000033"));
        assertEquals(-1, LineRouteSelectorHelper.findLineIndexById(snap, "missing-line", ""));
    }
}
