// Secure loopback bridge client for Windows Desktop WebView2 shell.
// Enforces zero background polling timers: uses one AbortController-scoped
// EventSource plus explicit CSRF-protected REST calls, and tears down cleanly
// on pagehide or React unmount.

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
