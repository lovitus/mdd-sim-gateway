package com.lovitus.mddagent;

import org.json.JSONObject;

/** Pure transition/response rules shared by ordinary and restored call controls. */
final class CallRecovery {
    static boolean rejectedAdmission(CallPlan plan,Exception error){
        if(!(error instanceof GatewayApi.Failure))return false;
        GatewayApi.Failure failure=(GatewayApi.Failure)error;
        // Phase 4 deterministic pre-dispatch policy / quota / authorization / idempotency rejections
        // prove zero carrier dispatch across all transports (hosted, vowifi, cellular).
        if(failure.isProvenNotDispatched())return true;
        if(plan.hosted){
            if(failure.status==409&&("incoming_call_already_claimed".equals(failure.code)
                    ||"answered_elsewhere".equals(failure.code)
                    ||"hosted_line_quarantined".equals(failure.code)
                    ||"call_busy".equals(failure.code))){
                return true;
            }
            if(failure.status==412&&"hosted_media_not_ready".equals(failure.code))return true;
            if(failure.status==403&&"peer_encryption_required".equals(failure.code))return true;
            return plan.incoming!=null&&failure.status==404
                &&("incoming_call_not_found".equals(failure.code)||"call_admission_not_found".equals(failure.code));
        }
        if(!plan.mode.equals("vowifi"))return false;
        if(!failure.layer.equals("call"))return false;
        // Provider checks these before reserving/starting this operation. Generic
        // 4xx/5xx and a lost response remain unknown, never evidence of rejection.
        return failure.status==409&&failure.code.equals("call_busy")||
            plan.incoming!=null&&failure.status==404&&failure.code.equals("incoming_call_not_found");
    }
    static boolean terminal(CallPlan plan, String session, JSONObject result) {
        if (plan.hosted) {
            String st = result.optString("state");
            String code = result.optString("code");
            String phase = result.optString("call_phase");
            return "ended".equals(st) || "ended".equals(code) || "ended_reconciled".equals(phase);
        }
        if (plan.mode.equals("cellular")) return session.equals(result.optString("session_id"))
            && result.optBoolean("terminal_confirmed", false);
        return plan.id.equals(result.optString("call_id")) && plan.endOperation.equals(result.optString("operation_id"))
            && result.optBoolean("accepted") && "ended".equals(result.optString("code"));
    }
    static boolean mayDispatch(String phase, boolean cancelled) {
        return !cancelled && "START_MAY_HAVE_RUN".equals(phase);
    }
}
