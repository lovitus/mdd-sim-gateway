package com.lovitus.mddagent.ui.dialer;

import android.app.AlertDialog;
import android.content.Context;
import android.content.Intent;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.net.Uri;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.text.InputType;
import android.text.SpannableString;
import android.text.Spanned;
import android.text.TextUtils;
import android.text.style.ForegroundColorSpan;
import android.text.style.RelativeSizeSpan;
import android.view.Gravity;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.view.inputmethod.EditorInfo;
import android.widget.AdapterView;
import android.widget.ArrayAdapter;
import android.widget.EditText;
import android.widget.GridLayout;
import android.widget.ImageButton;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.Spinner;
import android.widget.TextView;
import android.widget.Toast;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.databinding.FragmentCallsBinding;
import com.lovitus.mddagent.local.LocalAudioBridge;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.StatusBadgeView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONException;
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

    private Spinner lineChoice;
    private MaterialButtonToggleGroup routeChoice;
    private TextView capabilityView;
    private TextView directoryStatusView;
    private EditText numberInput;
    private TextView callAudioDetails;
    private TextView localTimerView;
    private LinearLayout recentCallsBox;
    private TextView recentCallsStatus;
    private LinearLayout localControlCard;
    private TextView localStatusText;
    private MaterialButton localRegButton;

    private JSONArray selectionSnapshot = new JSONArray();
    private final ArrayList<String> renderedLabels = new ArrayList<>();
    private String builtModeKey = "";
    private boolean recentCallsLoaded;
    private long recentCallsEpoch = -1;
    private JSONArray cachedRemoteCalls = new JSONArray();

    private final Handler timerHandler = new Handler(Looper.getMainLooper());
    private final Runnable timerTick = new Runnable() {
        @Override
        public void run() {
            updateLocalCallTimer();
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
        lineChoice = null;
        routeChoice = null;
        capabilityView = null;
        directoryStatusView = null;
        numberInput = null;
        callAudioDetails = null;
        localTimerView = null;
        recentCallsBox = null;
        recentCallsStatus = null;
        localControlCard = null;
        localStatusText = null;
        localRegButton = null;
    }

    public void captureDraft() {
        if (bridge == null) return;
        if (numberInput != null) bridge.setDraftNumber(numberInput.getText().toString());
        if (routeChoice != null) {
            bridge.setSelectedRoute(routeChoice.getCheckedButtonId() == R.id.route_cellular ? 1 : 0);
        }
        if (lineChoice != null) {
            JSONObject row = selectionSnapshot.optJSONObject(lineChoice.getSelectedItemPosition());
            if (row != null) {
                bridge.setSelectedLine(row.optString("id"), row.optString("card_id"));
            }
        }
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
        lineChoice = null;
        routeChoice = null;
        capabilityView = null;
        directoryStatusView = null;
        numberInput = null;
        callAudioDetails = null;
        localTimerView = null;
        recentCallsBox = null;
        recentCallsStatus = null;
        localControlCard = null;
        localStatusText = null;
        localRegButton = null;
        recentCallsLoaded = false;

        builtModeKey = computeModeKey();

        // Case 1: Active Remote Call
        if (bridge.hasActiveRemoteCall()) {
            buildActiveRemoteCall(c, content, primaryBar);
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

    private void buildActiveRemoteCall(Context c, LinearLayout content, LinearLayout primaryBar) {
        if (primaryBar != null) {
            MaterialButton hangupBtn = ThemeTokens.dangerButton(c, getString(R.string.hangup), 0);
            hangupBtn.setId(R.id.call_hangup);
            hangupBtn.setBackgroundTintList(ColorStateList.valueOf(ThemeTokens.hangupBg(c)));
            hangupBtn.setTextColor(0xFFFFFFFF);
            hangupBtn.setStrokeWidth(0);
            hangupBtn.setOnClickListener(v -> bridge.hangupRemoteCall());
            primaryBar.addView(hangupBtn);
            primaryBar.setVisibility(View.VISIBLE);
        }

        LinearLayout activeCard = ThemeTokens.card(c, ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c), 16, 16, 12);
        StatusBadgeView badge = new StatusBadgeView(c);
        badge.setBadge(getString(R.string.remote_tag) + " · " + bridge.activeRemoteCallSummary(), StatusBadgeView.Tone.OK);
        activeCard.addView(badge, new LinearLayout.LayoutParams(-2, -2));

        TextView identity = ThemeTokens.text(c, bridge.activeRemoteCallIdentity(), 15f);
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
            hangupBtn.setOnClickListener(v -> bridge.ioExecutor().execute(() -> {
                try {
                    lv.hangup();
                } catch (Exception e) {
                    android.app.Activity act = getActivity();
                    if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                }
            }));
            primaryBar.addView(hangupBtn);
            primaryBar.setVisibility(View.VISIBLE);
        }

        LinearLayout activeCard = ThemeTokens.card(c, ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c), 16, 16, 12);
        StatusBadgeView badge = new StatusBadgeView(c);
        badge.setBadge(getString(R.string.local_vowifi_label) + " · " + call.phase, StatusBadgeView.Tone.OK);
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

        callAudioDetails = ThemeTokens.text(c, audioRouteLabel(lvState.audioRoute, lvState.audioMuted), 13f);
        callAudioDetails.setId(R.id.call_audio_state);
        callAudioDetails.setTextColor(ThemeTokens.textSecondary(c));
        activeCard.addView(callAudioDetails);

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
        LinearLayout selCard = ThemeTokens.surfaceCard(c);
        LinearLayout hdr = ThemeTokens.horizontalRow(c, 0, 4);
        TextView hdrTitle = ThemeTokens.text(c, getString(R.string.active_line_header) + " · " + getString(R.string.switch_line_hint), 12.5f);
        hdrTitle.setTypeface(null, Typeface.BOLD);
        hdrTitle.setTextColor(ThemeTokens.textSecondary(c));
        hdr.addView(hdrTitle, new LinearLayout.LayoutParams(0, -2, 1));
        ImageButton dirBtn = ThemeTokens.toolButton(c, R.drawable.ic_mdd_search, getString(R.string.search_lines),
            () -> bridge.openAllLinesDirectoryDialog(false, chosen -> {
                captureDraft();
                bridge.setSelectedLine(chosen.optString("id"), chosen.optString("card_id"));
                refreshState();
            }));
        hdr.addView(dirBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 40), ThemeTokens.dp(c, 40)));
        selCard.addView(hdr);

        lineChoice = bridge.createRichLineSpinner(() -> {
            if (selectionSnapshot.length() == 0) {
                bridge.openAllLinesDirectoryDialog(false, chosen -> {
                    captureDraft();
                    bridge.setSelectedLine(chosen.optString("id"), chosen.optString("card_id"));
                    refreshState();
                });
                return;
            }
            bridge.openLinePickerSheet(selectionSnapshot, lineChoice.getSelectedItemPosition(), false, idx -> {
                if (lineChoice != null) lineChoice.setSelection(idx);
                updateCapability();
            });
        });
        lineChoice.setId(R.id.line_selector);
        selCard.addView(lineChoice, new LinearLayout.LayoutParams(-1, -2));

        routeChoice = new MaterialButtonToggleGroup(c);
        routeChoice.setId(R.id.route_selector);
        routeChoice.setSingleSelection(true);
        routeChoice.setSelectionRequired(true);
        for (int i = 0; i < 2; i++) {
            MaterialButton b = ThemeTokens.outlinedButton(c, i == 0 ? "VoWiFi" : getString(R.string.cellular));
            b.setId(i == 0 ? R.id.route_vowifi : R.id.route_cellular);
            b.setCheckable(true);
            b.setMinHeight(ThemeTokens.dp(c, 48));
            b.setMinimumHeight(ThemeTokens.dp(c, 48));
            b.setBackgroundTintList(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
            b.setTextColor(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
            routeChoice.addView(b, new LinearLayout.LayoutParams(0, -2, 1));
        }
        routeChoice.check(bridge.getSelectedRoute() == 1 ? R.id.route_cellular : R.id.route_vowifi);
        LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
        rlp.topMargin = ThemeTokens.dp(c, 8);
        selCard.addView(routeChoice, rlp);

        capabilityView = ThemeTokens.text(c, "", 12f);
        capabilityView.setPadding(ThemeTokens.dp(c, 2), ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 2), 0);
        selCard.addView(capabilityView);

        directoryStatusView = ThemeTokens.text(c, "", 12.5f);
        directoryStatusView.setId(R.id.directory_status);
        directoryStatusView.setVisibility(View.GONE);
        selCard.addView(directoryStatusView);
        content.addView(selCard);

        lineChoice.setOnItemSelectedListener(new AdapterView.OnItemSelectedListener() {
            @Override public void onItemSelected(AdapterView<?> parent, View view, int pos, long id) { updateCapability(); }
            @Override public void onNothingSelected(AdapterView<?> parent) { updateCapability(); }
        });
        routeChoice.addOnButtonCheckedListener((group, id, checked) -> {
            if (checked) {
                bridge.setSelectedRoute(id == R.id.route_cellular ? 1 : 0);
                updateCapability();
            }
        });

        // Local VoWiFi quick registration card (shown when a LOCAL_OWNED USB reader is attached)
        localControlCard = ThemeTokens.slateCard(c);
        localControlCard.setVisibility(View.GONE);
        localControlCard.addView(ThemeTokens.sectionTitle(c, R.string.local_vowifi_label));
        localStatusText = ThemeTokens.text(c, "", 13f);
        localControlCard.addView(localStatusText);
        localRegButton = ThemeTokens.tonalButton(c, getString(R.string.local_vowifi_register), 0);
        LinearLayout.LayoutParams lrlp = new LinearLayout.LayoutParams(-1, -2);
        lrlp.topMargin = ThemeTokens.dp(c, 8);
        localControlCard.addView(localRegButton, lrlp);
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
        entry.addView(numberInput, new LinearLayout.LayoutParams(0, -2, 1));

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
        if (bridge == null) return;
        String target = numberInput == null ? "" : numberInput.getText().toString();
        int idx = lineChoice == null ? -1 : lineChoice.getSelectedItemPosition();
        JSONObject line = selectionSnapshot.optJSONObject(idx);
        if (line == null || !line.optBoolean("enabled")) {
            bridge.showError(getString(R.string.line_unavailable));
            return;
        }
        if (line.optBoolean("is_local")) {
            if (!bridge.hasMicrophonePermission()) {
                bridge.requestMicrophonePermission();
                bridge.showError(getString(R.string.microphone_permission_needed));
                return;
            }
            LocalVowifiController lv = bridge.localVowifi();
            if (lv == null) return;
            bridge.showConfirm(getString(R.string.call_confirm) + "\n\n" + bridge.lineLabel(line) + "\n" + target,
                () -> bridge.ioExecutor().execute(() -> {
                    try {
                        lv.dial(target);
                    } catch (Exception e) {
                        android.app.Activity act = getActivity();
                        if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                    }
                }));
            return;
        }

        String mode = routeChoice != null && routeChoice.getCheckedButtonId() == R.id.route_cellular ? "cellular" : "vowifi";
        bridge.showConfirm(getString(R.string.call_confirm) + "\n\n" + bridge.lineLabel(line)
                + " · " + bridge.transportLabel(mode) + "\n" + target,
            () -> bridge.startRemoteCall(line, mode, target, null));
    }

    private void bindDynamicValues() {
        if (bridge == null || getContext() == null) return;
        Context c = getContext();
        if (bridge.hasActiveRemoteCall()) {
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
            if (callAudioDetails != null) {
                callAudioDetails.setText(audioRouteLabel(lvState.audioRoute, lvState.audioMuted));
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

        updateSelection();
        updateLocalControlCard(c, lv, lvState);
        updateRecentCalls(c, lvState);
    }

    private void updateLocalControlCard(Context c, LocalVowifiController lv, LocalVowifiController.State lvState) {
        if (localControlCard == null || bridge.arbiter() == null) return;
        UsbReaderArbiter.ReaderSnapshot localReader = firstLocalReader();
        if (localReader == null || lv == null || lvState == null) {
            localControlCard.setVisibility(View.GONE);
            return;
        }
        localControlCard.setVisibility(View.VISIBLE);
        if (lvState.imsRegistered) {
            localStatusText.setText(getString(R.string.local_vowifi_registered, lvState.localIp));
            localStatusText.setTextColor(ThemeTokens.ok(c));
            localRegButton.setText(R.string.local_vowifi_unregister);
            localRegButton.setEnabled(true);
            localRegButton.setOnClickListener(v -> bridge.ioExecutor().execute(lv::unregister));
        } else if (lvState.registrationState == LocalVowifiController.RegistrationState.REGISTERING) {
            localStatusText.setText(R.string.local_vowifi_registering);
            localStatusText.setTextColor(ThemeTokens.warning(c));
            localRegButton.setText(R.string.local_vowifi_registering);
            localRegButton.setEnabled(false);
        } else {
            localStatusText.setText(lvState.failureDetail.isEmpty()
                ? getString(R.string.local_vowifi_stopped)
                : getString(R.string.local_vowifi_failed, lvState.failureDetail));
            localStatusText.setTextColor(lvState.failureDetail.isEmpty() ? ThemeTokens.textSecondary(c) : ThemeTokens.error(c));
            localRegButton.setText(R.string.local_vowifi_register);
            localRegButton.setEnabled(true);
            localRegButton.setOnClickListener(v -> bridge.ioExecutor().execute(() -> {
                try {
                    lv.register(localReader.readerKey, null);
                } catch (Exception e) {
                    android.app.Activity act = getActivity();
                    if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                }
            }));
        }
    }

    private UsbReaderArbiter.ReaderSnapshot firstLocalReader() {
        if (bridge.arbiter() == null) return null;
        for (UsbReaderArbiter.ReaderSnapshot s : bridge.arbiter().snapshots()) {
            if (s.attached && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                return s;
            }
        }
        return null;
    }

    private void updateSelection() {
        if (lineChoice == null || bridge == null || getContext() == null) return;
        JSONObject prior = selectionSnapshot.optJSONObject(lineChoice.getSelectedItemPosition());
        String id = prior == null ? bridge.getSelectedLineId() : prior.optString("id");
        String card = prior == null ? bridge.getSelectedCardId() : prior.optString("card_id");

        JSONArray remote = bridge.linesArray();
        JSONArray next = new JSONArray();
        ArrayList<String> labels = new ArrayList<>();
        int selected = -1;
        boolean online = bridge.isOnline();

        for (int i = 0; i < remote.length(); i++) {
            JSONObject l = remote.optJSONObject(i);
            if (l == null) continue;
            if (l.optString("id").equals(id) && l.optString("card_id").equals(card)) selected = next.length();
            next.put(l);
            labels.add(bridge.lineLabel(l) + "\n"
                + getString(bridge.routeState(l, "vowifi", false, online)) + " / "
                + getString(bridge.routeState(l, "cellular", false, online)));
        }

        UsbReaderArbiter.ReaderSnapshot localReader = firstLocalReader();
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (localReader != null && lvState != null) {
            try {
                String localId = "local:" + localReader.readerKey;
                String localCard = lvState.simIdentity.iccid.isEmpty() ? localReader.readerKey : lvState.simIdentity.iccid;
                JSONObject ops = new JSONObject()
                    .put("vowifi_call", new JSONObject().put("ready", lvState.imsRegistered && lvState.voiceAvailable))
                    .put("cellular_call", new JSONObject().put("ready", false))
                    .put("vowifi_sms", new JSONObject().put("ready", lvState.imsRegistered && lvState.messagingAvailable))
                    .put("cellular_sms", new JSONObject().put("ready", false));
                JSONObject localLine = new JSONObject()
                    .put("id", localId)
                    .put("card_id", localCard)
                    .put("name", getString(R.string.local_vowifi_label))
                    .put("number", lvState.simIdentity.msisdn)
                    .put("enabled", true)
                    .put("is_local", true)
                    .put("operations", ops);
                if (localId.equals(id)) selected = next.length();
                next.put(localLine);
                labels.add(bridge.lineLabel(localLine) + "\n"
                    + getString(lvState.imsRegistered ? R.string.route_ready : R.string.route_offline));
            } catch (JSONException ignored) {
            }
        }

        if (labels.isEmpty()) labels.add(getString(R.string.no_lines));
        selectionSnapshot = next;
        if (!renderedLabels.equals(labels) || lineChoice.getAdapter() == null) {
            renderedLabels.clear();
            renderedLabels.addAll(labels);
            lineChoice.setAdapter(buildLineAdapter(labels, next, online));
        }
        int pos = Math.max(0, selected);
        if (lineChoice.getSelectedItemPosition() != pos) lineChoice.setSelection(pos);
        updateDirectoryStatus();
        updateCapability();
    }

    private ArrayAdapter<String> buildLineAdapter(ArrayList<String> labels, JSONArray rows, boolean online) {
        Context c = requireContext();
        return new ArrayAdapter<String>(c, android.R.layout.simple_spinner_item, android.R.id.text1, new ArrayList<>(labels)) {
            private View row(int pos, View reuse, boolean chevron) {
                JSONObject line = rows.optJSONObject(pos);
                if (line == null) {
                    TextView empty = ThemeTokens.text(c, getString(R.string.no_lines), 14f);
                    empty.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 10));
                    return empty;
                }
                boolean effectiveOnline = online || line.optBoolean("is_local");
                return bridge.createLineStatusRow(line, effectiveOnline, false, chevron);
            }

            @NonNull @Override public View getView(int position, View convertView, @NonNull ViewGroup parent) {
                return row(position, convertView, true);
            }

            @Override public View getDropDownView(int position, View convertView, @NonNull ViewGroup parent) {
                return row(position, convertView, false);
            }
        };
    }

    private void updateDirectoryStatus() {
        if (directoryStatusView == null || bridge == null) return;
        Context c = getContext();
        if (c == null) return;
        JSONArray list = bridge.linesArray();
        boolean hasLocal = firstLocalReader() != null;
        if (hasLocal && !bridge.isLoggedIn()) {
            directoryStatusView.setVisibility(View.GONE);
            return;
        }
        int msg = !bridge.isOnline()
            ? (bridge.service() != null && bridge.service().connectionResource() == R.string.link_upgrade
                ? R.string.core_mobile_endpoint_required : R.string.directory_offline)
            : list.length() == 0 ? R.string.directory_empty : 0;
        if (msg == 0) {
            directoryStatusView.setVisibility(View.GONE);
            return;
        }
        directoryStatusView.setText(msg);
        directoryStatusView.setTextColor(msg == R.string.core_mobile_endpoint_required
            ? ThemeTokens.error(c) : msg == R.string.directory_offline ? ThemeTokens.warning(c) : ThemeTokens.textSecondary(c));
        directoryStatusView.setVisibility(View.VISIBLE);
    }

    private void updateCapability() {
        if (capabilityView == null || lineChoice == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        JSONObject line = selectionSnapshot.optJSONObject(lineChoice.getSelectedItemPosition());
        boolean isLocal = line != null && line.optBoolean("is_local");
        View cellularBtn = routeChoice == null ? null : routeChoice.findViewById(R.id.route_cellular);
        if (cellularBtn != null) {
            cellularBtn.setEnabled(!isLocal);
        }
        if (isLocal) {
            if (routeChoice != null && routeChoice.getCheckedButtonId() == R.id.route_cellular) {
                routeChoice.check(R.id.route_vowifi);
            }
            LocalVowifiController lv = bridge.localVowifi();
            LocalVowifiController.State lvState = lv == null ? null : lv.state();
            boolean ready = lvState != null && lvState.imsRegistered && lvState.voiceAvailable;
            capabilityView.setText(ready ? R.string.transport_call_ready : R.string.local_vowifi_stopped);
            capabilityView.setTextColor(ready ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
            View dialBtn = bridge.primaryBar() == null ? null : bridge.primaryBar().findViewById(R.id.call_dial);
            if (dialBtn != null) dialBtn.setEnabled(ready && lvState.activeCall == null);
            return;
        }

        String mode = routeChoice != null && routeChoice.getCheckedButtonId() == R.id.route_cellular ? "cellular" : "vowifi";
        boolean connected = bridge.isOnline();
        boolean ready = line != null && bridge.routeState(line, mode, false, connected) == R.string.route_ready;
        capabilityView.setText(!connected ? R.string.connect_first
            : ready ? R.string.transport_call_ready : R.string.transport_unavailable);
        capabilityView.setTextColor(!connected ? ThemeTokens.warning(c)
            : ready ? ThemeTokens.ok(c) : ThemeTokens.error(c));

        View dialBtn = bridge.primaryBar() == null ? null : bridge.primaryBar().findViewById(R.id.call_dial);
        if (dialBtn != null) dialBtn.setEnabled(connected && ready && !bridge.hasActiveRemoteCall());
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
        int count = 0;

        if (lvState != null) {
            for (LocalVowifiController.LocalCallRecord rec : lvState.callHistory) {
                if (count >= 4) break;
                recentCallsBox.addView(buildHistoryRow(c, rec.peer, rec.direction, rec.status,
                    DateFormat.getTimeInstance(DateFormat.SHORT).format(new Date(rec.startedAtMs)),
                    getString(R.string.local_tag) + " · VoWiFi"));
                count++;
            }
        }
        for (int i = 0; i < cachedRemoteCalls.length() && count < 8; i++) {
            JSONObject call = cachedRemoteCalls.optJSONObject(i);
            if (call == null) continue;
            recentCallsBox.addView(buildHistoryRow(c,
                call.optString("peer"),
                call.optString("direction"),
                call.optString("status"),
                call.optString("started_at"),
                getString(R.string.remote_tag) + " · " + bridge.transportLabel(call.optString("transport"))));
            count++;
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
        int tone = ThemeTokens.adaptiveStatusColor(c, bridge.callStateColor(status));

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

        TextView sub = ThemeTokens.text(c, routeTag + " · " + bridge.callStateLabel(status) + " · " + timeStr, 11.5f);
        sub.setTextColor(ThemeTokens.textSecondary(c));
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
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 8));
        TextView toneStatus = ThemeTokens.text(c, "", 13.5f);
        toneStatus.setId(R.id.dtmf_signal);
        box.addView(toneStatus);

        GridLayout keys = new GridLayout(c);
        keys.setColumnCount(3);
        for (String digit : new String[]{"1", "2", "3", "4", "5", "6", "7", "8", "9", "*", "0", "#"}) {
            MaterialButton key = ThemeTokens.outlinedButton(c, digit);
            key.setTextSize(20f);
            GridLayout.LayoutParams lp = new GridLayout.LayoutParams();
            lp.width = 0;
            lp.height = ThemeTokens.dp(c, 52);
            lp.columnSpec = GridLayout.spec(GridLayout.UNDEFINED, 1f);
            lp.setMargins(ThemeTokens.dp(c, 3), ThemeTokens.dp(c, 3), ThemeTokens.dp(c, 3), ThemeTokens.dp(c, 3));
            keys.addView(key, lp);
            key.setOnClickListener(v -> bridge.ioExecutor().execute(() -> {
                try {
                    lv.sendDtmf(digit);
                    android.app.Activity act = getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (isAdded()) toneStatus.setText(getString(R.string.dtmf_accepted, digit));
                        });
                    }
                } catch (Exception e) {
                    android.app.Activity act = getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (isAdded()) toneStatus.setText(getString(R.string.dtmf_failed, digit, e.getMessage()));
                        });
                    }
                }
            }));
        }
        box.addView(keys);
        new AlertDialog.Builder(c)
            .setTitle(R.string.call_keypad)
            .setView(box)
            .setNegativeButton(R.string.close, null)
            .show();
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
