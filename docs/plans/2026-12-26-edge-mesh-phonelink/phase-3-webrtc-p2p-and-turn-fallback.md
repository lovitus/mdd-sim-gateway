# Phase 3 — WebRTC P2P Direct Media & Controlled TURN Fallback

> **Navigation:** [← Prev: Phase 2](./phase-2-core-relayed-voice-and-clientcore.md) · [Master Decision & Index](../../decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md) · **Phase 3** · [Next: Phase 4 →](./phase-4-multi-user-country-policy-and-cdr.md) · [Ledger (`M03`)](../../status/README.md#m03) · [Postponed Tasks](../../../postponed-tasks.md#edge_hosted_telephony_and_phonelink_companion)

- **Status:** Implemented on Draft PR #80 (`needs_verification` until merged to `main` — automated `-race` tests plus 2026-12-29 live `A.2-a` Windows local-console physical WASAPI `webrtc_direct` call and `A.2-b` embedded `turnrelay` two-layer SSRF probe + `relay_only` `webrtc_turn` encrypted call verified; see [Owner-Assisted Verification Checklist](./owner-assisted-verification-checklist.md#a-live-hosted-vowifi--cellular-voice--anti-runaway-charge-watchdog))
- **Estimated Effort:** 4–8 engineer-weeks
- **Upstream References Verified (2026-12-26):** `pion/webrtc` v4.2.30, `pion/turn` v5.1.5, `coturn`, `webrtc-sdk/android` v150.7871.10

---

## 1. Objective

Add low-latency **P2P-first voice media with automatic server TURN / WSS fallback** across Browser WebUI, Windows Desktop, and Android while preserving:
- Core's sole authority over call setup, billing, and revocation (amended `M03`);
- Windows zero-process WebView2 release-on-close;
- Windows/Linux/macOS fail-closed 4G network isolation;
- Family/delegated account IP privacy (`relay-only` enforcement);
- Anti-runaway-charge disconnect hangup and M55 real-audio preflight verification.

---

## 2. Signaling & Transport Architecture

### 2.1 Dedicated Call-Scoped Signaling (`/v1/signaling/ws`)
- Keep `/v1/mobile/ws` and `/v1/browser/ws` strictly read-only snapshot streams.
- Introduce an authenticated `/v1/signaling/ws` (and `media_signal` envelope on `/v1/agent/ws`) carrying short-lived per-call media grants, SDP Offer/Answer, trickled ICE candidates, and transport-state / preflight evidence reports.
- Core validates every SDP/ICE relay message against the active call lease and strips disallowed candidate types when `media_privacy_policy == "relay_only"`.

### 2.2 Concurrent ICE Direct + Controlled TURN Relay + WSS Fallback
- **Concurrent Gathering:** Gather direct (`host`/`srflx`) and TURN (`relay`) candidates concurrently to avoid serial setup latency.
- **TURN Deployment:** Deploy `coturn` (preferred first production option) or a supervised standalone Go `pion/turn/v5` relay service with:
  - Short-lived HMAC/ephemeral credentials minted per call by Core;
  - Strict allocation limits, call-duration expiry, and per-account bandwidth quotas;
  - UDP + TCP/TLS (e.g. port 443/5349) for UDP-blocked corporate/hotel networks;
  - **`PermissionHandler` private-IP blocklist + explicit `turn.allowed_peer_prefixes` & two-layer single-IP same-call hairpinning:** Relay denies loopback, gateway infrastructure subnets, and unlisted RFC 1918 addresses (`403`) while allowing explicitly configured LAN peer prefixes (`turn.allowed_peer_prefixes`); on single-IP production TURN deployments where both `relay_only` peers allocate on the same relay IP, IP-level `CreatePermission` is permitted only while an active non-revoked same-call peer allocation exists, and `guardedPacketConn.WriteTo`/`ReadFrom` enforce exact per-port same-call peer hairpinning with credit-guarded loopback delivery so non-peer ports on the TURN host remain unreachable (`0` bytes delivered).
- **Fallback Ladder (Zero Carrier Re-Dial):**
  1. Direct WebRTC ICE (`host`/`srflx`) for same-owner trusted devices;
  2. TURN-relayed WebRTC (`relay`) on symmetric NAT / firewall block or `relay_only` privacy policy;
  3. Explicit fallback to Phase 2 Core WSS PCM compatibility path only when WebRTC setup fails prior to/during preflight (never silently downgrading a session whose policy mandates peer-encrypted media, and never issuing a second carrier `INVITE`).

### 2.3 Codec & Sample-Rate Plan
- **Milestone 3A (Low-Risk Interop):** Bridge existing **8 kHz mono S16LE (320 B / 20 ms)** `AudioEndpoint` to WebRTC **Opus** (48 kHz RTP clock per RFC 7587, ~20–32 kbit/s per direction vs 128 kbit/s raw PCM) or baseline **G.711 PCMU/PCMA** (RFC 7874) without altering the hardened carrier VoWiFi engine.
- **Milestone 3B (Optional Wideband Upgrade):** Introduce format-aware `AudioFormat` (`16 kHz / 640 B / 20 ms`) end-to-end when carrier AMR-WB is active, with anti-aliased resampling for 8 kHz peers.

---

## 3. Per-Platform Media Endpoints

| Platform | WebRTC Implementation | Critical Ownership & Lifecycle Guard |
| --- | --- | --- |
| **Browser WebUI** | Native `RTCPeerConnection` behind `useGoCallCoordinator` (`M58`) | Plugs into same lifecycle (`prepare`/`ready`/`mute`/`reconnect`/`close`) as WSS `CallMedia`; tab navigation preserves single call owner. |
| **Windows Desktop** | **Resident native Go `pion/webrtc/v4`** inside `mdd-agent` | **Never** host WebRTC in WebView2; closing the desktop window releases `msedgewebview2.exe=0` without dropping an active call. Headless hosted mode skips WASAPI mic/speaker. |
| **Android** | Prototype Go `pion/webrtc/v4` for headless hosting; compare with native `org.webrtc` for interactive calling | Single audio owner guard: never let `libwebrtc` and `VoiceAudioEngine.java` open Android mic/speaker or claim `AudioFocus` concurrently. |

---

## 4. Non-Negotiable Security, Privacy & Call-Safety Guards

1. **4G Fail-Closed Isolation (`PRIMARY_AGENTS`):** Configure `pion/webrtc/v4` `SettingEngine.SetInterfaceFilter` to exclude isolated 4G WWAN interfaces on Windows, Linux, and macOS, combined with OS socket binding / WFP / netns enforcement so STUN, TURN, DNS, and media packets never leak onto isolated cellular interfaces.
2. **Family / Delegated Account IP Privacy (`RFC 8828`):** When `media_privacy_policy == "relay_only"`, enforce `iceTransportPolicy: "relay"` on **both** calling client and hosting Agent AND filter/reject non-relay ICE candidates inside Core signaling so the hosting device's home/office IP is never disclosed.
3. **M55 Real Audio Preflight Evidence:** A WebRTC `connected` event alone is **not** sufficient. Run a challenge-bound endpoint-to-endpoint preflight audio/data-channel verification proving real capture callbacks, playback callbacks, and played frames before authorizing paid carrier dial wherever hardware allows.
4. **P2P Disconnect Hangup Watchdog & Bounded Recovery (Owner Ruling 1):**
   - Because Core sees no RTP packets during a direct P2P call, the hosting Agent enforces **both** the 15 s renewable Core control lease AND direct RTP/ICE liveness;
   - Brief Wi-Fi ↔ 5G switches attempt bounded **ICE restart** (~8–10 s window) without re-dialing the carrier;
   - If neither ICE restart nor TURN fallback restores media within the bounded grace window (**15 s**), or Core revokes/expires the lease, the host **immediately hangs up the carrier call** and runs bounded `ending_unknown` self-healing reconciliation (max 30–45 s to `Ready`).

---

## 5. Acceptance Gate

- Hosted CI & network-matrix verification covering:
  - Same-LAN direct P2P (zero audio traffic on TURN/Core);
  - Symmetric NAT / CGNAT / UDP-blocked automatic TURN TCP/TLS fallback;
  - `relay-only` privacy test proving zero `host`/`srflx` candidates reach either peer;
  - 4G isolation test proving `SetInterfaceFilter` excludes isolated cellular NICs;
  - Windows WebView2 `WM_CLOSE` mid-call leaving active native Go WebRTC call intact;
  - Caller network kill → 15 s lease/media timeout → confirmed physical carrier hangup & line returned to `Ready` within 45 s;
  - Wi-Fi ↔ cellular handover ICE restart without duplicate `SIP INVITE` or duplicate CDR.
