package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.text.TextUtils;
import android.util.AttributeSet;
import android.view.Gravity;
import android.view.View;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.lovitus.mddagent.R;

/** Compact SIM / line chip showing SIM title, subtitle, status badge, and optional ☎️ / ✉️ quick actions. */
public final class SimChipView extends LinearLayout {
    private final ImageView icon;
    private final TextView title;
    private final TextView meta;
    private final StatusBadgeView badge;
    private final LinearLayout actionsRow;
    private final TextView callActionBtn;
    private final TextView msgActionBtn;

    public SimChipView(Context context) {
        this(context, null);
    }

    public SimChipView(Context context, AttributeSet attrs) {
        super(context, attrs);
        setOrientation(HORIZONTAL);
        setGravity(Gravity.CENTER_VERTICAL);
        setMinimumHeight(ThemeTokens.dp(context, 52));
        setPadding(ThemeTokens.dp(context, 12), ThemeTokens.dp(context, 10),
            ThemeTokens.dp(context, 10), ThemeTokens.dp(context, 10));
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

        LinearLayout topRow = new LinearLayout(context);
        topRow.setOrientation(HORIZONTAL);
        topRow.setGravity(Gravity.CENTER_VERTICAL);
        title = new TextView(context);
        title.setTextSize(13.5f);
        title.setTypeface(null, Typeface.BOLD);
        title.setTextColor(ThemeTokens.textPrimary(context));
        title.setSingleLine(true);
        title.setEllipsize(TextUtils.TruncateAt.END);
        topRow.addView(title, new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f));

        badge = new StatusBadgeView(context);
        LayoutParams blp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        blp.setMarginStart(ThemeTokens.dp(context, 6));
        topRow.addView(badge, blp);
        stack.addView(topRow, new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT));

        meta = new TextView(context);
        meta.setTextSize(11.5f);
        meta.setTextColor(ThemeTokens.textSecondary(context));
        meta.setSingleLine(true);
        meta.setEllipsize(TextUtils.TruncateAt.END);
        LayoutParams mlp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        mlp.topMargin = ThemeTokens.dp(context, 2);
        stack.addView(meta, mlp);
        addView(stack, new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f));

        actionsRow = new LinearLayout(context);
        actionsRow.setOrientation(HORIZONTAL);
        actionsRow.setGravity(Gravity.CENTER_VERTICAL);
        actionsRow.setVisibility(View.GONE);
        LayoutParams arp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        arp.setMarginStart(ThemeTokens.dp(context, 6));
        addView(actionsRow, arp);

        callActionBtn = createActionIconButton(context, R.id.home_line_call_btn, "\u260E\uFE0F");
        actionsRow.addView(callActionBtn, new LayoutParams(ThemeTokens.dp(context, 38), ThemeTokens.dp(context, 38)));

        msgActionBtn = createActionIconButton(context, R.id.home_line_msg_btn, "\u2709\uFE0F");
        LayoutParams msgLp = new LayoutParams(ThemeTokens.dp(context, 38), ThemeTokens.dp(context, 38));
        msgLp.setMarginStart(ThemeTokens.dp(context, 6));
        actionsRow.addView(msgActionBtn, msgLp);
    }

    private static TextView createActionIconButton(Context context, int id, String glyph) {
        TextView btn = new TextView(context);
        btn.setId(id);
        btn.setText(glyph);
        btn.setTextSize(16f);
        btn.setGravity(Gravity.CENTER);
        btn.setIncludeFontPadding(false);
        btn.setClickable(true);
        btn.setFocusable(true);
        btn.setBackground(ThemeTokens.rounded(context, ThemeTokens.tonalTealBg(context),
            ThemeTokens.tonalTealStroke(context), 10, 1));
        return btn;
    }

    public void bind(String simName, String simMeta, String badgeText, StatusBadgeView.Tone tone) {
        title.setText(simName == null ? "" : simName);
        meta.setText(simMeta == null ? "" : simMeta);
        meta.setVisibility(simMeta == null || simMeta.isEmpty() ? GONE : VISIBLE);
        badge.setBadge(badgeText, tone);
    }

    public void setQuickActions(boolean showCall, boolean callEnabled, String callContentDesc, Runnable onCall,
                                boolean showMsg, boolean msgEnabled, String msgContentDesc, Runnable onMsg) {
        if (!showCall && !showMsg) {
            actionsRow.setVisibility(View.GONE);
            return;
        }
        actionsRow.setVisibility(View.VISIBLE);
        bindActionButton(callActionBtn, showCall, callEnabled, callContentDesc, onCall);
        bindActionButton(msgActionBtn, showMsg, msgEnabled, msgContentDesc, onMsg);
    }

    private void bindActionButton(TextView btn, boolean visible, boolean enabled,
                                  String contentDesc, Runnable action) {
        btn.setVisibility(visible ? View.VISIBLE : View.GONE);
        if (!visible) {
            btn.setOnClickListener(null);
            return;
        }
        Context c = getContext();
        btn.setEnabled(enabled);
        btn.setAlpha(enabled ? 1f : 0.35f);
        btn.setContentDescription(contentDesc);
        btn.setBackground(ThemeTokens.rounded(c,
            enabled ? ThemeTokens.tonalTealBg(c) : ThemeTokens.bgCard(c),
            enabled ? ThemeTokens.tonalTealStroke(c) : ThemeTokens.strokeCard(c), 10, 1));
        btn.setOnClickListener(enabled && action != null ? v -> action.run() : null);
    }
}
