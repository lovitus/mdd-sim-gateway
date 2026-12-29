package com.lovitus.mddagent.ui.common;

import android.app.AlertDialog;
import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.widget.ImageButton;
import android.widget.LinearLayout;
import android.widget.PopupWindow;
import android.widget.ScrollView;
import android.widget.TextView;

import com.lovitus.mddagent.R;
import com.lovitus.mddagent.UiLabels;

import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;
import java.util.function.Supplier;

/**
 * Reusable {@code ℹ️} technical detail button and anchored Material popup (with AlertDialog fallback
 * when detached) so primary cards stay clean while full Host/Agent ID, ICCID, USB path, proxy,
 * local IP, and R4 PhoneLink voice probe specs remain one tap away.
 */
public final class InfoPopoverHelper {
    private static volatile java.lang.ref.WeakReference<PopupWindow> activePopupRef;

    private InfoPopoverHelper() {}

    public static View activePopoverContentView() {
        java.lang.ref.WeakReference<PopupWindow> ref = activePopupRef;
        PopupWindow popup = ref == null ? null : ref.get();
        return (popup != null && popup.isShowing()) ? popup.getContentView() : null;
    }

    public static void dismissActivePopover() {
        java.lang.ref.WeakReference<PopupWindow> ref = activePopupRef;
        activePopupRef = null;
        PopupWindow popup = ref == null ? null : ref.get();
        if (popup != null && popup.isShowing()) {
            try {
                popup.dismiss();
            } catch (RuntimeException ignored) {
            }
        }
    }

    public static final class SpecItem {
        public final String label;
        public final String value;

        public SpecItem(String label, String value) {
            this.label = label == null ? "" : label.trim();
            this.value = value == null ? "" : value.trim();
        }
    }

    public static void addIfPresent(List<SpecItem> out, String label, String value) {
        if (out == null || label == null || label.trim().isEmpty()) return;
        if (value == null || value.trim().isEmpty()) return;
        out.add(new SpecItem(label, value));
    }

    public static ImageButton createButton(Context context, String title, Supplier<List<SpecItem>> specsSupplier) {
        return createButton(context, title, 40, specsSupplier);
    }

    public static ImageButton createButton(Context context, String title, int sizeDp,
                                           Supplier<List<SpecItem>> specsSupplier) {
        ImageButton button = new ImageButton(context);
        button.setImageResource(R.drawable.ic_mdd_info);
        button.setImageTintList(ColorStateList.valueOf(ThemeTokens.textSecondary(context)));
        int pad = ThemeTokens.dp(context, Math.max(6, (sizeDp - 20) / 2));
        button.setPadding(pad, pad, pad, pad);
        button.setMinimumWidth(ThemeTokens.dp(context, sizeDp));
        button.setMinimumHeight(ThemeTokens.dp(context, sizeDp));
        String desc = title == null || title.trim().isEmpty()
            ? context.getString(R.string.info_details_desc)
            : title;
        button.setContentDescription(desc);
        button.setTooltipText(desc);
        android.util.TypedValue value = new android.util.TypedValue();
        context.getTheme().resolveAttribute(android.R.attr.selectableItemBackgroundBorderless, value, true);
        button.setBackgroundResource(value.resourceId);
        button.setOnClickListener(v -> {
            List<SpecItem> items = specsSupplier == null ? null : specsSupplier.get();
            showPopover(context, v, desc, items);
        });
        return button;
    }

    public static void showPopover(Context context, View anchor, String title, List<SpecItem> items) {
        if (context == null) return;
        dismissActivePopover();
        LinearLayout panel = buildPanelContent(context, title, items);

        if (anchor == null || !anchor.isAttachedToWindow()) {
            new AlertDialog.Builder(context)
                .setTitle(title)
                .setView(wrapScroll(context, panel, ThemeTokens.dp(context, 360)))
                .setPositiveButton(R.string.close, null)
                .show();
            return;
        }

        int screenW = context.getResources().getDisplayMetrics().widthPixels;
        int maxW = Math.min(ThemeTokens.dp(context, 320), Math.max(ThemeTokens.dp(context, 220), screenW - ThemeTokens.dp(context, 24)));
        int maxHeightPx = Math.min(ThemeTokens.dp(context, 360), context.getResources().getDisplayMetrics().heightPixels / 2);

        GradientDrawable cardBg = ThemeTokens.rounded(context, ThemeTokens.bgCard(context), ThemeTokens.strokeCard(context), 14, 1);
        LinearLayout container = new LinearLayout(context);
        container.setOrientation(LinearLayout.VERTICAL);
        container.setBackground(cardBg);
        container.setElevation(ThemeTokens.dp(context, 8));
        container.setPadding(ThemeTokens.dp(context, 14), ThemeTokens.dp(context, 12),
            ThemeTokens.dp(context, 14), ThemeTokens.dp(context, 12));

        LinearLayout hdr = new LinearLayout(context);
        hdr.setOrientation(LinearLayout.HORIZONTAL);
        hdr.setGravity(Gravity.CENTER_VERTICAL);
        TextView titleTv = ThemeTokens.text(context, title == null ? context.getString(R.string.details) : title, 14f);
        titleTv.setTypeface(null, Typeface.BOLD);
        titleTv.setSingleLine(true);
        titleTv.setEllipsize(TextUtils.TruncateAt.END);
        hdr.addView(titleTv, new LinearLayout.LayoutParams(0, -2, 1f));
        container.addView(hdr);

        View divider = new View(context);
        divider.setBackgroundColor(ThemeTokens.divider(context));
        LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(-1, Math.max(1, ThemeTokens.dp(context, 1)));
        dlp.topMargin = ThemeTokens.dp(context, 6);
        dlp.bottomMargin = ThemeTokens.dp(context, 8);
        container.addView(divider, dlp);

        ScrollView scroll = wrapScroll(context, panel, maxHeightPx);
        container.addView(scroll, new LinearLayout.LayoutParams(-1, -2));

        PopupWindow popup = new PopupWindow(container, maxW, ViewGroup.LayoutParams.WRAP_CONTENT, true);
        popup.setOutsideTouchable(true);
        popup.setElevation(ThemeTokens.dp(context, 8));
        popup.setBackgroundDrawable(new GradientDrawable());

        popup.setOnDismissListener(() -> {
            java.lang.ref.WeakReference<PopupWindow> ref = activePopupRef;
            if (ref != null && ref.get() == popup) {
                activePopupRef = null;
            }
        });

        try {
            popup.showAsDropDown(anchor, 0, ThemeTokens.dp(context, 4), Gravity.END);
            activePopupRef = new java.lang.ref.WeakReference<>(popup);
        } catch (RuntimeException ex) {
            new AlertDialog.Builder(context)
                .setTitle(title)
                .setView(wrapScroll(context, buildPanelContent(context, title, items), ThemeTokens.dp(context, 360)))
                .setPositiveButton(R.string.close, null)
                .show();
        }
    }

    private static ScrollView wrapScroll(Context context, View child, int maxHeightPx) {
        ScrollView scroll = new ScrollView(context) {
            @Override
            protected void onMeasure(int widthMeasureSpec, int heightMeasureSpec) {
                int mode = MeasureSpec.getMode(heightMeasureSpec);
                int size = MeasureSpec.getSize(heightMeasureSpec);
                int bound = (mode == MeasureSpec.UNSPECIFIED) ? maxHeightPx : Math.min(size, maxHeightPx);
                int clamped = MeasureSpec.makeMeasureSpec(bound, MeasureSpec.AT_MOST);
                super.onMeasure(widthMeasureSpec, clamped);
            }
        };
        scroll.addView(child, new ViewGroup.LayoutParams(-1, -2));
        return scroll;
    }

    private static LinearLayout buildPanelContent(Context context, String title, List<SpecItem> items) {
        LinearLayout list = new LinearLayout(context);
        list.setOrientation(LinearLayout.VERTICAL);
        list.setPadding(ThemeTokens.dp(context, 2), ThemeTokens.dp(context, 2),
            ThemeTokens.dp(context, 2), ThemeTokens.dp(context, 2));

        boolean any = false;
        if (items != null) {
            for (SpecItem item : items) {
                if (item == null || item.value.isEmpty()) continue;
                any = true;
                LinearLayout row = new LinearLayout(context);
                row.setOrientation(LinearLayout.VERTICAL);
                row.setPadding(0, ThemeTokens.dp(context, 3), 0, ThemeTokens.dp(context, 5));

                TextView lbl = ThemeTokens.text(context, item.label, 11f);
                lbl.setTextColor(ThemeTokens.textSecondary(context));
                row.addView(lbl);

                TextView val = ThemeTokens.text(context, item.value, 12.5f);
                val.setTypeface(Typeface.MONOSPACE);
                val.setTextColor(ThemeTokens.textPrimary(context));
                val.setTextIsSelectable(true);
                val.setSingleLine(false);
                row.addView(val);
                list.addView(row);
            }
        }
        if (!any) {
            TextView empty = ThemeTokens.text(context, context.getString(R.string.info_no_details), 12.5f);
            empty.setTextColor(ThemeTokens.textSecondary(context));
            list.addView(empty);
        }
        return list;
    }

    /** Shared key-value extraction for a remote or local SIM line object. */
    public static List<SpecItem> lineSpecs(Context c, JSONObject line) {
        List<SpecItem> out = new ArrayList<>();
        if (c == null || line == null) return out;
        addIfPresent(out, c.getString(R.string.info_line_id), line.optString("id"));
        String iccid = line.optString("card_id").trim();
        if (iccid.isEmpty()) iccid = line.optString("iccid").trim();
        addIfPresent(out, c.getString(R.string.info_iccid), iccid);

        String host = line.optString("host_label").trim();
        String hostAgentId = line.optString("host_agent_id").trim();
        if (!host.isEmpty() && !hostAgentId.isEmpty() && !host.equals(hostAgentId)) {
            addIfPresent(out, c.getString(R.string.info_host_agent), host + " (" + hostAgentId + ")");
        } else {
            addIfPresent(out, c.getString(R.string.info_host_agent), !host.isEmpty() ? host : hostAgentId);
        }

        addIfPresent(out, c.getString(R.string.info_execution_mode), line.optString("execution_mode"));
        addIfPresent(out, c.getString(R.string.info_provider), line.optString("provider_kind"));
        addIfPresent(out, c.getString(R.string.info_proxy_egress), line.optString("proxy_label"));

        JSONObject sim = line.optJSONObject("sim");
        String mcc = line.optString("mcc_mnc").trim();
        if (mcc.isEmpty()) mcc = line.optString("mcc").trim();
        if (mcc.isEmpty() && sim != null) {
            mcc = sim.optString("mcc_mnc").trim();
            if (mcc.isEmpty()) mcc = sim.optString("mcc").trim();
        }
        addIfPresent(out, c.getString(R.string.info_mcc_mnc), mcc);
        addIfPresent(out, c.getString(R.string.info_blocking_reason), line.optString("blocking_reason"));
        String prevAgent = line.optString("previous_agent_id").trim();
        if (!prevAgent.isEmpty()) {
            addIfPresent(out, c.getString(R.string.info_migrated_from), prevAgent);
        }
        String country = CountryDialHelper.resolveLineHomeCountry(line);
        if (!country.isEmpty()) {
            addIfPresent(out, c.getString(R.string.info_sim_country), CountryDialHelper.countryDisplayLabel(c, country));
        }
        if (out.isEmpty()) {
            addIfPresent(out, c.getString(R.string.info_line_id), UiLabels.readableLineSummary(c, line));
        }
        return out;
    }
}
