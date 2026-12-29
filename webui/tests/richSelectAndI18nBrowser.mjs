import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { createServer } from 'vite'
import { chromium } from 'playwright-core'

const output = process.env.MDD_BROWSER_EVIDENCE || 'browser-evidence/rich-select-i18n'
await mkdir(output, { recursive: true })
const vite = await createServer({ server: { host: '127.0.0.1', port: 0 } })
const errors = []

const catalogLines = [
  {
    id: '1',
    name: 'UK Main VoWiFi',
    enabled: true,
    card_id: '89441100001234562420',
    sim: { imsi: '234150000002420', mcc: '234', mnc: '15', msisdn: '+447700900123', imei: '351234567890123' },
    network: { egress_country: 'gb' },
    ims: { apn: 'ims' },
  },
  {
    id: '2',
    name: 'HK Backup 4G',
    enabled: true,
    card_id: '89852000009988776655',
    sim: { imsi: '454000000006655', mcc: '454', mnc: '00', msisdn: '+85251234567', imei: '351234567890124' },
    network: { egress_country: 'hk' },
    ims: { apn: 'ims' },
  },
  {
    id: '3',
    name: 'US Roaming eSIM',
    enabled: true,
    card_id: '89012600001122334455',
    sim: { imsi: '310260000004455', mcc: '310', mnc: '260', msisdn: '+12065550199', imei: '351234567890125' },
    network: { egress_country: 'us' },
    ims: { apn: 'fast.t-mobile.com' },
  },
  {
    id: '4',
    name: 'DE Office Card',
    enabled: false,
    card_id: '89490100005544332211',
    sim: { imsi: '262010000002211', mcc: '262', mnc: '01', msisdn: '+4915123456789', imei: '351234567890126' },
    network: { egress_country: 'de' },
    ims: { apn: 'ims' },
  },
  {
    id: '5',
    name: 'JP Travel SIM',
    enabled: true,
    card_id: '89811000007788999876',
    sim: { imsi: '440100000009876', mcc: '440', mnc: '10', msisdn: '+819012345678', imei: '351234567890127' },
    network: { egress_country: 'jp' },
    ims: { apn: 'ims' },
  },
]

const lineProjections = catalogLines.map((line, index) => ({
  line_id: line.id,
  operations: {
    vowifi_call: { ready: index === 0 || index === 2 || index === 4, code: index === 3 ? 'line_disabled' : 'ready' },
    vowifi_sms: { ready: index === 0 || index === 2 || index === 4 },
    cellular_call: { ready: index === 1 },
    cellular_sms: { ready: index === 1 },
  },
  facts: [
    { layer: 'ims', condition: index === 3 ? 'blocked' : 'ready', code: index === 3 ? 'line_disabled' : 'ims_registered', fresh: true },
    { layer: 'tunnel', condition: index === 3 ? 'blocked' : 'ready', code: index === 3 ? 'line_disabled' : 'tunnel_up', fresh: true },
  ],
}))

const devicesPayload = [
  {
    id: 'reader-uk',
    agent_id: 'london-arm64',
    process_generation: 'gen-uk',
    kind: 'reader',
    observed_only: false,
    reader: {
      reader_name: 'ACS ACR39U ICC Reader 00 00',
      card_present: true,
      card_id: '89441100001234562420',
      sim: { iccid: '89441100001234562420', msisdns: ['+447700900123'], operator_name: 'Vodafone UK', state: 'ready' },
      euicc: {
        eid: '89049032000001112222333344445555',
        profiles_available: true,
        profile_management: true,
        profile_download: true,
        profiles: [{ iccid: '89441100001234562420', state: 'enabled', nickname: 'UK Main VoWiFi', service_provider_name: 'Vodafone UK' }],
      },
    },
    endpoints: [{ association: 'exact', operation_candidate: true, line: { id: '1' }, card_ids: ['89441100001234562420'] }],
  },
  {
    id: 'modem-hk',
    agent_id: 'hk-x86-node',
    process_generation: 'gen-hk',
    kind: 'modem',
    mode: 'adapted',
    observed_only: false,
    modem: {
      model: 'Quectel EC25',
      attachment_id: 'usb-1-2',
      equipment_id: '351234567890124',
      sim: { iccid: '89852000009988776655', msisdns: ['+85251234567'], state: 'ready', sms_configured: true },
      network: { registration: 'home', operator_name: 'CSL HK', data: 'connected', data_guard: 'protected', signal_percent: 84 },
      policy: { revision: 1, state: 'ready', connection_available: true, desired: { cellular_enabled: true, connection_enabled: true } },
    },
    endpoints: [{ association: 'exact', operation_candidate: true, line: { id: '2' }, card_ids: ['89852000009988776655'] }],
  },
  {
    id: 'reader-jp',
    agent_id: 'tokyo-mac',
    process_generation: 'gen-jp',
    kind: 'reader',
    observed_only: false,
    reader: {
      reader_name: 'Identiv uTrust 3700 F',
      card_present: true,
      card_id: '89811000007788999876',
      sim: { iccid: '89811000007788999876', msisdns: ['+819012345678'], operator_name: 'NTT Docomo', state: 'ready' },
    },
    endpoints: [{ association: 'exact', operation_candidate: true, line: { id: '5' }, card_ids: ['89811000007788990011'] }],
  },
  {
    id: 'reader-old',
    agent_id: 'retired-agent',
    process_generation: 'gen-old',
    kind: 'reader',
    observed_only: true,
    last_observed_at: '2026-12-01T10:00:00Z',
    reader: {
      reader_name: 'Historical Reader 01',
      card_present: true,
      card_id: '89490100005544332211',
      euicc: {
        eid: '89049032000009998888777766665555',
        profiles_available: true,
        profiles: [],
      },
    },
    endpoints: [{ association: 'exact', operation_candidate: false, line: { id: '4' }, card_ids: ['89490100005544332211'] }],
  },
]

let browser
try {
  await vite.listen()
  browser = await chromium.launch({ channel: 'chrome', headless: true })
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 } })
  await page.addInitScript(() => {
    if (!localStorage.getItem('mdd-language')) localStorage.setItem('mdd-language', 'en')
  })
  page.on('pageerror', error => errors.push(error.message))

  let delaySystemStatus = true
  let snapshotTimestamp = new Date().toISOString()

  await page.routeWebSocket('**/v1/browser/ws', ws => {
    // Keep closed on demand when testing disconnected transport status
    ws.onMessage(() => {})
  })

  await page.route('**/*', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (!path.startsWith('/v1/') && !path.startsWith('/api/auth/')) return route.continue()

    if (request.method() === 'GET') {
      if (path === '/v1/system/status' && delaySystemStatus) {
        delaySystemStatus = false
        await new Promise(resolve => setTimeout(resolve, 120))
      }
      if (path === '/api/auth/status') return route.fulfill({ json: { configured: true, authenticated: true, csrf: 'csrf-1' } })
      if (path === '/api/auth/agent-credentials') {
        return route.fulfill({
          json: {
            mode: 'scoped',
            legacy_fallback_enabled: false,
            active: ['london-arm64', 'hk-x86-node', 'tokyo-mac', 'offline-arm64-box'],
            revoked: [],
            metadata: {
              'london-arm64': { label: 'London ARM64 Gateway', region: 'UK' },
              'tokyo-mac': { label: 'Tokyo Mac Mini', region: 'JP' },
            },
          },
        })
      }
      if (path === '/v1/lines') return route.fulfill({ json: { schema_version: 1, at: snapshotTimestamp, lines: lineProjections } })
      if (path === '/v1/catalog/lines') return route.fulfill({ json: { schema_version: 1, revision: 3, defaults: { rekey_minutes: 0, ike_rekey_minutes: 0 }, lines: catalogLines } })
      if (path === '/v1/devices') return route.fulfill({ json: { schema_version: 1, at: snapshotTimestamp, devices: devicesPayload } })
      if (path === '/v1/agents') {
        return route.fulfill({
          json: {
            schema_version: 1,
            at: snapshotTimestamp,
            agents: [
              { agent_id: 'london-arm64', label: 'London ARM64 Gateway', region: 'UK', process_generation: 'gen-uk', last_seen: snapshotTimestamp, last_report: snapshotTimestamp, topology: { host: { platform: 'linux', architecture: 'arm64', build_version: '2.3.0', storage: { state: 'ok', used_percent: 40 } }, readers: [devicesPayload[0].reader], modems: [] } },
              { agent_id: 'hk-x86-node', process_generation: 'gen-hk', last_seen: snapshotTimestamp, last_report: snapshotTimestamp, topology: { host: { platform: 'linux', architecture: 'amd64', build_version: '2.3.0', storage: { state: 'ok', used_percent: 32 } }, readers: [], modems: [devicesPayload[1].modem] } },
              { agent_id: 'tokyo-mac', label: 'Tokyo Mac Mini', region: 'JP', process_generation: 'gen-jp', last_seen: snapshotTimestamp, last_report: snapshotTimestamp, topology: { host: { platform: 'macos', architecture: 'arm64', build_version: '2.3.0', storage: { state: 'ok', used_percent: 50 } }, readers: [devicesPayload[2].reader], modems: [] } },
            ],
          },
        })
      }
      if (path === '/v1/egress/exits') return route.fulfill({ json: { schema_version: 1, exits: [{ country: 'gb', ready: true, node: 'UK-London-01' }] } })
      if (path === '/v1/egress/config') {
        return route.fulfill({
          json: {
            revision: 2,
            config: {
              enabled: true,
              profiles: {
                donor1: { name: 'HK 4G Donor', type: 'cellular_sim', sim_iccid: '89852000009988776655' },
              },
              exits: { gb: { enabled: true, profile_id: 'donor1', keywords: ['UK'] } },
            },
          },
        })
      }
      if (path.endsWith('/cellular/data/budget')) {
        return route.fulfill({ json: { revision: 1, limit_bytes: 0, used_bytes: 0, reserved_bytes: 0, uncertain_bytes: 0, owner_state: 'stopped' } })
      }
      if (path === '/v1/euiccs') {
        return route.fulfill({
          json: {
            euiccs: [{
              agent_id: 'london-arm64',
              reader_name: 'ACS ACR39U ICC Reader 00 00',
              euicc: devicesPayload[0].reader.euicc,
            }],
          },
        })
      }
      if (path.endsWith('/deletions')) return route.fulfill({ json: { deletions: [] } })
      if (path.endsWith('/notification-archives')) return route.fulfill({ json: { archives: [] } })
      if (path === '/v1/system/runtime') return route.fulfill({ json: { schema_version: 1, build_version: '2.3.0' } })
      if (path === '/v1/system/status') return route.fulfill({ json: { schema_version: 1 } })
      if (path === '/v1/system/alerts') {
        return route.fulfill({
          json: {
            schema_version: 1,
            alerts: [{ key: 'disk-1', occurrence: 'occ-1', severity: 'critical', code: 'disk_critical', scope: 'host', acknowledged: false, last_observed: snapshotTimestamp }],
          },
        })
      }
      if (path === '/v1/system/update/check') {
        return route.fulfill({
          json: {
            ok: true,
            current: '2.2.0',
            latest: '2.3.0',
            comparison_known: true,
            update_available: true,
            stars: 128,
            release_url: 'https://github.com/lovitus/mdd-sim-gateway/releases/tag/v2.3.0',
            notes: 'Fleet UX & RichSelect release',
          },
        })
      }
      if (path === '/v1/system/update/progress') return route.fulfill({ json: { schema_version: 1, state: 'idle', updated_at: snapshotTimestamp } })
      if (path.includes('/vowifi/provision')) return route.fulfill({ json: { enabled: true, generation: 'gen-1', browser_media: { outbound: true } } })
      if (path.includes('/vowifi/status')) return route.fulfill({ json: { active: false } })
      if (path.includes('/calls')) {
        return route.fulfill({
          json: {
            calls: [
              { id: 'call-1', line_id: '1', peer: '+442079460000', direction: 'in', status: 'answered', start_ts: Math.floor(Date.now() / 1000) - 120, transport: 'vowifi' },
            ],
          },
        })
      }
      if (path === '/v1/settings/preferences') return route.fulfill({ json: { revision: 1, preferences: { call_audio_buffer_ms: 160, audit_enabled: true, trusted_proxies: [] } } })
      if (path === '/v1/notifications/config') return route.fulfill({ json: { revision: 1, timezone: 'UTC' } })
      if (path === '/v1/settings/web') return route.fulfill({ status: 404, json: { code: 'not_found' } })
      if (path === '/v1/settings/host-modem') return route.fulfill({ status: 404, json: { code: 'not_found' } })
    }
    return route.fulfill({ json: { ok: true } })
  })

  await page.goto(vite.resolvedUrls.local[0] + '#/calls')
  await page.getByRole('heading', { name: 'Calls', exact: true }).waitFor()
  // Wait long enough for the delayed /v1/system/status response to resolve after /v1/system/update/check
  await page.waitForTimeout(300)

  // 1. Verify systemMeta functional merge (update badge + stars NOT wiped by systemStatus) & lovitus repo URL & sidebar critical dot
  assert.equal(await page.locator('.u-version.has-update').count(), 1, 'SYSTEM_META_MERGE: systemStatus must not wipe update_available badge')
  assert.equal(await page.locator('.u-star-link b').innerText(), '128', 'SYSTEM_META_MERGE: systemStatus must not wipe GitHub star count')
  const issueHref = await page.locator('.u-feedback-link').getAttribute('href')
  assert.equal(issueHref, 'https://github.com/lovitus/mdd-sim-gateway/issues/new/choose', 'REPO_URL: feedback link must target lovitus/mdd-sim-gateway')
  assert.ok(await page.locator('.u-sidebar nav button .u-nav-dot.critical').count() >= 1, 'SIDEBAR_ALERTS: critical host/fleet alert dot must stay visible in sidebar')

  // 2. Verify RichSelect in SimSelector (Calls page)
  const simCombo = page.getByRole('combobox', { name: /Active SIM \/ line/i })
  await simCombo.waitFor({ state: 'visible' })
  const triggerText = await simCombo.innerText()
  assert.match(triggerText, /UK Main VoWiFi/, 'RICH_SELECT_TRIGGER: must display line nickname prominently')
  assert.match(triggerText, /\+447700900123/, 'RICH_SELECT_TRIGGER: must display phone number alongside nickname')
  assert.match(triggerText, /894411…2420/, 'RICH_SELECT_TRIGGER: must display middle-truncated ICCID')

  // Open listbox and test search + keyboard navigation
  await simCombo.click()
  assert.equal(await simCombo.getAttribute('aria-expanded'), 'true', 'RICH_SELECT_ARIA: aria-expanded must be true when open')
  const listbox = page.getByRole('listbox')
  await listbox.waitFor({ state: 'visible' })
  assert.equal(await listbox.getByRole('option').count(), 5, 'RICH_SELECT_OPTIONS: all 5 lines rendered as ARIA options')
  await page.screenshot({ path: `${output}/rich-select-open-listbox.png`, fullPage: true })

  // Search by full 20-digit ICCID (even though UI renders middle-truncated 898520…6655!)
  const searchInput = page.getByRole('searchbox', { name: /Filter|Search/i })
  await searchInput.waitFor({ state: 'visible' })
  await searchInput.fill('89852000009988776655')
  assert.equal(await listbox.getByRole('option').count(), 1, 'RICH_SELECT_SEARCH: full ICCID must match middle-truncated option')
  assert.match(await listbox.getByRole('option').first().innerText(), /HK Backup 4G/)
  assert.match(await listbox.getByRole('option').first().innerText(), /898520…6655/)

  // Search by Agent label/host
  await searchInput.fill('Tokyo Mac Mini')
  assert.equal(await listbox.getByRole('option').count(), 1, 'RICH_SELECT_SEARCH: agent label/host must filter matching line')
  assert.match(await listbox.getByRole('option').first().innerText(), /JP Travel SIM/)

  // Escape closes without changing selection
  await page.keyboard.press('Escape')
  assert.equal(await simCombo.getAttribute('aria-expanded'), 'false', 'RICH_SELECT_KEYBOARD: Escape closes popup')
  assert.match(await simCombo.innerText(), /UK Main VoWiFi/, 'RICH_SELECT_KEYBOARD: Escape preserves prior selection')

  // Reopen, filter by last-4 ICCID, press Enter to select
  await simCombo.click()
  await page.getByRole('searchbox', { name: /Filter|Search/i }).fill('9876')
  await page.keyboard.press('Enter')
  assert.match(await simCombo.innerText(), /JP Travel SIM/, 'RICH_SELECT_KEYBOARD: Enter commits highlighted option')
  assert.match(await simCombo.innerText(), /\+819012345678/)
  assert.match(await simCombo.innerText(), /898110…9876/)

  await page.screenshot({ path: `${output}/rich-select-calls-desktop.png`, fullPage: true })

  // 3. Verify RichSelect on Egress Data SIM donor selector & eSIM Reader selector
  await page.goto(vite.resolvedUrls.local[0] + '#/egress')
  await page.getByRole('heading', { name: 'Proxy library', exact: true }).waitFor()
  const donorCombo = page.locator('.u-proxy-row').getByRole('combobox').first()
  await donorCombo.waitFor({ state: 'visible' })
  await page.waitForFunction(
    () => /HK Backup 4G/.test(document.querySelector('.u-proxy-row [role="combobox"]')?.innerText || ''),
    null,
    { timeout: 5000 },
  )
  const donorText = await donorCombo.innerText()
  assert.match(donorText, /HK Backup 4G/, 'EGRESS_DONOR_SELECT: must show SIM nickname')
  assert.match(donorText, /\+85251234567/, 'EGRESS_DONOR_SELECT: must show phone number')
  assert.match(donorText, /898520…6655/, 'EGRESS_DONOR_SELECT: must show middle-truncated ICCID')

  await page.goto(vite.resolvedUrls.local[0] + '#/esim')
  const readerCombo = page.getByRole('combobox', { name: 'Reader', exact: true })
  await readerCombo.waitFor({ state: 'visible' })
  assert.match(await readerCombo.innerText(), /894411…2420/, 'ESIM_READER_SELECT: must show middle-truncated ICCID')

  // 4. Verify Chinese (zh) translations for Softphone & stale-snapshot transport states
  snapshotTimestamp = '2020-01-01T00:00:00Z'
  await page.evaluate(() => localStorage.setItem('mdd-language', 'zh'))
  await page.reload()
  await page.goto(vite.resolvedUrls.local[0] + '#/calls')
  await page.getByRole('heading', { name: '通话', exact: true }).waitFor()
  const staleNote = page.getByText('当前设备状态未确认，以下保留上次观测')
  await staleNote.waitFor({ state: 'visible' })
  const staleContainerText = await page.locator('.u-content > .u-note').first().innerText()
  assert.doesNotMatch(staleContainerText, /\bconnected\b|\bdisconnected\b|\bunknown\b/, 'ZH_I18N: transport state keys must translate to Chinese')
  assert.match(staleContainerText, /已连接|未连接|未知/)

  // Softphone Chinese call history strings & selection count
  await page.getByLabel('通话记录范围').selectOption('line')
  await page.getByRole('combobox', { name: '当前 SIM/线路', exact: true }).click()
  await page.getByRole('option').filter({ hasText: 'UK Main VoWiFi' }).click()
  const recentCardText = await page.locator('.mdd-phone-layout > .card').nth(1).innerText()
  assert.doesNotMatch(recentCardText, /↙ Incoming|↗ Outgoing|\banswered\b/i, 'ZH_I18N: Softphone call direction and status must translate to Chinese')
  await page.getByRole('button', { name: '选择', exact: true }).click()
  await page.locator('.mdd-phone-layout .hover-row').first().click()
  assert.doesNotMatch(await page.locator('.mdd-phone-layout > .card').nth(1).innerText(), /\bselected\b/i, 'ZH_I18N: Softphone selected count must translate to Chinese')

  // Mobile layout no horizontal overflow check
  await page.setViewportSize({ width: 390, height: 844 })
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), 'MOBILE_OVERFLOW: Calls page with RichSelect must not overflow 390px viewport')

  assert.deepEqual(errors, [])
  console.log('PASS: RichSelect 2-line combobox, middle-ellipsis ICCID, search, keyboard, systemMeta merge, lovitus URLs, and zh i18n')
} finally {
  await browser?.close()
  await vite.close()
}
