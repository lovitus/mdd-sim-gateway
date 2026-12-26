import React, { useCallback, useEffect, useState } from 'react'
import { api } from '../api.js'
import { useI18n } from '../i18n.jsx'

export default function UsageLedgerPanel({ instances = [] }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [windowMode, setWindowMode] = useState('monthly')
  const [lineFilter, setLineFilter] = useState('')
  const [principalFilter, setPrincipalFilter] = useState('')
  const [principals, setPrincipals] = useState([])
  const [ledger, setLedger] = useState(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  const load = useCallback(async () => {
    setLoading(true)
    setError('')
    try {
      const [pRes, uRes] = await Promise.all([
        api.accessPrincipals().catch(() => ({ principals: [] })),
        api.usageLedger({
          window: windowMode,
          line_id: lineFilter,
          principal_id: principalFilter,
          limit: 100,
        }),
      ])
      setPrincipals(Array.isArray(pRes?.principals) ? pRes.principals : [])
      setLedger(uRes)
    } catch (err) {
      setError(err.message || 'usage_ledger_unavailable')
    } finally {
      setLoading(false)
    }
  }, [windowMode, lineFilter, principalFilter])

  useEffect(() => {
    void load()
  }, [load])

  const summary = ledger?.summary || {}
  const entries = Array.isArray(ledger?.entries) ? ledger.entries : []
  const lineName = id => instances.find(l => String(l.id) === String(id))?.name || id

  return (
    <div data-section="usage-cdr">
      <div className="u-card-head">
        <div>
          <h2>{t('Usage & CDR')}</h2>
          <p className="u-hint">
            {isZh
              ? '只追加账本（usage-ledger.db），基于运营商计费时间戳与实际提交分片结算，完全独立于通话/短信历史删除操作。'
              : 'Append-only usage ledger (usage-ledger.db) settled from carrier timestamps and submitted SMS parts, immune to call/SMS history deletion.'}
          </p>
        </div>
        <button type="button" className="btn btn-ghost" disabled={loading} onClick={load}>
          {t(loading ? 'Loading…' : 'Refresh')}
        </button>
      </div>

      <div className="u-form-grid" style={{ marginTop: 10 }}>
        <div>
          <label>{t('Quota window')}</label>
          <select value={windowMode} onChange={e => setWindowMode(e.target.value)}>
            <option value="monthly">{t('Monthly')}</option>
            <option value="daily">{t('Daily')}</option>
          </select>
        </div>
        <div>
          <label>{t('Member')}</label>
          <select value={principalFilter} onChange={e => setPrincipalFilter(e.target.value)}>
            <option value="">{t('All principals')}</option>
            {principals.map(p => (
              <option key={p.id} value={p.id}>{p.display_name || p.username} ({p.role})</option>
            ))}
          </select>
        </div>
        <div>
          <label>{t('Line')}</label>
          <select value={lineFilter} onChange={e => setLineFilter(e.target.value)}>
            <option value="">{t('All lines')}</option>
            {instances.map(l => (
              <option key={l.id} value={String(l.id)}>{l.name || l.id}</option>
            ))}
          </select>
        </div>
      </div>

      {error && <p role="alert" className="u-error">{error}</p>}

      {!error && ledger && (
        <>
          <div className="u-details cols" style={{ marginTop: 12 }}>
            <div className="u-detail"><span>{t('Call minutes used')}</span><b>{Number(summary.call_minutes_used || 0)}</b></div>
            <div className="u-detail"><span>{t('SMS parts used')}</span><b>{Number(summary.sms_parts_used || 0)}</b></div>
            <div className="u-detail"><span>{t('Uncertain operations')}</span><b>{Number(summary.uncertain_operations || 0)}</b></div>
            <div className="u-detail"><span>{t('Resets at')}</span><b>{summary.resets_at ? new Date(summary.resets_at).toLocaleString() : '—'}</b></div>
          </div>

          <div style={{ marginTop: 12, maxHeight: 340, overflowY: 'auto' }}>
            {entries.length === 0 ? (
              <p className="u-note">{t('No usage records in this window.')}</p>
            ) : entries.map(entry => (
              <div className="u-detail" key={entry.id || entry.operation_id} style={{ flexWrap: 'wrap', fontSize: 12 }}>
                <span>
                  <b>{entry.kind}</b> · {entry.principal_id || 'owner'} · {lineName(entry.line_id)} · {entry.destination || '—'}
                  {entry.dest_country ? ` (${entry.dest_country})` : ''}
                </span>
                <b>
                  {entry.status}
                  {entry.kind === 'sms' ? ` · ${entry.sms_parts || 0} ${t('parts')}` : ` · ${entry.billable_minutes || 0} ${t('min')}`}
                </b>
              </div>
            ))}
          </div>
        </>
      )}
    </div>
  )
}
