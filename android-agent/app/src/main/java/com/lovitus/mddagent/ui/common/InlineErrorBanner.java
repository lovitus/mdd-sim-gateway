package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.graphics.Typeface;
import android.util.AttributeSet;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.google.android.material.button.MaterialButton;

/** Inline adaptive warning/error/info banner with optional action button. */
public final class InlineErrorBanner extends LinearLayout {
    private final TextView title;
    private final TextView message;
    private final MaterialButton actionButton;

    public InlineErrorBanner(Context context) {
        this(context, null);
    }

    public InlineErrorBanner(Context context, AttributeSet attrs) {
        super(context, attrs);
        setOrientation(VERTICAL);
        setPadding(ThemeTokens.dp(context, 14), ThemeTokens.dp(context, 12),
            ThemeTokens.dp(context, 14), ThemeTokens.dp(context, 12));

        title = new TextView(context);
        title.setTextSize(14f);
        title.setTypeface(null, Typeface.BOLD);
        addView(title);

        message = new TextView(context);
        message.setTextSize(12.5f);
        LayoutParams mlp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        mlp.topMargin = ThemeTokens.dp(context, 3);
        addView(message, mlp);

        actionButton = ThemeTokens.outlinedButton(context, "");
        actionButton.setVisibility(GONE);
        LayoutParams alp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        alp.topMargin = ThemeTokens.dp(context, 8);
        addView(actionButton, alp);
    }

    public void showWarning(String titleText, String bodyText, String ctaLabel, Runnable ctaAction) {
        Context c = getContext();
        setBackground(ThemeTokens.rounded(c, ThemeTokens.warningBg(c), ThemeTokens.warningStroke(c), 14, 1));
        title.setTextColor(ThemeTokens.warning(c));
        message.setTextColor(ThemeTokens.textSecondary(c));
        bindCommon(titleText, bodyText, ctaLabel, ctaAction);
    }

    public void showError(String titleText, String bodyText, String ctaLabel, Runnable ctaAction) {
        Context c = getContext();
        setBackground(ThemeTokens.rounded(c, ThemeTokens.errorBg(c), ThemeTokens.errorStroke(c), 14, 1));
        title.setTextColor(ThemeTokens.error(c));
        message.setTextColor(ThemeTokens.textPrimary(c));
        bindCommon(titleText, bodyText, ctaLabel, ctaAction);
    }

    public void showInfo(String titleText, String bodyText, String ctaLabel, Runnable ctaAction) {
        Context c = getContext();
        setBackground(ThemeTokens.rounded(c, ThemeTokens.tonalTealBg(c), ThemeTokens.tonalTealStroke(c), 14, 1));
        title.setTextColor(ThemeTokens.tonalTealText(c));
        message.setTextColor(ThemeTokens.textSecondary(c));
        bindCommon(titleText, bodyText, ctaLabel, ctaAction);
    }

    private void bindCommon(String titleText, String bodyText, String ctaLabel, Runnable ctaAction) {
        title.setText(titleText == null ? "" : titleText);
        title.setVisibility(titleText == null || titleText.isEmpty() ? GONE : VISIBLE);
        message.setText(bodyText == null ? "" : bodyText);
        message.setVisibility(bodyText == null || bodyText.isEmpty() ? GONE : VISIBLE);
        if (ctaLabel != null && !ctaLabel.isEmpty() && ctaAction != null) {
            actionButton.setText(ctaLabel);
            actionButton.setOnClickListener(v -> ctaAction.run());
            actionButton.setVisibility(VISIBLE);
        } else {
            actionButton.setVisibility(GONE);
        }
        setVisibility(VISIBLE);
    }
}
