package com.lovitus.mddagent;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.view.accessibility.AccessibilityNodeInfo;
import android.widget.Checkable;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.RadioButton;
import android.widget.TextView;
import com.google.android.material.button.MaterialButton;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import org.json.JSONObject;

/** Cohesive Material 3 surfaces, pills, bubbles, and rich checkable SIM rows. */
final class UiKit {
    static final int BG_PAGE = 0xfff2f5f8;
    static final int BG_CARD = 0xffffffff;
    static final int STROKE_CARD = 0xffdbe3e8;
    static final int BG_TONAL_TEAL = 0xffe8f4f2;
    static final int STROKE_TONAL_TEAL = 0xffb8ddd7;
    static final int BG_TONAL_SLATE = 0xffedf2f6;
    static final int STROKE_TONAL_SLATE = 0xffd0dce5;
    static final int BG_WARNING = 0xfffff8ea;
    static final int STROKE_WARNING = 0xfff0cf8e;
    static final int BG_ERROR = 0xfffceeee;
    static final int STROKE_ERROR = 0xfff2b8b5;
    static final int TEXT_PRIMARY = 0xff152232;
    static final int TEXT_SECONDARY = 0xff4b5c68;

    private UiKit(){}

    static int dp(Context context,float value){
        return Math.round(value*context.getResources().getDisplayMetrics().density);
    }

    static GradientDrawable rounded(Context context,int fill,int stroke,float radiusDp,float strokeDp){
        GradientDrawable d=new GradientDrawable();
        d.setCornerRadius(dp(context,radiusDp));
        d.setColor(fill);
        if(strokeDp>0)d.setStroke(Math.max(1,dp(context,strokeDp)),stroke);
        return d;
    }

    static GradientDrawable chatBubble(Context context,boolean outbound,boolean failed){
        GradientDrawable d=new GradientDrawable();
        float r=dp(context,16),sharp=dp(context,4);
        d.setCornerRadii(outbound
            ?new float[]{r,r,sharp,sharp,r,r,r,r}
            :new float[]{sharp,sharp,r,r,r,r,r,r});
        if(failed){
            d.setColor(BG_ERROR);
            d.setStroke(Math.max(1,dp(context,1)),STROKE_ERROR);
        }else if(outbound){
            d.setColor(0xffe1f2ef);
            d.setStroke(Math.max(1,dp(context,1)),0xffb5dbd5);
        }else{
            d.setColor(BG_CARD);
            d.setStroke(Math.max(1,dp(context,1)),0xffd6e0e6);
        }
        return d;
    }

    static LinearLayout card(Context context,int fill,int stroke,int padH,int padV,int bottomMarginDp){
        LinearLayout box=new LinearLayout(context);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setBackground(rounded(context,fill,stroke,16,1));
        box.setPadding(dp(context,padH),dp(context,padV),dp(context,padH),dp(context,padV));
        LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT,LinearLayout.LayoutParams.WRAP_CONTENT);
        lp.bottomMargin=dp(context,bottomMarginDp);
        box.setLayoutParams(lp);
        return box;
    }

    static LinearLayout surfaceCard(Context context){
        return card(context,BG_CARD,STROKE_CARD,14,12,10);
    }

    static LinearLayout horizontalRow(Context context,int topMarginDp,int bottomMarginDp){
        LinearLayout row=new LinearLayout(context);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);
        LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT,LinearLayout.LayoutParams.WRAP_CONTENT);
        lp.topMargin=dp(context,topMarginDp);
        lp.bottomMargin=dp(context,bottomMarginDp);
        row.setLayoutParams(lp);
        return row;
    }

    static void addWeighted(LinearLayout row,View child,int gapStartDp){
        LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(0,LinearLayout.LayoutParams.WRAP_CONTENT,1f);
        if(gapStartDp>0)lp.setMarginStart(dp(row.getContext(),gapStartDp));
        row.addView(child,lp);
    }

    static void styleStatusPill(Context context,TextView view,int textColor){
        int alphaBg=(textColor&0x00ffffff)|0x1c000000;
        int alphaStroke=(textColor&0x00ffffff)|0x44000000;
        view.setTextColor(textColor);
        view.setBackground(rounded(context,alphaBg,alphaStroke,999,1));
        view.setPadding(dp(context,10),dp(context,4),dp(context,10),dp(context,4));
    }

    static MaterialButton chip(Context context,int iconRes,String text,int fg,int bg,int stroke,Runnable action){
        MaterialButton b=new MaterialButton(context);
        b.setText(text);
        b.setAllCaps(false);
        b.setTextSize(11.5f);
        b.setMinHeight(dp(context,48));
        b.setMinimumHeight(dp(context,48));
        b.setMinimumWidth(dp(context,48));
        b.setMinWidth(dp(context,48));
        b.setInsetTop(dp(context,6));
        b.setInsetBottom(dp(context,6));
        b.setPadding(dp(context,8),dp(context,2),dp(context,8),dp(context,2));
        b.setCornerRadius(dp(context,999));
        b.setElevation(0);
        b.setStateListAnimator(null);
        b.setSingleLine(true);
        b.setEllipsize(TextUtils.TruncateAt.END);
        b.setBackgroundTintList(ColorStateList.valueOf(bg));
        b.setStrokeWidth(Math.max(1,dp(context,1)));
        b.setStrokeColor(ColorStateList.valueOf(stroke));
        b.setTextColor(fg);
        if(iconRes!=0){
            b.setIconResource(iconRes);
            b.setIconSize(dp(context,14));
            b.setIconPadding(dp(context,3));
            b.setIconTint(ColorStateList.valueOf(fg));
            b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        }
        b.setOnClickListener(v->action.run());
        return b;
    }

    /** Spinner subclass that preserves full Spinner test/API compatibility while opening a rich Material 3 Bottom Sheet picker. */
    static final class RichLineSpinner extends androidx.appcompat.widget.AppCompatSpinner {
        Runnable openSheet;
        RichLineSpinner(Context context){
            super(context);
            setBackground(ThemeTokens.rounded(context,ThemeTokens.bgCard(context),
                ThemeTokens.isDark(context)?ThemeTokens.strokeCard(context):0xffbfd0d8,14,1));
            setPadding(dp(context,2),dp(context,2),dp(context,2),dp(context,2));
        }
        @Override public boolean performClick(){
            if(openSheet!=null){
                openSheet.run();
                return true;
            }
            return super.performClick();
        }
    }

    /** Checkable 2-line rich SIM row for reply line picker (preserves ListView CHOICE_MODE_SINGLE accessibility & row indices). */
    static final class ReplyLineRowView extends LinearLayout implements Checkable {
        private boolean checked;
        private String accessibleSummary="";
        private final ImageView simIcon;
        private final TextView name,phone,provenBadge,readinessPill,iccid,routes;
        private final RadioButton radio;

        ReplyLineRowView(Context context){
            super(context);
            setOrientation(HORIZONTAL);
            setGravity(Gravity.CENTER_VERTICAL);
            setPadding(dp(context,8),dp(context,8),dp(context,8),dp(context,8));

            simIcon=new ImageView(context);
            simIcon.setImageResource(R.drawable.ic_mdd_sim_card);
            simIcon.setPadding(dp(context,4),dp(context,4),dp(context,4),dp(context,4));
            LayoutParams iconLp=new LayoutParams(dp(context,24),dp(context,24));
            iconLp.setMarginEnd(dp(context,7));
            addView(simIcon,iconLp);

            LinearLayout stack=new LinearLayout(context);
            stack.setOrientation(VERTICAL);
            addView(stack,new LayoutParams(0,LayoutParams.WRAP_CONTENT,1f));

            LinearLayout row1=new LinearLayout(context);
            row1.setOrientation(HORIZONTAL);
            row1.setGravity(Gravity.CENTER_VERTICAL);
            name=new TextView(context);
            name.setTextSize(13f);
            name.setTypeface(null,Typeface.BOLD);
            name.setTextColor(ThemeTokens.textPrimary(context));
            name.setSingleLine(true);
            name.setEllipsize(TextUtils.TruncateAt.END);
            name.setMaxWidth(dp(context,98));
            row1.addView(name,new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT));

            phone=new TextView(context);
            phone.setTextSize(12f);
            phone.setTextColor(ThemeTokens.isDark(context)?0xffa4d4cf:0xff244558);
            phone.setSingleLine(true);
            phone.setEllipsize(TextUtils.TruncateAt.MIDDLE);
            LayoutParams phoneLp=new LayoutParams(0,LayoutParams.WRAP_CONTENT,1f);
            phoneLp.setMarginStart(dp(context,5));
            row1.addView(phone,phoneLp);

            provenBadge=new TextView(context);
            provenBadge.setTextSize(10f);
            provenBadge.setTypeface(null,Typeface.BOLD);
            provenBadge.setTextColor(ThemeTokens.ok(context));
            provenBadge.setBackground(rounded(context,ThemeTokens.tonalTealBg(context),ThemeTokens.tonalTealStroke(context),999,1));
            provenBadge.setPadding(dp(context,5),dp(context,1),dp(context,5),dp(context,1));
            provenBadge.setVisibility(View.GONE);
            LayoutParams provenLp=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
            provenLp.setMarginStart(dp(context,4));
            row1.addView(provenBadge,provenLp);

            readinessPill=new TextView(context);
            readinessPill.setTextSize(10.5f);
            readinessPill.setTypeface(null,Typeface.BOLD);
            readinessPill.setSingleLine(true);
            readinessPill.setPadding(dp(context,6),dp(context,1),dp(context,6),dp(context,1));
            LayoutParams pillLp=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
            pillLp.setMarginStart(dp(context,4));
            row1.addView(readinessPill,pillLp);
            stack.addView(row1,new LayoutParams(LayoutParams.MATCH_PARENT,LayoutParams.WRAP_CONTENT));

            LinearLayout row2=new LinearLayout(context);
            row2.setOrientation(HORIZONTAL);
            row2.setGravity(Gravity.CENTER_VERTICAL);
            LayoutParams row2Lp=new LayoutParams(LayoutParams.MATCH_PARENT,LayoutParams.WRAP_CONTENT);
            row2Lp.topMargin=dp(context,3);
            iccid=new TextView(context);
            iccid.setTextSize(11f);
            iccid.setTypeface(Typeface.MONOSPACE);
            iccid.setTextColor(ThemeTokens.textSecondary(context));
            iccid.setSingleLine(true);
            LayoutParams iccidLp=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
            iccidLp.setMarginEnd(dp(context,6));
            row2.addView(iccid,iccidLp);

            routes=new TextView(context);
            routes.setTextSize(11f);
            routes.setTextColor(ThemeTokens.textSecondary(context));
            routes.setSingleLine(true);
            routes.setEllipsize(TextUtils.TruncateAt.END);
            row2.addView(routes,new LayoutParams(0,LayoutParams.WRAP_CONTENT,1f));
            stack.addView(row2,row2Lp);

            radio=new RadioButton(context);
            radio.setClickable(false);
            radio.setFocusable(false);
            radio.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO);
            radio.setButtonTintList(ColorStateList.valueOf(ThemeTokens.ok(context)));
            LayoutParams radioLp=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
            radioLp.setMarginStart(dp(context,4));
            addView(radio,radioLp);
            applyBackground();
        }

        void bind(JSONObject line,String preferredMode,boolean online,boolean provenOriginal){
            Context ctx=getContext();
            String rawName=line.optString("name",line.optString("id"));
            if(rawName.isEmpty())rawName=line.optString("id");
            String num=line.optString("number").trim();
            String card=line.optString("card_id").trim();
            name.setText(rawName);
            phone.setText(num.isEmpty()?ctx.getString(R.string.number_unavailable):num);
            phone.setTextColor(ThemeTokens.isDark(ctx)
                ?(num.isEmpty()?ThemeTokens.neutral(ctx):0xffa4d4cf)
                :(num.isEmpty()?0xff7b8a94:0xff244558));
            provenBadge.setText(R.string.reply_original_badge);
            provenBadge.setVisibility(provenOriginal?View.VISIBLE:View.GONE);

            int modeState=UiLabels.routeState(line,preferredMode,true,online);
            readinessPill.setText(modeState);
            int modeFg=ThemeTokens.routeFg(ctx,modeState,UiLabels.routeColor(modeState));
            int modeBg=ThemeTokens.routeBg(ctx,modeState,UiLabels.routePillBg(modeState));
            int modeStroke=ThemeTokens.routeStroke(ctx,modeState,UiLabels.routePillStroke(modeState));
            readinessPill.setTextColor(modeFg);
            readinessPill.setBackground(rounded(ctx,modeBg,modeStroke,999,1));

            simIcon.setBackground(rounded(ctx,modeBg,modeStroke,9,1));
            simIcon.setImageTintList(ColorStateList.valueOf(modeFg));

            String midCard=card.isEmpty()?ctx.getString(R.string.iccid_missing):UiLabels.middleIccid(card);
            iccid.setText(midCard);
            int wifiState=UiLabels.routeState(line,"vowifi",true,online);
            int cellState=UiLabels.routeState(line,"cellular",true,online);
            String routeSummary="VoWiFi · "+ctx.getString(wifiState)+"  "+ctx.getString(R.string.cellular)+" · "+ctx.getString(cellState);
            routes.setText(routeSummary);
            accessibleSummary=rawName+" · "+(num.isEmpty()?ctx.getString(R.string.number_unavailable):num)+" · "+midCard+" · "+routeSummary;
        }

        private void applyBackground(){
            Context ctx=getContext();
            if(ThemeTokens.isDark(ctx)){
                setBackground(rounded(ctx,
                    checked?ThemeTokens.tonalTealBg(ctx):ThemeTokens.bgElevated(ctx),
                    checked?ThemeTokens.tonalTealStroke(ctx):ThemeTokens.strokeCard(ctx),12,1));
            }else{
                setBackground(rounded(ctx,checked?0xffe6f3f1:BG_CARD,checked?0xff8ac7be:0xffe4ecef,12,1));
            }
        }

        @Override public void setChecked(boolean value){
            if(checked==value)return;
            checked=value;
            radio.setChecked(value);
            applyBackground();
        }
        @Override public boolean isChecked(){return checked;}
        @Override public void toggle(){setChecked(!checked);}
        @Override public void onInitializeAccessibilityNodeInfo(AccessibilityNodeInfo info){
            super.onInitializeAccessibilityNodeInfo(info);
            info.setCheckable(true);
            info.setChecked(checked);
            if(!accessibleSummary.isEmpty())info.setText(accessibleSummary);
        }
    }
}
