import { LocalCallRecording } from './callRecording.js'

const DEFAULT_SIGNALING_PATH = '/v1/signaling/ws'
const DEFAULT_PREFLIGHT_TIMEOUT_MS = 8000
const DEFAULT_ICE_RESTART_TIMEOUT_MS = 9000
const MAX_PENDING_REMOTE_CANDIDATES = 64
const MIN_SIGNAL_SAMPLES = 8
const MIN_SIGNAL_AMPLITUDE = 8 / 32768
const TERMINAL_HOST_TRANSPORT_REASONS = new Set([
  'webrtc_create_failed',
  'create_offer_failed',
  'prepare_voice_failed',
  'voice_unavailable',
  'ending_unknown',
  'failed',
  'closed',
  'disconnected',
  'ice_failed',
  'terminated',
  'host_offline',
  'generation_mismatch',
  'card_identity_ambiguous',
])

export function buildSignalingWSUrl(path = DEFAULT_SIGNALING_PATH, loc = globalThis.location) {
  const cleanPath = String(path || DEFAULT_SIGNALING_PATH).trim()
  if (!cleanPath.startsWith('/') || cleanPath.includes('?') || cleanPath.includes('#')) {
    throw new Error('Signaling WebSocket path must be a relative path with no query string or fragment')
  }
  const protocol = String(loc?.protocol || 'https:') === 'https:' ? 'wss' : 'ws'
  const host = String(loc?.host || '')
  if (!host) throw new Error('Signaling WebSocket host is unavailable')
  return `${protocol}://${host}${cleanPath}`
}

export function buildRTCConfiguration({ iceServers = [], mediaPrivacyPolicy = 'direct_allowed' } = {}) {
  const normalized = (Array.isArray(iceServers) ? iceServers : [])
    .filter(entry => entry && (Array.isArray(entry.urls) ? entry.urls.length > 0 : Boolean(entry.urls)))
    .map(entry => ({
      urls: Array.isArray(entry.urls) ? [...entry.urls] : [String(entry.urls)],
      ...(entry.username ? { username: String(entry.username) } : {}),
      ...(entry.credential ? { credential: String(entry.credential) } : {}),
    }))
  const relayOnly = String(mediaPrivacyPolicy || '').trim().toLowerCase() === 'relay_only'
  return {
    iceServers: normalized,
    iceTransportPolicy: relayOnly ? 'relay' : 'all',
    bundlePolicy: 'max-bundle',
    rtcpMuxPolicy: 'require',
  }
}

export function selectG711CodecPreferences(capabilities) {
  const codecs = Array.isArray(capabilities?.codecs) ? capabilities.codecs : []
  const pcmu = []
  const pcma = []
  for (const codec of codecs) {
    const mime = String(codec?.mimeType || '').toLowerCase()
    const rate = Number(codec?.clockRate || 0)
    if (rate !== 8000) continue
    if (mime === 'audio/pcmu') pcmu.push(codec)
    else if (mime === 'audio/pcma') pcma.push(codec)
  }
  return [...pcmu, ...pcma]
}

export function parseSDPIceUfrag(sdp) {
  const match = String(sdp || '').match(/^a=ice-ufrag:([^\r\n]+)/m)
  return match ? match[1].trim() : ''
}

export function extractCandidateUfrag(candidateStr, fallback = '') {
  const match = String(candidateStr || '').match(/\bufrag\s+([^\s]+)/i)
  if (match && match[1]) return match[1].trim()
  return String(fallback || '').trim()
}

export function isRelayCandidateString(candidateStr) {
  return /\btyp\s+relay\b/i.test(String(candidateStr || ''))
}

export function hasAudioSignalSamples(samples) {
  if (!samples || typeof samples.length !== 'number') return false
  let count = 0
  for (let i = 0; i < samples.length; i += 1) {
    if (Math.abs(samples[i]) > MIN_SIGNAL_AMPLITUDE) {
      count += 1
      if (count >= MIN_SIGNAL_SAMPLES) return true
    }
  }
  return false
}

export function isFallbackToWSSAllowed({ peerEncryptionRequired = false, allowedTransports = null } = {}) {
  if (peerEncryptionRequired === true) return false
  if (Array.isArray(allowedTransports) && allowedTransports.length > 0) {
    return allowedTransports.includes('core_wss')
  }
  return true
}

export function shouldUseWebRTCForAdmission(admission, PeerConnectionCtor = globalThis.RTCPeerConnection) {
  if (typeof PeerConnectionCtor !== 'function') return false
  if (!admission || typeof admission !== 'object') return false
  if (!admission.signaling_grant || !admission.signaling_ws_path) return false
  const tier = String(admission.transport_tier || '').trim().toLowerCase()
  const allowed = Array.isArray(admission.allowed_transports) ? admission.allowed_transports : []
  return tier === 'webrtc_direct' || tier === 'webrtc_turn' ||
    allowed.includes('webrtc_direct') || allowed.includes('webrtc_turn')
}

export class WebRTCCallMedia {
  constructor(bufferMS = 200, onEvent = () => {}, deps = {}) {
    this.bufferMS = Number(bufferMS) || 200
    this.onEvent = onEvent
    this.PeerConnectionCtor = deps.RTCPeerConnection || globalThis.RTCPeerConnection
    this.WebSocketCtor = deps.WebSocket || globalThis.WebSocket
    this.ReceiverCtor = deps.RTCRtpReceiver || globalThis.RTCRtpReceiver
    this.locationObj = deps.location || globalThis.location
    this.preflightTimeoutMS = Number(deps.preflightTimeoutMS) || DEFAULT_PREFLIGHT_TIMEOUT_MS
    this.iceRestartTimeoutMS = Number(deps.iceRestartTimeoutMS) || DEFAULT_ICE_RESTART_TIMEOUT_MS

    this.context = null
    this.stream = null
    this.source = null
    this.remoteStream = null
    this.remoteSource = null
    this.remoteAnalyser = null
    this.localAnalyser = null
    this.remoteAudioEl = null
    this.socket = null
    this.pc = null
    this.recording = null

    this.started = false
    this.closed = false
    this.phase = 'opening'
    this.muted = false
    this.transportTier = 'webrtc_direct'
    this.mediaPrivacyPolicy = 'direct_allowed'
    this.peerEncryptionRequired = false
    this.allowedTransports = []
    this.mediaEpoch = 1
    this.iceRestartEpoch = 0
    this.localUfrag = ''
    this.hostPreflightReady = false
    this.callerPreflightSent = false
    this.selectedLocalType = ''
    this.selectedRemoteType = ''
    this.pendingRemoteCandidates = []
    this.stats = {
      capture_callbacks: 0,
      playback_callbacks: 0,
      played_frames: 0,
      packets_sent: 0,
      packets_received: 0,
      remote_signal_checks: 0,
    }

    this.preflightTimer = null
    this.statsTimer = null
    this.iceRestartTimer = null
    this.iceRestartInFlight = false
    this.readyResolve = null
    this.readyReject = null
  }

  adoptAudio({ context, stream, source = null } = {}) {
    if (!context || !stream) throw new Error('Shared browser audio session is required')
    this.context = context
    this.stream = stream
    this.source = source || (typeof context.createMediaStreamSource === 'function'
      ? context.createMediaStreamSource(stream)
      : null)
    if (this.source && typeof context.createAnalyser === 'function') {
      try {
        this.localAnalyser = context.createAnalyser()
        this.localAnalyser.fftSize = 256
        this.source.connect(this.localAnalyser)
      } catch {}
    }
    this.applyMuteToTracks()
  }

  applyMuteToTracks() {
    for (const track of this.stream?.getAudioTracks?.() || this.stream?.getTracks?.() || []) {
      try { track.enabled = !this.muted } catch {}
    }
  }

  async prepare(admission) {
    if (this.closed) throw new Error('WebRTC call media is closed')
    if (!this.context || !this.stream) throw new Error('Shared browser audio session must be opened before prepare')
    if (!admission?.signaling_grant) throw new Error('WebRTC signaling grant is missing')

    this.admission = admission
    this.mediaPrivacyPolicy = String(admission.media_privacy_policy || 'direct_allowed')
    this.peerEncryptionRequired = admission.peer_encryption_required === true
    this.allowedTransports = Array.isArray(admission.allowed_transports) ? [...admission.allowed_transports] : []
    this.mediaEpoch = Number(admission.media_epoch || 1) || 1
    this.transportTier = String(admission.transport_tier || (this.mediaPrivacyPolicy === 'relay_only' ? 'webrtc_turn' : 'webrtc_direct'))
    this.hostPreflightReady = false
    this.callerPreflightSent = false

    const wsUrl = buildSignalingWSUrl(admission.signaling_ws_path || DEFAULT_SIGNALING_PATH, this.locationObj)
    const ready = new Promise((resolve, reject) => {
      this.readyResolve = resolve
      this.readyReject = reject
    })

    this.preflightTimer = setTimeout(() => {
      this.fail(new Error('WebRTC audio preflight timed out'))
    }, this.preflightTimeoutMS)

    const WS = this.WebSocketCtor
    if (typeof WS !== 'function') {
      this.fail(new Error('WebSocket is unavailable'))
      return ready
    }

    const socket = new WS(wsUrl)
    this.socket = socket
    socket.onopen = () => {
      if (this.socket !== socket || this.closed) return
      socket.send(JSON.stringify({
        type: 'signaling.auth',
        version: 1,
        grant: admission.signaling_grant,
      }))
    }
    socket.onmessage = event => {
      if (this.socket !== socket || this.closed) return
      let message
      try { message = JSON.parse(event.data) } catch {
        this.fail(new Error('Signaling frame is not valid JSON'))
        return
      }
      void this.handleSignalingMessage(message)
    }
    socket.onerror = () => {}
    socket.onclose = event => {
      if (this.socket !== socket || this.closed) return
      this.socket = null
      if (this.phase === 'opening') {
        this.fail(new Error(`Signaling WS closed (${event?.code || 1006})`))
      } else if (this.phase === 'active' && event?.code !== 1000) {
        this.onEvent('reconnecting', `Signaling WS closed (${event?.code || 1006})`)
      }
    }

    return ready
  }

  sendSignaling(payload) {
    if (this.closed || this.socket?.readyState !== (this.WebSocketCtor?.OPEN ?? 1)) return
    this.socket.send(JSON.stringify(payload))
  }

  async handleSignalingMessage(message) {
    if (!message || typeof message !== 'object' || this.closed) return
    switch (message.type) {
      case 'signaling.ready': {
        if (message.fixed_offerer && message.fixed_offerer !== 'host') {
          this.fail(new Error('Unsupported signaling fixed_offerer'))
          return
        }
        this.mediaPrivacyPolicy = String(message.media_privacy_policy || this.mediaPrivacyPolicy || 'direct_allowed')
        this.peerEncryptionRequired = message.peer_encryption_required === true || this.peerEncryptionRequired
        if (Array.isArray(message.allowed_transports)) this.allowedTransports = [...message.allowed_transports]
        if (message.media_epoch != null) this.mediaEpoch = Number(message.media_epoch) || this.mediaEpoch
        if (message.ice_restart_epoch != null) this.iceRestartEpoch = Number(message.ice_restart_epoch) || 0
        const iceServers = Array.isArray(message.ice_servers) ? message.ice_servers : (this.admission?.ice_servers || [])
        this.setupPeerConnection(iceServers)
        return
      }

      case 'signaling.message': {
        if (message.media_epoch != null) this.mediaEpoch = Number(message.media_epoch) || this.mediaEpoch
        if (message.ice_restart_epoch != null) this.iceRestartEpoch = Number(message.ice_restart_epoch) || this.iceRestartEpoch
        if (message.kind === 'offer') {
          await this.handleRemoteOffer(String(message.sdp || ''))
        } else if (message.kind === 'ice_candidate') {
          await this.handleRemoteCandidate(message)
        } else if (message.kind === 'preflight_evidence') {
          if (String(message.endpoint_role || '').trim().toLowerCase() === 'caller') {
            return
          }
          if (message.preflight_ready === true) {
            this.hostPreflightReady = true
            await this.evaluatePreflightProgress()
          } else if (message.preflight_ready === false) {
            this.fail(Object.assign(new Error(message.reason || 'host_preflight_failed'), { code: 'host_preflight_failed' }))
          }
        } else if (message.kind === 'transport_state') {
          const reason = String(message.reason || '').trim().toLowerCase()
          if (this.phase === 'opening' && TERMINAL_HOST_TRANSPORT_REASONS.has(reason)) {
            this.fail(Object.assign(new Error(`host_transport_${reason}`), { code: `host_transport_${reason}` }))
          }
        } else if (message.kind === 'terminate') {
          this.onEvent('ended', message.reason || 'Host ended WebRTC media')
          this.close()
        }
        return
      }

      case 'signaling.fallback': {
        this.transportTier = String(message.transport_tier || 'core_wss')
        this.onEvent('fallback', this.transportTier)
        return
      }

      case 'signaling.error': {
        const err = Object.assign(new Error(message.code || 'signaling_error'), { code: message.code || 'signaling_error' })
        this.fail(err)
        return
      }
    }
  }

  setupPeerConnection(iceServers) {
    if (this.pc) return
    const PC = this.PeerConnectionCtor
    if (typeof PC !== 'function') {
      this.fail(new Error('RTCPeerConnection is unavailable'))
      return
    }
    const rtcConfig = buildRTCConfiguration({
      iceServers,
      mediaPrivacyPolicy: this.mediaPrivacyPolicy,
    })
    const pc = new PC(rtcConfig)
    this.pc = pc

    const tracks = this.stream?.getAudioTracks?.() || this.stream?.getTracks?.() || []
    let audioTransceiver = null
    if (typeof pc.addTransceiver === 'function') {
      const track = tracks[0] || 'audio'
      audioTransceiver = pc.addTransceiver(track, {
        direction: 'sendrecv',
        ...(tracks[0] ? { streams: [this.stream] } : {}),
      })
    } else if (typeof pc.addTrack === 'function' && tracks[0]) {
      pc.addTrack(tracks[0], this.stream)
      audioTransceiver = pc.getTransceivers?.()?.find(tr => tr?.receiver?.track?.kind === 'audio' || tr?.sender?.track?.kind === 'audio') || null
    }

    if (audioTransceiver && typeof audioTransceiver.setCodecPreferences === 'function') {
      const caps = this.ReceiverCtor?.getCapabilities?.('audio')
      const g711 = selectG711CodecPreferences(caps)
      if (g711.length > 0) {
        try { audioTransceiver.setCodecPreferences(g711) } catch {}
      }
    }

    pc.onicecandidate = event => {
      if (this.pc !== pc || this.closed || !event?.candidate?.candidate) return
      const candidateStr = String(event.candidate.candidate)
      if (this.mediaPrivacyPolicy === 'relay_only' && !isRelayCandidateString(candidateStr)) {
        return
      }
      const ufrag = extractCandidateUfrag(candidateStr, event.candidate.usernameFragment || this.localUfrag)
      this.sendSignaling({
        type: 'signaling.message',
        version: 1,
        kind: 'ice_candidate',
        candidate: candidateStr,
        sdp_mid: event.candidate.sdpMid ?? '0',
        sdp_mline_index: Number.isInteger(event.candidate.sdpMLineIndex) ? event.candidate.sdpMLineIndex : 0,
        username_fragment: ufrag,
      })
    }

    pc.ontrack = event => {
      if (this.pc !== pc || this.closed) return
      const remoteStream = event?.streams?.[0] || (event?.track && typeof globalThis.MediaStream === 'function'
        ? new globalThis.MediaStream([event.track])
        : null)
      if (!remoteStream) return
      this.attachRemoteStream(remoteStream)
    }

    const onStateChange = () => {
      if (this.pc !== pc || this.closed) return
      const state = pc.iceConnectionState || pc.connectionState || ''
      if (state === 'connected' || state === 'completed') {
        this.iceRestartInFlight = false
        clearTimeout(this.iceRestartTimer)
        this.iceRestartTimer = null
        this.started = true
        void this.evaluatePreflightProgress()
        if (this.phase === 'active') this.onEvent('reconnected', 'WebRTC ICE connected')
      } else if ((state === 'disconnected' || state === 'failed') && this.phase === 'active') {
        this.triggerBoundedICERestart(state)
      } else if (state === 'failed' && this.phase === 'opening') {
        this.fail(new Error('WebRTC ICE connection failed during preflight'))
      }
    }
    pc.oniceconnectionstatechange = onStateChange
    pc.onconnectionstatechange = onStateChange

    this.statsTimer = setInterval(() => {
      void this.evaluatePreflightProgress()
    }, 200)
  }

  attachRemoteStream(remoteStream) {
    this.remoteStream = remoteStream
    if (this.context && typeof this.context.createMediaStreamSource === 'function') {
      try {
        this.remoteSource = this.context.createMediaStreamSource(remoteStream)
        if (typeof this.context.createAnalyser === 'function') {
          this.remoteAnalyser = this.context.createAnalyser()
          this.remoteAnalyser.fftSize = 256
          this.remoteSource.connect(this.remoteAnalyser)
        }
        if (this.context.destination) {
          this.remoteSource.connect(this.context.destination)
        }
      } catch {}
    }
    if (typeof globalThis.Audio === 'function') {
      try {
        const el = new globalThis.Audio()
        el.autoplay = true
        el.muted = true
        el.srcObject = remoteStream
        void el.play?.().catch?.(() => {})
        this.remoteAudioEl = el
      } catch {}
    }
  }

  async handleRemoteOffer(sdp) {
    if (!this.pc || this.closed) return
    if (!sdp) {
      this.fail(new Error('Empty remote WebRTC offer SDP'))
      return
    }
    try {
      await this.pc.setRemoteDescription({ type: 'offer', sdp })
      const buffered = this.pendingRemoteCandidates.splice(0, this.pendingRemoteCandidates.length)
      for (const candidate of buffered) {
        try { await this.pc.addIceCandidate(candidate) } catch {}
      }
      const answer = await this.pc.createAnswer()
      await this.pc.setLocalDescription(answer)
      this.localUfrag = parseSDPIceUfrag(answer?.sdp || this.pc.localDescription?.sdp)
      this.sendSignaling({
        type: 'signaling.message',
        version: 1,
        kind: 'answer',
        sdp: String(answer?.sdp || this.pc.localDescription?.sdp || ''),
      })
    } catch (error) {
      this.fail(error)
    }
  }

  async handleRemoteCandidate(msg) {
    if (!this.pc || this.closed || !msg?.candidate) return
    if (this.mediaPrivacyPolicy === 'relay_only' && !isRelayCandidateString(msg.candidate)) {
      return
    }
    const init = {
      candidate: String(msg.candidate),
      sdpMid: msg.sdp_mid ?? '0',
      sdpMLineIndex: Number.isInteger(msg.sdp_mline_index) ? msg.sdp_mline_index : 0,
      ...(msg.username_fragment ? { usernameFragment: String(msg.username_fragment) } : {}),
    }
    if (!this.pc.remoteDescription) {
      if (this.pendingRemoteCandidates.length < MAX_PENDING_REMOTE_CANDIDATES) {
        this.pendingRemoteCandidates.push(init)
      }
      return
    }
    try {
      await this.pc.addIceCandidate(init)
    } catch {}
  }

  triggerBoundedICERestart(reason) {
    if (this.closed || this.iceRestartInFlight) return
    this.iceRestartInFlight = true
    this.onEvent('reconnecting', `WebRTC ICE ${reason}; requesting bounded restart`)
    this.sendSignaling({
      type: 'signaling.message',
      version: 1,
      kind: 'ice_restart',
      reason: `ice_${reason}`,
    })
    this.iceRestartTimer = setTimeout(() => {
      if (!this.closed && this.iceRestartInFlight) {
        this.iceRestartInFlight = false
        this.fail(new Error('WebRTC mid-call ICE restart timed out'))
      }
    }, this.iceRestartTimeoutMS)
  }

  sampleAnalyserSignal(analyser) {
    if (!analyser || typeof analyser.getFloatTimeDomainData !== 'function') return false
    const buf = new Float32Array(analyser.fftSize || 256)
    analyser.getFloatTimeDomainData(buf)
    return hasAudioSignalSamples(buf)
  }

  async evaluatePreflightProgress() {
    if (!this.pc || this.closed) return
    let packetsSent = 0
    let packetsReceived = 0
    let localType = this.selectedLocalType
    let remoteType = this.selectedRemoteType
    try {
      const report = await this.pc.getStats?.()
      if (report && typeof report.forEach === 'function') {
        const candidates = new Map()
        let activePair = null
        report.forEach(stat => {
          if (!stat) return
          if (stat.type === 'local-candidate' || stat.type === 'remote-candidate') {
            candidates.set(stat.id, stat)
          } else if (stat.type === 'outbound-rtp' && stat.kind === 'audio') {
            packetsSent += Number(stat.packetsSent || 0)
          } else if (stat.type === 'inbound-rtp' && stat.kind === 'audio') {
            packetsReceived += Number(stat.packetsReceived || 0)
          } else if (stat.type === 'candidate-pair' && (stat.selected || stat.nominated || stat.state === 'succeeded')) {
            if (!activePair || stat.selected) activePair = stat
          }
        })
        if (activePair) {
          localType = String(candidates.get(activePair.localCandidateId)?.candidateType || localType || '')
          remoteType = String(candidates.get(activePair.remoteCandidateId)?.candidateType || remoteType || '')
        }
      }
    } catch {}

    this.stats.packets_sent = packetsSent
    this.stats.packets_received = packetsReceived
    if (packetsSent > 0) this.stats.capture_callbacks = Math.max(this.stats.capture_callbacks, packetsSent)
    if (packetsReceived > 0) {
      this.stats.playback_callbacks = Math.max(this.stats.playback_callbacks, packetsReceived)
      this.stats.played_frames = Math.max(this.stats.played_frames, packetsReceived)
    }
    if (this.sampleAnalyserSignal(this.remoteAnalyser)) {
      this.stats.remote_signal_checks += 1
    }
    if (localType) this.selectedLocalType = localType
    if (remoteType) this.selectedRemoteType = remoteType
    if (this.mediaPrivacyPolicy === 'relay_only' || localType === 'relay' || remoteType === 'relay') {
      this.transportTier = 'webrtc_turn'
    } else if (localType || remoteType) {
      this.transportTier = 'webrtc_direct'
    }

    if (this.phase !== 'opening') return
    const iceConnected = ['connected', 'completed'].includes(this.pc.iceConnectionState || this.pc.connectionState || '')
    const mediaFlowing = packetsSent >= 2 && packetsReceived >= 2
    const audioEvidenceOK = this.remoteAnalyser ? (this.stats.remote_signal_checks >= 1 || packetsReceived >= 4) : mediaFlowing
    if (iceConnected && mediaFlowing && audioEvidenceOK) {
      if (!this.callerPreflightSent) {
        this.callerPreflightSent = true
        this.sendSignaling({
          type: 'signaling.message',
          version: 1,
          kind: 'preflight_evidence',
          preflight_ready: true,
          transport_tier: this.transportTier,
          selected_local_type: this.selectedLocalType,
          selected_remote_type: this.selectedRemoteType,
        })
      }
      if (this.hostPreflightReady === true) {
        this.phase = 'ready'
        this.started = true
        clearTimeout(this.preflightTimer)
        this.preflightTimer = null
        const resolve = this.readyResolve
        this.readyResolve = this.readyReject = null
        resolve?.({
          transportTier: this.transportTier,
          selectedLocalType: this.selectedLocalType,
          selectedRemoteType: this.selectedRemoteType,
        })
      }
    }
  }

  markActive() {
    this.phase = 'active'
    this.started = true
    this.onEvent('active')
  }

  setMuted(value) {
    this.muted = Boolean(value)
    this.applyMuteToTracks()
    this.recording?.setMuted(this.muted)
  }

  startRecording({ consent, onChange } = {}) {
    if (consent !== true) throw new Error('Explicit recording consent is required')
    if (this.closed || this.phase !== 'active' || !this.started || !this.remoteSource ||
        (this.recording && !['discarded', 'failed'].includes(this.recording.state))) {
      throw new Error('An active WebRTC call with remote audio and no retained recording is required')
    }
    const recording = new LocalCallRecording({
      context: this.context,
      microphone: this.source,
      playback: this.remoteSource,
      muted: this.muted,
      onChange,
    })
    this.recording = recording
    return recording.start(consent)
  }

  fail(error) {
    if (this.closed) return
    clearTimeout(this.preflightTimer)
    clearInterval(this.statsTimer)
    clearTimeout(this.iceRestartTimer)
    this.preflightTimer = this.statsTimer = this.iceRestartTimer = null
    const reject = this.readyReject
    this.readyResolve = this.readyReject = null
    reject?.(error)
    this.onEvent('failed', error?.message || String(error))
  }

  // disposeTransportOnly tears down ONLY the RTCPeerConnection, signaling WS,
  // and remote stream nodes, preserving the single user-gesture AudioContext
  // and microphone MediaStream for zero-redial Core WSS fallback!
  disposeTransportOnly() {
    clearTimeout(this.preflightTimer)
    clearInterval(this.statsTimer)
    clearTimeout(this.iceRestartTimer)
    this.preflightTimer = this.statsTimer = this.iceRestartTimer = null
    this.readyResolve = this.readyReject = null
    this.started = false
    this.closed = true
    this.recording?.stop('transport_fallback')
    try { this.socket?.close?.(1000, 'webrtc transport disposed') } catch {}
    this.socket = null
    try { this.pc?.close?.() } catch {}
    this.pc = null
    try { this.remoteSource?.disconnect?.() } catch {}
    try { this.remoteAnalyser?.disconnect?.() } catch {}
    try { this.localAnalyser?.disconnect?.() } catch {}
    if (this.remoteAudioEl) {
      try { this.remoteAudioEl.pause?.() } catch {}
      try { this.remoteAudioEl.srcObject = null } catch {}
      this.remoteAudioEl = null
    }
    this.remoteSource = null
    this.remoteAnalyser = null
    this.localAnalyser = null
    this.remoteStream = null
    const preserved = { context: this.context, stream: this.stream, source: this.source }
    this.context = null
    this.stream = null
    this.source = null
    return preserved
  }

  close() {
    if (this.closed) return
    const preserved = this.disposeTransportOnly()
    try { preserved.source?.disconnect?.() } catch {}
    for (const track of preserved.stream?.getTracks?.() || []) {
      try { track.stop() } catch {}
    }
    if (preserved.context?.state !== 'closed') {
      void preserved.context?.close?.()
    }
  }
}
