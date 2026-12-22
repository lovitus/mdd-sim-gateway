import React, { useMemo, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'
import { dialogs } from '../../dialogs.js'

function LocalReaderCard({ reader, proxyOptions, presetDefaultIMEI, bridge, notify, onNavigateProxyPool }) {
  const isLocal = String(reader.sharing_mode || '').toLowerCase() === 'local'
  const cardID = reader.effective_card_id || ''

  const [proxyDraft, setProxyDraft] = useState(reader.bound_proxy_id || 'direct')
  const [imeiDraft, setImeiDraft] = useState(reader.bound_imei || reader.effective_imei || presetDefaultIMEI || '')
  const [pinDraft, setPinDraft] = useState('')
  const [busy, setBusy] = useState(false)
  const [dirtyCard, setDirtyCard] = useState('')

  // Sync defaults cleanly when switching cards without clobbering active typing
  if (cardID && dirtyCard !== cardID) {
    setDirtyCard(cardID)
    setProxyDraft(reader.bound_proxy_id || 'direct')
    setImeiDraft(reader.bound_imei || reader.effective_imei || presetDefaultIMEI || '')
  }

  async function switchMode(mode) {
    if (mode === (isLocal ? 'local' : 'shared')) return
    setBusy(true)
    try {
      await bridge.request('/readers/mode', { body: { reader_name: reader.reader_name, mode } })
      notify?.(mode === 'local' ? `读卡器已切换为本机独占，正在读取 SIM 卡信息…` : `读卡器已切回共享给 Core`)
    } catch (err) {
      notify?.(err.message || '切换读卡器模式失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function saveInlineBinding(applyReconnect) {
    if (!cardID) {
      notify?.('未识别到 SIM ICCID，请先点击“读取 SIM 身份”', 'error')
      return
    }
    const cleanIMEI = imeiDraft.trim()
    setBusy(true)
    try {
      await bridge.request('/proxypool/binding', {
        body: {
          card_id: cardID,
          imei: cleanIMEI === presetDefaultIMEI ? '' : cleanIMEI,
          proxy_id: proxyDraft || 'direct',
          apply_reader: applyReconnect && reader.vowifi_state && reader.vowifi_state !== 'stopped' ? reader.reader_name : '',
        },
      })
      notify?.(applyReconnect ? '已保存 ICCID 代理出口与 15 位 IMEI 并触发应用' : '已保存 ICCID 代理出口与 15 位 IMEI')
    } catch (err) {
      notify?.(err.message || '保存绑定失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function generateIMEI() {
    try {
      const res = await bridge.request('/proxypool/generate-imei', { body: {} })
      if (res?.imei) setImeiDraft(res.imei)
    } catch (err) {
      notify?.(err.message, 'error')
    }
  }

  async function unlockPIN() {
    if (!pinDraft.trim()) return
    const ok = await dialogs.confirm('确认向本机 SIM 卡提交 PIN 验证？连续输错可能锁卡，请确保 PIN 正确。')
    if (!ok) return
    setBusy(true)
    try {
      await bridge.request('/readers/sim-pin', { body: { reader_name: reader.reader_name, pin: pinDraft.trim() } })
      setPinDraft('')
      notify?.('SIM PIN 验证成功')
    } catch (err) {
      notify?.(err.message || 'SIM PIN 验证失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="dt-reader-card">
      <div className="dt-row-between">
        <div>
          <div className="dt-row" style={{ gap: 8 }}>
            <strong style={{ fontSize: 15.5 }}>{reader.reader_name}</strong>
            <span className={`dt-pill ${reader.card_present ? 'ok' : ''}`}>
              {reader.card_present ? '已插卡' : '未插卡'}
            </span>
            {isLocal && reader.vowifi_state && (
              <span className={`dt-pill ${reader.vowifi_state === 'registered' ? 'ok' : reader.vowifi_state === 'permanent_failed' ? 'err' : 'warn'}`}>
                本机 VoWiFi: {reader.vowifi_state}
              </span>
            )}
          </div>
          <div style={{ fontSize: 12, color: 'var(--text-dim)', marginTop: 4 }}>
            {cardID ? (
              <>
                ICCID <span className="mono">{cardID}</span>
                {reader.observed_msisdn ? ` · 号码 ${reader.observed_msisdn}` : ''}
                {reader.observed_spn ? ` · ${reader.observed_spn}` : ''}
                {reader.observed_imsi ? ` · IMSI ${formatMiddleEllipsis(reader.observed_imsi, 5, 4)}` : ''}
              </>
            ) : (
              reader.card_present ? 'SIM 已就绪，切换至本机独占或点击读取即可显示完整 ICCID / 号码' : '当前槽位未检测到 SIM 卡'
            )}
          </div>
        </div>

        <div className="dt-segmented" role="group" aria-label="读卡器模式切换">
          <button type="button" className={!isLocal ? 'active' : ''} disabled={busy} onClick={() => switchMode('shared')}>
            共享给 Core
          </button>
          <button type="button" className={isLocal ? 'active' : ''} disabled={busy} onClick={() => switchMode('local')}>
            本机独占 (Local)
          </button>
        </div>
      </div>

      {isLocal && (
        <div className="dt-local-config-box">
          <div className="dt-row-between">
            <strong style={{ fontSize: 13.5 }}>本机独占 VoWiFi 出口与注册 IMEI（按 ICCID 独立绑定）</strong>
            <div className="dt-row" style={{ gap: 6 }}>
              <button
                type="button"
                className="btn btn-ghost"
                style={{ padding: '4px 9px', fontSize: 12 }}
                disabled={busy}
                onClick={async () => {
                  setBusy(true)
                  try {
                    await bridge.request('/readers/sim-identity', { body: { reader_name: reader.reader_name } })
                    notify?.('已刷新本机 SIM 身份')
                  } catch (err) {
                    notify?.(err.message, 'error')
                  } finally {
                    setBusy(false)
                  }
                }}
              >
                读取 SIM 身份
              </button>
              <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} onClick={onNavigateProxyPool}>
                管理代理池 / 订阅
              </button>
            </div>
          </div>

          {reader.observed_pin_state === 'pin_required' && (
            <div className="dt-row">
              <input
                type="password"
                style={{ maxWidth: 200 }}
                value={pinDraft}
                onChange={e => setPinDraft(e.target.value)}
                placeholder="输入 4-8 位 SIM PIN"
              />
              <button type="button" className="btn btn-primary" disabled={busy || !pinDraft.trim()} onClick={unlockPIN}>
                解锁 SIM PIN
              </button>
            </div>
          )}

          <div className="dt-form-row">
            <div>
              <label>ICCID 绑定代理出口（直连或从代理池选择）</label>
              <RichSelect
                compact
                options={proxyOptions}
                value={proxyDraft}
                onChange={setProxyDraft}
                placeholder="直连（本机网络 / 本机 VPN）"
              />
            </div>
            <div>
              <label>
                15 位注册 IMEI（{reader.using_default_imei ? `当前使用默认预置 ${presetDefaultIMEI}` : '已自定义'}）
              </label>
              <div className="dt-row" style={{ gap: 6 }}>
                <input
                  className="mono"
                  style={{ flex: 1 }}
                  value={imeiDraft}
                  onChange={e => setImeiDraft(e.target.value)}
                  placeholder={presetDefaultIMEI}
                />
                <button type="button" className="btn btn-ghost" style={{ padding: '6px 9px', fontSize: 12 }} onClick={generateIMEI}>
                  随机 IMEI
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  style={{ padding: '6px 9px', fontSize: 12 }}
                  onClick={() => setImeiDraft(presetDefaultIMEI || '')}
                >
                  默认预置
                </button>
              </div>
            </div>
          </div>

          <div className="dt-row-between">
            <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>
              当前生效：{reader.effective_proxy_label || '直连'} · IMEI <span className="mono">{reader.effective_imei || presetDefaultIMEI}</span>
              {reader.vowifi_detail ? ` · ${reader.vowifi_detail}` : ''}
            </div>
            <div className="dt-row" style={{ gap: 6 }}>
              <button type="button" className="btn btn-primary" disabled={busy || !cardID} onClick={() => saveInlineBinding(true)}>
                保存并应用
              </button>
              {(!reader.vowifi_state || reader.vowifi_state === 'stopped') ? (
                <button
                  type="button"
                  className="btn btn-ghost"
                  disabled={busy || !reader.card_present}
                  onClick={() => bridge.request('/readers/vowifi/start', { body: { reader_name: reader.reader_name } }).catch(e => notify?.(e.message, 'error'))}
                >
                  启动本机 VoWiFi
                </button>
              ) : (
                <>
                  <button
                    type="button"
                    className="btn btn-ghost"
                    disabled={busy}
                    onClick={() => bridge.request('/readers/vowifi/reconnect', { body: { reader_name: reader.reader_name } }).catch(e => notify?.(e.message, 'error'))}
                  >
                    立即重连
                  </button>
                  <button
                    type="button"
                    className="btn btn-danger-outline"
                    disabled={busy}
                    onClick={() => bridge.request('/readers/vowifi/stop', { body: { reader_name: reader.reader_name } }).catch(e => notify?.(e.message, 'error'))}
                  >
                    停止 VoWiFi
                  </button>
                </>
              )}
            </div>
          </div>

          {(reader.vowifi_associated_uris || []).length > 0 && (
            <div className="u-note mono">已注册 SIP URI：{reader.vowifi_associated_uris.join(' , ')}</div>
          )}
        </div>
      )}
    </div>
  )
}

export default function DesktopReaders({ state, bridge, notify, onNavigateProxyPool }) {
  const hw = state?.local_hardware || {}
  const readers = hw.readers || []
  const pool = state?.proxy_pool?.config || {}
  const presetDefaultIMEI = state?.proxy_pool?.preset_default_imei || '358240056438096'
  const overrides = hw.vowifi_overrides || {}

  const [rescanning, setRescanning] = useState(false)
  const [ovOpen, setOvOpen] = useState(false)
  const [ovCardID, setOvCardID] = useState('')
  const [ovEPDG, setOvEPDG] = useState('')
  const [ovAPN, setOvAPN] = useState('')
  const [ovPDN, setOvPDN] = useState('')

  const proxyOptions = useMemo(
    () => [
      { value: 'direct', title: '直连（本机网络 / 本机 VPN）', status: '默认' },
      ...(pool.profiles || []).map(p => ({
        value: p.id,
        title: p.name || p.id,
        secondary: p.type === 'socks5' ? `${p.server}:${p.port}` : (p.subscription_id ? '订阅节点' : '自定义节点'),
        badges: [p.type.toUpperCase()],
      })),
    ],
    [pool.profiles],
  )

  async function handleRescan() {
    setRescanning(true)
    try {
      await bridge.request('/readers/rescan', { body: {} })
      notify?.('已完成本机 PC/SC 读卡器重新扫描')
    } catch (err) {
      notify?.(err.message || '重新扫描失败', 'error')
    } finally {
      setRescanning(false)
    }
  }

  async function toggleAutoRegister(checked) {
    try {
      await bridge.request('/readers/vowifi/overrides', {
        body: {
          card_iccid: '',
          overrides: overrides.default_overrides || {},
          auto_register: checked,
        },
      })
      notify?.(checked ? '已开启本地独占卡自动启动 VoWiFi 注册' : '已关闭本地独占卡自动注册')
    } catch (err) {
      notify?.(err.message, 'error')
    }
  }

  async function saveOverrides(ev) {
    ev.preventDefault()
    try {
      await bridge.request('/readers/vowifi/overrides', {
        body: {
          card_iccid: ovCardID.trim(),
          overrides: {
            epdg_fqdn: ovEPDG.trim(),
            ims_apn: ovAPN.trim(),
            pdn_family: ovPDN.trim(),
          },
        },
      })
      setOvOpen(false)
      notify?.('已保存本机 VoWiFi 运营商覆盖参数')
    } catch (err) {
      notify?.(err.message, 'error')
    }
  }

  return (
    <div className="dt-page">
      <div className="dt-section">
        <div className="dt-row-between">
          <div>
            <h2>本机读卡器与本地模式</h2>
            <p className="dt-section-sub">
              切至“本机独占 (Local)”后自动读取 SIM 卡 ICCID/号码，并可直接在卡槽卡片上配置该 ICCID 的代理出口与 15 位注册 IMEI。
            </p>
          </div>
          <div className="dt-row">
            <label style={{ display: 'flex', alignItems: 'center', gap: 6, margin: 0, cursor: 'pointer', color: 'var(--text-soft)' }}>
              <input
                type="checkbox"
                checked={Boolean(overrides.auto_register_on_local)}
                onChange={e => toggleAutoRegister(e.target.checked)}
              />
              独占模式自动启动 VoWiFi
            </label>
            <button type="button" className="btn btn-ghost" onClick={() => setOvOpen(v => !v)}>
              运营商高级覆盖
            </button>
            <button type="button" className="btn btn-primary" disabled={rescanning} onClick={handleRescan}>
              {rescanning ? '扫描中…' : '重新扫描读卡器'}
            </button>
          </div>
        </div>

        {ovOpen && (
          <form className="dt-local-config-box" style={{ marginTop: 12 }} onSubmit={saveOverrides}>
            <strong style={{ fontSize: 13 }}>本地 VoWiFi 运营商参数覆盖（留空则使用默认自动探测）</strong>
            <div className="dt-form-row">
              <div>
                <label>目标 ICCID（留空为全局默认）</label>
                <input className="mono" value={ovCardID} onChange={e => setOvCardID(e.target.value)} placeholder="留空表示全局默认" />
              </div>
              <div>
                <label>ePDG FQDN</label>
                <input value={ovEPDG} onChange={e => setOvEPDG(e.target.value)} placeholder="epdg.epc.mnc...pub.3gppnetwork.org" />
              </div>
              <div>
                <label>IMS APN</label>
                <input value={ovAPN} onChange={e => setOvAPN(e.target.value)} placeholder="ims" />
              </div>
              <div>
                <label>PDN 地址族</label>
                <select value={ovPDN} onChange={e => setOvPDN(e.target.value)}>
                  <option value="">默认 (auto)</option>
                  <option value="ipv4v6">IPv4 + IPv6</option>
                  <option value="ipv4">仅 IPv4</option>
                  <option value="ipv6">仅 IPv6</option>
                </select>
              </div>
            </div>
            <div className="dt-row">
              <button type="submit" className="btn btn-primary">保存覆盖</button>
              <button type="button" className="btn btn-ghost" onClick={() => setOvOpen(false)}>收起</button>
            </div>
          </form>
        )}
      </div>

      {hw.status_error && <div className="dt-pill err" style={{ borderRadius: 10 }}>{hw.status_error}</div>}

      {readers.length === 0 ? (
        <div className="u-empty">
          <h3>未检测到本机智能卡读卡器</h3>
          <p>请确认 USB 读卡器已插入并安装系统驱动，然后点击右上角“重新扫描读卡器”。</p>
        </div>
      ) : (
        <div className="dt-stack">
          {readers.map(r => (
            <LocalReaderCard
              key={r.reader_name}
              reader={r}
              proxyOptions={proxyOptions}
              presetDefaultIMEI={presetDefaultIMEI}
              bridge={bridge}
              notify={notify}
              onNavigateProxyPool={onNavigateProxyPool}
            />
          ))}
        </div>
      )}
    </div>
  )
}
