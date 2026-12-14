package com.lovitus.mddagent.ui.readers;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.hardware.usb.UsbDevice;
import android.os.Bundle;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.LinearLayout;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.databinding.FragmentReadersBinding;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.EmptyStateView;
import com.lovitus.mddagent.ui.common.InlineErrorBanner;
import com.lovitus.mddagent.ui.common.ReaderModeSwitcher;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Dual-mode USB CCID Reader & OMAPI manager backed by UsbReaderArbiter and UsbPreferences.
 */
public final class ReadersFragment extends Fragment {
    private FragmentReadersBinding binding;
    private AppBridge bridge;

    private TextView readerSummary;
    private TextView readerUsbState;
    private MaterialButton sharingButton;
    private LinearLayout ccidCardsBox;
    private LinearLayout omapiCardsBox;
    private String lastSnapshotSignature = "";

    @Override
    public void onAttach(@NonNull Context context) {
        super.onAttach(context);
        if (context instanceof AppBridge) bridge = (AppBridge) context;
    }

    @Nullable
    @Override
    public View onCreateView(@NonNull LayoutInflater inflater, @Nullable ViewGroup container,
                             @Nullable Bundle savedInstanceState) {
        binding = FragmentReadersBinding.inflate(inflater, container, false);
        lastSnapshotSignature = "";
        buildShell();
        refreshState();
        return binding.getRoot();
    }

    @Override
    public void onDestroyView() {
        super.onDestroyView();
        binding = null;
        readerSummary = null;
        readerUsbState = null;
        sharingButton = null;
        ccidCardsBox = null;
        omapiCardsBox = null;
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        AgentService svc = bridge.service();

        if (svc == null) {
            readerSummary.setText(R.string.local_service_connecting);
            readerUsbState.setText(R.string.local_service_connecting);
            sharingButton.setEnabled(false);
            return;
        }

        List<UsbDevice> devices = bridge.attachedCcidDevices();
        UsbReaderArbiter arbiter = bridge.arbiter();
        List<UsbReaderArbiter.ReaderSnapshot> snaps = arbiter == null
            ? java.util.Collections.emptyList() : arbiter.snapshots();

        int attachedCount = Math.max(devices.size(), countAttached(snaps));
        int pendingCount = 0;
        for (UsbDevice d : devices) {
            if (!bridge.hasUsbPermission(d)) pendingCount++;
        }
        int localCount = 0;
        int remoteCount = 0;
        for (UsbReaderArbiter.ReaderSnapshot s : snaps) {
            if (!s.attached) continue;
            if (s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) localCount++;
            else if (s.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED) remoteCount++;
        }

        String stateText;
        boolean warnLink = false;
        if (!bridge.isAvailable() && bridge.isLoggedIn()) {
            stateText = getString(bridge.isSharing() ? R.string.sharing_paused : R.string.sharing_off);
        } else if (pendingCount == 0 && remoteCount == 0 && localCount > 0) {
            stateText = getString(bridge.isSharing()
                ? R.string.reader_local_with_share_armed : R.string.usb_owner_local);
        } else if (bridge.isSharing()) {
            stateText = svc.isReaderLinkOnline() ? svc.readerStatusText(c) : svc.readerConnectionText(c);
            warnLink = !svc.isReaderLinkOnline();
        } else {
            stateText = getString(attachedCount == 0 ? R.string.sharing_off : R.string.usb_owner_local);
        }
        readerSummary.setText(getString(R.string.reader_status_summary, stateText, attachedCount, pendingCount));
        readerSummary.setTextColor(pendingCount > 0 || warnLink ? ThemeTokens.warning(c) : ThemeTokens.ok(c));

        readerUsbState.setText(attachedCount == 0
            ? getString(R.string.reader_usb_none)
            : getString(R.string.reader_count, attachedCount));
        readerUsbState.setTextColor(attachedCount == 0 ? ThemeTokens.neutral(c) : ThemeTokens.ok(c));

        sharingButton.setText(bridge.isSharing() ? getString(R.string.stop_sharing) : getString(R.string.share));
        sharingButton.setEnabled(bridge.isLoggedIn() && bridge.isAvailable());

        String sig = buildSignature(devices, snaps, svc.publicReaders());
        if (sig.equals(lastSnapshotSignature)) return;
        lastSnapshotSignature = sig;

        renderCcidCards(c, svc, devices, snaps);
        renderOmapiCards(c, svc.publicReaders());
    }

    private void buildShell() {
        Context c = requireContext();
        LinearLayout content = binding.readersContent;
        content.removeAllViews();

        InlineErrorBanner hint = new InlineErrorBanner(c);
        hint.showInfo(getString(R.string.usb_ccid_section), getString(R.string.usb_always_open_hint), null, null);
        LinearLayout.LayoutParams hlp = new LinearLayout.LayoutParams(-1, -2);
        hlp.bottomMargin = ThemeTokens.dp(c, 12);
        content.addView(hint, hlp);

        LinearLayout statusCard = ThemeTokens.surfaceCard(c);
        statusCard.addView(ThemeTokens.sectionTitle(c, R.string.home_readers_optional));
        readerSummary = ThemeTokens.text(c, "", 14.5f);
        readerSummary.setId(R.id.reader_status_summary);
        readerSummary.setTypeface(null, Typeface.BOLD);
        statusCard.addView(readerSummary);

        readerUsbState = ThemeTokens.text(c, "", 13f);
        readerUsbState.setId(R.id.reader_usb_state);
        statusCard.addView(readerUsbState);

        LinearLayout topBtns = ThemeTokens.horizontalRow(c, 10, 0);
        sharingButton = ThemeTokens.tonalButton(c, getString(R.string.share), 0);
        sharingButton.setId(R.id.reader_share);
        sharingButton.setOnClickListener(v -> {
            if (bridge.isSharing()) {
                bridge.shareReaders(false);
            } else {
                bridge.showConfirm(getString(R.string.consent_share), () -> bridge.shareReaders(true));
            }
        });
        ThemeTokens.addWeighted(topBtns, sharingButton, 0);

        MaterialButton esimShortcut = ThemeTokens.outlinedButton(c, getString(R.string.open_esim));
        esimShortcut.setIconResource(R.drawable.ic_mdd_esim);
        esimShortcut.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        esimShortcut.setOnClickListener(v -> bridge.openEsim());
        ThemeTokens.addWeighted(topBtns, esimShortcut, 8);
        statusCard.addView(topBtns);

        LinearLayout tools = ThemeTokens.horizontalRow(c, 8, 0);
        MaterialButton refreshBtn = ThemeTokens.outlinedButton(c, getString(R.string.refresh));
        refreshBtn.setOnClickListener(v -> {
            if (bridge.service() != null) bridge.service().syncAttachedUsbWithArbiter(false);
            bridge.refreshReaderMetadata();
            lastSnapshotSignature = "";
            refreshState();
        });
        ThemeTokens.addWeighted(tools, refreshBtn, 0);

        MaterialButton helpBtn = ThemeTokens.outlinedButton(c, getString(R.string.help));
        helpBtn.setOnClickListener(v -> bridge.showError(getString(R.string.help_text)));
        ThemeTokens.addWeighted(tools, helpBtn, 8);
        statusCard.addView(tools);
        content.addView(statusCard);

        // CCID Readers container (preserving R.id.reader_items)
        ccidCardsBox = new LinearLayout(c);
        ccidCardsBox.setId(R.id.reader_items);
        ccidCardsBox.setOrientation(LinearLayout.VERTICAL);
        content.addView(ccidCardsBox);

        // OMAPI container (strictly separated)
        omapiCardsBox = new LinearLayout(c);
        omapiCardsBox.setOrientation(LinearLayout.VERTICAL);
        content.addView(omapiCardsBox);
    }

    private void renderCcidCards(Context c, AgentService svc, List<UsbDevice> devices,
                                 List<UsbReaderArbiter.ReaderSnapshot> snaps) {
        ccidCardsBox.removeAllViews();
        Map<String, UsbDevice> keyToDevice = new LinkedHashMap<>();
        for (UsbDevice d : devices) {
            keyToDevice.put(bridge.usbReaderKey(d), d);
        }
        Map<String, UsbReaderArbiter.ReaderSnapshot> snapMap = new LinkedHashMap<>();
        for (UsbReaderArbiter.ReaderSnapshot s : snaps) {
            if (s.attached) snapMap.put(s.readerKey, s);
        }

        if (keyToDevice.isEmpty() && snapMap.isEmpty()) {
            EmptyStateView empty = new EmptyStateView(c);
            empty.bind(R.drawable.ic_mdd_usb,
                getString(R.string.readers),
                getString(R.string.reader_usb_none),
                getString(R.string.refresh),
                () -> {
                    svc.syncAttachedUsbWithArbiter(false);
                    refreshState();
                });
            LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
            elp.bottomMargin = ThemeTokens.dp(c, 12);
            ccidCardsBox.addView(empty, elp);
            return;
        }

        // Union of attached devices and arbiter snapshots
        LinkedHashMap<String, UsbReaderArbiter.ReaderSnapshot> merged = new LinkedHashMap<>(snapMap);
        for (Map.Entry<String, UsbDevice> entry : keyToDevice.entrySet()) {
            if (!merged.containsKey(entry.getKey())) {
                merged.put(entry.getKey(), null);
            }
        }

        UsbPreferences prefs = bridge.usbPreferences();
        for (Map.Entry<String, UsbReaderArbiter.ReaderSnapshot> entry : merged.entrySet()) {
            String key = entry.getKey();
            UsbReaderArbiter.ReaderSnapshot snap = entry.getValue();
            UsbDevice dev = keyToDevice.get(key);
            boolean hasPerm = snap != null ? snap.hasPermission : (dev != null && bridge.hasUsbPermission(dev));
            String label = snap != null && !snap.label.isEmpty() ? snap.label : ("USB CCID " + key);
            UsbPreferences.ReaderPref pref = prefs == null
                ? new UsbPreferences.ReaderPref(key, label, true, UsbPreferences.PreferredMode.AUTO, false)
                : prefs.getReaderPref(key, label);

            LinearLayout card = ThemeTokens.surfaceCard(c);
            LinearLayout top = ThemeTokens.horizontalRow(c, 0, 4);
            LinearLayout titleCol = new LinearLayout(c);
            titleCol.setOrientation(LinearLayout.VERTICAL);
            TextView titleTv = ThemeTokens.text(c, label, 15.5f);
            titleTv.setTypeface(null, Typeface.BOLD);
            titleCol.addView(titleTv);
            TextView keyTv = ThemeTokens.text(c, key, 11.5f);
            keyTv.setTypeface(Typeface.MONOSPACE);
            keyTv.setTextColor(ThemeTokens.textSecondary(c));
            titleCol.addView(keyTv);
            top.addView(titleCol, new LinearLayout.LayoutParams(0, -2, 1));

            StatusBadgeView stateBadge = new StatusBadgeView(c);
            bindReaderStateBadge(stateBadge, snap, hasPerm, pref.autoConnect);
            top.addView(stateBadge);
            card.addView(top);

            if (snap != null && !snap.atrHex.isEmpty()) {
                TextView atrTv = ThemeTokens.text(c, getString(R.string.usb_atr_label, snap.atrHex), 11.5f);
                atrTv.setTypeface(Typeface.MONOSPACE);
                atrTv.setTextColor(ThemeTokens.textSecondary(c));
                card.addView(atrTv);
            }
            if (snap != null && snap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED && bridge.localVowifi() != null) {
                LocalVowifiController.SimIdentity sim = bridge.localVowifi().state().simIdentity;
                if (sim != null && !sim.iccid.isEmpty()) {
                    String numPart = sim.msisdn.isEmpty() ? getString(R.string.number_unavailable) : sim.msisdn;
                    String spnPart = sim.efSpn.isEmpty() ? "" : (sim.efSpn + " · ");
                    TextView simTv = ThemeTokens.text(c, spnPart + numPart + " · " + UiLabels.middleIccid(sim.iccid), 12.5f);
                    simTv.setTextColor(ThemeTokens.textPrimary(c));
                    card.addView(simTv);
                }
            }

            // APDU Lock / Barrier Indicator
            StatusBadgeView apduBadge = new StatusBadgeView(c);
            bindApduBadge(apduBadge, snap);
            LinearLayout.LayoutParams alp = new LinearLayout.LayoutParams(-2, -2);
            alp.topMargin = ThemeTokens.dp(c, 4);
            alp.bottomMargin = ThemeTokens.dp(c, 6);
            card.addView(apduBadge, alp);

            if (snap != null && !snap.lastError.isEmpty()) {
                TextView errTv = ThemeTokens.text(c, snap.lastError, 12f);
                errTv.setTextColor(ThemeTokens.error(c));
                card.addView(errTv);
            }
            if ((snap != null && "device_shape".equals(snap.resetStage)) || isCompositeUsbDevice(dev)) {
                TextView shapeTv = ThemeTokens.text(c, getString(R.string.usb_device_shape_hint), 12f);
                shapeTv.setTextColor(ThemeTokens.textSecondary(c));
                card.addView(shapeTv);
            }

            if (!hasPerm && dev != null) {
                MaterialButton permBtn = ThemeTokens.primaryButton(c, getString(R.string.usb_grant_permission), R.drawable.ic_mdd_usb);
                String attachKey = bridge.usbLegacyAttachmentKey(dev);
                permBtn.setEnabled(bridge.readerAccessCanRequest(attachKey));
                permBtn.setOnClickListener(v -> bridge.requestReaderAccess(attachKey));
                card.addView(permBtn);
                ccidCardsBox.addView(card);
                continue;
            }

            if (snap == null || snap.state == UsbReaderArbiter.ReaderState.DETACHED) {
                MaterialButton connectBtn = ThemeTokens.primaryButton(c, getString(R.string.connect), R.drawable.ic_mdd_usb);
                LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-1, -2);
                clp.bottomMargin = ThemeTokens.dp(c, 6);
                connectBtn.setOnClickListener(v -> {
                    svc.syncAttachedUsbWithArbiter(true);
                    lastSnapshotSignature = "";
                });
                card.addView(connectBtn, clp);
            }

            // Mode Segmented Toggle: Local eSIM/VoWiFi vs Remote Server Share
            MaterialButtonToggleGroup modeGroup = new MaterialButtonToggleGroup(c);
            modeGroup.setSingleSelection(true);
            modeGroup.setSelectionRequired(true);
            MaterialButton localBtn = ThemeTokens.outlinedButton(c, getString(R.string.usb_owner_local));
            localBtn.setId(View.generateViewId());
            localBtn.setCheckable(true);
            localBtn.setMinHeight(ThemeTokens.dp(c, 48));
            localBtn.setMinimumHeight(ThemeTokens.dp(c, 48));
            styleSegment(c, localBtn);
            MaterialButton remoteBtn = ThemeTokens.outlinedButton(c, getString(R.string.usb_owner_remote));
            remoteBtn.setId(View.generateViewId());
            remoteBtn.setCheckable(true);
            remoteBtn.setMinHeight(ThemeTokens.dp(c, 48));
            remoteBtn.setMinimumHeight(ThemeTokens.dp(c, 48));
            styleSegment(c, remoteBtn);
            modeGroup.addView(localBtn, new LinearLayout.LayoutParams(0, -2, 1));
            modeGroup.addView(remoteBtn, new LinearLayout.LayoutParams(0, -2, 1));

            boolean isRemote = snap != null && snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED;
            modeGroup.check(isRemote ? remoteBtn.getId() : localBtn.getId());
            modeGroup.setEnabled(snap != null && snap.attached);
            localBtn.setEnabled(snap != null && snap.attached);
            remoteBtn.setEnabled(snap != null && snap.attached);
            modeGroup.addOnButtonCheckedListener((g, id, checked) -> {
                if (!checked) return;
                UsbReaderArbiter.OwnerMode target = id == remoteBtn.getId()
                    ? UsbReaderArbiter.OwnerMode.REMOTE_SHARED : UsbReaderArbiter.OwnerMode.LOCAL_OWNED;
                if (snap != null && snap.ownerMode == target) return;
                ReaderModeSwitcher.switchWithConfirm(this, svc, bridge, key, target,
                    () -> { lastSnapshotSignature = ""; refreshState(); },
                    () -> { lastSnapshotSignature = ""; refreshState(); });
            });
            LinearLayout.LayoutParams mglp = new LinearLayout.LayoutParams(-1, -2);
            mglp.topMargin = ThemeTokens.dp(c, 4);
            mglp.bottomMargin = ThemeTokens.dp(c, 6);
            card.addView(modeGroup, mglp);

            // Auto-connect & Auto-share switches
            MaterialSwitch autoConnectSw = new MaterialSwitch(c);
            autoConnectSw.setText(R.string.usb_auto_connect);
            autoConnectSw.setChecked(pref.autoConnect);
            autoConnectSw.setOnCheckedChangeListener((btn, checked) -> {
                if (prefs != null) {
                    bridge.ioExecutor().execute(() -> {
                        try {
                            prefs.saveReaderPref(prefs.getReaderPref(key, label).withAutoConnect(checked));
                        } catch (RuntimeException ex) {
                            android.app.Activity act = getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
                        }
                    });
                }
            });
            card.addView(autoConnectSw);

            MaterialSwitch autoShareSw = new MaterialSwitch(c);
            autoShareSw.setText(R.string.usb_auto_share_online);
            autoShareSw.setChecked(pref.autoShareWhenOnline);
            autoShareSw.setOnCheckedChangeListener((btn, checked) -> {
                if (prefs != null) {
                    bridge.ioExecutor().execute(() -> {
                        try {
                            prefs.saveReaderPref(prefs.getReaderPref(key, label).withAutoShareWhenOnline(checked));
                        } catch (RuntimeException ex) {
                            android.app.Activity act = getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
                        }
                    });
                }
            });
            card.addView(autoShareSw);

            // Action buttons: Manage eSIM + USB Port Reset
            LinearLayout actions = ThemeTokens.horizontalRow(c, 6, 0);
            MaterialButton esimBtn = ThemeTokens.tonalButton(c, getString(R.string.open_esim), R.drawable.ic_mdd_esim);
            esimBtn.setOnClickListener(v -> bridge.openEsim());
            ThemeTokens.addWeighted(actions, esimBtn, 0);

            MaterialButton resetBtn = ThemeTokens.outlinedButton(c, getString(R.string.usb_port_reset));
            resetBtn.setOnClickListener(v -> svc.resetUsbReader(key, false,
                s -> { if (!isAdded()) return; lastSnapshotSignature = ""; refreshState(); },
                err -> { if (isAdded()) bridge.showError(err.getMessage()); }));
            ThemeTokens.addWeighted(actions, resetBtn, 8);
            card.addView(actions);

            ccidCardsBox.addView(card);
        }
    }

    private static boolean isCompositeUsbDevice(UsbDevice dev) {
        if (dev == null) return false;
        try {
            if (dev.getConfigurationCount() != 1) return true;
            android.hardware.usb.UsbConfiguration cfg = dev.getConfiguration(0);
            if (cfg.getInterfaceCount() != 1) return true;
            return cfg.getInterface(0).getInterfaceClass() != 11;
        } catch (RuntimeException ignored) {
            return false;
        }
    }

    private void renderOmapiCards(Context c, JSONObject readersJson) {
        omapiCardsBox.removeAllViews();
        JSONArray rows = readersJson == null ? null : readersJson.optJSONArray("readers");
        int omapiCount = 0;
        LinearLayout section = ThemeTokens.slateCard(c);
        section.addView(ThemeTokens.sectionTitle(c, R.string.usb_omapi_section));
        if (rows != null) {
            for (int i = 0; i < rows.length(); i++) {
                JSONObject r = rows.optJSONObject(i);
                if (r == null) continue;
                String name = r.optString("reader_name");
                if (!name.startsWith("OMAPI-")) continue;
                omapiCount++;
                String cardId = r.optString("card_id");
                JSONObject sim = r.optJSONObject("sim");
                String st = sim == null ? "unavailable" : sim.optString("identity_state");
                TextView tv = ThemeTokens.text(c, name + " · " + UiLabels.middleIccid(cardId) + " · " + st, 13f);
                section.addView(tv);
            }
        }
        TextView hintTv = ThemeTokens.text(c, getString(R.string.usb_omapi_hint), 12f);
        hintTv.setTextColor(ThemeTokens.textSecondary(c));
        section.addView(hintTv);
        omapiCardsBox.addView(section);
    }

    private void bindReaderStateBadge(StatusBadgeView badge, UsbReaderArbiter.ReaderSnapshot snap, boolean hasPerm, boolean autoConnect) {
        if (!hasPerm) {
            badge.setBadge(getString(R.string.usb_grant_permission), StatusBadgeView.Tone.WARNING);
            return;
        }
        if (snap == null) {
            badge.setBadge(getString(autoConnect ? R.string.usb_owner_acquiring : R.string.usb_owner_detached),
                autoConnect ? StatusBadgeView.Tone.INFO : StatusBadgeView.Tone.NEUTRAL);
            return;
        }
        switch (snap.state) {
            case LOCAL_OWNED:
                badge.setBadge(getString(R.string.usb_owner_local), StatusBadgeView.Tone.INFO);
                break;
            case REMOTE_SHARED:
                badge.setBadge(getString(R.string.usb_owner_remote), StatusBadgeView.Tone.OK);
                break;
            case SWITCHING:
                badge.setBadge(getString(R.string.usb_owner_switching), StatusBadgeView.Tone.WARNING);
                break;
            case ERROR_RECOVERY:
                badge.setBadge(getString(R.string.usb_owner_error), StatusBadgeView.Tone.ERROR);
                break;
            case DETACHED:
                badge.setBadge(getString(R.string.usb_owner_detached), StatusBadgeView.Tone.NEUTRAL);
                break;
            default:
                badge.setBadge(getString(R.string.usb_owner_acquiring), StatusBadgeView.Tone.WARNING);
                break;
        }
    }

    private void bindApduBadge(StatusBadgeView badge, UsbReaderArbiter.ReaderSnapshot snap) {
        if (snap == null) {
            badge.setBadge(getString(R.string.usb_apdu_idle), StatusBadgeView.Tone.NEUTRAL);
            return;
        }
        if (snap.barrierActive || snap.activeApduClass == UsbReaderArbiter.ApduClass.EUICC_WRITE) {
            badge.setBadge(getString(R.string.usb_apdu_euicc_write), StatusBadgeView.Tone.WARNING);
        } else if (snap.activeApduClass == UsbReaderArbiter.ApduClass.VOWIFI_AUTH) {
            badge.setBadge(getString(R.string.usb_apdu_vowifi_auth), StatusBadgeView.Tone.INFO);
        } else if (snap.activeApduClass == UsbReaderArbiter.ApduClass.READ_INFO) {
            badge.setBadge(getString(R.string.usb_apdu_read_info), StatusBadgeView.Tone.INFO);
        } else {
            badge.setBadge(getString(R.string.usb_apdu_idle), StatusBadgeView.Tone.NEUTRAL);
        }
    }

    private void styleSegment(Context c, MaterialButton b) {
        b.setBackgroundTintList(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
            new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
        b.setTextColor(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
            new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
    }

    private String buildSignature(List<UsbDevice> devices, List<UsbReaderArbiter.ReaderSnapshot> snaps, JSONObject omapi) {
        StringBuilder sb = new StringBuilder();
        for (UsbDevice d : devices) {
            sb.append(bridge.usbReaderKey(d)).append(':').append(bridge.hasUsbPermission(d)).append(';');
        }
        for (UsbReaderArbiter.ReaderSnapshot s : snaps) {
            sb.append(s.readerKey).append(':').append(s.state).append(':').append(s.attached)
                .append(':').append(s.hasPermission).append(':').append(s.barrierActive)
                .append(':').append(s.activeApduClass).append(':').append(s.atrHex)
                .append(':').append(s.transportType).append(':').append(s.resetStage)
                .append(':').append(s.lastError).append(';');
        }
        if (omapi != null) sb.append(omapi.toString());
        return sb.toString();
    }

    private static int countAttached(List<UsbReaderArbiter.ReaderSnapshot> snaps) {
        int n = 0;
        for (UsbReaderArbiter.ReaderSnapshot s : snaps) {
            if (s.attached) n++;
        }
        return n;
    }
}
