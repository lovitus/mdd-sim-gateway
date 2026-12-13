import assert from 'node:assert/strict'

globalThis.window = { location: { pathname: '/mdd/devices' } }
globalThis.location = { protocol: 'https:', host: 'gateway.example', pathname: '/mdd/devices' }
globalThis.sessionStorage = {
  value: '',
  setItem(_key, value) { this.value = value },
  getItem() { return this.value },
  removeItem() { this.value = '' },
}

const { controlWsUrl, setAuthToken, connectWs } = await import('../src/api.js')
const {
  SNAPSHOT_MAX_AGE_MS,
  snapshotObservation,
  refreshObservationFromHeartbeat,
  snapshotIsFresh,
  shouldSkipFallbackRefresh,
} = await import('../src/mdd/snapshotFreshness.js')
setAuthToken('secret-session-token')
const url = controlWsUrl()
assert.equal(url, 'wss://gateway.example/mdd/v1/browser/ws?auth_close=1')
assert.equal(url.includes('secret-session-token'), false)

// Behavioral test: connectWs translates browser.heartbeat -> go.heartbeat without wiping latestGoSnapshot
const sockets = []
class MockWebSocket {
  constructor(target) {
    this.url = target
    sockets.push(this)
    queueMicrotask(() => this.onopen?.())
  }
  close() {}
}
globalThis.WebSocket = MockWebSocket

const received = []
const disconnect = connectWs(msg => received.push(msg), () => {})
await new Promise(resolve => setTimeout(resolve, 0))
assert.equal(sockets.length, 1)

// Heartbeat before any snapshot still emits go.heartbeat, and freshness must NOT become valid
sockets[0].onmessage({
  data: JSON.stringify({
    type: 'browser.heartbeat',
    schema_version: 1,
    sequence: 1,
    at: '2026-12-13T08:00:00Z',
  }),
})
assert.equal(received.at(-1)?.type, 'go.heartbeat')
assert.equal(received.at(-1)?.at, '2026-12-13T08:00:00Z')
assert.equal(refreshObservationFromHeartbeat(null, '2026-12-13T08:00:00Z', Date.parse('2026-12-13T08:00:00Z')), null)
assert.equal(shouldSkipFallbackRefresh({ wsState: 'connected', observation: null, now: Date.parse('2026-12-13T08:00:00Z') }), false)

// Snapshot populates devices & lines; subsequent heartbeat preserves them and refreshes observation
sockets[0].onmessage({
  data: JSON.stringify({
    type: 'browser.snapshot',
    schema_version: 1,
    sequence: 2,
    at: '2026-12-13T08:00:05Z',
    lines: [],
    agents: [],
    catalog: { schema_version: 1, revision: 1, lines: [{ id: 'line-1', name: 'Line 1', enabled: true, card_id: '8944100000000000001' }] },
    devices: [{ id: 'dev-1', kind: 'reader', mode: 'remote_card', agent_id: 'agent-1', endpoints: [] }],
  }),
})
const snapMsg = received.at(-1)
assert.equal(snapMsg?.type, 'go.snapshot')
assert.equal(snapMsg?.snapshot?.devices?.length, 1)
assert.equal(snapMsg?.snapshot?.instances?.length, 1)

const t0 = Date.parse('2026-12-13T08:00:05Z')
const obs0 = snapshotObservation(snapMsg.snapshot, t0)
assert.ok(obs0)
assert.equal(shouldSkipFallbackRefresh({ wsState: 'connected', observation: obs0, now: t0 + 30000 }), true)
assert.equal(shouldSkipFallbackRefresh({ wsState: 'disconnected', observation: obs0, now: t0 + 30000 }), false)

sockets[0].onmessage({
  data: JSON.stringify({
    type: 'browser.heartbeat',
    schema_version: 1,
    sequence: 3,
    at: '2026-12-13T08:00:35Z',
  }),
})
const hbMsg = received.at(-1)
assert.equal(hbMsg?.type, 'go.heartbeat')
assert.equal(hbMsg?.at, '2026-12-13T08:00:35Z')
assert.equal(snapMsg.snapshot.devices.length, 1)

// A subsequent snapshot without devices still inherits the retained devices from latestGoSnapshot
sockets[0].onmessage({
  data: JSON.stringify({
    type: 'browser.snapshot',
    schema_version: 1,
    sequence: 4,
    at: '2026-12-13T08:00:40Z',
    lines: [],
    agents: [],
    catalog: { schema_version: 1, revision: 1, lines: [{ id: 'line-1', name: 'Line 1', enabled: true, card_id: '8944100000000000001' }] },
  }),
})
assert.equal(received.at(-1)?.snapshot?.devices?.length, 1)

// Freshness extended by valid heartbeat, expires after SNAPSHOT_MAX_AGE_MS, and resumes polling
const t1 = Date.parse('2026-12-13T08:00:35Z')
const obs1 = refreshObservationFromHeartbeat(obs0, hbMsg.at, t1)
assert.equal(snapshotIsFresh(obs1, t1 + 60000), true)
assert.equal(shouldSkipFallbackRefresh({ wsState: 'connected', observation: obs1, now: t1 + 60000 }), true)
assert.equal(snapshotIsFresh(obs1, t1 + SNAPSHOT_MAX_AGE_MS + 1), false)
assert.equal(shouldSkipFallbackRefresh({ wsState: 'connected', observation: obs1, now: t1 + SNAPSHOT_MAX_AGE_MS + 1 }), false)

// Invalid or stale heartbeat timestamp cannot wash freshness
assert.deepEqual(refreshObservationFromHeartbeat(obs1, 'not-a-date', t1 + 1000), obs1)
const staleHbObs = refreshObservationFromHeartbeat(obs1, '2026-12-13T07:50:00Z', t1 + 1000)
assert.equal(snapshotIsFresh(staleHbObs, t1 + 1000), false)
assert.equal(shouldSkipFallbackRefresh({ wsState: 'connected', observation: staleHbObs, now: t1 + 1000 }), false)

disconnect()
