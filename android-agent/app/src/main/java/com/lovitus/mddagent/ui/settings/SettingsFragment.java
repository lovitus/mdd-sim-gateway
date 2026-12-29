package com.lovitus.mddagent.ui.settings;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.os.Bundle;
import android.text.InputType;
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
import com.lovitus.mddagent.databinding.FragmentSettingsBinding;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.PhoneLinkCompanionController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.InfoPopoverHelper;
import com.lovitus.mddagent.ui.common.InlineErrorBanner;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbPreferences;

import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;

/**
 * Settings workspace for Core Connection, Local VoWiFi overrides, USB Auto-Connect defaults, and Diagnostics.
 */
public final class SettingsFragment extends Fragment {
    private FragmentSettingsBinding binding;
    private AppBridge bridge;
    private String builtDepsKey = "";

    @Override
    public void onAttach(@NonNull Context context) {
        super.onAttach(context);
        if (context instanceof AppBridge) bridge = (AppBridge) context;
    }

    @Nullable
    @Override
    public View onCreateView(@NonNull LayoutInflater inflater, @Nullable ViewGroup container,
                             @Nullable Bundle savedInstanceState) {
        binding = FragmentSettingsBinding.inflate(inflater, container, false);
        render();
        if (bridge != null && bridge.consumePendingOpenAdvancedCompatDialog()) {
            binding.getRoot().post(this::openAdvancedCompatDialog);
        }
        return binding.getRoot();
    }

    @Override
    public void onDestroyView() {
        super.onDestroyView();
        binding = null;
        builtDepsKey = "";
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        if (!currentDepsKey().equals(builtDepsKey)) {
            render();
        }
        if (bridge.consumePendingOpenAdvancedCompatDialog()) {
            binding.getRoot().post(this::openAdvancedCompatDialog);
        }
    }

    public void openAdvancedCompatDialog() {
        if (bridge == null || getContext() == null || !isAdded()) return;
        AdvancedCompatDialog.show(getContext(), bridge);
    }

    private String currentDepsKey() {
        if (bridge == null) return "";
        LocalVowifiController lv = bridge.localVowifi();
        String localCard = (lv == null || lv.state().simIdentity == null) ? "" : lv.state().simIdentity.iccid;
        AgentService svc = bridge.service();
        String hostedProblem = (svc != null && bridge.isPublishLocalLines() && getContext() != null)
            ? svc.hostedLineStatusSummary(getContext()) : "";
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc = bridge.phoneLinkCompanion();
        String plKey;
        if (plc == null) {
            plKey = "none";
        } else {
            StringBuilder plSb = new StringBuilder();
            String vs = plc.voiceStrategy() == null ? "" : plc.voiceStrategy();
            plSb.append(plc.state().name()).append(':')
                .append(plc.isSingleSimDedicatedVoiceEnabled()).append(':')
                .append(plc.blockingReason()).append(':')
                .append(vs).append(':')
                .append(plc.oemVendor()).append(':')
                .append(plc.isOemSmsSetupNeeded()).append(':')
                .append(plc.oemSmsMissingSummary());
            List<PhoneLinkCompanionController.VoiceStrategyProbe> probes = plc.voiceStrategyProbes();
            if (probes != null) {
                for (PhoneLinkCompanionController.VoiceStrategyProbe probe : probes) {
                    if (probe == null) continue;
                    plSb.append('|').append(probe.strategy).append(':').append(probe.status).append(':').append(probe.detail);
                }
            }
            for (com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line : plc.activeLines()) {
                plSb.append(';').append(line.structuralSignature());
            }
            plKey = plSb.toString();
        }
        com.lovitus.mddagent.PermissionReadiness.KeepAliveReadiness kr = bridge.keepAliveReadiness();
        com.lovitus.mddagent.ProcessExitMonitor.AbnormalKill kill = bridge.lastAbnormalKill();
        com.lovitus.mddagent.local.CompatibilityPreferences cp = bridge.compatibilityPreferences();
        return (bridge.usbPreferences() != null) + "|"
            + (lv != null) + "|"
            + (bridge.localNotificationStore() != null) + "|"
            + kr.structureKey() + "|"
            + (kill == null ? 0L : kill.timestampMs) + "|"
            + (cp == null ? "" : cp.structureKey()) + "|"
            + localCard + "|"
            + bridge.isLoggedIn() + "|"
            + bridge.isMemberRole() + "|"
            + bridge.hasAgentCredential() + "|"
            + (svc != null && svc.available()) + "|"
            + (svc != null && svc.isIntentSaving()) + "|"
            + bridge.isPublishLocalLines() + "|"
            + bridge.isRootInternalEsimEnabled() + "|"
            + bridge.isRootSuBinaryPresent() + "|"
            + hostedProblem + "|"
            + plKey + "|"
            + bridge.savedConfig().optString("server");
    }

    private void render() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        builtDepsKey = currentDepsKey();
        LinearLayout content = binding.settingsContent;
        content.removeAllViews();

        JSONObject cfg = bridge.savedConfig();

        // 0. Abnormal Background Kill Banner (if an unacknowledged system/ROM kill exists)
        com.lovitus.mddagent.ProcessExitMonitor.AbnormalKill kill = bridge.lastAbnormalKill();
        if (!com.lovitus.mddagent.PermissionReadiness.isInstrumentationTestProcess() && kill != null) {
            LinearLayout killCard = ThemeTokens.card(c, ThemeTokens.errorBg(c), ThemeTokens.errorStroke(c), 14, 12, 12);
            killCard.setId(R.id.settings_kill_alert_card);
            TextView kTitle = ThemeTokens.text(c, getString(R.string.kill_alert_title), 14.5f);
            kTitle.setTypeface(null, Typeface.BOLD);
            kTitle.setTextColor(ThemeTokens.error(c));
            killCard.addView(kTitle);

            TextView kBody = ThemeTokens.text(c, getString(R.string.kill_alert_body, kill.summaryText()), 12.5f);
            kBody.setTextColor(ThemeTokens.textSecondary(c));
            LinearLayout.LayoutParams kblp = new LinearLayout.LayoutParams(-1, -2);
            kblp.topMargin = ThemeTokens.dp(c, 4);
            killCard.addView(kBody, kblp);

            LinearLayout kRow1 = ThemeTokens.horizontalRow(c, 8, 0);
            MaterialButton kAutoBtn = ThemeTokens.tonalButton(c, getString(R.string.perm_open_autostart), 0);
            kAutoBtn.setOnClickListener(v -> bridge.openAutoStartSettings(c.getPackageName()));
            ThemeTokens.addWeighted(kRow1, kAutoBtn, 0);

            MaterialButton kBatBtn = ThemeTokens.outlinedButton(c, getString(R.string.perm_open_miui_battery));
            kBatBtn.setOnClickListener(v -> bridge.openVendorBatteryPolicySettings(c.getPackageName(), getString(R.string.app_name)));
            ThemeTokens.addWeighted(kRow1, kBatBtn, 8);
            killCard.addView(kRow1);

            MaterialButton kAckBtn = ThemeTokens.outlinedButton(c, getString(R.string.kill_alert_ack));
            kAckBtn.setId(R.id.settings_kill_ack_btn);
            kAckBtn.setOnClickListener(v -> bridge.acknowledgeAbnormalKill());
            LinearLayout.LayoutParams kalp = new LinearLayout.LayoutParams(-1, -2);
            kalp.topMargin = ThemeTokens.dp(c, 6);
            killCard.addView(kAckBtn, kalp);
            content.addView(killCard);
        }

        // 1. Core Connection Card
        LinearLayout connCard = ThemeTokens.surfaceCard(c);
        LinearLayout connHdr = ThemeTokens.horizontalRow(c, 0, 4);
        connHdr.addView(ThemeTokens.sectionTitle(c, R.string.connection_section), new LinearLayout.LayoutParams(0, -2, 1));
        String serverUrl = cfg.optString("server").trim();
        ImageButton connInfoBtn = InfoPopoverHelper.createButton(c, getString(R.string.connection_section), 36, () -> {
            List<InfoPopoverHelper.SpecItem> specs = new ArrayList<>();
            InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_server_url),
                serverUrl.isEmpty() ? getString(R.string.gateway_not_configured) : serverUrl);
            if (!serverUrl.isEmpty()) {
                InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_tls_mode),
                    getString(cfg.optString("pin").isEmpty() ? R.string.tls_system : R.string.tls_pinned));
            }
            InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_host_agent), cfg.optString("agent_id").trim());
            return specs;
        });
        connHdr.addView(connInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 36), ThemeTokens.dp(c, 36)));
        connCard.addView(connHdr);

        MaterialButton gwBtn;
        if (!serverUrl.isEmpty()) {
            TextView srv = ThemeTokens.text(c, serverUrl, 15f);
            srv.setTypeface(null, Typeface.BOLD);
            connCard.addView(srv);

            TextView tls = ThemeTokens.text(c,
                getString(cfg.optString("pin").isEmpty() ? R.string.tls_system : R.string.tls_pinned), 12.5f);
            tls.setTextColor(ThemeTokens.textSecondary(c));
            connCard.addView(tls);

            gwBtn = ThemeTokens.tonalButton(c, getString(R.string.gateway), 0);
            gwBtn.setId(R.id.gateway_manage);
            gwBtn.setOnClickListener(v -> bridge.openGatewayBrowser());
        } else {
            TextView offlineTv = ThemeTokens.text(c, getString(R.string.gateway_not_configured), 13.5f);
            offlineTv.setTextColor(ThemeTokens.textSecondary(c));
            connCard.addView(offlineTv);

            gwBtn = ThemeTokens.outlinedButton(c, getString(R.string.connect_gateway_cta));
            gwBtn.setId(R.id.gateway_manage);
            gwBtn.setOnClickListener(v -> bridge.openGatewayHub());
        }
        LinearLayout.LayoutParams gwLp = new LinearLayout.LayoutParams(-1, -2);
        gwLp.topMargin = ThemeTokens.dp(c, 8);
        connCard.addView(gwBtn, gwLp);

        if (bridge.isLoggedIn()) {
            MaterialButton usageBtn = ThemeTokens.outlinedButton(c, getString(R.string.my_usage_btn));
            usageBtn.setId(R.id.my_usage_btn);
            usageBtn.setOnClickListener(v -> bridge.openMyUsageDialog());
            LinearLayout.LayoutParams ulp = new LinearLayout.LayoutParams(-1, -2);
            ulp.topMargin = ThemeTokens.dp(c, 8);
            connCard.addView(usageBtn, ulp);
        }

        AgentService svc = bridge.service();
        boolean memberRole = bridge.isMemberRole();
        boolean hasAgentCred = !memberRole && bridge.hasAgentCredential();
        boolean intentSaving = svc != null && svc.isIntentSaving();
        boolean canTogglePublish = !memberRole && (hasAgentCred || (svc != null && svc.available())) && !intentSaving;
        MaterialSwitch publishSwitch = new MaterialSwitch(c);
        publishSwitch.setId(R.id.publish_local_lines_switch);
        publishSwitch.setText(R.string.publish_local_lines_switch);
        publishSwitch.setMinHeight(ThemeTokens.dp(c, 48));
        publishSwitch.setChecked(hasAgentCred && bridge.isPublishLocalLines());
        publishSwitch.setEnabled(canTogglePublish);
        publishSwitch.setOnCheckedChangeListener((btn, checked) -> {
            if (bridge.isMemberRole()) return;
            bridge.setPublishLocalLines(checked);
        });
        LinearLayout.LayoutParams pubLp = new LinearLayout.LayoutParams(-1, -2);
        pubLp.topMargin = ThemeTokens.dp(c, 8);
        connCard.addView(publishSwitch, pubLp);

        String hostedProblem = (hasAgentCred && bridge.isPublishLocalLines() && svc != null)
            ? svc.hostedLineStatusSummary(c) : "";
        TextView pubHint = ThemeTokens.text(c, memberRole
            ? getString(R.string.member_owner_only_readers_note)
            : (!hostedProblem.isEmpty()
                ? hostedProblem
                : getString((hasAgentCred || (svc != null && svc.available()))
                    ? R.string.publish_local_lines_hint : R.string.publish_local_lines_need_enroll)), 12f);
        pubHint.setTextColor((memberRole || !hostedProblem.isEmpty()) ? ThemeTokens.warning(c) : ThemeTokens.textSecondary(c));
        pubHint.setSingleLine(false);
        connCard.addView(pubHint);
        content.addView(connCard);

        // 1b. Optional PhoneLink Companion Card (Internal Android SIM Hosting — owner-only publishing)
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc = memberRole ? null : bridge.phoneLinkCompanion();
        if (plc != null) {
            LinearLayout plCard = ThemeTokens.surfaceCard(c);
            LinearLayout plHdr = ThemeTokens.horizontalRow(c, 0, 4);
            plHdr.addView(ThemeTokens.sectionTitle(c, R.string.phonelink_companion_section),
                new LinearLayout.LayoutParams(0, -2, 1));
            ImageButton plInfoBtn = InfoPopoverHelper.createButton(c,
                getString(R.string.phonelink_companion_section), 36, () -> buildPhoneLinkSpecs(c, plc));
            plHdr.addView(plInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 36), ThemeTokens.dp(c, 36)));
            plCard.addView(plHdr);

            int statusRes;
            switch (plc.state()) {
                case INSTALLED_NOT_ACTIVATED: statusRes = R.string.phonelink_status_not_activated; break;
                case ACTIVATED:
                case TELEPHONY_PROBED: statusRes = R.string.phonelink_status_activated; break;
                case SMS_READY: statusRes = R.string.phonelink_status_sms_ready; break;
                case VOICE_READY: statusRes = R.string.phonelink_status_voice_ready; break;
                case BINDER_DEAD: statusRes = R.string.phonelink_status_binder_dead; break;
                case REBOOT_REQUIRED: statusRes = R.string.phonelink_status_reboot_required; break;
                case NOT_INSTALLED:
                default: statusRes = R.string.phonelink_status_not_installed; break;
            }
            TextView plStatusTv = ThemeTokens.text(c, getString(statusRes), 13.5f);
            plStatusTv.setSingleLine(false);
            plCard.addView(plStatusTv);

            String activeStrategy = plc.voiceStrategy() == null ? "" : plc.voiceStrategy().trim();
            if (!activeStrategy.isEmpty()) {
                TextView stratTv = ThemeTokens.text(c,
                    getString(R.string.phonelink_voice_strategy_label, activeStrategy), 12f);
                stratTv.setTextColor(ThemeTokens.ok(c));
                plCard.addView(stratTv);
            }

            if (!plc.blockingReason().isEmpty()) {
                boolean incallUnavailable = "incall_music_unavailable".equals(plc.blockingReason());
                TextView blockTv = ThemeTokens.text(c,
                    incallUnavailable ? getString(R.string.phonelink_voice_unavailable_summary) : plc.blockingReason(), 12f);
                blockTv.setTextColor(incallUnavailable ? ThemeTokens.textSecondary(c) : ThemeTokens.warning(c));
                blockTv.setSingleLine(false);
                plCard.addView(blockTv);
            }

            com.lovitus.mddagent.local.CompatibilityPreferences compatPrefs = bridge.compatibilityPreferences();
            boolean voiceCompatAlert = compatPrefs != null
                && compatPrefs.needsVoiceCompatAttention(plc.isActivated(), plc.blockingReason());
            if (voiceCompatAlert) {
                InlineErrorBanner voiceBanner = new InlineErrorBanner(c);
                voiceBanner.showWarning(
                    getString(R.string.compat_voice_banner_title),
                    getString(R.string.compat_voice_banner_body),
                    getString(R.string.compat_alert_goto_advanced),
                    this::openAdvancedCompatDialog);
                LinearLayout.LayoutParams vblp = new LinearLayout.LayoutParams(-1, -2);
                vblp.topMargin = ThemeTokens.dp(c, 8);
                vblp.bottomMargin = ThemeTokens.dp(c, 4);
                plCard.addView(voiceBanner, vblp);
            }

            boolean smsCompatAlert = compatPrefs == null
                ? plc.isOemSmsSetupNeeded()
                : compatPrefs.needsSmsCompatAttention(plc.isActivated(), plc.isOemSmsSetupNeeded());
            if (smsCompatAlert && !plc.companionPackage().isEmpty()) {
                InlineErrorBanner oemBanner = new InlineErrorBanner(c);
                String warnBody = getString(R.string.phonelink_oem_sms_warning_body);
                if (!plc.oemSmsMissingSummary().isEmpty()) {
                    warnBody = warnBody + "\n" + getString(
                        R.string.phonelink_oem_sms_missing_line, plc.oemSmsMissingSummary());
                }
                oemBanner.showWarning(
                    getString(R.string.phonelink_oem_sms_warning_title),
                    warnBody,
                    getString(R.string.compat_alert_goto_advanced),
                    this::openAdvancedCompatDialog);
                LinearLayout.LayoutParams oemLp = new LinearLayout.LayoutParams(-1, -2);
                oemLp.topMargin = ThemeTokens.dp(c, 8);
                oemLp.bottomMargin = ThemeTokens.dp(c, 4);
                plCard.addView(oemBanner, oemLp);
            }

            java.util.List<com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine> plLines = plc.activeLines();
            for (com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line : plLines) {
                int slotNum = line.slotIndex + 1;
                String lineText;
                int lineColor;
                if (line.voiceReady && line.smsReady) {
                    lineText = getString(R.string.phonelink_line_voice_ready, slotNum);
                    lineColor = ThemeTokens.ok(c);
                } else if (line.smsReady) {
                    if ("incall_music_unavailable".equals(line.blockingReason)) {
                        lineText = getString(R.string.phonelink_line_voice_unavailable, slotNum);
                    } else {
                        lineText = getString(R.string.phonelink_line_sms_ready, slotNum);
                    }
                    lineColor = ThemeTokens.textSecondary(c);
                } else {
                    String reason = line.blockingReason.isEmpty() ? getString(R.string.not_available) : line.blockingReason;
                    lineText = getString(R.string.phonelink_line_degraded, slotNum, reason);
                    lineColor = ThemeTokens.warning(c);
                }
                TextView lineTv = ThemeTokens.text(c, lineText, 12f);
                lineTv.setTextColor(lineColor);
                lineTv.setSingleLine(false);
                plCard.addView(lineTv);
            }

            LinearLayout plBtnRow = new LinearLayout(c);
            plBtnRow.setOrientation(LinearLayout.HORIZONTAL);
            LinearLayout.LayoutParams btnRowLp = new LinearLayout.LayoutParams(-1, -2);
            btnRowLp.topMargin = ThemeTokens.dp(c, 8);
            MaterialButton copyAdbBtn = ThemeTokens.outlinedButton(c, getString(R.string.phonelink_copy_adb_action));
            copyAdbBtn.setOnClickListener(v -> bridge.copyToClipboard("ADB", plc.adbActivationCommand()));
            MaterialButton refreshPlBtn = ThemeTokens.tonalButton(c, getString(R.string.phonelink_refresh_action), 0);
            refreshPlBtn.setOnClickListener(v -> bridge.ioExecutor().execute(plc::probeAndBind));
            plBtnRow.addView(copyAdbBtn, new LinearLayout.LayoutParams(0, -2, 1f));
            LinearLayout.LayoutParams refLp = new LinearLayout.LayoutParams(0, -2, 1f);
            refLp.leftMargin = ThemeTokens.dp(c, 8);
            plBtnRow.addView(refreshPlBtn, refLp);
            plCard.addView(plBtnRow, btnRowLp);

            boolean companionActivated = plc.state() == com.lovitus.mddagent.local.PhoneLinkCompanionController.State.ACTIVATED
                || plc.state() == com.lovitus.mddagent.local.PhoneLinkCompanionController.State.TELEPHONY_PROBED
                || plc.state() == com.lovitus.mddagent.local.PhoneLinkCompanionController.State.SMS_READY
                || plc.state() == com.lovitus.mddagent.local.PhoneLinkCompanionController.State.VOICE_READY;
            MaterialSwitch voiceOptIn = new MaterialSwitch(c);
            voiceOptIn.setText(R.string.phonelink_dedicated_voice_switch);
            voiceOptIn.setMinHeight(ThemeTokens.dp(c, 48));
            voiceOptIn.setChecked(plc.isSingleSimDedicatedVoiceEnabled());
            voiceOptIn.setEnabled(companionActivated);
            voiceOptIn.setOnCheckedChangeListener((b, checked) -> bridge.setPhoneLinkDedicatedVoiceEnabled(checked));
            LinearLayout.LayoutParams vLp = new LinearLayout.LayoutParams(-1, -2);
            vLp.topMargin = ThemeTokens.dp(c, 6);
            plCard.addView(voiceOptIn, vLp);

            TextView voiceHint = ThemeTokens.text(c, getString(R.string.phonelink_dedicated_voice_hint), 12f);
            voiceHint.setTextColor(ThemeTokens.textSecondary(c));
            voiceHint.setSingleLine(false);
            plCard.addView(voiceHint);
            content.addView(plCard);
        }

        // 1c. Opt-In Tier-3 Root Internal-Slot eSIM Mode (OpenEUICC-compatible)
        {
            LinearLayout rootEsimCard = ThemeTokens.surfaceCard(c);
            rootEsimCard.addView(ThemeTokens.sectionTitle(c, R.string.esim_root_section));
            MaterialSwitch rootEsimSwitch = new MaterialSwitch(c);
            rootEsimSwitch.setText(R.string.esim_root_mode_switch);
            rootEsimSwitch.setMinHeight(ThemeTokens.dp(c, 48));
            rootEsimSwitch.setChecked(bridge.isRootInternalEsimEnabled());
            rootEsimSwitch.setOnCheckedChangeListener((b, checked) -> bridge.setRootInternalEsimEnabled(checked));
            rootEsimCard.addView(rootEsimSwitch);

            boolean suDetected = bridge.isRootSuBinaryPresent();
            TextView suStatusTv = ThemeTokens.text(c,
                getString(suDetected ? R.string.esim_root_su_detected : R.string.esim_root_su_not_detected), 12f);
            suStatusTv.setTextColor(suDetected ? ThemeTokens.ok(c) : ThemeTokens.textSecondary(c));
            suStatusTv.setSingleLine(false);
            rootEsimCard.addView(suStatusTv);

            TextView rootEsimHint = ThemeTokens.text(c, getString(R.string.esim_root_mode_hint), 12f);
            rootEsimHint.setTextColor(ThemeTokens.textSecondary(c));
            rootEsimHint.setSingleLine(false);
            rootEsimCard.addView(rootEsimHint);
            content.addView(rootEsimCard);
        }

        // 1d. Advanced Settings (OEM Voice & SMS Compatibility — Non-Root & Zero-Module Runtime Root)
        if (!memberRole) {
            LinearLayout advCard = ThemeTokens.surfaceCard(c);
            advCard.setId(R.id.settings_advanced_compat_card);
            advCard.addView(ThemeTokens.sectionTitle(c, R.string.compat_advanced_section_title));

            TextView advHint = ThemeTokens.text(c, getString(R.string.compat_advanced_section_hint), 12f);
            advHint.setTextColor(ThemeTokens.textSecondary(c));
            advHint.setSingleLine(false);
            advCard.addView(advHint);

            com.lovitus.mddagent.local.CompatibilityPreferences cp = bridge.compatibilityPreferences();
            if (cp != null) {
                com.lovitus.mddagent.local.CompatibilityPreferences.DomainState vSt = cp.voiceState();
                com.lovitus.mddagent.local.CompatibilityPreferences.DomainState sSt = cp.smsState();
                String vLabel = cp.isVoiceVerified()
                    ? getString(R.string.compat_status_verified)
                    : ((plc != null && cp.needsVoiceCompatAttention(plc.isActivated(), plc.blockingReason()))
                        ? getString(R.string.compat_status_unverified)
                        : getString(R.string.compat_status_standard_ok));
                String sLabel = cp.isSmsVerified()
                    ? getString(R.string.compat_status_verified)
                    : ((plc != null && cp.needsSmsCompatAttention(plc.isActivated(), plc.isOemSmsSetupNeeded()))
                        ? getString(R.string.compat_status_unverified)
                        : getString(R.string.compat_status_standard_ok));

                TextView vSum = ThemeTokens.text(c,
                    getString(R.string.compat_advanced_summary_voice, vSt.strategy, vLabel), 12f);
                vSum.setTextColor(cp.isVoiceVerified() ? ThemeTokens.ok(c) : ThemeTokens.textSecondary(c));
                LinearLayout.LayoutParams vslp = new LinearLayout.LayoutParams(-1, -2);
                vslp.topMargin = ThemeTokens.dp(c, 6);
                advCard.addView(vSum, vslp);

                TextView sSum = ThemeTokens.text(c,
                    getString(R.string.compat_advanced_summary_sms, sSt.strategy, sLabel), 12f);
                sSum.setTextColor(cp.isSmsVerified() ? ThemeTokens.ok(c) : ThemeTokens.textSecondary(c));
                advCard.addView(sSum);
            }

            MaterialButton openAdvBtn = ThemeTokens.tonalButton(c, getString(R.string.compat_advanced_open_btn), 0);
            openAdvBtn.setId(R.id.settings_open_advanced_compat_btn);
            openAdvBtn.setOnClickListener(v -> openAdvancedCompatDialog());
            LinearLayout.LayoutParams advBtnLp = new LinearLayout.LayoutParams(-1, -2);
            advBtnLp.topMargin = ThemeTokens.dp(c, 8);
            advCard.addView(openAdvBtn, advBtnLp);
            content.addView(advCard);
        }

        // 2. USB Auto-Connect Defaults Card
        UsbPreferences usbPrefs = bridge.usbPreferences();
        if (usbPrefs != null) {
            UsbPreferences.GlobalDefaults def = usbPrefs.getGlobalDefaults();
            LinearLayout usbCard = ThemeTokens.surfaceCard(c);
            usbCard.addView(ThemeTokens.sectionTitle(c, R.string.usb_defaults_section));

            MaterialSwitch autoAttach = new MaterialSwitch(c);
            autoAttach.setText(R.string.usb_auto_connect);
            autoAttach.setChecked(def.defaultAutoConnect);
            usbCard.addView(autoAttach);

            MaterialSwitch autoShare = new MaterialSwitch(c);
            autoShare.setText(R.string.usb_auto_share_online);
            autoShare.setChecked(!memberRole && def.defaultAutoShareWhenOnline);
            autoShare.setEnabled(!memberRole);
            usbCard.addView(autoShare);

            MaterialButtonToggleGroup prefMode = new MaterialButtonToggleGroup(c);
            prefMode.setSingleSelection(true);
            prefMode.setSelectionRequired(true);
            UsbPreferences.PreferredMode[] modes = {
                UsbPreferences.PreferredMode.AUTO,
                UsbPreferences.PreferredMode.LOCAL,
                UsbPreferences.PreferredMode.REMOTE
            };
            int[] modeLabels = {
                R.string.usb_preferred_mode_auto,
                R.string.usb_preferred_mode_local,
                R.string.usb_preferred_mode_remote
            };
            int[] btnIds = new int[3];
            for (int i = 0; i < 3; i++) {
                MaterialButton b = ThemeTokens.outlinedButton(c, getString(modeLabels[i]));
                b.setId(View.generateViewId());
                btnIds[i] = b.getId();
                b.setCheckable(true);
                b.setMinHeight(ThemeTokens.dp(c, 48));
                b.setMinimumHeight(ThemeTokens.dp(c, 48));
                b.setBackgroundTintList(new ColorStateList(
                    new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                    new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
                b.setTextColor(new ColorStateList(
                    new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                    new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
                if (memberRole && modes[i] == UsbPreferences.PreferredMode.REMOTE) {
                    b.setEnabled(false);
                }
                prefMode.addView(b, new LinearLayout.LayoutParams(0, -2, 1));
                UsbPreferences.PreferredMode effectiveMode = (memberRole && def.defaultPreferredMode == UsbPreferences.PreferredMode.REMOTE)
                    ? UsbPreferences.PreferredMode.LOCAL : def.defaultPreferredMode;
                if (effectiveMode == modes[i]) prefMode.check(btnIds[i]);
            }
            LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(-1, -2);
            plp.topMargin = ThemeTokens.dp(c, 6);
            usbCard.addView(prefMode, plp);

            Runnable saveUsb = () -> {
                int checkedId = prefMode.getCheckedButtonId();
                UsbPreferences.PreferredMode chosen = UsbPreferences.PreferredMode.AUTO;
                if (checkedId == btnIds[1]) chosen = UsbPreferences.PreferredMode.LOCAL;
                else if (checkedId == btnIds[2]) chosen = UsbPreferences.PreferredMode.REMOTE;
                final UsbPreferences.GlobalDefaults nextDef = new UsbPreferences.GlobalDefaults(
                    autoAttach.isChecked(), chosen, autoShare.isChecked());
                bridge.ioExecutor().execute(() -> {
                    try {
                        usbPrefs.setGlobalDefaults(nextDef);
                    } catch (RuntimeException ex) {
                        android.app.Activity act = getActivity();
                        if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
                    }
                });
            };
            autoAttach.setOnCheckedChangeListener((b, v) -> saveUsb.run());
            autoShare.setOnCheckedChangeListener((b, v) -> saveUsb.run());
            prefMode.addOnButtonCheckedListener((g, id, checked) -> { if (checked) saveUsb.run(); });
            content.addView(usbCard);
        }

        // 3. Local Proxy Pool & Carrier Overrides Cards
        LocalVowifiController lv = bridge.localVowifi();
        if (lv != null) {
            LocalProxyPoolCardBuilder.addCard(this, c, content, bridge, lv, this::render);
            LocalVowifiController.Overrides ov = lv.getOverrides();
            LinearLayout lvCard = ThemeTokens.surfaceCard(c);
            lvCard.addView(ThemeTokens.sectionTitle(c, R.string.local_vowifi_settings_section));

            TextView presetLbl = ThemeTokens.text(c, getString(R.string.local_vowifi_preset_label), 12f);
            presetLbl.setTextColor(ThemeTokens.textSecondary(c));
            lvCard.addView(presetLbl);

            String[] presetIds = {"auto", "3gpp", "uk_234", "fr_free", "de_o2", "us_att"};
            String[] presetLabels = {
                "Auto (SIM EF)",
                "Standard 3GPP",
                "UK Carriers (234/235)",
                "FR Free Mobile (208-15)",
                "DE O2 (262-07)",
                "US AT&T / Cricket (310-410)"
            };
            Spinner presetSpinner = new Spinner(c);
            ArrayAdapter<String> presetAdapter = new ArrayAdapter<>(c, android.R.layout.simple_spinner_item, presetLabels);
            presetAdapter.setDropDownViewResource(android.R.layout.simple_spinner_dropdown_item);
            presetSpinner.setAdapter(presetAdapter);
            int initialPresetIdx = 0;
            for (int i = 0; i < presetIds.length; i++) {
                if (presetIds[i].equals(ov.presetId)) {
                    initialPresetIdx = i;
                    break;
                }
            }
            presetSpinner.setSelection(initialPresetIdx, false);
            LinearLayout.LayoutParams splp = new LinearLayout.LayoutParams(-1, -2);
            splp.bottomMargin = ThemeTokens.dp(c, 8);
            lvCard.addView(presetSpinner, splp);

            EditText epdgIn = ThemeTokens.outlinedInput(c, lvCard, 0, R.string.local_vowifi_epdg, InputType.TYPE_CLASS_TEXT, true, ov.epdgAddress);
            EditText pcscfIn = ThemeTokens.outlinedInput(c, lvCard, 0, R.string.local_vowifi_pcscf, InputType.TYPE_CLASS_TEXT, true, ov.pcscf);
            EditText apnIn = ThemeTokens.outlinedInput(c, lvCard, 0, R.string.local_vowifi_apn, InputType.TYPE_CLASS_TEXT, true, ov.imsApn);
            EditText paniIn = ThemeTokens.outlinedInput(c, lvCard, 0, R.string.local_vowifi_pani, InputType.TYPE_CLASS_TEXT, true, ov.pani);
            EditText uaIn = ThemeTokens.outlinedInput(c, lvCard, 0, R.string.local_vowifi_ua_hint, InputType.TYPE_CLASS_TEXT, true, ov.userAgent);

            SegmentedSelector codecGroup = buildSegmentedSelector(
                c, lvCard, R.string.local_vowifi_codec_label,
                new String[]{"AMR-WB", "AMR", "PCMU", "PCMA"},
                new String[]{"AMR-WB", "AMR", "PCMU", "PCMA"},
                ov.codec
            );
            SegmentedSelector pdnGroup = buildSegmentedSelector(
                c, lvCard, R.string.local_vowifi_pdn_label,
                new String[]{"Auto", "IPv4", "IPv6", "Dual"},
                new String[]{"auto", "v4", "v6", "dual"},
                ov.pdnFamily
            );
            SegmentedSelector sipGroup = buildSegmentedSelector(
                c, lvCard, R.string.local_vowifi_sip_label,
                new String[]{"TCP", "UDP"},
                new String[]{"tcp", "udp"},
                ov.sipNetwork
            );
            SegmentedSelector idrGroup = buildSegmentedSelector(
                c, lvCard, R.string.local_vowifi_idr_label,
                new String[]{"Auto", "APN", "FQDN"},
                new String[]{"", "apn", "fqdn"},
                ov.idrMode
            );

            MaterialSwitch userEqPhone = new MaterialSwitch(c);
            userEqPhone.setText(R.string.local_vowifi_user_phone);
            userEqPhone.setChecked(ov.userEqualsPhone);
            lvCard.addView(userEqPhone);

            MaterialSwitch autoReg = new MaterialSwitch(c);
            autoReg.setText(R.string.local_vowifi_auto_reg);
            autoReg.setChecked(ov.autoRegisterOnLocal);
            lvCard.addView(autoReg);

            final int[] lastPresetIdx = {initialPresetIdx};
            presetSpinner.setOnItemSelectedListener(new AdapterView.OnItemSelectedListener() {
                @Override
                public void onItemSelected(AdapterView<?> parent, View view, int pos, long id) {
                    if (pos == lastPresetIdx[0]) return;
                    lastPresetIdx[0] = pos;
                    String pid = presetIds[pos];
                    JSONObject q = new JSONObject();
                    try {
                        LocalVowifiController.SimIdentity sim = lv.state().simIdentity;
                        if ("auto".equals(pid)) {
                            if (!sim.imsi.isEmpty()) q.put("imsi", sim.imsi);
                            if (!sim.mcc.isEmpty()) q.put("mcc", sim.mcc);
                            if (!sim.mnc.isEmpty()) q.put("mnc", sim.mnc);
                            if (!sim.efSpn.isEmpty()) q.put("ef_spn", sim.efSpn);
                            if (!sim.efGid1.isEmpty()) q.put("ef_gid1", sim.efGid1);
                            if (!sim.efGid2.isEmpty()) q.put("ef_gid2", sim.efGid2);
                        } else if ("uk_234".equals(pid)) {
                            q.put("mcc", "234"); q.put("mnc", "15"); q.put("ef_spn", "Vodafone UK");
                        } else if ("fr_free".equals(pid)) {
                            q.put("mcc", "208"); q.put("mnc", "15"); q.put("ef_spn", "Free");
                        } else if ("de_o2".equals(pid)) {
                            q.put("mcc", "262"); q.put("mnc", "07"); q.put("ef_spn", "o2 - de");
                        } else if ("us_att".equals(pid)) {
                            q.put("mcc", "310"); q.put("mnc", "410"); q.put("ef_spn", "Cricket"); q.put("ef_gid1", "2A");
                        }
                    } catch (Exception ignored) {
                    }
                    bridge.ioExecutor().execute(() -> {
                        String raw = lv.resolveCarrierCompatJson(q);
                        android.app.Activity act = getActivity();
                        if (act == null) return;
                        act.runOnUiThread(() -> {
                            if (!isAdded()) return;
                            try {
                                JSONObject res = new JSONObject(raw);
                                if (!res.optBoolean("ok", false)) return;
                                String recCodec = res.optString("codec");
                                if (!recCodec.isEmpty()) codecGroup.selectValue(recCodec);
                                String recPdn = res.optString("pdn_family");
                                if (!recPdn.isEmpty()) pdnGroup.selectValue(recPdn);
                                String recSip = res.optString("sip_network");
                                if (!recSip.isEmpty()) sipGroup.selectValue(recSip);
                                if (res.has("user_equals_phone")) userEqPhone.setChecked(res.optBoolean("user_equals_phone", false));
                                // Explicit user text overrides always win if already entered.
                                if (apnIn.getText().toString().trim().isEmpty() && !res.optString("ims_apn").isEmpty()) {
                                    apnIn.setText(res.optString("ims_apn"));
                                }
                                if (paniIn.getText().toString().trim().isEmpty() && !res.optString("access_network_info").isEmpty()) {
                                    paniIn.setText(res.optString("access_network_info"));
                                }
                            } catch (Exception ignored) {
                            }
                        });
                    });
                }
                @Override public void onNothingSelected(AdapterView<?> parent) {}
            });

            LocalVowifiController.State ovLvState = lv.state();
            boolean ovPolicyUnrecoverable = ovLvState != null && ovLvState.policyStorageUnrecoverable;
            if (ovPolicyUnrecoverable) {
                TextView ovCorruptWarn = ThemeTokens.text(c, getString(R.string.guide_policy_storage_unrecoverable_msg), 12f);
                ovCorruptWarn.setTextColor(ThemeTokens.error(c));
                ovCorruptWarn.setSingleLine(false);
                LinearLayout.LayoutParams wlp = new LinearLayout.LayoutParams(-1, -2);
                wlp.topMargin = ThemeTokens.dp(c, 8);
                lvCard.addView(ovCorruptWarn, wlp);
            }

            MaterialButton saveOv = ThemeTokens.tonalButton(c,
                getString(ovPolicyUnrecoverable ? R.string.guide_save_only_overrides : R.string.guide_save_and_apply_overrides), 0);
            LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(-1, -2);
            slp.topMargin = ThemeTokens.dp(c, 8);
            saveOv.setOnClickListener(v -> {
                int selIdx = Math.max(0, Math.min(presetIds.length - 1, presetSpinner.getSelectedItemPosition()));
                final LocalVowifiController.Overrides nextOv = new LocalVowifiController.Overrides(
                    epdgIn.getText().toString(),
                    pcscfIn.getText().toString(),
                    apnIn.getText().toString(),
                    paniIn.getText().toString(),
                    codecGroup.selectedValue(),
                    autoReg.isChecked(),
                    idrGroup.selectedValue(),
                    pdnGroup.selectedValue(),
                    sipGroup.selectedValue(),
                    uaIn.getText().toString(),
                    userEqPhone.isChecked(),
                    presetIds[selIdx]
                );
                bridge.ioExecutor().execute(() -> {
                    int toastRes = R.string.settings_saved_toast;
                    String errMsg = null;
                    try {
                        lv.saveOverridesChecked(nextOv);
                        LocalVowifiController.State liveSt = lv.state();
                        if (liveSt != null && liveSt.policyStorageUnrecoverable) {
                            toastRes = R.string.settings_saved_toast;
                        } else {
                            try {
                                // Apply updated overrides ONLY to a running session or an unstopped auto-start session;
                                // NEVER clear an explicit user Stop just because autoRegisterOnLocal is checked!
                                LocalVowifiController.ApplyResult applied =
                                    lv.applyConfigAndReconnect("", "", false);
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
                                    toastRes = R.string.settings_saved_toast;
                                }
                            } catch (Exception applyEx) {
                                LocalVowifiController.State cur = lv.state();
                                if (cur != null && cur.reconnecting && cur.nextRetryAtMs > 0) {
                                    toastRes = R.string.guide_apply_applied_toast;
                                } else {
                                    errMsg = applyEx.getMessage();
                                }
                            }
                        }
                    } catch (Exception saveEx) {
                        errMsg = saveEx.getMessage();
                    }
                    final int finalToast = toastRes;
                    final String finalErr = errMsg;
                    android.app.Activity act = getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (!isAdded()) return;
                            if (finalErr != null && !finalErr.isEmpty()) {
                                bridge.showError(finalErr);
                            } else {
                                Toast.makeText(requireContext(), finalToast, Toast.LENGTH_SHORT).show();
                            }
                        });
                    }
                });
            });
            lvCard.addView(saveOv, slp);
            content.addView(lvCard);
        }

        // 3b. Outbound Notifications (Telegram & Email) — available in both Local & Online modes
        LocalNotificationCardBuilder.addCard(this, c, content, bridge, this::render);

        // 4. Device, Permissions & Diagnostics Card
        LinearLayout devCard = ThemeTokens.surfaceCard(c);
        LinearLayout devHdr = ThemeTokens.horizontalRow(c, 0, 4);
        devHdr.addView(ThemeTokens.sectionTitle(c, R.string.device_section), new LinearLayout.LayoutParams(0, -2, 1));
        String revision = getString(R.string.source_revision);
        ImageButton devInfoBtn = InfoPopoverHelper.createButton(c, getString(R.string.device_section), 36, () -> {
            List<InfoPopoverHelper.SpecItem> specs = new ArrayList<>();
            InfoPopoverHelper.addIfPresent(specs, getString(R.string.diagnostics_app), versionLabel(c));
            InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_source_revision), revision);
            InfoPopoverHelper.addIfPresent(specs, getString(R.string.diagnostics_android), String.valueOf(android.os.Build.VERSION.SDK_INT));
            return specs;
        });
        devHdr.addView(devInfoBtn, new LinearLayout.LayoutParams(ThemeTokens.dp(c, 36), ThemeTokens.dp(c, 36)));
        devCard.addView(devHdr);
        devCard.addView(ThemeTokens.text(c, versionLabel(c), 14f));
        TextView rev = ThemeTokens.text(c, getString(R.string.revision_label,
            "unknown".equals(revision) ? getString(R.string.unknown)
                : revision.substring(0, Math.min(12, revision.length()))), 12.5f);
        rev.setTextColor(ThemeTokens.textSecondary(c));
        devCard.addView(rev);

        com.lovitus.mddagent.PermissionReadiness.KeepAliveReadiness kr = bridge.keepAliveReadiness();
        boolean notifOk = kr.notificationsOk;
        TextView notifStatus = ThemeTokens.text(c, getString(notifOk
            ? R.string.perm_status_notifications_ok : R.string.perm_status_notifications_missing), 12.5f);
        notifStatus.setTextColor(notifOk ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
        LinearLayout.LayoutParams nslp = new LinearLayout.LayoutParams(-1, -2);
        nslp.topMargin = ThemeTokens.dp(c, 6);
        devCard.addView(notifStatus, nslp);

        boolean aospBatOk = kr.aospBatteryExempt && kr.runAnyInBackgroundAllowed;
        TextView batStatus = ThemeTokens.text(c, getString(aospBatOk
            ? R.string.perm_status_battery_ok : R.string.perm_status_battery_missing), 12.5f);
        batStatus.setTextColor(aospBatOk ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
        devCard.addView(batStatus);

        if (kr.isMiui()) {
            boolean autoOk = !kr.isAutoStartMissing();
            TextView autoStatus = ThemeTokens.text(c, getString(autoOk
                ? R.string.perm_status_miui_autostart_ok : R.string.perm_status_miui_autostart_missing), 12.5f);
            autoStatus.setTextColor(autoOk ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
            devCard.addView(autoStatus);

            boolean miuiBatOk = kr.isBatteryPolicyReady();
            TextView miuiBatStatus = ThemeTokens.text(c, getString(miuiBatOk
                ? R.string.perm_status_miui_battery_ok : R.string.perm_status_miui_battery_pending), 12.5f);
            miuiBatStatus.setTextColor(miuiBatOk ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
            devCard.addView(miuiBatStatus);
        }

        if (kr.companionInstalled) {
            boolean compOk = !kr.isCompanionKeepAliveMissing();
            TextView compStatus = ThemeTokens.text(c, getString(compOk
                ? R.string.perm_status_companion_keepalive_ok : R.string.perm_status_companion_keepalive_missing), 12.5f);
            compStatus.setTextColor(compOk ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
            devCard.addView(compStatus);
        }

        LinearLayout permBtns = ThemeTokens.horizontalRow(c, 8, 0);
        MaterialButton notifBtn = ThemeTokens.outlinedButton(c, getString(R.string.perm_enable_notifications));
        notifBtn.setOnClickListener(v -> bridge.requestNotificationPermissionOrSettings());
        ThemeTokens.addWeighted(permBtns, notifBtn, 0);

        MaterialButton batBtn = ThemeTokens.outlinedButton(c, getString(
            kr.isMiui() ? R.string.perm_open_miui_battery : R.string.battery));
        batBtn.setId(R.id.settings_battery_policy_btn);
        batBtn.setOnClickListener(v -> bridge.openVendorBatteryPolicySettings(
            c.getPackageName(), getString(R.string.app_name)));
        ThemeTokens.addWeighted(permBtns, batBtn, 8);
        devCard.addView(permBtns);

        if (kr.isChineseVendorRom()) {
            LinearLayout romBtns = ThemeTokens.horizontalRow(c, 6, 0);
            MaterialButton autoBtn = ThemeTokens.outlinedButton(c, getString(
                kr.isMiui() ? R.string.perm_open_miui_autostart : R.string.perm_open_autostart));
            autoBtn.setId(R.id.settings_autostart_btn);
            autoBtn.setOnClickListener(v -> bridge.openAutoStartSettings(c.getPackageName()));
            ThemeTokens.addWeighted(romBtns, autoBtn, 0);

            if (kr.isMiui() && !kr.miuiBatteryPolicyConfirmed && aospBatOk) {
                MaterialButton confirmBtn = ThemeTokens.tonalButton(c, getString(R.string.perm_confirm_miui_battery), 0);
                confirmBtn.setId(R.id.settings_battery_confirm_btn);
                confirmBtn.setOnClickListener(v -> bridge.confirmMiuiBatteryPolicyUnrestricted());
                ThemeTokens.addWeighted(romBtns, confirmBtn, 8);
            }
            devCard.addView(romBtns);
        }

        if (kr.companionInstalled && kr.isCompanionKeepAliveMissing()) {
            LinearLayout compBtns = ThemeTokens.horizontalRow(c, 6, 0);
            MaterialButton cAutoBtn = ThemeTokens.outlinedButton(c, getString(R.string.perm_companion_autostart));
            cAutoBtn.setId(R.id.settings_companion_autostart_btn);
            cAutoBtn.setOnClickListener(v -> bridge.openAutoStartSettings(kr.companionPackage));
            ThemeTokens.addWeighted(compBtns, cAutoBtn, 0);

            MaterialButton cBatBtn = ThemeTokens.outlinedButton(c, getString(R.string.perm_companion_battery));
            cBatBtn.setId(R.id.settings_companion_battery_btn);
            cBatBtn.setOnClickListener(v -> bridge.openVendorBatteryPolicySettings(
                kr.companionPackage, "MDD PhoneLink"));
            ThemeTokens.addWeighted(compBtns, cBatBtn, 8);
            devCard.addView(compBtns);
        }

        MaterialButton diagBtn = ThemeTokens.outlinedButton(c, getString(R.string.diagnostics));
        diagBtn.setId(R.id.diagnostics_open);
        diagBtn.setOnClickListener(v -> bridge.openDiagnostics());
        LinearLayout.LayoutParams diagLp = new LinearLayout.LayoutParams(-1, -2);
        diagLp.topMargin = ThemeTokens.dp(c, 8);
        devCard.addView(diagBtn, diagLp);
        content.addView(devCard);

        // 5. Account Actions Card
        LinearLayout acctCard = ThemeTokens.surfaceCard(c);
        acctCard.addView(ThemeTokens.sectionTitle(c, R.string.account_section));
        LinearLayout acctRow = ThemeTokens.horizontalRow(c, 4, 8);

        MaterialButton signInAgainBtn = ThemeTokens.outlinedButton(c, getString(R.string.sign_in_again));
        signInAgainBtn.setId(R.id.sign_in_again);
        signInAgainBtn.setOnClickListener(v -> bridge.signInAgain());
        ThemeTokens.addWeighted(acctRow, signInAgainBtn, 0);

        MaterialButton forgetBtn = ThemeTokens.outlinedButton(c, getString(R.string.forget_login));
        forgetBtn.setId(R.id.forget_login);
        forgetBtn.setOnClickListener(v -> bridge.forgetSavedPassword());
        ThemeTokens.addWeighted(acctRow, forgetBtn, 8);
        acctCard.addView(acctRow);

        MaterialButton logoutBtn = ThemeTokens.dangerButton(c, getString(R.string.logout), 0);
        logoutBtn.setId(R.id.logout);
        logoutBtn.setOnClickListener(v -> bridge.logoutAccount());
        acctCard.addView(logoutBtn);

        MaterialButton helpBtn = ThemeTokens.outlinedButton(c, getString(R.string.help));
        LinearLayout.LayoutParams hlp = new LinearLayout.LayoutParams(-1, -2);
        hlp.topMargin = ThemeTokens.dp(c, 8);
        helpBtn.setOnClickListener(v -> bridge.showError(getString(R.string.help_text)));
        acctCard.addView(helpBtn, hlp);

        content.addView(acctCard);
    }

    private List<InfoPopoverHelper.SpecItem> buildPhoneLinkSpecs(Context c, PhoneLinkCompanionController plc) {
        List<InfoPopoverHelper.SpecItem> specs = new ArrayList<>();
        if (plc == null) return specs;
        InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_companion_pkg), plc.companionPackage());
        InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_oem_vendor), plc.oemVendor());
        String strategy = plc.voiceStrategy() == null ? "" : plc.voiceStrategy().trim();
        InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_voice_strategy),
            strategy.isEmpty() ? getString(R.string.phonelink_voice_strategy_none) : strategy);
        InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_blocking_reason), plc.blockingReason());

        List<PhoneLinkCompanionController.VoiceStrategyProbe> probes = plc.voiceStrategyProbes();
        if (probes != null && !probes.isEmpty()) {
            StringBuilder sb = new StringBuilder();
            for (PhoneLinkCompanionController.VoiceStrategyProbe probe : probes) {
                if (probe == null) continue;
                if (sb.length() > 0) sb.append('\n');
                sb.append(probe.strategy).append(" -> ").append(probe.status);
                if (probe.detail != null && !probe.detail.isEmpty()) {
                    sb.append(" (").append(probe.detail).append(')');
                }
            }
            InfoPopoverHelper.addIfPresent(specs, getString(R.string.info_voice_strategy_probes), sb.toString());
        }

        for (PhoneLinkCompanionController.HostedSimLine line : plc.activeLines()) {
            if (line == null) continue;
            StringBuilder lineVal = new StringBuilder();
            if (!line.cardId.isEmpty()) lineVal.append("ICCID ").append(line.cardId);
            if (!line.msisdn.isEmpty()) lineVal.append(" · ").append(line.msisdn);
            lineVal.append(" · SMS=").append(line.smsReady).append(" · Voice=").append(line.voiceReady);
            if (!line.blockingReason.isEmpty()) lineVal.append(" (").append(line.blockingReason).append(')');
            InfoPopoverHelper.addIfPresent(specs, "SIM " + (line.slotIndex + 1), lineVal.toString());
        }
        return specs;
    }

    private static final class SegmentedSelector {
        final MaterialButtonToggleGroup group;
        final int[] ids;
        final String[] values;

        SegmentedSelector(MaterialButtonToggleGroup group, int[] ids, String[] values) {
            this.group = group;
            this.ids = ids;
            this.values = values;
        }

        String selectedValue() {
            int checked = group.getCheckedButtonId();
            for (int i = 0; i < ids.length; i++) {
                if (ids[i] == checked) return values[i];
            }
            return values[0];
        }

        void selectValue(String target) {
            if (target == null) return;
            for (int i = 0; i < values.length; i++) {
                if (values[i].equalsIgnoreCase(target.trim())) {
                    group.check(ids[i]);
                    return;
                }
            }
        }
    }

    private SegmentedSelector buildSegmentedSelector(Context c, LinearLayout parent, int labelRes,
                                                     String[] labels, String[] values, String currentValue) {
        TextView lbl = ThemeTokens.text(c, getString(labelRes), 12f);
        lbl.setTextColor(ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams llp = new LinearLayout.LayoutParams(-1, -2);
        llp.topMargin = ThemeTokens.dp(c, 6);
        parent.addView(lbl, llp);

        MaterialButtonToggleGroup group = new MaterialButtonToggleGroup(c);
        group.setSingleSelection(true);
        group.setSelectionRequired(true);
        int[] ids = new int[labels.length];
        int checkedIdx = 0;
        for (int i = 0; i < labels.length; i++) {
            MaterialButton b = ThemeTokens.outlinedButton(c, labels[i]);
            b.setId(View.generateViewId());
            ids[i] = b.getId();
            b.setCheckable(true);
            b.setMinHeight(ThemeTokens.dp(c, 44));
            b.setMinimumHeight(ThemeTokens.dp(c, 44));
            b.setPadding(ThemeTokens.dp(c, 6), 0, ThemeTokens.dp(c, 6), 0);
            b.setBackgroundTintList(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
            b.setTextColor(new ColorStateList(
                new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
            group.addView(b, new LinearLayout.LayoutParams(0, -2, 1));
            if (values[i].equalsIgnoreCase(currentValue == null ? "" : currentValue.trim())) {
                checkedIdx = i;
            }
        }
        group.check(ids[checkedIdx]);
        LinearLayout.LayoutParams glp = new LinearLayout.LayoutParams(-1, -2);
        glp.topMargin = ThemeTokens.dp(c, 4);
        glp.bottomMargin = ThemeTokens.dp(c, 4);
        parent.addView(group, glp);
        return new SegmentedSelector(group, ids, values);
    }

    private static String versionLabel(Context c) {
        try {
            android.content.pm.PackageInfo info = c.getPackageManager().getPackageInfo(c.getPackageName(), 0);
            return c.getString(R.string.version_label, info.versionName, info.getLongVersionCode());
        } catch (android.content.pm.PackageManager.NameNotFoundException e) {
            return c.getString(R.string.unknown);
        }
    }
}
