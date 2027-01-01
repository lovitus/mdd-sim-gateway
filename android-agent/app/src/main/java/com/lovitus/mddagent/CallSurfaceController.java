package com.lovitus.mddagent;

import android.app.Activity;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.text.TextUtils;
import android.view.Gravity;
import android.widget.ImageButton;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.google.android.material.button.MaterialButton;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.InfoPopoverHelper;
import com.lovitus.mddagent.ui.common.ThemeTokens;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.List;
import java.util.concurrent.ExecutorService;
import java.util.function.Supplier;

/**
 * Owns the shared top call-surface banner (active remote/local call banner & incoming call cards)
 * above the Fragment container in MainActivity.
 */
final class CallSurfaceController {
    interface Host {
        void openCallsTab();
        void refreshCallsTab();
        void openIncomingCallsDialog();
        void startRemoteCall(JSONObject line, String mode, String number, JSONObject incoming);
        void rejectRemoteIncoming(JSONObject line, String mode, JSONObject incoming);
        void answerLocalIncoming(LocalVowifiController lv, String callId);
        void rejectLocalIncoming(LocalVowifiController lv, String callId);
    }

    private final Activity activity;
    private final ExecutorService io;
    private final Host host;

    private String focusIncoming = "";
    private String callSurfaceKey = "";
    private RemoteCall renderedCall;
    private boolean renderedAudioControls;

    CallSurfaceController(Activity activity, ExecutorService io, Host host) {
        this.activity = activity;
        this.io = io;
        this.host = host;
    }

    String focusIncoming() {
        return focusIncoming;
    }

    void setFocusIncoming(String value) {
        this.focusIncoming = value == null ? "" : value;
    }

    void resetSurface(LinearLayout container) {
        callSurfaceKey = "";
        if (container != null) container.removeAllViews();
    }

    void consumeIncoming(String mode, JSONObject call) {
        String key;
        if (call != null && !call.optString("incoming_event_id").isEmpty() && !mode.equals("cellular")) {
            key = "hosted:" + call.optString("incoming_event_id");
        } else {
            key = mode.equals("cellular") ? "cell:" + call.optString("incoming_event_id") : "call:" + call.optString("call_id");
        }
        if (focusIncoming.equals(key) || focusIncoming.equals("all")) focusIncoming = "";
    }

    void update(LinearLayout container, AgentService service, LocalVowifiController lv, int tab) {
        if (container == null) return;
        if (service == null) {
            callSurfaceKey = "";
            container.removeAllViews();
            return;
        }
        RemoteCall current = service.call;
        boolean hasAudio = current != null && current.hasLiveAudio();
        if (current != renderedCall || hasAudio != renderedAudioControls) {
            callSurfaceKey = "";
            if (current == null && renderedCall != null && renderedCall.plan.incoming != null) {
                consumeIncoming(renderedCall.plan.mode, renderedCall.plan.incoming);
            }
            renderedCall = current;
            renderedAudioControls = hasAudio;
            if (tab == AppBridge.TAB_CALLS) {
                host.refreshCallsTab();
                return;
            }
        }

        if (current != null) {
            String callState = current.state.render(activity);
            String audioState = current.audioDescription().render(activity);
            boolean dismissable = current.canDismissUnavailable();
            String key = "active:" + current.plan.operation + ":" + tab + ":" + callState + ":" + audioState + ":" + dismissable;
            if (key.equals(callSurfaceKey)) return;
            callSurfaceKey = key;
            container.removeAllViews();
            if (tab == AppBridge.TAB_CALLS) return;

            JSONObject matchedLine = findSnapshotLine(service.snapshot, current.plan.line, current.plan.card);
            if (matchedLine == null) {
                matchedLine = new JSONObject();
                try {
                    matchedLine.put("id", current.plan.line);
                    matchedLine.put("name", current.plan.lineName);
                    matchedLine.put("number", current.plan.lineNumber);
                    matchedLine.put("card_id", current.plan.card);
                    matchedLine.put("provider_kind", current.plan.providerKind);
                    if (current.plan.hosted) matchedLine.put("execution_mode", "agent_hosted");
                    matchedLine.put("transport", current.plan.mode);
                } catch (org.json.JSONException ignored) {}
            }
            String ownIdentity = UiLabels.readableLineSummary(activity, matchedLine);
            String compactIdentity = ownIdentity
                + " · " + current.plan.number + " · " + UiLabels.transport(activity, current.plan.mode);
            int statusColor = ThemeTokens.adaptiveStatusColor(activity, UiLabels.statusColor(current.state));
            renderActiveBanner(container, compactIdentity, callState, statusColor,
                host::openCallsTab,
                dismissable ? current::dismissUnavailable : current::hangup,
                !dismissable,
                dismissable ? activity.getString(R.string.dismiss_notice) : activity.getString(R.string.hangup));
            return;
        }

        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (lvState != null && lvState.pendingIncoming != null) {
            LocalVowifiController.IncomingCall inc = lvState.pendingIncoming;
            String key = "local_incoming:" + inc.callId;
            if (key.equals(callSurfaceKey)) return;
            callSurfaceKey = key;
            container.removeAllViews();
            String callerText = inc.caller.isEmpty() ? activity.getString(R.string.unknown) : inc.caller;
            renderIncomingCard(container, activity.getString(R.string.local_vowifi_label), callerText, "",
                true, null,
                () -> host.answerLocalIncoming(lv, inc.callId),
                () -> host.rejectLocalIncoming(lv, inc.callId));
            return;
        }

        if (lvState != null && lvState.activeCall != null && tab != AppBridge.TAB_CALLS) {
            String key = "local_active:" + lvState.activeCall.callId + ":" + lvState.activeCall.phase;
            if (key.equals(callSurfaceKey)) return;
            callSurfaceKey = key;
            container.removeAllViews();
            renderActiveBanner(container,
                activity.getString(R.string.local_vowifi_label) + " · " + lvState.activeCall.peer,
                lvState.activeCall.phase,
                ThemeTokens.textPrimary(activity),
                host::openCallsTab,
                () -> io.execute(() -> { try { lv.hangup(); } catch (Exception ignored) {} }),
                false);
            return;
        }

        JSONArray rows = Json.array(service.snapshot, service.snapshot.has("incoming_lines") ? "incoming_lines" : "lines");
        for (int i = 0; i < rows.length(); i++) {
            JSONObject line = rows.optJSONObject(i);
            if (line == null || !UiLabels.canReceiveIncomingRing(line)) continue;
            JSONObject vowifi = line.optJSONObject("incoming"), cell = line.optJSONObject("cellular_incoming");
            JSONObject hostedInc = line.optJSONObject("hosted_incoming");
            if (vowifi != null && (focusIncoming.isEmpty() || focusIncoming.equals("call:" + vowifi.optString("call_id")))) {
                showRemoteIncoming(container, service, line, "vowifi", vowifi);
                return;
            }
            if (hostedInc != null && hostedInc.optBoolean("actionable")
                    && !hostedInc.optBoolean("answered_elsewhere", false)
                    && (focusIncoming.isEmpty() || focusIncoming.equals("hosted:" + hostedInc.optString("incoming_event_id")))) {
                showRemoteIncoming(container, service, line, "vowifi", hostedInc);
                return;
            }
            if (cell != null && cell.optBoolean("actionable")
                    && (focusIncoming.isEmpty() || focusIncoming.equals("cell:" + cell.optString("incoming_event_id")))) {
                showRemoteIncoming(container, service, line, "cellular", cell);
                return;
            }
        }

        String empty = "empty:" + focusIncoming + ":" + service.snapshot.optBoolean("incoming_more");
        if (empty.equals(callSurfaceKey)) return;
        callSurfaceKey = empty;
        container.removeAllViews();
        if (!focusIncoming.isEmpty()) {
            container.addView(ThemeTokens.text(activity, activity.getString(R.string.incoming_changed), 13.5f));
        }
        if (service.snapshot.optBoolean("incoming_more") || !focusIncoming.isEmpty()) {
            MaterialButton btn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.all_incoming));
            btn.setOnClickListener(v -> host.openIncomingCallsDialog());
            container.addView(btn);
        }
    }

    private void showRemoteIncoming(LinearLayout container, AgentService service,
                                    JSONObject line, String mode, JSONObject call) {
        boolean canAnswer = UiLabels.canAnswerIncoming(line);
        String key = Json.obj("owner", service.accountEpoch(), "line", line.optString("id"),
            "card", line.optString("card_id"), "enabled", line.optBoolean("enabled"),
            "can_answer", canAnswer, "mode", mode, "call", call).toString();
        if (key.equals(callSurfaceKey)) return;
        callSurfaceKey = key;
        container.removeAllViews();

        renderIncomingCard(container, UiLabels.transport(activity, mode),
            call.optString("caller", call.optString("number")),
            UiLabels.readableLineSummary(activity, line),
            canAnswer,
            () -> InfoPopoverHelper.lineSpecs(activity, line),
            () -> host.startRemoteCall(line, mode, "", call),
            () -> host.rejectRemoteIncoming(line, mode, call));
    }

    private static JSONObject findSnapshotLine(JSONObject snapshot, String lineId, String cardId) {
        if (snapshot == null) return null;
        JSONArray lines = Json.array(snapshot, "lines");
        for (int i = 0; i < lines.length(); i++) {
            JSONObject row = lines.optJSONObject(i);
            if (row == null) continue;
            if (lineId != null && !lineId.isEmpty() && lineId.equals(row.optString("id"))) return row;
            if (cardId != null && !cardId.isEmpty() && cardId.equals(row.optString("card_id"))) return row;
        }
        return null;
    }

    private void renderActiveBanner(LinearLayout container, String identity, String status, int statusColor,
                                    Runnable onOpenCalls, Runnable onAction, boolean remoteHangupStyling) {
        renderActiveBanner(container, identity, status, statusColor, onOpenCalls, onAction,
            remoteHangupStyling, activity.getString(R.string.hangup));
    }

    private void renderActiveBanner(LinearLayout container, String identity, String status, int statusColor,
                                    Runnable onOpenCalls, Runnable onAction, boolean remoteHangupStyling,
                                    String actionLabel) {
        LinearLayout summary = ThemeTokens.tonalCard(activity);
        summary.setOrientation(LinearLayout.HORIZONTAL);
        summary.setGravity(Gravity.CENTER_VERTICAL);

        LinearLayout details = new LinearLayout(activity);
        details.setOrientation(LinearLayout.VERTICAL);
        TextView who = ThemeTokens.text(activity, identity, 12f);
        who.setSingleLine(true);
        who.setEllipsize(TextUtils.TruncateAt.END);
        details.addView(who);

        TextView detail = ThemeTokens.text(activity, status, 13.5f);
        detail.setTypeface(null, Typeface.BOLD);
        detail.setTextColor(statusColor);
        detail.setMaxLines(2);
        details.addView(detail);
        details.setOnClickListener(v -> onOpenCalls.run());
        who.setOnClickListener(v -> onOpenCalls.run());
        summary.addView(details, new LinearLayout.LayoutParams(0, -2, 1));

        MaterialButton endCall = remoteHangupStyling
            ? ThemeTokens.dangerButton(activity, actionLabel, 0)
            : ThemeTokens.outlinedButton(activity, actionLabel);
        if (remoteHangupStyling) {
            endCall.setId(R.id.call_hangup);
            endCall.setTextColor(0xFFFFFFFF);
            endCall.setStrokeWidth(0);
            endCall.setBackgroundTintList(ColorStateList.valueOf(ThemeTokens.hangupBg(activity)));
        }
        endCall.setOnClickListener(v -> onAction.run());
        LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-2, -2);
        elp.setMarginStart(ThemeTokens.dp(activity, 8));
        summary.addView(endCall, elp);
        container.addView(summary);
    }

    private void renderIncomingCard(LinearLayout container, String modeLabel, String callerText, String targetLineText,
                                    boolean canAnswer, Supplier<List<InfoPopoverHelper.SpecItem>> infoSpecs,
                                    Runnable onAnswer, Runnable onReject) {
        LinearLayout incCard = ThemeTokens.card(activity, ThemeTokens.tonalTealBg(activity),
            ThemeTokens.primary(activity), 14, 12, 8);
        LinearLayout hdr = ThemeTokens.horizontalRow(activity, 0, 0);
        TextView badge = ThemeTokens.text(activity,
            activity.getString(R.string.incoming_call) + " · " + modeLabel, 12.5f);
        badge.setTypeface(null, Typeface.BOLD);
        badge.setTextColor(ThemeTokens.primary(activity));
        hdr.addView(badge, new LinearLayout.LayoutParams(0, -2, 1));
        if (infoSpecs != null) {
            ImageButton infoBtn = InfoPopoverHelper.createButton(activity,
                targetLineText == null || targetLineText.isEmpty() ? activity.getString(R.string.info_details_desc) : targetLineText,
                36, infoSpecs);
            hdr.addView(infoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(activity, 36), ThemeTokens.dp(activity, 36)));
        }
        incCard.addView(hdr);

        TextView caller = ThemeTokens.text(activity, callerText, 19f);
        caller.setTypeface(null, Typeface.BOLD);
        incCard.addView(caller);

        if (targetLineText != null && !targetLineText.isEmpty()) {
            TextView targetLine = ThemeTokens.text(activity, targetLineText, 12f);
            targetLine.setTextColor(ThemeTokens.textSecondary(activity));
            incCard.addView(targetLine);
        }

        if (!canAnswer) {
            TextView ringOnly = ThemeTokens.text(activity, activity.getString(R.string.ring_only_incoming_notice), 12f);
            ringOnly.setTextColor(ThemeTokens.warning(activity));
            incCard.addView(ringOnly);
        }

        LinearLayout row = ThemeTokens.horizontalRow(activity, 8, 0);
        if (canAnswer) {
            MaterialButton ans = ThemeTokens.primaryButton(activity,
                activity.getString(R.string.answer), R.drawable.ic_mdd_call);
            ans.setId(R.id.call_answer);
            ans.setOnClickListener(v -> onAnswer.run());
            ThemeTokens.addWeighted(row, ans, 0);
        }

        MaterialButton rej = ThemeTokens.dangerButton(activity, activity.getString(R.string.reject), 0);
        rej.setId(R.id.call_reject);
        rej.setOnClickListener(v -> onReject.run());
        ThemeTokens.addWeighted(row, rej, canAnswer ? 8 : 0);
        incCard.addView(row);
        container.addView(incCard);
    }
}
