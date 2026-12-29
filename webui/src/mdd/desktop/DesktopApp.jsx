import React, { useCallback, useEffect, useRef, useState } from 'react'
import DialogHost from '../../DialogHost.jsx'
import InfoPopover from '../views/InfoPopover.jsx'
import { useI18n } from '../i18n.jsx'
import {
  buildDesktopLineTechDetails,
  createDesktopBridge,
  formatDesktopCompactVersion,
  formatDesktopPolicyError,
  formatDesktopReadableLineSummary,
  formatDesktopTransportLabel,
  isDesktopPhoneLinkLine,
  isReadableDesktopHostLabel,
  parseDesktopRoute,
  resolveDesktopRecordLine,
} from './desktopBridge.js'
import DesktopLoginModal from './DesktopLoginModal.jsx'
import DesktopOverview from './DesktopOverview.jsx'
import DesktopCalls from './DesktopCalls.jsx'
import DesktopMessages from './DesktopMessages.jsx'
import DesktopReaders from './DesktopReaders.jsx'
import DesktopProxyPool from './DesktopProxyPool.jsx'
import DesktopEsim from './DesktopEsim.jsx'
import DesktopFleet from './DesktopFleet.jsx'
import DesktopSystem from './DesktopSystem.jsx'
import './desktop.css'

const NAV_ITEMS = [
  { id: 'overview', label: '概览' },
  { id: 'calls', label: '通话' },
  { id: 'messages', label: '短信' },
  { id: 'readers', label: '读卡器与本地模式' },
  { id: 'proxypool', label: '本地代理池 & 订阅' },
  { id: 'esim', label: 'eSIM (双源)' },
  { id: 'fleet', label: '设备 · 4G · 车队' },
  { id: 'system', label: '系统 · 通知 · 诊断' },
]

export default function DesktopApp() {
  const { t } = useI18n()
  const [route, setRoute] = useState(() => parseDesktopRoute(typeof window !== 'undefined' ? window.location.hash : ''))
  const [state, setState] = useState(null)
  const [connStatus, setConnStatus] = useState('connecting')
  const [bootErr, setBootErr] = useState('')
  const [loginOpen, setLoginOpen] = useState(false)
  const [childBusy, setChildBusy] = useState(false)
  const [themeMode, setThemeMode] = useState(() => {
    try {
      return localStorage.getItem('mdd-theme') || 'auto'
    } catch {
      return 'auto'
    }
  })
  const [toast, setToast] = useState(null)
  const bridgeRef = useRef(null)
  const toastTimerRef = useRef(null)

  const notify = useCallback((message, tone = 'info') => {
    setToast({ id: Date.now(), message: String(message || ''), tone })
    if (toastTimerRef.current) clearTimeout(toastTimerRef.current)
    toastTimerRef.current = setTimeout(() => setToast(null), 4200)
  }, [])

  useEffect(() => {
    const root = document.documentElement
    if (themeMode === 'light' || themeMode === 'dark') {
      root.setAttribute('data-theme', themeMode)
    } else {
      root.removeAttribute('data-theme')
    }
    try {
      localStorage.setItem('mdd-theme', themeMode)
    } catch {
      // ignore
    }
  }, [themeMode])

  useEffect(() => {
    const bridge = createDesktopBridge({
      onState: next => setState(next),
      onConnectionChange: st => setConnStatus(st),
      onReleased: () => setConnStatus('released'),
    })
    bridgeRef.current = bridge

    const onPageHide = () => bridge.dispose()
    const onHashChange = () => setRoute(parseDesktopRoute(window.location.hash))
    window.addEventListener('pagehide', onPageHide)
    window.addEventListener('hashchange', onHashChange)

    bridge
      .start()
      .then(data => {
        if (data?.initial_route && !window.location.hash) {
          const r = parseDesktopRoute(data.initial_route)
          setRoute(r)
          window.location.hash = `#${r}`
        }
      })
      .catch(err => setBootErr(err?.message || '连接本机桌面桥接服务失败'))

    return () => {
      window.removeEventListener('pagehide', onPageHide)
      window.removeEventListener('hashchange', onHashChange)
      if (toastTimerRef.current) clearTimeout(toastTimerRef.current)
      bridge.dispose()
    }
  }, [])

  const navigate = useCallback(nextRoute => {
    const clean = parseDesktopRoute(nextRoute)
    setRoute(clean)
    if (typeof window !== 'undefined' && window.location.hash !== `#${clean}`) {
      window.location.hash = `#${clean}`
    }
    bridgeRef.current?.reportUiState({ route: clean })
  }, [])

  useEffect(() => {
    bridgeRef.current?.reportUiState({ route, busy: loginOpen || childBusy })
  }, [route, loginOpen, childBusy])

  const bridge = bridgeRef.current
  const gate = state?.gate || { state: 'connecting', message: '正在连接本机 Agent 服务…' }
  const core = state?.core || {}
  const isCoreMember = String(core?.role || '').trim().toLowerCase() === 'member'
  const remoteOnlyMember = isCoreMember && Boolean(gate?.remote_only_mode)
  const visibleNavItems = remoteOnlyMember
    ? NAV_ITEMS.filter(item => ['overview', 'calls', 'messages', 'system'].includes(item.id))
    : isCoreMember
      // Keep local-exclusive readers, proxy pool, and local eSIM intact for member; hide remote Core fleet.
      ? NAV_ITEMS.filter(item => item.id !== 'fleet')
      : NAV_ITEMS
  const attention = state?.attention || {}
  const incomingCalls = state?.incoming_calls || []

  useEffect(() => {
    if (!state || gate.state !== 'ready') return
    if (!visibleNavItems.some(item => item.id === route)) {
      navigate('overview')
    }
  }, [state, gate.state, route, visibleNavItems, navigate])

  // Fail-closed Service Bootstrapper Gate (matches gui_management_windows.go invariants)
  if (!state || gate.state !== 'ready') {
    return (
      <div className="dt-gate-wrap">
        <DialogHost language="zh" />
        {gate.state === 'standalone_setup' && (
          <DesktopLoginModal
            open={loginOpen}
            onClose={() => setLoginOpen(false)}
            core={core}
            bridge={bridge}
            notify={notify}
          />
        )}
        <div className="dt-gate-card">
          <div className="dt-row">
            <div className="dt-brand-mark">M</div>
            <div>
              <h2 style={{ margin: 0 }}>MDD Agent Desktop</h2>
              <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>Windows 本机服务安全引导检查</div>
            </div>
          </div>

          <div className={`dt-pill ${gate.state === 'connecting' ? 'warn' : 'err'}`} style={{ whiteSpace: 'pre-wrap', borderRadius: 10 }}>
            {bootErr || gate.message || '正在检查本机 MDDAgent Windows 服务…'}
          </div>

          {gate.state === 'standalone_setup' && core.authenticated && (
            <div className="dt-pill ok" style={{ borderRadius: 10 }}>
              已登录远程 Core：{core.username || 'operator'} ({core.base_url || '已连接'}) · 本机硬件未启用
            </div>
          )}

          <div className="dt-row" style={{ flexWrap: 'wrap' }}>
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => {
                setBootErr('')
                const req = bridge?.getCsrfToken()
                  ? bridge.request('/gate/refresh', { body: {} })
                  : bridge?.start()?.then(data => {
                      if (data?.initial_route && !window.location.hash) {
                        const r = parseDesktopRoute(data.initial_route)
                        setRoute(r)
                        window.location.hash = `#${r}`
                      }
                    })
                req?.catch(e => setBootErr(e?.message || '连接本机桌面桥接服务失败'))
              }}
            >
              重新读取服务
            </button>
            {gate.state === 'access_denied' && !gate.is_elevated_admin && (
              <button
                type="button"
                className="btn btn-ghost"
                onClick={() => bridge?.request('/gate/elevate', { body: {} }).catch(e => setBootErr(e.message))}
              >
                以管理员身份打开
              </button>
            )}
            {gate.state === 'standalone_setup' && (
              <>
                <button
                  type="button"
                  className="btn btn-primary"
                  onClick={() => setLoginOpen(true)}
                >
                  {core.authenticated ? '切换远程 Core 账户' : '登录远程 Core'}
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => bridge?.request('/gate/remote-only', { body: {} }).catch(e => setBootErr(e.message))}
                >
                  进入仅远程 Core 工作台（不启用本机硬件）
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => bridge?.request('/gate/standalone', { body: {} }).catch(e => setBootErr(e.message))}
                >
                  进入仅本机离线模式 (Local-Only)
                </button>
              </>
            )}
            <button
              type="button"
              className="btn btn-ghost"
              onClick={() => bridge?.request('/ui/release', { body: {} }).catch(() => {})}
            >
              退回托盘
            </button>
          </div>
        </div>
      </div>
    )
  }

  const activeNav = visibleNavItems.find(n => n.id === route) || visibleNavItems[0] || NAV_ITEMS[0]

  return (
    <div className="dt-shell">
      <DialogHost language="zh" />
      <DesktopLoginModal
        open={loginOpen}
        onClose={() => setLoginOpen(false)}
        core={core}
        bridge={bridge}
        notify={notify}
      />

      <aside className="dt-sidebar">
        <div className="dt-brand">
          <div className="dt-brand-mark">M</div>
          <div>
            <div className="dt-brand-title">MDD Agent</div>
            <div className="dt-brand-sub">{gate.standalone_mode ? '独立本机模式' : 'Windows Desktop'}</div>
          </div>
        </div>

        <nav className="dt-nav" aria-label="主导航">
          {visibleNavItems.map(item => {
            const badge =
              item.id === 'calls'
                ? (attention.unread_missed || 0)
                : item.id === 'messages'
                  ? (attention.unread_sms || 0)
                  : item.id === 'readers'
                    ? (attention.pending_setup_count || 0)
                    : 0
            const badgeTone = item.id === 'readers' ? 'warn' : ''
            return (
              <button
                key={item.id}
                type="button"
                className={route === item.id ? 'active' : ''}
                onClick={() => navigate(item.id)}
              >
                <span className="dt-nav-left">{item.label}</span>
                {badge > 0 && <span className={`dt-nav-badge ${badgeTone}`}>{badge}</span>}
              </button>
            )
          })}
        </nav>

        <div className="dt-sidebar-foot">
          <div className="u-theme" role="group" aria-label="主题切换">
            {['auto', 'light', 'dark'].map(m => (
              <button key={m} type="button" className={themeMode === m ? 'active' : ''} onClick={() => setThemeMode(m)}>
                {m === 'auto' ? '自动' : m === 'light' ? '浅色' : '深色'}
              </button>
            ))}
          </div>
          <button
            type="button"
            className="btn btn-ghost dt-release-btn"
            title="彻底销毁 WebView2 进程并释放内存，托盘与后台服务继续常驻"
            onClick={() => bridge?.request('/ui/release', { body: {} }).catch(() => {})}
          >
            释放界面内存（退回托盘）
          </button>
          <div className="dt-sidebar-meta">
            <span className="dt-sidebar-ver mono" title={gate.local_version || 'dev'}>
              v{formatDesktopCompactVersion(gate.local_version || 'dev')}
            </span>
            <span className="dt-sidebar-conn">{connStatus === 'connected' ? '实时已连接' : connStatus}</span>
          </div>
        </div>
      </aside>

      <main className="dt-main">
        <header className="dt-header">
          <div className="dt-header-title">
            <h1>{activeNav.label}</h1>
            <div className="dt-row" style={{ gap: 6 }}>
              <p>
                {isReadableDesktopHostLabel(gate.agent_label, gate.agent_id) || '本机桌面控制台'}
                {gate.version_skew ? ' · ⚠️ GUI 与服务版本不一致' : ''}
              </p>
              <InfoPopover
                compact
                ariaLabel="查看本机桌面节点信息"
                title="桌面控制台运行信息"
                items={[
                  { label: 'Agent ID', value: gate.agent_id || '', mono: true },
                  { label: '本地版本', value: gate.local_version || 'dev', mono: true },
                  { label: 'Core 地址', value: core.base_url || '未连接 (仅本机)' },
                  { label: '实时连接', value: core.ws_state || connStatus },
                ]}
              />
            </div>
          </div>
          <div className="dt-header-actions">
            {attention.pending_setup_count > 0 && (
              <button type="button" className="dt-pill warn dt-pill-btn" onClick={() => navigate('readers')}>
                待就绪卡 {attention.pending_setup_count}
              </button>
            )}
            {attention.unread_missed > 0 && (
              <button type="button" className="dt-pill warn dt-pill-btn" onClick={() => navigate('calls')}>
                未接来电 {attention.unread_missed}
              </button>
            )}
            {attention.unread_sms > 0 && (
              <button type="button" className="dt-pill warn dt-pill-btn" onClick={() => navigate('messages')}>
                未读短信 {attention.unread_sms}
              </button>
            )}
            <button
              type="button"
              className={`dt-pill dt-pill-btn ${core.authenticated ? 'ok' : ''}`}
              onClick={() => setLoginOpen(true)}
            >
              {core.authenticated ? `Core: ${core.username}${isCoreMember ? ' (成员)' : ''}` : '登录 Core (Local-Only)'}
            </button>
          </div>
        </header>

        {incomingCalls.length > 0 && (() => {
          const inc = incomingCalls[0]
          const incLine = resolveDesktopRecordLine(inc, state?.lines || [])
          const incReadableLine = formatDesktopReadableLineSummary(incLine, inc, inc.mode)
          const incChannelTitle = inc.source === 'local'
            ? '本机 VoWiFi'
            : (inc.mode === 'hosted'
              ? (isDesktopPhoneLinkLine(incLine) || isDesktopPhoneLinkLine(inc) ? '手机蜂窝' : '远端托管')
              : formatDesktopTransportLabel({ source: inc.source, mode: inc.mode }, incLine))
          return (
            <div className="dt-incoming-bar" role="alert">
              <div className="dt-incoming-info">
                <div className="dt-row" style={{ gap: 6 }}>
                  <strong>
                    来电响铃（{incChannelTitle}）· {inc.caller || '未知号码'}
                  </strong>
                  <InfoPopover
                    compact
                    ariaLabel="查看来电技术详情"
                    title="来电技术详情"
                    items={[
                      { label: '来电 Call ID', value: inc.call_id || '', mono: true },
                      ...buildDesktopLineTechDetails(incLine, inc),
                    ]}
                  />
                </div>
                <span style={{ fontSize: 12, opacity: 0.92 }}>
                  本方：{incReadableLine}
                  {inc.can_answer === false ? ' · 仅来电提醒' : ''}
                  {inc.blocked ? ` · ${inc.blocked}` : ''}
                  {incomingCalls.length > 1 ? `（另有 ${incomingCalls.length - 1} 路来电）` : ''}
                </span>
              </div>
              <div className="dt-incoming-actions">
                <button
                  type="button"
                  className="btn btn-primary"
                  disabled={incomingCalls[0].can_answer === false || ((incomingCalls[0].mode === 'cellular' || incomingCalls[0].mode === 'hosted') && incomingCalls[0].actionable === false)}
                  title={incomingCalls[0].can_answer === false ? t('Answering incoming calls is not granted for this line.') : ''}
                  onClick={() => bridge.request('/calls/answer', { body: incomingCalls[0] }).then(() => navigate('calls')).catch(e => notify(formatDesktopPolicyError(e, t), 'error'))}
                >
                  接听
                </button>
                <button
                  type="button"
                  className="btn btn-danger"
                  disabled={incomingCalls[0].can_reject === false}
                  title={incomingCalls[0].can_reject === false ? t('Declining incoming calls is not granted for this line.') : ''}
                  onClick={() => bridge.request('/calls/reject', { body: incomingCalls[0] }).catch(e => notify(formatDesktopPolicyError(e, t), 'error'))}
                >
                  拒接
                </button>
              </div>
            </div>
          )
        })()}

        {core.session_expired && (
          <div style={{ padding: '8px 22px', background: '#dc262618', borderBottom: '1px solid #dc262644', display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
            <span style={{ color: '#dc2626', fontSize: 13 }}>Core 会话已过期，请重新登录。</span>
            <button type="button" className="btn btn-primary" style={{ padding: '5px 12px', fontSize: 12 }} onClick={() => setLoginOpen(true)}>重新登录</button>
          </div>
        )}

        <div className="dt-content">
          {route === 'overview' && (
            <DesktopOverview state={state} onNavigate={navigate} onOpenLogin={() => setLoginOpen(true)} bridge={bridge} notify={notify} />
          )}
          {route === 'calls' && (
            <DesktopCalls state={state} bridge={bridge} notify={notify} onBusyChange={setChildBusy} />
          )}
          {route === 'messages' && (
            <DesktopMessages state={state} bridge={bridge} notify={notify} onBusyChange={setChildBusy} />
          )}
          {route === 'readers' && (
            <DesktopReaders
              state={state}
              bridge={bridge}
              notify={notify}
              onNavigate={navigate}
              onOpenLogin={() => setLoginOpen(true)}
              onNavigateProxyPool={() => navigate('proxypool')}
            />
          )}
          {route === 'proxypool' && (
            <DesktopProxyPool
              state={state}
              bridge={bridge}
              notify={notify}
              onNavigate={navigate}
              onBusyChange={setChildBusy}
            />
          )}
          {route === 'esim' && (
            <DesktopEsim state={state} bridge={bridge} notify={notify} onBusyChange={setChildBusy} />
          )}
          {route === 'fleet' && (
            <DesktopFleet state={state} bridge={bridge} notify={notify} />
          )}
          {route === 'system' && (
            <DesktopSystem state={state} bridge={bridge} notify={notify} onOpenLogin={() => setLoginOpen(true)} />
          )}
        </div>
      </main>

      {toast && (
        <div className="u-toast" role="status" style={{ background: toast.tone === 'error' ? '#991b1b' : '#172554' }}>
          {toast.message}
        </div>
      )}
    </div>
  )
}
