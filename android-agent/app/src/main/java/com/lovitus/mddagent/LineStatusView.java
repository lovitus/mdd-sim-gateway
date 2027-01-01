package com.lovitus.mddagent;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.RadioButton;
import android.widget.TextView;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import org.json.JSONObject;

/** Rich 2-line SIM / line presentation with color-coded readiness pill and middle-ellipsized ICCID. */
public final class LineStatusView extends LinearLayout {
    private final ImageView icon,chevron;
    private final RadioButton radio;
    private final TextView name,phone,summary,hosted,iccid,wifi,cell;
    public LineStatusView(Context context){
        super(context);
        setOrientation(HORIZONTAL);
        setGravity(Gravity.CENTER_VERTICAL);
        setPadding(dp(8),dp(8),dp(8),dp(8));

        icon=new ImageView(context);
        icon.setImageResource(R.drawable.ic_mdd_sim_card);
        icon.setPadding(dp(5),dp(5),dp(5),dp(5));
        LayoutParams iconParams=new LayoutParams(dp(26),dp(26));
        iconParams.setMarginEnd(dp(8));
        addView(icon,iconParams);

        LinearLayout stack=new LinearLayout(context);
        stack.setOrientation(VERTICAL);
        addView(stack,new LayoutParams(0,LayoutParams.WRAP_CONTENT,1f));

        LinearLayout line1=new LinearLayout(context);
        line1.setOrientation(HORIZONTAL);
        line1.setGravity(Gravity.CENTER_VERTICAL);
        LinearLayout identity=new LinearLayout(context);
        identity.setOrientation(HORIZONTAL);
        identity.setGravity(Gravity.CENTER_VERTICAL);
        name=label(13.5f);
        name.setTypeface(null,Typeface.BOLD);
        name.setSingleLine(true);
        name.setMaxWidth(dp(110));
        identity.addView(name,new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT));
        phone=label(12.5f);
        phone.setTextColor(ThemeTokens.isDark(context)?0xffa4d4cf:0xff2b4c5f);
        phone.setSingleLine(true);
        phone.setEllipsize(TextUtils.TruncateAt.MIDDLE);
        LayoutParams phoneParams=new LayoutParams(0,LayoutParams.WRAP_CONTENT,1f);
        phoneParams.setMarginStart(dp(5));
        identity.addView(phone,phoneParams);
        line1.addView(identity,new LayoutParams(0,LayoutParams.WRAP_CONTENT,1f));

        summary=label(11f);
        summary.setId(R.id.line_availability_summary);
        summary.setTypeface(null,Typeface.BOLD);
        summary.setSingleLine(true);
        summary.setMaxWidth(dp(148));
        summary.setGravity(Gravity.CENTER);
        summary.setPadding(dp(7),dp(2),dp(7),dp(2));
        LayoutParams summaryParams=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
        summaryParams.setMarginStart(dp(5));
        line1.addView(summary,summaryParams);
        stack.addView(line1,new LayoutParams(LayoutParams.MATCH_PARENT,LayoutParams.WRAP_CONTENT));

        hosted=label(11f);
        hosted.setId(R.id.line_hosted_badge);
        hosted.setTypeface(null,Typeface.BOLD);
        hosted.setSingleLine(true);
        hosted.setTextColor(ThemeTokens.tonalTealText(context));
        hosted.setBackground(ThemeTokens.rounded(context,ThemeTokens.tonalTealBg(context),ThemeTokens.tonalTealStroke(context),999,1));
        hosted.setPadding(dp(7),dp(1),dp(7),dp(1));
        hosted.setVisibility(View.GONE);
        LayoutParams hostedParams=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
        hostedParams.topMargin=dp(3);
        stack.addView(hosted,hostedParams);

        LinearLayout line2=new LinearLayout(context);
        line2.setOrientation(HORIZONTAL);
        line2.setGravity(Gravity.CENTER_VERTICAL);
        LayoutParams line2Params=new LayoutParams(LayoutParams.MATCH_PARENT,LayoutParams.WRAP_CONTENT);
        line2Params.topMargin=dp(3);
        iccid=label(11f);
        iccid.setTypeface(Typeface.MONOSPACE);
        iccid.setTextColor(ThemeTokens.neutral(context));
        iccid.setSingleLine(true);
        LayoutParams iccidParams=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
        iccidParams.setMarginEnd(dp(6));
        line2.addView(iccid,iccidParams);

        wifi=label(11.5f);
        wifi.setId(R.id.line_vowifi_state);
        wifi.setSingleLine(true);
        LayoutParams wifiParams=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
        wifiParams.setMarginEnd(dp(6));
        line2.addView(wifi,wifiParams);

        cell=label(11.5f);
        cell.setId(R.id.line_cellular_state);
        cell.setSingleLine(true);
        line2.addView(cell,new LayoutParams(0,LayoutParams.WRAP_CONTENT,1f));
        stack.addView(line2,line2Params);

        chevron=new ImageView(context);
        chevron.setImageResource(R.drawable.ic_mdd_chevron_down);
        chevron.setImageTintList(ColorStateList.valueOf(ThemeTokens.textSecondary(context)));
        chevron.setVisibility(View.GONE);
        LayoutParams chevronParams=new LayoutParams(dp(20),dp(20));
        chevronParams.setMarginStart(dp(6));
        addView(chevron,chevronParams);

        radio=new RadioButton(context);
        radio.setClickable(false);
        radio.setFocusable(false);
        radio.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO);
        radio.setButtonTintList(ColorStateList.valueOf(ThemeTokens.ok(context)));
        radio.setVisibility(View.GONE);
        LayoutParams radioParams=new LayoutParams(LayoutParams.WRAP_CONTENT,LayoutParams.WRAP_CONTENT);
        radioParams.setMarginStart(dp(4));
        addView(radio,radioParams);
    }

    public void setSelectorChrome(boolean showChevron){
        chevron.setVisibility(showChevron?View.VISIBLE:View.GONE);
        radio.setVisibility(View.GONE);
    }

    public void setPickerSelection(boolean selected){
        chevron.setVisibility(View.GONE);
        radio.setVisibility(View.VISIBLE);
        radio.setChecked(selected);
        Context ctx=getContext();
        GradientDrawable bg=new GradientDrawable();
        bg.setCornerRadius(dp(12));
        if(ThemeTokens.isDark(ctx)){
            bg.setColor(selected?ThemeTokens.tonalTealBg(ctx):ThemeTokens.bgElevated(ctx));
            bg.setStroke(dp(1),selected?ThemeTokens.tonalTealStroke(ctx):ThemeTokens.strokeCard(ctx));
        }else{
            bg.setColor(selected?0xffe6f3f1:0xffffffff);
            bg.setStroke(dp(1),selected?0xff8ac7be:0xffe1e8ec);
        }
        setBackground(bg);
    }

    public void bind(JSONObject line,boolean online,boolean sms){
        Context ctx=getContext();
        if(line!=null&&line.optBoolean("all_lines_option",false)){
            name.setText(line.optString("name",ctx.getString(R.string.all_lines_filter_label)));
            String sub=line.optString("subtitle","");
            phone.setEllipsize(TextUtils.TruncateAt.END);
            phone.setText(sub);
            phone.setTextColor(ThemeTokens.textSecondary(ctx));
            hosted.setText("");
            hosted.setVisibility(View.GONE);
            iccid.setText("");
            iccid.setVisibility(View.GONE);
            wifi.setText("");
            wifi.setVisibility(View.GONE);
            cell.setText("");
            cell.setVisibility(View.GONE);
            summary.setText(R.string.all_lines_pill);
            summary.setTextColor(ThemeTokens.tonalTealText(ctx));
            GradientDrawable pill=new GradientDrawable();
            pill.setCornerRadius(dp(999));
            pill.setColor(ThemeTokens.tonalTealBg(ctx));
            pill.setStroke(dp(1),ThemeTokens.tonalTealStroke(ctx));
            summary.setBackground(pill);
            GradientDrawable badge=new GradientDrawable();
            badge.setCornerRadius(dp(10));
            badge.setColor(ThemeTokens.tonalTealBg(ctx));
            badge.setStroke(dp(1),ThemeTokens.tonalTealStroke(ctx));
            icon.setBackground(badge);
            icon.setImageTintList(ColorStateList.valueOf(ThemeTokens.tonalTealText(ctx)));
            return;
        }
        phone.setEllipsize(TextUtils.TruncateAt.MIDDLE);
        wifi.setVisibility(View.VISIBLE);
        cell.setVisibility(View.VISIBLE);
        String rawName=line.optString("name",line.optString("id"));
        if(rawName.isEmpty())rawName=line.optString("id");
        name.setText(rawName);
        String value=UiLabels.resolveLineNumber(line),card=line.optString("card_id").trim();
        phone.setText(value.isEmpty()?ctx.getString(R.string.number_unavailable):value);
        phone.setTextColor(ThemeTokens.isDark(ctx)
            ?(value.isEmpty()?ThemeTokens.neutral(ctx):0xffa4d4cf)
            :(value.isEmpty()?0xff7b8a94:0xff244558));
        if(UiLabels.isAgentHostedLine(line)){
            hosted.setText(ctx.getString(R.string.hosted_line_badge_generic));
            hosted.setVisibility(View.VISIBLE);
        }else{
            hosted.setText("");
            hosted.setVisibility(View.GONE);
        }
        boolean isMigrated="migrated".equals(line.optString("presence_state").trim());
        String iccidText=card.isEmpty()?ctx.getString(R.string.iccid_missing):UiLabels.middleIccid(card);
        if(isMigrated){
            String prevAgent=line.optString("previous_agent_id").trim();
            if(!prevAgent.isEmpty()){
                iccidText=iccidText+" · "+ctx.getString(R.string.migrated_from_agent,prevAgent);
            }
        }
        iccid.setText(iccidText);
        iccid.setVisibility((value.isEmpty()||isMigrated)?View.VISIBLE:View.GONE);
        int wifiState=UiLabels.routeState(line,"vowifi",sms,online);
        int cellState=UiLabels.routeState(line,"cellular",sms,online);
        if(cellState!=R.string.route_ready&&cellState!=R.string.route_offline&&UiLabels.isCellularNotApplicable(line)){
            cellState=R.string.route_disabled;
        }
        boolean detachedOffline=UiLabels.isDetachedOfflineLine(line);
        if(detachedOffline){
            if(wifiState==R.string.route_unavailable)wifiState=R.string.route_offline;
            if(cellState==R.string.route_unavailable)cellState=R.string.route_offline;
        }
        bindRoute(wifi,"vowifi",wifiState);
        bindRoute(cell,"cellular",cellState);
        int overall=bindSummary(wifiState,cellState,detachedOffline);
        GradientDrawable badge=new GradientDrawable();
        badge.setCornerRadius(dp(10));
        badge.setColor(ThemeTokens.routeBg(ctx,overall,UiLabels.routePillBg(overall)));
        badge.setStroke(dp(1),ThemeTokens.routeStroke(ctx,overall,UiLabels.routePillStroke(overall)));
        icon.setBackground(badge);
        icon.setImageTintList(ColorStateList.valueOf(ThemeTokens.routeFg(ctx,overall,UiLabels.routeColor(overall))));
    }

    private void bindRoute(TextView view,String mode,int state){
        Context ctx=getContext();
        String value=UiLabels.transport(ctx,mode)+" · "+ctx.getString(state);
        view.setText(value);
        view.setTextColor(ThemeTokens.routeFg(ctx,state,UiLabels.routeColor(state)));
        view.setTypeface(null,state==R.string.route_ready?Typeface.BOLD:Typeface.NORMAL);
        view.setContentDescription(value);
    }

    private int bindSummary(int wifiState,int cellState,boolean detachedOffline){
        Context ctx=getContext();
        boolean wifiReady=wifiState==R.string.route_ready,cellReady=cellState==R.string.route_ready;
        int state,label;
        if(wifiReady||cellReady){
            state=R.string.route_ready;
            label=wifiReady&&cellReady?R.string.line_both_available:wifiReady?R.string.line_vowifi_available:R.string.line_cellular_available;
        }else if(detachedOffline){
            state=R.string.route_offline;
            label=R.string.route_offline;
        }else{
            state=R.string.route_unavailable;
            if(wifiState==R.string.route_offline&&cellState==R.string.route_offline)state=R.string.route_offline;
            else if(wifiState==R.string.route_disabled&&cellState==R.string.route_disabled)state=R.string.route_disabled;
            else for(int candidate:new int[]{R.string.route_busy,R.string.route_connecting,R.string.route_unknown}){
                if(wifiState==candidate||cellState==candidate){state=candidate;break;}
            }
            label=state;
        }
        summary.setText(label);
        summary.setTextColor(ThemeTokens.routeFg(ctx,state,UiLabels.routeColor(state)));
        GradientDrawable pill=new GradientDrawable();
        pill.setCornerRadius(dp(999));
        pill.setColor(ThemeTokens.routeBg(ctx,state,UiLabels.routePillBg(state)));
        pill.setStroke(dp(1),ThemeTokens.routeStroke(ctx,state,UiLabels.routePillStroke(state)));
        summary.setBackground(pill);
        return state;
    }

    private TextView label(float size){
        TextView view=new TextView(getContext());
        view.setTextSize(size);
        view.setTextColor(ThemeTokens.textPrimary(getContext()));
        view.setEllipsize(TextUtils.TruncateAt.END);
        return view;
    }

    private int dp(int value){return Math.round(value*getResources().getDisplayMetrics().density);}
}
