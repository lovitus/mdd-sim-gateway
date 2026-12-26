# Phase 5 — Optional MDD-Signed PhoneLink Companion APK (Internal Android SIM Hosting)

> **Navigation:** [← Prev: Phase 4](./phase-4-multi-user-country-policy-and-cdr.md) · [Master Decision & Index](../../decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md) · **Phase 5** · [Owner-Assisted Verification Checklist](./owner-assisted-verification-checklist.md) · [Deferred PhoneLink Items →](../../../postponed-tasks.md#phonelink_dual_sim_and_esim_deferred) · [Ledger](../../status/README.md)

- **Status:** Implemented (`needs_verification` — automated `:phonelink-companion` guardrails, 5A SMS, and opt-in 5B voice adapters completed; physical spare-phone ADB activation & OEM `INCALL_MUSIC` qualification tracked in [Owner-Assisted Verification Checklist](./owner-assisted-verification-checklist.md#b-physical-spare-phone-phonelink-companion-activation-sms-smoke--oem-incall_music-qualification))
- **Upstream Reference:** `shellus/phonelink` at `985c20a9` (**MIT License** — preserve copyright/license notices and audit bundled native dependencies before reuse)
- **Estimated Effort:** 4–8+ engineer-weeks (Milestone 5A SMS-first is lower risk; Milestone 5B voice is strongly OEM/ROM hardware-dependent)

---

## 1. Why a Separate Optional Companion APK (Owner Ruling 3)

Even though cooperating across two APKs adds a small IPC boundary, a **standalone MDD-signed Companion APK** is strictly the cleanest and safest decoupling:

1. **Zero Burden on Ordinary Users & Family Members:** Anyone using MDD as a normal client, family member, or USB OTG reader host **never installs the Companion APK** and gets 100% of MDD's features — including calling and texting through shared PhoneLink numbers hosted on the operator's spare phone! Only the operator building MDD hosting infrastructure installs & ADB-activates the Companion on dedicated SIM-hosting Android spare phones.
2. **Same-UID Binder Constraint:** Upstream `PrivilegedBridge.java:11-18` and `BridgeProvider.java:8-42` strictly enforce `callingUid == myUid()`. Installing stock `phonelink-host.apk` alongside MDD gives MDD **zero** Binder access. Building our own MDD-signed Companion keeps the privileged instrumentation inside the Companion's UID while exposing a dedicated, narrowly scoped, **signature-permission + caller package/certificate verified AIDL façade** to MDD Android Agent.
3. **Android 14–16 `targetSdk` Protection:** Upstream `phonelink` targets `targetSdk 32` (`host/app/build.gradle:4-5`) to bypass strict Android 14–16 foreground service types (`phoneCall`, `microphone` while-in-use, Android 15+ boot-start restrictions), whereas MDD targets `targetSdk 36` (`android-agent/app/build.gradle:28,39`). Isolating the privileged instrumentation inside the optional Companion preserves MDD's `targetSdk 36` stability and distribution hygiene.
4. **Zero Credential Exposure:** MDD Core tokens, TLS pins, and proxy secrets stay strictly inside the main MDD Android Agent — **never** passed to the Companion APK.

---

## 2. Core Reuse & Companion Lifecycle Architecture

Once [Phase 1](./phase-1-hosted-line-directory-and-sms.md) (`HostedLine`) exists, cloud registration and multi-client discovery are remarkably clean:
- **Zero PhoneLink Node.js Server:** No second backend, no second SQLite DB, no second login system, and no second WebUI.
- **Reuses Existing MDD Connection:** MDD Android Agent detects the local Companion over the verified AIDL façade, binds internal-SIM slots as `HostedLine` (`access = "cellular"`, `execution = "agent_hosted"`, `provider_kind = "phonelink_internal_sim"`), and publishes them over MDD's existing `/v1/agent/ws` (and `/v1/agent/media/ws` / Phase 3 WebRTC). WebUI, Windows Desktop, and other Android clients see and use them through the exact same `RichSelect`, dialer, SMS threads, ACLs, country policy, and CDR ledger.

### Explicit Companion Activation State Machine
Because ADB shell activation (`am instrument` + `UiAutomation.adoptShellPermissionIdentity()`) resets on every phone reboot, MDD models Companion health explicitly and fails closed on loss:

```text
NOT_INSTALLED
   ↓
INSTALLED_NOT_ACTIVATED     (visible prompt on spare host: run ADB activation)
   ↓
ACTIVATED                   (Binder live + privilege verified)
   ↓
TELEPHONY_PROBED            (active subscription + verified ICCID/slot bound)
   ↓
SMS_READY / VOICE_READY     (independent capability flags published to Core)
   ↓
BINDER_DEAD / REBOOT_REQUIRED  (Binder death immediately withdraws hosted lines)
```

*Isolation Guarantee:* When the Companion is absent, unactivated, or dead, MDD's normal Gateway client, external USB CCID VoWiFi, and USB eSIM management continue working 100% unaffected.

---

## 3. Shared Pre-Integration Guardrails (Mandatory Before 5A & 5B)

1. **Pre-Enumeration OMAPI Slot Reservation (`ReaderHub.java:321-345`):** MDD's `ReaderHub` automatically enumerates all Android OMAPI readers and probes SIM identity. Before activating PhoneLink hosting for an internal SIM slot, MDD must **reserve/exclude that internal UICC slot prior to OMAPI enumeration** (draining existing sessions, withdrawing old topology, and invalidating generations at `ReaderHub.java:348-363,414,481`). External USB CCID arbitration (`UsbReaderArbiter`) remains completely independent; duplicate ICCIDs across transports are rejected fail-closed.
2. **ICCID & Equipment Identity Canonicalization (`agentlink/types.go:2917-2927, 3003-3007`):** Upstream `phonelink` (`server/protocol.js:5-8`) allows hexadecimal ICCIDs (`[0-9A-Fa-f]{18,22}`), whereas MDD requires ASCII digits only (and 14–17 digit Equipment IDs). Admit validated decimal identities only; strip terminal `F` **exclusively** when confirmed as BCD filler (`SimProtocol.java:70-77`), and quarantine non-decimal hex values without silent truncation or hashing.
3. **Strict Exclusion of `StkProfileSwitcher`:** Do **not** port or expose `StkProfileSwitcher.java` or `TelephonyCore.java:787-838` (which toggles global airplane mode, requires disabling lockscreen PIN, contends for global `UiAutomation`, and conflicts with `ESIM_FINAL`). Tracked as deferred in [`PHONELINK_DUAL_SIM_AND_ESIM_DEFERRED`](../../../postponed-tasks.md#phonelink_dual_sim_and_esim_deferred).

---

## 4. Milestone 5A — Internal-SIM Presence & SMS Send/Receive (Priority 1 — Owner's Most Frequent Workflow)

Delivers high daily value with zero cellular audio HAL fragility and zero `TelecomManager` global-hangup risk:

- **Presence & Diagnostics:** Publish active internal-SIM identity (`iccid`, `msisdn`, carrier name, signal/network registration, battery/charging health) to Core as a `HostedLine` with `sms_send` / `sms_receive` capabilities.
- **Inbound SMS Dual-Channel Reconciliation:** Combine high-priority `SMS_RECEIVED` PDU parsing with `content://sms` polling/reconciliation (handling Android SMS `_id` reuse after deletion by assigning stable Core-scoped durable event IDs keyed to `(provider, sub_generation, line_id, reference, peer, timestamp_bucket, body_hash)`).
  - Unattributable messages stay quarantined/unassigned rather than guessing whichever SIM currently occupies a slot.
  - Preserve local event ID across Core snapshot echoes so neither the host phone nor Core Telegram/Email forwarders double-notify.
  - Document OEM OTP-protection settings (MIUI/HyperOS/ColorOS SMS security toggles) cleanly in diagnostics.
- **Explicit Subscription Outbound SMS:** Remove upstream `TelephonyCore.requireActiveSubscription(args, true)` default-SIM fallback! Require explicit `subId` + verified `ICCID` + `generation` immediately before `SmsManager.divideMessage()` dispatch; propagate per-part submission and delivery receipts (`SMSSendOutcome`) with zero automatic paid retry on uncertainty.

---

## 5. Milestone 5B — Dedicated Single-SIM Spare-Phone Voice (Strict Guardrails)

Proceed only after Milestone 5A is stable in field use, and **strictly scoped to dedicated single-active-SIM spare phones** until per-call `InCallService` binding is implemented:

1. **Fix Upstream `disconnect():898` Paid-Call Leak (Critical Blocker):** Upstream `TelephonyCore.disconnect():898` only stops audio without hanging up the carrier call! In MDD's Companion adapter, **any Core lease expiry (15 s grace), Binder death, or unrecoverable media drop MUST immediately execute carrier hangup** + bounded physical idle readback (`TelephonyManager` idle check) + 30–45 s bounded `ending_unknown` self-healing ceiling (Owner Ruling 1).
2. **Single-SIM Dedicated-Phone Call Guard:** Because upstream `TelecomManager.acceptRingingCall()`/`endCall()` operate on global foreground call state without per-call IDs:
   - Require explicit single-active-SIM host enrollment + single device-wide call lease;
   - Reject concurrent, held, waiting, emergency, externally initiated, or ambiguous calls and subscription switches;
   - Never forward captured cellular audio before explicit Core media admission (preventing accidental leakage of an ordinary local call).
3. **Device-Wide Audio HAL Arbiter (`DeviceVoiceCallArbiter`):** Coordinate Android `AudioManager` ownership across `VoiceAudioEngine.java` (`MODE_IN_COMMUNICATION`), local USB VoWiFi, and Companion cellular audio (`MODE_IN_CALL`, `VOICE_DOWNLINK`, `TYPE_TELEPHONY` / `INCALL_MUSIC`) using explicit ownership tokens. (External USB readers in `REMOTE_SHARED` Core-hosted mode do not touch Android audio HAL and run 100% concurrently with PhoneLink.)
4. **16↔8 kHz Anti-Aliased PCM Bridge & Honest Half-Duplex Reporting (M55):**
   - Insert a stateful, anti-aliased bidirectional 16 kHz (640 B / 20 ms) ↔ 8 kHz (320 B / 20 ms) mono PCM16 converter at the Companion adapter boundary (until wideband 16 kHz WebRTC ships);
   - Never substitute microphone capture for telephony uplink;
   - Replace upstream `CallAudio.degradeUplinkOnly()` silent fallback with explicit independent `downlink_ready` and `uplink_ready` capability flags so Core/UI never advertises full-duplex voice on an OEM ROM where `INCALL_MUSIC` fails.

---

## 6. Acceptance Gate

- **Milestone 5A:** Hosted CI unit/contract tests for AIDL signature verification, Binder-death withdrawal, OMAPI pre-enumeration exclusion, BCD `F`-padding ICCID validation, explicit `subId` rejection on mismatch, and inbound PDU+DB dedupe; plus physical spare-phone non-paid inbound SMS & authorized single outbound SMS receipt.
- **Milestone 5B:** Model/ROM-specific physical single-SIM spare-phone qualification under explicit paid-call authorization proving: bidirectional downlink + `INCALL_MUSIC` uplink audio, remote hangup → physical `TelephonyManager` idle, **forced network/Binder disconnect → automatic physical carrier hangup within 15 s grace (zero runaway billing)**, and bounded recovery back to `Ready`.
- **Execution Checklist:** See [Owner-Assisted Verification Checklist](./owner-assisted-verification-checklist.md) for the exact separation between automated CI proofs and owner-run physical hardware checks.

---

## 7. Explicitly Deferred Scope (Cross-Referenced to `postponed-tasks.md`)

Per Owner Ruling 3 (2026-12-26), the following capabilities are **intentionally excluded from Phase 5** and tracked permanently in [`postponed-tasks.md#phonelink_dual_sim_and_esim_deferred`](../../../postponed-tasks.md#phonelink_dual_sim_and_esim_deferred) (ledger ID `PHONELINK_DUAL_SIM_AND_ESIM_DEFERRED` in [docs/status/acceptance.json](../../status/acceptance.json)):

| Deferred Item | Why Deferred Now | Prerequisite to Re-Open |
| --- | --- | --- |
| **Dual-SIM concurrent management & personal-phone hosting** | Requires multi-subscription state isolation, personal-call privacy fencing, and non-disruptive local-user priority. | Dedicated single-SIM Milestone 5A/5B stable + explicit personal-phone isolation spec. |
| **Dual-SIM voice & exact per-call `InCallService` control** | Upstream `TelecomManager.acceptRingingCall()`/`endCall()` are device-global (check-to-action race risks terminating unrelated calls when SIM 2 rings or local user answers). | Eligible Android `InCallService` binding individual `android.telecom.Call` objects + `PhoneAccountHandle` to MDD's immutable occurrence fence. |
| **Internal-slot eSIM / STK profile switching (`StkProfileSwitcher`)** | Requires disabling lockscreen PIN, holds global `UiAutomation`, toggles whole-device airplane mode (`TelephonyCore.java:787-838`), and cannot fulfill MDD `ESIM_FINAL` physical-deletion / retained-notification semantics. | Separate opt-in local-only ROM-qualified design (or OMAPI ARA-M direct APDU where hardware permits), strictly segregated from `ESIM_FINAL` and family grants. |
