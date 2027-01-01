package com.lovitus.mddagent;

import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okhttp3.mockwebserver.MockResponse;
import okhttp3.mockwebserver.MockWebServer;
import okhttp3.tls.HandshakeCertificates;
import okhttp3.tls.HeldCertificate;

import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.net.SocketTimeoutException;
import java.security.cert.CertificateException;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import javax.net.ssl.SSLHandshakeException;
import javax.net.ssl.SSLPeerUnverifiedException;

import static org.junit.Assert.*;

/**
 * Deterministic JVM regression tests for Android session auto-renewal, non-JSON gateway restart
 * handling, remembered-login whitespace matching, and Link Doze-wake nudging.
 */
public class SessionRenewalAndDozeRecoveryTest {

    @Test
    public void nonJson502DuringCoreRestartThrowsRetryableGatewayFailureInsteadOfJsonException() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.start();
            server.enqueue(new MockResponse()
                .setResponseCode(502)
                .setHeader("Content-Type", "text/html")
                .setBody("<html><body>502 Bad Gateway</body></html>"));
            String origin = server.url("/").toString();
            GatewayApi api = new GatewayApi(new Endpoint(origin, Json.sha(cert.certificate().getEncoded())), "", "");
            try {
                api.login("admin", "secret");
                fail("Expected GatewayApi.Failure(502)");
            } catch (Exception ex) {
                assertTrue("Non-JSON 502 must throw GatewayApi.Failure (IOException), got: " + ex,
                    ex instanceof GatewayApi.Failure);
                GatewayApi.Failure gf = (GatewayApi.Failure) ex;
                assertEquals(502, gf.status);
                assertTrue("502 must be classified as retryable for renewSession",
                    AgentService.isRetryableRenewFailure(gf));
            } finally {
                api.close();
            }
        }
    }

    @Test
    public void nonJson401ThrowsNonRetryableGatewayFailure() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.start();
            server.enqueue(new MockResponse()
                .setResponseCode(401)
                .setBody("Unauthorized"));
            String origin = server.url("/").toString();
            GatewayApi api = new GatewayApi(new Endpoint(origin, Json.sha(cert.certificate().getEncoded())), "", "");
            try {
                api.login("admin", "wrong");
                fail("Expected GatewayApi.Failure(401)");
            } catch (Exception ex) {
                assertTrue("Expected GatewayApi.Failure(401), got: " + ex, ex instanceof GatewayApi.Failure);
                GatewayApi.Failure gf = (GatewayApi.Failure) ex;
                assertEquals(401, gf.status);
                assertFalse("401 must NEVER be retried automatically",
                    AgentService.isRetryableRenewFailure(gf));
            } finally {
                api.close();
            }
        }
    }

    @Test
    public void malformed200BodyThrowsRetryableIoException() throws Exception {
        try {
            GatewayApi.parseResponseBody(200, "<html>captive portal</html>");
            fail("Expected IOException for malformed 200 JSON");
        } catch (IOException ex) {
            assertFalse("Malformed 200 is transport/proxy IOException, not Failure", ex instanceof GatewayApi.Failure);
            assertTrue("Malformed 200 should be retryable", AgentService.isRetryableRenewFailure(ex));
        }
    }

    @Test
    public void retryableRenewFailureClassificationMatrix() {
        // Retryable transient transport & server-restart statuses
        assertTrue(AgentService.isRetryableRenewFailure(new IOException("network unreachable")));
        assertTrue(AgentService.isRetryableRenewFailure(new SocketTimeoutException("connect timed out")));
        assertTrue(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(500, new JSONObject())));
        assertTrue(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(502, new JSONObject())));
        assertTrue(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(503, new JSONObject())));
        assertTrue(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(504, new JSONObject())));
        assertTrue(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(429, new JSONObject())));
        assertTrue(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(408, new JSONObject())));

        // Strictly non-retryable auth, policy, redirect, local config, and TLS pin identity failures
        assertFalse(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(400, new JSONObject())));
        assertFalse(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(401, new JSONObject())));
        assertFalse(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(403, new JSONObject())));
        assertFalse(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(404, new JSONObject())));
        assertFalse(AgentService.isRetryableRenewFailure(new GatewayApi.Failure(307, new JSONObject())));
        assertFalse(AgentService.isRetryableRenewFailure(new IllegalStateException("Sign in required")));
        SSLHandshakeException certPinMismatch = new SSLHandshakeException("pin mismatch");
        certPinMismatch.initCause(new CertificateException("Server certificate changed"));
        assertFalse(AgentService.isRetryableRenewFailure(certPinMismatch));
        assertFalse(AgentService.isRetryableRenewFailure(new SSLPeerUnverifiedException("unverified")));
    }

    @Test
    public void rememberedRenewUsernameTrimsWhitespaceAndEnforcesOriginAndRememberGuards() throws Exception {
        Endpoint active = new Endpoint("https://gateway.example:8443", "");
        JSONObject withTrailingSpace = Json.obj(
            "server", "https://gateway.example:8443",
            "username", "owner",
            "login_profile", Json.obj(
                "server", "https://gateway.example:8443",
                "username", "  owner  ",
                "password", "pass123",
                "remember", true
            )
        );
        assertEquals("owner", AgentService.resolveRememberedRenewUsername(withTrailingSpace, active));

        // remember=false must refuse auto-renewal
        JSONObject notRemembered = Json.obj(
            "server", "https://gateway.example:8443",
            "username", "owner",
            "login_profile", Json.obj(
                "server", "https://gateway.example:8443",
                "username", "owner",
                "password", "pass123",
                "remember", false
            )
        );
        assertEquals("", AgentService.resolveRememberedRenewUsername(notRemembered, active));

        // empty password must refuse auto-renewal
        JSONObject emptyPassword = Json.obj(
            "server", "https://gateway.example:8443",
            "username", "owner",
            "login_profile", Json.obj(
                "server", "https://gateway.example:8443",
                "username", "owner",
                "password", "",
                "remember", true
            )
        );
        assertEquals("", AgentService.resolveRememberedRenewUsername(emptyPassword, active));

        // different server origin must refuse auto-renewal
        JSONObject differentOrigin = Json.obj(
            "server", "https://gateway.example:8443",
            "username", "owner",
            "login_profile", Json.obj(
                "server", "https://other.example:8443",
                "username", "owner",
                "password", "pass123",
                "remember", true
            )
        );
        assertEquals("", AgentService.resolveRememberedRenewUsername(differentOrigin, active));

        // different draft username must refuse auto-renewal
        JSONObject differentUser = Json.obj(
            "server", "https://gateway.example:8443",
            "username", "owner",
            "login_profile", Json.obj(
                "server", "https://gateway.example:8443",
                "username", "other_user",
                "password", "pass123",
                "remember", true
            )
        );
        assertEquals("", AgentService.resolveRememberedRenewUsername(differentUser, active));
    }

    @Test
    public void linkNudgeIfDisconnectedImmediatelyRecoversBackedOffSocketWithoutDisturbingHealthyOrTerminalLinks() throws Exception {
        HeldCertificate cert = new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        ScheduledExecutorService loop = Executors.newSingleThreadScheduledExecutor();
        try (MockWebServer server = new MockWebServer()) {
            server.useHttps(new HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false);
            server.start();
            String origin = server.url("/").toString();
            GatewayApi api = new GatewayApi(new Endpoint(origin, Json.sha(cert.certificate().getEncoded())), "tok", "csrf");
            try {
                // Attempt 1: transient 503 forces retry backoff (next attempt would sleep >=500ms-30s).
                server.enqueue(new MockResponse().setResponseCode(503).setBody("restarting"));

                // Attempt 2: healthy upgrade + mobile.snapshot
                CountDownLatch serverOpened = new CountDownLatch(1);
                AtomicInteger upgrades = new AtomicInteger(0);
                AtomicReference<WebSocket> serverWsRef = new AtomicReference<>();
                server.enqueue(new MockResponse().withWebSocketUpgrade(new WebSocketListener() {
                    @Override
                    public void onOpen(WebSocket ws, Response response) {
                        upgrades.incrementAndGet();
                        serverWsRef.set(ws);
                        serverOpened.countDown();
                        ws.send(Json.obj("type", "mobile.snapshot", "schema_version", 1, "data", new JSONObject()).toString());
                    }
                }));

                CountDownLatch firstFailed = new CountDownLatch(1);
                CountDownLatch onlineLatch = new CountDownLatch(1);
                Link link = new Link(api, loop, "/v1/mobile/ws", "", "", "proc-nudge-1", new Link.Events() {
                    @Override public void message(JSONObject o) {}
                    @Override public void state(int label, boolean connected) {
                        if (!connected && label == R.string.link_wait_network) firstFailed.countDown();
                        if (connected) onlineLatch.countDown();
                    }
                });
                try {
                    link.connect();
                    assertTrue("Initial 503 failure should occur quickly", firstFailed.await(3, TimeUnit.SECONDS));
                    assertFalse(link.isTerminal());
                    assertFalse(link.isConnected());

                    // Immediately nudge without waiting for backoff timer
                    link.nudgeIfDisconnected();
                    assertTrue("nudgeIfDisconnected must reconnect promptly", onlineLatch.await(3, TimeUnit.SECONDS));
                    assertTrue(link.isConnected());
                    assertEquals(1, upgrades.get());

                    // Nudging an already connected healthy link must be a strict no-op
                    link.nudgeIfDisconnected();
                    Thread.sleep(200);
                    assertTrue("Healthy link must remain connected", link.isConnected());
                    assertEquals("Healthy link must not open a second WebSocket", 1, upgrades.get());
                } finally {
                    link.close();
                }

                // Terminal 401 link must NEVER be nudged into reconnecting without sessionRenewed()
                server.enqueue(new MockResponse().setResponseCode(401).setBody("expired"));
                CountDownLatch authRequiredLatch = new CountDownLatch(1);
                Link terminalLink = new Link(api, loop, "/v1/mobile/ws", "", "", "proc-nudge-2", new Link.Events() {
                    @Override public void message(JSONObject o) {}
                    @Override public void state(int label, boolean connected) {}
                    @Override public void authenticationRequired() { authRequiredLatch.countDown(); }
                });
                try {
                    terminalLink.connect();
                    assertTrue("401 should trigger authenticationRequired", authRequiredLatch.await(3, TimeUnit.SECONDS));
                    assertTrue("401 must mark link terminal", terminalLink.isTerminal());
                    int reqBeforeNudge = server.getRequestCount();
                    terminalLink.nudgeIfDisconnected();
                    Thread.sleep(250);
                    assertEquals("nudgeIfDisconnected must not hit server for terminal 401 link",
                        reqBeforeNudge, server.getRequestCount());
                } finally {
                    terminalLink.close();
                }
            } finally {
                api.close();
            }
        } finally {
            loop.shutdownNow();
        }
    }
}
