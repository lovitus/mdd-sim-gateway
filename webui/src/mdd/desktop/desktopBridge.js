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

export function isDesktopPhoneLinkLine(item) {
  if (!item || typeof item !== 'object') return false
  return String(item.provider_kind || '').trim().toLowerCase() === 'phonelink_internal_sim'
}

function compactMiddle(value, head = 6, tail = 4) {
  const raw = String(value ?? '').trim()
  if (!raw) return ''
  if (raw.length <= head + tail + 1) return raw
  return `${raw.slice(0, head)}…${raw.slice(-tail)}`
}

function splitGeneratedAgentId(raw) {
  const s = String(raw || '').trim()
  if (s.length <= 22) return null
  const lower = s.toLowerCase()
  for (const prefix of ['android-', 'agent-shadow-', 'agent-', 'win-', 'macos-', 'linux-']) {
    if (!lower.startsWith(prefix)) continue
    const hex = s.slice(prefix.length).replace(/-/g, '')
    if (hex.length >= 16 && /^[0-9a-f]+$/i.test(hex)) {
      return { prefix: prefix.slice(0, -1), hex }
    }
  }
  const bareHex = s.replace(/-/g, '')
  if (bareHex.length === 32 && (s.match(/-/g) || []).length === 4 && /^[0-9a-f]+$/i.test(bareHex)) {
    return { prefix: '', hex: bareHex }
  }
  return null
}

export function compactDesktopAgentName(rawLabel = '', rawAgentId = '', hostname = '') {
  const lbl = String(rawLabel || '').trim()
  const host = String(hostname || '').trim()
  const id = String(rawAgentId || '').trim()
  if (lbl && lbl.toLowerCase() !== id.toLowerCase() && !splitGeneratedAgentId(lbl)) {
    return lbl
  }
  if (host) {
    return host
  }
  const candidate = lbl || id
  if (!candidate) return ''
  const gen = splitGeneratedAgentId(candidate)
  if (gen) {
    const shortHex = `${gen.hex.slice(0, 4)}…${gen.hex.slice(-4)}`
    return gen.prefix === 'android' ? `Android · ${shortHex}` : `Agent · ${shortHex}`
  }
  return candidate
}

export function desktopHostedBadge(line) {
  if (!isDesktopHostOnlyLine(line)) return ''
  const host = compactDesktopAgentName(line.host_label, line.host_agent_id) || 'Agent'
  return `Hosted · ${host}`
}

export function isDesktopLineReady(line) {
  if (!line || typeof line !== 'object') return false
  if (line.enabled === false) return false
  const presence = String(line.presence_state || '').trim().toLowerCase()
  if (isDesktopHostOnlyLine(line)) {
    return presence !== 'offline' && presence !== 'conflict' && Boolean(line.vowifi_ready || line.sms_ready || line.vowifi_sms)
  }
  if (presence === 'offline') return false
  return Boolean(line.vowifi_ready || line.cellular_call || line.vowifi_sms || line.cellular_sms)
}

export function formatDesktopTransportLabel(record, matchedLine = null) {
  if (isDesktopPhoneLinkLine(record) || isDesktopPhoneLinkLine(matchedLine)) {
    return '手机蜂窝'
  }
  const tr = String(record?.transport || record?.mode || '').trim().toLowerCase()
  if (tr === 'cellular') return '4G 蜂窝'
  const src = String(record?.source || matchedLine?.source || '').trim().toLowerCase()
  if (src === 'local') return '本机 VoWiFi'
  if (tr === 'vowifi' && !isDesktopHostOnlyLine(matchedLine) && String(record?.execution_kind || '').trim().toLowerCase() !== 'agent_hosted') {
    return 'VoWiFi'
  }
  const execKind = String(record?.execution_kind || '').trim().toLowerCase()
  if (tr === 'hosted' || execKind === 'agent_hosted' || isDesktopHostOnlyLine(matchedLine)) {
    return '远端 VoWiFi'
  }
  if (!tr && matchedLine && matchedLine.cellular_call && !matchedLine.vowifi_ready) {
    return '4G 蜂窝'
  }
  return 'VoWiFi'
}

function extractHostedICCID(lineID) {
  const raw = String(lineID || '').trim()
  const m = raw.match(/^hosted-(\d{12,22})$/i)
  return m ? m[1] : ''
}

function inferCarrierHintFromICCID(iccid) {
  const digits = String(iccid || '').replace(/\D/g, '')
  if (!digits) return ''
  if (/^8986(01|06|09)/.test(digits)) return '中国联通'
  if (/^8986(00|02|04|07|08)/.test(digits)) return '中国移动'
  if (/^8986(03|05|11)/.test(digits)) return '中国电信'
  if (/^898615/.test(digits)) return '中国广电'
  if (digits.startsWith('89852')) return '香港 SIM'
  if (digits.startsWith('8944')) return '英国 SIM'
  if (digits.startsWith('8901')) return '美国 SIM'
  return ''
}

export function isSyntheticLineLabel(name, lineID = '') {
  const s = String(name || '').trim()
  if (!s) return true
  const lower = s.toLowerCase()
  if (lower === '未命名 sim' || lower === '未命名sim' || lower === 'unnamed sim' || lower === 'sim' || lower === '未知线路') {
    return true
  }
  const id = String(lineID || '').trim()
  if (id && s === id) {
    return true
  }
  if (/^hosted-\d{8,}$/i.test(s) || /^hosted-[a-z0-9-]+$/i.test(s) || /^line-[0-9a-f]{8,}$/i.test(s) || /^local:/i.test(s)) {
    return true
  }
  if (splitGeneratedAgentId(s)) {
    return true
  }
  return false
}

function normalizeDisplayPhone(raw) {
  const s = String(raw || '').trim()
  if (!s) return ''
  if (s.startsWith('+')) return s
  const digits = s.replace(/[\s()-]/g, '')
  if (/^(861[3-9]\d{9}|852[2-9]\d{7}|853[268]\d{7}|447\d{9})$/.test(digits)) {
    return `+${digits}`
  }
  return s
}

function shortDesktopLineRef(rawLineID = '') {
  const s = String(rawLineID || '').trim()
  if (!s) return ''
  if (/^\d+$/.test(s)) return `#${s}`
  const hostedDigits = extractHostedICCID(s)
  if (hostedDigits) return `尾号 ${hostedDigits.slice(-4)}`
  if (/^local:/i.test(s)) return compactLocalReaderDisplay(s.slice(6)) || '本机读卡器'
  if (s.length > 10) return `…${s.slice(-4)}`
  return s
}

export function humanizeDesktopLineBlocker(raw) {
  const s = String(raw || '').trim()
  if (!s) return '未就绪'
  const lower = s.toLowerCase()
  if (lower.includes('card_not_present') || lower.includes('sim_absent')) return '未插卡'
  if (lower.includes('incall_music_unavailable')) return '仅支持短信'
  if (lower.includes('host_offline')) return '宿主机离线'
  if (lower.includes('conflict')) return '重复卡冲突'
  if (lower.includes('imei')) return '待绑定 IMEI'
  if (lower.includes('egress') || lower.includes('proxy')) return '待配置代理'
  if (lower.includes('runtime_intent_uninitialized') || lower.includes('vowifi_disabled') || lower.includes('line_disabled')) return '未启用'
  if (lower.includes('pin') || lower.includes('puk')) return '待解锁 PIN'
  if (lower.includes('registering') || lower.includes('starting')) return '注册中'
  if (lower === 'offline') return '离线'
  if (s.includes(':') || /^[a-z0-9_,-]+$/i.test(s)) return '未就绪'
  return s
}

export function isReadableDesktopHostLabel(rawLabel = '', rawAgentId = '') {
  const lbl = String(rawLabel || '').trim()
  if (!lbl) return ''
  if (rawAgentId && lbl.toLowerCase() === String(rawAgentId).trim().toLowerCase()) return ''
  if (splitGeneratedAgentId(lbl)) return ''
  if (/^(Android|Agent)\s*·\s*[0-9a-f]{4}(?:…|\.{3})[0-9a-f]{4}$/i.test(lbl)) return ''
  return lbl
}

function compactLocalReaderDisplay(raw) {
  const s = String(raw || '').trim()
  if (!s) return ''
  return s
    .replace(/\bUSB Smart Card Reader\b/gi, '读卡器')
    .replace(/\bVirtual PCD\b/gi, 'V PCD')
    .replace(/\s+/g, ' ')
    .trim()
}

export function resolveDesktopRecordLine(record, lines = []) {
  if (!record || !Array.isArray(lines) || lines.length === 0) return null
  const targetID = String(record.line_id || '').trim()
  const rawSource = String(record.source || '').trim().toLowerCase()
  const recordCard = String(record.card_id || record.expected_card_id || extractHostedICCID(targetID) || '').trim()
  const scoped = (rawSource === 'core' || rawSource === 'local')
    ? lines.filter(l => l && String(l.source || '').toLowerCase() === rawSource)
    : lines

  // Legacy local records without a recorded SIM ICCID must never bind to whatever
  // SIM happens to be inserted in the same reader later (prevents SIM-swap misattribution).
  if (rawSource === 'local' && !recordCard) {
    return null
  }

  const cardCompatible = line => {
    const lineCard = String(line?.card_id || '').trim()
    if (recordCard && lineCard && recordCard !== lineCard) {
      return false
    }
    if (rawSource === 'local' && recordCard && !lineCard) {
      return false
    }
    return true
  }

  if (targetID) {
    const exactMatches = scoped.filter(l => l && String(l.line_id || '').trim() === targetID && cardCompatible(l))
    if (exactMatches.length === 1 || (exactMatches.length > 0 && (rawSource === 'core' || rawSource === 'local'))) {
      return exactMatches[0]
    }
  }
  if (recordCard) {
    const cardMatches = scoped.filter(l => l && String(l.card_id || '').trim() === recordCard)
    if (cardMatches.length === 1) {
      return cardMatches[0]
    }
    if (cardMatches.length > 1) {
      const readyMatches = cardMatches.filter(l => isDesktopLineReady(l))
      if (readyMatches.length === 1) {
        return readyMatches[0]
      }
      const activeMatches = cardMatches.filter(
        l => l.enabled !== false && String(l.presence_state || '').trim().toLowerCase() !== 'offline',
      )
      if (activeMatches.length === 1) {
        return activeMatches[0]
      }
    }
  }
  return null
}

export function enrichDesktopLineFromPeers(line, lines = []) {
  if (!line || typeof line !== 'object' || !Array.isArray(lines) || lines.length === 0) return line
  const cardID = String(line.card_id || '').trim()
  if (!cardID) return line
  const needsName = isSyntheticLineLabel(line.name, line.line_id) && !String(line.profile_name || '').trim()
  const needsPhone = !String(line.msisdn || '').trim()
  const needsCarrier = !String(line.carrier || '').trim()
  if (!needsName && !needsPhone && !needsCarrier) return line
  const peers = lines.filter(p => p && p !== line && String(p.card_id || '').trim() === cardID)
  if (!peers.length) return line
  const ordered = [
    ...peers.filter(p => isDesktopLineReady(p)),
    ...peers.filter(p => !isDesktopLineReady(p)),
  ]
  let nextName = line.name
  let nextProfile = line.profile_name
  let nextPhone = line.msisdn
  let nextCarrier = line.carrier
  let changed = false
  for (const peer of ordered) {
    if (needsName && isSyntheticLineLabel(nextName, line.line_id) && !isSyntheticLineLabel(peer.name, peer.line_id)) {
      nextName = peer.name
      changed = true
    }
    if (needsName && !String(nextProfile || '').trim() && String(peer.profile_name || '').trim()) {
      nextProfile = peer.profile_name
      changed = true
    }
    if (!String(nextPhone || '').trim() && String(peer.msisdn || '').trim()) {
      nextPhone = peer.msisdn
      changed = true
    }
    if (!String(nextCarrier || '').trim() && String(peer.carrier || '').trim()) {
      nextCarrier = peer.carrier
      changed = true
    }
  }
  return changed
    ? { ...line, name: nextName, profile_name: nextProfile, msisdn: nextPhone, carrier: nextCarrier }
    : line
}

export function resolveDesktopConversationFilterKey(cv, lines = []) {
  if (!cv) return ''
  const matched = resolveDesktopRecordLine(cv, lines)
  if (matched) {
    return desktopLineSelectionKey(matched)
  }
  return `orphan:${cv.source || 'core'}:${cv.line_id || ''}:${cv.card_id || ''}:${cv.transport || ''}`
}

export function describeDesktopLineIdentity(line, fallbackRecord = null) {
  const phone = normalizeDisplayPhone(line?.msisdn)
  const rawLineID = String(line?.line_id || fallbackRecord?.line_id || '').trim()
  const rawName = String(line?.name || '').trim()
  const iccid = String(line?.card_id || fallbackRecord?.card_id || fallbackRecord?.expected_card_id || extractHostedICCID(rawLineID) || '').trim()
  const shortIccid = iccid ? compactMiddle(iccid, 6, 4) : ''
  const profileName = String(line?.profile_name || '').trim()

  let humanName = !isSyntheticLineLabel(rawName, rawLineID) ? rawName : ''
  if (line?.source === 'local') {
    if (profileName) {
      humanName = line.enabled === false ? `本机·旧卡 ${profileName}` : `本机 · ${profileName}`
    } else if (humanName) {
      humanName = compactLocalReaderDisplay(humanName.replace(/^\[本机\]\s*/, '本机 · ').replace(/^\[本机·旧卡会话\]\s*/, '本机·旧卡 · '))
    } else if (line.reader_name) {
      humanName = `本机 · ${compactLocalReaderDisplay(line.reader_name)}`
    }
  }
  if (!humanName && profileName) {
    humanName = profileName
  }

  const carrier = String(line?.carrier || '').trim() || inferCarrierHintFromICCID(iccid)
  const country = String(line?.egress_country || '').trim().toUpperCase()
  const hostName = isDesktopHostOnlyLine(line)
    ? compactDesktopAgentName(line?.host_label, line?.host_agent_id)
    : compactDesktopAgentName(line?.agent_label, line?.agent_id)
  const readableHost = isDesktopHostOnlyLine(line)
    ? isReadableDesktopHostLabel(line?.host_label, line?.host_agent_id)
    : isReadableDesktopHostLabel(line?.agent_label, line?.agent_id)
  const deviceLabel = compactLocalReaderDisplay(line?.device_label || line?.reader_name || '')

  const primaryLabel = humanName || phone || carrier || (line ? formatDesktopTransportLabel(fallbackRecord, line) : '未知线路')

  if (phone) {
    const compactLabel = humanName && humanName !== phone ? `${humanName} · ${phone}` : phone
    const detailLabel = humanName && humanName !== phone
      ? `${phone}（${humanName}）`
      : phone
    return {
      hasPhone: true,
      phone,
      name: humanName,
      readableLineName: humanName,
      primaryLabel,
      iccid,
      shortIccid,
      carrier,
      country,
      hostName,
      readableHost,
      deviceLabel,
      compactLabel,
      detailLabel,
    }
  }

  const extraParts = []
  if (profileName && profileName !== humanName) extraParts.push(profileName)
  if (carrier && (!humanName || !humanName.toLowerCase().includes(carrier.toLowerCase()))) extraParts.push(carrier)
  if (!humanName && shortIccid) extraParts.push(`ICCID ${shortIccid}`)
  if (!humanName && extraParts.length === 0) {
    if (/^local:/i.test(rawLineID)) {
      extraParts.push(`本机 · ${compactLocalReaderDisplay(rawLineID.slice(6)) || '读卡器'}`)
    } else if (/^\d+$/.test(rawLineID)) {
      extraParts.push(`历史线路 #${rawLineID}`)
    } else if (/^line-[0-9a-f]{8,}$/i.test(rawLineID)) {
      extraParts.push(`历史线路 …${rawLineID.slice(-4)}`)
    } else if (rawLineID) {
      extraParts.push(compactMiddle(rawLineID, 8, 4))
    } else {
      extraParts.push('未知线路')
    }
  }

  const compactParts = []
  if (humanName) compactParts.push(humanName)
  if (carrier && (!humanName || !humanName.toLowerCase().includes(carrier.toLowerCase()))) compactParts.push(carrier)
  if (shortIccid) compactParts.push(shortIccid)
  if (compactParts.length === 0) compactParts.push(...extraParts)

  const compactLabel = compactParts.slice(0, 3).join(' · ')
  const detailLabel = humanName
    ? (extraParts.length > 0 ? `${humanName}（${extraParts.join(' · ')}）` : humanName)
    : extraParts.join(' · ')

  return {
    hasPhone: false,
    phone: '',
    name: humanName,
    readableLineName: humanName,
    primaryLabel,
    iccid,
    shortIccid,
    carrier,
    country,
    hostName,
    readableHost,
    deviceLabel,
    compactLabel,
    detailLabel,
  }
}

export function formatDesktopReadableLineSummary(line, fallbackRecord = null, callMode = '') {
  const idInfo = describeDesktopLineIdentity(line, fallbackRecord)
  let transportLabel = formatDesktopTransportLabel(fallbackRecord, line)
  if (callMode === 'cellular') {
    transportLabel = '4G 蜂窝'
  } else if (callMode === 'vowifi' && line?.source !== 'local' && !isDesktopPhoneLinkLine(line) && !isDesktopHostOnlyLine(line)) {
    transportLabel = 'VoWiFi'
  }
  const parts = []
  const pushUnique = value => {
    const clean = String(value || '').trim()
    if (!clean) return
    if (parts.some(existing => existing.toLowerCase() === clean.toLowerCase())) return
    parts.push(clean)
  }
  if (idInfo.name) {
    pushUnique(idInfo.name)
  }
  if (idInfo.phone) {
    pushUnique(idInfo.phone)
  }
  if (idInfo.carrier && (!idInfo.name || !idInfo.name.toLowerCase().includes(idInfo.carrier.toLowerCase()))) {
    pushUnique(idInfo.carrier)
  }
  pushUnique(transportLabel)
  return parts.join(' · ')
}

export function buildDesktopLineTechDetails(line, fallbackRecord = null) {
  if (!line && !fallbackRecord) return []
  const isHosted = isDesktopHostOnlyLine(line) ||
    isDesktopHostOnlyLine(fallbackRecord) ||
    /^hosted-/i.test(String(fallbackRecord?.line_id || ''))
  const iccid = String(line?.card_id || fallbackRecord?.card_id || fallbackRecord?.expected_card_id || extractHostedICCID(line?.line_id || fallbackRecord?.line_id) || '').trim()
  const src = String(line?.source || fallbackRecord?.source || '').trim().toLowerCase()
  const hostDisplay = line
    ? (isHosted
      ? [line?.host_label, line?.host_agent_id].filter(Boolean).join(' · ')
      : (src === 'local'
        ? (line?.reader_name || '本机 PC/SC')
        : [line?.agent_label, line?.agent_id].filter(Boolean).join(' · ')))
    : (isHosted
      ? [fallbackRecord?.host_label, fallbackRecord?.host_agent_id].filter(Boolean).join(' · ')
      : (src === 'local' ? '本机 PC/SC' : ''))
  const execMode = line
    ? (isHosted
      ? 'agent_hosted (host_only)'
      : (src === 'local' ? 'local_exclusive' : (line?.execution_mode || 'core_managed')))
    : (isHosted
      ? 'agent_hosted (host_only)'
      : (src === 'local' ? 'local_exclusive' : (fallbackRecord?.execution_mode || '未知')))
  return [
    { label: '线路 ID', value: line?.line_id || fallbackRecord?.line_id || '', mono: true },
    { label: 'ICCID', value: iccid, mono: true },
    { label: '宿主机 / 节点', value: hostDisplay || '' },
    { label: '执行模式', value: execMode, mono: true },
    { label: '通道类型', value: formatDesktopTransportLabel(fallbackRecord, line) },
    { label: '代理出口', value: line?.proxy_label || (line?.egress_country ? line.egress_country.toUpperCase() : '') },
    { label: 'MCC-MNC', value: line?.mcc_mnc || '', mono: true },
    { label: 'IMEI', value: line?.imei || '', mono: true },
  ].filter(item => item.value)
}

function buildDesktopOptionTitle(line, idInfo, chanLabel, { isOrphan = false, sample = null } = {}) {
  if (idInfo.name) return idInfo.name
  if (idInfo.phone) return idInfo.phone
  if (!isOrphan) {
    if (idInfo.iccid) {
      const tail = idInfo.iccid.slice(-4)
      const base = idInfo.carrier || idInfo.deviceLabel || chanLabel || 'SIM'
      return `${base} · 尾号 ${tail}`
    }
    const ref = shortDesktopLineRef(line?.line_id)
    const hw = idInfo.deviceLabel || idInfo.readableHost
    if (hw) return ref ? `${hw} · 线路 ${ref}` : hw
    return ref ? `未插卡线路 ${ref}` : '未插卡线路'
  }
  if (idInfo.iccid) {
    const tail = idInfo.iccid.slice(-4)
    const prefix = chanLabel === '4G 蜂窝' ? '历史 4G 线路' : '历史线路'
    return `${prefix} · ${idInfo.carrier || 'SIM'} (尾号 ${tail})`
  }
  const ref = shortDesktopLineRef(sample?.line_id)
  return ref ? `历史 ${chanLabel}线路 ${ref}` : `历史 ${chanLabel}线路`
}

function dedupeOptionBadges(candidates = [], displayTitle = '') {
  const titleLower = String(displayTitle || '').trim().toLowerCase()
  const out = []
  for (const item of candidates) {
    const clean = String(item || '').trim()
    if (!clean) continue
    const lower = clean.toLowerCase()
    if (titleLower && lower === titleLower) continue
    if (out.some(existing => existing.toLowerCase() === lower)) continue
    out.push(clean)
  }
  return out
}

export function buildDesktopLineOptions(lines = [], { mode = 'dial', conversations = [] } = {}) {
  const list = Array.isArray(lines) ? lines : []

  const buildConfiguredEntry = (rawLine, entryMode) => {
    const l = enrichDesktopLineFromPeers(rawLine, list)
    const key = desktopLineSelectionKey(rawLine)
    const idInfo = describeDesktopLineIdentity(l)
    const isHosted = isDesktopHostOnlyLine(l)
    const isPhoneLink = isDesktopPhoneLinkLine(l)
    const presence = String(l.presence_state || '').trim().toLowerCase()
    const staleLocal = l.source === 'local' && l.enabled === false
    const isConflict = isHosted && presence === 'conflict'
    const isOffline = presence === 'offline'

    const transportBadges = []
    if (isPhoneLink) {
      transportBadges.push('手机蜂窝')
    } else if (entryMode === 'compose' || entryMode === 'filter') {
      if (!staleLocal && (l.vowifi_sms || (isHosted && l.sms_ready))) transportBadges.push('VoWiFi')
      if (!isHosted && l.cellular_sms) transportBadges.push('4G')
    } else {
      if (l.vowifi_ready) transportBadges.push('VoWiFi')
      if (!isHosted && l.cellular_call) transportBadges.push('4G')
    }
    const chanLabel = formatDesktopTransportLabel(null, l)
    if (!transportBadges.length) {
      transportBadges.push(chanLabel)
    }

    const displayTitle = buildDesktopOptionTitle(l, idInfo, chanLabel, { isOrphan: false })
    const includeHwHints = !isHosted && !idInfo.name && !idInfo.phone
    const badges = dedupeOptionBadges([
      idInfo.carrier || '',
      ...transportBadges,
      includeHwHints ? idInfo.deviceLabel : '',
      includeHwHints ? idInfo.readableHost : '',
      !isHosted && l.egress_country ? l.egress_country.toUpperCase() : '',
      entryMode === 'dial' ? (l.proxy_label || '') : '',
      staleLocal ? '已停用' : '',
    ], displayTitle)

    const smsReady = l.enabled !== false && (
      isHosted
        ? (!isConflict && !isOffline && Boolean(l.sms_ready || l.vowifi_sms))
        : (!isOffline && Boolean(l.vowifi_sms || l.cellular_sms))
    )
    const dialReady = l.enabled !== false && !staleLocal && !isConflict && !isOffline && Boolean(l.vowifi_ready || l.cellular_call)

    const rawBlocker = l.blocking_reason || l.local_state || l.blocked_summary || ''
    const baseOfflineStatus = staleLocal
      ? '旧卡会话（已停用）'
      : isConflict
        ? '重复卡冲突'
        : isOffline
          ? (isHosted ? '宿主机离线' : '离线')
          : (l.enabled === false ? '已停用' : humanizeDesktopLineBlocker(rawBlocker))

    const keywords = [
      l.line_id, rawLine.name, l.name, idInfo.name, idInfo.phone, idInfo.iccid, idInfo.carrier,
      l.host_label, l.host_agent_id, l.agent_label, l.agent_id, l.serving_network,
      l.profile_name, l.device_label, l.execution_mode, l.management,
    ].filter(Boolean)

    return {
      key,
      displayTitle,
      idInfo,
      badges,
      keywords,
      smsReady,
      dialReady,
      staleLocal,
      isConflict,
      isOffline,
      baseOfflineStatus,
      raw: rawLine,
    }
  }

  if (mode === 'filter') {
    const convos = Array.isArray(conversations) ? conversations : []
    const counts = new Map()
    const orphanSamples = new Map()
    for (const cv of convos) {
      if (!cv) continue
      const fk = resolveDesktopConversationFilterKey(cv, list)
      counts.set(fk, (counts.get(fk) || 0) + 1)
      if (fk.startsWith('orphan:') && !orphanSamples.has(fk)) {
        orphanSamples.set(fk, cv)
      }
    }

    const lineItems = list
      .filter(Boolean)
      .map((rawLine, index) => {
        const entry = buildConfiguredEntry(rawLine, 'filter')
        const count = counts.get(entry.key) || 0
        const status = entry.smsReady
          ? (count > 0 ? `短信就绪 · ${count} 个会话` : '短信就绪')
          : (count > 0 ? `${entry.baseOfflineStatus} · ${count} 个会话` : entry.baseOfflineStatus)
        const statusTone = (entry.staleLocal || entry.isConflict)
          ? 'error'
          : (entry.smsReady ? 'ready' : 'muted')
        const sortRank = entry.smsReady ? 0 : (count > 0 ? 1 : 2)
        return {
          value: entry.key,
          title: entry.displayTitle,
          phone: entry.displayTitle === entry.idInfo.phone ? '' : entry.idInfo.phone,
          iccid: entry.idInfo.iccid,
          status,
          statusTone,
          badges: entry.badges,
          disabled: false,
          count,
          keywords: entry.keywords,
          raw: entry.raw,
          _sortRank: sortRank,
          _index: index,
        }
      })
      .sort((a, b) => (a._sortRank - b._sortRank) || (b.count - a.count) || (a._index - b._index))
      .map(({ _sortRank, _index, ...opt }) => opt)

    const orphanItems = [...orphanSamples.entries()]
      .map(([fk, sample]) => {
        const count = counts.get(fk) || 0
        const idInfo = describeDesktopLineIdentity(null, sample)
        const chanLabel = formatDesktopTransportLabel(sample, null)
        const displayTitle = buildDesktopOptionTitle(null, idInfo, chanLabel, { isOrphan: true, sample })
        const badges = dedupeOptionBadges([chanLabel, '原线路已移除'], displayTitle)
        const secondary = sample?.peer ? `最近联系人 ${sample.peer}` : ''
        return {
          value: fk,
          group: '历史归档会话（原线路已移除）',
          title: displayTitle,
          phone: displayTitle === idInfo.phone ? '' : idInfo.phone,
          iccid: idInfo.iccid,
          status: `${count} 个会话`,
          statusTone: 'muted',
          badges,
          secondary,
          disabled: false,
          count,
          keywords: [
            displayTitle,
            idInfo.phone,
            idInfo.iccid,
            idInfo.carrier,
            sample?.line_id,
            sample?.card_id,
            sample?.peer,
            chanLabel,
          ].filter(Boolean),
          raw: sample,
        }
      })
      .sort((a, b) => (b.count - a.count) || String(a.title).localeCompare(String(b.title)))

    return [
      {
        value: '',
        title: '全部线路',
        status: `${convos.length} 个会话`,
        statusTone: list.some(l => isDesktopLineReady(l)) ? 'ready' : 'muted',
        disabled: false,
        keywords: ['all', '全部', '全部线路', '全部本方线路'],
      },
      ...lineItems,
      ...orphanItems,
    ]
  }

  return list.filter(Boolean).map(rawLine => {
    const entry = buildConfiguredEntry(rawLine, mode)
    if (mode === 'compose') {
      return {
        value: entry.key,
        title: entry.displayTitle,
        phone: entry.displayTitle === entry.idInfo.phone ? '' : entry.idInfo.phone,
        iccid: entry.idInfo.iccid,
        keywords: entry.keywords,
        status: entry.smsReady ? '短信就绪' : entry.baseOfflineStatus,
        statusTone: (entry.staleLocal || entry.isConflict)
          ? 'error'
          : (entry.smsReady ? 'ready' : (rawLine.enabled === false ? 'muted' : 'warning')),
        badges: entry.badges,
        disabled: !entry.smsReady,
        raw: entry.raw,
      }
    }

    return {
      value: entry.key,
      title: entry.displayTitle,
      phone: entry.displayTitle === entry.idInfo.phone ? '' : entry.idInfo.phone,
      iccid: entry.idInfo.iccid,
      keywords: entry.keywords,
      status: entry.dialReady ? '就绪' : entry.baseOfflineStatus,
      statusTone: (entry.staleLocal || entry.isConflict)
        ? 'error'
        : (entry.dialReady ? 'ready' : (rawLine.enabled === false ? 'muted' : 'warning')),
      badges: entry.badges,
      disabled: !entry.dialReady,
      raw: entry.raw,
    }
  })
}

export function formatCallDurationZh(seconds) {
  const sec = Math.max(0, Math.round(Number(seconds) || 0))
  if (sec <= 0) return ''
  const h = Math.floor(sec / 3600)
  const m = Math.floor((sec % 3600) / 60)
  const s = sec % 60
  if (h > 0) return `${h}小时${String(m).padStart(2, '0')}分`
  if (m > 0) return s > 0 ? `${m}分${s}秒` : `${m}分钟`
  return `${s}秒`
}

export function describeDesktopCallOutcome(item) {
  if (!item || typeof item !== 'object') {
    return { label: '已结束', tone: '', durationSeconds: 0, durationText: '' }
  }
  let durationSeconds = Number(item.duration_seconds || 0)
  if (!(durationSeconds > 0) && item.answered_at && item.ended_at) {
    const startMs = Date.parse(item.answered_at)
    const endMs = Date.parse(item.ended_at)
    if (Number.isFinite(startMs) && Number.isFinite(endMs) && endMs > startMs) {
      durationSeconds = Math.max(1, Math.round((endMs - startMs) / 1000))
    }
  }
  const durationText = formatCallDurationZh(durationSeconds)
  const status = String(item.status || item.state || '').trim().toLowerCase()
  const direction = String(item.direction || '').trim().toLowerCase()

  if (item.unread_missed) {
    return { label: '未接 · 未读', tone: 'err', durationSeconds: 0, durationText: '' }
  }
  if (status === 'missed' || status === 'no_answer' || status === 'no answer') {
    return { label: '未接听', tone: 'warn', durationSeconds: 0, durationText: '' }
  }
  if (status === 'rejected' || status === 'declined') {
    return { label: direction === 'out' ? '对方拒接' : '已拒接', tone: 'warn', durationSeconds: 0, durationText: '' }
  }
  if (status === 'busy') {
    return { label: '对方忙', tone: 'warn', durationSeconds: 0, durationText: '' }
  }
  if (status === 'cancelled' || status === 'canceled') {
    return { label: '已取消', tone: '', durationSeconds: 0, durationText: '' }
  }
  if (status === 'failed' || status === 'error') {
    if (item.answered_at) {
      return {
        label: durationText ? `通话中断 · ${durationText}` : '通话中断',
        tone: 'warn',
        durationSeconds,
        durationText,
      }
    }
    return { label: '呼叫失败', tone: 'err', durationSeconds: 0, durationText: '' }
  }
  if (status === 'dialing' || status === 'dialing_intent') {
    return { label: status === 'dialing_intent' ? '发起拨号' : '拨号中', tone: 'warn', durationSeconds: 0, durationText: '' }
  }
  if (status === 'answering_intent') {
    return { label: '接听中', tone: 'warn', durationSeconds: 0, durationText: '' }
  }
  if (status === 'start_unknown') {
    return { label: '状态待核对', tone: 'warn', durationSeconds: 0, durationText: '' }
  }
  if (status === 'ending') {
    return { label: '挂断中', tone: '', durationSeconds: 0, durationText: '' }
  }
  if (status === 'interrupted') {
    return {
      label: item.answered_at && durationText ? `通话中断 · ${durationText}` : '通话中断',
      tone: 'warn',
      durationSeconds,
      durationText,
    }
  }
  if (status === 'ringing') {
    return { label: '响铃中', tone: 'warn', durationSeconds: 0, durationText: '' }
  }
  if ((status === 'answered' || status === 'active' || status === 'in_call' || status === 'connected') && !item.ended_at) {
    return { label: '通话中', tone: 'ok', durationSeconds, durationText }
  }
  if (item.answered_at || status === 'answered') {
    return {
      label: durationText ? `已接通 · ${durationText}` : '已接通',
      tone: 'ok',
      durationSeconds,
      durationText,
    }
  }
  if (status === 'hangup') {
    return { label: direction === 'out' ? '已取消' : '已结束', tone: '', durationSeconds: 0, durationText: '' }
  }
  if (status === 'ended') {
    return { label: '已结束', tone: '', durationSeconds: 0, durationText: '' }
  }
  return { label: status || '已结束', tone: '', durationSeconds, durationText }
}

export function formatDesktopCompactVersion(version) {
  const raw = String(version || '').trim()
  if (!raw) return 'dev'
  const clean = raw.replace(/^v/i, '')
  if (/^[0-9a-f]{16,40}$/i.test(clean)) {
    return clean.slice(0, 8)
  }
  return clean
}

export function formatDesktopTimestamp(raw, { compact = false, includeSeconds = false, nowMs = Date.now() } = {}) {
  if (!raw) return ''
  const d = new Date(raw)
  if (!Number.isFinite(d.getTime())) return ''
  const now = new Date(nowMs)
  const pad2 = n => String(n).padStart(2, '0')
  const hhmm = `${pad2(d.getHours())}:${pad2(d.getMinutes())}${includeSeconds ? `:${pad2(d.getSeconds())}` : ''}`
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate()
  if (sameDay) {
    return compact ? hhmm : `今天 ${hhmm}`
  }
  const yest = new Date(now)
  yest.setDate(now.getDate() - 1)
  const isYesterday = d.getFullYear() === yest.getFullYear() && d.getMonth() === yest.getMonth() && d.getDate() === yest.getDate()
  if (isYesterday) {
    return compact ? '昨天' : `昨天 ${hhmm}`
  }
  const mmdd = `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`
  if (d.getFullYear() === now.getFullYear()) {
    return compact ? mmdd : `${mmdd} ${hhmm}`
  }
  return compact ? `${d.getFullYear()}-${mmdd}` : `${d.getFullYear()}-${mmdd} ${hhmm}`
}

export function formatDesktopSmsStateLabel(state) {
  const s = String(state || '').trim().toLowerCase()
  switch (s) {
    case 'delivered':
      return { text: '已送达 ✓', tone: 'ok' }
    case 'submitted':
    case 'sent':
      return { text: '已发送', tone: '' }
    case 'pending':
    case 'queued':
      return { text: '发送中…', tone: 'warn' }
    case 'failed':
    case 'error':
      return { text: '发送失败', tone: 'err' }
    case 'unknown':
    case 'uncertain':
    case 'delivery_unknown':
    case 'partial_failure':
      return { text: '回执未知', tone: 'warn' }
    default:
      return s ? { text: s, tone: '' } : { text: '', tone: '' }
  }
}

export function resolveDesktopSmsMessageState(msg) {
  if (!msg || typeof msg !== 'object') return ''
  const raw = String(msg.state || msg.delivery_state || '').trim()
  if (raw) return raw
  if (msg.kind === 'submitted' || msg.direction === 'out') return 'submitted'
  return ''
}

export function describeDesktopConversationStatus(cv) {
  if (!cv || !Array.isArray(cv.messages) || cv.messages.length === 0) {
    return { text: '', tone: '', error: '' }
  }
  let latest = null
  let latestTs = -Infinity
  for (const m of cv.messages) {
    if (!m) continue
    const ts = Date.parse(m.observed_at || m.received_at || '') || 0
    if (!latest || ts >= latestTs) {
      latest = m
      latestTs = ts
    }
  }
  if (!latest) return { text: '', tone: '', error: '' }
  const isOut = latest.kind === 'submitted' || latest.direction === 'out'
  if (!isOut) return { text: '', tone: '', error: '' }
  const badge = formatDesktopSmsStateLabel(resolveDesktopSmsMessageState(latest))
  return {
    text: badge.text,
    tone: badge.tone,
    error: String(latest.error || latest.error_code || '').trim(),
  }
}

// Stable identity key for desktop SMS & Call line selection.
// - Local lines bind to the exact (line_id, card_id, session_generation) tuple
//   so a same-reader SIM swap never lets an open compose draft silently adopt a
//   replacement SIM.
// - Hosted lines bind to (line_id, card_id, agent_hosted, host_agent_id) so an
//   open draft/filter cannot silently cross SIMs, execution modes, or hosts,
//   while remaining stable across routine execution_revision heartbeat bumps or
//   transient presence refreshes (handleSend/handleDial still pass the live
//   expected_execution_revision fence to Core on dispatch).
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
    return `${src}:${lineID}:${cardID}:agent_hosted:${hostID}`
  }
  return `${src}:${lineID}:${cardID}`
}

// Reconciles the softphone's selected line key across snapshot updates without
// silently auto-switching onto a different Core line or a replacement local SIM.
export function reconcileDesktopDialLineSelection({
  selectedLineKey = '',
  lineOptions = [],
  revokedLineBanner = '',
} = {}) {
  const list = Array.isArray(lineOptions) ? lineOptions : []
  if (!list.length) {
    if (selectedLineKey.startsWith('local:')) {
      return {
        selectedLineKey: '',
        revokedLineBanner: '原选定本机读卡器的 SIM 卡或会话已变更/离线，已清除选择；请重新明确选择呼出线路',
      }
    }
    if (selectedLineKey.startsWith('core:')) {
      return {
        selectedLineKey: '',
        revokedLineBanner: '当前 Core 线路授权已被撤销或已离线，请重新明确选择可用线路',
      }
    }
    return { selectedLineKey, revokedLineBanner }
  }
  if (selectedLineKey) {
    if (list.some(o => o && o.value === selectedLineKey)) {
      return { selectedLineKey, revokedLineBanner }
    }
    if (selectedLineKey.startsWith('local:')) {
      return {
        selectedLineKey: '',
        revokedLineBanner: '原选定本机读卡器的 SIM 卡或会话已变更/离线，已清除选择；请重新明确选择呼出线路',
      }
    }
    if (selectedLineKey.startsWith('core:')) {
      return {
        selectedLineKey: '',
        revokedLineBanner: '原选定线路授权或归属已变更/被撤销，已清除选择；请手动选择其他已授权线路',
      }
    }
    return {
      selectedLineKey: '',
      revokedLineBanner: '原选定呼出线路已变更或不可用，已清除选择；请重新明确选择呼出线路',
    }
  }
  if (revokedLineBanner) {
    return { selectedLineKey: '', revokedLineBanner }
  }
  const isOptionDialReady = o => {
    if (!o || o.disabled) return false
    const raw = o.raw
    if (!raw || raw.enabled === false) return false
    const presence = String(raw.presence_state || '').trim().toLowerCase()
    if (presence === 'offline' || presence === 'conflict') return false
    return Boolean(raw.vowifi_ready || raw.cellular_call)
  }
  const best = list.find(isOptionDialReady) || null
  return {
    selectedLineKey: best ? best.value : '',
    revokedLineBanner: '',
  }
}

export function resolveDesktopSmsLineFilterSync(nextFilterValue = '') {
  const val = String(nextFilterValue || '')
  if (!val || val.startsWith('orphan:')) {
    return ''
  }
  return val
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
