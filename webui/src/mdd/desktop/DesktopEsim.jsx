import React, { useMemo, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import InfoPopover from '../views/InfoPopover.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'
import { dialogs } from '../../dialogs.js'
import { compactDesktopAgentName, isDesktopHostOnlyLine } from './desktopBridge.js'

export default function DesktopEsim({ state, bridge, notify, onBusyChange }) {
  const esim = state?.esim || {}
  const coreAuth = Boolean(state?.core?.authenticated)
  const readers = state?.local_hardware?.readers || []
  const profilesPool = state?.proxy_pool?.config?.profiles || []

  const [sourceMode, setSourceMode] = useState(coreAuth ? 'remote' : 'local')
  const [selectedReader, setSelectedReader] = useState('')
  const [selectedLocalEID, setSelectedLocalEID] = useState('')
  const [selectedRemoteEID, setSelectedRemoteEID] = useState('')
  const [busy, setBusy] = useState(false)

  // LPA Download Modal
  const [dlOpen, setDlOpen] = useState(false)
  const [dlCode, setDlCode] = useState('')
  const [dlConf, setDlConf] = useState('')
  const [dlIMEI, setDlIMEI] = useState('')
  const [dlProxyID, setDlProxyID] = useState('direct')

  // ESIM_FINAL Delete Modal
  const [delTarget, setDelTarget] = useState(null) // { source, eid, iccid, nickname }
  const [delConfirmICCID, setDelConfirmICCID] = useState('')
  const [delAck1, setDelAck1] = useState(false)
  const [delAck2, setDelAck2] = useState(false)

  // ESIM_FINAL Manual Replay Modal
  const [replayTarget, setReplayTarget] = useState(null)
  const [replayConfirmICCID, setReplayConfirmICCID] = useState('')
  const [replayProxyID, setReplayProxyID] = useState('direct')
  const [replayAck1, setReplayAck1] = useState(false)
  const [replayAck2, setReplayAck2] = useState(false)

  const readerOptions = useMemo(
    () =>
      readers.map(r => ({
        value: r.reader_name,
        title: r.reader_name,
        iccid: r.effective_card_id || '',
        status: String(r.sharing_mode || '').toLowerCase() === 'local' ? '本机独占' : '共享给 Core',
        statusTone: String(r.sharing_mode || '').toLowerCase() === 'local' ? 'ready' : 'warning',
      })),
    [readers],
  )

  const hostOnlyIccids = useMemo(
    () =>
      new Set(
        (state?.lines || [])
          .filter(isDesktopHostOnlyLine)
          .map(l => String(l.card_id || '').trim())
          .filter(Boolean),
      ),
    [state?.lines],
  )

  const remoteEuiccs = useMemo(
    () =>
      (esim.remote_euiccs || []).filter(item => {
        if (!item) return false
        if (item.management === 'host_only' || item.execution_mode === 'agent_hosted') return false
        const cardID = String(item.card_id || '').trim()
        if (cardID && hostOnlyIccids.has(cardID)) return false
        const profiles = item.euicc?.profiles || []
        if (profiles.some(p => hostOnlyIccids.has(String(p?.iccid || '').trim()))) return false
        return true
      }),
    [esim.remote_euiccs, hostOnlyIccids],
  )

  const remoteEIDOptions = useMemo(
    () =>
      remoteEuiccs.map(item => ({
        value: item.euicc?.eid || '',
        title: item.chip_label || item.slot_label || item.reader_name || 'eUICC',
        secondary: [
          compactDesktopAgentName(item.agent_label, item.agent_id),
          item.euicc?.eid ? `EID ${formatMiddleEllipsis(item.euicc.eid, 6, 4)}` : '',
        ].filter(Boolean).join(' · '),
        status: item.observed_only ? '离线快照' : item.presence_state === 'migrated' ? '已迁移' : '在线',
        statusTone: item.observed_only ? 'muted' : item.presence_state === 'migrated' ? 'warning' : 'ready',
        badges: [
          `${(item.euicc?.profiles || []).length} Profiles`,
        ],
        keywords: [item.agent_id, item.agent_label, item.usb_port_path, item.euicc?.eid, item.previous_agent_id].filter(Boolean),
      })),
    [remoteEuiccs],
  )

  const proxyOptions = useMemo(
    () => [
      { value: 'direct', title: '直连（不走本地代理）' },
      ...profilesPool.map(p => ({ value: p.id, title: p.name || p.id, badges: [p.type.toUpperCase()] })),
    ],
    [profilesPool],
  )

  const localState = esim.local_state || null
  const activeSelectedReader = selectedReader || readers[0]?.reader_name || ''
  const loadedLocalReader = String(localState?.ReaderName || localState?.reader_name || '').trim()
  const localReaderMismatch = Boolean(
    sourceMode === 'local' && loadedLocalReader && activeSelectedReader && loadedLocalReader !== activeSelectedReader,
  )
  const activeRemoteEntry = useMemo(() => {
    if (!remoteEuiccs.length) return null
    return remoteEuiccs.find(e => e.euicc?.eid === selectedRemoteEID) || remoteEuiccs[0]
  }, [remoteEuiccs, selectedRemoteEID])
  const remoteDetail = activeRemoteEntry ? esim.remote_details?.[activeRemoteEntry.euicc?.eid] : null

  async function loadLocalInventory(refresh = true) {
    const targetReader = selectedReader || readers[0]?.reader_name || ''
    if (!targetReader) {
      notify?.('未检测到本机读卡器', 'error')
      return
    }
    setSelectedReader(targetReader)
    setBusy(true)
    try {
      await bridge.request('/esim/local/inventory', {
        body: { reader_name: targetReader, preferred_eid: selectedLocalEID, refresh },
      })
      notify?.('已刷新本机 eUICC 库存与删除通知归档')
    } catch (err) {
      notify?.(err.message || '读取本机 eUICC 失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function loadRemoteInventory(forceRefreshCard = false) {
    setBusy(true)
    try {
      if (forceRefreshCard && activeRemoteEntry?.euicc?.eid) {
        await bridge.request('/esim/remote/refresh', { body: { eid: activeRemoteEntry.euicc.eid } })
      } else {
        await bridge.request('/esim/remote/list', { body: { eid: selectedRemoteEID } })
      }
      notify?.('已刷新远程 Core eUICC 列表')
    } catch (err) {
      notify?.(err.message || '读取远程 Core eSIM 失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function mutateProfile(source, eid, prof, action) {
    if (source === 'local' && localReaderMismatch) {
      notify?.('当前选定读卡器与已加载库存不一致，请先刷新选定读卡器后再操作', 'error')
      return
    }
    let nickname = ''
    if (action === 'nickname') {
      const entered = await dialogs.prompt('请输入新的 eSIM Profile 昵称：', prof.nickname || '')
      if (entered === null) return
      nickname = entered.trim()
    }
    setBusy(true)
    try {
      if (source === 'local') {
        await bridge.request('/esim/local/profile', {
          body: {
            iccid: prof.iccid,
            action,
            expected_state: prof.state,
            nickname,
            expected_nickname: prof.nickname || '',
          },
        })
      } else {
        await bridge.request('/esim/remote/profile', {
          body: {
            eid,
            iccid: prof.iccid,
            action,
            expected_state: prof.state,
            nickname,
            expected_nickname: prof.nickname || '',
          },
        })
      }
      notify?.(`eSIM Profile 操作 (${action}) 已完成`)
    } catch (err) {
      notify?.(err.message || 'eSIM Profile 操作失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function confirmPhysicalDelete(ev) {
    ev.preventDefault()
    if (!delTarget || !delAck1 || !delAck2) return
    if (delTarget.source === 'local' && localReaderMismatch) {
      notify?.('当前选定读卡器与已加载库存不一致，已阻止物理删除；请先刷新选定读卡器', 'error')
      return
    }
    if (delConfirmICCID.trim() !== delTarget.iccid) {
      notify?.('请输入与目标 Profile 完全一致的完整 ICCID', 'error')
      return
    }
    setBusy(true)
    try {
      if (delTarget.source === 'local') {
        await bridge.request('/esim/local/delete', {
          body: {
            iccid: delTarget.iccid,
            confirm_iccid: delConfirmICCID.trim(),
            confirm_last4: delTarget.iccid.slice(-4),
          },
        })
      } else {
        await bridge.request('/esim/remote/delete', {
          body: { eid: delTarget.eid, iccid: delTarget.iccid },
        })
      }
      setDelTarget(null)
      onBusyChange?.(false)
      notify?.('物理删除已执行，删除通知已归档保留（不会自动上报）')
    } catch (err) {
      notify?.(err.message || '物理删除失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function submitDownload(ev) {
    ev.preventDefault()
    if (sourceMode === 'local' && localReaderMismatch) {
      notify?.('当前选定读卡器与已加载库存不一致，已阻止下载；请先刷新选定读卡器', 'error')
      return
    }
    setBusy(true)
    try {
      if (sourceMode === 'local') {
        await bridge.request('/esim/local/download', {
          body: {
            activation_code: dlCode.trim(),
            confirmation_code: dlConf.trim(),
            imei: dlIMEI.trim(),
            proxy_id: dlProxyID === 'direct' ? '' : dlProxyID,
          },
        })
        notify?.('已启动本机 eSIM Profile 下载，后台自动跟踪进度')
      } else if (activeRemoteEntry?.euicc?.eid) {
        await bridge.request('/esim/remote/download', {
          body: {
            eid: activeRemoteEntry.euicc.eid,
            req: {
              activation_code: dlCode.trim(),
              confirmation_code: dlConf.trim(),
              imei: dlIMEI.trim(),
            },
          },
        })
        notify?.('已向远程 Core 提交 eSIM 下载任务')
      }
      setDlOpen(false)
      setDlCode('')
      setDlConf('')
      onBusyChange?.(false)
    } catch (err) {
      notify?.(err.message || '启动 eSIM 下载失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  async function submitManualReplay(ev) {
    ev.preventDefault()
    if (!replayTarget || !replayAck1 || !replayAck2) return
    if (replayTarget.source === 'local' && localReaderMismatch) {
      notify?.('当前选定读卡器与已加载库存不一致，已阻止通知重放；请先刷新选定读卡器', 'error')
      return
    }
    setBusy(true)
    try {
      if (replayTarget.source === 'local') {
        await bridge.request('/esim/local/notifications/replay', {
          body: {
            seq_number: replayTarget.seq,
            confirm_iccid: replayConfirmICCID.trim(),
            expected_sha256: replayTarget.sha256,
            proxy_id: replayProxyID === 'direct' ? '' : replayProxyID,
          },
        })
      } else {
        await bridge.request('/esim/remote/notifications/replay', {
          body: {
            eid: replayTarget.eid,
            seq_number: replayTarget.seq,
            archive_sha256: replayTarget.sha256,
            confirm_iccid: replayConfirmICCID.trim(),
          },
        })
      }
      setReplayTarget(null)
      onBusyChange?.(false)
      notify?.('已完成多重确认删除通知手动重放（归档仍永久保留）')
    } catch (err) {
      notify?.(err.message || '通知手动重放失败', 'error')
    } finally {
      setBusy(false)
    }
  }

  const currentProfiles = sourceMode === 'local'
    ? (localState?.EUICC?.profiles || localState?.euicc?.profiles || [])
    : (activeRemoteEntry?.euicc?.profiles || [])
  const currentEID = sourceMode === 'local'
    ? (localState?.EID || localState?.eid || '')
    : (activeRemoteEntry?.euicc?.eid || '')
  const currentArchives = sourceMode === 'local'
    ? (localState?.ArchivedNotifs || localState?.archived_notifs || [])
    : (remoteDetail?.archives || [])

  return (
    <div className="dt-page">
      <div className="dt-section dt-stack">
        <div className="dt-row-between">
          <div>
            <h2>双源 eSIM 管理（ESIM_FINAL）</h2>
            <p className="dt-section-sub">
              统一遵循物理删除 + 永久保留删除通知归档 + 多重确认手动重放；支持远程 Core 托管与本机读卡器直连切换。
            </p>
          </div>
          <div className="dt-segmented">
            <button type="button" className={sourceMode === 'remote' ? 'active' : ''} onClick={() => setSourceMode('remote')}>
              远程 Core 托管 eSIM
            </button>
            <button type="button" className={sourceMode === 'local' ? 'active' : ''} onClick={() => setSourceMode('local')}>
              本机读卡器直连 eSIM
            </button>
          </div>
        </div>

        {sourceMode === 'local' ? (
          <div className="dt-row">
            <div style={{ flex: 1, minWidth: 260 }}>
              <RichSelect
                compact
                options={readerOptions}
                value={selectedReader || readers[0]?.reader_name || ''}
                onChange={v => { setSelectedReader(v); setSelectedLocalEID('') }}
                placeholder="选择本机读卡器（需先切为本机独占模式）…"
              />
            </div>
            <button type="button" className="btn btn-primary" disabled={busy} onClick={() => loadLocalInventory(true)}>
              {busy || esim.local_loading ? '读取中…' : '读取 / 刷新本机 eUICC'}
            </button>
            <button
              type="button"
              className="btn btn-ghost"
              disabled={busy || !currentEID || localReaderMismatch}
              onClick={() => { setDlOpen(true); onBusyChange?.(true) }}
            >
              + 下载新 Profile (LPA)
            </button>
          </div>
        ) : (
          <div className="dt-row">
            <div style={{ flex: 1, minWidth: 260 }}>
              <RichSelect
                compact
                options={remoteEIDOptions}
                value={selectedRemoteEID || activeRemoteEntry?.euicc?.eid || ''}
                onChange={v => {
                  setSelectedRemoteEID(v)
                  bridge.request('/esim/remote/list', { body: { eid: v } }).catch(() => {})
                }}
                placeholder={coreAuth ? '点击右侧加载远程 Core eUICC 列表…' : '请先登录 Core 操作员会话'}
                disabled={!coreAuth}
              />
            </div>
            <button type="button" className="btn btn-primary" disabled={busy || !coreAuth} onClick={() => loadRemoteInventory(false)}>
              {busy || esim.remote_loading ? '加载中…' : '加载远程 eUICC'}
            </button>
            {activeRemoteEntry && (
              <>
                <button type="button" className="btn btn-ghost" disabled={busy} onClick={() => loadRemoteInventory(true)}>
                  刷新卡内库存
                </button>
                <button type="button" className="btn btn-ghost" disabled={busy} onClick={() => { setDlOpen(true); onBusyChange?.(true) }}>
                  + 下载新 Profile
                </button>
              </>
            )}
          </div>
        )}

        {(esim.local_error && sourceMode === 'local') && <div className="dt-pill err" style={{ borderRadius: 10 }}>{esim.local_error}</div>}
        {(esim.remote_error && sourceMode === 'remote') && <div className="dt-pill err" style={{ borderRadius: 10 }}>{esim.remote_error}</div>}
        {localReaderMismatch && (
          <div className="dt-pill warn" data-banner="esim-reader-mismatch" style={{ borderRadius: 10, whiteSpace: 'normal' }}>
            ⚠️ 当前选定读卡器（{activeSelectedReader}）与下方已加载库存所属读卡器（{loadedLocalReader}）不一致，已锁定下载、修改、物理删除与通知重放操作；请先点击“读取 / 刷新本机 eUICC”。
          </div>
        )}
      </div>

      {/* Profiles List */}
      <div className="dt-section dt-stack">
        <div className="dt-row-between">
          <div>
            <h3>卡内 eSIM Profiles ({currentProfiles.length})</h3>
            <div className="dt-row" style={{ gap: 6, marginTop: 2 }}>
              <span className="mono" style={{ fontSize: 12, color: 'var(--text-dim)' }}>
                EID: {currentEID ? formatMiddleEllipsis(currentEID, 8, 6) : '未加载'}
                {sourceMode === 'local' && loadedLocalReader ? ` · ${loadedLocalReader}` : ''}
              </span>
              {currentEID && (
                <InfoPopover
                  compact
                  ariaLabel="查看 eUICC 芯片技术详情"
                  title="eUICC 芯片详情"
                  items={[
                    { label: '完整 EID', value: currentEID, mono: true },
                    ...(sourceMode === 'remote' && activeRemoteEntry ? [
                      { label: '所属 Agent', value: activeRemoteEntry.agent_id, mono: true },
                      { label: 'USB 端口', value: activeRemoteEntry.usb_port_path || '', mono: true },
                      { label: '迁移来源', value: activeRemoteEntry.previous_agent_id || '', mono: true },
                    ] : [
                      { label: '已加载读卡器', value: loadedLocalReader || '未加载' },
                      ...(localReaderMismatch ? [{ label: '当前选中读卡器', value: activeSelectedReader }] : []),
                    ]),
                  ]}
                />
              )}
            </div>
          </div>
        </div>
        {currentProfiles.length === 0 ? (
          <div className="u-note">尚未加载到 Profile。请先选择读卡器/远程 eUICC 并点击刷新。</div>
        ) : (
          <div className="dt-table-wrap">
            <table className="dt-table">
              <thead>
                <tr>
                  <th>名称 / 运营商</th>
                  <th>ICCID</th>
                  <th>状态</th>
                  <th style={{ textAlign: 'right' }}>操作</th>
                </tr>
              </thead>
              <tbody>
                {currentProfiles.map(prof => {
                  const enabled = String(prof.state || '').toLowerCase() === 'enabled'
                  return (
                    <tr key={prof.iccid}>
                      <td>
                        <b>{prof.nickname || prof.profile_name || '未命名 Profile'}</b>
                        <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>{prof.service_provider_name || ''}</div>
                      </td>
                      <td className="mono">{prof.iccid}</td>
                      <td>
                        <span className={`dt-pill ${enabled ? 'ok' : ''}`}>{enabled ? '已启用' : '已停用'}</span>
                      </td>
                      <td style={{ textAlign: 'right' }}>
                        <div className="dt-row" style={{ justifyContent: 'flex-end', gap: 6 }}>
                          <button
                            type="button"
                            className="btn btn-ghost"
                            style={{ padding: '4px 9px', fontSize: 12 }}
                            disabled={busy || localReaderMismatch}
                            onClick={() => mutateProfile(sourceMode, currentEID, prof, enabled ? 'disable' : 'enable')}
                          >
                            {enabled ? '停用' : '启用'}
                          </button>
                          <button
                            type="button"
                            className="btn btn-ghost"
                            style={{ padding: '4px 9px', fontSize: 12 }}
                            disabled={busy || localReaderMismatch}
                            onClick={() => mutateProfile(sourceMode, currentEID, prof, 'nickname')}
                          >
                            改昵称
                          </button>
                          <button
                            type="button"
                            className="btn btn-danger-outline"
                            style={{ padding: '4px 9px', fontSize: 12 }}
                            disabled={busy || enabled || localReaderMismatch}
                            title={localReaderMismatch ? '读卡器已切换，请先刷新选定读卡器' : (enabled ? '请先停用再执行物理删除' : '物理删除 (ESIM_FINAL)')}
                            onClick={() => {
                              setDelTarget({ source: sourceMode, eid: currentEID, iccid: prof.iccid, nickname: prof.nickname || prof.profile_name })
                              setDelConfirmICCID('')
                              setDelAck1(false)
                              setDelAck2(false)
                              onBusyChange?.(true)
                            }}
                          >
                            物理删除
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

      {/* Retained Deletion Notifications & Manual Replay */}
      <div className="dt-section dt-stack">
        <div className="dt-section-head">
          <div>
            <h3>保留的删除通知归档与手动重放 ({currentArchives.length})</h3>
            <p className="dt-section-sub">ESIM_FINAL：删除通知永久保留且校验 SHA-256，仅在操作员完成多重确认后手动重放。</p>
          </div>
        </div>
        {currentArchives.length === 0 ? (
          <div className="u-note">当前 eUICC 暂无保留的归档通知。</div>
        ) : (
          <div className="dt-table-wrap">
            <table className="dt-table">
              <thead>
                <tr>
                  <th>序号 / 事件</th>
                  <th>ICCID / 接收方</th>
                  <th>载荷 SHA-256</th>
                  <th style={{ textAlign: 'right' }}>操作</th>
                </tr>
              </thead>
              <tbody>
                {currentArchives.map(a => {
                  const seq = sourceMode === 'local' ? a.seq_number : a.entry?.sequence_number
                  const evt = sourceMode === 'local' ? a.operation : a.entry?.event
                  const iccid = sourceMode === 'local' ? a.iccid : a.entry?.iccid
                  const addr = sourceMode === 'local' ? a.address : a.entry?.address
                  const sha = sourceMode === 'local' ? a.payload_sha256 : a.sha256
                  return (
                    <tr key={`${seq}-${sha}`}>
                      <td><b>#{seq}</b> · <span className="dt-pill warn">{evt || 'delete'}</span></td>
                      <td>
                        <div className="mono" style={{ fontSize: 12 }}>{iccid || '—'}</div>
                        <div style={{ fontSize: 11, color: 'var(--text-dim)' }}>{addr || '—'}</div>
                      </td>
                      <td className="mono" style={{ fontSize: 11 }}>{formatMiddleEllipsis(sha || '', 10, 8)}</td>
                      <td style={{ textAlign: 'right' }}>
                        <button
                          type="button"
                          className="btn btn-ghost"
                          style={{ padding: '4px 9px', fontSize: 12 }}
                          disabled={busy || !sha || localReaderMismatch}
                          onClick={() => {
                            setReplayTarget({ source: sourceMode, eid: currentEID, seq, iccid, addr, sha256: sha })
                            setReplayConfirmICCID('')
                            setReplayAck1(false)
                            setReplayAck2(false)
                            onBusyChange?.(true)
                          }}
                        >
                          多重确认手动重放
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

      {/* LPA Download Modal */}
      {dlOpen && (
        <div className="dt-modal-backdrop" role="dialog" aria-modal="true">
          <form className="dt-modal" onSubmit={submitDownload}>
            <h3 style={{ margin: 0 }}>下载 eSIM Profile (GSMA SGP.22 LPA)</h3>
            <div>
              <label>激活码 (LPA:1$&lt;SM-DP+&gt;$&lt;MatchingID&gt;)</label>
              <input className="mono" value={dlCode} onChange={e => setDlCode(e.target.value)} placeholder="LPA:1$smdp.example.com$MATCHING-ID" required />
            </div>
            <div className="dt-form-row">
              <div>
                <label>确认码（可选）</label>
                <input value={dlConf} onChange={e => setDlConf(e.target.value)} />
              </div>
              <div>
                <label>IMEI（可选 15 位）</label>
                <input className="mono" value={dlIMEI} onChange={e => setDlIMEI(e.target.value)} placeholder="留空按卡默认" />
              </div>
            </div>
            {sourceMode === 'local' && (
              <div>
                <label>SM-DP+ 下载通道（可选本机代理池节点）</label>
                <RichSelect compact options={proxyOptions} value={dlProxyID} onChange={setDlProxyID} />
              </div>
            )}
            <div className="u-modal-actions">
              <button type="button" className="btn btn-ghost" onClick={() => { setDlOpen(false); onBusyChange?.(false) }}>取消</button>
              <button type="submit" className="btn btn-primary" disabled={busy || !dlCode.trim()}>开始下载</button>
            </div>
          </form>
        </div>
      )}

      {/* ESIM_FINAL Physical Delete Modal */}
      {delTarget && (
        <div className="dt-modal-backdrop" role="dialog" aria-modal="true">
          <form className="dt-modal" onSubmit={confirmPhysicalDelete}>
            <h3 style={{ margin: 0, color: '#dc2626' }}>物理删除 eSIM Profile（不可逆 · ESIM_FINAL）</h3>
            <div className="u-note">
              目标 ICCID：<b className="mono">{delTarget.iccid}</b>（{delTarget.nickname || '未命名'}）。物理删除后不会自动向运营商发送删除通知，通知将永久保留在归档库中。
            </div>
            <div>
              <label>请输入完整 ICCID 以确认物理删除</label>
              <input className="mono" value={delConfirmICCID} onChange={e => setDelConfirmICCID(e.target.value)} placeholder={delTarget.iccid} required />
            </div>
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', color: 'var(--text-soft)' }}>
              <input type="checkbox" checked={delAck1} onChange={e => setDelAck1(e.target.checked)} />
              我确认物理删除不可撤销
            </label>
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', color: 'var(--text-soft)' }}>
              <input type="checkbox" checked={delAck2} onChange={e => setDelAck2(e.target.checked)} />
              我了解删除通知将保留归档，需手动多重确认重放才会通知运营商
            </label>
            <div className="u-modal-actions">
              <button type="button" className="btn btn-ghost" onClick={() => { setDelTarget(null); onBusyChange?.(false) }}>取消</button>
              <button type="submit" className="btn btn-danger" disabled={busy || !delAck1 || !delAck2 || delConfirmICCID.trim() !== delTarget.iccid}>
                执行物理删除
              </button>
            </div>
          </form>
        </div>
      )}

      {/* ESIM_FINAL Manual Replay Modal */}
      {replayTarget && (
        <div className="dt-modal-backdrop" role="dialog" aria-modal="true">
          <form className="dt-modal" onSubmit={submitManualReplay}>
            <h3 style={{ margin: 0 }}>多重确认手动重放删除通知 (#{replayTarget.seq})</h3>
            <div className="u-note">
              接收方：{replayTarget.addr}<br />
              SHA-256：<span className="mono">{replayTarget.sha256}</span>
            </div>
            <div>
              <label>输入完整 ICCID 以核对归档通知</label>
              <input className="mono" value={replayConfirmICCID} onChange={e => setReplayConfirmICCID(e.target.value)} placeholder={replayTarget.iccid} required />
            </div>
            {replayTarget.source === 'local' && (
              <div>
                <label>通知发送代理（可选）</label>
                <RichSelect compact options={proxyOptions} value={replayProxyID} onChange={setReplayProxyID} />
              </div>
            )}
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', color: 'var(--text-soft)' }}>
              <input type="checkbox" checked={replayAck1} onChange={e => setReplayAck1(e.target.checked)} />
              我已确认将向运营商上报删除通知（可能导致运营商停卡/注销）
            </label>
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', color: 'var(--text-soft)' }}>
              <input type="checkbox" checked={replayAck2} onChange={e => setReplayAck2(e.target.checked)} />
              我已知悉重放后归档记录仍永久保留
            </label>
            <div className="u-modal-actions">
              <button type="button" className="btn btn-ghost" onClick={() => { setReplayTarget(null); onBusyChange?.(false) }}>取消</button>
              <button type="submit" className="btn btn-primary" disabled={busy || !replayAck1 || !replayAck2 || replayConfirmICCID.trim() !== replayTarget.iccid}>
                确认重放通知
              </button>
            </div>
          </form>
        </div>
      )}
    </div>
  )
}
