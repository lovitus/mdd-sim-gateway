import assert from 'node:assert/strict'
import {
  buildDesktopLineOptions,
  buildDesktopLineTechDetails,
  compactDesktopAgentName,
  createDesktopBridge,
  describeDesktopCallOutcome,
  describeDesktopConversationStatus,
  describeDesktopLineIdentity,
  desktopHostedBadge,
  desktopLineSelectionKey,
  enrichDesktopLineFromPeers,
  evaluateDesktopSmsSendGuard,
  extractVerificationCode,
  findDesktopCallBackfillLine,
  formatDesktopCompactVersion,
  formatDesktopReadableLineSummary,
  formatDesktopSmsStateLabel,
  formatDesktopTransportLabel,
  humanizeDesktopLineBlocker,
  isDesktopHostOnlyLine,
  isDesktopLineReady,
  isReadableDesktopHostLabel,
  parseDesktopRoute,
  reconcileDesktopDialLineSelection,
  resolveDesktopCallMode,
  resolveDesktopConversationFilterKey,
  resolveDesktopRecordLine,
  resolveDesktopSmsLineFilterSync,
  resolveDesktopSmsMessageState,
} from '../src/mdd/desktop/desktopBridge.js'
import {
  deriveLocalModemGuide,
  deriveLocalReaderGuide,
  humanizeCoreBlockedSummary,
  isLikelyOverseasCard,
  signalPercentToBars,
} from '../src/mdd/desktop/cardLifecycle.js'

// 1. Route sanitization
assert.equal(parseDesktopRoute('#calls'), 'calls')
assert.equal(parseDesktopRoute('proxypool'), 'proxypool')
assert.equal(parseDesktopRoute('#../evil'), 'overview')
assert.equal(parseDesktopRoute(''), 'overview')

// 2. OTP extraction
assert.equal(extractVerificationCode('【Apple】您的验证码是 849201，5分钟内有效'), '849201')
assert.equal(extractVerificationCode('Your verification code is 7319. Do not share.'), '7319')
assert.equal(extractVerificationCode('529104 is your login OTP'), '529104')
assert.equal(extractVerificationCode('Hello, call me back later at noon'), '')

// 3. Bridge CSRF injection, SSE lifecycle, and zero-leak teardown on released / dispose
const requests = []
let createdES = null
class FakeEventSource {
  constructor(url) {
    this.url = url
    this.closed = false
    this.listeners = new Map()
    createdES = this
  }
  addEventListener(name, fn) {
    if (!this.listeners.has(name)) this.listeners.set(name, [])
    this.listeners.get(name).push(fn)
  }
  emit(name, payload = {}) {
    for (const fn of this.listeners.get(name) || []) fn(payload)
  }
  close() {
    this.closed = true
  }
}

const receivedStates = []
let releasedCount = 0
const statusTrail = []

const fakeFetch = async (url, init = {}) => {
  requests.push({ url, init })
  if (url === '/api/desktop/bootstrap') {
    return {
      ok: true,
      status: 200,
      json: async () => ({
        ok: true,
        generation: 7,
        csrf_token: 'csrf-secret-hex-123',
        initial_route: 'readers',
        state: { revision: 1, gate: { state: 'ready' } },
      }),
    }
  }
  return {
    ok: true,
    status: 200,
    json: async () => ({ ok: true, state: { revision: 2, gate: { state: 'ready' } } }),
  }
}

const bridge = createDesktopBridge({
  fetchImpl: fakeFetch,
  EventSourceImpl: FakeEventSource,
  onState: st => receivedStates.push(st),
  onReleased: () => { releasedCount += 1 },
  onConnectionChange: st => statusTrail.push(st),
})

const boot = await bridge.start()
assert.equal(boot.generation, 7)
assert.equal(bridge.getCsrfToken(), 'csrf-secret-hex-123')
assert.equal(bridge.isStreamOpen(), true)
assert.equal(createdES.url, '/api/desktop/events')
assert.equal(receivedStates.length, 1)

// Mutating POST attaches exact CSRF header & same-origin credentials
await bridge.request('/ui/state', { body: { route: 'calls', busy: true } })
const postReq = requests.find(r => r.url === '/api/desktop/ui/state')
assert.ok(postReq, 'expected POST /api/desktop/ui/state')
assert.equal(postReq.init.headers['X-MDD-Desktop-CSRF'], 'csrf-secret-hex-123')
assert.equal(postReq.init.credentials, 'same-origin')

// SSE push updates state
createdES.emit('open')
createdES.emit('state', { data: JSON.stringify({ revision: 3, gate: { state: 'ready' } }) })
assert.equal(receivedStates.at(-1).revision, 3)

// Server released event closes EventSource cleanly
createdES.emit('released')
assert.equal(createdES.closed, true)
assert.equal(bridge.isStreamOpen(), false)
assert.equal(releasedCount, 1)

// Dispose aborts cleanly and blocks subsequent mutations
bridge.dispose()
await assert.rejects(() => bridge.request('/ui/state', { body: { route: 'overview' } }))
assert.ok(statusTrail.includes('closed'))

// 4. Card Lifecycle Guide (SimHubX / MDD VoWiFi 5-stage + Cellular 4-stage)
assert.deepEqual(isLikelyOverseasCard('8944300123456789012', '234301234567890'), { overseas: true, regionHint: '英国 (UK)' })
assert.deepEqual(isLikelyOverseasCard('8986001234567890123', '460001234567890'), { overseas: false, regionHint: '中国大陆 (CN)' })
assert.equal(signalPercentToBars(null), 0)
assert.equal(signalPercentToBars(0), 0)
assert.equal(signalPercentToBars(18), 1)
assert.equal(signalPercentToBars(55), 3)
assert.equal(signalPercentToBars(92), 5)
assert.equal(humanizeCoreBlockedSummary('vowifi_disabled, egress_not_ready'), 'VoWiFi 未启用（点击右侧“启动”） · 出口代理未就绪')

// 4a. Local reader stopped with overseas card + direct egress => advisory warning without blocking start
const gOverseasDirect = deriveLocalReaderGuide(
  {
    reader_name: 'Alcorlink USB Smart Card Reader',
    sharing_mode: 'local',
    card_present: true,
    effective_card_id: '8944300123456789012',
    observed_imsi: '234301234567890',
    bound_proxy_id: 'direct',
    effective_proxy_label: '直连（本机网络/VPN）',
    effective_imei: '358240056438096',
    vowifi_state: 'stopped',
  },
  { profiles: [{ id: 'p1', name: 'UK-London' }] },
  {},
  [],
)
assert.equal(gOverseasDirect.overallTone, 'warn')
assert.equal(gOverseasDirect.pillLabel, '待启动 VoWiFi')
assert.equal(gOverseasDirect.primaryAction.id, 'start_vowifi')
assert.equal(gOverseasDirect.secondaryAction.id, 'open_proxypool')
assert.equal(gOverseasDirect.steps.length, 5)
assert.equal(gOverseasDirect.steps[0].status, 'done')
assert.equal(gOverseasDirect.steps[1].status, 'warn')
assert.ok(gOverseasDirect.diagnosis && gOverseasDirect.diagnosis.layerLabel === '海外卡直连提示')

// 4b. Local reader stopped with bound proxy => ready-to-start without direct advisory
const gBoundProxy = deriveLocalReaderGuide(
  {
    reader_name: 'Alcorlink USB Smart Card Reader',
    sharing_mode: 'local',
    card_present: true,
    effective_card_id: '8944300123456789012',
    bound_proxy_id: 'p1',
    effective_proxy_label: 'UK-London',
    effective_imei: '358240056438096',
    vowifi_state: 'stopped',
  },
  { profiles: [{ id: 'p1', name: 'UK-London' }] },
  {},
  [],
)
assert.equal(gBoundProxy.steps[1].status, 'done')
assert.equal(gBoundProxy.diagnosis, null)
assert.equal(gBoundProxy.primaryAction.id, 'start_vowifi')

// 4c. Local reader starting mid-handshake (aka_auth & ims_registering)
const gAKA = deriveLocalReaderGuide({
  sharing_mode: 'local',
  card_present: true,
  effective_card_id: '8944300123456789012',
  bound_proxy_id: 'p1',
  effective_proxy_label: 'UK-London',
  vowifi_state: 'starting',
  vowifi_stage: 'aka_auth',
})
assert.equal(gAKA.overallTone, 'busy')
assert.equal(gAKA.steps[2].status, 'active')
assert.equal(gAKA.steps[3].status, 'pending')

// 4d. Local reader retrying on IMS SIP 403 => step 3 (tunnel) done, step 4 (IMS) warn, layer diagnostic present
const gIMSFail = deriveLocalReaderGuide({
  sharing_mode: 'local',
  card_present: true,
  effective_card_id: '8944300123456789012',
  bound_proxy_id: 'p1',
  vowifi_state: 'retrying',
  vowifi_stage: 'backoff',
  vowifi_error_layer: 'ims_sip',
  vowifi_sip_code: 403,
  vowifi_attempt: 2,
  vowifi_detail: 'SIP 403 Forbidden',
})
assert.equal(gIMSFail.overallTone, 'warn')
assert.equal(gIMSFail.steps[2].status, 'done')
assert.equal(gIMSFail.steps[3].status, 'warn')
assert.equal(gIMSFail.diagnosis.layerLabel, 'IMS / SIP 注册层')
assert.equal(gIMSFail.primaryAction.id, 'reconnect_vowifi')

// 4e. Local reader registered => all 5 steps done, needsAttention=false
const gReady = deriveLocalReaderGuide({
  sharing_mode: 'local',
  card_present: true,
  effective_card_id: '8944300123456789012',
  bound_proxy_id: 'p1',
  effective_proxy_label: 'UK-London',
  vowifi_state: 'registered',
  vowifi_stage: 'ready',
  vowifi_tunnel_ip: '10.9.8.7',
  vowifi_pdn_family: 'v6',
  vowifi_sip_code: 200,
})
assert.equal(gReady.overallTone, 'ok')
assert.equal(gReady.needsAttention, false)
assert.ok(gReady.steps.every(s => s.status === 'done'))
assert.equal(gReady.primaryAction.id, 'go_calls')

// 4f. Shared mode without Core login => guides switching to local or logging in
const gSharedNoCore = deriveLocalReaderGuide(
  { sharing_mode: 'shared', card_present: true, effective_card_id: '8944300123456789012' },
  {},
  { authenticated: false },
  [],
)
assert.equal(gSharedNoCore.overallTone, 'warn')
assert.equal(gSharedNoCore.primaryAction.id, 'switch_local')
assert.equal(gSharedNoCore.secondaryAction.id, 'open_login')

// 4g. Local cellular modem 4-stage readiness (searching -> home -> denied)
const mSearching = deriveLocalModemGuide({
  equipment_id: '359900012345678',
  condition: 'ready',
  sim_state: 'ready',
  pin_state: 'not_required',
  registration: 'searching',
  signal_percent: 40,
  software_radio: 'on',
  hardware_radio: 'on',
  data_guard: { wfp_enforced: true, quarantine_active: true },
})
assert.equal(mSearching.overallTone, 'busy')
assert.equal(mSearching.signalBars, 2)
assert.equal(mSearching.steps[2].status, 'active')
assert.equal(mSearching.needsAttention, true)

const mHome = deriveLocalModemGuide({
  equipment_id: '359900012345678',
  condition: 'ready',
  sim_state: 'ready',
  pin_state: 'not_required',
  registration: 'home',
  operator_name: 'EE',
  signal_percent: 85,
  software_radio: 'on',
  hardware_radio: 'on',
  voice_ready: true,
  sms_ready: true,
  data_guard: { wfp_enforced: true, quarantine_active: true },
})
assert.equal(mHome.overallTone, 'ok')
assert.equal(mHome.signalBars, 5)
assert.equal(mHome.wfpHealthy, true)
assert.equal(mHome.needsAttention, false)
assert.ok(mHome.steps.every(s => s.status === 'done'))

// Capability-only SMS (AT.SMS=false) & failed live WFP guard read must NOT show green isolation or SMS-ready
const mCapOnlyAndGuardErr = deriveLocalModemGuide({
  equipment_id: '359900012345678',
  condition: 'ready',
  sim_state: 'ready',
  pin_state: 'not_required',
  registration: 'home',
  operator_name: 'EE',
  signal_percent: 70,
  software_radio: 'on',
  hardware_radio: 'on',
  voice_ready: true,
  sms_ready: false,
  sms_capable: true,
  data_guard: { wfp_enforced: true, quarantine_active: false, last_error: 'wfp_probe_failed' },
})
assert.equal(mCapOnlyAndGuardErr.overallTone, 'err')
assert.equal(mCapOnlyAndGuardErr.wfpHealthy, false)
assert.equal(mCapOnlyAndGuardErr.needsAttention, true)
assert.equal(mCapOnlyAndGuardErr.steps[3].status, 'err')
assert.ok(mCapOnlyAndGuardErr.steps[3].caption.includes('短信待 AT 就绪'))
assert.ok(mCapOnlyAndGuardErr.steps[3].caption.includes('WFP 隔离异常'))

const mDenied = deriveLocalModemGuide({
  equipment_id: '359900012345678',
  sim_state: 'ready',
  registration: 'denied',
  software_radio: 'on',
  hardware_radio: 'on',
  data_guard: { wfp_enforced: true, quarantine_active: true },
})
assert.equal(mDenied.overallTone, 'err')
assert.equal(mDenied.steps[2].status, 'err')

const mPUKDegraded = deriveLocalModemGuide({
  equipment_id: '359900012345678',
  condition: 'degraded',
  sim_state: 'locked',
  pin_state: 'puk_required',
  registration: 'unregistered',
  software_radio: 'on',
  hardware_radio: 'on',
  data_guard: { wfp_enforced: true, quarantine_active: true },
})
assert.equal(mPUKDegraded.overallTone, 'err')
assert.equal(mPUKDegraded.steps[0].status, 'warn')
assert.equal(mPUKDegraded.steps[1].status, 'err')
assert.equal(mPUKDegraded.steps[1].caption, 'PUK 已锁定')
assert.equal(mPUKDegraded.needsAttention, true)

// USB/IP raw_source_active with failed live WFP guard MUST NOT claim host isolation complete
const mRawFailedGuard = deriveLocalModemGuide({
  equipment_id: '359900012345678',
  raw_source_active: true,
  data_guard: { wfp_enforced: false, quarantine_active: false, last_error: 'wfp_probe_failed' },
})
assert.equal(mRawFailedGuard.overallTone, 'err')
assert.equal(mRawFailedGuard.wfpHealthy, false)
assert.equal(mRawFailedGuard.needsAttention, true)
assert.equal(mRawFailedGuard.steps[3].status, 'err')
assert.ok(mRawFailedGuard.steps[3].caption.includes('WFP 隔离异常'))

const mRawHealthyGuard = deriveLocalModemGuide({
  equipment_id: '359900012345678',
  raw_source_active: true,
  data_guard: { wfp_enforced: true, quarantine_active: true },
})
assert.equal(mRawHealthyGuard.overallTone, 'ok')
assert.equal(mRawHealthyGuard.wfpHealthy, true)
assert.equal(mRawHealthyGuard.needsAttention, false)
assert.equal(mRawHealthyGuard.steps[3].status, 'done')

// Round-4 Finding #4: stale_runtime_switching MUST NOT fall through to "SIM ready"
const gStaleBlocked = deriveLocalReaderGuide(
  {
    reader_name: 'Alcorlink USB Smart Card Reader',
    sharing_mode: 'local',
    card_present: true,
    effective_card_id: '8944300999999999999',
    bound_proxy_id: 'p1',
    effective_proxy_label: 'UK-London',
    effective_imei: '358240056438096',
    vowifi_state: 'stopped',
    vowifi_code: 'stale_runtime_switching',
    vowifi_error_layer: 'call_lease',
    vowifi_detail: '旧 SIM 会话尚未释放：当前存在进行中、正在建立或未确认挂断的本机通话',
  },
  { profiles: [{ id: 'p1', name: 'UK-London' }] },
  {},
  [],
)
assert.equal(gStaleBlocked.overallTone, 'err')
assert.equal(gStaleBlocked.pillLabel, '旧卡会话阻塞切换')
assert.equal(gStaleBlocked.primaryAction.id, 'go_calls')
assert.equal(gStaleBlocked.steps[2].status, 'err')
assert.ok(gStaleBlocked.diagnosis && gStaleBlocked.diagnosis.detail.includes('旧 SIM 会话尚未释放'))

const gStaleSwitching = deriveLocalReaderGuide(
  {
    reader_name: 'Alcorlink USB Smart Card Reader',
    sharing_mode: 'local',
    card_present: true,
    effective_card_id: '8944300999999999999',
    bound_proxy_id: 'p1',
    effective_proxy_label: 'UK-London',
    effective_imei: '358240056438096',
    vowifi_state: 'stopped',
    vowifi_code: 'stale_runtime_switching',
    vowifi_detail: '正在清理上一张 SIM 卡的旧 VoWiFi 会话…',
  },
  { profiles: [{ id: 'p1', name: 'UK-London' }] },
  {},
  [],
)
assert.equal(gStaleSwitching.overallTone, 'busy')
assert.equal(gStaleSwitching.pillLabel, '正在释放旧卡会话')
assert.equal(gStaleSwitching.steps[2].status, 'active')
assert.ok(gStaleSwitching.diagnosis && gStaleSwitching.diagnosis.detail.includes('旧 VoWiFi 会话'))

// Round-5 Finding #5: stale_runtime_switching blocked MUST still surface refusal detail & go_calls
// even when replacement SIM requires PIN or has not yet reported ICCID.
const gStaleBlockedWithPIN = deriveLocalReaderGuide(
  {
    reader_name: 'Alcorlink USB Smart Card Reader',
    sharing_mode: 'local',
    card_present: true,
    effective_card_id: '8944300999999999999',
    observed_pin_state: 'pin_required',
    vowifi_state: 'stopped',
    vowifi_code: 'stale_runtime_switching',
    vowifi_error_layer: 'call_lease',
    vowifi_detail: '旧 SIM 会话尚未释放：存在活跃通话租约',
  },
  { profiles: [] },
  {},
  [],
)
assert.equal(gStaleBlockedWithPIN.overallTone, 'err')
assert.equal(gStaleBlockedWithPIN.pillLabel, '旧卡会话阻塞切换')
assert.equal(gStaleBlockedWithPIN.primaryAction.id, 'go_calls')
assert.equal(gStaleBlockedWithPIN.secondaryAction.id, 'unlock_pin')
assert.ok(gStaleBlockedWithPIN.diagnosis && gStaleBlockedWithPIN.diagnosis.detail.includes('旧 SIM 会话尚未释放'))

const gStaleBlockedNoICCID = deriveLocalReaderGuide(
  {
    reader_name: 'Alcorlink USB Smart Card Reader',
    sharing_mode: 'local',
    card_present: true,
    effective_card_id: '',
    vowifi_state: 'stopped',
    vowifi_code: 'stale_runtime_switching',
    vowifi_error_layer: 'call_lease',
    vowifi_detail: '旧 SIM 会话尚未释放：存在未核销通话锁',
  },
  { profiles: [] },
  {},
  [],
)
assert.equal(gStaleBlockedNoICCID.overallTone, 'err')
assert.equal(gStaleBlockedNoICCID.primaryAction.id, 'go_calls')
assert.equal(gStaleBlockedNoICCID.secondaryAction.id, 'read_sim')
assert.ok(gStaleBlockedNoICCID.diagnosis && gStaleBlockedNoICCID.diagnosis.detail.includes('旧 SIM 会话尚未释放'))

// Round-5 Finding #2: Open local SMS compose draft MUST NOT silently adopt replacement SIM B,
// and legacy historical local thread with empty card_id MUST be blocked from replying.
const localLineA = {
  source: 'local',
  line_id: 'local:Reader0',
  card_id: '8944300111111111111',
  session_generation: 'sess-a',
  enabled: true,
  vowifi_ready: true,
  vowifi_sms: true,
}
const localLineB = {
  source: 'local',
  line_id: 'local:Reader0',
  card_id: '8944300222222222222',
  session_generation: 'sess-b',
  enabled: true,
  vowifi_ready: true,
  vowifi_sms: true,
}
const draftKeyA = desktopLineSelectionKey(localLineA)
assert.notEqual(draftKeyA, desktopLineSelectionKey(localLineB))
assert.equal(
  evaluateDesktopSmsSendGuard({ composeNew: true, composeLineKey: draftKeyA, lines: [localLineA] }).blocked,
  false,
)
const draftAfterSwap = evaluateDesktopSmsSendGuard({ composeNew: true, composeLineKey: draftKeyA, lines: [localLineB] })
assert.equal(draftAfterSwap.blocked, true)
assert.ok(draftAfterSwap.reason.includes('替换 SIM'))

const legacyEmptyCardReply = evaluateDesktopSmsSendGuard({
  composeNew: false,
  activeConvo: { source: 'local', line_id: 'local:Reader0', card_id: '', peer: '+447700900123' },
  lines: [localLineB],
})
assert.equal(legacyEmptyCardReply.blocked, true)
assert.ok(legacyEmptyCardReply.reason.includes('缺少原始 SIM ICCID'))

const disabledStaleReply = evaluateDesktopSmsSendGuard({
  composeNew: false,
  activeConvo: { source: 'local', line_id: 'local:Reader0', card_id: '8944300111111111111', peer: '+447700900123' },
  lines: [{ ...localLineA, enabled: false, vowifi_ready: false, vowifi_sms: false }],
})
assert.equal(disabledStaleReply.blocked, true)
assert.ok(disabledStaleReply.reason.includes('旧卡会话已停用'))

// Desktop softphone call mode auto-sync for 4G-only, VoWiFi-only, dual-ready, unready, and local lines.
assert.equal(
  resolveDesktopCallMode({ source: 'core', line_id: '6', vowifi_ready: false, cellular_call: true }, 'vowifi'),
  'cellular',
)
assert.equal(
  resolveDesktopCallMode({ source: 'core', line_id: '7', vowifi_ready: true, cellular_call: false }, 'cellular'),
  'vowifi',
)
assert.equal(
  resolveDesktopCallMode({ source: 'core', line_id: '8', vowifi_ready: true, cellular_call: true }, 'cellular'),
  'cellular',
)
assert.equal(
  resolveDesktopCallMode({ source: 'core', line_id: '8', vowifi_ready: true, cellular_call: true }, 'vowifi'),
  'vowifi',
)
assert.equal(
  resolveDesktopCallMode({ source: 'core', line_id: '9', vowifi_ready: false, cellular_call: false }, 'cellular'),
  'cellular',
)
assert.equal(
  resolveDesktopCallMode({ source: 'local', line_id: 'local:Reader0', vowifi_ready: true, cellular_call: false }, 'cellular'),
  'vowifi',
)
assert.equal(resolveDesktopCallMode(null, 'cellular'), 'vowifi')

// Call-history backfill MUST match (source, line_id) and never cross Core vs local namespace.
const collidingLines = [
  { source: 'core', line_id: 'local:Reader0', vowifi_ready: false, cellular_call: true },
  { source: 'local', line_id: 'local:Reader0', vowifi_ready: true, cellular_call: false },
]
const localBackfill = findDesktopCallBackfillLine(
  { source: 'local', line_id: 'local:Reader0', transport: 'vowifi' },
  collidingLines,
)
assert.equal(localBackfill?.source, 'local')
const coreBackfill = findDesktopCallBackfillLine(
  { source: 'core', line_id: 'local:Reader0', transport: 'cellular' },
  collidingLines,
)
assert.equal(coreBackfill?.source, 'core')
assert.equal(
  findDesktopCallBackfillLine({ line_id: 'local:Reader0', transport: 'vowifi' }, collidingLines),
  null,
)

// Phase 1A: evaluateDesktopSmsSendGuard fail-closed Core & HostedLine contracts.
// Regression: missing coreLine MUST return blocked:true (never blocked:false!).
const missingCoreReply = evaluateDesktopSmsSendGuard({
  composeNew: false,
  activeConvo: { source: 'core', line_id: 'gone-line', card_id: '8944100000000000009', transport: 'vowifi', peer: '+447700900123' },
  lines: [],
})
assert.equal(missingCoreReply.blocked, true)
assert.equal(missingCoreReply.line, null)

// Local line with voice ready but MessagingAvailable=false (vowifi_sms=false) MUST block SMS.
const voiceOnlyLocal = { ...localLineA, vowifi_ready: true, vowifi_sms: false }
assert.equal(
  evaluateDesktopSmsSendGuard({ composeNew: true, composeLineKey: desktopLineSelectionKey(voiceOnlyLocal), lines: [voiceOnlyLocal] }).blocked,
  true,
)
assert.equal(
  evaluateDesktopSmsSendGuard({
    composeNew: false,
    activeConvo: { source: 'local', line_id: voiceOnlyLocal.line_id, card_id: voiceOnlyLocal.card_id, peer: '+447700900123' },
    lines: [voiceOnlyLocal],
  }).blocked,
  true,
)

// HostedLine badge, fencing key, compose & reply guards
const hostedOnline = {
  source: 'core',
  line_id: 'hosted-win-1',
  name: 'London Desk SIM',
  card_id: '8944100000000000088',
  enabled: true,
  execution_mode: 'agent_hosted',
  management: 'host_only',
  provider_kind: 'windows_local_vowifi',
  host_agent_id: 'win-office',
  host_label: 'Office Win11',
  presence_state: 'online',
  sms_ready: true,
  vowifi_sms: true,
  execution_revision: 12,
}
assert.equal(isDesktopHostOnlyLine(hostedOnline), true)
assert.equal(desktopHostedBadge(hostedOnline), 'Hosted · Office Win11')
assert.equal(
  desktopHostedBadge({
    ...hostedOnline,
    host_agent_id: 'android-00001111-2222-4333-8444-555566667777',
    host_label: 'android-00001111-2222-4333-8444-555566667777',
  }),
  'Hosted · Android · 0000…7777',
)
assert.equal(isDesktopHostOnlyLine(localLineA), false)
assert.equal(desktopHostedBadge(localLineA), '')

const hostedKey = desktopLineSelectionKey(hostedOnline)
assert.equal(
  evaluateDesktopSmsSendGuard({ composeNew: true, composeLineKey: hostedKey, lines: [hostedOnline] }).blocked,
  false,
)
// Routine execution_revision heartbeat bump on the SAME (line_id, card_id, agent_hosted, host_agent_id)
// MUST keep the compose selection stable (handleSend still sends live expected_execution_revision to Core).
assert.equal(
  desktopLineSelectionKey({ ...hostedOnline, execution_revision: 13 }),
  hostedKey,
)
assert.equal(
  evaluateDesktopSmsSendGuard({
    composeNew: true,
    composeLineKey: hostedKey,
    lines: [{ ...hostedOnline, execution_revision: 13 }],
  }).blocked,
  false,
)
// Changing host_agent_id, card_id, or execution_mode MUST still invalidate the selection key and block!
for (const mutated of [
  { ...hostedOnline, host_agent_id: 'win-other-host' },
  { ...hostedOnline, card_id: '8944100000000000099' },
  { ...hostedOnline, execution_mode: 'core_managed', management: 'core_managed' },
]) {
  assert.notEqual(desktopLineSelectionKey(mutated), hostedKey)
  assert.equal(
    evaluateDesktopSmsSendGuard({ composeNew: true, composeLineKey: hostedKey, lines: [mutated] }).blocked,
    true,
  )
}
// SMS left-filter -> right-sender sync and delivery status helpers
assert.equal(resolveDesktopSmsLineFilterSync(''), '')
assert.equal(resolveDesktopSmsLineFilterSync('orphan:core:6::cellular'), '')
assert.equal(resolveDesktopSmsLineFilterSync(hostedKey), hostedKey)
assert.equal(resolveDesktopSmsMessageState({ kind: 'submitted', state: '', delivery_state: 'submitted' }), 'submitted')
assert.equal(resolveDesktopSmsMessageState({ kind: 'submitted', state: '', delivery_state: '' }), 'submitted')
assert.equal(resolveDesktopSmsMessageState({ kind: 'submitted', state: 'delivered', delivery_state: 'delivered' }), 'delivered')
assert.equal(resolveDesktopSmsMessageState({ kind: 'received', state: '' }), '')
assert.deepEqual(formatDesktopSmsStateLabel('pending'), { text: '发送中…', tone: 'warn' })
assert.deepEqual(formatDesktopSmsStateLabel('delivery_unknown'), { text: '回执未知', tone: 'warn' })
assert.deepEqual(
  describeDesktopConversationStatus({
    messages: [
      { kind: 'received', body: 'hi', observed_at: '2026-12-30T01:00:00Z' },
      { kind: 'submitted', body: 'reply', state: '', delivery_state: 'submitted', observed_at: '2026-12-30T01:01:00Z' },
    ],
  }),
  { text: '已发送', tone: '', error: '' },
)
assert.deepEqual(
  describeDesktopConversationStatus({
    messages: [
      { kind: 'submitted', body: 'fail', state: 'failed', error: 'host_offline', observed_at: '2026-12-30T01:02:00Z' },
    ],
  }),
  { text: '发送失败', tone: 'err', error: 'host_offline' },
)
assert.deepEqual(
  describeDesktopConversationStatus({
    messages: [
      { kind: 'submitted', body: 'ok', state: 'delivered', observed_at: '2026-12-30T01:02:00Z' },
      { kind: 'received', body: 'got it', observed_at: '2026-12-30T01:03:00Z' },
    ],
  }),
  { text: '', tone: '', error: '' },
)
// Hosted reply checks card_id mismatch, conflict, offline, and !sms_ready
assert.equal(
  evaluateDesktopSmsSendGuard({
    composeNew: false,
    activeConvo: { source: 'core', line_id: 'hosted-win-1', card_id: '8944100000000000088', transport: 'vowifi', peer: '+447700900123' },
    lines: [hostedOnline],
  }).blocked,
  false,
)
assert.equal(
  evaluateDesktopSmsSendGuard({
    composeNew: false,
    activeConvo: { source: 'core', line_id: 'hosted-win-1', card_id: '8944100000000000099', transport: 'vowifi', peer: '+447700900123' },
    lines: [hostedOnline],
  }).blocked,
  true,
)
for (const badHosted of [
  { ...hostedOnline, presence_state: 'conflict', sms_ready: false, vowifi_sms: false },
  { ...hostedOnline, presence_state: 'offline', sms_ready: false, vowifi_sms: false },
  { ...hostedOnline, presence_state: 'online', sms_ready: false, vowifi_sms: false, blocking_reason: 'ims_not_registered' },
]) {
  assert.equal(
    evaluateDesktopSmsSendGuard({
      composeNew: false,
      activeConvo: { source: 'core', line_id: 'hosted-win-1', card_id: '8944100000000000088', transport: 'vowifi', peer: '+447700900123' },
      lines: [badHosted],
    }).blocked,
    true,
  )
}

// Desktop Overview readiness consistency & presentation contracts (synthetic fixtures only)
{
  assert.equal(compactDesktopAgentName('Office Win11', 'win-agent-1', 'DESKTOP-01'), 'Office Win11')
  assert.equal(compactDesktopAgentName('android-00001111-2222-4333-8444-555566667777', 'android-00001111-2222-4333-8444-555566667777', 'pixel-test-host'), 'pixel-test-host')
  assert.equal(compactDesktopAgentName('', 'android-00001111-2222-4333-8444-555566667777'), 'Android · 0000…7777')
  assert.equal(compactDesktopAgentName('', 'agent-shadow-1111222233334444'), 'Agent · 1111…4444')
  assert.equal(compactDesktopAgentName('', 'win-agent-test'), 'win-agent-test')

  const coreVoWiFi = { source: 'core', line_id: 'line-aaaa1111bbbb2222cccc3333', name: 'TestUK-01', card_id: '8944000000000001111', enabled: true, vowifi_ready: true, vowifi_sms: true, carrier: 'O2 / giffgaff', egress_country: 'uk' }
  const core4G = { source: 'core', line_id: '6', name: 'TestHK-4G', card_id: '8985200000000003333', msisdn: '+85255550100', enabled: true, cellular_call: true, cellular_sms: true }
  const coreOffline = { source: 'core', line_id: '1', name: 'OfflineSIM', card_id: '8944000000000009999', enabled: true, presence_state: 'offline', vowifi_ready: true }
  const hostedPhoneLink = {
    source: 'core',
    line_id: 'hosted-8986010000000002222',
    name: 'CARD 2',
    card_id: '8986010000000002222',
    msisdn: '+447700900111',
    enabled: true,
    execution_mode: 'agent_hosted',
    management: 'host_only',
    provider_kind: 'phonelink_internal_sim',
    host_agent_id: 'android-00001111-2222-4333-8444-555566667777',
    host_label: 'android-00001111-2222-4333-8444-555566667777',
    presence_state: 'ready',
    sms_ready: true,
    vowifi_ready: true,
  }
  const hostedOffline = { ...hostedPhoneLink, line_id: 'hosted-8986010000000008888', card_id: '8986010000000008888', presence_state: 'offline' }
  const localReadySimB = { source: 'local', line_id: 'local:Reader 0', reader_name: 'Reader 0', name: '[本机] Reader 0', card_id: '8944300000000004444', msisdn: '+447700900222', enabled: true, vowifi_ready: true, vowifi_sms: true }
  const fleetLines = [coreVoWiFi, core4G, coreOffline, hostedPhoneLink, hostedOffline, localReadySimB]

  const readyAll = fleetLines.filter(isDesktopLineReady)
  const readyCore = fleetLines.filter(l => l.source === 'core' && !isDesktopHostOnlyLine(l)).filter(isDesktopLineReady)
  const readyHosted = fleetLines.filter(isDesktopHostOnlyLine).filter(isDesktopLineReady)
  const readyLocal = fleetLines.filter(l => l.source === 'local').filter(isDesktopLineReady)
  assert.equal(readyAll.length, 4)
  assert.equal(readyCore.length + readyHosted.length + readyLocal.length, readyAll.length)

  // Line resolution preserves namespace separation, rejects SIM swaps on the same reader,
  // refuses legacy cardless local records, and requires unambiguous card_id fallback.
  const matchedHosted = resolveDesktopRecordLine({ source: 'core', line_id: 'hosted-8986010000000002222' }, fleetLines)
  assert.equal(matchedHosted?.name, 'CARD 2')
  const matchedLocalSameCard = resolveDesktopRecordLine(
    { source: 'local', line_id: 'local:Reader 0', card_id: '8944300000000004444' },
    [{ source: 'core', line_id: 'local:Reader 0', card_id: '8944300000000004444', name: 'Core Collide' }, localReadySimB],
  )
  assert.equal(matchedLocalSameCard?.source, 'local')

  // SIM swap regression: old SIM A record on same reader MUST NOT adopt SIM B's phone number!
  const swappedSimASms = { source: 'local', line_id: 'local:Reader 0', card_id: '8944300000000001110' }
  assert.equal(resolveDesktopRecordLine(swappedSimASms, [localReadySimB]), null)
  const swappedSimAIdentity = describeDesktopLineIdentity(resolveDesktopRecordLine(swappedSimASms, [localReadySimB]), swappedSimASms)
  assert.equal(swappedSimAIdentity.hasPhone, false)
  assert.doesNotMatch(swappedSimAIdentity.detailLabel, /\+447700900222/)
  assert.match(swappedSimAIdentity.detailLabel, /894430…1110/)

  // Legacy cardless local call MUST NOT adopt swapped-in SIM B's phone number either.
  const legacyLocalCall = { source: 'local', line_id: 'local:Reader 0' }
  assert.equal(resolveDesktopRecordLine(legacyLocalCall, [localReadySimB]), null)
  const legacyLocalIdentity = describeDesktopLineIdentity(null, legacyLocalCall)
  assert.equal(legacyLocalIdentity.hasPhone, false)
  assert.match(legacyLocalIdentity.detailLabel, /本机 · Reader 0/)
  assert.doesNotMatch(legacyLocalIdentity.detailLabel, /\+447700900222/)

  // Ambiguous card_id fallback across 2 lines returns null.
  assert.equal(
    resolveDesktopRecordLine(
      { source: 'core', line_id: 'missing-line', card_id: '8944000000000001111' },
      [coreVoWiFi, { ...coreVoWiFi, line_id: 'line-dup-2' }],
    ),
    null,
  )

  // Identity formatting: MSISDN preferred; meaningful fallback when MSISDN unavailable; never raw hosted-*/line-* IDs.
  const withPhone = describeDesktopLineIdentity(hostedPhoneLink)
  assert.equal(withPhone.hasPhone, true)
  assert.equal(withPhone.compactLabel, 'CARD 2 · +447700900111')
  assert.equal(withPhone.detailLabel, '+447700900111（CARD 2）')

  const noPhone = describeDesktopLineIdentity(coreVoWiFi)
  assert.equal(noPhone.hasPhone, false)
  assert.match(noPhone.compactLabel, /TestUK-01/)
  assert.match(noPhone.compactLabel, /O2 \/ giffgaff/)
  assert.match(noPhone.compactLabel, /894400…1111/)
  assert.doesNotMatch(noPhone.detailLabel, /line-aaaa1111bbbb2222cccc3333/)

  const orphanHosted = describeDesktopLineIdentity(null, { source: 'core', line_id: 'hosted-8986010000000002222' })
  assert.equal(orphanHosted.hasPhone, false)
  assert.match(orphanHosted.detailLabel, /中国联通/)
  assert.match(orphanHosted.detailLabel, /898601…2222/)
  assert.doesNotMatch(orphanHosted.detailLabel, /hosted-8986010000000002222/)

  // Transport labels: PhoneLink internal SIM never mislabeled as VoWiFi.
  assert.equal(formatDesktopTransportLabel({ source: 'core', transport: 'vowifi', provider_kind: 'phonelink_internal_sim' }, hostedPhoneLink), '手机蜂窝')
  assert.equal(formatDesktopTransportLabel({ source: 'core', transport: 'cellular' }, core4G), '4G 蜂窝')
  assert.equal(formatDesktopTransportLabel({ source: 'local', transport: 'vowifi' }, localReadySimB), '本机 VoWiFi')
  assert.equal(formatDesktopTransportLabel({ source: 'core', transport: 'vowifi' }, coreVoWiFi), 'VoWiFi')

  // Call outcome + duration formatting (including legacy ended without answered_at and local statuses).
  const answeredCall = describeDesktopCallOutcome({
    direction: 'out',
    status: 'ended',
    started_at: '2026-12-29T00:30:00Z',
    answered_at: '2026-12-29T00:30:05Z',
    ended_at: '2026-12-29T00:31:17Z',
  })
  assert.equal(answeredCall.tone, 'ok')
  assert.equal(answeredCall.label, '已接通 · 1分12秒')

  const unreadMissedCall = describeDesktopCallOutcome({ direction: 'in', status: 'missed', unread_missed: true })
  assert.equal(unreadMissedCall.tone, 'err')
  assert.equal(unreadMissedCall.label, '未接 · 未读')

  // Legacy ended local/Core call without answered_at must stay neutral '已结束' (never falsely '未接听'/'未接通').
  assert.equal(describeDesktopCallOutcome({ direction: 'in', status: 'ended' }).label, '已结束')
  assert.equal(describeDesktopCallOutcome({ direction: 'out', status: 'ended' }).label, '已结束')
  assert.equal(describeDesktopCallOutcome({ direction: 'out', status: 'hangup' }).label, '已取消')
  assert.equal(
    describeDesktopCallOutcome({
      direction: 'out',
      status: 'hangup',
      answered_at: '2026-12-29T00:30:00Z',
      ended_at: '2026-12-29T00:30:45Z',
    }).label,
    '已接通 · 45秒',
  )
  // Answered call that drops with failed/interrupted must show 通话中断 · <duration>, never 呼叫失败!
  const droppedFailed = describeDesktopCallOutcome({
    direction: 'out',
    status: 'failed',
    started_at: '2026-12-29T00:30:00Z',
    answered_at: '2026-12-29T00:30:10Z',
    ended_at: '2026-12-29T00:40:10Z',
  })
  assert.equal(droppedFailed.tone, 'warn')
  assert.equal(droppedFailed.label, '通话中断 · 10分钟')
  assert.equal(describeDesktopCallOutcome({ direction: 'out', status: 'failed' }).label, '呼叫失败')
  assert.equal(
    describeDesktopCallOutcome({
      direction: 'in',
      status: 'interrupted',
      answered_at: '2026-12-29T00:30:00Z',
    }).label,
    '通话中断',
  )
  assert.equal(describeDesktopCallOutcome({ direction: 'out', status: 'rejected' }).label, '对方拒接')
  assert.equal(describeDesktopCallOutcome({ direction: 'in', status: 'rejected' }).label, '已拒接')
  assert.equal(describeDesktopCallOutcome({ direction: 'out', status: 'dialing_intent' }).label, '发起拨号')
  assert.equal(describeDesktopCallOutcome({ direction: 'in', status: 'answering_intent' }).label, '接听中')
  assert.equal(describeDesktopCallOutcome({ direction: 'out', status: 'start_unknown' }).label, '状态待核对')

  // Post-backfill local SIM swap reconciliation (M1):
  // Once SIM A is selected/backfilled on Reader 0, swapping in SIM B on the same reader
  // MUST invalidate selectedLineKey, display a warning banner, and refuse silent re-selection
  // until the user explicitly chooses SIM B.
  const simA = {
    source: 'local',
    line_id: 'local:Reader 0',
    card_id: '8944300111111111111',
    session_generation: 'sess-a',
    vowifi_ready: true,
  }
  const simB = {
    source: 'local',
    line_id: 'local:Reader 0',
    card_id: '8944300222222222222',
    session_generation: 'sess-b',
    vowifi_ready: true,
  }
  const coreReady = {
    source: 'core',
    line_id: '6',
    card_id: '8985200000000003333',
    cellular_call: true,
  }
  const optsA = [
    { value: desktopLineSelectionKey(simA), raw: simA },
    { value: desktopLineSelectionKey(coreReady), raw: coreReady },
  ]
  const optsB = [
    { value: desktopLineSelectionKey(simB), raw: simB },
    { value: desktopLineSelectionKey(coreReady), raw: coreReady },
  ]
  // Initial mount auto-picks first ready line.
  const initialPick = reconcileDesktopDialLineSelection({ selectedLineKey: '', lineOptions: optsA, revokedLineBanner: '' })
  assert.equal(initialPick.selectedLineKey, desktopLineSelectionKey(simA))
  assert.equal(initialPick.revokedLineBanner, '')

  // Swapping SIM A -> SIM B on the same reader invalidates selection and sets warning banner.
  const afterSwap = reconcileDesktopDialLineSelection({
    selectedLineKey: initialPick.selectedLineKey,
    lineOptions: optsB,
    revokedLineBanner: '',
  })
  assert.equal(afterSwap.selectedLineKey, '')
  assert.match(afterSwap.revokedLineBanner, /SIM 卡或会话已变更/)

  // Subsequent snapshot refreshes while banner is active MUST NOT silently auto-pick SIM B or Core line.
  const afterNextTick = reconcileDesktopDialLineSelection({
    selectedLineKey: afterSwap.selectedLineKey,
    lineOptions: optsB,
    revokedLineBanner: afterSwap.revokedLineBanner,
  })
  assert.equal(afterNextTick.selectedLineKey, '')
  assert.equal(afterNextTick.revokedLineBanner, afterSwap.revokedLineBanner)

  // Core revocation / disappearance clears selection without silently switching to local SIM.
  const afterCoreRevoke = reconcileDesktopDialLineSelection({
    selectedLineKey: desktopLineSelectionKey(coreReady),
    lineOptions: [{ value: desktopLineSelectionKey(simB), raw: simB }],
    revokedLineBanner: '',
  })
  assert.equal(afterCoreRevoke.selectedLineKey, '')
  assert.match(afterCoreRevoke.revokedLineBanner, /授权或归属已变更/)

  // Version & SMS state helpers.
  assert.equal(formatDesktopCompactVersion('18f60a45845580bcfeea07cf9175f0bd3e699684'), '18f60a45')
  assert.equal(formatDesktopCompactVersion('2.3.0'), '2.3.0')
  assert.equal(formatDesktopSmsStateLabel('delivered').text, '已送达 ✓')
  assert.equal(formatDesktopSmsStateLabel('submitted').text, '已发送')
}

// 5. R1/R2/R3: Unified buildDesktopLineOptions, readable summaries, InfoPopover, and WebUI contracts
{
  const hostedPhoneLink = {
    source: 'core',
    line_id: 'hosted-8986010000000002222',
    name: 'CARD 2',
    card_id: '8986010000000002222',
    msisdn: '+8613800138000',
    carrier: '中国联通',
    enabled: true,
    execution_mode: 'agent_hosted',
    management: 'host_only',
    provider_kind: 'phonelink_internal_sim',
    host_agent_id: 'android-00001111-2222-4333-8444-555566667777',
    host_label: 'android-00001111-2222-4333-8444-555566667777',
    presence_state: 'ready',
    sms_ready: true,
    vowifi_ready: true,
  }
  const offlineCore = {
    source: 'core',
    line_id: 'line-offline-1',
    name: 'Archived UK',
    card_id: '8944000000000009999',
    msisdn: '+447700900999',
    carrier: 'EE',
    enabled: false,
    presence_state: 'offline',
    vowifi_sms: false,
    vowifi_ready: false,
  }
  const testLines = [hostedPhoneLink, offlineCore]
  const testConvos = [
    { key: 'c1', source: 'core', line_id: 'hosted-8986010000000002222', card_id: '8986010000000002222', peer: '+8613900000001' },
    { key: 'c2', source: 'core', line_id: 'line-offline-1', card_id: '8944000000000009999', peer: '+447700900111' },
  ]

  // Readable summary must NOT expose raw Hosted · Android · <hex> or host_agent_id
  const readable = formatDesktopReadableLineSummary(hostedPhoneLink, null, 'hosted')
  assert.match(readable, /CARD 2/)
  assert.match(readable, /\+8613800138000/)
  assert.match(readable, /中国联通/)
  assert.match(readable, /手机蜂窝/)
  assert.doesNotMatch(readable, /Hosted|Android|0000…7777|android-00001111/)

  const techDetails = buildDesktopLineTechDetails(hostedPhoneLink)
  assert.ok(techDetails.some(item => item.label === 'ICCID' && item.value === '8986010000000002222'))
  assert.ok(techDetails.some(item => item.value.includes('android-00001111')))

  // Dial mode: clean badges without Hosted · Android · <hex>, technical fields kept in keywords
  const dialOpts = buildDesktopLineOptions(testLines, { mode: 'dial' })
  assert.equal(dialOpts.length, 2)
  assert.ok(!dialOpts[0].badges.some(b => b.includes('Hosted') || b.includes('Android')))
  assert.ok(dialOpts[0].keywords.includes('android-00001111-2222-4333-8444-555566667777'))

  // Compose mode: enforces outbound availability (offline/disabled line is disabled: true)
  const composeOpts = buildDesktopLineOptions(testLines, { mode: 'compose' })
  assert.equal(composeOpts[0].disabled, false)
  assert.equal(composeOpts[1].disabled, true)

  // Filter mode: top default option value='' labeled '全部线路', and offline/historical lines stay disabled: false
  const filterOpts = buildDesktopLineOptions(testLines, { mode: 'filter', conversations: testConvos })
  assert.equal(filterOpts[0].value, '')
  assert.equal(filterOpts[0].title, '全部线路')
  assert.equal(filterOpts[0].disabled, false)
  assert.equal(filterOpts.length, 3)
  assert.ok(filterOpts.every(o => o.disabled === false), 'filter mode must keep offline/historical lines selectable')

  // M7 + Dial Guard + isDesktopLineReady: Disabled hosted line with stale presence_state:'ready' & vowifi_ready:true
  // MUST NOT be ready, MUST be disabled and NOT marked '就绪' in both compose and dial modes, and NOT auto-selected!
  const disabledReadyHosted = { ...hostedPhoneLink, line_id: 'hosted-disabled', enabled: false }
  assert.equal(isDesktopLineReady(disabledReadyHosted), false)
  const composeDisabledOpts = buildDesktopLineOptions([disabledReadyHosted], { mode: 'compose' })
  assert.equal(composeDisabledOpts[0].disabled, true)
  const dialDisabledOpts = buildDesktopLineOptions([disabledReadyHosted], { mode: 'dial' })
  assert.equal(dialDisabledOpts[0].disabled, true)
  assert.notEqual(dialDisabledOpts[0].status, '就绪')
  assert.equal(dialDisabledOpts[0].status, '已停用')
  assert.equal(
    reconcileDesktopDialLineSelection({ selectedLineKey: '', lineOptions: dialDisabledOpts, revokedLineBanner: '' }).selectedLineKey,
    '',
  )

  // detailLabel must not leak egress_country or ICCID when phone or humanName is known
  const phoneOnlyLine = { source: 'core', line_id: 'line-phone-only', msisdn: '+447700900123', card_id: '8944000000000001234', egress_country: 'gb' }
  const phoneOnlyId = describeDesktopLineIdentity(phoneOnlyLine)
  assert.equal(phoneOnlyId.detailLabel, '+447700900123')
  assert.doesNotMatch(phoneOnlyId.detailLabel, /ICCID|894400|GB/i)
  const namedNoPhoneId = describeDesktopLineIdentity({ source: 'core', line_id: 'line-named', name: 'UK Office', carrier: 'O2', card_id: '8944000000000001234', egress_country: 'gb' })
  assert.equal(namedNoPhoneId.detailLabel, 'UK Office（O2）')
  assert.doesNotMatch(namedNoPhoneId.detailLabel, /ICCID|894400|GB/i)

  // M4/M5: Synthetic IDs / missing MSISDN / raw hosted-* names must never fall back to hostDisplay,
  // Android · <shortHex>, or egress_country + truncated ICCID in primary labels
  const syntheticHosted = {
    source: 'core',
    line_id: 'hosted-8986000000000009999',
    name: 'hosted-8986000000000009999',
    card_id: '8986000000000009999',
    egress_country: 'gb',
    execution_mode: 'agent_hosted',
    management: 'host_only',
    host_agent_id: 'android-00001111-2222-4333-8444-555566667777',
    host_label: 'android-00001111-2222-4333-8444-555566667777',
  }
  const synSummary = formatDesktopReadableLineSummary(syntheticHosted, null, 'hosted')
  assert.doesNotMatch(synSummary, /hosted-8986|898600|Android|Hosted|GB/i)
  assert.match(synSummary, /中国移动|远端 VoWiFi/)
  const synDialOpts = buildDesktopLineOptions([syntheticHosted], { mode: 'dial' })
  assert.doesNotMatch(synDialOpts[0].title, /hosted-8986|898600|Android|Hosted|GB/i)
  const synIdentity = describeDesktopLineIdentity(syntheticHosted)
  assert.equal(synIdentity.readableLineName, '')
  assert.equal(synIdentity.primaryLabel, '中国移动')
  assert.equal(isReadableDesktopHostLabel('android-00001111-2222-4333-8444-555566667777', 'android-00001111-2222-4333-8444-555566667777'), '')
  assert.equal(isReadableDesktopHostLabel('Android · 0000…7777', 'android-00001111-2222-4333-8444-555566667777'), '')
  assert.equal(isReadableDesktopHostLabel('Agent · abcd...1234', 'agent-abcd'), '')
  assert.equal(isReadableDesktopHostLabel('Office Win11', 'win-1'), 'Office Win11')

  // M8: Active call mode takes precedence in formatDesktopTransportLabel; unmatched historical
  // records do not assume core_managed in buildDesktopLineTechDetails
  assert.equal(formatDesktopTransportLabel({ source: 'core', mode: 'cellular' }, { source: 'core', vowifi_ready: true, cellular_call: true }), '4G 蜂窝')
  assert.equal(formatDesktopTransportLabel({ source: 'core', mode: 'vowifi' }, { source: 'core', vowifi_ready: true, cellular_call: true }), 'VoWiFi')
  const unmatchedLocalTech = buildDesktopLineTechDetails(null, { source: 'local', line_id: 'local:Reader 0', card_id: '8944000000000001234' })
  assert.ok(unmatchedLocalTech.some(item => item.label === '执行模式' && item.value === 'local_exclusive'))
  const unmatchedCoreTech = buildDesktopLineTechDetails(null, { source: 'core', line_id: 'line-gone' })
  assert.ok(unmatchedCoreTech.some(item => item.label === '执行模式' && item.value === '未知'))

  // 6. Complete Messages line list (including 0-convo lines) + informative 4G / unnumbered / orphan fallbacks
  const zeroConvoModem4G = {
    source: 'core',
    line_id: 'line-modem-4g-unnamed',
    name: '未命名 SIM',
    card_id: '8985230000000002529',
    msisdn: '',
    carrier: '',
    device_label: 'Quectel EC20',
    agent_label: 'edge-4g-node',
    enabled: true,
    cellular_sms: true,
    cellular_call: true,
    sms_ready: true,
  }
  const emptySlotLine = {
    source: 'core',
    line_id: 'line-empty-slot-9a1b',
    name: 'line-empty-slot-9a1b',
    card_id: '',
    msisdn: '',
    enabled: true,
    blocked_summary: 'admission:runtime_intent_uninitialized, card:card_not_present, card_route:card_not_present',
  }
  const voiceBlockedSmsReady = {
    source: 'core',
    line_id: 'hosted-8986010000000005204',
    name: 'mi uni',
    card_id: '8986010000000005204',
    msisdn: '+8617100005204',
    carrier: '中国联通',
    enabled: true,
    execution_mode: 'agent_hosted',
    management: 'host_only',
    provider_kind: 'phonelink_internal_sim',
    presence_state: 'ready',
    sms_ready: true,
    vowifi_ready: false,
    blocking_reason: 'incall_music_unavailable',
  }
  const legacyUnnamedSameCard = {
    source: 'core',
    line_id: 'line-legacy-card2',
    name: '未命名 SIM',
    card_id: '8986010000000002222',
    msisdn: '8613800138000',
    enabled: false,
    presence_state: 'offline',
  }
  const richLines = [hostedPhoneLink, zeroConvoModem4G, voiceBlockedSmsReady, emptySlotLine, offlineCore, legacyUnnamedSameCard]
  const sparseConvos = [
    { key: 'c-hosted', source: 'core', line_id: 'hosted-8986010000000002222', card_id: '8986010000000002222', transport: 'vowifi', peer: '+8613900000001' },
    { key: 'c-orphan-4g-noid', source: 'core', line_id: '6', card_id: '', transport: 'cellular', peer: '+85222333322' },
    { key: 'c-orphan-4g-iccid', source: 'core', line_id: '9', card_id: '8985230000000008899', transport: 'cellular', peer: '+85222333399' },
  ]
  const fullFilterOpts = buildDesktopLineOptions(richLines, { mode: 'filter', conversations: sparseConvos })
  // Top '全部线路' + ALL 6 state.lines + 2 orphan historical 4G buckets = 9
  assert.equal(fullFilterOpts.length, 9, 'filter mode must include ALL state.lines even with 0 conversations plus orphan historical buckets')
  assert.equal(fullFilterOpts[0].value, '')
  assert.equal(fullFilterOpts[0].title, '全部线路')
  // Ready lines (including 0-convo 4G modem & SMS-ready hosted) come BEFORE offline/orphan entries
  const firstThreeReady = fullFilterOpts.slice(1, 4)
  assert.ok(firstThreeReady.every(o => o.statusTone === 'ready'), 'SMS-ready lines must sort ahead of offline and orphan entries')
  assert.ok(firstThreeReady.some(o => o.value === desktopLineSelectionKey(zeroConvoModem4G)), '0-conversation ready 4G modem must appear among ready lines')
  // Every single option must have a meaningful non-blank title (never bare 4G 蜂窝 / VoWiFi / 未命名 SIM)
  for (const opt of fullFilterOpts.slice(1)) {
    assert.ok(opt.title && opt.title.trim().length > 0, 'option title must never be blank')
    assert.notEqual(opt.title, '4G 蜂窝', 'option title must not collapse to bare 4G 蜂窝')
    assert.notEqual(opt.title, 'VoWiFi', 'option title must not collapse to bare VoWiFi')
    assert.notEqual(opt.title, '未命名 SIM', 'placeholder 未命名 SIM must never leak as title')
    assert.ok(!(opt.badges || []).some(b => b.toLowerCase() === opt.title.toLowerCase()), `badge must not duplicate title (${opt.title})`)
  }
  const unnamed4gOpt = fullFilterOpts.find(o => o.value === desktopLineSelectionKey(zeroConvoModem4G))
  assert.match(unnamed4gOpt.title, /尾号 2529/)
  assert.ok(unnamed4gOpt.badges.includes('Quectel EC20'), 'unnamed 4G modem option should include device label')
  assert.ok(unnamed4gOpt.badges.includes('edge-4g-node'), 'unnamed 4G modem option should include readable host label')

  const emptySlotOpt = fullFilterOpts.find(o => o.value === desktopLineSelectionKey(emptySlotLine))
  assert.match(emptySlotOpt.title, /未插卡线路.*9a1b/)
  assert.equal(emptySlotOpt.status, '未插卡', 'raw admission:card_not_present must be humanized to 未插卡')

  const orphanNoIdOpt = fullFilterOpts.find(o => o.value.startsWith('orphan:core:6:'))
  assert.equal(orphanNoIdOpt.group, '历史归档会话（原线路已移除）')
  assert.match(orphanNoIdOpt.title, /历史 4G 蜂窝线路 #6/)
  assert.match(orphanNoIdOpt.secondary, /\+85222333322/)

  const orphanIccidOpt = fullFilterOpts.find(o => o.value.startsWith('orphan:core:9:'))
  assert.match(orphanIccidOpt.title, /历史 4G 线路.*8899/)

  // Legacy same-ICCID line enriches display name & phone with '+' from live CARD 2 peer
  const enrichedLegacy = enrichDesktopLineFromPeers(legacyUnnamedSameCard, richLines)
  assert.equal(enrichedLegacy.name, 'CARD 2')
  const enrichedLegacyIdentity = describeDesktopLineIdentity(enrichedLegacy)
  assert.equal(enrichedLegacyIdentity.phone, '+8613800138000')
  assert.equal(
    resolveDesktopConversationFilterKey({ source: 'core', line_id: 'old-deleted-id', card_id: '8986010000000002222', transport: 'cellular' }, richLines),
    desktopLineSelectionKey(hostedPhoneLink),
    'migrated same-ICCID conversation whose old line_id disappeared should resolve to the unique ready line',
  )

  // Dial mode humanizes incall_music_unavailable and card_not_present
  assert.equal(humanizeDesktopLineBlocker('incall_music_unavailable'), '仅支持短信')
  assert.equal(humanizeDesktopLineBlocker('admission:card_not_present, card:card_not_present'), '未插卡')
  const voiceBlockedDialOpt = buildDesktopLineOptions([voiceBlockedSmsReady], { mode: 'dial' })[0]
  assert.equal(voiceBlockedDialOpt.status, '仅支持短信')
}

console.log('desktopAppContracts.mjs PASS')
