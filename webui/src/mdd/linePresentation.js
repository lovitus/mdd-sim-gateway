import { hostedLineLabel, isHostedLine, isPhoneLinkHostedLine } from '../goV1Adapter.js'

export function compactReaderName(value) {
  return String(value || '').replace(/\bVirtual PCD\b/g, 'V PCD')
}

export function formatMiddleEllipsis(value, head = 6, tail = 4) {
  const raw = String(value ?? '').trim()
  if (!raw) return ''
  if (raw.length <= head + tail + 1) return raw
  return `${raw.slice(0, head)}…${raw.slice(-tail)}`
}

export function euiccActiveProfileMeta(card, iccid = '') {
  const euiccs = [
    ...(card?.secure_elements || []).map(slot => slot?.euicc).filter(Boolean),
    ...(card?.euicc ? [card.euicc] : []),
  ]
  const profiles = euiccs.flatMap(item => Array.isArray(item?.profiles) ? item.profiles : [])
  const match = (iccid && profiles.find(p => String(p?.iccid || '') === String(iccid))) ||
    profiles.find(p => p?.state === 'enabled') ||
    null
  if (!match) return { nickname: '', profileName: '', providerName: '' }
  return {
    nickname: String(match.nickname || '').trim(),
    profileName: String(match.profile_name || match.profileName || '').trim(),
    providerName: String(match.service_provider_name || match.serviceProviderName || '').trim(),
  }
}

export function buildRichLineOption(inst, {
  cards = [],
  devices = [],
  agents = [],
  service = '',
  showVoiceReadiness = false,
  callCoordinator = null,
  translate = value => value,
} = {}) {
  const hosted = isHostedLine(inst)
  const card = hosted ? null : cards.find(c => c.present && (
    String(c.matched) === String(inst.id) ||
    (c.iccid && inst.iccid && String(c.iccid) === String(inst.iccid))
  ))
  const device = hosted ? null : deviceForLine(inst, devices)
  const agentId = hosted
    ? String(inst.host_agent_id || inst.go_projection?.host_agent_id || inst.go_line?.host_agent_id || '').trim()
    : (device?.agent_id || card?.agent_id || '')
  const agent = agents.find(a => String(a?.agent_id || a?.id || '') === String(agentId)) || null
  const hostedPresence = String(inst.presence_state || inst.go_projection?.presence_state || '').trim().toLowerCase()
  const hostedBlocking = String(inst.blocking_reason || inst.go_projection?.blocking_reason || '').trim()
  const hostedSmsReady = inst.sms_ready === true || inst.operations?.vowifi_sms?.ready === true
  const isOnline = hosted
    ? (hostedPresence === 'online' || hostedPresence === 'active' || (hostedPresence === '' && hostedSmsReady))
    : (!!card || device?.present === true)
  const iccid = String(inst.iccid || inst.card_id || card?.iccid || device?.sim?.iccid || '').trim()
  const euiccMeta = euiccActiveProfileMeta(card || device?.go_device?.reader, iccid)

  const rawConfiguredName = String(inst.name || '').trim()
  const rawId = String(inst.id || '').trim()
  const syntheticName = !rawConfiguredName ||
    (rawId && rawConfiguredName === rawId) ||
    ['未命名 sim', '未命名sim', 'unnamed sim', 'sim'].includes(rawConfiguredName.toLowerCase()) ||
    /^hosted-\d{8,}$/i.test(rawConfiguredName) ||
    /^line-[0-9a-f]{8,}$/i.test(rawConfiguredName)
  const configuredName = syntheticName ? '' : rawConfiguredName
  const carrierHint = device?.cellular?.operator || card?.sim?.operator_name || card?.spn ||
    euiccMeta.providerName || inst.carrier || card?.carrier ||
    (inst.mcc && inst.mnc ? `${inst.mcc}-${inst.mnc}` : '')
  const fallbackWithTail = iccid
    ? `${carrierHint || device?.name || translate('SIM')} · ${iccid.slice(-4)}`
    : (device?.name || `${translate('Line')} ${rawId.length > 10 ? `…${rawId.slice(-4)}` : rawId}`)
  const baseTitle = configuredName || euiccMeta.nickname || inst.profile_name || euiccMeta.profileName ||
    card?.profile_name || fallbackWithTail
  const title = configuredName && euiccMeta.nickname && euiccMeta.nickname !== configuredName
    ? `${configuredName} (${euiccMeta.nickname})`
    : baseTitle

  const cardMsisdn = Array.isArray(card?.sim?.msisdns) ? card.sim.msisdns.find(Boolean) : ''
  const phone = String(inst.msisdn || inst.number || device?.sim?.number || cardMsisdn || '').trim()

  const carrierRaw = device?.cellular?.operator || card?.sim?.operator_name || card?.spn ||
    euiccMeta.providerName || inst.carrier || card?.carrier ||
    (inst.mcc && inst.mnc ? `${inst.mcc}-${inst.mnc}` : '')
  const countryCode = String(inst.proxy_country || device?.egress?.country || '').trim().toUpperCase()
  const carrierBadge = [carrierRaw, countryCode].filter(Boolean).join(' · ')

  const phoneLinkHosted = isPhoneLinkHostedLine(inst)
  const vowifiOpReady = inst.operations?.vowifi_call?.ready === true || inst.operations?.vowifi_sms?.ready === true || (hosted && hostedSmsReady)
  const cellularOpReady = inst.operations?.cellular_call?.ready === true || inst.operations?.cellular_sms?.ready === true
  const routeParts = []
  if (phoneLinkHosted) routeParts.push(translate('Cellular SIM'))
  else if (vowifiOpReady || inst.enabled) routeParts.push('VoWiFi')
  if (!hosted && (cellularOpReady || device?.device_type === 'modem')) routeParts.push('4G')
  const routeBadge = routeParts.join(' + ')

  const endpoint = hosted ? '' : lineEndpointLabel(card, device, inst, translate)
  const hostLabel = hosted
    ? hostedLineLabel(inst, agents)
    : String(agent?.label || agent?.meta?.hostname || agentId || '').trim()
  const hostBadge = hosted
    ? `Hosted · ${hostLabel}`
    : (hostLabel && endpoint !== translate('Device not reported')
      ? `${endpoint} · ${hostLabel}`
      : (hostLabel || (endpoint !== translate('Device not reported') ? endpoint : '')))

  const summaryCode = String(inst.facts?.summary?.code || '').toLowerCase()
  const stoppedIntentionally = !hosted && (inst.enabled === false || intentionalLineStop(inst.facts))
  let status = ''
  let statusTone = 'muted'

  if (hosted) {
    if (hostedPresence === 'conflict' || hostedBlocking.toLowerCase().includes('conflict') || summaryCode.includes('conflict')) {
      status = translate('Conflict')
      statusTone = 'conflict'
    } else if (hostedPresence === 'offline' || hostedBlocking.toLowerCase() === 'host_offline') {
      status = translate('Offline')
      statusTone = 'offline'
    } else if (service === 'call') {
      if (inst.operations?.vowifi_call?.ready === true) {
        status = phoneLinkHosted ? `Cellular ${translate('Ready')}` : `VoWiFi ${translate('Ready')}`
        statusTone = 'ready'
      } else {
        status = translate(hostedBlocking || 'Unavailable')
        statusTone = 'warning'
      }
    } else if (hostedSmsReady) {
      status = service === 'sms'
        ? (phoneLinkHosted ? `Cellular ${translate('Ready')}` : `VoWiFi ${translate('Ready')}`)
        : translate('Ready')
      statusTone = 'ready'
    } else if (hostedBlocking) {
      status = translate(hostedBlocking)
      statusTone = 'warning'
    } else {
      status = translate('Unavailable')
      statusTone = 'warning'
    }
  } else if (stoppedIntentionally) {
    status = translate('Disabled')
    statusTone = 'muted'
  } else if (summaryCode.includes('conflict') || summaryCode.includes('duplicate')) {
    status = translate('Conflict')
    statusTone = 'conflict'
  } else if (service === 'call' || service === 'sms') {
    const vwReady = inst.operations?.[`vowifi_${service}`]?.ready === true
    const cellReady = inst.operations?.[`cellular_${service}`]?.ready === true
    if (vwReady && cellReady) {
      status = translate('Ready')
      statusTone = 'ready'
    } else if (vwReady) {
      status = `VoWiFi ${translate('Ready')}`
      statusTone = 'ready'
    } else if (cellReady) {
      status = `4G ${translate('Ready')}`
      statusTone = 'ready'
    } else if (!isOnline && (device?.present === false || card?.stale)) {
      status = translate('Offline')
      statusTone = 'offline'
    } else if (String(inst.status?.state || '').toUpperCase() === 'STARTING') {
      status = translate('Connecting')
      statusTone = 'connecting'
    } else {
      status = translate('Unavailable')
      statusTone = 'warning'
    }
  } else {
    const readiness = lineCallReadinessStatus(inst, devices, {
      includeBrowserVoice: showVoiceReadiness,
      coordinatorLine: callCoordinator?.line?.(inst.id),
    }, translate)
    if (readiness.imsReady || readiness.cellularReady) {
      status = translate('Ready')
      statusTone = 'ready'
    } else if (!isOnline && (device?.present === false || card?.stale)) {
      status = translate('Offline')
      statusTone = 'offline'
    } else if (String(inst.status?.state || '').toUpperCase() === 'STARTING') {
      status = translate('Connecting')
      statusTone = 'connecting'
    } else if (String(inst.status?.state || '').toUpperCase() === 'ERROR') {
      status = translate('Needs attention')
      statusTone = 'error'
    } else {
      status = translate(inst.status?.label || 'Stopped')
      statusTone = 'muted'
    }
  }

  const badges = hosted
    ? [hostBadge, carrierBadge, routeBadge].filter(Boolean)
    : [carrierBadge, routeBadge, hostBadge].filter(Boolean)
  const legacyDetail = hosted
    ? `${hostBadge}${hostedBlocking ? ` · ${translate(hostedBlocking)}` : ''}`
    : (service
      ? lineServiceStatus(inst, service, translate)
      : lineCompositeStatus(inst, devices, translate, {
        includeBrowserVoice: showVoiceReadiness,
        coordinatorLine: callCoordinator?.line?.(inst.id),
      }))

  return {
    value: String(inst.id),
    id: String(inst.id),
    title,
    phone,
    iccid,
    status,
    statusTone,
    badges,
    secondary: !badges.length ? legacyDetail : '',
    isOnline,
    isHosted: hosted,
    management: hosted ? 'host_only' : (inst.management || 'core_managed'),
    raw: inst,
    label: `${title}${phone ? ` · ${phone}` : ''}${iccid ? ` · ${formatMiddleEllipsis(iccid)}` : ''}${hosted ? ` · ${hostBadge}` : ''} — ${status}`,
    keywords: [
      inst.id,
      configuredName,
      euiccMeta.nickname,
      euiccMeta.profileName,
      euiccMeta.providerName,
      phone,
      iccid,
      iccid.slice(-4),
      carrierRaw,
      countryCode,
      endpoint,
      hostLabel,
      hostBadge,
      hosted ? 'Hosted' : '',
      hosted ? 'host_only' : '',
      phoneLinkHosted ? 'phonelink_internal_sim' : '',
      phoneLinkHosted ? 'Cellular SIM' : '',
      agentId,
      agent?.meta?.hostname,
    ].filter(Boolean),
  }
}

export function lineFailureReasons(device) {
  if (intentionalLineStop(device?.facts) || device?.facts?.summary?.state === 'ready') return []
  const facts = device?.facts?.raw?.operations?.vowifi_call?.facts || Object.values(device?.facts?.facts || {})
  const reasons = new Map()
  for (const fact of facts) {
    const state = fact.condition || fact.state
    const code = fact.fresh !== true ? 'facts_stale' : fact.code || (state === 'unknown' ? 'facts_incomplete' : '')
    if (!code || (fact.fresh === true && !['blocked','failed','degraded','backoff','unknown'].includes(state))) continue
    if (!reasons.has(code)) reasons.set(code, {code,layers:[]})
    const item = reasons.get(code)
    if (fact.layer && !item.layers.includes(fact.layer)) item.layers.push(fact.layer)
  }
  return [...reasons.values()]
}

export function intentionalLineStop(projection) {
  if(projection?.summary?.state!=='blocked')return false
  const code=projection.summary.code
  return (code==='vowifi_disabled' && projection.facts?.vowifi_intent?.available===false) ||
    (code==='line_disabled' && projection.facts?.intent?.available===false)
}

export function unavailableCellularLabel(device) {
  if(device?.device_type==='reader')return 'This is a smart-card reader. It provides SIM access for VoWiFi and has no 4G radio.'
  return device?.present===false ? 'Device not connected' : 'Cellular modem is unavailable'
}

export function lineEndpointLabel(card, device, line, translate) {
  const index=card?.vpcd_slot ?? card?.index ?? line?.reader_index
  const name=compactReaderName(card?.name || device?.name || line?.reader_name || '') || translate('Device not reported')
  return Number.isInteger(index) && index>=0 ? `[${translate('Slot')} ${index}] ${name}` : name
}

export function deviceForLine(line, devices) {
  const iid = String(line?.id || '')
  const iccid = String(line?.iccid || '')
  const matches = (devices || []).filter((device) =>
    (iid && String(device.instance_id || '') === iid) ||
    (iccid && String(device.sim?.iccid || device.iccid || '') === iccid))
  return matches.find(device => device.present === true && String(device.instance_id || '') === iid) ||
    matches.find(device => device.present === true) || matches[0]
}

export function lineServiceStatus(line, service, translate = value => value) {
  const ready = transport => line?.operations?.[`${transport}_${service}`]?.ready === true
  return service === 'sms'
    ? `VoWiFi ${translate('SMS')}: ${translate(ready('vowifi') ? 'Ready' : 'Unavailable')} · ${translate('4G SMS')}: ${translate(ready('cellular') ? 'Ready' : 'Unavailable')}`
    : `VoWiFi: ${translate(ready('vowifi') ? 'Ready' : line?.operations?.vowifi_call?.code || 'Voice unavailable')} · ${translate('Cellular modem')}: ${translate(ready('cellular') ? 'Modem voice hardware ready' : 'Voice unavailable')}`
}

export function lineCallReadinessStatus(line, devices, options = {}, translate = (value) => value) {
  const device = deviceForLine(line, devices)
  const imsRaw = String(line?.status?.label || 'Stopped')
  const facts = line?.facts?.facts || {}
  const summary = line?.facts?.summary || {}
  const hasFacts = Boolean(line?.facts?.version)
  // state is the API contract; label is display text (the server labels OK as "Working").
  // Only older responses without a machine state use the legacy label compatibility path.
  const imsState = line?.status?.state
  const legacyImsReady = imsState == null
    ? ['working', 'ok', 'registered', 'connected', 'running'].includes(imsRaw.trim().toLowerCase())
    : String(imsState).trim().toUpperCase() === 'OK'
  // Facts are presentation evidence.  They make a stale/contradictory route visible, but do
  // not become a second client-side call admission gate: the current Engine media prepare is
  // still the final authority and returns an exact error when an action truly cannot proceed.
  const imsReady = hasFacts
    ? facts.ims?.state === 'ready' && facts.tunnel?.state === 'ready'
    : legacyImsReady
  const imsLabel = hasFacts
    ? `${summary.state || 'unknown'} · ${summary.code || 'evidence_incomplete'}`
    : translate(imsRaw)

  let cellularLabel = ''
  let cellularReady = false
  const registration = String(device?.cellular?.registration || '').toLowerCase()
  if (device?.cellular) {
    const dataConnected = Boolean(device.cellular.data_active ||
      device.capabilities?.cellular?.actual === 'on')
    if (device.present === false) cellularLabel = translate('Device offline')
    else if (dataConnected) {
      cellularLabel = translate('4G data connected')
      cellularReady = true
    } else if (['home', 'roaming', 'registered'].includes(registration)) {
      cellularLabel = translate('Cellular network registered')
      cellularReady = true
    } else if (['searching', 'registering'].includes(registration)) {
      cellularLabel = translate('Cellular network searching')
    } else {
      cellularLabel = translate('Cellular network not registered')
    }
  }

  const coordinatorLine = options.coordinatorLine || {}
  const prov = coordinatorLine.prov || null
  const nativeOutbound = prov?.browser_media?.outbound === true
  const cellularBrowserVoiceReady = line?.operations?.cellular_call?.ready === true
  const vowifiBrowserVoiceReady = nativeOutbound
  const browserVoiceReady = vowifiBrowserVoiceReady || cellularBrowserVoiceReady
  let vowifiBrowserVoiceLabel
  if (nativeOutbound) vowifiBrowserVoiceLabel = translate(
    coordinatorLine.mediaTest === 'passed' ? 'Browser voice verified'
      : hasFacts && !imsReady ? 'Browser WSS available; line evidence needs attention'
        : 'Browser WSS voice available; audio checked per call')
  else if (!prov) vowifiBrowserVoiceLabel = translate(coordinatorLine.provisionError
    ? 'Browser voice capability check failed' : 'Browser voice capability checking')
  else vowifiBrowserVoiceLabel = translate('Browser WSS voice unavailable')
  const browserVoiceLabel = (!vowifiBrowserVoiceReady && cellularBrowserVoiceReady)
    ? translate('Modem voice hardware ready; browser audio is checked per call.')
    : vowifiBrowserVoiceLabel

  return {
    imsReady,
    imsLabel,
    cellularReady,
    cellularLabel,
    cellularBrowserVoiceReady,
    vowifiBrowserVoiceReady,
    vowifiBrowserVoiceLabel,
    browserVoiceReady,
    browserVoiceLabel,
  }
}

export function lineCompositeStatus(line, devices, translate = (value) => value, options = {}) {
  const readiness = lineCallReadinessStatus(line, devices, options, translate)
  const parts = [
    `${options.includeBrowserVoice ? translate('VoWiFi backend') : 'VoWiFi'} ${readiness.imsLabel}`,
  ]
  if (readiness.cellularLabel) parts.push(readiness.cellularLabel)
  if (options.includeBrowserVoice) parts.push(readiness.browserVoiceLabel)
  return parts.join(' · ')
}
