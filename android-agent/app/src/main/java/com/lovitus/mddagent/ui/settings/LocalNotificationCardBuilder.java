package com.lovitus.mddagent.ui.settings;

import android.app.Activity;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.text.InputType;
import android.view.View;
import android.widget.ArrayAdapter;
import android.widget.CheckBox;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.Spinner;
import android.widget.TextView;
import android.widget.Toast;

import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.local.LocalNotificationDispatcher;
import com.lovitus.mddagent.local.LocalNotificationStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.ThemeTokens;

import java.text.DateFormat;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Date;
import java.util.List;
import java.util.Locale;

/**
 * Material 3 Settings card replicating WebUI outbound notifications locally on Android
 * (Telegram Bot API + SMTP Email) with Local Proxy Pool egress selection, 1-tap test
 * buttons, remote-event opt-in, and a bounded redacted delivery log.
 */
final class LocalNotificationCardBuilder {
    private LocalNotificationCardBuilder() {}

    static void addCard(Fragment host,
                        Context c,
                        LinearLayout content,
                        AppBridge bridge,
                        Runnable onReload) {
        LocalNotificationStore store = bridge.localNotificationStore();
        LocalNotificationDispatcher dispatcher = bridge.localNotificationDispatcher();
        if (store == null) return;

        LocalNotificationStore.Snapshot snap = store.snapshot();
        LocalVowifiController lv = bridge.localVowifi();
        List<LocalProxyPoolStore.ProxyProfile> poolProfiles =
            (lv != null && lv.proxyPool() != null)
                ? lv.proxyPool().snapshot().profiles
                : Collections.emptyList();

        LinearLayout card = ThemeTokens.surfaceCard(c);
        card.setId(R.id.outbound_notify_card);
        card.addView(ThemeTokens.sectionTitle(c, R.string.outbound_notify_section));

        TextView subtitle = ThemeTokens.text(c, c.getString(R.string.outbound_notify_subtitle), 12f);
        subtitle.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams subLp = new LinearLayout.LayoutParams(-1, -2);
        subLp.bottomMargin = ThemeTokens.dp(c, 8);
        card.addView(subtitle, subLp);

        // Delivery log views declared upfront so test buttons can refresh receipts in place
        // without discarding unsaved text in form inputs.
        LinearLayout historyBox = new LinearLayout(c);
        historyBox.setOrientation(LinearLayout.VERTICAL);
        MaterialButton[] clearLogBtnRef = new MaterialButton[1];
        Runnable refreshHistory = () -> {
            historyBox.removeAllViews();
            List<LocalNotificationStore.DeliveryReceipt> receipts = store.snapshot().history;
            if (clearLogBtnRef[0] != null) {
                clearLogBtnRef[0].setVisibility(receipts.isEmpty() ? View.GONE : View.VISIBLE);
            }
            if (receipts.isEmpty()) {
                TextView emptyTv = ThemeTokens.text(c, c.getString(R.string.outbound_notify_history_empty), 12f);
                emptyTv.setTextColor(ThemeTokens.textSecondary(c));
                historyBox.addView(emptyTv);
                return;
            }
            DateFormat fmt = DateFormat.getTimeInstance(DateFormat.MEDIUM);
            for (LocalNotificationStore.DeliveryReceipt r : receipts) {
                String line = fmt.format(new Date(r.timestampMs))
                    + " · " + r.channel.toUpperCase(Locale.ROOT)
                    + " · " + r.eventType
                    + " · " + (r.ok ? ("OK " + r.latencyMs + "ms") : ("ERR: " + r.detail));
                TextView row = ThemeTokens.text(c, line, 11.5f);
                row.setTypeface(Typeface.MONOSPACE);
                row.setTextColor(r.ok ? ThemeTokens.ok(c) : ThemeTokens.error(c));
                row.setPadding(0, ThemeTokens.dp(c, 2), 0, ThemeTokens.dp(c, 2));
                historyBox.addView(row);
            }
        };

        // 1. Telegram Bot sub-card
        LinearLayout tgBox = ThemeTokens.slateCard(c);
        TextView tgTitle = ThemeTokens.text(c, c.getString(R.string.outbound_notify_tg_title), 14f);
        tgTitle.setTypeface(null, Typeface.BOLD);
        tgBox.addView(tgTitle);

        MaterialSwitch tgEnable = new MaterialSwitch(c);
        tgEnable.setText(R.string.outbound_notify_tg_enable);
        tgEnable.setChecked(snap.telegram.enabled);
        tgBox.addView(tgEnable);

        EditText tgToken = ThemeTokens.outlinedInput(c, tgBox, 0, R.string.outbound_notify_tg_token,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD, true, snap.telegram.botToken);
        EditText tgChatId = ThemeTokens.outlinedInput(c, tgBox, 0, R.string.outbound_notify_tg_chat_id,
            InputType.TYPE_CLASS_TEXT, true, snap.telegram.chatId);

        ProxyOptionList tgProxyOpts = buildProxyOptions(c, poolProfiles, snap.telegram.proxyId);
        Spinner tgProxySpinner = addProxySpinner(c, tgBox, tgProxyOpts, snap.telegram.proxyId);

        EventCheckboxes tgEvents = addEventCheckboxes(c, tgBox, snap.telegram.events);

        TextView tgStatus = ThemeTokens.text(c, "", 12f);
        tgStatus.setVisibility(View.GONE);
        MaterialButton testTgBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.outbound_notify_test_tg));
        LinearLayout.LayoutParams tglp = new LinearLayout.LayoutParams(-1, -2);
        tglp.topMargin = ThemeTokens.dp(c, 6);
        tgBox.addView(testTgBtn, tglp);
        tgBox.addView(tgStatus);
        card.addView(tgBox);

        // 2. Email (SMTP) sub-card
        LinearLayout emBox = ThemeTokens.slateCard(c);
        LinearLayout.LayoutParams emBoxLp = new LinearLayout.LayoutParams(-1, -2);
        emBoxLp.topMargin = ThemeTokens.dp(c, 10);
        emBox.setLayoutParams(emBoxLp);

        TextView emTitle = ThemeTokens.text(c, c.getString(R.string.outbound_notify_email_title), 14f);
        emTitle.setTypeface(null, Typeface.BOLD);
        emBox.addView(emTitle);

        MaterialSwitch emEnable = new MaterialSwitch(c);
        emEnable.setText(R.string.outbound_notify_email_enable);
        emEnable.setChecked(snap.email.enabled);
        emBox.addView(emEnable);

        EditText emHost = ThemeTokens.outlinedInput(c, emBox, 0, R.string.outbound_notify_smtp_host,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI, true, snap.email.host);
        EditText emPort = ThemeTokens.outlinedInput(c, emBox, 0, R.string.outbound_notify_smtp_port,
            InputType.TYPE_CLASS_NUMBER, true, String.valueOf(snap.email.port));

        TextView secLbl = ThemeTokens.text(c, c.getString(R.string.outbound_notify_smtp_security), 12f);
        secLbl.setTextColor(ThemeTokens.textSecondary(c));
        emBox.addView(secLbl);

        MaterialButtonToggleGroup secGroup = new MaterialButtonToggleGroup(c);
        secGroup.setSingleSelection(true);
        secGroup.setSelectionRequired(true);
        String[] secVals = {
            LocalNotificationStore.SECURITY_AUTO,
            LocalNotificationStore.SECURITY_TLS,
            LocalNotificationStore.SECURITY_STARTTLS
        };
        int[] secLabels = {
            R.string.outbound_notify_smtp_sec_auto,
            R.string.outbound_notify_smtp_sec_tls,
            R.string.outbound_notify_smtp_sec_starttls
        };
        int[] secIds = new int[3];
        for (int i = 0; i < 3; i++) {
            MaterialButton b = ThemeTokens.outlinedButton(c, c.getString(secLabels[i]));
            b.setId(View.generateViewId());
            secIds[i] = b.getId();
            b.setCheckable(true);
            b.setMinHeight(ThemeTokens.dp(c, 44));
            b.setMinimumHeight(ThemeTokens.dp(c, 44));
            b.setTextSize(12.5f);
            b.setBackgroundTintList(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
            b.setTextColor(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
            secGroup.addView(b, new LinearLayout.LayoutParams(0, -2, 1));
            if (secVals[i].equalsIgnoreCase(snap.email.security)) {
                secGroup.check(secIds[i]);
            }
        }
        if (secGroup.getCheckedButtonId() == View.NO_ID) secGroup.check(secIds[0]);
        LinearLayout.LayoutParams sglp = new LinearLayout.LayoutParams(-1, -2);
        sglp.topMargin = ThemeTokens.dp(c, 4);
        sglp.bottomMargin = ThemeTokens.dp(c, 6);
        emBox.addView(secGroup, sglp);

        EditText emUser = ThemeTokens.outlinedInput(c, emBox, 0, R.string.outbound_notify_smtp_user,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_EMAIL_ADDRESS, true, snap.email.username);
        EditText emPass = ThemeTokens.outlinedInput(c, emBox, 0, R.string.outbound_notify_smtp_pass,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD, true, snap.email.password);
        EditText emFrom = ThemeTokens.outlinedInput(c, emBox, 0, R.string.outbound_notify_smtp_from,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_EMAIL_ADDRESS, true, snap.email.from);
        EditText emTo = ThemeTokens.outlinedInput(c, emBox, 0, R.string.outbound_notify_smtp_to,
            InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_EMAIL_ADDRESS, true, snap.email.to);

        ProxyOptionList emProxyOpts = buildProxyOptions(c, poolProfiles, snap.email.proxyId);
        Spinner emProxySpinner = addProxySpinner(c, emBox, emProxyOpts, snap.email.proxyId);

        EventCheckboxes emEvents = addEventCheckboxes(c, emBox, snap.email.events);

        TextView emStatus = ThemeTokens.text(c, "", 12f);
        emStatus.setVisibility(View.GONE);
        MaterialButton testEmBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.outbound_notify_test_email));
        LinearLayout.LayoutParams emlp = new LinearLayout.LayoutParams(-1, -2);
        emlp.topMargin = ThemeTokens.dp(c, 6);
        emBox.addView(testEmBtn, emlp);
        emBox.addView(emStatus);
        card.addView(emBox);

        // 3. Remote Core Forwarding Opt-in (default OFF)
        MaterialSwitch forwardRemote = new MaterialSwitch(c);
        forwardRemote.setText(R.string.outbound_notify_forward_remote);
        forwardRemote.setChecked(snap.forwardRemoteEvents);
        LinearLayout.LayoutParams frLp = new LinearLayout.LayoutParams(-1, -2);
        frLp.topMargin = ThemeTokens.dp(c, 8);
        card.addView(forwardRemote, frLp);

        // Draft extractors shared between Test & Save
        java.util.function.Supplier<LocalNotificationStore.TelegramConfig> readTgDraft = () -> {
            int idx = Math.max(0, Math.min(tgProxyOpts.ids.size() - 1, tgProxySpinner.getSelectedItemPosition()));
            return new LocalNotificationStore.TelegramConfig(
                tgEnable.isChecked(),
                tgToken.getText().toString(),
                tgChatId.getText().toString(),
                tgProxyOpts.ids.get(idx),
                tgEvents.read()
            );
        };
        java.util.function.Supplier<LocalNotificationStore.EmailConfig> readEmDraft = () -> {
            int idx = Math.max(0, Math.min(emProxyOpts.ids.size() - 1, emProxySpinner.getSelectedItemPosition()));
            int parsedPort = 465;
            try {
                String rawPort = emPort.getText().toString().trim();
                if (!rawPort.isEmpty()) parsedPort = Integer.parseInt(rawPort);
            } catch (NumberFormatException ignored) {
                parsedPort = -1;
            }
            int checkedSec = secGroup.getCheckedButtonId();
            String sec = LocalNotificationStore.SECURITY_AUTO;
            for (int i = 0; i < secIds.length; i++) {
                if (secIds[i] == checkedSec) {
                    sec = secVals[i];
                    break;
                }
            }
            return new LocalNotificationStore.EmailConfig(
                emEnable.isChecked(),
                emHost.getText().toString(),
                parsedPort,
                sec,
                emUser.getText().toString(),
                emPass.getText().toString(),
                emFrom.getText().toString(),
                emTo.getText().toString(),
                emProxyOpts.ids.get(idx),
                emEvents.read()
            );
        };

        // Wire Test Telegram
        testTgBtn.setOnClickListener(v -> {
            if (dispatcher == null) return;
            LocalNotificationStore.TelegramConfig draft = readTgDraft.get();
            testTgBtn.setEnabled(false);
            tgStatus.setVisibility(View.VISIBLE);
            tgStatus.setText(R.string.outbound_notify_testing);
            tgStatus.setTextColor(ThemeTokens.neutral(c));
            bridge.ioExecutor().execute(() -> {
                LocalNotificationDispatcher.DeliverOutcome out = dispatcher.testTelegramSync(
                    draft,
                    c.getString(R.string.outbound_notify_test_title),
                    c.getString(R.string.outbound_notify_test_body),
                    null
                );
                Activity act = host.getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!host.isAdded()) return;
                        testTgBtn.setEnabled(true);
                        if (out.ok) {
                            tgStatus.setText(c.getString(R.string.outbound_notify_test_ok, out.latencyMs));
                            tgStatus.setTextColor(ThemeTokens.ok(c));
                        } else {
                            tgStatus.setText(c.getString(R.string.outbound_notify_test_failed,
                                out.error.isEmpty() ? out.code : out.error));
                            tgStatus.setTextColor(ThemeTokens.error(c));
                        }
                        refreshHistory.run();
                    });
                }
            });
        });

        // Wire Test Email
        testEmBtn.setOnClickListener(v -> {
            if (dispatcher == null) return;
            LocalNotificationStore.EmailConfig draft = readEmDraft.get();
            testEmBtn.setEnabled(false);
            emStatus.setVisibility(View.VISIBLE);
            emStatus.setText(R.string.outbound_notify_testing);
            emStatus.setTextColor(ThemeTokens.neutral(c));
            bridge.ioExecutor().execute(() -> {
                LocalNotificationDispatcher.DeliverOutcome out = dispatcher.testEmailSync(
                    draft,
                    c.getString(R.string.outbound_notify_test_title),
                    c.getString(R.string.outbound_notify_test_body),
                    null
                );
                Activity act = host.getActivity();
                if (act != null) {
                    act.runOnUiThread(() -> {
                        if (!host.isAdded()) return;
                        testEmBtn.setEnabled(true);
                        if (out.ok) {
                            emStatus.setText(c.getString(R.string.outbound_notify_test_ok, out.latencyMs));
                            emStatus.setTextColor(ThemeTokens.ok(c));
                        } else {
                            emStatus.setText(c.getString(R.string.outbound_notify_test_failed,
                                out.error.isEmpty() ? out.code : out.error));
                            emStatus.setTextColor(ThemeTokens.error(c));
                        }
                        refreshHistory.run();
                    });
                }
            });
        });

        // 4. Save Notification Settings Button
        MaterialButton saveBtn = ThemeTokens.tonalButton(c, c.getString(R.string.outbound_notify_save), 0);
        LinearLayout.LayoutParams saveLp = new LinearLayout.LayoutParams(-1, -2);
        saveLp.topMargin = ThemeTokens.dp(c, 8);
        saveBtn.setOnClickListener(v -> {
            LocalNotificationStore.TelegramConfig tgCfg = readTgDraft.get();
            LocalNotificationStore.EmailConfig emCfg = readEmDraft.get();
            boolean fwdRemote = forwardRemote.isChecked();
            bridge.ioExecutor().execute(() -> {
                try {
                    store.saveConfig(tgCfg, emCfg, fwdRemote);
                    Activity act = host.getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (!host.isAdded()) return;
                            Toast.makeText(c, R.string.outbound_notify_saved_toast, Toast.LENGTH_SHORT).show();
                            onReload.run();
                        });
                    }
                } catch (Exception ex) {
                    Activity act = host.getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (host.isAdded()) bridge.showError(ex.getMessage());
                        });
                    }
                }
            });
        });
        card.addView(saveBtn, saveLp);

        // 5. Recent Delivery Log
        LinearLayout logHdr = ThemeTokens.horizontalRow(c, 12, 4);
        TextView logTitle = ThemeTokens.text(c, c.getString(R.string.outbound_notify_history_title), 13f);
        logTitle.setTypeface(null, Typeface.BOLD);
        logHdr.addView(logTitle, new LinearLayout.LayoutParams(0, -2, 1));

        MaterialButton clearLogBtn = ThemeTokens.chip(c, 0, c.getString(R.string.outbound_notify_clear_log),
            ThemeTokens.textSecondary(c), ThemeTokens.bgPage(c), ThemeTokens.strokeCard(c), () ->
                bridge.ioExecutor().execute(() -> {
                    store.clearHistory();
                    Activity act = host.getActivity();
                    if (act != null) act.runOnUiThread(() -> { if (host.isAdded()) refreshHistory.run(); });
                }));
        clearLogBtnRef[0] = clearLogBtn;
        logHdr.addView(clearLogBtn);
        card.addView(logHdr);
        card.addView(historyBox);
        refreshHistory.run();

        content.addView(card);
    }

    private static final class ProxyOptionList {
        final List<String> ids = new ArrayList<>();
        final List<String> labels = new ArrayList<>();
    }

    private static ProxyOptionList buildProxyOptions(Context c,
                                                     List<LocalProxyPoolStore.ProxyProfile> profiles,
                                                     String currentProxyId) {
        ProxyOptionList opts = new ProxyOptionList();
        opts.ids.add(LocalProxyPoolStore.MODE_DIRECT);
        opts.labels.add(c.getString(R.string.local_proxy_direct_option));
        for (LocalProxyPoolStore.ProxyProfile p : profiles) {
            opts.ids.add(p.id);
            opts.labels.add(p.name + " (" + p.redactedSummary() + ")");
        }
        String normalized = LocalProxyPoolStore.normalizeProxyId(currentProxyId);
        if (!LocalProxyPoolStore.MODE_DIRECT.equals(normalized) && !opts.ids.contains(normalized)) {
            opts.ids.add(normalized);
            opts.labels.add("Missing: " + normalized);
        }
        return opts;
    }

    private static Spinner addProxySpinner(Context c, LinearLayout parent, ProxyOptionList opts, String selectedId) {
        TextView lbl = ThemeTokens.text(c, c.getString(R.string.outbound_notify_egress_label), 12f);
        lbl.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams llp = new LinearLayout.LayoutParams(-1, -2);
        llp.topMargin = ThemeTokens.dp(c, 4);
        parent.addView(lbl, llp);

        Spinner spinner = new Spinner(c);
        ArrayAdapter<String> adapter = new ArrayAdapter<>(c, android.R.layout.simple_spinner_item, opts.labels);
        adapter.setDropDownViewResource(android.R.layout.simple_spinner_dropdown_item);
        spinner.setAdapter(adapter);
        int idx = opts.ids.indexOf(LocalProxyPoolStore.normalizeProxyId(selectedId));
        spinner.setSelection(Math.max(0, idx), false);
        LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(-1, -2);
        slp.bottomMargin = ThemeTokens.dp(c, 4);
        parent.addView(spinner, slp);
        return spinner;
    }

    private static final class EventCheckboxes {
        final CheckBox sms;
        final CheckBox call;
        final CheckBox fault;

        EventCheckboxes(CheckBox sms, CheckBox call, CheckBox fault) {
            this.sms = sms;
            this.call = call;
            this.fault = fault;
        }

        LocalNotificationStore.EventFlags read() {
            return new LocalNotificationStore.EventFlags(sms.isChecked(), call.isChecked(), fault.isChecked());
        }
    }

    private static EventCheckboxes addEventCheckboxes(Context c, LinearLayout parent,
                                                      LocalNotificationStore.EventFlags initial) {
        CheckBox sms = new CheckBox(c);
        sms.setText(R.string.outbound_notify_event_sms);
        sms.setChecked(initial.incomingSms);
        parent.addView(sms);

        CheckBox call = new CheckBox(c);
        call.setText(R.string.outbound_notify_event_call);
        call.setChecked(initial.incomingCall);
        parent.addView(call);

        CheckBox fault = new CheckBox(c);
        fault.setText(R.string.outbound_notify_event_fault);
        fault.setChecked(initial.faultAlert);
        parent.addView(fault);

        return new EventCheckboxes(sms, call, fault);
    }
}
