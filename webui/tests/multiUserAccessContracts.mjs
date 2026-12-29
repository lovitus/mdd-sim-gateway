import assert from 'node:assert/strict'
import fs from 'node:fs'
import {
  OWNER_VIEWS,
  MEMBER_ALLOWED_VIEWS,
  normalizePrincipalState,
  isOwnerRole,
  isMemberRole,
  allowedViewsForRole,
  clampViewForRole,
  resolveLineCapabilities,
  isSendOnlySMSLine,
  principalStorageScope,
  isDefinitiveNotDispatchedError,
  formatStructuredPolicyError,
} from '../src/mdd/accessControl.js'
import { mapBrowserSnapshot, mapCommunicationSnapshot } from '../src/goV1Adapter.js'
import { snapshotObservation } from '../src/mdd/snapshotFreshness.js'
import { beginSMS, discardSMS, smsOperations } from '../src/mdd/smsJournal.js'
import { createDesktopBridge, evaluateDesktopSmsSendGuard } from '../src/mdd/desktop/desktopBridge.js'

const readSrc = rel => fs.readFileSync(new URL('../src/' + rel, import.meta.url), 'utf8')

// 1. Principal normalization & strict role-based route allowlist (fail-closed on unknown role)
{
  const owner = normalizePrincipalState({ authenticated: true, username: 'admin', account_id: 'default', principal_id: 'owner', role: 'owner', grant_revision: 1 })
  assert.equal(isOwnerRole(owner), true)
  assert.equal(isMemberRole(owner), false)
  assert.deepEqual(allowedViewsForRole(owner), OWNER_VIEWS)
  assert.equal(clampViewForRole('settings', owner), 'settings')

  const member = normalizePrincipalState({ authenticated: true, username: 'alice', account_id: 'default', principal_id: 'usr-alice', role: 'member', grant_revision: 4 })
  assert.equal(isOwnerRole(member), false)
  assert.equal(isMemberRole(member), true)
  assert.deepEqual(allowedViewsForRole(member), MEMBER_ALLOWED_VIEWS)
  assert.equal(clampViewForRole('calls', member), 'calls')
  assert.equal(clampViewForRole('messages', member), 'messages')
  assert.equal(clampViewForRole('settings', member), 'overview')
  assert.equal(clampViewForRole('devices', member), 'overview')
  assert.equal(clampViewForRole('esim', member), 'overview')

  const unknown = normalizePrincipalState({ authenticated: true, username: 'mystery', principal_id: 'usr-x', role: 'auditor' })
  assert.equal(isOwnerRole(unknown), false)
  assert.equal(isMemberRole(unknown), false)
  assert.equal(clampViewForRole('messages', unknown), 'overview')
  assert.equal(clampViewForRole('settings', unknown), 'overview')
}

// 2. All 8 independent capabilities + send-only SMS distinction + fail-closed default
{
  const sendOnlyLine = {
    id: 'hosted-8901260123456789012',
    capabilities: {
      view_availability: true,
      dial_outbound: true,
      receive_incoming_ring: true,
      answer_incoming: false,
      send_sms: true,
      read_received_sms: false,
      view_history: 'own_only',
      media_privacy_policy: 'relay_only',
    },
  }
  const caps = resolveLineCapabilities(sendOnlyLine, { role: 'member' })
  assert.equal(caps.dial_outbound, true)
  assert.equal(caps.receive_incoming_ring, true)
  assert.equal(caps.answer_incoming, false)
  assert.equal(caps.send_sms, true)
  assert.equal(caps.read_received_sms, false)
  assert.equal(caps.view_history, 'own_only')
  assert.equal(caps.media_privacy_policy, 'relay_only')
  assert.equal(isSendOnlySMSLine(sendOnlyLine, { role: 'member' }), true)
  assert.equal(isSendOnlySMSLine(sendOnlyLine, { role: 'owner' }), false)

  // Missing capabilities on a member line must fail closed.
  const bareLine = { id: 'line-bare' }
  const bareCaps = resolveLineCapabilities(bareLine, { role: 'member' })
  assert.equal(bareCaps.dial_outbound, false)
  assert.equal(bareCaps.send_sms, false)
  assert.equal(bareCaps.read_received_sms, false)
  assert.equal(bareCaps.media_privacy_policy, 'relay_only')
}

// 3. Dedicated communication projection mapper & freshness acceptance
{
  const commSnap = mapCommunicationSnapshot({
    at: '2026-12-26T10:00:00Z',
    projection: 'communication',
    principal_id: 'usr-alice',
    role: 'member',
    grant_revision: 5,
    complete: true,
    lines: [
      {
        line_id: 'hosted-8901260123456789012',
        name: 'Home SIM',
        msisdn: '+14155550101',
        execution_mode: 'agent_hosted',
        management: 'host_only',
        host_label: 'Home PC',
        presence_state: 'online',
        sms_ready: true,
        voice_ready: true,
        grant_id: 'gr-1',
        capabilities: {
          view_availability: true,
          dial_outbound: true,
          receive_incoming_ring: true,
          answer_incoming: false,
          send_sms: true,
          read_received_sms: false,
          view_history: 'own_only',
          media_privacy_policy: 'relay_only',
        },
        operations: {
          vowifi_sms: { ready: true },
          vowifi_call: { ready: true },
        },
      },
    ],
    voice_routes: [
      {
        line_id: 'hosted-8901260123456789012',
        execution_kind: 'agent_hosted',
        voice_ready: true,
        host_label: 'Home PC',
      },
    ],
  })
  assert.equal(commSnap.projection, 'communication')
  assert.equal(commSnap.role, 'member')
  assert.equal(commSnap.grant_revision, 5)
  assert.equal(commSnap.devices.length, 0)
  assert.equal(commSnap.agents.length, 0)
  assert.equal(commSnap.instances.length, 1)
  assert.equal(commSnap.instances[0].capabilities.send_sms, true)
  assert.equal(commSnap.instances[0].capabilities.read_received_sms, false)
  assert.equal(commSnap.instances[0].media_privacy_policy, 'relay_only')
  assert.equal(commSnap.instances[0].host_agent_id, '')

  // mapBrowserSnapshot routes communication projection cleanly without device bleed
  const wsSnap = mapBrowserSnapshot({
    at: '2026-12-26T10:01:00Z',
    projection: 'communication',
    principal_id: 'usr-alice',
    role: 'member',
    grant_revision: 6,
    complete: true,
    lines: [
      {
        line_id: 'line-1',
        name: 'Core Line 1',
        capabilities: { send_sms: true, read_received_sms: false, media_privacy_policy: 'relay_only' },
        operations: { vowifi_sms: { ready: true } },
      },
    ],
    agents: [],
    catalog: { lines: [] },
  })
  assert.equal(wsSnap.projection, 'communication')
  assert.equal(wsSnap.instances.length, 1)
  assert.equal(wsSnap.devices.length, 0)
  assert.ok(snapshotObservation(wsSnap, Date.now()), 'complete communication snapshot must pass freshness check')
  assert.equal(
    snapshotObservation({ at: '2026-12-26T10:01:00Z', projection: 'admin', devices_available: false, devices: [] }, Date.now()),
    null,
    'incomplete owner snapshot must still fail closed',
  )
}

// 4. Principal-scoped SMS journal isolation & discard on definitive not_dispatched
{
  const backing = new Map()
  const storage = {
    get length() { return backing.size },
    key: i => [...backing.keys()][i] ?? null,
    getItem: k => (backing.has(k) ? backing.get(k) : null),
    setItem: (k, v) => { backing.set(k, String(v)) },
    removeItem: k => { backing.delete(k) },
  }
  const ownerScope = principalStorageScope({ account_id: 'default', principal_id: 'owner' }, 'https://core.test')
  const aliceScope = principalStorageScope({ account_id: 'default', principal_id: 'usr-alice' }, 'https://core.test')
  const opOwner = beginSMS(storage, 'line-1', { to: '+14155550101', body: 'owner msg', transport: 'vowifi', cardID: '8901260123456789012' }, ownerScope)
  const opAlice = beginSMS(storage, 'line-1', { to: '+18765550199', body: 'blocked msg', transport: 'vowifi', cardID: '8901260123456789012' }, aliceScope)
  assert.equal(smsOperations(storage, 'line-1', ownerScope).length, 1)
  assert.equal(smsOperations(storage, 'line-1', aliceScope).length, 1)
  assert.equal(smsOperations(storage, 'line-1', ownerScope)[0].id, opOwner.id)
  discardSMS(storage, opAlice, aliceScope)
  assert.equal(smsOperations(storage, 'line-1', aliceScope).length, 0, 'discardSMS removes pre-dispatch rejected member op')
  assert.equal(smsOperations(storage, 'line-1', ownerScope).length, 1, 'discarding member op must not touch owner journal')
}

// 5. Structured policy errors: definitive not_dispatched + human-readable formatting
{
  const destErr = Object.assign(new Error('destination_rejected'), {
    status: 403,
    code: 'destination_rejected',
    data: {
      code: 'destination_rejected',
      layer: 'number_policy',
      dispatch_state: 'not_dispatched',
      dispatched: false,
      retryable: false,
      dest_country: 'JM',
      number_class: 'standard',
      reason: 'country_not_allowed',
      normalized_e164: '+18765550199',
    },
  })
  assert.equal(isDefinitiveNotDispatchedError(destErr), true)
  const destMsg = formatStructuredPolicyError(destErr)
  assert.match(destMsg, /JM/)
  assert.match(destMsg, /country_not_allowed/)

  const quotaErr = Object.assign(new Error('quota_exceeded'), {
    status: 403,
    code: 'quota_exceeded',
    data: {
      code: 'quota_exceeded',
      layer: 'usage_ledger',
      dispatch_state: 'not_dispatched',
      dispatched: false,
      window: 'monthly',
      metric: 'sms_parts',
      used: 2,
      limit: 2,
      resets_at: '2027-01-01T00:00:00Z',
    },
  })
  assert.equal(isDefinitiveNotDispatchedError(quotaErr), true)
  const quotaMsg = formatStructuredPolicyError(quotaErr)
  assert.match(quotaMsg, /monthly/)
  assert.match(quotaMsg, /sms_parts/)
  assert.match(quotaMsg, /2\/2/)

  const transportErr = Object.assign(new Error('upstream timeout'), { status: 503, code: 'provider_transport_failed' })
  assert.equal(isDefinitiveNotDispatchedError(transportErr), false)
}

// 6. Desktop bridge SMS guard & structured error propagation for member
{
  const lines = [
    {
      source: 'core',
      line_id: 'line-no-sms',
      card_id: '8901260123456789012',
      enabled: true,
      vowifi_sms: true,
      capabilities: { send_sms: false, read_received_sms: false },
    },
    {
      source: 'local',
      line_id: 'local:Reader 0',
      card_id: '8901260999888777666',
      session_generation: 'gen-1',
      enabled: true,
      vowifi_sms: true,
    },
  ]
  const blockedCore = evaluateDesktopSmsSendGuard({
    composeNew: true,
    composeLineKey: 'core:line-no-sms:8901260123456789012',
    lines,
    coreRole: 'member',
  })
  assert.equal(blockedCore.blocked, true, 'member Core line without send_sms must be blocked')

  const allowedLocal = evaluateDesktopSmsSendGuard({
    composeNew: true,
    composeLineKey: 'local:local:Reader 0:8901260999888777666:gen-1',
    lines,
    coreRole: 'member',
  })
  assert.equal(allowedLocal.blocked, false, 'member local-exclusive VoWiFi line must stay usable')

  // Structured error fields survive createDesktopBridge.request()
  const bridge = createDesktopBridge({
    fetchImpl: async () => ({
      ok: false,
      status: 403,
      json: async () => ({
        ok: false,
        code: 'destination_rejected',
        layer: 'number_policy',
        dispatch_state: 'not_dispatched',
        dispatched: false,
        dest_country: 'JM',
        number_class: 'standard',
        reason: 'country_not_allowed',
      }),
    }),
  })
  await assert.rejects(
    () => bridge.request('/messages/send', { body: {} }),
    err => err.code === 'destination_rejected' && err.dest_country === 'JM' && err.not_dispatched === true && /JM/.test(err.message),
  )
}

// 7. Source-level invariants across WebUI & /desktop views
{
  const messagesSrc = readSrc('mdd/views/Messages.jsx')
  assert.match(messagesSrc, /owner && senderID && <AllowancePanel/, 'AllowancePanel must be hidden for non-owner sessions')
  assert.match(messagesSrc, /grant_revision:\s*Number\(props\.authState\?\.grant_revision/, 'Messages memo comparator must include grant_revision')
  assert.match(messagesSrc, /data-banner="send-only-sms"/, 'Messages must expose send-only SMS banner')
  assert.match(messagesSrc, /isDefinitiveNotDispatchedError/, 'Messages must not lock pre-dispatch rejections as uncertain retries')

  const familySrc = readSrc('mdd/views/FamilyAccessPanel.jsx')
  assert.match(familySrc, /dialogs\.confirm/, 'Enabling read_received_sms must require explicit OTP security confirmation')

  const settingsSrc = readSrc('mdd/views/SystemSettingsView.jsx')
  assert.match(settingsSrc, /FamilyAccessPanel/, 'SystemPage must mount FamilyAccessPanel')
  assert.match(settingsSrc, /UsageLedgerPanel/, 'SystemPage must mount UsageLedgerPanel')

  const desktopCallsSrc = readSrc('mdd/desktop/DesktopCalls.jsx')
  assert.match(desktopCallsSrc, /desktop-line-revoked/, 'DesktopCalls must display revocation notice instead of silently auto-switching lines')

  const desktopMsgsSrc = readSrc('mdd/desktop/DesktopMessages.jsx')
  assert.match(desktopMsgsSrc, /desktop-send-only-sms/, 'DesktopMessages must display send-only SMS banner')
  assert.match(desktopMsgsSrc, /canReadActiveInbound/, 'DesktopMessages must suppress inbound OTP copy when read_received_sms is not granted')

  const desktopAppSrc = readSrc('mdd/desktop/DesktopApp.jsx')
  assert.match(desktopAppSrc, /can_answer === false/, 'DesktopApp incoming call bar must respect can_answer capability')
  assert.match(desktopAppSrc, /can_reject === false/, 'DesktopApp incoming call bar must respect can_reject capability')
  assert.match(desktopMsgsSrc, /useI18n/, 'DesktopMessages must route send-only banner through shared i18n')
}

console.log('Phase 4 multi-user access, communication projection, and desktop boundary contracts passed')
