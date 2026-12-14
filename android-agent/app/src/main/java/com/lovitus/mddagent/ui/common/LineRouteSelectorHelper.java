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
            bridge.openLinePickerSheet(selectionSnapshot, lineChoice.getSelectedItemPosition(), smsMode, idx -> {
                lineChoice.setSelection(idx);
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

    private void openDirectory() {
        bridge.openAllLinesDirectoryDialog(smsMode, chosen -> {
            captureDraft();
            bridge.setSelectedLine(chosen.optString("id"), chosen.optString("card_id"));
            bridge.renderCurrent();
        });
    }

    public void captureDraft() {
        bridge.setSelectedRoute(routeChoice.getCheckedButtonId() == R.id.route_cellular ? 1 : 0);
        JSONObject row = selectedLine();
        if (row != null) {
            bridge.setSelectedLine(row.optString("id"), row.optString("card_id"));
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

    public void updateSelection(Context c) {
        if (c == null || bridge == null) return;
        JSONObject prior = selectedLine();
        String id = prior == null ? bridge.getSelectedLineId() : prior.optString("id");
        String card = prior == null ? bridge.getSelectedCardId() : prior.optString("card_id");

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

        if (smsMode && !id.isEmpty() && !id.startsWith("local:") && !foundPriorInRemote && bridge.getPinnedLine() != null) {
            JSONObject retained = bridge.getPinnedLine();
            if (id.equals(retained.optString("id")) && card.equals(retained.optString("card_id"))) {
                otherRows.add(retained);
                otherLabels.add(UiLabels.line(c, retained) + " · " + c.getString(R.string.revalidate_line));
            }
        }

        UsbReaderArbiter.ReaderSnapshot localReader = firstLocalReader(bridge);
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (localReader != null && lvState != null) {
            try {
                String localId = "local:" + localReader.readerKey;
                String localCard = lvState.simIdentity.iccid.isEmpty() ? localReader.readerKey : lvState.simIdentity.iccid;
                boolean localReady = lvState.imsRegistered && (smsMode ? lvState.messagingAvailable : lvState.voiceAvailable);
                JSONObject ops = new JSONObject()
                    .put("vowifi_sms", new JSONObject().put("ready", lvState.imsRegistered && lvState.messagingAvailable))
                    .put("cellular_sms", new JSONObject().put("ready", false));
                if (!smsMode) {
                    ops.put("vowifi_call", new JSONObject().put("ready", lvState.imsRegistered && lvState.voiceAvailable))
                        .put("cellular_call", new JSONObject().put("ready", false));
                }
                JSONObject localLine = new JSONObject()
                    .put("id", localId)
                    .put("card_id", localCard)
                    .put("name", c.getString(smsMode ? R.string.local_vowifi_sms_label : R.string.local_vowifi_label))
                    .put("number", lvState.simIdentity.msisdn)
                    .put("enabled", true)
                    .put("is_local", true)
                    .put("operations", ops);
                String localLbl = UiLabels.line(c, localLine) + "\n"
                    + c.getString(lvState.imsRegistered ? R.string.route_ready : R.string.route_offline);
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

        JSONArray next = new JSONArray();
        ArrayList<String> labels = new ArrayList<>(readyLabels.size() + otherLabels.size());
        int selected = -1;
        for (int i = 0; i < readyRows.size(); i++) {
            JSONObject l = readyRows.get(i);
            if (l.optBoolean("is_local") ? l.optString("id").equals(id)
                : (l.optString("id").equals(id) && l.optString("card_id").equals(card))) {
                selected = next.length();
            }
            next.put(l);
            labels.add(readyLabels.get(i));
        }
        for (int i = 0; i < otherRows.size(); i++) {
            JSONObject l = otherRows.get(i);
            if (l.optBoolean("is_local") ? l.optString("id").equals(id)
                : (l.optString("id").equals(id) && l.optString("card_id").equals(card))) {
                selected = next.length();
            }
            next.put(l);
            labels.add(otherLabels.get(i));
        }

        if (labels.isEmpty()) labels.add(c.getString(R.string.no_lines));
        selectionSnapshot = next;
        if (!renderedLabels.equals(labels) || lineChoice.getAdapter() == null) {
            renderedLabels.clear();
            renderedLabels.addAll(labels);
            lineChoice.setAdapter(new ArrayAdapter<String>(c, android.R.layout.simple_spinner_item, android.R.id.text1, new ArrayList<>(labels)) {
                private View row(int pos, boolean chevron) {
                    JSONObject l = next.optJSONObject(pos);
                    if (l == null) {
                        TextView empty = ThemeTokens.text(c, c.getString(R.string.no_lines), 14f);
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

        boolean isLocal = line != null && line.optBoolean("is_local");
        View cellularBtn = routeChoice.findViewById(R.id.route_cellular);
        if (cellularBtn != null) {
            cellularBtn.setEnabled(!isLocal);
        }
        if (isLocal) {
            if (routeChoice.getCheckedButtonId() == R.id.route_cellular) {
                routeChoice.check(R.id.route_vowifi);
            }
            LocalVowifiController lv = bridge.localVowifi();
            LocalVowifiController.State lvState = lv == null ? null : lv.state();
            boolean ready = lvState != null && lvState.imsRegistered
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
        boolean ready = line != null && UiLabels.routeState(line, mode, smsMode, connected) == R.string.route_ready;
        capabilityView.setText(!connected ? R.string.connect_first
            : ready ? (smsMode ? R.string.transport_sms_ready : R.string.transport_call_ready)
            : R.string.transport_unavailable);
        capabilityView.setTextColor(!connected ? ThemeTokens.warning(c)
            : ready ? ThemeTokens.ok(c) : ThemeTokens.error(c));
        if (actionBtn != null) {
            actionBtn.setEnabled(connected && ready && !(smsMode ? bridge.messageBusy() : bridge.hasActiveRemoteCall()));
        }
    }
}
