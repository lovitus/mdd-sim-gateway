import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { dialogs } from '../../dialogs.js'
import { api } from '../api.js'
import { useI18n } from '../i18n.jsx'
import { agentHealthEnumLabel, agentHealthPresentation, agentHeartbeatAge, agentIssueLabel } from '../agentHealthPresentation.js'
import { formatMiddleEllipsis } from '../linePresentation.js'
import {
  agentPlatformLabel,
  buildAgentDeployCommands,
  correlateAgentFleet,
  defaultDeployTabForAgent,
  loadKnownAgentsCache,
  loadLocalAgentMeta,
  rememberLiveAgents,
  sanitizeAgentMetadataDraft,
  saveLocalAgentMeta,
} from '../agentFleet.js'
import AgentDeployWizard from './AgentDeployWizard.jsx'

function formatBytes(value) {
  if (value == null || !Number.isFinite(Number(value))) return '—'
  const n = Number(value || 0)
  if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KiB`
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(1)} MiB`
  return `${(n / 1024 ** 3).toFixed(1)} GiB`
}

function FleetBadge({ tone = 'off', children }) {
  const map = {
    on: 'cap-on',
    ready: 'cap-on',
    starting: 'cap-starting',
    degraded: 'cap-degraded',
    warning: 'cap-starting',
    error: 'cap-error',
    critical: 'cap-error',
    off: 'cap-off',
    unsupported: 'cap-unsupported',
  }
  return (
    <span className={`u-badge ${map[tone] || 'cap-off'}`}>
      <i className="u-dot" />
      {children}
    </span>
  )
}

function agentsDigest(agents) {
  if (!Array.isArray(agents)) return ''
  return JSON.stringify(agents.map(a => ({
    id: a?.agent_id || a?.id || '',
    gen: a?.process_generation || '',
    conn: a?.connected_at || '',
    label: a?.label || '',
    region: a?.region || '',
    notes: a?.notes || '',
    caps: a?.capabilities || [],
    topo: a?.topology || null,
  })))
}

export default function AgentFleetPanel({
  devices = [],
  subscribe,
  showToast,
  onSelectDevice,
  onSummaryChange,
}) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'

  const [liveAgents, setLiveAgents] = useState([])
  const [historicalAgents, setHistoricalAgents] = useState([])
  const [credentials, setCredentials] = useState(null)
  const [runtime, setRuntime] = useState(null)
  const [localMeta, setLocalMeta] = useState(() => loadLocalAgentMeta())
  const [knownCache, setKnownCache] = useState(() => loadKnownAgentsCache())
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [now, setNow] = useState(Date.now)

  const [search, setSearch] = useState('')
  const [regionFilter, setRegionFilter] = useState('all')
  const [platformFilter, setPlatformFilter] = useState('all')
  const [versionFilter, setVersionFilter] = useState('all')
  const [healthFilter, setHealthFilter] = useState('all')

  const [selectedIds, setSelectedIds] = useState(() => new Set())
  const [expandedIds, setExpandedIds] = useState(() => new Set())
  const [busyAction, setBusyAction] = useState('')
  const [editingRow, setEditingRow] = useState(null)
  const [editDraft, setEditDraft] = useState({ label: '', region: '', notes: '' })
  const [deployModal, setDeployModal] = useState({ open: false, targetAgent: null })
  const [batchScriptPreview, setBatchScriptPreview] = useState('')

  const readBusy = useRef(false)
  const writeBusy = useRef(false)
  const mounted = useRef(true)

  useEffect(() => {
    mounted.current = true
    return () => { mounted.current = false }
  }, [])

  const loadFleet = useCallback(async () => {
    if (readBusy.current) return
    readBusy.current = true
    setLoading(true)
    try {
      const [agentsRes, credsRes, runtimeRes] = await Promise.allSettled([
        api.agentHealth(),
        api.authAgentCredentials(),
        api.systemRuntime(),
      ])
      if (!mounted.current) return
      if (agentsRes.status === 'fulfilled') {
        const list = agentsRes.value.agents || []
        setLiveAgents(list)
        setHistoricalAgents(agentsRes.value.historical_agents || [])
        setKnownCache(rememberLiveAgents(list))
        setError('')
      } else {
        setError(agentsRes.reason?.message || 'agent_health_unavailable')
      }
      if (credsRes.status === 'fulfilled') setCredentials(credsRes.value)
      if (runtimeRes.status === 'fulfilled') setRuntime(runtimeRes.value)
    } finally {
      readBusy.current = false
      if (mounted.current) setLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadFleet()
    const clock = setInterval(() => setNow(Date.now()), 10_000)
    const poll = setInterval(loadFleet, 45_000)
    let lastDigest = null
    const unsub = subscribe?.(msg => {
      if (msg.type !== 'go.snapshot' || !Array.isArray(msg.snapshot?.agents)) return
      const digest = agentsDigest(msg.snapshot.agents)
      if (lastDigest !== null && lastDigest !== digest) void loadFleet()
      lastDigest = digest
    })
    return () => {
      clearInterval(clock)
      clearInterval(poll)
      unsub?.()
    }
  }, [loadFleet, subscribe])

  const coreVersion = runtime?.build_version || runtime?.module_version || ''
  const fingerprint = runtime?.public?.tls_fingerprint_sha256 || ''

  const { rows, summary } = useMemo(
    () => correlateAgentFleet({ liveAgents, historicalAgents, credentials, devices, coreVersion, localMeta, knownCache }),
    [liveAgents, historicalAgents, credentials, devices, coreVersion, localMeta, knownCache],
  )

  useEffect(() => {
    onSummaryChange?.(summary)
  }, [summary, onSummaryChange])

  const filteredRows = useMemo(() => {
    const q = search.trim().toLowerCase()
    return rows.filter(row => {
      if (healthFilter !== 'revoked' && row.statusCategory === 'revoked') return false
      if (healthFilter !== 'confirmed_removed' && row.statusCategory === 'confirmed_removed') return false
      if (regionFilter === '__unassigned' && row.region) return false
      if (regionFilter !== 'all' && regionFilter !== '__unassigned' && row.region !== regionFilter) return false
      if (platformFilter !== 'all') {
        if (platformFilter === 'linux' && !row.platformKey.startsWith('linux')) return false
        else if (platformFilter !== 'linux' && row.platformKey !== platformFilter) return false
      }
      if (versionFilter !== 'all' && row.versionAlignment !== versionFilter) return false
      if (healthFilter === 'connected' && row.statusCategory !== 'connected') return false
      if (healthFilter === 'offline' && row.statusCategory !== 'offline') return false
      if (healthFilter === 'disk' && !row.storageAlert) return false
      if (healthFilter === 'alerts' && !row.needsAttention && row.statusCategory !== 'offline') return false
      if (healthFilter === 'revoked' && row.statusCategory !== 'revoked') return false
      if (healthFilter === 'confirmed_removed' && row.statusCategory !== 'confirmed_removed') return false
      if (q) {
        const haystack = [
          row.id,
          row.displayTitle,
          row.label,
          row.region,
          row.notes,
          row.meta?.hostname,
          row.meta?.os_name,
          row.meta?.platform,
          row.meta?.arch,
          row.meta?.agent_version,
          ...(row.meta?.addresses || []),
          ...row.devices.flatMap(d => [d.name, d.sim?.iccid, d.sim?.number, d.instance_id]),
        ].filter(Boolean).join(' ').toLowerCase()
        if (!haystack.includes(q)) return false
      }
      return true
    })
  }, [rows, search, regionFilter, platformFilter, versionFilter, healthFilter])

  const selectedRows = useMemo(
    () => rows.filter(r => selectedIds.has(r.id)),
    [rows, selectedIds],
  )

  const toggleSelect = id => {
    setSelectedIds(prev => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  const toggleSelectAllFiltered = () => {
    const allFilteredSelected = filteredRows.length > 0 && filteredRows.every(r => selectedIds.has(r.id))
    setSelectedIds(prev => {
      const next = new Set(prev)
      if (allFilteredSelected) filteredRows.forEach(r => next.delete(r.id))
      else filteredRows.forEach(r => next.add(r.id))
      return next
    })
  }

  const toggleExpand = id => {
    setExpandedIds(prev => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  const openEditModal = row => {
    setEditingRow(row)
    setEditDraft({ label: row.label || '', region: row.region || '', notes: row.notes || '' })
  }

  const saveMetadata = async () => {
    if (!editingRow || writeBusy.current) return
    writeBusy.current = true
    setBusyAction('metadata')
    const sanitized = sanitizeAgentMetadataDraft(editDraft)
    try {
      const res = await api.updateAgentCredentials({
        action: 'set_metadata',
        agent_id: editingRow.id,
        ...sanitized,
      })
      if (res?.credentials) setCredentials(res.credentials)
      await loadFleet()
      setEditingRow(null)
      showToast?.(t('Saved'))
    } catch (failure) {
      if ([400, 404, 501].includes(failure?.status)) {
        const updatedLocal = saveLocalAgentMeta(editingRow.id, sanitized)
        setLocalMeta(updatedLocal)
        setEditingRow(null)
        showToast?.(t('Saved in this browser (upgrade Core to sync fleet metadata)'))
      } else {
        showToast?.(`${t('Error')}: ${failure.message}`)
      }
    } finally {
      writeBusy.current = false
      setBusyAction('')
    }
  }

  const restartSingle = async row => {
    if (!row.canRestart || writeBusy.current) return
    const question = isZh
      ? `软重启 ${row.displayTitle} (${row.id}) 的 Agent 进程？该主机下的设备将短暂重连，操作系统不会重启。`
      : `Restart the Agent process on ${row.displayTitle} (${row.id})? Its devices will briefly reconnect. The host OS will not reboot.`
    if (!(await dialogs.confirm(question))) return
    writeBusy.current = true
    setBusyAction(`restart:${row.id}`)
    try {
      await api.restartAgent(row.id, row.process_generation)
      showToast?.(isZh ? 'Agent 已以新进程重新接入' : 'Agent reconnected with a new process')
      await loadFleet()
    } catch (failure) {
      showToast?.(`${isZh ? '未确认重启完成' : 'Restart completion unconfirmed'}: ${failure.message}`)
    } finally {
      writeBusy.current = false
      setBusyAction('')
    }
  }

  const revokeSingle = async row => {
    if (!row.canRevokeOffline || writeBusy.current) return
    if (!(await dialogs.confirm(t('Revoke credential for {agent}? Active sessions will disconnect.', { agent: row.id })))) return
    writeBusy.current = true
    setBusyAction(`revoke:${row.id}`)
    try {
      const res = await api.updateAgentCredentials({ action: 'revoke', agent_id: row.id })
      if (res?.credentials) setCredentials(res.credentials)
      setSelectedIds(prev => { const next = new Set(prev); next.delete(row.id); return next })
      await loadFleet()
      showToast?.(t('Saved'))
    } catch (failure) {
      showToast?.(`${t('Error')}: ${failure.message}`)
    } finally {
      writeBusy.current = false
      setBusyAction('')
    }
  }

  const mutateAgentLifecycle = async (row, action) => {
    if (writeBusy.current) return
    if (action === 'confirm_remove') {
      const msg = isZh
        ? `确认将离线节点 ${row.displayTitle} (${row.id}) 标记为“已确认移除”？\n该节点将从默认列表与离线告警计数中隐藏，凭据与元数据均完整保留；如该节点再次上线会自动恢复显示。`
        : `Confirm removal of offline Agent ${row.displayTitle} (${row.id})?\nIt will be hidden from default lists and offline alert counts while retaining metadata and credentials; it auto-restores if it reconnects.`
      if (!(await dialogs.confirm(msg))) return
    }
    writeBusy.current = true
    setBusyAction(`lifecycle:${row.id}`)
    try {
      await api.mutateResourceLifecycle('agents', row.id, { action })
      setSelectedIds(prev => { const next = new Set(prev); next.delete(row.id); return next })
      await loadFleet()
      showToast?.(action === 'confirm_remove'
        ? (isZh ? '已标记为确认移除并隐藏' : 'Marked as confirmed removed')
        : (isZh ? '已恢复显示' : 'Restored to offline fleet'))
    } catch (failure) {
      showToast?.(`${t('Error')}: ${failure.message}`)
    } finally {
      writeBusy.current = false
      setBusyAction('')
    }
  }

  const batchCopyUpgrade = async () => {
    const targets = selectedRows.length ? selectedRows : filteredRows.filter(r => r.versionAlignment === 'outdated')
    if (!targets.length) return
    const blocks = targets.map(row => {
      const osTab = defaultDeployTabForAgent(row)
      const arch = String(row.meta?.arch || '').toLowerCase()
      return buildAgentDeployCommands({
        osTab,
        linuxArch: arch === 'amd64' || arch === 'x86_64' ? 'amd64' : 'arm64',
        macArch: arch === 'universal' || arch === 'amd64' ? 'universal' : 'arm64',
        mode: 'upgrade',
        releaseVersion: coreVersion || '2.3.0',
        agentLabel: `${row.displayTitle} (${row.id})${row.region ? ` [${row.region}]` : ''}`,
      })
    }).join('\n\n# ------------------------------------------------------------\n\n')
    setBatchScriptPreview(blocks)
    try {
      await navigator.clipboard.writeText(blocks)
      showToast?.(t('Copied upgrade commands for {count} Agent(s)', { count: targets.length }))
    } catch {
      /* Preview modal still shown */
    }
  }

  const batchAssignRegion = async () => {
    if (!selectedRows.length || writeBusy.current) return
    const nextRegion = await dialogs.prompt(
      t('Enter region / group tag for {count} selected Agent(s) (leave empty to clear):', { count: selectedRows.length }),
      selectedRows[0]?.region || '',
    )
    if (nextRegion === null) return
    writeBusy.current = true
    setBusyAction('batch-region')
    const regionClean = sanitizeAgentMetadataDraft({ region: nextRegion }).region
    try {
      for (const row of selectedRows) {
        try {
          const res = await api.updateAgentCredentials({
            action: 'set_metadata',
            agent_id: row.id,
            label: row.label || '',
            region: regionClean,
            notes: row.notes || '',
          })
          if (res?.credentials) setCredentials(res.credentials)
        } catch (err) {
          if ([400, 404, 501].includes(err?.status)) {
            setLocalMeta(saveLocalAgentMeta(row.id, { label: row.label || '', region: regionClean, notes: row.notes || '' }))
          } else throw err
        }
      }
      await loadFleet()
      showToast?.(t('Saved'))
    } catch (failure) {
      showToast?.(`${t('Error')}: ${failure.message}`)
    } finally {
      writeBusy.current = false
      setBusyAction('')
    }
  }

  const batchRestart = async () => {
    const restartable = selectedRows.filter(r => r.canRestart)
    if (!restartable.length || writeBusy.current) return
    const names = restartable.map(r => `${r.displayTitle} (${r.id})`).join(', ')
    if (!(await dialogs.confirm(t('Controlled process restart for {count} connected Agent(s)?\n{agents}', { count: restartable.length, agents: names })))) return
    writeBusy.current = true
    setBusyAction('batch-restart')
    let succeeded = 0
    const failed = []
    try {
      for (const row of restartable) {
        try {
          await api.restartAgent(row.id, row.process_generation)
          succeeded += 1
        } catch (err) {
          failed.push(`${row.displayTitle}: ${err.message}`)
        }
      }
      await loadFleet()
      showToast?.(failed.length
        ? `${succeeded}/${restartable.length} · ${failed[0]}`
        : t('Restarted {count} Agent(s)', { count: succeeded }))
    } finally {
      writeBusy.current = false
      setBusyAction('')
    }
  }

  const batchRevokeDisconnected = async () => {
    const revocable = selectedRows.filter(r => r.canRevokeOffline)
    if (!revocable.length || writeBusy.current) return
    const names = revocable.map(r => r.id).join(', ')
    if (!(await dialogs.confirm(t('Revoke {count} disconnected Agent credential(s)?\n{agents}', { count: revocable.length, agents: names })))) return
    writeBusy.current = true
    setBusyAction('batch-revoke')
    try {
      for (const row of revocable) {
        const res = await api.updateAgentCredentials({ action: 'revoke', agent_id: row.id })
        if (res?.credentials) setCredentials(res.credentials)
      }
      setSelectedIds(prev => {
        const next = new Set(prev)
        revocable.forEach(r => next.delete(r.id))
        return next
      })
      await loadFleet()
      showToast?.(t('Revoked {count} disconnected credential(s)', { count: revocable.length }))
    } catch (failure) {
      showToast?.(`${t('Error')}: ${failure.message}`)
    } finally {
      writeBusy.current = false
      setBusyAction('')
    }
  }

  const restartableSelectedCount = selectedRows.filter(r => r.canRestart).length
  const revocableSelectedCount = selectedRows.filter(r => r.canRevokeOffline).length

  return (
    <section aria-label={t('Agent Fleet')} className="u-fleet-section">
      <datalist id="fleet-region-presets">
        {['CN', 'HK', 'SG', 'JP', 'UK', 'EU-West', 'DE', 'US-West', 'US-East', 'Home-Lab'].map(item => (
          <option key={item} value={item} />
        ))}
      </datalist>

      <div className="u-section-title u-fleet-header">
        <div>
          <h2>{t('Agent Fleet')}</h2>
          <p>{t('Unified multi-region, multi-OS Agent inventory correlating live heartbeats, scoped credentials, and attached SIM hardware.')}</p>
        </div>
        <div className="u-head-actions">
          <button type="button" className="btn btn-ghost" disabled={loading || !!busyAction} onClick={loadFleet}>
            {t(loading ? 'Loading…' : 'Refresh')}
          </button>
          <button type="button" className="btn btn-primary" disabled={!!busyAction} onClick={() => setDeployModal({ open: true, targetAgent: null })}>
            + {t('Deploy / Add Agent')}
          </button>
        </div>
      </div>

      {error && <p role="alert" className="u-error">{error}</p>}

      <div className="u-metrics u-fleet-kpis">
        <button type="button" className={`u-metric u-fleet-kpi ${healthFilter === 'all' && versionFilter === 'all' ? 'is-active' : ''}`} onClick={() => { setHealthFilter('all'); setVersionFilter('all') }}>
          <span>{t('Fleet nodes')}</span>
          <strong>{summary.total}</strong>
          <small>{summary.connected} {t('Online')} · {summary.offline} {t('Offline')}</small>
        </button>
        <button type="button" className={`u-metric u-fleet-kpi ${summary.offline > 0 ? 'has-danger' : ''} ${healthFilter === 'offline' ? 'is-active' : ''}`} onClick={() => setHealthFilter(h => (h === 'offline' ? 'all' : 'offline'))}>
          <span>{t('Offline hosts')}</span>
          <strong>{summary.offline}</strong>
          <small>{summary.offlineHardware > 0 ? t('{count} with attached hardware', { count: summary.offlineHardware }) : t('Registered & monitored')}</small>
        </button>
        <button type="button" className={`u-metric u-fleet-kpi ${summary.outdated > 0 ? 'has-warn' : ''} ${versionFilter === 'outdated' ? 'is-active' : ''}`} onClick={() => setVersionFilter(v => (v === 'outdated' ? 'all' : 'outdated'))}>
          <span>{t('Version alignment')}</span>
          <strong>{summary.outdated}</strong>
          <small>{coreVersion ? `${t('Outdated vs Core')} v${coreVersion}` : t('Core version check')}</small>
        </button>
        <button type="button" className={`u-metric u-fleet-kpi ${summary.healthAlerts > 0 ? 'has-danger' : ''} ${healthFilter === 'alerts' ? 'is-active' : ''}`} onClick={() => setHealthFilter(h => (h === 'alerts' ? 'all' : 'alerts'))}>
          <span>{t('Health & disk alerts')}</span>
          <strong>{summary.healthAlerts}</strong>
          <small>{summary.storageCritical > 0 ? `${summary.storageCritical} ${t('Disk critical')}` : t('Storage & isolation')}</small>
        </button>
      </div>

      <div className="card u-fleet-toolbar">
        <div className="u-fleet-filters">
          <input
            type="search"
            aria-label={t('Search agents')}
            placeholder={t('Filter by alias, Agent ID, hostname, IP, region, ICCID…')}
            value={search}
            onChange={e => setSearch(e.target.value)}
            className="u-fleet-search"
          />
          <select aria-label={t('Region filter')} value={regionFilter} onChange={e => setRegionFilter(e.target.value)}>
            <option value="all">{t('All regions')}</option>
            {summary.regions.map(reg => <option key={reg} value={reg}>{reg}</option>)}
            <option value="__unassigned">{t('Unassigned region')}</option>
          </select>
          <select aria-label={t('Platform filter')} value={platformFilter} onChange={e => setPlatformFilter(e.target.value)}>
            <option value="all">{t('All platforms')}</option>
            <option value="linux-amd64">Linux amd64</option>
            <option value="linux-arm64">Linux arm64</option>
            <option value="windows">Windows</option>
            <option value="macos">macOS</option>
            <option value="android">Android</option>
            <option value="unknown">{t('Platform unreported')}</option>
          </select>
          <select aria-label={t('Version filter')} value={versionFilter} onChange={e => setVersionFilter(e.target.value)}>
            <option value="all">{t('All versions')}</option>
            <option value="latest">{t('Latest')}</option>
            <option value="outdated">{t('Outdated')}</option>
            <option value="unreported">{t('Version unreported')}</option>
          </select>
          <select aria-label={t('Health filter')} value={healthFilter} onChange={e => setHealthFilter(e.target.value)}>
            <option value="all">{t('All active & offline')}</option>
            <option value="connected">{t('Connected only')}</option>
            <option value="offline">{t('Offline only')}</option>
            <option value="disk">{t('Disk critical / warning')}</option>
            <option value="alerts">{t('Needs attention')}</option>
            {summary.confirmedRemoved > 0 && <option value="confirmed_removed">{isZh ? '已确认移除' : 'Confirmed removed'} ({summary.confirmedRemoved})</option>}
            {summary.revoked > 0 && <option value="revoked">{t('Revoked credentials')} ({summary.revoked})</option>}
          </select>
        </div>

        <div className="u-fleet-batch-bar">
          <label className="u-fleet-select-all">
            <input
              type="checkbox"
              checked={filteredRows.length > 0 && filteredRows.every(r => selectedIds.has(r.id))}
              onChange={toggleSelectAllFiltered}
            />
            <span>{selectedIds.size > 0 ? t('{count} selected', { count: selectedIds.size }) : t('Select all ({count})', { count: filteredRows.length })}</span>
          </label>
          <div className="u-fleet-batch-actions">
            {selectedIds.size > 0 && (
              <>
                <button type="button" className="btn btn-ghost" disabled={!!busyAction} onClick={batchCopyUpgrade}>
                  {t('Copy upgrade commands')}
                </button>
                <button type="button" className="btn btn-ghost" disabled={!!busyAction} onClick={batchAssignRegion}>
                  {t('Assign region')}
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  disabled={!!busyAction || restartableSelectedCount === 0}
                  onClick={batchRestart}
                >
                  {t('Batch restart')} ({restartableSelectedCount})
                </button>
                <button
                  type="button"
                  className="btn btn-danger-outline"
                  disabled={!!busyAction || revocableSelectedCount === 0}
                  onClick={batchRevokeDisconnected}
                >
                  {t('Revoke disconnected')} ({revocableSelectedCount})
                </button>
                <button type="button" className="btn btn-ghost" onClick={() => setSelectedIds(new Set())}>
                  {t('Clear selection')}
                </button>
              </>
            )}
            {selectedIds.size === 0 && summary.outdated > 0 && (
              <button type="button" className="btn btn-ghost" onClick={batchCopyUpgrade}>
                {t('Copy all outdated upgrade commands')} ({summary.outdated})
              </button>
            )}
          </div>
        </div>
      </div>

      {filteredRows.length === 0 ? (
        <div className="u-empty">
          <div className="u-empty-icon">▣</div>
          <h3>{rows.length === 0 ? t('No Agents enrolled yet') : t('No Agents match the current filter')}</h3>
          <p>{t('Deploy a Linux, Windows, macOS, or Android Agent to attach SIM readers and cellular modems.')}</p>
        </div>
      ) : (
        <div className="u-fleet-list">
          {filteredRows.map(row => {
            const view = row.connected
              ? agentHealthPresentation(row.live, language)
              : row.statusCategory === 'revoked'
                ? { state: 'off', label: t('Revoked') }
                : row.statusCategory === 'confirmed_removed'
                  ? { state: 'off', label: isZh ? '已确认移除' : 'Confirmed removed' }
                  : { state: 'off', label: t('Offline') }
            const storage = row.storage || {}
            const isChecked = selectedIds.has(row.id)
            const isExpanded = expandedIds.has(row.id)
            const managerKind = row.live?.snapshot?.manager?.kind || row.meta?.manager || ''

            return (
              <article
                key={row.id}
                data-agent-id={row.id}
                className={`card u-fleet-card ${row.statusCategory === 'offline' ? 'is-offline' : ''} ${isChecked ? 'is-selected' : ''}`}
              >
                <div className="u-fleet-card-main">
                  <div className="u-fleet-ident">
                    <input
                      type="checkbox"
                      aria-label={`${t('Select')} ${row.displayTitle}`}
                      checked={isChecked}
                      onChange={() => toggleSelect(row.id)}
                    />
                    <div style={{ minWidth: 0, flex: 1 }}>
                      <div className="u-fleet-title-row">
                        <h3>{row.displayTitle}</h3>
                        {row.region && <span className="u-rs-pill u-fleet-region-pill">{row.region}</span>}
                        <FleetBadge tone={view.state}>{view.label}</FleetBadge>
                        {row.versionAlignment === 'outdated' && (
                          <FleetBadge tone="warning">{t('Outdated')} · v{row.meta.agent_version}</FleetBadge>
                        )}
                        {row.versionAlignment === 'latest' && (
                          <FleetBadge tone="ready">{t('Latest')} · v{row.meta.agent_version}</FleetBadge>
                        )}
                        {row.storageAlert && (
                          <FleetBadge tone={row.storageAlert === 'critical' ? 'critical' : 'warning'}>
                            {t('Disk')}: {agentHealthEnumLabel('storage', storage.state, language)}
                            {Number.isFinite(storage.used_percent) ? ` (${storage.used_percent}%)` : ''}
                          </FleetBadge>
                        )}
                      </div>

                      <div className="u-fleet-sub-row">
                        <code className="mono">{row.id}</code>
                        <span>· {agentPlatformLabel(row.meta?.platform, row.meta?.arch, t)}</span>
                        {managerKind && <span>· {agentHealthEnumLabel('manager', managerKind, language)}</span>}
                        {row.meta?.hostname && row.meta.hostname !== row.displayTitle && <span>· {row.meta.hostname}</span>}
                        {row.meta?.addresses?.length > 0 && <span className="mono">· {row.meta.addresses[0]}</span>}
                      </div>

                      {row.notes && (
                        <div className="u-fleet-notes">
                          {row.notes}
                          {row.metaSource === 'browser' && <small> ({t('local browser note')})</small>}
                        </div>
                      )}

                      {row.statusCategory === 'offline' && (
                        <div className="u-fleet-offline-alert">
                          <b>{t('Host unreachable')}</b>
                          {(row.modemsTotal + row.readersTotal > 0)
                            ? ` — ${t('{modems} modem(s), {readers} reader(s), {sims} SIM(s) offline', { modems: row.modemsTotal, readers: row.readersTotal, sims: row.simsCount })}`
                            : ` — ${t('Credential registered; no active WebSocket session')}`}
                          {row.lastSeenIso && ` · ${t('Last seen')}: ${new Date(row.lastSeenIso).toLocaleString()}`}
                        </div>
                      )}

                      {!!row.live?.snapshot?.issues?.length && (
                        <ul className="u-agent-issues" style={{ margin: '8px 0 0', paddingLeft: 18, fontSize: 12 }}>
                          {row.live.snapshot.issues.map((issue, idx) => (
                            <li key={`${issue.code}-${idx}`}>
                              {agentIssueLabel(issue, language)}
                              {issue.detail && <span style={{ color: 'var(--text-mute)' }}> ({issue.detail})</span>}
                            </li>
                          ))}
                        </ul>
                      )}
                    </div>
                  </div>

                  <div className="u-fleet-stats-and-actions">
                    <div className="u-fleet-quick-facts">
                      <div>
                        <span>{t('Hardware')}</span>
                        <b>
                          {row.connected
                            ? `${row.modemsOnline} ${t('modems')} · ${row.readersOnline} ${t('readers')}`
                            : `${row.modemsTotal} ${t('modems')} · ${row.readersTotal} ${t('readers')}`}
                        </b>
                      </div>
                      <div>
                        <span>{t('Heartbeat')}</span>
                        <b>{row.connected ? agentHeartbeatAge(row.seenAt, now, language) : t('Offline')}</b>
                      </div>
                      {Number.isFinite(storage.free_bytes) && storage.state !== 'unknown' && (
                        <div>
                          <span>{t('Disk free')}</span>
                          <b>{formatBytes(storage.free_bytes)} / {formatBytes(storage.total_bytes)}</b>
                        </div>
                      )}
                    </div>

                    <div className="u-fleet-row-actions">
                      <button type="button" className="btn btn-ghost" disabled={!!busyAction} onClick={() => openEditModal(row)}>
                        {t('Edit')}
                      </button>
                      <button
                        type="button"
                        className={`btn ${row.versionAlignment === 'outdated' ? 'btn-primary' : 'btn-ghost'}`}
                        disabled={!!busyAction}
                        onClick={() => setDeployModal({ open: true, targetAgent: row })}
                      >
                        {t(row.versionAlignment === 'outdated' ? 'Upgrade' : 'Commands')}
                      </button>
                      {row.canRestart && (
                        <button
                          type="button"
                          className="btn btn-ghost"
                          disabled={!!busyAction}
                          onClick={() => restartSingle(row)}
                        >
                          {busyAction === `restart:${row.id}` ? t('Waiting…') : t('Restart')}
                        </button>
                      )}
                      {row.canConfirmRemove && (
                        <button
                          type="button"
                          className="btn btn-ghost"
                          disabled={!!busyAction}
                          onClick={() => mutateAgentLifecycle(row, 'confirm_remove')}
                        >
                          {isZh ? '确认移除' : 'Confirm removal'}
                        </button>
                      )}
                      {row.canRestoreRemoved && (
                        <button
                          type="button"
                          className="btn btn-primary"
                          disabled={!!busyAction}
                          onClick={() => mutateAgentLifecycle(row, 'restore')}
                        >
                          {isZh ? '恢复显示' : 'Restore'}
                        </button>
                      )}
                      {row.canRevokeOffline && (
                        <button
                          type="button"
                          className="btn btn-danger-outline"
                          disabled={!!busyAction}
                          onClick={() => revokeSingle(row)}
                        >
                          {t('Revoke')}
                        </button>
                      )}
                      {row.devices.length > 0 && (
                        <button type="button" className="btn btn-ghost" onClick={() => toggleExpand(row.id)}>
                          {isExpanded ? t('Hide devices') : `${t('Devices')} (${row.devices.length})`}
                        </button>
                      )}
                    </div>
                  </div>
                </div>

                {isExpanded && row.devices.length > 0 && (
                  <div className="u-fleet-devices-drawer">
                    {row.devices.map(dev => (
                      <div key={dev.id} className="u-fleet-device-chip">
                        <div>
                          <b>{dev.name}</b>
                          <span className="mono" style={{ marginLeft: 8, fontSize: 12, color: 'var(--text-dim)' }}>
                            {dev.sim?.number ? `${dev.sim.number} · ` : ''}
                            {dev.sim?.iccid ? `ICCID ${formatMiddleEllipsis(dev.sim.iccid)}` : t('No SIM')}
                          </span>
                        </div>
                        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                          <FleetBadge tone={dev.present ? 'on' : 'error'}>
                            {dev.present ? t('Online') : t('Offline')}
                          </FleetBadge>
                          {onSelectDevice && (
                            <button type="button" className="btn btn-ghost" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => onSelectDevice(dev.id)}>
                              {t('Details')}
                            </button>
                          )}
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </article>
            )
          })}
        </div>
      )}

      {editingRow && (
        <div className="u-modal-backdrop" onClick={() => !busyAction && setEditingRow(null)}>
          <div
            className="card u-update-modal"
            role="dialog"
            aria-modal="true"
            aria-label={t('Edit Agent')}
            onClick={e => e.stopPropagation()}
          >
            <h3 style={{ marginTop: 0 }}>{t('Edit Agent')} · <code className="mono" style={{ fontSize: 13 }}>{editingRow.id}</code></h3>
            <div style={{ display: 'grid', gap: 12 }}>
              <label>
                {t('Alias / Display name')}
                <input
                  aria-label={t('Alias / Display name')}
                  maxLength={64}
                  value={editDraft.label}
                  onChange={e => setEditDraft(d => ({ ...d, label: e.target.value }))}
                  placeholder={editingRow.meta?.hostname || editingRow.id}
                />
              </label>
              <label>
                {t('Region')}
                <input
                  aria-label={t('Region')}
                  maxLength={32}
                  list="fleet-region-presets"
                  value={editDraft.region}
                  onChange={e => setEditDraft(d => ({ ...d, region: e.target.value }))}
                  placeholder="EU-West / HK / US"
                />
              </label>
              <label>
                {t('Notes')}
                <textarea
                  aria-label={t('Notes')}
                  rows={3}
                  maxLength={256}
                  value={editDraft.notes}
                  onChange={e => setEditDraft(d => ({ ...d, notes: e.target.value }))}
                  placeholder={t('Hardware location, SSH remark, or attached readers…')}
                />
              </label>
            </div>
            <div className="u-modal-actions" style={{ marginTop: 16 }}>
              <button type="button" className="btn btn-ghost" disabled={!!busyAction} onClick={() => setEditingRow(null)}>{t('Cancel')}</button>
              <button type="button" className="btn btn-primary" disabled={!!busyAction} onClick={saveMetadata}>
                {t(busyAction === 'metadata' ? 'Saving…' : 'Save')}
              </button>
            </div>
          </div>
        </div>
      )}

      {batchScriptPreview && (
        <div className="u-modal-backdrop" onClick={() => setBatchScriptPreview('')}>
          <div className="card u-deploy-modal" role="dialog" aria-modal="true" aria-label={t('Batch upgrade commands')} onClick={e => e.stopPropagation()}>
            <div className="u-proxy-modal-head">
              <div>
                <h2>{t('Batch upgrade commands')}</h2>
                <p>{t('Commands are grouped by host and platform with SHA-256 verification.')}</p>
              </div>
              <button type="button" className="u-modal-close" onClick={() => setBatchScriptPreview('')}>×</button>
            </div>
            <pre className="mono u-deploy-pre" style={{ marginTop: 14 }}>{batchScriptPreview}</pre>
            <div className="u-modal-actions" style={{ marginTop: 14 }}>
              <button
                type="button"
                className="btn btn-primary"
                onClick={async () => {
                  try { await navigator.clipboard.writeText(batchScriptPreview); showToast?.(t('Copied')) }
                  catch { showToast?.(t('Clipboard unavailable')) }
                }}
              >
                {t('Copy')}
              </button>
              <button type="button" className="btn btn-ghost" onClick={() => setBatchScriptPreview('')}>{t('Close')}</button>
            </div>
          </div>
        </div>
      )}

      <AgentDeployWizard
        open={deployModal.open}
        targetAgent={deployModal.targetAgent}
        fingerprint={fingerprint}
        releaseVersion={coreVersion || '2.3.0'}
        onClose={() => setDeployModal({ open: false, targetAgent: null })}
        onUpdated={loadFleet}
        showToast={showToast}
      />
    </section>
  )
}
