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
import android.widget.EditText;
import android.widget.ImageButton;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.MessageJournal;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.databinding.FragmentMessagesBinding;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.LineRouteSelectorHelper;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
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

    private LineRouteSelectorHelper lineSelector;
    private LinearLayout localUnreadyNoticeCard;
    private EditText numberInput;
    private EditText messageInput;
    private LinearLayout messageOperations;
    private LinearLayout messageList;

    private EditText inboxSearch;
    private TextView inboxStatus;
    private MaterialButton markAllReadBtn;
    private LinearLayout inboxItems;

    private JSONArray conversations = new JSONArray();
    private String inboxSnapshotKey = "";
    private String inboxFailure = "";
    private boolean inboxLoading;
    private long inboxAccount = -1;
    private long inboxVersion;
    private String messageViewKey = "";
    private String messageOperationView = "";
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
        lineSelector = null;
        localUnreadyNoticeCard = null;
        numberInput = null;
        messageInput = null;
        messageOperations = null;
        messageList = null;
        inboxSearch = null;
        inboxStatus = null;
        markAllReadBtn = null;
        inboxItems = null;
    }

    public void captureDraft() {
        if (bridge == null || bridge.getComposeDraftVersion() != builtComposeVersion) return;
        if (numberInput != null) bridge.setDraftNumber(numberInput.getText().toString());
        if (messageInput != null) bridge.setDraftMessage(messageInput.getText().toString());
        if (lineSelector != null) lineSelector.captureDraft();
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
        lineSelector = null;
        localUnreadyNoticeCard = null;
        numberInput = null;
        messageInput = null;
        messageOperations = null;
        messageList = null;
        inboxSearch = null;
        inboxStatus = null;
        markAllReadBtn = null;
        inboxItems = null;
        messageViewKey = "";
        messageOperationView = "";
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

        LinearLayout statusRow = ThemeTokens.horizontalRow(c, 0, 6);
        inboxStatus = ThemeTokens.text(c, "", 12f);
        inboxStatus.setId(R.id.message_inbox_status);
        inboxStatus.setPadding(ThemeTokens.dp(c, 4), 0, ThemeTokens.dp(c, 4), 0);
        statusRow.addView(inboxStatus, new LinearLayout.LayoutParams(0, -2, 1));

        markAllReadBtn = ThemeTokens.chip(c, 0, getString(R.string.mark_all_read),
            ThemeTokens.error(c), ThemeTokens.errorBg(c), ThemeTokens.errorStroke(c), () -> {
                bridge.markAllSmsRead();
                renderInbox();
            });
        markAllReadBtn.setId(R.id.message_mark_all_read);
        markAllReadBtn.setVisibility(View.GONE);
        statusRow.addView(markAllReadBtn);
        content.addView(statusRow);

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
            String simSum = pinned.optString("name", pinned.optString("id")) + " · " + UiLabels.middleIccid(pinned.optString("card_id"));
            TextView rbText = ThemeTokens.text(c, getString(R.string.reply_pinned_banner, bridge.getReplyBannerPeer(), simSum), 12.5f);
            rbText.setTypeface(null, Typeface.BOLD);
            rbText.setTextColor(ThemeTokens.tonalTealText(c));
            banner.addView(rbText);
            content.addView(banner);
        }

        // Selectors Card
        if (bridge.service() != null) bridge.refreshLineNumbers(true);
        lineSelector = new LineRouteSelectorHelper(c, content, bridge, true, 48,
            () -> bridge.clearPinnedReply(),
            () -> {
                if (lineSelector != null && getContext() != null) {
                    lineSelector.updateCapability(getContext());
                    updateLocalUnreadyNotice();
                }
            });

        // Local VoWiFi unready guide notice (shown when attached local reader isn't registered for SMS)
        localUnreadyNoticeCard = ThemeTokens.card(c, ThemeTokens.warningBg(c), ThemeTokens.warningStroke(c), 12, 12, 10);
        TextView unreadyTitle = ThemeTokens.text(c, getString(R.string.guide_msg_local_unready_title), 13.5f);
        unreadyTitle.setTypeface(null, Typeface.BOLD);
        unreadyTitle.setTextColor(ThemeTokens.warning(c));
        localUnreadyNoticeCard.addView(unreadyTitle);
        TextView unreadyBody = ThemeTokens.text(c, getString(R.string.guide_msg_local_unready_body), 12f);
        unreadyBody.setTextColor(ThemeTokens.textSecondary(c));
        unreadyBody.setSingleLine(false);
        localUnreadyNoticeCard.addView(unreadyBody);
        MaterialButton openReadersCta = ThemeTokens.outlinedButton(c, getString(R.string.guide_msg_open_readers_cta));
        openReadersCta.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_READERS));
        LinearLayout.LayoutParams ctaLp = new LinearLayout.LayoutParams(-1, -2);
        ctaLp.topMargin = ThemeTokens.dp(c, 6);
        localUnreadyNoticeCard.addView(openReadersCta, ctaLp);
        localUnreadyNoticeCard.setVisibility(View.GONE);
        content.addView(localUnreadyNoticeCard);

        // Compose Card
        LinearLayout composeCard = ThemeTokens.surfaceCard(c);
        numberInput = ThemeTokens.outlinedInput(c, composeCard, R.id.dial_number, R.string.number,
            InputType.TYPE_CLASS_PHONE, true, bridge.getDraftNumber());
        messageInput = ThemeTokens.outlinedInput(c, composeCard, R.id.message_body, R.string.sms_body,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_MULTI_LINE, false, bridge.getDraftMessage());
        messageInput.setMinLines(3);
        messageInput.setMaxLines(6);
        messageInput.setGravity(Gravity.TOP | Gravity.START);
        content.addView(composeCard);
        if (lineSelector != null) {
            lineSelector.setHasDraftSupplier(() ->
                (numberInput != null && !numberInput.getText().toString().trim().isEmpty())
                    || (messageInput != null && !messageInput.getText().toString().trim().isEmpty()));
        }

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

    private void onSendClicked() {
        if (bridge == null || lineSelector == null || getContext() == null) return;
        Context c = getContext();
        if (lineSelector.isSelectionInvalidated()) {
            bridge.showError(getString(R.string.guide_line_changed_reselect));
            return;
        }
        JSONObject line = lineSelector.selectedLine();
        if (line == null || !line.optBoolean("enabled")) {
            bridge.showError(getString(R.string.line_unavailable));
            return;
        }
        String target = numberInput == null ? "" : numberInput.getText().toString();
        String body = messageInput == null ? "" : messageInput.getText().toString();

        if (line.optBoolean("is_local")) {
            LocalVowifiController lv = bridge.localVowifi();
            if (lv == null) return;
            final String lineId = line.optString("id");
            final String expectedReaderKey = lineId.startsWith("local:") ? lineId.substring("local:".length()) : "";
            final String rawCardId = line.optString("card_id").trim();
            final String expectedCardId = rawCardId.equals(expectedReaderKey) ? "" : rawCardId;
            final String expectedSessionToken = line.optString("local_session_token").trim();
            bridge.showConfirm(getString(R.string.sms_confirm) + "\n\n" + UiLabels.line(c, line) + "\n" + target,
                () -> dispatchLocalSms(lv, expectedReaderKey, expectedCardId, expectedSessionToken,
                    target, body, new java.util.LinkedHashSet<>()));
            return;
        }

        String mode = lineSelector.selectedMode();
        bridge.showConfirm(getString(R.string.sms_confirm) + "\n\n" + UiLabels.line(c, line)
                + " · " + UiLabels.transport(c, mode) + "\n" + target,
            () -> {
                try {
                    bridge.sendRemoteSms(line, mode, target, body);
                } catch (Exception e) {
                    bridge.showError(e.getMessage());
                }
            });
    }

    private void dispatchLocalSms(LocalVowifiController lv,
                                  String expectedReaderKey,
                                  String expectedCardId,
                                  String expectedSessionToken,
                                  String target,
                                  String body,
                                  java.util.Set<String> acknowledgedUncertainIds) {
        bridge.ioExecutor().execute(() -> {
            try {
                lv.sendSmsForCard(expectedReaderKey, expectedCardId, expectedSessionToken,
                    target, body, acknowledgedUncertainIds);
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!isAdded()) return;
                        if (messageInput != null) messageInput.setText("");
                        bridge.setDraftMessage("");
                        refreshState();
                    });
                }
            } catch (LocalVowifiController.UncertainSmsException uncertain) {
                android.app.Activity act = getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!isAdded()) return;
                        java.util.Set<String> nextAck = new java.util.LinkedHashSet<>(acknowledgedUncertainIds);
                        nextAck.addAll(uncertain.priorMessageIds);
                        String idSummary = String.join(", ", uncertain.priorMessageIds);
                        bridge.showConfirm(
                            getString(R.string.guide_sms_uncertain_resend_confirm, uncertain.recipient, idSummary),
                            () -> dispatchLocalSms(lv, expectedReaderKey, expectedCardId, expectedSessionToken,
                                target, body, nextAck));
                    });
                }
            } catch (Exception e) {
                android.app.Activity act = getActivity();
                if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(e.getMessage()); });
            }
        });
    }

    private void confirmReconcileUncertainSms(LocalVowifiController lv, LocalVowifiController.LocalSmsRecord record) {
        if (bridge == null || lv == null || record == null) return;
        bridge.showConfirm(
            getString(R.string.guide_sms_reconcile_confirm, record.messageId, record.peer),
            () -> bridge.ioExecutor().execute(() -> {
                try {
                    lv.reconcileUncertainSms(record.messageId);
                    android.app.Activity act = getActivity();
                    if (act != null) act.runOnUiThread(() -> { if (isAdded()) refreshState(); });
                } catch (Exception ex) {
                    android.app.Activity act = getActivity();
                    if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
                }
            }));
    }

    private void bindDynamicValues() {
        if (bridge == null || getContext() == null) return;
        Context c = getContext();
        if (messageOperations != null) {
            bindRemoteMessageOperations(c, messageOperations, bridge.isComposingMessage());
        }
        if (!bridge.isComposingMessage()) {
            loadInbox(false);
            renderInbox();
            return;
        }
        if (lineSelector != null) lineSelector.updateSelection(c);
        updateLocalUnreadyNotice();
        updateRecentMessages();
    }

    private void updateLocalUnreadyNotice() {
        if (localUnreadyNoticeCard == null || bridge == null) return;
        UsbReaderArbiter.ReaderSnapshot localReader = LineRouteSelectorHelper.activeLocalReader(bridge);
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        JSONObject sel = lineSelector == null ? null : lineSelector.selectedLine();
        boolean localSelected = sel == null || sel.optBoolean("is_local");
        boolean matchesActive = lvState != null && !lvState.readerKey.isEmpty()
            && (sel == null || sel.optString("id").equals("local:" + lvState.readerKey));
        boolean localReady = matchesActive && lvState.imsRegistered && lvState.messagingAvailable;
        localUnreadyNoticeCard.setVisibility(localReader != null && localSelected && !localReady ? View.VISIBLE : View.GONE);
    }

    private void bindRemoteMessageOperations(Context c, LinearLayout container, boolean composingMode) {
        AgentService service = bridge.service();
        if (container == null || service == null) return;
        JSONObject privateState = service.publicConfig();
        String scope = privateState.optString("account_scope");
        if (privateState.optString("token").isEmpty()
                || !privateState.optString("server").equals(bridge.savedConfig().optString("server"))) {
            container.removeAllViews();
            messageOperationView = "";
            return;
        }
        JSONArray operations = privateState == null ? null : privateState.optJSONArray("message_operations");
        if (operations == null) operations = new JSONArray();
        String sig = scope + "|" + operations + "|" + service.canQueryMessages() + "|" + composingMode;
        if (sig.equals(messageOperationView)) return;
        messageOperationView = sig;
        container.removeAllViews();

        for (int i = operations.length() - 1; i >= 0; i--) {
            JSONObject record = operations.optJSONObject(i);
            if (record == null || !scope.equals(record.optString("scope"))) continue;
            if (!composingMode && MessageJournal.resolved(record)) continue;
            String state = record.optString("state");
            String operation = record.optString("operation_id");
            LinearLayout card = ThemeTokens.card(c,
                state.equals("failure_observed") ? ThemeTokens.errorBg(c) : ThemeTokens.warningBg(c),
                state.equals("failure_observed") ? ThemeTokens.errorStroke(c) : ThemeTokens.warningStroke(c),
                12, 10, 8);
            TextView tv = ThemeTokens.text(c,
                UiLabels.messageState(c, state) + " · " + record.optString("recipient"), 13f);
            tv.setTypeface(null, Typeface.BOLD);
            card.addView(tv);
            if (!MessageJournal.resolved(record)) {
                MaterialButton checkBtn = ThemeTokens.outlinedButton(c, getString(R.string.check_original_message));
                checkBtn.setId(R.id.message_reconcile);
                checkBtn.setEnabled(service.canQueryMessages() && !service.messageChecking(scope, operation));
                checkBtn.setOnClickListener(v -> service.reconcileMessage(scope, operation));
                card.addView(checkBtn);
            }
            container.addView(card);
        }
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
        final class ThreadEntry {
            final long timestampMs;
            final View view;
            ThreadEntry(long timestampMs, View view) {
                this.timestampMs = timestampMs;
                this.view = view;
            }
        }
        List<ThreadEntry> entries = new ArrayList<>();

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
                list.sort((a, b) -> Long.compare(b.observedAtMs, a.observedAtMs));
                LocalVowifiController.LocalSmsRecord last = list.get(0);
                if (!(peer + " " + last.body + " local vowifi").toLowerCase(Locale.ROOT).contains(query)) continue;
                int localUnread = bridge.unreadSmsCountForLocalThread(peer);
                entries.add(new ThreadEntry(
                    last.observedAtMs,
                    buildConversationCard(c, peer, last.body,
                        DateFormat.getTimeInstance(DateFormat.SHORT).format(new Date(last.observedAtMs)),
                        list.size(), localUnread, getString(R.string.local_vowifi_sms_label),
                        () -> openLocalThreadDialog(c, peer, list))));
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
            if (!(peer + " " + body + " " + UiLabels.line(c, line) + " " + card).toLowerCase(Locale.ROOT).contains(query)) continue;

            String lineName = line.optString("name", line.optString("id"));
            if (lineName.isEmpty()) lineName = line.optString("id");
            String chipStr = lineName + (card.isEmpty() ? "" : " · " + UiLabels.middleIccid(card))
                + " · " + UiLabels.transport(c, conv.optString("transport"));
            final String lineId = conv.optString("line_id");
            final String transport = conv.optString("transport");
            long ts = UiLabels.parseTimestampMs(last.optString("received_at",
                last.optString("observed_at", last.optString("created_at"))));
            int remoteUnread = bridge.unreadSmsCountForRemoteThread(lineId, transport, peer);
            entries.add(new ThreadEntry(
                ts,
                buildConversationCard(c, peer,
                    body.isEmpty() ? UiLabels.messageEvent(c, last) : body,
                    UiLabels.messageTime(c, last),
                    conv.optInt("count"),
                    remoteUnread,
                    chipStr,
                    () -> bridge.openConversationThreadDialog(lineId, transport, peer, peer))));
        }

        entries.sort((a, b) -> Long.compare(b.timestampMs, a.timestampMs));
        for (ThreadEntry te : entries) {
            inboxItems.addView(te.view);
        }
        int visible = entries.size();

        if (markAllReadBtn != null) {
            markAllReadBtn.setVisibility(bridge.unreadSmsCount() > 0 ? View.VISIBLE : View.GONE);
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
                                       int count, int unreadCount, String chipStr, Runnable onClick) {
        LinearLayout cardRow = ThemeTokens.card(c, ThemeTokens.bgCard(c),
            unreadCount > 0 ? ThemeTokens.errorStroke(c) : ThemeTokens.strokeCard(c), 12, 11, 8);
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
        if (unreadCount > 0) {
            TextView unreadPill = new TextView(c);
            unreadPill.setText(String.valueOf(Math.min(unreadCount, 99)));
            unreadPill.setTextSize(11f);
            unreadPill.setTypeface(null, Typeface.BOLD);
            unreadPill.setTextColor(0xFFFFFFFF);
            unreadPill.setGravity(Gravity.CENTER);
            unreadPill.setContentDescription(getString(R.string.unread_badge_label, unreadCount));
            unreadPill.setBackground(ThemeTokens.rounded(c, 0xFFB3261E, 0xFFB3261E, 999, 0));
            unreadPill.setPadding(ThemeTokens.dp(c, 7), ThemeTokens.dp(c, 1), ThemeTokens.dp(c, 7), ThemeTokens.dp(c, 1));
            unreadPill.setMinWidth(ThemeTokens.dp(c, 20));
            LinearLayout.LayoutParams ulp = new LinearLayout.LayoutParams(-2, -2);
            ulp.setMarginStart(ThemeTokens.dp(c, 6));
            top.addView(unreadPill, ulp);
        }
        stack.addView(top);

        TextView preview = ThemeTokens.text(c, previewBody, 14f);
        preview.setMaxLines(2);
        preview.setEllipsize(TextUtils.TruncateAt.END);
        preview.setTextColor(ThemeTokens.textPrimary(c));
        if (unreadCount > 0) preview.setTypeface(null, Typeface.BOLD);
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
        if (bridge != null) {
            bridge.markLocalSmsThreadRead(peer);
            renderInbox();
        }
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
            String otp = UiLabels.extractVerificationCode(r.body);
            if (!otp.isEmpty()) {
                MaterialButton otpBtn = ThemeTokens.chip(c, R.drawable.ic_mdd_copy,
                    getString(R.string.copy_otp_code, otp), ThemeTokens.tonalTealText(c),
                    ThemeTokens.bgCard(c), ThemeTokens.tonalTealStroke(c), () -> bridge.copyToClipboard("OTP", otp));
                bubble.addView(otpBtn);
            }
            TextView meta = ThemeTokens.text(c, UiLabels.messageState(c, r.state) + " · "
                + DateFormat.getTimeInstance(DateFormat.SHORT).format(new Date(r.observedAtMs)), 11f);
            meta.setTextColor(ThemeTokens.textSecondary(c));
            bubble.addView(meta);
            if ("uncertain".equals(r.state) && bridge != null && bridge.localVowifi() != null) {
                LocalVowifiController lvCtrl = bridge.localVowifi();
                MaterialButton recBtn = ThemeTokens.outlinedButton(c, getString(R.string.guide_sms_reconcile_btn));
                recBtn.setOnClickListener(v -> confirmReconcileUncertainSms(lvCtrl, r));
                bubble.addView(recBtn);
            }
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

    private void updateRecentMessages() {
        if (messageList == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        JSONArray remoteMessages = MessageJournal.history(bridge.snapshotJson().optJSONArray("messages"));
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
                TextView hdr = ThemeTokens.text(c, getString(R.string.local_vowifi_sms_label) + " · " + r.peer
                    + ("uncertain".equals(r.state) ? " · ?" : ""), 12.5f);
                hdr.setTypeface(null, Typeface.BOLD);
                row.addView(hdr);
                row.addView(ThemeTokens.text(c, r.body, 14f));
                if ("uncertain".equals(r.state) && lv != null) {
                    MaterialButton recBtn = ThemeTokens.outlinedButton(c, getString(R.string.guide_sms_reconcile_btn));
                    recBtn.setOnClickListener(v -> confirmReconcileUncertainSms(lv, r));
                    row.addView(recBtn);
                }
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
        String peer = UiLabels.messagePeer(event);
        String lineId = event.optString("line_id");
        String transport = event.optString("transport");
        boolean outbound = !"received".equals(kind);

        LinearLayout box = ThemeTokens.card(c, ThemeTokens.bgElevated(c), ThemeTokens.strokeCard(c), 12, 10, 8);
        TextView meta = ThemeTokens.text(c,
            (outbound ? getString(R.string.message_to, peer) : getString(R.string.message_from, peer))
                + " · " + UiLabels.transport(c, transport) + " · " + UiLabels.messageEvent(c, event),
            12f);
        meta.setTextColor(ThemeTokens.adaptiveStatusColor(c, UiLabels.messageColor(event)));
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
}
