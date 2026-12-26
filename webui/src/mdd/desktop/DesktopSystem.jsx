import React, { useEffect, useMemo, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import { dialogs } from '../../dialogs.js'

const IDLE_OPTIONS = [
  { value: 0, label: '禁用自动释放（仅关闭窗口/手动释放）' },
  { value: 1, label: '最小化空闲 1 分钟后释放 WebView2' },
  { value: 3, label: '最小化空闲 3 分钟后释放 WebView2' },
  { value: 5, label: '最小化空闲 5 分钟后释放 WebView2（推荐）' },
  { value: 10, label: '最小化空闲 10 分钟后释放 WebView2' },
  { value: 15, label: '最小化空闲 15 分钟后释放 WebView2' },
  { value: 30, label: '最小化空闲 30 分钟后释放 WebView2' },
]

export default function DesktopSystem({ state, bridge, notify, onOpenLogin }) {
  const core = state?.core || {}
  const gate = state?.gate || {}
  const hw = state?.local_hardware || {}
  const rt = state?.runtime || {}
  const notifyState = state?.notify || {}
  const poolProfiles = state?.proxy_pool?.config?.profiles || []
  const svcAccess = gate.service_access || {}

  const [busy, setBusy] = useState(false)

  // Notification settings local draft
  const [nEnabled, setNEnabled] = useState(false)
  const [nSMS, setNSMS] = useState(true)
  const [nMissed, setNMissed] = useState(true)
  const [nFault, setNFault] = useState(true)
  const [tgEnabled, setTgEnabled] = useState(false)
  const [tgToken, setTgToken] = useState('')
  const [tgChat, setTgChat] = useState('')
  const [tgProxy, setTgProxy] = useState('')
  const [emEnabled, setEmEnabled] = useState(false)
  const [emHost, setEmHost] = useState('')
  const [emPort, setEmPort] = useState('587')
  const [emSec, setEmSec] = useState('auto')
  const [emUser, setEmUser] = useState('')
  const [emPass, setEmPass] = useState('')
  const [emFrom, setEmFrom] = useState('')
  const [emTo, setEmTo] = useState('')
  const [emProxy, setEmProxy] = useState('')
  const [notifyInited, setNotifyInited] = useState(false)

  // Service access delegation
  const [grantAcct, setGrantAcct] = useState('')
  const [grantConn, setGrantConn] = useState(true)
  const [grantHW, setGrantHW] = useState(true)

  useEffect(() => {
    if (notifyInited || !state?.notify) return
    setNEnabled(Boolean(notifyState.enabled))
    setNSMS(notifyState.notify_incoming_sms !== false)
    setNMissed(notifyState.notify_missed_call !== false)
    setNFault(notifyState.notify_fault_alert !== false)
    setTgEnabled(Boolean(notifyState.telegram_enabled))
    setTgChat(notifyState.telegram_chat_id || '')
    setTgProxy(notifyState.telegram_proxy_id || '')
    setEmEnabled(Boolean(notifyState.email_enabled))
    setEmHost(notifyState.email_host || '')
    setEmPort(String(notifyState.email_port || 587))
    setEmSec(notifyState.email_security || 'auto')
    setEmUser(notifyState.email_username || '')
    setEmFrom(notifyState.email_from || '')
    setEmTo(notifyState.email_to || '')
    setEmProxy(notifyState.email_proxy_id || '')
    setNotifyInited(true)
  }, [notifyInited, notifyState, state?.notify])

  const proxyOptions = useMemo(
    () => [
      { value: '', title: '直连（不经代理）' },
      ...poolProfiles.map(p => ({ value: p.id, title: p.name || p.id, badges: [p.type.toUpperCase()] })),
    ],
    [poolProfiles],
  )

  async function saveNotify(ev) {
    ev.preventDefault()
    setBusy(true)
    try {
      await bridge.request('/notify/config', {
        body: {
          enabled: nEnabled,
          notify_incoming_sms: nSMS,
          notify_missed_call: nMissed,
          notify_fault_alert: nFault,
          telegram_enabled: tgEnabled,
          telegram_bot_token: tgToken,
          telegram_chat_id: tgChat,
          telegram_proxy_id: tgProxy,
          email_enabled: emEnabled,
          email_host: emHost,
          email_port: Number(emPort) || 587,
          email_security: emSec,
          email_username: emUser,
          email_password: emPass,
          email_from: emFrom,
          email_to: emTo,
          email_proxy_id: emProxy,
        },
      })
      setTgToken('')
      setEmPass('')
      notify?.('已保存本地通知转发配置 (DPAPI)')
    } catch (err) {
      notify?.(err.message || '保存通知配置失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function testNotify(channel) {
    setBusy(true)
    try {
      const res = await bridge.request('/notify/test', { body: { channel } })
      notify?.(res.ok ? `${channel} 测试通知发送成功` : `${channel} 测试失败：${res.result?.error || res.result?.code}`, res.ok ? 'info' : 'error')
    } catch (err) {
      notify?.(err.message, 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="dt-page">
      {/* WebView2 On-Demand & Auto-Release Memory Console */}
      <div className="dt-section dt-stack">
        <div className="dt-section-head">
          <div>
            <h2>WebView2 按需加载与内存自动释放控制台</h2>
            <p className="dt-section-sub">
              关闭窗口、点击“释放界面内存”或最小化空闲超时后，将彻底销毁 WebView2 进程与本地 HTTP 桥接端口并释放 Go 堆内存，仅保留极轻量的原生托盘与后台引擎。
            </p>
          </div>
          <span className="dt-pill ok">Runtime {rt.runtime_version || 'Evergreen'}</span>
        </div>

        <div className="dt-grid-4">
          <div className="u-metric">
            <span>WebView2 加载 / 释放</span>
            <strong>{rt.webview2_load_count || 0} / {rt.webview2_release_count || 0}</strong>
          </div>
          <div className="u-metric">
            <span>活跃 SSE 界面订阅</span>
            <strong>{rt.active_ui_subscribers ?? 0}</strong>
          </div>
          <div className="u-metric">
            <span>Go 堆内存 / 协程</span>
            <strong>{(rt.go_heap_mb || 0).toFixed(1)} MB</strong>
            <small style={{ color: 'var(--text-dim)', fontSize: 12 }}>Goroutines: {rt.goroutine_count || 0}</small>
          </div>
          <div className="u-metric">
            <span>上次释放原因</span>
            <strong style={{ fontSize: 16 }}>{rt.last_release_reason || '尚未释放'}</strong>
          </div>
        </div>

        <div className="dt-form-row" style={{ alignItems: 'end' }}>
          <div>
            <label>最小化空闲自动释放策略</label>
            <select
              value={rt.auto_release_idle_minutes ?? 5}
              onChange={e => bridge.reportUiState({ autoReleaseIdleMinutes: Number(e.target.value) })}
            >
              {IDLE_OPTIONS.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
            </select>
          </div>
          <div className="dt-row">
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => bridge.request('/ui/release', { body: {} }).catch(() => {})}
            >
              立即释放界面内存（退回托盘）
            </button>
            <button
              type="button"
              className="btn btn-ghost"
              onClick={async () => {
                const ok = await dialogs.confirm('确认切换至应急原生界面 (Fyne)？当前 WebView2 窗口将关闭并启动原生窗口。')
                if (ok) bridge.request('/ui/switch-fyne', { body: {} }).catch(() => {})
              }}
            >
              切换应急原生界面 (Fyne)
            </button>
          </div>
        </div>
      </div>

      {/* Core Session & Service Access Delegation */}
      <div className="dt-grid-2">
        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <h3>Core 操作员会话</h3>
            <span className={`dt-pill ${core.authenticated ? 'ok' : ''}`}>
              {core.authenticated ? `${core.username} @ ${core.ws_state}` : '未登录'}
            </span>
          </div>
          <div style={{ fontSize: 13, color: 'var(--text-soft)' }}>
            Core 地址：<span className="mono">{core.base_url || core.default_url || '未配置'}</span>
            {core.persist_warning && <div className="u-error" style={{ marginTop: 6 }}>{core.persist_warning}</div>}
          </div>
          <div className="dt-row">
            <button type="button" className="btn btn-primary" onClick={onOpenLogin}>
              {core.authenticated ? '切换账号 / Core' : '登录 Core'}
            </button>
            {core.authenticated && (
              <>
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => bridge.request('/core/stream-pause', { body: { paused: !core.stream_paused } })}
                >
                  {core.stream_paused ? '恢复实时流' : '暂停实时流'}
                </button>
                <button
                  type="button"
                  className="btn btn-danger-outline"
                  onClick={() => bridge.request('/core/logout', { body: {} }).then(() => notify?.('已登出 Core 会话'))}
                >
                  退出登录
                </button>
              </>
            )}
            {(core.base_url || core.default_url) && (
              <button
                type="button"
                className="btn btn-ghost"
                onClick={() => bridge.request('/ui/open-external', { body: { url: core.base_url || core.default_url } })}
              >
                浏览器打开网关
              </button>
            )}
          </div>
          <div className="dt-local-config-box">
            <div className="dt-row-between">
              <label style={{ display: 'flex', alignItems: 'center', gap: 8, margin: 0, cursor: 'pointer', color: 'var(--text)', fontWeight: 600 }}>
                <input
                  type="checkbox"
                  checked={Boolean(hw.publish_local_lines)}
                  disabled={busy}
                  onChange={async e => {
                    const enabled = Boolean(e.target.checked)
                    setBusy(true)
                    try {
                      await bridge.request('/hosted/publish-local-lines', { body: { enabled } })
                      notify?.(enabled ? '已开启“共享本机电话线路”' : '已关闭“共享本机电话线路”')
                    } catch (err) {
                      notify?.(err.message || '切换共享本机电话线路失败', 'error')
                    } finally {
                      setBusy(false)
                    }
                  }}
                />
                共享本机电话线路 (Share local telephone lines)
              </label>
              <span className={`dt-pill ${hw.publish_local_lines ? (hw.can_publish_local_lines ? 'ok' : 'warn') : ''}`}>
                {hw.publish_local_lines ? (hw.can_publish_local_lines ? '已启用' : (hw.publish_blocked_reason || '待连接')) : '已关闭'}
              </span>
            </div>
            <div style={{ fontSize: 12, color: 'var(--text-dim)', marginTop: 4 }}>
              保持本机读卡器独占模式不变，仅将就绪线路作为只读托管线路 (host_only) 同步到已配对 Core 收发短信。
            </div>
          </div>
        </div>

        <div className="dt-section dt-stack">
          <div className="dt-section-head">
            <h3>普通桌面账户免提权授权</h3>
            <span className={`dt-pill ${svcAccess.granted ? 'ok' : ''}`}>{svcAccess.granted ? '已授权' : '未配置'}</span>
          </div>
          <div style={{ fontSize: 12.5, color: 'var(--text-soft)' }}>{svcAccess.status_text || '—'}</div>
          {svcAccess.installed && svcAccess.elevated ? (
            <div className="dt-stack">
              <div className="dt-row">
                <input style={{ flex: 1 }} value={grantAcct} onChange={e => setGrantAcct(e.target.value)} placeholder="Windows 用户名 (如 operator) 或 SID" />
                <button
                  type="button"
                  className="btn btn-primary"
                  disabled={busy || !grantAcct.trim()}
                  onClick={async () => {
                    setBusy(true)
                    try {
                      const res = await bridge.request('/gate/service-access/grant', {
                        body: { account: grantAcct.trim(), connection_authority: grantConn, hardware_control: grantHW },
                      })
                      notify?.(res.message || '授权已保存')
                    } catch (err) {
                      notify?.(err.message, 'error')
                    } finally {
                      setBusy(false)
                    }
                  }}
                >
                  授予权限
                </button>
                {svcAccess.granted && (
                  <button
                    type="button"
                    className="btn btn-danger-outline"
                    disabled={busy}
                    onClick={async () => {
                      const ok = await dialogs.confirm('确认撤销普通桌面用户的本机服务管道授权？')
                      if (!ok) return
                      await bridge.request('/gate/service-access/revoke', { body: {} })
                      notify?.('已撤销免提权授权')
                    }}
                  >
                    撤销
                  </button>
                )}
              </div>
              <div className="dt-row">
                <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0 }}>
                  <input type="checkbox" checked={grantConn} onChange={e => setGrantConn(e.target.checked)} /> 连接配置权限
                </label>
                <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0 }}>
                  <input type="checkbox" checked={grantHW} onChange={e => setGrantHW(e.target.checked)} /> 硬件/eSIM 控制权限
                </label>
              </div>
            </div>
          ) : (
            <div className="u-note">如需修改本机服务管道免提权授权，请以管理员身份运行一次 MDD Agent。</div>
          )}
        </div>
      </div>

      {/* Local Outbound Notifications (Telegram & SMTP) */}
      <form className="dt-section dt-stack" onSubmit={saveNotify}>
        <div className="dt-section-head">
          <div>
            <h3>本地通知转发（Telegram & 邮件 SMTP）</h3>
            <p className="dt-section-sub">本机独占卡收到短信、未接来电或故障告警时自动推送，支持绑定本地代理池节点。</p>
          </div>
          <label style={{ display: 'flex', alignItems: 'center', gap: 8, margin: 0, cursor: 'pointer', color: 'var(--text)' }}>
            <input type="checkbox" checked={nEnabled} onChange={e => setNEnabled(e.target.checked)} />
            启用本地通知推送
          </label>
        </div>

        <div className="dt-row">
          <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0 }}>
            <input type="checkbox" checked={nSMS} onChange={e => setNSMS(e.target.checked)} /> 收到短信
          </label>
          <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0 }}>
            <input type="checkbox" checked={nMissed} onChange={e => setNMissed(e.target.checked)} /> 未接来电
          </label>
          <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0 }}>
            <input type="checkbox" checked={nFault} onChange={e => setNFault(e.target.checked)} /> 故障告警
          </label>
          {core.authenticated && (
            <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0 }}>
              <input
                type="checkbox"
                checked={Boolean(notifyState.forward_remote_events)}
                onChange={e => bridge.request('/notify/remote-consent', { body: { enabled: e.target.checked } })}
              />
              本次会话同时转发远程 Core 事件
            </label>
          )}
        </div>

        <div className="dt-grid-2">
          <div className="dt-local-config-box">
            <div className="dt-row-between">
              <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0, fontWeight: 700, color: 'var(--text)' }}>
                <input type="checkbox" checked={tgEnabled} onChange={e => setTgEnabled(e.target.checked)} /> Telegram Bot
              </label>
              <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} disabled={busy} onClick={() => testNotify('telegram')}>
                测试发送
              </button>
            </div>
            <div>
              <label>Bot Token {notifyState.telegram_bot_token_set ? '（已加密保存，留空保持不变）' : ''}</label>
              <input type="password" value={tgToken} onChange={e => setTgToken(e.target.value)} placeholder={notifyState.telegram_bot_token_set ? '••••••••' : '123456:ABC-DEF...'} />
            </div>
            <div>
              <label>Chat ID</label>
              <input value={tgChat} onChange={e => setTgChat(e.target.value)} placeholder="-1001234567890" />
            </div>
            <div>
              <label>发送代理</label>
              <RichSelect compact options={proxyOptions} value={tgProxy} onChange={setTgProxy} />
            </div>
          </div>

          <div className="dt-local-config-box">
            <div className="dt-row-between">
              <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0, fontWeight: 700, color: 'var(--text)' }}>
                <input type="checkbox" checked={emEnabled} onChange={e => setEmEnabled(e.target.checked)} /> 邮件 SMTP
              </label>
              <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} disabled={busy} onClick={() => testNotify('email')}>
                测试发送
              </button>
            </div>
            <div className="dt-form-row">
              <div>
                <label>SMTP Host</label>
                <input value={emHost} onChange={e => setEmHost(e.target.value)} placeholder="smtp.example.com" />
              </div>
              <div>
                <label>端口 / TLS</label>
                <div className="dt-row" style={{ gap: 6 }}>
                  <input style={{ width: 76 }} value={emPort} onChange={e => setEmPort(e.target.value)} />
                  <select style={{ flex: 1 }} value={emSec} onChange={e => setEmSec(e.target.value)}>
                    <option value="auto">Auto</option>
                    <option value="starttls">STARTTLS</option>
                    <option value="tls">SMTPS (465)</option>
                  </select>
                </div>
              </div>
            </div>
            <div className="dt-form-row">
              <div>
                <label>用户名</label>
                <input value={emUser} onChange={e => setEmUser(e.target.value)} />
              </div>
              <div>
                <label>密码 {notifyState.email_password_set ? '（已保存，留空不变）' : ''}</label>
                <input type="password" value={emPass} onChange={e => setEmPass(e.target.value)} placeholder={notifyState.email_password_set ? '••••••••' : ''} />
              </div>
            </div>
            <div className="dt-form-row">
              <div>
                <label>发件人 From</label>
                <input value={emFrom} onChange={e => setEmFrom(e.target.value)} />
              </div>
              <div>
                <label>收件人 To</label>
                <input value={emTo} onChange={e => setEmTo(e.target.value)} />
              </div>
            </div>
            <div>
              <label>发送代理</label>
              <RichSelect compact options={proxyOptions} value={emProxy} onChange={setEmProxy} />
            </div>
          </div>
        </div>

        <div className="dt-row-between">
          <button type="submit" className="btn btn-primary" disabled={busy}>保存通知配置</button>
          <span style={{ fontSize: 12, color: 'var(--text-dim)' }}>
            最近回执：{(notifyState.receipts || []).length} 条 · 队列溢出：{notifyState.dropped_count || 0}
          </span>
        </div>
      </form>

      {/* Diagnostics & Redacted Log Export */}
      <div className="dt-section dt-stack">
        <div className="dt-row-between">
          <div>
            <h3>脱敏诊断包与运行日志</h3>
            <p className="dt-section-sub">
              本地版本：{gate.local_version || '—'} · 服务版本：{gate.service_version || '—'}
              {gate.version_skew ? '（⚠️ 版本不一致，请核对升级）' : ''}
            </p>
          </div>
          <a className="btn btn-primary" href="/api/desktop/diagnostics/export" download>
            导出脱敏诊断包 (.zip)
          </a>
        </div>
        <div className="dt-log-box mono">
          {(rt.gui_logs_tail || []).length > 0 ? rt.gui_logs_tail.join('\n') : '暂无最近脱敏日志。'}
        </div>
      </div>
    </div>
  )
}
