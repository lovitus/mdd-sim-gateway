import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { mapBrowserSnapshot, mapGoSnapshot, isHostedLine, hostedLineLabel } from '../src/goV1Adapter.js'
import { CallMedia, FRAME_BYTES, selectCallID } from '../src/goCallMedia.js'

const HOSTED_ICCID = '89860000000000000099'
const HOSTED_LINE_ID = `hosted-${HOSTED_ICCID}`

// 1. mapBrowserSnapshot projects voice_routes[] and hosted_calls[] accurately
// (including quarantined hosted voice lines and legacy core_vowifi/core_cellular routes).
{
  const snap = mapBrowserSnapshot({
    type: 'browser.snapshot',
    at: '2026-12-26T12:00:00Z',
    catalog: {
      schema_version: 1,
      revision: 3,
      lines: [
        {
          id: 'core-line-1',
          name: 'Core UK',
          enabled: true,
          card_id: '89440000000000000011',
          sim: { msisdn: '+447700900111' },
          network: { egress_country: 'gb' },
        },
        {
          id: HOSTED_LINE_ID,
          name: 'Win Desktop SIM',
          enabled: true,
          card_id: HOSTED_ICCID,
          execution_mode: 'agent_hosted',
          management: 'host_only',
          provider_kind: 'windows_local_vowifi',
          host_agent_id: 'win-host-1',
          host_label: 'Workstation-A',
          presence_state: 'ready',
          sms_ready: true,
          execution_revision: 7,
          sim: { msisdn: '+8613800000099' },
        },
      ],
    },
    lines: [
      {
        line_id: 'core-line-1',
        operations: {
          vowifi_call: { ready: true },
          vowifi_sms: { ready: true },
          cellular_call: { ready: true },
        },
      },
      {
        line_id: HOSTED_LINE_ID,
        execution_mode: 'agent_hosted',
        management: 'host_only',
        provider_kind: 'windows_local_vowifi',
        host_agent_id: 'win-host-1',
        host_label: 'Workstation-A',
        presence_state: 'ready',
        sms_ready: true,
        execution_revision: 7,
      },
    ],
    voice_routes: [
      {
        line_id: HOSTED_LINE_ID,
        card_id: HOSTED_ICCID,
        execution_kind: 'agent_hosted',
        management_mode: 'host_only',
        provider_kind: 'windows_local_vowifi',
        host_agent_id: 'win-host-1',
        host_label: 'Workstation-A',
        presence_state: 'ready',
        voice_ready: true,
        full_duplex_required: true,
        quarantined: false,
        execution_revision: 8,
        transport_tiers: ['core_wss'],
        admission_url: '/v1/calls/admissions',
        media_format: { sample_rate_hz: 8000, channels: 1, encoding: 'pcm_s16le', frame_duration_ms: 20 },
      },
      {
        line_id: 'core-line-1',
        card_id: '89440000000000000011',
        execution_kind: 'core_managed',
        management_mode: 'core_managed',
        provider_kind: 'core_vowifi',
        presence_state: 'ready',
        voice_ready: true,
        full_duplex_required: true,
        transport_tiers: ['core_wss'],
        admission_url: '/v1/calls/admissions',
      },
    ],
    hosted_calls: [
      {
        incoming_event_id: 'inc-hosted-1',
        call_id: 'sip-call-1',
        line_id: HOSTED_LINE_ID,
        card_id: HOSTED_ICCID,
        provider_kind: 'windows_local_vowifi',
        host_agent_id: 'win-host-1',
        caller: '+447700900222',
        state: 'ringing_in',
        actionable: true,
        execution_revision: 8,
      },
    ],
    devices: [],
    agents: [],
  })

  assert.equal(snap.voice_routes.length, 2)
  assert.equal(snap.hosted_calls.length, 1)
  const hostedLine = snap.instances.find(l => l.id === HOSTED_LINE_ID)
  assert.ok(hostedLine, 'hosted line projected')
  assert.equal(isHostedLine(hostedLine), true)
  assert.equal(hostedLine.voice_ready, true)
  assert.equal(hostedLine.quarantined, false)
  assert.equal(hostedLine.operations.vowifi_call.ready, true)
  assert.equal(hostedLine.execution_revision, 8)
  assert.equal(hostedLineLabel(hostedLine), 'Workstation-A')
  assert.equal(hostedLine.status.state, 'OK')

  // Quarantined hosted voice line must block voice readiness cleanly.
  const quarantinedSnap = mapGoSnapshot({
    catalog: {
      lines: [{
        id: HOSTED_LINE_ID,
        name: 'Win Desktop SIM',
        enabled: true,
        card_id: HOSTED_ICCID,
        execution_mode: 'agent_hosted',
        management: 'host_only',
      }],
    },
    lines: [],
    voice_routes: [{
      line_id: HOSTED_LINE_ID,
      card_id: HOSTED_ICCID,
      execution_kind: 'agent_hosted',
      management_mode: 'host_only',
      presence_state: 'ready',
      voice_ready: false,
      quarantined: true,
      blocking_reason: 'hosted_line_quarantined',
      execution_revision: 9,
    }],
    devices: [],
  })
  const qLine = quarantinedSnap.instances[0]
  assert.equal(qLine.quarantined, true)
  assert.equal(qLine.voice_ready, false)
  assert.equal(qLine.operations.vowifi_call.ready, false)
  assert.equal(qLine.blocking_reason, 'hosted_line_quarantined')
  assert.equal(qLine.status.label, 'hosted_line_quarantined')
}

// 2. selectCallID supports hosted incoming calls without inventing new IDs.
{
  let minted = 0
  const mint = () => { minted += 1; return 'minted-id' }
  assert.equal(selectCallID('hosted', { call_id: 'sip-77', incoming_event_id: 'ev-77' }, mint), 'sip-77')
  assert.equal(selectCallID('hosted', { incoming_event_id: 'ev-only-88' }, mint), 'ev-only-88')
  assert.equal(minted, 0)
}

// 3. CallMedia accepts hosted /api/hosted-browser-media/{id}/ws canary -> live 'call'
// transition (media_epoch bump) while phase === 'ready', sends private initial_ticket,
// and keeps muted zero-filled 320B PCM frames flowing as liveness.
{
  const savedGlobals = ['WebSocket', 'AudioWorkletNode', 'location']
  const descriptors = new Map(savedGlobals.map(k => [k, Object.getOwnPropertyDescriptor(globalThis, k)]))
  const sent = []
  let activeSocket = null
  let workletPort = null

  class FakeWebSocket {
    static OPEN = 1
    constructor(url) {
      this.url = url
      this.readyState = FakeWebSocket.OPEN
      this.bufferedAmount = 0
      this.binaryType = ''
      activeSocket = this
      queueMicrotask(() => this.onopen?.())
    }
    send(data) { sent.push(data) }
    close() { this.readyState = 3 }
  }
  class FakeAudioWorkletNode {
    constructor() {
      this.port = {
        onmessage: null,
        postMessage: () => {},
      }
      workletPort = this.port
    }
    connect() {}
    disconnect() {}
  }

  try {
    Object.defineProperty(globalThis, 'WebSocket', { configurable: true, value: FakeWebSocket })
    Object.defineProperty(globalThis, 'AudioWorkletNode', { configurable: true, value: FakeAudioWorkletNode })
    Object.defineProperty(globalThis, 'location', { configurable: true, value: { protocol: 'https:', host: 'core.example' } })

    const events = []
    const media = new CallMedia(200, (type, detail) => events.push({ type, detail }))
    media.context = {
      sampleRate: 8000,
      state: 'running',
      destination: {},
      audioWorklet: { addModule: () => Promise.resolve() },
      createMediaStreamSource: () => ({ connect() {}, disconnect() {} }),
      close: () => Promise.resolve(),
    }
    media.audioPromise = Promise.resolve({ getTracks: () => [{ stop() {} }] })

    const prepPromise = media.prepare(
      { media_session_id: 'msess-42', ws_path: '/api/hosted-browser-media/msess-42/ws' },
      'private-32b-initial-ticket-xyz',
    )
    await new Promise(resolve => setTimeout(resolve, 10))
    assert.ok(activeSocket, 'hosted media WebSocket opened')
    assert.equal(activeSocket.url, 'wss://core.example/api/hosted-browser-media/msess-42/ws')

    const hello = JSON.parse(sent[0])
    assert.equal(hello.type, 'browser.media.hello')
    assert.equal(hello.session_id, 'msess-42')
    assert.equal(hello.ticket, 'private-32b-initial-ticket-xyz', 'must send private initial_ticket')

    // Server sends claimed + started(canary) + ready.
    activeSocket.onmessage({ data: JSON.stringify({
      type: 'browser.media.claimed', version: 1, challenge: 'ch-1',
      resume_ticket: 'res-1', connection_epoch: 1, media_epoch: 1,
    }) })
    activeSocket.onmessage({ data: JSON.stringify({
      type: 'browser.media.started', version: 1, purpose: 'canary',
    }) })
    activeSocket.onmessage({ data: JSON.stringify({
      type: 'browser.media.ready', version: 1, owner_lease_id: 'lease-1',
    }) })
    await prepPromise
    assert.equal(media.phase, 'ready')

    // CRITICAL Phase 2 contract: during POST /v1/calls/admissions/{id}/commit,
    // Core pushes browser.media.started{purpose:'call', media_epoch:2} BEFORE
    // markActive() runs. CallMedia MUST accept it without failing!
    activeSocket.onmessage({ data: JSON.stringify({
      type: 'browser.media.started', version: 1, purpose: 'call', media_epoch: 2,
    }) })
    assert.equal(media.closed, false, 'live call transition must not close or fail CallMedia')
    assert.equal(media.mediaEpoch, 2)
    assert.ok(events.some(ev => ev.type === 'call-started'))

    // Muted caller must continue sending 320B zero-filled PCM frames as liveness!
    media.markActive()
    media.setMuted(true)
    const beforeCount = sent.length
    workletPort.onmessage({ data: { type: 'capture', samples: new Float32Array(161).fill(0.75) } })
    const binarySent = sent.slice(beforeCount).filter(item => item instanceof ArrayBuffer)
    assert.equal(binarySent.length, 1, 'muted capture must still transmit 320B PCM frame')
    assert.equal(binarySent[0].byteLength, FRAME_BYTES)
    const view = new Int16Array(binarySent[0])
    assert.ok(view.every(s => s === 0), 'muted PCM frame must be zero-filled silence')
    media.close()
  } finally {
    for (const k of savedGlobals) {
      const desc = descriptors.get(k)
      if (desc) Object.defineProperty(globalThis, k, desc)
      else delete globalThis[k]
    }
  }
}

// 4. Static contract verification for /v1/calls/admissions, loser-hangup guard,
// voice_routes[] + hosted_calls[], and legacy compatibility across WebUI & Desktop UI.
{
  const apiSrc = readFileSync(new URL('../src/api.js', import.meta.url), 'utf8')
  assert.match(apiSrc, /createCallAdmission.*\/v1\/calls\/admissions/, 'api.js exposes POST /v1/calls/admissions')
  assert.match(apiSrc, /commitCallAdmission.*\/commit/, 'api.js exposes POST /v1/calls/admissions/{id}/commit')
  assert.match(apiSrc, /callAdmissionAction.*\/actions/, 'api.js exposes POST /v1/calls/admissions/{id}/actions')
  assert.match(apiSrc, /releaseCallAdmission.*DELETE.*\/v1\/calls\/admissions\//, 'api.js exposes DELETE /v1/calls/admissions/{id}')
  assert.match(apiSrc, /createCallMediaLease[\s\S]*\/v1\/cellular\/media\/leases/, 'legacy media leases kept intact')

  const coordSrc = readFileSync(new URL('../src/goCallCoordinator.jsx', import.meta.url), 'utf8')
  assert.match(coordSrc, /message\.raw\?\.voice_routes/, 'coordinator consumes voice_routes[] from WS snapshot')
  assert.match(coordSrc, /message\.raw\?\.hosted_calls/, 'coordinator consumes hosted_calls[] from WS snapshot')
  assert.match(coordSrc, /admission\.initial_ticket/, 'coordinator passes private initial_ticket to media.prepare')
  assert.match(coordSrc, /shouldSendCarrierHangupOnWebClose/, 'coordinator enforces incoming loser-hangup guard')
  assert.match(coordSrc, /api\.releaseCallAdmission\(call\.admission_id\)/, 'unconfirmed/loser claimant releases admission only via DELETE')
  assert.match(coordSrc, /!isHostedLine\(line\)/, 'hosted lines skip legacy Core provider status polling')

  const desktopCallsSrc = readFileSync(new URL('../src/mdd/desktop/DesktopCalls.jsx', import.meta.url), 'utf8')
  assert.match(desktopCallsSrc, /!isDesktopHostOnlyLine\(selectedLine\)/, 'DesktopCalls hides 4G toggle on host_only lines')
  assert.match(desktopCallsSrc, /expected_execution_revision/, 'DesktopCalls forwards expected_execution_revision')

  const desktopAppSrc = readFileSync(new URL('../src/mdd/desktop/DesktopApp.jsx', import.meta.url), 'utf8')
  assert.match(desktopAppSrc, /incomingCalls\[0\]\.mode === 'hosted'.*actionable === false/, 'DesktopApp gates non-actionable hosted incoming answer button')
}

console.log('hostedVoiceContracts tests passed')
