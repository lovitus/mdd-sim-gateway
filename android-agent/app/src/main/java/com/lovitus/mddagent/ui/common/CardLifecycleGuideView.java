package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.view.Gravity;
import android.view.View;
import android.widget.LinearLayout;
import android.widget.TextView;

import com.google.android.material.button.MaterialButton;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import java.util.ArrayList;
import java.util.List;
import java.util.Locale;
import java.util.function.Consumer;

/**
 * Portrait-first Material 3 guided SIM/card lifecycle stepper & diagnosis card
 * designed for 360dp+ phones in Light and Dark themes. Supports flicker-free
 * in-place {@link #bind} updates without disrupting sibling input focus.
 */
public final class CardLifecycleGuideView extends LinearLayout {
    private final StatusBadgeView pillBadge;
    private final TextView titleView;
    private final LinearLayout progressTrack;
    private final LinearLayout stepsContainer;
    private final TextView headlineView;
    private final TextView sublineView;

    private final LinearLayout diagnosisCard;
    private final TextView diagnosisLayerView;
    private final TextView diagnosisDetailView;
    private final TextView diagnosisSuggestionView;

    private final LinearLayout actionsBox;
    private final MaterialButton primaryBtn;
    private final MaterialButton secondaryBtn;

    private final List<View> progressSegments = new ArrayList<>();
    private final List<StepRowViews> stepRows = new ArrayList<>();
    private boolean compactMode;

    private static final class StepRowViews {
        final LinearLayout row;
        final View dot;
        final TextView label;
        final TextView caption;

        StepRowViews(LinearLayout row, View dot, TextView label, TextView caption) {
            this.row = row;
            this.dot = dot;
            this.label = label;
            this.caption = caption;
        }
    }

    public CardLifecycleGuideView(Context context) {
        this(context, false);
    }

    public CardLifecycleGuideView(Context context, boolean compact) {
        super(context);
        this.compactMode = compact;
        setOrientation(VERTICAL);
        setPadding(ThemeTokens.dp(context, 12), ThemeTokens.dp(context, 10),
            ThemeTokens.dp(context, 12), ThemeTokens.dp(context, 10));
        setBackground(ThemeTokens.rounded(context, ThemeTokens.bgElevated(context), ThemeTokens.strokeCard(context), 14, 1));

        // Header: pill + wrapping title
        LinearLayout header = ThemeTokens.horizontalRow(context, 0, 6);
        pillBadge = new StatusBadgeView(context);
        header.addView(pillBadge, new LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT));

        titleView = ThemeTokens.text(context, "", 13f);
        titleView.setTypeface(null, Typeface.BOLD);
        titleView.setSingleLine(false);
        titleView.setMaxLines(2);
        LayoutParams tlp = new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f);
        tlp.setMarginStart(ThemeTokens.dp(context, 8));
        header.addView(titleView, tlp);
        addView(header);

        // Segmented horizontal progress track
        progressTrack = new LinearLayout(context);
        progressTrack.setOrientation(HORIZONTAL);
        LayoutParams ptlp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        ptlp.bottomMargin = ThemeTokens.dp(context, 8);
        addView(progressTrack, ptlp);

        // Vertical step checklist (fits 360dp portrait cleanly with zero clipping)
        stepsContainer = new LinearLayout(context);
        stepsContainer.setOrientation(VERTICAL);
        LayoutParams sclp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        sclp.bottomMargin = ThemeTokens.dp(context, 6);
        addView(stepsContainer, sclp);

        // Headline & subline
        headlineView = ThemeTokens.text(context, "", 13f);
        headlineView.setTypeface(null, Typeface.BOLD);
        headlineView.setSingleLine(false);
        addView(headlineView);

        sublineView = ThemeTokens.text(context, "", 11.5f);
        sublineView.setTypeface(Typeface.MONOSPACE);
        sublineView.setTextColor(ThemeTokens.textSecondary(context));
        sublineView.setSingleLine(false);
        addView(sublineView);

        // Tonal failure-layer diagnosis card
        diagnosisCard = new LinearLayout(context);
        diagnosisCard.setOrientation(VERTICAL);
        diagnosisCard.setPadding(ThemeTokens.dp(context, 10), ThemeTokens.dp(context, 8),
            ThemeTokens.dp(context, 10), ThemeTokens.dp(context, 8));
        LayoutParams dclp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        dclp.topMargin = ThemeTokens.dp(context, 6);
        diagnosisCard.setVisibility(GONE);

        diagnosisLayerView = ThemeTokens.text(context, "", 12f);
        diagnosisLayerView.setTypeface(null, Typeface.BOLD);
        diagnosisLayerView.setSingleLine(false);
        diagnosisCard.addView(diagnosisLayerView);

        diagnosisDetailView = ThemeTokens.text(context, "", 11.5f);
        diagnosisDetailView.setSingleLine(false);
        diagnosisCard.addView(diagnosisDetailView);

        diagnosisSuggestionView = ThemeTokens.text(context, "", 11.5f);
        diagnosisSuggestionView.setTextColor(ThemeTokens.textSecondary(context));
        diagnosisSuggestionView.setSingleLine(false);
        diagnosisCard.addView(diagnosisSuggestionView);
        addView(diagnosisCard, dclp);

        // Full-width stacked actions (>=48dp touch targets)
        actionsBox = new LinearLayout(context);
        actionsBox.setOrientation(VERTICAL);
        LayoutParams ablp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        ablp.topMargin = ThemeTokens.dp(context, 8);

        primaryBtn = ThemeTokens.primaryButton(context, "", 0);
        primaryBtn.setSingleLine(false);
        primaryBtn.setMaxLines(2);
        primaryBtn.setVisibility(GONE);
        actionsBox.addView(primaryBtn, new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT));

        secondaryBtn = ThemeTokens.outlinedButton(context, "");
        secondaryBtn.setSingleLine(false);
        secondaryBtn.setMaxLines(2);
        secondaryBtn.setVisibility(GONE);
        LayoutParams sblp = new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT);
        sblp.topMargin = ThemeTokens.dp(context, 6);
        actionsBox.addView(secondaryBtn, sblp);

        actionsBox.setVisibility(GONE);
        addView(actionsBox, ablp);
    }

    public void bind(CardLifecycleGuide.GuideModel model, Consumer<CardLifecycleGuide.ActionId> onAction) {
        if (model == null) {
            setVisibility(GONE);
            return;
        }
        setVisibility(VISIBLE);
        Context c = getContext();

        // Card border & surface tint by overall tone
        int bg = ThemeTokens.bgElevated(c);
        int stroke = ThemeTokens.strokeCard(c);
        switch (model.tone) {
            case OK:
                stroke = ThemeTokens.tonalTealStroke(c);
                break;
            case WARN:
                stroke = ThemeTokens.warningStroke(c);
                break;
            case ERR:
                stroke = ThemeTokens.errorStroke(c);
                break;
            case BUSY:
            case INFO:
                stroke = ThemeTokens.tonalSlateStroke(c);
                break;
            default:
                break;
        }
        setBackground(ThemeTokens.rounded(c, bg, stroke, 14, 1));

        pillBadge.setBadge(model.pillLabel, toBadgeTone(model.tone));
        if (compactMode) {
            titleView.setVisibility(GONE);
        } else {
            titleView.setVisibility(VISIBLE);
            titleView.setText(model.title);
        }

        // Rebuild segment count only when step count changes (5 for local vs 3 for shared)
        List<CardLifecycleGuide.Step> steps = model.steps;
        ensureStepViews(c, steps.size());
        for (int i = 0; i < steps.size(); i++) {
            CardLifecycleGuide.Step step = steps.get(i);
            int color = stepColor(c, step.status);

            GradientDrawable segBg = new GradientDrawable();
            segBg.setCornerRadius(ThemeTokens.dp(c, 3));
            segBg.setColor(step.status == CardLifecycleGuide.StepStatus.PENDING ? ThemeTokens.divider(c) : color);
            progressSegments.get(i).setBackground(segBg);

            StepRowViews row = stepRows.get(i);
            if (compactMode) {
                // In compact Home mode, keep only the active/warn/err step visible (or hide all when OK)
                boolean show = step.status == CardLifecycleGuide.StepStatus.ACTIVE
                    || step.status == CardLifecycleGuide.StepStatus.WARN
                    || step.status == CardLifecycleGuide.StepStatus.ERR;
                row.row.setVisibility(show ? VISIBLE : GONE);
            } else {
                row.row.setVisibility(VISIBLE);
            }
            GradientDrawable dotBg = new GradientDrawable();
            dotBg.setShape(GradientDrawable.OVAL);
            dotBg.setColor(color);
            row.dot.setBackground(dotBg);
            row.label.setText(step.label);
            row.label.setTextColor(step.status == CardLifecycleGuide.StepStatus.PENDING
                ? ThemeTokens.textSecondary(c) : ThemeTokens.textPrimary(c));
            row.caption.setText(step.caption);
            row.caption.setTextColor(step.status == CardLifecycleGuide.StepStatus.DONE
                ? ThemeTokens.ok(c)
                : step.status == CardLifecycleGuide.StepStatus.ERR
                    ? ThemeTokens.error(c)
                    : step.status == CardLifecycleGuide.StepStatus.WARN
                        ? ThemeTokens.warning(c)
                        : step.status == CardLifecycleGuide.StepStatus.ACTIVE
                            ? ThemeTokens.primary(c)
                            : ThemeTokens.textSecondary(c));
        }

        headlineView.setText(model.headline);
        headlineView.setVisibility(model.headline == null || model.headline.isEmpty() ? GONE : VISIBLE);

        if (compactMode || model.subline == null || model.subline.isEmpty()) {
            sublineView.setVisibility(GONE);
        } else {
            sublineView.setText(model.subline);
            sublineView.setVisibility(VISIBLE);
        }

        if (!compactMode && model.diagnosis != null) {
            boolean isErr = model.diagnosis.tone == CardLifecycleGuide.Tone.ERR;
            diagnosisCard.setBackground(ThemeTokens.rounded(c,
                isErr ? ThemeTokens.errorBg(c) : ThemeTokens.warningBg(c),
                isErr ? ThemeTokens.errorStroke(c) : ThemeTokens.warningStroke(c), 10, 1));
            diagnosisLayerView.setText(model.diagnosis.layerLabel);
            diagnosisLayerView.setTextColor(isErr ? ThemeTokens.error(c) : ThemeTokens.warning(c));
            diagnosisDetailView.setText(model.diagnosis.detail);
            diagnosisDetailView.setTextColor(ThemeTokens.textPrimary(c));
            diagnosisSuggestionView.setText(model.diagnosis.suggestion);
            diagnosisSuggestionView.setVisibility(
                model.diagnosis.suggestion == null || model.diagnosis.suggestion.isEmpty() ? GONE : VISIBLE);
            diagnosisCard.setVisibility(VISIBLE);
        } else {
            diagnosisCard.setVisibility(GONE);
        }

        if (compactMode || onAction == null || (model.primaryAction == null && model.secondaryAction == null)) {
            actionsBox.setVisibility(GONE);
        } else {
            actionsBox.setVisibility(VISIBLE);
            if (model.primaryAction != null) {
                primaryBtn.setText(model.primaryAction.label);
                primaryBtn.setOnClickListener(v -> onAction.accept(model.primaryAction.id));
                primaryBtn.setVisibility(VISIBLE);
            } else {
                primaryBtn.setVisibility(GONE);
            }
            if (model.secondaryAction != null) {
                secondaryBtn.setText(model.secondaryAction.label);
                secondaryBtn.setOnClickListener(v -> onAction.accept(model.secondaryAction.id));
                secondaryBtn.setVisibility(VISIBLE);
            } else {
                secondaryBtn.setVisibility(GONE);
            }
        }
    }

    private void ensureStepViews(Context c, int count) {
        if (progressSegments.size() == count && stepRows.size() == count) return;
        progressTrack.removeAllViews();
        progressSegments.clear();
        stepsContainer.removeAllViews();
        stepRows.clear();

        int segH = ThemeTokens.dp(c, 6);
        int segGap = ThemeTokens.dp(c, 4);
        int dotSize = ThemeTokens.dp(c, 8);
        for (int i = 0; i < count; i++) {
            View seg = new View(c);
            LayoutParams slp = new LayoutParams(0, segH, 1f);
            if (i > 0) slp.setMarginStart(segGap);
            progressTrack.addView(seg, slp);
            progressSegments.add(seg);

            LinearLayout row = new LinearLayout(c);
            row.setOrientation(HORIZONTAL);
            row.setGravity(Gravity.CENTER_VERTICAL);
            row.setPadding(0, ThemeTokens.dp(c, 3), 0, ThemeTokens.dp(c, 3));

            View dot = new View(c);
            LayoutParams dlp = new LayoutParams(dotSize, dotSize);
            dlp.setMarginEnd(ThemeTokens.dp(c, 8));
            row.addView(dot, dlp);

            TextView label = ThemeTokens.text(contextOf(c), "", 12f);
            label.setTypeface(null, Typeface.BOLD);
            label.setSingleLine(false);
            label.setPadding(0, 0, ThemeTokens.dp(c, 8), 0);
            row.addView(label, new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f));

            TextView caption = ThemeTokens.text(contextOf(c), "", 11.5f);
            caption.setTypeface(Typeface.MONOSPACE);
            caption.setGravity(Gravity.END);
            caption.setSingleLine(false);
            caption.setPadding(0, 0, 0, 0);
            row.addView(caption, new LayoutParams(0, LayoutParams.WRAP_CONTENT, 1.15f));

            stepsContainer.addView(row, new LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT));
            stepRows.add(new StepRowViews(row, dot, label, caption));
        }
    }

    public static boolean isZh(Context context) {
        if (context != null) {
            try {
                Locale loc = context.getResources().getConfiguration().getLocales().get(0);
                if (loc != null) {
                    return "zh".equalsIgnoreCase(loc.getLanguage());
                }
            } catch (RuntimeException ignored) {
            }
        }
        return CardLifecycleGuide.isZhLocale();
    }

    public static CardLifecycleGuide.Input buildInput(
            AppBridge bridge,
            String readerKey,
            String readerLabel,
            UsbReaderArbiter.ReaderSnapshot snap,
            boolean hasPerm) {
        CardLifecycleGuide.Input in = new CardLifecycleGuide.Input();
        in.readerKey = readerKey == null ? "" : readerKey;
        in.readerLabel = readerLabel == null ? "" : readerLabel;
        in.readerSnapshot = snap;
        in.hasPermission = hasPerm;
        LocalVowifiController lv = bridge == null ? null : bridge.localVowifi();
        if (lv != null) {
            in.observedSim = lv.simForReader(in.readerKey);
            in.vowifiState = lv.state();
            in.autoRegisterOnLocal = lv.getOverrides().autoRegisterOnLocal;
            if (lv.proxyPool() != null) {
                in.proxyPoolSnapshot = lv.proxyPool().snapshot();
            }
        }
        if (bridge != null) {
            in.loggedIn = bridge.isLoggedIn();
            in.available = bridge.isAvailable();
            in.sharing = bridge.isSharing();
            in.readerLinkOnline = bridge.service() != null && bridge.service().isReaderLinkOnline();
            if (bridge.service() != null && snap != null && snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED) {
                in.sharedCardId = bridge.service().sharedCardIdForReader(in.readerKey);
            }
            in.coreLines = bridge.linesArray();
            in.snapshotIncomplete = bridge.snapshotJson().optBoolean("incomplete", false);
        }
        in.nowMs = System.currentTimeMillis();
        return in;
    }

    private static Context contextOf(Context c) {
        return c;
    }

    private static StatusBadgeView.Tone toBadgeTone(CardLifecycleGuide.Tone tone) {
        switch (tone) {
            case OK: return StatusBadgeView.Tone.OK;
            case WARN: return StatusBadgeView.Tone.WARNING;
            case ERR: return StatusBadgeView.Tone.ERROR;
            case BUSY:
            case INFO: return StatusBadgeView.Tone.INFO;
            default: return StatusBadgeView.Tone.NEUTRAL;
        }
    }

    private static int stepColor(Context c, CardLifecycleGuide.StepStatus status) {
        switch (status) {
            case DONE: return ThemeTokens.ok(c);
            case ACTIVE: return ThemeTokens.primary(c);
            case WARN: return ThemeTokens.warning(c);
            case ERR: return ThemeTokens.error(c);
            case PENDING:
            default: return ThemeTokens.neutral(c);
        }
    }
}
