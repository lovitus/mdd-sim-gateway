package com.lovitus.mddagent.ui.common;

import android.content.Context;

import androidx.appcompat.widget.AppCompatSpinner;

/**
 * Spinner subclass that preserves full Spinner test/API compatibility while opening a rich Material 3 Bottom Sheet picker.
 */
public final class RichLineSpinner extends AppCompatSpinner {
    public Runnable openSheet;

    public RichLineSpinner(Context context) {
        super(context);
        setBackground(ThemeTokens.rounded(context, ThemeTokens.bgCard(context),
            ThemeTokens.isDark(context) ? ThemeTokens.strokeCard(context) : 0xFFBFD0D8, 14, 1));
        int p = ThemeTokens.dp(context, 2);
        setPadding(p, p, p, p);
    }

    @Override
    public boolean performClick() {
        if (openSheet != null) {
            openSheet.run();
            return true;
        }
        return super.performClick();
    }
}
