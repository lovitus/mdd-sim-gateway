package com.lovitus.mddagent.ui.common;

import android.app.AlertDialog;
import android.content.Context;
import android.view.View;
import android.widget.GridLayout;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.google.android.material.button.MaterialButton;
import com.lovitus.mddagent.R;

import java.util.function.Consumer;

/**
 * Shared 3x4 DTMF keypad dialog for both remote Gateway calls and local VoWiFi calls.
 */
public final class DtmfKeypadDialog {
    private static final String[] DIGITS = {"1", "2", "3", "4", "5", "6", "7", "8", "9", "*", "0", "#"};

    public static final class Handle {
        public final AlertDialog dialog;
        public final TextView statusView;
        public final GridLayout keysGrid;

        Handle(AlertDialog dialog, TextView statusView, GridLayout keysGrid) {
            this.dialog = dialog;
            this.statusView = statusView;
            this.keysGrid = keysGrid;
        }

        public void setStatus(CharSequence text, int color, boolean visible) {
            statusView.setText(text);
            statusView.setTextColor(color);
            statusView.setVisibility(visible ? View.VISIBLE : View.GONE);
        }

        public void setKeysEnabled(boolean enabled) {
            for (int i = 0; i < keysGrid.getChildCount(); i++) {
                keysGrid.getChildAt(i).setEnabled(enabled);
            }
        }

        public void dismiss() {
            if (dialog.isShowing()) dialog.dismiss();
        }
    }

    private DtmfKeypadDialog() {}

    public static Handle show(Context c, Consumer<String> onDigit, Runnable onDismiss) {
        LinearLayout box = new LinearLayout(c);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 8), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 8));

        TextView toneStatus = ThemeTokens.text(c, "", 14f);
        toneStatus.setId(R.id.dtmf_signal);
        toneStatus.setAccessibilityLiveRegion(View.ACCESSIBILITY_LIVE_REGION_POLITE);
        box.addView(toneStatus);

        GridLayout keys = new GridLayout(c);
        keys.setColumnCount(3);
        box.addView(keys);

        AlertDialog dialog = new AlertDialog.Builder(c)
            .setTitle(R.string.call_keypad)
            .setView(box)
            .setNegativeButton(R.string.close, null)
            .create();

        for (String digit : DIGITS) {
            MaterialButton key = ThemeTokens.outlinedButton(c, digit);
            key.setTextSize(21f);
            key.setContentDescription(c.getString(R.string.call_send_tone, digit));
            GridLayout.LayoutParams size = new GridLayout.LayoutParams();
            size.width = 0;
            size.height = ThemeTokens.dp(c, 52);
            size.columnSpec = GridLayout.spec(GridLayout.UNDEFINED, 1f);
            int m = ThemeTokens.dp(c, 3);
            size.setMargins(m, m, m, m);
            keys.addView(key, size);
            key.setOnClickListener(v -> {
                if (onDigit != null) onDigit.accept(digit);
            });
        }

        if (onDismiss != null) {
            dialog.setOnDismissListener(d -> onDismiss.run());
        }
        dialog.show();
        return new Handle(dialog, toneStatus, keys);
    }
}
