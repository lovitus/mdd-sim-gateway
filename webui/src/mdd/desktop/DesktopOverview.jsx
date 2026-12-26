import React, { useState } from 'react'
import { formatMiddleEllipsis } from '../linePresentation.js'
import { desktopHostedBadge, isDesktopHostOnlyLine } from './desktopBridge.js'
import { deriveLocalReaderGuide } from './cardLifecycle.js'
import { LocalModemGuide, LocalReaderGuide } from './DesktopCardGuide.jsx'

export default function DesktopOverview({ state, onNavigate, onOpenLogin, bridge, notify }) {
  const gate = state?.gate || {}
  const core = state?.core || {}
  const hw = state?.local_hardware || {}
  const lines = state?.lines || []
  const readers = hw.readers || []
  const modems = hw.modems || []
  const pool = state?.proxy_pool?.config || {}
  const rt = state?.runtime || {}
  const attention = state?.attention || {}
  const [busy, setBusy] = useState(false)

  const hostedLines = lines.filter(isDesktopHostOnlyLine)
  const coreManagedLines = lines.filter(l => l.source === 'core' && !isDesktopHostOnlyLine(l))
  const localLines = lines.filter(l => l.source === 'local')
  const readyLines = lines.filter(l => l.vowifi_ready || l.cellular_call || (isDesktopHostOnlyLine(l) && l.presence_state !== 'offline' && l.presence_state !== 'conflict' && (l.sms_ready || l.vowifi_sms)))
  const localReaders = readers.filter(r => String(r.sharing_mode || '').toLowerCase() === 'local')

  async function handleGuideAction(actionId, reader) {
    if (!actionId) return
    if (actionId === 'go_calls') {
      onNavigate('calls')
      return
    }
    if (actionId === 'open_proxypool') {
      onNavigate('proxypool')
      return
    }
    if (actionId === 'open_login') {
      onOpenLogin?.()
      return
    }
    if (actionId === 'unlock_pin') {
      onNavigate('readers')
      return
    }
    setBusy(true)
    try {
      if (actionId === 'start_vowifi') {
        await bridge.request('/readers/vowifi/start', { body: { reader_name: reader.reader_name } })
        notify?.(`正在为 ${reader.reader_name} 启动本机 VoWiFi…`)
      } else if (actionId === 'reconnect_vowifi') {
        await bridge.request('/readers/vowifi/reconnect', { body: { reader_name: reader.reader_name } })
        notify?.(`已触发 ${reader.reader_name} 立即重连 VoWiFi`)
      } else if (actionId === 'read_sim') {
        await bridge.request('/readers/sim-identity', { body: { reader_name: reader.reader_name } })
        notify?.('已刷新本机 SIM 身份')
      } else if (actionId === 'switch_local') {
        await bridge.request('/readers/mode', { body: { reader_name: reader.reader_name, mode: 'local' } })
        notify?.('已切换为本机独占模式，正在读取 SIM 卡信息…')
      } else if (actionId === 'rescan') {
        await bridge.request('/readers/rescan', { body: {} })
        notify?.('已完成本机读卡器重新扫描')
      }
    } catch (err) {
      notify?.(err.message || '操作失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleReconcileWFP() {
    setBusy(true)
    try {
      await bridge.request('/fleet/data-guard/reconcile', { body: {} })
      notify?.('已重新核验并加固本机 WFP 4G 隔离规则')
    } catch (err) {
      notify?.(err.message || 'WFP 隔离对账失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="dt-page">
      <div className="dt-grid-4">
        <div className="u-metric">
          <span>可用通话/短信线路</span>
          <strong>{readyLines.length} / {lines.length}</strong>
          <small style={{ color: 'var(--text-dim)', fontSize: 12 }}>
            Core {coreManagedLines.length}{hostedLines.length > 0 ? ` · Hosted ${hostedLines.length}` : ''} · 本机 {localLines.length}
          </small>
        </div>
        <div className="u-metric">
          <span>本机读卡器</span>
          <strong>{readers.length}</strong>
          <small style={{ color: 'var(--text-dim)', fontSize: 12 }}>
            本机独占 {localReaders.length} · 共享给 Core {readers.length - localReaders.length}
          </small>
        </div>
        <div className="u-metric">
          <span>本地代理池节点</span>
          <strong>{(pool.profiles || []).length}</strong>
          <small style={{ color: 'var(--text-dim)', fontSize: 12 }}>
            订阅源 {(pool.subscriptions || []).length} · 卡绑定 {Object.keys(pool.card_bindings || {}).length}
          </small>
        </div>
        <div className="u-metric">
          <span>未读与来电提醒</span>
          <strong>{(attention.unread_sms || 0) + (attention.unread_missed || 0)}</strong>
          <small style={{ color: 'var(--text-dim)', fontSize: 12 }}>
            未读短信 {attention.unread_sms || 0} · 未接来电 {attention.unread_missed || 0}
          </small>
        </div>
      </div>

      {hostedLines.length > 0 && (
        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <div>
              <h2>远程托管线路 (Hosted Lines)</h2>
              <p className="dt-section-sub">由远端 Agent 在宿主机本地执行的电话线路，仅支持收发短信，硬件/代理/eSIM 仅限宿主机管理 (host_only)</p>
            </div>
            <button type="button" className="btn btn-ghost" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => onNavigate('messages')}>
              查看短信
            </button>
          </div>
          <div className="dt-table-wrap">
            <table className="dt-table">
              <thead>
                <tr>
                  <th>线路 / 号码</th>
                  <th>宿主机</th>
                  <th>ICCID</th>
                  <th>短信状态</th>
                  <th style={{ textAlign: 'right' }}>操作</th>
                </tr>
              </thead>
              <tbody>
                {hostedLines.map(l => {
                  const presence = String(l.presence_state || '').trim().toLowerCase()
                  const isConflict = presence === 'conflict'
                  const isOffline = presence === 'offline'
                  const ready = !isConflict && !isOffline && Boolean(l.sms_ready || l.vowifi_sms)
                  return (
                    <tr key={`hosted:${l.line_id}`}>
                      <td>
                        <b>{l.name || l.line_id}</b>
                        <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>{l.msisdn || l.line_id}</div>
                      </td>
                      <td>
                        <div className="dt-row" style={{ gap: 5 }}>
                          <span className="dt-pill ok">{desktopHostedBadge(l)}</span>
                          <span className="dt-pill">host_only</span>
                        </div>
                      </td>
                      <td className="mono" style={{ fontSize: 12 }}>
                        {l.card_id ? formatMiddleEllipsis(l.card_id, 6, 4) : '—'}
                      </td>
                      <td>
                        <span className={`dt-pill ${ready ? 'ok' : isConflict ? 'err' : 'warn'}`}>
                          {isConflict ? '重复卡冲突' : isOffline ? '宿主机离线' : ready ? '短信就绪' : (l.blocking_reason || '未就绪')}
                        </span>
                      </td>
                      <td style={{ textAlign: 'right' }}>
                        <div className="dt-row" style={{ justifyContent: 'flex-end', gap: 6 }}>
                          {l.vowifi_ready && (
                            <button type="button" className="btn btn-ghost" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => onNavigate('calls')}>
                              拨号
                            </button>
                          )}
                          <button type="button" className="btn btn-primary" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => onNavigate('messages')}>
                            收发短信
                          </button>
                        </div>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {(readers.length > 0 || modems.length > 0) && (
        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <div>
              <h2>SIM / 硬件就绪引导</h2>
              <p className="dt-section-sub">按阶段指引完成插卡解锁、代理出口与 IMEI 绑定、VoWiFi 注册或蜂窝信号驻网</p>
            </div>
            <div className="dt-row" style={{ gap: 6 }}>
              {attention.pending_setup_count > 0 ? (
                <span className="dt-pill warn">{attention.pending_setup_count} 张卡待处理 / 注册中</span>
              ) : (
                <span className="dt-pill ok">本机硬件已就绪</span>
              )}
              <button type="button" className="btn btn-ghost" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => onNavigate('readers')}>
                配置读卡器与出口
              </button>
            </div>
          </div>
          {readers.map(r => (
            <LocalReaderGuide
              key={r.reader_name}
              reader={r}
              proxyPool={pool}
              core={core}
              lines={lines}
              compact
              busy={busy}
              onAction={handleGuideAction}
            />
          ))}
          {modems.map(m => (
            <LocalModemGuide
              key={m.equipment_id}
              modem={m}
              compact
              busy={busy}
              onReconcileWFP={handleReconcileWFP}
            />
          ))}
        </div>
      )}

      <div className="dt-grid-2">
        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <div>
              <h2>Core 远程托管会话</h2>
              <p className="dt-section-sub">管理多台远端 Agent 的 VoWiFi/4G 线路、通话、短信与远程 eSIM</p>
            </div>
            <span className={`dt-pill ${core.authenticated ? 'ok' : 'warn'}`}>
              {core.authenticated
                ? `已登录 · ${core.username}${core.role === 'member' ? ' (成员)' : ''}`
                : '未登录 (仅本机模式)'}
            </span>
          </div>
          <div style={{ fontSize: 13, color: 'var(--text-soft)' }}>
            {core.authenticated ? (
              <>
                <div>地址：<span className="mono">{core.base_url}</span></div>
                <div>实时流状态：<b>{core.ws_state || 'disconnected'}</b>（重连 {core.wss_reconnects || 0} 次）</div>
              </>
            ) : (
              <div>当前可直接管理本机读卡器、本机 VoWiFi、本地代理池和本机 eSIM；登录 Core 后自动合并远程全部线路与短信。</div>
            )}
          </div>
          <div className="dt-row">
            <button type="button" className="btn btn-primary" onClick={onOpenLogin}>
              {core.authenticated ? '切换账号 / Core' : '登录 Core'}
            </button>
            {core.authenticated && (
              <button
                type="button"
                className="btn btn-ghost"
                onClick={async () => {
                  try {
                    await bridge.request('/core/refresh', { body: {} })
                    notify?.('已刷新 Core 最新状态')
                  } catch (err) {
                    notify?.(err.message, 'error')
                  }
                }}
              >
                立即同步 Core
              </button>
            )}
            <button type="button" className="btn btn-ghost" onClick={() => onNavigate('calls')}>去拨号</button>
            <button type="button" className="btn btn-ghost" onClick={() => onNavigate('messages')}>看短信</button>
          </div>
        </div>

        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <div>
              <h2>本机硬件与按需内存释放</h2>
              <p className="dt-section-sub">关闭窗口自动销毁 WebView2 进程并退回原生托盘（0 残留进程）</p>
            </div>
            <span className="dt-pill ok">
              {gate.standalone_mode ? '独立模式' : `服务 ${hw.agent_state || '运行中'}`}
            </span>
          </div>
          <div style={{ fontSize: 13, color: 'var(--text-soft)' }}>
            <div>4G 隔离状态：<b>{hw.data_guard_summary || '待核验'}</b></div>
            <div>
              WebView2 统计：加载 <b>{rt.webview2_load_count || 0}</b> 次 · 释放 <b>{rt.webview2_release_count || 0}</b> 次 ·
              空闲自动释放 <b>{rt.auto_release_idle_minutes > 0 ? `${rt.auto_release_idle_minutes} 分钟` : '已禁用'}</b>
            </div>
            <div>Go 堆内存：<b>{(rt.go_heap_mb || 0).toFixed(1)} MB</b> · 活跃界面订阅：<b>{rt.active_ui_subscribers || 0}</b></div>
          </div>
          <div className="dt-row">
            <button type="button" className="btn btn-primary" onClick={() => onNavigate('readers')}>管理本机读卡器</button>
            <button type="button" className="btn btn-ghost" onClick={() => onNavigate('proxypool')}>本地代理池 & 订阅</button>
            <button type="button" className="btn btn-ghost" onClick={() => onNavigate('esim')}>双源 eSIM</button>
          </div>
        </div>
      </div>

      <div className="dt-section">
        <div className="dt-section-head">
          <div>
            <h3>本机读卡器快览</h3>
            <p className="dt-section-sub">支持在“读卡器与本地模式”页一键切换共享给 Core 或本机独占并配置 ICCID 代理出口与 15 位 IMEI</p>
          </div>
          <button type="button" className="btn btn-ghost" onClick={() => onNavigate('readers')}>进入读卡器管理</button>
        </div>
        {readers.length === 0 ? (
          <div className="u-note">暂未检测到本机 PC/SC 读卡器。插入读卡器后点击“读卡器与本地模式 → 重新扫描”。</div>
        ) : (
          <div className="dt-table-wrap">
            <table className="dt-table">
              <thead>
                <tr>
                  <th>读卡器</th>
                  <th>归属模式</th>
                  <th>SIM ICCID / 号码</th>
                  <th>本地 VoWiFi 出口与 IMEI</th>
                  <th>状态</th>
                </tr>
              </thead>
              <tbody>
                {readers.map(r => {
                  const isLocal = String(r.sharing_mode || '').toLowerCase() === 'local'
                  const guide = deriveLocalReaderGuide(r, pool, core, lines)
                  const pillTone = guide.overallTone === 'ok' ? 'ok' : guide.overallTone === 'err' ? 'err' : guide.overallTone === 'warn' || guide.overallTone === 'busy' ? 'warn' : ''
                  return (
                    <tr key={r.reader_name}>
                      <td><b>{r.reader_name}</b></td>
                      <td>
                        <span className={`dt-pill ${isLocal ? 'ok' : ''}`}>
                          {isLocal ? '本机独占 (Local)' : '共享给 Core (Shared)'}
                        </span>
                      </td>
                      <td className="mono" style={{ fontSize: 12 }}>
                        {r.effective_card_id ? formatMiddleEllipsis(r.effective_card_id, 7, 5) : (r.card_present ? '卡已插入 (待读取)' : '无卡')}
                        {r.observed_msisdn ? ` · ${r.observed_msisdn}` : ''}
                      </td>
                      <td style={{ fontSize: 12 }}>
                        {isLocal ? `${r.effective_proxy_label || '直连'} · IMEI ${formatMiddleEllipsis(r.effective_imei || '', 6, 4)}` : '由 Core 托管'}
                      </td>
                      <td>
                        <div className="dt-row" style={{ gap: 6 }}>
                          <span className={`dt-pill ${pillTone}`}>{guide.pillLabel}</span>
                          {guide.primaryAction && (
                            <button
                              type="button"
                              className="btn btn-ghost"
                              style={{ padding: '3px 8px', fontSize: 11.5 }}
                              disabled={busy}
                              onClick={() => handleGuideAction(guide.primaryAction.id, r)}
                            >
                              {guide.primaryAction.label}
                            </button>
                          )}
                        </div>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </div>
  )
}
