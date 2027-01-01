package com.lovitus.mddagent.ui.dialer;

import android.content.Context;
import android.content.Intent;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.net.Uri;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.text.Editable;
import android.text.InputType;
import android.text.SpannableString;
import android.text.Spanned;
import android.text.TextUtils;
import android.text.TextWatcher;
import android.text.style.ForegroundColorSpan;
import android.text.style.RelativeSizeSpan;
import android.view.Gravity;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.view.inputmethod.EditorInfo;
import android.widget.EditText;
import android.widget.GridLayout;
import android.widget.ImageButton;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.databinding.FragmentCallsBinding;
import com.lovitus.mddagent.local.LocalAudioBridge;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.CardLifecycleGuide;
import com.lovitus.mddagent.ui.common.CardLifecycleGuideView;
import com.lovitus.mddagent.ui.common.CountryDialHelper;
import com.lovitus.mddagent.ui.common.DtmfKeypadDialog;
import com.lovitus.mddagent.ui.common.InfoPopoverHelper;
import com.lovitus.mddagent.ui.common.LineRouteSelectorHelper;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.text.DateFormat;
import java.util.ArrayList;
import java.util.Date;
import java.util.List;
import java.util.Locale;

/** Unified Softphone supporting Remote VoWiFi/Cellular and Offline Local VoWiFi. */
public final class CallsFragment extends Fragment {
    private static final String[][] DIAL_KEYS = {
        {"1", ""}, {"2", "ABC"}, {"3", "DEF"},
        {"4", "GHI"}, {"5", "JKL"}, {"6", "MNO"},
        {"7", "PQRS"}, {"8", "TUV"}, {"9", "WXYZ"},
        {"*", ""}, {"0", "+"}, {"#", ""}
    };

    private FragmentCallsBinding binding;
    private AppBridge bridge;

    private LineRouteSelectorHelper lineSelector;
    private EditText numberInput;
    private TextView callAudioDetails;
    private StatusBadgeView remoteCallBadge;
    private TextView localTimerView;
    private LinearLayout recentCallsBox;
    private TextView recentCallsStatus;
    private LinearLayout localControlCard;
    private StatusBadgeView localStageBadge;
    private StatusBadgeView localEgressBadge;
    private TextView localStatusText;
    private TextView localFailureHint;
    private MaterialButton localRegButton;
    private MaterialButton localStopButton;
    private MaterialButton localGuideChip;
    private LinearLayout crossCountryBanner;
    private TextView crossCountryText;

    private String builtModeKey = "";
    private boolean recentCallsLoaded;
    private long recentCallsEpoch = -1;
    private JSONArray cachedRemoteCalls = new JSONArray();

    private final Handler timerHandler = new Handler(Looper.getMainLooper());
    private final Runnable timerTick = new Runnable() {
        @Override
        public void run() {
            updateLocalCallTimer();
            if (localControlCard != null && bridge != null && getContext() != null) {
                LocalVowifiController lv = bridge.localVowifi();
                LocalVowifiController.State st = lv == null ? null : lv.state();
                if (st != null && st.reconnecting && st.nextRetryAtMs > 0) {
                    updateLocalControlCard(getContext(), lv, st);
                }
            }
            timerHandler.postDelayed(this, 1000L);
        }
    };

    @Override
    public void onAttach(@NonNull Context context) {
        super.onAttach(context);
        if (context instanceof AppBridge) bridge = (AppBridge) context;
    }

    @Nullable
    @Override
    public View onCreateView(@NonNull LayoutInflater inflater, @Nullable ViewGroup container,
                             @Nullable Bundle savedInstanceState) {
        binding = FragmentCallsBinding.inflate(inflater, container, false);
        builtModeKey = "";
        rebuild();
        return binding.getRoot();
    }

    @Override
    public void onResume() {
        super.onResume();
        timerHandler.post(timerTick);
    }

    @Override
    public void onPause() {
        captureDraft();
        timerHandler.removeCallbacks(timerTick);
        super.onPause();
    }

    @Override
    public void onDestroyView() {
        captureDraft();
        timerHandler.removeCallbacks(timerTick);
        super.onDestroyView();
        binding = null;
        JSONObject priorSelectedLine = lineSelector != null ? lineSelector.selectedLine() : null;
        lineSelector = null;
        numberInput = null;
        callAudioDetails = null;
        remoteCallBadge = null;
        localTimerView = null;
        recentCallsBox = null;
        recentCallsStatus = null;
        localControlCard = null;
        localStageBadge = null;
        localEgressBadge = null;
        localStatusText = null;
        localFailureHint = null;
        localRegButton = null;
        localStopButton = null;
        localGuideChip = null;
        crossCountryBanner = null;
        crossCountryText = null;
    }

    public void captureDraft() {
        if (bridge == null) return;
        if (numberInput != null) bridge.setDraftNumber(numberInput.getText().toString());
        if (lineSelector != null) lineSelector.captureDraft();
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        boolean missingPrimary = bridge.primaryBar() != null && bridge.primaryBar().getChildCount() == 0;
        String modeKey = computeModeKey();
        if (!modeKey.equals(builtModeKey) || missingPrimary) {
            captureDraft();
            rebuild();
            return;
        }
        bindDynamicValues();
    }

    private String computeModeKey() {
        if (bridge.hasActiveRemoteCall()) {
            return "remote_call:" + bridge.hasActiveRemoteAudio();
        }
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (lvState != null && lvState.activeCall != null) {
            return "local_call:" + lvState.activeCall.callId + ":" + lvState.activeCall.phase;
        }
        return "dialer";
    }

    private void rebuild() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        LinearLayout content = binding.callsContent;
        LinearLayout primaryBar = bridge.primaryBar();
        content.removeAllViews();
        if (primaryBar != null) {
            primaryBar.removeAllViews();
            primaryBar.setVisibility(View.GONE);
        }
        JSONObject priorSelectedLine = lineSelector != null ? lineSelector.selectedLine() : null;
        lineSelector = null;
        numberInput = null;
        callAudioDetails = null;
        remoteCallBadge = null;
        localTimerView = null;
        recentCallsBox = null;
        recentCallsStatus = null;
        localControlCard = null;
        localStageBadge = null;
        localEgressBadge = null;
        localStatusText = null;
        localFailureHint = null;
        localRegButton = null;
        localStopButton = null;
        localGuideChip = null;
        crossCountryBanner = null;
        crossCountryText = null;
        recentCallsLoaded = false;

        builtModeKey = computeModeKey();

        // Case 1: Active Remote Call
        if (bridge.hasActiveRemoteCall()) {
            buildActiveRemoteCall(c, content, primaryBar, priorSelectedLine);
            bindDynamicValues();
            return;
        }

        // Case 2: Active Local VoWiFi Call
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (lvState != null && lvState.activeCall != null) {
            buildActiveLocalCall(c, content, primaryBar, lv, lvState);
            bindDynamicValues();
            return;
        }

        // Case 3: Unified Dialer
        buildDialer(c, content, primaryBar);
        bindDynamicValues();
    }

    private JSONObject resolveActiveRemoteLine(JSONObject priorSelectedLine) {
        if (bridge == null) return priorSelectedLine;
        JSONArray lines = bridge.linesArray();
        String selId = bridge.getSelectedLineId();
        String selCard = bridge.getSelectedCardId();
        // 1. Check for a line currently carrying an active call in snapshot
        if (lines != null) {
            for (int i = 0; i < lines.length(); i++) {
                JSONObject row = lines.optJSONObject(i);
                if (row == null) continue;
                JSONObject active = row.optJSONObject("active");
                if (active != null && !active.optString("call_id").isEmpty()) {
                    return row;
                }
            }
            for (int i = 0; i < lines.length(); i++) {
                JSONObject row = lines.optJSONObject(i);
                if (row == null) continue;
                if (!selId.isEmpty() && selId.equals(row.optString("id"))) return row;
                if (!selCard.isEmpty() && selCard.equals(row.optString("card_id"))) return row;
            }
        }
        if (priorSelectedLine != null && !priorSelectedLine.optBoolean("line_changed_placeholder", false)) {
            return priorSelectedLine;
        }
        return null;
    }

    private void buildActiveRemoteCall(Context c, LinearLayout content, LinearLayout primaryBar,
                                       JSONObject priorSelectedLine) {
        if (primaryBar != null) {
            boolean canDismiss = bridge.canDismissUnavailableRemoteCall();
            MaterialButton hangupBtn = canDismiss
                ? ThemeTokens.outlinedButton(c, getString(R.string.dismiss_notice))
                : ThemeTokens.dangerButton(c, getString(R.string.hangup), 0);
            hangupBtn.setId(R.id.call_hangup);
            if (!canDismiss) {
                hangupBtn.setBackgroundTintList(ColorStateList.valueOf(ThemeTokens.hangupBg(c)));
                hangupBtn.setTextColor(0xFFFFFFFF);
                hangupBtn.setStrokeWidth(0);
                hangupBtn.setOnClickListener(v -> bridge.hangupRemoteCall());
            } else {
                hangupBtn.setOnClickListener(v -> bridge.dismissUnavailableRemoteCall());
            }
            primaryBar.addView(hangupBtn);
            primaryBar.setVisibility(View.VISIBLE);
        }

        final JSONObject resolvedActiveLine = resolveActiveRemoteLine(priorSelectedLine);
        final String rawIdentity = bridge.activeRemoteCallIdentity();
        String[] parts = rawIdentity == null ? new String[0] : rawIdentity.split("\n");
        String displayIdentity;
        if (resolvedActiveLine != null) {
            String cleanOwn = UiLabels.readableLineSummary(c, resolvedActiveLine);
            displayIdentity = parts.length >= 3 ? (cleanOwn + "\n" + parts[2]) : cleanOwn;
        } else if (parts.length >= 3) {
            JSONObject fallbackLine = new JSONObject();
            try {
                fallbackLine.put("id", bridge.getSelectedLineId());
                fallbackLine.put("card_id", bridge.getSelectedCardId());
                fallbackLine.put("name", parts[0]);
                String lineNumPart = parts[1];
                int dotIdx = lineNumPart.indexOf(" · ");
                String extractedNum = dotIdx >= 0 ? lineNumPart.substring(0, dotIdx).trim() : lineNumPart.trim();
                if (!extractedNum.equals(getString(R.string.number_unavailable))) {
                    fallbackLine.put("number", extractedNum);
                }
            } catch (org.json.JSONException ignored) {}
            displayIdentity = UiLabels.readableLineSummary(c, fallbackLine) + "\n" + parts[2];
        } else {
            displayIdentity = rawIdentity == null ? "" : rawIdentity;
        }

        LinearLayout activeCard = ThemeTokens.card(c, ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c), 16, 16, 12);
        LinearLayout activeHdr = ThemeTokens.horizontalRow(c, 0, 0);
        remoteCallBadge = new StatusBadgeView(c);
        remoteCallBadge.setBadge(getString(R.string.remote_tag) + " · " + bridge.activeRemoteCallSummary(), StatusBadgeView.Tone.OK);
        activeHdr.addView(remoteCallBadge, new LinearLayout.LayoutParams(-2, -2));
        activeHdr.addView(new View(c), new LinearLayout.LayoutParams(0, 1, 1f));
        ImageButton activeInfoBtn = InfoPopoverHelper.createButton(c, getString(R.string.info_details_desc), 36, () -> {
            List<InfoPopoverHelper.SpecItem> specs = new ArrayList<>();
            JSONObject liveLine = resolveActiveRemoteLine(resolvedActiveLine);
            if (liveLine != null) specs.addAll(InfoPopoverHelper.lineSpecs(c, liveLine));
            if (parts.length >= 3) {
                InfoPopoverHelper.addIfPresent(specs, getString(R.string.calls), parts[2]);
            } else {
                InfoPopoverHelper.addIfPresent(specs, getString(R.string.active_line_header), displayIdentity.replace('\n', ' '));
            }
            return specs;
        });
        activeHdr.addView(activeInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 36), ThemeTokens.dp(c, 36)));
        activeCard.addView(activeHdr);

        TextView identity = ThemeTokens.text(c, displayIdentity, 15f);
        identity.setId(R.id.call_line_identity);
        identity.setTypeface(null, Typeface.BOLD);
        LinearLayout.LayoutParams ilp = new LinearLayout.LayoutParams(-1, -2);
        ilp.topMargin = ThemeTokens.dp(c, 8);
        activeCard.addView(identity, ilp);

        callAudioDetails = ThemeTokens.text(c, "", 13f);
        callAudioDetails.setId(R.id.call_audio_state);
        activeCard.addView(callAudioDetails);

        if (bridge.hasActiveRemoteAudio()) {
            LinearLayout media = ThemeTokens.horizontalRow(c, 12, 4);
            MaterialButton mute = ThemeTokens.outlinedButton(c, getString(R.string.mute));
            mute.setId(R.id.call_mute);
            mute.setCheckable(true);
            mute.setIconResource(R.drawable.ic_mdd_mic);
            styleMediaButton(c, mute);
            mute.setOnClickListener(v -> bridge.toggleRemoteMute());
            ThemeTokens.addWeighted(media, mute, 0);

            MaterialButton speaker = ThemeTokens.outlinedButton(c, getString(R.string.speaker));
            speaker.setId(R.id.call_speaker);
            speaker.setCheckable(true);
            speaker.setIconResource(R.drawable.ic_mdd_volume_up);
            styleMediaButton(c, speaker);
            speaker.setOnClickListener(v -> bridge.toggleRemoteSpeaker());
            ThemeTokens.addWeighted(media, speaker, 8);

            MaterialButton dtmf = ThemeTokens.outlinedButton(c, getString(R.string.call_keypad));
            dtmf.setId(R.id.call_dtmf);
            dtmf.setIconResource(R.drawable.ic_mdd_dialpad);
            styleMediaButton(c, dtmf);
            dtmf.setOnClickListener(v -> bridge.openRemoteDtmfDialog());
            ThemeTokens.addWeighted(media, dtmf, 8);
            activeCard.addView(media);
        }
        content.addView(activeCard);

        LinearLayout checkRow = ThemeTokens.horizontalRow(c, 0, 8);
        MaterialButton recBtn = ThemeTokens.outlinedButton(c, getString(R.string.check_call));
        recBtn.setId(R.id.call_reconcile);
        recBtn.setOnClickListener(v -> bridge.reconcileRemoteCall());
        ThemeTokens.addWeighted(checkRow, recBtn, 0);

        MaterialButton gwBtn = ThemeTokens.outlinedButton(c, getString(R.string.check_gateway));
        gwBtn.setOnClickListener(v -> bridge.openGatewayBrowser());
        ThemeTokens.addWeighted(checkRow, gwBtn, 8);
        content.addView(checkRow);
    }

    private void buildActiveLocalCall(Context c, LinearLayout content, LinearLayout primaryBar,
                                      LocalVowifiController lv, LocalVowifiController.State lvState) {
        LocalVowifiController.ActiveCall call = lvState.activeCall;
        if (primaryBar != null) {
            MaterialButton hangupBtn = ThemeTokens.dangerButton(c, getString(R.string.hangup), 0);
            hangupBtn.setId(R.id.call_hangup);
            hangupBtn.setBackgroundTintList(ColorStateList.valueOf(ThemeTokens.hangupBg(c)));
            hangupBtn.setTextColor(0xFFFFFFFF);
            hangupBtn.setStrokeWidth(0);
            hangupBtn.setOnClickListener(v -> {
                Thread t = new Thread(() -> {
                    try {
                        lv.hangup();
                    } catch (Exception e) {
                        android.app.Activity act = getActivity();
                        if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                    }
                }, "mdd-local-hangup");
                t.setDaemon(true);
                t.start();
            });
            primaryBar.addView(hangupBtn);
            primaryBar.setVisibility(View.VISIBLE);
        }

        LinearLayout activeCard = ThemeTokens.card(c, ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c), 16, 16, 12);
        boolean remoteHosted = call.isRemoteCoreHosted();
        StatusBadgeView badge = new StatusBadgeView(c);
        badge.setBadge((remoteHosted ? getString(R.string.hosted_line_badge_generic) : getString(R.string.local_vowifi_label))
            + " · " + call.phase, StatusBadgeView.Tone.OK);
        activeCard.addView(badge, new LinearLayout.LayoutParams(-2, -2));

        TextView peer = ThemeTokens.text(c, call.peer.isEmpty() ? getString(R.string.unknown) : call.peer, 22f);
        peer.setId(R.id.call_line_identity);
        peer.setTypeface(null, Typeface.BOLD);
        LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(-1, -2);
        plp.topMargin = ThemeTokens.dp(c, 8);
        activeCard.addView(peer, plp);

        localTimerView = ThemeTokens.text(c, "00:00", 16f);
        localTimerView.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
        localTimerView.setTextColor(ThemeTokens.primary(c));
        activeCard.addView(localTimerView);
        updateLocalCallTimer();

        callAudioDetails = ThemeTokens.text(c,
            remoteHosted ? getString(R.string.hosted_line_badge_generic) : audioRouteLabel(lvState.audioRoute, lvState.audioMuted), 13f);
        callAudioDetails.setId(R.id.call_audio_state);
        callAudioDetails.setTextColor(ThemeTokens.textSecondary(c));
        activeCard.addView(callAudioDetails);

        if (!remoteHosted) {
            LinearLayout media = ThemeTokens.horizontalRow(c, 12, 4);
            MaterialButton mute = ThemeTokens.outlinedButton(c, getString(lvState.audioMuted ? R.string.unmute : R.string.mute));
            mute.setId(R.id.call_mute);
            mute.setIconResource(lvState.audioMuted ? R.drawable.ic_mdd_mic_off : R.drawable.ic_mdd_mic);
            styleMediaButton(c, mute);
            mute.setOnClickListener(v -> lv.toggleMute());
            ThemeTokens.addWeighted(media, mute, 0);

            MaterialButton speaker = ThemeTokens.outlinedButton(c, audioRouteName(lvState.audioRoute));
            speaker.setId(R.id.call_speaker);
            speaker.setIconResource(lvState.audioRoute == LocalAudioBridge.AudioRoute.BLUETOOTH
                ? R.drawable.ic_mdd_bluetooth
                : lvState.audioRoute == LocalAudioBridge.AudioRoute.SPEAKER
                    ? R.drawable.ic_mdd_volume_up : R.drawable.ic_mdd_hearing);
            styleMediaButton(c, speaker);
            speaker.setOnClickListener(v -> lv.cycleAudioRoute());
            ThemeTokens.addWeighted(media, speaker, 8);

            MaterialButton dtmf = ThemeTokens.outlinedButton(c, getString(R.string.call_keypad));
            dtmf.setId(R.id.call_dtmf);
            dtmf.setIconResource(R.drawable.ic_mdd_dialpad);
            styleMediaButton(c, dtmf);
            dtmf.setOnClickListener(v -> openLocalDtmfDialog(c, lv));
            ThemeTokens.addWeighted(media, dtmf, 8);
            activeCard.addView(media);
        }
        content.addView(activeCard);
    }

    private static void styleMediaButton(Context c, MaterialButton btn) {
        btn.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_TOP);
        btn.setIconPadding(ThemeTokens.dp(c, 4));
        btn.setSingleLine(true);
        btn.setMaxLines(1);
        btn.setTextSize(12.5f);
        btn.setPadding(ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 8));
        btn.setMinHeight(ThemeTokens.dp(c, 58));
        btn.setMinimumHeight(ThemeTokens.dp(c, 58));
    }

    private void buildDialer(Context c, LinearLayout content, LinearLayout primaryBar) {
        if (bridge.service() != null) bridge.refreshLineNumbers(true);

        // Sticky Dial button in primaryBar so R.id.call_dial ALWAYS fits in first viewport
        if (primaryBar != null) {
            MaterialButton dialBtn = ThemeTokens.primaryButton(c, getString(R.string.dial), R.drawable.ic_mdd_call);
            dialBtn.setId(R.id.call_dial);
            dialBtn.setOnClickListener(v -> onDialClicked());
            primaryBar.addView(dialBtn);
            primaryBar.setVisibility(View.VISIBLE);
        }

        // Line & Route selector card
        lineSelector = new LineRouteSelectorHelper(c, content, bridge, false, 40, null,
            () -> {
                if (lineSelector != null && getContext() != null) {
                    lineSelector.updateCapability(getContext());
                    updateCrossCountryAlert(getContext());
                }
            });
        lineSelector.setHasDraftSupplier(() -> numberInput != null && !numberInput.getText().toString().trim().isEmpty());

        // Local VoWiFi quick registration card (shown when a LOCAL_OWNED USB reader is attached)
        localControlCard = ThemeTokens.slateCard(c);
        localControlCard.setVisibility(View.GONE);
        LinearLayout localHdr = ThemeTokens.horizontalRow(c, 0, 4);
        localHdr.addView(ThemeTokens.sectionTitle(c, R.string.local_vowifi_label), new LinearLayout.LayoutParams(0, -2, 1f));
        ImageButton localInfoBtn = InfoPopoverHelper.createButton(c, getString(R.string.local_vowifi_label), 36,
            () -> buildLocalControlSpecs(c));
        localHdr.addView(localInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 36), ThemeTokens.dp(c, 36)));
        localGuideChip = ThemeTokens.chip(c, 0, getString(R.string.guide_reader_guide_chip),
            ThemeTokens.tonalTealText(c), ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c),
            () -> bridge.openTab(AppBridge.TAB_READERS));
        localHdr.addView(localGuideChip);
        localControlCard.addView(localHdr);

        LinearLayout localBadgeRow = ThemeTokens.horizontalRow(c, 0, 4);
        localStageBadge = new StatusBadgeView(c);
        localBadgeRow.addView(localStageBadge);
        localEgressBadge = new StatusBadgeView(c);
        localEgressBadge.setClickable(true);
        localEgressBadge.setFocusable(true);
        localEgressBadge.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_SETTINGS));
        LinearLayout.LayoutParams eblp = new LinearLayout.LayoutParams(-2, -2);
        eblp.setMarginStart(ThemeTokens.dp(c, 6));
        localBadgeRow.addView(localEgressBadge, eblp);
        localControlCard.addView(localBadgeRow);

        localStatusText = ThemeTokens.text(c, "", 13f);
        localControlCard.addView(localStatusText);

        localFailureHint = ThemeTokens.text(c, "", 12f);
        localFailureHint.setSingleLine(false);
        localFailureHint.setVisibility(View.GONE);
        LinearLayout.LayoutParams fhlp = new LinearLayout.LayoutParams(-1, -2);
        fhlp.topMargin = ThemeTokens.dp(c, 2);
        localControlCard.addView(localFailureHint, fhlp);

        LinearLayout localBtnRow = ThemeTokens.horizontalRow(c, 8, 0);
        localRegButton = ThemeTokens.tonalButton(c, getString(R.string.local_vowifi_register), 0);
        ThemeTokens.addWeighted(localBtnRow, localRegButton, 0);
        localStopButton = ThemeTokens.outlinedButton(c, getString(R.string.local_vowifi_stop_retry));
        localStopButton.setVisibility(View.GONE);
        LinearLayout.LayoutParams stopLp = new LinearLayout.LayoutParams(-2, -2);
        stopLp.setMarginStart(ThemeTokens.dp(c, 8));
        localBtnRow.addView(localStopButton, stopLp);
        localControlCard.addView(localBtnRow);
        content.addView(localControlCard);

        // Dialpad Card
        LinearLayout dialCard = ThemeTokens.surfaceCard(c);
        LinearLayout entry = new LinearLayout(c);
        entry.setGravity(Gravity.CENTER_VERTICAL);
        entry.setBackground(ThemeTokens.rounded(c, ThemeTokens.bgPage(c), ThemeTokens.strokeCard(c), 12, 1));
        entry.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 2), ThemeTokens.dp(c, 4), ThemeTokens.dp(c, 2));

        numberInput = new EditText(c);
        numberInput.setId(R.id.dial_number);
        numberInput.setHint(R.string.number);
        numberInput.setSingleLine(true);
        numberInput.setInputType(InputType.TYPE_CLASS_PHONE);
        numberInput.setImeOptions(EditorInfo.IME_FLAG_NO_EXTRACT_UI | EditorInfo.IME_FLAG_NO_FULLSCREEN);
        numberInput.setTextSize(20f);
        numberInput.setTypeface(null, Typeface.BOLD);
        numberInput.setTextColor(ThemeTokens.textPrimary(c));
        numberInput.setHintTextColor(ThemeTokens.textSecondary(c));
        numberInput.setBackground(null);
        numberInput.setMinHeight(ThemeTokens.dp(c, 48));
        numberInput.setText(bridge.getDraftNumber());
        numberInput.addTextChangedListener(new TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int start, int count, int after) {}
            @Override public void onTextChanged(CharSequence s, int start, int before, int count) {}
            @Override public void afterTextChanged(Editable s) {
                if (getContext() != null) updateCrossCountryAlert(getContext());
            }
        });
        entry.addView(numberInput, new LinearLayout.LayoutParams(0, -2, 1));

        ImageButton lineInfoBtn = InfoPopoverHelper.createButton(c, getString(R.string.info_details_desc), 40,
            () -> InfoPopoverHelper.lineSpecs(c, lineSelector == null ? null : lineSelector.selectedLine()));
        entry.addView(lineInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 40), ThemeTokens.dp(c, 40)));

        ImageButton jumpSms = ThemeTokens.toolButton(c, R.drawable.ic_mdd_message, getString(R.string.sms_number_action), () -> {
            captureDraft();
            bridge.setComposingMessage(true);
            bridge.openTab(AppBridge.TAB_MESSAGES);
        });
        entry.addView(jumpSms, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 48), ThemeTokens.dp(c, 48)));

        ImageButton erase = ThemeTokens.toolButton(c, R.drawable.ic_mdd_backspace, getString(R.string.erase_digit), () -> {
            if (numberInput != null) {
                int end = numberInput.getSelectionEnd();
                if (end > 0) numberInput.getText().delete(end - 1, end);
            }
        });
        erase.setId(R.id.dial_backspace);
        erase.setOnLongClickListener(v -> {
            if (numberInput != null) numberInput.setText("");
            return true;
        });
        entry.addView(erase, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 48), ThemeTokens.dp(c, 48)));
        LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-1, -2);
        elp.bottomMargin = ThemeTokens.dp(c, 10);
        dialCard.addView(entry, elp);

        crossCountryBanner = ThemeTokens.card(c, ThemeTokens.warningBg(c), ThemeTokens.warningStroke(c), 12, 8, 10);
        TextView ccTitle = ThemeTokens.text(c, getString(R.string.cross_country_dial_title), 12.5f);
        ccTitle.setTypeface(null, Typeface.BOLD);
        ccTitle.setTextColor(ThemeTokens.warning(c));
        crossCountryBanner.addView(ccTitle);
        crossCountryText = ThemeTokens.text(c, "", 12f);
        crossCountryText.setTextColor(ThemeTokens.warning(c));
        crossCountryText.setSingleLine(false);
        crossCountryBanner.addView(crossCountryText);
        crossCountryBanner.setVisibility(View.GONE);
        dialCard.addView(crossCountryBanner);

        buildDialPadGrid(c, dialCard);
        content.addView(dialCard);

        // Quick Actions Row
        LinearLayout actions = ThemeTokens.horizontalRow(c, 0, 10);
        MaterialButton histBtn = ThemeTokens.outlinedButton(c, getString(R.string.call_history));
        histBtn.setOnClickListener(v -> bridge.openRemoteCallHistoryDialog());
        ThemeTokens.addWeighted(actions, histBtn, 0);

        MaterialButton incBtn = ThemeTokens.outlinedButton(c, getString(R.string.all_incoming));
        incBtn.setId(R.id.all_incoming);
        incBtn.setOnClickListener(v -> bridge.openIncomingCallsDialog());
        ThemeTokens.addWeighted(actions, incBtn, 8);

        MaterialButton sysBtn = ThemeTokens.outlinedButton(c, getString(R.string.device_dial));
        sysBtn.setOnClickListener(v -> {
            try {
                String target = LocalVowifiController.normalizeDialTarget(numberInput == null ? "" : numberInput.getText().toString());
                startActivity(new Intent(Intent.ACTION_DIAL, Uri.fromParts("tel", target, null)));
            } catch (Exception e) {
                bridge.showError(getString(R.string.system_dialer_unavailable));
            }
        });
        ThemeTokens.addWeighted(actions, sysBtn, 8);
        content.addView(actions);

        // Unified Call History Card
        LinearLayout recentsCard = ThemeTokens.surfaceCard(c);
        LinearLayout recHdr = ThemeTokens.horizontalRow(c, 0, 4);
        recHdr.addView(ThemeTokens.sectionTitle(c, R.string.recent_calls_section), new LinearLayout.LayoutParams(0, -2, 1));
        MaterialButton viewAllBtn = ThemeTokens.chip(c, 0, getString(R.string.view_all_calls),
            ThemeTokens.tonalTealText(c), ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c),
            () -> bridge.openRemoteCallHistoryDialog());
        recHdr.addView(viewAllBtn);
        recentsCard.addView(recHdr);

        recentCallsStatus = ThemeTokens.text(c, "", 12.5f);
        recentCallsStatus.setTextColor(ThemeTokens.textSecondary(c));
        recentsCard.addView(recentCallsStatus);

        recentCallsBox = new LinearLayout(c);
        recentCallsBox.setOrientation(LinearLayout.VERTICAL);
        recentsCard.addView(recentCallsBox);
        content.addView(recentsCard);
    }

    private void buildDialPadGrid(Context c, LinearLayout host) {
        GridLayout grid = new GridLayout(c);
        grid.setColumnCount(3);
        for (String[] entry : DIAL_KEYS) {
            String digit = entry[0];
            String sub = entry[1];
            MaterialButton key = ThemeTokens.outlinedButton(c, digit);
            key.setContentDescription(digit);
            key.setStrokeWidth(0);
            key.setCornerRadius(ThemeTokens.dp(c, 14));
            key.setBackgroundTintList(ColorStateList.valueOf(ThemeTokens.tonalSlateBg(c)));
            key.setTextColor(ThemeTokens.textPrimary(c));
            if ("0".equals(digit)) {
                SpannableString label = new SpannableString("0 +");
                label.setSpan(new RelativeSizeSpan(0.62f), 2, 3, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                label.setSpan(new ForegroundColorSpan(ThemeTokens.primary(c)), 2, 3, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                key.setTextSize(20f);
                key.setText(label);
                key.setContentDescription(getString(R.string.international_plus));
                key.setTooltipText(getString(R.string.international_plus));
                key.setOnLongClickListener(v -> {
                    if (numberInput != null) {
                        int s = Math.max(0, numberInput.getSelectionStart());
                        int e = Math.max(0, numberInput.getSelectionEnd());
                        numberInput.getText().replace(Math.min(s, e), Math.max(s, e), "+");
                    }
                    return true;
                });
            } else if (!sub.isEmpty()) {
                SpannableString label = new SpannableString(digit + "  " + sub);
                label.setSpan(new RelativeSizeSpan(0.46f), digit.length() + 2, label.length(), Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                label.setSpan(new ForegroundColorSpan(ThemeTokens.textSecondary(c)), digit.length() + 2, label.length(), Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                key.setTextSize(20f);
                key.setText(label);
            } else {
                key.setTextSize(20f);
            }
            key.setSingleLine(true);
            key.setPadding(ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 2), ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 2));
            GridLayout.LayoutParams lp = new GridLayout.LayoutParams();
            lp.width = 0;
            lp.height = ThemeTokens.dp(c, 48);
            lp.columnSpec = GridLayout.spec(GridLayout.UNDEFINED, 1f);
            lp.setMargins(ThemeTokens.dp(c, 3), ThemeTokens.dp(c, 3), ThemeTokens.dp(c, 3), ThemeTokens.dp(c, 3));
            key.setLayoutParams(lp);
            key.setOnClickListener(v -> {
                if (numberInput != null) {
                    int start = Math.max(0, numberInput.getSelectionStart());
                    numberInput.getText().insert(start, digit);
                }
            });
            grid.addView(key);
        }
        host.addView(grid, new LinearLayout.LayoutParams(-1, -2));
    }

    private void onDialClicked() {
        if (bridge == null || lineSelector == null || getContext() == null) return;
        Context c = getContext();
        if (lineSelector.isSelectionInvalidated()) {
            bridge.showError(getString(R.string.guide_line_changed_reselect));
            return;
        }
        String target = numberInput == null ? "" : numberInput.getText().toString();
        JSONObject line = lineSelector.selectedLine();
        if (line == null || !line.optBoolean("enabled")) {
            bridge.showError(getString(R.string.line_unavailable));
            return;
        }
        String lineSummary = UiLabels.readableLineSummary(c, line);
        CountryDialHelper.CrossCountryResult cc = CountryDialHelper.checkCrossCountryDial(enrichLineForCountry(line), target);
        String targetDisplay = !cc.normalizedTarget.isEmpty() ? cc.normalizedTarget : target.trim();
        String ccConfirmWarn = cc.crossCountry
            ? ("\n\n" + getString(R.string.cross_country_dial_confirm_warning,
                CountryDialHelper.countryDisplayLabel(c, cc.lineCountry),
                CountryDialHelper.countryDisplayLabel(c, cc.targetCountry)))
            : "";
        if (line.optBoolean("is_local")) {
            if (!bridge.hasMicrophonePermission()) {
                bridge.requestMicrophonePermission();
                bridge.showError(getString(R.string.microphone_permission_needed));
                return;
            }
            LocalVowifiController lv = bridge.localVowifi();
            if (lv == null) return;
            final String lineId = line.optString("id");
            final String expectedReaderKey = lineId.startsWith("local:") ? lineId.substring("local:".length()) : "";
            final String rawCardId = line.optString("card_id").trim();
            final String expectedCardId = rawCardId.equals(expectedReaderKey) ? "" : rawCardId;
            final String expectedSessionToken = line.optString("local_session_token").trim();
            bridge.showConfirm(getString(R.string.call_confirm) + ccConfirmWarn + "\n\n" + lineSummary + "\n" + targetDisplay,
                () -> bridge.ioExecutor().execute(() -> {
                    try {
                        lv.dialForCard(expectedReaderKey, expectedCardId, expectedSessionToken, target);
                    } catch (Exception e) {
                        android.app.Activity act = getActivity();
                        if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                    }
                }));
            return;
        }

        if (!UiLabels.canDialOutbound(line)) {
            bridge.showError(getString(R.string.capability_dial_not_granted));
            return;
        }
        String mode = lineSelector.selectedMode();
        bridge.showConfirm(getString(R.string.call_confirm) + ccConfirmWarn + "\n\n" + lineSummary
                + " · " + UiLabels.transport(c, mode) + "\n" + targetDisplay,
            () -> bridge.startRemoteCall(line, mode, target, null));
    }

    private void bindDynamicValues() {
        if (bridge == null || getContext() == null) return;
        Context c = getContext();
        if (bridge.hasActiveRemoteCall()) {
            if (remoteCallBadge != null) {
                String summary = bridge.hasActiveRemoteAudio()
                    ? getString(R.string.state_active) : bridge.activeRemoteCallSummary();
                remoteCallBadge.setBadge(getString(R.string.remote_tag) + " · " + summary, StatusBadgeView.Tone.OK);
            }
            if (callAudioDetails != null) {
                String audioDesc = bridge.activeRemoteCallAudioDescription();
                callAudioDetails.setText(audioDesc);
                callAudioDetails.setTextColor(ThemeTokens.adaptiveStatusColor(c, bridge.activeRemoteCallAudioColor()));
                callAudioDetails.setVisibility(audioDesc.isEmpty() ? View.GONE : View.VISIBLE);
            }
            MaterialButton mute = binding.getRoot().findViewById(R.id.call_mute);
            MaterialButton spk = binding.getRoot().findViewById(R.id.call_speaker);
            View dtmf = binding.getRoot().findViewById(R.id.call_dtmf);
            if (mute != null) {
                boolean checked = bridge.isRemoteAudioMuted();
                mute.setChecked(checked);
                mute.setText(checked ? R.string.unmute : R.string.mute);
                mute.setIconResource(checked ? R.drawable.ic_mdd_mic_off : R.drawable.ic_mdd_mic);
            }
            if (spk != null) {
                boolean checked = bridge.isRemoteAudioSpeaker();
                spk.setChecked(checked);
                spk.setIconResource(checked ? R.drawable.ic_mdd_volume_up : R.drawable.ic_mdd_hearing);
            }
            if (dtmf != null) dtmf.setEnabled(bridge.canSendRemoteDtmf());
            return;
        }

        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (lvState != null && lvState.activeCall != null) {
            boolean remoteHosted = lvState.activeCall.isRemoteCoreHosted();
            if (callAudioDetails != null) {
                callAudioDetails.setText(remoteHosted
                    ? getString(R.string.hosted_line_badge_generic)
                    : audioRouteLabel(lvState.audioRoute, lvState.audioMuted));
            }
            MaterialButton mute = binding.getRoot().findViewById(R.id.call_mute);
            MaterialButton spk = binding.getRoot().findViewById(R.id.call_speaker);
            if (mute != null) {
                mute.setText(lvState.audioMuted ? R.string.unmute : R.string.mute);
                mute.setIconResource(lvState.audioMuted ? R.drawable.ic_mdd_mic_off : R.drawable.ic_mdd_mic);
            }
            if (spk != null) {
                spk.setText(audioRouteName(lvState.audioRoute));
                spk.setIconResource(lvState.audioRoute == LocalAudioBridge.AudioRoute.BLUETOOTH
                    ? R.drawable.ic_mdd_bluetooth
                    : lvState.audioRoute == LocalAudioBridge.AudioRoute.SPEAKER
                        ? R.drawable.ic_mdd_volume_up : R.drawable.ic_mdd_hearing);
            }
            return;
        }

        if (lineSelector != null) lineSelector.updateSelection(c);
        updateCrossCountryAlert(c);
        updateLocalControlCard(c, lv, lvState);
        updateRecentCalls(c, lvState);
    }

    private JSONObject enrichLineForCountry(JSONObject line) {
        if (line == null || bridge == null || !line.optBoolean("is_local")) return line;
        if (!line.optString("mcc").trim().isEmpty() || !line.optString("mcc_mnc").trim().isEmpty()) {
            return line;
        }
        LocalVowifiController lv = bridge.localVowifi();
        if (lv == null) return line;
        String id = line.optString("id");
        String readerKey = id.startsWith("local:") ? id.substring("local:".length()) : "";
        LocalVowifiController.SimIdentity sim = readerKey.isEmpty() ? null : lv.simForReader(readerKey);
        if (sim == null && lv.state() != null && readerKey.equals(lv.state().readerKey)) {
            sim = lv.state().simIdentity;
        }
        if (sim == null) return line;
        try {
            JSONObject copy = new JSONObject(line.toString());
            if (!sim.mcc.isEmpty()) copy.put("mcc", sim.mcc);
            if (!sim.mnc.isEmpty() && !sim.mcc.isEmpty()) copy.put("mcc_mnc", sim.mcc + "-" + sim.mnc);
            if (!sim.msisdn.isEmpty() && copy.optString("msisdn").isEmpty()) copy.put("msisdn", sim.msisdn);
            if (!sim.iccid.isEmpty() && copy.optString("iccid").isEmpty()) copy.put("iccid", sim.iccid);
            return copy;
        } catch (org.json.JSONException ignored) {
            return line;
        }
    }

    private void updateCrossCountryAlert(Context c) {
        if (crossCountryBanner == null || crossCountryText == null || lineSelector == null) return;
        JSONObject line = lineSelector.selectedLine();
        String target = numberInput == null ? "" : numberInput.getText().toString();
        CountryDialHelper.CrossCountryResult cc = CountryDialHelper.checkCrossCountryDial(enrichLineForCountry(line), target);
        if (!cc.crossCountry) {
            crossCountryBanner.setVisibility(View.GONE);
            return;
        }
        crossCountryText.setText(getString(R.string.cross_country_dial_inline,
            CountryDialHelper.countryDisplayLabel(c, cc.lineCountry),
            CountryDialHelper.countryDisplayLabel(c, cc.targetCountry)));
        crossCountryBanner.setVisibility(View.VISIBLE);
    }

    private List<InfoPopoverHelper.SpecItem> buildLocalControlSpecs(Context c) {
        List<InfoPopoverHelper.SpecItem> out = new ArrayList<>();
        if (bridge == null) return out;
        UsbReaderArbiter.ReaderSnapshot localReader = LineRouteSelectorHelper.activeLocalReader(bridge);
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (localReader != null) {
            InfoPopoverHelper.addIfPresent(out, getString(R.string.info_usb_path), localReader.readerKey);
        }
        if (lv != null && localReader != null) {
            LocalVowifiController.SimIdentity obs = lv.simForReader(localReader.readerKey);
            String iccid = (obs != null && !obs.iccid.isEmpty()) ? obs.iccid
                : (lvState != null && lvState.simIdentity != null ? lvState.simIdentity.iccid : "");
            InfoPopoverHelper.addIfPresent(out, getString(R.string.info_iccid), iccid);
            if (obs != null && (!obs.mcc.isEmpty() || !obs.mnc.isEmpty())) {
                InfoPopoverHelper.addIfPresent(out, getString(R.string.info_mcc_mnc), obs.mcc + "-" + obs.mnc);
            }
        }
        if (lvState != null) {
            InfoPopoverHelper.addIfPresent(out, getString(R.string.info_local_ip), lvState.localIp);
            InfoPopoverHelper.addIfPresent(out, getString(R.string.info_proxy_egress),
                lvState.activeProxyName.isEmpty() ? getString(R.string.local_proxy_direct_tag) : lvState.activeProxyName);
        }
        return out;
    }

    private void updateLocalControlCard(Context c, LocalVowifiController lv, LocalVowifiController.State lvState) {
        if (localControlCard == null || bridge.arbiter() == null) return;
        UsbReaderArbiter.ReaderSnapshot localReader = LineRouteSelectorHelper.activeLocalReader(bridge);
        if (localReader == null || lv == null || lvState == null) {
            localControlCard.setVisibility(View.GONE);
            return;
        }
        localControlCard.setVisibility(View.VISIBLE);
        CardLifecycleGuide.GuideModel guide = CardLifecycleGuide.deriveForReader(
            CardLifecycleGuideView.buildInput(bridge, localReader.readerKey, localReader.label, localReader, true),
            CardLifecycleGuideView.isZh(c));
        if (localStageBadge != null) {
            StatusBadgeView.Tone tone;
            switch (guide.tone) {
                case OK: tone = StatusBadgeView.Tone.OK; break;
                case WARN: tone = StatusBadgeView.Tone.WARNING; break;
                case ERR: tone = StatusBadgeView.Tone.ERROR; break;
                case BUSY:
                case INFO: tone = StatusBadgeView.Tone.INFO; break;
                default: tone = StatusBadgeView.Tone.NEUTRAL; break;
            }
            localStageBadge.setBadge(guide.pillLabel, tone);
        }
        if (localFailureHint != null) {
            if (guide.diagnosis != null) {
                String hint = guide.diagnosis.layerLabel + ": "
                    + (!guide.diagnosis.suggestion.isEmpty() ? guide.diagnosis.suggestion : guide.diagnosis.detail);
                localFailureHint.setText(hint);
                localFailureHint.setTextColor(guide.diagnosis.tone == CardLifecycleGuide.Tone.ERR
                    ? ThemeTokens.error(c) : ThemeTokens.warning(c));
                localFailureHint.setVisibility(View.VISIBLE);
            } else {
                localFailureHint.setVisibility(View.GONE);
            }
        }
        if (localEgressBadge != null) {
            String proxyTag = "";
            if (!lvState.activeProxyName.isEmpty()) {
                proxyTag = getString(R.string.local_proxy_active_tag, lvState.activeProxyName);
            } else if (lv.proxyPool() != null) {
                try {
                    LocalVowifiController.SimIdentity obsSim = lv.simForReader(localReader.readerKey);
                    String cardId = !obsSim.iccid.isEmpty() ? obsSim.iccid : lvState.simIdentity.iccid;
                    LocalProxyPoolStore.ResolvedRoute r = lv.proxyPool().resolveForCard(cardId, "");
                    proxyTag = r.isDirect()
                        ? getString(R.string.local_proxy_direct_tag)
                        : getString(R.string.local_proxy_active_tag, r.profile.name);
                } catch (Exception ignored) {
                    proxyTag = getString(R.string.local_proxy_direct_tag);
                }
            }
            localEgressBadge.setBadge(proxyTag.isEmpty() ? getString(R.string.local_proxy_direct_tag) : proxyTag,
                proxyTag.contains(":") ? StatusBadgeView.Tone.INFO : StatusBadgeView.Tone.NEUTRAL);
        }
        Runnable stopLocalSafe = () -> bridge.ioExecutor().execute(() -> {
            try {
                lv.unregisterChecked();
            } catch (Exception ex) {
                android.app.Activity act = getActivity();
                if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
            }
        });
        if (lvState.imsRegistered) {
            localStatusText.setText(getString(R.string.local_vowifi_registered, lvState.localIp));
            localStatusText.setTextColor(ThemeTokens.ok(c));
            localRegButton.setText(R.string.local_vowifi_unregister);
            localRegButton.setEnabled(true);
            localRegButton.setOnClickListener(v -> stopLocalSafe.run());
            if (localStopButton != null) localStopButton.setVisibility(View.GONE);
        } else if (lvState.registrationState == LocalVowifiController.RegistrationState.REGISTERING) {
            String regText = lvState.reconnectAttempt > 0
                ? getString(R.string.local_vowifi_reconnecting_attempt, lvState.reconnectAttempt)
                : getString(R.string.local_vowifi_registering);
            localStatusText.setText(regText);
            localStatusText.setTextColor(ThemeTokens.warning(c));
            localRegButton.setText(regText);
            localRegButton.setEnabled(false);
            if (localStopButton != null) {
                localStopButton.setVisibility(View.VISIBLE);
                localStopButton.setOnClickListener(v -> stopLocalSafe.run());
            }
        } else if (lvState.reconnecting && lvState.nextRetryAtMs > 0) {
            long remainSec = Math.max(1L, (lvState.nextRetryAtMs - System.currentTimeMillis() + 999L) / 1000L);
            String errPart = lvState.failureDetail.isEmpty() ? lvState.statusCode : lvState.failureDetail;
            localStatusText.setText(getString(R.string.local_vowifi_reconnecting_wait,
                Math.max(1, lvState.reconnectAttempt), remainSec, errPart));
            localStatusText.setTextColor(ThemeTokens.warning(c));
            localRegButton.setText(R.string.local_vowifi_retry_now);
            localRegButton.setEnabled(true);
            localRegButton.setOnClickListener(v -> lv.retryNow());
            if (localStopButton != null) {
                localStopButton.setVisibility(View.VISIBLE);
                localStopButton.setOnClickListener(v -> stopLocalSafe.run());
            }
        } else if (lvState.policyStorageUnrecoverable) {
            localStatusText.setText(R.string.guide_policy_storage_unrecoverable_msg);
            localStatusText.setTextColor(ThemeTokens.error(c));
            localRegButton.setText(R.string.guide_policy_storage_unrecoverable_btn);
            localRegButton.setEnabled(false);
            localRegButton.setOnClickListener(null);
            if (localStopButton != null) localStopButton.setVisibility(View.GONE);
        } else {
            localStatusText.setText(lvState.failureDetail.isEmpty()
                ? getString(R.string.local_vowifi_stopped)
                : getString(R.string.local_vowifi_failed, lvState.failureDetail));
            localStatusText.setTextColor(lvState.failureDetail.isEmpty() ? ThemeTokens.textSecondary(c) : ThemeTokens.error(c));
            localRegButton.setText(R.string.local_vowifi_register);
            localRegButton.setEnabled(true);
            final String targetKey = localReader.readerKey;
            LocalVowifiController.SimIdentity obsTarget = lv.simForReader(targetKey);
            final String resolvedCard = (obsTarget != null && !obsTarget.iccid.isEmpty())
                ? obsTarget.iccid
                : (targetKey.equals(lvState.readerKey) && lvState.simIdentity != null ? lvState.simIdentity.iccid : "");
            final boolean needsRecovery = lvState.isPermanentFailureFor(resolvedCard, targetKey)
                || lvState.isCarrierPolicyUnknownFor(resolvedCard, targetKey);
            localRegButton.setOnClickListener(v -> {
                if (needsRecovery) {
                    LocalVowifiController.SimIdentity obs = lv.simForReader(targetKey);
                    String cardId = (obs != null && !obs.iccid.isEmpty()) ? obs.iccid : resolvedCard;
                    String cleanCard = cardId == null ? "" : cardId.trim();
                    if (cleanCard.isEmpty()) {
                        bridge.showError(getString(R.string.guide_waiting_iccid_for_binding));
                        return;
                    }
                    bridge.showConfirm(
                        getString(R.string.guide_permanent_recover_confirm, UiLabels.middleIccid(cleanCard)),
                        () -> bridge.ioExecutor().execute(() -> {
                            try {
                                lv.acknowledgePermanentFailureAndRegister(targetKey, cleanCard);
                            } catch (Exception e) {
                                LocalVowifiController.State cur = lv.state();
                                if (cur != null && cur.reconnecting && !cur.permanentFailure && cur.nextRetryAtMs > 0) {
                                    return;
                                }
                                android.app.Activity act = getActivity();
                                if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                            }
                        }));
                    return;
                }
                bridge.ioExecutor().execute(() -> {
                    try {
                        lv.register(targetKey, null);
                    } catch (Exception e) {
                        LocalVowifiController.State cur = lv.state();
                        if (cur != null && cur.reconnecting && !cur.permanentFailure && cur.nextRetryAtMs > 0) {
                            return;
                        }
                        android.app.Activity act = getActivity();
                        if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                    }
                });
            });
            if (localStopButton != null) localStopButton.setVisibility(View.GONE);
        }
    }

    private void updateRecentCalls(Context c, LocalVowifiController.State lvState) {
        if (recentCallsBox == null || recentCallsStatus == null) return;
        if (bridge.isOnline() && (!recentCallsLoaded || recentCallsEpoch != bridge.accountEpoch())) {
            recentCallsLoaded = true;
            recentCallsEpoch = bridge.accountEpoch();
            recentCallsStatus.setText(R.string.reading_history);
            recentCallsStatus.setVisibility(View.VISIBLE);
            bridge.loadRemoteCallHistory(calls -> {
                if (!isAdded()) return;
                cachedRemoteCalls = calls;
                if (getContext() != null && recentCallsBox != null) {
                    renderUnifiedHistory(getContext(), lvState);
                }
            }, err -> {
                if (!isAdded()) return;
                if (recentCallsStatus != null) {
                    recentCallsStatus.setText(err);
                    recentCallsStatus.setVisibility(View.VISIBLE);
                }
            });
        }
        renderUnifiedHistory(c, lvState);
    }

    private void renderUnifiedHistory(Context c, LocalVowifiController.State lvState) {
        if (recentCallsBox == null || recentCallsStatus == null) return;
        recentCallsBox.removeAllViews();
        final class UnifiedCallEntry {
            final long timestampMs;
            final View view;
            UnifiedCallEntry(long timestampMs, View view) {
                this.timestampMs = timestampMs;
                this.view = view;
            }
        }
        List<UnifiedCallEntry> entries = new ArrayList<>();
        if (lvState != null) {
            for (LocalVowifiController.LocalCallRecord rec : lvState.callHistory) {
                entries.add(new UnifiedCallEntry(
                    rec.startedAtMs,
                    buildHistoryRow(c, rec.peer, rec.direction, rec.status,
                        DateFormat.getTimeInstance(DateFormat.SHORT).format(new Date(rec.startedAtMs)),
                        getString(R.string.local_tag) + " · VoWiFi")));
            }
        }
        for (int i = 0; i < cachedRemoteCalls.length(); i++) {
            JSONObject call = cachedRemoteCalls.optJSONObject(i);
            if (call == null) continue;
            String startedAt = call.optString("started_at");
            entries.add(new UnifiedCallEntry(
                UiLabels.parseTimestampMs(startedAt),
                buildHistoryRow(c,
                    call.optString("peer"),
                    call.optString("direction"),
                    call.optString("status"),
                    startedAt,
                    getString(R.string.remote_tag) + " · " + UiLabels.transport(c, call.optString("transport")))));
        }
        entries.sort((a, b) -> Long.compare(b.timestampMs, a.timestampMs));
        int count = Math.min(8, entries.size());
        for (int i = 0; i < count; i++) {
            recentCallsBox.addView(entries.get(i).view);
        }

        if (count == 0) {
            recentCallsStatus.setText(bridge.isOnline() ? R.string.no_call_history : R.string.connect_first);
            recentCallsStatus.setVisibility(View.VISIBLE);
        } else {
            recentCallsStatus.setVisibility(View.GONE);
        }
    }

    private View buildHistoryRow(Context c, String peer, String direction, String status, String timeStr, String routeTag) {
        LinearLayout row = new LinearLayout(c);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);
        row.setPadding(ThemeTokens.dp(c, 4), ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 4), ThemeTokens.dp(c, 8));

        boolean missed = "missed".equals(status) || "failed".equals(status) || "interrupted".equals(status);
        int iconRes = missed ? R.drawable.ic_mdd_call_missed
            : "in".equals(direction) ? R.drawable.ic_mdd_call_received : R.drawable.ic_mdd_call_made;
        int tone = ThemeTokens.adaptiveStatusColor(c, UiLabels.callColor(status));

        ImageView dirIcon = new ImageView(c);
        dirIcon.setImageResource(iconRes);
        dirIcon.setPadding(ThemeTokens.dp(c, 7), ThemeTokens.dp(c, 7), ThemeTokens.dp(c, 7), ThemeTokens.dp(c, 7));
        dirIcon.setImageTintList(ColorStateList.valueOf(tone));
        dirIcon.setBackground(ThemeTokens.rounded(c, ThemeTokens.tonalSlateBg(c), ThemeTokens.strokeCard(c), 999, 1));
        LinearLayout.LayoutParams ilp = new LinearLayout.LayoutParams(ThemeTokens.dp(c, 34), ThemeTokens.dp(c, 34));
        ilp.setMarginEnd(ThemeTokens.dp(c, 10));
        row.addView(dirIcon, ilp);

        LinearLayout mid = new LinearLayout(c);
        mid.setOrientation(LinearLayout.VERTICAL);
        TextView peerTv = ThemeTokens.text(c, peer.isEmpty() ? getString(R.string.number_unavailable) : peer, 14.5f);
        peerTv.setTypeface(null, Typeface.BOLD);
        peerTv.setSingleLine(true);
        peerTv.setEllipsize(TextUtils.TruncateAt.END);
        mid.addView(peerTv);

        TextView sub = ThemeTokens.text(c, routeTag + " · " + UiLabels.callState(c, status) + " · " + timeStr, 11.5f);
        sub.setTextColor("missed".equals(status) ? ThemeTokens.error(c) : ThemeTokens.textSecondary(c));
        if ("missed".equals(status)) sub.setTypeface(null, Typeface.BOLD);
        sub.setSingleLine(true);
        sub.setEllipsize(TextUtils.TruncateAt.END);
        mid.addView(sub);
        row.addView(mid, new LinearLayout.LayoutParams(0, -2, 1));

        if (!peer.isEmpty()) {
            ImageButton fillBtn = ThemeTokens.toolButton(c, R.drawable.ic_mdd_call, getString(R.string.fill_number_action), () -> {
                if (numberInput != null) {
                    numberInput.setText(peer);
                    numberInput.setSelection(peer.length());
                    Toast.makeText(c, R.string.number_filled_toast, Toast.LENGTH_SHORT).show();
                }
            });
            row.addView(fillBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 40), ThemeTokens.dp(c, 40)));
        }
        return row;
    }

    private void updateLocalCallTimer() {
        if (localTimerView == null || bridge == null || bridge.localVowifi() == null) return;
        LocalVowifiController.ActiveCall call = bridge.localVowifi().state().activeCall;
        if (call == null) return;
        long secs = Math.max(0L, (System.currentTimeMillis() - call.startedAtMs) / 1000L);
        localTimerView.setText(String.format(Locale.ROOT, "%02d:%02d", secs / 60L, secs % 60L));
    }

    private void openLocalDtmfDialog(Context c, LocalVowifiController lv) {
        DtmfKeypadDialog.Handle[] handle = new DtmfKeypadDialog.Handle[1];
        handle[0] = DtmfKeypadDialog.show(c, digit -> bridge.ioExecutor().execute(() -> {
            try {
                lv.sendDtmf(digit);
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (isAdded() && handle[0] != null) {
                            handle[0].setStatus(getString(R.string.dtmf_accepted, digit), ThemeTokens.ok(c), true);
                        }
                    });
                }
            } catch (Exception e) {
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (isAdded() && handle[0] != null) {
                            handle[0].setStatus(getString(R.string.dtmf_failed, digit, e.getMessage()), ThemeTokens.error(c), true);
                        }
                    });
                }
            }
        }), null);
        handle[0].setStatus("", ThemeTokens.neutral(c), false);
    }

    private String audioRouteName(LocalAudioBridge.AudioRoute route) {
        if (route == LocalAudioBridge.AudioRoute.SPEAKER) return getString(R.string.audio_route_speaker);
        if (route == LocalAudioBridge.AudioRoute.BLUETOOTH) return getString(R.string.audio_route_bluetooth);
        return getString(R.string.audio_route_earpiece);
    }

    private String audioRouteLabel(LocalAudioBridge.AudioRoute route, boolean muted) {
        return audioRouteName(route) + " · " + getString(muted ? R.string.audio_muted : R.string.audio_unmuted);
    }
}
