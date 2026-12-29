// Phase 4 durable multi-user principal, capability gating, principal-scoped
// storage keys, and structured policy error formatting (pure JS, browser + test).

export const OWNER_VIEWS = [
  'overview',
  'devices',
  'imeis',
  'calls',
  'messages',
  'esim',
  'egress',
  'notifications',
  'settings',
  'diagnostics',
]

export const MEMBER_ALLOWED_VIEWS = ['overview', 'calls', 'messages']

export function normalizePrincipalState(raw) {
  if (!raw || typeof raw !== 'object') {
    return {
      configured: true,
      authenticated: false,
      username: '',
      account_id: '',
      principal_id: '',
      role: '',
      grant_revision: 0,
      csrf: '',
      token: '',
    }
  }
  const authenticated = raw.authenticated === true
  const rawRole = String(raw.role || '').trim().toLowerCase()
  let role = ''
  if (rawRole === 'owner' || rawRole === 'member') {
    role = rawRole
  } else if (authenticated && !raw.role && !raw.principal_id) {
    // Backward compatibility with legacy single-admin servers that omit role/principal_id.
    role = 'owner'
  }
  return {
    configured: raw.configured !== false,
    authenticated,
    username: String(raw.username || '').trim(),
    account_id: String(raw.account_id || (authenticated ? 'default' : '')).trim(),
    principal_id: String(raw.principal_id || (authenticated && role === 'owner' ? 'owner' : '')).trim(),
    role,
    grant_revision: Number(raw.grant_revision || 0) || 0,
    csrf: String(raw.csrf || ''),
    token: String(raw.token || ''),
  }
}

export function isOwnerRole(authOrRole) {
  const role = typeof authOrRole === 'string' ? authOrRole : authOrRole?.role
  return String(role || '').trim().toLowerCase() === 'owner'
}

export function isMemberRole(authOrRole) {
  const role = typeof authOrRole === 'string' ? authOrRole : authOrRole?.role
  return String(role || '').trim().toLowerCase() === 'member'
}

export function allowedViewsForRole(authOrRole) {
  if (isOwnerRole(authOrRole)) return OWNER_VIEWS
  if (isMemberRole(authOrRole)) return MEMBER_ALLOWED_VIEWS
  // Fail closed for unrecognized roles.
  return ['overview']
}

export function clampViewForRole(view, authOrRole) {
  const allowed = allowedViewsForRole(authOrRole)
  const clean = String(view || '').trim().toLowerCase()
  return allowed.includes(clean) ? clean : 'overview'
}

export function resolveLineCapabilities(line, authOrRole) {
  if (isOwnerRole(authOrRole)) {
    return {
      view_availability: true,
      dial_outbound: true,
      receive_incoming_ring: true,
      answer_incoming: true,
      send_sms: true,
      read_received_sms: true,
      view_history: 'line_all',
      media_privacy_policy: String(line?.media_privacy_policy || 'direct_allowed') || 'direct_allowed',
    }
  }
  const caps = line?.capabilities || line?.go_projection?.capabilities || line?.go_line?.capabilities || null
  if (!caps || typeof caps !== 'object') {
    // Fail closed when member line projection omits explicit capabilities.
    return {
      view_availability: false,
      dial_outbound: false,
      receive_incoming_ring: false,
      answer_incoming: false,
      send_sms: false,
      read_received_sms: false,
      view_history: 'own_only',
      media_privacy_policy: 'relay_only',
    }
  }
  const policy = String(caps.media_privacy_policy || line?.media_privacy_policy || 'relay_only').trim().toLowerCase()
  return {
    view_availability: caps.view_availability === true,
    dial_outbound: caps.dial_outbound === true,
    receive_incoming_ring: caps.receive_incoming_ring === true,
    answer_incoming: caps.answer_incoming === true,
    send_sms: caps.send_sms === true,
    read_received_sms: caps.read_received_sms === true,
    view_history: caps.view_history === 'line_all' ? 'line_all' : 'own_only',
    media_privacy_policy: policy === 'direct_allowed' ? 'direct_allowed' : 'relay_only',
  }
}

export function isSendOnlySMSLine(line, authOrRole) {
  if (!line || isOwnerRole(authOrRole)) return false
  const caps = resolveLineCapabilities(line, authOrRole)
  return caps.send_sms === true && caps.read_received_sms !== true
}

export function principalStorageScope(authState, origin = '') {
  const resolvedOrigin = String(
    origin || (typeof window !== 'undefined' && window.location?.origin) || 'local',
  ).trim()
  const account = String(authState?.account_id || 'default').trim() || 'default'
  const principal = String(authState?.principal_id || authState?.username || 'owner').trim() || 'owner'
  return `${resolvedOrigin}|${account}|${principal}`
}

const NOT_DISPATCHED_ERROR_CODES = new Set([
  'destination_rejected',
  'quota_exceeded',
  'grant_revoked',
  'media_privacy_policy_required',
  'owner_required',
  'host_only',
])

export function isDefinitiveNotDispatchedError(err) {
  if (!err || typeof err !== 'object') return false
  const data = err.data && typeof err.data === 'object' ? err.data : {}
  const code = String(err.code || data.code || '').trim().toLowerCase()
  if (data.dispatch_state === 'not_dispatched' || data.dispatched === false || err.not_dispatched === true) {
    return true
  }
  return NOT_DISPATCHED_ERROR_CODES.has(code)
}

export function formatStructuredPolicyError(err, t = value => value) {
  if (!err) return ''
  const data = err.data && typeof err.data === 'object' ? err.data : {}
  const code = String(err.code || data.code || '').trim().toLowerCase()

  if (code === 'destination_rejected') {
    const parts = [
      data.dest_country ? `${t('Country')}: ${String(data.dest_country).toUpperCase()}` : '',
      data.number_class ? `${t('Class')}: ${data.number_class}` : '',
      data.reason ? `${t('Reason')}: ${data.reason}` : '',
      data.normalized_e164 ? `${data.normalized_e164}` : '',
    ].filter(Boolean)
    return `${t('Destination blocked by number policy (not sent)')}${parts.length ? ` — ${parts.join(' · ')}` : ''}`
  }

  if (code === 'quota_exceeded') {
    const windowLabel = data.window || err.window || 'monthly'
    const metricLabel = data.metric || err.metric || 'quota'
    const used = data.used ?? err.used
    const limit = data.limit ?? err.limit
    const resetsAt = data.resets_at || err.resets_at
    const ratio = (used !== undefined && limit !== undefined) ? `${used}/${limit}` : ''
    const resetText = resetsAt ? `${t('Resets at')}: ${new Date(resetsAt).toLocaleString()}` : ''
    const detail = [windowLabel, metricLabel, ratio, resetText].filter(Boolean).join(' · ')
    return `${t('Usage quota exceeded (not sent)')}${detail ? ` — ${detail}` : ''}`
  }

  if (code === 'grant_revoked') {
    const cap = data.capability || err.capability || ''
    const lineID = data.line_id || err.line_id || ''
    const detail = [lineID, cap].filter(Boolean).join(' · ')
    return `${t('Access to this line or capability has been revoked by the owner')}${detail ? ` (${detail})` : ''}`
  }

  if (code === 'media_privacy_policy_required') {
    return t('Direct peer media is blocked by policy; TURN relay-only media is required')
  }

  if (code === 'owner_required') {
    return t('This action requires line owner privileges')
  }

  return String(err.message || code || 'Request failed')
}
