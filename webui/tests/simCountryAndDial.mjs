import assert from 'node:assert/strict'
import {
  callingZone,
  checkCrossCountryDial,
  formatCountryName,
  normalizeCountryCode,
  normalizeDesktopDialTarget,
  parseDialTargetCountry,
  resolveCountryFromICCID,
  resolveLineHomeCountry,
  simHomeCountry,
} from '../src/simCountry.js'

// 1. Country normalization & legacy MCC lookup ('uk' -> 'gb', 'na' Namibia allowed, 'n/a' rejected)
assert.equal(normalizeCountryCode('UK'), 'gb')
assert.equal(normalizeCountryCode('gb'), 'gb')
assert.equal(normalizeCountryCode('NA'), 'na')
assert.equal(normalizeCountryCode('N/A'), '')
assert.equal(simHomeCountry('234'), 'gb')
assert.equal(simHomeCountry('460'), 'cn')
assert.equal(simHomeCountry('649'), 'na')
assert.equal(simHomeCountry('901'), '')

// 2. ITU-T E.118 ICCID prefix resolution (longest prefix first)
assert.equal(resolveCountryFromICCID('8985200000000001234'), 'hk')
assert.equal(resolveCountryFromICCID('8985300000000001234'), 'mo')
assert.equal(resolveCountryFromICCID('8988600000000001234'), 'tw')
assert.equal(resolveCountryFromICCID('8930200000000001234'), 'ca')
assert.equal(resolveCountryFromICCID('8986010000000001234'), 'cn')
assert.equal(resolveCountryFromICCID('8944110000000001234'), 'gb')
assert.equal(resolveCountryFromICCID('8981100000000001234'), 'jp')
assert.equal(resolveCountryFromICCID('8982100000000001234'), 'kr')
assert.equal(resolveCountryFromICCID('8933100000000001234'), 'fr')
assert.equal(resolveCountryFromICCID('8949100000000001234'), 'de')
assert.equal(resolveCountryFromICCID('8965100000000001234'), 'sg')
assert.equal(resolveCountryFromICCID('8961100000000001234'), 'au')
assert.equal(resolveCountryFromICCID('8901260000000001234'), 'us')
assert.equal(resolveCountryFromICCID('8970100000000001234'), 'ru')
assert.equal(resolveCountryFromICCID('1234567890'), '')

// 3. SIM home country precedence: msisdn -> mcc/mcc_mnc -> card_id/iccid; NEVER egress_country!
assert.equal(
  resolveLineHomeCountry({ msisdn: '+447700900123', mcc_mnc: '460-01', card_id: '8986010000000001234', egress_country: 'us' }),
  'gb',
)
assert.equal(
  resolveLineHomeCountry({ mcc_mnc: '234-15', card_id: '8986010000000001234', egress_country: 'us' }),
  'gb',
)
assert.equal(
  resolveLineHomeCountry({ mcc: '460', card_id: '8944110000000001234', egress_country: 'de' }),
  'cn',
)
assert.equal(
  resolveLineHomeCountry({ card_id: '8985200000000001234', egress_country: 'gb' }),
  'hk',
)
assert.equal(
  resolveLineHomeCountry({ mcc: '', mcc_mnc: '234-15', card_id: '8986010000000001234', egress_country: 'us' }),
  'gb',
)
assert.equal(
  resolveLineHomeCountry({ card_id: 'non-iccid-token', iccid: '8985200000000001234', egress_country: 'gb' }),
  'hk',
)
// egress_country alone MUST fail open ('') and NEVER be treated as SIM home country
assert.equal(
  resolveLineHomeCountry({ line_id: 'line-no-sim-id', egress_country: 'gb' }),
  '',
)
assert.equal(resolveLineHomeCountry(null), '')

// 4. Dial target normalization & country parsing
assert.equal(normalizeDesktopDialTarget('0044 20 7946 0000'), '+442079460000')
assert.equal(normalizeDesktopDialTarget('+86 (138) 0013-8000'), '+8613800138000')
assert.equal(normalizeDesktopDialTarget('10086'), '10086')
assert.equal(normalizeDesktopDialTarget('999'), '999')
assert.equal(normalizeDesktopDialTarget('07700900123'), '')
assert.equal(normalizeDesktopDialTarget('abc'), '')
// Incomplete 00-prefixed international numbers must normalize to +<digits> FIRST and fail validation (matching Go backend & goCallMedia.js)
assert.equal(normalizeDesktopDialTarget('0044'), '')
assert.equal(normalizeDesktopDialTarget('00'), '')

assert.equal(parseDialTargetCountry('+447700900123'), 'gb')
assert.equal(parseDialTargetCountry('00447700900123'), 'gb')
assert.equal(parseDialTargetCountry('+8613800138000'), 'cn')
assert.equal(parseDialTargetCountry('0085251234567'), 'hk')
// Single-0 trunk domestic numbers MUST fail open (null)
assert.equal(parseDialTargetCountry('07700900123'), null)
assert.equal(parseDialTargetCountry('02079460000'), null)
// 2-6 digit short codes bypass cross-country checks (null)
assert.equal(parseDialTargetCountry('10086'), null)
assert.equal(parseDialTargetCountry('999'), null)
assert.equal(parseDialTargetCountry('123456'), null)

// NANP (+1) & +7 shared calling zones
assert.equal(parseDialTargetCountry('+14155550100'), 'us')
assert.equal(parseDialTargetCountry('+14165550100'), 'ca')
assert.equal(parseDialTargetCountry('+17875550100'), 'pr')
assert.equal(parseDialTargetCountry('+74951234567'), 'ru')
assert.equal(parseDialTargetCountry('+77011234567'), 'kz')
assert.equal(callingZone('us'), 'nanp')
assert.equal(callingZone('ca'), 'nanp')
assert.equal(callingZone('pr'), 'nanp')
assert.equal(callingZone('ru'), 'zone7')
assert.equal(callingZone('kz'), 'zone7')

// 5. Cross-country dial detection (including shared zones & fail-open edge cases)
const cnLineWithUkEgress = { msisdn: '+8613800138000', egress_country: 'gb' }
const cnToUk = checkCrossCountryDial(cnLineWithUkEgress, '+447700900123')
assert.equal(cnToUk.crossCountry, true)
assert.equal(cnToUk.lineCountry, 'cn')
assert.equal(cnToUk.targetCountry, 'gb')
assert.match(formatCountryName('cn', 'zh'), /中国大陆/)

const cnToUk00 = checkCrossCountryDial(cnLineWithUkEgress, '00447700900123')
assert.equal(cnToUk00.crossCountry, true)
assert.equal(cnToUk00.targetCountry, 'gb')

const cnToCn = checkCrossCountryDial(cnLineWithUkEgress, '+8613900139000')
assert.equal(cnToCn.crossCountry, false)

const cnToShortCode = checkCrossCountryDial(cnLineWithUkEgress, '10086')
assert.equal(cnToShortCode.crossCountry, false)

const ukToTrunk0 = checkCrossCountryDial({ mcc_mnc: '234-15' }, '07700900123')
assert.equal(ukToTrunk0.crossCountry, false)

const unknownLineToUk = checkCrossCountryDial({ egress_country: 'cn' }, '+447700900123')
assert.equal(unknownLineToUk.crossCountry, false)

// Shared zone calls MUST NOT trigger false cross-country alerts
assert.equal(checkCrossCountryDial({ msisdn: '+14155550100' }, '+14165550100').crossCountry, false)
assert.equal(checkCrossCountryDial({ msisdn: '+12025550100' }, '+17875550100').crossCountry, false)
assert.equal(checkCrossCountryDial({ msisdn: '+74951234567' }, '+77011234567').crossCountry, false)
// Cross-zone from NANP -> UK DOES trigger
assert.equal(checkCrossCountryDial({ msisdn: '+14155550100' }, '+447700900123').crossCountry, true)

console.log('simCountryAndDial.mjs PASS')
