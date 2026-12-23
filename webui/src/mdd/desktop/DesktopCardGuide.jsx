import React, { useEffect, useState } from 'react'
import { deriveLocalModemGuide, deriveLocalReaderGuide } from './cardLifecycle.js'
import { formatMiddleEllipsis } from '../linePresentation.js'

function toneToPillClass(tone) {
  if (tone === 'ok') return 'ok'
  if (tone === 'err') return 'err'
  if (tone === 'warn' || tone === 'busy') return 'warn'
  return ''
}

function SignalBars({ bars = 0, percent = null }) {
  return (
    <span className="dt-signal-wrap" title={percent !== null ? `蜂窝信号强度 ${percent}%` : '蜂窝信号未知'}>
      <span className="dt-signal-bars" aria-hidden="true">
        {[1, 2, 3, 4, 5].map(level => (
          <span key={level} className={`dt-signal-bar lv-${level} ${bars >= level ? 'lit' : ''}`} />
        ))}
      </span>
      <span className="dt-signal-pct">{percent !== null ? `${percent}%` : '--'}</span>
    </span>
  )
}

export function LocalReaderGuide({
  reader,
  proxyPool,
  core,
  lines = [],
  compact = false,
  busy = false,
  onAction,
}) {
  const guide = deriveLocalReaderGuide(reader, proxyPool, core, lines)
  const isLeaseUncertain = String(reader?.vowifi_code || '').toLowerCase() === 'call_lease_uncertain'
  const isRetrying = String(reader?.vowifi_state || '').toLowerCase() === 'retrying' && Boolean(reader?.vowifi_next_retry_at) && !isLeaseUncertain
  const [countdownSec, setCountdownSec] = useState(0)

  useEffect(() => {
    if (!isRetrying) {
      setCountdownSec(0)
      return undefined
    }
    const compute = () => {
      const target = Date.parse(reader.vowifi_next_retry_at)
      if (Number.isNaN(target)) return 0
      return Math.max(0, Math.ceil((target - Date.now()) / 1000))
    }
    const initial = compute()
    setCountdownSec(initial)
    if (initial <= 0) {
      return undefined
    }
    const timer = setInterval(() => {
      const next = compute()
      setCountdownSec(next)
      if (next <= 0) {
        clearInterval(timer)
      }
    }, 1000)
    return () => clearInterval(timer)
  }, [isRetrying, reader?.vowifi_next_retry_at])

  const cardID = reader?.effective_card_id || ''

  return (
    <div className={`dt-guide tone-${guide.overallTone} ${compact ? 'compact' : ''}`}>
      <div className="dt-guide-head">
        <div className="dt-guide-title-col">
          <div className="dt-row" style={{ gap: 8 }}>
            <span className={`dt-pill ${toneToPillClass(guide.overallTone)}`}>{guide.pillLabel}</span>
            {compact && (
              <strong style={{ fontSize: 13.5 }}>{reader?.reader_name || '本机读卡器'}</strong>
            )}
            {compact && cardID && (
              <span className="mono" style={{ fontSize: 11.5, color: 'var(--text-dim)' }}>
                {formatMiddleEllipsis(cardID, 6, 4)}
                {reader?.observed_msisdn ? ` · ${reader.observed_msisdn}` : ''}
              </span>
            )}
            {isRetrying && countdownSec > 0 && (
              <span className="dt-guide-countdown">{countdownSec}s 后自动重试</span>
            )}
          </div>
          <div className="dt-guide-headline">{guide.headline}</div>
          {guide.subline && <div className="dt-guide-subline">{guide.subline}</div>}
        </div>

        <div className="dt-guide-actions">
          {guide.secondaryAction && (
            <button
              type="button"
              className="btn btn-ghost"
              style={{ padding: '5px 10px', fontSize: 12 }}
              disabled={busy}
              onClick={() => onAction?.(guide.secondaryAction.id, reader)}
            >
              {guide.secondaryAction.label}
            </button>
          )}
          {guide.primaryAction && (
            <button
              type="button"
              className={`btn ${guide.primaryAction.tone === 'ghost' ? 'btn-ghost' : 'btn-primary'}`}
              style={{ padding: '5px 12px', fontSize: 12.5 }}
              disabled={busy}
              onClick={() => onAction?.(guide.primaryAction.id, reader)}
            >
              {guide.primaryAction.label}
            </button>
          )}
        </div>
      </div>

      <div className="dt-guide-steps" style={{ gridTemplateColumns: `repeat(${guide.steps.length}, minmax(0, 1fr))` }}>
        {guide.steps.map(step => (
          <div key={step.key} className={`dt-guide-step st-${step.status}`}>
            <div className="dt-guide-bar" />
            <div className="dt-guide-step-label">{step.label}</div>
            <div className="dt-guide-step-cap" title={step.caption}>{step.caption}</div>
          </div>
        ))}
      </div>

      {guide.diagnosis && (
        <div className={`dt-guide-diag tone-${guide.diagnosis.tone}`}>
          <div className="dt-guide-diag-head">
            <span className="dt-guide-layer-tag">{guide.diagnosis.layerLabel}</span>
            <span className="dt-guide-diag-detail">{guide.diagnosis.detail}</span>
          </div>
          {!compact && guide.diagnosis.suggestion && (
            <div className="dt-guide-diag-tip">建议处理：{guide.diagnosis.suggestion}</div>
          )}
        </div>
      )}
    </div>
  )
}

export function LocalModemGuide({
  modem,
  compact = false,
  busy = false,
  onReconcileWFP,
  onReleaseRaw,
}) {
  const guide = deriveLocalModemGuide(modem)
  const cardID = modem?.card_id || ''

  return (
    <div className={`dt-guide tone-${guide.overallTone} ${compact ? 'compact' : ''}`}>
      <div className="dt-guide-head">
        <div className="dt-guide-title-col">
          <div className="dt-row" style={{ gap: 8 }}>
            <span className={`dt-pill ${toneToPillClass(guide.overallTone)}`}>{guide.pillLabel}</span>
            <strong style={{ fontSize: 13.5 }} className="mono">{modem?.equipment_id || '本机 4G 模块'}</strong>
            <SignalBars bars={guide.signalBars} percent={guide.signalPercent} />
            {guide.operatorLabel && guide.operatorLabel !== '—' && (
              <span className="dt-pill">{guide.operatorLabel}</span>
            )}
            {cardID && (
              <span className="mono" style={{ fontSize: 11.5, color: 'var(--text-dim)' }}>
                ICCID {formatMiddleEllipsis(cardID, 6, 4)}
              </span>
            )}
          </div>
          <div className="dt-guide-headline">{guide.headline}</div>
          {guide.subline && <div className="dt-guide-subline">{guide.subline}</div>}
        </div>

        <div className="dt-guide-actions">
          {modem?.raw_source_active && onReleaseRaw && (
            <button
              type="button"
              className="btn btn-danger-outline"
              style={{ padding: '5px 10px', fontSize: 12 }}
              disabled={busy}
              onClick={() => onReleaseRaw(modem)}
            >
              释放 USB/IP 透传
            </button>
          )}
          {!guide.wfpHealthy && onReconcileWFP && (
            <button
              type="button"
              className="btn btn-primary"
              style={{ padding: '5px 10px', fontSize: 12 }}
              disabled={busy}
              onClick={() => onReconcileWFP(modem)}
            >
              重对账 WFP 隔离
            </button>
          )}
        </div>
      </div>

      <div className="dt-guide-steps" style={{ gridTemplateColumns: `repeat(${guide.steps.length}, minmax(0, 1fr))` }}>
        {guide.steps.map(step => (
          <div key={step.key} className={`dt-guide-step st-${step.status}`}>
            <div className="dt-guide-bar" />
            <div className="dt-guide-step-label">{step.label}</div>
            <div className="dt-guide-step-cap" title={step.caption}>{step.caption}</div>
          </div>
        ))}
      </div>
    </div>
  )
}
