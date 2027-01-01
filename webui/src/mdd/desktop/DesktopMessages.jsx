import React, { useEffect, useMemo, useRef, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import InfoPopover from '../views/InfoPopover.jsx'
import {
  buildDesktopLineOptions,
  buildDesktopLineTechDetails,
  describeDesktopConversationStatus,
  describeDesktopLineIdentity,
  desktopLineSelectionKey,
  enrichDesktopLineFromPeers,
  evaluateDesktopSmsSendGuard,
  extractVerificationCode,
  formatDesktopPolicyError,
  formatDesktopReadableLineSummary,
  formatDesktopSmsStateLabel,
  formatDesktopTimestamp,
  formatDesktopTransportLabel,
  isDesktopHostOnlyLine,
  resolveDesktopConversationFilterKey,
  resolveDesktopRecordLine,
  resolveDesktopSmsLineFilterSync,
  resolveDesktopSmsMessageState,
} from './desktopBridge.js'
import { isMemberRole, isSendOnlySMSLine, resolveLineCapabilities } from '../accessControl.js'
import { useI18n } from '../i18n.jsx'
import { dialogs } from '../../dialogs.js'

function peerAvatarText(peer) {
  const s = String(peer || '').trim()
  if (!s) return '#'
  const digits = s.replace(/\D/g, '')
  if (digits.length >= 4 && /^[\d+\s().-]+$/.test(s)) {
    return digits.slice(-2)
  }
  const letters = s.replace(/[^a-zA-Z0-9\u4e00-\u9fff]/g, '')
  if (!letters) return s.slice(0, 2)
  return letters.length <= 2 ? letters.toUpperCase() : letters.slice(0, 2).toUpperCase()
}

export default function DesktopMessages({ state, bridge, notify, onBusyChange }) {
  const { t } = useI18n()
  const conversations = state?.conversations || []
  const lines = state?.lines || []
  const attention = state?.attention || {}
  const coreRole = state?.core?.role || ''
  const isMember = isMemberRole(coreRole)

  const [search, setSearch] = useState('')
  const [lineFilter, setLineFilter] = useState('')
  const [selectedKey, setSelectedKey] = useState('')
  const [composeNew, setComposeNew] = useState(false)
  const [composeLineKey, setComposeLineKey] = useState('')
  const [composeTransport, setComposeTransport] = useState('auto')
  const [composeRecipient, setComposeRecipient] = useState('')
  const [draftBody, setDraftBody] = useState('')
  const [sending, setSending] = useState(false)
  const chatEndRef = useRef(null)

  useEffect(() => {
    onBusyChange?.(draftBody.trim().length > 0 || composeRecipient.trim().length > 0)
    return () => onBusyChange?.(false)
  }, [draftBody, composeRecipient, onBusyChange])

  const convoFilterKey = cv => resolveDesktopConversationFilterKey(cv, lines)

  const convoLineFilterOptions = useMemo(
    () => buildDesktopLineOptions(lines, { mode: 'filter', conversations }),
    [conversations, lines],
  )
  const hasFilterableLines = lines.length > 0 || conversations.length > 0

  useEffect(() => {
    if (lineFilter && !convoLineFilterOptions.some(o => o.value === lineFilter)) {
      setLineFilter('')
    }
  }, [lineFilter, convoLineFilterOptions])

  const filteredConversations = useMemo(() => {
    const scoped = lineFilter
      ? conversations.filter(c => convoFilterKey(c) === lineFilter)
      : conversations
    const q = search.trim().toLowerCase()
    if (!q) return scoped
    return scoped.filter(c => {
      const matched = enrichDesktopLineFromPeers(resolveDesktopRecordLine(c, lines), lines)
      const idInfo = describeDesktopLineIdentity(matched, c)
      return [
        c.peer,
        c.preview,
        c.line_id,
        c.card_id,
        c.transport,
        c.source,
        idInfo.name,
        idInfo.phone,
        idInfo.compactLabel,
        idInfo.detailLabel,
        idInfo.carrier,
        idInfo.hostName,
      ]
        .filter(Boolean)
        .some(v => String(v).toLowerCase().includes(q))
    })
  }, [conversations, lines, search, lineFilter])

  useEffect(() => {
    if (composeNew) return
    if (!filteredConversations.length) return
    if (selectedKey && filteredConversations.some(c => c.key === selectedKey)) return
    setSelectedKey(filteredConversations[0].key)
    setDraftBody('')
  }, [filteredConversations, selectedKey, composeNew])

  const activeConvo = useMemo(
    () => (composeNew ? null : filteredConversations.find(c => c.key === selectedKey) || null),
    [composeNew, filteredConversations, selectedKey],
  )

  const lineOptions = useMemo(
    () => buildDesktopLineOptions(lines, { mode: 'compose' }),
    [lines],
  )

  const lineLookup = useMemo(() => {
    const map = new Map()
    for (const l of lines) {
      map.set(`${l.source}:${l.line_id}`, l)
    }
    return map
  }, [lines])

  function handleLineFilterChange(val) {
    setLineFilter(val)
    // Filter selector is the master context: switching to a specific line
    // immediately syncs the compose sender; clearing to "全部线路" (or selecting
    // an archived orphan bucket) clears the compose sender so the user never
    // sends from a stale line by mistake.
    setComposeLineKey(resolveDesktopSmsLineFilterSync(val))
  }

  const sendGuard = useMemo(
    () => evaluateDesktopSmsSendGuard({ composeNew, composeLineKey, activeConvo, lines, coreRole }),
    [composeNew, composeLineKey, activeConvo, lines, coreRole],
  )
  const sendBlockReason = sendGuard.reason
  const activeCoreLine = useMemo(() => {
    if (composeNew) return sendGuard.line?.source !== 'local' ? sendGuard.line : null
    if (activeConvo?.source === 'core') return lineLookup.get(`core:${activeConvo.line_id}`) || null
    return null
  }, [composeNew, sendGuard.line, activeConvo, lineLookup])
  const sendOnlyBanner = Boolean(isMember && activeCoreLine && isSendOnlySMSLine(activeCoreLine, coreRole))
  const canReadActiveInbound = useMemo(() => {
    if (!isMember || !activeConvo || activeConvo.source === 'local') return true
    const matched = lineLookup.get(`core:${activeConvo.line_id}`)
    return resolveLineCapabilities(matched, coreRole).read_received_sms === true
  }, [isMember, activeConvo, lineLookup, coreRole])

  const activeMessages = useMemo(() => {
    const raw = activeConvo?.messages || []
    const list = canReadActiveInbound
      ? raw
      : raw.filter(m => m.kind === 'submitted' || m.direction === 'out')
    return [...list].sort((a, b) => {
      const ta = new Date(a.observed_at || a.received_at || 0).getTime()
      const tb = new Date(b.observed_at || b.received_at || 0).getTime()
      return ta - tb
    })
  }, [activeConvo, canReadActiveInbound])

  useEffect(() => {
    chatEndRef.current?.scrollIntoView?.({ behavior: 'smooth' })
  }, [activeConvo?.key, activeMessages.length])

  function handleSelectConvo(cv) {
    if (cv.key !== selectedKey) {
      setDraftBody('')
    }
    setComposeNew(false)
    setSelectedKey(cv.key)
    if (cv.unread > 0) {
      bridge.request('/messages/clear-unread', { body: { thread_key: cv.key } }).catch(() => {})
    }
    if (cv.summary_only && cv.source === 'core') {
      bridge.request('/messages/page', {
        body: { line_id: cv.line_id, transport: cv.transport, peer: cv.peer, before: '' },
      }).catch(() => {})
    }
  }

  async function handleCopyOTP(code) {
    try {
      await navigator.clipboard.writeText(code)
      notify?.(`已复制验证码：${code}`)
    } catch {
      notify?.(`验证码：${code}`)
    }
  }

  async function handleSend() {
    const body = draftBody.trim()
    if (!body) return
    if (sendBlockReason) {
      notify?.(sendBlockReason, 'error')
      return
    }
    let source = 'core'
    let lineID = ''
    let transport = composeTransport
    let recipient = ''
    let expectedCardID = ''
    let expectedSessGen = ''
    let expectedExecutionMode = ''
    let expectedExecutionRevision = 0
    let expectedHostAgentID = ''

    if (composeNew || !activeConvo) {
      const picked = sendGuard.line
      if (!picked) {
        notify?.(sendBlockReason || '请先选择发送线路', 'error')
        return
      }
      source = picked.source
      lineID = picked.line_id
      expectedCardID = picked.card_id || ''
      expectedSessGen = picked.session_generation || ''
      if (source !== 'local') {
        expectedExecutionMode = picked.execution_mode || (isDesktopHostOnlyLine(picked) ? 'agent_hosted' : 'core_managed')
        expectedExecutionRevision = Number(picked.execution_revision || 0) || 0
        expectedHostAgentID = picked.host_agent_id || ''
      }
      recipient = composeRecipient.trim()
      if (source === 'local' || isDesktopHostOnlyLine(picked)) transport = 'vowifi'
    } else {
      source = activeConvo.source
      lineID = activeConvo.line_id
      transport = activeConvo.transport || composeTransport
      recipient = activeConvo.peer
      expectedCardID = activeConvo.card_id || ''
      const matchedLine = sendGuard.line
      if (source === 'local') {
        if (!expectedCardID || !matchedLine) {
          notify?.(sendBlockReason || '该本机历史会话不可直接回复', 'error')
          return
        }
        expectedSessGen = matchedLine.session_generation || ''
      } else if (matchedLine) {
        expectedCardID = expectedCardID || matchedLine.card_id || ''
        expectedSessGen = matchedLine.session_generation || ''
        expectedExecutionMode = matchedLine.execution_mode || (isDesktopHostOnlyLine(matchedLine) ? 'agent_hosted' : 'core_managed')
        expectedExecutionRevision = Number(matchedLine.execution_revision || 0) || 0
        expectedHostAgentID = matchedLine.host_agent_id || ''
        if (isDesktopHostOnlyLine(matchedLine)) transport = 'vowifi'
      }
    }

    if (!recipient) {
      notify?.('请输入收件人号码（国际 E.164 格式）', 'error')
      return
    }
    const ok = await dialogs.confirm(`确认发送短信至 ${recipient}？（短信发送可能产生运营商费用）`)
    if (!ok) return

    setSending(true)
    const sentFilterKey = (composeNew || !activeConvo)
      ? (sendGuard.line ? desktopLineSelectionKey(sendGuard.line) : '')
      : (activeConvo ? resolveDesktopConversationFilterKey(activeConvo, lines) : '')
    const sentLineSummary = sendGuard.line ? formatDesktopReadableLineSummary(sendGuard.line) : ''
    try {
      const resp = await bridge.request('/messages/send', {
        body: {
          source,
          line_id: lineID,
          transport,
          recipient,
          body,
          expected_card_id: expectedCardID,
          expected_session_generation: expectedSessGen,
          expected_execution_mode: expectedExecutionMode,
          expected_execution_revision: expectedExecutionRevision,
          expected_host_agent_id: expectedHostAgentID,
        },
      })
      setDraftBody('')
      if (composeNew) {
        setComposeRecipient('')
      }
      const nextThreadKey = String(resp?.thread_key || '').trim()
      const visibleUnderFilter = !lineFilter || !sentFilterKey || lineFilter === sentFilterKey
      if (visibleUnderFilter) {
        if (nextThreadKey) setSelectedKey(nextThreadKey)
        if (composeNew) setComposeNew(false)
        notify?.(`短信已提交发送至 ${recipient}`)
      } else {
        if (composeNew) setComposeNew(false)
        notify?.(`短信已通过 ${sentLineSummary || lineID} 提交发送至 ${recipient}（当前左侧筛选为其他线路）`)
      }
    } catch (err) {
      notify?.(formatDesktopPolicyError(err, t) || '短信发送失败', 'error')
    } finally {
      setSending(false)
    }
  }

  async function handleDeleteThread() {
    if (!activeConvo || activeConvo.source !== 'core') return
    const expectedAuthGen = Number(state?.core?.auth_session_gen || 0)
    const ok = await dialogs.confirm(`确认删除与 ${activeConvo.peer} 的全部 Core 短信记录吗？此操作不可撤销。`)
    if (!ok) return
    try {
      await bridge.request('/messages/delete', {
        body: {
          line_id: activeConvo.line_id,
          transport: activeConvo.transport,
          peer: activeConvo.peer,
          all: false,
          expected_auth_session_gen: expectedAuthGen,
        },
      })
      notify?.('会话已删除')
    } catch (err) {
      notify?.(err.message || '删除会话失败', 'error')
    }
  }

  const activeMatchedLine = useMemo(
    () => (activeConvo ? enrichDesktopLineFromPeers(resolveDesktopRecordLine(activeConvo, lines), lines) : null),
    [activeConvo, lines],
  )
  const selectedFilterComposeOpt = useMemo(
    () => (lineFilter && !lineFilter.startsWith('orphan:') ? lineOptions.find(o => o.value === lineFilter) || null : null),
    [lineFilter, lineOptions],
  )
  const activeLineInfo = useMemo(
    () => (activeConvo ? describeDesktopLineIdentity(activeMatchedLine, activeConvo) : null),
    [activeConvo, activeMatchedLine],
  )
  const activeReadableLine = useMemo(
    () => (activeConvo ? formatDesktopReadableLineSummary(activeMatchedLine, activeConvo) : ''),
    [activeConvo, activeMatchedLine],
  )
  const activeHeaderLineLabel = useMemo(() => {
    if (!activeConvo) return ''
    if (activeLineInfo?.hasPhone) {
      return activeLineInfo.name ? `${activeLineInfo.phone}（${activeLineInfo.name}）` : activeLineInfo.phone
    }
    return activeReadableLine
  }, [activeConvo, activeLineInfo, activeReadableLine])

  return (
    <div className="dt-messages-shell">
      {/* Left pane: searchable & filterable conversation list */}
      <div className="dt-convo-pane">
        <div className="dt-convo-head">
          <div className="dt-row-between">
            <strong>
              短信会话 ({lineFilter || search.trim() ? `${filteredConversations.length}/${conversations.length}` : conversations.length})
            </strong>
            <div className="dt-row" style={{ gap: 6 }}>
              {attention.unread_sms > 0 && (
                <button
                  type="button"
                  className="btn btn-ghost"
                  style={{ padding: '4px 8px', fontSize: 11.5 }}
                  onClick={() => bridge.request('/messages/clear-unread', { body: {} })}
                >
                  全部已读
                </button>
              )}
              <button
                type="button"
                className="btn btn-primary"
                style={{ padding: '5px 10px', fontSize: 12 }}
                onClick={() => {
                  if (!composeNew) {
                    setComposeLineKey(resolveDesktopSmsLineFilterSync(lineFilter))
                  }
                  setComposeNew(true)
                }}
              >
                + 新短信
              </button>
            </div>
          </div>
          <input
            value={search}
            onChange={e => setSearch(e.target.value)}
            placeholder="搜索联系人、正文、SIM 名称或本方号码…"
          />
          {hasFilterableLines && (
            <RichSelect
              portal
              ariaLabel="按本方线路筛选短信"
              options={convoLineFilterOptions}
              value={lineFilter}
              onChange={handleLineFilterChange}
              placeholder="全部线路"
              searchPlaceholder="搜索线路名称、号码或 ICCID…"
            />
          )}
        </div>

        <div className="dt-convo-list">
          {filteredConversations.length === 0 ? (
            (conversations.length > 0 || Boolean(lineFilter)) ? (
              <div className="u-note">
                <div>{lineFilter && !search.trim() ? '该线路当前暂无短信会话。' : '未找到匹配的短信会话。'}</div>
                <div className="dt-row" style={{ marginTop: 8, gap: 6, flexWrap: 'wrap' }}>
                  {selectedFilterComposeOpt && !selectedFilterComposeOpt.disabled && (
                    <button
                      type="button"
                      className="btn btn-primary"
                      style={{ padding: '4px 10px', fontSize: 12 }}
                      onClick={() => {
                        setComposeLineKey(selectedFilterComposeOpt.value)
                        setComposeNew(true)
                      }}
                    >
                      使用该线路发短信
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn btn-ghost"
                    style={{ padding: '4px 10px', fontSize: 12 }}
                    onClick={() => {
                      setSearch('')
                      handleLineFilterChange('')
                    }}
                  >
                    {lineFilter && !search.trim() ? '查看全部线路' : '清空筛选'}
                  </button>
                </div>
              </div>
            ) : (
              <div className="u-note">
                {!state?.core?.authenticated
                  ? '暂无本机短信会话（当前未登录远程 Core；登录远程 Core 后可同步查看 Core 托管短信）。'
                  : '暂无短信会话。可点击右上角“+ 新短信”发起发送。'}
              </div>
            )
          ) : (
            filteredConversations.map(cv => {
              const matched = enrichDesktopLineFromPeers(resolveDesktopRecordLine(cv, lines), lines)
              const lineInfo = describeDesktopLineIdentity(matched, cv)
              const chanLabel = formatDesktopTransportLabel(cv, matched)
              const cardLineLabel = lineInfo.hasPhone
                ? lineInfo.compactLabel
                : (lineInfo.name || lineInfo.carrier || chanLabel)
              const timeText = formatDesktopTimestamp(cv.last_at, { compact: true })
              const latestStatus = describeDesktopConversationStatus(cv)
              return (
                <button
                  key={cv.key}
                  type="button"
                  className={`dt-convo-card ${!composeNew && selectedKey === cv.key ? 'active' : ''}`}
                  onClick={() => handleSelectConvo(cv)}
                >
                  <div className="dt-convo-avatar" aria-hidden="true">
                    {peerAvatarText(cv.peer)}
                  </div>
                  <div className="dt-convo-body">
                    <div className="dt-convo-top">
                      <span className="dt-convo-peer mono">{cv.peer}</span>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 5, flexShrink: 0 }}>
                        {timeText && <span className="dt-convo-time">{timeText}</span>}
                        {cv.unread > 0 && <span className="dt-nav-badge">{cv.unread}</span>}
                      </div>
                    </div>
                    <div className="dt-convo-preview">{cv.preview || '（空消息）'}</div>
                    <div className="dt-convo-meta">
                      <span className="dt-sim-tag" title={cardLineLabel}>
                        {cardLineLabel}
                      </span>
                      <span className="dt-chan-tag">{chanLabel}</span>
                      {latestStatus.text && (
                        <span
                          className={`dt-sms-status-tag ${latestStatus.tone ? `tone-${latestStatus.tone}` : ''}`}
                          title={latestStatus.error || latestStatus.text}
                        >
                          {latestStatus.text}
                        </span>
                      )}
                    </div>
                  </div>
                </button>
              )
            })
          )}
        </div>
      </div>

      {/* Right pane: chat bubbles + OTP pill + composer */}
      <div className="dt-chat-pane">
        {composeNew ? (
          <>
            <div className="dt-chat-head">
              <div>
                <strong>新建短信</strong>
                <div style={{ fontSize: 12, color: 'var(--text-dim)' }}>选择发送线路并填写收件人号码</div>
              </div>
              <button type="button" className="btn btn-ghost" onClick={() => setComposeNew(false)}>返回会话</button>
            </div>
            <div className="dt-chat-scroll">
              <div className="dt-section dt-stack">
                <div>
                  <label>发送线路</label>
                  <RichSelect
                    portal
                    ariaLabel="选择发送线路"
                    placeholder="请选择发送线路…"
                    searchPlaceholder="搜索发送线路名称、号码或 ICCID…"
                    options={lineOptions}
                    value={composeLineKey}
                    onChange={setComposeLineKey}
                  />
                </div>
                <div className="dt-form-row">
                  <div>
                    <label>收件人号码（国际 E.164）</label>
                    <input
                      value={composeRecipient}
                      onChange={e => setComposeRecipient(e.target.value)}
                      placeholder="+447700900123"
                    />
                  </div>
                  <div>
                    <label>通道</label>
                    <select value={composeTransport} onChange={e => setComposeTransport(e.target.value)}>
                      <option value="auto">自动选择</option>
                      <option value="vowifi">VoWiFi</option>
                      <option value="cellular">4G 蜂窝</option>
                    </select>
                  </div>
                </div>
              </div>
            </div>
          </>
        ) : activeConvo ? (
          <>
            <div className="dt-chat-head">
              <div style={{ minWidth: 0, flex: 1 }}>
                <div className="dt-row" style={{ gap: 7 }}>
                  <strong className="mono" style={{ fontSize: 15.5 }}>{activeConvo.peer}</strong>
                  <span className="dt-pill">{formatDesktopTransportLabel(activeConvo, activeMatchedLine)}</span>
                  <InfoPopover
                    compact
                    ariaLabel="查看会话线路技术详情"
                    title="会话线路详情"
                    items={buildDesktopLineTechDetails(activeMatchedLine, activeConvo)}
                  />
                </div>
                <div style={{ fontSize: 12, color: 'var(--text-dim)', marginTop: 3, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                  <span>{activeLineInfo?.hasPhone ? '本方号码' : '本方线路'}：</span>
                  <span style={{ color: 'var(--text-soft)', fontWeight: 500 }}>{activeHeaderLineLabel}</span>
                </div>
              </div>
              <div className="dt-row" style={{ flexShrink: 0 }}>
                {activeConvo.source === 'core' && activeConvo.next_before && (
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => bridge.request('/messages/page', {
                      body: {
                        line_id: activeConvo.line_id,
                        transport: activeConvo.transport,
                        peer: activeConvo.peer,
                        before: activeConvo.next_before,
                      },
                    })}
                  >
                    加载更早消息
                  </button>
                )}
                {!isMember && activeConvo.source === 'core' && (
                  <button type="button" className="btn btn-danger-outline" onClick={handleDeleteThread}>
                    删除会话
                  </button>
                )}
              </div>
            </div>

            <div className="dt-chat-scroll">
              {sendOnlyBanner && (
                <div className="dt-pill warn" data-banner="desktop-send-only-sms" style={{ borderRadius: 10, marginBottom: 10, whiteSpace: 'normal' }}>
                  {t('Send-only SMS: inbound SMS reading is not granted by the line owner.')}
                </div>
              )}
              {activeMessages.length === 0 ? (
                <div className="u-note">暂无消息正文。</div>
              ) : (
                activeMessages.map(msg => {
                  const isOut = msg.kind === 'submitted' || msg.direction === 'out'
                  const otp = (!isOut && canReadActiveInbound) ? extractVerificationCode(msg.body) : ''
                  const ts = msg.observed_at || msg.received_at
                  const stateBadge = isOut ? formatDesktopSmsStateLabel(resolveDesktopSmsMessageState(msg)) : { text: '', tone: '' }
                  const msgErr = String(msg.error || msg.error_code || '').trim()
                  const stateColor = stateBadge.tone === 'ok'
                    ? '#16a34a'
                    : stateBadge.tone === 'err'
                      ? '#dc2626'
                      : stateBadge.tone === 'warn'
                        ? '#d97706'
                        : undefined
                  return (
                    <div key={msg.event_id || `${msg.message_id}-${ts}`} className={`dt-bubble-row ${isOut ? 'out' : 'in'}`}>
                      <div className={`dt-bubble ${stateBadge.tone === 'err' ? 'is-failed' : ''}`}>{msg.body}</div>
                      {otp && (
                        <button type="button" className="dt-otp-pill" onClick={() => handleCopyOTP(otp)}>
                          复制验证码 {otp}
                        </button>
                      )}
                      <div className="dt-bubble-meta">
                        <span>{formatDesktopTimestamp(ts, { includeSeconds: true })}</span>
                        {stateBadge.text && <span style={stateColor ? { color: stateColor, fontWeight: 600 } : undefined}>{stateBadge.text}</span>}
                        {msgErr && <span style={{ color: '#dc2626' }}>{msgErr}</span>}
                      </div>
                    </div>
                  )
                })
              )}
              <div ref={chatEndRef} />
            </div>
          </>
        ) : (
          <div className="dt-chat-scroll">
            {(conversations.length > 0 || Boolean(lineFilter)) && filteredConversations.length === 0 ? (
              <div className="u-empty" data-banner="desktop-empty-filter">
                <h3>{lineFilter && !search.trim() ? '该线路当前暂无短信会话' : '当前筛选条件下没有匹配的短信会话'}</h3>
                <p>
                  {lineFilter && !search.trim()
                    ? '你可以直接使用该线路发送新短信，或切回「全部线路」查看其他会话。'
                    : '请调整左侧搜索关键词或线路筛选条件（未发送草稿仍保留）。'}
                </p>
                <div className="dt-row" style={{ marginTop: 12, justifyContent: 'center', gap: 8 }}>
                  {selectedFilterComposeOpt && !selectedFilterComposeOpt.disabled && (
                    <button
                      type="button"
                      className="btn btn-primary"
                      onClick={() => {
                        setComposeLineKey(selectedFilterComposeOpt.value)
                        setComposeNew(true)
                      }}
                    >
                      使用该线路发短信
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => {
                      setSearch('')
                      handleLineFilterChange('')
                    }}
                  >
                    清空筛选
                  </button>
                </div>
              </div>
            ) : (
              <div className="u-empty">
                <h3>选择一个会话开始查看短信</h3>
                <p>所有远程 Core 与本机独占读卡器的短信将实时同步到此，并自动高亮验证码。</p>
              </div>
            )}
          </div>
        )}

        <div className="dt-chat-composer">
          {composeNew && sendOnlyBanner && (
            <div className="dt-pill warn" data-banner="desktop-send-only-sms" style={{ borderRadius: 10, marginBottom: 8, whiteSpace: 'normal' }}>
              {t('Send-only SMS: inbound SMS reading is not granted by the line owner.')}
            </div>
          )}
          {sendBlockReason && (
            <div
              className={`dt-pill ${composeNew && !composeLineKey ? 'warn' : 'err'}`}
              style={{ borderRadius: 10, marginBottom: 8, whiteSpace: 'normal' }}
            >
              {sendBlockReason}
            </div>
          )}
          <div className="dt-row">
            <textarea
              rows={2}
              style={{ flex: 1, resize: 'none' }}
              value={draftBody}
              disabled={sending || Boolean(sendBlockReason) || (!composeNew && !activeConvo)}
              onChange={e => setDraftBody(e.target.value)}
              onKeyDown={e => {
                if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
                  e.preventDefault()
                  handleSend()
                }
              }}
              placeholder={sendBlockReason ? '当前线路不可发送短信…' : (composeNew ? '输入短信内容（Ctrl+Enter 发送）…' : (activeConvo ? `通过 ${activeReadableLine || activeHeaderLineLabel} 回复 ${activeConvo.peer}（Ctrl+Enter 发送）…` : '先选择会话或新建短信…'))}
            />
            <button
              type="button"
              className="btn btn-primary"
              disabled={sending || Boolean(sendBlockReason) || !draftBody.trim() || (!composeNew && !activeConvo)}
              onClick={handleSend}
            >
              {sending ? '发送中…' : '发送'}
            </button>
          </div>
        </div>
      </div>
    </div>
  )
}
