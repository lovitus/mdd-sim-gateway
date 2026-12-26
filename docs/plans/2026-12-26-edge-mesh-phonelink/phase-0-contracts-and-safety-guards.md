# Phase 0 — Architectural Contracts, Safety Watchdogs & Policy Freeze

> **Navigation:** [Master Decision & Index](../../decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md) · **Phase 0** · [Next: Phase 1 →](./phase-1-hosted-line-directory-and-sms.md) · [Ledger (`M03`)](../../status/README.md#m03) · [Postponed Tasks](../../../postponed-tasks.md#edge_hosted_telephony_and_phonelink_companion)

- **Status:** Design drafted & decisions approved in principle (2026-12-26); ready for final review before Phase 1 coding
- **Estimated Effort:** 3–5 engineer-days
- **Risk Level:** Medium (defines non-negotiable safety invariants for Phases 1–5)

---

## 1. Objective

Freeze the cross-layer ownership contracts, `M03` narrow media policy amendment, pluggable fallback transport boundary, anti-runaway-charge watchdog, and bounded self-healing quarantine rules before writing any Phase 1–5 runtime code.

---

## 2. Frozen Policy & Contract Amendments

### 2.1 Narrow Amendment to `M03`
- **Preserved Invariant:** Browsers, desktop apps, and mobile clients **always** use Core for authentication, business operations, call ownership, signaling, authorization, country-code filtering, SMS storage, and usage accounting. Direct hardware control, eSIM mutation, proxy changes, and unauthenticated Agent access remain strictly prohibited.
- **Approved Narrow Exception:** Once Phase 3 ships, Core may authorize time-limited, call-specific, encrypted WebRTC voice media connections between approved endpoints. `relay-only` enforcement is mandatory by policy for delegated/family/external accounts and available as a fallback for all accounts.
- **Ledger Tracking:** Reflected in `docs/status/acceptance.json` under `M03.currentRequirement` and decision `EDGE_HOSTED_MESH_AND_PHONELINK`.

### 2.2 Four Distinct Operation Identities
All Phase 1–5 protocols and stores must strictly separate four IDs so transport retries never trigger duplicate carrier charges:

| Identifier | Scope & Rule |
| --- | --- |
| `request_id` | One wire-level `agentlink` request/response correlation (`Server.roundTrip()`). **Never** used for paid-action deduplication. |
| `operation_id` | One authorized business action (one dial, one answer, one SMS send). At-most-once automatic carrier dispatch. |
| `call_id` / `message_id` | Durable Core communication identity (a ringing client learning `call_id` does **not** gain hangup authority without an active lease). |
| `media_session_id` | One authorized audio association; ICE restart or TURN/WSS fallback updates media without creating a new `operation_id` or `call_id`. |

### 2.3 Offline Outbound Fail-Fast vs Inbound Store-and-Forward
- **Outbound Paid Operations (Calls & SMS):** If the hosting Agent is offline or its execution generation is stale, Core rejects immediately with a machine-readable `host_offline` / `generation_mismatch` code. No silent background queuing of delayed paid SMS retries.
- **Inbound SMS:** Hosting Agent persists received SMS locally with a durable event ID and retries delivery to Core until `telephony_event_ack` is received (idempotent Store-and-Forward).

---

## 3. Hard Safety & Fallback Invariants (Owner Ruling 1)

### 3.1 Decoupled Pluggable Media Transport & Fallback Ladder
Carrier call state (`SIP` dialog / modem call / Android cellular call) is completely decoupled from the client audio transport behind a single `AudioEndpoint` / `MediaTransport` seam:

```text
Tier 1 (Phase 3, trusted owner devices):  WebRTC ICE Direct (DTLS-SRTP)
              │ (NAT/firewall failure or mid-call drop, bounded ~1-3s switch)
              ▼
Tier 2 (Phase 3, universal / family):     WebRTC TURN Relay (Core-issued short-lived creds)
              │ (TURN unavailable / explicit compatibility mode)
              ▼
Tier 3 (Phase 2 baseline & fallback):     Core Ticketed WSS PCM Relay (existing broker)
```

*Rule:* Degrading or restarting the audio transport **never** issues a second `SIP INVITE`, modem `ATD`, or duplicate CDR entry.

### 3.2 Anti-Runaway-Charge Disconnect Hangup Watchdog
To guarantee that a network drop, browser tab crash, or Core restart **never leaves a chargeable carrier call running indefinitely**:

1. **Short Renewable Host Lease:** Core attaches an explicit `lease_ttl_sec` (default **15 s**, renewed every **5 s** while the caller and Core remain alive) to every remotely owned call on the hosting Agent.
2. **Dual Liveness Gate:** During an active remote call, the hosting Agent independently monitors:
   - Control lease renewals from Core (or signed peer keepalive if Core briefly restarts within a strict bounded grace ceiling — e.g. max 15 s unrenewed);
   - Active RTP / PCM media liveness from the remote peer.
3. **Mandatory Physical Carrier Hangup on Expiry:** If the lease expires OR remote media dies without recovery past the bounded grace window (**10–15 s**), the hosting Agent **must immediately execute physical carrier teardown** (`SIP BYE`/`CANCEL`, modem `AT+CHUP`, or cellular hangup) and perform physical idle readback.
4. **Local-Call Protection:** Calls initiated locally on the hosting device while offline are governed by local user control and are not killed by a Core disconnect; remotely owned calls are always lease-fenced.

### 3.3 Bounded Quarantine / Anti-Stuck Self-Healing (`ending_unknown` Ceiling)
Safety guards must protect money **without** leaving a line permanently bricked after a transient network glitch:

1. **Active Local Reconciliation Loop:** Whenever a call enters `ending_unknown` or a lease expires while teardown confirmation is missing, the hosting Agent does **not** wait passively forever. It immediately enters a bounded local reconciliation loop:
   - Polls authoritative local carrier state (SIP dialog state, `mobilevowifi` status, modem `AT+CLCC`, or Android `TelephonyManager` call state) every **2–5 s**;
   - Re-issues idempotent local teardown (`BYE` / `CANCEL` / local hangup) up to a bounded retry count if the carrier leg is still locally active.
2. **Hard Bounded Ceiling (30–45 s max):**
   - As soon as authoritative local idle is confirmed, the host emits a terminal `telephony_event` (`state=ended`, `reconciled=true`) to Core and **immediately releases the line back to `Ready`**.
   - If local runtime state remains stuck past the hard ceiling (e.g. **45 s**), the host tears down only the affected local call/media session handle (never a process-wide reboot of unrelated lines), records an explicit diagnostic receipt (`termination_reconciled_by_reset`), confirms idle, and restores line availability.
   - Core mirrors this with a bounded server-side stale-lease sweeper keyed to host `ProcessGeneration` so an unreachable/rebooted host cannot leave ghost `busy` locks in UI selectors.

---

## 4. Deliverables & Exit Gate

- [x] Master architecture record written: [2026-12-26-edge-hosted-mesh-and-phonelink.md](../../decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md)
- [x] Per-phase plans created (`phase-0` through `phase-5`) with bidirectional links to `postponed-tasks.md`
- [x] `docs/status/acceptance.json` updated with decision `EDGE_HOSTED_MESH_AND_PHONELINK`, `M03.currentRequirement`, and deferred workstreams (`node tools/repository-check.mjs` green)
- [ ] Owner reviews and signs off any revisions to Phase 0–5 specs before opening the Phase 1 PR.
