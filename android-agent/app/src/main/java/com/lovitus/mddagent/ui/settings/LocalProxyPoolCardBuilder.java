package com.lovitus.mddagent.ui.settings;

import android.app.Activity;
import android.app.AlertDialog;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.text.InputType;
import android.view.View;
import android.widget.AdapterView;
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
import com.lovitus.mddagent.ui.common.CardLifecycleGuide;
import com.lovitus.mddagent.ui.common.CardLifecycleGuideView;
import com.lovitus.mddagent.ui.common.InlineErrorBanner;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Material 3 Local Proxy Pool, Subscriptions, Batch Import, Concurrent UDP Speed Test,
 * and Per-SIM (ICCID) Egress / Registration IMEI Binding UI card for SettingsFragment.
 */
final class LocalProxyPoolCardBuilder {
    private LocalProxyPoolCardBuilder() {}

    private static final class CardSlotStatus {
        final String label;
        final StatusBadgeView.Tone tone;
        final String localReaderKey;
        final String readerLabel;

        CardSlotStatus(String label, StatusBadgeView.Tone tone, String localReaderKey, String readerLabel) {
            this.label = label;
            this.tone = tone;
            this.localReaderKey = localReaderKey;
            this.readerLabel = readerLabel;
        }
    }

    static void addCard(Fragment host,
                        Context c,
                        LinearLayout content,
                        AppBridge bridge,
                        LocalVowifiController lv,
                        Runnable onReload) {
        LocalProxyPoolStore poolStore = lv.proxyPool();
        if (poolStore == null) return;

        LocalProxyPoolStore.Snapshot snap = poolStore.snapshot();
        LocalVowifiController.State lvState = lv.state();
        List<UsbReaderArbiter.ReaderSnapshot> readerSnaps = bridge.arbiter() == null
            ? Collections.emptyList() : bridge.arbiter().snapshots();

        LinearLayout card = ThemeTokens.surfaceCard(c);
        card.addView(ThemeTokens.sectionTitle(c, R.string.local_proxy_pool_section));

        if (!snap.healthy) {
            InlineErrorBanner unreadable = new InlineErrorBanner(c);
            unreadable.showError(
                c.getString(R.string.local_proxy_pool_unreadable_banner),
                poolStore.healthError(),
                null, null);
            LinearLayout.LayoutParams ulp = new LinearLayout.LayoutParams(-1, -2);
            ulp.bottomMargin = ThemeTokens.dp(c, 8);
            card.addView(unreadable, ulp);
        }

        TextView subtitle = ThemeTokens.text(c, c.getString(R.string.local_proxy_pool_subtitle), 12f);
        subtitle.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams subLp = new LinearLayout.LayoutParams(-1, -2);
        subLp.bottomMargin = ThemeTokens.dp(c, 8);
        card.addView(subtitle, subLp);

        // 1. Current Local SIM (ICCID) -> Egress & Mandatory Registration IMEI Binding Box
        LinearLayout bindBox = ThemeTokens.slateCard(c);

        List<String> targetCardIds = new ArrayList<>();
        List<String> targetCardLabels = new ArrayList<>();

        // Include every attached LOCAL_OWNED reader's observed ICCID first
        for (UsbReaderArbiter.ReaderSnapshot rs : readerSnaps) {
            if (!rs.attached || rs.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) continue;
            LocalVowifiController.SimIdentity obs = lv.simForReader(rs.readerKey);
            String cid = obs == null ? "" : obs.iccid.trim();
            if (!cid.isEmpty() && !targetCardIds.contains(cid)) {
                String carrierTag = (obs.efSpn != null && !obs.efSpn.trim().isEmpty()) ? (obs.efSpn.trim() + " · ") : "";
                targetCardIds.add(cid);
                targetCardLabels.add(c.getString(R.string.local_proxy_card_target, carrierTag + UiLabels.middleIccid(cid)));
            }
        }
        LocalVowifiController.SimIdentity activeSim = lvState.simIdentity;
        String activeCardId = activeSim == null ? "" : activeSim.iccid.trim();
        if (!activeCardId.isEmpty() && !targetCardIds.contains(activeCardId)) {
            String carrierTag = (activeSim.efSpn != null && !activeSim.efSpn.trim().isEmpty()) ? (activeSim.efSpn.trim() + " · ") : "";
            targetCardIds.add(activeCardId);
            targetCardLabels.add(c.getString(R.string.local_proxy_card_target, carrierTag + UiLabels.middleIccid(activeCardId)));
        }

        List<String> extraSavedIds = new ArrayList<>();
        for (String cid : snap.cardBindings.keySet()) {
            if (!cid.isEmpty() && !targetCardIds.contains(cid)) {
                extraSavedIds.add(cid);
            }
        }
        Collections.sort(extraSavedIds);
        for (String cid : extraSavedIds) {
            targetCardIds.add(cid);
            targetCardLabels.add(c.getString(R.string.local_proxy_saved_card_target, UiLabels.middleIccid(cid)));
        }
        targetCardIds.add("");
        targetCardLabels.add(c.getString(R.string.local_proxy_default_target));

        int initialCardIdx = targetCardIds.size() > 1 && !targetCardIds.get(0).isEmpty() ? 0 : (targetCardIds.size() - 1);

        TextView linkedReaderBanner = ThemeTokens.text(c, "", 12f);
        linkedReaderBanner.setTypeface(null, Typeface.BOLD);
        linkedReaderBanner.setTextColor(ThemeTokens.tonalTealText(c));
        linkedReaderBanner.setBackground(ThemeTokens.rounded(c, ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c), 10, 1));
        linkedReaderBanner.setPadding(ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 6));
        linkedReaderBanner.setSingleLine(false);
        linkedReaderBanner.setVisibility(View.GONE);
        LinearLayout.LayoutParams lrlp = new LinearLayout.LayoutParams(-1, -2);
        lrlp.bottomMargin = ThemeTokens.dp(c, 6);
        bindBox.addView(linkedReaderBanner, lrlp);

        Spinner targetCardSpinner = new Spinner(c);
        ArrayAdapter<String> cardAdapter = new ArrayAdapter<>(c, android.R.layout.simple_spinner_item, targetCardLabels);
        cardAdapter.setDropDownViewResource(android.R.layout.simple_spinner_dropdown_item);
        targetCardSpinner.setAdapter(cardAdapter);
        targetCardSpinner.setSelection(initialCardIdx, false);
        bindBox.addView(targetCardSpinner, new LinearLayout.LayoutParams(-1, -2));

        TextView egressLbl = ThemeTokens.text(c, c.getString(R.string.local_proxy_egress_label), 12f);
        egressLbl.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
        elp.topMargin = ThemeTokens.dp(c, 6);
        bindBox.addView(egressLbl, elp);

        List<String> optionIds = new ArrayList<>();
        List<String> optionLabels = new ArrayList<>();
        optionIds.add(LocalProxyPoolStore.MODE_DIRECT);
        optionLabels.add(c.getString(R.string.local_proxy_direct_option));
        for (int i = 0; i < snap.profiles.size(); i++) {
            LocalProxyPoolStore.ProxyProfile p = snap.profiles.get(i);
            optionIds.add(p.id);
            optionLabels.add(p.name + " (" + p.redactedSummary() + ")");
        }

        Spinner proxySpinner = new Spinner(c);
        ArrayAdapter<String> spAdapter = new ArrayAdapter<>(c, android.R.layout.simple_spinner_item, optionLabels);
        spAdapter.setDropDownViewResource(android.R.layout.simple_spinner_dropdown_item);
        proxySpinner.setAdapter(spAdapter);
        bindBox.addView(proxySpinner, new LinearLayout.LayoutParams(-1, -2));

        // Portrait-friendly stacked IMEI input + Generate / Preset Default row
        EditText imeiInput = ThemeTokens.outlinedInput(c, bindBox, 0, R.string.local_proxy_imei_hint,
            InputType.TYPE_CLASS_NUMBER, true, "");

        LinearLayout imeiBtns = ThemeTokens.horizontalRow(c, 4, 4);
        MaterialButton genImeiBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_generate_imei));
        genImeiBtn.setOnClickListener(v -> imeiInput.setText(LocalProxyPoolStore.generateValidImei()));
        ThemeTokens.addWeighted(imeiBtns, genImeiBtn, 0);

        MaterialButton presetImeiBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.guide_preset_default_imei));
        presetImeiBtn.setOnClickListener(v -> imeiInput.setText(LocalProxyPoolStore.PRESET_DEFAULT_IMEI));
        ThemeTokens.addWeighted(imeiBtns, presetImeiBtn, 8);
        bindBox.addView(imeiBtns);

        boolean zh = CardLifecycleGuideView.isZh(c);
        Runnable syncFormForSelectedCard = () -> {
            int cIdx = Math.max(0, Math.min(targetCardIds.size() - 1, targetCardSpinner.getSelectedItemPosition()));
            String chosenCard = targetCardIds.get(cIdx);
            LocalProxyPoolStore.CardBinding cb = chosenCard.isEmpty() ? null : snap.cardBindings.get(chosenCard);
            String boundImei = (cb != null && !cb.imei.isEmpty()) ? cb.imei : snap.defaultImei;
            String boundProxy = cb != null ? cb.proxyId : snap.defaultProxyId;
            imeiInput.setText(boundImei);
            int pIdx = optionIds.indexOf(boundProxy);
            proxySpinner.setSelection(pIdx >= 0 ? pIdx : 0, false);

            UsbReaderArbiter.ReaderSnapshot linked = findMatchingLocalReader(readerSnaps, lv, chosenCard);
            if (linked != null) {
                CardLifecycleGuide.GuideModel g = CardLifecycleGuide.deriveForReader(
                    CardLifecycleGuideView.buildInput(bridge, linked.readerKey, linked.label, linked, linked.hasPermission),
                    zh);
                String rName = linked.label.isEmpty() ? linked.readerKey : linked.label;
                linkedReaderBanner.setText(c.getString(R.string.guide_linked_reader_banner, rName, g.pillLabel));
                linkedReaderBanner.setVisibility(View.VISIBLE);
            } else {
                linkedReaderBanner.setVisibility(View.GONE);
            }
        };
        syncFormForSelectedCard.run();
        targetCardSpinner.setOnItemSelectedListener(new AdapterView.OnItemSelectedListener() {
            private boolean first = true;
            @Override
            public void onItemSelected(AdapterView<?> parent, View view, int position, long id) {
                if (first) {
                    first = false;
                    return;
                }
                syncFormForSelectedCard.run();
            }
            @Override
            public void onNothingSelected(AdapterView<?> parent) {}
        });

        boolean storageUnrecoverable = lvState != null && lvState.policyStorageUnrecoverable;
        if (storageUnrecoverable) {
            TextView corruptWarn = ThemeTokens.text(c, c.getString(R.string.guide_policy_storage_unrecoverable_msg), 12f);
            corruptWarn.setTextColor(ThemeTokens.error(c));
            corruptWarn.setSingleLine(false);
            LinearLayout.LayoutParams cwLp = new LinearLayout.LayoutParams(-1, -2);
            cwLp.topMargin = ThemeTokens.dp(c, 8);
            bindBox.addView(corruptWarn, cwLp);
        }

        MaterialButton saveAndStartBtn = ThemeTokens.primaryButton(c,
            c.getString(storageUnrecoverable ? R.string.guide_policy_storage_unrecoverable_btn : R.string.guide_save_and_start_vowifi), 0);
        saveAndStartBtn.setSingleLine(false);
        saveAndStartBtn.setMaxLines(2);
        LinearLayout.LayoutParams sblp = new LinearLayout.LayoutParams(-1, -2);
        sblp.topMargin = ThemeTokens.dp(c, 8);
        if (storageUnrecoverable) {
            saveAndStartBtn.setEnabled(false);
            saveAndStartBtn.setOnClickListener(null);
        } else {
            saveAndStartBtn.setOnClickListener(v -> saveBindingAndApply(
                host, c, bridge, lv, poolStore, targetCardIds, targetCardSpinner, imeiInput, optionIds, proxySpinner, true, onReload));
        }
        bindBox.addView(saveAndStartBtn, sblp);

        MaterialButton saveOnlyBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.guide_save_only_binding));
        saveOnlyBtn.setSingleLine(false);
        saveOnlyBtn.setMaxLines(2);
        LinearLayout.LayoutParams solp = new LinearLayout.LayoutParams(-1, -2);
        solp.topMargin = ThemeTokens.dp(c, 6);
        saveOnlyBtn.setOnClickListener(v -> saveBindingAndApply(
            host, c, bridge, lv, poolStore, targetCardIds, targetCardSpinner, imeiInput, optionIds, proxySpinner, false, onReload));
        bindBox.addView(saveOnlyBtn, solp);

        // Saved SIM (ICCID) -> Egress & Registration IMEI bindings cards (2-line portrait + live slot badge)
        boolean hasDefaultBinding = !LocalProxyPoolStore.MODE_DIRECT.equals(snap.defaultProxyId)
            || !LocalProxyPoolStore.PRESET_DEFAULT_IMEI.equals(snap.defaultImei);
        if (!snap.cardBindings.isEmpty() || hasDefaultBinding) {
            TextView savedHdr = ThemeTokens.text(c, c.getString(R.string.local_proxy_saved_bindings_label), 12f);
            savedHdr.setTypeface(null, Typeface.BOLD);
            savedHdr.setTextColor(ThemeTokens.textSecondary(c));
            LinearLayout.LayoutParams shLp = new LinearLayout.LayoutParams(-1, -2);
            shLp.topMargin = ThemeTokens.dp(c, 10);
            shLp.bottomMargin = ThemeTokens.dp(c, 4);
            bindBox.addView(savedHdr, shLp);

            List<String> sortedCardIds = new ArrayList<>(snap.cardBindings.keySet());
            Collections.sort(sortedCardIds);
            for (final String boundCardId : sortedCardIds) {
                LocalProxyPoolStore.CardBinding cb = snap.cardBindings.get(boundCardId);
                if (cb == null) continue;
                LocalProxyPoolStore.ProxyProfile prof = snap.findProfile(cb.proxyId);
                String targetDesc = LocalProxyPoolStore.MODE_DIRECT.equals(cb.proxyId)
                    ? c.getString(R.string.local_proxy_direct_tag)
                    : (prof != null ? prof.name : ("Missing: " + cb.proxyId));
                String effectiveCardImei = cb.imei.isEmpty() ? snap.defaultImei : cb.imei;

                CardSlotStatus slotStatus = resolveSlotStatus(c, readerSnaps, lv, lvState, boundCardId);

                LinearLayout rowCard = ThemeTokens.card(c, ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), 10, 10, 6);
                LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
                rlp.bottomMargin = ThemeTokens.dp(c, 6);
                rowCard.setLayoutParams(rlp);

                LinearLayout line1 = ThemeTokens.horizontalRow(c, 0, 2);
                TextView idTv = ThemeTokens.text(c, "ICCID " + UiLabels.middleIccid(boundCardId), 12.5f);
                idTv.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
                line1.addView(idTv, new LinearLayout.LayoutParams(0, -2, 1f));

                StatusBadgeView statusBadge = new StatusBadgeView(c);
                statusBadge.setBadge(slotStatus.label, slotStatus.tone);
                line1.addView(statusBadge);
                rowCard.addView(line1);

                TextView line2 = ThemeTokens.text(c, targetDesc + " · IMEI " + effectiveCardImei, 11.5f);
                line2.setTypeface(Typeface.MONOSPACE);
                line2.setTextColor(ThemeTokens.textSecondary(c));
                line2.setSingleLine(false);
                rowCard.addView(line2);

                LinearLayout actionsRow = ThemeTokens.horizontalRow(c, 6, 0);
                if (!slotStatus.localReaderKey.isEmpty() && !storageUnrecoverable) {
                    MaterialButton reconBtn = ThemeTokens.chip(c, 0, c.getString(R.string.guide_card_reconnect_btn),
                        ThemeTokens.tonalTealText(c), ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c), () ->
                            bridge.ioExecutor().execute(() -> {
                                LocalVowifiController.ApplyResult res = null;
                                Exception err = null;
                                try {
                                    LocalVowifiController.State liveSt = lv.state();
                                    if (liveSt != null && liveSt.policyStorageUnrecoverable) {
                                        throw new IllegalStateException(c.getString(R.string.guide_policy_storage_unrecoverable_msg));
                                    }
                                    res = lv.applyConfigAndReconnect(slotStatus.localReaderKey, boundCardId, true);
                                } catch (Exception ex) {
                                    err = ex;
                                }
                                showApplyResult(host, c, bridge, lv, res, err, true, onReload);
                            }));
                    actionsRow.addView(reconBtn);
                }

                MaterialButton editBind = ThemeTokens.chip(c, 0, c.getString(R.string.local_proxy_edit_btn),
                    ThemeTokens.textPrimary(c), ThemeTokens.bgPage(c), ThemeTokens.strokeCard(c), () -> {
                        int idx = targetCardIds.indexOf(boundCardId);
                        if (idx >= 0) {
                            targetCardSpinner.setSelection(idx, false);
                            syncFormForSelectedCard.run();
                            imeiInput.requestFocus();
                        }
                    });
                LinearLayout.LayoutParams eblp = new LinearLayout.LayoutParams(-2, -2);
                if (actionsRow.getChildCount() > 0) eblp.setMarginStart(ThemeTokens.dp(c, 6));
                actionsRow.addView(editBind, eblp);

                MaterialButton delBind = ThemeTokens.chip(c, 0, c.getString(R.string.esim_remove),
                    ThemeTokens.error(c), ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), () ->
                        bridge.ioExecutor().execute(() -> {
                            poolStore.removeCardBinding(boundCardId);
                            Activity act = host.getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (host.isAdded()) onReload.run(); });
                        }));
                LinearLayout.LayoutParams dblp = new LinearLayout.LayoutParams(-2, -2);
                dblp.setMarginStart(ThemeTokens.dp(c, 6));
                actionsRow.addView(delBind, dblp);
                rowCard.addView(actionsRow);

                bindBox.addView(rowCard);
            }
            if (hasDefaultBinding) {
                LocalProxyPoolStore.ProxyProfile defProf = snap.findProfile(snap.defaultProxyId);
                String defDesc = LocalProxyPoolStore.MODE_DIRECT.equals(snap.defaultProxyId)
                    ? c.getString(R.string.local_proxy_direct_tag)
                    : (defProf != null ? defProf.name : ("Missing: " + snap.defaultProxyId));
                String defImeiSuffix = " · IMEI " + snap.defaultImei;

                LinearLayout row = ThemeTokens.horizontalRow(c, 4, 2);
                TextView tv = ThemeTokens.text(c, c.getString(R.string.local_proxy_default_short) + " → " + defDesc + defImeiSuffix, 12f);
                tv.setTypeface(Typeface.MONOSPACE);
                tv.setSingleLine(false);
                row.addView(tv, new LinearLayout.LayoutParams(0, -2, 1f));

                MaterialButton delDef = ThemeTokens.chip(c, 0, c.getString(R.string.esim_remove),
                    ThemeTokens.textSecondary(c), ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), () ->
                        bridge.ioExecutor().execute(() -> {
                            poolStore.removeCardBinding("");
                            Activity act = host.getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (host.isAdded()) onReload.run(); });
                        }));
                row.addView(delDef);
                bindBox.addView(row);
            }
        }
        card.addView(bindBox);

        // 2. Proxy Pool Action Bar (2x2 portrait-safe grid: Add, Batch Import, Add Subscription, Speed Test All)
        TextView poolTitle = ThemeTokens.text(c, c.getString(R.string.local_proxy_pool_list_label), 13.5f);
        poolTitle.setTypeface(null, Typeface.BOLD);
        LinearLayout.LayoutParams ptlp = new LinearLayout.LayoutParams(-1, -2);
        ptlp.topMargin = ThemeTokens.dp(c, 10);
        ptlp.bottomMargin = ThemeTokens.dp(c, 6);
        card.addView(poolTitle, ptlp);

        LinearLayout actionRow1 = ThemeTokens.horizontalRow(c, 0, 6);
        MaterialButton addProxyBtn = ThemeTokens.tonalButton(c, c.getString(R.string.local_proxy_add_btn), 0);
        addProxyBtn.setSingleLine(false);
        addProxyBtn.setMaxLines(2);
        addProxyBtn.setOnClickListener(v -> openProxyEditorDialog(host, c, bridge, lv, poolStore, null, onReload));
        ThemeTokens.addWeighted(actionRow1, addProxyBtn, 0);

        MaterialButton batchImportBtn = ThemeTokens.tonalButton(c, c.getString(R.string.local_proxy_batch_import_btn), 0);
        batchImportBtn.setSingleLine(false);
        batchImportBtn.setMaxLines(2);
        batchImportBtn.setOnClickListener(v -> openBatchImportDialog(host, c, bridge, lv, poolStore, onReload));
        ThemeTokens.addWeighted(actionRow1, batchImportBtn, 8);
        card.addView(actionRow1);

        LinearLayout actionRow2 = ThemeTokens.horizontalRow(c, 0, 6);
        MaterialButton addSubBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_add_sub_btn));
        addSubBtn.setSingleLine(false);
        addSubBtn.setMaxLines(2);
        addSubBtn.setOnClickListener(v -> openAddSubscriptionDialog(host, c, bridge, lv, poolStore, snap, onReload));
        ThemeTokens.addWeighted(actionRow2, addSubBtn, 0);

        MaterialButton speedTestAllBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_batch_test_btn));
        speedTestAllBtn.setSingleLine(false);
        speedTestAllBtn.setMaxLines(2);
        speedTestAllBtn.setEnabled(!snap.profiles.isEmpty());
        ThemeTokens.addWeighted(actionRow2, speedTestAllBtn, 8);
        card.addView(actionRow2);

        TextView batchTestStatusTv = ThemeTokens.text(c, "", 12f);
        batchTestStatusTv.setVisibility(View.GONE);
        LinearLayout.LayoutParams btsLp = new LinearLayout.LayoutParams(-1, -2);
        btsLp.bottomMargin = ThemeTokens.dp(c, 4);
        card.addView(batchTestStatusTv, btsLp);

        // 3. Proxy Subscriptions Section (when any subscription exists)
        if (!snap.subscriptions.isEmpty()) {
            TextView subHdr = ThemeTokens.text(c, c.getString(R.string.local_proxy_subs_label), 12.5f);
            subHdr.setTypeface(null, Typeface.BOLD);
            subHdr.setTextColor(ThemeTokens.textSecondary(c));
            LinearLayout.LayoutParams sHdrLp = new LinearLayout.LayoutParams(-1, -2);
            sHdrLp.topMargin = ThemeTokens.dp(c, 6);
            sHdrLp.bottomMargin = ThemeTokens.dp(c, 4);
            card.addView(subHdr, sHdrLp);

            for (LocalProxyPoolStore.SubscriptionSource sub : snap.subscriptions) {
                card.addView(buildSubscriptionRow(host, c, bridge, lv, poolStore, snap, sub, onReload));
            }
        }

        // 4. Proxy Pool Items
        Map<String, TextView> probeViewsById = new LinkedHashMap<>();
        if (snap.profiles.isEmpty()) {
            TextView emptyTv = ThemeTokens.text(c, c.getString(R.string.local_proxy_pool_empty), 12.5f);
            emptyTv.setTextColor(ThemeTokens.textSecondary(c));
            card.addView(emptyTv);
        } else {
            for (LocalProxyPoolStore.ProxyProfile profile : snap.profiles) {
                card.addView(buildProfileRow(host, c, bridge, lv, poolStore, profile, probeViewsById, onReload));
            }
        }

        speedTestAllBtn.setOnClickListener(v -> runBatchSpeedTest(
            host, c, bridge, lv, snap.profiles, speedTestAllBtn, batchTestStatusTv, probeViewsById));

        content.addView(card);
    }

    private static UsbReaderArbiter.ReaderSnapshot findMatchingLocalReader(
            List<UsbReaderArbiter.ReaderSnapshot> readerSnaps,
            LocalVowifiController lv,
            String cardId) {
        if (cardId == null || cardId.isEmpty()) return null;
        for (UsbReaderArbiter.ReaderSnapshot rs : readerSnaps) {
            if (!rs.attached || rs.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED) continue;
            LocalVowifiController.SimIdentity sim = lv.simForReader(rs.readerKey);
            if (sim != null && cardId.equals(sim.iccid.trim())) {
                return rs;
            }
        }
        return null;
    }

    private static CardSlotStatus resolveSlotStatus(Context c,
                                                    List<UsbReaderArbiter.ReaderSnapshot> readerSnaps,
                                                    LocalVowifiController lv,
                                                    LocalVowifiController.State lvState,
                                                    String cardId) {
        for (UsbReaderArbiter.ReaderSnapshot rs : readerSnaps) {
            if (!rs.attached) continue;
            LocalVowifiController.SimIdentity sim = lv.simForReader(rs.readerKey);
            if (sim == null || !cardId.equals(sim.iccid.trim())) continue;
            String rLabel = rs.label.isEmpty() ? rs.readerKey : rs.label;
            if (rs.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED) {
                return new CardSlotStatus(c.getString(R.string.guide_card_status_shared), StatusBadgeView.Tone.INFO, "", rLabel);
            }
            if (rs.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                boolean owns = rs.readerKey.equals(lvState.readerKey) || lvState.readerKey.isEmpty();
                if (owns && lvState.imsRegistered) {
                    return new CardSlotStatus(c.getString(R.string.guide_card_status_ready), StatusBadgeView.Tone.OK, rs.readerKey, rLabel);
                }
                if (owns && lvState.registrationState == LocalVowifiController.RegistrationState.REGISTERING) {
                    return new CardSlotStatus(c.getString(R.string.guide_card_status_registering), StatusBadgeView.Tone.INFO, rs.readerKey, rLabel);
                }
                if (owns && lvState.reconnecting) {
                    return new CardSlotStatus(c.getString(R.string.guide_card_status_retrying), StatusBadgeView.Tone.WARNING, rs.readerKey, rLabel);
                }
                if (owns && lvState.registrationState == LocalVowifiController.RegistrationState.FAILED) {
                    return new CardSlotStatus(c.getString(R.string.guide_card_status_failed), StatusBadgeView.Tone.ERROR, rs.readerKey, rLabel);
                }
                return new CardSlotStatus(c.getString(R.string.guide_card_status_stopped), StatusBadgeView.Tone.WARNING, rs.readerKey, rLabel);
            }
        }
        return new CardSlotStatus(c.getString(R.string.guide_card_status_absent), StatusBadgeView.Tone.NEUTRAL, "", "");
    }

    private static void saveBindingAndApply(Fragment host,
                                            Context c,
                                            AppBridge bridge,
                                            LocalVowifiController lv,
                                            LocalProxyPoolStore poolStore,
                                            List<String> targetCardIds,
                                            Spinner targetCardSpinner,
                                            EditText imeiInput,
                                            List<String> optionIds,
                                            Spinner proxySpinner,
                                            boolean startIfStopped,
                                            Runnable onReload) {
        int cIdx = Math.max(0, Math.min(targetCardIds.size() - 1, targetCardSpinner.getSelectedItemPosition()));
        final String chosenCardId = targetCardIds.get(cIdx);
        final String enteredImei = imeiInput.getText().toString().trim();
        int idx = Math.max(0, Math.min(optionIds.size() - 1, proxySpinner.getSelectedItemPosition()));
        final String chosenProxyId = optionIds.get(idx);

        bridge.ioExecutor().execute(() -> {
            LocalVowifiController.ApplyResult applied = null;
            Exception err = null;
            boolean fromApply = false;
            try {
                if (startIfStopped) {
                    LocalVowifiController.State liveSt = lv.state();
                    if (liveSt != null && liveSt.policyStorageUnrecoverable) {
                        throw new IllegalStateException(c.getString(R.string.guide_policy_storage_unrecoverable_msg));
                    }
                }
                poolStore.saveLocalBinding(chosenCardId, enteredImei, chosenProxyId);
                if (startIfStopped) {
                    fromApply = true;
                    try {
                        applied = lv.applyConfigAndReconnect("", chosenCardId, true);
                    } catch (Exception applyEx) {
                        err = applyEx;
                    }
                } else {
                    applied = LocalVowifiController.ApplyResult.SAVED_ONLY;
                }
            } catch (Exception saveEx) {
                err = saveEx;
            }
            showApplyResult(host, c, bridge, lv, applied, err, fromApply, onReload);
        });
    }

    private static void showApplyResult(Fragment host,
                                        Context c,
                                        AppBridge bridge,
                                        LocalVowifiController lv,
                                        LocalVowifiController.ApplyResult applied,
                                        Exception err,
                                        boolean fromApply,
                                        Runnable onReload) {
        int toastRes = R.string.local_proxy_binding_saved;
        String errMsg = null;
        if (err != null) {
            LocalVowifiController.State cur = lv.state();
            if (fromApply && cur != null && cur.reconnecting && !cur.permanentFailure && cur.nextRetryAtMs > 0) {
                toastRes = R.string.guide_apply_applied_toast;
            } else {
                errMsg = err.getMessage();
            }
        } else if (applied == LocalVowifiController.ApplyResult.APPLIED) {
            toastRes = R.string.guide_apply_applied_toast;
        } else if (applied == LocalVowifiController.ApplyResult.DEFERRED_BUSY) {
            toastRes = R.string.guide_apply_deferred_busy_toast;
        } else if (applied == LocalVowifiController.ApplyResult.DEFERRED_HOLDOFF) {
            toastRes = R.string.guide_apply_deferred_holdoff_toast;
        } else if (applied == LocalVowifiController.ApplyResult.PERMANENT_BLOCKED) {
            toastRes = R.string.guide_apply_permanent_blocked_toast;
        } else if (applied == LocalVowifiController.ApplyResult.SUPERSEDED) {
            toastRes = R.string.guide_apply_superseded_toast;
        } else if (applied == LocalVowifiController.ApplyResult.NO_MATCHING_LOCAL_READER) {
            toastRes = R.string.guide_apply_no_reader_toast;
        } else {
            toastRes = R.string.guide_apply_saved_only_toast;
        }
        final int finalToast = toastRes;
        final String finalErr = errMsg;
        Activity act = host.getActivity();
        if (act != null) {
            act.runOnUiThread(() -> {
                if (!host.isAdded()) return;
                if (finalErr != null && !finalErr.isEmpty()) {
                    bridge.showError(finalErr);
                } else {
                    Toast.makeText(c, finalToast, Toast.LENGTH_SHORT).show();
                }
                onReload.run();
            });
        }
    }

    private static View buildSubscriptionRow(Fragment host,
                                             Context c,
                                             AppBridge bridge,
                                             LocalVowifiController lv,
                                             LocalProxyPoolStore poolStore,
                                             LocalProxyPoolStore.Snapshot snap,
                                             LocalProxyPoolStore.SubscriptionSource sub,
                                             Runnable onReload) {
        LinearLayout rowCard = ThemeTokens.card(c, ThemeTokens.bgPage(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
        rlp.bottomMargin = ThemeTokens.dp(c, 6);
        rowCard.setLayoutParams(rlp);

        LinearLayout top = ThemeTokens.horizontalRow(c, 0, 2);
        TextView nameTv = ThemeTokens.text(c, sub.name, 14f);
        nameTv.setTypeface(null, Typeface.BOLD);
        nameTv.setSingleLine(false);
        top.addView(nameTv, new LinearLayout.LayoutParams(0, -2, 1f));

        StatusBadgeView countBadge = new StatusBadgeView(c);
        countBadge.setBadge(c.getString(R.string.local_proxy_sub_node_count, sub.nodeCount), StatusBadgeView.Tone.INFO);
        top.addView(countBadge);
        rowCard.addView(top);

        TextView urlTv = ThemeTokens.text(c, sub.redactedUrl(), 11.5f);
        urlTv.setTypeface(Typeface.MONOSPACE);
        urlTv.setTextColor(ThemeTokens.textSecondary(c));
        urlTv.setSingleLine(false);
        rowCard.addView(urlTv);

        if (!sub.updatedAt.isEmpty()) {
            TextView updTv = ThemeTokens.text(c, sub.updatedAt, 11f);
            updTv.setTextColor(ThemeTokens.textSecondary(c));
            rowCard.addView(updTv);
        }
        if (!sub.lastError.isEmpty()) {
            TextView errTv = ThemeTokens.text(c, sub.lastError, 11.5f);
            errTv.setTextColor(ThemeTokens.error(c));
            errTv.setSingleLine(false);
            rowCard.addView(errTv);
        }

        LinearLayout btns = ThemeTokens.horizontalRow(c, 6, 0);
        MaterialButton syncBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_sub_sync_btn));
        syncBtn.setOnClickListener(v -> triggerSubscriptionSyncWithRouteChoice(host, c, bridge, lv, poolStore, snap, sub, syncBtn, onReload));
        ThemeTokens.addWeighted(btns, syncBtn, 0);

        MaterialButton delBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.esim_remove));
        delBtn.setTextColor(ThemeTokens.error(c));
        delBtn.setOnClickListener(v -> bridge.ioExecutor().execute(() -> {
            try {
                LocalProxyPoolStore.DeleteSubscriptionResult res = poolStore.deleteSubscription(sub.id);
                Activity act = host.getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!host.isAdded()) return;
                        Toast.makeText(c, c.getString(R.string.local_proxy_sub_removed_kept, res.removedNodes, res.keptBoundNodes),
                            Toast.LENGTH_SHORT).show();
                        onReload.run();
                    });
                }
            } catch (Exception ex) {
                Activity act = host.getActivity();
                if (act != null) act.runOnUiThread(() -> { if (host.isAdded()) bridge.showError(ex.getMessage()); });
            }
        }));
        ThemeTokens.addWeighted(btns, delBtn, 8);
        rowCard.addView(btns);
        return rowCard;
    }

    private static void triggerSubscriptionSyncWithRouteChoice(Fragment host,
                                                               Context c,
                                                               AppBridge bridge,
                                                               LocalVowifiController lv,
                                                               LocalProxyPoolStore poolStore,
                                                               LocalProxyPoolStore.Snapshot snap,
                                                               LocalProxyPoolStore.SubscriptionSource sub,
                                                               MaterialButton syncBtn,
                                                               Runnable onReload) {
        if (snap.profiles.isEmpty()) {
            executeSubscriptionSync(host, c, bridge, lv, poolStore, sub, null, syncBtn, onReload);
            return;
        }
        List<String> labels = new ArrayList<>();
        List<LocalProxyPoolStore.ProxyProfile> routes = new ArrayList<>();
        labels.add(c.getString(R.string.local_proxy_direct_option));
        routes.add(null);
        for (LocalProxyPoolStore.ProxyProfile p : snap.profiles) {
            labels.add(p.name + " (" + p.redactedSummary() + ")");
            routes.add(p);
        }
        new AlertDialog.Builder(c)
            .setTitle(R.string.local_proxy_sub_route_label)
            .setItems(labels.toArray(new String[0]), (d, which) -> {
                LocalProxyPoolStore.ProxyProfile chosen = (which >= 0 && which < routes.size()) ? routes.get(which) : null;
                executeSubscriptionSync(host, c, bridge, lv, poolStore, sub, chosen, syncBtn, onReload);
            })
            .setNegativeButton(R.string.cancel, null)
            .show();
    }

    private static void executeSubscriptionSync(Fragment host,
                                                Context c,
                                                AppBridge bridge,
                                                LocalVowifiController lv,
                                                LocalProxyPoolStore poolStore,
                                                LocalProxyPoolStore.SubscriptionSource sub,
                                                LocalProxyPoolStore.ProxyProfile dialVia,
                                                MaterialButton syncBtn,
                                                Runnable onReload) {
        syncBtn.setEnabled(false);
        syncBtn.setText(R.string.local_proxy_sub_syncing);
        final long capturedRevision = sub.revision;
        bridge.proxyExecutor().execute(() -> {
            String errMsg = null;
            boolean deletedDiscarded = false;
            int count = 0;
            int skipped = 0;
            try {
                JSONObject req = new JSONObject();
                req.put("action", "fetch_subscription");
                req.put("url", sub.url);
                req.put("sub_id", sub.id);
                if (dialVia != null) {
                    req.put("dial_via", dialVia.toClientProxyJson());
                }
                JSONObject resp = lv.proxyPoolOp(req);
                if (!resp.optBoolean("ok", false)) {
                    String rawErr = resp.optString("error", "Subscription sync failed");
                    boolean recorded = true;
                    String persistNote = null;
                    try {
                        recorded = poolStore.recordSubscriptionError(sub.id, capturedRevision, rawErr);
                    } catch (RuntimeException persistEx) {
                        persistNote = persistEx.getMessage();
                    }
                    if (recorded) {
                        errMsg = persistNote == null || persistNote.isEmpty()
                            ? rawErr : (rawErr + " (" + persistNote + ")");
                    } else {
                        deletedDiscarded = true;
                    }
                } else {
                    List<LocalProxyPoolStore.ProxyProfile> parsed = parseProfilesArray(resp.optJSONArray("profiles"));
                    skipped = resp.optInt("skipped", 0);
                    poolStore.syncExistingSubscription(sub.id, capturedRevision, sub.name, sub.url, parsed);
                    count = parsed.size();
                }
            } catch (LocalProxyPoolStore.SubscriptionDeletedException deletedEx) {
                deletedDiscarded = true;
            } catch (Exception ex) {
                String rawErr = ex.getMessage() == null ? "Subscription sync failed" : ex.getMessage();
                boolean recorded = true;
                String persistNote = null;
                try {
                    recorded = poolStore.recordSubscriptionError(sub.id, capturedRevision, rawErr);
                } catch (RuntimeException persistEx) {
                    persistNote = persistEx.getMessage();
                }
                if (recorded) {
                    errMsg = persistNote == null || persistNote.isEmpty()
                        ? rawErr : (rawErr + " (" + persistNote + ")");
                } else {
                    deletedDiscarded = true;
                }
            } finally {
                final String finalErr = errMsg;
                final boolean finalDiscarded = deletedDiscarded;
                final int finalCount = count;
                final int finalSkipped = skipped;
                Activity act = host.getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!host.isAdded()) return;
                        syncBtn.setEnabled(true);
                        syncBtn.setText(R.string.local_proxy_sub_sync_btn);
                        if (finalDiscarded) {
                            Toast.makeText(c, R.string.local_proxy_sub_deleted_discarded, Toast.LENGTH_SHORT).show();
                        } else if (finalErr != null && !finalErr.isEmpty()) {
                            bridge.showError(finalErr);
                        } else {
                            Toast.makeText(c, c.getString(R.string.local_proxy_sub_synced_ok, finalCount, finalSkipped),
                                Toast.LENGTH_SHORT).show();
                        }
                        onReload.run();
                    });
                }
            }
        });
    }

    private static View buildProfileRow(Fragment host,
                                        Context c,
                                        AppBridge bridge,
                                        LocalVowifiController lv,
                                        LocalProxyPoolStore poolStore,
                                        LocalProxyPoolStore.ProxyProfile profile,
                                        Map<String, TextView> probeViewsById,
                                        Runnable onReload) {
        LinearLayout rowCard = ThemeTokens.card(c, ThemeTokens.bgPage(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
        rlp.topMargin = ThemeTokens.dp(c, 6);
        rowCard.setLayoutParams(rlp);

        LinearLayout top = ThemeTokens.horizontalRow(c, 0, 2);
        TextView nameTv = ThemeTokens.text(c, profile.name, 14f);
        nameTv.setTypeface(null, Typeface.BOLD);
        nameTv.setSingleLine(false);
        top.addView(nameTv, new LinearLayout.LayoutParams(0, -2, 1f));

        if (!profile.subscriptionId.isEmpty()) {
            StatusBadgeView subBadge = new StatusBadgeView(c);
            subBadge.setBadge(c.getString(R.string.local_proxy_sub_tag), StatusBadgeView.Tone.NEUTRAL);
            LinearLayout.LayoutParams sblp = new LinearLayout.LayoutParams(-2, -2);
            sblp.setMarginEnd(ThemeTokens.dp(c, 4));
            top.addView(subBadge, sblp);
        }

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
        summaryTv.setSingleLine(false);
        rowCard.addView(summaryTv);

        TextView probeResultTv = ThemeTokens.text(c, "", 12f);
        probeResultTv.setSingleLine(false);
        probeResultTv.setVisibility(View.GONE);
        rowCard.addView(probeResultTv);
        probeViewsById.put(profile.id, probeResultTv);

        LinearLayout btns = ThemeTokens.horizontalRow(c, 6, 0);
        MaterialButton testBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_test_btn));
        testBtn.setSingleLine(false);
        testBtn.setMaxLines(2);
        testBtn.setOnClickListener(v -> runProxyProbe(host, c, bridge, lv, profile, testBtn, probeResultTv));
        ThemeTokens.addWeighted(btns, testBtn, 0);

        MaterialButton editBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.local_proxy_edit_btn));
        editBtn.setSingleLine(false);
        editBtn.setMaxLines(2);
        editBtn.setOnClickListener(v -> openProxyEditorDialog(host, c, bridge, lv, poolStore, profile, onReload));
        ThemeTokens.addWeighted(btns, editBtn, 6);

        MaterialButton delBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.esim_remove));
        delBtn.setSingleLine(false);
        delBtn.setMaxLines(2);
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

    private static void runBatchSpeedTest(Fragment host,
                                          Context c,
                                          AppBridge bridge,
                                          LocalVowifiController lv,
                                          List<LocalProxyPoolStore.ProxyProfile> profiles,
                                          MaterialButton triggerBtn,
                                          TextView summaryTv,
                                          Map<String, TextView> probeViewsById) {
        if (profiles.isEmpty()) return;
        triggerBtn.setEnabled(false);
        summaryTv.setVisibility(View.VISIBLE);
        summaryTv.setTextColor(ThemeTokens.textSecondary(c));
        summaryTv.setText(R.string.local_proxy_batch_testing);
        for (TextView tv : probeViewsById.values()) {
            tv.setVisibility(View.VISIBLE);
            tv.setTextColor(ThemeTokens.textSecondary(c));
            tv.setText(R.string.local_proxy_testing);
        }

        bridge.proxyExecutor().execute(() -> {
            JSONObject resp = null;
            String errMsg = null;
            try {
                JSONArray arr = new JSONArray();
                for (LocalProxyPoolStore.ProxyProfile p : profiles) {
                    arr.put(p.toClientProxyJson());
                }
                JSONObject req = new JSONObject();
                req.put("action", "batch_test");
                req.put("profiles", arr);
                req.put("check_exit", true);
                resp = lv.proxyPoolOp(req);
                if (!resp.optBoolean("ok", false)) {
                    errMsg = resp.optString("error", "Batch speed test failed");
                }
            } catch (Exception ex) {
                errMsg = ex.getMessage() == null ? "Batch speed test failed" : ex.getMessage();
            }
            final JSONObject finalResp = resp;
            final String finalErr = errMsg;
            Activity act = host.getActivity();
            if (act != null) {
                act.runOnUiThread(() -> {
                    if (!host.isAdded()) return;
                    triggerBtn.setEnabled(true);
                    if (finalErr != null && !finalErr.isEmpty()) {
                        summaryTv.setTextColor(ThemeTokens.error(c));
                        summaryTv.setText(finalErr);
                        return;
                    }
                    JSONObject results = finalResp == null ? null : finalResp.optJSONObject("results");
                    int okCount = 0;
                    for (LocalProxyPoolStore.ProxyProfile p : profiles) {
                        TextView out = probeViewsById.get(p.id);
                        JSONObject r = results == null ? null : results.optJSONObject(p.id);
                        boolean ok = r != null && r.optBoolean("ok", false);
                        if (ok) okCount++;
                        if (out != null) {
                            out.setVisibility(View.VISIBLE);
                            out.setTextColor(ok ? ThemeTokens.ok(c) : ThemeTokens.error(c));
                            out.setText(formatProbeResult(c, r));
                        }
                    }
                    summaryTv.setTextColor(okCount > 0 ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
                    summaryTv.setText(c.getString(R.string.local_proxy_batch_test_done, okCount, profiles.size()));
                });
            }
        });
    }

    private static String formatProbeResult(Context c, JSONObject res) {
        if (res == null) {
            return c.getString(R.string.local_proxy_test_failed, "no result");
        }
        if (res.optBoolean("ok", false)) {
            long ms = Math.max(1L, res.optLong("latency_ms", 1L));
            String loc = res.optString("exit_country").trim();
            String ip = res.optString("exit_ip").trim();
            String extra = "";
            if (!loc.isEmpty()) extra += " · Exit: " + loc;
            if (!ip.isEmpty()) extra += " (" + ip + ")";
            return c.getString(R.string.local_proxy_test_ok, ms, extra);
        }
        return c.getString(R.string.local_proxy_test_failed, res.optString("error", "UDP test failed"));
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

        bridge.proxyExecutor().execute(() -> {
            String msg;
            boolean ok = false;
            try {
                JSONObject res = lv.testProxyProfile(profile, true);
                ok = res.optBoolean("ok", false);
                msg = formatProbeResult(c, res);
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

    private static void openBatchImportDialog(Fragment host,
                                              Context c,
                                              AppBridge bridge,
                                              LocalVowifiController lv,
                                              LocalProxyPoolStore poolStore,
                                              Runnable onReload) {
        ScrollView scroll = new ScrollView(c);
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10));
        scroll.addView(box);

        EditText payloadIn = ThemeTokens.outlinedInput(c, box, 0, R.string.local_proxy_batch_payload_hint,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_MULTI_LINE, false, "");
        payloadIn.setMinLines(4);
        payloadIn.setMaxLines(8);

        MaterialButton pasteBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.paste_from_clipboard));
        pasteBtn.setOnClickListener(v -> pasteClipboardInto(c, payloadIn));
        box.addView(pasteBtn);

        EditText prefixIn = ThemeTokens.outlinedInput(c, box, 0, R.string.local_proxy_batch_prefix_hint,
            InputType.TYPE_CLASS_TEXT, true, "");

        TextView statusTv = ThemeTokens.text(c, "", 12f);
        statusTv.setSingleLine(false);
        statusTv.setVisibility(View.GONE);
        box.addView(statusTv);

        AlertDialog dialog = new AlertDialog.Builder(c)
            .setTitle(R.string.local_proxy_batch_dialog_title)
            .setView(scroll)
            .setPositiveButton(R.string.local_proxy_batch_import_action, null)
            .setNegativeButton(R.string.cancel, null)
            .create();

        dialog.setOnShowListener(d -> dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener(v -> {
            String rawPayload = payloadIn.getText().toString().trim();
            String prefix = prefixIn.getText().toString().trim();
            if (rawPayload.isEmpty()) {
                statusTv.setVisibility(View.VISIBLE);
                statusTv.setTextColor(ThemeTokens.error(c));
                statusTv.setText(R.string.local_proxy_batch_payload_hint);
                return;
            }
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(false);
            statusTv.setVisibility(View.VISIBLE);
            statusTv.setTextColor(ThemeTokens.textSecondary(c));
            statusTv.setText(R.string.local_proxy_sub_syncing);

            bridge.proxyExecutor().execute(() -> {
                String errMsg = null;
                int added = 0;
                int updated = 0;
                int skipped = 0;
                try {
                    JSONObject req = new JSONObject();
                    req.put("action", "parse_batch");
                    req.put("payload", rawPayload);
                    if (!prefix.isEmpty()) req.put("name_prefix", prefix);
                    JSONObject resp = lv.proxyPoolOp(req);
                    if (!resp.optBoolean("ok", false)) {
                        errMsg = resp.optString("error", "Unable to parse proxy batch");
                    } else {
                        List<LocalProxyPoolStore.ProxyProfile> parsed = parseProfilesArray(resp.optJSONArray("profiles"));
                        skipped = resp.optInt("skipped", 0);
                        LocalProxyPoolStore.ImportBatchResult res = poolStore.importBatchProfiles(parsed);
                        added = res.added;
                        updated = res.updated;
                    }
                } catch (Exception ex) {
                    errMsg = ex.getMessage() == null ? "Batch import failed" : ex.getMessage();
                }
                final String finalErr = errMsg;
                final int finalAdded = added;
                final int finalUpdated = updated;
                final int finalSkipped = skipped;
                Activity act = host.getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!host.isAdded()) return;
                        dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(true);
                        if (finalErr != null && !finalErr.isEmpty()) {
                            statusTv.setVisibility(View.VISIBLE);
                            statusTv.setTextColor(ThemeTokens.error(c));
                            statusTv.setText(finalErr);
                            return;
                        }
                        dialog.dismiss();
                        Toast.makeText(c, c.getString(R.string.local_proxy_batch_import_ok, finalAdded, finalUpdated, finalSkipped),
                            Toast.LENGTH_SHORT).show();
                        onReload.run();
                    });
                }
            });
        }));
        dialog.show();
    }

    private static void openAddSubscriptionDialog(Fragment host,
                                                  Context c,
                                                  AppBridge bridge,
                                                  LocalVowifiController lv,
                                                  LocalProxyPoolStore poolStore,
                                                  LocalProxyPoolStore.Snapshot snap,
                                                  Runnable onReload) {
        ScrollView scroll = new ScrollView(c);
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10));
        scroll.addView(box);

        EditText nameIn = ThemeTokens.outlinedInput(c, box, 0, R.string.local_proxy_sub_name_hint,
            InputType.TYPE_CLASS_TEXT, true, "");

        EditText urlIn = ThemeTokens.outlinedInput(c, box, 0, R.string.local_proxy_sub_url_hint,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI, true, "");

        MaterialButton pasteBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.paste_from_clipboard));
        pasteBtn.setOnClickListener(v -> pasteClipboardInto(c, urlIn));
        box.addView(pasteBtn);

        TextView routeLbl = ThemeTokens.text(c, c.getString(R.string.local_proxy_sub_route_label), 12f);
        routeLbl.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams rllp = new LinearLayout.LayoutParams(-1, -2);
        rllp.topMargin = ThemeTokens.dp(c, 8);
        box.addView(routeLbl, rllp);

        List<String> routeLabels = new ArrayList<>();
        List<LocalProxyPoolStore.ProxyProfile> routeProfiles = new ArrayList<>();
        routeLabels.add(c.getString(R.string.local_proxy_direct_option));
        routeProfiles.add(null);
        for (LocalProxyPoolStore.ProxyProfile p : snap.profiles) {
            routeLabels.add(p.name + " (" + p.redactedSummary() + ")");
            routeProfiles.add(p);
        }
        Spinner routeSpinner = new Spinner(c);
        ArrayAdapter<String> routeAdapter = new ArrayAdapter<>(c, android.R.layout.simple_spinner_item, routeLabels);
        routeAdapter.setDropDownViewResource(android.R.layout.simple_spinner_dropdown_item);
        routeSpinner.setAdapter(routeAdapter);
        box.addView(routeSpinner, new LinearLayout.LayoutParams(-1, -2));

        TextView statusTv = ThemeTokens.text(c, "", 12f);
        statusTv.setSingleLine(false);
        statusTv.setVisibility(View.GONE);
        box.addView(statusTv);

        AlertDialog dialog = new AlertDialog.Builder(c)
            .setTitle(R.string.local_proxy_sub_dialog_title)
            .setView(scroll)
            .setPositiveButton(R.string.local_proxy_sub_sync_btn, null)
            .setNegativeButton(R.string.cancel, null)
            .create();

        dialog.setOnShowListener(d -> dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener(v -> {
            String subName = nameIn.getText().toString().trim();
            String subUrl = urlIn.getText().toString().trim();
            if (!subUrl.startsWith("https://")) {
                statusTv.setVisibility(View.VISIBLE);
                statusTv.setTextColor(ThemeTokens.error(c));
                statusTv.setText(R.string.local_proxy_sub_url_hint);
                return;
            }
            int rIdx = routeSpinner.getSelectedItemPosition();
            final LocalProxyPoolStore.ProxyProfile dialVia = (rIdx >= 0 && rIdx < routeProfiles.size())
                ? routeProfiles.get(rIdx) : null;

            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(false);
            statusTv.setVisibility(View.VISIBLE);
            statusTv.setTextColor(ThemeTokens.textSecondary(c));
            statusTv.setText(R.string.local_proxy_sub_syncing);

            bridge.proxyExecutor().execute(() -> {
                String errMsg = null;
                int count = 0;
                int skipped = 0;
                try {
                    JSONObject req = new JSONObject();
                    req.put("action", "fetch_subscription");
                    req.put("url", subUrl);
                    if (dialVia != null) {
                        req.put("dial_via", dialVia.toClientProxyJson());
                    }
                    JSONObject resp = lv.proxyPoolOp(req);
                    if (!resp.optBoolean("ok", false)) {
                        errMsg = resp.optString("error", "Subscription fetch failed");
                    } else {
                        List<LocalProxyPoolStore.ProxyProfile> parsed = parseProfilesArray(resp.optJSONArray("profiles"));
                        skipped = resp.optInt("skipped", 0);
                        poolStore.syncSubscription("", subName, subUrl, parsed);
                        count = parsed.size();
                    }
                } catch (Exception ex) {
                    errMsg = ex.getMessage() == null ? "Subscription fetch failed" : ex.getMessage();
                }
                final String finalErr = errMsg;
                final int finalCount = count;
                final int finalSkipped = skipped;
                Activity act = host.getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!host.isAdded()) return;
                        dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(true);
                        if (finalErr != null && !finalErr.isEmpty()) {
                            statusTv.setVisibility(View.VISIBLE);
                            statusTv.setTextColor(ThemeTokens.error(c));
                            statusTv.setText(finalErr);
                            return;
                        }
                        dialog.dismiss();
                        Toast.makeText(c, c.getString(R.string.local_proxy_sub_synced_ok, finalCount, finalSkipped),
                            Toast.LENGTH_SHORT).show();
                        onReload.run();
                    });
                }
            });
        }));
        dialog.show();
    }

    private static List<LocalProxyPoolStore.ProxyProfile> parseProfilesArray(JSONArray arr) {
        List<LocalProxyPoolStore.ProxyProfile> out = new ArrayList<>();
        if (arr == null) return out;
        for (int i = 0; i < arr.length(); i++) {
            LocalProxyPoolStore.ProxyProfile p = LocalProxyPoolStore.ProxyProfile.fromJson(arr.optJSONObject(i));
            if (p != null) out.add(p);
        }
        return out;
    }

    private static void pasteClipboardInto(Context c, EditText target) {
        ClipboardManager cm = c.getSystemService(ClipboardManager.class);
        if (cm != null && cm.getPrimaryClip() != null && cm.getPrimaryClip().getItemCount() > 0) {
            CharSequence clip = cm.getPrimaryClip().getItemAt(0).coerceToText(c);
            if (clip != null && clip.length() > 0) {
                target.setText(clip.toString().trim());
                return;
            }
        }
        Toast.makeText(c, R.string.clipboard_empty, Toast.LENGTH_SHORT).show();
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
        pasteBtn.setOnClickListener(v -> pasteClipboardInto(c, valueIn));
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
                existing == null ? "" : existing.subscriptionId,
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
        b.setMinHeight(ThemeTokens.dp(c, 48));
        b.setMinimumHeight(ThemeTokens.dp(c, 48));
        b.setBackgroundTintList(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
            new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
        b.setTextColor(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
            new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
    }
}
