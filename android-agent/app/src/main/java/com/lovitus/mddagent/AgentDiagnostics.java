package com.lovitus.mddagent;

import android.Manifest;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.content.Context;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.net.ConnectivityManager;
import android.net.NetworkCapabilities;
import android.os.Build;
import android.os.PowerManager;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.local.LocalNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.JSONObject;
import java.util.LinkedHashMap;
import java.util.Locale;
import java.util.Map;

/** One allowlisted snapshot for both the local dialog and explicit sharing. */
final class AgentDiagnostics {
    private final LinkedHashMap<String,Object> facts=new LinkedHashMap<>();
    private final LinkedHashMap<String,Integer> labels=new LinkedHashMap<>();
    private void put(String key,int label,Object value){facts.put(key,value==null?JSONObject.NULL:value);labels.put(key,label);}
    static AgentDiagnostics capture(Context context,AgentService service){
        AgentDiagnostics result=new AgentDiagnostics();
        result.put("app_version",R.string.diagnostics_app,version(context));
        String revision=context.getString(R.string.source_revision);
        result.put("source_revision",R.string.diagnostics_revision,revision.matches("[0-9a-f]{40}")?revision:"unknown");
        result.put("android_api",R.string.diagnostics_android,Build.VERSION.SDK_INT);
        result.put("availability_intent",R.string.diagnostics_available,service==null?null:service.available());
        result.put("gateway_connected",R.string.diagnostics_gateway,service==null?null:service.online());
        result.put("reader_sharing_intent",R.string.diagnostics_sharing,service==null?null:service.sharing());
        result.put("publish_local_lines_intent",R.string.diagnostics_publish_local_lines,service==null?null:service.publishLocalLines());
        result.put("hosted_line_status",R.string.diagnostics_hosted_line_status,hostedLineDiagnosticValue(service));
        result.put("hosted_outbox_pending",R.string.diagnostics_hosted_outbox_pending,hostedOutboxPendingCount(service));
        result.put("agent_link_connected",R.string.diagnostics_agent_link,service==null?null:service.isAgentLinkOnline());
        result.put("reader_link_connected",R.string.diagnostics_reader_link,service==null?null:service.readerLinkOnline);
        result.put("reader_link_failure",R.string.diagnostics_reader_failure,service==null?null:service.readerLinkDiagnostic());
        result.put("reported_readers",R.string.diagnostics_readers,service==null?null:Json.array(service.readers(),"readers").length());
        result.put("network_transport",R.string.diagnostics_network,network(context));
        result.put("microphone_permission",R.string.diagnostics_microphone,context.checkSelfPermission(Manifest.permission.RECORD_AUDIO)==PackageManager.PERMISSION_GRANTED);
        try{
            NotificationManager manager=context.getSystemService(NotificationManager.class);
            result.put("notifications_enabled",R.string.diagnostics_notifications,manager.areNotificationsEnabled());
            NotificationChannel channel=manager.getNotificationChannel("incoming");
            result.put("event_channel_enabled",R.string.diagnostics_event_channel,channel==null?null:channel.getImportance()!=NotificationManager.IMPORTANCE_NONE);
        }catch(RuntimeException failure){result.put("notifications_enabled",R.string.diagnostics_notifications,null);result.put("event_channel_enabled",R.string.diagnostics_event_channel,null);}
        try{result.put("battery_optimization",R.string.diagnostics_battery,context.getSystemService(PowerManager.class).isIgnoringBatteryOptimizations(context.getPackageName())?"exempt":"enabled");}
        catch(RuntimeException failure){result.put("battery_optimization",R.string.diagnostics_battery,"unknown");}
        if(service!=null){
            PermissionReadiness.KeepAliveReadiness kr=service.keepAliveReadiness();
            result.put("rom_vendor",R.string.diagnostics_rom_vendor,kr.vendor);
            if(kr.isMiui()){
                result.put("miui_autostart",R.string.diagnostics_miui_autostart,kr.autoStartState.name().toLowerCase(Locale.ROOT));
                result.put("miui_battery_policy",R.string.diagnostics_miui_battery_policy,kr.miuiBatteryPolicyConfirmed?"confirmed_unrestricted":"pending");
            }
            ProcessExitMonitor.AbnormalKill kill=service.lastAbnormalKill();
            result.put("last_abnormal_exit",R.string.diagnostics_last_abnormal_exit,kill==null?"none":kill.summaryText());
        }
        RemoteCall call=service==null?null:service.call;
        String phase=service==null?"unknown":call==null?"none":call.phase;
        switch(phase){case "none":case "PREPARING":case "START_MAY_HAVE_RUN":case "ACTIVE":case "ENDING":case "TERMINAL":break;default:phase="unknown";}
        result.put("local_call_phase",R.string.diagnostics_call,phase);
        populateControllerFacts(
            result,
            service==null?null:service.arbiter(),
            service==null?null:service.localVowifi(),
            service==null?null:service.notificationStore()
        );
        LocalNotificationStore notifyStore=service==null?null:service.localNotificationStore();
        if(notifyStore!=null){
            LocalNotificationStore.Snapshot ns=notifyStore.snapshot();
            result.put("outbound_notifications",R.string.diagnostics_outbound_notify,
                "TG:"+(ns.telegram.enabled?"on":"off")+" / Email:"+(ns.email.enabled?"on":"off")
                    +(ns.forwardRemoteEvents?" (+remote)":""));
        }
        result.put("unread_attention",R.string.diagnostics_unread_attention,
            String.format(Locale.ROOT,"%d / %d",
                service==null?0:service.missedCallCount(),
                service==null?0:service.unreadSmsCount()));
        return result;
    }
    static void populateControllerFacts(AgentDiagnostics result,UsbReaderArbiter arbiter,
                                        LocalVowifiController lv,LocalEsimNotificationStore esimStore){
        int localReaders=0,remoteReaders=0,errorReaders=0;
        if(arbiter!=null){
            for(UsbReaderArbiter.ReaderSnapshot snap:arbiter.snapshots()){
                if(snap.state==UsbReaderArbiter.ReaderState.LOCAL_OWNED)localReaders++;
                else if(snap.state==UsbReaderArbiter.ReaderState.REMOTE_SHARED)remoteReaders++;
                else if(snap.state==UsbReaderArbiter.ReaderState.ERROR_RECOVERY)errorReaders++;
            }
        }
        result.put("arbiter_readers",R.string.diagnostics_arbiter_summary,
            String.format(Locale.ROOT,"%d / %d / %d",localReaders,remoteReaders,errorReaders));
        String lvSummary="stopped";
        int localCalls=0,localSms=0;
        if(lv!=null){
            LocalVowifiController.State st=lv.state();
            lvSummary=st.registrationState.name().toLowerCase(Locale.ROOT);
            if(st.reconnecting&&st.reconnectAttempt>0)lvSummary+=" (retry #"+st.reconnectAttempt+")";
            else if(!st.failedLayer.isEmpty())lvSummary+=" ("+st.failedLayer+")";
            localCalls=st.callHistory.size();
            localSms=st.smsMessages.size();
        }
        result.put("local_vowifi_state",R.string.diagnostics_local_vowifi,lvSummary);
        int retainedEsim=esimStore==null?0:esimStore.listNotifications("").size();
        result.put("retained_esim_notifications",R.string.diagnostics_retained_esim,retainedEsim);
        result.put("local_history_counts",R.string.diagnostics_local_history,
            String.format(Locale.ROOT,"%d / %d",localCalls,localSms));
    }
    private static String hostedLineDiagnosticValue(AgentService service){
        if(service==null)return "unknown";
        if(!service.publishLocalLines())return "none";
        if(!service.isHostedTelephonyNegotiated())return "not_negotiated";
        HostedTelephonyWire.HostedLineAckStatus ack=service.hostedLineAckStatus();
        if(ack==null)return "pending";
        if(ack.hasConflict)return "conflict ("+(ack.primaryProblemCode.isEmpty()?"card_identity_ambiguous":ack.primaryProblemCode)+")";
        if(ack.hasRejection)return "rejected ("+(ack.primaryProblemCode.isEmpty()?"hosted_line_rejected":ack.primaryProblemCode)+")";
        return ack.lines.isEmpty()?"withdrawn":"ready";
    }
    private static Object hostedOutboxPendingCount(AgentService service){
        if(service==null)return null;
        LocalVowifiController lv=service.localVowifi();
        if(lv==null||lv.inboundSmsOutbox()==null)return 0;
        return lv.inboundSmsOutbox().pendingCount();
    }
    static String version(Context context){
        try{PackageInfo info=context.getPackageManager().getPackageInfo(context.getPackageName(),0);return context.getString(R.string.version_label,info.versionName,info.getLongVersionCode());}
        catch(PackageManager.NameNotFoundException failure){return context.getString(R.string.unknown);}
    }
    private static String network(Context context){
        try{
            ConnectivityManager manager=context.getSystemService(ConnectivityManager.class);
            android.net.Network network=manager.getActiveNetwork();if(network==null)return "none";
            NetworkCapabilities capabilities=manager.getNetworkCapabilities(network);if(capabilities==null)return "unknown";
            if(capabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN))return "vpn";
            if(capabilities.hasTransport(NetworkCapabilities.TRANSPORT_WIFI))return "wifi";
            if(capabilities.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR))return "cellular";
            if(capabilities.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET))return "ethernet";
            return "other";
        }catch(RuntimeException failure){return "unknown";}
    }
    String display(Context context){
        StringBuilder result=new StringBuilder();
        for(Map.Entry<String,Object> item:facts.entrySet()){
            if(result.length()>0)result.append("\n\n");
            result.append(context.getString(labels.get(item.getKey()))).append("\n").append(displayValue(context,item.getValue()));
        }
        return result.toString();
    }
    private static String displayValue(Context context,Object value){
        if(value==JSONObject.NULL||value.equals("unknown"))return context.getString(R.string.diagnostics_unknown);
        if(value instanceof Boolean)return context.getString((Boolean)value?R.string.diagnostics_yes:R.string.diagnostics_no);
        switch(String.valueOf(value)){
            case "none":return context.getString(R.string.diagnostics_none);
            case "enabled":return context.getString(R.string.diagnostics_enabled);
            case "exempt":return context.getString(R.string.diagnostics_exempt);
            case "wifi":return "Wi-Fi";
            case "vpn":return "VPN";
            case "cellular":return context.getString(R.string.cellular);
            default:return String.valueOf(value);
        }
    }
    String share(){try{return new JSONObject(facts).toString(2);}catch(org.json.JSONException failure){throw new IllegalStateException("Diagnostic snapshot could not be encoded",failure);}}
}
