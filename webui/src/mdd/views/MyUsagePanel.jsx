import React, { useCallback, useEffect, useState } from 'react'
import { api } from '../api.js'
import { useI18n } from '../i18n.jsx'

export default function MyUsagePanel({ authState, instances = [] }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [data, setData] = useState(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  const load = useCallback(async () => {
    setLoading(true)
    setError('')
    try {
      const res = await api.usageMe()
      setData(res)
    } catch (err) {
      setError(err.message || 'usage_unavailable')
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load, authState?.principal_id, authState?.grant_revision])

  const lineName = lineID => instances.find(l => String(l.id) === String(lineID))?.name || lineID
  const summary = data?.summary || {}
  const lines = Array.isArray(data?.lines) ? data.lines : []
  const entries = Array.isArray(data?.entries) ? data.entries : []

  return (
    <div className="card u-panel" data-section="my-usage">
      <div className="u-card-head">
        <div>
          <h2>{t('My usage')}</h2>
          <p className="u-hint">
            {isZh
              ? '计费分钟与短信分片来自网关只追加用量账本，删除通话或短信历史不会重置额度。'
              : 'Call minutes and SMS parts come from the append-only usage ledger; clearing history does not reset quotas.'}
          </p>
        </div>
        <button type="button" className="btn btn-ghost" disabled={loading} onClick={load}>
          {t(loading ? 'Loading…' : 'Refresh')}
        </button>
      </div>
      {error && <p role="alert" className="u-error">{error}</p>}
      {!error && data && (
        <>
          <div className="u-details cols" style={{ marginTop: 10 }}>
            <div className="u-detail">
              <span>{t('Call minutes used')}</span>
              <b>{Number(summary.call_minutes_used || 0)}{summary.call_minutes_reserved ? ` (+${summary.call_minutes_reserved} ${t('reserved')})` : ''}</b>
            </div>
            <div className="u-detail">
              <span>{t('SMS parts used')}</span>
              <b>{Number(summary.sms_parts_used || 0)}{summary.sms_parts_reserved ? ` (+${summary.sms_parts_reserved} ${t('reserved')})` : ''}</b>
            </div>
            <div className="u-detail">
              <span>{t('Quota window')}</span>
              <b>{summary.window || 'monthly'}</b>
            </div>
            <div className="u-detail">
              <span>{t('Resets at')}</span>
              <b>{summary.resets_at ? new Date(summary.resets_at).toLocaleString() : '—'}</b>
            </div>
          </div>

          {lines.length > 0 && (
            <div style={{ marginTop: 12 }}>
              <h3>{t('Per-line quotas')}</h3>
              {lines.map(item => {
                const quota = item.quota || {}
                const ls = item.summary || {}
                const maxMin = Number(quota.max_call_minutes || 0)
                const maxSms = Number(quota.max_sms_parts || 0)
                return (
                  <div className="u-detail" key={item.line_id} style={{ flexWrap: 'wrap' }}>
                    <span>{lineName(item.line_id)}</span>
                    <b>
                      {t('Calls')}: {Number(ls.call_minutes_used || 0)}{maxMin > 0 ? ` / ${maxMin} ${t('min')}` : ` ${t('min')}`}
                      {' · '}
                      {t('SMS')}: {Number(ls.sms_parts_used || 0)}{maxSms > 0 ? ` / ${maxSms} ${t('parts')}` : ` ${t('parts')}`}
                    </b>
                  </div>
                )
              })}
            </div>
          )}

          {entries.length > 0 && (
            <details style={{ marginTop: 10 }}>
              <summary>{t('Recent ledger activity')} ({entries.length})</summary>
              <div style={{ maxHeight: 220, overflowY: 'auto', marginTop: 6 }}>
                {entries.slice(0, 20).map(entry => (
                  <div className="u-detail" key={entry.id || entry.operation_id} style={{ fontSize: 12 }}>
                    <span>
                      {entry.kind} · {lineName(entry.line_id)} · {entry.destination || entry.dest_country || '—'}
                    </span>
                    <b>
                      {entry.status}
                      {entry.kind === 'sms' ? ` · ${entry.sms_parts || 0} ${t('parts')}` : ` · ${entry.billable_minutes || 0} ${t('min')}`}
                    </b>
                  </div>
                ))}
              </div>
            </details>
          )}
        </>
      )}
    </div>
  )
}
