import React, { useEffect, useMemo, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import InfoPopover from '../views/InfoPopover.jsx'
import { isMemberRole, resolveLineCapabilities } from '../accessControl.js'
import { dialogs } from '../../dialogs.js'
import { checkCrossCountryDial, normalizeDesktopDialTarget } from '../../simCountry.js'
import {
  buildDesktopLineOptions,
  buildDesktopLineTechDetails,
  describeDesktopCallOutcome,
  describeDesktopLineIdentity,
  desktopLineSelectionKey,
  findDesktopCallBackfillLine,
  formatDesktopPolicyError,
  formatDesktopReadableLineSummary,
  formatDesktopTimestamp,
  formatDesktopTransportLabel,
  isDesktopHostOnlyLine,
  reconcileDesktopDialLineSelection,
  resolveDesktopCallMode,
  resolveDesktopRecordLine,
} from './desktopBridge.js'

const DIAL_KEYS = [
  { key: '1', sub: '' },
  { key: '2', sub: 'ABC' },
  { key: '3', sub: 'DEF' },
  { key: '4', sub: 'GHI' },
  { key: '5', sub: 'JKL' },
  { key: '6', sub: 'MNO' },
  { key: '7', sub: 'PQRS' },
  { key: '8', sub: 'TUV' },
  { key: '9', sub: 'WXYZ' },
  { key: '*', sub: '' },
  { key: '0', sub: '+' },
  { key: '#', sub: '' },
]

function formatDuration(startedAt) {
  if (!startedAt) return '00:00'
  const sec = Math.max(0, Math.floor((Date.now() - new Date(startedAt).getTime()) / 1000))
  const mm = String(Math.floor(sec / 60)).padStart(2, '0')
  const ss = String(sec % 60).padStart(2, '0')
  return `${mm}:${ss}`
}

export default function DesktopCalls({ state, bridge, notify, onBusyChange }) {
  const lines = state?.lines || []
  const activeCalls = state?.active_calls || []
  const calls = state?.calls || []
  const audio = state?.audio || {}
  const attention = state?.attention || {}
  const coreRole = state?.core?.role || ''
  const isMember = isMemberRole(coreRole)

  const [selectedLineKey, setSelectedLineKey] = useState('')
  const [revokedLineBanner, setRevokedLineBanner] = useState('')
  const [callMode, setCallMode] = useState('vowifi')
  const [dialValue, setDialValue] = useState('')
  const [dialError, setDialError] = useState('')
  const [busy, setBusy] = useState(false)
  const [audioProbeResult, setAudioProbeResult] = useState(null)
  const [historyFilter, setHistoryFilter] = useState('')
  const [missedOnly, setMissedOnly] = useState(false)
  const [, setTick] = useState(0)

  const hasLiveActiveCall = activeCalls.some(c => c.phase === 'active')

  // Duration ticker runs STRICTLY ONLY while a live active call exists — zero idle timers!
  useEffect(() => {
    if (!hasLiveActiveCall) return undefined
    const timer = setInterval(() => setTick(v => v + 1), 1000)
    return () => clearInterval(timer)
  }, [hasLiveActiveCall])

  useEffect(() => {
    onBusyChange?.(dialValue.trim().length > 0 || activeCalls.length > 0)
    return () => onBusyChange?.(false)
  }, [dialValue, activeCalls.length, onBusyChange])

  const lineOptions = useMemo(
    () => buildDesktopLineOptions(lines, { mode: 'dial' }),
    [lines],
  )

  useEffect(() => {
    const next = reconcileDesktopDialLineSelection({
      selectedLineKey,
      lineOptions,
      revokedLineBanner,
    })
    if (next.selectedLineKey !== selectedLineKey) {
      setSelectedLineKey(next.selectedLineKey)
    }
    if (next.revokedLineBanner !== revokedLineBanner) {
      setRevokedLineBanner(next.revokedLineBanner)
    }
  }, [lineOptions, selectedLineKey, revokedLineBanner])

  const selectedLineOption = useMemo(
    () => lineOptions.find(o => o.value === selectedLineKey) || null,
    [lineOptions, selectedLineKey],
  )
  const selectedLine = selectedLineOption?.raw || null
  const selectedCaps = useMemo(
    () => (selectedLine && selectedLine.source !== 'local' ? resolveLineCapabilities(selectedLine, coreRole) : null),
    [selectedLine, coreRole],
  )
  const crossCheck = useMemo(
    () => checkCrossCountryDial(selectedLine, dialValue, 'zh'),
    [selectedLine, dialValue],
  )
  const selectedLineTechDetails = useMemo(
    () => buildDesktopLineTechDetails(selectedLine),
    [selectedLine],
  )
  const canDialSelected = !selectedLine || selectedLine.source === 'local' || !isMember || Boolean(selectedCaps?.dial_outbound)
  const selectedRelayOnly = Boolean(isMember && selectedLine && selectedLine.source !== 'local' && selectedCaps?.media_privacy_policy !== 'direct_allowed')

  useEffect(() => {
    setCallMode(prev => resolveDesktopCallMode(selectedLine, prev))
  }, [selectedLine?.source, selectedLine?.line_id, selectedLine?.vowifi_ready, selectedLine?.cellular_call])

  const playbackOptions = useMemo(
    () => [
      { value: '', title: '系统默认扬声器 / 耳机 (WASAPI)' },
      ...(audio.playback_devices || []).map(d => ({
        value: d.id,
        title: d.name || d.id,
        status: d.is_default ? '默认' : '',
      })),
    ],
    [audio.playback_devices],
  )

  const captureOptions = useMemo(
    () => [
      { value: '', title: '系统默认麦克风 (WASAPI)' },
      ...(audio.capture_devices || []).map(d => ({
        value: d.id,
        title: d.name || d.id,
        status: d.is_default ? '默认' : '',
      })),
    ],
    [audio.capture_devices],
  )

  const totalUnreadMissed = attention.unread_missed || 0
  const loadedUnreadMissedCount = useMemo(
    () => calls.filter(c => Boolean(c.unread_missed)).length,
    [calls],
  )

  useEffect(() => {
    if (missedOnly && totalUnreadMissed === 0) {
      setMissedOnly(false)
    }
  }, [missedOnly, totalUnreadMissed])

  const filteredCalls = useMemo(() => {
    const base = missedOnly ? calls.filter(c => Boolean(c.unread_missed)) : calls
    const limit = missedOnly ? Math.max(80, base.length) : 80
    const q = historyFilter.trim().toLowerCase()
    if (!q) return base.slice(0, limit)
    return base
      .filter(c => {
        const matched = resolveDesktopRecordLine(c, lines)
        const idInfo = describeDesktopLineIdentity(matched, c)
        const outcome = describeDesktopCallOutcome(c)
        const trLabel = formatDesktopTransportLabel(c, matched)
        return [
          c.peer,
          c.caller,
          c.callee,
          c.line_id,
          c.transport,
          c.status,
          c.state,
          c.outcome,
          idInfo.phone,
          idInfo.name,
          idInfo.compactLabel,
          idInfo.detailLabel,
          idInfo.iccid,
          idInfo.carrier,
          outcome.label,
          trLabel,
        ]
          .filter(Boolean)
          .some(v => String(v).toLowerCase().includes(q))
      })
      .slice(0, limit)
  }, [calls, lines, historyFilter, missedOnly])

  async function handleDial() {
    if (!selectedLine || !selectedLineOption) {
      notify?.('请先选择一条可用线路', 'error')
      return
    }
    if (selectedLineOption.disabled) {
      const msg = selectedLineOption.status
        ? `当前所选线路不可拨号（${selectedLineOption.status}），请选择其他可用线路`
        : '当前所选线路未就绪或已停用，无法呼出'
      setDialError(msg)
      notify?.(msg, 'error')
      return
    }
    if (!canDialSelected) {
      notify?.('当前账户未被授予在此线路拨出电话的权限', 'error')
      return
    }
    const rawTarget = dialValue.trim()
    if (!rawTarget) {
      setDialError('请输入国际 E.164 号码（如 +447700900123 或 00447700900123）或 2–6 位服务短码')
      notify?.('请输入国际 E.164 号码（如 +44...）或服务短码', 'error')
      return
    }
    const target = normalizeDesktopDialTarget(rawTarget)
    if (!target) {
      setDialError('号码格式无效：请使用国际 E.164 格式（以 + 或 00 开头，如 +447700900123）或 2–6 位服务短码')
      notify?.('号码格式无效，请使用 + 国际号、00 国际号或 2–6 位短码', 'error')
      return
    }
    setDialError('')
    const isHosted = isDesktopHostOnlyLine(selectedLine)
    const effectiveMode = selectedLine.source === 'local' ? 'vowifi' : (isHosted ? 'hosted' : callMode)
    const readableLine = formatDesktopReadableLineSummary(selectedLine, null, effectiveMode)
    const dialCross = checkCrossCountryDial(selectedLine, target, 'zh')
    const baseConfirm = `确认通过 ${readableLine} 呼出至 ${target}？通话可能产生运营商资费。`
    const confirmText = dialCross.crossCountry
      ? `⚠️【跨国呼叫提示】当前线路归属 ${dialCross.lineCountryName}，目标号码 ${target} 归属 ${dialCross.targetCountryName}，可能产生国际长途或漫游资费。\n\n${baseConfirm}`
      : baseConfirm
    const confirmed = await dialogs.confirm(confirmText)
    if (!confirmed) return
    setBusy(true)
    try {
      await bridge.request('/calls/start', {
        body: {
          source: selectedLine.source,
          line_id: selectedLine.line_id,
          mode: effectiveMode,
          callee: target,
          expected_card_id: selectedLine.card_id || '',
          expected_session_generation: selectedLine.session_generation || '',
          expected_execution_revision: Number(selectedLine.execution_revision || 0) || 0,
          provider_kind: selectedLine.provider_kind || '',
        },
      })
      notify?.(`正在呼叫 ${target}…`)
    } catch (err) {
      notify?.(formatDesktopPolicyError(err) || '拨号失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleKeyPress(k) {
    const liveCall = activeCalls.find(c => c.phase === 'active')
    if (liveCall) {
      try {
        await bridge.request('/calls/dtmf', {
          body: { source: liveCall.source, line_id: liveCall.line_id, call_id: liveCall.call_id, signal: k },
        })
      } catch (err) {
        notify?.(`DTMF ${k} 发送失败：${err.message}`, 'error')
      }
      return
    }
    setDialError('')
    setDialValue(prev => prev + k)
  }

  async function handleAudioProbe() {
    setBusy(true)
    try {
      const res = await bridge.request('/audio/probe', { body: {} })
      setAudioProbeResult(res.result)
      notify?.(res.result?.Message || '音频 500ms 自检已完成')
    } catch (err) {
      notify?.(err.message || '音频自检失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="dt-page">
      <div className="dt-calls-layout">
        {/* Left: Softphone Dialpad & Audio Controls */}
        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <div>
              <h2>软电话拨号盘</h2>
              <p className="dt-section-sub">支持 Core 远程 VoWiFi/4G 与本机独占 VoWiFi 统一拨号</p>
            </div>
            {selectedLine?.source === 'core' && !isDesktopHostOnlyLine(selectedLine) && (
              <div className="dt-segmented">
                <button type="button" className={callMode === 'vowifi' ? 'active' : ''} onClick={() => setCallMode('vowifi')}>
                  VoWiFi
                </button>
                <button type="button" className={callMode === 'cellular' ? 'active' : ''} onClick={() => setCallMode('cellular')}>
                  4G 蜂窝
                </button>
              </div>
            )}
          </div>

          <div>
            <div className="dt-row-between" style={{ marginBottom: 4 }}>
              <label style={{ margin: 0 }}>呼出线路（名称 · 本方号码 · 通道）</label>
              {selectedLine && (
                <InfoPopover
                  compact
                  ariaLabel="查看当前线路技术详情"
                  title="线路技术详情"
                  items={selectedLineTechDetails}
                />
              )}
            </div>
            <RichSelect
              options={lineOptions}
              value={selectedLineKey}
              onChange={val => {
                setRevokedLineBanner('')
                setSelectedLineKey(val)
              }}
              placeholder="选择可用线路…"
              searchPlaceholder="搜索线路名称、号码或 ICCID 后四位…"
            />
          </div>
          {revokedLineBanner && (
            <div className="dt-pill err" data-banner="desktop-line-revoked" style={{ borderRadius: 10, whiteSpace: 'normal' }}>
              {revokedLineBanner}
            </div>
          )}
          {selectedLine && !canDialSelected && (
            <div className="dt-pill warn" data-banner="desktop-dial-not-granted" style={{ borderRadius: 10, whiteSpace: 'normal' }}>
              当前账户未被授予在此线路拨出电话的权限
            </div>
          )}
          {selectedRelayOnly && (
            <div className="u-note" style={{ margin: 0 }}>
              媒体隐私策略：仅使用 TURN 中继（隐藏双方公网 IP）
            </div>
          )}

          <div className="dt-row">
            <input
              className="dt-dial-input mono"
              style={{ flex: 1 }}
              value={dialValue}
              onChange={e => {
                setDialError('')
                setDialValue(e.target.value)
              }}
              onKeyDown={e => {
                if (e.key === 'Enter' && dialValue.trim()) handleDial()
              }}
              placeholder="+44 20 7946 0000"
            />
            <button
              type="button"
              className="btn btn-ghost"
              title="退格"
              onClick={() => {
                setDialError('')
                setDialValue(prev => prev.slice(0, -1))
              }}
            >
              ⌫
            </button>
          </div>
          {dialError && (
            <div className="dt-pill err" role="alert" data-banner="desktop-dial-error" style={{ borderRadius: 10, whiteSpace: 'normal' }}>
              {dialError}
            </div>
          )}
          {crossCheck.crossCountry && (
            <div className="dt-cross-country-banner" role="status" data-banner="desktop-cross-country-dial">
              ⚠️ 跨国拨号提示：本方线路归属 {crossCheck.lineCountryName}，目标号码归属 {crossCheck.targetCountryName}，可能产生国际长途或漫游资费。
            </div>
          )}

          <div className="dt-dialpad" role="group" aria-label="数字拨号键盘">
            {DIAL_KEYS.map(item => (
              <button
                key={item.key}
                type="button"
                className="dt-dial-key"
                onClick={() => handleKeyPress(item.key)}
                onContextMenu={e => {
                  if (item.key === '0') {
                    e.preventDefault()
                    setDialValue(prev => prev + '+')
                  }
                }}
              >
                <strong>{item.key}</strong>
                <span>{item.sub || '\u00A0'}</span>
              </button>
            ))}
          </div>

          <div className="dt-row">
            <button type="button" className="btn btn-ghost" onClick={() => { setDialError(''); setDialValue(prev => (prev.startsWith('+') ? prev : '+' + prev)) }}>
              + 前缀
            </button>
            <button type="button" className="btn btn-ghost" onClick={() => { setDialError(''); setDialValue('') }}>清空</button>
            <button
              type="button"
              className="btn btn-primary"
              style={{ flex: 1 }}
              disabled={busy || !selectedLineOption || selectedLineOption.disabled || !canDialSelected || !dialValue.trim()}
              onClick={handleDial}
            >
              {busy ? '拨号中…' : '立即呼出'}
            </button>
          </div>

          <div className="dt-local-config-box">
            <div className="dt-row-between">
              <strong style={{ fontSize: 13 }}>本机 WASAPI 语音设备</strong>
              <div className="dt-row">
                <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} onClick={() => bridge.request('/audio/refresh', { body: {} })}>
                  刷新设备
                </button>
                <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} disabled={busy} onClick={handleAudioProbe}>
                  500ms 自检
                </button>
              </div>
            </div>
            <div>
              <label>扬声器 / 耳机（播放）</label>
              <RichSelect
                compact
                options={playbackOptions}
                value={audio.selected_playback || ''}
                onChange={id => bridge.request('/audio/select', { body: { playback_id: id, capture_id: audio.selected_capture || '' } })}
              />
            </div>
            <div>
              <label>麦克风（采集）</label>
              <RichSelect
                compact
                options={captureOptions}
                value={audio.selected_capture || ''}
                onChange={id => bridge.request('/audio/select', { body: { playback_id: audio.selected_playback || '', capture_id: id } })}
              />
            </div>
            {audioProbeResult && (
              <div className="u-note">
                采集帧：{audioProbeResult.CaptureFrames} · 峰值：{audioProbeResult.CapturePeak} · {audioProbeResult.Message || (audioProbeResult.Silent ? '检测到静音' : '采集正常')}
              </div>
            )}
          </div>
        </div>

        {/* Right: Live Active Calls & Call History */}
        <div className="dt-stack">
          {activeCalls.map(ac => {
            const acLine = resolveDesktopRecordLine(ac, lines)
            const acReadable = formatDesktopReadableLineSummary(acLine, ac, ac.mode)
            const acTech = [
              { label: '通话 ID', value: ac.call_id, mono: true },
              ...buildDesktopLineTechDetails(acLine, ac),
              { label: '语音帧', value: `上行 ${ac.tx_frames} / 下行 ${ac.rx_frames}` },
            ]
            return (
              <div key={`${ac.source}:${ac.line_id}:${ac.call_id}`} className="dt-active-call-card dt-stack">
                <div className="dt-row-between">
                  <div>
                    <div className="dt-row" style={{ gap: 6 }}>
                      <span className="dt-pill ok">{ac.source === 'local' ? '本机 VoWiFi' : formatDesktopTransportLabel(ac, acLine)} · {ac.phase}</span>
                      <InfoPopover compact ariaLabel="查看通话技术详情" title="实时通话详情" items={acTech} />
                    </div>
                    <h3 style={{ margin: '6px 0 2px' }}>{ac.peer || '未知号码'}</h3>
                    <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>
                      本方：{acReadable} · {ac.message || '通话连接中'}
                    </div>
                  </div>
                  <strong className="mono" style={{ fontSize: 22 }}>
                    {ac.phase === 'active' ? formatDuration(ac.started_at) : '…'}
                  </strong>
                </div>
                <div className="dt-row">
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => bridge.request('/calls/mute', { body: { source: ac.source, line_id: ac.line_id, call_id: ac.call_id, muted: !ac.muted } })}
                  >
                    {ac.muted ? '取消静音' : '静音'}
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => bridge.request('/calls/reconcile', { body: { source: ac.source, line_id: ac.line_id } })}
                  >
                    核对状态
                  </button>
                  {ac.pending_lease_confirm_call_id && (
                    <button
                      type="button"
                      className="btn btn-primary"
                      onClick={() => bridge.request('/readers/vowifi/retry-lease', {
                        body: {
                          reader_name: ac.reader_name,
                          inst_id: ac.pending_lease_confirm_inst_id,
                          call_id: ac.pending_lease_confirm_call_id,
                        },
                      })}
                    >
                      核销通话锁
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn btn-danger"
                    onClick={() => bridge.request('/calls/hangup', { body: { source: ac.source, line_id: ac.line_id, call_id: ac.call_id } })}
                  >
                    挂断
                  </button>
                </div>
              </div>
            )
          })}

          <div className="dt-section dt-stack">
            <div className="dt-section-head">
              <div>
                <h3>通话记录</h3>
                <p className="dt-section-sub">合并显示 Core 历史记录与本机 VoWiFi 本地通话日志</p>
              </div>
              <div className="dt-row">
                {(totalUnreadMissed > 0 || missedOnly) && (
                  <button
                    type="button"
                    className={`btn ${missedOnly ? 'btn-primary' : 'btn-ghost'}`}
                    onClick={() => setMissedOnly(prev => !prev)}
                  >
                    {missedOnly
                      ? '显示全部'
                      : `仅看未读未接 (${loadedUnreadMissedCount < totalUnreadMissed ? `${loadedUnreadMissedCount}/${totalUnreadMissed}` : totalUnreadMissed})`}
                  </button>
                )}
                {totalUnreadMissed > 0 && (
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => bridge.request('/calls/clear-missed', { body: {} }).catch(err => notify?.(err.message || '清除未接状态失败', 'error'))}
                  >
                    清除未接 ({totalUnreadMissed})
                  </button>
                )}
                {state?.core?.authenticated && (
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => bridge.request('/calls/history/refresh', { body: {} })}
                  >
                    刷新记录
                  </button>
                )}
              </div>
            </div>

            <input
              value={historyFilter}
              onChange={e => setHistoryFilter(e.target.value)}
              placeholder="筛选号码、线路或通话状态…"
            />

            {missedOnly && totalUnreadMissed > loadedUnreadMissedCount && (
              <div className="u-note" style={{ margin: 0 }}>
                当前已加载通话历史包含 {loadedUnreadMissedCount} 条未读未接，另有 {totalUnreadMissed - loadedUnreadMissedCount} 条较早的未读未接位于更早历史页；可点击「刷新记录」加载更多或「清除未接」统一标为已读。
              </div>
            )}

            {filteredCalls.length === 0 ? (
              <div className="u-note">
                {!state?.core?.authenticated
                  ? '暂无本机通话记录（当前未登录远程 Core；登录远程 Core 后可同步查看 Core 托管通话与未接记录）。'
                  : (missedOnly ? '当前没有未接来电记录。' : '暂无通话记录。')}
              </div>
            ) : (
              <div className="dt-call-list">
                {filteredCalls.map(item => {
                  const rawPeer = String(item.peer || item.callee || item.caller || '').trim()
                  const peerLabel = rawPeer || (item.direction === 'in' ? '未显示来电号码' : '未知对端号码')
                  const matchedLine = resolveDesktopRecordLine(item, lines)
                  const lineInfo = describeDesktopLineIdentity(matchedLine, item)
                  const outcome = describeDesktopCallOutcome(item)
                  const transportLabel = formatDesktopTransportLabel(item, matchedLine)
                  const readableHistoryLine = lineInfo.hasPhone
                    ? lineInfo.detailLabel
                    : formatDesktopReadableLineSummary(matchedLine, item)
                  const isUnreadMissed = Boolean(item.unread_missed)
                  const timeLabel = formatDesktopTimestamp(item.started_at, { includeSeconds: true }) || '—'
                  const clearSingleMissed = () => {
                    if (!isUnreadMissed) return
                    bridge?.request('/calls/clear-missed', {
                      body: { source: item.source || 'core', call_id: item.call_id || item.id || '' },
                    }).catch(err => notify?.(err.message || '标记未接已读失败', 'error'))
                  }
                  return (
                    <div
                      key={item.id || `${item.call_id}-${item.started_at}`}
                      className="dt-call-item"
                      style={isUnreadMissed ? { borderLeft: '3px solid var(--danger, #dc2626)' } : undefined}
                    >
                      <div style={{ minWidth: 0, flex: 1 }}>
                        <div className="dt-row" style={{ gap: 6, flexWrap: 'wrap' }}>
                          <b className="mono">{peerLabel}</b>
                          <span className="dt-pill">{item.direction === 'in' ? '↙ 呼入' : '↗ 呼出'}</span>
                          <span className="dt-pill">{transportLabel}</span>
                          <span className={`dt-pill ${outcome.tone}`}>{outcome.label}</span>
                          <InfoPopover
                            compact
                            ariaLabel="查看通话记录技术详情"
                            title={peerLabel}
                            items={[
                              { label: '通话 ID', value: item.call_id || item.id || '', mono: true },
                              ...buildDesktopLineTechDetails(matchedLine, item),
                            ]}
                          />
                        </div>
                        <div className="dt-call-meta-row">
                          <span className="dt-call-line-label" title={readableHistoryLine}>
                            <span>{lineInfo.hasPhone ? '本方号码' : '本方线路'}：</span>
                            <span style={{ color: 'var(--text-soft)', fontWeight: 500 }}>{readableHistoryLine}</span>
                          </span>
                          <span className="dt-call-time">{timeLabel}</span>
                        </div>
                      </div>
                      <div className="dt-row" style={{ gap: 6, flexShrink: 0 }}>
                        {isUnreadMissed && (
                          <button
                            type="button"
                            className="btn btn-ghost"
                            onClick={clearSingleMissed}
                          >
                            标为已读
                          </button>
                        )}
                        <button
                          type="button"
                          className="btn btn-ghost"
                          disabled={!rawPeer}
                          onClick={() => {
                            clearSingleMissed()
                            setDialError('')
                            if (rawPeer) setDialValue(rawPeer)
                            const isLocalCall = String(item.source || '').trim().toLowerCase() === 'local'
                            const candidateBackfill = findDesktopCallBackfillLine(item, lines)
                            const backfillLine = isLocalCall
                              ? matchedLine
                              : (matchedLine || (candidateBackfill && (!item.card_id || !candidateBackfill.card_id || String(candidateBackfill.card_id) === String(item.card_id)) ? candidateBackfill : null))
                            const targetInfo = backfillLine ? describeDesktopLineIdentity(backfillLine, item) : null
                            const targetLabel = backfillLine
                              ? (targetInfo.hasPhone
                                ? targetInfo.detailLabel
                                : formatDesktopReadableLineSummary(backfillLine, item))
                              : ''
                            const backfillPresence = String(backfillLine?.presence_state || '').trim().toLowerCase()
                            const isBackfillHosted = String(backfillLine?.execution_mode || '').trim().toLowerCase() === 'agent_hosted'
                            const isBackfillDialReady = Boolean(
                              backfillLine
                              && backfillLine.enabled !== false
                              && backfillPresence !== 'offline'
                              && !(isBackfillHosted && backfillPresence === 'conflict')
                              && (Boolean(backfillLine.vowifi_ready) || Boolean(backfillLine.cellular_call))
                            )
                            if (backfillLine && isBackfillDialReady) {
                              const prevKey = selectedLine ? desktopLineSelectionKey(selectedLine) : selectedLineKey
                              const nextKey = desktopLineSelectionKey(backfillLine)
                              setRevokedLineBanner('')
                              setSelectedLineKey(nextKey)
                              const preferred = item.transport === 'cellular' ? 'cellular' : 'vowifi'
                              setCallMode(resolveDesktopCallMode(backfillLine, preferred))
                              if (nextKey !== prevKey) {
                                notify?.(`已切换呼出线路至「${targetLabel}」，并填入 ${rawPeer}`)
                              } else {
                                notify?.(`已填入 ${rawPeer}（呼出线路保持为「${targetLabel}」）`)
                              }
                            } else if (isLocalCall && !backfillLine) {
                              setSelectedLineKey('')
                              setRevokedLineBanner('原通话所属本机 SIM 卡已变更或缺少 ICCID 绑定，已清空呼出线路选择，请手动选择当前 SIM 卡')
                              notify?.('已回填号码；原通话所属本机 SIM 卡与当前读卡器不匹配，请手动选择呼出线路')
                            } else if (backfillLine) {
                              notify?.(`已填入 ${rawPeer}；原通话线路「${targetLabel}」当前不可用，呼出线路未切换，请确认后再拨`)
                            } else {
                              notify?.(`已填入 ${rawPeer}；原通话所属线路当前不可用，呼出线路未切换，请确认后再拨`)
                            }
                          }}
                        >
                          {item.direction === 'in' ? '回拨' : (item.direction === 'out' ? '重拨' : '回拨/重拨')}
                        </button>
                      </div>
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}
