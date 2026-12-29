// Real headless Chrome Playwright E2E test mounting the full production React <App />
// against synthetic Core HTTP + /v1/browser/ws endpoints (zero live carrier/SIM contact).
// Verifies:
//   1. Owner login, HostedLine ("Hosted · Home PC" + host_only) rendering with devices=[],
//      owner-only Family & Access (with OTP warning) + Usage & CDR panels, and clean logout.
//   2. Member login ("alice", role="member"): ZERO admin HTTP requests, strict 3-tab
//      communication nav + hash clamping, My Usage panel (/v1/usage/me), send-only SMS banner
//      (read_received_sms=false), structured destination_rejected & quota_exceeded feedback
//      keeping compose draft editable, and ring-only incoming call with Answer disabled.
import assert from 'node:assert/strict'
import { createServer } from 'vite'
import { chromium } from 'playwright-core'

const ADMIN_PATH_PREFIXES = [
  '/v1/agents',
  '/v1/devices',
  '/v1/catalog',
  '/v1/imei-pool',
  '/v1/euiccs',
  '/v1/egress',
  '/v1/system',
  '/v1/notifications',
  '/v1/access',
  '/v1/usage/ledger',
  '/v1/updates',
]

const HOSTED_LINE_ID = 'hosted-8901260123456789012'
const HOSTED_ICCID = '8901260123456789012'

const vite = await createServer({ server: { host: '127.0.0.1', port: 0 } })
let browser

try {
  await vite.listen()
  browser = await chromium.launch({
    channel: 'chrome',
    headless: true,
    args: [
      '--use-fake-ui-for-media-stream',
      '--use-fake-device-for-media-stream',
      '--autoplay-policy=no-user-gesture-required',
    ],
  })

  const page = await browser.newPage({ viewport: { width: 1280, height: 960 } })
  const pageErrors = []
  const memberAdminHits = []
  const smsAttempts = []

  let session = null // null | { username, role, principal_id, grant_revision }
  let memberRingActive = false
  let wsClients = []

  page.on('pageerror', err => pageErrors.push(err.message))

  const ownerSnapshotPayload = () => ({
    type: 'browser.snapshot',
    schema_version: 2,
    sequence: 1,
    at: new Date().toISOString(),
    projection: 'admin',
    principal_id: 'owner',
    role: 'owner',
    grant_revision: 1,
    complete: true,
    agents: [{ agent_id: 'agent-win-home', label: 'Home PC', connected: true, meta: { hostname: 'home-pc' } }],
    devices: [],
    catalog: {
      revision: 1,
      lines: [
        {
          id: HOSTED_LINE_ID,
          name: 'Home VoWiFi Line',
          card_id: HOSTED_ICCID,
          enabled: true,
          execution_mode: 'agent_hosted',
          management: 'host_only',
          provider_kind: 'windows_local_vowifi',
          host_agent_id: 'agent-win-home',
          host_label: 'Home PC',
          presence_state: 'online',
          sms_ready: true,
          voice_ready: true,
          execution_revision: 3,
          sim: { msisdn: '+14155550101' },
        },
      ],
    },
    lines: [
      {
        line_id: HOSTED_LINE_ID,
        execution_mode: 'agent_hosted',
        management: 'host_only',
        provider_kind: 'windows_local_vowifi',
        host_agent_id: 'agent-win-home',
        host_label: 'Home PC',
        presence_state: 'online',
        sms_ready: true,
        voice_ready: true,
        execution_revision: 3,
        msisdn: '+14155550101',
        operations: {
          vowifi_sms: { ready: true },
          vowifi_call: { ready: true },
        },
      },
    ],
    voice_routes: [
      {
        line_id: HOSTED_LINE_ID,
        card_id: HOSTED_ICCID,
        execution_kind: 'agent_hosted',
        provider_kind: 'windows_local_vowifi',
        host_agent_id: 'agent-win-home',
        host_label: 'Home PC',
        presence_state: 'online',
        voice_ready: true,
        quarantined: false,
        execution_revision: 3,
      },
    ],
    hosted_calls: [],
    cellular_calls: [],
  })

  const memberLinesPayload = () => ({
    at: new Date().toISOString(),
    projection: 'communication',
    principal_id: 'usr-alice',
    role: 'member',
    grant_revision: 3,
    complete: true,
    lines: [
      {
        line_id: HOSTED_LINE_ID,
        name: 'Home VoWiFi Line',
        card_id: HOSTED_ICCID,
        msisdn: '+14155550101',
        execution_mode: 'agent_hosted',
        management: 'host_only',
        provider_kind: 'windows_local_vowifi',
        host_label: 'Home PC',
        presence_state: 'online',
        sms_ready: true,
        voice_ready: true,
        execution_revision: 3,
        grant_id: 'gr-alice-1',
        media_privacy_policy: 'relay_only',
        capabilities: {
          view_availability: true,
          dial_outbound: true,
          receive_incoming_ring: true,
          answer_incoming: false,
          send_sms: true,
          read_received_sms: false,
          view_history: 'own_only',
          media_privacy_policy: 'relay_only',
        },
        operations: {
          vowifi_sms: { ready: true },
          vowifi_call: { ready: true },
        },
      },
    ],
    voice_routes: [
      {
        line_id: HOSTED_LINE_ID,
        card_id: HOSTED_ICCID,
        execution_kind: 'agent_hosted',
        provider_kind: 'windows_local_vowifi',
        host_label: 'Home PC',
        presence_state: 'online',
        voice_ready: true,
        quarantined: false,
        execution_revision: 3,
      },
    ],
    hosted_calls: memberRingActive
      ? [
          {
            incoming_event_id: 'inc-evt-ring-only',
            call_id: 'call-ring-only',
            line_id: HOSTED_LINE_ID,
            card_id: HOSTED_ICCID,
            caller: '+14155550199',
            state: 'ringing_in',
            actionable: true,
            answered_elsewhere: false,
            execution_revision: 3,
          },
        ]
      : [],
  })

  await page.routeWebSocket('**/v1/browser/ws**', ws => {
    wsClients.push(ws)
    if (session?.role === 'owner') {
      ws.send(JSON.stringify(ownerSnapshotPayload()))
    } else if (session?.role === 'member') {
      ws.send(JSON.stringify({
        type: 'browser.snapshot',
        schema_version: 2,
        sequence: 1,
        ...memberLinesPayload(),
        agents: [],
        catalog: { lines: [] },
        cellular_calls: [],
      }))
    }
    ws.onClose(() => {
      wsClients = wsClients.filter(item => item !== ws)
    })
  })

  await page.route('**/api/**', async route => {
    const req = route.request()
    const path = new URL(req.url()).pathname
    const method = req.method()

    if (path === '/api/auth/status') {
      if (!session) {
        return route.fulfill({ json: { configured: true, authenticated: false, username: 'admin' } })
      }
      return route.fulfill({
        json: {
          configured: true,
          authenticated: true,
          username: session.username,
          account_id: 'default',
          principal_id: session.principal_id,
          role: session.role,
          grant_revision: session.grant_revision,
          csrf: 'csrf-fixture-token',
          token: 'session-fixture-token',
        },
      })
    }

    if (path === '/api/auth/login' && method === 'POST') {
      const body = req.postDataJSON()
      if (body.username === 'alice') {
        session = { username: 'alice', role: 'member', principal_id: 'usr-alice', grant_revision: 3 }
      } else {
        session = { username: body.username || 'admin', role: 'owner', principal_id: 'owner', grant_revision: 1 }
      }
      return route.fulfill({
        json: {
          ok: true,
          authenticated: true,
          username: session.username,
          account_id: 'default',
          principal_id: session.principal_id,
          role: session.role,
          grant_revision: session.grant_revision,
          csrf: 'csrf-fixture-token',
          token: 'session-fixture-token',
        },
      })
    }

    if (path === '/api/auth/logout' && method === 'POST') {
      session = null
      return route.fulfill({ json: { ok: true } })
    }

    return route.fulfill({ status: 404, json: { code: 'not_found' } })
  })

  await page.route('**/v1/**', async route => {
    const req = route.request()
    const path = new URL(req.url()).pathname
    const method = req.method()

    if (session?.role === 'member') {
      if (ADMIN_PATH_PREFIXES.some(prefix => path.startsWith(prefix))) {
        memberAdminHits.push(`${method} ${path}`)
        return route.fulfill({ status: 403, json: { code: 'owner_required', layer: 'authorization' } })
      }
    }

    if (path === '/v1/lines') {
      if (session?.role === 'member') return route.fulfill({ json: memberLinesPayload() })
      return route.fulfill({ json: { lines: ownerSnapshotPayload().lines, voice_routes: ownerSnapshotPayload().voice_routes } })
    }
    if (path === '/v1/devices') return route.fulfill({ json: { devices: [] } })
    if (path === '/v1/agents') return route.fulfill({ json: { agents: ownerSnapshotPayload().agents } })
    if (path === '/v1/catalog/lines') return route.fulfill({ json: ownerSnapshotPayload().catalog })
    if (path === '/v1/system/status') return route.fulfill({ json: { version: '2.3.0', build_version: '2.3.0', host_alerts: [] } })
    if (path === '/v1/updates/check') return route.fulfill({ json: { ok: true, update_available: false, comparison_known: true, latest: '2.3.0' } })
    if (path === '/v1/updates/progress') return route.fulfill({ json: { state: 'idle' } })
    if (path === '/v1/settings/runtime') return route.fulfill({ json: { timezone: 'UTC' } })
    if (path === '/v1/settings/security') return route.fulfill({ json: { audit_enabled: true, trusted_proxies: [] } })
    if (path === '/v1/settings/updates') return route.fulfill({ json: { proxy_mode: 'auto' } })
    if (path === '/v1/settings/voice') return route.fulfill({ json: { cellular_audio_buffer_ms: 500 } })
    if (path === '/v1/settings/rekey') return route.fulfill({ json: { minutes: 60, ike_minutes: 120, catalog_revision: 1 } })
    if (path === '/v1/settings/device-defaults') return route.fulfill({ json: { cellular_enabled: false, vowifi_enabled: false } })
    if (path === '/v1/settings/hardware') return route.fulfill({ json: { modem_backend: 'auto', runtime: 'auto' } })
    if (path === '/v1/settings/ring-timeout') return route.fulfill({ json: { ring_timeout: 45 } })
    if (path === '/v1/egress/proxies') return route.fulfill({ json: { profiles: {} } })
    if (path === '/v1/access/principals') {
      return route.fulfill({
        json: {
          principals: [
            { id: 'owner', username: 'admin', display_name: 'Owner', role: 'owner', grant_revision: 1 },
            { id: 'usr-alice', username: 'alice', display_name: 'Alice', role: 'member', grant_revision: 3 },
          ],
        },
      })
    }
    if (path === '/v1/access/grants') {
      return route.fulfill({
        json: {
          grants: [
            {
              id: 'gr-alice-1',
              principal_id: 'usr-alice',
              line_id: HOSTED_LINE_ID,
              capabilities: {
                view_availability: true,
                dial_outbound: true,
                receive_incoming_ring: true,
                answer_incoming: false,
                send_sms: true,
                read_received_sms: false,
                view_history: 'own_only',
                media_privacy_policy: 'relay_only',
              },
              destination_policy: { allowed_countries: ['US'], denied_countries: ['JM'] },
              usage_quota: { window: 'monthly', max_call_minutes: 30, max_sms_parts: 2 },
            },
          ],
        },
      })
    }
    if (path === '/v1/usage/ledger') {
      return route.fulfill({
        json: {
          summary: { call_minutes_used: 4, sms_parts_used: 2, uncertain_operations: 0, resets_at: '2027-01-01T00:00:00Z' },
          entries: [
            { id: 'led-1', kind: 'sms', principal_id: 'usr-alice', line_id: HOSTED_LINE_ID, destination: '+14155550100', dest_country: 'US', status: 'settled', sms_parts: 2 },
          ],
        },
      })
    }
    if (path === '/v1/usage/me') {
      return route.fulfill({
        json: {
          summary: { window: 'monthly', call_minutes_used: 4, sms_parts_used: 2, resets_at: '2027-01-01T00:00:00Z' },
          lines: [
            {
              line_id: HOSTED_LINE_ID,
              quota: { window: 'monthly', max_call_minutes: 30, max_sms_parts: 2 },
              summary: { call_minutes_used: 4, sms_parts_used: 2 },
            },
          ],
          entries: [
            { id: 'led-1', kind: 'sms', line_id: HOSTED_LINE_ID, destination: '+14155550100', dest_country: 'US', status: 'settled', sms_parts: 2 },
          ],
        },
      })
    }
    if (path === '/v1/messages/conversations') return route.fulfill({ json: { conversations: [] } })
    if (path === '/v1/messages') return route.fulfill({ json: { messages: [] } })
    if (path === '/v1/calls') return route.fulfill({ json: { calls: [] } })
    if (path.endsWith('/allowance')) return route.fulfill({ json: { revision: 1 } })
    if (path.endsWith('/messages/send') && method === 'POST') {
      const body = req.postDataJSON()
      smsAttempts.push(body)
      if (body.recipient === '+18765550199') {
        return route.fulfill({
          status: 403,
          json: {
            code: 'destination_rejected',
            layer: 'number_policy',
            dispatch_state: 'not_dispatched',
            dispatched: false,
            retryable: false,
            reason: 'country_not_allowed',
            normalized_e164: '+18765550199',
            dest_country: 'JM',
            number_class: 'standard',
          },
        })
      }
      return route.fulfill({
        status: 403,
        json: {
          code: 'quota_exceeded',
          layer: 'usage_ledger',
          dispatch_state: 'not_dispatched',
          dispatched: false,
          retryable: false,
          window: 'monthly',
          metric: 'sms_parts',
          limit: 2,
          used: 2,
          reserved: 0,
          requested: 1,
          resets_at: '2027-01-01T00:00:00Z',
        },
      })
    }

    return route.fulfill({ json: {} })
  })

  const url = `${vite.resolvedUrls.local[0]}tests/edgeMeshAccess.html`
  await page.goto(url)

  // --- SCENARIO A: Owner Login, HostedLine rendering, Family & Access + Usage & CDR ---
  await page.locator('input[autocomplete="username"]').fill('admin')
  await page.locator('input[autocomplete="current-password"]').fill('owner-secret-123')
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()

  await page.locator('[data-section="hosted-lines"]').waitFor({ timeout: 8000 })
  const hostedCardText = await page.locator('[data-management="host_only"]').innerText()
  assert.match(hostedCardText, /Hosted · Home PC/, 'Owner overview must render Hosted · <HostLabel> even when devices=[]')
  assert.match(hostedCardText, /Host-only/, 'HostedLine card must display host_only boundary')

  // Open System settings -> Family & Access tab + verify OTP warning dialog
  await page.locator('aside.u-sidebar nav button', { hasText: 'System settings' }).click()
  await page.getByRole('button', { name: 'Family & Access', exact: true }).click()
  await page.locator('[data-section="family-access"]').waitFor({ timeout: 5000 })
  await page.locator('[data-section="family-access"]', { hasText: 'Alice' }).waitFor({ timeout: 5000 })
  assert.match(await page.locator('[data-section="family-access"]').innerText(), /Alice/)

  // Toggling Read received SMS must trigger explicit OTP exposure confirmation dialog
  await page.getByLabel(/Read received SMS/).click()
  const otpDialogText = await page.getByRole('dialog').innerText()
  assert.match(otpDialogText, /OTP|2FA/i, 'Enabling read_received_sms must warn about OTP exposure')
  await page.getByRole('dialog').getByRole('button', { name: 'Cancel', exact: true }).click()

  // Switch to Usage & CDR tab
  await page.getByRole('button', { name: 'Usage & CDR', exact: true }).click()
  await page.locator('[data-section="usage-cdr"]').waitFor({ timeout: 5000 })
  await page.locator('[data-section="usage-cdr"]', { hasText: 'usr-alice' }).waitFor({ timeout: 5000 })
  assert.match(await page.locator('[data-section="usage-cdr"]').innerText(), /usr-alice/)

  // Sign out cleanly
  await page.getByRole('button', { name: 'Sign out', exact: true }).click()
  await page.locator('input[autocomplete="username"]').waitFor({ timeout: 5000 })

  // --- SCENARIO B: Member Login ("alice"), Zero Admin Hits, Send-Only SMS & Structured Errors ---
  await page.locator('input[autocomplete="username"]').fill('alice')
  await page.locator('input[autocomplete="current-password"]').fill('alice-secret-123')
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()

  await page.locator('[data-view="member-overview"]').waitFor({ timeout: 8000 })
  const navLabels = await page.locator('aside.u-sidebar nav button').allInnerTexts()
  assert.equal(navLabels.length, 3, `Member must only see 3 communication nav items, got: ${navLabels.join(', ')}`)
  assert.ok(navLabels.some(t => t.includes('Overview')))
  assert.ok(navLabels.some(t => t.includes('Calls')))
  assert.ok(navLabels.some(t => t.includes('Messages')))

  // Verify My Usage panel rendered via /v1/usage/me
  await page.locator('[data-section="my-usage"]').waitFor({ timeout: 5000 })
  await page.locator('[data-section="my-usage"]', { hasText: '2 / 2' }).waitFor({ timeout: 5000 })
  assert.match(await page.locator('[data-section="my-usage"]').innerText(), /2 \/ 2/)

  // Attempt navigating directly to admin hash #/settings — must clamp back to overview!
  await page.evaluate(() => { window.location.hash = '#/settings' })
  await page.waitForTimeout(200)
  assert.equal(await page.locator('[data-view="member-overview"]').count(), 1, 'Admin hash #/settings must clamp back to member overview')

  // Open Messages view: verify send-only banner, zero AllowancePanel, zero delete buttons
  await page.locator('aside.u-sidebar nav button', { hasText: 'Messages' }).click()
  await page.locator('[data-banner="send-only-sms"]').waitFor({ timeout: 5000 })
  assert.match(await page.locator('[data-banner="send-only-sms"]').innerText(), /Send-only SMS/i)
  assert.equal(await page.locator('text=Balance and allowance').count(), 0, 'AllowancePanel must be hidden for member')

  // Send SMS to blocked country -> destination_rejected (not_dispatched, draft stays editable!)
  await page.getByPlaceholder('Recipient number e.g. +1...').fill('+18765550199')
  await page.getByRole('combobox', { name: 'Send via', exact: true }).selectOption('vowifi')
  await page.getByPlaceholder('Type a message…').fill('Hello blocked country')
  await page.getByRole('button', { name: 'Send', exact: true }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Confirm', exact: true }).click()
  await page.locator('.u-toast').waitFor({ timeout: 5000 })
  const destToast = await page.locator('.u-toast').innerText()
  assert.match(destToast, /JM/, 'destination_rejected toast must show country JM')
  assert.match(destToast, /country_not_allowed/, 'destination_rejected toast must show reason')
  assert.equal(
    await page.getByPlaceholder('Type a message…').isDisabled(),
    false,
    'pre-dispatch destination_rejected must keep draft editable (no uncertain retry lock)',
  )
  const aliceJournalAfterReject = await page.evaluate(() =>
    Object.keys(localStorage).filter(k => k.startsWith('mdd_sms_receipt_')),
  )
  assert.equal(aliceJournalAfterReject.length, 0, 'definitive not_dispatched error must discard pending receipt')

  // Edit recipient -> quota_exceeded (not_dispatched, draft stays editable!)
  await page.getByPlaceholder('Recipient number e.g. +1...').fill('+14155550100')
  await page.getByRole('button', { name: 'Send', exact: true }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Confirm', exact: true }).click()
  await page.waitForTimeout(250)
  const quotaToast = await page.locator('.u-toast').innerText()
  assert.match(quotaToast, /quota exceeded/i)
  assert.match(quotaToast, /2\/2/)
  assert.equal(await page.getByPlaceholder('Type a message…').isDisabled(), false)

  // Open Calls view & push a ring-only hosted incoming call -> Answer MUST be disabled!
  await page.locator('aside.u-sidebar nav button', { hasText: 'Calls' }).click()
  await page.locator('text=TURN relay only').waitFor({ timeout: 5000 })
  memberRingActive = true
  for (const ws of wsClients) {
    ws.send(JSON.stringify({
      type: 'browser.snapshot',
      schema_version: 2,
      sequence: 2,
      ...memberLinesPayload(),
      agents: [],
      catalog: { lines: [] },
      cellular_calls: [],
    }))
  }
  await page.locator('.u-global-call').waitFor({ timeout: 5000 })
  const overlayText = await page.locator('.u-global-call').innerText()
  assert.match(overlayText, /Ring alert only/i, 'Ring-only member incoming overlay must show Ring alert only')
  assert.equal(
    await page.locator('.u-global-call').getByRole('button', { name: 'Answer', exact: true }).isDisabled(),
    true,
    'Answer button must be disabled when receive_incoming_ring=true && answer_incoming=false',
  )
  assert.equal(
    await page.locator('.u-global-call').getByRole('button', { name: 'Reject', exact: true }).isDisabled(),
    true,
    'Reject button must be disabled when receive_incoming_ring=true && answer_incoming=false (D1/L3)',
  )

  assert.deepEqual(memberAdminHits, [], `Member session MUST make zero admin HTTP calls, got: ${memberAdminHits.join(', ')}`)
  assert.deepEqual(pageErrors, [], `Browser E2E must have zero page errors, got: ${pageErrors.join('; ')}`)
  assert.equal(smsAttempts.length, 2)

  console.log('Playwright headless browser E2E passed: HostedLine, owner Family & Access/Usage, member zero-admin isolation, send-only SMS, structured policy errors, and ring-only incoming call!')
} finally {
  if (browser) await browser.close()
  await vite.close()
}
