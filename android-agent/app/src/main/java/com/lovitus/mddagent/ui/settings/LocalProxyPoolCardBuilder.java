package com.lovitus.mddagent.ui.settings;

import android.app.Activity;
import android.app.AlertDialog;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.text.InputType;
import android.view.View;
import android.widget.ArrayAdapter;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.Spinner;
import android.widget.TextView;
import android.widget.Toast;

import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;

import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;
import java.util.Map;

/**
 * Material 3 Local Proxy Pool & Per-IMEI/SIM Proxy Binding UI card for SettingsFragment.
 */
final class LocalProxyPoolCardBuilder {
    private LocalProxyPoolCardBuilder() {}

    static void addCard(Fragment host,
                        Context c,
                        LinearLayout content,
                        AppBridge bridge,
                        LocalVowifiController lv,
                        Runnable onReload) {
        LocalProxyPoolStore poolStore = lv.proxyPool();
        if (poolStore == null) return;

        LocalProxyPoolStore.Snapshot snap = poolStore.snapshot();
        LocalVowifiController.SimIdentity sim = lv.state().simIdentity;
        String activeCardId = sim == null ? "" : sim.iccid.trim();

        LinearLayout card = ThemeTokens.surfaceCard(c);
        card.addView(ThemeTokens.sectionTitle(c, R.string.local_proxy_pool_section));

        TextView subtitle = ThemeTokens.text(c, c.getString(R.string.local_proxy_pool_subtitle), 12f);
        subtitle.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams subLp = new LinearLayout.LayoutParams(-1, -2);
        subLp.bottomMargin = ThemeTokens.dp(c, 8);
        card.addView(subtitle, subLp);

        // 1. Current Local SIM / IMEI -> Proxy Binding Box
        LinearLayout bindBox = ThemeTokens.slateCard(c);
        String cardTargetText;
        if (!activeCardId.isEmpty()) {
            String carrierTag = (sim.efSpn != null && !sim.efSpn.trim().isEmpty()) ? (sim.efSpn.trim() + " · ") : "";
            cardTargetText = c.getString(R.string.local_proxy_card_target, carrierTag + UiLabels.middleIccid(activeCardId));
        } else {
            cardTargetText = c.getString(R.string.local_proxy_default_target);
        }
        TextView targetLbl = ThemeTokens.text(c, cardTargetText, 12.5f);
        targetLbl.setTypeface(null, Typeface.BOLD);
        bindBox.addView(targetLbl);

        LocalProxyPoolStore.CardBinding currentCardBind = activeCardId.isEmpty() ? null : snap.cardBindings.get(activeCardId);
        String cardSpecificImei = (currentCardBind != null && !currentCardBind.imei.isEmpty())
            ? currentCardBind.imei : "";
        String initialImei = !cardSpecificImei.isEmpty() ? cardSpecificImei : snap.defaultImei;
        String initialProxyId;
        if (!cardSpecificImei.isEmpty() && snap.imeiBindings.containsKey(cardSpecificImei)) {
            initialProxyId = snap.imeiBindings.get(cardSpecificImei);
        } else if (currentCardBind != null && !currentCardBind.proxyId.isEmpty()) {
            initialProxyId = currentCardBind.proxyId;
        } else if (!initialImei.isEmpty() && snap.imeiBindings.containsKey(initialImei)) {
            initialProxyId = snap.imeiBindings.get(initialImei);
        } else {
            initialProxyId = snap.defaultProxyId;
        }

        LinearLayout imeiRow = ThemeTokens.horizontalRow(c, 4, 4);
        LinearLayout imeiWrap = new LinearLayout(c);
        imeiWrap.setOrientation(LinearLayout.VERTICAL);
        EditText imeiInput = ThemeTokens.outlinedInput(c, imeiWrap, 0, R.string.local_proxy_imei_hint,
            InputType.TYPE_CLASS_NUMBER, true, initialImei);
        imeiRow.addView(imeiWrap, new LinearLayout.LayoutParams(0, -2, 1f));

        MaterialButton genImeiBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_generate_imei));
        genImeiBtn.setOnClickListener(v -> imeiInput.setText(LocalProxyPoolStore.generateValidImei()));
        LinearLayout.LayoutParams genLp = new LinearLayout.LayoutParams(-2, -2);
        genLp.setMarginStart(ThemeTokens.dp(c, 8));
        imeiRow.addView(genImeiBtn, genLp);
        bindBox.addView(imeiRow);

        TextView egressLbl = ThemeTokens.text(c, c.getString(R.string.local_proxy_egress_label), 12f);
        egressLbl.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
        elp.topMargin = ThemeTokens.dp(c, 6);
        bindBox.addView(egressLbl, elp);

        List<String> optionIds = new ArrayList<>();
        List<String> optionLabels = new ArrayList<>();
        optionIds.add(LocalProxyPoolStore.MODE_DIRECT);
        optionLabels.add(c.getString(R.string.local_proxy_direct_option));
        int selectedIdx = 0;
        for (int i = 0; i < snap.profiles.size(); i++) {
            LocalProxyPoolStore.ProxyProfile p = snap.profiles.get(i);
            optionIds.add(p.id);
            optionLabels.add(p.name + " (" + p.redactedSummary() + ")");
            if (p.id.equals(initialProxyId)) {
                selectedIdx = optionIds.size() - 1;
            }
        }

        Spinner proxySpinner = new Spinner(c);
        ArrayAdapter<String> spAdapter = new ArrayAdapter<>(c, android.R.layout.simple_spinner_item, optionLabels);
        spAdapter.setDropDownViewResource(android.R.layout.simple_spinner_dropdown_item);
        proxySpinner.setAdapter(spAdapter);
        proxySpinner.setSelection(selectedIdx, false);
        bindBox.addView(proxySpinner, new LinearLayout.LayoutParams(-1, -2));

        MaterialButton saveBindBtn = ThemeTokens.tonalButton(c, c.getString(R.string.local_proxy_save_binding), 0);
        LinearLayout.LayoutParams sblp = new LinearLayout.LayoutParams(-1, -2);
        sblp.topMargin = ThemeTokens.dp(c, 8);
        saveBindBtn.setOnClickListener(v -> {
            String enteredImei = imeiInput.getText().toString().trim();
            int idx = Math.max(0, Math.min(optionIds.size() - 1, proxySpinner.getSelectedItemPosition()));
            String chosenProxyId = optionIds.get(idx);
            bridge.ioExecutor().execute(() -> {
                try {
                    poolStore.saveLocalBinding(activeCardId, enteredImei, chosenProxyId);
                    Activity act = host.getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (!host.isAdded()) return;
                            Toast.makeText(c, R.string.local_proxy_binding_saved, Toast.LENGTH_SHORT).show();
                            onReload.run();
                        });
                    }
                } catch (Exception ex) {
                    Activity act = host.getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> { if (host.isAdded()) bridge.showError(ex.getMessage()); });
                    }
                }
            });
        });
        bindBox.addView(saveBindBtn, sblp);

        // Display saved IMEI -> Proxy bindings table
        if (!snap.imeiBindings.isEmpty()) {
            TextView savedHdr = ThemeTokens.text(c, c.getString(R.string.local_proxy_saved_bindings_label), 11.5f);
            savedHdr.setTextColor(ThemeTokens.textSecondary(c));
            LinearLayout.LayoutParams shLp = new LinearLayout.LayoutParams(-1, -2);
            shLp.topMargin = ThemeTokens.dp(c, 8);
            bindBox.addView(savedHdr, shLp);

            for (Map.Entry<String, String> entry : snap.imeiBindings.entrySet()) {
                final String boundImei = entry.getKey();
                final String boundPid = entry.getValue();
                LocalProxyPoolStore.ProxyProfile prof = snap.findProfile(boundPid);
                String targetDesc = LocalProxyPoolStore.MODE_DIRECT.equals(boundPid)
                    ? c.getString(R.string.local_proxy_direct_tag)
                    : (prof != null ? prof.name : ("Missing: " + boundPid));

                LinearLayout row = ThemeTokens.horizontalRow(c, 4, 2);
                TextView tv = ThemeTokens.text(c, "IMEI " + boundImei + " → " + targetDesc, 12f);
                tv.setTypeface(Typeface.MONOSPACE);
                row.addView(tv, new LinearLayout.LayoutParams(0, -2, 1f));

                MaterialButton delBind = ThemeTokens.chip(c, 0, c.getString(R.string.esim_remove),
                    ThemeTokens.textSecondary(c), ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), () ->
                        bridge.ioExecutor().execute(() -> {
                            poolStore.removeImeiBinding(boundImei);
                            Activity act = host.getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (host.isAdded()) onReload.run(); });
                        }));
                row.addView(delBind);
                bindBox.addView(row);
            }
        }
        card.addView(bindBox);

        // 2. Proxy Pool Library Header + Add Button
        LinearLayout poolHdr = ThemeTokens.horizontalRow(c, 10, 6);
        TextView poolTitle = ThemeTokens.text(c, c.getString(R.string.local_proxy_pool_list_label), 13.5f);
        poolTitle.setTypeface(null, Typeface.BOLD);
        poolHdr.addView(poolTitle, new LinearLayout.LayoutParams(0, -2, 1f));

        MaterialButton addProxyBtn = ThemeTokens.tonalButton(c, c.getString(R.string.local_proxy_add_btn), 0);
        addProxyBtn.setOnClickListener(v -> openProxyEditorDialog(host, c, bridge, lv, poolStore, null, onReload));
        poolHdr.addView(addProxyBtn);
        card.addView(poolHdr);

        // 3. Proxy Pool Items
        if (snap.profiles.isEmpty()) {
            TextView emptyTv = ThemeTokens.text(c, c.getString(R.string.local_proxy_pool_empty), 12.5f);
            emptyTv.setTextColor(ThemeTokens.textSecondary(c));
            card.addView(emptyTv);
        } else {
            for (LocalProxyPoolStore.ProxyProfile profile : snap.profiles) {
                card.addView(buildProfileRow(host, c, bridge, lv, poolStore, profile, onReload));
            }
        }

        content.addView(card);
    }

    private static View buildProfileRow(Fragment host,
                                        Context c,
                                        AppBridge bridge,
                                        LocalVowifiController lv,
                                        LocalProxyPoolStore poolStore,
                                        LocalProxyPoolStore.ProxyProfile profile,
                                        Runnable onReload) {
        LinearLayout rowCard = ThemeTokens.card(c, ThemeTokens.bgPage(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
        rlp.topMargin = ThemeTokens.dp(c, 6);
        rowCard.setLayoutParams(rlp);

        LinearLayout top = ThemeTokens.horizontalRow(c, 0, 2);
        TextView nameTv = ThemeTokens.text(c, profile.name, 14f);
        nameTv.setTypeface(null, Typeface.BOLD);
        top.addView(nameTv, new LinearLayout.LayoutParams(0, -2, 1f));

        StatusBadgeView kindBadge = new StatusBadgeView(c);
        kindBadge.setBadge(
            LocalProxyPoolStore.TYPE_SOCKS5.equals(profile.type) ? "SOCKS5" : "SING-BOX",
            StatusBadgeView.Tone.INFO
        );
        top.addView(kindBadge);
        rowCard.addView(top);

        TextView summaryTv = ThemeTokens.text(c, profile.redactedSummary(), 12f);
        summaryTv.setTypeface(Typeface.MONOSPACE);
        summaryTv.setTextColor(ThemeTokens.textSecondary(c));
        rowCard.addView(summaryTv);

        TextView probeResultTv = ThemeTokens.text(c, "", 12f);
        probeResultTv.setVisibility(View.GONE);
        rowCard.addView(probeResultTv);

        LinearLayout btns = ThemeTokens.horizontalRow(c, 6, 0);
        MaterialButton testBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_test_btn));
        testBtn.setOnClickListener(v -> runProxyProbe(host, c, bridge, lv, profile, testBtn, probeResultTv));
        ThemeTokens.addWeighted(btns, testBtn, 0);

        MaterialButton editBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_edit_btn));
        editBtn.setOnClickListener(v -> openProxyEditorDialog(host, c, bridge, lv, poolStore, profile, onReload));
        ThemeTokens.addWeighted(btns, editBtn, 6);

        MaterialButton delBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.esim_remove));
        delBtn.setTextColor(ThemeTokens.error(c));
        delBtn.setOnClickListener(v -> bridge.ioExecutor().execute(() -> {
            try {
                poolStore.deleteProfile(profile.id);
                Activity act = host.getActivity();
                if (act != null) act.runOnUiThread(() -> { if (host.isAdded()) onReload.run(); });
            } catch (Exception ex) {
                Activity act = host.getActivity();
                if (act != null) act.runOnUiThread(() -> { if (host.isAdded()) bridge.showError(ex.getMessage()); });
            }
        }));
        ThemeTokens.addWeighted(btns, delBtn, 6);

        rowCard.addView(btns);
        return rowCard;
    }

    private static void runProxyProbe(Fragment host,
                                      Context c,
                                      AppBridge bridge,
                                      LocalVowifiController lv,
                                      LocalProxyPoolStore.ProxyProfile profile,
                                      MaterialButton testBtn,
                                      TextView outView) {
        testBtn.setEnabled(false);
        outView.setVisibility(View.VISIBLE);
        outView.setTextColor(ThemeTokens.textSecondary(c));
        outView.setText(R.string.local_proxy_testing);

        bridge.ioExecutor().execute(() -> {
            String msg;
            boolean ok = false;
            try {
                JSONObject res = lv.testProxyProfile(profile, true);
                ok = res.optBoolean("ok", false);
                if (ok) {
                    long ms = res.optLong("latency_ms", 1);
                    String loc = res.optString("exit_country").trim();
                    String ip = res.optString("exit_ip").trim();
                    String extra = "";
                    if (!loc.isEmpty()) extra += " · Exit: " + loc;
                    if (!ip.isEmpty()) extra += " (" + ip + ")";
                    msg = c.getString(R.string.local_proxy_test_ok, ms, extra);
                } else {
                    msg = c.getString(R.string.local_proxy_test_failed, res.optString("error", "UDP test failed"));
                }
            } catch (Exception ex) {
                msg = c.getString(R.string.local_proxy_test_failed, ex.getMessage() == null ? "error" : ex.getMessage());
            }
            final boolean finalOk = ok;
            final String finalMsg = msg;
            Activity act = host.getActivity();
            if (act != null) {
                act.runOnUiThread(() -> {
                    if (!host.isAdded()) return;
                    testBtn.setEnabled(true);
                    outView.setVisibility(View.VISIBLE);
                    outView.setTextColor(finalOk ? ThemeTokens.ok(c) : ThemeTokens.error(c));
                    outView.setText(finalMsg);
                });
            }
        });
    }

    private static void openProxyEditorDialog(Fragment host,
                                              Context c,
                                              AppBridge bridge,
                                              LocalVowifiController lv,
                                              LocalProxyPoolStore poolStore,
                                              LocalProxyPoolStore.ProxyProfile existing,
                                              Runnable onReload) {
        ScrollView scroll = new ScrollView(c);
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10));
        scroll.addView(box);

        MaterialButtonToggleGroup typeGroup = new MaterialButtonToggleGroup(c);
        typeGroup.setSingleSelection(true);
        typeGroup.setSelectionRequired(true);

        MaterialButton nodeBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_type_node));
        nodeBtn.setId(View.generateViewId());
        nodeBtn.setCheckable(true);
        styleToggle(c, nodeBtn);

        MaterialButton socksBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_type_socks5));
        socksBtn.setId(View.generateViewId());
        socksBtn.setCheckable(true);
        styleToggle(c, socksBtn);

        typeGroup.addView(nodeBtn, new LinearLayout.LayoutParams(0, -2, 1f));
        typeGroup.addView(socksBtn, new LinearLayout.LayoutParams(0, -2, 1f));
        box.addView(typeGroup);

        EditText nameIn = ThemeTokens.outlinedInput(c, box, 0, R.string.local_proxy_name_hint,
            InputType.TYPE_CLASS_TEXT, true, existing == null ? "" : existing.name);

        // Node URI / JSON container
        LinearLayout nodeBox = new LinearLayout(c);
        nodeBox.setOrientation(LinearLayout.VERTICAL);
        EditText valueIn = ThemeTokens.outlinedInput(c, nodeBox, 0, R.string.local_proxy_node_hint,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_MULTI_LINE, false,
            existing == null ? "" : existing.value);
        valueIn.setMinLines(2);
        valueIn.setMaxLines(5);

        MaterialButton pasteBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.paste_from_clipboard));
        pasteBtn.setOnClickListener(v -> {
            ClipboardManager cm = c.getSystemService(ClipboardManager.class);
            if (cm != null && cm.getPrimaryClip() != null && cm.getPrimaryClip().getItemCount() > 0) {
                CharSequence clip = cm.getPrimaryClip().getItemAt(0).coerceToText(c);
                if (clip != null && clip.length() > 0) {
                    valueIn.setText(clip.toString().trim());
                    return;
                }
            }
            Toast.makeText(c, R.string.clipboard_empty, Toast.LENGTH_SHORT).show();
        });
        nodeBox.addView(pasteBtn);
        box.addView(nodeBox);

        // SOCKS5 form container
        LinearLayout socksBox = new LinearLayout(c);
        socksBox.setOrientation(LinearLayout.VERTICAL);
        EditText srvIn = ThemeTokens.outlinedInput(c, socksBox, 0, R.string.local_proxy_server_hint,
            InputType.TYPE_CLASS_TEXT, true, existing == null ? "" : existing.server);
        EditText portIn = ThemeTokens.outlinedInput(c, socksBox, 0, R.string.local_proxy_port_hint,
            InputType.TYPE_CLASS_NUMBER, true,
            existing == null ? "1080" : String.valueOf(existing.port));
        EditText userIn = ThemeTokens.outlinedInput(c, socksBox, 0, R.string.local_proxy_user_hint,
            InputType.TYPE_CLASS_TEXT, true, existing == null ? "" : existing.username);
        EditText passIn = ThemeTokens.outlinedInput(c, socksBox, 0, R.string.local_proxy_pass_hint,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD, true,
            existing == null ? "" : existing.password);
        box.addView(socksBox);

        boolean initialSocks = existing != null && LocalProxyPoolStore.TYPE_SOCKS5.equals(existing.type);
        typeGroup.check(initialSocks ? socksBtn.getId() : nodeBtn.getId());
        nodeBox.setVisibility(initialSocks ? View.GONE : View.VISIBLE);
        socksBox.setVisibility(initialSocks ? View.VISIBLE : View.GONE);

        typeGroup.addOnButtonCheckedListener((g, id, checked) -> {
            if (!checked) return;
            boolean isSocks = id == socksBtn.getId();
            nodeBox.setVisibility(isSocks ? View.GONE : View.VISIBLE);
            socksBox.setVisibility(isSocks ? View.VISIBLE : View.GONE);
        });

        TextView probeTv = ThemeTokens.text(c, "", 12f);
        probeTv.setVisibility(View.GONE);
        box.addView(probeTv);

        java.util.function.Supplier<LocalProxyPoolStore.ProxyProfile> buildDraft = () -> {
            boolean isSocks = typeGroup.getCheckedButtonId() == socksBtn.getId();
            int port = 1080;
            try {
                port = Integer.parseInt(portIn.getText().toString().trim());
            } catch (NumberFormatException ignored) {
                port = 0;
            }
            return new LocalProxyPoolStore.ProxyProfile(
                existing == null ? "" : existing.id,
                nameIn.getText().toString(),
                isSocks ? LocalProxyPoolStore.TYPE_SOCKS5 : LocalProxyPoolStore.TYPE_NODE,
                srvIn.getText().toString(),
                port,
                userIn.getText().toString(),
                passIn.getText().toString(),
                valueIn.getText().toString()
            );
        };

        MaterialButton inlineTestBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_test_btn));
        inlineTestBtn.setOnClickListener(v -> runProxyProbe(host, c, bridge, lv, buildDraft.get(), inlineTestBtn, probeTv));
        LinearLayout.LayoutParams tlp = new LinearLayout.LayoutParams(-1, -2);
        tlp.topMargin = ThemeTokens.dp(c, 8);
        box.addView(inlineTestBtn, tlp);

        AlertDialog dialog = new AlertDialog.Builder(c)
            .setTitle(existing == null ? R.string.local_proxy_dialog_add_title : R.string.local_proxy_dialog_edit_title)
            .setView(scroll)
            .setPositiveButton(R.string.local_proxy_save_btn, null)
            .setNegativeButton(R.string.cancel, null)
            .create();

        dialog.setOnShowListener(d -> dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener(v -> {
            LocalProxyPoolStore.ProxyProfile draft = buildDraft.get();
            bridge.ioExecutor().execute(() -> {
                try {
                    poolStore.upsertProfile(draft);
                    Activity act = host.getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (!host.isAdded()) return;
                            dialog.dismiss();
                            onReload.run();
                        });
                    }
                } catch (Exception ex) {
                    Activity act = host.getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (!host.isAdded()) return;
                            probeTv.setVisibility(View.VISIBLE);
                            probeTv.setTextColor(ThemeTokens.error(c));
                            probeTv.setText(ex.getMessage());
                        });
                    }
                }
            });
        }));
        dialog.show();
    }

    private static void styleToggle(Context c, MaterialButton b) {
        b.setMinHeight(ThemeTokens.dp(c, 44));
        b.setMinimumHeight(ThemeTokens.dp(c, 44));
        b.setBackgroundTintList(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
            new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
        b.setTextColor(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
            new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
    }
}
