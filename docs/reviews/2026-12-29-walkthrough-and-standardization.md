# M4 System Walkthrough & Standardization Report (`R1–R5`)

**Date**: 2026-12-29
**Branch**: `feat/edge-hosted-mesh-and-phonelink`
**Scope**: Conservative, anti-regression walkthrough and targeted improvements across Windows Desktop WebView2 UI (`webui/src/mdd/desktop/`), Core WebUI (`webui/src/mdd/views/`), Android Agent (`android-agent/app/`), and Android PhoneLink Companion (`android-agent/phonelink-companion/`).

---

## 1. Executive Summary & Scope Constraints

This walkthrough aligns user-facing clarity, dial safety, line-selection consistency, technical-detail disclosure, and Android cellular uplink diagnostics across all three client surfaces without altering existing wire contracts or breaking validated call/SMS paths.

### Non-Negotiable Anti-Regression Invariants Preserved
- **Core Product Contracts**: Preserved `ESIM_FINAL` physical eSIM deletion + retained notifications + multiply-confirmed manual replay, `host_only` capability fencing, SIM-swap / ICCID identity checks, and single-owner call/SMS leases across Windows Desktop, Core WebUI, and Android.
- **Public API & Test Hooks**:
  - Kept `webui/src/mdd/views/Softphone.jsx` exporting `normalizeDialTarget` with existing `!normalizeDialTarget(num)` semantics (`webui/tests/mddCallView.mjs`).
  - Left `webui/src/goCallMedia.js`'s throwing `normalizeDialTarget(value)` API untouched for existing WebRTC/Go media callers.
  - Preserved all Android `R.id.*` resource IDs, `LineStatusView` test hooks, `PhoneLinkCompanionController` / `CompanionVoiceController` fail-closed leases, and `AgentService` foreground-service invariants.
  - Preserved 100% module reachability from `src/main.jsx` (`webui/scripts/source-graph.mjs`: `86/86` modules reachable).
- **Working Hardware Protection & Fail-Closed Telephony**:
  - Already-working primary Android hardware (`primary-renoir-a13`, MIUI Android 13) continues taking Strategy 1 (`incall_music_stereo_media`) immediately with zero behavioral change.
  - Downlink never falls back to `AudioSource.MIC` or `VOICE_CALL`; startup inspection in `MODE_NORMAL` never calls `AudioTrack.play()` or mutates `AudioManager.setParameters`; unverified ROMs fail closed to SMS-only (`sms_ready=true, voice_ready=false, blocking_reason="incall_music_unavailable"`).
- **Non-Invasive & Privacy Hygiene**:
  - Zero live paid calls, zero paid SMS, zero live SIM/eSIM mutations, and zero unredacted LAN IPs, MSISDNs, ICCIDs, EIDs, PINs, or local workstation paths in repository artifacts.

---

## 2. R1–R3 System Walkthrough Inventory

### 2.1 Shared Interaction & Normalization Upgrades
- **Cross-Country Dial Detection (`webui/src/simCountry.js`, `android-agent/.../ui/common/CountryDialHelper.java`)**:
  - Resolves SIM home country strictly in order `msisdn -> mcc/mcc_mnc -> card_id/iccid` (longest ITU-T E.118 prefix match first). Never uses `egress_country` (proxy exit node).
  - Normalizes ISO-3166-1 alpha-2 lowercase (`uk` -> `gb`) and preserves valid two-letter codes such as `'na'` (Namibia) while rejecting `'n/a'` and malformed values; fails open (`''` / no false alert) when SIM identity is absent.
  - Normalizes `00<digits>` -> `+<digits>` *before* checking `2–6` digit short-code rules (so invalid `0044` is rejected rather than misclassified as a 4-digit short code); single-leading-`0` domestic trunk numbers and `2–6` digit short codes return `null` (fail open / bypass warning).
  - Enforces full 25-territory NANP (`+1`) parity (`NANP_CANADA_NPAS` and `NANP_TERRITORY_NPAS` aligned across `simCountry.js` and `CountryDialHelper.java`) plus `+7` (`ru`/`kz`) zone equivalence so intra-zone dialing never raises false cross-country warnings.
- **Portal / Anchored `ℹ️` Technical Popovers (`webui/src/mdd/views/InfoPopover.jsx`, `android-agent/.../ui/common/InfoPopoverHelper.java`)**:
  - **WebUI (`InfoPopover.jsx` + `webui/src/mdd/index.css`)**: Renders via `ReactDOM.createPortal(..., document.body)` with `position: fixed`, top/bottom flip, and viewport clamping so `.dt-shell`, `.dt-main`, `.dt-convo-pane`, `.dt-chat-pane`, `.dt-table-wrap`, and `.dt-call-list` never clip popovers. Supports single-open coordination, mouse hover (`150ms` grace timer), click pin/toggle (clicking while hover-open pins instead of closing), hybrid touch-mouse transitions (`onPointerEnter` / `onPointerLeave` tracking `pointerType`), `Escape` with focus return to trigger `<button>`, outside `pointerdown`, and targeted scroll dismissal (only closing on `document`/`window` or ancestor scroll containers of the trigger, ignoring unrelated sibling scrolls and scrolling inside the panel) with full ARIA (`aria-expanded`, `aria-controls`, `aria-haspopup="dialog"`).
  - **Android (`InfoPopoverHelper.java` + `res/drawable/ic_mdd_info.xml`)**: Reusable `ℹ️` trigger (`createButton` + `showPopover`) opening a themed `PopupWindow` anchored to the trigger (falling back to `AlertDialog` if detached), holding selectable monospace specs (`lineSpecs(...)` / custom supplier).

### 2.2 Concrete Before / After Walkthrough Table

| Surface | Area & File(s) | Before (Observed Defect / Clutter) | After (Implemented Change) |
|---|---|---|---|
| **Windows Desktop** | **Dialer, Confirm & Active Call (R1, R2)**<br>`DesktopCalls.jsx`, `desktopBridge.js`, `simCountry.js` | Dialer `lineOptions` showed raw `Hosted · Android · <shortHex>` / `Core · <agent_label>`; dial input submitted raw without `00->+` normalization; `dialogs.confirm` leaked `Hosted · Android · <shortHex>`; active call card printed raw `acInfo.detailLabel`. | Uses unified `buildDesktopLineOptions(lines, { mode: 'dial' })` and `formatDesktopReadableLineSummary` (`线路名称 · 本方号码 · 运营商 · 通道类型`) across dialer, confirm dialog, and active call card; normalizes dial target (`normalizeDesktopDialTarget`) with inline `data-banner="desktop-dial-error"` feedback; moves `line_id`, `ICCID`, `host_agent_id`, `execution_mode`, `proxy_label`, `mcc_mnc`, and `imei` into `InfoPopover`. |
| **Windows Desktop** | **Call History Timestamp Wrap (R1)**<br>`DesktopCalls.jsx`, `desktop.css` | Long line descriptions caused right-side timestamps to wrap mid-string (e.g., `昨天` / `23:25:08`). | Added `.dt-call-meta-row` flex container with `min-width: 0; overflow: hidden; text-overflow: ellipsis` on `.dt-call-line-label` and `white-space: nowrap; flex-shrink: 0; font-variant-numeric: tabular-nums` on `.dt-call-time`. |
| **Windows Desktop** | **Cross-Country Dial Alert (R1)**<br>`DesktopCalls.jsx`, `simCountry.js` | Dialing a foreign country target (e.g. `+44...` from a `+86` line) showed no inline or confirm warning. | Added live inline warning banner (`data-banner="desktop-cross-country-dial"`) and prominent `⚠️【跨国呼叫提示】` block inside `dialogs.confirm(...)`; user confirmation proceeds normally. |
| **Windows Desktop** | **Messages Filter `RichSelect`, Empty-Filter Guard & Thread Header (R2, R3)**<br>`DesktopMessages.jsx`, `RichSelect.jsx`, `desktopBridge.js`, `desktop.css` | Filter used native `<select>` (`全部本方线路 (N 个会话)`); duplicated line-option builder; `.dt-convo-pane` (`overflow: hidden`) would clip `.u-rs-popover`; thread header leaked `Hosted · Android · <shortHex>` + truncated `ICCID`; empty filter results left right pane ambiguous. | Replaced `<select>` with `<RichSelect compact portal>` backed by `buildDesktopLineOptions(lines, { mode: 'filter', conversations })`, placing `"全部线路"` (`value=""`) at the top when `convoLineFilterOptions.length > 1` and keeping offline/historical lines selectable (`disabled: false`); compose selector uses `mode: 'compose'` enforcing `smsReady`. Added `createPortal(..., document.body)` + `.dt-convo-pane .u-rs-popover` sizing, `data-banner="desktop-empty-filter"` with `"清空筛选"` action preserving unsent compose drafts, and moved host/ICCID details in thread header into `InfoPopover`. |
| **Windows Desktop** | **eSIM Reader Mismatch Guard & Clutter Cleanup (R2)**<br>`DesktopEsim.jsx` | Switching selected reader without refreshing left stale loaded inventory active against mutating actions; card rows exposed `(${item.agent_id})`, full `EID`, `usb_port_path` badges, and `已迁移自 ${item.previous_agent_id}` inline. | Added `localReaderMismatch` check comparing `activeSelectedReader` vs `loadedLocalReader` (`data-banner="esim-reader-mismatch"`), locking LPA download, enable/disable, nickname, physical delete (`ESIM_FINAL`), and manual notification replay until refreshed; moved full `EID`, `agent_id`, `usb_port_path`, `previous_agent_id`, and reader mismatch details into `InfoPopover`. |
| **Windows Desktop** | **Overview, Readers, Fleet, Proxy Pool & Shell (R2)**<br>`DesktopOverview.jsx`, `DesktopReaders.jsx`, `DesktopFleet.jsx`, `DesktopProxyPool.jsx`, `DesktopApp.jsx` | Tables/cards exposed raw `ICCID` columns, `host_agent_id`, `host_only` jargon subtitles, `usb_port_path`, `SN ✓`, `IMSI`, `IMEI`, `LUID`, raw proxy `p.id`, and `Agent <id>` shell header. | Trimmed primary views to readable names/numbers/exit labels; placed `ICCID`, `IMSI`, `IMEI`, `LUID`, `usb_port_path`, `agent_id`, `proxy_id`, `host_only` boundary notes, `local_version`, and `call_id` inside `InfoPopover` triggers across all five components. |
| **Core WebUI** | **Softphone Cross-Country Alert & Technical Popover (R1, R2)**<br>`Softphone.jsx`, `simCountry.js`, `i18n.jsx` | No cross-country warning; status bar/reason exposed `Hosted · <hostLabel>`. | Added inline `data-banner="cross-country-dial"`; **merged** `cellular` + cross-country confirmations into a **single** `dialogs.confirm(...)` modal (preserving zero-confirm same-country `vowifi` and `!normalizeDialTarget(num)`); added `InfoPopover` (`Line ID`, `ICCID`, `VoWiFi backend`, `Host/Execution`, `Media privacy policy`). |
| **Core WebUI** | **Messages & Overview / Devices Clutter (R2)**<br>`Messages.jsx`, `DeviceControlViews.jsx` | `Messages.jsx` header appended `Hosted · <hostLabel>`; `UnifiedOverview` repeated `Hosted · <hostDisplay>` badges + inline `ICCID` + `Host-only` row + `usb_port_path` + `SN ✓`; `DevicesPage` sidebar & header concatenated `deviceType · stablePath · agent_id · ICCID · SN ✓`. | Replaced raw inline metadata with `InfoPopover` triggers on message thread headers, `UnifiedOverview` line/host_only/device cards, and `DevicesPage` headings while preserving `data-line-id`, `data-management="host_only"`, and all operational controls. |
| **Android Agent** | **Dialer, Call Surface, Synthetic-ID Guard & Cross-Country Alert (R1, R2)**<br>`CallsFragment.java`, `CallSurfaceController.java`, `UiLabels.java`, `CountryDialHelper.java` | Confirm dialogs and incoming/active banners used `UiLabels.line(...)` containing `Hosted · <host>` and `ICCID`; fallback names could surface raw `hosted-*`, `local:*`, `/dev/*`, ICCID, VID:PID, or UUID tokens; no cross-country dial notice. | Added `UiLabels.readableLineName` / `readableLineSummary` rejecting synthetic IDs (`isSyntheticLabel`) for confirm dialogs, active call identity, and incoming cards; added live `crossCountryBanner` + confirm warning via `CountryDialHelper`; attached `InfoPopoverHelper` buttons to active remote card, local VoWiFi card, dial input row, and incoming cards. |
| **Android Agent** | **Home, Messages, Readers & Settings Clutter (R2)**<br>`HomeFragment.java`, `MessagesFragment.java`, `ReadersFragment.java`, `SettingsFragment.java`, `LineStatusView.java`, `strings.xml`, `values-zh/strings.xml` | `LineStatusView` / `HomeFragment` / `MessagesFragment` / `ReadersFragment` surfaced truncated ICCIDs, `hostedBadgeLabel`, raw USB `readerKey`, and `ATR` inline; `SettingsFragment` printed raw `incall_music_unavailable` tokens. | `LineStatusView` uses generic `hosted_line_badge_generic` and hides `ICCID` unless number is missing or line is migrated; `HomeFragment`, `MessagesFragment`, and `ReadersFragment` move USB path, ATR, ICCID, IMSI, MCC-MNC, local IP, and host IDs into `InfoPopoverHelper` popovers; `SettingsFragment` shows human-readable PhoneLink summaries, active `voice_strategy`, and full `voice_strategy_probes` inside the PhoneLink `InfoPopover` (and tracks them in `currentDepsKey()`). |

---

## 3. R4 `171` MVNO SIMs Voice Limitation Root-Cause & Multi-Strategy Design

### 3.1 Root-Cause Diagnosis & Anonymized Device / ROM Evidence
Read-only isolated ADB diagnostics (`-P <dedicated> --one-device`) established that the inability of the two `171` MVNO SIMs on the secondary dual-SIM Android host (`secondary-polaris-a11`) to provide cellular voice uplink is **not** a carrier/MVNO restriction, nor a defect in `Primary` working devices:

1. **Carrier Registration Is Healthy**: `dumpsys telephony.registry` on `secondary-polaris-a11` (LineageOS 18.1, Android 11 / SDK 30, hosting both `171` MVNO SIMs) reports both slots `IN_SERVICE` for `[VOICE, SMS]` on LTE.
2. **Primary Working Baseline (`primary-renoir-a13`, MIUI V140, Android 13 / SDK 33)**:
   - `/vendor/etc/audio_policy_configuration.xml` declares `<mixPort name="incall_music_uplink" role="source" flags="AUDIO_OUTPUT_FLAG_INCALL_MUSIC" channelMasks="AUDIO_CHANNEL_OUT_STEREO"/>` and `<route type="mix" sink="Telephony Tx" sources="voice_tx,incall_music_uplink"/>`.
   - `AudioTrack(USAGE_MEDIA, CHANNEL_OUT_STEREO, preferredDevice=TYPE_TELEPHONY)` maps cleanly to `AUDIO_OUTPUT_FLAG_INCALL_MUSIC` (`0x80000000`) -> `AUDIO_DEVICE_OUT_TELEPHONY_TX`.
3. **Secondary Dual-SIM Device (`secondary-polaris-a11` & identically verified on `secondary-polaris-a15`, LineageOS 22.2 / SDK 35)**:
   - `/vendor/etc/audio_policy_configuration.xml` declares:
     - `<mixPort name="incall_music" role="source" flags="AUDIO_OUTPUT_FLAG_DIRECT|AUDIO_OUTPUT_FLAG_INCALL_MUSIC"/>` with `channelMasks="AUDIO_CHANNEL_OUT_MONO"` only.
     - `<route type="mix" sink="Telephony Tx" sources="voice_tx"/>` — **`incall_music` is omitted from the `Telephony Tx` sink route** (while `dumpsys media.audio_policy` routes `incall_music` to `Speaker`).
   - **Dual Root Cause**:
     1. **Missing `Telephony Tx` XML Route**: Because `Sink: Telephony Tx` lists only `voice_tx` (omitting `incall_music`), Android's AudioPolicyManager cannot route `AUDIO_OUTPUT_FLAG_INCALL_MUSIC` into `AUDIO_DEVICE_OUT_TELEPHONY_TX`.
     2. **Mono/Direct MixPort & Single-Break Enumeration**: Even on custom ROMs that *do* route `incall_music` to `Telephony Tx`, `mixPort` often mandates `AUDIO_CHANNEL_OUT_MONO` + `AUDIO_OUTPUT_FLAG_DIRECT`, whereas `CompanionCallAudio` previously hardcoded `CHANNEL_OUT_STEREO`, fixed `6400`-byte stereo buffers, and broke on the first `TYPE_TELEPHONY` device.

### 3.2 Ordered Safe Uplink Compatibility Design (`UplinkAudioStrategy`)
Implemented in `android-agent/phonelink-companion/src/main/java/com/lovitus/mddagent/phonelink/UplinkAudioStrategy.java` and wired through `PrivilegedBridge.java`, `CompanionCallAudio.java`, `AudioPolicyRoute.java`, `CompanionStateMachine.java`, and `PhoneLinkCompanionController.java`:

| Order | Strategy ID | Target ROM Profile | Passive Startup Inspection (`MODE_NORMAL`) | Live Call Setup (`MODE_IN_CALL`) & Fail-Closed Gate |
|---|---|---|---|---|
| **1 (Baseline)** | `incall_music_stereo_media` | Stock MIUI/HyperOS/AOSP declaring stereo `incall_music*` routed to `Telephony Tx` (`primary-renoir-a13`) | `inspectPolicy(dump, xml)` strips XML comments and confirms `Sink: Telephony Tx` lists `incall_music*` without mono-only constraint. Stops immediately (`1` probe, `status="ready"`), preserving **exact** baseline behavior. | `USAGE_MEDIA`, `CONTENT_TYPE_MUSIC`, `CHANNEL_OUT_STEREO`, `6400`-B buffer (`short[3200]` prefill, `short[640]` writes), verified via `AudioPolicyRoute.supportsStrategy` (`active && telephony && incallMusic`). |
| **2** | `incall_music_mono_direct` | ROMs declaring `incall_music*` in `Sink: Telephony Tx` with `AUDIO_CHANNEL_OUT_MONO` (and optional `AUDIO_OUTPUT_FLAG_DIRECT`) | Read-only XML / `dumpsys media.audio_policy` inspection detects `Telephony Tx` `incall_music*` route with mono-only `channelMasks`. Zero `AudioTrack.play()` in `MODE_NORMAL`. | `USAGE_MEDIA`, `CONTENT_TYPE_MUSIC`, `CHANNEL_OUT_MONO`, `computeMonoBufferBytes(AudioTrack.getMinBufferSize(...))` aligned to `640`-B (`20 ms`) frames (`short[320]` writes; explicitly throws `IllegalArgumentException` if HAL `minBufferSize <= 0` or `> 32000`), verified via `TYPE_TELEPHONY` + `AudioPolicyRoute` (`active && telephony && (incallMusic || direct)`). |
| **3** | `voice_tx_communication` | ROMs where `Telephony Tx` lists `voice_tx` (`polaris`) and HAL routes `USAGE_VOICE_COMMUNICATION` to `TELEPHONY_TX` during an already-authorized call | **Strictly passive at startup**: never constructs or plays `USAGE_VOICE_COMMUNICATION` and never writes `AudioManager.setParameters` in `MODE_NORMAL`. Records `status="requires_in_call_verification"` and keeps `uplinkReady=false` at startup. | Attempted **only** as a `MODE_IN_CALL`-gated fallback during an already-authorized call (`UplinkAudioStrategy.buildInCallAttemptOrder` inside `CompanionCallAudio.playbackLoop()`): `USAGE_VOICE_COMMUNICATION`, `CONTENT_TYPE_SPEECH`, `CHANNEL_OUT_MONO`, `computeMonoBufferBytes` (`short[320]` writes), `setPreferredEndpoint(TYPE_TELEPHONY)`. Accepted **only** when `routedDeviceType() == TYPE_TELEPHONY`, `routedDeviceId() == expectedEp.id`, AND `AudioPolicyRoute` confirms exclusive `AUDIO_DEVICE_OUT_TELEPHONY_TX` routing (`Speaker`/`Earpiece` rejected). **Note**: Physical bidirectional speech on `secondary-polaris` remains unverified (no unauthorized paid calls placed). |

### 3.3 Hardened Audio Guardrails (`B1/B2/H2/H3/H4`), Telemetry & Safe Fallback
- **Passive `MODE_NORMAL` Zero-Playback Guarantee (`H2`)**: `CompanionCallAudio.start()` sets `track = null` and defers all `AudioTrack` construction/`play()` strictly until `MODE_IN_CALL` inside `playbackLoop()`. Leaving `MODE_IN_CALL` immediately stops/releases any live track, clears `uplinkQueue`, and resets `uplinkVerified`/`routed`.
- **Strict `AudioPolicyRoute` & Policy Parsing (`B2`)**:
  - `AudioPolicyRoute.hasExclusiveTelephonyDevice` inspects only `Devices` / `Device` / `Selected Device` header lines and rejects any output containing `Speaker`, `Earpiece`, `Wired`, `Bluetooth`, `USB`, `HDMI`, `Line`, or `Aux` (`NON_TELEPHONY_OUTPUT_PATTERN`) so mixed/speaker routes can never spoof `Telephony Tx`.
  - `UplinkAudioStrategy.inspectPolicy` strips XML comments, enforces bounded `dumpsys` section stoppers (`Outputs`, `Output profiles`, `MixPorts`, `Devices`, `Audio Patches`) to prevent cross-section bleed, and requires positive `Telephony Tx` route confirmation (never inferring uplink readiness from `Speaker` routes or orphaned flags).
- **Terminal Mid-Call Route-Loss Teardown (`B1`)**: If a verified call loses `TYPE_TELEPHONY` or `expectedEp.id` mid-call, or exhausts all candidate devices/strategies, `failUplinkClosed` mutes and clears the queue, emits `onStrategyVerified(...)` + `onUplinkUnavailable("incall_music_unavailable")`, calls `stop()`, and triggers terminal call teardown via `onFatalError("uplink_playback_failed")`.
- **Dual-SIM `TYPE_TELEPHONY` Device-ID Verification & Redacted Telemetry (`H4`)**: `UplinkAudioStrategy.enumerateTelephonyOutputs(am)` collects all `AudioDeviceInfo.TYPE_TELEPHONY` outputs (`summarizeTelephonyDevices` logs device IDs while redacting raw hardware addresses to `hasAddress=true`); `playbackLoop()` verifies `routedDeviceId() == expectedEp.id` and rotates across enumerated outputs and `buildInCallAttemptOrder(initialStrategy)` (`fallbackVerifyTimeoutMs = 2000ms` when candidates remain; `defaultVerifyTimeoutMs = 5000ms` on the final candidate) before failing closed.
- **Atomic Event Reconciliation (`H3`)**: `PhoneLinkCompanionController.applyAudioCapabilityChangedEvent(ev)` atomically reconciles `downlinkReady`, `uplinkReady`, `voiceStrategy`, `voiceStrategyProbes`, `blockingReason`, `State.VOICE_READY -> State.SMS_READY / State.TELEPHONY_PROBED`, and per-line `voiceReady=false` on `activeLines` (preserving `slotEsimBusy` reasons).
- **Explicit Safe Fallback on `secondary-polaris`**: Passive startup probing on `secondary-polaris-a11` / `secondary-polaris-a15` omits `incall_music` from `Telephony Tx`, therefore remaining **fail-closed SMS-only** (`sms_ready=true, voice_ready=false, blocking_reason="incall_music_unavailable"`, `voice_strategy=""`) with per-strategy probe telemetry (`xml_route_missing` for Strategies 1–2, `requires_in_call_verification` for Strategy 3) and zero unverified dialing.

---

## 4. R5 Reuse & Cross-System Standardization Inventory

### 4.1 Implemented Low-Risk Reuses & Standardizations

| Layer | Shared Component / Helper | Consuming Files | Standardization Benefit |
|---|---|---|---|
| **WebUI (Desktop + Core)** | `webui/src/mdd/views/InfoPopover.jsx` + `.u-info-*` CSS | `DesktopApp.jsx`, `DesktopOverview.jsx`, `DesktopCalls.jsx`, `DesktopMessages.jsx`, `DesktopReaders.jsx`, `DesktopFleet.jsx`, `DesktopEsim.jsx`, `DesktopProxyPool.jsx`, `Softphone.jsx`, `Messages.jsx`, `DeviceControlViews.jsx` | Single portaled, collision-aware, keyboard/hover/click/touch-accessible `ℹ️` technical popover across both Desktop and Core WebUIs. |
| **WebUI (Desktop + Core)** | `webui/src/simCountry.js` (`normalizeCountryCode`, `resolveCountryFromICCID`, `normalizeDesktopDialTarget`, `parseDialTargetCountry`, `resolveLineHomeCountry`, `callingZone`, `checkCrossCountryDial`) | `DesktopCalls.jsx`, `Softphone.jsx` | Single UI truth for SIM home-country precedence, `uk->gb`, `'na'` vs `'n/a'`, E.118 ICCID prefixes, 25-territory NANP / `+7` shared zones, `00->+` vs single-`0` trunk fail-open, and cross-country dial detection without disturbing `goCallMedia.js`. |
| **WebUI Desktop** | `webui/src/mdd/views/RichSelect.jsx` (`portal` support) + `buildDesktopLineOptions(lines, { mode })` & `formatDesktopReadableLineSummary` & `buildDesktopLineTechDetails` in `desktopBridge.js` | `DesktopCalls.jsx`, `DesktopMessages.jsx`, `DesktopApp.jsx`, `DesktopOverview.jsx`, `DesktopFleet.jsx` | Eliminates duplicated line-option builders across Desktop Calls and Messages, guarantees non-clipped dropdowns in `.dt-convo-pane`, and standardizes readable vs technical line summaries. |
| **Android App** | `ui/common/InfoPopoverHelper.java` + `ui/common/CountryDialHelper.java` + `UiLabels.readableLineName` / `readableLineSummary` | `CallSurfaceController.java`, `CallsFragment.java`, `MessagesFragment.java`, `HomeFragment.java`, `ReadersFragment.java`, `SettingsFragment.java` | Eliminates per-fragment popup boilerplate, aligns Android E.164/MCC/ICCID & 25-territory NANP cross-country rules with `simCountry.js`, rejects synthetic IDs in primary summaries, and keeps primary cards clean. |
| **Android Companion** | `UplinkAudioStrategy.java` | `PrivilegedBridge.java`, `CompanionCallAudio.java`, `AudioPolicyRoute.java`, `CompanionStateMachine.java` | Centralizes ordered strategy selection, `buildInCallAttemptOrder`, `getMinBufferSize`-validated mono buffer alignment, dual-SIM `TYPE_TELEPHONY` enumeration, and `AudioPolicyRoute` verification. |

### 4.2 Deferred High-Risk Cross-System Proposals (Documented Only — Not Implemented)

| Deferred Proposal | Why Deferred (Risk Justification) |
|---|---|
| **1. Merging Desktop `desktopBridge.js` and Core WebUI `api.js` into one frontend runtime** | Windows Desktop relies on WebView2 local `/api/desktop/*` SSE, DPAPI-scoped hardware/proxy/eSIM isolation, service-gate recovery, and WebView2 teardown lifecycles, whereas Core WebUI relies on role-based RBAC/JWT/CSRF session management. Merging runtimes risks regressing Desktop local-only mode and Core multi-user auth boundaries. |
| **2. Cross-language runtime sharing of E.164/MCC tables via CGO or new Core endpoints** | Both Windows Desktop (`Local-Only` mode) and Android Agent must evaluate cross-country warnings offline with zero Core connectivity. Introducing CGO bindings or synchronous Core API dependencies would break offline dialing UX and complicate cross-platform builds. |
| **3. Runtime `AudioManager.createAudioPatch` on `Telephony Tx` (`MODIFY_AUDIO_ROUTING`) or root `/vendor/etc/audio_policy_configuration.xml` overlay** | Overwriting `Telephony Tx` audio patches at runtime during a live call risks severing the modem's hardware `voice_tx` microphone/uplink path, while vendor XML overlays violate PhoneLink Companion's zero-root, non-invasive privilege model. |
| **4. Merging `:app` `VoiceAudioEngine` and `:phonelink-companion` `CompanionCallAudio`** | `:phonelink-companion` runs in an isolated zero-network privileged process (`CAPTURE_AUDIO_OUTPUT` / `MODIFY_PHONE_STATE`) strictly separated by Binder IPC from `:app`'s networked VoWiFi/WebRTC audio engine. Merging them would violate OS privilege separation. |

---

## 5. Verification Boundaries & Hygiene Summary

### 5.1 Locally Verified Checks
- **WebUI Unit, Contract & Browser Suites (current tree)**:
  - `(cd webui && npm run test:all)`: **PASS** (`simCountryAndDial.mjs`, `desktopAppContracts.mjs`, `mddCallView.mjs`, `hostedVoiceContracts.mjs`, `test:shared-i18n`, `test:recording`, and `test:source-graph` with `86/86` reachable modules).
  - `(cd webui && npm run test:communication-browser)` & `(cd webui && npm run test:fleet-ux-browser)` (includes `richSelectAndI18nBrowser.mjs`, `agentFleetBrowser.mjs`, `desktopWalkthroughBrowser.mjs`): **PASS** in headless Playwright Chromium against synthetic HTTP/SSE bridge peers (no live carrier or SIM hardware contacted).
- **Go Runtime & Embedded Assets**:
  - `go -C go-runtime test -race -count=1 -timeout 5m ./internal/webui/...` & `go -C go-runtime vet ./...`: **PASS** on current tree (assets rebuilt via `MDD_KEEP_EMBED_SOURCE=1 npm run build:go`).
  - `go -C go-runtime test -count=1 -timeout 5m ./...`: **PASS** across all Go runtime packages (`1m44s`; Go `.go` sources unchanged since full run).
- **Android Pure / Controller JVM Suites (milestone verification)**:
  - `android-agent/gradlew` and local `gradle` are absent on this macOS host; pure/controller JUnit suites (`UplinkAudioStrategyTest`, `CompanionCallAudio` unit coverage, `CountryDialHelperTest`, `Phase5PhoneLinkVoiceWiringTest`) were compiled and executed via `javac --release 17` + JUnit against Mockito/SDK stubs.
- **Repository Consistency & Hygiene (current tree)**:
  - `node tools/repository-check.mjs` & `node tools/repository-check.test.mjs`: **PASS**.
  - `git diff --check` & privacy scan: **PASS** (zero whitespace errors, zero unredacted LAN IPs, MSISDNs, ICCIDs, EIDs, PINs, or local workstation paths).

### 5.2 Pending Authoritative Checks (Not Claimed Passed Here)
- **Authoritative GitHub-Hosted CI** (pending remote workflow run on this exact tree):
  - `.github/workflows/go-runtime.yml` (full Linux/Windows cross-platform Go builds & full `-race` suite).
  - `.github/workflows/android-agent.yml` (Gradle 8.13 / Temurin JDK 17 / Android SDK 36: `:app:testDebugUnitTest`, `:app:lintDebug`, `:app:assembleDebug`, `:app:assembleDebugAndroidTest`, `:app:minifyReleaseWithR8`, `:app:externalNativeBuildRelease`, `:phonelink-companion:testDebugUnitTest`, `:phonelink-companion:lintDebug`, `:phonelink-companion:assembleDebug`, `:phonelink-companion:minifyReleaseWithR8`, and Android Service-stub tests).
- **Physical Hardware Call Acceptance**:
  - Read-only isolated ADB checks (`primary-renoir-a13`, `secondary-polaris-a11`, `secondary-polaris-a15`) confirmed LTE `[VOICE, SMS]` registration and vendor `audio_policy_configuration.xml` facts non-invasively.
  - Physical live call acceptance (including whether `secondary-polaris` HAL accepts Strategy 3 `voice_tx_communication` in `MODE_IN_CALL` for bidirectional speech) remains **unverified** because no unauthorized paid calls, paid SMS, or live SIM mutations were triggered.
