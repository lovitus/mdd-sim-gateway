// Real mounted DesktopApp, Softphone, RichSelect, InfoPopover, DialogHost and coordinators;
// only HTTP/WS/SSE peers are synthetic. No carrier, live SIM, microphone or paid API is contacted.
import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { createServer } from 'vite'
import { chromium } from 'playwright-core'

const output = process.env.MDD_BROWSER_EVIDENCE || 'browser-evidence/desktop-walkthrough'
await mkdir(output, { recursive: true })

const vite = await createServer({ server: { host: '127.0.0.1', port: 0 } })
const errors = []
const callStartRequests = []
const smsSendRequests = []
let currentDesktopState = null

const nowIso = new Date().toISOString()

const desktopLines = [
  {
    source: 'core',
    line_id: 'hosted-8986000000000000001',
    name: 'CARD 2',
    card_id: '8986000000000000001',
    msisdn: '+8613900000001',
    carrier: '中国移动',
    mcc_mnc: '460-00',
    imei: '350000000000001',
    enabled: true,
    execution_mode: 'agent_hosted',
    management: 'host_only',
    provider_kind: 'phonelink_internal_sim',
    host_agent_id: 'android-00001111-2222-4333-8444-555566667777',
    host_label: 'android-00001111-2222-4333-8444-555566667777',
    presence_state: 'ready',
    vowifi_ready: true,
    sms_ready: true,
    vowifi_sms: true,
    execution_revision: 5,
  },
  {
    source: 'core',
    line_id: 'line-uk-test-02',
    name: 'UK Test Line With Very Long Descriptive Label For Wrapping Check',
    card_id: '8944000000000000002',
    msisdn: '+447700900123',
    carrier: 'Test UK Carrier',
    mcc_mnc: '234-15',
    egress_country: 'gb',
    proxy_label: 'UK-Edge-198.51.100.10',
    enabled: true,
    vowifi_ready: true,
    vowifi_sms: true,
  },
  {
    source: 'core',
    line_id: 'line-modem-4g-zero-convo',
    name: '未命名 SIM',
    card_id: '8985230000000002529',
    msisdn: '',
    carrier: '',
    device_label: 'Quectel EC20',
    agent_label: 'edge-4g-host',
    enabled: true,
    cellular_sms: true,
    cellular_call: true,
    sms_ready: true,
  },
  {
    source: 'core',
    line_id: 'line-empty-slot-9a1b',
    name: 'line-empty-slot-9a1b',
    card_id: '',
    msisdn: '',
    enabled: true,
    blocked_summary: 'admission:runtime_intent_uninitialized, card:card_not_present',
  },
  {
    source: 'core',
    line_id: 'line-offline-hist-03',
    name: 'Archived Backup Line',
    card_id: '8986000000000000003',
    msisdn: '+8613900000003',
    carrier: '中国联通',
    mcc_mnc: '460-01',
    enabled: false,
    presence_state: 'offline',
    vowifi_ready: false,
    vowifi_sms: false,
    sms_ready: false,
  },
]

const desktopCalls = [
  {
    id: 'call-uk-long-1',
    call_id: 'call-uk-long-1',
    source: 'core',
    line_id: 'line-uk-test-02',
    card_id: '8944000000000000002',
    peer: '+447700900456',
    direction: 'out',
    transport: 'vowifi',
    status: 'ended',
    started_at: '2026-12-28T23:25:08Z',
    answered_at: '2026-12-28T23:25:12Z',
    ended_at: '2026-12-28T23:26:02Z',
  },
  {
    id: 'call-cn-hosted-2',
    call_id: 'call-cn-hosted-2',
    source: 'core',
    line_id: 'hosted-8986000000000000001',
    card_id: '8986000000000000001',
    peer: '+8613900000099',
    direction: 'in',
    transport: 'vowifi',
    provider_kind: 'phonelink_internal_sim',
    status: 'ended',
    started_at: '2026-12-29T08:10:00Z',
    answered_at: '2026-12-29T08:10:04Z',
    ended_at: '2026-12-29T08:10:44Z',
  },
  {
    id: 'call-offline-hist-3',
    call_id: 'call-offline-hist-3',
    source: 'core',
    line_id: 'line-offline-hist-03',
    card_id: '8986000000000000003',
    peer: '+8613900000077',
    direction: 'out',
    transport: 'vowifi',
    status: 'ended',
    started_at: '2026-12-27T09:00:00Z',
    answered_at: '2026-12-27T09:00:03Z',
    ended_at: '2026-12-27T09:00:25Z',
  },
]

const desktopConversations = [
  {
    key: 'core:hosted-8986000000000000001:+8613900000099',
    source: 'core',
    line_id: 'hosted-8986000000000000001',
    card_id: '8986000000000000001',
    peer: '+8613900000099',
    transport: 'vowifi',
    provider_kind: 'phonelink_internal_sim',
    preview: 'Verification code is 123456',
    last_at: nowIso,
    unread: 1,
    messages: [
      {
        event_id: 'msg-1',
        kind: 'received',
        direction: 'in',
        body: 'Verification code is 123456',
        received_at: nowIso,
      },
    ],
  },
  {
    key: 'core:line-uk-test-02:+447700900456',
    source: 'core',
    line_id: 'line-uk-test-02',
    card_id: '8944000000000000002',
    peer: '+447700900456',
    transport: 'vowifi',
    preview: 'UK test inbound SMS',
    last_at: '2026-12-28T20:00:00Z',
    unread: 0,
    messages: [
      {
        event_id: 'msg-2',
        kind: 'received',
        direction: 'in',
        body: 'UK test inbound SMS',
        received_at: '2026-12-28T20:00:00Z',
      },
    ],
  },
  {
    key: 'core:line-offline-hist-03:+8613900000088',
    source: 'core',
    line_id: 'line-offline-hist-03',
    card_id: '8986000000000000003',
    peer: '+8613900000088',
    transport: 'vowifi',
    preview: 'Historical offline thread',
    last_at: '2026-12-20T12:00:00Z',
    unread: 0,
    messages: [
      {
        event_id: 'msg-3',
        kind: 'received',
        direction: 'in',
        body: 'Historical offline thread',
        received_at: '2026-12-20T12:00:00Z',
      },
    ],
  },
  {
    key: 'core:6:+85222333322',
    source: 'core',
    line_id: '6',
    card_id: '',
    peer: '+85222333322',
    transport: 'cellular',
    preview: 'Orphan 4G historical SMS',
    last_at: '2026-12-18T10:00:00Z',
    unread: 0,
    messages: [
      {
        event_id: 'msg-4',
        kind: 'received',
        direction: 'in',
        body: 'Orphan 4G historical SMS',
        received_at: '2026-12-18T10:00:00Z',
      },
    ],
  },
]

const desktopState = {
  revision: 1,
  gate: {
    state: 'ready',
    agent_id: 'win-desktop-test-01',
    agent_label: 'Desktop Test Bench',
    local_version: '2.3.0',
  },
  core: {
    authenticated: true,
    username: 'test-operator',
    role: 'admin',
    base_url: 'https://198.51.100.2:8443',
    ws_state: 'connected',
  },
  attention: {
    unread_missed: 0,
    unread_sms: 0,
    pending_setup_count: 0,
  },
  audio: {
    selected_playback: '',
    selected_capture: '',
    playback_devices: [{ id: 'spk-1', name: 'Test Speakers', is_default: true }],
    capture_devices: [{ id: 'mic-1', name: 'Test Microphone', is_default: true }],
  },
  local_hardware: {
    readers: [
      {
        reader_name: 'Reader A',
        effective_card_id: '8986000000000000011',
        sharing_mode: 'local',
      },
      {
        reader_name: 'Reader B',
        effective_card_id: '8986000000000000022',
        sharing_mode: 'local',
      },
    ],
  },
  esim: {
    remote_euiccs: [],
    remote_details: {},
    local_state: {
      ReaderName: 'Reader A',
      EID: '89049032000001112222333344445555',
      EUICC: {
        eid: '89049032000001112222333344445555',
        profiles: [
          {
            iccid: '8986000000000000011',
            state: 'disabled',
            nickname: 'Test eSIM Profile A',
            service_provider_name: 'Test Operator',
          },
        ],
      },
      ArchivedNotifs: [
        {
          seq_number: 7,
          operation: 'delete',
          iccid: '8986000000000000012',
          address: 'smdp.example.test',
          payload_sha256: 'a'.repeat(64),
        },
      ],
    },
  },
  lines: desktopLines,
  active_calls: [],
  incoming_calls: [],
  calls: desktopCalls,
  conversations: desktopConversations,
}

let browser
try {
  await vite.listen()
  browser = await chromium.launch({
    channel: 'chrome',
    headless: true,
    args: ['--use-fake-ui-for-media-stream', '--use-fake-device-for-media-stream', '--autoplay-policy=no-user-gesture-required'],
  })

  // =========================================================================
  // Part A: Windows Desktop Shell (/desktop#calls, #messages, #esim)
  // =========================================================================
  const page = await browser.newPage({ viewport: { width: 1280, height: 860 } })
  page.on('pageerror', err => errors.push(err.message))

  let activeDesktopState = structuredClone(desktopState)
  currentDesktopState = activeDesktopState

  await page.route('**/*', async route => {
    const req = route.request()
    const url = new URL(req.url())
    const path = url.pathname
    if (!path.startsWith('/api/desktop')) return route.continue()

    if (path === '/api/desktop/bootstrap' && req.method() === 'GET') {
      return route.fulfill({
        json: {
          ok: true,
          generation: 1,
          csrf_token: 'desktop-csrf-token-test',
          initial_route: 'calls',
          state: activeDesktopState,
        },
      })
    }
    if (path === '/api/desktop/events') {
      return route.fulfill({
        status: 200,
        headers: { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-cache' },
        body: `retry: 60000\nevent: state\ndata: ${JSON.stringify(activeDesktopState)}\n\n`,
      })
    }
    if (path === '/api/desktop/ui/state' && req.method() === 'POST') {
      return route.fulfill({ json: { ok: true } })
    }
    if (path === '/api/desktop/calls/start' && req.method() === 'POST') {
      assert.equal(req.headers()['x-mdd-desktop-csrf'], 'desktop-csrf-token-test')
      const body = req.postDataJSON()
      callStartRequests.push(body)
      return route.fulfill({ json: { ok: true, state: activeDesktopState } })
    }
    if (path === '/api/desktop/messages/send' && req.method() === 'POST') {
      assert.equal(req.headers()['x-mdd-desktop-csrf'], 'desktop-csrf-token-test')
      const body = req.postDataJSON()
      smsSendRequests.push(body)
      const threadKey = `core|${body.line_id}|${body.expected_card_id || ''}|${body.transport || 'vowifi'}|${body.recipient}`
      const sentAt = new Date().toISOString()
      const newMsg = {
        event_id: `journal-op-${smsSendRequests.length}`,
        message_id: `desktop-msg-${smsSendRequests.length}`,
        line_id: body.line_id,
        kind: 'submitted',
        direction: 'out',
        recipient: body.recipient,
        body: body.body,
        state: '',
        delivery_state: 'submitted',
        observed_at: sentAt,
        received_at: sentAt,
      }
      const nextConvs = [
        {
          key: threadKey,
          source: 'core',
          line_id: body.line_id,
          card_id: body.expected_card_id || '',
          peer: body.recipient,
          transport: body.transport || 'vowifi',
          provider_kind: 'phonelink_internal_sim',
          preview: body.body,
          last_at: sentAt,
          unread: 0,
          messages: [newMsg],
        },
        ...activeDesktopState.conversations.filter(c => c.key !== threadKey),
      ]
      activeDesktopState = {
        ...activeDesktopState,
        revision: activeDesktopState.revision + 1,
        attention: { ...activeDesktopState.attention, unread_sms: 1 },
        conversations: nextConvs,
      }
      currentDesktopState = activeDesktopState
      return route.fulfill({ json: { ok: true, thread_key: threadKey, state: activeDesktopState } })
    }
    if (path === '/api/desktop/messages/clear-unread' && req.method() === 'POST') {
      const body = req.postDataJSON() || {}
      if (body.thread_key) {
        activeDesktopState = {
          ...activeDesktopState,
          revision: activeDesktopState.revision + 1,
          attention: { ...activeDesktopState.attention, unread_sms: 1 },
          conversations: activeDesktopState.conversations.map(c =>
            c.key === body.thread_key ? { ...c, unread: 0 } : c,
          ),
        }
      }
      return route.fulfill({ json: { ok: true, state: activeDesktopState } })
    }
    errors.push(`unexpected desktop API request: ${req.method()} ${path}`)
    return route.fulfill({ status: 500, json: { ok: false, code: 'unexpected_test_route' } })
  })

  // 1. Desktop Calls (R1, R2, N1, N3)
  await page.goto(`${vite.resolvedUrls.local[0]}desktop#calls`)
  await page.getByRole('heading', { name: '软电话拨号盘', exact: true }).waitFor()

  // 1a. Dialer line selector shows readable name + own phone number without raw Hosted · Android · <hex>
  const dialerCombo = page.locator('.dt-calls-layout').getByRole('combobox').first()
  const dialerComboText = await dialerCombo.innerText()
  assert.match(dialerComboText, /CARD 2/, 'DIALER_LINE: must show readable line name')
  assert.match(dialerComboText, /\+8613900000001/, 'DIALER_LINE: must show own phone number')
  assert.doesNotMatch(dialerComboText, /Hosted|Android|0000…7777|android-00001111/, 'DIALER_LINE: must not expose raw Hosted · Android · <hex> IDs')

  await dialerCombo.click()
  const dialListbox = page.getByRole('listbox')
  await dialListbox.waitFor({ state: 'visible' })
  const dialListText = await dialListbox.innerText()
  assert.doesNotMatch(dialListText, /Hosted|Android|0000…7777|android-00001111/, 'DIALER_OPTIONS: option badges must not expose raw Hosted · Android · <hex> IDs')
  await page.keyboard.press('Escape')

  // 1b. Same-country dial shows no cross-country banner; cross-country (+44 from +86) shows inline banner + confirm warning & proceeds
  const dialInput = page.locator('input.dt-dial-input')
  await dialInput.fill('+8613900000099')
  assert.equal(await page.locator('[data-banner="desktop-cross-country-dial"]').count(), 0, 'SAME_COUNTRY: must not trigger cross-country warning')

  await dialInput.fill('+447700900123')
  const crossBanner = page.locator('[data-banner="desktop-cross-country-dial"]')
  await crossBanner.waitFor({ state: 'visible' })
  const bannerText = await crossBanner.innerText()
  assert.match(bannerText, /跨国拨号提示/)
  assert.match(bannerText, /中国大陆/)
  assert.match(bannerText, /英国/)

  await page.getByRole('button', { name: '立即呼出', exact: true }).click()
  const confirmDialog = page.locator('dialog.mdd-dialog[open]')
  await confirmDialog.waitFor({ state: 'visible' })
  const confirmText = await confirmDialog.innerText()
  assert.match(confirmText, /跨国呼叫提示/, 'CONFIRM_MODAL: must show prominent cross-country warning')
  assert.match(confirmText, /CARD 2/, 'CONFIRM_MODAL: must show readable line name')
  assert.match(confirmText, /\+8613900000001/, 'CONFIRM_MODAL: must show own phone number')
  assert.doesNotMatch(confirmText, /Hosted|Android|0000…7777|android-00001111/, 'CONFIRM_MODAL: must not leak raw Hosted · Android · <hex> IDs')

  const startCallPromise = page.waitForRequest(r => r.method() === 'POST' && r.url().endsWith('/api/desktop/calls/start'))
  await confirmDialog.getByRole('button', { name: '确认', exact: true }).click()
  await startCallPromise
  assert.equal(callStartRequests.length, 1, 'CONFIRM_PROCEED: confirmed cross-country call must proceed')
  assert.equal(callStartRequests[0].line_id, 'hosted-8986000000000000001')
  assert.equal(callStartRequests[0].callee, '+447700900123')

  // Verify 00-prefixed international dial normalizes to +44... and proceeds on confirm
  await dialInput.fill('00447700900123')
  await crossBanner.waitFor({ state: 'visible' })
  await page.getByRole('button', { name: '立即呼出', exact: true }).click()
  await confirmDialog.waitFor({ state: 'visible' })
  const startNormPromise = page.waitForRequest(r => r.method() === 'POST' && r.url().endsWith('/api/desktop/calls/start'))
  await confirmDialog.getByRole('button', { name: '确认', exact: true }).click()
  await startNormPromise
  assert.equal(callStartRequests.length, 2)
  assert.equal(callStartRequests[1].callee, '+447700900123')

  // 1c. Invalid dial shows dialError; clicking call history 重拨/回拨 clears dialError and toasts switched/same/unavailable line accurately
  await dialInput.fill('0044')
  await page.getByRole('button', { name: '立即呼出', exact: true }).click()
  const dialErrBanner = page.locator('[data-banner="desktop-dial-error"]')
  await dialErrBanner.waitFor({ state: 'visible' })
  await page.locator('.dt-call-item').first().getByRole('button', { name: '重拨', exact: true }).click()
  assert.equal(await dialErrBanner.count(), 0, 'BACKFILL_ERROR_CLEAR: history redial must clear stale dialError')
  await page.getByText(/已切换呼出线路至.*并填入 \+447700900456/).waitFor({ state: 'visible' })
  // Clicking the same line again keeps line and announces it explicitly
  await page.locator('.dt-call-item').first().getByRole('button', { name: '重拨', exact: true }).click()
  await page.getByText(/已填入 \+447700900456（呼出线路保持为/).waitFor({ state: 'visible' })
  // Clicking an inbound call switches back and announces line switch
  await page.locator('.dt-call-item').nth(1).getByRole('button', { name: '回拨', exact: true }).click()
  await page.getByText(/已切换呼出线路至.*并填入 \+8613900000099/).waitFor({ state: 'visible' })
  // Clicking an offline/unavailable line fills the number without switching away from the active line
  await page.locator('.dt-call-item').nth(2).getByRole('button', { name: '重拨', exact: true }).click()
  await page.getByText(/已填入 \+8613900000077；原通话线路.*当前不可用，呼出线路未切换/).waitFor({ state: 'visible' })
  assert.equal(await dialInput.inputValue(), '+8613900000077')

  // 1d. Call history timestamp .dt-call-time enforces single-line white-space: nowrap
  const callTimeMetrics = await page.locator('.dt-call-time').evaluateAll(els =>
    els.map(el => {
      const style = getComputedStyle(el)
      const rect = el.getBoundingClientRect()
      const lineHeight = parseFloat(style.lineHeight) || 18
      return {
        text: el.textContent?.trim() || '',
        whiteSpace: style.whiteSpace,
        flexShrink: style.flexShrink,
        height: rect.height,
        lineHeight,
      }
    }),
  )
  assert.ok(callTimeMetrics.length >= 2)
  for (const m of callTimeMetrics) {
    assert.equal(m.whiteSpace, 'nowrap', `CALL_TIME: white-space must be nowrap (${m.text})`)
    assert.equal(m.flexShrink, '0', `CALL_TIME: flex-shrink must be 0 (${m.text})`)
    assert.ok(m.height <= m.lineHeight * 1.45, `CALL_TIME: timestamp wrapped (${m.text}: height=${m.height}, lineHeight=${m.lineHeight})`)
  }

  // 1e. InfoPopover hybrid touch + mouse hover (N1), portal to document.body, click-pin & Escape focus restore
  const dialerInfoTrigger = page.getByRole('button', { name: '查看当前线路技术详情', exact: true })
  const linePopover = page.locator('[role="dialog"][aria-label="线路技术详情"]')

  // First simulate touch tap on hybrid device (pointerdown pointerType='touch' + click) -> pins & clears touch guard
  await page.mouse.move(10, 10)
  await dialerInfoTrigger.dispatchEvent('pointerdown', { pointerType: 'touch' })
  await dialerInfoTrigger.dispatchEvent('click')
  await linePopover.waitFor({ state: 'visible' })
  assert.equal(await dialerInfoTrigger.evaluate(el => el.classList.contains('is-pinned')), true, 'INFO_POPOVER_TOUCH: touch click must pin popover')
  await page.keyboard.press('Escape')
  await linePopover.waitFor({ state: 'detached' })

  // Now mouse hover must STILL open after touch interaction (N1 regression check)
  await dialerInfoTrigger.hover()
  await linePopover.waitFor({ state: 'visible' })

  const portalCheck = await linePopover.evaluate(el => {
    const cs = getComputedStyle(el)
    const rect = el.getBoundingClientRect()
    return {
      isDirectBodyChild: el.parentElement === document.body,
      position: cs.position,
      rect: { top: rect.top, left: rect.left, right: rect.right, bottom: rect.bottom },
      vw: window.innerWidth,
      vh: window.innerHeight,
      text: el.textContent || '',
    }
  })
  assert.equal(portalCheck.isDirectBodyChild, true, 'INFO_POPOVER: must portal to document.body')
  assert.equal(portalCheck.position, 'fixed', 'INFO_POPOVER: must use position: fixed')
  assert.ok(portalCheck.rect.left >= 0 && portalCheck.rect.right <= portalCheck.vw, 'INFO_POPOVER: must fit horizontally in viewport')
  assert.ok(portalCheck.rect.top >= 0 && portalCheck.rect.bottom <= portalCheck.vh, 'INFO_POPOVER: must fit vertically in viewport')
  assert.match(portalCheck.text, /line-uk-test-02|hosted-8986000000000000001/)

  // Clicking a hover-opened popover pins it rather than closing immediately
  await dialerInfoTrigger.click()
  assert.equal(await dialerInfoTrigger.getAttribute('aria-expanded'), 'true')
  assert.equal(await dialerInfoTrigger.evaluate(el => el.classList.contains('is-pinned')), true, 'INFO_POPOVER: clicking hover-opened popover must pin it')
  await page.mouse.move(10, 10)
  await page.waitForTimeout(240)
  assert.equal(await linePopover.count(), 1, 'INFO_POPOVER: pinned popover must stay open after mouse leaves')
  assert.equal(await linePopover.getByRole('button', { name: /^(Close|关闭)$/ }).count(), 1, 'INFO_POPOVER: pinned popover shows close button')

  // Escape closes popover and returns focus to trigger button
  await page.keyboard.press('Escape')
  await linePopover.waitFor({ state: 'detached' })
  assert.equal(await dialerInfoTrigger.getAttribute('aria-expanded'), 'false')
  assert.equal(
    await dialerInfoTrigger.evaluate(el => document.activeElement === el),
    true,
    'INFO_POPOVER: Escape must restore focus to trigger button',
  )

  await page.screenshot({ path: `${output}/desktop-calls.png`, fullPage: true })

  // 2. Desktop Messages (R2, R3, M6)
  await page.locator('.dt-nav').getByRole('button', { name: '短信', exact: true }).click()
  await page.locator('.dt-messages-shell').waitFor({ state: 'visible' })

  const nativeSelectsInHead = await page.locator('.dt-convo-head select:not(.u-rs-native-mirror)').count()
  assert.equal(nativeSelectsInHead, 0, 'MSG_FILTER: must not render native <select> filter in .dt-convo-head')

  const msgFilterCombo = page.getByRole('combobox', { name: '按本方线路筛选短信', exact: true })
  await msgFilterCombo.waitFor({ state: 'visible' })
  assert.match(await msgFilterCombo.innerText(), /全部线路/, 'MSG_FILTER: default filter label must be 全部线路')
  assert.equal(await page.locator('.dt-convo-card').count(), 4, 'MSG_FILTER: all 4 conversations visible initially')

  // Open filter RichSelect and verify portal dropdown is NOT clipped by .dt-convo-pane (348px, overflow: hidden)
  await msgFilterCombo.click()
  const filterListbox = page.getByRole('listbox', { name: '按本方线路筛选短信' })
  await filterListbox.waitFor({ state: 'visible' })

  const filterPortalBox = await filterListbox.evaluate(el => {
    const popover = el.closest('.u-rs-popover')
    const pane = document.querySelector('.dt-convo-pane')
    const popRect = popover.getBoundingClientRect()
    return {
      hasPortalClass: popover.classList.contains('is-portal'),
      inBody: document.body.contains(popover) && !pane.contains(popover),
      position: getComputedStyle(popover).position,
      popRect: { left: popRect.left, right: popRect.right },
      paneOverflow: getComputedStyle(pane).overflow,
    }
  })
  assert.equal(filterPortalBox.hasPortalClass, true, 'MSG_FILTER: RichSelect popover must use portal mode')
  assert.equal(filterPortalBox.inBody, true, 'MSG_FILTER: portal popover must mount under document.body outside .dt-convo-pane')
  assert.equal(filterPortalBox.position, 'fixed', 'MSG_FILTER: portal popover must use position: fixed')
  assert.equal(filterPortalBox.paneOverflow, 'hidden')
  assert.ok(filterPortalBox.popRect.left >= 0 && filterPortalBox.popRect.right <= 1280, 'MSG_FILTER: portal dropdown must not clip viewport')

  const filterOptions = filterListbox.getByRole('option')
  // Top 全部线路 + ALL 5 desktopLines (including 0-convo 4G modem & empty slot) + 1 orphan 4G archive = 7
  assert.equal(await filterOptions.count(), 7, 'MSG_FILTER: must show 全部线路 + all 5 state.lines + 1 orphan historical 4G bucket')
  assert.match(await filterOptions.first().innerText(), /全部线路/)

  // Verify every rendered option is non-blank, non-squished, and never collapses to bare 4G 蜂窝 / 未命名 SIM
  const optionMetrics = await filterOptions.evaluateAll(els =>
    els.map(el => ({
      title: el.querySelector('.u-rs-title')?.textContent?.trim() || '',
      text: el.textContent?.trim() || '',
      height: el.getBoundingClientRect().height,
    })),
  )
  for (const om of optionMetrics) {
    assert.ok(om.title.length > 0, `MSG_FILTER_OPT: option title must not be blank (${om.text})`)
    assert.notEqual(om.title, '4G 蜂窝', 'MSG_FILTER_OPT: must not show bare 4G 蜂窝 title')
    assert.notEqual(om.title, '未命名 SIM', 'MSG_FILTER_OPT: must not show placeholder 未命名 SIM')
    assert.ok(om.height >= 34, `MSG_FILTER_OPT: option must not squish vertically (${om.title}: height=${om.height})`)
  }
  assert.ok(optionMetrics.some(m => /尾号 2529/.test(m.title) && /Quectel EC20/.test(m.text)), 'MSG_FILTER_OPT: 0-convo unnamed 4G modem must show tail ICCID + modem label')
  assert.ok(optionMetrics.some(m => /未插卡线路.*9a1b/.test(m.title) && /未插卡/.test(m.text)), 'MSG_FILTER_OPT: empty-slot line must show humanized 未插卡')
  assert.ok(optionMetrics.some(m => /历史 4G 蜂窝线路 #6/.test(m.title) && /\+85222333322/.test(m.text)), 'MSG_FILTER_OPT: orphan 4G bucket must show line ref + recent peer')

  // Selecting the 0-convo 4G modem line offers one-click compose pre-bound to that 4G line
  await filterOptions.filter({ hasText: 'Quectel EC20' }).click()
  assert.equal(await page.locator('.dt-convo-card').count(), 0, 'MSG_FILTER: 0-convo 4G line shows empty conversation list')
  await page.locator('.dt-convo-list').getByRole('button', { name: '使用该线路发短信', exact: true }).click()
  await page.getByText('选择发送线路并填写收件人号码').waitFor({ state: 'visible' })
  assert.match(await page.locator('.dt-chat-pane').getByRole('combobox').first().innerText(), /尾号 2529/, 'MSG_COMPOSE_LINK: compose line must pre-select the filtered 4G line')
  await page.getByRole('button', { name: '返回会话', exact: true }).click()

  // Offline/historical line remains selectable in filter mode
  await msgFilterCombo.click()
  await filterListbox.waitFor({ state: 'visible' })
  const offlineFilterOpt = filterOptions.filter({ hasText: 'Archived Backup Line' })
  assert.equal(await offlineFilterOpt.count(), 1)
  assert.notEqual(await offlineFilterOpt.getAttribute('aria-disabled'), 'true', 'MSG_FILTER: offline/historical line must stay selectable in filter mode')
  await offlineFilterOpt.click()

  assert.equal(await page.locator('.dt-convo-card').count(), 1, 'MSG_FILTER: selecting Archived Backup Line filters conversations cleanly')
  assert.match(await page.locator('.dt-convo-card').first().innerText(), /Historical offline thread/)

  // Reopen and restore "全部线路"
  await msgFilterCombo.click()
  await filterListbox.waitFor({ state: 'visible' })
  await filterListbox.getByRole('option').first().click()
  assert.equal(await page.locator('.dt-convo-card').count(), 4, 'MSG_FILTER: selecting 全部线路 restores all conversations')

  // Select conversation on line A, then filter by search + line B yielding 0 results -> M6 empty-filter safety
  await page.locator('.dt-convo-card').first().click()
  const chatHead = page.locator('.dt-chat-head')
  const chatHeadText = await chatHead.innerText()
  assert.match(chatHeadText, /\+8613900000099/)
  assert.match(chatHeadText, /\+8613900000001（CARD 2）/)
  assert.doesNotMatch(chatHeadText, /Hosted|Android|0000…7777|android-00001111|8986000000000000001/, 'MSG_HEAD: thread header must not expose raw host/ICCID details')

  const threadInfoBtn = chatHead.getByRole('button', { name: '查看会话线路技术详情', exact: true })
  await threadInfoBtn.click()
  const threadPopover = page.locator('[role="dialog"][aria-label="会话线路详情"]')
  await threadPopover.waitFor({ state: 'visible' })
  const threadTechText = await threadPopover.innerText()
  assert.match(threadTechText, /hosted-8986000000000000001/)
  assert.match(threadTechText, /8986000000000000001/)
  assert.match(threadTechText, /android-00001111-2222-4333-8444-555566667777/)
  assert.match(threadTechText, /agent_hosted \(host_only\)/)
  await page.keyboard.press('Escape')
  await threadPopover.waitFor({ state: 'detached' })

  // M6: Filter by line B + search yielding 0 matches -> composer disabled, empty-filter banner shown
  await msgFilterCombo.click()
  await filterListbox.getByRole('option').filter({ hasText: 'UK Test Line' }).click()
  const msgSearch = page.locator('.dt-convo-head input[placeholder*="搜索"]')
  await msgSearch.fill('nonexistent-query-m6')
  const emptyFilterBanner = page.locator('[data-banner="desktop-empty-filter"]')
  await emptyFilterBanner.waitFor({ state: 'visible' })
  assert.equal(await page.locator('.dt-chat-composer textarea').isDisabled(), true, 'MSG_EMPTY_FILTER: reply textarea must be disabled when filter yields 0 conversations')
  assert.equal(await page.locator('.dt-chat-composer button', { hasText: '发送' }).isDisabled(), true, 'MSG_EMPTY_FILTER: send button must be disabled when filter yields 0 conversations')

  await emptyFilterBanner.getByRole('button', { name: '清空筛选', exact: true }).click()
  assert.equal(await emptyFilterBanner.count(), 0, 'MSG_EMPTY_FILTER: clicking 清空筛选 dismisses empty state')
  assert.equal(await page.locator('.dt-convo-card').count(), 4, 'MSG_EMPTY_FILTER: all 4 conversations return cleanly')

  // 2b. Filter <-> sender sync rules, execution_revision stability, and instant send status UI
  // Under 全部线路, opening "+ 新短信" leaves right sender UNSELECTED (placeholder)
  await page.getByRole('button', { name: '+ 新短信', exact: true }).click()
  const composeSenderCombo = page.getByRole('combobox', { name: '选择发送线路', exact: true })
  await composeSenderCombo.waitFor({ state: 'visible' })
  assert.match(await composeSenderCombo.innerText(), /请选择发送线路/, 'MSG_SYNC: unfiltered view must leave compose sender unselected')
  assert.match(await page.locator('.dt-chat-composer').innerText(), /请先选择发送线路/)

  // Switching left filter to CARD 2 immediately syncs right sender to CARD 2
  await msgFilterCombo.click()
  await filterListbox.waitFor({ state: 'visible' })
  await filterListbox.getByRole('option').filter({ hasText: 'CARD 2' }).click()
  assert.match(await composeSenderCombo.innerText(), /CARD 2/, 'MSG_SYNC: switching left filter must immediately sync right sender')

  // Independently changing right sender to UK Test Line must NOT alter left filter
  await composeSenderCombo.click()
  const senderListbox = page.getByRole('listbox', { name: '选择发送线路' })
  await senderListbox.waitFor({ state: 'visible' })
  await senderListbox.getByRole('option').filter({ hasText: 'UK Test Line' }).click()
  assert.match(await composeSenderCombo.innerText(), /UK Test Line/, 'MSG_SYNC: right sender changed independently')
  assert.match(await msgFilterCombo.innerText(), /CARD 2/, 'MSG_SYNC: changing right sender must NOT change left view filter')

  // Switching left filter back to 全部线路 immediately clears right sender
  await msgFilterCombo.click()
  await filterListbox.waitFor({ state: 'visible' })
  await filterListbox.getByRole('option').first().click()
  assert.match(await msgFilterCombo.innerText(), /全部线路/)
  assert.match(await composeSenderCombo.innerText(), /请选择发送线路/, 'MSG_SYNC: switching left filter to 全部线路 must clear right sender')

  // Select CARD 2 via left filter, then push a live hosted execution_revision bump (5 -> 6)
  // via /messages/clear-unread -> right sender MUST stay CARD 2 without vanishing or ownership-change error!
  await msgFilterCombo.click()
  await filterListbox.waitFor({ state: 'visible' })
  await filterListbox.getByRole('option').filter({ hasText: 'CARD 2' }).click()
  assert.match(await composeSenderCombo.innerText(), /CARD 2/)

  activeDesktopState = {
    ...activeDesktopState,
    revision: activeDesktopState.revision + 1,
    attention: { ...activeDesktopState.attention, unread_sms: 0 },
    lines: activeDesktopState.lines.map(l =>
      l.line_id === 'hosted-8986000000000000001' ? { ...l, execution_revision: 6 } : l,
    ),
  }
  const revSyncPromise = page.waitForResponse(r => r.url().endsWith('/api/desktop/messages/clear-unread'))
  await page.getByRole('button', { name: '全部已读', exact: true }).click()
  await revSyncPromise
  assert.match(await composeSenderCombo.innerText(), /CARD 2/, 'MSG_REV_STABLE: bumping execution_revision 5->6 must keep compose sender selected')
  assert.doesNotMatch(await page.locator('.dt-chat-composer').innerText(), /归属已变化|不可用/)

  await page.locator('.dt-chat-pane input[placeholder="+447700900123"]').fill('+8613900000777')
  await page.locator('.dt-chat-composer textarea').fill('即时状态验证短信')
  await page.locator('.dt-chat-composer').getByRole('button', { name: '发送', exact: true }).click()
  const smsConfirm = page.locator('dialog.mdd-dialog[open]')
  await smsConfirm.waitFor({ state: 'visible' })
  const smsSendPromise = page.waitForRequest(r => r.method() === 'POST' && r.url().endsWith('/api/desktop/messages/send'))
  await smsConfirm.getByRole('button', { name: '确认', exact: true }).click()
  await smsSendPromise
  assert.equal(smsSendRequests.length, 1)
  assert.equal(smsSendRequests[0].line_id, 'hosted-8986000000000000001')
  assert.equal(smsSendRequests[0].recipient, '+8613900000777')
  assert.equal(smsSendRequests[0].expected_execution_revision, 6, 'MSG_REV_STABLE: send payload must forward live execution_revision=6')

  // Left conversation card & right bubble immediately appear with "已发送" status badge
  const newConvoCard = page.locator('.dt-convo-card').filter({ hasText: '+8613900000777' })
  await newConvoCard.waitFor({ state: 'visible' })
  assert.match(await newConvoCard.locator('.dt-sms-status-tag').innerText(), /已发送/, 'MSG_SEND_UI: left thread card must immediately show 已发送 status tag')
  assert.match(await page.locator('.dt-bubble-row.out').last().innerText(), /即时状态验证短信[\s\S]*已发送/, 'MSG_SEND_UI: right outbound bubble must show 已发送')

  // Delivery receipt state push (submitted -> delivered) updates both left card & right bubble to "已送达 ✓"
  activeDesktopState = {
    ...activeDesktopState,
    revision: activeDesktopState.revision + 1,
    attention: { ...activeDesktopState.attention, unread_sms: 0 },
    conversations: activeDesktopState.conversations.map(c =>
      c.peer === '+8613900000777'
        ? {
            ...c,
            messages: c.messages.map(m => ({ ...m, state: 'delivered', delivery_state: 'delivered' })),
          }
        : c,
    ),
  }
  const deliverySyncPromise = page.waitForResponse(r => r.url().endsWith('/api/desktop/messages/clear-unread'))
  await page.getByRole('button', { name: '全部已读', exact: true }).click()
  await deliverySyncPromise
  assert.match(await newConvoCard.locator('.dt-sms-status-tag').innerText(), /已送达/, 'MSG_DELIVERY_UI: left thread card must update to 已送达 ✓')
  assert.match(await page.locator('.dt-bubble-row.out').last().innerText(), /已送达/, 'MSG_DELIVERY_UI: right outbound bubble must update to 已送达 ✓')

  // Re-opening "+ 新短信" after sending must have cleared prior recipient & draft body
  await page.getByRole('button', { name: '+ 新短信', exact: true }).click()
  assert.equal(await page.locator('.dt-chat-pane input[placeholder="+447700900123"]').inputValue(), '', 'MSG_SEND_RESET: composeRecipient must clear after send')
  assert.equal(await page.locator('.dt-chat-composer textarea').inputValue(), '', 'MSG_SEND_RESET: draftBody must clear after send')
  assert.match(await composeSenderCombo.innerText(), /CARD 2/, 'MSG_SYNC: re-entering compose preserves active left filter CARD 2')
  await page.getByRole('button', { name: '返回会话', exact: true }).click()

  await page.screenshot({ path: `${output}/desktop-messages.png`, fullPage: true })

  // 3. Desktop eSIM Mismatch Lock (H1)
  await page.locator('.dt-nav').getByRole('button', { name: 'eSIM (双源)', exact: true }).click()
  await page.getByRole('heading', { name: /双源 eSIM 管理/ }).waitFor({ state: 'visible' })
  await page.getByRole('button', { name: '本机读卡器直连 eSIM', exact: true }).click()

  assert.equal(await page.locator('[data-banner="esim-reader-mismatch"]').count(), 0, 'ESIM_MISMATCH: Reader A inventory matches Reader A initially')
  const esimReaderCombo = page.locator('.dt-page .dt-section').first().getByRole('combobox').first()
  await esimReaderCombo.click()
  await page.getByRole('listbox').getByRole('option', { name: /Reader B/ }).click()

  const mismatchBanner = page.locator('[data-banner="esim-reader-mismatch"]')
  await mismatchBanner.waitFor({ state: 'visible' })
  assert.match(await mismatchBanner.innerText(), /Reader B/)
  assert.match(await mismatchBanner.innerText(), /Reader A/)

  // InfoPopover still shows loaded reader A + currently selected reader B
  const esimInfoBtn = page.getByRole('button', { name: '查看 eUICC 芯片技术详情', exact: true })
  await esimInfoBtn.click()
  const esimPopover = page.locator('[role="dialog"][aria-label="eUICC 芯片详情"]')
  await esimPopover.waitFor({ state: 'visible' })
  const esimTechText = await esimPopover.innerText()
  assert.match(esimTechText, /已加载读卡器[\s\S]*Reader A/)
  assert.match(esimTechText, /当前选中读卡器[\s\S]*Reader B/)
  await page.keyboard.press('Escape')
  await esimPopover.waitFor({ state: 'detached' })

  assert.equal(await page.getByRole('button', { name: '+ 下载新 Profile (LPA)', exact: true }).isDisabled(), true, 'ESIM_MISMATCH: LPA download must be disabled')
  assert.equal(await page.getByRole('button', { name: '启用', exact: true }).isDisabled(), true, 'ESIM_MISMATCH: enable/disable must be disabled')
  assert.equal(await page.getByRole('button', { name: '改昵称', exact: true }).isDisabled(), true, 'ESIM_MISMATCH: rename must be disabled')
  assert.equal(await page.getByRole('button', { name: '物理删除', exact: true }).isDisabled(), true, 'ESIM_MISMATCH: physical delete must be disabled')
  assert.equal(await page.getByRole('button', { name: '多重确认手动重放', exact: true }).isDisabled(), true, 'ESIM_MISMATCH: manual replay must be disabled')

  await page.screenshot({ path: `${output}/desktop-esim-mismatch.png`, fullPage: true })
  await page.close()

  // =========================================================================
  // Part B: Core Softphone.jsx Mounted Scenarios (#/calls)
  // =========================================================================
  const corePage = await browser.newPage({ viewport: { width: 1280, height: 880 } })
  await corePage.addInitScript(() => localStorage.setItem('mdd-language', 'en'))
  corePage.on('pageerror', err => errors.push(err.message))

  const coreVowifiStarts = []
  const coreCellularStarts = []
  let activeCallId = ''
  let activeSessionId = ''
  let activeMode = ''
  let lastCellularCallId = ''

  await corePage.routeWebSocket('**/v1/browser/ws', ws => {
    ws.onMessage(() => {})
  })

  await corePage.routeWebSocket('**/fixture-media', socket => {
    socket.onMessage(message => {
      if (typeof message !== 'string') return
      const data = JSON.parse(message)
      if (data.type === 'browser.media.hello') {
        socket.send(JSON.stringify({ type: 'browser.media.claimed', challenge: 'fixture', resume_ticket: 'resume', connection_epoch: 1 }))
        socket.send(JSON.stringify({ type: 'browser.media.started', purpose: 'canary' }))
        socket.send(JSON.stringify({ type: 'browser.media.ready' }))
      }
    })
  })

  await corePage.route('**/*', async route => {
    const req = route.request()
    const url = new URL(req.url())
    const path = url.pathname
    if (!path.startsWith('/v1/') && !path.startsWith('/api/auth/')) return route.continue()

    if (path === '/api/auth/status') return route.fulfill({ json: { configured: true, authenticated: true, csrf: 'csrf-core-1' } })
    if (path === '/v1/lines') {
      return route.fulfill({
        json: {
          schema_version: 1,
          at: nowIso,
          lines: [
            {
              line_id: '1',
              operations: {
                vowifi_call: { ready: true, code: 'ready' },
                vowifi_sms: { ready: true },
                cellular_call: { ready: true, code: 'ready' },
                cellular_sms: { ready: true },
              },
              facts: [{ layer: 'ims', condition: 'ready', code: 'ims_registered', fresh: true }],
            },
          ],
        },
      })
    }
    if (path === '/v1/catalog/lines') {
      return route.fulfill({
        json: {
          schema_version: 1,
          revision: 1,
          defaults: { rekey_minutes: 0, ike_rekey_minutes: 0 },
          lines: [
            {
              id: '1',
              name: 'CN Primary Line',
              enabled: true,
              card_id: '8986000000000000001',
              sim: { imsi: '460000000000001', mcc: '460', mnc: '00', msisdn: '+8613900000001', imei: '350000000000001' },
              network: { egress_country: 'gb' },
            },
          ],
        },
      })
    }
    if (path === '/v1/devices') {
      return route.fulfill({
        json: {
          schema_version: 1,
          at: nowIso,
          devices: [
            {
              id: 'modem-cn-1',
              agent_id: 'cn-gateway-node',
              kind: 'modem',
              present: true,
              modem: {
                model: 'Test Modem',
                sim: { iccid: '8986000000000000001', msisdns: ['+8613900000001'], state: 'ready' },
                network: { registration: 'home', operator_name: 'CMCC', signal_percent: 90 },
              },
              endpoints: [{ association: 'exact', operation_candidate: true, line: { id: '1' }, card_ids: ['8986000000000000001'] }],
            },
          ],
        },
      })
    }
    if (path === '/v1/agents') return route.fulfill({ json: { schema_version: 1, at: nowIso, agents: [] } })
    if (path === '/v1/calls') return route.fulfill({ json: { calls: [] } })
    if (path.endsWith('/vowifi/provision')) return route.fulfill({ json: { enabled: true, generation: 'gen-1', browser_media: { outbound: true } } })
    if (path.endsWith('/vowifi/status')) {
      return route.fulfill({ json: { active_call: activeMode === 'vowifi' && activeCallId ? { call_id: activeCallId } : null } })
    }
    if (path.endsWith('/cellular/calls/status')) {
      return route.fulfill({
        json: {
          sessions: activeMode === 'cellular' && activeSessionId
            ? [{ session_id: activeSessionId, phase: 'active' }]
            : [],
        },
      })
    }
    if (path === '/v1/media/leases' || path === '/v1/cellular/media/leases') {
      if (req.method() === 'DELETE') return route.fulfill({ json: { released: true } })
      const leaseBody = req.postDataJSON()
      if (path === '/v1/cellular/media/leases' && leaseBody?.call_id) {
        lastCellularCallId = leaseBody.call_id
      }
      activeSessionId = `lease-softphone-${coreVowifiStarts.length + coreCellularStarts.length + 1}`
      return route.fulfill({ json: { session_id: activeSessionId, ws_path: '/fixture-media' } })
    }
    if (path.endsWith('/vowifi/calls/start') && req.method() === 'POST') {
      const body = req.postDataJSON()
      coreVowifiStarts.push(body)
      activeMode = 'vowifi'
      activeCallId = body.call_id
      return route.fulfill({ json: { ...body, accepted: true, code: 'active' } })
    }
    if (path.endsWith('/cellular/calls/start') && req.method() === 'POST') {
      const body = req.postDataJSON()
      coreCellularStarts.push(body)
      activeMode = 'cellular'
      activeCallId = lastCellularCallId || body.call_id || 'cell-call-1'
      return route.fulfill({ json: { ...body, session_id: body.session_id || activeSessionId, code: 'cellular_call_started', call_id: activeCallId } })
    }
    if (path.endsWith('/vowifi/calls/end') && req.method() === 'POST') {
      const body = req.postDataJSON()
      activeCallId = ''
      activeMode = ''
      return route.fulfill({ json: { ...body, accepted: true, code: 'ended' } })
    }
    if (path.endsWith('/cellular/calls/hangup') && req.method() === 'POST') {
      const body = req.postDataJSON()
      activeCallId = ''
      activeSessionId = ''
      activeMode = ''
      return route.fulfill({ json: { ...body, terminal_confirmed: true } })
    }
    if (path === '/v1/system/runtime') return route.fulfill({ json: { schema_version: 1, build_version: '2.3.0' } })
    if (path === '/v1/system/status') return route.fulfill({ json: { schema_version: 1 } })
    if (path === '/v1/system/alerts') return route.fulfill({ json: { schema_version: 1, alerts: [] } })
    if (path === '/v1/system/update/check') return route.fulfill({ json: { ok: true, current: '2.3.0', latest: '2.3.0', comparison_known: true, update_available: false } })
    if (path === '/v1/system/update/progress') return route.fulfill({ json: { schema_version: 1, state: 'idle', updated_at: nowIso } })
    if (path === '/v1/egress/exits') return route.fulfill({ json: { schema_version: 1, exits: [] } })
    if (path === '/v1/settings/preferences') return route.fulfill({ json: { revision: 1, preferences: { call_audio_buffer_ms: 160, audit_enabled: true, trusted_proxies: [] } } })
    if (path === '/v1/notifications/config') return route.fulfill({ json: { revision: 1, timezone: 'UTC' } })
    return route.fulfill({ json: { ok: true } })
  })

  await corePage.goto(`${vite.resolvedUrls.local[0]}#/calls`)
  await corePage.getByRole('heading', { name: 'Calls', exact: true }).waitFor()

  const coreDialInput = corePage.getByPlaceholder('Enter a number')
  await coreDialInput.waitFor({ state: 'visible' })

  // B1. Same-country VoWiFi (+86 on +86 line) -> zero confirm dialog, call proceeds & hangs up cleanly
  await coreDialInput.fill('+8613900000099')
  assert.equal(await corePage.locator('[data-banner="cross-country-dial"]').count(), 0, 'CORE_SAME_COUNTRY: no cross-country banner for +86 -> +86')
  const sameVoWiFiRes = corePage.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/vowifi/calls/start'))
  await corePage.getByRole('button', { name: 'Call', exact: true }).click()
  assert.equal(await corePage.locator('dialog.mdd-dialog[open]').count(), 0, 'CORE_VOWIFI_SAME_COUNTRY: must not open confirm dialog')
  await sameVoWiFiRes
  assert.equal(coreVowifiStarts.length, 1)
  await corePage.locator('button:has-text("✕")').first().click()
  await coreDialInput.waitFor({ state: 'visible' })

  // B2. Cross-country VoWiFi (+44 on +86 line, despite egress_country='gb') -> banner + single confirm (cancel aborts, confirm calls)
  await coreDialInput.fill('+447700900123')
  const coreCrossBanner = corePage.locator('[data-banner="cross-country-dial"]')
  await coreCrossBanner.waitFor({ state: 'visible' })
  assert.match(await coreCrossBanner.innerText(), /Cross-country call notice/)

  await corePage.getByRole('button', { name: 'Call', exact: true }).click()
  const coreDialog = corePage.locator('dialog.mdd-dialog[open]')
  await coreDialog.waitFor({ state: 'visible' })
  const vowifiCrossMsg = await coreDialog.innerText()
  assert.match(vowifiCrossMsg, /\+447700900123/)
  assert.match(vowifiCrossMsg, /Cross-country call warning/i)
  await coreDialog.getByRole('button', { name: 'Cancel', exact: true }).click()
  await coreDialog.waitFor({ state: 'detached' })
  assert.equal(coreVowifiStarts.length, 1, 'CORE_VOWIFI_CANCEL: cancelling cross-country confirm must abort call')

  await corePage.getByRole('button', { name: 'Call', exact: true }).click()
  await coreDialog.waitFor({ state: 'visible' })
  const crossVoWiFiRes = corePage.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/vowifi/calls/start'))
  await coreDialog.getByRole('button', { name: 'Confirm', exact: true }).click()
  await crossVoWiFiRes
  assert.equal(coreVowifiStarts.length, 2)
  assert.equal(coreVowifiStarts[1].callee, '+447700900123')
  await corePage.locator('button:has-text("✕")').first().click()
  await coreDialInput.waitFor({ state: 'visible' })

  // B3. Cellular + cross-country (+44 on +86 line) -> ONE merged confirm dialog containing {target} in EN locale
  await corePage.getByLabel(/Call via/i).selectOption('cellular')
  await coreDialInput.fill('+447700900123')
  await corePage.getByRole('button', { name: 'Call', exact: true }).click()
  await coreDialog.waitFor({ state: 'visible' })
  assert.equal(await coreDialog.count(), 1, 'CORE_CELLULAR_MERGED: must show exactly ONE merged confirm dialog')
  const mergedText = await coreDialog.innerText()
  assert.match(mergedText, /cellular modem/i)
  assert.match(mergedText, /\+447700900123/, 'CORE_CELLULAR_MERGED: EN merged prompt must include {target}')
  assert.match(mergedText, /cross-country/i)
  const cellRes = corePage.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/cellular/calls/start'))
  await coreDialog.getByRole('button', { name: 'Confirm', exact: true }).click()
  await cellRes
  assert.equal(coreCellularStarts.length, 1)
  assert.equal(coreCellularStarts[0].callee, '+447700900123')
  assert.equal(await corePage.locator('dialog.mdd-dialog[open]').count(), 0, 'CORE_CELLULAR_MERGED: no second confirm dialog after merged confirm')
  await corePage.locator('button:has-text("✕")').first().click()
  await coreDialInput.waitFor({ state: 'visible' })

  await corePage.screenshot({ path: `${output}/core-softphone-cross-country.png`, fullPage: true })
  await corePage.close()

  assert.deepEqual(errors, [])
  console.log('PASS: Desktop Calls/Messages/eSIM & Core Softphone walkthrough regressions verified in headless Chromium')
} finally {
  await browser?.close()
  await vite.close()
}
