package com.lovitus.mddagent.ui.esim;

import android.app.AlertDialog;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.os.Bundle;
import android.text.InputType;
import android.text.TextUtils;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.google.android.material.textfield.TextInputEditText;
import com.google.android.material.textfield.TextInputLayout;
import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.databinding.FragmentEsimBinding;
import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.EmptyStateView;
import com.lovitus.mddagent.ui.common.InlineErrorBanner;
import com.lovitus.mddagent.ui.common.SimChipView;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.List;

/**
 * Dedicated eSIM workspace for Local USB eSIM (LOCAL_OWNED via euicc-go) and Remote Server eSIM.
 * Enforces physical deletion double-confirmation and multi-confirmed notification replay/remove (ESIM_FINAL).
 */
public final class EsimFragment extends Fragment {
    private FragmentEsimBinding binding;
    private AppBridge bridge;

    private boolean remoteSource;
    private boolean loading;
    private String lastReaderKey = "";
    private String lastError = "";
    private String downloadStage = "";
    private LocalEsimController.InventorySnapshot inventory;

    @Override
    public void onAttach(@NonNull Context context) {
        super.onAttach(context);
        if (context instanceof AppBridge) bridge = (AppBridge) context;
    }

    @Nullable
    @Override
    public View onCreateView(@NonNull LayoutInflater inflater, @Nullable ViewGroup container,
                             @Nullable Bundle savedInstanceState) {
        binding = FragmentEsimBinding.inflate(inflater, container, false);
        render();
        triggerLoadIfNeeded(false);
        return binding.getRoot();
    }

    @Override
    public void onDestroyView() {
        super.onDestroyView();
        binding = null;
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        triggerLoadIfNeeded(false);
        render();
    }

    private UsbReaderArbiter.ReaderSnapshot findReader(UsbReaderArbiter.ReaderState desired) {
        if (bridge == null || bridge.arbiter() == null) return null;
        for (UsbReaderArbiter.ReaderSnapshot s : bridge.arbiter().snapshots()) {
            if (s.attached && s.state == desired) return s;
        }
        return null;
    }

    private void triggerLoadIfNeeded(boolean force) {
        if (remoteSource || bridge == null || bridge.localEsim() == null) return;
        UsbReaderArbiter.ReaderSnapshot local = findReader(UsbReaderArbiter.ReaderState.LOCAL_OWNED);
        if (local == null) {
            lastReaderKey = "";
            return;
        }
        if (!force && local.readerKey.equals(lastReaderKey) && (inventory != null || loading)) {
            return;
        }
        lastReaderKey = local.readerKey;
        loading = true;
        lastError = "";
        render();

        final String targetReader = local.readerKey;
        bridge.ioExecutor().execute(() -> {
            try {
                LocalEsimController.InventorySnapshot snap = bridge.localEsim().loadInventory(targetReader);
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!isAdded() || binding == null) return;
                        loading = false;
                        inventory = snap;
                        lastError = "";
                        render();
                    });
                }
            } catch (Exception e) {
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!isAdded() || binding == null) return;
                        loading = false;
                        lastError = e.getMessage() == null ? "Failed to load eSIM inventory" : e.getMessage();
                        render();
                    });
                }
            }
        });
    }

    private void render() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        LinearLayout content = binding.esimContent;
        content.removeAllViews();

        // Source segmented toggle: Local USB eSIM vs Remote Server eSIM
        MaterialButtonToggleGroup sourceToggle = new MaterialButtonToggleGroup(c);
        sourceToggle.setSingleSelection(true);
        sourceToggle.setSelectionRequired(true);
        for (int i = 0; i < 2; i++) {
            MaterialButton b = ThemeTokens.outlinedButton(c,
                getString(i == 0 ? R.string.esim_source_local : R.string.esim_source_remote));
            b.setId(View.generateViewId());
            b.setTag(i);
            b.setCheckable(true);
            b.setMinHeight(ThemeTokens.dp(c, 48));
            b.setMinimumHeight(ThemeTokens.dp(c, 48));
            b.setBackgroundTintList(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
            b.setTextColor(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
            sourceToggle.addView(b, new LinearLayout.LayoutParams(0, -2, 1));
            if ((i == 1) == remoteSource) sourceToggle.check(b.getId());
        }
        sourceToggle.addOnButtonCheckedListener((group, id, checked) -> {
            if (!checked) return;
            View v = group.findViewById(id);
            boolean nextRemote = v != null && Integer.valueOf(1).equals(v.getTag());
            if (nextRemote != remoteSource) {
                remoteSource = nextRemote;
                render();
            }
        });
        LinearLayout.LayoutParams tlp = new LinearLayout.LayoutParams(-1, -2);
        tlp.bottomMargin = ThemeTokens.dp(c, 12);
        content.addView(sourceToggle, tlp);

        if (remoteSource) {
            renderRemoteEsim(c, content);
            return;
        }
        renderLocalEsim(c, content);
    }

    private void renderRemoteEsim(Context c, LinearLayout content) {
        if (!bridge.isLoggedIn() || !bridge.isOnline()) {
            EmptyStateView empty = new EmptyStateView(c);
            empty.bind(R.drawable.ic_mdd_esim,
                getString(R.string.esim_source_remote),
                getString(R.string.esim_remote_empty),
                bridge.isLoggedIn() ? getString(R.string.resume) : getString(R.string.connect),
                () -> {
                    if (bridge.isLoggedIn()) bridge.startAvailability();
                    else bridge.openTab(AppBridge.TAB_HOME);
                });
            content.addView(empty);
            return;
        }
        JSONArray lines = bridge.linesArray();
        if (lines.length() == 0) {
            EmptyStateView empty = new EmptyStateView(c);
            empty.bind(R.drawable.ic_mdd_esim, getString(R.string.no_lines), getString(R.string.directory_empty), null, null);
            content.addView(empty);
            return;
        }
        LinearLayout card = ThemeTokens.surfaceCard(c);
        card.addView(ThemeTokens.sectionTitle(c, R.string.esim_source_remote));
        for (int i = 0; i < lines.length(); i++) {
            JSONObject l = lines.optJSONObject(i);
            if (l == null) continue;
            SimChipView chip = new SimChipView(c);
            String cardId = l.optString("card_id");
            chip.bind(
                l.optString("name", l.optString("id")),
                bridge.middleIccid(cardId),
                getString(l.optBoolean("enabled") ? R.string.esim_profile_enabled : R.string.esim_profile_disabled),
                l.optBoolean("enabled") ? StatusBadgeView.Tone.OK : StatusBadgeView.Tone.NEUTRAL
            );
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-1, -2);
            clp.bottomMargin = ThemeTokens.dp(c, 8);
            card.addView(chip, clp);
        }
        MaterialButton gw = ThemeTokens.tonalButton(c, getString(R.string.gateway), 0);
        gw.setOnClickListener(v -> bridge.openGatewayBrowser());
        card.addView(gw);
        content.addView(card);
    }

    private void renderLocalEsim(Context c, LinearLayout content) {
        UsbReaderArbiter.ReaderSnapshot localReader = findReader(UsbReaderArbiter.ReaderState.LOCAL_OWNED);
        UsbReaderArbiter.ReaderSnapshot remoteReader = findReader(UsbReaderArbiter.ReaderState.REMOTE_SHARED);

        if (localReader == null && remoteReader != null) {
            InlineErrorBanner switchBanner = new InlineErrorBanner(c);
            switchBanner.showWarning(
                getString(R.string.usb_owner_remote),
                getString(R.string.esim_switch_for_local),
                getString(R.string.usb_switch_to_local),
                () -> {
                    AgentService svc = bridge.service();
                    if (svc != null) {
                        svc.switchReaderMode(remoteReader.readerKey, UsbReaderArbiter.OwnerMode.LOCAL_OWNED, false,
                            s -> triggerLoadIfNeeded(true),
                            err -> bridge.showError(err.getMessage()));
                    }
                });
            LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(-1, -2);
            blp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(switchBanner, blp);
        } else if (localReader == null) {
            EmptyStateView empty = new EmptyStateView(c);
            empty.bind(R.drawable.ic_mdd_esim,
                getString(R.string.esim_source_local),
                getString(R.string.esim_need_local_reader),
                getString(R.string.readers),
                () -> bridge.openTab(AppBridge.TAB_READERS));
            LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
            elp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(empty, elp);
        }

        if (!lastError.isEmpty()) {
            InlineErrorBanner errBanner = new InlineErrorBanner(c);
            errBanner.showError(getString(R.string.not_available), lastError,
                localReader == null ? null : getString(R.string.retry),
                localReader == null ? null : () -> triggerLoadIfNeeded(true));
            LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(-1, -2);
            blp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(errBanner, blp);
        }

        if (!downloadStage.isEmpty()) {
            InlineErrorBanner prog = new InlineErrorBanner(c);
            prog.showInfo(getString(R.string.esim_download_button), downloadStage, null, null);
            LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(-1, -2);
            plp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(prog, plp);
        }

        // EID & Download Header Card
        if (localReader != null) {
            LinearLayout headerCard = ThemeTokens.tonalCard(c);
            LinearLayout row = ThemeTokens.horizontalRow(c, 0, 6);
            String eid = inventory == null ? "" : inventory.eid;
            MaterialButton eidPill = ThemeTokens.chip(c, R.drawable.ic_mdd_copy,
                getString(R.string.esim_eid_label, eid.isEmpty() ? getString(loading ? R.string.connecting : R.string.unknown) : bridge.middleIccid(eid)),
                ThemeTokens.tonalTealText(c), ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c),
                () -> {
                    if (!eid.isEmpty()) bridge.copyToClipboard("EID", eid);
                });
            eidPill.setId(R.id.esim_eid_pill);
            row.addView(eidPill, new LinearLayout.LayoutParams(0, -2, 1));

            MaterialButton refreshBtn = ThemeTokens.chip(c, R.drawable.ic_mdd_refresh, getString(R.string.refresh),
                ThemeTokens.textPrimary(c), ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c),
                () -> triggerLoadIfNeeded(true));
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-2, -2);
            rlp.setMarginStart(ThemeTokens.dp(c, 8));
            row.addView(refreshBtn, rlp);
            headerCard.addView(row);

            if (inventory != null && !inventory.defaultSmdp.isEmpty()) {
                TextView smdp = ThemeTokens.text(c, getString(R.string.esim_smdp_default, inventory.defaultSmdp), 12f);
                smdp.setTextColor(ThemeTokens.textSecondary(c));
                headerCard.addView(smdp);
            }

            MaterialButton downloadBtn = ThemeTokens.primaryButton(c, getString(R.string.esim_download_button), R.drawable.ic_mdd_add);
            downloadBtn.setId(R.id.esim_download_btn);
            downloadBtn.setEnabled(!loading);
            LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(-1, -2);
            dlp.topMargin = ThemeTokens.dp(c, 8);
            downloadBtn.setOnClickListener(v -> openDownloadDialog(c, localReader.readerKey, eid));
            headerCard.addView(downloadBtn, dlp);
            content.addView(headerCard);

            // Profiles Section
            LinearLayout profCard = ThemeTokens.surfaceCard(c);
            profCard.setId(R.id.esim_profile_list);
            profCard.addView(ThemeTokens.sectionTitle(c, R.string.esim_profiles_section));
            if (inventory == null || inventory.profiles.isEmpty()) {
                TextView empty = ThemeTokens.text(c,
                    getString(loading ? R.string.connecting : R.string.esim_profiles_empty), 13.5f);
                empty.setTextColor(ThemeTokens.textSecondary(c));
                profCard.addView(empty);
            } else {
                for (LocalEsimController.EsimProfileItem p : inventory.profiles) {
                    profCard.addView(buildProfileCard(c, localReader.readerKey, eid, p));
                }
            }
            content.addView(profCard);
        }

        // Retained Notifications Queue (always visible even when reader is detached so retained notifications can be replayed!)
        LinearLayout notifCard = ThemeTokens.surfaceCard(c);
        notifCard.setId(R.id.esim_notifications_list);
        notifCard.addView(ThemeTokens.sectionTitle(c, R.string.esim_notifications_section));
        List<LocalEsimNotificationStore.RetainedNotification> notifications = inventory != null
            ? inventory.notifications
            : (bridge.localEsim() == null ? java.util.Collections.emptyList()
                : bridge.localEsim().notificationStore().listNotifications(""));
        if (notifications.isEmpty()) {
            TextView empty = ThemeTokens.text(c, getString(R.string.esim_notifications_empty), 13f);
            empty.setTextColor(ThemeTokens.textSecondary(c));
            notifCard.addView(empty);
        } else {
            String readerKey = localReader == null ? "" : localReader.readerKey;
            for (LocalEsimNotificationStore.RetainedNotification n : notifications) {
                notifCard.addView(buildNotificationCard(c, readerKey, n));
            }
        }
        content.addView(notifCard);
    }

    private View buildProfileCard(Context c, String readerKey, String eid, LocalEsimController.EsimProfileItem p) {
        LinearLayout card = ThemeTokens.card(c, ThemeTokens.bgElevated(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        LinearLayout top = ThemeTokens.horizontalRow(c, 0, 4);
        LinearLayout left = new LinearLayout(c);
        left.setOrientation(LinearLayout.VERTICAL);

        TextView name = ThemeTokens.text(c, p.displayName(), 14.5f);
        name.setTypeface(null, Typeface.BOLD);
        name.setSingleLine(true);
        name.setEllipsize(TextUtils.TruncateAt.END);
        left.addView(name);

        if (!p.serviceProviderName.isEmpty() && !p.serviceProviderName.equals(p.displayName())) {
            TextView spn = ThemeTokens.text(c, p.serviceProviderName, 12f);
            spn.setTextColor(ThemeTokens.textSecondary(c));
            left.addView(spn);
        }
        TextView iccidTv = ThemeTokens.text(c, p.iccid, 11.5f);
        iccidTv.setTypeface(Typeface.MONOSPACE);
        iccidTv.setTextColor(ThemeTokens.textSecondary(c));
        iccidTv.setOnClickListener(v -> bridge.copyToClipboard("ICCID", p.iccid));
        left.addView(iccidTv);
        top.addView(left, new LinearLayout.LayoutParams(0, -2, 1));

        StatusBadgeView badge = new StatusBadgeView(c);
        badge.setBadge(
            getString(p.isEnabled() ? R.string.esim_profile_enabled : R.string.esim_profile_disabled),
            p.isEnabled() ? StatusBadgeView.Tone.OK : StatusBadgeView.Tone.NEUTRAL);
        top.addView(badge);
        card.addView(top);

        LinearLayout btns = ThemeTokens.horizontalRow(c, 6, 0);
        MaterialButton toggleBtn = ThemeTokens.tonalButton(c,
            getString(p.isEnabled() ? R.string.esim_disable : R.string.esim_enable), 0);
        toggleBtn.setOnClickListener(v -> runEsimAction(() -> {
            bridge.localEsim().setProfileEnabled(readerKey, p.iccid, !p.isEnabled());
        }));
        ThemeTokens.addWeighted(btns, toggleBtn, 0);

        MaterialButton delBtn = ThemeTokens.dangerButton(c, getString(R.string.esim_delete), R.drawable.ic_mdd_delete);
        delBtn.setOnClickListener(v -> {
            if (p.isEnabled()) {
                bridge.showError(getString(R.string.esim_delete_disable_first));
                return;
            }
            // Double confirmation required for Physical Deletion (ESIM_FINAL)
            bridge.showConfirm(getString(R.string.esim_delete_confirm_1, p.displayName(), bridge.middleIccid(p.iccid)),
                () -> bridge.showConfirm(getString(R.string.esim_delete_confirm_2, bridge.middleIccid(p.iccid)),
                    () -> runEsimAction(() -> bridge.localEsim().deleteProfile(readerKey, p.iccid, eid))));
        });
        ThemeTokens.addWeighted(btns, delBtn, 8);
        card.addView(btns);
        return card;
    }

    private View buildNotificationCard(Context c, String readerKey, LocalEsimNotificationStore.RetainedNotification n) {
        LinearLayout card = ThemeTokens.card(c, ThemeTokens.bgElevated(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        TextView title = ThemeTokens.text(c,
            getString(R.string.esim_notif_seq, n.sequenceNumber, n.event, bridge.middleIccid(n.iccid)), 13.5f);
        title.setTypeface(null, Typeface.BOLD);
        card.addView(title);

        if (!n.address.isEmpty()) {
            TextView addr = ThemeTokens.text(c, n.address, 12f);
            addr.setTextColor(ThemeTokens.textSecondary(c));
            card.addView(addr);
        }
        if (!n.lastError.isEmpty()) {
            TextView err = ThemeTokens.text(c, n.lastError, 12f);
            err.setTextColor(ThemeTokens.error(c));
            card.addView(err);
        }

        LinearLayout btns = ThemeTokens.horizontalRow(c, 8, 0);
        MaterialButton replayBtn = ThemeTokens.tonalButton(c, getString(R.string.esim_replay), R.drawable.ic_mdd_replay);
        replayBtn.setOnClickListener(v -> bridge.showConfirm(
            getString(R.string.esim_replay_confirm_1, n.event, n.sequenceNumber, bridge.middleIccid(n.iccid), n.address),
            () -> bridge.showConfirm(
                getString(R.string.esim_replay_confirm_2, n.sequenceNumber, n.address),
                () -> runEsimAction(() -> bridge.localEsim().replayNotification(readerKey, n)))));
        ThemeTokens.addWeighted(btns, replayBtn, 0);

        MaterialButton removeBtn = ThemeTokens.dangerButton(c, getString(R.string.esim_remove), R.drawable.ic_mdd_delete);
        removeBtn.setOnClickListener(v -> bridge.showConfirm(
            getString(R.string.esim_remove_confirm_1, n.sequenceNumber, n.event),
            () -> bridge.showConfirm(
                getString(R.string.esim_remove_confirm_2, n.sequenceNumber),
                () -> runEsimAction(() -> bridge.localEsim().removeNotification(readerKey, n.eid, n.sequenceNumber)))));
        ThemeTokens.addWeighted(btns, removeBtn, 8);
        card.addView(btns);
        return card;
    }

    private void openDownloadDialog(Context c, String readerKey, String eid) {
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 4));

        EditText acInput = addDialogInput(c, box, R.string.esim_activation_code, InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_MULTI_LINE);
        MaterialButton scanBtn = ThemeTokens.tonalButton(c, getString(R.string.esim_scan_qr), R.drawable.ic_mdd_qr);
        scanBtn.setOnClickListener(v -> bridge.launchQrScanner(qr -> {
            if (qr != null && !qr.trim().isEmpty()) {
                acInput.setText(qr.trim());
            }
        }));
        LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(-1, -2);
        slp.bottomMargin = ThemeTokens.dp(c, 10);
        box.addView(scanBtn, slp);

        // Preserve MDD-PATCH.md optional IMEI field
        EditText imeiInput = addDialogInput(c, box, R.string.esim_optional_imei, InputType.TYPE_CLASS_NUMBER);
        EditText confirmCodeInput = addDialogInput(c, box, R.string.esim_confirmation_code, InputType.TYPE_CLASS_TEXT);

        new AlertDialog.Builder(c)
            .setTitle(R.string.esim_download_button)
            .setView(box)
            .setPositiveButton(R.string.confirm, (d, w) -> {
                String ac = acInput.getText().toString().trim();
                String imei = imeiInput.getText().toString().trim();
                String cc = confirmCodeInput.getText().toString().trim();
                loading = true;
                lastError = "";
                downloadStage = getString(R.string.esim_download_progress_client);
                render();
                bridge.ioExecutor().execute(() -> {
                    try {
                        LocalEsimController.DownloadResult res = bridge.localEsim().downloadProfile(
                            readerKey, eid, ac, imei, cc, stage -> {
                                android.app.Activity act = getActivity();
                                if (act != null) {
                                    act.runOnUiThread(() -> {
                                        if (!isAdded() || binding == null) return;
                                        if ("authenticate_server".equals(stage)) {
                                            downloadStage = getString(R.string.esim_download_progress_server);
                                        } else if ("install".equals(stage)) {
                                            downloadStage = getString(R.string.esim_download_progress_install);
                                        } else {
                                            downloadStage = getString(R.string.esim_download_progress_client);
                                        }
                                        render();
                                    });
                                }
                            });
                        android.app.Activity act = getActivity();
                        if (act != null) {
                            act.runOnUiThread(() -> {
                                if (!isAdded() || binding == null) return;
                                downloadStage = "";
                                Toast.makeText(requireContext(), getString(R.string.esim_download_success, res.iccid), Toast.LENGTH_LONG).show();
                                triggerLoadIfNeeded(true);
                            });
                        }
                    } catch (Exception e) {
                        android.app.Activity act = getActivity();
                        if (act != null) {
                            act.runOnUiThread(() -> {
                                if (!isAdded() || binding == null) return;
                                loading = false;
                                downloadStage = "";
                                lastError = e.getMessage() == null ? "Download failed" : e.getMessage();
                                render();
                            });
                        }
                    }
                });
            })
            .setNegativeButton(R.string.cancel, null)
            .show();
    }

    private EditText addDialogInput(Context c, LinearLayout parent, int hintRes, int inputType) {
        TextInputLayout til = new TextInputLayout(c);
        til.setBoxBackgroundMode(TextInputLayout.BOX_BACKGROUND_OUTLINE);
        til.setHint(getString(hintRes));
        til.setBoxCornerRadii(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12));
        TextInputEditText edit = new TextInputEditText(til.getContext());
        edit.setInputType(inputType);
        edit.setTextSize(14f);
        til.addView(edit, new LinearLayout.LayoutParams(-1, -2));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.bottomMargin = ThemeTokens.dp(c, 8);
        parent.addView(til, lp);
        return edit;
    }

    private interface EsimWork {
        void run() throws Exception;
    }

    private void runEsimAction(EsimWork work) {
        loading = true;
        lastError = "";
        render();
        bridge.ioExecutor().execute(() -> {
            try {
                work.run();
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!isAdded() || binding == null) return;
                        triggerLoadIfNeeded(true);
                    });
                }
            } catch (Exception e) {
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!isAdded() || binding == null) return;
                        loading = false;
                        lastError = e.getMessage() == null ? "eSIM operation failed" : e.getMessage();
                        bridge.showError(lastError);
                        render();
                    });
                }
            }
        });
    }
}
