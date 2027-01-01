# Edge-Hosted Mesh Telephony, Multi-Platform Reuse, and Optional PhoneLink Companion — Architecture Decision & Master Plan

- **Date:** 2026-12-26
- **Status:** Architecture decision & phased roadmap approved by project owner on 2026-12-26; Phases 0–5 implementation and automated verification completed on `feat/edge-hosted-mesh-and-phonelink`, expanded on 2026-12-28 under owner **Option A (`PHONELINK_OPTION_A_EXPANSION`)** (Dual-SIM concurrent hosting + per-subscription isolated voice/SMS and internal-slot removable eSIM local LPA), and closed on 2026-12-29 with single-IP TURN same-call peer hairpinning + port-level SSRF isolation (`A.2-b`), Windows local-console physical WASAPI WebRTC direct calling (`A.2-a`), `events.db` write-suppression / rolling retention / atomic compaction + live backup (`C.2`), opt-in Tier-3 root internal-slot eUICC LPA (`D.2`), and vendor ROM SMS permission detection/guidance (`OemSmsPermissionAdvisor`). Full candidate live receipts are recorded in [Owner-Assisted Verification Checklist](../plans/2026-12-26-edge-mesh-phonelink/owner-assisted-verification-checklist.md) (`needs_verification` solely until Draft PR #80 merges to `main`).
- **Reviewed Baseline:** `main` at `b857dc29026cd18999b9da14c4894d50e8717511` · Upstream reference: `shellus/phonelink` at `985c20a9` (MIT License)
- **Cross-Model Review Provenance:** Dual-session independent `gpt-6.3-astra` (`xhigh`) architecture review (`01a2afe8` end-to-end protocol/mesh/PhoneLink audit + `01a2b001` dedicated `arch-reuse-phonelink` module DAG & adversarial PhoneLink shard; prior degraded pre-refresh session `01a2afda` discarded)

---

## Navigation Map

### Phased Implementation Plans (Individual Trackable Documents)

| Phase | Document | Scope Summary | Rough Estimate |
| --- | --- | --- | --- |
| **Phase 0** | [Phase 0 — Contracts, Safety Watchdogs & Policy Freeze](../plans/2026-12-26-edge-mesh-phonelink/phase-0-contracts-and-safety-guards.md) | `M03` narrow media amendment, pluggable transport fallback, anti-runaway-charge disconnect hangup watchdog, bounded `ending_unknown` self-healing ceiling, offline outbound fail-fast | 3–5 engineer-days |
| **Phase 1** | [Phase 1 — HostedLine Directory, Protocol Negotiation & Edge SMS](../plans/2026-12-26-edge-mesh-phonelink/phase-1-hosted-line-directory-and-sms.md) | `HostedLine` catalog discriminator, `agentlink` `hosted-telephony-v1`, decoupled Android Agent link, Windows-first then Android local VoWiFi presence & SMS send/receive | 2–4 engineer-weeks |
| **Phase 2** | [Phase 2 — Core-Relayed Hosted Voice & `clientcore` Consolidation](../plans/2026-12-26-edge-mesh-phonelink/phase-2-core-relayed-voice-and-clientcore.md) | Hosted bidirectional voice over existing Core 8 kHz PCM WSS broker, headless host audio adapter, atomic incoming answer lease, `go-runtime/clientcore` Top-3 extractions, Fyne retirement prerequisites | 3–5 engineer-weeks |
| **Phase 3** | [Phase 3 — WebRTC P2P Direct Media & Controlled TURN Fallback](../plans/2026-12-26-edge-mesh-phonelink/phase-3-webrtc-p2p-and-turn-fallback.md) | `/v1/signaling/ws`, native browser + resident Go Windows `pion/webrtc/v4` + Android WebRTC, concurrent ICE + TURN (`PermissionHandler` LAN guard), 4G `SetInterfaceFilter`, M55 preflight challenge, `relay-only` IP privacy | 4–8 engineer-weeks |
| **Phase 4** | [Phase 4 — Multi-User Family Grants, Country Policy & CDR Ledger](../plans/2026-12-26-edge-mesh-phonelink/phase-4-multi-user-country-policy-and-cdr.md) | Stable `Account`/`Principal`/`LineGrant` (`send_sms` vs `read_received_sms` split), pre-pagination ACL snapshots, `libphonenumber`/E.164 country policy, append-only Core Usage Ledger (CDR) | 4–8 engineer-weeks |
| **Phase 5** | [Phase 5 — Optional MDD-Signed PhoneLink Companion APK](../plans/2026-12-26-edge-mesh-phonelink/phase-5-phonelink-companion.md) | Standalone optional Companion APK for operator-managed spare phones: Milestone 5A (Priority 1: Internal-SIM Presence + SMS), Milestone 5B (Dedicated Single-SIM Voice with safe teardown & 16↔8 kHz bridge) | 4–8+ engineer-weeks |

### Related Decisions & Postponed Tracking References

- Owner-assisted physical & paid-carrier verification checklist: [Owner-Assisted Verification Checklist](../plans/2026-12-26-edge-mesh-phonelink/owner-assisted-verification-checklist.md)
- Prior durable lifecycle model: [2026-12-24 Card Lifecycle & Migration Notes](./2026-12-24-card-lifecycle-and-migration-notes.md)
- Standing product scope & `ESIM_FINAL`: [2026-09-20 Current Scope](./2026-09-20-current-scope.md) · [2026-09-24 Android Client Scope](./2026-09-24-android-client-scope.md)
- Versioned Ledger & `M03` criterion: [docs/status/README.md](../status/README.md#m03) · [docs/status/acceptance.json](../status/acceptance.json)
- Active & Deferred tracking in [postponed-tasks.md](../../postponed-tasks.md):
  - Planned program tracker: [`EDGE_HOSTED_TELEPHONY_AND_PHONELINK_COMPANION`](../../postponed-tasks.md#edge_hosted_telephony_and_phonelink_companion)
  - Deferred PhoneLink dual-SIM / dual-SIM voice / internal eSIM-STK items: [`PHONELINK_DUAL_SIM_AND_ESIM_DEFERRED`](../../postponed-tasks.md#phonelink_dual_sim_and_esim_deferred)
  - Deferred Windows `-ui=fyne` emergency fallback retirement: [`WINDOWS_FYNE_FALLBACK_RETIREMENT`](../../postponed-tasks.md#windows_fyne_fallback_retirement)

---

## 1. Three Owner-Approved Strategic Rulings (2026-12-26)

1. **Ruling 1 — Narrow Amendment to `M03` with Strict Decoupling, Fallback, Anti-Runaway-Charge, and Bounded Self-Healing:**
   - **Approved:** Control plane, authentication, SMS routing, multi-user ACLs, country-code filtering, and billing/CDR accounting remain **100% Core-mediated** (clients never send direct control/hardware commands to an Agent). Only **Core-authorized, short-lived, per-call encrypted voice media** may negotiate WebRTC ICE P2P direct connectivity in [Phase 3](../plans/2026-12-26-edge-mesh-phonelink/phase-3-webrtc-p2p-and-turn-fallback.md), with mandatory `relay-only` policy support for family/delegated sub-accounts.
   - **Mandatory Safety & Decoupling Invariants (Owner Condition):**
     - **Pluggable Transport & Deterministic Fallback:** Voice media transport (`WebRTC Direct` → `WebRTC TURN` → `Core WSS PCM`) must be strictly decoupled from carrier SIP/cellular call ownership; media fallback or ICE restart must never trigger a second carrier `INVITE`/dial.
     - **Zero Runaway Carrier Charges on Disconnect:** Every remotely owned call on a hosting Agent is governed by a short renewable lease (10–15 s grace). If Core control connectivity OR peer media/ICE fails beyond the grace window, the hosting Agent **must immediately execute physical carrier hangup** (`SIP BYE/CANCEL` or cellular hangup) and verify physical idle readback. Silent audio-only disconnect while leaving a chargeable call alive is strictly prohibited.
     - **Bounded Quarantine / Anti-Stuck Self-Healing:** Any uncertain state (`ending_unknown` or lost teardown reply) must run active local hardware/dialog idle reconciliation every 2–5 s with a hard bounded ceiling (30–45 s max + forced local teardown + idle verification) so abnormal states never wedge a line indefinitely and disrupt normal service.
   - **Offline Outbound Fail-Fast:** When a hosting Agent is offline, remote outbound call/SMS attempts fail immediately with an explicit `"host offline"` error rather than silently queuing delayed paid retries. Inbound SMS uses durable host outbox store-and-forward (`ModemEvent` pattern).

2. **Ruling 2 — Approved Phased Delivery Order:**
   - Proceed incrementally along **Phase 0 → Phase 1 (Windows local VoWiFi first, then Android) → Phase 2 (Core-relayed voice + `clientcore` Top-3 extractions) → Phase 3 (WebRTC P2P + TURN) → Phase 4 (Multi-user family grants, country policy & CDR) → Phase 5 (Optional PhoneLink Companion APK)**.

3. **Ruling 3 — Optional Standalone MDD-Signed PhoneLink Companion APK, SMS-First Priority, and Explicit Deferrals:**
   - **Approved 2-APK Decoupling:** Although running two cooperating apps is less tidy than one, an optional **MDD-signed Companion APK** is the cleanest decoupled boundary: **ordinary clients and family members never install it** and still consume all MDD features (including calls/SMS through shared PhoneLink numbers). Only the operator building MDD hosting infrastructure installs and ADB-activates the Companion on dedicated SIM-hosting spare Android phones, keeping the main `targetSdk 36` MDD app free of privileged instrumentation and hidden-API fragility.
   - **Priority Order inside Phase 5:** Deliver **Internal-SIM presence + SMS send/receive first** (Milestone 5A — the owner's highest-frequency daily workflow), followed by **dedicated single-SIM spare-phone voice** (Milestone 5B).
   - **Explicitly Deferred & Cross-Referenced (2026-12-26 baseline, partially un-deferred by 2026-12-28 Option A below):** Dual-SIM concurrent management, personal/dual-SIM voice (`InCallService` per-`Call` object binding), and internal-slot eSIM / STK profile switching were initially deferred on 2026-12-26 and tracked bidirectionally between [Phase 5](../plans/2026-12-26-edge-mesh-phonelink/phase-5-phonelink-companion.md#7-explicitly-deferred-scope-cross-referenced-to-postponed-tasksmd) and [`PHONELINK_DUAL_SIM_AND_ESIM_DEFERRED`](../../postponed-tasks.md#phonelink_dual_sim_and_esim_deferred).
   - **2026-12-28/29 Owner Addendum (`PHONELINK_OPTION_A_EXPANSION` + Tier-3 Root LPA & OEM SMS Guidance):** On 2026-12-28 the project owner authorized **Option A** on Draft PR #80 to un-defer and deliver: (a) **Dual-SIM concurrent hosting + per-subscription isolated voice/SMS** across Android 10–16 (`minSdk 29` Companion, per-subscription `PhoneAccountHandle` / `getCallStateForSubscription` / cross-SIM hangup fence, one active cellular voice call at a time rejecting concurrent sibling calls fail-closed, plus `OemSmsPermissionAdvisor` & Companion `SEND_SMS`/`READ_SMS`/`RECEIVE_SMS`/`READ_PHONE_STATE` manifest with `INTERNET=0` for vendor ROM setup guidance); and (b) **Internal physical SIM-slot removable eSIM white-card local LPA management** (Tier-1 OMAPI `SEService` → Tier-2 Companion `MODIFY_PHONE_STATE` → opt-in Tier-3 Root `RootEsimHelper` logical-channel fallback reusing `euicc-go` & `ESIM_FINAL` physical deletion + retained notifications, with per-slot call/SMS mutual-exclusion barrier and honest `isdr_restricted` reporting on non-rooted handsets where ARA-M allowlists or Android 16 `PhoneInterfaceManager` block ISD-R). Per-call Android `InCallService` (`android.telecom.Call`) concurrent/call-waiting voice and `StkProfileSwitcher` / global airplane-mode hacks remain excluded under [`PHONELINK_DUAL_SIM_AND_ESIM_DEFERRED`](../../postponed-tasks.md#phonelink_dual_sim_and_esim_deferred).

---

## 2. Strategic Architectural Verdict

| Owner Question | Verdict | Effort / Risk |
| --- | --- | --- |
| Can locally registered SIMs (`LOCAL_OWNED`) automatically share calls & SMS via Core while keeping reader/proxy/IMEI/eSIM local? | **Yes — strongly recommended.** Introduce first-class **`HostedLine`** decoupled from hardware `share`. | Medium–large · Moderate risk |
| Do we need to rewrite `agentlink`, `/v1/mobile/ws`, or media protocols? | **No rewrite.** Evolve `agentlink` additively via capability negotiation (`hosted-telephony-v1`), keep `/v1/mobile/ws` read-only snapshot, add `/v1/signaling/ws`, and layer WebRTC over the existing WSS PCM baseline. | Medium control · Large production WebRTC |
| Should we do a big-bang rewrite for multi-platform code reuse? | **No.** Preserve the hardened carrier/hardware/lifecycle engines (`vowifi-go`, `clientproxy`, `euicc-go`, `core`, `agentlink`); extract portable state machines into public **`go-runtime/clientcore/*`** and retire legacy Windows `-ui=fyne` separately. | Incremental · High ROI, low regression risk |
| Should we integrate `shellus/phonelink`, and is Core/WebUI discovery simple? | **Yes, selectively.** Cloud registration & WebUI/multi-client discovery are very clean once `HostedLine` exists (zero PhoneLink Node.js server needed). Android hosting requires an optional MDD-signed Companion APK with strict audio/OMAPI/call-ownership isolation. | Low–medium for SMS · High & OEM-dependent for voice |

---

## 3. Core Architecture: Four-Dimensional Ownership Split

Today MDD partially conflates **hardware ownership** (`share` / `ReaderFact`) with **line availability** (`core/mobile.go` `liveCards`). The target architecture separates four independent dimensions:

| Dimension | Authority | Notes |
| --- | --- | --- |
| **Physical Hardware & eSIM** (USB reader, APDU, local proxy pool, registration IMEI, eSIM download/delete/replay) | **Hosting Agent exclusively** | Never exposed to remote consumers when `management = "host_only"`. |
| **Line Identity & Execution Location** (`CoreManaged` vs `AgentHosted`: `local_vowifi_usb`, `windows_local_vowifi`, `phonelink_internal_sim`) | **Core Unified Catalog (`linecatalog`)** | Preserves `M02` (one catalog, one directory, one history). Never fabricate fake `ReaderFact` rows for local-only readers. |
| **Business Policy, ACL & Accounting** (`Account`/`Principal`/`LineGrant`, country prefix filter, append-only CDR ledger, atomic incoming answer lease) | **Core exclusively** | Preserves `M04`; unforgeable by edge or calling clients. |
| **Voice Audio Transport** (`WebRTC Direct` → `WebRTC TURN` → `Core WSS PCM`) | **Pluggable Media Adapter** | Per-call short-lived Core grant; transport change/ICE restart never redials carrier. |

```text
                              MDD Core
             ┌────────────────────────────────────┐
             │ Accounts, LineGrants & Country ACL │
             │ Unified Line Catalog (Core/Hosted) │
             │ Atomic Incoming Answer Lease       │
             │ SMS Store-and-Forward & Dedupe     │
             │ Append-Only Usage / CDR Ledger     │
             │ Signaling & Short-Lived TURN/WSS   │
             └─────────┬──────────────────┬────────┘
                       │                  │
        Authenticated Control       Authenticated Control
        (/v1/mobile/ws, HTTP,       (/v1/agent/ws: hosted-telephony-v1)
         /v1/signaling/ws)                │
          ┌────────────▼───────┐    ┌─────▼──────────────────┐
          │ Calling Client     │    │ Hosting Agent          │
          │ - WebUI Browser    │    │ - Windows Local VoWiFi │
          │ - Windows Desktop  │    │ - Android Local VoWiFi │
          │ - Android Client   │    │ - Optional PhoneLink   │
          └─────────┬──────────┘    │   Companion (via AIDL) │
                    │               │ (Hardware/eSIM Local!) │
                    │               └──────────┬─────────────┘
                    │                          │
                    └─── WebRTC P2P Direct ────┘
                       (fallback: Core TURN / WSS)
```

---

## 4. Eight Critical Deep-Audit Findings Governing All Phases

These concrete source-level discoveries from the dual-session `xhigh` audit directly shape the Phase 0–5 specifications:

1. **Android Client Login ≠ Hardware Agent Credential (`AgentService.java:327-337, 1109-1270`, `Link.java`):** Ordinary Android login authenticates `/v1/mobile/ws` with browser session cookies; `/v1/agent/ws` strips cookies and requires `Authorization: Bearer ...` + `X-MDD-Agent-ID`, and `agentlink.Server.add()` rejects duplicate live connections for the same `AgentID`. Therefore, edge line publishing must separate **authenticated Agent connectivity** from **USB hardware sharing (`share`)** rather than piggybacking on ordinary user cookies or opening a duplicate `AgentID` socket.
2. **8 kHz (320 B) vs 16 kHz (640 B) PCM Boundary (`desktopmedia/pcm.go`, `cellularmedia/browser.go`, `goCallMedia.js`, `mobilevowifi/types.go`):** Even when AMR-WB is negotiated on the carrier leg, MDD's current application PCM pipeline is **8 kHz mono S16LE (320 bytes / 20 ms)**, whereas `PhoneLink` uses **16 kHz (640 bytes / 20 ms)**. All new media seams must carry an explicit `AudioFormat` and use a stateful, anti-aliased 16↔8 kHz converter at the PhoneLink boundary rather than reinterpreting frame sizes.
3. **WebRTC P2P vs 4G Fail-Closed Isolation & `callsafety` Liveness:**
   - Default WebRTC ICE interface enumeration can leak packets over an isolated 4G WWAN interface; Go endpoints must enforce `pion/webrtc/v4` `SettingEngine.SetInterfaceFilter` alongside OS routing/WFP guards, and TURN must enforce `pion/turn/v5` `PermissionHandler` to block relays to private LAN infrastructure.
   - `go-runtime/callsafety/guard.go` currently relies on Core observing WSS media frames (10 s timeout). With direct P2P bypassing Core, the hosting Agent must hold a **renewable, expiring per-call lease + local RTP/ICE liveness watchdog + M55 endpoint-to-endpoint preflight challenge**.
4. **Windows Resident Go Media Ownership (Never Put WebRTC Inside WebView2):** Closing the Windows WebView2 UI releases `msedgewebview2.exe` to zero processes; putting WebRTC inside WebView2 would drop calls on window close. Resident Go (`mdd-agent`) must own the WebRTC/PCM media endpoint, and when hosting a *remote* caller's call, `localVoWiFiManager.openLocalAudio()` must be replaced with a **headless network PCM adapter** so the Windows host's physical mic/speaker remain untouched.
5. **Android Typed-Outcome Asymmetry & Single-Runtime Limit:** Windows helper already invokes `mobilevowifi.Client.DialWithOutcome()` (`DialOutcomeDispatchedUncertain`, `SMSSendOutcome.PossiblyDispatched`), while Android `android-agent/native-core/runtime.go` still wraps simpler `client.Dial()` into `jsonOK`/`jsonErr`, and `LocalVowifiController.java` (5,895 LOC) manages one primary runtime. Android `native-core` must surface typed outcomes before Android becomes a hosted executor.
6. **Go Module DAG & Windows AGPL Process Boundary (`.github/workflows/go-runtime.yml:1915-1923`):** `go-runtime` is prohibited from importing `providers/vowifi-go` (preserving the Windows AGPL process boundary), while `android-agent/native-core` is a separate Go module that cannot import `go-runtime/internal/...`. Therefore shared cross-platform logic belongs in **public, dependency-light packages under `go-runtime/clientcore/*` and `go-runtime/telephony/*`** — requiring zero new Go modules and zero import cycles.
7. **Multi-User Security & Privacy Traps (`core/mobile.go:55-100`):**
   - `mobileSnapshot()` currently shares a 1 s global cache and queries `messages.List("", 50)` globally; filtering *after* taking 50 global messages would starve a family member's inbox. Authorization filtering must happen **before pagination and before snapshot digest calculation**, and `send_sms` must be strictly separate from `read_received_sms` (protecting OTPs).
   - Direct ICE exposes peer IPs; delegated/family accounts must default to dual-endpoint `iceTransportPolicy: "relay"`.
   - `callhistory` is user-deletable and `allowance` tracks carrier-replied balances; real billing needs a separate **append-only Core Usage Ledger**.
8. **`shellus/phonelink` (`985c20a9`) Five Upstream Hazards:**
   - **Same-UID Binder lock** (`PrivilegedBridge.java:11-18`, `BridgeProvider.java:8-42`): stock `phonelink-host.apk` rejects cross-UID callers even with matching signatures → requires an MDD-signed Companion with a dedicated signature-permission + cert-verified AIDL façade.
   - **`targetSdk 32` vs MDD `targetSdk 36`**: upstream bypasses Android 14–16 FGS types by staying at SDK 32; MDD stays at SDK 36 and isolates privileged hosting in the Companion.
   - **Global `acceptRingingCall()`/`endCall()` & `disconnect():898` paid-call leak**: upstream `disconnect()` only stops audio without hanging up the carrier call, and `TelecomManager` lacks per-call identity → Milestone 5B must add mandatory physical hangup + idle readback on transport/lease loss and stay restricted to dedicated single-SIM spare phones until `InCallService` per-`Call` binding is built ([deferred](../../postponed-tasks.md#phonelink_dual_sim_and_esim_deferred)).
   - **Silent half-duplex degradation** (`CallAudio.degradeUplinkOnly()`): must surface separate downlink/uplink readiness flags per M55 rather than claiming full-duplex voice.
   - **`ReaderHub.java:321-345` OMAPI collision, hex ICCIDs, and STK airplane-mode blast radius**: reserve hosted internal slots *before* OMAPI enumeration, only strip proven BCD trailing-`F` padding (`SimProtocol.java:70-77`), and exclude `StkProfileSwitcher` (which toggles global airplane mode at `TelephonyCore.java:787-838` and grabs global `UiAutomation`) from Phase 5.

---

## 5. Codebase Quantitative Baseline & Consolidation Strategy

Measured on `main` (`b857dc29`, production files excluding `_test.go`):

| Module | Prod Files | Prod LOC | Assessment & Target Strategy |
| --- | ---: | ---: | --- |
| `providers/vowifi-go` (internal + `mobilevowifi` + upstream) | 318 | ~88,362 | **Keep intact.** Battle-tested 3-platform carrier engine (`Linux Core`, `Windows helper`, `Android libmddmobile.so`). |
| `go-runtime/clientproxy` + `clientnotify` + `euicc-go` | 9+ | ~3,689+ | **Keep intact.** Proven shared Go libraries across Windows & Android. |
| `go-runtime/internal/core` + `agentlink` | 48 | 18,089 | **Evolve additively.** Split `agentlink/types.go` (3,028 LOC) by domain; add hosted-line execution seam in Core. |
| `webui/src` (React WebUI + Windows `/desktop`) | 80 | 21,169 | **Keep & generalize.** Unify call/SMS descriptors so new executors don't add new UI mode forks. |
| `go-runtime/cmd/mdd-agent` (`package main`) | 88 | **46,349** | **Primary consolidation target.** Extract shared logic to `go-runtime/clientcore/*`; retire Windows `-ui=fyne` separately ([tracked](../../postponed-tasks.md#windows_fyne_fallback_retirement)). |
| `android-agent/app/src/main/java` + `native-core` | 81 | **36,774** | **Thin native shell.** Retain Material 3 UI + USB/FGS/audio adapters; migrate duplicated supervisor/lease/SMS-intent state machines out of 5,895-LOC `LocalVowifiController.java` into `go-runtime/clientcore/*`. |

### Module Dependency DAG (Preserving Windows AGPL Boundary)

```text
go-runtime/cmd/mdd-agent ────────┐
go-runtime/internal/core ────────┤
                                 ▼
                     go-runtime/clientcore/*
                     go-runtime/telephony/*
                     (public portable packages in go-runtime)
                                 ▲
android-agent/native-core ───────┤
         │                       │
         └──→ providers/vowifi-go/mobilevowifi
                         │
                         └──→ go-runtime/clientproxy
```

*Invariant:* `go-runtime` **never** imports `providers/vowifi-go` (`.github/workflows/go-runtime.yml:1915-1923`).

---

## 6. Governing Behavioral Counterexample Checklist (20 Scenarios)

Every phase must cover its applicable failure scenarios with deterministic pre-fix Red → Green tests on GitHub Hosted CI:

1. **Duplicate live SIM across two hosts:** Core fails closed into explicit conflict state; never last-write-wins.
2. **Local ↔ Shared mode switch during active call:** Blocked until physical/SIP termination is confirmed.
3. **Agent reconnect with new `ProcessGeneration`:** Old execution grants invalidated; stale results rejected.
4. **Delayed report from prior SIM insertion:** History preserved; current availability not restored.
5. **Lost SMS command response:** Uncertain state persisted (`PossiblyDispatched`); zero automatic paid resend.
6. **Partial multipart SMS failure:** Per-part receipts preserved; whole-message automatic retry prohibited.
7. **Simultaneous multi-client incoming answer:** Exactly one confirmed lease winner; losers clean up only local media.
8. **Local host user answers before remote reservation:** Host rejects late remote answer; Core updates all clients.
9. **WebRTC failure after carrier admission:** Bounded ICE restart / TURN fallback without second carrier `INVITE`; if unrecoverable past grace, physical carrier hangup fires.
10. **Core restart or caller disconnect during direct P2P call:** Host lease watchdog terminates the exact carrier call after 10–15 s grace (no runaway charges).
11. **Teardown confirmation lost (`ending_unknown`):** Active 2–5 s local dialog/hardware idle probe + bounded 30–45 s recovery ceiling clears quarantine automatically once physical idle is proven (no permanently wedged line).
12. **Browser refresh during active call:** Authorized status recovered without assuming media ownership transferred.
13. **Windows WebView2 closes during active call:** Resident Go call/media owner continues uninterrupted.
14. **Android PhoneLink Companion Binder dies:** Internal-SIM lines immediately withdrawn; USB readers and Core Gateway remain healthy.
15. **Android cellular foreground call changes (dual-SIM / call-waiting):** Ambiguous remote control/audio suspended immediately; never blindly hang up unrelated personal call.
16. **Android `content://sms` `_id` reuse after deletion:** Distinct durable message IDs and historical subscription attribution preserved.
17. **Family `LineGrant` revoked mid-session:** New dispatches blocked immediately, cached snapshots invalidated, active-call termination policy enforced.
18. **Multi-user SMS inbox pagination:** Authorized filtering executes *before* `LIMIT 50` (zero inbox starvation, zero OTP leak across accounts).
19. **Privacy policy requires `relay-only`:** Neither endpoint emits direct host/srflx ICE candidates; signaling strips disallowed candidates.
20. **Protected 4G interface enabled:** ICE, STUN, TURN, and DNS obey `SetInterfaceFilter` + OS fail-closed isolation; PhoneLink STK airplane-mode toggle remains excluded.
