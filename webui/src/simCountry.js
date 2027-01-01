import countries from '../../go-runtime/internal/linecatalog/mcc_country.json' with { type: 'json' }

const NANP_CANADA_NPAS = new Set([
  '204', '226', '236', '249', '250', '263', '289',
  '306', '343', '354', '365', '367', '368', '382', '387',
  '403', '416', '418', '428', '431', '437', '438', '450', '468', '474',
  '506', '514', '519', '548', '579', '581', '584', '587',
  '604', '613', '639', '647', '672', '683',
  '705', '709', '742', '753', '778', '780', '782',
  '807', '819', '825', '867', '873', '879',
  '902', '905', '942',
])

const NANP_TERRITORY_NPAS = {
  '242': 'bs',
  '246': 'bb',
  '264': 'ai',
  '268': 'ag',
  '284': 'vg',
  '340': 'vi',
  '345': 'ky',
  '441': 'bm',
  '473': 'gd',
  '649': 'tc',
  '658': 'jm',
  '664': 'ms',
  '670': 'mp',
  '671': 'gu',
  '684': 'as',
  '721': 'sx',
  '758': 'lc',
  '767': 'dm',
  '784': 'vc',
  '787': 'pr',
  '809': 'do',
  '829': 'do',
  '849': 'do',
  '868': 'tt',
  '869': 'kn',
  '876': 'jm',
  '939': 'pr',
}

// ITU-T E.164 2-digit country calling codes (aligned with go-runtime/internal/numberpolicy).
const E164_CC2 = {
  '20': 'eg', '27': 'za',
  '30': 'gr', '31': 'nl', '32': 'be', '33': 'fr', '34': 'es', '36': 'hu', '39': 'it',
  '40': 'ro', '41': 'ch', '43': 'at', '44': 'gb', '45': 'dk', '46': 'se', '47': 'no', '48': 'pl', '49': 'de',
  '51': 'pe', '52': 'mx', '53': 'cu', '54': 'ar', '55': 'br', '56': 'cl', '57': 'co', '58': 've',
  '60': 'my', '61': 'au', '62': 'id', '63': 'ph', '64': 'nz', '65': 'sg', '66': 'th',
  '81': 'jp', '82': 'kr', '84': 'vn', '86': 'cn',
  '90': 'tr', '91': 'in', '92': 'pk', '93': 'af', '94': 'lk', '95': 'mm', '98': 'ir',
}

// ITU-T E.164 3-digit country calling codes (aligned with go-runtime/internal/numberpolicy).
const E164_CC3 = {
  '211': 'ss', '212': 'ma', '213': 'dz', '216': 'tn', '218': 'ly',
  '220': 'gm', '221': 'sn', '222': 'mr', '223': 'ml', '224': 'gn', '225': 'ci', '226': 'bf', '227': 'ne', '228': 'tg', '229': 'bj',
  '230': 'mu', '231': 'lr', '232': 'sl', '233': 'gh', '234': 'ng', '235': 'td', '236': 'cf', '237': 'cm', '238': 'cv', '239': 'st',
  '240': 'gq', '241': 'ga', '242': 'cg', '243': 'cd', '244': 'ao', '245': 'gw', '246': 'io', '247': 'ac', '248': 'sc', '249': 'sd',
  '250': 'rw', '251': 'et', '252': 'so', '253': 'dj', '254': 'ke', '255': 'tz', '256': 'ug', '257': 'bi', '258': 'mz',
  '260': 'zm', '261': 'mg', '262': 're', '263': 'zw', '264': 'na', '265': 'mw', '266': 'ls', '267': 'bw', '268': 'sz', '269': 'km',
  '290': 'sh', '291': 'er', '297': 'aw', '298': 'fo', '299': 'gl',
  '350': 'gi', '351': 'pt', '352': 'lu', '353': 'ie', '354': 'is', '355': 'al', '356': 'mt', '357': 'cy', '358': 'fi', '359': 'bg',
  '370': 'lt', '371': 'lv', '372': 'ee', '373': 'md', '374': 'am', '375': 'by', '376': 'ad', '377': 'mc', '378': 'sm', '379': 'va',
  '380': 'ua', '381': 'rs', '382': 'me', '383': 'xk', '385': 'hr', '386': 'si', '387': 'ba', '389': 'mk',
  '420': 'cz', '421': 'sk', '423': 'li',
  '500': 'fk', '501': 'bz', '502': 'gt', '503': 'sv', '504': 'hn', '505': 'ni', '506': 'cr', '507': 'pa', '508': 'pm', '509': 'ht',
  '590': 'gp', '591': 'bo', '592': 'gy', '593': 'ec', '594': 'gf', '595': 'py', '596': 'mq', '597': 'sr', '598': 'uy', '599': 'cw',
  '670': 'tl', '672': 'nf', '673': 'bn', '674': 'nr', '675': 'pg', '676': 'to', '677': 'sb', '678': 'vu', '679': 'fj',
  '680': 'pw', '681': 'wf', '682': 'ck', '683': 'nu', '685': 'ws', '686': 'ki', '687': 'nc', '688': 'tv', '689': 'pf',
  '690': 'tk', '691': 'fm', '692': 'mh',
  '850': 'kp', '852': 'hk', '853': 'mo', '855': 'kh', '856': 'la',
  '880': 'bd', '886': 'tw',
  '960': 'mv', '961': 'lb', '962': 'jo', '963': 'sy', '964': 'iq', '965': 'kw', '966': 'sa', '967': 'ye', '968': 'om',
  '970': 'ps', '971': 'ae', '972': 'il', '973': 'bh', '974': 'qa', '975': 'bt', '976': 'mn', '977': 'np',
  '992': 'tj', '993': 'tm', '994': 'az', '995': 'ge', '996': 'kg', '998': 'uz',
}

// ITU-T E.118 ICCID prefix table (longest prefix match first).
const E118_ICCID_PREFIXES = [
  ['89852', 'hk'],
  ['89853', 'mo'],
  ['89886', 'tw'],
  ['89302', 'ca'],
  ['8986', 'cn'],
  ['8944', 'gb'],
  ['8981', 'jp'],
  ['8982', 'kr'],
  ['8933', 'fr'],
  ['8949', 'de'],
  ['8965', 'sg'],
  ['8961', 'au'],
  ['8901', 'us'],
  ['897', 'ru'],
]

const NANP_ZONE = new Set([
  'us', 'ca', 'pr', 'vi', 'gu', 'as', 'mp', 'jm', 'bb', 'bs', 'bm', 'do', 'tt',
  'ag', 'ai', 'dm', 'gd', 'kn', 'lc', 'ms', 'tc', 'vc', 'vg', 'ky', 'sx',
])
const ZONE_7 = new Set(['ru', 'kz'])

const COUNTRY_NAMES_ZH = {
  cn: '中国大陆',
  gb: '英国',
  hk: '中国香港',
  mo: '中国澳门',
  tw: '中国台湾',
  us: '美国',
  ca: '加拿大',
  jp: '日本',
  kr: '韩国',
  fr: '法国',
  de: '德国',
  sg: '新加坡',
  au: '澳大利亚',
  ru: '俄罗斯',
  kz: '哈萨克斯坦',
}

export function normalizeCountryCode(raw) {
  const cc = String(raw ?? '').trim().toLowerCase()
  if (cc === 'uk') return 'gb'
  if (!/^[a-z]{2}$/.test(cc)) return ''
  return cc
}

// Same legacy MDD table and padding as linecatalog.CountryForMCC. Not roaming location.
export function simHomeCountry(mcc) {
  const raw = countries[String(mcc ?? '').trim().padStart(3, '0')] || ''
  return normalizeCountryCode(raw)
}

export function resolveCountryFromICCID(iccid) {
  const digits = String(iccid ?? '').replace(/\D/g, '')
  if (digits.length < 4 || !digits.startsWith('89')) return ''
  for (const [prefix, country] of E118_ICCID_PREFIXES) {
    if (digits.startsWith(prefix)) return country
  }
  return ''
}

export function normalizeDesktopDialTarget(value) {
  let number = String(value ?? '').replace(/[\s().-]/g, '')
  if (number.startsWith('00')) number = `+${number.slice(2)}`
  if (/^\d{2,6}$/.test(number)) return number
  return /^\+[1-9]\d{5,14}$/.test(number) ? number : ''
}

export function parseDialTargetCountry(value) {
  let compact = String(value ?? '').replace(/[\s().-]/g, '')
  if (!compact) return null
  // 2-6 digit short codes bypass cross-country checks.
  if (/^\d{2,6}$/.test(compact)) return null
  // Convert international 00 prefix -> +; single-leading-0 trunk numbers fail open (null).
  if (compact.startsWith('00')) {
    compact = `+${compact.slice(2)}`
  }
  if (!compact.startsWith('+')) return null
  const digits = compact.slice(1)
  if (!/^[1-9]\d*$/.test(digits)) return null

  if (digits[0] === '1') {
    if (digits.length < 4) return null
    const npa = digits.slice(1, 4)
    if (NANP_CANADA_NPAS.has(npa)) return 'ca'
    if (NANP_TERRITORY_NPAS[npa]) return NANP_TERRITORY_NPAS[npa]
    return 'us'
  }
  if (digits[0] === '7') {
    if (digits.length < 2) return null
    return digits[1] === '6' || digits[1] === '7' ? 'kz' : 'ru'
  }
  if (digits.length >= 3) {
    const cc3 = E164_CC3[digits.slice(0, 3)]
    if (cc3) return cc3
  }
  if (digits.length >= 2) {
    const cc2 = E164_CC2[digits.slice(0, 2)]
    if (cc2) return cc2
  }
  return null
}

function extractMCC(raw) {
  const s = String(raw ?? '').trim()
  if (!s) return ''
  const head = s.split(/[-_/]/)[0].replace(/\D/g, '')
  if (head.length >= 3) return head.slice(0, 3)
  return ''
}

// Resolves SIM home country strictly from msisdn -> mcc/mcc_mnc -> card_id/iccid.
// NEVER reads egress_country or proxy_country; returns '' (fail-open) when unknown.
export function resolveLineHomeCountry(line) {
  if (!line || typeof line !== 'object') return ''
  for (const msisdn of [line.msisdn, line.number, line.sim?.msisdn]) {
    const clean = String(msisdn ?? '').trim()
    if (!clean) continue
    const byMsisdn = parseDialTargetCountry(clean)
    if (byMsisdn) return normalizeCountryCode(byMsisdn)
  }
  for (const mccCandidate of [line.mcc, line.mcc_mnc, line.sim?.mcc, line.sim?.mcc_mnc]) {
    const mcc = extractMCC(mccCandidate)
    if (!mcc) continue
    const byMcc = simHomeCountry(mcc)
    if (byMcc) return byMcc
  }
  for (const iccidCandidate of [line.card_id, line.iccid, line.sim?.iccid]) {
    const iccid = String(iccidCandidate ?? '').trim()
    if (!iccid) continue
    const byIccid = resolveCountryFromICCID(iccid)
    if (byIccid) return byIccid
  }
  return ''
}

export function callingZone(countryCode) {
  const cc = normalizeCountryCode(countryCode)
  if (!cc) return ''
  if (NANP_ZONE.has(cc)) return 'nanp'
  if (ZONE_7.has(cc)) return 'zone7'
  return cc
}

export function formatCountryName(countryCode, language = 'zh') {
  const cc = normalizeCountryCode(countryCode)
  if (!cc) return ''
  const isZh = String(language || 'zh').toLowerCase().startsWith('zh')
  if (isZh && COUNTRY_NAMES_ZH[cc]) {
    return `${COUNTRY_NAMES_ZH[cc]} (${cc.toUpperCase()})`
  }
  try {
    const display = new Intl.DisplayNames([isZh ? 'zh-CN' : 'en'], { type: 'region' }).of(cc.toUpperCase())
    if (display) return `${display} (${cc.toUpperCase()})`
  } catch {
    // ignore Intl fallback
  }
  return cc.toUpperCase()
}

export function checkCrossCountryDial(line, dialInput, language = 'zh') {
  const lineCountry = resolveLineHomeCountry(line)
  const targetCountry = parseDialTargetCountry(dialInput) || ''
  const lineZone = callingZone(lineCountry)
  const targetZone = callingZone(targetCountry)
  const crossCountry = Boolean(lineZone && targetZone && lineZone !== targetZone)
  return {
    crossCountry,
    lineCountry,
    targetCountry,
    lineCountryName: formatCountryName(lineCountry, language),
    targetCountryName: formatCountryName(targetCountry, language),
  }
}
