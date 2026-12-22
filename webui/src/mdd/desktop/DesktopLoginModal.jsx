import React, { useEffect, useState } from 'react'

export default function DesktopLoginModal({ open, onClose, core, bridge, notify }) {
  const [urlInput, setUrlInput] = useState('')
  const [tlsMode, setTlsMode] = useState('')
  const [tlsPin, setTlsPin] = useState('')
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [remember, setRemember] = useState(true)
  const [probe, setProbe] = useState(null)
  const [busy, setBusy] = useState(false)
  const [errorText, setErrorText] = useState('')
  const [pasteInput, setPasteInput] = useState('')

  useEffect(() => {
    if (!open) return
    const defUrl = core?.base_url || core?.default_url || ''
    const defMode = core?.tls_mode || core?.default_tls_mode || ''
    const defPin = core?.tls_pin || core?.default_tls_pin || ''
    const defUser = core?.username || core?.default_username || ''
    setUrlInput(defUrl)
    setTlsMode(defMode)
    setTlsPin(defPin)
    setUsername(defUser)
    setRemember(core?.remember_session ?? core?.default_remember ?? true)
    setErrorText('')
    setProbe(null)
    if (defUrl) {
      runProbe({ url: defUrl, tls_mode: defMode, tls_pin: defPin }, defUser)
    }
  }, [open])

  async function runProbe(payload, currentUser = username) {
    setBusy(true)
    setErrorText('')
    try {
      const res = await bridge.request('/core/probe', { body: payload })
      setProbe(res)
      if (res.base_url) setUrlInput(res.base_url)
      if (res.effective_tls_mode) setTlsMode(res.effective_tls_mode)
      if (res.effective_tls_pin) setTlsPin(res.effective_tls_pin)
      if (res.discovered_username && (!currentUser || currentUser === 'admin')) {
        setUsername(res.discovered_username)
      }
    } catch (err) {
      setErrorText(err.message || '探测 Core 服务器失败')
    } finally {
      setBusy(false)
    }
  }

  async function handleTrustPin(sessionOnly) {
    if (!probe?.leaf_sha256) return
    setBusy(true)
    setErrorText('')
    try {
      const res = await bridge.request('/core/trust-pin', {
        body: {
          url: probe.base_url || urlInput,
          origin: probe.origin,
          pin: probe.leaf_sha256,
          session_only: sessionOnly,
        },
      })
      setTlsMode('pin')
      setTlsPin(probe.leaf_sha256)
      setProbe(prev => (prev ? { ...prev, pin_trusted: true, pin_changed: false, effective_tls_mode: 'pin', effective_tls_pin: probe.leaf_sha256 } : prev))
      if (res?.discovered_username && (!username || username === 'admin')) {
        setUsername(res.discovered_username)
      }
      notify?.(sessionOnly ? '本次会话已信任该 TLS 证书指纹' : '已永久信任并保存 TLS 证书指纹 (DPAPI)')
    } catch (err) {
      setErrorText(err.message || '保存证书指纹失败')
    } finally {
      setBusy(false)
    }
  }

  async function handleSubmit(ev) {
    ev.preventDefault()
    if (!urlInput.trim()) {
      setErrorText('请输入 Core 服务器地址（如 https://core.example.internal:8443）')
      return
    }
    if (!username.trim() || !password) {
      setErrorText('请输入管理员用户名与密码')
      return
    }
    setBusy(true)
    setErrorText('')
    try {
      await bridge.request('/core/login', {
        body: {
          url: urlInput.trim(),
          tls_mode: tlsMode,
          tls_pin: tlsPin,
          username: username.trim(),
          password,
          remember,
        },
      })
      setPassword('')
      notify?.(`已登录 Core 操作员会话 (${username.trim()})`)
      onClose?.()
    } catch (err) {
      // Keep password intact so user can fix a typo or username without retyping everything.
      setErrorText(err.message || 'Core 登录失败')
    } finally {
      setBusy(false)
    }
  }

  if (!open) return null

  const needsPinApproval = probe?.secure && !probe.system_trusted && !probe.pin_trusted && (!tlsPin || tlsPin.toLowerCase() !== String(probe.leaf_sha256 || '').toLowerCase())

  return (
    <div className="dt-modal-backdrop" role="dialog" aria-modal="true" aria-label="登录 Core 操作员会话">
      <div className="dt-modal">
        <div className="dt-row-between">
          <div>
            <h3 style={{ margin: 0 }}>登录远程 Core 操作员会话</h3>
            <p className="dt-section-sub">支持自动探测自签 TLS 指纹 (TOFU) 并读取 Core 实际管理员用户名。</p>
          </div>
          <button type="button" className="btn btn-ghost" onClick={onClose}>关闭</button>
        </div>

        <div>
          <label>快捷导入（可选：粘贴 Core URL 或 mdd-agent-connection JSON）</label>
          <div className="dt-row">
            <input
              style={{ flex: 1 }}
              value={pasteInput}
              onChange={e => setPasteInput(e.target.value)}
              placeholder="https://core.example.internal:8443 或粘贴接入配置 JSON"
            />
            <button
              type="button"
              className="btn btn-ghost"
              disabled={busy || !pasteInput.trim()}
              onClick={() => runProbe({ input: pasteInput.trim() })}
            >
              解析并探测
            </button>
          </div>
        </div>

        <form className="dt-stack" onSubmit={handleSubmit}>
          <div>
            <label>Core 地址</label>
            <div className="dt-row">
              <input
                style={{ flex: 1 }}
                value={urlInput}
                onChange={e => setUrlInput(e.target.value)}
                placeholder="https://core-host:8443"
                required
              />
              <button
                type="button"
                className="btn btn-ghost"
                disabled={busy || !urlInput.trim()}
                onClick={() => runProbe({ url: urlInput.trim(), tls_mode: tlsMode, tls_pin: tlsPin })}
              >
                探测证书与账号
              </button>
            </div>
          </div>

          {probe?.secure && (
            <div className="dt-local-config-box">
              <div className="dt-row-between">
                <strong>TLS 证书指纹校验</strong>
                {probe.pin_trusted || probe.system_trusted ? (
                  <span className="dt-pill ok">{probe.system_trusted ? '系统 CA 已信任' : '固定指纹已匹配'}</span>
                ) : (
                  <span className="dt-pill warn">{probe.pin_changed ? '证书指纹已变更！请核对' : '待确认自签证书指纹'}</span>
                )}
              </div>
              <div className="mono" style={{ fontSize: 12, wordBreak: 'break-all' }}>{probe.formatted_pin || probe.leaf_sha256}</div>
              <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>
                Subject: {probe.subject || '—'} · Issuer: {probe.issuer || '—'}
              </div>
              {needsPinApproval && (
                <div className="dt-row">
                  <button type="button" className="btn btn-primary" disabled={busy} onClick={() => handleTrustPin(false)}>
                    信任并永久保存 (DPAPI)
                  </button>
                  <button type="button" className="btn btn-ghost" disabled={busy} onClick={() => handleTrustPin(true)}>
                    仅本次会话信任
                  </button>
                </div>
              )}
            </div>
          )}

          <div className="dt-form-row">
            <div>
              <label>
                管理员用户名
                {probe?.discovered_username ? `（Core 已识别：${probe.discovered_username}）` : ''}
              </label>
              <input
                value={username}
                onChange={e => setUsername(e.target.value)}
                placeholder="例如 operator"
                autoComplete="username"
                required
              />
            </div>
            <div>
              <label>密码</label>
              <input
                type="password"
                value={password}
                onChange={e => setPassword(e.target.value)}
                placeholder="输入管理员密码"
                autoComplete="current-password"
                required
              />
            </div>
          </div>

          <label style={{ display: 'flex', alignItems: 'center', gap: 8, cursor: 'pointer', color: 'var(--text-soft)' }}>
            <input type="checkbox" checked={remember} onChange={e => setRemember(e.target.checked)} />
            使用当前 Windows 用户 DPAPI 加密记住登录会话
          </label>

          {errorText && <div className="dt-pill err" style={{ whiteSpace: 'normal', borderRadius: 10 }}>{errorText}</div>}

          <div className="u-modal-actions">
            <button type="button" className="btn btn-ghost" onClick={onClose}>取消</button>
            <button type="submit" className="btn btn-primary" disabled={busy || needsPinApproval}>
              {busy ? '正在登录…' : '登录 Core'}
            </button>
          </div>
        </form>
      </div>
    </div>
  )
}
