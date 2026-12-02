import React, { useEffect, useRef, useState } from 'react'
import { dialogs } from '../../dialogs.js'
import { api } from '../api.js'
import { useI18n } from '../i18n.jsx'
import { connectionPackage, loadPendingEnrollment, newAgentEnrollment, savePendingEnrollment } from '../agentEnrollment.js'
import { buildAgentDeployCommands, defaultDeployTabForAgent, sanitizeAgentMetadataDraft, saveLocalAgentMeta } from '../agentFleet.js'

const OS_TABS = [
  ['linux-systemd', 'Linux systemd'],
  ['linux-embedded', 'Linux Embedded'],
  ['windows', 'Windows PowerShell'],
  ['macos', 'macOS'],
  ['android', 'Android APK'],
]

export function AgentDeployTabs({
  initialTab = 'linux-systemd',
  initialLinuxArch = 'arm64',
  initialMacArch = 'arm64',
  mode = 'enroll',
  releaseVersion = '2.3.0',
  repoUrl = 'https://github.com/lovitus/mdd-sim-gateway',
  connectionBundle = '',
  agentLabel = '',
  showToast,
}) {
  const { t } = useI18n()
  const [osTab, setOsTab] = useState(initialTab)
  const [linuxArch, setLinuxArch] = useState(initialLinuxArch)
  const [macArch, setMacArch] = useState(initialMacArch)
  const [revealToken, setRevealToken] = useState(false)

  useEffect(() => {
    setOsTab(initialTab)
  }, [initialTab])

  const previewText = buildAgentDeployCommands({
    osTab,
    linuxArch,
    macArch,
    mode,
    releaseVersion,
    repoUrl,
    connectionBundle,
    maskSecret: !revealToken,
    agentLabel,
  })

  const copyRunnable = async () => {
    const fullCommand = buildAgentDeployCommands({
      osTab,
      linuxArch,
      macArch,
      mode,
      releaseVersion,
      repoUrl,
      connectionBundle,
      maskSecret: false,
      agentLabel,
    })
    try {
      await navigator.clipboard.writeText(fullCommand)
      showToast?.(t(mode === 'enroll' && connectionBundle ? 'Copied install & enrollment command' : 'Copied command'))
    } catch {
      showToast?.(t('Clipboard unavailable'))
    }
  }

  return (
    <div className="u-deploy-tabs-wrap">
      <div className="u-tabs" role="tablist" aria-label={t('Target operating system')}>
        {OS_TABS.map(([key, label]) => (
          <button
            key={key}
            type="button"
            role="tab"
            aria-selected={osTab === key}
            className={osTab === key ? 'active' : ''}
            onClick={() => setOsTab(key)}
          >
            {t(label)}
          </button>
        ))}
      </div>

      {(osTab === 'linux-systemd' || osTab === 'linux-embedded') && (
        <div className="u-deploy-subbar">
          <span>{t('Architecture')}:</span>
          {[['arm64', 'ARM64 (aarch64)'], ['amd64', 'x86_64 (amd64)']].map(([arch, label]) => (
            <button
              key={arch}
              type="button"
              className={`btn ${linuxArch === arch ? 'btn-primary' : 'btn-ghost'}`}
              style={{ padding: '4px 10px', fontSize: 12 }}
              onClick={() => setLinuxArch(arch)}
            >
              {label}
            </button>
          ))}
        </div>
      )}

      {osTab === 'macos' && (
        <div className="u-deploy-subbar">
          <span>{t('Package')}:</span>
          {[['arm64', 'Apple Silicon (arm64)'], ['universal', 'Universal (arm64 + x86_64)']].map(([arch, label]) => (
            <button
              key={arch}
              type="button"
              className={`btn ${macArch === arch ? 'btn-primary' : 'btn-ghost'}`}
              style={{ padding: '4px 10px', fontSize: 12 }}
              onClick={() => setMacArch(arch)}
            >
              {label}
            </button>
          ))}
        </div>
      )}

      <div className="u-deploy-code-box">
        <div className="u-deploy-code-actions">
          {mode === 'enroll' && connectionBundle && (
            <button type="button" className="btn btn-ghost" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => setRevealToken(v => !v)}>
              {t(revealToken ? 'Mask token in preview' : 'Preview with token')}
            </button>
          )}
          <button type="button" className="btn btn-primary" style={{ padding: '5px 12px', fontSize: 12 }} onClick={copyRunnable}>
            {t(mode === 'enroll' ? 'Copy one-click deploy command' : 'Copy upgrade command')}
          </button>
        </div>
        <pre className="mono u-deploy-pre">{previewText}</pre>
      </div>
    </div>
  )
}

export default function AgentDeployWizard({
  open,
  onClose,
  targetAgent = null, // null -> enroll new Agent; object -> upgrade existing Agent
  fingerprint = '',
  releaseVersion = '2.3.0',
  repoUrl = 'https://github.com/lovitus/mdd-sim-gateway',
  onUpdated,
  showToast,
}) {
  const { t } = useI18n()
  const isUpgrade = Boolean(targetAgent)
  const [server, setServer] = useState(() => globalThis.location?.origin || '')
  const [tlsMode, setTlsMode] = useState(fingerprint ? 'pin' : 'system')
  const [pin, setPin] = useState(fingerprint || '')
  const [confirmed, setConfirmed] = useState(false)
  const [alias, setAlias] = useState('')
  const [region, setRegion] = useState('')
  const [notes, setNotes] = useState('')
  const [busy, setBusy] = useState(false)
  const [pending, setPending] = useState(null)
  const [bundle, setBundle] = useState('')
  const [error, setError] = useState('')
  const inFlight = useRef(false)
  const mounted = useRef(true)

  useEffect(() => {
    mounted.current = true
    return () => { mounted.current = false }
  }, [])

  useEffect(() => {
    if (!open || isUpgrade) return
    try {
      const saved = loadPendingEnrollment()
      if (saved) setPending(saved)
    } catch (failure) {
      setError(failure.message)
    }
  }, [open, isUpgrade])

  useEffect(() => {
    if (!open) return undefined
    const onKey = event => {
      if (event.key === 'Escape' && !busy) onClose?.()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [open, busy, onClose])

  if (!open) return null

  const createEnrollment = async () => {
    if (inFlight.current) return
    inFlight.current = true
    setBusy(true)
    setError('')
    try {
      const frozen = pending || newAgentEnrollment({ server, mode: tlsMode, pin, directCore: confirmed })
      if (!(await dialogs.confirm(t('Add a new Agent credential for {agent}? Existing Agents are unchanged.', { agent: frozen.agent_id })))) return
      if (!mounted.current) return
      savePendingEnrollment(frozen)
      setPending(frozen)
      const result = await api.updateAgentCredentials({
        action: 'create',
        agent_id: frozen.agent_id,
        enrollment_id: frozen.enrollment_id,
      })
      const exported = connectionPackage(frozen, result)
      const meta = sanitizeAgentMetadataDraft({ label: alias, region, notes })
      if (meta.label || meta.region || meta.notes) {
        try {
          await api.updateAgentCredentials({ action: 'set_metadata', agent_id: frozen.agent_id, ...meta })
        } catch {
          saveLocalAgentMeta(frozen.agent_id, meta)
        }
      }
      if (!mounted.current) return
      setBundle(exported)
      await onUpdated?.()
    } catch (failure) {
      if (mounted.current) setError(failure.message)
    } finally {
      inFlight.current = false
      if (mounted.current) setBusy(false)
    }
  }

  const copyBundle = async () => {
    try {
      await navigator.clipboard.writeText(bundle)
      showToast?.(t('Copied'))
    } catch {
      setError(t('Clipboard unavailable'))
    }
  }

  const finishAndClose = () => {
    if (bundle) {
      savePendingEnrollment(null)
      setBundle('')
      setPending(null)
    }
    onClose?.()
  }

  const initialOsTab = targetAgent ? defaultDeployTabForAgent(targetAgent) : 'linux-systemd'
  const targetArch = String(targetAgent?.meta?.arch || '').toLowerCase()
  const initialLinuxArch = targetArch === 'amd64' || targetArch === 'x86_64' ? 'amd64' : 'arm64'
  const initialMacArch = targetArch === 'universal' || targetArch === 'amd64' ? 'universal' : 'arm64'

  return (
    <div className="u-modal-backdrop" onClick={!busy ? finishAndClose : undefined}>
      <div
        className="card u-deploy-modal"
        role="dialog"
        aria-modal="true"
        aria-label={t(isUpgrade ? 'Upgrade Agent' : 'Deploy / Add Agent')}
        onClick={e => e.stopPropagation()}
      >
        <div className="u-proxy-modal-head">
          <div>
            <h2>{isUpgrade ? `${t('Upgrade Agent')} · ${targetAgent.displayTitle}` : t('Deploy / Add Agent')}</h2>
            <p>
              {isUpgrade
                ? t('Existing credentials and 0600 config.json are preserved. Run the platform upgrade script below.')
                : t('Generate a scoped Agent credential and copy the ready-to-run command for your target OS.')}
            </p>
          </div>
          <button type="button" className="u-modal-close" aria-label={t('Dismiss')} disabled={busy} onClick={finishAndClose}>×</button>
        </div>

        {error && <p role="alert" className="u-error" style={{ marginTop: 10 }}>{t(error)}</p>}

        {isUpgrade ? (
          <div style={{ marginTop: 14 }}>
            <div className="u-note" style={{ marginBottom: 12 }}>
              <b>{targetAgent.displayTitle}</b> ({targetAgent.id}) · {targetAgent.meta?.agent_version ? `v${targetAgent.meta.agent_version}` : t('Version unreported')} → <b>v{releaseVersion || '2.3.0'}</b>
            </div>
            <AgentDeployTabs
              initialTab={initialOsTab}
              initialLinuxArch={initialLinuxArch}
              initialMacArch={initialMacArch}
              mode="upgrade"
              releaseVersion={releaseVersion}
              repoUrl={repoUrl}
              agentLabel={`${targetAgent.displayTitle} (${targetAgent.id})`}
              showToast={showToast}
            />
            <div className="u-modal-actions" style={{ marginTop: 16 }}>
              <button type="button" className="btn btn-primary" onClick={finishAndClose}>{t('Close')}</button>
            </div>
          </div>
        ) : (
          <div style={{ marginTop: 14 }}>
            {!pending && !bundle && (
              <>
                <div className="u-form-grid">
                  <label className="u-field">
                    {t('Agent connection URL')}
                    <input
                      aria-label={t('Agent connection URL')}
                      value={server}
                      disabled={busy}
                      onChange={e => { setServer(e.target.value); setConfirmed(false) }}
                    />
                  </label>
                  <label className="u-field">
                    {t('Certificate trust')}
                    <select
                      aria-label={t('Certificate trust')}
                      value={tlsMode}
                      disabled={busy}
                      onChange={e => { setTlsMode(e.target.value); setConfirmed(false) }}
                    >
                      <option value="system">{t('System CA validation')}</option>
                      <option value="pin">{t('Fixed certificate fingerprint')}</option>
                    </select>
                  </label>
                  {tlsMode === 'pin' && (
                    <div style={{ gridColumn: '1 / -1', display: 'grid', gap: 8 }}>
                      <label className="u-field">
                        {t('Trusted leaf SHA-256')}
                        <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                          <input
                            aria-label={t('Trusted leaf SHA-256')}
                            value={pin}
                            disabled={busy}
                            style={{ flex: '1 1 260px' }}
                            onChange={e => { setPin(e.target.value); setConfirmed(false) }}
                          />
                          {fingerprint && (
                            <button type="button" className="btn btn-ghost" disabled={busy} onClick={() => { setPin(fingerprint); setConfirmed(false) }}>
                              {t('Use this Core certificate')}
                            </button>
                          )}
                        </div>
                      </label>
                      <label style={{ display: 'flex', alignItems: 'center', gap: 6, color: 'var(--text-soft)' }}>
                        <input type="checkbox" checked={confirmed} disabled={busy} onChange={e => setConfirmed(e.target.checked)} />
                        {t('This trusted fingerprint belongs to the connection URL, not a different proxy endpoint.')}
                      </label>
                    </div>
                  )}
                  <label className="u-field">
                    {t('Alias / Display name')} ({t('optional')})
                    <input maxLength={64} value={alias} disabled={busy} placeholder="e.g. London ARM64 Box" onChange={e => setAlias(e.target.value)} />
                  </label>
                  <label className="u-field">
                    {t('Region / Group')} ({t('optional')})
                    <input maxLength={32} list="fleet-region-presets" value={region} disabled={busy} placeholder="e.g. EU-West / HK / US" onChange={e => setRegion(e.target.value)} />
                  </label>
                  <label className="u-field" style={{ gridColumn: '1 / -1' }}>
                    {t('Notes')} ({t('optional')})
                    <input maxLength={256} value={notes} disabled={busy} placeholder={t('Hardware location, SSH remark, or attached readers…')} onChange={e => setNotes(e.target.value)} />
                  </label>
                </div>
                <div className="u-modal-actions" style={{ marginTop: 16 }}>
                  <button type="button" className="btn btn-ghost" disabled={busy} onClick={finishAndClose}>{t('Close')}</button>
                  <button type="button" className="btn btn-primary" disabled={busy} onClick={createEnrollment}>
                    {t(busy ? 'Saving...' : 'Create credential')}
                  </button>
                </div>
              </>
            )}

            {pending && (
              <div className="u-note" style={{ marginBottom: 12 }}>
                <b>{alias ? `${alias} · ` : ''}{pending.agent_id}</b>
                <div style={{ overflowWrap: 'anywhere' }}>{pending.server_url}</div>
                <div>{t(bundle ? 'Credential created; Agent connection not yet verified' : 'Enrollment pending; retry preserves this identity')}</div>
              </div>
            )}

            {pending && !bundle && (
              <div className="u-modal-actions" style={{ marginTop: 14 }}>
                <button type="button" className="btn btn-ghost" disabled={busy} onClick={finishAndClose}>{t('Close')}</button>
                <button type="button" className="btn btn-primary" disabled={busy} onClick={createEnrollment}>{t('Retry this enrollment')}</button>
              </div>
            )}

            {bundle && (
              <>
                <p className="u-muted" style={{ fontSize: 12, margin: '8px 0 6px' }}>
                  {t('Sensitive connection package. This token remains valid until revoked or rotated.')}
                </p>
                <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginBottom: 14 }}>
                  <input
                    aria-label={t('Agent connection package')}
                    type="password"
                    readOnly
                    value={bundle}
                    autoComplete="off"
                    style={{ flex: '1 1 240px' }}
                  />
                  <button type="button" className="btn btn-ghost" onClick={copyBundle}>{t('Copy connection package')}</button>
                </div>
                <AgentDeployTabs
                  initialTab="linux-systemd"
                  mode="enroll"
                  releaseVersion={releaseVersion}
                  repoUrl={repoUrl}
                  connectionBundle={bundle}
                  agentLabel={alias || pending?.agent_id || ''}
                  showToast={showToast}
                />
                <div className="u-modal-actions" style={{ marginTop: 16 }}>
                  <button type="button" className="btn btn-primary" onClick={finishAndClose}>{t('Close')}</button>
                </div>
              </>
            )}
          </div>
        )}
      </div>
    </div>
  )
}
