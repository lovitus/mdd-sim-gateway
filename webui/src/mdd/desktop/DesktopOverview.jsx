import React from 'react'
import { formatMiddleEllipsis } from '../linePresentation.js'

export default function DesktopOverview({ state, onNavigate, onOpenLogin, bridge, notify }) {
  const gate = state?.gate || {}
  const core = state?.core || {}
  const hw = state?.local_hardware || {}
  const lines = state?.lines || []
  const readers = hw.readers || []
  const pool = state?.proxy_pool?.config || {}
  const rt = state?.runtime || {}
  const attention = state?.attention || {}

  const readyLines = lines.filter(l => l.vowifi_ready || l.cellular_call)
  const localReaders = readers.filter(r => String(r.sharing_mode || '').toLowerCase() === 'local')

  return (
    <div className="dt-page">
      <div className="dt-grid-4">
        <div className="u-metric">
          <span>可用通话/短信线路</span>
          <strong>{readyLines.length} / {lines.length}</strong>
          <small style={{ color: 'var(--text-dim)', fontSize: 12 }}>
            Core {lines.filter(l => l.source === 'core').length} · 本机 {lines.filter(l => l.source === 'local').length}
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

      <div className="dt-grid-2">
        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <div>
              <h2>Core 远程托管会话</h2>
              <p className="dt-section-sub">管理多台远端 Agent 的 VoWiFi/4G 线路、通话、短信与远程 eSIM</p>
            </div>
            <span className={`dt-pill ${core.authenticated ? 'ok' : 'warn'}`}>
              {core.authenticated ? `已登录 · ${core.username}` : '未登录 (仅本机模式)'}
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
                      <td>{isLocal ? (r.vowifi_state || 'stopped') : (r.sharing_state || 'shared')}</td>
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
