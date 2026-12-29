package com.lovitus.mddagent.phonelink;

import android.Manifest;
import android.app.Activity;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.os.Build;
import android.os.Bundle;
import android.os.IBinder;
import android.view.View;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

/**
 * Minimal local-only status, OEM SMS permission guidance, &amp; ADB activation screen for
 * {@code :phonelink-companion}. Contains ZERO network UI, ZERO login forms, and ZERO gateway credentials.
 */
public final class CompanionStatusActivity extends Activity {
    private static final int REQ_SMS_PERMS = 1001;
    private TextView statusView;
    private LinearLayout oemWarningBox;
    private TextView oemWarningTitle;
    private TextView oemWarningBody;
    private Button oemConfigureBtn;
    private OemSmsPermissionAdvisor.Advice lastAdvice = OemSmsPermissionAdvisor.Advice.none();

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        float density = getResources().getDisplayMetrics().density;
        int pad = Math.round(20 * density);
        int cardPad = Math.round(14 * density);
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(pad, pad, pad, pad);

        TextView title = new TextView(this);
        title.setText(R.string.companion_title);
        title.setTextSize(20f);
        title.setTypeface(null, Typeface.BOLD);
        box.addView(title);

        TextView sub = new TextView(this);
        sub.setText(R.string.companion_subtitle);
        sub.setPadding(0, pad / 2, 0, pad);
        box.addView(sub);

        statusView = new TextView(this);
        statusView.setTextSize(15f);
        box.addView(statusView);

        // Vendor ROM (MIUI / HyperOS / ColorOS / OriginOS) SMS security dialog guidance banner
        oemWarningBox = new LinearLayout(this);
        oemWarningBox.setOrientation(LinearLayout.VERTICAL);
        oemWarningBox.setPadding(cardPad, cardPad, cardPad, cardPad);
        GradientDrawable warnBg = new GradientDrawable();
        warnBg.setCornerRadius(12 * density);
        warnBg.setColor(0xFFFFF8EA);
        warnBg.setStroke(Math.max(1, Math.round(density)), 0xFFF0CF8E);
        oemWarningBox.setBackground(warnBg);

        oemWarningTitle = new TextView(this);
        oemWarningTitle.setText(R.string.companion_oem_sms_warning_title);
        oemWarningTitle.setTextSize(14.5f);
        oemWarningTitle.setTypeface(null, Typeface.BOLD);
        oemWarningTitle.setTextColor(0xFF8A5100);
        oemWarningBox.addView(oemWarningTitle);

        oemWarningBody = new TextView(this);
        oemWarningBody.setTextSize(13f);
        oemWarningBody.setTextColor(0xFF4B5C68);
        oemWarningBody.setPadding(0, Math.round(6 * density), 0, Math.round(10 * density));
        oemWarningBox.addView(oemWarningBody);

        oemConfigureBtn = new Button(this);
        oemConfigureBtn.setText(R.string.companion_oem_sms_configure_action);
        oemConfigureBtn.setAllCaps(false);
        oemConfigureBtn.setTextColor(Color.WHITE);
        oemConfigureBtn.setBackgroundColor(0xFF8A5100);
        oemConfigureBtn.setOnClickListener(v -> handleConfigureOemSmsClick());
        oemWarningBox.addView(oemConfigureBtn);

        LinearLayout.LayoutParams warnLp = new LinearLayout.LayoutParams(
            LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT);
        warnLp.topMargin = Math.round(16 * density);
        oemWarningBox.setVisibility(View.GONE);
        box.addView(oemWarningBox, warnLp);

        TextView adb = new TextView(this);
        adb.setText(formatAdbHintForSdk(
            getString(R.string.companion_adb_hint, getPackageName()), Build.VERSION.SDK_INT));
        adb.setTextIsSelectable(true);
        adb.setPadding(0, pad, 0, 0);
        box.addView(adb);

        ScrollView scroll = new ScrollView(this);
        scroll.addView(box);
        setContentView(scroll);
    }

    @Override
    protected void onResume() {
        super.onResume();
        IBinder cur = BridgeProvider.privilegedBinder;
        boolean activated = cur != null && cur.isBinderAlive();
        statusView.setText(activated ? R.string.companion_status_activated : R.string.companion_status_not_activated);
        refreshOemSmsGuidance();
    }

    private void handleConfigureOemSmsClick() {
        if (checkSelfPermission(Manifest.permission.SEND_SMS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{
                Manifest.permission.SEND_SMS,
                Manifest.permission.RECEIVE_SMS,
                Manifest.permission.READ_SMS,
                Manifest.permission.READ_PHONE_STATE
            }, REQ_SMS_PERMS);
            return;
        }
        OemSmsPermissionAdvisor.openOemSmsSettings(this, lastAdvice.oemVendor, getPackageName());
    }

    @Override
    public void onRequestPermissionsResult(int requestCode, String[] permissions, int[] grantResults) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults);
        if (requestCode == REQ_SMS_PERMS) {
            refreshOemSmsGuidance();
            if (lastAdvice.oemSmsSetupNeeded) {
                OemSmsPermissionAdvisor.openOemSmsSettings(this, lastAdvice.oemVendor, getPackageName());
            }
        }
    }

    private void refreshOemSmsGuidance() {
        try {
            lastAdvice = OemSmsPermissionAdvisor.forContext(this).inspect();
        } catch (Throwable ignored) {
            lastAdvice = OemSmsPermissionAdvisor.Advice.none();
        }
        if (lastAdvice.oemSmsSetupNeeded) {
            String body = getString(R.string.companion_oem_sms_warning_body);
            if (!lastAdvice.oemSmsMissingSummary.isEmpty()) {
                body = body + "\n\n" + getString(
                    R.string.companion_oem_sms_missing_line, lastAdvice.oemSmsMissingSummary);
            }
            oemWarningBody.setText(body);
            oemWarningBox.setVisibility(View.VISIBLE);
        } else {
            oemWarningBox.setVisibility(View.GONE);
        }
    }

    static String formatAdbHintForSdk(String rawHint, int sdkInt) {
        return rawHint == null ? "" : (sdkInt < 31 ? rawHint.replace(" --no-restart", "") : rawHint);
    }
}
