package com.lovitus.mddagent;

import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.storage.EncryptedJsonStore;
import com.lovitus.mddagent.ui.common.CardLifecycleGuide;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.util.Collections;

import static org.junit.Assert.*;

/**
 * Pure-JVM table-driven tests covering every Local VoWiFi 5-stage,
 * Remote Shared 3-stage, USB setup, fail-closed, and overseas Direct hint
 * branch of {@link CardLifecycleGuide}.
 */
public class CardLifecycleGuideTest {
    private static final String READER = "2ce3:9563:GUIDE01";
    private static final String UK_ICCID = "8944110000000002420";
    private static final String UK_IMSI = "234330000000001";
    private static final String CN_ICCID = "8986010000000001111";
    private static final String CN_IMSI = "460010000000001";

    private static UsbReaderArbiter.ReaderSnapshot snap(
            UsbReaderArbiter.ReaderState state,
            boolean attached,
            boolean hasPerm,
            boolean barrierActive,
            boolean barrierQueued,
            String lastError) {
        UsbReaderArbiter.OwnerMode mode = state == UsbReaderArbiter.ReaderState.REMOTE_SHARED
            ? UsbReaderArbiter.OwnerMode.REMOTE_SHARED
            : UsbReaderArbiter.OwnerMode.LOCAL_OWNED;
        return new UsbReaderArbiter.ReaderSnapshot(
            READER, "EMV Smartcard Reader", state, mode,
            attached, hasPerm,
            barrierActive ? UsbReaderArbiter.ApduClass.EUICC_WRITE : null,
            barrierActive, barrierActive ? "esim-op" : "",
            "3B9F96801FC700", lastError, 0, "usb_ccid", "",
            1L, 1L, barrierQueued
        );
    }

    private static LocalVowifiController.State lvState(
            String readerKey,
            LocalVowifiController.RegistrationState regState,
            String stage,
            String failedLayer,
            String code,
            String detail,
            boolean tunnelReady,
            boolean imsRegistered,
            boolean voiceReady,
            boolean smsReady,
            boolean reconnecting,
            int attempt,
            long nextRetryAt,
            boolean permanentFailure,
            boolean endingUnknown,
            boolean staleBlocked,
            boolean overridesHealthy,
            int sipCode,
            String localIp) {
        return new LocalVowifiController.State(
            readerKey, regState, code, failedLayer, detail,
            tunnelReady, imsRegistered, voiceReady, smsReady,
            localIp, "epdg.example.test",
            new LocalVowifiController.SimIdentity(UK_ICCID, UK_IMSI, "234", "33", "+447700900111", "", false, "", "EE", "", "", ""),
            null, null, false, null,
            Collections.emptyList(), Collections.emptyList(),
            "", reconnecting || imsRegistered, reconnecting, attempt, nextRetryAt,
            stage, "", "v6", sipCode, permanentFailure, endingUnknown, "",
            staleBlocked, overridesHealthy, false, 0L, UK_ICCID, LocalProxyPoolStore.MODE_DIRECT
        );
    }

    @Test
    public void detectOverseasCardIdentifiesRegionsAccurately() {
        assertTrue(CardLifecycleGuide.detectOverseasCard(UK_ICCID, UK_IMSI, false).overseas);
        assertEquals("UK", CardLifecycleGuide.detectOverseasCard(UK_ICCID, UK_IMSI, false).regionHint);
        assertTrue(CardLifecycleGuide.detectOverseasCard(UK_ICCID, "", true).regionHint.contains("英国"));
        assertFalse(CardLifecycleGuide.detectOverseasCard(CN_ICCID, CN_IMSI, false).overseas);
        assertFalse(CardLifecycleGuide.detectOverseasCard(CN_ICCID, "", false).overseas);
        assertTrue(CardLifecycleGuide.detectOverseasCard("8901260000000001234", "310260000000001", false).overseas);
    }

    @Test
    public void usbSetupStatesProduceExactActionableGuidance() {
        // 1. Missing USB permission
        CardLifecycleGuide.Input inPerm = new CardLifecycleGuide.Input();
        inPerm.readerKey = READER;
        inPerm.readerLabel = "EMV Reader";
        inPerm.readerSnapshot = snap(UsbReaderArbiter.ReaderState.ACQUIRING_USB, true, false, false, false, "");
        inPerm.hasPermission = false;
        CardLifecycleGuide.GuideModel mPerm = CardLifecycleGuide.deriveForReader(inPerm, false);
        assertEquals("usb_setup", mPerm.mode);
        assertEquals(CardLifecycleGuide.Tone.WARN, mPerm.tone);
        assertEquals(CardLifecycleGuide.ActionId.GRANT_USB, mPerm.primaryAction.id);
        assertTrue(mPerm.needsAttention);

        // 2. Detached
        CardLifecycleGuide.Input inDet = new CardLifecycleGuide.Input();
        inDet.readerKey = READER;
        inDet.readerSnapshot = snap(UsbReaderArbiter.ReaderState.DETACHED, false, true, false, false, "");
        CardLifecycleGuide.GuideModel mDet = CardLifecycleGuide.deriveForReader(inDet, true);
        assertEquals("usb_setup", mDet.mode);
        assertEquals(CardLifecycleGuide.ActionId.CONNECT_USB, mDet.primaryAction.id);

        // 3. Error recovery
        CardLifecycleGuide.Input inErr = new CardLifecycleGuide.Input();
        inErr.readerKey = READER;
        inErr.readerSnapshot = snap(UsbReaderArbiter.ReaderState.ERROR_RECOVERY, true, true, false, false, "bulk write -110");
        CardLifecycleGuide.GuideModel mErr = CardLifecycleGuide.deriveForReader(inErr, false);
        assertEquals(CardLifecycleGuide.Tone.ERR, mErr.tone);
        assertNotNull(mErr.diagnosis);
        assertTrue(mErr.diagnosis.detail.contains("-110"));
        assertEquals(CardLifecycleGuide.ActionId.RESET_USB, mErr.primaryAction.id);
    }

    @Test
    public void localOwnedFiveStageLifecycleAndOverseasDirectHintTable() throws Exception {
        LocalProxyPoolStore pool = LocalProxyPoolStore.inMemory();
        LocalProxyPoolStore.ProxyProfile ukProxy = new LocalProxyPoolStore.ProxyProfile(
            "uk-1", "UK Residential", LocalProxyPoolStore.TYPE_SOCKS5, "198.51.100.1", 1080, "", "", "");
        pool.upsertProfile(ukProxy);

        // A. Reading SIM (empty ICCID)
        CardLifecycleGuide.Input inRead = new CardLifecycleGuide.Input();
        inRead.readerKey = READER;
        inRead.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inRead.observedSim = new LocalVowifiController.SimIdentity("", "", "", "", "", "", false, "");
        inRead.proxyPoolSnapshot = pool.snapshot();
        CardLifecycleGuide.GuideModel mRead = CardLifecycleGuide.deriveForReader(inRead, false);
        assertEquals(5, mRead.steps.size());
        assertEquals(CardLifecycleGuide.ActionId.READ_SIM, mRead.primaryAction.id);

        // B. SIM PIN locked
        CardLifecycleGuide.Input inPin = new CardLifecycleGuide.Input();
        inPin.readerKey = READER;
        inPin.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inPin.observedSim = new LocalVowifiController.SimIdentity(UK_ICCID, UK_IMSI, "234", "33", "", "", true, "pin_required", "EE", "", "", "");
        inPin.proxyPoolSnapshot = pool.snapshot();
        CardLifecycleGuide.GuideModel mPin = CardLifecycleGuide.deriveForReader(inPin, false);
        assertEquals(CardLifecycleGuide.Tone.ERR, mPin.tone);
        assertEquals(CardLifecycleGuide.StepStatus.ERR, mPin.steps.get(0).status);
        assertNotNull(mPin.diagnosis);
        assertEquals(CardLifecycleGuide.ActionId.READ_SIM, mPin.primaryAction.id);

        // C. Overseas UK card on Direct (STOPPED) -> Step 2 WARN + Overseas Direct Hint + OPEN_PROXY_POOL secondary
        CardLifecycleGuide.Input inUkDirect = new CardLifecycleGuide.Input();
        inUkDirect.readerKey = READER;
        inUkDirect.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inUkDirect.observedSim = new LocalVowifiController.SimIdentity(UK_ICCID, UK_IMSI, "234", "33", "", "", false, "", "EE", "", "", "");
        inUkDirect.proxyPoolSnapshot = pool.snapshot();
        CardLifecycleGuide.GuideModel mUkDirect = CardLifecycleGuide.deriveForReader(inUkDirect, true);
        assertEquals(CardLifecycleGuide.StepStatus.DONE, mUkDirect.steps.get(0).status);
        assertEquals(CardLifecycleGuide.StepStatus.WARN, mUkDirect.steps.get(1).status);
        assertNotNull(mUkDirect.diagnosis);
        assertTrue(mUkDirect.diagnosis.layerLabel.contains("海外卡"));
        assertEquals(CardLifecycleGuide.ActionId.START_VOWIFI, mUkDirect.primaryAction.id);
        assertEquals(CardLifecycleGuide.ActionId.OPEN_PROXY_POOL, mUkDirect.secondaryAction.id);

        // D. Mainland CN card on Direct -> Step 2 DONE, no overseas warning
        CardLifecycleGuide.Input inCn = new CardLifecycleGuide.Input();
        inCn.readerKey = READER;
        inCn.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inCn.observedSim = new LocalVowifiController.SimIdentity(CN_ICCID, CN_IMSI, "460", "01", "", "", false, "", "CU", "", "", "");
        inCn.proxyPoolSnapshot = pool.snapshot();
        CardLifecycleGuide.GuideModel mCn = CardLifecycleGuide.deriveForReader(inCn, false);
        assertEquals(CardLifecycleGuide.StepStatus.DONE, mCn.steps.get(1).status);
        assertNull(mCn.diagnosis);

        // E. UK card bound to proxy -> Step 2 DONE, no overseas warning
        pool.saveLocalBinding(UK_ICCID, "", "uk-1");
        inUkDirect.proxyPoolSnapshot = pool.snapshot();
        CardLifecycleGuide.GuideModel mUkProxy = CardLifecycleGuide.deriveForReader(inUkDirect, false);
        assertEquals(CardLifecycleGuide.StepStatus.DONE, mUkProxy.steps.get(1).status);
        assertEquals("UK Residential", mUkProxy.steps.get(1).caption);
        assertNull(mUkProxy.diagnosis);

        // F. Active registration stages: epdg_connecting -> aka_auth -> tunnel_up -> ims_registering -> ready
        String[] stages = {"epdg_connecting", "aka_auth", "tunnel_up", "ims_registering"};
        for (String st : stages) {
            CardLifecycleGuide.Input inReg = new CardLifecycleGuide.Input();
            inReg.readerKey = READER;
            inReg.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
            inReg.observedSim = inUkDirect.observedSim;
            inReg.proxyPoolSnapshot = pool.snapshot();
            inReg.vowifiState = lvState(READER, LocalVowifiController.RegistrationState.REGISTERING,
                st, "", "registering", "", "tunnel_up".equals(st) || "ims_registering".equals(st),
                false, false, false, true, 0, 0L, false, false, false, true, 0, "2001:db8::5");
            CardLifecycleGuide.GuideModel mReg = CardLifecycleGuide.deriveForReader(inReg, false);
            assertEquals(CardLifecycleGuide.Tone.BUSY, mReg.tone);
            assertEquals(CardLifecycleGuide.ActionId.STOP_VOWIFI, mReg.primaryAction.id);
        }

        CardLifecycleGuide.Input inReady = new CardLifecycleGuide.Input();
        inReady.readerKey = READER;
        inReady.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inReady.observedSim = inUkDirect.observedSim;
        inReady.proxyPoolSnapshot = pool.snapshot();
        inReady.vowifiState = lvState(READER, LocalVowifiController.RegistrationState.REGISTERED,
            "ready", "", "ready", "", true, true, true, true, false, 0, 0L,
            false, false, false, true, 200, "2001:db8::9");
        CardLifecycleGuide.GuideModel mReady = CardLifecycleGuide.deriveForReader(inReady, false);
        assertEquals(CardLifecycleGuide.Tone.OK, mReady.tone);
        assertFalse(mReady.needsAttention);
        for (CardLifecycleGuide.Step s : mReady.steps) {
            assertEquals("Step " + s.key + " should be DONE when ready", CardLifecycleGuide.StepStatus.DONE, s.status);
        }
        assertEquals(CardLifecycleGuide.ActionId.GO_CALLS, mReady.primaryAction.id);
        assertEquals(CardLifecycleGuide.ActionId.STOP_VOWIFI, mReady.secondaryAction.id);
    }

    @Test
    public void localFailClosedGuardsAndFailureLayerDiagnoses() {
        // 1. Unreadable proxy pool
        EncryptedJsonStore badStore = new EncryptedJsonStore(new EncryptedJsonStore.Backend() {
            @Override public JSONObject read() throws IOException { throw new IOException("AEADTagMismatch"); }
            @Override public void write(JSONObject root) throws IOException { throw new IOException("read-only"); }
        }, "bad-pool");
        LocalProxyPoolStore unreadablePool = new LocalProxyPoolStore(badStore);

        CardLifecycleGuide.Input inBadPool = new CardLifecycleGuide.Input();
        inBadPool.readerKey = READER;
        inBadPool.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inBadPool.observedSim = new LocalVowifiController.SimIdentity(UK_ICCID, UK_IMSI, "234", "33", "", "", false, "", "EE", "", "", "");
        inBadPool.proxyPoolSnapshot = unreadablePool.snapshot();
        CardLifecycleGuide.GuideModel mBadPool = CardLifecycleGuide.deriveForReader(inBadPool, false);
        assertEquals(CardLifecycleGuide.Tone.ERR, mBadPool.tone);
        assertEquals(CardLifecycleGuide.ActionId.OPEN_PROXY_POOL, mBadPool.primaryAction.id);

        // 2. Queued eUICC write barrier
        CardLifecycleGuide.Input inBarrier = new CardLifecycleGuide.Input();
        inBarrier.readerKey = READER;
        inBarrier.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, true, "");
        inBarrier.observedSim = inBadPool.observedSim;
        CardLifecycleGuide.GuideModel mBarrier = CardLifecycleGuide.deriveForReader(inBarrier, false);
        assertEquals(CardLifecycleGuide.Tone.WARN, mBarrier.tone);
        assertNotNull(mBarrier.diagnosis);
        assertTrue(mBarrier.diagnosis.layerLabel.contains("eSIM"));

        // 3. Stale runtime / call lease guard
        CardLifecycleGuide.Input inStale = new CardLifecycleGuide.Input();
        inStale.readerKey = READER;
        inStale.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inStale.observedSim = inBadPool.observedSim;
        inStale.vowifiState = lvState(READER, LocalVowifiController.RegistrationState.REGISTERED,
            "ready", "call_lease", "stale_runtime_blocked", "SIM changed", true, true, true, true,
            false, 0, 0L, false, true, true, true, 0, "");
        CardLifecycleGuide.GuideModel mStale = CardLifecycleGuide.deriveForReader(inStale, false);
        assertEquals(CardLifecycleGuide.Tone.ERR, mStale.tone);
        assertEquals(CardLifecycleGuide.ActionId.GO_CALLS, mStale.primaryAction.id);

        // 4. Retrying with countdown + IMS SIP failure layer
        CardLifecycleGuide.Input inRetry = new CardLifecycleGuide.Input();
        inRetry.readerKey = READER;
        inRetry.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inRetry.observedSim = inBadPool.observedSim;
        inRetry.nowMs = 10_000L;
        inRetry.vowifiState = lvState(READER, LocalVowifiController.RegistrationState.FAILED,
            "stopped", "ims_sip", "ims_503", "503 Service Unavailable", false, false, false, false,
            true, 2, 25_000L, false, false, false, true, 503, "2001:db8::2");
        CardLifecycleGuide.GuideModel mRetry = CardLifecycleGuide.deriveForReader(inRetry, false);
        assertEquals(CardLifecycleGuide.Tone.WARN, mRetry.tone);
        assertTrue(mRetry.pillLabel.contains("15s"));
        assertEquals(CardLifecycleGuide.StepStatus.DONE, mRetry.steps.get(2).status); // tunnel succeeded
        assertEquals(CardLifecycleGuide.StepStatus.WARN, mRetry.steps.get(3).status); // IMS failed
        assertEquals(CardLifecycleGuide.ActionId.RECONNECT_VOWIFI, mRetry.primaryAction.id);
        assertEquals(CardLifecycleGuide.ActionId.STOP_VOWIFI, mRetry.secondaryAction.id);

        // 5. Permanent carrier rejection latches ERR without auto-retry
        CardLifecycleGuide.Input inPerm = new CardLifecycleGuide.Input();
        inPerm.readerKey = READER;
        inPerm.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inPerm.observedSim = inBadPool.observedSim;
        inPerm.vowifiState = lvState(READER, LocalVowifiController.RegistrationState.FAILED,
            "stopped", "ims_sip", "ims_403", "403 Forbidden", false, false, false, false,
            false, 0, 0L, true, false, false, true, 403, "");
        CardLifecycleGuide.GuideModel mPerm = CardLifecycleGuide.deriveForReader(inPerm, false);
        assertEquals(CardLifecycleGuide.Tone.ERR, mPerm.tone);
        assertTrue(mPerm.pillLabel.contains("Permanently"));
        assertEquals(CardLifecycleGuide.ActionId.RECOVER_PERMANENT, mPerm.primaryAction.id);
        assertEquals(CardLifecycleGuide.ActionId.OPEN_OVERRIDES, mPerm.secondaryAction.id);

        // 6. Dirty carrier-policy restart (permanentFailure=false, carrierPolicyUnknown=true) exposes explicit recovery CTA
        CardLifecycleGuide.Input inDirtyPolicy = new CardLifecycleGuide.Input();
        inDirtyPolicy.readerKey = READER;
        inDirtyPolicy.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inDirtyPolicy.observedSim = inBadPool.observedSim;
        inDirtyPolicy.vowifiState = new LocalVowifiController.State(
            "", LocalVowifiController.RegistrationState.STOPPED, "carrier_policy_persist_failed",
            "sim", "Prior policy write did not finalize", false, false, false, false,
            "", "", inBadPool.observedSim, null, null, false, null,
            Collections.emptyList(), Collections.emptyList(), "", false, false, 0, 0L,
            "stopped", "", "", 0, false, false, "", false, true, false, 0L,
            "", LocalProxyPoolStore.MODE_DIRECT, 0L, 0L, "", true
        );
        CardLifecycleGuide.GuideModel mDirty = CardLifecycleGuide.deriveForReader(inDirtyPolicy, false);
        assertEquals(CardLifecycleGuide.Tone.ERR, mDirty.tone);
        assertEquals(CardLifecycleGuide.ActionId.RECOVER_PERMANENT, mDirty.primaryAction.id);

        // 7. Multi-reader per-card policy isolation: SIM B is active/registered on usb-2 while
        // SIM A has a pending policy record on usb-1 -> usb-1 prompts recovery, usb-2 stays READY!
        LocalVowifiController.SimIdentity simA = inBadPool.observedSim;
        LocalVowifiController.SimIdentity simB = new LocalVowifiController.SimIdentity(
            CN_ICCID, CN_IMSI, "460", "01", "", "", false, "", "CU", "", "", "");
        java.util.Set<String> pendingA = java.util.Collections.singleton(
            LocalVowifiController.cardPolicyKey(UK_ICCID, READER));
        LocalVowifiController.State activeSimBState = new LocalVowifiController.State(
            "usb-2", LocalVowifiController.RegistrationState.REGISTERED, "ready", "", "",
            true, true, true, true, "2001:db8::99", "epdg.example.test", simB,
            null, null, false, null, Collections.emptyList(), Collections.emptyList(),
            "", true, false, 0, 0L, "ready", "", "ipv6", 200,
            false, false, "", false, true, false, 0L,
            CN_ICCID, LocalProxyPoolStore.MODE_DIRECT, 1L, 1L, "inc-b",
            false, false, pendingA, Collections.emptySet()
        );
        CardLifecycleGuide.Input inRowA = new CardLifecycleGuide.Input();
        inRowA.readerKey = READER;
        inRowA.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inRowA.observedSim = simA;
        inRowA.vowifiState = activeSimBState;
        CardLifecycleGuide.GuideModel mRowA = CardLifecycleGuide.deriveForReader(inRowA, false);
        assertEquals("Pending SIM A row must surface ERR recovery even while SIM B is active on usb-2",
            CardLifecycleGuide.Tone.ERR, mRowA.tone);
        assertEquals(CardLifecycleGuide.ActionId.RECOVER_PERMANENT, mRowA.primaryAction.id);

        CardLifecycleGuide.Input inRowB = new CardLifecycleGuide.Input();
        inRowB.readerKey = "usb-2";
        inRowB.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inRowB.observedSim = simB;
        inRowB.vowifiState = activeSimBState;
        CardLifecycleGuide.GuideModel mRowB = CardLifecycleGuide.deriveForReader(inRowB, false);
        assertEquals("Active healthy SIM B row must stay OK/READY",
            CardLifecycleGuide.Tone.OK, mRowB.tone);
        assertEquals(CardLifecycleGuide.ActionId.GO_CALLS, mRowB.primaryAction.id);

        // 8. Healthy in-flight registration (activeAttemptGuardCardKeys set, pendingPolicyCardKeys empty)
        // must display live progress + STOP_VOWIFI, NOT Carrier Policy Unverified!
        java.util.Set<String> liveGuardA = java.util.Collections.singleton(
            LocalVowifiController.cardPolicyKey(UK_ICCID, READER));
        LocalVowifiController.State registeringState = new LocalVowifiController.State(
            READER, LocalVowifiController.RegistrationState.REGISTERING, "registering", "", "",
            true, false, false, false, "2001:db8::50", "epdg.example.test", simA,
            null, null, false, null, Collections.emptyList(), Collections.emptyList(),
            "", true, false, 0, 0L, "ims_registering", "Registering IMS…", "ipv6", 0,
            false, false, "", false, true, false, 0L,
            UK_ICCID, LocalProxyPoolStore.MODE_DIRECT, 1L, 1L, "inc-reg",
            false, false, Collections.emptySet(), liveGuardA, Collections.emptySet()
        );
        CardLifecycleGuide.Input inLiveReg = new CardLifecycleGuide.Input();
        inLiveReg.readerKey = READER;
        inLiveReg.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inLiveReg.observedSim = simA;
        inLiveReg.vowifiState = registeringState;
        CardLifecycleGuide.GuideModel mLiveReg = CardLifecycleGuide.deriveForReader(inLiveReg, false);
        assertEquals("Healthy in-flight registration must show BUSY progress, not ERR recovery",
            CardLifecycleGuide.Tone.BUSY, mLiveReg.tone);
        assertEquals(CardLifecycleGuide.ActionId.STOP_VOWIFI, mLiveReg.primaryAction.id);

        // 9. Same-reader SIM swap while SIM A's call lease is retained (observedSim = SIM B,
        // runtime sessionIccid = SIM A, staleCardSwapBlocked = true) must STILL surface Call Lease Blocked + GO_CALLS!
        LocalVowifiController.State swappedLeaseState = new LocalVowifiController.State(
            READER, LocalVowifiController.RegistrationState.REGISTERED, "stale_runtime_blocked",
            "call_lease", "SIM changed while call active", true, true, true, true,
            "2001:db8::51", "epdg.example.test", simA,
            new LocalVowifiController.ActiveCall("call-a", "+447700900111", "out", "ACTIVE", 1_000L),
            null, false, null, Collections.emptyList(), Collections.emptyList(),
            "", true, false, 0, 0L, "ready", "", "ipv6", 200,
            false, false, "", true, true, false, 0L,
            UK_ICCID, LocalProxyPoolStore.MODE_DIRECT, 1L, 1L, "inc-lease",
            false, false, Collections.emptySet(), Collections.emptySet(), Collections.emptySet()
        );
        CardLifecycleGuide.Input inSwappedSimB = new CardLifecycleGuide.Input();
        inSwappedSimB.readerKey = READER;
        inSwappedSimB.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inSwappedSimB.observedSim = simB; // Replacement SIM B observed on same reader holding SIM A's call lease!
        inSwappedSimB.vowifiState = swappedLeaseState;
        CardLifecycleGuide.GuideModel mSwapped = CardLifecycleGuide.deriveForReader(inSwappedSimB, false);
        assertEquals("Replacement SIM B on reader holding SIM A's call lease must show Call Lease Blocked",
            CardLifecycleGuide.Tone.ERR, mSwapped.tone);
        assertEquals(CardLifecycleGuide.ActionId.GO_CALLS, mSwapped.primaryAction.id);

        // 10. Unrecoverable corrupt policy journal / torn dirty marker must suppress Reconcile & Start CTAs!
        LocalVowifiController.State corruptPolicyState = new LocalVowifiController.State(
            READER, LocalVowifiController.RegistrationState.STOPPED, "carrier_policy_persist_failed",
            "sim", "Corrupt policy dirty marker", false, false, false, false,
            "", "", simA, null, null, false, null, Collections.emptyList(), Collections.emptyList(),
            "", false, false, 0, 0L, "stopped", "", "", 0,
            false, false, "", false, true, false, 0L,
            "", LocalProxyPoolStore.MODE_DIRECT, 0L, 0L, "",
            true, true, true, Collections.emptySet(), Collections.emptySet(), Collections.emptySet()
        );
        CardLifecycleGuide.Input inCorrupt = new CardLifecycleGuide.Input();
        inCorrupt.readerKey = READER;
        inCorrupt.readerSnapshot = snap(UsbReaderArbiter.ReaderState.LOCAL_OWNED, true, true, false, false, "");
        inCorrupt.observedSim = simA;
        inCorrupt.vowifiState = corruptPolicyState;
        CardLifecycleGuide.GuideModel mCorrupt = CardLifecycleGuide.deriveForReader(inCorrupt, false);
        assertEquals(CardLifecycleGuide.Tone.ERR, mCorrupt.tone);
        assertNull("Unrecoverable policy journal must suppress primary Start/Reconcile CTA", mCorrupt.primaryAction);
        assertNull("Unrecoverable policy journal must suppress secondary CTA", mCorrupt.secondaryAction);
        assertTrue(mCorrupt.subline.contains("Restore an intact"));
    }

    @Test
    public void remoteSharedThreeStageGuideAndHonestIncompleteSnapshot() throws Exception {
        // 1. Signed out in REMOTE_SHARED
        CardLifecycleGuide.Input inOut = new CardLifecycleGuide.Input();
        inOut.readerKey = READER;
        inOut.readerSnapshot = snap(UsbReaderArbiter.ReaderState.REMOTE_SHARED, true, true, false, false, "");
        inOut.loggedIn = false;
        CardLifecycleGuide.GuideModel mOut = CardLifecycleGuide.deriveForReader(inOut, false);
        assertEquals("shared", mOut.mode);
        assertEquals(3, mOut.steps.size());
        assertEquals(CardLifecycleGuide.Tone.WARN, mOut.tone);
        assertEquals(CardLifecycleGuide.ActionId.SWITCH_LOCAL, mOut.primaryAction.id);
        assertEquals(CardLifecycleGuide.ActionId.OPEN_LOGIN, mOut.secondaryAction.id);

        // 2. Direct-attached REMOTE_SHARED reader (observedSim == null, authoritative sharedCardId populated)
        // with real mobile.go wire shape (string ims, string failure, Readiness blocked/facts arrays)
        JSONObject readyLine = Json.obj(
            "id", "line-uk", "name", "UK Primary", "card_id", UK_ICCID, "enabled", true,
            "ims", "ready",
            "operations", Json.obj("vowifi_call", Json.obj("ready", true, "facts", new JSONArray()))
        );
        CardLifecycleGuide.Input inReady = new CardLifecycleGuide.Input();
        inReady.readerKey = READER;
        inReady.readerSnapshot = snap(UsbReaderArbiter.ReaderState.REMOTE_SHARED, true, true, false, false, "");
        inReady.observedSim = null; // directly attached in REMOTE_SHARED, never locally observed
        inReady.sharedCardId = UK_ICCID;
        inReady.loggedIn = true;
        inReady.available = true;
        inReady.sharing = true;
        inReady.readerLinkOnline = true;
        inReady.coreLines = new JSONArray().put(readyLine);
        inReady.snapshotIncomplete = false;
        CardLifecycleGuide.GuideModel mReady = CardLifecycleGuide.deriveForReader(inReady, false);
        assertEquals(CardLifecycleGuide.Tone.OK, mReady.tone);
        assertEquals(CardLifecycleGuide.ActionId.GO_CALLS, mReady.primaryAction.id);
        assertFalse(mReady.needsAttention);

        // 3. Snapshot incomplete -> MUST NOT fabricate OK readiness
        inReady.snapshotIncomplete = true;
        CardLifecycleGuide.GuideModel mInc = CardLifecycleGuide.deriveForReader(inReady, false);
        assertNotEquals(CardLifecycleGuide.Tone.OK, mInc.tone);
        assertEquals(CardLifecycleGuide.StepStatus.ACTIVE, mInc.steps.get(2).status);

        // 4. Blocked Core line using real mobile.go Readiness blocked/facts schema -> humanized reason
        JSONObject blockedLine = Json.obj(
            "id", "line-uk", "name", "UK Primary", "card_id", UK_ICCID, "enabled", true,
            "ims", "degraded",
            "operations", Json.obj(
                "vowifi_call", Json.obj(
                    "ready", false,
                    "blocked", new JSONArray().put("egress"),
                    "facts", new JSONArray().put(Json.obj(
                        "layer", "egress", "condition", "unavailable", "code", "egress_not_ready"
                    ))
                )
            )
        );
        inReady.snapshotIncomplete = false;
        inReady.coreLines = new JSONArray().put(blockedLine);
        CardLifecycleGuide.GuideModel mBlocked = CardLifecycleGuide.deriveForReader(inReady, true);
        assertEquals(CardLifecycleGuide.Tone.WARN, mBlocked.tone);
        assertTrue(mBlocked.steps.get(2).caption.contains("出口代理未就绪"));

        // 4b. String failure field from mobile.go ("observation_timeout")
        JSONObject timeoutLine = Json.obj(
            "id", "line-uk", "name", "UK Primary", "card_id", UK_ICCID, "enabled", true,
            "ims", "unknown", "failure", "observation_timeout",
            "operations", Json.obj("vowifi_call", Json.obj("ready", false))
        );
        inReady.coreLines = new JSONArray().put(timeoutLine);
        CardLifecycleGuide.GuideModel mTimeout = CardLifecycleGuide.deriveForReader(inReady, false);
        assertTrue(mTimeout.steps.get(2).caption.contains("timeout"));

        // 5. Ambiguous duplicate Core lines sharing same ICCID -> never claims ready
        inReady.coreLines = new JSONArray().put(readyLine).put(readyLine);
        CardLifecycleGuide.GuideModel mDup = CardLifecycleGuide.deriveForReader(inReady, false);
        assertNotEquals(CardLifecycleGuide.Tone.OK, mDup.tone);
        assertEquals(CardLifecycleGuide.StepStatus.WARN, mDup.steps.get(2).status);
    }
}
