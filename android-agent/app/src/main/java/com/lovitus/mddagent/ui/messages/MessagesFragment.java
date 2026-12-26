package com.lovitus.mddagent.ui.messages;

import android.app.AlertDialog;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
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
import androidx.recyclerview.widget.DiffUtil;
import androidx.recyclerview.widget.LinearLayoutManager;
import androidx.recyclerview.widget.RecyclerView;
import androidx.recyclerview.widget.SimpleItemAnimator;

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
import java.util.Collections;
import java.util.Date;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Objects;
import java.util.function.Consumer;

/** Unified Messaging Inbox & Composer for Remote VoWiFi/Cellular SMS and Local VoWiFi SIP SMS. */
public final class MessagesFragment extends Fragment {
    private static final int MAX_RECENT_COMPOSE_MESSAGES = 25;

    private FragmentMessagesBinding binding;
    private AppBridge bridge;

    private LineRouteSelectorHelper lineSelector;
    private LinearLayout localUnreadyNoticeCard;
    private TextView sendOnlySmsBanner;
    private TextView inboxSendOnlyBanner;
    private EditText numberInput;
    private EditText messageInput;
    private LinearLayout messageOperations;
    private LinearLayout messageList;

    private EditText inboxSearch;
    private TextView inboxStatus;
    private MaterialButton markAllReadBtn;
    private TextView emptyInboxText;
    private ConversationAdapter inboxAdapter;

    private JSONArray conversations = new JSONArray();
    private String inboxSnapshotKey = "";
    private String inboxFailure = "";
    private boolean inboxLoading;
    private long inboxAccount = -1;
    private long inboxVersion;
    private long inboxDataVersion;
    private String lastInboxRenderSig = "";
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
        if (binding != null) {
            binding.messageConversationList.setAdapter(null);
        }
        binding = null;
        lineSelector = null;
        localUnreadyNoticeCard = null;
        sendOnlySmsBanner = null;
        inboxSendOnlyBanner = null;
        numberInput = null;
        messageInput = null;
        messageOperations = null;
        messageList = null;
        inboxSearch = null;
        inboxStatus = null;
        markAllReadBtn = null;
        emptyInboxText = null;
        inboxAdapter = null;
        lastInboxRenderSig = "";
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
        LinearLayout primaryBar = bridge.primaryBar();
        binding.messagesModeBar.removeAllViews();
        binding.messagesInboxHeader.removeAllViews();
        binding.messagesInboxEmpty.removeAllViews();
        binding.messagesComposeContent.removeAllViews();
        binding.messageConversationList.setAdapter(null);
        if (primaryBar != null) {
            primaryBar.removeAllViews();
            primaryBar.setVisibility(View.GONE);
        }
        lineSelector = null;
        localUnreadyNoticeCard = null;
        sendOnlySmsBanner = null;
        inboxSendOnlyBanner = null;
        numberInput = null;
        messageInput = null;
        messageOperations = null;
        messageList = null;
        inboxSearch = null;
        inboxStatus = null;
        markAllReadBtn = null;
        emptyInboxText = null;
        inboxAdapter = null;
        messageViewKey = "";
        messageOperationView = "";
        inboxSnapshotKey = "";
        lastInboxRenderSig = "";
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
        binding.messagesModeBar.addView(views, vlp);
        views.addOnButtonCheckedListener((group, id, checked) -> {
            if (checked) {
                captureDraft();
                bridge.setComposingMessage(id == R.id.message_compose);
                rebuild();
            }
        });

        if (!composing) {
            binding.messagesInboxPane.setVisibility(View.VISIBLE);
            binding.messagesComposeScroll.setVisibility(View.GONE);
            buildInbox(c, binding.messagesInboxHeader);
        } else {
            binding.messagesInboxPane.setVisibility(View.GONE);
            binding.messagesComposeScroll.setVisibility(View.VISIBLE);
            buildCompose(c, binding.messagesComposeContent, primaryBar);
        }
        bindDynamicValues();
    }

    private void buildInbox(Context c, LinearLayout header) {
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
        header.addView(searchBar, sblp);

        LinearLayout statusRow = ThemeTokens.horizontalRow(c, 0, 6);
        inboxStatus = ThemeTokens.text(c, "", 12f);
        inboxStatus.setId(R.id.message_inbox_status);
        inboxStatus.setPadding(ThemeTokens.dp(c, 4), 0, ThemeTokens.dp(c, 4), 0);
        statusRow.addView(inboxStatus, new LinearLayout.LayoutParams(0, -2, 1));

        markAllReadBtn = ThemeTokens.chip(c, 0, getString(R.string.mark_all_read),
            ThemeTokens.error(c), ThemeTokens.errorBg(c), ThemeTokens.errorStroke(c), () -> {
                bridge.markAllSmsRead();
                inboxDataVersion++;
                renderInbox();
            });
        markAllReadBtn.setId(R.id.message_mark_all_read);
        markAllReadBtn.setVisibility(View.GONE);
        statusRow.addView(markAllReadBtn);
        header.addView(statusRow);

        messageOperations = new LinearLayout(c);
        messageOperations.setId(R.id.message_operations);
        messageOperations.setOrientation(LinearLayout.VERTICAL);
        header.addView(messageOperations);

        inboxSendOnlyBanner = ThemeTokens.text(c, getString(R.string.send_only_sms_banner), 12.5f);
        inboxSendOnlyBanner.setId(R.id.send_only_sms_banner);
        inboxSendOnlyBanner.setTextColor(ThemeTokens.warning(c));
        inboxSendOnlyBanner.setBackground(ThemeTokens.rounded(c, ThemeTokens.warningBg(c), ThemeTokens.warningStroke(c), 10, 1));
        inboxSendOnlyBanner.setPadding(ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 6), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 6));
        inboxSendOnlyBanner.setVisibility(View.GONE);
        LinearLayout.LayoutParams sobLp = new LinearLayout.LayoutParams(-1, -2);
        sobLp.bottomMargin = ThemeTokens.dp(c, 6);
        header.addView(inboxSendOnlyBanner, sobLp);

        RecyclerView rv = binding.messageConversationList;
        if (rv.getLayoutManager() == null) {
            rv.setLayoutManager(new LinearLayoutManager(c));
        }
        rv.setItemViewCacheSize(12);
        if (rv.getItemAnimator() instanceof SimpleItemAnimator) {
            ((SimpleItemAnimator) rv.getItemAnimator()).setSupportsChangeAnimations(false);
        }
        inboxAdapter = new ConversationAdapter(item -> {
            if (!isAdded() || bridge == null || getContext() == null) return;
            if (item.isLocal) {
                openLocalThreadDialog(getContext(), item.peer, item.localItems);
            } else {
                bridge.openConversationThreadDialog(item.lineId, item.transport, item.peer, item.peer);
            }
        });
        rv.setAdapter(inboxAdapter);

        LinearLayout emptyCard = ThemeTokens.surfaceCard(c);
        emptyInboxText = ThemeTokens.text(c, "", 13.5f);
        emptyInboxText.setTextColor(ThemeTokens.textSecondary(c));
        emptyCard.addView(emptyInboxText);
        binding.messagesInboxEmpty.addView(emptyCard);
        binding.messagesInboxEmpty.setVisibility(View.GONE);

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
            String pinnedHosted = UiLabels.hostedBadgeLabel(c, pinned);
            String simSum = pinned.optString("name", pinned.optString("id"))
                + (pinnedHosted.isEmpty() ? "" : " · " + pinnedHosted)
                + " · " + UiLabels.middleIccid(pinned.optString("card_id"));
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

        sendOnlySmsBanner = ThemeTokens.text(c, getString(R.string.send_only_sms_banner), 12.5f);
        sendOnlySmsBanner.setId(R.id.send_only_sms_banner);
        sendOnlySmsBanner.setTextColor(ThemeTokens.warning(c));
        sendOnlySmsBanner.setBackground(ThemeTokens.rounded(c, ThemeTokens.warningBg(c), ThemeTokens.warningStroke(c), 10, 1));
        sendOnlySmsBanner.setPadding(ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 10), ThemeTokens.dp(c, 8));
        sendOnlySmsBanner.setVisibility(View.GONE);
        LinearLayout.LayoutParams csbLp = new LinearLayout.LayoutParams(-1, -2);
        csbLp.bottomMargin = ThemeTokens.dp(c, 8);
        content.addView(sendOnlySmsBanner, csbLp);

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

        if (!line.optBoolean("is_local") && !UiLabels.canSendSms(line)) {
            bridge.showError(getString(R.string.capability_send_sms_not_granted));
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
        if (sendOnlySmsBanner != null) {
            sendOnlySmsBanner.setVisibility(sel != null && UiLabels.isSendOnlySmsLine(sel) ? View.VISIBLE : View.GONE);
        }
    }

    private void bindRemoteMessageOperations(Context c, LinearLayout container, boolean composingMode) {
        AgentService service = bridge.service();
        if (container == null || service == null) return;
        JSONObject privateState = service.publicConfig();
        String scope = privateState.optString("account_scope");
        if (privateState.optString("token").isEmpty()
                || !privateState.optString("server").equals(bridge.savedConfig().optString("server"))) {
            if (container.getChildCount() > 0) container.removeAllViews();
            messageOperationView = "";
            return;
        }
        JSONArray operations = privateState.optJSONArray("message_operations");
        if (operations == null) operations = new JSONArray();
        StringBuilder sigBuf = new StringBuilder();
        sigBuf.append(scope).append('|').append(service.canQueryMessages())
            .append('|').append(composingMode).append('|').append(operations.length());
        for (int i = operations.length() - 1; i >= 0; i--) {
            JSONObject rec = operations.optJSONObject(i);
            if (rec == null || !scope.equals(rec.optString("scope"))) continue;
            if (!composingMode && MessageJournal.resolved(rec)) continue;
            String opId = rec.optString("operation_id");
            sigBuf.append(';').append(opId)
                .append(':').append(rec.optString("state"))
                .append(':').append(rec.optString("submission_state"))
                .append(':').append(service.messageChecking(scope, opId));
        }
        String sig = sigBuf.toString();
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
            String failureDetail = record.optString("failure_detail").trim();
            if (!failureDetail.isEmpty() && ("not_dispatched".equals(state) || "failure_observed".equals(state))) {
                TextView detailTv = ThemeTokens.text(c, failureDetail, 12f);
                detailTv.setTextColor(ThemeTokens.error(c));
                card.addView(detailTv);
            }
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
        if (inboxAdapter == null || bridge == null) return;
        long account = bridge.accountEpoch();
        if (inboxAccount != account) {
            inboxAccount = account;
            inboxVersion++;
            inboxDataVersion++;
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
        String key = messageArrayFingerprint(msgs);
        if (inboxLoading || (!manual && key.equals(inboxSnapshotKey))) return;
        inboxSnapshotKey = key;
        inboxLoading = true;
        inboxFailure = "";
        final long ver = ++inboxVersion;
        if (inboxStatus != null && getContext() != null) {
            inboxStatus.setText(R.string.reading_conversations);
            inboxStatus.setTextColor(ThemeTokens.neutral(getContext()));
        }
        bridge.loadRemoteConversations(rows -> {
            if (!isAdded() || ver != inboxVersion || account != bridge.accountEpoch()) return;
            inboxLoading = false;
            conversations = rows == null ? new JSONArray() : rows;
            inboxDataVersion++;
            renderInbox();
        }, failure -> {
            if (!isAdded() || ver != inboxVersion || account != bridge.accountEpoch()) return;
            inboxLoading = false;
            inboxFailure = failure == null ? "" : failure;
            inboxDataVersion++;
            if (inboxStatus != null && getContext() != null) {
                inboxStatus.setText(inboxFailure);
                inboxStatus.setTextColor(ThemeTokens.error(getContext()));
            }
            renderInbox();
        });
    }

    private void renderInbox() {
        if (inboxAdapter == null || binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        String query = inboxSearch == null ? "" : inboxSearch.getText().toString().trim().toLowerCase(Locale.ROOT);

        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        int localSize = (lvState == null || lvState.smsMessages == null) ? 0 : lvState.smsMessages.size();
        String localSig = localMessagesFingerprint(lvState == null ? null : lvState.smsMessages);
        JSONArray lines = bridge.linesArray();
        String sig = inboxVersion + "|" + inboxDataVersion + "|" + inboxLoading
            + "|" + conversations.length()
            + "|" + localSig
            + "|" + bridge.unreadSmsCount()
            + "|" + query
            + "|" + bridge.isOnline()
            + "|" + inboxFailure
            + "|" + linesFingerprint(lines)
            + "|" + bridge.currentGrantRevision()
            + "|" + bridge.accountEpoch();
        if (sig.equals(lastInboxRenderSig)) return;
        lastInboxRenderSig = sig;

        boolean hasSendOnlyLine = false;
        for (int i = 0; i < lines.length(); i++) {
            if (UiLabels.isSendOnlySmsLine(lines.optJSONObject(i))) {
                hasSendOnlyLine = true;
                break;
            }
        }
        if (inboxSendOnlyBanner != null) {
            inboxSendOnlyBanner.setVisibility(hasSendOnlyLine ? View.VISIBLE : View.GONE);
        }

        List<ConversationItem> entries = new ArrayList<>();

        // 1. Local VoWiFi SMS threads
        if (localSize > 0) {
            Map<String, List<LocalVowifiController.LocalSmsRecord>> byPeer = new LinkedHashMap<>();
            for (LocalVowifiController.LocalSmsRecord r : lvState.smsMessages) {
                byPeer.computeIfAbsent(r.peer, k -> new ArrayList<>()).add(r);
            }
            String localChip = getString(R.string.local_vowifi_sms_label);
            DateFormat shortTime = DateFormat.getTimeInstance(DateFormat.SHORT);
            for (Map.Entry<String, List<LocalVowifiController.LocalSmsRecord>> entry : byPeer.entrySet()) {
                String peer = entry.getKey();
                List<LocalVowifiController.LocalSmsRecord> list = entry.getValue();
                list.sort((a, b) -> Long.compare(b.observedAtMs, a.observedAtMs));
                LocalVowifiController.LocalSmsRecord last = list.get(0);
                if (!query.isEmpty() && !(peer + " " + last.body + " local vowifi").toLowerCase(Locale.ROOT).contains(query)) {
                    continue;
                }
                int localUnread = bridge.unreadSmsCountForLocalThread(peer);
                String timeLabel = shortTime.format(new Date(last.observedAtMs));
                String timeCount = timeLabel + " · "
                    + getResources().getQuantityString(R.plurals.history_event_count, list.size(), list.size());
                String unreadDesc = localUnread > 0 ? getString(R.string.unread_badge_label, localUnread) : "";
                entries.add(new ConversationItem(
                    "local:" + peer,
                    true,
                    peer,
                    "",
                    "vowifi",
                    avatarText(peer),
                    peer.isEmpty() ? getString(R.string.number_unavailable) : peer,
                    timeCount,
                    last.body,
                    localChip,
                    list.size(),
                    localUnread,
                    unreadDesc,
                    last.observedAtMs,
                    list
                ));
            }
        }

        // 2. Remote Conversations
        for (int i = 0; i < conversations.length(); i++) {
            JSONObject conv = conversations.optJSONObject(i);
            if (conv == null) continue;
            JSONObject last = conv.optJSONObject("last");
            if (last == null) last = new JSONObject();
            String lineId = conv.optString("line_id");
            String transport = conv.optString("transport");
            JSONObject line = bridge.messageLine(lineId);
            boolean canReadLineSms = UiLabels.canReadReceivedSms(line);
            if (!canReadLineSms && "received".equals(last.optString("kind"))) {
                continue;
            }
            String peer = conv.optString("peer");
            String body = (!canReadLineSms && "received".equals(last.optString("kind"))) ? "" : last.optString("body");
            String card = line.optString("card_id");
            if (!query.isEmpty()
                    && !(peer + " " + body + " " + UiLabels.line(c, line) + " " + card).toLowerCase(Locale.ROOT).contains(query)) {
                continue;
            }

            String lineName = line.optString("name", line.optString("id"));
            if (lineName.isEmpty()) lineName = line.optString("id");
            String hostedBadge = UiLabels.hostedBadgeLabel(c, line);
            String chipStr = lineName
                + (hostedBadge.isEmpty() ? "" : " · " + hostedBadge)
                + (card.isEmpty() ? "" : " · " + UiLabels.middleIccid(card))
                + " · " + UiLabels.transport(c, transport);
            long ts = UiLabels.parseTimestampMs(last.optString("received_at",
                last.optString("observed_at", last.optString("created_at"))));
            int remoteUnread = canReadLineSms ? bridge.unreadSmsCountForRemoteThread(lineId, transport, peer) : 0;
            int count = conv.optInt("count");
            String timeCount = UiLabels.messageTime(c, last) + " · "
                + getResources().getQuantityString(R.plurals.history_event_count, count, count);
            String preview = body.isEmpty() ? UiLabels.messageEvent(c, last) : body;
            String unreadDesc = remoteUnread > 0 ? getString(R.string.unread_badge_label, remoteUnread) : "";
            entries.add(new ConversationItem(
                "remote:" + lineId + "|" + transport + "|" + peer,
                false,
                peer,
                lineId,
                transport,
                avatarText(peer),
                peer.isEmpty() ? getString(R.string.number_unavailable) : peer,
                timeCount,
                preview,
                chipStr,
                count,
                remoteUnread,
                unreadDesc,
                ts,
                Collections.emptyList()
            ));
        }

        entries.sort((a, b) -> Long.compare(b.timestampMs, a.timestampMs));
        inboxAdapter.submitItems(entries);
        int visible = entries.size();

        if (markAllReadBtn != null) {
            markAllReadBtn.setVisibility(bridge.unreadSmsCount() > 0 ? View.VISIBLE : View.GONE);
        }

        if (inboxStatus != null) {
            if (inboxLoading && visible == 0) {
                inboxStatus.setText(R.string.reading_conversations);
                inboxStatus.setTextColor(ThemeTokens.neutral(c));
            } else if (!bridge.isOnline() && visible == 0) {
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

        if (emptyInboxText != null) {
            if (visible == 0) {
                emptyInboxText.setText(R.string.no_conversations);
                binding.messagesInboxEmpty.setVisibility(View.VISIBLE);
            } else {
                emptyInboxText.setText("");
                binding.messagesInboxEmpty.setVisibility(View.GONE);
            }
        }
    }

    private static String avatarText(String peer) {
        String digits = peer == null ? "" : peer.replaceAll("[^0-9A-Za-z]", "");
        return digits.isEmpty() ? "#" : digits.substring(Math.max(0, digits.length() - 2));
    }

    private void openLocalThreadDialog(Context c, String peer, List<LocalVowifiController.LocalSmsRecord> items) {
        if (bridge != null) {
            bridge.markLocalSmsThreadRead(peer);
            inboxDataVersion++;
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
        JSONArray rawMsgs = bridge.snapshotJson().optJSONArray("messages");
        LocalVowifiController lv = bridge.localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        int localCount = (lvState == null || lvState.smsMessages == null) ? 0 : lvState.smsMessages.size();
        String localSig = localMessagesFingerprint(lvState == null ? null : lvState.smsMessages);
        String key = messageArrayFingerprint(rawMsgs) + "|" + localSig + "|" + bridge.currentGrantRevision() + "|" + bridge.accountEpoch();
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

        JSONArray remoteMessages = MessageJournal.history(rawMsgs == null ? new JSONArray() : rawMsgs);
        if (remoteMessages.length() == 0 && localCount == 0) {
            TextView empty = ThemeTokens.text(c, getString(R.string.no_conversations), 13f);
            empty.setTextColor(ThemeTokens.textSecondary(c));
            messageList.addView(empty);
            return;
        }

        int totalRemote = remoteMessages.length();
        int startIdx = Math.max(0, totalRemote - MAX_RECENT_COMPOSE_MESSAGES);
        for (int i = totalRemote - 1; i >= startIdx; i--) {
            JSONObject ev = remoteMessages.optJSONObject(i);
            if (ev == null) continue;
            if ("received".equals(ev.optString("kind"))) {
                JSONObject evLine = bridge.messageLine(ev.optString("line_id"));
                if (!UiLabels.canReadReceivedSms(evLine)) continue;
            }
            messageList.addView(buildRemoteMessageRow(c, ev));
        }
    }

    private View buildRemoteMessageRow(Context c, JSONObject event) {
        String kind = event.optString("kind");
        String body = event.optString("body").trim();
        String peer = UiLabels.messagePeer(event);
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

    private static final long FNV_OFFSET = 0xcbf29ce484222325L;
    private static final long FNV_PRIME = 0x100000001b3L;

    private static long fnvMixString(long h, String s) {
        if (s != null) {
            for (int i = 0; i < s.length(); i++) {
                h ^= s.charAt(i);
                h *= FNV_PRIME;
            }
        }
        h ^= 0x1fL;
        return h * FNV_PRIME;
    }

    private static long fnvMixLong(long h, long v) {
        for (int shift = 0; shift < 64; shift += 8) {
            h ^= (v >>> shift) & 0xffL;
            h *= FNV_PRIME;
        }
        return h;
    }

    /**
     * Lightweight O(n) FNV-1a 64-bit fingerprint over all elements of the bounded snapshot
     * messages array (zero JSONArray.toString allocation), so delivery/receipt/failure updates
     * on interior items (1..n-2) always invalidate inbox and compose caches.
     */
    public static String messageArrayFingerprint(JSONArray msgs) {
        if (msgs == null || msgs.length() == 0) return "0";
        int n = msgs.length();
        long h = fnvMixLong(FNV_OFFSET, n);
        for (int i = 0; i < n; i++) {
            JSONObject o = msgs.optJSONObject(i);
            if (o == null) {
                h = fnvMixLong(h, -1L);
                continue;
            }
            h = fnvMixString(h, o.optString("event_id"));
            h = fnvMixString(h, o.optString("message_id"));
            h = fnvMixString(h, o.optString("kind"));
            h = fnvMixString(h, o.optString("state"));
            h = fnvMixString(h, o.optString("delivery_state"));
            h = fnvMixString(h, o.optString("observed_at"));
            h = fnvMixString(h, o.optString("direction"));
            h = fnvMixString(h, o.optString("body"));
        }
        return n + ":" + Long.toHexString(h);
    }

    private static String localMessagesFingerprint(List<LocalVowifiController.LocalSmsRecord> items) {
        if (items == null || items.isEmpty()) return "0";
        int n = items.size();
        long h = fnvMixLong(FNV_OFFSET, n);
        for (int i = 0; i < n; i++) {
            LocalVowifiController.LocalSmsRecord r = items.get(i);
            if (r == null) {
                h = fnvMixLong(h, -1L);
                continue;
            }
            h = fnvMixString(h, r.messageId);
            h = fnvMixString(h, r.peer);
            h = fnvMixString(h, r.state);
            h = fnvMixLong(h, r.observedAtMs);
            h = fnvMixString(h, r.body);
        }
        return n + ":" + Long.toHexString(h);
    }

    private static String linesFingerprint(JSONArray lines) {
        if (lines == null || lines.length() == 0) return "0";
        int n = lines.length();
        long h = fnvMixLong(FNV_OFFSET, n);
        for (int i = 0; i < n; i++) {
            JSONObject l = lines.optJSONObject(i);
            if (l == null) {
                h = fnvMixLong(h, -1L);
                continue;
            }
            h = fnvMixString(h, l.optString("id"));
            h = fnvMixString(h, l.optString("name"));
            h = fnvMixString(h, l.optString("card_id"));
            h = fnvMixString(h, l.optString("number"));
            h = fnvMixString(h, l.optString("execution_mode"));
            h = fnvMixString(h, l.optString("management"));
            h = fnvMixString(h, l.optString("host_label"));
            h = fnvMixString(h, l.optString("host_agent_id"));
        }
        return n + ":" + Long.toHexString(h);
    }

    private static final class ConversationItem {
        final String stableKey;
        final boolean isLocal;
        final String peer;
        final String lineId;
        final String transport;
        final String avatarText;
        final String titleText;
        final String timeCountText;
        final String previewBody;
        final String chipText;
        final int count;
        final int unreadCount;
        final String unreadContentDesc;
        final long timestampMs;
        final List<LocalVowifiController.LocalSmsRecord> localItems;

        ConversationItem(String stableKey, boolean isLocal, String peer, String lineId, String transport,
                         String avatarText, String titleText, String timeCountText, String previewBody,
                         String chipText, int count, int unreadCount, String unreadContentDesc,
                         long timestampMs, List<LocalVowifiController.LocalSmsRecord> localItems) {
            this.stableKey = stableKey;
            this.isLocal = isLocal;
            this.peer = peer;
            this.lineId = lineId;
            this.transport = transport;
            this.avatarText = avatarText;
            this.titleText = titleText;
            this.timeCountText = timeCountText;
            this.previewBody = previewBody;
            this.chipText = chipText;
            this.count = count;
            this.unreadCount = unreadCount;
            this.unreadContentDesc = unreadContentDesc;
            this.timestampMs = timestampMs;
            this.localItems = localItems;
        }

        boolean contentEquals(ConversationItem o) {
            if (this == o) return true;
            if (o == null || isLocal != o.isLocal || count != o.count
                    || unreadCount != o.unreadCount || timestampMs != o.timestampMs) {
                return false;
            }
            if (!Objects.equals(avatarText, o.avatarText)
                    || !Objects.equals(titleText, o.titleText)
                    || !Objects.equals(timeCountText, o.timeCountText)
                    || !Objects.equals(previewBody, o.previewBody)
                    || !Objects.equals(chipText, o.chipText)) {
                return false;
            }
            if (isLocal) {
                if (localItems.size() != o.localItems.size()) return false;
                if (!localItems.isEmpty()) {
                    LocalVowifiController.LocalSmsRecord a = localItems.get(0);
                    LocalVowifiController.LocalSmsRecord b = o.localItems.get(0);
                    return Objects.equals(a.messageId, b.messageId) && Objects.equals(a.state, b.state);
                }
            }
            return true;
        }
    }

    private static final class ConversationViewHolder extends RecyclerView.ViewHolder {
        final LinearLayout cardRow;
        final TextView avatar;
        final TextView title;
        final TextView at;
        final TextView unreadPill;
        final TextView preview;
        final TextView chip;
        final GradientDrawable bgNormal;
        final GradientDrawable bgUnread;
        ConversationItem boundItem;
        Boolean boundUnreadState;

        ConversationViewHolder(LinearLayout cardRow, TextView avatar, TextView title, TextView at,
                               TextView unreadPill, TextView preview, TextView chip,
                               GradientDrawable bgNormal, GradientDrawable bgUnread,
                               Consumer<ConversationItem> onClick) {
            super(cardRow);
            this.cardRow = cardRow;
            this.avatar = avatar;
            this.title = title;
            this.at = at;
            this.unreadPill = unreadPill;
            this.preview = preview;
            this.chip = chip;
            this.bgNormal = bgNormal;
            this.bgUnread = bgUnread;
            this.cardRow.setOnClickListener(v -> {
                if (boundItem != null) onClick.accept(boundItem);
            });
        }

        void bind(ConversationItem item) {
            boundItem = item;
            boolean isUnread = item.unreadCount > 0;
            if (boundUnreadState == null || boundUnreadState != isUnread) {
                boundUnreadState = isUnread;
                cardRow.setBackground(isUnread ? bgUnread : bgNormal);
                preview.setTypeface(null, isUnread ? Typeface.BOLD : Typeface.NORMAL);
            }
            avatar.setText(item.avatarText);
            title.setText(item.titleText);
            at.setText(item.timeCountText);
            if (isUnread) {
                unreadPill.setText(String.valueOf(Math.min(item.unreadCount, 99)));
                unreadPill.setContentDescription(item.unreadContentDesc);
                if (unreadPill.getVisibility() != View.VISIBLE) unreadPill.setVisibility(View.VISIBLE);
            } else if (unreadPill.getVisibility() != View.GONE) {
                unreadPill.setVisibility(View.GONE);
            }
            preview.setText(item.previewBody);
            chip.setText(item.chipText);
        }

        static ConversationViewHolder create(Context c, Consumer<ConversationItem> onClick) {
            GradientDrawable bgNormal = ThemeTokens.rounded(c, ThemeTokens.bgCard(c), ThemeTokens.strokeCard(c), 16, 1);
            GradientDrawable bgUnread = ThemeTokens.rounded(c, ThemeTokens.bgCard(c), ThemeTokens.errorStroke(c), 16, 1);

            LinearLayout cardRow = new LinearLayout(c);
            cardRow.setOrientation(LinearLayout.VERTICAL);
            cardRow.setBackground(bgNormal);
            cardRow.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 11),
                ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 11));
            RecyclerView.LayoutParams rootLp = new RecyclerView.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            rootLp.bottomMargin = ThemeTokens.dp(c, 8);
            cardRow.setLayoutParams(rootLp);
            cardRow.setClickable(true);
            cardRow.setFocusable(true);

            LinearLayout outer = new LinearLayout(c);
            outer.setOrientation(LinearLayout.HORIZONTAL);
            outer.setGravity(Gravity.TOP);

            TextView avatar = new TextView(c);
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
            TextView title = ThemeTokens.text(c, "", 15.5f);
            title.setTypeface(null, Typeface.BOLD);
            title.setSingleLine(true);
            title.setEllipsize(TextUtils.TruncateAt.END);
            top.addView(title, new LinearLayout.LayoutParams(0, -2, 1));

            TextView at = ThemeTokens.text(c, "", 11f);
            at.setTextColor(ThemeTokens.textSecondary(c));
            at.setSingleLine(true);
            top.addView(at, new LinearLayout.LayoutParams(-2, -2));

            TextView unreadPill = new TextView(c);
            unreadPill.setTextSize(11f);
            unreadPill.setTypeface(null, Typeface.BOLD);
            unreadPill.setTextColor(0xFFFFFFFF);
            unreadPill.setGravity(Gravity.CENTER);
            unreadPill.setBackground(ThemeTokens.rounded(c, 0xFFB3261E, 0xFFB3261E, 999, 0));
            unreadPill.setPadding(ThemeTokens.dp(c, 7), ThemeTokens.dp(c, 1), ThemeTokens.dp(c, 7), ThemeTokens.dp(c, 1));
            unreadPill.setMinWidth(ThemeTokens.dp(c, 20));
            unreadPill.setVisibility(View.GONE);
            LinearLayout.LayoutParams ulp = new LinearLayout.LayoutParams(-2, -2);
            ulp.setMarginStart(ThemeTokens.dp(c, 6));
            top.addView(unreadPill, ulp);
            stack.addView(top);

            TextView preview = ThemeTokens.text(c, "", 14f);
            preview.setMaxLines(2);
            preview.setEllipsize(TextUtils.TruncateAt.END);
            preview.setTextColor(ThemeTokens.textPrimary(c));
            stack.addView(preview);

            TextView chip = ThemeTokens.text(c, "", 11f);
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
            return new ConversationViewHolder(cardRow, avatar, title, at, unreadPill, preview, chip,
                bgNormal, bgUnread, onClick);
        }
    }

    private static final class ConversationAdapter extends RecyclerView.Adapter<ConversationViewHolder> {
        private final Consumer<ConversationItem> onClick;
        private List<ConversationItem> items = Collections.emptyList();

        ConversationAdapter(Consumer<ConversationItem> onClick) {
            this.onClick = onClick;
        }

        void submitItems(List<ConversationItem> next) {
            final List<ConversationItem> oldList = this.items;
            final List<ConversationItem> newList = next == null ? Collections.emptyList() : next;
            DiffUtil.DiffResult diff = DiffUtil.calculateDiff(new DiffUtil.Callback() {
                @Override public int getOldListSize() { return oldList.size(); }
                @Override public int getNewListSize() { return newList.size(); }
                @Override public boolean areItemsTheSame(int oldPos, int newPos) {
                    return oldList.get(oldPos).stableKey.equals(newList.get(newPos).stableKey);
                }
                @Override public boolean areContentsTheSame(int oldPos, int newPos) {
                    return oldList.get(oldPos).contentEquals(newList.get(newPos));
                }
            });
            this.items = newList;
            diff.dispatchUpdatesTo(this);
        }

        @NonNull
        @Override
        public ConversationViewHolder onCreateViewHolder(@NonNull ViewGroup parent, int viewType) {
            return ConversationViewHolder.create(parent.getContext(), onClick);
        }

        @Override
        public void onBindViewHolder(@NonNull ConversationViewHolder holder, int position) {
            holder.bind(items.get(position));
        }

        @Override
        public int getItemCount() {
            return items.size();
        }
    }
}
