package com.lovitus.mddagent;
import okhttp3.*;
import org.json.*;
import java.io.IOException;
import java.security.*;
import java.security.cert.*;
import javax.net.ssl.*;
import java.util.concurrent.TimeUnit;
final class GatewayApi {
    private final java.util.Map<Object,Boolean> cancelled=java.util.Collections.synchronizedMap(new java.util.WeakHashMap<>());
    private final java.util.Map<Object,java.util.Set<Call>> active=new java.util.HashMap<>();
    private final java.util.Set<Call> allRequests=java.util.Collections.newSetFromMap(new java.util.IdentityHashMap<>());
    private volatile boolean closed;
    final Endpoint endpoint; final OkHttpClient http; volatile String token, csrf;
    private volatile String accountScope="";
    private volatile String accountName="";
    volatile String accountId="";
    volatile String principalId="";
    volatile String role="";
    volatile long grantRevision=0L;
    static final MediaType JSON=MediaType.get("application/json; charset=utf-8");
    GatewayApi(Endpoint e,String token,String csrf) throws Exception {
        this.endpoint=e;this.token=token;this.csrf=csrf;
        OkHttpClient.Builder b=new OkHttpClient.Builder().connectTimeout(15,TimeUnit.SECONDS).readTimeout(210,TimeUnit.SECONDS).callTimeout(220,TimeUnit.SECONDS).pingInterval(30,TimeUnit.SECONDS).retryOnConnectionFailure(false).followRedirects(false).followSslRedirects(false);
        if(!e.fingerprint.isEmpty()){
            X509TrustManager trust=new X509TrustManager(){public X509Certificate[] getAcceptedIssuers(){return new X509Certificate[0];} public void checkClientTrusted(X509Certificate[] chain,String type)throws CertificateException{throw new CertificateException("Client TLS not supported");}
                public void checkServerTrusted(X509Certificate[] chain,String type)throws CertificateException{if(chain==null||chain.length==0)throw new CertificateException("Missing server certificate");chain[0].checkValidity();if(!MessageDigest.isEqual(Json.unhex(e.fingerprint),Json.unhex(Json.sha(chain[0].getEncoded()))))throw new CertificateException("Server certificate changed");}};
            SSLContext context=SSLContext.getInstance("TLS");context.init(null,new TrustManager[]{trust},null);b.sslSocketFactory(context.getSocketFactory(),trust);
            // Explicit out-of-band certificate pin is the identity for a self-signed endpoint.
            // It applies only to this configured origin, never redirects/other destinations.
            b.hostnameVerifier((host,session)->{try{return host.equalsIgnoreCase(e.host)&&MessageDigest.isEqual(Json.unhex(e.fingerprint),Json.unhex(Json.sha(session.getPeerCertificates()[0].getEncoded())));}catch(Exception failure){return false;}});
        }
        http=b.build();
    }
    Request.Builder request(String path){if(closed)throw new IllegalStateException("Gateway connection was closed");Request.Builder b=new Request.Builder().url(endpoint.path(path)).header("Origin",endpoint.origin).header("Cache-Control","no-store");if(!token.isEmpty())b.header("X-MDD-Session",token).header("Authorization","Bearer "+token).header("Cookie","mdd_session="+token);return b;}
    JSONObject json(String method,String path,JSONObject input)throws Exception{return json(method,path,input,null);}
    JSONObject json(String method,String path,JSONObject input,Object tag)throws Exception{
        Request.Builder b=request(path).tag(tag);if(!method.equals("GET")){b.header("X-MDD-CSRF-Token",csrf);b.method(method,RequestBody.create(input==null?"{}":input.toString(),JSON));}
        Call request=http.newCall(b.build());request.timeout().timeout(tag==null?30:215,TimeUnit.SECONDS);
        synchronized(active){if(closed||tag!=null&&cancelled.containsKey(tag))throw new IOException("Operation cancelled");allRequests.add(request);if(tag!=null)active.computeIfAbsent(tag,key->new java.util.HashSet<>()).add(request);}
        try(Response r=request.execute()){
            if(r.body()==null)throw new IOException("Empty gateway response");
            okio.BufferedSource source=r.body().source(); if(source.request(2*1024*1024+1L))throw new IOException("Gateway response too large");
            String raw=source.readUtf8();
            return parseResponseBody(r.code(),raw);
        }finally{synchronized(active){allRequests.remove(request);if(tag!=null){java.util.Set<Call> owned=active.get(tag);if(owned!=null){owned.remove(request);if(owned.isEmpty())active.remove(tag);}}}}
    }
    static JSONObject parseResponseBody(int statusCode,String raw)throws IOException{
        String text=raw==null?"":raw.trim();
        boolean ok=statusCode>=200&&statusCode<300;
        if(text.isEmpty()){
            if(!ok)throw new Failure(statusCode,new JSONObject());
            return new JSONObject();
        }
        try{
            JSONObject v=new JSONObject(text);
            if(!ok)throw new Failure(statusCode,v);
            return v;
        }catch(JSONException malformed){
            if(!ok){
                String clean=text.replaceAll("\\s+"," ");
                String snippet=clean.length()>160?clean.substring(0,160):clean;
                throw new Failure(statusCode,Json.obj("code","http_"+statusCode,"detail",snippet));
            }
            throw new IOException("Invalid JSON gateway response (HTTP "+statusCode+")",malformed);
        }
    }
    void seedPrincipal(String accountId,String principalId,String username,String role,long grantRevision){
        this.accountId=accountId==null?"":accountId.trim();
        this.principalId=principalId==null?"":principalId.trim();
        if(username!=null&&!username.trim().isEmpty())this.accountName=username.trim();
        this.role=UiLabels.normalizeRole(role,this.principalId);
        if(grantRevision>0L)this.grantRevision=grantRevision;
        if(!this.principalId.isEmpty()||!this.accountName.isEmpty()){
            this.accountScope=principalScope(endpoint.origin,endpoint.fingerprint,this.accountId,this.principalId,this.accountName);
        }
    }
    void applyAuthPayload(JSONObject v,String fallbackUsername){
        if(v==null)return;
        String acct=v.optString("account_id").trim();
        String pid=v.optString("principal_id").trim();
        String user=v.optString("username").trim();
        if(user.isEmpty()&&fallbackUsername!=null)user=fallbackUsername.trim();
        String rawRole=v.optString("role").trim();
        long rev=v.optLong("grant_revision",0L);
        if(!acct.isEmpty())accountId=acct;
        else if(accountId.isEmpty())accountId="default";
        if(!pid.isEmpty())principalId=pid;
        if(!user.isEmpty())accountName=user;
        if(!rawRole.isEmpty()||!pid.isEmpty())role=UiLabels.normalizeRole(rawRole,principalId);
        else if(role.isEmpty())role="owner";
        if(rev>0L)grantRevision=rev;
        if(!principalId.isEmpty()||!accountName.isEmpty()){
            accountScope=principalScope(endpoint.origin,endpoint.fingerprint,accountId,principalId,accountName);
        }
    }
    boolean isMember(){return UiLabels.isMemberRole(role);}
    boolean isOwner(){return !isMember();}
    void login(String username,String password)throws Exception{
        JSONObject v=json("POST","/api/auth/login",Json.obj("username",username,"password",password));
        token=v.getString("token");csrf=v.getString("csrf");
        applyAuthPayload(v,username);
    }
    String authenticatedScope()throws Exception{
        if(token.isEmpty())throw new IOException("Sign in required");
        if(!accountScope.isEmpty())return accountScope;
        JSONObject status=json("GET","/api/auth/status",null);
        if(!status.optBoolean("authenticated")||!token.equals(status.optString("token"))||status.optString("username").isEmpty())throw new IOException("Authenticated account unavailable");
        // A cache namespace only, never permission to adopt a previous session's call.
        applyAuthPayload(status,status.getString("username"));
        return accountScope;
    }
    String authenticatedName()throws Exception{authenticatedScope();return accountName;}
    String authenticatedAccountId()throws Exception{authenticatedScope();return accountId.isEmpty()?"default":accountId;}
    String authenticatedPrincipalId()throws Exception{authenticatedScope();return principalId;}
    String authenticatedRole()throws Exception{authenticatedScope();return role.isEmpty()?"owner":role;}
    long authenticatedGrantRevision()throws Exception{authenticatedScope();return grantRevision;}
    static String scope(String origin,String pin,String username){return Json.sha((origin+"\n"+pin+"\n"+username).getBytes(java.nio.charset.StandardCharsets.UTF_8));}
    static String principalScope(String origin,String pin,String accountId,String principalId,String username){
        String pid=principalId==null?"":principalId.trim();
        if(!pid.isEmpty()){
            String acct=(accountId==null||accountId.trim().isEmpty())?"default":accountId.trim();
            return Json.sha((origin+"\n"+pin+"\n"+acct+"\n"+pid).getBytes(java.nio.charset.StandardCharsets.UTF_8));
        }
        return scope(origin,pin,username==null?"":username);
    }
    JSONObject usageMe()throws Exception{return json("GET","/v1/usage/me",null);}
    JSONObject exactLine(String id,String expectedCard)throws Exception{return exactLine(id,expectedCard,null);}
    JSONObject exactLine(String id,String expectedCard,JSONObject cachedAuthorizedLine)throws Exception{
        if(isMember()){
            return exactMemberLine(id,expectedCard,cachedAuthorizedLine);
        }
        JSONObject line=json("GET","/v1/catalog/lines/"+CallPlan.encode(id),null);
        if(!id.equals(line.optString("id"))||!expectedCard.equals(line.optString("card_id"))||!line.optBoolean("enabled"))throw new IOException("线路身份已变化或不可用，请重新选择");
        if(UiLabels.isAgentHostedLine(line)){
            JSONObject all=json("GET","/v1/lines",null);
            JSONObject hostedStatus=findHostedLineProjection(Json.array(all,"hosted_lines"),id);
            if(hostedStatus!=null){
                if(!hostedStatus.optString("card_id").isEmpty()&&!expectedCard.equals(hostedStatus.optString("card_id")))
                    throw new IOException("Line status identity changed");
                UiLabels.copyHostedLineFields(hostedStatus,line,true);
                UiLabels.copyGrantFields(hostedStatus,line,true);
                String hNum=UiLabels.resolveLineNumber(hostedStatus);
                if(!hNum.isEmpty())line.put("number",hNum);
            }
            JSONObject voiceRoute=findVoiceRoute(Json.array(all,"voice_routes"),id);
            if(voiceRoute!=null){
                UiLabels.copyHostedLineFields(voiceRoute,line,true);
                UiLabels.copyGrantFields(voiceRoute,line,true);
                line.put("voice_ready",voiceRoute.optBoolean("voice_ready",line.optBoolean("voice_ready",false)));
                if(voiceRoute.optBoolean("quarantined",false))line.put("quarantined",true);
                else line.remove("quarantined");
            }
            if(!line.has("number"))line.put("number",UiLabels.resolveLineNumber(line));
            ensureHostedOperations(line);
            return line;
        }
        JSONObject status=json("GET","/v1/lines/"+CallPlan.encode(id),null);
        if(!id.equals(status.optString("line_id")))throw new IOException("Line status identity changed");
        line.put("operations",Json.object(status,"operations"));
        UiLabels.copyHostedLineFields(status,line,true);
        UiLabels.copyGrantFields(status,line,true);
        String number=UiLabels.resolveLineNumber(status);
        if(number.isEmpty())number=UiLabels.resolveLineNumber(line);
        line.put("number",number);
        return line;
    }
    /**
     * Catalog-free member exact-line validation using ONLY {@code GET /v1/lines} (ZERO {@code /v1/catalog/lines}).
     * Authoritative grant presence is verified against the live {@code /v1/lines} communication projection.
     */
    private JSONObject exactMemberLine(String id,String expectedCard,JSONObject cachedAuthorizedLine)throws Exception{
        JSONObject all=json("GET","/v1/lines",null);
        long rev=all.optLong("grant_revision",0L);
        if(rev>0L)this.grantRevision=rev;
        JSONObject hostedStatus=findHostedLineProjection(Json.array(all,"hosted_lines"),id);
        JSONObject projStatus=findLineProjection(Json.array(all,"lines"),id);
        JSONObject voiceRoute=findAnyVoiceRoute(Json.array(all,"voice_routes"),id);
        if(hostedStatus==null&&projStatus==null&&voiceRoute==null){
            throw new IOException("线路身份已变化或不可用，请重新选择");
        }
        JSONObject line=(cachedAuthorizedLine!=null&&id.equals(cachedAuthorizedLine.optString("id")))
            ?new JSONObject(cachedAuthorizedLine.toString()):new JSONObject();
        line.put("id",id);
        if(!line.has("enabled"))line.put("enabled",true);
        if(hostedStatus!=null){
            if(!hostedStatus.optString("card_id").isEmpty())line.put("card_id",hostedStatus.optString("card_id"));
            if(!hostedStatus.optString("name").isEmpty())line.put("name",hostedStatus.optString("name"));
            if(hostedStatus.has("enabled"))line.put("enabled",hostedStatus.optBoolean("enabled",true));
            line.put("execution_mode","agent_hosted");
            line.put("management","host_only");
            UiLabels.copyHostedLineFields(hostedStatus,line,true);
            UiLabels.copyGrantFields(hostedStatus,line,true);
            String hNum=UiLabels.resolveLineNumber(hostedStatus);
            if(!hNum.isEmpty())line.put("number",hNum);
        }
        if(projStatus!=null){
            if(projStatus.has("operations"))line.put("operations",Json.object(projStatus,"operations"));
            if(!projStatus.optString("card_id").isEmpty())line.put("card_id",projStatus.optString("card_id"));
            if(!projStatus.optString("name").isEmpty())line.put("name",projStatus.optString("name"));
            if(projStatus.has("enabled"))line.put("enabled",projStatus.optBoolean("enabled",true));
            UiLabels.copyHostedLineFields(projStatus,line,true);
            UiLabels.copyGrantFields(projStatus,line,true);
            String pNum=UiLabels.resolveLineNumber(projStatus);
            if(!pNum.isEmpty())line.put("number",pNum);
        }
        if(voiceRoute!=null){
            if(!voiceRoute.optString("card_id").isEmpty()&&line.optString("card_id").isEmpty())
                line.put("card_id",voiceRoute.optString("card_id"));
            if("agent_hosted".equals(voiceRoute.optString("execution_kind"))
                    ||"host_only".equals(voiceRoute.optString("management_mode"))){
                line.put("execution_mode","agent_hosted");
                line.put("management","host_only");
            }
            UiLabels.copyHostedLineFields(voiceRoute,line,true);
            UiLabels.copyGrantFields(voiceRoute,line,true);
            if(voiceRoute.has("voice_ready"))line.put("voice_ready",voiceRoute.optBoolean("voice_ready",false));
            if(voiceRoute.optBoolean("quarantined",false))line.put("quarantined",true);
            else line.remove("quarantined");
        }
        if(line.optString("card_id").isEmpty()&&expectedCard!=null&&!expectedCard.isEmpty()){
            line.put("card_id",expectedCard);
        }
        if(line.optString("name").isEmpty())line.put("name",id);
        if(!line.has("number"))line.put("number",UiLabels.resolveLineNumber(line));
        if(expectedCard!=null&&!expectedCard.isEmpty()&&!expectedCard.equals(line.optString("card_id"))){
            throw new IOException("线路身份已变化或不可用，请重新选择");
        }
        if(!line.optBoolean("enabled",true)){
            throw new IOException("线路身份已变化或不可用，请重新选择");
        }
        // Fail-closed member media privacy default when omitted.
        if(line.optString("media_privacy_policy").trim().isEmpty()){
            line.put("media_privacy_policy",UiLabels.lineMediaPrivacyPolicy(line,true));
        }
        if(UiLabels.isAgentHostedLine(line)){
            ensureHostedOperations(line);
        }
        return line;
    }
    private static void ensureHostedOperations(JSONObject line)throws JSONException{
        boolean smsReady="ready".equals(line.optString("presence_state"))&&line.optBoolean("sms_ready");
        boolean voiceReady="ready".equals(line.optString("presence_state"))
            &&line.optBoolean("voice_ready")&&!line.optBoolean("quarantined");
        JSONObject ops=line.optJSONObject("operations");
        if(ops==null){ops=new JSONObject();line.put("operations",ops);}
        if(!ops.has("vowifi_sms"))ops.put("vowifi_sms",Json.obj("ready",smsReady));
        if(!ops.has("vowifi_call"))ops.put("vowifi_call",Json.obj("ready",voiceReady));
    }
    private static JSONObject findLineProjection(JSONArray lines,String lineId){
        if(lines==null||lineId==null||lineId.isEmpty())return null;
        for(int i=0;i<lines.length();i++){
            JSONObject row=lines.optJSONObject(i);
            if(row==null)continue;
            String rid=row.optString("line_id",row.optString("id"));
            if(lineId.equals(rid))return row;
        }
        return null;
    }
    private static JSONObject findHostedLineProjection(JSONArray hostedLines,String lineId){
        if(hostedLines==null||lineId==null||lineId.isEmpty())return null;
        for(int i=0;i<hostedLines.length();i++){
            JSONObject row=hostedLines.optJSONObject(i);
            if(row==null)continue;
            String rid=row.optString("line_id",row.optString("id"));
            if(lineId.equals(rid))return row;
        }
        return null;
    }
    private static JSONObject findVoiceRoute(JSONArray voiceRoutes,String lineId){
        if(voiceRoutes==null||lineId==null||lineId.isEmpty())return null;
        for(int i=0;i<voiceRoutes.length();i++){
            JSONObject row=voiceRoutes.optJSONObject(i);
            if(row==null)continue;
            if(lineId.equals(row.optString("line_id"))
                    &&("agent_hosted".equals(row.optString("execution_kind"))
                        ||"host_only".equals(row.optString("management_mode")))){
                return row;
            }
        }
        return null;
    }
    private static JSONObject findAnyVoiceRoute(JSONArray voiceRoutes,String lineId){
        if(voiceRoutes==null||lineId==null||lineId.isEmpty())return null;
        for(int i=0;i<voiceRoutes.length();i++){
            JSONObject row=voiceRoutes.optJSONObject(i);
            if(row!=null&&lineId.equals(row.optString("line_id")))return row;
        }
        return null;
    }
    JSONObject directory(String query)throws Exception{return directory(query,null);}
    JSONObject directory(String query,JSONArray cachedSnapshotLines)throws Exception{
        if(isMember()){
            return memberDirectory(query,cachedSnapshotLines);
        }
        JSONArray catalog=Json.array(json("GET","/v1/catalog/lines",null),"lines");
        JSONObject linesResp=json("GET","/v1/lines",null);
        JSONArray states=Json.array(linesResp,"lines");
        JSONArray hostedStates=Json.array(linesResp,"hosted_lines");
        JSONArray voiceRoutes=Json.array(linesResp,"voice_routes");
        java.util.Map<String,JSONObject> byID=new java.util.HashMap<>();
        java.util.Map<String,JSONObject> routeByID=new java.util.HashMap<>();
        for(int i=0;i<states.length();i++){JSONObject row=states.optJSONObject(i);if(row!=null)byID.put(row.optString("line_id"),row);}
        for(int i=0;i<hostedStates.length();i++){
            JSONObject row=hostedStates.optJSONObject(i);
            if(row==null)continue;
            String key=row.optString("line_id",row.optString("id"));
            if(!key.isEmpty())byID.put(key,row);
        }
        for(int i=0;i<voiceRoutes.length();i++){
            JSONObject row=voiceRoutes.optJSONObject(i);
            if(row==null)continue;
            if("agent_hosted".equals(row.optString("execution_kind"))){
                String key=row.optString("line_id");
                if(!key.isEmpty())routeByID.put(key,row);
            }
        }
        JSONArray result=new JSONArray();String needle=(query==null?"":query).toLowerCase(java.util.Locale.ROOT);
        for(int i=0;i<catalog.length();i++){
            JSONObject row=catalog.optJSONObject(i);if(row==null||row.optBoolean("deleted"))continue;
            JSONObject state=byID.get(row.optString("id"));
            JSONObject vr=routeByID.get(row.optString("id"));
            String number=UiLabels.resolveLineNumber(row);
            if(number.isEmpty()&&state!=null)number=UiLabels.resolveLineNumber(state);
            String hostLabel=state!=null&&!state.optString("host_label").trim().isEmpty()
                ?state.optString("host_label").trim():row.optString("host_label").trim();
            if(!(row.optString("name")+" "+number+" "+row.optString("id")+" "+hostLabel).toLowerCase(java.util.Locale.ROOT).contains(needle))continue;
            JSONObject line=Json.obj("id",row.optString("id"),"card_id",row.optString("card_id"),"enabled",row.optBoolean("enabled"),"name",row.optString("name"),"number",number);
            UiLabels.copyHostedLineFields(row,line,false);
            if(state!=null){UiLabels.copyHostedLineFields(state,line,true);UiLabels.copyGrantFields(state,line,true);}
            if(vr!=null){
                UiLabels.copyHostedLineFields(vr,line,true);
                UiLabels.copyGrantFields(vr,line,true);
                line.put("voice_ready",vr.optBoolean("voice_ready",line.optBoolean("voice_ready",false)));
                if(vr.optBoolean("quarantined",false))line.put("quarantined",true);
            }
            line.put("operations",state==null?new JSONObject():Json.object(state,"operations"));result.put(line);
        }
        return Json.obj("lines",result,"next_after","");
    }
    /** Catalog-free member directory using ONLY {@code GET /v1/lines} merged with cached authorized snapshot metadata. */
    private JSONObject memberDirectory(String query,JSONArray cachedSnapshotLines)throws Exception{
        JSONObject linesResp=json("GET","/v1/lines",null);
        long rev=linesResp.optLong("grant_revision",0L);
        if(rev>0L)this.grantRevision=rev;
        JSONArray states=Json.array(linesResp,"lines");
        JSONArray hostedStates=Json.array(linesResp,"hosted_lines");
        JSONArray voiceRoutes=Json.array(linesResp,"voice_routes");
        java.util.Map<String,JSONObject> cachedById=new java.util.HashMap<>();
        if(cachedSnapshotLines!=null){
            for(int i=0;i<cachedSnapshotLines.length();i++){
                JSONObject row=cachedSnapshotLines.optJSONObject(i);
                if(row!=null&&!row.optString("id").isEmpty())cachedById.put(row.optString("id"),row);
            }
        }
        java.util.LinkedHashMap<String,JSONObject> merged=new java.util.LinkedHashMap<>();
        for(int i=0;i<states.length();i++){
            JSONObject st=states.optJSONObject(i);if(st==null)continue;
            String id=st.optString("line_id",st.optString("id"));if(id.isEmpty())continue;
            JSONObject cached=cachedById.get(id);
            JSONObject line=cached!=null?new JSONObject(cached.toString()):new JSONObject();
            line.put("id",id);
            if(!line.has("enabled"))line.put("enabled",st.optBoolean("enabled",true));
            if(!st.optString("card_id").isEmpty())line.put("card_id",st.optString("card_id"));
            if(!st.optString("name").isEmpty())line.put("name",st.optString("name"));
            if(line.optString("name").isEmpty())line.put("name",id);
            String num=UiLabels.resolveLineNumber(st);
            if(!num.isEmpty())line.put("number",num);
            else if(!line.has("number"))line.put("number",UiLabels.resolveLineNumber(line));
            if(st.has("operations"))line.put("operations",Json.object(st,"operations"));
            UiLabels.copyHostedLineFields(st,line,true);
            UiLabels.copyGrantFields(st,line,true);
            merged.put(id,line);
        }
        for(int i=0;i<hostedStates.length();i++){
            JSONObject hs=hostedStates.optJSONObject(i);if(hs==null)continue;
            String id=hs.optString("line_id",hs.optString("id"));if(id.isEmpty())continue;
            JSONObject line=merged.get(id);
            if(line==null){
                JSONObject cached=cachedById.get(id);
                line=cached!=null?new JSONObject(cached.toString()):new JSONObject();
                merged.put(id,line);
            }
            line.put("id",id);
            line.put("execution_mode","agent_hosted");
            line.put("management","host_only");
            if(!hs.optString("card_id").isEmpty())line.put("card_id",hs.optString("card_id"));
            if(!hs.optString("name").isEmpty())line.put("name",hs.optString("name"));
            if(line.optString("name").isEmpty())line.put("name",id);
            line.put("enabled",hs.optBoolean("enabled",line.optBoolean("enabled",true)));
            String num=UiLabels.resolveLineNumber(hs);
            if(!num.isEmpty())line.put("number",num);
            UiLabels.copyHostedLineFields(hs,line,true);
            UiLabels.copyGrantFields(hs,line,true);
            ensureHostedOperations(line);
        }
        for(int i=0;i<voiceRoutes.length();i++){
            JSONObject vr=voiceRoutes.optJSONObject(i);if(vr==null)continue;
            String id=vr.optString("line_id");if(id.isEmpty())continue;
            JSONObject line=merged.get(id);
            if(line==null){
                JSONObject cached=cachedById.get(id);
                line=cached!=null?new JSONObject(cached.toString()):new JSONObject();
                line.put("id",id);
                if(line.optString("name").isEmpty())line.put("name",id);
                if(!line.has("enabled"))line.put("enabled",true);
                merged.put(id,line);
            }
            if(!vr.optString("card_id").isEmpty()&&line.optString("card_id").isEmpty())line.put("card_id",vr.optString("card_id"));
            if("agent_hosted".equals(vr.optString("execution_kind"))
                    ||"host_only".equals(vr.optString("management_mode"))){
                line.put("execution_mode","agent_hosted");
                line.put("management","host_only");
            }
            UiLabels.copyHostedLineFields(vr,line,true);
            UiLabels.copyGrantFields(vr,line,true);
            if(vr.has("voice_ready"))line.put("voice_ready",vr.optBoolean("voice_ready",false));
            if(vr.optBoolean("quarantined",false))line.put("quarantined",true);
            if(UiLabels.isAgentHostedLine(line))ensureHostedOperations(line);
        }
        JSONArray result=new JSONArray();
        String needle=(query==null?"":query).toLowerCase(java.util.Locale.ROOT);
        for(JSONObject line:merged.values()){
            String num=UiLabels.resolveLineNumber(line);
            if(!line.has("number"))line.put("number",num);
            String hostLabel=line.optString("host_label").trim();
            if(!(line.optString("name")+" "+num+" "+line.optString("id")+" "+hostLabel).toLowerCase(java.util.Locale.ROOT).contains(needle))continue;
            result.put(line);
        }
        return Json.obj("lines",result,"next_after","");
    }
    static void requireReady(JSONObject line,String operation)throws IOException{
        if(UiLabels.isAgentHostedLine(line)){
            String presence=line.optString("presence_state").trim();
            String blocking=line.optString("blocking_reason").trim();
            if("vowifi_sms".equals(operation)){
                boolean ready="ready".equals(presence)&&line.optBoolean("sms_ready");
                if(!ready){
                    String detail=!blocking.isEmpty()?blocking:(presence.isEmpty()?"host_offline":presence);
                    throw new IOException("Selected hosted line is not ready\nhosted: "+detail);
                }
                return;
            }
            if("vowifi_call".equals(operation)){
                boolean quarantined=line.optBoolean("quarantined",false);
                boolean ready="ready".equals(presence)&&line.optBoolean("voice_ready")&&!quarantined;
                if(!ready){
                    String detail=quarantined?"hosted_line_quarantined"
                        :(!blocking.isEmpty()?blocking:(presence.isEmpty()?"host_offline":"voice_unavailable"));
                    throw new IOException("Selected hosted line voice is not ready\nhosted: "+detail);
                }
                return;
            }
            throw new IOException("Selected hosted line only supports VoWiFi voice and SMS");
        }
        // Same machine keys as Go internal/operations/catalog.go; never parse IMS display text.
        JSONObject readiness=Json.object(Json.object(line,"operations"),operation);
        if(!readiness.optBoolean("ready")){
            StringBuilder reason=new StringBuilder("Selected route is not ready");JSONArray blocked=Json.array(readiness,"blocked"),facts=Json.array(readiness,"facts");
            for(int i=0;i<Math.min(4,blocked.length());i++){String layer=blocked.optString(i);reason.append("\n").append(layer);for(int j=0;j<facts.length();j++){JSONObject fact=facts.optJSONObject(j);if(fact!=null&&layer.equals(fact.optString("layer"))){reason.append(": ").append(fact.optString("code"));break;}}}
            throw new IOException(reason.toString());
        }
    }
    void cancel(Object tag){synchronized(active){cancelled.put(tag,true);java.util.Set<Call> owned=active.get(tag);if(owned!=null)for(Call c:owned)c.cancel();}}
    void close(){
        final java.util.List<Call> pending;
        synchronized(active){if(closed)return;closed=true;pending=new java.util.ArrayList<>(allRequests);token="";csrf="";accountScope="";accountName="";accountId="";principalId="";role="";grantRevision=0L;}
        java.util.concurrent.ExecutorService cleanup=http.dispatcher().executorService();
        cleanup.execute(()->{try{for(Call request:pending)request.cancel();http.dispatcher().cancelAll();http.connectionPool().evictAll();}finally{cleanup.shutdown();}});
    }
    static final class Failure extends IOException {
        final int status;
        final String code,layer,detail;
        final String dispatchState,reason,normalizedE164,destCountry,numberClass;
        final String window,metric,resetsAt,lineId,capability;
        final boolean dispatched,retryable;
        final long limit,used,reserved,requested;
        final JSONObject body;
        Failure(int status,JSONObject error){
            super(buildMessage(status,error));
            JSONObject e=error==null?new JSONObject():error;
            this.body=e;
            this.status=status;
            this.code=e.optString("code");
            this.layer=e.optString("layer");
            this.detail=e.optString("detail");
            this.dispatchState=e.optString("dispatch_state");
            this.dispatched=e.optBoolean("dispatched",false);
            this.retryable=e.optBoolean("retryable",false);
            this.reason=e.optString("reason");
            this.normalizedE164=e.optString("normalized_e164");
            this.destCountry=e.optString("dest_country");
            this.numberClass=e.optString("number_class");
            this.window=e.optString("window");
            this.metric=e.optString("metric",e.optString("unit"));
            this.limit=e.optLong("limit",0L);
            this.used=e.optLong("used",0L);
            this.reserved=e.optLong("reserved",0L);
            this.requested=e.optLong("requested",0L);
            this.resetsAt=e.optString("resets_at");
            this.lineId=e.optString("line_id");
            this.capability=e.optString("capability");
        }
        static boolean isPolicyRejectionCode(String code){
            if(code==null)return false;
            return "destination_rejected".equals(code)
                ||"quota_exceeded".equals(code)
                ||"grant_revoked".equals(code)
                ||"media_privacy_policy_required".equals(code)
                ||"owner_required".equals(code);
        }
        boolean isProvenNotDispatched(){
            if("not_dispatched".equals(dispatchState)&&!dispatched)return true;
            if(status==403&&isPolicyRejectionCode(code)&&!dispatched)return true;
            return status==409&&"operation_id_reused".equals(code)&&!dispatched;
        }
        private static String buildMessage(int status,JSONObject error){
            JSONObject e=error==null?new JSONObject():error;
            String code=e.optString("code","Request rejected");
            String layer=e.optString("layer");
            String detail=e.optString("detail");
            String reason=e.optString("reason");
            String country=e.optString("dest_country");
            String numberClass=e.optString("number_class");
            String metric=e.optString("metric",e.optString("unit"));
            StringBuilder sb=new StringBuilder("HTTP ").append(status).append(": ").append(code);
            if(!layer.isEmpty())sb.append(" [").append(layer).append("]");
            if(!reason.isEmpty())sb.append(" · ").append(reason);
            if(!country.isEmpty())sb.append(" · ").append(country);
            if(!numberClass.isEmpty())sb.append(" · ").append(numberClass);
            if("quota_exceeded".equals(code)){
                if(!metric.isEmpty())sb.append(" · ").append(metric);
                long lim=e.optLong("limit",0L),u=e.optLong("used",0L);
                if(lim>0L)sb.append(" ").append(u).append("/").append(lim);
                String reset=e.optString("resets_at");
                if(!reset.isEmpty())sb.append(" (resets ").append(reset).append(")");
            }
            if(!detail.isEmpty())sb.append(" · ").append(detail);
            return sb.toString();
        }
    }
}
