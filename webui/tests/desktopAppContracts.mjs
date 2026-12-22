import assert from 'node:assert/strict'
import { createDesktopBridge, extractVerificationCode, parseDesktopRoute } from '../src/mdd/desktop/desktopBridge.js'

// 1. Route sanitization
assert.equal(parseDesktopRoute('#calls'), 'calls')
assert.equal(parseDesktopRoute('proxypool'), 'proxypool')
assert.equal(parseDesktopRoute('#../evil'), 'overview')
assert.equal(parseDesktopRoute(''), 'overview')

// 2. OTP extraction
assert.equal(extractVerificationCode('【Apple】您的验证码是 849201，5分钟内有效'), '849201')
assert.equal(extractVerificationCode('Your verification code is 7319. Do not share.'), '7319')
assert.equal(extractVerificationCode('529104 is your login OTP'), '529104')
assert.equal(extractVerificationCode('Hello, call me back later at noon'), '')

// 3. Bridge CSRF injection, SSE lifecycle, and zero-leak teardown on released / dispose
const requests = []
let createdES = null
class FakeEventSource {
  constructor(url) {
    this.url = url
    this.closed = false
    this.listeners = new Map()
    createdES = this
  }
  addEventListener(name, fn) {
    if (!this.listeners.has(name)) this.listeners.set(name, [])
    this.listeners.get(name).push(fn)
  }
  emit(name, payload = {}) {
    for (const fn of this.listeners.get(name) || []) fn(payload)
  }
  close() {
    this.closed = true
  }
}

const receivedStates = []
let releasedCount = 0
const statusTrail = []

const fakeFetch = async (url, init = {}) => {
  requests.push({ url, init })
  if (url === '/api/desktop/bootstrap') {
    return {
      ok: true,
      status: 200,
      json: async () => ({
        ok: true,
        generation: 7,
        csrf_token: 'csrf-secret-hex-123',
        initial_route: 'readers',
        state: { revision: 1, gate: { state: 'ready' } },
      }),
    }
  }
  return {
    ok: true,
    status: 200,
    json: async () => ({ ok: true, state: { revision: 2, gate: { state: 'ready' } } }),
  }
}

const bridge = createDesktopBridge({
  fetchImpl: fakeFetch,
  EventSourceImpl: FakeEventSource,
  onState: st => receivedStates.push(st),
  onReleased: () => { releasedCount += 1 },
  onConnectionChange: st => statusTrail.push(st),
})

const boot = await bridge.start()
assert.equal(boot.generation, 7)
assert.equal(bridge.getCsrfToken(), 'csrf-secret-hex-123')
assert.equal(bridge.isStreamOpen(), true)
assert.equal(createdES.url, '/api/desktop/events')
assert.equal(receivedStates.length, 1)

// Mutating POST attaches exact CSRF header & same-origin credentials
await bridge.request('/ui/state', { body: { route: 'calls', busy: true } })
const postReq = requests.find(r => r.url === '/api/desktop/ui/state')
assert.ok(postReq, 'expected POST /api/desktop/ui/state')
assert.equal(postReq.init.headers['X-MDD-Desktop-CSRF'], 'csrf-secret-hex-123')
assert.equal(postReq.init.credentials, 'same-origin')

// SSE push updates state
createdES.emit('open')
createdES.emit('state', { data: JSON.stringify({ revision: 3, gate: { state: 'ready' } }) })
assert.equal(receivedStates.at(-1).revision, 3)

// Server released event closes EventSource cleanly
createdES.emit('released')
assert.equal(createdES.closed, true)
assert.equal(bridge.isStreamOpen(), false)
assert.equal(releasedCount, 1)

// Dispose aborts cleanly and blocks subsequent mutations
bridge.dispose()
await assert.rejects(() => bridge.request('/ui/state', { body: { route: 'overview' } }))
assert.ok(statusTrail.includes('closed'))

console.log('desktopAppContracts.mjs PASS')
