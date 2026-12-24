# Card Lifecycle, ICCID-Centric Durability, and Cross-Agent Migration — 2026-12-24

Status: durable architecture design note.
Scope: defines the ICCID-centric durable configuration model and the 4-state cross-Agent card
presence model across Core, Agents (Linux / Windows / macOS / Android), and client surfaces
(Home, Dialer, SMS, WebUI). This is an architecture design record, not field acceptance or
deployment evidence. All identifiers in this document are symbolic placeholders.

## 1. Problem Statement and Core Principle

A SIM or eSIM profile is identified by its **ICCID**, not by a physical USB port, modem
equipment slot, PC/SC reader string, or host Agent ID. Operators routinely unplug a reader or
dongle, reboot an Agent host, swap a SIM between a reader and a cellular modem, or move a card
from `Agent A` to `Agent B`.

Binding durable line settings or communication history to an ephemeral physical attachment or
to a single Agent causes three recurring failures:

1. **Configuration loss on detach or migration:** moving a SIM to another slot or Agent forces
   re-entry of proxy/egress routing, IMEI registration identity, VoWiFi overrides, and policy.
2. **Noisy false degradation:** an intentionally unplugged or relocated card is surfaced with
   alarming "Unavailable / Error" alerts across Home, Dialer, and SMS views.
3. **Destructive cleanup pressure:** operators who want to declutter main views after pulling a
   card should not have to permanently purge its line configuration or call/SMS history.

**Principle:** Core owns durable **ICCID-centric configuration and history**; Agents report
ephemeral **live hardware attachment observations** fenced by process and SIM session
generations. Physical presence transitions never erase durable ICCID configuration.

## 2. ICCID-Centric Durable Configuration

Core persists desired configuration and communication records keyed to the line / `<ICCID>`
identity independently of where the card was last seen:

| Durable Domain | Scope Preserved Across Detach / Reboot / Migration |
|---|---|
| **Line identity & metadata** | Line ID, display name, enabled state, `<ICCID>`, IMSI / MCC / MNC, MSISDN, SMSC. |
| **Proxy / egress binding** | Configured country exit / egress profile binding (`egress_country`) and exit routing preferences. |
| **Registration IMEI binding** | Explicit registration IMEI / IMEISV and IMEI-pool card binding associated with the `<ICCID>`. |
| **VoWiFi / IMS / APN overrides** | ePDG address, P-CSCF list, IMS identity (IMPI / IMPU / domain), codec, rekey periods, APN profiles, and VoWiFi runtime intent. |
| **Cellular & modem policy** | Cellular voice/SMS/data policy preferences, stored 4G isolation intent (never auto-enabled), and SIM PIN policy/configuration reference. |
| **History & audit continuity** | Call history, SMS/MMS message history, delivery receipts, eSIM deletion notification archives, and allowance records. |

### Authority Separation

- **Desired state (`linecatalog` + Core stores):** mutated only by explicit operator actions;
  survives Agent disconnects, host reboots, card removal, slot swaps, and cross-Agent moves.
- **Runtime observation (`agentlink` topology + state replay):** ephemeral facts carrying exact
  `(agent_id, process_generation, attachment_id, equipment_id/reader_name, sim_session_generation)`
  identity. Stale observations expire via TTL and never overwrite desired state.
- **Single-owner hardware fencing:** paid operations (cellular dial/answer/SMS, SIM AKA, SIM PIN,
  4G data) still require an exact, unique live match on one online Agent and fail closed on
  missing, stale, or ambiguous identity.

## 3. Four-State Cross-Agent Card Presence Model

Every configured `<ICCID>` projects into exactly one of four cross-Agent presence states:

```text
                +------------------+
                |      Active      |  (uniquely present on Agent X)
                +------------------+
                   ^            |
   re-plugged on   |            | detached / Agent X offline
   same Agent X    |            v
                +------------------+       re-plugged on Agent B (!= Agent A)
                | Offline/Detached | ----------------------------------------+
                +------------------+                                         |
                   |            ^                                            v
   user clicks     |            | (optional unhide                 +------------------+
   "确认移除"       |            |  while still absent)             |     Migrated     |
                   v            |                                  +------------------+
                +------------------+                                  (last seen on A,
                | Confirmed Removed| --- re-plugged on ANY Agent --->  now live on B;
                +------------------+     auto-restores full config     ack/settles to
                                         -> Active (same) or           Active on B)
                                            Migrated (different)
```

### 3.1 `Active`

- **Condition:** `<ICCID>` is uniquely observed as present on one online `Agent X` with a fresh
  topology snapshot and valid `process_generation` + `sim_session_generation`.
- **Runtime behavior:** Core routes SIM AKA, VoWiFi provider admission, cellular voice/SMS/data,
  and SIM PIN operations exclusively to `Agent X` under the current generation fence. Core
  records `last_seen_agent_id = Agent X` and `last_seen_at`.
- **UI presentation:** Shown normally across Home, Dialer, SMS, and WebUI main views with live
  capability badges (VoWiFi / Cellular / 4G) anchored to `Agent X`.

### 3.2 `Migrated`

- **Condition:** `<ICCID>` was previously last observed on `Agent A`, is no longer live on
  `Agent A` (or `Agent A`'s observation is stale/replaced), and is now uniquely observed on a
  different online `Agent B` (`Agent B != Agent A`).
- **Generation fencing:**
  - Any in-flight or queued operation carrying `Agent A`'s `(agent_id, process_generation,
    attachment_id, sim_session_generation)` is rejected fail-closed (`target_replaced` /
    `generation_mismatch`).
  - If both `Agent A` and `Agent B` simultaneously report fresh, live presence for the same
    `<ICCID>`, routing fails closed as `card_identity_ambiguous` until uniqueness is restored;
    it is never promoted to `Migrated` while duplicated.
- **Runtime behavior:** Core immediately re-binds live routing to `Agent B`'s fresh generation
  while preserving 100% of the `<ICCID>` durable configuration (egress binding, registration
  IMEI, VoWiFi overrides, cellular policy, and history).
- **UI presentation:** Fully operational on `Agent B`, displaying a non-blocking migration
  transition badge (e.g., moved from `Agent A` to `Agent B`) so operators have clear provenance
  without needing to reconfigure the line. Once acknowledged or settled, it displays as `Active`
  on `Agent B`.

### 3.3 `Offline / Detached`

- **Condition:** Configured `<ICCID>` is currently absent on all online Agents (card unplugged,
  reader detached, or last-seen Agent offline), and has not been marked `Confirmed Removed`.
- **Runtime behavior:**
  - All durable configuration and history remain intact.
  - Hardware-dependent operations remain closed (`card_not_present`), and VoWiFi/cellular status
    does not trigger spurious snapshot-incomplete errors when VoWiFi intent is disabled or
    uninitialized.
  - Active paid-call safety leases remain owned by the Agent's local durable watchdog until
    terminally cleared.
- **UI presentation:** Displayed calmly as **Offline** (`Offline / Detached`) with last-seen
  Agent/timestamp context rather than an alarming `Unavailable` or error state. Historical SMS
  and call logs remain readable.

### 3.4 `Confirmed Removed`

- **Condition:** While a card is `Offline / Detached` (never while live/active on an Agent),
  the operator explicitly invokes **"确认移除" (Confirm Removal)**.
- **Non-destructive semantics:**
  - Marking a card `Confirmed Removed` is a **lifecycle visibility state**, NOT a destructive
    purge of `<ICCID>` configuration or history. (Permanent purge remains a separate, explicit,
    multi-stage recycle-bin deletion flow.)
  - All ICCID-keyed configuration (egress binding, registration IMEI, VoWiFi overrides, cellular
    policy) and call/SMS history remain preserved in Core storage.
- **UI presentation:**
  - Hidden by default from **Home**, **Dialer**, **SMS**, and **WebUI** main operational views
    so removed cards do not clutter active daily workflows.
  - Accessible via an explicit "Archived / Removed Cards" filter or management drawer if the
    operator wants to inspect history, unhide, or invoke permanent recycle-bin deletion.
- **Automatic restoration on re-insertion:**
  - Plugging the same `<ICCID>` back into **any** online Agent (`Agent A` or `Agent B`)
    automatically clears `Confirmed Removed` and restores the card's full durable working
    configuration and history without manual re-entry.
  - If re-inserted on the previously last-seen Agent, it transitions directly to **`Active`**;
    if re-inserted on a different Agent, it transitions to **`Migrated`** (with generation
    fencing and transition badge) before settling to `Active`.

## 4. Guardrails and Non-Goals

- **No silent auto-enable of paid/isolated features:** restoring a `Confirmed Removed` card
  re-applies stored user intent verbatim; it never flips a stored-off 4G data switch or
  VoWiFi intent to enabled.
- **No silent overwrite from hardware defaults:** Agent modem/reader probes remain read-only
  observations and must not overwrite durable MDD egress, IMEI, APN, or IMS overrides on
  migration.
- **Ambiguity always fails closed:** duplicate live sightings of one `<ICCID>` across two
  Agents never guess a winner.
- **Active-call / maintenance guards preserved:** a card with an active live attachment or
  unconfirmed paid-call/maintenance lease cannot be marked `Confirmed Removed`.
- **Separate from eSIM profile deletion:** physical eSIM profile deletion + retained deletion
  notifications + multiply-confirmed manual replay remains unchanged and independent of card
  presence presentation.
