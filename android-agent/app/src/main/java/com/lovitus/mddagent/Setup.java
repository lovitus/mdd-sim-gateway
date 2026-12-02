package com.lovitus.mddagent;
import java.net.URI;
import org.json.*;
/** Setup QR or WebUI enrollment package is data, never a command or automatic trust decision. */
final class Setup {
    final Endpoint endpoint; final String agentID,agentToken;
    Setup(String text)throws Exception{
        if(text==null)throw new IllegalArgumentException("Setup package is empty");
        String trimmed=text.trim();
        if(trimmed.length()>8192)throw new IllegalArgumentException("Setup QR is too large");
        JSONObject q=new JSONObject(trimmed);
        if(q.optInt("version")!=1)throw new IllegalArgumentException("Not an MDD setup QR");
        if(q.has("password"))throw new IllegalArgumentException("Setup QR must not contain an account password");
        String kind=q.optString("kind"),type=q.optString("type");
        if("mdd-agent-connection".equals(kind)){
            String mode=q.optString("tls_mode");
            if(!"pin".equals(mode)&&!"system".equals(mode))throw new IllegalArgumentException("Invalid TLS mode");
            String pin=q.optString("tls_sha256");
            if("pin".equals(mode)&&pin.trim().isEmpty())throw new IllegalArgumentException("Pinned TLS requires certificate fingerprint");
            if("system".equals(mode)&&!pin.trim().isEmpty())throw new IllegalArgumentException("System TLS must not include a pin");
            endpoint=new Endpoint(connectionOrigin(q.optString("server_url")),"pin".equals(mode)?pin:"");
            agentID=q.optString("agent_id");agentToken=q.optString("server_token");
            if(agentID.isEmpty()||!agentID.matches("[A-Za-z0-9_.:-]{1,128}"))throw new IllegalArgumentException("Invalid agent ID");
            if(agentToken.length()<32||agentToken.length()>512||agentToken.matches(".*[\\r\\n ].*"))throw new IllegalArgumentException("Invalid reader enrollment");
        }else if("mdd-agent-setup".equals(type)){
            endpoint=new Endpoint(q.getString("server"),q.optString("certificate_sha256"));
            agentID=q.optString("agent_id");agentToken=q.optString("agent_token");
            if(!agentID.isEmpty()&&!agentID.matches("[A-Za-z0-9_.:-]{1,128}"))throw new IllegalArgumentException("Invalid agent ID");
            if(agentID.isEmpty()!=agentToken.isEmpty()||agentToken.length()>512||agentToken.matches(".*[\\r\\n ].*"))throw new IllegalArgumentException("Invalid reader enrollment");
        }else throw new IllegalArgumentException("Not an MDD setup QR");
    }

    private static String connectionOrigin(String rawUrl){
        try{
            URI u=new URI(rawUrl.trim());
            if(u.getHost()==null||u.getHost().isEmpty()||u.getRawAuthority()==null||u.getRawUserInfo()!=null||u.getRawQuery()!=null||u.getRawFragment()!=null||u.getPort()==0||u.getPort()>65535)
                throw new IllegalArgumentException();
            String scheme=u.getScheme(),path=u.getRawPath();
            if("wss".equalsIgnoreCase(scheme)){
                if(!"/v1/agent/ws".equals(path))throw new IllegalArgumentException();
                return "https://"+u.getRawAuthority();
            }
            if("https".equalsIgnoreCase(scheme)&&(path.isEmpty()||"/".equals(path)))return "https://"+u.getRawAuthority();
            throw new IllegalArgumentException();
        }catch(Exception e){
            throw new IllegalArgumentException("Invalid Agent connection server URL");
        }
    }
}
