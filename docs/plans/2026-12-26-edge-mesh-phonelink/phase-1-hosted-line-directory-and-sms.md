# Phase 1 — HostedLine Directory, Protocol Negotiation & Edge SMS

> **Navigation:** [← Prev: Phase 0](./phase-0-contracts-and-safety-guards.md) · [Master Decision & Index](../../decisions/2026-12-26-edge-hosted-mesh-and-phonelink.md) · **Phase 1** · [Next: Phase 2 →](./phase-2-core-relayed-voice-and-clientcore.md) · [Postponed Tasks](../../../postponed-tasks.md#edge_hosted_telephony_and_phonelink_companion)

- **Status:** Planned (not yet implemented)
- **Estimated Effort:** 2–4 engineer-weeks
- **Rollout Order:** **Windows local VoWiFi host first** (already has `DialWithOutcome`, `localCallLeaseStore`, DPAPI journals), **then Android local VoWiFi host**

---

## 1. Objective

Allow an Agent (Windows or Android) that registers a SIM locally (`LOCAL_OWNED`, `share=false`) to automatically publish its telephony availability (`HostedLine`) to Core when connected, so WebUI and other logged-in clients can see which numbers are hosted by which Agent and **send/receive SMS** through them — while keeping physical reader, local proxy, IMEI, and eSIM profile management 100% exclusive to the hosting Agent.

---

## 2. Exact Design & Code Boundaries

### 2.1 Unified Catalog Extension (Preserving `M02`)
- **Files:** `go-runtime/internal/linecatalog/types.go`, `go-runtime/internal/linecatalog/store.go`
- Introduce an explicit execution discriminator on `Line` (or associated hosted-line record under the same catalog transaction/revision):
  - `CoreManaged` (existing SIM/network/IMS Provider config);
  - `AgentHosted` (durable `line_id`, `card_id`, display name/number, owner principal reference, `management = "host_only"`, without requiring Core-managed IMSI/MCC/MNC/ePDG provisioning fields).
- **Never** reuse Windows' transient `local:<readerName>` string (`desktop_local_vowifi_windows.go`) as a distributed `line_id`; key durable identity on verified `<ICCID>` (digits-only canonical form; reject ambiguous hex until Phase 5 BCD validation).
- **Never** publish a `LOCAL_OWNED` reader as a fake `agentlink.ReaderFact` (prevents `ResolveCardRoute()` AKA hijacking, duplicate IMS registration, and APDU contention).

### 2.2 Additive `agentlink` Protocol Evolution (`hosted-telephony-v1`)
- **Files:** Split `go-runtime/agentlink/types.go` (3,028 LOC) by domain (`protocol.go`, `reader.go`, `modem.go`, `euicc.go`, `hosted_line.go`, `telephony.go`), preserving `DisallowUnknownFields()` and backward compatibility with older Agents via `Hello` capability negotiation (`hosted-telephony-v1`).
- **New Typed Messages (over existing `/v1/agent/ws`):**
  - `hosted_line_report` (Agent → Core) / `hosted_line_ack` (Core → Agent): publishes live hosted lines fenced by `(agent_id, process_generation, runtime_id, runtime_generation, reader_ownership_generation, sim_session_generation, card_id, publication_revision, expiry)`.
  - `telephony_request` (Core → Agent) / `telephony_response` (Agent → Core): Phase 1 enables `SendSMS` and `ObserveStatus` (`Dial`/`Answer`/`Hangup`/`DTMF` activated in Phase 2).
  - `telephony_event` (Agent → Core) / `telephony_event_ack` (Core → Agent): durable inbound SMS and delivery reports with idempotent outbox persistence.
- **Duplicate Live ICCID Fail-Closed Rule:** Update `go-runtime/internal/core/mobile.go` (`readMobileSnapshot()`) and Core hosted-line projection so if two live Agents simultaneously claim the same `<ICCID>`, Core quarantines the duplicate into an explicit `conflict` state instead of silently last-write-winning.

### 2.3 Separating Agent Connectivity from Hardware `share`
- **User-Facing Independent Controls:**
  1. `Connect to Gateway` (consume shared communications);
  2. `Share local telephone lines` (`publish_local_lines`, opt-in / explicit during setup; existing local-only installations preserve stored intent);
  3. `Share reader hardware` (existing `share` switch for Core-managed APDU/VoWiFi).
- **Windows:** Reuse the existing Session-0 `MDDAgent` service `/v1/agent/ws` connection; interactive `MDD Agent.exe` / local VoWiFi manager publishes hosted-line facts to the service over the existing scoped local named pipe (never exposing Agent tokens to WebView2 and never opening a duplicate `AgentID` socket).
- **Android:** Refactor `AgentService.java` (`L327–337`, `L1109–1270`) so an enrolled Agent credential maintains `/v1/agent/ws` whenever `publish_local_lines` OR `share` is enabled, keeping `Topology.Readers` empty when `share=false`.
- **Android `native-core` Typed Outcomes:** Upgrade `android-agent/native-core/runtime.go` and `cgo_exports.go` to expose `mobilevowifi`'s full `DialWithOutcome()` and `SMSSendOutcome` (`PartsSubmitted`, `PartsTotal`, `PartialFailure`, `PossiblyDispatched`, `DeliveryState`) instead of flattening errors into generic `jsonErr`.

### 2.4 Minimal Forward-Compatible Authorization & Deduplication Hooks
- Reserve `principal_id` and `grant_id` fields in `telephony_request` and `providermessages` records (populated with the owner principal today so Phase 4 requires zero schema breaks).
- Preserve local event identity when locally received SMS syncs to Core and echoes back in `/v1/mobile/ws` snapshots so the hosting device suppresses duplicate notifications/rows.

### 2.5 UI Projection (WebUI, Windows `/desktop`, Android)
- Display `HostedLine` entries in existing `RichSelect`, Home, and Messages selectors with a subtle host badge (e.g. `Hosted · <HostLabel>`) and `management: host_only` (zero reader reset, proxy edit, IMEI edit, or eSIM mutation controls shown or accepted remotely).

---

## 3. Safety & Failure Counterexamples (Required Red → Green Tests)

1. **Strict Remote Hardware Denial:** Remote Core/WebUI caller attempts AKA, eSIM read/delete, proxy edit, or reader reset against a `HostedLine` → rejected at both Core API and Agent (`403`/`409`), zero APDU sent.
2. **Duplicate ICCID Conflict:** Two Agents report the same `<ICCID>` simultaneously → Core marks `conflict`, blocks dispatch, never silently routes to last-writer.
3. **Stale `ProcessGeneration` / `RuntimeGeneration`:** Host restarts or swaps SIM mid-flight → Core rejects stale SMS dispatch and ignores delayed `hosted_line_report` from prior generation.
4. **Lost SMS Response & Partial Multipart:** `telephony_response` dropped after carrier submission → Core persists `delivery_unknown` / per-part receipt under the original `operation_id`, never auto-resends.
5. **Host Offline Fail-Fast:** Hosting Agent disconnects → Core withdraws actionable SMS readiness within expiry window (retaining history); outbound SMS immediately returns `host_offline`.
6. **Inbound SMS Echo Dedupe:** Host receives SMS locally, persists to outbox, receives Core ACK, and receives Core snapshot echo → single row in Core history, single notification per channel.

---

## 4. Acceptance Gate

- GitHub Hosted CI (`go-runtime.yml`, `android-agent.yml`, `review-regressions.yml`, `review-liveness.yml`) 100% green including pre-fix behavioral Red → Green proofs for the 6 counterexamples above.
- **Scoped Non-Paid & Authorized Smoke Workflow:** Windows host owns local USB SIM (`share=false`, zero shared reader on Core) → WebUI & Android see `HostedLine` (`management=host_only`) → inbound SMS appears once across authorized clients → host disconnects → history retained & outbound blocked immediately. (Paid outbound SMS verification requires separate owner authorization.)
