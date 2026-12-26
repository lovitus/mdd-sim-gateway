import React, { useEffect, useMemo, useRef, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'
import { isMemberRole, resolveLineCapabilities } from '../accessControl.js'
import { dialogs } from '../../dialogs.js'
import {
  desktopHostedBadge,
  findDesktopCallBackfillLine,
  formatDesktopPolicyError,
  isDesktopHostOnlyLine,
  resolveDesktopCallMode,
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
  const hadExplicitSelectionRef = useRef(false)
  const [callMode, setCallMode] = useState('vowifi')
  const [dialValue, setDialValue] = useState('')
  const [busy, setBusy] = useState(false)
  const [audioProbeResult, setAudioProbeResult] = useState(null)
  const [historyFilter, setHistoryFilter] = useState('')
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

  const lineOptions = useMemo(() => {
    return lines.map(l => {
      const key = `${l.source}:${l.line_id}`
      const isHosted = isDesktopHostOnlyLine(l)
      const ready = l.vowifi_ready || l.cellular_call
      const badges = [
        isHosted ? desktopHostedBadge(l) : (l.source === 'local' ? '本机独占' : 'Core 托管'),
        isHosted ? 'Host-only' : '',
        !isHosted && l.egress_country ? l.egress_country.toUpperCase() : '',
        l.vowifi_ready ? 'VoWiFi' : '',
        !isHosted && l.cellular_call ? '4G' : '',
        l.proxy_label || '',
      ].filter(Boolean)
      return {
        value: key,
        title: l.name || l.line_id,
        phone: l.msisdn || '',
        iccid: l.card_id || '',
        keywords: [l.host_label, l.host_agent_id, l.execution_mode, l.management].filter(Boolean),
        status: ready ? '就绪' : (l.blocking_reason || l.local_state || l.blocked_summary || (l.enabled ? '未就绪' : '已停用')),
        statusTone: ready ? 'ready' : (l.enabled ? 'warning' : 'muted'),
        badges,
        raw: l,
      }
    })
  }, [lines])

  useEffect(() => {
    if (!lineOptions.length) {
      if (selectedLineKey.startsWith('core:')) {
        setSelectedLineKey('')
        setRevokedLineBanner('当前 Core 线路授权已被撤销或已离线，请重新明确选择可用线路')
      }
      return
    }
    if (selectedLineKey) {
      if (lineOptions.some(o => o.value === selectedLineKey)) {
        hadExplicitSelectionRef.current = true
        return
      }
      // Mid-session revocation / line disappearance: NEVER silently auto-switch to another Core line!
      if (selectedLineKey.startsWith('core:')) {
        setSelectedLineKey('')
        setRevokedLineBanner('原选定线路授权已变更或被撤销，已清除选择；请手动选择其他已授权线路')
        return
      }
    }
    if (hadExplicitSelectionRef.current && revokedLineBanner) return
    const best = lineOptions.find(o => o.raw.vowifi_ready || o.raw.cellular_call) || lineOptions[0]
    if (best) setSelectedLineKey(best.value)
  }, [lineOptions, selectedLineKey, revokedLineBanner])

  const selectedLine = useMemo(
    () => lineOptions.find(o => o.value === selectedLineKey)?.raw || null,
    [lineOptions, selectedLineKey],
  )
  const selectedCaps = useMemo(
    () => (selectedLine && selectedLine.source !== 'local' ? resolveLineCapabilities(selectedLine, coreRole) : null),
    [selectedLine, coreRole],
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

  const filteredCalls = useMemo(() => {
    const q = historyFilter.trim().toLowerCase()
    if (!q) return calls.slice(0, 80)
    return calls
      .filter(c =>
        [c.peer, c.caller, c.callee, c.line_id, c.transport, c.status, c.state, c.outcome]
          .filter(Boolean)
          .some(v => String(v).toLowerCase().includes(q)),
      )
      .slice(0, 80)
  }, [calls, historyFilter])

  async function handleDial() {
    if (!selectedLine) {
      notify?.('请先选择一条可用线路', 'error')
      return
    }
    if (!canDialSelected) {
      notify?.('当前账户未被授予在此线路拨出电话的权限', 'error')
      return
    }
    const target = dialValue.trim()
    if (!target) {
      notify?.('请输入国际 E.164 号码（如 +44...）或服务短码', 'error')
      return
    }
    const isHosted = isDesktopHostOnlyLine(selectedLine)
    const effectiveMode = selectedLine.source === 'local' ? 'vowifi' : (isHosted ? 'hosted' : callMode)
    const confirmed = await dialogs.confirm(
      `确认通过 ${selectedLine.name} (${selectedLine.source === 'local' ? '本机 VoWiFi' : (isHosted ? desktopHostedBadge(selectedLine) : callMode.toUpperCase())}) 呼出至 ${target}？通话可能产生运营商资费。`,
    )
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
            <label>呼出线路（名称 · 号码 · ICCID · 状态）</label>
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
              onChange={e => setDialValue(e.target.value)}
              onKeyDown={e => {
                if (e.key === 'Enter' && dialValue.trim()) handleDial()
              }}
              placeholder="+44 20 7946 0000"
            />
            <button
              type="button"
              className="btn btn-ghost"
              title="退格"
              onClick={() => setDialValue(prev => prev.slice(0, -1))}
            >
              ⌫
            </button>
          </div>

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
            <button type="button" className="btn btn-ghost" onClick={() => setDialValue(prev => (prev.startsWith('+') ? prev : '+' + prev))}>
              + 前缀
            </button>
            <button type="button" className="btn btn-ghost" onClick={() => setDialValue('')}>清空</button>
            <button
              type="button"
              className="btn btn-primary"
              style={{ flex: 1 }}
              disabled={busy || !selectedLine || !canDialSelected || !dialValue.trim()}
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
          {activeCalls.map(ac => (
            <div key={`${ac.source}:${ac.line_id}:${ac.call_id}`} className="dt-active-call-card dt-stack">
              <div className="dt-row-between">
                <div>
                  <span className="dt-pill ok">{ac.source === 'local' ? '本机 VoWiFi' : `Core ${ac.mode.toUpperCase()}`} · {ac.phase}</span>
                  <h3 style={{ margin: '6px 0 2px' }}>{ac.peer || '未知号码'}</h3>
                  <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>
                    线路：{ac.line_id} · {ac.message || '通话连接中'} · 上行 {ac.tx_frames} / 下行 {ac.rx_frames} 帧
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
          ))}

          <div className="dt-section dt-stack">
            <div className="dt-section-head">
              <div>
                <h3>通话记录</h3>
                <p className="dt-section-sub">合并显示 Core 历史记录与本机 VoWiFi 本地通话日志</p>
              </div>
              <div className="dt-row">
                {attention.unread_missed > 0 && (
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => bridge.request('/calls/clear-missed', { body: {} })}
                  >
                    清除未接 ({attention.unread_missed})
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

            {filteredCalls.length === 0 ? (
              <div className="u-note">暂无通话记录。</div>
            ) : (
              <div className="dt-call-list">
                {filteredCalls.map(item => {
                  const peer = item.peer || item.callee || item.caller || '未知号码'
                  const statusLabel = item.status || item.state || ''
                  return (
                    <div key={item.id || `${item.call_id}-${item.started_at}`} className="dt-call-item">
                      <div style={{ minWidth: 0 }}>
                        <div className="dt-row" style={{ gap: 6 }}>
                          <b>{peer}</b>
                          <span className="dt-pill">{item.direction === 'in' ? '呼入' : '呼出'}</span>
                          <span className="dt-pill">{item.transport || 'vowifi'}</span>
                          {statusLabel && <span className="dt-pill">{statusLabel}</span>}
                        </div>
                        <div style={{ fontSize: 12, color: 'var(--text-dim)', marginTop: 4 }}>
                          线路：{item.line_id} · {item.started_at ? new Date(item.started_at).toLocaleString() : '—'}
                          {item.duration_seconds ? ` · ${item.duration_seconds}s` : ''}
                        </div>
                      </div>
                      <button
                        type="button"
                        className="btn btn-ghost"
                        onClick={() => {
                          setDialValue(peer)
                          const matchedLine = findDesktopCallBackfillLine(item, lines)
                          if (matchedLine) {
                            setSelectedLineKey(`${matchedLine.source}:${matchedLine.line_id}`)
                            const preferred = item.transport === 'cellular' ? 'cellular' : 'vowifi'
                            setCallMode(resolveDesktopCallMode(matchedLine, preferred))
                          }
                        }}
                      >
                        回填拨号
                      </button>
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
