package com.lovitus.mddagent.phonelink;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/**
 * Explicit Companion activation &amp; capability state machine:
 * {@code NOT_INSTALLED -> INSTALLED_NOT_ACTIVATED -> ACTIVATED -> TELEPHONY_PROBED ->
 * SMS_READY / VOICE_READY -> BINDER_DEAD / REBOOT_REQUIRED}.
 *
 * <p>Probes SMS/telephony privileges and {@code CAPTURE_AUDIO_OUTPUT} / {@code INCALL_MUSIC}
 * independently so Milestone 5A SMS works cleanly ({@code sms_ready=true, voice_ready=false,
 * blocking_reason="capture_audio_output_unavailable"}) even on ROMs where voice capture or
 * TX injection is unavailable.
 */
public final class CompanionStateMachine {
    public enum State {
        NOT_INSTALLED,
        INSTALLED_NOT_ACTIVATED,
        ACTIVATED,
        TELEPHONY_PROBED,
        SMS_READY,
        VOICE_READY,
        BINDER_DEAD,
        REBOOT_REQUIRED
    }

    public static final class PrivilegeProbe {
        public final boolean smsPrivilegeReady;
        public final boolean telephonyPrivilegeReady;
        public final boolean captureAudioOutputReady;

        public PrivilegeProbe(boolean smsPrivilegeReady, boolean telephonyPrivilegeReady,
                              boolean captureAudioOutputReady) {
            this.smsPrivilegeReady = smsPrivilegeReady;
            this.telephonyPrivilegeReady = telephonyPrivilegeReady;
            this.captureAudioOutputReady = captureAudioOutputReady;
        }
    }

    public static final class SimSlotFact {
        public final int subId;
        public final int slotIndex;
        public final long subGeneration;
        public final String rawIccid;
        public final boolean bcdProven;
        public final String canonicalIccid;
        public final boolean iccidValid;
        public final String quarantineReason;
        public final String msisdn;
        public final String displayName;
        public final String carrierName;
        public final String runtimeId;
        public final String runtimeGeneration;

        public SimSlotFact(int subId, int slotIndex, long subGeneration,
                           String rawIccid, boolean bcdProven,
                           String msisdn, String displayName, String carrierName,
                           String runtimeId, String runtimeGeneration) {
            this.subId = subId;
            this.slotIndex = slotIndex;
            this.subGeneration = Math.max(1L, subGeneration);
            this.rawIccid = rawIccid == null ? "" : rawIccid;
            this.bcdProven = bcdProven;
            CompanionIccidValidator.Result norm = CompanionIccidValidator.normalize(this.rawIccid, bcdProven);
            this.iccidValid = norm.valid;
            this.canonicalIccid = norm.canonicalIccid;
            this.quarantineReason = norm.errorCode;
            this.msisdn = msisdn == null ? "" : msisdn.trim();
            this.displayName = displayName == null ? "" : displayName.trim();
            this.carrierName = carrierName == null ? "" : carrierName.trim();
            this.runtimeId = runtimeId == null ? "" : runtimeId.trim();
            this.runtimeGeneration = runtimeGeneration == null ? "" : runtimeGeneration.trim();
        }
    }

    public static final class Snapshot {
        public final State state;
        public final boolean smsPrivilegeReady;
        public final boolean telephonyPrivilegeReady;
        public final boolean captureAudioOutputReady;
        public final boolean downlinkReady;
        public final boolean uplinkReady;
        public final boolean singleSimDedicatedVoiceEnabled;
        public final boolean smsReady;
        public final boolean voiceReady;
        public final boolean quarantined;
        public final String blockingReason;
        public final String voiceBlockingReason;
        public final List<SimSlotFact> sims;

        public Snapshot(State state, boolean smsPrivilegeReady, boolean telephonyPrivilegeReady,
                        boolean captureAudioOutputReady, boolean downlinkReady, boolean uplinkReady,
                        boolean singleSimDedicatedVoiceEnabled, boolean smsReady, boolean voiceReady,
                        boolean quarantined, String blockingReason, String voiceBlockingReason,
                        List<SimSlotFact> sims) {
            this.state = state;
            this.smsPrivilegeReady = smsPrivilegeReady;
            this.telephonyPrivilegeReady = telephonyPrivilegeReady;
            this.captureAudioOutputReady = captureAudioOutputReady;
            this.downlinkReady = downlinkReady;
            this.uplinkReady = uplinkReady;
            this.singleSimDedicatedVoiceEnabled = singleSimDedicatedVoiceEnabled;
            this.smsReady = smsReady;
            this.voiceReady = voiceReady;
            this.quarantined = quarantined;
            this.blockingReason = blockingReason == null ? "" : blockingReason;
            this.voiceBlockingReason = voiceBlockingReason == null ? "" : voiceBlockingReason;
            this.sims = sims == null ? Collections.emptyList() : Collections.unmodifiableList(new ArrayList<>(sims));
        }

        public JSONObject toJson() {
            JSONObject obj = new JSONObject();
            try {
                obj.put("state", state.name());
                obj.put("sms_privilege_ready", smsPrivilegeReady);
                obj.put("telephony_privilege_ready", telephonyPrivilegeReady);
                obj.put("capture_audio_output_ready", captureAudioOutputReady);
                obj.put("downlink_ready", downlinkReady);
                obj.put("uplink_ready", uplinkReady);
                obj.put("single_sim_dedicated_voice_enabled", singleSimDedicatedVoiceEnabled);
                obj.put("sms_ready", smsReady);
                obj.put("voice_ready", voiceReady);
                obj.put("quarantined", quarantined);
                if (!blockingReason.isEmpty()) obj.put("blocking_reason", blockingReason);
                if (!voiceBlockingReason.isEmpty()) obj.put("voice_blocking_reason", voiceBlockingReason);
                JSONArray arr = new JSONArray();
                for (SimSlotFact s : sims) {
                    JSONObject row = new JSONObject();
                    row.put("sub_id", s.subId);
                    row.put("slot_index", s.slotIndex);
                    row.put("sub_generation", s.subGeneration);
                    row.put("iccid", s.canonicalIccid);
                    row.put("iccid_valid", s.iccidValid);
                    if (!s.quarantineReason.isEmpty()) row.put("quarantine_reason", s.quarantineReason);
                    if (!s.msisdn.isEmpty()) row.put("msisdn", s.msisdn);
                    if (!s.displayName.isEmpty()) row.put("display_name", s.displayName);
                    if (!s.carrierName.isEmpty()) row.put("carrier_name", s.carrierName);
                    row.put("runtime_id", s.runtimeId);
                    row.put("runtime_generation", s.runtimeGeneration);
                    arr.put(row);
                }
                obj.put("subscriptions", arr);
            } catch (JSONException ignored) {}
            return obj;
        }
    }

    private State state = State.INSTALLED_NOT_ACTIVATED;
    private boolean activated;
    private boolean rebootRequired;
    private PrivilegeProbe probe = new PrivilegeProbe(false, false, false);
    private boolean downlinkReady;
    private boolean uplinkReady;
    private boolean incallMusicFailed;
    private boolean singleSimDedicatedVoiceEnabled = false;
    private boolean quarantined = false;
    private List<SimSlotFact> sims = Collections.emptyList();

    public synchronized void onPrivilegedAttached(PrivilegeProbe probe) {
        this.activated = true;
        this.rebootRequired = false;
        this.probe = probe == null ? new PrivilegeProbe(false, false, false) : probe;
        this.downlinkReady = this.probe.captureAudioOutputReady;
        recomputeLocked();
    }

    public synchronized void onTelephonyProbed(List<SimSlotFact> probedSims) {
        this.sims = probedSims == null ? Collections.emptyList() : new ArrayList<>(probedSims);
        recomputeLocked();
    }

    public synchronized void setSingleSimDedicatedVoiceEnabled(boolean enabled) {
        this.singleSimDedicatedVoiceEnabled = enabled;
        recomputeLocked();
    }

    public synchronized void updateAudioCapabilities(boolean downlinkReady, boolean uplinkReady, boolean incallMusicFailed) {
        this.downlinkReady = downlinkReady && probe.captureAudioOutputReady;
        this.uplinkReady = uplinkReady && !incallMusicFailed && this.downlinkReady;
        this.incallMusicFailed = incallMusicFailed;
        recomputeLocked();
    }

    public synchronized void setQuarantined(boolean quarantined) {
        this.quarantined = quarantined;
        recomputeLocked();
    }

    public synchronized void onPrivilegedBinderDied(boolean rebootDetected) {
        this.activated = false;
        this.rebootRequired = rebootDetected;
        this.downlinkReady = false;
        this.uplinkReady = false;
        this.sims = Collections.emptyList();
        this.state = rebootDetected ? State.REBOOT_REQUIRED : State.BINDER_DEAD;
    }

    public synchronized Snapshot snapshot() {
        int validSimCount = 0;
        boolean anyQuarantinedIccid = false;
        for (SimSlotFact s : sims) {
            if (s.iccidValid && s.slotIndex >= 0 && s.subId > 0) validSimCount++;
            else if (!s.iccidValid) anyQuarantinedIccid = true;
        }
        boolean smsReady = activated && probe.smsPrivilegeReady && validSimCount > 0;
        boolean voiceReady = activated
            && probe.telephonyPrivilegeReady
            && probe.captureAudioOutputReady
            && downlinkReady
            && uplinkReady
            && singleSimDedicatedVoiceEnabled
            && validSimCount == 1
            && !quarantined;

        String voiceReason = "";
        if (!activated) {
            voiceReason = rebootRequired ? "reboot_required" : "companion_not_activated";
        } else if (quarantined) {
            voiceReason = "ending_unknown";
        } else if (!probe.captureAudioOutputReady || !downlinkReady) {
            voiceReason = "capture_audio_output_unavailable";
        } else if (incallMusicFailed || !uplinkReady) {
            voiceReason = "incall_music_unavailable";
        } else if (!singleSimDedicatedVoiceEnabled) {
            voiceReason = "dedicated_single_sim_voice_disabled";
        } else if (validSimCount == 0) {
            voiceReason = anyQuarantinedIccid ? CompanionIccidValidator.ERR_NON_DECIMAL : "no_active_sim";
        } else if (validSimCount > 1) {
            voiceReason = "multi_sim_voice_not_supported";
        }

        String primaryBlocking = "";
        if (!activated) {
            primaryBlocking = state == State.BINDER_DEAD ? "companion_binder_dead"
                : (rebootRequired ? "reboot_required" : "companion_not_activated");
        } else if (!smsReady) {
            if (!probe.smsPrivilegeReady) primaryBlocking = "sms_privilege_unavailable";
            else if (anyQuarantinedIccid) primaryBlocking = CompanionIccidValidator.ERR_NON_DECIMAL;
            else primaryBlocking = "no_active_sim";
        } else if (!voiceReady) {
            primaryBlocking = voiceReason;
        }

        return new Snapshot(state, probe.smsPrivilegeReady, probe.telephonyPrivilegeReady,
            probe.captureAudioOutputReady, downlinkReady, uplinkReady,
            singleSimDedicatedVoiceEnabled, smsReady, voiceReady, quarantined,
            primaryBlocking, voiceReason, sims);
    }

    private void recomputeLocked() {
        if (!activated) {
            state = rebootRequired ? State.REBOOT_REQUIRED : State.INSTALLED_NOT_ACTIVATED;
            return;
        }
        int validSimCount = 0;
        for (SimSlotFact s : sims) {
            if (s.iccidValid && s.slotIndex >= 0 && s.subId > 0) validSimCount++;
        }
        boolean smsReady = probe.smsPrivilegeReady && validSimCount > 0;
        boolean voiceReady = probe.telephonyPrivilegeReady
            && probe.captureAudioOutputReady
            && downlinkReady
            && uplinkReady
            && singleSimDedicatedVoiceEnabled
            && validSimCount == 1
            && !quarantined;

        if (voiceReady) {
            state = State.VOICE_READY;
        } else if (smsReady) {
            state = State.SMS_READY;
        } else if (!sims.isEmpty() || probe.smsPrivilegeReady || probe.telephonyPrivilegeReady) {
            state = State.TELEPHONY_PROBED;
        } else {
            state = State.ACTIVATED;
        }
    }
}
