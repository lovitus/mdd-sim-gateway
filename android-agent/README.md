# MDD Android Agent — native preview

This is a fresh native Android app, not a WebView or an exposed VPCD service. Android 9/API 28 or newer. The application ID is `com.lovitus.mddagent.preview`; it does not replace an unknown historical Android package.

## Unified Local & Remote Overhaul (Current Development)

Building on the Material 3 `2.3.0-preview` UX, `android-agent` now unifies **Online Unified Mode** and **Offline Local Mode** inside a refactored Material 3 DayNight Fragment architecture (`ui/home`, `ui/dialer`, `ui/messages`, `ui/esim`, `ui/readers`, `ui/settings`) backed by an embedded native Go core (`libmddmobile.so` via `android-agent/native-core/`):

- **Logged-in Online Unified Mode**: Simultaneously displays all remote Core lines, fleet/reader states, remote VoWiFi/Cellular calls, retained SMS conversations, and remote eSIM lines while allowing any attached USB CCID reader to run in either `REMOTE_SHARED` or `LOCAL_OWNED` mode.
- **Logged-out / Offline Local Mode**: Boots directly into functional local mode with zero login blocking. Uses `libmddmobile.so` (`go-runtime/third_party/euicc-go` + `providers/vowifi-go/mobilevowifi` + `go-runtime/clientproxy` embedded `sing-box` outbound bridge + Android `ConnectivityManager` DNS bridge + NDK `AMediaCodec` AMR-NB / AMR-WB with Codec2 cold-start priming & transient frame tolerance + pure-Go G.711) over `LOCAL_OWNED` USB CCID readers for local eSIM management and local Wi-Fi Calling (VoWiFi) voice calls (immediate `SIP CANCEL` while ringing, carrier `SIP UPDATE`/re-`INVITE` session refresh, remote `SIP BYE` teardown, remapped dynamic AMR/DTMF SDP payload types & `mode-set` adaptation) & 3GPP SIP `MESSAGE` SMS (`EF_SMSP` `0x6F42` SMSC readback with `DF_TELECOM` `0x7F10` fallback, `P-Associated-URI` subscriber identity, and `RP-ACK` delivery confirmation), defaulting the inner userspace SWu stack to RFC 8200 `1280` MTU across proxy/VPN tunnels, rotating PDN family and GeoDNS ePDG candidates across retries, maintaining foreground service keepalive while Local VoWiFi registration is desired, and supervising tunnel/DPD/P-CSCF/IMS health with exponential-backoff (`2s..120s`, carrier `Retry-After`-aware, fail-closed on missing proxy or SIM PIN) automatic reconnect, while persisting local call/SMS history in `noBackupFilesDir` via `EncryptedJsonStore` (bounded cap, zero auto-replay to Core) and enriching SIM identity with `EF_SPN`/`EF_GID1`/`EF_GID2` + specificity-scored `carriercompat` presets.
- **Local Proxy Pool & Per-SIM (ICCID) Egress / Mandatory Registration IMEI Binding (`LocalProxyPoolStore`)**: Matches the WebUI proxy library entry formats (`SOCKS5` form and `Node Link / JSON` supporting 1..4-hop `ss://` native AEAD UDP / `?uot=1` UoT v2, `socks5://`, `trojan://`, `vless://` XUDP, `vmess://` XUDP, and single-outbound `sing-box` JSON) plus **batch multi-line URI / Base64 / Clash YAML import**, **HTTP/HTTPS subscription URL sync** (with optional proxy-routed fetch, URL secret redaction, and bound-node retention when upstream nodes disappear or a subscription is deleted), and **concurrent UDP + Exit IP/Country batch speed testing** (`mdd_proxy_pool_op` over raw UTF-8 JNI), persisted locally in `noBackupFilesDir/local-proxy-pool-v1.enc` via Keystore AES-256-GCM (failing closed without Direct fallback if encrypted storage becomes unreadable). Defaults to `Direct` (phone network or active host VPN) while allowing each SIM (`ICCID`) to bind an egress (`Direct` or a local proxy pool profile) and a mandatory 15-digit registration `IMEI` (automatically falling back to the built-in preset default 15-digit Luhn IMEI when not customized per-card; IMEI never indexes or overrides egress routing), with one-tap `Test UDP` / `Speed Test All` probing, Fake-IP host DNS isolation (resolving ePDG FQDNs inside the proxy tunnel when a proxy is bound), and fail-closed missing/dead-proxy protection without altering `REMOTE_SHARED` server routing.
- **Guided SIM/Card Lifecycle & Safe Immediate Apply (`CardLifecycleGuide` / `CardLifecycleGuideView`)**: Mirrors the desktop guided SIM lifecycle workflow across all five portrait Material 3 tabs (`Home` compact stepper, `Readers` full 5-stage Local VoWiFi / 3-stage Core Shared stepper + focus-safe inline Quick Config with `Save & Start / Reconnect VoWiFi` and `Auto-register on Local` switch, `Settings` linked-reader banner + live ICCID binding badges + `Save & Apply`, `Calls` stage/failure badge + card-fenced `dialForCard`, and `Messages` unready local notice + card-fenced `sendSmsForCard`). Surfaces overseas SIM Direct hints, failure-layer diagnoses (`SIM / PIN`, `Proxy Egress`, `ePDG / IKEv2`, `SIM EAP-AKA`, `IMS / SIP`, `Call Lease Guard`, `eSIM Write Barrier`), attempt-fenced native registration transitions, carrier `Retry-After` & permanent rejection (`SIP 403/404/604`) protection, persisted manual-stop suppression, and non-destructive per-reader `observeSimIdentity` without tearing down sibling readers or interrupting active calls, in-flight SMS, or active/queued `EUICC_WRITE` barriers.
- **Local eSIM (`ESIM_FINAL`)**: Supports `EUICCInfo2()` chip metadata (`FreeNVMBytes`, firmware, CI PKIDs), fast icon-skipping profile listing (`basicProfileTags`), multi-vendor ISD-R AID probing (`GSMA`, `eSTK.me`, `eSIM.me`, `5ber`), `ES10c SetNickname` rename, `ES10b/ES9+ CancelSession` failure cleanup, structured `ClassifyDownloadError` guidance, live LPA `$` activation-code parse preview, `inventory.receipts` display, QR/activation-code (`LPA:1$...`) download with optional 15-digit IMEI (`MDD-PATCH.md`), double-confirmed **physical profile deletion**, and a dedicated Keystore AES-GCM store (`LocalEsimNotificationStore` under `getNoBackupFilesDir()`) for retained notifications with multi-confirmed manual **Replay** and **Remove** actions.
- **Startup Permissions, Unread Tab Badges, Outbound Notifications, Quick Settings Tile & Diagnostics**: Automatically guides users on launch to grant `POST_NOTIFICATIONS` (API 33+) and unrestricted background battery optimization exemption (`REQUEST_IGNORE_BATTERY_OPTIMIZATIONS` / `ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS`, surfaced via a compact Home readiness banner and Settings status rows when missing), provides ongoing call `Hangup`/`Mute` actions, API 28–36 `CallStyle` incoming-call notifications (`Decline` broadcast reject, `Answer` foreground launch for `MICROPHONE` FGS, `VISIBILITY_PRIVATE`), `CATEGORY_MISSED_CALL` alerts for local and remote missed calls, 1-tap `Copy OTP` SMS notifications, Material 3 red numeric bottom-tab badges (`BadgeDrawable`) on `Calls` (unseen missed calls) and `Messages` (unread incoming SMS with per-thread count pills, bold previews, and `Mark all read`) backed by Keystore-encrypted `UnreadAttentionStore`, replicates WebUI outbound notification forwarding locally on Android (`LocalNotificationStore` + `LocalNotificationDispatcher` + `go-runtime/clientnotify` over raw UTF-8 JNI `mdd_notify_deliver`) for **Telegram Bot API** and **Email (SMTP — Implicit TLS 465 + fail-closed STARTTLS 587 + `AUTH PLAIN`/`LOGIN`)** routed `Direct` or via any `LocalProxyPoolStore` (`sing-box`) profile with fail-closed missing-proxy protection, event filters (`Incoming SMS`, `Incoming & Missed Calls`, `VoWiFi Fault Alerts`), optional `"Also forward Remote Core calls & SMS"` switch (default `false`), 1-tap test buttons, and a bounded 20-entry redacted delivery log, plus a Quick Settings `TileService` guarded against active calls and eUICC writes, segmented `Codec`/`PDNFamily`/`SIPNetwork` + carrier preset controls, composite USB `device_shape` + OMAPI hints, and sanitized `AgentDiagnostics` counters.
- **USB Default Auto-Connect (`UsbPreferences`)**: Derives API 29+ safe persistent keys (`vid:pid:serial[:ifIndex]` — calling `UsbDevice.getSerialNumber()` only after `UsbManager.hasPermission(device) == true` and never persisting `/dev/bus/usb/...` paths) and auto-connects on attach in `auto`, `local`, or `remote` mode with zero-idle-write caching.
- **Dual-Mode Single-Owner Arbiter (`UsbReaderArbiter`)**: Guarantees at most one open `CardTransport` per `readerKey` (mutually exclusive between `REMOTE_SHARED` `/v1/agent/ws` and `LOCAL_OWNED` `euicc-go`/`vowifi-go`, with a `CardTransport` / `CardTransportFactory` seam ready for future BLE CCID), enforces an intra-local `EUICC_WRITE > VOWIFI_AUTH > READ_INFO` APDU priority barrier, rejects mode switches during active eSIM writes, remote AKA/readbacks, or local calls, and tears down cleanly on detach. Internal OMAPI slots (`OmapiCard`) remain separated and non-blocking.
- **Licensing (`libmddmobile.so`)**: `libmddmobile.so` links `providers/vowifi-go/**` (`AGPL-3.0-only`), `go-runtime/third_party/euicc-go/**` (`MIT`), and `go-runtime` (`GPL-3.0-only`). Combined `android-agent` distributions remain `GPL-3.0-only` and retain full `AGPL-3.0-only`, `GPL-3.0-only`, and `MIT` notices and corresponding source obligations (see `THIRD_PARTY_LICENSES.md` and `providers/vowifi-go/LICENSE-NOTICE.md`).

> Note: Hosted GitHub Actions run `48532115243` (`717bc6b`) passed `build`, `core`, `device (28)` (`47/47`), `device (35)` (`47/47`), and `14/14` Light/Dark PNG screenshot capture, and the independent UI/UX rubric audit passed (`4.50/5.00`, lowest dimension `4/5`, `0` hard-fails). Physical USB OTG reader hardware, live carrier VoWiFi/eSIM hardware, paid call/SMS live acceptance, and production rollout remain separate from the earlier `v2.3.0-preview` (`v259`) deployment receipts below.

## Current preview milestone

`2.3.0-preview` client UX overhaul: Material 3 layout hierarchy across all five tabs, two-line SIM/line pickers in Calls and Messages (bold nickname + phone number + color-coded readiness pill on line 1, middle-ellipsized ICCID + route/carrier summary on line 2, preserving independent Call vs SMS readiness contracts), phone-style dialpad with recent-call history actions, bubble chat threads with one-tap copy and original-SIM reply confirmation, and a gateway connection hero card with one-paste enrollment import while keeping local OTG USB reader sharing optional.

October23 client-only follow-up: Home separates incomplete/offline observations
from ready counts and clears stale colors when its local service is unavailable.
Reply shows the proven original card in long lists without changing card order,
the user's choice or either confirmation. Connection drafts distinguish saved,
deliberately unremembered and failed writes; editing clears old success feedback
without replacing inputs. Source2f2d4c1 passed original review and Android39856193041:
three old-source behavioral failures, then44 fixed native passes on each API28/35.
API35 portrait screenshots were inspected; API28 screenshot export is unverified.
PR49 final normal Go39871769608/Android39871769636 and original final review
passed; merge5c4e1a9 retains tree728955ab. Signed main run39875568282 produced
retained v203, not installed or publicly released. Current phone acceptance
remains owner-skipped; this does not revoke earlier acceptance.

The current preview entrypoint targets `2.3.0-preview` at
[android-preview-v2.3.0](https://github.com/lovitus/mdd-sim-gateway/releases/tag/android-preview-v2.3.0),
matching the exact source and tree of [Go v2.3.0](https://github.com/lovitus/mdd-sim-gateway/releases/tag/v2.3.0) once both release tags pass exact-commit CI.
Published earlier previews remain immutable at
[2.2.0-preview / v253](https://github.com/lovitus/mdd-sim-gateway/releases/tag/android-preview-v2.2.0)
(`c805d1164f64`, workflow `46001913107`),
[2.1.0-preview / v228](https://github.com/lovitus/mdd-sim-gateway/releases/tag/android-preview-v2.1.0)
(`90e9881`, workflow `40638015971`), and `2.0.0-preview / v182`. The non-debug APK preserves its application ID and
stable preview signer; install as an update without uninstalling a compatible preview, after verifying its own
`SHA256SUMS` and `signature.txt`.

The `2.0.0-preview` release (versionCode **182**) was published on October 18 with
the existing stable preview signing identity and application ID. Its fixed download is
[android-preview-v2.0.0](https://github.com/lovitus/mdd-sim-gateway/releases/tag/android-preview-v2.0.0).
All seven public assets and their checksums were downloaded and verified. Download
the APK and its own SHA256SUMS/signature.txt, verify them, then install as an update
without uninstalling a compatible earlier preview. Do not substitute an old VPCD APK
or an unknown signer. Connect to the matching Go Core, not the old Python 1.x release.
The same-source [Go v2.0.0](https://github.com/lovitus/mdd-sim-gateway/releases/tag/v2.0.0)
was the stable Latest at that release; Android remains a prerelease. Publishing did not upgrade any
phone or Core. The separately authorized October19 rollout installed v182 with
data retained; the owner skipped application/reader acceptance because no readers
were attached. See DEPLOYMENT.md; installation is not an app/reader acceptance claim.

October 17 new-card repair (PR42 merged and scoped startup accepted): Android now negotiates the existing
`sim_identity` readback and reads the default EF_SMSP record, ported from
`go-runtime/internal/agentsim/reader_identity.go` and TS 31.102 section 4.2.27.
The existing serialized reader owner checks connection, insertion and ICCID
before publishing fresh facts. Full eSIM readback, PIN writes and arbitrary APDUs
are not added. Missing SMSC stays missing; saved manual values remain user-owned.
The same observation retains its time/deadline and original entry through queued
cache/wire publication. Confirmed replacement withdraws only that old identity;
ordinary SMSC absence or transport failure does not reset the reader.
Failure checklist: old Agent silently times out; stale queued work touches a new
card; cancelled facts replace current topology; invalid SMSP invents a number;
Detect creates another draft or starts the line. Hosted and field acceptance are
tracked in `USER_FLOW_CONSISTENCY`; deployment scope is recorded in DEPLOYMENT.md.

October 9 presentation correction (PR25 merged, signed v116 inspected): the shared
Calls/Messages line row shows a bold availability summary beside the SIM name.
Entire route labels are colored: green ready, gray off/offline, red unavailable,
amber connecting/unknown/busy. Calls and Messages reuse their existing separate
readiness facts; a color/summary is not permission or proof of a completed call.
Failure checklist: off must not look ready; stale/busy/unknown cannot become green;
recycled rows must clear old styles; portrait names, numbers and state must fit.
The real-view regression reproduces the old color assertion on API28/35; restored
source fb7dd44 passes all26 native tests on each. Android37917541611 and full
Go37917549682 passed; archive/2026-10-09/line-visibility-qualified retains proof.
Signed v116 was installed with data/UID retained and its APK hash checked on-device.
Calls/Messages selectors and selected rows were inspected in portrait with live
states: ready, unavailable and off are distinct, without overlapping identity text.
Gateway/reader sharing reconnected; no call/SMS, card mutation or switch change.
Final cleanup preserves Android runtime/tests and removes temporary CI proof only.

The subsequent dial-prefix correction is qualified at `609c588` in hosted
`36544499252`; signed v97 is installed and actual zero-key long/short touches
were checked without calling. The number row no longer has an apparent fixed
`+`: users explicitly enter the prefix, including by long-pressing zero.
Existing international, explicit `00` and service-code parsing is unchanged.

The communication-UX batch is qualified: Home and separate call/SMS route status,
complete retained conversations, provable original-card reply selection, and
multiple Android communication clients without local readers. Sharing is optional.
Hosted run `36536473242` qualified source `f8a6a8c`; the original reviewer closed
UX-R1/UX-R2. Signed v95 is installed with data retained and five-page, older-history
pagination and reply-preparation readback. No paid operation was performed.
PR #15 integrated Android and Go gates also passed at `d00575e`; later record-only
edits do not relabel the APK or test source. The v91 milestone below remains closed.
See the [current cursor](../docs/decisions/2026-09-24-android-client-scope.md#current-cursor).

September 29 review correction: all three client defects are fixed and the original
reviewer has closed N1/N2/N3. Whole-confirmed SMS submissions retain their confirmation despite
delivery failure; legacy unknown receipts remain protected. Historical messages
without a card identity require explicit current-SIM selection for Reply. An
unreadable-storage page now offers twice-confirmed, privately archived local reset,
refusing known pending operations and leaving availability/sharing off. Reset also
invalidates retained login drafts without blocking UI admission on storage I/O.
At reviewed source `33f8440`, Android workflow `36517184960` passed all 18 methods
on both API 28 and 35, including all five behavioral regressions; zero failed,
errored or skipped. Pre-fix runs `36513116448` and `36516219462` establish their
counterexamples. Full Go workflow `36517185239` also passed. Subsequent record-only
closure preserves that runtime/test/build source; it is not a fresh test result.
The owner subsequently authorized merge/deployment after review. PR #12 is merged
at `0b663b9` and signed v91 (`7df49d4`, workflow `36520354543`) is installed on the
newly authorized phone with data/UID retained. All five native pages, remembered
connection settings, USB permission/card identity and Core card routing were read
back. No additional paid call/SMS was made. This changes no server API or paid retry.
See the [current rollout cursor](../docs/decisions/2026-09-24-android-client-scope.md#september-29-reviewed-merge-and-rollout).

The September 27 Android preview milestone is complete within its recorded scope
and its PR #12 review/merge is complete. Signed v91 supersedes the earlier v85 /
`a1bf28b` phone evidence; minimal Core `b6f3a4c` is unchanged. Reader sharing, scoped
call/SMS paths, five native pages, ordinary reconnect and bounded USB recovery
have the evidence described below. The separately reviewed Provider fix in
PR #13 passed full workflow `36522731598` and is deployed from artifact source
`2fcfda83bd51` to the existing Provider processes/shared entry point. Core and
desktop Agents were not redeployed; no new paid test or endurance claim is added.

The owner accepts missing long-duration USB/OEM/battery validation for this stage;
extreme network-switching validation is also non-blocking. Failures remain visible,
automatic recovery is bounded, and Home/Readers retain manual recovery advice.
Unproven startup-timeout causes and deferred tests are not claims of success.
See [the existing postponed work](../postponed-tasks.md) and
[ANDROID_PREVIEW_CLOSE](../docs/decisions/2026-09-21-android-agent.md#android_preview_close---september-27-owner-delivery-decision).
Desktop isolation/installer work is outside this Android delivery. Older candidate
notes below preserve evidence history, not instructions to repeat finished work.

## Setup

1. Install the preview APK, open it, and enter the gateway **HTTPS origin**, account name and password. Remembered login is encrypted using Android Keystore; disable Remember or use Forget login to remove the saved password. For self-signed servers, independently verify the displayed **leaf certificate SHA-256** before accepting it. Certificate changes require explicit confirmation; there is no trust-all toggle or credential-bearing redirect.
2. Alternatively scan/paste the setup JSON below; inspect and explicitly confirm the origin/pin. The account still requires sign-in. Reader enrollment may be included only in a QR kept private.
3. Choose **Stay available** and grant notifications. Calls and Messages can use server lines without a local reader. Optionally choose **Readers → Share attached readers**, then grant access to the particular OTG USB device; the gateway account must permit issuing the scoped Agent credential. Existing lines/SIM routing remain configured in gateway management.
4. Choose the exact line and **VoWiFi** or **Cellular modem** in Calls/Messages. A paid mutation requires a confirmation. Uncertain submissions are not retried. Resolve the existing call with Hang up; check SMS history before any deliberate new send.

```json
{"type":"mdd-agent-setup","version":1,"server":"https://gateway.example","certificate_sha256":"<64 hex digits>"}
```

Optional `agent_id` and `agent_token` must both be present. Do not put account passwords in QR codes, logs, screenshots or support exports. The app stores opaque sessions/CSRF/enrollment encrypted with Android Keystore AES-GCM, disables backup and exports no service. Sign out stops sharing locally; revoke the issued reader credential in gateway settings when retiring a device.

**Core compatibility:** this PR adds authenticated `/v1/mobile/ws` to Core. Build/run the matching Core preview before expecting native background events. Older Core returns a visible update-required state, not a fabricated empty/healthy screen. This is not a production deployment action.

### Production adaptation follow-up

The minimal Core support was merged in `8d0c4c6` and deployed from successful
workflow `36010202284`. The physical handset now receives real catalog lines and
message history. This does not establish call, reader or carrier acceptance.

The client fetches display numbers from the existing catalog on reconnect and
opening Calls/Messages. Numbers are joined by both line and card identity; live
readiness still comes from the snapshot, and mutations revalidate the exact line.
Unavailable routes display the existing `blocked` layers and corresponding `facts`.
USB scan failures stay visible independently of OMAPI failures, including on the
affected reader row. No new Core routes, paid retries or user-intent changes are
introduced.

Physical pre-fix evidence reproduced missing numbers, omitted readiness reasons
and a USB failure masked by an OMAPI error. Reconnecting the reader did not resolve
its first power-on write failure. The presentation fixes must still pass GitHub
and physical retesting; they do not claim to repair that USB transport failure.

## Implemented paths

### Native call and message feedback

Preparation failures retain their stage and actual API/audio error after cleanup,
rather than replacing every failure with "No call was started". The existing
audio canary still requires microphone signal; its in-call preparation view now
explicitly asks for speech. Carrier dispatch, unknown outcomes and no-redial guards
are unchanged. The in-call keypad opens without sending anything; only an explicit
digit press sends DTMF for the still-active original call.

Call controls explicitly color their icons in enabled, checked and disabled states,
independently of the Material theme's filled-button defaults. The in-call keypad
shows the pending digit and the gateway acknowledgement or original failure in
the dialog. Only one tone request is in flight; no tone is queued or retried.
Acknowledgement is checked against the existing call/session response, not treated
as proof that the carrier played a tone. DTMF feedback does not replace call state.

Audio timeout details preserve capture callbacks, locally queued frames, returned
frames, playback counts and PCM signal/peak measurements without retaining audio.
Queue acceptance is not server receipt, and these counters do not establish voice
quality. The existing Core signal threshold and carrier-dispatch gate are unchanged.
After an already-submitted call loses audio, a matching terminal history record
must not erase the observed media-close reason. Known media failures remain red;
a normal remote WebSocket close retains neutral audio detail without pretending
that it identifies the carrier or hardware cause. Once the call end is confirmed,
the detail no longer incorrectly says remote termination still needs confirmation.
An explicit user hangup does not acquire a failure from a late audio callback.
The pre-fix field UI reduced an unexpectedly ended call to only `Call ended`.
This presentation correction changes no call lifetime, API, reader or recovery
policy. It does not repair the separately observed USB write failure. Existing CI
must qualify the candidate; no new automated red/green coverage is claimed.
Reader transport state is retained separately from local card-scan state so a scan
cannot hide a failed connection. Home/Readers show that state; diagnostic sharing
contains only bounded failure codes, never raw response bodies, URLs or credentials.

Home and Readers also share a USB-specific status renderer: current attachment,
permission, saved availability/sharing, local card identity and Agent link are
distinct. USB transfer failures stay visible alongside a link failure and suggest
reconnecting the reader/OTG adapter only when no call or SIM operation is active.
The advice does not diagnose a power, OS-sleep or software cause. An unrelated
OMAPI denial does not color this USB-specific status as a failed USB reader.
USB permissions are requested only when missing, never treated as proof that the
transport works. The sleep-related failure recurred with permission still granted:
reopening, selecting the interface and resetting its configuration did not repair
bulk writes. A single owned-device port reset restored a valid CCID slot-status
response; the original signed client then reidentified the card and Core became
ready. This proves a software recovery path, not the origin of the sleep fault.

The client now cancels the old interrupt request before releasing its connection.
Two consecutive failed USB writes permit a port reset for that failure episode,
only on a single-configuration, single-interface APDU-level CCID reader with
existing USB permission. Composite devices and interfaces owned elsewhere are
not reset. Reset, reclaim, CCID slot-status handshake and power-on retain the same
descriptor; fresh card identity then creates the new attachment generation.
The first integrated candidate closed the reset handle and waited for the next
scan: it reproduced a successful reset return followed by failed card reads.
That native return alone is not recovery. The corrected path follows the working
field comparison without the intervening close/idle gap;
PIN/AKA, SMS and call requests are never replayed. Sixty seconds of successful
scans rearm recovery for a later fault. One delayed followup is available if the
first reset fails during the read-only slot-status handshake, or succeeds but
fresh command writes fail again before sustained health rearms the budget.
Both cases require two consecutive write failures and at least 30 seconds since
the first attempt.
There is no third reset, and permission, shape, claim, native reset, power-on and
identity failures do not gain a retry. Continuing failure does not cause a reset
loop. Home/Readers distinguish the pending followup from exhausted recovery and
retain the unplug/OTG advice. No wake lock, root, hidden Java API, server change, permission
grant or availability/share intent change is added.

The small JNI boundary uses the Linux `USBDEVFS_RESET` operation on the descriptor
returned by Android's public `UsbDeviceConnection.getFileDescriptor()`, following
[AOSP USB host](https://android.googlesource.com/platform/system/core/+/refs/heads/android13-release/libusbhost/usbhost.c)
and the [libusb unrooted Android model](https://github.com/libusb/libusb/blob/master/android/examples/unrooted_android.c).
No USB discovery or device-path opening occurs in native code. Signed v75 at
`02eeb2d`, qualified by workflow `36234941184`, recovered a real recurrent write
failure without a replug or an additional App restart during recovery. Fresh card
identity and Core readiness were checked, not just the reset return code. A
powered-handset 180-second screen-off/wake check retained the same process and
card; Android device-idle was not entered. Long deep-idle/battery acceptance is
still open. No automated red/green test is claimed for this hardware-specific path.

A later real failure on v75/v76 supersedes any durability inference from that
short sample. Permission and attachment survived, but bulk writes failed again.
A bounded, exclusive diagnostic reset again recovered slot status, power-on and
the original card without replugging; the production client subsequently became
ready. That controlled diagnostic is not automatic-recovery acceptance.
The first correction retained the same reset budget and descriptor, but permitted
at most three GetSlotStatus write attempts after reset, with 250/500 ms backoff.
Only zero/negative writes of this read-only command are eligible. Partial writes,
response/framing failures, power-on, identity, PIN and AKA are never retried there.
This addresses a possible firmware-resume gap, not an established cause of sleep
failure. Recovery now reports its exact stage rather than attributing every -5
to the reset ioctl. Claimed-interface ownership is retained through cleanup.
Signed v77 passed exact-head workflow `36238994751`, but a later real screen-off
failure reached `slot_status` and remained unavailable after waking. The one-reset
budget stayed exhausted. A diagnostic driver failed before issuing its reset;
after cleanup/reopening, the same v77 software recovered the exact card with a
new reset budget. That is not proof that an App restart is a product solution.
The bounded followup above addresses this observed recovery dead end without an
App restart, permanent wake lock or paid-operation retry. A focused policy test
compiled and failed with the old one-reset behavior (only its timestamp parameter
was added), then all three policy tests passed after the change. This counterexample
uses real UsbRecovery policy, not USB hardware. Signed v80 / `aeb0004` passed
workflow `36249215118`; a short field sample did not establish durable recovery.
Later, a successful reset was followed by renewed write failures before the
60-second healthy rearm. Refresh did not recover the reader; a manual App restart
did. The v80 policy incorrectly excluded this successful-but-unstable case from
its second recovery attempt. The new regression compiled and failed on v80,
then all four focused policy tests passed after the correction. The old test's
expectation that a completed reset could never get a followup was replaced by
this observed sequence; unsafe failure-stage exclusions remain unchanged.
Signed v82 / `74e97c5` passed full workflow `36263260716`. The real delayed second
reset identified the card, then writes failed again and the native UI correctly
reported exhaustion. A subsequent owner replug and USB permission grant restored
the exact card without restarting the App, but it failed again after about eight
minutes while awake in the same process. Durable USB recovery is still failed;
the cause is not established and is not attributable solely to phone sleep.

The current client-only diagnostic batch retains the original negative errno
from one `USBDEVFS_BULK` ioctl on the already-owned descriptor. It follows
[AOSP libusbhost's bulk request](https://android.googlesource.com/platform/system/core/+/refs/heads/main/libusbhost/usbhost.c);
the [framework JNI wrapper](https://android.googlesource.com/platform/frameworks/base/+/refs/heads/main/core/jni/android_hardware_UsbDeviceConnection.cpp)
otherwise exposes just `-1`. Endpoint, payload, timeout, serialized ownership and
the number of transfers are unchanged; there is no fallback or replay. Partial
writes remain unknown outcomes. Home/Readers distinguish write, response-read
and missing-native-transport failures. The first scan failure in each unhealthy
episode records only its class, phase, CCID command number, result and duration,
not card identifiers, APDU data or credentials. This is a diagnostic change, not
a USB root-cause repair. Signed v83 / `4e2f4d8` passed workflow `36281446154`, with
all four native ABIs packaged and the stable signer verified. The retained-data
update captured a real CCID power-on write timeout (`-110`, about 2016 ms), then
the bounded reset reidentified the original card. One 572-second read-only sample
retained the same process and card without a new failure. Native Home/Readers
and final Core routing/IMS/message readiness were checked; no new paid action or
extra reset/replug was used. This is not long-idle/battery or root-cause acceptance.
No new automated red/green claim is made for this native diagnostic boundary.

### Event-driven USB recovery

The September 27 owner requirement is to maintain the attached reader while the
app is foreground or its availability notification/service is active, checking
and repairing it at meaningful lifecycle events until the user stops it. Existing
Pause, sign-out and sharing-off choices remain authoritative; this does not turn
sharing back on or silently grant Android USB permission.

Activity resume, screen-on/unlock, leaving device idle, USB attach/detach,
reader-link reconnection and local call completion request a serialized fresh
scan. Events coalesce into the existing reader-I/O owner and health schedule;
there is no additional polling loop or permanent wake lock. An event reopens an
exhausted recovery episode only after the existing 30-second cooldown. Each
episode still allows at most two resets; events during a pending retry are
consumed by that retry. An unsupported device shape or missing native reset
implementation remains a visible manual-recovery case.

October 18 permission recovery closes a separate reproduced gap: scans previously
skipped an attached reader without a current USB grant, while the manual access
button could restore it. The existing service now owns both paths. Availability
and sharing must be enabled, with no call/SMS or pending intent change, before an
automatic request. Each attachment gets one automatic attempt; requests serialize,
denial/cancellation does not loop, including across same-process Service recreation.
Only attachment keys survive the owner, never its Context or PendingIntent.
The exact pending reader's button stays reachable while paused; clicking checks
the two-minute deadline rather than needing a background timer to enable the UI.
Other attachments remain blocked until the pending request finishes. Replies
are fenced by a unique PendingIntent identity and fresh Android permission facts.
An accepted reply requests an ordinary scan, not another port-reset episode.

The class-11 attachment declaration lets Android offer its normal default-handler
choice, including CCID interfaces on composite devices. It neither bypasses the OS
permission dialog nor relaxes the existing refusal to reset composite devices.
Cold/warm attachment entry preserves saved Pause/share intent. Home/Readers show
pending or unconfirmed access; no extra timer, wake lock, Core API or paid retry is
introduced. Native Service/Activity/PendingIntent regression coverage uses synthetic
USB hardware; it is not physical disconnect, OEM durability or card acceptance.
Behavioral proof `a29d26b` / `39096747457` verified all five tests fail on the
withdrawn automatic-dispatch behavior and pass with the fix restored. The exact
proof is retained at `archive/2026-10-18/android-usb-access-qualified`.
Review corrections passed `1bf4bd7` / `39097903093`: three additional behavioral
reds, all eight restored flows green; tag
`archive/2026-10-18/android-usb-access-review-qualified` retains the proof.
Final `3ceada0` passed original review, normal Android `39099064731`, Go
`39099064725` and signed Android `39099884933`; merged as same-tree `3108bea`.
The authorized v178 phone update automatically requested its missing USB grant;
after the OS confirmation, ordinary scanning restored the original card and IMS200.
Actual Readers showed one identified reader and zero needing action. This is not
physical replug/default-handler persistence, endurance or paid-operation acceptance.

Both read and write transport failures during a read-only scan may qualify for
recovery. Opening/resetting is deferred during the client's call or SMS operation;
queued scans check the original owner before touching hardware. Reader I/O and
AKA remain serialized. No PIN/AKA command, SMS or dial is automatically replayed.
Healthy readers are checked, not reset. Unrecoverable physical/firmware faults
still need the displayed reconnect guidance, not a fabricated healthy state.

Three new `UsbRecoveryTest` regressions failed with the old ignored-event
behavior (same compiled API), then all seven policy cases passed after enabling
event recovery. They cover exhausted budgets, event coalescing/cooldown and
transient versus unsupported reset stages. Signed v84 / `fd8fc0b` passed the full
[Android workflow](https://github.com/lovitus/mdd-sim-gateway/actions/runs/36289241552)
and [Go workflow](https://github.com/lovitus/mdd-sim-gateway/actions/runs/36289239524).
Source/tree, archive digests, APK hash, stable signer and four native ABIs were
independently checked before one retained-data installation. Reports contain 19
JVM tests, 13 native fixtures on each API 28/35, and 219 scoped Core/agentlink race
cases without failures/skips; those counts do not describe the whole Go matrix.

Actual handset evidence: the exhausted reader received two new bounded attempts
after an ordinary background screen-off/wake event with the notification active.
Both attempts failed; unlock/foreground return then reidentified the original
card in the same App process, without replug or restart. Native Home/Readers and
Core independently showed the recovered card route and IMS/message readiness.
Pause stopped the service/notification; another sleep/wake added no USB activity,
and reopening the UI remained paused. Explicit resume restored the original
sharing/availability and again recovered the reader automatically. Final native
and Core checks agreed, with no active calls and no new paid call/SMS or PIN action.

This qualifies the event-rearm and stop-intent paths, not elimination of the
underlying intermittent transport fault: write timeout `-110` and one read `-12`
were retained. Kernel diagnostics were inaccessible; neither a hardware cause
nor kernel allocation pressure is proven. Deep-idle/battery durability remains open.

The implementation follows Android's existing USB permission/owned-connection
lifecycle, not a new USB stack: [USB host](https://developer.android.com/develop/connectivity/usb/host)
and [device-idle transitions](https://developer.android.com/reference/android/os/PowerManager#ACTION_DEVICE_IDLE_MODE_CHANGED).

### Bounded CCID packet reads

The CCID receiver now follows the endpoint-sized bulk-read and declared-length
assembly approach used by
[OpenEUICC's UsbCcidTransceiver](https://github.com/estkme-group/openeuicc/blob/1c70ca7a701adc0047c4d6c12579a9b072a3a244/app-common/src/main/java/im/angry/openeuicc/core/usb/UsbCcidTransceiver.kt).
The upstream is GPL-3.0. This is a small Java adaptation of its transport approach, not an import of its
TPDU, retry, voltage-selection or payload logging behavior. MDD retains its
existing five-second whole-response deadline, eight-extension limit, 65,536-byte
body bound and exact slot/sequence/type validation. Up to three leading zero
packets are consumed without resending any command. Negative native results
still fail immediately with their original errno; writes and reset policy do
not change.

The actual reader's bulk endpoint is 16 bytes. Previously each read requested up
to 65,546 bytes, including tiny slot-status responses. Endpoint-sized reads avoid
that large native allocation and do not require another short packet after a
complete full-packet CCID response. Retained -12/read and -110/write observations
justify this correction, but do not prove it fixes the underlying sleep/USB
fault. Two deterministic behavioral tests were red with the old oversized native
request restored (the API still compiled), then green with packet-sized reads.
They cover full/partial packets, leading zero packets, native allocation failure,
header/body bounds and original read failures. These are transport-model tests,
not physical USB evidence.

Signed v85 / `a1bf28b` passed
[workflow 36292625372](https://github.com/lovitus/mdd-sim-gateway/actions/runs/36292625372):
21 JVM tests, 13 native fixtures on each API 28/35 and 219 scoped Core/agentlink
race cases, without failures or skips. Source/tree, archive hashes, the unchanged
stable signer, non-debuggable manifest and four native ABIs were checked before
one retained-data install. Core and Provider were not redeployed.

Initial USB power-on still had one write `-110` timeout; the existing bounded reset
then reidentified the original card. Native Home/Readers agreed. The following
eight-minute background observation retained the same App process and foreground
service with no additional first-scan failure/reset. Final Core showed the same
card, current reader route and IMS/messaging readiness, unchanged desired lines
and no active calls/media. No replug, manual reset, paid call/SMS or PIN action was
performed. This is scoped recovery evidence, not proof the write fault is fixed.

The attempted seven-minute screen-off interval was interrupted by the phone waking
about 15.9 seconds after sleep; its final state was Awake/ACTIVE. It is not a
continuous screen-off, deep-idle or battery test. No screen-keeping app, network,
device-idle exemption or power setting was changed to force a pass. The App was
returned to Readers with saved availability/sharing intact; the observer exited.

A subsequent official Android device-idle check held deep `IDLE` with the screen
off for four minutes. App process, Agent generation, reader session and socket
connection were unchanged; the next Core heartbeat advanced and was fresh.
Cleanup first cleared the forced flag, then a motion event and authorized unlock
restored `ACTIVE` with the screen on. Actual native Readers and final Core agreed
on the same card and live route, with idle call/media owners and unchanged desired
state. No App restart, reader replug, battery exemption, persistent power/network
change, user-switch change or paid operation was used. This qualifies that bounded
deep-idle entry/exit, not long-duration availability, battery life or the original
write-timeout cause. The procedure follows
[Android's Doze testing guidance](https://developer.android.com/training/monitoring-device-state/doze-standby).

### Cellular incoming event dependency

The September 27 owner-assisted attempt reached the cellular modem and produced
missed-call history, but neither the native client nor the independent mobile
stream received an actionable incoming event. Core bound its existing cellular
event source inside `WithWebUI`, where the static page handler does not implement
it, instead of inside `WithCellularMedia`. The minimal correction moves that
binding; it changes no authentication, call lifetime, SIM fences or user intent.
There is no safe client-only substitute for the missing exact incoming event.

`TestCellularMediaIncomingReachesBrowserAndMobileStreams` exercises both real
WebSocket endpoints, with and without WebUI. All four cases failed with missing
incoming data before the correction and passed after it, including removal of
the ended event. Full GitHub workflows for `fd8fc0b` passed and the owner authorized
its Core-only production rollout. The running binary and offline backup hashes
were verified; unrelated processes, saved lines, notification settings and
configuration stayed unchanged. All connected Agent generations reconnected and
the maintenance lease was resumed. Source comparison against the old `8d0c4c6`
confirms only the three-line binding move
and its regression test changed in Go/Provider/WebUI. The Android preview is v84;
its event-recovery result above is separate from incoming-call acceptance. No
additional outgoing call or SMS was sent to investigate the incoming defect.

One actual owner-assisted incoming call reached both mobile/browser event streams
with matching event/card identity. Native Answer/Decline were visible, Answer was
clicked, and the owner confirmed two-way speech. Durable history records 45.944
answered seconds and a terminal end; subsequent native/Core checks were idle.
This qualifies incoming answer and speech connectivity, not audio quality.

The planned native Hang up was not exercised: an in-call screenshot timed out,
and the independent device fallback stopped the same App process. The first
readback was still active; later history/session readback confirmed the end.
In-call XML showed audio reconnecting; its cause is not established by the
screenshot timeout. Reopening the App restored saved availability/sharing and
the identified card. No automatic redial or paid SMS followed. Earlier outgoing
native-hangup evidence remains separate from this fallback-terminated attempt.

Call history now displays direction, peer, line name/number/card when present,
localized colored status and local time. Missing catalog details remain unknown;
the UI does not invent an immutable historical SIM snapshot.

Recent/history messages show peer, transport, time and body. Catalog names/numbers
are explicitly current configuration, not an immutable historical SIM snapshot.
Without a historical card ID, Reply requires choosing a current SIM and confirming
that new intent; with a trusted ID, the original card must still match. After any
draft replacement confirmation the exact selected identity is rechecked. Reply
fills the existing composer and never sends. Missing or changed identities are
not silently substituted; normal send confirmation and expected-card checks remain.
Submission receipts retain the original content and own-number snapshot in the
existing encrypted, bounded store. Under its existing byte budget only resolved
local previews are evicted; unresolved payloads remain intact. Older already-purged
bodies are displayed only when an exact matching retained event supplies them.
Numbered submitted parts retain their part labels when displayed in old receipts;
missing parts are not silently reconstructed into an apparently complete message.
Submitted is not displayed as delivered. State text keeps its meaning and adds
green/amber/red distinctions across the existing native pages.

Failed SMS events retain their machine `state`, even when their event `kind` is
`submitted`. They display as red failures rather than successful submissions.
Checking the original local receipt records an observed failure without inferring
that no multipart segment was delivered; the payload remains unresolved and no
automatic resend is introduced. Dispatch errors retain bounded gateway code,
layer and detail in the existing encrypted receipt and native notice. Previously
discarded error details cannot be reconstructed from history that lacks them.
Field evidence reproduced `kind=submitted, state=failed` and an omitted gateway
reason. The existing CI suite and read-only physical history inspection qualify
this presentation fix; no new automated red/green test is claimed. This change
does not repair carrier registration, location rejection or incoming-call routing.

A later real send received SIP acceptance followed by `delivery/failed`, RP cause
38 (`network out of order`). The native local receipt incorrectly remained
submitted, while history rendered the delivery event as a separate row without
the original recipient/body. The client now adapts the existing WebUI
`historyAdapter.js` correlation: exact line, transport, message ID and part attach
the latest delivery report to its submission. Orphan reports remain visible when
an older submission page has not been loaded; raw events are not changed.
The original account-scoped encrypted receipt also observes failed delivery
events after submission. A late submission response cannot erase that failure.
Existing snapshots/history provide the observations, without another polling loop
or automatic send. Repeated unchanged events do not cause storage writes.

The two focused journal regressions both failed on `02eeb2d` with incorrect
`submitted`/`unknown` states and passed after the fix. That one-time Java check
used the real journal/JSON code and unused dependency traps, not Android, TLS or
carrier mocks presented as physical acceptance. Normal GitHub tests still qualify
the full App. The physical pre-fix event remains available for read-only UI
qualification of the new signed APK; no additional paid SMS is needed. RP cause
38 is an observed network receipt, not proof of its underlying cause or successful
delivery, and the authorized one-shot attempt has been consumed.

Pre-fix physical evidence: a subsequent call cleared to a generic no-call notice
without a new carrier history entry; message records omitted own-SIM information
and reply actions, and successful local receipts discarded their body. These are
observed UI/receipt defects, not proof of the unavailable original audio failure
cause. This follow-up changes no Core or Provider code. Existing CI and physical
UI checks must qualify the candidate; no extra paid call/SMS is implied by them.

- Native Home/Calls/Messages/Readers/Settings screens, QR setup, exact line/route selection, generic private notifications, pause, safe diagnostic share and battery-settings guidance.
- USB host CCID **APDU-level, slot 0** readers (up to eight). Active-profile ICCID/IMSI/EF-AD reading and fixed USIM/ISIM AKA; no general APDU tunnel, PIN guessing, profile download, arbitrary card mutation or eSIM deletion. Interrupt changes invalidate the session generation; identity is re-read before AKA. TPDU-only readers and inaccessible/locked cards are not advertised as ready.
- OMAPI uses Android's standard access-controlled logical channel. Many devices/cards do not authorize ordinary applications; these are clearly unavailable. No root, hidden APIs, carrier-privilege bypass or misleading embedded-eSIM promise.
- Server VoWiFi and cellular-modem call paths use the existing exact-SIM leases, canary checks, operation IDs, guards, PCM protocol and resume tickets. Native AudioRecord/AudioTrack, audio focus, echo/noise effects when present, mute, speaker and DTMF. Mic starts only from visible Call/Answer with permission and an active foreground service. No emergency/location-service claim.
- Remote SMS send once and latest-50 message events. A durable pending operation marker precedes dispatch; network loss does not queue/resend a paid operation. Incoming notifications do not display message content on the lock screen. Initial historical SMS are displayed, not all re-notified.
- A phone-installed SIM uses **Android's system dialer**; its inbound cellular calls remain with the system phone app. An OTG eSIM reader has no radio: use server VoWiFi for its calls/SMS. This preview does not bridge the phone's own modem/SMS or provide host cellular forwarding.

## Sessions, power and recovery

### Current qualification boundary

The owner confirmed two-way speech on the resumed incoming modem call. Together
with the separately recorded outgoing voice, self-SMS, history/Reply, five native
pages and bounded recovery cases, this supplies scoped preview acceptance, not a
claim that every carrier or hardware permutation is qualified. The current APK
and minimal Core fixes are deployed; draft PRs still require owner review.

Actual Wi-Fi/cellular-data handover remains untested. On September 27 the owner
made extreme network-switching validation non-blocking for the main workflow;
a phone-native data SIM is not a prerequisite for continued delivery. This does
not remove ordinary automatic reconnection or session recovery, whose existing
physical evidence is retained. Long-duration USB/OEM/battery qualification and
the historical write timeout cause remain unverified and are deferred from this
preview's delivery gate under ANDROID_PREVIEW_CLOSE; short samples do not close
them. A new reproducible main-flow failure still warrants investigation.

Cookie/CSRF sessions slide through existing Core validation. Expired administrator sessions can renew using remembered encrypted login, without enabling availability or reader sharing. Rejected passwords, certificate identity failures and revoked reader credentials require user action. Reader enrollment is distinct from the administrator session. NetworkCallback changes replace sockets; epoch guards reject stale callbacks. Reconnect uses capped jittered backoff without an attempt limit and never redials/resubmits messages.

A bounded physical QA check exercised invalid JSON after a snapshot, unknown
message type, unsupported schema and heartbeat-before-snapshot against a local
synthetic TLS peer. All four connections closed and recovered automatically;
the fifth valid snapshot restored native online state in the same App process.
This used the retained CI QA `f627204`; its relevant Link control flow is unchanged
in `a1bf28b` except diagnostic recording. It is scoped recovery evidence, not a
fresh full-v85 or carrier test. Reader sharing stayed off; prior encrypted QA
state was restored byte-for-byte, QA stopped, and temporary resources removed.
Earlier locked/autofill/save-password setup failures remain separate from the
completed cases. No password-manager setting, production configuration or paid
operation was changed. Existing isolated-Core restart evidence separately covers
automatic remembered-login renewal, not a natural twelve-hour expiry experiment.

Twenty-five retained production readbacks now span about 155 minutes on v85 with
the same Agent process generation, reader session and identified card, fresh
heartbeats and unchanged desired catalog. Five control-connection timestamps
appear across the interval, including the Core rollout; installed and final App
PIDs match. This is sampled continuity/recovery, not gap-free monitoring, overnight
endurance or measured battery life. A final read-only history request returned
the same ten event IDs for this reader's line as the earlier post-rollout snapshot,
without a new SMS or replay. It does not directly qualify Telegram or future
carrier delivery. The final black screenshot and empty filtered USB log are not
positive UI or error-free evidence.

One subsequent eight-minute background sample retained the same v85 process,
reader/card, foreground service and desired state. App-UID CPU increased by
6.999 seconds with no foreground-activity time or wake-lock-stat change. This is
a scoped runtime-cost measurement, not measured battery life. Wi-Fi accounting
also increased by about 19 MB received. A separate read-only mobile stream sample
found roughly 150 KB snapshots every three seconds with only readiness
`received_at`/`expires_at` changing. The old digest therefore defeated
unchanged-state suppression on live health updates. The current Core candidate
excludes only those two readiness receipt clocks from a copied comparison, not
from the transmitted snapshot or shared cache. Actual freshness, producer/card
identity, observation sequence, incoming calls and SMS changes remain significant;
authentication and the heartbeat cadence are unchanged. A real WebSocket/replay
regression and the semantic-change matrix both failed with normalization removed,
then passed with race detection after restoration. The first WebSocket attempt
had an incomplete catalog fixture and is not counted as defect reproduction.
Full Go workflow `36298445701` passed at `b6f3a4c`. Its verified Core was deployed
with idle/maintenance guards and a checked rollback backup; unrelated processes,
six Agent generations, desired lines and notifications were preserved. The real
post-rollout stream sent one initial snapshot and two heartbeats in 65 seconds,
with no timestamp-only snapshot. Stable v85 then received about 0.01 MB in two
background minutes and used 151 ms of CPU, versus about 19 MB and 6.999 CPU seconds
in the prior eight-minute sample. Counters are rounded; these are scoped runtime
and traffic measurements, not a laboratory power or all-day battery qualification.
Actual Home/Readers and final Core confirmed the same card, online state and idle
call/media ownership. A later short reader-link reconnect remains recorded; no
gap-free socket uptime is claimed. No power setting, client intent, APK, Provider,
desktop Agent or paid operation changed. Temporary collectors and sessions ended.

Observer-only mode receives changed snapshots plus a 30-second heartbeat rather than polling the whole desktop page. Core shares a one-second read cache, limits Provider concurrency to eight and a two-second deadline, and caps mobile presentation at 128 lines / 50 messages with an explicit incomplete flag. Existing routes remain available through gateway management for larger installations.

Reader mode must satisfy the current Core 10-second health interval; unchanged topology is omitted. No idle wake lock, exact alarm, heartbeat restart watchdog or automatic boot activation. A bounded partial wake lock is used only during a call. Pause stops links and sharing. After force-stop or reboot, open the app to resume. Android Doze/OEM power management may still delay inbound delivery despite a visible foreground notification. This is **not** a claim of guaranteed 24/7 reachability or measured battery life. Physical screen-off evidence retains its recorded limits; extreme cellular-handover validation is unverified and owner-designated non-blocking, not a main-flow release gate.

Call transport recovery resumes the same lease/ticket within a bounded window. It never acquires another paid call after failure. If media cannot recover, close audio and rely on existing server guards; keep the unknown call visible for explicit status checks/hangup. Process death follows browser-equivalent semantics: no persistent call owner is restored. After reopening, use Call history. This client does not require PR #8 pairing, call recovery, receipt or message-sync endpoints.

## Build, tests and release

Pinned build: JDK 17, Gradle 8.13, Android Gradle Plugin 8.11.1, compile/target SDK 36,
NDK r30 (`30.0.16248370`). From repo root:

```sh
gradle -p android-agent --no-daemon testDebugUnitTest lintDebug assembleDebug assembleDebugAndroidTest
# Connected emulator/device (captures 14 Light/Dark PNGs to /data/local/tmp/mdd-screens/):
gradle -p android-agent --no-daemon connectedDebugAndroidTest
```

Only GitHub-hosted workflows run the commands above for delivery. The workflow
also runs Core/Provider/native-core tests (`go -C android-agent/native-core test -race ./...`,
`go -C providers/vowifi-go test -race ./...`) and builds an installable, **non-debuggable stable-preview-signed**
APK, verifies its signature/manifest and retains checksums, test reports, and `android-screens/` Light/Dark PNG captures. Unit tests exercise `UsbReaderArbiter` concurrency/barriers/detach, `UsbPreferences` API 29+ pre-permission safety & zero-idle-write caching, `LocalEsimController` LPA/IMEI & `LocalEsimNotificationStore` persistence, unified state projection, TLS pin mismatch/redirect refusal, same-origin paths, QR validation, call/SMS identities, CCID framing/bounds, fixed APDUs and jitter. Instrumentation exercises offline eSIM + local VoWiFi (`UiJourneyOfflineEsimTest`), online unified resources/calls/SMS (`UiJourneyOnlineUnifiedTest`), dual-mode USB switching/busy guards (`UiJourneyDualModeUsbTest`), native setup, Keystore and real Android audio callbacks/canary/reconnect on a local TLS fixture, not a carrier.

Authorized workflow dispatches use the existing stable preview signing identity; pull-request builds do not receive its secrets. Never uninstall a differently signed installed app to bypass verification. Do not install with real administrator credentials on untrusted devices. Field compatibility, notification delivery and battery acceptance remain separate from the build.

Only `android-preview-v<version>` tags publish a prerelease, after the existing
API28/35, Core and signed-APK checks. `versionCode` remains this same workflow's
run number; the publisher rejects values not newer than delivered v178 or any
previous public preview. Dispatch on main builds a signed candidate without publishing.
