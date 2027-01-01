package com.lovitus.mddagent;

import android.app.Activity;
import android.app.AlertDialog;
import android.app.Dialog;
import android.content.Intent;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.view.WindowManager;
import android.widget.BaseAdapter;
import android.widget.Button;
import android.widget.EditText;
import android.widget.ImageButton;
import android.widget.LinearLayout;
import android.widget.ListView;
import android.widget.ScrollView;
import android.widget.TextView;

import com.google.android.material.bottomsheet.BottomSheetBehavior;
import com.google.android.material.bottomsheet.BottomSheetDialog;
import com.google.android.material.button.MaterialButton;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.lovitus.mddagent.ui.common.DtmfKeypadDialog;
import com.lovitus.mddagent.ui.common.ReplyLineRowView;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.function.Consumer;

/**
 * Owns imperative AlertDialog and BottomSheetDialog builders extracted from MainActivity.
 */
final class GatewayDialogs {
    interface Host {
        AgentService service();
        boolean isLoggedIn();
        boolean isOnline();
        boolean isAvailable();
        default boolean isMemberRole() { return false; }
        default String currentUsername() { return ""; }
        default void openMyUsageDialog() {}
        JSONObject savedConfig();
        JSONArray linesArray();
        void populateLoginSection(LinearLayout container);
        void onGatewayHubLoginDestroyed(boolean persistDraft);
        long loginFormRevision();
        void startAvailability();
        void pauseAvailability();
        void refreshGatewayStatus();
        void openGatewayBrowser();
        default void openConfirmedRemovedCardsDialog() {}
        void signInAgain();
        void logoutAccount();
        void onGatewayHubDismissedByUser();
        void showError(String message);
        void showConfirm(String message, Runnable onConfirm);
        void startRemoteCall(JSONObject line, String mode, String number, JSONObject incoming);
        void rejectRemoteIncoming(JSONObject line, String mode, JSONObject incoming);
        void onPinnedLineSelected(JSONObject chosen);
        void onLinePickedInSheet();
        void onReplyPrepared(JSONObject freshLine, String id, String card, String mode, String target);
        void captureCurrentFragmentDraft();
        String currentDraftMessage();
    }

    private final Activity activity;
    private final Host host;

    private AlertDialog activeHistoryDialog;
    private DtmfKeypadDialog.Handle toneHandle;
    private RemoteCall toneOwner;
    private long historyEpoch;
    private long historyAccountEpoch;
    private BottomSheetDialog activeLineSheet;

    private BottomSheetDialog activeGatewayHubSheet;
    private LinearLayout gatewayHubBody;
    private boolean gatewayHubBuiltLoggedIn;
    private long gatewayHubLoginRev = -1L;
    private StatusBadgeView hubModeBadge;
    private TextView hubConnectionView;
    private TextView hubServerView;
    private TextView hubLinesSummaryView;
    private MaterialSwitch hubAvailabilitySwitch;
    private TextView hubAvailabilityStateView;
    private boolean hubUpdatingAvailability;

    GatewayDialogs(Activity activity, Host host) {
        this.activity = activity;
        this.host = host;
    }

    void closeAll() {
        closeHistory();
        dismissLineSheet();
        dismissToneDialog();
        dismissGatewayHub(false);
    }

    Dialog gatewayHubDialog() {
        return activeGatewayHubSheet;
    }

    boolean isGatewayHubShowing() {
        return activeGatewayHubSheet != null && activeGatewayHubSheet.isShowing();
    }

    void dismissGatewayHub(boolean userDismiss) {
        BottomSheetDialog sheet = activeGatewayHubSheet;
        if (sheet == null) return;
        // Clean up synchronously before sheet.dismiss() because Android posts OnDismissListener
        // asynchronously; clearing activeGatewayHubSheet makes the delayed callback a safe no-op.
        cleanupGatewayHubState(sheet, !userDismiss);
        if (sheet.isShowing()) {
            sheet.dismiss();
        }
    }

    void openGatewayHubSheet() {
        if (activeGatewayHubSheet != null && activeGatewayHubSheet.isShowing()) {
            updateGatewayHubSheet();
            return;
        }
        dismissGatewayHub(false);

        BottomSheetDialog sheet = new BottomSheetDialog(activity);
        activeGatewayHubSheet = sheet;
        if (sheet.getWindow() != null) {
            sheet.getWindow().setSoftInputMode(WindowManager.LayoutParams.SOFT_INPUT_ADJUST_RESIZE);
        }
        int fullHeight = activity.getResources().getDisplayMetrics().heightPixels;
        sheet.getBehavior().setPeekHeight(fullHeight);
        sheet.getBehavior().setSkipCollapsed(true);
        sheet.getBehavior().setState(BottomSheetBehavior.STATE_EXPANDED);
        sheet.setOnShowListener(d -> {
            sheet.getBehavior().setPeekHeight(fullHeight);
            sheet.getBehavior().setSkipCollapsed(true);
            sheet.getBehavior().setState(BottomSheetBehavior.STATE_EXPANDED);
        });
        sheet.setOnDismissListener(d -> cleanupGatewayHubState(sheet, false));

        LinearLayout root = new LinearLayout(activity);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackground(ThemeTokens.rounded(activity, ThemeTokens.bgCard(activity), 0, 20, 0));
        root.setPadding(ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8),
            ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 14));

        View handle = new View(activity);
        handle.setBackground(ThemeTokens.rounded(activity, ThemeTokens.divider(activity), 0, 999, 0));
        LinearLayout.LayoutParams handleLp = new LinearLayout.LayoutParams(
            ThemeTokens.dp(activity, 36), ThemeTokens.dp(activity, 4));
        handleLp.gravity = Gravity.CENTER_HORIZONTAL;
        handleLp.bottomMargin = ThemeTokens.dp(activity, 6);
        root.addView(handle, handleLp);

        LinearLayout header = ThemeTokens.horizontalRow(activity, 0, 6);
        TextView title = ThemeTokens.text(activity, activity.getString(R.string.gateway_hub_title), 17.5f);
        title.setTypeface(null, Typeface.BOLD);
        header.addView(title, new LinearLayout.LayoutParams(-2, -2));

        hubModeBadge = new StatusBadgeView(activity);
        LinearLayout.LayoutParams badgeLp = new LinearLayout.LayoutParams(-2, -2);
        badgeLp.setMarginStart(ThemeTokens.dp(activity, 8));
        header.addView(hubModeBadge, badgeLp);

        header.addView(new View(activity), new LinearLayout.LayoutParams(0, 1, 1f));

        ImageButton closeBtn = new ImageButton(activity);
        closeBtn.setImageResource(android.R.drawable.ic_menu_close_clear_cancel);
        closeBtn.setImageTintList(ColorStateList.valueOf(ThemeTokens.textSecondary(activity)));
        closeBtn.setContentDescription(activity.getString(R.string.close));
        closeBtn.setPadding(ThemeTokens.dp(activity, 8), ThemeTokens.dp(activity, 8),
            ThemeTokens.dp(activity, 8), ThemeTokens.dp(activity, 8));
        android.util.TypedValue ripple = new android.util.TypedValue();
        activity.getTheme().resolveAttribute(android.R.attr.selectableItemBackgroundBorderless, ripple, true);
        closeBtn.setBackgroundResource(ripple.resourceId);
        closeBtn.setOnClickListener(v -> dismissGatewayHub(true));
        header.addView(closeBtn, new LinearLayout.LayoutParams(
            ThemeTokens.dp(activity, 40), ThemeTokens.dp(activity, 40)));
        root.addView(header);

        ScrollView scroll = new ScrollView(activity);
        scroll.setFillViewport(true);
        gatewayHubBody = new LinearLayout(activity);
        gatewayHubBody.setOrientation(LinearLayout.VERTICAL);
        scroll.addView(gatewayHubBody, new ViewGroup.LayoutParams(-1, -2));
        root.addView(scroll, new LinearLayout.LayoutParams(-1, -2));

        rebuildGatewayHubBody();
        sheet.setContentView(root);
        sheet.show();
    }

    void updateGatewayHubSheet() {
        if (!isGatewayHubShowing() || gatewayHubBody == null) return;
        boolean loggedIn = host.isLoggedIn();
        if (loggedIn != gatewayHubBuiltLoggedIn) {
            if (!gatewayHubBuiltLoggedIn) {
                host.onGatewayHubLoginDestroyed(false);
            }
            rebuildGatewayHubBody();
            return;
        }
        if (!loggedIn) {
            if (host.loginFormRevision() != gatewayHubLoginRev) {
                rebuildGatewayHubBody();
            }
            return;
        }
        bindLoggedInHubValues();
    }

    private void rebuildGatewayHubBody() {
        if (gatewayHubBody == null) return;
        gatewayHubBody.removeAllViews();
        hubConnectionView = null;
        hubServerView = null;
        hubLinesSummaryView = null;
        hubAvailabilitySwitch = null;
        hubAvailabilityStateView = null;

        boolean loggedIn = host.isLoggedIn();
        gatewayHubBuiltLoggedIn = loggedIn;
        gatewayHubLoginRev = host.loginFormRevision();

        if (hubModeBadge != null) {
            hubModeBadge.setBadge(
                activity.getString(!loggedIn ? R.string.mode_offline_local
                    : host.isMemberRole() ? R.string.role_member_badge : R.string.mode_online_unified),
                !loggedIn ? StatusBadgeView.Tone.INFO
                    : host.isMemberRole() ? StatusBadgeView.Tone.WARNING : StatusBadgeView.Tone.OK
            );
        }

        if (!loggedIn) {
            TextView note = ThemeTokens.text(activity, activity.getString(R.string.gateway_hub_offline_note), 12f);
            note.setTextColor(ThemeTokens.textSecondary(activity));
            LinearLayout.LayoutParams nlp = new LinearLayout.LayoutParams(-1, -2);
            nlp.bottomMargin = ThemeTokens.dp(activity, 6);
            gatewayHubBody.addView(note, nlp);

            LinearLayout loginBox = new LinearLayout(activity);
            loginBox.setOrientation(LinearLayout.VERTICAL);
            host.populateLoginSection(loginBox);
            gatewayHubBody.addView(loginBox, new LinearLayout.LayoutParams(-1, -2));
            return;
        }

        LinearLayout statusCard = ThemeTokens.card(activity,
            ThemeTokens.bgElevated(activity), ThemeTokens.tonalTealStroke(activity), 14, 12, 12);

        hubConnectionView = ThemeTokens.text(activity, "", 17f);
        hubConnectionView.setId(R.id.home_connection_state);
        hubConnectionView.setTypeface(null, Typeface.BOLD);
        statusCard.addView(hubConnectionView);

        hubServerView = ThemeTokens.text(activity, "", 12.5f);
        hubServerView.setTextColor(ThemeTokens.textSecondary(activity));
        statusCard.addView(hubServerView);

        hubLinesSummaryView = ThemeTokens.text(activity, "", 13f);
        hubLinesSummaryView.setId(R.id.gateway_hub_lines_summary);
        hubLinesSummaryView.setTypeface(null, Typeface.BOLD);
        LinearLayout.LayoutParams llp = new LinearLayout.LayoutParams(-1, -2);
        llp.topMargin = ThemeTokens.dp(activity, 4);
        statusCard.addView(hubLinesSummaryView, llp);

        View div = new View(activity);
        div.setBackgroundColor(ThemeTokens.divider(activity));
        LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(-1, Math.max(1, ThemeTokens.dp(activity, 1)));
        dlp.setMargins(0, ThemeTokens.dp(activity, 8), 0, ThemeTokens.dp(activity, 6));
        statusCard.addView(div, dlp);

        hubAvailabilitySwitch = new MaterialSwitch(activity);
        hubAvailabilitySwitch.setId(R.id.home_availability_toggle);
        hubAvailabilitySwitch.setText(R.string.stay_connected);
        hubAvailabilitySwitch.setTextSize(14f);
        hubAvailabilitySwitch.setMinHeight(ThemeTokens.dp(activity, 48));
        hubAvailabilitySwitch.setOnCheckedChangeListener((v, checked) -> {
            if (hubUpdatingAvailability || host.service() == null) return;
            if (checked) host.startAvailability();
            else host.pauseAvailability();
            bindLoggedInHubValues();
        });
        statusCard.addView(hubAvailabilitySwitch, new LinearLayout.LayoutParams(-1, -2));

        hubAvailabilityStateView = ThemeTokens.text(activity, "", 12.5f);
        hubAvailabilityStateView.setId(R.id.home_availability_state);
        statusCard.addView(hubAvailabilityStateView);
        gatewayHubBody.addView(statusCard);

        LinearLayout row1 = ThemeTokens.horizontalRow(activity, 0, 8);
        MaterialButton refreshBtn = ThemeTokens.tonalButton(activity,
            activity.getString(R.string.gateway_hub_reconnect_refresh), R.drawable.ic_mdd_refresh);
        refreshBtn.setId(R.id.gateway_hub_refresh);
        refreshBtn.setOnClickListener(v -> host.refreshGatewayStatus());
        ThemeTokens.addWeighted(row1, refreshBtn, 0);

        MaterialButton webUiBtn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.gateway));
        webUiBtn.setOnClickListener(v -> host.openGatewayBrowser());
        ThemeTokens.addWeighted(row1, webUiBtn, 8);
        gatewayHubBody.addView(row1);

        MaterialButton myUsageBtn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.my_usage_btn));
        myUsageBtn.setId(R.id.my_usage_btn);
        myUsageBtn.setOnClickListener(v -> host.openMyUsageDialog());
        LinearLayout.LayoutParams uLp = new LinearLayout.LayoutParams(-1, -2);
        uLp.bottomMargin = ThemeTokens.dp(activity, 8);
        gatewayHubBody.addView(myUsageBtn, uLp);

        if (!host.isMemberRole()) {
            MaterialButton removedBtn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.confirmed_removed_cards_btn));
            removedBtn.setOnClickListener(v -> host.openConfirmedRemovedCardsDialog());
            LinearLayout.LayoutParams rml = new LinearLayout.LayoutParams(-1, -2);
            rml.bottomMargin = ThemeTokens.dp(activity, 8);
            gatewayHubBody.addView(removedBtn, rml);
        }

        LinearLayout row2 = ThemeTokens.horizontalRow(activity, 0, 0);
        MaterialButton signInBtn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.sign_in_again));
        signInBtn.setOnClickListener(v -> host.signInAgain());
        ThemeTokens.addWeighted(row2, signInBtn, 0);

        MaterialButton logoutBtn = ThemeTokens.dangerButton(activity, activity.getString(R.string.logout), 0);
        logoutBtn.setOnClickListener(v -> host.logoutAccount());
        ThemeTokens.addWeighted(row2, logoutBtn, 8);
        gatewayHubBody.addView(row2);

        bindLoggedInHubValues();
    }

    private void bindLoggedInHubValues() {
        if (hubConnectionView == null) return;
        AgentService svc = host.service();
        JSONObject cfg = host.savedConfig();
        if (hubServerView != null) {
            String srv = cfg == null ? "" : cfg.optString("server");
            String tls = activity.getString(cfg == null || cfg.optString("pin").isEmpty()
                ? R.string.tls_system : R.string.tls_pinned);
            String user = host.currentUsername();
            String roleStr = activity.getString(host.isMemberRole() ? R.string.role_member_badge : R.string.role_owner_badge);
            String prefix = user.isEmpty() ? roleStr : (user + " (" + roleStr + ")");
            hubServerView.setText(srv.isEmpty() ? (prefix + " · " + tls) : (prefix + " · " + srv + " · " + tls));
        }
        if (hubAvailabilitySwitch != null) {
            hubUpdatingAvailability = true;
            hubAvailabilitySwitch.setChecked(host.isAvailable());
            hubAvailabilitySwitch.setEnabled(svc != null && !svc.isIntentSaving() && cfg != null && !cfg.isNull("token"));
            hubUpdatingAvailability = false;
        }
        if (svc == null) {
            hubConnectionView.setText(R.string.local_service_connecting);
            hubConnectionView.setTextColor(ThemeTokens.neutral(activity));
            if (hubAvailabilityStateView != null) {
                hubAvailabilityStateView.setText(R.string.not_available);
                hubAvailabilityStateView.setTextColor(ThemeTokens.neutral(activity));
            }
            if (hubLinesSummaryView != null) {
                hubLinesSummaryView.setText(R.string.not_available);
                hubLinesSummaryView.setTextColor(ThemeTokens.neutral(activity));
            }
            return;
        }
        hubConnectionView.setText(svc.connectionText(activity));
        hubConnectionView.setTextColor(host.isOnline() ? ThemeTokens.ok(activity)
            : host.isAvailable() ? ThemeTokens.warning(activity) : ThemeTokens.neutral(activity));
        if (hubAvailabilityStateView != null) {
            hubAvailabilityStateView.setText(activity.getString(R.string.home_availability_status,
                activity.getString(host.isAvailable() ? R.string.availability_on : R.string.paused)));
            hubAvailabilityStateView.setTextColor(host.isAvailable() ? ThemeTokens.ok(activity) : ThemeTokens.neutral(activity));
        }
        if (hubLinesSummaryView != null) {
            int[] counts = UiLabels.countRemoteLineReadiness(host.linesArray(), host.isOnline());
            int ready = counts != null && counts.length > 0 ? counts[0] : 0;
            int attached = counts != null && counts.length > 1 ? counts[1] : 0;
            int total = counts != null && counts.length > 2 ? counts[2] : 0;
            int offline = Math.max(0, total - attached);
            if (offline > 0) {
                hubLinesSummaryView.setText(activity.getString(
                    R.string.gateway_hub_lines_summary_offline, ready, attached, offline));
            } else {
                hubLinesSummaryView.setText(activity.getString(
                    R.string.gateway_hub_lines_summary, ready, attached));
            }
            hubLinesSummaryView.setTextColor(host.isOnline() && ready > 0
                ? ThemeTokens.ok(activity) : ThemeTokens.textSecondary(activity));
        }
    }

    private void cleanupGatewayHubState(BottomSheetDialog sheet, boolean suppressed) {
        if (activeGatewayHubSheet != sheet) return;
        boolean wasLoggedOut = !gatewayHubBuiltLoggedIn;
        activeGatewayHubSheet = null;
        gatewayHubBody = null;
        hubModeBadge = null;
        hubConnectionView = null;
        hubServerView = null;
        hubLinesSummaryView = null;
        hubAvailabilitySwitch = null;
        hubAvailabilityStateView = null;
        if (wasLoggedOut) {
            host.onGatewayHubLoginDestroyed(!suppressed);
        }
        if (!suppressed) {
            host.onGatewayHubDismissedByUser();
        }
    }

    void checkAccountEpoch(AgentService service) {
        if (activeHistoryDialog != null && (service == null || service.accountEpoch() != historyAccountEpoch)) {
            closeHistory();
        }
    }

    void closeHistory() {
        historyEpoch++;
        if (activeHistoryDialog != null) {
            activeHistoryDialog.dismiss();
            activeHistoryDialog = null;
        }
    }

    void dismissLineSheet() {
        if (activeLineSheet != null) {
            activeLineSheet.dismiss();
            activeLineSheet = null;
        }
    }

    void dismissToneDialog() {
        if (toneHandle != null) {
            toneHandle.dismiss();
            toneHandle = null;
            toneOwner = null;
        }
    }

    void openRemoteDtmfDialog(AgentService service) {
        if (service == null || service.call == null) return;
        RemoteCall owner = service.call;
        dismissToneDialog();
        toneOwner = owner;
        DtmfKeypadDialog.Handle[] holder = new DtmfKeypadDialog.Handle[1];
        holder[0] = DtmfKeypadDialog.show(activity, digit -> {
            owner.dtmf(digit);
            updateToneDialog(host.service());
        }, () -> {
            if (toneHandle == holder[0]) {
                toneHandle = null;
                toneOwner = null;
            }
        });
        toneHandle = holder[0];
        updateToneDialog(service);
    }

    void updateToneDialog(AgentService service) {
        if (toneHandle == null || toneOwner == null) return;
        boolean avail = service != null && service.call == toneOwner && toneOwner.canSendTone();
        UiText state = toneOwner.toneState;
        if (!avail && state.empty()) state = UiText.of(R.string.dtmf_unavailable);
        toneHandle.setStatus(state.render(activity), UiLabels.statusColor(state), !state.empty());
        toneHandle.setKeysEnabled(avail && !toneOwner.toneBusy());
    }

    void openDiagnostics(AgentService service) {
        AgentDiagnostics snapshot = AgentDiagnostics.capture(activity, service);
        TextView body = ThemeTokens.text(activity, snapshot.display(activity), 13.5f);
        body.setId(R.id.diagnostics_content);
        body.setTextIsSelectable(true);
        body.setPadding(ThemeTokens.dp(activity, 20), ThemeTokens.dp(activity, 12),
            ThemeTokens.dp(activity, 20), ThemeTokens.dp(activity, 12));
        ScrollView scroll = new ScrollView(activity);
        scroll.addView(body);
        new AlertDialog.Builder(activity)
            .setTitle(R.string.diagnostics_title)
            .setView(scroll)
            .setNegativeButton(R.string.close, null)
            .setNeutralButton(R.string.refresh, (d, w) -> openDiagnostics(host.service()))
            .setPositiveButton(R.string.share_diagnostics, (d, w) -> {
                Intent share = new Intent(Intent.ACTION_SEND).setType("text/plain")
                    .putExtra(Intent.EXTRA_TEXT, snapshot.share());
                activity.startActivity(Intent.createChooser(share, activity.getString(R.string.diagnostics)));
            })
            .show();
    }

    void openMyUsageDialog(AgentService service) {
        if (service == null || !service.online()) {
            host.showError(activity.getString(R.string.connect_first));
            return;
        }
        closeHistory();
        long epoch = service.accountEpoch();
        LinearLayout box = new LinearLayout(activity);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(activity, 16), ThemeTokens.dp(activity, 10),
            ThemeTokens.dp(activity, 16), ThemeTokens.dp(activity, 10));
        TextView status = ThemeTokens.text(activity, activity.getString(R.string.my_usage_loading), 14f);
        box.addView(status);
        ScrollView scroll = new ScrollView(activity);
        scroll.addView(box);
        AlertDialog dialog = new AlertDialog.Builder(activity)
            .setTitle(R.string.my_usage_title)
            .setView(scroll)
            .setNegativeButton(R.string.close, null)
            .create();
        activeHistoryDialog = dialog;
        historyAccountEpoch = epoch;
        dialog.show();

        service.loadMyUsage(epoch, usage -> {
            if (!dialog.isShowing() || host.service() != service || service.accountEpoch() != epoch) return;
            box.removeAllViews();
            JSONObject summary = Json.object(usage, "summary");
            String window = summary.optString("window", "monthly");
            String resetsAt = summary.optString("resets_at", "-");
            TextView hdr = ThemeTokens.text(activity,
                activity.getString(R.string.my_usage_window_header, window, resetsAt.isEmpty() ? "-" : resetsAt), 12.5f);
            hdr.setTextColor(ThemeTokens.textSecondary(activity));
            box.addView(hdr);

            LinearLayout totalCard = ThemeTokens.surfaceCard(activity);
            TextView callsTv = ThemeTokens.text(activity, activity.getString(R.string.my_usage_calls_row,
                summary.optLong("call_minutes_used", 0L), summary.optLong("call_minutes_reserved", 0L)), 14f);
            callsTv.setTypeface(null, Typeface.BOLD);
            totalCard.addView(callsTv);
            TextView smsTv = ThemeTokens.text(activity, activity.getString(R.string.my_usage_sms_row,
                summary.optLong("sms_parts_used", 0L), summary.optLong("sms_parts_reserved", 0L)), 14f);
            smsTv.setTypeface(null, Typeface.BOLD);
            totalCard.addView(smsTv);
            long uncertain = summary.optLong("uncertain_operations", 0L);
            if (uncertain > 0L) {
                TextView uncTv = ThemeTokens.text(activity, activity.getString(R.string.my_usage_uncertain_row, uncertain), 12.5f);
                uncTv.setTextColor(ThemeTokens.warning(activity));
                totalCard.addView(uncTv);
            }
            LinearLayout.LayoutParams tlp = new LinearLayout.LayoutParams(-1, -2);
            tlp.topMargin = ThemeTokens.dp(activity, 8);
            box.addView(totalCard, tlp);

            JSONArray lineRows = Json.array(usage, "lines");
            if (lineRows.length() > 0) {
                TextView lHdr = ThemeTokens.sectionTitle(activity, R.string.my_usage_lines_section);
                LinearLayout.LayoutParams lhlp = new LinearLayout.LayoutParams(-1, -2);
                lhlp.topMargin = ThemeTokens.dp(activity, 10);
                box.addView(lHdr, lhlp);
                String unlim = activity.getString(R.string.my_usage_unlimited);
                for (int i = 0; i < lineRows.length(); i++) {
                    JSONObject row = lineRows.optJSONObject(i);
                    if (row == null) continue;
                    String lid = row.optString("line_id");
                    JSONObject meta = service.messageLine(lid);
                    String title = meta == null || meta.optString("name").isEmpty() ? lid : meta.optString("name");
                    JSONObject quota = Json.object(row, "quota");
                    JSONObject ls = Json.object(row, "summary");
                    long maxCalls = quota.optLong("max_call_minutes", 0L);
                    long maxSms = quota.optLong("max_sms_parts", 0L);
                    LinearLayout rowCard = ThemeTokens.card(activity, ThemeTokens.bgElevated(activity),
                        ThemeTokens.strokeCard(activity), 12, 10, 6);
                    TextView nameTv = ThemeTokens.text(activity, title, 13.5f);
                    nameTv.setTypeface(null, Typeface.BOLD);
                    rowCard.addView(nameTv);
                    TextView qTv = ThemeTokens.text(activity, activity.getString(R.string.my_usage_line_summary,
                        ls.optLong("call_minutes_used", 0L), maxCalls > 0L ? String.valueOf(maxCalls) : unlim,
                        ls.optLong("sms_parts_used", 0L), maxSms > 0L ? String.valueOf(maxSms) : unlim), 12.5f);
                    qTv.setTextColor(ThemeTokens.textSecondary(activity));
                    rowCard.addView(qTv);
                    box.addView(rowCard);
                }
            } else if (summary.optLong("call_minutes_used", 0L) == 0L && summary.optLong("sms_parts_used", 0L) == 0L) {
                TextView emptyTv = ThemeTokens.text(activity, activity.getString(R.string.my_usage_empty), 13f);
                emptyTv.setTextColor(ThemeTokens.textSecondary(activity));
                LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
                elp.topMargin = ThemeTokens.dp(activity, 8);
                box.addView(emptyTv, elp);
            }
        }, err -> {
            if (dialog.isShowing()) {
                status.setText(activity.getString(R.string.my_usage_failed, err == null ? "" : err));
                status.setTextColor(ThemeTokens.error(activity));
            }
        });
    }

    void openIncomingCallsDialog(AgentService service) {
        if (service == null) return;
        LinearLayout box = new LinearLayout(activity);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8),
            ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8));
        TextView st = ThemeTokens.text(activity, "", 13.5f);
        box.addView(st);
        ListView list = new ListView(activity);
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(activity, 280)));
        Button more = ThemeTokens.outlinedButton(activity, activity.getString(R.string.more_incoming));
        box.addView(more);
        AlertDialog dialog = new AlertDialog.Builder(activity)
            .setTitle(activity.getString(R.string.all_incoming))
            .setView(box)
            .setNegativeButton(R.string.close, null)
            .create();
        ArrayList<JSONObject> rows = new ArrayList<>();
        ArrayList<String> labels = new ArrayList<>();
        String[] after = {""};
        Runnable load = () -> {
            more.setEnabled(false);
            service.incomingPage(after[0], page -> {
                if (!dialog.isShowing()) return;
                JSONArray items = Json.array(page, "lines");
                for (int i = 0; i < items.length(); i++) {
                    JSONObject line = items.optJSONObject(i);
                    if (line == null || !UiLabels.canReceiveIncomingRing(line)) continue;
                    for (String field : new String[]{"incoming", "cellular_incoming", "hosted_incoming"}) {
                        JSONObject event = line.optJSONObject(field);
                        if (event != null) {
                            if ("hosted_incoming".equals(field)
                                    && (!event.optBoolean("actionable") || event.optBoolean("answered_elsewhere", false))) {
                                continue;
                            }
                            String mode = "cellular_incoming".equals(field) ? "cellular" : "vowifi";
                            rows.add(Json.obj("line", line, "mode", mode, "event", event));
                            labels.add(UiLabels.line(activity, line) + " · " + event.optString("caller", event.optString("number")));
                        }
                    }
                }
                after[0] = page.optString("next_after");
                list.setAdapter(new android.widget.ArrayAdapter<>(activity, android.R.layout.simple_list_item_1, labels));
                st.setText(activity.getString(R.string.incoming_count, rows.size()));
                more.setEnabled(!after[0].isEmpty());
            }, failure -> {
                if (dialog.isShowing()) {
                    st.setText(failure);
                    more.setEnabled(true);
                }
            });
        };
        list.setOnItemClickListener((p, v, index, id) -> {
            JSONObject row = rows.get(index), line = Json.object(row, "line"), event = Json.object(row, "event");
            String mode = row.optString("mode");
            boolean canAnswer = UiLabels.canAnswerIncoming(line);
            String msg = event.optString("caller", event.optString("number"));
            if (!canAnswer) msg = msg + "\n\n" + activity.getString(R.string.ring_only_incoming_notice);
            AlertDialog.Builder b = new AlertDialog.Builder(activity)
                .setTitle(UiLabels.line(activity, line))
                .setMessage(msg)
                .setNeutralButton(R.string.reject, (d, w) -> host.rejectRemoteIncoming(line, mode, event))
                .setNegativeButton(R.string.cancel, null);
            if (canAnswer) {
                b.setPositiveButton(R.string.answer, (d, w) -> host.startRemoteCall(line, mode, "", event));
            }
            b.show();
        });
        more.setOnClickListener(v -> load.run());
        dialog.show();
        load.run();
    }

    void openRemoteCallHistoryDialog(AgentService service) {
        if (service == null || !service.online()) {
            host.showError(activity.getString(R.string.connect_first));
            return;
        }
        closeHistory();
        long epoch = service.accountEpoch();
        LinearLayout rows = new LinearLayout(activity);
        rows.setOrientation(LinearLayout.VERTICAL);
        rows.setPadding(ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8),
            ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8));
        TextView loading = ThemeTokens.text(activity, activity.getString(R.string.reading_history), 14f);
        rows.addView(loading);
        ScrollView scroll = new ScrollView(activity);
        scroll.addView(rows);
        AlertDialog dialog = new AlertDialog.Builder(activity)
            .setTitle(R.string.call_history)
            .setView(scroll)
            .setNegativeButton(R.string.close, null)
            .create();
        activeHistoryDialog = dialog;
        historyAccountEpoch = epoch;
        dialog.show();
        service.callHistory(epoch, page -> {
            if (!dialog.isShowing() || host.service() != service || service.accountEpoch() != epoch) return;
            rows.removeAllViews();
            JSONArray calls = Json.array(page, "calls");
            if (calls.length() == 0) rows.addView(ThemeTokens.text(activity, activity.getString(R.string.no_call_history), 14f));
            for (int i = 0; i < calls.length(); i++) {
                JSONObject c = calls.optJSONObject(i);
                if (c == null) continue;
                TextView row = ThemeTokens.text(activity,
                    c.optString("peer") + " · " + UiLabels.callState(activity, c.optString("status"))
                        + " · " + UiLabels.transport(activity, c.optString("transport")),
                    13.5f);
                row.setPadding(0, ThemeTokens.dp(activity, 6), 0, ThemeTokens.dp(activity, 6));
                rows.addView(row);
            }
        }, failure -> {
            if (dialog.isShowing()) {
                loading.setText(failure);
                loading.setTextColor(UiLabels.ERROR);
            }
        });
    }

    void openAllLinesDirectoryDialog(AgentService service, Consumer<JSONObject> onSelected) {
        if (service == null) {
            host.showError(activity.getString(R.string.connect_first));
            return;
        }
        LinearLayout box = new LinearLayout(activity);
        box.setPadding(ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8),
            ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8));
        box.setOrientation(LinearLayout.VERTICAL);
        EditText query = new EditText(activity);
        query.setHint(activity.getString(R.string.search_line_hint));
        query.setSingleLine(true);
        query.setBackground(ThemeTokens.rounded(activity, ThemeTokens.bgPage(activity), ThemeTokens.strokeCard(activity), 12, 1));
        query.setPadding(ThemeTokens.dp(activity, 12), ThemeTokens.dp(activity, 10),
            ThemeTokens.dp(activity, 12), ThemeTokens.dp(activity, 10));
        box.addView(query);
        TextView result = ThemeTokens.text(activity, "", 12.5f);
        result.setTextColor(ThemeTokens.textSecondary(activity));
        box.addView(result);
        ListView list = new ListView(activity);
        list.setDividerHeight(ThemeTokens.dp(activity, 6));
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(activity, 300)));
        LinearLayout btns = ThemeTokens.horizontalRow(activity, 8, 0);
        MaterialButton search = ThemeTokens.outlinedButton(activity, activity.getString(R.string.search));
        ThemeTokens.addWeighted(btns, search, 0);
        box.addView(btns);

        AlertDialog dialog = new AlertDialog.Builder(activity)
            .setTitle(activity.getString(R.string.all_lines))
            .setView(box)
            .setNegativeButton(R.string.cancel, null)
            .create();
        ArrayList<JSONObject> found = new ArrayList<>();
        ArrayList<String> labels = new ArrayList<>();
        long[] version = {0};
        Runnable load = () -> {
            long epoch = ++version[0];
            found.clear();
            labels.clear();
            search.setEnabled(false);
            AgentService owner = host.service();
            if (owner == null) return;
            owner.directory(query.getText().toString(), "", page -> {
                if (!dialog.isShowing() || version[0] != epoch) return;
                JSONArray rows = Json.array(page, "lines");
                for (int i = 0; i < rows.length(); i++) {
                    JSONObject row = rows.optJSONObject(i);
                    if (row != null) {
                        found.add(row);
                        labels.add(UiLabels.line(activity, row));
                    }
                }
                list.setAdapter(new android.widget.ArrayAdapter<>(activity, android.R.layout.simple_list_item_1, labels));
                search.setEnabled(true);
                result.setText(activity.getString(R.string.line_count, found.size()));
            }, failure -> {
                if (!dialog.isShowing() || version[0] != epoch) return;
                search.setEnabled(true);
                result.setText(failure);
            });
        };
        search.setOnClickListener(v -> load.run());
        list.setOnItemClickListener((p, v, idx, id) -> {
            JSONObject chosen = found.get(idx);
            host.onPinnedLineSelected(chosen);
            dialog.dismiss();
            if (onSelected != null) onSelected.accept(chosen);
        });
        dialog.show();
        load.run();
    }

    void openAllConversationsDialog(AgentService service) {
        if (service == null) {
            host.showError(activity.getString(R.string.connect_first));
            return;
        }
        closeHistory();
        long epoch = service.accountEpoch();
        LinearLayout box = new LinearLayout(activity);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8),
            ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8));
        TextView st = ThemeTokens.text(activity, activity.getString(R.string.reading_conversations), 13.5f);
        box.addView(st);
        ListView list = new ListView(activity);
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(activity, 320)));
        AlertDialog dialog = new AlertDialog.Builder(activity)
            .setTitle(R.string.all_conversations)
            .setView(box)
            .setNegativeButton(R.string.close, null)
            .create();
        activeHistoryDialog = dialog;
        historyAccountEpoch = epoch;
        dialog.show();
        service.messageConversations(epoch, page -> {
            if (!dialog.isShowing() || host.service() != service || service.accountEpoch() != epoch) return;
            JSONArray rows = Json.array(page, "conversations");
            ArrayList<String> labels = new ArrayList<>();
            ArrayList<JSONObject> items = new ArrayList<>();
            for (int i = 0; i < rows.length(); i++) {
                JSONObject r = rows.optJSONObject(i);
                if (r == null) continue;
                items.add(r);
                labels.add(r.optString("peer") + " · " + UiLabels.transport(activity, r.optString("transport")));
            }
            st.setText(activity.getString(R.string.conversation_count, items.size()));
            list.setAdapter(new android.widget.ArrayAdapter<>(activity, android.R.layout.simple_list_item_1, labels));
            list.setOnItemClickListener((p, v, idx, id) -> {
                JSONObject r = items.get(idx);
                openConversationThreadDialog(host.service(), r.optString("line_id"),
                    r.optString("transport"), r.optString("peer"), r.optString("peer"));
            });
        }, failure -> {
            if (dialog.isShowing()) {
                st.setText(failure);
                st.setTextColor(ThemeTokens.error(activity));
            }
        });
    }

    void openConversationThreadDialog(AgentService service, String lineId, String transport, String title, String peer) {
        if (service == null) {
            host.showError(activity.getString(R.string.connect_first));
            return;
        }
        if (peer != null && !peer.trim().isEmpty()) {
            service.markRemoteSmsThreadRead(lineId, transport, peer);
        } else {
            service.markRemoteSmsLineRead(lineId, transport);
        }
        closeHistory();
        long account = service.accountEpoch();
        long epoch = ++historyEpoch;
        LinearLayout box = new LinearLayout(activity);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8),
            ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8));
        JSONObject threadLine = service.messageLine(lineId);
        final boolean canReadReceivedSms = UiLabels.canReadReceivedSms(threadLine);
        if (!canReadReceivedSms) {
            TextView sendOnlyTv = ThemeTokens.text(activity, activity.getString(R.string.send_only_sms_banner), 12.5f);
            sendOnlyTv.setTextColor(ThemeTokens.warning(activity));
            sendOnlyTv.setBackground(ThemeTokens.rounded(activity, ThemeTokens.warningBg(activity),
                ThemeTokens.warningStroke(activity), 10, 1));
            sendOnlyTv.setPadding(ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 6),
                ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 6));
            LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(-1, -2);
            slp.bottomMargin = ThemeTokens.dp(activity, 8);
            box.addView(sendOnlyTv, slp);
        }
        TextView st = ThemeTokens.text(activity, activity.getString(R.string.reading_history), 13.5f);
        box.addView(st);
        ListView list = new ListView(activity);
        list.setId(R.id.message_history_list);
        list.setDivider(null);
        list.setDividerHeight(ThemeTokens.dp(activity, 8));
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(activity, 320)));
        MaterialButton moreBtn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.older_messages));
        moreBtn.setId(R.id.message_history_more);
        moreBtn.setEnabled(false);
        box.addView(moreBtn);

        AlertDialog dialog = new AlertDialog.Builder(activity)
            .setTitle(activity.getString(R.string.message_history_title, title))
            .setView(box)
            .setNegativeButton(R.string.close, null)
            .create();
        activeHistoryDialog = dialog;
        historyAccountEpoch = account;
        String[] before = {""};
        ArrayList<JSONObject> retainedEvents = new ArrayList<>();
        final JSONArray[] mergedRef = {new JSONArray()};
        BaseAdapter adapter = new BaseAdapter() {
            @Override public int getCount() { return mergedRef[0].length(); }
            @Override public Object getItem(int position) { return mergedRef[0].optJSONObject(position); }
            @Override public long getItemId(int position) { return position; }
            @Override public View getView(int position, View reuse, ViewGroup parent) {
                JSONObject ev = mergedRef[0].optJSONObject(position);
                LinearLayout bubble = new LinearLayout(activity);
                bubble.setOrientation(LinearLayout.VERTICAL);
                if (ev == null) return bubble;
                boolean outbound = !"received".equals(ev.optString("kind"));
                bubble.setBackground(ThemeTokens.chatBubble(activity, outbound, "failed".equals(ev.optString("state"))));
                bubble.setPadding(ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 8),
                    ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 8));
                String body = ev.optString("body").trim();
                if (!body.isEmpty()) bubble.addView(ThemeTokens.text(activity, body, 14f));
                TextView meta = ThemeTokens.text(activity,
                    UiLabels.messageEvent(activity, ev) + " · " + UiLabels.messageTime(activity, ev), 11f);
                meta.setTextColor(ThemeTokens.textSecondary(activity));
                bubble.addView(meta);
                TextView histId = ThemeTokens.text(activity, activity.getString(R.string.message_historical_card_unknown), 11f);
                histId.setId(R.id.message_history_identity);
                histId.setTextColor(ThemeTokens.textSecondary(activity));
                bubble.addView(histId);
                String targetPeer = UiLabels.messagePeer(ev);
                if (!targetPeer.isEmpty()) {
                    MaterialButton rep = ThemeTokens.chip(activity, 0, activity.getString(R.string.message_reply),
                        ThemeTokens.tonalTealText(activity), ThemeTokens.tonalTealBg(activity),
                        ThemeTokens.tonalTealStroke(activity),
                        () -> openReplyLinePickerDialog(host.service(), ev.optString("transport"), targetPeer, ev));
                    rep.setId(R.id.message_reply);
                    bubble.addView(rep);
                }
                return bubble;
            }
        };
        list.setAdapter(adapter);

        Runnable load = () -> {
            moreBtn.setEnabled(false);
            service.messageHistory(lineId, transport, peer, before[0], account, page -> {
                if (!dialog.isShowing() || historyEpoch != epoch || host.service() != service || service.accountEpoch() != account) {
                    return;
                }
                int previous = retainedEvents.size();
                JSONArray items = Json.array(page, "messages");
                ArrayList<JSONObject> pageRows = new ArrayList<>();
                for (int i = 0; i < items.length(); i++) {
                    JSONObject item = items.optJSONObject(i);
                    if (item == null) continue;
                    if (!canReadReceivedSms && "received".equals(item.optString("kind"))) continue;
                    pageRows.add(item);
                }
                retainedEvents.addAll(0, pageRows);
                before[0] = page.optString("next_before");
                JSONArray merged = MessageJournal.history(new JSONArray(retainedEvents));
                mergedRef[0] = merged;
                adapter.notifyDataSetChanged();
                list.setSelection(previous == 0 ? Math.max(0, merged.length() - 1) : 0);
                st.setText(activity.getString(R.string.message_count, merged.length()));
                moreBtn.setEnabled(!before[0].isEmpty());
            }, failure -> {
                if (dialog.isShowing()) {
                    st.setText(failure);
                    st.setTextColor(ThemeTokens.error(activity));
                    moreBtn.setEnabled(!before[0].isEmpty());
                }
            });
        };
        moreBtn.setOnClickListener(v -> load.run());
        dialog.show();
        load.run();
    }

    void openReplyLinePickerDialog(AgentService service, String mode, String target, JSONObject event) {
        if (service == null) {
            host.showError(activity.getString(R.string.connect_first));
            return;
        }
        long account = service.accountEpoch();
        service.directory("", "", page -> {
            if (activity.isDestroyed() || host.service() != service || service.accountEpoch() != account) return;
            JSONArray rows = Json.array(page, "lines");
            ArrayList<JSONObject> choices = new ArrayList<>();
            for (int i = 0; i < rows.length(); i++) {
                JSONObject row = rows.optJSONObject(i);
                if (row != null && UiLabels.canSendSms(row)) choices.add(row);
            }
            if (choices.isEmpty()) {
                host.showError(activity.getString(R.string.no_lines));
                return;
            }

            final int[] selected = {-1};
            int matches = 0;
            for (int i = 0; i < choices.size(); i++) {
                JSONObject choice = choices.get(i);
                String historical = MessageIdentity.historicalCard(event, choice);
                if (event.optString("line_id").equals(choice.optString("id"))
                        && !historical.isEmpty() && historical.equals(choice.optString("card_id"))) {
                    selected[0] = i;
                    matches++;
                }
            }
            if (matches != 1) selected[0] = -1;
            final int provenIndex = selected[0];

            LinearLayout box = new LinearLayout(activity);
            box.setOrientation(LinearLayout.VERTICAL);
            box.setPadding(ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8),
                ThemeTokens.dp(activity, 14), ThemeTokens.dp(activity, 8));
            TextView identity = ThemeTokens.text(activity,
                activity.getString(selected[0] < 0 ? R.string.reply_current_card_warning : R.string.reply_original_card_known), 12.5f);
            identity.setTextColor(selected[0] < 0 ? ThemeTokens.warning(activity) : ThemeTokens.ok(activity));
            identity.setBackground(ThemeTokens.rounded(activity,
                selected[0] < 0 ? ThemeTokens.warningBg(activity) : ThemeTokens.tonalTealBg(activity),
                selected[0] < 0 ? ThemeTokens.warningStroke(activity) : ThemeTokens.tonalTealStroke(activity), 10, 1));
            identity.setPadding(ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 6),
                ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 6));
            LinearLayout.LayoutParams idLp = new LinearLayout.LayoutParams(-1, -2);
            idLp.bottomMargin = ThemeTokens.dp(activity, 8);
            box.addView(identity, idLp);

            ListView list = new ListView(activity);
            list.setId(R.id.reply_line_list);
            list.setChoiceMode(ListView.CHOICE_MODE_SINGLE);
            list.setDivider(null);
            list.setDividerHeight(ThemeTokens.dp(activity, 6));
            final boolean online = service.online();
            list.setAdapter(new BaseAdapter() {
                @Override public int getCount() { return choices.size(); }
                @Override public Object getItem(int position) { return choices.get(position); }
                @Override public long getItemId(int position) { return position; }
                @Override public View getView(int position, View reuse, ViewGroup parent) {
                    ReplyLineRowView row = reuse instanceof ReplyLineRowView
                        ? (ReplyLineRowView) reuse : new ReplyLineRowView(activity);
                    row.bind(choices.get(position), mode, online, position == provenIndex);
                    return row;
                }
            });
            if (selected[0] >= 0) list.setItemChecked(selected[0], true);
            box.addView(list, new LinearLayout.LayoutParams(-1,
                Math.min(ThemeTokens.dp(activity, 300), activity.getResources().getDisplayMetrics().heightPixels / 2)));

            AlertDialog dialog = new AlertDialog.Builder(activity)
                .setTitle(R.string.message_reply_choose)
                .setView(box)
                .setPositiveButton(R.string.confirm, (d, which) -> {
                    if (selected[0] < 0) return;
                    JSONObject choice = choices.get(selected[0]);
                    String id = choice.optString("id"), card = choice.optString("card_id");
                    host.showConfirm(activity.getString(R.string.message_reply_confirm, UiLabels.line(activity, choice), target),
                        () -> prepareReply(service, account, id, card, mode, target));
                })
                .setNegativeButton(R.string.cancel, null)
                .create();
            list.setOnItemClickListener((parent, view, index, id) -> {
                selected[0] = index;
                dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(true);
            });
            dialog.show();
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(selected[0] >= 0);
            if (selected[0] >= 0) list.setSelection(selected[0]);
        }, host::showError);
    }

    private void prepareReply(AgentService owner, long account, String id, String card, String mode, String target) {
        if (host.service() != owner || owner.accountEpoch() != account) {
            host.showError(activity.getString(R.string.history_account_changed));
            return;
        }
        Runnable prepare = () -> {
            if (host.service() != owner || owner.accountEpoch() != account) {
                host.showError(activity.getString(R.string.history_account_changed));
                return;
            }
            owner.messageReplyLine(id, card, account, fresh -> {
                if (activity.isDestroyed() || host.service() != owner || owner.accountEpoch() != account) return;
                closeHistory();
                host.onReplyPrepared(fresh, id, card, mode, target);
            }, host::showError);
        };
        host.captureCurrentFragmentDraft();
        if (!host.currentDraftMessage().trim().isEmpty()) {
            host.showConfirm(activity.getString(R.string.message_reply_replace), prepare);
        } else {
            prepare.run();
        }
    }

    void openLinePickerSheet(JSONArray snapshot, int currentPos, boolean smsMode, boolean online, Consumer<Integer> onPicked) {
        openLinePickerSheet(snapshot, currentPos, smsMode, online, null, onPicked);
    }

    void openLinePickerSheet(JSONArray snapshot, int currentPos, boolean smsMode, boolean online,
                             String customTitle, Consumer<Integer> onPicked) {
        dismissLineSheet();
        BottomSheetDialog sheet = new BottomSheetDialog(activity);
        activeLineSheet = sheet;
        sheet.setOnDismissListener(d -> {
            if (activeLineSheet == sheet) activeLineSheet = null;
        });

        LinearLayout root = new LinearLayout(activity);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackground(ThemeTokens.rounded(activity, ThemeTokens.bgCard(activity), 0, 20, 0));
        root.setPadding(ThemeTokens.dp(activity, 16), ThemeTokens.dp(activity, 12),
            ThemeTokens.dp(activity, 16), ThemeTokens.dp(activity, 18));

        String titleText = (customTitle != null && !customTitle.trim().isEmpty())
            ? customTitle.trim()
            : activity.getString(smsMode ? R.string.select_sms_line_title : R.string.select_call_line_title);
        TextView sheetTitle = ThemeTokens.text(activity, titleText, 16.5f);
        sheetTitle.setTypeface(null, Typeface.BOLD);
        root.addView(sheetTitle);

        ScrollView listScroll = new ScrollView(activity);
        LinearLayout itemsBox = new LinearLayout(activity);
        itemsBox.setOrientation(LinearLayout.VERTICAL);
        listScroll.addView(itemsBox, new ViewGroup.LayoutParams(-1, -2));
        root.addView(listScroll, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(activity, 340)));

        for (int i = 0; i < snapshot.length(); i++) {
            JSONObject row = snapshot.optJSONObject(i);
            if (row == null || row.optBoolean("line_changed_placeholder", false)) continue;
            final int targetIdx = i;
            LineStatusView itemView = new LineStatusView(activity);
            itemView.bind(row, online || row.optBoolean("is_local"), smsMode);
            itemView.setPickerSelection(i == currentPos);
            itemView.setClickable(true);
            itemView.setFocusable(true);
            itemView.setOnClickListener(v -> {
                host.onLinePickedInSheet();
                if (onPicked != null) onPicked.accept(targetIdx);
                sheet.dismiss();
            });
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
            rlp.bottomMargin = ThemeTokens.dp(activity, 8);
            itemsBox.addView(itemView, rlp);
        }
        sheet.setContentView(root);
        sheet.show();
    }
}
