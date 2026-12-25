const LOCAL_META_KEY = 'mdd_fleet_local_meta_v1'
const KNOWN_AGENTS_KEY = 'mdd_fleet_known_agents_v1'

export function normalizeVersionTag(value) {
  return String(value || '').trim().replace(/^v/i, '')
}

export function compareAgentVersion(agentVersion, coreVersion) {
  const a = normalizeVersionTag(agentVersion)
  if (!a) return 'unreported'
  const c = normalizeVersionTag(coreVersion)
  if (!c) return 'unknown'
  return a === c ? 'latest' : 'outdated'
}

export function agentPlatformCategory(platform, arch) {
  const p = String(platform || '').trim().toLowerCase()
  const a = String(arch || '').trim().toLowerCase()
  if (p === 'linux') {
    if (a === 'arm64' || a === 'aarch64') return 'linux-arm64'
    if (a === 'amd64' || a === 'x86_64') return 'linux-amd64'
    return 'linux'
  }
  if (p === 'windows') return 'windows'
  if (p === 'macos' || p === 'darwin') return 'macos'
  if (p === 'android') return 'android'
  return 'unknown'
}

export function agentPlatformLabel(platform, arch, t = v => v) {
  const p = String(platform || '').trim().toLowerCase()
  const a = String(arch || '').trim()
  if (p === 'linux') return a ? `Linux ${a}` : 'Linux'
  if (p === 'windows') return a ? `Windows ${a}` : 'Windows'
  if (p === 'macos' || p === 'darwin') return a ? `macOS ${a}` : 'macOS'
  if (p === 'android') return a ? `Android ${a}` : 'Android'
  return t('Platform unreported')
}

export function defaultDeployTabForAgent(agent) {
  const p = String(agent?.meta?.platform || '').trim().toLowerCase()
  if (p === 'windows') return 'windows'
  if (p === 'macos' || p === 'darwin') return 'macos'
  if (p === 'android') return 'android'
  if (p === 'linux') {
    const manager = String(agent?.snapshot?.manager?.kind || '').toLowerCase()
    return manager === 'cli' ? 'linux-embedded' : 'linux-systemd'
  }
  return 'linux-systemd'
}

export function loadLocalAgentMeta(storage = globalThis.localStorage) {
  try {
    const raw = storage?.getItem(LOCAL_META_KEY)
    return raw ? JSON.parse(raw) : {}
  } catch {
    return {}
  }
}

export function saveLocalAgentMeta(agentId, meta, storage = globalThis.localStorage) {
  try {
    const current = loadLocalAgentMeta(storage)
    const next = { ...current }
    if (!meta?.label && !meta?.region && !meta?.notes) delete next[agentId]
    else next[agentId] = { label: meta.label || '', region: meta.region || '', notes: meta.notes || '', updated_at: new Date().toISOString() }
    storage?.setItem(LOCAL_META_KEY, JSON.stringify(next))
    return next
  } catch {
    return {}
  }
}

export function loadKnownAgentsCache(storage = globalThis.localStorage) {
  try {
    const raw = storage?.getItem(KNOWN_AGENTS_KEY)
    return raw ? JSON.parse(raw) : {}
  } catch {
    return {}
  }
}

export function rememberLiveAgents(liveAgents = [], storage = globalThis.localStorage) {
  if (!Array.isArray(liveAgents) || !liveAgents.length) return loadKnownAgentsCache(storage)
  try {
    const current = loadKnownAgentsCache(storage)
    const next = { ...current }
    for (const agent of liveAgents) {
      const id = agent?.agent_id || agent?.id
      if (!id || !agent?.meta) continue
      next[id] = {
        meta: {
          platform: agent.meta.platform || '',
          arch: agent.meta.arch || '',
          agent_version: agent.meta.agent_version || '',
          hostname: agent.meta.hostname || '',
          os_name: agent.meta.os_name || '',
          os_version: agent.meta.os_version || '',
          addresses: Array.isArray(agent.meta.addresses) ? agent.meta.addresses.slice(0, 4) : [],
        },
        manager: agent.snapshot?.manager?.kind || '',
        last_seen: agent.last_seen || new Date().toISOString(),
      }
    }
    storage?.setItem(KNOWN_AGENTS_KEY, JSON.stringify(next))
    return next
  } catch {
    return {}
  }
}

function stripControlChars(value, allowNewline = false) {
  return Array.from(String(value || '')).filter(ch => {
    const code = ch.codePointAt(0)
    if (allowNewline && ch === '\n') return true
    return code >= 0x20 && code !== 0x7f
  }).join('')
}

export function sanitizeAgentMetadataDraft(draft = {}) {
  const label = Array.from(stripControlChars(draft.label, false).trim()).slice(0, 64).join('')
  const region = Array.from(stripControlChars(draft.region, false).trim()).slice(0, 32).join('')
  const notes = Array.from(stripControlChars(draft.notes, true).trim()).slice(0, 256).join('')
  return { label, region, notes }
}

export function correlateAgentFleet({
  liveAgents = [],
  historicalAgents = [],
  credentials = null,
  devices = [],
  coreVersion = '',
  localMeta = {},
  knownCache = {},
} = {}) {
  const liveMap = new Map()
  for (const agent of liveAgents || []) {
    const id = String(agent?.agent_id || agent?.id || '').trim()
    if (id) liveMap.set(id, agent)
  }
  const histMap = new Map()
  for (const agent of historicalAgents || []) {
    const id = String(agent?.agent_id || agent?.id || '').trim()
    if (id) histMap.set(id, agent)
  }
  const activeSet = new Set((credentials?.active || []).map(v => String(v).trim()).filter(Boolean))
  const revokedSet = new Set((credentials?.revoked || []).map(v => String(v).trim()).filter(Boolean))
  const serverMetaMap = credentials?.metadata || {}

  const allIds = new Set([
    ...liveMap.keys(),
    ...histMap.keys(),
    ...activeSet,
    ...revokedSet,
    ...(devices || []).map(d => String(d?.agent_id || '').trim()).filter(Boolean),
  ])

  const rows = []
  for (const id of allIds) {
    const live = liveMap.get(id) || null
    const hist = histMap.get(id) || null
    const connected = Boolean(live)
    const isActiveCred = activeSet.has(id)
    const isRevokedCred = revokedSet.has(id) && !isActiveCred
    const isConfirmedRemoved = !connected && hist?.confirmed_removed === true
    const agentDevices = (devices || []).filter(d => String(d?.agent_id || '') === id)
    const serverMeta = serverMetaMap[id] || {}
    const browserMeta = localMeta[id] || {}
    const cached = knownCache[id] || {}

    const label = String(live?.label || hist?.label || serverMeta.label || browserMeta.label || '').trim()
    const region = String(live?.region || hist?.region || serverMeta.region || browserMeta.region || '').trim()
    const notes = String(live?.notes || hist?.notes || serverMeta.notes || browserMeta.notes || '').trim()
    const hasServerMeta = Boolean(live?.label || live?.region || live?.notes || hist?.label || hist?.region || hist?.notes || serverMeta.label || serverMeta.region || serverMeta.notes)
    const hasBrowserMeta = !hasServerMeta && Boolean(browserMeta.label || browserMeta.region || browserMeta.notes)

    const histMeta = hist?.meta ? {
      platform: hist.meta.platform || '',
      arch: hist.meta.architecture || hist.meta.arch || '',
      agent_version: hist.meta.build_version || hist.meta.agent_version || '',
      hostname: hist.meta.hostname || '',
      os_name: hist.meta.os_name || '',
      os_version: hist.meta.os_version || '',
      manager: hist.meta.manager || '',
      addresses: Array.isArray(hist.meta.addresses) ? hist.meta.addresses : [],
    } : null
    const meta = live?.meta?.platform || live?.meta?.hostname || live?.meta?.agent_version
      ? live.meta
      : (histMeta && (histMeta.platform || histMeta.hostname || histMeta.agent_version) ? histMeta : (cached.meta || live?.meta || {}))

    const statusCategory = connected ? 'connected' : isRevokedCred ? 'revoked' : isConfirmedRemoved ? 'confirmed_removed' : 'offline'
    const credentialState = isActiveCred ? 'scoped' : isRevokedCred ? 'revoked' : 'unenrolled'

    const modemsFromDevices = agentDevices.filter(d => d.device_type === 'modem').length
    const readersFromDevices = agentDevices.filter(d => d.device_type === 'reader').length
    const modemsOnline = connected ? (live.attachments?.modems_online ?? 0) : 0
    const readersOnline = connected ? (live.attachments?.readers_online ?? 0) : 0
    const modemsTotal = Math.max(modemsOnline, modemsFromDevices)
    const readersTotal = Math.max(readersOnline, readersFromDevices)
    const simsCount = agentDevices.filter(d => d.sim?.iccid || d.instance_id).length

    const storage = live?.snapshot?.resources?.storage || { state: 'unknown' }
    const storageAlert = storage.state === 'critical' || storage.state === 'warning' ? storage.state : ''
    const overall = String(live?.snapshot?.overall || '')
    const needsAttention = Boolean(
      storageAlert ||
      (connected && ['degraded', 'failed', 'error'].includes(overall)) ||
      (connected && live?.connection === 'delayed'),
    )

    const versionAlignment = compareAgentVersion(meta.agent_version, coreVersion)
    const platformKey = agentPlatformCategory(meta.platform, meta.arch)
    const latestDeviceTs = agentDevices.map(d => d.last_observed_at).filter(Boolean).sort().at(-1) || ''
    const lastSeenIso = live?.last_seen || hist?.last_seen_at || cached.last_seen || latestDeviceTs || ''
    const seenAtSec = live?.seen_at ?? (lastSeenIso && Number.isFinite(Date.parse(lastSeenIso)) ? Date.parse(lastSeenIso) / 1000 : null)

    rows.push({
      id,
      displayTitle: label || meta.hostname || id,
      label,
      region,
      notes,
      metaSource: hasServerMeta ? 'server' : hasBrowserMeta ? 'browser' : '',
      connected,
      statusCategory,
      credentialState,
      meta,
      platformKey,
      versionAlignment,
      modemsOnline,
      readersOnline,
      modemsTotal,
      readersTotal,
      simsCount,
      devices: agentDevices,
      storage,
      storageAlert,
      needsAttention,
      seenAt: seenAtSec,
      lastSeenIso,
      process_generation: live?.process_generation || '',
      capabilities: live?.capabilities || [],
      canRestart: connected && Boolean(live?.capabilities?.includes('agent-process-restart-v1')),
      canRevokeOffline: !connected && credentialState === 'scoped',
      canConfirmRemove: !connected && !isRevokedCred && !isConfirmedRemoved,
      canRestoreRemoved: !connected && isConfirmedRemoved,
      confirmedRemoved: isConfirmedRemoved,
      live,
    })
  }

  const rank = row => {
    if (row.statusCategory === 'offline') return row.modemsTotal + row.readersTotal > 0 ? 0 : 1
    if (row.statusCategory === 'connected' && row.storageAlert === 'critical') return 2
    if (row.statusCategory === 'connected' && row.needsAttention) return 3
    if (row.statusCategory === 'connected' && row.versionAlignment === 'outdated') return 4
    if (row.statusCategory === 'connected') return 5
    if (row.statusCategory === 'confirmed_removed') return 6
    return 7
  }

  rows.sort((a, b) => rank(a) - rank(b) || a.displayTitle.localeCompare(b.displayTitle))

  const activeRows = rows.filter(r => r.statusCategory !== 'revoked' && r.statusCategory !== 'confirmed_removed')
  const summary = {
    total: activeRows.length,
    revoked: rows.filter(r => r.statusCategory === 'revoked').length,
    confirmedRemoved: rows.filter(r => r.statusCategory === 'confirmed_removed').length,
    connected: activeRows.filter(r => r.statusCategory === 'connected').length,
    offline: activeRows.filter(r => r.statusCategory === 'offline').length,
    offlineHardware: activeRows.filter(r => r.statusCategory === 'offline' && (r.modemsTotal + r.readersTotal > 0)).length,
    outdated: activeRows.filter(r => r.versionAlignment === 'outdated').length,
    storageCritical: activeRows.filter(r => r.storage.state === 'critical').length,
    storageWarning: activeRows.filter(r => r.storage.state === 'warning').length,
    healthAlerts: activeRows.filter(r => r.needsAttention).length,
    regions: [...new Set(rows.map(r => r.region).filter(Boolean))].sort(),
  }

  return { rows, summary }
}

export function maskConnectionBundle(bundle) {
  if (!bundle) return ''
  try {
    const parsed = JSON.parse(bundle)
    if (parsed && typeof parsed.server_token === 'string') {
      return JSON.stringify({ ...parsed, server_token: '••••••••••••••••••••••••' })
    }
    return bundle
  } catch {
    return bundle
  }
}

export function buildAgentDeployCommands({
  osTab = 'linux-systemd',
  linuxArch = 'arm64',
  macArch = 'arm64',
  mode = 'enroll', // 'enroll' | 'upgrade'
  releaseVersion = '2.3.0',
  repoUrl = 'https://github.com/lovitus/mdd-sim-gateway',
  connectionBundle = '',
  maskSecret = true,
  agentLabel = '',
}) {
  const cleanRepo = String(repoUrl || 'https://github.com/lovitus/mdd-sim-gateway').replace(/\/$/, '')
  const ver = normalizeVersionTag(releaseVersion) || '2.3.0'
  const tag = `v${ver}`
  const baseDownload = `${cleanRepo}/releases/download/${tag}`
  const bundlePayload = connectionBundle
    ? (maskSecret ? maskConnectionBundle(connectionBundle) : connectionBundle)
    : '{"kind":"mdd-agent-connection","version":1,"agent_id":"<AGENT_ID>","server_url":"wss://<GATEWAY_HOST>:8443/v1/agent/ws","server_token":"<SCOPED_TOKEN>","tls_mode":"pin","tls_sha256":"<LEAF_SHA256>"}'
  const commentHeader = agentLabel ? `# Target: ${agentLabel}\n` : ''

  if (osTab === 'linux-systemd') {
    if (linuxArch === 'amd64') {
      const amd64Tar = `mdd-${ver}-linux-amd64.tar`
      const lines = [
        `${commentHeader}# 1. Download & verify ${tag} Linux amd64 release archive`,
        `curl -fLO ${baseDownload}/${amd64Tar}`,
        `curl -fLO ${baseDownload}/SHA256SUMS`,
        `grep ' ${amd64Tar}$' SHA256SUMS | sha256sum --check --strict`,
        `REL_DIR=$(tar -tf ${amd64Tar} | head -n1 | cut -d/ -f1)`,
        `tar -xf ${amd64Tar}`,
        `sudo install -d -m 0755 /opt/mdd-agent/releases /usr/libexec/mdd`,
        `sudo install -d -m 0700 /var/lib/mdd-agent`,
        `sudo cp -R --no-dereference "$REL_DIR" "/opt/mdd-agent/releases/$REL_DIR"`,
        `sudo chmod -R go-w "/opt/mdd-agent/releases/$REL_DIR"`,
        `sudo ln -sfn "/opt/mdd-agent/releases/$REL_DIR/mdd-agent" /usr/libexec/mdd/mdd-agent`,
        `sudo ln -sfn "/opt/mdd-agent/releases/$REL_DIR/mdd-call-audio-helper" /usr/libexec/mdd/mdd-call-audio-helper`,
        `sudo install -m 0644 "/opt/mdd-agent/releases/$REL_DIR/mdd-agent.service" /etc/systemd/system/mdd-agent.service`,
        `sudo install -m 0644 "/opt/mdd-agent/releases/$REL_DIR/mdd-cellular-guard.service" /etc/systemd/system/mdd-cellular-guard.service`,
        `sudo systemctl daemon-reload`,
      ]
      if (mode === 'enroll') {
        lines.push(
          '',
          '# 2. Non-interactive stdin enrollment (0600 config, secrets out of argv)',
          `sudo /usr/libexec/mdd/mdd-agent config enroll -config /var/lib/mdd-agent/config.json -stdin <<'EOF'`,
          bundlePayload,
          'EOF',
          '',
          '# 3. Enable service & verify health',
          'sudo systemctl enable --now mdd-agent.service',
          'sudo /usr/libexec/mdd/mdd-agent doctor -config /var/lib/mdd-agent/config.json',
        )
      } else {
        lines.push(
          '',
          '# 2. Restart service & verify version alignment',
          'sudo systemctl restart mdd-agent.service',
          'sudo /usr/libexec/mdd/mdd-agent doctor -config /var/lib/mdd-agent/config.json',
        )
      }
      return lines.join('\n')
    }

    if (mode === 'enroll') {
      return [
        `${commentHeader}# 1. Download & verify ${tag} Linux ARM64 Agent package (fresh install)`,
        `curl -fLO ${baseDownload}/MDD-Agent-Linux-arm64.tar.gz`,
        `curl -fLO ${baseDownload}/SHA256SUMS`,
        `grep ' MDD-Agent-Linux-arm64.tar.gz$' SHA256SUMS | sha256sum --check --strict`,
        `tar -xzf MDD-Agent-Linux-arm64.tar.gz`,
        `(cd ./MDD-Agent-Linux-arm64 && sha256sum --check --strict SHA256SUMS)`,
        `sudo bash ./MDD-Agent-Linux-arm64/install-linux-agent.sh preflight --candidate ./MDD-Agent-Linux-arm64`,
        `sudo bash ./MDD-Agent-Linux-arm64/install-linux-agent.sh install --candidate ./MDD-Agent-Linux-arm64`,
        '',
        '# 2. Non-interactive stdin enrollment (0700 state dir, 0600 config, pinned TLS check)',
        `sudo install -d -m 0700 /var/lib/mdd-agent`,
        `sudo /usr/libexec/mdd/mdd-agent config enroll -config /var/lib/mdd-agent/config.json -stdin <<'EOF'`,
        bundlePayload,
        'EOF',
        '',
        '# 3. Run start-preflight, start managed service & run doctor check',
        `REV=$(jq -r .revision /opt/mdd-agent/install.json)`,
        `sudo bash "/opt/mdd-agent/releases/$REV/install-linux-agent.sh" start-preflight --candidate "/opt/mdd-agent/releases/$REV"`,
        'sudo systemctl enable --now mdd-agent.service',
        'sudo /usr/libexec/mdd/mdd-agent doctor -config /var/lib/mdd-agent/config.json',
      ].join('\n')
    }

    return [
      `${commentHeader}# 1. Download & verify ${tag} Linux ARM64 Agent package (in-place upgrade)`,
      `curl -fLO ${baseDownload}/MDD-Agent-Linux-arm64.tar.gz`,
      `curl -fLO ${baseDownload}/SHA256SUMS`,
      `grep ' MDD-Agent-Linux-arm64.tar.gz$' SHA256SUMS | sha256sum --check --strict`,
      `tar -xzf MDD-Agent-Linux-arm64.tar.gz`,
      `(cd ./MDD-Agent-Linux-arm64 && sha256sum --check --strict SHA256SUMS)`,
      `REV=$(awk -F= '$1=="source_revision"{print $2}' ./MDD-Agent-Linux-arm64/BUILD.txt)`,
      `MANIFEST=$(sha256sum ./MDD-Agent-Linux-arm64/SHA256SUMS | cut -d' ' -f1)`,
      `sudo install -d -m 0755 "/opt/mdd-agent/releases/$REV"`,
      `sudo cp -R --no-dereference ./MDD-Agent-Linux-arm64/. "/opt/mdd-agent/releases/$REV/"`,
      `sudo chmod -R go-w "/opt/mdd-agent/releases/$REV"`,
      `sudo ln -sfn "/opt/mdd-agent/releases/$REV/mdd-agent" /usr/libexec/mdd/mdd-agent`,
      `sudo ln -sfn "/opt/mdd-agent/releases/$REV/mdd-agent.service" /etc/systemd/system/mdd-agent.service`,
      `sudo ln -sfn "/opt/mdd-agent/releases/$REV/mdd-cellular-guard.service" /etc/systemd/system/mdd-cellular-guard.service`,
      `sudo jq -n --arg r "$REV" --arg m "$MANIFEST" --arg c /var/lib/mdd-agent/config.json '{revision:$r,manifest:$m,config:$c}' | sudo tee /opt/mdd-agent/install.json >/dev/null`,
      `sudo chmod 0600 /opt/mdd-agent/install.json`,
      '',
      '# 2. Validate existing config with new binary, reload units, restart service & run doctor check',
      `sudo "/opt/mdd-agent/releases/$REV/mdd-agent" config show -config /var/lib/mdd-agent/config.json | jq -e '.ready == true' >/dev/null`,
      'sudo systemctl daemon-reload && sudo systemctl restart mdd-agent.service',
      'sudo /usr/libexec/mdd/mdd-agent doctor -config /var/lib/mdd-agent/config.json',
    ].join('\n')
  }

  if (osTab === 'linux-embedded') {
    const isAmd64 = linuxArch === 'amd64'
    const pkg = isAmd64 ? `mdd-${ver}-linux-amd64.tar` : 'MDD-Agent-Linux-arm64.tar.gz'
    const lines = [
      `${commentHeader}# 1. Download & verify ${tag} reader-only release (/opt/mdd-agent)`,
      `curl -fLO ${baseDownload}/${pkg}`,
      `curl -fLO ${baseDownload}/SHA256SUMS`,
      `grep ' ${pkg}$' SHA256SUMS | sha256sum --check --strict`,
      `sudo install -d -m 0700 /opt/mdd-agent /opt/mdd-agent/releases /opt/mdd-agent/state /opt/mdd-agent/logs`,
    ]
    if (isAmd64) {
      lines.push(
        `REL_DIR=$(tar -tf ${pkg} | head -n1 | cut -d/ -f1)`,
        `tar -xf ${pkg}`,
        `sudo cp -R --no-dereference "$REL_DIR" "/opt/mdd-agent/releases/$REL_DIR"`,
        `sudo ln -sfn "/opt/mdd-agent/releases/$REL_DIR" /opt/mdd-agent/current`,
      )
    } else {
      lines.push(
        `tar -xzf ${pkg}`,
        `(cd ./MDD-Agent-Linux-arm64 && sha256sum --check --strict SHA256SUMS)`,
        `REV=$(awk -F= '$1=="source_revision"{print $2}' ./MDD-Agent-Linux-arm64/BUILD.txt)`,
        `sudo cp -R --no-dereference ./MDD-Agent-Linux-arm64 "/opt/mdd-agent/releases/mdd-$REV"`,
        `sudo ln -sfn "/opt/mdd-agent/releases/mdd-$REV" /opt/mdd-agent/current`,
      )
    }
    if (mode === 'enroll') {
      lines.push(
        '',
        '# 2. Non-interactive stdin enrollment',
        `sudo /opt/mdd-agent/current/mdd-agent config enroll -config /opt/mdd-agent/config.json -stdin <<'EOF'`,
        bundlePayload,
        'EOF',
        '',
        '# 3. Verify & keep alive via flock crontab (non-systemd host)',
        'sudo /opt/mdd-agent/current/mdd-agent doctor -config /opt/mdd-agent/config.json',
        `# Crontab entry: * * * * * umask 077; /usr/bin/flock -n /opt/mdd-agent/run.lock /opt/mdd-agent/current/mdd-agent run -config /opt/mdd-agent/config.json >> /opt/mdd-agent/logs/agent.log 2>&1`,
      )
    } else {
      lines.push(
        '',
        '# 2. Verify updated binary',
        'sudo /opt/mdd-agent/current/mdd-agent doctor -config /opt/mdd-agent/config.json',
      )
    }
    return lines.join('\n')
  }

  if (osTab === 'windows') {
    const psHeader = agentLabel ? `# Target: ${agentLabel}\n` : ''
    const commonDownload = [
      `${psHeader}# Run in elevated PowerShell (Administrator)`,
      `$ErrorActionPreference = 'Stop'`,
      `$base = '${baseDownload}'`,
      `Invoke-WebRequest -Uri "$base/MDD-Agent-Windows-amd64.tar.gz" -OutFile MDD-Agent-Windows-amd64.tar.gz`,
      `Invoke-WebRequest -Uri "$base/SHA256SUMS" -OutFile SHA256SUMS`,
      String.raw`$expected = ((Select-String -Path SHA256SUMS -Pattern ' MDD-Agent-Windows-amd64\.tar\.gz$').Line -split '\s+')[0]`,
      `if ((Get-FileHash MDD-Agent-Windows-amd64.tar.gz -Algorithm SHA256).Hash.ToLower() -ne $expected.ToLower()) { throw 'SHA-256 mismatch' }`,
      String.raw`$config = Join-Path $env:ProgramData 'MDD\GoAgent\config.json'`,
    ]
    if (mode === 'enroll') {
      return [
        ...commonDownload,
        String.raw`$installDir = Join-Path $env:ProgramData 'MDD\GoAgent\bin'`,
        `New-Item -ItemType Directory -Force -Path $installDir | Out-Null`,
        `tar -xzf MDD-Agent-Windows-amd64.tar.gz -C $installDir --strip-components=1`,
        `Push-Location $installDir`,
        `@'`,
        bundlePayload,
        String.raw`'@ | .\mdd-agent.exe config enroll -config $config -stdin`,
        String.raw`.\mdd-agent.exe service-install -config $config`,
        String.raw`.\mdd-agent.exe service-start -config $config`,
        String.raw`.\mdd-agent.exe doctor -config $config`,
        `Pop-Location`,
      ].join('\n')
    }
    return [
      ...commonDownload,
      `$candidateDir = ".\\mdd-win-${ver}"`,
      `New-Item -ItemType Directory -Force -Path $candidateDir | Out-Null`,
      `tar -xzf MDD-Agent-Windows-amd64.tar.gz -C $candidateDir --strip-components=1`,
      `Push-Location $candidateDir`,
      String.raw`.\install-windows-agent.ps1 -Action Preflight -CandidateDirectory $PWD.Path -ConfigPath $config`,
      String.raw`.\install-windows-agent.ps1 -Action Install -CandidateDirectory $PWD.Path -ConfigPath $config`,
      String.raw`.\mdd-agent.exe doctor -config $config`,
      `Pop-Location`,
    ].join('\n')
  }

  if (osTab === 'macos') {
    const archive = macArch === 'universal' ? 'MDD-Agent-macOS-universal.tar.gz' : 'MDD-Agent-macOS-arm64.tar.gz'
    const candidateDir = `./mdd-macos-${ver}`
    const lines = [
      `${commentHeader}# macOS 15+ (${macArch === 'universal' ? 'Universal' : 'Apple Silicon arm64'}) — run as the desktop user (never sudo)`,
      `curl -fLO ${baseDownload}/${archive}`,
      `curl -fLO ${baseDownload}/SHA256SUMS`,
      `grep ' ${archive}$' SHA256SUMS | shasum -a 256 --check`,
      `mkdir -p "${candidateDir}" && tar -xzf ${archive} -C "${candidateDir}" --strip-components=1`,
      `cd "${candidateDir}"`,
      `config="$HOME/Library/Application Support/MDD Agent/config.json"`,
      `deployment="$HOME/Library/Application Support/MDD Agent/deployment"`,
    ]
    if (mode === 'enroll') {
      lines.push(
        `./mdd-agent config enroll -config "$config" -stdin <<'EOF'`,
        bundlePayload,
        `EOF`,
      )
    }
    lines.push(
      `./install-macos-agent.sh preflight --candidate "$PWD" --config "$config" --state "$deployment" --mode gui`,
      `./install-macos-agent.sh install --candidate "$PWD" --config "$config" --state "$deployment" --mode gui`,
      `./mdd-agent doctor -config "$config"`,
    )
    return lines.join('\n')
  }

  // Android APK
  const androidTag = `android-preview-v${ver}`
  const apkUrl = `${cleanRepo}/releases/download/${androidTag}/mdd-agent-preview.apk`
  return [
    `${commentHeader}# Android Preview APK (${androidTag})`,
    `curl -fLO ${apkUrl}`,
    `# Optional ADB install on connected Android phone:`,
    `adb install -r mdd-agent-preview.apk`,
    ``,
    `# Onboarding in Android app:`,
    `# 1. Open MDD Agent -> Overview / Connection Settings (概览 / 连接设置)`,
    `# 2. Tap "Paste Enrollment Package" (粘贴接入包) after copying the connection package above.`,
  ].join('\n')
}
