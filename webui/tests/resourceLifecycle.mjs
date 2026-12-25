import assert from 'node:assert/strict'
import { mapBrowserSnapshot, mapGoSnapshot, mapReaderCards } from '../src/goV1Adapter.js'
import { correlateAgentFleet } from '../src/mdd/agentFleet.js'

const iccid1 = '8944110000000000001'
const iccid2 = '8944110000000000002'
const eid1 = '89049032000000000000000000000001'

// 1. Standardized 4-state mapping: migrated live reader with USB port path & verified serial,
//    confirmed_removed_cards tags instances while keeping history intact, and 1-per-EID offline eUICC dedup.
const snapshot = mapGoSnapshot({
  at: '2026-12-25T10:00:00Z',
  catalog: {
    schema_version: 1,
    revision: 5,
    lines: [
      { id: 'line-1', name: 'UK Active', enabled: true, card_id: iccid1, sim: { msisdn: '+447000000001' } },
      { id: 'line-2', name: 'UK Removed', enabled: true, card_id: iccid2, sim: { msisdn: '+447000000002' } },
    ],
  },
  lines: [],
  devices: [
    {
      id: 'reader-live-1',
      kind: 'reader',
      mode: 'remote_card',
      agent_id: 'agent-win',
      process_generation: 'proc-w1',
      presence_state: 'migrated',
      previous_agent_id: 'agent-linux',
      migrated_at: '2026-12-25T09:59:00Z',
      condition: 'identified',
      reader: {
        reader_name: 'Alcorlink USB Smart Card Reader 0',
        usb_port_path: 'usb:0-3.2',
        usb_vendor_product: '2ce3:9563',
        usb_serial: 'ACR998877',
        usb_serial_verified: true,
        card_present: true,
        card_id: iccid1,
        session_generation: 's-1',
        identity_state: 'identified',
      },
      endpoints: [
        {
          id: 'ep-1',
          kind: 'direct',
          card_ids: [iccid1],
          association: 'exact',
          operation_candidate: true,
          line: { id: 'line-1', name: 'UK Active', enabled: true, operations: {} },
        },
      ],
    },
  ],
  euiccs: [
    {
      observed_only: true,
      presence_state: 'offline',
      chip_label: 'Travel UK Chip',
      agent_id: 'agent-linux',
      reader_name: 'Alcor Micro 00 00',
      usb_port_path: 'usb:1-2.4',
      last_seen: '2026-12-24T12:00:00Z',
      card_id: iccid2,
      euicc: { eid: eid1, profiles_available: true, profiles: [{ iccid: iccid2, state: 'enabled' }] },
    },
  ],
  confirmed_removed_cards: [iccid2],
})

assert.equal(snapshot.devices[0].presence_state, 'migrated')
assert.equal(snapshot.devices[0].previous_agent_id, 'agent-linux')
assert.equal(snapshot.devices[0].usb_port_path, 'usb:0-3.2')
assert.equal(snapshot.devices[0].usb_serial_verified, true)
assert.match(snapshot.devices[0].stable_path, /usb:0-3\.2/)

// Both catalog lines remain in instances (preserving history lookup), with line-2 tagged confirmed_removed.
assert.equal(snapshot.instances.length, 2)
assert.equal(Boolean(snapshot.instances.find(i => i.id === 'line-1')?.confirmed_removed), false)
assert.equal(snapshot.instances.find(i => i.id === 'line-2')?.confirmed_removed, true)

// Durable offline eUICC chip appears once in cards with its label & read-only offline state.
const offlineChip = snapshot.cards.find(c => c.eid === eid1)
assert.ok(offlineChip, 'durable offline eUICC entry must appear in cards')
assert.equal(offlineChip.present, false)
assert.equal(offlineChip.remote, true)
assert.equal(offlineChip.chip_label, 'Travel UK Chip')
assert.equal(mapReaderCards([], [
  { observed_only: true, agent_id: 'a1', reader_name: 'r1', euicc: { eid: eid1, profiles: [] } },
  { observed_only: true, agent_id: 'a2', reader_name: 'r2', euicc: { eid: eid1, profiles: [] } },
]).length, 1, 'duplicate offline eUICC entries with same EID must deduplicate to 1')

// Browser WebSocket update preserves confirmed_removed_cards when snapshot delivers devices.
const wsNext = mapBrowserSnapshot({
  at: '2026-12-25T10:01:00Z',
  catalog: snapshot.go.catalog,
  lines: [],
  devices: snapshot.go.devices,
  confirmed_removed_cards: [iccid2],
}, snapshot)
assert.deepEqual(wsNext.confirmed_removed_cards, [iccid2])
assert.equal(wsNext.instances.find(i => i.id === 'line-2')?.confirmed_removed, true)

// 2. Agent Fleet correlation with Core-authoritative historicalAgents + confirmed_removed alert exclusion.
const fleet = correlateAgentFleet({
  liveAgents: [
    { agent_id: 'agent-live', meta: { platform: 'linux', arch: 'arm64', agent_version: '2.4.0' }, attachments: { modems_online: 1, readers_online: 1 } },
  ],
  historicalAgents: [
    {
      agent_id: 'agent-offline-active',
      last_seen_at: '2026-12-25T08:00:00Z',
      meta: { platform: 'windows', architecture: 'amd64', build_version: '2.4.0', hostname: 'win-box' },
      confirmed_removed: false,
    },
    {
      agent_id: 'agent-decommissioned',
      last_seen_at: '2026-11-01T00:00:00Z',
      meta: { platform: 'macos', architecture: 'arm64', build_version: '2.3.0', hostname: 'old-mac' },
      confirmed_removed: true,
    },
  ],
  credentials: { active: ['agent-live', 'agent-offline-active', 'agent-decommissioned'], revoked: [], metadata: {} },
  coreVersion: '2.4.0',
})

assert.equal(fleet.summary.total, 2, 'confirmed_removed Agent must be excluded from active fleet total')
assert.equal(fleet.summary.offline, 1, 'confirmed_removed Agent must be excluded from offline alert count')
assert.equal(fleet.summary.confirmedRemoved, 1)
const decommRow = fleet.rows.find(r => r.id === 'agent-decommissioned')
assert.equal(decommRow?.statusCategory, 'confirmed_removed')
assert.equal(decommRow?.canRestoreRemoved, true)
assert.equal(decommRow?.canConfirmRemove, false)
const offlineRow = fleet.rows.find(r => r.id === 'agent-offline-active')
assert.equal(offlineRow?.meta?.hostname, 'win-box', 'Core historical meta hydrates even with empty localStorage')
assert.equal(offlineRow?.canConfirmRemove, true)

console.log('Standardized resource lifecycle WebUI adapter & fleet tests passed')
