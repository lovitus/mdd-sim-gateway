import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  WebRTCCallMedia,
  buildRTCConfiguration,
  buildSignalingWSUrl,
  extractCandidateUfrag,
  hasAudioSignalSamples,
  isFallbackToWSSAllowed,
  parseSDPIceUfrag,
  selectG711CodecPreferences,
  shouldUseWebRTCForAdmission,
} from '../src/webrtcCallMedia.js'
import { CallMedia } from '../src/goCallMedia.js'
import { isHostedLine, isPhoneLinkHostedLine, mapBrowserSnapshot } from '../src/goV1Adapter.js'
import { buildRichLineOption } from '../src/mdd/linePresentation.js'

// 1. Signaling URL strictly forbids query strings & fragments.
{
  assert.equal(buildSignalingWSUrl('/v1/signaling/ws', { protocol: 'https:', host: 'gw.example' }), 'wss://gw.example/v1/signaling/ws')
  assert.equal(buildSignalingWSUrl('/v1/signaling/ws', { protocol: 'http:', host: '127.0.0.1:8080' }), 'ws://127.0.0.1:8080/v1/signaling/ws')
  assert.throws(() => buildSignalingWSUrl('/v1/signaling/ws?grant=leak', { protocol: 'https:', host: 'gw.example' }), /query string/)
  assert.throws(() => buildSignalingWSUrl('/v1/signaling/ws#frag', { protocol: 'https:', host: 'gw.example' }), /query string/)
}

// 2. relay_only enforces iceTransportPolicy: 'relay' before gathering.
{
  const relayCfg = buildRTCConfiguration({
    mediaPrivacyPolicy: 'relay_only',
    iceServers: [{ urls: ['turn:turn.example:3478?transport=udp'], username: '1800000000:ep1', credential: 'hmac-b64' }],
  })
  assert.equal(relayCfg.iceTransportPolicy, 'relay')
  assert.equal(relayCfg.iceServers.length, 1)
  assert.equal(relayCfg.iceServers[0].username, '1800000000:ep1')

  const directCfg = buildRTCConfiguration({ mediaPrivacyPolicy: 'direct_allowed', iceServers: [] })
  assert.equal(directCfg.iceTransportPolicy, 'all')
}

// 3. G.711 codec preferences select ONLY 8 kHz PCMU then PCMA (zero Opus/G722).
{
  const prefs = selectG711CodecPreferences({
    codecs: [
      { mimeType: 'audio/opus', clockRate: 48000 },
      { mimeType: 'audio/PCMA', clockRate: 8000 },
      { mimeType: 'audio/G722', clockRate: 8000 },
      { mimeType: 'audio/PCMU', clockRate: 8000 },
    ],
  })
  assert.deepEqual(prefs.map(c => c.mimeType), ['audio/PCMU', 'audio/PCMA'])
}

// 4. ufrag parsing & extraction + M55 audio signal detection + fallback policy.
{
  const sdp = 'v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 0 8\r\na=ice-ufrag:ufrg42\r\na=ice-pwd:secret\r\n'
  assert.equal(parseSDPIceUfrag(sdp), 'ufrg42')
  assert.equal(extractCandidateUfrag('candidate:1 1 udp 16777295 203.0.113.10 50000 typ relay raddr 0.0.0.0 rport 9 ufrag abcd', 'fallback'), 'abcd')
  assert.equal(extractCandidateUfrag('candidate:1 1 udp 16777295 203.0.113.10 50000 typ relay', 'ufrg42'), 'ufrg42')

  const silence = new Float32Array(256)
  const tone = new Float32Array(256)
  for (let i = 0; i < tone.length; i += 1) tone[i] = 0.25 * Math.sin(i * 0.4)
  assert.equal(hasAudioSignalSamples(silence), false)
  assert.equal(hasAudioSignalSamples(tone), true)

  assert.equal(isFallbackToWSSAllowed({ peerEncryptionRequired: true, allowedTransports: ['webrtc_direct', 'core_wss'] }), false, 'peer_encryption_required MUST block WSS downgrade')
  assert.equal(isFallbackToWSSAllowed({ peerEncryptionRequired: false, allowedTransports: ['webrtc_direct', 'webrtc_turn'] }), false, 'missing core_wss in allowed_transports blocks WSS')
  assert.equal(isFallbackToWSSAllowed({ peerEncryptionRequired: false, allowedTransports: ['webrtc_direct', 'webrtc_turn', 'core_wss'] }), true)
}

// 5. Full WebRTCCallMedia lifecycle test:
//    - signaling.auth first frame (no query string)
//    - relay_only iceTransportPolicy: 'relay' + G.711 setCodecPreferences
//    - early candidate buffering + explicit username_fragment on trickled candidates
//    - non-relay local candidate suppression under relay_only
//    - M55 real-audio analyser + getStats() preflight evidence
//    - bounded mid-call ICE restart
//    - LocalCallRecording remote MediaStreamAudioSourceNode integration
//    - disposeTransportOnly preserves mic/AudioContext for zero-redial WSS fallback!
{
  const wsSent = []
  let wsInstance = null
  let pcConfigSeen = null
  let codecPrefsSeen = null
  let pcInstance = null

  class FakeWS {
    static OPEN = 1
    constructor(url) {
      this.url = url
      this.readyState = FakeWS.OPEN
      this.closed = false
      wsInstance = this
      queueMicrotask(() => this.onopen?.())
    }
    send(raw) { wsSent.push(JSON.parse(raw)) }
    close() { this.closed = true; this.readyState = 3 }
  }

  class FakePC {
    constructor(cfg) {
      pcConfigSeen = cfg
      this.iceConnectionState = 'new'
      this.connectionState = 'new'
      this.remoteDescription = null
      this.localDescription = null
      this.addedCandidates = []
      this.closed = false
      pcInstance = this
    }
    addTransceiver() {
      return {
        setCodecPreferences(codecs) { codecPrefsSeen = codecs },
      }
    }
    async setRemoteDescription(desc) { this.remoteDescription = desc }
    async createAnswer() {
      return { type: 'answer', sdp: 'v=0\r\na=ice-ufrag:localufrag1\r\na=ice-pwd:localpwd1\r\n' }
    }
    async setLocalDescription(desc) { this.localDescription = desc }
    async addIceCandidate(init) { this.addedCandidates.push(init) }
    async getStats() {
      return new Map([
        ['lc1', { id: 'lc1', type: 'local-candidate', candidateType: 'relay' }],
        ['rc1', { id: 'rc1', type: 'remote-candidate', candidateType: 'relay' }],
        ['cp1', { id: 'cp1', type: 'candidate-pair', state: 'succeeded', selected: true, localCandidateId: 'lc1', remoteCandidateId: 'rc1' }],
        ['out1', { id: 'out1', type: 'outbound-rtp', kind: 'audio', packetsSent: 10, bytesSent: 1600 }],
        ['in1', { id: 'in1', type: 'inbound-rtp', kind: 'audio', packetsReceived: 10, bytesReceived: 1600 }],
      ])
    }
    close() { this.closed = true }
  }

  const fakeTrack = { kind: 'audio', enabled: true, stopped: false, stop() { this.stopped = true } }
  const fakeStream = {
    getAudioTracks: () => [fakeTrack],
    getTracks: () => [fakeTrack],
  }
  const createNode = name => ({
    name,
    connections: [],
    gain: { value: 1 },
    connect(target) { this.connections.push(target) },
    disconnect() {},
  })
  const fakeAudioCtx = {
    state: 'running',
    destination: createNode('dest'),
    closed: false,
    createMediaStreamSource: s => Object.assign(createNode(s === fakeStream ? 'mic' : 'remote'), { stream: s }),
    createAnalyser: () => ({
      fftSize: 256,
      connect() {},
      disconnect() {},
      getFloatTimeDomainData(buf) {
        for (let i = 0; i < buf.length; i += 1) buf[i] = 0.2 * Math.sin(i * 0.5)
      },
    }),
    createMediaStreamDestination: () => ({ stream: { getTracks: () => [] } }),
    createChannelMerger: () => createNode('merger'),
    createGain: () => createNode('gain'),
    close() { this.closed = true; this.state = 'closed'; return Promise.resolve() },
  }

  const fakeReceiver = {
    getCapabilities: () => ({
      codecs: [
        { mimeType: 'audio/opus', clockRate: 48000 },
        { mimeType: 'audio/PCMU', clockRate: 8000 },
        { mimeType: 'audio/PCMA', clockRate: 8000 },
      ],
    }),
  }

  const admission = {
    admission_id: 'adm-rtc-1',
    call_id: 'hcall-rtc-1',
    operation_id: 'op-rtc-1',
    media_session_id: 'msess-rtc-1',
    owner_lease_id: 'lease-rtc-1',
    transport_tier: 'webrtc_turn',
    allowed_transports: ['webrtc_turn', 'core_wss'],
    media_privacy_policy: 'relay_only',
    peer_encryption_required: false,
    signaling_ws_path: '/v1/signaling/ws',
    signaling_grant: 'grant-secret-30s',
    ice_servers: [{ urls: ['turn:turn.example:3478?transport=udp'], username: '1800000000:c1', credential: 'cred' }],
  }
  assert.equal(shouldUseWebRTCForAdmission(admission, FakePC), true)

  const events = []
  const rtc = new WebRTCCallMedia(200, (type, detail) => events.push({ type, detail }), {
    RTCPeerConnection: FakePC,
    WebSocket: FakeWS,
    RTCRtpReceiver: fakeReceiver,
    location: { protocol: 'https:', host: 'core.example' },
    preflightTimeoutMS: 3000,
    iceRestartTimeoutMS: 3000,
  })
  rtc.adoptAudio({ context: fakeAudioCtx, stream: fakeStream })
  const prepPromise = rtc.prepare(admission)

  await new Promise(resolve => setTimeout(resolve, 10))
  assert.equal(wsInstance.url, 'wss://core.example/v1/signaling/ws')
  assert.deepEqual(wsSent[0], { type: 'signaling.auth', version: 1, grant: 'grant-secret-30s' })

  // Server sends signaling.ready with relay_only.
  wsInstance.onmessage({ data: JSON.stringify({
    type: 'signaling.ready',
    version: 1,
    call_id: 'hcall-rtc-1',
    operation_id: 'op-rtc-1',
    media_session_id: 'msess-rtc-1',
    media_epoch: 1,
    ice_restart_epoch: 0,
    endpoint_role: 'caller',
    fixed_offerer: 'host',
    allowed_transports: ['webrtc_turn', 'core_wss'],
    media_privacy_policy: 'relay_only',
    peer_encryption_required: false,
    preflight_challenge: 'ch-rtc-1',
    ice_servers: admission.ice_servers,
  }) })
  assert.equal(pcConfigSeen.iceTransportPolicy, 'relay')
  assert.deepEqual(codecPrefsSeen.map(c => c.mimeType), ['audio/PCMU', 'audio/PCMA'])

  // Early remote relay candidate arrives BEFORE offer -> buffered cleanly.
  wsInstance.onmessage({ data: JSON.stringify({
    type: 'signaling.message',
    version: 1,
    kind: 'ice_candidate',
    candidate: 'candidate:1 1 udp 16777295 203.0.113.20 50001 typ relay raddr 0.0.0.0 rport 9 ufrag hostufrag1',
    sdp_mid: '0',
    sdp_mline_index: 0,
    username_fragment: 'hostufrag1',
  }) })
  assert.equal(pcInstance.addedCandidates.length, 0, 'candidate before offer must be buffered')

  // Host offer arrives -> creates answer AND flushes buffered candidate!
  wsInstance.onmessage({ data: JSON.stringify({
    type: 'signaling.message',
    version: 1,
    kind: 'offer',
    sdp: 'v=0\r\na=ice-ufrag:hostufrag1\r\na=ice-pwd:hostpwd1\r\n',
  }) })
  await new Promise(resolve => setTimeout(resolve, 15))
  assert.equal(pcInstance.addedCandidates.length, 1, 'buffered remote candidate flushed after setRemoteDescription')
  assert.ok(wsSent.some(m => m.type === 'signaling.message' && m.kind === 'answer' && m.sdp.includes('localufrag1')))

  // Local non-relay candidate is filtered out under relay_only; relay candidate sent with username_fragment!
  pcInstance.onicecandidate({ candidate: { candidate: 'candidate:1 1 udp 2122260223 192.168.1.5 55000 typ host', sdpMid: '0', sdpMLineIndex: 0 } })
  pcInstance.onicecandidate({ candidate: { candidate: 'candidate:2 1 udp 16777295 203.0.113.10 55001 typ relay raddr 0.0.0.0 rport 9', sdpMid: '0', sdpMLineIndex: 0 } })
  const sentCandidates = wsSent.filter(m => m.kind === 'ice_candidate')
  assert.equal(sentCandidates.length, 1, 'relay_only MUST NOT send host candidates')
  assert.equal(sentCandidates[0].username_fragment, 'localufrag1', 'trickled candidate must carry explicit username_fragment')

  // Remote audio track attaches + ICE reaches connected -> caller emits preflight_evidence
  // ONCE, but prepPromise MUST remain pending until host preflight_evidence arrives!
  let prepSettled = false
  prepPromise.then(() => { prepSettled = true }, () => { prepSettled = true })
  pcInstance.ontrack({ streams: [{ id: 'remote-stream-1' }] })
  pcInstance.iceConnectionState = 'connected'
  pcInstance.oniceconnectionstatechange()

  await new Promise(resolve => setTimeout(resolve, 25))
  assert.equal(wsSent.filter(m => m.kind === 'preflight_evidence').length, 1, 'caller sends preflight_evidence once')
  // Caller-role echo MUST be ignored and MUST NOT resolve prepPromise!
  wsInstance.onmessage({ data: JSON.stringify({
    type: 'signaling.message',
    version: 1,
    kind: 'preflight_evidence',
    endpoint_role: 'caller',
    preflight_ready: true,
  }) })
  await new Promise(resolve => setTimeout(resolve, 15))
  assert.equal(prepSettled, false, 'prepPromise must stay pending until host preflight_evidence arrives')

  // Host preflight_evidence arrives -> resolves prepPromise immediately!
  wsInstance.onmessage({ data: JSON.stringify({
    type: 'signaling.message',
    version: 1,
    kind: 'preflight_evidence',
    endpoint_role: 'host',
    preflight_ready: true,
  }) })
  const readyInfo = await prepPromise
  assert.equal(readyInfo.transportTier, 'webrtc_turn')
  assert.equal(wsSent.filter(m => m.kind === 'preflight_evidence').length, 1, 'caller sends preflight_evidence only once')
  assert.ok(wsSent.some(m => m.kind === 'preflight_evidence' && m.preflight_ready === true && m.transport_tier === 'webrtc_turn'))

  // LocalCallRecording binds remote MediaStreamAudioSourceNode cleanly!
  const prevMediaRecorder = globalThis.MediaRecorder
  try {
    globalThis.MediaRecorder = class {
      static isTypeSupported() { return true }
      constructor() { this.state = 'inactive'; this.mimeType = 'audio/webm' }
      start() { this.state = 'recording' }
      stop() { this.state = 'inactive'; this.onstop?.() }
    }
    rtc.markActive()
    const rec = rtc.startRecording({ consent: true })
    assert.equal(rec.state, 'recording')
    rtc.setMuted(true)
    assert.equal(fakeTrack.enabled, false)
    assert.equal(rec.micGain.gain.value, 0)
    rec.discard()
  } finally {
    if (prevMediaRecorder === undefined) delete globalThis.MediaRecorder
    else globalThis.MediaRecorder = prevMediaRecorder
  }

  // Mid-call disconnect triggers bounded ice_restart.
  pcInstance.iceConnectionState = 'disconnected'
  pcInstance.oniceconnectionstatechange()
  assert.ok(wsSent.some(m => m.kind === 'ice_restart'))

  // Transport-only disposal closes PC + WS while preserving mic & AudioContext for WSS fallback!
  const preserved = rtc.disposeTransportOnly()
  assert.equal(pcInstance.closed, true)
  assert.equal(wsInstance.closed, true)
  assert.equal(fakeTrack.stopped, false, 'disposeTransportOnly MUST NOT stop microphone tracks')
  assert.equal(fakeAudioCtx.closed, false, 'disposeTransportOnly MUST NOT close AudioContext')
  assert.equal(preserved.context, fakeAudioCtx)
  assert.equal(preserved.stream, fakeStream)

  // CallMedia seamlessly adopts preserved audio handle for zero-redial WSS fallback!
  const fallbackMedia = new CallMedia(200)
  fallbackMedia.adoptAudio(preserved)
  assert.equal(fallbackMedia.context, fakeAudioCtx)
  assert.equal(fallbackMedia.stream, fakeStream)
  fallbackMedia.close()
  assert.equal(fakeTrack.stopped, true, 'final close() stops microphone track cleanly')
  assert.equal(fakeAudioCtx.closed, true, 'final close() closes AudioContext cleanly')
}

// 5b. Host preflight_evidence{preflight_ready:false} and terminal transport_state fail fast!
{
  const runFastFailCase = async (signalMsg, expectedCode) => {
    let wsInstance = null
    class FakeWS {
      static OPEN = 1
      constructor(url) {
        this.url = url
        this.readyState = FakeWS.OPEN
        wsInstance = this
        queueMicrotask(() => this.onopen?.())
      }
      send() {}
      close() { this.readyState = 3 }
    }
    class FakePC {
      constructor() { this.iceConnectionState = 'new'; this.connectionState = 'new' }
      addTransceiver() { return {} }
      close() {}
    }
    const fakeStream = { getAudioTracks: () => [], getTracks: () => [] }
    const fakeAudioCtx = { state: 'running', createMediaStreamSource: () => null, close: () => Promise.resolve() }
    const rtc = new WebRTCCallMedia(200, () => {}, {
      RTCPeerConnection: FakePC,
      WebSocket: FakeWS,
      location: { protocol: 'https:', host: 'core.example' },
      preflightTimeoutMS: 5000,
    })
    rtc.adoptAudio({ context: fakeAudioCtx, stream: fakeStream })
    const start = Date.now()
    const prep = rtc.prepare({
      signaling_ws_path: '/v1/signaling/ws',
      signaling_grant: 'grant-fail-fast',
      transport_tier: 'webrtc_direct',
      allowed_transports: ['webrtc_direct', 'core_wss'],
    })
    await new Promise(resolve => setTimeout(resolve, 10))
    wsInstance.onmessage({ data: JSON.stringify({
      type: 'signaling.ready',
      version: 1,
      fixed_offerer: 'host',
      media_privacy_policy: 'direct_allowed',
      ice_servers: [],
    }) })
    wsInstance.onmessage({ data: JSON.stringify(signalMsg) })
    await assert.rejects(prep, err => err && err.code === expectedCode)
    assert.ok(Date.now() - start < 1000, `expected fast fail (<1s) for ${expectedCode}`)
    rtc.disposeTransportOnly()
  }

  await runFastFailCase({
    type: 'signaling.message',
    version: 1,
    kind: 'preflight_evidence',
    endpoint_role: 'host',
    preflight_ready: false,
    reason: 'preflight_timeout',
  }, 'host_preflight_failed')

  await runFastFailCase({
    type: 'signaling.message',
    version: 1,
    kind: 'transport_state',
    endpoint_role: 'host',
    reason: 'webrtc_create_failed',
  }, 'host_transport_webrtc_create_failed')
}

// 6. Zero-redial fallback_wss & peer_encryption_required coordinator contracts.
{
  const coordSrc = readFileSync(new URL('../src/goCallCoordinator.jsx', import.meta.url), 'utf8')
  assert.match(coordSrc, /WebRTCCallMedia/, 'goCallCoordinator wires WebRTCCallMedia')
  assert.match(coordSrc, /shouldUseWebRTCForAdmission/, 'goCallCoordinator checks WebRTC admission capability')
  assert.match(coordSrc, /isFallbackToWSSAllowed/, 'goCallCoordinator enforces peer_encryption_required before fallback')
  assert.match(coordSrc, /disposeTransportOnly\(\)/, 'goCallCoordinator uses transport-only disposal for zero-redial fallback')
  assert.match(coordSrc, /action:\s*'fallback_wss'/, 'goCallCoordinator calls fallback_wss action')
  assert.match(coordSrc, /fallback\.call_id !== call\.call_id/, 'goCallCoordinator guards call_id invariance on fallback')
}

// 7. PhoneLink internal SIM host_only display hook (Phase 5 #134).
{
  const iccid = '89860111222333444555'
  const lineID = `hosted-${iccid}`
  const snap = mapBrowserSnapshot({
    type: 'browser.snapshot',
    at: '2026-12-26T13:00:00Z',
    catalog: {
      lines: [{
        id: lineID,
        name: 'PhoneLink Pixel',
        enabled: true,
        card_id: iccid,
        execution_mode: 'agent_hosted',
        management: 'host_only',
        provider_kind: 'phonelink_internal_sim',
        host_agent_id: 'android-pixel-1',
        host_label: 'Pixel 9',
        presence_state: 'ready',
        sms_ready: true,
        execution_revision: 3,
      }],
    },
    lines: [],
    voice_routes: [{
      line_id: lineID,
      card_id: iccid,
      execution_kind: 'agent_hosted',
      management_mode: 'host_only',
      provider_kind: 'phonelink_internal_sim',
      host_agent_id: 'android-pixel-1',
      host_label: 'Pixel 9',
      presence_state: 'ready',
      voice_ready: true,
      signaling_url: '/v1/signaling/ws',
      transport_tiers: ['webrtc_direct', 'webrtc_turn', 'core_wss'],
      execution_revision: 3,
    }],
    devices: [],
  })

  const inst = snap.instances[0]
  assert.equal(isHostedLine(inst), true)
  assert.equal(isPhoneLinkHostedLine(inst), true)
  assert.equal(inst.management, 'host_only')
  assert.equal(inst.signaling_url, '/v1/signaling/ws')
  assert.deepEqual(inst.transport_tiers, ['webrtc_direct', 'webrtc_turn', 'core_wss'])

  const opt = buildRichLineOption(inst, { service: 'sms' })
  assert.equal(opt.management, 'host_only')
  assert.ok(opt.badges.includes('Hosted · Pixel 9'), 'renders Hosted · <HostLabel> badge')
  assert.ok(opt.badges.includes('Cellular SIM'), 'renders Cellular SIM route badge for phonelink_internal_sim')
  assert.equal(opt.status, 'Cellular Ready')
  assert.ok(opt.keywords.includes('phonelink_internal_sim'))
}

console.log('webrtcCallMediaContracts tests passed')
