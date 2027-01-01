# Phase 4 — Multi-User Family Grants, Country Policy & Append-Only CDR Ledger

> **Navigation:** [← Prev: Phase 3](./phase-3-webrtc-p2p-and-turn-fallback.md) · [Master Decision & Index](../../decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md) · **Phase 4** · [Next: Phase 5 →](./phase-5-phonelink-companion.md) · [Postponed Tasks](../../../postponed-tasks.md#edge_hosted_telephony_and_phonelink_companion)

- **Status:** Implemented on Draft PR #80 (`needs_verification` until merged to `main` — automated `-race` & Playwright E2E plus 2026-12-26/29 live `C.1` multi-user `member` isolation and `C.2` `events.db` write-suppression / rolling retention / atomic compaction + live `POST /v1/system/backups` verified; see [Owner-Assisted Verification Checklist](./owner-assisted-verification-checklist.md#c-multi-user-family-grants-controlled-turn--backup-field-smoke))
- **Estimated Effort:** 4–8 engineer-weeks (core multi-user ACL, country policy, and usage ledger; full commercial invoicing/payments remain out of initial scope)

---

## 1. Objective

Evolve MDD from single-administrator usage to safe **multi-user & family number sharing** (e.g., sharing one specific number with a family member) with fine-grained permissions, canonical outbound destination country restrictions, and an auditable usage/billing ledger — without exposing admin hardware controls, unrelated SMS/OTPs, or hosting-device IPs.

---

## 2. Account, Principal & Per-Line Grant Model

Today `go-runtime/adminauth/manager.go` authenticates one administrator username and assigns a random per-login session `Subject`. Phase 4 introduces durable identities separate from ephemeral login sessions:

```text
Account (owner / family group / future tenant)
  └── Principal (stable user ID, role: owner | member, credentials)
        └── LineGrant (scoped to specific line_id / card_id)
              ├── view_availability         (see ready/offline/busy only; opaque host label)
              ├── dial_outbound             (place calls)
              ├── receive_incoming_ring     (see incoming rings)
              ├── answer_incoming           (claim incoming call)
              ├── send_sms                  (send outbound SMS)
              ├── read_received_sms         (INDEPENDENT from send_sms — protects OTPs!)
              ├── view_history              (own records vs line records)
              ├── media_privacy_policy      (direct_allowed | relay_only [default for members])
              ├── destination_policy        (allowed/denied countries, short/premium-rate rules)
              └── usage_quota               (monthly minutes / SMS / credit cap)
```

### Hard Permission Boundaries
- `member` principals **never** receive hardware, reader, USB topology, local proxy, IMEI, eSIM, Agent enrollment, or system-update permissions (enforced server-side on every endpoint, not just hidden in UI).
- **`send_sms` and `read_received_sms` are strictly independent:** granting a family member calling/texting access on a shared line never silently exposes incoming banking or login verification OTPs unless explicitly enabled.
- **Immediate Revocation:** Revoking a `LineGrant` immediately invalidates cached snapshots, rejects new calls/SMS, invalidates TURN/media tokens, and applies configurable active-call termination.

---

## 3. Fixing Snapshot Cache & Pagination Isolation (`core/mobile.go`, `server.go`)

Current `mobileSnapshot()` (`core/mobile.go:55-100`) caches one shared `mobileData` value for 1 s and runs `messages.List("", 50)` globally before returning. Before multi-user accounts launch:

1. **Split Global Facts from Authorized Views:** Cache non-sensitive internal line readiness globally, but project client-visible snapshots per `(principal_id, grant_revision)`.
2. **Filter Before Pagination & Digest:** Query/filter messages and call history against the principal's authorized `line_id` set **before** applying `LIMIT 50` (preventing inbox starvation when another account has 50 newer messages) and compute WebSocket suppression digests only on the authorized view.
3. **Minimal Member Snapshot:** `buildBrowserSnapshot()` must return a stripped communication-only view for `member` principals — omitting admin Agent inventory, host IPs, reader topology, and ungranted lines.
4. **Notification Channel Isolation:** Never forward SMS bodies from a line into notification channels (Telegram/Email/Bark) lacking authorization for that line/principal.

---

## 4. Destination Country & Special-Number Policy

Evaluate every outbound call and SMS destination at Core admission **before** dispatching to any Provider or hosting Agent:

1. **Canonical Normalization:** Require explicit dialing format (preserving Android `CallPlan.dialTarget()` explicit-prefix rules; never silently guessing a country) and parse with authoritative numbering metadata (`libphonenumber` / ITU-T E.164).
2. **Explicit Handling of Edge Number Classes:**
   - Shared country calling codes (e.g. `+1` US/Canada/Caribbean NANP territories distinguished by NPA, not just `+1`);
   - `00` international prefixes normalized to `+E.164`;
   - Premium-rate numbers, short codes, international service numbers, call-forwarding / MMI service codes (`*21*`, `#31#`, etc.), and emergency numbers;
   - Ambiguous or malformed dial strings → fail closed (`destination_rejected`).
3. **Distinguish Destination Country vs Registration Egress Country:** Local proxy egress country (`egress_country`) controls VoWiFi network routing; outbound destination policy is an independent authorization gate.

---

## 5. Append-Only Usage Ledger (CDR) & Billing Foundation

Neither `internal/callhistory` (user-deletable UI log) nor `internal/allowance` (carrier-replied balance scraper) may serve as a financial ledger.

- **New Core Append-Only Store (`internal/usageledger`):**
  - Immutable records created at Core admission keyed by unique `operation_id` (client retries reuse `operation_id`, never double-billing);
  - Fields: `account_id`, `principal_id`, `grant_id`, `line_id`, `host_agent_id`, `host_process_generation`, `provider_kind`, `operation_id`, `carrier_call_or_msg_id`, `requested_dest`, `normalized_e164`, `dest_country`, `tariff_version`, `media_path` (`p2p | turn_relay | core_wss`), `admitted_at`, `answered_at`, `ended_at`, `billable_sec_or_parts`, `terminal_state`, `uncertainty_reason`, `reservation_state`;
  - **Settlement Rule:** Derive billable duration strictly from authoritative SIP/carrier answer and hangup timestamps (and per-part SMS outcomes) — **never** from RTP packet counts. Reserve quota before dispatch, settle on terminal confirmation, reconcile uncertain outcomes conservatively.
- **Explicit Trust Boundary:** Core can strictly enforce accounting and quotas on all operations routed through Core. Offline local calls placed directly on a customer-owned Agent while disconnected cannot be cryptographically prevented by Core alone; future strict commercial tenants would require managed hosts or online-only operating mode.
- **Operational Storage & Backup Hygiene (`C.2`):** Core `events.db` suppresses duplicate steady-state `vowifi_runtime` heartbeat appends while refreshing live runtime metadata, enforces rolling retention for high-churn operational logs (preserving critical audit, availability, metadata, binding, and checkpoint buckets), and performs hysteresis-guarded atomic bbolt compaction so live `POST /v1/system/backups` exports `events.db`, `usage-ledger.db`, and redacted `access-control.json` (zero password hashes) cleanly within the archive cap.
- **Deferred Scope:** Commercial payment gateways, invoicing, and tax reporting remain outside Phase 4.

---

## 6. Acceptance Gate

- Behavioral Red → Green Hosted CI tests covering:
  - Cross-account isolation (member A cannot see member B's lines, messages, or admin hardware/eSIM endpoints);
  - Pagination anti-starvation (51 new messages on admin line do not hide member A's older authorized messages);
  - `send_sms` without `read_received_sms` blocks inbound OTP reads;
  - Country policy accurately separates `+1` NANP regions, blocks premium/short/MMI codes, and fails closed on ambiguous numbers;
  - Grant revocation invalidates active snapshot stream and blocks subsequent dial/SMS immediately;
  - Duplicate client retries with same `operation_id` produce exactly one CDR record and one quota reservation.
