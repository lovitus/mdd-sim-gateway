// Secure loopback bridge client for Windows Desktop WebView2 shell.
// Enforces zero background polling timers: uses one AbortController-scoped
// EventSource plus explicit CSRF-protected REST calls, and tears down cleanly
// on pagehide or React unmount.
import { formatStructuredPolicyError, isMemberRole, resolveLineCapabilities } from '../accessControl.js'

export function formatDesktopPolicyError(err, t = value => value) {
  if (!err) return ''
  const code = String(err.code || err.data?.code || '').trim().toLowerCase()
  if (['destination_rejected', 'quota_exceeded', 'grant_revoked', 'media_privacy_policy_required', 'owner_required'].includes(code)) {
    return formatStructuredPolicyError(err, t)
  }
  return String(err.message || err.data?.detail || code || '请求失败')
}

export const DESKTOP_ROUTES = [
  'overview',
  'calls',
  'messages',
  'readers',
  'proxypool',
  'esim',
  'fleet',
  'system',
]

export function parseDesktopRoute(hashValue = '') {
  const clean = String(hashValue || '').replace(/^#/, '').trim().toLowerCase()
  return DESKTOP_ROUTES.includes(clean) ? clean : 'overview'
}

export function extractVerificationCode(body) {
  const text = String(body || '')
  if (!text) return ''
  // Match explicit OTP/verification contexts first (Chinese & English).
  const contextual = text.match(
    /(?:验证码|校验码|动态码|安全码|口令|code|otp|pin|passcode|verification)[^0-9]{0,16}(\d{4,8})\b/i,
  )
  if (contextual?.[1]) return contextual[1]
  const reversed = text.match(
    /\b(\d{4,8})\b[^0-9]{0,16}(?:is your|为您的|验证码|校验码|动态码|code|otp)/i,
  )
  if (reversed?.[1]) return reversed[1]
  return ''
}

// Resolves the appropriate call transport ('vowifi' | 'cellular') for the
// selected desktop softphone line. Automatically aligns single-transport Core
// lines (such as a 4G-only EC20 cellular modem) instead of leaving stale mode
// selections that would trigger wrong-transport dial attempts.
export function resolveDesktopCallMode(selectedLine, currentMode = 'vowifi') {
  const normalized = currentMode === 'cellular' ? 'cellular' : 'vowifi'
  if (!selectedLine || selectedLine.source === 'local') {
    return 'vowifi'
  }
  const hasVoWiFi = Boolean(selectedLine.vowifi_ready)
  const hasCellular = Boolean(selectedLine.cellular_call)
  if (hasCellular && !hasVoWiFi) {
    return 'cellular'
  }
  if (hasVoWiFi && !hasCellular) {
    return 'vowifi'
  }
  return normalized
}

// Finds the exact softphone line for a call-history backfill button without
// crossing the Core vs local namespace boundary (since Core line IDs may share
// a "local:" prefix with local VoWiFi lines).
export function findDesktopCallBackfillLine(historyItem, lines = []) {
  if (!historyItem || !historyItem.line_id || !Array.isArray(lines)) {
    return null
  }
  const targetID = String(historyItem.line_id)
  const source = String(historyItem.source || '').trim().toLowerCase()
  if (source === 'core' || source === 'local') {
    return lines.find(l => l && l.source === source && String(l.line_id) === targetID) || null
  }
  const matches = lines.filter(l => l && String(l.line_id) === targetID)
  return matches.length === 1 ? matches[0] : null
}

export function isDesktopHostOnlyLine(line) {
  if (!line || typeof line !== 'object') return false
  const management = String(line.management || '').trim().toLowerCase()
  const executionMode = String(line.execution_mode || '').trim().toLowerCase()
  return management === 'host_only' || executionMode === 'agent_hosted'
}

export function desktopHostedBadge(line) {
  if (!isDesktopHostOnlyLine(line)) return ''
  const host = String(line.host_label || line.host_agent_id || 'Agent').trim()
  return `Hosted · ${host || 'Agent'}`
}

// Stable identity key for desktop SMS line selection. Local lines bind to the
// exact (line_id, card_id, session_generation) tuple so a same-reader SIM swap
// never lets an open compose draft silently adopt the replacement SIM.
// Hosted lines bind to execution_mode + host_agent_id + execution_revision so
// an open compose draft cannot silently cross execution owners.
export function desktopLineSelectionKey(line) {
  if (!line) return ''
  const src = String(line.source || 'core')
  const lineID = String(line.line_id || '')
  const cardID = String(line.card_id || '')
  if (src === 'local') {
    const sessGen = String(line.session_generation || '')
    return `local:${lineID}:${cardID}:${sessGen}`
  }
  if (isDesktopHostOnlyLine(line)) {
    const hostID = String(line.host_agent_id || '')
    const execRev = String(line.execution_revision || '')
    return `${src}:${lineID}:${cardID}:agent_hosted:${hostID}:${execRev}`
  }
  return `${src}:${lineID}:${cardID}`
}

// Evaluates whether sending an SMS is permitted for the active compose draft or
// selected conversation thread. Rejects stale/disabled local sessions, changed
// SIM identities on an open compose draft, missing/offline/conflicting Core or
// hosted lines, and legacy local threads lacking an explicit original ICCID binding.
export function evaluateDesktopSmsSendGuard({ composeNew, composeLineKey, activeConvo, lines = [], coreRole = '' } = {}) {
  const list = Array.isArray(lines) ? lines : []
  const memberRole = isMemberRole(coreRole)
  if (composeNew) {
    if (!composeLineKey) {
      return { blocked: true, reason: '请先选择发送线路', line: null }
    }
    const picked = list.find(l => desktopLineSelectionKey(l) === composeLineKey) || null
    if (!picked) {
      if (String(composeLineKey).startsWith('local:')) {
        return {
          blocked: true,
          reason: '当前草稿原绑定的本机 SIM 卡或会话代次已变更/下线，已禁止静默改用替换 SIM 发送；请重新明确选择发送线路',
          line: null,
        }
      }
      return { blocked: true, reason: '原选定的发送线路当前不可用或归属已变化，请重新选择发送线路', line: null }
    }
    if (picked.source === 'local') {
      if (picked.enabled === false) {
        return {
          blocked: true,
          reason: '该本机 SIM 会话已失效（读卡器已换卡或切换模式），已禁止发送短信；现有通话挂断或租约核销请前往「通话」页',
          line: picked,
        }
      }
      if (!picked.vowifi_sms) {
        return { blocked: true, reason: '所选本机 VoWiFi 线路短信尚未就绪，暂不可发送短信', line: picked }
      }
      return { blocked: false, reason: '', line: picked }
    }
    if (memberRole && !resolveLineCapabilities(picked, coreRole).send_sms) {
      return { blocked: true, reason: '当前账户未被授予在此线路发送短信的权限', line: picked }
    }
    if (picked.enabled === false) {
      return { blocked: true, reason: '所选线路已停用，暂不可发送短信', line: picked }
    }
    const presence = String(picked.presence_state || '').trim().toLowerCase()
    if (isDesktopHostOnlyLine(picked)) {
      if (presence === 'conflict') {
        return { blocked: true, reason: '该托管线路存在重复卡冲突，已禁止发送短信', line: picked }
      }
      if (presence === 'offline') {
        return { blocked: true, reason: '该托管线路所属宿主机当前离线，暂不可发送短信', line: picked }
      }
      if (!picked.sms_ready && !picked.vowifi_sms) {
        return {
          blocked: true,
          reason: picked.blocking_reason
            ? `该托管线路短信暂不可用（${picked.blocking_reason}）`
            : '该托管线路短信尚未就绪，暂不可发送短信',
          line: picked,
        }
      }
      return { blocked: false, reason: '', line: picked }
    }
    if (presence === 'offline') {
      return { blocked: true, reason: '所选 Core 线路当前离线，暂不可发送短信', line: picked }
    }
    if (!picked.vowifi_sms && !picked.cellular_sms) {
      return { blocked: true, reason: '所选 Core 线路短信通道尚未就绪，暂不可发送短信', line: picked }
    }
    return { blocked: false, reason: '', line: picked }
  }

  if (!activeConvo) {
    return { blocked: false, reason: '', line: null }
  }
  if (activeConvo.source !== 'local') {
    const coreLine = list.find(l => l.source === activeConvo.source && String(l.line_id) === String(activeConvo.line_id)) || null
    if (!coreLine) {
      return {
        blocked: true,
        reason: '原发送线路当前不可用或已离线，无法直接回复；请点击“+ 新短信”并明确选择可用线路',
        line: null,
      }
    }
    const convoCardID = String(activeConvo.card_id || '').trim()
    const lineCardID = String(coreLine.card_id || '').trim()
    if (convoCardID && convoCardID !== lineCardID) {
      return {
        blocked: true,
        reason: '该线路当前在位 SIM ICCID 与历史会话不一致，已禁止直接回复；请新建短信并明确选择当前线路',
        line: coreLine,
      }
    }
    if (coreLine.enabled === false) {
      return { blocked: true, reason: '该线路已停用，无法直接回复短信', line: coreLine }
    }
    if (memberRole && !resolveLineCapabilities(coreLine, coreRole).send_sms) {
      return { blocked: true, reason: '当前账户未被授予在此线路发送短信的权限', line: coreLine }
    }
    const presence = String(coreLine.presence_state || '').trim().toLowerCase()
    if (isDesktopHostOnlyLine(coreLine)) {
      if (presence === 'conflict') {
        return { blocked: true, reason: '该托管线路存在重复卡冲突，已禁止直接回复短信', line: coreLine }
      }
      if (presence === 'offline') {
        return { blocked: true, reason: '该托管线路所属宿主机当前离线，暂不可直接回复短信', line: coreLine }
      }
      if (!coreLine.sms_ready && !coreLine.vowifi_sms) {
        return {
          blocked: true,
          reason: coreLine.blocking_reason
            ? `该托管线路短信暂不可用（${coreLine.blocking_reason}）`
            : '该托管线路短信尚未就绪，暂不可直接回复短信',
          line: coreLine,
        }
      }
      return { blocked: false, reason: '', line: coreLine }
    }
    if (presence === 'offline') {
      return { blocked: true, reason: '该 Core 线路当前离线，暂不可直接回复短信', line: coreLine }
    }
    const transport = String(activeConvo.transport || '').trim().toLowerCase()
    if (transport === 'cellular' && !coreLine.cellular_sms) {
      return { blocked: true, reason: '该 Core 线路的 4G 蜂窝短信通道当前未就绪，暂不可直接回复', line: coreLine }
    }
    if (transport === 'vowifi' && !coreLine.vowifi_sms) {
      return { blocked: true, reason: '该 Core 线路的 VoWiFi 短信通道当前未就绪，暂不可直接回复', line: coreLine }
    }
    if (!coreLine.vowifi_sms && !coreLine.cellular_sms) {
      return { blocked: true, reason: '该 Core 线路短信通道尚未就绪，暂不可直接回复', line: coreLine }
    }
    return { blocked: false, reason: '', line: coreLine }
  }
  const convoCardID = String(activeConvo.card_id || '').trim()
  if (!convoCardID) {
    return {
      blocked: true,
      reason: '该历史本机短信会话缺少原始 SIM ICCID 绑定，为防止换卡误发已禁止直接回复；请点击“+ 新短信”并明确选择当前线路',
      line: null,
    }
  }
  const matchedLine = list.find(l => l.source === 'local' && l.line_id === activeConvo.line_id) || null
  if (!matchedLine) {
    return { blocked: true, reason: '原发送线路的本机 VoWiFi 当前未运行，已禁止直接回复', line: null }
  }
  if (matchedLine.enabled === false) {
    return {
      blocked: true,
      reason: '该会话所属本机 SIM 卡已被替换或模式已变更（旧卡会话已停用），已禁止继续发送短信；如需挂断或核销通话锁请前往「通话」页',
      line: matchedLine,
    }
  }
  if (!matchedLine.card_id || convoCardID !== String(matchedLine.card_id).trim()) {
    return {
      blocked: true,
      reason: '读卡器当前在位 SIM 卡与该历史会话不一致，已禁止直接回复；请新建短信并选择当前线路',
      line: matchedLine,
    }
  }
  if (!matchedLine.vowifi_sms) {
    return { blocked: true, reason: '该本机 VoWiFi 线路短信尚未就绪，暂不可发送短信', line: matchedLine }
  }
  return { blocked: false, reason: '', line: matchedLine }
}

export function createDesktopBridge({
  fetchImpl = (...args) => globalThis.fetch(...args),
  EventSourceImpl = globalThis.EventSource,
  onState,
  onReleased,
  onConnectionChange,
} = {}) {
  let csrfToken = ''
  let generation = 0
  let eventSource = null
  let disposed = false
  let controller = new AbortController()

  function closeStream() {
    if (eventSource) {
      try {
        eventSource.close()
      } catch {
        // ignore
      }
      eventSource = null
    }
  }

  function dispose() {
    if (disposed) return
    disposed = true
    closeStream()
    try {
      controller.abort()
    } catch {
      // ignore
    }
    onConnectionChange?.('closed')
  }

  async function request(path, { method = 'POST', body, keepalive = false } = {}) {
    if (disposed) {
      throw new Error('Desktop bridge is closed')
    }
    const headers = {}
    if (method !== 'GET' && method !== 'HEAD') {
      headers['Content-Type'] = 'application/json'
      if (csrfToken) {
        headers['X-MDD-Desktop-CSRF'] = csrfToken
      }
    }
    const resp = await fetchImpl(`/api/desktop${path}`, {
      method,
      credentials: 'same-origin',
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal: keepalive ? undefined : controller.signal,
      keepalive,
    })
    let data = null
    try {
      data = await resp.json()
    } catch {
      data = null
    }
    if (!resp.ok || (data && data.ok === false)) {
      const err = new Error(data?.detail || `HTTP ${resp.status}`)
      err.status = resp.status
      err.code = data?.code || ''
      err.data = data
      if (data && typeof data === 'object') {
        for (const field of [
          'layer', 'reason', 'dispatch_state', 'dispatched', 'retryable',
          'normalized_e164', 'dest_country', 'number_class', 'window',
          'metric', 'limit', 'used', 'reserved', 'requested', 'resets_at',
          'capability', 'line_id', 'pre_dispatch_rejected',
        ]) {
          if (data[field] !== undefined) err[field] = data[field]
        }
        if (data.dispatch_state === 'not_dispatched' || data.dispatched === false || data.pre_dispatch_rejected === true) {
          err.not_dispatched = true
        }
      }
      const formatted = formatDesktopPolicyError(err)
      if (formatted) err.message = formatted
      throw err
    }
    if (data?.state) {
      onState?.(data.state)
    }
    return data
  }

  function openEventStream() {
    if (disposed || typeof EventSourceImpl !== 'function') return
    closeStream()
    onConnectionChange?.('connecting')
    const es = new EventSourceImpl('/api/desktop/events')
    eventSource = es
    es.addEventListener('open', () => {
      if (!disposed && eventSource === es) {
        onConnectionChange?.('connected')
      }
    })
    es.addEventListener('state', ev => {
      if (disposed || eventSource !== es) return
      try {
        const parsed = JSON.parse(ev.data)
        onState?.(parsed)
      } catch {
        // ignore malformed frame
      }
    })
    es.addEventListener('released', () => {
      closeStream()
      onConnectionChange?.('released')
      onReleased?.()
    })
    es.addEventListener('error', () => {
      if (disposed || eventSource !== es) return
      onConnectionChange?.('reconnecting')
    })
  }

  async function start() {
    if (disposed) return null
    const data = await request('/bootstrap', { method: 'GET' })
    csrfToken = String(data?.csrf_token || '')
    generation = Number(data?.generation || 0)
    openEventStream()
    return data
  }

  function reportUiState({ route, busy, autoReleaseIdleMinutes } = {}) {
    if (disposed || !csrfToken) return Promise.resolve()
    const payload = {}
    if (route !== undefined) payload.route = route
    if (busy !== undefined) payload.busy = Boolean(busy)
    if (autoReleaseIdleMinutes !== undefined) {
      payload.auto_release_idle_minutes = Number(autoReleaseIdleMinutes)
    }
    return request('/ui/state', { method: 'POST', body: payload, keepalive: true }).catch(() => {})
  }

  return {
    start,
    request,
    reportUiState,
    dispose,
    closeStream,
    getCsrfToken: () => csrfToken,
    getGeneration: () => generation,
    isStreamOpen: () => eventSource !== null,
  }
}
