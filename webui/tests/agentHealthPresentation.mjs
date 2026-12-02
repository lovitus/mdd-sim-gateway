import assert from 'node:assert/strict'
import { agentHealthPresentation, agentHeartbeatAge, agentHealthEnumLabel, normalizeCoreAgentHealth } from '../src/agentHealthPresentation.js'

const location = normalizeCoreAgentHealth({ agent_id: 'agent-a', topology: { host: {
  platform: 'linux', hostname: 'modem-host', os_name: 'Ubuntu', os_version: '24.04',
  kernel_version: '6.8', addresses: ['192.0.2.10'], build_version: 'revision-a',
} } })
assert.equal(location.meta.hostname, 'modem-host')
assert.equal(location.meta.os_version, '24.04')
assert.deepEqual(location.meta.addresses, ['192.0.2.10'])
assert.deepEqual(normalizeCoreAgentHealth({agent_id:'legacy'}).meta.addresses, [])

const agent = (connection, overall = 'healthy', reporting = true) => ({
  reporting, connection, snapshot: { overall },
})

assert.deepEqual(agentHealthPresentation(agent('fresh'), 'zh'), {
  state: 'on', label: '在线 · 正常',
})
assert.equal(agentHealthPresentation(agent('delayed'), 'en').state, 'degraded')
assert.equal(agentHealthPresentation(agent('offline'), 'en').state, 'error')
assert.equal(agentHealthPresentation({ reporting: false, connection: 'offline', snapshot: {} }, 'en').state, 'error')
assert.equal(agentHealthPresentation(agent('stopped'), 'en').state, 'off')
assert.equal(agentHealthPresentation(agent('fresh', 'unsupported'), 'zh').label,
	'在线 · 此版本未上报主机健康')
assert.equal(agentHealthPresentation(agent('unreported', 'healthy', false), 'en').state,
  'unsupported')

const now = 1_000_000
assert.equal(agentHeartbeatAge(995, now, 'zh'), '刚刚')
assert.equal(agentHeartbeatAge(970, now, 'en'), '30s ago')
assert.equal(agentHeartbeatAge(800, now, 'zh'), '3 分钟前')
assert.equal(agentHeartbeatAge(null, now, 'en'), '—')
assert.equal(agentHealthEnumLabel('runtime', 'cleanup_blocked', 'zh'), '正在安全收敛通话')
assert.equal(agentHealthEnumLabel('storage', 'critical', 'zh'), '空间严重不足')
assert.equal(agentHealthEnumLabel('isolation', 'ok', 'zh'), '正常')
assert.equal(agentHealthEnumLabel('manager', 'scm', 'zh'), 'Windows 服务')

const core = normalizeCoreAgentHealth({
  agent_id: 'agent-1',
  process_generation: 'process-1',
  last_seen: '2026-08-28T12:00:10Z',
  last_report: '2026-08-28T12:00:08Z',
  topology: {
		host: { schema_version: 1, platform: 'macos', architecture: 'arm64', build_version: 'revision-1',
			host_mode: 'gui', manager: 'gui', session_scope: 'user', config_state: 'ok',
			token_configured: true, modem_enabled: true,
			storage: { state: 'ok', total_bytes: 1000, free_bytes: 400, used_percent: 60 } },
    reader_condition: 'ready',
    readers: [{ reader_name: 'Reader A', card_present: true, card_id: '89440001', identity_state: 'identified' }],
		modem_condition: 'ready', modems: [{ network: { data_guard: 'protected' } }],
  },
}, '2026-08-28T12:00:10Z')
assert.equal(core.id, 'agent-1')
assert.equal(core.connection, 'fresh')
assert.equal(core.snapshot.overall, 'healthy')
assert.equal(core.attachments.readers_online, 1)
assert.equal(core.attachments.modems_online, 1)
assert.equal(core.meta.platform, 'macos')
assert.equal(core.snapshot.resources.storage.used_percent, 60)
assert.equal(core.topology.readers[0].card_id, '89440001')

const legacy = normalizeCoreAgentHealth({
	agent_id: 'legacy', last_seen: '2026-08-28T12:00:10Z', last_report: '2026-08-28T12:00:08Z',
	topology: { reader_condition: 'ready', readers: [] },
}, '2026-08-28T12:00:10Z')
assert.equal(legacy.reporting, false)
assert.equal(legacy.connection, 'unreported')
assert.equal(legacy.snapshot.overall, 'unsupported')
assert.equal(agentHealthPresentation(legacy, 'en').label, 'Health not reported by this version')

const delayed = normalizeCoreAgentHealth({
  agent_id: 'agent-2',
  last_seen: '2026-08-28T12:00:10Z',
  last_report: '2026-08-28T11:59:00Z',
	topology: { host: { schema_version: 1, platform: 'linux', architecture: 'amd64', build_version: 'revision-2',
		host_mode: 'service', manager: 'systemd', session_scope: 'machine', config_state: 'ok',
		token_configured: true, modem_enabled: false,
		storage: { state: 'ok', total_bytes: 1000, free_bytes: 500, used_percent: 50 } },
		reader_condition: 'recovering', reader_detail: 'PC/SC unavailable', readers: [], modem_condition: 'disabled', modems: [] },
}, '2026-08-28T12:00:10Z')
assert.equal(delayed.connection, 'delayed')
assert.equal(delayed.snapshot.overall, 'degraded')
assert.equal(delayed.snapshot.runtime.last_error_code, 'PC/SC unavailable')

console.log('Agent health presentation tests passed')

const withoutModem = { ...core, agent_id: 'reader-host', last_report: '2026-08-28T12:00:08Z',
  topology: { ...core.topology, modems: [] } }
const noModemBefore = JSON.stringify(withoutModem)
const present = snapshot => normalizeCoreAgentHealth(snapshot, '2026-08-28T12:00:10Z')
assert.equal(present(withoutModem).snapshot.isolation.state, 'not_applicable')
assert.equal(present(withoutModem).snapshot.overall, 'healthy')
assert.equal(JSON.stringify(withoutModem), noModemBefore, 'presentation must never change retained modem policy')
assert.equal(withoutModem.topology.host.modem_enabled, true, 'removing hardware must not disable future isolation')
for (const [guard, expected] of [['protected', 'healthy'], ['failed', 'degraded'], ['unmanaged', 'degraded'], ['', 'degraded']]) {
  const reinserted = {...withoutModem, topology: {...withoutModem.topology, modems: [{network:{data_guard:guard}}]}}
  assert.equal(present(reinserted).snapshot.overall, expected, `reinserted ${guard} must be re-evaluated`)
}
const mixed = {...withoutModem, topology: {...withoutModem.topology, modems: [{network:{data_guard:'protected'}},{network:{data_guard:'unmanaged'}}]}}
assert.equal(present(mixed).snapshot.overall, 'degraded', 'one protected modem cannot hide an unprotected modem')
const diskWarning = {...withoutModem, topology:{...withoutModem.topology, host:{...core.topology.host, storage:{state:'warning',used_percent:88,free_bytes:30*1024**3}}}}
assert.deepEqual(present(diskWarning).snapshot.issues.map(issue=>issue.code), ['storage_warning'])
assert.equal(present(diskWarning).snapshot.issues[0].automatic,false)
const unknownDiscovery = {...withoutModem, topology:{...withoutModem.topology, modem_condition:'recovering',modem_detail:'probe failed'}}
assert.equal(present(unknownDiscovery).snapshot.overall,'degraded', 'failed discovery is not proof of hardware absence')
const {agentHealthPresentation: copiedPresentation} = await import('../src/mdd/agentHealthPresentation.js')
assert.equal(copiedPresentation, agentHealthPresentation, 'both UIs must use the same health logic')

import {
  buildAgentDeployCommands,
  compareAgentVersion,
  correlateAgentFleet,
  sanitizeAgentMetadataDraft,
} from '../src/mdd/agentFleet.js'

assert.equal(compareAgentVersion('v2.3.0', '2.3.0'), 'latest')
assert.equal(compareAgentVersion('1bfcf9a', '2.3.0'), 'outdated')
assert.equal(compareAgentVersion('', '2.3.0'), 'unreported')

const sanitized = sanitizeAgentMetadataDraft({
  label: `  UK Node\x00  `,
  region: 'EU-West\t',
  notes: 'Line 1\nLine 2\x07',
})
assert.deepEqual(sanitized, { label: 'UK Node', region: 'EU-West', notes: 'Line 1\nLine 2' })

const fleet = correlateAgentFleet({
  liveAgents: [normalizeCoreAgentHealth({
    agent_id: 'mac-online',
    label: 'Mac Reader',
    region: 'APAC',
    last_seen: '2026-12-02T12:00:00Z',
    last_report: '2026-12-02T12:00:00Z',
    topology: { host: { platform: 'macos', architecture: 'arm64', build_version: '1bfcf9a', storage: { state: 'ok', used_percent: 45 } }, readers: [{ reader_name: 'R1' }], modems: [] },
  }, '2026-12-02T12:00:02Z')],
  credentials: {
    mode: 'scoped',
    active: ['mac-online', 'arm64-offline'],
    revoked: ['old-revoked'],
    metadata: { 'arm64-offline': { label: 'ARM64 Box', region: 'EU' } },
  },
  devices: [{ id: 'dev-1', agent_id: 'arm64-offline', device_type: 'reader', present: false, sim: { iccid: '89441100001234562420' } }],
  coreVersion: '2.3.0',
})
assert.equal(fleet.summary.total, 2)
assert.equal(fleet.summary.connected, 1)
assert.equal(fleet.summary.offline, 1)
assert.equal(fleet.summary.outdated, 1)
assert.equal(fleet.rows[0].id, 'arm64-offline', 'offline hosts with hardware surface first')
assert.equal(fleet.rows[0].displayTitle, 'ARM64 Box')
assert.equal(fleet.rows[0].simsCount, 1)

const linuxEnrollMasked = buildAgentDeployCommands({
  osTab: 'linux-systemd',
  linuxArch: 'arm64',
  mode: 'enroll',
  releaseVersion: '2.3.0',
  connectionBundle: JSON.stringify({ kind: 'mdd-agent-connection', version: 1, agent_id: 'agent-x', server_token: 'super-secret-token-value' }),
  maskSecret: true,
})
assert.match(linuxEnrollMasked, /config enroll -config \/var\/lib\/mdd-agent\/config\.json -stdin/)
assert.doesNotMatch(linuxEnrollMasked, /super-secret-token-value/, 'masked preview must hide secret token')
const linuxEnrollCopy = buildAgentDeployCommands({
  osTab: 'linux-systemd',
  linuxArch: 'arm64',
  mode: 'enroll',
  releaseVersion: '2.3.0',
  connectionBundle: JSON.stringify({ kind: 'mdd-agent-connection', version: 1, agent_id: 'agent-x', server_token: 'super-secret-token-value' }),
  maskSecret: false,
})
assert.match(linuxEnrollCopy, /super-secret-token-value/, 'copied runnable command includes scoped token')
assert.match(linuxEnrollCopy, /install-linux-agent\.sh preflight/, 'Linux ARM64 fresh enroll uses install-linux-agent.sh preflight/install')
assert.match(linuxEnrollCopy, /start-preflight --candidate/)

const linuxArm64Upgrade = buildAgentDeployCommands({
  osTab: 'linux-systemd',
  linuxArch: 'arm64',
  mode: 'upgrade',
  releaseVersion: '2.3.0',
})
assert.doesNotMatch(linuxArm64Upgrade, /install-linux-agent\.sh\b/, 'Linux ARM64 upgrade must never invoke fresh-only install-linux-agent.sh actions (preflight/install/start-preflight)')
assert.match(linuxArm64Upgrade, /sha256sum --check --strict SHA256SUMS/)
assert.match(linuxArm64Upgrade, /\/opt\/mdd-agent\/releases\/\$REV/)
assert.match(linuxArm64Upgrade, /config show -config \/var\/lib\/mdd-agent\/config\.json \| jq -e '\.ready == true' >\/dev\/null/)
assert.match(linuxArm64Upgrade, /sudo systemctl daemon-reload && sudo systemctl restart mdd-agent\.service/)

const linuxAmd64Systemd = buildAgentDeployCommands({
  osTab: 'linux-systemd',
  linuxArch: 'amd64',
  mode: 'enroll',
  releaseVersion: '2.3.0',
})
assert.match(linuxAmd64Systemd, /mdd-2\.3\.0-linux-amd64\.tar\b/, 'Linux amd64 must use uncompressed mdd-<ver>-linux-amd64.tar')
assert.doesNotMatch(linuxAmd64Systemd, /mdd-linux-amd64\.tar\.gz|\/bin\/mdd-agent|\/systemd\/mdd-agent\.service/)
assert.match(linuxAmd64Systemd, /tar -xf mdd-2\.3\.0-linux-amd64\.tar/)
assert.match(linuxAmd64Systemd, /install -d -m 0700 \/var\/lib\/mdd-agent/)
assert.match(linuxAmd64Systemd, /mdd-call-audio-helper/)

const linuxAmd64Embedded = buildAgentDeployCommands({
  osTab: 'linux-embedded',
  linuxArch: 'amd64',
  mode: 'upgrade',
  releaseVersion: '2.3.0',
})
assert.match(linuxAmd64Embedded, /mdd-2\.3\.0-linux-amd64\.tar\b/)
assert.doesNotMatch(linuxAmd64Embedded, /mdd-linux-amd64\.tar\.gz/)

const winEnroll = buildAgentDeployCommands({
  osTab: 'windows',
  mode: 'enroll',
  releaseVersion: '2.3.0',
})
assert.match(winEnroll, /MDD\\GoAgent\\bin/, 'Windows enroll extracts to persistent ProgramData directory')
assert.match(winEnroll, /service-install -config \$config/)
assert.match(winEnroll, /service-start -config \$config/)
assert.doesNotMatch(winEnroll, /install-windows-agent\.ps1/, 'Windows fresh enroll must not call upgrade-only install-windows-agent.ps1')

const winUpgrade = buildAgentDeployCommands({
  osTab: 'windows',
  mode: 'upgrade',
  releaseVersion: '2.3.0',
})
assert.match(winUpgrade, /install-windows-agent\.ps1 -Action Preflight/)
assert.match(winUpgrade, /install-windows-agent\.ps1 -Action Install/)
assert.doesNotMatch(winUpgrade, /service-install/)

const macCommands = buildAgentDeployCommands({
  osTab: 'macos',
  mode: 'upgrade',
  releaseVersion: '2.3.0',
})
assert.match(macCommands, /deployment="\$HOME\/Library\/Application Support\/MDD Agent\/deployment"/)
assert.doesNotMatch(macCommands, /deployment\.json/, 'macOS --state must pass state directory, never deployment.json')
