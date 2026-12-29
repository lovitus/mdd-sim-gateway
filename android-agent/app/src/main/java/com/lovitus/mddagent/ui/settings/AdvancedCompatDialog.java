package com.lovitus.mddagent.ui.settings;

import android.content.Context;
import android.graphics.Typeface;
import android.view.Gravity;
import android.view.View;
import android.widget.LinearLayout;
import android.widget.RadioButton;
import android.widget.RadioGroup;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import androidx.appcompat.app.AlertDialog;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.dialog.MaterialAlertDialogBuilder;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.local.CompatibilityPreferences;
import com.lovitus.mddagent.local.PhoneLinkCompanionController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.ThemeTokens;

/**
 * Interactive "Settings -> Advanced Settings" dialog for PhoneLink OEM compatibility workarounds
 * (Voice Uplink routing &amp; OEM/MIUI SMS security confirmation prompts).
 *
 * <p>Strictly zero Magisk/KernelSU modules: offers Non-Root and runtime-only Root options,
 * read-only diagnostics, manual test guidance, and explicit user-controlled "Mark Verified"
 * persistence bound to {@code (strategy, Build.FINGERPRINT)}.
 */
final class AdvancedCompatDialog {
    private AdvancedCompatDialog() {}

    static void show(Context c, AppBridge bridge) {
        if (c == null || bridge == null) return;
        ScrollView scroll = new ScrollView(c);
        LinearLayout root = new LinearLayout(c);
        root.setOrientation(LinearLayout.VERTICAL);
        int pad = ThemeTokens.dp(c, 16);
        root.setPadding(pad, ThemeTokens.dp(c, 10), pad, pad);
        scroll.addView(root, new ScrollView.LayoutParams(-1, -2));

        AlertDialog dialog = new MaterialAlertDialogBuilder(c)
            .setTitle(R.string.compat_advanced_dialog_title)
            .setView(scroll)
            .setNegativeButton(R.string.close, null)
            .create();

        Runnable[] rebuildRef = new Runnable[1];
        rebuildRef[0] = () -> {
            if (!dialog.isShowing()) return;
            int savedScrollY = scroll.getScrollY();
            populateContent(c, bridge, root, rebuildRef[0]);
            scroll.post(() -> scroll.scrollTo(0, savedScrollY));
        };
        populateContent(c, bridge, root, rebuildRef[0]);
        dialog.show();

        // One-time initial auto-scroll ONLY on dialog open when SMS alone needs attention.
        // Cards always keep their fixed 1 (Voice) / 2 (SMS) order and never reorder on click.
        CompatibilityPreferences prefs = bridge.compatibilityPreferences();
        PhoneLinkCompanionController plc = bridge.phoneLinkCompanion();
        boolean activated = plc != null && plc.isActivated();
        boolean voiceNeeds = prefs != null && prefs.needsVoiceCompatAttention(
            activated, plc == null ? "" : plc.blockingReason());
        boolean smsNeeds = prefs != null && prefs.needsSmsCompatAttention(
            activated, plc != null && plc.isOemSmsSetupNeeded());
        if (smsNeeds && !voiceNeeds) {
            scroll.post(() -> {
                View smsTarget = root.findViewById(R.id.compat_sms_section_card);
                if (smsTarget != null) {
                    scroll.smoothScrollTo(0, smsTarget.getTop());
                }
            });
        }
    }

    private static void populateContent(Context c, AppBridge bridge, LinearLayout root, Runnable rebuild) {
        root.removeAllViews();
        CompatibilityPreferences prefs = bridge.compatibilityPreferences();
        PhoneLinkCompanionController plc = bridge.phoneLinkCompanion();
        boolean suDetected = bridge.isRootSuBinaryPresent();

        if (prefs == null) {
            TextView err = ThemeTokens.text(c, c.getString(R.string.settings_unavailable), 13.5f);
            root.addView(err);
            return;
        }

        CompatibilityPreferences.DomainState voice = prefs.voiceState();
        CompatibilityPreferences.DomainState sms = prefs.smsState();
        boolean voiceVerified = prefs.isVoiceVerified();
        boolean smsVerified = prefs.isSmsVerified();
        boolean activated = plc != null && plc.isActivated();

        TextView intro = ThemeTokens.text(c, c.getString(R.string.compat_advanced_intro), 12.5f);
        intro.setTextColor(ThemeTokens.textSecondary(c));
        intro.setSingleLine(false);
        root.addView(intro);

        TextView suLine = ThemeTokens.text(c,
            c.getString(suDetected ? R.string.esim_root_su_detected : R.string.esim_root_su_not_detected), 12f);
        suLine.setTextColor(suDetected ? ThemeTokens.ok(c) : ThemeTokens.textSecondary(c));
        LinearLayout.LayoutParams suLp = new LinearLayout.LayoutParams(-1, -2);
        suLp.topMargin = ThemeTokens.dp(c, 6);
        suLp.bottomMargin = ThemeTokens.dp(c, 10);
        root.addView(suLine, suLp);

        LinearLayout voiceCard = buildVoiceCard(c, bridge, prefs, plc, suDetected, voice, voiceVerified, activated, root, rebuild);
        voiceCard.setId(R.id.compat_voice_section_card);
        LinearLayout smsCard = buildSmsCard(c, bridge, prefs, plc, suDetected, sms, smsVerified, activated, root, rebuild);
        smsCard.setId(R.id.compat_sms_section_card);

        // Fixed order forever: 1. Voice Uplink (☎️) on top, 2. OEM / MIUI SMS (✉️) below.
        LinearLayout.LayoutParams secondCardLp = new LinearLayout.LayoutParams(-1, -2);
        secondCardLp.topMargin = ThemeTokens.dp(c, 12);
        root.addView(voiceCard);
        root.addView(smsCard, secondCardLp);
    }

    private static void addCardHeaderWithEmoji(Context c, LinearLayout card, int titleRes, String emoji) {
        LinearLayout header = new LinearLayout(c);
        header.setOrientation(LinearLayout.HORIZONTAL);
        header.setGravity(Gravity.TOP);

        TextView title = ThemeTokens.sectionTitle(c, titleRes);
        title.setSingleLine(false);
        LinearLayout.LayoutParams tlp = new LinearLayout.LayoutParams(0, -2, 1f);
        header.addView(title, tlp);

        TextView badge = new TextView(c);
        badge.setText(emoji);
        badge.setTextSize(20f);
        LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(-2, -2);
        blp.leftMargin = ThemeTokens.dp(c, 8);
        header.addView(badge, blp);

        card.addView(header, new LinearLayout.LayoutParams(-1, -2));
    }

    private static LinearLayout buildVoiceCard(
            Context c, AppBridge bridge, CompatibilityPreferences prefs, PhoneLinkCompanionController plc,
            boolean suDetected, CompatibilityPreferences.DomainState voice, boolean voiceVerified,
            boolean activated, LinearLayout root, Runnable rebuild) {
        LinearLayout voiceCard = ThemeTokens.surfaceCard(c);
        addCardHeaderWithEmoji(c, voiceCard, R.string.compat_voice_section_title, "\u260E\uFE0F");

        boolean voiceLiveReady = activated && plc.isUplinkReady() && !plc.voiceStrategy().isEmpty();
        boolean voiceHealthy = voiceVerified || voiceLiveReady;
        String liveVoiceState;
        if (!activated) {
            liveVoiceState = c.getString(R.string.compat_companion_inactive);
        } else if (voiceLiveReady) {
            liveVoiceState = c.getString(R.string.compat_voice_live_ready, plc.voiceStrategy());
        } else {
            String reason = plc.blockingReason().isEmpty() ? c.getString(R.string.not_available) : plc.blockingReason();
            liveVoiceState = c.getString(R.string.compat_voice_live_blocked, reason);
        }
        TextView voiceStatusTv = ThemeTokens.text(c, liveVoiceState, 12.5f);
        voiceStatusTv.setTypeface(null, Typeface.BOLD);
        voiceStatusTv.setTextColor(voiceHealthy ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
        voiceStatusTv.setSingleLine(false);
        voiceCard.addView(voiceStatusTv);

        int voiceSubRes;
        int voiceSubColor;
        if (voiceVerified) {
            voiceSubRes = R.string.compat_status_verified;
            voiceSubColor = ThemeTokens.ok(c);
        } else if (voiceLiveReady && CompatibilityPreferences.VOICE_STRATEGY_AUTO.equals(voice.strategy)) {
            voiceSubRes = R.string.compat_status_healthy_no_action;
            voiceSubColor = ThemeTokens.ok(c);
        } else if (voiceLiveReady) {
            voiceSubRes = R.string.compat_status_custom_active;
            voiceSubColor = ThemeTokens.textSecondary(c);
        } else {
            voiceSubRes = R.string.compat_status_unverified;
            voiceSubColor = ThemeTokens.textSecondary(c);
        }
        TextView voiceVerifiedTv = ThemeTokens.text(c, c.getString(voiceSubRes), 12f);
        voiceVerifiedTv.setTextColor(voiceSubColor);
        voiceVerifiedTv.setSingleLine(false);
        voiceCard.addView(voiceVerifiedTv);

        if (!voice.diagnosticSummary.isEmpty()) {
            TextView diagTv = ThemeTokens.text(c,
                c.getString(R.string.compat_last_diag_line, voice.diagnosticSummary), 11.5f);
            diagTv.setTextColor(ThemeTokens.textSecondary(c));
            diagTv.setSingleLine(false);
            LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(-1, -2);
            dlp.topMargin = ThemeTokens.dp(c, 4);
            voiceCard.addView(diagTv, dlp);
        }

        RadioGroup voiceRg = new RadioGroup(c);
        voiceRg.setOrientation(RadioGroup.VERTICAL);
        String[] voiceVals = new String[]{
            CompatibilityPreferences.VOICE_STRATEGY_AUTO,
            CompatibilityPreferences.VOICE_STRATEGY_NONROOT_VOICE_TX,
            CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX,
            CompatibilityPreferences.VOICE_STRATEGY_ROOT_RUNTIME_BIND
        };
        int[] voiceLabels = new int[]{
            R.string.compat_voice_opt_auto,
            R.string.compat_voice_opt_voice_tx,
            R.string.compat_voice_opt_root_tinymix,
            R.string.compat_voice_opt_root_bind
        };
        int[] voiceRadioIds = new int[voiceVals.length];
        for (int i = 0; i < voiceVals.length; i++) {
            RadioButton rb = new RadioButton(c);
            rb.setId(View.generateViewId());
            voiceRadioIds[i] = rb.getId();
            rb.setText(voiceLabels[i]);
            rb.setTextSize(13f);
            boolean rootOpt = CompatibilityPreferences.isRootVoiceStrategy(voiceVals[i]);
            if (rootOpt && !suDetected) {
                rb.setEnabled(false);
            }
            voiceRg.addView(rb);
            if (voiceVals[i].equals(voice.strategy)) {
                voiceRg.check(rb.getId());
            }
        }
        voiceRg.setOnCheckedChangeListener((group, checkedId) -> {
            for (int i = 0; i < voiceRadioIds.length; i++) {
                if (voiceRadioIds[i] == checkedId && !voiceVals[i].equals(prefs.voiceState().strategy)) {
                    bridge.setVoiceCompatStrategy(voiceVals[i]);
                    Toast.makeText(c, R.string.compat_strategy_updated_verify_toast, Toast.LENGTH_SHORT).show();
                    root.post(rebuild);
                    break;
                }
            }
        });
        LinearLayout.LayoutParams vrgLp = new LinearLayout.LayoutParams(-1, -2);
        vrgLp.topMargin = ThemeTokens.dp(c, 6);
        voiceCard.addView(voiceRg, vrgLp);

        TextView voiceGuide = ThemeTokens.text(c, c.getString(R.string.compat_voice_verify_guide), 11.5f);
        voiceGuide.setTextColor(ThemeTokens.textSecondary(c));
        voiceGuide.setSingleLine(false);
        LinearLayout.LayoutParams vglp = new LinearLayout.LayoutParams(-1, -2);
        vglp.topMargin = ThemeTokens.dp(c, 4);
        voiceCard.addView(voiceGuide, vglp);

        LinearLayout voiceActions1 = ThemeTokens.horizontalRow(c, 8, 0);
        MaterialButton voiceProbeBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.compat_voice_probe_action));
        voiceProbeBtn.setEnabled(suDetected);
        voiceProbeBtn.setOnClickListener(v -> {
            voiceProbeBtn.setEnabled(false);
            bridge.runVoiceCompatDiagnostic(res -> {
                Toast.makeText(c, res.summary, Toast.LENGTH_LONG).show();
                rebuild.run();
            });
        });
        ThemeTokens.addWeighted(voiceActions1, voiceProbeBtn, 0);

        if (CompatibilityPreferences.VOICE_STRATEGY_ROOT_RUNTIME_BIND.equals(voice.strategy)) {
            MaterialButton applyBindBtn = ThemeTokens.tonalButton(c, c.getString(R.string.compat_voice_apply_bind_action), 0);
            applyBindBtn.setEnabled(suDetected);
            applyBindBtn.setOnClickListener(v -> {
                applyBindBtn.setEnabled(false);
                bridge.applyRuntimeBindAudioPolicy(res -> {
                    Toast.makeText(c, res.detail, Toast.LENGTH_LONG).show();
                    rebuild.run();
                });
            });
            ThemeTokens.addWeighted(voiceActions1, applyBindBtn, 8);
        }
        voiceCard.addView(voiceActions1);

        if (CompatibilityPreferences.VOICE_STRATEGY_ROOT_RUNTIME_BIND.equals(voice.strategy) && suDetected) {
            MaterialButton unmountBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.compat_voice_unmount_bind_action));
            unmountBtn.setOnClickListener(v -> {
                unmountBtn.setEnabled(false);
                bridge.unmountRuntimeBindAudioPolicy(res -> {
                    Toast.makeText(c, res.detail, Toast.LENGTH_LONG).show();
                    rebuild.run();
                });
            });
            LinearLayout.LayoutParams ulp = new LinearLayout.LayoutParams(-1, -2);
            ulp.topMargin = ThemeTokens.dp(c, 6);
            voiceCard.addView(unmountBtn, ulp);
        }

        MaterialButton voiceMarkBtn = voiceVerified
            ? ThemeTokens.outlinedButton(c, c.getString(R.string.compat_clear_verified_action))
            : ThemeTokens.tonalButton(c, c.getString(R.string.compat_mark_verified_action), 0);
        voiceMarkBtn.setOnClickListener(v -> {
            bridge.markVoiceCompatVerified(!voiceVerified);
            Toast.makeText(c, voiceVerified
                ? R.string.compat_verified_cleared_toast : R.string.compat_verified_saved_toast, Toast.LENGTH_SHORT).show();
            rebuild.run();
        });
        LinearLayout.LayoutParams vmlp = new LinearLayout.LayoutParams(-1, -2);
        vmlp.topMargin = ThemeTokens.dp(c, 8);
        voiceCard.addView(voiceMarkBtn, vmlp);

        return voiceCard;
    }

    private static LinearLayout buildSmsCard(
            Context c, AppBridge bridge, CompatibilityPreferences prefs, PhoneLinkCompanionController plc,
            boolean suDetected, CompatibilityPreferences.DomainState sms, boolean smsVerified,
            boolean activated, LinearLayout root, Runnable rebuild) {
        LinearLayout smsCard = ThemeTokens.surfaceCard(c);
        addCardHeaderWithEmoji(c, smsCard, R.string.compat_sms_section_title, "\u2709\uFE0F");

        boolean smsLiveOk = activated && !plc.isOemSmsSetupNeeded();
        String liveSmsState;
        if (!activated) {
            liveSmsState = c.getString(R.string.compat_companion_inactive);
        } else if (plc.isOemSmsSetupNeeded()) {
            liveSmsState = c.getString(R.string.compat_sms_live_needed,
                plc.oemVendor(), plc.oemSmsMissingSummary());
        } else {
            liveSmsState = c.getString(R.string.compat_sms_live_ok, plc.oemVendor());
        }
        TextView smsStatusTv = ThemeTokens.text(c, liveSmsState, 12.5f);
        smsStatusTv.setTypeface(null, Typeface.BOLD);
        smsStatusTv.setTextColor((smsVerified || smsLiveOk)
            ? ThemeTokens.ok(c) : ThemeTokens.warning(c));
        smsStatusTv.setSingleLine(false);
        smsCard.addView(smsStatusTv);

        int smsSubRes;
        int smsSubColor;
        if (smsVerified) {
            smsSubRes = R.string.compat_status_verified;
            smsSubColor = ThemeTokens.ok(c);
        } else if (smsLiveOk && CompatibilityPreferences.SMS_STRATEGY_OEM_GUIDE.equals(sms.strategy)) {
            smsSubRes = R.string.compat_status_healthy_no_action;
            smsSubColor = ThemeTokens.ok(c);
        } else {
            smsSubRes = R.string.compat_status_unverified;
            smsSubColor = ThemeTokens.textSecondary(c);
        }
        TextView smsVerifiedTv = ThemeTokens.text(c, c.getString(smsSubRes), 12f);
        smsVerifiedTv.setTextColor(smsSubColor);
        smsVerifiedTv.setSingleLine(false);
        smsCard.addView(smsVerifiedTv);

        if (!sms.diagnosticSummary.isEmpty()) {
            TextView diagTv = ThemeTokens.text(c,
                c.getString(R.string.compat_last_diag_line, sms.diagnosticSummary), 11.5f);
            diagTv.setTextColor(ThemeTokens.textSecondary(c));
            diagTv.setSingleLine(false);
            LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(-1, -2);
            dlp.topMargin = ThemeTokens.dp(c, 4);
            smsCard.addView(diagTv, dlp);
        }

        RadioGroup smsRg = new RadioGroup(c);
        smsRg.setOrientation(RadioGroup.VERTICAL);
        String[] smsVals = new String[]{
            CompatibilityPreferences.SMS_STRATEGY_OEM_GUIDE,
            CompatibilityPreferences.SMS_STRATEGY_ROOT_APPOPS,
            CompatibilityPreferences.SMS_STRATEGY_ROOT_ISMS
        };
        int[] smsLabels = new int[]{
            R.string.compat_sms_opt_oem_guide,
            R.string.compat_sms_opt_root_appops,
            R.string.compat_sms_opt_root_isms
        };
        int[] smsRadioIds = new int[smsVals.length];
        for (int i = 0; i < smsVals.length; i++) {
            RadioButton rb = new RadioButton(c);
            rb.setId(View.generateViewId());
            smsRadioIds[i] = rb.getId();
            rb.setText(smsLabels[i]);
            rb.setTextSize(13f);
            boolean rootOpt = CompatibilityPreferences.isRootSmsStrategy(smsVals[i]);
            if (rootOpt && !suDetected) {
                rb.setEnabled(false);
            }
            smsRg.addView(rb);
            if (smsVals[i].equals(sms.strategy)) {
                smsRg.check(rb.getId());
            }
        }
        smsRg.setOnCheckedChangeListener((group, checkedId) -> {
            for (int i = 0; i < smsRadioIds.length; i++) {
                if (smsRadioIds[i] == checkedId && !smsVals[i].equals(prefs.smsState().strategy)) {
                    String chosen = smsVals[i];
                    bridge.setSmsCompatStrategy(chosen);
                    if (CompatibilityPreferences.SMS_STRATEGY_ROOT_APPOPS.equals(chosen) && suDetected) {
                        Toast.makeText(c, R.string.compat_sms_applying_appops_toast, Toast.LENGTH_SHORT).show();
                        root.post(rebuild);
                        bridge.runRootSmsAppOpsGrant(res -> {
                            Toast.makeText(c, res.detail, Toast.LENGTH_LONG).show();
                            rebuild.run();
                        });
                    } else if (CompatibilityPreferences.SMS_STRATEGY_ROOT_ISMS.equals(chosen) && suDetected) {
                        Toast.makeText(c, R.string.compat_sms_probing_isms_toast, Toast.LENGTH_SHORT).show();
                        root.post(rebuild);
                        bridge.runRootIsmsPing(res -> {
                            String msg = res.optBoolean("ok", false)
                                ? c.getString(R.string.compat_sms_isms_ping_ok, res.optInt("uid", -1))
                                : c.getString(R.string.compat_sms_isms_ping_fail,
                                    res.optString("reason", res.optString("error_code", "error")));
                            Toast.makeText(c, msg, Toast.LENGTH_LONG).show();
                            rebuild.run();
                        });
                    } else {
                        Toast.makeText(c, R.string.compat_strategy_updated_verify_toast, Toast.LENGTH_SHORT).show();
                        root.post(rebuild);
                    }
                    break;
                }
            }
        });
        LinearLayout.LayoutParams srgLp = new LinearLayout.LayoutParams(-1, -2);
        srgLp.topMargin = ThemeTokens.dp(c, 6);
        smsCard.addView(smsRg, srgLp);

        TextView smsGuide = ThemeTokens.text(c, c.getString(R.string.compat_sms_verify_guide), 11.5f);
        smsGuide.setTextColor(ThemeTokens.textSecondary(c));
        smsGuide.setSingleLine(false);
        LinearLayout.LayoutParams sglp = new LinearLayout.LayoutParams(-1, -2);
        sglp.topMargin = ThemeTokens.dp(c, 4);
        smsCard.addView(smsGuide, sglp);

        MaterialButton smsActionBtn;
        if (CompatibilityPreferences.SMS_STRATEGY_ROOT_APPOPS.equals(sms.strategy)) {
            smsActionBtn = ThemeTokens.tonalButton(c, c.getString(R.string.compat_sms_apply_appops_action), 0);
            smsActionBtn.setEnabled(suDetected);
            smsActionBtn.setOnClickListener(v -> {
                smsActionBtn.setEnabled(false);
                bridge.runRootSmsAppOpsGrant(res -> {
                    Toast.makeText(c, res.detail, Toast.LENGTH_LONG).show();
                    rebuild.run();
                });
            });
        } else if (CompatibilityPreferences.SMS_STRATEGY_ROOT_ISMS.equals(sms.strategy)) {
            smsActionBtn = ThemeTokens.tonalButton(c, c.getString(R.string.compat_sms_ping_isms_action), 0);
            smsActionBtn.setEnabled(suDetected);
            smsActionBtn.setOnClickListener(v -> {
                smsActionBtn.setEnabled(false);
                bridge.runRootIsmsPing(res -> {
                    String msg = res.optBoolean("ok", false)
                        ? c.getString(R.string.compat_sms_isms_ping_ok, res.optInt("uid", -1))
                        : c.getString(R.string.compat_sms_isms_ping_fail, res.optString("reason", res.optString("error_code", "error")));
                    Toast.makeText(c, msg, Toast.LENGTH_LONG).show();
                    rebuild.run();
                });
            });
        } else {
            smsActionBtn = ThemeTokens.outlinedButton(c, c.getString(R.string.phonelink_oem_sms_configure_action));
            smsActionBtn.setOnClickListener(v -> {
                String vendor = plc == null ? "miui" : plc.oemVendor();
                String pkg = (plc == null || plc.companionPackage().isEmpty())
                    ? PhoneLinkCompanionController.COMPANION_PKG_RELEASE : plc.companionPackage();
                PhoneLinkCompanionController.openOemSmsSettings(c, vendor, pkg);
            });
        }
        LinearLayout.LayoutParams salp = new LinearLayout.LayoutParams(-1, -2);
        salp.topMargin = ThemeTokens.dp(c, 8);
        smsCard.addView(smsActionBtn, salp);

        MaterialButton smsMarkBtn = smsVerified
            ? ThemeTokens.outlinedButton(c, c.getString(R.string.compat_clear_verified_action))
            : ThemeTokens.tonalButton(c, c.getString(R.string.compat_mark_verified_action), 0);
        smsMarkBtn.setOnClickListener(v -> {
            bridge.markSmsCompatVerified(!smsVerified);
            Toast.makeText(c, smsVerified
                ? R.string.compat_verified_cleared_toast : R.string.compat_verified_saved_toast, Toast.LENGTH_SHORT).show();
            rebuild.run();
        });
        LinearLayout.LayoutParams smlp = new LinearLayout.LayoutParams(-1, -2);
        smlp.topMargin = ThemeTokens.dp(c, 6);
        smsCard.addView(smsMarkBtn, smlp);

        return smsCard;
    }
}
