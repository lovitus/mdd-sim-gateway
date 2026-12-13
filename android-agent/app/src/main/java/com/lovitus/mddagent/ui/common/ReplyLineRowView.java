package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.view.accessibility.AccessibilityNodeInfo;
import android.widget.Checkable;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.RadioButton;
import android.widget.TextView;

import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;

import org.json.JSONObject;

/**
 * Checkable 2-line rich SIM row for reply line picker (preserves ListView CHOICE_MODE_SINGLE accessibility & row indices).
 */
public final class ReplyLineRowView extends LinearLayout implements Checkable {
    private boolean checked;
    private String accessibleSummary = "";
    private final ImageView simIcon;
    private final TextView name, phone, provenBadge, readinessPill, iccid, routes;
    private final RadioButton radio;

    public ReplyLineRowView(Context context) {
        super(context);
        setOrientation(HORIZONTAL);
        setGravity(Gravity.CENTER_VERTICAL);
        int pad = ThemeTokens.dp(context, 8);
        setPadding(pad, pad, pad, pad);

        simIcon = new ImageView(context);
        simIcon.setImageResource(R.drawable.ic_mdd_sim_card);
        int iconPad = ThemeTokens.dp(context, 4);
        simIcon.setPadding(iconPad, iconPad, iconPad, iconPad);
        LayoutParams iconLp = new LayoutParams(ThemeTokens.dp(context, 24), ThemeTokens.dp(context, 24));
        iconLp.setMarginEnd(ThemeTokens.dp(context, 7));
        addView(simIcon, iconLp);

        LinearLayout stack = new LinearLayout(context);
        stack.setOrientation(VERTICAL);
        addView(stack, new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f));

        LinearLayout row1 = new LinearLayout(context);
        row1.setOrientation(HORIZONTAL);
        row1.setGravity(Gravity.CENTER_VERTICAL);
        name = new TextView(context);
        name.setTextSize(13f);
        name.setTypeface(null, Typeface.BOLD);
        name.setTextColor(ThemeTokens.textPrimary(context));
        name.setSingleLine(true);
        name.setEllipsize(TextUtils.TruncateAt.END);
        name.setMaxWidth(ThemeTokens.dp(context, 98));
        row1.addView(name, new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT));

        phone = new TextView(context);
        phone.setTextSize(12f);
        phone.setTextColor(ThemeTokens.isDark(context) ? 0xFFA4D4CF : 0xFF244558);
        phone.setSingleLine(true);
        phone.setEllipsize(TextUtils.TruncateAt.MIDDLE);
        LayoutParams phoneLp = new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f);
        phoneLp.setMarginStart(ThemeTokens.dp(context, 5));
        row1.addView(phone, phoneLp);

        provenBadge = new TextView(context);
        provenBadge.setTextSize(10f);
        provenBadge.setTypeface(null, Typeface.BOLD);
        provenBadge.setTextColor(ThemeTokens.ok(context));
        provenBadge.setBackground(ThemeTokens.rounded(context, ThemeTokens.tonalTealBg(context), ThemeTokens.tonalTealStroke(context), 999, 1));
        provenBadge.setPadding(ThemeTokens.dp(context, 5), ThemeTokens.dp(context, 1), ThemeTokens.dp(context, 5), ThemeTokens.dp(context, 1));
        provenBadge.setVisibility(View.GONE);
        LayoutParams provenLp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        provenLp.setMarginStart(ThemeTokens.dp(context, 4));
        row1.addView(provenBadge, provenLp);

        readinessPill = new TextView(context);
        readinessPill.setTextSize(10.5f);
        readinessPill.setTypeface(null, Typeface.BOLD);
        readinessPill.setSingleLine(true);
        readinessPill.setPadding(ThemeTokens.dp(context, 6), ThemeTokens.dp(context, 1), ThemeTokens.dp(context, 6), ThemeTokens.dp(context, 1));
        LayoutParams pillLp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        pillLp.setMarginStart(ThemeTokens.dp(context, 4));
        row1.addView(readinessPill, pillLp);
        stack.addView(row1, new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT));

        LinearLayout row2 = new LinearLayout(context);
        row2.setOrientation(HORIZONTAL);
        row2.setGravity(Gravity.CENTER_VERTICAL);
        LayoutParams row2Lp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        row2Lp.topMargin = ThemeTokens.dp(context, 3);
        iccid = new TextView(context);
        iccid.setTextSize(11f);
        iccid.setTypeface(Typeface.MONOSPACE);
        iccid.setTextColor(ThemeTokens.textSecondary(context));
        iccid.setSingleLine(true);
        LayoutParams iccidLp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        iccidLp.setMarginEnd(ThemeTokens.dp(context, 6));
        row2.addView(iccid, iccidLp);

        routes = new TextView(context);
        routes.setTextSize(11f);
        routes.setTextColor(ThemeTokens.textSecondary(context));
        routes.setSingleLine(true);
        routes.setEllipsize(TextUtils.TruncateAt.END);
        row2.addView(routes, new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f));
        stack.addView(row2, row2Lp);

        radio = new RadioButton(context);
        radio.setClickable(false);
        radio.setFocusable(false);
        radio.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO);
        radio.setButtonTintList(ColorStateList.valueOf(ThemeTokens.ok(context)));
        LayoutParams radioLp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        radioLp.setMarginStart(ThemeTokens.dp(context, 4));
        addView(radio, radioLp);
        applyBackground();
    }

    public void bind(JSONObject line, String preferredMode, boolean online, boolean provenOriginal) {
        Context ctx = getContext();
        String rawName = line.optString("name", line.optString("id"));
        if (rawName.isEmpty()) rawName = line.optString("id");
        String num = line.optString("number").trim();
        String card = line.optString("card_id").trim();
        name.setText(rawName);
        phone.setText(num.isEmpty() ? ctx.getString(R.string.number_unavailable) : num);
        phone.setTextColor(ThemeTokens.isDark(ctx)
            ? (num.isEmpty() ? ThemeTokens.neutral(ctx) : 0xFFA4D4CF)
            : (num.isEmpty() ? 0xFF7B8A94 : 0xFF244558));
        provenBadge.setText(R.string.reply_original_badge);
        provenBadge.setVisibility(provenOriginal ? View.VISIBLE : View.GONE);

        int modeState = UiLabels.routeState(line, preferredMode, true, online);
        readinessPill.setText(modeState);
        int modeFg = ThemeTokens.routeFg(ctx, modeState, UiLabels.routeColor(modeState));
        int modeBg = ThemeTokens.routeBg(ctx, modeState, UiLabels.routePillBg(modeState));
        int modeStroke = ThemeTokens.routeStroke(ctx, modeState, UiLabels.routePillStroke(modeState));
        readinessPill.setTextColor(modeFg);
        readinessPill.setBackground(ThemeTokens.rounded(ctx, modeBg, modeStroke, 999, 1));

        simIcon.setBackground(ThemeTokens.rounded(ctx, modeBg, modeStroke, 9, 1));
        simIcon.setImageTintList(ColorStateList.valueOf(modeFg));

        String midCard = card.isEmpty() ? ctx.getString(R.string.iccid_missing) : UiLabels.middleIccid(card);
        iccid.setText(midCard);
        int wifiState = UiLabels.routeState(line, "vowifi", true, online);
        int cellState = UiLabels.routeState(line, "cellular", true, online);
        String routeSummary = "VoWiFi · " + ctx.getString(wifiState) + "  " + ctx.getString(R.string.cellular) + " · " + ctx.getString(cellState);
        routes.setText(routeSummary);
        accessibleSummary = rawName + " · " + (num.isEmpty() ? ctx.getString(R.string.number_unavailable) : num) + " · " + midCard + " · " + routeSummary;
    }

    private void applyBackground() {
        Context ctx = getContext();
        if (ThemeTokens.isDark(ctx)) {
            setBackground(ThemeTokens.rounded(ctx,
                checked ? ThemeTokens.tonalTealBg(ctx) : ThemeTokens.bgElevated(ctx),
                checked ? ThemeTokens.tonalTealStroke(ctx) : ThemeTokens.strokeCard(ctx), 12, 1));
        } else {
            setBackground(ThemeTokens.rounded(ctx,
                checked ? 0xFFE6F3F1 : ThemeTokens.bgCard(ctx),
                checked ? 0xFF8AC7BE : 0xFFE4ECEF, 12, 1));
        }
    }

    @Override
    public void setChecked(boolean value) {
        if (checked == value) return;
        checked = value;
        radio.setChecked(value);
        applyBackground();
    }

    @Override
    public boolean isChecked() {
        return checked;
    }

    @Override
    public void toggle() {
        setChecked(!checked);
    }

    @Override
    public void onInitializeAccessibilityNodeInfo(AccessibilityNodeInfo info) {
        super.onInitializeAccessibilityNodeInfo(info);
        info.setCheckable(true);
        info.setChecked(checked);
        if (!accessibleSummary.isEmpty()) info.setText(accessibleSummary);
    }
}
