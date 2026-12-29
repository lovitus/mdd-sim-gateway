import RuntimeHealth from '../../components/RuntimeHealth.jsx'
import { registrationOutcomeMessage } from '../../runtimeHealth.js'
import { dialogs } from '../../dialogs.js'
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { api } from '../api.js'
import { hostedLineLabel, isHostedLine, isHostOnlyLine, isPhoneLinkHostedLine } from '../../goV1Adapter.js'
import { isMemberRole, isSendOnlySMSLine, resolveLineCapabilities } from '../accessControl.js'
import { useI18n } from '../i18n.jsx'
import MyUsagePanel from './MyUsagePanel.jsx'
import SimConfig from './SimConfig.jsx'
import VowifiHistory from './VowifiHistory.jsx'
import AllowancePanel from './AllowancePanel.jsx'
import { saveReaderIMEI, readerIMEIBinding } from '../hardwareAdapter.js'
import { useReaderIMEI } from '../useReaderIMEI.js'
import { buildRichLineOption, compactReaderName, formatMiddleEllipsis, lineCallReadinessStatus, intentionalLineStop, unavailableCellularLabel, lineFailureReasons } from '../linePresentation.js'
import RichSelect from './RichSelect.jsx'
import InfoPopover from './InfoPopover.jsx'
import AgentFleetPanel from './AgentFleetPanel.jsx'
import { CountryExitControl, countryName } from './EgressSettingsView.jsx'

const CAP_STATES = ['off', 'starting', 'on', 'stopping', 'degraded', 'error', 'unsupported']

function normalizeState(value, desired) {
  const raw = typeof value === 'object' ? (value.actual || value.state) : value
  const state = String(raw || (desired ? 'starting' : 'off')).toLowerCase()
  return CAP_STATES.includes(state) ? state : (['ok', 'working', 'registered', 'connected', 'active'].includes(state) ? 'on' : 'off')
}

export function capability(device, key) {
  const cap = device?.capabilities?.[key] || device?.[key] || {}
  const desired = typeof cap === 'object' ? !!(cap.desired ?? cap.enabled) : !!cap
  return { desired, actual: normalizeState(cap, desired), reason: cap.reason || cap.error || '', available: cap.available !== false }
}

function supportsCellular(device) {
  return device?.device_type !== 'reader' && capability(device, 'cellular').actual !== 'unsupported'
}

function exitNodeLabel(device, t) {
  // The node picker lives on the settings page. Showing the running node here without saying
  // it disagrees with the pinned one reads as "my setting was ignored".
  const exit = device?.egress || {}
  if (!exit.node) return t('Not connected')
  if (!exit.pinned_node || exit.pinned_node === exit.node) return exit.node
  return t('{node} (not your pinned {pinned})', { node: exit.node, pinned: exit.pinned_node })
}

const REGIONAL_FLAG_PAIR = /([\u{1F1E6}-\u{1F1FF}]{2})/gu

function isRegionalFlag(value) {
  const points = [...String(value || '')]
  if (points.length !== 2) return false
  const codes = points.map(point => point.codePointAt(0))
  return codes.every(code => code >= 0x1F1E6 && code <= 0x1F1FF)
}

export function ProxyNodeName({ text }) {
  return <>{String(text || '').split(REGIONAL_FLAG_PAIR).map((part, index) => {
    return isRegionalFlag(part)
      ? <span key={`flag-${index}`} className="u-proxy-node-flag">{part}</span>
      : <React.Fragment key={`text-${index}`}>{part}</React.Fragment>
  })}</>
}

// Stating the mismatch without the cause reads as an unexplained override, so give the event
// that actually moved the exit: when it happened, and what the line was failing with.
export function exitChangeReason(exit, t, language) {
  const change = exit?.last_change
  if (!change?.ts) return ''
  const at = new Date(change.ts * 1000).toLocaleString(language === 'zh' ? 'zh-CN' : 'en-GB',
    { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })
  const why = String(change.reason || '').startsWith('health-freeze:')
    ? t('the line failed ({code})', { code: String(change.reason).split(':')[1] })
    : (change.reason || t('an automatic selection'))
  const cooldown = exit.pinned_cooldown_seconds
  return t('Moved at {at}: {why}.', { at, why })
    + (cooldown ? ' ' + t('Your pinned node is held back for another {minutes} min.',
      { minutes: Math.ceil(cooldown / 60) }) : '')
}

export function Badge({ state = 'off', children }) {
  const { t } = useI18n()
  return <span className={`u-badge cap-${state}`}><span className="u-dot" />{children || t(`cap.${state}`)}</span>
}

export function LineVerificationPanel({ instances, cards = [], devices = [], agents = [], callCoordinator, setSelected, setView, showToast }) {
  const { t, language } = useI18n()
  const usable = (instances || []).filter(item => item?.id != null)
  const [selectedId, setSelectedId] = useState('')
  const [facts, setFacts] = useState(null)
  const [running, setRunning] = useState('')
  const [error, setError] = useState('')
  const [stabilityTarget, setStabilityTarget] = useState('')
  const [stabilitySeconds, setStabilitySeconds] = useState(50)
  const [stabilityResult, setStabilityResult] = useState(null)
  const factsRequest = useRef(0)
  const factsLine = useRef(selectedId)
  factsLine.current = selectedId
  useEffect(() => {
    if (!selectedId && usable[0]) setSelectedId(String(usable[0].id))
  }, [selectedId, usable])
  const selected = usable.find(item => String(item.id) === String(selectedId))
  const loadFacts = async (passive = false) => {
    if (!selectedId) return
    const request = ++factsRequest.current
    const current = () => factsLine.current === selectedId && factsRequest.current === request
    setError(''); setRunning(passive ? 'passive' : 'refresh')
    try {
      const result = passive ? await api.verifyLinePassive(selectedId) : await api.lineFacts(selectedId)
      if (current()) setFacts(result)
    } catch (e) { if (current()) setError(e.message) } finally { if (current()) setRunning('') }
  }
  useEffect(() => {
    setFacts(null); setStabilityResult(null)
    if (selectedId) void loadFacts(false)
    return () => { ++factsRequest.current; callCoordinator?.cancelMediaTest?.() }
  }, [selectedId])
  const testMedia = async () => {
    if (!selectedId) return
    setError(''); setRunning('media')
    try {
      if (!callCoordinator?.verifyMedia) throw new Error('Browser media coordinator is unavailable')
      const result=await callCoordinator.verifyMedia(selectedId)
      if(result?.cancelled)return
      await loadFacts(false)
      showToast(language === 'zh' ? '无收费浏览器 WSS 双向 PCM 测试通过。' : 'No-charge browser WSS two-way PCM test passed.')
    } catch (e) { setError(e.message) } finally { setRunning('') }
  }
  const testEgress = async () => {
    const country = String(selected?.proxy_country || facts?.egress?.country || '').toLowerCase()
    if (!country) { setError(language === 'zh' ? '该线路未配置国家出口。' : 'This line has no country exit.') ; return }
    setError(''); setRunning('egress')
    try {
      const result = await api.testEgress(country)
      setFacts(current => ({ ...current, egress: result }))
      showToast(language === 'zh' ? '出口 UDP 探测完成；请同时查看下方原始结果。' : 'Egress UDP probe completed; inspect the raw result below.')
    } catch (e) { setError(e.message) } finally { setRunning('') }
  }
  const openCalls = () => {
    if (!selected) return
    setSelected?.(String(selected.id)); setView?.('calls')
  }
  const manualRegister = async () => {
    if (!selectedId) return
    const text = language === 'zh'
      ? '仅在没有活动通话时发送一次 IMS REGISTER；不会拨号或发短信。继续吗？'
      : 'Send one IMS REGISTER only when the line is proven idle? This does not dial or send SMS.'
    if (!(await dialogs.confirm(text))) return
    setError(''); setRunning('register')
    try {
      const result = await api.register(selectedId)
      await loadFacts(true)
      showToast(registrationOutcomeMessage(result, language))
    } catch (e) { setError(e.message) } finally { setRunning('') }
  }
  const testStability = async () => {
    if (!selectedId) return
    if(selected?.operations?.vowifi_call?.ready!==true){setError(language==='zh'?'当前线路 VoWiFi 通话不可用。':'VoWiFi calling is unavailable for this line.');return}
    const target = String(stabilityTarget || '').replace(/[\s().-]/g, '')
    if (!/^(?:\d{2,6}|\+[1-9]\d{6,14})$/.test(target)) {
      setError(language === 'zh' ? '请输入短号或带 + 国家码的国际号码。' : 'Enter a service short code or an international number.'); return
    }
    const seconds = Math.max(10, Math.min(300, Number(stabilitySeconds) || 50))
    const confirmText = language === 'zh'
      ? `将通过当前线路 VoWiFi 拨打 ${target}，接通后最多测试 ${seconds} 秒，可能产生费用。系统会挂断该通话，并核对持久通话记录和线路空闲状态。继续吗？`
      : `Call ${target} through VoWiFi for up to ${seconds}s after answer? Charges may apply. The exact call will hang up, and durable call history plus line idle state will be verified. Continue?`
    if (!(await dialogs.confirm(confirmText))) return
    setError(''); setStabilityResult(null); setRunning('stability')
    try {
      if (!callCoordinator?.runStabilityTest) throw new Error('Browser call coordinator is unavailable')
      const result = await callCoordinator.runStabilityTest(selectedId, target, seconds)
      setStabilityResult(result)
      setFacts(result.facts || null)
      if (result.passed) showToast(language === 'zh' ? '通话稳定测试通过，已核对本次通话终态和线路空闲。' : 'Call stability test passed; exact call termination and line idle verified.')
      else setError(result.reason || (language === 'zh' ? '通话未达到请求的稳定时长，本次通话已结束且线路空闲。' : 'Call did not reach the requested stability duration; the exact call has ended and the line is idle.'))
    } catch (e) { setError(e.message) } finally { setRunning('') }
  }
  const entries = Object.entries(facts?.facts || {})
  const retryRecovery = async () => {
    const current = facts?.recovery
    if (!current?.selection || current.selection.attempts < 5 || !!running) return
    if (!(await dialogs.confirm(language === 'zh' ? '重试同一个节点恢复请求一次？这可能继续切换出口；不会创建新的请求身份或清除未确认的保护。' : 'Retry the original exit recovery request once? It may continue switching the exit; unresolved protection will not be cleared.'))) return
    const forId = selectedId
    setRunning('recovery'); setError('')
    try {
      const result = await api.retryExitRecovery(forId,current.revision,current.selection.failure_id)
      if (factsLine.current === forId) setFacts(previous => ({...previous,recovery:result}))
    } catch (error) {if(factsLine.current === forId)setError(error.message)}
    finally {if(factsLine.current === forId)setRunning('')}
  }
  const stateText = { ready: language === 'zh' ? '就绪' : 'Ready', degraded: language === 'zh' ? '异常' : 'Degraded', blocked: language === 'zh' ? '被阻断' : 'Blocked', unknown: language === 'zh' ? '未知' : 'Unknown' }
  return <>
    <h2>{language === 'zh' ? '线路验证与排障' : 'Line verification & troubleshooting'}</h2>
    <p className="u-note">{language === 'zh'
      ? '状态不是“已注册”的同义词。卡路由、隧道、IMS、动作门槛和媒体证据保留各自的故障层级。所有按钮均为手动触发；不会自动拨号或发送短信。'
      : 'Registered is not a health verdict. Card route, tunnel, IMS, action boundaries and media evidence retain their own fault layers. Every action is manual; it never auto-dials or sends SMS.'}</p>
    <div className="u-form-grid"><div><label>{language === 'zh' ? '线路' : 'Line'}</label><RichSelect
      ariaLabel={language === 'zh' ? '线路' : 'Line'}
      value={selectedId}
      options={usable.map(item => buildRichLineOption(item, { cards, devices, agents, callCoordinator, translate: t }))}
      onChange={val => setSelectedId(val)}
    /></div></div>
    <div className="u-action-grid" style={{ marginTop: 12 }}>
      <button className="btn btn-ghost" disabled={!selectedId || !!running} onClick={() => loadFacts(false)}>{running === 'refresh' ? (language === 'zh' ? '读取中…' : 'Reading…') : (language === 'zh' ? '刷新事实快照' : 'Refresh facts')}</button>
      <button className="btn btn-ghost" disabled={!selectedId || !!running} onClick={() => loadFacts(true)}>{running === 'passive' ? (language === 'zh' ? '采样中…' : 'Sampling…') : (language === 'zh' ? '无收费端到端采样' : 'No-charge passive sample')}</button>
      <button className="btn btn-ghost" disabled={!selectedId || !!running} onClick={testMedia}>{running === 'media' ? (language === 'zh' ? '媒体测试中…' : 'Testing media…') : (language === 'zh' ? '浏览器 WSS 双向 PCM 测试' : 'Browser WSS PCM test')}</button>
      <button className="btn btn-ghost" disabled={!selectedId || !!running} onClick={testEgress}>{running === 'egress' ? (language === 'zh' ? '检测出口…' : 'Testing egress…') : (language === 'zh' ? '出口 UDP 诊断' : 'Egress UDP diagnostic')}</button>
      <button className="btn btn-ghost" disabled={!selectedId || !!running} onClick={manualRegister}>{running === 'register' ? (language === 'zh' ? '提交中…' : 'Submitting…') : (language === 'zh' ? '人工 IMS 重新注册（空闲线路）' : 'Manual IMS re-register (idle line)')}</button>
      <button className="btn btn-ghost" disabled={!selectedId} onClick={openCalls}>{language === 'zh' ? '打开普通通话页' : 'Open regular Calls page'}</button>
    </div>
    <p className="u-hint">{language === 'zh'
      ? '通话稳定测试由用户明确输入号码并确认后才开始；它复用正常浏览器 VoWiFi 外呼，接通后定时挂断，并核对本次通话记录和线路空闲。健康轮询永不自动拨号。'
      : 'The stability test starts only after you enter and confirm a target. It reuses normal browser VoWiFi calling, hangs up on a timer after answer, then verifies the exact call record and line idle. Health polling never dials.'}</p>
    <div className="u-form-grid"><div><label>{language === 'zh' ? '稳定测试号码（收费）' : 'Stability-test number (chargeable)'}</label><input value={stabilityTarget} onChange={e => setStabilityTarget(e.target.value)} placeholder={language === 'zh' ? '短号或 + 国家码号码' : 'Service code or + country number'} /></div><div><label>{language === 'zh' ? '接通后测试秒数（10–300）' : 'Seconds after answer (10–300)'}</label><input type="number" min="10" max="300" value={stabilitySeconds} onChange={e => setStabilitySeconds(e.target.value)} /></div></div>
    <button className="btn btn-primary" disabled={!selectedId || !!running || selected?.operations?.vowifi_call?.ready!==true} onClick={testStability}>{running === 'stability' ? (language === 'zh' ? '通话稳定测试中…' : 'Running stability test…') : (language === 'zh' ? '开始人工通话稳定测试' : 'Start manual call stability test')}</button>
    <p className="u-hint">{language === 'zh' ? '人工 IMS 重新注册会先由服务端核实当前线路没有活动通话；恢复记录身份不明、当前世代恢复中或有通话时会拒绝，不提供“清空 fence”按钮。' : 'Manual IMS re-registration first proves that the line has no active call. It is refused for an unknown/current recovery owner or a live call; there is intentionally no clear-fence button.'}</p>
    {error && <p className="u-error">{error}</p>}
    {facts && <>
      <div className="u-detail"><span>{language === 'zh' ? '汇总结论' : 'Summary'}</span><b>{stateText[facts.summary?.state] || facts.summary?.state || '—'} · {facts.summary?.code || '—'}</b></div>
      <div className="u-detail"><span>{language === 'zh' ? 'Provider 世代' : 'Provider generation'}</span><b className="mono">{facts.generation?.engine_run_id || '—'}</b></div>
      {facts.provider_error && <p className="u-error">{facts.provider_error}</p>}
      {facts.recovery_error && <p className="u-note">{facts.recovery_error}</p>}
      {facts.recovery && <>
        <div className="u-detail"><span>{language === 'zh' ? '恢复策略' : 'Recovery policy'}</span><b>{facts.recovery.given_up ? (language === 'zh' ? '已暂停（节点锁定）' : 'Paused (locked node)') : facts.recovery.exhausted ? (language === 'zh' ? '慢速重试' : 'Slow retry') : facts.recovery.decision || '—'}</b></div>
        <div className="u-detail"><span>{language === 'zh' ? '已记录失败 / 已尝试节点' : 'Recorded failures / tried nodes'}</span><b>{facts.recovery.failures} / {facts.recovery.tried_count}</b></div>
        {facts.recovery.selection && <>
          <div className="u-detail"><span>{language === 'zh' ? '出口恢复请求' : 'Exit recovery request'}</span><b>{facts.recovery.selection.state} · {facts.recovery.selection.code}</b></div>
          <div className="u-detail"><span>{facts.recovery.selection.from_node}</span><b>{facts.recovery.selection.to_node}</b></div>
          <div className="u-detail"><span>{language === 'zh' ? '请求次数' : 'Request attempts'}</span><b>{facts.recovery.selection.attempts}</b></div>
          {facts.recovery.selection.state === 'unknown' && facts.recovery.selection.attempts >= 5 && <button className="btn btn-ghost" disabled={!!running} onClick={retryRecovery}>{language === 'zh' ? '重试原恢复请求一次' : 'Retry original recovery once'}</button>}
        </>}
      </>}
      {[["requests_sent", "IKE 实际请求", "IKE requests sent"], ["response_datagrams", "IKE 响应数据包", "IKE response datagrams"], ["response_timeouts", "IKE 等待响应超时", "IKE response timeouts"]].map(([key, zh, en]) => <div className="u-detail" key={key}><span>{language === 'zh' ? zh : en}</span><b>{facts.provider?.runtime?.ike?.[key] ?? '—'}</b></div>)}
      <div className="u-detail"><span>{language === 'zh' ? '状态样本年龄' : 'Status sample age'}</span><b>{facts.status_source?.age_seconds == null ? '—' : `${facts.status_source.age_seconds}s`}</b></div>
      {entries.map(([name, fact]) => <div className="u-detail" key={name}><span>{name}</span><b><Badge state={fact.state === 'ready' ? 'on' : fact.state === 'blocked' ? 'error' : fact.state === 'degraded' ? 'degraded' : 'off'}>{stateText[fact.state] || fact.state}</Badge> <code>{fact.code}</code></b></div>)}
      {!!facts.summary?.blockers?.length && <p className="u-error">{language === 'zh' ? '当前阻断来源：' : 'Current action blockers: '}{facts.summary.blockers.join(', ')}</p>}
      {!!facts.summary?.unknown?.length && <p className="u-note">{language === 'zh' ? '尚未取得证据：' : 'Evidence not yet collected: '}{facts.summary.unknown.join(', ')}</p>}
      <details><summary>{language === 'zh' ? '完整线路证据（用于人工排障）' : 'Complete line evidence (manual troubleshooting)'}</summary><pre className="mono" style={{ whiteSpace: 'pre-wrap' }}>{JSON.stringify(facts, null, 2)}</pre></details>
      {facts.egress && <details><summary>{language === 'zh' ? '出口探测原始结果' : 'Raw egress result'}</summary><pre className="mono" style={{ whiteSpace: 'pre-wrap' }}>{JSON.stringify(facts.egress, null, 2)}</pre></details>}
    </>}
    {stabilityResult && <details open><summary>{language === 'zh' ? '最近通话稳定测试证据' : 'Latest call stability evidence'}</summary><pre className="mono" style={{ whiteSpace: 'pre-wrap' }}>{JSON.stringify(stabilityResult, null, 2)}</pre></details>}
  </>
}

// A modem can be registered, expose every command and still be unable to submit an SMS
// because its firmware baseline never enabled IMS. Without this the operator only sees an
// unspecified send failure and has no way to tell a firmware precondition from a defect.
function FirmwareAdvice({ advice }) {
  const { language } = useI18n()
  const isZh = language === 'zh'
  const state = String(advice?.state || '')
  if (!state || state === 'verified') return null
  const label = state === 'action_required' ? (isZh ? '固件基线需要处理' : 'Firmware baseline needs attention')
    : state === 'unknown' ? (isZh ? '固件基线未收录' : 'Firmware baseline not recorded')
      : (isZh ? '未上报固件版本' : 'Firmware version not reported')
  return <div className="u-note" style={{ marginTop: 12 }}>
    <Badge state={state === 'action_required' ? 'degraded' : 'unsupported'}>{label}</Badge>
    <p style={{ margin: '6px 0 0' }}>{advice.reason}</p>
    {!!advice.recommended && <p style={{ margin: '4px 0 0' }}>{isZh ? '已验收基线' : 'Accepted baseline'}: {advice.recommended}</p>}
    {!!advice.doc && <p style={{ margin: '4px 0 0' }}>{isZh ? '升级手册' : 'Upgrade procedure'}: {advice.doc}</p>}
    {!!advice.requires_service && <p style={{ margin: '4px 0 0' }}>{isZh
      ? '本网关只检测固件，不会下载或刷写。跨基线升级必须按手册人工停机执行，或更换硬件。'
      : 'This gateway only detects firmware; it never downloads or flashes. A cross-baseline upgrade must follow the documented attended procedure, or the hardware must be replaced.'}</p>}
  </div>
}

// The SMS centre and a known-deficient baseline are the two submit preconditions the page
// cannot infer. Keep them visible even when the capability itself reports ready, because a
// driver can report `sms_ready` while every submit is still rejected.
function SmsAdvisory({ device, refreshDevices, showToast }) {
  const { language } = useI18n()
  const isZh = language === 'zh'
  const [busy, setBusy] = useState('')
  const commandBusy = useRef(false)
  const mounted = useRef(true)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false } }, [])
  const recoveryKey = `mdd_modem_recovery_${device.id}_${device.sim?.iccid || ''}`
  const [receipt, setReceipt] = useState(() => {
    try {
      const saved = JSON.parse(localStorage.getItem(recoveryKey) || 'null')
      if (saved && (typeof saved.operation_id !== 'string' || !saved.operation_id || typeof saved.state !== 'string')) throw new Error('invalid recovery record')
      return saved
    }
    catch { return {state:'unknown',code:'recovery_record_unreadable'} }
  })
  const retainReceipt = (value, begin = false) => {
    const current = JSON.parse(localStorage.getItem(recoveryKey) || 'null')
    const ownKey = `${recoveryKey}:${value.operation_id}`
    const prior = JSON.parse(localStorage.getItem(ownKey) || 'null')
    // Status readback can precede the original POST response. Never regress a
    // known terminal receipt or let that response replace a newer operation.
    const next = prior && ['succeeded','failed','reconciled'].includes(prior.state) ? prior : value
    localStorage.setItem(ownKey, JSON.stringify(next))
    if (begin || current?.operation_id === value.operation_id) {
      localStorage.setItem(recoveryKey, JSON.stringify(next))
      if (mounted.current) setReceipt(next)
    }
  }
  const diagnostics = device?.sms_diagnostics
  const advisory = diagnostics?.advisory || []
  const recovery = diagnostics?.recovery || {}
  const refresh = recovery.refresh || {}
  const restart = recovery.soft_restart || {}
  if (!receipt && (!diagnostics || (!advisory.length && !diagnostics.service_center && !refresh.recommended && !restart.recommended))) return null
  const run = async (kind) => {
    if (commandBusy.current) return
    if (kind === 'restart' && receipt && !['accepted','succeeded','failed','reconciled'].includes(receipt.state)) {
      showToast?.(isZh ? '请先读取原操作状态；未知结果不能自动重启' : 'Read the original operation first; an unknown outcome must not be retried')
      return
    }
    commandBusy.current = true
    const confirmed = structuredClone(device)
    let operation = ''
    setBusy(kind)
    try {
      if (kind === 'restart' && !(await dialogs.confirm(isZh
        ? '软重启会短暂中断该模块的数据、短信和通话。继续吗？'
        : 'Soft restart briefly interrupts this modem\'s data, SMS and calls. Continue?'))) return
      operation = kind === 'restart' ? crypto.randomUUID() : ''
      if (operation) {
        const current = JSON.parse(localStorage.getItem(recoveryKey) || 'null')
        if (current && !['accepted','succeeded','failed','reconciled'].includes(current.state)) throw new Error('recovery_requires_reconciliation')
        retainReceipt({operation_id:operation,state:'unknown'}, true)
      }
      const result = kind === 'restart'
        ? await api.softRestartDevice(confirmed.id, confirmed, operation)
        : await api.refreshDeviceSms(device.id)
      if (kind === 'restart') retainReceipt({...result,operation_id:operation})
      if (mounted.current) showToast?.(kind === 'restart'
        ? (result.state === 'accepted'
          ? (isZh ? 'Agent 已接受模块恢复；实际恢复状态仍需读回' : 'Agent accepted recovery; readback is still required')
          : (isZh ? '模块恢复结果未知，请读取原操作状态，不要重复重启' : 'Recovery outcome unknown; read the original operation instead of restarting again'))
        : (isZh ? `短信配置已刷新${result.service_center ? `：${result.service_center}` : ''}` : 'SMS configuration refreshed'))
      setTimeout(() => refreshDevices?.(), kind === 'restart' ? 5000 : 500)
    } catch (error) {
      // Only explicit pre-dispatch rejection proves that a fresh operation did
      // not run. Network/parse/record failures keep the original unknown receipt.
      if (operation && (error.not_dispatched || ['device_confirmation_changed','invalid_modem_recovery_request',
        'modem_recovery_target_unavailable','modem_recovery_target_ambiguous'].includes(error.code))) {
        try { retainReceipt({operation_id:operation,state:'failed',code:error.code || error.message}) } catch {}
      }
      if (mounted.current) showToast?.(error.message)
    } finally { commandBusy.current = false; if (mounted.current) setBusy('') }
  }
  return <div className="u-note" style={{ marginTop: 8 }}>
    {receipt && <div role="status"><p>{receipt.state} · <code>{receipt.operation_id}</code>{receipt.code ? ` · ${receipt.code}` : ''}</p><button className="btn btn-ghost" disabled={!!busy || !receipt.operation_id} onClick={async () => {
      if (commandBusy.current) return
      commandBusy.current = true; setBusy('receipt')
      const original = receipt.operation_id
      try { const result = await api.operationStatus(original); if (result.operation_id !== original) throw new Error('recovery_operation_identity_changed'); retainReceipt(result) }
      catch (error) { if (mounted.current) showToast?.(error.message) }
      finally { commandBusy.current = false; if (mounted.current) setBusy('') }
    }}>{isZh ? '读取原操作状态' : 'Read original operation'}</button></div>}
    <div>{isZh ? '短信中心' : 'SMS centre'}: <b>{diagnostics?.service_center || (isZh ? '未上报' : 'not reported')}</b></div>
    {advisory.map((item, index) => <p key={index} style={{ margin: '4px 0 0' }}>{item}</p>)}
    {!!refresh.recommended && <><p style={{ margin: '4px 0 0' }}>{refresh.reason}</p>
      <button className="btn btn-ghost" disabled={!!busy} onClick={() => run('refresh')}>{busy === 'refresh' ? (isZh ? '刷新中…' : 'Refreshing…') : (isZh ? '刷新短信配置' : 'Refresh SMS configuration')}</button></>}
    {!!restart.available && !!restart.recommended && <button className="btn btn-ghost" disabled={!!busy} onClick={() => run('restart')} style={{ marginLeft: 8 }}>{busy === 'restart' ? (isZh ? '正在重启…' : 'Restarting…') : (isZh ? '软重启模块' : 'Soft restart modem')}</button>}
  </div>
}

export function Empty({ title, detail }) {
  return <div className="u-empty"><div className="u-empty-icon">◇</div><h3>{title}</h3><p>{detail}</p></div>
}

function LineActivity({ device, compact = false }) {
  const { t } = useI18n()
  const status = device?.status
  const factSummary = device?.facts?.summary || null
  if (!status) return null
  // ``status`` is the VoWiFi engine state, not an overall modem state. Windows MBN owns the
  // EC20 SIM, so VoWiFi is unsupported while 4G data and SMS remain fully usable. Hiding this
  // unrelated STOPPED panel prevents a healthy cellular modem from looking globally stopped.
  if (device?.remote_modem && capability(device, 'vowifi').actual === 'unsupported') return null
  const activity = status.activity || {}
  const factState = String(factSummary?.state || '')
  const factCode = String(factSummary?.code || '')
  const expectedStop=intentionalLineStop(device?.facts)
  const reasons=lineFailureReasons(device)
  const current = expectedStop ? t('Stopped') : factCode || activity.current || status.label || t('Checking line status')
  const next = activity.next || ''
  const actual = expectedStop ? 'off' : factState === 'ready' ? 'on'
    : factState === 'blocked' ? 'error'
      : factState === 'degraded' ? 'degraded'
        : factState === 'unknown' ? 'starting' : capability(device, 'vowifi').actual
  const retryCount = Number(activity.retry_count || status.retry?.count || 0)
  const retryMax = Number(activity.retry_max || status.retry?.max || 0)
  return <div className={`u-line-activity ${compact ? 'compact' : ''}`}>
    <div className="u-line-activity-head"><b>{t('VoWiFi backend')}</b><Badge state={actual}>{expectedStop ? t('cap.off') : factState ? t({ready:'Ready',blocked:'Blocked',degraded:'cap.degraded',unknown:'Unknown'}[factState] || factState) : t(status.label || `cap.${actual}`)}</Badge></div>
    {!compact && factSummary && <p className="u-line-reason" style={expectedStop?{color:'var(--text-mute)'}:undefined}><b>{t('Reason')}:</b> {t(factCode)}</p>}
    {!compact && reasons.length>0 && <details style={{overflowWrap:'anywhere'}}><summary>{t('Failure details')}</summary><ul>{reasons.map(reason=><li key={reason.code}>{t(reason.code)} <code>{reason.code}</code>{reason.layers.length>0 && <small> ({reason.layers.map(layer=>t(`layer.${layer}`)).join(', ')})</small>}</li>)}</ul></details>}
    {!compact && !factSummary && status.reason && status.state !== 'OK' && <p className="u-line-reason"><b>{t('Reason')}:</b> {t(status.reason)}</p>}
    <RuntimeHealth health={device?.vowifi?.health} compact={compact} />
    <div className="u-line-step"><span>{t('Now')}</span><b>{t(current)}</b></div>
    {next && <div className="u-line-step"><span>{t('Next')}</span><b>{t(next, { seconds: activity.seconds || status.automatic_retry_in || 0 })}</b></div>}
    {!factSummary && retryMax > 0 && status.state !== 'OK' && <div className="u-line-retry">
      <div><span>{t('Recovery progress')}</span><b>{retryCount} / {retryMax}</b></div>
      <i><span style={{ width: `${Math.min(100, (retryCount / retryMax) * 100)}%` }} /></i>
    </div>}
  </div>
}

function BrowserVoiceStatus({ device, instances = [], callCoordinator, compact = false }) {
  const { t } = useI18n()
  const iid = String(device?.instance_id || '')
  if (!iid) return null
  const line = instances.find(item => String(item.id || '') === iid)
  if (!line) return null
  const readiness = lineCallReadinessStatus(line, [device], {
    coordinatorLine: callCoordinator?.line?.(iid),
  }, t)
  return <div className={`u-line-activity ${compact ? 'compact' : ''}`}>
    <div className="u-line-activity-head">
      <b>{t('Browser voice')}</b>
      <Badge state={readiness.browserVoiceReady ? 'on' : 'degraded'}>{readiness.browserVoiceLabel}</Badge>
    </div>
    {!compact && <div className="u-line-step"><span>{t('VoWiFi backend')}</span><b>{readiness.imsLabel}</b></div>}
  </div>
}

function LogicalChannels({ value }) {
  const { t } = useI18n()
  if (!value) return null
  return <><div className="u-detail"><span>{t('SIM logical channels')}</span><b>{t('{used} / {total} allocated', { used: value.allocated ?? 0, total: value.capacity ?? 3 })} · {t(`channel.status.${value.status || 'stopped'}`)}</b></div>{(value.items || []).map(item => <div className="u-detail" key={`${item.slot}-${item.channel}`}><span>{t('Logical channel {channel}', { channel: item.channel })}</span><b>{t(`channel.role.${item.role}`)}</b></div>)}{value.error && <p className="u-error">{value.error}</p>}</>
}

export function CapabilitySwitch({ device, kind, onChanged, showToast, compact = false, onNavigateToHardware, onNavigateToSim }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [submitting, setSubmitting] = useState(false)
  const [pendingTarget, setPendingTarget] = useState(null)
  const requestBusy = useRef(false)
  const binding = useReaderIMEI(kind === 'vowifi' ? device : null)
  const c = capability(device, kind)
  const isReader = device.device_type === 'reader'
  const isImeiMissing = isReader && !binding.imei
  const needsSetup = kind === 'vowifi' && device.present !== false && ((!device.instance_id && !device.runtime_intent_target) ||
    device.line_configuration?.enabled === false || device.line_configuration?.provisioning_state === 'draft')
  const stopIntent = kind === 'vowifi' && c.desired
  const pending = submitting || (['starting', 'stopping'].includes(c.actual) && !stopIntent)
  const unavailable = device.stale || (!c.available && !isImeiMissing) || c.actual === 'unsupported' || device.compatibilityOnly ||
    device.present === false || (kind === 'cellular' && capability(device, 'flight').desired)
  const title = kind === 'cellular' ? t('Allow data borrowing') : kind === 'connection' ? t('4G connection') : kind === 'flight' ? t('Flight mode') : kind === 'roaming' ? t('Allow data roaming') : t('VoWiFi / WiFi Calling')
  const canRetry = kind === 'vowifi' && c.desired && ['off', 'degraded', 'error'].includes(c.actual) && !unavailable
  const change = async (next, retry = false) => {
    if (requestBusy.current) return
    if (needsSetup && next) { onNavigateToSim?.(device.id); return }
    if (kind === 'vowifi' && next && (binding.loading || binding.error)) {
      showToast?.(binding.error || t('Reading…')); return
    }
    if (kind === 'vowifi' && next && isImeiMissing) {
      showToast?.(isZh ? '该读卡器尚未设置 IMEI，请在「硬件」标签页添加或选择已保存的 IMEI' : 'Please configure an IMEI in the Hardware tab before enabling VoWiFi')
      onNavigateToHardware?.(device.id)
      return
    }
    const impact = retry
      ? t('Retry starting this line? This saves start intent and resets the failure window; a healthy runtime is not restarted.')
      : kind === 'cellular'
      ? t('Change permission for MDD to borrow this SIM’s data? This does not connect a bearer by itself; an active lease must be stopped first.')
      : kind === 'connection'
      ? t('Change the persistent 4G data connection? This may use metered or roaming data; only MDD sockets can use the guarded bearer.')
      : t('{action} {name}? The UI will wait for the real device state.', { action: next ? t('Enable') : t('Disable'), name: title })
    requestBusy.current = true
    setSubmitting(true)
    const confirmed = structuredClone(device)
    try {
      if (!(await dialogs.confirm(impact))) return
      setPendingTarget(next)
      const field = kind === 'flight' ? 'flight_mode' : `${kind}_enabled`
      await api.patchDeviceCapabilities(confirmed.id, { [field]: next }, confirmed)
      showToast?.(t('Request accepted; waiting for device state'))
      await onChanged?.()
    } catch (e) {
      const errorDetail = e.data?.detail || {}
      const errorCode = e.code || errorDetail.code || ''
      if (kind === 'vowifi' && errorCode === 'line_disabled') {
        await onChanged?.()
        showToast?.(t('Start request saved; complete SIM setup before starting.'))
        onNavigateToSim?.(device.id)
        return
      }
      if (kind === 'vowifi' && (errorCode === 'sim_apdu_data_active' || errorCode === 'flight_mode_enabled')) {
        await onChanged?.()
        showToast?.(errorCode === 'flight_mode_enabled'
          ? t('VoWiFi intent was saved; turn off flight mode to prepare the SIM and start automatically')
          : t('VoWiFi intent was saved; turn off the persistent 4G data connection and it will start after SIM ownership is released'))
        return
      }
      if (errorCode === 'imei_binding_required') {
        showToast?.(isZh ? '该读卡器尚未设置 IMEI，请在「硬件」标签页添加或选择已保存的 IMEI' : 'Please configure an IMEI in the Hardware tab before enabling VoWiFi')
        onNavigateToHardware?.(device.id)
        return
      }
      if (errorCode === 'pin_required' || errorCode === 'pin_invalid') {
        const tries = errorDetail.tries == null ? '' : (isZh ? `，剩余 ${errorDetail.tries} 次尝试` : `; ${errorDetail.tries} attempts remain`)
        showToast?.(isZh ? `需要先在「SIM」标签页输入正确的 SIM PIN${tries}` : `Enter the correct SIM PIN in the SIM tab first${tries}`)
        onNavigateToSim?.(device.id)
        return
      }
      if (errorCode === 'no_card') {
        showToast?.(isZh ? '当前没有检测到 SIM 卡，请检查读卡器连接' : 'No SIM card is currently detected; check the reader connection')
        return
      }
      if (errorCode === 'port_conflict') {
        showToast?.(isZh ? '线路端口被其他程序占用，请使用自动端口；系统会自动选择其它可用端口' : 'A line port is in use; use Automatic port mapping so another block can be selected')
        return
      }
      showToast?.(`${t('Capability change failed')}: ${e.status === 404 ? t('Unified device control is not available on this backend') : e.message}`)
    } finally { requestBusy.current = false; setSubmitting(false); setPendingTarget(null) }
  }
  const toggle = () => change(!c.desired)
  const displayedDesired = pendingTarget == null ? c.desired : pendingTarget
  const displayedState = pendingTarget == null ? c.actual : (pendingTarget ? 'starting' : 'stopping')
  const mismatch = displayedDesired && displayedState === 'off'
    ? t('Not applied')
    : !displayedDesired && displayedState === 'on' ? t('Still running') : null
  const detail = c.actual === 'on'
    ? t(kind === 'connection' ? 'Mobile data is connected.' : kind === 'cellular' ? 'Data borrowing is allowed.' : kind === 'flight' ? 'Modem RF is disabled.' : kind === 'roaming' ? 'Mobile data may connect while roaming.' : 'Working — connected to the carrier over Wi-Fi.')
    : (c.reason ? t(c.reason) : t(`cap.help.${c.actual}`))
  return <div className={`u-capability ${compact ? 'compact' : ''}`}>
    <div><b>{title}</b><div className="u-cap-detail">{needsSetup ? t(device.line_configuration ? 'Configuration saved; open SIM to review remaining steps and enable VoWiFi' : 'Line not configured') : detail}</div></div>
    <div className="u-cap-actions">{needsSetup ? <><button className="btn btn-primary" onClick={() => onNavigateToSim?.(device.id)}>{t('Configure SIM')}</button>{stopIntent && <button className="btn btn-ghost" disabled={submitting} onClick={() => change(false)}>{t('Cancel pending start')}</button>}</> : <>{canRetry && <button className="btn btn-ghost" disabled={submitting} onClick={() => change(true, true)}>{t('Retry start')}</button>}<Badge state={displayedState}>{device.present === false ? t('Offline') : mismatch}</Badge><button className={`u-switch ${displayedDesired ? 'on' : ''}`} role="switch" aria-checked={displayedDesired}
      aria-label={title} disabled={pending || (unavailable && !c.desired)} onClick={toggle}><span /></button></>}</div>
  </div>
}

export function deviceTitle(d, index) { return compactReaderName(d.name || d.label || d.model || `Device ${index + 1}`) }
function simName(d, t) {
  if (d.sim?.presence === 'unknown') return t('SIM state unknown')
  if (d.present === false) return t('Device not connected')
  return d.sim?.present === false ? t('No SIM inserted') : compactReaderName(d.sim?.name || d.carrier || d.operator || 'SIM')
}
function carrierLabel(d, t) {
  const carrier = d.sim?.carrier || {}
  const names = []
  if (carrier.name) names.push(carrier.name)
  if (carrier.home_network && !names.some(value => value.toLowerCase() === carrier.home_network.toLowerCase())) names.push(carrier.home_network)
  const current = carrier.current_network || d.cellular?.operator || d.operator || ''
  if (current && !['--', 'unknown', 'none', 'n/a'].includes(String(current).toLowerCase()) &&
      !names.some(value => value.toLowerCase() === String(current).toLowerCase())) names.push(current)
  const name = names.join(' · ')
  return `${name || t('Unknown carrier')}${carrier.plmn ? ` (${carrier.plmn})` : ''}`
}
function deviceTypeName(d, t) { return d.device_type === 'reader' ? t('Smart-card reader') : t('Cellular modem') }
function stablePathName(d, t) {
  const path = d.stable_path || d.reader
  return path ? `USB ${compactReaderName(path)}` : t('Stable hardware path unavailable')
}
function deviceSimLine(d, t, language) {
  const name = simName(d, t)
  if (d.present === false || d.sim?.present === false || d.sim?.presence === 'unknown') return name
  const country = d.egress?.detected_country || d.egress?.country
  const number = d.sim?.number || d.number
  return [name, number, country && countryName(country, language)].filter(Boolean).join(' · ')
}
export function deviceIdentityLine(d, t) {
  if (d.sim?.presence === 'unknown') return t('SIM state unknown')
  if (d.present === false) return t('Device not connected')
  if (d.sim?.present === false) return t('No SIM inserted')
  const number = d.sim?.number || d.number
  return `${simName(d, t)} · ${number || t('SIM detected')}`
}

function formatBytes(value) {
  if (value == null || !Number.isFinite(Number(value))) return '—'
  const n = Number(value || 0)
  if (n < 1024) return `${n} B`
  if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KiB`
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(1)} MiB`
  return `${(n / 1024 ** 3).toFixed(1)} GiB`
}

const EMPTY_IMEI_DRAFT = { id: '', name: '', imei: '', notes: '' }

export function ImeiPoolPanel({ devices, instances, refreshDevices, showToast }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [pool, setPool] = useState([])
  const [bindings, setBindings] = useState({})
  const [poolSnapshot, setPoolSnapshot] = useState(null)
  const [poolError, setPoolError] = useState('')
  const [draft, setDraft] = useState(EMPTY_IMEI_DRAFT)
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState('')

  const load = useCallback(() => {
    setLoading(true)
    return api.imeiPool()
      .then(data => {
        setPool(data?.pool || [])
        setBindings(data?.bindings || {})
        setPoolSnapshot(data)
        setPoolError('')
      })
      .catch(error => { setPoolError(error.message); showToast?.(`${t('Error')}: ${error.message}`) })
      .finally(() => setLoading(false))
  }, [showToast, t])

  useEffect(() => { load() }, [load])

  const hostOnlyIccids = useMemo(() => new Set(
    (instances || [])
      .filter(inst => isHostOnlyLine(inst))
      .map(inst => String(inst.iccid || inst.card_id || '').trim())
      .filter(Boolean),
  ), [instances])

  const rows = useMemo(() => {
    const found = new Map()
    for (const inst of instances || []) {
      if (isHostOnlyLine(inst)) continue
      const iccid = String(inst.iccid || inst.card_id || '').trim()
      if (!iccid || hostOnlyIccids.has(iccid)) continue
      found.set(iccid, {
        iccid,
        label: inst.name || `Line ${inst.id}`,
        number: inst.msisdn || '',
        state: inst.status?.state || 'STOPPED',
      })
    }
    for (const device of devices || []) {
      if (isHostOnlyLine(device)) continue
      const iccid = String(device.sim?.iccid || '').trim()
      if (!iccid || hostOnlyIccids.has(iccid)) continue
      const previous = found.get(iccid) || { iccid }
      found.set(iccid, {
        ...previous,
        label: previous.label || device.sim?.name || device.name,
        number: previous.number || device.sim?.number || '',
        present: device.present === true,
      })
    }
    for (const iccid of Object.keys(bindings)) {
      if (hostOnlyIccids.has(String(iccid).trim())) continue
      if (!found.has(iccid)) found.set(iccid, { iccid, label: isZh ? '历史绑定' : 'Saved binding', state: 'STOPPED' })
    }
    return [...found.values()].sort((a, b) => String(a.label || a.iccid).localeCompare(String(b.label || b.iccid)))
  }, [devices, instances, bindings, hostOnlyIccids, isZh])

  const usedIccids = (entryId) => Object.entries(bindings)
    .filter(([, binding]) => binding.imei_id === entryId)
    .map(([iccid]) => iccid)
  const editingUsedBy = draft.id ? usedIccids(draft.id) : []
  const cleanImei = String(draft.imei || '').replace(/\D/g, '')

  const saveEntry = async () => {
    if (busy || loading || !poolSnapshot) return
    if (!draft.name.trim() || cleanImei.length !== 15) {
      showToast?.(isZh ? '请输入名称和完整的 15 位 IMEI' : 'Enter a name and a complete 15-digit IMEI')
      return
    }
    setBusy('save')
    try {
      await api.saveImeiPoolEntry({ ...draft, name: draft.name.trim(), imei: cleanImei, notes: draft.notes.trim() }, draft.snapshot || poolSnapshot)
      setDraft(EMPTY_IMEI_DRAFT)
      await load()
      showToast?.(isZh ? 'IMEI 条目已保存' : 'IMEI entry saved')
    } catch (error) { showToast?.(`${t('Error')}: ${error.message}`) }
    finally { setBusy('') }
  }

  const deleteEntry = async (entry) => {
    if (busy || loading || !poolSnapshot) return
    const used = usedIccids(entry.id)
    if (used.length) {
      showToast?.(isZh ? `该 IMEI 仍绑定 ${used.length} 张 SIM，请先解绑` : `This IMEI is still bound to ${used.length} SIM(s); unbind them first`)
      return
    }
    if (!(await dialogs.confirm(isZh ? `删除 IMEI“${entry.name}”？` : `Delete IMEI “${entry.name}”?`))) return
    setBusy(`delete:${entry.id}`)
    try {
      await api.deleteImeiPoolEntry(entry.id, poolSnapshot)
      if (draft.id === entry.id) setDraft(EMPTY_IMEI_DRAFT)
      await load()
      showToast?.(isZh ? 'IMEI 条目已删除' : 'IMEI entry deleted')
    } catch (error) { showToast?.(`${t('Error')}: ${error.message}`) }
    finally { setBusy('') }
  }

  const changeBinding = async (row, entryId) => {
    if (busy || loading || !poolSnapshot || hostOnlyIccids.has(row.iccid)) return
    const current = bindings[row.iccid]
    if (!entryId || current?.imei_id === entryId) return
    const entry = pool.find(item => item.id === entryId)
    if (!entry) return
    const running = row.state && row.state !== 'STOPPED'
    const warning = running
      ? (isZh ? '该线路正在运行。换绑会立即保存，但需要重启线路后才使用新 IMEI。继续？' : 'This line is running. The binding is saved now but takes effect after a line restart. Continue?')
      : (isZh ? `将此 SIM 绑定到“${entry.name}”？` : `Bind this SIM to “${entry.name}”?`)
    if (!(await dialogs.confirm(warning))) return
    setBusy(`bind:${row.iccid}`)
    try {
      await api.bindImeiToIccid({ iccid: row.iccid, imei_id: entry.id }, poolSnapshot)
      await Promise.all([load(), refreshDevices?.()])
      showToast?.(running
        ? (isZh ? '绑定已保存；请重启该线路使新 IMEI 生效' : 'Binding saved; restart the line to apply the new IMEI')
        : (isZh ? 'IMEI 绑定已保存' : 'IMEI binding saved'))
    } catch (error) { showToast?.(`${t('Error')}: ${error.message}`) }
    finally { setBusy('') }
  }

  const unbind = async (row) => {
    if (busy || loading || !poolSnapshot || hostOnlyIccids.has(row.iccid)) return
    if (!bindings[row.iccid]) return
    if (!(await dialogs.confirm(isZh ? '解除此 ICCID 的 IMEI 绑定？线路下次启动可能要求重新绑定。' : 'Unbind this ICCID? The line may require a new binding on its next start.'))) return
    setBusy(`unbind:${row.iccid}`)
    try {
      await api.unbindImeiFromIccid(row.iccid, poolSnapshot)
      await Promise.all([load(), refreshDevices?.()])
      showToast?.(isZh ? 'IMEI 绑定已解除' : 'IMEI binding removed')
    } catch (error) { showToast?.(`${t('Error')}: ${error.message}`) }
    finally { setBusy('') }
  }

  return <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
    <div><button className="btn btn-ghost" disabled={!!busy || loading} onClick={load}>{t('Refresh')}</button>{poolError && <p role="alert" className="u-error">{poolError}</p>}</div>
    <div className="card u-panel">
      <div className="u-hardware-intro">
        <h3>{isZh ? 'IMEI 池' : 'IMEI Pool'}</h3>
        <p>{isZh ? '集中保存设备身份，并按 ICCID 绑定。读卡器和槽位变化不会改变 SIM 的绑定。' : 'Save device identities centrally and bind them by ICCID. Reader and slot changes do not alter SIM bindings.'}</p>
      </div>
      <fieldset className="mdd-imei-editor" disabled={!!busy} style={{ border: 0, padding: 0, minWidth: 0 }}>
        <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
          <input value={draft.name} onChange={e => setDraft({ ...draft, name: e.target.value })} placeholder={isZh ? '设备名称，例如 Pixel 7 Pro' : 'Device name, e.g. Pixel 7 Pro'} />
          <input className="mono" inputMode="numeric" maxLength={18} disabled={editingUsedBy.length > 0}
            value={draft.imei} onChange={e => setDraft({ ...draft, imei: e.target.value.replace(/\D/g, '') })}
            placeholder={isZh ? '15 位 IMEI' : '15-digit IMEI'} />
          {editingUsedBy.length > 0 && <p className="u-note" style={{ margin: 0 }}>{isZh ? `正被 ${editingUsedBy.length} 张 SIM 使用；解绑前不能修改数字。` : `Used by ${editingUsedBy.length} SIM(s); unbind before changing its digits.`}</p>}
          <textarea rows={2} value={draft.notes} onChange={e => setDraft({ ...draft, notes: e.target.value })} placeholder={isZh ? '备注（可选）' : 'Notes (optional)'} />
          <div style={{ display: 'flex', gap: 8 }}>
            <button className="btn btn-primary" disabled={!!busy || loading || !poolSnapshot || cleanImei.length !== 15 || !draft.name.trim()} onClick={saveEntry}>{busy === 'save' ? (isZh ? '保存中…' : 'Saving…') : (draft.id ? (isZh ? '保存修改' : 'Save changes') : (isZh ? '添加到池' : 'Add to pool'))}</button>
            {draft.id && <button className="btn btn-ghost" onClick={() => setDraft(EMPTY_IMEI_DRAFT)}>{t('Cancel')}</button>}
          </div>
        </div>
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {loading ? <p>{t('Reading…')}</p> : pool.length === 0 ? <Empty title={isZh ? 'IMEI 池为空' : 'IMEI pool is empty'} detail={isZh ? '在左侧添加第一个设备身份。' : 'Add the first device identity on the left.'} /> : pool.map(entry => {
            const used = usedIccids(entry.id)
            return <div key={entry.id} style={{ border: '1px solid var(--border)', borderRadius: 10, padding: '10px 12px', display: 'flex', justifyContent: 'space-between', gap: 12, alignItems: 'center' }}>
              <div style={{ minWidth: 0 }}><b>{entry.name}</b><div className="mono" style={{ fontSize: 12, color: 'var(--text-dim)' }}>{entry.imei_masked} · {isZh ? `绑定 ${used.length} 张 SIM` : `${used.length} SIM binding(s)`}</div>{entry.notes && <div style={{ fontSize: 12, color: 'var(--text-mute)' }}>{entry.notes}</div>}</div>
              <div style={{ display: 'flex', gap: 6 }}><button className="btn btn-ghost" disabled={!!busy} onClick={() => setDraft({ id: entry.id, name: entry.name, imei: entry.imei, notes: entry.notes || '', snapshot: poolSnapshot })}>{isZh ? '编辑' : 'Edit'}</button><button className="btn btn-danger-outline" disabled={used.length > 0 || !!busy} title={used.length ? (isZh ? '请先解除全部 SIM 绑定' : 'Unbind all SIMs first') : ''} onClick={() => deleteEntry(entry)}>{isZh ? '删除' : 'Delete'}</button></div>
            </div>
          })}
        </div>
      </fieldset>
    </div>

    <div className="card u-panel">
      <h3>{isZh ? 'SIM / ICCID 绑定' : 'SIM / ICCID Bindings'}</h3>
      <p className="u-note">{isZh ? '绑定跟随 ICCID，不跟随槽位。运行中的线路换绑后需要重启才会使用新 IMEI。' : 'Bindings follow ICCID, not slots. Restart a running line after changing its binding.'}</p>
      <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
        {rows.map(row => {
          const binding = bindings[row.iccid]
          return <div className="mdd-imei-binding" key={row.iccid}>
            <div><b>{row.label || 'SIM'}</b>{row.number && <div className="mono" style={{ fontSize: 12, color: 'var(--text-dim)' }}>{row.number}</div>}<div className="mono" style={{ fontSize: 11, color: 'var(--text-mute)' }} title={row.iccid}>ICCID {formatMiddleEllipsis(row.iccid)}</div></div>
            <RichSelect
              ariaLabel={`${row.label || 'SIM'} IMEI`}
              value={binding?.imei_id || ''}
              disabled={!!busy || loading || !poolSnapshot}
              placeholder={isZh ? '— 未绑定 —' : '— Unbound —'}
              options={[
                { value: '', title: isZh ? '— 未绑定 —' : '— Unbound —', statusTone: 'muted' },
                ...pool.map(entry => ({
                  value: entry.id,
                  title: entry.name,
                  phone: entry.imei_masked,
                  status: usedIccids(entry.id).length ? (isZh ? `已绑 ${usedIccids(entry.id).length}` : `${usedIccids(entry.id).length} bound`) : '',
                  statusTone: usedIccids(entry.id).length ? 'ready' : 'muted',
                  secondary: entry.notes || '',
                  keywords: [entry.name, entry.imei_masked, entry.imei, entry.notes].filter(Boolean),
                })),
              ]}
              onChange={val => changeBinding(row, val)}
            />
            <button className="btn btn-ghost" disabled={!binding || !!busy || loading || !poolSnapshot} onClick={() => unbind(row)}>{isZh ? '解绑' : 'Unbind'}</button>
          </div>
        })}
        {!rows.length && <Empty title={isZh ? '没有 SIM 记录' : 'No SIM records'} detail={isZh ? '检测到 ICCID 后会显示在这里。' : 'SIMs appear here after an ICCID is detected.'} />}
      </div>
    </div>
  </div>
}

function HardwarePanel({ device, instances = [], refreshDevices, showToast }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const isReader = device.device_type === 'reader'
  const cardID = device.sim?.iccid || ''
  const matchedInst = (instances || []).find(inst =>
    (device.instance_id && String(inst.id) === String(device.instance_id)) ||
    (cardID && String(inst.iccid || inst.card_id || '') === String(cardID)))
  const hostOnly = isHostOnlyLine(device) || isHostOnlyLine(matchedInst)
  const [imei, setImei] = useState('')
  const [name, setName] = useState('')
  const [selectedPoolId, setSelectedPoolId] = useState('')
  const [savedIMEI, setSavedIMEI] = useState(null)
  const [saving, setSaving] = useState(false)
  const [poolSnapshot, setPoolSnapshot] = useState(null)
  const [loadingPool, setLoadingPool] = useState(isReader)
  const [poolError, setPoolError] = useState('')
  const saveBusy = useRef(false)
  const poolRequest = useRef(0)
  const mounted = useRef(false)
  const pool = poolSnapshot?.pool || []

  const loadPool = useCallback(async () => {
    if (!mounted.current) return false
    const request = ++poolRequest.current
    setLoadingPool(true)
    setPoolError('')
    try {
      const data = await api.imeiPool()
      if (!mounted.current || request !== poolRequest.current) return false
      const { saved, entry } = readerIMEIBinding(data, cardID)
      setPoolSnapshot(data)
      setSavedIMEI(saved)
      setImei(saved?.imei || '')
      setName(entry?.name || '')
      setSelectedPoolId(entry?.id || '')
      return true
    } catch (error) {
      if (!mounted.current || request !== poolRequest.current) return false
      setPoolSnapshot(null)
      setPoolError(error.message)
      return false
    } finally {
      if (mounted.current && request === poolRequest.current) setLoadingPool(false)
    }
  }, [cardID])

  useEffect(() => {
    mounted.current = true
    if (isReader) loadPool()
    return () => { mounted.current = false; poolRequest.current++ }
  }, [isReader, loadPool])

  const handleSelectPool = (poolId) => {
    setSelectedPoolId(poolId)
    if (!poolId) return
    const chosen = pool.find(item => item.id === poolId)
    if (chosen) {
      setImei(chosen.imei)
      setName(chosen.name)
    }
  }

  const save = async () => {
    if (saveBusy.current || loadingPool || poolError) return
    const digits = String(imei || '').replace(/\D/g, '')
    if (digits.length !== 15) {
      showToast(t('IMEI must contain exactly 15 digits'))
      return
    }
    setSaving(true)
    saveBusy.current = true
    try {
      await saveReaderIMEI(device, { id:selectedPoolId, imei: digits, name: name.trim() },poolSnapshot)
      if (!mounted.current) return
      const loaded = await loadPool()
      if (!mounted.current) return
      showToast(loaded ? t('SIM presentation IMEI saved; physical modem identity is unchanged.')
        : (isZh ? 'IMEI 已保存，但读取失败，请重新读取；无需重复保存。' : 'IMEI saved, but readback failed. Reload the binding; do not save again.'))
      try { await refreshDevices() } catch (error) {
        if (mounted.current) showToast(`${isZh ? 'IMEI 已保存，设备刷新失败' : 'IMEI saved; device refresh failed'}: ${error.message}`)
      }
    } catch (error) {
      if (mounted.current) showToast(`${t('Error')}: ${error.message}`)
    } finally {
      saveBusy.current = false
      if (mounted.current) setSaving(false)
    }
  }

  const forget = async () => {
    if (device.present !== false) { showToast(t('Disconnect this device before hiding it')); return }
    if (!(await dialogs.confirm(t('Hide this offline device? All matching data is preserved, and a normal heartbeat will show it again.')))) return
    try {
      await api.deleteDevice(device)
      await refreshDevices()
      showToast(t('Offline device hidden; it will reappear after a normal heartbeat'))
    } catch (error) { showToast(`${t('Error')}: ${error.message}`) }
  }

  const imeiClean = String(imei || '').replace(/\D/g, '')
  const editingDisabled = loadingPool || saving || !!poolError || !cardID
  const currentIMEI = loadingPool ? t('Loading…') : poolError ? (isZh ? '读取失败' : 'Read failed')
    : savedIMEI ? `${savedIMEI.name ? `${savedIMEI.name} · ` : ''}•••• ${savedIMEI.imei.slice(-4)}` : (isZh ? '未设置' : 'Not set')

  return (
    <div className="card u-panel u-hardware-panel">
      <div className="u-hardware-intro">
        <h3>{t('Hardware')}</h3>
        <p>{t('The device name identifies this hardware in the interface. Model and firmware appear only when the hardware reports them.')}</p>
      </div>
      <div className="u-details cols u-hardware-facts">
        <div className="u-detail"><span>{t('Device name')}</span><b>{deviceTitle(device, 0)}</b></div>
        <div className="u-detail"><span>{t('Device type')}</span><b>{deviceTypeName(device, t)}</b></div>
        {device.model && <div className="u-detail"><span>{t('Model')}</span><b>{device.model}</b></div>}
        {device.firmware && <div className="u-detail"><span>{t('Firmware version')}</span><b>{device.firmware}</b></div>}
        <div className="u-detail"><span>{t('Stable path')}</span><b>{stablePathName(device, t)}</b></div>
        <LogicalChannels value={device.logical_channels}/>
        {!isReader && <div className="u-detail"><span>IMEI</span><b>{device.imei_masked || t('Hardware did not report')}</b></div>}
        {isReader && (
          <div className="u-detail">
            <span>{isZh ? '当前 IMEI' : 'Current IMEI'}</span>
            <b>{currentIMEI}</b>
          </div>
        )}
      </div>
      <FirmwareAdvice advice={device.firmware_advice} />

      {hostOnly ? (
        <div role="status" className="u-note" style={{ marginTop: 12 }}>
          {t('This target is managed exclusively by its hosting Agent (host_only). Remote IMEI and hardware controls are disabled.')}
        </div>
      ) : <>
      {isReader && (
        <div className="u-hardware-action u-hardware-imei">
          <div className="u-hardware-action-copy">
            <h4>{t('SIM presentation IMEI')}</h4>
            <p>{isZh ? '该 IMEI 绑定当前 SIM 卡，不修改物理设备标识。' : 'This IMEI is bound to the current SIM, not the physical reader or modem.'}</p>
          </div>

          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, maxWidth: 420, width: '100%' }}>
            {poolError && <div role="alert" className="u-error">{isZh ? '无法读取已保存的 IMEI' : 'Could not read the saved IMEI'}: {poolError} <button className="btn btn-ghost" disabled={saving || loadingPool} onClick={loadPool}>{isZh ? '重新读取' : 'Reload binding'}</button></div>}
            {pool.length > 0 && (
              <div>
                <label htmlFor="hardware-imei-pool" style={{ display: 'block', marginBottom: 4, fontSize: 13, color: 'var(--text-muted)' }}>
                  {isZh ? '从已保存的列表中选择' : 'Select from saved IMEIs'}
                </label>
                <RichSelect
                  id="hardware-imei-pool"
                  ariaLabel={isZh ? '从已保存的列表中选择' : 'Select from saved IMEIs'}
                  disabled={editingDisabled}
                  value={selectedPoolId}
                  placeholder={isZh ? '-- 手动输入或选择预存设备 --' : '-- Enter manually or select saved --'}
                  options={[
                    { value: '', title: isZh ? '-- 手动输入或选择预存设备 --' : '-- Enter manually or select saved --' },
                    ...pool.map(item => ({
                      value: item.id,
                      title: item.name,
                      phone: item.imei_masked,
                      secondary: item.notes || '',
                      keywords: [item.name, item.imei_masked, item.imei, item.notes].filter(Boolean),
                    })),
                  ]}
                  onChange={val => handleSelectPool(val)}
                />
              </div>
            )}

            <div>
              <label htmlFor="hardware-imei-value" style={{ display: 'block', marginBottom: 4, fontSize: 13, color: 'var(--text-muted)' }}>
                {isZh ? '15 位 IMEI' : '15-digit IMEI'}
              </label>
              <input
                id="hardware-imei-value"
                disabled={editingDisabled}
                className="mono"
                inputMode="numeric"
                maxLength={18}
                value={imei}
                onChange={e => {
                  setImei(e.target.value.replace(/[^0-9 -]/g, ''))
                  setSelectedPoolId('')
                }}
                placeholder={t('15-digit IMEI required for VoWiFi')}
                style={{ width: '100%' }}
              />
            </div>

            <div>
              <label htmlFor="hardware-imei-name" style={{ display: 'block', marginBottom: 4, fontSize: 13, color: 'var(--text-muted)' }}>
                {isZh ? '设备型号名称 (可选，保存至常用列表)' : 'Device Name (Optional, saved for reuse)'}
              </label>
              <input
                id="hardware-imei-name"
                disabled={editingDisabled}
                type="text"
                value={name}
                onChange={e => setName(e.target.value)}
                placeholder={isZh ? '例如：Pixel 7 Pro / iPhone 15' : 'e.g. Pixel 7 Pro'}
                style={{ width: '100%' }}
              />
            </div>

            <div style={{ marginTop: 4 }}>
              <button
                className="btn btn-primary"
                disabled={editingDisabled || device.present !== true || imeiClean.length !== 15}
                onClick={save}
              >
                {saving ? (isZh ? '保存中…' : 'Saving…') : t('Save')}
              </button>
            </div>
          </div>
        </div>
      )}

      <div className="u-hardware-action u-hardware-danger">
        <div className="u-hardware-action-copy">
          <h4>{t('Hide offline device')}</h4>
          <p>{t('This only hides the offline entry. All matching data is retained, and the device reappears after a normal heartbeat.')}</p>
        </div>
        <button className="btn btn-danger-outline" disabled={device.present} onClick={forget}>{t('Hide device')}</button>
      </div>
      </>}
    </div>
  )
}

function Discovering({ t }) {
  return <div className="u-empty"><div className="u-empty-icon u-empty-spinner">◌</div>
    <h3>{t('Detecting devices…')}</h3>
    <p>{t('The gateway is reading the connected readers and modems. This takes a few seconds after a restart.')}</p></div>
}

function ImsCapabilityBadges({ device }) {
  const { t } = useI18n()
  const values = device?.ims_capabilities || {}
  return <div className="u-details cols" style={{ marginTop: 10 }}>
    {[["voice", t('Voice')], ["sms", t('SMS')], ["rcs", 'RCS']].map(([key, label]) => {
      const item = values[key] || { actual: 'off' }
      return <div className="u-detail" key={key} title={item.reason || ''}>
        <span>{label}</span><Badge state={normalizeState(item, false)} />
      </div>
    })}
  </div>
}

function CellularProfilePanel({ device, showToast, refreshDevices }) {
  const { t } = useI18n()
  const defaultName = `MDD-${String(device?.sim?.iccid || '').slice(-4) || 'SIM'}`
  const [profiles, setProfiles] = useState([])
  const [suggestedProfiles, setSuggestedProfiles] = useState([])
  const [candidateId, setCandidateId] = useState('custom')
  const [supported, setSupported] = useState(true)
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')
  const [draft, setDraft] = useState({ name: defaultName, apn: '', auth: 'NONE', username: '', password: '' })
  const [revision, setRevision] = useState(null)
  const requestEpoch = useRef(0)
  const edited = useRef(false)
  const saveBusy = useRef(false)
  const mounted = useRef(false)
  const load = useCallback(() => {
    const epoch = ++requestEpoch.current
    setLoading(true); setError('')
    api.deviceCellularProfiles(device.id)
      .then(result => {
        if (!mounted.current || epoch !== requestEpoch.current) return
        setRevision(result.revision)
        const suggestions = result.suggested_profiles || (result.suggested_apns || []).map((apn, index) => ({ id: `apn-${index}`, name: apn, apn, auth: 'NONE', username: '' }))
        setProfiles(result.profiles || []); setSuggestedProfiles(suggestions)
        setSupported(result.supported !== false); if (result.error) setError(result.error)
        if (!edited.current && suggestions.length === 1) setDraft(value => ({ ...value, apn: value.apn || suggestions[0].apn, auth: suggestions[0].auth || 'NONE', username: suggestions[0].username || '' }))
      })
      .catch(e => { if (mounted.current && epoch === requestEpoch.current) setError(e.message) })
      .finally(() => { if (mounted.current && epoch === requestEpoch.current) setLoading(false) })
  }, [device.id])
  useEffect(() => {
    mounted.current = true
    load()
    return () => { mounted.current = false; ++requestEpoch.current }
  }, [load])
  const save = async e => {
    e.preventDefault()
    if (saveBusy.current || loading || revision === null || !draft.name.trim() || !draft.apn.trim()) return
    saveBusy.current = true
    setSaving(true); setError('')
    try {
      const result = await api.saveDeviceCellularProfile(device.id, draft, structuredClone(device), revision)
      if (!mounted.current) return
      setDraft(value => ({ ...value, name: result.name || value.name, apn: result.apn || value.apn, password: '' }))
      showToast(t('Mobile broadband profile saved on the Agent host.'))
      load(); await refreshDevices?.()
    } catch (e) { if (mounted.current) setError(e.message) } finally { saveBusy.current = false; if (mounted.current) setSaving(false) }
  }
  const chooseCandidate = id => {
    setCandidateId(id)
    if (id === 'custom') return
    const candidate = suggestedProfiles.find(item => item.id === id)
    if (!candidate) return
    const suffix = String(device?.sim?.iccid || '').slice(-4) || 'SIM'
    setDraft({ name: `MDD-${suffix}-${candidate.apn}`.slice(0, 100), apn: candidate.apn || '',
      auth: candidate.auth || 'NONE', username: candidate.username || '', password: '' })
  }
  return <div className="u-profile-editor">
    <h3>{t('Mobile broadband profile')}</h3>
    <p className="u-note">{t('The Agent saves this profile in the operating system on the modem host. The gateway never stores or returns the password.')}</p>
    {loading ? <p>{t('Loading…')}</p> : profiles.length ? <div className="u-detail"><span>{t('System profiles')}</span><b>{profiles.map(item => item.name).join(', ')}</b></div> : <p className="u-note">{t('No system profile is configured. MDD will automatically use one unambiguous data APN reported by the modem; otherwise choose a candidate below.')}</p>}
    {error && <p className="u-error">{error}</p>}
    {supported && <form onSubmit={save} onChange={() => { edited.current = true }}><fieldset disabled={saving} style={{ border: 0, padding: 0, minWidth: 0 }}>
      {suggestedProfiles.length > 0 && <div className="u-profile-source"><label>{t('Configuration source')}</label><select value={candidateId} onChange={e => chooseCandidate(e.target.value)}><option value="custom">{t('Custom configuration')}</option>{suggestedProfiles.map(candidate => <option key={candidate.id} value={candidate.id}>{candidate.name || candidate.apn} · {candidate.pdp_type || 'IP'} · {candidate.auth || 'NONE'}</option>)}</select><p>{t('Selecting a modem candidate fills every available field. Passwords are never read back and remain empty.')}</p></div>}
      <div className="u-form-grid">
        <div><label>{t('Profile name')}</label><input value={draft.name} maxLength={100} onChange={e => setDraft({ ...draft, name: e.target.value })} required /></div>
        <div><label>APN</label><input value={draft.apn} maxLength={100} autoComplete="off" onChange={e => { setCandidateId('custom'); setDraft({ ...draft, apn: e.target.value }) }} placeholder={t('Provided by the carrier')} required /></div>
        <div><label>{t('Authentication')}</label><select value={draft.auth} onChange={e => setDraft({ ...draft, auth: e.target.value })}><option value="NONE">{t('None')}</option><option value="PAP">PAP</option><option value="CHAP">CHAP</option><option value="MSCHAPV2">MSCHAPv2</option></select></div>
        <div><label>{t('Username')}</label><input value={draft.username} maxLength={200} autoComplete="off" onChange={e => setDraft({ ...draft, username: e.target.value })} /></div>
        <div><label>{t('Password')}</label><input type="password" value={draft.password} maxLength={500} autoComplete="new-password" onChange={e => setDraft({ ...draft, password: e.target.value })} /></div>
      </div>
      <div className="u-inline"><span className="u-muted">{t('Save the profile, then enable 4G or allow roaming to retry the connection.')}</span><button className="btn btn-primary" disabled={saving || !draft.name.trim() || !draft.apn.trim()}>{t(saving ? 'Saving…' : 'Save profile')}</button></div>
    </fieldset></form>}
  </div>
}

function readableOverviewLineName(line, t) {
  const rawName = String(line?.name || '').trim()
  const rawId = String(line?.id || '').trim()
  const synthetic = !rawName ||
    (rawId && rawName === rawId) ||
    /^hosted-\d+/i.test(rawName) ||
    /^line-[0-9a-f]{8,}$/i.test(rawName)
  if (!synthetic) return rawName
  return String(line?.msisdn || line?.number || line?.carrier || (isHostedLine(line) ? t('Remote hosted line') : t('Core-managed line'))).trim()
}

export function UnifiedOverview({
  devices = [],
  discovering,
  refreshDevices,
  setView,
  showToast,
  instances = [],
  agents = [],
  setSelectedDeviceId,
  setDeviceTab,
  setSelected,
  subscribe,
  callCoordinator,
  authState,
}) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const effectiveAuth = authState === undefined
    ? { role: 'owner', account_id: 'default', principal_id: 'owner' }
    : authState
  const memberView = isMemberRole(effectiveAuth)
  const hostedLines = useMemo(
    () => (instances || []).filter(item => !item?.confirmed_removed && isHostedLine(item)),
    [instances],
  )
  const memberLines = useMemo(
    () => (instances || []).filter(item => !item?.confirmed_removed),
    [instances],
  )
  const pending = discovering && !devices.length && !hostedLines.length
  const counts = useMemo(() => ({
    devices: devices.length,
    hosted: hostedLines.length,
    cellular: devices.filter(d => capability(d, 'connection').actual === 'on').length,
    vowifi: devices.filter(d => capability(d, 'vowifi').actual === 'on').length +
      hostedLines.filter(line => line.sms_ready === true || line.operations?.vowifi_sms?.ready === true).length,
    attention: devices.filter(d => d.present !== false && (['error', 'degraded'].includes(capability(d, 'cellular').actual) || ['error', 'degraded'].includes(capability(d, 'vowifi').actual))).length +
      hostedLines.filter(line => ['conflict', 'offline'].includes(String(line.presence_state || '').toLowerCase())).length,
  }), [devices, hostedLines])

  if (memberView) {
    const voiceReadyCount = memberLines.filter(line => {
      const caps = resolveLineCapabilities(line, effectiveAuth)
      const ready = isHostedLine(line)
        ? (line.voice_ready === true && line.quarantined !== true)
        : (line.operations?.vowifi_call?.ready === true || line.operations?.cellular_call?.ready === true)
      return caps.dial_outbound && ready
    }).length
    const smsReadyCount = memberLines.filter(line => {
      const caps = resolveLineCapabilities(line, effectiveAuth)
      const ready = isHostedLine(line)
        ? line.sms_ready === true
        : (line.operations?.vowifi_sms?.ready === true || line.operations?.cellular_sms?.ready === true)
      return (caps.send_sms || caps.read_received_sms) && ready
    }).length
    return (
      <div className="u-page" data-view="member-overview">
        <div className="u-metrics">
          {[
            [t('Authorized lines'), memberLines.length],
            [t('Voice ready'), voiceReadyCount],
            [t('SMS ready'), smsReadyCount],
          ].map(([l, v]) => (
            <div className="u-metric" key={l}><span>{l}</span><strong>{v}</strong></div>
          ))}
        </div>
        {memberLines.length === 0 ? (
          <Empty
            title={t('No authorized lines')}
            detail={t('Ask the gateway owner to grant you access to one or more telephone lines.')}
          />
        ) : (
          <div className="u-device-grid" data-section="member-lines">
            {memberLines.map(line => {
              const caps = resolveLineCapabilities(line, effectiveAuth)
              const hosted = isHostedLine(line)
              const hostDisplay = hosted ? hostedLineLabel(line, agents) : ''
              const lineHeading = readableOverviewLineName(line, t)
              const channelLabel = hosted ? (isPhoneLinkHostedLine(line) ? t('Cellular SIM') : 'VoWiFi') : t('Core-managed line')
              const sendOnly = isSendOnlySMSLine(line, effectiveAuth)
              const relayOnly = caps.media_privacy_policy !== 'direct_allowed'
              const voiceReady = hosted
                ? (line.voice_ready === true && line.quarantined !== true)
                : (line.operations?.vowifi_call?.ready === true || line.operations?.cellular_call?.ready === true)
              const smsReady = hosted
                ? line.sms_ready === true
                : (line.operations?.vowifi_sms?.ready === true || line.operations?.cellular_sms?.ready === true)
              return (
                <div className="card u-device-card" key={line.id} data-line-id={line.id}>
                  <div className="u-card-head">
                    <div>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                        <h2>{lineHeading}</h2>
                        <InfoPopover
                          compact
                          ariaLabel={t('Technical details')}
                          title={lineHeading}
                          items={[
                            { label: 'Line ID', value: String(line.id || ''), mono: true },
                            { label: 'Host', value: hosted ? `Hosted · ${hostDisplay}` : t('Core-managed line') },
                            { label: 'ICCID', value: line.iccid || line.card_id || '', mono: true },
                          ]}
                        />
                      </div>
                      <p>
                        {[line.msisdn && line.msisdn !== lineHeading ? line.msisdn : '', line.carrier, channelLabel].filter(Boolean).join(' · ')}
                      </p>
                    </div>
                    <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
                      {sendOnly && <Badge state="degraded">{t('Send-only SMS')}</Badge>}
                      {relayOnly && <Badge state="off">{t('TURN relay only')}</Badge>}
                    </div>
                  </div>
                  <div className="u-card-body">
                    <div className="u-details cols">
                      <div className="u-detail">
                        <span>{t('Voice')}</span>
                        <Badge state={voiceReady && caps.dial_outbound ? 'on' : 'off'}>
                          {!caps.dial_outbound ? t('Not granted') : voiceReady ? t('Ready') : t('Unavailable')}
                        </Badge>
                      </div>
                      <div className="u-detail">
                        <span>{t('SMS')}</span>
                        <Badge state={smsReady && (caps.send_sms || caps.read_received_sms) ? 'on' : 'off'}>
                          {!(caps.send_sms || caps.read_received_sms) ? t('Not granted') : sendOnly ? t('Send-only SMS') : smsReady ? t('Ready') : t('Unavailable')}
                        </Badge>
                      </div>
                    </div>
                  </div>
                  <div className="u-card-foot">
                    <button
                      className="btn btn-ghost"
                      disabled={!caps.dial_outbound}
                      onClick={() => { setSelected(String(line.id)); setView('calls') }}
                    >
                      {t('Call')}
                    </button>
                    <button
                      className="btn btn-primary"
                      disabled={!caps.send_sms && !caps.read_received_sms}
                      onClick={() => { setSelected(String(line.id)); setView('messages') }}
                    >
                      {t('Message')}
                    </button>
                  </div>
                </div>
              )
            })}
          </div>
        )}
        <MyUsagePanel authState={effectiveAuth} instances={memberLines} />
      </div>
    )
  }
  const confirmRemoveDevice = async (d) => {
    const isModem = d.device_type === 'modem'
    const kind = isModem ? 'modems' : 'cards'
    const resourceID = isModem ? (d.imei || d.id) : (d.sim?.iccid || '')
    if (!resourceID) return
    const msg = isZh
      ? `确认将离线${isModem ? '蜂窝模组' : 'SIM 卡'}标记为“已确认移除”？\n所有线路配置、IMEI/代理绑定和通话短信历史均完整保留，重新插入任意节点后自动恢复工作。`
      : `Confirm removal of this offline ${isModem ? 'modem' : 'SIM card'}?\nAll configuration, IMEI/exit bindings, and call/SMS history are preserved; re-inserting it on any Agent automatically restores it.`
    if (!(await dialogs.confirm(msg))) return
    try {
      await api.mutateResourceLifecycle(kind, resourceID, { action: 'confirm_remove' })
      showToast?.(isZh ? '已标记为确认移除并隐藏（配置与历史完整保留）' : 'Confirmed removed and hidden (configuration & history preserved)')
      await refreshDevices?.()
    } catch (e) { showToast?.(`${t('Error')}: ${e.message}`) }
  }
  const ackMigration = async (d) => {
    const isModem = d.device_type === 'modem'
    const kind = isModem ? 'modems' : 'cards'
    const resourceID = isModem ? (d.imei || d.id) : (d.sim?.iccid || '')
    if (!resourceID) return
    try {
      await api.mutateResourceLifecycle(kind, resourceID, { action: 'ack_migration' })
      await refreshDevices?.()
    } catch (e) { showToast?.(`${t('Error')}: ${e.message}`) }
  }
  const openCommunication = (device, view) => {
    if (device.instance_id) { setSelected(String(device.instance_id)); setView(view); return }
    setSelected(null); setSelectedDeviceId(device.id); setDeviceTab('sim'); setView('devices')
    showToast?.(t('Configure this SIM before calling or messaging.'))
  }
  const openHostedMessaging = (line) => {
    setSelected(String(line.id))
    setView('messages')
  }
  const openHostedCalling = (line) => {
    setSelected(String(line.id))
    setView('calls')
  }
  return <div className="u-page">
    <div className="u-metrics">
      {[
        [t('Devices'), counts.devices],
        ...(counts.hosted > 0 ? [[t('Hosted lines'), counts.hosted]] : []),
        [t('4G online'), counts.cellular],
        [t('VoWiFi online'), counts.vowifi],
        [t('Needs attention'), counts.attention],
      ].map(([l,v]) => <div className="u-metric" key={l}><span>{l}</span><strong>{pending ? '—' : v}</strong></div>)}
    </div>
    {pending ? <Discovering t={t} /> :
      (!devices.length && !hostedLines.length) ? <Empty title={t('No communication devices found')} detail={t('Connect a modem or smart-card reader. Discovery updates automatically.')} /> : <>
      {hostedLines.length > 0 && (
        <div className="u-device-grid" data-section="hosted-lines">
          {hostedLines.map(line => {
            const hostDisplay = hostedLineLabel(line, agents)
            const lineHeading = readableOverviewLineName(line, t)
            const channelLabel = isPhoneLinkHostedLine(line) ? t('Cellular SIM') : 'VoWiFi'
            const presence = String(line.presence_state || '').trim().toLowerCase()
            const isConflict = presence === 'conflict' || String(line.blocking_reason || '').toLowerCase().includes('conflict')
            const isOffline = presence === 'offline' || String(line.blocking_reason || '').toLowerCase() === 'host_offline'
            const smsReady = !isConflict && !isOffline && (line.sms_ready === true || line.operations?.vowifi_sms?.ready === true)
            const voiceReady = !isConflict && !isOffline && line.voice_ready === true && line.quarantined !== true
            const badgeState = isConflict ? 'error' : isOffline ? 'off' : (smsReady || voiceReady) ? 'on' : 'degraded'
            const badgeText = isConflict ? t('Conflict') : isOffline ? t('Offline') : (smsReady || voiceReady) ? t('Ready') : t(line.blocking_reason || 'Unavailable')
            return (
              <div className="card u-device-card" key={line.id} data-management="host_only">
                <div className="u-card-head">
                  <div>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                      <h2>{lineHeading}</h2>
                      <InfoPopover
                        compact
                        ariaLabel={t('Technical details')}
                        title={lineHeading}
                        items={[
                          { label: 'Host', value: `Hosted · ${hostDisplay}` },
                          { label: 'Line ID', value: String(line.id || ''), mono: true },
                          { label: 'ICCID', value: line.iccid || line.card_id || '', mono: true },
                          { label: t('Management'), value: t('Host-only') },
                        ]}
                      />
                    </div>
                    <p>
                      {[line.msisdn && line.msisdn !== lineHeading ? line.msisdn : '', line.carrier, channelLabel].filter(Boolean).join(' · ')}
                    </p>
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
                    <Badge state="on">{`Hosted · ${hostDisplay}`}</Badge>
                    <Badge state={badgeState}>{badgeText}</Badge>
                  </div>
                </div>
                <div className="u-card-body">
                  <div className="u-details cols">
                    <div className="u-detail"><span>{t('Voice')}</span><Badge state={voiceReady ? 'on' : isConflict ? 'error' : 'off'}>{voiceReady ? t('Ready') : badgeText}</Badge></div>
                    <div className="u-detail"><span>{t('SMS')}</span><Badge state={smsReady ? 'on' : isConflict ? 'error' : 'off'}>{smsReady ? t('Ready') : badgeText}</Badge></div>
                    <div className="u-detail"><span>{t('Management')}</span><b>{t('Host-only')}</b></div>
                  </div>
                  {line.blocking_reason && !smsReady && !voiceReady && <p className="u-note">{t(line.blocking_reason)}</p>}
                </div>
                <div className="u-card-foot">
                  <button className="btn btn-ghost" disabled={!voiceReady} onClick={() => openHostedCalling(line)}>{t('Call')}</button>
                  <button className="btn btn-primary" onClick={() => openHostedMessaging(line)}>{t('Message')}</button>
                </div>
              </div>
            )
          })}
        </div>
      )}
      {devices.length > 0 && <div className="u-device-grid">{devices.map((d, i) => <div className="card u-device-card" key={d.id}>
        <div className="u-card-head"><div><div style={{ display: 'flex', alignItems: 'center', gap: 6 }}><h2>{deviceTitle(d, i)}</h2><InfoPopover compact ariaLabel={t('Technical details')} title={deviceTitle(d, i)} items={[{ label: 'Device ID', value: String(d.id || ''), mono: true }, { label: 'Agent', value: d.agent_id || d.go_device?.agent_id || '', mono: true }, { label: 'ICCID', value: d.sim?.iccid || '', mono: true }, { label: t('USB port'), value: d.usb_port_path || '', mono: true }, { label: 'SN', value: d.usb_serial_verified ? '✓' : '' }]} /></div><p>{deviceIdentityLine(d, t)}</p></div><div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', justifyContent: 'flex-end' }}>{d.presence_state === 'migrated' && d.previous_agent_id && <Badge state="starting">{isZh ? `已迁移` : 'Migrated'}</Badge>}<Badge state={d.stale ? 'degraded' : d.present === false ? 'off' : 'on'}>{d.stale ? t('Snapshot unavailable') : d.present === false ? t('Offline') : t('Detected')}</Badge></div></div>
        <div className="u-card-body">{supportsCellular(d) && <><CapabilitySwitch device={d} kind="connection" compact onChanged={refreshDevices} showToast={showToast} /><CapabilitySwitch device={d} kind="cellular" compact onChanged={refreshDevices} showToast={showToast} /><CapabilitySwitch device={d} kind="roaming" compact onChanged={refreshDevices} showToast={showToast} /></>}<CapabilitySwitch device={d} kind="vowifi" compact onChanged={refreshDevices} showToast={showToast} onNavigateToHardware={() => { setSelectedDeviceId(d.id); setDeviceTab('hardware'); setView('devices') }} onNavigateToSim={() => { setSelectedDeviceId(d.id); setDeviceTab('sim'); setView('devices') }} /><LineActivity device={d} compact /><BrowserVoiceStatus device={d} instances={instances} callCoordinator={callCoordinator} compact />{capability(d, 'vowifi').desired && <VowifiHistory instanceId={d.instance_id} subscribe={subscribe} compact />}
          <div className="u-details"><div className="u-detail"><span>{t('Carrier')}</span><b>{carrierLabel(d, t)}</b></div><div className="u-detail"><span>{t('Country exit')}</span><b className="u-proxy-node-text"><ProxyNodeName text={exitNodeLabel(d, t) || d.proxy_node || t('Not connected')} /></b></div></div>
          <ImsCapabilityBadges device={d} />
          {d.instance_id && <AllowancePanel instanceId={String(d.instance_id)} cardID={String(d.sim?.iccid || '')} availableTransports={['vowifi','cellular'].filter(transport => instances.find(line => String(line.id) === String(d.instance_id))?.operations?.[`${transport}_sms`]?.ready === true)} showToast={showToast} />}
        </div><div className="u-card-foot"><button className="btn btn-ghost" onClick={() => openCommunication(d, 'calls')}>{t('Call')}</button><button className="btn btn-ghost" onClick={() => openCommunication(d, 'messages')}>{t('Message')}</button>{d.presence_state === 'migrated' && d.previous_agent_id && <button className="btn btn-ghost" onClick={() => ackMigration(d)}>{isZh ? '已知迁移' : 'Ack move'}</button>}{d.present === false && (d.device_type === 'modem' || d.sim?.iccid) && <button className="btn btn-ghost" onClick={() => confirmRemoveDevice(d)}>{isZh ? '确认移除' : 'Confirm removal'}</button>}<button className="btn btn-primary" onClick={() => { setSelectedDeviceId(d.id); setView('devices') }}>{t('Details')}</button></div>
      </div>)}</div>}
      </>}
  </div>
}

export function DevicesPage({
  devices,
  discovering,
  refreshDevices,
  instances,
  cards,
  agents = [],
  selected,
  setSelected,
  refresh,
  showToast,
  selectedDeviceId,
  setSelectedDeviceId,
  deviceTab: tab = 'status',
  setDeviceTab: setTab,
  subscribe,
  callCoordinator,
  fleetSummary,
  setSystemMeta,
}) {
  const { t, language } = useI18n()
  const [sectionMode, setSectionMode] = useState('devices')
  const active = devices.some(device => device.id === selectedDeviceId) ? selectedDeviceId : devices[0]?.id
  useEffect(() => { if (active && active !== selectedDeviceId) setSelectedDeviceId(active) }, [active, selectedDeviceId, setSelectedDeviceId])
  const d = devices.find(x => x.id === active)
  useEffect(() => { if (d && !supportsCellular(d) && tab === 'cellular') setTab('status') }, [d, tab])
  const isZh = language === 'zh'
  const fleetDot = (fleetSummary?.offline > 0 || fleetSummary?.storageCritical > 0)
    ? 'critical'
    : (fleetSummary?.outdated > 0 || fleetSummary?.storageWarning > 0) ? 'warning' : ''
  const topModeBar = (
    <div className="u-mode-seg">
      <button type="button" className={sectionMode === 'devices' && tab !== 'trash' ? 'is-active' : ''} onClick={() => { setSectionMode('devices'); if (tab === 'trash') setTab('status') }}>
        {t('Communication devices')} ({devices.length})
      </button>
      <button type="button" className={sectionMode === 'fleet' ? 'is-active' : ''} onClick={() => setSectionMode('fleet')}>
        {t('Agent Fleet')}
        {fleetSummary?.total != null ? ` (${fleetSummary.total})` : ''}
        {fleetDot && <i className={`u-nav-dot ${fleetDot}`} aria-hidden="true" />}
      </button>
      <button type="button" className={sectionMode === 'removed' ? 'is-active' : ''} onClick={() => setSectionMode('removed')}>
        {isZh ? '已确认移除' : 'Confirmed Removed'}
      </button>
      {!d && (
        <button type="button" className={sectionMode === 'devices' && tab === 'trash' ? 'is-active' : ''} onClick={() => { setSectionMode('devices'); setTab('trash') }}>
          {isZh ? '回收站' : 'Recycle Bin'}
        </button>
      )}
    </div>
  )
  if (sectionMode === 'removed') {
    return (
      <section className="u-page">
        {topModeBar}
        <ConfirmedRemovedPanel refresh={refresh} refreshDevices={refreshDevices} showToast={showToast} />
      </section>
    )
  }
  if (sectionMode === 'fleet') {
    return (
      <section className="u-page">
        {topModeBar}
        <AgentFleetPanel
          devices={devices}
          subscribe={subscribe}
          showToast={showToast}
          onSummaryChange={summary => setSystemMeta?.(s => ({ ...s, fleet_summary: summary }))}
          onSelectDevice={deviceId => {
            setSelectedDeviceId(deviceId)
            setSectionMode('devices')
            setTab('status')
          }}
        />
      </section>
    )
  }
  if (!d) return <section className="u-page">
    {topModeBar}
    {tab === 'trash' ? <RecycleBinPanel refresh={refresh} showToast={showToast}/> : discovering ? <Discovering t={t}/> : <Empty title={t('No communication devices found')} detail={t('Connect a modem or smart-card reader. Discovery updates automatically.')}/>}
  </section>
  const confirmRemoveSelected = async () => {
    if (!d || d.present !== false) return
    const isModem = d.device_type === 'modem'
    const kind = isModem ? 'modems' : 'cards'
    const resourceID = isModem ? (d.imei || d.id) : (d.sim?.iccid || '')
    if (!resourceID) return
    const msg = isZh
      ? `确认将离线${isModem ? '蜂窝模组' : 'SIM 卡'}标记为“已确认移除”？\n所有配置与历史均完整保留，重新插入任意节点后自动恢复。`
      : `Confirm removal of this offline ${isModem ? 'modem' : 'SIM card'}?\nConfiguration and history remain preserved; re-inserting on any Agent auto-restores it.`
    if (!(await dialogs.confirm(msg))) return
    try {
      await api.mutateResourceLifecycle(kind, resourceID, { action: 'confirm_remove' })
      showToast?.(isZh ? '已标记为确认移除并隐藏' : 'Marked as confirmed removed')
      await refreshDevices?.()
    } catch (e) { showToast?.(`${t('Error')}: ${e.message}`) }
  }
  const tabs = [['status',t('Status')],['sim','SIM'],...(supportsCellular(d) ? [['cellular',t('4G network / APN')]] : []),['vowifi','VoWiFi'],['hardware',t('Hardware')],['imeis', isZh ? 'IMEI 池' : 'IMEI Pool'],['trash', isZh ? '回收站' : 'Recycle Bin']]
  return <div className="u-page">
    {topModeBar}
    <div className="u-split"><aside className="card u-device-list">{devices.map((x,i)=><button key={x.id} className={`u-device-option ${x.id===active?'active':''}`} onClick={()=>setSelectedDeviceId(x.id)}><b className="u-device-option-name">{deviceTitle(x,i)}</b><span className="u-device-option-sim">{deviceSimLine(x, t, language)}</span><span className="u-device-option-sim" title={x.agent_id || x.go_device?.agent_id}>{x.sim?.iccid && `ICCID ${formatMiddleEllipsis(x.sim.iccid)} · `}{x.agent_id || x.go_device?.agent_id}</span><span className="u-device-option-status">{x.presence_state === 'migrated' && x.previous_agent_id && <Badge state="starting">{isZh ? '已迁移' : 'Migrated'}</Badge>}<Badge state={x.stale ? 'degraded' : x.present === false ? 'off' : 'on'}>{x.stale ? t('Snapshot unavailable') : x.present === false ? t('Offline') : t('Device online')}</Badge><RuntimeHealth health={x.vowifi?.health} compact /></span></button>)}</aside>
    <section className="u-page"><div className="u-page-heading"><div><div style={{ display: 'flex', alignItems: 'center', gap: 8 }}><h2>{deviceTitle(d, devices.indexOf(d))}</h2><InfoPopover compact ariaLabel={t('Technical details')} title={deviceTitle(d, devices.indexOf(d))} items={[{ label: t('Stable path'), value: stablePathName(d, t), mono: true }, { label: 'Agent', value: d.agent_id || d.go_device?.agent_id || '', mono: true }, { label: 'ICCID', value: d.sim?.iccid || '', mono: true }, { label: t('USB port'), value: d.usb_port_path || '', mono: true }, { label: 'SN', value: d.usb_serial_verified ? '✓' : '' }, { label: isZh ? '迁移来源' : 'Migrated from', value: d.presence_state === 'migrated' ? (d.previous_agent_id || '') : '', mono: true }]} /></div><p>{deviceTypeName(d, t)}{d.sim?.number ? ` · ${d.sim.number}` : ''}</p></div>{d.present === false && (d.device_type === 'modem' || d.sim?.iccid) && <button className="btn btn-ghost" onClick={confirmRemoveSelected}>{isZh ? '确认移除' : 'Confirm removal'}</button>}</div><div className="u-tabs">{tabs.map(([k,l])=><button key={k} className={tab===k?'active':''} onClick={()=>setTab(k)}>{l}</button>)}</div>
      {d.stale && <p role="status" className="u-note">{t('Showing the last device snapshot; hardware actions are unavailable.')}<button className="btn btn-ghost" onClick={refreshDevices}>{t('Refresh')}</button></p>}
      <fieldset disabled={d.stale && !['status','vowifi','imeis','trash'].includes(tab)} style={{border:0,padding:0,minWidth:0}}>
      {tab==='status' && <div className="card u-panel">{supportsCellular(d) ? <><CapabilitySwitch device={d} kind="connection" onChanged={refreshDevices} showToast={showToast}/><CapabilitySwitch device={d} kind="cellular" onChanged={refreshDevices} showToast={showToast}/><CapabilitySwitch device={d} kind="roaming" onChanged={refreshDevices} showToast={showToast}/><CapabilitySwitch device={d} kind="flight" onChanged={refreshDevices} showToast={showToast}/></> : <p className="u-note">{t(unavailableCellularLabel(d))}</p>}<CapabilitySwitch device={d} kind="vowifi" onChanged={refreshDevices} showToast={showToast} onNavigateToHardware={() => setTab('hardware')} onNavigateToSim={() => setTab('sim')} /><LineActivity device={d}/><BrowserVoiceStatus device={d} instances={instances} callCoordinator={callCoordinator}/><ImsCapabilityBadges device={d}/><SmsAdvisory key={`${d.id}:${d.sim?.iccid || ''}:${d.process_generation || ''}`} device={d} refreshDevices={refreshDevices} showToast={showToast}/><FirmwareAdvice advice={d.firmware_advice}/><p className="u-note">{t('Cellular data, flight mode and VoWiFi are independent controls. Flight mode disables modem RF; the 4G switch only connects or disconnects mobile data.')}</p><p className="u-note">{t('Software support means the technical path is implemented. Actual availability still depends on the SIM plan, carrier, region, modem firmware and device-identity policy.')}</p></div>}
      {tab==='sim' && <div className="card u-panel"><SimConfig key={`${d.id}:${d.sim?.iccid || ''}`} instances={instances} selected={selected} refresh={refresh} cards={cards} setSelected={setSelected} targetDevice={d} devices={devices} onNavigateToHardware={()=>setTab('hardware')}/></div>}
      {tab==='cellular' && <div className="card u-panel"><h3>{t('4G network')}</h3><CapabilitySwitch device={d} kind="connection" onChanged={refreshDevices} showToast={showToast}/><CapabilitySwitch device={d} kind="cellular" onChanged={refreshDevices} showToast={showToast}/><CapabilitySwitch device={d} kind="roaming" onChanged={refreshDevices} showToast={showToast}/><CapabilitySwitch device={d} kind="flight" onChanged={refreshDevices} showToast={showToast}/>{d.cellular ? <div className="u-details cols"><div className="u-detail"><span>{t('Registration')}</span><b>{d.cellular.registration || t('Not connected')}</b></div><div className="u-detail"><span>{t('Operator')}</span><b>{d.cellular.operator || t('Not connected')}</b></div><div className="u-detail"><span>APN</span><b>{d.cellular.apn || t('Automatic')}</b></div><div className="u-detail"><span>{t('IP address')}</span><b>{d.cellular.ip || t('Waiting')}</b></div><div className="u-detail"><span>{t('Signal')}</span><b>{d.cellular.signal == null ? t('Waiting') : `${d.cellular.signal}%`}</b></div><div className="u-detail"><span>{t('Traffic')}</span><b>↓ {formatBytes(d.cellular.rx_bytes)} · ↑ {formatBytes(d.cellular.tx_bytes)}</b></div><div className="u-detail"><span>{t('Data profile')}</span><b>{d.cellular.profile || t('Automatic')}</b></div><div className="u-detail"><span>{t('Network interface')}</span><b>{d.cellular.interface || t('Waiting')}</b></div></div>:<Empty title={t('Cellular data not connected')} detail={t('Turn on 4G to let the per-device ModemManager backend establish a data bearer.')} />}<CellularProfilePanel key={`${d.id}:${d.sim?.iccid || ''}:${d.go_device?.process_generation || d.process_generation || ''}:${d.go_device?.modem?.sim_session_generation || d.go_device?.modem?.sim?.session_generation || ''}`} device={d} showToast={showToast} refreshDevices={refreshDevices}/></div>}
      {tab==='vowifi' && <div className="card u-panel"><h3>VoWiFi</h3><CountryExitControl key={`${d.id}:${d.sim?.iccid || ''}`} device={d} refresh={refresh} showToast={showToast} onConfigure={() => setTab('sim')}/><LineActivity device={d}/><BrowserVoiceStatus device={d} instances={instances} callCoordinator={callCoordinator}/><ImsCapabilityBadges device={d}/><VowifiHistory instanceId={d.instance_id} subscribe={subscribe}/><div className="u-details cols"><div className="u-detail"><span>ePDG / IKE</span><b>{d.facts?.facts?.tunnel?.code || (typeof d.vowifi?.epdg === 'object' ? (d.vowifi.epdg.ike_reason || (d.vowifi.epdg.pcscf ? t('Tunnel connected') : t('Waiting'))) : (d.vowifi?.epdg || d.status?.state || t('Not connected')))}</b></div><div className="u-detail"><span>IMS / SIP</span><b>{d.facts?.facts?.ims?.code || d.vowifi?.ims || d.status?.label || t('Not connected')}</b></div><div className="u-detail"><span>{t('Country exit')}</span><b className="u-proxy-node-text"><ProxyNodeName text={exitNodeLabel(d, t)} /></b></div><div className="u-detail"><span>{t('Rekey')}</span><b>{d.vowifi?.rekey_minutes ?? '—'} {t('minutes')}{d.vowifi?.rekey_state ? ` · ${t(d.vowifi.rekey_state)}` : ''}</b></div></div>{!!d.egress?.pinned_node && d.egress.pinned_node !== d.egress.node && !!exitChangeReason(d.egress, t, language) && <p className="u-note u-proxy-node-text"><ProxyNodeName text={exitChangeReason(d.egress, t, language)} /></p>}<p className="u-note">{t('Software support means the technical path is implemented. Actual availability still depends on the SIM plan, carrier, region, modem firmware and device-identity policy.')}</p></div>}
      {tab==='hardware' && <HardwarePanel key={`${d.id}:${d.sim?.iccid || ''}`} device={d} instances={instances} refreshDevices={refreshDevices} showToast={showToast}/>}
      {tab==='imeis' && <ImeiPoolPanel devices={devices} instances={instances} refreshDevices={refreshDevices} showToast={showToast}/>}
      {tab==='trash' && <RecycleBinPanel refresh={refresh} showToast={showToast}/>}
      </fieldset>
    </section>
  </div></div>
}

function ConfirmedRemovedPanel({ refresh, refreshDevices, showToast }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [data, setData] = useState(null)
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState('')
  const [error, setError] = useState('')

  const load = useCallback(() => {
    setLoading(true)
    api.resourceLifecycle()
      .then(res => { setData(res); setError('') })
      .catch(err => setError(err.message))
      .finally(() => setLoading(false))
  }, [])

  useEffect(() => { load() }, [load])

  const restore = async (kind, id) => {
    if (busy) return
    setBusy(`${kind}:${id}`)
    try {
      await api.mutateResourceLifecycle(kind, id, { action: 'restore' })
      showToast?.(isZh ? '已恢复显示（重新接入任意节点将自动上线）' : 'Restored to offline view')
      await Promise.all([refreshDevices?.(), refresh?.()])
      load()
    } catch (err) {
      showToast?.(`${t('Error')}: ${err.message}`)
    } finally {
      setBusy('')
    }
  }

  if (loading) return <div className="card u-panel"><p>{t('Reading…')}</p></div>
  if (error) return <div className="card u-panel"><p role="alert" className="u-error">{error}</p><button className="btn btn-ghost" onClick={load}>{t('Retry')}</button></div>

  const removedCards = (data?.cards || []).filter(item => item.confirmed_removed)
  const removedModems = (data?.modems || []).filter(item => item.confirmed_removed)
  const removedEUICCs = (data?.euiccs || []).filter(item => item.confirmed_removed)
  const removedAgents = (data?.agents || []).filter(item => item.confirmed_removed)
  const total = removedCards.length + removedModems.length + removedEUICCs.length + removedAgents.length

  return <div className="card u-panel">
    <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 12 }}>
      <div>
        <h3 style={{ margin: 0 }}>{isZh ? '已确认移除的资源 (保留全部配置与历史)' : 'Confirmed Removed Resources (Config & History Retained)'}</h3>
        <p className="u-note" style={{ marginTop: 4 }}>{isZh
          ? '这些离线资源被手动隐藏，但所有 SIM 配置、代理/IMEI 绑定、eUICC 备注与通信历史均完整留存；一旦重新插入或上线将自动恢复显示。'
          : 'Hidden offline assets retain all SIM config, proxy/IMEI bindings, eUICC labels, and history. Re-inserting or reconnecting automatically restores them.'}</p>
      </div>
      <button className="btn btn-ghost" disabled={loading || !!busy} onClick={load}>{t('Refresh')}</button>
    </div>
    {total === 0 ? (
      <Empty title={isZh ? '没有已确认移除的资源' : 'No confirmed removed resources'} detail={isZh ? '离线卡片、蜂窝模组、eUICC 芯片或 Agent 确认移除后会归档在此。' : 'Offline SIMs, modems, eUICCs, or Agents marked as confirmed removed appear here.'} />
    ) : (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 14, marginTop: 12 }}>
        {[
          { kind: 'cards', title: isZh ? 'SIM / eSIM 卡' : 'SIM / eSIM Cards', rows: removedCards.map(c => ({ id: c.card_id, primary: c.line_name || formatMiddleEllipsis(c.card_id), secondary: `${c.msisdn ? `${c.msisdn} · ` : ''}ICCID ${formatMiddleEllipsis(c.card_id)}${c.agent_id ? ` · ${c.agent_id}` : ''}` })) },
          { kind: 'modems', title: isZh ? '蜂窝模组' : 'Cellular Modems', rows: removedModems.map(m => ({ id: m.equipment_id || m.device_id, primary: m.model || m.manufacturer || m.equipment_id, secondary: `IMEI ${formatMiddleEllipsis(m.equipment_id)}${m.agent_id ? ` · ${m.agent_id}` : ''}` })) },
          { kind: 'euiccs', title: isZh ? 'eUICC 芯片' : 'eUICC Chips', rows: removedEUICCs.map(e => ({ id: e.eid, primary: e.label || formatMiddleEllipsis(e.eid, 8, 6), secondary: `EID ${formatMiddleEllipsis(e.eid, 8, 6)} · ${e.profile_count} profiles${e.agent_id ? ` · ${e.agent_id}` : ''}` })) },
          { kind: 'agents', title: isZh ? 'Agent 节点' : 'Agent Hosts', rows: removedAgents.map(a => ({ id: a.agent_id, primary: a.label || a.agent_id, secondary: `${a.agent_id}${a.region ? ` · ${a.region}` : ''}` })) },
        ].filter(group => group.rows.length > 0).map(group => (
          <div key={group.kind}>
            <h4 style={{ margin: '0 0 8px' }}>{group.title} ({group.rows.length})</h4>
            <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
              {group.rows.map(row => (
                <div key={`${group.kind}:${row.id}`} style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 12, padding: '10px 12px', border: '1px solid var(--border)', borderRadius: 10 }}>
                  <div style={{ minWidth: 0 }}>
                    <b>{row.primary}</b>
                    <div className="mono" style={{ fontSize: 12, color: 'var(--text-dim)' }}>{row.secondary}</div>
                  </div>
                  <button className="btn btn-primary" disabled={!!busy} onClick={() => restore(group.kind, row.id)}>
                    {busy === `${group.kind}:${row.id}` ? (isZh ? '恢复中…' : 'Restoring…') : (isZh ? '恢复显示' : 'Restore')}
                  </button>
                </div>
              ))}
            </div>
          </div>
        ))}
      </div>
    )}
  </div>
}

function RecycleBinPanel({ refresh, showToast }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [items, setItems] = useState([])
  const [loading, setLoading] = useState(true)
  const [restoring, setRestoring] = useState('')
  const [requests, setRequests] = useState({})
  const [retainHistory, setRetainHistory] = useState({})
  const [error, setError] = useState('')
  const inFlight = useRef(false)
  const mounted = useRef(false)

  const load = useCallback(() => {
    setLoading(true)
    api.softDeletedInstances()
      .then(res => {
        const items = new Map((res.instances || []).filter(item => !isHostOnlyLine(item) && !isHostOnlyLine(item?.__catalog_line)).map(item => [item.id,item])), pending = Object.create(null)
        const prefix = 'mdd.line-deletion.v1.'
        // A completed deletion can disappear from catalog before its response arrives.
        for (const key of Object.keys(localStorage).filter(key => key.startsWith(prefix))) {
          const request = JSON.parse(localStorage.getItem(key))
          if (!request || typeof request.lineID !== 'string' || !request.lineID || key !== `${prefix}${request.lineID}` || typeof request.operation !== 'string' || !request.operation || typeof request.deleteHistory !== 'boolean') throw new Error('line_deletion_record_invalid')
          pending[request.lineID] = {lineID:request.lineID,operation:request.operation,deleteHistory:request.deleteHistory}
          if (!items.has(request.lineID)) items.set(request.lineID,{id:request.lineID,__catalog_revision:res.revision,__deletion_only:true})
        }
        setRequests(pending); setItems([...items.values()]); setError('')
      })
      .catch(error => setError(error.message))
      .finally(() => setLoading(false))
  }, [])

  useEffect(() => { mounted.current = true; load(); return () => { mounted.current = false } }, [load])

  const restore = async (id) => {
    if (inFlight.current || requests[id]) return
    const item = items.find(value => String(value.id) === String(id))
    if (!item || item.__deletion_only || isHostOnlyLine(item) || isHostOnlyLine(item?.__catalog_line)) return
    inFlight.current = true
    setRestoring(id)
    try {
      await api.restoreInstance(id,item.__catalog_revision)
      showToast(isZh ? `已恢复线路 ${id}，保持停用。` : `Line ${id} restored and remains disabled.`)
      await refresh?.()
      load()
    } catch (e) {
      showToast(`${t('Error')}: ${e.message}`)
    } finally {
      inFlight.current = false
      setRestoring('')
    }
  }

  const remove = async (item) => {
    if (inFlight.current || isHostOnlyLine(item) || isHostOnlyLine(item?.__catalog_line)) return
    inFlight.current = true
    setRestoring(item.id)
    // Freeze the selected line, revision and history choice before either dialog.
    const request = requests[item.id] || {lineID:item.id, operation:crypto.randomUUID(), deleteHistory:retainHistory[item.id] !== true}
    const revision = item.__catalog_revision, key = `mdd.line-deletion.v1.${item.id}`
    const remember = value => {
      localStorage.setItem(key,JSON.stringify(value))
      setRequests(previous => ({...previous,[item.id]:value}))
    }
    try {
      const warning = t(request.deleteHistory
        ? 'Permanently delete this recycled line and its history? This cannot be undone.'
        : 'Permanently delete this recycled line while retaining ended message and call history? The line cannot be restored.')
      if (!(await dialogs.confirm(`${item.name || item.id} (${item.id})\n\n${warning}`))) return
      const typed = await dialogs.prompt(`${t('Type the exact line ID to confirm permanent deletion.')}\n${item.id}`,'')
      if (typed !== item.id) {
        if (typed !== null) showToast(t('Permanent deletion was not confirmed.'))
        return
      }
      if (!mounted.current) return
      remember(request)
      const result = await api.deleteInstance(request.lineID,request.deleteHistory,revision,request.operation)
      const receipt = result?.operation
      if (receipt?.line_id !== request.lineID || receipt.operation_id !== request.operation || receipt.delete_history !== request.deleteHistory || receipt.stage !== 'succeeded') throw new Error('line_deletion_receipt_unconfirmed')
      localStorage.removeItem(key)
      setRequests(previous => { const next = {...previous}; delete next[item.id]; return next })
      setItems(previous => previous.filter(value => value.id !== item.id))
      showToast(t(request.deleteHistory ? 'Line and retained history were permanently deleted.' : 'Line was permanently deleted; ended message and call history was retained.'))
      await refresh?.()
      load()
    } catch (failure) {
      showToast(`${t('Error')}: ${t(failure.code || failure.message)}`)
      load()
    } finally {
      inFlight.current = false
      setRestoring('')
    }
  }

  if (loading) return <div className="card u-panel"><p>{t('Reading…')}</p></div>
  if (error) return <div className="u-error" role="alert">{error}<button className="btn btn-ghost" onClick={load}>{t('Retry')}</button></div>
  if (!items.length) return <div className="u-panel"><Empty title={isZh ? '回收站为空' : 'Recycle Bin is empty'} detail={isZh ? '没有已归档的线路。归档不会删除卡内的 eSIM。' : 'No archived lines. Archiving does not delete any eSIM profile on the card.'} /></div>

  return <div className="u-panel">
    <h3>{isZh ? '回收站 (已归档线路)' : 'Recycle Bin (Archived lines)'}</h3>
    <p className="u-note">{isZh ? '线路归档保留配置和历史。恢复后保持停用，不会自动启动。' : 'Archived lines retain settings and history. Restored lines remain disabled and do not start automatically.'}</p>
    <div style={{ display: 'flex', flexDirection: 'column', gap: 10, marginTop: 14 }}>
      {items.map(item => (
        <div key={item.id} className="u-recycled-line" style={{ padding: '12px 0', borderBottom: '1px solid var(--border)' }}>
          <div>
            <div style={{ fontWeight: 700, fontSize: 14 }}>{item.name || `SIM-${item.id}`} <span style={{ fontSize: 12, color: 'var(--text-mute)', fontWeight: 400 }}>({item.id})</span></div>
            <div style={{ fontSize: 12, color: 'var(--text-dim)', fontFamily: 'monospace', marginTop: 3 }}>ICCID: {item.iccid || '—'} · IMSI: {item.imsi || '—'}</div>
          </div>
          {requests[item.id] && <p role="status" className="u-note">{t('An earlier permanent deletion is unconfirmed. Confirm again to check or resume the same operation.')}</p>}
          <label style={{display:'flex',gap:8,alignItems:'center',margin:'12px 0'}}><input type="checkbox" disabled={!!restoring || !!requests[item.id]} checked={requests[item.id] ? !requests[item.id].deleteHistory : retainHistory[item.id] === true} onChange={event => setRetainHistory(previous => ({...previous,[item.id]:event.target.checked}))}/>{t('Retain ended message and call history')}</label>
          <div style={{display:'flex',flexWrap:'wrap',gap:8}}>
            {!item.__deletion_only && <button className="btn btn-primary" disabled={!!restoring || !!requests[item.id]} onClick={() => restore(item.id)}>{isZh ? '恢复' : 'Restore'}</button>}
            <button className="btn btn-danger" disabled={!!restoring} onClick={() => remove(item)}>{t(requests[item.id] ? 'Resume permanent deletion' : 'Delete permanently')}</button>
          </div>
        </div>
      ))}
    </div>
  </div>
}
