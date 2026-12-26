import { runtimeHealthView } from './runtimeHealth.js'
const ACTIVE_DATA_STATES = new Set(['active', 'connected', 'ready', 'up'])
const STARTING_DATA_STATES = new Set(['starting', 'connecting', 'preparing'])
const STOPPING_DATA_STATES = new Set(['stopping', 'disconnecting', 'cleanup'])

function text(value) {
  return value == null ? '' : String(value)
}

function byID(values, field = 'id') {
  return new Map((Array.isArray(values) ? values : []).map(value => [text(value?.[field]), value]))
}

export function operationID(prefix = 'ui') {
  const random = globalThis.crypto?.randomUUID?.() ||
    `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`
  return `${prefix}-${random}`
}

export function euiccProfileInventory(euicc) {
  const profiles = Array.isArray(euicc?.profiles) ? euicc.profiles : []
  const available = euicc?.profiles_available === true
  return { available, profiles, count: available ? profiles.length : null }
}

export function factsByLayer(projection) {
  const result = {}
  for (const fact of projection?.facts || []) {
    if (!fact?.layer) continue
    result[fact.layer] = {
      ...fact,
      state: fact.condition || 'unknown',
    }
  }
  return result
}

function factSummary(projection) {
  const facts = factsByLayer(projection)
  const operations = projection?.operations || {}
  if (operations.vowifi_call?.ready || operations.vowifi_sms?.ready) {
    return { state: 'ready', code: 'vowifi_operation_ready', blockers: [], unknown: [] }
  }
  const all = Object.values(facts)
  const current = all.filter(fact => fact.fresh)
  const unknown = all.filter(fact => !fact.fresh || fact.state === 'unknown').map(fact => fact.layer)
  const failed = current.find(fact => ['failed', 'blocked'].includes(fact.state))
  if (failed) {
    return { state: 'blocked', code: failed.code || `${failed.layer}_blocked`,
      blockers: [failed.layer], unknown }
  }
  const degraded = current.find(fact => ['degraded', 'backoff'].includes(fact.state))
  if (degraded) {
    return { state: 'degraded', code: degraded.code || `${degraded.layer}_degraded`,
      blockers: [degraded.layer], unknown }
  }
  const starting = current.find(fact => fact.state === 'starting')
  if (starting) {
    return { state: 'degraded', code: starting.code || `${starting.layer}_starting`,
      blockers: [], unknown }
  }
  return { state: 'unknown', code: unknown.length ? 'facts_incomplete' : 'operation_not_ready',
    blockers: [], unknown }
}

export function isHostOnlyLine(line) {
  if (!line || typeof line !== 'object') return false
  const management = text(line.management || line.go_line?.management || line.go_projection?.management).trim().toLowerCase()
  const executionMode = text(line.execution_mode || line.go_line?.execution_mode || line.go_projection?.execution_mode).trim().toLowerCase()
  return management === 'host_only' || executionMode === 'agent_hosted'
}

export function isHostedLine(line) {
  return isHostOnlyLine(line)
}

export function isPhoneLinkHostedLine(line) {
  if (!isHostedLine(line)) return false
  const providerKind = text(line?.provider_kind || line?.go_projection?.provider_kind || line?.go_line?.provider_kind || line?.voice_route?.provider_kind).trim().toLowerCase()
  return providerKind === 'phonelink_internal_sim'
}

export function hostedLineLabel(line, agents = []) {
  const direct = text(line?.host_label || line?.go_projection?.host_label || line?.go_line?.host_label).trim()
  if (direct) return direct
  const hostAgentID = text(line?.host_agent_id || line?.go_projection?.host_agent_id || line?.go_line?.host_agent_id).trim()
  if (hostAgentID && Array.isArray(agents)) {
    const agent = agents.find(item => text(item?.agent_id || item?.id) === hostAgentID)
    const label = text(agent?.label || agent?.meta?.hostname || agent?.topology?.host?.hostname).trim()
    if (label) return label
  }
  return hostAgentID || 'Agent'
}

function lineStatus(projection, line = null, voiceRoute = null) {
  const executionMode = text(projection?.execution_mode || line?.execution_mode || voiceRoute?.execution_kind).trim().toLowerCase()
  const management = text(projection?.management || line?.management || voiceRoute?.management_mode).trim().toLowerCase()
  const hosted = executionMode === 'agent_hosted' || management === 'host_only'
  const presence = text(projection?.presence_state || line?.presence_state || voiceRoute?.presence_state).trim().toLowerCase()
  const quarantined = voiceRoute?.quarantined === true || projection?.quarantined === true
  const blocking = text(
    (quarantined ? 'hosted_line_quarantined' : '') ||
    voiceRoute?.blocking_reason ||
    projection?.blocking_reason ||
    line?.blocking_reason
  ).trim()
  const smsReady = projection?.sms_ready === true || projection?.operations?.vowifi_sms?.ready === true
  const voiceReady = !quarantined && (voiceRoute?.voice_ready === true || projection?.voice_ready === true || projection?.operations?.vowifi_call?.ready === true)
  if (hosted) {
    if (presence === 'conflict' || blocking.toLowerCase().includes('conflict')) {
      return {
        state: 'ERROR',
        label: blocking || 'card_identity_ambiguous',
        reason: blocking || 'Duplicate ICCID conflict',
        activity: { current: blocking || 'conflict', next: '' },
      }
    }
    if (quarantined) {
      return {
        state: 'DEGRADED',
        label: 'hosted_line_quarantined',
        reason: 'Termination reconciliation in progress',
        activity: { current: 'hosted_line_quarantined', next: '' },
      }
    }
    if (presence === 'offline' || blocking.toLowerCase() === 'host_offline') {
      return {
        state: 'STOPPED',
        label: blocking || 'host_offline',
        reason: blocking || 'Host offline',
        activity: { current: blocking || 'host_offline', next: '' },
      }
    }
    if (smsReady || voiceReady) {
      return {
        state: 'OK',
        label: 'hosted_ready',
        reason: '',
        activity: { current: 'hosted_ready', next: '' },
      }
    }
    return {
      state: blocking ? 'DEGRADED' : 'STOPPED',
      label: blocking || 'hosted_unavailable',
      reason: blocking || '',
      activity: { current: blocking || 'hosted_unavailable', next: '' },
    }
  }
  const facts = factsByLayer(projection)
  const summary = factSummary(projection)
  const runtime = facts.vowifi_runtime
  const state = summary.state === 'ready' ? 'OK'
    : runtime?.state === 'starting' ? 'STARTING'
      : runtime?.state === 'inactive' ? 'STOPPED'
        : summary.state === 'blocked' ? 'ERROR' : 'DEGRADED'
  return {
    state,
    label: summary.code,
    reason: runtime?.detail || Object.values(facts).find(fact => fact.detail)?.detail || '',
    activity: {
      current: runtime?.code || summary.code,
      next: runtime?.state === 'backoff' ? 'automatic_retry' : '',
    },
  }
}

export function mapCatalogLine(line, projection, voiceRoute = null) {
  const facts = factsByLayer(projection)
  const summary = factSummary(projection)
  const rawMode = text(projection?.execution_mode || line?.execution_mode || voiceRoute?.execution_kind).trim().toLowerCase()
  const rawMgmt = text(projection?.management || line?.management || voiceRoute?.management_mode).trim().toLowerCase()
  const hosted = rawMode === 'agent_hosted' || rawMgmt === 'host_only'
  const executionMode = hosted ? 'agent_hosted' : (rawMode || 'core_managed')
  const management = hosted ? 'host_only' : (rawMgmt || 'core_managed')
  const providerKind = text(voiceRoute?.provider_kind || projection?.provider_kind || line?.provider_kind).trim()
  const hostAgentID = text(voiceRoute?.host_agent_id || projection?.host_agent_id || line?.host_agent_id).trim()
  const hostLabel = text(voiceRoute?.host_label || projection?.host_label || line?.host_label).trim()
  const presenceState = text(voiceRoute?.presence_state || projection?.presence_state || line?.presence_state).trim()
  const quarantined = voiceRoute?.quarantined === true || projection?.quarantined === true
  const blockingReason = text(
    (quarantined ? 'hosted_line_quarantined' : '') ||
    voiceRoute?.blocking_reason ||
    projection?.blocking_reason ||
    line?.blocking_reason
  ).trim()
  const executionRevision = Math.max(
    Number(voiceRoute?.execution_revision || 0) || 0,
    Number(projection?.execution_revision || line?.execution_revision || 0) || 0,
  )
  const msisdn = text(projection?.msisdn || line?.msisdn || line?.sim?.msisdn)
  const rawOps = projection?.operations || {}
  const smsReadyExplicit = typeof projection?.sms_ready === 'boolean'
    ? projection.sms_ready
    : (typeof line?.sms_ready === 'boolean' ? line.sms_ready : null)
  const smsReady = smsReadyExplicit !== null
    ? smsReadyExplicit
    : rawOps.vowifi_sms?.ready === true
  const voiceReadyExplicit = typeof voiceRoute?.voice_ready === 'boolean'
    ? voiceRoute.voice_ready
    : (typeof projection?.voice_ready === 'boolean'
      ? projection.voice_ready
      : (typeof line?.voice_ready === 'boolean' ? line.voice_ready : null))
  const voiceReady = !quarantined && presenceState !== 'offline' && presenceState !== 'conflict' && (
    voiceReadyExplicit !== null ? voiceReadyExplicit : rawOps.vowifi_call?.ready === true
  )
  const operations = hosted
    ? {
      ...rawOps,
      vowifi_sms: rawOps.vowifi_sms || {
        ready: smsReady && presenceState !== 'offline' && presenceState !== 'conflict',
        code: blockingReason || (smsReady ? 'ready' : 'unavailable'),
      },
      vowifi_call: {
        ...(rawOps.vowifi_call || {}),
        ready: voiceReady,
        code: blockingReason || (voiceReady ? 'ready' : 'unavailable'),
      },
    }
    : rawOps
  const grantID = text(projection?.grant_id || line?.grant_id).trim()
  const rawCaps = projection?.capabilities || line?.capabilities || null
  const mediaPrivacyPolicy = text(
    projection?.media_privacy_policy ||
    rawCaps?.media_privacy_policy ||
    line?.media_privacy_policy ||
    '',
  ).trim().toLowerCase()
  return {
    id: text(line?.id),
    name: line?.name || text(line?.id),
    enabled: line?.enabled === true,
    provisioning_state: line?.hardware_provision_state === 'draft' ? 'draft' : 'ready',
    execution_mode: executionMode,
    management,
    provider_kind: providerKind,
    host_agent_id: hostAgentID,
    host_label: hostLabel,
    presence_state: presenceState,
    ...(grantID ? { grant_id: grantID } : {}),
    ...(rawCaps && typeof rawCaps === 'object' ? { capabilities: { ...rawCaps } } : {}),
    ...(mediaPrivacyPolicy ? { media_privacy_policy: mediaPrivacyPolicy } : {}),
    sms_ready: smsReady && presenceState !== 'offline' && presenceState !== 'conflict',
    voice_ready: voiceReady,
    quarantined,
    blocking_reason: blockingReason,
    execution_revision: executionRevision,
    voice_route: voiceRoute || null,
    signaling_url: text(voiceRoute?.signaling_url),
    transport_tiers: Array.isArray(voiceRoute?.transport_tiers) ? [...voiceRoute.transport_tiers] : [],
    iccid: text(line?.card_id),
    card_id: text(line?.card_id),
    imsi: text(line?.sim?.imsi),
    mcc: text(line?.sim?.mcc),
    mnc: text(line?.sim?.mnc),
    imei: text(line?.sim?.imei),
    msisdn,
    number: msisdn,
    smsc: text(line?.sim?.smsc),
    proxy_country: text(line?.network?.egress_country),
    proxy_country_effective: text(line?.network?.egress_country),
    network: line?.network || {},
    ims: line?.ims || {},
    operations,
    facts: { facts, summary, raw: projection || null },
    status: lineStatus(projection, line, voiceRoute),
    runtime_health: runtimeHealthView(projection),
    go_line: line,
    go_projection: projection || null,
  }
}

function exactEndpoint(device) {
  const values = (device?.endpoints || []).filter(endpoint =>
    endpoint?.association === 'exact' && endpoint?.operation_candidate === true && endpoint?.line?.id)
  const ids = new Set(values.map(endpoint => text(endpoint.line.id)))
  return ids.size === 1 ? values[0] : null
}

function modemFor(device) {
  return device?.modem || device?.raw?.imported_modem || null
}

function dataState(modem, policy) {
  const value = text(modem?.network?.data).toLowerCase()
  if (ACTIVE_DATA_STATES.has(value)) return 'on'
  if (STARTING_DATA_STATES.has(value)) return 'starting'
  if (STOPPING_DATA_STATES.has(value)) return 'stopping'
  if (modem?.network?.data_guard === 'failed' || policy?.state === 'failed') return 'error'
  if (policy?.state === 'backoff') return 'degraded'
  if (!value || value === 'unknown') return 'degraded'
  return 'off'
}

function vowifiState(projection, desired) {
  if (projection?.operations?.vowifi_call?.ready || projection?.operations?.vowifi_sms?.ready) return 'on'
  const facts = factsByLayer(projection)
  if (!desired || facts.vowifi_intent?.available === false && facts.vowifi_intent?.code === 'vowifi_disabled') return 'off'
  if (facts.vowifi_runtime?.state === 'starting') return 'starting'
  if (facts.vowifi_runtime?.state === 'failed' || facts.ims?.state === 'failed') return 'error'
  if (Object.values(facts).some(fact => ['degraded', 'backoff', 'blocked'].includes(fact.state))) return 'degraded'
  return 'starting'
}

function policyCapability(policy, key, actual, available) {
  return {
    desired: policy?.desired?.[key] === true,
    actual,
    available,
    requestable: available,
    reason: policy?.code || '',
  }
}

export function runtimeRekeyView(projection) {
  const fact=(projection?.facts || []).find(item=>item.layer==='vowifi_runtime')
  if (!fact?.fresh) return {}
  const values=Object.fromEntries(String(fact.detail || '').split(';').map(item=>item.split('=',2)).filter(item=>item.length===2))
  if (!/^\d{1,4}$/.test(values.rekey_minutes || '') || Number(values.rekey_minutes)>1440 || !['disabled','scheduled','retry_wait'].includes(values.rekey_state)) return {}
  return {rekey_minutes:Number(values.rekey_minutes),rekey_state:values.rekey_state,rekey_retry_at:values.rekey_retry_at || ''}
}

export function mapDevice(device, catalogLines = [], projections = [], egress = {}, agent = null) {
  const modem = modemFor(device)
  const endpoint = exactEndpoint(device)
  const lineID = text(endpoint?.line?.id)
  const catalog = byID(catalogLines)
  const projectionByLine = byID(projections, 'line_id')
  const line = catalog.get(lineID)
  const projection = projectionByLine.get(lineID)
  const policy = modem?.policy || null
  const adapted = !device?.observed_only && device?.kind === 'modem' && device?.mode === 'adapted' && !!modem
  const dataActual = adapted ? dataState(modem, policy) : 'unsupported'
  const flightActual = adapted ? (text(modem?.network?.software_radio).toLowerCase() === 'off' ? 'on' : 'off') : 'unsupported'
  const intent = factsByLayer(projection).vowifi_intent
  const vowifiDesired = intent ? intent.available === true : line?.enabled === true
  const liveExit = egress[text(line?.network?.egress_country).toLowerCase()] || null
	const sim = modem?.sim || device?.reader?.sim || {}
  const cardIDs = endpoint?.card_ids || []
  const iccid = text(sim.iccid || device?.reader?.card_id || (cardIDs.length === 1 ? cardIDs[0] : ''))
  // Historical attachment identity never grants a hardware operation. It may
  // still identify the one durable line whose stop intent the user can save.
  const rememberedLines = device?.observed_only && iccid ? catalogLines.filter(item =>
    !item.deleted && item.card_id === iccid && (device.endpoints || []).some(value =>
      value.association === 'exact' && value.line?.id === item.id && value.card_ids?.length === 1 && value.card_ids[0] === iccid)) : []
  const intentLine = line || (rememberedLines.length === 1 ? rememberedLines[0] : null)
  const intentProjection = intentLine ? projectionByLine.get(text(intentLine.id)) : null
  const savedIntent = factsByLayer(intentProjection).vowifi_intent
  const intentDesired = savedIntent ? savedIntent.available === true : intentLine?.enabled === true
  const msisdn = (Array.isArray(sim.msisdns) ? sim.msisdns.find(Boolean) : '') || line?.sim?.msisdn || ''
  const imei = text(modem?.equipment_id || line?.sim?.imei)
  const policyAvailable = adapted && !!policy && sim.state === 'ready'
	const borrowActual = policyAvailable ? (policy?.desired?.cellular_enabled ? 'on' : 'off') : 'unsupported'
  return {
    id: text(device?.id),
    agent_id: text(device?.agent_id),
    process_generation: text(device?.process_generation),
    name: modem?.model || modem?.manufacturer || device?.reader?.reader_name || 'Communication device',
    device_type: device?.kind === 'reader' ? 'reader' : 'modem',
    mode: device?.mode || '',
    present: device?.observed_only !== true,
    observed_only: device?.observed_only === true,
    observation_version: device?.observation_version || '',
    last_observed_at: device?.last_observed_at || '',
    presence_state: device?.presence_state || (device?.observed_only === true ? 'offline' : 'active'),
    previous_agent_id: text(device?.previous_agent_id),
    migrated_at: text(device?.migrated_at),
    confirmed_removed: device?.confirmed_removed === true,
    remote_modem: device?.kind === 'modem',
    reader: device?.reader?.reader_name || '',
    usb_port_path: text(device?.reader?.usb_port_path),
    usb_vendor_product: text(device?.reader?.usb_vendor_product),
    usb_serial: text(device?.reader?.usb_serial),
    usb_serial_verified: device?.reader?.usb_serial_verified === true,
    reader_sim_identity_supported: device?.kind === 'reader' && !device?.observed_only &&
      !!device?.process_generation && agent?.agent_id === device?.agent_id &&
      agent?.process_generation === device.process_generation
      ? ['reader-readback-v1','reader-sim-identity-v1'].every(feature => (agent.capabilities || []).includes(feature)) : null,
    stable_path: modem?.attachment_id || (device?.reader?.usb_port_path ? `${device.reader.reader_name} (${device.reader.usb_port_path})` : device?.reader?.reader_name) || device?.id || '',
    instance_id: lineID,
    execution_mode: line ? (isHostOnlyLine(line) ? 'agent_hosted' : (text(line.execution_mode) || 'core_managed')) : 'core_managed',
    management: line ? (isHostOnlyLine(line) ? 'host_only' : (text(line.management) || 'core_managed')) : 'core_managed',
    line_configuration: line ? {enabled:line.enabled === true, provisioning_state:line.hardware_provision_state || ''} : null,
    runtime_intent_target: intentLine ? {line_id:text(intentLine.id),card_id:intentLine.card_id} : null,
    endpoints: device?.endpoints || [],
    endpoint_ambiguous: !endpoint && (device?.endpoints || []).some(value => value?.line),
    sim: {
      present: device?.kind === 'reader' ? device?.reader?.card_present === true : sim.state !== 'absent',
      iccid,
      imsi: text(sim.imsi || line?.sim?.imsi),
      number: text(msisdn),
      name: line?.name || modem?.network?.operator_name || '',
		mcc: text(sim.mcc || line?.sim?.mcc),
      mnc: text(sim.mnc || ([2,3].includes(sim.mnc_length) && typeof sim.imsi==='string' && sim.imsi.length>=3+sim.mnc_length ? sim.imsi.slice(3,3+sim.mnc_length) : line?.sim?.mnc)),
		smsc: text(sim.smsc || line?.sim?.smsc),
      pin_state: text(sim.pin_state),
      pin_configured: sim.pin_configured === true,
      pin_attempts_remaining: sim.pin_attempts_remaining,
      apdu_available: modem?.at_control?.sim_apdu === true || device?.kind === 'reader',
    },
    imei,
    // ec620942 control/app/main.py::_masked_identifier, used by the copied hardware panel.
    imei_masked: imei ? '*'.repeat(Math.max(0, imei.length - 4)) + imei.slice(-4) : '',
    model: modem?.model || '',
    manufacturer: modem?.manufacturer || '',
    firmware: modem?.firmware || '',
    condition: device?.condition || '',
    condition_code: device?.code || '',
	capabilities: {
	  cellular: policyCapability(policy, 'cellular_enabled', borrowActual, policyAvailable),
	  connection: policyCapability(policy, 'connection_enabled', dataActual, policyAvailable && policy?.connection_available === true),
      flight: policyCapability(policy, 'flight_mode', flightActual, policyAvailable),
      roaming: policyCapability(policy, 'roaming_enabled', policyAvailable ? (policy?.desired?.roaming_enabled ? 'on' : 'off') : 'unsupported', policyAvailable),
      vowifi: {
        desired: intentDesired,
        actual: lineID ? vowifiState(projection, vowifiDesired) : intentLine ? (intentDesired ? 'degraded' : 'off') : 'unsupported',
        available: !!lineID,
        requestable: !!lineID,
        reason: factSummary(projection).code,
      },
      sms: {
        desired: true,
        actual: projection?.operations?.cellular_sms?.ready || projection?.operations?.vowifi_sms?.ready ? 'on' : 'degraded',
        available: !!lineID,
      },
      call: {
        desired: true,
        actual: projection?.operations?.cellular_call?.ready ? 'on' : 'off',
        available: projection?.operations?.cellular_call?.ready === true,
      },
    },
    ims_capabilities: {
      voice: { actual: projection?.operations?.vowifi_call?.ready || projection?.operations?.cellular_call?.ready ? 'on' : 'off' },
      sms: { actual: projection?.operations?.vowifi_sms?.ready || projection?.operations?.cellular_sms?.ready ? 'on' : 'off' },
      rcs: { actual: 'unsupported' },
    },
    cellular: adapted ? {
      interface: modem?.network?.interface || '',
      ip: modem?.network?.address || '',
      apn: modem?.network?.apn || '',
      rx_bytes: modem?.network?.counters_available === true ? modem.network.rx_bytes || 0 : null,
      tx_bytes: modem?.network?.counters_available === true ? modem.network.tx_bytes || 0 : null,
      registration: modem?.network?.registration || '',
      operator: modem?.network?.operator_name || modem?.network?.operator_id || '',
      signal: modem?.network?.signal_percent ?? null,
      profile: modem?.network?.profile || policy?.desired?.selected_profile || '',
      data_state: modem?.network?.data || '',
      data_guard: modem?.network?.data_guard || '',
      data_guard_detail: modem?.network?.data_guard_detail || '',
      data_lease: policy?.data_lease || null,
    } : null,
    vowifi: lineID ? { ...runtimeRekeyView(projection), health: runtimeHealthView(projection), ims: factsByLayer(projection).ims?.code || '', epdg: factsByLayer(projection).tunnel?.code || '' } : null,
    facts: projection ? { facts: factsByLayer(projection), summary: factSummary(projection), raw: projection } : null,
    status: projection ? lineStatus(projection) : null,
    egress: line ? {
      country: line.network?.egress_country || '',
      override: line.network?.egress_country || '',
      detected_country: '',
      available_countries: Object.keys(egress),
      node: liveExit?.node || '',
      ready: liveExit?.ready === true,
      error: liveExit?.error || '',
    } : null,
	policy_revision: Number(policy?.revision || 0),
	sms_diagnostics: adapted ? {
		service_center: sim.smsc || '',
		advisory: sim.sms_error ? [sim.sms_error] : (!sim.sms_configured ? ['cellular_sms_smsc_readback_missing'] : []),
		recovery: {
			refresh: { recommended: !!sim.sms_error || !sim.sms_configured, reason: sim.sms_error || '' },
			soft_restart: { available: (agent?.capabilities || []).includes('modem-recovery-v1'),
				recommended: !!sim.sms_error },
		},
	} : null,
	go_device: device,
  }
}

export function mapReaderCards(devices, euiccs = []) {
  const result = []
  const seenEIDs = new Set()
  let index = 0
  for (const device of devices || []) {
    if (device?.kind !== 'reader' || !device.reader) continue
    const reader = device.reader
    const eid = reader.euicc?.eid || reader.secure_elements?.[0]?.euicc?.eid || ''
    if (eid) seenEIDs.add(eid)
    for (const slot of reader.secure_elements || []) {
      if (slot?.euicc?.eid) seenEIDs.add(slot.euicc.eid)
    }
    result.push({
      index: index++,
      name: reader.reader_name,
      reader: reader.reader_name,
      usb_port_path: reader.usb_port_path || '',
      usb_vendor_product: reader.usb_vendor_product || '',
      usb_serial: reader.usb_serial || '',
      usb_serial_verified: reader.usb_serial_verified === true,
      present: !device.observed_only && reader.card_present === true,
      remote: device.observed_only === true,
      stale: device.observed_only === true,
      presence_state: device.presence_state || (device.observed_only ? 'offline' : 'active'),
      previous_agent_id: device.previous_agent_id || '',
      migrated_at: device.migrated_at || '',
      card_presence: device.observed_only ? 'unknown' : undefined,
      eid,
      iccid: reader.card_id || '',
      identity_state: reader.identity_state || '',
      sim: reader.sim || null,
      euicc: reader.euicc || null,
      secure_elements: reader.secure_elements || [],
      agent_id: device.agent_id || '',
      process_generation: device.process_generation || '',
      session_generation: reader.session_generation || '',
      last_observed_at: device.last_observed_at || '',
    })
  }
  for (const entry of euiccs || []) {
    const eid = entry?.euicc?.eid || ''
    if (!entry?.observed_only || !eid || seenEIDs.has(eid)) continue
    seenEIDs.add(eid)
    result.push({
      index: index++,
      name: entry.chip_label || entry.reader_name || `eUICC ${eid.slice(-6)}`,
      reader: entry.reader_name || `euicc:${eid}`,
      chip_label: entry.chip_label || '',
      usb_port_path: entry.usb_port_path || '',
      present: false,
      remote: true,
      stale: true,
      presence_state: entry.presence_state || 'offline',
      previous_agent_id: entry.previous_agent_id || '',
      migrated_at: entry.migrated_at || '',
      card_presence: 'unknown',
      eid,
      iccid: entry.card_id || '',
      identity_state: 'identified',
      sim: null,
      euicc: entry.euicc || null,
      secure_elements: entry.slot_id ? [{ slot_id: entry.slot_id, label: entry.slot_label || entry.slot_id, euicc: entry.euicc }] : [],
      agent_id: entry.agent_id || '',
      process_generation: '',
      session_generation: '',
      last_observed_at: entry.last_seen || '',
    })
  }
  return result
}

function egressMap(payload) {
  return Object.fromEntries((payload?.exits || []).map(exit => [text(exit.country).toLowerCase(), exit]))
}

export function mapGoSnapshot(input = {}) {
  const catalogLines = input.catalog?.lines || []
  const projections = input.lines || []
  const hostedExtras = Array.isArray(input.hosted_lines) ? input.hosted_lines : []
  const voiceRoutes = Array.isArray(input.voice_routes) ? input.voice_routes : []
  const hostedCalls = Array.isArray(input.hosted_calls) ? input.hosted_calls : []
  const hostedVoiceRouteByLine = new Map()
  for (const vr of voiceRoutes) {
    const lid = text(vr?.line_id)
    if (!lid) continue
    if (vr.execution_kind === 'agent_hosted') hostedVoiceRouteByLine.set(lid, vr)
    else if (!hostedVoiceRouteByLine.has(lid)) hostedVoiceRouteByLine.set(lid, vr)
  }
  const liveEgress = egressMap(input.egress)
  const removedCards = new Set((input.confirmed_removed_cards || []).map(v => text(v)).filter(Boolean))
  const seenLineIDs = new Set()
  const instances = catalogLines.map(line => {
    const lineID = text(line?.id)
    if (lineID) seenLineIDs.add(lineID)
    const proj = projections.find(value => text(value?.line_id) === lineID)
      || hostedExtras.find(value => text(value?.line_id || value?.id) === lineID)
    const vr = hostedVoiceRouteByLine.get(lineID) || null
    const mapped = mapCatalogLine(line, proj, vr && vr.execution_kind === 'agent_hosted' ? vr : null)
    if (removedCards.has(mapped.card_id)) mapped.confirmed_removed = true
    return mapped
  })
  for (const projection of [...projections, ...hostedExtras]) {
    const lineID = text(projection?.line_id || projection?.id)
    if (!lineID || seenLineIDs.has(lineID)) continue
    if (!isHostOnlyLine(projection)) continue
    seenLineIDs.add(lineID)
    const vr = hostedVoiceRouteByLine.get(lineID) || null
    const syntheticLine = {
      id: lineID,
      name: projection.name || projection.line_name || projection.display_name || lineID,
      enabled: projection.enabled !== false,
      card_id: text(projection.card_id || projection.iccid),
      execution_mode: projection.execution_mode || 'agent_hosted',
      management: projection.management || 'host_only',
      provider_kind: projection.provider_kind || vr?.provider_kind || '',
      host_agent_id: projection.host_agent_id || vr?.host_agent_id || '',
      host_label: projection.host_label || vr?.host_label || '',
      presence_state: projection.presence_state || vr?.presence_state || '',
      sms_ready: projection.sms_ready,
      voice_ready: vr?.voice_ready ?? projection.voice_ready,
      blocking_reason: projection.blocking_reason || vr?.blocking_reason || '',
      execution_revision: projection.execution_revision || vr?.execution_revision || 0,
      msisdn: projection.msisdn || projection.number || '',
      sim: { msisdn: projection.msisdn || projection.number || '' },
    }
    const mapped = mapCatalogLine(syntheticLine, projection, vr)
    if (removedCards.has(mapped.card_id)) mapped.confirmed_removed = true
    instances.push(mapped)
  }
  return {
    schema_version: 1,
    at: input.at || '',
    projection: text(input.projection || 'admin'),
    principal_id: text(input.principal_id || ''),
    role: text(input.role || 'owner'),
    grant_revision: Number(input.grant_revision || 0) || 0,
    complete: input.complete !== false,
    devices_available: Array.isArray(input.devices),
    confirmed_removed_cards: [...removedCards],
    instances,
    voice_routes: voiceRoutes,
    hosted_calls: hostedCalls,
    cards: mapReaderCards(input.devices || [], input.euiccs || []),
    devices: (input.devices || []).map(device => mapDevice(device, catalogLines, projections, liveEgress,
		(input.agents || []).find(agent => agent.agent_id === device.agent_id))),
    agents: input.agents || [],
    discovering: false,
    go: {
      lines: projections,
      hosted_lines: hostedExtras,
      voice_routes: voiceRoutes,
      hosted_calls: hostedCalls,
      catalog: input.catalog || { schema_version: 1, revision: 0, lines: [] },
      devices: input.devices || [],
      egress: input.egress || { exits: [] },
      euiccs: input.euiccs || [],
      confirmed_removed_cards: [...removedCards],
    },
  }
}

// Dedicated communication-only snapshot mapper for member sessions
// (projection === "communication"). Consumes authorized /v1/lines and
// /v1/browser/ws payloads without ever expecting owner-only catalog/devices/agents.
export function mapCommunicationSnapshot(input = {}) {
  const projections = Array.isArray(input.lines) ? input.lines : []
  const hostedExtras = Array.isArray(input.hosted_lines) ? input.hosted_lines : []
  const voiceRoutes = Array.isArray(input.voice_routes) ? input.voice_routes : []
  const hostedCalls = Array.isArray(input.hosted_calls) ? input.hosted_calls : []
  const voiceRouteByLine = new Map()
  for (const vr of voiceRoutes) {
    const lid = text(vr?.line_id)
    if (!lid) continue
    if (vr.execution_kind === 'agent_hosted') voiceRouteByLine.set(lid, vr)
    else if (!voiceRouteByLine.has(lid)) voiceRouteByLine.set(lid, vr)
  }
  const seen = new Set()
  const instances = []
  for (const projection of [...projections, ...hostedExtras]) {
    const lineID = text(projection?.line_id || projection?.id)
    if (!lineID || seen.has(lineID)) continue
    seen.add(lineID)
    const vr = voiceRouteByLine.get(lineID) || null
    const hosted = isHostOnlyLine(projection) || vr?.execution_kind === 'agent_hosted'
    const syntheticLine = {
      id: lineID,
      name: projection.name || projection.line_name || projection.display_name || lineID,
      enabled: projection.enabled !== false,
      card_id: text(projection.card_id || projection.iccid),
      execution_mode: hosted ? 'agent_hosted' : (projection.execution_mode || 'core_managed'),
      management: hosted ? 'host_only' : (projection.management || 'core_managed'),
      provider_kind: projection.provider_kind || vr?.provider_kind || '',
      host_label: projection.host_label || vr?.host_label || '',
      presence_state: projection.presence_state || vr?.presence_state || '',
      sms_ready: projection.sms_ready,
      voice_ready: vr?.voice_ready ?? projection.voice_ready,
      blocking_reason: projection.blocking_reason || vr?.blocking_reason || '',
      execution_revision: projection.execution_revision || vr?.execution_revision || 0,
      msisdn: projection.msisdn || projection.number || '',
      sim: { msisdn: projection.msisdn || projection.number || '' },
      grant_id: projection.grant_id || '',
      capabilities: projection.capabilities || null,
      media_privacy_policy: projection.media_privacy_policy || projection.capabilities?.media_privacy_policy || 'relay_only',
    }
    instances.push(mapCatalogLine(syntheticLine, projection, vr))
  }
  return {
    schema_version: 1,
    at: input.at || '',
    projection: 'communication',
    principal_id: text(input.principal_id || ''),
    role: text(input.role || 'member'),
    grant_revision: Number(input.grant_revision || 0) || 0,
    complete: input.complete === true,
    devices_available: false,
    confirmed_removed_cards: [],
    instances,
    voice_routes: voiceRoutes,
    hosted_calls: hostedCalls,
    cards: [],
    devices: [],
    agents: [],
    discovering: false,
    go: {
      lines: projections,
      hosted_lines: hostedExtras,
      voice_routes: voiceRoutes,
      hosted_calls: hostedCalls,
      catalog: { schema_version: 1, revision: 0, lines: [] },
      devices: [],
      egress: { exits: [] },
      euiccs: [],
      confirmed_removed_cards: [],
    },
  }
}

export function mapBrowserSnapshot(snapshot, previous = null) {
  if (snapshot?.projection === 'communication' || String(snapshot?.role || '').toLowerCase() === 'member') {
    return mapCommunicationSnapshot({
      at: snapshot?.at,
      projection: 'communication',
      principal_id: snapshot?.principal_id,
      role: snapshot?.role || 'member',
      grant_revision: snapshot?.grant_revision,
      complete: snapshot?.complete !== false,
      lines: snapshot?.lines,
      hosted_lines: snapshot?.hosted_lines,
      voice_routes: Array.isArray(snapshot?.voice_routes) ? snapshot.voice_routes : [],
      hosted_calls: Array.isArray(snapshot?.hosted_calls) ? snapshot.hosted_calls : [],
    })
  }
  const devicesAvailable = Array.isArray(snapshot?.devices)
  const result = mapGoSnapshot({
    at: snapshot?.at,
    projection: snapshot?.projection || 'admin',
    principal_id: snapshot?.principal_id || previous?.principal_id || '',
    role: snapshot?.role || previous?.role || 'owner',
    grant_revision: snapshot?.grant_revision ?? previous?.grant_revision ?? 0,
    complete: snapshot?.complete !== false,
    lines: snapshot?.lines,
    hosted_lines: snapshot?.hosted_lines,
    voice_routes: Array.isArray(snapshot?.voice_routes) ? snapshot.voice_routes : (previous?.voice_routes || []),
    hosted_calls: Array.isArray(snapshot?.hosted_calls) ? snapshot.hosted_calls : (previous?.hosted_calls || []),
    catalog: snapshot?.catalog,
    devices: devicesAvailable ? snapshot.devices : previous?.go?.devices,
    agents: snapshot?.agents,
    egress: previous?.go?.egress,
    euiccs: snapshot?.euiccs || previous?.go?.euiccs,
    confirmed_removed_cards: Array.isArray(snapshot?.confirmed_removed_cards)
      ? snapshot.confirmed_removed_cards
      : (devicesAvailable ? [] : (previous?.go?.confirmed_removed_cards || [])),
  })
  result.devices_available = devicesAvailable
  if (!devicesAvailable) {
    result.devices = result.devices.map(device => ({...device,stale:true,present:null,
      condition:'unknown',condition_code:'device_snapshot_unavailable',
      capabilities:Object.fromEntries(Object.entries(device.capabilities || {}).map(([name,value]) =>
        [name,{...value,available:false,actual:'degraded'}])),
    }))
    result.cards = result.cards.map(card => ({...card,stale:true,card_presence:'unknown'}))
  }
  return result
}

export function mapDeviceProfilesResponse(payload) {
  const mode = String(payload?.device?.policy?.profile_mode || '')
  const supported = mode !== 'system_managed'
  const profiles = payload?.profiles || []
	const configured = profiles.filter(profile => profile.source === 'saved' || profile.source === 'system' || (!profile.source && profile.system))
	const suggestions = profiles.filter(profile => ['system', 'modem', 'network', 'provider'].includes(profile.source) || (!profile.source && profile.system))
  return {
    supported,
    profile_mode: mode,
    revision: Number(payload?.device?.policy?.revision || 0),
    profiles: configured,
    suggested_profiles: suggestions.map((profile, index) => ({
	  id: `${profile.source || 'system'}-${index}`, ...profile,
    })),
    error: supported ? '' : 'Mobile-broadband profiles are managed by macOS and are read-only in MDD.',
  }
}
export function recordedUnixSeconds(value) {
  if (typeof value !== 'string' || !value) return 0
  const milliseconds = Date.parse(value)
  return Number.isFinite(milliseconds) && milliseconds > 0 ? Math.floor(milliseconds / 1000) : 0
}
