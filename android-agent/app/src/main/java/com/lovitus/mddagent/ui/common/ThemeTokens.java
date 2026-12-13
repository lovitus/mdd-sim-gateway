package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.content.res.ColorStateList;
import android.content.res.Configuration;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.view.inputmethod.EditorInfo;
import android.widget.ImageButton;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.textfield.TextInputEditText;
import com.google.android.material.textfield.TextInputLayout;

/**
 * Adaptive Material 3 Light & Dark color palette (>=4.5:1 contrast) and spacing rhythm helpers.
 */
public final class ThemeTokens {
    private ThemeTokens() {}

    public static boolean isDark(Context context) {
        if (context == null) return false;
        int mode = context.getResources().getConfiguration().uiMode & Configuration.UI_MODE_NIGHT_MASK;
        return mode == Configuration.UI_MODE_NIGHT_YES;
    }

    public static int bgPage(Context c) { return isDark(c) ? 0xFF0E1418 : 0xFFF2F5F8; }
    public static int bgCard(Context c) { return isDark(c) ? 0xFF172026 : 0xFFFFFFFF; }
    public static int bgElevated(Context c) { return isDark(c) ? 0xFF1E2A32 : 0xFFF8FAFC; }
    public static int strokeCard(Context c) { return isDark(c) ? 0xFF2B3A44 : 0xFFDBE3E8; }

    public static int textPrimary(Context c) { return isDark(c) ? 0xFFE8EFF4 : 0xFF152232; }
    public static int textSecondary(Context c) { return isDark(c) ? 0xFFA4B5C0 : 0xFF4B5C68; }

    public static int primary(Context c) { return isDark(c) ? 0xFF4FD8CB : 0xFF0C6B64; }
    public static int onPrimary(Context c) { return isDark(c) ? 0xFF003733 : 0xFFFFFFFF; }
    public static int tonalTealBg(Context c) { return isDark(c) ? 0xFF133835 : 0xFFE8F4F2; }
    public static int tonalTealStroke(Context c) { return isDark(c) ? 0xFF275E59 : 0xFFB8DDD7; }
    public static int tonalTealText(Context c) { return isDark(c) ? 0xFF8BE8DF : 0xFF084C47; }

    public static int tonalSlateBg(Context c) { return isDark(c) ? 0xFF1C2730 : 0xFFEDF2F6; }
    public static int tonalSlateStroke(Context c) { return isDark(c) ? 0xFF314351 : 0xFFD0DCE5; }

    public static int ok(Context c) { return isDark(c) ? 0xFF5CE0C8 : 0xFF0C6B64; }
    public static int warning(Context c) { return isDark(c) ? 0xFFFFB951 : 0xFF8A5100; }
    public static int warningBg(Context c) { return isDark(c) ? 0xFF332611 : 0xFFFFF8EA; }
    public static int warningStroke(Context c) { return isDark(c) ? 0xFF6B4E1E : 0xFFF0CF8E; }

    public static int error(Context c) { return isDark(c) ? 0xFFFF8A80 : 0xFFB3261E; }
    public static int errorBg(Context c) { return isDark(c) ? 0xFF3A1818 : 0xFFFCEEEE; }
    public static int errorStroke(Context c) { return isDark(c) ? 0xFF70312E : 0xFFF2B8B5; }

    public static int neutral(Context c) { return isDark(c) ? 0xFF9AAAB5 : 0xFF52616B; }
    public static int divider(Context c) { return isDark(c) ? 0xFF26333D : 0xFFE2E9EE; }
    public static int hangupBg(Context c) { return isDark(c) ? 0xFFD32F2F : 0xFFB3261E; }

    public static int adaptiveStatusColor(Context c, int lightColor) {
        if (!isDark(c)) return lightColor;
        if (lightColor == 0xFF0C6B64) return ok(c);
        if (lightColor == 0xFF8A5100) return warning(c);
        if (lightColor == 0xFFB3261E) return error(c);
        if (lightColor == 0xFF52616B) return neutral(c);
        return textPrimary(c);
    }

    public static int routeFg(Context c, int state, int lightFallback) {
        if (!isDark(c)) return lightFallback;
        if (state == com.lovitus.mddagent.R.string.route_ready) return 0xFF66DF98;
        if (state == com.lovitus.mddagent.R.string.route_unavailable) return error(c);
        if (state == com.lovitus.mddagent.R.string.route_busy
                || state == com.lovitus.mddagent.R.string.route_unknown
                || state == com.lovitus.mddagent.R.string.route_connecting) return warning(c);
        return 0xFFB6C2CC;
    }

    public static int routeBg(Context c, int state, int lightFallback) {
        if (!isDark(c)) return lightFallback;
        if (state == com.lovitus.mddagent.R.string.route_ready) return 0xFF133322;
        if (state == com.lovitus.mddagent.R.string.route_unavailable) return errorBg(c);
        if (state == com.lovitus.mddagent.R.string.route_busy
                || state == com.lovitus.mddagent.R.string.route_unknown
                || state == com.lovitus.mddagent.R.string.route_connecting) return warningBg(c);
        return tonalSlateBg(c);
    }

    public static int routeStroke(Context c, int state, int lightFallback) {
        if (!isDark(c)) return lightFallback;
        if (state == com.lovitus.mddagent.R.string.route_ready) return 0xFF266142;
        if (state == com.lovitus.mddagent.R.string.route_unavailable) return errorStroke(c);
        if (state == com.lovitus.mddagent.R.string.route_busy
                || state == com.lovitus.mddagent.R.string.route_unknown
                || state == com.lovitus.mddagent.R.string.route_connecting) return warningStroke(c);
        return tonalSlateStroke(c);
    }

    public static int dp(Context context, float value) {
        return Math.round(value * context.getResources().getDisplayMetrics().density);
    }

    public static GradientDrawable rounded(Context c, int fill, int stroke, float radiusDp, float strokeDp) {
        GradientDrawable d = new GradientDrawable();
        d.setCornerRadius(dp(c, radiusDp));
        d.setColor(fill);
        if (strokeDp > 0) {
            d.setStroke(Math.max(1, dp(c, strokeDp)), stroke);
        }
        return d;
    }

    public static GradientDrawable chatBubble(Context c, boolean outbound, boolean failed) {
        GradientDrawable d = new GradientDrawable();
        float r = dp(c, 16);
        float sharp = dp(c, 4);
        d.setCornerRadii(outbound
            ? new float[]{r, r, sharp, sharp, r, r, r, r}
            : new float[]{sharp, sharp, r, r, r, r, r, r});
        if (failed) {
            d.setColor(errorBg(c));
            d.setStroke(Math.max(1, dp(c, 1)), errorStroke(c));
        } else if (outbound) {
            d.setColor(tonalTealBg(c));
            d.setStroke(Math.max(1, dp(c, 1)), tonalTealStroke(c));
        } else {
            d.setColor(bgCard(c));
            d.setStroke(Math.max(1, dp(c, 1)), strokeCard(c));
        }
        return d;
    }

    public static LinearLayout card(Context c, int fill, int stroke, int padH, int padV, int bottomMarginDp) {
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setBackground(rounded(c, fill, stroke, 16, 1));
        box.setPadding(dp(c, padH), dp(c, padV), dp(c, padH), dp(c, padV));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.bottomMargin = dp(c, bottomMarginDp);
        box.setLayoutParams(lp);
        return box;
    }

    public static LinearLayout surfaceCard(Context c) {
        return card(c, bgCard(c), strokeCard(c), 16, 14, 12);
    }

    public static LinearLayout tonalCard(Context c) {
        return card(c, tonalTealBg(c), tonalTealStroke(c), 16, 14, 12);
    }

    public static LinearLayout slateCard(Context c) {
        return card(c, tonalSlateBg(c), tonalSlateStroke(c), 16, 14, 12);
    }

    public static LinearLayout horizontalRow(Context c, int topMarginDp, int bottomMarginDp) {
        LinearLayout row = new LinearLayout(c);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.topMargin = dp(c, topMarginDp);
        lp.bottomMargin = dp(c, bottomMarginDp);
        row.setLayoutParams(lp);
        return row;
    }

    public static void addWeighted(LinearLayout row, View child, int gapStartDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        if (gapStartDp > 0) lp.setMarginStart(dp(row.getContext(), gapStartDp));
        row.addView(child, lp);
    }

    public static TextView text(Context c, String value, float sizeSp) {
        TextView tv = new TextView(c);
        tv.setText(value);
        tv.setTextSize(sizeSp);
        tv.setTextColor(textPrimary(c));
        tv.setPadding(0, dp(c, 2), 0, dp(c, 2));
        return tv;
    }

    public static TextView sectionTitle(Context c, int titleRes) {
        TextView tv = text(c, c.getString(titleRes), 14f);
        tv.setTypeface(null, Typeface.BOLD);
        tv.setTextColor(textPrimary(c));
        tv.setPadding(0, 0, 0, dp(c, 6));
        return tv;
    }

    public static MaterialButton outlinedButton(Context c, String label) {
        MaterialButton button = new MaterialButton(c);
        button.setText(label);
        button.setAllCaps(false);
        button.setTextSize(13.5f);
        button.setMinHeight(dp(c, 48));
        button.setMinimumHeight(dp(c, 48));
        button.setMinimumWidth(0);
        button.setMinWidth(0);
        button.setMaxLines(2);
        button.setEllipsize(TextUtils.TruncateAt.END);
        button.setInsetTop(dp(c, 2));
        button.setInsetBottom(dp(c, 2));
        button.setPadding(dp(c, 12), dp(c, 6), dp(c, 12), dp(c, 6));
        button.setCornerRadius(dp(c, 12));
        button.setElevation(0);
        button.setStateListAnimator(null);
        button.setBackgroundTintList(ColorStateList.valueOf(bgCard(c)));
        button.setStrokeWidth(Math.max(1, dp(c, 1)));
        button.setStrokeColor(ColorStateList.valueOf(strokeCard(c)));
        button.setTextColor(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_enabled}, new int[]{}},
            new int[]{textPrimary(c), neutral(c)}));
        button.setIconTint(button.getTextColors());
        button.setIconSize(dp(c, 18));
        button.setIconPadding(dp(c, 6));
        return button;
    }

    public static MaterialButton tonalButton(Context c, String label, int iconRes) {
        MaterialButton b = outlinedButton(c, label);
        b.setStrokeColor(ColorStateList.valueOf(tonalTealStroke(c)));
        b.setBackgroundTintList(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_enabled}, new int[]{}},
            new int[]{tonalTealBg(c), tonalSlateBg(c)}));
        b.setTextColor(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_enabled}, new int[]{}},
            new int[]{tonalTealText(c), neutral(c)}));
        b.setIconTint(b.getTextColors());
        if (iconRes != 0) {
            b.setIconResource(iconRes);
            b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        }
        return b;
    }

    public static MaterialButton primaryButton(Context c, String label, int iconRes) {
        MaterialButton b = outlinedButton(c, label);
        b.setStrokeWidth(0);
        b.setCornerRadius(dp(c, 14));
        b.setTextSize(15f);
        b.setTypeface(null, Typeface.BOLD);
        b.setBackgroundTintList(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_enabled}, new int[]{}},
            new int[]{primary(c), tonalSlateBg(c)}));
        b.setTextColor(new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_enabled}, new int[]{}},
            new int[]{onPrimary(c), neutral(c)}));
        b.setIconTint(b.getTextColors());
        if (iconRes != 0) {
            b.setIconResource(iconRes);
            b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        }
        return b;
    }

    public static MaterialButton dangerButton(Context c, String label, int iconRes) {
        MaterialButton b = outlinedButton(c, label);
        b.setStrokeColor(ColorStateList.valueOf(errorStroke(c)));
        b.setBackgroundTintList(ColorStateList.valueOf(errorBg(c)));
        b.setTextColor(error(c));
        b.setIconTint(ColorStateList.valueOf(error(c)));
        if (iconRes != 0) {
            b.setIconResource(iconRes);
            b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        }
        return b;
    }

    public static MaterialButton chip(Context c, int iconRes, String label, int fg, int bg, int stroke, Runnable action) {
        MaterialButton b = new MaterialButton(c);
        b.setText(label);
        b.setAllCaps(false);
        b.setTextSize(12f);
        b.setMinHeight(dp(c, 48));
        b.setMinimumHeight(dp(c, 48));
        b.setMinimumWidth(dp(c, 48));
        b.setMinWidth(dp(c, 48));
        b.setInsetTop(dp(c, 6));
        b.setInsetBottom(dp(c, 6));
        b.setPadding(dp(c, 10), dp(c, 2), dp(c, 10), dp(c, 2));
        b.setCornerRadius(dp(c, 999));
        b.setElevation(0);
        b.setStateListAnimator(null);
        b.setSingleLine(true);
        b.setEllipsize(TextUtils.TruncateAt.END);
        b.setBackgroundTintList(ColorStateList.valueOf(bg));
        b.setStrokeWidth(Math.max(1, dp(c, 1)));
        b.setStrokeColor(ColorStateList.valueOf(stroke));
        b.setTextColor(fg);
        if (iconRes != 0) {
            b.setIconResource(iconRes);
            b.setIconSize(dp(c, 15));
            b.setIconPadding(dp(c, 4));
            b.setIconTint(ColorStateList.valueOf(fg));
            b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        }
        if (action != null) b.setOnClickListener(v -> action.run());
        return b;
    }

    public static void styleStatusPill(Context c, TextView view, int textColor) {
        int alphaBg = (textColor & 0x00FFFFFF) | 0x1C000000;
        int alphaStroke = (textColor & 0x00FFFFFF) | 0x44000000;
        view.setTextColor(textColor);
        view.setBackground(rounded(c, alphaBg, alphaStroke, 999, 1));
        view.setPadding(dp(c, 10), dp(c, 4), dp(c, 10), dp(c, 4));
    }

    public static TextInputEditText outlinedInput(Context c, ViewGroup parent, int id, int hintRes,
                                                  int inputType, boolean singleLine, String initialValue) {
        TextInputLayout layout = new TextInputLayout(c);
        layout.setBoxBackgroundMode(TextInputLayout.BOX_BACKGROUND_OUTLINE);
        layout.setHint(c.getString(hintRes));
        layout.setBoxCornerRadii(dp(c, 12), dp(c, 12), dp(c, 12), dp(c, 12));
        TextInputEditText edit = new TextInputEditText(layout.getContext());
        if (id != 0) edit.setId(id);
        edit.setSingleLine(singleLine);
        edit.setTextSize(15f);
        edit.setInputType(inputType);
        edit.setImeOptions(EditorInfo.IME_FLAG_NO_EXTRACT_UI | EditorInfo.IME_FLAG_NO_FULLSCREEN);
        if (initialValue != null) edit.setText(initialValue);
        layout.addView(edit, new LinearLayout.LayoutParams(-1, -2));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.bottomMargin = dp(c, 8);
        parent.addView(layout, lp);
        return edit;
    }

    public static ImageButton toolButton(Context c, int iconRes, String title, Runnable action) {
        ImageButton button = new ImageButton(c);
        button.setImageResource(iconRes);
        button.setImageTintList(ColorStateList.valueOf(textPrimary(c)));
        button.setPadding(dp(c, 10), dp(c, 10), dp(c, 10), dp(c, 10));
        button.setMinimumWidth(dp(c, 48));
        button.setMinimumHeight(dp(c, 48));
        button.setContentDescription(title);
        button.setTooltipText(title);
        android.util.TypedValue value = new android.util.TypedValue();
        c.getTheme().resolveAttribute(android.R.attr.selectableItemBackgroundBorderless, value, true);
        button.setBackgroundResource(value.resourceId);
        button.setOnClickListener(v -> action.run());
        return button;
    }
}
