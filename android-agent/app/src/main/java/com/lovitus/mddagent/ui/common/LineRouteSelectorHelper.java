package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.view.View;
import android.view.ViewGroup;
import android.widget.AdapterView;
import android.widget.ArrayAdapter;
import android.widget.ImageButton;
import android.widget.LinearLayout;
import android.widget.TextView;

import androidx.annotation.NonNull;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.lovitus.mddagent.LineStatusView;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;

/**
 * Shared line & route selector card + snapshot adapter + directory/capability binder
 * used by both CallsFragment (voice) and MessagesFragment (SMS).
 */
public final class LineRouteSelectorHelper {
    private final AppBridge bridge;
    private final boolean smsMode;
    private final Runnable onSelectionChanged;
    private final Runnable onLinePicked;

    public final RichLineSpinner lineChoice;
    public final MaterialButtonToggleGroup routeChoice;
    public final TextView capabilityView;
    public final TextView directoryStatusView;

    private JSONArray selectionSnapshot = new JSONArray();
    private final ArrayList<String> renderedLabels = new ArrayList<>();
    private java.util.function.BooleanSupplier hasDraftSupplier;
    private String lastCommittedLineId = "";
    private String lastCommittedCardId = "";
    private String lastCommittedLocalToken = "";
    private boolean selectionInvalidated = false;
    private boolean updatingAdapter = false;

    public LineRouteSelectorHelper(Context c, LinearLayout host, AppBridge bridge, boolean smsMode,
                                   int searchBtnSizeDp, Runnable onLinePicked, Runnable onSelectionChanged) {
        this.bridge = bridge;
        this.smsMode = smsMode;
        this.onLinePicked = onLinePicked;
        this.onSelectionChanged = onSelectionChanged;

        LinearLayout selCard = ThemeTokens.surfaceCard(c);
        LinearLayout hdr = ThemeTokens.horizontalRow(c, 0, 4);
        TextView hdrTitle = ThemeTokens.text(c,
            c.getString(R.string.active_line_header) + " · " + c.getString(R.string.switch_line_hint), 12.5f);
        hdrTitle.setTypeface(null, Typeface.BOLD);
        hdrTitle.setTextColor(ThemeTokens.textSecondary(c));
        hdr.addView(hdrTitle, new LinearLayout.LayoutParams(0, -2, 1));
        ImageButton dirBtn = ThemeTokens.toolButton(c, R.drawable.ic_mdd_search, c.getString(R.string.search_lines),
            () -> openDirectory());
        int sz = ThemeTokens.dp(c, searchBtnSizeDp);
        hdr.addView(dirBtn, new LinearLayout.LayoutParams(sz, sz));
        selCard.addView(hdr);

        lineChoice = new RichLineSpinner(c);
        lineChoice.openSheet = () -> {
            if (selectionSnapshot.length() == 0) {
                openDirectory();
                return;
            }
            // Capture the exact snapshot presented to the user so a background refresh while the
            // sheet is open cannot cause a stale position index to select a replacement line.
            final JSONArray presentedSnap = selectionSnapshot;
            bridge.openLinePickerSheet(presentedSnap, lineChoice.getSelectedItemPosition(), smsMode, idx -> {
                JSONObject chosen = presentedSnap.optJSONObject(idx);
                if (chosen == null || chosen.optBoolean("line_changed_placeholder", false)) {
                    return;
                }
                int liveIdx = findExactLineIndex(selectionSnapshot,
                    chosen.optString("id"),
                    chosen.optString("card_id"),
                    chosen.optBoolean("is_local") ? chosen.optString("local_session_token") : "");
                if (liveIdx < 0) {
                    selectionInvalidated = true;
                    bridge.showError(c.getString(R.string.guide_line_changed_reselect));
                    updateCapability(c);
                    return;
                }
                selectionInvalidated = false;
                recordCommittedLine(selectionSnapshot.optJSONObject(liveIdx));
                lineChoice.setSelection(liveIdx);
                if (this.onLinePicked != null) this.onLinePicked.run();
                if (this.onSelectionChanged != null) this.onSelectionChanged.run();
            });
        };
        lineChoice.setId(R.id.line_selector);
        selCard.addView(lineChoice, new LinearLayout.LayoutParams(-1, -2));

        routeChoice = new MaterialButtonToggleGroup(c);
        routeChoice.setId(R.id.route_selector);
        routeChoice.setSingleSelection(true);
        routeChoice.setSelectionRequired(true);
        for (int i = 0; i < 2; i++) {
            MaterialButton b = ThemeTokens.outlinedButton(c, i == 0 ? "VoWiFi" : c.getString(R.string.cellular));
            b.setId(i == 0 ? R.id.route_vowifi : R.id.route_cellular);
            b.setCheckable(true);
            b.setMinHeight(ThemeTokens.dp(c, 48));
            b.setMinimumHeight(ThemeTokens.dp(c, 48));
            b.setBackgroundTintList(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
            b.setTextColor(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
            routeChoice.addView(b, new LinearLayout.LayoutParams(0, -2, 1));
        }
        routeChoice.check(bridge.getSelectedRoute() == 1 ? R.id.route_cellular : R.id.route_vowifi);
        LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
        rlp.topMargin = ThemeTokens.dp(c, 8);
        selCard.addView(routeChoice, rlp);

        capabilityView = ThemeTokens.text(c, "", 12f);
        capabilityView.setPadding(ThemeTokens.dp(c, 2), ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 2), 0);
        selCard.addView(capabilityView);

        directoryStatusView = ThemeTokens.text(c, "", 12.5f);
        directoryStatusView.setId(R.id.directory_status);
        directoryStatusView.setVisibility(View.GONE);
        selCard.addView(directoryStatusView);
        host.addView(selCard);

        lineChoice.setOnItemSelectedListener(new AdapterView.OnItemSelectedListener() {
            @Override public void onItemSelected(AdapterView<?> parent, View view, int pos, long id) {
                if (!updatingAdapter) {
                    JSONObject cur = selectionSnapshot.optJSONObject(pos);
                    if (cur != null && !cur.optBoolean("line_changed_placeholder", false)) {
                        selectionInvalidated = false;
                        recordCommittedLine(cur);
                    }
                }
                if (LineRouteSelectorHelper.this.onSelectionChanged != null) LineRouteSelectorHelper.this.onSelectionChanged.run();
            }
            @Override public void onNothingSelected(AdapterView<?> parent) {
                if (LineRouteSelectorHelper.this.onSelectionChanged != null) LineRouteSelectorHelper.this.onSelectionChanged.run();
            }
        });
        routeChoice.addOnButtonCheckedListener((group, id, checked) -> {
            if (checked) {
                bridge.setSelectedRoute(id == R.id.route_cellular ? 1 : 0);
                if (LineRouteSelectorHelper.this.onSelectionChanged != null) LineRouteSelectorHelper.this.onSelectionChanged.run();
            }
        });
    }

    public void setHasDraftSupplier(java.util.function.BooleanSupplier supplier) {
        this.hasDraftSupplier = supplier;
    }

    public boolean isSelectionInvalidated() {
        JSONObject row = selectedLine();
        return selectionInvalidated || (row != null && row.optBoolean("line_changed_placeholder", false));
    }

    private boolean hasActiveDraft() {
        if (hasDraftSupplier != null) {
            try {
                if (hasDraftSupplier.getAsBoolean()) return true;
            } catch (RuntimeException ignored) {
            }
        }
        if (bridge == null) return false;
        String dn = bridge.getDraftNumber();
        String dm = bridge.getDraftMessage();
        return (dn != null && !dn.trim().isEmpty()) || (smsMode && dm != null && !dm.trim().isEmpty());
    }

    private void recordCommittedLine(JSONObject row) {
        if (row == null || row.optBoolean("line_changed_placeholder", false)) return;
        lastCommittedLineId = row.optString("id");
        lastCommittedCardId = row.optString("card_id");
        lastCommittedLocalToken = row.optBoolean("is_local") ? row.optString("local_session_token") : "";
        if (bridge != null && !lastCommittedLineId.isEmpty()) {
            bridge.setSelectedLine(lastCommittedLineId, lastCommittedCardId, lastCommittedLocalToken);
        }
    }

    /**
     * Pure identity-matching predicate for restored or refreshed line selections.
     * When {@code requireStrictLocalToken} is true (an active draft is bound to a local line),
     * a restored draft lacking a token or holding a stale session token MUST NOT match a
     * reinserted or replacement SIM session.
     */
    public static boolean matchesPriorLine(JSONObject row, String priorId, String priorCard,
                                           String priorLocalToken, boolean requireStrictLocalToken) {
        if (row == null || priorId == null || priorId.isEmpty()) return false;
        if (!priorId.equals(row.optString("id")) || !priorCard.equals(row.optString("card_id"))) {
            return false;
        }
        if (row.optBoolean("is_local")) {
            String rowTok = row.optString("local_session_token");
            if (requireStrictLocalToken) {
                return priorLocalToken != null && !priorLocalToken.isEmpty() && priorLocalToken.equals(rowTok);
            }
            if (priorLocalToken != null && !priorLocalToken.isEmpty() && !priorLocalToken.equals(rowTok)) {
                return false;
            }
        }
        return true;
    }

    /**
     * Authoritative revocation guard: when online with an authoritative/complete snapshot or a
     * member communication projection, NEVER auto-restore a pinned remote line that has vanished
     * from the server snapshot (revoked grant or deleted line).
     */
    public static boolean shouldRetainPinnedRemoteLine(boolean smsMode,
                                                       boolean online,
                                                       boolean memberRole,
                                                       boolean completeSnapshot,
                                                       JSONObject pinned,
                                                       String selectedId,
                                                       String selectedCard) {
        if (!smsMode || pinned == null || selectedId == null || selectedId.isEmpty() || selectedId.startsWith("local:")) {
            return false;
        }
        if (online && (memberRole || completeSnapshot)) {
            return false;
        }
        return selectedId.equals(pinned.optString("id")) && selectedCard.equals(pinned.optString("card_id"));
    }

    /**
     * Authoritative selection invalidation guard: if a remote line disappears while online for a
     * member session (grant revoked) or while a draft/pinned reply is active, require explicit
     * reselection instead of silently adopting row 0.
     */
    public static boolean shouldInvalidateDisappearedSelection(String priorId,
                                                               boolean matchedInNext,
                                                               boolean online,
                                                               boolean memberRole,
                                                               boolean activeDraft,
                                                               boolean pinnedDisappeared) {
        if (matchedInNext || priorId == null || priorId.isEmpty()) return false;
        if (activeDraft) return true;
        if (priorId.startsWith("local:")) return false;
        return online && (memberRole || pinnedDisappeared);
    }

    /**
     * Builds the unified ordered line snapshot (ready local/remote lines first, then non-ready)
     * shared by Calls, Messages Compose, and Messages Inbox line filter.
     * When {@code includeAllOption} is true, prepends the synthetic "All lines" filter row at index 0.
     */
    public static JSONArray buildOrderedLineSnapshot(Context c, AppBridge bridge, boolean smsMode, boolean includeAllOption) {
        JSONArray out = new JSONArray();
        if (c == null || bridge == null) return out;
        JSONArray remote = bridge.linesArray();
        ArrayList<JSONObject> readyRows = new ArrayList<>();
        ArrayList<JSONObject> otherRows = new ArrayList<>();
        boolean online = bridge.isOnline();

        for (int i = 0; i < remote.length(); i++) {
            JSONObject l = remote.optJSONObject(i);
            if (l == null) continue;
            int wifiSt = UiLabels.routeState(l, "vowifi", smsMode, online);
            int cellSt = UiLabels.routeState(l, "cellular", smsMode, online);
            boolean isReady = wifiSt == R.string.route_ready || cellSt == R.string.route_ready;
            if (isReady) readyRows.add(l);
            else otherRows.add(l);
        }

        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (bridge.arbiter() != null && lv != null && lvState != null) {
            List<UsbReaderArbiter.ReaderSnapshot> localReaders = new ArrayList<>();
            for (UsbReaderArbiter.ReaderSnapshot s : bridge.arbiter().snapshots()) {
                if (s.attached && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                    localReaders.add(s);
                }
            }
            for (UsbReaderArbiter.ReaderSnapshot lr : localReaders) {
                try {
                    boolean ownsRuntime = !lvState.readerKey.isEmpty() && lr.readerKey.equals(lvState.readerKey);
                    LocalVowifiController.SimIdentity rowSim = ownsRuntime
                        ? lvState.simIdentity : lv.simForReader(lr.readerKey);
                    String localId = "local:" + lr.readerKey;
                    String localCard = (rowSim != null && !rowSim.iccid.isEmpty()) ? rowSim.iccid : lr.readerKey;
                    String localNumber = rowSim != null ? rowSim.msisdn : "";
                    boolean rowImsReg = ownsRuntime && lvState.imsRegistered;
                    boolean rowVoiceReady = rowImsReg && lvState.voiceAvailable;
                    boolean rowSmsReady = rowImsReg && lvState.messagingAvailable;
                    boolean localReady = smsMode ? rowSmsReady : rowVoiceReady;
                    JSONObject cellularNa = new JSONObject()
                        .put("ready", false)
                        .put("facts", new JSONArray().put(new JSONObject().put("code", "cellular_not_applicable")));
                    JSONObject ops = new JSONObject()
                        .put("vowifi_sms", new JSONObject().put("ready", rowSmsReady))
                        .put("cellular_sms", new JSONObject(cellularNa.toString()))
                        .put("vowifi_call", new JSONObject().put("ready", rowVoiceReady))
                        .put("cellular_call", new JSONObject(cellularNa.toString()));
                    String baseName = c.getString(smsMode ? R.string.local_vowifi_sms_label : R.string.local_vowifi_label);
                    String rowName = localReaders.size() > 1 ? (baseName + " · " + lr.label) : baseName;
                    JSONObject localLine = new JSONObject()
                        .put("id", localId)
                        .put("card_id", localCard)
                        .put("local_session_token", ownsRuntime ? lvState.sessionToken() : "")
                        .put("name", rowName)
                        .put("number", localNumber)
                        .put("enabled", true)
                        .put("is_local", true)
                        .put("operations", ops);
                    if (localReady) readyRows.add(0, localLine);
                    else otherRows.add(0, localLine);
                } catch (JSONException ignored) {
                }
            }
        }

        int totalLines = readyRows.size() + otherRows.size();
        if (includeAllOption) {
            try {
                out.put(new JSONObject()
                    .put("id", "")
                    .put("card_id", "")
                    .put("name", c.getString(R.string.all_lines_filter_label))
                    .put("subtitle", c.getString(R.string.all_lines_filter_subtitle, totalLines))
                    .put("enabled", true)
                    .put("all_lines_option", true));
            } catch (JSONException ignored) {
            }
        }
        for (JSONObject l : readyRows) out.put(l);
        for (JSONObject l : otherRows) out.put(l);
        return out;
    }

    /** Finds a line index in a picker snapshot by line ID (preferring exact card_id match if given). */
    public static int findLineIndexById(JSONArray arr, String lineId, String cardId) {
        if (arr == null || lineId == null || lineId.isEmpty()) return 0;
        int fallback = -1;
        for (int i = 0; i < arr.length(); i++) {
            JSONObject l = arr.optJSONObject(i);
            if (l == null || l.optBoolean("all_lines_option", false) || l.optBoolean("line_changed_placeholder", false)) {
                continue;
            }
            if (lineId.equals(l.optString("id"))) {
                if (cardId == null || cardId.isEmpty() || cardId.equals(l.optString("card_id"))) {
                    return i;
                }
                if (fallback < 0) fallback = i;
            }
        }
        return fallback;
    }

    private static int findExactLineIndex(JSONArray arr, String id, String card, String localToken) {
        if (arr == null || id == null || id.isEmpty()) return -1;
        for (int i = 0; i < arr.length(); i++) {
            JSONObject l = arr.optJSONObject(i);
            if (l == null || l.optBoolean("line_changed_placeholder", false)) continue;
            if (!id.equals(l.optString("id")) || !card.equals(l.optString("card_id"))) continue;
            if (l.optBoolean("is_local") && localToken != null && !localToken.isEmpty()
                    && !localToken.equals(l.optString("local_session_token"))) {
                continue;
            }
            return i;
        }
        return -1;
    }

    private void openDirectory() {
        bridge.openAllLinesDirectoryDialog(smsMode, chosen -> {
            captureDraft();
            selectionInvalidated = false;
            recordCommittedLine(chosen);
            bridge.renderCurrent();
        });
    }

    public void captureDraft() {
        bridge.setSelectedRoute(routeChoice.getCheckedButtonId() == R.id.route_cellular ? 1 : 0);
        JSONObject row = selectedLine();
        if (row != null && !row.optBoolean("line_changed_placeholder", false)) {
            recordCommittedLine(row);
        }
    }

    public JSONObject selectedLine() {
        return selectionSnapshot.optJSONObject(lineChoice.getSelectedItemPosition());
    }

    public String selectedMode() {
        return routeChoice.getCheckedButtonId() == R.id.route_cellular ? "cellular" : "vowifi";
    }

    public static UsbReaderArbiter.ReaderSnapshot firstLocalReader(AppBridge bridge) {
        if (bridge == null || bridge.arbiter() == null) return null;
        for (UsbReaderArbiter.ReaderSnapshot s : bridge.arbiter().snapshots()) {
            if (s.attached && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                return s;
            }
        }
        return null;
    }

    /**
     * Returns the attached LOCAL_OWNED reader backing the active local VoWiFi runtime when present,
     * falling back to the first attached LOCAL_OWNED reader.
     */
    public static UsbReaderArbiter.ReaderSnapshot activeLocalReader(AppBridge bridge) {
        if (bridge == null || bridge.arbiter() == null) return null;
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State st = lv == null ? null : lv.state();
        if (st != null && !st.readerKey.isEmpty()) {
            UsbReaderArbiter.ReaderSnapshot active = bridge.arbiter().snapshot(st.readerKey);
            if (active != null && active.attached && active.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                return active;
            }
        }
        return firstLocalReader(bridge);
    }

    public void updateSelection(Context c) {
        if (c == null || bridge == null) return;
        JSONObject prior = selectedLine();
        boolean priorPlaceholder = prior != null && prior.optBoolean("line_changed_placeholder", false);
        String id;
        String card;
        String priorLocalToken;
        if (prior != null && !priorPlaceholder) {
            id = prior.optString("id");
            card = prior.optString("card_id");
            priorLocalToken = prior.optBoolean("is_local") ? prior.optString("local_session_token") : "";
        } else if (selectionInvalidated && !lastCommittedLineId.isEmpty()) {
            id = lastCommittedLineId;
            card = lastCommittedCardId;
            priorLocalToken = lastCommittedLocalToken;
        } else {
            id = bridge.getSelectedLineId();
            card = bridge.getSelectedCardId();
            priorLocalToken = bridge.getSelectedLocalToken();
        }

        JSONArray remote = bridge.linesArray();
        ArrayList<JSONObject> readyRows = new ArrayList<>();
        ArrayList<JSONObject> otherRows = new ArrayList<>();
        ArrayList<String> readyLabels = new ArrayList<>();
        ArrayList<String> otherLabels = new ArrayList<>();
        boolean online = bridge.isOnline();

        for (int i = 0; i < remote.length(); i++) {
            JSONObject l = remote.optJSONObject(i);
            if (l == null) continue;
            int wifiSt = UiLabels.routeState(l, "vowifi", smsMode, online);
            int cellSt = UiLabels.routeState(l, "cellular", smsMode, online);
            boolean isReady = wifiSt == R.string.route_ready || cellSt == R.string.route_ready;
            String lbl = UiLabels.line(c, l) + "\n"
                + c.getString(wifiSt) + " / " + c.getString(cellSt);
            if (isReady) {
                readyRows.add(l);
                readyLabels.add(lbl);
            } else {
                otherRows.add(l);
                otherLabels.add(lbl);
            }
        }

        boolean foundPriorInRemote = false;
        for (JSONObject l : readyRows) {
            if (l.optString("id").equals(id) && l.optString("card_id").equals(card)) { foundPriorInRemote = true; break; }
        }
        if (!foundPriorInRemote) {
            for (JSONObject l : otherRows) {
                if (l.optString("id").equals(id) && l.optString("card_id").equals(card)) { foundPriorInRemote = true; break; }
            }
        }

        JSONObject snapObj = bridge.snapshotJson();
        boolean completeSnapshot = snapObj != null && snapObj.optBoolean("complete", false)
            && !snapObj.optBoolean("incomplete", false);
        boolean memberRole = bridge.isMemberRole();
        boolean pinnedDisappeared = false;
        JSONObject retainedPinned = bridge.getPinnedLine();
        if (!id.isEmpty() && !id.startsWith("local:") && !foundPriorInRemote && retainedPinned != null) {
            if (shouldRetainPinnedRemoteLine(smsMode, online, memberRole, completeSnapshot, retainedPinned, id, card)) {
                otherRows.add(retainedPinned);
                otherLabels.add(UiLabels.line(c, retainedPinned) + " · " + c.getString(R.string.revalidate_line));
            } else if (id.equals(retainedPinned.optString("id")) && card.equals(retainedPinned.optString("card_id"))) {
                // Revoked or vanished from authoritative snapshot: clear pinned line instead of restoring it!
                pinnedDisappeared = true;
                bridge.clearPinnedLine();
            }
        }

        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (bridge.arbiter() != null && lv != null && lvState != null) {
            List<UsbReaderArbiter.ReaderSnapshot> localReaders = new ArrayList<>();
            for (UsbReaderArbiter.ReaderSnapshot s : bridge.arbiter().snapshots()) {
                if (s.attached && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                    localReaders.add(s);
                }
            }
            // Project each attached LOCAL_OWNED reader cleanly: ONLY the reader actually owned by
            // the active runtime carries lvState readiness & sessionToken; other attached readers
            // remain separate standby rows using their own observed SIM identity.
            for (UsbReaderArbiter.ReaderSnapshot lr : localReaders) {
                try {
                    boolean ownsRuntime = !lvState.readerKey.isEmpty() && lr.readerKey.equals(lvState.readerKey);
                    LocalVowifiController.SimIdentity rowSim = ownsRuntime
                        ? lvState.simIdentity : lv.simForReader(lr.readerKey);
                    String localId = "local:" + lr.readerKey;
                    String localCard = (rowSim != null && !rowSim.iccid.isEmpty()) ? rowSim.iccid : lr.readerKey;
                    String localNumber = rowSim != null ? rowSim.msisdn : "";
                    boolean rowImsReg = ownsRuntime && lvState.imsRegistered;
                    boolean rowVoiceReady = rowImsReg && lvState.voiceAvailable;
                    boolean rowSmsReady = rowImsReg && lvState.messagingAvailable;
                    boolean localReady = smsMode ? rowSmsReady : rowVoiceReady;
                    JSONObject cellularNa = new JSONObject()
                        .put("ready", false)
                        .put("facts", new JSONArray().put(new JSONObject().put("code", "cellular_not_applicable")));
                    JSONObject ops = new JSONObject()
                        .put("vowifi_sms", new JSONObject().put("ready", rowSmsReady))
                        .put("cellular_sms", new JSONObject(cellularNa.toString()))
                        .put("vowifi_call", new JSONObject().put("ready", rowVoiceReady))
                        .put("cellular_call", new JSONObject(cellularNa.toString()));
                    String baseName = c.getString(smsMode ? R.string.local_vowifi_sms_label : R.string.local_vowifi_label);
                    String rowName = localReaders.size() > 1 ? (baseName + " · " + lr.label) : baseName;
                    JSONObject localLine = new JSONObject()
                        .put("id", localId)
                        .put("card_id", localCard)
                        .put("local_session_token", ownsRuntime ? lvState.sessionToken() : "")
                        .put("name", rowName)
                        .put("number", localNumber)
                        .put("enabled", true)
                        .put("is_local", true)
                        .put("operations", ops);
                    String localLbl = UiLabels.line(c, localLine) + "\n"
                        + c.getString(rowImsReg ? R.string.route_ready : R.string.route_offline);
                    if (localReady) {
                        readyRows.add(0, localLine);
                        readyLabels.add(0, localLbl);
                    } else {
                        otherRows.add(0, localLine);
                        otherLabels.add(0, localLbl);
                    }
                } catch (JSONException ignored) {
                }
            }
        }

        boolean activeDraft = hasActiveDraft();
        boolean strictLocalToken = activeDraft && id != null && id.startsWith("local:");
        JSONArray next = new JSONArray();
        ArrayList<String> labels = new ArrayList<>(readyLabels.size() + otherLabels.size() + 1);
        int selected = -1;
        for (int i = 0; i < readyRows.size(); i++) {
            JSONObject l = readyRows.get(i);
            if (matchesPriorLine(l, id, card, priorLocalToken, strictLocalToken)) {
                selected = next.length();
            }
            next.put(l);
            labels.add(readyLabels.get(i));
        }
        for (int i = 0; i < otherRows.size(); i++) {
            JSONObject l = otherRows.get(i);
            if (matchesPriorLine(l, id, card, priorLocalToken, strictLocalToken)) {
                selected = next.length();
            }
            next.put(l);
            labels.add(otherLabels.get(i));
        }

        // If the user already has a draft bound to an explicit line/card/local_session_token OR a
        // remote line vanished due to grant revocation, NEVER silently adopt row 0 or restore a revoked pinned line.
        boolean draftNeedsReselect = shouldInvalidateDisappearedSelection(
            id, selected >= 0, online, memberRole, activeDraft, pinnedDisappeared)
            && (next.length() > 0 || pinnedDisappeared || memberRole);
        if (draftNeedsReselect) {
            selectionInvalidated = true;
            String reselectMsg = c.getString((memberRole || pinnedDisappeared)
                ? R.string.line_access_revoked_reselect : R.string.guide_line_changed_reselect);
            JSONArray shifted = new JSONArray();
            try {
                shifted.put(new JSONObject()
                    .put("id", "__reselect__")
                    .put("card_id", "")
                    .put("name", reselectMsg)
                    .put("enabled", false)
                    .put("line_changed_placeholder", true));
            } catch (JSONException ignored) {
            }
            for (int i = 0; i < next.length(); i++) {
                shifted.put(next.opt(i));
            }
            next = shifted;
            labels.add(0, reselectMsg);
            selected = 0;
        } else if (selected >= 0) {
            selectionInvalidated = false;
            recordCommittedLine(next.optJSONObject(selected));
        } else if (next.length() > 0) {
            selectionInvalidated = false;
            recordCommittedLine(next.optJSONObject(0));
        }

        if (labels.isEmpty()) labels.add(c.getString(R.string.no_lines));
        selectionSnapshot = next;
        final JSONArray adapterSnapshot = next;
        updatingAdapter = true;
        try {
            if (!renderedLabels.equals(labels) || lineChoice.getAdapter() == null) {
                renderedLabels.clear();
                renderedLabels.addAll(labels);
                lineChoice.setAdapter(new ArrayAdapter<String>(c, android.R.layout.simple_spinner_item, android.R.id.text1, new ArrayList<>(labels)) {
                    private View row(int pos, boolean chevron) {
                        JSONObject l = adapterSnapshot.optJSONObject(pos);
                        if (l == null || l.optBoolean("line_changed_placeholder", false)) {
                            TextView empty = ThemeTokens.text(c,
                                l != null ? l.optString("name", c.getString(R.string.guide_line_changed_reselect))
                                    : c.getString(R.string.no_lines),
                                13.5f);
                            empty.setTextColor(l != null ? ThemeTokens.warning(c) : ThemeTokens.textSecondary(c));
                            empty.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 10));
                            return empty;
                        }
                        LineStatusView view = new LineStatusView(c);
                        view.bind(l, online || l.optBoolean("is_local"), smsMode);
                        view.setSelectorChrome(chevron);
                        return view;
                    }

                    @NonNull @Override public View getView(int position, View convertView, @NonNull ViewGroup parent) {
                        return row(position, true);
                    }

                    @Override public View getDropDownView(int position, View convertView, @NonNull ViewGroup parent) {
                        return row(position, false);
                    }
                });
            }
            int pos = Math.max(0, selected);
            if (lineChoice.getSelectedItemPosition() != pos) lineChoice.setSelection(pos);
        } finally {
            updatingAdapter = false;
        }
        updateDirectoryStatus(c);
        updateCapability(c);
    }

    public void updateDirectoryStatus(Context c) {
        if (c == null || bridge == null) return;
        if (firstLocalReader(bridge) != null && !bridge.isLoggedIn()) {
            directoryStatusView.setVisibility(View.GONE);
            return;
        }
        JSONArray list = bridge.linesArray();
        int msg = !bridge.isOnline()
            ? (bridge.service() != null && bridge.service().connectionResource() == R.string.link_upgrade
                ? R.string.core_mobile_endpoint_required : R.string.directory_offline)
            : list.length() == 0 ? R.string.directory_empty : 0;
        if (msg == 0) {
            directoryStatusView.setVisibility(View.GONE);
            return;
        }
        directoryStatusView.setText(msg);
        directoryStatusView.setTextColor(msg == R.string.core_mobile_endpoint_required
            ? ThemeTokens.error(c) : msg == R.string.directory_offline ? ThemeTokens.warning(c) : ThemeTokens.textSecondary(c));
        directoryStatusView.setVisibility(View.VISIBLE);
    }

    public void updateCapability(Context c) {
        if (c == null || bridge == null) return;
        JSONObject line = selectedLine();
        int actionId = smsMode ? R.id.message_send : R.id.call_dial;
        View actionBtn = bridge.primaryBar() == null ? null : bridge.primaryBar().findViewById(actionId);

        if (isSelectionInvalidated()) {
            JSONObject cur = selectedLine();
            String msg = cur != null && !cur.optString("name").isEmpty()
                ? cur.optString("name") : c.getString(R.string.guide_line_changed_reselect);
            capabilityView.setText(msg);
            capabilityView.setTextColor(ThemeTokens.warning(c));
            if (actionBtn != null) {
                actionBtn.setEnabled(false);
            }
            return;
        }

        boolean isLocal = line != null && line.optBoolean("is_local");
        boolean cellularBlocked = isLocal || (line != null && UiLabels.isCellularNotApplicable(line));
        View cellularBtn = routeChoice.findViewById(R.id.route_cellular);
        if (cellularBtn != null) {
            cellularBtn.setEnabled(!cellularBlocked);
        }
        if (cellularBlocked && routeChoice.getCheckedButtonId() == R.id.route_cellular) {
            routeChoice.check(R.id.route_vowifi);
        }
        if (isLocal) {
            LocalVowifiController lv = bridge.localVowifi();
            LocalVowifiController.State lvState = lv == null ? null : lv.state();
            String selectedLineId = line.optString("id");
            boolean matchesActiveRuntime = lvState != null && !lvState.readerKey.isEmpty()
                && selectedLineId.equals("local:" + lvState.readerKey);
            boolean ready = matchesActiveRuntime && lvState.imsRegistered
                && (smsMode ? lvState.messagingAvailable : lvState.voiceAvailable);
            capabilityView.setText(ready
                ? (smsMode ? R.string.transport_sms_ready : R.string.transport_call_ready)
                : R.string.local_vowifi_stopped);
            capabilityView.setTextColor(ready ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
            if (actionBtn != null) {
                actionBtn.setEnabled(ready && (smsMode || lvState.activeCall == null));
            }
            return;
        }

        String mode = selectedMode();
        boolean connected = bridge.isOnline();
        boolean capAllowed = line == null || (smsMode ? UiLabels.canSendSms(line) : UiLabels.canDialOutbound(line));
        if (!capAllowed) {
            capabilityView.setText(smsMode ? R.string.capability_send_sms_not_granted : R.string.capability_dial_not_granted);
            capabilityView.setTextColor(ThemeTokens.error(c));
            if (actionBtn != null) {
                actionBtn.setEnabled(false);
            }
            return;
        }
        boolean ready = line != null && UiLabels.routeState(line, mode, smsMode, connected) == R.string.route_ready;
        if (!connected) {
            capabilityView.setText(R.string.connect_first);
            capabilityView.setTextColor(ThemeTokens.warning(c));
        } else if (ready) {
            if (smsMode && UiLabels.isSendOnlySmsLine(line)) {
                capabilityView.setText(R.string.send_only_sms_capability_hint);
                capabilityView.setTextColor(ThemeTokens.warning(c));
            } else if (!smsMode && UiLabels.isRelayOnlyPolicy(line, bridge.isMemberRole())) {
                capabilityView.setText(c.getString(R.string.transport_call_ready) + " · " + c.getString(R.string.relay_only_badge));
                capabilityView.setTextColor(ThemeTokens.ok(c));
            } else {
                capabilityView.setText(smsMode ? R.string.transport_sms_ready : R.string.transport_call_ready);
                capabilityView.setTextColor(ThemeTokens.ok(c));
            }
        } else {
            capabilityView.setText(R.string.transport_unavailable);
            capabilityView.setTextColor(ThemeTokens.error(c));
        }
        if (actionBtn != null) {
            actionBtn.setEnabled(connected && ready && !(smsMode ? bridge.messageBusy() : bridge.hasActiveRemoteCall()));
        }
    }
}
