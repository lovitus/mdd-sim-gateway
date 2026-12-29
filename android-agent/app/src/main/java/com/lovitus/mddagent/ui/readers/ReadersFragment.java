package com.lovitus.mddagent.ui.readers;

import android.app.Activity;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.hardware.usb.UsbDevice;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.text.Editable;
import android.text.InputType;
import android.text.TextWatcher;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.AdapterView;
import android.widget.ArrayAdapter;
import android.widget.EditText;
import android.widget.ImageButton;
import android.widget.LinearLayout;
import android.widget.Spinner;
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
import com.lovitus.mddagent.databinding.FragmentReadersBinding;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.CardLifecycleGuide;
import com.lovitus.mddagent.ui.common.CardLifecycleGuideView;
import com.lovitus.mddagent.ui.common.EmptyStateView;
import com.lovitus.mddagent.ui.common.InfoPopoverHelper;
import com.lovitus.mddagent.ui.common.InlineErrorBanner;
import com.lovitus.mddagent.ui.common.ReaderModeSwitcher;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Dual-mode USB CCID Reader & OMAPI manager backed by UsbReaderArbiter, UsbPreferences,
 * CardLifecycleGuide, and LocalVowifiController with focus-safe incremental updates.
 */
public final class ReadersFragment extends Fragment {
    private FragmentReadersBinding binding;
    private AppBridge bridge;

    private TextView readerSummary;
    private TextView readerUsbState;
    private MaterialButton sharingButton;
    private MaterialSwitch publishLocalLinesSwitch;
    private TextView publishLocalLinesHint;
    private boolean updatingPublishSwitch;
    private LinearLayout ccidCardsBox;
    private LinearLayout omapiCardsBox;

    private String lastCcidStructuralSig = "";
    private String lastOmapiSig = "";
    private final Map<String, ReaderCardHolder> ccidHolders = new LinkedHashMap<>();
    private final Map<String, DraftBinding> draftsByCard = new LinkedHashMap<>();

    private final Handler countdownHandler = new Handler(Looper.getMainLooper());
    private boolean countdownArmed;
    private final Runnable countdownTick = new Runnable() {
        @Override
        public void run() {
            countdownArmed = false;
            if (!isResumed() || binding == null || bridge == null || getContext() == null) return;
            // refreshState() owns re-arming scheduleCountdownIfNeeded() once (single scheduler owner).
            refreshState();
        }
    };

    private static final class DraftBinding {
        String proxyId;
        String imei;
        boolean dirty;

        DraftBinding(String proxyId, String imei, boolean dirty) {
            this.proxyId = proxyId == null ? LocalProxyPoolStore.MODE_DIRECT : proxyId;
            this.imei = imei == null ? "" : imei;
            this.dirty = dirty;
        }
    }

    private static final class ReaderCardHolder {
        final String readerKey;
        final String label;
        final StatusBadgeView stateBadge;
        final TextView atrTv;
        final TextView simTv;
        final StatusBadgeView apduBadge;
        final TextView errTv;
        final TextView shapeTv;
        final CardLifecycleGuideView guideView;
        final MaterialButtonToggleGroup modeGroup;
        final int localBtnId;
        final int remoteBtnId;
        final MaterialButton localBtn;
        final MaterialButton remoteBtn;
        boolean updatingMode;

        // Quick Config views (present only in LOCAL_OWNED)
        final MaterialSwitch autoRegSw;
        final Spinner proxySpinner;
        final EditText imeiInput;
        final TextView effectiveRouteTv;
        final MaterialButton saveStartBtn;
        final MaterialButton saveOnlyBtn;
        final MaterialButton vowifiToggleBtn;
        final List<String> proxyOptionIds;
        final String draftKey;
        final String targetCardId;
        boolean updatingControls;

        ReaderCardHolder(String readerKey, String label,
                         StatusBadgeView stateBadge, TextView atrTv, TextView simTv,
                         StatusBadgeView apduBadge, TextView errTv, TextView shapeTv,
                         CardLifecycleGuideView guideView,
                         MaterialButtonToggleGroup modeGroup, int localBtnId, int remoteBtnId,
                         MaterialButton localBtn, MaterialButton remoteBtn,
                         MaterialSwitch autoRegSw, Spinner proxySpinner, EditText imeiInput,
                         TextView effectiveRouteTv, MaterialButton saveStartBtn,
                         MaterialButton saveOnlyBtn, MaterialButton vowifiToggleBtn,
                         List<String> proxyOptionIds, String draftKey, String targetCardId) {
            this.readerKey = readerKey;
            this.label = label;
            this.stateBadge = stateBadge;
            this.atrTv = atrTv;
            this.simTv = simTv;
            this.apduBadge = apduBadge;
            this.errTv = errTv;
            this.shapeTv = shapeTv;
            this.guideView = guideView;
            this.modeGroup = modeGroup;
            this.localBtnId = localBtnId;
            this.remoteBtnId = remoteBtnId;
            this.localBtn = localBtn;
            this.remoteBtn = remoteBtn;
            this.autoRegSw = autoRegSw;
            this.proxySpinner = proxySpinner;
            this.imeiInput = imeiInput;
            this.effectiveRouteTv = effectiveRouteTv;
            this.saveStartBtn = saveStartBtn;
            this.saveOnlyBtn = saveOnlyBtn;
            this.vowifiToggleBtn = vowifiToggleBtn;
            this.proxyOptionIds = proxyOptionIds;
            this.draftKey = draftKey;
            this.targetCardId = targetCardId;
        }
    }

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
        lastCcidStructuralSig = "";
        lastOmapiSig = "";
        ccidHolders.clear();
        buildShell();
        refreshState();
        return binding.getRoot();
    }

    @Override
    public void onResume() {
        super.onResume();
        scheduleCountdownIfNeeded();
    }

    @Override
    public void onPause() {
        stopCountdown();
        super.onPause();
    }

    @Override
    public void onDestroyView() {
        stopCountdown();
        super.onDestroyView();
        binding = null;
        readerSummary = null;
        readerUsbState = null;
        sharingButton = null;
        publishLocalLinesSwitch = null;
        publishLocalLinesHint = null;
        ccidCardsBox = null;
        omapiCardsBox = null;
        ccidHolders.clear();
        lastCcidStructuralSig = "";
        lastOmapiSig = "";
    }

    private void stopCountdown() {
        countdownArmed = false;
        countdownHandler.removeCallbacks(countdownTick);
    }

    private void scheduleCountdownIfNeeded() {
        if (!isResumed() || bridge == null) {
            stopCountdown();
            return;
        }
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State st = lv == null ? null : lv.state();
        long now = System.currentTimeMillis();
        if (st != null && st.reconnecting && !st.endingUnknown && st.nextRetryAtMs > now) {
            if (!countdownArmed) {
                countdownArmed = true;
                countdownHandler.postDelayed(countdownTick, 1000L);
            }
        } else {
            stopCountdown();
        }
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        AgentService svc = bridge.service();

        if (svc == null) {
            readerSummary.setText(R.string.local_service_connecting);
            readerUsbState.setText(R.string.local_service_connecting);
            sharingButton.setEnabled(false);
            if (publishLocalLinesSwitch != null) publishLocalLinesSwitch.setEnabled(false);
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

        boolean memberRole = bridge.isMemberRole();
        sharingButton.setText(bridge.isSharing() ? getString(R.string.stop_sharing) : getString(R.string.share));
        sharingButton.setEnabled(!memberRole && bridge.isLoggedIn() && bridge.isAvailable());

        if (publishLocalLinesSwitch != null) {
            boolean hasAgentCred = !memberRole && bridge.hasAgentCredential();
            boolean intentSaving = svc.isIntentSaving();
            boolean canTogglePublish = !memberRole && (hasAgentCred || svc.available()) && !intentSaving;
            updatingPublishSwitch = true;
            publishLocalLinesSwitch.setChecked(hasAgentCred && bridge.isPublishLocalLines());
            publishLocalLinesSwitch.setEnabled(canTogglePublish);
            updatingPublishSwitch = false;
            if (publishLocalLinesHint != null) {
                if (memberRole) {
                    publishLocalLinesHint.setText(R.string.member_owner_only_readers_note);
                    publishLocalLinesHint.setTextColor(ThemeTokens.warning(c));
                } else {
                    String problem = (hasAgentCred && bridge.isPublishLocalLines())
                        ? svc.hostedLineStatusSummary(c) : "";
                    if (!problem.isEmpty()) {
                        publishLocalLinesHint.setText(problem);
                        publishLocalLinesHint.setTextColor(ThemeTokens.warning(c));
                    } else {
                        publishLocalLinesHint.setText((hasAgentCred || svc.available())
                            ? R.string.publish_local_lines_hint : R.string.publish_local_lines_need_enroll);
                        publishLocalLinesHint.setTextColor(ThemeTokens.textSecondary(c));
                    }
                }
            }
        }

        LocalVowifiController lv = bridge.localVowifi();
        LocalProxyPoolStore.Snapshot poolSnap = (lv != null && lv.proxyPool() != null)
            ? lv.proxyPool().snapshot() : null;

        String ccidSig = buildCcidStructuralSignature(devices, snaps, lv, poolSnap);
        if (!ccidSig.equals(lastCcidStructuralSig)) {
            lastCcidStructuralSig = ccidSig;
            renderCcidCards(c, svc, devices, snaps, lv, poolSnap);
        } else {
            updateCcidCardsDynamic(c, svc, devices, snaps, lv, poolSnap);
        }

        JSONObject omapiJson = svc.publicReaders();
        String omapiSig = omapiJson == null ? "" : omapiJson.toString();
        if (!omapiSig.equals(lastOmapiSig) || omapiCardsBox.getChildCount() == 0) {
            lastOmapiSig = omapiSig;
            renderOmapiCards(c, omapiJson);
        }

        scheduleCountdownIfNeeded();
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

        publishLocalLinesSwitch = new MaterialSwitch(c);
        publishLocalLinesSwitch.setId(R.id.publish_local_lines_switch);
        publishLocalLinesSwitch.setText(R.string.publish_local_lines_switch);
        publishLocalLinesSwitch.setMinHeight(ThemeTokens.dp(c, 48));
        publishLocalLinesSwitch.setOnCheckedChangeListener((btn, checked) -> {
            if (updatingPublishSwitch) return;
            bridge.setPublishLocalLines(checked);
            refreshState();
        });
        LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(-1, -2);
        plp.topMargin = ThemeTokens.dp(c, 6);
        statusCard.addView(publishLocalLinesSwitch, plp);

        publishLocalLinesHint = ThemeTokens.text(c, getString(R.string.publish_local_lines_need_enroll), 12f);
        publishLocalLinesHint.setTextColor(ThemeTokens.textSecondary(c));
        publishLocalLinesHint.setSingleLine(false);
        statusCard.addView(publishLocalLinesHint);

        LinearLayout tools = ThemeTokens.horizontalRow(c, 8, 0);
        MaterialButton refreshBtn = ThemeTokens.outlinedButton(c, getString(R.string.refresh));
        refreshBtn.setOnClickListener(v -> {
            if (bridge.service() != null) bridge.service().syncAttachedUsbWithArbiter(false);
            bridge.refreshReaderMetadata();
            lastCcidStructuralSig = "";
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
                                 List<UsbReaderArbiter.ReaderSnapshot> snaps,
                                 LocalVowifiController lv, LocalProxyPoolStore.Snapshot poolSnap) {
        ccidCardsBox.removeAllViews();
        ccidHolders.clear();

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
                    lastCcidStructuralSig = "";
                    refreshState();
                });
            LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
            elp.bottomMargin = ThemeTokens.dp(c, 12);
            ccidCardsBox.addView(empty, elp);
            return;
        }

        LinkedHashMap<String, UsbReaderArbiter.ReaderSnapshot> merged = new LinkedHashMap<>(snapMap);
        for (Map.Entry<String, UsbDevice> entry : keyToDevice.entrySet()) {
            if (!merged.containsKey(entry.getKey())) {
                merged.put(entry.getKey(), null);
            }
        }

        UsbPreferences prefs = bridge.usbPreferences();
        for (Map.Entry<String, UsbReaderArbiter.ReaderSnapshot> entry : merged.entrySet()) {
            final String key = entry.getKey();
            final UsbReaderArbiter.ReaderSnapshot snap = entry.getValue();
            final UsbDevice dev = keyToDevice.get(key);
            final boolean hasPerm = snap != null ? snap.hasPermission : (dev != null && bridge.hasUsbPermission(dev));
            final String label = snap != null && !snap.label.isEmpty() ? snap.label : ("USB CCID " + key);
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
            top.addView(titleCol, new LinearLayout.LayoutParams(0, -2, 1));

            ImageButton readerInfoBtn = InfoPopoverHelper.createButton(c, label, 36, () -> {
                List<InfoPopoverHelper.SpecItem> specs = new ArrayList<>();
                InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_usb_path), key);
                UsbReaderArbiter arbNow = bridge.arbiter();
                UsbReaderArbiter.ReaderSnapshot curSnap = arbNow == null ? snap : arbNow.snapshot(key);
                if (curSnap != null) {
                    InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_atr), curSnap.atrHex);
                }
                LocalVowifiController lvNow = bridge.localVowifi();
                LocalVowifiController.SimIdentity simNow = lvNow == null ? null : lvNow.simForReader(key);
                if (simNow != null) {
                    InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_iccid), simNow.iccid);
                    InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_imsi), simNow.imsi);
                    if (!simNow.mcc.isEmpty() || !simNow.mnc.isEmpty()) {
                        InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_mcc_mnc), simNow.mcc + "-" + simNow.mnc);
                    }
                }
                if (lvNow != null && lvNow.state() != null && key.equals(lvNow.state().readerKey)) {
                    InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_local_ip), lvNow.state().localIp);
                    if (!lvNow.state().activeProxyName.isEmpty()) {
                        InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_proxy_egress), lvNow.state().activeProxyName);
                    }
                }
                return specs;
            });
            top.addView(readerInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 36), ThemeTokens.dp(c, 36)));

            StatusBadgeView stateBadge = new StatusBadgeView(c);
            top.addView(stateBadge);
            card.addView(top);

            TextView atrTv = ThemeTokens.text(c, "", 11.5f);
            atrTv.setVisibility(View.GONE);
            card.addView(atrTv);

            TextView simTv = ThemeTokens.text(c, "", 12.5f);
            simTv.setTextColor(ThemeTokens.textPrimary(c));
            simTv.setVisibility(View.GONE);
            card.addView(simTv);

            StatusBadgeView apduBadge = new StatusBadgeView(c);
            LinearLayout.LayoutParams alp = new LinearLayout.LayoutParams(-2, -2);
            alp.topMargin = ThemeTokens.dp(c, 4);
            alp.bottomMargin = ThemeTokens.dp(c, 6);
            card.addView(apduBadge, alp);

            TextView errTv = ThemeTokens.text(c, "", 12f);
            errTv.setTextColor(ThemeTokens.error(c));
            errTv.setVisibility(View.GONE);
            card.addView(errTv);

            TextView shapeTv = ThemeTokens.text(c, getString(R.string.usb_device_shape_hint), 12f);
            shapeTv.setTextColor(ThemeTokens.textSecondary(c));
            shapeTv.setVisibility(View.GONE);
            card.addView(shapeTv);

            // Guided SIM/Card Lifecycle Stepper & Diagnosis
            CardLifecycleGuideView guideView = new CardLifecycleGuideView(c, false);
            LinearLayout.LayoutParams gvlp = new LinearLayout.LayoutParams(-1, -2);
            gvlp.topMargin = ThemeTokens.dp(c, 4);
            gvlp.bottomMargin = ThemeTokens.dp(c, 8);
            card.addView(guideView, gvlp);

            if (!hasPerm && dev != null) {
                MaterialButton permBtn = ThemeTokens.primaryButton(c, getString(R.string.usb_grant_permission), R.drawable.ic_mdd_usb);
                String attachKey = bridge.usbLegacyAttachmentKey(dev);
                permBtn.setEnabled(bridge.readerAccessCanRequest(attachKey));
                permBtn.setOnClickListener(v -> bridge.requestReaderAccess(attachKey));
                card.addView(permBtn);

                ReaderCardHolder holder = new ReaderCardHolder(
                    key, label, stateBadge, atrTv, simTv, apduBadge, errTv, shapeTv, guideView,
                    null, 0, 0, null, null,
                    null, null, null, null, null, null, null, null, "", ""
                );
                ccidHolders.put(key, holder);
                ccidCardsBox.addView(card);
                continue;
            }

            if (snap == null || snap.state == UsbReaderArbiter.ReaderState.DETACHED) {
                MaterialButton connectBtn = ThemeTokens.primaryButton(c, getString(R.string.connect), R.drawable.ic_mdd_usb);
                LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-1, -2);
                clp.bottomMargin = ThemeTokens.dp(c, 6);
                connectBtn.setOnClickListener(v -> {
                    svc.syncAttachedUsbWithArbiter(true);
                    lastCcidStructuralSig = "";
                    refreshState();
                });
                card.addView(connectBtn, clp);
            }

            // Inline Local VoWiFi Quick Config sub-card (shown in LOCAL_OWNED)
            MaterialSwitch autoRegSw = null;
            Spinner proxySpinner = null;
            EditText imeiInput = null;
            TextView effectiveRouteTv = null;
            MaterialButton saveStartBtn = null;
            MaterialButton saveOnlyBtn = null;
            MaterialButton vowifiToggleBtn = null;
            List<String> proxyOptionIds = null;
            String draftKey = "";
            String targetCardId = "";

            if (snap != null && snap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED && lv != null && lv.proxyPool() != null) {
                final LocalProxyPoolStore poolStore = lv.proxyPool();
                LocalVowifiController.SimIdentity obsSim = lv.simForReader(key);
                targetCardId = obsSim != null ? obsSim.iccid.trim() : "";
                draftKey = key + "|" + targetCardId;

                LinearLayout cfgCard = ThemeTokens.slateCard(c);
                LinearLayout.LayoutParams cclp = new LinearLayout.LayoutParams(-1, -2);
                cclp.bottomMargin = ThemeTokens.dp(c, 8);
                cfgCard.setLayoutParams(cclp);
                cfgCard.addView(ThemeTokens.sectionTitle(c, R.string.guide_quick_config_title));

                autoRegSw = new MaterialSwitch(c);
                autoRegSw.setText(R.string.local_vowifi_auto_reg);
                autoRegSw.setMinHeight(ThemeTokens.dp(c, 48));
                autoRegSw.setChecked(lv.getOverrides().autoRegisterOnLocal);
                cfgCard.addView(autoRegSw, new LinearLayout.LayoutParams(-1, -2));

                TextView egressLbl = ThemeTokens.text(c, getString(R.string.local_proxy_egress_label), 12f);
                egressLbl.setTextColor(ThemeTokens.textSecondary(c));
                LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
                elp.topMargin = ThemeTokens.dp(c, 4);
                cfgCard.addView(egressLbl, elp);

                proxyOptionIds = new ArrayList<>();
                List<String> proxyOptionLabels = new ArrayList<>();
                proxyOptionIds.add(LocalProxyPoolStore.MODE_DIRECT);
                proxyOptionLabels.add(getString(R.string.local_proxy_direct_option));
                if (poolSnap != null) {
                    for (LocalProxyPoolStore.ProxyProfile p : poolSnap.profiles) {
                        proxyOptionIds.add(p.id);
                        proxyOptionLabels.add(p.name + " (" + p.redactedSummary() + ")");
                    }
                }

                proxySpinner = new Spinner(c);
                ArrayAdapter<String> spAdapter = new ArrayAdapter<>(c, android.R.layout.simple_spinner_item, proxyOptionLabels);
                spAdapter.setDropDownViewResource(android.R.layout.simple_spinner_dropdown_item);
                proxySpinner.setAdapter(spAdapter);
                cfgCard.addView(proxySpinner, new LinearLayout.LayoutParams(-1, -2));

                MaterialButton managePoolBtn = ThemeTokens.outlinedButton(c, getString(R.string.guide_manage_proxy_pool));
                managePoolBtn.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_SETTINGS));
                LinearLayout.LayoutParams mplp = new LinearLayout.LayoutParams(-1, -2);
                mplp.topMargin = ThemeTokens.dp(c, 4);
                mplp.bottomMargin = ThemeTokens.dp(c, 6);
                cfgCard.addView(managePoolBtn, mplp);

                // Resolve initial values (preferring unsaved dirty draft for this exact reader+ICCID)
                String savedProxy = LocalProxyPoolStore.MODE_DIRECT;
                String savedImei = LocalProxyPoolStore.PRESET_DEFAULT_IMEI;
                if (poolSnap != null && poolSnap.healthy) {
                    LocalProxyPoolStore.CardBinding cb = targetCardId.isEmpty() ? null : poolSnap.cardBindings.get(targetCardId);
                    savedProxy = cb != null ? cb.proxyId : poolSnap.defaultProxyId;
                    savedImei = (cb != null && !cb.imei.isEmpty()) ? cb.imei : poolSnap.defaultImei;
                }
                DraftBinding existingDraft = draftsByCard.get(draftKey);
                String initProxy = (existingDraft != null && existingDraft.dirty) ? existingDraft.proxyId : savedProxy;
                String initImei = (existingDraft != null && existingDraft.dirty) ? existingDraft.imei : savedImei;

                int initProxyIdx = proxyOptionIds.indexOf(initProxy);
                proxySpinner.setSelection(initProxyIdx >= 0 ? initProxyIdx : 0, false);

                imeiInput = ThemeTokens.outlinedInput(c, cfgCard, 0, R.string.local_proxy_imei_hint,
                    InputType.TYPE_CLASS_NUMBER, true, initImei);

                LinearLayout imeiBtns = ThemeTokens.horizontalRow(c, 4, 6);
                final EditText finalImeiInput = imeiInput;
                MaterialButton genImeiBtn = ThemeTokens.outlinedButton(c, getString(R.string.local_proxy_generate_imei));
                genImeiBtn.setOnClickListener(v -> finalImeiInput.setText(LocalProxyPoolStore.generateValidImei()));
                ThemeTokens.addWeighted(imeiBtns, genImeiBtn, 0);

                MaterialButton presetImeiBtn = ThemeTokens.outlinedButton(c, getString(R.string.guide_preset_default_imei));
                presetImeiBtn.setOnClickListener(v -> finalImeiInput.setText(LocalProxyPoolStore.PRESET_DEFAULT_IMEI));
                ThemeTokens.addWeighted(imeiBtns, presetImeiBtn, 8);
                cfgCard.addView(imeiBtns);

                effectiveRouteTv = ThemeTokens.text(c, "", 11.5f);
                effectiveRouteTv.setTypeface(Typeface.MONOSPACE);
                effectiveRouteTv.setTextColor(ThemeTokens.textSecondary(c));
                effectiveRouteTv.setSingleLine(false);
                LinearLayout.LayoutParams erlp = new LinearLayout.LayoutParams(-1, -2);
                erlp.bottomMargin = ThemeTokens.dp(c, 6);
                cfgCard.addView(effectiveRouteTv, erlp);

                saveStartBtn = ThemeTokens.primaryButton(c, getString(R.string.guide_save_and_start_vowifi), 0);
                saveStartBtn.setSingleLine(false);
                saveStartBtn.setMaxLines(2);
                cfgCard.addView(saveStartBtn, new LinearLayout.LayoutParams(-1, -2));

                LinearLayout secRow = ThemeTokens.horizontalRow(c, 6, 4);
                saveOnlyBtn = ThemeTokens.outlinedButton(c, getString(R.string.guide_save_only_binding));
                saveOnlyBtn.setSingleLine(false);
                saveOnlyBtn.setMaxLines(2);
                ThemeTokens.addWeighted(secRow, saveOnlyBtn, 0);

                vowifiToggleBtn = ThemeTokens.outlinedButton(c, getString(R.string.local_vowifi_retry_now));
                vowifiToggleBtn.setSingleLine(false);
                vowifiToggleBtn.setMaxLines(2);
                ThemeTokens.addWeighted(secRow, vowifiToggleBtn, 8);
                cfgCard.addView(secRow);

                MaterialButton overridesBtn = ThemeTokens.outlinedButton(c, getString(R.string.guide_carrier_overrides));
                overridesBtn.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_SETTINGS));
                LinearLayout.LayoutParams ovlp = new LinearLayout.LayoutParams(-1, -2);
                ovlp.topMargin = ThemeTokens.dp(c, 4);
                cfgCard.addView(overridesBtn, ovlp);

                card.addView(cfgCard);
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

            LinearLayout.LayoutParams mglp = new LinearLayout.LayoutParams(-1, -2);
            mglp.topMargin = ThemeTokens.dp(c, 4);
            mglp.bottomMargin = ThemeTokens.dp(c, 6);
            card.addView(modeGroup, mglp);

            // Auto-connect & Auto-share switches
            MaterialSwitch autoConnectSw = new MaterialSwitch(c);
            autoConnectSw.setText(R.string.usb_auto_connect);
            autoConnectSw.setMinHeight(ThemeTokens.dp(c, 48));
            autoConnectSw.setChecked(pref.autoConnect);
            autoConnectSw.setOnCheckedChangeListener((btn, checked) -> {
                if (prefs != null) {
                    bridge.ioExecutor().execute(() -> {
                        try {
                            prefs.saveReaderPref(prefs.getReaderPref(key, label).withAutoConnect(checked));
                        } catch (RuntimeException ex) {
                            Activity act = getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
                        }
                    });
                }
            });
            card.addView(autoConnectSw);

            MaterialSwitch autoShareSw = new MaterialSwitch(c);
            autoShareSw.setText(R.string.usb_auto_share_online);
            autoShareSw.setMinHeight(ThemeTokens.dp(c, 48));
            autoShareSw.setChecked(pref.autoShareWhenOnline);
            autoShareSw.setOnCheckedChangeListener((btn, checked) -> {
                if (prefs != null) {
                    bridge.ioExecutor().execute(() -> {
                        try {
                            prefs.saveReaderPref(prefs.getReaderPref(key, label).withAutoShareWhenOnline(checked));
                        } catch (RuntimeException ex) {
                            Activity act = getActivity();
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
                s -> { if (!isAdded()) return; lastCcidStructuralSig = ""; refreshState(); },
                err -> { if (isAdded()) bridge.showError(err.getMessage()); }));
            ThemeTokens.addWeighted(actions, resetBtn, 8);
            card.addView(actions);

            final ReaderCardHolder holder = new ReaderCardHolder(
                key, label, stateBadge, atrTv, simTv, apduBadge, errTv, shapeTv, guideView,
                modeGroup, localBtn.getId(), remoteBtn.getId(), localBtn, remoteBtn,
                autoRegSw, proxySpinner, imeiInput, effectiveRouteTv, saveStartBtn, saveOnlyBtn,
                vowifiToggleBtn, proxyOptionIds, draftKey, targetCardId
            );

            modeGroup.addOnButtonCheckedListener((g, id, checked) -> {
                if (!checked || holder.updatingMode) return;
                UsbReaderArbiter.OwnerMode target = id == holder.remoteBtnId
                    ? UsbReaderArbiter.OwnerMode.REMOTE_SHARED : UsbReaderArbiter.OwnerMode.LOCAL_OWNED;
                if (target == UsbReaderArbiter.OwnerMode.REMOTE_SHARED && bridge.isMemberRole()) {
                    bridge.showError(getString(R.string.error_owner_required));
                    lastCcidStructuralSig = "";
                    refreshState();
                    return;
                }
                UsbReaderArbiter.ReaderSnapshot curSnap = bridge.arbiter() == null ? null : bridge.arbiter().snapshot(key);
                if (curSnap != null && curSnap.ownerMode == target) return;
                ReaderModeSwitcher.switchWithConfirm(this, svc, bridge, key, target,
                    () -> { lastCcidStructuralSig = ""; refreshState(); },
                    () -> { lastCcidStructuralSig = ""; refreshState(); });
            });

            if (autoRegSw != null && proxySpinner != null && imeiInput != null && lv != null) {
                wireQuickConfigListeners(c, holder, lv);
            }

            ccidHolders.put(key, holder);
            ccidCardsBox.addView(card);
        }

        updateCcidCardsDynamic(c, svc, devices, snaps, lv, poolSnap);
    }

    private void wireQuickConfigListeners(Context c, ReaderCardHolder holder, LocalVowifiController lv) {
        final LocalProxyPoolStore poolStore = lv.proxyPool();
        holder.autoRegSw.setOnCheckedChangeListener((btn, checked) -> {
            if (holder.updatingControls) return;
            bridge.ioExecutor().execute(() -> {
                try {
                    LocalVowifiController.Overrides cur = lv.getOverrides();
                    LocalVowifiController.Overrides next = new LocalVowifiController.Overrides(
                        cur.epdgAddress, cur.pcscf, cur.imsApn, cur.pani, cur.codec,
                        checked, cur.idrMode, cur.pdnFamily, cur.sipNetwork, cur.userAgent,
                        cur.userEqualsPhone, cur.presetId
                    );
                    lv.saveOverridesChecked(next);
                    if (checked) {
                        lv.onLocalReaderAvailable(holder.readerKey);
                    }
                    Activity act = getActivity();
                    if (act != null) act.runOnUiThread(() -> { if (isAdded()) refreshState(); });
                } catch (Exception ex) {
                    Activity act = getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (!isAdded()) return;
                            bridge.showError(ex.getMessage());
                            refreshState();
                        });
                    }
                }
            });
        });

        holder.proxySpinner.setOnItemSelectedListener(new AdapterView.OnItemSelectedListener() {
            private boolean first = true;
            @Override
            public void onItemSelected(AdapterView<?> parent, View view, int position, long id) {
                if (first) {
                    first = false;
                    return;
                }
                if (holder.updatingControls) return;
                String chosenProxy = (position >= 0 && position < holder.proxyOptionIds.size())
                    ? holder.proxyOptionIds.get(position) : LocalProxyPoolStore.MODE_DIRECT;
                draftsByCard.put(holder.draftKey, new DraftBinding(chosenProxy, holder.imeiInput.getText().toString().trim(), true));
            }
            @Override
            public void onNothingSelected(AdapterView<?> parent) {}
        });

        holder.imeiInput.addTextChangedListener(new TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int start, int count, int after) {}
            @Override public void onTextChanged(CharSequence s, int start, int before, int count) {}
            @Override
            public void afterTextChanged(Editable s) {
                if (holder.updatingControls) return;
                int pos = holder.proxySpinner.getSelectedItemPosition();
                String chosenProxy = (pos >= 0 && pos < holder.proxyOptionIds.size())
                    ? holder.proxyOptionIds.get(pos) : LocalProxyPoolStore.MODE_DIRECT;
                draftsByCard.put(holder.draftKey, new DraftBinding(chosenProxy, s == null ? "" : s.toString().trim(), true));
            }
        });

        holder.saveStartBtn.setOnClickListener(v -> saveAndApplyQuickConfig(c, holder, lv, poolStore, true));
        holder.saveOnlyBtn.setOnClickListener(v -> saveAndApplyQuickConfig(c, holder, lv, poolStore, false));
    }

    private void saveAndApplyQuickConfig(Context c, ReaderCardHolder holder, LocalVowifiController lv,
                                         LocalProxyPoolStore poolStore, boolean applyAndStart) {
        int pos = holder.proxySpinner.getSelectedItemPosition();
        final String chosenProxyId = (pos >= 0 && pos < holder.proxyOptionIds.size())
            ? holder.proxyOptionIds.get(pos) : LocalProxyPoolStore.MODE_DIRECT;
        final String enteredImei = holder.imeiInput.getText().toString().trim();
        final String targetCardId = holder.targetCardId;
        if (targetCardId == null || targetCardId.isEmpty()) {
            bridge.showError(getString(R.string.guide_waiting_iccid_for_binding));
            return;
        }
        holder.saveStartBtn.setEnabled(false);
        holder.saveOnlyBtn.setEnabled(false);

        bridge.ioExecutor().execute(() -> {
            int toastRes = R.string.guide_apply_saved_only_toast;
            String errMsg = null;
            boolean savedOk = false;
            try {
                poolStore.saveLocalBinding(targetCardId, enteredImei, chosenProxyId);
                savedOk = true;
                if (applyAndStart) {
                    try {
                        LocalVowifiController.ApplyResult applied =
                            lv.applyConfigAndReconnect(holder.readerKey, targetCardId, true);
                        if (applied == LocalVowifiController.ApplyResult.APPLIED) {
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
                    } catch (Exception applyEx) {
                        LocalVowifiController.State cur = lv.state();
                        if (cur != null && cur.reconnecting && !cur.permanentFailure && cur.nextRetryAtMs > 0) {
                            toastRes = R.string.guide_apply_applied_toast;
                        } else {
                            errMsg = applyEx.getMessage();
                        }
                    }
                }
            } catch (Exception saveEx) {
                errMsg = saveEx.getMessage();
            }
            final boolean finalSaved = savedOk;
            final int finalToast = toastRes;
            final String finalErr = errMsg;
            Activity act = getActivity();
            if (act != null) {
                act.runOnUiThread(() -> {
                    if (!isAdded()) return;
                    holder.saveStartBtn.setEnabled(true);
                    holder.saveOnlyBtn.setEnabled(true);
                    if (finalSaved) {
                        draftsByCard.remove(holder.draftKey);
                    }
                    if (finalErr != null && !finalErr.isEmpty()) {
                        bridge.showError(finalErr);
                    } else {
                        Toast.makeText(c, finalToast, Toast.LENGTH_SHORT).show();
                    }
                    refreshState();
                });
            }
        });
    }

    private void updateCcidCardsDynamic(Context c, AgentService svc, List<UsbDevice> devices,
                                        List<UsbReaderArbiter.ReaderSnapshot> snaps,
                                        LocalVowifiController lv, LocalProxyPoolStore.Snapshot poolSnap) {
        Map<String, UsbDevice> keyToDevice = new LinkedHashMap<>();
        for (UsbDevice d : devices) {
            keyToDevice.put(bridge.usbReaderKey(d), d);
        }
        Map<String, UsbReaderArbiter.ReaderSnapshot> snapMap = new LinkedHashMap<>();
        for (UsbReaderArbiter.ReaderSnapshot s : snaps) {
            if (s.attached) snapMap.put(s.readerKey, s);
        }
        UsbPreferences prefs = bridge.usbPreferences();
        boolean zh = CardLifecycleGuideView.isZh(c);
        LocalVowifiController.State lvState = lv == null ? null : lv.state();

        for (ReaderCardHolder holder : ccidHolders.values()) {
            String key = holder.readerKey;
            UsbReaderArbiter.ReaderSnapshot snap = snapMap.get(key);
            UsbDevice dev = keyToDevice.get(key);
            boolean hasPerm = snap != null ? snap.hasPermission : (dev != null && bridge.hasUsbPermission(dev));
            UsbPreferences.ReaderPref pref = prefs == null
                ? new UsbPreferences.ReaderPref(key, holder.label, true, UsbPreferences.PreferredMode.AUTO, false)
                : prefs.getReaderPref(key, holder.label);

            bindReaderStateBadge(holder.stateBadge, snap, hasPerm, pref.autoConnect);
            holder.atrTv.setVisibility(View.GONE);

            LocalVowifiController.SimIdentity sim = lv == null ? null : lv.simForReader(key);
            if (snap != null && snap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED && sim != null && !sim.iccid.isEmpty()) {
                String spnPart = sim.efSpn.isEmpty() ? "" : (sim.efSpn + " · ");
                String numPart = sim.msisdn.isEmpty() ? UiLabels.cardSuffix(c, sim.iccid) : sim.msisdn;
                holder.simTv.setText(spnPart + numPart);
                holder.simTv.setVisibility(View.VISIBLE);
            } else {
                holder.simTv.setVisibility(View.GONE);
            }

            bindApduBadge(holder.apduBadge, snap);

            if (snap != null && !snap.lastError.isEmpty()) {
                holder.errTv.setText(snap.lastError);
                holder.errTv.setVisibility(View.VISIBLE);
            } else {
                holder.errTv.setVisibility(View.GONE);
            }

            boolean showShape = (snap != null && "device_shape".equals(snap.resetStage)) || isCompositeUsbDevice(dev);
            holder.shapeTv.setVisibility(showShape ? View.VISIBLE : View.GONE);

            CardLifecycleGuide.Input guideInput = CardLifecycleGuideView.buildInput(
                bridge, key, holder.label, snap, hasPerm);
            CardLifecycleGuide.GuideModel guideModel = CardLifecycleGuide.deriveForReader(guideInput, zh);
            holder.guideView.bind(guideModel, actionId -> handleGuideAction(c, svc, key, dev, lv, actionId));

            if (holder.modeGroup != null) {
                holder.updatingMode = true;
                boolean isRemote = snap != null && snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED;
                holder.modeGroup.check(isRemote ? holder.remoteBtnId : holder.localBtnId);
                boolean enabled = snap != null && snap.attached;
                holder.modeGroup.setEnabled(enabled);
                holder.localBtn.setEnabled(enabled);
                holder.remoteBtn.setEnabled(enabled && !bridge.isMemberRole());
                holder.updatingMode = false;
            }

            if (holder.autoRegSw != null && lv != null) {
                holder.updatingControls = true;
                boolean autoRegVal = lv.getOverrides().autoRegisterOnLocal;
                if (holder.autoRegSw.isChecked() != autoRegVal) {
                    holder.autoRegSw.setChecked(autoRegVal);
                }
                holder.updatingControls = false;

                boolean hasKnownCard = holder.targetCardId != null && !holder.targetCardId.isEmpty();
                boolean storageUnrecoverable = lvState != null && lvState.policyStorageUnrecoverable;
                if (holder.saveStartBtn != null) holder.saveStartBtn.setEnabled(hasKnownCard && !storageUnrecoverable);
                if (holder.saveOnlyBtn != null) holder.saveOnlyBtn.setEnabled(hasKnownCard);

                if (holder.effectiveRouteTv != null) {
                    if (!hasKnownCard) {
                        holder.effectiveRouteTv.setText(R.string.guide_waiting_iccid_for_binding);
                        holder.effectiveRouteTv.setTextColor(ThemeTokens.warning(c));
                    } else if (poolSnap != null && !poolSnap.healthy) {
                        holder.effectiveRouteTv.setText(R.string.guide_effective_route_unreadable);
                        holder.effectiveRouteTv.setTextColor(ThemeTokens.error(c));
                    } else if (poolSnap != null) {
                        LocalProxyPoolStore.CardBinding cb = poolSnap.cardBindings.get(holder.targetCardId);
                        String effProxyId = cb != null ? cb.proxyId : poolSnap.defaultProxyId;
                        String effImei = (cb != null && !cb.imei.isEmpty()) ? cb.imei : poolSnap.defaultImei;
                        LocalProxyPoolStore.ProxyProfile prof = LocalProxyPoolStore.MODE_DIRECT.equals(effProxyId)
                            ? null : poolSnap.findProfile(effProxyId);
                        String effProxyLabel = LocalProxyPoolStore.MODE_DIRECT.equals(effProxyId)
                            ? getString(R.string.local_proxy_direct_tag)
                            : (prof != null ? prof.name : ("Missing (" + effProxyId + ")"));
                        holder.effectiveRouteTv.setText(getString(R.string.guide_effective_route_summary, effProxyLabel, effImei));
                        holder.effectiveRouteTv.setTextColor(ThemeTokens.textSecondary(c));
                    }
                }

                if (holder.vowifiToggleBtn != null) {
                    boolean ownsSession = lvState != null && (key.equals(lvState.readerKey) || lvState.readerKey.isEmpty());
                    boolean activeOrRetrying = ownsSession && lvState != null && (
                        lvState.imsRegistered
                            || lvState.registrationState == LocalVowifiController.RegistrationState.REGISTERING
                            || lvState.reconnecting);
                    if (storageUnrecoverable && !activeOrRetrying) {
                        holder.vowifiToggleBtn.setText(R.string.guide_policy_storage_unrecoverable_btn);
                        holder.vowifiToggleBtn.setEnabled(false);
                        holder.vowifiToggleBtn.setOnClickListener(null);
                    } else if (activeOrRetrying) {
                        holder.vowifiToggleBtn.setEnabled(true);
                        holder.vowifiToggleBtn.setText(R.string.local_vowifi_stop_retry);
                        holder.vowifiToggleBtn.setOnClickListener(v -> stopVoWiFiChecked(lv));
                    } else {
                        holder.vowifiToggleBtn.setEnabled(true);
                        holder.vowifiToggleBtn.setText(R.string.local_vowifi_retry_now);
                        final String cardForRecover = holder.targetCardId;
                        final boolean needsRecovery = lvState != null
                            && (lvState.isCarrierPolicyUnknownFor(cardForRecover, key)
                                || lvState.isPermanentFailureFor(cardForRecover, key));
                        holder.vowifiToggleBtn.setOnClickListener(v -> {
                            if (needsRecovery) {
                                confirmPermanentRecovery(lv, key, cardForRecover);
                            } else {
                                startOrRetryVoWiFi(lv, key, cardForRecover, false);
                            }
                        });
                    }
                }
            }
        }
    }

    private void handleGuideAction(Context c, AgentService svc, String key, UsbDevice dev,
                                   LocalVowifiController lv, CardLifecycleGuide.ActionId actionId) {
        if (actionId == null) return;
        switch (actionId) {
            case GRANT_USB:
                if (dev != null) {
                    bridge.requestReaderAccess(bridge.usbLegacyAttachmentKey(dev));
                }
                break;
            case CONNECT_USB:
            case RESCAN_USB:
                svc.syncAttachedUsbWithArbiter(true);
                lastCcidStructuralSig = "";
                refreshState();
                break;
            case RESET_USB:
                svc.resetUsbReader(key, false,
                    s -> { if (!isAdded()) return; lastCcidStructuralSig = ""; refreshState(); },
                    err -> { if (isAdded()) bridge.showError(err.getMessage()); });
                break;
            case READ_SIM:
                if (lv != null) {
                    bridge.ioExecutor().execute(() -> {
                        try {
                            lv.observeSimIdentity(key);
                            Activity act = getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (isAdded()) refreshState(); });
                        } catch (Exception ex) {
                            Activity act = getActivity();
                            if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
                        }
                    });
                }
                break;
            case START_VOWIFI:
                if (lv != null) {
                    LocalVowifiController.State st = lv.state();
                    if (st != null && st.policyStorageUnrecoverable) {
                        bridge.showError(getString(R.string.guide_policy_storage_unrecoverable_msg));
                    } else {
                        startOrRetryVoWiFi(lv, key, "", false);
                    }
                }
                break;
            case RECOVER_PERMANENT:
                if (lv != null) {
                    LocalVowifiController.State st = lv.state();
                    if (st != null && st.policyStorageUnrecoverable) {
                        bridge.showError(getString(R.string.guide_policy_storage_unrecoverable_msg));
                    } else {
                        LocalVowifiController.SimIdentity obs = lv.simForReader(key);
                        confirmPermanentRecovery(lv, key, obs == null ? "" : obs.iccid);
                    }
                }
                break;
            case RECONNECT_VOWIFI:
                if (lv != null) {
                    LocalVowifiController.State st = lv.state();
                    LocalVowifiController.SimIdentity obs = lv.simForReader(key);
                    String obsCard = obs == null ? "" : obs.iccid;
                    if (st != null && st.policyStorageUnrecoverable) {
                        bridge.showError(getString(R.string.guide_policy_storage_unrecoverable_msg));
                    } else if (st != null && (st.isPermanentFailureFor(obsCard, key) || st.isCarrierPolicyUnknownFor(obsCard, key))) {
                        confirmPermanentRecovery(lv, key, obsCard);
                    } else if (st != null && st.reconnecting && key.equals(st.readerKey)) {
                        lv.retryNow();
                        refreshState();
                    } else {
                        startOrRetryVoWiFi(lv, key, "", false);
                    }
                }
                break;
            case STOP_VOWIFI:
                if (lv != null) {
                    stopVoWiFiChecked(lv);
                }
                break;
            case OPEN_PROXY_POOL:
            case OPEN_OVERRIDES:
                bridge.openTab(AppBridge.TAB_SETTINGS);
                break;
            case GO_CALLS:
                bridge.openTab(AppBridge.TAB_CALLS);
                break;
            case GO_MESSAGES:
                bridge.openTab(AppBridge.TAB_MESSAGES);
                break;
            case SWITCH_LOCAL:
                ReaderModeSwitcher.switchWithConfirm(this, svc, bridge, key, UsbReaderArbiter.OwnerMode.LOCAL_OWNED,
                    () -> { lastCcidStructuralSig = ""; refreshState(); },
                    () -> { lastCcidStructuralSig = ""; refreshState(); });
                break;
            case SWITCH_REMOTE:
                ReaderModeSwitcher.switchWithConfirm(this, svc, bridge, key, UsbReaderArbiter.OwnerMode.REMOTE_SHARED,
                    () -> { lastCcidStructuralSig = ""; refreshState(); },
                    () -> { lastCcidStructuralSig = ""; refreshState(); });
                break;
            case OPEN_LOGIN:
                bridge.openTab(AppBridge.TAB_HOME);
                break;
        }
    }

    private void postToActiveUi(Handler mainHandler, Runnable action) {
        mainHandler.post(() -> {
            if (!isAdded() || binding == null || bridge == null || getContext() == null) return;
            action.run();
        });
    }

    private void stopVoWiFiChecked(LocalVowifiController lv) {
        if (!isAdded() || bridge == null) return;
        final Handler mainHandler = new Handler(Looper.getMainLooper());
        bridge.ioExecutor().execute(() -> {
            String err = null;
            try {
                lv.unregisterChecked();
            } catch (Exception ex) {
                err = ex.getMessage();
            }
            final String finalErr = err;
            postToActiveUi(mainHandler, () -> {
                if (finalErr != null && !finalErr.isEmpty()) {
                    bridge.showError(finalErr);
                }
                refreshState();
            });
        });
    }

    private void confirmPermanentRecovery(LocalVowifiController lv, String key, String cardId) {
        String cleanCard = cardId == null ? "" : cardId.trim();
        if (cleanCard.isEmpty()) {
            if (!isAdded() || bridge == null) return;
            final Handler mainHandler = new Handler(Looper.getMainLooper());
            bridge.ioExecutor().execute(() -> {
                String readIccid = "";
                String readErr = null;
                try {
                    LocalVowifiController.SimIdentity observed = lv.observeSimIdentity(key);
                    if (observed != null && observed.iccid != null) {
                        readIccid = observed.iccid.trim();
                    }
                } catch (Exception ex) {
                    readErr = ex.getMessage();
                }
                final String finalIccid = readIccid;
                final String finalErr = readErr;
                postToActiveUi(mainHandler, () -> {
                    if (finalIccid.isEmpty()) {
                        bridge.showError(finalErr != null && !finalErr.isEmpty()
                            ? finalErr : getString(R.string.guide_waiting_iccid_for_binding));
                        refreshState();
                        return;
                    }
                    UsbReaderArbiter arb = bridge.arbiter();
                    UsbReaderArbiter.ReaderSnapshot curSnap = arb == null ? null : arb.snapshot(key);
                    LocalVowifiController.SimIdentity curObs = lv.simForReader(key);
                    String curIccid = (curObs == null || curObs.iccid == null) ? "" : curObs.iccid.trim();
                    if ((curSnap != null && (!curSnap.attached || curSnap.state != UsbReaderArbiter.ReaderState.LOCAL_OWNED))
                            || (!curIccid.isEmpty() && !finalIccid.equals(curIccid))) {
                        refreshState();
                        return;
                    }
                    bridge.showConfirm(
                        getString(R.string.guide_permanent_recover_confirm, UiLabels.middleIccid(finalIccid)),
                        () -> startOrRetryVoWiFi(lv, key, finalIccid, true));
                });
            });
            return;
        }
        bridge.showConfirm(
            getString(R.string.guide_permanent_recover_confirm, UiLabels.middleIccid(cleanCard)),
            () -> startOrRetryVoWiFi(lv, key, cleanCard, true));
    }

    private void startOrRetryVoWiFi(LocalVowifiController lv, String key, String expectedCardId, boolean clearPermanent) {
        if (!isAdded() || bridge == null) return;
        final Handler mainHandler = new Handler(Looper.getMainLooper());
        bridge.ioExecutor().execute(() -> {
            try {
                if (clearPermanent) {
                    lv.acknowledgePermanentFailureAndRegister(key, expectedCardId);
                } else {
                    lv.register(key, null);
                }
                postToActiveUi(mainHandler, this::refreshState);
            } catch (Exception e) {
                LocalVowifiController.State cur = lv.state();
                postToActiveUi(mainHandler, () -> {
                    if (!(cur != null && cur.reconnecting && !cur.permanentFailure && cur.nextRetryAtMs > 0)) {
                        bridge.showError(e.getMessage());
                    }
                    refreshState();
                });
            }
        });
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
        LinearLayout section = ThemeTokens.slateCard(c);
        LinearLayout hdr = ThemeTokens.horizontalRow(c, 0, 4);
        hdr.addView(ThemeTokens.sectionTitle(c, R.string.usb_omapi_section), new LinearLayout.LayoutParams(0, -2, 1));
        ImageButton omapiInfoBtn = InfoPopoverHelper.createButton(c, getString(R.string.usb_omapi_section), 36, () -> {
            List<InfoPopoverHelper.SpecItem> specs = new ArrayList<>();
            if (rows != null) {
                for (int i = 0; i < rows.length(); i++) {
                    JSONObject r = rows.optJSONObject(i);
                    if (r == null) continue;
                    String name = r.optString("reader_name");
                    if (!name.startsWith("OMAPI-")) continue;
                    String cardId = r.optString("card_id");
                    JSONObject sim = r.optJSONObject("sim");
                    String st = sim == null ? "unavailable" : sim.optString("identity_state");
                    InfoPopoverHelper.addIfPresent(specs, name, (cardId.isEmpty() ? getString(R.string.iccid_missing) : cardId) + " · " + st);
                }
            }
            return specs;
        });
        hdr.addView(omapiInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 36), ThemeTokens.dp(c, 36)));
        section.addView(hdr);

        if (rows != null) {
            for (int i = 0; i < rows.length(); i++) {
                JSONObject r = rows.optJSONObject(i);
                if (r == null) continue;
                String name = r.optString("reader_name");
                if (!name.startsWith("OMAPI-")) continue;
                JSONObject sim = r.optJSONObject("sim");
                String st = sim == null ? "unavailable" : sim.optString("identity_state");
                TextView tv = ThemeTokens.text(c, name + " · " + st, 13f);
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
        if (snap.hasActiveOrQueuedBarrier()) {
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

    /**
     * Structural signature intentionally excludes telemetry ticks (atrHex, APDU class,
     * barrier state, VoWiFi stage, retry countdown) so dynamic updates run in place
     * without destroying EditText focus or cursor position.
     */
    private String buildCcidStructuralSignature(List<UsbDevice> devices,
                                                List<UsbReaderArbiter.ReaderSnapshot> snaps,
                                                LocalVowifiController lv,
                                                LocalProxyPoolStore.Snapshot poolSnap) {
        StringBuilder sb = new StringBuilder();
        Map<String, UsbDevice> devMap = new LinkedHashMap<>();
        for (UsbDevice d : devices) {
            String k = bridge.usbReaderKey(d);
            devMap.put(k, d);
            sb.append("D:").append(k).append(':').append(bridge.hasUsbPermission(d))
                .append(':').append(isCompositeUsbDevice(d)).append(';');
        }
        for (UsbReaderArbiter.ReaderSnapshot s : snaps) {
            if (!s.attached) continue;
            String bucket = s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED ? "L"
                : s.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED ? "R"
                : s.state == UsbReaderArbiter.ReaderState.DETACHED ? "X"
                : s.state == UsbReaderArbiter.ReaderState.ERROR_RECOVERY ? "E" : "O";
            String obsIccid = (lv != null && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED)
                ? lv.simForReader(s.readerKey).iccid : "";
            sb.append("S:").append(s.readerKey).append(':').append(bucket)
                .append(':').append(s.hasPermission).append(':').append(obsIccid).append(';');
        }
        if (poolSnap != null) {
            sb.append("P:").append(poolSnap.healthy).append(':');
            for (LocalProxyPoolStore.ProxyProfile p : poolSnap.profiles) {
                sb.append(p.id).append('=').append(p.name).append(',');
            }
        }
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
