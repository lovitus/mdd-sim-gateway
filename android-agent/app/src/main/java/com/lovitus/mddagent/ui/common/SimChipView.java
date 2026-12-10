package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.text.TextUtils;
import android.util.AttributeSet;
import android.view.Gravity;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.lovitus.mddagent.R;

/** Compact SIM / line chip showing SIM title, masked ICCID, and route/mode badge. */
public final class SimChipView extends LinearLayout {
    private final ImageView icon;
    private final TextView title;
    private final TextView meta;
    private final StatusBadgeView badge;

    public SimChipView(Context context) {
        this(context, null);
    }

    public SimChipView(Context context, AttributeSet attrs) {
        super(context, attrs);
        setOrientation(HORIZONTAL);
        setGravity(Gravity.CENTER_VERTICAL);
        setMinimumHeight(ThemeTokens.dp(context, 48));
        setPadding(ThemeTokens.dp(context, 12), ThemeTokens.dp(context, 10),
            ThemeTokens.dp(context, 12), ThemeTokens.dp(context, 10));
        setBackground(ThemeTokens.rounded(context, ThemeTokens.bgElevated(context),
            ThemeTokens.strokeCard(context), 12, 1));

        icon = new ImageView(context);
        icon.setImageResource(R.drawable.ic_mdd_sim_card);
        icon.setImageTintList(ColorStateList.valueOf(ThemeTokens.primary(context)));
        LayoutParams ilp = new LayoutParams(ThemeTokens.dp(context, 22), ThemeTokens.dp(context, 22));
        ilp.setMarginEnd(ThemeTokens.dp(context, 10));
        addView(icon, ilp);

        LinearLayout stack = new LinearLayout(context);
        stack.setOrientation(VERTICAL);
        title = new TextView(context);
        title.setTextSize(13.5f);
        title.setTypeface(null, Typeface.BOLD);
        title.setTextColor(ThemeTokens.textPrimary(context));
        title.setSingleLine(true);
        title.setEllipsize(TextUtils.TruncateAt.END);
        stack.addView(title);

        meta = new TextView(context);
        meta.setTextSize(11.5f);
        meta.setTextColor(ThemeTokens.textSecondary(context));
        meta.setSingleLine(true);
        meta.setEllipsize(TextUtils.TruncateAt.MIDDLE);
        stack.addView(meta);
        addView(stack, new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f));

        badge = new StatusBadgeView(context);
        LayoutParams blp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        blp.setMarginStart(ThemeTokens.dp(context, 8));
        addView(badge, blp);
    }

    public void bind(String simName, String simMeta, String badgeText, StatusBadgeView.Tone tone) {
        title.setText(simName == null ? "" : simName);
        meta.setText(simMeta == null ? "" : simMeta);
        meta.setVisibility(simMeta == null || simMeta.isEmpty() ? GONE : VISIBLE);
        badge.setBadge(badgeText, tone);
    }
}
