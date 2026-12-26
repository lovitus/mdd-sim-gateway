import assert from 'node:assert/strict'
import {
  createDesktopBridge,
  desktopHostedBadge,
  desktopLineSelectionKey,
  evaluateDesktopSmsSendGuard,
  extractVerificationCode,
  findDesktopCallBackfillLine,
  isDesktopHostOnlyLine,
  parseDesktopRoute,
  resolveDesktopCallMode,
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
assert.equal(isDesktopHostOnlyLine(localLineA), false)
assert.equal(desktopHostedBadge(localLineA), '')

const hostedKey = desktopLineSelectionKey(hostedOnline)
assert.equal(
  evaluateDesktopSmsSendGuard({ composeNew: true, composeLineKey: hostedKey, lines: [hostedOnline] }).blocked,
  false,
)
// Execution revision / host fence change blocks open compose draft silently adopting new owner
assert.equal(
  evaluateDesktopSmsSendGuard({
    composeNew: true,
    composeLineKey: hostedKey,
    lines: [{ ...hostedOnline, execution_revision: 13 }],
  }).blocked,
  true,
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

console.log('desktopAppContracts.mjs PASS')
