package com.lovitus.mddagent;

import com.lovitus.mddagent.local.UnreadAttentionStore;
import com.lovitus.mddagent.local.WebRtcEngineClient;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.ui.common.LineRouteSelectorHelper;
import com.lovitus.mddagent.usb.UsbPreferences;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.lang.reflect.Field;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okhttp3.mockwebserver.Dispatcher;
import okhttp3.mockwebserver.MockResponse;
import okhttp3.mockwebserver.MockWebServer;
import okhttp3.mockwebserver.RecordedRequest;
import okhttp3.tls.HandshakeCertificates;
import okhttp3.tls.HeldCertificate;

import static org.junit.Assert.*;

/**
 * Phase 4 Multi-User Access, Owner Credential Quarantine, Zero-Catalog Member Reads,
 * Granular 8-Capability UX, Immediate Revocation Hygiene, {@code relay_only} Enforcement,
 * and Structured 403/409 Rejection Contracts.
 */
public final class Phase4MultiUserAccessTest {

    private static Endpoint startHttps(MockWebServer server) throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
        server.start();
        String origin = "https://localhost:" + server.getPort();
        String pin = Json.sha(cert.certificate().getEncoded());
        return new Endpoint(origin, pin);
    }

    private static void setField(Object target, String name, Object value) throws Exception {
        Field f = target.getClass().getDeclaredField(name);
        f.setAccessible(true);
        f.set(target, value);
    }

    private static JSONObject memberLine(String id, String cardId, String name, String msisdn,
                                         boolean dial, boolean ring, boolean answer,
                                         boolean sendSms, boolean readSms, String history, String privacy) throws Exception {
        JSONObject caps = Json.obj(
            "view_availability", true,
            "dial_outbound", dial,
            "receive_incoming_ring", ring,
            "answer_incoming", answer,
            "send_sms", sendSms,
            "read_received_sms", readSms,
            "view_history", history,
            "media_privacy_policy", privacy
        );
        return Json.obj(
            "id", id,
            "name", name,
            "card_id", cardId,
            "enabled", true,
            "msisdn", msisdn,
            "number", msisdn,
            "grant_id", "gr-" + id,
            "capabilities", caps,
            "media_privacy_policy", privacy,
            "operations", Json.obj(
                "vowifi_call", Json.obj("ready", true),
                "vowifi_sms", Json.obj("ready", true)
            )
        );
    }

    @Test
    public void durablePrincipalAuthLoginStatusAndFailClosedRoleNormalization() throws Exception {
        try (MockWebServer server = new MockWebServer()) {
            server.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest req) {
                    String path = req.getPath();
                    if ("/api/auth/login".equals(path)) {
                        String body = req.getBody().readUtf8();
                        if (body.contains("\"bob\"")) {
                            return new MockResponse().setResponseCode(200).setBody(Json.obj(
                                "ok", true,
                                "authenticated", true,
                                "token", "tok-bob",
                                "csrf", "csrf-bob",
                                "username", "bob",
                                "account_id", "default",
                                "principal_id", "usr-bob",
                                "role", "member",
                                "grant_revision", 4
                            ).toString());
                        }
                        return new MockResponse().setResponseCode(200).setBody(Json.obj(
                            "ok", true,
                            "authenticated", true,
                            "token", "tok-owner",
                            "csrf", "csrf-owner",
                            "username", "admin",
                            "account_id", "default",
                            "principal_id", "owner",
                            "role", "owner",
                            "grant_revision", 2
                        ).toString());
                    }
                    if ("/api/auth/status".equals(path)) {
                        String tok = req.getHeader("X-MDD-Session");
                        if ("tok-bob".equals(tok)) {
                            return new MockResponse().setResponseCode(200).setBody(Json.obj(
                                "configured", true,
                                "authenticated", true,
                                "username", "bob",
                                "token", "tok-bob",
                                "csrf", "csrf-bob",
                                "account_id", "default",
                                "principal_id", "usr-bob",
                                "role", "member",
                                "grant_revision", 5
                            ).toString());
                        }
                    }
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });
            Endpoint ep = startHttps(server);

            GatewayApi ownerApi = new GatewayApi(ep, "", "");
            ownerApi.login("admin", "pw");
            assertTrue(ownerApi.isOwner());
            assertFalse(ownerApi.isMember());
            assertEquals("default", ownerApi.authenticatedAccountId());
            assertEquals("owner", ownerApi.authenticatedPrincipalId());
            assertEquals("owner", ownerApi.authenticatedRole());
            assertEquals(2L, ownerApi.authenticatedGrantRevision());
            String ownerScope = ownerApi.authenticatedScope();
            ownerApi.close();

            GatewayApi memberApi = new GatewayApi(ep, "", "");
            memberApi.login("bob", "pw");
            assertTrue(memberApi.isMember());
            assertFalse(memberApi.isOwner());
            assertEquals("default", memberApi.authenticatedAccountId());
            assertEquals("usr-bob", memberApi.authenticatedPrincipalId());
            assertEquals("member", memberApi.authenticatedRole());
            assertEquals(4L, memberApi.authenticatedGrantRevision());
            String bobScope = memberApi.authenticatedScope();
            assertNotEquals("Principal scopes must be strictly isolated", ownerScope, bobScope);
            memberApi.close();

            // Fresh API seeded only with token discovers durable principal via /api/auth/status.
            GatewayApi restoredBob = new GatewayApi(ep, "tok-bob", "csrf-bob");
            assertEquals(bobScope, restoredBob.authenticatedScope());
            assertTrue(restoredBob.isMember());
            assertEquals("usr-bob", restoredBob.authenticatedPrincipalId());
            assertEquals(5L, restoredBob.authenticatedGrantRevision());
            restoredBob.close();

            // Fail-closed normalization for unrecognized roles or non-owner principal IDs.
            assertEquals("member", UiLabels.normalizeRole("unknown_role", "owner"));
            assertEquals("member", UiLabels.normalizeRole("", "usr-alice"));
            assertEquals("owner", UiLabels.normalizeRole("", ""));
            assertTrue(UiLabels.isMemberRole("member"));
            assertTrue(UiLabels.isMemberRole("restricted"));
            assertFalse(UiLabels.isMemberRole("owner"));
        }
    }

    @Test
    public void ownerCredentialQuarantineOnSameOriginAndAgentServiceGuards() throws Exception {
        String origin = "https://gw.example.invalid";
        String pin = "aa".repeat(32);
        JSONObject state = new JSONObject();

        // 1. Owner logs in with enrollment package on origin and enables sharing/publishing.
        ConfigStore.applyPrincipalLogin(state, origin, pin, "admin", "tok-own", "csrf-own",
            GatewayApi.principalScope(origin, pin, "default", "owner", "admin"),
            "admin", "default", "owner", "owner", 1L,
            origin, "android-owner-1", "agent-secret-token");
        state.put("share", true).put("publish_local_lines", true);
        assertEquals("android-owner-1", state.optString("agent_id"));
        assertEquals("agent-secret-token", state.optString("agent_token"));
        assertEquals("owner", state.optString("agent_owner_principal_id"));

        // 2. Member logs in on the SAME origin (even if an enrollment draft was sitting in LoginProfile!).
        ConfigStore.applyPrincipalLogin(state, origin, pin, "bob", "tok-bob", "csrf-bob",
            GatewayApi.principalScope(origin, pin, "default", "usr-bob", "bob"),
            "bob", "default", "usr-bob", "member", 3L,
            origin, "android-draft-2", "draft-secret-token");
        assertEquals("member", state.optString("role"));
        assertEquals("usr-bob", state.optString("principal_id"));
        assertEquals("Member MUST NOT inherit owner agent_id", "", state.optString("agent_id"));
        assertEquals("Member MUST NOT inherit owner agent_token", "", state.optString("agent_token"));
        assertFalse("Member MUST NOT inherit share=true", state.optBoolean("share"));
        assertFalse("Member MUST NOT inherit publish_local_lines=true", state.optBoolean("publish_local_lines"));

        // 3. Owner logs back in on the SAME origin -> quarantined owner credentials restored cleanly.
        ConfigStore.applyPrincipalLogin(state, origin, pin, "admin", "tok-own-2", "csrf-own-2",
            GatewayApi.principalScope(origin, pin, "default", "owner", "admin"),
            "admin", "default", "owner", "owner", 3L,
            "", "", "");
        assertEquals("owner", state.optString("role"));
        assertEquals("android-owner-1", state.optString("agent_id"));
        assertEquals("agent-secret-token", state.optString("agent_token"));
        assertEquals("owner", state.optString("agent_owner_principal_id"));

        // 4. Defense-in-depth in AgentService: even if agent_token was injected into a member config,
        // hasAgentCredential() is false, shareReaders(true) makes ZERO /api/auth/agent-credentials calls,
        // setPublishLocalLines(true) opens ZERO /v1/agent/ws, and local-exclusive USB stays unaffected.
        AtomicInteger agentCredCalls = new AtomicInteger();
        AtomicInteger agentWsCalls = new AtomicInteger();
        try (MockWebServer server = new MockWebServer()) {
            server.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest req) {
                    if (req.getPath().contains("/api/auth/agent-credentials")) agentCredCalls.incrementAndGet();
                    if (req.getPath().contains("/v1/agent/ws")) agentWsCalls.incrementAndGet();
                    return new MockResponse().setResponseCode(403).setBody("{\"code\":\"owner_required\"}");
                }
            });
            Endpoint ep = startHttps(server);
            GatewayApi memberApi = new GatewayApi(ep, "tok-bob", "csrf-bob");
            memberApi.seedPrincipal("default", "usr-bob", "bob", "member", 3L);

            AgentService svc = new AgentService();
            svc.setMainDispatcherForTest(r -> { r.run(); return true; });
            setField(svc, "api", memberApi);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "config", Json.obj(
                "token", "tok-bob",
                "role", "member",
                "principal_id", "usr-bob",
                "agent_id", "leaked-owner-agent",
                "agent_token", "leaked-owner-token",
                "agent_owner_principal_id", "owner",
                "share", true,
                "publish_local_lines", true
            ));

            assertTrue(svc.isMemberRole());
            assertFalse(svc.isOwnerRole());
            assertFalse("Member must NEVER hold agent credential", svc.hasAgentCredential());
            assertFalse("Member publishLocalLines must always read false", svc.publishLocalLines());

            svc.shareReaders(true);
            assertEquals(R.string.error_owner_required, svc.notice.resource);
            svc.setPublishLocalLines(true);
            assertEquals(R.string.error_owner_required, svc.notice.resource);
            svc.setPhoneLinkDedicatedVoiceEnabled(true);
            assertEquals(R.string.error_owner_required, svc.notice.resource);
            svc.reconcileAgentLinks(true);

            AtomicReference<String> lifecycleErr = new AtomicReference<>("");
            svc.mutateRemoteCardLifecycle("8901000000000000001", "confirm_removed", null, lifecycleErr::set);
            assertEquals("owner_required", lifecycleErr.get());

            assertEquals("ZERO /api/auth/agent-credentials calls for member", 0, agentCredCalls.get());
            assertEquals("ZERO /v1/agent/ws connections for member", 0, agentWsCalls.get());

            // Independent local-exclusive USB VoWiFi mode resolution stays LOCAL_OWNED when canRemoteShare=false.
            UsbPreferences.ReaderPref pref = new UsbPreferences.ReaderPref(
                "usb:test", "USB Reader", true, UsbPreferences.PreferredMode.AUTO, true);
            assertEquals(UsbPreferences.TargetMode.LOCAL_OWNED, UsbPreferences.resolveTargetMode(pref, false));

            memberApi.close();
        }
    }

    @Test
    public void memberMakesZeroCatalogRequestsAcrossDirectoryExactLineRefreshAndUsageMe() throws Exception {
        AtomicInteger catalogCalls = new AtomicInteger();
        AtomicInteger linesCalls = new AtomicInteger();
        AtomicInteger usageMeCalls = new AtomicInteger();
        try (MockWebServer server = new MockWebServer()) {
            server.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest req) {
                    String path = req.getPath();
                    if (path.startsWith("/v1/catalog/")) {
                        catalogCalls.incrementAndGet();
                        return new MockResponse().setResponseCode(403).setBody("{\"code\":\"owner_required\"}");
                    }
                    if ("/v1/lines".equals(path)) {
                        linesCalls.incrementAndGet();
                        return new MockResponse().setResponseCode(200).setBody(Json.obj(
                            "at", "2026-12-26T12:00:00Z",
                            "projection", "communication",
                            "principal_id", "usr-bob",
                            "role", "member",
                            "grant_revision", 7,
                            "complete", true,
                            "lines", new JSONArray().put(Json.obj(
                                "line_id", "line-core-1",
                                "operations", Json.obj(
                                    "vowifi_call", Json.obj("ready", true),
                                    "vowifi_sms", Json.obj("ready", true)
                                )
                            )),
                            "hosted_lines", new JSONArray().put(Json.obj(
                                "line_id", "line-hosted-1",
                                "card_id", "8901999900000000002",
                                "name", "Hosted Pixel Line",
                                "provider_kind", "android_local_vowifi",
                                "presence_state", "ready",
                                "sms_ready", true,
                                "voice_ready", true,
                                "msisdn", "+12025550142",
                                "grant_id", "gr-hosted-1",
                                "media_privacy_policy", "relay_only",
                                "capabilities", Json.obj(
                                    "view_availability", true,
                                    "dial_outbound", true,
                                    "receive_incoming_ring", true,
                                    "answer_incoming", true,
                                    "send_sms", true,
                                    "read_received_sms", false,
                                    "view_history", "own_only",
                                    "media_privacy_policy", "relay_only"
                                )
                            )),
                            "voice_routes", new JSONArray().put(Json.obj(
                                "line_id", "line-hosted-1",
                                "card_id", "8901999900000000002",
                                "execution_kind", "agent_hosted",
                                "management_mode", "host_only",
                                "voice_ready", true,
                                "quarantined", false
                            ))
                        ).toString());
                    }
                    if ("/v1/usage/me".equals(path)) {
                        usageMeCalls.incrementAndGet();
                        return new MockResponse().setResponseCode(200).setBody(Json.obj(
                            "account_id", "default",
                            "principal_id", "usr-bob",
                            "role", "member",
                            "grant_revision", 7,
                            "summary", Json.obj(
                                "window", "monthly",
                                "resets_at", "2027-01-01T00:00:00Z",
                                "call_minutes_used", 12,
                                "call_minutes_reserved", 1,
                                "sms_parts_used", 5,
                                "sms_parts_reserved", 0,
                                "uncertain_operations", 0
                            ),
                            "lines", new JSONArray().put(Json.obj(
                                "line_id", "line-hosted-1",
                                "quota", Json.obj("window", "monthly", "max_call_minutes", 60, "max_sms_parts", 100),
                                "summary", Json.obj("call_minutes_used", 12, "sms_parts_used", 5)
                            )),
                            "entries", new JSONArray(),
                            "next_before", 0
                        ).toString());
                    }
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });
            Endpoint ep = startHttps(server);
            GatewayApi memberApi = new GatewayApi(ep, "tok-bob", "csrf-bob");
            memberApi.seedPrincipal("default", "usr-bob", "bob", "member", 6L);

            JSONObject cachedCore = memberLine("line-core-1", "8901999900000000001", "Core SIM", "+12025550111",
                true, true, true, true, true, "own_only", "relay_only");
            JSONArray snapLines = new JSONArray().put(cachedCore);

            // 1. directory() uses ONLY /v1/lines
            JSONObject dir = memberApi.directory("", snapLines);
            assertEquals(2, dir.getJSONArray("lines").length());
            assertEquals(0, catalogCalls.get());
            assertEquals(1, linesCalls.get());

            // 2. exactLine() validates BOTH Core line & Hosted line via /v1/lines ONLY
            JSONObject exactCore = memberApi.exactLine("line-core-1", "8901999900000000001", cachedCore);
            assertEquals("line-core-1", exactCore.getString("id"));
            assertEquals("relay_only", exactCore.optString("media_privacy_policy"));
            assertTrue(exactCore.getJSONObject("operations").getJSONObject("vowifi_call").getBoolean("ready"));

            JSONObject exactHosted = memberApi.exactLine("line-hosted-1", "8901999900000000002", null);
            assertEquals("line-hosted-1", exactHosted.getString("id"));
            assertTrue(UiLabels.isAgentHostedLine(exactHosted));
            assertTrue(UiLabels.isSendOnlySmsLine(exactHosted));
            assertEquals("relay_only", exactHosted.optString("media_privacy_policy"));
            assertEquals("+12025550142", exactHosted.optString("number"));

            // 3. exactLine() fails closed for an ungranted/revoked line ID!
            try {
                memberApi.exactLine("line-revoked", "8901000000000000099", null);
                fail("Revoked line must fail closed");
            } catch (Exception expected) {
                // expected
            }

            // 4. AgentService.refreshLineNumbers(true) is a complete no-op for members!
            AgentService svc = new AgentService();
            setField(svc, "api", memberApi);
            setField(svc, "available", true);
            setField(svc, "online", true);
            setField(svc, "config", Json.obj("token", "tok-bob", "role", "member", "principal_id", "usr-bob"));
            svc.refreshLineNumbers(true);

            // 5. GET /v1/usage/me succeeds for members!
            JSONObject usage = memberApi.usageMe();
            assertEquals("usr-bob", usage.getString("principal_id"));
            assertEquals(12L, usage.getJSONObject("summary").getLong("call_minutes_used"));
            assertEquals(5L, usage.getJSONObject("summary").getLong("sms_parts_used"));
            assertEquals(1, usageMeCalls.get());

            assertEquals("Member MUST NEVER call /v1/catalog/lines", 0, catalogCalls.get());
            memberApi.close();
        }
    }

    @Test
    public void granularCapabilitiesRingOnlySendOnlySmsZeroOtpLeakAndRevocationHygiene() throws Exception {
        UnreadAttentionStore unread = UnreadAttentionStore.inMemory();
        List<String> incomingNotified = new CopyOnWriteArrayList<>();
        List<String> missedNotified = new CopyOnWriteArrayList<>();
        List<String> smsNotified = new CopyOnWriteArrayList<>();
        List<String> cancelledTags = new CopyOnWriteArrayList<>();

        AgentService svc = new AgentService();
        svc.setMainDispatcherForTest(r -> { r.run(); return true; });
        setField(svc, "unreadStore", unread);
        setField(svc, "available", true);
        setField(svc, "online", true);
        String bobScope = GatewayApi.principalScope("https://gw.test", "", "default", "usr-bob", "bob");
        String ownerScope = GatewayApi.principalScope("https://gw.test", "", "default", "owner", "admin");
        setField(svc, "config", Json.obj(
            "server", "https://gw.test",
            "token", "tok-bob",
            "role", "member",
            "account_id", "default",
            "principal_id", "usr-bob",
            "account_scope", bobScope
        ));
        svc.setNotificationSinkForTest(new AgentService.NotificationSink() {
            @Override public void onRemoteIncomingNotified(String tag, String lineId, boolean canAnswer) {
                incomingNotified.add(tag + "|" + lineId + "|answer=" + canAnswer);
            }
            @Override public void onMissedCallNotified(String tag, String lineId) {
                missedNotified.add(tag + "|" + lineId);
            }
            @Override public void onRemoteSmsNotified(String tag, String lineId, String sender, String body, String otp) {
                smsNotified.add(tag + "|" + lineId + "|otp=" + otp);
            }
            @Override public void onNotificationCancelled(String tag) {
                cancelledTags.add(tag);
            }
        });

        // Pre-seed owner unread SMS & missed call in shared store: MUST NOT bleed into bob's counts!
        unread.recordUnreadSms("sms:owner-old", UnreadAttentionStore.remoteThreadKey(ownerScope, "line-owner", "vowifi", "+12025550100"));
        unread.recordMissedCall(UnreadAttentionStore.remoteMissedCallKey(ownerScope, "missed_call:owner-1"));
        assertEquals("Owner unread SMS must not leak into member count", 0, svc.unreadSmsCount());
        assertEquals("Owner missed call must not leak into member count", 0, svc.missedCallCount());

        // Local VoWiFi unread SMS remains visible independently.
        unread.recordUnreadSms("local_sms:loc-1", UnreadAttentionStore.localThreadKey("+12025550199"));
        assertEquals(1, svc.unreadSmsCount());

        // Snapshot 1 (grant_revision = 2):
        // - line-ring-only: receive_incoming_ring=true, answer_incoming=false, dial_outbound=false
        // - line-send-only: send_sms=true, read_received_sms=false
        // - line-full-sms:  send_sms=true, read_received_sms=true
        JSONObject lineRingOnly = memberLine("line-ring-only", "8901000000000000010", "Ring Only", "+12025550110",
            false, true, false, false, false, "own_only", "relay_only");
        JSONObject incomingCallObj = Json.obj("call_id", "call-ring-1", "caller", "+12025550999");
        lineRingOnly.put("incoming", incomingCallObj);

        JSONObject lineSendOnly = memberLine("line-send-only", "8901000000000000011", "Send Only", "+12025550111",
            false, false, false, true, false, "own_only", "relay_only");
        JSONObject lineFullSms = memberLine("line-full-sms", "8901000000000000012", "Full SMS", "+12025550112",
            true, true, true, true, true, "line_all", "relay_only");

        // Initial snapshot seeds seenMessages=true without alerting historical rows, but DOES alert active ring.
        JSONObject snap1 = Json.obj(
            "projection", "communication",
            "principal_id", "usr-bob",
            "role", "member",
            "grant_revision", 2,
            "complete", true,
            "lines", new JSONArray().put(lineRingOnly).put(lineSendOnly).put(lineFullSms),
            "messages", new JSONArray(),
            "cellular_calls", new JSONArray()
        );
        svc.applyMobileSnapshot(null, snap1);

        // Ring-only notified with canAnswer=false!
        assertEquals(Collections.singletonList("call:call-ring-1|line-ring-only|answer=false"), incomingNotified);

        // Attempting to answer ring-only or dial non-dial line is blocked in AgentService.begin!
        setField(svc, "api", new GatewayApi(new Endpoint("https://gw.test", ""), "tok-bob", "csrf-bob"));
        try {
            svc.begin(new CallPlan(lineRingOnly, "vowifi", "", incomingCallObj));
            fail("Ring-only line MUST NOT allow answering");
        } catch (IllegalStateException expected) {
            // expected
        }
        try {
            svc.begin(new CallPlan(lineRingOnly, "vowifi", "+12025550123", null));
            fail("Line without dial_outbound MUST NOT allow dialing");
        } catch (IllegalStateException expected) {
            // expected
        }

        // Snapshot 2 (grant_revision = 2): inbound OTP SMS arrives on BOTH line-send-only and line-full-sms.
        JSONObject snap2 = Json.obj(
            "projection", "communication",
            "principal_id", "usr-bob",
            "role", "member",
            "grant_revision", 2,
            "complete", true,
            "lines", new JSONArray().put(lineRingOnly).put(lineSendOnly).put(lineFullSms),
            "messages", new JSONArray()
                .put(Json.obj(
                    "event_id", "ev-otp-blocked",
                    "line_id", "line-send-only",
                    "transport", "vowifi",
                    "kind", "received",
                    "sender", "Bank",
                    "body", "Your verification code is 482910"
                ))
                .put(Json.obj(
                    "event_id", "ev-otp-allowed",
                    "line_id", "line-full-sms",
                    "transport", "vowifi",
                    "kind", "received",
                    "sender", "Service",
                    "body", "Your verification code is 991122"
                )),
            "cellular_calls", new JSONArray()
        );
        svc.applyMobileSnapshot(null, snap2);

        // ZERO notification, ZERO OTP extraction, ZERO unread increment for send-only line!
        assertEquals(Collections.singletonList("sms:ev-otp-allowed|line-full-sms|otp=991122"), smsNotified);
        assertEquals("Only local_sms:loc-1 + ev-otp-allowed should be unread (ZERO for send-only)", 2, svc.unreadSmsCount());

        // Snapshot 3 (grant_revision = 3): REVOCATION!
        // line-ring-only is completely revoked while ringing, and line-full-sms loses read_received_sms!
        JSONObject lineFullSmsDowngraded = memberLine("line-full-sms", "8901000000000000012", "Full SMS", "+12025550112",
            true, true, true, true, false, "own_only", "relay_only");
        JSONObject snap3 = Json.obj(
            "projection", "communication",
            "principal_id", "usr-bob",
            "role", "member",
            "grant_revision", 3,
            "complete", true,
            "lines", new JSONArray().put(lineSendOnly).put(lineFullSmsDowngraded),
            "messages", new JSONArray(),
            "cellular_calls", new JSONArray()
        );
        svc.applyMobileSnapshot(null, snap3);

        // Incoming call notification cancelled immediately + ZERO phantom missed call!
        assertTrue("Revoked ringing notification must be cancelled immediately", cancelledTags.contains("call:call-ring-1"));
        assertTrue("Revoked ring MUST NOT create a phantom missed-call notification", missedNotified.isEmpty());
        assertEquals("Revoked ring MUST NOT increment missed-call badge", 0, svc.missedCallCount());

        // Downgraded SMS line notification cancelled immediately + remote unread cleared (local preserved)!
        assertTrue("Downgraded read_received_sms notification must be cancelled immediately",
            cancelledTags.contains("sms:ev-otp-allowed"));
        assertEquals("Only local VoWiFi unread SMS remains after remote SMS revocation", 1, svc.unreadSmsCount());

        // LineRouteSelectorHelper MUST NOT auto-restore a revoked pinned line!
        assertFalse(LineRouteSelectorHelper.shouldRetainPinnedRemoteLine(
            true, true, true, true, lineRingOnly, "line-ring-only", "8901000000000000010"));
        assertTrue(LineRouteSelectorHelper.shouldInvalidateDisappearedSelection(
            "line-ring-only", false, true, true, false, true));
    }

    @Test
    public void relayOnlyEnforcedEndToEndOnMemberCallerAndDowngradeRefused() throws Exception {
        JSONObject hostedMemberLine = memberLine("line-hosted-relay", "8901000000000000055", "Hosted Relay", "+12025550155",
            true, true, true, true, true, "own_only", "relay_only");
        hostedMemberLine.put("execution_mode", "agent_hosted").put("management", "host_only");
        CallPlan plan = new CallPlan(hostedMemberLine, "vowifi", "+12025550199", null);
        JSONObject prep = plan.admissionPrepareBody("android-test", "relay_only");
        assertEquals("relay_only", prep.optString("media_privacy_policy"));

        // Case A: relay_only passes relay_only to WebRtcEngineClient, forwards ONLY typ relay local candidates,
        // and drops host/srflx candidates!
        ExecutorService io = Executors.newCachedThreadPool();
        List<String> sentCandidates = new CopyOnWriteArrayList<>();
        AtomicReference<String> engineConfigJson = new AtomicReference<>("");
        CountDownLatch candidateForwardLatch = new CountDownLatch(1);
        try (MockWebServer server = new MockWebServer()) {
            server.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest req) {
                    if ("/v1/signaling/ws".equals(req.getPath())) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override
                            public void onMessage(WebSocket ws, String text) {
                                try {
                                    JSONObject msg = new JSONObject(text);
                                    String type = msg.optString("type");
                                    String kind = msg.optString("kind");
                                    if ("signaling.auth".equals(type)) {
                                        ws.send(Json.obj(
                                            "type", "signaling.ready",
                                            "media_privacy_policy", "relay_only",
                                            "peer_encryption_required", true,
                                            "preflight_challenge", "chk-1",
                                            "ice_servers", new JSONArray()
                                        ).toString());
                                        ws.send(Json.obj("type", "signaling.message", "kind", "offer",
                                            "sdp", "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\n").toString());
                                    } else if ("signaling.message".equals(type) && "ice_candidate".equals(kind)) {
                                        sentCandidates.add(msg.optString("candidate"));
                                        candidateForwardLatch.countDown();
                                    } else if ("signaling.message".equals(type) && "preflight_evidence".equals(kind)) {
                                        ws.send(Json.obj(
                                            "type", "signaling.message",
                                            "version", 1,
                                            "kind", "preflight_evidence",
                                            "endpoint_role", "host",
                                            "preflight_ready", true,
                                            "preflight_challenge", "chk-1"
                                        ).toString());
                                    }
                                } catch (Exception ignored) {}
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            Endpoint ep = startHttps(server);
            GatewayApi api = new GatewayApi(ep, "tok-bob", "csrf-bob");
            api.seedPrincipal("default", "usr-bob", "bob", "member", 1L);

            WebRtcEngineClient fakeEngine = new WebRtcEngineClient() {
                @Override
                public long create(MddCoreBridge.AudioCallbacks a, MddCoreBridge.EventCallbacks ev,
                                   MddCoreBridge.DnsCallbacks d, long net, String cfgJson) {
                    engineConfigJson.set(cfgJson);
                    ev.onEvent(Json.obj("kind", "local_candidate", "candidate", "candidate:1 1 udp 2122260223 192.0.2.10 50000 typ host").toString());
                    ev.onEvent(Json.obj("kind", "local_candidate", "candidate", "candidate:2 1 udp 1686052607 198.51.100.2 50001 typ srflx").toString());
                    ev.onEvent(Json.obj("kind", "local_candidate", "candidate", "candidate:3 1 udp 41885439 203.0.113.5 50002 typ relay").toString());
                    return 77L;
                }
                @Override public void destroy(long handle) {}
                @Override public String createOffer(long handle) { return "{\"ok\":true,\"sdp\":\"v=0\"}"; }
                @Override public String restartIce(long handle) { return "{\"ok\":true,\"sdp\":\"v=0\"}"; }
                @Override public String acceptOffer(long handle, String sdp) { return "{\"ok\":true,\"sdp\":\"v=0\",\"username_fragment\":\"u1\"}"; }
                @Override public String acceptAnswer(long handle, String sdp) { return "{\"ok\":true}"; }
                @Override public String addCandidate(long handle, String cand) { return "{\"ok\":true}"; }
                @Override public String runPreflight(long handle, String challenge, int timeoutMs) {
                    return "{\"ok\":true,\"ready\":true,\"local_type\":\"relay\",\"remote_type\":\"relay\"}";
                }
                @Override public String promoteLive(long handle) { return "{\"ok\":true}"; }
                @Override public int pushUplinkPcm(long handle, byte[] pcm, int length) { return length; }
                @Override public long activeNetworkHandle(android.content.Context ctx) { return 0L; }
                @Override public String activeDnsServersJson(android.content.Context ctx) { return "[]"; }
                @Override public MddCoreBridge.DnsCallbacks networkScopedDns(android.content.Context ctx) { return null; }
            };

            WebRtcCallerAudio rtc = new WebRtcCallerAudio(null, api, io, fakeEngine, false, null);
            JSONObject readyRes = rtc.prepare(Json.obj(
                "signaling_ws_path", "/v1/signaling/ws",
                "signaling_grant", "sig-grant-1",
                "media_privacy_policy", "relay_only",
                "peer_encryption_required", true,
                "canary_challenge", "chk-1"
            ), 5_000L).get(8, TimeUnit.SECONDS);
            assertTrue(readyRes.getBoolean("ready"));
            assertTrue(candidateForwardLatch.await(3, TimeUnit.SECONDS));
            assertEquals("relay_only", new JSONObject(engineConfigJson.get()).getString("media_privacy_policy"));
            assertEquals("webrtc_turn", rtc.selectedTier());
            assertEquals("ONLY typ relay candidate may be forwarded under relay_only", 1, sentCandidates.size());
            assertTrue(sentCandidates.get(0).contains(" typ relay"));
            rtc.close();
            api.close();
        }

        // Case B: signaling.ready attempts silent downgrade to direct_allowed -> MUST fail closed!
        try (MockWebServer server = new MockWebServer()) {
            server.setDispatcher(new Dispatcher() {
                @Override
                public MockResponse dispatch(RecordedRequest req) {
                    if ("/v1/signaling/ws".equals(req.getPath())) {
                        return new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                            @Override
                            public void onMessage(WebSocket ws, String text) {
                                try {
                                    if ("signaling.auth".equals(new JSONObject(text).optString("type"))) {
                                        ws.send(Json.obj(
                                            "type", "signaling.ready",
                                            "media_privacy_policy", "direct_allowed",
                                            "ice_servers", new JSONArray()
                                        ).toString());
                                    }
                                } catch (Exception ignored) {}
                            }
                            @Override public void onClosing(WebSocket ws, int code, String reason) { ws.close(code, null); }
                        });
                    }
                    return new MockResponse().setResponseCode(404);
                }
            });
            Endpoint ep = startHttps(server);
            GatewayApi api = new GatewayApi(ep, "tok-bob", "csrf-bob");
            WebRtcCallerAudio rtc = new WebRtcCallerAudio(null, api, io, null, false, null);
            try {
                rtc.prepare(Json.obj(
                    "signaling_ws_path", "/v1/signaling/ws",
                    "signaling_grant", "sig-grant-2",
                    "media_privacy_policy", "relay_only"
                ), 5_000L).get(6, TimeUnit.SECONDS);
                fail("Silent downgrade from relay_only to direct_allowed MUST fail closed");
            } catch (Exception expected) {
                assertTrue(String.valueOf(expected.getMessage()).contains("media_privacy_policy_required"));
            } finally {
                rtc.close();
                api.close();
            }
        } finally {
            io.shutdownNow();
        }
    }

    @Test
    public void structured403And409DenialsAreProvenNotDispatchedInCallRecoveryAndMessageJournal() throws Exception {
        GatewayApi.Failure destRejected = new GatewayApi.Failure(403, Json.obj(
            "code", "destination_rejected",
            "layer", "number_policy",
            "dispatch_state", "not_dispatched",
            "dispatched", false,
            "retryable", false,
            "reason", "premium_rate_denied",
            "normalized_e164", "+19005550100",
            "dest_country", "US",
            "number_class", "premium"
        ));
        GatewayApi.Failure quotaExceeded = new GatewayApi.Failure(403, Json.obj(
            "code", "quota_exceeded",
            "layer", "usage_ledger",
            "dispatch_state", "not_dispatched",
            "dispatched", false,
            "retryable", false,
            "window", "monthly",
            "metric", "sms_parts",
            "limit", 10,
            "used", 10,
            "reserved", 0,
            "requested", 1,
            "resets_at", "2027-01-01T00:00:00Z"
        ));
        GatewayApi.Failure grantRevoked = new GatewayApi.Failure(403, Json.obj(
            "code", "grant_revoked",
            "layer", "authorization",
            "dispatch_state", "not_dispatched",
            "dispatched", false,
            "retryable", false,
            "line_id", "line-1",
            "capability", "dial_outbound"
        ));
        GatewayApi.Failure privacyRequired = new GatewayApi.Failure(403, Json.obj(
            "code", "media_privacy_policy_required",
            "layer", "authorization",
            "dispatch_state", "not_dispatched",
            "dispatched", false,
            "retryable", false,
            "line_id", "line-1",
            "capability", "media_privacy_policy"
        ));
        GatewayApi.Failure ownerRequired = new GatewayApi.Failure(403, Json.obj(
            "code", "owner_required",
            "layer", "authorization"
        ));
        GatewayApi.Failure opReused = new GatewayApi.Failure(409, Json.obj(
            "code", "operation_id_reused",
            "layer", "usage_ledger",
            "dispatch_state", "not_dispatched",
            "dispatched", false
        ));

        // 1. All 6 structured rejections are proven not_dispatched!
        for (GatewayApi.Failure f : new GatewayApi.Failure[]{
            destRejected, quotaExceeded, grantRevoked, privacyRequired, ownerRequired, opReused
        }) {
            assertTrue("Expected proven not_dispatched for " + f.code, f.isProvenNotDispatched());
        }
        assertEquals("US", destRejected.destCountry);
        assertEquals("premium", destRejected.numberClass);
        assertEquals("premium_rate_denied", destRejected.reason);
        assertEquals("monthly", quotaExceeded.window);
        assertEquals("sms_parts", quotaExceeded.metric);
        assertEquals(10L, quotaExceeded.limit);
        assertEquals(10L, quotaExceeded.used);
        assertEquals("2027-01-01T00:00:00Z", quotaExceeded.resetsAt);

        // 2. UiLabels maps each structured code to its localized string resource!
        assertEquals(R.string.error_destination_rejected, UiLabels.failureUiText(destRejected).resource);
        assertEquals(R.string.error_quota_exceeded, UiLabels.failureUiText(quotaExceeded).resource);
        assertEquals(R.string.error_grant_revoked, UiLabels.failureUiText(grantRevoked).resource);
        assertEquals(R.string.error_media_privacy_required, UiLabels.failureUiText(privacyRequired).resource);
        assertEquals(R.string.error_owner_required, UiLabels.failureUiText(ownerRequired).resource);
        assertEquals(R.string.error_operation_id_reused, UiLabels.failureUiText(opReused).resource);

        // 3. CallRecovery classifies all 6 as deterministic rejectedAdmission across hosted, vowifi, and cellular!
        JSONObject vowifiLine = memberLine("line-1", "8901000000000000001", "Line 1", "+12025550101",
            true, true, true, true, true, "own_only", "relay_only");
        JSONObject hostedLine = new JSONObject(vowifiLine.toString())
            .put("execution_mode", "agent_hosted").put("management", "host_only");
        CallPlan hostedPlan = new CallPlan(hostedLine, "vowifi", "+19005550100", null);
        CallPlan vowifiPlan = new CallPlan(vowifiLine, "vowifi", "+19005550100", null);
        CallPlan cellPlan = new CallPlan(vowifiLine, "cellular", "+19005550100", null);
        for (CallPlan p : new CallPlan[]{hostedPlan, vowifiPlan, cellPlan}) {
            assertTrue(CallRecovery.rejectedAdmission(p, destRejected));
            assertTrue(CallRecovery.rejectedAdmission(p, quotaExceeded));
            assertTrue(CallRecovery.rejectedAdmission(p, grantRevoked));
            assertTrue(CallRecovery.rejectedAdmission(p, privacyRequired));
            assertTrue(CallRecovery.rejectedAdmission(p, opReused));
        }

        // 4. MessageJournal marks pre-dispatch structured denial as resolved not_dispatched with metadata!
        JSONObject cfg = new JSONObject();
        MessageJournal.begin(cfg, "scope-bob", "op-dest-1", vowifiLine, "vowifi", "+19005550100", "hello");
        MessageJournal.notDispatched(cfg, "scope-bob", "op-dest-1");
        MessageJournal.failure(cfg, "scope-bob", "op-dest-1", destRejected);
        JSONObject rec = MessageJournal.find(cfg, "scope-bob", "op-dest-1");
        assertTrue("Structured 403 must be resolved (never uncertain)", MessageJournal.resolved(rec));
        assertEquals("not_dispatched", rec.getString("state"));
        assertEquals("destination_rejected", rec.getString("error_code"));
        assertEquals("US", rec.getString("dest_country"));
        assertEquals("premium", rec.getString("number_class"));
        assertEquals("premium_rate_denied", rec.getString("reason"));

        MessageJournal.begin(cfg, "scope-bob", "op-quota-1", vowifiLine, "vowifi", "+12025550199", "hello");
        MessageJournal.notDispatched(cfg, "scope-bob", "op-quota-1");
        MessageJournal.failure(cfg, "scope-bob", "op-quota-1", quotaExceeded);
        JSONObject qRec = MessageJournal.find(cfg, "scope-bob", "op-quota-1");
        assertTrue(MessageJournal.resolved(qRec));
        assertEquals("quota_exceeded", qRec.getString("error_code"));
        assertEquals("monthly", qRec.getString("window"));
        assertEquals("sms_parts", qRec.getString("metric"));
        assertEquals(10L, qRec.getLong("limit"));
        assertEquals("2027-01-01T00:00:00Z", qRec.getString("resets_at"));
    }
}
