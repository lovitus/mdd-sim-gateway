import React, { useMemo, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import InfoPopover from '../views/InfoPopover.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'
import { dialogs } from '../../dialogs.js'
import { deriveLocalReaderGuide } from './cardLifecycle.js'

export default function DesktopProxyPool({ state, bridge, notify, onNavigate, onBusyChange }) {
  const pool = state?.proxy_pool?.config || {}
  const core = state?.core || {}
  const lines = state?.lines || []
  const profiles = pool.profiles || []
  const subscriptions = pool.subscriptions || []
  const bindings = pool.card_bindings || {}
  const presetDefaultIMEI = state?.proxy_pool?.preset_default_imei || '358240056438096'
  const readers = state?.local_hardware?.readers || []

  const [subTab, setSubTab] = useState('nodes') // 'nodes' | 'subs' | 'bindings'
  const [probeResults, setProbeResults] = useState({})
  const [busy, setBusy] = useState(false)

  // Single-node editor state
  const [showSingle, setShowSingle] = useState(false)
  const [nodeID, setNodeID] = useState('')
  const [nodeName, setNodeName] = useState('')
  const [nodeType, setNodeType] = useState('socks5')
  const [nodeServer, setNodeServer] = useState('')
  const [nodePort, setNodePort] = useState('1080')
  const [nodeUser, setNodeUser] = useState('')
  const [nodeHasUser, setNodeHasUser] = useState(false)
  const [nodeClearUser, setNodeClearUser] = useState(false)
  const [nodePass, setNodePass] = useState('')
  const [nodeHasPass, setNodeHasPass] = useState(false)
  const [nodeValue, setNodeValue] = useState('')
  const [nodeHasValue, setNodeHasValue] = useState(false)

  // Batch import state
  const [showBatch, setShowBatch] = useState(false)
  const [batchRaw, setBatchRaw] = useState('')
  const [batchAsChain, setBatchAsChain] = useState(false)
  const [batchName, setBatchName] = useState('')

  // Subscription editor state
  const [subEditID, setSubEditID] = useState('')
  const [subName, setSubName] = useState('')
  const [subURL, setSubURL] = useState('')
  const [subViaProxy, setSubViaProxy] = useState('direct')

  // Card binding quick form state
  const [bindCardID, setBindCardID] = useState('')
  const [bindProxyID, setBindProxyID] = useState('direct')
  const [bindIMEI, setBindIMEI] = useState('')

  const proxySelectOptions = useMemo(
    () => [
      { value: 'direct', title: '直连（本机网络 / 本机 VPN）', status: '默认' },
      ...profiles.map(p => ({
        value: p.id,
        title: p.name || p.id,
        secondary: p.type === 'socks5' ? `${p.server}:${p.port}` : (p.subscription_id ? '订阅节点' : 'URI / JSON'),
        badges: [p.type.toUpperCase()],
      })),
    ],
    [profiles],
  )

  const knownCardOptions = useMemo(() => {
    const map = new Map()
    for (const r of readers) {
      if (r.effective_card_id) {
        map.set(r.effective_card_id, {
          value: r.effective_card_id,
          title: r.reader_name,
          iccid: r.effective_card_id,
          phone: r.observed_msisdn || '',
          status: String(r.sharing_mode || '').toLowerCase() === 'local' ? '本机独占' : '共享',
        })
      }
    }
    for (const cid of Object.keys(bindings)) {
      if (!map.has(cid)) {
        map.set(cid, { value: cid, title: `已保存 SIM (${formatMiddleEllipsis(cid, 6, 4)})`, iccid: cid })
      }
    }
    return Array.from(map.values())
  }, [readers, bindings])

  function openNewSingle() {
    setNodeID('')
    setNodeName('')
    setNodeType('socks5')
    setNodeServer('')
    setNodePort('1080')
    setNodeUser('')
    setNodeHasUser(false)
    setNodeClearUser(false)
    setNodePass('')
    setNodeHasPass(false)
    setNodeValue('')
    setNodeHasValue(false)
    setShowBatch(false)
    setShowSingle(true)
    onBusyChange?.(true)
  }

  function openEditSingle(p) {
    setNodeID(p.id || '')
    setNodeName(p.name || '')
    setNodeType(p.type || 'node')
    setNodeServer(p.server || '')
    setNodePort(String(p.port || 1080))
    setNodeUser('')
    setNodeHasUser(Boolean(p.has_username))
    setNodeClearUser(false)
    setNodePass('')
    setNodeHasPass(Boolean(p.has_password))
    setNodeValue('')
    setNodeHasValue(Boolean(p.has_value))
    setShowBatch(false)
    setShowSingle(true)
    onBusyChange?.(true)
  }

  async function saveSingleNode(ev) {
    ev.preventDefault()
    setBusy(true)
    try {
      const payload = {
        id: nodeID,
        name: nodeName.trim(),
        type: nodeType,
      }
      if (nodeType === 'socks5') {
        payload.server = nodeServer.trim()
        payload.port = Number(nodePort) || 0
        payload.username = nodeUser.trim()
        payload.clear_username = nodeClearUser
        payload.password = nodePass
      } else {
        payload.value = nodeValue.trim()
      }
      await bridge.request('/proxypool/profile', { body: payload })
      setShowSingle(false)
      onBusyChange?.(false)
      notify?.('已保存本地代理节点')
    } catch (err) {
      notify?.(err.message || '保存节点失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleImportBatch(ev) {
    ev.preventDefault()
    if (!batchRaw.trim()) return
    setBusy(true)
    try {
      const res = await bridge.request('/proxypool/import-batch', {
        body: { raw: batchRaw, as_chain: batchAsChain, custom_name: batchName.trim() },
      })
      setShowBatch(false)
      setBatchRaw('')
      onBusyChange?.(false)
      notify?.(`批量导入完成：新增 ${res.added || 0}，更新 ${res.updated || 0}，跳过 ${res.skipped || 0}`)
    } catch (err) {
      notify?.(err.message || '批量导入失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleProbeSingle(p) {
    setBusy(true)
    try {
      const res = await bridge.request('/proxypool/probe', { body: { id: p.id, check_exit: true } })
      setProbeResults(prev => ({ ...prev, [p.id]: res.result }))
      notify?.(res.result?.udp_ok ? `${p.name} UDP 连通 (${res.result.rtt_ms}ms)` : `${p.name} 测试失败：${res.result?.error || 'UDP 不可达'}`, res.result?.udp_ok ? 'info' : 'error')
    } catch (err) {
      notify?.(err.message, 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleProbeAll() {
    if (!profiles.length) return
    setBusy(true)
    try {
      const res = await bridge.request('/proxypool/probe-all', { body: { check_exit: true } })
      setProbeResults(res.results || {})
      const vals = Object.values(res.results || {})
      const okCnt = vals.filter(v => v?.udp_ok).length
      notify?.(`全量测速完成：${okCnt} / ${vals.length} 个节点支持 VoWiFi UDP`)
    } catch (err) {
      notify?.(err.message || '全量测速失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleDeleteProfile(p) {
    const ok = await dialogs.confirm(`确认删除本地代理节点 "${p.name}"？已被 ICCID 绑定的节点将自动拒绝删除。`)
    if (!ok) return
    setBusy(true)
    try {
      await bridge.request('/proxypool/profile', { method: 'DELETE', body: { id: p.id } })
      notify?.(`已删除代理节点 ${p.name}`)
    } catch (err) {
      notify?.(err.message || '删除节点失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleSyncSubscription(ev) {
    ev.preventDefault()
    if (!subURL.trim()) return
    setBusy(true)
    try {
      const res = await bridge.request('/proxypool/subscription', {
        body: {
          id: subEditID,
          name: subName.trim(),
          url: subURL.trim(),
          dial_via_proxy_id: subViaProxy === 'direct' ? '' : subViaProxy,
        },
      })
      setSubEditID('')
      setSubName('')
      setSubURL('')
      notify?.(`订阅同步成功：导入 ${res.subscription?.node_count || 0} 个节点（跳过不支持协议 ${res.skipped || 0} 个）`)
    } catch (err) {
      notify?.(err.message || '订阅拉取失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleResyncExistingSub(sub) {
    setBusy(true)
    try {
      const res = await bridge.request('/proxypool/subscription', {
        body: {
          id: sub.id,
          name: sub.name,
          url: '',
          dial_via_proxy_id: subViaProxy === 'direct' ? '' : subViaProxy,
        },
      })
      notify?.(`订阅 "${sub.name}" 已更新（${res.subscription?.node_count || 0} 节点，跳过 ${res.skipped || 0}）`)
    } catch (err) {
      notify?.(err.message || '刷新订阅失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleDeleteSubscription(sub) {
    const ok = await dialogs.confirm(`确认删除订阅 "${sub.name}"？未绑定的订阅节点将被移除，已被 ICCID 绑定的节点将自动保留以防断网。`)
    if (!ok) return
    setBusy(true)
    try {
      const res = await bridge.request('/proxypool/subscription', { method: 'DELETE', body: { id: sub.id } })
      notify?.(`已删除订阅：移除 ${res.removed_nodes || 0} 个节点，保留已绑定 ${res.kept_bound || 0} 个节点`)
    } catch (err) {
      notify?.(err.message, 'error')
    } finally {
      setBusy(false)
    }
  }

  function findAttachedReader(cid) {
    const clean = String(cid || '').trim()
    if (!clean) return null
    return readers.find(r => r.card_present && String(r.effective_card_id || '').trim() === clean) || null
  }

  const matchedBindReader = findAttachedReader(bindCardID)
  const matchedBindIsLocal = Boolean(matchedBindReader && String(matchedBindReader.sharing_mode || '').toLowerCase() === 'local')
  const matchedBindStopped = Boolean(matchedBindIsLocal && (!matchedBindReader.vowifi_state || matchedBindReader.vowifi_state === 'stopped'))
  const matchedBindGuide = matchedBindReader ? deriveLocalReaderGuide(matchedBindReader, pool, core, lines) : null

  async function saveBinding({ applyAction }) {
    const cid = bindCardID.trim()
    if (!cid) {
      notify?.('请选择或输入完整的 SIM ICCID', 'error')
      return
    }
    setBusy(true)
    try {
      const targetReader = applyAction && matchedBindIsLocal ? matchedBindReader.reader_name : ''
      const res = await bridge.request('/proxypool/binding', {
        body: {
          card_id: cid,
          proxy_id: bindProxyID || 'direct',
          imei: bindIMEI.trim() === presetDefaultIMEI ? '' : bindIMEI.trim(),
          apply_reader: targetReader,
          start_if_stopped: Boolean(applyAction && matchedBindIsLocal && matchedBindStopped),
          skip_apply: !applyAction,
        },
      })
      if (res?.apply_warning) {
        notify?.(`绑定已保存，但未能立即应用 VoWiFi：${res.apply_warning}`, 'error')
      } else if (applyAction && matchedBindIsLocal) {
        notify?.(matchedBindStopped
          ? `已保存 ICCID ${formatMiddleEllipsis(cid, 6, 4)} 绑定，正在启动本机 VoWiFi…`
          : `已保存 ICCID ${formatMiddleEllipsis(cid, 6, 4)} 绑定并触发本机 VoWiFi 重连`)
      } else if (res?.applied) {
        notify?.(`已保存 ICCID ${formatMiddleEllipsis(cid, 6, 4)} 绑定并应用至本机 VoWiFi`)
      } else {
        notify?.(`已保存 ICCID ${formatMiddleEllipsis(cid, 6, 4)} 的本地代理与 15 位 IMEI`)
      }
    } catch (err) {
      notify?.(err.message || '保存绑定失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function handleSaveBinding(ev) {
    ev.preventDefault()
    await saveBinding({ applyAction: matchedBindIsLocal })
  }

  async function triggerReaderVoWiFi(reader) {
    if (!reader) return
    const isStopped = !reader.vowifi_state || reader.vowifi_state === 'stopped'
    setBusy(true)
    try {
      await bridge.request(isStopped ? '/readers/vowifi/start' : '/readers/vowifi/reconnect', {
        body: { reader_name: reader.reader_name },
      })
      notify?.(isStopped ? `正在为 ${reader.reader_name} 启动本机 VoWiFi…` : `已触发 ${reader.reader_name} 立即重连 VoWiFi`)
    } catch (err) {
      notify?.(err.message || '触发 VoWiFi 失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="dt-page">
      <div className="dt-section">
        <div className="dt-row-between">
          <div>
            <h2>本地代理池与订阅管理</h2>
            <p className="dt-section-sub">
              本机 DPAPI 加密持久化，支持单节点（SOCKS5/SS/Trojan/VLESS/VMess/链式）、多行 URI/Base64/Clash YAML 批量导入、订阅拉取及并发 UDP 出口测速。
            </p>
          </div>
          <div className="dt-segmented">
            <button type="button" className={subTab === 'nodes' ? 'active' : ''} onClick={() => setSubTab('nodes')}>
              代理节点 ({profiles.length})
            </button>
            <button type="button" className={subTab === 'subs' ? 'active' : ''} onClick={() => setSubTab('subs')}>
              订阅源 ({subscriptions.length})
            </button>
            <button type="button" className={subTab === 'bindings' ? 'active' : ''} onClick={() => setSubTab('bindings')}>
              ICCID 绑定 ({Object.keys(bindings).length})
            </button>
          </div>
        </div>
        {state?.proxy_pool?.health_error && (
          <div className="dt-pill err" style={{ marginTop: 10, borderRadius: 10 }}>{state.proxy_pool.health_error}</div>
        )}
      </div>

      {subTab === 'nodes' && (
        <div className="dt-section dt-stack">
          <div className="dt-row-between">
            <div className="dt-row">
              <button type="button" className="btn btn-primary" onClick={openNewSingle}>+ 添加单节点</button>
              <button
                type="button"
                className="btn btn-ghost"
                onClick={() => {
                  setShowSingle(false)
                  setShowBatch(v => !v)
                  onBusyChange?.(true)
                }}
              >
                批量导入 (URI / Base64 / Clash YAML)
              </button>
            </div>
            <button type="button" className="btn btn-ghost" disabled={busy || profiles.length === 0} onClick={handleProbeAll}>
              {busy ? '测速中…' : '一键全量测速 (UDP + 出口 IP)'}
            </button>
          </div>

          {showSingle && (
            <form className="dt-local-config-box" onSubmit={saveSingleNode}>
              <div className="dt-row-between">
                <strong>{nodeID ? '编辑代理节点' : '添加本地代理节点'}</strong>
                <div className="dt-segmented">
                  <button type="button" className={nodeType === 'socks5' ? 'active' : ''} onClick={() => setNodeType('socks5')}>SOCKS5 表单</button>
                  <button type="button" className={nodeType === 'node' ? 'active' : ''} onClick={() => setNodeType('node')}>URI / sing-box JSON / 链式</button>
                </div>
              </div>
              <div className="dt-form-row">
                <div>
                  <label>节点名称</label>
                  <input value={nodeName} onChange={e => setNodeName(e.target.value)} placeholder="例如 UK-London-UDP" required />
                </div>
                {nodeType === 'socks5' && (
                  <div className="dt-form-row">
                    <div>
                      <label>服务器地址</label>
                      <input value={nodeServer} onChange={e => setNodeServer(e.target.value)} placeholder="1.2.3.4 或 host" required />
                    </div>
                    <div>
                      <label>端口</label>
                      <input value={nodePort} onChange={e => setNodePort(e.target.value)} placeholder="1080" required />
                    </div>
                  </div>
                )}
              </div>
              {nodeType === 'socks5' ? (
                <div className="dt-form-row">
                  <div>
                    <label>用户名（{nodeHasUser && !nodeClearUser ? '已加密保存，留空保持不变' : '可选'}）</label>
                    <input
                      value={nodeUser}
                      onChange={e => { setNodeUser(e.target.value); if (e.target.value) setNodeClearUser(false) }}
                      placeholder={nodeHasUser && !nodeClearUser ? '已加密保存，留空保持不变' : ''}
                    />
                    {nodeHasUser && (
                      <label style={{ display: 'flex', alignItems: 'center', gap: 6, marginTop: 6, fontSize: 12, color: 'var(--text-dim)', cursor: 'pointer' }}>
                        <input
                          type="checkbox"
                          checked={nodeClearUser}
                          onChange={e => { setNodeClearUser(e.target.checked); if (e.target.checked) setNodeUser('') }}
                        />
                        清除已存用户名
                      </label>
                    )}
                  </div>
                  <div>
                    <label>密码（{nodeHasPass ? '已加密保存，留空保持不变' : '可选'}）</label>
                    <input type="password" value={nodePass} onChange={e => setNodePass(e.target.value)} placeholder={nodeHasPass ? '••••••••' : ''} />
                  </div>
                </div>
              ) : (
                <div>
                  <label>
                    节点 URI（ss:// / trojan:// / vless:// / vmess:// / socks5://，多行则构成链式 1..4 跳）或 sing-box Outbound JSON
                    {nodeHasValue ? '（现有节点凭据已加密保存，留空仅修改名称，填写则覆盖）' : ''}
                  </label>
                  <textarea
                    rows={4}
                    className="mono"
                    value={nodeValue}
                    onChange={e => setNodeValue(e.target.value)}
                    placeholder={nodeHasValue ? '留空保持原有加密节点配置不变，或粘贴新 URI/JSON 覆盖…' : 'ss://... 或 trojan://... 或 { "type": "shadowsocks", ... }'}
                    required={!nodeHasValue}
                  />
                </div>
              )}
              <div className="dt-row">
                <button type="submit" className="btn btn-primary" disabled={busy}>保存节点</button>
                <button type="button" className="btn btn-ghost" onClick={() => { setShowSingle(false); onBusyChange?.(false) }}>取消</button>
              </div>
            </form>
          )}

          {showBatch && (
            <form className="dt-local-config-box" onSubmit={handleImportBatch}>
              <strong>批量导入分享链接 / Base64 订阅内容 / Clash YAML</strong>
              <textarea
                rows={6}
                className="mono"
                value={batchRaw}
                onChange={e => setBatchRaw(e.target.value)}
                placeholder="粘贴多行 ss:// / trojan:// / vless:// / vmess:// / socks5:// 链接，或整段 Base64，或 Clash YAML proxies: 片段…"
                required
              />
              <div className="dt-form-row">
                <div>
                  <label>名称前缀 / 链式节点名（可选）</label>
                  <input value={batchName} onChange={e => setBatchName(e.target.value)} placeholder="例如 英国节点" />
                </div>
                <label style={{ display: 'flex', alignItems: 'center', gap: 8, marginTop: 22, cursor: 'pointer', color: 'var(--text-soft)' }}>
                  <input type="checkbox" checked={batchAsChain} onChange={e => setBatchAsChain(e.target.checked)} />
                  将多行作为一条多跳链式代理（而非拆分为独立节点）
                </label>
              </div>
              <div className="dt-row">
                <button type="submit" className="btn btn-primary" disabled={busy || !batchRaw.trim()}>立即导入</button>
                <button type="button" className="btn btn-ghost" onClick={() => { setShowBatch(false); onBusyChange?.(false) }}>取消</button>
              </div>
            </form>
          )}

          {profiles.length === 0 ? (
            <div className="u-empty">
              <h3>本地代理池为空</h3>
              <p>未配置代理时本机独占模式默认走直连（本机网络或本机系统 VPN）。您可在此添加单节点、批量导入或拉取订阅。</p>
            </div>
          ) : (
            <div className="dt-table-wrap">
              <table className="dt-table">
                <thead>
                  <tr>
                    <th>节点名称</th>
                    <th>类型 / 来源</th>
                    <th>UDP 与出口探测</th>
                    <th style={{ textAlign: 'right' }}>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {profiles.map(p => {
                    const pr = probeResults[p.id]
                    return (
                      <tr key={p.id}>
                        <td>
                          <div className="dt-row" style={{ gap: 6 }}>
                            <b>{p.name}</b>
                            <InfoPopover
                              compact
                              ariaLabel={`查看 ${p.name} 节点技术详情`}
                              title={p.name}
                              items={[
                                { label: '节点 ID', value: p.id, mono: true },
                                { label: '协议类型', value: p.type?.toUpperCase() || '' },
                                { label: '订阅 ID', value: p.subscription_id || '', mono: true },
                                { label: '摘要', value: p.redacted_summary || '', mono: true },
                              ]}
                            />
                          </div>
                        </td>
                        <td>
                          <span className="dt-pill">{p.type.toUpperCase()}</span>{' '}
                          {p.subscription_id && <span className="dt-pill">订阅</span>}
                        </td>
                        <td>
                          {pr ? (
                            pr.udp_ok ? (
                              <span className="dt-pill ok">
                                UDP {pr.rtt_ms}ms {pr.exit_country ? `· ${pr.exit_country}` : ''} {pr.exit_ip ? `(${pr.exit_ip})` : ''}
                              </span>
                            ) : (
                              <span className="dt-pill err">{pr.error || 'UDP 不可达'}</span>
                            )
                          ) : (
                            <span style={{ fontSize: 12, color: 'var(--text-mute)' }}>未测速</span>
                          )}
                        </td>
                        <td style={{ textAlign: 'right' }}>
                          <div className="dt-row" style={{ justifyContent: 'flex-end', gap: 6 }}>
                            <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} disabled={busy} onClick={() => handleProbeSingle(p)}>
                              测速
                            </button>
                            <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} onClick={() => openEditSingle(p)}>
                              编辑
                            </button>
                            <button type="button" className="btn btn-danger-outline" style={{ padding: '4px 9px', fontSize: 12 }} disabled={busy} onClick={() => handleDeleteProfile(p)}>
                              删除
                            </button>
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
      )}

      {subTab === 'subs' && (
        <div className="dt-section dt-stack">
          <form className="dt-local-config-box" onSubmit={handleSyncSubscription}>
            <strong>添加或拉取 Clash YAML / Base64 订阅源</strong>
            <div className="dt-form-row">
              <div>
                <label>订阅名称</label>
                <input value={subName} onChange={e => setSubName(e.target.value)} placeholder="例如 英国住宅机场订阅" />
              </div>
              <div>
                <label>拉取通道（可选通过已有代理节点拉取）</label>
                <RichSelect compact options={proxySelectOptions} value={subViaProxy} onChange={setSubViaProxy} />
              </div>
            </div>
            <div>
              <label>订阅 URL (http:// 或 https://)</label>
              <input value={subURL} onChange={e => setSubURL(e.target.value)} placeholder="https://example.com/sub?flag=clash" required />
            </div>
            <div className="dt-row">
              <button type="submit" className="btn btn-primary" disabled={busy || !subURL.trim()}>
                {busy ? '正在拉取并解析…' : '保存并拉取订阅'}
              </button>
            </div>
          </form>

          {subscriptions.length === 0 ? (
            <div className="u-note">暂无订阅源。添加后可一键同步更新，已绑定 ICCID 的节点 ID 会自动保留以防断线。</div>
          ) : (
            <div className="dt-table-wrap">
              <table className="dt-table">
                <thead>
                  <tr>
                    <th>订阅名称</th>
                    <th>节点数</th>
                    <th>最近同步</th>
                    <th style={{ textAlign: 'right' }}>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {subscriptions.map(s => (
                    <tr key={s.id}>
                      <td>
                        <b>{s.name || s.id}</b>
                        <div className="mono" style={{ fontSize: 11, color: 'var(--text-mute)', wordBreak: 'break-all' }}>{s.redacted_url || '（URL 已脱敏保存）'}</div>
                      </td>
                      <td><b>{s.node_count || 0}</b></td>
                      <td style={{ fontSize: 12, color: 'var(--text-dim)' }}>{s.updated_at ? new Date(s.updated_at).toLocaleString() : '—'}</td>
                      <td style={{ textAlign: 'right' }}>
                        <div className="dt-row" style={{ justifyContent: 'flex-end', gap: 6 }}>
                          <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} disabled={busy} onClick={() => handleResyncExistingSub(s)}>
                            立即同步
                          </button>
                          <button type="button" className="btn btn-danger-outline" style={{ padding: '4px 9px', fontSize: 12 }} disabled={busy} onClick={() => handleDeleteSubscription(s)}>
                            删除
                          </button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}

      {subTab === 'bindings' && (
        <div className="dt-section dt-stack">
          <form className="dt-local-config-box" onSubmit={handleSaveBinding}>
            <strong>配置 SIM (ICCID) 专属出口代理与 15 位注册 IMEI</strong>
            <div className="u-note">
              规则与 Core 保持完全一致：<b>出口代理严格绑定到 SIM ICCID</b>；每张 SIM 注册 VoWiFi 必须携带 15 位 Luhn 合法 IMEI（未自定义时自动使用默认预置 IMEI <span className="mono">{presetDefaultIMEI}</span>）。
            </div>
            <div className="dt-form-row">
              <div>
                <label>选择已识别卡槽或手动填写 ICCID</label>
                {knownCardOptions.length > 0 && (
                  <div style={{ marginBottom: 6 }}>
                    <RichSelect
                      compact
                      options={knownCardOptions}
                      value={bindCardID}
                      onChange={cid => {
                        setBindCardID(cid)
                        const existing = bindings[cid]
                        setBindProxyID(existing?.proxy_id || 'direct')
                        setBindIMEI(existing?.imei || presetDefaultIMEI)
                      }}
                      placeholder="从本机读卡器/已保存列表选择 SIM…"
                    />
                  </div>
                )}
                <input
                  className="mono"
                  value={bindCardID}
                  onChange={e => setBindCardID(e.target.value)}
                  placeholder="完整 18-22 位 ICCID"
                  required
                />
              </div>
              <div>
                <label>绑定代理出口</label>
                <RichSelect compact options={proxySelectOptions} value={bindProxyID} onChange={setBindProxyID} />
                <label style={{ marginTop: 10 }}>15 位注册 IMEI（留空恢复默认预置 {presetDefaultIMEI}）</label>
                <div className="dt-row" style={{ gap: 6 }}>
                  <input className="mono" style={{ flex: 1 }} value={bindIMEI} onChange={e => setBindIMEI(e.target.value)} placeholder={presetDefaultIMEI} />
                  <button
                    type="button"
                    className="btn btn-ghost"
                    style={{ padding: '6px 9px', fontSize: 12 }}
                    onClick={async () => {
                      const res = await bridge.request('/proxypool/generate-imei', { body: {} }).catch(() => null)
                      if (res?.imei) setBindIMEI(res.imei)
                    }}
                  >
                    随机生成
                  </button>
                </div>
              </div>
            </div>
            {matchedBindReader && matchedBindGuide && (
              <div className="dt-linked-banner">
                <div className="dt-row" style={{ gap: 8 }}>
                  <span className={`dt-pill ${matchedBindGuide.overallTone === 'ok' ? 'ok' : matchedBindGuide.overallTone === 'err' ? 'err' : 'warn'}`}>
                    {matchedBindGuide.pillLabel}
                  </span>
                  <span>
                    已关联在位读卡器 <b>{matchedBindReader.reader_name}</b>
                    {matchedBindIsLocal
                      ? '（本机独占，保存后可直接启动或重连 VoWiFi）'
                      : '（当前为共享给 Core 模式，需切换为本机独占后才使用本地代理池）'}
                  </span>
                </div>
                {onNavigate && (
                  <button type="button" className="btn btn-ghost" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => onNavigate('readers')}>
                    前往读卡器查看 5 步进度
                  </button>
                )}
              </div>
            )}

            <div className="dt-row">
              <button type="submit" className="btn btn-primary" disabled={busy}>
                {matchedBindIsLocal
                  ? (matchedBindStopped ? '保存绑定并启动 VoWiFi' : '保存绑定并重连 VoWiFi')
                  : '保存 ICCID 绑定'}
              </button>
              {matchedBindIsLocal && (
                <button
                  type="button"
                  className="btn btn-ghost"
                  disabled={busy}
                  onClick={() => saveBinding({ applyAction: false })}
                >
                  仅保存绑定
                </button>
              )}
            </div>
          </form>

          <div className="dt-table-wrap">
            <table className="dt-table">
              <thead>
                <tr>
                  <th>SIM ICCID</th>
                  <th>绑定出口</th>
                  <th>15 位注册 IMEI</th>
                  <th>在位状态 / VoWiFi</th>
                  <th style={{ textAlign: 'right' }}>操作</th>
                </tr>
              </thead>
              <tbody>
                {Object.entries(bindings).length === 0 ? (
                  <tr><td colSpan={5} style={{ color: 'var(--text-dim)' }}>暂无自定义 ICCID 绑定（所有本地独占卡将使用直连 + 默认预置 IMEI {presetDefaultIMEI}）。</td></tr>
                ) : (
                  Object.entries(bindings).map(([cid, b]) => {
                    const prof = profiles.find(p => p.id === b.proxy_id)
                    const attached = findAttachedReader(cid)
                    const attachedLocal = Boolean(attached && String(attached.sharing_mode || '').toLowerCase() === 'local')
                    const attachedGuide = attached ? deriveLocalReaderGuide(attached, pool, core, lines) : null
                    const attachedStopped = Boolean(attachedLocal && (!attached.vowifi_state || attached.vowifi_state === 'stopped'))
                    return (
                      <tr key={cid}>
                        <td>
                          <div className="dt-row" style={{ gap: 6 }}>
                            <span className="mono">{formatMiddleEllipsis(cid, 6, 4)}</span>
                            <InfoPopover
                              compact
                              ariaLabel="查看 ICCID 绑定详情"
                              title="SIM 绑定详情"
                              items={[
                                { label: '完整 ICCID', value: cid, mono: true },
                                { label: '代理 ID', value: b.proxy_id || 'direct', mono: true },
                                { label: '注册 IMEI', value: b.imei || presetDefaultIMEI, mono: true },
                              ]}
                            />
                          </div>
                        </td>
                        <td>{!b.proxy_id || b.proxy_id === 'direct' ? '直连（本机网络/VPN）' : (prof?.name || b.proxy_id)}</td>
                        <td className="mono">{b.imei || `${presetDefaultIMEI} (默认预置)`}</td>
                        <td>
                          {attached && attachedGuide ? (
                            <div className="dt-row" style={{ gap: 6 }}>
                              <span className={`dt-pill ${attachedGuide.overallTone === 'ok' ? 'ok' : attachedGuide.overallTone === 'err' ? 'err' : 'warn'}`}>
                                {attachedGuide.pillLabel}
                              </span>
                              <span style={{ fontSize: 11.5, color: 'var(--text-dim)' }}>{attached.reader_name}</span>
                            </div>
                          ) : (
                            <span style={{ fontSize: 12, color: 'var(--text-mute)' }}>未在位</span>
                          )}
                        </td>
                        <td style={{ textAlign: 'right' }}>
                          <div className="dt-row" style={{ justifyContent: 'flex-end', gap: 6 }}>
                            {attachedLocal && (
                              <button
                                type="button"
                                className="btn btn-primary"
                                style={{ padding: '4px 9px', fontSize: 12 }}
                                disabled={busy}
                                onClick={() => triggerReaderVoWiFi(attached)}
                              >
                                {attachedStopped ? '启动 VoWiFi' : '重连'}
                              </button>
                            )}
                            <button
                              type="button"
                              className="btn btn-ghost"
                              style={{ padding: '4px 9px', fontSize: 12 }}
                              onClick={() => {
                                setBindCardID(cid)
                                setBindProxyID(b.proxy_id || 'direct')
                                setBindIMEI(b.imei || presetDefaultIMEI)
                              }}
                            >
                              编辑
                            </button>
                            <button
                              type="button"
                              className="btn btn-danger-outline"
                              style={{ padding: '4px 9px', fontSize: 12 }}
                              disabled={busy}
                              onClick={async () => {
                                const ok = await dialogs.confirm(`确认移除 ICCID ${cid} 的自定义本地绑定（恢复直连与默认预置 IMEI）？`)
                                if (!ok) return
                                await bridge.request('/proxypool/binding', { method: 'DELETE', body: { card_id: cid } })
                                notify?.('已移除自定义绑定')
                              }}
                            >
                              清除绑定
                            </button>
                          </div>
                        </td>
                      </tr>
                    )
                  })
                )}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </div>
  )
}
