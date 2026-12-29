# Phase 2 — Core-Relayed Hosted Voice & `go-runtime/clientcore` Consolidation

> **Navigation:** [← Prev: Phase 1](./phase-1-hosted-line-directory-and-sms.md) · [Master Decision & Index](../../decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md) · **Phase 2** · [Next: Phase 3 →](./phase-3-webrtc-p2p-and-turn-fallback.md) · [Fyne Deferral](../../../postponed-tasks.md#windows_fyne_fallback_retirement)

- **Status:** Planned (not yet implemented)
- **Estimated Effort:** 3–5 engineer-weeks (core voice + incremental `clientcore` extractions)
- **Key Value:** Delivers end-to-end distributed calling over the proven Core WSS PCM relay **before** adding WebRTC complexity, while cutting Windows/Android orchestration duplication via `go-runtime/clientcore`.

---

## 1. Objective

1. Enable bidirectional remote outbound and incoming voice calls on `HostedLine`s (Windows and Android local VoWiFi hosts) using the existing Core ticketed 8 kHz PCM WSS media broker (`internal/agentmedia` / `internal/cellularmedia`), proving call ownership, anti-runaway-charge lease teardown, and bounded self-healing quarantine end-to-end.
2. Extract the **Top-3 highest-ROI duplicated state machines** out of `go-runtime/cmd/mdd-agent` (46.3k LOC) and `android-agent` (`LocalVowifiController.java`, 5,895 LOC) into public, portable packages under `go-runtime/clientcore/*` without breaking the Windows AGPL boundary.

---

## 2. Hosted Voice over Core WSS Relay

### 2.1 Headless Host Audio Adapter (No Host Mic/Speaker Hijack)
- **Windows (`desktop_local_vowifi_windows.go`):** Refactor `localVoWiFiManager.openLocalAudio()` behind an `AudioEndpoint` interface:
  - Locally owned call → opens WASAPI mic/speaker (`desktop_audio_windows.go`);
  - Remotely owned call → binds a **headless network PCM adapter** pumping 320-byte 8 kHz S16LE frames over `/v1/agent/media/ws` (host physical mic/speaker remain closed).
- **Android (`LocalVowifiController.java`, `LocalAudioBridge.java`):** Same split — remote hosted calls bypass `VoiceAudioEngine` mic/speaker capture and attach directly to the network PCM bridge while enforcing device-level single-audio-call arbitration where needed.

### 2.2 Atomic Incoming Call Ownership Election & Local Arbitration
- Generalize `internal/cellularmedia/service.go` (`claimIncoming`, `bindClaimSession`, `finishClaim`) to `HostedLine` targets:
  - Incoming ring fans out to all authorized clients (WebUI, Windows, Android) plus local host UI;
  - First claimant acquires an atomic Core answer lease bound to `(account, principal, line_id, agent_id, process_generation, runtime_generation, incoming_event_id, operation_id)`;
  - Hosting Agent runs the final exclusive lock against the real SIP dialog (so if the physical local user answers 50 ms earlier, the stale remote reservation is rejected cleanly and Core updates all ringing clients).
- Losing clients clean up only their own local media session — never sending hangup for a call owned by another claimant.

### 2.3 Anti-Runaway-Charge Lease Watchdog & Bounded Quarantine Recovery
Implements [Phase 0 §3.2–3.3](./phase-0-contracts-and-safety-guards.md#3-hard-safety--fallback-invariants-owner-ruling-1):
- Every remotely owned call starts with a renewable **15 s lease** (renewed every 5 s via heartbeat).
- If the remote caller disappears or Core media/control heartbeat stalls >10–15 s, the hosting Agent **executes physical `SIP BYE`/`CANCEL`**, verifies local dialog idle, and releases the line.
- If teardown confirmation is uncertain (`ending_unknown`), the host actively reconciles every 2–5 s with a **30–45 s hard ceiling** + forced local dialog teardown + idle verification so the line self-heals back to `Ready` automatically instead of staying permanently blocked.

### 2.4 Generalizing WebUI / Client Call Selectors
- Decouple `webui/src/goCallCoordinator.jsx`, `webui/src/api.js`, `DesktopCalls.jsx`, Android `CallPlan`, and `core/callhistory` from hardcoded `vowifi` vs `cellular` URL switches by introducing a Core-provided line descriptor + common call admission endpoint (preserving backward compatibility for existing routes).

---

## 3. Multi-Platform Code Consolidation (`go-runtime/clientcore/*`)

### 3.1 Exact Go Module Dependency Graph (No Import Cycles, AGPL-Safe)
- `go-runtime/go.mod` stays **independent of `providers/vowifi-go`** (preserving the Windows AGPL process boundary verified at `.github/workflows/go-runtime.yml:1915-1923`).
- Shared libraries live as **public packages** under the existing `github.com/lovitus/mdd-sim-gateway/go-runtime` module (not `go-runtime/internal/...`), so both `go-runtime/cmd/mdd-agent` and the separate `android-agent/native-core` module import them with **zero new Go modules or `replace` directives**:
  - `go-runtime/telephony/*`: `AudioFormat`, `VoiceExecutor`, `SMSExecutor`, `AudioEndpoint`, typed `DialResult`/`AnswerResult`/`SMSResult`.
  - `go-runtime/clientcore/*`: platform-neutral orchestration state machines.
- Eliminate package-global registry/DNS assumptions inside `android-agent/native-core` so future multi-line/multi-provider instances run cleanly without global collisions.

### 3.2 Top-3 Highest-ROI Extractions (`W` = `desktop_local_vowifi_windows.go`, `A` = `LocalVowifiController.java`)

| Priority | Shared Package | Consolidated Logic & Preserved Invariants |
| --- | --- | --- |
| **1** | `go-runtime/clientcore/vowifi/supervisor.go` | Unifies `W:983-1051,1547,1691-1729` & `A:48-54,2824-2846,3986-4122`: failure classification, reconnect eligibility, carrier holdoffs, permanent-error stops, stale-attempt rejection (parameterizing Windows jitter & Android backoff; preserving disabled rekey intent, PIN guards, and Android USB recovery cooldown). |
| **2** | `go-runtime/clientcore/call/lease.go` | Unifies `W:929-948,1052-1196,2463,2702,2951,3235` & `A:4401-4505,4567-4636,5740-5746`: call admission, exact-generation ownership, terminal-event suppression, cancellation races, disconnect hangup watchdog, and bounded `ending_unknown` reconciliation. |
| **3** | `go-runtime/clientcore/messaging/intent.go` | Unifies `W:3391,3575-3626,3678-3722`, `desktop_local_journals_windows.go:354-466`, & `A:4787-4910`: durable pre-dispatch intent, partial multipart outcomes, uncertainty reconciliation, and explicit resend authorization (retaining Windows DPAPI & Android Keystore storage adapters). |

*Migration Discipline:* Record deterministic event traces → compare in shadow mode → transfer one state machine at a time; never run two competing schedulers simultaneously.

---

## 4. Separate Deferred Workstream: Windows `-ui=fyne` Retirement

Retiring the legacy Windows Fyne fallback is tracked separately in [`WINDOWS_FYNE_FALLBACK_RETIREMENT`](../../../postponed-tasks.md#windows_fyne_fallback_retirement) and must **not** be bundled into hosted-voice changes. All 5 prerequisites must be satisfied first:

1. Explicit owner sign-off to remove the `-ui=fyne` emergency fallback (`gui_entry_windows.go:32-55`).
2. Native Windows recovery UX when WebView2 Runtime is missing/broken (install/repair prompt, first-run config, diagnostics, safe shutdown replacing `webview2_host_windows.go:600,628-677`).
3. Decouple remaining `fyne.App` references from `desktop_comms_windows.go:162,244`, `desktop_sms_windows.go:276`, `desktop_ws_sync_windows.go:657` while **preserving macOS Fyne (`gui_entry_darwin.go:10`)**.
4. Full WebView2 parity sign-off across auth, local VoWiFi, uncertain calls/SMS, eSIM safeguards, notifications, and zero-process tray lifecycle.
5. Remove CLI/tray/bridge/React switches together (`desktop_bridge_windows.go:1915-1925`, `DesktopSystem.jsx:181-185`) and update the positive Fyne binary assertion at `.github/workflows/go-runtime.yml:1918` while preserving AGPL and WebView2 lifecycle CI gates (`L585-610, 1920-1923`).

---

## 5. Acceptance Gate

- Hosted CI Red → Green tests for: headless host call (zero host mic open), dual-client incoming answer race, local-user-wins race, caller drop → host 15 s lease expiry → physical carrier hangup, and `ending_unknown` → bounded 30–45 s self-healing back to `Ready`.
- Live verification (with separate paid-call authorization where carrier calls are placed): `Browser → Core → Windows local VoWiFi`, `Android → Core → Windows local VoWiFi`, and `Windows → Core → Android local VoWiFi` bidirectional voice + physical SIP-dialog idle confirmation.
