package com.lovitus.mddagent;

import android.content.Context;
import org.json.JSONArray;
import org.json.JSONObject;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/** Presentation of existing machine fields; never permission or routing logic. */
public final class UiLabels {
    public static final int OK=0xff0c6b64, WARNING=0xff8a5100, ERROR=0xffb3261e, NEUTRAL=0xff52616b;
    private static final Pattern OTP_PREFIX = Pattern.compile(
        "(?i)(?:验证码|校验码|动态码|确认码|安全码|认证码|verification\\s*code|security\\s*code|auth(?:entication)?\\s*code|login\\s*code|passcode|otp|\\bcode\\b|\\bG-)[^0-9+]{0,14}(?<![0-9+])([0-9]{4,8})(?![0-9])");
    private static final Pattern OTP_SUFFIX = Pattern.compile(
        "(?i)(?<![0-9+-])([0-9]{4,8})(?![0-9-])[^\\n]{0,20}(?:验证码|校验码|动态码|确认码|安全码|is\\s+your\\s+[a-z0-9 _-]{0,24}(?:code|otp|passcode)|for\\s+verification)");
    public static final String PROVIDER_KIND_PHONELINK="phonelink_internal_sim";
    public static final String ROLE_OWNER="owner";
    public static final String ROLE_MEMBER="member";
    public static final String MEDIA_PRIVACY_RELAY_ONLY="relay_only";
    public static final String MEDIA_PRIVACY_DIRECT_ALLOWED="direct_allowed";
    public static final String[] HOSTED_LINE_FIELDS={
        "execution_mode","management","provider_kind","host_agent_id","host_label",
        "presence_state","sms_ready","voice_ready","blocking_reason","execution_revision"
    };
    public static String normalizeRole(String rawRole,String principalId){
        String r=rawRole==null?"":rawRole.trim().toLowerCase(java.util.Locale.ROOT);
        if(ROLE_OWNER.equals(r))return ROLE_OWNER;
        if(ROLE_MEMBER.equals(r))return ROLE_MEMBER;
        if(!r.isEmpty())return ROLE_MEMBER; // Fail-closed on unrecognized non-empty role.
        String pid=principalId==null?"":principalId.trim();
        if(!pid.isEmpty()&&!ROLE_OWNER.equalsIgnoreCase(pid))return ROLE_MEMBER;
        return ROLE_OWNER;
    }
    public static boolean isMemberRole(String role){
        if(role==null)return false;
        String r=role.trim().toLowerCase(java.util.Locale.ROOT);
        return !r.isEmpty()&&!ROLE_OWNER.equals(r);
    }
    public static boolean isOwnerRole(String role){
        return !isMemberRole(role);
    }
    public static void copyGrantFields(JSONObject src,JSONObject dst,boolean overwrite){
        if(src==null||dst==null)return;
        try{
            String gid=src.optString("grant_id").trim();
            if(!gid.isEmpty()&&(overwrite||dst.optString("grant_id").trim().isEmpty()))dst.put("grant_id",gid);
            JSONObject caps=src.optJSONObject("capabilities");
            if(caps!=null&&(overwrite||!dst.has("capabilities"))){
                dst.put("capabilities",new JSONObject(caps.toString()));
            }
            String policy=src.optString("media_privacy_policy").trim();
            if(policy.isEmpty()&&caps!=null)policy=caps.optString("media_privacy_policy").trim();
            if(!policy.isEmpty()&&(overwrite||dst.optString("media_privacy_policy").trim().isEmpty())){
                dst.put("media_privacy_policy",policy);
            }
        }catch(org.json.JSONException ignored){}
    }
    public static JSONObject lineCapabilities(JSONObject line){
        return line==null?null:line.optJSONObject("capabilities");
    }
    private static boolean capabilityFlag(JSONObject line,String key,boolean defaultWhenUnrestricted){
        if(line==null)return false;
        if(line.optBoolean("is_local"))return true;
        JSONObject caps=lineCapabilities(line);
        if(caps==null)return defaultWhenUnrestricted;
        return caps.optBoolean(key,false);
    }
    public static boolean canViewAvailability(JSONObject line){return capabilityFlag(line,"view_availability",true);}
    public static boolean canDialOutbound(JSONObject line){return capabilityFlag(line,"dial_outbound",true);}
    public static boolean canReceiveIncomingRing(JSONObject line){return capabilityFlag(line,"receive_incoming_ring",true);}
    public static boolean canAnswerIncoming(JSONObject line){return capabilityFlag(line,"answer_incoming",true);}
    public static boolean canSendSms(JSONObject line){return capabilityFlag(line,"send_sms",true);}
    public static boolean canReadReceivedSms(JSONObject line){return capabilityFlag(line,"read_received_sms",true);}
    public static String viewHistoryScope(JSONObject line){
        if(line==null||line.optBoolean("is_local"))return "line_all";
        JSONObject caps=lineCapabilities(line);
        if(caps==null)return "line_all";
        String s=caps.optString("view_history").trim();
        return s.isEmpty()?"own_only":s;
    }
    public static String lineMediaPrivacyPolicy(JSONObject line,boolean memberRole){
        if(line!=null){
            String top=line.optString("media_privacy_policy").trim();
            if(!top.isEmpty())return top;
            JSONObject caps=lineCapabilities(line);
            if(caps!=null){
                String nested=caps.optString("media_privacy_policy").trim();
                if(!nested.isEmpty())return nested;
                return MEDIA_PRIVACY_RELAY_ONLY;
            }
        }
        return memberRole?MEDIA_PRIVACY_RELAY_ONLY:MEDIA_PRIVACY_DIRECT_ALLOWED;
    }
    public static boolean isRelayOnlyPolicy(JSONObject line,boolean memberRole){
        return MEDIA_PRIVACY_RELAY_ONLY.equalsIgnoreCase(lineMediaPrivacyPolicy(line,memberRole));
    }
    public static boolean isSendOnlySmsLine(JSONObject line){
        return line!=null&&!line.optBoolean("is_local")&&canSendSms(line)&&!canReadReceivedSms(line);
    }
    public static boolean isRingOnlyIncomingLine(JSONObject line){
        return line!=null&&!line.optBoolean("is_local")&&canReceiveIncomingRing(line)&&!canAnswerIncoming(line);
    }
    public static UiText failureUiText(Throwable error){
        Throwable cause=error instanceof java.util.concurrent.ExecutionException?error.getCause():error;
        if(cause instanceof GatewayApi.Failure){
            GatewayApi.Failure gf=(GatewayApi.Failure)cause;
            if("destination_rejected".equals(gf.code)){
                StringBuilder details=new StringBuilder();
                if(!gf.reason.isEmpty())details.append(gf.reason);
                if(!gf.destCountry.isEmpty()){
                    if(details.length()>0)details.append(" · ");
                    details.append(gf.destCountry);
                }
                if(!gf.numberClass.isEmpty()){
                    if(details.length()>0)details.append(" · ");
                    details.append(gf.numberClass);
                }
                return UiText.of(R.string.error_destination_rejected,details.length()>0?details.toString():"policy");
            }
            if("quota_exceeded".equals(gf.code)){
                String label=(!gf.window.isEmpty()?gf.window:"window")
                    +(!gf.metric.isEmpty()?(" "+gf.metric):"");
                String resets=gf.resetsAt.isEmpty()?"-":gf.resetsAt;
                return UiText.of(R.string.error_quota_exceeded,label,gf.used,gf.limit,resets);
            }
            if("grant_revoked".equals(gf.code)){
                String what=!gf.capability.isEmpty()?gf.capability:(!gf.lineId.isEmpty()?gf.lineId:"access");
                return UiText.of(R.string.error_grant_revoked,what);
            }
            if("media_privacy_policy_required".equals(gf.code)){
                return UiText.of(R.string.error_media_privacy_required);
            }
            if("owner_required".equals(gf.code)){
                return UiText.of(R.string.error_owner_required);
            }
            if("operation_id_reused".equals(gf.code)){
                return UiText.of(R.string.error_operation_id_reused);
            }
        }
        return UiText.raw(RemoteCall.safe(cause instanceof Exception?(Exception)cause:new Exception(cause)));
    }
    public static boolean isHostOnlyLine(JSONObject line){
        if(line==null)return false;
        String mgmt=line.optString("management").trim();
        String exec=line.optString("execution_mode").trim();
        String prov=line.optString("provider_kind").trim();
        return "host_only".equalsIgnoreCase(mgmt)
            ||"agent_hosted".equalsIgnoreCase(exec)
            ||PROVIDER_KIND_PHONELINK.equalsIgnoreCase(prov);
    }
    public static boolean isAgentHostedLine(JSONObject line){
        return isHostOnlyLine(line);
    }
    public static String hostedBadgeLabel(Context context,JSONObject line){
        if(!isAgentHostedLine(line))return "";
        String host=line.optString("host_label").trim();
        if(host.isEmpty())host=line.optString("host_agent_id").trim();
        if(host.isEmpty())return context.getString(R.string.hosted_line_badge_generic);
        return context.getString(R.string.hosted_line_badge,host);
    }
    public static String resolveLineNumber(JSONObject row){
        if(row==null)return "";
        String top=row.optString("number").trim();
        if(!top.isEmpty())return top;
        String display=row.optString("display_number").trim();
        if(!display.isEmpty())return display;
        String msisdn=row.optString("msisdn").trim();
        if(!msisdn.isEmpty())return msisdn;
        return Json.object(row,"sim").optString("msisdn").trim();
    }
    public static void copyHostedLineFields(JSONObject src,JSONObject dst,boolean overwrite){
        if(src==null||dst==null)return;
        JSONObject nested=src.optJSONObject("hosted");
        for(String field:HOSTED_LINE_FIELDS){
            Object val=null;
            if(src.has(field)&&!src.isNull(field)){
                val=src.opt(field);
            }else if(nested!=null&&nested.has(field)&&!nested.isNull(field)){
                val=nested.opt(field);
            }
            if(val==null)continue;
            if(val instanceof String&&((String)val).trim().isEmpty())continue;
            if(!overwrite&&dst.has(field)&&!dst.isNull(field)){
                Object cur=dst.opt(field);
                if(!(cur instanceof String&&((String)cur).trim().isEmpty()))continue;
            }
            try{dst.put(field,val);}catch(org.json.JSONException ignored){}
        }
    }
    private UiLabels(){}
    private static boolean hasFactCode(JSONArray facts,String target){
        if(facts==null||target==null)return false;
        for(int i=0;i<facts.length();i++){
            JSONObject fact=facts.optJSONObject(i);
            if(fact!=null&&target.equals(fact.optString("code")))return true;
        }
        return false;
    }
    private static boolean hasAnyFactCode(JSONArray facts,String... targets){
        if(facts==null||targets==null)return false;
        for(int i=0;i<facts.length();i++){
            JSONObject fact=facts.optJSONObject(i);
            if(fact==null)continue;
            String code=fact.optString("code");
            for(String target:targets){
                if(target.equals(code))return true;
            }
        }
        return false;
    }
    public static boolean isDetachedOfflineLine(JSONObject line){
        if(line==null||line.optBoolean("is_local"))return false;
        if(!Json.object(line,"active").optString("call_id").isEmpty())return false;
        if(!Json.object(line,"incoming").optString("call_id").isEmpty())return false;
        JSONObject cellIncoming=line.optJSONObject("cellular_incoming");
        if(cellIncoming!=null&&(cellIncoming.optBoolean("actionable")
            ||!cellIncoming.optString("incoming_event_id").isEmpty()
            ||!cellIncoming.optString("call_id").isEmpty()))return false;
        JSONObject hostedIncoming=line.optJSONObject("hosted_incoming");
        if(hostedIncoming!=null&&hostedIncoming.optBoolean("actionable")
            &&!hostedIncoming.optBoolean("answered_elsewhere",false))return false;
        String presence=line.optString("presence_state").trim();
        if("offline".equals(presence))return true;
        if("active".equals(presence)||"migrated".equals(presence))return false;
        JSONObject ops=line.optJSONObject("operations");
        if(ops==null)return false;
        int present=0;
        for(String key:new String[]{"vowifi_call","cellular_call","vowifi_sms","cellular_sms"}){
            JSONObject op=ops.optJSONObject(key);
            if(op==null)continue;
            present++;
            if(op.optBoolean("ready"))return false;
            JSONArray facts=Json.array(op,"facts");
            if(!hasAnyFactCode(facts,"card_not_present","hardware_not_found","agent_target_not_found"))return false;
        }
        return present>0;
    }
    public static boolean isCellularNotApplicable(JSONObject line){
        if(line==null)return false;
        if(line.optBoolean("is_local"))return true;
        String provider=line.optString("provider_kind").trim();
        if(PROVIDER_KIND_PHONELINK.equalsIgnoreCase(provider))return false;
        if("windows_local_vowifi".equalsIgnoreCase(provider)||"android_local_vowifi".equalsIgnoreCase(provider))return true;
        JSONObject ops=Json.object(line,"operations");
        JSONObject cellCall=ops.optJSONObject("cellular_call");
        JSONObject cellSms=ops.optJSONObject("cellular_sms");
        JSONArray cellCallFacts=cellCall==null?new JSONArray():Json.array(cellCall,"facts");
        JSONArray cellSmsFacts=cellSms==null?new JSONArray():Json.array(cellSms,"facts");
        if(hasFactCode(cellCallFacts,"cellular_not_applicable")||hasFactCode(cellSmsFacts,"cellular_not_applicable"))return true;
        if(cellCall==null||cellCall.optBoolean("ready"))return false;
        if(cellSms!=null&&cellSms.optBoolean("ready"))return false;
        JSONObject cellData=ops.optJSONObject("cellular_data");
        if(cellData!=null&&(cellData.optBoolean("ready")||hasFactCode(Json.array(cellData,"facts"),"cellular_data_guarded")))return false;
        if(hasAnyFactCode(cellCallFacts,"cellular_voice_ready","pin_not_required","pin_required","puk_required","other_lock"))return false;
        if(hasAnyFactCode(cellSmsFacts,"cellular_sms_ready","smsc_ready","pin_not_required","pin_required","puk_required","other_lock"))return false;
        if(!hasFactCode(cellCallFacts,"cellular_voice_unavailable")||!hasFactCode(cellCallFacts,"hardware_ready"))return false;
        JSONObject wifiCall=ops.optJSONObject("vowifi_call");
        JSONObject wifiSms=ops.optJSONObject("vowifi_sms");
        boolean wifiReadyOrPresent=(wifiCall!=null&&(wifiCall.optBoolean("ready")
            ||hasAnyFactCode(Json.array(wifiCall,"facts"),"card_present","card_route_current")))
            ||(wifiSms!=null&&(wifiSms.optBoolean("ready")
            ||hasAnyFactCode(Json.array(wifiSms,"facts"),"card_present","card_route_current")));
        return wifiReadyOrPresent;
    }
    public static int routeState(JSONObject line,String mode,boolean sms,boolean online){
        if(!online)return R.string.route_offline;
        if(line==null)return R.string.route_unknown;
        if(!line.optBoolean("enabled"))return R.string.route_disabled;
        if("cellular".equals(mode)&&line.optBoolean("is_local"))return R.string.route_disabled;
        JSONObject readiness=Json.object(Json.object(line,"operations"),mode+(sms?"_sms":"_call"));
        if(!sms&&"vowifi".equals(mode)&&!Json.object(line,"active").optString("call_id").isEmpty())return R.string.route_busy;
        String presence=line.optString("presence_state").trim();
        if("offline".equals(presence))return R.string.route_offline;
        if("conflict".equals(presence))return R.string.route_unavailable;
        if(!readiness.has("ready")){
            boolean hostedModeMatch=isAgentHostedLine(line)
                &&("vowifi".equals(mode)
                    ||("cellular".equals(mode)&&PROVIDER_KIND_PHONELINK.equalsIgnoreCase(line.optString("provider_kind").trim())));
            if(hostedModeMatch){
                if(sms&&line.has("sms_ready")){
                    return line.optBoolean("sms_ready")?R.string.route_ready:R.string.route_unavailable;
                }
                if(!sms&&(line.has("voice_ready")||line.optBoolean("quarantined"))){
                    return (line.optBoolean("voice_ready")&&!line.optBoolean("quarantined"))
                        ?R.string.route_ready:R.string.route_unavailable;
                }
            }
            return R.string.route_unknown;
        }
        if(readiness.optBoolean("ready"))return R.string.route_ready;
        JSONArray facts=Json.array(readiness,"facts");
        if("cellular".equals(mode)&&hasFactCode(facts,"cellular_not_applicable"))return R.string.route_disabled;
        if(hasAnyFactCode(facts,"card_not_present","hardware_not_found","agent_target_not_found"))return R.string.route_offline;
        for(int i=0;i<facts.length();i++){
            JSONObject fact=facts.optJSONObject(i);if(fact==null)continue;
            String code=fact.optString("code");
            if(code.equals("vowifi_disabled")||code.equals("runtime_intent_uninitialized"))return R.string.route_disabled;
            if(code.equals("opening_swu")||code.equals("registering"))return R.string.route_connecting;
        }
        return R.string.route_unavailable;
    }
    public static int[] countRemoteLineReadiness(JSONArray lines,boolean online){
        int totalCount=lines==null?0:lines.length();
        int readyCount=0;
        int attachedCount=0;
        if(lines!=null){
            for(int i=0;i<lines.length();i++){
                JSONObject line=lines.optJSONObject(i);
                if(line==null)continue;
                boolean ready=routeState(line,"vowifi",false,online)==R.string.route_ready
                    ||routeState(line,"cellular",false,online)==R.string.route_ready
                    ||routeState(line,"vowifi",true,online)==R.string.route_ready
                    ||routeState(line,"cellular",true,online)==R.string.route_ready;
                if(ready)readyCount++;
                if(line.optBoolean("enabled")&&!isDetachedOfflineLine(line))attachedCount++;
            }
        }
        attachedCount=Math.max(attachedCount,readyCount);
        return new int[]{readyCount,attachedCount,totalCount};
    }
    public static int routeColor(int state){
        if(state==R.string.route_ready)return 0xff137333;
        if(state==R.string.route_unavailable)return ERROR;
        if(state==R.string.route_busy||state==R.string.route_unknown||state==R.string.route_connecting)return WARNING;
        return 0xff616161;
    }
    public static int routePillBg(int state){
        if(state==R.string.route_ready)return 0xffe6f4ea;
        if(state==R.string.route_unavailable)return 0xfffce8e6;
        if(state==R.string.route_busy||state==R.string.route_unknown||state==R.string.route_connecting)return 0xfffef3dc;
        return 0xffeceff1;
    }
    public static int routePillStroke(int state){
        if(state==R.string.route_ready)return 0xffa8dab5;
        if(state==R.string.route_unavailable)return 0xfff4b8b4;
        if(state==R.string.route_busy||state==R.string.route_unknown||state==R.string.route_connecting)return 0xfff3cf8a;
        return 0xffcfd8dc;
    }
    public static String middleIccid(String card){
        if(card==null)return "";
        String clean=card.trim();
        if(clean.length()<=11)return clean;
        return clean.substring(0,6)+"…"+clean.substring(clean.length()-4);
    }
    public static String extractVerificationCode(String body){
        if(body==null||body.isEmpty())return "";
        Matcher prefix=OTP_PREFIX.matcher(body);
        if(prefix.find())return prefix.group(1);
        Matcher suffix=OTP_SUFFIX.matcher(body);
        if(suffix.find())return suffix.group(1);
        return "";
    }
    public static String messageTime(Context context,JSONObject event){
        String value=event.optString("received_at",event.optString("observed_at"));
        try{return android.text.format.DateFormat.getDateFormat(context).format(java.util.Date.from(java.time.Instant.parse(value)))+" "+
            android.text.format.DateFormat.getTimeFormat(context).format(java.util.Date.from(java.time.Instant.parse(value)));}
        catch(java.time.format.DateTimeParseException ignored){return value;}
    }
    public static int statusColor(UiText text){
        if(text.resource==R.string.call_not_admitted)return ERROR;
        if(text.resource==R.string.call_admission_unknown)return WARNING;
        if(text.resource==R.string.reader_usb_recovering)return WARNING;
        if(text.resource==R.string.reader_usb_recovery_failed)return ERROR;
        int id=text.resource;
        if(id==R.string.message_request_failed||id==R.string.message_failure_observed)return ERROR;
        if(id==R.string.dtmf_accepted)return OK;
        if(id==R.string.dtmf_failed||id==R.string.dtmf_unavailable)return ERROR;
        if(id==R.string.dtmf_sending||id==R.string.dtmf_unconfirmed)return WARNING;
        if(id==R.string.link_online||id==R.string.link_reader_online||id==R.string.availability_on||id==R.string.reader_count||id==R.string.reader_identity_ready||id==R.string.call_request_accepted||id==R.string.call_ended||id==R.string.call_remote_ended||id==R.string.call_original_ended||id==R.string.call_still_active||id==R.string.audio_connected||id==R.string.audio_live_description||id==R.string.audio_reconnected||id==R.string.audio_focus_resumed||id==R.string.message_received||id==R.string.message_submitted||id==R.string.message_delivered||id==R.string.activity_reader_connected||id==R.string.activity_call_active)return OK;
        if(id==R.string.call_preflight_failed||id==R.string.call_reason||id==R.string.call_rejected||id==R.string.call_check_failed||id==R.string.call_end_unknown||id==R.string.call_prepare_cleanup_unknown||id==R.string.link_schema||id==R.string.link_auth_required||id==R.string.link_upgrade||id==R.string.link_auth_tls||id==R.string.reader_usb_unavailable||id==R.string.reader_usb_write_failed||id==R.string.reader_identity_unavailable||id==R.string.reader_omapi_blocked||id==R.string.settings_unavailable||id==R.string.settings_save_failed||id==R.string.availability_failed||id==R.string.audio_check_timeout||id==R.string.audio_capture_stopped||id==R.string.audio_playback_stopped||id==R.string.audio_invalid_frame||id==R.string.audio_invalid_handshake||id==R.string.audio_lost||id==R.string.audio_focus_lost||id==R.string.audio_focus_pause_failed||id==R.string.audio_reconnect_expired||id==R.string.history_failed||id==R.string.message_failed||id==R.string.message_not_dispatched||id==R.string.enrollment_failed||id==R.string.error_destination_rejected||id==R.string.error_quota_exceeded||id==R.string.error_grant_revoked||id==R.string.error_media_privacy_required||id==R.string.error_owner_required||id==R.string.error_operation_id_reused||id==R.string.member_enrollment_blocked)return ERROR;
        if(id==R.string.link_connecting||id==R.string.link_interrupted||id==R.string.link_wait_network||id==R.string.link_handshake_timeout||id==R.string.link_network_changed||id==R.string.link_heartbeat_missed||id==R.string.link_backpressure||id==R.string.call_preparing||id==R.string.call_result_unknown||id==R.string.call_dispatching||id==R.string.call_end_unconfirmed||id==R.string.call_no_evidence||id==R.string.call_no_active_evidence||id==R.string.audio_checking||id==R.string.audio_reconnecting||id==R.string.audio_focus_suspended||id==R.string.reader_scan_details||id==R.string.reader_identity_pin||id==R.string.reader_identity_partial||id==R.string.reader_link_pending||id==R.string.message_unknown_id||id==R.string.message_saving||id==R.string.activity_reader_disconnected)return WARNING;
        return NEUTRAL;
    }
    public static int messageColor(JSONObject message){
        if(message.optString("state").equals("failed"))return ERROR;
        String code=message.optString("kind").equals("delivery")||message.has("delivery_state")?message.optString("state"):message.optString("kind");
        return code.equals("failed")||code.equals("failure_observed")||code.equals("not_dispatched")?ERROR:code.equals("received")||code.equals("delivered")||code.equals("sent")||code.equals("submitted")?OK:WARNING;
    }
    public static String messagePeer(JSONObject message){
        for(String key:new String[]{"sender","recipient","peer"}){String value=message.optString(key).trim();if(!value.isEmpty())return value;}
        return "";
    }
    public static String callState(Context context,String code){
        int label;
        switch(code){
            case "dialing":label=R.string.call_history_dialing;break;
            case "ringing":label=R.string.call_history_ringing;break;
            case "answered":label=R.string.call_history_answered;break;
            case "ended":label=R.string.call_history_ended;break;
            case "failed":label=R.string.call_history_failed;break;
            case "missed":label=R.string.call_history_missed;break;
            case "rejected":label=R.string.call_history_rejected;break;
            case "interrupted":label=R.string.call_history_interrupted;break;
            default:return code.isEmpty()?context.getString(R.string.unknown):context.getString(R.string.unknown)+" ("+code+")";
        }
        return context.getString(label);
    }
    public static int callColor(String code){
        switch(code){
            case "answered":case "ended":return OK;
            case "missed":case "failed":case "interrupted":return ERROR;
            case "rejected":return NEUTRAL;
            default:return WARNING;
        }
    }
    public static String transport(Context context,String mode){return mode.equals("cellular")?context.getString(R.string.cellular):mode.equals("vowifi")?"VoWiFi":context.getString(R.string.unknown);}
    public static String cardSuffix(Context context,String card){
        if(card==null||card.trim().isEmpty())return "";
        if(card.trim().length()>11)return middleIccid(card);
        return context.getString(R.string.card_suffix,card.substring(Math.max(0,card.length()-4)));
    }
    public static String line(Context context,JSONObject line){
        String name=line.optString("name"),number=line.optString("number"),card=line.optString("card_id");
        if(name.isEmpty())name=line.optString("id");
        String hosted=hostedBadgeLabel(context,line);
        String head=hosted.isEmpty()?name:(name+" · "+hosted);
        return head+"\n"+(number.isEmpty()?context.getString(R.string.number_unavailable):number)+
            (card.isEmpty()?"":" · "+cardSuffix(context,card))+(line.optBoolean("enabled")?"":"\n"+context.getString(R.string.line_disabled));
    }
    private static boolean isSyntheticLabel(String raw,JSONObject line){
        if(raw==null)return true;
        String s=raw.trim();
        if(s.isEmpty())return true;
        if(line!=null){
            String id=line.optString("id").trim();
            String lineId=line.optString("line_id").trim();
            String cardId=line.optString("card_id").trim();
            String iccid=line.optString("iccid").trim();
            String hostId=line.optString("host_agent_id").trim();
            if((!id.isEmpty()&&s.equalsIgnoreCase(id))
                ||(!lineId.isEmpty()&&s.equalsIgnoreCase(lineId))
                ||(!cardId.isEmpty()&&s.equalsIgnoreCase(cardId))
                ||(!iccid.isEmpty()&&s.equalsIgnoreCase(iccid))
                ||(!hostId.isEmpty()&&s.equalsIgnoreCase(hostId))){
                return true;
            }
        }
        if(s.startsWith("hosted-")||s.startsWith("local:")||s.startsWith("/dev/"))return true;
        if(s.matches("89\\d{10,22}[0-9A-Za-z]?"))return true;
        if(s.matches("(?i)[0-9a-f]{4}:[0-9a-f]{4}(:.*)?"))return true;
        if(s.matches("(?i)(?:Hosted|托管|Android|Windows|Core)\\s*·\\s*[0-9a-f-]{4,}"))return true;
        return s.matches("(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}");
    }
    /** Friendly non-synthetic line name (rejects canonical IDs, ICCIDs, reader keys, and {@code Android · <hex>}). */
    public static String readableLineName(Context context,JSONObject line){
        if(line==null)return context==null?"":context.getString(R.string.number_unavailable);
        JSONObject sim=line.optJSONObject("sim");
        String[] candidates={
            line.optString("name"),
            line.optString("display_name"),
            line.optString("carrier_name"),
            sim==null?"":sim.optString("carrier_name"),
            sim==null?"":sim.optString("ef_spn")
        };
        for(String candidate:candidates){
            if(!isSyntheticLabel(candidate,line))return candidate.trim();
        }
        String number=resolveLineNumber(line);
        if(!isSyntheticLabel(number,line))return number;
        if(context==null)return "";
        if(line.optBoolean("is_local"))return context.getString(R.string.local_vowifi_label);
        if("cellular".equalsIgnoreCase(line.optString("transport").trim()))return context.getString(R.string.cellular);
        if(isAgentHostedLine(line))return context.getString(R.string.hosted_line_badge_generic);
        return context.getString(R.string.number_unavailable);
    }
    /** Readable line summary (friendly name + own MSISDN) without raw Hosted/host_agent_id, synthetic IDs, or ICCID clutter. */
    public static String readableLineSummary(Context context,JSONObject line){
        if(line==null)return context==null?"":context.getString(R.string.number_unavailable);
        JSONObject sim=line.optJSONObject("sim");
        String name="";
        String[] candidates={
            line.optString("name"),
            line.optString("display_name"),
            line.optString("carrier_name"),
            sim==null?"":sim.optString("carrier_name"),
            sim==null?"":sim.optString("ef_spn")
        };
        for(String candidate:candidates){
            if(!isSyntheticLabel(candidate,line)){name=candidate.trim();break;}
        }
        String number=resolveLineNumber(line);
        if(isSyntheticLabel(number,line))number="";
        if(!name.isEmpty()&&!number.isEmpty()){
            return name.equals(number)?number:(name+" · "+number);
        }
        if(!number.isEmpty())return number;
        if(!name.isEmpty())return name;
        if(context==null)return "";
        if(line.optBoolean("is_local"))return context.getString(R.string.local_vowifi_label);
        if("cellular".equalsIgnoreCase(line.optString("transport").trim()))return context.getString(R.string.cellular);
        if(isAgentHostedLine(line))return context.getString(R.string.hosted_line_badge_generic);
        return context.getString(R.string.number_unavailable);
    }
    public static UiText unconfirmedCallState(String code){
        int label;
        switch(code){
            case "active":label=R.string.state_active;break;
            case "preparing":case "prepared":case "ready":label=R.string.state_preparing;break;
            case "dialing":case "ringing":case "ringing_out":label=R.string.state_dialing;break;
            case "ending":label=R.string.state_ending;break;
            case "ended":case "terminal":case "hangup_unconfirmed":case "ending_unconfirmed":label=R.string.state_end_unconfirmed;break;
            default:label=R.string.state_unknown;
        }
        return UiText.of(label);
    }
    public static String messageState(Context context,String code){
        int label;
        switch(code){
            case "submitted":case "sent":label=R.string.message_submitted;break;
            case "not_dispatched":label=R.string.message_not_sent;break;
            case "submission_observed":label=R.string.message_partial;break;
            case "failure_observed":label=R.string.message_failure_observed;break;
            case "received":label=R.string.message_received;break;
            case "delivered":label=R.string.message_delivered;break;
            case "failed":label=R.string.message_failed;break;
            default:label=R.string.message_unknown;
        }
        return context.getString(label);
    }
    public static int messageEventLabelRes(JSONObject event){
        if(event==null)return R.string.message_unknown;
        String kind=event.optString("kind"),state=event.optString("state");
        if(state.isEmpty())state=event.optString("delivery_state");
        if(state.equals("failed"))return R.string.message_failed;
        if(state.equals("delivered"))return R.string.message_delivered;
        if(state.equals("pending"))return R.string.message_delivery_pending;
        if(state.equals("submitted")||state.equals("sent"))return R.string.message_submitted;
        if(kind.equals("delivery")||!event.optString("delivery_state").isEmpty())return R.string.message_delivery_unknown;
        switch(kind){
            case "submitted":case "sent":return R.string.message_submitted;
            case "not_dispatched":return R.string.message_not_sent;
            case "submission_observed":return R.string.message_partial;
            case "failure_observed":return R.string.message_failure_observed;
            case "received":return R.string.message_received;
            case "delivered":return R.string.message_delivered;
            case "failed":return R.string.message_failed;
            default:return R.string.message_unknown;
        }
    }
    public static String messageEvent(Context context,JSONObject event){
        String label=context.getString(messageEventLabelRes(event));
        return event!=null&&event.optInt("part")>0?context.getString(R.string.message_part,event.optInt("part"),label):label;
    }
    public static String readinessReason(Context context,JSONObject reason){
        String layer=reason.optString("layer"),code=reason.optString("code");int label;
        switch(layer){
            case "intent":case "vowifi_intent":label=R.string.layer_intent;break;
            case "agent_link":label=R.string.layer_agent;break;
            case "hardware":label=R.string.layer_hardware;break;
            case "card":case "card_route":label=R.string.layer_card;break;
            case "pin":label=R.string.layer_pin;break;
            case "cellular_data":label=R.string.layer_cellular_data;break;
            case "cellular_voice":label=R.string.layer_cellular_voice;break;
            case "cellular_sms":case "messaging":label=R.string.layer_messages;break;
            case "engine_process":case "vowifi_runtime":label=R.string.layer_provider;break;
            case "tunnel":label=R.string.layer_tunnel;break;
            case "ims":case "ims_voice":label=R.string.layer_ims;break;
            case "media":label=R.string.layer_media;break;
            case "admission":case "call":label=R.string.layer_call;break;
            default:label=R.string.layer_gateway;
        }
        return context.getString(label)+" · "+(code.isEmpty()?layer:code);
    }
    public static long parseTimestampMs(String raw){
        if(raw==null)return 0L;
        String s=raw.trim();
        if(s.isEmpty())return 0L;
        try{return java.time.Instant.parse(s).toEpochMilli();}catch(Exception ignored){}
        try{return java.time.OffsetDateTime.parse(s).toInstant().toEpochMilli();}catch(Exception ignored){}
        try{
            long n=Long.parseLong(s);
            return n<10_000_000_000L?n*1000L:n;
        }catch(NumberFormatException ignored){}
        return 0L;
    }
}
