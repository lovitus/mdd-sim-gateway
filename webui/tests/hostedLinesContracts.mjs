import assert from 'node:assert/strict'
import fs from 'node:fs'
import {
  hostedLineLabel,
  isHostedLine,
  isHostOnlyLine,
  mapBrowserSnapshot,
  mapCatalogLine,
  mapGoSnapshot,
} from '../src/goV1Adapter.js'
import { buildRichLineOption } from '../src/mdd/linePresentation.js'
import { replyLine } from '../src/mdd/smsJournal.js'

globalThis.window = { location: { pathname: '/' } }
const { canComposeSMS, smsRequest } = await import('../src/mdd/smsAdapter.js')
const { editedCatalogLine, lineAPI, lineForm } = await import('../src/mdd/lineAdapter.js')
const { api: go } = await import('../src/api.js')

const readSrc = rel => fs.readFileSync(new URL('../src/' + rel, import.meta.url), 'utf8')

// 1. HostedLine metadata projection in goV1Adapter (catalog-backed + projection-only, devices=[])
const hostedCatalogRow = {
  schema_version: 1,
  id: 'hosted-1',
  name: 'Pixel UK SIM',
  enabled: true,
  card_id: '8944100000000000077',
  execution_mode: 'agent_hosted',
  management: 'host_only',
  provider_kind: 'android_local_vowifi',
  host_agent_id: 'pixel-9',
  host_label: 'Pixel 9 Pro',
  msisdn: '+447700900777',
}
const hostedProjection = {
  line_id: 'hosted-1',
  execution_mode: 'agent_hosted',
  management: 'host_only',
  provider_kind: 'android_local_vowifi',
  host_agent_id: 'pixel-9',
  host_label: 'Pixel 9 Pro',
  presence_state: 'online',
  sms_ready: true,
  blocking_reason: '',
  execution_revision: 42,
  msisdn: '+447700900777',
  operations: { vowifi_sms: { ready: true } },
}
const mapped = mapGoSnapshot({
  catalog: { schema_version: 1, revision: 9, lines: [hostedCatalogRow] },
  lines: [hostedProjection],
  devices: [],
  agents: [{ agent_id: 'pixel-9', label: 'Pixel 9 Pro' }],
  egress: { exits: [] },
})

assert.equal(mapped.devices.length, 0)
assert.equal(mapped.instances.length, 1)
const inst = mapped.instances[0]
assert.equal(isHostOnlyLine(inst), true)
assert.equal(isHostedLine(inst), true)
assert.equal(hostedLineLabel(inst, mapped.agents), 'Pixel 9 Pro')
assert.equal(inst.execution_mode, 'agent_hosted')
assert.equal(inst.management, 'host_only')
assert.equal(inst.provider_kind, 'android_local_vowifi')
assert.equal(inst.host_agent_id, 'pixel-9')
assert.equal(inst.host_label, 'Pixel 9 Pro')
assert.equal(inst.presence_state, 'online')
assert.equal(inst.sms_ready, true)
assert.equal(inst.blocking_reason, '')
assert.equal(inst.execution_revision, 42)
assert.equal(inst.msisdn, '+447700900777')
assert.equal(inst.number, '+447700900777')
assert.equal(inst.status.state, 'OK')
assert.equal(inst.status.label, 'hosted_ready')

// Projection-only HostedLine (absent from catalog.lines) MUST still project cleanly with devices=[]
const projectionOnly = mapBrowserSnapshot({
  at: '2026-12-26T00:00:00Z',
  catalog: { schema_version: 1, revision: 9, lines: [] },
  lines: [{
    line_id: 'hosted-win-2',
    name: 'Workstation SIM',
    card_id: '8944100000000000088',
    execution_mode: 'agent_hosted',
    management: 'host_only',
    provider_kind: 'windows_local_vowifi',
    host_agent_id: 'win-box',
    host_label: 'Office PC',
    presence_state: 'online',
    sms_ready: true,
    execution_revision: 5,
    number: '+447700900888',
  }],
  devices: [],
  agents: [],
})
assert.equal(projectionOnly.devices.length, 0)
assert.equal(projectionOnly.instances.length, 1)
assert.equal(projectionOnly.instances[0].id, 'hosted-win-2')
assert.equal(projectionOnly.instances[0].card_id, '8944100000000000088')
assert.equal(projectionOnly.instances[0].msisdn, '+447700900888')
assert.equal(projectionOnly.instances[0].host_label, 'Office PC')

// Offline and conflict states
const conflictMapped = mapCatalogLine(hostedCatalogRow, {
  ...hostedProjection,
  presence_state: 'conflict',
  sms_ready: false,
  blocking_reason: 'card_identity_ambiguous',
})
assert.equal(conflictMapped.sms_ready, false)
assert.equal(conflictMapped.status.state, 'ERROR')
assert.equal(conflictMapped.status.label, 'card_identity_ambiguous')

const offlineMapped = mapCatalogLine(hostedCatalogRow, {
  ...hostedProjection,
  presence_state: 'offline',
  sms_ready: false,
  blocking_reason: 'host_offline',
})
assert.equal(offlineMapped.sms_ready, false)
assert.equal(offlineMapped.status.state, 'STOPPED')
assert.equal(offlineMapped.status.label, 'host_offline')

// 2. RichSelect presentation for HostedLine works with devices=[] / cards=[]
const richHosted = buildRichLineOption(inst, { cards: [], devices: [], agents: mapped.agents, service: 'sms' })
assert.ok(richHosted.badges.includes('Hosted · Pixel 9 Pro'), 'RichSelect badge must display Hosted · <HostLabel>')
assert.equal(richHosted.isOnline, true)
assert.equal(richHosted.isHosted, true)
assert.equal(richHosted.management, 'host_only')
assert.equal(richHosted.status, 'VoWiFi Ready')
assert.equal(richHosted.statusTone, 'ready')
assert.ok(richHosted.keywords.includes('Pixel 9 Pro'))

const richConflict = buildRichLineOption(conflictMapped, { cards: [], devices: [], agents: mapped.agents, service: 'sms' })
assert.ok(richConflict.badges.includes('Hosted · Pixel 9 Pro'))
assert.equal(richConflict.statusTone, 'conflict')

const richOffline = buildRichLineOption(offlineMapped, { cards: [], devices: [], agents: mapped.agents, service: 'sms' })
assert.equal(richOffline.statusTone, 'offline')

// 3. canComposeSMS honors HostedLine presence & sms_ready; smsRequest forwards expected_execution_revision
assert.equal(canComposeSMS(inst, 'vowifi', '+447700900123', 'hello'), true)
assert.equal(canComposeSMS(conflictMapped, 'vowifi', '+447700900123', 'hello'), false)
assert.equal(canComposeSMS(offlineMapped, 'vowifi', '+447700900123', 'hello'), false)
assert.deepEqual(
  smsRequest('hosted-1', '+447700900123', 'hello', 'vowifi', 'op-1', '8944100000000000077', { expected_execution_revision: 42 }),
  {
    operation_id: 'op-1',
    message_id: 'op-1',
    expected_card_id: '8944100000000000077',
    recipient: '+447700900123',
    body: 'hello',
    expected_execution_revision: 42,
  },
)
assert.equal(
  'expected_execution_revision' in smsRequest('line-1', '+447700900123', 'hello', 'vowifi', 'op-2', '8944100000000000001'),
  false,
)

// 4. replyLine() MUST match BOTH line_id and card_id (never ICCID alone) and reject conflicts
const managedSameICCID = {
  id: 'managed-other',
  iccid: '8944100000000000077',
  card_id: '8944100000000000077',
  execution_mode: 'core_managed',
}
assert.equal(
  replyLine([managedSameICCID], { line_id: 'hosted-1', card_id: '8944100000000000077' }),
  null,
  'replyLine must never match by ICCID alone when line_id differs',
)
assert.equal(
  replyLine([inst], { line_id: '', card_id: '8944100000000000077' }),
  null,
  'replyLine must reject conversations without explicit line_id',
)
assert.equal(
  replyLine([inst], { line_id: 'hosted-1', card_id: '' }),
  null,
  'replyLine must reject conversations without explicit card_id',
)
assert.equal(
  replyLine([inst], { line_id: 'hosted-1', card_id: '8944100000000000077' }),
  inst,
)
assert.equal(
  replyLine([inst], { line_id: 'hosted-1', card_id: '8944100000000000077', execution_mode: 'core_managed' }),
  null,
  'replyLine must reject mismatched execution_mode',
)
assert.equal(
  replyLine([conflictMapped], { line_id: 'hosted-1', card_id: '8944100000000000077' }),
  null,
  'replyLine must reject lines in conflict presence_state',
)

// 5. lineAdapter blocks host_only mutations and filters host_only out of Recycle Bin
const hostedForm = lineForm(hostedCatalogRow, 9)
assert.equal(hostedForm.management, 'host_only')
assert.throws(() => editedCatalogLine(hostedForm), /host_only/)
const prevCatalogLines = go.catalogLines
go.catalogLines = async () => ({
  revision: 11,
  lines: [
    { id: 'hosted-del', deleted: true, management: 'host_only', execution_mode: 'agent_hosted' },
    { id: 'managed-del', deleted: true, management: 'core_managed', execution_mode: 'core_managed' },
  ],
})
try {
  const recycled = await lineAPI.softDeletedInstances()
  assert.deepEqual(recycled.instances.map(x => x.id), ['managed-del'])
} finally {
  go.catalogLines = prevCatalogLines
}

// 6. UI view contracts: UnifiedOverview renders Hosted · <HostLabel> even when devices=[],
//    and host_only targets are hidden/blocked across all hardware/config/eSIM/egress/desktop surfaces.
const deviceViews = readSrc('mdd/views/DeviceControlViews.jsx')
assert.match(deviceViews, /const hostedLines = useMemo\(/)
assert.match(deviceViews, /\(!devices\.length && !hostedLines\.length\)/, 'UnifiedOverview must render HostedLines even when devices=[]')
assert.match(deviceViews, /const hostDisplay = hostedLineLabel\(line, agents\)/)
assert.match(deviceViews, /Hosted · \$\{hostDisplay\}/)
assert.match(deviceViews, /ImeiPoolPanel[\s\S]*hostOnlyIccids/)
assert.match(deviceViews, /HardwarePanel[\s\S]*const hostOnly = isHostOnlyLine\(device\) \|\| isHostOnlyLine\(matchedInst\)/)
assert.match(deviceViews, /RecycleBinPanel[\s\S]*!isHostOnlyLine\(item\)/)

const simConfig = readSrc('mdd/views/SimConfig.jsx')
assert.match(simConfig, /const managedInstances = \(instances \|\| \[\]\)\.filter\(line => !isHostOnlyLine\(line\)\)/)
assert.match(simConfig, /const hostOnlySelected =/)
assert.match(simConfig, /!readerSetup && !hostOnlySelected/)

const provisionActions = readSrc('mdd/views/ProvisionActions.jsx')
assert.match(provisionActions, /const hostOnly = isHostOnlyLine\(form\)/)
assert.match(provisionActions, /if \(hostOnly\)/)

const readerSetup = readSrc('mdd/views/ReaderSetupActions.jsx')
assert.match(readerSetup, /const hostOnly = isHostOnlyLine\(form\)/)
assert.match(readerSetup, /if \(hostOnly\)/)

const esimView = readSrc('mdd/views/Esim.jsx')
assert.match(esimView, /hostOnlyIccids/)
assert.match(esimView, /if \(hostOnlyCard\)/)

const egressView = readSrc('mdd/views/EgressSettingsView.jsx')
assert.match(egressView, /if \(isHostOnlyLine\(device\)\)/)
assert.match(egressView, /hostOnlyIccids/)

const messagesView = readSrc('mdd/views/Messages.jsx')
assert.match(messagesView, /Hosted · \$\{hostedLineLabel\(/)

const desktopOverview = readSrc('mdd/desktop/DesktopOverview.jsx')
assert.match(desktopOverview, /desktopHostedBadge/)
assert.match(desktopOverview, /hostedLines\.length > 0/)

const desktopReaders = readSrc('mdd/desktop/DesktopReaders.jsx')
assert.match(desktopReaders, /\/hosted\/publish-local-lines/)
assert.match(desktopReaders, /Share local telephone lines/)

const desktopSystem = readSrc('mdd/desktop/DesktopSystem.jsx')
assert.match(desktopSystem, /\/hosted\/publish-local-lines/)
assert.match(desktopSystem, /Share local telephone lines/)

const desktopFleet = readSrc('mdd/desktop/DesktopFleet.jsx')
assert.match(desktopFleet, /isDesktopHostOnlyLine/)
assert.match(desktopFleet, /仅宿主机管理 \(host_only\)/)

const desktopEsim = readSrc('mdd/desktop/DesktopEsim.jsx')
assert.match(desktopEsim, /hostOnlyIccids/)
assert.match(desktopEsim, /remoteEuiccs/)

const desktopMessages = readSrc('mdd/desktop/DesktopMessages.jsx')
assert.match(desktopMessages, /expected_execution_mode/)
assert.match(desktopMessages, /expected_execution_revision/)
assert.match(desktopMessages, /expected_host_agent_id/)

const apiSrc = readSrc('api.js')
assert.match(apiSrc, /hosted_lines: lines\.hosted_lines \|\| \[\]/)

console.log('hostedLinesContracts.mjs PASS')
