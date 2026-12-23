package com.lovitus.mddagent.ui.home;

import android.content.Context;
import android.graphics.Typeface;
import android.hardware.usb.UsbDevice;
import android.os.Bundle;
import android.view.Gravity;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.ImageButton;
import android.widget.LinearLayout;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.PermissionReadiness;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.databinding.FragmentHomeBinding;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.CardLifecycleGuide;
import com.lovitus.mddagent.ui.common.CardLifecycleGuideView;
import com.lovitus.mddagent.ui.common.InlineErrorBanner;
import com.lovitus.mddagent.ui.common.ReaderModeSwitcher;
import com.lovitus.mddagent.ui.common.SimChipView;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** Unified Home dashboard supporting both Online Unified Mode and Offline Local Mode. */
public final class HomeFragment extends Fragment {
    private FragmentHomeBinding binding;
    private AppBridge bridge;

    private StatusBadgeView modeBadge;
    private TextView homeConnection;
    private TextView homeAvailability;
    private TextView homeReaders;
    private TextView homeLines;
    private TextView homeDirectoryNotice;
    private TextView homeActivity;
    private TextView homeUsbState;
    private MaterialSwitch homeAvailable;
    private LinearLayout homeEvents;
    private LinearLayout homeReaderDetailsBox;
    private LinearLayout usbOwnerRows;
    private LinearLayout quickSimRows;
    private MaterialButton homeReaderToggleBtn;
    private boolean readerDetailsExpanded;
    private boolean updatingAvailability;
    private long homeEventsRevision = -1;
    private String builtStateKey = "";
    private String usbOwnerStructureSig = "";
    private final Map<String, UsbOwnerRowHolder> usbOwnerHolders = new LinkedHashMap<>();

    private static final class UsbOwnerRowHolder {
        final StatusBadgeView ownerBadge;
        final CardLifecycleGuideView compactGuide;

        UsbOwnerRowHolder(StatusBadgeView ownerBadge, CardLifecycleGuideView compactGuide) {
            this.ownerBadge = ownerBadge;
            this.compactGuide = compactGuide;
        }
    }

    @Override
    public void onAttach(@NonNull Context context) {
        super.onAttach(context);
        if (context instanceof AppBridge) {
            bridge = (AppBridge) context;
        }
    }

    @Nullable
    @Override
    public View onCreateView(@NonNull LayoutInflater inflater, @Nullable ViewGroup container,
                             @Nullable Bundle savedInstanceState) {
        binding = FragmentHomeBinding.inflate(inflater, container, false);
        builtStateKey = "";
        rebuildAndBind();
        return binding.getRoot();
    }

    @Override
    public void onDestroyView() {
        if (bridge != null) bridge.onHomeDestroyView();
        super.onDestroyView();
        binding = null;
        homeConnection = null;
        homeAvailability = null;
        homeReaders = null;
        homeLines = null;
        homeDirectoryNotice = null;
        homeActivity = null;
        homeUsbState = null;
        homeAvailable = null;
        homeEvents = null;
        homeReaderDetailsBox = null;
        usbOwnerRows = null;
        quickSimRows = null;
        homeReaderToggleBtn = null;
        modeBadge = null;
        usbOwnerStructureSig = "";
        usbOwnerHolders.clear();
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        String nextKey = computeStructureKey();
        if (!nextKey.equals(builtStateKey)) {
            rebuildAndBind();
            return;
        }
        bindDynamicValues();
    }

    private String computeStructureKey() {
        if (!bridge.isStorageLoaded() || bridge.isResettingStorage()) return "loading";
        if (!bridge.storageError().isEmpty()) return "storage_error:" + bridge.storageError();
        boolean notifOk = bridge.hasNotificationPermission();
        boolean batteryOk = bridge.isIgnoringBatteryOptimizations();
        boolean showPermWarn = !PermissionReadiness.isInstrumentationTestProcess() && (!notifOk || !batteryOk);
        return "ready:" + bridge.isLoggedIn() + ":" + (bridge.service() != null)
            + ":" + showPermWarn + ":" + notifOk + ":" + batteryOk;
    }

    private void rebuildAndBind() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        LinearLayout content = binding.homeContent;
        content.removeAllViews();
        homeConnection = null;
        homeAvailability = null;
        homeReaders = null;
        homeLines = null;
        homeDirectoryNotice = null;
        homeActivity = null;
        homeUsbState = null;
        homeAvailable = null;
        homeEvents = null;
        homeReaderDetailsBox = null;
        usbOwnerRows = null;
        quickSimRows = null;
        homeReaderToggleBtn = null;
        modeBadge = null;
        homeEventsRevision = -1;
        usbOwnerStructureSig = "";
        usbOwnerHolders.clear();

        builtStateKey = computeStructureKey();

        if (!bridge.isStorageLoaded() || bridge.isResettingStorage()) {
            LinearLayout waitCard = ThemeTokens.surfaceCard(c);
            waitCard.addView(ThemeTokens.text(c, getString(R.string.reading_settings), 14.5f));
            content.addView(waitCard);
            return;
        }

        if (!bridge.storageError().isEmpty()) {
            InlineErrorBanner banner = new InlineErrorBanner(c);
            banner.showError(getString(R.string.settings_unavailable), bridge.storageError(), null, null);
            LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(-1, -2);
            blp.bottomMargin = ThemeTokens.dp(c, 12);
            content.addView(banner, blp);

            LinearLayout errCard = ThemeTokens.surfaceCard(c);
            MaterialButton retryBtn = ThemeTokens.tonalButton(c, getString(R.string.storage_retry), R.drawable.ic_mdd_refresh);
            retryBtn.setOnClickListener(v -> bridge.reloadStorage());
            errCard.addView(retryBtn);

            MaterialButton resetBtn = ThemeTokens.dangerButton(c, getString(R.string.storage_reset), 0);
            resetBtn.setId(R.id.storage_reset);
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
            rlp.topMargin = ThemeTokens.dp(c, 8);
            resetBtn.setOnClickListener(v -> bridge.requestStorageReset());
            errCard.addView(resetBtn, rlp);

            if (bridge.hasActiveRemoteCall()) {
                MaterialButton endBtn = ThemeTokens.dangerButton(c, getString(R.string.end_known_call), 0);
                LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
                elp.topMargin = ThemeTokens.dp(c, 8);
                endBtn.setOnClickListener(v -> bridge.hangupActiveRemoteCall());
                errCard.addView(endBtn, elp);
            }
            content.addView(errCard);
            return;
        }

        boolean loggedIn = bridge.isLoggedIn();
        JSONObject cfg = bridge.savedConfig();

        // 1. Unified Mode Hero Card (Online Unified vs Offline Local Mode)
        LinearLayout hero = ThemeTokens.card(c,
            loggedIn ? ThemeTokens.bgCard(c) : ThemeTokens.tonalTealBg(c),
            loggedIn ? ThemeTokens.tonalTealStroke(c) : ThemeTokens.tonalTealStroke(c),
            16, 14, 12);

        LinearLayout heroTop = ThemeTokens.horizontalRow(c, 0, 6);
        modeBadge = new StatusBadgeView(c);
        modeBadge.setBadge(
            getString(loggedIn ? R.string.mode_online_unified : R.string.mode_offline_local),
            loggedIn ? StatusBadgeView.Tone.OK : StatusBadgeView.Tone.INFO
        );
        heroTop.addView(modeBadge, new LinearLayout.LayoutParams(-2, -2));
        heroTop.addView(new View(c), new LinearLayout.LayoutParams(0, 1, 1));

        ImageButton refreshBtn = ThemeTokens.toolButton(c, R.drawable.ic_mdd_refresh,
            getString(R.string.home_reconnect_refresh), () -> {
                if (bridge.service() == null) return;
                if (bridge.isLoggedIn() && !bridge.isAvailable()) {
                    bridge.startAvailability();
                } else {
                    bridge.refreshLineNumbers(true);
                    bridge.syncMessages();
                    if (bridge.service() != null) bridge.service().syncAttachedUsbWithArbiter(false);
                    LocalVowifiController lvRefresh = bridge.localVowifi();
                    if (lvRefresh != null && lvRefresh.state().reconnecting) {
                        lvRefresh.retryNow();
                    }
                    refreshState();
                }
            });
        heroTop.addView(refreshBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 44), ThemeTokens.dp(c, 44)));
        hero.addView(heroTop);

        homeConnection = ThemeTokens.text(c, "", 18f);
        homeConnection.setId(R.id.home_connection_state);
        homeConnection.setTypeface(null, Typeface.BOLD);
        hero.addView(homeConnection);

        if (loggedIn) {
            TextView srv = ThemeTokens.text(c,
                cfg.optString("server") + " · " + getString(cfg.optString("pin").isEmpty() ? R.string.tls_system : R.string.tls_pinned),
                12f);
            srv.setTextColor(ThemeTokens.textSecondary(c));
            hero.addView(srv);

            View div = new View(c);
            div.setBackgroundColor(ThemeTokens.divider(c));
            LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(-1, Math.max(1, ThemeTokens.dp(c, 1)));
            dlp.setMargins(0, ThemeTokens.dp(c, 8), 0, ThemeTokens.dp(c, 6));
            hero.addView(div, dlp);

            homeAvailable = new MaterialSwitch(c);
            homeAvailable.setId(R.id.home_availability_toggle);
            homeAvailable.setText(R.string.stay_connected);
            homeAvailable.setTextSize(14f);
            homeAvailable.setMinHeight(ThemeTokens.dp(c, 48));
            homeAvailable.setOnCheckedChangeListener((v, checked) -> {
                if (updatingAvailability || bridge.service() == null) return;
                if (checked) bridge.startAvailability();
                else bridge.pauseAvailability();
                refreshState();
            });
            hero.addView(homeAvailable, new LinearLayout.LayoutParams(-1, -2));

            homeAvailability = ThemeTokens.text(c, "", 12f);
            homeAvailability.setId(R.id.home_availability_state);
            hero.addView(homeAvailability);
        } else {
            TextView sub = ThemeTokens.text(c, getString(R.string.offline_mode_hero_subtitle), 13f);
            sub.setTextColor(ThemeTokens.textSecondary(c));
            hero.addView(sub);

            homeAvailability = ThemeTokens.text(c, "", 12f);
            homeAvailability.setId(R.id.home_availability_state);
            hero.addView(homeAvailability);
        }
        content.addView(hero);

        // 1b. Permission & Background Keepalive Readiness Card (shown on real devices if missing)
        boolean notifOk = bridge.hasNotificationPermission();
        boolean batteryOk = bridge.isIgnoringBatteryOptimizations();
        if (!PermissionReadiness.isInstrumentationTestProcess() && (!notifOk || !batteryOk)) {
            LinearLayout permCard = ThemeTokens.card(c, ThemeTokens.warningBg(c), ThemeTokens.warningStroke(c), 14, 12, 12);
            permCard.setId(R.id.home_permission_card);
            TextView pTitle = ThemeTokens.text(c, getString(R.string.perm_readiness_title), 14.5f);
            pTitle.setTypeface(null, Typeface.BOLD);
            pTitle.setTextColor(ThemeTokens.warning(c));
            permCard.addView(pTitle);

            TextView pBody = ThemeTokens.text(c, getString(R.string.perm_readiness_body), 12.5f);
            pBody.setTextColor(ThemeTokens.textSecondary(c));
            LinearLayout.LayoutParams pblp = new LinearLayout.LayoutParams(-1, -2);
            pblp.topMargin = ThemeTokens.dp(c, 4);
            permCard.addView(pBody, pblp);

            LinearLayout pActions = ThemeTokens.horizontalRow(c, 8, 0);
            int added = 0;
            if (!notifOk) {
                MaterialButton nBtn = ThemeTokens.tonalButton(c, getString(R.string.perm_enable_notifications), 0);
                nBtn.setOnClickListener(v -> bridge.requestNotificationPermissionOrSettings());
                ThemeTokens.addWeighted(pActions, nBtn, 0);
                added++;
            }
            if (!batteryOk) {
                MaterialButton bBtn = ThemeTokens.outlinedButton(c, getString(R.string.perm_allow_background));
                bBtn.setOnClickListener(v -> bridge.openBatterySettings());
                ThemeTokens.addWeighted(pActions, bBtn, added > 0 ? 8 : 0);
            }
            permCard.addView(pActions);
            content.addView(permCard);
        }

        // 2. USB CCID Reader Owner & Quick eSIM Card
        LinearLayout readerCard = ThemeTokens.slateCard(c);
        LinearLayout readerHeader = ThemeTokens.horizontalRow(c, 0, 4);
        TextView rTitle = ThemeTokens.sectionTitle(c, R.string.home_readers_optional);
        readerHeader.addView(rTitle, new LinearLayout.LayoutParams(0, -2, 1));
        homeReaderToggleBtn = ThemeTokens.chip(c, 0, getString(R.string.toggle_details),
            ThemeTokens.textSecondary(c), ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), () -> {
                readerDetailsExpanded = !readerDetailsExpanded;
                syncReaderCollapse();
            });
        readerHeader.addView(homeReaderToggleBtn);
        readerCard.addView(readerHeader);

        homeReaders = ThemeTokens.text(c, "", 13f);
        homeReaders.setId(R.id.home_reader_state);
        readerCard.addView(homeReaders);

        usbOwnerRows = new LinearLayout(c);
        usbOwnerRows.setOrientation(LinearLayout.VERTICAL);
        readerCard.addView(usbOwnerRows);

        homeReaderDetailsBox = new LinearLayout(c);
        homeReaderDetailsBox.setOrientation(LinearLayout.VERTICAL);
        homeUsbState = ThemeTokens.text(c, "", 12.5f);
        homeUsbState.setId(R.id.home_usb_state);
        homeReaderDetailsBox.addView(homeUsbState);

        LinearLayout readerActions = ThemeTokens.horizontalRow(c, 8, 0);
        MaterialButton openEsimBtn = ThemeTokens.tonalButton(c, getString(R.string.open_esim), R.drawable.ic_mdd_esim);
        openEsimBtn.setId(R.id.home_open_esim);
        openEsimBtn.setOnClickListener(v -> bridge.openEsim());
        ThemeTokens.addWeighted(readerActions, openEsimBtn, 0);

        MaterialButton openReadersBtn = ThemeTokens.outlinedButton(c, getString(R.string.readers));
        openReadersBtn.setId(R.id.home_open_readers);
        openReadersBtn.setIconResource(R.drawable.ic_mdd_sim_card);
        openReadersBtn.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        openReadersBtn.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_READERS));
        ThemeTokens.addWeighted(readerActions, openReadersBtn, 8);
        homeReaderDetailsBox.addView(readerActions);

        readerCard.addView(homeReaderDetailsBox);
        content.addView(readerCard);

        // 3. Communications & Quick SIMs Card
        LinearLayout commCard = ThemeTokens.surfaceCard(c);
        commCard.addView(ThemeTokens.sectionTitle(c, R.string.home_communications));

        homeLines = ThemeTokens.text(c, "", 14.5f);
        homeLines.setId(R.id.home_line_state);
        homeLines.setTypeface(null, Typeface.BOLD);
        commCard.addView(homeLines);

        homeDirectoryNotice = ThemeTokens.text(c, "", 12.5f);
        homeDirectoryNotice.setId(R.id.home_directory_notice);
        homeDirectoryNotice.setTextColor(ThemeTokens.warning(c));
        homeDirectoryNotice.setBackground(ThemeTokens.rounded(c, ThemeTokens.warningBg(c), ThemeTokens.warningStroke(c), 10, 1));
        homeDirectoryNotice.setPadding(ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 6));
        homeDirectoryNotice.setVisibility(View.GONE);
        LinearLayout.LayoutParams warnLp = new LinearLayout.LayoutParams(-1, -2);
        warnLp.topMargin = ThemeTokens.dp(c, 6);
        commCard.addView(homeDirectoryNotice, warnLp);

        quickSimRows = new LinearLayout(c);
        quickSimRows.setOrientation(LinearLayout.VERTICAL);
        LinearLayout.LayoutParams qLp = new LinearLayout.LayoutParams(-1, -2);
        qLp.topMargin = ThemeTokens.dp(c, 6);
        commCard.addView(quickSimRows, qLp);

        LinearLayout lineActions = ThemeTokens.horizontalRow(c, 8, 6);
        MaterialButton callsBtn = ThemeTokens.tonalButton(c, getString(R.string.calls), R.drawable.ic_mdd_call);
        callsBtn.setId(R.id.home_open_calls);
        callsBtn.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_CALLS));
        ThemeTokens.addWeighted(lineActions, callsBtn, 0);

        MaterialButton msgBtn = ThemeTokens.tonalButton(c, getString(R.string.messages), R.drawable.ic_mdd_message);
        msgBtn.setId(R.id.home_open_messages);
        msgBtn.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_MESSAGES));
        ThemeTokens.addWeighted(lineActions, msgBtn, 8);
        commCard.addView(lineActions);

        homeActivity = ThemeTokens.text(c, "", 12f);
        homeActivity.setId(R.id.home_activity_state);
        commCard.addView(homeActivity);
        content.addView(commCard);

        // 4. Optional Gateway Sign-In Card (when logged out)
        if (!loggedIn) {
            LinearLayout loginHost = ThemeTokens.surfaceCard(c);
            loginHost.addView(ThemeTokens.sectionTitle(c, R.string.optional_gateway_signin));
            bridge.populateLoginSection(loginHost);
            content.addView(loginHost);
        }

        // 5. Recent Activity & Tools Card
        LinearLayout eventsCard = ThemeTokens.surfaceCard(c);
        eventsCard.addView(ThemeTokens.sectionTitle(c, R.string.home_recent_events_section));
        homeEvents = new LinearLayout(c);
        homeEvents.setId(R.id.home_recent_events);
        homeEvents.setOrientation(LinearLayout.VERTICAL);
        eventsCard.addView(homeEvents);

        LinearLayout tools = ThemeTokens.horizontalRow(c, 10, 0);
        MaterialButton diagBtn = ThemeTokens.outlinedButton(c, getString(R.string.diagnostics));
        diagBtn.setId(R.id.home_diagnostics);
        diagBtn.setOnClickListener(v -> bridge.openDiagnostics());
        ThemeTokens.addWeighted(tools, diagBtn, 0);

        MaterialButton settingsBtn = ThemeTokens.outlinedButton(c, getString(R.string.settings));
        settingsBtn.setId(R.id.home_settings);
        settingsBtn.setIconResource(R.drawable.ic_mdd_settings);
        settingsBtn.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        settingsBtn.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_SETTINGS));
        ThemeTokens.addWeighted(tools, settingsBtn, 8);
        eventsCard.addView(tools);
        content.addView(eventsCard);

        bindDynamicValues();
    }

    private void syncReaderCollapse() {
        if (homeReaderDetailsBox == null || homeReaderToggleBtn == null) return;
        homeReaderDetailsBox.setVisibility(readerDetailsExpanded ? View.VISIBLE : View.GONE);
        homeReaderToggleBtn.setText(readerDetailsExpanded ? R.string.hide_details : R.string.toggle_details);
    }

    private void bindDynamicValues() {
        if (homeConnection == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        AgentService svc = bridge.service();

        if (homeAvailable != null) {
            updatingAvailability = true;
            homeAvailable.setChecked(bridge.isAvailable());
            homeAvailable.setEnabled(svc != null && !svc.isIntentSaving() && !bridge.savedConfig().isNull("token"));
            updatingAvailability = false;
        }

        if (svc == null) {
            homeConnection.setText(R.string.local_service_connecting);
            homeConnection.setTextColor(ThemeTokens.neutral(c));
            for (TextView tv : new TextView[]{homeAvailability, homeReaders, homeLines, homeActivity}) {
                if (tv != null) {
                    tv.setText(R.string.not_available);
                    tv.setTextColor(ThemeTokens.neutral(c));
                }
            }
            if (homeDirectoryNotice != null) {
                homeDirectoryNotice.setText("");
                homeDirectoryNotice.setTextColor(ThemeTokens.warning(c));
                homeDirectoryNotice.setVisibility(View.GONE);
            }
            if (homeUsbState != null) {
                homeUsbState.setText(R.string.local_service_connecting);
                homeUsbState.setTextColor(ThemeTokens.neutral(c));
            }
            syncReaderCollapse();
            updateEvents(c);
            return;
        }

        boolean loggedIn = bridge.isLoggedIn();
        if (loggedIn) {
            homeConnection.setText(svc.connectionText(c));
            // Preserve exact color semantics from AgentService connection state
            homeConnection.setTextColor(bridge.isOnline() ? ThemeTokens.ok(c)
                : bridge.isAvailable() ? ThemeTokens.warning(c) : ThemeTokens.neutral(c));
            homeAvailability.setText(getString(R.string.home_availability_status,
                getString(bridge.isAvailable() ? R.string.availability_on : R.string.paused)));
            homeAvailability.setTextColor(bridge.isAvailable() ? ThemeTokens.ok(c) : ThemeTokens.neutral(c));
        } else {
            LocalVowifiController lv = bridge.localVowifi();
            LocalVowifiController.State lvState = lv == null ? null : lv.state();
            if (lvState != null && lvState.imsRegistered) {
                homeConnection.setText(getString(R.string.local_vowifi_registered, lvState.localIp));
                homeConnection.setTextColor(ThemeTokens.ok(c));
            } else if (lvState != null && lvState.registrationState == LocalVowifiController.RegistrationState.REGISTERING) {
                homeConnection.setText(lvState.reconnectAttempt > 0
                    ? getString(R.string.local_vowifi_reconnecting_attempt, lvState.reconnectAttempt)
                    : getString(R.string.local_vowifi_registering));
                homeConnection.setTextColor(ThemeTokens.warning(c));
            } else if (lvState != null && lvState.reconnecting && lvState.nextRetryAtMs > 0) {
                homeConnection.setText(getString(R.string.local_vowifi_reconnecting_notif,
                    Math.max(1, lvState.reconnectAttempt)));
                homeConnection.setTextColor(ThemeTokens.warning(c));
            } else if (lvState != null && lvState.registrationState == LocalVowifiController.RegistrationState.FAILED) {
                homeConnection.setText(getString(R.string.local_vowifi_failed, lvState.failureDetail));
                homeConnection.setTextColor(ThemeTokens.error(c));
            } else {
                homeConnection.setText(R.string.offline_mode_hero_title);
                homeConnection.setTextColor(ThemeTokens.primary(c));
            }
            homeAvailability.setText(lvState != null && lvState.imsRegistered
                ? R.string.offline_vowifi_ready_hint : R.string.offline_attach_hint);
            homeAvailability.setTextColor(ThemeTokens.textSecondary(c));
        }

        // USB CCID Readers & Owner card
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
        if (attachedCount > 0 || bridge.isSharing()) {
            readerDetailsExpanded = true;
        }
        syncReaderCollapse();

        if (attachedCount == 0 && !bridge.isSharing()) {
            homeReaders.setText(R.string.no_local_reader_needed);
            homeReaders.setTextColor(ThemeTokens.neutral(c));
        } else {
            String readerSummary;
            if (pendingCount == 0 && remoteCount == 0 && localCount > 0) {
                readerSummary = getString(bridge.isSharing()
                    ? R.string.reader_local_with_share_armed : R.string.usb_owner_local);
            } else if (bridge.isSharing()) {
                readerSummary = svc.isReaderLinkOnline() ? svc.readerStatusText(c) : svc.readerConnectionText(c);
            } else {
                readerSummary = getString(R.string.usb_owner_local);
            }
            homeReaders.setText(getString(R.string.home_reader_status, readerSummary, attachedCount, pendingCount));
            homeReaders.setTextColor(pendingCount > 0 ? ThemeTokens.warning(c) : ThemeTokens.ok(c));
        }

        if (homeUsbState != null) {
            homeUsbState.setText(attachedCount == 0
                ? getString(R.string.reader_usb_none)
                : getString(R.string.reader_count, attachedCount));
            homeUsbState.setTextColor(attachedCount == 0 ? ThemeTokens.neutral(c) : ThemeTokens.ok(c));
        }

        renderUsbOwnerRows(c, snaps);

        // Lines & Directory Notice
        JSONArray lines = bridge.linesArray();
        int callReady = 0;
        int smsReady = 0;
        for (int i = 0; i < lines.length(); i++) {
            JSONObject line = lines.optJSONObject(i);
            if (line == null) continue;
            if (UiLabels.routeState(line, "vowifi", false, bridge.isOnline()) == R.string.route_ready
                    || UiLabels.routeState(line, "cellular", false, bridge.isOnline()) == R.string.route_ready) {
                callReady++;
            }
            if (UiLabels.routeState(line, "vowifi", true, bridge.isOnline()) == R.string.route_ready
                    || UiLabels.routeState(line, "cellular", true, bridge.isOnline()) == R.string.route_ready) {
                smsReady++;
            }
        }
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (lvState != null && lvState.imsRegistered) {
            if (lvState.voiceAvailable) callReady++;
            if (lvState.messagingAvailable) smsReady++;
        }

        homeLines.setText(getString(R.string.home_ready_lines, callReady, smsReady,
            lines.length() + (lvState != null && lvState.imsRegistered ? 1 : 0)));
        homeLines.setTextColor((!bridge.isOnline() && (lvState == null || !lvState.imsRegistered)) || (callReady + smsReady == 0)
            ? ThemeTokens.warning(c) : ThemeTokens.ok(c));

        String dirNote = "";
        if (loggedIn) {
            if (!bridge.isOnline()) {
                dirNote = getString(svc.connectionResource() == R.string.link_upgrade
                    ? R.string.core_mobile_endpoint_required : R.string.directory_offline);
            } else if (lines.length() == 0) {
                dirNote = getString(R.string.directory_empty);
            }
            if (bridge.snapshotJson().optBoolean("incomplete")) {
                dirNote += (dirNote.isEmpty() ? "" : "\n") + getString(R.string.status_partial);
            }
        }
        homeDirectoryNotice.setText(dirNote);
        homeDirectoryNotice.setTextColor(ThemeTokens.warning(c));
        homeDirectoryNotice.setVisibility(dirNote.isEmpty() ? View.GONE : View.VISIBLE);

        renderQuickSims(c, lines, lvState);

        JSONObject priv = svc.publicConfig();
        JSONArray ops = priv.optJSONArray("message_operations");
        int unresolved = ops == null ? 0 : 0;
        if (ops != null) {
            for (int i = 0; i < ops.length(); i++) {
                JSONObject row = ops.optJSONObject(i);
                if (row != null && !"confirmed".equals(row.optString("submission_state"))
                        && !"not_dispatched".equals(row.optString("submission_state"))
                        && !"submitted".equals(row.optString("state"))
                        && !"not_dispatched".equals(row.optString("state"))) {
                    unresolved++;
                }
            }
        }
        String callDesc = bridge.hasActiveRemoteCall()
            ? bridge.activeRemoteCallSummary()
            : (lvState != null && lvState.activeCall != null
                ? lvState.activeCall.peer + " (" + lvState.activeCall.phase + ")"
                : getString(R.string.call_recovery_none));
        homeActivity.setText(getString(R.string.home_recovery_status, unresolved, callDesc));
        homeActivity.setTextColor(unresolved > 0 ? ThemeTokens.warning(c)
            : (bridge.hasActiveRemoteCall() || (lvState != null && lvState.activeCall != null))
                ? ThemeTokens.ok(c) : ThemeTokens.neutral(c));

        updateEvents(c);
    }

    private void renderUsbOwnerRows(Context c, List<UsbReaderArbiter.ReaderSnapshot> snaps) {
        if (usbOwnerRows == null) return;
        StringBuilder sig = new StringBuilder();
        for (UsbReaderArbiter.ReaderSnapshot snap : snaps) {
            if (!snap.attached) continue;
            sig.append(snap.readerKey).append(':')
                .append(snap.hasPermission).append(':')
                .append(snap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED ? "L"
                    : snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED ? "R" : "O")
                .append(';');
        }
        String nextSig = sig.toString();
        boolean zh = CardLifecycleGuideView.isZh(c);
        if (nextSig.equals(usbOwnerStructureSig)) {
            for (UsbReaderArbiter.ReaderSnapshot snap : snaps) {
                if (!snap.attached) continue;
                UsbOwnerRowHolder holder = usbOwnerHolders.get(snap.readerKey);
                if (holder == null) continue;
                bindOwnerBadge(holder.ownerBadge, snap);
                CardLifecycleGuide.Input in = CardLifecycleGuideView.buildInput(
                    bridge, snap.readerKey, snap.label, snap, snap.hasPermission);
                holder.compactGuide.bind(CardLifecycleGuide.deriveForReader(in, zh), null);
            }
            return;
        }

        usbOwnerStructureSig = nextSig;
        usbOwnerHolders.clear();
        usbOwnerRows.removeAllViews();
        for (UsbReaderArbiter.ReaderSnapshot snap : snaps) {
            if (!snap.attached) continue;
            LinearLayout row = ThemeTokens.card(c, ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), 12, 10, 6);
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
            rlp.topMargin = ThemeTokens.dp(c, 6);
            rlp.bottomMargin = ThemeTokens.dp(c, 2);
            row.setLayoutParams(rlp);

            TextView title = ThemeTokens.text(c, snap.label.isEmpty() ? snap.readerKey : snap.label, 13.5f);
            title.setTypeface(null, Typeface.BOLD);
            title.setSingleLine(true);
            title.setEllipsize(android.text.TextUtils.TruncateAt.END);
            row.addView(title);

            TextView sub = ThemeTokens.text(c, snap.readerKey, 11.5f);
            sub.setTypeface(Typeface.MONOSPACE);
            sub.setTextColor(ThemeTokens.textSecondary(c));
            sub.setSingleLine(true);
            sub.setEllipsize(android.text.TextUtils.TruncateAt.MIDDLE);
            row.addView(sub);

            LinearLayout bottom = ThemeTokens.horizontalRow(c, 8, 0);
            StatusBadgeView ownerBadge = new StatusBadgeView(c);
            bindOwnerBadge(ownerBadge, snap);
            bottom.addView(ownerBadge);

            View spacer = new View(c);
            bottom.addView(spacer, new LinearLayout.LayoutParams(0, 0, 1f));

            boolean needsPerm = !snap.hasPermission;
            boolean isLocal = !needsPerm && snap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED;
            boolean isRemote = !needsPerm && snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED;
            if (needsPerm) {
                android.hardware.usb.UsbDevice targetDev = null;
                for (android.hardware.usb.UsbDevice d : bridge.attachedCcidDevices()) {
                    if (snap.readerKey.equals(bridge.usbReaderKey(d))) {
                        targetDev = d;
                        break;
                    }
                }
                if (targetDev != null) {
                    final String attachKey = bridge.usbLegacyAttachmentKey(targetDev);
                    MaterialButton grantBtn = ThemeTokens.chip(c, 0,
                        getString(R.string.usb_grant_permission),
                        ThemeTokens.tonalTealText(c), ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c), () ->
                            bridge.requestReaderAccess(attachKey));
                    grantBtn.setEnabled(bridge.readerAccessCanRequest(attachKey));
                    LinearLayout.LayoutParams glp = new LinearLayout.LayoutParams(-2, -2);
                    glp.setMarginStart(ThemeTokens.dp(c, 8));
                    bottom.addView(grantBtn, glp);
                }
            } else if (isLocal || isRemote) {
                UsbReaderArbiter.OwnerMode target = isLocal
                    ? UsbReaderArbiter.OwnerMode.REMOTE_SHARED : UsbReaderArbiter.OwnerMode.LOCAL_OWNED;
                MaterialButton toggle = ThemeTokens.chip(c, 0,
                    getString(isLocal ? R.string.usb_switch_to_remote : R.string.usb_switch_to_local),
                    ThemeTokens.tonalTealText(c), ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c), () ->
                        ReaderModeSwitcher.switchWithConfirm(this, bridge.service(), bridge, snap.readerKey, target,
                            this::refreshState, null));
                LinearLayout.LayoutParams tlp = new LinearLayout.LayoutParams(-2, -2);
                tlp.setMarginStart(ThemeTokens.dp(c, 8));
                bottom.addView(toggle, tlp);
            }
            row.addView(bottom);

            CardLifecycleGuideView compactGuide = new CardLifecycleGuideView(c, true);
            CardLifecycleGuide.Input in = CardLifecycleGuideView.buildInput(
                bridge, snap.readerKey, snap.label, snap, snap.hasPermission);
            compactGuide.bind(CardLifecycleGuide.deriveForReader(in, zh), null);
            compactGuide.setClickable(true);
            compactGuide.setFocusable(true);
            compactGuide.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_READERS));
            LinearLayout.LayoutParams glp = new LinearLayout.LayoutParams(-1, -2);
            glp.topMargin = ThemeTokens.dp(c, 6);
            row.addView(compactGuide, glp);

            usbOwnerHolders.put(snap.readerKey, new UsbOwnerRowHolder(ownerBadge, compactGuide));
            usbOwnerRows.addView(row);
        }
    }

    private void bindOwnerBadge(StatusBadgeView ownerBadge, UsbReaderArbiter.ReaderSnapshot snap) {
        boolean needsPerm = !snap.hasPermission;
        boolean isLocal = !needsPerm && snap.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED;
        boolean isRemote = !needsPerm && snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED;
        ownerBadge.setBadge(
            getString(needsPerm ? R.string.usb_grant_permission
                : isLocal ? R.string.usb_owner_local
                : isRemote ? R.string.usb_owner_remote
                : snap.state == UsbReaderArbiter.ReaderState.SWITCHING ? R.string.usb_owner_switching
                : snap.state == UsbReaderArbiter.ReaderState.ERROR_RECOVERY ? R.string.usb_owner_error
                : R.string.usb_owner_acquiring),
            isLocal ? StatusBadgeView.Tone.INFO : isRemote ? StatusBadgeView.Tone.OK : StatusBadgeView.Tone.WARNING
        );
    }

    private void renderQuickSims(Context c, JSONArray lines, LocalVowifiController.State lvState) {
        if (quickSimRows == null) return;
        quickSimRows.removeAllViews();
        if (lvState != null && (!lvState.readerKey.isEmpty() || lvState.imsRegistered)) {
            SimChipView localChip = new SimChipView(c);
            String msisdn = lvState.simIdentity.msisdn.isEmpty() ? getString(R.string.number_unavailable) : lvState.simIdentity.msisdn;
            String iccid = lvState.simIdentity.iccid.isEmpty() ? lvState.readerKey : UiLabels.middleIccid(lvState.simIdentity.iccid);
            localChip.bind(
                getString(R.string.local_vowifi_label),
                msisdn + " · " + iccid,
                getString(lvState.imsRegistered ? R.string.route_ready : R.string.route_offline),
                lvState.imsRegistered ? StatusBadgeView.Tone.OK : StatusBadgeView.Tone.NEUTRAL
            );
            localChip.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_CALLS));
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-1, -2);
            clp.bottomMargin = ThemeTokens.dp(c, 6);
            quickSimRows.addView(localChip, clp);
        }
        int shown = Math.min(3, lines.length());
        for (int i = 0; i < shown; i++) {
            JSONObject line = lines.optJSONObject(i);
            if (line == null) continue;
            SimChipView chip = new SimChipView(c);
            String name = line.optString("name", line.optString("id"));
            String num = line.optString("number").trim();
            String card = line.optString("card_id").trim();
            boolean wifiReady = UiLabels.routeState(line, "vowifi", false, bridge.isOnline()) == R.string.route_ready;
            boolean cellReady = UiLabels.routeState(line, "cellular", false, bridge.isOnline()) == R.string.route_ready;
            String badge = wifiReady && cellReady ? getString(R.string.line_both_available)
                : wifiReady ? "VoWiFi" : cellReady ? getString(R.string.cellular) : getString(R.string.route_unavailable);
            chip.bind(
                name,
                (num.isEmpty() ? getString(R.string.number_unavailable) : num)
                    + (card.isEmpty() ? "" : " · " + UiLabels.middleIccid(card)),
                badge,
                (wifiReady || cellReady) ? StatusBadgeView.Tone.OK : StatusBadgeView.Tone.WARNING
            );
            chip.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_CALLS));
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-1, -2);
            clp.bottomMargin = ThemeTokens.dp(c, 6);
            quickSimRows.addView(chip, clp);
        }
    }

    private void updateEvents(Context c) {
        if (homeEvents == null) return;
        long revision = bridge.activityLogRevision();
        if (revision == homeEventsRevision) return;
        homeEventsRevision = revision;
        homeEvents.removeAllViews();
        List<String[]> events = bridge.recentActivityEntries(c);
        if (events.isEmpty()) {
            TextView empty = ThemeTokens.text(c, getString(R.string.home_recent_events_empty), 12.5f);
            empty.setTextColor(ThemeTokens.textSecondary(c));
            homeEvents.addView(empty);
            return;
        }
        for (String[] item : events) {
            LinearLayout row = new LinearLayout(c);
            row.setGravity(Gravity.TOP);
            row.setPadding(0, ThemeTokens.dp(c, 3), 0, ThemeTokens.dp(c, 3));
            TextView at = ThemeTokens.text(c, item[0], 12f);
            at.setTextColor(ThemeTokens.textSecondary(c));
            row.addView(at, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 68), -2));
            TextView detail = ThemeTokens.text(c, item[1], 12.5f);
            detail.setTextColor(ThemeTokens.textPrimary(c));
            row.addView(detail, new LinearLayout.LayoutParams(0, -2, 1));
            homeEvents.addView(row);
        }
    }

    private static int countAttached(List<UsbReaderArbiter.ReaderSnapshot> snaps) {
        int n = 0;
        for (UsbReaderArbiter.ReaderSnapshot s : snaps) {
            if (s.attached) n++;
        }
        return n;
    }
}
