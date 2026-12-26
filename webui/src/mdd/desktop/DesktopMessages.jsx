import React, { useEffect, useMemo, useRef, useState } from 'react'
import RichSelect from '../views/RichSelect.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'
import {
  desktopHostedBadge,
  desktopLineSelectionKey,
  evaluateDesktopSmsSendGuard,
  extractVerificationCode,
  formatDesktopPolicyError,
  isDesktopHostOnlyLine,
} from './desktopBridge.js'
import { isMemberRole, isSendOnlySMSLine, resolveLineCapabilities } from '../accessControl.js'
import { useI18n } from '../i18n.jsx'
import { dialogs } from '../../dialogs.js'

export default function DesktopMessages({ state, bridge, notify, onBusyChange }) {
  const { t } = useI18n()
  const conversations = state?.conversations || []
  const lines = state?.lines || []
  const attention = state?.attention || {}
  const coreRole = state?.core?.role || ''
  const isMember = isMemberRole(coreRole)

  const [search, setSearch] = useState('')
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

  const filteredConversations = useMemo(() => {
    const q = search.trim().toLowerCase()
    if (!q) return conversations
    return conversations.filter(c =>
      [c.peer, c.preview, c.line_id, c.card_id, c.transport, c.source]
        .filter(Boolean)
        .some(v => String(v).toLowerCase().includes(q)),
    )
  }, [conversations, search])

  useEffect(() => {
    if (composeNew) return
    if (!filteredConversations.length) return
    if (selectedKey && filteredConversations.some(c => c.key === selectedKey)) return
    setSelectedKey(filteredConversations[0].key)
  }, [filteredConversations, selectedKey, composeNew])

  const activeConvo = useMemo(
    () => (composeNew ? null : conversations.find(c => c.key === selectedKey) || null),
    [composeNew, conversations, selectedKey],
  )

  const lineOptions = useMemo(
    () =>
      lines.map(l => {
        const staleLocal = l.source === 'local' && l.enabled === false
        const isHosted = isDesktopHostOnlyLine(l)
        const presence = String(l.presence_state || '').trim().toLowerCase()
        const isConflict = isHosted && presence === 'conflict'
        const isOffline = presence === 'offline'
        const smsReady = isHosted
          ? (!isConflict && !isOffline && Boolean(l.sms_ready || l.vowifi_sms))
          : (!isOffline && Boolean(l.vowifi_sms || l.cellular_sms))
        return {
          value: desktopLineSelectionKey(l),
          title: l.name || l.line_id,
          phone: l.msisdn || '',
          iccid: l.card_id || '',
          keywords: [l.host_label, l.host_agent_id, l.execution_mode, l.management].filter(Boolean),
          status: staleLocal
            ? '旧卡会话（已停用）'
            : isConflict
              ? '重复卡冲突'
              : isOffline
                ? (isHosted ? '宿主机离线' : '离线')
                : (smsReady ? '短信就绪' : (l.blocking_reason || '未就绪')),
          statusTone: (staleLocal || isConflict) ? 'error' : (smsReady ? 'ready' : 'warning'),
          badges: [
            isHosted ? desktopHostedBadge(l) : (l.source === 'local' ? '本机' : 'Core'),
            isHosted ? 'Host-only' : '',
            staleLocal ? '已停用' : '',
            !staleLocal && (l.vowifi_sms || (isHosted && l.sms_ready)) ? 'VoWiFi' : '',
            !isHosted && l.cellular_sms ? '4G' : '',
          ].filter(Boolean),
          raw: l,
        }
      }),
    [lines],
  )

  const lineLookup = useMemo(() => {
    const map = new Map()
    for (const l of lines) {
      map.set(`${l.source}:${l.line_id}`, l)
    }
    return map
  }, [lines])

  useEffect(() => {
    if (!lineOptions.length) return
    // Never silently adopt a replacement SIM once a compose draft already holds a
    // bound line selection key; only auto-pick when no line has been chosen yet.
    if (composeLineKey) return
    const best =
      lineOptions.find(o => o.raw.enabled !== false && o.statusTone === 'ready')
      || lineOptions.find(o => o.raw.enabled !== false)
      || lineOptions[0]
    if (best) setComposeLineKey(best.value)
  }, [lineOptions, composeLineKey])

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
    try {
      await bridge.request('/messages/send', {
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
      if (composeNew) setComposeNew(false)
      notify?.(`短信已提交发送至 ${recipient}`)
    } catch (err) {
      notify?.(formatDesktopPolicyError(err, t) || '短信发送失败', 'error')
    } finally {
      setSending(false)
    }
  }

  async function handleDeleteThread() {
    if (!activeConvo || activeConvo.source !== 'core') return
    const ok = await dialogs.confirm(`确认删除与 ${activeConvo.peer} 的全部 Core 短信记录吗？此操作不可撤销。`)
    if (!ok) return
    try {
      await bridge.request('/messages/delete', {
        body: {
          line_id: activeConvo.line_id,
          transport: activeConvo.transport,
          peer: activeConvo.peer,
          all: true,
        },
      })
      notify?.('会话已删除')
    } catch (err) {
      notify?.(err.message || '删除会话失败', 'error')
    }
  }

  return (
    <div className="dt-messages-shell">
      {/* Left pane: searchable conversation list */}
      <div className="dt-convo-pane">
        <div className="dt-convo-head">
          <div className="dt-row-between">
            <strong>短信会话 ({conversations.length})</strong>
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
                  if (!draftBody.trim() && !composeRecipient.trim() && !lineOptions.some(o => o.value === composeLineKey)) {
                    const best =
                      lineOptions.find(o => o.raw.enabled !== false && o.statusTone === 'ready')
                      || lineOptions.find(o => o.raw.enabled !== false)
                      || lineOptions[0]
                    setComposeLineKey(best ? best.value : '')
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
            placeholder="搜索联系人、正文或 ICCID…"
          />
        </div>

        <div className="dt-convo-list">
          {filteredConversations.length === 0 ? (
            <div className="u-note">暂无短信会话。点击右上角“+ 新短信”或等待新短信到达。</div>
          ) : (
            filteredConversations.map(cv => (
              <button
                key={cv.key}
                type="button"
                className={`dt-convo-card ${!composeNew && selectedKey === cv.key ? 'active' : ''}`}
                onClick={() => handleSelectConvo(cv)}
              >
                <div className="dt-row-between">
                  <b style={{ fontSize: 13.5, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{cv.peer}</b>
                  {cv.unread > 0 && <span className="dt-nav-badge">{cv.unread}</span>}
                </div>
                <div className="dt-row" style={{ gap: 5 }}>
                  <span className="dt-pill" style={{ padding: '1px 6px', fontSize: 10.5 }}>
                    {(() => {
                      const matched = lineLookup.get(`${cv.source}:${cv.line_id}`)
                      if (isDesktopHostOnlyLine(matched)) return desktopHostedBadge(matched)
                      return cv.source === 'local' ? '本机' : 'Core'
                    })()}
                  </span>
                  <span className="dt-pill" style={{ padding: '1px 6px', fontSize: 10.5 }}>{cv.transport || 'vowifi'}</span>
                  <span style={{ fontSize: 11, color: 'var(--text-mute)', marginLeft: 'auto' }}>
                    {cv.last_at ? new Date(cv.last_at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : ''}
                  </span>
                </div>
                <div className="dt-convo-preview">{cv.preview || '（空消息）'}</div>
              </button>
            ))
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
                  <RichSelect options={lineOptions} value={composeLineKey} onChange={setComposeLineKey} />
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
              <div style={{ minWidth: 0 }}>
                <div className="dt-row" style={{ gap: 8 }}>
                  <strong style={{ fontSize: 15 }}>{activeConvo.peer}</strong>
                  <span className="dt-pill">
                    {(() => {
                      const matched = lineLookup.get(`${activeConvo.source}:${activeConvo.line_id}`)
                      if (isDesktopHostOnlyLine(matched)) return desktopHostedBadge(matched)
                      return activeConvo.source === 'local' ? '本机 VoWiFi' : 'Core 托管'
                    })()}
                  </span>
                  <span className="dt-pill">{activeConvo.transport}</span>
                </div>
                <div style={{ fontSize: 12, color: 'var(--text-dim)', marginTop: 2 }}>
                  线路：{activeConvo.line_id}
                  {activeConvo.card_id ? ` · ICCID ${formatMiddleEllipsis(activeConvo.card_id, 6, 4)}` : ''}
                </div>
              </div>
              <div className="dt-row">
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
                  return (
                    <div key={msg.event_id || `${msg.message_id}-${ts}`} className={`dt-bubble-row ${isOut ? 'out' : 'in'}`}>
                      <div className="dt-bubble">{msg.body}</div>
                      {otp && (
                        <button type="button" className="dt-otp-pill" onClick={() => handleCopyOTP(otp)}>
                          复制验证码 {otp}
                        </button>
                      )}
                      <div className="dt-bubble-meta">
                        <span>{ts ? new Date(ts).toLocaleString() : ''}</span>
                        {isOut && msg.state && <span>{msg.state}</span>}
                        {msg.error && <span style={{ color: '#dc2626' }}>{msg.error}</span>}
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
            <div className="u-empty">
              <h3>选择一个会话开始查看短信</h3>
              <p>所有远程 Core 与本机独占读卡器的短信将实时同步到此，并自动高亮验证码。</p>
            </div>
          </div>
        )}

        <div className="dt-chat-composer">
          {composeNew && sendOnlyBanner && (
            <div className="dt-pill warn" data-banner="desktop-send-only-sms" style={{ borderRadius: 10, marginBottom: 8, whiteSpace: 'normal' }}>
              {t('Send-only SMS: inbound SMS reading is not granted by the line owner.')}
            </div>
          )}
          {sendBlockReason && (
            <div className="dt-pill err" style={{ borderRadius: 10, marginBottom: 8, whiteSpace: 'normal' }}>
              {sendBlockReason}
            </div>
          )}
          <div className="dt-row">
            <textarea
              rows={2}
              style={{ flex: 1, resize: 'none' }}
              value={draftBody}
              disabled={sending || Boolean(sendBlockReason)}
              onChange={e => setDraftBody(e.target.value)}
              onKeyDown={e => {
                if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
                  e.preventDefault()
                  handleSend()
                }
              }}
              placeholder={sendBlockReason ? '当前线路不可发送短信…' : (composeNew ? '输入短信内容（Ctrl+Enter 发送）…' : (activeConvo ? `回复 ${activeConvo.peer}（Ctrl+Enter 发送）…` : '先选择会话或新建短信…'))}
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
