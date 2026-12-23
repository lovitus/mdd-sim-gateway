package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.nativebridge.MddCoreBridge;
import com.lovitus.mddagent.storage.EncryptedJsonStore;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.util.Arrays;
import java.util.Collections;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;

/**
 * Table-driven security/precedence tests for LocalProxyPoolStore and LocalVowifiController
 * per-card / per-IMEI local proxy routing and fail-closed missing-proxy protection.
 */
public class LocalProxyPoolStoreTest {
    private static final String READER = "2ce3:9563:LOCAL01";
    private static final String CARD_UK = "8944110000000002420";
    private static final String VALID_IMEI_1 = "358240051111110";
    private static final String VALID_IMEI_2 = "490154203237518";

    @Test
    public void imeiLuhnValidationTableAndGeneratorProduceValidCheckDigits() {
        Object[][] cases = new Object[][]{
            {"", false},
            {LocalProxyPoolStore.PRESET_DEFAULT_IMEI, true},
            {VALID_IMEI_1, true},
            {VALID_IMEI_2, true},
            {"  " + VALID_IMEI_2 + " ", true},
            {"490154203237519", false}, // wrong Luhn check digit
            {"35824005111111", false},  // 14 digits
            {"3582400511111100", false}, // 16 digits
            {"35824005111111a", false}, // non-digit
        };
        for (Object[] tc : cases) {
            String input = (String) tc[0];
            boolean expected = (Boolean) tc[1];
            assertEquals("IMEI validation mismatch for '" + input + "'",
                expected, LocalProxyPoolStore.isValidImei(input));
        }

        for (int i = 0; i < 32; i++) {
            String gen = LocalProxyPoolStore.generateValidImei();
            assertEquals(15, gen.length());
            assertTrue("Generated IMEI failed Luhn check: " + gen, LocalProxyPoolStore.isValidImei(gen));
        }
    }

    @Test
    public void redactedSummaryHidesCredentialsWhileWireJsonPreservesClientProxySchema() throws Exception {
        LocalProxyPoolStore.ProxyProfile ss = new LocalProxyPoolStore.ProxyProfile(
            "uk-ss",
            "",
            LocalProxyPoolStore.TYPE_NODE,
            "",
            0,
            "",
            "",
            "ss://YWVzLTI1Ni1nY206c3VwZXItc2VjcmV0LXBhc3M@gb-exit.example.test:8388#UK%20Exit"
        );
        assertEquals("UK Exit", ss.name);
        String summary = ss.redactedSummary();
        assertTrue(summary.contains("SS"));
        assertTrue(summary.contains("gb-exit.example.test:8388"));
        assertFalse(summary.contains("YWVzLTI1Ni1nY20"));
        assertFalse(summary.contains("super-secret-pass"));

        LocalProxyPoolStore.ProxyProfile socks = new LocalProxyPoolStore.ProxyProfile(
            "uk-socks",
            "Office SOCKS5",
            LocalProxyPoolStore.TYPE_SOCKS5,
            "127.0.0.1",
            1080,
            "alice",
            "top-secret-pw",
            ""
        );
        assertFalse(socks.redactedSummary().contains("top-secret-pw"));
        JSONObject wire = socks.toClientProxyJson();
        assertEquals("uk-socks", wire.getString("id"));
        assertEquals("socks5", wire.getString("type"));
        assertEquals("127.0.0.1", wire.getString("server"));
        assertEquals(1080, wire.getInt("port"));
        assertEquals("alice", wire.getString("username"));
        assertEquals("top-secret-pw", wire.getString("password"));
    }

    @Test
    public void resolvePrecedenceDeletionGuardAndFailClosedMissingProfile() throws Exception {
        EncryptedJsonStore.InMemoryBackend mem = new EncryptedJsonStore.InMemoryBackend();
        EncryptedJsonStore rawStore = new EncryptedJsonStore(mem, "test-proxy-pool");
        LocalProxyPoolStore pool = new LocalProxyPoolStore(rawStore);

        // 1. Default route is Direct with built-in preset 15-digit registration IMEI
        LocalProxyPoolStore.ResolvedRoute def = pool.resolveForCard(CARD_UK, "");
        assertTrue(def.isDirect());
        assertEquals(LocalProxyPoolStore.PRESET_DEFAULT_IMEI, def.effectiveImei);
        assertTrue(LocalProxyPoolStore.isValidImei(def.effectiveImei));

        // 2. Add two proxy profiles
        LocalProxyPoolStore.ProxyProfile ukProf = new LocalProxyPoolStore.ProxyProfile(
            "prof-uk", "UK Residential", LocalProxyPoolStore.TYPE_NODE,
            "", 0, "", "", "socks5://127.0.0.1:11080#UK"
        );
        LocalProxyPoolStore.ProxyProfile deProf = new LocalProxyPoolStore.ProxyProfile(
            "prof-de", "DE Exit", LocalProxyPoolStore.TYPE_SOCKS5,
            "127.0.0.1", 11081, "", "", ""
        );
        pool.upsertProfile(ukProf);
        pool.upsertProfile(deProf);

        // 3. Default binding set to Direct with VALID_IMEI_1, while CARD_UK binds VALID_IMEI_2 -> prof-uk
        pool.saveLocalBinding("", VALID_IMEI_1, LocalProxyPoolStore.MODE_DIRECT);
        pool.saveLocalBinding(CARD_UK, VALID_IMEI_2, "prof-uk");

        // Card-specific binding must NOT be shadowed by default IMEI's Direct entry
        LocalProxyPoolStore.ResolvedRoute ukRoute = pool.resolveForCard(CARD_UK, "");
        assertFalse(ukRoute.isDirect());
        assertEquals(VALID_IMEI_2, ukRoute.effectiveImei);
        assertEquals("prof-uk", ukRoute.proxyId);
        assertEquals("UK Residential", ukRoute.profile.name);

        // Unbound card falls back to default IMEI + Direct
        LocalProxyPoolStore.ResolvedRoute otherCard = pool.resolveForCard("8933100000000009999", "");
        assertTrue(otherCard.isDirect());
        assertEquals(VALID_IMEI_1, otherCard.effectiveImei);

        // 4. Bound proxy cannot be deleted until unbound
        assertThrows(IOException.class, () -> pool.deleteProfile("prof-uk"));
        pool.deleteProfile("prof-de"); // Unbound profile deletes cleanly
        assertNull(pool.snapshot().findProfile("prof-de"));

        // Removing the ICCID binding resets CARD_UK to default Direct so deletion is unblocked, then re-bind
        pool.removeCardBinding(CARD_UK);
        assertTrue(pool.resolveForCard(CARD_UK, "").isDirect());
        assertFalse(pool.isProfileBound("prof-uk"));
        pool.saveLocalBinding(CARD_UK, VALID_IMEI_2, "prof-uk");

        // Legacy v1 encrypted store with imei_bindings migrates one-way onto matching card_bindings
        rawStore.update(root -> {
            JSONObject legacyImei = new JSONObject();
            legacyImei.put(VALID_IMEI_2, "prof-uk");
            root.put("imei_bindings", legacyImei);
            JSONObject cards = new JSONObject();
            JSONObject c = new JSONObject();
            c.put("card_id", CARD_UK);
            c.put("imei", VALID_IMEI_2);
            c.put("proxy_id", LocalProxyPoolStore.MODE_DIRECT);
            cards.put(CARD_UK, c);
            root.put("card_bindings", cards);
            return true;
        });
        LocalProxyPoolStore.ResolvedRoute migrated = pool.resolveForCard(CARD_UK, "");
        assertFalse(migrated.isDirect());
        assertEquals("prof-uk", migrated.proxyId);
        // Next save strips legacy imei_bindings key completely
        pool.saveLocalBinding(CARD_UK, VALID_IMEI_2, "prof-uk");
        assertFalse(rawStore.snapshot().has("imei_bindings"));

        // 5. Corrupt/external removal of a bound profile must fail closed without falling back to Direct
        rawStore.update(root -> {
            root.put("profiles", new JSONArray());
            return true;
        });
        IOException err = assertThrows(IOException.class, () -> pool.resolveForCard(CARD_UK, ""));
        assertTrue(err.getMessage().contains("refusing direct fallback"));
    }

    private static final class SpyVowifiBridge implements UsbReaderArbiter.CoreBridgeClient {
        final AtomicReference<String> lastRegisterJson = new AtomicReference<>("");
        final AtomicReference<String> lastProxyTestJson = new AtomicReference<>("");
        final AtomicInteger registerCalls = new AtomicInteger();

        @Override
        public long initRuntime(MddCoreBridge.ApduCallbacks apdu, MddCoreBridge.AudioCallbacks audio,
                                MddCoreBridge.EventCallbacks events, MddCoreBridge.DnsCallbacks dns, String dnsServersJson) {
            return 77L;
        }
        @Override public void destroyRuntime(long handle) {}
        @Override public int updateDnsServers(long handle, String dnsServersJson) { return 0; }

        @Override
        public String simReadIdentity(long handle) {
            return Json.obj(
                "ok", true,
                "iccid", CARD_UK,
                "imsi", "234330000000001",
                "mcc", "234",
                "mnc", "33",
                "msisdn", "+447700900111"
            ).toString();
        }

        @Override public String esimListProfiles(long handle) { return "{\"ok\":true,\"profiles\":[]}"; }
        @Override public String esimSetProfileState(long handle, String iccid, boolean enabled) { return "{\"ok\":true}"; }
        @Override public String esimDeleteProfile(long handle, String iccid) { return "{\"ok\":true}"; }
        @Override public String esimListNotifications(long handle) { return "{\"ok\":true,\"notifications\":[]}"; }
        @Override public String esimReplayNotification(long handle, String requestJson) { return "{\"ok\":true}"; }
        @Override public String esimRemoveNotification(long handle, long sequenceNumber) { return "{\"ok\":true}"; }
        @Override public String esimDownloadProfile(long handle, String requestJson) { return "{\"ok\":true}"; }

        @Override
        public String proxyTest(long handle, String requestJson) {
            lastProxyTestJson.set(requestJson);
            return Json.obj(
                "ok", true,
                "udp_ready", true,
                "latency_ms", 42,
                "exit_country", "GB",
                "exit_ip", "203.0.113.10"
            ).toString();
        }

        @Override
        public String vowifiRegister(long handle, String configJson) {
            registerCalls.incrementAndGet();
            lastRegisterJson.set(configJson);
            return Json.obj(
                "ok", true,
                "status", Json.obj(
                    "status_code", "ready",
                    "tunnel_ready", true,
                    "ims_registered", true,
                    "voice_available", true,
                    "messaging_available", true,
                    "local_ip", "10.88.0.9",
                    "epdg_address", "epdg.epc.mnc033.mcc234.pub.3gppnetwork.org"
                )
            ).toString();
        }

        @Override public String vowifiUnregister(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiStatus(long handle) { return "{\"ok\":true}"; }
        @Override public String vowifiDial(long handle, String callId, String callee) { return "{\"ok\":true}"; }
        @Override public String vowifiAnswer(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiReject(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiHangup(long handle, String callId) { return "{\"ok\":true}"; }
        @Override public String vowifiSendDtmf(long handle, String callId, String signal, int durationMs) { return "{\"ok\":true}"; }
        @Override public String vowifiSendSms(long handle, String messageId, String recipient, String body) { return "{\"ok\":true}"; }
        @Override public int pushUplinkPcm(long handle, int sampleRate, byte[] pcm, int length) { return 0; }
    }

    @Test
    public void localVowifiRegisterPassesBoundImeiAndProxyProfileAndFailsClosedWhenMissing() throws Exception {
        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> new UsbReaderArbiter.CardTransport() {
                @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
                @Override public void select(String application) {}
                @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
                @Override public long getInsertionGeneration() { return 1L; }
                @Override public boolean isClosed() { return false; }
                @Override public void status() {}
                @Override public void close() {}
            },
            null,
            null
        );
        arbiter.onAttached(READER, "CCID Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);

        EncryptedJsonStore.InMemoryBackend mem = new EncryptedJsonStore.InMemoryBackend();
        EncryptedJsonStore rawStore = new EncryptedJsonStore(mem, "ctrl-proxy-pool");
        LocalProxyPoolStore pool = new LocalProxyPoolStore(rawStore);
        LocalProxyPoolStore.ProxyProfile ukSs = new LocalProxyPoolStore.ProxyProfile(
            "uk-node", "UK SingBox Exit", LocalProxyPoolStore.TYPE_NODE,
            "", 0, "", "", "ss://YWVzLTI1Ni1nY206dGVzdC1zZWNyZXQ@198.51.100.20:8388#UK"
        );
        pool.upsertProfile(ukSs);
        pool.saveLocalBinding(CARD_UK, VALID_IMEI_2, "uk-node");

        SpyVowifiBridge spy = new SpyVowifiBridge();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, spy, false, LocalHistoryStore.inMemory(), pool);

        // Probe proxy UDP readiness
        JSONObject probe = ctrl.testProxyProfile(ukSs, true);
        assertTrue(probe.getBoolean("ok"));
        assertTrue(probe.getBoolean("udp_ready"));
        assertEquals("GB", probe.getString("exit_country"));
        JSONObject probeReq = new JSONObject(spy.lastProxyTestJson.get());
        assertEquals("uk-node", probeReq.getJSONObject("profile").getString("id"));
        assertTrue(probeReq.getBoolean("check_exit"));

        // Register without pre-cached simIdentity: controller pre-reads ICCID and resolves CARD_UK binding
        LocalVowifiController.State st = ctrl.register(READER, null);
        assertEquals(LocalVowifiController.RegistrationState.REGISTERED, st.registrationState);
        assertEquals("UK SingBox Exit", st.activeProxyName);
        assertEquals(1, spy.registerCalls.get());

        JSONObject regPayload = new JSONObject(spy.lastRegisterJson.get());
        assertEquals(VALID_IMEI_2, regPayload.getString("imei"));
        assertEquals(CARD_UK, regPayload.getString("iccid"));
        JSONObject proxyObj = regPayload.getJSONObject("proxy_profile");
        assertEquals("uk-node", proxyObj.getString("id"));
        assertEquals("node", proxyObj.getString("type"));

        // Fail-closed: if bound profile disappears, register() aborts BEFORE calling vowifiRegister
        rawStore.update(root -> {
            root.put("profiles", new JSONArray());
            return true;
        });
        assertThrows(IOException.class, () -> ctrl.register(READER, null));
        assertEquals("vowifiRegister must not be invoked when bound proxy is missing",
            1, spy.registerCalls.get());
        LocalVowifiController.State failed = ctrl.state();
        assertEquals(LocalVowifiController.RegistrationState.FAILED, failed.registrationState);
        assertEquals("proxy_binding_invalid", failed.statusCode);
        assertEquals("proxy", failed.failedLayer);
        assertEquals("", failed.activeProxyName);
    }

    @Test
    public void unreadableStoreFailsClosedWithoutDirectFallback() throws Exception {
        EncryptedJsonStore failingStore = new EncryptedJsonStore(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() throws IOException { throw new IOException("Keystore AEADTagMismatch"); }
            @Override public void write(JSONObject root) throws IOException { throw new IOException("read-only"); }
        }, "unreadable-pool");
        LocalProxyPoolStore pool = new LocalProxyPoolStore(failingStore);

        assertFalse(pool.isHealthy());
        assertFalse(pool.snapshot().healthy);
        assertThrows(LocalProxyPoolStore.PoolUnreadableException.class, () -> pool.resolveForCard(CARD_UK, ""));

        UsbReaderArbiter arbiter = new UsbReaderArbiter(
            (key, reset) -> new UsbReaderArbiter.CardTransport() {
                @Override public byte[] transmit(byte[] command) { return new byte[]{(byte) 0x90, 0x00}; }
                @Override public void select(String application) {}
                @Override public byte[] getAtr() { return new byte[]{0x3B, 0x00}; }
                @Override public long getInsertionGeneration() { return 1L; }
                @Override public boolean isClosed() { return false; }
                @Override public void status() {}
                @Override public void close() {}
            }, null, null);
        arbiter.onAttached(READER, "CCID Reader", true, UsbReaderArbiter.OwnerMode.LOCAL_OWNED);
        SpyVowifiBridge spy = new SpyVowifiBridge();
        LocalVowifiController ctrl = new LocalVowifiController(
            null, arbiter, spy, false, LocalHistoryStore.inMemory(), pool);

        assertThrows(LocalProxyPoolStore.PoolUnreadableException.class, () -> ctrl.register(READER, null));
        assertEquals(0, spy.registerCalls.get());
        assertEquals("proxy_pool_unreadable", ctrl.state().statusCode);
        assertEquals("proxy", ctrl.state().failedLayer);
        assertFalse(ctrl.state().desiredRegistered);
    }

    @Test
    public void legacyImeiBindingsMigrateAllSiblingCardsAtomically() throws Exception {
        final String CARD_FR = "8933100000000008811";
        EncryptedJsonStore.InMemoryBackend mem = new EncryptedJsonStore.InMemoryBackend();
        EncryptedJsonStore rawStore = new EncryptedJsonStore(mem, "legacy-migrate");
        LocalProxyPoolStore pool = new LocalProxyPoolStore(rawStore);
        pool.upsertProfile(new LocalProxyPoolStore.ProxyProfile(
            "prof-uk", "UK Exit", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.1", 1080, "", "", ""));
        pool.upsertProfile(new LocalProxyPoolStore.ProxyProfile(
            "prof-fr", "FR Exit", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.2", 1080, "", "", ""));

        rawStore.update(root -> {
            JSONObject legacy = new JSONObject();
            legacy.put(VALID_IMEI_1, "prof-uk");
            legacy.put(VALID_IMEI_2, "prof-fr");
            root.put("imei_bindings", legacy);

            JSONObject cards = new JSONObject();
            cards.put(CARD_UK, Json.obj("card_id", CARD_UK, "imei", VALID_IMEI_1, "proxy_id", LocalProxyPoolStore.MODE_DIRECT));
            cards.put(CARD_FR, Json.obj("card_id", CARD_FR, "imei", VALID_IMEI_2, "proxy_id", LocalProxyPoolStore.MODE_DIRECT));
            root.put("card_bindings", cards);
            return true;
        });

        // Saving only CARD_UK must migrate CARD_FR too before stripping legacy imei_bindings!
        pool.saveLocalBinding(CARD_UK, VALID_IMEI_1, "prof-uk");
        assertFalse(rawStore.snapshot().has("imei_bindings"));
        LocalProxyPoolStore.ResolvedRoute frRoute = pool.resolveForCard(CARD_FR, "");
        assertFalse("Sibling card's legacy binding must not be stripped to Direct", frRoute.isDirect());
        assertEquals("prof-fr", frRoute.proxyId);
    }

    @Test
    public void batchImportSubscriptionSyncDeletePreserveBoundNodesAndRedactUrl() throws Exception {
        LocalProxyPoolStore pool = LocalProxyPoolStore.inMemory();

        // 1. Batch import preserves IDs on update
        LocalProxyPoolStore.ProxyProfile p1 = new LocalProxyPoolStore.ProxyProfile(
            "", "UK Node A", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.10", 1080, "", "", "");
        LocalProxyPoolStore.ProxyProfile p2 = new LocalProxyPoolStore.ProxyProfile(
            "", "DE Node B", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.11", 1080, "", "", "");
        LocalProxyPoolStore.ImportBatchResult r1 = pool.importBatchProfiles(Arrays.asList(p1, p2));
        assertEquals(2, r1.added);
        assertEquals(0, r1.updated);
        String origUkId = pool.snapshot().profiles.get(0).id;

        LocalProxyPoolStore.ProxyProfile p1Updated = new LocalProxyPoolStore.ProxyProfile(
            "", "UK Node A", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.99", 1081, "", "", "");
        LocalProxyPoolStore.ProxyProfile p3 = new LocalProxyPoolStore.ProxyProfile(
            "", "JP Node C", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.12", 1080, "", "", "");
        LocalProxyPoolStore.ImportBatchResult r2 = pool.importBatchProfiles(Arrays.asList(p1Updated, p3));
        assertEquals(1, r2.added);
        assertEquals(1, r2.updated);
        assertEquals(origUkId, pool.snapshot().findProfile(origUkId).id);
        assertEquals("198.51.100.99", pool.snapshot().findProfile(origUkId).server);

        // 2. Subscription sync + path-token redaction + bound-node hijack protection + conditional delete guard
        LocalProxyPoolStore.SubscriptionSource sub = pool.syncSubscription(
            "", "Test Feed", "https://user:supersecret@sub.example.test/api/v1/secretpathtoken888/feed?token=topsecret999&type=clash",
            Arrays.asList(
                new LocalProxyPoolStore.ProxyProfile("", "Sub UK", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.21", 1080, "", "", ""),
                new LocalProxyPoolStore.ProxyProfile("", "Sub US", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.22", 1080, "", "", "")
            )
        );
        assertFalse(sub.redactedUrl().contains("supersecret"));
        assertFalse(sub.redactedUrl().contains("topsecret999"));
        assertFalse(sub.redactedUrl().contains("secretpathtoken888"));
        assertEquals("https://sub.example.test/...", sub.redactedUrl());
        assertEquals(2, sub.nodeCount);

        String subUkId = "";
        for (LocalProxyPoolStore.ProxyProfile p : pool.snapshot().profiles) {
            if ("Sub UK".equals(p.name)) subUkId = p.id;
        }
        assertFalse(subUkId.isEmpty());
        pool.saveLocalBinding(CARD_UK, "", subUkId);

        // Modified feed reuses display name "Sub UK" with a DIFFERENT server IP -> MUST NOT hijack CARD_UK's pinned server!
        // Original bound "Sub UK" (198.51.100.21) detaches intact; modified "Sub UK" (203.0.113.99) gets a fresh ID.
        LocalProxyPoolStore.SubscriptionSource subV2 = pool.syncExistingSubscription(
            sub.id, sub.revision, sub.name, sub.url,
            Arrays.asList(
                new LocalProxyPoolStore.ProxyProfile("", "Sub UK", LocalProxyPoolStore.TYPE_SOCKS5, "203.0.113.99", 1080, "", "", ""),
                new LocalProxyPoolStore.ProxyProfile("", "Sub SG", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.23", 1080, "", "", ""),
                new LocalProxyPoolStore.ProxyProfile("", "Sub FR", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.24", 1080, "", "", "")
            )
        );
        LocalProxyPoolStore.ResolvedRoute stillResolved = pool.resolveForCard(CARD_UK, "");
        assertEquals(subUkId, stillResolved.proxyId);
        assertEquals("198.51.100.21", stillResolved.profile.server);
        assertEquals("", stillResolved.profile.subscriptionId);

        // Late failure from stale revision 1 MUST NOT overwrite newer successful revision 2!
        assertFalse(pool.recordSubscriptionError(sub.id, sub.revision, "late stale timeout"));
        LocalProxyPoolStore.SubscriptionSource afterStaleErr = pool.snapshot().subscriptions.get(0);
        assertEquals("", afterStaleErr.lastError);
        assertEquals(subV2.revision, afterStaleErr.revision);
        // Current-revision error IS recorded properly
        assertTrue(pool.recordSubscriptionError(sub.id, subV2.revision, "current failure"));
        assertEquals("current failure", pool.snapshot().subscriptions.get(0).lastError);

        // Now bind CARD_UK to "Sub SG", capture revision before a paused sync, delete subscription,
        // and verify late conditional sync discards cleanly without resurrecting the deleted source!
        String subSgId = "";
        for (LocalProxyPoolStore.ProxyProfile p : pool.snapshot().profiles) {
            if ("Sub SG".equals(p.name)) subSgId = p.id;
        }
        pool.saveLocalBinding(CARD_UK, "", subSgId);
        long revBeforeDelete = subV2.revision;
        LocalProxyPoolStore.DeleteSubscriptionResult delRes = pool.deleteSubscription(sub.id);
        assertEquals(2, delRes.removedNodes); // Sub UK (hijacked) + Sub FR pruned
        assertEquals(1, delRes.keptBoundNodes); // Sub SG detached & retained
        assertEquals(0, pool.snapshot().subscriptions.size());
        assertEquals("", pool.resolveForCard(CARD_UK, "").profile.subscriptionId);

        assertThrows(LocalProxyPoolStore.SubscriptionDeletedException.class, () ->
            pool.syncExistingSubscription(sub.id, revBeforeDelete, sub.name, sub.url,
                Collections.singletonList(new LocalProxyPoolStore.ProxyProfile("", "Ghost", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.55", 1080, "", "", ""))));
        assertEquals("Deleted subscription must never be resurrected by late sync",
            0, pool.snapshot().subscriptions.size());
    }

    @Test
    public void batchImportNeverHijacksBoundStandaloneProfileByDisplayName() throws Exception {
        LocalProxyPoolStore pool = LocalProxyPoolStore.inMemory();
        pool.upsertProfile(new LocalProxyPoolStore.ProxyProfile(
            "pinned-uk", "UK-1", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.10", 1080, "u1", "p1", ""));
        pool.saveLocalBinding(CARD_UK, "", "pinned-uk");

        // Import a node with the same display name "UK-1" but a DIFFERENT server endpoint ->
        // MUST preserve pinned-uk untouched and import the new endpoint under a fresh ID!
        LocalProxyPoolStore.ImportBatchResult res = pool.importBatchProfiles(Collections.singletonList(
            new LocalProxyPoolStore.ProxyProfile("", "UK-1", LocalProxyPoolStore.TYPE_SOCKS5, "203.0.113.77", 1080, "u2", "p2", "")
        ));
        assertEquals(1, res.added);
        assertEquals(0, res.updated);
        assertEquals(2, pool.snapshot().profiles.size());
        LocalProxyPoolStore.ResolvedRoute bound = pool.resolveForCard(CARD_UK, "");
        assertEquals("pinned-uk", bound.proxyId);
        assertEquals("198.51.100.10", bound.profile.server);
    }

    @Test
    public void socks5EndpointKeyIsUnambiguousAcrossColonBearingCredentials() throws Exception {
        LocalProxyPoolStore pool = LocalProxyPoolStore.inMemory();
        // Bound profile: username="alice:team", password="secret"
        pool.upsertProfile(new LocalProxyPoolStore.ProxyProfile(
            "pinned-colon", "UK-Creds", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.10", 1080, "alice:team", "secret", ""));
        pool.saveLocalBinding(CARD_UK, "", "pinned-colon");

        // Batch import with username="alice", password="team:secret" on the SAME host & port MUST NOT match pinned-colon!
        LocalProxyPoolStore.ImportBatchResult res = pool.importBatchProfiles(Collections.singletonList(
            new LocalProxyPoolStore.ProxyProfile("", "UK-Creds", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.10", 1080, "alice", "team:secret", "")
        ));
        assertEquals(1, res.added);
        assertEquals(0, res.updated);
        LocalProxyPoolStore.ResolvedRoute bound = pool.resolveForCard(CARD_UK, "");
        assertEquals("pinned-colon", bound.proxyId);
        assertEquals("alice:team", bound.profile.username);
        assertEquals("secret", bound.profile.password);

        // Subscription sync with the same colon-split ambiguity must ALSO preserve the bound node intact!
        LocalProxyPoolStore.SubscriptionSource sub = pool.syncSubscription(
            "", "Cred Sub", "https://sub.example.test/feed",
            Collections.singletonList(new LocalProxyPoolStore.ProxyProfile(
                "", "SubNode", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.20", 1080, "alice:team", "secret", ""))
        );
        String subNodeId = "";
        for (LocalProxyPoolStore.ProxyProfile p : pool.snapshot().profiles) {
            if (sub.id.equals(p.subscriptionId)) subNodeId = p.id;
        }
        assertFalse(subNodeId.isEmpty());
        String secondCard = "8933100000000000002";
        pool.saveLocalBinding(secondCard, "", subNodeId);

        pool.syncExistingSubscription(
            sub.id, sub.revision, sub.name, sub.url,
            Collections.singletonList(new LocalProxyPoolStore.ProxyProfile(
                "", "SubNode", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.20", 1080, "alice", "team:secret", ""))
        );
        LocalProxyPoolStore.ResolvedRoute boundSub = pool.resolveForCard(secondCard, "");
        assertEquals(subNodeId, boundSub.proxyId);
        assertEquals("alice:team", boundSub.profile.username);
        assertEquals("secret", boundSub.profile.password);
        assertEquals("", boundSub.profile.subscriptionId);
    }
}
