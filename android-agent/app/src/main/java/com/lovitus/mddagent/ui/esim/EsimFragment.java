package com.lovitus.mddagent.ui.esim;

import android.app.AlertDialog;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.os.Bundle;
import android.text.Editable;
import android.text.InputType;
import android.text.TextUtils;
import android.text.TextWatcher;
import android.text.format.Formatter;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.EditText;
import android.widget.HorizontalScrollView;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.databinding.FragmentEsimBinding;
import com.lovitus.mddagent.local.InternalSlotEsimPort;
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

import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Dedicated eSIM workspace for Local eSIM (USB CCID reader in LOCAL_OWNED mode + Internal Physical
 * SIM-Slot removable eSIM via OMAPI / PhoneLink Companion) and Remote Server eSIM.
 * Enforces physical deletion double-confirmation and multi-confirmed notification replay/remove (ESIM_FINAL).
 */
public final class EsimFragment extends Fragment {
    private FragmentEsimBinding binding;
    private AppBridge bridge;

    private boolean remoteSource;
    private boolean loading;
    private String lastReaderKey = "";
    private String selectedTargetKey = "";
    private boolean userSelectedTarget;
    private List<InternalSlotEsimPort.InternalSlotInfo> internalSlots = Collections.emptyList();
    private String lastInternalSlotsSig = "";
    private long lastSlotDiscoveryAtMs = 0L;
    private String lastCompanionStateForSlots = "";
    private boolean lastRootEnabledForSlots;
    private final AtomicBoolean slotDiscoveryInFlight = new AtomicBoolean();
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
        refreshInternalSlotsAsync(false);
        return binding.getRoot();
    }

    @Override
    public void onDestroyView() {
        super.onDestroyView();
        binding = null;
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        refreshInternalSlotsAsync(false);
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

    private InternalSlotEsimPort.InternalSlotInfo findInternalSlot(String targetKey) {
        if (targetKey == null || targetKey.isEmpty()) return null;
        for (InternalSlotEsimPort.InternalSlotInfo s : internalSlots) {
            if (targetKey.equals(s.targetKey)) return s;
        }
        return null;
    }

    private boolean isTargetAvailable(String key, UsbReaderArbiter.ReaderSnapshot localUsb) {
        if (key == null || key.isEmpty()) return false;
        if (localUsb != null && key.equals(localUsb.readerKey)) return true;
        return findInternalSlot(key) != null;
    }

    private String resolveActiveTargetKey(UsbReaderArbiter.ReaderSnapshot localUsb) {
        if (userSelectedTarget && isTargetAvailable(selectedTargetKey, localUsb)) {
            return selectedTargetKey;
        }
        if (localUsb != null) {
            selectedTargetKey = localUsb.readerKey;
            userSelectedTarget = false;
            return selectedTargetKey;
        }
        if (!internalSlots.isEmpty()) {
            if (!isTargetAvailable(selectedTargetKey, null)) {
                selectedTargetKey = internalSlots.get(0).targetKey;
                userSelectedTarget = false;
            }
            return selectedTargetKey;
        }
        selectedTargetKey = "";
        userSelectedTarget = false;
        return "";
    }

    private static String slotsSignature(List<InternalSlotEsimPort.InternalSlotInfo> slots) {
        if (slots == null || slots.isEmpty()) return "";
        StringBuilder sb = new StringBuilder();
        for (InternalSlotEsimPort.InternalSlotInfo s : slots) {
            sb.append(s.targetKey).append(':').append(s.subId).append(':')
                .append(s.omapiAvailable).append(':').append(s.companionAvailable).append(':')
                .append(s.rootAvailable).append(':')
                .append(s.displayName).append(';');
        }
        return sb.toString();
    }

    private void refreshInternalSlotsAsync(boolean forceInventoryReload) {
        if (bridge == null || bridge.ioExecutor() == null) return;
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc = bridge.phoneLinkCompanion();
        String compState = plc == null ? "" : plc.state().name();
        boolean rootEnabled = bridge.isRootInternalEsimEnabled();
        long now = android.os.SystemClock.elapsedRealtime();
        if (!forceInventoryReload
                && lastSlotDiscoveryAtMs > 0L
                && compState.equals(lastCompanionStateForSlots)
                && rootEnabled == lastRootEnabledForSlots
                && (now - lastSlotDiscoveryAtMs) < 3_000L) {
            return;
        }
        if (!slotDiscoveryInFlight.compareAndSet(false, true)) {
            if (forceInventoryReload) {
                triggerLoadIfNeeded(true);
            }
            return;
        }
        lastSlotDiscoveryAtMs = now;
        lastCompanionStateForSlots = compState;
        lastRootEnabledForSlots = rootEnabled;
        bridge.ioExecutor().execute(() -> {
            List<InternalSlotEsimPort.InternalSlotInfo> discovered;
            try {
                List<InternalSlotEsimPort.InternalSlotInfo> raw = bridge.listInternalEsimSlots();
                discovered = raw == null ? Collections.emptyList() : raw;
            } catch (Exception ignored) {
                discovered = Collections.emptyList();
            } finally {
                slotDiscoveryInFlight.set(false);
            }
            final List<InternalSlotEsimPort.InternalSlotInfo> finalSlots = discovered;
            final String nextSig = slotsSignature(finalSlots);
            android.app.Activity act = getActivity();
            if (act != null) {
                act.runOnUiThread(() -> {
                    if (!isAdded() || binding == null) return;
                    boolean changed = !nextSig.equals(lastInternalSlotsSig);
                    internalSlots = finalSlots;
                    lastInternalSlotsSig = nextSig;
                    if (forceInventoryReload || changed) {
                        triggerLoadIfNeeded(forceInventoryReload);
                        render();
                    }
                });
            }
        });
    }

    private void triggerLoadIfNeeded(boolean force) {
        if (remoteSource || bridge == null || bridge.localEsim() == null) return;
        UsbReaderArbiter.ReaderSnapshot local = findReader(UsbReaderArbiter.ReaderState.LOCAL_OWNED);
        String targetReader = resolveActiveTargetKey(local);
        if (targetReader.isEmpty()) {
            lastReaderKey = "";
            return;
        }
        if (!force && targetReader.equals(lastReaderKey) && (inventory != null || loading)) {
            return;
        }
        lastReaderKey = targetReader;
        loading = true;
        lastError = "";
        render();

        bridge.ioExecutor().execute(() -> {
            try {
                LocalEsimController.InventorySnapshot snap = bridge.localEsim().loadInventory(targetReader);
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!isAdded() || binding == null) return;
                        if (!targetReader.equals(lastReaderKey)) return;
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
                        if (!targetReader.equals(lastReaderKey)) return;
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
                if (!remoteSource) {
                    refreshInternalSlotsAsync(false);
                    triggerLoadIfNeeded(false);
                }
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

    /** Excludes {@code management == "host_only"} / {@code agent_hosted} lines from remote server eSIM controls. */
    public static List<JSONObject> filterManageableRemoteLines(JSONArray lines) {
        java.util.ArrayList<JSONObject> out = new java.util.ArrayList<>();
        if (lines == null) return out;
        for (int i = 0; i < lines.length(); i++) {
            JSONObject l = lines.optJSONObject(i);
            if (l == null || UiLabels.isHostOnlyLine(l)) continue;
            out.add(l);
        }
        return out;
    }

    private void renderRemoteEsim(Context c, LinearLayout content) {
        if (bridge.isMemberRole()) {
            EmptyStateView empty = new EmptyStateView(c);
            empty.bind(R.drawable.ic_mdd_esim,
                getString(R.string.esim_source_remote),
                getString(R.string.member_owner_only_remote_esim),
                null, null);
            content.addView(empty);
            return;
        }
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
        List<JSONObject> manageableLines = filterManageableRemoteLines(bridge.linesArray());
        if (manageableLines.isEmpty()) {
            EmptyStateView empty = new EmptyStateView(c);
            empty.bind(R.drawable.ic_mdd_esim, getString(R.string.no_lines), getString(R.string.directory_empty), null, null);
            content.addView(empty);
            return;
        }
        LinearLayout card = ThemeTokens.surfaceCard(c);
        card.addView(ThemeTokens.sectionTitle(c, R.string.esim_source_remote));
        for (JSONObject l : manageableLines) {
            SimChipView chip = new SimChipView(c);
            String cardId = l.optString("card_id");
            chip.bind(
                l.optString("name", l.optString("id")),
                UiLabels.middleIccid(cardId),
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
        String activeTarget = resolveActiveTargetKey(localReader);
        LocalEsimController.InventorySnapshot activeInventory =
            (inventory != null && activeTarget.equals(inventory.readerKey)) ? inventory : null;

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
                            s -> {
                                userSelectedTarget = false;
                                triggerLoadIfNeeded(true);
                            },
                            err -> bridge.showError(err.getMessage()));
                    }
                });
            LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(-1, -2);
            blp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(switchBanner, blp);
        }

        // Selectable local target chips when internal physical SIM slots are discovered
        if (!internalSlots.isEmpty()) {
            HorizontalScrollView chipScroll = new HorizontalScrollView(c);
            chipScroll.setHorizontalScrollBarEnabled(false);
            LinearLayout chipRow = new LinearLayout(c);
            chipRow.setOrientation(LinearLayout.HORIZONTAL);
            int chipGap = ThemeTokens.dp(c, 8);
            if (localReader != null) {
                boolean selected = localReader.readerKey.equals(activeTarget);
                MaterialButton usbChip = ThemeTokens.chip(c, R.drawable.ic_mdd_usb,
                    getString(R.string.esim_target_usb_reader),
                    selected ? ThemeTokens.tonalTealText(c) : ThemeTokens.textSecondary(c),
                    selected ? ThemeTokens.tonalTealBg(c) : ThemeTokens.bgCard(c),
                    selected ? ThemeTokens.tonalTealStroke(c) : ThemeTokens.strokeCard(c),
                    () -> selectLocalTarget(localReader.readerKey));
                LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-2, -2);
                clp.setMarginEnd(chipGap);
                chipRow.addView(usbChip, clp);
            }
            for (InternalSlotEsimPort.InternalSlotInfo slot : internalSlots) {
                boolean selected = slot.targetKey.equals(activeTarget);
                String label = getString(R.string.esim_target_internal_slot, slot.slotIndex + 1, slot.slotIndex);
                MaterialButton slotChip = ThemeTokens.chip(c, R.drawable.ic_mdd_sim_card,
                    label,
                    selected ? ThemeTokens.tonalTealText(c) : ThemeTokens.textSecondary(c),
                    selected ? ThemeTokens.tonalTealBg(c) : ThemeTokens.bgCard(c),
                    selected ? ThemeTokens.tonalTealStroke(c) : ThemeTokens.strokeCard(c),
                    () -> selectLocalTarget(slot.targetKey));
                LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-2, -2);
                clp.setMarginEnd(chipGap);
                chipRow.addView(slotChip, clp);
            }
            chipScroll.addView(chipRow);
            LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(-1, -2);
            slp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(chipScroll, slp);
        } else if (localReader == null && remoteReader == null) {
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
                activeTarget.isEmpty() ? null : getString(R.string.retry),
                activeTarget.isEmpty() ? null : () -> refreshInternalSlotsAsync(true));
            LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(-1, -2);
            blp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(errBanner, blp);

            boolean rootEnabledNow = bridge.isRootInternalEsimEnabled();
            boolean isInternal = InternalSlotEsimPort.isInternalSlotKey(activeTarget);
            boolean isdrRestricted = isInternal && (
                lastError.contains("isdr_restricted")
                || lastError.contains("ARA-M")
                || (bridge.localEsim() != null
                    && bridge.localEsim().internalSlotPort() != null
                    && bridge.localEsim().internalSlotPort().hasIsdrRestrictionDiagnostic(activeTarget))
            );
            if (!rootEnabledNow && isdrRestricted && (bridge.isRootSuBinaryPresent() || lastError.contains("isdr_restricted"))) {
                InlineErrorBanner rootQuickBanner = new InlineErrorBanner(c);
                rootQuickBanner.showWarning(
                    getString(R.string.esim_root_quick_banner_title),
                    getString(R.string.esim_root_quick_banner_body),
                    getString(R.string.esim_root_enable_and_retry),
                    () -> {
                        bridge.setRootInternalEsimEnabled(true);
                        lastError = "";
                        inventory = null;
                        refreshInternalSlotsAsync(true);
                    });
                LinearLayout.LayoutParams rqp = new LinearLayout.LayoutParams(-1, -2);
                rqp.bottomMargin = ThemeTokens.dp(c, 12);
                content.addView(rootQuickBanner, rqp);
            }
        }

        if (!downloadStage.isEmpty()) {
            InlineErrorBanner prog = new InlineErrorBanner(c);
            prog.showInfo(getString(R.string.esim_download_button), downloadStage, null, null);
            LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(-1, -2);
            plp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(prog, plp);
        }

        // EID & Download Header Card
        if (!activeTarget.isEmpty()) {
            LinearLayout headerCard = ThemeTokens.tonalCard(c);
            LinearLayout row = ThemeTokens.horizontalRow(c, 0, 6);
            String eid = activeInventory == null ? "" : activeInventory.eid;
            MaterialButton eidPill = ThemeTokens.chip(c, R.drawable.ic_mdd_copy,
                getString(R.string.esim_eid_label, eid.isEmpty() ? getString(loading ? R.string.connecting : R.string.unknown) : UiLabels.middleIccid(eid)),
                ThemeTokens.tonalTealText(c), ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c),
                () -> {
                    if (!eid.isEmpty()) bridge.copyToClipboard("EID", eid);
                });
            eidPill.setId(R.id.esim_eid_pill);
            row.addView(eidPill, new LinearLayout.LayoutParams(0, -2, 1));

            MaterialButton refreshBtn = ThemeTokens.chip(c, R.drawable.ic_mdd_refresh, getString(R.string.refresh),
                ThemeTokens.textPrimary(c), ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c),
                () -> refreshInternalSlotsAsync(true));
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-2, -2);
            rlp.setMarginStart(ThemeTokens.dp(c, 8));
            row.addView(refreshBtn, rlp);
            headerCard.addView(row);

            if (InternalSlotEsimPort.isInternalSlotKey(activeTarget)) {
                InternalSlotEsimPort.InternalSlotInfo slotInfo = findInternalSlot(activeTarget);
                boolean rootModeHint = (slotInfo != null && slotInfo.rootAvailable) || bridge.isRootInternalEsimEnabled();
                String slotNote = getString(rootModeHint
                    ? R.string.esim_target_internal_hint_root : R.string.esim_target_internal_hint);
                if (slotInfo != null && !slotInfo.displayName.isEmpty()) {
                    slotNote = slotInfo.displayName + " · " + slotNote;
                }
                TextView slotTv = ThemeTokens.text(c, slotNote, 11.5f);
                slotTv.setTextColor(ThemeTokens.textSecondary(c));
                headerCard.addView(slotTv);
            }

            if (activeInventory != null && !activeInventory.defaultSmdp.isEmpty()) {
                TextView smdp = ThemeTokens.text(c, getString(R.string.esim_smdp_default, activeInventory.defaultSmdp), 12f);
                smdp.setTextColor(ThemeTokens.textSecondary(c));
                headerCard.addView(smdp);
            }
            if (activeInventory != null && (activeInventory.freeNvmBytes > 0 || !activeInventory.firmware.isEmpty() || !activeInventory.certificates.isEmpty())) {
                StringBuilder meta = new StringBuilder();
                if (activeInventory.freeNvmBytes > 0) {
                    meta.append(getString(R.string.esim_free_nvm_label, Formatter.formatShortFileSize(c, activeInventory.freeNvmBytes)));
                }
                if (!activeInventory.firmware.isEmpty()) {
                    if (meta.length() > 0) meta.append(" · ");
                    meta.append(getString(R.string.esim_firmware_label, activeInventory.firmware));
                }
                if (!activeInventory.certificates.isEmpty()) {
                    if (meta.length() > 0) meta.append(" · ");
                    meta.append(TextUtils.join(", ", activeInventory.certificates));
                }
                TextView metaTv = ThemeTokens.text(c, meta.toString(), 11.5f);
                metaTv.setTextColor(ThemeTokens.textSecondary(c));
                headerCard.addView(metaTv);
            }

            MaterialButton downloadBtn = ThemeTokens.primaryButton(c, getString(R.string.esim_download_button), R.drawable.ic_mdd_add);
            downloadBtn.setId(R.id.esim_download_btn);
            downloadBtn.setEnabled(!loading);
            LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(-1, -2);
            dlp.topMargin = ThemeTokens.dp(c, 8);
            downloadBtn.setOnClickListener(v -> openDownloadDialog(c, activeTarget, eid));
            headerCard.addView(downloadBtn, dlp);
            content.addView(headerCard);

            // Profiles Section
            LinearLayout profCard = ThemeTokens.surfaceCard(c);
            profCard.setId(R.id.esim_profile_list);
            profCard.addView(ThemeTokens.sectionTitle(c, R.string.esim_profiles_section));
            if (activeInventory == null || activeInventory.profiles.isEmpty()) {
                TextView empty = ThemeTokens.text(c,
                    getString(loading ? R.string.connecting : R.string.esim_profiles_empty), 13.5f);
                empty.setTextColor(ThemeTokens.textSecondary(c));
                profCard.addView(empty);
            } else {
                for (LocalEsimController.EsimProfileItem p : activeInventory.profiles) {
                    profCard.addView(buildProfileCard(c, activeTarget, eid, p));
                }
            }
            content.addView(profCard);
        }

        // Retained Notifications Queue (always visible even when reader is detached so retained notifications can be replayed!)
        LinearLayout notifCard = ThemeTokens.surfaceCard(c);
        notifCard.setId(R.id.esim_notifications_list);
        notifCard.addView(ThemeTokens.sectionTitle(c, R.string.esim_notifications_section));
        List<LocalEsimNotificationStore.RetainedNotification> notifications = activeInventory != null
            ? activeInventory.notifications
            : (bridge.localEsim() == null ? java.util.Collections.emptyList()
                : bridge.localEsim().notificationStore().listNotifications(""));
        if (notifications.isEmpty()) {
            TextView empty = ThemeTokens.text(c, getString(R.string.esim_notifications_empty), 13f);
            empty.setTextColor(ThemeTokens.textSecondary(c));
            notifCard.addView(empty);
        } else {
            for (LocalEsimNotificationStore.RetainedNotification n : notifications) {
                notifCard.addView(buildNotificationCard(c, activeTarget, n));
            }
        }
        content.addView(notifCard);

        List<LocalEsimNotificationStore.DownloadReceipt> receipts = activeInventory != null
            ? activeInventory.receipts
            : (bridge.localEsim() == null ? java.util.Collections.emptyList()
                : bridge.localEsim().notificationStore().listReceipts());
        if (!receipts.isEmpty()) {
            LinearLayout receiptsCard = ThemeTokens.surfaceCard(c);
            receiptsCard.addView(ThemeTokens.sectionTitle(c, R.string.esim_receipts_section));
            java.text.DateFormat df = android.text.format.DateFormat.getMediumDateFormat(c);
            java.text.DateFormat tf = android.text.format.DateFormat.getTimeFormat(c);
            for (LocalEsimNotificationStore.DownloadReceipt r : receipts) {
                LinearLayout row = ThemeTokens.card(c, ThemeTokens.bgElevated(c), ThemeTokens.strokeCard(c), 10, 8, 6);
                String name = !r.profileName.isEmpty() ? r.profileName : (!r.serviceProviderName.isEmpty() ? r.serviceProviderName : UiLabels.middleIccid(r.iccid));
                TextView title = ThemeTokens.text(c, name, 13f);
                title.setTypeface(null, Typeface.BOLD);
                row.addView(title);
                StringBuilder sub = new StringBuilder();
                if (!r.iccid.isEmpty()) sub.append(UiLabels.middleIccid(r.iccid));
                if (!r.smdpHost.isEmpty()) {
                    if (sub.length() > 0) sub.append(" · ");
                    sub.append(r.smdpHost);
                }
                if (r.downloadedAtMs > 0) {
                    if (sub.length() > 0) sub.append(" · ");
                    java.util.Date d = new java.util.Date(r.downloadedAtMs);
                    sub.append(df.format(d)).append(' ').append(tf.format(d));
                }
                TextView subTv = ThemeTokens.text(c, sub.toString(), 11.5f);
                subTv.setTextColor(ThemeTokens.textSecondary(c));
                row.addView(subTv);
                receiptsCard.addView(row);
            }
            content.addView(receiptsCard);
        }

        // Opt-in Tier-3 Root Internal-Slot eSIM Mode toggle (placed below primary eSIM actions & retained notifications)
        {
            LinearLayout rootCard = ThemeTokens.surfaceCard(c);
            MaterialSwitch rootSwitch = new MaterialSwitch(c);
            rootSwitch.setText(R.string.esim_root_mode_switch);
            rootSwitch.setMinHeight(ThemeTokens.dp(c, 48));
            rootSwitch.setChecked(bridge.isRootInternalEsimEnabled());
            rootSwitch.setOnCheckedChangeListener((btn, checked) -> {
                if (checked == bridge.isRootInternalEsimEnabled()) return;
                bridge.setRootInternalEsimEnabled(checked);
                if (InternalSlotEsimPort.isInternalSlotKey(selectedTargetKey) || selectedTargetKey.isEmpty()) {
                    inventory = null;
                    lastError = "";
                }
                refreshInternalSlotsAsync(true);
            });
            rootCard.addView(rootSwitch);
            TextView rootHint = ThemeTokens.text(c, getString(R.string.esim_root_mode_short_hint), 11.5f);
            rootHint.setTextColor(ThemeTokens.textSecondary(c));
            rootHint.setSingleLine(false);
            rootCard.addView(rootHint);
            content.addView(rootCard);
        }
    }

    private void selectLocalTarget(String targetKey) {
        if (targetKey == null || targetKey.isEmpty() || targetKey.equals(selectedTargetKey)) return;
        selectedTargetKey = targetKey;
        userSelectedTarget = true;
        inventory = null;
        lastError = "";
        triggerLoadIfNeeded(true);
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

        MaterialButton renameBtn = ThemeTokens.tonalButton(c, getString(R.string.esim_rename), 0);
        renameBtn.setOnClickListener(v -> openRenameDialog(c, readerKey, p, inventory == null ? "" : inventory.aidHex));
        ThemeTokens.addWeighted(btns, renameBtn, 8);

        MaterialButton delBtn = ThemeTokens.dangerButton(c, getString(R.string.esim_delete), R.drawable.ic_mdd_delete);
        delBtn.setOnClickListener(v -> {
            if (p.isEnabled()) {
                bridge.showError(getString(R.string.esim_delete_disable_first));
                return;
            }
            // Double confirmation required for Physical Deletion (ESIM_FINAL)
            bridge.showConfirm(getString(R.string.esim_delete_confirm_1, p.displayName(), UiLabels.middleIccid(p.iccid)),
                () -> bridge.showConfirm(getString(R.string.esim_delete_confirm_2, UiLabels.middleIccid(p.iccid)),
                    () -> runEsimAction(() -> bridge.localEsim().deleteProfile(readerKey, p.iccid, eid))));
        });
        ThemeTokens.addWeighted(btns, delBtn, 8);
        card.addView(btns);
        return card;
    }

    private void openRenameDialog(Context c, String readerKey, LocalEsimController.EsimProfileItem p, String aidHex) {
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 16), ThemeTokens.dp(c, 4));
        EditText nickInput = ThemeTokens.outlinedInput(c, box, 0, R.string.esim_nickname_hint,
            InputType.TYPE_CLASS_TEXT, true, null);
        nickInput.setText(p.nickname);
        new AlertDialog.Builder(c)
            .setTitle(R.string.esim_rename_title)
            .setView(box)
            .setPositiveButton(R.string.confirm, (d, w) -> {
                String nextNick = nickInput.getText().toString().trim();
                runEsimAction(() -> bridge.localEsim().setProfileNickname(readerKey, p.iccid, nextNick, aidHex));
            })
            .setNegativeButton(R.string.cancel, null)
            .show();
    }

    private View buildNotificationCard(Context c, String readerKey, LocalEsimNotificationStore.RetainedNotification n) {
        LinearLayout card = ThemeTokens.card(c, ThemeTokens.bgElevated(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        TextView title = ThemeTokens.text(c,
            getString(R.string.esim_notif_seq, n.sequenceNumber, n.event, UiLabels.middleIccid(n.iccid)), 13.5f);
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
            getString(R.string.esim_replay_confirm_1, n.event, n.sequenceNumber, UiLabels.middleIccid(n.iccid), n.address),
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

        EditText acInput = ThemeTokens.outlinedInput(c, box, 0, R.string.esim_activation_code,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_MULTI_LINE, false, null);
        TextView acPreview = ThemeTokens.text(c, getString(R.string.esim_lpa_preview_invalid), 12f);
        acPreview.setTextColor(ThemeTokens.textSecondary(c));
        acPreview.setPadding(0, ThemeTokens.dp(c, 4), 0, ThemeTokens.dp(c, 8));
        box.addView(acPreview);
        acInput.addTextChangedListener(new TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int start, int count, int after) {}
            @Override public void onTextChanged(CharSequence s, int start, int before, int count) {}
            @Override public void afterTextChanged(Editable s) {
                LocalEsimController.ParsedActivationCode parsed = LocalEsimController.parseActivationCode(s == null ? "" : s.toString());
                if (parsed.valid) {
                    acPreview.setText(getString(R.string.esim_lpa_preview_valid,
                        parsed.smdpHost,
                        parsed.matchingId.isEmpty() ? "-" : parsed.matchingId,
                        parsed.confirmationRequired ? getString(R.string.esim_lpa_preview_cc) : ""));
                    acPreview.setTextColor(ThemeTokens.tonalTealText(c));
                } else {
                    acPreview.setText(R.string.esim_lpa_preview_invalid);
                    acPreview.setTextColor(ThemeTokens.textSecondary(c));
                }
            }
        });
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
        EditText imeiInput = ThemeTokens.outlinedInput(c, box, 0, R.string.esim_optional_imei,
            InputType.TYPE_CLASS_NUMBER, true, null);
        EditText confirmCodeInput = ThemeTokens.outlinedInput(c, box, 0, R.string.esim_confirmation_code,
            InputType.TYPE_CLASS_TEXT, true, null);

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
                                if (e instanceof LocalEsimController.EsimDownloadException) {
                                    LocalEsimController.EsimDownloadException dex = (LocalEsimController.EsimDownloadException) e;
                                    lastError = dex.errorCode.isEmpty()
                                        ? dex.getMessage()
                                        : getString(R.string.esim_error_code_label, dex.errorCode) + "\n" + dex.getMessage();
                                } else {
                                    lastError = e.getMessage() == null ? "Download failed" : e.getMessage();
                                }
                                render();
                            });
                        }
                    }
                });
            })
            .setNegativeButton(R.string.cancel, null)
            .show();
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
