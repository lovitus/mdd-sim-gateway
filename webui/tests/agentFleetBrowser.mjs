import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { createServer } from 'vite'
import { chromium } from 'playwright-core'

const output = process.env.MDD_BROWSER_EVIDENCE || 'browser-evidence/agent-fleet'
await mkdir(output, { recursive: true })
const vite = await createServer({ server: { host: '127.0.0.1', port: 0 } })
const errors = []
const credentialWrites = []
const restartWrites = []

const nowIso = new Date().toISOString()
let credentialsState = {
  mode: 'scoped',
  legacy_fallback_enabled: false,
  active: ['linux-importer-23', 'agent-5d1b37849520666c', 'leaf-mac-shadow-b54', 'win-agent-211', 'unused-staging-agent'],
  revoked: ['old-revoked-agent'],
  metadata: {
    'linux-importer-23': { label: 'Primary Gateway Host', region: 'EU-West', notes: 'Ubuntu 24.04 amd64' },
    'leaf-mac-shadow-b54': { label: 'Mac Reader Bench', region: 'APAC', notes: 'Dual USB smart-card readers' },
    'win-agent-211': { label: 'Windows EC20 Host', region: 'CN-South', notes: 'Whole-Modem USB/IP donor' },
  },
}

const liveAgents = () => [
  {
    agent_id: 'linux-importer-23',
    label: credentialsState.metadata['linux-importer-23']?.label,
    region: credentialsState.metadata['linux-importer-23']?.region,
    notes: credentialsState.metadata['linux-importer-23']?.notes,
    process_generation: 'gen-linux-23',
    connected_at: nowIso,
    last_seen: nowIso,
    last_report: nowIso,
    capabilities: ['agent-host-health-v1', 'agent-process-restart-v1'],
    topology: {
      reader_condition: 'ready',
      modem_condition: 'ready',
      host: {
        platform: 'linux',
        architecture: 'amd64',
        build_version: '2.3.0',
        hostname: 'gw-eu-01',
        os_name: 'Ubuntu',
        os_version: '24.04',
        manager: 'systemd',
        storage: { state: 'ok', used_percent: 38, free_bytes: 40 * 1024 ** 3, total_bytes: 64 * 1024 ** 3 },
      },
      readers: [{ reader_name: 'Alcor Link AK9563', card_present: true, card_id: '89441100001234562420' }],
      modems: [],
    },
  },
  {
    agent_id: 'leaf-mac-shadow-b54',
    label: credentialsState.metadata['leaf-mac-shadow-b54']?.label,
    region: credentialsState.metadata['leaf-mac-shadow-b54']?.region,
    notes: credentialsState.metadata['leaf-mac-shadow-b54']?.notes,
    process_generation: 'gen-mac-b54',
    connected_at: nowIso,
    last_seen: nowIso,
    last_report: nowIso,
    capabilities: ['agent-host-health-v1', 'agent-process-restart-v1'],
    topology: {
      reader_condition: 'ready',
      modem_condition: 'disabled',
      host: {
        platform: 'macos',
        architecture: 'arm64',
        build_version: '1bfcf9a',
        hostname: 'mac-mini-lab',
        os_name: 'macOS',
        os_version: '15.2',
        manager: 'gui',
        storage: { state: 'ok', used_percent: 52, free_bytes: 120 * 1024 ** 3, total_bytes: 256 * 1024 ** 3 },
      },
      readers: [
        { reader_name: 'ACS ACR39U 00', card_present: true, card_id: '89852000009988776655' },
        { reader_name: 'ACS ACR39U 01', card_present: true, card_id: '89811000007788990011' },
      ],
      modems: [],
    },
  },
  {
    agent_id: 'win-agent-211',
    label: credentialsState.metadata['win-agent-211']?.label,
    region: credentialsState.metadata['win-agent-211']?.region,
    notes: credentialsState.metadata['win-agent-211']?.notes,
    process_generation: 'gen-win-211',
    connected_at: nowIso,
    last_seen: nowIso,
    last_report: nowIso,
    capabilities: ['agent-host-health-v1', 'agent-process-restart-v1'],
    topology: {
      reader_condition: 'ready',
      modem_condition: 'ready',
      host: {
        platform: 'windows',
        architecture: 'amd64',
        build_version: '2.3.0',
        hostname: 'WIN-NODE-211',
        os_name: 'Windows 11 Pro',
        os_version: '24H2',
        manager: 'scm',
        storage: { state: 'critical', used_percent: 96, free_bytes: 4 * 1024 ** 3, total_bytes: 128 * 1024 ** 3 },
      },
      readers: [],
      modems: [{ model: 'Quectel EC20', condition: 'ready', sim: { iccid: '89860000001122334455', state: 'ready' }, network: { data_guard: 'protected' } }],
    },
  },
]

const devicesSnapshot = [
  {
    id: 'dev-offline-reader-1',
    agent_id: 'agent-5d1b37849520666c',
    process_generation: 'gen-arm64-old',
    kind: 'reader',
    observed_only: true,
    last_observed_at: '2026-12-02T08:15:00Z',
    reader: { reader_name: 'ARM64 USB Reader A', card_present: true, card_id: '89445000001111222233' },
    endpoints: [],
  },
  {
    id: 'dev-offline-modem-1',
    agent_id: 'agent-5d1b37849520666c',
    process_generation: 'gen-arm64-old',
    kind: 'modem',
    observed_only: true,
    last_observed_at: '2026-12-02T08:15:00Z',
    modem: { model: 'Fibocom L850-GL', sim: { iccid: '89445000004444555566', state: 'ready' } },
    endpoints: [],
  },
]

let browser
try {
  await vite.listen()
  browser = await chromium.launch({ channel: 'chrome', headless: true })
  const page = await browser.newPage({ viewport: { width: 1320, height: 920 } })
  await page.addInitScript(() => localStorage.setItem('mdd-language', 'en'))
  page.on('pageerror', error => errors.push(error.message))

  await page.routeWebSocket('**/v1/browser/ws', ws => {
    ws.onMessage(() => {})
  })

  await page.route('**/*', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (!path.startsWith('/v1/') && !path.startsWith('/api/auth/')) return route.continue()

    if (path === '/api/auth/status') return route.fulfill({ json: { configured: true, authenticated: true, csrf: 'fleet-csrf' } })
    if (path === '/api/auth/agent-credentials') {
      if (request.method() === 'GET') return route.fulfill({ json: credentialsState })
      const body = request.postDataJSON()
      assert.equal(request.headers()['x-mdd-csrf-token'], 'fleet-csrf')
      credentialWrites.push(body)
      if (body.action === 'set_metadata') {
        credentialsState = {
          ...credentialsState,
          metadata: {
            ...credentialsState.metadata,
            [body.agent_id]: { label: body.label || '', region: body.region || '', notes: body.notes || '', updated_at: nowIso },
          },
        }
        return route.fulfill({ json: { ok: true, agent_id: body.agent_id, metadata: credentialsState.metadata[body.agent_id], credentials: credentialsState } })
      }
      if (body.action === 'create') {
        credentialsState = { ...credentialsState, active: [...new Set([...credentialsState.active, body.agent_id])] }
        return route.fulfill({ json: { ok: true, agent_id: body.agent_id, agent_token: 'scoped-enrollment-token-abcdefghijklmnopqrstuvwxyz', credentials: credentialsState } })
      }
      if (body.action === 'revoke') {
        credentialsState = {
          ...credentialsState,
          active: credentialsState.active.filter(id => id !== body.agent_id),
          revoked: [...new Set([...credentialsState.revoked, body.agent_id])],
        }
        return route.fulfill({ json: { ok: true, credentials: credentialsState } })
      }
    }
    if (path === '/v1/agents' && request.method() === 'GET') return route.fulfill({ json: { schema_version: 1, at: nowIso, agents: liveAgents() } })
    if (path.startsWith('/v1/agents/') && path.endsWith('/restart') && request.method() === 'POST') {
      const id = decodeURIComponent(path.split('/')[3])
      const body = request.postDataJSON()
      restartWrites.push({ id, ...body })
      return route.fulfill({ json: { ok: true, agent_id: id } })
    }
    if (path === '/v1/devices') return route.fulfill({ json: { schema_version: 1, at: nowIso, devices: devicesSnapshot } })
    if (path === '/v1/lines') return route.fulfill({ json: { schema_version: 1, at: nowIso, lines: [] } })
    if (path === '/v1/catalog/lines') return route.fulfill({ json: { schema_version: 1, revision: 1, defaults: {}, lines: [] } })
    if (path === '/v1/egress/exits') return route.fulfill({ json: { schema_version: 1, exits: [] } })
    if (path === '/v1/system/runtime') return route.fulfill({ json: { schema_version: 1, build_version: '2.3.0', public: { tls_fingerprint_sha256: 'b'.repeat(64) } } })
    if (path === '/v1/system/status') return route.fulfill({ json: { schema_version: 1 } })
    if (path === '/v1/system/alerts') return route.fulfill({ json: { schema_version: 1, alerts: [] } })
    if (path === '/v1/system/update/check') return route.fulfill({ json: { ok: true, current: '2.3.0', latest: '2.3.0', comparison_known: true, update_available: false } })
    if (path === '/v1/system/update/progress') return route.fulfill({ json: { schema_version: 1, state: 'idle', updated_at: nowIso } })
    return route.fulfill({ json: { ok: true } })
  })

  await page.goto(vite.resolvedUrls.local[0] + '#/devices')
  const fleetTab = page.getByRole('button', { name: /Agent Fleet/i })
  await fleetTab.waitFor({ state: 'visible' })
  await fleetTab.click()

  // 1. Registered-but-offline Agent must stand out with Offline badge & affected device counts
  const fleetRegion = page.getByRole('region', { name: /Agent Fleet/i })
  await fleetRegion.waitFor({ state: 'visible' })
  const matrixText = await fleetRegion.innerText()
  assert.match(matrixText, /agent-5d1b37849520666c/, 'FLEET_OFFLINE: registered-but-offline Agent must not vanish')
  assert.match(matrixText, /Offline/i, 'FLEET_OFFLINE: offline Agent must carry Offline badge')
  assert.match(matrixText, /leaf-mac-shadow-b54/, 'FLEET_MATRIX: connected macOS Agent visible')
  assert.match(matrixText, /Outdated/i, 'FLEET_VERSION: 1bfcf9a vs Core 2.3.0 must flag Outdated')
  assert.match(matrixText, /Critical|96%/i, 'FLEET_STORAGE: Windows Agent 96% disk critical surfaced')

  // 2. Filter by Version Alignment = Outdated -> shows only leaf-mac-shadow-b54
  await fleetRegion.getByLabel('Version filter').selectOption('outdated')
  assert.match(await fleetRegion.innerText(), /Mac Reader Bench/)
  assert.doesNotMatch(await fleetRegion.innerText(), /Primary Gateway Host/)
  await fleetRegion.getByLabel('Version filter').selectOption('all')

  // 3. Edit Agent Alias / Region / Notes on offline agent-5d1b37849520666c
  const offlineRow = fleetRegion.locator('[data-agent-id="agent-5d1b37849520666c"]')
  await offlineRow.getByRole('button', { name: /Edit/i }).click()
  const editDialog = page.getByRole('dialog', { name: /Edit Agent/i })
  await editDialog.waitFor({ state: 'visible' })
  await editDialog.getByLabel(/Alias|Display name/i).fill('UK ARM64 Box')
  await editDialog.getByLabel(/Region/i).fill('EU-West')
  await editDialog.getByLabel(/Notes/i).fill('SSH 192.168.x · Fibocom + ACR39U')
  await editDialog.getByRole('button', { name: 'Save', exact: true }).click()
  await editDialog.waitFor({ state: 'hidden' })
  assert.equal(credentialWrites.at(-1)?.action, 'set_metadata')
  assert.equal(credentialWrites.at(-1)?.agent_id, 'agent-5d1b37849520666c')
  assert.equal(credentialWrites.at(-1)?.label, 'UK ARM64 Box')
  assert.match(await offlineRow.innerText(), /UK ARM64 Box/)

  // 4. Click Upgrade on outdated macOS Agent -> opens OS-tabbed wizard pre-selected to macOS
  const macRow = fleetRegion.locator('[data-agent-id="leaf-mac-shadow-b54"]')
  await macRow.getByRole('button', { name: /Upgrade/i }).click()
  const wizard = page.getByRole('dialog', { name: /Deploy|Upgrade Agent/i })
  await wizard.waitFor({ state: 'visible' })
  assert.equal(await wizard.getByRole('tab', { name: /macOS/i }).getAttribute('aria-selected'), 'true')
  const macUpgradeText = await wizard.innerText()
  assert.match(macUpgradeText, /install-macos-agent\.sh/)
  assert.match(macUpgradeText, /deployment="\$HOME\/Library\/Application Support\/MDD Agent\/deployment"/)
  assert.doesNotMatch(macUpgradeText, /deployment\.json/)
  assert.match(macUpgradeText, /lovitus\/mdd-sim-gateway\/releases\/download\/v2\.3\.0/)

  // Switch across all 5 OS tabs in UPGRADE mode and verify exact platform installer contracts
  await wizard.getByRole('tab', { name: /Linux systemd/i }).click()
  const arm64UpgradeText = await wizard.innerText()
  assert.doesNotMatch(arm64UpgradeText, /install-linux-agent\.sh\b/, 'Linux ARM64 upgrade must not run fresh-only install-linux-agent.sh actions')
  assert.match(arm64UpgradeText, /config show -config \/var\/lib\/mdd-agent\/config\.json \| jq -e '\.ready == true' >\/dev\/null/)
  await wizard.getByRole('button', { name: /x86_64 \(amd64\)/i }).click()
  const amd64UpgradeText = await wizard.innerText()
  assert.match(amd64UpgradeText, /mdd-2\.3\.0-linux-amd64\.tar/)
  assert.doesNotMatch(amd64UpgradeText, /mdd-linux-amd64\.tar\.gz/)
  assert.match(amd64UpgradeText, /install -d -m 0700 \/var\/lib\/mdd-agent/)

  for (const [tabName, expectedSnippet] of [
    [/Linux Embedded/i, /\/opt\/mdd-agent/],
    [/Windows PowerShell/i, /install-windows-agent\.ps1/],
    [/Android APK/i, /android-preview-v2\.3\.0\/mdd-agent-preview\.apk/],
  ]) {
    await wizard.getByRole('tab', { name: tabName }).click()
    assert.match(await wizard.innerText(), expectedSnippet)
  }
  await page.screenshot({ path: `${output}/deploy-wizard-tabs.png`, fullPage: true })
  await wizard.getByRole('button', { name: 'Close', exact: true }).click()

  // 5. Open Add / Deploy New Agent wizard -> mint credential -> verify `mdd-agent config enroll -config ... -stdin` + fresh-install commands!
  await fleetRegion.getByRole('button', { name: /Deploy \/ Add Agent/i }).click()
  const enrollWizard = page.getByRole('dialog', { name: /Deploy|Add Agent/i })
  await enrollWizard.waitFor({ state: 'visible' })
  await enrollWizard.getByLabel('Agent connection URL', { exact: true }).fill('https://gateway.example:8443')
  await enrollWizard.getByLabel('Certificate trust', { exact: true }).selectOption('pin')
  await enrollWizard.getByRole('button', { name: 'Use this Core certificate', exact: true }).click()
  await enrollWizard.getByRole('checkbox').check()
  await enrollWizard.getByRole('button', { name: 'Create credential', exact: true }).click()
  await page.getByRole('dialog', { name: 'Confirm', exact: true }).getByRole('button', { name: 'Confirm', exact: true }).click()
  await enrollWizard.getByRole('tab', { name: /Linux systemd/i }).waitFor({ state: 'visible' })
  assert.match(await enrollWizard.innerText(), /install-linux-agent\.sh install --candidate/)
  assert.match(await enrollWizard.innerText(), /config enroll -config \/var\/lib\/mdd-agent\/config\.json -stdin/)
  await enrollWizard.getByRole('tab', { name: /Windows PowerShell/i }).click()
  const winEnrollText = await enrollWizard.innerText()
  assert.match(winEnrollText, /service-install -config \$config/)
  assert.doesNotMatch(winEnrollText, /install-windows-agent\.ps1/)
  await enrollWizard.getByRole('button', { name: 'Close', exact: true }).click()

  // 6. Batch Operations: select connected agent & restart + select unused offline credential & revoke
  await fleetRegion.locator('[data-agent-id="leaf-mac-shadow-b54"] input[type="checkbox"]').check()
  await fleetRegion.getByRole('button', { name: /Batch restart/i }).click()
  await page.getByRole('dialog', { name: 'Confirm', exact: true }).getByRole('button', { name: 'Confirm', exact: true }).click()
  assert.equal(restartWrites.length, 1)
  assert.equal(restartWrites[0].id, 'leaf-mac-shadow-b54')
  assert.equal(restartWrites[0].process_generation, 'gen-mac-b54')

  await fleetRegion.getByRole('button', { name: /Clear selection/i }).click()
  await fleetRegion.locator('[data-agent-id="unused-staging-agent"] input[type="checkbox"]').check()
  await fleetRegion.getByRole('button', { name: /Revoke disconnected/i }).click()
  await page.getByRole('dialog', { name: 'Confirm', exact: true }).getByRole('button', { name: 'Confirm', exact: true }).click()
  assert.ok(credentialWrites.some(item => item.action === 'revoke' && item.agent_id === 'unused-staging-agent'))

  await page.screenshot({ path: `${output}/agent-fleet-desktop.png`, fullPage: true })
  await page.setViewportSize({ width: 390, height: 844 })
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), 'MOBILE_OVERFLOW: Agent Fleet view must not overflow 390px viewport')

  assert.deepEqual(errors, [])
  console.log('PASS: Agent Fleet matrix, offline correlation, metadata edit, OS-tabbed deploy/upgrade wizard, and batch operations')
} finally {
  await browser?.close()
  await vite.close()
}
