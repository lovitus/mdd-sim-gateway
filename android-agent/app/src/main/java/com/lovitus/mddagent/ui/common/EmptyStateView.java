package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.util.AttributeSet;
import android.view.Gravity;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.google.android.material.button.MaterialButton;

/** Structured Material 3 empty state with icon, headline, explanation, and optional CTA. */
public final class EmptyStateView extends LinearLayout {
    private final ImageView icon;
    private final TextView title;
    private final TextView body;
    private final MaterialButton cta;

    public EmptyStateView(Context context) {
        this(context, null);
    }

    public EmptyStateView(Context context, AttributeSet attrs) {
        super(context, attrs);
        setOrientation(VERTICAL);
        setGravity(Gravity.CENTER_HORIZONTAL);
        setPadding(ThemeTokens.dp(context, 20), ThemeTokens.dp(context, 20),
            ThemeTokens.dp(context, 20), ThemeTokens.dp(context, 20));
        setBackground(ThemeTokens.rounded(context, ThemeTokens.bgCard(context),
            ThemeTokens.strokeCard(context), 16, 1));

        icon = new ImageView(context);
        icon.setPadding(ThemeTokens.dp(context, 10), ThemeTokens.dp(context, 10),
            ThemeTokens.dp(context, 10), ThemeTokens.dp(context, 10));
        icon.setBackground(ThemeTokens.rounded(context, ThemeTokens.tonalSlateBg(context),
            ThemeTokens.tonalSlateStroke(context), 999, 1));
        icon.setImageTintList(ColorStateList.valueOf(ThemeTokens.primary(context)));
        LayoutParams ilp = new LayoutParams(ThemeTokens.dp(context, 44), ThemeTokens.dp(context, 44));
        ilp.bottomMargin = ThemeTokens.dp(context, 10);
        addView(icon, ilp);

        title = new TextView(context);
        title.setTextSize(15f);
        title.setTypeface(null, Typeface.BOLD);
        title.setTextColor(ThemeTokens.textPrimary(context));
        title.setGravity(Gravity.CENTER);
        addView(title);

        body = new TextView(context);
        body.setTextSize(13f);
        body.setTextColor(ThemeTokens.textSecondary(context));
        body.setGravity(Gravity.CENTER);
        LayoutParams blp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        blp.topMargin = ThemeTokens.dp(context, 4);
        addView(body, blp);

        cta = ThemeTokens.tonalButton(context, "", 0);
        cta.setVisibility(GONE);
        LayoutParams clp = new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT);
        clp.topMargin = ThemeTokens.dp(context, 12);
        addView(cta, clp);
    }

    public void bind(int iconRes, String titleText, String bodyText, String actionText, Runnable action) {
        if (iconRes != 0) {
            icon.setImageResource(iconRes);
            icon.setVisibility(VISIBLE);
        } else {
            icon.setVisibility(GONE);
        }
        title.setText(titleText == null ? "" : titleText);
        body.setText(bodyText == null ? "" : bodyText);
        body.setVisibility(bodyText == null || bodyText.isEmpty() ? GONE : VISIBLE);
        if (actionText != null && !actionText.isEmpty() && action != null) {
            cta.setText(actionText);
            cta.setOnClickListener(v -> action.run());
            cta.setVisibility(VISIBLE);
        } else {
            cta.setVisibility(GONE);
        }
    }
}
