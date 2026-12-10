package com.lovitus.mddagent.ui.messages;

import android.app.AlertDialog;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.os.Bundle;
import android.text.Editable;
import android.text.InputType;
import android.text.TextUtils;
import android.text.TextWatcher;
import android.view.Gravity;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.view.inputmethod.EditorInfo;
import android.widget.AdapterView;
import android.widget.ArrayAdapter;
import android.widget.EditText;
import android.widget.ImageButton;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.Spinner;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.google.android.material.textfield.TextInputEditText;
import com.google.android.material.textfield.TextInputLayout;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.databinding.FragmentMessagesBinding;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.text.DateFormat;
import java.util.ArrayList;
import java.util.Date;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/** Unified Messaging Inbox & Composer for Remote VoWiFi/Cellular SMS and Local VoWiFi SIP SMS. */
public final class MessagesFragment extends Fragment {
    private FragmentMessagesBinding binding;
    private AppBridge bridge;

    private Spinner lineChoice;
    private MaterialButtonToggleGroup routeChoice;
    private TextView capabilityView;
    private TextView directoryStatusView;
    private EditText numberInput;
    private EditText messageInput;
    private LinearLayout messageOperations;
    private LinearLayout messageList;

    private EditText inboxSearch;
    private TextView inboxStatus;
    private LinearLayout inboxItems;

    private JSONArray selectionSnapshot = new JSONArray();
    private final ArrayList<String> renderedLabels = new ArrayList<>();
    private JSONArray conversations = new JSONArray();
    private String inboxSnapshotKey = "";
    private String inboxFailure = "";
    private boolean inboxLoading;
    private long inboxAccount = -1;
    private long inboxVersion;
    private String messageViewKey = "";
    private String builtModeKey = "";
    private long builtComposeVersion = -1L;

    @Override
    public void onAttach(@NonNull Context context) {
        super.onAttach(context);
        if (context instanceof AppBridge) bridge = (AppBridge) context;
    }

    @Nullable
    @Override
    public View onCreateView(@NonNull LayoutInflater inflater, @Nullable ViewGroup container,
                             @Nullable Bundle savedInstanceState) {
        binding = FragmentMessagesBinding.inflate(inflater, container, false);
        builtModeKey = "";
        rebuild();
        return binding.getRoot();
    }

    @Override
    public void onPause() {
        captureDraft();
        super.onPause();
    }

    @Override
    public void onDestroyView() {
        captureDraft();
        super.onDestroyView();
        binding = null;
        lineChoice = null;
        routeChoice = null;
        capabilityView = null;
        directoryStatusView = null;
        numberInput = null;
        messageInput = null;
        messageOperations = null;
        messageList = null;
        inboxSearch = null;
        inboxStatus = null;
        inboxItems = null;
    }

    public void captureDraft() {
        if (bridge == null || bridge.getComposeDraftVersion() != builtComposeVersion) return;
        if (numberInput != null) bridge.setDraftNumber(numberInput.getText().toString());
        if (messageInput != null) bridge.setDraftMessage(messageInput.getText().toString());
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
        long ver = bridge.getComposeDraftVersion();
        boolean composing = bridge.isComposingMessage();
        boolean missingPrimary = composing && bridge.primaryBar() != null && bridge.primaryBar().getChildCount() == 0;
        String key = (composing ? "compose:" : "inbox:") + ver;
        if (!key.equals(builtModeKey) || missingPrimary) {
            if (ver == builtComposeVersion) {
                captureDraft();
            }
            rebuild();
            return;
        }
        bindDynamicValues();
    }

    private void rebuild() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        LinearLayout content = binding.messagesContent;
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
        messageInput = null;
        messageOperations = null;
        messageList = null;
        inboxSearch = null;
        inboxStatus = null;
        inboxItems = null;
        messageViewKey = "";
        inboxSnapshotKey = "";
        inboxLoading = false;

        boolean composing = bridge.isComposingMessage();
        builtComposeVersion = bridge.getComposeDraftVersion();
        builtModeKey = (composing ? "compose:" : "inbox:") + builtComposeVersion;

        MaterialButtonToggleGroup views = new MaterialButtonToggleGroup(c);
        views.setSingleSelection(true);
        views.setSelectionRequired(true);
        for (int i = 0; i < 2; i++) {
            MaterialButton item = ThemeTokens.outlinedButton(c, getString(i == 0 ? R.string.message_inbox : R.string.message_compose));
            item.setId(i == 0 ? R.id.message_inbox : R.id.message_compose);
            item.setCheckable(true);
            item.setMinHeight(ThemeTokens.dp(c, 44));
            item.setMinimumHeight(ThemeTokens.dp(c, 44));
            item.setBackgroundTintList(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
            item.setTextColor(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
            views.addView(item, new LinearLayout.LayoutParams(0, -2, 1));
        }
        views.check(composing ? R.id.message_compose : R.id.message_inbox);
        LinearLayout.LayoutParams vlp = new LinearLayout.LayoutParams(-1, -2);
        vlp.bottomMargin = ThemeTokens.dp(c, 10);
        content.addView(views, vlp);
        views.addOnButtonCheckedListener((group, id, checked) -> {
            if (checked) {
                captureDraft();
                bridge.setComposingMessage(id == R.id.message_compose);
                rebuild();
            }
        });

        if (!composing) {
            buildInbox(c, content);
        } else {
            buildCompose(c, content, primaryBar);
        }
        bindDynamicValues();
    }

    private void buildInbox(Context c, LinearLayout content) {
        LinearLayout searchBar = new LinearLayout(c);
        searchBar.setGravity(Gravity.CENTER_VERTICAL);
        searchBar.setBackground(ThemeTokens.rounded(c, ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), 999, 1));
        searchBar.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 2), ThemeTokens.dp(c, 4), ThemeTokens.dp(c, 2));

        ImageView sIcon = new ImageView(c);
        sIcon.setImageResource(R.drawable.ic_mdd_search);
        sIcon.setImageTintList(ColorStateList.valueOf(ThemeTokens.textSecondary(c)));
        LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(ThemeTokens.dp(c, 20), ThemeTokens.dp(c, 20));
        slp.setMarginEnd(ThemeTokens.dp(c, 8));
        searchBar.addView(sIcon, slp);

        inboxSearch = new EditText(c);
        inboxSearch.setId(R.id.message_search);
        inboxSearch.setSingleLine(true);
        inboxSearch.setTextSize(14f);
        inboxSearch.setHint(R.string.search_messages);
        inboxSearch.setTextColor(ThemeTokens.textPrimary(c));
        inboxSearch.setHintTextColor(ThemeTokens.textSecondary(c));
        inboxSearch.setBackground(null);
        searchBar.addView(inboxSearch, new LinearLayout.LayoutParams(0, ThemeTokens.dp(c, 44), 1));

        ImageButton refresh = ThemeTokens.toolButton(c, R.drawable.ic_mdd_refresh, getString(R.string.sync_messages), () -> loadInbox(true));
        refresh.setId(R.id.message_sync);
        searchBar.addView(refresh, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 44), ThemeTokens.dp(c, 44)));
        LinearLayout.LayoutParams sblp = new LinearLayout.LayoutParams(-1, -2);
        sblp.bottomMargin = ThemeTokens.dp(c, 6);
        content.addView(searchBar, sblp);

        inboxStatus = ThemeTokens.text(c, "", 12f);
        inboxStatus.setId(R.id.message_inbox_status);
        inboxStatus.setPadding(ThemeTokens.dp(c, 4), 0, ThemeTokens.dp(c, 4), ThemeTokens.dp(c, 6));
        content.addView(inboxStatus);

        messageOperations = new LinearLayout(c);
        messageOperations.setId(R.id.message_operations);
        messageOperations.setOrientation(LinearLayout.VERTICAL);
        content.addView(messageOperations);

        inboxItems = new LinearLayout(c);
        inboxItems.setId(R.id.message_conversation_list);
        inboxItems.setOrientation(LinearLayout.VERTICAL);
        content.addView(inboxItems);

        inboxSearch.addTextChangedListener(new TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int start, int count, int after) {}
            @Override public void onTextChanged(CharSequence s, int start, int before, int count) { renderInbox(); }
            @Override public void afterTextChanged(Editable s) {}
        });
    }

    private void buildCompose(Context c, LinearLayout content, LinearLayout primaryBar) {
        if (primaryBar != null) {
            MaterialButton sendBtn = ThemeTokens.primaryButton(c, getString(R.string.send), R.drawable.ic_mdd_message);
            sendBtn.setId(R.id.message_send);
            sendBtn.setOnClickListener(v -> onSendClicked());
            primaryBar.addView(sendBtn);
            primaryBar.setVisibility(View.VISIBLE);
        }

        if (!bridge.getReplyBannerPeer().isEmpty() && bridge.getPinnedLine() != null) {
            JSONObject pinned = bridge.getPinnedLine();
            LinearLayout banner = ThemeTokens.tonalCard(c);
            String simSum = pinned.optString("name", pinned.optString("id")) + " · " + bridge.middleIccid(pinned.optString("card_id"));
            TextView rbText = ThemeTokens.text(c, getString(R.string.reply_pinned_banner, bridge.getReplyBannerPeer(), simSum), 12.5f);
            rbText.setTypeface(null, Typeface.BOLD);
            rbText.setTextColor(ThemeTokens.tonalTealText(c));
            banner.addView(rbText);
            content.addView(banner);
        }

        // Selectors Card
        if (bridge.service() != null) bridge.refreshLineNumbers(true);
        LinearLayout selCard = ThemeTokens.surfaceCard(c);
        LinearLayout hdr = ThemeTokens.horizontalRow(c, 0, 4);
        TextView hdrTitle = ThemeTokens.text(c, getString(R.string.active_line_header) + " · " + getString(R.string.switch_line_hint), 12.5f);
        hdrTitle.setTypeface(null, Typeface.BOLD);
        hdrTitle.setTextColor(ThemeTokens.textSecondary(c));
        hdr.addView(hdrTitle, new LinearLayout.LayoutParams(0, -2, 1));
        ImageButton dirBtn = ThemeTokens.toolButton(c, R.drawable.ic_mdd_search, getString(R.string.search_lines),
            () -> bridge.openAllLinesDirectoryDialog(true, chosen -> {
                captureDraft();
                bridge.setSelectedLine(chosen.optString("id"), chosen.optString("card_id"));
                refreshState();
            }));
        hdr.addView(dirBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 48), ThemeTokens.dp(c, 48)));
        selCard.addView(hdr);

        lineChoice = bridge.createRichLineSpinner(() -> {
            if (selectionSnapshot.length() == 0) {
                bridge.openAllLinesDirectoryDialog(true, chosen -> {
                    captureDraft();
                    bridge.setSelectedLine(chosen.optString("id"), chosen.optString("card_id"));
                    refreshState();
                });
                return;
            }
            bridge.openLinePickerSheet(selectionSnapshot, lineChoice.getSelectedItemPosition(), true, idx -> {
                if (lineChoice != null) lineChoice.setSelection(idx);
                bridge.clearPinnedReply();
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
            @Override public void onItemSelected(AdapterView<?> p, View v, int pos, long id) { updateCapability(); }
            @Override public void onNothingSelected(AdapterView<?> p) { updateCapability(); }
        });
        routeChoice.addOnButtonCheckedListener((g, id, checked) -> {
            if (checked) {
                bridge.setSelectedRoute(id == R.id.route_cellular ? 1 : 0);
                updateCapability();
            }
        });

        // Compose Card
        LinearLayout composeCard = ThemeTokens.surfaceCard(c);
        numberInput = addOutlinedInput(c, composeCard, R.id.dial_number, R.string.number,
            InputType.TYPE_CLASS_PHONE, true, bridge.getDraftNumber());
        messageInput = addOutlinedInput(c, composeCard, R.id.message_body, R.string.sms_body,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_MULTI_LINE, false, bridge.getDraftMessage());
        messageInput.setMinLines(3);
        messageInput.setMaxLines(6);
        messageInput.setGravity(Gravity.TOP | Gravity.START);
        content.addView(composeCard);

        LinearLayout smsTools = ThemeTokens.horizontalRow(c, 0, 10);
        MaterialButton convBtn = ThemeTokens.outlinedButton(c, getString(R.string.all_conversations));
        convBtn.setId(R.id.message_conversations);
        convBtn.setOnClickListener(v -> bridge.openAllConversationsDialog());
        ThemeTokens.addWeighted(smsTools, convBtn, 0);

        MaterialButton histBtn = ThemeTokens.outlinedButton(c, getString(R.string.line_history));
        histBtn.setId(R.id.message_history);
        histBtn.setOnClickListener(v -> bridge.openLineHistoryDialog());
        ThemeTokens.addWeighted(smsTools, histBtn, 8);

        MaterialButton syncBtn = ThemeTokens.outlinedButton(c, getString(R.string.sync_messages));
        syncBtn.setId(R.id.message_sync);
        syncBtn.setOnClickListener(v -> bridge.syncMessages());
        ThemeTokens.addWeighted(smsTools, syncBtn, 8);
        content.addView(smsTools);

        messageOperations = new LinearLayout(c);
        messageOperations.setId(R.id.message_operations);
        messageOperations.setOrientation(LinearLayout.VERTICAL);
        content.addView(messageOperations);

        LinearLayout recentCard = ThemeTokens.surfaceCard(c);
        recentCard.addView(ThemeTokens.sectionTitle(c, R.string.recent_messages));
        messageList = new LinearLayout(c);
        messageList.setOrientation(LinearLayout.VERTICAL);
        recentCard.addView(messageList);
        content.addView(recentCard);
    }

    private EditText addOutlinedInput(Context c, ViewGroup parent, int id, int hintRes,
                                      int inputType, boolean singleLine, String initialValue) {
        TextInputLayout layout = new TextInputLayout(c);
        layout.setBoxBackgroundMode(TextInputLayout.BOX_BACKGROUND_OUTLINE);
        layout.setHint(getString(hintRes));
        layout.setBoxCornerRadii(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12));
        TextInputEditText edit = new TextInputEditText(layout.getContext());
        edit.setId(id);
        edit.setSingleLine(singleLine);
        edit.setTextSize(15.5f);
        edit.setInputType(inputType);
        edit.setImeOptions(EditorInfo.IME_FLAG_NO_EXTRACT_UI | EditorInfo.IME_FLAG_NO_FULLSCREEN);
        edit.setText(initialValue);
        layout.addView(edit, new LinearLayout.LayoutParams(-1, -2));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.bottomMargin = ThemeTokens.dp(c, 8);
        parent.addView(layout, lp);
        return edit;
    }

    private void onSendClicked() {
        if (bridge == null) return;
        int idx = lineChoice == null ? -1 : lineChoice.getSelectedItemPosition();
        JSONObject line = selectionSnapshot.optJSONObject(idx);
        if (line == null || !line.optBoolean("enabled")) {
            bridge.showError(getString(R.string.line_unavailable));
            return;
        }
        String target = numberInput == null ? "" : numberInput.getText().toString();
        String body = messageInput == null ? "" : messageInput.getText().toString();

        if (line.optBoolean("is_local")) {
            LocalVowifiController lv = bridge.localVowifi();
            if (lv == null) return;
            bridge.showConfirm(getString(R.string.sms_confirm) + "\n\n" + bridge.lineLabel(line) + "\n" + target,
                () -> bridge.ioExecutor().execute(() -> {
                    try {
                        lv.sendSms(target, body);
                        android.app.Activity act = getActivity();
                        if (act != null) {
                            act.runOnUiThread(() -> {
                                if (!isAdded()) return;
                                if (messageInput != null) messageInput.setText("");
                                bridge.setDraftMessage("");
                                refreshState();
                            });
                        }
                    } catch (Exception e) {
                        android.app.Activity act = getActivity();
                        if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
                    }
                }));
            return;
        }

        String mode = routeChoice != null && routeChoice.getCheckedButtonId() == R.id.route_cellular ? "cellular" : "vowifi";
        bridge.showConfirm(getString(R.string.sms_confirm) + "\n\n" + bridge.lineLabel(line)
                + " · " + bridge.transportLabel(mode) + "\n" + target,
            () -> {
                try {
                    bridge.sendRemoteSms(line, mode, target, body);
                } catch (Exception e) {
                    bridge.showError(e.getMessage());
                }
            });
    }

    private void bindDynamicValues() {
        if (bridge == null || getContext() == null) return;
        if (messageOperations != null) {
            bridge.bindRemoteMessageOperations(messageOperations, bridge.isComposingMessage());
        }
        if (!bridge.isComposingMessage()) {
            loadInbox(false);
            renderInbox();
            return;
        }
        updateSelection();
        updateRecentMessages();
    }

    private void loadInbox(boolean manual) {
        if (inboxItems == null || bridge == null) return;
        long account = bridge.accountEpoch();
        if (inboxAccount != account) {
            inboxAccount = account;
            inboxVersion++;
            inboxLoading = false;
            conversations = new JSONArray();
            inboxSnapshotKey = "";
            inboxFailure = "";
            renderInbox();
        }
        if (!bridge.isOnline()) {
            return;
        }
        JSONArray msgs = bridge.snapshotJson().optJSONArray("messages");
        String key = msgs == null ? "" : msgs.toString();
        if (inboxLoading || (!manual && key.equals(inboxSnapshotKey))) return;
        inboxSnapshotKey = key;
        inboxLoading = true;
        inboxFailure = "";
        final long ver = ++inboxVersion;
        if (inboxStatus != null) {
            inboxStatus.setText(R.string.reading_conversations);
            inboxStatus.setTextColor(ThemeTokens.neutral(requireContext()));
        }
        bridge.loadRemoteConversations(rows -> {
            if (!isAdded() || ver != inboxVersion || account != bridge.accountEpoch()) return;
            inboxLoading = false;
            conversations = rows;
            renderInbox();
        }, failure -> {
            if (!isAdded() || ver != inboxVersion || account != bridge.accountEpoch()) return;
            inboxLoading = false;
            inboxFailure = failure;
            if (inboxStatus != null) {
                inboxStatus.setText(failure);
                inboxStatus.setTextColor(ThemeTokens.error(requireContext()));
            }
        });
    }

    private void renderInbox() {
        if (inboxItems == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        inboxItems.removeAllViews();
        String query = inboxSearch == null ? "" : inboxSearch.getText().toString().trim().toLowerCase(Locale.ROOT);
        int visible = 0;

        // 1. Local VoWiFi SMS threads
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (lvState != null && !lvState.smsMessages.isEmpty()) {
            Map<String, List<LocalVowifiController.LocalSmsRecord>> byPeer = new LinkedHashMap<>();
            for (LocalVowifiController.LocalSmsRecord r : lvState.smsMessages) {
                byPeer.computeIfAbsent(r.peer, k -> new ArrayList<>()).add(r);
            }
            for (Map.Entry<String, List<LocalVowifiController.LocalSmsRecord>> entry : byPeer.entrySet()) {
                String peer = entry.getKey();
                List<LocalVowifiController.LocalSmsRecord> list = entry.getValue();
                LocalVowifiController.LocalSmsRecord last = list.get(0);
                if (!(peer + " " + last.body + " local vowifi").toLowerCase(Locale.ROOT).contains(query)) continue;
                visible++;
                inboxItems.addView(buildConversationCard(c, peer, last.body,
                    DateFormat.getTimeInstance(DateFormat.SHORT).format(new Date(last.observedAtMs)),
                    list.size(), getString(R.string.local_vowifi_sms_label),
                    () -> openLocalThreadDialog(c, peer, list)));
            }
        }

        // 2. Remote Conversations
        for (int i = 0; i < conversations.length(); i++) {
            JSONObject conv = conversations.optJSONObject(i);
            if (conv == null) continue;
            JSONObject last = conv.optJSONObject("last");
            if (last == null) last = new JSONObject();
            JSONObject line = bridge.messageLine(conv.optString("line_id"));
            String peer = conv.optString("peer");
            String body = last.optString("body");
            String card = line.optString("card_id");
            if (!(peer + " " + body + " " + bridge.lineLabel(line) + " " + card).toLowerCase(Locale.ROOT).contains(query)) continue;
            visible++;

            String lineName = line.optString("name", line.optString("id"));
            if (lineName.isEmpty()) lineName = line.optString("id");
            String chipStr = lineName + (card.isEmpty() ? "" : " · " + bridge.middleIccid(card))
                + " · " + bridge.transportLabel(conv.optString("transport"));
            final String lineId = conv.optString("line_id");
            final String transport = conv.optString("transport");
            inboxItems.addView(buildConversationCard(c, peer,
                body.isEmpty() ? bridge.messageEventLabel(last) : body,
                bridge.messageTimeLabel(last),
                conv.optInt("count"),
                chipStr,
                () -> bridge.openConversationThreadDialog(lineId, transport, peer, peer)));
        }

        if (inboxStatus != null) {
            if (!bridge.isOnline() && visible == 0) {
                inboxStatus.setText(R.string.directory_offline);
                inboxStatus.setTextColor(ThemeTokens.warning(c));
            } else if (!inboxFailure.isEmpty()) {
                inboxStatus.setText(inboxFailure);
                inboxStatus.setTextColor(ThemeTokens.error(c));
            } else {
                inboxStatus.setText(getString(R.string.inbox_count, visible, Math.max(visible, conversations.length())));
                inboxStatus.setTextColor(ThemeTokens.neutral(c));
            }
        }

        if (visible == 0) {
            LinearLayout emptyCard = ThemeTokens.surfaceCard(c);
            TextView emptyText = ThemeTokens.text(c, getString(R.string.no_conversations), 13.5f);
            emptyText.setTextColor(ThemeTokens.textSecondary(c));
            emptyCard.addView(emptyText);
            inboxItems.addView(emptyCard);
        }
    }

    private View buildConversationCard(Context c, String peer, String previewBody, String timeLabel,
                                       int count, String chipStr, Runnable onClick) {
        LinearLayout cardRow = ThemeTokens.card(c, ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), 12, 11, 8);
        LinearLayout outer = new LinearLayout(c);
        outer.setOrientation(LinearLayout.HORIZONTAL);
        outer.setGravity(Gravity.TOP);

        TextView avatar = new TextView(c);
        String digits = peer.replaceAll("[^0-9A-Za-z]", "");
        avatar.setText(digits.isEmpty() ? "#" : digits.substring(Math.max(0, digits.length() - 2)));
        avatar.setTextSize(13f);
        avatar.setTypeface(null, Typeface.BOLD);
        avatar.setTextColor(ThemeTokens.tonalTealText(c));
        avatar.setGravity(Gravity.CENTER);
        avatar.setBackground(ThemeTokens.rounded(c, ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c), 999, 1));
        LinearLayout.LayoutParams avLp = new LinearLayout.LayoutParams(ThemeTokens.dp(c, 40), ThemeTokens.dp(c, 40));
        avLp.setMarginEnd(ThemeTokens.dp(c, 10));
        avLp.topMargin = ThemeTokens.dp(c, 2);
        outer.addView(avatar, avLp);

        LinearLayout stack = new LinearLayout(c);
        stack.setOrientation(LinearLayout.VERTICAL);

        LinearLayout top = ThemeTokens.horizontalRow(c, 0, 0);
        TextView title = ThemeTokens.text(c, peer.isEmpty() ? getString(R.string.number_unavailable) : peer, 15.5f);
        title.setTypeface(null, Typeface.BOLD);
        title.setSingleLine(true);
        title.setEllipsize(TextUtils.TruncateAt.END);
        top.addView(title, new LinearLayout.LayoutParams(0, -2, 1));

        TextView at = ThemeTokens.text(c,
            timeLabel + " · " + getResources().getQuantityString(R.plurals.history_event_count, count, count), 11f);
        at.setTextColor(ThemeTokens.textSecondary(c));
        at.setSingleLine(true);
        top.addView(at, new LinearLayout.LayoutParams(-2, -2));
        stack.addView(top);

        TextView preview = ThemeTokens.text(c, previewBody, 14f);
        preview.setMaxLines(2);
        preview.setEllipsize(TextUtils.TruncateAt.END);
        preview.setTextColor(ThemeTokens.textPrimary(c));
        stack.addView(preview);

        TextView chip = ThemeTokens.text(c, chipStr, 11f);
        chip.setTextColor(ThemeTokens.tonalTealText(c));
        chip.setMaxLines(2);
        chip.setEllipsize(TextUtils.TruncateAt.END);
        chip.setBackground(ThemeTokens.rounded(c, ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c), 10, 1));
        chip.setPadding(ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 3), ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 3));
        LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-2, -2);
        clp.topMargin = ThemeTokens.dp(c, 4);
        stack.addView(chip, clp);

        outer.addView(stack, new LinearLayout.LayoutParams(0, -2, 1));
        cardRow.addView(outer);
        cardRow.setClickable(true);
        cardRow.setFocusable(true);
        cardRow.setOnClickListener(v -> onClick.run());
        return cardRow;
    }

    private void openLocalThreadDialog(Context c, String peer, List<LocalVowifiController.LocalSmsRecord> items) {
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 14), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 14), ThemeTokens.dp(c, 10));
        for (int i = items.size() - 1; i >= 0; i--) {
            LocalVowifiController.LocalSmsRecord r = items.get(i);
            boolean outbound = !"received".equals(r.kind);
            LinearLayout wrap = new LinearLayout(c);
            wrap.setOrientation(LinearLayout.VERTICAL);
            wrap.setGravity(outbound ? Gravity.END : Gravity.START);
            LinearLayout.LayoutParams wlp = new LinearLayout.LayoutParams(-1, -2);
            wlp.bottomMargin = ThemeTokens.dp(c, 8);
            wrap.setLayoutParams(wlp);

            LinearLayout bubble = new LinearLayout(c);
            bubble.setOrientation(LinearLayout.VERTICAL);
            bubble.setBackground(ThemeTokens.chatBubble(c, outbound, "failed".equals(r.state)));
            bubble.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 8));
            bubble.addView(ThemeTokens.text(c, r.body, 14.5f));
            String otp = bridge.extractOtpCode(r.body);
            if (!otp.isEmpty()) {
                MaterialButton otpBtn = ThemeTokens.chip(c, R.drawable.ic_mdd_copy,
                    getString(R.string.copy_otp_code, otp), ThemeTokens.tonalTealText(c),
                    ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c), () -> bridge.copyToClipboard("OTP", otp));
                bubble.addView(otpBtn);
            }
            TextView meta = ThemeTokens.text(c, bridge.messageStateLabel(r.state) + " · "
                + DateFormat.getTimeInstance(DateFormat.SHORT).format(new Date(r.observedAtMs)), 11f);
            meta.setTextColor(ThemeTokens.textSecondary(c));
            bubble.addView(meta);
            wrap.addView(bubble, new LinearLayout.LayoutParams(-2, -2));
            box.addView(wrap);
        }
        ScrollView scroll = new ScrollView(c);
        scroll.addView(box);
        new AlertDialog.Builder(c)
            .setTitle(peer)
            .setView(scroll)
            .setPositiveButton(R.string.message_reply, (d, w) -> bridge.prepareLocalReply(peer))
            .setNegativeButton(R.string.close, null)
            .show();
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
                + getString(bridge.routeState(l, "vowifi", true, online)) + " / "
                + getString(bridge.routeState(l, "cellular", true, online)));
        }

        if (!id.isEmpty() && !id.startsWith("local:") && selected < 0 && bridge.getPinnedLine() != null) {
            JSONObject retained = bridge.getPinnedLine();
            if (id.equals(retained.optString("id")) && card.equals(retained.optString("card_id"))) {
                selected = next.length();
                next.put(retained);
                labels.add(bridge.lineLabel(retained) + " · " + getString(R.string.revalidate_line));
            }
        }

        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        UsbReaderArbiter.ReaderSnapshot localReader = firstLocalReader();
        if (localReader != null && lvState != null) {
            try {
                String localId = "local:" + localReader.readerKey;
                String localCard = lvState.simIdentity.iccid.isEmpty() ? localReader.readerKey : lvState.simIdentity.iccid;
                JSONObject ops = new JSONObject()
                    .put("vowifi_sms", new JSONObject().put("ready", lvState.imsRegistered && lvState.messagingAvailable))
                    .put("cellular_sms", new JSONObject().put("ready", false));
                JSONObject localLine = new JSONObject()
                    .put("id", localId)
                    .put("card_id", localCard)
                    .put("name", getString(R.string.local_vowifi_sms_label))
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
            Context c = getContext();
            lineChoice.setAdapter(new ArrayAdapter<String>(c, android.R.layout.simple_spinner_item, android.R.id.text1, new ArrayList<>(labels)) {
                private View row(int pos, View reuse, boolean chevron) {
                    JSONObject l = next.optJSONObject(pos);
                    if (l == null) {
                        TextView empty = ThemeTokens.text(c, getString(R.string.no_lines), 14f);
                        empty.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 10));
                        return empty;
                    }
                    return bridge.createLineStatusRow(l, online || l.optBoolean("is_local"), true, chevron);
                }

                @NonNull @Override public View getView(int position, View convertView, @NonNull ViewGroup parent) {
                    return row(position, convertView, true);
                }

                @Override public View getDropDownView(int position, View convertView, @NonNull ViewGroup parent) {
                    return row(position, convertView, false);
                }
            });
        }
        int pos = Math.max(0, selected);
        if (lineChoice.getSelectedItemPosition() != pos) lineChoice.setSelection(pos);
        updateDirectoryStatus();
        updateCapability();
    }

    private void updateDirectoryStatus() {
        if (directoryStatusView == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        if (firstLocalReader() != null && !bridge.isLoggedIn()) {
            directoryStatusView.setVisibility(View.GONE);
            return;
        }
        JSONArray list = bridge.linesArray();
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
        View sendBtn = bridge.primaryBar() == null ? null : bridge.primaryBar().findViewById(R.id.message_send);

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
            boolean ready = lvState != null && lvState.imsRegistered && lvState.messagingAvailable;
            capabilityView.setText(ready ? R.string.transport_sms_ready : R.string.local_vowifi_stopped);
            capabilityView.setTextColor(ready ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
            if (sendBtn != null) sendBtn.setEnabled(ready);
            return;
        }

        String mode = routeChoice != null && routeChoice.getCheckedButtonId() == R.id.route_cellular ? "cellular" : "vowifi";
        boolean connected = bridge.isOnline();
        boolean ready = line != null && bridge.routeState(line, mode, true, connected) == R.string.route_ready;
        capabilityView.setText(!connected ? R.string.connect_first
            : ready ? R.string.transport_sms_ready : R.string.transport_unavailable);
        capabilityView.setTextColor(!connected ? ThemeTokens.warning(c)
            : ready ? ThemeTokens.ok(c) : ThemeTokens.error(c));
        if (sendBtn != null) sendBtn.setEnabled(connected && ready && !bridge.messageBusy());
    }

    private void updateRecentMessages() {
        if (messageList == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        JSONArray remoteMessages = bridge.messageHistoryRows(bridge.snapshotJson().optJSONArray("messages"));
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        int localCount = lvState == null ? 0 : lvState.smsMessages.size();

        String key = remoteMessages + "|" + localCount + "|" + bridge.accountEpoch();
        if (messageList.getChildCount() > 0 && key.equals(messageViewKey)) return;
        messageViewKey = key;
        messageList.removeAllViews();

        if (localCount > 0) {
            for (int i = 0; i < Math.min(5, localCount); i++) {
                LocalVowifiController.LocalSmsRecord r = lvState.smsMessages.get(i);
                LinearLayout row = ThemeTokens.card(c, ThemeTokens.bgElevated(c), ThemeTokens.strokeCard(c), 12, 10, 8);
                TextView hdr = ThemeTokens.text(c, getString(R.string.local_vowifi_sms_label) + " · " + r.peer, 12.5f);
                hdr.setTypeface(null, Typeface.BOLD);
                row.addView(hdr);
                row.addView(ThemeTokens.text(c, r.body, 14f));
                messageList.addView(row);
            }
        }

        if (remoteMessages.length() == 0 && localCount == 0) {
            TextView empty = ThemeTokens.text(c, getString(R.string.no_conversations), 13f);
            empty.setTextColor(ThemeTokens.textSecondary(c));
            messageList.addView(empty);
            return;
        }

        for (int i = 0; i < remoteMessages.length(); i++) {
            JSONObject ev = remoteMessages.optJSONObject(i);
            if (ev == null) continue;
            messageList.addView(buildRemoteMessageRow(c, ev));
        }
    }

    private View buildRemoteMessageRow(Context c, JSONObject event) {
        String kind = event.optString("kind");
        String body = event.optString("body").trim();
        String peer = bridge.messagePeer(event);
        String lineId = event.optString("line_id");
        String transport = event.optString("transport");
        boolean outbound = !"received".equals(kind);

        LinearLayout box = ThemeTokens.card(c, ThemeTokens.bgElevated(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        TextView meta = ThemeTokens.text(c,
            (outbound ? getString(R.string.message_to, peer) : getString(R.string.message_from, peer))
                + " · " + bridge.transportLabel(transport) + " · " + bridge.messageEventLabel(event),
            12f);
        meta.setTextColor(ThemeTokens.adaptiveStatusColor(c, bridge.messageColor(event)));
        meta.setTypeface(null, Typeface.BOLD);
        box.addView(meta);

        TextView histId = ThemeTokens.text(c, getString(R.string.message_historical_card_unknown), 11.5f);
        histId.setId(R.id.message_history_identity);
        histId.setTextColor(ThemeTokens.textSecondary(c));
        box.addView(histId);

        if (!body.isEmpty()) {
            box.addView(ThemeTokens.text(c, body, 14f));
        }

        if (!peer.isEmpty()) {
            MaterialButton replyBtn = ThemeTokens.chip(c, 0, getString(R.string.message_reply),
                ThemeTokens.tonalTealText(c), ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c),
                () -> bridge.openReplyLinePickerDialog(transport, peer, event));
            replyBtn.setId(R.id.message_reply);
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-2, -2);
            rlp.topMargin = ThemeTokens.dp(c, 6);
            box.addView(replyBtn, rlp);
        }
        return box;
    }

    private UsbReaderArbiter.ReaderSnapshot firstLocalReader() {
        if (bridge.arbiter() == null) return null;
        for (UsbReaderArbiter.ReaderSnapshot s : bridge.arbiter().snapshots()) {
            if (s.attached && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) return s;
        }
        return null;
    }
}
