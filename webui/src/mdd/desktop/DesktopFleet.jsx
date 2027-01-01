import React, { useState } from 'react'
import InfoPopover from '../views/InfoPopover.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'
import { dialogs } from '../../dialogs.js'
import {
  buildDesktopLineTechDetails,
  compactDesktopAgentName,
  describeDesktopLineIdentity,
  desktopHostedBadge,
  isDesktopHostOnlyLine,
  isReadableDesktopHostLabel,
} from './desktopBridge.js'
import { humanizeCoreBlockedSummary } from './cardLifecycle.js'
import { LocalModemGuide } from './DesktopCardGuide.jsx'

export default function DesktopFleet({ state, bridge, notify }) {
  const coreAuth = Boolean(state?.core?.authenticated)
  const fleet = state?.fleet || {}
  const hw = state?.local_hardware || {}
  const lines = (state?.lines || []).filter(l => l.source === 'core')
  const agents = fleet.agents || []
  const modems = hw.modems || []
  const dg = hw.data_guard || {}

  const [candidates, setCandidates] = useState([])
  const [candRev, setCandRev] = useState(0)
  const [lifecycle, setLifecycle] = useState(null)
  const [busy, setBusy] = useState(false)

  async function loadLifecycle() {
    setBusy(true)
    try {
      const res = await bridge.request('/fleet/resource/lifecycle/list', { body: {} })
      setLifecycle(res.lifecycle || null)
    } catch (err) {
      notify?.(err.message || '加载资源生命周期归档失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function mutateResourceLifecycle(kind, resourceID, action) {
    if (action === 'confirm_remove') {
      const ok = await dialogs.confirm('确认将该离线资源标记为“已确认移除”并隐藏？\n所有配置、代理/IMEI 绑定与历史均完整保留，重新插入任意节点后自动恢复。')
      if (!ok) return
    }
    setBusy(true)
    try {
      await bridge.request('/fleet/resource/lifecycle', { body: { kind, resource_id: resourceID, action } })
      notify?.(action === 'confirm_remove' ? '已确认移除并隐藏（配置保留）' : '已恢复资源显示')
      if (lifecycle) await loadLifecycle()
    } catch (err) {
      notify?.(err.message || '更新资源状态失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function loadCandidates() {
    setBusy(true)
    try {
      const res = await bridge.request('/fleet/candidates/list', { body: {} })
      setCandidates(res.candidates || [])
      setCandRev(res.catalog_revision || 0)
      notify?.(`发现 ${(res.candidates || []).length} 张待纳管候选卡`)
    } catch (err) {
      notify?.(err.message || '加载候选卡失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function claimCandidate(cand) {
    const name = await dialogs.prompt('请输入新线路名称：', cand.suggested_name || cand.carrier || '')
    if (name === null) return
    setBusy(true)
    try {
      await bridge.request('/fleet/candidates/claim', {
        body: { candidate_id: cand.id, name: name.trim(), catalog_revision: candRev },
      })
      notify?.('已纳管候选线路')
      await loadCandidates()
    } catch (err) {
      notify?.(err.message || '纳管失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function renameLine(line) {
    if (isDesktopHostOnlyLine(line)) {
      notify?.('该线路为宿主机独占托管线路 (host_only)，仅允许在宿主机修改', 'error')
      return
    }
    const next = await dialogs.prompt(`修改线路 "${line.name}" 的显示名称：`, line.name)
    if (next === null || !next.trim()) return
    try {
      await bridge.request('/fleet/line/update', { body: { line_id: line.line_id, name: next.trim() } })
      notify?.('已更新线路名称')
    } catch (err) {
      notify?.(err.message, 'error')
    }
  }

  async function restartAgent(agent) {
    const ok = await dialogs.confirm(`确认受控重启远程 Agent "${agent.agent_id}"？`)
    if (!ok) return
    try {
      await bridge.request('/fleet/agent/restart', {
        body: { agent_id: agent.agent_id, process_generation: agent.process_generation || '' },
      })
      notify?.(`已发送受控重启指令至 ${agent.agent_id}`)
    } catch (err) {
      notify?.(err.message, 'error')
    }
  }

  async function releaseRawModem(modem) {
    const ok = await dialogs.confirm(`确认释放本机 USB/IP 原始透传设备 ${modem.equipment_id}？`)
    if (!ok) return
    try {
      await bridge.request('/fleet/raw-mode/release', { body: { equipment_id: modem.equipment_id, iccid: '' } })
      notify?.('已释放 USB/IP 原始透传模式')
    } catch (err) {
      notify?.(err.message, 'error')
    }
  }

  return (
    <div className="dt-page">
      {/* Local 4G WFP Isolation & USB/IP Raw Control */}
      <div className="dt-section dt-stack">
        <div className="dt-section-head">
          <div>
            <h2>本机 4G 网卡 WFP 隔离与 USB/IP 状态</h2>
            <p className="dt-section-sub">Windows 4G 始终执行 Fail-Closed WFP 隔离，不共享宿主默认网络、不覆盖用户意图。</p>
          </div>
          <button
            type="button"
            className="btn btn-primary"
            disabled={busy}
            onClick={async () => {
              setBusy(true)
              try {
                await bridge.request('/fleet/data-guard/reconcile', { body: {} })
                notify?.('已重新核验并加固本机 WFP 4G 隔离规则')
              } catch (err) {
                notify?.(err.message, 'error')
              } finally {
                setBusy(false)
              }
            }}
          >
            重对账 WFP 隔离
          </button>
        </div>
        <div className="dt-row">
          <span className={`dt-pill ${dg.quarantine_active && dg.wfp_enforced ? 'ok' : 'warn'}`}>
            {hw.data_guard_summary || '待核验'}
          </span>
          {dg.borrow_active && <span className="dt-pill warn">存在受控数据租借</span>}
          <InfoPopover
            compact
            ariaLabel="查看本机 WFP 隔离详情"
            title="Windows WFP 隔离细节"
            items={[
              { label: '接口 LUID', value: dg.interface_luid || '', mono: true },
              { label: 'WFP 已强制', value: dg.wfp_enforced ? '是' : '否' },
              { label: '隔离生效', value: dg.quarantine_active ? '是' : '否' },
            ]}
          />
        </div>
        {modems.length > 0 && (
          <div className="dt-stack">
            {modems.map(m => (
              <LocalModemGuide
                key={m.equipment_id}
                modem={m}
                busy={busy}
                onReleaseRaw={releaseRawModem}
                onReconcileWFP={async () => {
                  setBusy(true)
                  try {
                    await bridge.request('/fleet/data-guard/reconcile', { body: {} })
                    notify?.('已重新核验并加固本机 WFP 4G 隔离规则')
                  } catch (err) {
                    notify?.(err.message, 'error')
                  } finally {
                    setBusy(false)
                  }
                }}
              />
            ))}
          </div>
        )}
      </div>

      {/* Remote Core Managed Lines */}
      <div className="dt-section dt-stack">
        <div className="dt-section-head">
          <div>
            <h3>远程 Core 托管线路 ({lines.length})</h3>
            <p className="dt-section-sub">控制 Core 端 VoWiFi 启停、重注册、出口恢复、线路改名及新卡候选纳管</p>
          </div>
          {coreAuth && (
            <div className="dt-row" style={{ gap: 8 }}>
              <button type="button" className="btn btn-ghost" disabled={busy} onClick={loadLifecycle}>
                已确认移除归档
              </button>
              <button type="button" className="btn btn-ghost" disabled={busy} onClick={loadCandidates}>
                扫描待纳管新卡
              </button>
            </div>
          )}
        </div>

        {!coreAuth ? (
          <div className="u-note">登录 Core 后即可统一查看并运维远端所有 Agent 节点与托管线路。</div>
        ) : lines.length === 0 ? (
          <div className="u-note">Core 暂无已纳管线路。</div>
        ) : (
          <div className="dt-table-wrap">
            <table className="dt-table">
              <thead>
                <tr>
                  <th>线路名称 / 号码</th>
                  <th>归属 / 出口</th>
                  <th>能力状态</th>
                  <th style={{ textAlign: 'right' }}>运维操作</th>
                </tr>
              </thead>
              <tbody>
                {lines.map(l => {
                  const isHosted = isDesktopHostOnlyLine(l)
                  const presence = String(l.presence_state || '').trim().toLowerCase()
                  const isDisabled = l.enabled === false
                  const hostedReady = !isHosted ? false : (!isDisabled && presence !== 'offline' && presence !== 'conflict' && Boolean(l.sms_ready || l.vowifi_sms))
                  const lineIdentity = describeDesktopLineIdentity(l)
                  const lineTitle = lineIdentity.readableLineName || lineIdentity.primaryLabel
                  const fleetTechItems = [
                    ...(isHosted ? [{ label: '托管标识', value: desktopHostedBadge(l) }] : []),
                    ...buildDesktopLineTechDetails(l),
                    ...(l.previous_agent_id ? [{ label: '迁移来源', value: l.previous_agent_id, mono: true }] : []),
                  ]
                  return (
                    <tr key={l.line_id}>
                      <td>
                        <div className="dt-row" style={{ gap: 6 }}>
                          <b>{lineTitle}</b>
                          <InfoPopover
                            compact
                            ariaLabel={`查看 ${lineTitle} 技术详情`}
                            title={lineTitle}
                            items={fleetTechItems}
                          />
                        </div>
                        <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>
                          {l.msisdn || [l.carrier, l.profile_name && l.profile_name !== lineTitle ? l.profile_name : ''].filter(Boolean).join(' · ') || '号码未写入 SIM'}
                        </div>
                      </td>
                      <td style={{ fontSize: 12 }}>
                        {isHosted
                          ? (isReadableDesktopHostLabel(l.host_label, l.host_agent_id) ? l.host_label : (l.execution_mode === 'core_managed' ? 'Core' : '远端宿主机'))
                          : ([isReadableDesktopHostLabel(l.agent_label, l.agent_id) || 'Core', l.egress_country ? l.egress_country.toUpperCase() : ''].filter(Boolean).join(' · ') || '—')}
                      </td>
                      <td>
                        <div className="dt-row" style={{ gap: 5 }}>
                          {isHosted ? (
                            isDisabled ? (
                              <span className="dt-pill">已停用</span>
                            ) : presence === 'conflict' ? (
                              <span className="dt-pill err">重复卡冲突</span>
                            ) : presence === 'offline' ? (
                              <span className="dt-pill">宿主机离线</span>
                            ) : (
                              <>
                                <span className={`dt-pill ${hostedReady ? 'ok' : 'warn'}`}>
                                  {hostedReady ? '托管短信就绪' : (l.blocking_reason || '短信未就绪')}
                                </span>
                              </>
                            )
                          ) : (
                            <>
                              {l.presence_state === 'migrated' && l.previous_agent_id && (
                                <span className="dt-pill warn">节点已迁移</span>
                              )}
                              {l.presence_state === 'offline' ? (
                                <span className="dt-pill">已拔出 · 离线</span>
                              ) : isDisabled ? (
                                <span className="dt-pill">已停用</span>
                              ) : (
                                <>
                                  <span className={`dt-pill ${l.vowifi_ready ? 'ok' : ''}`}>VoWiFi {l.vowifi_ready ? '就绪' : '未就绪'}</span>
                                  {l.cellular_call && <span className="dt-pill ok">4G 通话</span>}
                                  {l.blocked_summary && <span className="dt-pill warn">{humanizeCoreBlockedSummary(l.blocked_summary)}</span>}
                                </>
                              )}
                            </>
                          )}
                        </div>
                      </td>
                      <td style={{ textAlign: 'right' }}>
                        {isHosted ? (
                          <span style={{ fontSize: 12, color: 'var(--text-dim)' }}>仅宿主机管理 (host_only)</span>
                        ) : (
                          <div className="dt-row" style={{ justifyContent: 'flex-end', gap: 5 }}>
                            {l.presence_state === 'offline' && l.card_id && (
                              <button
                                type="button"
                                className="btn btn-ghost"
                                style={{ padding: '4px 8px', fontSize: 12 }}
                                disabled={busy}
                                onClick={() => mutateResourceLifecycle('cards', l.card_id, 'confirm_remove')}
                              >
                                确认移除
                              </button>
                            )}
                            <button
                              type="button"
                              className="btn btn-ghost"
                              style={{ padding: '4px 8px', fontSize: 12 }}
                              onClick={() => bridge.request('/fleet/line/vowifi-register', { body: { line_id: l.line_id, expected_card_id: l.card_id } }).then(() => notify?.('已触发 IMS 重注册')).catch(e => notify?.(e.message, 'error'))}
                            >
                              重注册
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost"
                              style={{ padding: '4px 8px', fontSize: 12 }}
                              onClick={() => bridge.request('/fleet/line/vowifi-runtime', { body: { line_id: l.line_id, action: l.vowifi_ready ? 'stop' : 'start', expected_card_id: l.card_id } }).then(() => notify?.('已发送 VoWiFi 运行指令')).catch(e => notify?.(e.message, 'error'))}
                            >
                              {l.vowifi_ready ? '停止' : '启动'}
                            </button>
                            <button type="button" className="btn btn-ghost" style={{ padding: '4px 8px', fontSize: 12 }} onClick={() => renameLine(l)}>
                              改名
                            </button>
                          </div>
                        )}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}

        {lifecycle && (
          <div className="dt-local-config-box">
            <strong>已确认移除的资源归档（保留全部配置与历史）</strong>
            {[
              { kind: 'cards', label: 'SIM 卡', items: (lifecycle.cards || []).filter(i => i.confirmed_removed).map(i => ({ id: i.card_id, text: `${i.line_name || formatMiddleEllipsis(i.card_id, 6, 4)} · ${i.card_id}` })) },
              { kind: 'modems', label: '蜂窝模组', items: (lifecycle.modems || []).filter(i => i.confirmed_removed).map(i => ({ id: i.equipment_id || i.device_id, text: `${i.model || i.equipment_id} (${i.equipment_id})` })) },
              { kind: 'euiccs', label: 'eUICC 芯片', items: (lifecycle.euiccs || []).filter(i => i.confirmed_removed).map(i => ({ id: i.eid, text: `${i.label || formatMiddleEllipsis(i.eid, 8, 6)} · ${i.profile_count} Profiles` })) },
              { kind: 'agents', label: 'Agent 节点', items: (lifecycle.agents || []).filter(i => i.confirmed_removed).map(i => ({ id: i.agent_id, text: `${i.label || i.agent_id} (${i.agent_id})` })) },
            ].flatMap(group => group.items.map(item => (
              <div key={`${group.kind}:${item.id}`} className="dt-row-between">
                <div style={{ fontSize: 13 }}><b>[{group.label}]</b> {item.text}</div>
                <button type="button" className="btn btn-primary" style={{ padding: '4px 10px', fontSize: 12 }} disabled={busy} onClick={() => mutateResourceLifecycle(group.kind, item.id, 'restore')}>
                  恢复显示
                </button>
              </div>
            )))}
            {['cards', 'modems', 'euiccs', 'agents'].every(k => !(lifecycle[k] || []).some(i => i.confirmed_removed)) && (
              <div className="u-note">当前无已确认移除的归档资源。</div>
            )}
          </div>
        )}

        {candidates.length > 0 && (
          <div className="dt-local-config-box">
            <strong>待纳管候选 SIM ({candidates.length})</strong>
            {candidates.map(c => (
              <div key={c.id} className="dt-row-between">
                <div style={{ fontSize: 13 }}>
                  <b>{c.suggested_name || c.carrier || c.id}</b> · ICCID <span className="mono">{c.iccid || c.card_id}</span> · Agent {c.agent_id}
                </div>
                <button type="button" className="btn btn-primary" style={{ padding: '4px 10px', fontSize: 12 }} onClick={() => claimCandidate(c)}>
                  纳管为线路
                </button>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* Remote Agents */}
      {coreAuth && (
        <div className="dt-section dt-stack">
          <h3>远程 Agent 节点 ({agents.length})</h3>
          {agents.length === 0 ? (
            <div className="u-note">暂无在线 Agent 节点。</div>
          ) : (
            <div className="dt-table-wrap">
              <table className="dt-table">
                <thead>
                  <tr>
                    <th>Agent ID</th>
                    <th>平台 / 版本</th>
                    <th>连接状态</th>
                    <th style={{ textAlign: 'right' }}>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {agents.map(a => {
                    const hostName = a.topology?.host?.hostname || ''
                    const displayAgent = compactDesktopAgentName(a.label, a.agent_id, hostName)
                    return (
                      <tr key={a.agent_id}>
                        <td>
                          <div className="dt-row" style={{ gap: 6 }}>
                            <b>{displayAgent || a.agent_id}</b>
                            <InfoPopover
                              compact
                              ariaLabel={`查看 ${displayAgent || a.agent_id} 节点详情`}
                              title={displayAgent || 'Agent 节点'}
                              items={[
                                { label: 'Agent ID', value: a.agent_id, mono: true },
                                { label: '主机名', value: hostName },
                                { label: '平台', value: a.platform || a.topology?.host?.platform || '' },
                                { label: '构建版本', value: a.build_version || '', mono: true },
                              ]}
                            />
                          </div>
                        </td>
                        <td style={{ fontSize: 12 }}>{a.platform || a.topology?.host?.platform || '—'} · {a.build_version || '—'}</td>
                        <td><span className={`dt-pill ${a.connected ? 'ok' : 'warn'}`}>{a.connected ? '在线' : '离线'}</span></td>
                        <td style={{ textAlign: 'right' }}>
                          <button type="button" className="btn btn-ghost" style={{ padding: '4px 9px', fontSize: 12 }} onClick={() => restartAgent(a)}>
                            受控重启
                          </button>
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
    </div>
  )
}
