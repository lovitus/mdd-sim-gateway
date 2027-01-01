package com.lovitus.mddagent;

import org.json.*;
import java.util.concurrent.*;
import java.util.concurrent.atomic.AtomicBoolean;

final class RemoteCall {
    final CallPlan plan;
    private final AgentService service;
    private final GatewayApi api;
    private final ExecutorService io;
    private final String origin,pin;
    private final AtomicBoolean ending=new AtomicBoolean(),checking=new AtomicBoolean(),watching=new AtomicBoolean();
    private int reconcileAttempts;
    private ScheduledFuture<?> reconcileTimer;
    private ScheduledFuture<?> activeWatch;
    android.os.PowerManager.WakeLock wake;
    volatile NativeAudio audio;
    volatile WebRtcCallerAudio webrtcAudio;
    volatile String selectedTransportTier="";
    volatile UiText state=UiText.of(R.string.call_preparing);
    volatile UiText toneState=UiText.EMPTY;
    private final AtomicBoolean sendingTone=new AtomicBoolean();
    private volatile UiText preparationFailure=UiText.EMPTY;
    private volatile int mediaEndReason;
    private volatile int preparationStage=R.string.layer_card;
    volatile String session="",phase="PREPARING";
    volatile String admissionId="",ownerLeaseId="",resolvedCallId="";
    private volatile String releasedSession="";
    private volatile String releasedAdmission="";
    volatile boolean submitted,ended;
    private volatile boolean admissionRejected,admissionAccepted;
    private volatile boolean endDispatched;
    private boolean retired,retiring;
    private volatile boolean invalidated;
    private volatile boolean starting;
    RemoteCall(AgentService s,GatewayApi a,CallPlan p,ExecutorService executor){
        service=s;api=a;plan=p;io=executor;origin=a.endpoint.origin;pin=a.endpoint.fingerprint;starting=true;
    }
    boolean ownsRecord(){return !invalidated&&service.ownsCall(this);}
    boolean hasLiveAudio(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null&&!rtc.isClosed())return true;
        NativeAudio cur=audio;
        return cur!=null&&!cur.closed;
    }
    boolean isAudioActive(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null&&!rtc.isClosed())return rtc.isActive();
        NativeAudio cur=audio;
        return cur!=null&&cur.active&&!cur.closed;
    }
    boolean isAudioMuted(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null&&!rtc.isClosed())return rtc.isMuted();
        NativeAudio cur=audio;
        return cur!=null&&!cur.closed&&cur.muted;
    }
    boolean isAudioSpeaker(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null&&!rtc.isClosed())return rtc.speakerEnabled();
        NativeAudio cur=audio;
        return cur!=null&&!cur.closed&&cur.speakerEnabled();
    }
    UiText audioDescription(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null)return rtc.description();
        NativeAudio cur=audio;
        return cur==null?UiText.of(R.string.audio_off):cur.description();
    }
    void toggleMute(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null&&!rtc.isClosed()){rtc.mute();return;}
        NativeAudio cur=audio;
        if(cur!=null&&!cur.closed)cur.mute();
    }
    void toggleSpeaker(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null&&!rtc.isClosed()){rtc.speaker();return;}
        NativeAudio cur=audio;
        if(cur!=null&&!cur.closed)cur.speaker();
    }
    void networkChanged(){
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null&&rtc.isActive()){rtc.requestIceRestart("network_changed");return;}
        NativeAudio cur=audio;
        if(cur!=null)cur.networkChanged();
    }
    private void closeAllAudio(){
        NativeAudio cur=audio;
        if(cur!=null)cur.close();
        WebRtcCallerAudio rtc=webrtcAudio;
        if(rtc!=null)rtc.close();
    }
    boolean busy(){return starting||hasLiveAudio();}
    void invalidate(){
        invalidated=true;ended=true;
        synchronized(this){
            if(reconcileTimer!=null){reconcileTimer.cancel(false);reconcileTimer=null;}
            if(activeWatch!=null){activeWatch.cancel(false);activeWatch=null;}
        }
        api.cancel(this);closeAllAudio();service.microphoneFinished(this);
    }
    private NativeAudio createNativeAudio()throws Exception{
        return new NativeAudio(service,api,service.loop,service.callerHardwareAudioEnabled(),new NativeAudio.Events(){
            public void state(int label){if(!ended&&ownsRecord())service.changed();}
            public void ended(int reason){
                if(!ownsRecord())return;
                if(admissionRejected){finishPreparationAsync();return;}
                synchronized(RemoteCall.this){
                    if(!ended){
                        if(submitted)mediaEndReason=reason;
                        else preparationFailure=UiText.of(R.string.call_preflight_failed,UiText.of(R.string.layer_media),audio==null?UiText.of(reason):audio.failureDescription());
                    }
                    ended=true;
                }
                api.cancel(RemoteCall.this);
                state=submitted?UiText.of(R.string.call_reason,UiText.of(R.string.call_audio_stopped),UiText.of(reason)):preparationFailure;
                service.callAudioEnded(RemoteCall.this);
            }
        });
    }
    static boolean allowsCoreWssFallback(JSONObject admission){
        if(admission==null)return false;
        if(admission.optBoolean("peer_encryption_required",false))return false;
        JSONArray allowed=admission.optJSONArray("allowed_transports");
        if(allowed==null||allowed.length()==0)return true;
        for(int i=0;i<allowed.length();i++){
            if("core_wss".equals(allowed.optString(i).trim()))return true;
        }
        return false;
    }
    private void requireOwner(){if(!ownsRecord())throw new IllegalStateException("Call owner was replaced");}
    void start(){io.execute(()->{try{
        if(ended){finishPreparation();return;}
        JSONObject fresh=api.exactLine(plan.line,plan.card,service.snapshotLine(plan.line));if(plan.incoming==null)GatewayApi.requireReady(fresh,plan.mode+"_call");
        if(plan.incoming==null&&!UiLabels.canDialOutbound(fresh)){
            throw new GatewayApi.Failure(403,Json.obj("code","grant_revoked","layer","authorization","dispatch_state","not_dispatched","dispatched",false,"line_id",plan.line,"capability","dial_outbound"));
        }
        if(plan.incoming!=null&&!UiLabels.canAnswerIncoming(fresh)){
            throw new GatewayApi.Failure(403,Json.obj("code","grant_revoked","layer","authorization","dispatch_state","not_dispatched","dispatched",false,"line_id",plan.line,"capability","answer_incoming"));
        }
        String requiredMediaPolicy=UiLabels.lineMediaPrivacyPolicy(fresh,api.isMember());
        if(UiLabels.MEDIA_PRIVACY_RELAY_ONLY.equalsIgnoreCase(plan.mediaPrivacyPolicy)){
            requiredMediaPolicy=UiLabels.MEDIA_PRIVACY_RELAY_ONLY;
        }
        requireOwner();if(ended){finishPreparation();return;}
        preparationStage=R.string.layer_media;
        if(plan.hosted){
            JSONObject admission=api.json("POST",plan.admissionPath(),plan.admissionPrepareBody("android-"+service.processGeneration(),requiredMediaPolicy),this);
            admissionId=admission.getString("admission_id");
            session=admission.getString("media_session_id");
            ownerLeaseId=admission.getString("owner_lease_id");
            String admCallId=admission.optString("call_id").trim();
            if(!admCallId.isEmpty())resolvedCallId=admCallId;
            if(UiLabels.MEDIA_PRIVACY_RELAY_ONLY.equalsIgnoreCase(requiredMediaPolicy)){
                admission.put("media_privacy_policy",UiLabels.MEDIA_PRIVACY_RELAY_ONLY);
            }
            if(ended){finishPreparation();return;}

            String sigGrant=admission.optString("signaling_grant").trim();
            String sigPath=admission.optString("signaling_ws_path").trim();
            boolean useWebRtc=false;
            if(!sigGrant.isEmpty()&&!sigPath.isEmpty()){
                java.util.concurrent.atomic.AtomicReference<WebRtcCallerAudio> rtcRef=new java.util.concurrent.atomic.AtomicReference<>();
                WebRtcCallerAudio rtc=new WebRtcCallerAudio(service,api,io,service.webRtcEngineClient(),
                    service.callerHardwareAudioEnabled(),new WebRtcCallerAudio.Events(){
                        public void state(int label){if(!ended&&ownsRecord())service.changed();}
                        public void ended(int reason){
                            if(!ownsRecord()||webrtcAudio!=rtcRef.get())return;
                            if(admissionRejected){finishPreparationAsync();return;}
                            synchronized(RemoteCall.this){
                                if(!ended){
                                    if(submitted)mediaEndReason=reason;
                                    else preparationFailure=UiText.of(R.string.call_preflight_failed,UiText.of(R.string.layer_media),UiText.of(reason));
                                }
                                ended=true;
                            }
                            api.cancel(RemoteCall.this);
                            state=submitted?UiText.of(R.string.call_reason,UiText.of(R.string.call_audio_stopped),UiText.of(reason)):preparationFailure;
                            service.callAudioEnded(RemoteCall.this);
                        }
                    });
                rtcRef.set(rtc);
                webrtcAudio=rtc;
                if(ended){rtc.close();finishPreparation();return;}
                try{
                    rtc.prepare(admission,10_000L).get(14,TimeUnit.SECONDS);
                    useWebRtc=true;
                    selectedTransportTier=rtc.selectedTier();
                }catch(Exception rtcFail){
                    webrtcAudio=null;
                    rtc.disposeTransportOnly();
                    if(ended||!ownsRecord()){finishPreparation();return;}
                    if(!allowsCoreWssFallback(admission)){
                        throw new java.io.IOException("peer_encryption_required: WebRTC preflight failed and Core WSS fallback is forbidden",rtcFail);
                    }
                    // Zero-redial fallback_wss preserving call_id, admissionId, and plan.operation!
                    JSONObject fb=api.json("POST",plan.admissionActionsPath(admissionId),
                        plan.admissionFallbackWssBody(ownerLeaseId,Json.id(),"webrtc_preflight_failed"),this);
                    if(ended||!ownsRecord()){finishPreparation();return;}
                    String fbSession=fb.optString("media_session_id").trim();
                    if(!fbSession.isEmpty())session=fbSession;
                    String fbTicket=fb.optString("initial_ticket").trim();
                    if(fbTicket.isEmpty())throw new java.io.IOException("Fallback WSS initial ticket missing");
                    audio=createNativeAudio();
                    audio.prepare(fb,fbTicket).get(22,TimeUnit.SECONDS);
                    selectedTransportTier="core_wss";
                }
            }else{
                String initialTicket=admission.getString("initial_ticket");
                if(initialTicket.isEmpty())throw new java.io.IOException("Hosted media initial ticket missing");
                audio=createNativeAudio();
                if(ended){audio.close();finishPreparation();return;}
                audio.prepare(admission,initialTicket).get(22,TimeUnit.SECONDS);
                selectedTransportTier="core_wss";
            }

            synchronized(this){
                phase="START_MAY_HAVE_RUN";
                boolean audioClosed=useWebRtc?(webrtcAudio==null||webrtcAudio.isClosed()):(audio==null||audio.closed);
                if(!ownsRecord()||!CallRecovery.mayDispatch(phase,ended)||audioClosed){ended=true;finishPreparationAsync();return;}
                submitted=true;
            }
            state=UiText.of(R.string.call_dispatching);service.changed();
            JSONObject result=api.json("POST",plan.admissionCommitPath(admissionId),plan.admissionCommitBody(ownerLeaseId),this);
            String commitState=result.optString("state");
            if("uncertain".equals(commitState)){
                state=UiText.of(R.string.call_result_unknown);
                service.reconcileSoon(this);
                return;
            }
            if(!"active".equals(commitState)||!admissionId.equals(result.optString("admission_id"))){
                throw new java.io.IOException("Hosted call admission commit identity unavailable");
            }
            admissionAccepted=true;
            boolean activate;synchronized(this){activate=ownsRecord()&&!ended&&!retired;if(activate){phase="ACTIVE";state=UiText.of(R.string.call_request_accepted);}}
            if(activate){
                if(useWebRtc&&webrtcAudio!=null)webrtcAudio.markActive();
                else if(audio!=null)audio.markActive();
                startHostedWatch();
            }else if(ownsRecord()&&ended){
                service.controlIO.execute(()->{if(!endDispatched&&!phase.equals("TERMINAL"))hangup();});
            }
            return;
        }
        audio=createNativeAudio();
        if(ended){audio.close();finishPreparation();return;}
        requireOwner();
        JSONObject lease=api.json("POST",plan.leases(),plan.lease(),this);session=lease.getString("session_id");
        if(ended){finishPreparation();return;}
        audio.prepare(lease,plan.id).get(22,TimeUnit.SECONDS);
        synchronized(this){phase="START_MAY_HAVE_RUN";if(!ownsRecord()||!CallRecovery.mayDispatch(phase,ended)||audio.closed){ended=true;finishPreparationAsync();return;}submitted=true;}
        state=UiText.of(R.string.call_dispatching);service.changed();
        JSONObject result=api.json("POST",plan.startPath(),plan.start(session),this);
        if(plan.mode.equals("vowifi")&&(!result.optBoolean("accepted")||!"active".equals(result.optString("code"))||!plan.id.equals(result.optString("call_id"))||!plan.operation.equals(result.optString("operation_id"))))throw new java.io.IOException("Call admission response identity unavailable");
        admissionAccepted=true;
        // A late response must not reactivate audio after the user has hung up.
        boolean activate;synchronized(this){activate=ownsRecord()&&!ended&&!retired;if(activate){phase="ACTIVE";state=UiText.of(R.string.call_request_accepted);}}
        if(activate){
            audio.markActive();
            if(plan.mode.equals("cellular"))startCellularWatch();
        }
        else if(ownsRecord()&&ended)service.controlIO.execute(()->{if(!endDispatched&&!phase.equals("TERMINAL"))hangup();});
    }catch(Exception e){
        UiText detail=UiLabels.failureUiText(e);
        if(submitted&&CallRecovery.rejectedAdmission(plan,e)){
            synchronized(this){admissionRejected=true;phase="REJECTED";preparationFailure=UiText.of(R.string.call_reason,UiText.of(R.string.call_not_admitted),detail);}
        }
        synchronized(this){if(!submitted&&preparationFailure.empty()&&!ended){UiText reason=audio!=null&&audio.closedReason!=R.string.audio_off?audio.failureDescription():null;preparationFailure=UiText.of(R.string.call_preflight_failed,UiText.of(preparationStage),reason==null?detail:reason);}}
        closeAllAudio();service.microphoneFinished(this);
        if(!submitted||admissionRejected)finishPreparation();else if(ownsRecord()&&!ending.get()){state=UiText.of(R.string.call_result_unknown);service.reconcileSoon(this);}
    }finally{starting=false;service.changed();}});}
    private void startCellularWatch(){
        synchronized(this){
            if(invalidated||ended||retired||activeWatch!=null)return;
            try{
                activeWatch=service.loop.scheduleWithFixedDelay(this::watchCellularTick,3,3,TimeUnit.SECONDS);
            }catch(RejectedExecutionException ignored){}
        }
    }
    private void startHostedWatch(){
        synchronized(this){
            if(invalidated||ended||retired||activeWatch!=null)return;
            try{
                activeWatch=service.loop.scheduleWithFixedDelay(this::watchHostedTick,3,3,TimeUnit.SECONDS);
            }catch(RejectedExecutionException ignored){}
        }
    }
    void watchHostedTick(){
        if(!ownsRecord()||ended||retired||ending.get()||!admissionAccepted||!plan.hosted||admissionId.isEmpty())return;
        if(!watching.compareAndSet(false,true))return;
        try{
            io.execute(()->{
                try{pollHostedStatusOnce();}
                finally{watching.set(false);}
            });
        }catch(RejectedExecutionException ignored){
            watching.set(false);
        }
    }
    void pollHostedStatusOnce(){
        if(!ownsRecord()||ended||retired||ending.get()||!admissionAccepted||!plan.hosted||admissionId.isEmpty())return;
        if(!authorized())return;
        try{
            JSONObject snap=api.json("GET",plan.admissionItemPath(admissionId),null);
            if(!ownsRecord()||ended||retired||ending.get())return;
            String rowState=snap.optString("state");
            String rowPhase=snap.optString("call_phase");
            if("ended".equals(rowState)||"failed".equals(rowState)||"expired".equals(rowState)
                    ||"ended".equals(rowPhase)||"ended_reconciled".equals(rowPhase)){
                cancelCellularWatch();
                synchronized(this){ended=true;phase="TERMINAL";}
                closeAllAudio();
                service.microphoneFinished(this);
                retire(UiText.of(R.string.call_remote_ended));
            }
        }catch(GatewayApi.Failure notFound){
            if(notFound.status==404){
                cancelCellularWatch();
                synchronized(this){ended=true;phase="TERMINAL";}
                closeAllAudio();
                service.microphoneFinished(this);
                retire(UiText.of(R.string.call_remote_ended));
            }
        }catch(Exception ignored){
        }
    }
    private void cancelCellularWatch(){
        synchronized(this){
            if(activeWatch!=null){activeWatch.cancel(false);activeWatch=null;}
        }
    }
    static int mapCellularCallState(String callState,String phase){
        String effective=(callState==null||callState.trim().isEmpty())
            ?(phase==null?"":phase.trim()):callState.trim();
        switch(effective.toLowerCase(java.util.Locale.ROOT)){
            case "dialing":return R.string.call_history_dialing;
            case "ringing_out":
            case "ringing":return R.string.call_history_ringing;
            case "active":return R.string.state_active;
            default:return 0;
        }
    }
    static boolean isCellularRowTerminal(String callState,String phase){
        String p=phase==null?"":phase.trim().toLowerCase(java.util.Locale.ROOT);
        String cs=callState==null?"":callState.trim().toLowerCase(java.util.Locale.ROOT);
        return "ended".equals(p)||"terminal".equals(p)||"failed".equals(p)||"idle".equals(cs);
    }
    void watchCellularTick(){
        if(!ownsRecord()||ended||retired||ending.get()||!admissionAccepted||!plan.mode.equals("cellular"))return;
        if(!watching.compareAndSet(false,true))return;
        try{
            io.execute(()->{
                try{pollCellularStatusOnce();}
                finally{watching.set(false);}
            });
        }catch(RejectedExecutionException ignored){
            watching.set(false);
        }
    }
    void pollCellularStatusOnce(){
        if(!ownsRecord()||ended||retired||ending.get()||!admissionAccepted||!plan.mode.equals("cellular"))return;
        if(!authorized())return;
        try{
            JSONObject status=api.json("GET",plan.prefix()+"status",null);
            if(!ownsRecord()||ended||retired||ending.get())return;
            JSONArray rows=Json.array(status,"sessions");
            JSONObject matched=null;
            for(int i=0;i<rows.length();i++){
                JSONObject row=rows.optJSONObject(i);
                if(row!=null&&session.equals(row.optString("session_id"))&&plan.id.equals(row.optString("call_id"))){
                    matched=row;
                    break;
                }
            }
            if(matched!=null){
                String rowPhase=matched.optString("phase");
                String rowCallState=matched.optString("call_state");
                if(isCellularRowTerminal(rowCallState,rowPhase)){
                    cancelCellularWatch();
                    synchronized(this){ended=true;}
                    NativeAudio currentAudio=audio;
                    if(currentAudio!=null)currentAudio.close();
                    service.microphoneFinished(this);
                    reconcile(true);
                    return;
                }
                int mapped=mapCellularCallState(rowCallState,rowPhase);
                if(mapped!=0&&state.resource!=mapped){
                    state=UiText.of(mapped);
                    service.changed();
                }
                return;
            }
            JSONObject history=api.json("GET","/v1/calls?line_id="+CallPlan.encode(plan.line)+"&transport=cellular&limit=20",null);
            if(!ownsRecord()||ended||retired||ending.get())return;
            if(hasEndedHistoryRecord(history)){
                cancelCellularWatch();
                synchronized(this){ended=true;phase="TERMINAL";}
                NativeAudio currentAudio=audio;
                if(currentAudio!=null)currentAudio.close();
                service.microphoneFinished(this);
                retire(UiText.of(R.string.call_remote_ended));
            }
        }catch(Exception ignored){
            // Transient poll failure leaves live call intact; next scheduled tick or audio close will re-check.
        }
    }
    private boolean hasEndedHistoryRecord(JSONObject history){
        JSONArray records=Json.array(history,"calls");
        String altId=resolvedCallId==null?"":resolvedCallId.trim();
        for(int i=0;i<records.length();i++){
            JSONObject record=records.optJSONObject(i);
            if(record!=null&&plan.mode.equals("vowifi")&&plan.incoming!=null&&record.optString("status").equals("failed"))continue;
            if(record==null)continue;
            String recCallId=record.optString("call_id");
            boolean callMatches=plan.id.equals(recCallId)||(!altId.isEmpty()&&altId.equals(recCallId));
            if(callMatches&&plan.line.equals(record.optString("line_id"))
                &&plan.mode.equals(record.optString("transport"))&&!record.isNull("ended_at")&&!record.optString("ended_at").isEmpty()){
                return true;
            }
        }
        return false;
    }
    boolean canDismissUnavailable(){
        if(!ownsRecord()||retired||starting||hasLiveAudio())return false;
        int r=state.resource;
        return r==R.string.call_evidence_unavailable
            ||r==R.string.call_no_evidence
            ||r==R.string.call_no_active_evidence
            ||r==R.string.call_owner_changed
            ||r==R.string.call_login_required;
    }
    void dismissUnavailable(){
        if(!canDismissUnavailable())return;
        cancelCellularWatch();
        synchronized(this){ended=true;phase="TERMINAL";}
        retire(UiText.EMPTY);
    }
    private void finishPreparationAsync(){io.execute(this::finishPreparation);}
    private void finishPreparation(){
        retire(preparationFailure.empty()?UiText.of(R.string.call_not_started):preparationFailure);
    }
    private boolean authorized(){return service.ownsCall(this)&&origin.equals(api.endpoint.origin)&&pin.equals(api.endpoint.fingerprint);}
    void reconcile(){reconcile(true);}
    private void reconcile(boolean reset){if(!ownsRecord()||!checking.compareAndSet(false,true))return;
        synchronized(this){if(retired){checking.set(false);return;}if(reset){reconcileAttempts=0;if(reconcileTimer!=null)reconcileTimer.cancel(false);}reconcileAttempts++;}
        io.execute(()->{boolean retry=true;try{
        if(!ownsRecord()){retry=false;return;}
        if(!authorized()){retry=false;state=UiText.of(R.string.call_owner_changed);return;}
        if(admissionRejected){finishPreparation();return;}
        if(phase.equals("PREPARING")&&!submitted){finishPreparation();return;}
        if(phase.equals("TERMINAL")){retire(UiText.of(R.string.call_ended));return;}
        if(plan.hosted){
            if(admissionId.isEmpty()){state=UiText.of(R.string.call_no_evidence);return;}
            JSONObject snap=null;
            boolean admissionGone=false;
            try{
                snap=api.json("GET",plan.admissionItemPath(admissionId),null);
            }catch(GatewayApi.Failure notFound){
                if(notFound.status==404){
                    admissionGone=true;
                }else{
                    throw notFound;
                }
            }
            if(!ownsRecord()){retry=false;return;}
            if(admissionRejected){finishPreparation();return;}
            if(admissionGone){
                try{
                    JSONObject history=api.json("GET","/v1/calls?line_id="+CallPlan.encode(plan.line)+"&transport=vowifi&limit=100",null);
                    if(!ownsRecord()){retry=false;return;}
                    if(hasEndedHistoryRecord(history)){
                        cancelCellularWatch();
                        closeAllAudio();
                        service.microphoneFinished(this);
                        phase="TERMINAL";
                        retire(UiText.of(!endDispatched?R.string.call_remote_ended:R.string.call_ended));
                        return;
                    }
                }catch(Exception ignored){
                    // Fall through to bounded retry / explicit evidence-unavailable handling below.
                }
                if(!hasLiveAudio()&&!starting&&admissionAccepted&&reconcileAttempts<2){
                    // Allow one short retry in case durable /v1/calls history is still committing.
                    state=UiText.of(R.string.call_end_unconfirmed);
                    return;
                }
                retry=false;
                state=UiText.of(R.string.call_evidence_unavailable);
                return;
            }
            String rowState=snap.optString("state");
            String rowPhase=snap.optString("call_phase");
            boolean observedHostedActive="active".equals(rowState)||"uncertain".equals(rowState)||"starting".equals(rowState);
            boolean terminalHosted="ended".equals(rowState)||"failed".equals(rowState)||"expired".equals(rowState)
                ||"ended".equals(rowPhase)||"ended_reconciled".equals(rowPhase);
            state=UiText.of(R.string.call_remote_state,UiLabels.unconfirmedCallState(rowPhase.isEmpty()?rowState:rowPhase));
            if(terminalHosted){
                cancelCellularWatch();
                closeAllAudio();
                service.microphoneFinished(this);
                phase="TERMINAL";
                retire(UiText.of(!endDispatched?R.string.call_remote_ended:R.string.call_ended));
                return;
            }
            if(!hasLiveAudio()&&!starting&&!observedHostedActive){
                JSONObject history=api.json("GET","/v1/calls?line_id="+CallPlan.encode(plan.line)+"&transport=vowifi&limit=100",null);
                if(!ownsRecord()){retry=false;return;}
                if(hasEndedHistoryRecord(history)){
                    cancelCellularWatch();
                    phase="TERMINAL";
                    retire(UiText.of(R.string.call_ended));
                }
            }
            return;
        }
        JSONObject status=api.json("GET",plan.mode.equals("cellular")?plan.prefix()+"status":"/v1/lines/"+CallPlan.encode(plan.line)+"/vowifi/status",null);
        if(!ownsRecord()){retry=false;return;}
        if(admissionRejected){finishPreparation();return;}
        boolean observedActive=false;
        if(plan.mode.equals("cellular")){
            JSONArray rows=Json.array(status,"sessions");boolean found=false;
            for(int i=0;i<rows.length();i++){
                JSONObject row=rows.optJSONObject(i);
                if(row!=null&&session.equals(row.optString("session_id"))&&plan.id.equals(row.optString("call_id"))){
                    found=true;
                    String rowPhase=row.optString("phase");
                    String rowCallState=row.optString("call_state");
                    observedActive=!isCellularRowTerminal(rowCallState,rowPhase);
                    String stateCode=rowCallState.isEmpty()?rowPhase:rowCallState;
                    state=UiText.of(R.string.call_remote_state,UiLabels.unconfirmedCallState(stateCode));
                    break;
                }
            }
            if(!found)state=UiText.of(R.string.call_no_evidence);
            else if(!observedActive){
                cancelCellularWatch();
                synchronized(this){ended=true;}
                NativeAudio currentAudio=audio;
                if(currentAudio!=null)currentAudio.close();
                service.microphoneFinished(this);
            }
        }else{
            JSONObject active=status.optJSONObject("active_call");
            observedActive=active!=null&&plan.id.equals(active.optString("call_id"))||
                plan.id.equals(Json.object(status,"pending_incoming_call").optString("call_id"));
            state=UiText.of(plan.incoming!=null&&!admissionAccepted?R.string.call_admission_unknown:active!=null&&plan.id.equals(active.optString("call_id"))?R.string.call_still_active:R.string.call_no_active_evidence);
        }
        // Shared display history may contain a losing answer's failed/ended row.
        // It cannot override live ownership or retire an answer still in flight.
        boolean cellularRemoteEndCheck=plan.mode.equals("cellular")&&admissionAccepted&&!observedActive;
        if(((audio==null||audio.closed)||cellularRemoteEndCheck)&&!starting&&!observedActive){
            JSONObject history=api.json("GET","/v1/calls?line_id="+CallPlan.encode(plan.line)+"&transport="+plan.mode+"&limit=100",null);
            if(!ownsRecord()){retry=false;return;}
            if(admissionRejected){finishPreparation();return;}
            if(hasEndedHistoryRecord(history)){
                cancelCellularWatch();
                NativeAudio currentAudio=audio;
                if(currentAudio!=null)currentAudio.close();
                phase="TERMINAL";
                retire(UiText.of(cellularRemoteEndCheck&&!endDispatched?R.string.call_remote_ended:R.string.call_ended));
            }
        }
    }catch(Exception e){if(admissionRejected){finishPreparation();}else{state=UiText.of(R.string.call_check_failed);if(e instanceof GatewayApi.Failure){GatewayApi.Failure gf=(GatewayApi.Failure)e;int status=gf.status;if(status==401){retry=false;state=UiText.of(R.string.call_login_required);}else if(status==403){retry=false;state=UiLabels.failureUiText(gf);}else if(status==404){retry=false;state=UiText.of(R.string.call_evidence_unavailable);}}}}
        finally{checking.set(false);service.changed();synchronized(this){if(retry&&ownsRecord()&&!retired&&!phase.equals("TERMINAL")&&!hasLiveAudio()&&reconcileAttempts<6){try{reconcileTimer=service.loop.schedule(()->reconcile(false),Math.min(30,1L<<reconcileAttempts),TimeUnit.SECONDS);}catch(RejectedExecutionException ignored){}}}}});}
    void hangup(){
        if(!service.ownsCall(this)){closeAllAudio();service.microphoneFinished(this);return;}
        if(!authorized()){state=UiText.of(R.string.call_owner_changed);service.changed();return;}
        if(admissionRejected){service.controlIO.execute(this::finishPreparation);return;}
        if(!ending.compareAndSet(false,true))return;
        synchronized(this){ended=true;if(activeWatch!=null){activeWatch.cancel(false);activeWatch=null;}}
        api.cancel(this);closeAllAudio();service.microphoneFinished(this);
        service.controlIO.execute(()->{try{
            if(!service.ownsCall(this))return;
            if(admissionRejected){finishPreparation();return;}
            if(phase.equals("TERMINAL"))return;
            if(!submitted){state=UiText.of(R.string.call_cancel_preparing);return;}
            if(session.isEmpty()){state=UiText.of(R.string.call_missing_media);return;}
            // Incoming call IDs are shared by all ringing clients. Without our
            // exact answer receipt, /end or hosted hangup could terminate the winning client.
            if((plan.mode.equals("vowifi")||plan.hosted)&&plan.incoming!=null&&!admissionAccepted){
                release();state=UiText.of(R.string.call_admission_unknown);return;
            }
            if(plan.hosted){
                if(admissionId.isEmpty()||ownerLeaseId.isEmpty()){state=UiText.of(R.string.call_missing_media);return;}
                endDispatched=true;
                try{
                    JSONObject result=api.json("POST",plan.admissionActionsPath(admissionId),plan.admissionHangupBody(ownerLeaseId));
                    if(!service.ownsCall(this))return;
                    if(CallRecovery.terminal(plan,session,result)){phase="TERMINAL";retire(UiText.of(R.string.call_remote_ended));}
                    else state=UiText.of(R.string.call_end_unconfirmed);
                }catch(GatewayApi.Failure notFound){
                    if(notFound.status==404){
                        JSONObject history=api.json("GET","/v1/calls?line_id="+CallPlan.encode(plan.line)+"&transport=vowifi&limit=100",null);
                        if(!service.ownsCall(this))return;
                        if(hasEndedHistoryRecord(history)){phase="TERMINAL";retire(UiText.of(R.string.call_ended));return;}
                    }
                    throw notFound;
                }
                return;
            }
            endDispatched=true;
            JSONObject result=api.json("POST",plan.prefix()+(plan.mode.equals("cellular")?"hangup":"end"),plan.end(session));
            if(!service.ownsCall(this))return;
            if(CallRecovery.terminal(plan,session,result)){phase="TERMINAL";retire(UiText.of(R.string.call_remote_ended));}
            else state=UiText.of(R.string.call_end_unconfirmed);
        }catch(Exception e){if(admissionRejected)finishPreparation();else state=UiText.of(R.string.call_end_unknown);}finally{ending.set(false);service.changed();service.reconcileSoon(this);}});
    }
    private void retire(UiText message){
        if(!ownsRecord())return;
        synchronized(this){if(retired||retiring)return;retiring=true;ended=true;if(activeWatch!=null){activeWatch.cancel(false);activeWatch=null;}}
        closeAllAudio();service.microphoneFinished(this);
        if(!release()&&!phase.equals("TERMINAL")){state=preparationFailure.empty()?UiText.of(R.string.call_prepare_cleanup_unknown):UiText.of(R.string.call_reason,UiText.of(R.string.call_prepare_cleanup_unknown),preparationFailure);retiring=false;service.changed();return;}
        synchronized(this){retired=true;retiring=false;phase="TERMINAL";if(reconcileTimer!=null){reconcileTimer.cancel(false);reconcileTimer=null;}if(activeWatch!=null){activeWatch.cancel(false);activeWatch=null;}}
        // A terminal history record confirms the end, not the absence of a media failure.
        if(submitted&&mediaEndReason!=0){
            boolean closedNormally=mediaEndReason==R.string.audio_transport_closed;
            message=UiText.of(closedNormally?R.string.call_ended_audio_detail:R.string.call_reason,message,
                UiText.of(closedNormally?R.string.audio_transport_closed_confirmed:mediaEndReason));
        }
        state=message;service.clearCall(this,message);
    }
    boolean release(){
        if(plan.hosted){
            String curAdm=admissionId;
            if(curAdm.isEmpty()||curAdm.equals(releasedAdmission)||admissionAccepted)return true;
            try{
                api.json("DELETE",plan.admissionItemPath(curAdm),null);
                releasedAdmission=curAdm;
                return true;
            }catch(GatewayApi.Failure f){
                if(f.status==404||f.status==409){releasedAdmission=curAdm;return true;}
                return false;
            }catch(Exception e){
                return false;
            }
        }
        String current=session;if(current.isEmpty()||current.equals(releasedSession))return true;try{api.json("DELETE",plan.leases(),Json.obj("session_id",current));releasedSession=current;return true;}catch(Exception e){return false;}
    }
    static String safe(Exception e){Throwable c=e instanceof ExecutionException?e.getCause():e;String s=c==null?"Unavailable":c.getMessage();return s==null?"Unavailable":s.substring(0,Math.min(180,s.length()));}
    boolean canSendTone(){return ownsRecord()&&!ended&&phase.equals("ACTIVE")&&isAudioActive();}
    boolean toneBusy(){return sendingTone.get();}
    void dtmf(String signal){
        if(sendingTone.get())return;
        if(!canSendTone()||signal==null||!signal.matches("[0-9*#A-D]")){
            toneState=UiText.of(R.string.dtmf_unavailable);service.changed();return;
        }
        // Only the currently displayed request may run; never queue or retry tones.
        if(!sendingTone.compareAndSet(false,true))return;
        toneState=UiText.of(R.string.dtmf_sending,signal);service.changed();
        try{io.execute(()->{
            try{
                if(!canSendTone()){toneState=UiText.of(R.string.dtmf_unavailable);return;}
                String operation=Json.id();
                if(plan.hosted){
                    if(admissionId.isEmpty()||ownerLeaseId.isEmpty()){toneState=UiText.of(R.string.dtmf_unavailable);return;}
                    JSONObject result=api.json("POST",plan.admissionActionsPath(admissionId),plan.admissionDtmfBody(ownerLeaseId,operation,signal));
                    boolean confirmed="dtmf_sent".equals(result.optString("code"))||"active".equals(result.optString("state"));
                    toneState=confirmed?UiText.of(R.string.dtmf_accepted,signal):UiText.of(R.string.dtmf_unconfirmed);
                    return;
                }
                JSONObject body=Json.obj("operation_id",operation,"signal",signal);
                if(plan.mode.equals("cellular"))body.put("session_id",session);
                else body.put("call_id",plan.id).put("duration_ms",160);
                JSONObject result=api.json("POST",plan.prefix()+"dtmf",body);
                boolean confirmed=plan.mode.equals("cellular")
                    ?session.equals(result.optString("session_id"))&&signal.equals(result.optString("signal"))&&"cellular_dtmf_sent".equals(result.optString("code"))
                    :operation.equals(result.optString("operation_id"))&&plan.id.equals(result.optString("call_id"))&&result.optBoolean("accepted");
                toneState=confirmed?UiText.of(R.string.dtmf_accepted,signal):UiText.of(R.string.dtmf_unconfirmed);
            }catch(Exception e){toneState=UiText.of(R.string.dtmf_failed,signal,safe(e));}
            finally{sendingTone.set(false);service.changed();}
        });}catch(RejectedExecutionException e){sendingTone.set(false);toneState=UiText.of(R.string.dtmf_unavailable);service.changed();}
    }
}
