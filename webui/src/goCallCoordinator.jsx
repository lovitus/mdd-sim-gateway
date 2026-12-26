import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { api } from './api.js'
import { getCallAudioBufferMS } from './browserPreferences.js'
import { CallMedia, normalizeDialTarget, selectCallID } from './goCallMedia.js'
import { WebRTCCallMedia, isFallbackToWSSAllowed, shouldUseWebRTCForAdmission } from './webrtcCallMedia.js'
import { hostedLineLabel, isHostedLine, operationID } from './goV1Adapter.js'
import {
  formatStructuredPolicyError,
  isDefinitiveNotDispatchedError,
  isOwnerRole,
  resolveLineCapabilities,
} from './mdd/accessControl.js'
import { useI18n } from './mdd/i18n.jsx'
import { dialogs } from './dialogs.js'
import { recordingSupported, requestLocalRecording } from './callRecording.js'
import { runCallStabilityTest } from './mdd/callStability.js'

function observeTestCall(call,type,cause='') {
  try {call.testObserver?.(type,{call_id:call.call_id,stats:{...call.media?.stats},cause})}catch{}
}

export function buildVoiceRoutes(instances, voiceRoutes = []) {
  const byLine = new Map((instances || []).map(line => [String(line.id), line]))
  const hostedRouteByLine = new Map()
  for (const vr of voiceRoutes || []) {
    if (vr?.execution_kind === 'agent_hosted' && vr.line_id) {
      hostedRouteByLine.set(String(vr.line_id), vr)
    }
  }
  const result = []
  for (const line of instances || []) {
    const lid = String(line.id)
    if (isHostedLine(line)) {
      const vr = hostedRouteByLine.get(lid) || line.voice_route
      const ready = vr ? (vr.voice_ready === true && vr.quarantined !== true) : (line.operations?.vowifi_call?.ready === true && line.quarantined !== true)
      if (ready) result.push({ line, mode: 'hosted', route: vr || null })
      continue
    }
    if (line.operations?.vowifi_call?.ready) result.push({ line, mode: 'vowifi', route: null })
    if (line.operations?.cellular_call?.ready) result.push({ line, mode: 'cellular', route: null })
  }
  // Also project voice_routes[] hosted lines even if catalog projection arrived slightly later.
  for (const [lid, vr] of hostedRouteByLine.entries()) {
    if (byLine.has(lid) || vr.voice_ready !== true || vr.quarantined === true) continue
    result.push({
      line: {
        id: lid,
        name: vr.host_label ? `${lid} · ${vr.host_label}` : lid,
        iccid: vr.card_id || '',
        card_id: vr.card_id || '',
        execution_mode: 'agent_hosted',
        management: 'host_only',
        provider_kind: vr.provider_kind || '',
        host_agent_id: vr.host_agent_id || '',
        host_label: vr.host_label || '',
        execution_revision: vr.execution_revision || 0,
      },
      mode: 'hosted',
      route: vr,
    })
  }
  return result
}

export function mergeIncomingCalls({ instances = [], statuses = {}, cellularIncoming = [], hostedIncoming = [], authState = undefined }) {
  const effectiveAuth = authState === undefined
    ? { role: 'owner', account_id: 'default', principal_id: 'owner' }
    : authState
  const owner = isOwnerRole(effectiveAuth)
  const withCapability = (line, mode, call) => {
    const caps = resolveLineCapabilities(line, effectiveAuth)
    if (!owner && !caps.receive_incoming_ring) return null
    return {
      line,
      mode,
      call,
      canAnswer: owner || caps.answer_incoming === true,
      canReject: owner || caps.answer_incoming === true,
    }
  }
  const values = []
  for (const line of instances || []) {
    if (isHostedLine(line)) continue
    const call = statuses[`vowifi:${line.id}`]?.status?.pending_incoming_call
    if (call) {
      const item = withCapability(line, 'vowifi', call)
      if (item) values.push(item)
    }
  }
  for (const call of cellularIncoming || []) {
    const line = (instances || []).find(value => String(value.id) === String(call.line_id))
    if (line) {
      const item = withCapability(line, 'cellular', call)
      if (item) values.push(item)
    }
  }
  for (const call of hostedIncoming || []) {
    if (call?.state !== 'ringing_in' || call?.answered_elsewhere === true) continue
    const line = (instances || []).find(value => String(value.id) === String(call.line_id)) || {
      id: String(call.line_id || ''),
      name: String(call.line_id || ''),
      iccid: String(call.card_id || ''),
      card_id: String(call.card_id || ''),
      execution_mode: 'agent_hosted',
      management: 'host_only',
      provider_kind: String(call.provider_kind || ''),
      host_agent_id: String(call.host_agent_id || ''),
      execution_revision: Number(call.execution_revision || 0) || 0,
    }
    const item = withCapability(line, 'hosted', call)
    if (item) values.push(item)
  }
  return values
}

export function shouldSendCarrierHangupOnWebClose(call) {
  if (!call || !call.submitted) return false
  if (call.direction === 'incoming' && !call.admissionAccepted) return false
  return true
}

function ambiguousStart(error) {
  if (isDefinitiveNotDispatchedError(error)) return false
  const code = error?.code || error?.data?.code || error?.data?.detail?.code
  if (['answered_elsewhere', 'incoming_call_already_claimed', 'hosted_media_not_ready', 'hosted_line_quarantined', 'call_owner_lease_mismatch'].includes(code)) {
    return false
  }
  return !error?.status || error.status >= 500 || [
    'operation_timeout', 'provider_transport_failed', 'invalid_provider_response',
    'cellular_call_start_uncertain', 'cellular_incoming_answer_uncertain',
    'dispatched_uncertain', 'host_dispatch_uncertain',
  ].includes(code)
}

function terminalMissing(error) {
  const code = error?.code || error?.data?.code || error?.data?.detail?.code
  return code === 'call_not_found' || code === 'cellular_call_not_found' || code === 'call_admission_not_found'
}

function activeStatus(status, call) {
  if (!status || !call?.lease?.session_id) return false
  if (call.direction === 'incoming' && !call.admissionAccepted) return false
  if (call.mode === 'cellular')
    return (status.sessions || []).some(session => session.session_id === call.lease.session_id && session.phase === 'active')
  return status.active_call?.call_id === call.call_id
}

function presentStatus(status, call) {
  if (!status || !call) return null
  if (call.mode === 'cellular')
    return (status.sessions || []).some(session => session.session_id === call.lease?.session_id)
  return status.active_call?.call_id === call.call_id
}

export function useGoCallCoordinator({ enabled, instances, subscribe, showToast, authState }) {
  const { t } = useI18n()
  const effectiveAuth = authState === undefined
    ? { role: 'owner', account_id: 'default', principal_id: 'owner' }
    : authState
  const owner = isOwnerRole(effectiveAuth)
  const [voiceRoutes, setVoiceRoutes] = useState([])
  const [hostedIncoming, setHostedIncoming] = useState([])
  const routes = useMemo(() => buildVoiceRoutes(instances, voiceRoutes), [instances, voiceRoutes])
  const [current, setCurrent] = useState(null)
  const currentRef = useRef(null)
  const recordingRef = useRef(null)
  const recordingRequestRef = useRef(null)
  const [recording, setRecording] = useState(null)
  const [recordingBusy, setRecordingBusy] = useState(false)
  const discardRecordingNow = useCallback(() => {
    const owned = recordingRef.current
    recordingRef.current = null
    owned?.discard()
    setRecording(null)
  }, [])
  const startRecording = useCallback(async () => {
    const call = currentRef.current
    if (!call || call.phase !== 'active' || call.ending || call.cancelled ||
        call.media.closed || recordingRef.current || recordingRequestRef.current) return
    const request = {}
    recordingRequestRef.current = request
    setRecordingBusy(true)
    try {
      let owned
      owned = await requestLocalRecording(call, {
        isCurrent: expected => currentRef.current === expected && !recordingRef.current,
        confirm: async () => await dialogs.confirm(t('Record both sides on this browser only? Confirm that everyone has given the required consent. The microphone is excluded while muted. Nothing is uploaded. Save explicitly before leaving; unsaved audio is discarded on logout or page close. Limit: 30 minutes / 32 MiB.')),
        onChange: value => {
          if (owned && recordingRef.current === owned) setRecording(value)
        },
      })
      if (!owned) return
      recordingRef.current = owned
      setRecording(owned.snapshot())
    } catch (error) { showToastRef.current?.(error.message) }
    finally {
      if (recordingRequestRef.current === request) {
        recordingRequestRef.current = null
        setRecordingBusy(false)
      }
    }
  }, [t])
  const stopRecording = useCallback(() => recordingRef.current?.stop(), [])
  const saveRecording = useCallback(() => {
    try { recordingRef.current?.save() } catch (error) { showToastRef.current?.(error.message) }
  }, [])
  const discardRecording = useCallback(async () => {
    const owned = recordingRef.current
    if (!owned) return
    const consent = await dialogs.confirm(t('Discard this local recording? Unsaved audio cannot be recovered.'))
    if (consent && recordingRef.current === owned) discardRecordingNow()
  }, [discardRecordingNow, t])
  const mediaProbeRef = useRef(null)
  const cancelMediaTest = useCallback(() => {
    const probe = mediaProbeRef.current
    if (!probe) return
    probe.cancelled = true
    probe.media.close()
  }, [])
  const [statuses, setStatuses] = useState({})
  const [cellularIncoming, setCellularIncoming] = useState([])
  const [history, setHistory] = useState([])
  const [historyLoading, setHistoryLoading] = useState(false)
	const instancesRef = useRef(instances)
	instancesRef.current = instances
	const statusInFlight = useRef(false)
	const historyInFlight = useRef(new Map())
	const historyScope = useRef(null)
	const historyRequest = useRef(0)
  const showToastRef = useRef(showToast)
  showToastRef.current = showToast

  const update = useCallback((call, patch) => {
    if (currentRef.current !== call) return
    Object.assign(call, patch)
    setCurrent({ ...call })
    observeTestCall(call,call.phase,['start_unknown','media_failed'].includes(call.phase)?call.message:'')
  }, [])

  const releaseMedia = useCallback(async call => {
    if (!call) return
    call.cancelled = true
    call.media?.close()
    if (call.mode === 'hosted') {
      if (call.admission_id && !call.mediaReleased && !call.admissionAccepted) {
        if (!call.mediaRelease) call.mediaRelease = api.releaseCallAdmission(call.admission_id)
          .then(() => { call.mediaReleased = true }).catch(() => {}).finally(() => { call.mediaRelease = null })
        await call.mediaRelease
      }
      return
    }
    if (call.lease?.session_id && !call.mediaReleased) {
      if (!call.mediaRelease) call.mediaRelease = api.releaseCallMediaLease(call.mode, call.lease.session_id)
        .then(() => {call.mediaReleased = true}).catch(() => {}).finally(() => {call.mediaRelease = null})
      await call.mediaRelease
    }
  }, [])

  const retire = useCallback(async call => {
    if (!call) return
    await releaseMedia(call)
    if (currentRef.current === call) {
      currentRef.current = null
      setCurrent(null)
    }
    observeTestCall(call,'ended',call.testFailure || '')
  }, [releaseMedia])

  const loadHistory = useCallback(async () => {
	const scope = historyScope.current
	if (!scope) { setHistory([]); setHistoryLoading(false); return }
	const key = JSON.stringify(scope)
	let pending = historyInFlight.current.get(key)
	if (!pending) { pending = api.callHistoryV1(scope.lineID, scope.transport); historyInFlight.current.set(key, pending) }
	const request = ++historyRequest.current
    try { const result = await pending; if (request === historyRequest.current) setHistory(previous => JSON.stringify(previous) === JSON.stringify(result.calls || []) ? previous : result.calls || []) }
    catch (error) { if (request === historyRequest.current) showToastRef.current?.(error.message) }
    finally { historyInFlight.current.delete(key); if (request === historyRequest.current) setHistoryLoading(false) }
  }, [])
	const selectHistoryScope = useCallback((lineID, transport) => {
		const next = lineID === null ? null : { lineID: lineID || '', transport: transport || '' }
		if (JSON.stringify(next) === JSON.stringify(historyScope.current)) return
		historyScope.current = next
		historyRequest.current++
		setHistory([])
		setHistoryLoading(!!next)
		void loadHistory()
	}, [loadHistory])

  const refreshStatuses = useCallback(async () => {
    if (!enabled || statusInFlight.current) return
	statusInFlight.current = true
    const lines = owner
      ? (instancesRef.current || []).filter(line => !isHostedLine(line))
      : (instancesRef.current || []).filter(line => !isHostedLine(line) && resolveLineCapabilities(line, effectiveAuth).receive_incoming_ring)
    const requestedCall = currentRef.current
    const requestedPhase = requestedCall?.phase
    try {
    const values = await Promise.all(lines.flatMap(line => ['vowifi', 'cellular'].map(async mode => {
      try { return [`${mode}:${line.id}`, { status: await api.callTransportStatus(line.id, mode) }] }
      catch (error) { return [`${mode}:${line.id}`, { error }] }
    })))
    const next = Object.fromEntries(values)
    setStatuses(next)
    const call = currentRef.current
    if (call !== requestedCall || call?.phase !== requestedPhase) return
    if (!call) return
    if (call.mode === 'hosted' && call.admission_id) {
      try {
        const snap = await api.getCallAdmission(call.admission_id)
        if (currentRef.current !== call) return
        if (call.phase === 'start_unknown' && snap?.state === 'active') {
          call.admissionAccepted = true
          call.media?.markActive()
          update(call, { phase: 'active', message: 'The hosted call is confirmed active' })
        } else if (['active', 'media_failed', 'ending'].includes(call.phase) && ['ended', 'failed', 'expired'].includes(snap?.state)) {
          showToastRef.current?.('The backend confirmed the hosted call ended')
          await retire(call)
          await loadHistory()
        }
      } catch (error) {
        if (terminalMissing(error) && ['active', 'media_failed', 'ending'].includes(call.phase) && currentRef.current === call) {
          showToastRef.current?.('The backend confirmed the hosted call ended')
          await retire(call)
          await loadHistory()
        }
      }
      return
    }
    if (!call.lease?.session_id) return
    const entry = next[`${call.mode}:${call.line_id}`]
    if (!entry?.status) return
    if (call.direction === 'incoming' && call.cancelled) {
      const observed = presentStatus(entry.status,call) || (call.mode === 'vowifi'
        && entry.status.pending_incoming_call?.call_id === call.call_id)
      if (!call.startPending && !call.endPending && !observed) {
        const history = await api.callHistoryV1(call.line_id,call.mode).catch(() => null)
        // Match Android recovery: a loser's failed history row or an empty live
        // snapshot is not evidence that the shared incoming call has ended.
        const terminal = history?.calls?.some(row => row.call_id === call.call_id
          && String(row.line_id) === call.line_id && row.transport === call.mode
          && row.ended_at && row.status !== 'failed')
        if (terminal && currentRef.current === call && !call.startPending && !call.endPending) await retire(call)
      }
      return
    }
    if (call.phase === 'start_unknown' && activeStatus(entry.status, call)) {
      call.media?.markActive()
      update(call, { phase: 'active', message: 'The same call is confirmed active' })
    } else if (['active', 'media_failed', 'ending'].includes(call.phase) && presentStatus(entry.status, call) === false) {
      showToastRef.current?.('The backend confirmed the call ended')
      await retire(call)
      await loadHistory()
    }
    } finally { statusInFlight.current = false }
  }, [effectiveAuth, enabled, loadHistory, owner, retire, update])

  useEffect(() => {
    if (!enabled) return undefined
    void refreshStatuses(); void loadHistory()
    const timer = setInterval(refreshStatuses, 5000)
    return () => clearInterval(timer)
  }, [enabled, refreshStatuses, loadHistory])

  useEffect(() => subscribe?.(message => {
    if (message.type !== 'go.snapshot') return
    setCellularIncoming((message.raw?.cellular_calls || []).filter(call => call.state === 'ringing_in'))
    if (Array.isArray(message.raw?.voice_routes)) setVoiceRoutes(message.raw.voice_routes)
    if (Array.isArray(message.raw?.hosted_calls)) {
      setHostedIncoming(message.raw.hosted_calls.filter(call => call.state === 'ringing_in' && call.answered_elsewhere !== true))
    }
    void refreshStatuses()
  }), [subscribe, refreshStatuses])

  useEffect(() => {
    const stopEvidence = () => { currentRef.current?.media?.close(); cancelMediaTest(); discardRecordingNow() }
    window.addEventListener('pagehide', stopEvidence)
    return () => { window.removeEventListener('pagehide', stopEvidence); stopEvidence() }
  }, [cancelMediaTest, discardRecordingNow])

  useEffect(() => {
    if (enabled) return
    currentRef.current?.media?.close()
    cancelMediaTest()
    discardRecordingNow()
  }, [enabled, cancelMediaTest, discardRecordingNow])

  const mediaEvent = useCallback((call, type, detail) => {
    if (currentRef.current !== call) return
    if (type === 'reconnecting') update(call, { message: detail, media_state: 'reconnecting' })
    else if (type === 'reconnected') update(call, { message: 'Media reconnected', media_state: 'ready' })
    else if (type === 'ended') {
      update(call, { message: detail || 'Call ended', phase: 'ended' })
      void retire(call).then(loadHistory)
    } else if (type === 'failed' && call.phase === 'active') {
      call.media.close()
      update(call, { phase: 'media_failed', media_state: 'failed',
        message: `${detail}. The 10-second exact call guard will terminate this call.` })
    }
  }, [loadHistory, retire, update])

  const endOwnedCall = useCallback(async call => {
    if (call.endPending) return
    call.endPending = true
    if (!call.end_operation_id) call.end_operation_id = operationID('react-call-end')
    try {
      if (call.mode === 'hosted') {
        const result = await api.callAdmissionAction(call.admission_id, {
          action: 'hangup',
          operation_id: call.end_operation_id,
          owner_lease_id: call.owner_lease_id,
          reason_code: 'user_hangup',
        })
        const terminal = result?.state === 'ended' || result?.code === 'hung_up' || result?.code === 'media_released'
        if (!terminal) throw new Error('Hosted hangup response does not confirm the original call ended')
        await retire(call)
        return
      }
      const result = await api.hangupCallV1(call)
      const terminal = call.mode === 'cellular'
        ? result.session_id === call.lease.session_id && result.terminal_confirmed === true
        : result.call_id === call.call_id && result.operation_id === call.end_operation_id && result.accepted === true && result.code === 'ended'
      if (!terminal) throw new Error('Hangup response does not confirm the original call ended')
      await retire(call)
    } catch (error) {
      if (terminalMissing(error)) await retire(call)
      else {
        call.ending = false
        update(call, {phase:'ending', message:`${error.message}. Hangup is unconfirmed; the exact call guard remains active.`})
        showToastRef.current?.(error.message)
      }
    } finally { call.endPending = false; void refreshStatuses(); void loadHistory() }
  }, [loadHistory, refreshStatuses, retire, update])

  const submitStart = useCallback(async call => {
    if (currentRef.current !== call || call.cancelled || !['ready', 'start_unknown'].includes(call.phase)) return
    if (call.direction === 'incoming' && call.submitted) return
    update(call, { phase: 'signalling', message: 'Bidirectional audio passed; submitting the carrier call' })
    call.submitted = true
    call.startPending = true
    try {
      if (call.mode === 'hosted') {
        const result = await api.commitCallAdmission(call.admission_id, {
          action: call.direction === 'incoming' ? 'answer' : 'dial',
          operation_id: call.start_operation_id,
          owner_lease_id: call.owner_lease_id,
          ...(call.direction === 'incoming'
            ? { incoming_event_id: call.incoming?.incoming_event_id || call.call_id }
            : { callee: call.callee }),
          media_buffer_ms: call.buffer_ms,
        })
        if (result?.state === 'uncertain') {
          update(call, {
            phase: 'start_unknown',
            message: result.reason || 'Hosted call dispatch outcome is uncertain; do not redial automatically.',
          })
          return
        }
        const accepted = result?.state === 'active' && result?.admission_id === call.admission_id
        if (!accepted) throw new Error('Hosted call admission response identity unavailable')
        call.admissionAccepted = true
        if (currentRef.current !== call || call.cancelled || call.ending) {
          await endOwnedCall(call)
          return
        }
        call.media.markActive()
        update(call, { phase: 'active', media_state: 'ready', message: result.code || 'Call active', started_at: Date.now() })
        void refreshStatuses(); void loadHistory()
        return
      }
      const result = await api.startCallV1(call, call.direction === 'incoming')
      // Incoming VoWiFi IDs are shared by all clients, unlike this frozen media lease.
      // Match the original answer receipt, as Android RemoteCall already does.
      const accepted = call.mode === 'vowifi'
        ? result.accepted === true && result.code === 'active' && result.call_id === call.call_id && result.operation_id === call.start_operation_id
        : result.session_id === call.lease.session_id && (call.direction === 'incoming'
          ? result.code === 'cellular_incoming_answered' && result.incoming_event_id === call.incoming.incoming_event_id
          : result.code === 'cellular_call_started' && result.call_id === call.call_id)
      if (!accepted) throw new Error('Call admission response identity unavailable')
      call.admissionAccepted = true
      if (currentRef.current !== call || call.cancelled || call.ending) {
        await endOwnedCall(call)
        return
      }
      call.media.markActive()
      update(call, { phase: 'active', media_state: 'ready', message: result.code || 'Call active', started_at: Date.now() })
      void refreshStatuses(); void loadHistory()
    } catch (error) {
      if (currentRef.current !== call) return
      if (ambiguousStart(error)) {
        update(call, { phase: 'start_unknown', message: call.direction === 'incoming'
          ? `${error.message}. Answer ownership is unknown; do not answer again. Cancel releases only this browser's media.`
          : call.mode === 'cellular' || call.mode === 'hosted'
          ? `${error.message}. The call will not be submitted again; hang up or wait for the safety guard.`
          : `${error.message}. Retry will reuse the same call identity.` })
      } else {
        const formatted = formatStructuredPolicyError(error, t)
        call.testFailure=formatted
        showToastRef.current?.(`Call failed: ${formatted}`)
        await retire(call)
        void refreshStatuses(); void loadHistory()
      }
    } finally { call.startPending = false; void refreshStatuses() }
  }, [endOwnedCall, loadHistory, refreshStatuses, retire, t, update])

  const begin = useCallback(async ({ line, mode, callee, bufferMS, incoming, testObserver }) => {
    if (currentRef.current || mediaProbeRef.current) throw new Error('another call or media test is already owned by this browser')
    const caps = resolveLineCapabilities(line, effectiveAuth)
    if (!owner && !incoming && !caps.dial_outbound) {
      throw Object.assign(new Error(t('Outbound calling is not granted for this line.')), { code: 'grant_revoked', not_dispatched: true })
    }
    if (!owner && incoming && !caps.answer_incoming) {
      throw Object.assign(new Error(t('Answering incoming calls is not granted for this line.')), { code: 'grant_revoked', not_dispatched: true })
    }
    const effectiveMode = isHostedLine(line) || mode === 'hosted' ? 'hosted' : mode
    const relayOnly = !owner && caps.media_privacy_policy !== 'direct_allowed'
    const preferredTransports = relayOnly ? ['webrtc_turn', 'core_wss'] : ['webrtc_direct', 'webrtc_turn', 'core_wss']
    const value = incoming ? (effectiveMode === 'cellular' ? incoming.number : incoming.caller) : normalizeDialTarget(callee)
    const call = {
      mode: effectiveMode, line_id: String(line.id), expected_card_id: String(line.iccid || line.card_id || ''),
      expected_execution_revision: Number(incoming?.execution_revision || line.execution_revision || 0) || 0,
      provider_kind: String(incoming?.provider_kind || line.provider_kind || ''),
      callee: value || 'Incoming call', buffer_ms: Number(bufferMS),
      call_id: selectCallID(effectiveMode, incoming, () => operationID('browser-call')),
      start_operation_id: operationID(incoming ? 'react-call-answer' : 'react-call-start'),
      end_operation_id: '', lease: null, admission: null, admission_id: '', owner_lease_id: '',
      phase: 'preparing', media_state: 'opening',
      message: 'Requesting microphone and bidirectional audio evidence',
      direction: incoming ? 'incoming' : 'outgoing', incoming: incoming ? {...incoming} : null,
      muted: false, cancelled: false,
      testObserver,
    }
    const media = new CallMedia(call.buffer_ms, (type, detail) => mediaEvent(call, type, detail))
    call.media = media
    currentRef.current = call
    setCurrent({ ...call })
    observeTestCall(call,'created')
    try {
      await media.openAudioFromGesture()
      if (currentRef.current !== call || call.cancelled) return null
      if (effectiveMode === 'hosted') {
        const admission = await api.createCallAdmission({
          line_id: call.line_id,
          expected_card_id: call.expected_card_id,
          ...(call.expected_execution_revision > 0 ? { expected_execution_revision: call.expected_execution_revision } : {}),
          ...(call.provider_kind ? { provider_kind: call.provider_kind } : {}),
          preferred_transports: preferredTransports,
          ...(relayOnly ? { media_privacy_policy: 'relay_only' } : {}),
          direction: incoming ? 'in' : 'out',
          ...(incoming ? { incoming_event_id: incoming.incoming_event_id, call_id: call.call_id } : { callee: call.callee, call_id: call.call_id }),
          operation_id: call.start_operation_id,
          client_instance: 'webui',
        })
        call.admission = Object.freeze(admission)
        call.admission_id = admission.admission_id
        call.owner_lease_id = admission.owner_lease_id
        call.transport_tier = admission.transport_tier || 'core_wss'
        call.media_privacy_policy = admission.media_privacy_policy || 'direct_allowed'
        call.peer_encryption_required = admission.peer_encryption_required === true
        if (admission.call_id) call.call_id = admission.call_id
        call.lease = Object.freeze({
          session_id: admission.media_session_id,
          media_session_id: admission.media_session_id,
          ws_path: admission.ws_path,
          admission_id: admission.admission_id,
          owner_lease_id: admission.owner_lease_id,
        })
        if (currentRef.current !== call || call.cancelled) {
          await api.releaseCallAdmission(admission.admission_id).catch(() => {})
          return null
        }
        if (shouldUseWebRTCForAdmission(admission)) {
          const sharedAudio = media.detachAudio()
          const rtcMedia = new WebRTCCallMedia(call.buffer_ms, (type, detail) => mediaEvent(call, type, detail))
          rtcMedia.adoptAudio(sharedAudio)
          call.media = rtcMedia
          try {
            const readyInfo = await rtcMedia.prepare(admission)
            call.transport_tier = readyInfo?.transportTier || rtcMedia.transportTier || call.transport_tier
          } catch (rtcErr) {
            if (currentRef.current !== call || call.cancelled) {
              rtcMedia.close()
              return null
            }
            const allowFallback = isFallbackToWSSAllowed({
              peerEncryptionRequired: admission.peer_encryption_required === true,
              allowedTransports: admission.allowed_transports,
            })
            if (!allowFallback) {
              rtcMedia.close()
              throw Object.assign(
                new Error(`peer_encryption_required: WebRTC preflight failed (${rtcErr?.message || 'unavailable'}) and WSS fallback is forbidden`),
                { code: 'peer_encryption_required' },
              )
            }
            // Zero-redial preflight fallback: dispose ONLY the WebRTC transport,
            // immediately re-owning the single-gesture AudioContext/mic on media
            // BEFORE calling fallback_wss so any fallback failure still closes the mic!
            const preservedAudio = rtcMedia.disposeTransportOnly()
            media.adoptAudio(preservedAudio)
            call.media = media
            const fallback = await api.callAdmissionAction(admission.admission_id, {
              action: 'fallback_wss',
              operation_id: call.start_operation_id,
              owner_lease_id: call.owner_lease_id,
              reason_code: rtcErr?.code || 'webrtc_preflight_failed',
            })
            if (fallback?.call_id && fallback.call_id !== call.call_id) {
              throw new Error('Zero-redial fallback violated call_id invariance')
            }
            call.transport_tier = fallback?.transport_tier || 'core_wss'
            call.lease = Object.freeze({
              session_id: fallback.media_session_id,
              media_session_id: fallback.media_session_id,
              ws_path: fallback.ws_path,
              admission_id: admission.admission_id,
              owner_lease_id: call.owner_lease_id,
            })
            await media.prepare(call.lease, fallback.initial_ticket)
          }
        } else {
          await media.prepare(call.lease, admission.initial_ticket)
        }
      } else {
        const leaseBody = effectiveMode === 'cellular' ? {
          line_id: call.line_id, call_id: call.call_id, expected_card_id: call.expected_card_id,
          ...(incoming ? {
            operation_id: call.start_operation_id, incoming_event_id: incoming.incoming_event_id,
            sim_session_generation: incoming.sim_session_generation,
            native_call_index: incoming.native_call_index, call_occurrence: incoming.occurrence,
          } : {}),
        } : { line_id: call.line_id, call_id: call.call_id }
        call.lease = Object.freeze(await api.createCallMediaLease(effectiveMode, leaseBody))
        if (currentRef.current !== call || call.cancelled) {
          await api.releaseCallMediaLease(effectiveMode, call.lease.session_id).catch(() => {})
          return null
        }
        await media.prepare(call.lease, call.call_id)
      }
      if (currentRef.current !== call || call.cancelled) return null
      update(call, { phase: 'ready', media_state: 'ready', message: 'Bidirectional audio evidence passed' })
      await submitStart(call)
      return call
    } catch (error) {
      if (currentRef.current !== call || call.cancelled) return null
      if (!['active', 'start_unknown'].includes(call.phase)) {
        const formatted = formatStructuredPolicyError(error, t)
        call.testFailure=formatted
        showToastRef.current?.(isDefinitiveNotDispatchedError(error)
          ? formatted
          : `Pre-call check failed: ${formatted}. No carrier call was confirmed.`)
        await retire(call)
      }
      throw error
    }
  }, [effectiveAuth, mediaEvent, owner, retire, submitStart, t, update])

  const startOutgoing = useCallback((lineID, mode, callee, bufferMS, testObserver) => {
    const route = routes.find(value => String(value.line.id) === String(lineID) &&
      (value.mode === mode || (mode === 'vowifi' && value.mode === 'hosted')))
    if (!route) return Promise.reject(new Error('the selected call route is not ready'))
    return begin({ line: route.line, mode: route.mode, callee, bufferMS, testObserver })
  }, [begin, routes])

  const answerIncoming = useCallback((lineID, mode, incoming, bufferMS) => {
    const line = (instances || []).find(value => String(value.id) === String(lineID)) || (mode === 'hosted' ? {
      id: String(lineID),
      name: String(lineID),
      iccid: String(incoming?.card_id || ''),
      card_id: String(incoming?.card_id || ''),
      execution_mode: 'agent_hosted',
      management: 'host_only',
      provider_kind: String(incoming?.provider_kind || ''),
      execution_revision: Number(incoming?.execution_revision || 0) || 0,
    } : null)
    if (!line) return Promise.reject(new Error('incoming line is no longer configured'))
    if (mode === 'cellular' && incoming.actionable !== true)
      return Promise.reject(new Error(incoming.blocked || 'incoming call is not actionable'))
    if (mode === 'hosted' && incoming.actionable !== true)
      return Promise.reject(new Error(incoming.blocked || 'incoming call is not actionable'))
    return begin({ line, mode, incoming, bufferMS })
  }, [begin, instances])

  const rejectIncoming = useCallback(async (lineID, mode, incoming) => {
    const line = (instances || []).find(value => String(value.id) === String(lineID)) || null
    if (!owner && !resolveLineCapabilities(line, effectiveAuth).answer_incoming) {
      throw Object.assign(new Error(t('Declining incoming calls is not granted for this line.')), { code: 'grant_revoked', not_dispatched: true })
    }
    try {
      if (mode === 'hosted') {
        const adm = await api.createCallAdmission({
          line_id: String(lineID),
          expected_card_id: String(incoming?.card_id || ''),
          ...(Number(incoming?.execution_revision || 0) > 0 ? { expected_execution_revision: Number(incoming.execution_revision) } : {}),
          direction: 'in',
          incoming_event_id: incoming.incoming_event_id,
          call_id: incoming.call_id,
          operation_id: operationID('react-hosted-reject-prep'),
          client_instance: 'webui',
        })
        try {
          const result = await api.callAdmissionAction(adm.admission_id, {
            action: 'reject',
            operation_id: operationID('react-hosted-reject'),
            owner_lease_id: adm.owner_lease_id,
            incoming_event_id: incoming.incoming_event_id,
            reason_code: 'user_rejected',
          })
          showToastRef.current?.(result?.code || 'Incoming hosted call rejected')
        } catch (err) {
          await api.releaseCallAdmission(adm.admission_id).catch(() => {})
          throw err
        }
        return
      }
      const result = await api.rejectIncomingCallV1(lineID, mode, incoming)
      showToastRef.current?.(result.code || 'Incoming call rejected')
    } catch (error) {
      showToastRef.current?.(mode === 'cellular'
        ? `${error.message}. MDD will not blindly repeat CHUP; wait for the authoritative Agent snapshot.`
        : error.message)
      throw error
    } finally { void refreshStatuses(); void loadHistory() }
  }, [effectiveAuth, instances, loadHistory, owner, refreshStatuses, t])

  const hangup = useCallback(async () => {
    const call = currentRef.current
    if (!call || call.ending) return
    call.ending = true
    call.cancelled = true
    call.media?.close()
    if (!call.end_operation_id) call.end_operation_id = operationID('react-call-end')
    update(call, { phase: 'ending', message: 'Sending the exact hangup; media evidence has stopped' })
    if ((!call.lease?.session_id && !call.admission_id) || !call.submitted) { await retire(call); return }
    if (!shouldSendCarrierHangupOnWebClose(call)) {
      // Unconfirmed or losing incoming claimant: release ONLY local admission/media,
      // NEVER send carrier hangup against another winner's shared call!
      update(call, {phase:'start_unknown', message:'Answer ownership is unknown. Media is released; the original request remains until its end is confirmed.'})
      await releaseMedia(call)
      call.ending = false
      void refreshStatuses()
      return
    }
    await endOwnedCall(call)
  }, [endOwnedCall, refreshStatuses, releaseMedia, retire, update])

  const runStabilityTest = useCallback((lineID,number,activeSeconds=50) => {
    const key=String(lineID || '')
    const route=routes.find(item=>item.mode==='vowifi' && String(item.line.id)===key)
    if(!route)return Promise.reject(new Error('VoWiFi calling is unavailable for this line'))
    const cardID=String(route.line.iccid || route.line.card_id || '')
    return runCallStabilityTest({activeSeconds,
      start:observe=>startOutgoing(key,'vowifi',number,getCallAudioBufferMS(),observe),
      hangup:callID=>currentRef.current?.call_id===callID ? hangup() : Promise.resolve(),
      verifyTerminal:async callID=>{
        const selected=instancesRef.current?.find(line=>String(line.id)===key)
        if(!cardID || String(selected?.iccid || selected?.card_id || '')!==cardID)throw new Error('Stability-test SIM identity changed')
        const status=await api.callTransportStatus(key,'vowifi')
        if(String(status.line_id)!==key || status.active_call || status.pending_incoming_call)throw new Error('Call termination was not verified: the line is not idle')
        const history=await api.callHistoryV1(key,'vowifi')
        const record=(history.calls || []).find(item=>item.call_id===callID && String(item.line_id)===key && item.transport==='vowifi')
        if(!record?.ended_at)throw new Error('Exact call termination is missing from durable history')
        // Verification wait time is not active call duration.
        const end=Date.parse(record.ended_at),answer=record.answered_at?Date.parse(record.answered_at):end
        if(!Number.isFinite(end)||!Number.isFinite(answer)||end<answer)throw new Error('Call duration was not confirmed')
        return {active_seconds:(end-answer)/1000,facts:await api.lineFacts(key)}
      },
    })
  },[routes,startOutgoing,hangup])

  const retryStart = useCallback(() => {
    const call = currentRef.current
    if (call?.phase !== 'start_unknown' || call.mode === 'cellular' || call.mode === 'hosted' || call.direction === 'incoming') return Promise.resolve()
    return submitStart(call)
  }, [submitStart])

  const sendDTMF = useCallback(signal => {
    const call = currentRef.current
    if (!call || call.phase !== 'active' || !/^[0-9*#]$/.test(signal)) return Promise.resolve()
    if (call.mode === 'hosted') {
      return api.callAdmissionAction(call.admission_id, {
        action: 'dtmf',
        operation_id: operationID('react-hosted-dtmf'),
        owner_lease_id: call.owner_lease_id,
        dtmf_signal: signal,
        dtmf_duration_ms: 160,
      })
    }
    return api.callDTMFV1(call, signal)
  }, [])

  const toggleMute = useCallback(() => {
    const call = currentRef.current
    if (!call || call.phase !== 'active') return
    call.muted = !call.muted
    call.media?.setMuted(call.muted)
    update(call, { muted: call.muted })
  }, [update])

  const deleteHistory = useCallback(async ids => {
    await api.deleteCallHistoryV1(ids)
    await loadHistory()
  }, [loadHistory])

  const incoming = useMemo(() => mergeIncomingCalls({
    instances,
    statuses,
    cellularIncoming,
    hostedIncoming,
    authState: effectiveAuth,
  }), [instances, statuses, cellularIncoming, hostedIncoming, effectiveAuth])

  const line = useCallback(id => {
    const instance = (instances || []).find(value => String(value.id) === String(id))
    const call = current && String(current.line_id) === String(id) ? current : null
    const ready = isHostedLine(instance)
      ? (instance?.voice_ready === true && instance?.quarantined !== true)
      : (instance?.operations?.vowifi_call?.ready === true)
    return {
      reg: ready ? 'native' : 'unavailable',
      prov: { browser_media: {
        outbound: ready,
        inbound: ready,
      } }, call,
    }
  }, [instances, current])

  const verifyMedia = useCallback(async lineID => {
    if (currentRef.current || mediaProbeRef.current) throw new Error('a call or media test is already active')
    const lineValue = (instances || []).find(value => String(value.id) === String(lineID))
    if (!lineValue) throw new Error('line not found')
    const callID = operationID('react-media-canary')
    const media = new CallMedia(500)
    const hosted = isHostedLine(lineValue)
    let lease
    let admission
    const probe = {media,cancelled:false}
    mediaProbeRef.current = probe
    try {
      await media.openAudioFromGesture()
      if (probe.cancelled) return {cancelled:true}
      if (hosted) {
        admission = await api.createCallAdmission({
          line_id: String(lineID),
          expected_card_id: String(lineValue.iccid || lineValue.card_id || ''),
          ...(Number(lineValue.execution_revision || 0) > 0 ? { expected_execution_revision: Number(lineValue.execution_revision) } : {}),
          direction: 'out',
          callee: '+10000000000',
          call_id: callID,
          operation_id: operationID('react-hosted-canary'),
          client_instance: 'webui',
        })
        if (probe.cancelled) return {cancelled:true}
        lease = { session_id: admission.media_session_id, media_session_id: admission.media_session_id, ws_path: admission.ws_path }
        await media.prepare(lease, admission.initial_ticket)
      } else {
        lease = await api.createCallMediaLease('vowifi', { line_id: lineID, call_id: callID })
        if (probe.cancelled) return {cancelled:true}
        await media.prepare(lease, callID)
      }
      return {cancelled:false}
    } catch (error) {
      if (probe.cancelled) return {cancelled:true}
      throw error
    } finally {
      media.close()
      try {
        if (hosted && admission?.admission_id) await api.releaseCallAdmission(admission.admission_id)
        else if (!hosted && lease?.session_id) await api.releaseCallMediaLease('vowifi', lease.session_id)
      } finally { if(mediaProbeRef.current === probe)mediaProbeRef.current = null }
    }
  }, [instances])

  return {
    routes, voiceRoutes, current, incoming, statuses, history, historyLoading, selectHistoryScope,
    recording, recordingBusy, startRecording, stopRecording, saveRecording, discardRecording,
    canRecord: recordingSupported() && current?.phase === 'active' && current?.media?.started && !current?.media?.closed,
    refresh: refreshStatuses, loadHistory, startOutgoing, answerIncoming, rejectIncoming,
    hangup, retryStart, sendDTMF, toggleMute, deleteHistory, line, lines: {}, verifyMedia, cancelMediaTest, runStabilityTest,
  }
}

export function GlobalGoCallOverlay({ coordinator, translate }) {
  const { t: defaultTranslate } = useI18n()
  const t = translate || defaultTranslate
  const call = coordinator?.current
  const incoming = coordinator?.incoming?.[0]
  const [, tick] = useState(0)
  useEffect(() => {
    if (!call?.started_at) return undefined
    const timer = setInterval(() => tick(value => value + 1), 1000)
    return () => clearInterval(timer)
  }, [call?.started_at])
  const recordingControls = <LocalRecordingControls coordinator={coordinator} t={t} />
  if (!call && !incoming) return coordinator?.recording ? <div className="u-global-call">{recordingControls}</div> : null
  if (!call && incoming) {
    const modeLabel = incoming.mode === 'hosted'
      ? `Hosted · ${hostedLineLabel(incoming.line)}`
      : incoming.mode
    const answerDisabled = incoming.canAnswer === false || ((incoming.mode === 'cellular' || incoming.mode === 'hosted') && incoming.call.actionable !== true)
    const rejectDisabled = incoming.canReject === false
    return <div className="u-global-call"><div><b>{t('Incoming call')}</b><span>{incoming.call.number || incoming.call.caller || t('Unknown')}</span><small>{incoming.line.name || incoming.line.id} · {modeLabel}{incoming.canAnswer === false ? ` · ${t('Ring alert only')}` : ''}</small></div><div className="u-inline"><button className="btn btn-primary" disabled={answerDisabled} title={incoming.canAnswer === false ? t('Answering incoming calls is not granted for this line.') : ''} onClick={() => coordinator.answerIncoming(incoming.line.id, incoming.mode, incoming.call, getCallAudioBufferMS()).catch(() => {})}>{t('Answer')}</button><button className="btn btn-danger" disabled={rejectDisabled} title={rejectDisabled ? t('Declining incoming calls is not granted for this line.') : ''} onClick={() => coordinator.rejectIncoming(incoming.line.id, incoming.mode, incoming.call).catch(() => {})}>{t('Reject')}</button>{recordingControls}</div></div>
  }
  const seconds = call.started_at ? Math.max(0, Math.floor((Date.now() - call.started_at) / 1000)) : 0
  return <div className="u-global-call"><div><b>{call.callee}</b><span>{call.mode} · {call.phase} · {Math.floor(seconds / 60)}:{String(seconds % 60).padStart(2, '0')}</span><small>{call.message}</small></div><div className="u-inline">{call.phase === 'active' && <button className="btn btn-ghost" onClick={coordinator.toggleMute}>{t(call.muted ? 'Unmute' : 'Mute')}</button>}{call.cancelled && <button className="btn btn-ghost" onClick={coordinator.refresh}>{t('Refresh')}</button>}<button className="btn btn-danger" onClick={coordinator.hangup}>{t('Hang up')}</button>{recordingControls}</div></div>
}


export function LocalRecordingControls({ coordinator, t }) {
  const recording = coordinator?.recording
  if (!recording) return coordinator?.canRecord ? <button className="btn btn-ghost" disabled={coordinator.recordingBusy} onClick={coordinator.startRecording}>{t('Record locally')}</button> : null
  return <div className="u-local-recording" role="region" aria-label={t('Local recording')}>
    <span role="status">{t(recording.state === 'recording' ? 'Recording locally' : recording.state === 'finalizing' ? 'Finalizing recording' : recording.state === 'ready' ? 'Local recording ready' : 'Recording failed')} · {Math.floor(recording.durationMS / 1000)}s</span>
    {recording.reason && recording.reason !== 'manual' && <small>{t(`recording.${recording.reason}`)}</small>}
    {recording.state === 'recording' && <button className="btn btn-ghost" onClick={coordinator.stopRecording}>{t('Stop recording')}</button>}
    {recording.state === 'ready' && <button className="btn btn-primary" onClick={coordinator.saveRecording}>{t('Save recording')}</button>}
    <button className="btn btn-ghost" onClick={coordinator.discardRecording}>{t('Discard recording')}</button>
    <small>{t('Browser memory only; save before logout or closing this page.')}</small>
  </div>
}
