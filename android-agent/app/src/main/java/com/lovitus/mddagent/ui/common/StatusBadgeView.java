package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.text.TextUtils;
import android.util.AttributeSet;
import android.view.Gravity;
import android.view.View;
import android.widget.LinearLayout;
import android.widget.TextView;

/** Material 3 status pill with colored dot and >=4.5:1 adaptive Light/Dark contrast. */
public final class StatusBadgeView extends LinearLayout {
    public enum Tone {
        OK,
        WARNING,
        ERROR,
        INFO,
        NEUTRAL
    }

    private final View dot;
    private final TextView label;

    public StatusBadgeView(Context context) {
        this(context, null);
    }

    public StatusBadgeView(Context context, AttributeSet attrs) {
        super(context, attrs);
        setOrientation(HORIZONTAL);
        setGravity(Gravity.CENTER_VERTICAL);
        setPadding(ThemeTokens.dp(context, 10), ThemeTokens.dp(context, 5),
            ThemeTokens.dp(context, 10), ThemeTokens.dp(context, 5));

        dot = new View(context);
        int dotSize = ThemeTokens.dp(context, 8);
        LayoutParams dlp = new LayoutParams(dotSize, dotSize);
        dlp.setMarginEnd(ThemeTokens.dp(context, 6));
        addView(dot, dlp);

        label = new TextView(context);
        label.setTextSize(12f);
        label.setTypeface(null, Typeface.BOLD);
        label.setSingleLine(true);
        label.setEllipsize(TextUtils.TruncateAt.END);
        addView(label, new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT));
    }

    public void setBadge(String text, Tone tone) {
        Context c = getContext();
        int fg;
        int bg;
        int stroke;
        switch (tone) {
            case OK:
                fg = ThemeTokens.tonalTealText(c);
                bg = ThemeTokens.tonalTealBg(c);
                stroke = ThemeTokens.tonalTealStroke(c);
                break;
            case WARNING:
                fg = ThemeTokens.warning(c);
                bg = ThemeTokens.warningBg(c);
                stroke = ThemeTokens.warningStroke(c);
                break;
            case ERROR:
                fg = ThemeTokens.error(c);
                bg = ThemeTokens.errorBg(c);
                stroke = ThemeTokens.errorStroke(c);
                break;
            case INFO:
                fg = ThemeTokens.primary(c);
                bg = ThemeTokens.tonalSlateBg(c);
                stroke = ThemeTokens.tonalSlateStroke(c);
                break;
            case NEUTRAL:
            default:
                fg = ThemeTokens.textSecondary(c);
                bg = ThemeTokens.tonalSlateBg(c);
                stroke = ThemeTokens.strokeCard(c);
                break;
        }
        GradientDrawable dotBg = new GradientDrawable();
        dotBg.setShape(GradientDrawable.OVAL);
        dotBg.setColor(fg);
        dot.setBackground(dotBg);
        label.setText(text == null ? "" : text);
        label.setTextColor(fg);
        setBackground(ThemeTokens.rounded(c, bg, stroke, 999, 1));
    }
}
