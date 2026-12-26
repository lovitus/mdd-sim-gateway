// Thin REST + WebSocket client for the manager API (same origin).
import { mapBrowserSnapshot, mapCommunicationSnapshot, mapDeviceProfilesResponse, mapGoSnapshot, operationID, recordedUnixSeconds } from './goV1Adapter.js'
import { normalizeCoreAgentHealth } from './agentHealthPresentation.js'
export function getBasePrefix() {
  const pathname = window.location.pathname || '/'
  if (pathname === '/mdd' || pathname.startsWith('/mdd/')) {
    return '/mdd'
  }
  return ''
}

const base = getBasePrefix()
let csrfToken = ''
let authToken = ''
let authRole = ''

export function setCsrf(token) { csrfToken = token || '' }
export function setAuthRole(role) { authRole = String(role || '').trim().toLowerCase() }
export function resetClientCache() {
  latestGoSnapshot = null
  authRole = ''
}

export function setAuthToken(token) {
  authToken = token || ''
  if (token) {
    try { sessionStorage.setItem('mdd_token', token) } catch {}
  } else {
    try { sessionStorage.removeItem('mdd_token') } catch {}
  }
}

export function getAuthToken() {
  if (!authToken) {
    try { authToken = sessionStorage.getItem('mdd_token') || '' } catch {}
  }
  return authToken
}

export async function downloadSystemBackup() {
  const headers = {}
  const token = getAuthToken()
  if (token) { headers['X-MDD-Session'] = token; headers.Authorization = `Bearer ${token}` }
  if (csrfToken) headers['X-MDD-CSRF-Token'] = csrfToken
  const response = await fetch(base + '/v1/system/backups', { method: 'POST', headers, credentials: 'same-origin' })
  if (!response.ok) throw new Error(`backup failed (${response.status})`)
  return response.blob()
}

async function requestJSON(method, path, body, headers = {}, timeoutMs = 0) {
  const opt = { method, headers: { ...headers }, credentials: 'same-origin' }
  const token = getAuthToken()
  if (token) {
    opt.headers['X-MDD-Session'] = token
    opt.headers['Authorization'] = `Bearer ${token}`
  }
  if (csrfToken && !['GET', 'HEAD', 'OPTIONS'].includes(method)) opt.headers['X-MDD-CSRF-Token'] = csrfToken
  if (body !== undefined) { opt.headers['Content-Type'] = 'application/json'; opt.body = JSON.stringify(body) }
  const controller = timeoutMs ? new AbortController() : null
  if (controller) opt.signal = controller.signal
  const timer = controller ? setTimeout(() => controller.abort(), timeoutMs) : null
  let r, text
  try {
    r = await fetch(base + path, opt)
    text = await r.text()
  } finally { clearTimeout(timer) }
  let data
  try { data = text ? JSON.parse(text) : {} } catch { data = { raw: text } }
  // A non-empty CSRF or auth token means this tab previously had an authenticated session.
  // Sessions are intentionally memory-only and disappear when the control plane restarts;
  // notify the app once so it can stop all polling and return to the login screen.
  if (r.status === 401 && (csrfToken || authToken)) {
    csrfToken = ''
    setAuthToken('')
    window.dispatchEvent(new CustomEvent('mdd-auth-expired'))
  }
  // detail may be a structured dict (e.g. {code, message}); prefer its message so
  // alerts show readable text instead of "[object Object]".
  const detailMsg = data.detail && typeof data.detail === 'object' ? (data.detail.message || data.detail.code) : data.detail
  if (!r.ok) throw Object.assign(new Error(detailMsg || data.error || data.code || r.statusText), {
    status: r.status,
    data,
    code: data.code || data.detail?.code || '',
    kind: data.kind || data.detail?.kind || '',
    layer: data.layer || data.detail?.layer || '',
    reason: data.reason || data.detail?.reason || '',
    dispatch_state: data.dispatch_state || '',
    dispatched: data.dispatched,
    retryable: data.retryable,
    normalized_e164: data.normalized_e164 || '',
    dest_country: data.dest_country || '',
    number_class: data.number_class || '',
    window: data.window || '',
    metric: data.metric || '',
    limit: data.limit,
    used: data.used,
    reserved: data.reserved,
    resets_at: data.resets_at || '',
    capability: data.capability || '',
    line_id: data.line_id || '',
    detail: typeof data.detail === 'string' ? data.detail : data.detail?.message || '',
  })
  return { data, response: r }
}

async function j(method, path, body, headers = {}, timeoutMs = 0) {
  return (await requestJSON(method, path, body, headers, timeoutMs)).data
}

export const api = {
  hideOfflineDevice: device => {
    if (device?.present !== false || device?.observed_only !== true || !device.observation_version) throw new Error('device_not_proven_offline')
    return j('POST', `/v1/devices/${encodeURIComponent(device.id)}/hide`, {expected_observation:device.observation_version})
  },
  resourceLifecycle: () => j('GET', '/v1/resources/lifecycle'),
  mutateResourceLifecycle: (kind, resourceID, payload) =>
    j('POST', `/v1/resources/${encodeURIComponent(kind)}/${encodeURIComponent(resourceID)}/lifecycle`, payload),
  authStatus: () => j('GET', '/api/auth/status'),
  authLogin: (username, password) => j('POST', '/api/auth/login', { username, password }),
  authLogout: () => j('POST', '/api/auth/logout', {}),
  authPassword: (current_password, new_password) => j('POST', '/api/auth/password', { current_password, new_password }),
  authAgentCredentials: () => j('GET', '/api/auth/agent-credentials'),
  updateAgentCredentials: payload => j('POST', '/api/auth/agent-credentials', payload),
  checkUpdate: (force = false) => j('GET', '/v1/system/update/check' + (force ? '?force=true' : ''), undefined, {}, 75000),
  applyUpdate: expectedTarget => j('POST', '/v1/system/update/apply', { expected_target: expectedTarget }, {}, 75000),
  updateProgress: () => j('GET', '/v1/system/update/progress'),
  hostAlerts: () => j('GET', '/v1/system/alerts'),
  acknowledgeHostAlert: alert => j('POST', '/v1/system/alerts/acknowledge', { key: alert.key, occurrence: alert.occurrence }),
  accessPrincipals: () => j('GET', '/v1/access/principals'),
  createPrincipal: body => j('POST', '/v1/access/principals', body),
  updatePrincipal: (principalID, body) => j('PATCH', `/v1/access/principals/${encodeURIComponent(principalID)}`, body),
  deletePrincipal: principalID => j('DELETE', `/v1/access/principals/${encodeURIComponent(principalID)}`),
  accessGrants: () => j('GET', '/v1/access/grants'),
  saveAccessGrant: (principalID, lineID, body) => j('PUT', `/v1/access/grants/${encodeURIComponent(principalID)}/${encodeURIComponent(lineID)}`, body),
  deleteAccessGrant: (principalID, lineID) => j('DELETE', `/v1/access/grants/${encodeURIComponent(principalID)}/${encodeURIComponent(lineID)}`),
  usageLedger: (params = {}) => {
    const query = new URLSearchParams()
    for (const [k, v] of Object.entries(params || {})) {
      if (v !== undefined && v !== null && String(v) !== '') query.set(k, String(v))
    }
    const qs = query.toString()
    return j('GET', `/v1/usage/ledger${qs ? `?${qs}` : ''}`)
  },
  usageMe: (params = {}) => {
    const query = new URLSearchParams()
    for (const [k, v] of Object.entries(params || {})) {
      if (v !== undefined && v !== null && String(v) !== '') query.set(k, String(v))
    }
    const qs = query.toString()
    return j('GET', `/v1/usage/me${qs ? `?${qs}` : ''}`)
  },
}

let latestGoSnapshot = null

async function optionalGet(path, fallback) {
  try { return await j('GET', path) } catch { return fallback }
}

async function loadGoSnapshot({ includeEUICCs = false, role = '' } = {}) {
  const effectiveRole = String(role || authRole || '').trim().toLowerCase()
  if (effectiveRole === 'member') {
    // Member-only communication bootstrap: NEVER issue owner-only admin calls
    // (/v1/catalog/lines, /v1/devices, /v1/agents, /v1/egress/*, /v1/euiccs).
    const lines = await j('GET', '/v1/lines')
    latestGoSnapshot = mapCommunicationSnapshot({
      at: lines.at || new Date().toISOString(),
      projection: lines.projection || 'communication',
      complete: lines.complete !== false,
      principal_id: lines.principal_id || '',
      role: lines.role || 'member',
      grant_revision: Number(lines.grant_revision || 0) || 0,
      lines: lines.lines || [],
      hosted_lines: lines.hosted_lines || [],
      voice_routes: lines.voice_routes || [],
      hosted_calls: lines.hosted_calls || [],
    })
    return latestGoSnapshot
  }
  const [lines, catalog, devices, agents, egress, euiccs] = await Promise.all([
    j('GET', '/v1/lines'),
    j('GET', '/v1/catalog/lines'),
    j('GET', '/v1/devices'),
    j('GET', '/v1/agents'),
    optionalGet('/v1/egress/exits', { schema_version: 1, exits: [] }),
    includeEUICCs ? optionalGet('/v1/euiccs', { euiccs: [] }) : Promise.resolve({ euiccs: latestGoSnapshot?.go?.euiccs || [] }),
  ])
  if (!Array.isArray(devices.devices)) throw new Error('device_snapshot_unavailable')
  latestGoSnapshot = mapGoSnapshot({
    at: devices.at,
    projection: lines.projection || 'admin',
    complete: lines.complete !== false,
    principal_id: lines.principal_id || '',
    role: lines.role || effectiveRole || 'owner',
    grant_revision: Number(lines.grant_revision || 0) || 0,
    lines: lines.lines || [],
    hosted_lines: lines.hosted_lines || [],
    voice_routes: lines.voice_routes || [],
    catalog,
    devices: devices.devices || [], agents: agents.agents || [], egress,
    euiccs: euiccs?.euiccs || [],
    confirmed_removed_cards: devices.confirmed_removed_cards || [],
  })
  return latestGoSnapshot
}

async function freshDevice(id) {
  const payload = await j('GET', '/v1/devices')
  const device = (payload.devices || []).find(item => String(item.id) === String(id))
  if (!device) throw Object.assign(new Error('device_offline'), {
    status: 404, data: { code: 'device_offline' },
  })
  return device
}

function exactDeviceLine(device) {
  const endpoints = (device?.endpoints || []).filter(endpoint =>
    endpoint?.association === 'exact' && endpoint?.operation_candidate === true && endpoint?.line?.id)
  const ids = [...new Set(endpoints.map(endpoint => String(endpoint.line.id)))]
  if (ids.length !== 1) throw Object.assign(new Error(ids.length ? 'device_ambiguous' : 'device_not_configured'), {
    status: 409, data: { code: ids.length ? 'device_ambiguous' : 'device_not_configured' },
  })
  return ids[0]
}

// Device diagnostics are a read-only projection of the typed Go diagnostics
// stream.  The old Python endpoint performed an implicit modem probe and is
// intentionally not used by the Go-only UI: a stale or ambiguous attachment
// must remain visibly blocked instead of being reported as healthy.
async function goDeviceDiagnostics(id) {
  const result = await j('GET', `/v1/devices/${encodeURIComponent(id)}/diagnostics`)
  const checks = (result.checks || []).map(fact => ({
    name: fact.id || fact.layer || 'unknown',
    ok: ['ready', 'pass', 'connected', 'active'].includes(String(fact.status || '').toLowerCase()),
    detail: fact.code || fact.detail || fact.status || 'unknown',
  }))
  return { ...result, ok: checks.length > 0 && checks.every(check => check.ok), checks }
}

async function goReaderReadback(device, {scope = ''} = {}) {
	const identity = readerOperationIdentity(device)
	return j('POST', '/v1/readers/readback', {
		operation_id: operationID('react-reader-readback'),
		process_generation: identity.processGeneration,
		reader_name: identity.readerName,
		card_id: identity.cardID,
		sim_session_generation: identity.sessionGeneration,
		...(scope ? {scope} : {}),
	}, { 'X-MDD-Agent-ID': identity.agentID })
}

function readerOperationIdentity(device) {
  if (device?.stale || device?.observed_only) throw new Error('device_snapshot_unavailable')
  const raw = device?.go_device || device
  const reader = raw?.reader || {}
  const readerName = String(device?.reader || raw?.reader_name || reader.reader_name || '')
  const cardID = String(device?.sim?.iccid || device?.sim?.card_id || raw?.card_id || reader.card_id || '')
  const sessionGeneration = String(raw?.modem?.sim_session_generation || raw?.modem?.sim?.session_generation || reader.session_generation || '')
  const processGeneration = String(raw?.process_generation || reader.process_generation || '')
  const agentID = String(raw?.agent_id || device?.agent_id || '')
  if (!agentID || !readerName || !cardID || !sessionGeneration || !processGeneration)
    throw new Error('reader_readback_identity_unavailable')
	return { agentID, readerName, cardID, sessionGeneration, processGeneration }
}

async function goReaderProvision(device, lineID, expectedCatalogRevision, retainedOperationID, {scope = ''} = {}) {
	const identity = readerOperationIdentity(device)
	return j('POST', '/v1/readers/provision', {
		schema_version: 1,
		operation_id: retainedOperationID || operationID('react-reader-provision'),
		line_id: String(lineID || ''),
		expected_catalog_revision: Number(expectedCatalogRevision),
		...(scope ? {scope} : {}),
		process_generation: identity.processGeneration,
		reader_name: identity.readerName,
		card_id: identity.cardID,
		sim_session_generation: identity.sessionGeneration,
	}, { 'X-MDD-Agent-ID': identity.agentID })
}

function confirmedModemTarget(device) {
  if (!device || device.stale || device.observed_only) throw Object.assign(new Error('device_snapshot_unavailable'), {not_dispatched:true})
  const raw = device.go_device || device
  const modem = raw.modem || {}
  const target = {
    agent_id: raw.agent_id, process_generation: raw.process_generation,
    equipment_id: modem.equipment_id, attachment_id: modem.attachment_id,
    card_id: modem.sim?.iccid, sim_session_generation: modem.sim_session_generation || modem.sim?.session_generation,
  }
  if (Object.values(target).some(value => typeof value !== 'string' || !value)) throw Object.assign(new Error('device_confirmation_identity_required'), {not_dispatched:true})
  return target
}

async function patchGoDevice(id, patch, confirmed) {
  const keys = Object.keys(patch || {}).filter(key => patch[key] !== undefined)
	if (keys.length !== 1 || !['cellular_enabled', 'connection_enabled', 'flight_mode', 'roaming_enabled', 'selected_profile', 'vowifi_enabled'].includes(keys[0]))
    throw new Error('exactly one supported device policy field is required')
  const field = keys[0]
  if (field === 'vowifi_enabled') {
    const intentTarget = patch[field] ? null : confirmed?.runtime_intent_target
    const lineID = String(intentTarget?.line_id || confirmed?.instance_id || '')
    const cardID = String(intentTarget?.card_id || confirmed?.sim?.iccid || '')
    if (!lineID || !cardID || String(confirmed.id) !== String(id)) throw new Error('device_confirmation_identity_required')
    const action = patch[field] ? 'start' : 'stop'
    return j('POST', `/v1/lines/${encodeURIComponent(lineID)}/vowifi/runtime/${action}`,
      { operation_id: operationID(`react-vowifi-${action}`), expected_card_id: cardID })
  }
  const target = confirmedModemTarget(confirmed)
  const revision = confirmed?.policy_revision
  if (String(confirmed.id) !== String(id) || !Number.isSafeInteger(revision) || revision < 0) throw new Error('device policy revision is unavailable')
  return j('PATCH', `/v1/devices/${encodeURIComponent(id)}/policy`, {
    operation_id: operationID('react-device-policy'), [field]: field === 'selected_profile' ? String(patch[field] || '') : patch[field] === true,
    expected_target: target,
  }, { 'If-Match': `"${revision}"` })
}

async function goDeviceProfiles(id) {
  const result = await requestJSON('GET', `/v1/devices/${encodeURIComponent(id)}/profiles`)
  return mapDeviceProfilesResponse(result.data)
}

async function softRestartGoDevice(id, confirmed, operation) {
  const target = confirmedModemTarget(confirmed)
  const lineID = confirmed?.instance_id
  if (!lineID || String(confirmed.id) !== String(id) || !operation) throw Object.assign(new Error('modem_recovery_target_unavailable'), {not_dispatched:true})
  return j('POST', `/v1/lines/${encodeURIComponent(lineID)}/cellular/soft-restart`, {
    operation_id: operation, expected_card_id: target.card_id,
    equipment_id: target.equipment_id, expected_target: target,
  })
}

async function saveGoDeviceProfile(id, profile, confirmed, revision) {
  const target = confirmedModemTarget(confirmed)
  if (String(confirmed.id) !== String(id) || !Number.isSafeInteger(revision) || revision < 0) throw new Error('device profile revision is unavailable')
  const payload = await j('PUT', `/v1/devices/${encodeURIComponent(id)}/profiles`, {
    operation_id: operationID('react-device-profile'),
    name: String(profile?.name || '').trim(),
    apn: String(profile?.apn || '').trim(),
    auth: String(profile?.auth || 'NONE').trim().toUpperCase(),
    username: String(profile?.username || '').trim(),
    password: String(profile?.password || ''),
    password_set: String(profile?.password || '') !== '',
    expected_target: target,
  }, { 'If-Match': `"${revision}"` })
  return (payload.profiles || []).find(item => item.name === String(profile?.name || '').trim()) || profile
}

async function goLineFacts(id) {
  const path = `/v1/lines/${encodeURIComponent(id)}`
  const [projected, observed, recovered] = await Promise.allSettled([j('GET', path), j('GET', `${path}/vowifi/status`), j('GET', `${path}/recovery`)])
  if (projected.status === 'rejected') throw projected.reason
  const projection = projected.value
  const hostOnly = projection?.management === 'host_only' || projection?.execution_mode === 'agent_hosted'
  if (observed.status === 'rejected' && (observed.reason?.status === 401 || (observed.reason?.status === 403 && !hostOnly))) throw observed.reason
  if (recovered.status === 'rejected' && (recovered.reason?.status === 401 || (recovered.reason?.status === 403 && !hostOnly))) throw recovered.reason
  const provider = observed.status === 'fulfilled' && String(observed.value.line_id) === String(id) ? observed.value : null
  return {
    recovery: recovered.status === 'fulfilled' && String(recovered.value.line_id) === String(id) ? recovered.value : null,
    recovery_error: recovered.status === 'rejected' ? recovered.reason?.code || 'exit_recovery_unavailable' : String(recovered.value.line_id) !== String(id) ? 'recovery_identity_mismatch' : '',
    provider,
    provider_error: provider ? '' : observed.status === 'rejected'
      ? observed.reason?.code || observed.reason?.message || 'provider_status_unavailable' : 'provider_identity_mismatch',
    generation: provider ? {engine_run_id:provider.process_generation} : undefined,
    facts: Object.fromEntries((projection.facts || []).map(fact =>
      [fact.layer, { ...fact, state: fact.condition }])),
    summary: {
      state: Object.values(projection.operations || {}).some(value => value?.ready) ? 'ready' : 'unknown',
      code: Object.values(projection.operations || {}).some(value => value?.ready)
        ? 'one_or_more_operations_ready' : 'operations_not_ready',
      blockers: [...new Set(Object.values(projection.operations || {}).flatMap(value => value?.blocked || []))],
    },
    raw: projection,
  }
}

async function goEgressStatus() {
  const value = await j('GET', '/v1/egress/exits')
  return {
    schema_version: value.schema_version,
    error: value.error || '',
    exits: Object.fromEntries((value.exits || []).map(exit => [String(exit.country).toLowerCase(), exit])),
  }
}

async function goEgressConfig() {
  const payload = await j('GET', '/v1/egress/config')
  return { revision: Number(payload.revision || 0), config: payload.config || {} }
}

async function saveGoEgressConfig(config, revision) {
  if (!Number.isSafeInteger(Number(revision)) || Number(revision) < 1)
    throw new Error('country exit configuration revision is unavailable')
  return j('PUT', '/v1/egress/config', config, { 'If-Match': `"${Number(revision)}"` })
}

async function applyGoEgress(configRevision) {
  const catalog = await j('GET', '/v1/catalog/lines')
  return j('POST', '/v1/egress/config/apply', {
    schema_version: 2,
    config_revision: Number(configRevision),
    catalog_revision: Number(catalog.revision),
  })
}

async function goCellularSIMs() {
  const snapshot = await loadGoSnapshot()
  const byLine = new Map(snapshot.instances.map(line => [String(line.id), line]))
  const seen = new Set()
  const sims = []
  for (const device of snapshot.devices) {
    if (device.device_type !== 'modem') continue
    const iccid = String(device?.sim?.iccid || '')
    if (!/^\d{18,22}$/.test(iccid) || seen.has(iccid)) continue
    seen.add(iccid)
    const line = byLine.get(String(device.instance_id || ''))
    const agent = (snapshot.agents || []).find(item => item.agent_id === device.agent_id)
    sims.push({
      iccid,
      phone: device.sim?.number || line?.msisdn || '',
      line_name: line?.name || device.sim?.name || '',
      line_id: line?.id || '',
      carrier: device.cellular?.operator || device.sim?.carrier?.name || (line?.mcc && line?.mnc ? `${line.mcc}-${line.mnc}` : ''),
      country: line?.proxy_country || '',
      agent_id: device.agent_id || '',
      agent_label: agent?.label || agent?.topology?.host?.hostname || device.agent_id || '',
      device_name: device.name || '',
      online: device.present !== false && device.mode === 'adapted' &&
        device.capabilities?.cellular?.available === true,
      allowed: device.capabilities?.cellular?.desired === true,
      flight_mode: device.capabilities?.flight?.desired === true,
      data_state: device.cellular?.data_state || '',
      borrow: device.cellular?.data_lease || null,
    })
  }
  return { sims }
}

async function goNotificationConfig() {
  return j('GET', '/v1/notifications/config')
}

async function saveGoNotificationConfig(patch) {
  return j('PUT', '/v1/notifications/config', patch)
}

function oldIMEIPool(snapshot) {
  return {
    revision: snapshot.revision,
    catalog_revision: snapshot.catalog_revision,
    pool: (snapshot.entries || []).map(entry => ({ ...entry,
      imei_masked: entry.imei ? `•••• ${entry.imei.slice(-4)}` : '—' })),
    bindings: Object.fromEntries((snapshot.bindings || []).map(binding => [binding.card_id, {
      imei_id: binding.entry_id, line_id: binding.line_id, imei: binding.imei,
    }])),
    unpooled: snapshot.unpooled || [],
  }
}

async function goIMEIPool() {
  return oldIMEIPool(await j('GET', '/v1/imei-pool'))
}

function requireIMEISnapshot(snapshot) {
  if (!Number.isSafeInteger(snapshot?.revision) || snapshot.revision < 0 ||
      !Number.isSafeInteger(snapshot?.catalog_revision) || snapshot.catalog_revision < 0)
    throw new Error('imei_pool_revision_missing')
  return snapshot
}

async function saveGoIMEIEntry(entry, expected) {
  const snapshot = requireIMEISnapshot(expected)
  const id = String(entry?.id || operationID('imei')).slice(0, 128)
  return j('PUT', `/v1/imei-pool/${encodeURIComponent(id)}`, {
    schema_version: 1, id, name: String(entry?.name || '').trim(),
    imei: String(entry?.imei || '').trim(), notes: String(entry?.notes || '').trim(),
  }, { 'If-Match': `"${snapshot.revision}"` })
}

async function deleteGoIMEIEntry(id, expected) {
  const snapshot = requireIMEISnapshot(expected)
  return j('DELETE', `/v1/imei-pool/${encodeURIComponent(id)}`, {},
    { 'If-Match': `"${snapshot.revision}"` })
}

async function bindGoIMEI(input, expected) {
  const snapshot = requireIMEISnapshot(expected)
  return j('PUT', `/v1/imei-pool/${encodeURIComponent(input.imei_id)}/cards/${encodeURIComponent(input.iccid)}`, {
    expected_catalog_revision: snapshot.catalog_revision,
    expected_card_id: String(input.iccid),
  }, { 'If-Match': `"${snapshot.revision}"` })
}

async function unbindGoIMEI(iccid, expected) {
  const snapshot = requireIMEISnapshot(expected)
  const binding = snapshot.bindings?.[String(iccid)]
  if (!binding) throw new Error('IMEI binding not found')
  return j('DELETE', `/v1/imei-pool/${encodeURIComponent(binding.imei_id)}/cards/${encodeURIComponent(iccid)}`, {
    expected_catalog_revision: snapshot.catalog_revision,
    expected_card_id: String(iccid),
  }, { 'If-Match': `"${snapshot.revision}"` })
}

function oldAllowance(snapshot) {
  const value = snapshot?.snapshot || snapshot
  return { allowance: { ...(value?.values || {}), source: value?.source || '',
    revision: Number(value?.revision || 0),
    updated_ts: recordedUnixSeconds(value?.updated_at) } }
}

async function goAllowance(lineID) {
  return oldAllowance(await j('GET', `/v1/lines/${encodeURIComponent(lineID)}/allowance`))
}

async function saveGoAllowance(lineID, values) {
  if (!Number.isSafeInteger(values.revision) || values.revision < 0) throw new Error('allowance_revision_missing')
  const result = await j('PUT', `/v1/lines/${encodeURIComponent(lineID)}/allowance`, {
    balance: values.balance || '', sms_remaining: values.sms_remaining || '',
    data_remaining: values.data_remaining || '', voice_remaining: values.voice_remaining || '',
    valid_until: values.valid_until || '', activated_at: values.activated_at || '',
  }, { 'If-Match': `"${values.revision}"` })
  return oldAllowance(result)
}

function oldAllowanceRule(value) {
  const rule = value?.rule || value
  return { rule: { ...rule, effective: { recipient: rule?.recipient || '', body: rule?.body || '' },
    known: false, custom: Boolean(rule?.recipient || rule?.body) } }
}

async function saveGoAllowanceRule(lineID, input) {
  if (!Number.isSafeInteger(input.revision) || input.revision < 0) throw new Error('allowance_rule_revision_missing')
  const result = await j('PUT', `/v1/lines/${encodeURIComponent(lineID)}/allowance/query-rule`, {
    schema_version: 1, line_id: String(lineID), recipient: input.recipient,
    body: input.body, parser: input.parser || 'none',
  }, { 'If-Match': `"${input.revision}"` })
  return oldAllowanceRule(result)
}

async function resetGoAllowanceRule(lineID, revision) {
  if (!Number.isSafeInteger(revision) || revision < 0) throw new Error('allowance_rule_revision_missing')
  return oldAllowanceRule(await j('DELETE', `/v1/lines/${encodeURIComponent(lineID)}/allowance/query-rule`, {},
    { 'If-Match': `"${revision}"` }))
}

async function setGoLineCountry(lineID, country, expectedCardID) {
  const catalog = await j('GET', '/v1/catalog/lines')
  const line = (catalog.lines || []).find(value => String(value.id) === String(lineID))
  if (!line) throw new Error('line not found')
  if (!expectedCardID || line.card_id !== expectedCardID) throw new Error('line_card_identity_changed')
  if (!/^[a-z]{2}$/.test(country)) throw new Error('country_exit_required')
  const next = { ...line, network: { ...(line.network || {}), egress_country: String(country || '').toLowerCase() } }
  const result = await j('PUT', `/v1/catalog/lines/${encodeURIComponent(lineID)}`, next,
    { 'If-Match': `"${catalog.revision}"` })
  return { effective_country: result.line?.network?.egress_country || '', line: result.line, revision: result.revision }
}

async function queryGoAllowance(lineID, transport, confirmed) {
  if (!['cellular', 'vowifi'].includes(transport)) throw new Error('choose an explicit SMS transport in Messages')
  if (!confirmed?.cardID || !Number.isSafeInteger(confirmed.ruleRevision) || confirmed.ruleRevision < 1 || !confirmed.recipient || !confirmed.body)
    throw new Error('allowance confirmation identity is unavailable')
  const query = await j('POST', `/v1/lines/${encodeURIComponent(lineID)}/allowance/query`, {
    query_id: operationID('react-allowance-query'), expected_card_id: confirmed.cardID, transport,
    expected_rule_revision:confirmed.ruleRevision, recipient:confirmed.recipient, body:confirmed.body,
  })
  const dispatch = query.dispatch
  const expectedPath = transport === 'cellular'
    ? `/v1/lines/${encodeURIComponent(lineID)}/cellular/messages`
    : `/v1/lines/${encodeURIComponent(lineID)}/vowifi/messages/send`
  const body = dispatch?.body || {}
  if (dispatch?.method !== 'POST' || dispatch.path !== expectedPath ||
      body.allowance_query_id !== query.query?.query_id || body.expected_card_id !== confirmed.cardID ||
      body.recipient !== confirmed.recipient || body.body !== confirmed.body || query.query?.rule_revision !== confirmed.ruleRevision)
    throw new Error('allowance dispatch identity mismatch')
  const result = await api.sendMessageV1(lineID, transport, body)
  return { ...result, ok: true, query }
}

// The React shell is retained, but its data and mutations are now sourced from the typed Go
// contracts. Legacy methods remain only until their corresponding React view is replaced;
// none of these overrides recreates the Python aggregate API on the server.
Object.assign(api, {
  snapshot: options => loadGoSnapshot(options),
  instances: async () => ({ instances: (await loadGoSnapshot()).instances }),
  cards: async () => ({ cards: (await loadGoSnapshot({ includeEUICCs: true })).cards }),
  devices: async () => {
    const snapshot = await loadGoSnapshot()
    return { devices: snapshot.devices, discovering: snapshot.discovering }
  },
  patchDeviceCapabilities: patchGoDevice,
  deviceDiagnostics: goDeviceDiagnostics,
  readerReadback: goReaderReadback,
	readerProvisionV1: goReaderProvision,
  deviceCellularProfiles: goDeviceProfiles,
  saveDeviceCellularProfile: saveGoDeviceProfile,
  refreshDeviceSms: async id => {
    return j('POST', `/v1/devices/${encodeURIComponent(id)}/sms/refresh`, {}, {}, 40000)
  },
	softRestartDevice: softRestartGoDevice,
  lineFacts: goLineFacts,
  retryExitRecovery: (id, revision, failureID) => j('POST', `/v1/lines/${encodeURIComponent(id)}/recovery`, {expected_revision:revision,failure_id:failureID}, {}, 90000),
  verifyLinePassive: goLineFacts,
  agentHealth: async () => {
    const payload = await j('GET', '/v1/agents')
		return { at: payload.at, agents: (payload.agents || []).map(agent => normalizeCoreAgentHealth(agent, payload.at)) }
  },
  restartAgent: (id, generation) => j('POST', `/v1/agents/${encodeURIComponent(id)}/restart`, {
    operation_id: `restart-${crypto.randomUUID()}`, process_generation: generation,
  }, {}, 270000),
  egressStatus: goEgressStatus,
  egressConfig: goEgressConfig,
  saveEgressConfig: saveGoEgressConfig,
  applyEgress: applyGoEgress,
	testEgressProfile: (profileID, revision, profile, checkPublicIP = false) => {
		const payload = profile ? { profile } : {}
		if (checkPublicIP === true) payload.check_public_ip = true
		return j('POST', `/v1/egress/profiles/${encodeURIComponent(profileID)}/test`, payload,
			{ 'If-Match': `"${Number(revision)}"` }, 90000)
	},
  cellularSims: goCellularSIMs,
  donorBudget: lineID => j('GET', `/v1/lines/${encodeURIComponent(lineID)}/cellular/data/budget`),
  saveDonorBudget: (lineID, budget) => j('PUT', `/v1/lines/${encodeURIComponent(lineID)}/cellular/data/budget`, budget),
  setLineCountry: async (lineID, country) => {
    const catalog = await j('GET', '/v1/catalog/lines')
    const line = (catalog.lines || []).find(value => String(value.id) === String(lineID))
    if (!line) throw Object.assign(new Error('line_not_found'), { status: 404, code: 'line_not_found' })
    const updated = { ...line, network: { ...(line.network || {}), egress_country: String(country || '').trim().toLowerCase() } }
    const result = await j('PUT', `/v1/catalog/lines/${encodeURIComponent(lineID)}`, updated,
      { 'If-Match': `"${Number(catalog.revision)}"` })
    return { ...result.line, effective_country: updated.network.egress_country }
  },
  setLineRuntime: (lineID, action) => {
    if (!['start', 'stop'].includes(action)) throw new Error('invalid_runtime_action')
    return j('POST', `/v1/lines/${encodeURIComponent(lineID)}/vowifi/runtime/${action}`, {
      operation_id: operationID(`react-line-runtime-${action}`),
    })
  },
	provisionV1: (body) => j('POST', '/v1/provision', body),
	reprovisionV1: (body) => j('POST', '/v1/reprovision', body),
	provisionReadbackV1: (body) => j('POST', '/v1/provision/readback', body),
	reconcileProvisionV1: (body) => j('POST', '/v1/provision/reconcile', body),
	registerV1: (lineID, expectedCardID) => j('POST', `/v1/lines/${encodeURIComponent(lineID)}/vowifi/register`, {
		operation_id: operationID('react-ims-register'), expected_card_id: expectedCardID,
	}),
  notificationConfig: goNotificationConfig,
	systemPreferences: () => j('GET', '/v1/system/preferences'),
  webSettings: () => j('GET','/v1/system/web'),
	 hostModemSettings:()=>j('GET','/v1/system/host-modem'),
	 saveHostModemSettings:input=>j('PUT','/v1/system/host-modem',input,{},305000),
  saveWebSettings: input => j('PUT','/v1/system/web',input),
	systemMaintenance: (action, request) => j('POST', '/v1/system/maintenance', { action, request }),
	systemMaintenanceStatus: () => j('GET', '/v1/system/maintenance'),
	saveSystemPreferences: (revision, patch) => j('PATCH', '/v1/system/preferences', patch,
		{ 'If-Match': `"${Number(revision)}"` }),
  saveNotificationConfig: saveGoNotificationConfig,
  notificationDeliveries: () => j('GET', '/v1/notifications/deliveries'),
  clearNotificationDeliveries: () => j('DELETE', '/v1/notifications/deliveries', {}),
  testNotification: channel => j('POST', `/v1/notifications/tests/${encodeURIComponent(channel)}`,
    { operation_id: operationID(`react-notification-${channel}`) }),
  imeiPool: goIMEIPool,
  saveIMEIEntryExpected: (entry,revision) => j('PUT', `/v1/imei-pool/${encodeURIComponent(entry.id)}`, entry,
    {'If-Match':`"${Number(revision)}"`}),
  bindIMEIExpected: (entryID,lineID,cardID,poolRevision,catalogRevision) => j('PUT',
    `/v1/imei-pool/${encodeURIComponent(entryID)}/bindings/${encodeURIComponent(lineID)}`,
    {expected_catalog_revision:catalogRevision,expected_card_id:cardID},{'If-Match':`"${Number(poolRevision)}"`}),
  saveImeiPoolEntry: saveGoIMEIEntry,
  deleteImeiPoolEntry: deleteGoIMEIEntry,
  bindImeiToIccid: bindGoIMEI,
  unbindImeiFromIccid: unbindGoIMEI,
  allowance: goAllowance,
  saveAllowance: saveGoAllowance,
  allowanceQueryRule: async lineID => oldAllowanceRule(await j('GET',
    `/v1/lines/${encodeURIComponent(lineID)}/allowance/query-rule`)),
  saveAllowanceQueryRule: saveGoAllowanceRule,
  resetAllowanceQueryRule: resetGoAllowanceRule,
  queryAllowance: queryGoAllowance,
  setLineCountry: setGoLineCountry,
  listMessagesV1: (lineID, transport) => transport === 'cellular'
    ? j('GET', `/v1/lines/${encodeURIComponent(lineID)}/cellular/messages`, undefined, {}, 40000)
    : j('GET', `/v1/messages?line_id=${encodeURIComponent(lineID)}&limit=100`),
	messageHistoryV1: (lineID, transport) => j('GET', `/v1/messages?line_id=${encodeURIComponent(lineID)}&transport=${encodeURIComponent(transport)}&limit=100`),
	messageConversationsV1: (lineID, transport) => j('GET', `/v1/messages/conversations?line_id=${encodeURIComponent(lineID)}&transport=${encodeURIComponent(transport)}`),
	allMessageConversationsV1: () => j('GET', '/v1/messages/conversations?all=true'),
	messagePageV1: (lineID, transport, peer, before = '') => j('GET', `/v1/messages?page=true&line_id=${encodeURIComponent(lineID)}&transport=${encodeURIComponent(transport)}&peer=${encodeURIComponent(peer)}&before=${encodeURIComponent(before)}&limit=100`),
	deleteMessageHistoryV1: body => j('DELETE', '/v1/messages', body),
  sendMessageV1: (lineID, transport, body) => transport === 'cellular'
    ? j('POST', `/v1/lines/${encodeURIComponent(lineID)}/cellular/messages`, body, {}, 140000)
    : j('POST', `/v1/lines/${encodeURIComponent(lineID)}/vowifi/messages/send`, body, {}, 140000),
  euiccs: () => j('GET', '/v1/euiccs'),
  euiccNotificationArchives: eid => j('GET', `/v1/euiccs/${encodeURIComponent(eid)}/notification-archives`),
  euiccRecoveryCodes: (eid,iccid,body) => j('POST', `/v1/euiccs/${encodeURIComponent(eid)}/profiles/${encodeURIComponent(iccid)}/recovery-codes`,body),
  euiccDeletions: eid => j('GET', `/v1/euiccs/${encodeURIComponent(eid)}/deletions`),
  deleteEuiccProfile: (eid,iccid,body) => j('POST', `/v1/euiccs/${encodeURIComponent(eid)}/profiles/${encodeURIComponent(iccid)}/delete`,body,{},130000),
  recoverEuiccDeletion: (eid,operation) => j('POST', `/v1/euiccs/${encodeURIComponent(eid)}/deletions/${encodeURIComponent(operation)}/recover`,{}, {},130000),
  replayEuiccNotificationArchive: (eid,sequence,body) => j('POST', `/v1/euiccs/${encodeURIComponent(eid)}/notifications/${sequence}/replay`,body,{},130000),
  softDeleteEuiccProfile: (eid,iccid,body) => j('POST', `/v1/euiccs/${encodeURIComponent(eid)}/profiles/${encodeURIComponent(iccid)}/soft-delete`, body, {}, 130000),
  euiccSoftDeleteRecord: (eid,iccid) => j('GET', `/v1/euiccs/${encodeURIComponent(eid)}/profiles/${encodeURIComponent(iccid)}/soft-delete`),
  refreshEuiccInventory: eid => j('POST',`/v1/euiccs/${encodeURIComponent(eid)}/refresh`,{operation_id:operationID('react-euicc-read')}),
  mutateEuiccProfile: (eid, iccid, action, body) => j('POST',
    `/v1/euiccs/${encodeURIComponent(eid)}/profiles/${encodeURIComponent(iccid)}/${encodeURIComponent(action)}`,
    body, {}, 130000),
  startEuiccDownload: (eid, body) => j('POST', `/v1/euiccs/${encodeURIComponent(eid)}/downloads`, body, {}, 130000),
  euiccDownloadStatus: (eid, operationIDValue) => j('GET',
    `/v1/euiccs/${encodeURIComponent(eid)}/downloads/${encodeURIComponent(operationIDValue)}`),
  cancelEuiccDownload: (eid, operationIDValue) => j('POST',
    `/v1/euiccs/${encodeURIComponent(eid)}/downloads/${encodeURIComponent(operationIDValue)}/cancel`, {}),
  discoverEuicc: (eid, body) => j('POST', `/v1/euiccs/${encodeURIComponent(eid)}/discovery`, body, {}, 130000),
  euiccNotifications: eid => j('GET', `/v1/euiccs/${encodeURIComponent(eid)}/notifications`, undefined, {}, 130000),
  lineAvailability: lineID => j('GET', `/v1/lines/${encodeURIComponent(lineID)}/availability`),
  deliverEuiccNotification: (eid, sequence, body) => j('POST',
    `/v1/euiccs/${encodeURIComponent(eid)}/notifications/${encodeURIComponent(sequence)}/deliver`, body, {}, 130000),
  removeEuiccNotification: (eid, sequence, body) => j('POST',
    `/v1/euiccs/${encodeURIComponent(eid)}/notifications/${encodeURIComponent(sequence)}/remove`, body, {}, 130000),
  createCallMediaLease: (mode, body) => j('POST',
    mode === 'cellular' ? '/v1/cellular/media/leases' : '/v1/media/leases', body),
  releaseCallMediaLease: (mode, sessionID) => j('DELETE',
    mode === 'cellular' ? '/v1/cellular/media/leases' : '/v1/media/leases', { session_id: sessionID }),
  createCallAdmission: body => j('POST', '/v1/calls/admissions', body, {}, 30000),
  getCallAdmission: admissionID => j('GET', `/v1/calls/admissions/${encodeURIComponent(admissionID)}`),
  commitCallAdmission: (admissionID, body) => j('POST', `/v1/calls/admissions/${encodeURIComponent(admissionID)}/commit`, body, {}, 45000),
  callAdmissionAction: (admissionID, body) => j('POST', `/v1/calls/admissions/${encodeURIComponent(admissionID)}/actions`, body, {}, 45000),
  releaseCallAdmission: admissionID => j('DELETE', `/v1/calls/admissions/${encodeURIComponent(admissionID)}`),
  callTransportStatus: (lineID, mode) => j('GET', mode === 'cellular'
    ? `/v1/lines/${encodeURIComponent(lineID)}/cellular/calls/status`
    : `/v1/lines/${encodeURIComponent(lineID)}/vowifi/status`),
  startCallV1: (call, incoming = false) => {
    const cellular = call.mode === 'cellular'
    const path = cellular
      ? `/v1/lines/${encodeURIComponent(call.line_id)}/cellular/calls/${incoming ? 'answer' : 'start'}`
      : `/v1/lines/${encodeURIComponent(call.line_id)}/vowifi/${incoming ? 'calls/incoming/answer' : 'calls/start'}`
    let body
    if (cellular && incoming) body = {
      operation_id: call.start_operation_id, session_id: call.lease?.session_id,
      incoming_event_id: call.incoming.incoming_event_id, expected_card_id: call.expected_card_id,
      sim_session_generation: call.incoming.sim_session_generation,
      native_call_index: call.incoming.native_call_index, call_occurrence: call.incoming.occurrence,
    }
    else if (cellular) body = {
      operation_id: call.start_operation_id, session_id: call.lease?.session_id,
      callee: call.callee, expected_card_id: call.expected_card_id,
    }
    else if (incoming) body = {
      operation_id: call.start_operation_id, call_id: call.call_id,
      media_session_id: call.lease?.session_id, media_buffer_ms: call.buffer_ms,
    }
    else body = {
      operation_id: call.start_operation_id, call_id: call.call_id,
      media_session_id: call.lease?.session_id, callee: call.callee,
      media_buffer_ms: call.buffer_ms, expected_card_id: call.expected_card_id,
    }
    return j('POST', path, body, {}, call.mode === 'vowifi' && !incoming ? 210000 : 45000)
  },
  hangupCallV1: call => j('POST', call.mode === 'cellular'
    ? `/v1/lines/${encodeURIComponent(call.line_id)}/cellular/calls/hangup`
    : `/v1/lines/${encodeURIComponent(call.line_id)}/vowifi/calls/end`,
  call.mode === 'cellular'
    ? { operation_id: call.end_operation_id, session_id: call.lease?.session_id }
    : { operation_id: call.end_operation_id, call_id: call.call_id, reason_code: 'user_hangup' }, {}, 45000),
  callDTMFV1: (call, signal) => j('POST', call.mode === 'cellular'
    ? `/v1/lines/${encodeURIComponent(call.line_id)}/cellular/calls/dtmf`
    : `/v1/lines/${encodeURIComponent(call.line_id)}/vowifi/calls/dtmf`,
  call.mode === 'cellular'
    ? { operation_id: operationID('react-cellular-dtmf'), session_id: call.lease?.session_id, signal }
    : { operation_id: operationID('react-vowifi-dtmf'), call_id: call.call_id, signal, duration_ms: 160 }),
  rejectIncomingCallV1: (lineID, mode, call) => j('POST', mode === 'cellular'
    ? `/v1/lines/${encodeURIComponent(lineID)}/cellular/calls/reject`
    : `/v1/lines/${encodeURIComponent(lineID)}/vowifi/calls/incoming/reject`,
  mode === 'cellular' ? {
    operation_id: operationID('react-cellular-incoming-reject'),
    incoming_event_id: call.incoming_event_id, expected_card_id: call.card_id,
    sim_session_generation: call.sim_session_generation,
    native_call_index: call.native_call_index, call_occurrence: call.occurrence,
  } : { operation_id: operationID('react-vowifi-incoming-reject'), call_id: call.call_id, reason_code: 'user_rejected' }),
  callHistoryV1: (lineID, transport) => j('GET', `/v1/calls?limit=100&line_id=${encodeURIComponent(lineID || '')}&transport=${encodeURIComponent(transport || '')}`),
  deleteCallHistoryV1: ids => j('DELETE', '/v1/calls', { ids }),
  clearCallHistoryV1: (lineID, transport = '') => j('DELETE', '/v1/calls', { line_id:String(lineID), transport, all:true }),
  catalogLines: (includeDeleted = false) => j('GET', `/v1/catalog/lines${includeDeleted ? '?include_deleted=true' : ''}`),
  saveProviderDefaults: (defaults,revision) => j('PUT','/v1/catalog/defaults',defaults,{'If-Match':`"${Number(revision)}"`}),
  saveCatalogLine: (line, revision) => j('PUT', `/v1/catalog/lines/${encodeURIComponent(line.id)}`,
    line, { 'If-Match': `"${Number(revision)}"` }),
  softDeleteCatalogLine: (lineID, revision) => j('POST', `/v1/catalog/lines/${encodeURIComponent(lineID)}/soft-delete`,
    {}, { 'If-Match': `"${Number(revision)}"` }),
  restoreCatalogLine: (lineID, revision) => j('POST', `/v1/catalog/lines/${encodeURIComponent(lineID)}/restore`,
    {}, { 'If-Match': `"${Number(revision)}"` }),
  permanentlyDeleteCatalogLine: (lineID, revision, operationIDValue, deleteHistory = true) => j('POST',
    `/v1/catalog/lines/${encodeURIComponent(lineID)}/permanent-delete`,
    { schema_version: 1, operation_id: operationIDValue, delete_history: deleteHistory }, { 'If-Match': `"${Number(revision)}"` }),
  lineCandidates: () => j('GET', '/v1/line-candidates'),
  simPIN: command => j('POST', '/v1/sim-pin', command),
  operationStatus: operationIDValue => j('GET', `/v1/operations/${encodeURIComponent(operationIDValue)}`),
  claimLineCandidate: (candidateID, name, revision, operationIDValue = operationID('react-line-claim')) => j('POST',
    `/v1/line-candidates/${encodeURIComponent(candidateID)}/claim`,
    { schema_version: 1, operation_id: operationIDValue, name: String(name || '').trim() }, { 'If-Match': `"${Number(revision)}"` }),
  providerApplyStatus: () => j('GET', '/v1/system/provider-config'),
  applyProviderConfig: (revision, onlyAddLineID = '') => j('POST', '/v1/system/provider-config', {
    schema_version: 1, catalog_revision: Number(revision),
    ...(onlyAddLineID ? {only_add_line_id:String(onlyAddLineID)} : {}),
  }, {}, 140000),
  rawModemBinding: lineID => j('GET', `/v1/lines/${encodeURIComponent(lineID)}/raw-modem`),
  saveRawModemBinding: (lineID, body) => j('PUT', `/v1/lines/${encodeURIComponent(lineID)}/raw-modem`, body),
  testEgress: (country, checkPublicIP = false) => j('POST', `/v1/egress/exits/${encodeURIComponent(String(country).toLowerCase())}/test`, checkPublicIP === true ? { check_public_ip: true } : {}),
  systemRuntime: () => j('GET', '/v1/system/runtime'),
  adminAudit: () => j('GET', '/v1/system/audit'),
  systemStatus: async () => {
    const [status, runtime] = await Promise.all([
      j('GET', '/v1/system/status'), j('GET', '/v1/system/runtime'),
    ])
    return { ...status, ...runtime, version: runtime.build_version || runtime.module_version || '',
      repository_url: 'https://github.com/lovitus/mdd-sim-gateway', runtime }
  },
  diagnosticsV1: () => j('GET', '/v1/diagnostics'),
  advancedDiagnosticRead: resource => {
    const paths = { diagnostics: '/v1/diagnostics', runtime: '/v1/system/runtime', components: '/v1/system/provider-config', exits: '/v1/egress/exits' }
    if (!Object.hasOwn(paths, resource)) return Promise.reject(new Error('diagnostic_resource_invalid'))
    return j('GET', paths[resource], undefined, {}, 15000)
  },
  lineDiagnosticLogs: (lineID, limit = 200) => j('GET',
    `/v1/diagnostics/lines/${encodeURIComponent(lineID)}/logs?limit=${Number(limit)}`),
  lineDiagnosticExportURL: (lineID, limit = 500) => `${base}/v1/diagnostics/lines/${encodeURIComponent(lineID)}/logs/export?limit=${Number(limit)}`,
  lineFactsV1: async lineID => {
    const snapshot = await j('GET', '/v1/diagnostics')
    const projection = (snapshot.lines || []).find(item => String(item.line_id) === String(lineID))
    if (!projection) throw Object.assign(new Error('line_diagnostics_not_found'), { status: 404, code: 'line_diagnostics_not_found' })
    const facts = Object.fromEntries((projection.facts || []).map(fact => [fact.layer, { ...fact, state: fact.condition }]))
    const blockers = Object.values(facts).filter(fact => ['blocked', 'failed'].includes(fact.state)).map(fact => fact.layer)
    const unknown = Object.values(facts).filter(fact => !fact.fresh || fact.state === 'unknown').map(fact => fact.layer)
    const firstProblem = Object.values(facts).find(fact => ['blocked', 'failed'].includes(fact.state))
    return { facts, summary: { state: firstProblem ? 'blocked' : unknown.length ? 'unknown' : 'ready', code: firstProblem?.code || (unknown.length ? 'facts_incomplete' : 'typed_diagnostics_ready'), blockers, unknown }, raw: projection }
  },
})


export function connectWs(onMsg, onAuthLost) {
  let ws, alive = true
  let connectionGeneration = 0
  const open = () => {
    // The marker lets the server distinguish clients that understand the 4401 close code
    // from an already-open pre-upgrade tab that would otherwise reconnect forever.
    // Authentication is the existing same-origin HttpOnly cookie. Never place the session
    // token in a URL where proxies, access logs and browser history can retain it.
    ws = new WebSocket(controlWsUrl())
    ws.onopen = () => {
      connectionGeneration += 1
      onMsg({ type: 'ws-lifecycle', event: 'open', connection_generation: connectionGeneration })
    }
    ws.onmessage = (e) => {
      try {
        const message = JSON.parse(e.data)
        if (message?.type === 'browser.snapshot') {
          latestGoSnapshot = mapBrowserSnapshot(message, latestGoSnapshot)
          onMsg({ type: 'go.snapshot', snapshot: latestGoSnapshot, raw: message })
          return
        }
        if (message?.type === 'browser.heartbeat') {
          if (latestGoSnapshot) {
            latestGoSnapshot = { ...latestGoSnapshot, at: message.at || latestGoSnapshot.at }
          }
          onMsg({ type: 'go.heartbeat', at: message.at, raw: message })
          return
        }
        onMsg(message)
      } catch {}
    }
    ws.onclose = (event) => {
      onMsg({ type: 'ws-lifecycle', event: 'close', connection_generation: connectionGeneration })
      if (event.code === 4401) {
        alive = false
        onAuthLost?.()
        return
      }
      if (alive) setTimeout(open, 2000)
    }
    ws.onerror = () => { try { ws.close() } catch {} }
  }
  open()
  return () => { alive = false; try { ws.close() } catch {} }
}

export function controlWsUrl() {
  const proto = location.protocol === 'https:' ? 'wss' : 'ws'
  return `${proto}://${location.host}${getBasePrefix()}/v1/browser/ws?auth_close=1`
}
